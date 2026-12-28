// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package resource

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/local_index"
)

// ValidateResourceCreateSchema validates the schema for the requested resource category.
func ValidateResourceCreateSchema(ctx context.Context, req *interfaces.CreateResourceRequest) error {
	if req.Category == interfaces.ResourceCategoryLogicalView {
		if err := ValidateLogicalViewRequest(ctx, req); err != nil {
			return err
		}
		return validateNewResourceFeatureConfigs(ctx, req)
	}
	if req.Category == interfaces.ResourceCategoryAPI && req.APIEffectType != "" && req.APIEffectType != interfaces.APIEffectRead {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter).
			WithErrorDetails("API resource effect type is invalid")
	}
	if err := validateResourceSchema(ctx, req.Category, req.SchemaDefinition, req.IndexConfig, false); err != nil {
		return err
	}
	return validateNewResourceFeatureConfigs(ctx, req)
}

func validateNewResourceFeatureConfigs(ctx context.Context, req *interfaces.CreateResourceRequest) error {
	switch req.Category {
	case interfaces.ResourceCategoryDataset, interfaces.ResourceCategoryAPI:
	case interfaces.ResourceCategoryLogicalView:
		if req.LogicalType != "query" && req.LogicalType != "composite" {
			return nil
		}
	default:
		// 原生资源创建使用连接器探查的配置。
		return nil
	}
	return validateFeatureConfigs(ctx, req.Category, nil, req.SchemaDefinition)
}

// validateResourceUpdateSchema validates submitted fields against the saved resource category.
func validateResourceUpdateSchema(ctx context.Context, current *interfaces.Resource, req *interfaces.UpdateResourceRequest) error {
	if current.Category == interfaces.ResourceCategoryIndex {
		NormalizeSelfReferencingFeatures(req.SchemaDefinition)
		if err := validateFeatureConfigs(ctx, current.Category, current.SchemaDefinition, req.SchemaDefinition); err != nil {
			return err
		}
		return validateSchemaProperties(ctx, req.SchemaDefinition, current.Category, true)
	}
	if current.Category == interfaces.ResourceCategoryLogicalView {
		if err := ValidateLogicalViewRequest(ctx, logicalViewUpdateDraft(current, req)); err != nil || !IsSQLView(current) {
			return err
		}
	} else if err := validateResourceSchema(ctx, current.Category, req.SchemaDefinition, req.IndexConfig, true); err != nil {
		return err
	}
	return validateFeatureConfigs(ctx, current.Category, current.SchemaDefinition, req.SchemaDefinition)
}

func validateResourceSchema(ctx context.Context, category string, props []*interfaces.Property, indexConfig *interfaces.ResourceIndexConfig, updating bool) error {
	switch category {
	case interfaces.ResourceCategoryAPI:
		return ValidateSchemaProperties(ctx, props, category)
	case interfaces.ResourceCategoryDataset:
		if indexConfig != nil {
			if len(indexConfig.PrimaryKeyFields) > 0 {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_PrimaryKeyFields).
					WithErrorDetails("primary_key_fields is not supported for dataset resources")
			}
			if len(indexConfig.IncrementalFields) > 0 {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields).
					WithErrorDetails("incremental_fields is not supported for dataset resources")
			}
		}
		if updating && props == nil {
			return nil
		}
		if len(props) == 0 {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_SchemaDefinition).
				WithErrorDetails("schema_definition is required and must contain at least one field")
		}
		for _, prop := range props {
			if prop != nil {
				prop.DisplayName = strings.TrimSpace(prop.DisplayName)
			}
		}
		if err := ValidateSchemaProperties(ctx, props, category); err != nil {
			return err
		}
		return validateDatasetSchemaTypes(ctx, props)
	default:
		// Only raw resources support ref_property, and only their legacy data can contain
		// self-references. Normalize this branch alone: dataset ref_property already returned
		// 400 before #837, so relaxing it would be unrelated behavior change. The logics layer
		// performs the same normalization on stored schemas; both sides must match or an update
		// is treated as a build-related change and clears LocalIndexName.
		NormalizeSelfReferencingFeatures(props)
		return ValidateSchemaProperties(ctx, props, category)
	}
}

func validateFullOnlyConfig(ctx context.Context, config *interfaces.ResourceIndexConfig) error {
	if config != nil && len(config.IncrementalFields) > 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InvalidParameter_IncrementalFields).
			WithErrorDetails("API, query and composite resources only support full builds")
	}
	return nil
}

// ValidateIndexSource checks the stored resource before a full scan, including retries.
func ValidateIndexSource(ctx context.Context, res *interfaces.Resource) error {
	if !UsesResourceDataForIndexBuild(res) {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_InternalError_InvalidCategory)
	}
	var validateSource func(context.Context, *interfaces.Resource) error
	if res.Category == interfaces.ResourceCategoryAPI {
		service := GetAPIResourceService()
		if service == nil {
			return apiResourceServiceUnavailable(ctx)
		}
		validateSource = service.ValidateFullScan
	} else {
		service := GetLogicalViewService()
		if service == nil {
			return logicalViewServiceUnavailable(ctx)
		}
		validateSource = service.ValidateIndexSource
	}
	if _, err := EnsureResourceQueryable(ctx, res); err != nil {
		return err
	}
	if err := validateFullOnlyConfig(ctx, res.IndexConfig); err != nil {
		return err
	}
	if res.IndexConfig == nil || len(res.IndexConfig.PrimaryKeyFields) == 0 {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_BuildTask_InvalidParameter_PrimaryKeyFields)
	}
	if err := ValidateIndexConfigKeyFields(ctx, res, res.IndexConfig); err != nil {
		return err
	}
	return validateSource(ctx, res)
}

func validateDatasetSchemaTypes(ctx context.Context, props []*interfaces.Property) error {
	for _, prop := range props {
		if prop.Type == interfaces.DataType_Binary || prop.Type == interfaces.DataType_Other || prop.Type == interfaces.DataType_LargeInteger {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldType).
				WithErrorDetails(fmt.Sprintf("Dataset field %q type %q is not supported", prop.Name, prop.Type))
		}
	}
	return nil
}

// validateNewDatasetFieldFormat validates precision and accepts the corresponding format.
func validateNewDatasetFieldFormat(ctx context.Context, property *interfaces.Property) error {
	if property == nil || !interfaces.DataType_HasDatePart(property.Type) {
		return nil
	}
	_, expected, err := local_index.ResolveDateMappingTypeAndFormat(property)
	if err != nil {
		return datasetDateAttributeError(ctx, property.Name, err.Error())
	}
	format, exists := property.Attributes["format"]
	if !exists || format == expected {
		return nil
	}
	return datasetDateAttributeError(ctx, property.Name, fmt.Sprintf("attributes.format must be %q when specified", expected))
}

func datasetDateAttributeError(ctx context.Context, field, detail string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
		WithMetadata(map[string]any{"FieldName": field}).
		WithErrorDetails(fmt.Sprintf("schema_definition field %q: %s", field, detail))
}

// ValidateSchemaProperties verifies the name, type and features of each schema field.
func ValidateSchemaProperties(ctx context.Context, props []*interfaces.Property, category string) error {
	return validateSchemaProperties(ctx, props, category, false)
}

func validateSchemaProperties(ctx context.Context, props []*interfaces.Property, category string, keepNativeIndexFeatures bool) error {
	allowFeatureRefProperty := category != interfaces.ResourceCategoryDataset && category != interfaces.ResourceCategoryAPI
	allowRawName := category == interfaces.ResourceCategoryTable || category == interfaces.ResourceCategoryIndex || category == interfaces.ResourceCategoryAPI
	propsMap := make(map[string]*interfaces.Property, len(props))
	for _, prop := range props {
		if prop == nil {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldName).
				WithErrorDetails("The field is null")
		}
		propsMap[prop.Name] = prop
	}

	nameMap := make(map[string]struct{})
	displayNameMap := make(map[string]struct{})
	for _, prop := range props {
		if prop.Name == "" {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldName).
				WithErrorDetails("The field name is null")
		}
		rawName := prop.OriginalName
		// The service verifies that the proposed raw name is bound to the source.
		if utf8.RuneCountInString(prop.Name) > interfaces.MaxLength_PropertyName && (!allowRawName || prop.Name != rawName) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_LengthExceeded_FieldName).
				WithErrorDetails(fmt.Sprintf("The length of the field name %s exceeds %d", prop.Name, interfaces.MaxLength_PropertyName))
		}
		if prop.DisplayName == "" {
			prop.DisplayName = prop.Name
		}
		if utf8.RuneCountInString(prop.DisplayName) > interfaces.MaxLength_PropertyDisplayName &&
			(!allowRawName || prop.DisplayName != rawName) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_LengthExceeded_FieldDisplayName).
				WithErrorDetails(fmt.Sprintf("The length of the field display name %s exceeds %d", prop.DisplayName, interfaces.MaxLength_PropertyDisplayName))
		}
		if utf8.RuneCountInString(prop.Description) > interfaces.MaxLength_PropertyDescription {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_LengthExceeded_FieldComment).
				WithErrorDetails(fmt.Sprintf("The length of the field comment %s exceeds %d", prop.Description, interfaces.MaxLength_PropertyDescription))
		}
		if _, dup := nameMap[prop.Name]; dup {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_Duplicated_FieldName).
				WithMetadata(map[string]any{"FieldName": prop.Name}).
				WithErrorDetails(fmt.Sprintf("Dataset field '%s' already exists", prop.Name))
		}
		nameMap[prop.Name] = struct{}{}

		if _, dup := displayNameMap[prop.DisplayName]; dup {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_Duplicated_FieldDisplayName).
				WithMetadata(map[string]any{"FieldName": prop.Name, "DisplayName": prop.DisplayName}).
				WithErrorDetails(fmt.Sprintf("Dataset field '%s' display name '%s' already exists", prop.Name, prop.DisplayName))
		}
		displayNameMap[prop.DisplayName] = struct{}{}

		if !isValidDataType(prop.Type) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldType).
				WithErrorDetails(fmt.Sprintf("Dataset field '%s' type '%s' is invalid", prop.Name, prop.Type))
		}

		if err := validateSchemaPropertyFeatures(ctx, prop, propsMap, allowFeatureRefProperty, keepNativeIndexFeatures); err != nil {
			return err
		}
	}
	return nil
}

func validateSchemaPropertyFeatures(ctx context.Context, prop *interfaces.Property, propsMap map[string]*interfaces.Property,
	allowRefProperty, keepNativeIndexFeatures bool) error {
	featureNameMap := make(map[string]struct{})
	featureTypeMap := make(map[string]struct{})
	for i := range prop.Features {
		f := &prop.Features[i]
		f.FeatureName = schemaFeatureNameWithDefault(*f)
		referencesVectorField := f.FeatureType == interfaces.PropertyFeatureType_Vector && f.RefProperty != ""
		if f.FeatureName == "" && !referencesVectorField {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureName).
				WithErrorDetails("The field feature name is null")
		}
		if strings.HasPrefix(f.FeatureName, prop.Name+".") {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureName).
				WithErrorDetails(fmt.Sprintf("feature name %q must be relative to property %q", f.FeatureName, prop.Name))
		}
		if utf8.RuneCountInString(f.FeatureName) > interfaces.MaxLength_PropertyFeatureName {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_LengthExceeded_FieldFeatureName).
				WithErrorDetails(fmt.Sprintf("The length of the field feature name %s exceeds %d", f.FeatureName, interfaces.MaxLength_PropertyFeatureName))
		}
		if _, dup := featureNameMap[f.FeatureName]; dup {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_Duplicated_FieldFeatureName).
				WithMetadata(map[string]any{"FieldFeatureName": f.FeatureName}).
				WithErrorDetails(fmt.Sprintf("Dataset field feature '%s' already exists", f.FeatureName))
		}
		featureNameMap[f.FeatureName] = struct{}{}

		if _, ok := interfaces.PropertyFeatureTypeMap[f.FeatureType]; !ok {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureType).
				WithErrorDetails(fmt.Sprintf("The field feature type '%s' is invalid", f.FeatureType))
		}

		if utf8.RuneCountInString(f.Description) > interfaces.MaxLength_PropertyFeatureDescription {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_LengthExceeded_FieldFeatureComment).
				WithErrorDetails(fmt.Sprintf("The length of the field feature comment %s exceeds %d", f.Description, interfaces.MaxLength_PropertyFeatureDescription))
		}

		if !IsFeatureSupported(prop.Type, f.FeatureType) {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_Unsupported_FieldFeatureRefType).
				WithErrorDetails(fmt.Sprintf("The field '%s' type '%s' does not support feature type '%s'", prop.Name, prop.Type, f.FeatureType))
		}
		if f.RefProperty != "" {
			if !allowRefProperty {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureRef).
					WithErrorDetails("ref_property is only supported by original resources")
			}
			refProp, exists := propsMap[f.RefProperty]
			if !exists {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_InvalidParameter_FieldFeatureRef).
					WithMetadata(map[string]any{"FieldName": prop.Name}).
					WithErrorDetails(fmt.Sprintf("The field feature ref_property '%s' is not in the field list", f.RefProperty))
			}
			if !IsFeatureRefPropertyTypeSupported(refProp.Type, f.FeatureType) {
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Dataset_Unsupported_FieldFeatureRefType).
					WithErrorDetails(fmt.Sprintf("The field feature ref_property '%s' type '%s' does not match feature type '%s'", f.RefProperty, refProp.Type, f.FeatureType))
			}
		}

		if keepNativeIndexFeatures && isNativeTextFeature(*f) {
			continue
		}
		if _, duplicate := featureTypeMap[f.FeatureType]; duplicate {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_Resource_Duplicated_FieldFeatureType).
				WithMetadata(map[string]any{"FieldName": prop.Name, "FieldFeatureType": f.FeatureType}).
				WithErrorDetails(fmt.Sprintf("property %q has more than one %q feature", prop.Name, f.FeatureType))
		}
		featureTypeMap[f.FeatureType] = struct{}{}
	}
	return nil
}

func schemaFeatureNameWithDefault(feature interfaces.PropertyFeature) string {
	if feature.FeatureName != "" {
		return feature.FeatureName
	}
	switch feature.FeatureType {
	case interfaces.PropertyFeatureType_Keyword:
		return interfaces.LocalIndexKeywordSubfieldName
	case interfaces.PropertyFeatureType_Fulltext:
		return interfaces.LocalIndexFulltextSubfieldName
	default:
		return ""
	}
}

func isValidDataType(t string) bool {
	switch t {
	case interfaces.DataType_Integer, interfaces.DataType_LargeInteger, interfaces.DataType_UnsignedInteger,
		interfaces.DataType_Float, interfaces.DataType_Decimal,
		interfaces.DataType_String, interfaces.DataType_Text,
		interfaces.DataType_Date, interfaces.DataType_Time,
		interfaces.DataType_Datetime, interfaces.DataType_Timestamp,
		interfaces.DataType_Ip, interfaces.DataType_Boolean,
		interfaces.DataType_Binary, interfaces.DataType_Json,
		interfaces.DataType_Point, interfaces.DataType_Shape,
		interfaces.DataType_Vector, interfaces.DataType_Other:
		return true
	default:
		return false
	}
}

// The public field name error helper is licensed under the OpenBKN License.
// See LICENSE-OPENBKN.txt in the project root.

func invalidPropertyNameError(ctx context.Context, name, detail string) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, verrors.VegaBackend_InvalidParameter_RequestBody).
		WithMetadata(map[string]any{"FieldName": name}).
		WithErrorDetails(fmt.Sprintf("schema_definition field %q: %s", name, detail))
}

func indexObjectNameSet(originalNames, objectFields []string) map[string]struct{} {
	objects := make(map[string]struct{}, len(objectFields))
	for _, name := range objectFields {
		if name != "" {
			objects[name] = struct{}{}
		}
	}
	for _, name := range originalNames {
		for split := strings.LastIndexByte(name, '.'); split > 0; split = strings.LastIndexByte(name[:split], '.') {
			objects[name[:split]] = struct{}{}
		}
	}
	return objects
}

// The Dataset property name validators are licensed under the OpenBKN License.
// See LICENSE-OPENBKN.txt in the project root.
func validateDatasetPropertyNames(ctx context.Context, current, requested []*interfaces.Property, builtin bool) error {
	currentPropertiesByName := make(map[string]*interfaces.Property, len(current))
	for _, currentProp := range current {
		if currentProp == nil {
			continue
		}
		if err := normalizeDatasetOriginalName(ctx, currentProp); err != nil {
			return err
		}
		currentPropertiesByName[currentProp.Name] = currentProp
	}
	requestedPropertiesByName := make(map[string]*interfaces.Property, len(requested))
	for _, requestedProp := range requested {
		if requestedProp == nil {
			return invalidPropertyNameError(ctx, "", "field must not be null")
		}
		if err := normalizeDatasetOriginalName(ctx, requestedProp); err != nil {
			return err
		}
		name := requestedProp.Name
		requestedPropertiesByName[name] = requestedProp
		if interfaces.IsReservedPublicFieldName(name) {
			return invalidPropertyNameError(ctx, name, "public name is reserved")
		}
		if name == interfaces.FieldVector && builtin {
			continue
		}
		if isValidDatasetPropertyName(name) || (strings.Contains(name, ".") && currentPropertiesByName[name] != nil) {
			continue
		}
		return invalidPropertyNameError(ctx, name, fmt.Sprintf("Dataset field names must be at most %d characters and each dot-separated segment must match %s",
			interfaces.MaxLength_PropertyName, interfaces.CustomPublicFieldNamePattern))
	}
	for _, prop := range requested {
		if err := validateDatasetPropertyParents(ctx, prop.Name, currentPropertiesByName, requestedPropertiesByName); err != nil {
			return err
		}
	}
	return nil
}

func isValidDatasetPropertyName(name string) bool {
	if len(name) > interfaces.MaxLength_PropertyName {
		return false
	}
	for segment := range strings.SplitSeq(name, ".") {
		if !interfaces.IsValidCustomPublicFieldName(segment) {
			return false
		}
	}
	return true
}

func validateDatasetPropertyParents(ctx context.Context, name string, current, requested map[string]*interfaces.Property) error {
	_, exists := current[name]
	for split := strings.LastIndexByte(name, '.'); split > 0; split = strings.LastIndexByte(name[:split], '.') {
		parentName := name[:split]
		if requested[parentName] == nil {
			continue
		}
		if exists && current[parentName] != nil {
			continue
		}
		return invalidPropertyNameError(ctx, name, fmt.Sprintf("object path %q is already declared as a field", parentName))
	}
	return nil
}

func normalizeDatasetOriginalName(ctx context.Context, property *interfaces.Property) error {
	if property.OriginalName == "" {
		property.OriginalName = property.Name
	}
	if property.OriginalName != property.Name {
		return invalidPropertyNameError(ctx, property.Name, "Dataset original_name must match name")
	}
	return nil
}
