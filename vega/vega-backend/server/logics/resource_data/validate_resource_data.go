// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource_data

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/mitchellh/mapstructure"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

// ValidateResourceDataRequest validates the query parameters against the loaded resource.
func ValidateResourceDataRequest(ctx context.Context,
	params *interfaces.ResourceDataQueryParams, res *interfaces.Resource) error {
	category := resourceDataPaginationCategory(res, params)
	if err := ValidateResourceDataQueryParams(ctx, params, category); err != nil {
		return err
	}
	if err := validateResourceDataQueryGroupByFields(ctx, params, res.SchemaDefinition); err != nil {
		return err
	}
	if err := validateCalendarGroupByFields(ctx, params.GroupBy, res.SchemaDefinition); err != nil {
		return err
	}
	prepared, err := prepareResourceDataFields(res, params)
	if err != nil {
		return mapResourceDataQueryError(ctx, err)
	}
	params.OutputFields = prepared.OutputFields
	return nil
}

// prepareResourceDataFields applies the Other-column policy to new table and logical-view queries.
// Cursor continuations use the projection already selected for the first page.
func prepareResourceDataFields(res *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryParams, error) {
	if params.Paging.Cursor != "" {
		return params, nil
	}
	otherFields := resourceOtherFields(res)
	if len(otherFields) == 0 {
		return params, nil
	}

	if !isAggregateQuery(params) {
		for _, name := range params.OutputFields {
			if otherFields[name] != nil {
				return nil, interfaces.NewOutputFieldError(interfaces.OutputFieldUnsupported, name)
			}
		}
	}
	if params.Aggregation != nil && otherFields[params.Aggregation.Property] != nil {
		return nil, interfaces.NewConditionBuildError("field %q cannot be used in aggregation because its type is other", params.Aggregation.Property)
	}
	for _, group := range params.GroupBy {
		if group != nil && otherFields[group.Property] != nil {
			return nil, interfaces.NewConditionBuildError("field %q cannot be grouped because its type is other", group.Property)
		}
	}
	aggregateOutput := params.AggregateOutputAlias()
	for _, sort := range params.Sort {
		if sort == nil || (aggregateOutput != "" && (sort.Field == aggregateOutput || sort.Field == "__value")) {
			continue
		}
		if otherFields[sort.Field] != nil {
			return nil, interfaces.NewConditionBuildError("field %q cannot be sorted because its type is other", sort.Field)
		}
	}
	if err := validateResourceFilterFields(params, otherFields); err != nil {
		return nil, err
	}

	if isAggregateQuery(params) || len(params.OutputFields) > 0 {
		return params, nil
	}
	// An explicit column list prevents connectors and index readers from selecting all columns.
	outputFields := make([]string, 0, len(res.SchemaDefinition)-len(otherFields))
	for _, field := range res.SchemaDefinition {
		if field.Name != "" && field.Type != interfaces.DataType_Other {
			outputFields = append(outputFields, field.Name)
		}
	}
	if len(outputFields) == 0 {
		return nil, interfaces.NewOutputFieldError(interfaces.OutputFieldNoneQueryable, "")
	}
	prepared := *params
	prepared.OutputFields = outputFields
	return &prepared, nil
}

func validateResourceFilterFields(params *interfaces.ResourceDataQueryParams, fields map[string]*interfaces.Property) error {
	if err := filter_condition.ValidateFilterFields(params.FixedFilterCondCfg, fields); err != nil {
		return interfaces.NewStoredConditionBuildError(err)
	}
	return filter_condition.ValidateFilterFields(params.FilterCondCfg, fields)
}

func resourceOtherFields(res *interfaces.Resource) map[string]*interfaces.Property {
	if res.Category != interfaces.ResourceCategoryTable && res.Category != interfaces.ResourceCategoryLogicalView {
		return nil
	}
	otherFields := make(map[string]*interfaces.Property)
	for _, field := range res.SchemaDefinition {
		if field.Name != "" && field.Type == interfaces.DataType_Other {
			otherFields[field.Name] = &interfaces.Property{
				Name:       field.Name,
				Type:       field.Type,
				Filterable: new(false),
			}
		}
	}
	return otherFields
}

// Parameter verification for resource data query
func ValidateResourceDataQueryParams(ctx context.Context, params *interfaces.ResourceDataQueryParams, category string) error {
	if err := validateBinaryMode(ctx, params.BinaryMode); err != nil {
		return err
	}
	if params.Paging.Cursor != "" {
		return validateResourceDataCursorContinuation(ctx, params)
	}

	// Verify whether the format is original or flat
	if params.Format == "" {
		params.Format = interfaces.Format_Original
	} else {
		err := validateFormat(ctx, params.Format)
		if err != nil {
			return err
		}
	}
	if params.BinaryMode == nil {
		defaultBinaryMode := interfaces.BinaryModeMetadata
		params.BinaryMode = &defaultBinaryMode
	}

	err := validateResourceDataPaging(ctx, params, category)
	if err != nil {
		return err
	}

	// Verify the sorting parameter
	if category != interfaces.ResourceCategoryAPI {
		if err := validateSortFields(ctx, params.Sort); err != nil {
			return err
		}
	}

	// Parameter verification in Aggregation mode: It is performed when any of the parameters Aggregation, GroupBy, or Having exists
	if isAggregateQuery(params) {
		err = validateAggregateParams(ctx, params)
		if err != nil {
			return err
		}
	}

	if category == interfaces.ResourceCategoryAPI {
		// API 执行器校验原始条件树，包括节点内的显式 null 和多余字段。
		return nil
	}

	// The filter conditions are connected using a map and then decoded into the condCfg
	var actualCond *interfaces.FilterCondCfg
	err = mapstructure.Decode(params.FilterCondition, &actualCond)
	if err != nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterCondition).
			WithErrorDetails(fmt.Sprintf("mapstructure decode filters failed: %s", err.Error()))
	}
	params.FilterCondCfg = actualCond

	// Verify the global filtering conditions: whether the operators, field types, and operators match
	err = validateFilterCondCfg(ctx, params.FilterCondCfg)
	if err != nil {
		return err
	}

	return nil
}

func validateBinaryMode(ctx context.Context, mode *string) error {
	if mode == nil || *mode == interfaces.BinaryModeMetadata || *mode == interfaces.BinaryModeContent {
		return nil
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
		WithErrorDetails("binary_mode must be either metadata or content")
}

func validateResourceDataPaging(ctx context.Context, params *interfaces.ResourceDataQueryParams, category string) error {
	if category == interfaces.ResourceCategoryAPI {
		if err := ValidateAPIResourcePagingMode(ctx, params.Paging.Mode); err != nil {
			return err
		}
		if params.Paging.Mode == interfaces.PagingModeCursor {
			if err := ValidateResourceCursorKeepAlive(ctx, params.Paging.KeepAliveSec); err != nil {
				return err
			}
		}
		if params.Paging.Mode == "" {
			params.Paging.Mode = interfaces.PagingModeSingle
		}
		if params.Paging.Offset < 0 {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Offset).
				WithErrorDetails("paging.offset must not be negative")
		}
		if params.Paging.Limit < 0 {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Limit).
				WithErrorDetails("paging.limit must not be negative")
		}
		return nil
	}
	paging := params.Paging
	if paging.Mode == interfaces.PagingModeCursor && paging.Limit == 0 {
		paging.Limit = interfaces.MaxPageLimit
	}
	params.Paging = paging.Normalized()
	if params.Paging.Mode == interfaces.PagingModeCursor {
		if params.Paging.Offset < 0 {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Offset).
				WithErrorDetails("paging.offset must not be negative")
		}
		if params.Paging.Limit < interfaces.MinPageLimit || params.Paging.Limit > interfaces.MaxPageLimit {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Limit).
				WithErrorDetails(fmt.Sprintf("paging.limit must be in the range of [%d,%d] for cursor paging", interfaces.MinPageLimit, interfaces.MaxPageLimit))
		}
		if err := ValidateResourceCursorKeepAlive(ctx, params.Paging.KeepAliveSec); err != nil {
			return err
		}
		return nil
	}
	if params.Paging.Mode != interfaces.PagingModeSingle {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("paging.mode must be either single or cursor")
	}
	return validatePaginationParams(ctx, params.Paging.Offset, params.Paging.Limit)
}

func validateResourceDataCursorContinuation(ctx context.Context, params *interfaces.ResourceDataQueryParams) error {
	paging := params.Paging
	if paging.Mode != "" || paging.Offset != 0 || paging.Limit != 0 || paging.KeepAliveSec != 0 ||
		params.FilterCondition != nil || len(params.Sort) != 0 || len(params.OutputFields) != 0 ||
		params.Aggregation != nil || len(params.GroupBy) != 0 || params.Having != nil ||
		params.BinaryMode != nil || params.IgnoreLocalIndex != nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails("cursor continuation must contain only paging.cursor")
	}
	// The initial request freezes this value in the cursor session.
	params.NeedTotal = false
	return nil
}

func validateFormat(ctx context.Context, format string) error {
	if format != interfaces.Format_Original && format != interfaces.Format_Flat {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Format).
			WithErrorDetails(fmt.Sprintf("The output format should be %s or %s", interfaces.Format_Original, interfaces.Format_Flat))
	}

	return nil
}

// Pagination sorting parameter verification
func validatePaginationParams(ctx context.Context, offset, limit int) error {
	// from + size query verification
	if offset < 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Offset).
			WithErrorDetails("When execute From + size query, 'offset' should be >= 0")
	}

	if limit < interfaces.MIN_LIMIT || limit > interfaces.MAX_SEARCH_SIZE {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Limit).
			WithErrorDetails(fmt.Sprintf("Limit should be in the range of [%d,%d]", interfaces.MIN_LIMIT, interfaces.MAX_SEARCH_SIZE))
	}

	return nil
}

func validateSortFields(ctx context.Context, sortFields []*interfaces.SortField) error {
	for _, sortField := range sortFields {
		if sortField == nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Direction).
				WithErrorDetails("sort items must be objects")
		}
		sortField.Direction = strings.ToUpper(sortField.Direction)
		if sortField.Direction != interfaces.ASC_DIRECTION &&
			sortField.Direction != interfaces.DESC_DIRECTION {

			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Direction).
				WithErrorDetails("The sort direction should be desc or asc")
		}
	}

	return nil
}

func validateFilterCondCfg(ctx context.Context, cfg *interfaces.FilterCondCfg) error {
	if cfg == nil {
		return nil
	}

	// Determine whether the filter is an empty object {}
	if cfg.Field == "" && cfg.Operation == "" && len(cfg.SubConds) == 0 && cfg.ValueFrom == "" && cfg.Value == nil {
		return nil
	}

	// Filtering operator
	if cfg.Operation == "" {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_NullParameter_FilterConditionOperation)
	}

	condFactory, exists := filter_condition.OperationMap[cfg.Operation]
	if !exists {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_UnsupportFilterConditionOperation).
			WithErrorDetails(fmt.Sprintf("Unsupported filter condition operation: %s", cfg.Operation))
	}

	if !condFactory.SupportSubCond() {
		if len(cfg.SubConds) > 0 {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_UnsupportFilterConditionOperation).
				WithErrorDetails(fmt.Sprintf("operation '%s' does not support sub conditions", cfg.Operation))
		}
	} else {
		if len(cfg.SubConds) > interfaces.MaxSubCondition {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_CountExceeded_FilterConditionSubConds).
				WithErrorDetails(fmt.Sprintf("The number of subConditions exceeds %d", interfaces.MaxSubCondition))
		}

		for _, subCond := range cfg.SubConds {
			err := validateFilterCondCfg(ctx, subCond)
			if err != nil {
				return err
			}
		}
	}

	if condFactory.NeedName() {
		// The name of the filter field cannot be empty
		if cfg.Field == "" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_NullParameter_FilterConditionName)
		}
	}

	if condFactory.NeedValue() {
		if cfg.Value == nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_NullParameter_FilterConditionValue)
		}

		if err := filter_condition.NormalizeValueFrom(cfg); err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterConditionValueFrom).
				WithErrorDetails(err.Error())
		}

		if condFactory.IsSingleValue() {
			// The value on the right is a single value
			if _, ok := cfg.Value.([]any); ok {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterConditionValue).
					WithErrorDetails(fmt.Sprintf("[%s] operation's value should be a single value", cfg.Operation))
			}
		} else if condFactory.IsFixedLenArrayValue() {
			// The value on the right is an array value
			if vals, ok := cfg.Value.([]any); !ok {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterConditionValue).
					WithErrorDetails(fmt.Sprintf("[%s] operation's value must be an array", cfg.Operation))
			} else {
				if condFactory.IsFixedLenArrayValue() && len(vals) != condFactory.RequiredValueLen() {
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterConditionValue).
						WithErrorDetails(fmt.Sprintf("[%s] operation's value must contain %d values", cfg.Operation, condFactory.RequiredValueLen()))
				} else if len(vals) == 0 {
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterConditionValue).
						WithErrorDetails(fmt.Sprintf("[%s] operation's value should contains at least 1 value", cfg.Operation))
				}
				if cfg.Operation == filter_condition.OperationBefore {
					if err := filter_condition.NormalizeBeforeInterval(vals); err != nil {
						return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_FilterConditionValue).
							WithErrorDetails(err.Error())
					}
				}
			}
		}
	}

	return nil
}

// isAggregateQuery determines whether it is an aggregated query
func isAggregateQuery(params *interfaces.ResourceDataQueryParams) bool {
	// Infer based on the aggregation-related fields
	return params.Aggregation != nil || len(params.GroupBy) > 0 || params.Having != nil
}

// validateCalendarInterval verifies whether calendar_interval is a valid enumeration value
// The allowed values include: minute, hour, day, week, month, quarter, year
func validateCalendarInterval(ctx context.Context, calendarInterval string) error {
	switch calendarInterval {
	case interfaces.CALENDAR_UNIT_MINUTE,
		interfaces.CALENDAR_UNIT_HOUR,
		interfaces.CALENDAR_UNIT_DAY,
		interfaces.CALENDAR_UNIT_WEEK,
		interfaces.CALENDAR_UNIT_MONTH,
		interfaces.CALENDAR_UNIT_QUARTER,
		interfaces.CALENDAR_UNIT_YEAR:
		return nil
	default:
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_CalendarInterval).
			WithErrorDetails(fmt.Sprintf("Invalid calendar_interval value: %s, must be one of: minute, hour, day, week, month, quarter, year", calendarInterval))
	}
}

func validateCalendarGroupByFields(ctx context.Context, groups []*interfaces.GroupByItem, schema []*interfaces.Property) error {
	for _, group := range groups {
		if group == nil || group.CalendarInterval == "" {
			continue
		}
		fieldIndex := slices.IndexFunc(schema, func(field *interfaces.Property) bool {
			return field != nil && field.Name == group.Property
		})
		if fieldIndex < 0 {
			continue
		}
		field := schema[fieldIndex]
		if !interfaces.DataType_HasDatePart(field.Type) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_CalendarInterval).
				WithErrorDetails(fmt.Sprintf("calendar_interval requires a date, datetime, or timestamp field (got %q with type %q)", field.Name, field.Type))
		}
	}
	return nil
}

// validateAggregateParams verifies the aggregation query parameters
func validateAggregateParams(ctx context.Context, params *interfaces.ResourceDataQueryParams) error {
	// Verify aggregation
	if params.Aggregation != nil {
		if params.Aggregation.Property == "" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Aggregation).
				WithErrorDetails("Aggregation property cannot be empty")
		}
		// Verify the type of the aggregation function
		validAggr := map[string]bool{
			"count": true, "count_distinct": true, "sum": true,
			"max": true, "min": true, "avg": true,
		}
		if !validAggr[params.Aggregation.Aggr] {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Aggregation).
				WithErrorDetails(fmt.Sprintf("Unsupported aggregation function: %s", params.Aggregation.Aggr))
		}
		// A wildcard denotes all rows and is valid only for COUNT(*).
		if params.Aggregation.Property == "*" && params.Aggregation.Aggr != "count" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Aggregation).
				WithErrorDetails("Aggregation property '*' only supports count")
		}
	}

	// Verify group_by
	for _, groupByItem := range params.GroupBy {
		if groupByItem == nil || groupByItem.Property == "" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_GroupBy).
				WithErrorDetails("GroupBy property cannot be empty")
		}
		// Verify calendar_interval
		if groupByItem.CalendarInterval != "" {
			err := validateCalendarInterval(ctx, groupByItem.CalendarInterval)
			if err != nil {
				return err
			}
		}
	}

	// Verify having
	if params.Having != nil {
		// having depends on aggregation or count(*)
		if params.Aggregation == nil && params.Having.Field != "count(*)" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
				WithErrorDetails("Having clause requires aggregation or count(*)")
		}
		// Verify the field field
		if params.Having.Field != "__value" && params.Having.Field != "count(*)" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
				WithErrorDetails("Having field must be '__value' or 'count(*)'")
		}
		// Verify operation
		validOps := map[string]bool{
			"==":        true,
			"!=":        true,
			">":         true,
			">=":        true,
			"<":         true,
			"<=":        true,
			"in":        true,
			"not_in":    true,
			"range":     true,
			"out_range": true,
		}
		if !validOps[params.Having.Operation] {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
				WithErrorDetails(fmt.Sprintf("Unsupported having operation: %s", params.Having.Operation))
		}
		// Validate the value.
		if params.Having.Value == nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
				WithErrorDetails("Having value cannot be empty")
		}

		// HAVING 值结构在进入连接器前统一校验。
		switch params.Having.Operation {
		case "==", "!=", ">", ">=", "<", "<=":
			switch params.Having.Value.(type) {
			case []any, []string, map[string]any:
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
					WithErrorDetails("Having comparison requires a scalar value")
			}
		case "in", "not_in", "range", "out_range":
			var length int
			switch value := params.Having.Value.(type) {
			case []any:
				length = len(value)
			case []string:
				length = len(value)
			default:
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
					WithErrorDetails("Having operation requires an array")
			}
			if params.Having.Operation == "range" || params.Having.Operation == "out_range" {
				if length != 2 {
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
						WithErrorDetails("Having range requires exactly two values")
				}
			} else if length == 0 {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Having).
					WithErrorDetails("Having in/not_in requires a non-empty array")
			}
		}
	}

	return nil
}

// validateResourceDataQueryGroupByFields verifies fields whose validity depends on the resource schema.
// It runs after the resource is loaded so request-level validation can remain resource independent.
func validateResourceDataQueryGroupByFields(ctx context.Context, params *interfaces.ResourceDataQueryParams,
	schemaDefinition []*interfaces.Property) error {
	fields := make(map[string]string, len(schemaDefinition))
	for _, property := range schemaDefinition {
		if property != nil && property.Name != "" {
			fields[property.Name] = property.Type
		}
	}

	for _, groupByItem := range params.GroupBy {
		fieldType, ok := fields[groupByItem.Property]
		if !ok {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_GroupBy).
				WithErrorDetails(fmt.Sprintf("GroupBy property %q is not defined by the resource", groupByItem.Property))
		}
		if fieldType == interfaces.DataType_Binary || fieldType == interfaces.DataType_Other {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_GroupBy).
				WithErrorDetails(fmt.Sprintf("%s field %q cannot be used in group_by", fieldType, groupByItem.Property))
		}
	}

	if !isAggregateQuery(params) {
		return nil
	}
	if params.Aggregation != nil && fields[params.Aggregation.Property] == interfaces.DataType_Binary {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_Aggregation).
			WithErrorDetails(fmt.Sprintf("Binary field %q cannot be used in aggregation", params.Aggregation.Property))
	}
	// Aggregate results always contain the grouping dimensions and the aggregate
	// value. output_fields may name those outputs, but cannot introduce another
	// plain resource field into the projection.
	validOutputFields := make(map[string]struct{}, len(params.GroupBy)+1)
	for _, groupByItem := range params.GroupBy {
		validOutputFields[groupByItem.Property] = struct{}{}
	}
	if params.Aggregation != nil {
		aggregateAlias := params.Aggregation.Alias
		if aggregateAlias == "" {
			aggregateAlias = "__value"
		}
		validOutputFields[aggregateAlias] = struct{}{}
	} else if params.Having != nil && params.Having.Field == "count(*)" {
		validOutputFields["__value"] = struct{}{}
	}
	for _, outputField := range params.OutputFields {
		fieldType := fields[outputField]
		if fieldType == interfaces.DataType_Binary {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("Binary field %q cannot be requested by an aggregation query", outputField))
		}
		if fieldType == interfaces.DataType_Other {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("Other field %q cannot be requested by an aggregation query", outputField))
		}
		if _, valid := validOutputFields[outputField]; valid {
			continue
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Query_InvalidParameter).
			WithErrorDetails(fmt.Sprintf("Output field %q must be a group_by field or aggregate alias for an aggregation query", outputField))
	}

	return nil
}
