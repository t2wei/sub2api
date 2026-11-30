package service

// [OXSCI] P198 T4 (T2 Q3): composite groups for agents, native first.
//
// Agents get one key per environment, bound to a composite group, and the
// gateway routes by request protocol × model ownership. The rule for a Claude
// model asked for on /v1/messages (and its count_tokens) is "native first":
//
//   - the group has Claude accounts (anthropic platform, Bedrock included, or
//     Antigravity accounts in mixed scheduling): the model goes to them, as
//     today, whatever their state right now — a throttled Claude pool is
//     answered as such, never silently switched to another vendor (that would
//     override oma-core's own per-model fallback, P175);
//   - the group has none and "Messages dispatch" is on: the model is mapped to
//     a GPT model by the group's Messages dispatch mapping
//     (Group.ResolveMessagesDispatchModel) and served by its OpenAI accounts,
//     exactly as an openai group with the translation serves it.
//
// "Has Claude accounts" is membership: any Claude account bound to the group,
// whatever its status — active, rate limited, in error or switched off by hand
// (P198 T4: an error or a disabled Claude pool is answered as such, never
// silently switched to GPT; to map Claude models to GPT, unbind the group's
// Claude accounts). An explicit composite route for the model wins; a route
// marked fallback only while the group has no Claude accounts (P198 T8,
// xsci_composite_fallback_route.go). Pure openai and anthropic groups never
// come here.

import (
	"context"
	"strings"
)

// CompositeRouteSourceMessagesDispatch marks a Claude model a composite group
// without Claude accounts maps to GPT through its Messages dispatch mapping.
const CompositeRouteSourceMessagesDispatch = "messages_dispatch"

// CompositePlatformMembership reports whether a group has an account of one of
// platforms bound to it, whatever the account's status.
type CompositePlatformMembership func(ctx context.Context, groupID int64, platforms []string) (bool, error)

// xsciNativeClaudePlatforms are the platforms whose accounts serve a Claude
// model natively on the Anthropic path.
var xsciNativeClaudePlatforms = []string{PlatformAnthropic, PlatformAntigravity}

const xsciCompositeNativeClaudeCacheModel = "\x00xsci-native-claude"

// SetPlatformMembership installs the membership lookup native-first reads.
func (r *CompositeRouteResolver) SetPlatformMembership(fn CompositePlatformMembership) {
	if r != nil {
		r.platformMembership = fn
	}
}

// XSciResolveForGroup is Resolve for a request made with a key of group, with
// the native-first rule applied to Claude models on the Messages endpoints.
func (r *CompositeRouteResolver) XSciResolveForGroup(ctx context.Context, group *Group, model, endpoint string) (CompositeRouteDecision, error) {
	var groupID int64
	if group != nil {
		groupID = group.ID
	}
	decision, err := r.Resolve(ctx, groupID, model, endpoint)
	if err != nil || !decision.Matched {
		return decision, err
	}
	return r.xsciNativeFirst(ctx, group, decision), nil
}

func (r *CompositeRouteResolver) xsciNativeFirst(ctx context.Context, group *Group, decision CompositeRouteDecision) CompositeRouteDecision {
	if r == nil || r.platformMembership == nil || group == nil || group.Platform != PlatformComposite || !group.AllowMessagesDispatch {
		return decision
	}
	if decision.TargetPlatform != PlatformAnthropic || decision.Source == CompositeRouteSourceExplicit {
		return decision
	}
	switch normalizeCompositeRouteEndpoint(decision.Endpoint) {
	case CompositeRouteEndpointMessages, CompositeRouteEndpointCountTokens:
	default:
		return decision
	}
	model := strings.TrimSpace(decision.UpstreamModel)
	if model == "" {
		model = decision.PublicModel
	}
	if strings.TrimSpace(group.ResolveMessagesDispatchModel(model)) == "" {
		return decision // the group maps nothing for this model
	}
	hasNative, err := r.platformMembership(ctx, group.ID, xsciNativeClaudePlatforms)
	if err != nil || hasNative {
		return decision // a failed lookup keeps the native route
	}
	return CompositeRouteDecision{
		Matched:        true,
		Source:         CompositeRouteSourceMessagesDispatch,
		GroupID:        group.ID,
		PublicModel:    decision.PublicModel,
		TargetPlatform: PlatformOpenAI,
		UpstreamModel:  model,
		Endpoint:       decision.Endpoint,
	}
}

// xsciCompositeHasPlatformAccounts is the GatewayService's
// CompositePlatformMembership: any account of platforms bound to the group,
// whatever its status (soft-deleted accounts are gone), an Antigravity account
// only in mixed scheduling. Cached with composite model ownership (and
// invalidated with it).
func (s *GatewayService) xsciCompositeHasPlatformAccounts(ctx context.Context, groupID int64, platforms []string) (bool, error) {
	if s == nil || s.accountRepo == nil || groupID <= 0 {
		return false, nil
	}
	cacheKey := compositeModelOwnershipCacheKey(groupID, xsciCompositeNativeClaudeCacheModel+strings.Join(platforms, ","))
	if s.modelsListCache != nil {
		if cached, found := s.modelsListCache.Get(cacheKey); found {
			if has, ok := cached.(bool); ok {
				return has, nil
			}
		}
	}
	has := false
	for _, platform := range platforms {
		// No status filter: membership, not availability.
		accounts, err := s.accountRepo.ListAllWithFilters(ctx, platform, "", "", "", groupID, "")
		if err != nil {
			return false, err
		}
		for i := range accounts {
			if accounts[i].Platform == PlatformAntigravity && !accounts[i].IsMixedSchedulingEnabled() {
				continue
			}
			has = true
			break
		}
		if has {
			break
		}
	}
	if s.modelsListCache != nil {
		s.modelsListCache.Set(cacheKey, has, s.modelsListCacheTTL)
	}
	return has, nil
}

// XSciCompositeNoModelRoute is the side of a composite group that answers an
// availability probe without a model (P198 T10 #198), native first as for a
// Claude model on /v1/messages: the Claude side (anthropic, Antigravity in
// mixed scheduling) when the group has Claude accounts bound to it, whatever
// their status — the membership above; else the OpenAI side when it has
// OpenAI accounts; else the Claude side, which then has no account, as an
// empty anthropic group. A failed lookup counts as having the accounts, as for
// native first. The decision carries no model and no source.
func (s *GatewayService) XSciCompositeNoModelRoute(ctx context.Context, group *Group) CompositeRouteDecision {
	decision := CompositeRouteDecision{Matched: true, TargetPlatform: PlatformAnthropic, Endpoint: CompositeRouteEndpointMessages}
	if group == nil {
		return decision
	}
	decision.GroupID = group.ID
	if has, err := s.xsciCompositeHasPlatformAccounts(ctx, group.ID, xsciNativeClaudePlatforms); err != nil || has {
		return decision
	}
	if has, err := s.xsciCompositeHasPlatformAccounts(ctx, group.ID, []string{PlatformOpenAI}); err != nil || has {
		decision.TargetPlatform = PlatformOpenAI
	}
	return decision
}

// XSciResolveCompositeRoute resolves model for a composite group as a request
// to endpoint would be (explicit route, account ownership, the model-name
// detector, then native first). ok is false when the group is not composite.
func (s *GatewayService) XSciResolveCompositeRoute(ctx context.Context, group *Group, model, endpoint string) (decision CompositeRouteDecision, ok bool, err error) {
	if group == nil || group.Platform != PlatformComposite {
		return CompositeRouteDecision{}, false, nil
	}
	resolver := s.compositeResolver
	if resolver == nil {
		resolver = NewCompositeRouteResolver(nil)
	}
	decision, err = resolver.XSciResolveForGroup(ctx, group, model, endpoint)
	return decision, true, err
}
