package adminaccess

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUsersIdentityCreateOpensOnlyTheCreateByIdentityRoute(t *testing.T) {
	p := Policy{GlobalPermissions: []string{"users.identity.create"}}
	require.NoError(t, ValidatePolicy(p))
	require.True(t, RouteAllowed(p, "POST", "/api/v1/admin/users/by-identity"))

	// Not the lookup on the same path, not the full create (role, balance, password
	// in the body), not binding an identity to an existing account, nothing that
	// reads or changes a user.
	require.False(t, RouteAllowed(p, "GET", "/api/v1/admin/users/by-identity"))
	require.False(t, RouteAllowed(p, "POST", "/api/v1/admin/users"))
	require.False(t, RouteAllowed(p, "POST", "/api/v1/admin/users/:id/auth-identities"))
	require.False(t, RouteAllowed(p, "GET", "/api/v1/admin/users/:id"))
	require.False(t, RouteAllowed(p, "PUT", "/api/v1/admin/users/:id"))
	require.False(t, RouteAllowed(p, "POST", "/api/v1/admin/users/:id/status"))
	require.False(t, RouteAllowed(p, "POST", "/api/v1/admin/subscriptions/assign"))

	// A site-wide permission, never a group rule; the lookup and the other user
	// permissions do not reach it.
	require.Error(t, ValidatePolicy(Policy{Rules: []Rule{{Permissions: []string{"users.identity.create"}, AllGroups: true}}}))
	require.False(t, RouteAllowed(Policy{GlobalPermissions: []string{"users.identity.read", "users.read", "users.status.write", "subscriptions.assign"}}, "POST", "/api/v1/admin/users/by-identity"))
}

func TestIdentityCreatePermissionIsCatalogued(t *testing.T) {
	found := false
	for _, entry := range PermissionCatalog() {
		if entry.ID == "users.identity.create" {
			require.Equal(t, "global", entry.Scope)
			require.Equal(t, "用户", entry.Category)
			found = true
		}
	}
	require.True(t, found)
	// An existing key's policy does not gain the route.
	require.False(t, RouteAllowed(Policy{}, "POST", "/api/v1/admin/users/by-identity"))
}
