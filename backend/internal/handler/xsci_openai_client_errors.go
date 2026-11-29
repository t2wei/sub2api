package handler

// [OXSCI] P198 T4: the client error contract on /v1/messages of an
// OpenAI-gateway group, handler side (docs/xsci-client-error-contract.md §10;
// the service side is service/xsci_openai_client_errors.go).
//
// OpenAIGatewayHandler.Messages writes its errors through
// anthropicErrorResponse / anthropicStreamingAwareError /
// handleAnthropicFailoverExhausted / ensureAnthropicErrorResponse, and its
// slot and concurrency failures through the Responses-format writers
// (handleStreamingAwareErrorWithCode, errorResponse). On the Anthropic surface
// each hands over to the functions below with a one-line hook, so the same
// situation answers with the same status, error.code and message as on an
// Anthropic group.

import (
	"net/http"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// xsciMessagesError writes a gateway answer from what the existing writers
// pass in. "No available accounts" carries Retry-After when the first account
// of the group that serves the model comes back.
func (h *OpenAIGatewayHandler) xsciMessagesError(c *gin.Context, status int, errType, code, message string, streamStarted bool) {
	if service.StopOpenAICompactSSEKeepaliveCommitted(c) {
		streamStarted = true
	}
	e := service.XSciClassifyGatewayError(status, errType, code, message)
	if e.Code == service.XSciCodeNoAvailableAccounts {
		e.RetryAfter = h.xsciNoAccountRetryAfter(c)
	}
	service.XSciWriteGatewayError(c, e, streamStarted)
}

func (h *OpenAIGatewayHandler) xsciNoAccountRetryAfter(c *gin.Context) int {
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey == nil || h.gatewayService == nil {
		return 0
	}
	model := xsciOpenAIMessagesRoutingModel(c, h.gatewayService, apiKey, xsciRequestModel(c))
	return xsciOpenAINoAccountRetryAfter(c, h.gatewayService, apiKey, model)
}

// xsciMessagesFailoverExhausted answers once failover ran out (fe is the last
// upstream failure).
func (h *OpenAIGatewayHandler) xsciMessagesFailoverExhausted(c *gin.Context, fe *service.UpstreamFailoverError, streamStarted bool) {
	if service.IsResponseCommitted(c) {
		return
	}
	e := service.XSciOpenAIFailoverAnswer(fe, xsciRequestModel(c))
	if fe != nil {
		service.SetOpsUpstreamError(c, fe.StatusCode, service.SanitizeUpstreamErrorMessage(service.ExtractUpstreamErrorMessage(fe.ResponseBody)), "")
		// An admin error-passthrough rule still shapes gateway answers: the
		// in-stream failed frame behind the failover, else the HTTP body.
		if status, _, msg, ok := service.ApplyOpenAIStreamFailedFrameRule(c, fe); ok {
			e = service.XSciGatewayError{Status: status, Code: service.XSciCodeErrorPassthroughRule, Message: msg, Upstream: e.Upstream}
		} else if h.errorPassthroughService != nil && len(fe.ResponseBody) > 0 && fe.StreamFailedFrame == nil {
			platform := service.PlatformOpenAI
			if apiKey, ok := middleware2.GetAPIKeyFromContext(c); ok {
				platform = openAICompatibleRequestPlatform(c.Request.Context(), apiKey)
			}
			if rule := h.errorPassthroughService.MatchRule(platform, fe.StatusCode, fe.ResponseBody); rule != nil {
				status := fe.StatusCode
				if !rule.PassthroughCode && rule.ResponseCode != nil {
					status = *rule.ResponseCode
				}
				msg := service.ExtractUpstreamErrorMessage(fe.ResponseBody)
				if !rule.PassthroughBody && rule.CustomMessage != nil {
					msg = *rule.CustomMessage
				}
				if rule.SkipMonitoring {
					c.Set(service.OpsSkipPassthroughKey, true)
				}
				e = service.XSciGatewayError{Status: status, Code: service.XSciCodeErrorPassthroughRule, Message: msg, Upstream: e.Upstream}
			}
		}
	}
	if e.Code == service.XSciCodeUpstreamRateLimited {
		e.RetryAfter = h.xsciNoAccountRetryAfter(c)
	}
	service.XSciWriteGatewayError(c, e, streamStarted)
}

// xsciEnsureMessagesErrorResponse is the answer when Forward failed without
// writing one: once translated output reached the client, the stream ended
// early (upstream_stream_incomplete, one frame); before that, the request
// could not be completed (upstream_request_failed). Keepalive pings alone are
// no output. Returns whether it wrote.
func (h *OpenAIGatewayHandler) xsciEnsureMessagesErrorResponse(c *gin.Context, streamStarted bool) bool {
	if c == nil || c.Writer == nil || service.IsResponseCommitted(c) {
		return false
	}
	if service.OpenAICompactKeepaliveAdjustedWrittenSize(c) >= 0 {
		service.XSciWriteGatewayError(c, service.XSciGatewayError{
			Status: http.StatusBadGateway, Code: service.XSciCodeUpstreamStreamIncomplete, Message: service.XSciMsgStreamIncomplete,
		}, true)
		return true
	}
	service.XSciWriteForwardFailed(c, streamStarted || c.Writer.Written())
	return true
}
