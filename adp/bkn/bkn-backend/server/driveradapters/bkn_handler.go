// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/hydra"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/otellog"
	"github.com/openbkn-ai/bkn-foundry/comm-go/otel/oteltrace"
	"github.com/openbkn-ai/bkn-foundry/comm-go/rest"
	attr "go.opentelemetry.io/otel/attribute"

	bknsdk "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/bkn-specification/bkn"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/visitor"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics"
)

const (
	bknBindingPolicyPreserve = "preserve"
	bknBindingPolicyDetach   = "detach"
)

// UploadBKNByEx imports an uploaded BKN tar archive (external endpoint).
func (r *restHandler) UploadBKNByEx(c *gin.Context) {
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.UploadBKN(c, visitor)
}

// UploadBKNByIn imports an uploaded BKN tar archive (internal endpoint).
func (r *restHandler) UploadBKNByIn(c *gin.Context) {
	// The account comes from the request headers; the permission check decides what it may write.
	visitor := visitor.GenerateVisitor(c)
	r.UploadBKN(c, visitor)
}

// UploadBKN imports an uploaded BKN tar archive.
func (r *restHandler) UploadBKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler UploadBKN Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	// Set trace attributes for the API.
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Archive uploads predate these query parameters and historically behaved as overwrite +
	// non-strict. Keep those omission defaults for existing callers while honoring explicit values.
	// replace is overwrite that also deletes what the package leaves out; only uploads take it.
	replace := c.Query(interfaces.QueryParam_ImportMode) == interfaces.ImportMode_Replace
	overwriteChanges, parseErr := strconv.ParseBool(c.DefaultQuery("overwrite_changes", "false"))
	if parseErr != nil {
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails("overwrite_changes must be true or false")
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	mode, strictMode, httpErr := parseKnowledgeNetworkImportOptions(ctx, c,
		interfaces.ImportMode_Overwrite, false, true)
	if httpErr != nil {
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read the uploaded file.
	file, header, err := c.Request.FormFile("file")
	if err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.UploadedFileReadFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	defer func() { _ = file.Close() }()

	// Validate the file type.
	if header.Header.Get("Content-Type") != "application/octet-stream" {
		// Fall back to the filename extension. The suffix is matched on the whole name:
		// filepath.Ext of "net.tar.gz" is ".gz", which never matched ".tar.gz".
		if !hasArchiveSuffix(header.Filename) {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.ArchiveFileTypeInvalid", nil)
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails(localizedText)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}

	// Read form parameters.
	branch := c.DefaultQuery("branch", interfaces.MAIN_BRANCH)
	bindingPolicy := strings.TrimSpace(c.DefaultQuery("binding_policy", bknBindingPolicyPreserve))
	if bindingPolicy != bknBindingPolicyPreserve && bindingPolicy != bknBindingPolicyDetach {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.BindingPolicyInvalid", map[string]any{"value": bindingPolicy})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr = httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	newDatasets, httpErr := parseNewDatasets(ctx, c)
	if httpErr != nil {
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debugf("Upload BKN: branch=%s, import_mode=%s, strict_mode=%t, binding_policy=%s, filename=%s, size=%d",
		branch, mode, strictMode, bindingPolicy, header.Filename, header.Size)

	// Load the network directly from the tar archive in memory.
	// The archive format is read from its first bytes: plain tar as always, tar.gz, or zip.
	bknNetwork, err := bknsdk.LoadNetworkFromArchive(file)
	if err != nil {
		logger.Errorf("Failed to load network from tar: %s", err.Error())
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.ArchiveLoadFailed", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		if strings.Contains(err.Error(), "legacy metrics") {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails("legacy metrics/*.bkn is unsupported; migrate metrics to object metrics V1 before import")
		}
		// A package refused by its declared bkn_spec says which definition to fix; the generic
		// load failure would leave the author only the server log to find out.
		var specErr *bknsdk.SpecError
		if errors.As(err, &specErr) {
			httpErr = httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails(err.Error())
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	resolvedBranch, branchOK := r.writeWholeDraftBranch(&ctx, c, bknNetwork.ID)
	if !branchOK {
		return
	}
	branch = resolvedBranch
	bknNetwork.Branch = branch
	if replace && !overwriteChanges {
		logics.DraftWriteFrom(ctx).RefuseDraftChanges = true
	} else if replace && overwriteChanges {
		// The package replaces the unpublished changes, so a direct import publishes only itself.
		logics.DraftWriteFrom(ctx).RefuseDraftChanges = false
	}

	// Import the network.
	kn := logics.ToADPNetWork(bknNetwork)
	kn.ReplaceContent = replace
	kn.NewDatasets = newDatasets
	// A replace makes the network what the package says, so it clears a binding the package leaves
	// out. When it is to create Datasets, a missing data source asks for data and not for none.
	kn.KeepDataBindings = bindingPolicy == bknBindingPolicyPreserve && (!replace || newDatasets != nil)
	kn.ObjectMetrics = make([]*interfaces.ObjectMetricRecordV1, 0, len(bknNetwork.ObjectMetrics))
	otMap := make(map[string]*interfaces.ObjectType)
	for _, bknObj := range bknNetwork.ObjectTypes {
		ot := logics.ToADPObjectType(kn.KNID, kn.Branch, bknObj)
		kn.ObjectTypes = append(kn.ObjectTypes, ot)
		otMap[ot.OTID] = ot
	}
	for _, bknRel := range bknNetwork.RelationTypes {
		rt := logics.ToADPRelationType(kn.KNID, kn.Branch, bknRel)
		kn.RelationTypes = append(kn.RelationTypes, rt)
	}
	for _, bknAct := range bknNetwork.ActionTypes {
		act := logics.ToADPActionType(kn.KNID, kn.Branch, bknAct)
		kn.ActionTypes = append(kn.ActionTypes, act)
	}
	for _, bknRisk := range bknNetwork.RiskTypes {
		risk := logics.ToADPRiskType(kn.KNID, kn.Branch, bknRisk)
		kn.RiskTypes = append(kn.RiskTypes, risk)
	}
	for _, bknValueType := range bknNetwork.ValueTypes {
		kn.ValueTypes = append(kn.ValueTypes, logics.ToADPValueType(kn.KNID, kn.Branch, bknValueType))
	}
	for _, bknCG := range bknNetwork.ConceptGroups {
		cg := logics.ToADPConceptGroup(kn.KNID, kn.Branch, bknCG)
		kn.ConceptGroups = append(kn.ConceptGroups, cg)

		for _, otID := range bknCG.ObjectTypes {
			if ot, ok := otMap[otID]; ok {
				ot.ConceptGroups = append(ot.ConceptGroups, cg)
			}
		}
	}
	for _, rawMetric := range bknNetwork.ObjectMetrics {
		var metric interfaces.ObjectMetricRecordV1
		decoder := json.NewDecoder(bytes.NewReader(rawMetric))
		decoder.UseNumber()
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&metric); err != nil {
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
				WithErrorDetails(err.Error())
			rest.ReplyError(c, httpErr)
			return
		}
		metric.KNID, metric.Branch = kn.KNID, branch
		kn.ObjectMetrics = append(kn.ObjectMetrics, &metric)
	}
	// Validate required knowledge network creation fields, lengths, and enum values.
	err = ValidateKN(ctx, kn)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Record the error log.
		otellog.LogError(ctx, fmt.Sprintf("Validate knowledge network[%s] failed: %s. %v", kn.KNName,
			httpErr.ErrorCode, httpErr.ErrorDetails), nil)

		// Set trace attributes for the error.
		span.SetAttributes(attr.Key("kn_name").String(kn.KNName))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Validate each populated object type, relation type, action type, and concept group in the knowledge network.
	if len(kn.ObjectTypes) > 0 {
		err = ValidateObjectTypes(ctx, kn.KNID, kn.ObjectTypes, strictMode)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if len(kn.RelationTypes) > 0 {
		err = ValidateRelationTypes(ctx, kn.KNID, kn.RelationTypes, strictMode)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if len(kn.ActionTypes) > 0 {
		err = ValidateActionTypes(ctx, kn.KNID, kn.ActionTypes, strictMode)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if len(kn.ConceptGroups) > 0 {
		for _, conceptGroup := range kn.ConceptGroups {
			err = ValidateConceptGroup(ctx, conceptGroup)
			if err != nil {
				httpErr := err.(*httperrors.HTTPError)
				oteltrace.AddHttpAttrs4HttpError(span, httpErr)
				rest.ReplyError(c, httpErr)
				return
			}
		}
	}
	if len(kn.RiskTypes) > 0 {
		err = ValidateRiskTypes(ctx, kn.KNID, kn.RiskTypes)
		if err != nil {
			httpErr := err.(*httperrors.HTTPError)
			oteltrace.AddHttpAttrs4HttpError(span, httpErr)
			rest.ReplyError(c, httpErr)
			return
		}
	}
	if err = ValidateValueTypes(ctx, kn.ValueTypes); err != nil {
		httpErr := err.(*httperrors.HTTPError)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	if bindingPolicy == bknBindingPolicyDetach {
		detachBKNExternalBindings(kn)
	}
	// Detached imports have already been structurally validated above. Persist them without
	// resolving the environment-local dependencies that were removed by the detach policy.
	persistenceStrictMode := strictMode && bindingPolicy != bknBindingPolicyDetach

	// Create the knowledge network.
	knID, err := r.kns.CreateKN(ctx, kn, mode, persistenceStrictMode)
	if err != nil {
		httpErr := err.(*httperrors.HTTPError)

		// Set trace attributes for the error.
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Capability declarations are resolved after the model is in place, and never fail the
	// import: a knowledge network whose capabilities are missing is still a knowledge network.
	// What could not be resolved travels back in the response — a skip that is only logged makes
	// an import look complete while the SKILLs list is quietly empty.
	//
	// detach asks for the topology without this environment's local identifiers, and a Skill or
	// tool id is exactly that. Mounting them anyway would leave the one binding kind the caller
	// asked to drop.
	declaredCapabilities := bknNetwork.Capabilities
	if bindingPolicy == bknBindingPolicyDetach {
		declaredCapabilities = nil
	}
	var capabilityReport *interfaces.CapabilityImportReport
	var capResult *interfaces.KNCapabilityMutationResult
	var capErr error
	if r.cbs != nil && r.dynamicModelAvailable() {
		importCapabilities := r.cbs.ImportCapabilitiesTx
		// A replace drops every binding the package does not keep: all current ones are named as
		// removed, and the ones it keeps come back as bound.
		var removedBindingIDs []string
		if replace && !kn.ImportSkipped {
			importCapabilities = r.cbs.ReplaceCapabilitiesTx
			removedBindingIDs, capErr = r.cbs.BindingIDs(ctx, knID, branch)
		}
		if capErr == nil {
			capResult, capErr = r.publishKNCapabilityMutation(ctx, knID, branch, removedBindingIDs,
				func(mutationCtx context.Context, tx *sql.Tx) (*interfaces.KNCapabilityMutationResult, error) {
					var bindings []*interfaces.CapabilityBinding
					var importErr error
					capabilityReport, bindings, importErr = importCapabilities(
						mutationCtx, tx, knID, branch, declaredCapabilities)
					return &interfaces.KNCapabilityMutationResult{Bindings: bindings}, importErr
				})
		}
		if capErr != nil {
			logger.Errorf("Upload BKN: capability import failed: kn_id=%s, err=%v", knID, capErr)
			capabilityReport = &interfaces.CapabilityImportReport{
				Skipped: []*interfaces.CapabilitySkip{{
					Reason: interfaces.CapabilitySkipUnreachable,
					Detail: capErr.Error(),
				}},
			}
		}
	} else if declaredCapabilities != nil {
		capabilityReport = &interfaces.CapabilityImportReport{
			Skipped: []*interfaces.CapabilitySkip{{
				Reason: "edition_restricted",
				Detail: "mounting knowledge network resources requires a Professional license",
			}},
		}
	}

	if r.auditRecorder != nil {
		name := kn.KNName
		if kn.ImportSkipped {
			// Ignore may still add capability bindings, but the archive's network name was not persisted.
			name = ""
			changed := false
			if capErr == nil && capResult != nil {
				for _, binding := range capResult.Bindings {
					if binding != nil && binding.CreatedByAttach {
						changed = true
						break
					}
				}
			}
			if changed {
				if storedName, exists, lookupErr := r.kns.CheckKNExistByID(ctx, knID, branch); lookupErr == nil && exists {
					name = storedName
				}
			}
		}
		c.Set("operation_audit_skip", name == "")
		if name != "" {
			c.Set("operation_audit_target_names", []string{name})
		}
	}

	logger.Debugf("Upload BKN completed: kn_id=%s", knID)
	oteltrace.AddHttpAttrs4Ok(span, http.StatusOK)
	result := map[string]any{"kn_id": knID, "capabilities": capabilityReport}
	if newDatasets != nil {
		result["datasets"] = append([]*interfaces.NewDataset{}, newDatasets.Created...)
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

// parseNewDatasets reads whether an upload is to create Datasets, and in which catalog; nil when not.
func parseNewDatasets(ctx context.Context, c *gin.Context) (*interfaces.KNNewDatasets, *httperrors.HTTPError) {
	refuse := func(key string) *httperrors.HTTPError {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail."+key, nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
	}
	wanted, err := strconv.ParseBool(c.DefaultQuery("new_datasets", "false"))
	if err != nil {
		return nil, refuse("NewDatasetsInvalid")
	}
	catalogID := strings.TrimSpace(c.Query("catalog_id"))
	if !wanted {
		if catalogID != "" {
			return nil, refuse("NewDatasetsCatalogUnused")
		}
		return nil, nil
	}
	return &interfaces.KNNewDatasets{CatalogID: catalogID}, nil
}

// detachBKNExternalBindings keeps the portable model topology while removing
// environment-local resource, toolbox, and MCP identifiers (a cypher logic property has none). The existing
// incremental APIs can bind targets later and publish proxy grants atomically.
func detachBKNExternalBindings(kn *interfaces.KN) {
	if kn == nil {
		return
	}
	detachObjectTypes := func(objectTypes []*interfaces.ObjectType) {
		for _, objectType := range objectTypes {
			if objectType == nil {
				continue
			}
			objectType.DataSource = nil
			// A cypher logic property names no environment-local identifier, so it stays whole.
			for _, property := range objectType.LogicProperties {
				if property != nil && (property.DataSource == nil || property.DataSource.Type != interfaces.LOGIC_PROPERTY_TYPE_CYPHER) {
					property.DataSource = nil
				}
			}
		}
	}
	detachActionTypes := func(actionTypes []*interfaces.ActionType) {
		for _, actionType := range actionTypes {
			// An action the platform writes by itself names no environment-local identifier, so it
			// stays whole.
			if actionType != nil && !actionType.IsPlatformWrite() {
				actionType.ActionSource = interfaces.ActionSource{}
			}
		}
	}
	detachRelationTypes := func(relationTypes []*interfaces.RelationType) {
		for _, relationType := range relationTypes {
			if relationType == nil {
				continue
			}
			switch mapping := relationType.MappingRules.(type) {
			case *interfaces.InDirectMapping:
				if mapping != nil {
					mapping.BackingDataSource = nil
				}
			case interfaces.InDirectMapping:
				mapping.BackingDataSource = nil
				relationType.MappingRules = mapping
			case map[string]any:
				if _, exists := mapping["backing_data_source"]; exists {
					mapping["backing_data_source"] = nil
				}
			}
		}
	}
	detachObjectTypes(kn.ObjectTypes)
	detachRelationTypes(kn.RelationTypes)
	detachActionTypes(kn.ActionTypes)
	for _, conceptGroup := range kn.ConceptGroups {
		if conceptGroup == nil {
			continue
		}
		detachObjectTypes(conceptGroup.ObjectTypes)
		detachRelationTypes(conceptGroup.RelationTypes)
		detachActionTypes(conceptGroup.ActionTypes)
	}
}

// DownloadBKNByEx exports a BKN tar archive (external endpoint).
func (r *restHandler) DownloadBKNByEx(c *gin.Context) {
	// Verify the access token.
	visitor, err := r.verifyOAuth(i18n.GetLanguageCtx(c), c)
	if err != nil {
		return
	}
	r.DownloadBKN(c, visitor)
}

// DownloadBKNByIn exports a BKN tar archive (internal endpoint).
func (r *restHandler) DownloadBKNByIn(c *gin.Context) {
	// The account comes from the request headers; the permission check decides what it may read.
	visitor := visitor.GenerateVisitor(c)
	r.DownloadBKN(c, visitor)
}

// DownloadBKN exports a BKN tar archive.
func (r *restHandler) DownloadBKN(c *gin.Context, visitor hydra.Visitor) {
	logger.Debug("Handler DownloadBKN Start")
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	accountInfo := interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	}
	// Store account ID in the context.
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, accountInfo)

	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	// Read path parameters.
	kn_id := c.Param("kn_id")
	if kn_id == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.KnowledgeNetworkIDRequired", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	// Read query parameters.
	branch, branchOK := r.readBranch(&ctx, c, kn_id)
	if !branchOK {
		return
	}
	spec := strings.TrimSpace(c.Query("bkn_spec"))
	switch spec {
	case interfaces.BKN_EXPORT_SPEC_AUTO, interfaces.BKN_EXPORT_SPEC_2, interfaces.BKN_EXPORT_SPEC_21, interfaces.BKN_EXPORT_SPEC_3:
	default:
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter_BknSpec).
			WithErrorDetails(fmt.Sprintf("bkn_spec must be %s, %s or %s, or left out, got %q",
				interfaces.BKN_EXPORT_SPEC_2, interfaces.BKN_EXPORT_SPEC_21, interfaces.BKN_EXPORT_SPEC_3, spec))
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	logger.Debugf("Download BKN: kn_id=%s, branch=%s, bkn_spec=%s", kn_id, branch, spec)

	// Export a tar archive through the service.
	tarData, err := r.bs.ExportToTar(ctx, kn_id, branch, spec)
	if err != nil {
		logger.Errorf("Download BKN failed: %s", err.Error())
		// An error the service already classified travels as it is. Flattening every failure into
		// "internal error" hides the one the caller can act on: an export refused because the
		// execution factory is unreachable is worth retrying, and a generic 500 does not say so.
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.InternalRequestFailed", nil)
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError).
				WithErrorDetails(localizedText)
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}

	filename := kn_id + "-" + branch + ".tar"

	logger.Debugf("Download BKN completed: filename=%s size=%d", filename, len(tarData))

	// Set response headers.
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	c.Data(http.StatusOK, "application/octet-stream", tarData)
}

// CheckBKN runs the network check on a knowledge network branch (external endpoint). It is read-only
// and works on any network, 2.x included.
func (r *restHandler) CheckBKN(c *gin.Context) {
	ctx, span := oteltrace.StartServerSpan(c)
	defer span.End()

	visitor, err := r.verifyOAuth(ctx, c)
	if err != nil {
		return
	}
	ctx = context.WithValue(ctx, interfaces.ACCOUNT_INFO_KEY, interfaces.AccountInfo{
		ID:   visitor.ID,
		Type: string(visitor.Type),
	})
	oteltrace.AddHttpAttrs4API(span, oteltrace.GetAttrsByGinCtx(c))

	knID := c.Param("kn_id")
	if knID == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.KnowledgeNetworkIDRequired", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_KnowledgeNetwork_InvalidParameter).
			WithErrorDetails(localizedText)
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	branch, branchOK := r.readBranch(&ctx, c, knID)
	if !branchOK {
		return
	}

	result, err := r.bs.CheckNetwork(ctx, knID, branch)
	if err != nil {
		var httpErr *httperrors.HTTPError
		if !errors.As(err, &httpErr) {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.Validation.Detail.InternalRequestFailed", nil)
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_KnowledgeNetwork_InternalError).
				WithErrorDetails(localizedText)
		}
		oteltrace.AddHttpAttrs4HttpError(span, httpErr)
		rest.ReplyError(c, httpErr)
		return
	}
	rest.ReplyOK(c, http.StatusOK, result)
}

// archiveSuffixes are the file names an archive upload may carry when it is not sent as
// application/octet-stream. The loader reads the format from the content, not from the name.
var archiveSuffixes = []string{".tar", ".tgz", ".tar.gz", ".zip"}

func hasArchiveSuffix(filename string) bool {
	name := strings.ToLower(filename)
	for _, suffix := range archiveSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}
