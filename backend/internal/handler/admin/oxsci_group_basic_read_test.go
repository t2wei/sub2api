package admin

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type scopedQuotaGroupService struct{ service.AdminService }

func (*scopedQuotaGroupService) GetGroup(_ context.Context, id int64) (*service.Group, error) {
	if id != 18 {
		return nil, service.ErrGroupNotFound
	}
	daily, weekly, monthly := 200.0, 1000.0, 2000.0
	return &service.Group{
		ID: 18, Name: "ANT-external", Platform: "anthropic", Status: "active",
		SubscriptionType: service.SubscriptionTypeSubscription,
		DailyLimitUSD:    &daily, WeeklyLimitUSD: &weekly, MonthlyLimitUSD: &monthly,
		RateMultiplier: 1.5,
	}, nil
}

func scopedGroupRead(t *testing.T, policy adminaccess.Policy, id string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &GroupHandler{adminService: &scopedQuotaGroupService{}}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{Policy: policy}))
	})
	r.Use(h.ScopedAdminKeyGroupModels)
	r.GET("/api/v1/admin/groups/:id", func(c *gin.Context) { t.Fatal("the full handler is never reached") })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/admin/groups/"+id, nil))
	return w
}

// groups.list.read answers whether the group is a subscription group and what a
// subscription on it may spend per window (P196 T14) — still no rate, no models.
func TestScopedBasicGroupReadCarriesSubscriptionTypeAndLimits(t *testing.T) {
	policy := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{"groups.list.read"}, GroupIDs: []int64{18}}}}

	w := scopedGroupRead(t, policy, "18")

	require.Equal(t, 200, w.Code, w.Body.String())
	require.JSONEq(t, `{"code":0,"message":"success","data":{"id":18,"name":"ANT-external","platform":"anthropic","status":"active","subscription_type":"subscription","daily_limit_usd":200,"weekly_limit_usd":1000,"monthly_limit_usd":2000}}`, w.Body.String())

	// A group outside the key's rules reads as missing, as before.
	policy.Rules[0].GroupIDs = []int64{15}
	require.Equal(t, 404, scopedGroupRead(t, policy, "18").Code)
}

// Model access alone adds the models, not the subscription type or the limits.
func TestScopedGroupModelsReadDoesNotCarryLimits(t *testing.T) {
	policy := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{"groups.models.read"}, GroupIDs: []int64{18}}}}

	w := scopedGroupRead(t, policy, "18")

	require.Equal(t, 200, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "limit_usd")
	require.NotContains(t, w.Body.String(), "subscription_type")
	require.NotContains(t, w.Body.String(), "rate")
}
