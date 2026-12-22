// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package postgresql

import (
	"database/sql"
	"math"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
)

// TypeMapping maps normalized PostgreSQL source type names to VEGA types.
var TypeMapping = map[string]string{
	// Integer
	"int2":        interfaces.DataType_Integer,
	"int4":        interfaces.DataType_Integer,
	"int8":        interfaces.DataType_Integer,
	"serial":      interfaces.DataType_Integer,
	"serial2":     interfaces.DataType_Integer,
	"serial4":     interfaces.DataType_Integer,
	"serial8":     interfaces.DataType_Integer,
	"smallserial": interfaces.DataType_Integer,
	"bigserial":   interfaces.DataType_Integer,
	"smallint":    interfaces.DataType_Integer,
	"integer":     interfaces.DataType_Integer,
	"bigint":      interfaces.DataType_Integer,

	// Floating-point
	"float4":           interfaces.DataType_Float,
	"float8":           interfaces.DataType_Float,
	"double precision": interfaces.DataType_Float,
	"real":             interfaces.DataType_Float,

	// decimal
	"money":   interfaces.DataType_Decimal,
	"numeric": interfaces.DataType_Decimal,
	"decimal": interfaces.DataType_Decimal,

	// String types.
	"varchar":           interfaces.DataType_String,
	"bpchar":            interfaces.DataType_String,
	"name":              interfaces.DataType_String,
	"uuid":              interfaces.DataType_String,
	"char":              interfaces.DataType_String,
	"character":         interfaces.DataType_String,
	"interval":          interfaces.DataType_String,
	"character varying": interfaces.DataType_String,
	"enum":              interfaces.DataType_String,

	// 暂不启用 IP 类型，inet/cidr 统一归为 other。
	// "inet": interfaces.DataType_Ip,
	// "cidr": interfaces.DataType_Ip,

	// Text
	"text": interfaces.DataType_Text,

	// Date and Time
	"date":                        interfaces.DataType_Date,
	"time":                        interfaces.DataType_Time,
	"timetz":                      interfaces.DataType_Time,
	"time without time zone":      interfaces.DataType_Time,
	"time with time zone":         interfaces.DataType_Time,
	"timestamp":                   interfaces.DataType_Timestamp,
	"timestamptz":                 interfaces.DataType_Timestamp,
	"smalldatetime":               interfaces.DataType_Timestamp,
	"timestamp without time zone": interfaces.DataType_Timestamp,
	"timestamp with time zone":    interfaces.DataType_Timestamp,

	// Boolean
	"bool":    interfaces.DataType_Boolean,
	"boolean": interfaces.DataType_Boolean,

	// Binary
	"bytea": interfaces.DataType_Binary,

	// JSON
	"json":  interfaces.DataType_Json,
	"jsonb": interfaces.DataType_Json,
}

// MapType maps a source type name to a VEGA type, falling back to other.
func (c *PostgresqlConnector) MapType(dataType string) string {
	normalizedType := strings.ToLower(dataType)
	if vegaType, ok := TypeMapping[normalizedType]; ok {
		return vegaType
	}
	return interfaces.DataType_Other
}

func (*PostgresqlConnector) DecimalSize(column *sql.ColumnType) (int64, int64, bool) {
	precision, scale, ok := column.DecimalSize()
	const scaleSign = 1 << 10
	switch {
	case precision == math.MaxUint16 && scale == math.MaxUint16-4:
		// lib/pq 将无 typmod 的 NUMERIC 解码为这组值，源端未声明精度。
		return 0, 0, false
	case scale >= scaleSign && scale < 2*scaleSign:
		// lib/pq 返回的 11 位 scale 尚未做符号扩展。
		scale -= 2 * scaleSign
	}
	return precision, scale, ok
}

// IsWallClockType 判断驱动返回的日期时间是否保留原始日历读数。
func (c *PostgresqlConnector) IsWallClockType(nativeType string) bool {
	switch normalizedResultTimeType(nativeType) {
	case "date", "timestamp", "timestamp without time zone", "smalldatetime":
		return true
	default:
		return false
	}
}

// IsZonelessDatetimeType admits timestamp without time zone primary keys.
// timestamptz is an instant read in the session time zone, so its reading can change.
func (c *PostgresqlConnector) IsZonelessDatetimeType(nativeType string) bool {
	switch normalizedResultTimeType(nativeType) {
	case "timestamp", "timestamp without time zone", "smalldatetime":
		return true
	default:
		return false
	}
}

// normalizeColumnType normalizes source type syntax before storing column metadata.
func (c *PostgresqlConnector) normalizeColumnType(nativeType string) string {
	return strings.ToLower(strings.TrimSpace(nativeType))
}

// IsFilterable 根据列元数据判断过滤能力，忽略已有 Filterable，不修改入参。
func (c *PostgresqlConnector) IsFilterable(column *interfaces.TableColumnMeta) bool {
	switch c.MapType(column.Type) {
	case interfaces.DataType_Integer,
		interfaces.DataType_Float, interfaces.DataType_Decimal,
		interfaces.DataType_String, interfaces.DataType_Text,
		interfaces.DataType_Date, interfaces.DataType_Time,
		interfaces.DataType_Timestamp, interfaces.DataType_Boolean:
		return true
	default:
		return false
	}
}
