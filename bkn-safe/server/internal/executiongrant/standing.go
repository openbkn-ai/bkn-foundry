// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package executiongrant

import (
	"context"
	"errors"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// MaxStandingTTL is how long a schedule may run before the person who set
	// it up has to renew it.
	MaxStandingTTL = 90 * 24 * time.Hour
	// MaxExchangeTTL is the longest a credential made from a standing grant lives.
	MaxExchangeTTL = time.Hour
)

// StandingRequest asks for a standing grant while the delegator is signed in.
// PurposeID names what it is for, such as a schedule.
type StandingRequest struct {
	ID          string `json:"id"`
	DelegatorID string `json:"delegator_id"`
	KnID        string `json:"kn_id"`
	AgentID     string `json:"agent_id"`
	PurposeID   string `json:"purpose_id"`
	TTLSeconds  int64  `json:"ttl_seconds"`
}

// Standing is a new standing grant. There is no credential.
type Standing struct {
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ExchangeRequest asks for the credential of one run of a standing grant. The
// delegator, network and Agent are the standing grant's.
type ExchangeRequest struct {
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	RunID      string `json:"run_id"`
	TTLSeconds int64  `json:"ttl_seconds"`
}

// IssueStanding records a standing grant. An id already used, revoked included,
// is a conflict.
func (s *Service) IssueStanding(ctx context.Context, r StandingRequest) (*Standing, error) {
	if len(r.ID) > 64 || !grantIDPattern.MatchString(r.ID) || !valid(r.DelegatorID, 64) || !valid(r.KnID, 128) ||
		!valid(r.AgentID, 128) || !valid(r.PurposeID, 128) ||
		r.TTLSeconds <= 0 || r.TTLSeconds > int64(MaxStandingTTL/time.Second) {
		return nil, ErrInvalid
	}
	if _, err := s.delegator(ctx, r.DelegatorID, r.KnID); err != nil {
		return nil, err
	}
	g := model.StandingGrant{ID: r.ID, DelegatorID: r.DelegatorID, KnID: r.KnID, AgentID: r.AgentID, PurposeID: r.PurposeID,
		ExpiresAt: s.now().Add(time.Duration(r.TTLSeconds) * time.Second).UTC(), Status: StatusActive}
	claim := s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&g)
	if claim.Error != nil {
		return nil, claim.Error
	}
	if claim.RowsAffected == 0 {
		return nil, ErrConflict
	}
	return &Standing{ID: g.ID, ExpiresAt: g.ExpiresAt}, nil
}

func (s *Service) standing(ctx context.Context, id string) (*model.StandingGrant, error) {
	var g model.StandingGrant
	if err := s.db.WithContext(ctx).First(&g, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &g, nil
}

// Exchange issues the execution grant of one run, checking the delegator again.
func (s *Service) Exchange(ctx context.Context, standingID string, r ExchangeRequest) (*Issued, error) {
	if r.TTLSeconds > int64(MaxExchangeTTL/time.Second) {
		return nil, ErrInvalid
	}
	g, err := s.standing(ctx, standingID)
	if err != nil {
		return nil, err
	}
	if g.Status != StatusActive || !s.now().Before(g.ExpiresAt) {
		return nil, ErrForbidden
	}
	// The delegator has not signed in since, possibly for months: an account
	// past its deadline gets nothing new.
	active, err := identity.AccountAccess(s.db.WithContext(ctx), g.DelegatorID)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, ErrForbidden
	}
	return s.issue(ctx, IssueRequest{ID: r.ID, ProjectID: r.ProjectID, RunID: r.RunID, DelegatorID: g.DelegatorID,
		KnID: g.KnID, AgentID: g.AgentID, TTLSeconds: r.TTLSeconds}, g)
}

// RevokeStanding ends a standing grant and every credential made from it. Like
// Revoke it leaves a tombstone for an id not issued yet.
func (s *Service) RevokeStanding(ctx context.Context, id string) error {
	if len(id) > 64 || !grantIDPattern.MatchString(id) {
		return ErrInvalid
	}
	db := s.db.WithContext(ctx)
	tombstone := model.StandingGrant{ID: id, Status: StatusRevoked, ExpiresAt: s.now().UTC()}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&tombstone).Error; err != nil {
		return err
	}
	return db.Model(&model.StandingGrant{}).Where("id = ?", id).Update("status", StatusRevoked).Error
}
