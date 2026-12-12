// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package clusterhealth

import (
	"sort"
	"strings"
)

// CHCredentials carries the ClickHouse credentials the harvester borrows from an
// active session to run monitoring queries through the tunnel gateway.
type CHCredentials struct {
	ConnectionID string
	User         string
	Password     string
}

// Settings is the per-connection monitoring configuration. Retention defaults to
// 7 days and is user-adjustable; the harvester prunes samples older than this.
type Settings struct {
	ConnectionID           string `json:"connection_id"`
	Enabled                bool   `json:"enabled"`
	RetentionDays          int    `json:"retention_days"`
	PollIntervalSeconds    int    `json:"poll_interval_seconds"`
	LongQueryThresholdSecs int    `json:"long_query_threshold_seconds"`
	UpdatedAt              string `json:"updated_at"`
}

// DefaultSettings returns the baseline configuration applied when a connection
// has no stored settings row yet.
func DefaultSettings(connectionID string) Settings {
	return Settings{
		ConnectionID:           connectionID,
		Enabled:                true,
		RetentionDays:          7,
		PollIntervalSeconds:    60,
		LongQueryThresholdSecs: 30,
	}
}

// Bounds for user-supplied settings, enforced on write.
const (
	MinRetentionDays       = 1
	MaxRetentionDays       = 365
	MinPollIntervalSeconds = 15
	MaxPollIntervalSeconds = 3600
	MinLongQuerySeconds    = 1
	MaxLongQuerySeconds    = 3600
)

// Clamp returns a copy of s with all fields forced into their valid ranges and
// sensible defaults substituted for zero values.
func (s Settings) Clamp() Settings {
	out := s
	if out.RetentionDays == 0 {
		out.RetentionDays = 7
	}
	out.RetentionDays = clampInt(out.RetentionDays, MinRetentionDays, MaxRetentionDays)
	if out.PollIntervalSeconds == 0 {
		out.PollIntervalSeconds = 60
	}
	out.PollIntervalSeconds = clampInt(out.PollIntervalSeconds, MinPollIntervalSeconds, MaxPollIntervalSeconds)
	if out.LongQueryThresholdSecs == 0 {
		out.LongQueryThresholdSecs = 30
	}
	out.LongQueryThresholdSecs = clampInt(out.LongQueryThresholdSecs, MinLongQuerySeconds, MaxLongQuerySeconds)
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Sample is one time-series row: aggregated health for a single node at a single
// poll. Only these compact numerics are stored; detailed lists are fetched live.
type Sample struct {
	Node                  string  `json:"node"`
	CapturedAt            string  `json:"captured_at"`
	ReplicationMaxDelay   float64 `json:"replication_max_delay"`
	ReplicationQueueTotal int64   `json:"replication_queue_total"`
	ReplicasReadonly      int64   `json:"replicas_readonly"`
	MergesRunning         int64   `json:"merges_running"`
	MutationsPending      int64   `json:"mutations_pending"`
	PartsMaxActive        int64   `json:"parts_max_active"`
	PartsPressurePct      float64 `json:"parts_pressure_pct"`
	LongQueries           int64   `json:"long_queries"`

	// Live-only fields (not stored in history).
	// MutationsOldestAgeSec is the age of the oldest unfinished mutation.
	MutationsOldestAgeSec int64 `json:"mutations_oldest_age_seconds"`
	// DiskUsedPct is the fullest disk on the node, nil when unknown.
	DiskUsedPct *float64 `json:"disk_used_pct,omitempty"`
	// DiskFreeMinBytes is the free space of the emptiest disk, nil when
	// unknown.
	DiskFreeMinBytes *float64 `json:"disk_free_min_bytes,omitempty"`

	// Unknown lists the metric groups (see Metric*) whose collection failed
	// for this node. Their numeric fields read 0 but must be shown as unknown,
	// never as healthy.
	Unknown []string `json:"unknown,omitempty"`
	// Down marks a node listed in system.clusters that returned no data at
	// all: unreachable, or skipped as unavailable by the fan-out.
	Down bool `json:"down,omitempty"`
}

// Metric groups reported in Sample.Unknown and Collection.Errors.
const (
	MetricReplication = "replication"
	MetricMerges      = "merges"
	MetricMutations   = "mutations"
	MetricParts       = "parts"
	MetricLongQueries = "long_queries"
	MetricDisk        = "disk"
)

// metricTables names the system table each metric group reads, so a denied
// read can say which grant is missing.
var metricTables = map[string]string{
	MetricReplication: "system.replicas",
	MetricMerges:      "system.merges",
	MetricMutations:   "system.mutations",
	MetricParts:       "system.parts",
	MetricLongQueries: "system.processes",
	MetricDisk:        "system.disks",
}

// IsAccessDenied reports whether a ClickHouse error is a missing grant
// (ACCESS_DENIED, code 497) rather than a failure of the server.
func IsAccessDenied(msg string) bool {
	return strings.Contains(msg, "Code: 497.") || strings.Contains(msg, "ACCESS_DENIED") || strings.Contains(msg, "Not enough privileges")
}

// remoteGrants are the grants ClickHouse names when a user may not fan out
// with clusterAllReplicas: READ ON REMOTE where sources are split into read
// and write grants, REMOTE ON *.* before that. A server accepts the form it
// names.
var remoteGrants = []string{"READ ON REMOTE", "REMOTE ON *.*"}

// RemoteGrant returns the grant a denied fan-out asks for, as ClickHouse
// named it in msg, or "" when msg is not a missing remote grant. Only the
// known forms are returned, so the result is safe to show as SQL.
func RemoteGrant(msg string) string {
	if !IsAccessDenied(msg) {
		return ""
	}
	for _, g := range remoteGrants {
		if strings.Contains(msg, "the grant "+g) {
			return g
		}
	}
	return ""
}

// DeniedTables lists, sorted, the system tables behind the metric groups in
// errs that failed for lack of a grant.
func DeniedTables(errs map[string]string) []string {
	out := []string{}
	for metric, msg := range errs {
		if table, ok := metricTables[metric]; ok && IsAccessDenied(msg) {
			out = append(out, table)
		}
	}
	sort.Strings(out)
	return out
}

// probedTables are the system tables the page reads outside the summary
// collection: the cluster lookup and the drill-downs with no headline metric.
var probedTables = []string{
	"system.backups",
	"system.clusters",
	"system.replication_queue",
	"system.zookeeper_connection",
}

// ProbeDenied returns which of probedTables the user may not read, so one
// notice can list every grant the page needs instead of each drill-down
// asking for its own later. A table that does not exist on the deployment is
// not a missing grant.
func ProbeDenied(exec ExecFunc) []string {
	out := []string{}
	for _, table := range probedTables {
		if _, err := exec("SELECT 1 FROM " + table + " LIMIT 0 FORMAT JSON"); err != nil && IsAccessDenied(err.Error()) {
			out = append(out, table)
		}
	}
	return out
}

// storedMetrics are the groups persisted in ch_health_samples.
var storedMetrics = []string{MetricReplication, MetricMerges, MetricMutations, MetricParts, MetricLongQueries}

// IsUnknown reports whether metric failed to collect for this sample.
func (s Sample) IsUnknown(metric string) bool {
	for _, m := range s.Unknown {
		if m == metric {
			return true
		}
	}
	return false
}

func (s *Sample) markUnknown(metric string) {
	if !s.IsUnknown(metric) {
		s.Unknown = append(s.Unknown, metric)
	}
}
