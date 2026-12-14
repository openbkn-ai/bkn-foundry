// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package permissionrequest

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/notify"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/authz"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/database"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// liveness answers whether the request's resource still exists.
type liveness struct{ deleted atomic.Bool }

func (l *liveness) Exists(context.Context, string, string) (bool, error) {
	return !l.deleted.Load(), nil
}

type notifyFixture struct {
	db       *gorm.DB
	service  *Service
	recorder *notify.Recorder
	liveness *liveness
}

// newNotifyFixture has a requester and two reviewers who can both decide on
// knowledge network r-1.
func newNotifyFixture(t *testing.T) notifyFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	enforcer, err := authz.New(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []model.User{
		{ID: "requester", Account: "zhang", Name: "张三", Enabled: true},
		{ID: "reviewer-one", Account: "reviewer-one", Enabled: true},
		{ID: "reviewer-two", Account: "reviewer-two", Enabled: true},
	} {
		if err := db.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, reviewer := range []string{"reviewer-one", "reviewer-two"} {
		if err := enforcer.GrantCommunityBundle(reviewer, "knowledge_network", "r-1", authz.AuthoritySourceAdminAuthz); err != nil {
			t.Fatal(err)
		}
	}
	live := &liveness{}
	service := New(db, enforcer, live)
	recorder := notify.NewRecorder(NotifySource)
	service.SetNotifier(recorder)
	return notifyFixture{db: db, service: service, recorder: recorder, liveness: live}
}

func (f notifyFixture) create(t *testing.T) *model.PermissionRequest {
	t.Helper()
	req, _, err := f.service.Create(t.Context(), CreateInput{RequesterID: "requester", ResourceType: "knowledge_network",
		ResourceID: "r-1", ResourceName: "订单网络", Operation: authz.ActFullBusinessAccess, Reason: "missing access"})
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestNewRequestRemindsEachReviewerOnce(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)
	f.create(t) // a retry of the same request

	published := f.recorder.Published()
	if len(published) != 1 {
		t.Fatalf("published %d notifications, want 1: %+v", len(published), published)
	}
	n := published[0]
	if n.Kind != "bkn-safe.permission_request.created" || n.DedupKey != req.ID+":created" || !n.TodoReminder {
		t.Errorf("notification = %+v", n)
	}
	if fmt.Sprint(n.Recipients) != "[reviewer-one reviewer-two]" {
		t.Errorf("recipients = %v, want both reviewers and not the requester", n.Recipients)
	}
	if n.FallbackTitle != "张三 申请 订单网络 的权限" || n.Params["requester_name"] != "张三" || n.Params["resource_name"] != "订单网络" {
		t.Errorf("title %q, params %v", n.FallbackTitle, n.Params)
	}
	want := "/account/permission-requests?tab=todo&order_type=permission&request_id=" + req.ID
	if n.Link != want || n.Actions[0].ID != "review" || n.Actions[0].Link != want {
		t.Errorf("link %q, actions %+v", n.Link, n.Actions)
	}
}

func TestRejectionsCloseOneReviewerThenEveryone(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)

	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-one", Decision: "reject"}); err != nil {
		t.Fatal(err)
	}
	closed := f.recorder.Closed()
	if len(closed) != 1 || fmt.Sprint(closed[0].Recipients) != "[reviewer-one]" {
		t.Fatalf("after the first rejection closed = %+v, want reviewer-one only", closed)
	}
	if got := len(f.recorder.Published()); got != 1 {
		t.Fatalf("the requester was told before the request ended (%d notifications)", got)
	}

	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-two", Decision: "reject"}); err != nil {
		t.Fatal(err)
	}
	closed = f.recorder.Closed()
	if len(closed) != 2 || closed[1].Recipients != nil || closed[1].DedupKey != req.ID+":created" {
		t.Fatalf("after the last rejection closed = %+v, want everyone", closed)
	}
	result := f.recorder.Published()[1]
	if result.Kind != "bkn-safe.permission_request.rejected" || fmt.Sprint(result.Recipients) != "[requester]" ||
		result.FallbackTitle != "权限申请已驳回：订单网络" || result.TodoReminder {
		t.Errorf("result = %+v", result)
	}
	if result.Link != "/account/permission-requests?tab=mine&order_type=permission&request_id="+req.ID {
		t.Errorf("result link = %q", result.Link)
	}
}

func TestApprovalClosesTheReminderAndTellsTheRequester(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)
	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-two", Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	closed := f.recorder.Closed()
	if len(closed) != 1 || closed[0].Recipients != nil {
		t.Fatalf("closed = %+v, want everyone", closed)
	}
	published := f.recorder.Published()
	if len(published) != 2 || published[1].Kind != "bkn-safe.permission_request.granted" || published[1].DedupKey != req.ID+":granted" {
		t.Fatalf("published = %+v", published)
	}
}

func TestWithdrawalOnlyClosesTheReminder(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)
	if _, err := f.service.Cancel(t.Context(), req.ID, "requester"); err != nil {
		t.Fatal(err)
	}
	if closed := f.recorder.Closed(); len(closed) != 1 || closed[0].Recipients != nil {
		t.Fatalf("closed = %+v, want everyone", closed)
	}
	if got := len(f.recorder.Published()); got != 1 {
		t.Errorf("published %d notifications, want only the reminder", got)
	}
}

func TestDeletedResourceFoundByAReadEndsTheRequestOnce(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)
	f.liveness.deleted.Store(true)

	got, err := f.service.Get(t.Context(), req.ID)
	if err != nil || got.Status != StatusResourceDeleted {
		t.Fatalf("Get() = %+v, %v", got, err)
	}
	if _, err := f.service.Get(t.Context(), req.ID); err != nil {
		t.Fatal(err)
	}
	published := f.recorder.Published()
	if len(published) != 2 || published[1].Kind != "bkn-safe.permission_request.resource_deleted" {
		t.Fatalf("published = %+v, want one resource_deleted after the reminder", published)
	}
	if closed := f.recorder.Closed(); len(closed) != 1 || closed[0].Recipients != nil {
		t.Fatalf("closed = %+v", closed)
	}
}

// A decision inside Decide that finds the resource deleted rolls back; it
// must not tell anyone, as the request did not change.
func TestDecisionOnADeletedResourceTellsNobody(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)
	f.liveness.deleted.Store(true)
	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-one", Decision: "approve"}); err != ErrResourceDeleted {
		t.Fatalf("Decide() = %v, want ErrResourceDeleted", err)
	}
	if got := len(f.recorder.Published()); got != 1 || len(f.recorder.Closed()) != 0 {
		t.Fatalf("published %d, closed %d; want the reminder only", got, len(f.recorder.Closed()))
	}
}

// A read that loaded the request before a decision must not turn the decided
// request into resource_deleted.
func TestStaleReadDoesNotOverwriteADecision(t *testing.T) {
	f := newNotifyFixture(t)
	req := f.create(t)
	var stale model.PermissionRequest
	if err := f.db.First(&stale, "id = ?", req.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-one", Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	f.liveness.deleted.Store(true)

	ended, err := f.service.refreshResourceLiveness(t.Context(), f.db, &stale)
	if err != nil || ended {
		t.Fatalf("refresh = %v, %v; want no change", ended, err)
	}
	if stale.Status != StatusGranted {
		t.Errorf("stale copy status = %s, want the stored granted", stale.Status)
	}
	var stored model.PermissionRequest
	if err := f.db.First(&stored, "id = ?", req.ID).Error; err != nil || stored.Status != StatusGranted {
		t.Fatalf("stored = %s, %v; want granted", stored.Status, err)
	}
}

func TestNotificationsOff(t *testing.T) {
	f := newNotifyFixture(t)
	f.service.SetNotifier(nil)
	req := f.create(t)
	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-one", Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if len(f.recorder.Published()) != 0 {
		t.Fatal("published while notifications are off")
	}
}

func TestEnglishDefaultLanguage(t *testing.T) {
	previous := i18n.DefaultLanguage
	i18n.DefaultLanguage = i18n.AmericanEnglish
	t.Cleanup(func() { i18n.DefaultLanguage = previous })
	f := newNotifyFixture(t)
	req := f.create(t)
	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-one", Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	published := f.recorder.Published()
	if len(published) != 2 {
		t.Fatalf("published = %+v", published)
	}
	if got := published[0].FallbackTitle + " | " + published[0].Actions[0].FallbackLabel; got != "张三 requests access to 订单网络 | Review" {
		t.Errorf("reminder text = %q", got)
	}
	if got := published[1].FallbackTitle + " | " + published[1].Actions[0].FallbackLabel; got != "Access request approved: 订单网络 | View request" {
		t.Errorf("result text = %q", got)
	}
}

func TestAppAccountRequesterGetsNoResult(t *testing.T) {
	f := newNotifyFixture(t)
	if err := f.db.Model(&model.User{}).Where("id = ?", "requester").Update("account_type", model.AccountTypeApp).Error; err != nil {
		t.Fatal(err)
	}
	req := f.create(t)
	if _, err := f.service.Decide(t.Context(), req.ID, DecisionInput{ReviewerID: "reviewer-one", Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.recorder.Published()); got != 1 {
		t.Errorf("published %d notifications, want the reminder only", got)
	}
	if closed := f.recorder.Closed(); len(closed) != 1 {
		t.Errorf("closed = %+v, the reminder must still close", closed)
	}
}

func TestOperationsParamLeavesOutEmptyOperations(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{[]string{""}, ""},
		{nil, ""},
		{[]string{"view_detail", "", "query_data"}, "view_detail,query_data"},
	} {
		if got := operationsParam(tc.in); got != tc.want {
			t.Errorf("operationsParam(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
