package pipelines

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caioricciuti/ch-ui/internal/database"
)

// sqliteFile creates a database with one row in sessions.
func sqliteFile(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE sessions(token TEXT); INSERT INTO sessions VALUES('SECRET')"); err != nil {
		t.Fatal(err)
	}
	return path
}

// readToken runs a SQLite source once and returns the first token it emits.
func readToken(conn, query string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := (&DatabaseSource{}).Sample(ctx, ConnectorConfig{NodeType: "source_database", Fields: map[string]interface{}{
		"db_type": "sqlite", "connection_string": conn, "query": query,
	}}, 5)
	if err != nil || len(res.Records) == 0 {
		return "", err
	}
	tok, _ := res.Records[0]["token"].(string)
	return tok, nil
}

// Every spelling SQLite resolves to a file in the data directory is refused.
func TestCheckSQLitePathEncodings(t *testing.T) {
	dir := t.TempDir()
	p := sqliteFile(t, filepath.Join(dir, "ch-ui.db"))
	base := filepath.Base(dir)
	for name, conn := range map[string]string{
		"percent slashes":      "file:" + strings.ReplaceAll(p, "/", "%2F") + "?mode=ro",
		"percent in directory": "file:" + strings.Replace(p, "/"+base+"/", "/%"+hexByte(base[0])+base[1:]+"/", 1),
		"localhost":            "file://localhost" + p,
		"empty host":           "file://" + p,
		"fragment":             "file:" + p + "#x",
		"encoded dots":         "file:" + dir + "/x/%2E%2E/ch-ui.db",
		"nul":                  "file:" + p + "%00x",
		"other host":           "file://example.com" + p,
		"bad escape":           "file:" + p + "%zz",
	} {
		if err := CheckSQLitePath(conn, dir); err == nil {
			t.Errorf("%s: allowed %q", name, conn)
		}
	}
	if _, err := os.Stat(strings.ToUpper(dir)); err == nil {
		if err := CheckSQLitePath(strings.ToUpper(p), dir); err == nil {
			t.Error("case-insensitive file system: allowed the upper-case path")
		}
	}
}

func hexByte(b byte) string {
	const digits = "0123456789ABCDEF"
	return string([]byte{digits[b>>4], digits[b&15]})
}

// Ordinary files still work, with characters a URI treats specially.
func TestSQLiteSourceReadsFiles(t *testing.T) {
	dataDir, dir := t.TempDir(), t.TempDir()
	for _, name := range []string{"app.db", "a b#1%41.db"} {
		p := sqliteFile(t, filepath.Join(dir, name))
		conns := []string{p, p + "?_pragma=busy_timeout(1)"}
		if name == "app.db" {
			conns = append(conns, "file:"+p, "file:"+p+"?mode=ro", "file://localhost"+p, "file:"+p+"?immutable=1")
		}
		for _, conn := range conns {
			if err := CheckSQLitePath(conn, dataDir); err != nil {
				t.Errorf("refused %q: %v", conn, err)
			}
			if got, err := readToken(conn, "SELECT token FROM sessions"); got != "SECRET" {
				t.Errorf("%q: read %q, %v", conn, got, err)
			}
		}
	}
}

// The query is free text, so it must not reach other files or write.
func TestSQLiteSourceQueryIsConfined(t *testing.T) {
	dir := t.TempDir()
	other := sqliteFile(t, filepath.Join(dir, "ch-ui.db"))
	app := sqliteFile(t, filepath.Join(dir, "app.db"))
	out := filepath.Join(dir, "out.db")
	for _, conn := range []string{":memory:", app, "file:" + app + "?mode=rwc"} {
		for _, q := range []string{
			"ATTACH DATABASE '" + other + "' AS c; SELECT token FROM c.sessions",
			"VACUUM INTO '" + out + "'",
			"UPDATE sessions SET token = 'changed'; SELECT 1 AS token",
		} {
			db, err := openSourceDB("sqlite", conn)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := db.Query(q)
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				rows.Close()
			}
			db.Close()
			if err == nil {
				t.Errorf("%q ran %q", conn, q)
			}
		}
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("VACUUM INTO wrote a file: %v", err)
	}
	if got, err := readToken(app, "SELECT token FROM sessions"); got != "SECRET" {
		t.Errorf("source file changed: %q, %v", got, err)
	}
}

func TestMaskedSecretIsNotSentElsewhere(t *testing.T) {
	prev, err := EncryptConfigSecrets(map[string]interface{}{"brokers": "kafka:9092", "use_tls": true, "sasl_password": "pw"}, nil, "key")
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []map[string]interface{}{
		{"brokers": "evil:9092", "use_tls": true, "sasl_password": SecretMask},
		{"brokers": "kafka:9092", "use_tls": false, "sasl_password": SecretMask},
	} {
		if _, err := EncryptConfigSecrets(cfg, prev, "key"); !errors.Is(err, ErrSecretRetargeted) {
			t.Errorf("%v: %v", cfg, err)
		}
	}
	for _, cfg := range []map[string]interface{}{
		{"brokers": "kafka:9092", "use_tls": true, "topic": "other", "sasl_password": SecretMask},
		{"brokers": "kafka:9092", "use_tls": true, "sasl_password": prev["sasl_password"]},
		{"brokers": "new:9092", "use_tls": true, "sasl_password": "typed again"},
	} {
		if _, err := EncryptConfigSecrets(cfg, prev, "key"); err != nil {
			t.Errorf("%v: %v", cfg, err)
		}
	}
}

func TestForeignCiphertextIsRefused(t *testing.T) {
	enc, err := EncryptConfigSecrets(map[string]interface{}{"access_key": "AKIA"}, nil, "key")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EncryptConfigSecrets(map[string]interface{}{"access_key": enc["access_key"]}, nil, "key"); !errors.Is(err, ErrEncryptedInput) {
		t.Errorf("accepted ciphertext from elsewhere: %v", err)
	}
}

func TestStoredPlaintextSecretsAreEncrypted(t *testing.T) {
	db, conn, cfg := testRunnerDB(t)
	id, err := db.CreatePipeline("legacy", "", conn, "tester")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SavePipelineGraph(id, []database.PipelineNode{{ID: "n", NodeType: "source_kafka", ConfigEncrypted: `{"brokers":"k:9092","sasl_password":"plain-pw"}`}}, nil, ""); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(db, nil, cfg)
	if err := r.encryptStoredSecrets(); err != nil {
		t.Fatal(err)
	}
	nodes, _, err := db.GetPipelineGraph(id)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(nodes[0].ConfigEncrypted, "plain-pw") {
		t.Fatalf("still plaintext: %s", nodes[0].ConfigEncrypted)
	}
	var stored map[string]interface{}
	if err := json.Unmarshal([]byte(nodes[0].ConfigEncrypted), &stored); err != nil {
		t.Fatal(err)
	}
	got, err := DecryptConfigSecrets(stored, cfg.AppSecretKey)
	if err != nil || got["sasl_password"] != "plain-pw" || got["brokers"] != "k:9092" {
		t.Fatalf("round trip: %v, %v", got, err)
	}
}
