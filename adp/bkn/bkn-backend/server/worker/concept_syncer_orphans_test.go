// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package worker

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"go.uber.org/mock/gomock"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	knversion "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/drivenadapters/kn_version"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	bmock "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/mock"
)

func TestConceptSyncerReconcilesOrphanDocuments(t *testing.T) {
	const knID = "kn1"
	listError := errors.New("dataset read failed")
	for _, tc := range []struct {
		name        string
		branch      string
		restored    bool
		readErr     error
		recheckErr  error
		propertyErr error
	}{
		{name: "removes orphan concepts and their property documents"},
		{name: "scopes deletes to the selected branch", branch: "dev"},
		{name: "preserves object restored before the locked read", restored: true},
		{name: "skips cleanup on a failed dataset read", readErr: listError},
		{name: "skips batch on a failed database recheck", recheckErr: errors.New("database recheck failed")},
		{name: "keeps object document when property delete fails", propertyErr: errors.New("property delete failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := tc.branch
			if branch == "" {
				branch = interfaces.MAIN_BRANCH
			}
			db, sql, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctrl := gomock.NewController(t)
			kna := bmock.NewMockKNAccess(ctrl)
			ota := bmock.NewMockObjectTypeAccess(ctrl)
			rta := bmock.NewMockRelationTypeAccess(ctrl)
			ata := bmock.NewMockActionTypeAccess(ctrl)
			cga := bmock.NewMockConceptGroupAccess(ctrl)
			vbs := bmock.NewMockVegaBackendService(ctrl)
			cs := &ConceptSyncer{
				appSetting: &common.AppSetting{}, db: db, knva: knversion.NewKNVersionAccessWithDB(db),
				kna: kna, ota: ota, rta: rta, ata: ata, cga: cga, vbs: vbs,
			}
			kna.EXPECT().GetAllKNs(gomock.Any()).Return([]*interfaces.KN{{KNID: knID, Branch: branch}}, nil)
			sql.ExpectQuery("SELECT f_kn_id FROM t_kn_version_state").WillReturnRows(sqlmock.NewRows([]string{"f_kn_id"}))
			ota.EXPECT().GetAllObjectTypesByKnID(gomock.Any(), knID, branch).
				Return(map[string]*interfaces.ObjectType{"live": {ObjectTypeWithKeyField: interfaces.ObjectTypeWithKeyField{OTID: "live"}}}, nil)
			rta.EXPECT().GetAllRelationTypesByKnID(gomock.Any(), knID, branch).Return(nil, nil)
			if tc.readErr == nil {
				ata.EXPECT().GetAllActionTypesByKnID(gomock.Any(), knID, branch).Return(nil, nil)
				cga.EXPECT().GetAllConceptGroupsByKnID(gomock.Any(), knID, branch).Return(nil, nil)
			}
			vbs.EXPECT().QueryConceptDatasetData(conceptSyncAccount(), gomock.Any()).DoAndReturn(
				func(_ context.Context, p *interfaces.ResourceDataQueryParams) (*interfaces.DatasetQueryResponse, error) {
					if p.FilterCondition["field"] == "module_type" {
						return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": knID, "branch": branch}}}, nil
					}
					conditions := p.FilterCondition["sub_conditions"].([]map[string]any)
					filters := map[string]any{}
					for _, c := range conditions {
						filters[c["field"].(string)] = c["value"]
					}
					if filters["kn_id"] != knID || filters["branch"] != branch {
						t.Fatalf("unscoped dataset query: %v", filters)
					}
					switch filters["module_type"] {
					case interfaces.MODULE_TYPE_OBJECT_TYPE:
						return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "live"}, {"id": "gone"}}}, nil
					case interfaces.MODULE_TYPE_RELATION_TYPE:
						if tc.readErr != nil {
							return nil, tc.readErr
						}
						return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "relation"}}}, nil
					case interfaces.MODULE_TYPE_ACTION_TYPE:
						return &interfaces.DatasetQueryResponse{Entries: []map[string]any{{"id": "action"}}}, nil
					default:
						return emptyDataset(), nil
					}
				}).AnyTimes()
			if tc.readErr == nil {
				sql.ExpectBegin()
				sql.ExpectQuery(regexp.QuoteMeta("SELECT f_id FROM t_knowledge_network WHERE f_id = ? AND f_branch = ? FOR UPDATE")).
					WithArgs(knID, interfaces.MAIN_BRANCH).WillReturnRows(sqlmock.NewRows([]string{"f_id"}).AddRow(knID))
				sql.ExpectQuery("SELECT .* FROM t_kn_version_state WHERE f_kn_id =").WithArgs(knID).
					WillReturnRows(sqlmock.NewRows([]string{"f_kn_id"}))
				objects := sqlmock.NewRows([]string{"f_id", "f_revision"})
				if tc.restored {
					objects.AddRow("gone", "restored-revision")
				}
				for _, check := range []struct {
					table, id string
					rows      *sqlmock.Rows
				}{
					{"t_object_type", "gone", objects},
					{"t_relation_type", "relation", sqlmock.NewRows([]string{"f_id", "f_revision"})},
					{"t_action_type", "action", sqlmock.NewRows([]string{"f_id", "f_revision"})},
				} {
					q := sql.ExpectQuery(regexp.QuoteMeta("SELECT f_id, f_revision FROM "+check.table+" WHERE f_kn_id = ? AND f_branch = ? AND f_id IN (?)")).
						WithArgs(knID, branch, check.id)
					if check.id == "action" && tc.recheckErr != nil {
						q.WillReturnError(tc.recheckErr)
					} else {
						q.WillReturnRows(check.rows)
					}
				}
				var propertyDelete *gomock.Call
				if tc.recheckErr == nil && !tc.restored {
					scopedProperties := gomock.Cond(func(filter map[string]any) bool {
						conditions, ok := filter["sub_conditions"].([]map[string]any)
						if !ok {
							return false
						}
						values := map[string]any{}
						for _, c := range conditions {
							values[c["field"].(string)] = c["value"]
						}
						ids, ok := values["object_type_id"].([]string)
						return values["kn_id"] == knID && values["branch"] == branch &&
							values["module_type"] == interfaces.MODULE_TYPE_DATA_PROPERTY &&
							ok && len(ids) == 1 && ids[0] == "gone"
					})
					propertyDelete = vbs.EXPECT().DeleteConceptDatasetDocumentsByQuery(conceptSyncAccount(), scopedProperties).
						Return(tc.propertyErr)
				}
				if tc.recheckErr == nil {
					var docIDs []string
					if !tc.restored && tc.propertyErr == nil {
						docIDs = append(docIDs, interfaces.GenerateConceptDocuemtnID(knID, interfaces.MODULE_TYPE_OBJECT_TYPE, "gone", branch))
					}
					docIDs = append(docIDs,
						interfaces.GenerateConceptDocuemtnID(knID, interfaces.MODULE_TYPE_RELATION_TYPE, "relation", branch),
						interfaces.GenerateConceptDocuemtnID(knID, interfaces.MODULE_TYPE_ACTION_TYPE, "action", branch))
					bulk := vbs.EXPECT().DeleteConceptDatasetDocumentsByIDs(conceptSyncAccount(), docIDs).Return(nil)
					if propertyDelete != nil {
						bulk.After(propertyDelete)
					}
				}
				sql.ExpectRollback()
			}
			if err := cs.handleKNs(); err != nil {
				t.Fatal(err)
			}
			if err := sql.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConceptSyncerBoundsOrphanCandidates(t *testing.T) {
	indexed := map[string]bool{"live": true, "": true}
	for i := 0; i < 2*conceptCleanupRoundLimit; i++ {
		indexed[strconv.Itoa(i)] = true
	}
	candidates := findConceptOrphans(interfaces.MODULE_TYPE_OBJECT_TYPE, map[string]bool{"live": true}, indexed)
	if len(candidates) != conceptCleanupRoundLimit {
		t.Fatalf("got %d candidates, want %d", len(candidates), conceptCleanupRoundLimit)
	}
	for _, candidate := range candidates {
		if candidate.id == "" || candidate.id == "live" {
			t.Fatalf("unexpected candidate: %+v", candidate)
		}
	}
}

type orphanCleanupVersionAccess struct {
	fakeVersionAccess
}

func (*orphanCleanupVersionAccess) DefinitionRevisionsInTx(context.Context, *sql.Tx, string, string, string, []string) (map[string]string, error) {
	return nil, nil
}

func TestConceptSyncerRotatesCleanupAcrossRounds(t *testing.T) {
	db, sql, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	versionAccess := &orphanCleanupVersionAccess{}
	vbs := bmock.NewMockVegaBackendService(gomock.NewController(t))
	cs := &ConceptSyncer{db: db, knva: versionAccess, vbs: vbs}

	// The first network can exhaust a round by itself. A sixth network must get
	// the first batch next round, even when the first network keeps failing.
	var scopes []conceptCleanupScope
	for _, network := range []string{"f", "b", "d", "a", "e", "c"} {
		scope := conceptCleanupScope{branch: knBranch{id: network, branch: interfaces.MAIN_BRANCH}}
		for i := 0; i < conceptCleanupRoundLimit; i++ {
			scope.candidates = append(scope.candidates, conceptOrphan{kind: interfaces.MODULE_TYPE_ACTION_TYPE, id: strconv.Itoa(i)})
		}
		scopes = append(scopes, scope)
	}
	want := []string{"a", "b", "c", "d", "e", "f", "a", "b", "c", "d"}
	calls := make([]any, 0, len(want))
	for _, network := range want {
		sql.ExpectBegin()
		sql.ExpectRollback()
		docIDs := make([]string, 0, conceptCleanupBatchLimit)
		for i := 0; i < conceptCleanupBatchLimit; i++ {
			docIDs = append(docIDs, interfaces.GenerateConceptDocuemtnID(network, interfaces.MODULE_TYPE_ACTION_TYPE, strconv.Itoa(i), interfaces.MAIN_BRANCH))
		}
		var deleteErr error
		if network == "a" {
			deleteErr = errors.New("persistent Vega failure")
		}
		calls = append(calls, vbs.EXPECT().DeleteConceptDatasetDocumentsByIDs(conceptSyncAccount(), docIDs).Return(deleteErr))
	}
	gomock.InOrder(calls...)
	cs.reconcileConceptOrphans(t.Context(), scopes)
	cs.reconcileConceptOrphans(t.Context(), scopes)
	for i := range want {
		want[i] += ":exclusive"
	}
	if !slices.Equal(versionAccess.locks, want) {
		t.Fatalf("cleanup lock order %v, want %v", versionAccess.locks, want)
	}
	if err := sql.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
