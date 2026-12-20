// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

import (
	"fmt"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
)

func TestLocaleMessagesAreComplete(t *testing.T) {
	Register()
	Register()
	if err := i18n.ValidateMessageBundles(); err != nil {
		t.Fatal(err)
	}
}

func TestValueTypeDetailsRender(t *testing.T) {
	Register()
	tests := []struct {
		name string
		data map[string]any
		zh   string
		en   string
	}{
		{"ModuleType", nil, "值类型的模块类型必须为 'value_type'。", "Value type module type must be 'value_type'."},
		{"DuplicatedIDInFile", map[string]any{"valueTypeID": "vt-1"}, "值类型 ID 'vt-1' 在请求体中重复出现。", "Value type ID 'vt-1' appears more than once in the request body."},
		{"DuplicatedNameInFile", map[string]any{"valueTypeName": "Amount"}, "值类型名称 'Amount' 在请求体中重复出现。", "Value type name 'Amount' appears more than once in the request body."},
		{"ValueTypeIDAlreadyExists", map[string]any{"valueTypeID": "vt-1"}, "值类型 ID vt-1 已存在。", "Value type ID vt-1 already exists."},
		{"ValueTypeNameAlreadyExists", map[string]any{"valueTypeName": "Amount"}, "值类型名称 Amount 已存在。", "Value type name Amount already exists."},
	}
	for _, tt := range tests {
		for language, want := range map[i18n.Language]string{i18n.SimplifiedChinese: tt.zh, i18n.AmericanEnglish: tt.en} {
			t.Run(tt.name+"/"+string(language), func(t *testing.T) {
				got, err := i18n.Render(language, "BknBackend.ValueType.InvalidParameter.Detail."+tt.name, tt.data)
				if err != nil || got != want {
					t.Fatalf("Render() = %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}

func TestAuditMessagesPreserveBusinessLanguageAndLiteralNames(t *testing.T) {
	Register()
	if got := AuditSummary("create", "knowledge_network", "{{ literal }}"); got != "新建领域知识网络“{{ literal }}”" {
		t.Fatalf("summary = %q", got)
	}
	if got := AuditNames([]string{"a", "b"}); got != "a、b，共2个" {
		t.Fatalf("names = %q", got)
	}
	if got := AuditNames([]string{"a", "b", "c", "d", "e", "f"}); got != "a、b、c、d、e等，共6个（名称摘要已截断）" {
		t.Fatalf("truncated names = %q", got)
	}
	if got := AuditNames(nil); got != "" {
		t.Fatalf("empty names = %q", got)
	}
}

// The refused-read detail names the object type when there is one; the backing
// resource of an indirect relation has none.
func TestCypherSortedReadRejectedDetailRenders(t *testing.T) {
	Register()
	tests := []struct {
		conditioned bool
		zh          string
		en          string
	}{
		{false, "数据源拒绝了查询里的 ORDER BY 排序，常见原因是按数据源不支持排序的属性排序。请检查 ORDER BY 用到的属性，改用其他属性。",
			"The data source rejected the ORDER BY sort in the query, usually a sort on a property it cannot sort on. Check the properties in ORDER BY, and use another property."},
		{true, "数据源拒绝了查询里的条件或 ORDER BY 排序，常见原因是按数据源不支持过滤或排序的属性过滤或排序。请检查 WHERE 里的条件和 ORDER BY 用到的属性，改用其他属性。",
			"The data source rejected a condition or the ORDER BY sort in the query, usually a filter or a sort on a property it cannot filter or sort on. Check the conditions in WHERE and the properties in ORDER BY, and use another property."},
	}
	for _, tt := range tests {
		for language, want := range map[i18n.Language]string{i18n.SimplifiedChinese: tt.zh, i18n.AmericanEnglish: tt.en} {
			t.Run(fmt.Sprintf("conditioned=%v/%s", tt.conditioned, language), func(t *testing.T) {
				got, err := i18n.Render(language, "BknBackend.Cypher.InvalidParameter.Detail.SortedReadRejected",
					map[string]any{"conditioned": tt.conditioned})
				if err != nil || got != want {
					t.Fatalf("Render() = %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}

func TestCypherPagingRejectedDetailRenders(t *testing.T) {
	Register()
	tests := []struct {
		objectType string
		zh         string
		en         string
	}{
		{"BOM", "对象类 BOM 绑定的 HTTP API 资源拒绝了 Cypher 读取它时使用的每页条数。问题不在查询语句里，不需要修改 WHERE、ORDER BY 或 LIMIT；请联系管理员检查该数据资源的分页设置（单页上限和默认条数）。",
			"The HTTP API resource bound to object type BOM refused the page size Cypher read it with. The query is not at fault: there is no need to change WHERE, ORDER BY or LIMIT. Ask an administrator to check the resource's paging settings (its page size maximum and default)."},
		{"", "查询涉及的关联数据所在的 HTTP API 资源拒绝了 Cypher 读取它时使用的每页条数。问题不在查询语句里，不需要修改 WHERE、ORDER BY 或 LIMIT；请联系管理员检查该数据资源的分页设置（单页上限和默认条数）。",
			"The HTTP API resource behind the link data the query reads refused the page size Cypher read it with. The query is not at fault: there is no need to change WHERE, ORDER BY or LIMIT. Ask an administrator to check the resource's paging settings (its page size maximum and default)."},
	}
	for _, tt := range tests {
		for language, want := range map[i18n.Language]string{i18n.SimplifiedChinese: tt.zh, i18n.AmericanEnglish: tt.en} {
			t.Run(tt.objectType+"/"+string(language), func(t *testing.T) {
				got, err := i18n.Render(language, "BknBackend.Cypher.QueryFailed.Detail.PagingRejected",
					map[string]any{"objectType": tt.objectType})
				if err != nil || got != want {
					t.Fatalf("Render() = %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}

func TestCypherReadRejectedDetailRenders(t *testing.T) {
	Register()
	tests := []struct {
		objectType string
		zh         string
		en         string
	}{
		{"BOM", "数据源拒绝读取对象类 BOM 的数据。这次读取没有带过滤条件，问题不在 WHERE 里，常见原因是数据资源不支持 Cypher 的读取方式。请联系管理员检查该对象类绑定的数据资源。",
			"The data source rejected reading the data of object type BOM. The read carried no condition, so WHERE is not the cause; usually the data resource does not support the way Cypher reads it. Ask an administrator to check the data resource bound to the object type."},
		{"", "数据源拒绝读取查询涉及的关联数据。这次读取没有带过滤条件，问题不在 WHERE 里，常见原因是数据资源不支持 Cypher 的读取方式。请联系管理员检查对应的数据资源。",
			"The data source rejected reading the link data the query reads. The read carried no condition, so WHERE is not the cause; usually the data resource does not support the way Cypher reads it. Ask an administrator to check the data resource behind it."},
	}
	for _, tt := range tests {
		for language, want := range map[i18n.Language]string{i18n.SimplifiedChinese: tt.zh, i18n.AmericanEnglish: tt.en} {
			t.Run(tt.objectType+"/"+string(language), func(t *testing.T) {
				got, err := i18n.Render(language, "BknBackend.Cypher.QueryFailed.Detail.ReadRejected",
					map[string]any{"objectType": tt.objectType})
				if err != nil || got != want {
					t.Fatalf("Render() = %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}
