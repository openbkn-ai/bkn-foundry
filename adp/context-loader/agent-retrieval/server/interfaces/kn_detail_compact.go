// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import (
	"slices"
	"strings"
	"unicode"
)

// DetailLevelCompact answers with every object type, property and relation type in the
// fewest characters a query can be written from, and says the model is complete. An agent
// carries the answer in its context for every later step, so its size is paid many times.
const DetailLevelCompact = "compact"

// compactModel is the concept model as detail_level=compact writes it. KnowledgeNetworkDetail
// keeps its own arrays beside it, and an answer that is still too long is counted from them.
type compactModel struct {
	conceptGroups []*ConceptGroup
	objectTypes   []compactObjectType
	relationTypes []string
}

// compactObjectType writes the properties as one string: with a {"name","type"} object for
// each, the keys take more room than what they carry.
type compactObjectType struct {
	ID                 string          `json:"id"`
	Name               string          `json:"name"`
	Tags               []string        `json:"tags,omitempty"`
	Properties         string          `json:"properties,omitempty"`
	LogicPropertyNames []string        `json:"logic_property_names,omitempty"`
	Lifecycle          *Lifecycle      `json:"lifecycle,omitempty"`
	Status             ObjectTypeMark  `json:"status,omitempty"`
	DanglingReason     *DanglingReason `json:"dangling_reason,omitempty"`
}

func newCompactModel(d *KnowledgeNetworkDetail) *compactModel {
	m := &compactModel{conceptGroups: []*ConceptGroup{}, objectTypes: []compactObjectType{}, relationTypes: []string{}}
	for _, g := range d.ConceptGroups {
		if g != nil {
			m.conceptGroups = append(m.conceptGroups, &ConceptGroup{ID: g.ID, Name: g.Name, Tags: g.Tags, Comment: g.Comment})
		}
	}

	// A name stands for a type only where Cypher can tell which type it means: not when
	// another type has it as its name or its id. The id does otherwise, and for an end that
	// is not listed.
	named := map[string]int{}
	for _, o := range d.ObjectTypes {
		if o != nil {
			named[o.Name]++
			if o.ID != o.Name {
				named[o.ID]++
			}
		}
	}
	objectLabels := map[string]string{}
	for _, o := range d.ObjectTypes {
		if o == nil {
			continue
		}
		objectLabels[o.ID] = compactLabel(o.ID, o.Name, named[o.Name] == 1)
		entry := compactObjectType{
			ID: o.ID, Name: o.Name, Tags: o.Tags, Properties: compactProperties(o),
			Lifecycle: o.Lifecycle.Inactive(), Status: o.Status, DanglingReason: o.DanglingReason,
		}
		for _, p := range o.LogicProperties {
			if p != nil {
				entry.LogicPropertyNames = append(entry.LogicPropertyNames, p.Name)
			}
		}
		m.objectTypes = append(m.objectTypes, entry)
	}

	type ends struct{ name, source, target string }
	joined, relationIDs := map[ends]int{}, map[string]bool{}
	for _, r := range d.RelationTypes {
		if r != nil {
			joined[ends{r.Name, r.SourceObjectTypeID, r.TargetObjectTypeID}]++
			relationIDs[r.ID] = true
		}
	}
	relationLabels := map[string]string{}
	for _, r := range d.RelationTypes {
		if r != nil {
			relationLabels[r.ID] = compactLabel(r.ID, r.Name, joined[ends{r.Name, r.SourceObjectTypeID, r.TargetObjectTypeID}] == 1 &&
				(r.Name == r.ID || !relationIDs[r.Name]))
		}
	}
	label := func(labels map[string]string, id string) string {
		if text, ok := labels[id]; ok {
			return text
		}
		return cypherName(id)
	}
	for _, r := range d.RelationTypes {
		if r == nil {
			continue
		}
		var notes []string
		if l := r.Lifecycle.Inactive(); l != nil {
			if l.Status != "" && l.Status != LifecycleActive {
				notes = append(notes, l.Status)
			}
			if l.ReplacedBy != "" {
				notes = append(notes, "replaced by "+label(relationLabels, l.ReplacedBy))
			}
		}
		if r.FallbackFor != "" {
			notes = append(notes, "fallback for "+label(relationLabels, r.FallbackFor))
		}
		m.relationTypes = append(m.relationTypes, label(objectLabels, r.SourceObjectTypeID)+
			"-["+relationLabels[r.ID]+"]->"+label(objectLabels, r.TargetObjectTypeID)+compactNotes(notes))
	}
	return m
}

func compactLabel(id, name string, unique bool) string {
	if name == "" || !unique {
		return cypherName(id)
	}
	return cypherName(name)
}

// compactProperties writes an object type's data properties as "id*:integer, qty:decimal
// 数量 (masked)": the name as Cypher takes it, * on a primary key, the type, the display
// name where it says more than the name, and what the caller cannot do with the property.
func compactProperties(o *ObjectType) string {
	parts := make([]string, 0, len(o.DataProperties))
	for _, p := range o.DataProperties {
		if p == nil {
			continue
		}
		text := cypherName(p.Name)
		if slices.Contains(o.PrimaryKeys, p.Name) {
			text += "*"
		}
		text += ":" + p.Type
		if display := strings.Join(strings.Fields(p.DisplayName), " "); lettersOf(display) != lettersOf(p.Name) && display != "" {
			text += " " + display
		}
		var notes []string
		switch o.EffectivePermissions[p.Name] {
		case PropertyAccessMasked:
			notes = append(notes, "masked")
		case PropertyAccessSchema:
			notes = append(notes, "value hidden")
		}
		if p.Filterable != nil && !*p.Filterable {
			notes = append(notes, "not filterable")
		}
		parts = append(parts, text+compactNotes(notes))
	}
	return strings.Join(parts, ", ")
}

func compactNotes(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	return " (" + strings.Join(notes, ", ") + ")"
}

// cypherName is name as a Cypher query writes it, in backticks when it is not an identifier.
func cypherName(name string) string {
	for i, r := range name {
		if r != '_' && !unicode.IsLetter(r) && (i == 0 || !unicode.IsDigit(r)) {
			return "`" + strings.ReplaceAll(name, "`", "``") + "`"
		}
	}
	return name
}

// lettersOf is the letters and digits of text in lower case, so that a display name which
// only spells the property name another way ("Order ID", order_id) is not written twice.
func lettersOf(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, text)
}
