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
	Comment            string          `json:"comment,omitempty"`
	Properties         string          `json:"properties,omitempty"`
	LogicPropertyNames []string        `json:"logic_property_names,omitempty"`
	Lifecycle          *Lifecycle      `json:"lifecycle,omitempty"`
	Status             ObjectTypeMark  `json:"status,omitempty"`
	DanglingReason     *DanglingReason `json:"dangling_reason,omitempty"`

	// plainProperties is Properties without the comments, for an answer they make too long.
	plainProperties string
}

func newCompactModel(d *KnowledgeNetworkDetail) *compactModel {
	m := &compactModel{conceptGroups: []*ConceptGroup{}, objectTypes: []compactObjectType{}, relationTypes: []string{}}
	for _, g := range d.ConceptGroups {
		if g != nil {
			m.conceptGroups = append(m.conceptGroups, &ConceptGroup{ID: g.ID, Name: g.Name, Tags: g.Tags, Comment: g.Comment})
		}
	}

	labels := d.labels
	if labels == nil {
		labels = newConceptLabels(d.ObjectTypes, d.RelationTypes)
	}
	for _, o := range d.ObjectTypes {
		if o == nil {
			continue
		}
		entry := compactObjectType{
			ID: o.ID, Name: o.Name, Tags: o.Tags, Properties: compactProperties(o, false),
			Lifecycle: o.Lifecycle.Inactive(), Status: o.Status, DanglingReason: o.DanglingReason,
		}
		if o.Status == ObjectTypeStatusNoData {
			// With no data to query, what the definitions say is all there is to answer from.
			entry.Comment = o.Comment
			entry.plainProperties, entry.Properties = entry.Properties, compactProperties(o, true)
		}
		for _, p := range o.LogicProperties {
			if p != nil {
				entry.LogicPropertyNames = append(entry.LogicPropertyNames, p.Name)
			}
		}
		m.objectTypes = append(m.objectTypes, entry)
	}
	for _, r := range d.RelationTypes {
		if r != nil {
			m.relationTypes = append(m.relationTypes, labels.relation(r))
		}
	}
	return m
}

// dropComments takes the comments back out, and reports whether there were any.
func (m *compactModel) dropComments() bool {
	dropped := false
	for i := range m.objectTypes {
		o := &m.objectTypes[i]
		if o.Status == ObjectTypeStatusNoData && (o.Comment != "" || o.Properties != o.plainProperties) {
			o.Comment, o.Properties = "", o.plainProperties
			dropped = true
		}
	}
	return dropped
}

// conceptLabels are the names a Cypher query can use for a network's concepts, by id.
type conceptLabels struct {
	objectTypes   map[string]string
	relationTypes map[string]string
}

// newConceptLabels names each type by its name where Cypher can tell which type that means:
// not when another type has it as its name or its id. The id does otherwise.
func newConceptLabels(objectTypes []*ObjectType, relationTypes []*RelationType) *conceptLabels {
	l := &conceptLabels{objectTypes: map[string]string{}, relationTypes: map[string]string{}}
	named := map[string]int{}
	for _, o := range objectTypes {
		if o != nil {
			named[o.Name]++
			if o.ID != o.Name {
				named[o.ID]++
			}
		}
	}
	for _, o := range objectTypes {
		if o != nil {
			l.objectTypes[o.ID] = compactLabel(o.ID, o.Name, named[o.Name] == 1)
		}
	}

	type ends struct{ name, source, target string }
	joined, relationIDs := map[ends]int{}, map[string]bool{}
	for _, r := range relationTypes {
		if r != nil {
			joined[ends{r.Name, r.SourceObjectTypeID, r.TargetObjectTypeID}]++
			relationIDs[r.ID] = true
		}
	}
	for _, r := range relationTypes {
		if r != nil {
			l.relationTypes[r.ID] = compactLabel(r.ID, r.Name, joined[ends{r.Name, r.SourceObjectTypeID, r.TargetObjectTypeID}] == 1 &&
				(r.Name == r.ID || !relationIDs[r.Name]))
		}
	}
	return l
}

// labelOf is the label of id, or id itself for a type the network does not list.
func labelOf(labels map[string]string, id string) string {
	if text, ok := labels[id]; ok {
		return text
	}
	return cypherName(id)
}

// relation writes a relation type as "source-[relation]->target (notes)".
func (l *conceptLabels) relation(r *RelationType) string {
	var notes []string
	if lifecycle := r.Lifecycle.Inactive(); lifecycle != nil {
		if lifecycle.Status != "" && lifecycle.Status != LifecycleActive {
			notes = append(notes, lifecycle.Status)
		}
		if lifecycle.ReplacedBy != "" {
			notes = append(notes, "replaced by "+labelOf(l.relationTypes, lifecycle.ReplacedBy))
		}
	}
	if r.Status != "" {
		notes = append(notes, "status: "+r.Status)
	}
	if r.FallbackFor != "" {
		notes = append(notes, "fallback for "+labelOf(l.relationTypes, r.FallbackFor))
	}
	return labelOf(l.objectTypes, r.SourceObjectTypeID) + "-[" + labelOf(l.relationTypes, r.ID) + "]->" +
		labelOf(l.objectTypes, r.TargetObjectTypeID) + compactNotes(notes)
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
// comments adds what the property's comment says.
func compactProperties(o *ObjectType, comments bool) string {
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
		text += shownName(p.Name, p.DisplayName)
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
		if comment := strings.Join(strings.Fields(p.Comment), " "); comments && comment != "" {
			notes = append(notes, "comment: "+comment)
		}
		parts = append(parts, text+compactNotes(notes))
	}
	return strings.Join(parts, ", ")
}

// shownName is a display name as it follows the property name, or nothing where it only spells
// the name another way.
func shownName(name, displayName string) string {
	display := strings.Join(strings.Fields(displayName), " ")
	if display == "" || lettersOf(display) == lettersOf(name) {
		return ""
	}
	return " " + display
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
