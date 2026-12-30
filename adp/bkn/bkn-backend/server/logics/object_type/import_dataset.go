// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package object_type

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"uuid"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/logger"

	berrors "github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/adp/bkn/bkn-backend/server/interfaces"
)

// An import of a whole network can keep the data its object types have and create Datasets for
// those without data (#3847). Nobody is asked for a resource, a catalog or a field mapping: the
// import chooses the catalog itself unless the request names one.

// PrepareImportData binds the object types an import of kn writes to data.
func (ots *objectTypeService) PrepareImportData(ctx context.Context, kn *interfaces.KN,
	objectTypes []*interfaces.ObjectType, update bool) (func(error) error, error) {
	nothingMade := func(saveErr error) error { return saveErr }
	// The platform keeps the data of an object type with a kind.
	settled := func(objectType *interfaces.ObjectType) bool {
		return len(objectType.Kinds) > 0 || hasData(objectType)
	}
	// A package has no order of its own; the same package must get the same catalog each time.
	objectTypes = slices.SortedFunc(slices.Values(objectTypes), func(a, b *interfaces.ObjectType) int {
		return strings.Compare(a.OTID, b.OTID)
	})
	without := slices.DeleteFunc(slices.Clone(objectTypes), settled)
	if len(without) == 0 {
		return nothingMade, nil
	}
	stored := map[string]*interfaces.ObjectType{}
	if update {
		var err error
		if stored, err = ots.ota.GetAllObjectTypesByKnID(ctx, kn.KNID, kn.Branch); err != nil {
			return nil, httperrors.NewHTTPError(ctx, http.StatusInternalServerError,
				berrors.BknBackend_ObjectType_InternalError_GetObjectTypesByIDsFailed).WithErrorDetails(err.Error())
		}
	}
	if kn.KeepDataBindings {
		for _, objectType := range without {
			keepDataBinding(objectType, stored[objectType.OTID])
		}
		without = slices.DeleteFunc(without, settled)
	}
	if kn.NewDatasets == nil || len(without) == 0 {
		return nothingMade, nil
	}

	// The save checks this as well, but after the Datasets are made.
	if update {
		if err := ots.ps.CheckPermission(ctx, interfaces.PermissionResource{
			Type: interfaces.RESOURCE_TYPE_KN, ID: kn.KNID,
		}, []string{interfaces.OPERATION_TYPE_MODIFY}); err != nil {
			return nil, err
		}
	}
	var problems, bound []string
	for _, objectType := range without {
		// A data source without an ID can name the new Dataset.
		if objectType.DataSource == nil {
			objectType.DataSource = &interfaces.ResourceInfo{}
		}
		if hasData(stored[objectType.OTID]) {
			bound = append(bound, objectType.OTName)
		}
		problems = append(problems, newDatasetProblems(ctx, objectType)...)
	}
	if len(bound) > 0 {
		problems = append(problems, newDatasetText(ctx, "NewDatasetImportBound", map[string]any{
			"objectTypes": strings.Join(bound, ", "),
		}))
	}
	if err := newDatasetRefusal(ctx, problems); err != nil {
		return nil, err
	}
	return ots.makeImportDatasets(ctx, kn, objectTypes, without, stored)
}

// keepDataBinding gives an object type the data source and the field mappings it is stored with.
func keepDataBinding(objectType, stored *interfaces.ObjectType) {
	if !hasData(stored) || len(stored.Kinds) > 0 {
		return
	}
	dataSource := *stored.DataSource
	objectType.DataSource = &dataSource
	fields := map[string]*interfaces.Field{}
	for _, property := range stored.DataProperties {
		fields[property.Name] = property.MappedField
	}
	for _, property := range objectType.DataProperties {
		if field := fields[property.Name]; field != nil {
			property.MappedField = field
		}
	}
}

// makeImportDatasets makes the Datasets of the object types without data, all in one catalog.
func (ots *objectTypeService) makeImportDatasets(ctx context.Context, kn *interfaces.KN,
	objectTypes, without []*interfaces.ObjectType, stored map[string]*interfaces.ObjectType) (func(error) error, error) {
	var catalog *interfaces.Catalog
	var err error
	madeCatalog := false
	if id := kn.NewDatasets.CatalogID; id != "" {
		catalog, err = ots.newDatasetCatalog(ctx, id, without[0].OTName)
	} else {
		catalog, madeCatalog, err = ots.importCatalog(ctx, kn, objectTypes, stored)
	}
	if err != nil {
		return nil, err
	}
	removeCatalog := func(saveErr error) error {
		if !madeCatalog {
			return saveErr
		}
		return ots.removeNewCatalog(ctx, catalog, saveErr)
	}

	for _, objectType := range without {
		objectType.DataSource.CatalogID = catalog.ID
	}
	datasets, finish, err := ots.makeNewDatasets(ctx, without, map[string]*interfaces.Catalog{catalog.ID: catalog})
	if err != nil {
		return nil, removeCatalog(err)
	}
	for i, dataset := range datasets {
		kn.NewDatasets.Created = append(kn.NewDatasets.Created, &interfaces.NewDataset{
			ID: dataset.ID, Name: dataset.Name, CatalogID: catalog.ID, CatalogName: catalog.Name,
			ObjectTypeID: without[i].OTID, ObjectTypeName: without[i].OTName,
		})
	}
	return func(saveErr error) error {
		if saveErr == nil {
			return nil
		}
		return removeCatalog(finish(saveErr))
	}, nil
}

// importCatalog chooses the catalog for the new Datasets of a network: the one that holds the
// Datasets the network uses already, else the one named after the network, which it makes when
// there is none. It never takes another catalog, not even an only one: a catalog a service keeps
// for itself looks the same as one of a person.
func (ots *objectTypeService) importCatalog(ctx context.Context, kn *interfaces.KN, objectTypes []*interfaces.ObjectType,
	stored map[string]*interfaces.ObjectType) (catalog *interfaces.Catalog, made bool, err error) {
	args := map[string]any{"catalog": kn.KNName}
	catalogs, err := ots.vbs.ListLogicalCatalogs(ctx)
	if err != nil {
		return nil, false, vegaFailed(ctx, err, "NewDatasetCatalog", args)
	}
	catalogs = slices.DeleteFunc(catalogs, func(catalog *interfaces.Catalog) bool {
		return !takesDatasets(catalog) || !slices.Contains(catalog.Operations, interfaces.CatalogOperationResourceManage)
	})

	if catalog, err = ots.catalogInUse(ctx, catalogs, objectTypes, stored); err != nil {
		return nil, false, vegaFailed(ctx, err, "NewDatasetCatalog", args)
	}
	if catalog != nil {
		return catalog, false, nil
	}
	// The second name is for a network whose own name a catalog has that it cannot use.
	names := []string{kn.KNName, kn.KNName + "_" + kn.KNID}
	for _, name := range names {
		for _, catalog := range catalogs {
			if catalog.Name == name {
				return catalog, false, nil
			}
		}
	}
	for i, name := range names {
		// The ID is chosen here so that the catalog can be removed when the answer is lost.
		catalog = &interfaces.Catalog{
			ID: uuid.NewV7().String(), Name: name, Type: interfaces.CatalogTypeLogical, Enabled: true,
		}
		_, err = ots.vbs.CreateCatalog(ctx, &interfaces.CatalogRequest{
			ID: catalog.ID, Name: name, Enabled: true,
			Description: newDatasetText(ctx, "NewDatasetCatalogDescription", map[string]any{"network": kn.KNName}),
		})
		if err == nil {
			return catalog, true, nil
		}
		if i == 0 && vegaStatus(err) == http.StatusConflict {
			continue
		}
		args["catalog"] = name
		break
	}
	saveErr := vegaFailed(ctx, err, "NewDatasetCatalog", args)
	if status := vegaStatus(err); status >= 400 && status < 500 {
		return nil, false, saveErr
	}
	return nil, false, ots.removeNewCatalog(ctx, catalog, saveErr)
}

// catalogInUse is the first of catalogs that holds a Dataset an object type of the network is
// bound to, or nil. Object types with a kind do not count: their data is not in a catalog for people.
func (ots *objectTypeService) catalogInUse(ctx context.Context, catalogs []*interfaces.Catalog,
	objectTypes []*interfaces.ObjectType, stored map[string]*interfaces.ObjectType) (*interfaces.Catalog, error) {
	network := slices.Clone(objectTypes)
	for _, id := range slices.Sorted(maps.Keys(stored)) {
		network = append(network, stored[id])
	}
	network = slices.DeleteFunc(network, func(objectType *interfaces.ObjectType) bool {
		return !hasData(objectType) || len(objectType.Kinds) > 0
	})
	if len(network) == 0 || len(catalogs) == 0 {
		return nil, nil
	}
	datasets, err := ots.vbs.ListDatasets(ctx)
	if err != nil {
		return nil, err
	}
	catalogOf := make(map[string]string, len(datasets))
	for _, dataset := range datasets {
		catalogOf[dataset.ID] = dataset.CatalogID
	}
	for _, objectType := range network {
		for _, catalog := range catalogs {
			if catalog.ID == catalogOf[objectType.DataSource.ID] {
				return catalog, nil
			}
		}
	}
	return nil, nil
}

// removeNewCatalog removes the catalog made for an import that failed with saveErr, and adds to
// that error that it stays when it could not be removed.
func (ots *objectTypeService) removeNewCatalog(ctx context.Context, catalog *interfaces.Catalog, saveErr error) error {
	err := ots.vbs.DeleteCatalog(context.WithoutCancel(ctx), catalog.ID)
	switch {
	case err == nil, vegaStatus(err) == http.StatusNotFound:
		return saveErr
	case vegaStatus(err) == http.StatusConflict:
		// It holds Datasets: of a save that was committed after all, or ones the error names already.
		logger.Warnf("The new catalog %s of a failed import stays, it holds data: %s", catalog.ID, err.Error())
		return saveErr
	}
	logger.Errorf("Remove the new catalog %s of a failed import failed: %s", catalog.ID, err.Error())
	return withDetail(ctx, saveErr, newDatasetText(ctx, "NewDatasetCatalogLeft", map[string]any{"catalog": catalog.Name}))
}
