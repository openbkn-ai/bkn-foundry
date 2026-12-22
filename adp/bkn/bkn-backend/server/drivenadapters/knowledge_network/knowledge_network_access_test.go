// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knowledge_network

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	sq "github.com/Masterminds/squirrel"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	. "github.com/smartystreets/goconvey/convey"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

var (
	testUpdateTime = int64(1735786555379)
	testTags       = []string{"tag1", "tag2", "tag3"}

	testCtx = i18n.WithLanguage(context.Background(), i18n.DefaultLanguage)

	testKN = &interfaces.KN{
		KNID:   "kn1",
		KNName: "Knowledge Network 1",
		CommonInfo: interfaces.CommonInfo{
			Tags:          testTags,
			Comment:       "test comment",
			Icon:          "icon1",
			Color:         "color1",
			BKNRawContent: "detail1",
		},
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
		ModuleType: interfaces.MODULE_TYPE_KN,
	}
)

func MockNewKNAccess(appSetting *common.AppSetting) (*knowledgeNetworkAccess, sqlmock.Sqlmock) {
	db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	kna := &knowledgeNetworkAccess{
		appSetting: appSetting,
		db:         db,
	}
	return kna, smock
}

func Test_knowledgeNetworkAccess_ListAuthorizationResources(t *testing.T) {
	Convey("List authorization resources only reads knowledge-network IDs and names", t, func() {
		kna, smock := MockNewKNAccess(&common.AppSetting{})
		query := interfaces.AuthorizationResourcesQuery{
			PaginationQueryParameters: interfaces.PaginationQueryParameters{
				Offset: 1, Limit: 2, Sort: "f_name", Direction: interfaces.ASC_DIRECTION,
			},
			Name:   "supply",
			Branch: interfaces.MAIN_BRANCH,
		}

		smock.ExpectQuery("SELECT COUNT(f_id) FROM t_knowledge_network WHERE (f_branch = ? AND instr(f_name, ?) > 0)").
			WithArgs(interfaces.MAIN_BRANCH, "supply").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(f_id)"}).AddRow(3))
		smock.ExpectQuery("SELECT f_id, f_name FROM t_knowledge_network WHERE (f_branch = ? AND instr(f_name, ?) > 0) ORDER BY f_name asc, f_id asc LIMIT 2 OFFSET 1").
			WithArgs(interfaces.MAIN_BRANCH, "supply").
			WillReturnRows(sqlmock.NewRows([]string{"f_id", "f_name"}).AddRow("kn-2", "Supply B"))

		resources, total, err := kna.ListAuthorizationResources(testCtx, query)
		So(err, ShouldBeNil)
		So(total, ShouldEqual, 3)
		So(resources, ShouldResemble, []*interfaces.AuthorizationResource{{ID: "kn-2", Name: "Supply B"}})
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_knowledgeNetworkAccess_CheckKNExistByID(t *testing.T) {
	Convey("test CheckKNExistByID\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := "SELECT f_name FROM t_knowledge_network WHERE f_id = ? AND f_branch = ?"

		knID := "kn1"
		branch := "main"

		Convey("CheckKNExistByID Success \n", func() {
			rows := sqlmock.NewRows([]string{"f_name"}).AddRow("Knowledge Network 1")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			name, exists, err := kna.CheckKNExistByID(testCtx, knID, branch)
			So(err, ShouldBeNil)
			So(exists, ShouldBeTrue)
			So(name, ShouldEqual, "Knowledge Network 1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CheckKNExistByID Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnError(sql.ErrNoRows)

			name, exists, err := kna.CheckKNExistByID(testCtx, knID, branch)
			So(name, ShouldEqual, "")
			So(exists, ShouldBeFalse)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CheckKNExistByID Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnError(expectedErr)

			name, exists, err := kna.CheckKNExistByID(testCtx, knID, branch)
			So(name, ShouldEqual, "")
			So(exists, ShouldBeFalse)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_GetKNMCPIgnoreLocalIndex(t *testing.T) {
	Convey("test GetKNMCPIgnoreLocalIndex\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := "SELECT f_mcp_ignore_local_index FROM t_knowledge_network WHERE f_id = ? AND f_branch = ?"

		Convey("reads the main branch row \n", func() {
			rows := sqlmock.NewRows([]string{"f_mcp_ignore_local_index"}).AddRow(1)
			smock.ExpectQuery(sqlStr).WithArgs("kn1", interfaces.MAIN_BRANCH).WillReturnRows(rows)

			ignore, err := kna.GetKNMCPIgnoreLocalIndex(testCtx, "kn1")
			So(err, ShouldBeNil)
			So(ignore, ShouldBeTrue)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("reads false when the switch is off \n", func() {
			rows := sqlmock.NewRows([]string{"f_mcp_ignore_local_index"}).AddRow(0)
			smock.ExpectQuery(sqlStr).WithArgs("kn1", interfaces.MAIN_BRANCH).WillReturnRows(rows)

			ignore, err := kna.GetKNMCPIgnoreLocalIndex(testCtx, "kn1")
			So(err, ShouldBeNil)
			So(ignore, ShouldBeFalse)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("reads a missing network as false \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs("kn1", interfaces.MAIN_BRANCH).WillReturnError(sql.ErrNoRows)

			ignore, err := kna.GetKNMCPIgnoreLocalIndex(testCtx, "kn1")
			So(err, ShouldBeNil)
			So(ignore, ShouldBeFalse)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("returns a database error \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs("kn1", interfaces.MAIN_BRANCH).WillReturnError(expectedErr)

			ignore, err := kna.GetKNMCPIgnoreLocalIndex(testCtx, "kn1")
			So(err, ShouldResemble, expectedErr)
			So(ignore, ShouldBeFalse)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})
	})
}

func Test_knowledgeNetworkAccess_CheckKNExistByName(t *testing.T) {
	Convey("test CheckKNExistByName\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := "SELECT f_id FROM t_knowledge_network WHERE f_name = ? AND f_branch = ?"

		knName := "Knowledge Network 1"
		branch := "main"

		Convey("CheckKNExistByName Success \n", func() {
			rows := sqlmock.NewRows([]string{"f_id"}).AddRow("kn1")
			smock.ExpectQuery(sqlStr).WithArgs(knName, branch).WillReturnRows(rows)

			knID, exists, err := kna.CheckKNExistByName(testCtx, knName, branch)
			So(err, ShouldBeNil)
			So(exists, ShouldBeTrue)
			So(knID, ShouldEqual, "kn1")

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CheckKNExistByName Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knName, branch).WillReturnError(sql.ErrNoRows)

			knID, exists, err := kna.CheckKNExistByName(testCtx, knName, branch)
			So(knID, ShouldEqual, "")
			So(exists, ShouldBeFalse)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("CheckKNExistByName Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knName, branch).WillReturnError(expectedErr)

			knID, exists, err := kna.CheckKNExistByName(testCtx, knName, branch)
			So(knID, ShouldEqual, "")
			So(exists, ShouldBeFalse)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_CreateKN(t *testing.T) {
	Convey("test CreateKN\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("INSERT INTO %s (f_id,f_name,f_tags,f_comment,f_icon,f_color,f_bkn_raw_content,f_skill_content,"+
			"f_mcp_ignore_local_index,f_branch,f_creator,f_creator_type,f_create_time,f_updater,f_updater_type,f_update_time) "+
			"VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", KN_TABLE_NAME)

		Convey("CreateKN Success \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs().WillReturnResult(sqlmock.NewResult(1, 1))

			tx, _ := kna.db.Begin()
			err := kna.CreateKN(testCtx, tx, testKN)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		createArgs := func(mcpIgnoreLocalIndex bool) []driver.Value {
			return []driver.Value{"kn1", "Knowledge Network 1", sqlmock.AnyArg(), "test comment", "icon1", "color1",
				"detail1", "", mcpIgnoreLocalIndex, interfaces.MAIN_BRANCH, "admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime}
		}

		Convey("CreateKN stores false when the MCP setting is left out \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(createArgs(false)...).WillReturnResult(sqlmock.NewResult(1, 1))

			tx, _ := kna.db.Begin()
			So(kna.CreateKN(testCtx, tx, testKN), ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("CreateKN stores the MCP setting it is given \n", func() {
			kn := *testKN
			on := true
			kn.MCPIgnoreLocalIndex = &on
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(createArgs(true)...).WillReturnResult(sqlmock.NewResult(1, 1))

			tx, _ := kna.db.Begin()
			So(kna.CreateKN(testCtx, tx, &kn), ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("CreateKN Exec sql error\n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("some error1")
			smock.ExpectExec(sqlStr).WithArgs().WillReturnError(expectedErr)

			tx, _ := kna.db.Begin()
			err := kna.CreateKN(testCtx, tx, testKN)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

// Test_NewKNAccess is skipped because NewKNAccess requires a real database connection.
// Unit tests use MockNewKNAccess instead.
// func Test_NewKNAccess(t *testing.T) {
// 	Convey("test NewKNAccess\n", t, func() {
// 		appSetting := &common.AppSetting{
// 			DBSetting: libdb.DBSetting{
// 				Host:     "localhost",
// 				Port:     3306,
// 				Username: "test",
// 				Password: "test",
// 				DBName:   "test",
// 			},
// 		}
//
// 		Convey("NewKNAccess Success\n", func() {
// 			access := NewKNAccess(appSetting)
// 			So(access, ShouldNotBeNil)
//
// 			// The second call should return the same instance (singleton pattern).
// 			access2 := NewKNAccess(appSetting)
// 			So(access2, ShouldEqual, access)
// 		})
// 	})
// }

func Test_knowledgeNetworkAccess_ListKNs(t *testing.T) {
	Convey("test ListKNs\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, f_skill_content, f_mcp_ignore_local_index, "+
			"f_branch, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time "+
			"FROM %s WHERE %s", KN_TABLE_NAME, oneRowPerNetwork)

		rows := sqlmock.NewRows([]string{
			"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content", "f_mcp_ignore_local_index",
			"f_branch", "f_creator", "f_creator_type", "f_create_time",
			"f_updater", "f_updater_type", "f_update_time",
		}).AddRow(
			"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "skill", int64(1),
			"main", "admin", "admin", testUpdateTime,
			"admin", "admin", testUpdateTime,
		)

		query := interfaces.KNsQueryParams{}

		Convey("ListKNs Success \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			kns, err := kna.ListKNs(testCtx, query)
			So(err, ShouldBeNil)
			So(len(kns), ShouldEqual, 1)
			So(kns[0].KNID, ShouldEqual, "kn1")
			So(kns[0].MCPIgnoreLocalIndex, ShouldNotBeNil)
			So(*kns[0].MCPIgnoreLocalIndex, ShouldBeTrue)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKNs Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(sqlmock.NewRows(nil))

			kns, err := kna.ListKNs(testCtx, query)
			So(kns, ShouldResemble, []*interfaces.KN{})
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKNs Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			kns, err := kna.ListKNs(testCtx, query)
			So(kns, ShouldResemble, []*interfaces.KN{})
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKNs Scan error \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content", "f_mcp_ignore_local_index",
				"f_branch", "f_creator", "f_creator_type", "f_create_time",
				"f_updater", "f_updater_type", "f_update_time", "f_update_time",
			}).AddRow(
				"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "detail", int64(1),
				"main", "admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, "testUpdateTime",
			)

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			kns, err := kna.ListKNs(testCtx, query)
			So(kns, ShouldResemble, []*interfaces.KN{})
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKNs with all query params \n", func() {
			queryWithAll := interfaces.KNsQueryParams{
				NamePattern: "test",
				Tag:         "tag1",
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Offset:    10,
					Limit:     20,
					Sort:      "f_name",
					Direction: "ASC",
				},
			}
			sqlStrWithAll := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, f_skill_content, f_mcp_ignore_local_index, "+
				"f_branch, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time "+
				"FROM %s WHERE %s AND (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0) AND instr(f_tags, ?) > 0 ORDER BY f_name ASC LIMIT 20 OFFSET 10",
				KN_TABLE_NAME, oneRowPerNetwork)

			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content", "f_mcp_ignore_local_index",
				"f_branch", "f_creator", "f_creator_type", "f_create_time",
				"f_updater", "f_updater_type", "f_update_time",
			})

			smock.ExpectQuery(sqlStrWithAll).WithArgs(interfaces.MAIN_BRANCH, "test", "test", `"tag1"`).WillReturnRows(rows)

			kns, err := kna.ListKNs(testCtx, queryWithAll)
			So(err, ShouldBeNil)
			So(kns, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_GetKNsTotal(t *testing.T) {
	Convey("test GetKNsTotal\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s WHERE %s", KN_TABLE_NAME, oneRowPerNetwork)

		rows := sqlmock.NewRows([]string{"COUNT(f_id)"}).AddRow(1)

		query := interfaces.KNsQueryParams{}

		Convey("GetKNsTotal Success\n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			total, err := kna.GetKNsTotal(testCtx, query)
			So(total, ShouldEqual, 1)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetKNsTotal Failed  Query error\n", func() {
			expectedErr := errors.New("Query error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			total, err := kna.GetKNsTotal(testCtx, query)
			So(total, ShouldEqual, 0)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetKNsTotal with all query params \n", func() {
			queryWithAll := interfaces.KNsQueryParams{
				NamePattern: "test",
				Tag:         "tag1",
			}
			sqlStrWithAll := fmt.Sprintf("SELECT COUNT(f_id) FROM %s WHERE %s AND (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0) AND instr(f_tags, ?) > 0", KN_TABLE_NAME, oneRowPerNetwork)

			rows := sqlmock.NewRows([]string{"COUNT(f_id)"}).AddRow(5)
			smock.ExpectQuery(sqlStrWithAll).WithArgs().WillReturnRows(rows)

			total, err := kna.GetKNsTotal(testCtx, queryWithAll)
			So(total, ShouldEqual, 5)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_GetKNByID(t *testing.T) {
	Convey("test GetKNByID\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, f_skill_content, f_mcp_ignore_local_index, "+
			"f_branch, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time "+
			"FROM %s WHERE f_id = ? AND f_branch = ?", KN_TABLE_NAME)

		knID := "kn1"
		branch := "main"

		Convey("GetKNByID Success \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content", "f_mcp_ignore_local_index",
				"f_branch", "f_creator", "f_creator_type", "f_create_time",
				"f_updater", "f_updater_type", "f_update_time",
			}).AddRow(
				"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "detail", int64(1),
				"main", "admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime,
			)

			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			kn, err := kna.GetKNByID(testCtx, knID, branch)
			So(err, ShouldBeNil)
			So(kn, ShouldNotBeNil)
			So(kn.KNID, ShouldEqual, "kn1")
			So(kn.MCPIgnoreLocalIndex, ShouldNotBeNil)
			So(*kn.MCPIgnoreLocalIndex, ShouldBeTrue)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetKNByID carries a stored false MCP setting \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content", "f_mcp_ignore_local_index",
				"f_branch", "f_creator", "f_creator_type", "f_create_time",
				"f_updater", "f_updater_type", "f_update_time",
			}).AddRow(
				"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "detail", int64(0),
				"main", "admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime,
			)
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnRows(rows)

			kn, err := kna.GetKNByID(testCtx, knID, branch)
			So(err, ShouldBeNil)
			So(kn.MCPIgnoreLocalIndex, ShouldNotBeNil)
			So(*kn.MCPIgnoreLocalIndex, ShouldBeFalse)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("GetKNByID Success no row \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnError(sql.ErrNoRows)

			kn, err := kna.GetKNByID(testCtx, knID, branch)
			So(kn, ShouldBeNil)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetKNByID Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs(knID, branch).WillReturnError(expectedErr)

			kn, err := kna.GetKNByID(testCtx, knID, branch)
			So(kn, ShouldBeNil)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_UpdateKN(t *testing.T) {
	Convey("Test UpdateKN\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		// Basic info belongs to the network and goes to every branch; content belongs to one branch.
		infoSQL := fmt.Sprintf("UPDATE %s SET f_color = ?, f_comment = ?, f_icon = ?, f_name = ?, "+
			"f_tags = ?, f_update_time = ?, f_updater = ?, f_updater_type = ? WHERE f_id = ?", KN_TABLE_NAME)
		contentSQL := fmt.Sprintf("UPDATE %s SET f_bkn_raw_content = ?, f_skill_content = ? "+
			"WHERE f_branch = ? AND f_id = ?", KN_TABLE_NAME)
		rawOnlySQL := fmt.Sprintf("UPDATE %s SET f_bkn_raw_content = ? WHERE f_branch = ? AND f_id = ?", KN_TABLE_NAME)

		kn := &interfaces.KN{
			KNID:   "kn1",
			KNName: "Updated Knowledge Network",
			CommonInfo: interfaces.CommonInfo{
				Tags:          testTags,
				Comment:       "updated comment",
				Icon:          "icon1",
				Color:         "color1",
				BKNRawContent: "raw",
			},
			SkillContent: "skill",
			Branch:       "dev",
			Updater: interfaces.AccountInfo{
				ID:   "admin",
				Type: "admin",
			},
			UpdateTime: testUpdateTime,
		}

		Convey("UpdateKN Success \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(infoSQL).WillReturnResult(sqlmock.NewResult(0, 2))
			smock.ExpectExec(contentSQL).WithArgs("raw", "skill", "dev", "kn1").WillReturnResult(sqlmock.NewResult(0, 1))

			tx, _ := kna.db.Begin()
			err := kna.UpdateKN(testCtx, tx, kn)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("UpdateKN keeps the stored skill content \n", func() {
			keep := *kn
			keep.KeepSkillContent = true
			smock.ExpectBegin()
			smock.ExpectExec(infoSQL).WillReturnResult(sqlmock.NewResult(0, 2))
			smock.ExpectExec(rawOnlySQL).WithArgs("raw", "dev", "kn1").WillReturnResult(sqlmock.NewResult(0, 1))

			tx, _ := kna.db.Begin()
			err := kna.UpdateKN(testCtx, tx, &keep)
			So(err, ShouldBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("UpdateKN writes the MCP setting to every branch \n", func() {
			withSetting := *kn
			off := false
			withSetting.MCPIgnoreLocalIndex = &off
			settingSQL := fmt.Sprintf("UPDATE %s SET f_color = ?, f_comment = ?, f_icon = ?, f_mcp_ignore_local_index = ?, "+
				"f_name = ?, f_tags = ?, f_update_time = ?, f_updater = ?, f_updater_type = ? WHERE f_id = ?", KN_TABLE_NAME)
			smock.ExpectBegin()
			smock.ExpectExec(settingSQL).
				WithArgs("color1", "updated comment", "icon1", false, "Updated Knowledge Network", sqlmock.AnyArg(),
					testUpdateTime, "admin", "admin", "kn1").
				WillReturnResult(sqlmock.NewResult(0, 2))
			smock.ExpectExec(contentSQL).WithArgs("raw", "skill", "dev", "kn1").WillReturnResult(sqlmock.NewResult(0, 1))

			tx, _ := kna.db.Begin()
			So(kna.UpdateKN(testCtx, tx, &withSetting), ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("UpdateKN failed on basic info \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("prepare error")
			smock.ExpectExec(infoSQL).WillReturnError(expectedErr)

			tx, _ := kna.db.Begin()
			err := kna.UpdateKN(testCtx, tx, kn)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		// MariaDB counts changed rows only; an existence check tells a no-op write from a missing row.
		existsSQL := fmt.Sprintf("SELECT 1 FROM %s WHERE f_branch = ? AND f_id = ? LIMIT 1", KN_TABLE_NAME)

		Convey("UpdateKN succeeds when the branch row already holds the content \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(infoSQL).WillReturnResult(sqlmock.NewResult(0, 2))
			smock.ExpectExec(contentSQL).WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsSQL).WithArgs("dev", "kn1").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))

			tx, _ := kna.db.Begin()
			So(kna.UpdateKN(testCtx, tx, kn), ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("UpdateKN reports a branch the network is not on \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(infoSQL).WillReturnResult(sqlmock.NewResult(0, 1))
			smock.ExpectExec(contentSQL).WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsSQL).WithArgs("dev", "kn1").WillReturnRows(sqlmock.NewRows([]string{"1"}))

			tx, _ := kna.db.Begin()
			So(errors.Is(kna.UpdateKN(testCtx, tx, kn), common.ErrRowNotFound), ShouldBeTrue)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("UpdateKN failed on branch content \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("exec error")
			smock.ExpectExec(infoSQL).WillReturnResult(sqlmock.NewResult(0, 2))
			smock.ExpectExec(contentSQL).WillReturnError(expectedErr)

			tx, _ := kna.db.Begin()
			err := kna.UpdateKN(testCtx, tx, kn)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_UpdateKNDetail(t *testing.T) {
	Convey("Test UpdateKNDetail\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("UPDATE %s SET f_bkn_raw_content = ? WHERE f_branch = ? AND f_id = ?", KN_TABLE_NAME)
		existsStr := fmt.Sprintf("SELECT 1 FROM %s WHERE f_branch = ? AND f_id = ? LIMIT 1", KN_TABLE_NAME)

		knID := "kn1"
		branch := "main"
		detail := "updated detail"

		Convey("UpdateKNDetail Success \n", func() {
			smock.ExpectExec(sqlStr).WithArgs(detail, branch, knID).WillReturnResult(sqlmock.NewResult(1, 1))

			err := kna.UpdateKNDetail(testCtx, nil, knID, branch, detail)
			So(err, ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("UpdateKNDetail Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectExec(sqlStr).WithArgs(detail, branch, knID).WillReturnError(expectedErr)

			err := kna.UpdateKNDetail(testCtx, nil, knID, branch, detail)
			So(err, ShouldResemble, expectedErr)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		// MariaDB counts changed rows only: zero rows with the row present is a write that
		// changed nothing.
		Convey("Zero rows on an existing branch row is not an error \n", func() {
			smock.ExpectExec(sqlStr).WithArgs(detail, branch, knID).WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsStr).WithArgs(branch, knID).WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))

			err := kna.UpdateKNDetail(testCtx, nil, knID, branch, detail)
			So(err, ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		// A branch replaced or removed after it was read, such as a version branch purged or
		// main replaced by a publish, must not pass as written.
		Convey("Zero rows on a missing branch row returns ErrRowNotFound \n", func() {
			smock.ExpectExec(sqlStr).WithArgs(detail, branch, knID).WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsStr).WithArgs(branch, knID).WillReturnRows(sqlmock.NewRows([]string{"1"}))

			err := kna.UpdateKNDetail(testCtx, nil, knID, branch, detail)
			So(errors.Is(err, common.ErrRowNotFound), ShouldBeTrue)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("Runs the write and the existence check on the given transaction \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(detail, branch, knID).WillReturnResult(sqlmock.NewResult(0, 0))
			smock.ExpectQuery(existsStr).WithArgs(branch, knID).WillReturnRows(sqlmock.NewRows([]string{"1"}))
			smock.ExpectRollback()

			tx, err := kna.db.Begin()
			So(err, ShouldBeNil)
			err = kna.UpdateKNDetail(testCtx, tx, knID, branch, detail)
			So(errors.Is(err, common.ErrRowNotFound), ShouldBeTrue)
			So(tx.Rollback(), ShouldBeNil)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("UpdateKNDetail RowsAffected error \n", func() {
			expectedErr := errors.New("Get RowsAffected error")
			smock.ExpectExec(sqlStr).WithArgs(detail, branch, knID).WillReturnResult(sqlmock.NewErrorResult(expectedErr))

			err := kna.UpdateKNDetail(testCtx, nil, knID, branch, detail)
			So(err, ShouldResemble, expectedErr)
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})
	})
}

func Test_knowledgeNetworkAccess_ListKNBranches(t *testing.T) {
	Convey("Test ListKNBranches\n", t, func() {
		kna, smock := MockNewKNAccess(&common.AppSetting{})
		sqlStr := fmt.Sprintf("SELECT f_branch FROM %s WHERE f_id = ? ORDER BY f_branch", KN_TABLE_NAME)

		Convey("Returns every branch of the network\n", func() {
			smock.ExpectQuery(sqlStr).WithArgs("kn1").
				WillReturnRows(sqlmock.NewRows([]string{"f_branch"}).AddRow("dev").AddRow("main"))
			branches, err := kna.ListKNBranches(testCtx, "kn1")
			So(err, ShouldBeNil)
			So(branches, ShouldResemble, []string{"dev", "main"})
			So(smock.ExpectationsWereMet(), ShouldBeNil)
		})

		Convey("Returns the query error\n", func() {
			expectedErr := errors.New("query error")
			smock.ExpectQuery(sqlStr).WithArgs("kn1").WillReturnError(expectedErr)
			_, err := kna.ListKNBranches(testCtx, "kn1")
			So(err, ShouldResemble, expectedErr)
		})
	})
}

func Test_knowledgeNetworkAccess_DeleteKN(t *testing.T) {
	Convey("Test DeleteKN\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("DELETE FROM %s WHERE f_id = ? AND f_branch = ?", KN_TABLE_NAME)

		knID := "kn1"
		branch := "main"

		Convey("DeleteKN Success \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(knID, branch).WillReturnResult(sqlmock.NewResult(1, 1))

			tx, _ := kna.db.Begin()
			rowsAffected, err := kna.DeleteKN(testCtx, tx, knID, branch)
			So(err, ShouldBeNil)
			So(rowsAffected, ShouldEqual, 1)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteKN Failed dbExec \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("dbExec error")
			smock.ExpectExec(sqlStr).WithArgs(knID, branch).WillReturnError(expectedErr)

			tx, _ := kna.db.Begin()
			_, err := kna.DeleteKN(testCtx, tx, knID, branch)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteKN Failed RowsAffected \n", func() {
			smock.ExpectBegin()
			expectedErr := errors.New("Get RowsAffected error")
			smock.ExpectExec(sqlStr).WithArgs(knID, branch).WillReturnResult(sqlmock.NewErrorResult(expectedErr))

			tx, _ := kna.db.Begin()
			_, err := kna.DeleteKN(testCtx, tx, knID, branch)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("DeleteKN RowsAffected != 1 \n", func() {
			smock.ExpectBegin()
			smock.ExpectExec(sqlStr).WithArgs(knID, branch).WillReturnResult(sqlmock.NewResult(0, 0))

			tx, _ := kna.db.Begin()
			rowsAffected, err := kna.DeleteKN(testCtx, tx, knID, branch)
			So(err, ShouldBeNil)
			So(rowsAffected, ShouldEqual, 0)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_GetAllKNs(t *testing.T) {
	Convey("test GetAllKNs\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, f_skill_content, "+
			"f_branch, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time "+
			"FROM %s", KN_TABLE_NAME)

		rows := sqlmock.NewRows([]string{
			"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content",
			"f_branch", "f_creator", "f_creator_type", "f_create_time",
			"f_updater", "f_updater_type", "f_update_time",
		}).AddRow(
			"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "skill",
			"main", "admin", "admin", testUpdateTime,
			"admin", "admin", testUpdateTime,
		).AddRow(
			"kn1", "Knowledge Network 1", `"tag2"`, "comment2", "icon2", "color2", "detail2", "skill2",
			"dev", "admin", "admin", testUpdateTime,
			"admin", "admin", testUpdateTime,
		)

		// Every branch of a network is its own row; none may hide another.
		Convey("GetAllKNs Success \n", func() {
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			kns, err := kna.GetAllKNs(testCtx)
			So(err, ShouldBeNil)
			So(len(kns), ShouldEqual, 2)
			So([]string{kns[0].KNID + "/" + kns[0].Branch, kns[1].KNID + "/" + kns[1].Branch},
				ShouldResemble, []string{"kn1/main", "kn1/dev"})

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetAllKNs Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			kns, err := kna.GetAllKNs(testCtx)
			So(kns, ShouldBeEmpty)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetAllKNs Scan error \n", func() {
			rows := sqlmock.NewRows([]string{
				"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content",
				"f_branch", "f_creator", "f_creator_type", "f_create_time",
				"f_updater", "f_updater_type", "f_update_time", "f_update_time",
			}).AddRow(
				"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "skill",
				"main", "admin", "admin", testUpdateTime,
				"admin", "admin", testUpdateTime, "testUpdateTime",
			)

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			kns, err := kna.GetAllKNs(testCtx)
			So(kns, ShouldBeEmpty)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_GetAllMainBranchKNs(t *testing.T) {
	Convey("GetAllMainBranchKNs filters non-published branches", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)
		sqlStr := fmt.Sprintf("SELECT f_id, f_name, f_tags, f_comment, f_icon, f_color, f_bkn_raw_content, f_skill_content, "+
			"f_branch, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time "+
			"FROM %s WHERE f_branch = ?", KN_TABLE_NAME)
		rows := sqlmock.NewRows([]string{
			"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content", "f_skill_content",
			"f_branch", "f_creator", "f_creator_type", "f_create_time",
			"f_updater", "f_updater_type", "f_update_time",
		}).AddRow(
			"kn1", "Knowledge Network 1", `"tag1"`, "comment", "icon", "color", "detail", "skill",
			interfaces.MAIN_BRANCH, "admin", "user", testUpdateTime,
			"admin", "user", testUpdateTime,
		)
		smock.ExpectQuery(sqlStr).WithArgs(interfaces.MAIN_BRANCH).WillReturnRows(rows)

		kns, err := kna.GetAllMainBranchKNs(testCtx)
		So(err, ShouldBeNil)
		So(len(kns), ShouldEqual, 1)
		So(kns["kn1"].Branch, ShouldEqual, interfaces.MAIN_BRANCH)
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_knowledgeNetworkAccess_ListKnSrcs(t *testing.T) {
	Convey("test ListKnSrcs\n", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		sqlStr := fmt.Sprintf("SELECT f_id, f_name FROM %s WHERE %s", KN_TABLE_NAME, oneRowPerNetwork)

		query := interfaces.KNsQueryParams{}

		Convey("ListKnSrcs Success \n", func() {
			rows := sqlmock.NewRows([]string{"f_id", "f_name"}).
				AddRow("kn1", "Knowledge Network 1").
				AddRow("kn2", "Knowledge Network 2")

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			srcs, err := kna.ListKnSrcs(testCtx, query)
			So(err, ShouldBeNil)
			So(len(srcs), ShouldEqual, 2)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKnSrcs Failed \n", func() {
			expectedErr := errors.New("some error")
			smock.ExpectQuery(sqlStr).WithArgs().WillReturnError(expectedErr)

			srcs, err := kna.ListKnSrcs(testCtx, query)
			So(srcs, ShouldResemble, []interfaces.PermissionResource{})
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKnSrcs Scan error \n", func() {
			rows := sqlmock.NewRows([]string{"f_id", "f_name", "f_update_time"}).
				AddRow("kn1", "Knowledge Network 1", "testUpdateTime")

			smock.ExpectQuery(sqlStr).WithArgs().WillReturnRows(rows)

			srcs, err := kna.ListKnSrcs(testCtx, query)
			So(srcs, ShouldResemble, []interfaces.PermissionResource{})
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("ListKnSrcs with NamePattern and Sort \n", func() {
			queryWithParams := interfaces.KNsQueryParams{
				NamePattern: "test",
				PaginationQueryParameters: interfaces.PaginationQueryParameters{
					Sort:      "f_name",
					Direction: "ASC",
				},
			}
			sqlStrWithParams := fmt.Sprintf("SELECT f_id, f_name FROM %s WHERE %s AND (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0) ORDER BY f_name ASC", KN_TABLE_NAME, oneRowPerNetwork)

			rows := sqlmock.NewRows([]string{"f_id", "f_name"}).
				AddRow("kn1", "Knowledge Network 1")

			smock.ExpectQuery(sqlStrWithParams).WithArgs().WillReturnRows(rows)

			srcs, err := kna.ListKnSrcs(testCtx, queryWithParams)
			So(err, ShouldBeNil)
			So(len(srcs), ShouldEqual, 1)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}

func Test_knowledgeNetworkAccess_ListKNChildResourceCandidates(t *testing.T) {
	Convey("List child authorization identities for multiple knowledge networks", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)
		knIDs := []string{"kn1", "kn2"}

		queries := make([]string, 0, len(knChildResourceTables))
		for _, childTable := range knChildResourceTables {
			query, _, err := sq.Select().
				Column(sq.Expr("? AS f_resource_type", childTable.resourceType)).
				Column("f_kn_id").
				Column("f_id").
				From(childTable.tableName).
				Where(sq.Eq{"f_kn_id": knIDs}).
				Where(sq.Eq{"f_branch": interfaces.MAIN_BRANCH}).
				ToSql()
			So(err, ShouldBeNil)
			queries = append(queries, query)
		}
		expectedSQL := strings.Join(queries, " UNION ALL ")
		rows := sqlmock.NewRows([]string{"f_resource_type", "f_kn_id", "f_id"}).
			AddRow(interfaces.RESOURCE_TYPE_OBJECT_TYPE, "kn1", "ot1").
			AddRow(interfaces.RESOURCE_TYPE_RELATION_TYPE, "kn2", "rt1")
		smock.ExpectQuery(expectedSQL).WithArgs(
			interfaces.RESOURCE_TYPE_CONCEPT_GROUP, "kn1", "kn2", interfaces.MAIN_BRANCH,
			interfaces.RESOURCE_TYPE_OBJECT_TYPE, "kn1", "kn2", interfaces.MAIN_BRANCH,
			interfaces.RESOURCE_TYPE_RELATION_TYPE, "kn1", "kn2", interfaces.MAIN_BRANCH,
			interfaces.RESOURCE_TYPE_ACTION_TYPE, "kn1", "kn2", interfaces.MAIN_BRANCH,
			interfaces.RESOURCE_TYPE_METRIC, "kn1", "kn2", interfaces.MAIN_BRANCH,
			interfaces.RESOURCE_TYPE_RISK_TYPE, "kn1", "kn2", interfaces.MAIN_BRANCH,
		).WillReturnRows(rows)

		candidates, err := kna.ListKNChildResourceCandidates(testCtx, knIDs, interfaces.MAIN_BRANCH)
		So(err, ShouldBeNil)
		So(candidates, ShouldResemble, []interfaces.KNChildResourceCandidate{
			{Type: interfaces.RESOURCE_TYPE_OBJECT_TYPE, KNID: "kn1", ResourceID: "ot1"},
			{Type: interfaces.RESOURCE_TYPE_RELATION_TYPE, KNID: "kn2", ResourceID: "rt1"},
		})
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})

	Convey("Empty knowledge network input avoids a database query", t, func() {
		appSetting := &common.AppSetting{}
		kna, smock := MockNewKNAccess(appSetting)

		candidates, err := kna.ListKNChildResourceCandidates(testCtx, nil, interfaces.MAIN_BRANCH)
		So(err, ShouldBeNil)
		So(candidates, ShouldResemble, []interfaces.KNChildResourceCandidate{})
		So(smock.ExpectationsWereMet(), ShouldBeNil)
	})
}

func Test_knowledgeNetworkAccess_ProcessQueryCondition(t *testing.T) {
	Convey("test processQueryCondition ", t, func() {
		appSetting := &common.AppSetting{}
		_, _ = MockNewKNAccess(appSetting)

		sqlBuilder := sq.Select("COUNT(f_id)").From(KN_TABLE_NAME)

		// A network with rows on several branches is listed once: main when it exists, otherwise its
		// first branch by name.
		Convey("Lists one row per network ", func() {
			sqlStr, args, _ := processQueryCondition(interfaces.KNsQueryParams{}, sqlBuilder).ToSql()
			So(sqlStr, ShouldEqual, fmt.Sprintf("SELECT COUNT(f_id) FROM %s WHERE %s", KN_TABLE_NAME, oneRowPerNetwork))
			So(args, ShouldResemble, []any{interfaces.MAIN_BRANCH})
		})

		Convey("NamePattern query ", func() {
			query := interfaces.KNsQueryParams{
				NamePattern: "name_a",
			}

			expectedSqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s "+
				"WHERE %s AND (instr(f_name, ?) > 0 OR instr(f_id, ?) > 0)", KN_TABLE_NAME, oneRowPerNetwork)

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, _, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldEqual, expectedSqlStr)
		})

		Convey("Tag query ", func() {
			query := interfaces.KNsQueryParams{
				Tag: "tag1",
			}

			expectedSqlStr := fmt.Sprintf("SELECT COUNT(f_id) FROM %s "+
				"WHERE %s AND instr(f_tags, ?) > 0", KN_TABLE_NAME, oneRowPerNetwork)

			sqlBuilder := processQueryCondition(query, sqlBuilder)
			sqlStr, _, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldEqual, expectedSqlStr)
		})

	})
}

func Test_knowledgeNetworkAccess_ProcessConceptGroupRelationsQueryCondition(t *testing.T) {
	Convey("test processConceptGroupRelationsQueryCondition", t, func() {
		appSetting := &common.AppSetting{}
		_, _ = MockNewKNAccess(appSetting)

		sqlBuilder := sq.Select("f_concept_id").From("t_concept_group_relation AS cgr")

		Convey("KNID query", func() {
			query := interfaces.ConceptGroupRelationsQueryParams{
				KNID: "kn1",
			}

			sqlBuilder := processConceptGroupRelationsQueryCondition(query, sqlBuilder, "cgr.")
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_kn_id")
			So(len(vals), ShouldBeGreaterThan, 0)
		})

		Convey("Branch query", func() {
			query := interfaces.ConceptGroupRelationsQueryParams{
				Branch: "main",
			}

			sqlBuilder := processConceptGroupRelationsQueryCondition(query, sqlBuilder, "cgr.")
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_branch")
			So(len(vals), ShouldBeGreaterThan, 0)
		})

		Convey("Empty Branch query", func() {
			query := interfaces.ConceptGroupRelationsQueryParams{
				Branch: "",
			}

			sqlBuilder := processConceptGroupRelationsQueryCondition(query, sqlBuilder, "cgr.")
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_branch")
			So(len(vals), ShouldBeGreaterThan, 0)
		})

		Convey("CGIDs query", func() {
			query := interfaces.ConceptGroupRelationsQueryParams{
				CGIDs: []string{"cg1", "cg2"},
			}

			sqlBuilder := processConceptGroupRelationsQueryCondition(query, sqlBuilder, "cgr.")
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_group_id")
			So(len(vals), ShouldBeGreaterThan, 0)
		})

		Convey("ConceptType query", func() {
			query := interfaces.ConceptGroupRelationsQueryParams{
				ConceptType: "object_type",
			}

			sqlBuilder := processConceptGroupRelationsQueryCondition(query, sqlBuilder, "cgr.")
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_concept_type")
			So(len(vals), ShouldBeGreaterThan, 0)
		})

		Convey("OTIDs query", func() {
			query := interfaces.ConceptGroupRelationsQueryParams{
				OTIDs: []string{"ot1", "ot2"},
			}

			sqlBuilder := processConceptGroupRelationsQueryCondition(query, sqlBuilder, "cgr.")
			sqlStr, vals, _ := sqlBuilder.ToSql()
			So(sqlStr, ShouldContainSubstring, "f_concept_id")
			So(len(vals), ShouldBeGreaterThan, 0)
		})
	})
}

func Test_knowledgeNetworkAccess_GetNeighborPathsBatch(t *testing.T) {
	Convey("test GetNeighborPathsBatch", t, func() {
		appSetting := &common.AppSetting{}
		// Use QueryMatcherRegexp to match complex SQL.
		db, smock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
		kna := &knowledgeNetworkAccess{
			appSetting: appSetting,
			db:         db,
		}

		otIDs := []string{"ot1"}
		query := interfaces.RelationTypePathsBaseOnSource{
			KNID:   "kn1",
			Branch: "main",
		}

		Convey("GetNeighborPathsBatch forward direction query error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			expectedErr := errors.New("query error")
			// Match SQL containing forward and rt.f_source_object_type_id.
			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnError(expectedErr)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch backward direction query error", func() {
			query.Direction = interfaces.DIRECTION_BACKWARD
			expectedErr := errors.New("query error")
			// Match SQL containing backward and rt.f_target_object_type_id.
			smock.ExpectQuery(`.*backward.*rt\.f_target_object_type_id.*`).WillReturnError(expectedErr)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch bidirectional direction query error", func() {
			query.Direction = interfaces.DIRECTION_BIDIRECTIONAL
			expectedErr := errors.New("query error")
			// Match SQL containing UNION ALL.
			smock.ExpectQuery(`.*UNION ALL.*`).WillReturnError(expectedErr)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldResemble, expectedErr)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch scan error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			rows := sqlmock.NewRows([]string{
				"direction", "source_id", "neighbor_id", "rt_id", "rt_name",
				"source_ot_id", "target_ot_id", "rt_type", "mapping_rules",
				"ot_id", "ot_name", "data_source", "data_properties",
				"logic_properties", "primary_keys", "display_key", "display_key",
			}).AddRow(
				"forward", "ot1", "ot2", "rt1", "Relation 1",
				"ot1", "ot2", "direct", []byte("[]"),
				"ot2", "Object Type 2", []byte("{}"), []byte("[]"),
				[]byte("[]"), []byte("[]"), "id", "id",
			)

			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnRows(rows)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch unmarshal mappingRules error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			rows := sqlmock.NewRows([]string{
				"direction", "source_id", "neighbor_id", "rt_id", "rt_name",
				"source_ot_id", "target_ot_id", "rt_type", "mapping_rules",
				"ot_id", "ot_name", "data_source", "data_properties",
				"logic_properties", "primary_keys", "display_key",
			}).AddRow(
				"forward", "ot1", "ot2", "rt1", "Relation 1",
				"ot1", "ot2", "direct", []byte("invalid json"),
				"ot2", "Object Type 2", []byte("{}"), []byte("[]"),
				[]byte("[]"), []byte("[]"), "id",
			)

			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnRows(rows)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch unmarshal dataSource error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			rows := sqlmock.NewRows([]string{
				"direction", "source_id", "neighbor_id", "rt_id", "rt_name",
				"source_ot_id", "target_ot_id", "rt_type", "mapping_rules",
				"ot_id", "ot_name", "data_source", "data_properties",
				"logic_properties", "primary_keys", "display_key",
			}).AddRow(
				"forward", "ot1", "ot2", "rt1", "Relation 1",
				"ot1", "ot2", "direct", []byte("[]"),
				"ot2", "Object Type 2", []byte("invalid json"), []byte("[]"),
				[]byte("[]"), []byte("[]"), "id",
			)

			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnRows(rows)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch unmarshal dataProperties error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			rows := sqlmock.NewRows([]string{
				"direction", "source_id", "neighbor_id", "rt_id", "rt_name",
				"source_ot_id", "target_ot_id", "rt_type", "mapping_rules",
				"ot_id", "ot_name", "data_source", "data_properties",
				"logic_properties", "primary_keys", "display_key",
			}).AddRow(
				"forward", "ot1", "ot2", "rt1", "Relation 1",
				"ot1", "ot2", "direct", []byte("[]"),
				"ot2", "Object Type 2", []byte("{}"), []byte("invalid json"),
				[]byte("[]"), []byte("[]"), "id",
			)

			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnRows(rows)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch unmarshal logicProperties error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			rows := sqlmock.NewRows([]string{
				"direction", "source_id", "neighbor_id", "rt_id", "rt_name",
				"source_ot_id", "target_ot_id", "rt_type", "mapping_rules",
				"ot_id", "ot_name", "data_source", "data_properties",
				"logic_properties", "primary_keys", "display_key",
			}).AddRow(
				"forward", "ot1", "ot2", "rt1", "Relation 1",
				"ot1", "ot2", "direct", []byte("[]"),
				"ot2", "Object Type 2", []byte("{}"), []byte("[]"),
				[]byte("invalid json"), []byte("[]"), "id",
			)

			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnRows(rows)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})

		Convey("GetNeighborPathsBatch unmarshal primaryKeys error", func() {
			query.Direction = interfaces.DIRECTION_FORWARD
			rows := sqlmock.NewRows([]string{
				"direction", "source_id", "neighbor_id", "rt_id", "rt_name",
				"source_ot_id", "target_ot_id", "rt_type", "mapping_rules",
				"ot_id", "ot_name", "data_source", "data_properties",
				"logic_properties", "primary_keys", "display_key",
			}).AddRow(
				"forward", "ot1", "ot2", "rt1", "Relation 1",
				"ot1", "ot2", "direct", []byte("[]"),
				"ot2", "Object Type 2", []byte("{}"), []byte("[]"),
				[]byte("[]"), []byte("invalid json"), "id",
			)

			smock.ExpectQuery(`.*forward.*rt\.f_source_object_type_id.*`).WillReturnRows(rows)

			result, err := kna.GetNeighborPathsBatch(testCtx, otIDs, query)
			So(result, ShouldBeNil)
			So(err, ShouldNotBeNil)

			if err := smock.ExpectationsWereMet(); err != nil {
				t.Errorf("there were unfulfilled expectations: %s", err)
			}
		})
	})
}
