// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package mariadb

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"

	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/connector/local/table"
	fc "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/filter_condition"
)

// projectionSQLToken 区分列限定名和 SQL 字面量中的同名文本。
var projectionSQLToken = regexp.MustCompile("'(?:''|[^'])*'|`(?:``|[^`])*`[.]?")

// sqlBuffer 只按写入顺序拼接节点及参数，并保留第一个错误。
type sqlBuffer struct {
	text strings.Builder
	args []any
	err  error
}

type parameterizedProjection struct {
	position int
	text     string
	args     []any
}

// decodeColumnValue 使用结构化投影识别原生向量。驱动将向量和普通二进制列都报告为 VARBINARY。
func decodeColumnValue(value any, field *interfaces.Property, preserveBytes bool) (any, error) {
	if field != nil && value != nil {
		if dimension := nativeVectorDimension(field.OriginalType); dimension > 0 {
			return decodeVectorValue(value, dimension)
		}
	}
	if raw, ok := value.([]byte); ok && !preserveBytes {
		return string(raw), nil
	}
	return value, nil
}

func decodeVectorValue(value any, dimension int) (any, error) {
	const elementSize = 4
	var raw []byte
	switch value := value.(type) {
	case []byte:
		raw = value
	case string:
		raw = []byte(value)
	default:
		return nil, fmt.Errorf("unexpected driver value type %T for VECTOR", value)
	}
	if len(raw)%elementSize != 0 || len(raw)/elementSize != dimension {
		return nil, fmt.Errorf("VECTOR(%d) returned %d bytes", dimension, len(raw))
	}
	elements := make([]float32, dimension)
	for i := range elements {
		bits := binary.LittleEndian.Uint32(raw[i*elementSize:])
		element := math.Float32frombits(bits)
		if math.IsNaN(float64(element)) || math.IsInf(float64(element), 0) {
			return nil, fmt.Errorf("VECTOR element %d is not finite", i)
		}
		elements[i] = element
	}
	return elements, nil
}

// decodeTemporalValue 将驱动按会话时区解析的日期时间换到 Vega 服务时区。
func decodeTemporalValue(value any, column interfaces.ColumnInfo) (any, error) {
	if column.Type == interfaces.DataType_Date {
		if native, ok := value.(time.Time); ok {
			return native.Format(time.DateOnly), nil
		}
		return decodeColumnValue(value, nil, false)
	}
	if value == nil || column.Type != interfaces.DataType_Datetime && column.Type != interfaces.DataType_Timestamp {
		return decodeColumnValue(value, nil, false)
	}
	native, ok := value.(time.Time)
	if !ok {
		return nil, fmt.Errorf("unable to format date-time result column %q", column.Name)
	}
	// MySQL 零日期由驱动返回 Go 零值，保留原有表示。
	if native.IsZero() {
		return common.MillisTime{Time: native}, nil
	}
	native = native.Local()
	if err := common.ValidateCalendarInstantYears(native); err != nil {
		return nil, err
	}
	return common.MillisTime{Time: native}, nil
}

// scanQueryRows 按查询投影解码行。总数由调用方按接口契约设置。
func (c *MariaDBConnector) scanQueryRows(rows *sql.Rows, columns []interfaces.ColumnInfo,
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

// ScanQueryRow 解码已定位的一行，按查询类型保留二进制内容。
func (*MariaDBConnector) ScanQueryRow(rows *sql.Rows, columns []interfaces.ColumnInfo,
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
		value, err := decodeColumnValue(values[i], options.Fields[column.Name], false)
		if err != nil {
			return nil, fmt.Errorf("invalid MariaDB result for column %q: %w", column.Name, err)
		}
		entry[column.Name] = value
	}
	for _, i := range options.BinaryColumns {
		column := columns[i]
		value, err := decodeColumnValue(values[i], options.Fields[column.Name], options.PreserveBinaryContent)
		if err != nil {
			return nil, fmt.Errorf("invalid MariaDB binary result for column %q: %w", column.Name, err)
		}
		entry[column.Name] = value
	}
	for _, i := range options.TemporalColumns {
		column := columns[i]
		value, err := decodeTemporalValue(values[i], column)
		if err != nil {
			return nil, err
		}
		entry[column.Name] = value
	}
	return entry, nil
}

// ClassifyQueryError 按源端错误码区分查询输入错误，并保留原始驱动错误供诊断。
func (*MariaDBConnector) ClassifyQueryError(err error) error {
	var driverErr *mysql.MySQLError
	if errors.As(err, &driverErr) {
		switch driverErr.Number {
		case 1146: // ER_NO_SUCH_TABLE
			return interfaces.NewSourceRelationNotFoundError(err)
		case 1054: // ER_BAD_FIELD_ERROR
			return interfaces.NewDriverUnknownColumnError(interfaces.MySQLUnknownColumn(driverErr.Message), err)
		case 1299: // ER_WARN_INVALID_TIMESTAMP
			failure := interfaces.NewTemporalFormatError(9)
			failure.Cause = err
			return failure
		case 1052, 1055, 1056, 1060, 1064, 1111, 1140, 1210, 1221,
			1222, 1241, 1271, 1473, 1582, 1583, 1584, 3028, 3029, 3065:
			// 歧义/重复列、语法、分组、集合列数/嵌套/字符排序规则、函数参数和排序错误；不将连接或资源失效归为输入错误。
			return interfaces.NewSourceQueryInvalidParameterError(interfaces.SourceQueryInvalidParameterInvalidQuery, err)
		}
	}
	return err
}

// ExecuteQuery 为 MariaDB/MySQL 使用公共 Builder，复用既有结果扫描和归一化。
func (c *MariaDBConnector) ExecuteQuery(ctx context.Context, resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*interfaces.ResourceDataQueryResult, error) {
	query, err := c.buildSelectBuilder(resource, params)
	if err != nil {
		return nil, err
	}
	rows, columns, err := c.OpenSQLBuilder(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	options := table.PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{
		Fields:     table.StructuredResultFields(resource, params),
		BinaryMode: params.BinaryMode,
	}, table.QueryBinaryContentColumns(resource, params))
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
		args, err = sqlBuilderArguments(args)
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
func (c *MariaDBConnector) buildSelectBuilder(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) (*sb.SelectBuilder, error) {
	if params.Paging.Offset < 0 || params.Paging.Limit < 0 {
		return nil, interfaces.NewConditionBuildError("paging offset and limit must not be negative")
	}
	fields := make(map[string]*interfaces.Property, len(resource.SchemaDefinition))
	for _, field := range resource.SchemaDefinition {
		fields[field.Name] = field
	}
	sourceColumn := func(name string) sb.SqlNode {
		if field := fields[name]; field != nil {
			return sqlResourceColumn(field)
		}
		return sqlColumnName(name)
	}
	query := sb.Select().From(&sb.Table{ResourceID: resource.ID, SourceIdentifier: resource.SourceIdentifier})
	groupExpressions := make(map[string]sb.SqlNode, len(params.GroupBy))
	for _, group := range params.GroupBy {
		expr := sourceColumn(group.Property)
		if group.CalendarInterval != "" {
			var err error
			expr, err = sqlCalendarGroup(expr, group.CalendarInterval)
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
		expr := sqlColumnName(metricAlias)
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
			expr = grouped
		}
		query.OrderBy(sb.Order{Expr: expr, Descending: sort.Direction == interfaces.DESC_DIRECTION})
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
		if err := fc.ValidateTemporalPrecision(field.Type, having.Value); err != nil {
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

func sqlCalendarGroup(expr sb.SqlNode, unit string) (sb.SqlNode, error) {
	format := ""
	switch unit {
	case interfaces.CALENDAR_UNIT_MINUTE:
		format = "%Y-%m-%d %H:%i"
	case interfaces.CALENDAR_UNIT_HOUR:
		format = "%Y-%m-%d %H"
	case interfaces.CALENDAR_UNIT_DAY:
		format = "%Y-%m-%d"
	case interfaces.CALENDAR_UNIT_WEEK:
		weekday := &sb.Function{Name: "WEEKDAY", Args: []sb.SqlNode{expr}}
		monday := &sb.Function{Name: "SUBDATE", Args: []sb.SqlNode{expr, weekday}}
		return sqlDateFormat(monday, "%Y-%m-%d"), nil
	case interfaces.CALENDAR_UNIT_MONTH:
		format = "%Y-%m"
	case interfaces.CALENDAR_UNIT_YEAR:
		format = "%Y"
	case interfaces.CALENDAR_UNIT_QUARTER:
		return &sb.Function{Name: "CONCAT", Args: []sb.SqlNode{&sb.Function{Name: "YEAR", Args: []sb.SqlNode{expr}}, &sb.Literal{Value: "-Q"}, &sb.Function{Name: "QUARTER", Args: []sb.SqlNode{expr}}}}, nil
	default:
		return nil, interfaces.NewConditionBuildError("unsupported calendar interval")
	}
	return sqlDateFormat(expr, format), nil
}

// ExecuteSQLBuilder 执行已完成资源授权和来源解析的查询，在执行时生成 SQL 和参数。
// TotalCount 是本次返回行数，API 分页和会话由调用层负责。
// SQL 服务统一消费 Builder 入口，由连接器生成源端 SQL 和参数。
func (c *MariaDBConnector) ExecuteSQLBuilder(ctx context.Context, query *sb.SelectBuilder) (*interfaces.ResourceDataQueryResult, error) {
	rows, columns, err := c.OpenSQLBuilder(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	options := table.PrepareQueryRowOptions(columns, nil, interfaces.QueryRowOptions{RawSQL: true}, nil)
	result, err := c.scanQueryRows(rows, columns, options)
	if err != nil {
		return nil, fmt.Errorf("failed to scan SQL builder query rows: %w", c.ClassifyQueryError(err))
	}
	result.TotalCount = new(int64(len(result.Entries)))
	return result, nil
}

// OpenSQLBuilder 只执行一次 SQL，不提前扫描结果；成功后 Rows 的所有权交给调用方。
func (c *MariaDBConnector) OpenSQLBuilder(ctx context.Context, query *sb.SelectBuilder) (*sql.Rows, []interfaces.ColumnInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	statement, err := readStatement(query)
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

// OpenTableRead 以结构化查询的字段转换规则打开流式读取会话。
func (c *MariaDBConnector) OpenTableRead(ctx context.Context, resource *interfaces.Resource,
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
func (c *MariaDBConnector) OpenSQLRead(ctx context.Context, query, count *sb.SelectBuilder, timeout time.Duration) (interfaces.QueryPageSession, error) {
	return c.openReadSession(ctx, query, count, nil, nil, timeout)
}

func (c *MariaDBConnector) openReadSession(ctx context.Context, query, count *sb.SelectBuilder,
	resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams, timeout time.Duration) (interfaces.QueryPageSession, error) {

	statement, err := readStatement(query)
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
		failure = interfaces.NewConditionBuildError("SQL expression is not supported by MySQL")
		failure.Cause = err
		return table.SQLStatement{}, failure
	}
	args, err = sqlBuilderArguments(args)
	if err != nil {
		return table.SQLStatement{}, err
	}
	return table.SQLStatement{Text: text, Args: args}, nil
}

// render 直接分派具体节点；空指针与未知节点均返回错误。
func render(node sb.SqlNode) (string, []any, error) {
	switch n := node.(type) {
	case *sb.SelectBuilder:
		if n != nil {
			return ToSql(n)
		}
	case *sb.Table:
		if n != nil {
			return tableSql(*n)
		}
	case *sb.Subquery:
		if n != nil {
			return subquerySql(*n)
		}
	case *sb.Union:
		if n != nil {
			return unionSql(*n)
		}
	case *sb.Join:
		if n != nil {
			return joinSql(*n)
		}
	case *sb.JoinedTable:
		if n != nil {
			return joinedTableSql(*n)
		}
	case *sb.Order:
		if n != nil {
			return orderSql(*n)
		}
	case *sb.Column:
		if n != nil {
			return columnSql(*n)
		}
	case *sb.Literal:
		if n != nil {
			return literalSQL(n.Value)
		}
	case *sb.TemporalLiteral:
		if n != nil {
			return temporalLiteralSQL(n)
		}
	case *sb.Param:
		if n != nil {
			if number, ok := n.Value.(json.Number); ok {
				return numericLiteralSQL(number)
			}
			return "?", []any{n.Value}, nil
		}
	case *sb.Star:
		if n != nil {
			return starSql(*n)
		}
	case *sb.Alias:
		if n != nil {
			return aliasSql(*n)
		}
	case *sb.Eq:
		if n != nil {
			return binarySql(n.Left, "=", n.Right)
		}
	case *sb.NotEq:
		if n != nil {
			return binarySql(n.Left, "<>", n.Right)
		}
	case *sb.Gt:
		if n != nil {
			return binarySql(n.Left, ">", n.Right)
		}
	case *sb.GtOrEq:
		if n != nil {
			return binarySql(n.Left, ">=", n.Right)
		}
	case *sb.Lt:
		if n != nil {
			return binarySql(n.Left, "<", n.Right)
		}
	case *sb.LtOrEq:
		if n != nil {
			return binarySql(n.Left, "<=", n.Right)
		}
	case *sb.And:
		if n != nil {
			return conditionsSql(*n, " AND ", "(1=1)")
		}
	case *sb.Or:
		if n != nil {
			return conditionsSql(*n, " OR ", "(1=0)")
		}
	case *sb.Not:
		if n != nil {
			return notSql(*n)
		}
	case *sb.IsNull:
		if n != nil {
			return isNullSql(*n)
		}
	case *sb.In:
		if n != nil {
			return inSql(*n)
		}
	case *sb.Between:
		if n != nil {
			return betweenSql(*n)
		}
	case *sb.Like:
		if n != nil {
			return likeSql(*n)
		}
	case *sb.Regex:
		if n != nil {
			return binarySql(n.Expr, "REGEXP", n.Pattern)
		}
	case *sb.Interval:
		if n != nil {
			if !calendarUnit(string(n.Unit)) {
				return "", nil, fmt.Errorf("invalid calendar interval unit")
			}
			b := sqlBuffer{}
			b.writeString("INTERVAL ")
			b.writePart(n.Value)
			b.writeString(" " + strings.ToUpper(string(n.Unit)))
			return b.result()
		}
	case *sb.Contains:
		if n != nil {
			return containsSql(*n)
		}
	case *sb.Arithmetic:
		if n != nil {
			return arithmeticSql(*n)
		}
	case *sb.Unary:
		if n != nil {
			return unarySql(*n)
		}
	case *sb.Function:
		if n != nil {
			return functionSql(*n)
		}
	case *sb.BinaryLength:
		if n != nil {
			return functionSql(sb.Function{Name: "OCTET_LENGTH", Args: []sb.SqlNode{n.Expr}})
		}
	case *sb.Case:
		if n != nil {
			return caseSql(*n)
		}
	case *sb.Cast:
		if n != nil {
			return castSql(*n)
		}
	}
	return "", nil, fmt.Errorf("query node is nil or unsupported")
}

// ToSql 根据结构化查询生成 MySQL SQL 和按出现顺序排列的参数，不执行请求。
func ToSql(q *sb.SelectBuilder) (string, []any, error) {
	if q == nil || len(q.ColumnsPart) == 0 {
		return "", nil, fmt.Errorf("SELECT requires a projection")
	}
	if q.FromPart == nil && len(q.JoinsPart) != 0 {
		return "", nil, fmt.Errorf("JOIN requires a FROM source")
	}
	b := sqlBuffer{}
	b.writeString("SELECT ")
	if q.DistinctPart {
		b.writeString("DISTINCT ")
	}
	b.writeParts(q.ColumnsPart, ", ")
	if q.FromPart != nil {
		b.writeString(" FROM ")
		b.writePart(q.FromPart)
	}
	for _, join := range q.JoinsPart {
		b.writeByte(' ')
		b.writePart(&join)
	}
	if len(q.WherePart) != 0 {
		b.writeString(" WHERE ")
		b.writeParts(q.WherePart, " AND ")
	}
	var qualifier string
	var projections []parameterizedProjection
	if b.err == nil && (len(q.GroupByPart) > 0 || q.DistinctPart && len(q.OrderByPart) > 0) {
		qualifier = singleSourceQualifier(q)
		projections = collectParameterizedProjections(q.ColumnsPart, qualifier)
	}
	if len(q.GroupByPart) != 0 {
		b.writeString(" GROUP BY ")
		for i, group := range q.GroupByPart {
			if i > 0 {
				b.writeString(", ")
			}
			if position := parameterizedProjectionPosition(projections, group, qualifier); position > 0 {
				b.writeString(strconv.Itoa(position))
				continue
			}
			// 整数字面量保留位置语义，范围及聚合合法性由源端判断。
			if param, ok := group.(*sb.Literal); ok && param != nil {
				if number, ok := param.Value.(json.Number); ok && len(number) > 0 && strings.IndexFunc(string(number), func(r rune) bool { return r < '0' || r > '9' }) == -1 {
					b.writeString(string(number))
					continue
				}
			}
			b.writeSortGroupExpression(group)
		}
	}
	if len(q.HavingPart) != 0 {
		b.writeString(" HAVING ")
		b.writeParts(q.HavingPart, " AND ")
	}
	if len(q.OrderByPart) != 0 {
		b.writeString(" ORDER BY ")
		for i, order := range q.OrderByPart {
			if i != 0 {
				b.writeString(", ")
			}
			if order.Position == 0 && order.Nulls == sb.NullsDefault {
				if position := parameterizedProjectionPosition(projections, order.Expr, qualifier); position > 0 {
					order.Expr = nil
					order.Position = uint64(position)
				}
			}
			b.writePart(&order)
		}
	}
	if q.LimitPart != nil {
		b.writeString(" LIMIT " + strconv.FormatUint(*q.LimitPart, 10))
	} else if q.OffsetPart != 0 {
		// MySQL 的 OFFSET 必须与 LIMIT 同时出现。
		b.writeString(" LIMIT 18446744073709551615")
	}
	if q.OffsetPart != 0 {
		b.writeString(" OFFSET " + strconv.FormatUint(q.OffsetPart, 10))
	}
	return b.result()
}

// collectParameterizedProjections 记录带参数的投影，供分组和排序引用同一个表达式。
func collectParameterizedProjections(columns []sb.SqlNode, qualifier string) []parameterizedProjection {
	var projections []parameterizedProjection
	for i, expr := range columns {
		if _, star := expr.(*sb.Star); star {
			// 未展开的星号无法确定实际投影位置。
			return nil
		}
		if alias, ok := expr.(*sb.Alias); ok {
			expr = alias.Expr
		}
		text, args, err := render(expr)
		if err == nil && len(args) > 0 {
			projections = append(projections, parameterizedProjection{
				position: i + 1,
				text:     projectionComparisonSQL(text, qualifier),
				args:     args,
			})
		}
	}
	return projections
}

func parameterizedProjectionPosition(projections []parameterizedProjection, expr sb.SqlNode, qualifier string) int {
	if len(projections) == 0 || expr == nil {
		return 0
	}
	text, args, err := render(expr)
	if err != nil || len(args) == 0 {
		return 0
	}
	text = projectionComparisonSQL(text, qualifier)
	for _, projection := range projections {
		if text == projection.text && reflect.DeepEqual(args, projection.args) {
			return projection.position
		}
	}
	return 0
}

// singleSourceQualifier 只在当前 SELECT 有唯一来源时为投影匹配提供表限定名。
func singleSourceQualifier(query *sb.SelectBuilder) string {
	if len(query.JoinsPart) > 0 {
		return ""
	}
	var name string
	switch source := query.FromPart.(type) {
	case *sb.Table:
		name = source.Alias
		if name == "" {
			name = source.SourceName
		}
	case *sb.Subquery:
		name = source.Alias
	case *sb.Union:
		name = source.Alias
	}
	quoted, err := quoteIdentifier(name)
	if err != nil {
		return ""
	}
	return quoted + "."
}

func projectionComparisonSQL(text, qualifier string) string {
	if qualifier == "" || !strings.Contains(text, qualifier) {
		return text
	}
	return projectionSQLToken.ReplaceAllStringFunc(text, func(token string) string {
		if token == qualifier {
			return ""
		}
		return token
	})
}

func tableSql(t sb.Table) (string, []any, error) {
	text := t.SourceIdentifier
	if t.Alias != "" {
		alias, err := quoteIdentifier(t.Alias)
		if err != nil {
			return "", nil, err
		}
		text += " AS " + alias
	}
	return text, nil, nil
}

func subquerySql(s sb.Subquery) (string, []any, error) {
	if s.Query == nil {
		return "", nil, fmt.Errorf("subquery is nil")
	}
	alias, err := quoteIdentifier(s.Alias)
	if err != nil {
		return "", nil, err
	}
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(s.Query)
	b.writeString(") AS " + alias)
	return b.result()
}

// unionSql 保留集合运算的分支边界；整体排序与分页由外层 SELECT 表达。
func unionSql(union sb.Union) (string, []any, error) {
	if union.Left == nil || union.Right == nil {
		return "", nil, fmt.Errorf("UNION requires two queries")
	}
	alias, err := quoteIdentifier(union.Alias)
	if err != nil {
		return "", nil, err
	}
	b := sqlBuffer{}
	b.writeByte('(')
	b.writeUnionBody(&union)
	b.writeString(") AS " + alias)
	return b.result()
}

// writeUnionBody 展开无额外子句的左结合包装，不改变右分支或局部查询边界。
func (b *sqlBuffer) writeUnionBody(union *sb.Union) {
	if b.err != nil {
		return
	}
	if union == nil || union.Left == nil || union.Right == nil {
		b.err = fmt.Errorf("UNION requires two queries")
		return
	}
	if _, err := quoteIdentifier(union.Alias); err != nil {
		b.err = err
		return
	}
	if left := sb.UnionSource(union.Left); left != nil {
		b.writeUnionBody(left)
	} else {
		b.writePart(unionBranch(union.Left, "_union_left"))
	}
	b.writeString(" UNION ")
	if union.All {
		b.writeString("ALL ")
	}
	b.writePart(unionBranch(union.Right, "_union_right"))
}

// unionBranch 通过派生表限定分支自己的 ORDER BY、LIMIT 和 OFFSET。
func unionBranch(query *sb.SelectBuilder, alias string) *sb.SelectBuilder {
	if len(query.OrderByPart) > 0 || query.LimitPart != nil || query.OffsetPart != 0 {
		return sb.Select(&sb.Star{}).FromSelect(query, alias)
	}
	return query
}

func joinSql(j sb.Join) (string, []any, error) {
	var keyword string
	switch j.Kind {
	case sb.InnerJoin:
		keyword = "INNER JOIN"
	case sb.LeftJoin:
		keyword = "LEFT JOIN"
	case sb.RightJoin:
		keyword = "RIGHT JOIN"
	case sb.CrossJoin:
		keyword = "CROSS JOIN"
	default:
		return "", nil, fmt.Errorf("invalid JOIN kind")
	}
	if j.Kind == sb.CrossJoin && j.On != nil {
		return "", nil, fmt.Errorf("CROSS JOIN does not accept ON")
	}
	b := sqlBuffer{}
	b.writeString(keyword + " ")
	b.writePart(j.Source)
	if j.Kind != sb.CrossJoin {
		b.writeString(" ON ")
		b.writePart(j.On)
	}
	return b.result()
}

func joinedTableSql(j sb.JoinedTable) (string, []any, error) {
	b := sqlBuffer{}
	b.writeByte('(')
	b.writePart(j.From)
	for _, join := range j.Joins {
		b.writeByte(' ')
		b.writePart(&join)
	}
	b.writeByte(')')
	return b.result()
}

func orderSql(o sb.Order) (string, []any, error) {
	if o.Position != 0 {
		if o.Expr != nil || o.Nulls != sb.NullsDefault {
			return "", nil, fmt.Errorf("ORDER BY position conflicts with an expression or NULL ordering")
		}
		direction := " ASC"
		if o.Descending {
			direction = " DESC"
		}
		return strconv.FormatUint(o.Position, 10) + direction, nil, nil
	}
	if o.Nulls != sb.NullsDefault && o.Nulls != sb.NullsFirst && o.Nulls != sb.NullsLast {
		return "", nil, fmt.Errorf("invalid NULL ordering")
	}
	direction := " ASC"
	if o.Descending {
		direction = " DESC"
	}
	b := sqlBuffer{}
	// MySQL 自带 ASC NULLS FIRST、DESC NULLS LAST；仅相反规则需要额外排序键。
	if (o.Descending && o.Nulls == sb.NullsFirst) || (!o.Descending && o.Nulls == sb.NullsLast) {
		b.writeByte('(')
		b.writePart(o.Expr)
		b.writeString(" IS NULL)")
		if o.Nulls == sb.NullsFirst {
			b.writeString(" DESC, ")
		} else {
			b.writeString(" ASC, ")
		}
	}
	b.writeSortGroupExpression(o.Expr)
	b.writeString(direction)
	return b.result()
}

// writeSortGroupExpression 防止 MariaDB 将独立布尔字面量按整数位置序号解析。
func (b *sqlBuffer) writeSortGroupExpression(expr sb.SqlNode) {
	if literal, ok := expr.(*sb.Literal); ok && literal != nil {
		if _, boolean := literal.Value.(bool); boolean {
			b.writePart(&sb.Cast{Expr: literal, Type: sb.CastInteger})
			return
		}
	}
	b.writePart(expr)
}

func quoteIdentifier(name string) (string, error) {
	if name == "" || !utf8.ValidString(name) || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("identifier is empty or contains invalid characters")
	}
	return "`" + strings.ReplaceAll(name, "`", "``") + "`", nil
}

func (b *sqlBuffer) writePart(part sb.SqlNode) {
	if b.err != nil {
		return
	}
	text, args, err := render(part)
	if err != nil {
		b.err = err
		return
	}
	if text == "" {
		b.err = fmt.Errorf("query node generated empty SQL")
		return
	}
	b.writeString(text)
	b.args = append(b.args, args...)
}

func (b *sqlBuffer) writeParts(parts []sb.SqlNode, separator string) {
	for i, part := range parts {
		if i != 0 {
			b.writeString(separator)
		}
		b.writePart(part)
		if b.err != nil {
			return
		}
	}
}

func (b *sqlBuffer) result() (string, []any, error) {
	if b.err != nil {
		return "", nil, b.err
	}
	return b.text.String(), b.args, nil
}

// strings.Builder 的写入始终返回 nil 错误。
func (b *sqlBuffer) writeString(text string) {
	_, _ = b.text.WriteString(text)
}

func (b *sqlBuffer) writeByte(value byte) {
	_ = b.text.WriteByte(value)
}

// sqlBuilderArguments 保持 SQL 数字字面量的整数/浮点参数类型，小数由生成的 DECIMAL CAST 定型。
func sqlBuilderArguments(args []any) ([]any, error) {
	values := append([]any(nil), args...)
	for i, value := range values {
		number, ok := value.(json.Number)
		if !ok {
			continue
		}
		text := string(number)
		switch {
		case strings.ContainsAny(text, "eE"):
			n, err := strconv.ParseFloat(text, 64)
			if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
				return nil, interfaces.NewConditionBuildError("numeric literal is outside the supported source range")
			}
			values[i] = n
		case strings.Contains(text, "."):
			values[i] = text
		default:
			if n, err := strconv.ParseInt(text, 10, 64); err == nil {
				values[i] = n
			} else if n, err := strconv.ParseUint(text, 10, 64); err == nil {
				values[i] = n
			} else {
				values[i] = text
			}
		}
	}
	return values, nil
}
