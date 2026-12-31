// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/database"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/directory"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"gorm.io/gorm"
)

func peopleRouter(t *testing.T) (*gin.Engine, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	dir := directory.New(db)
	registerPeople(r.Group("/api/safe/v1"), dir)
	registerUserContacts(r, dir)
	return r, db
}

func TestPeopleSearch(t *testing.T) {
	r, db := peopleRouter(t)
	db.Create(&model.Department{ID: "d1", Name: "Purchasing"})
	db.Create(&model.UserDepartment{UserID: "u1", DepartmentID: "d1"})
	db.Create(&model.User{ID: "u1", Account: "sam_1", Name: "Sam", Email: "sam@example.com", Enabled: true, AccountType: model.AccountTypeOther})
	db.Create(&model.User{ID: "u2", Account: "samX1", Name: "Other Sam", Enabled: true, AccountType: model.AccountTypeOther})
	db.Create(&model.User{ID: "u3", Account: "sam_3", Name: "Gone", AccountType: model.AccountTypeOther})
	db.Create(&model.User{ID: "a1", Account: "sam_app", Name: "Sam App", Enabled: true, AccountType: model.AccountTypeApp})
	search := func(q string) []string {
		w := do(t, r, http.MethodGet, "/api/safe/v1/people?q="+url.QueryEscape(q), nil)
		var body struct {
			Entries []directory.Person `json:"entries"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("search %q status=%d body=%s", q, w.Code, w.Body.String())
		}
		ids := []string{}
		for _, person := range body.Entries {
			ids = append(ids, person.ID)
		}
		return ids
	}
	// Enabled people only, matched by account or name.
	if ids := search("sam"); fmt.Sprint(ids) != "[u2 u1]" {
		t.Fatalf("sam %v", ids)
	}
	if ids := search("Other"); fmt.Sprint(ids) != "[u2]" {
		t.Fatalf("name %v", ids)
	}
	// Wildcards are literal text.
	if ids := search("m_"); fmt.Sprint(ids) != "[u1]" {
		t.Fatalf("underscore %v", ids)
	}
	if ids := search("%"); len(ids) != 0 {
		t.Fatalf("percent %v", ids)
	}
	w := do(t, r, http.MethodGet, "/api/safe/v1/people?q=sam_1", nil)
	if want := `{"entries":[{"id":"u1","name":"Sam","account":"sam_1","departments":["Purchasing"]}]}`; w.Body.String() != want {
		t.Fatalf("body %s", w.Body.String())
	}
	if w = do(t, r, http.MethodGet, "/api/safe/v1/people?q=%20", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("empty query status=%d", w.Code)
	}
	for i := range 25 {
		id := fmt.Sprintf("many-%02d", i)
		db.Create(&model.User{ID: id, Account: id, Enabled: true, AccountType: model.AccountTypeOther})
	}
	w = do(t, r, http.MethodGet, "/api/safe/v1/people?q=many&limit=100", nil)
	var body struct {
		Entries []directory.Person `json:"entries"`
	}
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Entries) != directory.MaxPeople {
		t.Fatalf("limit: %d entries", len(body.Entries))
	}
	// Accounts the policy has locked take no place in the answer.
	locked := &testAccountPolicy{deadlines: map[string]time.Time{}}
	for i := range 10 {
		locked.deadlines[fmt.Sprintf("many-%02d", i)] = time.Now().Add(-time.Hour)
	}
	if err := db.Use(locked); err != nil {
		t.Fatal(err)
	}
	w = do(t, r, http.MethodGet, "/api/safe/v1/people?q=many&limit=10", nil)
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Entries) != 10 || body.Entries[0].ID != "many-10" {
		t.Fatalf("locked accounts: %s", w.Body.String())
	}
}

type feishuAccounts map[string]string

func (feishuAccounts) Name() string              { return "external-contact-accounts" }
func (feishuAccounts) Initialize(*gorm.DB) error { return nil }
func (f feishuAccounts) ContactAccounts(*gorm.DB, string, []string) (map[string]string, error) {
	return f, nil
}

func TestUserContacts(t *testing.T) {
	r, db := peopleRouter(t)
	db.Create(&model.User{ID: "u1", Account: "sam", Name: "Sam", Email: "sam@example.com", Enabled: true})
	db.Create(&model.User{ID: "u2", Account: "lee"})
	w := do(t, r, http.MethodPost, "/api/safe/in/v1/users/contacts", map[string]any{"ids": []string{"u1", "u2", "unknown"}})
	want := `{"entries":[{"id":"u1","name":"Sam","email":"sam@example.com","feishu_user_id":null,"enabled":true},` +
		`{"id":"u2","name":null,"email":null,"feishu_user_id":null,"enabled":false}]}`
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	// The identity extension knows the Feishu accounts.
	if err := db.Use(feishuAccounts{"u2": "fs-lee"}); err != nil {
		t.Fatal(err)
	}
	w = do(t, r, http.MethodPost, "/api/safe/in/v1/users/contacts", map[string]any{"ids": []string{"u2"}})
	if want = `{"entries":[{"id":"u2","name":null,"email":null,"feishu_user_id":"fs-lee","enabled":false}]}`; w.Body.String() != want {
		t.Fatalf("with the extension: %s", w.Body.String())
	}
	w = do(t, r, http.MethodPost, "/api/safe/in/v1/users/contacts", map[string]any{"ids": make([]string, maxContactIDs+1)})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("too many ids status=%d", w.Code)
	}
}
