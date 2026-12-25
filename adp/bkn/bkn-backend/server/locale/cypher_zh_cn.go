// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

import "github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

var cypherZhCN = i18n.I18nMessages{
	Locale: i18n.SimplifiedChinese,
	Messages: map[string]string{
		"BknBackend.Cypher.InvalidParameter":                             "Cypher 查询请求参数无效。请检查请求体与查询参数。",
		"BknBackend.Cypher.SyntaxError":                                  "Cypher 查询语法解析失败。请按提示位置修正查询语句。",
		"BknBackend.Cypher.Unsupported":                                  "Cypher 查询使用了本接口不支持的语法。请改写为受支持的只读子集。",
		"BknBackend.Cypher.InvalidQuery":                                 "Cypher 查询与知识网络模型不匹配。请对照模型检查标签、关系类型与属性。",
		"BknBackend.Cypher.LimitExceeded":                                "请求的 LIMIT 超过接口单次返回上限。请调小 LIMIT 并分页获取结果。",
		"BknBackend.Cypher.InternalError":                                "Cypher 查询编译失败。请联系管理员。",
		"BknBackend.Cypher.QueryFailed":                                  "编译后的查询执行失败。请稍后重试或联系管理员。",
		"BknBackend.Cypher.Forbidden":                                    "数据源拒绝读取查询涉及的资源。请联系管理员发布知识网络并完成代理账号同步，或授予这些对象类所绑定资源的访问权限。",
		"BknBackend.Cypher.PropertyForbidden":                            "查询读取了当前用户无完整访问权限的属性。请从查询中移除所列属性，或联系管理员授予这些属性的完整访问权限。",
		"BknBackend.Cypher.ReadBudgetExceeded":                           "查询需要读取的数据行超过单次执行上限。请为模式中的节点增加过滤条件，减少需要读取的数据行。",
		"BknBackend.Cypher.QueryTimeout":                                 "查询在执行时限内没有完成，已被终止。请为模式中的节点增加过滤条件，减少需要读取或关联的数据后重试。",
		"BknBackend.Cypher.PropertyForbidden.Detail.NotFull":             "查询读取的每个属性都需要完整访问权限；仅可看脱敏值的属性只能在 RETURN 中直接返回（可起别名），不能用于过滤、排序、聚合、分组、去重或计算。以下属性未获授权：{{.properties}}。",
		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSource":         "查询读到的对象类存放在数据集或索引里，或者分布在多个数据源中。这类数据只支持基础写法：MATCH、OPTIONAL MATCH、WHERE、RETURN 属性和聚合、ORDER BY / SKIP / LIMIT、WITH 聚合后过滤和按值过滤（半连接）。CASE、coalesce、round、abs、toInteger、toFloat、对字符串属性以外的值用 toUpper、toLower、toString（toString 也可用于整数属性）、对分组再统计、比较两个列表、把节点或聚合值传给下一个 MATCH 和 collect 都不可用（返回节点和关系可以），请改写。",
		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSourceTooLarge": "查询读到的对象类存放在数据集或索引里，或者分布在多个数据源中，需要逐表读取后关联；这次要读的数据超过上限或超时，请加条件缩小范围。",
		"BknBackend.Cypher.InvalidParameter.Detail.CartesianProduct":     "模式里有不相连的部分，其中至少两部分没有任何条件限制，结果会是两张表所有行的两两组合。请用关系类或 a.code = b.code 这类相等条件把它们连起来，或者给其中一边加上条件。",
		"BknBackend.Cypher.InvalidParameter.Detail.QueryRequired":        "query 不能为空。",
		"BknBackend.Cypher.InvalidParameter.Detail.QueryTooLong":         "query 长度不能超过 {{.max}} 个字符。",
		"BknBackend.Cypher.InvalidParameter.Detail.LimitExceeded":        "LIMIT 不能超过 {{.max}}。",
		"BknBackend.Cypher.InvalidParameter.Detail.TimeoutOutOfRange":    "timeout_sec 必须在 1 到 {{.max}} 之间（秒），不传则使用服务配置的 {{.max}} 秒。",

		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSourceTooLargeAt":   "查询读到的对象类存放在数据集或索引里，或者分布在多个数据源中，需要逐表读取后关联。一次查询最多共读 {{.limit}} 行，这次读到 {{.object_type}} 时超过了上限：请给 {{.object_type}} 加条件（对非日期属性的比较、IN、STARTS WITH、CONTAINS 会在读取前生效），或给先匹配的节点加条件。",
		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSourceOptionalLink": "查询读到的对象类存放在数据集或索引里，或者分布在多个数据源中。关系类 {{.relation}} 经关联表连接两端，这类数据上它只能写在 MATCH 里，不能写在 OPTIONAL MATCH 里：请改用 MATCH，或分两次查询后合并。",
		"BknBackend.Cypher.InvalidParameter.Detail.UnfilterableProperty":     "对象类 {{.objectType}} 的属性 {{.property}} 可以返回，但它的数据源不支持按它过滤，不能写在 WHERE 条件里。请改用其他属性（如主键或业务标识）过滤；或者去掉这个条件，返回该属性后再比对取值。",
		"BknBackend.Cypher.InvalidParameter.Detail.ConditionRejected":        "数据源拒绝了查询里的条件，常见原因是按数据源不支持过滤的属性过滤。请检查 WHERE 里的条件，改用其他属性过滤。",
		"BknBackend.Cypher.InvalidParameter.Detail.TooManyValues":            "对象类 {{.objectType}} 绑定的 HTTP API 资源一个列表最多接受 {{.limit}} 个值，属性 {{.property}} 上的 NOT IN（或与 OR 组合的 IN）超过了这个数量。请缩短列表。单独使用、或只用 AND 与其他条件组合的 IN 可以更长。",
		"BknBackend.Cypher.InvalidParameter.Detail.SortedReadRejected":       "数据源拒绝了查询里的{{if .conditioned}}条件或{{end}} ORDER BY 排序，常见原因是按数据源不支持{{if .conditioned}}过滤或{{end}}排序的属性{{if .conditioned}}过滤或{{end}}排序。请检查{{if .conditioned}} WHERE 里的条件和{{end}} ORDER BY 用到的属性，改用其他属性。",
		"BknBackend.Cypher.InvalidParameter.Detail.StatementRejected":        "数据源拒绝了这条查询，常见原因有两种：数据源不支持查询里的某种写法，例如某个函数；或者条件里的取值与列的类型不符，例如拿字符串和日期列比较。重试不会成功：请换一种写法，或对照属性类型检查条件里的取值。",
		"BknBackend.Cypher.InvalidParameter.Detail.StatementColumnMissing":   "数据源中没有查询读取的某一列，常见原因是属性映射的列在数据源中被改名或删除，而数据资源还没有重新扫描。重试不会成功：请先重新扫描数据资源，再在对象类中重新映射这些属性。",
		"BknBackend.Cypher.InvalidParameter.Detail.UnsupportedViewSQLSource": "查询中的逻辑视图使用了不支持执行此 SQL 查询的来源。请检查视图的来源类型和目录。",
		"BknBackend.Cypher.InvalidParameter.Detail.ViewSourceFieldMismatch":  "已保存的逻辑视图中有字段与来源不再匹配。请刷新来源元数据并检查视图定义。",
		"BknBackend.Cypher.QueryFailed.Detail.ReadRejected":                  "数据源拒绝读取{{if .objectType}}对象类 {{.objectType}} 的数据{{else}}查询涉及的关联数据{{end}}。这次读取没有带过滤条件，问题不在 WHERE 里，常见原因是数据资源不支持 Cypher 的读取方式。请联系管理员检查{{if .objectType}}该对象类绑定的{{else}}对应的{{end}}数据资源。",
		"BknBackend.Cypher.QueryFailed.Detail.PagingRejected":                "{{if .objectType}}对象类 {{.objectType}} 绑定的{{else}}查询涉及的关联数据所在的{{end}} HTTP API 资源拒绝了 Cypher 读取它时使用的每页条数。问题不在查询语句里，不需要修改 WHERE、ORDER BY 或 LIMIT；请联系管理员检查该数据资源的分页设置（单页上限和默认条数）。",
		"BknBackend.Cypher.InvalidQuery.Detail.StaleMapping":                 "以下属性映射的字段已不在其数据资源的字段中，可能是数据源改了列名，或重新扫描后字段名变了（包括大小写）：{{.properties}}。请在对象类中重新映射这些属性。",

		"BknBackend.Cypher.InvalidParameter.Detail.InvalidTemporalFormat": "日期比较值无效。请使用 YYYY-MM-DD 或 YYYY-MM-DDTHH:mm:ss[.fraction]。小数秒最多 9 位。",
	},
}
