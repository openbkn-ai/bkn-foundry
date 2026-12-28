// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package knowledge_network

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	bkninterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
)

// A path step reads the far side of a relation by the keys of its near side.
// Those key conditions are generated here, not written by the caller, and a
// resource may refuse them: its key field can be readable but not filterable,
// and an HTTP API resource takes few values in one IN, or one value only. When Vega refuses such a
// read, the resource's schema decides how the step reads it from then on.

// maxAPIInValues is how many values an HTTP API resource accepts in one IN.
const maxAPIInValues = 10

// maxKeyScanObjects bounds the objects read to match an unfilterable key here.
// A larger object type fails the query instead of losing relations. It is a
// variable so tests can lower it.
var maxKeyScanObjects = interfaces.MAX_LIMIT

// keyAccess is how a resource is read by generated key conditions.
type keyAccess int

const (
	// keyPushed sends the key condition as it is.
	keyPushed keyAccess = iota
	// keyChunked sends an IN in parts an HTTP API resource accepts.
	keyChunked
	// keySingle sends one key at a time, for an HTTP API resource that binds its
	// filter fields directly to request parameters and so takes only equality.
	keySingle
	// keyMatched reads without the key condition and matches keys here.
	keyMatched
)

// keySource is how one path step reads one resource. The step's batches share
// it, so a refusal is met once and a full read is done once.
type keySource struct {
	access  keyAccess
	objects *interfaces.Objects // keyMatched reads of an object type
	rows    []map[string]any    // keyMatched reads of a backing resource
	loaded  bool                // rows is complete
}

// readNextObjects reads the next-layer objects matching any of conditions,
// which are generated from relation keys, and the path's own condition.
func (kns *knowledgeNetworkService) readNextObjects(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource, nextObjectTypeID string,
	objectType interfaces.ObjectTypeWithKeyField, conditions []*cond.CondCfg,
	source *keySource) (interfaces.Objects, error) {

	if source.access == keyPushed {
		objects, err := kns.ots.GetObjectsByObjectTypeID(ctx, nextObjectsQuery(query, nextObjectTypeID, objectType, conditions))
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) || httpErr.HTTPCode != http.StatusBadRequest {
			return objects, err
		}
		source.access = kns.objectKeyAccess(ctx, query, nextObjectTypeID, conditions)
		if source.access == keyPushed {
			return objects, err
		}
	}

	if source.access == keyChunked || source.access == keySingle {
		var merged interfaces.Objects
		for i, part := range splitKeys(groupConditions(cond.OperationOr, conditions), source.access) {
			partQuery := nextObjectsQuery(query, nextObjectTypeID, objectType, []*cond.CondCfg{part})
			limit := partQuery.Limit
			if limit > 0 {
				partQuery.Limit = limit - len(merged.Datas)
			}
			objects, err := kns.ots.GetObjectsByObjectTypeID(ctx, partQuery)
			var httpErr *httperrors.HTTPError
			if i == 0 && source.access == keyChunked && errors.As(err, &httpErr) && httpErr.HTTPCode == http.StatusBadRequest {
				source.access = keySingle
				return kns.readNextObjects(ctx, query, nextObjectTypeID, objectType, conditions, source)
			}
			if err != nil {
				return interfaces.Objects{}, err
			}
			if i == 0 {
				merged = objects
			} else {
				// Parts hold distinct keys, so no object is in two.
				merged.Datas = append(merged.Datas, objects.Datas...)
			}
			if limit > 0 && len(merged.Datas) >= limit {
				break
			}
		}
		return merged, nil
	}

	scan := nextObjectsQuery(query, nextObjectTypeID, objectType, nil)
	scan.ActualCondition = objectType.ActualCondition
	limit := scan.Limit
	if source.objects == nil {
		objects, err := kns.ots.ScanObjectsByObjectTypeID(ctx, scan, maxKeyScanObjects)
		if err != nil {
			return interfaces.Objects{}, err
		}
		if objects.Incomplete || len(objects.Datas) > maxKeyScanObjects {
			return interfaces.Objects{}, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("the data source of object type [%s] cannot filter on the relation key, "+
					"and more than %d objects would have to be read to match it; add conditions on this object type to narrow the query",
					nextObjectTypeID, maxKeyScanObjects))
		}
		source.objects = &objects
	}
	matched := *source.objects
	matched.Datas = nil
	matches := keyMatcher(groupConditions(cond.OperationOr, conditions))
	for _, object := range source.objects.Datas {
		if limit > 0 && len(matched.Datas) >= limit {
			break
		}
		if matches(object) {
			matched.Datas = append(matched.Datas, object)
		}
	}
	return matched, nil
}

// objectKeyAccess decides how to read an object type whose resource refused a
// read by conditions. It answers keyPushed, leaving the refusal to stand, when
// the key conditions are not what was refused or the schema cannot be read.
func (kns *knowledgeNetworkService) objectKeyAccess(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource, objectTypeID string, conditions []*cond.CondCfg) keyAccess {
	objectType, exists, err := kns.omAccess.GetObjectType(ctx, query.KNID, query.Branch, objectTypeID)
	if err != nil || !exists || objectType.DataSource == nil || kns.proxy == nil {
		return keyPushed
	}
	proxyContext, err := logics.ResolveDataProxy(ctx, kns.proxy, interfaces.TrustedProxyBinding{
		KNID:       query.KNID,
		ChildType:  interfaces.PermissionResourceTypeObjectType,
		ChildID:    objectTypeID,
		TargetType: interfaces.ProxyTargetTypeResource,
		TargetID:   objectType.DataSource.ID,
		Operation:  interfaces.PermissionOperationQueryData,
	})
	if err != nil {
		return keyPushed
	}
	if proxyContext != nil {
		ctx = interfaces.WithTrustedProxyContext(ctx, proxyContext)
	}
	columns := make(map[string]string, len(objectType.DataProperties))
	for _, property := range objectType.DataProperties {
		columns[property.Name] = property.MappedField.Name
	}
	return kns.resourceKeyAccess(ctx, objectType.DataSource.ID, groupConditions(cond.OperationOr, conditions), nil,
		func(property string) string { return columns[property] })
}

// resourceKeyAccess decides how to read a resource by the key condition it
// refused. narrowing is an optional condition sent with it that every other
// access leaves out. column maps a condition's name to the resource's field.
func (kns *knowledgeNetworkService) resourceKeyAccess(ctx context.Context, resourceID string,
	key, narrowing *cond.CondCfg, column func(string) string) keyAccess {
	schema, err := kns.vba.GetResourceSchema(ctx, resourceID)
	if err != nil || schema == nil {
		logger.Warnf("resource [%s] refused a relation key and its schema could not be read: %v", resourceID, err)
		return keyPushed
	}
	unfilterable := map[string]bool{}
	for _, field := range schema.SchemaDefinition {
		name, _ := field["name"].(string)
		if filterable, isSet := field["filterable"].(bool); isSet && !filterable {
			unfilterable[name] = true
		}
	}
	// refusal reports a field of condition that cannot be filtered on, and an
	// IN too long for an HTTP API resource.
	refusal := func(condition *cond.CondCfg) (field, length bool) {
		walkLeaves(condition, func(leaf *cond.CondCfg) {
			field = field || unfilterable[column(leaf.Name)]
			values, _ := leaf.Value.([]any)
			length = length || schema.Category == bkninterfaces.ResourceCategoryAPI && len(values) > maxAPIInValues
		})
		return field, length
	}
	keyField, keyLength := refusal(key)
	narrowingField, narrowingLength := refusal(narrowing)
	switch {
	case keyField:
		return keyMatched
	case keyLength || narrowingField || narrowingLength:
		return keyChunked
	case schema.Category == bkninterfaces.ResourceCategoryAPI && (narrowing != nil || len(splitKeys(key, keySingle)) > 1):
		// The schema does not say how filters are bound; one key at a time is
		// what every binding of a filterable field takes.
		return keySingle
	default:
		return keyPushed
	}
}

func walkLeaves(condition *cond.CondCfg, visit func(*cond.CondCfg)) {
	if condition == nil {
		return
	}
	if len(condition.SubConds) == 0 {
		visit(condition)
		return
	}
	for _, sub := range condition.SubConds {
		walkLeaves(sub, visit)
	}
}

// splitKeys splits a generated key condition into conditions over distinct keys
// that access can send: an IN into parts of up to maxAPIInValues values, or for
// keySingle any condition into one per key.
func splitKeys(condition *cond.CondCfg, access keyAccess) []*cond.CondCfg {
	seen := map[string]bool{}
	isNew := func(key string) bool {
		known := seen[key]
		seen[key] = true
		return !known
	}
	var parts []*cond.CondCfg
	values, isList := condition.Value.([]any)
	switch {
	case condition.Operation == cond.OperationIn && isList:
		size := maxAPIInValues
		if access == keySingle {
			size = 1
		}
		distinct := make([]any, 0, len(values))
		for _, value := range values {
			if isNew(fmt.Sprint(value)) {
				distinct = append(distinct, value)
			}
		}
		for part := range slices.Chunk(distinct, size) {
			split := *condition
			split.Value = part
			parts = append(parts, &split)
		}
	case condition.Operation == cond.OperationOr && access == keySingle:
		for _, sub := range condition.SubConds {
			for _, part := range splitKeys(sub, access) {
				var key []*cond.CondCfg
				walkLeaves(part, func(leaf *cond.CondCfg) { key = append(key, leaf) })
				if isNew(conditionTupleKey(key)) {
					parts = append(parts, part)
				}
			}
		}
	default:
		parts = append(parts, condition)
	}
	return parts
}

// keyMatcher evaluates a generated key condition, made of ==, IN, AND and OR,
// on a row with the equality relations join by (logics.JoinValuesEqual).
func keyMatcher(condition *cond.CondCfg) func(row map[string]any) bool {
	switch condition.Operation {
	case cond.OperationAnd, cond.OperationOr:
		isAnd := condition.Operation == cond.OperationAnd
		subs := make([]func(map[string]any) bool, len(condition.SubConds))
		for i, sub := range condition.SubConds {
			subs[i] = keyMatcher(sub)
		}
		return func(row map[string]any) bool {
			for _, matches := range subs {
				if matches(row) != isAnd {
					return !isAnd
				}
			}
			return isAnd
		}
	case cond.OperationIn:
		values, _ := condition.Value.([]any)
		set := make(map[string]struct{}, len(values))
		for _, value := range values {
			set[fmt.Sprint(value)] = struct{}{}
		}
		return func(row map[string]any) bool {
			value := row[condition.Name]
			_, exists := set[fmt.Sprint(value)]
			return value != nil && exists
		}
	default:
		return func(row map[string]any) bool {
			return logics.JoinValuesEqual(row[condition.Name], condition.Value)
		}
	}
}
