package service

// [OXSCI] P198 T8 (T8 Q6): fallback composite routes, native first in both
// directions.
//
// A composite route marked fallback applies only while the group has no
// account of the requested model's own platform: claude-* → anthropic
// (Bedrock included; Antigravity accounts in mixed scheduling count too),
// gpt-* → openai, gemini-* → gemini (and mixed Antigravity), and so on by
// the model-name detector. "Has an account" is membership, as for native
// first (P198 T4): any account of that platform bound to the group, whatever
// its status — in error, disabled or switched off by hand still counts. When
// the group has one, the fallback route is skipped and resolution goes on as
// if it were not there: the next matching route that is not a fallback, then
// account ownership, the model-name detector and native first. A model whose
// own platform the detector cannot tell has no native accounts to prefer, so
// its fallback routes always apply. Routes not marked fallback keep winning
// as before. The two configured directions are
//
//	gpt-6.1-sol  → anthropic claude-opus-5-5 (fallback)
//	claude-opus- → openai    gpt-6.1-sol     (fallback, prefix)
//
// and a Claude model with no fallback route in a group without Claude
// accounts still takes the Messages dispatch mapping (native first, T4).

import "context"

// xsciMatchCompositeRoute is matchCompositeRoute with fallback routes: the
// best match, unless it is a fallback route and the group has accounts of
// the model's own platform, in which case the best match among the routes
// that are not fallbacks.
func (r *CompositeRouteResolver) xsciMatchCompositeRoute(ctx context.Context, groupID int64, routes []CompositeModelRoute, model, endpoint string) (CompositeModelRoute, bool) {
	route, ok := matchCompositeRoute(routes, model, endpoint)
	if !ok || !route.Fallback || !r.xsciModelHasNativeAccounts(ctx, groupID, model) {
		return route, ok
	}
	return matchCompositeRoute(xsciRoutesWithoutFallbacks(routes), model, endpoint)
}

// xsciModelHasNativeAccounts reports whether the group has an account of the
// model's own platform bound to it. A failed or missing lookup counts as yes:
// native first, never a silent switch of vendor.
func (r *CompositeRouteResolver) xsciModelHasNativeAccounts(ctx context.Context, groupID int64, model string) bool {
	platforms, ok := xsciNativePlatforms(model)
	if !ok {
		return false // no own platform: nothing native to prefer
	}
	if r == nil || r.platformMembership == nil {
		return true
	}
	has, err := r.platformMembership(ctx, groupID, platforms)
	return err != nil || has
}

// xsciNativePlatforms are the platforms whose accounts serve model natively;
// ok is false when the model-name detector cannot tell.
func xsciNativePlatforms(model string) ([]string, bool) {
	platform, ok := DetectModelPlatform(model)
	if !ok {
		return nil, false
	}
	switch platform {
	case PlatformAnthropic:
		return xsciNativeClaudePlatforms, true
	case PlatformGemini:
		// Antigravity accounts serve Gemini models in mixed scheduling too
		// (the membership lookup counts them only then).
		return []string{PlatformGemini, PlatformAntigravity}, true
	default:
		return []string{platform}, true
	}
}

func xsciRoutesWithoutFallbacks(routes []CompositeModelRoute) []CompositeModelRoute {
	out := make([]CompositeModelRoute, 0, len(routes))
	for _, route := range routes {
		if !route.Fallback {
			out = append(out, route)
		}
	}
	return out
}
