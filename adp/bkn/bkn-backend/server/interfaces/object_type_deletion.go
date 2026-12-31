// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

// ObjectTypeDeletionImpact is what to know before an object type is deleted.
type ObjectTypeDeletionImpact struct {
	// RelationTypes connect the object type. It is not deleted before them.
	RelationTypes []*ObjectTypeUser `json:"relation_types"`
	ActionTypes   []*ObjectTypeUser `json:"action_types"`
	// Dataset is nil when the object type has none, or none that the caller may know of.
	Dataset *BoundDataset `json:"dataset,omitempty"`
}

// ObjectTypeUser is a relation type or an action type that names an object type.
type ObjectTypeUser struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// BlocksDeletion says that the object type is not deleted before it.
	BlocksDeletion bool `json:"blocks_deletion"`
}

// Why a Dataset cannot be deleted together with its object type.
const (
	DatasetKeptForbidden    = "forbidden"
	DatasetKeptPlatformData = "platform_data"
	DatasetKeptInUse        = "in_use"
	// DatasetKeptFailed is the answer after the object type is deleted: the Dataset's deletion failed.
	DatasetKeptFailed = "failed"
)

// BoundDataset is the Dataset an object type is bound to.
type BoundDataset struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	CatalogID   string `json:"catalog_id,omitempty"`
	CatalogName string `json:"catalog_name,omitempty"`
	// RowCount is nil when the caller may not see the Dataset itself, or when it could not be counted.
	RowCount *int64 `json:"row_count,omitempty"`
	// Deletable says that the Dataset can be deleted together with the object type, KeptReason why not.
	Deletable  bool   `json:"deletable"`
	KeptReason string `json:"kept_reason,omitempty"`
	// Usages are the others that use the Dataset, the object type in other versions included.
	Usages *DataResourceUsages `json:"usages"`
}

// DataResourceUsages are the object types and relation types, in all networks and versions, that
// read their data from a data resource.
type DataResourceUsages struct {
	Entries []*DataResourceUsage `json:"entries"`
	// HasHidden says that there are more, which the caller may not see.
	HasHidden bool `json:"has_hidden"`
}

type DataResourceUsage struct {
	// Kind is object_type or relation_type.
	Kind   string `json:"kind"`
	KNID   string `json:"kn_id"`
	KNName string `json:"kn_name"`
	Branch string `json:"branch"`
	ID     string `json:"id"`
	Name   string `json:"name"`
}

// DeletedDataset is what became of the Dataset of an object type deleted with delete_dataset=true.
type DeletedDataset struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Deleted    bool   `json:"deleted"`
	KeptReason string `json:"kept_reason,omitempty"`
}
