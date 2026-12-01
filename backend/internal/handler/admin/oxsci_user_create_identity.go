package admin

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// AdminCreateUserByIdentityRequest is everything POST /users/by-identity takes: the
// OIDC login identity, the account's e-mail and the grant. No role (the account is
// always a plain user), no password, no balance, no groups: a field beyond these is
// not part of the request and never reaches the service.
type AdminCreateUserByIdentityRequest struct {
	Issuer  string `json:"issuer" binding:"required"`
	Subject string `json:"subject" binding:"required"`
	Email   string `json:"email" binding:"required"`
	Grant   string `json:"grant" binding:"required,oneof=signup none"`
}

// CreateByIdentity creates a plain user bound to an OIDC login identity, or answers
// the one already bound to it — {id, created}. It is the account a first OIDC
// sign-in through that identity would have created (grant signup), or the same
// account with nothing to spend (grant none); see
// service.AdminUserIdentityCreator. The identity is the idempotency key: a call again
// answers the same account with created: false, so no Idempotency-Key is needed.
// An e-mail another account has is 409 EMAIL_EXISTS.
// POST /api/v1/admin/users/by-identity
func (h *UserHandler) CreateByIdentity(c *gin.Context) {
	var req AdminCreateUserByIdentityRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	middleware.SetAuditAction(c, "admin.users.identity.create")

	creator, ok := h.adminService.(service.AdminUserIdentityCreator)
	if !ok {
		response.Error(c, http.StatusServiceUnavailable, "User creation by identity is unavailable")
		return
	}
	user, created, err := creator.CreateUserByOIDCIdentity(c.Request.Context(), service.CreateUserByOIDCIdentityInput{
		Issuer:  req.Issuer,
		Subject: req.Subject,
		Email:   req.Email,
		Grant:   req.Grant,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	// The fields are listed on purpose: users.identity.create reads nothing else
	// about the account.
	response.Success(c, gin.H{"id": user.ID, "created": created})
}
