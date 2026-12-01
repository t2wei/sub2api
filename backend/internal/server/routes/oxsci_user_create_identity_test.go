//go:build unit

package routes

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// identityCreateRouteAdmin answers the create-by-identity call and the lookup on the
// same path.
type identityCreateRouteAdmin struct {
	service.AdminService
	creates []service.CreateUserByOIDCIdentityInput
}

func (s *identityCreateRouteAdmin) CreateUserByOIDCIdentity(_ context.Context, input service.CreateUserByOIDCIdentityInput) (*service.User, bool, error) {
	s.creates = append(s.creates, input)
	return &service.User{ID: 77, Email: input.Email, Role: service.RoleUser, Status: service.StatusActive}, true, nil
}

func (*identityCreateRouteAdmin) FindUserByOIDCIdentity(context.Context, string, string) (*service.User, error) {
	return &service.User{ID: 77, Role: service.RoleUser, Status: service.StatusActive}, nil
}

func (*identityCreateRouteAdmin) GetUser(_ context.Context, id int64) (*service.User, error) {
	return &service.User{ID: id, Role: service.RoleUser, Status: service.StatusActive}, nil
}

func newIdentityCreateRouteEngine(t *testing.T, policy adminaccess.Policy, admin *identityCreateRouteAdmin) (*gin.Engine, string) {
	t.Helper()
	keys := &scopedRouteKeys{}
	settings := service.NewSettingService(nil, nil)
	settings.SetScopedAdminKeyRepository(keys)
	key, _, err := settings.CreateScopedAdminKey(context.Background(), service.ScopedAdminKeyInput{Name: "ds-token-service", Enabled: true, Policy: policy}, 9)
	require.NoError(t, err)
	users := service.NewUserService(&scopedRouteUsers{}, nil, nil, nil)
	auth := middleware.NewAdminAuthMiddleware(nil, users, settings, nil)
	r := gin.New()
	RegisterAdminRoutes(r.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{
		Account: adminhandler.NewAccountHandler(&scopedRouteAccounts{t: t}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil),
		User:    adminhandler.NewUserHandler(admin, nil, nil, nil, nil, nil, nil),
	}}, auth, middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() }), middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() }), nil, nil)
	return r, key
}

// A scoped key creates an account by identity only with users.identity.create; the
// lookup permission on the same path does not open it, and it does not open the
// lookup or the full create.
func TestScopedAdminKeyReachesCreateByIdentityOnlyWithItsPermission(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const target = "/api/v1/admin/users/by-identity"
	const body = `{"issuer":"https://data.xsci.ai","subject":"user-7","email":"staff@xsci.com","grant":"signup"}`
	for _, tc := range []struct {
		name          string
		permissions   []string
		createAllowed bool
		lookupAllowed bool
	}{
		{"what DS holds today is not enough", []string{"users.identity.read", "users.read", "users.status.write", "subscriptions.assign", "settings.signup_defaults.read"}, false, true},
		{"users.identity.create", []string{"users.identity.create"}, true, false},
		{"both", []string{"users.identity.create", "users.identity.read"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin := &identityCreateRouteAdmin{}
			r, key := newIdentityCreateRouteEngine(t, adminaccess.Policy{GlobalPermissions: tc.permissions}, admin)

			w := serveWithKey(r, key, "POST", target, body)
			if tc.createAllowed {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.JSONEq(t, `{"id":77,"created":true}`, dataOf(t, w.Body.Bytes()))
				require.Len(t, admin.creates, 1)
			} else {
				require.Equal(t, 403, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), "管理密钥未获此操作权限")
				require.Empty(t, admin.creates)
			}

			w = serveWithKey(r, key, "GET", target+"?issuer=https%3A%2F%2Fdata.xsci.ai&subject=user-7", "")
			if tc.lookupAllowed {
				require.Equal(t, 200, w.Code, w.Body.String())
			} else {
				require.Equal(t, 403, w.Code, w.Body.String())
			}

			// Never the full create, whose body could make an admin.
			w = serveWithKey(r, key, "POST", "/api/v1/admin/users", `{"email":"x@xsci.com","password":"p4ssw0rd!","role":"admin"}`)
			require.Equal(t, 403, w.Code, w.Body.String())
		})
	}
}

func TestCreateByIdentityRouteIsRegisteredBesideTheLookup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterAdminRoutes(r.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{}}, middleware.AdminAuthMiddleware(func(c *gin.Context) { c.Next() }), middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() }), middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() }), nil, nil)
	paths := map[string]bool{}
	for _, route := range r.Routes() {
		paths[route.Method+" "+route.Path] = true
	}
	require.True(t, paths["POST /api/v1/admin/users/by-identity"])
	require.True(t, paths["GET /api/v1/admin/users/by-identity"])
	require.True(t, paths["POST /api/v1/admin/users"])
	require.True(t, paths["POST /api/v1/admin/users/:id/status"])
}

// dataOf is the data of sub2api's success envelope, as JSON.
func dataOf(t *testing.T, body []byte) string {
	t.Helper()
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &envelope))
	return string(envelope.Data)
}
