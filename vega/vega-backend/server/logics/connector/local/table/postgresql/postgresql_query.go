// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package postgresql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

// decodeColumnValue 将驱动字节值转为字符串，并保留其他驱动原值。
func decodeColumnValue(value any, _ interfaces.ColumnInfo, preserveBytes bool) (any, error) {
	if raw, ok := value.([]byte); ok && !preserveBytes {
		return string(raw), nil
	}
	return value, nil
}

func decodeBinaryValue(value any, _ interfaces.ColumnInfo, preserveBytes bool) (any, error) {
	if raw, ok := value.([]byte); ok && !preserveBytes {
		return string(raw), nil
	}
	return value, nil
}

// decodeTemporalValue 直接解释 lib/pq 返回的时间值，保留驱动的无穷值。
func decodeTemporalValue(value any, column interfaces.ColumnInfo, location *time.Location, rawSQL bool) (any, error) {
	if column.Type == interfaces.DataType_Date {
		if native, ok := value.(time.Time); ok {
			return native.Format(time.DateOnly), nil
		}
		return decodeColumnValue(value, column, false)
	}
	if column.Type == interfaces.DataType_Time {
		if native, ok := value.(time.Time); ok && !rawSQL && isZonedTimeType(column.NativeType) {
			if location == nil {
				return nil, interfaces.NewServerTimeZoneError()
			}
			return native.In(location), nil
		}
		return decodeColumnValue(value, column, false)
	}
	if value == nil || column.Type != interfaces.DataType_Datetime && column.Type != interfaces.DataType_Timestamp {
		return decodeColumnValue(value, column, false)
	}
	if raw, ok := value.([]byte); ok {
		value = string(raw)
	}
	switch native := value.(type) {
	case time.Time:
		instant, err := common.DateTimeInLocation(native, location, column.WallClock)
		if err == nil {
			return common.MillisTime{Time: instant}, nil
		}
		if _, ok := errors.AsType[*interfaces.ServerTimeZoneError](err); ok {
			return nil, err
		}
	case string:
		if native == "infinity" || native == "-infinity" {
			return native, nil
		}
	}
	return nil, fmt.Errorf("unable to format date-time result column %q", column.Name)
}

func isZonedTimeType(nativeType string) bool {
	switch normalizedResultTimeType(nativeType) {
	case "timestamptz", "timetz", "timestamp with time zone", "time with time zone":
		return true
	default:
		return false
	}
}

func normalizedResultTimeType(nativeType string) string {
	nativeType = strings.ToLower(strings.TrimSpace(nativeType))
	if base, precision, present := strings.Cut(nativeType, "("); present {
		if _, suffix, closed := strings.Cut(precision, ")"); closed {
			nativeType = strings.Join(strings.Fields(base+" "+suffix), " ")
		}
	}
	return nativeType
}

// ExecuteQuery 为 PostgreSQL 使用公共 Builder，复用既有结果扫描和归一化。
func (c *PostgresqlConnector) ExecuteQuery(ctx context.Context, resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	query, err := c.buildSelectBuilder(resource, params)
	if err != nil {
		return nil, err
	}
	rows, columns, err := c.OpenSQLBuilder(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	options := table.PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{BinaryMode: params.BinaryMode},
		table.QueryBinaryContentColumns(resource, params))
	result, err := c.scanQueryRows(rows, columns, options)
	if err != nil {
		return nil, fmt.Errorf("failed to scan query rows: %w", err)
	}
	// COUNT 独立执行，先释放数据 Rows，兼容单连接池。
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("failed to close query rows: %w", c.ClassifyQueryError(err))
	}
	if params.NeedTotal {
		text, args, err := ToSql(table.StructuredCountQuery(query))
		if err != nil {
			return nil, err
		}
		var total *int64
		if err := c.db.QueryRowContext(ctx, text, args...).Scan(&total); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			otellog.LogWarn(ctx, "Resource row count is unavailable")
		} else {
			result.TotalCount = total
		}
	}
	table.NormalizeQueryResult(result, resource, params)
	return result, nil
}

// buildSelectBuilder 将 DTO 的查询子句组装为公共 Builder，不创建连接或拼接 SQL 片段。
func (c *PostgresqlConnector) buildSelectBuilder(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*sb.SelectBuilder, error) {
	if params.Paging.Offset < 0 || params.Paging.Limit < 0 {
		return nil, interfaces.NewConditionBuildError("paging offset and limit must not be negative")
	}
	fields := make(map[string]*interfaces.Property, len(resource.SchemaDefinition))
	source := &sb.Table{
		ResourceID:          resource.ID,
		SourceIdentifier:    resource.SourceIdentifier,
		ColumnOriginalTypes: make(map[string]string),
	}
	for _, field := range resource.SchemaDefinition {
		fields[field.Name] = field
		if isSessionTimestamp(field.OriginalType) {
			name := field.OriginalName
			if name == "" {
				name = field.Name
			}
			source.ColumnOriginalTypes[name] = field.OriginalType
		}
	}
	sourceColumn := func(name string) sb.SqlNode {
		if field := fields[name]; field != nil {
			return sqlResourceColumn(field)
		}
		return sqlColumnName(name)
	}
	query := sb.Select().From(source)
	groupExpressions := make(map[string]sb.SqlNode, len(params.GroupBy))
	for _, group := range params.GroupBy {
		expr := sourceColumn(group.Property)
		if group.CalendarInterval != "" {
			var err error
			expr, err = sqlCalendarGroup(expr, group.CalendarInterval, fields[group.Property])
			if err != nil {
				return nil, err
			}
		}
		query.Columns(&sb.Alias{Expr: expr, Name: group.Property}).GroupBy(expr)
		groupExpressions[group.Property] = expr
	}
	var metric sb.SqlNode
	metricAlias := ""
	metricField := &interfaces.Property{Type: interfaces.DataType_Integer}
	if aggregation := params.Aggregation; aggregation != nil {
		name := strings.ToUpper(aggregation.Aggr)
		distinct := name == "COUNT_DISTINCT"
		if distinct {
			name = "COUNT"
		}
		switch name {
		case "COUNT", "SUM", "AVG", "MIN", "MAX":
		default:
			return nil, interfaces.NewConditionBuildError("unsupported aggregate function")
		}
		var arg sb.SqlNode = &sb.Star{}
		if aggregation.Property != "*" {
			arg = sourceColumn(aggregation.Property)
		} else if name != "COUNT" || distinct {
			return nil, interfaces.NewConditionBuildError("aggregate wildcard requires count")
		}
		metric = &sb.Function{Name: name, Args: []sb.SqlNode{arg}, Distinct: distinct}
		metricAlias = aggregation.Alias
		if metricAlias == "" {
			metricAlias = "__value"
		}
		if name == "MIN" || name == "MAX" {
			metricField = fields[aggregation.Property]
		}
	} else if params.Having != nil && params.Having.Field == "count(*)" {
		metric = &sb.Function{Name: "COUNT", Args: []sb.SqlNode{&sb.Star{}}}
		metricAlias = "__value"
	}
	if err := table.ValidateAggregateAlias(metricAlias, params.GroupBy); err != nil {
		return nil, err
	}
	if metric != nil {
		query.Columns(&sb.Alias{Expr: metric, Name: metricAlias})
	}
	if len(params.GroupBy) == 0 && params.Aggregation == nil && params.Having == nil {
		names := params.OutputFields
		if len(names) == 0 {
			for _, field := range resource.SchemaDefinition {
				names = append(names, field.Name)
			}
		}
		for _, name := range names {
			field := fields[name]
			if field == nil {
				return nil, interfaces.NewOutputFieldError(interfaces.OutputFieldUnknown, name)
			}
			expr := sourceColumn(name)
			if field.Type == interfaces.DataType_Binary {
				switch {
				case params.BinaryMode != nil && *params.BinaryMode == interfaces.BinaryModeContent:
				case params.BinaryMode != nil && *params.BinaryMode == interfaces.BinaryModeMetadata:
					expr = &sb.BinaryLength{Expr: expr, NativeType: field.OriginalType}
				default:
					expr = &sb.Literal{Value: nil}
				}
			}
			query.Columns(&sb.Alias{Expr: expr, Name: name})
		}
	}
	if len(query.ColumnsPart) == 0 {
		return nil, interfaces.NewOutputFieldError(interfaces.OutputFieldNoneQueryable, "")
	}
	if params.ActualFilterCond != nil {
		columns, err := table.ColumnMetadata(resource)
		if err != nil {
			return nil, err
		}
		predicate, err := c.ConvertFilterCondition(params.ActualFilterCond, resource.SchemaDefinition, columns)
		if err != nil {
			return nil, err
		}
		query.Where(predicate)
	}
	if having := params.Having; having != nil && metric != nil {
		expr := metric
		field := metricField
		if having.Field == "count(*)" {
			expr = &sb.Function{Name: "COUNT", Args: []sb.SqlNode{&sb.Star{}}}
			field = &interfaces.Property{Type: interfaces.DataType_Integer}
		}
		predicate, err := sqlHavingCondition(having, expr, field)
		if err != nil {
			return nil, err
		}
		query.Having(predicate)
	}
	for _, sort := range table.QuerySortFields(params, metricAlias) {
		expr := sourceColumn(sort.Field)
		if sort.Field == metricAlias && metricAlias != "" {
			expr = sqlColumnName(metricAlias)
		}
		if grouped := groupExpressions[sort.Field]; grouped != nil && sort.Field != metricAlias {
			expr = sqlColumnName(sort.Field)
		}
		nulls := sb.NullsLast
		if len(params.GroupBy) > 0 {
			// 分组查询与索引及 MySQL 保持一致；明细查询保留既有 NULL 排序。
			if sort.Direction != interfaces.DESC_DIRECTION {
				nulls = sb.NullsFirst
			}
		} else if sort.Direction == interfaces.DESC_DIRECTION {
			nulls = sb.NullsFirst
		}
		query.OrderBy(sb.Order{Expr: expr, Descending: sort.Direction == interfaces.DESC_DIRECTION, Nulls: nulls})
	}
	if params.CursorEncoded == "" {
		query.Offset(uint64(params.Paging.Offset))
	}
	query.Limit(uint64(params.Paging.Limit))
	return query, nil
}

func sqlHavingCondition(having *interfaces.HavingClause, expr sb.SqlNode, field *interfaces.Property) (sb.SqlNode, error) {
	if having.Field != "__value" && having.Field != "count(*)" {
		return nil, interfaces.NewConditionBuildError("HAVING field must be '__value' or 'count(*)'")
	}
	if field != nil {
		if err := filter_condition.ValidateTemporalPrecision(field.Type, having.Value); err != nil {
			return nil, err
		}
	}
	switch having.Operation {
	case "=", "==", "!=", "<>", ">", ">=", "<", "<=":
		if having.Value == nil {
			return nil, interfaces.NewConditionBuildError("HAVING comparison requires a value")
		}
		value, err := sqlConditionValue(field, having.Value)
		if err != nil {
			return nil, err
		}
		return sqlComparisonNode(expr, value, having.Operation)
	case "in", "not_in", "range", "out_range":
		var values []any
		switch value := having.Value.(type) {
		case []any:
			values = value
		case []string:
			for _, v := range value {
				values = append(values, v)
			}
		default:
			return nil, interfaces.NewConditionBuildError("HAVING operation requires an array")
		}
		if having.Operation == "in" || having.Operation == "not_in" {
			return sqlSetCondition(expr, field, values, having.Operation == "not_in")
		}
		return sqlRangeCondition(expr, field, values, having.Operation == "out_range")
	default:
		return nil, interfaces.NewConditionBuildError("unsupported HAVING operation")
	}
}

// sqlCalendarGroup 构造 PG 日历分桶。DATE 按源日历日期计算，周标签使用周一的日期。
func sqlCalendarGroup(expr sb.SqlNode, unit string, field *interfaces.Property) (sb.SqlNode, error) {
	format := ""
	switch unit {
	case interfaces.CALENDAR_UNIT_MINUTE:
		format = "YYYY-MM-DD HH24:MI"
	case interfaces.CALENDAR_UNIT_HOUR:
		format = "YYYY-MM-DD HH24"
	case interfaces.CALENDAR_UNIT_DAY:
		format = "YYYY-MM-DD"
	case interfaces.CALENDAR_UNIT_WEEK:
		format = "YYYY-MM-DD"
	case interfaces.CALENDAR_UNIT_MONTH:
		format = "YYYY-MM"
	case interfaces.CALENDAR_UNIT_QUARTER:
		format = `YYYY-"Q"Q`
	case interfaces.CALENDAR_UNIT_YEAR:
		format = "YYYY"
	default:
		return nil, interfaces.NewConditionBuildError("unsupported calendar interval")
	}
	if field != nil && field.Type == interfaces.DataType_Date && unit != interfaces.CALENDAR_UNIT_MINUTE && unit != interfaces.CALENDAR_UNIT_HOUR {
		expr = &sb.Cast{Expr: expr, Type: sb.CastTimestamp}
	}
	return &sb.Function{Name: "TO_CHAR", Args: []sb.SqlNode{&sb.Function{Name: "DATE_TRUNC", Args: []sb.SqlNode{&sb.Literal{Value: unit}, expr}}, &sb.Literal{Value: format}}}, nil
}

// scanQueryRows 按列解码结果，同时保留二进制内容。
func (c *PostgresqlConnector) scanQueryRows(rows *sql.Rows, columns []interfaces.ColumnInfo,
	options interfaces.QueryRowOptions) (*interfaces.ResourceDataQueryResult, error) {
	result := &interfaces.ResourceDataQueryResult{
		Columns: columns,
		Entries: make([]map[string]any, 0),
	}
	for rows.Next() {
		entry, err := c.ScanQueryRow(rows, columns, options)
		if err != nil {
			return nil, err
		}
		result.Entries = append(result.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate result rows: %w", c.ClassifyQueryError(err))
	}
	return result, nil
}

// ScanQueryRow 解码已定位的一行，保留 bytea、NUMERIC 精度和 PostgreSQL 的时间语义。
func (*PostgresqlConnector) ScanQueryRow(rows *sql.Rows, columns []interfaces.ColumnInfo,
	options interfaces.QueryRowOptions) (map[string]any, error) {
	values := make([]any, len(columns))
	destinations := make([]any, len(values))
	for i := range values {
		destinations[i] = &values[i]
	}
	if err := rows.Scan(destinations...); err != nil {
		return nil, fmt.Errorf("failed to scan result row: %w", err)
	}
	entry := make(map[string]any, len(columns))
	for _, i := range options.NormalColumns {
		column := columns[i]
		value, err := decodeColumnValue(values[i], column, false)
		if err != nil {
			return nil, fmt.Errorf("invalid PostgreSQL result for column %q: %w", column.Name, err)
		}
		entry[column.Name] = value
	}
	for _, i := range options.BinaryColumns {
		column := columns[i]
		value, err := decodeBinaryValue(values[i], column, options.PreserveBinaryContent)
		if err != nil {
			return nil, fmt.Errorf("invalid PostgreSQL binary result for column %q: %w", column.Name, err)
		}
		entry[column.Name] = value
	}
	for _, i := range options.TemporalColumns {
		column := columns[i]
		value, err := decodeTemporalValue(values[i], column, time.Local, options.RawSQL)
		if err != nil {
			return nil, err
		}
		entry[column.Name] = value
	}
	return entry, nil
}

// ClassifyQueryError 按 SQLSTATE 归类查询错误，并保留原始驱动错误供诊断。
func (*PostgresqlConnector) ClassifyQueryError(err error) error {
	var driverErr *pq.Error
	if errors.As(err, &driverErr) {
		switch string(driverErr.Code) {
		case "42P01": // undefined_table
			return interfaces.NewSourceRelationNotFoundError(err)
		case "42703":
			return interfaces.NewDriverUnknownColumnError(interfaces.PostgresUnknownColumn(driverErr.Message), err)
		case "22007": // invalid_datetime_format
			failure := interfaces.NewTemporalFormatError(9)
			failure.Cause = err
			return failure
		case "42601", "42701", "42702", "42803", "42804", "42846", "42883", "42P10", "42P18",
			"22023", "2201B", "22P02", "22003", "22008", "22012", "22018", "22021":
			return interfaces.NewSourceQueryInvalidParameterError(interfaces.SourceQueryInvalidParameterInvalidQuery, err)
		}
	}
	return err
}

// OpenSQLBuilder 在执行时生成 PG SQL 和参数；Rows 成功后交由查询会话或调用方关闭。
func (c *PostgresqlConnector) OpenSQLBuilder(ctx context.Context, query *sb.SelectBuilder) (*sql.Rows, []interfaces.ColumnInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	statement, err := readResultStatement(query)
	if err != nil {
		return nil, nil, err
	}
	if err := c.Connect(ctx); err != nil {
		return nil, nil, fmt.Errorf("failed to connect for SQL builder query: %w", c.ClassifyQueryError(err))
	}
	rows, err := c.db.QueryContext(ctx, statement.Text, statement.Args...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to execute SQL builder query: %w", c.ClassifyQueryError(err))
	}
	transferred := false
	defer func() {
		if !transferred {
			_ = rows.Close()
		}
	}()
	columns, err := table.DescribeSQLRows(rows, c)
	if err != nil {
		return nil, nil, err
	}
	transferred = true
	return rows, columns, nil
}

func projectionExpression(projection sb.SqlNode) (sb.SqlNode, string) {
	switch expr := projection.(type) {
	case *sb.Alias:
		return expr.Expr, expr.Name
	case *sb.Column:
		return expr, expr.Name
	default:
		return expr, ""
	}
}

// projectionSource 在当前 SELECT 中定位列引用的来源。
func projectionSource(source sb.SqlNode, joins []sb.Join, qualifier string) sb.SqlNode {
	if qualifier == "" {
		if len(joins) > 0 {
			return nil
		}
		return source
	}
	switch node := source.(type) {
	case *sb.Table:
		name := node.Alias
		if name == "" {
			name = node.SourceName
		}
		if qualifier == name {
			return node
		}
	case *sb.Subquery:
		if qualifier == node.Alias {
			return node
		}
	case *sb.Union:
		if qualifier == node.Alias {
			return node
		}
	case *sb.JoinedTable:
		if match := projectionSource(node.From, node.Joins, qualifier); match != nil {
			return match
		}
	}
	for _, join := range joins {
		if match := projectionSource(join.Source, nil, qualifier); match != nil {
			return match
		}
	}
	return nil
}

// isSessionTimestampColumn 沿子查询的直接列投影追溯到物理源列。
func isSessionTimestampColumn(query *sb.SelectBuilder, column *sb.Column) bool {
	switch source := projectionSource(query.FromPart, query.JoinsPart, column.Qualifier).(type) {
	case *sb.Table:
		return isSessionTimestamp(source.ColumnOriginalTypes[column.Name])
	case *sb.Subquery:
		inner := passthroughColumn(source.Query, column.Name)
		return inner != nil && isSessionTimestampColumn(source.Query, inner)
	case *sb.Union:
		return isSessionTimestampUnionColumn(source, column.Name)
	default:
		return false
	}
}

// isSessionTimestampUnionColumn 按集合结果的位置核对各分支的直接源列。
func isSessionTimestampUnionColumn(union *sb.Union, outputName string) bool {
	left, right := resultProjections(union.Left), resultProjections(union.Right)
	if len(left) != len(right) {
		return false
	}
	for i, projection := range left {
		expr, name := projectionExpression(projection)
		if name != outputName {
			continue
		}
		leftColumn, leftDirect := expr.(*sb.Column)
		rightExpr, _ := projectionExpression(right[i])
		rightColumn, rightDirect := rightExpr.(*sb.Column)
		return leftDirect && rightDirect &&
			isSessionTimestampColumn(union.Left, leftColumn) &&
			isSessionTimestampColumn(union.Right, rightColumn)
	}
	return false
}

// resultProjections 展开子查询或集合包装的星号，集合列名取自左分支。
func resultProjections(query *sb.SelectBuilder) []sb.SqlNode {
	if query == nil {
		return nil
	}
	columns := query.ColumnsPart
	if len(columns) != 1 {
		return columns
	}
	star, ok := columns[0].(*sb.Star)
	if !ok {
		return columns
	}
	var inner *sb.SelectBuilder
	var alias string
	switch source := projectionSource(query.FromPart, query.JoinsPart, star.Qualifier).(type) {
	case *sb.Subquery:
		inner, alias = source.Query, source.Alias
	case *sb.Union:
		inner, alias = source.Left, source.Alias
	default:
		return columns
	}
	projections := resultProjections(inner)
	if len(projections) == 0 {
		return columns
	}
	expanded := make([]sb.SqlNode, 0, len(projections))
	names := make(map[string]bool, len(projections))
	for _, projection := range projections {
		_, name := projectionExpression(projection)
		if name == "" || names[name] {
			return columns
		}
		names[name] = true
		expanded = append(expanded, &sb.Column{Qualifier: alias, Name: name})
	}
	return expanded
}

func passthroughColumn(query *sb.SelectBuilder, outputName string) *sb.Column {
	if query == nil {
		return nil
	}
	var column *sb.Column
	for _, projection := range resultProjections(query) {
		if star, ok := projection.(*sb.Star); ok {
			// 视图内部的整层星号投影沿用来源列名。
			if len(query.ColumnsPart) == 1 {
				return &sb.Column{Qualifier: star.Qualifier, Name: outputName}
			}
			return nil
		}
		expr, name := projectionExpression(projection)
		if name != outputName {
			continue
		}
		direct, ok := expr.(*sb.Column)
		if !ok || column != nil {
			return nil
		}
		column = direct
	}
	return column
}

// readResultStatement 让 PostgreSQL 按会话时区解释直接投影的无时区时间戳。
func readResultStatement(query *sb.SelectBuilder) (table.SQLStatement, error) {
	if query == nil {
		return readStatement(query)
	}
	columns := resultProjections(query)
	timestamps := make(map[int]string)
	for i, projection := range columns {
		expr, name := projectionExpression(projection)
		column, ok := expr.(*sb.Column)
		if !ok || name == "" {
			continue
		}
		if isSessionTimestampColumn(query, column) {
			timestamps[i] = name
		}
	}
	if len(timestamps) == 0 {
		return readStatement(query)
	}

	projected := *query
	projected.ColumnsPart = columns
	if canCastProjection(&projected, timestamps) {
		projected.ColumnsPart = slices.Clone(columns)
	} else {
		const alias = "_vega_source"
		projected = *sb.Select().FromSelect(query, alias)
		names := make(map[string]bool, len(columns))
		for _, projection := range columns {
			_, name := projectionExpression(projection)
			if name == "" || names[name] {
				// 保留原投影，由 DescribeSQLRows 提示重复列需要显式别名。
				return readStatement(query)
			}
			names[name] = true
			projected.Columns(&sb.Column{Qualifier: alias, Name: name})
		}
	}
	for i, name := range timestamps {
		expr, _ := projectionExpression(projected.ColumnsPart[i])
		projected.ColumnsPart[i] = &sb.Alias{Expr: &sb.Cast{Expr: expr, Type: sb.CastTimestampTZ}, Name: name}
	}
	return readStatement(&projected)
}

// canCastProjection 判断转换是否会改变原查询的去重、分组或排序。
func canCastProjection(query *sb.SelectBuilder, timestamps map[int]string) bool {
	if query.DistinctPart {
		return false
	}
	if len(query.GroupByPart) == 0 && len(query.OrderByPart) == 0 {
		return true
	}
	for _, projection := range query.ColumnsPart {
		if _, star := projection.(*sb.Star); star {
			// 未展开的星号无法确定投影序号对应的列。
			return false
		}
	}
	for i, name := range timestamps {
		position := i + 1
		for _, order := range query.OrderByPart {
			positionMatches := order.Position <= math.MaxInt && int(order.Position) == position
			if positionMatches || referencesOutputName(order.Expr, name) {
				return false
			}
		}
		expr, _ := projectionExpression(query.ColumnsPart[i])
		sourceColumn := expr.(*sb.Column)
		for _, group := range query.GroupByPart {
			// GROUP BY 的同名输入列优先于输出别名。
			if groupPosition(group) == position || sourceColumn.Name != name && referencesOutputName(group, name) {
				return false
			}
		}
	}
	return true
}

func referencesOutputName(expr sb.SqlNode, name string) bool {
	column, ok := expr.(*sb.Column)
	return ok && column.Qualifier == "" && column.Name == name
}

func groupPosition(expr sb.SqlNode) int {
	literal, ok := expr.(*sb.Literal)
	if !ok || literal == nil {
		return 0
	}
	value, ok := literal.Value.(json.Number)
	if !ok {
		return 0
	}
	position, err := strconv.Atoi(string(value))
	if err != nil {
		return 0
	}
	return position
}

// OpenTableRead 以结构化查询的字段转换规则打开流式读取会话。
func (c *PostgresqlConnector) OpenTableRead(ctx context.Context, resource *interfaces.Resource,
	params *interfaces.ResourceDataQueryParams) (interfaces.QueryPageSession, error) {

	query, err := c.buildSelectBuilder(resource, params)
	if err != nil {
		return nil, err
	}
	query.LimitPart = nil
	var count *sb.SelectBuilder
	if params.NeedTotal {
		count = table.StructuredCountQuery(query)
	}
	return c.openReadSession(ctx, query, count, resource, params, 0)
}

// OpenSQLRead 为已通过只读策略校验的 Builder 查询打开流式读取会话。
func (c *PostgresqlConnector) OpenSQLRead(ctx context.Context, query, count *sb.SelectBuilder, timeout time.Duration) (interfaces.QueryPageSession, error) {
	return c.openReadSession(ctx, query, count, nil, nil, timeout)
}

func (c *PostgresqlConnector) openReadSession(ctx context.Context, query, count *sb.SelectBuilder,
	resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams, timeout time.Duration) (interfaces.QueryPageSession, error) {
	statement, err := readResultStatement(query)
	if err != nil {
		return nil, err
	}
	var countStatement *table.SQLStatement
	if count != nil {
		rendered, err := readStatement(count)
		if err != nil {
			return nil, err
		}
		countStatement = &rendered
	}
	session, err := table.OpenReadSession(ctx, c, statement, countStatement, resource, params, nil, timeout)
	return session, c.ClassifyQueryError(err)
}

func readStatement(query *sb.SelectBuilder) (table.SQLStatement, error) {
	text, args, err := ToSql(query)
	if err != nil {
		var failure *interfaces.ConditionBuildError
		if errors.As(err, &failure) {
			return table.SQLStatement{}, err
		}
		failure = interfaces.NewConditionBuildError("SQL expression is not supported by PostgreSQL")
		failure.Cause = err
		return table.SQLStatement{}, failure
	}
	return table.SQLStatement{Text: text, Args: args}, nil
}

// ExecuteSQLBuilder 消费一次 Builder 结果，保留 bytea 原始字节和 NUMERIC 文本精度。
// TotalCount 为本次返回行数；独立 COUNT 和 API 分页由查询服务负责。
func (c *PostgresqlConnector) ExecuteSQLBuilder(ctx context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
	rows, columns, err := c.OpenSQLBuilder(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	options := table.PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{RawSQL: true}, nil)
	result, err := c.scanQueryRows(rows, columns, options)
	if err != nil {
		return nil, err
	}
	total := int64(len(result.Entries))
	result.TotalCount = &total
	return result, nil
}
