// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
)

// ShortSearchSchema rewrites a decoded search_schema answer the way detail_level=compact
// writes a network: an object type's properties as one string, a relation type as
// "source-[relation]->target", names as a Cypher query takes them. An agent carries every
// answer in its context for all later steps, and with an object for each property the keys
// take more room than what they say.
//
// It works on the decoded answer because an extension adds concept lists and keys of its own.
// Whatever it does not know it keeps. Only the bound data source goes: a query written in
// model terms has no use for it.
func ShortSearchSchema(answer map[string]any) map[string]any {
	short := maps.Clone(answer)
	objectTypes, _ := answer["object_types"].([]any)
	relationTypes, _ := answer["relation_types"].([]any)
	labels := shortLabels(objectTypes, relationTypes)

	entries := make([]any, 0, len(objectTypes))
	for _, raw := range objectTypes {
		if o, ok := raw.(map[string]any); ok {
			raw = shortObjectType(o)
		}
		entries = append(entries, raw)
	}
	relations := make([]any, 0, len(relationTypes))
	for _, raw := range relationTypes {
		if r, ok := raw.(map[string]any); ok {
			raw = shortRelationType(r, labels)
		}
		relations = append(relations, raw)
	}
	if _, ok := answer["object_types"]; ok {
		short["object_types"] = entries
	}
	if _, ok := answer["relation_types"]; ok {
		short["relation_types"] = relations
	}
	return short
}

// shortLabels are the names of the concepts in the answer, by the rule a compact answer
// names them by, as far as the answer alone can tell.
func shortLabels(objectTypes, relationTypes []any) *conceptLabels {
	var objects []*ObjectType
	for _, raw := range objectTypes {
		if o, ok := raw.(map[string]any); ok {
			objects = append(objects, &ObjectType{ID: textOf(o["concept_id"]), Name: textOf(o["concept_name"])})
		}
	}
	var relations []*RelationType
	for _, raw := range relationTypes {
		if r, ok := raw.(map[string]any); ok {
			relations = append(relations, &RelationType{ID: textOf(r["concept_id"]), Name: textOf(r["concept_name"]),
				SourceObjectTypeID: textOf(r["source_object_type_id"]), TargetObjectTypeID: textOf(r["target_object_type_id"])})
		}
	}
	return newConceptLabels(objects, relations)
}

func shortObjectType(o map[string]any) map[string]any {
	short := maps.Clone(o)
	for _, key := range []string{"data_source", "data_properties", "data_properties_total", "primary_keys", "effective_permissions"} {
		delete(short, key)
	}
	keys, _ := o["primary_keys"].([]any)
	access, _ := o["effective_permissions"].(map[string]any)
	if properties := shortProperties(o["data_properties"], keys, access); properties != "" {
		short["properties"] = properties
	}
	return short
}

// shortProperties writes data properties as compactProperties does, with what only
// search_schema says about them in the parentheses.
func shortProperties(properties any, primaryKeys []any, access map[string]any) string {
	list, _ := properties.([]any)
	parts := make([]string, 0, len(list))
	for _, raw := range list {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		name := textOf(p["name"])
		text := cypherName(name)
		if slices.Contains(primaryKeys, any(name)) {
			text += "*"
		}
		if kind := textOf(p["type"]); kind != "" {
			text += ":" + kind
		}
		text += shownName(name, textOf(p["display_name"]))
		var notes []string
		switch PropertyAccessLevel(textOf(access[name])) {
		case PropertyAccessMasked:
			notes = append(notes, "masked")
		case PropertyAccessSchema:
			notes = append(notes, "value hidden")
		}
		for _, key := range slices.Sorted(maps.Keys(p)) {
			switch value := p[key]; key {
			case "name", "type", "display_name":
			case "indexed":
				if value == true {
					notes = append(notes, "indexed")
				}
			case "filterable":
				if value == false {
					notes = append(notes, "not filterable")
				}
			case "enum":
				notes = append(notes, "enum: "+shortEnum(value))
			default:
				notes = append(notes, key+": "+textOf(value))
			}
		}
		parts = append(parts, text+compactNotes(notes))
	}
	return strings.Join(parts, ", ")
}

func shortEnum(items any) string {
	list, _ := items.([]any)
	parts := make([]string, 0, len(list))
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		text := textOf(item["value"]) + "=" + textOf(item["display"])
		if item["deprecated"] == true {
			text += " deprecated"
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, " | ")
}

// shortRelationType writes "source-[relation]->target (what is declared about it) comment".
func shortRelationType(r map[string]any, labels *conceptLabels) string {
	text := labels.relation(&RelationType{ID: textOf(r["concept_id"]),
		SourceObjectTypeID: textOf(r["source_object_type_id"]), TargetObjectTypeID: textOf(r["target_object_type_id"])})
	var notes []string
	for _, key := range slices.Sorted(maps.Keys(r)) {
		switch value := r[key]; key {
		case "concept_id", "concept_name", "concept_type", "source_object_type_id", "target_object_type_id", "comment":
		case "cardinality", "importance", "verification":
			notes = append(notes, textOf(value))
		case "data_properties":
			if properties := shortProperties(value, nil, nil); properties != "" {
				notes = append(notes, "properties: "+properties)
			}
		default:
			notes = append(notes, key+": "+textOf(value))
		}
	}
	text += compactNotes(notes)
	if comment := strings.Join(strings.Fields(textOf(r["comment"])), " "); comment != "" {
		text += " " + comment
	}
	return text
}

// textOf writes a decoded JSON value as text: lists joined by "/", objects as JSON.
func textOf(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, textOf(item))
		}
		return strings.Join(parts, "/")
	case map[string]any:
		if encoded, err := jsoncodec.Marshal(v); err == nil {
			return string(encoded)
		}
	}
	return fmt.Sprint(value)
}
