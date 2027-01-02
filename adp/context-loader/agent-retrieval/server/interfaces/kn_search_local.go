// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

// Package interfaces defines interfaces for knowledge network search (local implementation)
package interfaces

import "context"

// ==================== Request Structures ====================

// KnSearchLocalRequest Knowledge network search local request.
type KnSearchLocalRequest struct {
	// Header Fields
	AccountID   string `json:"-" header:"x-account-id"`
	AccountType string `json:"-" header:"x-account-type"`

	// Request Body
	Query           string                   `json:"query" validate:"required"`
	KnID            string                   `json:"kn_id" validate:"required"`
	RetrievalConfig *KnSearchRetrievalConfig `json:"retrieval_config,omitempty"`
	OnlySchema      bool                     `json:"only_schema" default:"false"`
	EnableRerank    bool                     `json:"enable_rerank" default:"true"`
	// RerankModel overrides the relation fine-ranking small model; empty falls back
	// to the deployment default (config.concept_search_config.rerank_model).
	RerankModel string `json:"rerank_model,omitempty"`
	// IncludeColumns adds each data property's physical column name (mapped_field)
	// to the response. Off by default to keep responses compact.
	IncludeColumns bool `json:"include_columns" default:"false"`
	// IndexOpsOnly See SearchSchemaReq field of the same name.
	IndexOpsOnly bool `json:"-"`
	// EnumQuery looks up enum items by display name or code. See SearchSchemaReq.
	EnumQuery string `json:"enum_query,omitempty"`
}

// KnSearchRetrievalConfig recall configuration parameters.
type KnSearchRetrievalConfig struct {
	ConceptRetrieval          *KnSearchConceptRetrievalConfig          `json:"concept_retrieval,omitempty"`
	SemanticInstanceRetrieval *KnSearchSemanticInstanceRetrievalConfig `json:"semantic_instance_retrieval,omitempty"`
	PropertyFilter            *KnSearchPropertyFilterConfig            `json:"property_filter,omitempty"`
}

// KnSearchConceptRetrievalConfig concept recall configuration parameters.
type KnSearchConceptRetrievalConfig struct {
	ConceptGroups []string `json:"concept_groups,omitempty"`
	// ObjectTypes / ExcludeObjectTypes scope recall to (or away from) the given object type ids.
	// Both are applied to the candidate pool *before* relevance ranking and the TopK cut: filtering
	// afterwards would silently drop a pinned object type that happened to rank below TopK.
	ObjectTypes           []string `json:"object_types,omitempty"`
	ExcludeObjectTypes    []string `json:"exclude_object_types,omitempty"`
	TopK                  int      `json:"top_k" default:"10"`
	IncludeSampleData     *bool    `json:"include_sample_data" default:"false"`
	SchemaBrief           *bool    `json:"schema_brief" default:"false"`
	CoarseObjectLimit     int      `json:"coarse_object_limit" default:"2000"`
	CoarseRelationLimit   int      `json:"coarse_relation_limit" default:"300"`
	EnablePropertyBrief   *bool    `json:"enable_property_brief" default:"true"`
	PerObjectPropertyTopK int      `json:"per_object_property_top_k" default:"8"`
	GlobalPropertyTopK    int      `json:"global_property_top_k" default:"30"`
	// ObjectRerankCandidateLimit caps how many object types the concept rerank call carries, best
	// coarse score first. It bounds one model call, not the response: everything below the cut keeps
	// its place in the schema, it just cannot outrank a reranked object type. 0 turns object
	// reranking off and leaves object types on the coarse BM25/kNN score.
	//
	// Deliberately not on the wire: retrieval_config is documented as a compatibility shim that
	// absorbs only top_k and schema_brief, so a caller-settable field here would advertise a knob
	// the contract says does nothing. It is a safety cap for pathological networks, not a tunable.
	ObjectRerankCandidateLimit int `json:"-" default:"200"`
}

// KnSearchSemanticInstanceRetrievalConfig semantic instance recall configuration parameters.
type KnSearchSemanticInstanceRetrievalConfig struct {
	InitialCandidateCount             int     `json:"initial_candidate_count" default:"50"`
	PerTypeInstanceLimit              int     `json:"per_type_instance_limit" default:"5"`
	MaxSemanticSubConditions          int     `json:"max_semantic_sub_conditions" default:"10"`
	SemanticFieldKeepRatio            float64 `json:"semantic_field_keep_ratio" default:"0.2"`
	SemanticFieldKeepMin              int     `json:"semantic_field_keep_min" default:"5"`
	SemanticFieldKeepMax              int     `json:"semantic_field_keep_max" default:"15"`
	SemanticFieldRerankBatchSize      int     `json:"semantic_field_rerank_batch_size" default:"128"`
	MinDirectRelevance                float64 `json:"min_direct_relevance" default:"0.3"`
	EnableGlobalFinalScoreRatioFilter *bool   `json:"enable_global_final_score_ratio_filter" default:"true"`
	GlobalFinalScoreRatio             float64 `json:"global_final_score_ratio" default:"0.25"`
	ExactNameMatchScore               float64 `json:"exact_name_match_score" default:"0.85"`

	// EnableKnnInstanceRetrieval controls whether instance recall sends vector conditions. Close and leave only the full text:
	// Vectors can be recalled across languages and phrases, but each knn sub-condition must vectorize the query word once. This is.
	// The only part of the link where pay-per-view is also pay-per-view.
	EnableKnnInstanceRetrieval *bool `json:"enable_knn_instance_retrieval" default:"true"`
	// MaxKnnSubConditionsPerType limits how many vector conditions a single object type can send.
	// Multiple text fields in the same line each send knn once. The recall gain is very small, but the cost is linear superposition. By default, only.
	// The first field.
	MaxKnnSubConditionsPerType int `json:"max_knn_sub_conditions_per_type" default:"1"`

	// EnableRRFFusion controls whether instance recall splits knn and match into two queries, and then performs RRF fusion based on ranking.
	// Turn off the old path that returns a single OR query: the knn score (0~1) and BM25 score (no upper bound) on that path are.
	// OpenSearch adds directly, BM25 is always dominant, and vector hits cannot even enter the candidate set. Reserved only for escape doors.
	// Expansion by spellings needs the fused path: with false the question is not expanded, whatever
	// spelling_expansion says.
	EnableRRFFusion *bool `json:"enable_rrf_fusion" default:"true"`
	// RRFK RRF fusion constant k: score = Σ 1/(k + rank). The larger k is, the smoother it is (between the top rankings of each channel.
	// The gap is reduced), 60 is a common value in literature and industry, and does not need to be readjusted across knowledge networks.
	RRFK int `json:"rrf_k" default:"60"`
	// KnnWeight: The weight of the vector channel in the fusion, 0~1, default 0.5 (equal weight, bit by bit equivalent to without weight).
	// The full text channel takes 1-KnnWeight: the absolute magnitude of the ranking does not affect the sorting, only the **proportion** of the two channels is meaningful.
	// So one number is enough and there is no need for two independent weights.
	//
	// 1 = only trust vectors, 0 = only trust full text. When is it worth biasing: BM25 word segmentation on Chinese short names and cross-language expressions.
	// Less effective, vectors are more reliable; the opposite is true for numbered/encoded fields.
	//
	// Cost: The partial weight will break the cross-object type anchor point of "the first position of any channel is always 1.0" - after increasing the vector weight,
	// Object classes without vector fields are suppressed overall. That is the **semantically correct** result of the caller's declared preference,
	// Not a bug, but because of this the default must remain 0.5.
	KnnWeight *float64 `json:"knn_weight,omitempty" default:"0.5"`

	// InstanceRerankMode fine ranking switch: off / shadow / on.
	//
	// The first-level RRF only reconciles rankings and cannot determine semantic differences such as "arrears" and "repayments", and rankings are not expressible.
	// There is no absolute correlation - the first number is always 1.0, even if it has no correlation. cross-encoder combines query with document.
	// Spelling the same sequence into attention is just to make up for this grid.
	//
	// The default is off: one more model call, the delay increases by 100~400ms, and it is normal that the reranker is not registered in the customer environment.
	// shadow returns the fusion sequence as usual, but adjusts the model once more and records the difference between the two sequences for pre-default evidence collection.
	InstanceRerankMode string `json:"instance_rerank_mode" default:"off"`
	// InstanceRerankModel overrides fine-ranking small model names; leave blank to use the default reranker configured by model management (#842).
	InstanceRerankModel string `json:"instance_rerank_model,omitempty"`
	// MinObjectTypeScoreRatio drops an object type from instance recall when concept recall scored it
	// below this fraction of the best-scoring object type in the same recall. 0 (the default) keeps
	// every object type concept recall selected.
	//
	// Relative rather than absolute because the score comes from BKN's own concept search and carries
	// no fixed scale; relative to the best of the same pass is the one comparison it supports. The
	// best-scoring object type is always kept, so the filter can narrow a query but never empty it.
	MinObjectTypeScoreRatio float64 `json:"min_object_type_score_ratio,omitempty"`
	// ObjectTypeConcurrency caps how many object types are queried at once. Each one costs at least
	// one downstream query, and with a vector channel it also costs one embedding call, so a serial
	// walk made latency the sum of every object type's round trip.
	//
	// Bounded rather than unbounded: the fan-out lands on ontology-query, OpenSearch and the embedding
	// model, and a query that recalled twenty object types would otherwise open twenty concurrent
	// conversations with each of them.
	ObjectTypeConcurrency int `json:"object_type_concurrency" default:"6"`
	// MinRerankerScore drops instances the reranker scored below it. A request may override the
	// deployment-calibrated value; 0 means "take the deployment's", and a deployment value of 0 leaves
	// the gate off. Setting it implies reranking: a relevance gate without the model has nothing to
	// judge with.
	MinRerankerScore float64 `json:"min_reranker_score,omitempty"`
	// RerankTopN The number of candidates entering the refined ranking. Fine rowing is O(N) times forward and must have an upper bound.
	RerankTopN int `json:"rerank_top_n" default:"50"`
	// RerankFieldCharLimit The truncated length of a single field into refined text.
	// mf-model-api will silently cut a single document to 4000 characters. If there is no limit on long fields, the tail fields will not participate in scoring.
	RerankFieldCharLimit int `json:"rerank_field_char_limit" default:"200"`

	// SpellingExpansion turns expansion by spellings on or off. It only acts when a spelling source
	// is registered and licensed (spellingsource) and the question mentions one of its terms; with
	// no source the request is exactly what it was before expansion existed. Off is for comparing
	// against the unexpanded answer. It needs enable_rrf_fusion: with fusion off nothing is expanded.
	// An expanded object type keeps at least half of per_type_instance_limit (rounded up) for rows
	// the question's own queries found.
	SpellingExpansion *bool `json:"spelling_expansion,omitempty" default:"true"`
	// SpellingMatchOperation is the full-text operator of the spelling channels: match_phrase
	// (default) or match. match analyzes a bare spelling like a sentence, so on a Chinese index
	// that splits by character a spelling such as 光伏组件 also finds rows that hold only one of its
	// characters; match_phrase keeps the characters together.
	SpellingMatchOperation string `json:"spelling_match_operation,omitempty" default:"match_phrase"`
	// MaxSpellings bounds the spellings queried for one request, across all terms. Each spelling
	// is one more query per object type that has a full-text field.
	MaxSpellings int `json:"max_spellings,omitempty" default:"10"`
	// MaxSpellingsPerGroup bounds the spellings of one term.
	MaxSpellingsPerGroup int `json:"max_spellings_per_group,omitempty" default:"5"`
	// SpellingQueryConcurrency caps how many spelling queries of one request run at once, apart
	// from ObjectTypeConcurrency: ten spellings across six object types would otherwise open sixty
	// concurrent queries against ontology-query.
	SpellingQueryConcurrency int `json:"spelling_query_concurrency,omitempty" default:"8"`
}

// KnSearchPropertyFilterConfig instancepropertyfilterconfiguration.
type KnSearchPropertyFilterConfig struct {
	MaxPropertiesPerInstance int   `json:"max_properties_per_instance" default:"20"`
	MaxPropertyValueLength   int   `json:"max_property_value_length" default:"500"`
	EnablePropertyFilter     *bool `json:"enable_property_filter" default:"true"`
}

// ==================== Response Structures ====================

// KnSearchLocalResponse Knowledge network retrieves local response.
type KnSearchLocalResponse struct {
	ObjectTypes   []*KnSearchObjectType   `json:"object_types,omitempty"`
	RelationTypes []*KnSearchRelationType `json:"relation_types,omitempty"`
	Nodes         []*KnSearchNode         `json:"nodes,omitempty"`
	Message       string                  `json:"message,omitempty"`
	// Expansion reports the spellings instance recall searched; absent when it searched none.
	Expansion *KnSearchSpellingExpansion `json:"expansion,omitempty"`
	// Extra holds the concept lists an extension contributes (see ExtraConcepts).
	Extra ExtraConcepts `json:"-"`
}

// KnSearchObjectType object type (local response shape)
type KnSearchObjectType struct {
	ConceptType    string                  `json:"concept_type,omitempty"`
	ConceptID      string                  `json:"concept_id"`
	ConceptName    string                  `json:"concept_name"`
	Aliases        []string                `json:"aliases,omitempty"`
	Comment        string                  `json:"comment,omitempty"`
	Tags           []string                `json:"tags,omitempty"`
	DataSource     *ResourceInfo           `json:"data_source,omitempty"`
	DataProperties []*KnSearchDataProperty `json:"data_properties,omitempty"`
	// OmittedDataProperties names, in definition order, the data properties search_schema left
	// out of data_properties for a wide object type (field_scope=relevant); get_object_types
	// with fields returns their definitions. DataPropertiesTotal counts every data property and
	// is set with it.
	OmittedDataProperties []string `json:"omitted_data_properties,omitempty"`
	DataPropertiesTotal   int      `json:"data_properties_total,omitzero"`
	// KeyProperties are the primary keys, which a narrowed object type keeps in full. Brief mode
	// drops primary_keys from the response, so they are carried here, off the wire.
	KeyProperties []string `json:"-"`
	// IndexOperations is the index-derived operator list shared by this object type's indexed
	// properties, lifted here so it is not repeated on every one of them. A property that has
	// it carries indexed=true instead of its own condition_operations; a property whose
	// capability differs keeps condition_operations inline. Set on the MCP surface only.
	IndexOperations      []KnOperationType              `json:"index_operations,omitempty"`
	LogicProperties      []*KnSearchLogicProperty       `json:"logic_properties,omitempty"`
	PrimaryKeys          []string                       `json:"primary_keys,omitempty"`
	SampleData           map[string]any                 `json:"sample_data,omitempty"`
	EffectivePermissions map[string]PropertyAccessLevel `json:"effective_permissions,omitempty"`
	// Lifecycle is omitted while the object type is active. Recall leaves deprecated object types
	// out, so it shows on one the caller pinned by id, saying what replaces it.
	Lifecycle *Lifecycle `json:"lifecycle,omitempty"`
	// Status is "no_data" on an object type bound to no data, which has no instances to read.
	Status ObjectTypeMark `json:"status,omitempty"`
	// Score is concept recall's relevance score for this object type, kept off the wire (json:"-").
	//
	// It exists so instance recall can skip object types the query has nothing to do with, before
	// paying a downstream query for them. It is not a response field: it is comparable only within
	// one concept recall (BKN scores the whole candidate set in one pass), which is exactly the scope
	// that uses it, and publishing it would invite comparisons across queries that do not hold.
	Score float64 `json:"-"`
	// SearchCapabilitiesUnknown records that bkn-backend could not determine which properties can
	// be searched (the bound resource's metadata was unavailable), kept off the wire (json:"-").
	// Instance recall uses it to tell "could not search this object type" apart from "no match".
	SearchCapabilitiesUnknown bool `json:"-"`
}

// KnSearchDataProperty data property (local response shape)
type KnSearchDataProperty struct {
	Name string `json:"name,omitempty"`
	// Column is the physical column name (from mapped_field) in the object type's
	// data resource. It can differ from Name
	// (logical), and one resource may back several object types with different
	// logical names. Only populated when the request sets include_columns=true.
	Column string `json:"column,omitempty"`
	// DisplayName is only set on an object type without data.
	DisplayName         string            `json:"display_name,omitempty"`
	Comment             string            `json:"comment,omitempty"`
	Type                string            `json:"type,omitempty"`
	ConditionOperations []KnOperationType `json:"condition_operations,omitempty"`
	// Indexed says this property supports the operators its object type publishes as
	// index_operations. It stands in for repeating that list on every indexed property.
	Indexed bool `json:"indexed,omitzero"`
	// Filterable is only ever false: the property can be returned but its data source
	// refuses a condition on it, so no comparison operator applies. Absent means the
	// property filters as its type suggests. See OnlyUnfilterable.
	Filterable *bool `json:"filterable,omitempty"`
	// BKN spec 3.0 property declarations (SPECIFICATION.md §6.8). Each is omitted when the
	// property does not declare it; brief mode keeps only semantic. unit, crs and timezone come
	// from the property's constraints.
	Aliases  []string `json:"aliases,omitempty"`
	Semantic string   `json:"semantic,omitempty"`
	Required bool     `json:"required,omitzero"`
	Unit     string   `json:"unit,omitempty"`
	CRS      string   `json:"crs,omitempty"`
	Timezone string   `json:"timezone,omitempty"`
	// ValueType names the enum value type the property takes its values from (SPECIFICATION.md
	// §16). Enum lists its items when the enum is expanded, or the items enum_query matched when
	// it is not; EnumCount says how many items there are whenever Enum is not all of them.
	// EnumMatchCount says how many items enum_query matched when Enum lists only the first of them.
	ValueType      string              `json:"value_type,omitempty"`
	Enum           []*KnSearchEnumItem `json:"enum,omitempty"`
	EnumCount      int                 `json:"enum_count,omitzero"`
	EnumMatchCount int                 `json:"enum_match_count,omitzero"`
}

// OnlyUnfilterable keeps a filterable switch only when it is off. A property that can be
// filtered is the default an agent assumes from its type, so saying so on every property
// would only add bytes; the switch that is off is the one an agent cannot infer.
func OnlyUnfilterable(filterable *bool) *bool {
	if filterable == nil || *filterable {
		return nil
	}
	off := false
	return &off
}

// KnSearchEnumItem is one enum item of a property's value type. A deprecated item stays listed:
// stored data still holds it.
type KnSearchEnumItem struct {
	Value      string `json:"value"`
	Display    string `json:"display"`
	Deprecated bool   `json:"deprecated,omitzero"`
}

// KnSearchLogicProperty logic property (local response shape)
type KnSearchLogicProperty struct {
	Name       string              `json:"name,omitempty"`
	Comment    string              `json:"comment,omitempty"`
	Type       string              `json:"type,omitempty"`
	DataSource map[string]any      `json:"data_source,omitempty"`
	Parameters []PropertyParameter `json:"parameters,omitempty"`
}

// KnSearchRelationType relation type (local response shape)
type KnSearchRelationType struct {
	ConceptType        string   `json:"concept_type,omitempty"`
	ConceptID          string   `json:"concept_id"`
	ConceptName        string   `json:"concept_name"`
	Aliases            []string `json:"aliases,omitempty"`
	Comment            string   `json:"comment,omitempty"`
	SourceObjectTypeID string   `json:"source_object_type_id"`
	TargetObjectTypeID string   `json:"target_object_type_id"`

	// BKN spec 3.0 relation declarations (SPECIFICATION.md §7.6), each omitted when undeclared.
	// required and characteristics come from the relation's constraints; importance is omitted
	// when primary, lifecycle when active.
	ReverseName     string                  `json:"reverse_name,omitempty"`
	Cardinality     string                  `json:"cardinality,omitempty"`
	Required        []string                `json:"required,omitempty"`
	Characteristics []string                `json:"characteristics,omitempty"`
	Importance      string                  `json:"importance,omitempty"`
	Verification    string                  `json:"verification,omitempty"`
	Lifecycle       *Lifecycle              `json:"lifecycle,omitempty"`
	DataProperties  []*KnSearchDataProperty `json:"data_properties,omitempty"`
	// Status is "no_mapping" on a relation that is not mapped to data yet, which no query can follow.
	Status string `json:"status,omitempty"`
	// Fallback is the relation's fallback path with the rule for using it. A fallback path does
	// not appear in the response on its own: it comes with its primary relation.
	Fallback *KnSearchRelationFallback `json:"fallback,omitempty"`
}

// KnSearchRelationFallback is the fallback path paired with a primary relation in search_schema.
type KnSearchRelationFallback struct {
	RelationID   string `json:"relation_id"`
	RelationName string `json:"relation_name,omitempty"`
	Comment      string `json:"comment,omitempty"`
	Verification string `json:"verification,omitempty"`
	// Status is "no_mapping" on a path that is not mapped to data yet. Rule is then left out: it
	// would send a query along a path that cannot serve one.
	Status string `json:"status,omitempty"`
	Rule   string `json:"rule,omitempty"`
}

// KnSearchNode node (semantic instance) in local response
type KnSearchNode struct {
	ObjectTypeID     string         `json:"object_type_id"`
	ObjectTypeName   string         `json:"object_type_name,omitempty"`
	InstanceName     string         `json:"instance_name,omitempty"`
	UniqueIdentities map[string]any `json:"unique_identities,omitempty"`
	Properties       map[string]any `json:"properties,omitempty"`
	// Rank is the 1-based position of this row in the returned list, and it is the only field a caller
	// should order by. Which score decided that position depends on the request (fusion, or the reranker
	// when one ran), so re-sorting by any single score field can silently produce a different order.
	Rank int `json:"rank,omitzero"`
	// Score is the fused rank score: sum over channels of weight/(k+rank+1), normalized by 2(k+1) so
	// that "first place in one channel" is 1.0 and "first place in both" is 2.0. It expresses agreement
	// between channels, not absolute relevance — a channel's top row scores 1.0 even when the whole
	// object type is unrelated to the query.
	//
	// On the local-fallback path it carries the heuristic tiers instead, on a different scale (0~0.85);
	// HeuristicScore is then also set, so a caller can tell which scale it is reading.
	//
	// **Without omitempty**: 0 is a meaningful value, and omitting the field would make "no such field"
	// indistinguishable from "scored zero".
	Score float64 `json:"score"`
	// RecallScore is the raw recall-phase _score, kept off the wire (json:"-").
	//
	// It stays as an internal working value — channel-level ratio pruning, duplicate merging and
	// same-score tie-breaking all read it — but it is lossy as an output: when both channels recall the
	// same row it keeps only the larger raw score, and BM25 is unbounded while cosine similarity is
	// 0~1, so the vector evidence is the one that always disappeared. BM25Score and KnnScore replace it
	// for callers, each saying which channel its number came from.
	RecallScore float64 `json:"-"`
	// BM25Score is the full-text channel's raw OpenSearch _score. Unbounded, and it shifts with corpus
	// size, document length and query length, so it is evidence for reading a result, never a threshold
	// to compare across queries or knowledge networks.
	BM25Score *float64 `json:"bm25_score,omitempty"`
	// KnnScore is the vector channel's similarity, 0~1 under a fixed embedding model. This is the one
	// raw score that is roughly comparable across queries.
	KnnScore *float64 `json:"knn_score,omitempty"`
	// RerankerScore is the cross-encoder's relevance judgement, 0~1. Present only when a reranker ran and
	// scored this row; rows past the rerank window keep their fusion order and carry no such score.
	// Its presence is also the only way to tell a real rerank from a silent degrade to fusion order.
	RerankerScore *float64 `json:"reranker_score,omitempty"`
	// HeuristicScore is the local fallback score (0/0.3/0.5/0.85 tiers) used when no channel returned an
	// index _score, so ranks are meaningless. Present only on that path; it does not share a scale with
	// RRFScore.
	HeuristicScore *float64 `json:"heuristic_score,omitempty"`
	// MatchedSpellings are the spellings whose own queries found this row, in the order they were
	// searched. Present only when the question was expanded and a spelling query found the row; a
	// row the question's own channels found as well keeps their scores beside it.
	MatchedSpellings []string `json:"matched_spellings,omitempty"`
}

// KnSearchSpellingExpansion says how instance recall expanded a question by the spellings of the
// terms it mentions: which spellings it searched, and what that cost.
type KnSearchSpellingExpansion struct {
	// Groups are the terms the question mentions, with the spellings searched for each.
	Groups []*KnSearchSpellingGroup `json:"groups"`
	// Operation is the full-text operator the spelling queries used.
	Operation string `json:"operation"`
	// OmittedSpellings counts spellings left out by max_spellings and max_spellings_per_group.
	OmittedSpellings int `json:"omitted_spellings,omitempty"`
	// ExtraQueries counts the downstream queries the spellings added, retries with match included.
	ExtraQueries int `json:"extra_queries"`
	// FailedQueries counts spelling queries that failed; their spellings found nothing.
	FailedQueries int `json:"failed_queries,omitempty"`
	// FailedSpellings are the spellings with a failed query on at least one object type, so the
	// answer may miss rows written that way.
	FailedSpellings []string `json:"failed_spellings,omitempty"`
	// UnfinishedQueries counts spelling queries cut off by the request's shared deadline for them
	// (or by the request ending): the answer uses the spelling queries that came back in time.
	UnfinishedQueries int `json:"unfinished_queries,omitempty"`
	// FallbackObjectTypes are the object types whose connector refused the operation, so that their
	// spelling queries were run with match instead.
	FallbackObjectTypes []string `json:"fallback_object_types,omitempty"`
	// LookupMs is how long the spelling source took to answer.
	LookupMs int64 `json:"lookup_ms"`
	// ElapsedMs is the wall time of instance recall with the spelling queries in it.
	ElapsedMs int64 `json:"elapsed_ms"`
}

// KnSearchSpellingGroup is one term of an expansion.
type KnSearchSpellingGroup struct {
	// Matched is the spelling found in the question.
	Matched string `json:"matched"`
	// Standard is the term's standard name.
	Standard string `json:"standard"`
	// Spellings are the spellings searched for this term, standard name first.
	Spellings []string `json:"spellings"`
}

// ==================== Internal Structures ====================

// KnSearchConceptResult concept retrieval result (internal)
type KnSearchConceptResult struct {
	ObjectTypes   []*KnSearchObjectType
	RelationTypes []*KnSearchRelationType
	// Extra holds the concept lists the registered concept kinds recalled.
	Extra ExtraConcepts
	// UnmatchedObjectTypes lists the ids from the caller's object_types allow list that match no
	// object type in this knowledge network. Carried out of concept retrieval so the caller can be
	// told "these ids do not exist" instead of being handed a bare empty result.
	UnmatchedObjectTypes []string
	// SchemaUnavailableObjectTypes lists the object types whose schema read gave
	// no answer in time. They are kept with no properties, and the caller is told
	// so instead of reading them as object types that have none.
	SchemaUnavailableObjectTypes []string
}

// KnSearchSemanticInstanceResult semantic instance retrieval result (internal)
type KnSearchSemanticInstanceResult struct {
	Nodes     []*KnSearchNode
	Message   string
	Expansion *KnSearchSpellingExpansion
}

// ==================== Service Interface ====================

// IKnSearchLocalService kn_search local service interface
type IKnSearchLocalService interface {
	// Search Knowledge network retrieval (local implementation)
	Search(ctx context.Context, req *KnSearchLocalRequest) (*KnSearchLocalResponse, error)
}
