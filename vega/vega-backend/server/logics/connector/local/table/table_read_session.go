// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package table

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/common"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

type SQLStatement struct {
	Text string
	Args []any
}

type tableSessionConnector interface {
	interfaces.TableConnector
	interfaces.TableReadSessionConnector
}

type tableReadSession struct {
	connector            tableSessionConnector
	tx                   *sql.Tx
	cancelTx             context.CancelFunc
	query                SQLStatement
	count                *SQLStatement
	timeout              time.Duration
	cancelRows           context.CancelFunc
	rows                 *sql.Rows
	columns              []interfaces.ColumnInfo
	total                *int64
	rowReady             bool
	eof                  bool
	closed               bool
	detailQuery          bool
	declaredProjection   bool
	scanOptions          interfaces.QueryRowOptions
	normalizeColumns     []int
	binaryContentColumns map[string]bool
}

// OpenReadSession 保存查询并开启可选读事务。结构化查询可以提供方言确定的完整投影。
// 未提供显式投影的结构化查询使用资源字段生成已知列。原生 SQL 可提供部分列的类型提示，其余列沿用驱动类型。
// 调用方提供事务和查询的执行上下文，并负责让其在需要跨页时保持有效。
func OpenReadSession(ctx context.Context, connector tableSessionConnector, query SQLStatement,
	count *SQLStatement, resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams,
	resultFields map[string]*interfaces.Property, timeout time.Duration) (interfaces.QueryPageSession, error) {

	if timeout <= 0 && params != nil {
		timeout = params.Timeout
	}
	session := &tableReadSession{
		connector: connector,
		query:     query,
		count:     count,
		timeout:   timeout,
		scanOptions: interfaces.QueryRowOptions{
			RawSQL: params == nil,
			Fields: resultFields,
		},
	}

	if connector.SupportsReadTransaction() {
		if err := session.beginReadTx(ctx); err != nil {
			return nil, fmt.Errorf("open read transaction: %w", err)
		}
	}

	if params != nil {
		session.detailQuery = isDetailQuery(params)
		session.declaredProjection = resultFields != nil
		if resultFields == nil {
			session.scanOptions.Fields = StructuredResultFields(resource, params)
		}
		if params.BinaryMode != nil {
			mode := *params.BinaryMode
			session.scanOptions.BinaryMode = &mode
			session.binaryContentColumns = QueryBinaryContentColumns(resource, params)
		}
	}
	return session, nil
}

func (s *tableReadSession) beginReadTx(ctx context.Context) error {
	var timer *time.Timer
	if s.timeout > 0 {
		// 计时仅覆盖连接和事务开启，事务本身可跨页使用。
		ctx, s.cancelTx = context.WithCancel(ctx)
		timer = time.AfterFunc(s.timeout, s.cancelTx)
	}
	tx, err := s.connector.BeginReadTx(ctx)
	timedOut := timer != nil && !timer.Stop()
	s.tx = tx
	if err != nil {
		return errors.Join(err, s.Close())
	}
	if timedOut {
		s.cancelTx()
		return errors.Join(context.DeadlineExceeded, s.Close())
	}
	return nil
}

// ExecuteSQLBuilder 对一次立即完成的 Builder 查询应用独立超时，覆盖查询和结果读取。
func ExecuteSQLBuilder(ctx context.Context, connector interfaces.TableConnector,
	query *sb.SelectBuilder, timeout time.Duration) (*interfaces.ResourceDataQueryResult, error) {

	if timeout <= 0 {
		return connector.ExecuteSQLBuilder(ctx, query)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := connector.ExecuteSQLBuilder(ctx, query)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *tableReadSession) ReadTotal(ctx context.Context) (*int64, error) {
	if s.closed {
		return nil, sql.ErrTxDone
	}
	if s.count == nil || s.total != nil {
		return s.total, nil
	}
	if s.rows != nil {
		return nil, errors.New("read total before reading table rows")
	}
	if s.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	row, err := s.connector.QueryRowContext(ctx, s.tx, s.count.Text, s.count.Args...)
	if err != nil {
		return nil, fmt.Errorf("failed to execute count query: %w", s.connector.ClassifyQueryError(err))
	}
	var total int64
	if err := row.Scan(&total); err != nil {
		return nil, fmt.Errorf("failed to scan total: %w", s.connector.ClassifyQueryError(err))
	}
	if err := ctx.Err(); s.timeout > 0 && err != nil {
		return nil, err
	}
	s.total = &total
	return s.total, nil
}

func (s *tableReadSession) ReadPage(ctx context.Context, limit int) (*interfaces.QueryPage, error) {
	if s.closed {
		return nil, sql.ErrTxDone
	}
	if limit <= 0 {
		return nil, errors.New("page limit must be positive")
	}
	readCtx := ctx
	if s.rows == nil {
		// 提前关闭和读页超时都可取消源端结果集。
		readCtx, s.cancelRows = context.WithCancel(ctx)
	}
	if s.timeout <= 0 {
		return s.readPage(readCtx, limit)
	}
	pageCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	stopTimeout := context.AfterFunc(pageCtx, s.cancelRows)
	page, err := s.readPage(readCtx, limit)
	stopTimeout()
	if err != nil {
		return nil, err
	}
	if err := pageCtx.Err(); err != nil {
		return nil, errors.Join(err, s.Close())
	}
	return page, nil
}

func (s *tableReadSession) readPage(ctx context.Context, limit int) (*interfaces.QueryPage, error) {
	if s.rows == nil {
		if err := s.openRows(ctx); err != nil {
			return nil, errors.Join(err, s.Close())
		}
	}

	page := &interfaces.QueryPage{
		Columns:    s.columns,
		TotalCount: s.total,
		Entries:    make([]map[string]any, 0, limit),
	}
	if s.eof {
		return page, nil
	}
	for s.rowReady || s.rows.Next() {
		if len(page.Entries) == limit {
			// 下一页再扫描已定位的行，本页只确认还有数据。
			s.rowReady = true
			page.HasMore = true
			return page, nil
		}
		s.rowReady = false
		row, err := s.connector.ScanQueryRow(s.rows, s.columns, s.scanOptions)
		if err != nil {
			return nil, s.connector.ClassifyQueryError(err)
		}
		for _, i := range s.normalizeColumns {
			column := s.columns[i]
			if value, ok := row[column.Name]; ok {
				row[column.Name] = normalizeTableValue(value, column.Type, s.scanOptions.BinaryMode != nil)
			}
		}
		page.Entries = append(page.Entries, row)
	}
	if err := s.rows.Err(); err != nil {
		return nil, s.connector.ClassifyQueryError(err)
	}
	s.eof = true
	return page, nil
}

func (s *tableReadSession) openRows(ctx context.Context) error {
	rows, err := s.connector.QueryContext(ctx, s.tx, s.query.Text, s.query.Args...) //nolint:rowserrcheck // ReadPage 检查迭代错误，Close 释放 Rows。
	if err != nil {
		return fmt.Errorf("failed to execute SQL builder query: %w", s.connector.ClassifyQueryError(err))
	}
	s.rows = rows
	sourceColumns, err := DescribeSQLRows(s.rows, s.connector)
	if err != nil {
		return err
	}
	s.columns = sourceColumns
	if len(s.scanOptions.Fields) > 0 {
		s.columns = slices.Clone(sourceColumns)
	}
	for i, column := range sourceColumns {
		field := s.scanOptions.Fields[column.Name]
		if field == nil && s.declaredProjection {
			return errors.New("unexpected structured projection column")
		}
		if field != nil {
			explicitProjection := s.scanOptions.RawSQL || s.declaredProjection
			textualTime := interfaces.DataType_IsString(column.Type) && interfaces.DataType_IsDate(field.Type)
			if explicitProjection && textualTime {
				ApplyResultField(&s.columns[i], field)
			} else {
				if field.Type != "" {
					s.columns[i].Type = field.Type
				}
				fillResultDatetimePrecision(&s.columns[i], field)
			}
			if s.detailQuery && (field.Type == interfaces.DataType_Json ||
				field.Type == interfaces.DataType_Binary && s.scanOptions.BinaryMode == nil) {
				s.normalizeColumns = append(s.normalizeColumns, i)
			}
		}
	}
	s.scanOptions = PrepareQueryRowOptions(s.columns, sourceColumns, s.scanOptions, s.binaryContentColumns)
	s.binaryContentColumns = nil
	return nil
}

func (s *tableReadSession) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.cancelTx != nil {
		defer s.cancelTx()
	}
	if s.cancelRows != nil {
		if s.eof {
			defer s.cancelRows()
		} else {
			// 先取消未读完的查询，避免驱动为了关闭结果集而继续读剩余行。
			s.cancelRows()
		}
	}
	var rowsErr error
	if s.rows != nil {
		rowsErr = s.rows.Close()
		s.rows = nil
	}
	if s.tx == nil {
		return rowsErr
	}
	txErr := s.tx.Rollback()
	s.tx = nil
	if errors.Is(txErr, sql.ErrTxDone) {
		txErr = nil
	}
	return errors.Join(rowsErr, txErr)
}

// DescribeSQLRows 返回源端类型、Vega 类型和驱动报告的精度，并检查列名是否唯一。
func DescribeSQLRows(rows *sql.Rows, connector interfaces.TableConnector) ([]interfaces.ColumnInfo, error) {
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("failed to read result column types: %w", err)
	}
	columns := make([]interfaces.ColumnInfo, len(types))
	names := make(map[string]bool, len(types))
	for i, column := range types {
		if names[column.Name()] {
			return nil, interfaces.NewConditionBuildError("query result contains duplicate column names; use explicit aliases")
		}
		names[column.Name()] = true
		nativeType := column.DatabaseTypeName()
		columns[i] = interfaces.ColumnInfo{
			Name:       column.Name(),
			Type:       connector.MapType(nativeType),
			NativeType: nativeType,
			WallClock:  connector.IsWallClockType(nativeType),
		}
		switch columns[i].Type {
		case interfaces.DataType_Decimal:
			precision, scale, ok := connector.DecimalSize(column)
			if ok && precision > 0 && precision <= math.MaxInt && scale >= math.MinInt && scale <= math.MaxInt {
				columns[i].NumPrecision, columns[i].NumScale = int(precision), int(scale)
			}
		case interfaces.DataType_Datetime, interfaces.DataType_Timestamp, interfaces.DataType_Time:
			// 支持时间精度的驱动通过 scale 返回小数秒位数。
			_, scale, ok := column.DecimalSize()
			if ok && scale >= 0 && scale <= 9 {
				columns[i].DatetimePrecision = new(int(scale))
			}
		}
	}
	return columns, nil
}

// StructuredResultFields 返回实际投影中可直接沿用资源定义的字段。
// 聚合和日历表达式的类型由驱动报告，或由构建表达式的连接器补充。
func StructuredResultFields(resource *interfaces.Resource, params *interfaces.ResourceDataQueryParams) map[string]*interfaces.Property {
	fields := make(map[string]*interfaces.Property, len(resource.SchemaDefinition))
	var selected map[string]bool
	if !isDetailQuery(params) {
		selected = make(map[string]bool, len(params.GroupBy))
		for _, group := range params.GroupBy {
			if group != nil && group.CalendarInterval == "" {
				selected[group.Property] = true
			}
		}
	} else if len(params.OutputFields) > 0 {
		selected = make(map[string]bool, len(params.OutputFields))
		for _, name := range params.OutputFields {
			selected[name] = true
		}
	}
	for _, field := range resource.SchemaDefinition {
		if field != nil && (selected == nil || selected[field.Name]) {
			cloned := *field
			fields[field.Name] = &cloned
		}
	}
	return fields
}

func isDetailQuery(params *interfaces.ResourceDataQueryParams) bool {
	return params.Aggregation == nil && len(params.GroupBy) == 0 && params.Having == nil
}

// StructuredCountQuery 计算结构化查询分页前的总行数。
func StructuredCountQuery(query *sb.SelectBuilder) *sb.SelectBuilder {
	unpaged := *query
	unpaged.LimitPart = nil
	unpaged.OffsetPart = 0
	unpaged.OrderByPart = nil
	return sb.Select(&sb.Function{
		Name: "COUNT",
		Args: []sb.SqlNode{&sb.Star{}},
	}).FromSelect(&unpaged, "_resource_total")
}

// normalizeTableValue 应用结构化读会话的 JSON 和 Binary 输出规则。
func normalizeTableValue(value any, fieldType string, binaryRequested bool) any {
	switch fieldType {
	case interfaces.DataType_Json:
		return common.JSONSourceValueText(value)
	case interfaces.DataType_Binary:
		if !binaryRequested {
			return interfaces.ResourceValue{
				Mode:   interfaces.ResourceValueModeUnavailable,
				Reason: interfaces.ResourceValueReasonNotRequested,
			}
		}
	}
	return value
}
