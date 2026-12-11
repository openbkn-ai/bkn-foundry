// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"gorm.io/gorm"
)

type testAccountPolicy struct {
	deadlines map[string]time.Time
	writeErr  error
}

func (*testAccountPolicy) Name() string              { return "account-access-policy" }
func (*testAccountPolicy) Initialize(*gorm.DB) error { return nil }
func (*testAccountPolicy) CanManage() bool           { return true }

func (p *testAccountPolicy) AllowsAccount(_ *gorm.DB, id string) (bool, error) {
	at, found := p.deadlines[id]
	return !found || time.Now().Before(at), nil
}

func (*testAccountPolicy) ParseDeadline(_, raw json.RawMessage, _ time.Time) (bool, *time.Time, error) {
	var deadline *time.Time
	err := json.Unmarshal(raw, &deadline)
	return true, deadline, err
}

func (p *testAccountPolicy) Deadline(_ *gorm.DB, id string) (*time.Time, error) {
	at, found := p.deadlines[id]
	if !found {
		return nil, nil
	}
	return &at, nil
}

func (p *testAccountPolicy) Deadlines(_ *gorm.DB, ids []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time, len(ids))
	for _, id := range ids {
		if at, found := p.deadlines[id]; found {
			out[id] = at
		}
	}
	return out, nil
}

func (p *testAccountPolicy) SetDeadline(_ *gorm.DB, id string, expiry *time.Time) error {
	if p.writeErr != nil {
		return p.writeErr
	}
	if expiry != nil {
		p.deadlines[id] = *expiry
	} else {
		delete(p.deadlines, id)
	}
	return nil
}

func TestCreateTimedUserRollsBackWhenExpiryWriteFails(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	policy := &testAccountPolicy{
		deadlines: make(map[string]time.Time),
		writeErr:  errors.New("expiry write failed"),
	}
	if err := db.Use(policy); err != nil {
		t.Fatal(err)
	}
	response := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/users", map[string]any{
		"id": "temporary-user", "account": "temporary", "password": "temporary-123!",
		"expires_at": time.Now().Add(time.Hour),
	})
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("create: %d %s", response.Code, response.Body.String())
	}
	var count int64
	if err := db.Model(&model.User{}).Where("id = ?", "temporary-user").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("creation and expiry must be atomic, got %d users, err=%v", count, err)
	}
}

func TestAdminReadsExpiredAccount(t *testing.T) {
	r, enforcer, db, _ := newAdminServer(t)
	user := model.User{ID: "temporary-user", Account: "temporary", Enabled: true, Source: model.SourceLocal}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	policy := &testAccountPolicy{deadlines: map[string]time.Time{}}
	if err := db.Use(policy); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.Grant(user.ID, "*", "*"); err != nil {
		t.Fatal(err)
	}
	check := map[string]any{
		"accessor_id": user.ID,
		"checks": []map[string]any{{
			"resource":  map[string]string{"type": "knowledge_network", "id": "network-1"},
			"operation": "view_detail",
		}},
	}
	response := adminReq(t, r, http.MethodPost, "/api/safe/v1/authz/checks", check)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"allowed":true`) {
		t.Fatalf("expected granted access before expiry: %d %s", response.Code, response.Body.String())
	}
	policy.deadlines[user.ID] = time.Now().Add(-time.Second)
	for _, path := range []string{"/api/safe/v1/admin/users/temporary-user", "/api/safe/v1/admin/users?account=temporary"} {
		response := adminReq(t, r, http.MethodGet, path, nil)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"expired"`) {
			t.Fatalf("expected expired status: %d %s", response.Code, response.Body.String())
		}
	}
	response = tokReq(t, r, http.MethodGet, "/api/safe/v1/me", nil, user.ID)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("active token for expired account: %d %s", response.Code, response.Body.String())
	}
	response = adminReq(t, r, http.MethodPost, "/api/safe/v1/authz/checks", check)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"allowed":false`) {
		t.Fatalf("authorization granted for expired account: %d %s", response.Code, response.Body.String())
	}
}

func TestValidityFieldsRejectedWhenPolicyMissing(t *testing.T) {
	r, _, db, _ := newAdminServer(t)
	for _, body := range []map[string]any{
		{"account": "temporary", "password": "temporary-123!", "validity_days": 7},
		{"account": "temporary", "password": "temporary-123!", "expires_at": nil},
	} {
		response := adminReq(t, r, http.MethodPost, "/api/safe/v1/admin/users", body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("expected rejected create: %d %s", response.Code, response.Body.String())
		}
	}
	var count int64
	if err := db.Model(&model.User{}).Where("account = ?", "temporary").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unexpected created account: count=%d err=%v", count, err)
	}
	response := adminReq(t, r, http.MethodPut, "/api/safe/v1/admin/users/"+adminSub, map[string]any{
		"name": "changed", "validity_days": 7,
	})
	if response.Code != http.StatusBadRequest {
		t.Fatalf("expected rejected update: %d %s", response.Code, response.Body.String())
	}
	var admin model.User
	if err := db.First(&admin, "id = ?", adminSub).Error; err != nil || admin.Name == "changed" {
		t.Fatalf("unexpected updated account: %+v err=%v", admin, err)
	}
}
