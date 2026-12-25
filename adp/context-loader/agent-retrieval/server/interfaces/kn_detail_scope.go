// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package interfaces

import "strings"

// KnDetailScope is the part of a network a get_kn_detail caller asks for: the object types
// of some concept groups, some object types by name or id, or both together. A network past
// the size limits answers with its navigation shell, and the scope is how a caller goes on
// from there: one call returns the structure it picked, where search_schema returns ranked
// matches that have to be searched for again.
type KnDetailScope struct {
	ConceptGroups []string
	ObjectTypes   []string
}

// Empty reports whether the scope names nothing, which asks for the whole network.
func (s KnDetailScope) Empty() bool {
	return len(s.ConceptGroups) == 0 && len(s.ObjectTypes) == 0
}

// NarrowTo keeps the object types in scope, every relation type that starts or ends at one
// of them, and the concept groups that were named. It reports whether the scope matched any
// object type; what matched nothing is listed in NotFound.
//
// A relation type is kept when only one end is in scope, so the caller sees how to go on
// from its object types; the other end is written by name. A name shared by several object
// types stands for all of them.
//
// It runs before the size caps and the reads per object type, so both are paid for the
// scope and not for the network.
func (d *KnowledgeNetworkDetail) NarrowTo(scope KnDetailScope) bool {
	if d == nil || scope.Empty() {
		return true
	}
	// Whether a name is enough for a query is a question about the whole network, so the
	// labels are settled before the rest of it goes.
	d.labels = newConceptLabels(d.ObjectTypes, d.RelationTypes)
	d.Scoped = true
	d.NotFound = nil

	picked := map[string]bool{}
	groups := make([]*ConceptGroup, 0, len(scope.ConceptGroups))
	for _, wanted := range scope.ConceptGroups {
		found := false
		for _, g := range d.ConceptGroups {
			if g == nil || !namesConcept(wanted, g.ID, g.Name) {
				continue
			}
			found = true
			groups = append(groups, g)
			for _, id := range g.ObjectTypeIDs {
				picked[id] = true
			}
		}
		if !found {
			d.NotFound = append(d.NotFound, wanted)
		}
	}
	for _, wanted := range scope.ObjectTypes {
		found := false
		for _, o := range d.ObjectTypes {
			if o != nil && namesConcept(wanted, o.ID, o.Name) {
				found = true
				picked[o.ID] = true
			}
		}
		if !found {
			d.NotFound = append(d.NotFound, wanted)
		}
	}

	objectTypes := make([]*ObjectType, 0, len(picked))
	for _, o := range d.ObjectTypes {
		if o != nil && picked[o.ID] {
			objectTypes = append(objectTypes, o)
		}
	}
	relationTypes := []*RelationType{}
	for _, r := range d.RelationTypes {
		if r != nil && (picked[r.SourceObjectTypeID] || picked[r.TargetObjectTypeID]) {
			relationTypes = append(relationTypes, r)
		}
	}
	d.ConceptGroups, d.ObjectTypes, d.RelationTypes = groups, objectTypes, relationTypes
	return len(objectTypes) > 0
}

// namesConcept reports whether wanted is the concept's id or its name, as a caller copies
// it: a compact answer writes some names and ids in backticks (cypherName), and models
// change letter case.
func namesConcept(wanted, id, name string) bool {
	wanted = strings.TrimSpace(wanted)
	if len(wanted) > 1 && strings.HasPrefix(wanted, "`") && strings.HasSuffix(wanted, "`") {
		wanted = strings.ReplaceAll(wanted[1:len(wanted)-1], "``", "`")
	}
	return wanted != "" && (wanted == id || strings.EqualFold(wanted, name))
}

// shellObjectTypeNames lists the object types a caller cannot reach through a concept group
// of the shell: all of them on a network without groups and within a scope, otherwise those
// in no group. A name that several object types share is given as their ids.
func (d *KnowledgeNetworkDetail) shellObjectTypeNames() []string {
	grouped, named := map[string]bool{}, map[string]int{}
	if !d.Scoped {
		for _, g := range d.ConceptGroups {
			if g != nil {
				for _, id := range g.ObjectTypeIDs {
					grouped[id] = true
				}
			}
		}
	}
	for _, o := range d.ObjectTypes {
		if o != nil {
			named[strings.ToLower(o.Name)]++
		}
	}
	var names []string
	for _, o := range d.ObjectTypes {
		switch {
		case o == nil || grouped[o.ID]:
		case o.Name == "" || named[strings.ToLower(o.Name)] > 1:
			names = append(names, o.ID)
		default:
			names = append(names, o.Name)
		}
	}
	return names
}
