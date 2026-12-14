package database

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// sessionTokenPrefix marks a hashed token in sessions.token.
const sessionTokenPrefix = "sha256:"

// hashSessionToken is what sessions.token stores. Only the browser holds the
// token itself, so reading the database does not give anyone a live session.
// Tokens are long and random, so a plain SHA-256 is enough.
func hashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return sessionTokenPrefix + hex.EncodeToString(sum[:])
}

// migrateSessionTokenHash hashes the tokens older versions stored as is.
// People stay signed in. Idempotent: safe to run on every start.
func (db *DB) migrateSessionTokenHash() error {
	rows, err := db.conn.Query("SELECT id, token FROM sessions WHERE substr(token, 1, ?) != ?", len(sessionTokenPrefix), sessionTokenPrefix)
	if err != nil {
		return fmt.Errorf("hash session tokens: %w", err)
	}
	defer rows.Close()
	plain := map[string]string{}
	for rows.Next() {
		var id, token string
		if err := rows.Scan(&id, &token); err != nil {
			return fmt.Errorf("hash session tokens: %w", err)
		}
		plain[id] = token
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("hash session tokens: %w", err)
	}
	rows.Close()
	for id, token := range plain {
		if _, err := db.conn.Exec("UPDATE sessions SET token = ? WHERE id = ?", hashSessionToken(token), id); err != nil {
			return fmt.Errorf("hash session tokens: %w", err)
		}
	}
	return nil
}

// Session represents an authenticated session.
type Session struct {
	ID                string `json:"id"`
	ConnectionID      string `json:"connection_id"`
	ClickhouseUser    string `json:"clickhouse_user"`
	EncryptedPassword string `json:"encrypted_password"`
	// Token is the stored hash of the cookie value, never the value itself.
	Token     string  `json:"-"`
	ExpiresAt string  `json:"expires_at"`
	UserRole  *string `json:"user_role"`
	// AuthSubject is the human identity behind the session (the OIDC email) when
	// it differs from ClickhouseUser. Empty for password logins, where the
	// ClickHouse user is the identity.
	AuthSubject *string `json:"auth_subject,omitempty"`
	// SSOIdentityID is the sso_identities row behind an SSO session in
	// per-person mode, so a connection switch can provision the person on
	// the target connection. Empty for password logins and shared mode.
	SSOIdentityID *string `json:"sso_identity_id,omitempty"`
	CreatedAt     string  `json:"created_at"`
}

// CreateSessionParams holds parameters for creating a session.
type CreateSessionParams struct {
	ConnectionID      string
	ClickhouseUser    string
	EncryptedPassword string
	Token             string
	ExpiresAt         string
	UserRole          string // defaults to "viewer" if empty
	AuthSubject       string // OIDC identity; empty for password logins
	SSOIdentityID     string // sso_identities id in per-person mode; else empty
}

// SessionUser represents an aggregated user from sessions.
type SessionUser struct {
	// Username is the RoleKey: "sso:<email>" for an SSO person, else the
	// ClickHouse user. Role overrides are set and removed by this key.
	Username string `json:"username"`
	// DisplayName is the email for an SSO person, else the ClickHouse user.
	DisplayName string `json:"display_name"`
	// ClickhouseUser is the account the person queries as (the shared service
	// account for SSO).
	ClickhouseUser string `json:"clickhouse_user"`
	ViaSSO         bool   `json:"via_sso"`
	UserRole       string `json:"user_role"`
	LastLogin      string `json:"last_login"`
	SessionCount   int    `json:"session_count"`
}

// GetSession retrieves a session by token. Deletes and returns nil if expired.
func (db *DB) GetSession(token string) (*Session, error) {
	row := db.conn.QueryRow(
		"SELECT id, connection_id, clickhouse_user, encrypted_password, token, expires_at, user_role, auth_subject, sso_identity_id, created_at FROM sessions WHERE token = ?",
		hashSessionToken(token),
	)

	var s Session
	var userRole, authSubject, identityID sql.NullString

	err := row.Scan(
		&s.ID, &s.ConnectionID,
		&s.ClickhouseUser, &s.EncryptedPassword, &s.Token,
		&s.ExpiresAt, &userRole, &authSubject, &identityID, &s.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}

	s.UserRole = nullStringToPtr(userRole)
	s.AuthSubject = nullStringToPtr(authSubject)
	s.SSOIdentityID = nullStringToPtr(identityID)

	// Check if session has expired
	expiresAt, err := time.Parse(time.RFC3339, s.ExpiresAt)
	if err != nil {
		expiresAt, err = time.Parse("2006-01-02T15:04:05.000Z", s.ExpiresAt)
		if err != nil {
			db.conn.Exec("DELETE FROM sessions WHERE id = ?", s.ID)
			return nil, nil
		}
	}

	if time.Now().UTC().After(expiresAt) {
		db.conn.Exec("DELETE FROM sessions WHERE id = ?", s.ID)
		return nil, nil
	}

	return &s, nil
}

// ErrSessionChanged is returned by RotateSession when the old session is
// already gone: another request rotated, logged out or expired it first.
var ErrSessionChanged = errors.New("session changed")

// sessionExecer is the part of *sql.DB and *sql.Tx insertSession needs.
type sessionExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// CreateSession creates a new session and returns its ID.
func (db *DB) CreateSession(params CreateSessionParams) (string, error) {
	return insertSession(db.conn, params)
}

// RotateSession replaces the session behind oldToken with a new one in a
// single transaction. When oldToken no longer exists nothing is written and
// ErrSessionChanged is returned, so of two concurrent rotations of the same
// session exactly one wins and no orphan session is left behind.
func (db *DB) RotateSession(oldToken string, params CreateSessionParams) (string, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return "", fmt.Errorf("rotate session: begin: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.Exec("DELETE FROM sessions WHERE token = ?", hashSessionToken(oldToken))
	if err != nil {
		return "", fmt.Errorf("rotate session: delete: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("rotate session: rows affected: %w", err)
	}
	if n == 0 {
		return "", ErrSessionChanged
	}
	id, err := insertSession(tx, params)
	if err != nil {
		return "", fmt.Errorf("rotate session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("rotate session: commit: %w", err)
	}
	return id, nil
}

func insertSession(ex sessionExecer, params CreateSessionParams) (string, error) {
	id := uuid.NewString()

	userRole := params.UserRole
	if userRole == "" {
		userRole = "viewer"
	}

	var authSubject, identityID any
	if params.AuthSubject != "" {
		authSubject = params.AuthSubject
	}
	if params.SSOIdentityID != "" {
		identityID = params.SSOIdentityID
	}

	_, err := ex.Exec(
		`INSERT INTO sessions (id, connection_id, clickhouse_user, encrypted_password, token, expires_at, user_role, auth_subject, sso_identity_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, params.ConnectionID,
		params.ClickhouseUser, params.EncryptedPassword,
		hashSessionToken(params.Token), params.ExpiresAt, userRole, authSubject, identityID,
	)
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return id, nil
}

// DeleteSession deletes a session by its token.
func (db *DB) DeleteSession(token string) error {
	_, err := db.conn.Exec("DELETE FROM sessions WHERE token = ?", hashSessionToken(token))
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// DeletePasswordSessions signs out every session that did not come from SSO
// (no auth_subject) and returns how many were removed. Used when SSO-only
// sign-in comes into force.
func (db *DB) DeletePasswordSessions() (int64, error) {
	res, err := db.conn.Exec("DELETE FROM sessions WHERE auth_subject IS NULL OR auth_subject = ''")
	if err != nil {
		return 0, fmt.Errorf("delete password sessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete password sessions: %w", err)
	}
	return n, nil
}

// SetSessionsUserRole updates the cached app role for the sessions an
// override on a RoleKey reaches: every session of one SSO person for
// "sso:<email>", otherwise the password sessions of that ClickHouse user on
// connectionID only. A password user never touches SSO sessions that share
// its ClickHouse account.
func (db *DB) SetSessionsUserRole(roleKey, connectionID, role string) error {
	if role == "" {
		role = "viewer"
	}
	var err error
	if subject, ok := strings.CutPrefix(roleKey, SSORoleKeyPrefix); ok {
		_, err = db.conn.Exec("UPDATE sessions SET user_role = ? WHERE auth_subject = ?", role, subject)
	} else {
		_, err = db.conn.Exec("UPDATE sessions SET user_role = ? WHERE clickhouse_user = ? AND connection_id = ? AND (auth_subject IS NULL OR auth_subject = '')", role, roleKey, connectionID)
	}
	if err != nil {
		return fmt.Errorf("set sessions user role: %w", err)
	}
	return nil
}

// identitySessionsWhere is the WHERE clause (and its arguments) matching
// the sessions a RoleKey owns, as SetSessionsUserRole describes them.
func identitySessionsWhere(roleKey, connectionID string) (string, []any) {
	if subject, ok := strings.CutPrefix(roleKey, SSORoleKeyPrefix); ok {
		return "auth_subject = ?", []any{subject}
	}
	return "clickhouse_user = ? AND connection_id = ? AND (auth_subject IS NULL OR auth_subject = '')", []any{roleKey, connectionID}
}

// DeleteSessionsForRoleKey signs out the sessions a RoleKey owns (same
// matching as SetSessionsUserRole) and returns how many were removed. Used
// when a role can no longer be derived from what the session cached, so the
// person signs in again and gets the role login computes.
func (db *DB) DeleteSessionsForRoleKey(roleKey, connectionID string) (int64, error) {
	where, args := identitySessionsWhere(roleKey, connectionID)
	res, err := db.conn.Exec("DELETE FROM sessions WHERE "+where, args...)
	if err != nil {
		return 0, fmt.Errorf("delete sessions for role key: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete sessions for role key: %w", err)
	}
	return n, nil
}

// LiveSessionRole returns the role cached on the newest unexpired session a
// RoleKey owns on connectionID, or "" when there is none.
func (db *DB) LiveSessionRole(roleKey, connectionID string) (string, error) {
	where, args := identitySessionsWhere(roleKey, connectionID)
	if IsSSORoleKey(roleKey) {
		where += " AND connection_id = ?"
		args = append(args, connectionID)
	}
	args = append(args, time.Now().UTC().Format(time.RFC3339))
	var role sql.NullString
	err := db.conn.QueryRow(
		"SELECT user_role FROM sessions WHERE "+where+" AND expires_at > ? ORDER BY created_at DESC, rowid DESC LIMIT 1",
		args...,
	).Scan(&role)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("live session role: %w", err)
	}
	return role.String, nil
}

// GetUsers returns aggregated user data from sessions: every SSO person, and
// the password users of connectionID (a ClickHouse user's role is per
// connection, so other connections' password sessions do not belong here).
// An empty connectionID returns the users of every connection.
func (db *DB) GetUsers(connectionID string) ([]SessionUser, error) {
	// One row per person: SSO sessions group by email, password sessions by
	// ClickHouse user, so SSO people sharing a service account stay separate.
	rows, err := db.conn.Query(`
		SELECT
			CASE WHEN COALESCE(auth_subject, '') != '' THEN ? || auth_subject ELSE clickhouse_user END AS user_key,
			CASE WHEN COALESCE(auth_subject, '') != '' THEN auth_subject ELSE clickhouse_user END AS display_name,
			MAX(clickhouse_user),
			MAX(COALESCE(auth_subject, '') != ''),
			user_role,
			MAX(created_at) as last_login,
			COUNT(*) as session_count
		FROM sessions
		WHERE ? = '' OR COALESCE(auth_subject, '') != '' OR connection_id = ?
		GROUP BY user_key
		ORDER BY last_login DESC
	`, SSORoleKeyPrefix, connectionID, connectionID)
	if err != nil {
		return nil, fmt.Errorf("get users: %w", err)
	}
	defer rows.Close()

	var users []SessionUser
	for rows.Next() {
		var u SessionUser
		var userRole sql.NullString
		if err := rows.Scan(&u.Username, &u.DisplayName, &u.ClickhouseUser, &u.ViaSSO, &userRole, &u.LastLogin, &u.SessionCount); err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		if userRole.Valid {
			u.UserRole = userRole.String
		} else {
			u.UserRole = "viewer"
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user rows: %w", err)
	}
	return users, nil
}

// GetActiveSessionsByConnection returns up to limit active sessions for a connection,
// ordered by most recently created first.
func (db *DB) GetActiveSessionsByConnection(connectionID string, limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 5
	}
	now := time.Now().UTC().Format(time.RFC3339)

	rows, err := db.conn.Query(
		`SELECT id, connection_id, clickhouse_user, encrypted_password, token, expires_at, user_role, auth_subject, created_at
		 FROM sessions
		 WHERE connection_id = ? AND expires_at > ?
		 ORDER BY created_at DESC
		 LIMIT ?`,
		connectionID, now, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("get active sessions by connection: %w", err)
	}
	defer rows.Close()

	sessions := make([]Session, 0, limit)
	for rows.Next() {
		var s Session
		var role, subject sql.NullString
		if err := rows.Scan(
			&s.ID, &s.ConnectionID,
			&s.ClickhouseUser, &s.EncryptedPassword, &s.Token,
			&s.ExpiresAt, &role, &subject, &s.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan active session: %w", err)
		}
		s.UserRole = nullStringToPtr(role)
		if subject.Valid && subject.String != "" {
			s.AuthSubject = &subject.String
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active sessions: %w", err)
	}
	return sessions, nil
}
