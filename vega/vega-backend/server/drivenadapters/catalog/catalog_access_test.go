// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package catalog

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

func TestCatalogAccessCreate(t *testing.T) {
	const apiConfig = `{"variables":{"numbers":{"value":[9007199254740993,1234567890123456.78]}}}`
	for _, tc := range []struct{ name, kind, category, connector, inputConfig, storedConfig string }{
		{"API category and exact configuration round trip", interfaces.CatalogTypePhysical, interfaces.ConnectorCategoryAPI, "vendor-service", apiConfig, apiConfig},
		{"logical catalog writes an empty config object", interfaces.CatalogTypeLogical, "", "", `null`, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access, mock, cleanup := newCatalogAccessMock(t)
			defer cleanup()
			catalog := sampleCatalog()
			catalog.Type = tc.kind
			catalog.Category = tc.category
			catalog.ConnectorType = tc.connector
			catalog.ConnectorCfg = nil
			require.NoError(t, jsoncodec.Unmarshal([]byte(tc.inputConfig), &catalog.ConnectorCfg))
			mock.ExpectExec(regexp.QuoteMeta("INSERT INTO t_catalog (f_id,f_name,f_tags,f_description,f_type,f_enabled,f_builtin,f_connector_type,f_category,f_connector_config,f_metadata,f_health_check_status,f_last_check_time,f_health_check_result,f_creator,f_creator_type,f_create_time,f_updater,f_updater_type,f_update_time) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")).
				WithArgs(catalog.ID, catalog.Name, `"tag-a","tag-b"`, catalog.Description, tc.kind, catalog.Enabled, catalog.Builtin, tc.connector, tc.category, tc.storedConfig, `{}`, catalog.HealthCheckStatus, catalog.LastCheckTime, catalog.HealthCheckResult, catalog.Creator.ID, catalog.Creator.Type, catalog.CreateTime, catalog.Updater.ID, catalog.Updater.Type, catalog.UpdateTime).
				WillReturnResult(sqlmock.NewResult(1, 1))
			require.NoError(t, access.Create(context.Background(), nil, catalog))
			values := catalogRowValues(catalog)
			values[9] = tc.storedConfig
			mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id = ?"))).
				WithArgs(catalog.ID).
				WillReturnRows(catalogRows().AddRow(values...))
			stored, err := access.GetByID(t.Context(), catalog.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			var expected interfaces.ConnectorConfig
			require.NoError(t, jsoncodec.Unmarshal([]byte(tc.storedConfig), &expected))
			assert.Equal(t, expected, stored.ConnectorCfg)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	t.Run("creates catalog", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectExec(regexp.QuoteMeta("INSERT INTO t_catalog (f_id,f_name,f_tags,f_description,f_type,f_enabled,f_builtin,f_connector_type,f_category,f_connector_config,f_metadata,f_health_check_status,f_last_check_time,f_health_check_result,f_creator,f_creator_type,f_create_time,f_updater,f_updater_type,f_update_time) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")).
			WithArgs(
				"catalog-1",
				"Catalog One",
				`"tag-a","tag-b"`,
				"desc",
				interfaces.CatalogTypePhysical,
				true,
				false,
				"postgresql",
				interfaces.ConnectorCategoryTable,
				`{"host":"127.0.0.1"}`,
				`{}`,
				interfaces.CatalogHealthStatusHealthy,
				int64(100),
				"ok",
				"u1",
				interfaces.ACCESSOR_TYPE_USER,
				int64(1),
				"u2",
				interfaces.ACCESSOR_TYPE_USER,
				int64(2),
			).
			WillReturnResult(sqlmock.NewResult(1, 1))

		require.NoError(t, access.Create(context.Background(), nil, sampleCatalog()))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("creates catalog with transaction", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		mock.ExpectBegin()
		tx, err := access.db.BeginTx(context.Background(), nil)
		require.NoError(t, err)

		mock.ExpectExec("INSERT INTO t_catalog").WillReturnResult(sqlmock.NewResult(1, 1))
		require.NoError(t, access.Create(context.Background(), tx, sampleCatalog()))
		mock.ExpectCommit()
		require.NoError(t, tx.Commit())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessListPermissionRefs(t *testing.T) {
	t.Run("returns catalog permission refs", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		enabled := true
		params := interfaces.CatalogsQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Sort: "name", Direction: "ASC"},
			Name:                  "cat",
			Tag:                   "tag",
			Type:                  interfaces.CatalogTypePhysical,
			ConnectorType:         "postgresql",
			Enabled:               &enabled,
			HealthCheckStatus:     interfaces.CatalogHealthStatusHealthy,
		}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT f_id FROM t_catalog WHERE f_builtin = ? AND f_name LIKE ? AND f_tags LIKE ? AND f_type = ? AND f_connector_type = ? AND f_enabled = ? AND f_health_check_status = ? ORDER BY f_name ASC, f_id ASC")).
			WithArgs(false, "%cat%", "%tag%", interfaces.CatalogTypePhysical, "postgresql", true, interfaces.CatalogHealthStatusHealthy).
			WillReturnRows(sqlmock.NewRows([]string{"f_id"}).AddRow("catalog-1").AddRow("catalog-2"))

		got, err := access.ListPermissionRefs(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, []interfaces.CatalogPermissionRef{{CatalogID: "catalog-1"}, {CatalogID: "catalog-2"}}, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("includes internal catalogs when requested by the service", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectQuery(regexp.QuoteMeta("SELECT f_id FROM t_catalog")).
			WillReturnRows(sqlmock.NewRows([]string{"f_id"}).AddRow("internal-catalog"))

		got, err := access.ListPermissionRefs(context.Background(), interfaces.CatalogsQueryParams{IncludeBuiltin: true})

		require.NoError(t, err)
		assert.Equal(t, []interfaces.CatalogPermissionRef{{CatalogID: "internal-catalog"}}, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessListConnectorTypePermissionRefs(t *testing.T) {
	t.Run("returns filtered connector type permission refs", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		params := interfaces.CatalogsQueryParams{Name: "orders"}
		mock.ExpectQuery(regexp.QuoteMeta("SELECT f_id, f_type, f_connector_type FROM t_catalog WHERE f_builtin = ? AND f_name LIKE ?")).
			WithArgs(false, "%orders%").
			WillReturnRows(sqlmock.NewRows([]string{"f_id", "f_type", "f_connector_type"}).
				AddRow("logical-1", interfaces.CatalogTypeLogical, "").
				AddRow("mysql-1", interfaces.CatalogTypePhysical, "mysql"))

		got, err := access.ListConnectorTypePermissionRefs(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, []interfaces.CatalogConnectorTypePermissionRef{
			{CatalogID: "logical-1", CatalogType: interfaces.CatalogTypeLogical, ConnectorType: ""},
			{CatalogID: "mysql-1", CatalogType: interfaces.CatalogTypePhysical, ConnectorType: "mysql"},
		}, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessListPermissionRefsReturnsIterationError(t *testing.T) {
	access, mock, cleanup := newCatalogAccessMock(t)
	defer cleanup()

	rows := sqlmock.NewRows([]string{"f_id"}).
		AddRow("catalog-1").
		AddRow("catalog-2").
		RowError(1, errors.New("rows interrupted"))
	mock.ExpectQuery("SELECT f_id FROM t_catalog").WillReturnRows(rows)

	got, err := access.ListPermissionRefs(context.Background(), interfaces.CatalogsQueryParams{})

	require.ErrorContains(t, err, "rows interrupted")
	assert.Nil(t, got)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCatalogAccessList(t *testing.T) {
	t.Run("returns catalogs with filters", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		enabled := true
		params := interfaces.CatalogsQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Sort: "name", Direction: "ASC"},
			Name:                  "Catalog",
			Tag:                   "tag-a",
			Type:                  interfaces.CatalogTypePhysical,
			ConnectorType:         "postgresql",
			Enabled:               &enabled,
			HealthCheckStatus:     interfaces.CatalogHealthStatusHealthy,
		}

		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM t_catalog WHERE f_builtin = ? AND f_name LIKE ? AND f_tags LIKE ? AND f_type = ? AND f_connector_type = ? AND f_enabled = ? AND f_health_check_status = ?")).
			WithArgs(false, "%Catalog%", "%tag-a%", interfaces.CatalogTypePhysical, "postgresql", true, interfaces.CatalogHealthStatusHealthy).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
		mock.ExpectQuery(regexp.QuoteMeta(catalogSummarySelectSQL("f_builtin = ? AND f_name LIKE ? AND f_tags LIKE ? AND f_type = ? AND f_connector_type = ? AND f_enabled = ? AND f_health_check_status = ? ORDER BY f_name ASC, f_id ASC"))).
			WithArgs(false, "%Catalog%", "%tag-a%", interfaces.CatalogTypePhysical, "postgresql", true, interfaces.CatalogHealthStatusHealthy).
			WillReturnRows(catalogSummaryRows().AddRow(catalogSummaryRowValues(sampleCatalog())...))

		got, total, err := access.List(context.Background(), params)

		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
		require.Len(t, got, 1)
		assert.Equal(t, "catalog-1", got[0].ID)
		assert.Equal(t, interfaces.ConnectorCategoryTable, got[0].Category)
		assert.Equal(t, []string{"public", "analytics"}, got[0].Schemas)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessGetByID(t *testing.T) {
	for _, tc := range []struct{ name, kind, category, connector string }{
		{"API category from stored column", interfaces.CatalogTypePhysical, interfaces.ConnectorCategoryAPI, "vendor-service"},
		{"logical category from stored empty column", interfaces.CatalogTypeLogical, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access, mock, cleanup := newCatalogAccessMock(t)
			defer cleanup()
			catalog := sampleCatalog()
			catalog.Type = tc.kind
			catalog.Category = tc.category
			catalog.ConnectorType = tc.connector
			values := catalogRowValues(catalog)
			if tc.kind == interfaces.CatalogTypeLogical {
				values[9] = `null`
			}
			mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id = ?"))).WithArgs(catalog.ID).WillReturnRows(catalogRows().AddRow(values...))
			got, err := access.GetByID(context.Background(), catalog.ID)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tc.category, got.Category)
			assert.Equal(t, tc.connector, got.ConnectorType)
			if tc.kind == interfaces.CatalogTypeLogical {
				assert.Nil(t, got.ConnectorCfg)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
	t.Run("returns catalog", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		values := catalogRowValues(sampleCatalog())
		values[9] = `{"host":"127.0.0.1","port":5432}`
		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id = ?"))).
			WithArgs("catalog-1").
			WillReturnRows(catalogRows().AddRow(values...))

		got, err := access.GetByID(context.Background(), "catalog-1")

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "catalog-1", got.ID)
		assert.Equal(t, json.Number("5432"), got.ConnectorCfg["port"])
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("returns nil when catalog is not found", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id = ?"))).
			WithArgs("missing").
			WillReturnError(sql.ErrNoRows)

		got, err := access.GetByID(context.Background(), "missing")

		require.NoError(t, err)
		assert.Nil(t, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("returns scan error", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		values := catalogRowValues(sampleCatalog())
		values[6] = "not-bool"

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id = ?"))).
			WithArgs("catalog-1").
			WillReturnRows(catalogRows().AddRow(values...))

		got, err := access.GetByID(context.Background(), "catalog-1")

		require.Error(t, err)
		assert.Nil(t, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessGetByIDs(t *testing.T) {
	t.Run("returns catalogs", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		second := sampleCatalogWithID("catalog-2")
		second.Type = interfaces.CatalogTypeLogical
		second.Category = ""
		second.ConnectorType = ""

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id IN (?,?)"))).
			WithArgs("catalog-1", "catalog-2").
			WillReturnRows(catalogRows().
				AddRow(catalogRowValues(second)...).
				AddRow(catalogRowValues(sampleCatalog())...))

		got, err := access.GetByIDs(context.Background(), []string{"catalog-1", "catalog-2"})

		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "catalog-1", got["catalog-1"].ID)
		assert.Equal(t, "catalog-2", got["catalog-2"].ID)
		assert.Equal(t, interfaces.ConnectorCategoryTable, got["catalog-1"].Category)
		assert.Empty(t, got["catalog-2"].Category)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("returns query error", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id IN (?)"))).
			WithArgs("catalog-1").
			WillReturnError(errors.New("db down"))

		got, err := access.GetByIDs(context.Background(), []string{"catalog-1"})

		require.Error(t, err)
		assert.Empty(t, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("returns scan error", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		values := catalogRowValues(sampleCatalog())
		values[6] = "not-bool"

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_id IN (?)"))).
			WithArgs("catalog-1").
			WillReturnRows(catalogRows().AddRow(values...))

		got, err := access.GetByIDs(context.Background(), []string{"catalog-1"})

		require.Error(t, err)
		assert.Empty(t, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessGetSummariesByIDs(t *testing.T) {
	access, mock, cleanup := newCatalogAccessMock(t)
	defer cleanup()
	second := sampleCatalogWithID("catalog-2")
	second.Category = interfaces.ConnectorCategoryAPI
	second.ConnectorType = "vendor-service"

	mock.ExpectQuery(regexp.QuoteMeta(catalogSummarySelectSQL("f_id IN (?,?)"))).
		WithArgs("catalog-1", "catalog-2").
		WillReturnRows(catalogSummaryRows().
			AddRow(catalogSummaryRowValues(second)...).
			AddRow(catalogSummaryRowValues(sampleCatalog())...))

	got, err := access.GetSummariesByIDs(context.Background(), []string{"catalog-1", "catalog-2"})

	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "catalog-1", got["catalog-1"].ID)
	assert.Equal(t, "catalog-2", got["catalog-2"].ID)
	assert.Equal(t, interfaces.ConnectorCategoryAPI, got["catalog-2"].Category)
	assert.Equal(t, "vendor-service", got["catalog-2"].ConnectorType)
	assert.Equal(t, interfaces.ConnectorCategoryTable, got["catalog-1"].Category)
	assert.Equal(t, []string{"tag-a", "tag-b"}, got["catalog-1"].Tags)
	assert.Equal(t, []string{"public", "analytics"}, got["catalog-1"].Schemas)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCatalogAccessListAuthResources(t *testing.T) {
	t.Run("returns auth resources", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM t_catalog WHERE f_builtin = ? AND f_name LIKE ?")).
			WithArgs(false, "%Catalog%").
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(3))
		mock.ExpectQuery(regexp.QuoteMeta("SELECT f_id, f_name FROM t_catalog WHERE f_builtin = ? AND f_name LIKE ? ORDER BY f_name ASC, f_id ASC LIMIT 1 OFFSET 2")).
			WithArgs(false, "%Catalog%").
			WillReturnRows(sqlmock.NewRows([]string{"f_id", "f_name"}).AddRow("catalog-1", "Catalog One"))

		got, total, err := access.ListAuthResourceEntries(context.Background(), interfaces.AuthResourceQueryParams{
			PaginationQueryParams: interfaces.PaginationQueryParams{Offset: 2, Limit: 1, Sort: interfaces.AuthResourceSortName, Direction: "ASC"},
			Name:                  "Catalog",
		})

		require.NoError(t, err)
		assert.Equal(t, int64(3), total)
		require.Len(t, got, 1)
		assert.Equal(t, "catalog-1", got[0].ID)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessGetByName(t *testing.T) {
	t.Run("returns catalog", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_name = ?"))).
			WithArgs("Catalog One").
			WillReturnRows(catalogRows().AddRow(catalogRowValues(sampleCatalog())...))

		got, err := access.GetByName(context.Background(), "Catalog One")

		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "catalog-1", got.ID)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("returns nil when catalog is not found", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectQuery(regexp.QuoteMeta(catalogSelectSQL("f_name = ?"))).
			WithArgs("missing").
			WillReturnError(sql.ErrNoRows)

		got, err := access.GetByName(context.Background(), "missing")

		require.NoError(t, err)
		assert.Nil(t, got)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessUpdate(t *testing.T) {
	for _, tc := range []struct {
		name         string
		transaction  bool
		rowsAffected int64
		execErr      error
		rowsErr      error
	}{
		{name: "preserves newer health check and stored configuration", rowsAffected: 1},
		{name: "updates in transaction", transaction: true, rowsAffected: 1},
		{name: "stale version affects no rows", transaction: true},
		{name: "propagates database failure", execErr: errors.New("update failed")},
		{name: "propagates affected rows failure", rowsErr: errors.New("rows affected failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			access, mock, cleanup := newCatalogAccessMock(t)
			defer cleanup()
			catalog := sampleCatalog()
			// 模拟读取旧快照后，健康检查先提交；检查结果不推进目录版本号。
			mock.ExpectExec(regexp.QuoteMeta("UPDATE t_catalog SET f_health_check_status = ?, f_last_check_time = ?, f_health_check_result = ? WHERE f_id = ?")).
				WithArgs(interfaces.CatalogHealthStatusUnhealthy, int64(200), "new result", catalog.ID).
				WillReturnResult(sqlmock.NewResult(0, 1))
			require.NoError(t, access.UpdateHealthCheckStatus(context.Background(), catalog.ID, interfaces.CatalogHealthCheckStatus{
				HealthCheckStatus: interfaces.CatalogHealthStatusUnhealthy, LastCheckTime: 200, HealthCheckResult: "new result",
			}))
			var tx *sql.Tx
			if tc.transaction {
				mock.ExpectBegin()
				var err error
				tx, err = access.db.BeginTx(context.Background(), nil)
				require.NoError(t, err)
			}
			// 精确匹配 SET 列及参数，禁止写回旧配置和健康检查快照。
			expect := mock.ExpectExec("^"+regexp.QuoteMeta("UPDATE t_catalog SET f_name = ?, f_tags = ?, f_description = ?, f_updater = ?, f_updater_type = ?, f_update_time = ? WHERE f_id = ? AND f_update_time = ?")+"$").
				WithArgs(catalog.Name, `"tag-a","tag-b"`, catalog.Description, catalog.Updater.ID, catalog.Updater.Type, catalog.UpdateTime, catalog.ID, int64(1))
			if tc.execErr != nil {
				expect.WillReturnError(tc.execErr)
			} else if tc.rowsErr != nil {
				expect.WillReturnResult(sqlmock.NewErrorResult(tc.rowsErr))
			} else {
				expect.WillReturnResult(sqlmock.NewResult(0, tc.rowsAffected))
			}
			rows, err := access.Update(context.Background(), tx, catalog, 1, false)
			if tc.execErr != nil {
				require.ErrorIs(t, err, tc.execErr)
			} else if tc.rowsErr != nil {
				require.ErrorIs(t, err, tc.rowsErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.rowsAffected, rows)
			if tc.transaction {
				mock.ExpectRollback()
				require.NoError(t, tx.Rollback())
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}

	t.Run("updates catalog", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		catalog := sampleCatalog()
		catalog.Name = "Updated Catalog"
		catalog.Category = interfaces.ConnectorCategoryAPI // 分类即使被调用方修改，也不得进入 UPDATE SET。

		mock.ExpectExec(regexp.QuoteMeta("UPDATE t_catalog SET f_name = ?, f_tags = ?, f_description = ?, f_connector_config = ?, f_health_check_status = ?, f_last_check_time = ?, f_health_check_result = ?, f_updater = ?, f_updater_type = ?, f_update_time = ? WHERE f_id = ? AND f_update_time = ?")).
			WithArgs(catalog.Name, `"tag-a","tag-b"`, catalog.Description, `{"host":"127.0.0.1"}`, catalog.HealthCheckStatus, catalog.LastCheckTime, catalog.HealthCheckResult, catalog.Updater.ID, catalog.Updater.Type, catalog.UpdateTime, catalog.ID, catalog.UpdateTime).
			WillReturnResult(sqlmock.NewResult(0, 1))

		rowsAffected, err := access.Update(context.Background(), nil, catalog, catalog.UpdateTime, true)
		require.NoError(t, err)
		assert.Equal(t, int64(1), rowsAffected)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("updates catalog with transaction", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectBegin()
		tx, err := access.db.BeginTx(context.Background(), nil)
		require.NoError(t, err)
		mock.ExpectExec(regexp.QuoteMeta("UPDATE t_catalog SET")).
			WillReturnResult(sqlmock.NewResult(0, 1))

		catalog := sampleCatalog()
		rowsAffected, err := access.Update(context.Background(), tx, catalog, catalog.UpdateTime, true)
		require.NoError(t, err)
		assert.Equal(t, int64(1), rowsAffected)
		mock.ExpectCommit()
		require.NoError(t, tx.Commit())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("returns zero affected rows for a stale catalog", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()
		catalog := sampleCatalog()
		expectedUpdateTime := catalog.UpdateTime - 1

		mock.ExpectExec("UPDATE t_catalog SET .* WHERE f_id = \\? AND f_update_time = \\?").
			WillReturnResult(sqlmock.NewResult(0, 0))

		rowsAffected, err := access.Update(context.Background(), nil, catalog, expectedUpdateTime, true)

		require.NoError(t, err)
		assert.Zero(t, rowsAffected)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessUpdateEnabled(t *testing.T) {
	t.Run("updates enabled and health status", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectExec(regexp.QuoteMeta("UPDATE t_catalog SET f_enabled = ?, f_health_check_status = ?, f_last_check_time = ?, f_health_check_result = ?, f_updater = ?, f_updater_type = ?, f_update_time = ? WHERE f_id = ?")).
			WithArgs(false, interfaces.CatalogHealthStatusOffline, int64(200), "disabled", "u2", interfaces.ACCESSOR_TYPE_USER, int64(300), "catalog-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		err := access.UpdateEnabled(context.Background(), "catalog-1", false, interfaces.CatalogHealthCheckStatus{
			HealthCheckStatus: interfaces.CatalogHealthStatusOffline,
			LastCheckTime:     200,
			HealthCheckResult: "disabled",
		}, 300, interfaces.AccountInfo{ID: "u2", Type: interfaces.ACCESSOR_TYPE_USER})

		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessUpdateMetadata(t *testing.T) {
	t.Run("updates metadata", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectExec(regexp.QuoteMeta("UPDATE t_catalog SET f_metadata = ? WHERE f_id = ?")).
			WithArgs(`{"region":"cn"}`, "catalog-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		require.NoError(t, access.UpdateMetadata(context.Background(), "catalog-1", map[string]any{"region": "cn"}))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessUpdateHealthCheckStatus(t *testing.T) {
	t.Run("returns db error", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectExec(regexp.QuoteMeta("UPDATE t_catalog SET f_health_check_status = ?, f_last_check_time = ?, f_health_check_result = ? WHERE f_id = ?")).
			WithArgs(interfaces.CatalogHealthStatusUnhealthy, int64(400), "failed", "catalog-1").
			WillReturnError(errors.New("db down"))

		err := access.UpdateHealthCheckStatus(context.Background(), "catalog-1", interfaces.CatalogHealthCheckStatus{
			HealthCheckStatus: interfaces.CatalogHealthStatusUnhealthy,
			LastCheckTime:     400,
			HealthCheckResult: "failed",
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "db down")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestCatalogAccessDeleteByID(t *testing.T) {
	t.Run("deletes catalog", func(t *testing.T) {
		access, mock, cleanup := newCatalogAccessMock(t)
		defer cleanup()

		mock.ExpectExec(regexp.QuoteMeta("DELETE FROM t_catalog WHERE f_id = ?")).
			WithArgs("catalog-1").
			WillReturnResult(sqlmock.NewResult(0, 1))

		err := access.DeleteByID(context.Background(), nil, "catalog-1")

		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestBuildOrderByClause(t *testing.T) {
	t.Run("maps supported API fields", func(t *testing.T) {
		assert.Equal(t, "f_name ASC, f_id ASC", buildOrderByClause(interfaces.CatalogSortName, "ASC"))
		assert.Equal(t, "f_create_time DESC, f_id DESC", buildOrderByClause(interfaces.CatalogSortCreateTime, "desc"))
		assert.Equal(t, "f_update_time ASC, f_id ASC", buildOrderByClause(interfaces.CatalogSortUpdateTime, "asc"))
	})

	t.Run("falls back for empty or invalid values", func(t *testing.T) {
		assert.Equal(t, "f_update_time ASC, f_id ASC", buildOrderByClause("", "ASC"))
		assert.Equal(t, "f_update_time ASC, f_id ASC", buildOrderByClause("f_name", "ASC"))
		assert.Equal(t, "f_name DESC, f_id DESC", buildOrderByClause(interfaces.CatalogSortName, "invalid"))
	})
	t.Run("uses a unique ID to break ties for every supported sort", func(t *testing.T) {
		for _, field := range []string{"name", "create_time", "update_time"} {
			for _, direction := range []string{"ASC", "DESC"} {
				t.Run(field+"/"+direction, func(t *testing.T) {
					assert.Equal(t, "f_"+field+" "+direction+", f_id "+direction, buildOrderByClause(field, direction))
				})
			}
		}
	})
	t.Run("default column preserves direction", func(t *testing.T) {
		for _, field := range []string{"", "unknown"} {
			for _, direction := range []string{"ASC", "DESC"} {
				assert.Equal(t, "f_update_time "+direction+", f_id "+direction, buildOrderByClause(field, direction))
			}
		}
	})

}

func newCatalogAccessMock(t *testing.T) (*catalogAccess, sqlmock.Sqlmock, func()) {
	t.Helper()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)

	return &catalogAccess{db: db, appSetting: &common.AppSetting{}}, mock, func() {
		mock.ExpectClose()
		require.NoError(t, db.Close())
	}
}

func sampleCatalog() *interfaces.Catalog {
	return &interfaces.Catalog{
		EntityMetadata: interfaces.EntityMetadata{
			ID:          "catalog-1",
			Name:        "Catalog One",
			Tags:        []string{"tag-a", "tag-b"},
			Description: "desc",
		},
		Type:                     interfaces.CatalogTypePhysical,
		Category:                 interfaces.ConnectorCategoryTable,
		Enabled:                  true,
		Builtin:                  false,
		ConnectorType:            "postgresql",
		ConnectorCfg:             interfaces.ConnectorConfig{"host": "127.0.0.1"},
		Metadata:                 map[string]any{"region": "cn"},
		CatalogHealthCheckStatus: interfaces.CatalogHealthCheckStatus{HealthCheckStatus: interfaces.CatalogHealthStatusHealthy, LastCheckTime: 100, HealthCheckResult: "ok"},
		Creator:                  interfaces.AccountInfo{ID: "u1", Type: interfaces.ACCESSOR_TYPE_USER},
		CreateTime:               1,
		Updater:                  interfaces.AccountInfo{ID: "u2", Type: interfaces.ACCESSOR_TYPE_USER},
		UpdateTime:               2,
	}
}

func sampleCatalogWithID(id string) *interfaces.Catalog {
	catalog := sampleCatalog()
	catalog.ID = id
	return catalog
}

func catalogSelectSQL(where string) string {
	return "SELECT f_id, f_name, f_tags, f_description, f_type, f_enabled, f_builtin, f_connector_type, f_category, f_connector_config, f_metadata, f_health_check_status, f_last_check_time, f_health_check_result, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time FROM t_catalog WHERE " + where
}

func catalogSummarySelectSQL(where string) string {
	return "SELECT f_id, f_name, f_tags, f_description, f_type, f_enabled, f_builtin, f_connector_type, f_category, f_metadata, f_health_check_status, f_last_check_time, f_health_check_result, f_creator, f_creator_type, f_create_time, f_updater, f_updater_type, f_update_time FROM t_catalog WHERE " + where
}

func catalogSummaryRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"f_id", "f_name", "f_tags", "f_description", "f_type", "f_enabled", "f_builtin", "f_connector_type", "f_category",
		"f_metadata",
		"f_health_check_status", "f_last_check_time", "f_health_check_result",
		"f_creator", "f_creator_type", "f_create_time", "f_updater", "f_updater_type", "f_update_time",
	})
}

func catalogSummaryRowValues(catalog *interfaces.Catalog) []driver.Value {
	return []driver.Value{
		catalog.ID, catalog.Name, "tag-a,tag-b", catalog.Description, catalog.Type, catalog.Enabled, catalog.Builtin, catalog.ConnectorType, catalog.Category,
		`{"schemas":["public","analytics"],"region":"cn"}`,
		catalog.HealthCheckStatus, catalog.LastCheckTime, catalog.HealthCheckResult,
		catalog.Creator.ID, catalog.Creator.Type, catalog.CreateTime, catalog.Updater.ID, catalog.Updater.Type, catalog.UpdateTime,
	}
}

func catalogRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"f_id",
		"f_name",
		"f_tags",
		"f_description",
		"f_type",
		"f_enabled",
		"f_builtin",
		"f_connector_type",
		"f_category",
		"f_connector_config",
		"f_metadata",
		"f_health_check_status",
		"f_last_check_time",
		"f_health_check_result",
		"f_creator",
		"f_creator_type",
		"f_create_time",
		"f_updater",
		"f_updater_type",
		"f_update_time",
	})
}

func catalogRowValues(catalog *interfaces.Catalog) []driver.Value {
	return []driver.Value{
		catalog.ID,
		catalog.Name,
		"tag-a,tag-b",
		catalog.Description,
		catalog.Type,
		catalog.Enabled,
		catalog.Builtin,
		catalog.ConnectorType,
		catalog.Category,
		`{"host":"127.0.0.1"}`,
		`{"region":"cn"}`,
		catalog.HealthCheckStatus,
		catalog.LastCheckTime,
		catalog.HealthCheckResult,
		catalog.Creator.ID,
		catalog.Creator.Type,
		catalog.CreateTime,
		catalog.Updater.ID,
		catalog.Updater.Type,
		catalog.UpdateTime,
	}
}
