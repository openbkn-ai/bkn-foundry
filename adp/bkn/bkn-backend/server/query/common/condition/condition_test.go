// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package condition

import (
	"context"
	"strings"
	"testing"

	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/data_type"

	. "github.com/smartystreets/goconvey/convey"
)

func Test_NewCondition(t *testing.T) {
	t.Run("search values reject empty strings without trimming", func(t *testing.T) {
		fields := map[string]*DataProperty{"name": {Name: "name", Type: dtype.DATATYPE_STRING, MappedField: Field{Name: "source_name"}}}
		for _, operation := range []string{OperationLike, OperationNotLike, OperationRegex, OperationPrefix, OperationNotPrefix, OperationMatch, OperationMatchPhrase, OperationMultiMatch} {
			t.Run(operation, func(t *testing.T) {
				for _, value := range []string{"", "   ", "%", ".*"} {
					cfg := &CondCfg{Name: "name", Operation: operation, ValueFrom: ValueFrom_Const, Value: value,
						RemainCfg: map[string]any{"fields": []any{"name"}}}
					result, err := NewCondition(t.Context(), cfg, CUSTOM, fields)
					if value == "" {
						if err == nil || result != nil || !strings.Contains(err.Error(), "non-empty") {
							t.Fatalf("empty search value: result=%v, error=%v", result, err)
						}
						continue
					}
					if err != nil || result == nil || cfg.Value != value {
						t.Fatalf("value %q: result=%v, error=%v, saved=%v", value, result, err, cfg.Value)
					}
				}
				leaf := &CondCfg{Name: "name", Operation: operation, ValueFrom: ValueFrom_Const, Value: ""}
				cfg := &CondCfg{Operation: OperationAnd, SubConds: []*CondCfg{{Operation: OperationOr, SubConds: []*CondCfg{leaf}}}}
				if result, err := NewCondition(t.Context(), cfg, CUSTOM, fields); err == nil || result != nil || !strings.Contains(err.Error(), "non-empty") {
					t.Fatalf("nested empty search value: result=%v, error=%v", result, err)
				}
			})
		}
		for _, operation := range []string{OperationEq, OperationNotEq, OperationIn, OperationNotIn, OperationContain, OperationNotContain} {
			var value any = ""
			if operation != OperationEq && operation != OperationNotEq {
				value = []any{""}
			}
			cfg := &CondCfg{Name: "name", Operation: operation, ValueFrom: ValueFrom_Const, Value: value}
			if result, err := NewCondition(t.Context(), cfg, CUSTOM, fields); err != nil || result == nil {
				t.Fatalf("empty comparison %s: result=%v, error=%v", operation, result, err)
			}
		}
	})
	Convey("Test NewCondition", t, func() {
		ctx := context.Background()
		fieldsMap := map[string]*DataProperty{
			"name": {
				Name: "name",
				Type: dtype.DATATYPE_STRING,
				MappedField: Field{
					Name: "mapped_name",
				},
			},
			"age": {
				Name: "age",
				Type: dtype.DATATYPE_INTEGER,
				MappedField: Field{
					Name: "mapped_age",
				},
			},
		}

		Convey("成功 - nil条件", func() {
			cond, err := NewCondition(ctx, nil, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldBeNil)
		})

		Convey("成功 - 等于条件", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationEq,
				Value:     "test",
			}
			cond, err := NewCondition(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - AND条件", func() {
			cfg := &CondCfg{
				Operation: OperationAnd,
				SubConds: []*CondCfg{
					{
						Name:      "name",
						Operation: OperationEq,
						Value:     "test",
					},
					{
						Name:      "age",
						Operation: OperationGt,
						Value:     18,
					},
				},
			}
			cond, err := NewCondition(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - OR条件", func() {
			cfg := &CondCfg{
				Operation: OperationOr,
				SubConds: []*CondCfg{
					{
						Name:      "name",
						Operation: OperationEq,
						Value:     "test1",
					},
					{
						Name:      "name",
						Operation: OperationEq,
						Value:     "test2",
					},
				},
			}
			cond, err := NewCondition(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("失败 - 字段不存在", func() {
			cfg := &CondCfg{
				Name:      "nonexistent",
				Operation: OperationEq,
				Value:     "test",
			}
			cond, err := NewCondition(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldNotBeNil)
			So(cond, ShouldBeNil)
		})

		Convey("失败 - 二进制类型字段不支持过滤", func() {
			binaryFieldsMap := map[string]*DataProperty{
				"binary_field": {
					Name: "binary_field",
					Type: dtype.DATATYPE_BINARY,
				},
			}
			cfg := &CondCfg{
				Name:      "binary_field",
				Operation: OperationEq,
				Value:     "test",
			}
			cond, err := NewCondition(ctx, cfg, CUSTOM, binaryFieldsMap)
			So(err, ShouldNotBeNil)
			So(cond, ShouldBeNil)
		})

		Convey("失败 - 不支持的操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: "unsupported_op",
				Value:     "test",
			}
			cond, err := NewCondition(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldNotBeNil)
			So(cond, ShouldBeNil)
		})
	})
}

func Test_NewCondWithOpr(t *testing.T) {
	Convey("Test NewCondWithOpr", t, func() {
		ctx := context.Background()
		fieldsMap := map[string]*DataProperty{
			"name": {
				Name: "name",
				Type: dtype.DATATYPE_STRING,
				MappedField: Field{
					Name: "mapped_name",
				},
			},
			"age": {
				Name: "age",
				Type: dtype.DATATYPE_INTEGER,
				MappedField: Field{
					Name: "mapped_age",
				},
			},
			"text_field": {
				Name: "text_field",
				Type: dtype.DATATYPE_TEXT,
				MappedField: Field{
					Name: "mapped_text",
				},
			},
		}

		Convey("成功 - 等于操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationEq,
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - 不等于操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationNotEq,
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - 大于操作", func() {
			cfg := &CondCfg{
				Name:      "age",
				Operation: OperationGt,
				Value:     18,
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - 大于等于操作", func() {
			cfg := &CondCfg{
				Name:      "age",
				Operation: OperationGte,
				Value:     18,
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - 小于操作", func() {
			cfg := &CondCfg{
				Name:      "age",
				Operation: OperationLt,
				Value:     65,
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - 小于等于操作", func() {
			cfg := &CondCfg{
				Name:      "age",
				Operation: OperationLte,
				Value:     65,
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - IN操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationIn,
				Value:     []any{"test1", "test2"},
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - NOT IN操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationNotIn,
				Value:     []any{"test1", "test2"},
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - LIKE操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationLike,
				Value:     "test%",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - NOT LIKE操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationNotLike,
				Value:     "test%",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - RANGE操作", func() {
			cfg := &CondCfg{
				Name:      "age",
				Operation: OperationRange,
				Value:     []any{18, 65},
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - OUT RANGE操作", func() {
			cfg := &CondCfg{
				Name:      "age",
				Operation: OperationOutRange,
				Value:     []any{18, 65},
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - EXIST操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationExist,
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - NOT EXIST操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationNotExist,
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - REGEX操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationRegex,
				Value:     "test.*",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - MATCH操作", func() {
			textFieldsMap := map[string]*DataProperty{
				"text_field": {
					Name: "text_field",
					Type: dtype.DATATYPE_TEXT,
					MappedField: Field{
						Name: "mapped_text",
					},
				},
			}
			cfg := &CondCfg{
				Name:      "text_field",
				Operation: OperationMatch,
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, textFieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - MATCH PHRASE操作", func() {
			textFieldsMap := map[string]*DataProperty{
				"text_field": {
					Name: "text_field",
					Type: dtype.DATATYPE_TEXT,
					MappedField: Field{
						Name: "mapped_text",
					},
				},
			}
			cfg := &CondCfg{
				Name:      "text_field",
				Operation: OperationMatchPhrase,
				Value:     "test phrase",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, textFieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - MULTI MATCH操作", func() {
			cfg := &CondCfg{
				Name:      AllField,
				Operation: OperationMultiMatch,
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("成功 - KNN操作", func() {
			vectorFieldsMap := map[string]*DataProperty{
				"vector_field": {
					Name: "vector_field",
					Type: dtype.DATATYPE_VECTOR,
					MappedField: Field{
						Name: "mapped_vector",
					},
				},
			}
			cfg := &CondCfg{
				Name:      "vector_field",
				Operation: OperationKNN,
				Value:     []float32{0.1, 0.2, 0.3},
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, vectorFieldsMap)
			So(err, ShouldBeNil)
			So(cond, ShouldNotBeNil)
		})

		Convey("失败 - 字段不存在", func() {
			cfg := &CondCfg{
				Name:      "nonexistent",
				Operation: OperationEq,
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldNotBeNil)
			So(cond, ShouldBeNil)
		})

		Convey("失败 - 二进制类型字段", func() {
			binaryFieldsMap := map[string]*DataProperty{
				"binary_field": {
					Name: "binary_field",
					Type: dtype.DATATYPE_BINARY,
				},
			}
			cfg := &CondCfg{
				Name:      "binary_field",
				Operation: OperationEq,
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, binaryFieldsMap)
			So(err, ShouldNotBeNil)
			So(cond, ShouldBeNil)
		})

		Convey("失败 - 不支持的操作", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: "unsupported",
				Value:     "test",
			}
			cond, err := NewCondWithOpr(ctx, cfg, CUSTOM, fieldsMap)
			So(err, ShouldNotBeNil)
			So(cond, ShouldBeNil)
		})
	})
}

func Test_getFilterFieldName(t *testing.T) {
	Convey("Test getFilterFieldName", t, func() {
		fieldsMap := map[string]*DataProperty{
			"name": {
				Name: "name",
				Type: dtype.DATATYPE_STRING,
			},
			"text_field": {
				Name: "text_field",
				Type: dtype.DATATYPE_TEXT,
			},
			"name_desensitize": {
				Name: "name_desensitize",
				Type: dtype.DATATYPE_STRING,
			},
		}

		Convey("成功 - 普通字段", func() {
			result := getFilterFieldName("name", fieldsMap, false)
			So(result, ShouldEqual, "name_desensitize")
		})

		Convey("成功 - 全文检索字段", func() {
			result := getFilterFieldName("text_field", fieldsMap, true)
			So(result, ShouldEqual, "text_field")
		})

		Convey("成功 - 全文检索时text字段不加keyword", func() {
			result := getFilterFieldName("text_field", fieldsMap, true)
			So(result, ShouldEqual, "text_field")
		})

		Convey("成功 - 精确查询不从属性配置派生 keyword 子字段", func() {
			textFieldsMap := map[string]*DataProperty{
				"text_field": {
					Name: "text_field",
					Type: dtype.DATATYPE_TEXT,
				},
			}
			result := getFilterFieldName("text_field", textFieldsMap, false)
			So(result, ShouldEqual, "text_field")
		})

		Convey("成功 - AllField", func() {
			result := getFilterFieldName(AllField, fieldsMap, true)
			So(result, ShouldEqual, AllField)
		})

		Convey("成功 - MetaField_ID", func() {
			result := getFilterFieldName(MetaField_ID, fieldsMap, false)
			So(result, ShouldEqual, OS_MetaField_ID)
		})

		Convey("成功 - 脱敏字段", func() {
			result := getFilterFieldName("name", fieldsMap, false)
			// Because name_desensitize exists, the desensitized field name should be returned.
			So(result, ShouldContainSubstring, "name")
		})
	})
}

func Test_wrapKeyWordFieldName(t *testing.T) {
	Convey("Test wrapKeyWordFieldName", t, func() {
		Convey("成功 - 单个字段", func() {
			result := wrapKeyWordFieldName("name")
			So(result, ShouldEqual, "name.keyword")
		})

		Convey("成功 - 多个字段", func() {
			result := wrapKeyWordFieldName("field1", "field2")
			So(result, ShouldEqual, "field1.field2.keyword")
		})

		Convey("成功 - 空字段", func() {
			result := wrapKeyWordFieldName("")
			So(result, ShouldEqual, "")
		})
	})
}

func Test_RewriteCondition(t *testing.T) {
	t.Run("search values reject empty strings before pushdown", func(t *testing.T) {
		fields := map[string]*DataProperty{"name": {Name: "name", Type: dtype.DATATYPE_STRING, MappedField: Field{Name: "source_name"}}}
		for _, operation := range []string{OperationLike, OperationNotLike, OperationRegex, OperationPrefix, OperationNotPrefix, OperationMatch, OperationMatchPhrase, OperationMultiMatch} {
			t.Run(operation, func(t *testing.T) {
				for _, value := range []string{"", "   ", "%", ".*"} {
					cfg := &CondCfg{Name: "name", Operation: operation, ValueFrom: ValueFrom_Const, Value: value,
						RemainCfg: map[string]any{"fields": []any{"name"}}}
					result, err := RewriteCondition(t.Context(), cfg, fields, nil)
					if value == "" {
						if err == nil || result != nil || !strings.Contains(err.Error(), "non-empty") {
							t.Fatalf("empty pushed search value: result=%v, error=%v", result, err)
						}
						continue
					}
					if err != nil || result.Value != value || cfg.Value != value {
						t.Fatalf("value %q: result=%v, error=%v, saved=%v", value, result, err, cfg.Value)
					}
				}
				leaf := &CondCfg{Name: "name", Operation: operation, ValueFrom: ValueFrom_Const, Value: ""}
				cfg := &CondCfg{Operation: OperationAnd, SubConds: []*CondCfg{{Operation: OperationOr, SubConds: []*CondCfg{leaf}}}}
				if result, err := RewriteCondition(t.Context(), cfg, fields, nil); err == nil || result != nil || !strings.Contains(err.Error(), "non-empty") {
					t.Fatalf("nested empty pushed search value: result=%v, error=%v", result, err)
				}
			})
		}
	})
	Convey("Test RewriteCondition", t, func() {
		ctx := context.Background()
		fieldsMap := map[string]*DataProperty{
			"name": {
				Name: "name",
				Type: dtype.DATATYPE_STRING,
				MappedField: Field{
					Name: "mapped_name",
				},
			},
			"age": {
				Name: "age",
				Type: dtype.DATATYPE_INTEGER,
				MappedField: Field{
					Name: "mapped_age",
				},
			},
		}
		vectorizer := func(ctx context.Context, property *DataProperty, word string) ([]VectorResp, error) {
			return []VectorResp{}, nil
		}

		Convey("成功 - nil条件", func() {
			result, err := RewriteCondition(ctx, nil, fieldsMap, vectorizer)
			So(err, ShouldBeNil)
			So(result, ShouldBeNil)
		})

		Convey("成功 - AND条件重写", func() {
			cfg := &CondCfg{
				Operation: OperationAnd,
				SubConds: []*CondCfg{
					{
						Name:      "name",
						Operation: OperationEq,
						Value:     "test",
					},
					{
						Name:      "age",
						Operation: OperationGt,
						Value:     18,
					},
				},
			}
			// NameField must be set first.
			for _, subCond := range cfg.SubConds {
				if field, ok := fieldsMap[subCond.Name]; ok {
					subCond.NameField = field
				}
			}
			result, err := RewriteCondition(ctx, cfg, fieldsMap, vectorizer)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(len(result.SubConds), ShouldEqual, 2)
		})

		Convey("成功 - OR条件重写", func() {
			cfg := &CondCfg{
				Operation: OperationOr,
				SubConds: []*CondCfg{
					{
						Name:      "name",
						Operation: OperationEq,
						Value:     "test1",
					},
					{
						Name:      "name",
						Operation: OperationEq,
						Value:     "test2",
					},
				},
			}
			// NameField must be set first.
			for _, subCond := range cfg.SubConds {
				if field, ok := fieldsMap[subCond.Name]; ok {
					subCond.NameField = field
				}
			}
			result, err := RewriteCondition(ctx, cfg, fieldsMap, vectorizer)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(len(result.SubConds), ShouldEqual, 2)
		})

		Convey("成功 - 等于条件重写", func() {
			cfg := &CondCfg{
				Name:      "name",
				Operation: OperationEq,
				Value:     "test",
			}
			cfg.NameField = fieldsMap["name"]
			result, err := RewriteCondition(ctx, cfg, fieldsMap, vectorizer)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			So(result.Name, ShouldEqual, "mapped_name")
		})

		Convey("失败 - 字段不存在", func() {
			cfg := &CondCfg{
				Name:      "nonexistent",
				Operation: OperationEq,
				Value:     "test",
			}
			result, err := RewriteCondition(ctx, cfg, fieldsMap, vectorizer)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			So(err.Error(), ShouldContainSubstring, "不是对象类的数据属性")
		})

		Convey("失败 - 未配置视图映射列", func() {
			noMap := map[string]*DataProperty{
				"p": {
					Name:        "p",
					Type:        dtype.DATATYPE_STRING,
					MappedField: Field{Name: ""},
				},
			}
			cfg := &CondCfg{
				Name:      "p",
				Operation: OperationEq,
				Value:     "v",
			}
			result, err := RewriteCondition(ctx, cfg, noMap, vectorizer)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
			So(err.Error(), ShouldContainSubstring, "mapped_field")
		})

		Convey("成功 - multi_match fields * 重写为视图列", func() {
			mmMap := map[string]*DataProperty{
				"a": {
					Name:        "a",
					Type:        dtype.DATATYPE_TEXT,
					MappedField: Field{Name: "col_a"},
				},
				"b": {
					Name:        "b",
					Type:        dtype.DATATYPE_INTEGER,
					MappedField: Field{Name: "col_b"},
				},
				"c": {
					Name:        "c",
					Type:        dtype.DATATYPE_STRING,
					MappedField: Field{Name: "col_c"},
				},
			}
			cfg := &CondCfg{
				Operation: OperationMultiMatch,
				Value:     "q",
				RemainCfg: map[string]any{"fields": []any{AllField}},
			}
			result, err := RewriteCondition(ctx, cfg, mmMap, vectorizer)
			So(err, ShouldBeNil)
			So(result, ShouldNotBeNil)
			flds, ok := result.RemainCfg["fields"].([]string)
			So(ok, ShouldBeTrue)
			So(flds, ShouldContain, "col_a")
			So(flds, ShouldContain, "col_c")
			So(flds, ShouldNotContain, "col_c.text")
			So(len(flds), ShouldEqual, 2)
		})

		Convey("成功 - multi_match string 字段重写为 Vega 原始列", func() {
			mmMap := map[string]*DataProperty{
				"name": {
					Name:        "name",
					Type:        dtype.DATATYPE_STRING,
					MappedField: Field{Name: "name_col"},
				},
			}
			cfg := &CondCfg{
				Operation: OperationMultiMatch,
				Value:     "q",
				RemainCfg: map[string]any{"fields": []any{"name"}},
			}
			result, err := RewriteCondition(ctx, cfg, mmMap, vectorizer)
			So(err, ShouldBeNil)
			So(result.RemainCfg["fields"], ShouldResemble, []string{"name_col"})
		})

		Convey("失败 - 二进制类型字段", func() {
			binaryFieldsMap := map[string]*DataProperty{
				"binary_field": {
					Name: "binary_field",
					Type: dtype.DATATYPE_BINARY,
				},
			}
			cfg := &CondCfg{
				Name:      "binary_field",
				Operation: OperationEq,
				Value:     "test",
			}
			result, err := RewriteCondition(ctx, cfg, binaryFieldsMap, vectorizer)
			So(err, ShouldNotBeNil)
			So(result, ShouldBeNil)
		})
	})
}

func Test_IsSlice(t *testing.T) {
	Convey("Test IsSlice", t, func() {
		Convey("成功 - 切片", func() {
			result := IsSlice([]string{"a", "b"})
			So(result, ShouldBeTrue)
		})

		Convey("成功 - 数组", func() {
			result := IsSlice([2]int{1, 2})
			So(result, ShouldBeTrue)
		})

		Convey("失败 - 字符串", func() {
			result := IsSlice("test")
			So(result, ShouldBeFalse)
		})

		Convey("失败 - 整数", func() {
			result := IsSlice(123)
			So(result, ShouldBeFalse)
		})

		Convey("失败 - map", func() {
			result := IsSlice(map[string]int{"a": 1})
			So(result, ShouldBeFalse)
		})
	})
}

func Test_IsSameType(t *testing.T) {
	Convey("Test IsSameType", t, func() {
		Convey("成功 - 空数组", func() {
			result := IsSameType([]any{})
			So(result, ShouldBeTrue)
		})

		Convey("成功 - 相同类型", func() {
			result := IsSameType([]any{1, 2, 3})
			So(result, ShouldBeTrue)
		})

		Convey("成功 - 相同字符串类型", func() {
			result := IsSameType([]any{"a", "b", "c"})
			So(result, ShouldBeTrue)
		})

		Convey("失败 - 不同类型", func() {
			result := IsSameType([]any{1, "2", 3})
			So(result, ShouldBeFalse)
		})

		Convey("失败 - 混合类型", func() {
			result := IsSameType([]any{1, 2.0, "3"})
			So(result, ShouldBeFalse)
		})
	})
}

func TestRewriteConditionFieldReferences(t *testing.T) {
	fields := map[string]*DataProperty{
		"left":  {Name: "left", Type: "string", MappedField: Field{Name: "right"}},
		"right": {Name: "right", Type: "string", MappedField: Field{Name: "source_right"}},
	}
	original := &CondCfg{Operation: OperationOr, SubConds: []*CondCfg{
		{Name: "left", Operation: OperationEq, ValueFrom: ValueFrom_Field, Value: "right"},
		{Name: "right", Operation: OperationEq, ValueFrom: ValueFrom_Const, Value: "right"},
	}}
	rewritten, err := RewriteCondition(t.Context(), original, fields, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rewritten.SubConds[0].Name != "right" || rewritten.SubConds[0].Value != "source_right" || rewritten.SubConds[1].Name != "source_right" || rewritten.SubConds[1].Value != "right" {
		t.Fatalf("field references or constants mapped incorrectly: %#v / %#v", rewritten.SubConds[0], rewritten.SubConds[1])
	}
	if original.SubConds[0].Value != "right" {
		t.Fatal("original field reference changed")
	}
	for _, value := range []any{nil, 12, "missing"} {
		_, err := RewriteCondition(t.Context(), &CondCfg{Name: "left", Operation: OperationEq, ValueFrom: ValueFrom_Field, Value: value}, fields, nil)
		if err == nil {
			t.Fatalf("invalid field reference accepted: %#v", value)
		}
	}
	fields["right"].MappedField.Name = ""
	if _, err := RewriteCondition(t.Context(), original.SubConds[0], fields, nil); err == nil {
		t.Fatal("unmapped field reference accepted")
	}
}
