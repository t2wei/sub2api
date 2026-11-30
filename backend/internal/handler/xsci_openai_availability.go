package handler

// [OXSCI] P198 T4: GET /v1/sub2api/availability for an OpenAI-gateway group
// (openai platform; the agents call it through /v1/messages with the Messages
// translation). Same answer shape and verdicts as the Anthropic branch in
// gateway_availability.go, so oma-core's llm_pool_gate reads it unchanged:
//
//   - {"available":true}: an account of the group can take the model now;
//   - {"available":false,"code":"no_available_accounts","retry_after_s":N}:
//     none can now (rate limited, overloaded, temporarily unschedulable, a
//     per-model limit, a ChatGPT seat paused on its 5 h / 7 d usage window);
//     retry_after_s is when the first one comes back, when known;
//   - {"available":false,"code":"model_unsupported"}: no account of the group
//     is configured for the model; waiting does not help.
//
// The model is routed as a /v1/messages request routes it (the group's
// Messages dispatch mapping, else the channel mapping), and accounts are
// filtered as count_tokens filters them: no concurrency slot is taken,
// nothing is sent upstream, no usage is recorded. Concurrency in use does not
// make the pool unavailable: a request waits for a slot, as on Anthropic
// groups. A group that does not take /v1/messages answers 404, as before.

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func (h *GatewayHandler) xsciOpenAIKeyAvailability(c *gin.Context, apiKey *service.APIKey, model string, reqLog *zap.Logger) {
	svc := h.openAIGatewayService
	if svc == nil || !allowOpenAICompatibleMessagesDispatch(c, apiKey) {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "Availability is not supported for this group platform")
		return
	}
	ctx := c.Request.Context()
	platform := openAICompatibleRequestPlatform(ctx, apiKey)
	routingModel := xsciOpenAIMessagesRoutingModel(c, svc, apiKey, model)

	c.Header("Cache-Control", "no-store")
	_, err := svc.SelectAccountForTokenCount(ctx, apiKey.GroupID, "", routingModel, service.OpenAIEndpointCapabilityChatCompletions, platform)
	if err == nil {
		c.JSON(http.StatusOK, keyAvailabilityResponse{Available: true})
		return
	}
	if !errors.Is(err, service.ErrNoAvailableAccounts) {
		reqLog.Error("gateway.availability_select_failed", zap.Error(err))
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "Availability check failed")
		return
	}
	if routingModel != "" {
		if cls := classifyNoAccountError(ctx, svc, apiKey, routingModel, model, platform); cls.ModelNotFound {
			c.JSON(http.StatusOK, keyAvailabilityResponse{Available: false, Code: service.XSciCodeModelUnsupported})
			return
		}
	}
	at, known, err := svc.XSciOpenAIEarliestRecovery(ctx, apiKey.GroupID, routingModel, platform)
	if err != nil {
		reqLog.Error("gateway.availability_recovery_failed", zap.Error(err))
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "Availability check failed")
		return
	}
	resp := keyAvailabilityResponse{Available: false, Code: service.XSciCodeNoAvailableAccounts}
	if known {
		seconds := service.RetryAfterSeconds(at, time.Now())
		resp.RetryAfterSeconds = &seconds
	}
	c.JSON(http.StatusOK, resp)
}

// xsciOpenAIMessagesRoutingModel is the model a /v1/messages request for model
// is scheduled with on an OpenAI-gateway group (OpenAIGatewayHandler.Messages:
// the group's Messages dispatch mapping when it names one, else the channel
// mapping).
func xsciOpenAIMessagesRoutingModel(c *gin.Context, svc *service.OpenAIGatewayService, apiKey *service.APIKey, model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	if mapped := resolveOpenAIMessagesDispatchMappedModel(c, apiKey, model); mapped != "" {
		return mapped
	}
	var groupID *int64
	if apiKey != nil {
		groupID = apiKey.GroupID
	}
	mapping, _ := svc.ResolveChannelMappingAndRestrict(c.Request.Context(), groupID, model)
	return service.NormalizeOpenAICompatRequestedModel(openAIChannelForwardModel(mapping, model))
}

// xsciOpenAINoAccountRetryAfter is the Retry-After of a "No available
// accounts" answer on an OpenAI-gateway group: when the first account of the
// group that serves the model comes back, when known (0: no header).
func xsciOpenAINoAccountRetryAfter(c *gin.Context, svc *service.OpenAIGatewayService, apiKey *service.APIKey, routingModel string) int {
	if c == nil || c.Request == nil || svc == nil || apiKey == nil {
		return 0
	}
	at, known, err := svc.XSciOpenAIEarliestRecovery(c.Request.Context(), apiKey.GroupID, routingModel, openAICompatibleRequestPlatform(c.Request.Context(), apiKey))
	if err != nil || !known {
		return 0
	}
	return service.RetryAfterSeconds(at, time.Now())
}

// xsciCompositeKeyAvailability answers for a composite group (P198 T2 Q3: one
// key per environment): the model is resolved as a /v1/messages request
// resolves it (explicit route, account ownership, the model-name detector,
// native first), then answered by the branch of the platform it lands on — the
// Anthropic one for a Claude model on Claude accounts, the OpenAI one for a
// GPT model or a Claude model mapped to GPT. A model that resolves to no
// platform (unknown, or ambiguous across platforms) is model_unsupported:
// waiting does not help.
//
// A probe without ?model= (P198 T10 #198) is answered native first, by one
// side of the group as a pure group of that vendor answers it: the Claude
// side when Claude accounts are bound to the group (whatever their status),
// looking at those accounts only, as an anthropic group; else the OpenAI side
// when OpenAI accounts are, as an openai group; else as an empty anthropic
// group (no_available_accounts). Until T10 it was a 400.
func (h *GatewayHandler) xsciCompositeKeyAvailability(c *gin.Context, apiKey *service.APIKey, model string, reqLog *zap.Logger) {
	var decision service.CompositeRouteDecision
	if model == "" {
		decision = h.gatewayService.XSciCompositeNoModelRoute(c.Request.Context(), apiKey.Group)
	} else {
		var err error
		decision, _, err = h.gatewayService.XSciResolveCompositeRoute(c.Request.Context(), apiKey.Group, model, service.CompositeRouteEndpointMessages)
		if err != nil {
			reqLog.Error("gateway.availability_composite_resolve_failed", zap.Error(err))
			h.errorResponse(c, http.StatusInternalServerError, "api_error", "Availability check failed")
			return
		}
		if !decision.Matched {
			c.Header("Cache-Control", "no-store")
			c.JSON(http.StatusOK, keyAvailabilityResponse{Available: false, Code: service.XSciCodeModelUnsupported})
			return
		}
	}
	c.Request = c.Request.WithContext(service.WithCompositeRouteDecision(c.Request.Context(), decision))
	routed := model
	if upstream := strings.TrimSpace(decision.UpstreamModel); upstream != "" {
		routed = upstream
	}
	if domain.UsesOpenAIGateway(decision.TargetPlatform) {
		h.xsciOpenAIKeyAvailability(c, apiKey, routed, reqLog)
		return
	}
	h.keyAvailabilityForPlatform(c, apiKey, routed, decision.TargetPlatform, reqLog)
}
