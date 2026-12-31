// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package relation_type

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	sq "github.com/Masterminds/squirrel"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

var (
	testUpdateTime = int64(1735786555379)
	testTags       = []string{"tag1", "tag2", "tag3"}

	testCtx = i18n.WithLanguage(context.Background(), i18n.DefaultLanguage)

	testRelationType = &interfaces.RelationType{
		RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
			RTID:               "rt1",
			RTName:             "Relation Type 1",
			SourceObjectTypeID: "ot1",
			TargetObjectTypeID: "ot2",
			Type:               interfaces.RELATION_TYPE_DIRECT,
			MappingRules:       []interfaces.Mapping{},
		},
		CommonInfo: interfaces.CommonInfo{
			Tags:          testTags,
			Comment:       "test comment",
			Icon:          "icon1",
			Color:         "color1",
			BKNRawContent: "bkn1",
		},
		KNID:   "kn1",
		Branch: interfaces.MAIN_BRANCH,
		Creator: interfaces.AccountInfo{
			ID:   "admin",
			Type: "admin",
		},
		CreateTime: testUpdateTime,
		Updater: interfaces.AccountInfo{
			ID:   "admin",
			Type: "admin",
		},
		UpdateTime: testUpdateTime,
		ModuleType: interfaces.MODULE_TYPE_RELATION_TYPE,
	}
)

func MockNewRelationTypeAccess(appSetting *common.AppSetting) (*relationTypeAccess, sqlmock.Sqlmock) {
	db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	rta := &relationTypeAccess{
		appSetting: appSetting,
		db:         db,
	}
	return rta, smock
}

func Test_relationTypeAccess_CheckRelationTypeExistByID(t *testing.T) {
	Convey("test CheckRelationTypeExistByID\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := "SELECT f_name FROM t_relation_type WHERE f_kn_id = ? AND f_branch = ? AND f_id = ?"

		knID := "kn1"
		branch := "main"
		rtID := "rt1"

		Convey("CheckRelationTypeExistByID Success \n", func() {
			rows := sqlmock.NewRows([]string{"f_name"}).AddRow("Relation Type 1")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch, rtID).WillReturnRows(rows)

			name, exists, err := rta.CheckRelationTypeExistByID(testCtx, knID, branch, rtID)
			So(err, ShouldBeNil)
			So(exists, ShouldBeTrue)
			So(name, ShouldEqual, "Relation Type 1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CheckRelationTypeExistByID Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch, rtID).WillReturnError(sql.ErrNoRows)

			name, exists, err := rta.CheckRelationTypeExistByID(testCtx, knID, branch, rtID)
			So(name, ShouldEqual, "")
			So(exists, ShouldBeFalse)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CheckRelationTypeExistByID Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch, rtID).WillReturnError(expectedErr)

			name, exists, err := rta.CheckRelationTypeExistByID(testCtx, knID, branch, rtID)
			So(name, ShouldEqual, "")
			So(exists, ShouldBeFalse)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_relationTypeAccess_GetRelationTypeIDsByIDs(t *testing.T) {
	Convey("batch query relation type identities", t, func() {
		rta, smock := MockNewRelationTypeAccess(&common.AppSetting{})
		sqlStr := "SELECT f_id FROM t_relation_type WHERE f_kn_id = ? AND f_branch = ? AND f_id IN (?,?)"
		rows := sqlmock.NewRows([]string{"f_id"}).AddRow("rt1").AddRow("rt2")
		smock.ExpectQuery(sqlStr).WithArgs("kn1", interfaces.MAIN_BRANCH, "rt1", "rt2").WillReturnRows(rows)

		ids, err := rta.GetRelationTypeIDsByIDs(testCtx, "kn1", interfaces.MAIN_BRANCH, []string{"rt1", "rt2"})

		So(err, ShouldBeNil)
		So(ids, ShouldResemble, []string{"rt1", "rt2"})
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_relationTypeAccess_CreateRelationType(t *testing.T) {
	Convey("test CreateRelationType\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("INSERT INTO %s (f_id,f_name,f_tags,f_comment,f_icon,f_color,f_bkn_raw_content,"+
			"f_kn_id,f_branch,f_source_object_type_id,f_target_object_type_id,f_type,f_mapping_rules,"+
			"f_creator,f_creator_type,f_create_time,f_updater,f_updater_type,f_update_time,f_reverse_name,f_aliases,f_cardinality,f_constraints,f_lifecycle_status,f_deprecation,f_importance,f_fallback_for,f_verification,f_revision) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", RT_TABLE_NAME)

		Convey("CreateRelationType Success \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs().WillReturnResult(sqlmock.NewResult(1, 1))

			tx, _ := rta.db.Begin()
			err := rta.CreateRelationType(testCtx, tx, testRelationType)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CreateRelationType Exec sql error\n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("some error1")
			smock.ExpectExec(sqlStr).WithArgs().WillReturnError(expectedErr)

			tx, _ := rta.db.Begin()
			err := rta.CreateRelationType(testCtx, tx, testRelationType)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CreateRelationType Marshal error\n", func() {
			// Create a relationType that fails marshaling.
			invalidRelationType := &interfaces.RelationType{
				RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
					RTID:               "rt1",
					RTName:             "Test Relation Type",
					SourceObjectTypeID: "ot1",
					TargetObjectTypeID: "ot2",
					Type:               interfaces.RELATION_TYPE_DIRECT,
					MappingRules:       make(chan int), // A channel causes marshaling to fail.
				},
				CommonInfo: interfaces.CommonInfo{
					Tags:          testTags,
					Comment:       "test comment",
					Icon:          "icon1",
					Color:         "color1",
					BKNRawContent: "bkn1",
				},
				KNID:   "kn1",
				Branch: interfaces.MAIN_BRANCH,
				Creator: interfaces.AccountInfo{
					ID:   "admin",
					Type: "admin",
				},
				CreateTime: testUpdateTime,
				Updater: interfaces.AccountInfo{
					ID:   "admin",
					Type: "admin",
				},
				UpdateTime: testUpdateTime,
				ModuleType: interfaces.MODULE_TYPE_RELATION_TYPE,
			}

			tx, _ := rta.db.Begin()
			err := rta.CreateRelationType(testCtx, tx, invalidRelationType)
			So(err, ShouldNotBeNil)
		})
	})
}

func Test_relationTypeAccess_CreateRelationTypes(t *testing.T) {
	Convey("batch create relation types", t, func() {
		rta, smock := MockNewRelationTypeAccess(&common.AppSetting{})
		second := *testRelationType
		second.RTID = "rt2"
		second.RTName = "Relation Type 2"
		sqlStr := fmt.Sprintf("INSERT INTO %s (f_id,f_name,f_tags,f_comment,f_icon,f_color,f_bkn_raw_content,"+
			"f_kn_id,f_branch,f_source_object_type_id,f_target_object_type_id,f_type,f_mapping_rules,"+
			"f_creator,f_creator_type,f_create_time,f_updater,f_updater_type,f_update_time,f_reverse_name,f_aliases,f_cardinality,f_constraints,f_lifecycle_status,f_deprecation,f_importance,f_fallback_for,f_verification,f_revision) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?),(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", RT_TABLE_NAME)
		smock.ExpectBegin()
		smock.ExpectExec(sqlStr).WillReturnResult(sqlmock.NewResult(1, 2))
		tx, err := rta.db.Begin()
		So(err, ShouldBeNil)

		err = rta.CreateRelationTypes(testCtx, tx, []*interfaces.RelationType{testRelationType, &second})

		So(err, ShouldBeNil)
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_relationTypeAccess_ListRelationTypes(t *testing.T) {
	Convey("test ListRelationTypes\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, "+
			"f_kn_id, f_branch, f_source_object_type_id, f_target_object_type_id, f_type, f_mapping_rules, "+
			"f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time, f_reverse_name, f_aliases, f_cardinality, f_constraints, f_lifecycle_status, f_deprecation, f_importance, f_fallback_for, f_verification "+
			"FROM %s WHERE f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)

		mappingRulesBytes, _ := jsoncodec.Marshal(testRelationType.MappingRules)

		rows := sqlmock.NewRows([]string{
			"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
			"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
			"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
		}).AddRow(
			"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
			"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
			"admin", "admin", testUpdateTime,
			"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		)

		query := interfaces.RelationTypesQueryParams{
			KNID:   "kn1",
			Branch: "main",
		}

		Convey("ListRelationTypes Success \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			relationTypes, err := rta.ListRelationTypes(testCtx, query)
			So(err, ShouldBeNil)
			So(len(relationTypes), ShouldEqual, 1)
			So(relationTypes[0].RTID, ShouldEqual, "rt1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListRelationTypes Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(sqlmock.NewRows(nil))

			relationTypes, err := rta.ListRelationTypes(testCtx, query)
			So(relationTypes, ShouldResemble, []*interfaces.RelationType{})
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListRelationTypes Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			relationTypes, err := rta.ListRelationTypes(testCtx, query)
			So(relationTypes, ShouldResemble, []*interfaces.RelationType{})
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListRelationTypes Scan error \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, "f_update_time", nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			relationTypes, err := rta.ListRelationTypes(testCtx, query)
			So(relationTypes, ShouldResemble, []*interfaces.RelationType{})
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListRelationTypes Unmarshal mappingRules error \n", func() {
			invalidBytes := []byte("invalid json")
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, invalidBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			relationTypes, err := rta.ListRelationTypes(testCtx, query)
			So(relationTypes, ShouldResemble, []*interfaces.RelationType{})
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		// A mapping rules column left blank by an older writer must read as unset rather than fail:
		// the relation types are read with the network, so one blank column used to make the whole
		// network unopenable.
		Convey("ListRelationTypes reads a blank mappingRules column as unset \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, []byte(""),
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			relationTypes, err := rta.ListRelationTypes(testCtx, query)
			So(err, ShouldBeNil)
			So(len(relationTypes), ShouldEqual, 1)
			So(relationTypes[0].RTID, ShouldEqual, "rt1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListRelationTypes with all query params \n", func() {
			queryWithAll := interfaces.RelationTypesQueryParams{
				NamePattern:         "test",
				Tag:                 "tag1",
				SourceObjectTypeIDs: []string{"ot1"},
				TargetObjectTypeIDs: []string{"ot2"},
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Offset:    10,
					Limit:     20,
					Sort:      "f_name",
					Direction: "ASC",
				},
			}
			sqlStrWithAll := `SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content,
			 f_kn_id, f_branch, f_source_object_type_id, f_target_object_type_id, f_type, f_mapping_rules, 
			 f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time, f_reverse_name, f_aliases, f_cardinality, f_constraints, f_lifecycle_status, f_deprecation, f_importance, f_fallback_for, f_verification 
			 FROM t_relation_type WHERE (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0) AND instr(f_tags, ?) > 0 AND f_branch = ? 
			 AND f_source_object_type_id IN (?) AND f_target_object_type_id IN (?) ORDER BY f_name ASC LIMIT 20 OFFSET 10`

			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			})

			smock.ExpectQuery(sqlStrWithAll).
				WithArgs("test", "test", `"tag1"`, interfaces.MAIN_BRANCH, "ot1", "ot2").
				WillReturnRows(rows)

			relationTypes, err := rta.ListRelationTypes(testCtx, queryWithAll)
			So(err, ShouldBeNil)
			So(relationTypes, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_relationTypeAccess_GetRelationTypesTotal(t *testing.T) {
	Convey("test GetRelationTypesTotal\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s WHERE f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)

		rows := sqlmock.NewRows([]string{"COUNT(f_id)"}).AddRow(1)

		query := interfaces.RelationTypesQueryParams{
			KNID:   "kn1",
			Branch: "main",
		}

		Convey("GetRelationTypesTotal Success\n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			total, err := rta.GetRelationTypesTotal(testCtx, query)
			So(total, ShouldEqual, 1)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypesTotal Failed  Query error\n", func() {
			expectedErr := errors.New("Query error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			total, err := rta.GetRelationTypesTotal(testCtx, query)
			So(total, ShouldEqual, 0)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypesTotal with all query params \n", func() {
			queryWithAll := interfaces.RelationTypesQueryParams{
				NamePattern:         "test",
				Tag:                 "tag1",
				SourceObjectTypeIDs: []string{"ot1"},
				TargetObjectTypeIDs: []string{"ot2"},
			}
			sqlStrWithAll := `SELECT COUNT(f_id) FROM t_relation_type WHERE (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0) 
			AND instr(f_tags, ?) > 0 AND f_branch = ? AND f_source_object_type_id IN (?) 
			AND f_target_object_type_id IN (?)`

			rows := sqlmock.NewRows([]string{"COUNT(f_id)"}).AddRow(5)
			smock.ExpectQuery(sqlStrWithAll).WithArgs().WillReturnRows(rows)

			total, err := rta.GetRelationTypesTotal(testCtx, queryWithAll)
			So(total, ShouldEqual, 5)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func TestRelationTypeAccessListSummariesReadsListFields(t *testing.T) {
	rta, smock := MockNewRelationTypeAccess(&common.AppSetting{})
	query := interfaces.RelationTypesQueryParams{
		KNID: "kn1", Branch: interfaces.MAIN_BRANCH, ValidAuthorizationIDsOnly: true,
		PaginationQueryParameters: interfaces.PaginationQueryParameters{
			Offset: 20, Limit: 10, Sort: "f_update_time", Direction: interfaces.DESC_DIRECTION,
		},
	}
	sqlStr := "SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_kn_id, f_branch, " +
		"f_source_object_type_id, f_target_object_type_id, f_type, f_mapping_rules, f_creator, " +
		"f_creator_type, f_create_time, f_updater, f_updater_type, " +
		"f_update_time, f_reverse_name, f_aliases, f_cardinality, f_constraints, f_lifecycle_status, f_deprecation, f_importance, f_fallback_for, f_verification FROM t_relation_type WHERE f_kn_id = ? AND f_branch = ? " +
		"AND f_id <> '' AND f_id = TRIM(f_id) AND instr(f_id, '/') = 0 AND instr(f_id, '*') = 0 " +
		"ORDER BY f_update_time DESC, f_id ASC LIMIT 10 OFFSET 20"
	rows := sqlmock.NewRows([]string{
		"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_kn_id", "f_branch",
		"f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules", "f_creator",
		"f_creator_type", "f_create_time", "f_updater", "f_updater_type",
		"f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
	}).AddRow("rt1", "Relation 1", `"core"`, "comment", "icon", "#fff", "kn1", "main",
		"ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, `[]`, "creator", "user", int64(100),
		"admin", "user", int64(123), nil, nil, nil, nil, nil, nil, nil, nil, nil)
	smock.ExpectQuery(sqlStr).WithArgs("kn1", interfaces.MAIN_BRANCH).WillReturnRows(rows)

	items, err := rta.ListRelationTypeSummaries(testCtx, query)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].RTID != "rt1" || items[0].Comment != "comment" ||
		!reflect.DeepEqual(items[0].Tags, []string{"core"}) || items[0].Creator.ID != "creator" ||
		items[0].CreateTime != 100 || items[0].Updater.ID != "admin" ||
		!reflect.DeepEqual(items[0].MappingRules, []interfaces.Mapping{}) {
		t.Fatalf("summary = %#v", items)
	}
	if err := smock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func Test_relationTypeAccess_GetRelationTypeByID(t *testing.T) {
	Convey("test GetRelationTypeByID\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, "+
			"f_kn_id, f_branch, f_source_object_type_id, f_target_object_type_id, f_type, f_mapping_rules, "+
			"f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time, f_reverse_name, f_aliases, f_cardinality, f_constraints, f_lifecycle_status, f_deprecation, f_importance, f_fallback_for, f_verification "+
			"FROM %s WHERE f_kn_id = ? AND f_branch = ? AND f_id = ?", RT_TABLE_NAME)

		knID := "kn1"
		branch := "main"
		rtID := "rt1"

		mappingRulesBytes, _ := jsoncodec.Marshal(testRelationType.MappingRules)

		Convey("GetRelationTypeByID Success \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs(knID, branch, rtID).WillReturnRows(rows)

			relationType, err := rta.GetRelationTypeByID(testCtx, knID, branch, rtID)
			So(err, ShouldBeNil)
			So(relationType, ShouldNotBeNil)
			So(relationType.RTID, ShouldEqual, "rt1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypeByID Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch, rtID).WillReturnError(expectedErr)

			relationType, err := rta.GetRelationTypeByID(testCtx, knID, branch, rtID)
			So(relationType, ShouldBeNil)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypeByID Unmarshal mappingRules DIRECT type error \n", func() {
			invalidBytes := []byte("invalid json")
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, invalidBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs(knID, branch, rtID).WillReturnRows(rows)

			relationType, err := rta.GetRelationTypeByID(testCtx, knID, branch, rtID)
			So(relationType, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

	})
}

func Test_relationTypeAccess_GetRelationTypesByIDs(t *testing.T) {
	Convey("test GetRelationTypesByIDs\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, "+
			"f_kn_id, f_branch, f_source_object_type_id, f_target_object_type_id, f_type, f_mapping_rules, "+
			"f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time, f_reverse_name, f_aliases, f_cardinality, f_constraints, f_lifecycle_status, f_deprecation, f_importance, f_fallback_for, f_verification "+
			"FROM %s WHERE f_kn_id = ? AND f_branch = ? AND f_id IN (?,?)", RT_TABLE_NAME)

		knID := "kn1"
		branch := "main"
		rtIDs := []string{"rt1", "rt2"}

		mappingRulesBytes, _ := jsoncodec.Marshal(testRelationType.MappingRules)

		Convey("GetRelationTypesByIDs Success \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			relationTypes, err := rta.GetRelationTypesByIDs(testCtx, knID, branch, rtIDs)
			So(len(relationTypes), ShouldEqual, 1)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypesByIDs Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			relationTypes, err := rta.GetRelationTypesByIDs(testCtx, knID, branch, rtIDs)
			So(relationTypes, ShouldResemble, []*interfaces.RelationType{})
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypesByIDs scan error \n", func() {
			rows := sqlmock.NewRows([]string{"f_id"}).AddRow("rt1")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			_, err := rta.GetRelationTypesByIDs(testCtx, knID, branch, rtIDs)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypesByIDs unmarshal MappingRules DIRECT error \n", func() {
			invalidBytes := []byte("invalid json")
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, invalidBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			_, err := rta.GetRelationTypesByIDs(testCtx, knID, branch, rtIDs)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

	})
}

func Test_relationTypeAccess_UpdateRelationType(t *testing.T) {
	Convey("Test UpdateRelationType\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("UPDATE %s SET f_aliases = ?, f_bkn_raw_content = ?, f_cardinality = ?, f_color = ?, f_comment = ?, f_constraints = ?, f_deprecation = ?, f_fallback_for = ?, f_icon = ?, f_importance = ?, f_lifecycle_status = ?, f_mapping_rules = ?, f_name = ?, f_reverse_name = ?, f_revision = ?, f_source_object_type_id = ?, f_tags = ?, f_target_object_type_id = ?, f_type = ?, f_update_time = ?, f_updater = ?, f_updater_type = ?, f_verification = ? WHERE f_id = ? AND f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)
		existsSQL := fmt.Sprintf("SELECT 1 FROM %s WHERE f_branch = ? AND f_id = ? AND f_kn_id = ? LIMIT 1", RT_TABLE_NAME)

		relationType := &interfaces.RelationType{
			RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
				RTID:               "rt1",
				RTName:             "Updated Relation Type",
				SourceObjectTypeID: "ot1",
				TargetObjectTypeID: "ot2",
				Type:               interfaces.RELATION_TYPE_DIRECT,
				MappingRules:       []interfaces.Mapping{},
			},
			CommonInfo: interfaces.CommonInfo{
				Tags:    testTags,
				Comment: "updated comment",
				Icon:    "icon1",
				Color:   "color1",
			},
			KNID:   "kn1",
			Branch: "dev",
			Updater: interfaces.AccountInfo{
				ID:   "admin",
				Type: "admin",
			},
			UpdateTime: testUpdateTime,
		}

		Convey("UpdateRelationType Success \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs().WillReturnResult(sqlmock.NewResult(1, 1))

			tx, _ := rta.db.Begin()
			err := rta.UpdateRelationType(testCtx, tx, relationType)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("UpdateRelationType failed prepare \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("prepare error")
			smock.ExpectExec(sqlStr).WithArgs().WillReturnError(expectedErr)

			tx, _ := rta.db.Begin()
			err := rta.UpdateRelationType(testCtx, tx, relationType)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("UpdateRelationType changes nothing on a row that already holds the values\n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs().WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsSQL).WithArgs("dev", "rt1", "kn1").
				WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))

			tx, _ := rta.db.Begin()
			err := rta.UpdateRelationType(testCtx, tx, relationType)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("UpdateRelationType reports a row missing on the branch\n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs().WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsSQL).WithArgs("dev", "rt1", "kn1").
				WillReturnRows(sqlmock.NewRows([]string{"1"}))

			tx, _ := rta.db.Begin()
			err := rta.UpdateRelationType(testCtx, tx, relationType)
			So(errors.Is(err, common.ErrRowNotFound), ShouldBeTrue)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("UpdateRelationType RowsAffected error \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("Get RowsAffected error")
			smock.ExpectExec(sqlStr).WithArgs().WillReturnResult(sqlmock.NewErrorResult(expectedErr))

			tx, _ := rta.db.Begin()
			err := rta.UpdateRelationType(testCtx, tx, relationType)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_relationTypeAccess_UpdateRelationTypes(t *testing.T) {
	Convey("batch update relation types in bounded chunks", t, func() {
		db, smock, err := sqlmock.New()
		So(err, ShouldBeNil)
		rta := &relationTypeAccess{appSetting: &common.AppSetting{}, db: db}
		relationTypes := make([]*interfaces.RelationType, 0, relationTypeUpdateBatchSize+1)
		for index := 0; index < relationTypeUpdateBatchSize+1; index++ {
			relationTypes = append(relationTypes, &interfaces.RelationType{
				RelationTypeWithKeyField: interfaces.RelationTypeWithKeyField{
					RTID:         fmt.Sprintf("rt%d", index),
					RTName:       fmt.Sprintf("Relation Type %d", index),
					MappingRules: []interfaces.Mapping{},
				},
				KNID: "kn1", Branch: interfaces.MAIN_BRANCH,
			})
		}
		smock.ExpectBegin()
		smock.ExpectExec("^UPDATE t_relation_type SET ").WillReturnResult(sqlmock.NewResult(0, relationTypeUpdateBatchSize))
		smock.ExpectExec("^UPDATE t_relation_type SET ").WillReturnResult(sqlmock.NewResult(0, 1))
		tx, err := db.Begin()
		So(err, ShouldBeNil)

		err = rta.UpdateRelationTypes(testCtx, tx, relationTypes)

		So(err, ShouldBeNil)
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_relationTypeAccess_DeleteRelationTypesByIDs(t *testing.T) {
	Convey("Test DeleteRelationTypesByIDs\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("DELETE FROM %s WHERE f_kn_id = ? AND f_branch = ? AND f_id IN (?,?)", RT_TABLE_NAME)

		knID := "kn1"
		branch := "main"
		rtIDs := []string{"rt1", "rt2"}

		Convey("DeleteRelationTypesByIDs Success \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(knID, branch, "rt1", "rt2").WillReturnResult(sqlmock.NewResult(1, 2))

			tx, _ := rta.db.Begin()
			rowsAffected, err := rta.DeleteRelationTypesByIDs(testCtx, tx, knID, branch, rtIDs)
			So(err, ShouldBeNil)
			So(rowsAffected, ShouldEqual, 2)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteRelationTypesByIDs null \n", func() {
			smock.ExpectBegin()

			tx, _ := rta.db.Begin()
			rowsAffected, err := rta.DeleteRelationTypesByIDs(testCtx, tx, knID, branch, []string{})
			So(err, ShouldBeNil)
			So(rowsAffected, ShouldEqual, 0)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteRelationTypesByIDs Failed dbExec \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("dbExec error")
			smock.ExpectExec(sqlStr).WithArgs(knID, branch, "rt1", "rt2").WillReturnError(expectedErr)

			tx, _ := rta.db.Begin()
			_, err := rta.DeleteRelationTypesByIDs(testCtx, tx, knID, branch, rtIDs)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteRelationTypesByIDs RowsAffected != len(rtIDs) \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(knID, branch, "rt1", "rt2").WillReturnResult(sqlmock.NewResult(0, 1))

			tx, _ := rta.db.Begin()
			rowsAffected, err := rta.DeleteRelationTypesByIDs(testCtx, tx, knID, branch, rtIDs)
			So(err, ShouldBeNil)
			So(rowsAffected, ShouldEqual, 1)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteRelationTypesByIDs RowsAffected error \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("Get RowsAffected error")
			smock.ExpectExec(sqlStr).WithArgs(knID, branch, "rt1", "rt2").WillReturnResult(sqlmock.NewErrorResult(expectedErr))

			tx, _ := rta.db.Begin()
			_, err := rta.DeleteRelationTypesByIDs(testCtx, tx, knID, branch, rtIDs)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_relationTypeAccess_GetRelationTypeIDsByKnID(t *testing.T) {
	Convey("test GetRelationTypeIDsByKnID\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id FROM %s WHERE f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)

		rows := sqlmock.NewRows([]string{"f_id"}).
			AddRow("rt1").
			AddRow("rt2").
			AddRow("rt3")

		knID := "kn1"
		branch := "main"

		Convey("GetRelationTypeIDsByKnID Success \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			rtIDs, err := rta.GetRelationTypeIDsByKnID(testCtx, knID, branch)
			So(err, ShouldBeNil)
			So(len(rtIDs), ShouldEqual, 3)
			So(rtIDs[0], ShouldEqual, "rt1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypeIDsByKnID Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(sqlmock.NewRows(nil))

			rtIDs, err := rta.GetRelationTypeIDsByKnID(testCtx, knID, branch)
			So(rtIDs, ShouldResemble, []string{})
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypeIDsByKnID Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnError(expectedErr)

			rtIDs, err := rta.GetRelationTypeIDsByKnID(testCtx, knID, branch)
			So(rtIDs, ShouldBeNil)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetRelationTypeIDsByKnID Scan error \n", func() {
			rows := sqlmock.NewRows([]string{"f_id", "f_id"}).
				AddRow("rt1", "rt1")

			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			rtIDs, err := rta.GetRelationTypeIDsByKnID(testCtx, knID, branch)
			So(rtIDs, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_relationTypeAccess_GetAllRelationTypesByKnID(t *testing.T) {
	Convey("test GetAllRelationTypesByKnID\n", t, func() {
		appSetting := &common.AppSetting{}
		rta, smock := MockNewRelationTypeAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, "+
			"f_kn_id, f_branch, f_source_object_type_id, f_target_object_type_id, f_type, f_mapping_rules, "+
			"f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time, f_reverse_name, f_aliases, f_cardinality, f_constraints, f_lifecycle_status, f_deprecation, f_importance, f_fallback_for, f_verification "+
			"FROM %s WHERE f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)

		mappingRulesBytes, _ := jsoncodec.Marshal(testRelationType.MappingRules)

		rows := sqlmock.NewRows([]string{
			"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
			"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
			"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
		}).AddRow(
			"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
			"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
			"admin", "admin", testUpdateTime,
			"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		).AddRow(
			"rt2", "Relation Type 2", `"tag2"`, "comment2", "icon2", "color2", "detail2",
			"kn1", "main", "ot2", "ot3", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
			"admin", "admin", testUpdateTime,
			"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		)

		knID := "kn1"
		branch := "main"

		Convey("GetAllRelationTypesByKnID Success \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			relationTypes, err := rta.GetAllRelationTypesByKnID(testCtx, knID, branch)
			So(err, ShouldBeNil)
			So(len(relationTypes), ShouldEqual, 2)
			So(relationTypes["rt1"], ShouldNotBeNil)
			So(relationTypes["rt2"], ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetAllRelationTypesByKnID Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnError(expectedErr)

			relationTypes, err := rta.GetAllRelationTypesByKnID(testCtx, knID, branch)
			So(relationTypes, ShouldResemble, map[string]*interfaces.RelationType{})
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetAllRelationTypesByKnID Scan error \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, mappingRulesBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, "f_update_time", nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			relationTypes, err := rta.GetAllRelationTypesByKnID(testCtx, knID, branch)
			So(relationTypes, ShouldResemble, map[string]*interfaces.RelationType{})
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetAllRelationTypesByKnID Unmarshal mappingRules error \n", func() {
			invalidBytes := []byte("invalid json")
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
				"f_kn_id", "f_branch", "f_source_object_type_id", "f_target_object_type_id", "f_type", "f_mapping_rules",
				"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time", "f_reverse_name", "f_aliases", "f_cardinality", "f_constraints", "f_lifecycle_status", "f_deprecation", "f_importance", "f_fallback_for", "f_verification",
			}).AddRow(
				"rt1", "Relation Type 1", `"tag1"`, "comment", "icon", "color", "detail",
				"kn1", "main", "ot1", "ot2", interfaces.RELATION_TYPE_DIRECT, invalidBytes,
				"admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			)

			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			relationTypes, err := rta.GetAllRelationTypesByKnID(testCtx, knID, branch)
			So(relationTypes, ShouldResemble, map[string]*interfaces.RelationType{})
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_relationTypeAccess_ProcessQueryCondition(t *testing.T) {
	Convey("test processQueryCondition ", t, func() {
		appSetting := &common.AppSetting{}
		_, _ = MockNewRelationTypeAccess(appSetting)

		sqlBuilder := sq.Select("COUNT(f_id)").From(RT_TABLE_NAME)

		Convey("NamePattern query ", func() {
			query := interfaces.RelationTypesQueryParams{
				NamePattern: "name_a",
				KNID:        "kn1",
				Branch:      "main",
			}

			expectedSqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s "+
				"WHERE (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0) AND f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, _, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldEqual, expectedSqlStr)
		})

		Convey("Tag query ", func() {
			query := interfaces.RelationTypesQueryParams{
				Tag:    "tag1",
				KNID:   "kn1",
				Branch: "main",
			}

			expectedSqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s "+
				"WHERE instr(f_tags, ?) > 0 AND f_kn_id = ? AND f_branch = ?", RT_TABLE_NAME)

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, _, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldEqual, expectedSqlStr)
		})

		Convey("SourceObjectTypeIDs query ", func() {
			query := interfaces.RelationTypesQueryParams{
				SourceObjectTypeIDs: []string{"ot1", "ot2"},
				KNID:                "kn1",
				Branch:              "main",
			}

			expectedSqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s "+
				"WHERE f_kn_id = ? AND f_branch = ? AND f_source_object_type_id IN (?,?)", RT_TABLE_NAME)

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, _, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldEqual, expectedSqlStr)
		})

		Convey("TargetObjectTypeIDs query ", func() {
			query := interfaces.RelationTypesQueryParams{
				TargetObjectTypeIDs: []string{"ot1", "ot2"},
				KNID:                "kn1",
				Branch:              "main",
			}

			expectedSqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s "+
				"WHERE f_kn_id = ? AND f_branch = ? AND f_target_object_type_id IN (?,?)", RT_TABLE_NAME)

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, _, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldEqual, expectedSqlStr)
		})

		Convey("Empty Branch query ", func() {
			query := interfaces.RelationTypesQueryParams{
				KNID:   "kn1",
				Branch: "",
			}

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_branch = ?")
			So(len(vals), ShouldBeGreaterThan, 0)
		})
	})
}

func Test_relationTypeAccess_ListDeprecatedOrFallbackRelationTypeIDs(t *testing.T) {
	Convey("ListDeprecatedOrFallbackRelationTypeIDs reads the deprecated relation types and the fallback paths\n", t, func() {
		rta, smock := MockNewRelationTypeAccess(&common.AppSetting{})
		smock.ExpectQuery("SELECT f_id FROM t_relation_type WHERE f_kn_id = ? AND f_branch = ? AND (f_lifecycle_status = ? OR f_fallback_for IS NOT NULL)").
			WithArgs("kn1", "main", "deprecated").
			WillReturnRows(sqlmock.NewRows([]string{"f_id"}).AddRow("old_rel").AddRow("via_site"))
		ids, err := rta.ListDeprecatedOrFallbackRelationTypeIDs(testCtx, "kn1", "main")
		So(err, ShouldBeNil)
		So(ids, ShouldResemble, []string{"old_rel", "via_site"})
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_relationTypeAccess_ListDataResourceUsages(t *testing.T) {
	Convey("ListDataResourceUsages reads the relation types whose links are rows of exactly the resource\n", t, func() {
		rta, smock := MockNewRelationTypeAccess(&common.AppSetting{})
		smock.ExpectQuery("SELECT f_kn_id, f_branch, f_id, f_name, f_mapping_rules FROM t_relation_type "+
			"WHERE f_type = ? AND f_mapping_rules LIKE ? ORDER BY f_kn_id, f_id, f_branch").
			WithArgs("indirect", "%ds1%").
			WillReturnRows(sqlmock.NewRows([]string{"f_kn_id", "f_branch", "f_id", "f_name", "f_mapping_rules"}).
				AddRow("kn1", "main", "supplies", "供应", `{"backing_data_source":{"type":"resource","id":"ds1"},"source_mapping_rules":[],"target_mapping_rules":[]}`).
				AddRow("kn1", "main", "stores", "存放", `{"backing_data_source":{"type":"resource","id":"ds10"}}`))
		usages, err := rta.ListDataResourceUsages(testCtx, "ds1")
		So(err, ShouldBeNil)
		So(usages, ShouldResemble, []*interfaces.DataResourceUsage{
			{Kind: "relation_type", KNID: "kn1", Branch: "main", ID: "supplies", Name: "供应"},
		})
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}
