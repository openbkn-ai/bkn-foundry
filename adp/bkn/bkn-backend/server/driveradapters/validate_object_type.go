// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
	libCommon "github.com/openbkn-ai/bkn-foundry/comm-go/common"
	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/common/maskrule"
	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/cypher"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/object_type"
)

func ValidateObjectTypes(ctx context.Context, knID string, objectTypes []*interfaces.ObjectType, strictMode bool) error {
	tmpNameMap := make(map[string]any)
	idMap := make(map[string]any)
	for i := 0; i < len(objectTypes); i++ {
		// Verify that imported models are object types.
		if objectTypes[i].ModuleType != "" && objectTypes[i].ModuleType != interfaces.MODULE_TYPE_OBJECT_TYPE {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.ModuleType", nil)
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusForbidden, berrors.BknBackend_InvalidParameter_ModuleType).
				WithErrorDetails(localizedText)
		}

		// Verify that model IDs in the request are unique.
		otID := objectTypes[i].OTID
		if _, ok := idMap[otID]; !ok || otID == "" {
			idMap[otID] = nil
		} else {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DuplicatedIDInFile", map[string]any{"id": otID})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			errDetails := localizedText
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_Duplicated_IDInFile).
				WithErrorDetails(errDetails)
		}

		// Validate required object type fields, lengths, and enum values. The kinds need the
		// network to fill what they keep.
		objectTypes[i].KNID = knID
		err := ValidateObjectType(ctx, objectTypes[i], strictMode)
		if err != nil {
			return err
		}

		// Verify that object type names in the request are unique.
		if _, ok := tmpNameMap[objectTypes[i].OTName]; !ok {
			tmpNameMap[objectTypes[i].OTName] = nil
		} else {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_Duplicated_Name)
		}

		objectTypes[i].KNID = knID
	}
	return nil
}

// ValidateObjectType validates required object type fields.
// Validation order: basic information, data source, data properties, keys, then logic properties.
func ValidateObjectType(ctx context.Context, objectType *interfaces.ObjectType, strictMode bool) error {
	// Validate basic information: ID, name, and tags.
	if err := validateObjectTypeBasicInfo(ctx, objectType); err != nil {
		return err
	}
	// The kinds fill the definitions they keep first: an event class may leave out its data
	// source, properties and keys. The service checks the kinds again against what is stored.
	if err := completeObjectTypeKinds(ctx, objectType); err != nil {
		return err
	}

	// Validate the data source.
	if err := validateObjectTypeDataSource(ctx, objectType); err != nil {
		return err
	}

	// Validate data properties.
	if err := validateObjectTypeDataProperties(ctx, objectType, strictMode); err != nil {
		return err
	}

	// Build the data property index and validate keys that depend on it.
	dataPropMap := buildDataPropMap(objectType.DataProperties)
	if err := validateObjectTypeKeys(ctx, objectType, dataPropMap, strictMode); err != nil {
		return err
	}

	// Validate the Dataset the save is asked to make.
	if err := object_type.ValidateNewDataset(ctx, objectType); err != nil {
		return err
	}

	// Validate logic properties.
	if err := validateObjectTypeLogicProperties(ctx, objectType, strictMode); err != nil {
		return err
	}

	return nil
}

// validateObjectTypeBasicInfo validates an object type ID, name, and tags.
func validateObjectTypeBasicInfo(ctx context.Context, objectType *interfaces.ObjectType) error {
	// Validate the ID.
	if err := validateID(ctx, objectType.OTID); err != nil {
		return err
	}

	// Validate the raw name before trimming surrounding whitespace.
	if err := validateObjectName(ctx, objectType.OTName, interfaces.MODULE_TYPE_OBJECT_TYPE); err != nil {
		return err
	}
	objectType.OTName = strings.TrimSpace(objectType.OTName)

	// Validate tags.
	if err := ValidateTags(ctx, objectType.Tags); err != nil {
		return err
	}
	// Trim tags and remove duplicates.
	objectType.Tags = libCommon.TagSliceTransform(objectType.Tags)

	return nil
}

// validateObjectTypeDataSource validates an object type data source; only resource is supported.
func validateObjectTypeDataSource(ctx context.Context, objectType *interfaces.ObjectType) error {
	if objectType.DataSource == nil || objectType.DataSource.Type == "" && !object_type.WantsNewDataset(objectType) {
		return nil
	}
	if objectType.DataSource.Type != interfaces.DATA_SOURCE_TYPE_RESOURCE {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataSourceTypeNotSupported", map[string]any{
			"objectType": objectType.OTName,
			"type":       objectType.DataSource.Type,
		})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
	}
	return nil
}

// buildDataPropMap converts data properties to a map keyed by property name without side effects.
func buildDataPropMap(dataProperties []*interfaces.DataProperty) map[string]*interfaces.DataProperty {
	m := make(map[string]*interfaces.DataProperty, len(dataProperties))
	for _, prop := range dataProperties {
		m[prop.Name] = prop
	}
	return m
}

// validateObjectTypeDataProperties validates the data property count and each property.
func validateObjectTypeDataProperties(ctx context.Context, objectType *interfaces.ObjectType, strictMode bool) error {
	if len(objectType.DataProperties) > interfaces.MAX_PROPERTY_NUM {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertiesExceeded", map[string]any{
			"objectType": objectType.OTName,
			"count":      len(objectType.DataProperties),
			"limit":      interfaces.MAX_PROPERTY_NUM,
		})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
	}

	for _, prop := range objectType.DataProperties {
		if err := ValidateDataProperty(ctx, prop, strictMode); err != nil {
			return err
		}
	}
	return nil
}

// validateObjectTypeKeys validates primary, display, and incremental keys using dataPropMap.
// Strict mode requires primary_keys and display_key.
// Non-strict mode allows them to be omitted, but configured keys must reference valid fields.
func validateObjectTypeKeys(ctx context.Context, objectType *interfaces.ObjectType, dataPropMap map[string]*interfaces.DataProperty, strictMode bool) error {
	if err := object_type.ValidatePrimaryKeyUniqueness(ctx, objectType); err != nil {
		return err
	}

	// Validate primary keys. Strict mode requires them; configured keys must exist and use supported types.
	if len(objectType.PrimaryKeys) == 0 {
		if strictMode {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_NullParameter_PrimaryKeys)
		}
	} else {
		for _, pKey := range objectType.PrimaryKeys {
			prop, ok := dataPropMap[pKey]
			if !ok {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.PrimaryKeyNotFound", map[string]any{"objectType": objectType.OTName, "key": pKey})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
					berrors.BknBackend_ObjectType_InvalidParameter).
					WithErrorDetails(localizedText)
			}
			// Primary key properties support only integer, unsigned integer, string, text, date, datetime, and timestamp.
			if !interfaces.ValidPrimaryKeyTypes[prop.Type] {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.PrimaryKeyTypeInvalid", map[string]any{"objectType": objectType.OTName, "key": pKey, "type": prop.Type})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
			}
		}
	}

	// Validate the display key. Strict mode requires it; configured keys must exist and use supported types.
	if objectType.DisplayKey == "" {
		if strictMode {
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_NullParameter_DisplayKey)
		}
	} else {
		prop, ok := dataPropMap[objectType.DisplayKey]
		if !ok {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DisplayKeyNotFound", map[string]any{"objectType": objectType.OTName, "key": objectType.DisplayKey})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
		}
		// Display keys support integer, unsigned integer, float, decimal, string, text, date, timestamp, time, datetime, and boolean.
		if !interfaces.ValidDisplayKeyTypes[prop.Type] {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DisplayKeyTypeInvalid", map[string]any{"objectType": objectType.OTName, "key": objectType.DisplayKey, "type": prop.Type})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
		}
	}

	// Validate the incremental key. It is optional, but configured keys must exist and use supported types.
	if objectType.IncrementalKey != "" {
		field, ok := dataPropMap[objectType.IncrementalKey]
		if !ok {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.IncrementalKeyNotFound", map[string]any{"objectType": objectType.OTName, "key": objectType.IncrementalKey})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest,
				berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
		}
		switch field.Type {
		case "integer", "datetime", "timestamp":
		default:
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.IncrementalKeyTypeInvalid", map[string]any{"objectType": objectType.OTName, "key": field.Name, "type": field.Type})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
		}
	}

	return nil
}

// validateObjectTypeLogicProperties validates tool-backed logic properties.
func validateObjectTypeLogicProperties(ctx context.Context, objectType *interfaces.ObjectType, strictMode bool) error {
	if len(objectType.LogicProperties) > interfaces.MAX_PROPERTY_NUM {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertiesExceeded", map[string]any{"objectType": objectType.OTName, "count": len(objectType.LogicProperties), "limit": interfaces.MAX_PROPERTY_NUM})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
	}

	dataPropNames := make(map[string]struct{}, len(objectType.DataProperties))
	for _, dp := range objectType.DataProperties {
		dataPropNames[dp.Name] = struct{}{}
	}

	for _, prop := range objectType.LogicProperties {
		if prop.DataSource != nil {
			// Only the object type's own data source asks for a Dataset; it is never stored.
			prop.DataSource.CatalogID = ""
		}
		// Validate the property name. Its rule differs from ID validation and permits uppercase letters.
		if err := ValidatePropertyName(ctx, prop.Name); err != nil {
			return err
		}
		if _, exists := dataPropNames[prop.Name]; exists {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyDuplicatesDataProperty", map[string]any{"objectType": objectType.OTName, "property": prop.Name})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
		}
		// Validate displayName.
		if prop.DisplayName == "" {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyDisplayNameRequired", map[string]any{"objectType": objectType.OTName, "property": prop.Name})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
		}
		if utf8.RuneCountInString(prop.DisplayName) > interfaces.PROPERTY_DISPLAY_NAME_MAX_LENGTH {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyDisplayNameTooLong", map[string]any{"objectType": objectType.OTName, "property": prop.Name, "limit": interfaces.PROPERTY_DISPLAY_NAME_MAX_LENGTH})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
		}
		// Type is required and must be cypher: the tool source is retired.
		if prop.Type == "" {
			return logicPropertyInvalid(ctx, "LogicPropertyTypeRequired", objectType, prop, nil)
		}
		if prop.Type == interfaces.LOGIC_PROPERTY_TYPE_TOOL {
			return logicPropertyInvalid(ctx, "LogicPropertyToolRetired", objectType, prop, nil)
		}
		if prop.Type != interfaces.LOGIC_PROPERTY_TYPE_CYPHER {
			return logicPropertyInvalid(ctx, "LogicPropertyTypeInvalid", objectType, prop, map[string]any{"type": prop.Type})
		}

		// Validate data_source: a cypher source is its statement. Non-strict mode permits
		// omitting the data source; one that is supplied must meet the full contract.
		if ds := prop.DataSource; ds != nil && (ds.Type != "" || ds.ID != "" || ds.BoxID != "" ||
			ds.ToolID != "" || ds.ResultPath != "" || ds.Statement != "") {
			if ds.Type == "" {
				return logicPropertyInvalid(ctx, "LogicPropertyDataSourceTypeRequired", objectType, prop, nil)
			}
			if ds.Type == interfaces.LOGIC_PROPERTY_TYPE_TOOL {
				return logicPropertyInvalid(ctx, "LogicPropertyToolRetired", objectType, prop, nil)
			}
			if !interfaces.ValidLogicSourceTypes[ds.Type] {
				return logicPropertyInvalid(ctx, "LogicPropertyDataSourceTypeInvalid", objectType, prop, map[string]any{"type": ds.Type})
			}
			if prop.Type != ds.Type {
				return logicPropertyInvalid(ctx, "LogicPropertyDataSourceTypeMismatch", objectType, prop,
					map[string]any{"type": prop.Type, "sourceType": ds.Type})
			}
			if ds.BoxID != "" || ds.ToolID != "" || ds.ResultPath != "" {
				return logicPropertyInvalid(ctx, "LogicPropertyToolFieldsNotUsed", objectType, prop, nil)
			}
			if strings.TrimSpace(ds.Statement) == "" {
				return logicPropertyInvalid(ctx, "LogicPropertyStatementRequired", objectType, prop, nil)
			}
		} else if strictMode {
			// Strict mode rejects a missing data source.
			return logicPropertyInvalid(ctx, "LogicPropertyDataSourceRequired", objectType, prop, nil)
		}

		// Parameter names are required.
		for _, param := range prop.Parameters {
			if param.Name == "" {
				localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyParameterNameRequired", map[string]any{"objectType": objectType.OTName, "property": prop.Name})
				if renderErr != nil {
					logger.Errorf("localized message rendering failed: %v", renderErr)
				}
				return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
			}
			// A cypher parameter takes its value from a property of the instance, from the
			// caller's input or from a constant; a null is refused by the Cypher interface.
			switch param.ValueFrom {
			case interfaces.VALUE_FROM_PROPERTY, interfaces.VALUE_FROM_INPUT:
			case interfaces.VALUE_FROM_CONST:
				if param.Value == nil {
					return logicPropertyInvalid(ctx, "LogicPropertyParameterBindingInvalid", objectType, prop, map[string]any{"parameter": param.Name})
				}
			default:
				return logicPropertyInvalid(ctx, "LogicPropertyParameterBindingInvalid", objectType, prop, map[string]any{"parameter": param.Name})
			}
			if param.ValueFrom == interfaces.VALUE_FROM_PROPERTY {
				propName, ok := param.Value.(string)
				if !ok || strings.TrimSpace(propName) == "" {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyParameterBindingInvalid", map[string]any{"objectType": objectType.OTName, "property": prop.Name, "parameter": param.Name})
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
						WithErrorDetails(localizedText)
				}
				if _, exists := dataPropNames[propName]; !exists {
					localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.LogicPropertyParameterPropertyNotFound", map[string]any{"objectType": objectType.OTName, "property": prop.Name, "parameter": param.Name, "dataProperty": propName})
					if renderErr != nil {
						logger.Errorf("localized message rendering failed: %v", renderErr)
					}
					return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
				}
			}
		}

		// The statement is checked last, so a parameter that is missing its name is reported as that.
		if prop.DataSource != nil && prop.DataSource.Type == interfaces.LOGIC_PROPERTY_TYPE_CYPHER &&
			strings.TrimSpace(prop.DataSource.Statement) != "" {
			if err := validateLogicPropertyStatement(ctx, objectType, prop); err != nil {
				return err
			}
		}
	}

	return nil
}

// logicPropertyInvalid answers 400 with the localized detail of a logic property check.
func logicPropertyInvalid(ctx context.Context, detailKey string, objectType *interfaces.ObjectType,
	prop *interfaces.LogicProperty, extra map[string]any) error {

	args := map[string]any{"objectType": objectType.OTName, "property": prop.Name}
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

// validateLogicPropertyStatement checks a cypher logic property without a network: the statement
// parses, stays read-only, and its $parameters are exactly the ones the property declares. The
// object types, relation types and properties it names are checked against the network by
// explain when the object type is saved (see the object type service).
func validateLogicPropertyStatement(ctx context.Context, objectType *interfaces.ObjectType, prop *interfaces.LogicProperty) error {
	used, err := cypher.CheckStatement(prop.DataSource.Statement)
	if err != nil {
		return logicPropertyInvalid(ctx, "LogicPropertyStatementInvalid", objectType, prop, map[string]any{"error": err.Error()})
	}
	declared := map[string]bool{}
	for _, param := range prop.Parameters {
		if declared[param.Name] {
			return logicPropertyInvalid(ctx, "LogicPropertyParameterDuplicated", objectType, prop, map[string]any{"parameter": param.Name})
		}
		declared[param.Name] = true
	}
	usedSet := map[string]bool{}
	for _, name := range used {
		usedSet[name] = true
		if !declared[name] {
			return logicPropertyInvalid(ctx, "LogicPropertyParameterUnbound", objectType, prop, map[string]any{"parameter": name})
		}
	}
	for _, param := range prop.Parameters {
		if !usedSet[param.Name] {
			return logicPropertyInvalid(ctx, "LogicPropertyParameterUnused", objectType, prop, map[string]any{"parameter": param.Name})
		}
	}
	return nil
}

func ValidatePropertyName(ctx context.Context, name string) error {
	if name == "" {
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_NullParameter_PropertyName)
	}
	// Property names contain letters, digits, underscores, and hyphens; they cannot start with an underscore and are limited to 40 characters.
	re := regexp2.MustCompile(interfaces.RegexPattern_Property_Name, regexp2.RE2)
	match, err := re.MatchString(name)
	if err != nil || !match {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.PropertyNameInvalid", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		errDetails := localizedText
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter_PropertyName).
			WithErrorDetails(errDetails)
	}
	return nil
}

func ValidateDataProperties(ctx context.Context, propertyNames []string, dataProperties []*interfaces.DataProperty, strictMode bool) error {
	if len(propertyNames) != len(dataProperties) {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.PropertyNamesLengthMismatch", nil)
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
		return httpErr
	}

	propertyNameMap := map[string]string{}
	for _, propertyName := range propertyNames {
		propertyNameMap[propertyName] = propertyName
	}
	for _, prop := range dataProperties {
		if _, ok := propertyNameMap[prop.Name]; !ok {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyMissingFromURL", map[string]any{"property": prop.Name})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			httpErr := httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
				WithErrorDetails(localizedText)
			return httpErr
		}

		err := ValidateDataProperty(ctx, prop, strictMode)
		if err != nil {
			return err
		}
	}
	return nil
}

func ValidateDataProperty(ctx context.Context, dataProperty *interfaces.DataProperty, strictMode bool) error {
	// Validate the property name. Unlike an ID, it also supports uppercase letters.
	err := ValidatePropertyName(ctx, dataProperty.Name)
	if err != nil {
		return err
	}

	if dataProperty.DisplayName == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyDisplayNameRequired", map[string]any{"property": dataProperty.Name})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
	}
	if utf8.RuneCountInString(dataProperty.DisplayName) > interfaces.PROPERTY_DISPLAY_NAME_MAX_LENGTH {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyDisplayNameTooLong", map[string]any{"property": dataProperty.Name, "limit": interfaces.PROPERTY_DISPLAY_NAME_MAX_LENGTH})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
	}

	// When data_property.type is set, it must be a supported type: integer, unsigned integer, float, decimal, string, keyword, text, date, timestamp, time, datetime, boolean, binary, json, vector, point, shape, or ip.
	if dataProperty.Type != "" {
		if !interfaces.ValidDataPropertyTypes[dataProperty.Type] {
			localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyTypeInvalid", map[string]any{"property": dataProperty.Name, "type": dataProperty.Type})
			if renderErr != nil {
				logger.Errorf("localized message rendering failed: %v", renderErr)
			}
			return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
		}
	}
	if err := maskrule.Validate(dataProperty.Type, dataProperty.MaskRule); err != nil {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyMaskRuleInvalid", map[string]any{"property": dataProperty.Name, "reason": err.Error()})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
	}
	// When data_property.mapped_field is set, name is required.
	if dataProperty.MappedField != nil && dataProperty.MappedField.Name == "" {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyMappedFieldRequired", map[string]any{"property": dataProperty.Name})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
			WithErrorDetails(localizedText)
	}
	if dataProperty.HasRetiredIndexConfig() {
		localizedText, renderErr := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail.DataPropertyIndexConfigUnsupported", map[string]any{"property": dataProperty.Name})
		if renderErr != nil {
			logger.Errorf("localized message rendering failed: %v", renderErr)
		}
		return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).WithErrorDetails(localizedText)
	}
	return nil
}
