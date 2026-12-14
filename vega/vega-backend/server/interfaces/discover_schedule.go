// Copyright openbkn.ai
// Copyright The kweaver.ai Authors.
//
// Licensed under the Apache License, Version 2.0.
// See the LICENSE file in the project root for details.

package interfaces

const (
	DiscoverScheduleSortName       = "name"
	DiscoverScheduleSortCreateTime = "create_time"
	DiscoverScheduleSortUpdateTime = "update_time"
	DiscoverScheduleSortNextRun    = "next_run"
)

var (
	DISCOVER_SCHEDULE_SORT = map[string]struct{}{
		DiscoverScheduleSortName:       {},
		DiscoverScheduleSortCreateTime: {},
		DiscoverScheduleSortUpdateTime: {},
		DiscoverScheduleSortNextRun:    {},
	}
)

// DiscoverSchedule represents a scheduled discover task configuration.
type DiscoverSchedule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	CatalogID   string `json:"catalog_id"`
	CatalogName string `json:"catalog_name,omitempty"`
	CronExpr    string `json:"cron_expr"`
	StartTime   int64  `json:"start_time"` // Unix timestamp in milliseconds
	EndTime     int64  `json:"end_time"`   // Unix timestamp in milliseconds, 0 means no end time
	Enabled     bool   `json:"enabled"`
	Strategy    string `json:"strategy"` // Discover strategy: full_sync/create_only/cleanup_only
	LastRun     int64  `json:"last_run"` // Unix timestamp in milliseconds of last execution
	NextRun     int64  `json:"next_run"` // Unix timestamp in milliseconds of next scheduled execution

	LastStatus  string `json:"last_status"`
	LastMessage string `json:"last_message"`
	RunID       string `json:"-"`

	Creator    AccountInfo `json:"creator"`
	CreateTime int64       `json:"create_time"`
	Updater    AccountInfo `json:"updater"`
	UpdateTime int64       `json:"update_time"`
}

// DiscoverScheduleQueryParams holds query parameters for scheduled discover tasks.
type DiscoverScheduleQueryParams struct {
	PaginationQueryParams
	Name       string   `json:"name"`
	CatalogID  string   `json:"catalog_id"`
	CatalogIDs []string `json:"-"`
	Enabled    *bool    `json:"enabled"`
	Strategy   string   `json:"strategy,omitempty"`
}

// DiscoverScheduleRequest represents a scheduled discover request.
// Note: This is a simplified version for API requests.
// The full DiscoverSchedule structure is defined in discover_schedule.go
type DiscoverScheduleRequest struct {
	Name      string `json:"name"`
	CatalogID string `json:"catalog_id"`
	// Cron expression for scheduling
	CronExpr string `json:"cron_expr"`
	// Optional: start time for the schedule (Unix timestamp in milliseconds)
	StartTime int64 `json:"start_time,omitempty"`
	// Optional: end time for the schedule (Unix timestamp in milliseconds)
	EndTime int64 `json:"end_time,omitempty"`
	// Optional: discover strategy: full_sync/create_only/cleanup_only
	Strategy string `json:"strategy,omitempty"`
	// Optional: whether to enable the schedule (default: false)
	Enabled bool `json:"enabled"`

	ExpectedUpdateTime int64 `json:"expected_update_time,omitempty"`
}
