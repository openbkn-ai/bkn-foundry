// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"context"
	"database/sql"
)

//go:generate mockgen -source ../interfaces/object_type_access.go -destination ../interfaces/mock/mock_object_type_access.go
type ObjectTypeAccess interface {
	CheckObjectTypeExistByID(ctx context.Context, knID string, branch string, otID string) (string, bool, error)
	CheckObjectTypeExistByName(ctx context.Context, knID string, branch string, otName string) (string, bool, error)
	GetObjectTypeIdentitiesByIDsOrNames(ctx context.Context, knID string, branch string,
		otIDs, otNames []string) ([]*ObjectType, error)
	// ListAliasedObjectTypes lists the ID, name and aliases of every object type of the branch that has aliases.
	ListAliasedObjectTypes(ctx context.Context, knID string, branch string) ([]*ObjectType, error)
	// ListDeprecatedObjectTypes lists the ID, name and lifecycle of every deprecated object type of the branch.
	ListDeprecatedObjectTypes(ctx context.Context, knID string, branch string) ([]*ObjectType, error)
	// ListHandlingEventClasses lists the event classes of the branch that name an action type, in
	// a handling or the action of their escalation, with their event configuration.
	ListHandlingEventClasses(ctx context.Context, knID string, branch string) ([]*ObjectType, error)
	// ListDataResourceUsages lists the object types of every network and branch that are bound to the data resource.
	ListDataResourceUsages(ctx context.Context, resourceID string) ([]*DataResourceUsage, error)

	CreateObjectType(ctx context.Context, tx *sql.Tx, objectType *ObjectType) error
	CreateObjectTypeStatus(ctx context.Context, tx *sql.Tx, objectType *ObjectType) error
	CreateObjectTypes(ctx context.Context, tx *sql.Tx, objectTypes []*ObjectType) error
	CreateObjectTypeStatuses(ctx context.Context, tx *sql.Tx, objectTypes []*ObjectType) error
	ListObjectTypes(ctx context.Context, tx *sql.Tx, query ObjectTypesQueryParams) ([]*ObjectType, error)
	ListObjectTypeSummaries(ctx context.Context, tx *sql.Tx, query ObjectTypesQueryParams) ([]*ObjectType, error)
	ListObjectTypeLogicProperties(ctx context.Context, query ObjectTypesQueryParams) ([]*ObjectType, error)
	GetObjectTypesTotal(ctx context.Context, query ObjectTypesQueryParams) (int, error)
	GetObjectTypeByID(ctx context.Context, tx *sql.Tx, knID string, branch string, otID string) (*ObjectType, error)
	GetObjectTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, otIDs []string) ([]*ObjectType, error)
	UpdateObjectType(ctx context.Context, tx *sql.Tx, objectType *ObjectType) error
	UpdateObjectTypes(ctx context.Context, tx *sql.Tx, objectTypes []*ObjectType) error
	DeleteObjectTypesByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, otIDs []string) (int64, error)
	DeleteObjectTypeStatusByIDs(ctx context.Context, tx *sql.Tx, knID string, branch string, otIDs []string) (int64, error)
	DeleteObjectTypesByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) (int64, error)
	DeleteObjectTypeStatusByKnID(ctx context.Context, tx *sql.Tx, knID string, branch string) (int64, error)
	UpdateDataProperties(ctx context.Context, tx *sql.Tx, objectType *ObjectType) error

	GetAllObjectTypesByKnID(ctx context.Context, knID string, branch string) (map[string]*ObjectType, error)
	GetObjectTypeIDsByKnID(ctx context.Context, knID string, branch string) ([]string, error)
	UpdateObjectTypeStatus(ctx context.Context, tx *sql.Tx, knID string, branch string, otID string, otStatus ObjectTypeStatus) error
}
