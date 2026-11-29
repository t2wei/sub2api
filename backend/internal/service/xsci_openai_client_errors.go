package service

// [OXSCI] P198 T4: the client error contract on /v1/messages of an
// OpenAI-gateway group (the Messages translation), service side.
// docs/xsci-client-error-contract.md §10; the handler side is
// handler/xsci_openai_client_errors.go.
//
// The translation path writes its own errors (upstream failures that are not
// failed over, a buffered stream that broke). On the Anthropic surface they
// take the contract's two kinds, like the Anthropic forwarder's: the
// upstream's own answer in the standard envelope without a code (OpenAI's
// bodies are not Anthropic errors, so its status — or, inside a 200 stream,
// the semantic status of its event — and text are carried over), or a
// gateway answer with a code. Off the surface nothing here runs.

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// xsciOpenAIRuleAnswer is an admin error-passthrough rule's answer for an
// upstream failure, when one matched.
type xsciOpenAIRuleAnswer struct {
	matched bool
	status  int
	message string
}

// xsciWriteOpenAIUpstreamFailure answers an OpenAI failure event (`error` /
// `response.failed`, or a buffered `status: failed`) that is not failed over,
// on the surface (contract row E-OAI-STREAM-UPSTREAM-ERROR):
//
//   - a matching passthrough rule: error_passthrough_rule (b);
//   - about the account (401, a credential 403): upstream_account_error (b);
//   - otherwise (a): the upstream's text in the standard envelope, with the
//     semantic status of the event (400 for an invalid request or an
//     overflowing context window, 429, 403, 529 for capacity shedding, 502
//     else) as HTTP status before any output and as error.type in a frame.
//
// It returns false off the surface (nothing written).
func xsciWriteOpenAIUpstreamFailure(c *gin.Context, payload []byte, message, upstreamRequestID string, rule xsciOpenAIRuleAnswer, streamStarted bool) bool {
	if !XSciAnthropicSurface(c) {
		return false
	}
	MarkResponseCommitted(c)
	status := openAIStreamFailedEventSemanticStatus(payload, message)
	up := &XSciUpstreamAnswer{Status: status, RequestID: strings.TrimSpace(upstreamRequestID)}
	if rule.matched {
		msg := rule.message
		if msg == "" {
			msg = message
		}
		up.Message = message
		XSciWriteGatewayError(c, XSciGatewayError{Status: rule.status, Code: XSciCodeErrorPassthroughRule, Message: msg, Upstream: up}, streamStarted)
		return true
	}
	if status == http.StatusUnauthorized || (status == http.StatusForbidden && openAIStream403AccountFailure(payload, message)) {
		XSciWriteGatewayError(c, XSciGatewayError{Status: http.StatusBadGateway, Code: XSciCodeUpstreamAccountError, Message: xsciMsgUpstreamAccountError, Upstream: up}, streamStarted)
		return true
	}
	if status == http.StatusServiceUnavailable {
		status = 529 // upstream capacity shedding; sub2api's own capacity is 503
	}
	if strings.TrimSpace(message) == "" {
		message = http.StatusText(status)
	}
	errType := XSciStandardErrorType(status)
	body := xsciMarshal(xsciErrorBody{
		Type:      "error",
		Error:     xsciErrorObject{Type: errType, Message: message},
		RequestID: strings.TrimSpace(upstreamRequestID),
	})
	if streamStarted || xsciStreamStarted(c) {
		MarkOpsStreamError(c, errType, message, status)
		xsciWriteFrame(c, body)
		return true
	}
	xsciWriteJSON(c, status, body)
	return true
}

// xsciWriteOpenAIBufferedStreamBroken answers a stream:false request whose
// upstream stream broke, went idle or ended before its terminal event: nothing
// reached the client, so it is upstream_unavailable (row E-OAI-UP-5XX). False
// off the surface or when the client is gone.
func xsciWriteOpenAIBufferedStreamBroken(c *gin.Context) bool {
	if !XSciAnthropicSurface(c) || c.Request == nil || c.Request.Context().Err() != nil {
		return false
	}
	XSciWriteGatewayError(c, XSciGatewayError{Status: http.StatusBadGateway, Code: XSciCodeUpstreamUnavailable, Message: xsciMsgUpstreamUnavailable}, false)
	return true
}

// xsciWriteOpenAIRequestRule answers a request the translation rejects before
// sending because the model does not take its parameters (GPT-6.x reasoning
// effort rules): model_parameters_unsupported (row E-OAI-REQ-MODEL-RULE).
// False off the surface.
func xsciWriteOpenAIRequestRule(c *gin.Context, err error) bool {
	if !XSciAnthropicSurface(c) || err == nil {
		return false
	}
	xsciWriteRequestRuleError(c, err)
	return true
}

// xsciWriteOpenAICompatPassthrough answers an upstream HTTP error an admin
// passthrough rule matched (row E-OAI-PASSTHROUGH-RULE). False off the surface.
func xsciWriteOpenAICompatPassthrough(c *gin.Context, status int, message string, upstreamStatus int, header http.Header, body []byte) bool {
	if !XSciAnthropicSurface(c) {
		return false
	}
	XSciWriteGatewayError(c, XSciGatewayError{Status: status, Code: XSciCodeErrorPassthroughRule, Message: message, Upstream: xsciUpstreamAnswerOf(upstreamStatus, header, body)}, false)
	return true
}

// XSciOpenAIFailoverAnswer is the gateway answer once failover ran out on an
// OpenAI-gateway group: XSciFailoverAnswer, plus OpenAI's own failover kinds —
// a credential failure is about the account (upstream_account_error), and
// capacity shedding (server_is_overloaded / slow_down) is the upstream's
// overload (529 upstream_overloaded).
func XSciOpenAIFailoverAnswer(fe *UpstreamFailoverError, model string) XSciGatewayError {
	e := XSciFailoverAnswer(fe, false, model)
	if fe == nil {
		return e
	}
	switch {
	case fe.IsCredentialFailure():
		e.Status, e.Code, e.Message = http.StatusBadGateway, XSciCodeUpstreamAccountError, xsciMsgUpstreamAccountError
		if e.Upstream != nil {
			e.Upstream.Message = ""
		}
	case fe.IsOpenAICapacityShed():
		e.Status, e.Code, e.Message = 529, XSciCodeUpstreamOverloaded, xsciMsgUpstreamOverloaded
	}
	return e
}

// XSciMsgStreamIncomplete is the contract's message of upstream_stream_incomplete.
const XSciMsgStreamIncomplete = xsciMsgStreamIncomplete
