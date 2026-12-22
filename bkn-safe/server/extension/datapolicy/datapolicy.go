// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

// Package datapolicy defines the combined row and column decision boundary.
// Enterprise policy resolution runs against the core-owned read transaction.
package datapolicy

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/openbkn-ai/licverify"
	"gorm.io/gorm"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/permdata"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/rowfilter"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"github.com/openbkn-ai/bkn-foundry/comm-go/entitlement"
	"github.com/openbkn-ai/bkn-foundry/comm-go/propertyaccess"
)

var (
	ErrCombinedDecisionRequired = errors.New("controlled object requires combined data permission decision")
	ErrResolverUnavailable      = errors.New("combined data permission resolver unavailable")
	ErrModelVersionMismatch     = errors.New("controlled object model version mismatch")
)

type ControlledObject = model.ControlledObject

// Request contains only trusted caller information and actual model versions
// supplied by the query executor. Base levels are computed by core.
type Request struct {
	Caller        rowfilter.Caller
	Edition       licverify.Edition
	Properties    permdata.Request
	ModelVersions map[string]string
	RelationPaths RelationPathResolver
	PathActor     string
}

type Resolution struct {
	Rows    rowfilter.Resolution
	Columns permdata.Resolution
}

type Response struct {
	BaseOperations []string
	Rows           rowfilter.Response
	Columns        permdata.Response
	Controls       map[string]ControlledObject
}

// Resolver must read all template, membership and legacy policy state using
// tx. The same resolved roles must be used in the row and column decisions.
type Resolver interface {
	Resolve(ctx context.Context, tx *gorm.DB, request Request, controls map[string]ControlledObject) (Resolution, error)
}

type registration struct{ resolver Resolver }

var implementation atomic.Pointer[registration]

func Register(resolver Resolver) {
	if resolver == nil {
		panic("datapolicy: nil resolver")
	}
	entitlement.MustBeAssembling("datapolicy")
	if !implementation.CompareAndSwap(nil, &registration{resolver: resolver}) {
		panic("datapolicy: resolver already registered")
	}
}

func LoadControls(ctx context.Context, db *gorm.DB, refs []string) (map[string]ControlledObject, error) {
	result := make(map[string]ControlledObject)
	if len(refs) == 0 {
		return result, nil
	}
	var records []ControlledObject
	if err := db.WithContext(ctx).Where("object_type_ref IN ?", refs).Find(&records).Error; err != nil {
		return nil, err
	}
	for _, control := range records {
		if !rowfilter.ValidObjectTypeRef(control.ObjectTypeRef) ||
			control.Revision == "" || control.ModelVersion == "" {
			return nil, fmt.Errorf("invalid controlled object state")
		}
		result[control.ObjectTypeRef] = control
	}
	return result, nil
}

// RequireUncontrolled is used by the split legacy decision interfaces. Both
// interfaces reject a controlled object because independent row and column
// calls cannot establish a consistent combined authorization decision.
func RequireUncontrolled(ctx context.Context, db *gorm.DB, refs []string) error {
	controls, err := LoadControls(ctx, db, refs)
	if err != nil {
		return err
	}
	for _, control := range controls {
		if control.Deleted || control.RowManaged || control.ColumnManaged {
			return ErrCombinedDecisionRequired
		}
	}
	return nil
}

func Resolve(ctx context.Context, tx *gorm.DB, request Request) (Response, error) {
	if request.Caller.UserID == "" || request.Caller.UserID != request.Properties.AccessorID {
		return Response{}, errors.New("invalid combined decision caller")
	}
	refs := make([]string, 0, len(request.Properties.Items))
	for _, item := range request.Properties.Items {
		refs = append(refs, item.ObjectTypeRef)
	}
	controls, err := LoadControls(ctx, tx, refs)
	if err != nil {
		return Response{}, err
	}
	rows := rowfilter.Request{Caller: request.Caller, ObjectTypeRefs: refs}
	// Base-only mappings participate in the internal configuration snapshot,
	// while the existing BKN wire contract exposes only row/column controls.
	dataControls := make(map[string]ControlledObject, len(controls))
	for ref, control := range controls {
		if control.RowManaged || control.ColumnManaged {
			dataControls[ref] = control
		}
	}
	result := Response{Controls: dataControls}
	registered := implementation.Load()
	if !request.Edition.AtLeast(licverify.EditionEnterprise) {
		if len(dataControls) > 0 {
			return Response{}, ErrResolverUnavailable
		}
		result.Rows, err = rowfilter.Fallback(rows)
		if err != nil {
			return Response{}, err
		}
		result.Columns, err = permdata.Fallback(request.Properties)
		if err != nil {
			return Response{}, err
		}
		if err := clampBaseRows(request, &result.Rows); err != nil {
			return Response{}, err
		}
		return result, nil
	}
	if registered == nil {
		return Response{}, ErrResolverUnavailable
	}
	for ref, control := range controls {
		if control.Deleted || ((control.RowManaged || control.ColumnManaged) && request.ModelVersions[ref] != control.ModelVersion) {
			return Response{}, ErrModelVersionMismatch
		}
	}
	resolved, err := registered.resolver.Resolve(ctx, tx, request, controls)
	if err != nil {
		return Response{}, err
	}
	result.Rows, err = rowfilter.ValidateResolution(rows, resolved.Rows)
	if err != nil {
		return Response{}, err
	}
	result.Columns, err = permdata.ValidateResolution(request.Properties, resolved.Columns)
	if err != nil {
		return Response{}, err
	}
	if err := clampBaseRows(request, &result.Rows); err != nil {
		return Response{}, err
	}
	return result, nil
}

// A row grant never supplies the base object query_data permission. Keep this
// clamp at the core decision boundary for execution and management preview.
func clampBaseRows(request Request, rows *rowfilter.Response) error {
	for i, item := range request.Properties.Items {
		if item.BaseLevel == propertyaccess.Full {
			continue
		}
		denied, err := rowfilter.ValidateResolution(rowfilter.Request{Caller: request.Caller, ObjectTypeRefs: []string{item.ObjectTypeRef}}, rowfilter.Resolution{Decisions: []rowfilter.Decision{{
			ObjectTypeRef: item.ObjectTypeRef, Plan: rowfilter.Plan{Predicate: rowfilter.Predicate{Kind: rowfilter.PredicateFalse}},
		}}})
		if err != nil {
			return err
		}
		rows.Entries[i] = denied.Entries[0]
	}
	return nil
}
