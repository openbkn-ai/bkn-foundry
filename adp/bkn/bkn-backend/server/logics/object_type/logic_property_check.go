// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package object_type

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
)

// registeredCypherQuery holds the Cypher query service, which depends on this package, so it
// registers itself once it is built rather than being passed to NewObjectTypeService.
var registeredCypherQuery struct {
	sync.RWMutex
	service interfaces.CypherQueryService
}

// RegisterCypherQueryService makes the Cypher query service available to the check that runs a
// logic property's statement with explain when the object type is saved. Without it only the
// checks that need no network are made.
func RegisterCypherQueryService(service interfaces.CypherQueryService) {
	registeredCypherQuery.Lock()
	defer registeredCypherQuery.Unlock()
	registeredCypherQuery.service = service
}

func (ots *objectTypeService) cypherQueryService() interfaces.CypherQueryService {
	if ots.cqs != nil {
		return ots.cqs
	}
	registeredCypherQuery.RLock()
	defer registeredCypherQuery.RUnlock()
	return registeredCypherQuery.service
}

// deferredConceptMarkers are what a Cypher compile says when the statement names an object type,
// a relation type or a property the network does not hold (yet).
var deferredConceptMarkers = []string{"unknown label", "unknown relationship type", "has no property"}

// validateLogicPropertyStatement runs a cypher logic property's statement with explain against
// the network, as the caller: the syntax, the read-only subset and the permissions are decided
// the way they are when the statement runs, and the plan must return exactly one scalar column.
//
// A statement may name concepts that are saved together with the object type, in the same
// request or the same package: the object type itself on a create, a relation type of the
// package. When the network does not hold a name yet, the statement cannot be planned and the
// check is left to evaluation. A caller who may not read the concepts cannot run it either, and
// is not refused for that: saving a model is a different permission from reading its data.
func (ots *objectTypeService) validateLogicPropertyStatement(ctx context.Context,
	objectType *interfaces.ObjectType, lp *interfaces.LogicProperty) error {

	service := ots.cypherQueryService()
	if service == nil || lp.DataSource == nil || strings.TrimSpace(lp.DataSource.Statement) == "" {
		return nil
	}
	result, err := service.Query(ctx, interfaces.CypherQuery{
		KNID:       objectType.KNID,
		Branch:     objectType.Branch,
		Query:      lp.DataSource.Statement,
		Parameters: logicPropertyPlaceholders(objectType, lp),
		Explain:    true,
	})
	if err != nil {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) {
			return err
		}
		if httpErr.HTTPCode != http.StatusBadRequest {
			// Forbidden, not found or a failure of a dependency: not a fault of the statement.
			logger.Warnf("logic property %s of object type %s was not explained: %v", lp.Name, objectType.OTID, err)
			return nil
		}
		details, _ := httpErr.ErrorDetails.(string)
		for _, marker := range deferredConceptMarkers {
			if strings.Contains(details, marker) {
				return nil
			}
		}
		return logicPropertyError(ctx, "LogicPropertyStatementRejected", objectType, lp, map[string]any{"error": details})
	}
	if result == nil || result.Plan == nil {
		return nil
	}
	plan := result.Plan
	switch {
	case len(plan.Columns) != 1:
		return logicPropertyError(ctx, "LogicPropertyStatementNotScalar", objectType, lp,
			map[string]any{"reason": "it returns a different number of columns"})
	case plan.Graph || notScalar(plan.Columns[0].Type):
		return logicPropertyError(ctx, "LogicPropertyStatementNotScalar", objectType, lp,
			map[string]any{"reason": "the column holds a node, a relationship, a map or a list"})
	}
	return nil
}

func notScalar(valueType *interfaces.CypherValueType) bool {
	if valueType == nil {
		// The plan did not say; evaluation checks the value.
		return false
	}
	switch valueType.Kind {
	case interfaces.CYPHER_KIND_OBJECT, interfaces.CYPHER_KIND_RELATION,
		interfaces.CYPHER_KIND_MAP, interfaces.CYPHER_KIND_LIST:
		return true
	}
	return false
}

// logicPropertyPlaceholders gives each parameter a value of its type, so that the statement can
// be planned without an instance.
func logicPropertyPlaceholders(objectType *interfaces.ObjectType, lp *interfaces.LogicProperty) map[string]any {
	propertyTypes := map[string]string{}
	for _, property := range objectType.DataProperties {
		propertyTypes[property.Name] = property.Type
	}
	values := make(map[string]any, len(lp.Parameters))
	for _, parameter := range lp.Parameters {
		typ := parameter.Type
		if name, ok := parameter.Value.(string); ok && parameter.ValueFrom == interfaces.VALUE_FROM_PROPERTY && propertyTypes[name] != "" {
			typ = propertyTypes[name]
		}
		switch typ {
		case data_type.DATATYPE_INTEGER, data_type.DATATYPE_UNSIGNED_INTEGER:
			values[parameter.Name] = int64(1)
		case data_type.DATATYPE_FLOAT, data_type.DATATYPE_DECIMAL:
			values[parameter.Name] = 1.5
		case data_type.DATATYPE_BOOLEAN:
			values[parameter.Name] = true
		default:
			values[parameter.Name] = "x"
		}
	}
	return values
}

// logicPropertyError answers 400 with the localized detail of a logic property check.
func logicPropertyError(ctx context.Context, detailKey string, objectType *interfaces.ObjectType,
	lp *interfaces.LogicProperty, extra map[string]any) error {

	args := map[string]any{"objectType": objectType.OTName, "property": lp.Name}
	for k, v := range extra {
		args[k] = v
	}
	localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail."+detailKey, args)
	if renderErr != nil {
		logger.Errorf("localized message rendering failed: %v", renderErr)
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
		WithErrorDetails(localizedText)
}
