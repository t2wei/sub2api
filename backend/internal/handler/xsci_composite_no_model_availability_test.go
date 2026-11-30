//go:build unit

package handler

// [OXSCI] P198 T10 #198: GET /v1/sub2api/availability without ?model= on a
// composite group (oma-core's llm_pool_gate probes so when the task pins no
// model). Native first, as a pure group of the side's vendor answers it: the
// Claude side when Claude accounts are bound to the group, whatever their
// status; else the OpenAI side when OpenAI accounts are; else as an empty
// anthropic group. Until T10 it was a 400, which the gate reads as no answer.

import (
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// requireLLMPoolGateReads checks body as oma-core's llm_pool_gate._answer_from
// reads it: "available" a bool, "retry_after_s" when present a number ≥ 0
// (not a bool), "code" when present a string — and nothing else, with a code
// of the contract on every "no".
func requireLLMPoolGateReads(t *testing.T, body map[string]any) {
	t.Helper()
	available, ok := body["available"].(bool)
	require.True(t, ok, "available must be a bool: %v", body)
	if v, present := body["retry_after_s"]; present {
		seconds, ok := v.(float64)
		require.True(t, ok, "retry_after_s must be a number: %v", body)
		require.GreaterOrEqual(t, seconds, 0.0)
	}
	for key := range body {
		require.Contains(t, []string{"available", "code", "retry_after_s"}, key)
	}
	if !available {
		require.Contains(t, []any{service.XSciCodeNoAvailableAccounts, service.XSciCodeModelUnsupported}, body["code"])
	}
}

// xsciCompositeNoModel probes the composite group without a model.
func xsciCompositeNoModel(t *testing.T, accounts ...*service.Account) map[string]any {
	t.Helper()
	status, body := xsciCompositeAvailability(t, "", accounts...)
	require.Equal(t, http.StatusOK, status)
	requireLLMPoolGateReads(t, body)
	return body
}

// xsciAnthropicNoModel probes a pure anthropic group without a model: what a
// composite group's Claude side must answer like.
func xsciAnthropicNoModel(t *testing.T, accounts ...*service.Account) map[string]any {
	t.Helper()
	f := newAvailabilityFixture(t, availabilityTestGroup(), accounts...)
	c, recorder := f.context(http.MethodGet, "/v1/sub2api/availability", "")
	f.h.KeyAvailability(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	body := decodeAvailability(t, recorder)
	requireLLMPoolGateReads(t, body)
	return body
}

func xsciCompositeAntigravity(id int64, mixed bool) *service.Account {
	a := xsciCompositeClaude(id)
	a.Platform = service.PlatformAntigravity
	a.Type = service.AccountTypeOAuth
	if mixed {
		a.Extra = map[string]any{"mixed_scheduling": true}
	}
	return a
}

func TestXSciCompositeAvailability_NoModelWithClaudeAccountsIsTheClaudeSide(t *testing.T) {
	require.Equal(t, map[string]any{"available": true}, xsciAnthropicNoModel(t, availabilityTestAccount(9410)))
	require.Equal(t, map[string]any{"available": true}, xsciCompositeNoModel(t, xsciCompositeClaude(9480), xsciCompositeSeat(9481)))

	// Only the Claude accounts are looked at: a throttled Claude pool is
	// answered as such, never by the free seat next to it.
	claude := xsciCompositeClaude(9480)
	claude.RateLimitResetAt = availabilityTimePtr(time.Now().Add(20 * time.Minute))
	body := xsciCompositeNoModel(t, claude, xsciCompositeSeat(9481))
	require.Equal(t, false, body["available"])
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 1200, body["retry_after_s"], 2, "the Claude account's reset, not the seat")

	// A probe with a model is unchanged: a GPT model still goes to the seat.
	_, body = xsciCompositeAvailability(t, "gpt-6.1", claude, xsciCompositeSeat(9481))
	require.Equal(t, map[string]any{"available": true}, body)

	// Whatever their status (#23 / T4 #75): a Claude account in error still
	// holds the probe, answered as an anthropic group with only that account.
	broken := xsciCompositeClaude(9480)
	broken.Status = service.StatusError
	anthropicBroken := availabilityTestAccount(9410)
	anthropicBroken.Status = service.StatusError
	want := xsciAnthropicNoModel(t, anthropicBroken)
	require.Equal(t, map[string]any{"available": false, "code": "no_available_accounts"}, want)
	require.Equal(t, want, xsciCompositeNoModel(t, broken, xsciCompositeSeat(9481)))
}

func TestXSciCompositeAvailability_NoModelWithoutClaudeAccountsIsTheOpenAISide(t *testing.T) {
	require.Equal(t, xsciOAIAvailability(t, true, "", xsciOAISeat(9460)), xsciCompositeNoModel(t, xsciCompositeSeat(9481)))

	seat := xsciCompositeSeat(9481)
	seat.RateLimitResetAt = availabilityTimePtr(time.Now().Add(15 * time.Minute))
	body := xsciCompositeNoModel(t, seat)
	require.Equal(t, false, body["available"])
	require.Equal(t, "no_available_accounts", body["code"])
	require.InDelta(t, 900, body["retry_after_s"], 2, "the seat's reset")

	switchedOff := xsciCompositeSeat(9481)
	switchedOff.Schedulable = false
	openAISwitchedOff := xsciOAISeat(9460)
	openAISwitchedOff.Schedulable = false
	require.Equal(t, xsciOAIAvailability(t, true, "", openAISwitchedOff), xsciCompositeNoModel(t, switchedOff))
}

// Antigravity accounts are Claude accounts only in mixed scheduling, as for
// native first.
func TestXSciCompositeAvailability_NoModelAntigravityIsClaudeOnlyInMixedScheduling(t *testing.T) {
	now := time.Now()
	seat := func() *service.Account {
		s := xsciCompositeSeat(9481)
		s.RateLimitResetAt = availabilityTimePtr(now.Add(15 * time.Minute))
		return s
	}
	antigravity := func(mixed bool) *service.Account {
		a := xsciCompositeAntigravity(9482, mixed)
		a.RateLimitResetAt = availabilityTimePtr(now.Add(20 * time.Minute))
		return a
	}

	body := xsciCompositeNoModel(t, antigravity(true), seat())
	require.InDelta(t, 1200, body["retry_after_s"], 2, "mixed Antigravity: the Claude side")

	body = xsciCompositeNoModel(t, antigravity(false), seat())
	require.InDelta(t, 900, body["retry_after_s"], 2, "Antigravity alone: the OpenAI side")
}

// Neither Claude nor OpenAI accounts: the answer of an empty anthropic group.
func TestXSciCompositeAvailability_NoModelWithNeitherIsAnEmptyAnthropicGroup(t *testing.T) {
	want := xsciAnthropicNoModel(t)
	require.Equal(t, map[string]any{"available": false, "code": "no_available_accounts"}, want)

	require.Equal(t, want, xsciCompositeNoModel(t))
	require.Equal(t, want, xsciCompositeNoModel(t, xsciCompositeAntigravity(9482, false)))
}
