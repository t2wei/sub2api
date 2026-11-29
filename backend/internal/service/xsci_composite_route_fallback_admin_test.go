//go:build unit

package service

// [OXSCI] P198 T8: creating and replacing a composite route carries its
// fallback mark through to the repository.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestXSciAdminCompositeRoute_PersistsFallback(t *testing.T) {
	groupRepo := &groupRepoStubForAdmin{getByID: &Group{ID: 7, Platform: PlatformComposite}}
	routeRepo := &compositeRouteRepoStubForAdmin{nextID: 99}
	svc := &adminServiceImpl{groupRepo: groupRepo, compositeRouteRepo: routeRepo}

	route, err := svc.CreateCompositeRoute(context.Background(), 7, CompositeRouteInput{
		PublicModel:    "gpt-6.1-sol",
		TargetPlatform: PlatformAnthropic,
		UpstreamModel:  "claude-opus-5-5",
		Enabled:        true,
		Fallback:       true,
	})
	require.NoError(t, err)
	require.True(t, route.Fallback)
	require.True(t, routeRepo.created.Fallback)

	route, err = svc.CreateCompositeRoute(context.Background(), 7, CompositeRouteInput{
		PublicModel:    "claude-opus-5-5",
		TargetPlatform: PlatformAnthropic,
		Enabled:        true,
	})
	require.NoError(t, err)
	require.False(t, route.Fallback, "not a fallback unless marked")
}
