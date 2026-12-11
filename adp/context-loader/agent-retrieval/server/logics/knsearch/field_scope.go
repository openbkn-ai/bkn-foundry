// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knsearch

import (
	"context"
	"slices"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/context-loader/agent-retrieval/server/interfaces"
)

const (
	// defaultWideObjectTypeProperties is how many data properties an object type may have and still
	// be given in full under field_scope=relevant, when the deployment sets none.
	defaultWideObjectTypeProperties = 20
	// defaultRelevantPropertiesPerObjectType caps the properties a property search finds per object
	// type, when the deployment sets none. Measured on real wide object types, 12 kept every property
	// a question needed about 19 times in 20 where 8 did 5 times in 6, and the names of the rest stay
	// in the answer.
	defaultRelevantPropertiesPerObjectType = 12
	// defaultWideObjectTypePropertiesWithoutVectors replaces defaultWideObjectTypeProperties when the
	// property search matched words only. On a real wide object type whose properties carry English
	// names and boilerplate comments, a Chinese question matched only its id columns, so word matches
	// narrow only an object type too wide to give whole: past 100 properties the definitions run to
	// about 15 KB, where the names alone are about 1.5 KB.
	defaultWideObjectTypePropertiesWithoutVectors = 100
	// propertySearchTimeout bounds the property search; past it every property is given.
	propertySearchTimeout = 5 * time.Second
)

func (s *knSearchService) wideObjectTypeProperties() int {
	if s.FieldScope.WideObjectTypeProperties > 0 {
		return s.FieldScope.WideObjectTypeProperties
	}
	return defaultWideObjectTypeProperties
}

// wideObjectTypePropertiesWithoutVectors is never below wideObjectTypeProperties: matching words
// only does not make narrowing more eager.
func (s *knSearchService) wideObjectTypePropertiesWithoutVectors() int {
	limit := defaultWideObjectTypePropertiesWithoutVectors
	if s.FieldScope.WideObjectTypePropertiesWithoutVectors > 0 {
		limit = s.FieldScope.WideObjectTypePropertiesWithoutVectors
	}
	return max(limit, s.wideObjectTypeProperties())
}

func (s *knSearchService) relevantPropertiesPerObjectType() int {
	if s.FieldScope.RelevantPropertiesPerObjectType > 0 {
		return s.FieldScope.RelevantPropertiesPerObjectType
	}
	return defaultRelevantPropertiesPerObjectType
}

// narrowWideObjectTypes gives each object type with more than wideObjectTypeProperties() data
// properties only the ones the query is about, plus its primary keys, in full, and the rest by
// name in omitted_data_properties. Which properties a query is about comes from bkn-backend's
// property search, which matches each property's name, other names and comment by meaning as well
// as by text.
//
// It runs on search_schema's response only. search_instance shares the recall underneath and needs
// every property to choose the ones it can search, so narrowing earlier would change what it finds.
//
// Narrowing errs towards giving more: an object type the search found nothing for, the search
// failing or timing out, or a client that cannot search properties all leave every property in.
// With the default small model the search is a knn, which always finds the nearest properties, so
// a query unrelated to the object type is narrowed too; the omitted names stay in the answer.
// Without it the search matches words only, and only an object type with more than
// wideObjectTypePropertiesWithoutVectors() data properties is narrowed.
func (s *knSearchService) narrowWideObjectTypes(ctx context.Context, knID, query string,
	objectTypes []*interfaces.KnSearchObjectType) {
	wide := make([]string, 0, len(objectTypes))
	for _, objectType := range objectTypes {
		if objectType != nil && len(objectType.DataProperties) > s.wideObjectTypeProperties() {
			wide = append(wide, objectType.ConceptID)
		}
	}
	if len(wide) == 0 {
		return
	}
	searcher, ok := newBknBackendAccess().(interfaces.PropertySearchBknBackendAccess)
	if !ok {
		return
	}
	searchCtx, cancel := context.WithTimeout(ctx, propertySearchTimeout)
	defer cancel()
	resp, err := searcher.SearchObjectTypeProperties(searchCtx, knID, &interfaces.PropertySearchReq{
		Query: query, ObjectTypeIDs: wide, LimitPerObject: s.relevantPropertiesPerObjectType(),
	})
	if err != nil {
		s.Logger.WithContext(ctx).Warnf("[SearchSchema] property search failed, giving every property of %v: %v", wide, err)
		return
	}
	wideLimit := s.wideObjectTypeProperties()
	if !resp.Semantic {
		wideLimit = s.wideObjectTypePropertiesWithoutVectors()
	}
	relevant := map[string][]string{}
	for _, entry := range resp.Entries {
		if entry == nil {
			continue
		}
		for _, hit := range entry.Properties {
			if hit != nil && hit.Name != "" {
				relevant[entry.ObjectTypeID] = append(relevant[entry.ObjectTypeID], hit.Name)
			}
		}
	}
	for _, objectType := range objectTypes {
		if objectType == nil || !slices.Contains(wide, objectType.ConceptID) ||
			len(objectType.DataProperties) <= wideLimit {
			continue
		}
		if names := relevant[objectType.ConceptID]; len(names) > 0 {
			narrowObjectType(objectType, append(names, objectType.KeyProperties...))
		}
	}
}

// narrowObjectType keeps the data properties named in keep, in definition order, and names the
// others in OmittedDataProperties. Sample data and effective permissions drop the omitted ones too,
// so the response does not carry them by another way.
func narrowObjectType(objectType *interfaces.KnSearchObjectType, keep []string) {
	kept := make([]*interfaces.KnSearchDataProperty, 0, len(keep))
	omitted := []string{}
	for _, property := range objectType.DataProperties {
		if property == nil {
			continue
		}
		if slices.Contains(keep, property.Name) {
			kept = append(kept, property)
		} else {
			omitted = append(omitted, property.Name)
		}
	}
	if len(omitted) == 0 {
		return
	}
	objectType.DataPropertiesTotal = len(objectType.DataProperties)
	objectType.DataProperties = kept
	objectType.OmittedDataProperties = omitted
	for _, name := range omitted {
		delete(objectType.SampleData, name)
		delete(objectType.EffectivePermissions, name)
	}
}
