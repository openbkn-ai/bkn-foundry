// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package bkn_backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	binterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
	blogics "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	bpermission "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// fakeVersions resolves every read to a versioned draft and answers the read-end checks in turn.
type fakeVersions struct {
	binterfaces.KNVersionService
	resolved  []*binterfaces.KNBranchRequest
	readEnds  []error
	readCalls int
}

func (f *fakeVersions) ResolveBranch(_ context.Context, _ string, req binterfaces.KNBranchRequest) (*binterfaces.KNResolvedBranch, error) {
	f.resolved = append(f.resolved, &req)
	return &binterfaces.KNResolvedBranch{Branch: binterfaces.DRAFT_BRANCH, Version: binterfaces.DRAFT_BRANCH,
		Versioned: true, DraftRevision: int64(len(f.resolved) + 6)}, nil
}

func (f *fakeVersions) CheckReadEnd(context.Context, string, *binterfaces.KNResolvedBranch) error {
	f.readCalls++
	if len(f.readEnds) == 0 {
		return nil
	}
	err := f.readEnds[0]
	f.readEnds = f.readEnds[1:]
	return err
}

type fixture struct {
	access *Access
	kns    *bmock.MockKNService
	ots    *bmock.MockObjectTypeService
	cqs    *bmock.MockCypherQueryService
}

func newFixture(t *testing.T, kvs binterfaces.KNVersionService) fixture {
	t.Setenv("I18N_MODE_UT", "true")
	ctrl := gomock.NewController(t)
	f := fixture{
		kns: bmock.NewMockKNService(ctrl),
		ots: bmock.NewMockObjectTypeService(ctrl),
		cqs: bmock.NewMockCypherQueryService(ctrl),
	}
	f.access = &Access{
		kns: f.kns, ots: f.ots, rts: bmock.NewMockRelationTypeService(ctrl), cqs: f.cqs,
		kvs:                func() binterfaces.KNVersionService { return kvs },
		versioningEntitled: func() bool { return kvs != nil },
		ats:                func() binterfaces.ActionTypeService { return nil },
		modelingEntitled:   func() bool { return false },
	}
	return f
}

func callerContext() context.Context {
	return context.WithValue(context.Background(), interfaces.ACCOUNT_INFO_KEY,
		interfaces.AccountInfo{ID: "user-1", Type: "user"})
}

func TestGetObjectTypeReadsAsTheCallerAndConverts(t *testing.T) {
	f := newFixture(t, &fakeVersions{})
	f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", binterfaces.DRAFT_BRANCH).Return("kn", true, nil)
	f.ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn-1", binterfaces.DRAFT_BRANCH, []string{"ot-1"}).
		DoAndReturn(func(ctx context.Context, _ any, _, _ string, _ []string) ([]*binterfaces.ObjectType, error) {
			if account, _ := ctx.Value(binterfaces.ACCOUNT_INFO_KEY).(binterfaces.AccountInfo); account.ID != "user-1" {
				t.Fatalf("bkn-backend read as %+v, want the caller", account)
			}
			objectType := &binterfaces.ObjectType{}
			objectType.OTID = "ot-1"
			objectType.OTName = "Order"
			objectType.IncrementalKey = "seq"
			objectType.DataProperties = []*binterfaces.DataProperty{{Name: "state", Type: "string", Required: true}}
			writable := false
			objectType.Writable, objectType.ReadOnlyReason = &writable, binterfaces.ObjectTypeReadOnlySourceData
			return []*binterfaces.ObjectType{objectType}, nil
		})
	pin, _ := interfaces.NewKNVersionPin("draft", "")
	ctx := interfaces.WithKNVersionPin(callerContext(), pin)

	objectType, found, err := f.access.GetObjectType(ctx, "kn-1", "", "ot-1")
	if err != nil || !found || objectType.OTID != "ot-1" || objectType.OTName != "Order" {
		t.Fatalf("GetObjectType = %+v, %v, %v", objectType, found, err)
	}
	// The incremental key serves the result cache and stays out of every response.
	if encoded, err := json.Marshal(objectType); objectType.IncrementalKey != "seq" || err != nil ||
		strings.Contains(string(encoded), "incremental_key") {
		t.Fatalf("incremental key = %q, response = %s, %v", objectType.IncrementalKey, encoded, err)
	}
	// An action that writes the objects needs to know whether they can be, and what they must have.
	if len(objectType.DataProperties) != 1 || !objectType.DataProperties[0].Required ||
		objectType.Writable == nil || *objectType.Writable || objectType.ReadOnlyReason != binterfaces.ObjectTypeReadOnlySourceData {
		t.Fatalf("GetObjectType = %+v, want a required property of a read-only object type", objectType)
	}
	// The draft revision read is pinned for every later read of the query.
	if version, revision := pin.Requested(); version != "draft" || revision != "7" {
		t.Fatalf("pin after the read = %q@%q, want draft@7", version, revision)
	}
}

func TestReadRunsAgainWhenTheDraftChangedUnderIt(t *testing.T) {
	versions := &fakeVersions{readEnds: []error{
		httperrors.NewHTTPError(context.Background(), http.StatusConflict, berrors.BknBackend_KNVersion_DraftRevisionMismatch),
	}}
	f := newFixture(t, versions)
	f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", gomock.Any()).Return("kn", true, nil).Times(2)
	f.ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn-1", gomock.Any(), gomock.Any()).Return(nil, nil).Times(2)

	_, found, err := f.access.GetObjectType(callerContext(), "kn-1", "", "ot-1")
	if err != nil || found {
		t.Fatalf("GetObjectType = %v, %v, want absent without error", found, err)
	}
	if len(versions.resolved) != 2 || versions.readCalls != 2 {
		t.Fatalf("resolved %d times, checked %d times; want the read run twice", len(versions.resolved), versions.readCalls)
	}
}

func TestGetObjectTypeRefusals(t *testing.T) {
	for _, test := range []struct {
		name     string
		exist    bool
		readErr  error
		wantCode string // empty: absent without error
	}{
		{name: "network missing", exist: false},
		{name: "version refusal passes through", exist: true,
			readErr:  httperrors.NewHTTPError(context.Background(), http.StatusNotFound, berrors.BknBackend_KNVersion_VersionNotFound),
			wantCode: berrors.BknBackend_KNVersion_VersionNotFound},
		{name: "forbidden stays forbidden", exist: true,
			readErr:  httperrors.NewHTTPError(context.Background(), http.StatusForbidden, berrors.BknBackend_KnowledgeNetwork_NotFound),
			wantCode: httperrors.PublicError_Forbidden},
		{name: "a plain error is an outage", exist: true, readErr: errors.New("db down"),
			wantCode: oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", binterfaces.MAIN_BRANCH).Return("", test.exist, nil)
			if test.exist {
				f.ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn-1", binterfaces.MAIN_BRANCH, gomock.Any()).
					Return(nil, test.readErr)
			}
			_, found, err := f.access.GetObjectType(callerContext(), "kn-1", defaultBranchName, "ot-1")
			if found {
				t.Fatal("a refused read must not find the object type")
			}
			if test.wantCode == "" {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) || httpErr.ErrorCode != test.wantCode {
				t.Fatalf("err = %v, want code %s", err, test.wantCode)
			}
		})
	}
}

func TestMetricExecutionReadsTheModelOnMainOnly(t *testing.T) {
	for _, test := range []struct {
		branch string
		want   bool
	}{{branch: binterfaces.MAIN_BRANCH, want: true}, {branch: "", want: false}, {branch: "other", want: false}} {
		f := newFixture(t, nil)
		f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", gomock.Any()).Return("kn", true, nil)
		f.ots.EXPECT().GetObjectTypesByIDs(gomock.Any(), nil, "kn-1", gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ any, _, _ string, _ []string) ([]*binterfaces.ObjectType, error) {
				if got := bpermission.IsMetricExecutionModelRead(ctx); got != test.want {
					t.Errorf("branch %q: metric execution read = %v, want %v", test.branch, got, test.want)
				}
				return nil, nil
			})
		ctx := interfaces.WithMetricExecutionModelAccess(callerContext(), "kn-1")
		if _, _, err := f.access.GetObjectType(ctx, "kn-1", test.branch, "ot-1"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunCypherKeepsNumbersAndMapsRefusals(t *testing.T) {
	f := newFixture(t, nil)
	f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", binterfaces.MAIN_BRANCH).Return("kn", true, nil).Times(2)
	f.cqs.EXPECT().Query(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, query binterfaces.CypherQuery) (*binterfaces.CypherQueryResult, error) {
			if id, ok := query.Parameters["id"].(json.Number); !ok || id.String() != "9007199254740993" {
				t.Fatalf("parameter id = %#v, want the json.Number written", query.Parameters["id"])
			}
			return &binterfaces.CypherQueryResult{
				Columns:           []binterfaces.RawQueryColumn{{Name: "n"}},
				Entries:           []map[string]any{{"n": "a"}},
				PermissionImpacts: []binterfaces.CypherPermissionImpact{{}},
				Limited:           true,
			}, nil
		})
	result, err := f.access.RunCypher(callerContext(), "kn-1", "", &interfaces.CypherQueryRequest{
		Query: "MATCH (n) WHERE n.id = $id RETURN n", Parameters: map[string]any{"id": json.Number("9007199254740993")},
	})
	if err != nil || len(result.Columns) != 1 || result.Entries[0]["n"] != "a" || !result.Limited || len(result.PermissionImpacts) != 1 {
		t.Fatalf("RunCypher = %+v, %v", result, err)
	}

	f.cqs.EXPECT().Query(gomock.Any(), gomock.Any()).Return(nil,
		httperrors.NewHTTPError(context.Background(), http.StatusBadRequest, berrors.BknBackend_InvalidParameter_RequestBody))
	_, err = f.access.RunCypher(callerContext(), "kn-1", "", &interfaces.CypherQueryRequest{Query: "bad"})
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest ||
		httpErr.ErrorCode != oerrors.OntologyQuery_ObjectType_InvalidParameter {
		t.Fatalf("refused statement err = %v", err)
	}
}

func TestMCPSettingIsReadWithoutAnyOtherCall(t *testing.T) {
	f := newFixture(t, nil)
	f.kns.EXPECT().GetKNMCPIgnoreLocalIndex(gomock.Any(), "kn-1").Return(true, nil)
	if ignore, err := f.access.MCPIgnoresLocalIndex(callerContext(), "kn-1"); err != nil || !ignore {
		t.Fatalf("MCPIgnoresLocalIndex = %v, %v", ignore, err)
	}

	readErr := errors.New("db down")
	f.kns.EXPECT().GetKNMCPIgnoreLocalIndex(gomock.Any(), "kn-1").Return(false, readErr)
	if _, err := f.access.MCPIgnoresLocalIndex(callerContext(), "kn-1"); !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want the read error", err)
	}
}

func TestEventRuleCypherKeepsBknBackendRefusal(t *testing.T) {
	f := newFixture(t, nil)
	f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", binterfaces.MAIN_BRANCH).Return("", false, nil)
	_, err := f.access.QueryCypher(callerContext(), "kn-1", "", &interfaces.CypherQueryRequest{Query: "MATCH (n) RETURN n"})
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusNotFound ||
		httpErr.ErrorCode != berrors.BknBackend_KnowledgeNetwork_NotFound {
		t.Fatalf("err = %v, want bkn-backend's 404", err)
	}
}

func TestFeaturesOfThePaidImageAreAbsentWithoutIt(t *testing.T) {
	f := newFixture(t, nil)
	if _, _, found, err := f.access.GetActionType(callerContext(), "kn-1", "", "at-1"); found || err != nil {
		t.Fatalf("GetActionType without action types = %v, %v; want absent", found, err)
	}
	_, err := f.access.RecordRuleCheck(callerContext(), "kn-1", "exec-1", &interfaces.EventRuleCheckRequest{})
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusNotFound {
		t.Fatalf("RecordRuleCheck without the ledger err = %v, want 404", err)
	}
	if _, err := f.access.GetObjectMetricExecutionContext(callerContext(), "kn-1", "", "m-1", 1); err == nil {
		t.Fatal("an object metric context without the reader must fail")
	}
}

// fakeRevisions answers the revisions of definitions of one branch.
type fakeRevisions struct {
	binterfaces.KNVersionAccess
	branches []string
}

func (f *fakeRevisions) DefinitionRevisions(_ context.Context, kind, _, branch string, ids []string) (map[string]string, error) {
	f.branches = append(f.branches, kind+"@"+branch)
	revisions := map[string]string{}
	for _, id := range ids {
		revisions[id] = "rev-" + id
	}
	return revisions, nil
}

// The governance digest hashes the action type snapshot. It must be the definition bkn-backend
// returns over HTTP, revision included, or a plan made before the upgrade no longer matches.
func TestActionTypeSnapshotCarriesTheRevision(t *testing.T) {
	f := newFixture(t, &fakeVersions{})
	ctrl := gomock.NewController(t)
	ats := bmock.NewMockActionTypeService(ctrl)
	f.access.ats = func() binterfaces.ActionTypeService { return ats }
	f.access.modelingEntitled = func() bool { return true }
	revisions := &fakeRevisions{}
	previous := blogics.KNVA
	blogics.KNVA = revisions
	t.Cleanup(func() { blogics.KNVA = previous })

	f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", binterfaces.DRAFT_BRANCH).Return("kn", true, nil)
	ats.EXPECT().GetActionTypesByIDs(gomock.Any(), "kn-1", binterfaces.DRAFT_BRANCH, []string{"at-1"}).
		DoAndReturn(func(context.Context, string, string, []string) ([]*binterfaces.ActionType, error) {
			actionType := &binterfaces.ActionType{}
			actionType.ATID = "at-1"
			return []*binterfaces.ActionType{actionType}, nil
		})

	_, snapshot, found, err := f.access.GetActionType(callerContext(), "kn-1", "", "at-1")
	if err != nil || !found {
		t.Fatalf("GetActionType = %v, %v", found, err)
	}
	if snapshot["revision"] != "rev-at-1" {
		t.Fatalf("snapshot revision = %v, want rev-at-1", snapshot["revision"])
	}
	if len(revisions.branches) != 1 || revisions.branches[0] != binterfaces.RevisionKindActionType+"@"+binterfaces.DRAFT_BRANCH {
		t.Fatalf("revisions read for %v, want the action types of the resolved branch", revisions.branches)
	}
}

// An executor that knows only tools would call a function that returns the changes, write nothing
// and report success. It reads a type of its own instead, which such an executor refuses.
func TestAFunctionReturningChangesIsNotReadAsATool(t *testing.T) {
	for applyEdits, want := range map[bool]string{true: interfaces.ActionSourceTypeToolEdits, false: interfaces.ActionSourceTypeTool} {
		f := newFixture(t, &fakeVersions{})
		ats := bmock.NewMockActionTypeService(gomock.NewController(t))
		f.access.ats = func() binterfaces.ActionTypeService { return ats }
		f.access.modelingEntitled = func() bool { return true }
		previous := blogics.KNVA
		blogics.KNVA = &fakeRevisions{}
		t.Cleanup(func() { blogics.KNVA = previous })
		f.kns.EXPECT().CheckKNExistByID(gomock.Any(), "kn-1", binterfaces.DRAFT_BRANCH).Return("kn", true, nil)
		stored := &binterfaces.ActionType{}
		stored.ATID = "at-1"
		stored.ActionSource = binterfaces.ActionSource{Type: binterfaces.ACTION_SOURCE_TYPE_TOOL, BoxID: "b1", ToolID: "t1", ApplyEdits: applyEdits}
		ats.EXPECT().GetActionTypesByIDs(gomock.Any(), "kn-1", binterfaces.DRAFT_BRANCH, []string{"at-1"}).
			Return([]*binterfaces.ActionType{stored}, nil)

		action, snapshot, found, err := f.access.GetActionType(callerContext(), "kn-1", "", "at-1")
		if err != nil || !found {
			t.Fatalf("GetActionType = %v, %v", found, err)
		}
		if action.ActionSource.Type != want || action.ActionSource.ToolID != "t1" {
			t.Fatalf("apply_edits %v read as %+v, want type %s", applyEdits, action.ActionSource, want)
		}
		if source := snapshot["action_source"].(map[string]any); source["type"] != binterfaces.ACTION_SOURCE_TYPE_TOOL {
			t.Fatalf("the snapshot is the definition as stored, got %v", source)
		}
	}
}

// A metric version names what runs on its own: the read of its context is not resolved to a
// version of the network, which may have deprecated the metric since.
func TestMetricContextIsReadFromTheBranchNotTheNetworkVersion(t *testing.T) {
	versions := &fakeVersions{}
	f := newFixture(t, versions)
	var readBranch string
	f.access.SetMetricExecutionContextReader(func(ctx context.Context, knID, branch, metricID string, version int) (*interfaces.ObjectMetricExecutionContextV1, error) {
		if account, _ := ctx.Value(binterfaces.ACCOUNT_INFO_KEY).(binterfaces.AccountInfo); account.ID != "user-1" {
			t.Fatalf("metric context read as %+v, want the caller", account)
		}
		readBranch = branch
		root := &interfaces.ObjectMetricRecordV1{}
		root.Definition.ID, root.Definition.Version = metricID, version
		return &interfaces.ObjectMetricExecutionContextV1{Root: root}, nil
	})
	pin, _ := interfaces.NewKNVersionPin("4", "")
	ctx := interfaces.WithKNVersionPin(callerContext(), pin)

	executionContext, err := f.access.GetObjectMetricExecutionContext(ctx, "kn-1", interfaces.MAIN_BRANCH, "m-1", 1)
	if err != nil || executionContext.Root.Definition.ID != "m-1" {
		t.Fatalf("GetObjectMetricExecutionContext = %+v, %v", executionContext, err)
	}
	if readBranch != binterfaces.MAIN_BRANCH || len(versions.resolved) != 0 {
		t.Fatalf("read branch %q after %d network version resolutions; want main and none", readBranch, len(versions.resolved))
	}
}

func TestProxyResolution(t *testing.T) {
	f := newFixture(t, nil)
	_, err := f.access.ResolveKnowledgeNetworkProxy(callerContext(), interfaces.TrustedProxyBinding{KNID: "kn-1", Branch: "feature"})
	var refused *interfaces.KnowledgeNetworkProxyResolveError
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest ||
		refused.Code != berrors.BknBackend_KNVersion_InvalidVersion {
		t.Fatalf("proxy on a feature branch err = %v", err)
	}

	f.kns.EXPECT().ResolveKNProxyBinding(gomock.Any(), "kn-1", binterfaces.KNProxyBinding{ChildType: "object_type", ChildID: "ot-1"}).
		Return(&binterfaces.KNProxyAccount{}, nil)
	if _, err := f.access.ResolveKnowledgeNetworkProxy(callerContext(), interfaces.TrustedProxyBinding{
		KNID: "kn-1", ChildType: "object_type", ChildID: "ot-1"}); err != nil {
		t.Fatalf("proxy on main err = %v", err)
	}
}

// The directory answers "-" for an account it does not know. That is no name: a reader falls
// back to the account's ID only while the name is empty.
func TestGetAccountNamesKeepsUnknownAccountsUnnamed(t *testing.T) {
	names := bmock.NewMockUserMgmtService(gomock.NewController(t))
	access := &Access{ums: names}
	accounts := []*interfaces.AccountInfo{{ID: "user-1", Type: "user"}, {ID: "user-gone", Type: "user"}, {ID: "app-1", Type: "app"}}
	names.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, asked []*binterfaces.AccountInfo) error {
			for i, account := range asked {
				if account.ID != accounts[i].ID || account.Type != accounts[i].Type {
					t.Errorf("asked for %#v, want %#v", account, accounts[i])
				}
				account.Name = map[string]string{"user-1": "Lin", "user-gone": "-", "app-1": "Nightly job"}[account.ID]
			}
			return nil
		})
	if err := access.GetAccountNames(callerContext(), accounts); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"Lin", "", "Nightly job"} {
		if accounts[i].Name != want {
			t.Errorf("name of %s = %q, want %q", accounts[i].ID, accounts[i].Name, want)
		}
	}

	down := errors.New("directory is down")
	names.EXPECT().GetAccountNames(gomock.Any(), gomock.Any()).Return(down)
	if err := access.GetAccountNames(callerContext(), accounts); !errors.Is(err, down) {
		t.Fatalf("error = %v, want %v", err, down)
	}
}
