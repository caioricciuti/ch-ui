package database

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDatabaseFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes")
	}
	dir := filepath.Join(t.TempDir(), "data")
	path := filepath.Join(dir, "ch-ui.db")
	open := func() os.FileMode {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode().Perm()
	}
	if m := open(); m != 0o600 {
		t.Errorf("new database file mode %o, want 600", m)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("new data directory mode %o, want 700", st.Mode().Perm())
	}
	// An upgrade closes a file everyone could read, and keeps group access.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if m := open(); m&0o007 != 0 {
		t.Errorf("existing database file mode %o is open to others", m)
	}
}

func TestAccessEndsWithTheAccount(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.CreateConnection(CreateConnectionParams{Name: "c", TunnelToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	key := func(name, kind, chUser, subject, identity, role string) string {
		k, err := db.CreateMCPKey(CreateMCPKeyParams{Name: name, KeyHash: name, KeyPrefix: name, ConnectionID: conn, CHUser: chUser,
			Kind: kind, Subject: subject, SSOIdentityID: identity, GrantRole: role, CreatedBy: subject})
		if err != nil {
			t.Fatal(err)
		}
		return k.ID
	}
	live := func(id string) bool {
		k, err := db.GetMCPKeyByID(id)
		if err != nil {
			t.Fatal(err)
		}
		return k != nil && k.RevokedAt == nil
	}
	password := key("pw", "oauth", "bob", "bob", "", "admin")
	sso := key("sso", "oauth", "svc", "alice@example.com", "", "analyst")
	service := key("svc", "api", "reader", "", "", "")

	if _, err := db.RevokeAllAdmins(); err != nil {
		t.Fatal(err)
	}
	if k, _ := db.GetMCPKeyByID(password); k.GrantRole != "viewer" {
		t.Errorf("grant role after reset-admin: %q", k.GrantRole)
	}
	if n, err := db.RevokePasswordOAuthGrants(); err != nil || n != 1 || live(password) || !live(sso) || !live(service) {
		t.Errorf("password grants: n=%d err=%v", n, err)
	}
	if n, err := db.RevokeMCPKeysForCHUser(conn, "reader"); err != nil || n != 1 || live(service) || !live(sso) {
		t.Errorf("dropped user: n=%d err=%v", n, err)
	}
}
