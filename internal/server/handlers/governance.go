// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caioricciuti/ch-ui/internal/config"
	"github.com/caioricciuti/ch-ui/internal/crypto"
	"github.com/caioricciuti/ch-ui/internal/database"
	"github.com/caioricciuti/ch-ui/internal/governance"
	"github.com/caioricciuti/ch-ui/internal/safe"
	"github.com/caioricciuti/ch-ui/internal/server/middleware"
	"github.com/caioricciuti/ch-ui/internal/tunnel"
	"github.com/go-chi/chi/v5"
)

// GovernanceHandler handles all governance-related HTTP endpoints.
type GovernanceHandler struct {
	DB      *database.DB
	Gateway *tunnel.Gateway
	Config  *config.Config
	Store   *governance.Store
	Syncer  *governance.Syncer
}

// Routes returns a chi.Router with all governance routes mounted.
func (h *GovernanceHandler) Routes() chi.Router {
	r := chi.NewRouter()

	// Overview & Sync
	r.Get("/overview", h.GetOverview)
	// Admin only: a sync run by someone with fewer grants would mark what
	// they cannot see as dropped.
	r.With(middleware.RequireAdmin(h.DB)).Post("/sync", h.TriggerSync)
	r.With(middleware.RequireAdmin(h.DB)).Post("/sync/{type}", h.TriggerSingleSync)
	r.Get("/sync/status", h.GetSyncStatus)

	// Metadata
	r.Get("/databases", h.ListDatabases)
	r.Get("/tables", h.ListTables)
	r.Get("/tables/{db}/{table}", h.GetTableDetail)
	r.Get("/tables/{db}/{table}/notes", h.ListTableNotes)
	r.Get("/tables/{db}/{table}/columns/{column}/notes", h.ListColumnNotes)
	r.With(middleware.RequireAdmin(h.DB)).Post("/tables/{db}/{table}/notes", h.CreateTableNote)
	r.With(middleware.RequireAdmin(h.DB)).Post("/tables/{db}/{table}/columns/{column}/notes", h.CreateColumnNote)
	r.With(middleware.RequireAdmin(h.DB)).Delete("/notes/{id}", h.DeleteObjectNote)
	r.With(middleware.RequireAdmin(h.DB)).Put("/tables/{db}/{table}/comment", h.UpdateTableComment)
	r.With(middleware.RequireAdmin(h.DB)).Put("/tables/{db}/{table}/columns/{column}/comment", h.UpdateColumnComment)
	r.Get("/schema-changes", h.ListSchemaChanges)

	// Query Log (admin-only: the harvest runs with privileged credentials and
	// stores every user's SQL text)
	r.With(middleware.RequireAdmin(h.DB)).Get("/query-log", h.ListQueryLog)
	r.With(middleware.RequireAdmin(h.DB)).Get("/query-log/{query_id}", h.GetQueryByQueryID)

	// Query harvest settings (conditional system.query_log harvesting)
	r.Get("/query-harvest", h.GetQueryHarvestSettings)
	r.With(middleware.RequireAdmin(h.DB)).Put("/query-harvest", h.UpdateQueryHarvestSettings)

	// Tags
	r.Get("/tags", h.ListTags)
	r.With(middleware.RequireAdmin(h.DB)).Post("/tags", h.CreateTag)
	r.With(middleware.RequireAdmin(h.DB)).Delete("/tags/{id}", h.DeleteTag)

	// Access
	r.Route("/access", func(ar chi.Router) {
		ar.Get("/users", h.ListChUsers)
		ar.With(middleware.RequireAdmin(h.DB)).Post("/users", h.CreateChUser)
		ar.With(middleware.RequireAdmin(h.DB)).Delete("/users/{name}", h.DeleteChUser)
		ar.Get("/roles", h.ListChRoles)
		ar.Get("/matrix", h.GetAccessMatrix)
		ar.Get("/over-permissions", h.GetOverPermissions)
	})

	// Policies
	r.Route("/policies", func(pr chi.Router) {
		pr.With(middleware.RequireAdmin(h.DB)).Get("/", h.ListPolicies)
		pr.With(middleware.RequireAdmin(h.DB)).Post("/", h.CreatePolicy)
		pr.With(middleware.RequireAdmin(h.DB)).Get("/{id}", h.GetPolicy)
		pr.With(middleware.RequireAdmin(h.DB)).Put("/{id}", h.UpdatePolicy)
		pr.With(middleware.RequireAdmin(h.DB)).Delete("/{id}", h.DeletePolicy)
	})

	// Violations and incidents (admin-only: they name other users and link to
	// the harvested query text). The overview keeps the counts for everyone.
	r.With(middleware.RequireAdmin(h.DB)).Get("/violations", h.ListViolations)
	r.With(middleware.RequireAdmin(h.DB)).Post("/violations/{id}/incident", h.CreateIncidentFromViolation)

	// Incidents
	r.With(middleware.RequireAdmin(h.DB)).Get("/incidents", h.ListIncidents)
	r.With(middleware.RequireAdmin(h.DB)).Get("/incidents/{id}", h.GetIncident)
	r.With(middleware.RequireAdmin(h.DB)).Post("/incidents", h.CreateIncident)
	r.With(middleware.RequireAdmin(h.DB)).Put("/incidents/{id}", h.UpdateIncident)
	r.With(middleware.RequireAdmin(h.DB)).Get("/incidents/{id}/comments", h.ListIncidentComments)
	r.With(middleware.RequireAdmin(h.DB)).Post("/incidents/{id}/comments", h.CreateIncidentComment)

	// Audit logs (admin-only — the trail contains other users' usernames, IPs,
	// and query text)
	r.With(middleware.RequireAdmin(h.DB)).Get("/audit-logs", h.GetAuditLogs)
	r.With(middleware.RequireAdmin(h.DB)).Get("/audit-logs/export", h.GetAuditLogsExport)

	// Alerts management. Anyone can read (channel secrets are redacted);
	// changing channels or rules, and sending a test, is admin only.
	r.Route("/alerts", func(ar chi.Router) {
		admin := middleware.RequireAdmin(h.DB)
		ar.Get("/channels", h.ListAlertChannels)
		ar.With(admin).Post("/channels", h.CreateAlertChannel)
		ar.With(admin).Put("/channels/{id}", h.UpdateAlertChannel)
		ar.With(admin).Delete("/channels/{id}", h.DeleteAlertChannel)
		ar.With(admin).Post("/channels/{id}/test", h.TestAlertChannel)
		ar.Get("/rules", h.ListAlertRules)
		ar.With(admin).Post("/rules", h.CreateAlertRule)
		ar.With(admin).Put("/rules/{id}", h.UpdateAlertRule)
		ar.With(admin).Delete("/rules/{id}", h.DeleteAlertRule)
		ar.Get("/events", h.ListAlertEvents)
		// Silences are admin only; acknowledging an incident is open to
		// writers (admin and analyst), access drift to admins only. Viewers
		// read both.
		ar.Get("/silences", h.ListAlertSilences)
		ar.With(admin).Post("/silences", h.CreateAlertSilence)
		ar.With(admin).Put("/silences/{id}", h.UpdateAlertSilence)
		ar.With(admin).Post("/silences/{id}/expire", h.ExpireAlertSilence)
		ar.Get("/firing", h.ListFiringIncidents)
		writer := middleware.RequireWriter()
		ar.With(writer).Post("/acks", h.CreateAlertAck)
		ar.With(writer).Delete("/acks/{id}", h.DeleteAlertAck)
	})

	return r
}

// ── Helpers ──────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) getCredentials(r *http.Request) (*governance.CHCredentials, error) {
	session := middleware.GetSession(r)
	if session == nil {
		return nil, fmt.Errorf("not authenticated")
	}
	password, err := crypto.Decrypt(session.EncryptedPassword, h.Config.AppSecretKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt credentials: %w", err)
	}
	return &governance.CHCredentials{
		ConnectionID: session.ConnectionID,
		User:         session.ClickhouseUser,
		Password:     password,
	}, nil
}

func (h *GovernanceHandler) executeClickHouseSQL(ctx context.Context, creds *governance.CHCredentials, sql string) error {
	_, err := h.Gateway.ExecuteQueryWithSettingsCtx(ctx, creds.ConnectionID, sql, creds.User, creds.Password, nil, 30*time.Second)
	if err != nil {
		return fmt.Errorf("execute clickhouse query: %w", err)
	}
	return nil
}

func (h *GovernanceHandler) triggerSyncAsync(creds governance.CHCredentials, syncType governance.SyncType) {
	if !h.DB.GovernanceSyncEnabled() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := h.Syncer.SyncSingle(ctx, creds, syncType); err != nil {
			slog.Warn("Governance async sync failed", "connection", creds.ConnectionID, "type", syncType, "error", err)
		}
	}()
}

func (h *GovernanceHandler) connectionID(r *http.Request) string {
	session := middleware.GetSession(r)
	if session == nil {
		return ""
	}
	return session.ConnectionID
}

func queryInt(r *http.Request, key string, defaultVal int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return defaultVal
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return defaultVal
	}
	return n
}

func queryIntBounded(r *http.Request, key string, defaultVal, minVal, maxVal int) int {
	n := queryInt(r, key, defaultVal)
	if n < minVal {
		return minVal
	}
	if n > maxVal {
		return maxVal
	}
	return n
}

// ── Overview & Sync ──────────────────────────────────────────────────────────

func (h *GovernanceHandler) GetOverview(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	overview, err := h.Store.GetOverview(connID)
	if err != nil {
		slog.Error("Failed to get governance overview", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to get overview")
		return
	}
	// Non-admins see the counts but not the recent violations, which name
	// other users (the violation list itself is admin-only).
	if s := middleware.GetSession(r); overview != nil && (s == nil || s.UserRole != "admin") {
		overview.RecentViolations = nil
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"overview": overview})
}

func (h *GovernanceHandler) TriggerSync(w http.ResponseWriter, r *http.Request) {
	if !h.DB.GovernanceSyncEnabled() {
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"success": false,
			"error":   "governance_sync_disabled",
			"hint":    "Enable governance sync in Governance → Settings before triggering a sync.",
		})
		return
	}

	creds, err := h.getCredentials(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	result, err := h.Syncer.SyncConnection(r.Context(), *creds)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	session := middleware.GetSession(r)
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.sync",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr("full sync triggered"),
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "result": result})
}

func (h *GovernanceHandler) TriggerSingleSync(w http.ResponseWriter, r *http.Request) {
	if !h.DB.GovernanceSyncEnabled() {
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"success": false,
			"error":   "governance_sync_disabled",
			"hint":    "Enable governance sync in Governance → Settings before triggering a sync.",
		})
		return
	}

	syncType := governance.SyncType(chi.URLParam(r, "type"))
	if syncType != governance.SyncMetadata && syncType != governance.SyncQueryLog && syncType != governance.SyncAccess {
		writeError(w, http.StatusBadRequest, "Invalid sync type. Use: metadata, query_log, access")
		return
	}

	creds, err := h.getCredentials(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	if err := h.Syncer.SyncSingle(r.Context(), *creds, syncType); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (h *GovernanceHandler) GetSyncStatus(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	states, err := h.Store.GetSyncStates(connID)
	if err != nil {
		slog.Error("Failed to get sync status", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to get sync status")
		return
	}
	if states == nil {
		states = []governance.SyncState{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"sync_states": states})
}

// ── Metadata ─────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) ListDatabases(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	databases, err := h.Store.GetDatabases(connID)
	if err != nil {
		slog.Error("Failed to list governance databases", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list databases")
		return
	}
	if databases == nil {
		databases = []governance.GovDatabase{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"databases": databases})
}

func (h *GovernanceHandler) ListTables(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	dbFilter := r.URL.Query().Get("database")
	var tables []governance.GovTable
	var err error

	if dbFilter != "" {
		tables, err = h.Store.GetTablesByDatabase(connID, dbFilter)
	} else {
		tables, err = h.Store.GetTables(connID)
	}
	if err != nil {
		slog.Error("Failed to list governance tables", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list tables")
		return
	}
	if tables == nil {
		tables = []governance.GovTable{}
	}

	// Enrich with tags
	for i := range tables {
		tags, _ := h.Store.GetTagsForTable(connID, tables[i].DatabaseName, tables[i].TableName)
		tagNames := make([]string, 0)
		for _, t := range tags {
			if t.ObjectType == "table" {
				tagNames = append(tagNames, t.Tag)
			}
		}
		tables[i].Tags = tagNames
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"tables": tables, "total": len(tables)})
}

func (h *GovernanceHandler) GetTableDetail(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	dbName := chi.URLParam(r, "db")
	tableName := chi.URLParam(r, "table")

	table, err := h.Store.GetTableByName(connID, dbName, tableName)
	if err != nil {
		slog.Error("Failed to get table detail", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to get table")
		return
	}
	if table == nil {
		writeError(w, http.StatusNotFound, "Table not found")
		return
	}

	// Get columns
	columns, _ := h.Store.GetColumns(connID, dbName, tableName)
	if columns == nil {
		columns = []governance.GovColumn{}
	}

	// Enrich columns with tags
	for i := range columns {
		colTags, _ := h.Store.GetTagsForColumn(connID, dbName, tableName, columns[i].ColumnName)
		tagNames := make([]string, 0)
		for _, t := range colTags {
			tagNames = append(tagNames, t.Tag)
		}
		columns[i].Tags = tagNames
	}

	// Get table tags
	tableTags, _ := h.Store.GetTagsForTable(connID, dbName, tableName)
	tagNames := make([]string, 0)
	for _, t := range tableTags {
		if t.ObjectType == "table" {
			tagNames = append(tagNames, t.Tag)
		}
	}
	table.Tags = tagNames

	// Recent queries carry other users' SQL text: admins only.
	queries := []governance.QueryLogEntry{}
	if s := middleware.GetSession(r); s != nil && s.UserRole == "admin" {
		if q, _, err := h.Store.GetQueryLog(connID, 20, 0, "", dbName+"."+tableName); err == nil && q != nil {
			queries = q
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"table":          table,
		"columns":        columns,
		"tags":           tableTags,
		"queries":        queries,
		"recent_queries": queries,
	})
}

func (h *GovernanceHandler) UpdateTableComment(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	creds, err := h.getCredentials(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	dbName := strings.TrimSpace(chi.URLParam(r, "db"))
	tableName := strings.TrimSpace(chi.URLParam(r, "table"))
	if dbName == "" || tableName == "" {
		writeError(w, http.StatusBadRequest, "Database and table are required")
		return
	}

	var body struct {
		Comment string `json:"comment"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	sql := fmt.Sprintf(
		"ALTER TABLE %s.%s MODIFY COMMENT '%s'",
		safe.Identifier(dbName),
		safe.Identifier(tableName),
		safe.Literal(body.Comment),
	)
	if err := h.executeClickHouseSQL(r.Context(), creds, sql); err != nil {
		slog.Error("Failed to update table comment", "connection", session.ConnectionID, "db", dbName, "table", tableName, "error", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.table.comment.updated",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("%s.%s", dbName, tableName)),
	})

	h.triggerSyncAsync(*creds, governance.SyncMetadata)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (h *GovernanceHandler) UpdateColumnComment(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	creds, err := h.getCredentials(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	dbName := strings.TrimSpace(chi.URLParam(r, "db"))
	tableName := strings.TrimSpace(chi.URLParam(r, "table"))
	columnName := strings.TrimSpace(chi.URLParam(r, "column"))
	if dbName == "" || tableName == "" || columnName == "" {
		writeError(w, http.StatusBadRequest, "Database, table, and column are required")
		return
	}

	var body struct {
		Comment string `json:"comment"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	sql := fmt.Sprintf(
		"ALTER TABLE %s.%s COMMENT COLUMN %s '%s'",
		safe.Identifier(dbName),
		safe.Identifier(tableName),
		safe.Identifier(columnName),
		safe.Literal(body.Comment),
	)
	if err := h.executeClickHouseSQL(r.Context(), creds, sql); err != nil {
		slog.Error("Failed to update column comment", "connection", session.ConnectionID, "db", dbName, "table", tableName, "column", columnName, "error", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.column.comment.updated",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("%s.%s.%s", dbName, tableName, columnName)),
	})

	h.triggerSyncAsync(*creds, governance.SyncMetadata)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (h *GovernanceHandler) ListTableNotes(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	dbName := strings.TrimSpace(chi.URLParam(r, "db"))
	tableName := strings.TrimSpace(chi.URLParam(r, "table"))
	if dbName == "" || tableName == "" {
		writeError(w, http.StatusBadRequest, "Database and table are required")
		return
	}
	notes, err := h.Store.ListObjectComments(connID, "table", dbName, tableName, "", 200)
	if err != nil {
		slog.Error("Failed to list table notes", "connection", connID, "db", dbName, "table", tableName, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list table notes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"notes": notes})
}

func (h *GovernanceHandler) ListColumnNotes(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	dbName := strings.TrimSpace(chi.URLParam(r, "db"))
	tableName := strings.TrimSpace(chi.URLParam(r, "table"))
	columnName := strings.TrimSpace(chi.URLParam(r, "column"))
	if dbName == "" || tableName == "" || columnName == "" {
		writeError(w, http.StatusBadRequest, "Database, table and column are required")
		return
	}
	notes, err := h.Store.ListObjectComments(connID, "column", dbName, tableName, columnName, 200)
	if err != nil {
		slog.Error("Failed to list column notes", "connection", connID, "db", dbName, "table", tableName, "column", columnName, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list column notes")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"notes": notes})
}

func (h *GovernanceHandler) CreateTableNote(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	dbName := strings.TrimSpace(chi.URLParam(r, "db"))
	tableName := strings.TrimSpace(chi.URLParam(r, "table"))
	if dbName == "" || tableName == "" {
		writeError(w, http.StatusBadRequest, "Database and table are required")
		return
	}
	var body struct {
		CommentText string `json:"comment_text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	commentText := strings.TrimSpace(body.CommentText)
	if commentText == "" {
		writeError(w, http.StatusBadRequest, "comment_text is required")
		return
	}
	if len(commentText) > 4000 {
		writeError(w, http.StatusBadRequest, "comment_text must be <= 4000 characters")
		return
	}
	id, err := h.Store.CreateObjectComment(session.ConnectionID, "table", dbName, tableName, "", commentText, middleware.Actor(session))
	if err != nil {
		slog.Error("Failed to create table note", "connection", session.ConnectionID, "db", dbName, "table", tableName, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create table note")
		return
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.table.note.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("%s.%s", dbName, tableName)),
	})
	writeJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "success": true})
}

func (h *GovernanceHandler) CreateColumnNote(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	dbName := strings.TrimSpace(chi.URLParam(r, "db"))
	tableName := strings.TrimSpace(chi.URLParam(r, "table"))
	columnName := strings.TrimSpace(chi.URLParam(r, "column"))
	if dbName == "" || tableName == "" || columnName == "" {
		writeError(w, http.StatusBadRequest, "Database, table and column are required")
		return
	}
	var body struct {
		CommentText string `json:"comment_text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	commentText := strings.TrimSpace(body.CommentText)
	if commentText == "" {
		writeError(w, http.StatusBadRequest, "comment_text is required")
		return
	}
	if len(commentText) > 4000 {
		writeError(w, http.StatusBadRequest, "comment_text must be <= 4000 characters")
		return
	}
	id, err := h.Store.CreateObjectComment(session.ConnectionID, "column", dbName, tableName, columnName, commentText, middleware.Actor(session))
	if err != nil {
		slog.Error("Failed to create column note", "connection", session.ConnectionID, "db", dbName, "table", tableName, "column", columnName, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create column note")
		return
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.column.note.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("%s.%s.%s", dbName, tableName, columnName)),
	})
	writeJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "success": true})
}

func (h *GovernanceHandler) DeleteObjectNote(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	if err := h.Store.DeleteObjectComment(session.ConnectionID, id); err != nil {
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "Note not found")
			return
		}
		slog.Error("Failed to delete object note", "connection", session.ConnectionID, "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete note")
		return
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.object.note.deleted",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(id),
	})
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (h *GovernanceHandler) ListSchemaChanges(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	limit := queryIntBounded(r, "limit", 50, 1, 500)
	changes, err := h.Store.GetSchemaChanges(connID, limit)
	if err != nil {
		slog.Error("Failed to list schema changes", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list schema changes")
		return
	}
	if changes == nil {
		changes = []governance.SchemaChange{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"changes": changes})
}

// ── Query Log ────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) ListQueryLog(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	limit := queryIntBounded(r, "limit", 100, 1, 5000)
	offset := queryIntBounded(r, "offset", 0, 0, 1000000)
	user := r.URL.Query().Get("user")
	table := r.URL.Query().Get("table")

	entries, total, err := h.Store.GetQueryLog(connID, limit, offset, user, table)
	if err != nil {
		slog.Error("Failed to list query log", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list query log")
		return
	}
	if entries == nil {
		entries = []governance.QueryLogEntry{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"entries": entries, "total": total})
}

// GetQueryHarvestSettings returns the query-harvest mode plus the current
// connection's policy count so the UI can tell when auto mode pauses the
// harvest.
func (h *GovernanceHandler) GetQueryHarvestSettings(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	policyCount := 0
	if policies, err := h.Store.GetPolicies(connID); err != nil {
		slog.Warn("Failed to count policies for query harvest settings", "error", err)
	} else {
		policyCount = len(policies)
	}

	mode := h.DB.QueryHarvestMode()
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"mode":            mode,
		"min_duration_ms": governance.QueryHarvestMinDurationMs(h.DB),
		"policy_count":    policyCount,
		"harvesting":      mode == database.QueryHarvestModeAlways || (mode == database.QueryHarvestModeAuto && policyCount > 0),
	})
}

// UpdateQueryHarvestSettings persists the query-harvest mode (admin-only).
func (h *GovernanceHandler) UpdateQueryHarvestSettings(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	var body struct {
		Mode          string `json:"mode"`
		MinDurationMs *int64 `json:"min_duration_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if strings.TrimSpace(body.Mode) == "" {
		body.Mode = h.DB.QueryHarvestMode()
	}
	if body.MinDurationMs != nil && (*body.MinDurationMs < 0 || *body.MinDurationMs > governance.MaxQueryHarvestMinDurationMs) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("min_duration_ms must be between 0 and %d", governance.MaxQueryHarvestMinDurationMs))
		return
	}

	if err := h.DB.SetQueryHarvestMode(body.Mode); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	details := fmt.Sprintf(`{"mode":%q}`, strings.ToLower(strings.TrimSpace(body.Mode)))
	if body.MinDurationMs != nil {
		if err := governance.SetQueryHarvestMinDurationMs(h.DB, *body.MinDurationMs); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		details = fmt.Sprintf(`{"mode":%q,"min_duration_ms":%d}`, strings.ToLower(strings.TrimSpace(body.Mode)), *body.MinDurationMs)
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.query_harvest_mode",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		Details:        strPtr(details),
		IPAddress:      strPtr(getClientIP(r)),
	})

	h.GetQueryHarvestSettings(w, r)
}

// GetQueryByQueryID returns a single query log entry by ClickHouse query_id.
func (h *GovernanceHandler) GetQueryByQueryID(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	queryID := chi.URLParam(r, "query_id")
	if queryID == "" {
		writeError(w, http.StatusBadRequest, "query_id is required")
		return
	}

	entry, err := h.Store.GetQueryByQueryID(connID, queryID)
	if err != nil {
		writeError(w, http.StatusNotFound, "Query not found")
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"entry": entry})
}

// ── Tags ─────────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) ListTags(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	dbName := r.URL.Query().Get("database")
	tableName := r.URL.Query().Get("table")

	var tags []governance.TagEntry
	var err error

	if dbName != "" && tableName != "" {
		tags, err = h.Store.GetTagsForTable(connID, dbName, tableName)
	} else {
		tags, err = h.Store.GetTags(connID)
	}
	if err != nil {
		slog.Error("Failed to list tags", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list tags")
		return
	}
	if tags == nil {
		tags = []governance.TagEntry{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"tags": tags})
}

func (h *GovernanceHandler) CreateTag(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	var body struct {
		ObjectType   string `json:"object_type"`
		DatabaseName string `json:"database_name"`
		TableName    string `json:"table_name"`
		ColumnName   string `json:"column_name"`
		Tag          string `json:"tag"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	tag := governance.SensitivityTag(strings.ToUpper(body.Tag))
	if !governance.ValidTags[tag] {
		writeError(w, http.StatusBadRequest, "Invalid tag. Valid: PII, FINANCIAL, INTERNAL, PUBLIC, CRITICAL")
		return
	}

	if body.ObjectType != "table" && body.ObjectType != "column" {
		writeError(w, http.StatusBadRequest, "object_type must be 'table' or 'column'")
		return
	}

	if body.DatabaseName == "" || body.TableName == "" {
		writeError(w, http.StatusBadRequest, "database_name and table_name are required")
		return
	}

	id, err := h.Store.CreateTag(
		session.ConnectionID, body.ObjectType, body.DatabaseName, body.TableName,
		body.ColumnName, tag, middleware.Actor(session),
	)
	if err != nil {
		slog.Error("Failed to create tag", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create tag")
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.tag.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("%s on %s.%s", tag, body.DatabaseName, body.TableName)),
	})

	writeJSON(w, http.StatusCreated, map[string]interface{}{"id": id})
}

func (h *GovernanceHandler) DeleteTag(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Tag ID required")
		return
	}

	deleted, err := h.Store.DeleteTag(session.ConnectionID, id)
	if err != nil {
		slog.Error("Failed to delete tag", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete tag")
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "Tag not found")
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.tag.deleted",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("tag %s deleted", id)),
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// ── Access ───────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) ListChUsers(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	users, err := h.Store.GetChUsers(connID)
	if err != nil {
		slog.Error("Failed to list CH users", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list users")
		return
	}
	if users == nil {
		users = []governance.ChUser{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"users": users})
}

func (h *GovernanceHandler) CreateChUser(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	creds, err := h.getCredentials(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	var body struct {
		Name string `json:"name"`
		// Auth carries a hash made by the client, as on Admin → Users.
		Auth *chUserAuth `json:"auth"`
		// Removed in v2.33.0 and refused; read only to say so.
		Password     string   `json:"password"`
		AuthType     string   `json:"auth_type"`
		DefaultRoles []string `json:"default_roles"`
		IfNotExists  *bool    `json:"if_not_exists"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	auth, errMsg := resolveChUserAuth(body.Auth, body.AuthType, body.Password, false)
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}

	allRoles, roleNames, parseErr := parseDefaultRolesInput(body.DefaultRoles)
	if parseErr != nil {
		writeError(w, http.StatusBadRequest, parseErr.Error())
		return
	}

	// Plain CREATE USER (if_not_exists is ignored): an existing account must
	// not silently receive the requested roles.
	if err := h.executeClickHouseSQL(r.Context(), creds, buildCreateChUserSQL(name, auth)); err != nil {
		if isAccessEntityExistsError(err) {
			writeError(w, http.StatusConflict, fmt.Sprintf("ClickHouse user %q already exists", name))
			return
		}
		// ClickHouse can quote the statement back, password included.
		msg := auth.mask(err.Error())
		slog.Error("Failed to create ClickHouse user", "connection", session.ConnectionID, "name", name, "error", msg)
		writeError(w, http.StatusBadGateway, msg)
		return
	}

	escapedRoles := make([]string, 0, len(roleNames))
	for _, role := range roleNames {
		escapedRoles = append(escapedRoles, safe.Identifier(role))
	}
	if len(escapedRoles) > 0 {
		grantSQL := "GRANT " + strings.Join(escapedRoles, ", ") + " TO " + safe.Identifier(name)
		if err := h.executeClickHouseSQL(r.Context(), creds, grantSQL); err != nil {
			slog.Error("ClickHouse user created but role grant failed", "connection", session.ConnectionID, "name", name, "error", err)
			writeError(w, http.StatusBadGateway, fmt.Sprintf("user created but failed to grant roles: %v", err))
			return
		}
	}
	if allRoles || len(escapedRoles) > 0 {
		defaultRoleClause := "ALL"
		if !allRoles {
			defaultRoleClause = strings.Join(escapedRoles, ", ")
		}
		alterSQL := "ALTER USER " + safe.Identifier(name) + " DEFAULT ROLE " + defaultRoleClause
		if err := h.executeClickHouseSQL(r.Context(), creds, alterSQL); err != nil {
			slog.Error("ClickHouse user created but default role assignment failed", "connection", session.ConnectionID, "name", name, "error", err)
			writeError(w, http.StatusBadGateway, fmt.Sprintf("user created but failed to set default role: %v", err))
			return
		}
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.access.user.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(name),
	})

	h.triggerSyncAsync(*creds, governance.SyncAccess)
	writeJSON(w, http.StatusCreated, map[string]interface{}{"success": true, "name": name})
}

func (h *GovernanceHandler) DeleteChUser(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if name == session.ClickhouseUser {
		writeError(w, http.StatusBadRequest, "cannot delete current session user")
		return
	}
	// A login CH-UI runs unattended work with (a background account, an
	// MCP key, the SSO service account) breaks that work when dropped.
	force := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("force")))
	if force != "true" && force != "1" {
		if reason, ok := (&RBACHandler{DB: h.DB}).serviceAccounts(session.ConnectionID)[name]; ok {
			writeError(w, http.StatusConflict, fmt.Sprintf("User %s is used by CH-UI unattended (%s). Dropping it breaks that work; send force=true to drop it anyway.", name, reason))
			return
		}
	}

	creds, err := h.getCredentials(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}

	ifExists := true
	if raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("if_exists"))); raw == "false" || raw == "0" {
		ifExists = false
	}

	sql := "DROP USER "
	if ifExists {
		sql += "IF EXISTS "
	}
	sql += safe.Identifier(name)

	if err := h.executeClickHouseSQL(r.Context(), creds, sql); err != nil {
		slog.Error("Failed to delete ClickHouse user", "connection", session.ConnectionID, "name", name, "error", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.access.user.deleted",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(name),
	})

	h.triggerSyncAsync(*creds, governance.SyncAccess)
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (h *GovernanceHandler) ListChRoles(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	roles, err := h.Store.GetChRoles(connID)
	if err != nil {
		slog.Error("Failed to list CH roles", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list roles")
		return
	}
	if roles == nil {
		roles = []governance.ChRole{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"roles": roles})
}

func (h *GovernanceHandler) GetAccessMatrix(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	user := r.URL.Query().Get("user")
	var matrix []governance.AccessMatrixEntry
	var err error

	if user != "" {
		matrix, err = h.Store.GetAccessMatrixForUser(connID, user)
	} else {
		matrix, err = h.Store.GetAccessMatrix(connID)
	}
	if err != nil {
		slog.Error("Failed to get access matrix", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to get access matrix")
		return
	}
	if matrix == nil {
		matrix = []governance.AccessMatrixEntry{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"matrix": matrix})
}

func (h *GovernanceHandler) GetOverPermissions(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	days := queryIntBounded(r, "days", 30, 1, 3650)
	perms, err := h.Store.GetOverPermissionsWithDays(connID, days)
	if err != nil {
		slog.Error("Failed to get over-permissions", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to get over-permissions")
		return
	}
	if perms == nil {
		perms = []governance.OverPermission{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"over_permissions": perms})
}

// ── Policies ─────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) ListPolicies(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	policies, err := h.Store.GetPolicies(connID)
	if err != nil {
		slog.Error("Failed to list policies", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list policies")
		return
	}
	if policies == nil {
		policies = []governance.Policy{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"policies": policies})
}

func (h *GovernanceHandler) CreatePolicy(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	var body struct {
		Name            string `json:"name"`
		Description     string `json:"description"`
		ObjectType      string `json:"object_type"`
		ObjectDatabase  string `json:"object_database"`
		ObjectTable     string `json:"object_table"`
		ObjectColumn    string `json:"object_column"`
		RequiredRole    string `json:"required_role"`
		Severity        string `json:"severity"`
		EnforcementMode string `json:"enforcement_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "Policy name is required")
		return
	}
	if body.ObjectType != "database" && body.ObjectType != "table" && body.ObjectType != "column" {
		writeError(w, http.StatusBadRequest, "object_type must be database, table, or column")
		return
	}
	if body.Severity == "" {
		body.Severity = "warn"
	}
	enforcementMode, err := normalizePolicyEnforcementMode(body.EnforcementMode)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	id, err := h.Store.CreatePolicy(
		session.ConnectionID, body.Name, body.Description, body.ObjectType,
		body.ObjectDatabase, body.ObjectTable, body.ObjectColumn,
		body.RequiredRole, body.Severity, enforcementMode, middleware.Actor(session),
	)
	if err != nil {
		slog.Error("Failed to create policy", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create policy")
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.policy.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(body.Name),
	})

	policy, _ := h.Store.GetPolicyByID(id)
	writeJSON(w, http.StatusCreated, map[string]interface{}{"policy": policy})
}

func (h *GovernanceHandler) GetPolicy(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := chi.URLParam(r, "id")
	policy, err := h.Store.GetPolicyByID(id)
	if err != nil {
		slog.Error("Failed to get policy", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to get policy")
		return
	}
	if policy == nil || policy.ConnectionID != connID {
		writeError(w, http.StatusNotFound, "Policy not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"policy": policy})
}

func (h *GovernanceHandler) UpdatePolicy(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	id := chi.URLParam(r, "id")
	existing, err := h.Store.GetPolicyByID(id)
	if err != nil {
		slog.Error("Failed to load policy", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to load policy")
		return
	}
	if existing == nil || existing.ConnectionID != session.ConnectionID {
		writeError(w, http.StatusNotFound, "Policy not found")
		return
	}

	var body struct {
		Name            string `json:"name"`
		Description     string `json:"description"`
		RequiredRole    string `json:"required_role"`
		Severity        string `json:"severity"`
		EnforcementMode string `json:"enforcement_mode"`
		Enabled         *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	enforcementMode, err := normalizePolicyEnforcementMode(body.EnforcementMode)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}

	if err := h.Store.UpdatePolicy(id, body.Name, body.Description, body.RequiredRole, body.Severity, enforcementMode, enabled); err != nil {
		slog.Error("Failed to update policy", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to update policy")
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.policy.updated",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(id),
	})

	policy, _ := h.Store.GetPolicyByID(id)
	writeJSON(w, http.StatusOK, map[string]interface{}{"policy": policy})
}

func (h *GovernanceHandler) DeletePolicy(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	id := chi.URLParam(r, "id")
	existing, err := h.Store.GetPolicyByID(id)
	if err != nil {
		slog.Error("Failed to load policy", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to load policy")
		return
	}
	if existing == nil || existing.ConnectionID != session.ConnectionID {
		writeError(w, http.StatusNotFound, "Policy not found")
		return
	}
	if err := h.Store.DeletePolicy(id); err != nil {
		slog.Error("Failed to delete policy", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to delete policy")
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.policy.deleted",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(id),
	})

	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// ── Violations ───────────────────────────────────────────────────────────────

func (h *GovernanceHandler) ListViolations(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	limit := queryIntBounded(r, "limit", 50, 1, 500)
	policyID := r.URL.Query().Get("policy_id")

	violations, err := h.Store.GetViolations(connID, limit, policyID)
	if err != nil {
		slog.Error("Failed to list violations", "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list violations")
		return
	}
	if violations == nil {
		violations = []governance.PolicyViolation{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"violations": violations})
}

func (h *GovernanceHandler) CreateIncidentFromViolation(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	violationID := strings.TrimSpace(chi.URLParam(r, "id"))
	if violationID == "" {
		writeError(w, http.StatusBadRequest, "violation id is required")
		return
	}

	violation, err := h.Store.GetViolationByID(violationID)
	if err != nil {
		slog.Error("Failed to load violation", "id", violationID, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to load violation")
		return
	}
	if violation == nil || violation.ConnectionID != session.ConnectionID {
		writeError(w, http.StatusNotFound, "Violation not found")
		return
	}

	incidentID, created, err := h.Store.UpsertIncidentFromViolation(
		session.ConnectionID,
		violation.ID,
		violation.PolicyName,
		violation.User,
		normalizeIncidentSeverity(violation.Severity),
		violation.ViolationDetail,
	)
	if err != nil {
		slog.Error("Failed to upsert incident from violation", "violation", violation.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create incident")
		return
	}

	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.incident.from_violation",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(fmt.Sprintf("violation=%s incident=%s created=%t", violation.ID, incidentID, created)),
	})

	writeJSON(w, http.StatusCreated, map[string]interface{}{"incident_id": incidentID, "created": created, "success": true})
}

func (h *GovernanceHandler) ListIncidents(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	severity := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("severity")))
	limit := queryIntBounded(r, "limit", 100, 1, 1000)

	incidents, err := h.Store.ListIncidents(connID, status, severity, limit)
	if err != nil {
		slog.Error("Failed to list incidents", "connection", connID, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list incidents")
		return
	}
	if incidents == nil {
		incidents = []governance.Incident{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"incidents": incidents})
}

func (h *GovernanceHandler) GetIncident(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "incident id is required")
		return
	}
	incident, err := h.Store.GetIncidentByID(id)
	if err != nil {
		slog.Error("Failed to load incident", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to load incident")
		return
	}
	if incident == nil || incident.ConnectionID != connID {
		writeError(w, http.StatusNotFound, "Incident not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"incident": incident})
}

func (h *GovernanceHandler) CreateIncident(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}

	var body struct {
		SourceType string `json:"source_type"`
		SourceRef  string `json:"source_ref"`
		Title      string `json:"title"`
		Severity   string `json:"severity"`
		Status     string `json:"status"`
		Assignee   string `json:"assignee"`
		Details    string `json:"details"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	severity := normalizeIncidentSeverity(body.Severity)
	status := normalizeIncidentStatus(body.Status)
	sourceType := strings.TrimSpace(strings.ToLower(body.SourceType))
	if sourceType == "" {
		sourceType = "manual"
	}
	if sourceType != "manual" && sourceType != "violation" && sourceType != "over_permission" {
		writeError(w, http.StatusBadRequest, "source_type must be manual, violation, or over_permission")
		return
	}

	id, err := h.Store.CreateIncident(
		session.ConnectionID,
		sourceType,
		body.SourceRef,
		"",
		title,
		severity,
		status,
		body.Assignee,
		body.Details,
		middleware.Actor(session),
	)
	if err != nil {
		slog.Error("Failed to create incident", "connection", session.ConnectionID, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create incident")
		return
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.incident.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(id),
	})
	writeJSON(w, http.StatusCreated, map[string]interface{}{"id": id, "success": true})
}

func (h *GovernanceHandler) UpdateIncident(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "incident id is required")
		return
	}
	existing, err := h.Store.GetIncidentByID(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load incident")
		return
	}
	if existing == nil || existing.ConnectionID != session.ConnectionID {
		writeError(w, http.StatusNotFound, "Incident not found")
		return
	}

	var body struct {
		Title          *string `json:"title"`
		Severity       *string `json:"severity"`
		Status         *string `json:"status"`
		Assignee       *string `json:"assignee"`
		Details        *string `json:"details"`
		ResolutionNote *string `json:"resolution_note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	title := existing.Title
	if body.Title != nil {
		title = strings.TrimSpace(*body.Title)
	}
	if title == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}

	severity := existing.Severity
	if body.Severity != nil {
		severity = normalizeIncidentSeverity(*body.Severity)
	}

	status := existing.Status
	if body.Status != nil {
		status = normalizeIncidentStatus(*body.Status)
	}

	assignee := derefString(existing.Assignee)
	if body.Assignee != nil {
		assignee = strings.TrimSpace(*body.Assignee)
	}
	details := derefString(existing.Details)
	if body.Details != nil {
		details = strings.TrimSpace(*body.Details)
	}
	resolution := derefString(existing.ResolutionNote)
	if body.ResolutionNote != nil {
		resolution = strings.TrimSpace(*body.ResolutionNote)
	}

	if err := h.Store.UpdateIncident(id, title, severity, status, assignee, details, resolution); err != nil {
		slog.Error("Failed to update incident", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to update incident")
		return
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.incident.updated",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(id),
	})
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

func (h *GovernanceHandler) ListIncidentComments(w http.ResponseWriter, r *http.Request) {
	connID := h.connectionID(r)
	if connID == "" {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "incident id is required")
		return
	}
	incident, err := h.Store.GetIncidentByID(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load incident")
		return
	}
	if incident == nil || incident.ConnectionID != connID {
		writeError(w, http.StatusNotFound, "Incident not found")
		return
	}
	comments, err := h.Store.ListIncidentComments(id, 500)
	if err != nil {
		slog.Error("Failed to list incident comments", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to list incident comments")
		return
	}
	if comments == nil {
		comments = []governance.IncidentComment{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"comments": comments})
}

func (h *GovernanceHandler) CreateIncidentComment(w http.ResponseWriter, r *http.Request) {
	session := middleware.GetSession(r)
	if session == nil {
		writeError(w, http.StatusUnauthorized, "Not authenticated")
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "incident id is required")
		return
	}
	incident, err := h.Store.GetIncidentByID(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to load incident")
		return
	}
	if incident == nil || incident.ConnectionID != session.ConnectionID {
		writeError(w, http.StatusNotFound, "Incident not found")
		return
	}
	var body struct {
		CommentText string `json:"comment_text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	comment := strings.TrimSpace(body.CommentText)
	if comment == "" {
		writeError(w, http.StatusBadRequest, "comment_text is required")
		return
	}
	if len(comment) > 4000 {
		writeError(w, http.StatusBadRequest, "comment_text must be <= 4000 characters")
		return
	}
	commentID, err := h.Store.CreateIncidentComment(id, comment, middleware.Actor(session))
	if err != nil {
		slog.Error("Failed to create incident comment", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "Failed to create incident comment")
		return
	}
	h.DB.CreateAuditLog(database.AuditLogParams{
		Action:         "governance.incident.comment.created",
		Username:       strPtr(middleware.Actor(session)),
		ClickhouseUser: &session.ClickhouseUser,
		ConnectionID:   strPtr(session.ConnectionID),
		Details:        strPtr(id),
	})
	writeJSON(w, http.StatusCreated, map[string]interface{}{"id": commentID, "success": true})
}

func normalizeIncidentSeverity(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "info", "warn", "error", "critical":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "warn"
	}
}

func normalizePolicyEnforcementMode(v string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(v))
	switch mode {
	case "", "warn":
		return "warn", nil
	case "block":
		return "block", nil
	default:
		return "", fmt.Errorf("enforcement_mode must be warn or block")
	}
}

func normalizeIncidentStatus(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "open", "triaged", "in_progress", "resolved", "dismissed":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return "open"
	}
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
