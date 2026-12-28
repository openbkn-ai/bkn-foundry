// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package driveradapters

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	omock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/mock"
)

// A record holds the executor's account ID and type; the logs used to be returned that way, so
// pages showed an ID where the person's name belongs.
func TestActionLogsNameTheirExecutors(t *testing.T) {
	visitor := hydra.Visitor{ID: "reader", Type: hydra.VisitorType_User}
	directory := map[string]string{"user-1": "Lin", "app-1": "Nightly job"}
	person := interfaces.AccountInfo{ID: "user-1", Type: "user"}
	app := interfaces.AccountInfo{ID: "app-1", Type: "app"}
	removed := interfaces.AccountInfo{ID: "user-gone", Type: "user"}

	for _, directoryErr := range []error{nil, errors.New("directory is down")} {
		for _, internal := range []bool{false, true} {
			setup := func(t *testing.T) (*restHandler, *omock.MockActionLogsService) {
				ctrl := gomock.NewController(t)
				logs := omock.NewMockActionLogsService(ctrl)
				models := omock.NewMockOntologyManagerAccess(ctrl)
				// One read of the directory names a whole page.
				models.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Times(1).
					DoAndReturn(func(_ context.Context, accounts []*interfaces.AccountInfo) error {
						if directoryErr != nil {
							return directoryErr
						}
						for _, account := range accounts {
							account.Name = directory[account.ID]
						}
						return nil
					})
				return &restHandler{als: logs, oma: models, actionReadPermissions: &actionLogReadPermissionStub{}}, logs
			}
			want := func(account interfaces.AccountInfo) interfaces.AccountInfo {
				if directoryErr == nil {
					account.Name = directory[account.ID]
				}
				return account
			}
			read := func(t *testing.T, path string, call func(*gin.Context), into any) {
				t.Helper()
				c, w := actionLogReadContext(path)
				call(c)
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
				}
				if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
					t.Fatal(err)
				}
			}
			name := map[bool]string{false: "public", true: "internal"}[internal]
			if directoryErr != nil {
				name += " without the directory"
			}

			t.Run("list "+name, func(t *testing.T) {
				r, logs := setup(t)
				logs.EXPECT().QueryExecutions(gomock.Any(), gomock.Any()).Return(&interfaces.ActionExecutionList{
					Entries: []interfaces.ActionExecution{{ID: "1", Executor: person}, {ID: "2", Executor: app},
						{ID: "3", Executor: removed}, {ID: "4", Executor: person}, {ID: "5"}}}, nil)
				var got interfaces.ActionExecutionList
				read(t, "/knowledge-networks/kn-1/action-logs",
					func(c *gin.Context) { r.QueryActionLogs(c, visitor, internal) }, &got)
				for i, account := range []interfaces.AccountInfo{person, app, removed, person, {}} {
					if got.Entries[i].Executor != want(account) {
						t.Errorf("entry %d executor = %#v, want %#v", i, got.Entries[i].Executor, want(account))
					}
				}
			})
			t.Run("detail "+name, func(t *testing.T) {
				r, logs := setup(t)
				logs.EXPECT().GetExecution(gomock.Any(), gomock.Any()).
					Return(&interfaces.ActionExecution{ID: "1", Executor: person}, nil)
				var got interfaces.ActionExecution
				read(t, "/knowledge-networks/kn-1/action-logs/exec-1",
					func(c *gin.Context) { r.GetActionLog(c, visitor, internal) }, &got)
				if got.Executor != want(person) {
					t.Errorf("executor = %#v, want %#v", got.Executor, want(person))
				}
			})
		}
	}
}
