package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
)

// schemaVersion is the current database schema version. Bump it (date-based)
// whenever schema-affecting migrations are added below. It is recorded in the
// settings table after a successful migration run for upgrade observability.
const schemaVersion = "2026.11.01"

func (db *DB) runMigrations() error {
	var prev string
	_ = db.conn.QueryRow("SELECT value FROM settings WHERE key = 'schema_version'").Scan(&prev)
	if prev != "" && prev != schemaVersion {
		slog.Info("Running database migrations...", "from", prev, "to", schemaVersion)
	} else {
		slog.Info("Running database migrations...", "schema_version", schemaVersion)
	}

	stmts := []string{
		// Explicit credentials for each unattended worker. Missing rows retain
		// the session-based behavior of existing installations.
		`CREATE TABLE IF NOT EXISTS background_credentials (
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			worker TEXT NOT NULL,
			mode TEXT NOT NULL CHECK (mode IN ('service_account', 'disabled')),
			username TEXT NOT NULL DEFAULT '',
			encrypted_password TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (connection_id, worker)
		)`,
		// Installation settings (key-value store)
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,

		// Connections (replaces tunnel_connections, no org_id)
		`CREATE TABLE IF NOT EXISTS connections (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			tunnel_token TEXT UNIQUE NOT NULL,
			is_embedded INTEGER DEFAULT 0,
			type TEXT NOT NULL DEFAULT 'tunnel',
			clickhouse_url TEXT,
			status TEXT DEFAULT 'disconnected',
			last_seen_at TEXT,
			host_info TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_conn_token ON connections(tunnel_token)`,

		// Sessions (no org_id)
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			clickhouse_user TEXT NOT NULL,
			encrypted_password TEXT NOT NULL,
			token TEXT UNIQUE NOT NULL,
			expires_at TEXT NOT NULL,
			user_role TEXT DEFAULT 'viewer',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_session_token ON sessions(token)`,
		`CREATE INDEX IF NOT EXISTS idx_session_conn ON sessions(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_session_expires ON sessions(expires_at)`,

		// Rate limits
		`CREATE TABLE IF NOT EXISTS rate_limits (
			identifier TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			attempts INTEGER NOT NULL DEFAULT 0,
			first_attempt_at TEXT NOT NULL,
			locked_until TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_rate_limit_type ON rate_limits(type)`,
		`CREATE INDEX IF NOT EXISTS idx_rate_limit_locked ON rate_limits(locked_until)`,

		// User role overrides, scoped per connection (see migrateUserRolesV2)
		userRolesV2Table,

		// Saved queries (was in ClickHouse, now SQLite)
		`CREATE TABLE IF NOT EXISTS saved_queries (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			description TEXT,
			query TEXT NOT NULL,
			parameters TEXT,
			connection_id TEXT REFERENCES connections(id) ON DELETE SET NULL,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,

		// Dashboards (was in ClickHouse, now SQLite)
		`CREATE TABLE IF NOT EXISTS dashboards (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			description TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,

		// Dashboard panels
		`CREATE TABLE IF NOT EXISTS panels (
			id TEXT PRIMARY KEY,
			dashboard_id TEXT NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			panel_type TEXT NOT NULL DEFAULT 'table',
			query TEXT NOT NULL,
			connection_id TEXT REFERENCES connections(id) ON DELETE SET NULL,
			config TEXT DEFAULT '{}',
			layout_x INTEGER DEFAULT 0,
			layout_y INTEGER DEFAULT 0,
			layout_w INTEGER DEFAULT 6,
			layout_h INTEGER DEFAULT 4,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_panel_dashboard ON panels(dashboard_id)`,

		// Dashboard sharing
		`CREATE TABLE IF NOT EXISTS dashboard_shares (
			id TEXT PRIMARY KEY,
			dashboard_id TEXT NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
			token TEXT UNIQUE NOT NULL,
			access_level TEXT NOT NULL DEFAULT 'viewer',
			visibility TEXT NOT NULL DEFAULT 'public',
			allowed_emails TEXT DEFAULT '[]',
			connection_id TEXT NOT NULL,
			clickhouse_user TEXT NOT NULL,
			encrypted_password TEXT NOT NULL,
			expires_at TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_dashboard_share_token ON dashboard_shares(token)`,
		`CREATE INDEX IF NOT EXISTS idx_dashboard_share_dashboard ON dashboard_shares(dashboard_id)`,

		// Magic-link invites for private dashboard shares
		`CREATE TABLE IF NOT EXISTS dashboard_share_invites (
			id TEXT PRIMARY KEY,
			share_id TEXT NOT NULL REFERENCES dashboard_shares(id) ON DELETE CASCADE,
			email TEXT NOT NULL,
			token TEXT UNIQUE NOT NULL,
			expires_at TEXT NOT NULL,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_share_invite_token ON dashboard_share_invites(token)`,
		`CREATE INDEX IF NOT EXISTS idx_share_invite_share ON dashboard_share_invites(share_id)`,

		// Schedules (was in ClickHouse, now SQLite)
		`CREATE TABLE IF NOT EXISTS schedules (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			saved_query_id TEXT REFERENCES saved_queries(id) ON DELETE CASCADE,
			connection_id TEXT REFERENCES connections(id) ON DELETE SET NULL,
			cron TEXT NOT NULL,
			timezone TEXT DEFAULT 'UTC',
			enabled INTEGER DEFAULT 1,
			timeout_ms INTEGER DEFAULT 60000,
			last_run_at TEXT,
			next_run_at TEXT,
			last_status TEXT,
			last_error TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,

		// Schedule runs
		`CREATE TABLE IF NOT EXISTS schedule_runs (
			id TEXT PRIMARY KEY,
			schedule_id TEXT NOT NULL REFERENCES schedules(id) ON DELETE CASCADE,
			started_at TEXT NOT NULL,
			finished_at TEXT,
			status TEXT NOT NULL,
			rows_affected INTEGER DEFAULT 0,
			elapsed_ms INTEGER DEFAULT 0,
			error TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sched_run_schedule ON schedule_runs(schedule_id)`,

		// Audit logs (was stub, now real)
		`CREATE TABLE IF NOT EXISTS audit_logs (
			id TEXT PRIMARY KEY,
			action TEXT NOT NULL,
			username TEXT,
			connection_id TEXT,
			details TEXT,
			ip_address TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_created ON audit_logs(created_at)`,

		// Per-user query execution history (full SQL + metrics, pruned per user)
		`CREATE TABLE IF NOT EXISTS query_history (
			id TEXT PRIMARY KEY,
			connection_id TEXT,
			clickhouse_user TEXT NOT NULL,
			query_text TEXT NOT NULL,
			status TEXT NOT NULL,
			error_message TEXT,
			elapsed_ms INTEGER,
			rows_returned INTEGER,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_qh_user_time ON query_history(clickhouse_user, connection_id, created_at DESC)`,

		// Brain providers (admin-managed)
		`CREATE TABLE IF NOT EXISTS brain_providers (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			kind TEXT NOT NULL,
			base_url TEXT,
			encrypted_api_key TEXT,
			is_active INTEGER DEFAULT 1,
			is_default INTEGER DEFAULT 0,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_provider_active ON brain_providers(is_active)`,

		// Brain models by provider
		`CREATE TABLE IF NOT EXISTS brain_models (
			id TEXT PRIMARY KEY,
			provider_id TEXT NOT NULL REFERENCES brain_providers(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			display_name TEXT,
			is_active INTEGER DEFAULT 1,
			is_default INTEGER DEFAULT 0,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(provider_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_model_provider ON brain_models(provider_id)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_model_active ON brain_models(is_active)`,

		// Brain chats
		`CREATE TABLE IF NOT EXISTS brain_chats (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			username TEXT NOT NULL,
			title TEXT NOT NULL,
			provider_id TEXT REFERENCES brain_providers(id) ON DELETE SET NULL,
			model_id TEXT REFERENCES brain_models(id) ON DELETE SET NULL,
			archived INTEGER DEFAULT 0,
			last_message_at TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_chat_user ON brain_chats(username, connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_chat_lastmsg ON brain_chats(last_message_at)`,

		// Brain messages
		`CREATE TABLE IF NOT EXISTS brain_messages (
			id TEXT PRIMARY KEY,
			chat_id TEXT NOT NULL REFERENCES brain_chats(id) ON DELETE CASCADE,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'complete',
			error TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_msg_chat ON brain_messages(chat_id, created_at)`,

		// Brain artifacts
		`CREATE TABLE IF NOT EXISTS brain_artifacts (
			id TEXT PRIMARY KEY,
			chat_id TEXT NOT NULL REFERENCES brain_chats(id) ON DELETE CASCADE,
			message_id TEXT REFERENCES brain_messages(id) ON DELETE SET NULL,
			artifact_type TEXT NOT NULL,
			title TEXT NOT NULL,
			content TEXT NOT NULL,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_artifact_chat ON brain_artifacts(chat_id, created_at)`,

		// Brain tool call traces
		`CREATE TABLE IF NOT EXISTS brain_tool_calls (
			id TEXT PRIMARY KEY,
			chat_id TEXT NOT NULL REFERENCES brain_chats(id) ON DELETE CASCADE,
			message_id TEXT NOT NULL REFERENCES brain_messages(id) ON DELETE CASCADE,
			tool_name TEXT NOT NULL,
			input_json TEXT NOT NULL,
			output_json TEXT NOT NULL,
			status TEXT NOT NULL,
			error TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_tool_chat ON brain_tool_calls(chat_id, created_at)`,

		// Brain skills (admin-managed system prompts)
		`CREATE TABLE IF NOT EXISTS brain_skills (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			content TEXT NOT NULL,
			is_active INTEGER DEFAULT 1,
			is_default INTEGER DEFAULT 0,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_skill_active ON brain_skills(is_active)`,

		// Brain approval queue (Pro feature — agentic tool approval)
		`CREATE TABLE IF NOT EXISTS brain_approvals (
			id TEXT PRIMARY KEY,
			chat_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			tool_call_id TEXT NOT NULL,
			tool_name TEXT NOT NULL,
			args_json TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'pending',
			requested_by TEXT,
			decided_by TEXT,
			decided_at TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_approvals_chat ON brain_approvals(chat_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_brain_approvals_status ON brain_approvals(status, created_at)`,

		// ══════════════════════════════════════════════════════════════
		// Governance tables (Pro feature)
		// ══════════════════════════════════════════════════════════════

		// Governance sync state (watermark tracking per connection)
		`CREATE TABLE IF NOT EXISTS gov_sync_state (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			sync_type TEXT NOT NULL,
			last_synced_at TEXT,
			watermark TEXT,
			status TEXT DEFAULT 'idle',
			last_error TEXT,
			row_count INTEGER DEFAULT 0,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id, sync_type)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_sync_conn ON gov_sync_state(connection_id)`,

		// Governance databases
		`CREATE TABLE IF NOT EXISTS gov_databases (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			engine TEXT,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL,
			is_deleted INTEGER DEFAULT 0,
			UNIQUE(connection_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_db_conn ON gov_databases(connection_id)`,

		// Governance tables
		`CREATE TABLE IF NOT EXISTS gov_tables (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			database_name TEXT NOT NULL,
			table_name TEXT NOT NULL,
			engine TEXT,
			table_uuid TEXT,
			total_rows INTEGER DEFAULT 0,
			total_bytes INTEGER DEFAULT 0,
			partition_count INTEGER DEFAULT 0,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL,
			is_deleted INTEGER DEFAULT 0,
			UNIQUE(connection_id, database_name, table_name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_tbl_conn ON gov_tables(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_tbl_db ON gov_tables(connection_id, database_name)`,

		// Governance columns
		`CREATE TABLE IF NOT EXISTS gov_columns (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			database_name TEXT NOT NULL,
			table_name TEXT NOT NULL,
			column_name TEXT NOT NULL,
			column_type TEXT NOT NULL,
			column_position INTEGER DEFAULT 0,
			default_kind TEXT,
			default_expression TEXT,
			comment TEXT,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL,
			is_deleted INTEGER DEFAULT 0,
			UNIQUE(connection_id, database_name, table_name, column_name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_col_conn ON gov_columns(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_col_tbl ON gov_columns(connection_id, database_name, table_name)`,

		// Governance schema changes
		`CREATE TABLE IF NOT EXISTS gov_schema_changes (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			change_type TEXT NOT NULL,
			database_name TEXT NOT NULL,
			table_name TEXT,
			column_name TEXT,
			old_value TEXT,
			new_value TEXT,
			detected_at TEXT NOT NULL,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_schema_conn ON gov_schema_changes(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_schema_time ON gov_schema_changes(connection_id, detected_at)`,

		// Governance query log
		`CREATE TABLE IF NOT EXISTS gov_query_log (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			query_id TEXT NOT NULL,
			ch_user TEXT NOT NULL,
			query_text TEXT NOT NULL,
			normalized_hash TEXT,
			query_kind TEXT,
			event_time TEXT NOT NULL,
			duration_ms INTEGER DEFAULT 0,
			read_rows INTEGER DEFAULT 0,
			read_bytes INTEGER DEFAULT 0,
			result_rows INTEGER DEFAULT 0,
			written_rows INTEGER DEFAULT 0,
			written_bytes INTEGER DEFAULT 0,
			memory_usage INTEGER DEFAULT 0,
			tables_used TEXT,
			is_error INTEGER DEFAULT 0,
			error_message TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id, query_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_qlog_conn ON gov_query_log(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_qlog_time ON gov_query_log(connection_id, event_time)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_qlog_user ON gov_query_log(connection_id, ch_user)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_qlog_hash ON gov_query_log(connection_id, normalized_hash)`,

		// Governance sensitivity tags
		`CREATE TABLE IF NOT EXISTS gov_tags (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			object_type TEXT NOT NULL,
			database_name TEXT NOT NULL,
			table_name TEXT NOT NULL,
			column_name TEXT NOT NULL DEFAULT '',
			tag TEXT NOT NULL,
			tagged_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id, object_type, database_name, table_name, column_name, tag)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_tag_conn ON gov_tags(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_tag_obj ON gov_tags(connection_id, database_name, table_name)`,

		// Governance ClickHouse users
		`CREATE TABLE IF NOT EXISTS gov_ch_users (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			auth_type TEXT,
			host_ip TEXT,
			default_roles TEXT,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL,
			UNIQUE(connection_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_chuser_conn ON gov_ch_users(connection_id)`,

		// Governance ClickHouse roles
		`CREATE TABLE IF NOT EXISTS gov_ch_roles (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL,
			UNIQUE(connection_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_chrole_conn ON gov_ch_roles(connection_id)`,

		// Governance role grants
		`CREATE TABLE IF NOT EXISTS gov_role_grants (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			user_name TEXT NOT NULL,
			granted_role_name TEXT NOT NULL,
			is_default INTEGER DEFAULT 0,
			with_admin_option INTEGER DEFAULT 0,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL,
			UNIQUE(connection_id, user_name, granted_role_name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_rolegrant_conn ON gov_role_grants(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_rolegrant_user ON gov_role_grants(connection_id, user_name)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_rolegrant_role ON gov_role_grants(connection_id, granted_role_name)`,

		// Governance grants
		`CREATE TABLE IF NOT EXISTS gov_grants (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			user_name TEXT,
			role_name TEXT,
			access_type TEXT NOT NULL,
			grant_database TEXT,
			grant_table TEXT,
			grant_column TEXT,
			is_partial_revoke INTEGER DEFAULT 0,
			grant_option INTEGER DEFAULT 0,
			first_seen TEXT NOT NULL,
			last_updated TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_grant_conn ON gov_grants(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_grant_user ON gov_grants(connection_id, user_name)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_grant_role ON gov_grants(connection_id, role_name)`,

		// Governance access matrix (materialized)
		`CREATE TABLE IF NOT EXISTS gov_access_matrix (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			user_name TEXT NOT NULL,
			role_name TEXT,
			database_name TEXT,
			table_name TEXT,
			privilege TEXT NOT NULL,
			is_direct_grant INTEGER DEFAULT 0,
			last_query_time TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_matrix_conn ON gov_access_matrix(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_matrix_user ON gov_access_matrix(connection_id, user_name)`,

		// Governance policies
		`CREATE TABLE IF NOT EXISTS gov_policies (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			description TEXT,
			object_type TEXT NOT NULL,
			object_database TEXT,
			object_table TEXT,
			object_column TEXT,
			required_role TEXT,
			severity TEXT DEFAULT 'warn',
			enforcement_mode TEXT NOT NULL DEFAULT 'warn',
			enabled INTEGER DEFAULT 1,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_policy_conn ON gov_policies(connection_id)`,

		// Governance policy violations
		`CREATE TABLE IF NOT EXISTS gov_policy_violations (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			policy_id TEXT NOT NULL REFERENCES gov_policies(id) ON DELETE CASCADE,
			query_log_id TEXT,
			ch_user TEXT NOT NULL,
			violation_detail TEXT,
			severity TEXT NOT NULL,
			detection_phase TEXT NOT NULL DEFAULT 'post_exec',
			request_endpoint TEXT,
			detected_at TEXT NOT NULL,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_violation_conn ON gov_policy_violations(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_violation_policy ON gov_policy_violations(policy_id)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_violation_time ON gov_policy_violations(connection_id, detected_at)`,

		// Governance object notes/comments (table/column level)
		`CREATE TABLE IF NOT EXISTS gov_object_comments (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			object_type TEXT NOT NULL,
			database_name TEXT NOT NULL,
			table_name TEXT NOT NULL,
			column_name TEXT NOT NULL DEFAULT '',
			comment_text TEXT NOT NULL,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_comment_obj ON gov_object_comments(connection_id, object_type, database_name, table_name, column_name, created_at)`,

		// Governance incidents (Collibra-style workflow, simplified)
		`CREATE TABLE IF NOT EXISTS gov_incidents (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			source_type TEXT NOT NULL DEFAULT 'manual',
			source_ref TEXT,
			dedupe_key TEXT,
			title TEXT NOT NULL,
			severity TEXT NOT NULL DEFAULT 'warn',
			status TEXT NOT NULL DEFAULT 'open',
			assignee TEXT,
			details TEXT,
			resolution_note TEXT,
			occurrence_count INTEGER NOT NULL DEFAULT 1,
			first_seen_at TEXT NOT NULL,
			last_seen_at TEXT NOT NULL,
			resolved_at TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_incident_conn_status ON gov_incidents(connection_id, status, severity, last_seen_at)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_incident_source ON gov_incidents(connection_id, source_type, source_ref)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_incident_dedupe ON gov_incidents(connection_id, dedupe_key, status)`,

		`CREATE TABLE IF NOT EXISTS gov_incident_comments (
			id TEXT PRIMARY KEY,
			incident_id TEXT NOT NULL REFERENCES gov_incidents(id) ON DELETE CASCADE,
			comment_text TEXT NOT NULL,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_gov_incident_comment_incident ON gov_incident_comments(incident_id, created_at)`,

		// Alerting channels (SMTP, webhook)
		`CREATE TABLE IF NOT EXISTS alert_channels (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			channel_type TEXT NOT NULL,
			config_encrypted TEXT NOT NULL,
			is_active INTEGER DEFAULT 1,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_channel_active ON alert_channels(is_active)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_alert_channel_name_unique ON alert_channels(name)`,

		// Alert rules
		`CREATE TABLE IF NOT EXISTS alert_rules (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			event_type TEXT NOT NULL,
			severity_min TEXT NOT NULL DEFAULT 'warn',
			enabled INTEGER DEFAULT 1,
			cooldown_seconds INTEGER DEFAULT 300,
			max_attempts INTEGER DEFAULT 5,
			subject_template TEXT,
			body_template TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_rule_enabled ON alert_rules(enabled)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_rule_event ON alert_rules(event_type, enabled)`,

		// Rule channels bind rules directly to channels and recipients
		`CREATE TABLE IF NOT EXISTS alert_rule_channels (
			id TEXT PRIMARY KEY,
			rule_id TEXT NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
			channel_id TEXT NOT NULL REFERENCES alert_channels(id) ON DELETE CASCADE,
			recipients_json TEXT NOT NULL,
			is_active INTEGER DEFAULT 1,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(rule_id, channel_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_rule_channel_rule ON alert_rule_channels(rule_id)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_rule_channel_channel ON alert_rule_channels(channel_id)`,

		// Alert events emitted by governance/scheduler/other subsystems
		`CREATE TABLE IF NOT EXISTS alert_events (
			id TEXT PRIMARY KEY,
			connection_id TEXT,
			event_type TEXT NOT NULL,
			severity TEXT NOT NULL,
			title TEXT NOT NULL,
			message TEXT NOT NULL,
			payload_json TEXT,
			fingerprint TEXT,
			source_ref TEXT,
			status TEXT NOT NULL DEFAULT 'new',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			processed_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_event_status ON alert_events(status, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_event_type ON alert_events(event_type, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_event_fingerprint ON alert_events(fingerprint, created_at)`,

		// Dispatch jobs generated from events and rule→channel bindings.
		// Recipients are snapshotted onto the job at creation time.
		`CREATE TABLE IF NOT EXISTS alert_dispatch_jobs (
			id TEXT PRIMARY KEY,
			event_id TEXT NOT NULL REFERENCES alert_events(id) ON DELETE CASCADE,
			rule_id TEXT NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
			channel_id TEXT NOT NULL REFERENCES alert_channels(id) ON DELETE CASCADE,
			recipients_json TEXT NOT NULL DEFAULT '[]',
			status TEXT NOT NULL DEFAULT 'queued',
			attempt_count INTEGER DEFAULT 0,
			max_attempts INTEGER DEFAULT 5,
			next_attempt_at TEXT NOT NULL,
			last_error TEXT,
			provider_message_id TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			sent_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_job_due ON alert_dispatch_jobs(status, next_attempt_at)`,
		`CREATE INDEX IF NOT EXISTS idx_alert_job_event ON alert_dispatch_jobs(event_id)`,

		// ══════════════════════════════════════════════════════════════
		// Pipeline tables (data ingestion pipelines)
		// ══════════════════════════════════════════════════════════════

		// Pipeline definitions
		`CREATE TABLE IF NOT EXISTS pipelines (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			description TEXT,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			status TEXT NOT NULL DEFAULT 'draft',
			config TEXT NOT NULL DEFAULT '{}',
			created_by TEXT,
			last_started_at TEXT,
			last_stopped_at TEXT,
			last_error TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_conn ON pipelines(connection_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_status ON pipelines(status)`,

		// Pipeline graph nodes (sources and sinks)
		`CREATE TABLE IF NOT EXISTS pipeline_nodes (
			id TEXT PRIMARY KEY,
			pipeline_id TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
			node_type TEXT NOT NULL,
			label TEXT NOT NULL,
			position_x REAL NOT NULL DEFAULT 0,
			position_y REAL NOT NULL DEFAULT 0,
			config_encrypted TEXT NOT NULL DEFAULT '{}',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_node_pipeline ON pipeline_nodes(pipeline_id)`,

		// Pipeline graph edges (connections between nodes)
		`CREATE TABLE IF NOT EXISTS pipeline_edges (
			id TEXT PRIMARY KEY,
			pipeline_id TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
			source_node_id TEXT NOT NULL REFERENCES pipeline_nodes(id) ON DELETE CASCADE,
			target_node_id TEXT NOT NULL REFERENCES pipeline_nodes(id) ON DELETE CASCADE,
			source_handle TEXT,
			target_handle TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(pipeline_id, source_node_id, target_node_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_edge_pipeline ON pipeline_edges(pipeline_id)`,

		// Pipeline execution runs
		`CREATE TABLE IF NOT EXISTS pipeline_runs (
			id TEXT PRIMARY KEY,
			pipeline_id TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
			status TEXT NOT NULL DEFAULT 'running',
			started_at TEXT NOT NULL,
			finished_at TEXT,
			rows_ingested INTEGER DEFAULT 0,
			bytes_ingested INTEGER DEFAULT 0,
			errors_count INTEGER DEFAULT 0,
			last_error TEXT,
			metrics_json TEXT DEFAULT '{}',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_run_pipeline ON pipeline_runs(pipeline_id)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_run_started ON pipeline_runs(pipeline_id, started_at)`,

		// Pipeline run logs
		`CREATE TABLE IF NOT EXISTS pipeline_run_logs (
			id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL REFERENCES pipeline_runs(id) ON DELETE CASCADE,
			level TEXT NOT NULL DEFAULT 'info',
			message TEXT NOT NULL,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pipeline_run_log_run ON pipeline_run_logs(run_id, created_at)`,

		// ── Models (dbt-like SQL transformations) ─────────────────────────
		`CREATE TABLE IF NOT EXISTS models (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			description TEXT DEFAULT '',
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			target_database TEXT NOT NULL DEFAULT 'default',
			materialization TEXT NOT NULL DEFAULT 'view',
			sql_body TEXT NOT NULL DEFAULT '',
			table_engine TEXT NOT NULL DEFAULT 'MergeTree',
			order_by TEXT NOT NULL DEFAULT 'tuple()',
			status TEXT NOT NULL DEFAULT 'draft',
			last_error TEXT,
			last_run_at TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_model_conn ON models(connection_id)`,

		`CREATE TABLE IF NOT EXISTS model_runs (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			status TEXT NOT NULL DEFAULT 'running',
			total_models INTEGER NOT NULL DEFAULT 0,
			succeeded INTEGER NOT NULL DEFAULT 0,
			failed INTEGER NOT NULL DEFAULT 0,
			skipped INTEGER NOT NULL DEFAULT 0,
			started_at TEXT NOT NULL,
			finished_at TEXT,
			triggered_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_model_run_conn ON model_runs(connection_id, started_at)`,

		`CREATE TABLE IF NOT EXISTS model_run_results (
			id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL REFERENCES model_runs(id) ON DELETE CASCADE,
			model_id TEXT NOT NULL REFERENCES models(id) ON DELETE CASCADE,
			model_name TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			resolved_sql TEXT,
			elapsed_ms INTEGER DEFAULT 0,
			error TEXT,
			started_at TEXT,
			finished_at TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_model_result_run ON model_run_results(run_id)`,

		`CREATE TABLE IF NOT EXISTS model_schedules (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			anchor_model_id TEXT REFERENCES models(id) ON DELETE CASCADE,
			cron TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			last_run_at TEXT,
			next_run_at TEXT,
			last_status TEXT,
			last_error TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id, anchor_model_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_model_sched_conn ON model_schedules(connection_id)`,

		// ── Telemetry config ─────────────────────────────────────────────
		`CREATE TABLE IF NOT EXISTS telemetry_config (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			config_json TEXT NOT NULL DEFAULT '{}',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id)
		)`,
		// ── Cost Center config (Pro) ─────────────────────────────────────
		`CREATE TABLE IF NOT EXISTS costs_config (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			config_json TEXT NOT NULL DEFAULT '{}',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id)
		)`,
		// ── MCP server keys ──────────────────────────────────────────────
		`CREATE TABLE IF NOT EXISTS mcp_keys (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			key_hash TEXT NOT NULL UNIQUE,
			key_prefix TEXT NOT NULL,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			ch_user TEXT NOT NULL,
			ch_password_enc TEXT NOT NULL,
			scopes TEXT NOT NULL DEFAULT 'read',
			allowed_databases TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT '',
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			last_used_at TEXT,
			revoked_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_keys_hash ON mcp_keys(key_hash)`,
		// ── OAuth 2.1 authorization server for the MCP endpoint ─────────
		`CREATE TABLE IF NOT EXISTS oauth_clients (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			redirect_uris TEXT NOT NULL,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS oauth_requests (
			id TEXT PRIMARY KEY,
			client_id TEXT NOT NULL,
			client_name TEXT NOT NULL,
			redirect_uri TEXT NOT NULL,
			scope TEXT NOT NULL,
			state TEXT NOT NULL,
			code_challenge TEXT NOT NULL,
			expires_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS oauth_codes (
			code_hash TEXT PRIMARY KEY,
			client_id TEXT NOT NULL,
			client_name TEXT NOT NULL,
			redirect_uri TEXT NOT NULL,
			scope TEXT NOT NULL,
			code_challenge TEXT NOT NULL,
			connection_id TEXT NOT NULL,
			ch_user TEXT NOT NULL,
			ch_password_enc TEXT NOT NULL,
			subject TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			used_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS oauth_refresh_tokens (
			token_hash TEXT PRIMARY KEY,
			key_id TEXT NOT NULL REFERENCES mcp_keys(id) ON DELETE CASCADE,
			client_id TEXT NOT NULL,
			scope TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			revoked_at TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS github_sync_logs (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'running',
			models_created INTEGER DEFAULT 0,
			models_updated INTEGER DEFAULT 0,
			models_deleted INTEGER DEFAULT 0,
			models_unchanged INTEGER DEFAULT 0,
			error TEXT,
			triggered_by TEXT,
			started_at TEXT NOT NULL,
			finished_at TEXT,
			commit_sha TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_github_sync_conn ON github_sync_logs(connection_id, started_at)`,

		// Cluster Health (Pro) — per-connection monitoring settings.
		`CREATE TABLE IF NOT EXISTS ch_health_settings (
			connection_id TEXT PRIMARY KEY REFERENCES connections(id) ON DELETE CASCADE,
			enabled INTEGER NOT NULL DEFAULT 1,
			retention_days INTEGER NOT NULL DEFAULT 7,
			poll_interval_seconds INTEGER NOT NULL DEFAULT 60,
			long_query_threshold_seconds INTEGER NOT NULL DEFAULT 30,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,

		// Cluster Health (Pro) — lightweight per-node time-series samples.
		// Only compact numeric aggregates are stored; detailed drill-down lists
		// are fetched live. Pruned on a configurable TTL (default 7 days).
		`CREATE TABLE IF NOT EXISTS ch_health_samples (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			cluster TEXT NOT NULL DEFAULT '',
			node TEXT NOT NULL DEFAULT '',
			captured_at TEXT NOT NULL,
			replication_max_delay REAL NOT NULL DEFAULT 0,
			replication_queue_total INTEGER NOT NULL DEFAULT 0,
			replicas_readonly INTEGER NOT NULL DEFAULT 0,
			merges_running INTEGER NOT NULL DEFAULT 0,
			mutations_pending INTEGER NOT NULL DEFAULT 0,
			parts_max_active INTEGER NOT NULL DEFAULT 0,
			parts_pressure_pct REAL NOT NULL DEFAULT 0,
			long_queries INTEGER NOT NULL DEFAULT 0
		)`,

		// Dashboard folders (nested) and per-user stars, Grafana style.
		`CREATE TABLE IF NOT EXISTS dashboard_folders (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			parent_id TEXT REFERENCES dashboard_folders(id) ON DELETE CASCADE,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_dashboard_folders_parent_name
			ON dashboard_folders(COALESCE(parent_id, ''), name)`,
		// Telemetry sources: which ClickHouse tables hold OTel logs, traces
		// and metrics on a connection, with their column mappings.
		`CREATE TABLE IF NOT EXISTS telemetry_sources (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			kind TEXT NOT NULL,
			name TEXT NOT NULL,
			database_name TEXT NOT NULL,
			table_name TEXT NOT NULL DEFAULT '',
			config_json TEXT NOT NULL DEFAULT '{}',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_telemetry_sources_conn ON telemetry_sources(connection_id, kind)`,
		`CREATE TABLE IF NOT EXISTS telemetry_saved_searches (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			kind TEXT NOT NULL,
			name TEXT NOT NULL,
			query TEXT NOT NULL DEFAULT '',
			range_preset TEXT NOT NULL DEFAULT '1h',
			source_id TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_telemetry_saved_conn ON telemetry_saved_searches(connection_id, kind)`,
		`CREATE TABLE IF NOT EXISTS telemetry_monitors (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			kind TEXT NOT NULL,
			source_id TEXT NOT NULL,
			query TEXT NOT NULL DEFAULT '',
			window_seconds INTEGER NOT NULL DEFAULT 300,
			interval_seconds INTEGER NOT NULL DEFAULT 60,
			comparator TEXT NOT NULL DEFAULT 'gt',
			threshold REAL NOT NULL DEFAULT 0,
			severity TEXT NOT NULL DEFAULT 'warn',
			enabled INTEGER NOT NULL DEFAULT 1,
			last_run_at TEXT,
			last_value REAL,
			last_state TEXT NOT NULL DEFAULT 'ok',
			last_error TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_telemetry_monitors_conn ON telemetry_monitors(connection_id, enabled)`,
		`CREATE TABLE IF NOT EXISTS dashboard_stars (
			dashboard_id TEXT NOT NULL REFERENCES dashboards(id) ON DELETE CASCADE,
			username TEXT NOT NULL,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (dashboard_id, username)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ch_health_samples_conn_time ON ch_health_samples(connection_id, captured_at)`,
	}

	stmts = append(stmts, OperationsReportSchema...)
	stmts = append(stmts, PerformanceSchema...)
	stmts = append(stmts, IncidentTimelineSchema...)
	for _, stmt := range stmts {
		if _, err := db.conn.Exec(stmt); err != nil {
			return err
		}
	}

	// Migrate model_schedules: add anchor_model_id column if missing
	if err := db.migrateModelSchedulesAnchor(); err != nil {
		return fmt.Errorf("migrate model_schedules anchor: %w", err)
	}

	// Migrate alert routing: rules now bind channels directly via
	// alert_rule_channels; route policies/digests/escalation were removed.
	if err := db.migrateAlertRoutesToRuleChannels(); err != nil {
		return fmt.Errorf("migrate alert routes to rule channels: %w", err)
	}

	// Dashboards can live in a folder and carry tags (JSON array of strings).
	if err := db.ensureColumn("dashboards", "folder_id", "TEXT REFERENCES dashboard_folders(id) ON DELETE SET NULL"); err != nil {
		return err
	}
	if err := db.ensureColumn("dashboards", "tags", "TEXT NOT NULL DEFAULT '[]'"); err != nil {
		return err
	}
	if _, err := db.conn.Exec("CREATE INDEX IF NOT EXISTS idx_dashboards_folder ON dashboards(folder_id)"); err != nil {
		return fmt.Errorf("index dashboards.folder_id: %w", err)
	}

	if err := db.MigrateTelemetryConfigToSources(); err != nil {
		return fmt.Errorf("migrate telemetry config to sources: %w", err)
	}

	if err := db.ensureColumn("gov_policies", "enforcement_mode", "TEXT NOT NULL DEFAULT 'warn'"); err != nil {
		return err
	}
	if err := db.ensureColumn("gov_query_log", "actor", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("gov_policy_violations", "detection_phase", "TEXT NOT NULL DEFAULT 'post_exec'"); err != nil {
		return err
	}
	if err := db.ensureColumn("gov_policy_violations", "request_endpoint", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("brain_chats", "context_database", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("brain_chats", "context_table", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("brain_chats", "context_tables", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("mcp_keys", "expires_at", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("mcp_keys", "kind", "TEXT NOT NULL DEFAULT 'api'"); err != nil {
		return err
	}
	if err := db.ensureColumn("mcp_keys", "subject", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("mcp_keys", "client_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("mcp_keys", "grant_role", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// Lifecycle actions are a separate opt-in: existing keys get none.
	if err := db.ensureColumn("mcp_keys", "allow_actions", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := db.ensureColumn("saved_queries", "verified", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}

	if err := db.ensureColumn("dashboard_shares", "visibility", "TEXT NOT NULL DEFAULT 'public'"); err != nil {
		return err
	}
	if err := db.ensureColumn("dashboard_shares", "allowed_emails", "TEXT DEFAULT '[]'"); err != nil {
		return err
	}
	if err := db.ensureColumn("dashboard_shares", "connection_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("dashboard_shares", "clickhouse_user", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("dashboard_shares", "encrypted_password", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("panels", "description", "TEXT DEFAULT ''"); err != nil {
		return err
	}
	if err := db.ensureColumn("models", "source", "TEXT NOT NULL DEFAULT 'manual'"); err != nil {
		return err
	}
	// Query parameters (Pro): JSON object of default {name: value} bindings.
	if err := db.ensureColumn("saved_queries", "parameters", "TEXT"); err != nil {
		return err
	}

	// OIDC SSO: per-connection ClickHouse service account used by SSO sessions.
	if err := db.ensureColumn("connections", "sso_ch_user", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("connections", "sso_ch_password_encrypted", "TEXT"); err != nil {
		return err
	}
	// Sessions: the human identity (OIDC email) behind a session, when it differs
	// from the ClickHouse login (which is the service account for SSO sessions).
	if err := db.ensureColumn("sessions", "auth_subject", "TEXT"); err != nil {
		return err
	}
	// Per-person attribution for SSO (v2.13.2). query_history.actor and
	// audit_logs.username hold the person; clickhouse_user / ch_user the
	// account the query or action ran as.
	if err := db.ensureColumn("query_history", "actor", "TEXT"); err != nil {
		return err
	}
	if err := db.ensureColumn("audit_logs", "ch_user", "TEXT"); err != nil {
		return err
	}
	if _, err := db.conn.Exec(`CREATE INDEX IF NOT EXISTS idx_qh_actor_conn ON query_history(actor, connection_id, created_at DESC)`); err != nil {
		return fmt.Errorf("create idx_qh_actor_conn: %w", err)
	}
	// History written before this change has no actor. Rows under an SSO
	// service account came from any of the people sharing it, so hide them;
	// every other row belongs to its ClickHouse user.
	if _, err := db.conn.Exec(`UPDATE query_history SET actor = ?
		WHERE actor IS NULL AND clickhouse_user IN (SELECT sso_ch_user FROM connections WHERE COALESCE(sso_ch_user, '') != '')`, SharedSSOHistoryActor); err != nil {
		return fmt.Errorf("mark shared sso history: %w", err)
	}
	if _, err := db.conn.Exec(`UPDATE query_history SET actor = clickhouse_user WHERE actor IS NULL`); err != nil {
		return fmt.Errorf("backfill history actor: %w", err)
	}

	// Multi-connection: connections gain a type ('direct' runs an in-process
	// connector against clickhouse_url; 'tunnel' waits for a remote agent).
	if err := db.ensureColumn("connections", "type", "TEXT NOT NULL DEFAULT 'tunnel'"); err != nil {
		return err
	}
	if err := db.ensureColumn("connections", "clickhouse_url", "TEXT"); err != nil {
		return err
	}
	// Where a query came from: 'editor' (default) or 'mcp'.
	if err := db.ensureColumn("query_history", "source", "TEXT NOT NULL DEFAULT 'editor'"); err != nil {
		return err
	}
	// The MCP key that ran a query, so a key reads back only its own
	// history. NULL for editor queries and MCP rows written before this.
	if err := db.ensureColumn("query_history", "mcp_key_id", "TEXT"); err != nil {
		return err
	}
	if _, err := db.conn.Exec(`CREATE INDEX IF NOT EXISTS idx_qh_mcp_key ON query_history(mcp_key_id, created_at DESC)`); err != nil {
		return fmt.Errorf("create idx_qh_mcp_key: %w", err)
	}
	// MCP key scopes: 'read' (default) or 'read_write' (create tools enabled).
	// Covers dev databases created before the column joined the table DDL.
	if err := db.ensureColumn("mcp_keys", "scopes", "TEXT NOT NULL DEFAULT 'read'"); err != nil {
		return err
	}
	// Pre-existing embedded connections are direct by definition.
	if _, err := db.conn.Exec(
		"UPDATE connections SET type = 'direct' WHERE is_embedded = 1 AND type != 'direct'",
	); err != nil {
		return fmt.Errorf("backfill connection type: %w", err)
	}

	// Drop legacy tables from the old SaaS schema
	dropLegacy := []string{
		"DROP TABLE IF EXISTS organizations",
		"DROP TABLE IF EXISTS tunnel_connections",
		"DROP TABLE IF EXISTS cloud_sessions",
		"DROP TABLE IF EXISTS scheduled_runs",
		"DROP TABLE IF EXISTS scheduled_jobs",
		"DROP TABLE IF EXISTS cloud_saved_queries",
		"DROP TABLE IF EXISTS cloud_panels",
		"DROP TABLE IF EXISTS cloud_dashboards",
		"DROP TABLE IF EXISTS cloud_user_roles",
		"DROP TABLE IF EXISTS beta_applications",
		"DROP TABLE IF EXISTS cloud_audit_logs",
	}
	for _, stmt := range dropLegacy {
		if _, err := db.conn.Exec(stmt); err != nil {
			slog.Warn("Failed to drop legacy table", "error", err)
		}
	}

	// Drop governance lineage tables (data-lineage feature removed)
	dropLineage := []string{
		"DROP TABLE IF EXISTS gov_lineage_column_edges",
		"DROP TABLE IF EXISTS gov_lineage_edges",
	}
	for _, stmt := range dropLineage {
		if _, err := db.conn.Exec(stmt); err != nil {
			slog.Warn("Failed to drop lineage table", "error", err)
		}
	}

	// Seed installation_id if not present
	var count int
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM settings WHERE key = 'installation_id'").Scan(&count); err == nil && count == 0 {
		db.conn.Exec("INSERT INTO settings (key, value) VALUES ('installation_id', ?)", uuid.NewString())
		slog.Info("Generated new installation ID")
	}

	// Seed default Brain skill if not present.
	if err := db.conn.QueryRow("SELECT COUNT(*) FROM brain_skills").Scan(&count); err == nil && count == 0 {
		now := "CURRENT_TIMESTAMP"
		db.conn.Exec(`INSERT INTO brain_skills (id, name, content, is_active, is_default, created_by, created_at, updated_at)
			VALUES (?, ?, ?, 1, 1, 'system', `+now+`, `+now+`)`,
			uuid.NewString(),
			"Default Brain Skill",
			`You are Brain, a senior ClickHouse copilot.

Priorities:
- Give correct SQL first, concise explanation second.
- Keep queries safe and cost-aware: start with LIMIT 100 unless user asks otherwise.
- Prefer explicit columns over SELECT * on large tables.
- Use only schema fields known in context; if missing, ask a short clarifying question.
- When uncertain, provide assumptions clearly.

Artifacts:
- When sharing SQL, return a runnable SQL block.
- If a query result artifact exists, reference it by title and summarize key findings in bullets.
- For follow-ups, reuse prior artifacts/chats when relevant.

Tool behavior:
- Read-only queries by default.
- Never execute DDL/DROP/TRUNCATE/ALTER unless user explicitly asks and confirms.
- For expensive requests, propose a lightweight preview query first.

Formatting:
1) One-line intent acknowledgment.
2) SQL in a fenced sql block.
3) Short explanation and optional next-step variants.`,
		)
	}

	if err := db.migrateBrainV2(); err != nil {
		return err
	}

	if err := db.migratePipelinesV2(); err != nil {
		return err
	}

	if err := db.migrateModelsV2(); err != nil {
		return err
	}

	if err := db.migrateAlertsV2(); err != nil {
		return err
	}

	// Record the applied schema version for upgrade observability.
	if _, err := db.conn.Exec(
		`INSERT INTO settings (key, value, updated_at) VALUES ('schema_version', ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = CURRENT_TIMESTAMP`,
		schemaVersion,
	); err != nil {
		slog.Warn("Failed to record schema version", "error", err)
	}

	if err := db.migrateDashboardsV2(); err != nil {
		return err
	}

	if err := db.migrateAlertOpsV2(); err != nil {
		return err
	}

	if err := db.migrateSavedQueriesV2(); err != nil {
		return err
	}

	if err := db.migrateReportsV2(); err != nil {
		return err
	}

	if err := db.migrateRBACHistoryV2(); err != nil {
		return err
	}

	if err := db.migrateBrainV3(); err != nil {
		return err
	}

	if err := db.migrateUserRolesV2(); err != nil {
		return err
	}

	if err := db.migrateSchedulesZonedNextRun(); err != nil {
		return err
	}

	if err := db.migrateIngestKeys(); err != nil {
		return err
	}

	if err := db.migrateSSOIdentity(); err != nil {
		return err
	}

	if err := db.migrateSSOCredentialRefs(); err != nil {
		return err
	}

	if err := db.migrateRemovedChannelTypes(); err != nil {
		return err
	}

	if err := db.migrateGovSyncAttempts(); err != nil {
		return err
	}
	if err := db.migrateSSOAccessRemoved(); err != nil {
		return err
	}
	if err := db.migrateAgentEndpoint(); err != nil {
		return err
	}
	if err := db.migrateSessionTokenHash(); err != nil {
		return err
	}
	if err := db.migrateBrainPipelineSecrets(); err != nil {
		return err
	}
	slog.Info("Database migrations completed", "schema_version", schemaVersion)
	return nil
}

// migrateModelSchedulesAnchor detects old model_schedules without anchor_model_id
// and migrates data to the new schema. The whole rebuild runs in one
// transaction, so a failure or crash midway leaves the original table and its
// rows untouched and the next start simply retries.
func (db *DB) migrateModelSchedulesAnchor() error {
	return db.inImmediateTx(func(ctx context.Context, q sqlRunner) error {
		exists, err := tableExistsOn(ctx, q, "model_schedules")
		if err != nil || !exists {
			return err
		}
		hasAnchor, err := columnExistsOn(ctx, q, "model_schedules", "anchor_model_id")
		if err != nil || hasAnchor {
			return err // already migrated
		}

		slog.Info("Migrating model_schedules to add anchor_model_id")

		if _, err := q.ExecContext(ctx, "ALTER TABLE model_schedules RENAME TO model_schedules_old"); err != nil {
			return fmt.Errorf("rename old table: %w", err)
		}

		if _, err := q.ExecContext(ctx, `CREATE TABLE model_schedules (
			id TEXT PRIMARY KEY,
			connection_id TEXT NOT NULL REFERENCES connections(id) ON DELETE CASCADE,
			anchor_model_id TEXT REFERENCES models(id) ON DELETE CASCADE,
			cron TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			last_run_at TEXT,
			next_run_at TEXT,
			last_status TEXT,
			last_error TEXT,
			created_by TEXT,
			created_at TEXT DEFAULT CURRENT_TIMESTAMP,
			updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(connection_id, anchor_model_id)
		)`); err != nil {
			return fmt.Errorf("create new table: %w", err)
		}

		// Copy data with backfill: pick the first model by name as anchor
		if _, err := q.ExecContext(ctx, `INSERT INTO model_schedules
			(id, connection_id, anchor_model_id, cron, enabled, last_run_at, next_run_at,
			 last_status, last_error, created_by, created_at, updated_at)
			SELECT s.id, s.connection_id,
				(SELECT m.id FROM models m WHERE m.connection_id = s.connection_id ORDER BY m.name ASC LIMIT 1),
				s.cron, s.enabled, s.last_run_at, s.next_run_at,
				s.last_status, s.last_error, s.created_by, s.created_at, s.updated_at
			FROM model_schedules_old s`); err != nil {
			return fmt.Errorf("copy data: %w", err)
		}
		if err := failpoint("model_schedules: copied"); err != nil {
			return err
		}

		if _, err := q.ExecContext(ctx, "DROP TABLE model_schedules_old"); err != nil {
			return fmt.Errorf("drop old table: %w", err)
		}

		// Delete orphaned schedules with no anchor
		if _, err := q.ExecContext(ctx, "DELETE FROM model_schedules WHERE anchor_model_id IS NULL"); err != nil {
			return fmt.Errorf("delete orphans: %w", err)
		}

		if _, err := q.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS idx_model_sched_conn ON model_schedules(connection_id)"); err != nil {
			return fmt.Errorf("recreate index: %w", err)
		}

		slog.Info("model_schedules migration complete")
		return nil
	})
}

// sqlRunner is the part of *sql.DB and *sql.Conn the migrations use, so the
// same helpers work on the pool and inside a pinned transaction.
type sqlRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// rebuildFailpoint, when set by a test, is called at named points inside a
// table rebuild. A non-nil error aborts the rebuild there, as a crash would.
var rebuildFailpoint func(point string) error

func failpoint(point string) error {
	if rebuildFailpoint == nil {
		return nil
	}
	return rebuildFailpoint(point)
}

// inImmediateTx runs fn inside BEGIN IMMEDIATE ... COMMIT on one connection
// taken from the pool. SQLite DDL is transactional, so a table rebuild
// (rename, create, copy, drop) either lands completely or not at all.
// IMMEDIATE takes the write lock up front, so a second instance starting on
// the same file waits (busy_timeout) instead of failing halfway through, and
// its own check inside the transaction then sees the finished rebuild.
// Statements in fn must go through q, never db.conn: another pooled
// connection would block on the write lock this one holds.
func (db *DB) inImmediateTx(fn func(ctx context.Context, q sqlRunner) error) error {
	ctx := context.Background()
	conn, err := db.conn.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			// Some SQLite errors roll back on their own; anything else may
			// leave a transaction open, so keep this connection out of the pool.
			slog.Warn("Migration rollback failed; discarding connection", "error", err)
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	if err := fn(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	committed = true
	return nil
}

// tableExists reports whether a table with the given name exists.
func (db *DB) tableExists(name string) (bool, error) {
	return tableExistsOn(context.Background(), db.conn, name)
}

func tableExistsOn(ctx context.Context, q sqlRunner, name string) (bool, error) {
	var count int
	if err := q.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check table %s: %w", name, err)
	}
	return count > 0, nil
}

// columnExists reports whether the given table has the given column.
func (db *DB) columnExists(tableName, columnName string) (bool, error) {
	return columnExistsOn(context.Background(), db.conn, tableName, columnName)
}

// columnExistsOn closes its rows before returning, so it is safe on a pinned
// connection that runs more statements afterwards. tableName is always a
// constant from this file, never user input.
func columnExistsOn(ctx context.Context, q sqlRunner, tableName, columnName string) (bool, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, fmt.Errorf("inspect table %s columns: %w", tableName, err)
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue interface{}
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, fmt.Errorf("scan table info for %s: %w", tableName, err)
		}
		if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(columnName)) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// migrateAlertRoutesToRuleChannels migrates the legacy alert routing schema
// (alert_rule_routes + alert_route_policies + alert_route_digests) to the
// direct rule→channel binding table (alert_rule_channels). Existing bindings
// are preserved: recipients are merged per (rule_id, channel_id) pair, and
// queued dispatch jobs keep their recipients (snapshotted from their route).
// The legacy tables are dropped afterwards, mirroring the dropLegacy /
// dropLineage patterns. Idempotent: a no-op when the legacy tables are gone.
// Everything runs in one transaction: a failure midway leaves the legacy
// tables and alert_dispatch_jobs exactly as they were.
func (db *DB) migrateAlertRoutesToRuleChannels() error {
	return db.inImmediateTx(func(ctx context.Context, q sqlRunner) error {
		routesExist, err := tableExistsOn(ctx, q, "alert_rule_routes")
		if err != nil {
			return err
		}

		// 1) Copy rule→channel bindings out of alert_rule_routes.
		if routesExist {
			slog.Info("Migrating alert_rule_routes to alert_rule_channels")

			type binding struct {
				recipients []string
				seen       map[string]bool
				isActive   bool
				createdAt  string
			}
			order := make([]string, 0)
			merged := make(map[string]*binding)

			rows, err := q.QueryContext(ctx,
				`SELECT rule_id, channel_id, recipients_json, is_active, created_at
				 FROM alert_rule_routes ORDER BY created_at ASC`,
			)
			if err != nil {
				return fmt.Errorf("read legacy alert routes: %w", err)
			}
			for rows.Next() {
				var ruleID, channelID, recipientsJSON, createdAt string
				var isActive int
				if err := rows.Scan(&ruleID, &channelID, &recipientsJSON, &isActive, &createdAt); err != nil {
					rows.Close()
					return fmt.Errorf("scan legacy alert route: %w", err)
				}
				key := ruleID + "\x00" + channelID
				b, ok := merged[key]
				if !ok {
					b = &binding{seen: map[string]bool{}, createdAt: createdAt}
					merged[key] = b
					order = append(order, key)
				}
				for _, r := range parseRecipientsJSON(recipientsJSON) {
					if !b.seen[r] {
						b.seen[r] = true
						b.recipients = append(b.recipients, r)
					}
				}
				if isActive != 0 {
					b.isActive = true
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return fmt.Errorf("iterate legacy alert routes: %w", err)
			}
			rows.Close()

			now := "CURRENT_TIMESTAMP"
			for _, key := range order {
				b := merged[key]
				sep := strings.IndexByte(key, 0)
				ruleID, channelID := key[:sep], key[sep+1:]
				recipientsJSON, _ := json.Marshal(b.recipients)
				if _, err := q.ExecContext(ctx,
					`INSERT INTO alert_rule_channels (id, rule_id, channel_id, recipients_json, is_active, created_at, updated_at)
					 VALUES (?, ?, ?, ?, ?, ?, `+now+`)
					 ON CONFLICT(rule_id, channel_id) DO NOTHING`,
					uuid.NewString(), ruleID, channelID, string(recipientsJSON), boolToInt(b.isActive), b.createdAt,
				); err != nil {
					return fmt.Errorf("insert alert rule channel binding: %w", err)
				}
			}
		}

		// 2) Rebuild alert_dispatch_jobs without route_id, snapshotting each job's
		// recipients from its legacy route.
		hasRouteID, err := columnExistsOn(ctx, q, "alert_dispatch_jobs", "route_id")
		if err != nil {
			return err
		}
		if hasRouteID {
			slog.Info("Rebuilding alert_dispatch_jobs without route_id")

			if _, err := q.ExecContext(ctx, `CREATE TABLE alert_dispatch_jobs_new (
				id TEXT PRIMARY KEY,
				event_id TEXT NOT NULL REFERENCES alert_events(id) ON DELETE CASCADE,
				rule_id TEXT NOT NULL REFERENCES alert_rules(id) ON DELETE CASCADE,
				channel_id TEXT NOT NULL REFERENCES alert_channels(id) ON DELETE CASCADE,
				recipients_json TEXT NOT NULL DEFAULT '[]',
				status TEXT NOT NULL DEFAULT 'queued',
				attempt_count INTEGER DEFAULT 0,
				max_attempts INTEGER DEFAULT 5,
				next_attempt_at TEXT NOT NULL,
				last_error TEXT,
				provider_message_id TEXT,
				created_at TEXT DEFAULT CURRENT_TIMESTAMP,
				updated_at TEXT DEFAULT CURRENT_TIMESTAMP,
				sent_at TEXT
			)`); err != nil {
				return fmt.Errorf("create new alert_dispatch_jobs: %w", err)
			}

			copySQL := `INSERT INTO alert_dispatch_jobs_new
				(id, event_id, rule_id, channel_id, recipients_json, status, attempt_count, max_attempts,
				 next_attempt_at, last_error, provider_message_id, created_at, updated_at, sent_at)
				SELECT j.id, j.event_id, j.rule_id, j.channel_id, '[]', j.status, j.attempt_count, j.max_attempts,
				       j.next_attempt_at, j.last_error, j.provider_message_id, j.created_at, j.updated_at, j.sent_at
				FROM alert_dispatch_jobs j`
			if routesExist {
				copySQL = `INSERT INTO alert_dispatch_jobs_new
				(id, event_id, rule_id, channel_id, recipients_json, status, attempt_count, max_attempts,
				 next_attempt_at, last_error, provider_message_id, created_at, updated_at, sent_at)
				SELECT j.id, j.event_id, j.rule_id, j.channel_id, COALESCE(rr.recipients_json, '[]'),
				       j.status, j.attempt_count, j.max_attempts,
				       j.next_attempt_at, j.last_error, j.provider_message_id, j.created_at, j.updated_at, j.sent_at
				FROM alert_dispatch_jobs j
				LEFT JOIN alert_rule_routes rr ON rr.id = j.route_id`
			}
			if _, err := q.ExecContext(ctx, copySQL); err != nil {
				return fmt.Errorf("copy alert dispatch jobs: %w", err)
			}
			if err := failpoint("alert_dispatch_jobs: copied"); err != nil {
				return err
			}

			if _, err := q.ExecContext(ctx, "DROP TABLE alert_dispatch_jobs"); err != nil {
				return fmt.Errorf("drop old alert_dispatch_jobs: %w", err)
			}
			if _, err := q.ExecContext(ctx, "ALTER TABLE alert_dispatch_jobs_new RENAME TO alert_dispatch_jobs"); err != nil {
				return fmt.Errorf("rename alert_dispatch_jobs: %w", err)
			}
			for _, stmt := range []string{
				"CREATE INDEX IF NOT EXISTS idx_alert_job_due ON alert_dispatch_jobs(status, next_attempt_at)",
				"CREATE INDEX IF NOT EXISTS idx_alert_job_event ON alert_dispatch_jobs(event_id)",
			} {
				if _, err := q.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("recreate alert_dispatch_jobs index: %w", err)
				}
			}
		}

		// 3) Drop the legacy routing tables (children first).
		dropRoutes := []string{
			"DROP TABLE IF EXISTS alert_route_digests",
			"DROP TABLE IF EXISTS alert_route_policies",
			"DROP TABLE IF EXISTS alert_rule_routes",
		}
		for _, stmt := range dropRoutes {
			if _, err := q.ExecContext(ctx, stmt); err != nil {
				slog.Warn("Failed to drop legacy alert routing table", "error", err)
			}
		}

		if routesExist || hasRouteID {
			slog.Info("Alert routing migration complete")
		}
		return nil
	})
}

func (db *DB) ensureColumn(tableName, columnName, definition string) error {
	rows, err := db.conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return fmt.Errorf("inspect table %s columns: %w", tableName, err)
	}
	defer rows.Close()

	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dfltValue interface{}
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return fmt.Errorf("scan table info for %s: %w", tableName, err)
		}
		if strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(columnName)) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate table info for %s: %w", tableName, err)
	}

	if _, err := db.conn.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tableName, columnName, definition)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", tableName, columnName, err)
	}

	return nil
}
