// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package executiongrant

import (
	"context"
	"errors"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

func standingRequest() StandingRequest {
	return StandingRequest{ID: "standing-1", DelegatorID: "owner", KnID: "kn-1", AgentID: "studio_smart_qa",
		PurposeID: "schedule-1", TTLSeconds: 1800}
}

func exchangeRequest(id string) ExchangeRequest {
	return ExchangeRequest{ID: id, ProjectID: "assistant", RunID: id, TTLSeconds: 3600}
}

func TestExchangeStaysInsideTheStandingGrant(t *testing.T) {
	s, _, _, c, _ := fixture(t)
	ctx := context.Background()
	standing, err := s.IssueStanding(ctx, standingRequest())
	if err != nil {
		t.Fatal(err)
	}
	issued, err := s.Exchange(ctx, standing.ID, exchangeRequest("run-1"))
	if err != nil {
		t.Fatal(err)
	}
	if !issued.ExpiresAt.Equal(standing.ExpiresAt) {
		t.Fatalf("expires %v, standing grant %v", issued.ExpiresAt, standing.ExpiresAt)
	}
	v, err := s.Verify(ctx, issued.Credential)
	if err != nil || v.DelegatorID != "owner" || v.KnID != "kn-1" || v.AgentID != "studio_smart_qa" {
		t.Fatalf("verify %+v err=%v", v, err)
	}
	long := exchangeRequest("run-2")
	long.TTLSeconds = 3601
	if _, err = s.Exchange(ctx, standing.ID, long); !errors.Is(err, ErrInvalid) {
		t.Fatalf("over an hour: %v", err)
	}
	if _, err = s.Exchange(ctx, "unknown", exchangeRequest("run-3")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	c.at = standing.ExpiresAt
	if _, err = s.Exchange(ctx, standing.ID, exchangeRequest("run-4")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expired: %v", err)
	}
}

func TestExchangeChecksTheDelegatorAgain(t *testing.T) {
	s, db, p, _, _ := fixture(t)
	ctx := context.Background()
	if _, err := s.IssueStanding(ctx, standingRequest()); err != nil {
		t.Fatal(err)
	}
	p.allowed = false
	if _, err := s.Exchange(ctx, "standing-1", exchangeRequest("run-1")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("no permission: %v", err)
	}
	p.allowed = true
	db.Model(&model.User{}).Where("id = ?", "owner").Update("enabled", false)
	if _, err := s.Exchange(ctx, "standing-1", exchangeRequest("run-1")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("disabled: %v", err)
	}
}

func TestRevokeStandingEndsItsCredentials(t *testing.T) {
	s, _, _, _, _ := fixture(t)
	ctx := context.Background()
	if _, err := s.IssueStanding(ctx, standingRequest()); err != nil {
		t.Fatal(err)
	}
	issued, err := s.Exchange(ctx, "standing-1", exchangeRequest("run-1"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.RevokeStanding(ctx, "standing-1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.Verify(ctx, issued.Credential); !errors.Is(err, ErrForbidden) {
		t.Fatalf("credential after revoke: %v", err)
	}
	if _, err = s.Exchange(ctx, "standing-1", exchangeRequest("run-2")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("exchange after revoke: %v", err)
	}
	// An issue that arrives after its revoke does not bring it back.
	if err = s.RevokeStanding(ctx, "standing-2"); err != nil {
		t.Fatal(err)
	}
	late := standingRequest()
	late.ID = "standing-2"
	if _, err = s.IssueStanding(ctx, late); !errors.Is(err, ErrConflict) {
		t.Fatalf("late issue: %v", err)
	}
}
