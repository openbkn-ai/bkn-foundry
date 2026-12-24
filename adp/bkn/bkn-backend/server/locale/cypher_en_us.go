// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package locale

import "github.com/openbkn-ai/bkn-foundry/comm-go/i18n"

var cypherEnUS = i18n.I18nMessages{
	Locale: i18n.AmericanEnglish,
	Messages: map[string]string{
		"BknBackend.Cypher.InvalidParameter":                             "Invalid Cypher query request. Please check the request body and query parameters.",
		"BknBackend.Cypher.SyntaxError":                                  "The Cypher query could not be parsed. Please correct the query at the reported position.",
		"BknBackend.Cypher.Unsupported":                                  "The Cypher query uses a construct this interface does not support. Please rewrite the query using the supported read-only subset.",
		"BknBackend.Cypher.InvalidQuery":                                 "The Cypher query does not match the knowledge network model. Please check the labels, relationship types and properties against the model.",
		"BknBackend.Cypher.LimitExceeded":                                "The requested LIMIT is above the maximum this interface returns. Please lower LIMIT and page through the result.",
		"BknBackend.Cypher.InternalError":                                "Failed to compile the Cypher query. Please contact the administrator.",
		"BknBackend.Cypher.QueryFailed":                                  "Failed to run the compiled query. Please retry later or contact the administrator.",
		"BknBackend.Cypher.Forbidden":                                    "The data source refused a resource the query reads. Please ask the administrator to publish the knowledge network and synchronize its proxy account, or to grant access to the resources behind these object types.",
		"BknBackend.Cypher.PropertyForbidden":                            "The query reads a property you may not read in full. Please remove the listed properties from the query or ask the administrator for full access to them.",
		"BknBackend.Cypher.ReadBudgetExceeded":                           "The query would read more rows than one execution may. Please add conditions on the nodes the pattern matches so that fewer rows are read.",
		"BknBackend.Cypher.QueryTimeout":                                 "The query did not finish within its time limit and was stopped. Please add conditions on the nodes the pattern matches so that less data is read or joined, then try again.",
		"BknBackend.Cypher.PropertyForbidden.Detail.NotFull":             "Full access is required to every property the query reads, except that a property the caller may see only masked can be returned directly, as a column of its own, and not filtered, sorted, aggregated, grouped, de-duplicated or computed with; it is not granted for: {{.properties}}.",
		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSource":         "The query reads object types stored in a dataset or an index, or in more than one data source. Such data takes the basic forms only: MATCH, OPTIONAL MATCH, WHERE, returning properties and aggregates, ORDER BY / SKIP / LIMIT, and WITH to filter after aggregating or by an earlier stage's values. CASE, coalesce, the functions round, abs, toInteger and toFloat, toUpper, toLower and toString over anything but a string property (toString also takes an integer one), totals over groups, comparing two lists, passing nodes or aggregates on to the next MATCH, and collect are not available there (returning nodes and relationships is); rewrite the query without them.",
		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSourceTooLarge": "The query reads object types stored in a dataset or an index, or in more than one data source, which are read table by table and joined; this one reads more than the limit allows or runs out of time, so narrow it with conditions.",
		"BknBackend.Cypher.InvalidParameter.Detail.CartesianProduct":     "The pattern has parts that nothing connects, and at least two of them have no condition, so the result would pair every row of one table with every row of another. Connect them with a relation type or an equality such as a.code = b.code, or add a condition to one side.",
		"BknBackend.Cypher.InvalidParameter.Detail.QueryRequired":        "query is required.",
		"BknBackend.Cypher.InvalidParameter.Detail.QueryTooLong":         "query must not exceed {{.max}} characters.",
		"BknBackend.Cypher.InvalidParameter.Detail.LimitExceeded":        "LIMIT must not exceed {{.max}}.",
		"BknBackend.Cypher.InvalidParameter.Detail.TimeoutOutOfRange":    "timeout_sec must be between 1 and {{.max}} seconds; leave it out to use the configured {{.max}} seconds.",

		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSourceTooLargeAt":   "The query reads object types stored in a dataset or an index, or in more than one data source, which are read table by table and joined. One query may read {{.limit}} rows in all, and this one passed that while reading {{.object_type}}: add a condition on {{.object_type}} (=, a comparison, IN, STARTS WITH or CONTAINS on a property that is not a date is applied before its rows are read), or on a node matched before it.",
		"BknBackend.Cypher.InvalidParameter.Detail.NonSQLSourceOptionalLink": "The query reads object types stored in a dataset or an index, or in more than one data source. Relation type {{.relation}} links its ends through a link table, which such data takes in MATCH but not in OPTIONAL MATCH: write it as a MATCH, or query the two sides separately.",
		"BknBackend.Cypher.InvalidParameter.Detail.UnfilterableProperty":     "Property {{.property}} of object type {{.objectType}} can be returned, but its data source cannot filter on it, so it cannot be used in a WHERE condition. Filter on another property, such as a key or a business identifier, or drop the condition and compare the values the query returns.",
		"BknBackend.Cypher.InvalidParameter.Detail.ConditionRejected":        "The data source rejected a condition in the query, usually a filter on a property it cannot filter on. Check the conditions in WHERE and filter on another property.",
		"BknBackend.Cypher.InvalidParameter.Detail.TooManyValues":            "The HTTP API resource bound to object type {{.objectType}} takes at most {{.limit}} values in one list, and a NOT IN, or an IN beside OR, on property {{.property}} has more. Shorten the list. An IN that stands on its own, or is joined to the other conditions with AND, may be longer.",
		"BknBackend.Cypher.InvalidParameter.Detail.SortedReadRejected":       "The data source rejected {{if .conditioned}}a condition or {{end}}the ORDER BY sort in the query, usually {{if .conditioned}}a filter or {{end}}a sort on a property it cannot {{if .conditioned}}filter or {{end}}sort on. Check {{if .conditioned}}the conditions in WHERE and {{end}}the properties in ORDER BY, and use another property.",
		"BknBackend.Cypher.InvalidParameter.Detail.StatementRejected":        "The data source rejected the query, usually because a value in a condition does not suit its column's type, such as a string compared with a date column. Retrying will not help: check the values in the conditions against the properties' types; if they agree and the query is still rejected, the data source does not support what the query writes.",
		"BknBackend.Cypher.InvalidParameter.Detail.StatementColumnMissing":   "The data source has no column that the query reads, usually because a column a property maps to was renamed or dropped at the source and the data resource has not been scanned since. Retrying will not help: scan the data resource again, then map the properties again in their object types.",
		"BknBackend.Cypher.InvalidParameter.Detail.UnsupportedViewSQLSource": "A logical view uses a source that cannot run this query as SQL. Check the view source type and Catalog.",
		"BknBackend.Cypher.InvalidParameter.Detail.ViewSourceFieldMismatch":  "A field used by a saved logical view no longer matches its source. Refresh the source metadata and review the saved view definition.",
		"BknBackend.Cypher.QueryFailed.Detail.ReadRejected":                  "The data source rejected reading {{if .objectType}}the data of object type {{.objectType}}{{else}}the link data the query reads{{end}}. The read carried no condition, so WHERE is not the cause; usually the data resource does not support the way Cypher reads it. Ask an administrator to check {{if .objectType}}the data resource bound to the object type{{else}}the data resource behind it{{end}}.",
		"BknBackend.Cypher.QueryFailed.Detail.PagingRejected":                "The HTTP API resource {{if .objectType}}bound to object type {{.objectType}}{{else}}behind the link data the query reads{{end}} refused the page size Cypher read it with. The query is not at fault: there is no need to change WHERE, ORDER BY or LIMIT. Ask an administrator to check the resource's paging settings (its page size maximum and default).",
		"BknBackend.Cypher.InvalidQuery.Detail.StaleMapping":                 "These properties map to a field their data resource no longer has, perhaps because a column was renamed at the source or a new scan changed a field's name, its case included: {{.properties}}. Map them again in their object types.",

		"BknBackend.Cypher.InvalidParameter.Detail.InvalidTemporalFormat": "The date comparison value is invalid. Use YYYY-MM-DD or YYYY-MM-DDTHH:mm:ss[.fraction]. Fractional seconds may have up to 9 digits.",
	},
}
