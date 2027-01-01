// Copyright openbkn.ai
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package driveradapters

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openbkn-ai/bkn-foundry/comm-go/httperrors"
	"github.com/openbkn-ai/bkn-foundry/comm-go/i18n"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	verrors "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/errors"
	"github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces"
	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
	resourcelogic "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/logics/resource"
)

type validatingViewService struct{ err error }

func (service *validatingViewService) ValidateRequest(context.Context, *interfaces.CreateResourceRequest) error {
	return service.err
}

func (*validatingViewService) Prepare(context.Context, *interfaces.CreateResourceRequest, *interfaces.Catalog) (*interfaces.PreparedLogicalView, error) {
	return nil, errors.New("preparation is not expected")
}

func (*validatingViewService) QueryWithPaging(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryParams, *interfaces.CursorSession) (*interfaces.ResourceDataQueryResult, error) {
	return nil, errors.New("query is not expected")
}

func (*validatingViewService) PreviewLogicalView(context.Context, *interfaces.CreateResourceRequest) (*interfaces.ResourcePreview, error) {
	return nil, errors.New("preview is not expected")
}

func (*validatingViewService) DescribeLogicalView(*interfaces.Resource) interfaces.LogicalViewDetail {
	return interfaces.LogicalViewDetail{}
}

func (*validatingViewService) LogicalViewChangedForBuild(*interfaces.Resource, *interfaces.PreparedLogicalView) bool {
	return false
}

func (*validatingViewService) ValidateIndexSource(context.Context, *interfaces.Resource) error {
	return errors.New("index source validation is not expected")
}

func (*validatingViewService) PrepareSQLQuery(context.Context, *sb.SelectBuilder, []*interfaces.Resource) (*interfaces.PreparedSQLQuery, error) {
	return nil, errors.New("SQL preparation is not expected")
}

func (*validatingViewService) PrepareDSLQuery(context.Context, map[string]any, *interfaces.Resource, interfaces.PagingMode) (*interfaces.PreparedDSLQuery, error) {
	return nil, errors.New("DSL preparation is not expected")
}

func (*validatingViewService) ValidateSQLCursor(context.Context, []*interfaces.Resource, any) error {
	return errors.New("SQL cursor validation is not expected")
}

func (*validatingViewService) ValidateSQLCursorSources(context.Context, []*interfaces.Resource, any, *interfaces.Catalog, interfaces.TableConnector) error {
	return errors.New("SQL cursor source validation is not expected")
}

func (*validatingViewService) ValidateRawDSLCursor(context.Context, *interfaces.Resource, any) error {
	return errors.New("DSL cursor validation is not expected")
}

func (*validatingViewService) ValidateRawDSLCursorSource(context.Context, *interfaces.Resource, any) error {
	return errors.New("DSL cursor source validation is not expected")
}

func (*validatingViewService) NormalizeSQLViewData(context.Context, *interfaces.Resource, *interfaces.ResourceDataQueryResult) error {
	return errors.New("SQL view result normalization is not expected")
}

func (*validatingViewService) ApplySQLViewProbe(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) (*interfaces.PreparedSQLQuery, error) {
	return nil, errors.New("SQL view probe is not expected")
}

func (*validatingViewService) FinishSQLViewDraft(context.Context, *interfaces.SQLViewDraft, *interfaces.ResourceDataQueryResult, error) error {
	return errors.New("SQL view draft completion is not expected")
}

func (*validatingViewService) ProjectRawDSLResult(context.Context, any, *interfaces.ResourceDataQueryResult) (*interfaces.ResourceDataQueryResult, error) {
	return nil, errors.New("DSL result projection is not expected")
}

func TestValidateResourceCreateSchemaLogicalViewService(t *testing.T) {
	previous := resourcelogic.GetLogicalViewService()
	t.Cleanup(func() { resourcelogic.SetLogicalViewService(previous) })
	req := &interfaces.CreateResourceRequest{EntityMetadata: interfaces.EntityMetadata{Name: "view"}, Category: interfaces.ResourceCategoryLogicalView}
	want := errors.New("invalid view")
	resourcelogic.SetLogicalViewService(&validatingViewService{err: want})
	require.ErrorIs(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req), want)

	resourcelogic.SetLogicalViewService(nil)
	var httpErr *httperrors.HTTPError
	require.ErrorAs(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req), &httpErr)
	require.Equal(t, http.StatusNotImplemented, httpErr.HTTPCode)
}

func TestValidateResourceCreateSchemaRejectsNullField(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryDataset} {
		t.Run(category, func(t *testing.T) {
			req := &interfaces.CreateResourceRequest{
				EntityMetadata: interfaces.EntityMetadata{Name: "resource"}, CatalogID: "catalog", Category: category,
				SchemaDefinition: []*interfaces.Property{{Name: "id", Type: interfaces.DataType_Integer}, nil},
			}
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, resourcelogic.ValidateResourceCreateSchema(t.Context(), req), &httpErr)
			assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
			assert.Equal(t, verrors.VegaBackend_Dataset_InvalidParameter_FieldName, httpErr.ErrorCode)
		})
	}
}

func TestValidateResourceCreateSchemaPreservesLongSourceFieldNames(t *testing.T) {
	raw := strings.Repeat("源", interfaces.MaxLength_PropertyName+1)
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryIndex, interfaces.ResourceCategoryAPI} {
		t.Run(category, func(t *testing.T) {
			props := []*interfaces.Property{{Name: raw, OriginalName: raw, Type: interfaces.DataType_Integer}}
			req := &interfaces.CreateResourceRequest{EntityMetadata: interfaces.EntityMetadata{Name: "resource"}, Category: category, SchemaDefinition: props}
			require.NoError(t, resourcelogic.ValidateResourceCreateSchema(t.Context(), req))
			assert.Equal(t, raw, props[0].Name)
			assert.Equal(t, raw, props[0].OriginalName)
			assert.Equal(t, raw, props[0].DisplayName)

			props[0].OriginalName = "source"
			var httpErr *httperrors.HTTPError
			require.ErrorAs(t, resourcelogic.ValidateResourceCreateSchema(t.Context(), req), &httpErr)
			assert.Equal(t, verrors.VegaBackend_Dataset_LengthExceeded_FieldName, httpErr.ErrorCode)
		})
	}
}

func TestValidateResourceCreateSchemaDatasetDisplayName(t *testing.T) {
	newRequest := func(props ...*interfaces.Property) *interfaces.CreateResourceRequest {
		return &interfaces.CreateResourceRequest{
			EntityMetadata: interfaces.EntityMetadata{Name: "dataset"}, Category: interfaces.ResourceCategoryDataset, SchemaDefinition: props,
		}
	}

	t.Run("trims display name before saving", func(t *testing.T) {
		req := newRequest(&interfaces.Property{Name: "field", Type: interfaces.DataType_String, DisplayName: "  Title \t"})
		require.NoError(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req))
		assert.Equal(t, "Title", req.SchemaDefinition[0].DisplayName)
	})

	t.Run("blank display name falls back to field name", func(t *testing.T) {
		req := newRequest(&interfaces.Property{Name: "field", Type: interfaces.DataType_String, DisplayName: " \t "})
		require.NoError(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req))
		assert.Equal(t, "field", req.SchemaDefinition[0].DisplayName)
	})

	t.Run("checks length after trimming", func(t *testing.T) {
		req := newRequest(&interfaces.Property{
			Name: "field", Type: interfaces.DataType_String,
			DisplayName: " " + strings.Repeat("a", interfaces.MaxLength_PropertyDisplayName) + " ",
		})
		require.NoError(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req))
		assert.Equal(t, strings.Repeat("a", interfaces.MaxLength_PropertyDisplayName), req.SchemaDefinition[0].DisplayName)
	})

	t.Run("rejects duplicates after trimming", func(t *testing.T) {
		req := newRequest(
			&interfaces.Property{Name: "first", Type: interfaces.DataType_String, DisplayName: "Title"},
			&interfaces.Property{Name: "second", Type: interfaces.DataType_String, DisplayName: " Title "},
		)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req), &httpErr)
		assert.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
		assert.Equal(t, verrors.VegaBackend_Dataset_Duplicated_FieldDisplayName, httpErr.ErrorCode)
		assert.Equal(t, "Title", req.SchemaDefinition[1].DisplayName)
	})

	t.Run("rejects blank fallback duplicate", func(t *testing.T) {
		req := newRequest(
			&interfaces.Property{Name: "first", Type: interfaces.DataType_String, DisplayName: "second"},
			&interfaces.Property{Name: "second", Type: interfaces.DataType_String, DisplayName: "  "},
		)
		var httpErr *httperrors.HTTPError
		require.ErrorAs(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req), &httpErr)
		assert.Equal(t, verrors.VegaBackend_Dataset_Duplicated_FieldDisplayName, httpErr.ErrorCode)
	})
}

func TestValidateResourceCreateSchemaRawDisplayNameUnchanged(t *testing.T) {
	req := &interfaces.CreateResourceRequest{
		EntityMetadata: interfaces.EntityMetadata{Name: "table"}, Category: interfaces.ResourceCategoryTable,
		SchemaDefinition: []*interfaces.Property{{Name: "field", Type: interfaces.DataType_String, DisplayName: " Title "}},
	}
	require.NoError(t, resourcelogic.ValidateResourceCreateSchema(context.Background(), req))
	assert.Equal(t, " Title ", req.SchemaDefinition[0].DisplayName)
}

func TestValidateResourceCreateSchemaRejectsDuplicateFeatureTypes(t *testing.T) {
	for _, category := range []string{interfaces.ResourceCategoryTable, interfaces.ResourceCategoryDataset} {
		t.Run(category, func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				firstDefault bool
				lastDefault  bool
			}{
				{name: "neither default"},
				{name: "first default", firstDefault: true},
				{name: "both default", firstDefault: true, lastDefault: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					req := &interfaces.CreateResourceRequest{
						EntityMetadata: interfaces.EntityMetadata{Name: "resource"},
						Category:       category,
						SchemaDefinition: []*interfaces.Property{{
							Name: "title",
							Type: interfaces.DataType_Text,
							Features: []interfaces.PropertyFeature{
								{FeatureName: "standard", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsDefault: tc.firstDefault},
								{FeatureName: "english", FeatureType: interfaces.PropertyFeatureType_Fulltext, IsDefault: tc.lastDefault},
							},
						}},
					}

					var httpErr *httperrors.HTTPError
					require.ErrorAs(t, resourcelogic.ValidateResourceCreateSchema(i18n.WithLanguage(context.Background(), i18n.AmericanEnglish), req), &httpErr)
					require.Equal(t, http.StatusBadRequest, httpErr.HTTPCode)
					require.Equal(t, verrors.VegaBackend_Resource_Duplicated_FieldFeatureType, httpErr.ErrorCode)
					require.Equal(t, map[string]any{"FieldName": "title", "FieldFeatureType": interfaces.PropertyFeatureType_Fulltext}, httpErr.Metadata)
					renderErr := httpErr.Render()
					rendered := httpErr.BaseError
					require.NoError(t, renderErr)
					require.Equal(t, "Field title already has a fulltext feature. Please keep only one feature of this type for the field", rendered.Description)
					require.Contains(t, httpErr.ErrorDetails, `property "title" has more than one "fulltext" feature`)
				})
			}
		})
	}
}
