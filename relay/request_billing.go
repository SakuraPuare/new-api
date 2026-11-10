package relay

import (
	"errors"
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

// PrepareRequestBilling estimates and reserves one request's charge. Transports
// provide the current request body through BodyStorage or BillingRequestInput;
// channel retries retain the resulting billing session and pricing snapshot.
func PrepareRequestBilling(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	if info.Request != nil && constant.CountToken {
		meta = info.Request.GetTokenCountMeta()
	} else {
		// Avoid building CombineText when only the pricing quantities are needed.
		switch request := info.Request.(type) {
		case *dto.GeneralOpenAIRequest:
			meta.MaxTokens = int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxCompletionTokens)))
		case *dto.OpenAIResponsesRequest:
			meta.MaxTokens = int(lo.FromPtr(request.MaxOutputTokens))
		case *dto.ClaudeRequest:
			meta.MaxTokens = int(lo.FromPtr(request.MaxTokens))
		case *dto.ImageRequest:
			meta = request.GetTokenCountMeta()
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, info)
	if err != nil {
		return types.NewError(err, types.ErrorCodeCountTokenFailed)
	}
	info.SetEstimatePromptTokens(tokens)

	priceData, err := helper.ModelPriceHelper(c, info, tokens, meta)
	if err != nil {
		return types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
	}
	if priceData.FreeModel {
		logger.LogInfo(c, common.LogText("model %s is free, skipping pre-consume", info.OriginModelName))
		return nil
	}
	return service.PreConsumeBilling(c, priceData.QuotaToPreConsume, info)
}

// PrepareRequestBillingWithAutoFallback handles a real reservation shortage
// before opening an upstream connection. Selection's capacity check cannot
// predict a request's full reservation or concurrent quota consumption.
func PrepareRequestBillingWithAutoFallback(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	for {
		apiErr := PrepareRequestBilling(c, info)
		if apiErr == nil || apiErr.GetErrorCode() != types.ErrorCodeInsufficientUserQuota || info.TokenGroup != "auto" || info.Billing != nil {
			return apiErr
		}
		if _, pinned, _ := service.GetChannelConstraints(c).ResolvedPin(); pinned || service.RequestPolicy(c).SessionMode == "strict" {
			return apiErr
		}
		groups := service.GetRequestAutoGroups(c, info.UserGroup)
		index := slices.Index(groups, info.UsingGroup)
		if index < 0 || index+1 >= len(groups) {
			return apiErr
		}
		common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, index+1)
		common.SetContextKey(c, constant.ContextKeyAutoGroupRetryIndex, 0)
		channel, _, selectionErr := service.SelectChannelForRequest(c, info.OriginModelName, &service.RetryParam{
			Ctx: c, TokenGroup: "auto", ModelName: info.OriginModelName, RequestPath: c.Request.URL.Path,
			SkipAffinity: true,
		})
		if selectionErr != nil {
			if selectionErr.Code == types.ErrorCodeInsufficientUserQuota || selectionErr.Code == types.ErrorCodeModelNotFound {
				return apiErr
			}
			message := selectionErr.Message
			if selectionErr.MessageID != "" {
				message = i18n.T(c, selectionErr.MessageID, selectionErr.Params)
			}
			return types.NewErrorWithStatusCode(errors.New(message), selectionErr.Code, selectionErr.StatusCode, types.ErrOptionWithSkipRetry())
		}
		if setupErr := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName); setupErr != nil {
			return setupErr
		}
		// Failed subscription attempts already roll back their token
		// reservation synchronously. No successful session exists here.
		info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)
	}
}

// RefundFailedRequestBilling applies the common final-failure policy after all
// eligible attempts have ended. A settled BillingSession never refunds again.
func RefundFailedRequestBilling(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) *types.NewAPIError {
	if apiErr == nil {
		return nil
	}
	apiErr = service.NormalizeViolationFeeError(apiErr)
	if info.Billing != nil {
		info.Billing.Refund(c)
	}
	service.ChargeViolationFeeIfNeeded(c, info, apiErr)
	return apiErr
}

// WaiveEmptyStreamFailure turns a stream the upstream ended without a single
// event into a failed attempt when the channel does not charge such failures,
// so the reserved quota is refunded and the attempt is logged as an error.
// The error carries what the upstream sent instead, if anything. With the
// switch off the stream settles on the estimate as before. When the handler
// already ended the client's stream with its own final chunk, another
// channel's answer would arrive after that end, so the attempt is not
// retried.
func WaiveEmptyStreamFailure(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if !info.ChannelSetting.NoChargeEmptyFailure || !info.StreamStatus.EndedWithoutEvent() {
		return nil
	}
	message := i18n.T(c, i18n.MsgRelayUpstreamNoOutput)
	if text := info.StreamStatus.NonEventText(); text != "" {
		detail := text
		var errResponse dto.GeneralErrorResponse
		if common.UnmarshalJsonStr(text, &errResponse) == nil {
			if msg := errResponse.ToMessage(); msg != "" {
				detail = msg
			}
		}
		message += ": " + detail
	}
	var options []types.NewAPIErrorOptions
	if info.StreamStatus.WroteAfterNoEvent(c.Writer.Size()) {
		options = append(options, types.ErrOptionWithSkipRetry())
	}
	return types.NewErrorWithStatusCode(errors.New(message), types.ErrorCodeEmptyResponse, http.StatusBadGateway, options...)
}
