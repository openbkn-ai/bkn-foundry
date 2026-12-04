// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package action_type

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	sq "github.com/Masterminds/squirrel"
	libCommon "github.com/openbkn-ai/bkn-foundry/comm-go/common"
	libdb "github.com/openbkn-ai/bkn-foundry/comm-go/db"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	attr "go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

const (
	AT_TABLE_NAME                    = "t_action_type"
	actionTypeIdentityQueryBatchSize = 500
	actionTypeInsertBatchSize        = 200
	actionTypeUpdateBatchSize        = 200
)

var (
	atAccessOnce sync.Once
	atAccess     interfaces.ActionTypeAccess
)

type actionTypeAccess struct {
	appSetting *common.AppSetting
	db         *sql.DB
}

func NewActionTypeAccess(appSetting *common.AppSetting) interfaces.ActionTypeAccess {
	atAccessOnce.Do(func() {
		atAccess = &actionTypeAccess{
			appSetting: appSetting,
			db:         libdb.NewDB(&appSetting.DBSetting),
		}
	})
	return atAccess
}

// Get action type existence by ID.
func (ata *actionTypeAccess) CheckActionTypeExistByID(ctx context.Context, knID string, branch string, atID string) (string, bool, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "CheckActionTypeExistByID")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	// Query.
	sqlStr, vals, err := sq.Select(
		"f_name").
		From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		Where(sq.Eq{"f_id": atID}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of get action type id by f_id, error", err)
		return "", false, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	var name string
	err = ata.db.QueryRow(sqlStr, vals...).Scan(&name)
	if err == sql.ErrNoRows {
		span.SetAttributes(attr.Key("no_rows").Bool(true))
		span.SetStatus(codes.Ok, "")
		return "", false, nil
	} else if err != nil {
		common.LogSafeError(ctx, "Row scan failed, err", err)
		return "", false, err
	}

	span.SetStatus(codes.Ok, "")
	return name, true, nil
}

// Get action type existence by name.
func (ata *actionTypeAccess) CheckActionTypeExistByName(ctx context.Context, knID string, branch string, atName string) (string, bool, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "CheckActionTypeExistByName")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	// Query.
	sqlStr, vals, err := sq.Select(
		"f_id").
		From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		Where(sq.Eq{"f_name": atName}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of get id by name, error", err)
		return "", false, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	var atID string
	err = ata.db.QueryRow(sqlStr, vals...).Scan(
		&atID,
	)
	if err == sql.ErrNoRows {
		span.SetAttributes(attr.Key("no_rows").Bool(true))
		span.SetStatus(codes.Ok, "")
		return "", false, nil
	} else if err != nil {
		common.LogSafeError(ctx, "Row scan failed, err", err)
		return "", false, err
	}

	span.SetStatus(codes.Ok, "")
	return atID, true, nil
}

func (ata *actionTypeAccess) GetActionTypeIdentitiesByIDsOrNames(ctx context.Context, knID string,
	branch string, atIDs, atNames []string) ([]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "GetActionTypeIdentitiesByIDsOrNames")
	defer span.End()
	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
		attr.Int("id_count", len(atIDs)),
		attr.Int("name_count", len(atNames)),
	)

	result := make([]*interfaces.ActionType, 0)
	seen := make(map[string]struct{})
	requestCount := max(len(atIDs), len(atNames))
	for start := 0; start < requestCount; start += actionTypeIdentityQueryBatchSize {
		idEnd := min(start+actionTypeIdentityQueryBatchSize, len(atIDs))
		nameEnd := min(start+actionTypeIdentityQueryBatchSize, len(atNames))
		conditions := sq.Or{}
		if start < len(atIDs) {
			conditions = append(conditions, sq.Eq{"f_id": atIDs[start:idEnd]})
		}
		if start < len(atNames) {
			conditions = append(conditions, sq.Eq{"f_name": atNames[start:nameEnd]})
		}
		sqlStr, vals, err := sq.Select("f_id", "f_name").From(AT_TABLE_NAME).
			Where(sq.Eq{"f_kn_id": knID}).
			Where(sq.Eq{"f_branch": branch}).
			Where(conditions).
			ToSql()
		if err != nil {
			common.LogSafeError(ctx, "Failed to build action type identity query", err)
			return nil, err
		}
		otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))
		rows, err := ata.db.Query(sqlStr, vals...)
		if err != nil {
			common.LogSafeError(ctx, "Query action type identities failed", err)
			return nil, err
		}
		for rows.Next() {
			actionType := &interfaces.ActionType{ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE}
			if err = rows.Scan(&actionType.ATID, &actionType.ATName); err != nil {
				_ = rows.Close()
				common.LogSafeError(ctx, "Scan action type identity failed", err)
				return nil, err
			}
			if _, duplicate := seen[actionType.ATID]; duplicate {
				continue
			}
			seen[actionType.ATID] = struct{}{}
			result = append(result, actionType)
		}
		if err = rows.Err(); err != nil {
			_ = rows.Close()
			common.LogSafeError(ctx, "Iterate action type identities failed", err)
			return nil, err
		}
		_ = rows.Close()
	}
	span.SetStatus(codes.Ok, "")
	return result, nil
}

// Create an action type.
func (ata *actionTypeAccess) CreateActionType(ctx context.Context, tx *sql.Tx, actionType *interfaces.ActionType) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "CreateActionType")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	// Convert tags to a string.
	tagsStr := libCommon.TagSlice2TagString(actionType.Tags)

	// 2.0 Serialize condition.
	conditionBytes, err := jsoncodec.Marshal(actionType.Condition)
	if err != nil {
		logger.Errorf("Failed to marshal Condition, err: %v", common.SafeErrorSummary(err))
		return err
	}

	// 2.1 Serialize affect.
	affectBytes, err := jsoncodec.Marshal(actionType.Affect)
	if err != nil {
		logger.Errorf("Failed to marshal Affect, err: %v", common.SafeErrorSummary(err))
		return err
	}

	// 2.2 Serialize action_source.
	actionSourceBytes, err := jsoncodec.Marshal(actionType.ActionSource)
	if err != nil {
		logger.Errorf("Failed to marshal ActionSource, err: %v", common.SafeErrorSummary(err))
		return err
	}

	// 2.3 Serialize parameters.
	parameterBytes, err := jsoncodec.Marshal(actionType.Parameters)
	if err != nil {
		logger.Errorf("Failed to marshal Parameters, err: %v", common.SafeErrorSummary(err))
		return err
	}

	// 2.4 Serialize schedule.
	scheduleBytes, err := jsoncodec.Marshal(actionType.Schedule)
	if err != nil {
		logger.Errorf("Failed to marshal Schedule, err: %v", common.SafeErrorSummary(err))
		return err
	}

	// 2.5 Serialize impact_contracts; store NULL when empty.
	impactContractsBytes, err := marshalImpactContractsJSON(actionType)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal ImpactContracts, err", err)
		return err
	}
	operationConfigBytes, err := marshalOperationConfig(actionType.OperationConfig)
	if err != nil {
		return err
	}
	aliases, err := common.EncodeAliases(actionType.Aliases)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Aliases, err", err)
		return err
	}
	lifecycleStatus, deprecation, err := common.EncodeLifecycle(actionType.Lifecycle.Columns())
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Lifecycle, err", err)
		return err
	}

	sqlStr, vals, err := sq.Insert(AT_TABLE_NAME).
		Columns(
			"f_id",
			"f_name",
			"f_tags",
			"f_comment",
			"f_icon",
			"f_color",
			"f_bkn_raw_content",
			"f_kn_id",
			"f_branch",
			"f_action_type",
			"f_action_intent",
			"f_impact_contracts", "f_operation_config",
			"f_aliases",
			"f_lifecycle_status",
			"f_deprecation",
			"f_object_type_id",
			"f_condition",
			"f_affect",
			"f_action_source",
			"f_parameters",
			"f_schedule",
			"f_execution_subject", "f_execution_subject_type", "f_rule_version",
			"f_creator",
			"f_creator_type",
			"f_create_time",
			"f_updater",
			"f_updater_type",
			"f_update_time",
			"f_revision",
		).
		Values(
			actionType.ATID,
			actionType.ATName,
			tagsStr,
			actionType.Comment,
			actionType.Icon,
			actionType.Color,
			actionType.BKNRawContent,
			actionType.KNID,
			actionType.Branch,
			actionType.ActionType,
			actionType.ActionIntent,
			impactContractsBytes,
			operationConfigBytes,
			aliases,
			lifecycleStatus,
			deprecation,
			actionType.ObjectTypeID,
			conditionBytes,
			affectBytes,
			actionSourceBytes,
			parameterBytes,
			scheduleBytes,
			actionType.EventColumnValues()[0],
			actionType.EventColumnValues()[1],
			actionType.EventColumnValues()[2],
			actionType.Creator.ID,
			actionType.Creator.Type,
			actionType.CreateTime,
			actionType.Updater.ID,
			actionType.Updater.Type,
			actionType.UpdateTime,
			interfaces.NewDefinitionRevision()).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of insert action type, error", err)
		return err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	_, err = tx.Exec(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "Insert data error", err)
		return err
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (ata *actionTypeAccess) CreateActionTypes(ctx context.Context, tx *sql.Tx,
	actionTypes []*interfaces.ActionType) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "CreateActionTypes")
	defer span.End()
	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
		attr.Int("action_type_count", len(actionTypes)),
	)
	for start := 0; start < len(actionTypes); start += actionTypeInsertBatchSize {
		end := min(start+actionTypeInsertBatchSize, len(actionTypes))
		builder := sq.Insert(AT_TABLE_NAME).Columns(
			"f_id", "f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
			"f_kn_id", "f_branch", "f_action_type", "f_action_intent", "f_impact_contracts", "f_operation_config", "f_aliases", "f_lifecycle_status", "f_deprecation",
			"f_object_type_id", "f_condition", "f_affect", "f_action_source", "f_parameters",
			"f_schedule", "f_execution_subject", "f_execution_subject_type", "f_rule_version", "f_creator", "f_creator_type", "f_create_time", "f_updater",
			"f_updater_type", "f_update_time", "f_revision",
		)
		for _, actionType := range actionTypes[start:end] {
			values, err := actionTypeInsertValues(actionType)
			if err != nil {
				common.LogSafeError(ctx, "Failed to marshal action type for batch insert", err)
				return err
			}
			builder = builder.Values(values...)
		}
		sqlStr, vals, err := builder.ToSql()
		if err != nil {
			common.LogSafeError(ctx, "Failed to build the sql of batch insert action types", err)
			return err
		}
		otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))
		if _, err = tx.Exec(sqlStr, vals...); err != nil {
			common.LogSafeError(ctx, "Batch insert action types failed", err)
			return err
		}
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

func actionTypeInsertValues(actionType *interfaces.ActionType) ([]any, error) {
	serialized, err := serializeActionTypeFields(actionType)
	if err != nil {
		return nil, err
	}
	return []any{
		actionType.ATID, actionType.ATName, libCommon.TagSlice2TagString(actionType.Tags),
		actionType.Comment, actionType.Icon, actionType.Color, actionType.BKNRawContent,
		actionType.KNID, actionType.Branch, actionType.ActionType, actionType.ActionIntent,
		serialized.impactContracts, serialized.operationConfig, serialized.aliases, serialized.lifecycleStatus, serialized.deprecation, actionType.ObjectTypeID, serialized.condition, serialized.affect,
		serialized.actionSource, serialized.parameters, serialized.schedule,
		actionType.EventColumnValues()[0], actionType.EventColumnValues()[1], actionType.EventColumnValues()[2],
		actionType.Creator.ID,
		actionType.Creator.Type, actionType.CreateTime, actionType.Updater.ID, actionType.Updater.Type,
		actionType.UpdateTime, interfaces.NewDefinitionRevision(),
	}, nil
}

type serializedActionTypeFields struct {
	condition       []byte
	affect          []byte
	actionSource    []byte
	parameters      []byte
	schedule        []byte
	operationConfig []byte
	impactContracts []byte
	aliases         any
	lifecycleStatus any
	deprecation     any
}

func serializeActionTypeFields(actionType *interfaces.ActionType) (serializedActionTypeFields, error) {
	var result serializedActionTypeFields
	var err error
	if result.condition, err = jsoncodec.Marshal(actionType.Condition); err != nil {
		return result, err
	}
	if result.affect, err = jsoncodec.Marshal(actionType.Affect); err != nil {
		return result, err
	}
	if result.actionSource, err = jsoncodec.Marshal(actionType.ActionSource); err != nil {
		return result, err
	}
	if result.parameters, err = jsoncodec.Marshal(actionType.Parameters); err != nil {
		return result, err
	}
	if result.schedule, err = jsoncodec.Marshal(actionType.Schedule); err != nil {
		return result, err
	}
	if result.impactContracts, err = marshalImpactContractsJSON(actionType); err != nil {
		return result, err
	}
	if result.operationConfig, err = marshalOperationConfig(actionType.OperationConfig); err != nil {
		return result, err
	}
	if result.aliases, err = common.EncodeAliases(actionType.Aliases); err != nil {
		return result, err
	}
	if result.lifecycleStatus, result.deprecation, err = common.EncodeLifecycle(actionType.Lifecycle.Columns()); err != nil {
		return result, err
	}
	return result, nil
}

// Query current action types on the main branch.
func (ata *actionTypeAccess) ListActionTypes(ctx context.Context, query interfaces.ActionTypesQueryParams) ([]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "ListActionTypes")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	subBuilder := sq.Select(
		"f_id",
		"f_name",
		"f_tags",
		"f_comment",
		"f_icon",
		"f_color",
		"f_bkn_raw_content",
		"f_kn_id",
		"f_branch",
		"f_action_type",
		"f_action_intent",
		"f_impact_contracts", "f_operation_config",
		"f_aliases",
		"f_lifecycle_status",
		"f_deprecation",
		"f_object_type_id",
		"f_condition",
		"f_affect",
		"f_action_source",
		"f_parameters",
		"f_schedule",
		"f_execution_subject", "f_execution_subject_type", "f_rule_version",
		"f_creator",
		"f_creator_type",
		"f_create_time",
		"f_updater",
		"f_updater_type",
		"f_update_time").
		From(AT_TABLE_NAME)

	builder := processQueryCondition(query, subBuilder)

	// Sort.
	if query.Sort != "" {
		orderBy, err := common.SafeOrderBy(query.Sort, query.Direction)
		if err != nil {
			return nil, err
		}
		builder = builder.OrderBy(orderBy)
	}
	if query.Limit > 0 {
		builder = builder.Limit(uint64(query.Limit))
		if query.Offset > 0 {
			builder = builder.Offset(uint64(query.Offset))
		}
	}

	sqlStr, vals, err := builder.ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of select action types, error", err)
		return []*interfaces.ActionType{}, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	rows, err := ata.db.Query(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "List data error", err)
		return []*interfaces.ActionType{}, err
	}
	defer func() { _ = rows.Close() }()

	actionTypes := make([]*interfaces.ActionType, 0)
	for rows.Next() {
		actionType := interfaces.ActionType{
			ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE,
		}
		tagsStr := ""
		var (
			conditionBytes       []byte
			affectBytes          []byte
			actionSourceBytes    []byte
			parametersBytes      []byte
			scheduleBytes        []byte
			operationConfigRaw   []byte
			impactContractsRaw   []byte
			aliasesRaw           []byte
			lifecycleStatusBytes []byte
			deprecationBytes     []byte
		)
		err := rows.Scan(
			&actionType.ATID,
			&actionType.ATName,
			&tagsStr,
			&actionType.Comment,
			&actionType.Icon,
			&actionType.Color,
			&actionType.BKNRawContent,
			&actionType.KNID,
			&actionType.Branch,
			&actionType.ActionType,
			&actionType.ActionIntent,
			&impactContractsRaw,
			&operationConfigRaw,
			&aliasesRaw,
			&lifecycleStatusBytes,
			&deprecationBytes,
			&actionType.ObjectTypeID,
			&conditionBytes,
			&affectBytes,
			&actionSourceBytes,
			&parametersBytes,
			&scheduleBytes,
			actionType.ExecutionSubjectIDColumn(),
			actionType.ExecutionSubjectTypeColumn(),
			&actionType.RuleVersion,
			&actionType.Creator.ID,
			&actionType.Creator.Type,
			&actionType.CreateTime,
			&actionType.Updater.ID,
			&actionType.Updater.Type,
			&actionType.UpdateTime,
		)
		if err != nil {
			common.LogSafeError(ctx, "Row scan error", err)
			return []*interfaces.ActionType{}, err
		}

		// Convert a tag string to an array.
		actionType.Tags = libCommon.TagString2TagSlice(tagsStr)

		// 2.0 Deserialize condition.
		err = common.UnmarshalStoredJSON(conditionBytes, &actionType.Condition)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Condition after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.1 Deserialize affect.
		err = common.UnmarshalStoredJSON(affectBytes, &actionType.Affect)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Affect after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.2 Deserialize action_source.
		err = common.UnmarshalStoredJSON(actionSourceBytes, &actionType.ActionSource)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal ActionSource after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.3 Deserialize parameters.
		err = common.UnmarshalStoredJSON(parametersBytes, &actionType.Parameters)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Parameters after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.4 Deserialize schedule.
		err = common.UnmarshalStoredJSON(scheduleBytes, &actionType.Schedule)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Schedule after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		actionType.Aliases = common.DecodeStoredAliases(ctx, aliasesRaw)
		actionType.Lifecycle = interfaces.LifecycleOf(common.DecodeStoredLifecycle(ctx, lifecycleStatusBytes, deprecationBytes))
		if err := common.UnmarshalStoredJSON(operationConfigRaw, &(&actionType).OperationConfig); err != nil {
			return nil, err
		}
		if err = unmarshalImpactContractsJSON(impactContractsRaw, &actionType); err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal ImpactContracts after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}

		actionTypes = append(actionTypes, &actionType)
	}

	span.SetStatus(codes.Ok, "")
	return actionTypes, nil
}

// ListActionTypeSummaries reads the public list schema without the raw import payload.
func (ata *actionTypeAccess) ListActionTypeSummaries(ctx context.Context,
	query interfaces.ActionTypesQueryParams) ([]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "ListActionTypeSummaries")
	defer span.End()

	builder := processQueryCondition(query, sq.Select(
		"f_id",
		"f_name",
		"f_tags",
		"f_comment",
		"f_icon",
		"f_color",
		"f_kn_id",
		"f_branch",
		"f_action_type",
		"f_action_intent",
		"f_impact_contracts", "f_operation_config",
		"f_aliases",
		"f_lifecycle_status",
		"f_deprecation",
		"f_object_type_id",
		"f_condition",
		"f_affect",
		"f_action_source",
		"f_parameters",
		"f_schedule",
		"f_execution_subject", "f_execution_subject_type", "f_rule_version",
		"f_creator",
		"f_creator_type",
		"f_create_time",
		"f_updater",
		"f_updater_type",
		"f_update_time",
	).From(AT_TABLE_NAME))
	if query.Sort != "" {
		orderBy, err := common.SafeOrderBy(query.Sort, query.Direction)
		if err != nil {
			return nil, err
		}
		builder = builder.OrderBy(orderBy, "f_id ASC")
	}
	if query.Limit > 0 {
		builder = builder.Limit(uint64(query.Limit))
		if query.Offset > 0 {
			builder = builder.Offset(uint64(query.Offset))
		}
	}

	sqlStr, vals, err := builder.ToSql()
	if err != nil {
		return nil, err
	}
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))
	rows, err := ata.db.QueryContext(ctx, sqlStr, vals...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	result := make([]*interfaces.ActionType, 0)
	for rows.Next() {
		item := &interfaces.ActionType{ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE}
		tags := ""
		var (
			conditionBytes       []byte
			affectBytes          []byte
			actionSourceBytes    []byte
			parametersBytes      []byte
			scheduleBytes        []byte
			operationConfigRaw   []byte
			impactContractsRaw   []byte
			aliasesRaw           []byte
			lifecycleStatusBytes []byte
			deprecationBytes     []byte
		)
		if err := rows.Scan(
			&item.ATID,
			&item.ATName,
			&tags,
			&item.Comment,
			&item.Icon,
			&item.Color,
			&item.KNID,
			&item.Branch,
			&item.ActionType,
			&item.ActionIntent,
			&impactContractsRaw,
			&operationConfigRaw,
			&aliasesRaw,
			&lifecycleStatusBytes,
			&deprecationBytes,
			&item.ObjectTypeID,
			&conditionBytes,
			&affectBytes,
			&actionSourceBytes,
			&parametersBytes,
			&scheduleBytes,
			item.ExecutionSubjectIDColumn(),
			item.ExecutionSubjectTypeColumn(),
			&item.RuleVersion,
			&item.Creator.ID,
			&item.Creator.Type,
			&item.CreateTime,
			&item.Updater.ID,
			&item.Updater.Type,
			&item.UpdateTime,
		); err != nil {
			return nil, err
		}
		item.Tags = libCommon.TagString2TagSlice(tags)
		if err := common.UnmarshalStoredJSON(conditionBytes, &item.Condition); err != nil {
			return nil, err
		}
		if err := common.UnmarshalStoredJSON(affectBytes, &item.Affect); err != nil {
			return nil, err
		}
		if err := common.UnmarshalStoredJSON(actionSourceBytes, &item.ActionSource); err != nil {
			return nil, err
		}
		if err := common.UnmarshalStoredJSON(parametersBytes, &item.Parameters); err != nil {
			return nil, err
		}
		if err := common.UnmarshalStoredJSON(scheduleBytes, &item.Schedule); err != nil {
			return nil, err
		}
		item.Aliases = common.DecodeStoredAliases(ctx, aliasesRaw)
		item.Lifecycle = interfaces.LifecycleOf(common.DecodeStoredLifecycle(ctx, lifecycleStatusBytes, deprecationBytes))
		if err := common.UnmarshalStoredJSON(operationConfigRaw, &(item).OperationConfig); err != nil {
			return nil, err
		}
		if err := unmarshalImpactContractsJSON(impactContractsRaw, item); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	span.SetStatus(codes.Ok, "")
	return result, nil
}

func (ata *actionTypeAccess) GetActionTypesTotal(ctx context.Context, query interfaces.ActionTypesQueryParams) (int, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "GetActionTypesTotal")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	subBuilder := sq.Select("COUNT(f_id)").From(AT_TABLE_NAME)
	builder := processQueryCondition(query, subBuilder)
	sqlStr, vals, err := builder.ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of select action types total, error", err)
		return 0, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	total := 0
	err = ata.db.QueryRow(sqlStr, vals...).Scan(&total)
	if err != nil {
		common.LogSafeError(ctx, "Get action type total error", err)
		return 0, err
	}

	span.SetStatus(codes.Ok, "")
	return total, nil
}

func (ata *actionTypeAccess) GetActionTypesByIDs(ctx context.Context, knID string, branch string, atIDs []string) ([]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "GetActionTypesByIDs")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	// Query.
	sqlStr, vals, err := sq.Select(
		"f_id",
		"f_name",
		"f_tags",
		"f_comment",
		"f_icon",
		"f_color",
		"f_bkn_raw_content",
		"f_kn_id",
		"f_branch",
		"f_action_type",
		"f_action_intent",
		"f_impact_contracts", "f_operation_config",
		"f_aliases",
		"f_lifecycle_status",
		"f_deprecation",
		"f_object_type_id",
		"f_condition",
		"f_affect",
		"f_action_source",
		"f_parameters",
		"f_schedule",
		"f_execution_subject", "f_execution_subject_type", "f_rule_version",
		"f_creator",
		"f_creator_type",
		"f_create_time",
		"f_updater",
		"f_updater_type",
		"f_update_time",
	).From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		Where(sq.Eq{"f_id": atIDs}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of select action type by id, error", err)
		return []*interfaces.ActionType{}, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	rows, err := ata.db.Query(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "List data error", err)
		return []*interfaces.ActionType{}, err
	}
	defer func() { _ = rows.Close() }()

	actionTypes := make([]*interfaces.ActionType, 0)
	for rows.Next() {
		actionType := interfaces.ActionType{
			ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE,
		}
		tagsStr := ""
		var (
			conditionBytes       []byte
			affectBytes          []byte
			actionSourceBytes    []byte
			parametersBytes      []byte
			scheduleBytes        []byte
			operationConfigRaw   []byte
			impactContractsRaw   []byte
			aliasesRaw           []byte
			lifecycleStatusBytes []byte
			deprecationBytes     []byte
		)

		err := rows.Scan(
			&actionType.ATID,
			&actionType.ATName,
			&tagsStr,
			&actionType.Comment,
			&actionType.Icon,
			&actionType.Color,
			&actionType.BKNRawContent,
			&actionType.KNID,
			&actionType.Branch,
			&actionType.ActionType,
			&actionType.ActionIntent,
			&impactContractsRaw,
			&operationConfigRaw,
			&aliasesRaw,
			&lifecycleStatusBytes,
			&deprecationBytes,
			&actionType.ObjectTypeID,
			&conditionBytes,
			&affectBytes,
			&actionSourceBytes,
			&parametersBytes,
			&scheduleBytes,
			actionType.ExecutionSubjectIDColumn(),
			actionType.ExecutionSubjectTypeColumn(),
			&actionType.RuleVersion,
			&actionType.Creator.ID,
			&actionType.Creator.Type,
			&actionType.CreateTime,
			&actionType.Updater.ID,
			&actionType.Updater.Type,
			&actionType.UpdateTime,
		)

		if err != nil {
			common.LogSafeError(ctx, "Row scan error", err)
			return []*interfaces.ActionType{}, err
		}

		// Convert a tag string to an array.
		actionType.Tags = libCommon.TagString2TagSlice(tagsStr)

		// 2.0 Deserialize condition.
		err = common.UnmarshalStoredJSON(conditionBytes, &actionType.Condition)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Condition after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.1 Deserialize affect.
		err = common.UnmarshalStoredJSON(affectBytes, &actionType.Affect)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Affect after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.2 Deserialize action_source.
		err = common.UnmarshalStoredJSON(actionSourceBytes, &actionType.ActionSource)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal ActionSource after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.3 Deserialize parameters.
		err = common.UnmarshalStoredJSON(parametersBytes, &actionType.Parameters)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Parameters after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		// 2.4 Deserialize schedule.
		err = common.UnmarshalStoredJSON(scheduleBytes, &actionType.Schedule)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Schedule after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}
		actionType.Aliases = common.DecodeStoredAliases(ctx, aliasesRaw)
		actionType.Lifecycle = interfaces.LifecycleOf(common.DecodeStoredLifecycle(ctx, lifecycleStatusBytes, deprecationBytes))
		if err := common.UnmarshalStoredJSON(operationConfigRaw, &(&actionType).OperationConfig); err != nil {
			return nil, err
		}
		if err = unmarshalImpactContractsJSON(impactContractsRaw, &actionType); err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal ImpactContracts after getting action type, err", err)
			return []*interfaces.ActionType{}, err
		}

		actionTypes = append(actionTypes, &actionType)
	}

	span.SetStatus(codes.Ok, "")
	return actionTypes, nil
}

func (ata *actionTypeAccess) UpdateActionType(ctx context.Context, tx *sql.Tx, actionType *interfaces.ActionType) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "UpdateActionType")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	// Convert tags to a string.
	tagsStr := libCommon.TagSlice2TagString(actionType.Tags)
	// 2.0 Serialize condition.
	conditionBytes, err := jsoncodec.Marshal(actionType.Condition)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Condition, err", err)
		return err
	}

	// 2.1 Serialize affect.
	affectBytes, err := jsoncodec.Marshal(actionType.Affect)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Affect, err", err)
		return err
	}

	// 2.2 Serialize action_source.
	actionSourceBytes, err := jsoncodec.Marshal(actionType.ActionSource)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal ActionSource, err", err)
		return err
	}

	// 2.3 Serialize parameters.
	parameterBytes, err := jsoncodec.Marshal(actionType.Parameters)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Parameters, err", err)
		return err
	}

	// 2.4 Serialize schedule.
	scheduleBytes, err := jsoncodec.Marshal(actionType.Schedule)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Schedule, err", err)
		return err
	}

	// 2.5 Serialize impact_contracts; store NULL when empty.
	impactContractsBytes, err := marshalImpactContractsJSON(actionType)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal ImpactContracts, err", err)
		return err
	}
	operationConfigBytes, err := marshalOperationConfig(actionType.OperationConfig)
	if err != nil {
		return err
	}
	aliases, err := common.EncodeAliases(actionType.Aliases)
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Aliases, err", err)
		return err
	}
	lifecycleStatus, deprecation, err := common.EncodeLifecycle(actionType.Lifecycle.Columns())
	if err != nil {
		common.LogSafeError(ctx, "Failed to marshal Lifecycle, err", err)
		return err
	}

	data := map[string]any{
		"f_name":                   actionType.ATName,
		"f_tags":                   tagsStr,
		"f_comment":                actionType.Comment,
		"f_icon":                   actionType.Icon,
		"f_color":                  actionType.Color,
		"f_bkn_raw_content":        actionType.BKNRawContent,
		"f_action_type":            actionType.ActionType,
		"f_action_intent":          actionType.ActionIntent,
		"f_impact_contracts":       impactContractsBytes,
		"f_operation_config":       operationConfigBytes,
		"f_aliases":                aliases,
		"f_lifecycle_status":       lifecycleStatus,
		"f_deprecation":            deprecation,
		"f_object_type_id":         actionType.ObjectTypeID,
		"f_condition":              conditionBytes,
		"f_affect":                 affectBytes,
		"f_action_source":          actionSourceBytes,
		"f_parameters":             parameterBytes,
		"f_schedule":               scheduleBytes,
		"f_execution_subject":      actionType.EventColumnValues()[0],
		"f_execution_subject_type": actionType.EventColumnValues()[1],
		"f_rule_version":           actionType.EventColumnValues()[2],
		"f_updater":                actionType.Updater.ID,
		"f_updater_type":           actionType.Updater.Type,
		"f_update_time":            actionType.UpdateTime,
		"f_revision":               interfaces.NewDefinitionRevision(),
	}
	sqlStr, vals, err := sq.Update(AT_TABLE_NAME).
		SetMap(data).
		Where(sq.Eq{"f_id": actionType.ATID}).
		Where(sq.Eq{"f_kn_id": actionType.KNID}).
		Where(sq.Eq{"f_branch": actionType.Branch}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of update action type by action type id, error", err)
		return err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	ret, err := tx.Exec(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "update action type error", err)
		return err
	}
	key := sq.Eq{"f_id": actionType.ATID, "f_kn_id": actionType.KNID, "f_branch": actionType.Branch}
	if err = common.EnsureRowUpdated(ctx, tx, ret, AT_TABLE_NAME, key); err != nil {
		common.LogSafeError(ctx, "Update action type found no row", err)
		return err
	}

	span.SetStatus(codes.Ok, "")
	return nil
}

func (ata *actionTypeAccess) UpdateActionTypes(ctx context.Context, tx *sql.Tx,
	actionTypes []*interfaces.ActionType) error {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "UpdateActionTypes")
	defer span.End()
	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
		attr.Int("action_type_count", len(actionTypes)),
	)
	if len(actionTypes) == 0 {
		return nil
	}
	knID, branch := actionTypes[0].KNID, actionTypes[0].Branch
	for _, actionType := range actionTypes {
		if actionType.KNID != knID || actionType.Branch != branch {
			return fmt.Errorf("batch update action types must have one knowledge network and branch")
		}
	}
	columns := []string{
		"f_name", "f_tags", "f_comment", "f_icon", "f_color", "f_bkn_raw_content",
		"f_action_type", "f_action_intent", "f_impact_contracts", "f_operation_config", "f_aliases", "f_lifecycle_status", "f_deprecation", "f_object_type_id",
		"f_condition", "f_affect", "f_action_source", "f_parameters", "f_schedule",
		"f_execution_subject", "f_execution_subject_type", "f_rule_version",
		"f_updater", "f_updater_type", "f_update_time",
	}
	for start := 0; start < len(actionTypes); {
		end := start
		seenIDs := make(map[string]struct{}, min(actionTypeUpdateBatchSize, len(actionTypes)-start))
		for end < len(actionTypes) && end-start < actionTypeUpdateBatchSize {
			if _, duplicate := seenIDs[actionTypes[end].ATID]; duplicate {
				break
			}
			seenIDs[actionTypes[end].ATID] = struct{}{}
			end++
		}
		batch := actionTypes[start:end]
		serialized := make([][]any, 0, len(batch))
		for _, actionType := range batch {
			values, err := actionTypeUpdateValues(actionType)
			if err != nil {
				common.LogSafeError(ctx, "Failed to marshal action type for batch update", err)
				return err
			}
			serialized = append(serialized, values)
		}

		var statement strings.Builder
		args := make([]any, 0, len(columns)*len(batch)*2+len(batch)+2)
		statement.WriteString("UPDATE ")
		statement.WriteString(AT_TABLE_NAME)
		statement.WriteString(" SET ")
		for columnIndex, column := range columns {
			if columnIndex > 0 {
				statement.WriteString(", ")
			}
			statement.WriteString(column)
			statement.WriteString(" = CASE f_id")
			for rowIndex, actionType := range batch {
				statement.WriteString(" WHEN ? THEN ?")
				args = append(args, actionType.ATID, serialized[rowIndex][columnIndex])
			}
			statement.WriteString(" ELSE ")
			statement.WriteString(column)
			statement.WriteString(" END")
		}
		statement.WriteString(", f_revision = REPLACE(UUID(), '-', '')")
		statement.WriteString(" WHERE f_kn_id = ? AND f_branch = ? AND f_id IN (")
		args = append(args, knID, branch)
		for index, actionType := range batch {
			if index > 0 {
				statement.WriteByte(',')
			}
			statement.WriteByte('?')
			args = append(args, actionType.ATID)
		}
		statement.WriteByte(')')
		sqlStr := statement.String()
		otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(args)))
		if _, err := tx.Exec(sqlStr, args...); err != nil {
			common.LogSafeError(ctx, "Batch update action types failed", err)
			return err
		}
		start = end
	}
	span.SetStatus(codes.Ok, "")
	return nil
}

func actionTypeUpdateValues(actionType *interfaces.ActionType) ([]any, error) {
	serialized, err := serializeActionTypeFields(actionType)
	if err != nil {
		return nil, err
	}
	return []any{
		actionType.ATName, libCommon.TagSlice2TagString(actionType.Tags), actionType.Comment,
		actionType.Icon, actionType.Color, actionType.BKNRawContent, actionType.ActionType,
		actionType.ActionIntent, serialized.impactContracts, serialized.operationConfig, serialized.aliases, serialized.lifecycleStatus, serialized.deprecation, actionType.ObjectTypeID,
		serialized.condition, serialized.affect, serialized.actionSource, serialized.parameters,
		serialized.schedule,
		actionType.EventColumnValues()[0], actionType.EventColumnValues()[1], actionType.EventColumnValues()[2],
		actionType.Updater.ID, actionType.Updater.Type, actionType.UpdateTime,
	}, nil
}

func (ata *actionTypeAccess) DeleteActionTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, atIDs []string) (int64, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "DeleteActionTypesByIDs")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	if len(atIDs) == 0 {
		span.SetStatus(codes.Ok, "")
		return 0, nil
	}

	sqlStr, vals, err := sq.Delete(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		Where(sq.Eq{"f_id": atIDs}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of delete action type by action type id, error", err)
		return 0, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	ret, err := tx.Exec(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "Delete data error", err)
		return 0, err
	}

	// Number of rows affected by the SQL statement.
	RowsAffected, err := ret.RowsAffected()
	if err != nil {
		common.LogSafeError(ctx, "Get RowsAffected error", err)
		return 0, err
	}

	logger.Infof("RowsAffected: %d", RowsAffected)
	span.SetStatus(codes.Ok, "")
	return RowsAffected, nil
}

func (ata *actionTypeAccess) DeleteActionTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) (int64, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "DeleteActionTypesByKnID")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	sqlStr, vals, err := sq.Delete(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of delete action type by kn_id, error", err)
		return 0, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	ret, err := tx.Exec(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "Delete data error", err)
		return 0, err
	}

	// Number of rows affected by the SQL statement.
	RowsAffected, err := ret.RowsAffected()
	if err != nil {
		common.LogSafeError(ctx, "Get RowsAffected error", err)
		return 0, err
	}

	logger.Infof("RowsAffected: %d", RowsAffected)
	span.SetStatus(codes.Ok, "")
	return RowsAffected, nil
}

func (ata *actionTypeAccess) GetActionTypeIDsByKnID(ctx context.Context, knID string, branch string) ([]string, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "GetActionTypeIDsByKnID")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	// Query.
	sqlStr, vals, err := sq.Select(
		"f_id",
	).From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		ToSql()
	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of select action type ids by kn_id, error", err)
		return nil, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	rows, err := ata.db.Query(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "List data error", err)
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	atIDs := []string{}
	for rows.Next() {

		var atID string
		err := rows.Scan(
			&atID,
		)
		if err != nil {
			common.LogSafeError(ctx, "Row scan error", err)
			return nil, err
		}

		atIDs = append(atIDs, atID)
	}

	span.SetStatus(codes.Ok, "")
	return atIDs, nil
}

// Build SQL filter conditions.
func processQueryCondition(query interfaces.ActionTypesQueryParams, subBuilder sq.SelectBuilder) sq.SelectBuilder {
	if query.NamePattern != "" {
		// Fuzzy-match name or ID; either match is sufficient.
		subBuilder = subBuilder.Where(sq.Expr("(instr(f_name, ?) > 0 OR instr(f_id, ?) > 0)", query.NamePattern, query.NamePattern))
	}

	if query.Tag != "" {
		subBuilder = subBuilder.Where(sq.Expr("instr(f_tags, ?) > 0", `"`+query.Tag+`"`))
	}

	if query.KNID != "" {
		subBuilder = subBuilder.Where(sq.Eq{"f_kn_id": query.KNID})
	}

	if query.Branch != "" {
		subBuilder = subBuilder.Where(sq.Eq{"f_branch": query.Branch})
	} else {
		// Query business knowledge networks on the main branch.
		subBuilder = subBuilder.Where(sq.Eq{"f_branch": interfaces.MAIN_BRANCH})
	}

	if query.OperationKind != "" {
		subBuilder = subBuilder.Where(sq.Expr("JSON_VALUE(f_operation_config, '$.type') = ?", query.OperationKind))
	}
	if query.ExcludeOperationKind != "" {
		subBuilder = subBuilder.Where(sq.Expr("(JSON_VALUE(f_operation_config, '$.type') IS NULL OR JSON_VALUE(f_operation_config, '$.type') <> ?)", query.ExcludeOperationKind))
	}
	if query.RelationOperation != "" {
		subBuilder = subBuilder.Where(sq.Expr("JSON_VALUE(f_operation_config, '$.relation_operation') = ?", query.RelationOperation))
	}
	if query.EventClass != "" {
		subBuilder = subBuilder.Where(sq.Expr("JSON_VALUE(f_operation_config, '$.event_class') = ?", query.EventClass))
	}
	if query.ActionType != "" {
		subBuilder = subBuilder.Where(sq.Eq{"f_action_type": query.ActionType})
	}

	if len(query.ObjectTypeIDs) > 0 {
		subBuilder = subBuilder.Where(sq.Eq{"f_object_type_id": query.ObjectTypeIDs})
	}

	if query.ATIDs != nil {
		subBuilder = subBuilder.Where(sq.Eq{"f_id": query.ATIDs})
	}
	if query.ValidAuthorizationIDsOnly {
		subBuilder = subBuilder.Where(sq.Expr(
			"f_id <> '' AND f_id = TRIM(f_id) AND instr(f_id, '/') = 0 AND instr(f_id, '*') = 0"))
	}

	return subBuilder
}

// Query current action types on the main branch.
func (ata *actionTypeAccess) GetAllActionTypesByKnID(ctx context.Context, knID string, branch string) (map[string]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "GetAllActionTypesByKnID")
	defer span.End()

	span.SetAttributes(
		attr.Key("db_url").String(libdb.GetDBUrl()),
		attr.Key("db_type").String(libdb.GetDBType()),
	)

	sqlStr, vals, err := sq.Select(
		"f_id",
		"f_name",
		"f_tags",
		"f_comment",
		"f_icon",
		"f_color",
		"f_bkn_raw_content",
		"f_kn_id",
		"f_branch",
		"f_action_type",
		"f_action_intent",
		"f_impact_contracts", "f_operation_config",
		"f_aliases",
		"f_lifecycle_status",
		"f_deprecation",
		"f_object_type_id",
		"f_condition",
		"f_affect",
		"f_action_source",
		"f_parameters",
		"f_schedule",
		"f_execution_subject", "f_execution_subject_type", "f_rule_version",
		"f_creator",
		"f_creator_type",
		"f_create_time",
		"f_updater",
		"f_updater_type",
		"f_update_time").
		From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		ToSql()

	if err != nil {
		common.LogSafeError(ctx, "Failed to build the sql of select action types, error", err)
		return map[string]*interfaces.ActionType{}, err
	}

	// Record the processed SQL string.
	otellog.LogDebug(ctx, common.SafeQuerySummary(sqlStr, len(vals)))

	rows, err := ata.db.Query(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "List data error", err)
		return map[string]*interfaces.ActionType{}, err
	}
	defer func() { _ = rows.Close() }()

	actionTypes := make(map[string]*interfaces.ActionType)
	for rows.Next() {
		actionType := interfaces.ActionType{
			ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE,
		}
		tagsStr := ""
		var (
			conditionBytes       []byte
			affectBytes          []byte
			actionSourceBytes    []byte
			parametersBytes      []byte
			scheduleBytes        []byte
			operationConfigRaw   []byte
			impactContractsRaw   []byte
			aliasesRaw           []byte
			lifecycleStatusBytes []byte
			deprecationBytes     []byte
		)
		err := rows.Scan(
			&actionType.ATID,
			&actionType.ATName,
			&tagsStr,
			&actionType.Comment,
			&actionType.Icon,
			&actionType.Color,
			&actionType.BKNRawContent,
			&actionType.KNID,
			&actionType.Branch,
			&actionType.ActionType,
			&actionType.ActionIntent,
			&impactContractsRaw,
			&operationConfigRaw,
			&aliasesRaw,
			&lifecycleStatusBytes,
			&deprecationBytes,
			&actionType.ObjectTypeID,
			&conditionBytes,
			&affectBytes,
			&actionSourceBytes,
			&parametersBytes,
			&scheduleBytes,
			actionType.ExecutionSubjectIDColumn(),
			actionType.ExecutionSubjectTypeColumn(),
			&actionType.RuleVersion,
			&actionType.Creator.ID,
			&actionType.Creator.Type,
			&actionType.CreateTime,
			&actionType.Updater.ID,
			&actionType.Updater.Type,
			&actionType.UpdateTime,
		)
		if err != nil {
			common.LogSafeError(ctx, "Row scan error", err)
			return map[string]*interfaces.ActionType{}, err
		}

		// Convert a tag string to an array.
		actionType.Tags = libCommon.TagString2TagSlice(tagsStr)

		// 2.0 Deserialize condition.
		err = common.UnmarshalStoredJSON(conditionBytes, &actionType.Condition)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Condition after getting action type, err", err)
			return map[string]*interfaces.ActionType{}, err
		}
		// 2.1 Deserialize affect.
		err = common.UnmarshalStoredJSON(affectBytes, &actionType.Affect)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Affect after getting action type, err", err)
			return map[string]*interfaces.ActionType{}, err
		}
		// 2.2 Deserialize action_source.
		err = common.UnmarshalStoredJSON(actionSourceBytes, &actionType.ActionSource)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal ActionSource after getting action type, err", err)
			return map[string]*interfaces.ActionType{}, err
		}
		// 2.3 Deserialize parameters.
		err = common.UnmarshalStoredJSON(parametersBytes, &actionType.Parameters)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Parameters after getting action type, err", err)
			return map[string]*interfaces.ActionType{}, err
		}
		// 2.4 Deserialize schedule.
		err = common.UnmarshalStoredJSON(scheduleBytes, &actionType.Schedule)
		if err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal Schedule after getting action type, err", err)
			return map[string]*interfaces.ActionType{}, err
		}
		actionType.Aliases = common.DecodeStoredAliases(ctx, aliasesRaw)
		actionType.Lifecycle = interfaces.LifecycleOf(common.DecodeStoredLifecycle(ctx, lifecycleStatusBytes, deprecationBytes))
		if err := common.UnmarshalStoredJSON(operationConfigRaw, &(&actionType).OperationConfig); err != nil {
			return nil, err
		}
		if err = unmarshalImpactContractsJSON(impactContractsRaw, &actionType); err != nil {
			common.LogSafeError(ctx, "Failed to unmarshal ImpactContracts after getting action type, err", err)
			return map[string]*interfaces.ActionType{}, err
		}

		actionTypes[actionType.ATID] = &actionType
	}

	span.SetStatus(codes.Ok, "")
	return actionTypes, nil
}

func marshalImpactContractsJSON(actionType *interfaces.ActionType) ([]byte, error) {
	if len(actionType.ImpactContracts) == 0 {
		return nil, nil
	}
	return jsoncodec.Marshal(actionType.ImpactContracts)
}

func unmarshalImpactContractsJSON(raw []byte, actionType *interfaces.ActionType) error {
	if len(raw) == 0 {
		actionType.ImpactContracts = nil
		return nil
	}
	return jsoncodec.Unmarshal(raw, &actionType.ImpactContracts)
}

// ListAliasedActionTypes lists the ID, name and aliases of every action type of the branch that has
// aliases. A network without aliases answers no rows.
func (ata *actionTypeAccess) ListAliasedActionTypes(ctx context.Context, knID string, branch string) ([]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "ListAliasedActionTypes")
	defer span.End()

	sqlStr, vals, err := sq.Select("f_id", "f_name", "f_aliases").From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		Where(sq.NotEq{"f_aliases": nil}).
		ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := ata.db.Query(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "Query aliased action types failed", err)
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []*interfaces.ActionType
	for rows.Next() {
		actionType := &interfaces.ActionType{ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE}
		var aliases []byte
		if err = rows.Scan(&actionType.ATID, &actionType.ATName, &aliases); err != nil {
			return nil, err
		}
		actionType.Aliases = common.DecodeStoredAliases(ctx, aliases)
		result = append(result, actionType)
	}
	span.SetStatus(codes.Ok, "")
	return result, rows.Err()
}

func (ata *actionTypeAccess) ListDeprecatedActionTypes(ctx context.Context, knID string, branch string) ([]*interfaces.ActionType, error) {
	ctx, span := oteltrace.StartNamedClientSpan(ctx, "ListDeprecatedActionTypes")
	defer span.End()

	sqlStr, vals, err := sq.Select("f_id", "f_name", "f_lifecycle_status", "f_deprecation").From(AT_TABLE_NAME).
		Where(sq.Eq{"f_kn_id": knID}).
		Where(sq.Eq{"f_branch": branch}).
		Where(sq.Eq{"f_lifecycle_status": interfaces.LIFECYCLE_DEPRECATED}).
		ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := ata.db.Query(sqlStr, vals...)
	if err != nil {
		common.LogSafeError(ctx, "Query deprecated action types failed", err)
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []*interfaces.ActionType
	for rows.Next() {
		actionType := &interfaces.ActionType{ModuleType: interfaces.MODULE_TYPE_ACTION_TYPE}
		var status, deprecation []byte
		if err = rows.Scan(&actionType.ATID, &actionType.ATName, &status, &deprecation); err != nil {
			return nil, err
		}
		actionType.Lifecycle = interfaces.LifecycleOf(common.DecodeStoredLifecycle(ctx, status, deprecation))
		result = append(result, actionType)
	}
	span.SetStatus(codes.Ok, "")
	return result, rows.Err()
}

// marshalOperationConfig stores legacy definitions as SQL NULL.
func marshalOperationConfig(config *interfaces.ActionOperationConfig) ([]byte, error) {
	if config == nil {
		return nil, nil
	}
	return jsoncodec.Marshal(config)
}
