package service

// [OXSCI] P198 T4: pool availability of an OpenAI-gateway group, for
// GET /v1/sub2api/availability (handler/xsci_openai_availability.go).
//
// Same idea as gateway_earliest_recovery.go for Anthropic groups: every
// reason an OpenAI account is not selectable is stored on its row — the rate
// limit / overload / temp-unschedulable times, the per-model limits, and for
// ChatGPT seats (Codex OAuth) the 5 h / 7 d usage windows that quota
// auto-pause compares against their thresholds — and the pool recovers by
// itself once the earliest of them passes.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
)

// XSciOpenAIEarliestRecovery returns when the first account of an
// OpenAI-gateway group that serves requestedModel is expected to become
// selectable again. known is false when no account counts (none configured
// for the model, or every one is blocked by something no clock lifts:
// disabled, expired credentials, exhausted account quota, a usage window with
// no known reset).
func (s *OpenAIGatewayService) XSciOpenAIEarliestRecovery(ctx context.Context, groupID *int64, requestedModel, platform string) (at time.Time, known bool, err error) {
	if s == nil || s.accountRepo == nil {
		return time.Time{}, false, nil
	}
	ctx = s.withOpenAIQuotaAutoPauseContext(ctx)
	requestedModel = strings.TrimSpace(requestedModel)
	platform = NormalizeOpenAICompatiblePlatform(platform)
	queryGroupID := groupID
	includeGrouped := false
	if s.cfg != nil && s.cfg.RunMode == config.RunModeSimple {
		queryGroupID = nil
		includeGrouped = true
	}
	accounts, err := s.accountRepo.ListModelAvailabilityCandidates(ctx, queryGroupID, []string{platform}, includeGrouped)
	if err != nil {
		return time.Time{}, false, err
	}
	now := time.Now()
	for i := range accounts {
		acc := &accounts[i]
		if requestedModel != "" && !acc.IsModelSupported(requestedModel) {
			continue
		}
		accAt, ok := xsciOpenAIAccountRecoveryAt(ctx, acc, requestedModel, now)
		if !ok {
			continue
		}
		if !known || accAt.Before(at) {
			at, known = accAt, true
		}
	}
	return at, known, nil
}

// xsciOpenAIAccountRecoveryAt is accountRecoveryAt plus the quota auto-pause
// of a ChatGPT seat: paused on a usage window, the account comes back when
// that window resets.
func xsciOpenAIAccountRecoveryAt(ctx context.Context, a *Account, requestedModel string, now time.Time) (time.Time, bool) {
	at, ok := accountRecoveryAt(ctx, a, requestedModel, now)
	if !ok {
		return time.Time{}, false
	}
	if !a.IsOpenAI() {
		return at, true
	}
	paused, decision := shouldAutoPauseOpenAIAccountByQuota(ctx, a)
	if !paused {
		return at, true
	}
	resume, known := xsciOpenAIQuotaPauseEndsAt(a.Extra, decision.window, now)
	if !known {
		return time.Time{}, false
	}
	if resume.After(at) {
		at = resume
	}
	return at, true
}

// xsciOpenAIQuotaPauseEndsAt is when a pause on window ("5h" / "7d") lifts:
// the window's reset, or — with no reset known — when the usage snapshot it
// rests on goes stale (resolveOpenAIQuotaUtilization stops pausing then).
func xsciOpenAIQuotaPauseEndsAt(extra map[string]any, window string, now time.Time) (time.Time, bool) {
	if resetAt, ok := openAICodexWindowResetAt(extra, window); ok && now.Before(resetAt) {
		return resetAt, true
	}
	if raw, ok := extra["codex_usage_updated_at"]; ok {
		if updatedAt, err := parseTime(fmt.Sprint(raw)); err == nil {
			if staleAt := updatedAt.Add(openAICodexAutoPauseStaleAfter); staleAt.After(now) {
				return staleAt, true
			}
		}
	}
	return time.Time{}, false
}
