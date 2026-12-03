package service

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// [OXSCI] P206 T7: /v1/messages/count_tokens on an OpenAI API-key account
// whose upstream answers 2xx without input_tokens.
//
// The translation asks the upstream's POST /responses/input_tokens. Amazon
// Bedrock does not have that operation (its Responses API serves create,
// retrieve, cancel and delete only) and answers it with a 200 whose body is
// {"Output":{"__type":"com.amazon.coral.service#UnknownOperationException"},"Version":"1.0"}.
// The gateway answered that with a 502 "Upstream response missing
// input_tokens" and an ops error on every count. count_tokens is a
// convenience request: like the ChatGPT seats and the native endpoint on
// custom relays, an upstream that gives no count gets the local estimate.

func xsciWriteCountTokensLocalEstimate(c *gin.Context, account *Account, prepared *openAIInputTokensCountPrepared, upstreamStatus int) {
	estimated := openAIInputTokensFallbackMinimum
	if prepared != nil {
		if got, err := estimateOpenAIInputTokens(prepared.Request); err == nil && got > 0 {
			estimated = got
		}
	}
	accountID := int64(0)
	if account != nil {
		accountID = account.ID
	}
	upstreamModel := ""
	if prepared != nil {
		upstreamModel = prepared.UpstreamModel
	}
	logger.L().Info("openai count_tokens: upstream answered without input_tokens; local estimate",
		zap.Int64("account_id", accountID),
		zap.Int("upstream_status", upstreamStatus),
		zap.Int("estimated_input_tokens", estimated),
		zap.String("upstream_model", upstreamModel),
	)
	c.JSON(http.StatusOK, gin.H{
		"input_tokens": estimated,
	})
}
