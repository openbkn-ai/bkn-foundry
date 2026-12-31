// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package knowledge_network

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common"
	cond "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/common/condition"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/object_type"
	permissionlogic "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/permission"
	propertyaccess "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/logics/property_access"
)

var (
	knServiceOnce sync.Once
	knService     interfaces.KnowledgeNetworkService
)

type knowledgeNetworkService struct {
	appSetting     *common.AppSetting
	omAccess       interfaces.OntologyManagerAccess
	ots            interfaces.ObjectTypeService
	vba            interfaces.VegaBackendAccess
	proxy          interfaces.ProxyContextResolver
	propertyAccess interfaces.PropertyAccessService
}

func NewKnowledgeNetworkService(appSetting *common.AppSetting) interfaces.KnowledgeNetworkService {
	knServiceOnce.Do(func() {
		knService = &knowledgeNetworkService{
			appSetting:     appSetting,
			omAccess:       logics.OMA,
			ots:            object_type.NewObjectTypeService(appSetting),
			vba:            logics.VBA,
			proxy:          logics.PCR,
			propertyAccess: permissionlogic.NewPropertyAccessService(appSetting),
		}
	})
	return knService
}

func (kns *knowledgeNetworkService) SearchSubgraph(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource) (interfaces.ObjectSubGraph, error) {

	// 1. Get object type information.
	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "查询对象子图")
	defer span.End()
	var resps interfaces.ObjectSubGraph
	if query == nil || query.Branch != interfaces.MAIN_BRANCH {
		return resps, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("only the published main branch can be queried")
	}

	// 1. Under the specified business knowledge network, get all paths by source object type, direction, and path length.
	typePaths := query.AuthorizedTypePaths
	if typePaths == nil {
		var err error
		typePaths, err = kns.omAccess.GetRelationTypePathsBaseOnSource(ctx, query.KNID, query.Branch,
			interfaces.PathsQueryBaseOnSource{
				ConceptGroups:     query.ConceptGroups,
				SourceObjecTypeId: query.SourceObjecTypeId,
				Direction:         query.Direction,
				PathLength:        query.PathLength,
			})
		if err != nil {
			span.SetAttributes(attribute.Key("kn_id").String(query.KNID))
			span.SetAttributes(attribute.Key("branch").String(query.Branch))
			otellog.LogError(ctx, fmt.Sprintf("Get RelationTypePathsBaseOnSource error: %v", err), err)

			if versionErr, ok := logics.KNVersionError(ctx, err); ok {
				return resps, versionErr
			}
			return resps, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed).WithErrorDetails(err.Error())
		}
	}
	permissionSnapshot, err := kns.requireFullPathInputs(ctx, query.KNID, query.Branch, typePaths)
	if err != nil {
		return resps, err
	}
	ctx = interfaces.WithDataPermissionSnapshot(ctx, permissionSnapshot)
	if permissionSnapshot == nil && len(typePaths) > 0 {
		if _, combined := kns.propertyAccess.(interfaces.DataPermissionsService); combined {
			ctx = interfaces.WithLegacyDataPermissions(ctx)
		}
	}

	// 2. Retrieve source object type instances.
	startObjectQuery := &interfaces.ObjectQueryBaseOnObjectType{
		Condition:       query.Condition,
		ActualCondition: query.ActualCondition,
		PageQuery:       query.PageQuery,
		PagingMode:      new(interfaces.ResourceDataPagingModeSingle),
		FollowPages:     true,
		KNID:            query.KNID,
		Branch:          query.Branch,
		ObjectTypeID:    query.SourceObjecTypeId,
		CommonQueryParameters: interfaces.CommonQueryParameters{
			IncludeTypeInfo:    true,
			IncludeLogicParams: query.IncludeLogicParams,
			IgnoreLocalIndex:   query.IgnoreLocalIndex,
			// ExcludeSystemProperties: query.ExcludeSystemProperties,
		},
	}
	if startObjectQuery.Limit == 0 {
		startObjectQuery.Limit = interfaces.DEFAULT_LIMIT
	}

	// Sort fields are validated when object data is retrieved by object type; no validation is needed at this layer.
	startObjects, err := kns.ots.GetObjectsByObjectTypeID(ctx, startObjectQuery)
	if err != nil {
		return resps, err
	}

	// 3. Traverse paths and query object instances type by type from the source instances along each path.
	query.PathQuotaManager = &interfaces.PathQuotaManager{
		TotalLimit:         query.TotalLimit, // Total object path length.
		GlobalCount:        0,                // Object path count starts at 0.
		UsedQuota:          sync.Map{},
		RequestPathTypeNum: len(typePaths),
	}

	// The source type has already been queried and the limit has been obtained; subsequent path exploration uses the system default maximum.
	query.Limit = interfaces.MAX_PATHS
	// The relation types of an exploration are discovered, not named by the caller, so one
	// whose backing resource is gone is walked past and reported instead of failing the call.
	query.SkippedRelations = &interfaces.SkippedRelations{}
	objectGraph, err := kns.buildObjectSubgraph(ctx, query, typePaths, startObjects)
	if err != nil {
		return resps, err
	}
	objectGraph.SkippedRelationTypes = query.SkippedRelations.List()

	// 4. Assemble the final result.
	objectGraph.TotalCount = startObjects.TotalCount
	objectGraph.IsSorted = &startObjects.IsSorted
	objectGraph.Warnings = startObjects.Warnings
	objectGraph.CuurentPathNumber = new(len(objectGraph.RelationPaths))

	span.SetStatus(codes.Ok, "")
	return *objectGraph, nil
}

func (kns *knowledgeNetworkService) SearchSubgraphByTypePath(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnTypePath) (interfaces.PathsEntries, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "查询路径的对象子图")
	defer span.End()
	if query == nil || query.Branch != interfaces.MAIN_BRANCH {
		return interfaces.PathsEntries{}, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("only the published main branch can be queried")
	}

	// All paths of a single request must share the caller's complete decision
	// before any path runs concurrently.
	if _, combined := kns.propertyAccess.(interfaces.DataPermissionsService); combined {
		var models []interfaces.ObjectType
		seen := map[string]bool{}
		for _, path := range query.Paths.TypePaths {
			for _, object := range path.ObjectTypes {
				if seen[object.OTID] {
					continue
				}
				seen[object.OTID] = true
				model, found, err := kns.resolvePathObjectType(ctx, query.KNID, query.Branch, interfaces.ObjectTypeWithKeyField{OTID: object.OTID})
				if err != nil {
					return interfaces.PathsEntries{}, err
				}
				if !found {
					return interfaces.PathsEntries{}, httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_ObjectType_ObjectTypeNotFound)
				}
				models = append(models, model)
			}
		}
		plan, err := propertyaccess.Build(ctx, kns.propertyAccess, models)
		if err != nil {
			return interfaces.PathsEntries{}, err
		}
		if plan.Snapshot != nil {
			ctx = interfaces.WithDataPermissionSnapshot(ctx, plan.Snapshot)
		} else if len(models) > 0 {
			ctx = interfaces.WithLegacyDataPermissions(ctx)
		}
	}
	// Query multiple paths concurrently; each path runs independently with its own filters.
	errCh := make(chan error, len(query.Paths.TypePaths))

	typePathsObjectCtx := &typePathsObjectsContext{
		ctx:    ctx,
		graphs: make([]interfaces.ObjectSubGraph, len(query.Paths.TypePaths)),
		errCh:  errCh,
		wg:     &sync.WaitGroup{},
	}

	for i, path := range query.Paths.TypePaths {
		typePathsObjectCtx.wg.Add(1)
		go kns.buildObjectSubgraphByTypePaths(typePathsObjectCtx, query, path, i)
	}

	// Wait for all goroutines to complete.
	typePathsObjectCtx.wg.Wait()
	close(errCh)
	if err := <-errCh; err != nil {
		return interfaces.PathsEntries{}, err
	}

	return interfaces.PathsEntries{Entries: typePathsObjectCtx.graphs}, nil
}

func (kns *knowledgeNetworkService) buildObjectSubgraphByTypePaths(
	typePathsObjectCtx *typePathsObjectsContext,
	query *interfaces.SubGraphQueryBaseOnTypePath,
	path interfaces.QueryRelationTypePath, pathIndex int) {

	defer typePathsObjectCtx.wg.Done()

	ctx, span := oteltrace.StartNamedInternalSpan(typePathsObjectCtx.ctx, "查询路径的对象子图")
	defer span.End()

	// 1. Query relation type information for each edge and fill RelationType in typeEdge.
	typePath := interfaces.RelationTypePath{
		ObjectTypes: path.ObjectTypes,
	}
	for j, edge := range path.Edges {
		// Get relation type information.
		relationType, exists, err := kns.omAccess.GetRelationType(ctx, query.KNID, query.Branch, edge.RelationTypeId)
		if err != nil {
			span.SetAttributes(attribute.Key("rt_id").String(edge.RelationTypeId))
			otellog.LogError(ctx, fmt.Sprintf("Get relation type error: %v", err), err)

			if versionErr, ok := logics.KNVersionError(ctx, err); ok {
				typePathsObjectCtx.errCh <- versionErr
				return
			}
			err = httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed).WithErrorDetails(err.Error())

			typePathsObjectCtx.errCh <- err
			return
		}
		if !exists {
			logger.Debugf("relation type %d not found!", edge.RelationTypeId)

			span.SetAttributes(attribute.Key("rt_id").String(edge.RelationTypeId))
			err = httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_KnowledgeNetwork_RelationTypeNotFound)
			otellog.LogError(ctx, fmt.Sprintf("relation type [%s] not found!", edge.RelationTypeId), err)

			typePathsObjectCtx.errCh <- err
			return
		}
		path.Edges[j].RelationType = relationType
		// Forward when the edge walks the relation from its source to its target, backward
		// the other way. Previously any mismatch fell through to backward, so an edge that
		// was not the relation at all was walked from its target side.
		direction, err := logics.ResolveTypeEdgeDirection(ctx, j, path.Edges[j], relationType)
		if err != nil {
			typePathsObjectCtx.errCh <- err
			return
		}
		path.Edges[j].Direction = direction
	}
	typePath.TypeEdges = path.Edges
	permissionSnapshot, err := kns.requireFullPathInputs(ctx, query.KNID, query.Branch, []interfaces.RelationTypePath{typePath})
	if err != nil {
		typePathsObjectCtx.errCh <- err
		return
	}
	ctx = interfaces.WithDataPermissionSnapshot(ctx, permissionSnapshot)

	// 2. Retrieve source object type instances.
	startObjectQuery := &interfaces.ObjectQueryBaseOnObjectType{
		Condition:       path.ObjectTypes[0].Condition,
		ActualCondition: path.ObjectTypes[0].ActualCondition,
		PageQuery:       path.ObjectTypes[0].PageQuery,
		PagingMode:      new(interfaces.ResourceDataPagingModeSingle),
		FollowPages:     true,
		KNID:            query.KNID,
		Branch:          query.Branch,
		ObjectTypeID:    path.Edges[0].SourceObjectTypeId,
		CommonQueryParameters: interfaces.CommonQueryParameters{
			IncludeTypeInfo:    true,
			IncludeLogicParams: query.IncludeLogicParams,
			IgnoreLocalIndex:   query.IgnoreLocalIndex,
			// ExcludeSystemProperties: query.CommonQueryParameters.ExcludeSystemProperties,
		},
	}
	if startObjectQuery.Limit == 0 {
		startObjectQuery.Limit = interfaces.DEFAULT_LIMIT
	}
	startObjects, err := kns.ots.GetObjectsByObjectTypeID(ctx, startObjectQuery)
	if err != nil {
		typePathsObjectCtx.errCh <- err
		return
	}

	// 3. Build the query.
	subGraphquery := &interfaces.SubGraphQueryBaseOnSource{
		KNID:              query.KNID,
		Branch:            query.Branch,
		SourceObjecTypeId: path.Edges[0].SourceObjectTypeId,
		ActualCondition:   path.ObjectTypes[0].ActualCondition,
		PageQuery: interfaces.PageQuery{
			Limit: path.Limit,
		},
		CommonQueryParameters: query.CommonQueryParameters,
		PathQuotaManager: &interfaces.PathQuotaManager{
			TotalLimit:         int64(path.Limit), // Total object path length.
			GlobalCount:        0,                 // Object path count starts at 0.
			UsedQuota:          sync.Map{},
			RequestPathTypeNum: 1,
		}, // Shared quota manager; must be protected by a lock.
	}
	// Initialize state.
	baseState := &interfaces.BatchQueryState{
		Visited:   map[string]bool{}, // Used to prevent cyclic paths.
		BatchSize: 50,                // Number of nodes queried per batch.
	}
	subGraphquery.BatchQueryState = *baseState

	// Build the subgraph from the source along the path. Source, intermediate,
	// and target instances are each read through ObjectTypeService, which applies
	// that object type's row filter before an edge or path is assembled.
	typePathObjectCtx := &typePathObjectsContext{
		ctx:           typePathsObjectCtx.ctx,
		relationPaths: []interfaces.RelationPath{},
		objectsMap:    map[string]interfaces.ObjectInfoInSubgraph{},
		errCh:         typePathsObjectCtx.errCh,
		wg:            typePathsObjectCtx.wg,
		mu:            sync.Mutex{},
	}

	kns.buildSingleTypePathObjects(typePathObjectCtx, typePath, subGraphquery, startObjects)

	// Each path writes to its own result slot.
	typePathsObjectCtx.graphs[pathIndex] = interfaces.ObjectSubGraph{
		RelationPaths:     typePathObjectCtx.relationPaths,
		Objects:           typePathObjectCtx.objectsMap,
		TotalCount:        startObjects.TotalCount,
		IsSorted:          &startObjects.IsSorted,
		Warnings:          startObjects.Warnings,
		CuurentPathNumber: new(len(typePathObjectCtx.relationPaths)),
	}
}

// Data query across multiple paths.
type typePathsObjectsContext struct {
	ctx    context.Context
	graphs []interfaces.ObjectSubGraph
	errCh  chan error
	wg     *sync.WaitGroup
}

type typePathObjectsContext struct {
	ctx           context.Context
	relationPaths []interfaces.RelationPath
	objectsMap    map[string]interfaces.ObjectInfoInSubgraph
	errCh         chan error
	wg            *sync.WaitGroup
	mu            sync.Mutex
}

// Build object subgraphs for all paths from the source object.
func (kns *knowledgeNetworkService) buildObjectSubgraph(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	typePaths []interfaces.RelationTypePath,
	startObjects interfaces.Objects,
) (*interfaces.ObjectSubGraph, error) {

	logger.Infof("开始构建对象子图 - 概念路径数: %d, 起点对象数: %d, 总限制: %d",
		len(typePaths), len(startObjects.Datas), query.TotalLimit)

	errCh := make(chan error, len(typePaths))
	typePathObjectCtx := &typePathObjectsContext{
		ctx:           ctx,
		relationPaths: []interfaces.RelationPath{},
		objectsMap:    map[string]interfaces.ObjectInfoInSubgraph{},
		errCh:         errCh,
		wg:            &sync.WaitGroup{},
		mu:            sync.Mutex{},
	}

	// Initialize state.
	baseState := &interfaces.BatchQueryState{
		Visited:   map[string]bool{}, // Used to prevent cyclic paths.
		BatchSize: 50,                // Number of nodes queried per batch.
	}
	query.BatchQueryState = *baseState

	// Generate object paths for each concept path. This can be optimized by running concept paths in parallel.
	for i := range typePaths {
		typePathObjectCtx.wg.Add(1)
		go kns.buildObjectSubgraphBySource(typePathObjectCtx, typePaths[i], query, startObjects)
		// kns.buildSingleTypePathObjects(typePathObjectCtx, typePaths[i], query, startObjects)
	}

	// Wait for all goroutines to complete.
	typePathObjectCtx.wg.Wait()
	if len(typePathObjectCtx.errCh) > 0 {
		err := <-typePathObjectCtx.errCh
		if err != nil {
			return nil, err
		}
	}

	return &interfaces.ObjectSubGraph{
		Objects:       typePathObjectCtx.objectsMap,
		RelationPaths: typePathObjectCtx.relationPaths,
	}, nil
}

func (kns *knowledgeNetworkService) buildObjectSubgraphBySource(
	typePathObjectCtx *typePathObjectsContext,
	typePath interfaces.RelationTypePath,
	query *interfaces.SubGraphQueryBaseOnSource,
	startObjects interfaces.Objects,
) {

	defer typePathObjectCtx.wg.Done()
	kns.buildSingleTypePathObjects(typePathObjectCtx, typePath, query, startObjects)
}

func (kns *knowledgeNetworkService) buildSingleTypePathObjects(
	typePathObjectCtx *typePathObjectsContext,
	typePath interfaces.RelationTypePath,
	query *interfaces.SubGraphQueryBaseOnSource,
	startObjects interfaces.Objects,
) {

	logger.Debugf("处理概念路径 - ID: %d, 边数: %d", typePath.ID, len(typePath.TypeEdges))

	// Check the global limit before processing starts.
	if !logics.CanGenerate(query.PathQuotaManager, typePath.ID) {
		logger.Debugf("路径ID %d 已达到限制，跳过处理", typePath.ID)
		return
	}

	// Create an independent state copy for each goroutine to avoid concurrent conflicts.
	localState := &interfaces.BatchQueryState{
		Visited:   make(map[string]bool),
		BatchSize: query.BatchSize,
	}

	localQuery := &interfaces.SubGraphQueryBaseOnSource{
		KNID:                  query.KNID,
		Branch:                query.Branch,
		SourceObjecTypeId:     query.SourceObjecTypeId,
		Direction:             query.Direction,
		PathLength:            query.PathLength,
		IncludeIncompletePath: query.IncludeIncompletePath,
		Condition:             query.Condition,
		ActualCondition:       query.ActualCondition,
		PageQuery:             query.PageQuery,
		PathQuotaManager:      query.PathQuotaManager, // Shared quota manager; must be protected by a lock.
		BatchQueryState:       *localState,
		CommonQueryParameters: query.CommonQueryParameters,
		SkippedRelations:      query.SkippedRelations,
	}

	var (
		// localPaths      []interfaces.RelationPath
		localObjectsMap = make(map[string]interfaces.ObjectInfoInSubgraph)
	)

	// Batch-expand object paths.
	currentObjectPaths, err := kns.expandObjectPathsBatch(typePathObjectCtx.ctx, localQuery, typePath,
		startObjects, localObjectsMap)
	if err != nil {
		typePathObjectCtx.errCh <- err
		return
	}

	// Merge results into the main data structure; locking is required.
	// Check again before merging results in case another goroutine reached the limit during expansion.
	if len(currentObjectPaths) > 0 {
		typePathObjectCtx.mu.Lock()
		defer typePathObjectCtx.mu.Unlock()

		// Check whether merging would exceed the limit and merge only as needed.
		currentGlobal := atomic.LoadInt64(&query.GlobalCount)
		if currentGlobal > query.TotalLimit {
			// If merging the whole batch exceeds the limit, merge only the remaining capacity.
			fixedNum := query.TotalLimit - int64(len(typePathObjectCtx.relationPaths))
			// Limit fixedNum to the actual current batch size to avoid array bounds errors.
			if fixedNum > int64(len(currentObjectPaths)) {
				fixedNum = int64(len(currentObjectPaths))
			}
			for i := int64(0); i < fixedNum; i++ {
				typePathObjectCtx.relationPaths = append(typePathObjectCtx.relationPaths, currentObjectPaths[i])
				for _, edge := range currentObjectPaths[i].Relations {
					typePathObjectCtx.objectsMap[edge.SourceObjectId] = localObjectsMap[edge.SourceObjectId]
					typePathObjectCtx.objectsMap[edge.TargetObjectId] = localObjectsMap[edge.TargetObjectId]
				}
			}
			logger.Debugf("添加当前批次达到全局限制，只合并[%d]路径", fixedNum)
			return
		}

		typePathObjectCtx.relationPaths = append(typePathObjectCtx.relationPaths, currentObjectPaths...)
		for k, v := range localObjectsMap {
			typePathObjectCtx.objectsMap[k] = v
		}
	}
}

// Batch-expand object paths.
func (kns *knowledgeNetworkService) expandObjectPathsBatch(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	typePath interfaces.RelationTypePath,
	startObjects interfaces.Objects,
	objectsMap map[string]interfaces.ObjectInfoInSubgraph) ([]interfaces.RelationPath, error) {

	var paths []interfaces.RelationPath
	// Every batch of a step shares the step's target pushdown.
	stepFilters := make([]stepTargetFilter, len(typePath.TypeEdges))

	// Use breadth-first search for batch expansion.
	var bfs func(currentLevelObjects []interfaces.LevelObjectWithPath, depth int) error

	bfs = func(currentLevel []interfaces.LevelObjectWithPath, depth int) error {
		// Check the global limit before starting each level.
		if !logics.CanGenerate(query.PathQuotaManager, typePath.ID) {
			logger.Debugf("达到限制，停止扩展路径，深度: %d", depth)
			return nil
		}

		if depth >= len(typePath.TypeEdges) || len(currentLevel) == 0 {
			// When the path endpoint is reached, save the path, skipping paths without any edges to match the IncludeIncompletePath branch.
			totalPathsInThisBatch := 0
			for _, current := range currentLevel {
				for _, path := range current.Paths {
					if len(path.Relations) == 0 {
						continue
					}
					paths = append(paths, path)
					totalPathsInThisBatch++
				}
			}

			if totalPathsInThisBatch > 0 {
				logics.RecordGenerated(query.PathQuotaManager, typePath.ID, totalPathsInThisBatch)
				logger.Debugf("路径扩展完成 - 路径ID: %d, 新增路径: %d, 深度: %d",
					typePath.ID, totalPathsInThisBatch, depth)
			}
			return nil
		}

		// Get the edge at the current depth.
		edge := typePath.TypeEdges[depth]
		// Get the target object type of the current edge.
		objectType := typePath.ObjectTypes[depth+1]

		// Prepare the batch query.
		currentLevelObjects := make([]interfaces.LevelObject, len(currentLevel))
		for i, obj := range currentLevel {
			currentLevelObjects[i] = obj.LevelObject
		}

		// Process objects in batches to avoid oversized single queries.
		batchSize := query.BatchSize
		if batchSize <= 0 {
			batchSize = 50
		}

		continueBatch := true
		for i := 0; i < len(currentLevelObjects) && continueBatch; i += batchSize {
			// Check the limit before processing each object.
			if !logics.CanGenerate(query.PathQuotaManager, typePath.ID) {
				// Stop and do not traverse the next batch.
				break
			}

			end := i + batchSize
			if end > len(currentLevelObjects) {
				end = len(currentLevelObjects)
			}

			batch := currentLevelObjects[i:end]
			// Batch-query next-layer objects.
			nextLevelObjects, err := kns.getNextObjectsInStep(ctx, query, batch, &edge, objectType, &stepFilters[depth])
			if err != nil {
				if !skipMissingBackingResource(query, &edge, err) {
					return err
				}
				// The step reads as having no next objects.
				nextLevelObjects = nil
			}
			if len(nextLevelObjects) == 0 {
				// No next-layer objects.
				if query.IncludeIncompletePath {
					// If incomplete paths should be included, add paths for all objects in the current batch to the result.
					batchObjectIDs := make(map[string]bool)
					for _, obj := range batch {
						batchObjectIDs[obj.ObjectID] = true
					}
					totalPathsInThisBatch := 0
					for _, currentObj := range currentLevel {
						if batchObjectIDs[currentObj.ObjectID] && len(currentObj.Paths) > 0 {
							for _, path := range currentObj.Paths {
								if len(path.Relations) > 0 {
									paths = append(paths, path)
									totalPathsInThisBatch += len(path.Relations)
								}
							}
						}
					}
					if totalPathsInThisBatch > 0 {
						logics.RecordGenerated(query.PathQuotaManager, typePath.ID, totalPathsInThisBatch)
						logger.Debugf("添加不完整路径 - 路径ID: %d, 新增路径: %d, 深度: %d",
							typePath.ID, totalPathsInThisBatch, depth)
					}
				}
				// Continue traversing the next batch.
				continue
			}

			// Build next-layer objects.
			var nextLevel []interfaces.LevelObjectWithPath

			for _, currentObj := range currentLevel {
				// Check the limit before processing each object.
				if !logics.CanGenerate(query.PathQuotaManager, typePath.ID) {
					// Stop and do not traverse the next batch.
					continueBatch = false
					break
				}

				nextObjects, exists := nextLevelObjects[currentObj.ObjectID]
				if !exists {
					// No next-layer object was found for the current object.
					if query.IncludeIncompletePath {
						// Incomplete paths: only keep paths that already have at least one edge (same as batch branch above).
						totalAdded := 0
						for _, path := range currentObj.Paths {
							if len(path.Relations) == 0 {
								continue
							}
							paths = append(paths, path)
							totalAdded += len(path.Relations)
						}
						if totalAdded > 0 {
							logics.RecordGenerated(query.PathQuotaManager, typePath.ID, totalAdded)
							logger.Debugf("添加不完整路径 - 路径ID: %d, 对象ID: %s, 新增路径: %d, 深度: %d",
								typePath.ID, currentObj.ObjectID, totalAdded, depth)
						}
					}
					continue
				}

				for _, nextObject := range nextObjects.Datas {
					// Check limits.
					if !logics.CanGenerate(query.PathQuotaManager, typePath.ID) {
						break
					}

					nextLevelObject, visibleIdentity := levelObjectFromProjectedRow(nextObject, nextObjects)
					if !visibleIdentity {
						continue
					}
					nextObjectID := nextLevelObject.ObjectID

					// Build a path key to detect cycles.
					// pathKey := ""
					// if len(typePath.TypeEdges) == 0 {
					// 	pathKey = fmt.Sprintf("%s:%s->%s", edge.RelationTypeId, currentObj.ObjectID, nextObjectID)
					// } else {
					// 	pathKey = logics.BuildPathKey(currentPath, nextObjectID)
					// }

					// Add the object if it is absent from the object map.
					// _, exists = objectsMap[currentObj.ObjectID]
					// if !exists {
					// 	continue
					// }

					// If the current object has not been added, add it to the object mapping.
					_, exists = objectsMap[currentObj.ObjectID]
					if !exists {
						objectsMap[currentObj.ObjectID] = objectInfoFromLevelObject(currentObj.LevelObject,
							query.ExcludeSystemProperties)
					}

					// Add the next-layer object to the object mapping.
					objectsMap[nextObjectID] = objectInfoFromLevelObject(nextLevelObject, query.ExcludeSystemProperties)

					// Add the new edge to all paths of the current object.
					newPaths, pathExisted := kns.extendPathsWithNewEdge(query, currentObj.Paths, currentObj.ObjectID, nextObjectID, edge)
					if pathExisted {
						continue
					}

					// Record next-layer objects for continued expansion. They must carry ObjectType/ObjectUK because later edges such as filtered_cross_join need to query instances again.
					nextLevelObject.PathFrom = currentObj.ObjectID
					nextLevel = append(nextLevel, interfaces.LevelObjectWithPath{
						LevelObject: nextLevelObject,
						Paths:       newPaths, // Carry the expanded paths.
					})

				}
			}

			// Paths for the current batch at this level are complete; recursively process the next level.
			if len(nextLevel) > 0 {
				err = bfs(nextLevel, depth+1)
				if err != nil {
					return err
				}
				continue
			}
			// If the current batch at this level has no paths to expand, continue expanding paths for the next batch.
		}

		// Nothing was expanded at the current level; end traversal with no path.
		return nil
	}

	// Initialize first-level objects.
	var initialLevel []interfaces.LevelObjectWithPath
	for _, startObjectData := range startObjects.Datas {
		startLevelObject, visibleIdentity := levelObjectFromProjectedRow(startObjectData, startObjects)
		if !visibleIdentity {
			continue
		}

		// Create an initial empty path for each source object.
		initialPath := interfaces.RelationPath{
			Relations: []interfaces.Relation{},
			Length:    0,
		}

		initialLevel = append(initialLevel, interfaces.LevelObjectWithPath{
			LevelObject: startLevelObject,
			Paths:       []interfaces.RelationPath{initialPath},
		})
	}

	// Start breadth-first search.
	err := bfs(initialLevel, 0)
	if err != nil {
		return nil, err
	}

	logger.Debugf("路径扩展完成 - 路径ID: %d, 总路径数: %d", typePath.ID, len(paths))
	return paths, nil
}

// skipMissingBackingResource reports whether err is the backing resource of edge's relation type
// being gone and the exploration may walk past it, recording the relation type as skipped.
func skipMissingBackingResource(query *interfaces.SubGraphQueryBaseOnSource, edge *interfaces.TypeEdge, err error) bool {
	var httpErr *httperrors.HTTPError
	if query.SkippedRelations == nil || !errors.As(err, &httpErr) ||
		httpErr.ErrorCode != oerrors.OntologyQuery_KnowledgeNetwork_RelationDataSourceNotFound {
		return false
	}
	resourceID, _ := httpErr.Metadata["resource_id"].(string)
	query.SkippedRelations.Add(relationTypeIDOf(edge), resourceID)
	logger.Warnf("relation type [%s] skipped: backing resource [%s] does not exist", relationTypeIDOf(edge), resourceID)
	return true
}

// relationTypeIDOf returns the id of the relation type an edge walks.
func relationTypeIDOf(edge *interfaces.TypeEdge) string {
	if edge.RelationType.RTID != "" {
		return edge.RelationType.RTID
	}
	return edge.RelationTypeId
}

// Batch-fetch next-layer objects by relation.
func (kns *knowledgeNetworkService) getNextObjectsBatchByRelation(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	batch []interfaces.LevelObject,
	edge *interfaces.TypeEdge,
	objectType interfaces.ObjectTypeWithKeyField) (map[string]interfaces.Objects, error) {
	return kns.getNextObjectsInStep(ctx, query, batch, edge, objectType, nil)
}

// getNextObjectsInStep expands one batch of a path step. step, when set,
// carries what the step's batches share.
func (kns *knowledgeNetworkService) getNextObjectsInStep(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	batch []interfaces.LevelObject,
	edge *interfaces.TypeEdge,
	objectType interfaces.ObjectTypeWithKeyField,
	step *stepTargetFilter) (map[string]interfaces.Objects, error) {

	// Determine the next object type from the relation direction.
	var nextObjectTypeID string
	isForward := true
	if edge.Direction == interfaces.DIRECTION_FORWARD {
		nextObjectTypeID = edge.RelationType.TargetObjectTypeID
	} else {
		nextObjectTypeID = edge.RelationType.SourceObjectTypeID
		isForward = false
	}

	if step == nil {
		step = &stepTargetFilter{}
	}
	result := make(map[string]interfaces.Objects)

	if edge.RelationType.Type == interfaces.RELATION_TYPE_FILTERED_CROSS_JOIN {
		rules, ok := edge.RelationType.MappingRules.(*interfaces.FilteredCrossJoinMapping)
		if !ok {
			return nil, httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_ObjectType_InvalidParameter).
				WithErrorDetails("relation type filtered_cross_join requires FilteredCrossJoinMapping rules")
		}
		return kns.expandFilteredCrossJoin(ctx, query, batch, edge, objectType, isForward, rules)
	}

	// Process objects in batches to avoid oversized single queries.
	// batchSize := query.BatchSize
	// if batchSize <= 0 {
	// 	batchSize = 50
	// }

	// for i := 0; i < len(currentLevelObjects); i += batchSize {
	// 	end := i + batchSize
	// 	if end > len(currentLevelObjects) {
	// 		end = len(currentLevelObjects)
	// 	}

	// 	batch := currentLevelObjects[i:end]

	if _, isIndirect := edge.RelationType.MappingRules.(*interfaces.InDirectMapping); isIndirect {
		return kns.getNextObjectsByIndirectRelation(ctx, query, batch, edge, objectType, nextObjectTypeID, isForward, step)
	}

	// Build batch query conditions and also return associated view data for indirect associations.
	conditions, viewDataMap, err := kns.buildBatchConditions(ctx, query, batch, edge, isForward)
	if err != nil {
		return nil, err
	}
	if len(conditions) == 0 {
		// Skip when filter conditions cannot be built from the relation type mapping.
		// continue
		return nil, nil
	}

	nextObjects, err := kns.readNextObjects(ctx, query, nextObjectTypeID, objectType, conditions, &step.next)
	if err != nil {
		return nil, err
	}
	// logger.Debugf("从对象类[%s]中获取到的数据条数为[%d]", nextObjectTypeID, len(nextObjects.Datas))

	// Map results back to each object according to mapping rules.
	kns.mapResultsToObjects(batch, nextObjects, result, edge, isForward, viewDataMap)
	// }

	return result, nil
}

// nextObjectsQuery queries the next-layer objects matching any of conditions
// and the path's own condition, sort and limit for that object type.
func nextObjectsQuery(query *interfaces.SubGraphQueryBaseOnSource, nextObjectTypeID string,
	objectType interfaces.ObjectTypeWithKeyField, conditions []*cond.CondCfg) *interfaces.ObjectQueryBaseOnObjectType {
	nextObjectQuery := &interfaces.ObjectQueryBaseOnObjectType{
		KNID:         query.KNID,
		Branch:       query.Branch,
		ObjectTypeID: nextObjectTypeID,
		FollowPages:  true,
		CommonQueryParameters: interfaces.CommonQueryParameters{
			IncludeTypeInfo:    true,
			IncludeLogicParams: query.IncludeLogicParams,
			IgnoreLocalIndex:   query.IgnoreLocalIndex,
			// ExcludeSystemProperties: query.ExcludeSystemProperties. System fields for subgraph queries are generated by the subgraph query and do not need to be generated by object instances.
		},
	}

	nextObjectQuery.ActualCondition = groupConditions(cond.OperationOr, conditions)

	// Add filter conditions configured on the object type.
	if objectType.ActualCondition != nil {
		nextObjectQuery.ActualCondition = &cond.CondCfg{
			Operation: "and", // Combine object constraints with AND.
			SubConds:  []*cond.CondCfg{nextObjectQuery.ActualCondition, objectType.ActualCondition},
		}
	}
	// Pagination and sorting information.
	if len(objectType.Sort) > 0 {
		nextObjectQuery.Sort = objectType.Sort
	}
	if objectType.Limit > 0 {
		nextObjectQuery.Limit = objectType.Limit
	} else {
		nextObjectQuery.Limit = query.Limit // Adjust the limit as needed.
	}
	return nextObjectQuery
}

// stepTargetFilter memoizes pushdownTargetFilter for one path step, and how the
// step reads its resources by relation keys. Neither depends on the batch, so
// the step's batches resolve them once.
type stepTargetFilter struct {
	resolved  bool
	filter    *cond.CondCfg
	noTargets bool
	next      keySource // the next object type
	backing   keySource // the backing resource of an indirect relation
}

// maxPushdownTargets bounds the next-layer objects resolved up front to narrow
// a backing read. A path condition matching more objects is applied after the
// backing read instead. It is a variable so tests can disable the pushdown.
var maxPushdownTargets = 1000

// getNextObjectsByIndirectRelation expands batch through an indirect relation.
// The backing resource is read page by page, and each page's next-layer
// objects are queried before the next page is read, so reading stops as soon
// as the path's object limit is filled however large the backing resource is.
// A path condition on the next object type is resolved first when it matches
// few objects, and then narrows the backing read itself.
func (kns *knowledgeNetworkService) getNextObjectsByIndirectRelation(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	batch []interfaces.LevelObject,
	edge *interfaces.TypeEdge,
	objectType interfaces.ObjectTypeWithKeyField,
	nextObjectTypeID string, isForward bool, step *stepTargetFilter) (map[string]interfaces.Objects, error) {

	mappingRules := edge.RelationType.MappingRules.(*interfaces.InDirectMapping)
	if err := requireRelationBacking(ctx, edge, mappingRules); err != nil {
		return nil, err
	}
	if !step.resolved {
		filter, noTargets, err := kns.pushdownTargetFilter(ctx, query, objectType, nextObjectTypeID, mappingRules, isForward)
		if err != nil {
			return nil, err
		}
		step.resolved, step.filter, step.noTargets = true, filter, noTargets
	}
	if step.noTargets {
		return nil, nil
	}
	targetFilter := step.filter

	result := make(map[string]interfaces.Objects)
	limit := nextObjectsQuery(query, nextObjectTypeID, objectType, nil).Limit
	found := make(map[string]struct{})
	err := kns.scanBackingRows(ctx, query, edge, batch, mappingRules, isForward, targetFilter, &step.backing,
		func(page map[string][]map[string]any) (bool, error) {
			conditions, viewDataMap := indirectNextObjectConditions(batch, page, farMappingRules(mappingRules, isForward), isForward)
			if len(conditions) == 0 {
				return true, nil
			}
			// Every page asks for the full limit: objects found on earlier pages
			// may come back first, and relations to them still count.
			nextObjects, err := kns.readNextObjects(ctx, query, nextObjectTypeID, objectType, conditions, &step.next)
			if err != nil {
				return false, err
			}
			// Keep objects already found, and new ones while the limit has room.
			accepted := nextObjects.Datas[:0:0]
			for index, nextObject := range nextObjects.Datas {
				levelObject, visible := levelObjectFromProjectedRow(nextObject, nextObjects)
				key := levelObject.ObjectID
				if !visible {
					key = fmt.Sprintf("hidden:%p:%d", nextObjects.Datas, index)
				}
				if _, exists := found[key]; !exists {
					if limit > 0 && len(found) >= limit {
						continue
					}
					found[key] = struct{}{}
				}
				accepted = append(accepted, nextObject)
			}
			nextObjects.Datas = accepted
			pageResult := make(map[string]interfaces.Objects)
			kns.mapResultsToObjects(batch, nextObjects, pageResult, edge, isForward, viewDataMap)
			for objectID, objects := range pageResult {
				merged, exists := result[objectID]
				if !exists {
					result[objectID] = objects
					continue
				}
				merged.Datas = append(merged.Datas, objects.Datas...)
				if merged.TotalCount != nil && objects.TotalCount != nil {
					merged.TotalCount = new(*merged.TotalCount + *objects.TotalCount)
				} else {
					merged.TotalCount = nil
				}
				result[objectID] = merged
			}
			return limit <= 0 || len(found) < limit, nil
		})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// pushdownTargetFilter resolves a path condition on the next object type to
// the backing-resource values of the objects it matches, so the backing read
// skips rows whose far end cannot satisfy it. It applies to a single-field far
// mapping and a condition matching at most maxPushdownTargets objects;
// otherwise it returns no filter and the condition applies after the read.
// noTargets reports that no object matches, so the relation step is empty.
func (kns *knowledgeNetworkService) pushdownTargetFilter(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	objectType interfaces.ObjectTypeWithKeyField,
	nextObjectTypeID string,
	mappingRules *interfaces.InDirectMapping, isForward bool) (filter *cond.CondCfg, noTargets bool, err error) {

	rules := farMappingRules(mappingRules, isForward)
	if objectType.ActualCondition == nil || len(rules) != 1 {
		return nil, false, nil
	}
	targets, err := kns.ots.GetObjectsByObjectTypeID(ctx, &interfaces.ObjectQueryBaseOnObjectType{
		KNID:            query.KNID,
		Branch:          query.Branch,
		ObjectTypeID:    nextObjectTypeID,
		ActualCondition: objectType.ActualCondition,
		FollowPages:     true,
		PageQuery:       interfaces.PageQuery{Limit: maxPushdownTargets + 1, Sort: objectType.Sort},
		CommonQueryParameters: interfaces.CommonQueryParameters{
			IgnoreLocalIndex: query.IgnoreLocalIndex,
		},
	})
	if err != nil {
		return nil, false, err
	}
	if len(targets.Datas) > maxPushdownTargets {
		return nil, false, nil
	}
	return farKeyFilter(targets.Datas, rules[0], isForward)
}

// farKeyFilter builds the backing-resource filter matching the far-end key of
// objects through a single-field far mapping rule. noTargets reports that no
// object carries a key, so no backing row can reach any of them.
func farKeyFilter(objects []map[string]any, rule interfaces.Mapping, isForward bool) (*cond.CondCfg, bool, error) {
	// A far rule maps backing -> object forward, and object -> backing reverse.
	objectProperty, backingField := rule.TargetProp.Name, rule.SourceProp.Name
	if !isForward {
		objectProperty, backingField = rule.SourceProp.Name, rule.TargetProp.Name
	}
	values := make([]any, 0, len(objects))
	for _, object := range objects {
		if value, exists := object[objectProperty]; exists && value != nil {
			values = append(values, value)
		}
	}
	if len(values) == 0 {
		return nil, true, nil
	}
	return &cond.CondCfg{Name: backingField, Operation: "in", ValueFrom: "const", Value: values}, false, nil
}

// Map query results back to each object.
func (kns *knowledgeNetworkService) mapResultsToObjects(currentLevelObjects []interfaces.LevelObject,
	nextObjects interfaces.Objects, result map[string]interfaces.Objects,
	edge *interfaces.TypeEdge, isForward bool,
	viewDataMap map[string][]map[string]any) {

	// An indirect relation is checked through an index of each object's backing
	// rows: one lookup per pair instead of a scan of every row.
	indirectRules, isIndirect := edge.RelationType.MappingRules.(*interfaces.InDirectMapping)
	type nextKey struct {
		key string
		ok  bool
	}
	var nextKeys []nextKey
	if isIndirect {
		nextKeys = make([]nextKey, len(nextObjects.Datas))
		for index, nextObj := range nextObjects.Datas {
			nextKeys[index].key, nextKeys[index].ok = logics.IndirectNextObjectKey(nextObj, indirectRules, isForward)
		}
	}

	// Filter next-layer objects that belong to each object according to mapping rules.
	for _, levelObj := range currentLevelObjects {
		filteredObjects := interfaces.Objects{
			Datas:      []map[string]any{},
			ObjectType: nextObjects.ObjectType,
			TotalCount: new(int64(0)),
		}

		var viewIndex logics.IndirectViewIndex
		if isIndirect {
			viewIndex = logics.IndexIndirectViewData(levelObj.ObjectData, indirectRules, isForward, viewDataMap[levelObj.ObjectID])
		}
		for index, nextObj := range nextObjects.Datas {
			related := false
			if isIndirect {
				related = viewIndex.Relates(nextKeys[index].key, nextKeys[index].ok)
			} else {
				related = kns.isObjectRelated(levelObj.ObjectData, nextObj, edge, isForward, nil)
			}
			if related {
				filteredObjects.Datas = append(filteredObjects.Datas, nextObj)
				*filteredObjects.TotalCount++
			}
		}

		if len(filteredObjects.Datas) > 0 {
			result[levelObj.ObjectID] = filteredObjects
		}
	}
}

// Determine whether objects are associated according to mapping rules.
func (kns *knowledgeNetworkService) isObjectRelated(currentObjectData map[string]any,
	nextObject map[string]any, edge *interfaces.TypeEdge, isForward bool,
	viewData []map[string]any) bool {

	switch mappingRules := edge.RelationType.MappingRules.(type) {
	case []interfaces.Mapping:
		// Check whether direct mapping conditions are satisfied.
		return logics.CheckDirectMappingConditions(currentObjectData, nextObject, mappingRules, isForward)

	case *interfaces.InDirectMapping:
		// Indirect mapping check logic.
		// Needs to be implemented according to specific business rules.
		return logics.CheckIndirectMappingConditionsWithViewData(currentObjectData, nextObject, mappingRules, isForward, viewData)

	case *interfaces.FilteredCrossJoinMapping:
		// Pairing is done in expandFilteredCrossJoin; this path is not used for that type.
		return false
	}

	return false
}

// Build batch query conditions.
func (kns *knowledgeNetworkService) buildBatchConditions(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	currentLevelObjects []interfaces.LevelObject,
	edge *interfaces.TypeEdge,
	isForward bool) ([]*cond.CondCfg, map[string][]map[string]any, error) {

	var conditions []*cond.CondCfg
	viewDataMap := make(map[string][]map[string]any) // objectID -> []viewData

	// Handle direct mappings first.
	directObjects := make([]interfaces.LevelObject, 0)
	indirectObjects := make([]interfaces.LevelObject, 0)

	for _, levelObj := range currentLevelObjects {
		switch edge.RelationType.MappingRules.(type) {
		case []interfaces.Mapping:
			directObjects = append(directObjects, levelObj)
		case *interfaces.InDirectMapping:
			indirectObjects = append(indirectObjects, levelObj)
		}
	}

	// Handle direct mappings.
	if len(directObjects) > 0 {
		directConditions, err := logics.BuildDirectBatchConditions(directObjects, edge, isForward)
		if err != nil {
			return nil, nil, err
		}
		conditions = append(conditions, directConditions...)
	}

	// Handle indirect mappings by batch-querying view data.
	if len(indirectObjects) > 0 {
		indirectConditions, indirectViewData, err := kns.buildIndirectBatchConditions(ctx, query, indirectObjects, edge, isForward)
		if err != nil {
			return nil, nil, err
		}
		conditions = append(conditions, indirectConditions...)

		// Merge view data mappings.
		for k, v := range indirectViewData {
			viewDataMap[k] = v
		}
	}

	return conditions, viewDataMap, nil
}

// Build batch conditions for indirect mappings and return view data mappings.
func (kns *knowledgeNetworkService) buildIndirectBatchConditions(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	currentLevelObjects []interfaces.LevelObject,
	edge *interfaces.TypeEdge, isForward bool) ([]*cond.CondCfg, map[string][]map[string]any, error) {

	mappingRules := edge.RelationType.MappingRules.(*interfaces.InDirectMapping)
	if err := requireRelationBacking(ctx, edge, mappingRules); err != nil {
		return nil, nil, err
	}

	// Batch-query view data for all objects.
	batchViewData, err := kns.batchGetViewData(ctx, query, edge, currentLevelObjects, mappingRules, isForward)
	if err != nil {
		return nil, nil, err
	}

	conditions, viewDataMap := indirectNextObjectConditions(currentLevelObjects, batchViewData,
		farMappingRules(mappingRules, isForward), isForward)
	return conditions, viewDataMap, nil
}

// requireRelationBacking rejects an indirect relation without a backing
// resource before any request is sent.
func requireRelationBacking(ctx context.Context, edge *interfaces.TypeEdge, mappingRules *interfaces.InDirectMapping) error {
	if mappingRules.BackingDataSource != nil && mappingRules.BackingDataSource.ID != "" {
		return nil
	}
	localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "OntologyQuery.Validation.Detail.RelationViewIDRequired", map[string]any{"relationType": edge.RelationType.RTName})
	if renderErr != nil {
		logger.Errorf("localized message rendering failed: %v", renderErr)
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
		oerrors.OntologyQuery_ObjectType_InvalidParameter).
		WithErrorDetails(localizedText)
}

// farMappingRules returns the rules between the backing resource and the next
// object in the walking direction.
func farMappingRules(mappingRules *interfaces.InDirectMapping, isForward bool) []interfaces.Mapping {
	if isForward {
		return mappingRules.TargetMappingRules
	}
	return mappingRules.SourceMappingRules
}

// indirectNextObjectConditions builds the next-object filter from the backing
// rows of each current object, and returns the rows of the objects that have
// any for the later association check. A row whose far key has a null or
// missing component reaches no object, so it is left out of both.
func indirectNextObjectConditions(currentLevelObjects []interfaces.LevelObject,
	batchViewData map[string][]map[string]any, targetMappingRules []interfaces.Mapping,
	isForward bool) ([]*cond.CondCfg, map[string][]map[string]any) {

	var conditions []*cond.CondCfg
	viewDataMap := make(map[string][]map[string]any)
	var inValues []any
	var inField string
	// Build query conditions for each object.
	for _, levelObj := range currentLevelObjects {
		objectViewData := joinableRows(batchViewData[levelObj.ObjectID], targetMappingRules, isForward)
		if len(objectViewData) == 0 {
			continue
		}

		// Save view data mappings for later object association checks.
		viewDataMap[levelObj.ObjectID] = objectViewData

		// Keep each backing row's composite key grouped with AND, then join rows with OR.
		recordConditions := []*cond.CondCfg{}
		seenTargetKeys := make(map[string]struct{}, len(objectViewData))
		for _, viewData := range objectViewData {
			viewConditions, targetField, inValue := logics.BuildCondition(nil, targetMappingRules, isForward, viewData)
			if len(targetMappingRules) == 1 {
				inValues = append(inValues, inValue)
				inField = targetField
				continue
			}

			targetKey := conditionTupleKey(viewConditions)
			if _, exists := seenTargetKeys[targetKey]; exists {
				continue
			}
			seenTargetKeys[targetKey] = struct{}{}

			recordCondition := groupConditions(cond.OperationAnd, viewConditions)
			if recordCondition != nil {
				recordConditions = append(recordConditions, recordCondition)
			}
		}

		objectCondition := groupConditions(cond.OperationOr, recordConditions)
		if objectCondition != nil {
			conditions = append(conditions, objectCondition)
		}
	}

	if len(targetMappingRules) == 1 && len(inValues) > 0 {
		return []*cond.CondCfg{
			{
				Name:      inField,
				Operation: "in",
				ValueFrom: "const",
				Value:     inValues,
			},
		}, viewDataMap
	}
	return conditions, viewDataMap
}

// joinableRows returns the rows with a full key through rules.
func joinableRows(rows []map[string]any, rules []interfaces.Mapping, isForward bool) []map[string]any {
	joinable := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if logics.HasMappingValues(rules, isForward, row) {
			joinable = append(joinable, row)
		}
	}
	return joinable
}

func groupConditions(operation string, conditions []*cond.CondCfg) *cond.CondCfg {
	switch len(conditions) {
	case 0:
		return nil
	case 1:
		return conditions[0]
	}

	if len(conditions) <= cond.MaxSubCondition {
		return &cond.CondCfg{
			Operation: operation,
			SubConds:  conditions,
		}
	}

	grouped := make([]*cond.CondCfg, 0, (len(conditions)+cond.MaxSubCondition-1)/cond.MaxSubCondition)
	for start := 0; start < len(conditions); start += cond.MaxSubCondition {
		end := start + cond.MaxSubCondition
		if end > len(conditions) {
			end = len(conditions)
		}
		grouped = append(grouped, groupConditions(operation, conditions[start:end]))
	}

	return groupConditions(operation, grouped)
}

func conditionTupleKey(conditions []*cond.CondCfg) string {
	var key strings.Builder
	for _, condition := range conditions {
		fmt.Fprintf(&key, "%d:%s", len(condition.Name), condition.Name)
		if condition.Value == nil {
			key.WriteString("N;")
			continue
		}
		value := fmt.Sprint(condition.Value)
		fmt.Fprintf(&key, "V%d:%s;", len(value), value)
	}
	return key.String()
}

// maxIndirectBackingRows bounds the backing rows read for one batch of up to 50
// current objects before the read fails. Path expansion stops reading once its
// object limit is filled, so only a batch that has to exhaust a very large
// backing table reaches it; it then fails instead of returning a partial
// relation set.
const maxIndirectBackingRows = 100000

// Batch-fetch view data: every backing row of currentLevelObjects.
func (kns *knowledgeNetworkService) batchGetViewData(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	edge *interfaces.TypeEdge,
	currentLevelObjects []interfaces.LevelObject,
	mappingRules *interfaces.InDirectMapping, isForward bool) (map[string][]map[string]any, error) {
	return kns.collectBackingRows(ctx, query, edge, currentLevelObjects, mappingRules, isForward, nil)
}

// collectBackingRows returns every backing row of currentLevelObjects that
// also satisfies targetFilter, grouped by current object.
func (kns *knowledgeNetworkService) collectBackingRows(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	edge *interfaces.TypeEdge,
	currentLevelObjects []interfaces.LevelObject,
	mappingRules *interfaces.InDirectMapping, isForward bool,
	targetFilter *cond.CondCfg) (map[string][]map[string]any, error) {
	result := make(map[string][]map[string]any)
	err := kns.scanBackingRows(ctx, query, edge, currentLevelObjects, mappingRules, isForward, targetFilter, &keySource{},
		func(page map[string][]map[string]any) (bool, error) {
			for objectID, rows := range page {
				result[objectID] = append(result[objectID], rows...)
			}
			return true, nil
		})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// scanBackingRows reads the backing rows of currentLevelObjects page by page
// and hands each page, grouped by current object, to visit until visit returns
// false or the rows run out. targetFilter, when set, narrows the rows on the
// far side of the relation. source carries how the backing resource is read by
// keys from one call to the next.
func (kns *knowledgeNetworkService) scanBackingRows(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnSource,
	edge *interfaces.TypeEdge,
	currentLevelObjects []interfaces.LevelObject,
	mappingRules *interfaces.InDirectMapping, isForward bool,
	targetFilter *cond.CondCfg, source *keySource,
	visit func(page map[string][]map[string]any) (bool, error)) error {

	if mappingRules.BackingDataSource == nil ||
		mappingRules.BackingDataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE ||
		strings.TrimSpace(mappingRules.BackingDataSource.ID) == "" {
		backingType := ""
		if mappingRules.BackingDataSource != nil {
			backingType = mappingRules.BackingDataSource.Type
		}
		return logics.UnsupportedRelationBackingDataSourceError(ctx, backingType)
	}
	if kns.proxy == nil {
		return httperrors.NewHTTPError(ctx, http.StatusServiceUnavailable,
			oerrors.OntologyQuery_InternalError_CheckPermissionFailed).
			WithErrorDetails("knowledge network proxy resolver is not configured")
	}
	relationTypeID := relationTypeIDOf(edge)
	proxyContext, err := logics.ResolveDataProxy(ctx, kns.proxy, interfaces.TrustedProxyBinding{
		KNID:       query.KNID,
		ChildType:  interfaces.PermissionResourceTypeRelationType,
		ChildID:    relationTypeID,
		TargetType: interfaces.ProxyTargetTypeResource,
		TargetID:   mappingRules.BackingDataSource.ID,
		Operation:  interfaces.PermissionOperationQueryData,
	})
	if err != nil {
		return err
	}
	// A nil proxy context means the draft or a history version: read as the caller.
	if proxyContext != nil {
		ctx = interfaces.WithTrustedProxyContext(ctx, proxyContext)
	}

	batchSize := 50 // Batch size for view queries.
	var mappingRulesToUse, farMappingRules []interfaces.Mapping
	if isForward {
		mappingRulesToUse, farMappingRules = mappingRules.SourceMappingRules, mappingRules.TargetMappingRules
	} else {
		mappingRulesToUse, farMappingRules = mappingRules.TargetMappingRules, mappingRules.SourceMappingRules
	}

	// Pages are only stable under a total order. Sorting by the backing fields
	// of both sides orders every distinct pair; identical rows are
	// interchangeable.
	backingSort := []*interfaces.SortParams{}
	for _, field := range append(backingFields(mappingRulesToUse, isForward, true),
		backingFields(farMappingRules, isForward, false)...) {
		backingSort = append(backingSort, &interfaces.SortParams{Field: field, Direction: interfaces.ASC_DIRECTION})
	}

	tooManyRows := errors.New("too many backing rows")
	// Process objects by batch.
	for i := 0; i < len(currentLevelObjects); i += batchSize {
		rowsRead := 0
		end := i + batchSize
		if end > len(currentLevelObjects) {
			end = len(currentLevelObjects)
		}

		batch := currentLevelObjects[i:end]

		// Build combined query conditions for all objects in the batch.
		batchConditions := []*cond.CondCfg{}
		objectMapping := make(map[int]string) // Mapping from condition index to object ID.
		var inValues []any
		var inField string
		for _, levelObj := range batch {
			// An object with a null or missing near key has no backing rows.
			if !logics.HasMappingValues(mappingRulesToUse, isForward, levelObj.ObjectData) {
				continue
			}
			objectConditions, targetField, inValue := logics.BuildCondition(nil, mappingRulesToUse, isForward, levelObj.ObjectData)
			inValues = append(inValues, inValue)
			inField = targetField

			objectCondition := groupConditions(cond.OperationAnd, objectConditions)
			if objectCondition == nil {
				continue
			}
			batchConditions = append(batchConditions, objectCondition)
			objectMapping[len(batchConditions)-1] = levelObj.ObjectID
		}
		// No object in the batch has a key: without a filter the read would
		// return the whole backing resource.
		if len(batchConditions) == 0 {
			continue
		}

		var filters *cond.CondCfg
		if len(mappingRulesToUse) == 1 && len(inValues) > 0 {
			filters = &cond.CondCfg{
				Name:      inField,
				Operation: "in",
				ValueFrom: "const",
				Value:     inValues,
			}
		} else {
			filters = groupConditions(cond.OperationOr, batchConditions)
		}
		stopped := false
		var visitErr error
		visitRows := func(rows []map[string]any) (bool, error) {
			page := make(map[string][]map[string]any)
			kns.mapViewDataToObjects(rows, batchConditions, objectMapping, mappingRules, isForward, page)
			more, err := visit(page)
			stopped, visitErr = !more, err
			return more, err
		}
		// read hands each page of rows matching filter to consume.
		read := func(filter *cond.CondCfg, consume func(rows []map[string]any) (bool, error)) error {
			params := interfaces.ResourceDataQueryParams{
				IgnoreLocalIndex: &query.IgnoreLocalIndex,
				Sort:             backingSort,
			}
			if filter != nil {
				params.FilterCondition = logics.CondCfgToFilterMap(filter)
			}
			return logics.ScanResourceData(ctx, kns.vba, mappingRules.BackingDataSource.ID, params,
				func(rows []map[string]any) (bool, error) {
					rowsRead += len(rows)
					if rowsRead > maxIndirectBackingRows {
						return false, tooManyRows
					}
					logger.Debugf("relation [%s] from resource [%s] rows [%d]", edge.RelationType.RTName, mappingRules.BackingDataSource.ID, len(rows))
					return consume(rows)
				})
		}

		var err error
		if source.access == keyPushed {
			pushed := filters
			if targetFilter != nil {
				pushed = groupConditions(cond.OperationAnd, []*cond.CondCfg{filters, targetFilter})
			}
			err = read(pushed, visitRows)
			if visitErr == nil && rowsRead == 0 && isRefusedCondition(err) {
				source.access = kns.resourceKeyAccess(ctx, mappingRules.BackingDataSource.ID, filters, targetFilter,
					func(field string) string { return field })
			}
		}
		// The target filter only narrows the read, so these reads leave it out.
		switch source.access {
		case keyChunked, keySingle:
			readParts := func() {
				for _, part := range splitKeys(filters, source.access) {
					if err = read(part, visitRows); err != nil || stopped {
						return
					}
				}
			}
			readParts()
			if source.access == keyChunked && visitErr == nil && rowsRead == 0 && isRefusedCondition(err) {
				source.access = keySingle
				readParts()
			}
		case keyMatched:
			err = nil
			if !source.loaded {
				var all []map[string]any
				err = read(nil, func(rows []map[string]any) (bool, error) {
					all = append(all, rows...)
					return true, nil
				})
				if err == nil {
					source.rows, source.loaded = all, true
				}
			}
			if err == nil {
				_, _ = visitRows(source.rows)
			}
		}
		if visitErr != nil {
			return visitErr
		}
		if errors.Is(err, tooManyRows) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails(fmt.Sprintf("relation [%s] needs more than %d backing rows for one batch of objects; add conditions to narrow the query",
					edge.RelationType.RTName, maxIndirectBackingRows))
		}
		if downstream, ok := interfaces.AsVegaDownstreamError(err); ok && downstream.IsClientError() {
			// A missing backing resource gets its own code, with the relation type and
			// resource ids; 401/403 and the other 4xx keep their pass-through code.
			if downstream.StatusCode == http.StatusNotFound {
				return httperrors.NewHTTPError(ctx, http.StatusNotFound, oerrors.OntologyQuery_KnowledgeNetwork_RelationDataSourceNotFound).
					WithErrorDetails(fmt.Sprintf("backing data resource %s of relation type %s does not exist",
						mappingRules.BackingDataSource.ID, relationTypeID)).
					WithMetadata(map[string]any{"relation_type_id": relationTypeID, "resource_id": mappingRules.BackingDataSource.ID})
			}
			return httperrors.NewHTTPError(ctx, downstream.StatusCode,
				relationDownstreamErrorCode(downstream.StatusCode)).
				WithErrorDetails(downstream.ClientMessage())
		}
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				oerrors.OntologyQuery_ObjectType_InternalError_GetViewDataByIDFailed).
				WithErrorDetails("relation backing resource query failed")
		}
		if stopped {
			return nil
		}
	}

	return nil
}

// isRefusedCondition reports Vega refusing a backing read as invalid.
func isRefusedCondition(err error) bool {
	downstream, ok := interfaces.AsVegaDownstreamError(err)
	return ok && downstream.StatusCode == http.StatusBadRequest
}

// backingFields returns the backing-resource fields of mapping rules. near
// selects the rules between the current object and the backing resource; the
// others lie between the backing resource and the next object.
func backingFields(rules []interfaces.Mapping, isForward, near bool) []string {
	fields := make([]string, 0, len(rules))
	for _, rule := range rules {
		// Near rules map object -> backing (target side is backing); far rules
		// map backing -> object (source side is backing). Reverse swaps both.
		if near == isForward {
			fields = append(fields, rule.TargetProp.Name)
		} else {
			fields = append(fields, rule.SourceProp.Name)
		}
	}
	return fields
}

func relationDownstreamErrorCode(statusCode int) string {
	switch statusCode {
	case http.StatusUnauthorized:
		return httperrors.PublicError_Unauthorized
	case http.StatusForbidden:
		return httperrors.PublicError_Forbidden
	case http.StatusNotFound:
		return httperrors.PublicError_NotFound
	case http.StatusConflict:
		return httperrors.PublicError_Conflict
	default:
		return oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter
	}
}

// Map view data back to each object.
func (kns *knowledgeNetworkService) mapViewDataToObjects(viewData []map[string]any,
	batchConditions []*cond.CondCfg,
	objectMapping map[int]string,
	mappingRules *interfaces.InDirectMapping,
	isForward bool,
	result map[string][]map[string]any) {

	for _, data := range viewData {
		// Find which object this view data belongs to.
		for condIndex, objectID := range objectMapping {
			if condIndex >= len(batchConditions) {
				continue
			}

			var mappingRulesToUse []interfaces.Mapping
			if isForward {
				mappingRulesToUse = mappingRules.SourceMappingRules
			} else {
				mappingRulesToUse = mappingRules.TargetMappingRules
			}

			// Check whether view data satisfies this object's query conditions.
			if logics.CheckViewDataMatchesCondition(data, batchConditions[condIndex], mappingRulesToUse, isForward) {
				if result[objectID] == nil {
					result[objectID] = make([]map[string]any, 0)
				}
				result[objectID] = append(result[objectID], data)
				break // One view record belongs to only one object.
			}
		}
	}
}

// Add a new edge to the path set and check for duplicate paths.
func (kns *knowledgeNetworkService) extendPathsWithNewEdge(query *interfaces.SubGraphQueryBaseOnSource,
	paths []interfaces.RelationPath,
	sourceObjectID string, targetObjectID string, edge interfaces.TypeEdge) ([]interfaces.RelationPath, bool) {

	var newPaths []interfaces.RelationPath
	var pathExisted bool

	for _, path := range paths {
		// Check whether this path ends with sourceObjectID.
		if !kns.isPathEndsWith(path, sourceObjectID) {
			continue
		}

		// Create a new path by deep copy.
		newPath := interfaces.RelationPath{
			Relations: make([]interfaces.Relation, len(path.Relations)),
			Length:    path.Length + 1,
		}
		copy(newPath.Relations, path.Relations)

		// Add the new edge.
		newPath.Relations = append(newPath.Relations, interfaces.Relation{
			RelationTypeId:   edge.RelationTypeId,
			RelationTypeName: edge.RelationType.RTName,
			SourceObjectId:   sourceObjectID,
			TargetObjectId:   targetObjectID,
		})

		// Build a path key to detect cycles.
		pathKey := ""
		for _, edge := range newPath.Relations {
			pathKey = fmt.Sprintf("%s-%s:%s->%s", pathKey, edge.RelationTypeId, edge.SourceObjectId, edge.TargetObjectId)
		}
		if query.Visited[pathKey] {
			logger.Warnf("检测到重复路径: %s", pathKey)
			pathExisted = true
		}
		query.Visited[pathKey] = true

		newPaths = append(newPaths, newPath)
	}

	return newPaths, pathExisted
}

// Check whether the path ends with the specified object ID.
func (kns *knowledgeNetworkService) isPathEndsWith(path interfaces.RelationPath, objectID string) bool {
	if len(path.Relations) == 0 {
		// For an empty path, check whether it is the source object.
		// Additional logic is needed here to track the source object; return true for now.
		return true
	}

	// Check whether the target object of the last edge matches.
	lastEdge := path.Relations[len(path.Relations)-1]
	return lastEdge.TargetObjectId == objectID
}

// Build a relation subgraph from a set of object instances.
func (kns *knowledgeNetworkService) SearchSubgraphByObjects(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects) (interfaces.ObjectSubGraph, error) {

	ctx, span := oteltrace.StartNamedInternalSpan(ctx, "基于一组对象实例组织关系子图")
	defer span.End()

	var result interfaces.ObjectSubGraph
	if query == nil || query.Branch != interfaces.MAIN_BRANCH {
		return result, httperrors.NewHTTPError(ctx, http.StatusBadRequest,
			oerrors.OntologyQuery_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("only the published main branch can be queried")
	}
	result.Objects = make(map[string]interfaces.ObjectInfoInSubgraph)
	result.IsolatedObjects = make(map[string]interfaces.ObjectInfoInSubgraph)
	result.RelationPaths = []interfaces.RelationPath{}

	// 1. Handle input object instances, then validate and query object data.
	objectsByType, objectTypeMap, err := kns.processInputObjects(ctx, query)
	if err != nil {
		return result, err
	}

	if len(objectsByType) == 0 {
		return result, nil
	}

	// 2. Discover related relation types.
	allRelationTypes, err := kns.discoverRelationTypes(ctx, query, objectTypeMap)
	if err != nil {
		return result, err
	}
	permissionSnapshot, err := kns.requireFullRelationInputs(ctx, query.KNID, objectTypeMap, allRelationTypes)
	if err != nil {
		return result, err
	}
	ctx = interfaces.WithDataPermissionSnapshot(ctx, permissionSnapshot)
	if permissionSnapshot == nil && len(objectTypeMap) > 0 {
		if _, combined := kns.propertyAccess.(interfaces.DataPermissionsService); combined {
			ctx = interfaces.WithLegacyDataPermissions(ctx)
		}
	}

	// 3. Match relations.
	relations, objectsInRelations, err := kns.matchRelations(ctx, query, objectsByType, allRelationTypes)
	if err != nil {
		return result, err
	}

	// 4. Build the subgraph.
	result = kns.buildSubgraphFromObjects(query, objectsByType, relations, objectsInRelations)

	return result, nil
}

// Handle input object instances, then validate and query object data.
func (kns *knowledgeNetworkService) processInputObjects(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects) (map[string][]interfaces.LevelObject, map[string]*interfaces.ObjectType, error) {

	objectsByType := make(map[string][]interfaces.LevelObject)
	objectTypeMap := make(map[string]*interfaces.ObjectType)

	// Group input objects by object type.
	typeGroups := make(map[string][]interfaces.InputObjectInstance)
	for _, entry := range query.Entries {
		typeGroups[entry.ObjectTypeID] = append(typeGroups[entry.ObjectTypeID], entry)
	}

	// For each object type, batch-query object data.
	for otID, entries := range typeGroups {
		// Get object type information.
		objectType, exists, err := kns.omAccess.GetObjectType(ctx, query.KNID, query.Branch, otID)
		if err != nil {
			if versionErr, ok := logics.KNVersionError(ctx, err); ok {
				return nil, nil, versionErr
			}
			return nil, nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed).WithErrorDetails(err.Error())
		}
		if !exists {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "OntologyQuery.Validation.Detail.ObjectTypeNotFound", map[string]any{"objectTypeID": otID})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return nil, nil, httperrors.NewHTTPError(ctx, http.StatusNotFound,
				oerrors.OntologyQuery_ObjectType_ObjectTypeNotFound).WithErrorDetails(localizedText)
		}
		objectTypeMap[otID] = &objectType

		// Build the unique identity condition.
		instanceIdentities := make([]map[string]any, len(entries))
		for i, entry := range entries {
			instanceIdentities[i] = entry.InstanceIdentity
		}
		ukCond := logics.BuildInstanceIdentitiesCondition(instanceIdentities)

		// Queryobject data.
		objectQuery := &interfaces.ObjectQueryBaseOnObjectType{
			ActualCondition: ukCond,
			FollowPages:     true,
			PageQuery: interfaces.PageQuery{
				Limit:     interfaces.MAX_LIMIT,
				NeedTotal: false,
			},
			KNID:         query.KNID,
			Branch:       query.Branch,
			ObjectTypeID: otID,
			CommonQueryParameters: interfaces.CommonQueryParameters{
				IncludeTypeInfo:    true,
				IncludeLogicParams: query.IncludeLogicParams,
				IgnoreLocalIndex:   query.IgnoreLocalIndex,
			},
		}

		objects, err := kns.ots.GetObjectsByObjectTypeID(ctx, objectQuery)
		if err != nil {
			return nil, nil, err
		}

		// Build the LevelObject list.
		levelObjects := make([]interfaces.LevelObject, 0, len(objects.Datas))
		for _, objData := range objects.Datas {
			levelObject, visibleIdentity := levelObjectFromProjectedRow(objData, objects)
			if !visibleIdentity {
				continue
			}
			levelObjects = append(levelObjects, levelObject)
		}
		objectsByType[otID] = levelObjects
	}

	return objectsByType, objectTypeMap, nil
}

// Discover relation types related to the input object types.
func (kns *knowledgeNetworkService) discoverRelationTypes(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects, objectTypeMap map[string]*interfaces.ObjectType) (map[string]interfaces.RelationType, error) {

	// Extract the set of all object type IDs.
	objectTypeIDs := make([]string, 0, len(objectTypeMap))
	for otID := range objectTypeMap {
		objectTypeIDs = append(objectTypeIDs, otID)
	}

	// Query all related relation types at once.
	relationTypes, err := kns.omAccess.ListRelationTypes(ctx, query.KNID, query.Branch, interfaces.RelationTypesQuery{
		SourceObjectTypeIDs: objectTypeIDs,
		TargetObjectTypeIDs: objectTypeIDs,
	})
	if err != nil {
		if versionErr, ok := logics.KNVersionError(ctx, err); ok {
			return nil, versionErr
		}
		return nil, err
	}

	// Collect and filter relation types, ensuring both source and target are in the input set.
	allRelationTypes := make(map[string]interfaces.RelationType) // key: relationTypeID
	for _, rt := range relationTypes {
		if query.AuthorizedRelationTypeIDs != nil {
			if _, allowed := query.AuthorizedRelationTypeIDs[rt.RTID]; !allowed {
				continue
			}
		}
		// Ensure both source and target are in the input set.
		if _, exists := objectTypeMap[rt.SourceObjectTypeID]; !exists {
			continue
		}
		if _, exists := objectTypeMap[rt.TargetObjectTypeID]; !exists {
			continue
		}
		allRelationTypes[rt.RTID] = rt
	}

	return allRelationTypes, nil
}

// Match relations between object instances.
func (kns *knowledgeNetworkService) matchRelations(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects,
	objectsByType map[string][]interfaces.LevelObject,
	allRelationTypes map[string]interfaces.RelationType) ([]interfaces.Relation, map[string]bool, error) {

	relations := []interfaces.Relation{}
	objectsInRelations := make(map[string]bool) // Record object IDs that participate in relations.

	// Directly iterate over all relation types.
	for _, relationType := range allRelationTypes {

		logger.Debugf("匹配关系类: %s, 源对象类型: %s, 目标对象类型: %s", relationType.RTID, relationType.SourceObjectTypeID, relationType.TargetObjectTypeID)

		sourceOTID := relationType.SourceObjectTypeID
		targetOTID := relationType.TargetObjectTypeID

		sourceObjects := objectsByType[sourceOTID]
		targetObjects := objectsByType[targetOTID]

		if len(sourceObjects) == 0 || len(targetObjects) == 0 {
			continue
		}

		// Build TypeEdge to reuse existing logic.
		edge := &interfaces.TypeEdge{
			RelationTypeId:     relationType.RTID,
			RelationType:       relationType,
			SourceObjectTypeId: sourceOTID,
			TargetObjectTypeId: targetOTID,
			Direction:          interfaces.DIRECTION_FORWARD,
		}

		// Use the relation type source and target object sets to match relations and return matched relations.
		matchedRelations, err := kns.matchRelationsForPair(ctx, query, sourceObjects, targetObjects, edge)
		if err != nil {
			if rules, ok := relationType.MappingRules.(*interfaces.FilteredCrossJoinMapping); ok &&
				(cond.ContainsLikeCondition(rules.SourceCondition) || cond.ContainsLikeCondition(rules.TargetCondition)) {
				return nil, nil, err
			}
			logger.Warnf("Relation matching failed for relation type [%s]", relationType.RTID)
			continue
		}

		// Add to the result.
		for _, rel := range matchedRelations {
			relations = append(relations, rel)
			objectsInRelations[rel.SourceObjectId] = true
			objectsInRelations[rel.TargetObjectId] = true
		}
	}

	return relations, objectsInRelations, nil
}

// Match relations between a pair of object types.
func (kns *knowledgeNetworkService) matchRelationsForPair(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects,
	sourceObjects []interfaces.LevelObject,
	targetObjects []interfaces.LevelObject,
	edge *interfaces.TypeEdge) ([]interfaces.Relation, error) {

	// Determine the relation type and handle direct and indirect associations separately.
	switch edge.RelationType.MappingRules.(type) {
	case []interfaces.Mapping:
		// Direct association: match directly with existing targetObjects to avoid database queries.
		return kns.matchDirectRelations(sourceObjects, targetObjects, edge)

	case *interfaces.InDirectMapping:
		// Indirect association: query view data, but match only input target objects.
		return kns.matchIndirectRelations(ctx, query, sourceObjects, targetObjects, edge)

	case *interfaces.FilteredCrossJoinMapping:
		return kns.matchFilteredCrossJoinRelations(ctx, query, sourceObjects, targetObjects, edge)
	}

	return []interfaces.Relation{}, nil
}

// Match direct associations without querying the database.
func (kns *knowledgeNetworkService) matchDirectRelations(
	sourceObjects []interfaces.LevelObject,
	targetObjects []interfaces.LevelObject,
	edge *interfaces.TypeEdge) ([]interfaces.Relation, error) {

	relations := []interfaces.Relation{}
	mappingRules := edge.RelationType.MappingRules.([]interfaces.Mapping)

	// Directly iterate over source and target objects for matching.
	for _, sourceObj := range sourceObjects {
		for _, targetObj := range targetObjects {
			if logics.CheckDirectMappingConditions(sourceObj.ObjectData, targetObj.ObjectData, mappingRules, true) {
				relations = append(relations, interfaces.Relation{
					RelationTypeId:   edge.RelationTypeId,
					RelationTypeName: edge.RelationType.RTName,
					SourceObjectId:   sourceObj.ObjectID,
					TargetObjectId:   targetObj.ObjectID,
				})
			}
		}
	}

	return relations, nil
}

// Match indirect associations; view data must be queried, but only input target objects are matched.
func (kns *knowledgeNetworkService) matchIndirectRelations(ctx context.Context,
	query *interfaces.SubGraphQueryBaseOnObjects,
	sourceObjects []interfaces.LevelObject,
	targetObjects []interfaces.LevelObject,
	edge *interfaces.TypeEdge) ([]interfaces.Relation, error) {

	relations := []interfaces.Relation{}
	mappingRules := edge.RelationType.MappingRules.(*interfaces.InDirectMapping)
	if err := requireRelationBacking(ctx, edge, mappingRules); err != nil {
		return nil, err
	}

	// The target objects are known, so the backing read only needs rows that
	// reach one of them. A row reaching none could never match below.
	var targetFilter *cond.CondCfg
	if len(mappingRules.TargetMappingRules) == 1 {
		targetData := make([]map[string]any, len(targetObjects))
		for index, targetObj := range targetObjects {
			targetData[index] = targetObj.ObjectData
		}
		filter, noTargets, _ := farKeyFilter(targetData, mappingRules.TargetMappingRules[0], true)
		if noTargets {
			return relations, nil
		}
		targetFilter = filter
	}

	// Match each page of backing rows against the known targets as it is read,
	// through an index of the page's rows per source, so only one page and the
	// pairs found so far are held at a time.
	targetsByKey := make(map[string][]int, len(targetObjects))
	for index, targetObj := range targetObjects {
		if key, ok := logics.IndirectNextObjectKey(targetObj.ObjectData, mappingRules, true); ok {
			targetsByKey[key] = append(targetsByKey[key], index)
		}
	}
	sourceIndexes := make(map[string]int, len(sourceObjects))
	for index, sourceObj := range sourceObjects {
		sourceIndexes[sourceObj.ObjectID] = index
	}
	related := make(map[int]map[int]struct{})
	err := kns.scanBackingRows(ctx, &interfaces.SubGraphQueryBaseOnSource{
		KNID:   query.KNID,
		Branch: query.Branch,
		CommonQueryParameters: interfaces.CommonQueryParameters{
			IncludeLogicParams: query.IncludeLogicParams,
			IgnoreLocalIndex:   query.IgnoreLocalIndex,
		},
	}, edge, sourceObjects, mappingRules, true, targetFilter, &keySource{}, func(page map[string][]map[string]any) (bool, error) {
		for objectID, rows := range page {
			sourceIndex := sourceIndexes[objectID]
			for key := range logics.IndexIndirectViewData(sourceObjects[sourceIndex].ObjectData, mappingRules, true, rows) {
				for _, targetIndex := range targetsByKey[key] {
					if related[sourceIndex] == nil {
						related[sourceIndex] = make(map[int]struct{})
					}
					related[sourceIndex][targetIndex] = struct{}{}
				}
			}
		}
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	// Report pairs in source then target order, as the inputs list them.
	for sourceIndex, sourceObj := range sourceObjects {
		targets := make([]int, 0, len(related[sourceIndex]))
		for targetIndex := range related[sourceIndex] {
			targets = append(targets, targetIndex)
		}
		sort.Ints(targets)
		for _, targetIndex := range targets {
			relations = append(relations, interfaces.Relation{
				RelationTypeId:   edge.RelationTypeId,
				RelationTypeName: edge.RelationType.RTName,
				SourceObjectId:   sourceObj.ObjectID,
				TargetObjectId:   targetObjects[targetIndex].ObjectID,
			})
		}
	}

	return relations, nil
}

// Build the subgraph.
func (kns *knowledgeNetworkService) buildSubgraphFromObjects(query *interfaces.SubGraphQueryBaseOnObjects,
	objectsByType map[string][]interfaces.LevelObject,
	relations []interfaces.Relation,
	objectsInRelations map[string]bool) interfaces.ObjectSubGraph {

	result := interfaces.ObjectSubGraph{
		Objects:         make(map[string]interfaces.ObjectInfoInSubgraph),
		IsolatedObjects: make(map[string]interfaces.ObjectInfoInSubgraph),
		RelationPaths:   []interfaces.RelationPath{},
	}

	// Build the object mapping table.
	for _, levelObjects := range objectsByType {
		for _, levelObj := range levelObjects {
			objInfo := objectInfoFromLevelObject(levelObj, query.ExcludeSystemProperties)

			// Determine whether it is an isolated object.
			if objectsInRelations[levelObj.ObjectID] {
				result.Objects[levelObj.ObjectID] = objInfo
			} else {
				result.IsolatedObjects[levelObj.ObjectID] = objInfo
			}
		}
	}

	// Build relation paths with length 1.
	for _, rel := range relations {
		result.RelationPaths = append(result.RelationPaths, interfaces.RelationPath{
			Relations: []interfaces.Relation{rel},
			Length:    1,
		})
	}

	return result
}
