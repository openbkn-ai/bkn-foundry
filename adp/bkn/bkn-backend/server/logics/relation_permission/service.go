// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package relation_permission executes small, complete authorization paths over
// the published model. Its only caller is the trusted Safe policy evaluator.
package relation_permission

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	queryinterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	dtype "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces/data_type"
	rowfilter "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/row_filter"
	"github.com/openbkn-ai/bkn-foundry/comm-go/relationfilter"
)

const (
	maxHops  = 3
	maxKeys  = 1000
	maxRows  = 100000
	pageSize = 500
)

var ErrInvalidPath = errors.New("invalid or unsupported permission relation path")
var ErrBudget = errors.New("permission relation path exceeds complete-result budget")

type Edge struct {
	RelationTypeID string `json:"relation_type_id"`
	Direction      string `json:"direction"`
}

type Path struct {
	StartObjectTypeID string `json:"start_object_type_id"`
	StartProperty     string `json:"start_property"`
	StartType         string `json:"start_type"`
	Edges             []Edge `json:"edges"`
	Strategy          string `json:"strategy,omitempty"`
	Version           string `json:"version,omitempty"`
}

type Request struct {
	ObjectTypeRef string   `json:"object_type_ref"`
	Property      string   `json:"property"`
	Type          string   `json:"type"`
	Path          Path     `json:"path"`
	Values        []string `json:"values,omitempty"`
	RowBudget     int      `json:"row_budget,omitempty"`
	ValidateOnly  bool     `json:"validate_only,omitempty"`
}

type Response struct {
	Relation *relationfilter.Filter `json:"relation,omitempty"`
	Version  string                 `json:"version"`
	RowsRead int                    `json:"rows_read,omitempty"`
	Values   []string               `json:"values,omitempty"`
}

type Service struct {
	Objects     interfaces.ObjectTypeService
	Relations   interfaces.RelationTypeAccess
	Permissions interfaces.PermissionService
	Proxies     interfaces.KNProxyBindingResolver
	Vega        interfaces.VegaBackendAccess
}

type field struct{ name, valueType string }
type stage struct {
	object *interfaces.ObjectType
	filter field
	output field
}

func (s Service) Resolve(ctx context.Context, req Request) (Response, error) {
	kn, target, valid := strings.Cut(req.ObjectTypeRef, "/")
	if !valid || kn == "" || target == "" || strings.Contains(target, "/") || req.Path.StartObjectTypeID == "" ||
		len(req.Path.Edges) == 0 || len(req.Path.Edges) > maxHops || len(req.Values) > maxKeys ||
		(!req.ValidateOnly && req.Path.Version == "") || (req.Path.Strategy != "" && req.Path.Strategy != "auto" && req.Path.Strategy != "same_source") {
		return Response{}, ErrInvalidPath
	}
	branch, err := logics.ResolvePublishedBranch(ctx, kn, interfaces.KNBranchRequest{Branch: interfaces.MAIN_BRANCH})
	if err != nil {
		return Response{}, err
	}
	enricher, ok := s.Objects.(interfaces.DataPermissionModelEnricher)
	if !ok || s.Relations == nil || s.Permissions == nil || s.Proxies == nil || s.Vega == nil {
		return Response{}, ErrInvalidPath
	}
	objects := make([]*interfaces.ObjectType, 0, len(req.Path.Edges)+1)
	relations := make([]*interfaces.RelationType, 0, len(req.Path.Edges))
	left, right := []string{}, []string{}
	seen := map[string]bool{}
	load := func(id string) (*interfaces.ObjectType, error) {
		if seen[id] {
			return nil, ErrInvalidPath
		}
		seen[id] = true
		if err := s.Permissions.CheckPermission(ctx, interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_OBJECT_TYPE, kn, id), []string{interfaces.OPERATION_TYPE_QUERY_DATA, interfaces.OPERATION_TYPE_VIEW_DETAIL}); err != nil {
			return nil, err
		}
		object, err := s.Objects.GetObjectTypeByID(ctx, nil, kn, branch.Branch, id)
		if err != nil {
			return nil, err
		}
		if object == nil || object.OTID != id || object.DataSource == nil || object.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE || object.DataSource.ID == "" {
			return nil, ErrInvalidPath
		}
		return object, nil
	}
	current, err := load(req.Path.StartObjectTypeID)
	if err != nil {
		return Response{}, err
	}
	objects = append(objects, current)
	for _, edge := range req.Path.Edges {
		if edge.RelationTypeID == "" || (edge.Direction != "forward" && edge.Direction != "reverse") {
			return Response{}, ErrInvalidPath
		}
		if err := s.Permissions.CheckPermission(ctx, interfaces.KNChildPermissionResource(interfaces.RESOURCE_TYPE_RELATION_TYPE, kn, edge.RelationTypeID), []string{interfaces.OPERATION_TYPE_VIEW_DETAIL}); err != nil {
			return Response{}, err
		}
		relation, err := s.Relations.GetRelationTypeByID(ctx, kn, branch.Branch, edge.RelationTypeID)
		if err != nil {
			return Response{}, err
		}
		if relation == nil || relation.Type != interfaces.RELATION_TYPE_DIRECT || relation.RTID != edge.RelationTypeID {
			return Response{}, ErrInvalidPath
		}
		var mappings []interfaces.Mapping
		raw, err := json.Marshal(relation.MappingRules)
		if err != nil {
			return Response{}, err
		}
		if err := json.Unmarshal(raw, &mappings); err != nil || len(mappings) != 1 {
			return Response{}, ErrInvalidPath
		}
		from, to := relation.SourceObjectTypeID, relation.TargetObjectTypeID
		fromProperty, toProperty := mappings[0].SourceProp.Name, mappings[0].TargetProp.Name
		if edge.Direction == "reverse" {
			from, to = to, from
			fromProperty, toProperty = toProperty, fromProperty
		}
		if current.OTID != from {
			return Response{}, ErrInvalidPath
		}
		current, err = load(to)
		if err != nil {
			return Response{}, err
		}
		objects = append(objects, current)
		relations = append(relations, relation)
		left = append(left, fromProperty)
		right = append(right, toProperty)
	}
	if current.OTID != target {
		return Response{}, ErrInvalidPath
	}
	if err := enricher.EnrichDataPermissionModels(ctx, objects); err != nil {
		return Response{}, err
	}
	stages := make([]stage, len(objects))
	for i, object := range objects {
		in, out := req.Path.StartProperty, req.Property
		if i > 0 {
			in = right[i-1]
		}
		if i < len(left) {
			out = left[i]
		}
		filter, err := exactField(object, in)
		if err != nil {
			return Response{}, err
		}
		output, err := exactField(object, out)
		if err != nil {
			return Response{}, err
		}
		if i == 0 && filter.valueType != req.Path.StartType || i == len(objects)-1 && output.valueType != req.Type || i > 0 && stages[i-1].output.valueType != filter.valueType {
			return Response{}, ErrInvalidPath
		}
		stages[i] = stage{object: object, filter: filter, output: output}
	}
	// The authorized target field must be the last relation's join field.
	// Filtering by a different, non-unique result field could also grant rows
	// whose join key did not occur on the authorized path.
	if last := stages[len(stages)-1]; last.filter != last.output {
		return Response{}, ErrInvalidPath
	}
	version, err := fingerprint(req, branch, objects, relations)
	if err != nil {
		return Response{}, err
	}
	if req.Path.Version != "" && req.Path.Version != version {
		return Response{}, ErrInvalidPath
	}
	// Every source must currently be bound to the published network. The
	// publisher was authorized on every child above, and is rechecked even
	// during a query. The proxy grants only its current published bindings.
	bindings := make([]interfaces.KNProxyBinding, 0, len(objects))
	for _, object := range objects {
		bindings = append(bindings, interfaces.KNProxyBinding{ChildType: interfaces.RESOURCE_TYPE_OBJECT_TYPE, ChildID: object.OTID, TargetType: "resource", TargetID: object.DataSource.ID, Operation: interfaces.OPERATION_TYPE_QUERY_DATA})
	}
	proxy, resolved, err := s.Proxies.ResolveKNProxyBindings(ctx, kn, bindings)
	if err != nil {
		return Response{}, err
	}
	if proxy == nil || len(resolved) != len(bindings) {
		return Response{}, ErrInvalidPath
	}
	for _, binding := range bindings {
		found := false
		for _, actual := range resolved {
			if actual == binding {
				found = true
				break
			}
		}
		if !found {
			return Response{}, ErrInvalidPath
		}
	}
	ctx = interfaces.WithProxyAccount(ctx, interfaces.AccountInfo{ID: proxy.ProxyAccountID, Type: proxy.ProxyAccountType})
	if req.Path.Strategy == "same_source" {
		scope, err := s.nativeRelation(ctx, req, stages)
		if err != nil {
			return Response{}, err
		}
		if req.ValidateOnly {
			return Response{Version: version}, nil
		}
		return Response{Version: version, Relation: &scope}, nil
	}
	if req.ValidateOnly {
		return Response{Version: version}, nil
	}
	values := req.Values
	budget := min(maxRows, req.RowBudget)
	if budget <= 0 {
		return Response{}, ErrBudget
	}
	initialBudget := budget
	var nativeScope *relationfilter.Filter
	nativeChecked := false
	tryNative := func() bool {
		if nativeChecked {
			return nativeScope != nil
		}
		nativeChecked = true
		scope, err := s.nativeRelation(ctx, req, stages)
		if err == nil {
			nativeScope = &scope
		}
		return nativeScope != nil
	}
	for i, step := range stages {
		if len(values) == 0 {
			break
		}
		// A final join on the result field is itself an exact semijoin on
		// the target. There is no reason to read all the target instances.
		if i == len(stages)-1 && step.filter == step.output {
			break
		}
		values, err = s.readKeys(ctx, step, values, &budget, tryNative)
		if err != nil {
			if errors.Is(err, ErrBudget) && budget >= 0 && tryNative() {
				return Response{Version: version, RowsRead: initialBudget - budget, Relation: nativeScope}, nil
			}
			return Response{}, err
		}
	}
	return Response{Version: version, Values: values, RowsRead: initialBudget - budget}, nil
}

// nativeRelation preserves the complete relationship as a same-source SQL
// membership filter when bounded key expansion cannot finish.
func (s Service) nativeRelation(ctx context.Context, req Request, stages []stage) (relationfilter.Filter, error) {
	ids := make([]string, 0, len(stages))
	seen := map[string]bool{}
	for _, step := range stages {
		id := step.object.DataSource.ID
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	resources, err := s.Vega.GetResourcesByIDs(ctx, ids, true)
	if err != nil {
		return relationfilter.Filter{}, err
	}
	catalogID := ""
	found := map[string]bool{}
	for _, resource := range resources {
		if resource == nil || !seen[resource.ID] || found[resource.ID] || resource.Category != "table" || resource.CatalogID == "" ||
			(catalogID != "" && catalogID != resource.CatalogID) {
			return relationfilter.Filter{}, ErrBudget
		}
		found[resource.ID] = true
		catalogID = resource.CatalogID
	}
	if len(found) != len(seen) {
		return relationfilter.Filter{}, ErrBudget
	}
	catalog, err := s.Vega.GetCatalogByID(ctx, catalogID)
	if err != nil {
		return relationfilter.Filter{}, err
	}
	if catalog == nil || !catalog.Enabled || (catalog.ConnectorType != "mysql" && catalog.ConnectorType != "mariadb" && catalog.ConnectorType != "postgresql") {
		return relationfilter.Filter{}, ErrBudget
	}
	scope := relationfilter.Filter{
		TargetResourceID: stages[len(stages)-1].object.DataSource.ID,
		InputType:        req.Path.StartType,
		Values:           req.Values,
	}
	for _, step := range stages[:len(stages)-1] {
		scope.Stages = append(scope.Stages, relationfilter.Stage{
			ObjectTypeID: step.object.OTID,
			ResourceID:   step.object.DataSource.ID,
			FilterField:  step.filter.name,
			OutputField:  step.output.name,
		})
	}
	if req.ValidateOnly {
		return scope, nil
	}
	return relationfilter.Normalize(scope)
}

func exactField(object *interfaces.ObjectType, name string) (field, error) {
	if object.DataSourceMetadataUnavailable || object.IndexStatus != nil && object.IndexStatus.State == interfaces.ObjectTypeIndexStateResourceMissing {
		return field{}, ErrInvalidPath
	}
	raw, err := json.Marshal(object)
	if err != nil {
		return field{}, err
	}
	var queryObject queryinterfaces.ObjectType
	if err := json.Unmarshal(raw, &queryObject); err != nil {
		return field{}, err
	}
	for i, property := range queryObject.DataProperties {
		if property.Name != name {
			continue
		}
		kind, ok := rowfilter.ExactFilterValueType(property)
		if !ok || kind == "boolean" {
			return field{}, ErrInvalidPath
		}
		mappedType := dtype.SimpleTypeMapping[property.MappedField.Type]
		if kind == "integer" && mappedType != dtype.SimpleInt || kind == "string" && mappedType != dtype.SimpleChar && property.MappedField.Type != dtype.DATATYPE_KEYWORD {
			return field{}, ErrInvalidPath
		}
		if object.DataProperties[i].MappedFieldMissing || object.DataProperties[i].Filterable != nil && !*object.DataProperties[i].Filterable {
			return field{}, ErrInvalidPath
		}
		return field{name: property.MappedField.Name, valueType: kind}, nil
	}
	return field{}, ErrInvalidPath
}

func fingerprint(req Request, branch *interfaces.KNResolvedBranch, objects []*interfaces.ObjectType, relations []*interfaces.RelationType) (string, error) {
	req.Path.Version = ""
	req.Values = nil
	req.RowBudget = 0
	req.ValidateOnly = false
	models := make([]string, 0, len(objects))
	for _, object := range objects {
		raw, err := json.Marshal(object)
		if err != nil {
			return "", err
		}
		var model queryinterfaces.ObjectType
		if err := json.Unmarshal(raw, &model); err != nil {
			return "", err
		}
		token := ""
		if branch.Versioned {
			token = branch.Branch
		}
		version, err := queryinterfaces.DataPolicyModelVersionForToken(token, model)
		if err != nil {
			return "", err
		}
		models = append(models, version)
	}
	type relationModel struct {
		ID, Source, Target, Type string
		Mapping                  any
		Created                  int64
	}
	edges := make([]relationModel, 0, len(relations))
	for _, relation := range relations {
		edges = append(edges, relationModel{relation.RTID, relation.SourceObjectTypeID, relation.TargetObjectTypeID, relation.Type, relation.MappingRules, relation.CreateTime})
	}
	raw, err := json.Marshal(struct {
		Request Request
		Models  []string
		Edges   []relationModel
	}{req, models, edges})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

type resourceCursorCloser interface {
	CloseResourceDataCursor(context.Context, string) error
}

func (s Service) closeCursor(ctx context.Context, cursor string) {
	if closer, ok := s.Vega.(resourceCursorCloser); ok && cursor != "" {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = closer.CloseResourceDataCursor(closeCtx, cursor)
	}
}

func outputIsPrimaryKey(step stage) bool {
	if len(step.object.PrimaryKeys) != 1 {
		return false
	}
	for _, property := range step.object.DataProperties {
		if property.Name == step.object.PrimaryKeys[0] && property.MappedField != nil {
			return property.MappedField.Name == step.output.name
		}
	}
	return false
}

func (s Service) readKeys(ctx context.Context, step stage, input []string, remaining *int, tryNative func() bool) ([]string, error) {
	values := make(map[string]bool)
	// Use the same deterministic pagination contract as the existing resource
	// reader. A primary key supplies a stable tie breaker for repeated keys.
	sortFields := []*interfaces.SortParams{{Field: step.output.name, Direction: "asc"}}
	for _, key := range step.object.PrimaryKeys {
		for _, property := range step.object.DataProperties {
			if property.Name == key && property.MappedField != nil && property.MappedField.Name != step.output.name {
				sortFields = append(sortFields, &interfaces.SortParams{Field: property.MappedField.Name, Direction: "asc"})
				break
			}
		}
	}
	for start := 0; start < len(input); start += pageSize {
		end := min(start+pageSize, len(input))
		var typed []any
		for _, key := range input[start:end] {
			if key == "" {
				return nil, ErrInvalidPath
			}
			if step.filter.valueType == "integer" {
				number, err := strconv.ParseInt(key, 10, 64)
				if err != nil || strconv.FormatInt(number, 10) != key {
					return nil, ErrInvalidPath
				}
				typed = append(typed, number)
			} else {
				typed = append(typed, key)
			}
		}
		if *remaining <= 0 {
			return nil, ErrBudget
		}
		limit := min(pageSize, *remaining)
		activeCursor := ""
		defer func() { s.closeCursor(ctx, activeCursor) }()
		params := &interfaces.ResourceDataQueryParams{FilterCondition: map[string]any{"field": step.filter.name, "operation": "in", "value_from": "const", "value": typed}, OutputFields: []string{step.output.name}, Sort: sortFields, Paging: interfaces.ResourceDataPagingRequest{Mode: "cursor", Limit: limit, KeepAliveSec: 60}, NeedTotal: true}
		seen := map[string]bool{}
		var read int64
		var total *int64
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			response, err := s.Vega.QueryResourceData(ctx, step.object.DataSource.ID, params, true)
			if err != nil {
				return nil, err
			}
			if response == nil {
				return nil, ErrInvalidPath
			}
			activeCursor = ""
			if response.Paging != nil && response.Paging.NextCursor != nil {
				activeCursor = *response.Paging.NextCursor
			}
			if total == nil {
				total = response.TotalCount
			}
			*remaining -= len(response.Entries)
			read += int64(len(response.Entries))
			if *remaining < 0 || total != nil && *total > int64(*remaining)+read {
				return nil, ErrBudget
			}
			// A large primary-key projection can be executed as a source
			// semijoin immediately, without reading the remaining key pages.
			if total != nil && *total > maxKeys && outputIsPrimaryKey(step) && tryNative != nil && tryNative() {
				return nil, ErrBudget
			}
			for _, row := range response.Entries {
				value, found := row[step.output.name]
				if !found {
					return nil, ErrInvalidPath
				}
				if value == nil {
					continue
				}
				key, err := scalar(value, step.output.valueType)
				if err != nil {
					return nil, err
				}
				values[key] = true
				if len(values) > maxKeys {
					return nil, ErrBudget
				}
			}
			if response.Paging == nil || response.Paging.NextCursor == nil || *response.Paging.NextCursor == "" {
				if total != nil && *total != read {
					return nil, ErrInvalidPath
				}
				break
			}
			cursor := *response.Paging.NextCursor
			if seen[cursor] || len(response.Entries) == 0 {
				return nil, ErrInvalidPath
			}
			seen[cursor] = true
			if *remaining == 0 || (*remaining < limit && total == nil) {
				return nil, ErrBudget
			}
			params = &interfaces.ResourceDataQueryParams{Paging: interfaces.ResourceDataPagingRequest{Cursor: cursor}}
		}
	}
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result, nil
}

func scalar(value any, kind string) (string, error) {
	if kind == "string" {
		if str, ok := value.(string); ok && str != "" {
			return str, nil
		}
	} else {
		var raw string
		switch v := value.(type) {
		case json.Number:
			raw = v.String()
		case int64:
			raw = strconv.FormatInt(v, 10)
		case int:
			raw = strconv.Itoa(v)
		default:
			return "", fmt.Errorf("permission relation key is not an exact integer")
		}
		if number, err := strconv.ParseInt(raw, 10, 64); err == nil && strconv.FormatInt(number, 10) == raw {
			return raw, nil
		}
	}
	return "", ErrInvalidPath
}
