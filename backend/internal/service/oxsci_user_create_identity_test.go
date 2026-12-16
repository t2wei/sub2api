//go:build unit

package service_test

import (
	"context"
	"database/sql"
	"net/http"
	"testing"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/authidentity"
	"github.com/Wei-Shaw/sub2api/ent/enttest"
	"github.com/Wei-Shaw/sub2api/internal/config"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "modernc.org/sqlite"
)

const identityCreateIssuer = "https://data.xsci.ai"

// identityCreateQuotaRepo records the platform-quota defaults a new account is given.
type identityCreateQuotaRepo struct {
	service.UserPlatformQuotaRepository
	inserted map[int64][]service.UserPlatformQuotaRecord
}

func (r *identityCreateQuotaRepo) BulkInsertInitial(_ context.Context, records []service.UserPlatformQuotaRecord) error {
	for _, record := range records {
		r.inserted[record.UserID] = append(r.inserted[record.UserID], record)
	}
	return nil
}

type identityCreateFixture struct {
	client   *dbent.Client
	creator  service.AdminUserIdentityCreator
	auth     *service.AuthService
	assigner *authIdentityDefaultSubAssignerStub
	quotas   *identityCreateQuotaRepo
}

// The settings of the first sign-in token.xsci.ai has today, with values that tell
// the grants apart: balance 2.5, concurrency 5, RPM 40, two default subscriptions,
// an anthropic spending cap; OIDC's own grant-on-signup off, its first-bind grant on
// (so a first-bind grant, were it applied, would show).
func newIdentityCreateFixture(t *testing.T) *identityCreateFixture {
	t.Helper()
	db, err := sql.Open("sqlite", "file:oxsci_identity_create_"+t.Name()+"?mode=memory&cache=shared")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec("PRAGMA foreign_keys = ON")
	require.NoError(t, err)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS user_provider_default_grants (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	provider_type TEXT NOT NULL,
	grant_reason TEXT NOT NULL DEFAULT 'first_bind',
	created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(user_id, provider_type, grant_reason)
)`)
	require.NoError(t, err)
	client := enttest.NewClient(t, enttest.WithOptions(dbent.Driver(entsql.OpenDB(dialect.SQLite, db))))
	t.Cleanup(func() { _ = client.Close() })

	cfg := &config.Config{JWT: config.JWTConfig{Secret: "identity-create-secret", ExpireHour: 1}}
	settings := service.NewSettingService(&authIdentitySettingRepoStub{values: map[string]string{
		service.SettingKeyDefaultBalance:                        "2.5",
		service.SettingKeyDefaultConcurrency:                    "5",
		service.SettingKeyDefaultUserRPMLimit:                   "40",
		service.SettingKeyDefaultSubscriptions:                  `[{"group_id":15,"validity_days":180},{"group_id":5,"validity_days":180}]`,
		service.SettingKeyDefaultPlatformQuotas:                 `{"anthropic":{"daily":50}}`,
		service.SettingKeyAuthSourceDefaultOIDCGrantOnSignup:    "false",
		service.SettingKeyAuthSourceDefaultOIDCGrantOnFirstBind: "true",
		service.SettingKeyAuthSourceDefaultOIDCBalance:          "7",
		service.SettingKeyAuthSourceDefaultOIDCConcurrency:      "3",
		service.SettingKeyAuthSourceDefaultOIDCSubscriptions:    `[{"group_id":15,"validity_days":30}]`,
	}}, cfg)
	repo := repository.NewUserRepository(client, db)
	assigner := &authIdentityDefaultSubAssignerStub{}
	quotas := &identityCreateQuotaRepo{inserted: map[int64][]service.UserPlatformQuotaRecord{}}
	admin := service.NewAdminService(cfg, repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, client, settings, assigner, nil, nil, nil, nil, nil, nil, nil, nil, quotas)
	creator, ok := admin.(service.AdminUserIdentityCreator)
	require.True(t, ok)
	auth := service.NewAuthService(client, repo, nil, nil, cfg, settings, nil, nil, nil, nil, assigner, nil, quotas)
	return &identityCreateFixture{client: client, creator: creator, auth: auth, assigner: assigner, quotas: quotas}
}

func (f *identityCreateFixture) create(t *testing.T, subject, email, grant string) (*service.User, bool, error) {
	t.Helper()
	return f.creator.CreateUserByOIDCIdentity(context.Background(), service.CreateUserByOIDCIdentityInput{
		Issuer: identityCreateIssuer, Subject: subject, Email: email, Grant: grant,
	})
}

func (f *identityCreateFixture) identityOwner(t *testing.T, subject string) int64 {
	t.Helper()
	id, err := service.FindAuthIdentityOwnerID(context.Background(), f.client, service.PendingAuthIdentityKey{
		ProviderType: "oidc", ProviderKey: identityCreateIssuer, ProviderSubject: subject,
	})
	require.NoError(t, err)
	return id
}

// grant signup: what the account's own first OIDC sign-in would have given it.
func TestCreateByIdentityWithSignupGrantGivesWhatAFirstSignInGives(t *testing.T) {
	f := newIdentityCreateFixture(t)
	ctx := context.Background()

	user, created, err := f.create(t, "user-7", "staff@xsci.com", service.IdentityGrantSignup)
	require.NoError(t, err)
	require.True(t, created)

	stored, err := f.client.User.Get(ctx, user.ID)
	require.NoError(t, err)
	require.Equal(t, "staff@xsci.com", stored.Email)
	require.Equal(t, service.RoleUser, stored.Role)
	require.Equal(t, service.StatusActive, stored.Status)
	require.Equal(t, "oidc", stored.SignupSource)
	require.Equal(t, 2.5, stored.Balance)
	require.Equal(t, 5, stored.Concurrency)
	require.Equal(t, 40, stored.RpmLimit)
	require.NotEmpty(t, stored.PasswordHash)

	// Bound to the login identity, the issuer exactly as given.
	require.Equal(t, user.ID, f.identityOwner(t, "user-7"))
	identity, err := f.client.AuthIdentity.Query().Where(authidentity.ProviderTypeEQ("oidc"), authidentity.UserIDEQ(user.ID)).Only(ctx)
	require.NoError(t, err)
	require.Equal(t, identityCreateIssuer, identity.ProviderKey)
	require.NotNil(t, identity.VerifiedAt)

	require.Len(t, f.assigner.calls, 2)
	require.Equal(t, int64(15), f.assigner.calls[0].GroupID)
	require.Equal(t, 180, f.assigner.calls[0].ValidityDays)
	require.Equal(t, int64(5), f.assigner.calls[1].GroupID)
	require.Len(t, f.quotas.inserted[user.ID], 1)
	require.Equal(t, "anthropic", f.quotas.inserted[user.ID][0].Platform)
	require.Equal(t, 1, countProviderGrantRecords(t, f.client, user.ID, "oidc", "first_bind"))
}

// grant none: concurrency and RPM as a first sign-in sets them, nothing to spend.
// The platform-quota defaults are caps, not an allowance: they apply too.
func TestCreateByIdentityWithNoGrantGivesNothingToSpend(t *testing.T) {
	f := newIdentityCreateFixture(t)

	user, created, err := f.create(t, "user-8", "collab@example.com", service.IdentityGrantNone)
	require.NoError(t, err)
	require.True(t, created)

	stored, err := f.client.User.Get(context.Background(), user.ID)
	require.NoError(t, err)
	require.Equal(t, 0.0, stored.Balance)
	require.Equal(t, 5, stored.Concurrency)
	require.Equal(t, 40, stored.RpmLimit)
	require.Equal(t, service.RoleUser, stored.Role)
	require.Empty(t, f.assigner.calls)
	require.Len(t, f.quotas.inserted[user.ID], 1)
	require.Equal(t, user.ID, f.identityOwner(t, "user-8"))
}

// The identity already bound: that account, as it is, whatever its status — nothing
// is created or given again.
func TestCreateByIdentityAnswersTheAccountTheIdentityIsBoundTo(t *testing.T) {
	f := newIdentityCreateFixture(t)
	ctx := context.Background()
	first, _, err := f.create(t, "user-7", "staff@xsci.com", service.IdentityGrantSignup)
	require.NoError(t, err)
	require.NoError(t, f.client.User.UpdateOneID(first.ID).SetStatus(service.StatusDisabled).Exec(ctx))
	calls := len(f.assigner.calls)

	again, created, err := f.create(t, " user-7 ", "other@xsci.com", service.IdentityGrantSignup)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, service.StatusDisabled, again.Status)
	require.Len(t, f.assigner.calls, calls)
	count, err := f.client.User.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	// The same subject under another issuer is another identity.
	_, created, err = f.creator.CreateUserByOIDCIdentity(ctx, service.CreateUserByOIDCIdentityInput{
		Issuer: "https://data.oxsci.ai", Subject: "user-7", Email: "old-issuer@xsci.com", Grant: service.IdentityGrantNone,
	})
	require.NoError(t, err)
	require.True(t, created)
}

// The e-mail is another account's (one the identity is not bound to): 409
// EMAIL_EXISTS, that account untouched, nothing created, the identity left unbound.
func TestCreateByIdentityRefusesAnEmailAnotherAccountHas(t *testing.T) {
	f := newIdentityCreateFixture(t)
	ctx := context.Background()
	other, err := f.client.User.Create().SetEmail("taken@xsci.com").SetPasswordHash("hash").SetRole(service.RoleUser).SetStatus(service.StatusActive).SetBalance(9).Save(ctx)
	require.NoError(t, err)

	_, _, err = f.create(t, "user-7", "taken@xsci.com", service.IdentityGrantSignup)

	require.ErrorIs(t, err, service.ErrEmailExists)
	require.Equal(t, http.StatusConflict, infraerrors.Code(err))
	require.Zero(t, f.identityOwner(t, "user-7"))
	count, err := f.client.User.Query().Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	stored, err := f.client.User.Get(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, 9.0, stored.Balance)
	require.Empty(t, f.assigner.calls)
}

// The account is created with its OIDC first-bind recorded as given: OIDC's first-bind
// grant (on here) adds nothing when the identity is bound again later.
func TestCreateByIdentityLeavesNoFirstBindGrantForALaterSignIn(t *testing.T) {
	f := newIdentityCreateFixture(t)
	ctx := context.Background()
	user, _, err := f.create(t, "user-8", "collab@example.com", service.IdentityGrantNone)
	require.NoError(t, err)

	// The control: an account without that record does get the first-bind grant.
	plain, err := f.client.User.Create().SetEmail("plain@example.com").SetPasswordHash("hash").SetRole(service.RoleUser).SetStatus(service.StatusActive).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, f.auth.ApplyProviderDefaultSettingsOnFirstBind(ctx, plain.ID, "oidc"))
	granted, err := f.client.User.Get(ctx, plain.ID)
	require.NoError(t, err)
	require.Equal(t, 7.0, granted.Balance)
	require.Len(t, f.assigner.calls, 1)
	f.assigner.calls = nil

	require.NoError(t, f.auth.ApplyProviderDefaultSettingsOnFirstBind(ctx, user.ID, "oidc"))

	stored, err := f.client.User.Get(ctx, user.ID)
	require.NoError(t, err)
	require.Equal(t, 0.0, stored.Balance)
	require.Equal(t, 5, stored.Concurrency)
	require.Empty(t, f.assigner.calls)
	require.Equal(t, 1, countProviderGrantRecords(t, f.client, user.ID, "oidc", "first_bind"))
}

// An identity whose owner was deleted moves to the new account, as an OIDC login
// moves it.
func TestCreateByIdentityTakesOverTheIdentityOfADeletedAccount(t *testing.T) {
	f := newIdentityCreateFixture(t)
	ctx := context.Background()
	gone, _, err := f.create(t, "user-7", "gone@xsci.com", service.IdentityGrantNone)
	require.NoError(t, err)
	require.NoError(t, f.client.User.UpdateOneID(gone.ID).SetDeletedAt(time.Now()).Exec(ctx))

	user, created, err := f.create(t, "user-7", "back@xsci.com", service.IdentityGrantNone)

	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, gone.ID, user.ID)
	require.Equal(t, user.ID, f.identityOwner(t, "user-7"))
}

func TestCreateByIdentityRefusesAMalformedInput(t *testing.T) {
	f := newIdentityCreateFixture(t)
	for _, in := range []service.CreateUserByOIDCIdentityInput{
		{Issuer: identityCreateIssuer, Subject: "user-7", Email: "staff@xsci.com", Grant: "all"},
		{Issuer: identityCreateIssuer, Subject: "user-7", Email: "staff@xsci.com"},
		{Issuer: " ", Subject: "user-7", Email: "staff@xsci.com", Grant: "none"},
		{Issuer: identityCreateIssuer, Subject: "", Email: "staff@xsci.com", Grant: "none"},
		{Issuer: identityCreateIssuer, Subject: "user-7", Email: "not-an-email", Grant: "none"},
	} {
		_, _, err := f.creator.CreateUserByOIDCIdentity(context.Background(), in)
		require.Equal(t, http.StatusBadRequest, infraerrors.Code(err), "%+v", in)
	}
	count, err := f.client.User.Query().Count(context.Background())
	require.NoError(t, err)
	require.Zero(t, count)
}
