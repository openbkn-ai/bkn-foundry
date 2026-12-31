// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package model

// ControlledObject persists the enforcement boundary independently of the
// Enterprise implementation. A stopped policy retains the corresponding flag.
// Only an authorized release of automatic management removes this record.
type ControlledObject struct {
	ObjectTypeRef   string `gorm:"primaryKey;size:257" json:"object_type_ref"`
	RowManaged      bool   `gorm:"not null" json:"row_managed"`
	ColumnManaged   bool   `gorm:"not null" json:"column_managed"`
	BaseDenyManaged bool   `gorm:"not null;default:false;index" json:"base_deny_managed,omitempty"`
	Deleted         bool   `gorm:"not null;default:false" json:"deleted,omitempty"`
	Revision        string `gorm:"size:128;not null" json:"revision"`
	ModelVersion    string `gorm:"size:128;not null" json:"model_version"`
}

func (ControlledObject) TableName() string { return "safe_data_policy_controlled_objects" }
