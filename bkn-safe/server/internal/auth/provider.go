// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package auth

import (
	"context"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// ClientType values for the introspect ext.client_type claim (lib enum).
const (
	ClientTypeWeb = "web"
)

// VisitorType values for the introspect ext.visitor_type claim. The lib maps
// "realname" -> user; the legacy identity service emits "realname" for human
// users (verified from live introspection), so bkn-safe does the same.
const (
	VisitorTypeRealname  = "realname"
	VisitorTypeAnonymous = "anonymous"
)

// ExtClaims builds the introspect `ext` object hydra surfaces from
// session.access_token. For a human (user) login all five fields must be
// present or the bkn-comm-go introspect parser panics (unchecked type
// assertions) — see the contract freeze §1.
func ExtClaims(u *model.User, loginIP, clientType string) map[string]any {
	if clientType == "" {
		clientType = ClientTypeWeb
	}
	accountType := string(u.AccountType)
	if accountType == "" {
		accountType = string(model.AccountTypeOther)
	}
	return map[string]any{
		"visitor_type": VisitorTypeRealname,
		"login_ip":     loginIP,
		"udid":         "", // Legacy identity tokens carry an empty udid (captured)
		"account_type": accountType,
		"client_type":  clientType,
	}
}

// OIDC scopes that release standard profile claims in the ID token and at
// /userinfo (OpenID Connect Core §5.4).
const (
	ScopeProfile = "profile"
	ScopeEmail   = "email"
	ScopePhone   = "phone"
)

// IDTokenClaims builds the claims hydra puts in the ID token and serves at
// /userinfo for the granted scopes. Claims are released only for the scope
// that covers them, and empty values are left out. This never touches the
// access-token ext contract above.
//
// No *_verified claim is sent: the local user store verifies neither email
// nor telephone. phone_number is the stored value as is, not normalized to
// E.164.
func IDTokenClaims(u *model.User, grantedScope []string) map[string]any {
	claims := map[string]any{}
	for _, s := range grantedScope {
		switch s {
		case ScopeProfile:
			if u.Name != "" {
				claims["name"] = u.Name
			}
			if u.Account != "" {
				claims["preferred_username"] = u.Account
			}
			if !u.UpdatedAt.IsZero() {
				claims["updated_at"] = u.UpdatedAt.Unix()
			}
		case ScopeEmail:
			if u.Email != "" {
				claims["email"] = u.Email
			}
		case ScopePhone:
			if u.Telephone != "" {
				claims["phone_number"] = u.Telephone
			}
		}
	}
	return claims
}

// Provider orchestrates the hydra login & consent flow against the local user
// store. It is the heart of bkn-safe's authentication.
type Provider struct {
	auth  Authenticator
	hydra *HydraAdmin
	users UserLookup
}

// UserLookup fetches a user by ID (subject) — needed at consent time to build
// the ext claims for the already-authenticated subject — and updates a user's
// password (the change-password flow).
type UserLookup interface {
	ByID(ctx context.Context, id string) (*model.User, error)
	SetPassword(ctx context.Context, userID, password string) error
}

type accountLookup interface {
	ByAccount(context.Context, string) (*model.User, error)
}

// NewProvider wires the provider.
func NewProvider(auth Authenticator, hydra *HydraAdmin, users UserLookup) *Provider {
	return &Provider{auth: auth, hydra: hydra, users: users}
}

// AccessActor resolves a known account only for the private access-fact
// producer. Unknown accounts intentionally return nil so they cannot become an
// anonymous user-visible log record.
func (p *Provider) AccessActor(ctx context.Context, account string) *model.User {
	if p == nil || p.users == nil {
		return nil
	}
	lookup, ok := p.users.(accountLookup)
	if !ok {
		return nil
	}
	user, err := lookup.ByAccount(ctx, account)
	if err != nil {
		return nil
	}
	return user
}

// Login verifies credentials and accepts the hydra login, returning hydra's
// redirect target. On bad credentials it returns ErrInvalidCredentials. When the
// user must change their password first it returns ErrMustChangePassword without
// accepting the login — the caller drives the change-password flow.
func (p *Provider) Login(ctx context.Context, challenge, account, password string, remember bool) (redirectTo string, user *model.User, err error) {
	u, err := p.auth.Verify(ctx, account, password)
	if err != nil {
		return "", nil, err
	}
	if u.Source == model.SourceLocal && u.MustChangePassword {
		return "", nil, ErrMustChangePassword
	}
	redirectTo, err = p.hydra.AcceptLogin(ctx, challenge, u.ID, remember)
	if err != nil {
		return "", nil, err
	}
	return redirectTo, u, nil
}

// ChangePassword re-verifies the current password, sets the new one (clearing
// MustChangePassword), then accepts the hydra login — completing a forced
// first-login change in one step. There is no server session, so the old
// password is re-entered and re-verified rather than trusted from the prior
// login POST. Returns hydra's redirect target.
func (p *Provider) ChangePassword(ctx context.Context, challenge, account, oldPassword, newPassword string, remember bool) (redirectTo string, user *model.User, err error) {
	u, err := p.auth.Verify(ctx, account, oldPassword)
	if err != nil {
		return "", nil, err
	}
	if u.Source != model.SourceLocal {
		return "", nil, ErrInvalidCredentials
	}
	if err := p.users.SetPassword(ctx, u.ID, newPassword); err != nil {
		return "", nil, err
	}
	redirectTo, err = p.hydra.AcceptLogin(ctx, challenge, u.ID, remember)
	if err != nil {
		return "", nil, err
	}
	return redirectTo, u, nil
}

// ConsentInfo returns the consent request (client + requested scope) for
// rendering the consent page.
func (p *Provider) ConsentInfo(ctx context.Context, challenge string) (*ConsentRequest, error) {
	return p.hydra.GetConsent(ctx, challenge)
}

// Consent grants the requested scope and injects the ext claims for the
// already-authenticated subject. Returns hydra's redirect target.
func (p *Provider) Consent(ctx context.Context, challenge, loginIP, clientType string, remember bool) (redirectTo string, err error) {
	cr, err := p.hydra.GetConsent(ctx, challenge)
	if err != nil {
		return "", err
	}
	u, err := p.users.ByID(ctx, cr.Subject)
	if err != nil {
		return "", err
	}
	if !u.Enabled {
		return "", ErrUserDisabled
	}
	if policy, ok := p.users.(interface {
		CheckAccountAccess(context.Context, string) error
	}); ok {
		if err := policy.CheckAccountAccess(ctx, u.ID); err != nil {
			return "", err
		}
	}
	ext := ExtClaims(u, loginIP, clientType)
	return p.hydra.AcceptConsent(ctx, cr, ext, IDTokenClaims(u, cr.RequestedScope), remember)
}

// RejectConsent denies the consent request, returning hydra's redirect target.
func (p *Provider) RejectConsent(ctx context.Context, challenge string) (string, error) {
	return p.hydra.RejectConsent(ctx, challenge)
}
