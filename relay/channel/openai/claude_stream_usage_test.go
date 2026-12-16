package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOaiStreamHandlerClaudeClientDoesNotDoubleCountCacheOnPartialUsageChunks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldStreamingTimeout := constant.StreamingTimeout
	if oldStreamingTimeout <= 0 {
		constant.StreamingTimeout = 30
	}
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamingTimeout })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeOpenAI,
			UpstreamModelName: "deepseek-v4.1-flash",
		},
		IsStream:    true,
		RelayMode:   relayconstant.RelayModeChatCompletions,
		RelayFormat: types.RelayFormatClaude,
		ClaudeConvertInfo: &relaycommon.ClaudeConvertInfo{
			LastMessagesType: convmeta.LastMessageTypeNone,
		},
	}

	// This mirrors magpie's DeepSeek stream: the first frame advertises the
	// full prompt total with cached_tokens=0, and the finish frame reports only
	// cached_tokens. The terminal full snapshot arrives after finish_reason.
	body := "data: {\"id\":\"c1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":12034,\"completion_tokens\":0,\"total_tokens\":12034,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n" +
		"data: {\"id\":\"c1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":4,\"total_tokens\":4,\"prompt_tokens_details\":{\"cached_tokens\":11968}}}\n" +
		"data: {\"id\":\"c1\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12034,\"completion_tokens\":8,\"total_tokens\":12042,\"prompt_tokens_details\":{\"cached_tokens\":11968}}}\n" +
		"data: [DONE]\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	usage, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 12034, usage.PromptTokens)
	assert.Equal(t, 11968, usage.PromptTokensDetails.CachedTokens)

	var startUsage, deltaUsage *dto.ClaudeUsage
	for _, line := range strings.Split(recorder.Body.String(), "\n") {
		payload, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok {
			continue
		}
		var event dto.ClaudeResponse
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		switch event.Type {
		case "message_start":
			if event.Message != nil {
				startUsage = event.Message.Usage
			}
		case "message_delta":
			deltaUsage = event.Usage
		}
	}

	require.NotNil(t, startUsage)
	require.NotNil(t, deltaUsage)
	// message_start must not publish the stale OpenAI prompt total.
	assert.Equal(t, 0, startUsage.InputTokens)
	// message_delta carries the accurate split from the merged snapshots.
	assert.Equal(t, 66, deltaUsage.InputTokens)
	assert.Equal(t, 11968, deltaUsage.CacheReadInputTokens)
	assert.Equal(t, 8, deltaUsage.OutputTokens)
	// Anthropic clients merge the two frames; the result must be the real
	// context size, not input + cached = 2x.
	mergedInputTokens := deltaUsage.InputTokens
	if mergedInputTokens == 0 {
		mergedInputTokens = startUsage.InputTokens
	}
	assert.Equal(t, 12034, mergedInputTokens+deltaUsage.CacheReadInputTokens)
}
