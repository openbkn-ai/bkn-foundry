// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

import (
	"time"

	sb "github.com/openbkn-ai/bkn-foundry/vega/vega-backend/server/interfaces/sqlbuilder"
)

const (
	//Configuration items of features
	PropertyFeatureType_Keyword  = "keyword"
	PropertyFeatureType_Fulltext = "fulltext"
	PropertyFeatureType_Vector   = "vector"
)

var (
	PropertyFeatureTypeMap = map[string]struct{}{
		PropertyFeatureType_Keyword:  {},
		PropertyFeatureType_Fulltext: {},
		PropertyFeatureType_Vector:   {},
	}
)

// PreparedLogicalView contains the validated definition and its generated metadata for persistence.
type PreparedLogicalView struct {
	LogicalType      string
	Definition       any
	SchemaDefinition []*Property
	SourceMetadata   map[string]any
}

// SQLViewDraft carries the authorized probe and the view metadata produced by it.
type SQLViewDraft struct {
	Probe           *PreparedSQLQuery
	Query           *sb.SelectBuilder // Original view query used to build the follow-up.
	OutputNames     []string
	RequestedSchema []*Property
	Deadline        time.Time
	View            PreparedLogicalView
	Preview         *ResourcePreview // Present for a preview and filled by the final stage.
}

// LogicalViewDetail contains the view fields safe to expose in Resource responses.
// SourceResourceIDs identifies direct dependencies whose names Core resolves under the caller's permissions.
type LogicalViewDetail struct {
	Definition        any
	SourceResourceIDs []string
	SourceMetadata    map[string]any
}
