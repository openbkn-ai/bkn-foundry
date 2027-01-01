// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package query_authorization

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
	permissionlogic "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/permission"
	propertyaccess "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/property_access"
)

type queryAuthorizationService struct {
	models          interfaces.OntologyManagerAccess
	permissions     interfaces.PermissionService
	properties      interfaces.PropertyAccessService
	rowFilters      interfaces.RowFilterService
	proxy           interfaces.ProxyContextResolver
	snapshotProxies interfaces.MetricSnapshotProxyAuthorizationService
}

var (
	_ interfaces.QueryAuthorizationService                            = (*queryAuthorizationService)(nil)
	_ interfaces.ObjectMetricExecutionAuthorizationService            = (*queryAuthorizationService)(nil)
	_ interfaces.ObjectMetricExecutionAuthorizationFingerprintService = (*queryAuthorizationService)(nil)
)

func NewQueryAuthorizationService(appSetting *common.AppSetting) interfaces.QueryAuthorizationService {
	return &queryAuthorizationService{
		models:          logics.OMA,
		permissions:     permissionlogic.NewPermissionService(appSetting),
		properties:      permissionlogic.NewPropertyAccessService(appSetting),
		rowFilters:      permissionlogic.NewRowFilterService(appSetting),
		proxy:           logics.PCR,
		snapshotProxies: permissionlogic.NewMetricSnapshotProxyAuthorizationService(appSetting),
	}
}

func (s *queryAuthorizationService) AuthorizeObjectTypeQuery(ctx context.Context,
	knID, branch, objectTypeID string) error {
	if err := validateQueryIdentity(ctx, knID, branch, objectTypeID); err != nil {
		return err
	}
	objectType, err := s.loadObjectType(ctx, knID, objectTypeID)
	if err != nil {
		return err
	}
	resources, err := objectTypeResources(ctx, knID, objectType)
	if err != nil {
		return err
	}
	return s.require(ctx, resources)
}

func (s *queryAuthorizationService) AuthorizeObjectTypeSchema(ctx context.Context,
	knID, branch, objectTypeID string) error {
	if err := validateQueryIdentity(ctx, knID, branch, objectTypeID); err != nil {
		return err
	}
	objectType, err := s.loadObjectType(ctx, knID, objectTypeID)
	if err != nil {
		return err
	}
	if _, err := objectTypeResource(ctx, knID, objectType); err != nil {
		return err
	}
	// An object type without data has a schema all the same: the properties it defines.
	if logics.HasDataSource(objectType.DataSource) {
		if _, err := objectTypeResources(ctx, knID, objectType); err != nil {
			return err
		}
	}
	if s == nil || s.permissions == nil {
		return dependencyResolutionFailed(ctx, fmt.Errorf("permission service is not configured"))
	}
	return s.permissions.RequirePermissions(ctx, []interfaces.PermissionRequirement{{
		ResourceType: interfaces.PermissionResourceTypeObjectType,
		ResourceID:   knID + "/" + objectTypeID,
		Operation:    interfaces.PermissionOperationViewDetail,
	}})
}

func (s *queryAuthorizationService) AuthorizeActionTypeQuery(ctx context.Context,
	knID, branch, actionTypeID string) error {
	if err := validateQueryIdentity(ctx, knID, branch, actionTypeID); err != nil {
		return err
	}
	if s == nil || s.models == nil {
		return dependencyResolutionFailed(ctx, fmt.Errorf("ontology model access is not configured"))
	}
	actionType, _, exists, err := s.models.GetActionType(ctx, knID, interfaces.MAIN_BRANCH, actionTypeID)
	if err != nil {
		return dependencyResolutionFailed(ctx, err)
	}
	if !exists {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_ActionType_ActionTypeNotFound)
	}

	if strings.TrimSpace(actionType.ObjectTypeID) == "" {
		return s.require(ctx, []interfaces.PermissionResource{{
			Type: interfaces.PermissionResourceTypeKnowledgeNetwork,
			ID:   knID,
		}})
	}
	objectType, err := s.loadObjectType(ctx, knID, actionType.ObjectTypeID)
	if err != nil {
		return err
	}
	resources, err := objectTypeResources(ctx, knID, objectType)
	if err != nil {
		return err
	}
	return s.require(ctx, resources)
}

// AuthorizeObjectMetricQuery checks the V1 metric resource directly. The
// immutable object-metric definition is resolved by bkn-backend's execution
// context endpoint, so consulting the legacy metric catalog here would reject
// every V1 metric before that authoritative check can run.
func (s *queryAuthorizationService) AuthorizeObjectMetricQuery(ctx context.Context,
	knID, branch, metricID string) error {
	if err := validateQueryIdentity(ctx, knID, branch, metricID); err != nil {
		return err
	}
	return s.require(ctx, []interfaces.PermissionResource{
		interfaces.KNChildPermissionResource(interfaces.PermissionResourceTypeMetric, knID, metricID),
	})
}

// AuthorizeObjectMetricTrial treats an unpublished definition as a KN-scoped
// calculation. In addition to the owner it requires every relation, target
// object type, and published metric that the caller-supplied definition can
// read. The paid runtime must not be the first permission boundary for trial
// definitions because it receives an already accepted execution request.
func (s *queryAuthorizationService) AuthorizeObjectMetricTrial(ctx context.Context,
	knID, branch string, definition *interfaces.ObjectMetricDefinitionV1,
	query *interfaces.ObjectMetricQueryRequestV1) error {
	if err := validateTrialIdentity(ctx, knID, branch); err != nil {
		return err
	}
	return s.authorizeObjectMetricDefinitions(ctx, knID, []objectMetricAuthorizationInput{{
		definition: definition,
		query:      query,
	}}, []interfaces.PermissionResource{
		{Type: interfaces.PermissionResourceTypeKnowledgeNetwork, ID: knID},
	})
}

// AuthorizeObjectMetricExecution validates the complete immutable metric graph
// before the paid runtime reads any object or relationship data. A published
// metric grant alone is insufficient because metric execution can transitively
// read object types, relations, dependency metrics, and protected properties.
func (s *queryAuthorizationService) AuthorizeObjectMetricExecution(ctx context.Context,
	knID, branch string, executionContext *interfaces.ObjectMetricExecutionContextV1,
	query *interfaces.ObjectMetricQueryRequestV1) error {
	if executionContext == nil || executionContext.Root == nil {
		return invalidQuery(ctx, "object metric execution context is required")
	}
	root := executionContext.Root
	if err := validateQueryIdentity(ctx, knID, branch, root.Definition.ID); err != nil {
		return err
	}
	inputs := make([]objectMetricAuthorizationInput, 0, len(executionContext.Dependencies)+1)
	resources := make([]interfaces.PermissionResource, 0, len(executionContext.Dependencies)+1)
	appendRecord := func(record *interfaces.ObjectMetricRecordV1,
		runtimeQuery *interfaces.ObjectMetricQueryRequestV1) error {
		if record == nil || record.KNID != knID || record.Branch != branch {
			return fmt.Errorf("object metric execution context contains a record outside the requested knowledge network or branch")
		}
		if err := validateResourceID(knID, record.Definition.ID); err != nil {
			return err
		}
		if record.Definition.Version < 1 {
			return fmt.Errorf("object metric execution context contains an invalid version")
		}
		inputs = append(inputs, objectMetricAuthorizationInput{definition: &record.Definition, query: runtimeQuery})
		resources = append(resources, interfaces.KNChildPermissionResource(
			interfaces.PermissionResourceTypeMetric, knID, record.Definition.ID))
		return nil
	}
	if err := appendRecord(root, query); err != nil {
		return dependencyResolutionFailed(ctx, err)
	}
	for _, dependency := range executionContext.Dependencies {
		if err := appendRecord(dependency, nil); err != nil {
			return dependencyResolutionFailed(ctx, err)
		}
	}
	ctx = interfaces.WithMetricExecutionModelAccess(ctx, knID)
	err := s.authorizeObjectMetricDefinitions(ctx, knID, inputs, resources)
	var denied *httperrors.HTTPError
	if errors.As(err, &denied) && denied.HTTPCode == http.StatusForbidden {
		return queryPermissionDenied(ctx, "object metric execution permission was not granted")
	}
	return err
}

type objectMetricAuthorizationInput struct {
	definition *interfaces.ObjectMetricDefinitionV1
	query      *interfaces.ObjectMetricQueryRequestV1
}

func (s *queryAuthorizationService) authorizeObjectMetricDefinitions(ctx context.Context, knID string,
	inputs []objectMetricAuthorizationInput, resources []interfaces.PermissionResource) error {
	propertyRequirements := make(map[string][]string)
	objectTypes := make(map[string]interfaces.ObjectType)
	referencedObjectTypeIDs := make(map[string]struct{})
	for _, input := range inputs {
		definition := input.definition
		if definition == nil || strings.TrimSpace(definition.OwnerObjectTypeID) == "" {
			return invalidQuery(ctx, "object metric owner_object_type_id is required")
		}
		objectType, loaded := objectTypes[definition.OwnerObjectTypeID]
		if !loaded {
			var err error
			objectType, err = s.loadObjectType(ctx, knID, definition.OwnerObjectTypeID)
			if err != nil {
				return err
			}
			objectTypes[definition.OwnerObjectTypeID] = objectType
		}
		dependencies, err := objectTypeResources(ctx, knID, objectType)
		if err != nil {
			return err
		}
		resources = append(resources, dependencies...)

		specification := definition.Specification
		if qualifiers := specification.BusinessQualifiers; qualifiers != nil && qualifiers.RelationPath != nil {
			pathResources, err := s.objectMetricRelationPathResources(
				ctx, knID, definition.OwnerObjectTypeID, qualifiers.RelationPath.Steps)
			if err != nil {
				return err
			}
			resources = append(resources, pathResources...)
		}
		if specification.BaseMetric != nil {
			metricResource, err := objectMetricRefResource(ctx, knID, *specification.BaseMetric)
			if err != nil {
				return err
			}
			resources = append(resources, metricResource)
		}
		for _, dependency := range specification.Dependencies {
			metricResource, err := objectMetricRefResource(ctx, knID, dependency.MetricRef)
			if err != nil {
				return err
			}
			resources = append(resources, metricResource)
		}

		requirements, err := objectMetricPropertyRequirements(definition, input.query)
		if err != nil {
			return invalidQuery(ctx, err.Error())
		}
		for objectTypeID, properties := range requirements {
			propertyRequirements[objectTypeID] = append(propertyRequirements[objectTypeID], properties...)
			referencedObjectTypeIDs[objectTypeID] = struct{}{}
		}
		if alignment := definition.Specification.Alignment; alignment != nil {
			if resultOwnerID := strings.TrimSpace(alignment.ResultOwnerObjectTypeID); resultOwnerID != "" {
				referencedObjectTypeIDs[resultOwnerID] = struct{}{}
			}
		}
	}
	for objectTypeID, properties := range propertyRequirements {
		propertyRequirements[objectTypeID] = uniqueStrings(properties)
		sort.Strings(propertyRequirements[objectTypeID])
	}
	orderedObjectTypeIDs := make([]string, 0, len(referencedObjectTypeIDs))
	for objectTypeID := range referencedObjectTypeIDs {
		orderedObjectTypeIDs = append(orderedObjectTypeIDs, objectTypeID)
	}
	sort.Strings(orderedObjectTypeIDs)
	for _, objectTypeID := range orderedObjectTypeIDs {
		if _, loaded := objectTypes[objectTypeID]; loaded {
			continue
		}
		referencedObjectType, err := s.loadObjectType(ctx, knID, objectTypeID)
		if err != nil {
			return err
		}
		dependencies, err := objectTypeResources(ctx, knID, referencedObjectType)
		if err != nil {
			return err
		}
		resources = append(resources, dependencies...)
		objectTypes[objectTypeID] = referencedObjectType
	}
	if err := s.require(ctx, uniquePermissionResources(resources)); err != nil {
		return err
	}
	if len(propertyRequirements) == 0 {
		return nil
	}
	referencedObjectTypes := make([]interfaces.ObjectType, 0, len(propertyRequirements))
	for _, objectTypeID := range orderedObjectTypeIDs {
		if _, required := propertyRequirements[objectTypeID]; required {
			referencedObjectTypes = append(referencedObjectTypes, objectTypes[objectTypeID])
		}
	}
	plan, err := propertyaccess.Build(ctx, s.properties, referencedObjectTypes)
	if err != nil {
		return err
	}
	for _, objectTypeID := range orderedObjectTypeIDs {
		properties, required := propertyRequirements[objectTypeID]
		if required && !plan.AllFull(propertyaccess.ObjectTypeRef(knID, objectTypeID), properties) {
			return queryPermissionDenied(ctx, "query_data with full property access was not granted for every object metric input")
		}
	}
	return nil
}

func objectMetricPropertyRequirements(definition *interfaces.ObjectMetricDefinitionV1,
	query *interfaces.ObjectMetricQueryRequestV1) (map[string][]string, error) {
	requirements := make(map[string][]string)
	var collectionErr error
	add := func(ref *interfaces.ObjectMetricPropertyRefV1) {
		if ref == nil || collectionErr != nil {
			return
		}
		objectTypeID := strings.TrimSpace(ref.ObjectTypeID)
		propertyName := strings.TrimSpace(ref.PropertyName)
		if objectTypeID == "" || propertyName == "" {
			collectionErr = fmt.Errorf("object metric property_ref requires object_type_id and property_name")
			return
		}
		requirements[objectTypeID] = append(requirements[objectTypeID], propertyName)
	}
	var walkExpression func(*interfaces.ObjectMetricExpressionV1)
	walkExpression = func(expression *interfaces.ObjectMetricExpressionV1) {
		if expression == nil {
			return
		}
		add(expression.PropertyRef)
		for index := range expression.Arguments {
			walkExpression(&expression.Arguments[index])
		}
		walkExpression(expression.Left)
		walkExpression(expression.Right)
	}
	var walkCondition func(*interfaces.ObjectMetricConditionV1)
	walkCondition = func(condition *interfaces.ObjectMetricConditionV1) {
		if condition == nil {
			return
		}
		if condition.Left != nil {
			add(condition.Left.PropertyRef)
		}
		for index := range condition.Right {
			add(condition.Right[index].PropertyRef)
		}
		for index := range condition.Children {
			walkCondition(&condition.Children[index])
		}
	}
	if definition == nil {
		return requirements, nil
	}
	specification := definition.Specification
	if specification.Measure != nil {
		walkExpression(specification.Measure.Expression)
	}
	walkExpression(specification.Expression)
	if qualifiers := specification.BusinessQualifiers; qualifiers != nil {
		walkCondition(qualifiers.Filters)
		add(qualifiers.EventTime)
		if qualifiers.RelationPath != nil {
			walkCondition(qualifiers.RelationPath.RelatedFilters)
		}
	}
	for index := range specification.Dependencies {
		add(specification.Dependencies[index].EvaluationContext.FilterContext.Dimension)
	}
	if alignment := specification.Alignment; alignment != nil {
		for index := range alignment.GroupByDimensions {
			add(&alignment.GroupByDimensions[index])
		}
		add(alignment.TimeKey)
	}
	for index := range definition.ResultSemantics.StatisticalGrain.GroupByDimensions {
		add(&definition.ResultSemantics.StatisticalGrain.GroupByDimensions[index])
	}
	for index := range definition.QueryCapabilities.AnalysisDimensions {
		add(&definition.QueryCapabilities.AnalysisDimensions[index])
	}
	for index := range definition.QueryCapabilities.TimeDimensions {
		add(&definition.QueryCapabilities.TimeDimensions[index])
	}
	// A bucket selection re-evaluates its parent query. Every property in that
	// chain needs the same full-access check as a top-level trial query.
	const maxAuthorizedBucketSelectionDepth = 8
	for depth := 0; query != nil; depth++ {
		if depth > maxAuthorizedBucketSelectionDepth {
			collectionErr = fmt.Errorf("maximum object metric drill depth exceeded")
			break
		}
		walkCondition(query.Filter)
		for index := range query.GroupBy {
			add(&query.GroupBy[index])
		}
		for index := range query.OrderBy {
			add(query.OrderBy[index].Dimension)
		}
		if query.BucketSelection == nil {
			break
		}
		query = &query.BucketSelection.ParentQuery
	}
	for objectTypeID, properties := range requirements {
		requirements[objectTypeID] = uniqueStrings(properties)
		sort.Strings(requirements[objectTypeID])
	}
	return requirements, collectionErr
}

func (s *queryAuthorizationService) objectMetricRelationPathResources(ctx context.Context,
	knID, sourceObjectTypeID string,
	steps []interfaces.ObjectMetricRelationStepV1) ([]interfaces.PermissionResource, error) {
	resources := make([]interfaces.PermissionResource, 0, len(steps)*2)
	currentObjectTypeID := sourceObjectTypeID
	for i, step := range steps {
		relationType, err := s.loadRelationType(ctx, knID, step.RelationTypeID)
		if err != nil {
			return nil, err
		}
		direction, normalized := interfaces.NormalizeObjectMetricRelationDirectionV1(step.Direction)
		if !normalized {
			direction = step.Direction
		}
		edge := interfaces.TypeEdge{
			RelationTypeId:     step.RelationTypeID,
			SourceObjectTypeId: currentObjectTypeID,
			TargetObjectTypeId: step.TargetObjectTypeID,
			Direction:          direction,
		}
		if _, err := logics.ResolveTypeEdgeDirection(ctx, i, edge, relationType); err != nil {
			return nil, err
		}
		targetObjectType, err := s.loadObjectType(ctx, knID, step.TargetObjectTypeID)
		if err != nil {
			return nil, err
		}
		relationResources, err := relationTypeResources(ctx, knID, step.RelationTypeID, relationType)
		if err != nil {
			return nil, err
		}
		objectResources, err := objectTypeResources(ctx, knID, targetObjectType)
		if err != nil {
			return nil, err
		}
		resources = append(resources, relationResources...)
		resources = append(resources, objectResources...)
		currentObjectTypeID = step.TargetObjectTypeID
	}
	return resources, nil
}

func objectMetricRefResource(ctx context.Context, knID string,
	ref interfaces.ObjectMetricRefV1) (interfaces.PermissionResource, error) {
	if err := validateResourceID(knID, ref.MetricID); err != nil {
		return interfaces.PermissionResource{}, invalidQuery(ctx, err.Error())
	}
	if ref.Version < 1 {
		return interfaces.PermissionResource{}, invalidQuery(ctx, "object metric reference version must be positive")
	}
	return interfaces.KNChildPermissionResource(interfaces.PermissionResourceTypeMetric, knID, ref.MetricID), nil
}

func (s *queryAuthorizationService) AuthorizeSubgraphBySource(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource) error {
	if query == nil {
		return invalidQuery(ctx, "subgraph query is required")
	}
	if err := validateQueryIdentity(ctx, query.KNID, query.Branch, query.SourceObjecTypeId); err != nil {
		return err
	}
	if s == nil || s.models == nil {
		return dependencyResolutionFailed(ctx, fmt.Errorf("ontology model access is not configured"))
	}
	sourceObjectType, err := s.loadObjectType(ctx, query.KNID, query.SourceObjecTypeId)
	if err != nil {
		return err
	}
	mandatory, err := objectTypeResources(ctx, query.KNID, sourceObjectType)
	if err != nil {
		return err
	}
	paths, err := s.models.GetRelationTypePathsBaseOnSource(ctx, query.KNID, interfaces.MAIN_BRANCH,
		interfaces.PathsQueryBaseOnSource{
			ConceptGroups:     query.ConceptGroups,
			SourceObjecTypeId: query.SourceObjecTypeId,
			Direction:         query.Direction,
			PathLength:        query.PathLength,
		})
	if err != nil {
		return dependencyResolutionFailed(ctx, err)
	}
	resources := append([]interfaces.PermissionResource(nil), mandatory...)
	pathResources := make([][]interfaces.PermissionResource, len(paths))
	objectTypes := map[string]interfaces.ObjectType{query.SourceObjecTypeId: sourceObjectType}
	relationTypes := make(map[string]interfaces.RelationType)
	for i, path := range paths {
		for _, pathObjectType := range path.ObjectTypes {
			objectType, exists := objectTypes[pathObjectType.OTID]
			if !exists {
				objectType, err = s.loadObjectType(ctx, query.KNID, pathObjectType.OTID)
				if err != nil {
					return err
				}
				objectTypes[pathObjectType.OTID] = objectType
			}
			// The exploration finds this object type, the caller does not name it. One that no data
			// is bound to yet has no objects to read, so only the permission on it counts.
			if !logics.HasDataSource(objectType.DataSource) {
				resource, err := objectTypeResource(ctx, query.KNID, objectType)
				if err != nil {
					return err
				}
				pathResources[i] = append(pathResources[i], resource)
				continue
			}
			dependencies, err := objectTypeResources(ctx, query.KNID, objectType)
			if err != nil {
				return err
			}
			pathResources[i] = append(pathResources[i], dependencies...)
		}
		for _, edge := range path.TypeEdges {
			relationType, exists := relationTypes[edge.RelationTypeId]
			if !exists {
				relationType, err = s.loadRelationType(ctx, query.KNID, edge.RelationTypeId)
				if err != nil {
					return err
				}
				relationTypes[edge.RelationTypeId] = relationType
			}
			dependencies, err := relationTypeResources(ctx, query.KNID, edge.RelationTypeId, relationType)
			if err != nil {
				return err
			}
			pathResources[i] = append(pathResources[i], dependencies...)
		}
		resources = append(resources, pathResources[i]...)
	}
	allowed, err := s.filter(ctx, resources)
	if err != nil {
		return err
	}
	if !allResourcesAllowed(allowed, mandatory) {
		return queryPermissionDenied(ctx, "query_data was not granted for the source object type")
	}
	query.AuthorizedTypePaths = make([]interfaces.RelationTypePath, 0, len(paths))
	for i, path := range paths {
		if allResourcesAllowed(allowed, pathResources[i]) {
			query.AuthorizedTypePaths = append(query.AuthorizedTypePaths, path)
		}
	}
	return nil
}

func (s *queryAuthorizationService) AuthorizeSubgraphByTypePath(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnTypePath) error {
	if query == nil {
		return invalidQuery(ctx, "subgraph path query is required")
	}
	if err := validateQueryIdentity(ctx, query.KNID, query.Branch, "type-path"); err != nil {
		return err
	}
	resources := make([]interfaces.PermissionResource, 0)
	pathResources := make([][]interfaces.PermissionResource, len(query.Paths.TypePaths))
	for i, path := range query.Paths.TypePaths {
		for _, objectType := range path.ObjectTypes {
			publishedObjectType, err := s.loadObjectType(ctx, query.KNID, objectType.OTID)
			if err != nil {
				return err
			}
			dependencies, err := objectTypeResources(ctx, query.KNID, publishedObjectType)
			if err != nil {
				return err
			}
			pathResources[i] = append(pathResources[i], dependencies...)
		}
		for j, edge := range path.Edges {
			relationType, err := s.loadRelationType(ctx, query.KNID, edge.RelationTypeId)
			if err != nil {
				return err
			}
			// A path may walk a relation against its definition; only an edge whose
			// endpoints are not the relation's two ends is outside the published model.
			if _, err := logics.ResolveTypeEdgeDirection(ctx, j, edge, relationType); err != nil {
				return err
			}
			dependencies, err := relationTypeResources(ctx, query.KNID, edge.RelationTypeId, relationType)
			if err != nil {
				return err
			}
			pathResources[i] = append(pathResources[i], dependencies...)
		}
		resources = append(resources, pathResources[i]...)
	}
	allowed, err := s.filter(ctx, resources)
	if err != nil {
		return err
	}
	retained := make([]interfaces.QueryRelationTypePath, 0, len(query.Paths.TypePaths))
	for i, path := range query.Paths.TypePaths {
		if allResourcesAllowed(allowed, pathResources[i]) {
			retained = append(retained, path)
		}
	}
	query.Paths.TypePaths = retained
	return nil
}

func (s *queryAuthorizationService) AuthorizeSubgraphByObjects(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects) error {
	if query == nil {
		return invalidQuery(ctx, "object subgraph query is required")
	}
	if err := validateQueryIdentity(ctx, query.KNID, query.Branch, "objects"); err != nil {
		return err
	}
	if s == nil || s.models == nil {
		return dependencyResolutionFailed(ctx, fmt.Errorf("ontology model access is not configured"))
	}
	objectTypeIDs := make([]string, 0, len(query.Entries))
	resources := make([]interfaces.PermissionResource, 0, len(query.Entries)*2)
	for _, entry := range query.Entries {
		objectType, err := s.loadObjectType(ctx, query.KNID, entry.ObjectTypeID)
		if err != nil {
			return err
		}
		objectTypeIDs = append(objectTypeIDs, entry.ObjectTypeID)
		dependencies, err := objectTypeResources(ctx, query.KNID, objectType)
		if err != nil {
			return err
		}
		resources = append(resources, dependencies...)
	}
	objectTypeIDs = uniqueStrings(objectTypeIDs)
	relationTypes, err := s.models.ListRelationTypes(ctx, query.KNID, interfaces.MAIN_BRANCH,
		interfaces.RelationTypesQuery{
			SourceObjectTypeIDs: objectTypeIDs,
			TargetObjectTypeIDs: objectTypeIDs,
		})
	if err != nil {
		return dependencyResolutionFailed(ctx, err)
	}
	objectTypeSet := make(map[string]struct{}, len(objectTypeIDs))
	for _, id := range objectTypeIDs {
		objectTypeSet[id] = struct{}{}
	}
	mandatory := append([]interfaces.PermissionResource(nil), resources...)
	relationResources := make(map[string][]interfaces.PermissionResource, len(relationTypes))
	for _, relationType := range relationTypes {
		if _, ok := objectTypeSet[relationType.SourceObjectTypeID]; !ok {
			continue
		}
		if _, ok := objectTypeSet[relationType.TargetObjectTypeID]; !ok {
			continue
		}
		dependencies, err := relationTypeResources(ctx, query.KNID, relationType.RTID, relationType)
		if err != nil {
			return err
		}
		relationResources[relationType.RTID] = dependencies
		resources = append(resources, dependencies...)
	}
	allowed, err := s.filter(ctx, resources)
	if err != nil {
		return err
	}
	if !allResourcesAllowed(allowed, mandatory) {
		return queryPermissionDenied(ctx, "query_data was not granted for every requested object type")
	}
	query.AuthorizedRelationTypeIDs = make(map[string]struct{}, len(relationResources))
	for relationTypeID, dependencies := range relationResources {
		if allResourcesAllowed(allowed, dependencies) {
			query.AuthorizedRelationTypeIDs[relationTypeID] = struct{}{}
		}
	}
	return nil
}

func (s *queryAuthorizationService) loadObjectType(ctx context.Context, knID, objectTypeID string) (interfaces.ObjectType, error) {
	var empty interfaces.ObjectType
	if s == nil || s.models == nil {
		return empty, dependencyResolutionFailed(ctx, fmt.Errorf("ontology model access is not configured"))
	}
	if err := validateResourceID(knID, objectTypeID); err != nil {
		return empty, invalidQuery(ctx, err.Error())
	}
	objectType, exists, err := s.models.GetObjectType(ctx, knID, interfaces.MAIN_BRANCH, objectTypeID)
	if err != nil {
		return empty, dependencyResolutionFailed(ctx, err)
	}
	if !exists {
		return empty, httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_ObjectType_ObjectTypeNotFound)
	}
	if objectType.KNID != "" && objectType.KNID != knID {
		return empty, invalidQuery(ctx, "object type belongs to another knowledge network")
	}
	// The branch the definition was read from is chosen by the query's pinned version
	// (main, v<N> or draft); the model is the one the query is pinned to.
	return objectType, nil
}

func (s *queryAuthorizationService) loadRelationType(ctx context.Context,
	knID, relationTypeID string) (interfaces.RelationType, error) {
	var empty interfaces.RelationType
	if s == nil || s.models == nil {
		return empty, dependencyResolutionFailed(ctx, fmt.Errorf("ontology model access is not configured"))
	}
	if err := validateResourceID(knID, relationTypeID); err != nil {
		return empty, invalidQuery(ctx, err.Error())
	}
	relationType, exists, err := s.models.GetRelationType(ctx, knID, interfaces.MAIN_BRANCH, relationTypeID)
	if err != nil {
		return empty, dependencyResolutionFailed(ctx, err)
	}
	if !exists {
		return empty, httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_KnowledgeNetwork_RelationTypeNotFound)
	}
	return relationType, nil
}

func (s *queryAuthorizationService) require(ctx context.Context, resources []interfaces.PermissionResource) error {
	if s == nil || s.permissions == nil {
		return dependencyResolutionFailed(ctx, fmt.Errorf("permission service is not configured"))
	}
	return s.permissions.RequireQueryData(ctx, resources)
}

func (s *queryAuthorizationService) filter(ctx context.Context,
	resources []interfaces.PermissionResource) (map[string]struct{}, error) {
	if s == nil || s.permissions == nil {
		return nil, dependencyResolutionFailed(ctx, fmt.Errorf("permission service is not configured"))
	}
	allowedResources, err := s.permissions.FilterQueryData(ctx, resources)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(allowedResources))
	for _, resource := range allowedResources {
		allowed[permissionResourceKey(resource)] = struct{}{}
	}
	return allowed, nil
}

// objectTypeResource is the object type itself, whether or not it is bound to data.
func objectTypeResource(ctx context.Context, knID string,
	objectType interfaces.ObjectType) (interfaces.PermissionResource, error) {
	if err := validateResourceID(knID, objectType.OTID); err != nil {
		return interfaces.PermissionResource{}, invalidQuery(ctx, err.Error())
	}
	if objectType.KNID != "" && objectType.KNID != knID {
		return interfaces.PermissionResource{}, invalidQuery(ctx, "object type belongs to another knowledge network")
	}
	return interfaces.KNChildPermissionResource(interfaces.PermissionResourceTypeObjectType, knID, objectType.OTID), nil
}

// objectTypeResources is what reading the object type's data takes.
func objectTypeResources(ctx context.Context, knID string,
	objectType interfaces.ObjectType) ([]interfaces.PermissionResource, error) {
	resource, err := objectTypeResource(ctx, knID, objectType)
	if err != nil {
		return nil, err
	}
	resources := []interfaces.PermissionResource{resource}
	// A missing or non-resource binding is the published model's state, not an
	// authorization outage: answer the same 400 the data read would, so clients
	// do not retry a query that can never succeed. Nothing is read either way.
	if !logics.HasDataSource(objectType.DataSource) {
		return nil, logics.MissingObjectTypeDataSourceError(ctx, objectType.OTID)
	}
	if sourceType := strings.TrimSpace(objectType.DataSource.Type); sourceType != "" &&
		sourceType != interfaces.DATA_SOURCE_TYPE_RESOURCE {
		return nil, logics.UnsupportedObjectTypeDataSourceError(ctx, objectType.OTID, objectType.DataSource.Type)
	}
	if err := validateStandaloneResourceID(objectType.DataSource.ID); err != nil {
		return nil, invalidQuery(ctx, err.Error())
	}
	// The published resource reference must be complete, but Vega owns the
	// resource-to-catalog authorization fallback because only Vega has the
	// trusted catalog relationship. It rechecks query_data for the managed
	// proxy immediately before reading the resource.
	return resources, nil
}

func relationTypeResources(ctx context.Context, knID, relationTypeID string,
	relationType interfaces.RelationType) ([]interfaces.PermissionResource, error) {
	if err := validateResourceID(knID, relationTypeID); err != nil {
		return nil, invalidQuery(ctx, err.Error())
	}
	if relationType.RTID != "" && relationType.RTID != relationTypeID {
		return nil, invalidQuery(ctx, "relation type id does not match the published model")
	}
	resources := []interfaces.PermissionResource{
		interfaces.KNChildPermissionResource(interfaces.PermissionResourceTypeRelationType, knID, relationTypeID),
	}

	backing, exists, err := indirectBackingResource(relationType)
	// A relation that no resource is bound to yet is the published model's state, not an
	// authorization outage. There is nothing to read through it, and a read that names it
	// says what is missing.
	if errors.Is(err, errNoBackingResource) {
		return resources, nil
	}
	if err != nil {
		return nil, dependencyResolutionFailed(ctx, err)
	}
	if !exists {
		return resources, nil
	}
	if backing.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
		return nil, dependencyResolutionFailed(ctx,
			fmt.Errorf("relation type %s has an incomplete backing data source", relationTypeID))
	}
	if err := validateStandaloneResourceID(backing.ID); err != nil {
		return nil, invalidQuery(ctx, err.Error())
	}
	// Do not preempt Vega's resource-to-catalog fallback with a direct Safe
	// resource check. The downstream resource query carries the managed proxy
	// and enforces query_data before any physical read.
	return resources, nil
}

// errNoBackingResource reports an indirect relation that no resource is bound to yet.
var errNoBackingResource = errors.New("indirect relation has no backing data source")

// indirectBackingResource returns the resource an indirect relation goes through, and whether
// the relation is an indirect one.
func indirectBackingResource(relationType interfaces.RelationType) (interfaces.ResourceInfo, bool, error) {
	var backing *interfaces.ResourceInfo
	switch rules := relationType.MappingRules.(type) {
	case *interfaces.InDirectMapping:
		if rules != nil {
			backing = rules.BackingDataSource
		}
	case interfaces.InDirectMapping:
		backing = rules.BackingDataSource
	case map[string]any:
		if _, exists := rules["backing_data_source"]; !exists {
			return interfaces.ResourceInfo{}, false, nil
		}
		var decoded interfaces.InDirectMapping
		data, err := jsoncodec.Marshal(rules)
		if err != nil {
			return interfaces.ResourceInfo{}, true, err
		}
		if err := jsoncodec.Unmarshal(data, &decoded); err != nil {
			return interfaces.ResourceInfo{}, true, err
		}
		backing = decoded.BackingDataSource
	default:
		return interfaces.ResourceInfo{}, false, nil
	}
	if backing == nil || strings.TrimSpace(backing.ID) == "" {
		return interfaces.ResourceInfo{}, true, errNoBackingResource
	}
	return *backing, true, nil
}

func allResourcesAllowed(allowed map[string]struct{}, resources []interfaces.PermissionResource) bool {
	for _, resource := range resources {
		if _, ok := allowed[permissionResourceKey(resource)]; !ok {
			return false
		}
	}
	return true
}

func permissionResourceKey(resource interfaces.PermissionResource) string {
	return resource.Type + "\x00" + resource.ID
}

func uniquePermissionResources(resources []interfaces.PermissionResource) []interfaces.PermissionResource {
	result := make([]interfaces.PermissionResource, 0, len(resources))
	seen := make(map[string]struct{}, len(resources))
	for _, resource := range resources {
		key := permissionResourceKey(resource)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, resource)
	}
	return result
}

// validateTrialIdentity is validateQueryIdentity for a trial run, which may also read the draft of
// a versioned knowledge network: a trial evaluates a definition that is not published yet.
func validateTrialIdentity(ctx context.Context, knID, branch string) error {
	if branch == interfaces.DRAFT_BRANCH {
		branch = interfaces.MAIN_BRANCH
	}
	return validateQueryIdentity(ctx, knID, branch, "object-metric-trial")
}

// validateQueryIdentity checks the branch and the resource ids of a query. The branch is
// the legacy parameter and stays main, which means the running version. Other versions are
// named by kn_version and pinned in ctx: the definitions are then read from the pinned
// version, so a running or history version keeps the read permission checked here, and a
// draft is refused by bkn-backend unless the caller has modify permission on the network.
func validateQueryIdentity(ctx context.Context, knID, branch, childID string) error {
	if branch != interfaces.MAIN_BRANCH {
		return invalidQuery(ctx, "only the published main branch can be queried")
	}
	if err := validateResourceID(knID, childID); err != nil {
		return invalidQuery(ctx, err.Error())
	}
	return nil
}

func validateResourceID(knID, childID string) error {
	if strings.TrimSpace(knID) == "" || strings.TrimSpace(childID) == "" {
		return fmt.Errorf("knowledge-network and child resource ids are required")
	}
	if strings.ContainsAny(knID, "/*") || strings.ContainsAny(childID, "/*") {
		return fmt.Errorf("authorization resource ids cannot contain slash or wildcard")
	}
	return nil
}

func validateStandaloneResourceID(resourceID string) error {
	if strings.TrimSpace(resourceID) == "" {
		return fmt.Errorf("data resource id is required")
	}
	if strings.Contains(resourceID, "*") {
		return fmt.Errorf("authorization resource ids cannot contain wildcard")
	}
	return nil
}

func uniqueStrings(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func invalidQuery(ctx context.Context, detail string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
		oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter).
		WithErrorDetails(interfaces.ObjectMetricPublicErrorDetail(detail))
}

func dependencyResolutionFailed(ctx context.Context, err error) error {
	// A refusal about the version (purged, draft changed, unknown) fails the query as it is.
	if versionErr, ok := logics.KNVersionError(ctx, err); ok {
		return versionErr
	}
	// A refusal of the request itself (a denied permission, a bad parameter, a missing or
	// conflicting definition) keeps its status: retrying cannot help, so it must not read
	// as an unavailable dependency.
	var downstream *httperrors.HTTPError
	if errors.As(err, &downstream) &&
		downstream.HTTPCode >= http.StatusBadRequest && downstream.HTTPCode < http.StatusInternalServerError {
		return downstream
	}
	return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable,
		oerrors.OntologyQuery_InternalError_CheckPermissionFailed).WithErrorDetails(err.Error())
}

func queryPermissionDenied(ctx context.Context, detail string) error {
	return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
		WithErrorDetails(interfaces.ObjectMetricPublicErrorDetail(detail))
}
