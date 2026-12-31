// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

const (
	MaxDataPermissionObjects             = 100
	MaxDataPermissionPropertiesPerObject = 1000
	MaxDataPermissionProperties          = 10000
)

type DataPermissionsRequestItem struct {
	PropertyLevelsRequestItem
	ModelVersion string `json:"model_version"`
}

type DataPermissionsRequest struct {
	AccessorID             string                       `json:"accessor_id"`
	Items                  []DataPermissionsRequestItem `json:"items"`
	ExpectedDecisionDigest string                       `json:"expected_decision_digest,omitempty"`
}

type DataPolicyControl struct {
	ObjectTypeRef string `json:"object_type_ref"`
	RowManaged    bool   `json:"row_managed"`
	ColumnManaged bool   `json:"column_managed"`
	Revision      string `json:"revision"`
	ModelVersion  string `json:"model_version"`
}

type DataPermissionsEntry struct {
	RowFilterDecisionEntry
	Properties []PropertyAccessDecision `json:"properties"`
	BaseLevel  PropertyAccessLevel      `json:"base_level"`
	Control    *DataPolicyControl       `json:"control,omitempty"`
}

type DataPermissionsResponse struct {
	Entries        []DataPermissionsEntry `json:"entries"`
	DecisionDigest string                 `json:"decision_digest"`
}

type DataPermissionsAccess interface {
	ResolveDataPermissions(context.Context, DataPermissionsRequest) (DataPermissionsResponse, error)
}

type DataPermissionsService interface {
	ResolveDataPermissions(context.Context, []DataPermissionsRequestItem, string) (DataPermissionsResponse, error)
}

// DataPolicyModelVersion binds the actual model used by a query to its
// published permission mapping. Runtime index status is excluded; the source
// resource, mapped field definitions, types and mask rules are included.
func DataPolicyModelVersion(ctx context.Context, object ObjectType) (string, error) {
	pin := KNVersionPinFromContext(ctx)
	if pin.UsesCallerIdentity() {
		return "", nil
	}
	return DataPolicyModelVersionForToken(pin.Token(), object)
}

// DataPolicyModelVersionForToken is shared with the in-process BKN query
// implementation, which already resolves the actual running model branch.
func DataPolicyModelVersionForToken(token string, object ObjectType) (string, error) {
	type propertyModel struct {
		Name      string
		Type      string
		FieldName string
		FieldType string
		MaskRule  any
	}
	properties := make([]propertyModel, 0, len(object.DataProperties))
	for _, property := range object.DataProperties {
		properties = append(properties, propertyModel{property.Name, property.Type, property.MappedField.Name, property.MappedField.Type, property.MaskRule})
	}
	sort.Slice(properties, func(i, j int) bool { return properties[i].Name < properties[j].Name })
	raw, err := json.Marshal(struct {
		Version     string
		ObjectID    string
		CreateTime  int64
		DataSource  *ResourceInfo
		Properties  []propertyModel
		PrimaryKeys []string
		DisplayKey  string
	}{token, object.OTID, object.CreateTime, object.DataSource, properties, object.PrimaryKeys, object.DisplayKey})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}
