package service

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	hostreasoning "github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/gin-gonic/gin"
)

// ResolveBillingModelName is shared by selection and pricing so modifiers and
// wildcard prices cannot give a free model different routing and billing rules.
func ResolveBillingModelName(origin string) string {
	var candidates []string
	if !reasoning.ParseModelModifiers(origin).HasModifiers() {
		candidates = append(candidates, origin)
	}
	candidates = append(candidates, hostreasoning.CanonicalBillingModelNames(origin)...)
	base := hostreasoning.BaseModelName(origin)
	if deepSeekBase, _, _, ok := reasoning.ParseDeepSeekV4ThinkingSuffix(base); ok && !model_setting.ShouldPreserveThinkingSuffix(base) {
		candidates = append(candidates, deepSeekBase)
	}
	candidates = append(candidates, base)
	seen := make(map[string]struct{}, len(candidates))
	for _, name := range candidates {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		formatted := ratio_setting.FormatMatchingModelName(name)
		_, hasPrice := ratio_setting.GetModelPrice(formatted, false)
		if hasPrice || ratio_setting.HasConfiguredModelRatio(formatted) || billing_setting.GetBillingMode(formatted) == billing_setting.BillingModeTieredExpr {
			return name
		}
	}
	return base
}

// IsFreeModelBilling mirrors the pre-consume bypass, not a zero reservation.
// In particular a tiered expression with no input cost can still charge output.
func IsFreeModelBilling(groupRatio, modelPrice, modelRatio float64, usePrice, tiered bool) bool {
	if operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		return false
	}
	return groupRatio == 0 || !tiered && ((usePrice && modelPrice == 0) || (!usePrice && modelRatio == 0))
}

// autoFundingCheck lives only for one selection invocation. It must not be
// cached on gin.Context: a websocket or retry can observe changed funding.
// Capacity is a conservative eligibility check; actual pre-consume still
// reserves the full amount atomically and enforces token quota.
type autoFundingCheck struct {
	blocked bool
	checked bool
	funded  bool
	err     *types.NewAPIError
}

func (f *autoFundingCheck) allows(c *gin.Context, userGroup, group, modelName string) (bool, *types.NewAPIError) {
	billingModel := ResolveBillingModelName(modelName)
	price, usePrice := ratio_setting.GetModelPrice(billingModel, false)
	ratio, hasRatio, _ := ratio_setting.GetModelRatio(billingModel)
	tiered := billing_setting.GetBillingMode(billingModel) == billing_setting.BillingModeTieredExpr
	if !tiered && !usePrice && !hasRatio {
		// Preserve the pricing layer's missing-price error.
		return true, nil
	}
	if IsFreeModelBilling(GetUserGroupRatio(userGroup, group), price, ratio, usePrice, tiered) {
		return true, nil
	}
	if !f.checked {
		f.checked = true
		f.funded, f.err = autoRequestHasFunding(c)
	}
	return f.funded, f.err
}

func autoRequestHasFunding(c *gin.Context) (bool, *types.NewAPIError) {
	if _, known := common.GetContextKeyType[int](c, constant.ContextKeyUserQuota); !known {
		return true, nil
	}
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	if userID <= 0 {
		return true, nil
	}
	setting, _ := common.GetContextKeyType[dto.UserSetting](c, constant.ContextKeyUserSetting)
	pref := common.NormalizeBillingPreference(setting.BillingPreference)
	wallet := false
	if pref != "subscription_only" {
		quota, err := model.GetUserQuota(userID, false)
		if err != nil {
			return false, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		wallet = quota > 0
	}
	if pref == "wallet_only" || pref == "wallet_first" && wallet {
		return wallet, nil
	}
	active, capacity, overflow, err := model.GetUserSubscriptionFunding(userID)
	if err != nil {
		return false, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
	}
	if pref == "subscription_only" || pref == "wallet_first" {
		return capacity, nil
	}
	return capacity || wallet && (!active || overflow), nil
}

func autoFundingError(c *gin.Context) *types.NewAPIError {
	return types.NewErrorWithStatusCode(
		errors.New("Insufficient user quota for the available auto groups"),
		types.ErrorCodeInsufficientUserQuota, http.StatusForbidden,
		types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog(),
	)
}
