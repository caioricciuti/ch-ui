package database

import (
	"strings"
	"testing"
)

func TestSessionTokensAreStoredHashed(t *testing.T) {
	db := openTestDB(t)
	conn, err := db.CreateConnection(CreateConnectionParams{Name: "c", TunnelToken: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateSession(CreateSessionParams{ConnectionID: conn, ClickhouseUser: "u", EncryptedPassword: "x", Token: "cookie", ExpiresAt: "2099-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	stored := func() string {
		var s string
		if err := db.conn.QueryRow("SELECT token FROM sessions WHERE id = ?", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	hash := stored()
	if hash == "cookie" {
		t.Fatal("token stored as is")
	}
	// What the database holds is not a usable cookie.
	if s, _ := db.GetSession(hash); s != nil {
		t.Fatal("the stored hash signs in")
	}

	// A row from an older version is hashed once and keeps working.
	if _, err := db.conn.Exec("UPDATE sessions SET token = 'cookie' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.migrateSessionTokenHash(); err != nil {
			t.Fatal(err)
		}
		if stored() != hash {
			t.Fatalf("migrated to %q", stored())
		}
	}
	if s, err := db.GetSession("cookie"); err != nil || s == nil {
		t.Fatalf("signed out by the migration: %v", err)
	}
}

func TestMigrateBrainPipelineSecrets(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.conn.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		t.Fatal(err)
	}
	args := `{"source":{"config":{"bucket":"b","secret_key":"s3cr3t"}},"sink":{"config":{}}}`
	for id, a := range map[string]string{"ok": args, "broken": `{"secret_key":"s3cr3t"`} {
		if err := db.CreateBrainApproval(id, "c", "m", "t", "configure_pipeline", a, "x"); err != nil {
			t.Skipf("foreign keys: %v", err)
		}
	}
	if err := db.migrateBrainPipelineSecrets(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"ok", "broken"} {
		a, err := db.GetBrainApprovalByID(id)
		if err != nil || a == nil || strings.Contains(a.ArgsJSON, "s3cr3t") {
			t.Errorf("%s: %+v, %v", id, a, err)
		}
		if id == "ok" && (!strings.Contains(a.ArgsJSON, `"bucket":"b"`) || strings.Contains(a.ArgsJSON, "password")) {
			t.Errorf("rewrote other keys: %s", a.ArgsJSON)
		}
	}
}
