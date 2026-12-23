// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"fmt"
	"strings"

	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/condition"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/vega_backend"
)

// The concept index holds one document per data property besides the one per object type, so a
// search can tell which properties of a wide object type a question is about. A property document
// exists only to be found: the definition stays with the object type, and a search reads back
// names and scores. It reuses columns the index already has, so the index schema, and with it the
// dataset an upgrade would otherwise rebuild, stays as it is:
//
//	module_type     data_property
//	id              <object type id>/<property name>
//	object_type_id  the object type the property belongs to
//	kn_id, branch   those of the object type
//	name            the property name
//	detail          the display name and the aliases, one per line
//	comment         the property comment
//	update_time     the object type's update_time, which the concept syncer compares
//	_vector         the embedding of name, display name, aliases and comment, when the default
//	                small model is enabled
//
// Logic properties get no document: an object type has few of them and a search keeps them all.

// EmbedFunc returns one vector per text, in order. A nil EmbedFunc writes documents without
// vectors, which a search then finds by full text only.
type EmbedFunc func(ctx context.Context, texts []string) ([]*cond.VectorResp, error)

// PropertyDocumentID is the id the property document of one data property is stored under.
func PropertyDocumentID(knID, branch, otID, property string) string {
	return interfaces.GenerateConceptDocuemtnID(knID, interfaces.MODULE_TYPE_DATA_PROPERTY,
		propertyConceptID(otID, property), branch)
}

// propertyConceptID joins the object type and the property with a dot, which neither may hold:
// the id ends up in the path of the Vega document URL, where a slash would split it.
func propertyConceptID(otID, property string) string {
	return otID + "." + property
}

// propertyIndexText is the text a property document is embedded from.
func propertyIndexText(property *interfaces.DataProperty) string {
	parts := []string{property.Name}
	if property.DisplayName != "" && property.DisplayName != property.Name {
		parts = append(parts, property.DisplayName)
	}
	parts = append(parts, property.Aliases...)
	if property.Comment != "" {
		parts = append(parts, property.Comment)
	}
	return strings.Join(parts, "\n")
}

// propertyIndexDetail holds the other names of a property, which full text searches with the
// name and the comment.
func propertyIndexDetail(property *interfaces.DataProperty) string {
	names := make([]string, 0, len(property.Aliases)+1)
	if property.DisplayName != "" && property.DisplayName != property.Name {
		names = append(names, property.DisplayName)
	}
	names = append(names, property.Aliases...)
	return strings.Join(names, "\n")
}

// propertyDocuments builds the property documents of one object type. vectors is nil or holds
// one vector per data property, in order.
func propertyDocuments(objectType *interfaces.ObjectType, properties []*interfaces.DataProperty,
	vectors [][]float32) ([]interfaces.DatasetDocument, error) {
	documents := make([]interfaces.DatasetDocument, 0, len(properties))
	for i, property := range properties {
		docID := PropertyDocumentID(objectType.KNID, objectType.Branch, objectType.OTID, property.Name)
		document, err := vega_backend.NewDatasetDocument(docID, map[string]any{
			"module_type":    interfaces.MODULE_TYPE_DATA_PROPERTY,
			"id":             propertyConceptID(objectType.OTID, property.Name),
			"object_type_id": objectType.OTID,
			"kn_id":          objectType.KNID,
			"branch":         objectType.Branch,
			"name":           property.Name,
			"detail":         propertyIndexDetail(property),
			"comment":        property.Comment,
			"update_time":    objectType.UpdateTime,
		})
		if err != nil {
			return nil, fmt.Errorf("build property document %q: %w", docID, err)
		}
		if vectors != nil {
			document.Document["_vector"] = vectors[i]
		}
		documents = append(documents, document)
	}
	return documents, nil
}

// indexedProperties lists the data properties of an object type that get a document.
func indexedProperties(objectType *interfaces.ObjectType) []*interfaces.DataProperty {
	properties := make([]*interfaces.DataProperty, 0, len(objectType.DataProperties))
	for _, property := range objectType.DataProperties {
		if property != nil && property.Name != "" {
			properties = append(properties, property)
		}
	}
	return properties
}

// propertyDocumentsFilter selects the property documents of some object types of one branch.
func propertyDocumentsFilter(knID, branch string, otIDs []string) map[string]any {
	return map[string]any{
		"operation": "and",
		"sub_conditions": []map[string]any{
			{"field": "kn_id", "operation": "==", "value": knID, "value_from": "const"},
			{"field": "branch", "operation": "==", "value": branch, "value_from": "const"},
			{"field": "module_type", "operation": "==", "value": interfaces.MODULE_TYPE_DATA_PROPERTY, "value_from": "const"},
			{"field": "object_type_id", "operation": "in", "value": otIDs, "value_from": "const"},
		},
	}
}

type knBranch struct{ knID, branch string }

// groupByBranch groups object types by the network branch they belong to, keeping their order.
func groupByBranch(objectTypes []*interfaces.ObjectType) ([]knBranch, map[knBranch][]*interfaces.ObjectType) {
	order := []knBranch{}
	groups := map[knBranch][]*interfaces.ObjectType{}
	for _, objectType := range objectTypes {
		if objectType == nil {
			continue
		}
		key := knBranch{objectType.KNID, objectType.Branch}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], objectType)
	}
	return order, groups
}

// WritePropertyIndex prepares the property documents before replacing them for each branch.
// Deleting the old documents before writing the new ones removes renamed or deleted properties.
// A search between the delete and the write returns every property of an object type without documents.
func WritePropertyIndex(ctx context.Context, vbs interfaces.VegaBackendService, embed EmbedFunc,
	objectTypes []*interfaces.ObjectType) error {
	order, groups := groupByBranch(objectTypes)
	for _, key := range order {
		group := groups[key]
		otIDs := make([]string, 0, len(group))
		for _, objectType := range group {
			otIDs = append(otIDs, objectType.OTID)
		}
		documents := []interfaces.DatasetDocument{}
		for _, objectType := range group {
			properties := indexedProperties(objectType)
			if len(properties) == 0 {
				continue
			}
			var vectors [][]float32
			if embed != nil {
				texts := make([]string, len(properties))
				for i, property := range properties {
					texts[i] = propertyIndexText(property)
				}
				resp, err := embed(ctx, texts)
				if err != nil {
					return fmt.Errorf("embed properties of object type %s: %w", objectType.OTID, err)
				}
				if len(resp) != len(properties) {
					return fmt.Errorf("embed properties of object type %s: expected %d vectors, got %d",
						objectType.OTID, len(properties), len(resp))
				}
				vectors = make([][]float32, len(resp))
				for i, vector := range resp {
					vectors[i] = vector.Vector
				}
			}
			prepared, err := propertyDocuments(objectType, properties, vectors)
			if err != nil {
				return err
			}
			documents = append(documents, prepared...)
		}
		if err := vbs.DeleteConceptDatasetDocumentsByQuery(ctx, propertyDocumentsFilter(key.knID, key.branch, otIDs)); err != nil {
			return fmt.Errorf("delete property documents: %w", err)
		}
		if len(documents) == 0 {
			continue
		}
		if err := vbs.WriteConceptDatasetDocuments(ctx, documents); err != nil {
			return fmt.Errorf("write property documents: %w", err)
		}
	}
	return nil
}

// DeletePropertyIndex deletes the property documents of the given object types of one branch.
func DeletePropertyIndex(ctx context.Context, vbs interfaces.VegaBackendService, knID, branch string,
	otIDs []string) error {
	if len(otIDs) == 0 {
		return nil
	}
	return vbs.DeleteConceptDatasetDocumentsByQuery(ctx, propertyDocumentsFilter(knID, branch, otIDs))
}

// PropertyDocumentIDs lists the ids of the property documents an object type has.
func PropertyDocumentIDs(objectType *interfaces.ObjectType) []string {
	properties := indexedProperties(objectType)
	ids := make([]string, 0, len(properties))
	for _, property := range properties {
		ids = append(ids, PropertyDocumentID(objectType.KNID, objectType.Branch, objectType.OTID, property.Name))
	}
	return ids
}
