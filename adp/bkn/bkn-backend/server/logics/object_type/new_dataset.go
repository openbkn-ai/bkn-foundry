// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces/data_type"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/logics/permission"
)

// A save whose data source names a catalog instead of a resource asks for a new Dataset (#3847).
// The Dataset is made before the object type is saved, because publishing the save grants the
// network's proxy access to the resource it is bound to, and removed again when the save fails.

const (
	datasetDecimalPrecision   = 18
	datasetDecimalScale       = 6
	datasetDescriptionMaxSize = 1000
)

// datasetFieldName is what vega-backend accepts as the name of a Dataset field.
var datasetFieldName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,254}$`)

// datasetFieldTypes are the property types a Dataset field can have. A vector needs a dimension,
// which a property does not carry; keyword is a feature of a string field, not a type.
var datasetFieldTypes = map[string]bool{
	data_type.DATATYPE_INTEGER:          true,
	data_type.DATATYPE_UNSIGNED_INTEGER: true,
	data_type.DATATYPE_FLOAT:            true,
	data_type.DATATYPE_DECIMAL:          true,
	data_type.DATATYPE_STRING:           true,
	data_type.DATATYPE_TEXT:             true,
	data_type.DATATYPE_DATE:             true,
	data_type.DATATYPE_TIMESTAMP:        true,
	data_type.DATATYPE_TIME:             true,
	data_type.DATATYPE_DATETIME:         true,
	data_type.DATATYPE_BOOLEAN:          true,
	data_type.DATATYPE_JSON:             true,
	data_type.DATATYPE_POINT:            true,
	data_type.DATATYPE_SHAPE:            true,
	data_type.DATATYPE_IP:               true,
}

// WantsNewDataset reports whether saving the object type is to make a Dataset for it.
func WantsNewDataset(objectType *interfaces.ObjectType) bool {
	return objectType != nil && objectType.DataSource != nil && objectType.DataSource.CatalogID != ""
}

func newDatasetText(ctx context.Context, key string, args map[string]any) string {
	text, err := i18n.Render(i18n.GetLanguageByCtx(ctx), "BknBackend.ObjectType.InvalidParameter.Detail."+key, args)
	if err != nil {
		logger.Errorf("localized message rendering failed: %v", err)
	}
	return text
}

func newDatasetInvalid(ctx context.Context, key string, args map[string]any) error {
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
		WithErrorDetails(newDatasetText(ctx, key, args))
}

// ValidateNewDataset checks that a Dataset can hold the object type.
func ValidateNewDataset(ctx context.Context, objectType *interfaces.ObjectType) error {
	if !WantsNewDataset(objectType) {
		return nil
	}
	return newDatasetRefusal(ctx, newDatasetProblems(ctx, objectType))
}

// newDatasetRefusal refuses a save for all of the problems, one a line; nil when there are none.
func newDatasetRefusal(ctx context.Context, problems []string) error {
	if len(problems) == 0 {
		return nil
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadRequest, berrors.BknBackend_ObjectType_InvalidParameter).
		WithErrorDetails(strings.Join(problems, "\n"))
}

// newDatasetProblems says everything that keeps the object type out of a Dataset, so that one
// correction is enough.
func newDatasetProblems(ctx context.Context, objectType *interfaces.ObjectType) (problems []string) {
	refuse := func(key string, more map[string]any) {
		args := map[string]any{"objectType": objectType.OTName}
		maps.Copy(args, more)
		problems = append(problems, newDatasetText(ctx, key, args))
	}
	if objectType.DataSource.ID != "" {
		refuse("NewDatasetResourceIDGiven", nil)
	}
	if len(objectType.Kinds) > 0 {
		refuse("NewDatasetKindUnsupported", nil)
	}
	if utf8.RuneCountInString(objectType.DataSource.Name) > interfaces.RESOURCE_NAME_MAX_LENGTH {
		refuse("NewDatasetNameTooLong", map[string]any{"limit": interfaces.RESOURCE_NAME_MAX_LENGTH})
	}
	if len(objectType.PrimaryKeys) == 0 {
		refuse("NewDatasetPrimaryKeyRequired", nil)
	}
	var names, types []string
	for _, property := range objectType.DataProperties {
		if !datasetFieldName.MatchString(property.Name) {
			names = append(names, property.Name)
		}
		if !datasetFieldTypes[property.Type] {
			types = append(types, fmt.Sprintf("%s (%s)", property.Name, property.Type))
		}
	}
	if len(names) > 0 {
		refuse("NewDatasetPropertyNameInvalid", map[string]any{"properties": strings.Join(names, ", ")})
	}
	if len(types) > 0 {
		refuse("NewDatasetPropertyTypeUnsupported", map[string]any{"properties": strings.Join(types, ", ")})
	}
	return problems
}

// refuseUnmadeDatasets refuses object types that reach the save still asking for a Dataset: only
// the entry points that call CreateNewDatasets make one, and a catalog ID is never stored.
func refuseUnmadeDatasets(ctx context.Context, objectTypes ...*interfaces.ObjectType) error {
	for _, objectType := range objectTypes {
		if WantsNewDataset(objectType) {
			return newDatasetInvalid(ctx, "NewDatasetNotAvailableHere", map[string]any{"objectType": objectType.OTName})
		}
	}
	return nil
}

// CreateNewDatasets makes the Datasets a save of objectTypes asks for, as the caller, and binds
// the object types to them. The save's result must go through the returned function, which removes
// the Datasets of a save that failed and names those it could not remove.
func (ots *objectTypeService) CreateNewDatasets(ctx context.Context, objectTypes []*interfaces.ObjectType,
	mode string) (func(error) error, error) {
	wanted, err := ots.newDatasetTypes(ctx, objectTypes, mode)
	if err != nil {
		return nil, err
	}

	catalogs := map[string]*interfaces.Catalog{}
	for _, objectType := range wanted {
		id := objectType.DataSource.CatalogID
		if catalogs[id] == nil {
			if catalogs[id], err = ots.newDatasetCatalog(ctx, id, objectType.OTName); err != nil {
				return nil, err
			}
		}
	}
	_, finish, err := ots.makeNewDatasets(ctx, wanted, catalogs)
	return finish, err
}

// makeNewDatasets makes one Dataset for each object type, in the catalog of its data source, and
// binds the object types to them. See CreateNewDatasets for the function it returns.
func (ots *objectTypeService) makeNewDatasets(ctx context.Context, objectTypes []*interfaces.ObjectType,
	catalogs map[string]*interfaces.Catalog) ([]*interfaces.VegaResource, func(error) error, error) {
	datasets := make([]*interfaces.VegaResource, 0, len(objectTypes))
	taken := map[[2]string]bool{}
	var problems []string
	for _, objectType := range objectTypes {
		dataset := newDataset(objectType)
		args := map[string]any{
			"objectType": objectType.OTName, "catalog": catalogs[dataset.CatalogID].Name, "name": dataset.Name,
		}
		key := [2]string{dataset.CatalogID, dataset.Name}
		exists := taken[key]
		if !exists {
			// vega-backend accepts a second resource of the same name in a catalog.
			var err error
			if exists, err = ots.vbs.HasResourceNamed(ctx, dataset.CatalogID, dataset.Name); err != nil {
				return nil, nil, newDatasetFailed(ctx, err, args)
			}
		}
		if exists {
			problems = append(problems, newDatasetText(ctx, "NewDatasetNameExists", args))
		}
		taken[key] = true
		datasets = append(datasets, dataset)
	}
	if err := newDatasetRefusal(ctx, problems); err != nil {
		return nil, nil, err
	}

	made := make([]*interfaces.VegaResource, 0, len(datasets))
	finish := func(saveErr error) error {
		if saveErr == nil {
			return nil
		}
		return ots.removeNewDatasets(ctx, objectTypes, made, catalogs, saveErr)
	}
	for i, dataset := range datasets {
		// A request that got no answer may have made the Dataset, so it is removed as well.
		made = append(made, dataset)
		if err := ots.vbs.CreateResource(ctx, dataset); err != nil {
			return nil, nil, finish(newDatasetFailed(ctx, err, map[string]any{
				"objectType": objectTypes[i].OTName, "catalog": catalogs[dataset.CatalogID].Name, "name": dataset.Name,
			}))
		}
	}
	for i, objectType := range objectTypes {
		objectType.DataSource = &interfaces.ResourceInfo{
			Type: interfaces.DATA_SOURCE_TYPE_RESOURCE, ID: datasets[i].ID, Name: datasets[i].Name, NewDataset: true,
		}
		for _, property := range objectType.DataProperties {
			property.MappedField = &interfaces.Field{
				Name: property.Name, Type: property.Type, DisplayName: property.DisplayName,
			}
		}
	}
	return datasets, finish, nil
}

// newDatasetTypes are the object types the save will write and make a Dataset for. An object type
// that is bound to data already is refused: the data would stay behind in its present resource.
func (ots *objectTypeService) newDatasetTypes(ctx context.Context, objectTypes []*interfaces.ObjectType,
	mode string) ([]*interfaces.ObjectType, error) {
	for _, objectType := range objectTypes {
		if err := ValidateNewDataset(ctx, objectType); err != nil {
			return nil, err
		}
		id, err := permission.PrepareKNChildResourceID(ctx, objectType.OTID)
		if err != nil {
			return nil, err
		}
		objectType.OTID = id
	}
	creates, updates, err := ots.handleObjectTypeImportMode(ctx, mode, objectTypes)
	if err != nil {
		return nil, err
	}
	written := make(map[*interfaces.ObjectType]bool, len(objectTypes))
	for _, objectType := range append(append([]*interfaces.ObjectType{}, creates...), updates...) {
		written[objectType] = true
	}
	var wanted []*interfaces.ObjectType
	for _, objectType := range objectTypes {
		switch {
		case !WantsNewDataset(objectType):
		case written[objectType]:
			wanted = append(wanted, objectType)
		default:
			// An ignore import keeps the stored object type.
			objectType.DataSource = nil
		}
	}
	var updateIDs []string
	for _, objectType := range updates {
		if WantsNewDataset(objectType) {
			updateIDs = append(updateIDs, objectType.OTID)
		}
	}
	stored, err := ots.storedObjectTypes(ctx, nil, wanted, updateIDs)
	if err != nil {
		return nil, err
	}
	for _, objectType := range stored {
		if err := refuseBound(ctx, objectType); err != nil {
			return nil, err
		}
	}
	return wanted, nil
}

// hasData reports whether the object type is bound to data.
func hasData(objectType *interfaces.ObjectType) bool {
	return objectType != nil && objectType.DataSource != nil && objectType.DataSource.ID != ""
}

func refuseBound(ctx context.Context, stored *interfaces.ObjectType) error {
	if !hasData(stored) {
		return nil
	}
	return newDatasetInvalid(ctx, "NewDatasetAlreadyBound", map[string]any{"objectType": stored.OTName})
}

// refuseBoundMeanwhile refuses to bind object types to their new Datasets when another save has
// bound one of them since it was looked at, for example the same request sent twice.
func (ots *objectTypeService) refuseBoundMeanwhile(ctx context.Context, tx *sql.Tx,
	objectTypes ...*interfaces.ObjectType) error {
	var ids []string
	for _, objectType := range objectTypes {
		if objectType.DataSource != nil && objectType.DataSource.NewDataset {
			ids = append(ids, objectType.OTID)
		}
	}
	stored, err := ots.storedObjectTypes(ctx, tx, objectTypes, ids)
	if err != nil {
		return err
	}
	for _, objectType := range stored {
		if err := refuseBound(ctx, objectType); err != nil {
			return err
		}
	}
	return nil
}

func (ots *objectTypeService) storedObjectTypes(ctx context.Context, tx *sql.Tx,
	objectTypes []*interfaces.ObjectType, ids []string) ([]*interfaces.ObjectType, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	stored, err := ots.ota.GetObjectTypesByIDs(ctx, tx, objectTypes[0].KNID, objectTypes[0].Branch, ids)
	if err != nil {
		return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
			berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
	}
	return stored, nil
}

// newDatasetCatalog is the catalog a request names for new Datasets.
func (ots *objectTypeService) newDatasetCatalog(ctx context.Context, id, objectTypeName string) (*interfaces.Catalog, error) {
	args := map[string]any{"objectType": objectTypeName, "catalog": id}
	catalog, err := ots.vbs.GetCatalogByID(ctx, id)
	if err != nil {
		return nil, newDatasetFailed(ctx, err, args)
	}
	if catalog == nil {
		return nil, newDatasetInvalid(ctx, "NewDatasetCatalogNotFound", args)
	}
	if !takesDatasets(catalog) {
		args["catalog"] = catalog.Name
		return nil, newDatasetInvalid(ctx, "NewDatasetCatalogUnsuitable", args)
	}
	return catalog, nil
}

func takesDatasets(catalog *interfaces.Catalog) bool {
	return catalog.Type == interfaces.CatalogTypeLogical && catalog.Enabled && !catalog.Builtin
}

// newDataset describes the Dataset of an object type: one field for each data property, of the
// same name and type.
func newDataset(objectType *interfaces.ObjectType) *interfaces.VegaResource {
	// A Dataset's display names differ from each other and from the other fields' names, which the
	// display names of properties need not.
	taken := make(map[string]bool, len(objectType.DataProperties))
	for _, property := range objectType.DataProperties {
		taken[property.Name] = true
	}
	schema := make([]*interfaces.Property, 0, len(objectType.DataProperties))
	for _, property := range objectType.DataProperties {
		field := &interfaces.Property{
			Name: property.Name, OriginalName: property.Name, Type: property.Type,
			DisplayName: strings.TrimSpace(property.DisplayName), Description: property.Comment,
		}
		if field.DisplayName == "" || taken[field.DisplayName] {
			field.DisplayName = property.Name
		}
		taken[field.DisplayName] = true
		if utf8.RuneCountInString(field.Description) > datasetDescriptionMaxSize {
			field.Description = string([]rune(field.Description)[:datasetDescriptionMaxSize])
		}
		if field.Type == data_type.DATATYPE_DECIMAL {
			field.Attributes = map[string]any{"precision": datasetDecimalPrecision, "scale": datasetDecimalScale}
		}
		schema = append(schema, field)
	}
	name := strings.TrimSpace(objectType.DataSource.Name)
	if name == "" {
		name = objectType.OTName
	}
	return &interfaces.VegaResource{
		// The ID is chosen here so that a Dataset can be removed when the answer to its creation is lost.
		ID: uuid.NewV7().String(), CatalogID: objectType.DataSource.CatalogID, Name: name,
		Category: interfaces.ResourceCategoryDataset, SchemaDefinition: schema,
	}
}

func newDatasetFailed(ctx context.Context, err error, args map[string]any) error {
	return vegaFailed(ctx, err, "NewDataset", args)
}

// vegaFailed turns a failed Vega call into the save's error, whose text is that of the key subject
// with Forbidden, Refused or Failed after it.
func vegaFailed(ctx context.Context, err error, subject string, args map[string]any) error {
	status := vegaStatus(err)
	if status == http.StatusForbidden {
		return httperrors.NewHTTPError(ctx, http.StatusForbidden, httperrors.PublicError_Forbidden).
			WithErrorDetails(newDatasetText(ctx, subject+"Forbidden", args))
	}
	logger.Errorf("Create a Dataset for an object type failed: %s", err.Error())
	if status >= 400 && status < 500 {
		var refusal *interfaces.VegaStatusError
		errors.As(err, &refusal)
		args["reason"] = cmp.Or(refusal.Details, refusal.Error())
		return newDatasetInvalid(ctx, subject+"Refused", args)
	}
	return httperrors.NewHTTPError(ctx, http.StatusBadGateway, berrors.BknBackend_ObjectType_InternalError).
		WithErrorDetails(newDatasetText(ctx, subject+"Failed", args))
}

// vegaStatus is the status Vega refused a call with, or 0 when Vega did not answer it.
func vegaStatus(err error) int {
	var refusal *interfaces.VegaStatusError
	if errors.As(err, &refusal) {
		return refusal.HTTPStatus
	}
	return 0
}

// removeNewDatasets removes the Datasets made for a save that failed with saveErr, and adds to
// that error the names of those that stay.
func (ots *objectTypeService) removeNewDatasets(ctx context.Context, objectTypes []*interfaces.ObjectType,
	made []*interfaces.VegaResource, catalogs map[string]*interfaces.Catalog, saveErr error) error {
	ctx = context.WithoutCancel(ctx)
	// A save can report a failure after its transaction is committed. Its object types are then
	// stored and use their Datasets.
	ids := make([]string, 0, len(objectTypes))
	for _, objectType := range objectTypes {
		ids = append(ids, objectType.OTID)
	}
	stored, readErr := ots.storedObjectTypes(ctx, nil, objectTypes, ids)
	if readErr != nil {
		logger.Errorf("Read the object types of a failed save failed, their new Datasets are kept: %s", readErr.Error())
	}
	used := map[string]bool{}
	for _, objectType := range stored {
		if hasData(objectType) {
			used[objectType.DataSource.ID] = true
		}
	}
	var left []string
	for _, dataset := range made {
		if used[dataset.ID] {
			continue
		}
		err := readErr
		if err == nil {
			err = ots.vbs.DeleteResource(ctx, dataset.ID)
		}
		if err == nil || vegaStatus(err) == http.StatusNotFound {
			continue
		}
		logger.Errorf("Remove the new Dataset %s of a failed save failed: %s", dataset.ID, err.Error())
		left = append(left, newDatasetText(ctx, "NewDatasetLeftItem", map[string]any{
			"name": dataset.Name, "catalog": catalogs[dataset.CatalogID].Name,
		}))
	}
	if len(left) == 0 {
		return saveErr
	}
	return withDetail(ctx, saveErr, newDatasetText(ctx, "NewDatasetLeft", map[string]any{
		"datasets": strings.Join(left, ", "),
	}))
}

// withDetail adds a sentence to the details of an error, whose own details stay as they are.
func withDetail(ctx context.Context, err error, detail string) error {
	var httpErr *httperrors.HTTPError
	if !errors.As(err, &httpErr) {
		httpErr = httperrors.NewHTTPError(ctx, http.StatusInternalServerError, berrors.BknBackend_ObjectType_InternalError).
			WithErrorDetails(err.Error())
	}
	changed := *httpErr
	switch details := httpErr.ErrorDetails.(type) {
	case nil:
		changed.ErrorDetails = detail
	case string:
		changed.ErrorDetails = strings.TrimSpace(details + " " + detail)
	default:
		changed.ErrorDetails = map[string]any{"detail": details, "datasets_left": detail}
	}
	return &changed
}
