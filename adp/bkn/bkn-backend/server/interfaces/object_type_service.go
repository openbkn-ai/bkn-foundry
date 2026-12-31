// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"database/sql"
)

//go:generate mockgen -source ../interfaces/object_type_service.go -destination ../interfaces/mock/mock_object_type_service.go
type ObjectTypeService interface {
	CheckObjectTypeExistByID(ctx context.Context, knID string, branch string, otID string) (string, bool, error)
	CheckObjectTypeExistByName(ctx context.Context, knID string, branch string, otName string) (string, bool, error)
	CreateObjectTypes(ctx context.Context, tx *sql.Tx, objectTypes []*ObjectType, mode string, needCreateConceptGroupRelation bool, strictMode bool) ([]string, error)
	// CreateNewDatasets makes the Datasets a save of objectTypes asks for (ResourceInfo.CatalogID) and binds
	// the object types to them. It runs before the save, and the save's result must go through the returned
	// function, which removes the Datasets when the save failed.
	CreateNewDatasets(ctx context.Context, objectTypes []*ObjectType, mode string) (func(error) error, error)
	// PrepareImportData binds the object types an import of kn writes to data, as kn.KeepDataBindings and
	// kn.NewDatasets ask; update says that the network is stored already. It runs before the import, and the
	// import's result must go through the returned function, which removes what was created when it failed.
	PrepareImportData(ctx context.Context, kn *KN, objectTypes []*ObjectType, update bool) (func(error) error, error)
	ListObjectTypes(ctx context.Context, tx *sql.Tx, query ObjectTypesQueryParams) ([]*ObjectType, int, error)
	ListObjectTypeSummaries(ctx context.Context, tx *sql.Tx, query ObjectTypesQueryParams) ([]*ObjectType, int, error)
	GetObjectTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, otIDs []string) ([]*ObjectType, error)
	GetObjectTypeMappingSchema(ctx context.Context, knID, branch, otID string) (*ObjectTypeMappingSchema, error)
	// FilterObjectTypesForRead applies the caller's property-level visibility to public object metadata.
	FilterObjectTypesForRead(ctx context.Context, knID string, objectTypes []*ObjectType) ([]*ObjectType, error)
	UpdateObjectType(ctx context.Context, tx *sql.Tx, objectType *ObjectType, strictMode bool) error
	// UpdateDataProperties persists data properties after request validation.
	UpdateDataProperties(ctx context.Context, objectType *ObjectType, dataProperties []*DataProperty, strictMode bool) error
	DeleteObjectTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, otIDs []string) error
	// GetBoundDataset is the Dataset the object type is bound to and whether the caller can delete it
	// together with the object type; nil when it has none.
	GetBoundDataset(ctx context.Context, knID string, branch string, otID string) (*BoundDataset, error)
	// DatasetToDelete is GetBoundDataset for deleting the object type and its Dataset. It refuses when
	// the Dataset cannot be deleted.
	DatasetToDelete(ctx context.Context, knID string, branch string, otID string) (*BoundDataset, error)
	// DeleteUnusedDataset deletes, as the caller, the Dataset of an object type that has just been
	// deleted, and keeps it when something uses it by now.
	DeleteUnusedDataset(ctx context.Context, dataset *BoundDataset) *DeletedDataset
	// GetDataResourceUsages lists the object types and relation types that use the data resource and
	// that the caller may see.
	GetDataResourceUsages(ctx context.Context, resourceID string) (*DataResourceUsages, error)

	GetObjectTypeByID(ctx context.Context, tx *sql.Tx, knID string, branch string, otID string) (*ObjectType, error)
	GetAllObjectTypesByKnID(ctx context.Context, knID string, branch string) (map[string]*ObjectType, error)
	GetObjectTypeIDsByKnID(ctx context.Context, knID string, branch string) ([]string, error)
	DeleteObjectTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) error
	GetObjectTypeSampleData(ctx context.Context, knID string, branch string, otID string, query ObjectTypeSampleDataQueryParams) (*ObjectTypeSampleData, error)

	SearchObjectTypes(ctx context.Context, query *ConceptsQuery) (ObjectTypes, error)
	// SearchObjectTypeProperties finds the data properties of some object types a query is about,
	// from their property documents in the concept index.
	SearchObjectTypeProperties(ctx context.Context, query *PropertySearchQuery) (*PropertySearchResult, error)

	// Get basic object-type information without translation-dependent resources.
	GetObjectTypesMapByIDs(ctx context.Context, knID string, branch string, otIDs []string, needPropMap bool) (map[string]*ObjectType, error)

	// Write object types to the index.
	InsertDatasetData(ctx context.Context, objectTypes []*ObjectType) error

	// ValidateObjectTypes validates dependency existence only and does not persist data.
	// When batch is nil, behavior matches history (DB existence only). For full-KN / concept-group preflight, pass an index from batchindex.CollectKNFromPayload / batchindex.CollectFromConceptGroups.
	ValidateObjectTypes(ctx context.Context, knID string, branch string, objectTypes []*ObjectType, strictMode bool, batch *BatchIDIndex, mode string) error

	// CheckOverwriteDeclarations is the first step of an overwrite import and writes nothing: it records the
	// declarations the overwrite would clear in the collector of ctx (WithClearedDeclarationCollector), and the
	// definitions it would write for the network check of a deferred save (logics.WithDeferredNetworkRelations).
	CheckOverwriteDeclarations(ctx context.Context, knID string, branch string, objectTypes []*ObjectType, mode string) error
}

// PropertySearchQuery asks which data properties of some object types a query is about.
type PropertySearchQuery struct {
	KNID   string `json:"-"`
	Branch string `json:"-"`
	// Query is the question, matched against each property's name, display name, aliases and
	// comment by full text, and by vector when the default small model is enabled.
	Query string `json:"query"`
	// ObjectTypeIDs are the object types to search within; each is searched on its own.
	ObjectTypeIDs []string `json:"object_type_ids"`
	// LimitPerObject caps the properties returned for each object type.
	LimitPerObject int `json:"limit_per_object"`
}

const (
	PropertySearchDefaultLimitPerObject = 12
	PropertySearchMaxLimitPerObject     = 50
	PropertySearchMaxObjectTypes        = 50
)

// PropertySearchResult lists, per object type, the properties found, best first. An object type
// with none, including one without property documents yet, is left out.
type PropertySearchResult struct {
	Entries []*ObjectTypePropertyHits `json:"entries"`
	// Semantic is true when the search compared meanings with the query vector, and false when the
	// deployment has no default small model and the search matched words only.
	Semantic bool `json:"semantic"`
}

type ObjectTypePropertyHits struct {
	ObjectTypeID string         `json:"object_type_id"`
	Properties   []*PropertyHit `json:"properties"`
}

type PropertyHit struct {
	Name  string  `json:"name"`
	Score float64 `json:"score"`
}

// ObjectTypeMappingSchema is the field metadata needed to edit an object type's mapping.
type ObjectTypeMappingSchema struct {
	ResourceID string                   `json:"resource_id"`
	Fields     []ObjectTypeMappingField `json:"schema_definition"`
}

type ObjectTypeMappingField struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
}
