// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package bkn_backend gives the query routes what they read from the modeling side of
// bkn-backend: object, relation and action type definitions, relation paths, Cypher, rule
// checks and proxy accounts. The calls run in process against bkn-backend's services and keep
// the contract the query side had with bkn-backend's internal routes: the same version
// resolution and read-end check, the same results and the same errors.
package bkn_backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/jsoncodec"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	bcommon "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	binterfaces "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	blogics "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher"
	knowledgenetwork "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/knowledge_network"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
	bpermission "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/relation_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/user_mgmt"
	oerrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/query/interfaces"
)

// defaultBranchName is the alias of main that bkn-backend's routes accept as a branch.
const defaultBranchName = "default"

// MetricExecutionContextReader loads one object-metric version with its dependency closure.
// The paid image supplies it; without it there are no object metrics to execute.
type MetricExecutionContextReader func(ctx context.Context, knID, branch, metricID string,
	version int) (*interfaces.ObjectMetricExecutionContextV1, error)

// RuleCheckRecorder hands one rule check to the event ledger. The paid image supplies it.
type RuleCheckRecorder func(ctx context.Context, knID, executionID string,
	check *interfaces.EventRuleCheckRequest) (*interfaces.EventRuleCheckResult, error)

// Access reads the modeling side of bkn-backend in process.
type Access struct {
	kns binterfaces.KNService
	ots binterfaces.ObjectTypeService
	rts binterfaces.RelationTypeService
	cqs binterfaces.CypherQueryService
	ums binterfaces.UserMgmtService
	// The version and action type services, and the licence checks, are read per call: the
	// paid image assembles them at boot, after this access is built.
	kvs                func() binterfaces.KNVersionService
	versioningEntitled func() bool
	ats                func() binterfaces.ActionTypeService
	modelingEntitled   func() bool

	mu             sync.RWMutex
	metricContexts MetricExecutionContextReader
	ruleChecks     RuleCheckRecorder
}

// New builds the in-process access on bkn-backend's own services.
func New(appSetting *bcommon.AppSetting) *Access {
	return &Access{
		kns:                knowledgenetwork.NewKNService(appSetting),
		ots:                object_type.NewObjectTypeService(appSetting),
		rts:                relation_type.NewRelationTypeService(appSetting),
		cqs:                cypher.NewCypherQueryService(appSetting),
		ums:                user_mgmt.NewUserMgmtService(appSetting),
		kvs:                func() binterfaces.KNVersionService { return blogics.KNVS },
		versioningEntitled: blogics.KNVersioningAvailable,
		ats:                func() binterfaces.ActionTypeService { return blogics.ATS },
		modelingEntitled:   blogics.ProfessionalModelingLicensed,
	}
}

// SetMetricExecutionContextReader installs the reader of object-metric execution contexts.
func (a *Access) SetMetricExecutionContextReader(reader MetricExecutionContextReader) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.metricContexts = reader
}

// SetRuleCheckRecorder installs the recorder of event rule checks.
func (a *Access) SetRuleCheckRecorder(recorder RuleCheckRecorder) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ruleChecks = recorder
}

// modelingContext carries the caller of the query to bkn-backend's services.
func modelingContext(ctx context.Context) context.Context {
	account, _ := ctx.Value(interfaces.ACCOUNT_INFO_KEY).(interfaces.AccountInfo)
	return context.WithValue(ctx, binterfaces.ACCOUNT_INFO_KEY, binterfaces.AccountInfo{ID: account.ID, Type: account.Type})
}

func mainIfDefault(branch string) string {
	if branch == defaultBranchName {
		return binterfaces.MAIN_BRANCH
	}
	return branch
}

// read resolves the branch a read of knID is served from, runs it, and checks once it has
// finished that the branch did not change under it, as bkn-backend's routes do: a draft
// written meanwhile runs the read once more, a version purged meanwhile fails it. The version
// read is then reported to the query's pin, so every later read of the query reads it too.
func (a *Access) read(ctx context.Context, knID, branch string,
	run func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error) error {
	pin := interfaces.KNVersionPinFromContext(ctx)
	kvs := a.kvs()
	for attempt := 0; ; attempt++ {
		knVersion, draftRevision := pin.Requested()
		req := binterfaces.KNBranchRequest{Branch: branch, KNVersion: knVersion}
		if draftRevision != "" {
			revision, err := strconv.ParseInt(draftRevision, 10, 64)
			if err != nil || revision < 0 {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidParameter).
					WithErrorDetails("draft_revision must be a non-negative integer")
			}
			req.DraftRevision = &revision
		}
		resolved, err := blogics.ResolveReadBranch(ctx, kvs, a.versioningEntitled(), knID, req)
		if err != nil {
			return err
		}
		if err := run(ctx, resolved); err != nil {
			return err
		}
		if kvs != nil && resolved.ChecksReadEnd() {
			if err := kvs.CheckReadEnd(ctx, knID, resolved); err != nil {
				var httpErr *httperrors.HTTPError
				if attempt == 0 && errors.As(err, &httpErr) && httpErr.ErrorCode == berrors.BknBackend_KNVersion_DraftRevisionMismatch {
					continue
				}
				return err
			}
		}
		version, revision, running := resolved.Reported()
		pin.ObserveRunning(running)
		return pin.Observe(version, revision)
	}
}

// refusal is what bkn-backend answered for err: its status and its error body.
func refusal(ctx context.Context, err error) (int, httperrors.BaseError) {
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) || httpErr == nil {
		logger.Errorf("bkn-backend read failed: %v", err)
		httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, httperrors.PublicError_InternalServerError)
	}
	if renderErr := httpErr.Render(); renderErr != nil {
		logger.Errorf("localized error rendering failed: %v", renderErr)
	}
	// The body goes through JSON as it did on the wire, so its details keep the same shape.
	var base httperrors.BaseError
	if encoded, encodeErr := jsoncodec.Marshal(httpErr.BaseError); encodeErr != nil || jsoncodec.Unmarshal(encoded, &base) != nil {
		base = httpErr.BaseError
	}
	return httpErr.HTTPCode, base
}

// queryError is the query side's error for a refusal of bkn-backend: a refusal about the
// requested version keeps bkn-backend's code, so the caller sees why.
func queryError(ctx context.Context, status int, code string, source httperrors.BaseError) *httperrors.HTTPError {
	if oerrors.IsPassThroughKNVersionError(source.ErrorCode) {
		return httperrors.NewHTTPError(ctx, status, source.ErrorCode)
	}
	switch status {
	case http.StatusUnauthorized:
		code = httperrors.PublicError_Unauthorized
	case http.StatusForbidden:
		code = httperrors.PublicError_Forbidden
	}
	return httperrors.NewHTTPError(ctx, status, code).WithErrorDetails(source)
}

// notFoundRefusal tells a missing definition, which reads as absent, from a refusal of the
// requested version, which fails the read.
func notFoundRefusal(ctx context.Context, status int, source httperrors.BaseError) (bool, error) {
	if status != http.StatusNotFound {
		return false, nil
	}
	if oerrors.IsPassThroughKNVersionError(source.ErrorCode) {
		return true, httperrors.NewHTTPError(ctx, http.StatusNotFound, source.ErrorCode)
	}
	return true, nil
}

// convert hands a bkn-backend value to the query side through JSON, as the internal routes did.
func convert(from any, to any) error {
	encoded, err := jsoncodec.Marshal(from)
	if err != nil {
		return err
	}
	return jsoncodec.Unmarshal(encoded, to)
}

// checkNetwork answers the read with bkn-backend's 404 when the network is missing.
func (a *Access) checkNetwork(ctx context.Context, knID, branch string) error {
	_, exist, err := a.kns.CheckKNExistByID(ctx, knID, branch)
	if err != nil {
		return err
	}
	if !exist {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
	}
	return nil
}

// GetObjectType returns one object type, false when it or its network does not exist.
func (a *Access) GetObjectType(ctx context.Context, knID string, branch string, otID string) (interfaces.ObjectType, bool, error) {
	var objectType interfaces.ObjectType
	found := false
	metricRead := interfaces.UsesMetricExecutionModelAccess(ctx, knID, branch)
	branch = mainIfDefault(branch)
	err := a.read(modelingContext(ctx), knID, branch, func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error {
		ctx = metricExecutionModelRead(ctx, metricRead)
		if err := a.checkNetwork(ctx, knID, resolved.Branch); err != nil {
			return err
		}
		entries, err := a.ots.GetObjectTypesByIDs(ctx, nil, knID, resolved.Branch, []string{otID})
		if err != nil {
			return err
		}
		var converted []interfaces.ObjectType
		if err := convert(entries, &converted); err != nil {
			return err
		}
		if len(converted) > 0 {
			objectType, found = converted[0], true
			objectType.IncrementalKey = entries[0].IncrementalKey
			objectType.Writable, objectType.ReadOnlyReason = entries[0].Writable, entries[0].ReadOnlyReason
		}
		return nil
	})
	if err != nil {
		if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
			return interfaces.ObjectType{}, false, err
		}
		status, source := refusal(ctx, err)
		if notFound, versionErr := notFoundRefusal(ctx, status, source); notFound {
			if versionErr == nil {
				logger.Errorf("object type %s not exists", otID)
			}
			return interfaces.ObjectType{}, false, versionErr
		}
		// Preserve the status-bearing error so the authorization layer can keep a
		// caller denial as 401/403 instead of presenting it as a dependency outage.
		return interfaces.ObjectType{}, false, queryError(ctx, status,
			oerrors.OntologyQuery_ObjectType_InternalError_GetObjectTypesByIDFailed, source)
	}
	return objectType, found, nil
}

// metricExecutionModelRead lets a metric execution read the model it runs on, as the
// X-Bkn-Model-Purpose header did: on main only (requested says so), and never on the draft.
func metricExecutionModelRead(ctx context.Context, requested bool) context.Context {
	if !requested {
		return ctx
	}
	if knVersion, _ := interfaces.KNVersionPinFromContext(ctx).Requested(); knVersion == interfaces.KNVersionDraft {
		return ctx
	}
	return bpermission.WithMetricExecutionModelRead(ctx)
}

// GetRelationType returns one relation type, false when it or its network does not exist.
func (a *Access) GetRelationType(ctx context.Context, knID string, branch string, rtID string) (interfaces.RelationType, bool, error) {
	var relationType interfaces.RelationType
	found := false
	metricRead := interfaces.UsesMetricExecutionModelAccess(ctx, knID, branch)
	branch = mainIfDefault(branch)
	err := a.read(modelingContext(ctx), knID, branch, func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error {
		ctx = metricExecutionModelRead(ctx, metricRead)
		if err := a.checkNetwork(ctx, knID, resolved.Branch); err != nil {
			return err
		}
		entries, err := a.rts.GetRelationTypesByIDs(ctx, knID, resolved.Branch, []string{rtID})
		if err != nil {
			return err
		}
		var converted []interfaces.RelationType
		if err := convert(entries, &converted); err != nil {
			return err
		}
		if len(converted) > 0 {
			relationType, found = converted[0], true
		}
		return nil
	})
	if err != nil {
		if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
			return interfaces.RelationType{}, false, err
		}
		status, source := refusal(ctx, err)
		if notFound, versionErr := notFoundRefusal(ctx, status, source); notFound {
			if versionErr == nil {
				logger.Errorf("relation type %s not exists", rtID)
			}
			return interfaces.RelationType{}, false, versionErr
		}
		return interfaces.RelationType{}, false, fmt.Errorf("get relation type failed: %w", queryError(ctx, status,
			oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, source))
	}
	if !found {
		return interfaces.RelationType{}, false, nil
	}
	if err := decodeRelationTypeMappingRules(&relationType); err != nil {
		return interfaces.RelationType{}, false, err
	}
	return relationType, true, nil
}

// ListRelationTypes returns every relation type of the network, optionally only those from or
// to the given object types.
func (a *Access) ListRelationTypes(ctx context.Context, knID string, branch string,
	query interfaces.RelationTypesQuery) ([]interfaces.RelationType, error) {
	var relationTypes []interfaces.RelationType
	branch = mainIfDefault(branch)
	err := a.read(modelingContext(ctx), knID, branch, func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error {
		if err := a.checkNetwork(ctx, knID, resolved.Branch); err != nil {
			return err
		}
		parameter := binterfaces.RelationTypesQueryParams{Branch: resolved.Branch, KNID: knID}
		if len(query.SourceObjectTypeIDs) > 0 {
			parameter.SourceObjectTypeIDs = query.SourceObjectTypeIDs
		}
		if len(query.TargetObjectTypeIDs) > 0 {
			parameter.TargetObjectTypeIDs = query.TargetObjectTypeIDs
		}
		// Every relation type, newest first: what limit=-1 asked of the list route.
		parameter.Sort = "f_update_time"
		parameter.Direction = binterfaces.DESC_DIRECTION
		parameter.Limit = -1
		entries, _, err := a.rts.ListRelationTypeSummaries(ctx, parameter)
		if err != nil {
			return err
		}
		return convert(entries, &relationTypes)
	})
	if err != nil {
		if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
			return nil, err
		}
		status, source := refusal(ctx, err)
		return nil, fmt.Errorf("list relation types failed: %w", queryError(ctx, status,
			oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, source))
	}
	if len(relationTypes) == 0 {
		return []interfaces.RelationType{}, nil
	}
	for i := range relationTypes {
		if err := decodeRelationTypeMappingRules(&relationTypes[i]); err != nil {
			return nil, err
		}
	}
	return relationTypes, nil
}

// GetActionType returns one action type, decoded and as raw JSON, false when it or its
// network does not exist, or when action types are not served in this edition.
func (a *Access) GetActionType(ctx context.Context, knID string, branch string,
	atID string) (interfaces.ActionType, map[string]any, bool, error) {
	ats := a.ats()
	if ats == nil || !a.modelingEntitled() {
		return interfaces.ActionType{}, nil, false, nil
	}
	var entries []*binterfaces.ActionType
	branch = mainIfDefault(branch)
	err := a.read(modelingContext(ctx), knID, branch, func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error {
		if err := a.checkNetwork(ctx, knID, resolved.Branch); err != nil {
			return err
		}
		var err error
		entries, err = ats.GetActionTypesByIDs(ctx, knID, resolved.Branch, []string{atID})
		if err != nil {
			return err
		}
		// The snapshot is the definition as bkn-backend returns it, revision included: the
		// governance digest hashes it, and plans made before the merge hashed that response.
		return blogics.FillRevisions(ctx, binterfaces.RevisionKindActionType, knID, resolved.Branch, entries)
	})
	if err != nil {
		if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
			return interfaces.ActionType{}, nil, false, err
		}
		status, source := refusal(ctx, err)
		if notFound, versionErr := notFoundRefusal(ctx, status, source); notFound {
			if versionErr == nil {
				logger.Errorf("action type %s not exists", atID)
			}
			return interfaces.ActionType{}, nil, false, versionErr
		}
		return interfaces.ActionType{}, nil, false, fmt.Errorf("get action type failed: %w", queryError(ctx, status,
			oerrors.OntologyQuery_ActionType_InternalError_GetActionTypesByIDFailed, source))
	}
	encoded, err := jsoncodec.Marshal(blogics.ActionTypesForResponse(entries))
	if err != nil {
		return interfaces.ActionType{}, nil, false, err
	}
	var actionTypes []interfaces.ActionType
	if err := jsoncodec.Unmarshal(encoded, &actionTypes); err != nil {
		return interfaces.ActionType{}, nil, false, err
	}
	if len(actionTypes) == 0 {
		return interfaces.ActionType{}, nil, false, nil
	}
	if source := &actionTypes[0].ActionSource; source.Type == interfaces.ActionSourceTypeTool && source.ApplyEdits {
		source.Type = interfaces.ActionSourceTypeToolEdits
	}
	var raw []map[string]any
	if err := jsoncodec.Unmarshal(encoded, &raw); err != nil {
		logger.Errorf("unmalshal raw action type info failed: %v\n", err)
		return actionTypes[0], nil, true, nil
	}
	var rawActionType map[string]any
	if len(raw) > 0 {
		rawActionType = raw[0]
	}
	return actionTypes[0], rawActionType, true, nil
}

// GetRelationTypePathsBaseOnSource returns the relation type paths that start at an object type.
func (a *Access) GetRelationTypePathsBaseOnSource(ctx context.Context, knID string, branch string,
	query interfaces.PathsQueryBaseOnSource) ([]interfaces.RelationTypePath, error) {
	var paths []interfaces.RelationTypePath
	branch = mainIfDefault(branch)
	err := a.read(modelingContext(ctx), knID, branch, func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error {
		pathsQuery := binterfaces.RelationTypePathsBaseOnSource{
			ConceptGroups:     query.ConceptGroups,
			SourceObjecTypeId: query.SourceObjecTypeId,
			Direction:         query.Direction,
			PathLength:        query.PathLength,
			KNID:              knID,
			Branch:            resolved.Branch,
		}
		if err := blogics.ValidateRelationTypePathsQuery(ctx, &pathsQuery); err != nil {
			return err
		}
		kn, err := a.kns.GetKNByID(ctx, knID, resolved.Branch, "")
		if err != nil {
			return err
		}
		if kn == nil {
			return httperrors.NewHTTPError(ctx, http.StatusNotFound, berrors.BknBackend_KnowledgeNetwork_NotFound)
		}
		entries, err := a.kns.GetRelationTypePaths(ctx, pathsQuery)
		if err != nil {
			return err
		}
		return convert(entries, &paths)
	})
	if err != nil {
		if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
			return nil, err
		}
		status, source := refusal(ctx, err)
		// Keep the structured HTTP error in the chain so authorization callers can
		// distinguish an upstream 401/403 from an unavailable dependency.
		return nil, fmt.Errorf("get relation type paths failed: %w", queryError(ctx, status,
			oerrors.OntologyQuery_KnowledgeNetwork_InternalError_GetRelationTypeFailed, source))
	}
	if len(paths) == 0 {
		return nil, nil
	}
	for i := range paths {
		// Path IDs only need to be unique within the current query, for later path quotas.
		paths[i].ID = i
		for j := range paths[i].TypeEdges {
			if err := decodeRelationTypeMappingRules(&paths[i].TypeEdges[j].RelationType); err != nil {
				return nil, err
			}
		}
	}
	return paths, nil
}

// GetObjectMetricExecutionContext loads one immutable object-metric version together with its
// complete, version-pinned dependency closure. The reader authorizes metric query_data for the
// caller. Metrics keep versions of their own, so the metric version alone names what runs: the
// read is not resolved to a version of the network, and a metric that a later network version
// deprecates still runs at the version the caller asks for.
func (a *Access) GetObjectMetricExecutionContext(ctx context.Context, knID string, branch string,
	metricID string, version int) (*interfaces.ObjectMetricExecutionContextV1, error) {
	a.mu.RLock()
	reader := a.metricContexts
	a.mu.RUnlock()
	if reader == nil {
		return nil, fmt.Errorf("object metric execution context is not available in this edition")
	}
	executionContext, err := reader(modelingContext(ctx), knID, mainIfDefault(branch), metricID, version)
	if err != nil {
		status, source := refusal(ctx, err)
		return nil, queryError(ctx, status, oerrors.OntologyQuery_Metric_InternalError_QueryFailed, source)
	}
	if executionContext == nil || executionContext.Root == nil || executionContext.Root.Definition.ID != metricID ||
		executionContext.Root.Definition.Version != version {
		return nil, fmt.Errorf("object metric execution context does not match requested version")
	}
	return executionContext, nil
}

// runCypher runs a read-only Cypher statement in a network as the account in ctx.
func (a *Access) runCypher(ctx context.Context, knID, branch string, query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
	var result interfaces.CypherQueryResult
	err := a.read(modelingContext(ctx), knID, mainIfDefault(branch), func(ctx context.Context, resolved *binterfaces.KNResolvedBranch) error {
		// The statement goes through JSON as it did on the wire, and numbers are decoded as
		// json.Number, so an identifier bound as a parameter keeps the digits it was written with.
		var body struct {
			Query      string         `json:"query"`
			Parameters map[string]any `json:"parameters"`
		}
		encoded, err := json.Marshal(query)
		if err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_InvalidParameter_RequestBody)
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		if err := decoder.Decode(&body); err != nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_InvalidParameter_RequestBody)
		}
		if err := a.checkNetwork(ctx, knID, resolved.Branch); err != nil {
			return err
		}
		output, err := a.cqs.Query(ctx, binterfaces.CypherQuery{
			KNID:           knID,
			Branch:         resolved.Branch,
			RunningVersion: resolved.Running,
			Query:          body.Query,
			Parameters:     body.Parameters,
		})
		if err != nil {
			var httpErr *httperrors.HTTPError
			if !errors.As(err, &httpErr) {
				return httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_Cypher_InternalError)
			}
			return err
		}
		return convert(cypherResponse(output), &result)
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// cypherResponse is the part of a Cypher result the query side reads, as the internal route
// answered it.
func cypherResponse(result *binterfaces.CypherQueryResult) any {
	return struct {
		Columns           []binterfaces.RawQueryColumn            `json:"columns"`
		Entries           []map[string]any                        `json:"entries"`
		ValueTypes        map[string]*binterfaces.CypherValueType `json:"value_types,omitempty"`
		PermissionImpacts []binterfaces.CypherPermissionImpact    `json:"permission_impacts,omitempty"`
		Limited           bool                                    `json:"limited,omitzero"`
	}{Columns: result.Columns, Entries: result.Entries, ValueTypes: result.ValueTypes,
		PermissionImpacts: result.PermissionImpacts, Limited: result.Limited}
}

// RunCypher runs a read-only Cypher statement in a network as the account in ctx. The
// statement is planned and authorized like any other Cypher query, so the caller's own
// permissions decide what it reads.
func (a *Access) RunCypher(ctx context.Context, knID string, branch string,
	query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
	result, err := a.runCypher(ctx, knID, branch, query)
	if err == nil {
		return result, nil
	}
	if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
		return nil, err
	}
	status, source := refusal(ctx, err)
	// A 400 is bkn-backend refusing the statement or a value bound into it: the caller's error.
	code := oerrors.OntologyQuery_ObjectType_InternalError_EvaluateLogicPropertyFailed
	if status == http.StatusBadRequest {
		code = oerrors.OntologyQuery_ObjectType_InvalidParameter
	}
	return nil, queryError(ctx, status, code, source)
}

// MCPIgnoresLocalIndex reads the network's MCP setting for skipping the local index. The
// read is a single column with no authorization: the caller has already authorized the query.
func (a *Access) MCPIgnoresLocalIndex(ctx context.Context, knID string) (bool, error) {
	return a.kns.GetKNMCPIgnoreLocalIndex(ctx, knID)
}

// unknownAccountName is what the account directory answers for an account it does not know.
const unknownAccountName = "-"

// GetAccountNames fills in the accounts' names from the account directory. An account the
// directory does not know keeps the name it came with, so its ID remains what identifies it.
func (a *Access) GetAccountNames(ctx context.Context, accounts []*interfaces.AccountInfo) error {
	named := make([]*binterfaces.AccountInfo, len(accounts))
	for i, account := range accounts {
		named[i] = &binterfaces.AccountInfo{ID: account.ID, Type: account.Type}
	}
	if err := a.ums.GetAccountNames(ctx, named); err != nil {
		return err
	}
	for i, account := range accounts {
		if name := named[i].Name; name != "" && name != unknownAccountName {
			account.Name = name
		}
	}
	return nil
}

// QueryCypher runs a read-only Cypher query of a branch of the network for an event rule.
func (a *Access) QueryCypher(ctx context.Context, knID, branch string,
	query *interfaces.CypherQueryRequest) (*interfaces.CypherQueryResult, error) {
	if branch == "" {
		branch = interfaces.MAIN_BRANCH
	}
	body := *query
	if body.Parameters == nil {
		body.Parameters = map[string]any{}
	}
	result, err := a.runCypher(ctx, knID, branch, &body)
	if err != nil {
		return nil, ruleRefusal(ctx, err)
	}
	return result, nil
}

// RecordRuleCheck hands one check to the event ledger.
func (a *Access) RecordRuleCheck(ctx context.Context, knID, executionID string,
	check *interfaces.EventRuleCheckRequest) (*interfaces.EventRuleCheckResult, error) {
	a.mu.RLock()
	recorder := a.ruleChecks
	a.mu.RUnlock()
	if recorder == nil {
		return nil, &httperrors.HTTPError{HTTPCode: http.StatusNotFound, BaseError: httperrors.BaseError{
			ErrorCode:   httperrors.PublicError_InternalServerError,
			Description: "event rule checks are not available in this edition",
		}}
	}
	result, err := recorder(modelingContext(ctx), knID, executionID, check)
	if err != nil {
		return nil, ruleRefusal(ctx, err)
	}
	return result, nil
}

// ruleRefusal keeps bkn-backend's status and error, so the execution record says why the
// call was refused (a bad query, a missing permission, an event class that is gone).
func ruleRefusal(ctx context.Context, err error) error {
	if _, isKNVersionChanged := err.(*interfaces.KNVersionChangedError); isKNVersionChanged {
		return err
	}
	status, source := refusal(ctx, err)
	if source.ErrorCode == "" {
		return &httperrors.HTTPError{HTTPCode: status, BaseError: httperrors.BaseError{
			ErrorCode:   httperrors.PublicError_InternalServerError,
			Description: fmt.Sprintf("bkn-backend answered %d", status),
		}}
	}
	if status == http.StatusNotFound && oerrors.IsPassThroughKNVersionError(source.ErrorCode) {
		return httperrors.NewHTTPError(ctx, http.StatusNotFound, source.ErrorCode)
	}
	return &httperrors.HTTPError{HTTPCode: status, BaseError: source}
}

// ResolveKnowledgeNetworkProxy returns the proxy account that reads a binding's target for the
// network, at main or at the running version the binding belongs to.
func (a *Access) ResolveKnowledgeNetworkProxy(ctx context.Context,
	binding interfaces.TrustedProxyBinding) (*interfaces.KnowledgeNetworkProxyAccount, error) {
	bctx := modelingContext(ctx)
	if err := a.proxyBranchReadable(bctx, binding.KNID, binding.Branch); err != nil {
		return nil, proxyRefusal(ctx, err)
	}
	mapping, err := a.kns.ResolveKNProxyBinding(bctx, binding.KNID, binderBinding(binding))
	if err != nil {
		return nil, proxyRefusal(ctx, err)
	}
	var account interfaces.KnowledgeNetworkProxyAccount
	if err := convert(mapping, &account); err != nil {
		return nil, fmt.Errorf("decode BKN proxy lookup response: %w", err)
	}
	return &account, nil
}

func binderBinding(binding interfaces.TrustedProxyBinding) binterfaces.KNProxyBinding {
	return binterfaces.KNProxyBinding{
		ChildType: binding.ChildType, ChildID: binding.ChildID,
		TargetType: binding.TargetType, TargetID: binding.TargetID, Operation: binding.Operation,
	}
}

// proxyBranchReadable accepts main and the version branches the caller may read a proxy for.
func (a *Access) proxyBranchReadable(ctx context.Context, knID, branch string) error {
	if branch == "" || branch == binterfaces.MAIN_BRANCH {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimPrefix(branch, "v"))
	if !strings.HasPrefix(branch, "v") || err != nil || n <= 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidVersion).
			WithErrorDetails("a proxy read is for main or a version branch v<N>")
	}
	req := binterfaces.KNBranchRequest{KNVersion: strconv.Itoa(n)}
	if !a.versioningEntitled() {
		_, err := blogics.ResolvePublishedBranch(ctx, knID, req)
		return err
	}
	kvs := a.kvs()
	if kvs == nil {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KNVersion_InvalidVersion)
	}
	_, err = kvs.ResolveBranch(ctx, knID, req)
	return err
}

func proxyRefusal(ctx context.Context, err error) error {
	status, source := refusal(ctx, err)
	return &interfaces.KnowledgeNetworkProxyResolveError{StatusCode: status, Code: strings.TrimSpace(source.ErrorCode)}
}
