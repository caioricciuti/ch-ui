// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/caioricciuti/ch-ui/internal/clusterhealth"
	"github.com/caioricciuti/ch-ui/internal/config"
	"github.com/caioricciuti/ch-ui/internal/crypto"
	"github.com/caioricciuti/ch-ui/internal/database"
	"github.com/caioricciuti/ch-ui/internal/server/middleware"
	"github.com/caioricciuti/ch-ui/internal/tunnel"
	"github.com/go-chi/chi/v5"
)

// ClusterHealthHandler serves the PRO Cluster Health monitoring endpoints:
// live, fanned-out snapshots of cluster Operations & Database health.
type ClusterHealthHandler struct {
	DB      *database.DB
	Gateway *tunnel.Gateway
	Config  *config.Config
	Store   *clusterhealth.Store
}

const clusterHealthQueryTimeout = 20 * time.Second

// Routes returns a chi.Router with all cluster-health routes mounted.
func (h *ClusterHealthHandler) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/summary", h.GetSummary)
	r.Get("/replication", h.liveHandler(clusterhealth.ReplicationQuery, "system.replicas", false))
	r.Get("/replication-queue", h.liveHandler(clusterhealth.ReplicationQueueQuery, "system.replication_queue", false))
	r.Get("/merges", h.liveHandler(clusterhealth.MergesQuery, "system.merges", false))
	r.Get("/mutations", h.liveHandler(clusterhealth.MutationsQuery, "system.mutations", false))
	r.Get("/parts", h.liveHandler(clusterhealth.PartsPressureQuery, "system.parts", false))
	r.Get("/disks", h.liveHandler(clusterhealth.DisksQuery, "system.disks", false))
	// Keeper & backups may be unsupported on a given deployment; soft-fail them.
	r.Get("/keeper", h.liveHandler(clusterhealth.KeeperQuery, "system.zookeeper_connection", true))
	r.Get("/backups", h.liveHandler(clusterhealth.BackupsQuery, "system.backups", true))
	r.Get("/long-queries", h.getLongQueries)

	// Kill actions run with the caller's own ClickHouse credentials, so
	// ClickHouse grants (KILL QUERY, or ALTER on the table for mutations)
	// decide; CH-UI additionally requires a writer role.
	r.With(middleware.RequireWriter()).Post("/kill-query", h.KillQuery)
	r.With(middleware.RequireWriter()).Post("/kill-mutation", h.KillMutation)

	// History & settings read the samples the background harvester stores.
	// Without a Store, history is empty, settings read as defaults and
	// updates return 503.
	r.Get("/history", h.GetHistory)
	r.Get("/settings", h.GetSettings)
	r.With(middleware.RequireAdmin(h.DB)).Put("/settings", h.UpdateSettings)

	return r
}

// chSession bundles the per-request ClickHouse access the handler needs.
type chSession struct {
	connID   string
	user     string
	password string
}

// session validates the request, ensures the tunnel is online, and decrypts the
// ClickHouse password. It writes the error response itself and returns ok=false
// when the caller should stop.
func (h *ClusterHealthHandler) session(w http.ResponseWriter, r *http.Request) (chSession, bool) {
	sess := middleware.GetSession(r)
	if sess == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return chSession{}, false
	}
	if !h.Gateway.IsTunnelOnline(sess.ConnectionID) {
		writeError(w, http.StatusServiceUnavailable, "Tunnel is offline")
		return chSession{}, false
	}
	password, err := crypto.Decrypt(sess.EncryptedPassword, h.Config.AppSecretKey)
	if err != nil {
		slog.Error("Cluster health: failed to decrypt password", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to decrypt credentials")
		return chSession{}, false
	}
	return chSession{connID: sess.ConnectionID, user: sess.ClickhouseUser, password: password}, true
}

// exec runs a single SQL statement and decodes the result rows.
func (h *ClusterHealthHandler) exec(cs chSession, sql string) ([]map[string]interface{}, error) {
	return h.execWith(cs, sql, nil)
}

// execWith runs sql with the monitoring settings plus extra (bind parameters).
func (h *ClusterHealthHandler) execWith(cs chSession, sql string, extra map[string]string) ([]map[string]interface{}, error) {
	settings := clusterhealth.QuerySettings()
	for k, v := range extra {
		settings[k] = v
	}
	result, err := h.Gateway.ExecuteQueryWithSettingsCtx(context.Background(), cs.connID, sql, cs.user, cs.password, settings, clusterHealthQueryTimeout)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, nil
	}
	return decodeRows(result.Data), nil
}

// resolveCluster determines which cluster to fan out across. An explicit and
// valid ?cluster= override wins; otherwise it picks the cluster containing the
// connected node. Returns "" when the deployment is a single node (queries then
// fall back to the local node).
func (h *ClusterHealthHandler) resolveCluster(r *http.Request, cs chSession) string {
	name, _ := h.resolveClusterErr(r, cs)
	return name
}

// resolveClusterErr is resolveCluster with the lookup error kept: a user who
// may not read system.clusters looks like a single node otherwise.
func (h *ClusterHealthHandler) resolveClusterErr(r *http.Request, cs chSession) (string, error) {
	if override := strings.TrimSpace(r.URL.Query().Get("cluster")); override != "" {
		if clusterhealth.IsValidClusterName(override) {
			return override, nil
		}
		return "", nil // invalid override → degrade to single node rather than error
	}
	return clusterhealth.ResolveClusterErr(func(sql string) ([]map[string]interface{}, error) { return h.exec(cs, sql) })
}

// execFanOut runs build(cluster) and, when a fan-out fails, the same query on
// the local node alone (degraded). The error left standing is the local one:
// a fan-out can fail for reasons the local table does not share (a remote node
// down, no REMOTE grant), and the access notice names the table. remoteGrant
// is the grant the user lacks when that is why the fan-out failed.
func (h *ClusterHealthHandler) execFanOut(cs chSession, cluster string, build func(cluster string) string) (rows []map[string]interface{}, degraded bool, remoteGrant string, err error) {
	rows, err = h.exec(cs, build(cluster))
	if err != nil && cluster != "" {
		fanOutErr := err
		rows, err = h.exec(cs, build(""))
		degraded = err == nil
		if degraded {
			remoteGrant = clusterhealth.RemoteGrant(fanOutErr.Error())
		}
	}
	return rows, degraded, remoteGrant, err
}

// liveResponse is the body of a drill-down that answered. remote_grant and
// ch_user are set when the rows are the local node's only because the user
// may not fan out, so the page can show the grant.
func liveResponse(cs chSession, cluster string, degraded bool, remoteGrant string, rows []map[string]interface{}) map[string]interface{} {
	if rows == nil {
		rows = []map[string]interface{}{}
	}
	out := map[string]interface{}{
		"cluster": cluster, "is_cluster": cluster != "", "supported": true,
		"degraded": degraded, "data": rows,
	}
	if remoteGrant != "" {
		out["remote_grant"] = remoteGrant
		out["ch_user"] = cs.user
	}
	return out
}

// writeAccessDenied answers a drill-down whose system table the session's
// ClickHouse user may not read: 200 with access_denied naming the table, so
// the page can show the grant instead of reading it as an outage or as a
// CH-UI role problem.
func writeAccessDenied(w http.ResponseWriter, cs chSession, cluster, table string) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"cluster": cluster, "is_cluster": cluster != "", "supported": true,
		"access_denied": table, "ch_user": cs.user, "data": []interface{}{},
	})
}

// liveHandler builds a drill-down endpoint for a fanned-out query on table.
// softFail marks queries against tables that may not exist on every deployment
// (Keeper, backups): those return supported:false with an empty list instead
// of an error. A missing grant is reported as access_denied, never as
// unsupported. When a fan-out query fails on a real cluster, it retries scoped
// to the local node and flags the response as degraded.
func (h *ClusterHealthHandler) liveHandler(build func(cluster string) string, table string, softFail bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cs, ok := h.session(w, r)
		if !ok {
			return
		}
		cluster := h.resolveCluster(r, cs)

		rows, degraded, remoteGrant, err := h.execFanOut(cs, cluster, build)
		if err != nil && clusterhealth.IsAccessDenied(err.Error()) {
			writeAccessDenied(w, cs, cluster, table)
			return
		}
		if err != nil {
			if softFail {
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"cluster": cluster, "is_cluster": cluster != "", "supported": false, "data": []interface{}{},
				})
				return
			}
			slog.Warn("Cluster health query failed", "error", err, "connection", cs.connID)
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, liveResponse(cs, cluster, degraded, remoteGrant, rows))
	}
}

// getLongQueries is a dedicated handler because its query takes the configured
// long-query threshold.
func (h *ClusterHealthHandler) getLongQueries(w http.ResponseWriter, r *http.Request) {
	cs, ok := h.session(w, r)
	if !ok {
		return
	}
	cluster := h.resolveCluster(r, cs)
	threshold := h.thresholdFor(cs.connID)

	build := func(c string) string { return clusterhealth.LongQueriesQuery(c, threshold) }
	rows, degraded, remoteGrant, err := h.execFanOut(cs, cluster, build)
	if err != nil && clusterhealth.IsAccessDenied(err.Error()) {
		writeAccessDenied(w, cs, cluster, "system.processes")
		return
	}
	if err != nil {
		slog.Warn("Cluster health long-queries failed", "error", err, "connection", cs.connID)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	body := liveResponse(cs, cluster, degraded, remoteGrant, rows)
	body["threshold_seconds"] = threshold
	writeJSON(w, http.StatusOK, body)
}

// GetSummary returns the live per-node health rollup plus parts limits — the data
// behind the page's headline tiles and status badges.
func (h *ClusterHealthHandler) GetSummary(w http.ResponseWriter, r *http.Request) {
	cs, ok := h.session(w, r)
	if !ok {
		return
	}
	cluster, clusterErr := h.resolveClusterErr(r, cs)
	threshold := h.thresholdFor(cs.connID)

	exec := clusterhealth.ExecFunc(func(sql string) ([]map[string]interface{}, error) { return h.exec(cs, sql) })
	capturedAt := time.Now().UTC().Format(time.RFC3339)

	col, degraded, _ := clusterhealth.LiveSummary(exec, cluster, threshold, capturedAt)
	errs := col.Errors
	if errs == nil {
		errs = map[string]string{}
	}

	// A restricted user gets every table the page needs in one notice, not
	// only the ones behind the headline metrics. Unrestricted users pay no
	// extra queries.
	denied := clusterhealth.DeniedTables(errs)
	if len(denied) > 0 || (clusterErr != nil && clusterhealth.IsAccessDenied(clusterErr.Error())) {
		denied = append(denied, clusterhealth.ProbeDenied(exec)...)
		sort.Strings(denied)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"cluster":           cluster,
		"is_cluster":        cluster != "",
		"degraded":          degraded,
		"captured_at":       capturedAt,
		"threshold_seconds": threshold,
		"parts_limits":      col.Limits,
		"nodes":             col.Samples,
		"errors":            errs,
		// System tables the session's ClickHouse user may not read; what
		// they feed is unknown until an admin grants SELECT on them.
		"access_denied": denied,
		// The grant the user lacks when the page shows the connected node
		// only because the fan-out was denied; "" otherwise.
		"remote_grant": col.RemoteGrant,
		"ch_user":      cs.user,
	})
}

// thresholdFor returns the configured long-query threshold for a connection,
// falling back to the default when the Store is unavailable or unset.
func (h *ClusterHealthHandler) thresholdFor(connID string) int {
	if h.Store == nil {
		return clusterhealth.DefaultSettings(connID).LongQueryThresholdSecs
	}
	s, err := h.Store.GetSettings(connID)
	if err != nil {
		return clusterhealth.DefaultSettings(connID).LongQueryThresholdSecs
	}
	return s.LongQueryThresholdSecs
}

// GetHistory returns stored time-series samples for charting. The ?range= param
// accepts a Go-style duration suffix (e.g. 1h, 6h, 24h, 168h) or 7d-style days;
// it defaults to the last 6 hours.
func (h *ClusterHealthHandler) GetHistory(w http.ResponseWriter, r *http.Request) {
	sess := middleware.GetSession(r)
	if sess == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	if h.Store == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"data": []interface{}{}})
		return
	}
	window := parseRange(r.URL.Query().Get("range"), 6*time.Hour)
	since := time.Now().UTC().Add(-window).Format(time.RFC3339)
	samples, err := h.Store.GetHistory(sess.ConnectionID, since)
	if err != nil {
		slog.Warn("Cluster health history failed", "error", err, "connection", sess.ConnectionID)
		writeError(w, http.StatusInternalServerError, "Failed to load history")
		return
	}
	if samples == nil {
		samples = []clusterhealth.HistorySample{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"since": since, "data": samples})
}

// GetSettings returns the per-connection monitoring settings (or defaults).
func (h *ClusterHealthHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	sess := middleware.GetSession(r)
	if sess == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	if h.Store == nil {
		writeJSON(w, http.StatusOK, clusterhealth.DefaultSettings(sess.ConnectionID))
		return
	}
	settings, err := h.Store.GetSettings(sess.ConnectionID)
	if err != nil {
		slog.Warn("Cluster health settings load failed", "error", err, "connection", sess.ConnectionID)
		writeError(w, http.StatusInternalServerError, "Failed to load settings")
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// UpdateSettings persists monitoring settings for the connection (admin only).
func (h *ClusterHealthHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	sess := middleware.GetSession(r)
	if sess == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	if h.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "Cluster health storage unavailable")
		return
	}
	var in clusterhealth.Settings
	if err := decodeBody(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	in.ConnectionID = sess.ConnectionID
	saved, err := h.Store.UpsertSettings(in)
	if err != nil {
		slog.Warn("Cluster health settings save failed", "error", err, "connection", sess.ConnectionID)
		writeError(w, http.StatusInternalServerError, "Failed to save settings")
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

// KillQuery cancels a running query by id: KILL QUERY ... ASYNC, ON CLUSTER
// when the connection is a cluster (falling back to the connected node when
// distributed DDL is unavailable).
func (h *ClusterHealthHandler) KillQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		QueryID string `json:"query_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	queryID := strings.TrimSpace(body.QueryID)
	if queryID == "" || len(queryID) > 512 {
		writeError(w, http.StatusBadRequest, "query_id is required")
		return
	}
	cs, ok := h.session(w, r)
	if !ok {
		return
	}
	cluster := h.resolveCluster(r, cs)
	build := func(c string) string {
		return "KILL QUERY" + clusterhealth.OnCluster(c) + " WHERE query_id = {kill_query_id:String} ASYNC FORMAT JSON"
	}
	h.runKill(w, r, cs, cluster, build, map[string]string{"param_kill_query_id": queryID},
		"cluster_health.query.killed", "query_id="+queryID)
}

// KillMutation cancels an unfinished mutation, identified by database, table
// and mutation_id.
func (h *ClusterHealthHandler) KillMutation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Database   string `json:"database"`
		Table      string `json:"table"`
		MutationID string `json:"mutation_id"`
	}
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	db, table, id := strings.TrimSpace(body.Database), strings.TrimSpace(body.Table), strings.TrimSpace(body.MutationID)
	if db == "" || table == "" || id == "" {
		writeError(w, http.StatusBadRequest, "database, table and mutation_id are required")
		return
	}
	cs, ok := h.session(w, r)
	if !ok {
		return
	}
	cluster := h.resolveCluster(r, cs)
	build := func(c string) string {
		return "KILL MUTATION" + clusterhealth.OnCluster(c) +
			" WHERE database = {kill_db:String} AND table = {kill_table:String} AND mutation_id = {kill_mutation_id:String} FORMAT JSON"
	}
	h.runKill(w, r, cs, cluster, build, map[string]string{
		"param_kill_db": db, "param_kill_table": table, "param_kill_mutation_id": id,
	}, "cluster_health.mutation.killed", fmt.Sprintf("%s.%s mutation_id=%s", db, table, id))
}

// runKill executes a KILL statement (ON CLUSTER first when a cluster is known)
// with the caller's credentials and records an audit entry on success.
func (h *ClusterHealthHandler) runKill(w http.ResponseWriter, r *http.Request, cs chSession, cluster string,
	build func(cluster string) string, params map[string]string, action, details string) {
	scope := "local"
	rows, err := h.execWith(cs, build(cluster), params)
	if err == nil && cluster != "" {
		scope = "cluster"
	}
	if err != nil && cluster != "" {
		// ON CLUSTER needs distributed DDL (Keeper); without it, kill on the
		// connected node only.
		if rows2, err2 := h.execWith(cs, build(""), params); err2 == nil {
			rows, err = rows2, nil
		}
	}
	if err != nil {
		slog.Warn("Cluster health kill failed", "action", action, "error", err, "connection", cs.connID)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if rows == nil {
		rows = []map[string]interface{}{}
	}
	if scope == "local" && len(rows) == 0 {
		writeError(w, http.StatusNotFound, "Nothing to kill: it may have finished already, or it runs on another node")
		return
	}
	sess := middleware.GetSession(r)
	actor := middleware.Actor(sess)
	auditDetails := details + " scope=" + scope
	if cluster != "" {
		auditDetails += " cluster=" + cluster
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         action,
		Username:       &actor,
		ClickhouseUser: &sess.ClickhouseUser,
		ConnectionID:   &sess.ConnectionID,
		Details:        &auditDetails,
		IPAddress:      strPtr(getClientIP(r)),
	})
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "scope": scope, "data": rows})
}

// parseRange converts a range string into a duration, accepting both Go durations
// (1h, 30m) and a Nd day suffix (7d). Falls back to def on empty/invalid input.
func parseRange(s string, def time.Duration) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	if strings.HasSuffix(s, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && days > 0 {
			return time.Duration(days) * 24 * time.Hour
		}
		return def
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return def
}

// decodeBody is a small helper for JSON request bodies.
func decodeBody(r *http.Request, v interface{}) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}
