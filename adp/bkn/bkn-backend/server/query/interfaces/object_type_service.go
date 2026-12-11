// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import "context"

//go:generate mockgen -source ../interfaces/object_type_service.go -destination ../interfaces/mock/mock_object_type_service.go
type ObjectTypeService interface {
	GetObjectTypeSchema(ctx context.Context, knID, branch, objectTypeID string) (*ResourceSchemaResponse, error)
	GetObjectTypeSampleData(ctx context.Context, query *ObjectQueryBaseOnObjectType) (*ObjectTypeSampleData, error)
	GetObjectsByObjectTypeID(ctx context.Context, query *ObjectQueryBaseOnObjectType) (Objects, error)
	// ScanObjectsByObjectTypeID reads every page of query and returns at most
	// maxObjects+1 objects; more than maxObjects means the match set exceeds it.
	ScanObjectsByObjectTypeID(ctx context.Context, query *ObjectQueryBaseOnObjectType, maxObjects int) (Objects, error)
	GetObjectPropertyValue(ctx context.Context, query *ObjectPropertyValueQuery) (Objects, error)
	// EvaluateLogicProperties computes the logic properties named on an object a query of
	// objectType returned, in place of the parameters the query placed for them. The caller of
	// ctx reads what the statements read; a property that needs an input from a caller fails.
	EvaluateLogicProperties(ctx context.Context, knID, branch string, objectType *ObjectType, object map[string]any, names []string) error
}
