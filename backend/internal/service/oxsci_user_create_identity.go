package service

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/authidentity"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// The two grants an account created by OIDC login identity may get.
const (
	// IdentityGrantSignup: what the account's own first OIDC sign-in would have
	// given it (balance, concurrency, RPM, the sign-up's default subscriptions and
	// platform-quota defaults), resolved by the same sign-up grant plan.
	IdentityGrantSignup = "signup"
	// IdentityGrantNone: concurrency and RPM as a first sign-in sets them, and
	// nothing to spend: no balance, no subscription.
	IdentityGrantNone = "none"
)

// identityCreateSignupSource is the sign-up source the account is recorded under,
// and whose grant plan IdentityGrantSignup applies: the account is bound to an OIDC
// login identity, as if that sign-in had created it.
const identityCreateSignupSource = "oidc"

// ErrIdentityGrantInvalid is a grant other than signup or none.
var ErrIdentityGrantInvalid = infraerrors.BadRequest("INVALID_GRANT", "grant must be signup or none")

// CreateUserByOIDCIdentityInput names the login identity an account is created for,
// the account's e-mail and what it is given. There is no role: the account is always
// a plain user.
type CreateUserByOIDCIdentityInput struct {
	Issuer  string
	Subject string
	Email   string
	Grant   string
}

// AdminUserIdentityCreator creates an account bound to an OIDC login identity for the
// admin API. It stands apart from AdminService so stubs of that interface need not
// implement it.
type AdminUserIdentityCreator interface {
	CreateUserByOIDCIdentity(ctx context.Context, input CreateUserByOIDCIdentityInput) (*User, bool, error)
}

// CreateUserByOIDCIdentity answers the account bound to the OIDC login identity
// (issuer, subject) — the same identity lookup an OIDC login makes, with the issuer
// matched exactly — and whether this call created it.
//
// An account already bound to the identity is answered as it is, whatever its status
// (created: false): nothing about it changes, so the call is safe to repeat.
//
// Otherwise a new account is created: role user, status active, a random password
// nobody is told, the given e-mail, signup source oidc, and the identity bound to it
// in the same transaction, together with the record that its OIDC first-bind defaults
// were given — a later sign-in through the identity is a login to this account, and
// a first-bind grant can never add to what grant gave it. An e-mail another account
// already has is 409 EMAIL_EXISTS and nothing is written (the caller looks accounts up
// by e-mail before it creates one: reaching this means the e-mail belongs to an
// account the identity is not bound to). An identity whose owner was deleted is
// moved to the new account, as an OIDC login moves it.
//
// grant signup gives the new account what its first OIDC sign-in would have (the
// sign-up grant plan of source oidc: balance, concurrency, the default subscriptions
// and the platform-quota defaults); grant none gives concurrency as that plan does and
// nothing else. RPM is the default for new users either way. Platform-quota defaults
// are per-user spending caps, not something to spend, so both grants apply them.
// Subscriptions and quotas are applied after the commit, as the sign-up applies them:
// a failure is logged, the account stays.
func (s *adminServiceImpl) CreateUserByOIDCIdentity(ctx context.Context, input CreateUserByOIDCIdentityInput) (*User, bool, error) {
	issuer := strings.TrimSpace(input.Issuer)
	subject := strings.TrimSpace(input.Subject)
	email := strings.TrimSpace(input.Email)
	grant := strings.TrimSpace(input.Grant)
	if issuer == "" || subject == "" {
		return nil, false, infraerrors.BadRequest("INVALID_INPUT", "issuer and subject are required")
	}
	if email == "" || len(email) > 255 {
		return nil, false, infraerrors.BadRequest("INVALID_EMAIL", "invalid email")
	}
	if _, err := mail.ParseAddress(email); err != nil {
		return nil, false, infraerrors.BadRequest("INVALID_EMAIL", "invalid email")
	}
	if grant != IdentityGrantSignup && grant != IdentityGrantNone {
		return nil, false, ErrIdentityGrantInvalid
	}
	if s == nil || s.entClient == nil || s.userRepo == nil {
		return nil, false, ErrServiceUnavailable
	}
	identity := PendingAuthIdentityKey{ProviderType: "oidc", ProviderKey: issuer, ProviderSubject: subject}

	existing, staleOwner, err := s.oidcIdentityOwner(ctx, identity)
	if err != nil || existing != nil {
		return existing, false, err
	}

	plan := (&AuthService{cfg: s.cfg, settingService: s.settingService}).resolveSignupGrantPlan(ctx, identityCreateSignupSource)
	user := &User{
		Email:        email,
		Role:         RoleUser,
		Status:       StatusActive,
		Concurrency:  plan.Concurrency,
		SignupSource: identityCreateSignupSource,
	}
	if s.settingService != nil {
		user.RPMLimit = s.settingService.GetDefaultUserRPMLimit(ctx)
	}
	if grant == IdentityGrantSignup {
		user.Balance = plan.Balance
	}
	password, err := randomHexString(32)
	if err != nil {
		return nil, false, ErrServiceUnavailable
	}
	if err := user.SetPassword(password); err != nil {
		return nil, false, fmt.Errorf("hash password: %w", err)
	}

	if err := s.createIdentityBoundUser(ctx, user, identity, staleOwner); err != nil {
		if errors.Is(err, ErrEmailExists) || dbent.IsConstraintError(err) {
			// Another call bound the identity first (a sign-in, or the same request
			// twice): that account is the answer. Otherwise the e-mail is someone
			// else's.
			if again, _, lookupErr := s.oidcIdentityOwner(ctx, identity); lookupErr == nil && again != nil {
				return again, false, nil
			}
			if errors.Is(err, ErrEmailExists) {
				return nil, false, ErrEmailExists
			}
		}
		return nil, false, err
	}

	if grant == IdentityGrantSignup && s.defaultSubAssigner != nil {
		for _, item := range plan.Subscriptions {
			if _, _, err := s.defaultSubAssigner.AssignOrExtendSubscription(ctx, &AssignSubscriptionInput{
				UserID:       user.ID,
				GroupID:      item.GroupID,
				ValidityDays: item.ValidityDays,
				Notes:        "auto assigned by signup defaults",
			}); err != nil {
				logger.LegacyPrintf("service.admin", "identity create: default subscription not assigned: user_id=%d group_id=%d err=%v", user.ID, item.GroupID, err)
			}
		}
	}
	if err := snapshotUserPlatformQuotaDefaults(ctx, s.userPlatformQuotaRepo, user.ID, plan.PlatformQuotas); err != nil {
		logger.LegacyPrintf("service.admin", "identity create: platform quota defaults not applied: user_id=%d err=%v (fail-open)", user.ID, err)
	}
	logger.LegacyPrintf("service.admin", "identity create: user_id=%d grant=%s subscriptions=%d", user.ID, grant, len(plan.Subscriptions))
	return user, true, nil
}

// oidcIdentityOwner answers the account bound to the identity, or nil. staleOwner is
// the id the identity is still bound to when that account was deleted (0 otherwise):
// the new account takes the identity over.
func (s *adminServiceImpl) oidcIdentityOwner(ctx context.Context, identity PendingAuthIdentityKey) (*User, int64, error) {
	ownerID, err := FindAuthIdentityOwnerID(ctx, s.entClient, identity)
	if err != nil || ownerID <= 0 {
		return nil, 0, err
	}
	owner, err := s.GetUser(ctx, ownerID)
	if errors.Is(err, ErrUserNotFound) {
		return nil, ownerID, nil
	}
	if err != nil {
		return nil, 0, err
	}
	return owner, 0, nil
}

// createIdentityBoundUser writes the account, binds the identity to it and records
// its OIDC first-bind defaults as given, all in one transaction.
func (s *adminServiceImpl) createIdentityBoundUser(ctx context.Context, user *User, identity PendingAuthIdentityKey, staleOwner int64) error {
	tx, err := s.entClient.Tx(ctx)
	if err != nil {
		return fmt.Errorf("begin identity create transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)

	if err := s.userRepo.Create(txCtx, user); err != nil {
		return err
	}
	client := tx.Client()
	if staleOwner > 0 {
		if _, err := client.AuthIdentity.Update().
			Where(
				authidentity.UserIDEQ(staleOwner),
				authidentity.ProviderTypeEQ(identity.ProviderType),
				authidentity.ProviderKeyEQ(identity.ProviderKey),
				authidentity.ProviderSubjectEQ(identity.ProviderSubject),
			).
			SetUserID(user.ID).
			Save(txCtx); err != nil {
			return fmt.Errorf("move auth identity: %w", err)
		}
	} else {
		if _, err := client.AuthIdentity.Create().
			SetUserID(user.ID).
			SetProviderType(identity.ProviderType).
			SetProviderKey(identity.ProviderKey).
			SetProviderSubject(identity.ProviderSubject).
			SetIssuer(identity.ProviderKey).
			SetVerifiedAt(time.Now().UTC()).
			SetMetadata(map[string]any{"source": "admin_identity_create"}).
			Save(txCtx); err != nil {
			return err
		}
	}
	if err := client.Driver().Exec(
		txCtx,
		`INSERT INTO user_provider_default_grants (user_id, provider_type, grant_reason)
VALUES ($1, $2, $3)
ON CONFLICT (user_id, provider_type, grant_reason) DO NOTHING`,
		[]any{user.ID, identity.ProviderType, "first_bind"},
		nil,
	); err != nil {
		return fmt.Errorf("record first bind provider grant: %w", err)
	}
	return tx.Commit()
}
