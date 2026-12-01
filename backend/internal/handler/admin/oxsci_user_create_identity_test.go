package admin

import (
	"context"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// identityCreateStub answers CreateUserByOIDCIdentity from a map of bound identities;
// every other AdminService method is unused here.
type identityCreateStub struct {
	service.AdminService
	bound  map[[2]string]int64
	err    error
	inputs []service.CreateUserByOIDCIdentityInput
	nextID int64
}

func (s *identityCreateStub) CreateUserByOIDCIdentity(_ context.Context, input service.CreateUserByOIDCIdentityInput) (*service.User, bool, error) {
	s.inputs = append(s.inputs, input)
	if s.err != nil {
		return nil, false, s.err
	}
	key := [2]string{input.Issuer, input.Subject}
	if id, ok := s.bound[key]; ok {
		return &service.User{ID: id, Role: service.RoleUser, Status: service.StatusDisabled}, false, nil
	}
	s.nextID++
	s.bound[key] = s.nextID
	return &service.User{ID: s.nextID, Email: input.Email, Role: service.RoleUser, Status: service.StatusActive}, true, nil
}

func newIdentityCreateRouter(h *UserHandler, audit *string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Next()
		if audit != nil {
			*audit = c.GetString("audit_action")
		}
	})
	r.POST("/api/v1/admin/users/by-identity", h.CreateByIdentity)
	return r
}

const identityCreatePath = "/api/v1/admin/users/by-identity"

func TestCreateByIdentityCreatesOnceThenAnswersTheBoundAccount(t *testing.T) {
	stub := &identityCreateStub{bound: map[[2]string]int64{}, nextID: 500}
	var audit string
	r := newIdentityCreateRouter(&UserHandler{adminService: stub}, &audit)
	body := `{"issuer":"https://data.xsci.ai","subject":"user-7","email":"staff@xsci.com","grant":"signup"}`

	rec, data := serve(r, http.MethodPost, identityCreatePath, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, map[string]any{"id": float64(501), "created": true}, data)
	require.Equal(t, "admin.users.identity.create", audit)

	// Again: the account the identity is bound to, as it is (here disabled), nothing new.
	rec, data = serve(r, http.MethodPost, identityCreatePath, body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, map[string]any{"id": float64(501), "created": false}, data)
	require.Len(t, stub.inputs, 2)
}

// The request has no role, password, balance or groups: whatever else the body
// carries never reaches the service, so the account is a plain user with what the
// grant gives and nothing more.
func TestCreateByIdentityTakesOnlyIdentityEmailAndGrant(t *testing.T) {
	stub := &identityCreateStub{bound: map[[2]string]int64{}}
	r := newIdentityCreateRouter(&UserHandler{adminService: stub}, nil)

	rec, _ := serve(r, http.MethodPost, identityCreatePath, `{"issuer":"https://data.xsci.ai","subject":"user-9","email":"collab@example.com","grant":"none","role":"admin","balance":1000,"concurrency":99,"password":"chosen","allowed_groups":[15]}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []service.CreateUserByOIDCIdentityInput{{
		Issuer: "https://data.xsci.ai", Subject: "user-9", Email: "collab@example.com", Grant: service.IdentityGrantNone,
	}}, stub.inputs)
}

func TestCreateByIdentityRefusesAMalformedRequest(t *testing.T) {
	for _, body := range []string{
		`{"issuer":"https://data.xsci.ai","subject":"user-7","email":"staff@xsci.com","grant":"all"}`,
		`{"issuer":"https://data.xsci.ai","subject":"user-7","email":"staff@xsci.com"}`,
		`{"subject":"user-7","email":"staff@xsci.com","grant":"none"}`,
		`{"issuer":"https://data.xsci.ai","email":"staff@xsci.com","grant":"none"}`,
		`{"issuer":"https://data.xsci.ai","subject":"user-7","grant":"none"}`,
	} {
		stub := &identityCreateStub{bound: map[[2]string]int64{}}
		r := newIdentityCreateRouter(&UserHandler{adminService: stub}, nil)
		rec, _ := serve(r, http.MethodPost, identityCreatePath, body)
		require.Equal(t, http.StatusBadRequest, rec.Code, body)
		require.Empty(t, stub.inputs, body)
	}
}

// The e-mail on another account: 409 EMAIL_EXISTS, as the service says it.
func TestCreateByIdentityAnswersEmailConflictAs409(t *testing.T) {
	stub := &identityCreateStub{bound: map[[2]string]int64{}, err: service.ErrEmailExists}
	r := newIdentityCreateRouter(&UserHandler{adminService: stub}, nil)

	rec, _ := serve(r, http.MethodPost, identityCreatePath, `{"issuer":"https://data.xsci.ai","subject":"user-7","email":"taken@xsci.com","grant":"signup"}`)

	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "EMAIL_EXISTS")
}

func TestCreateByIdentityWithoutTheServiceIs503(t *testing.T) {
	r := newIdentityCreateRouter(&UserHandler{adminService: newUserAccountStub()}, nil)

	rec, _ := serve(r, http.MethodPost, identityCreatePath, `{"issuer":"https://data.xsci.ai","subject":"user-7","email":"staff@xsci.com","grant":"signup"}`)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
}
