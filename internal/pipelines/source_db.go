package pipelines

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

const sourceDialTimeout = 30 * time.Second

// openSourceDB opens the database a source_database node reads. Connection
// strings come from people who may not read files on this server, so driver
// options that would are refused or switched off here, for every caller.
// Parse errors are not passed on: the drivers quote the connection string,
// password included.
func openSourceDB(dbType, connStr string) (*sql.DB, error) {
	switch dbType {
	case "sqlite":
		return openSQLiteSource(connStr)
	case "mysql":
		return openMySQLSource(connStr)
	case "postgres":
		return openPostgresSource(connStr)
	}
	return nil, fmt.Errorf("unsupported db_type %q", dbType)
}

func openMySQLSource(connStr string) (*sql.DB, error) {
	cfg, err := mysql.ParseDSN(strings.TrimSpace(connStr))
	if err != nil {
		return nil, errors.New("invalid MySQL connection string, expected user:password@tcp(host:3306)/database")
	}
	if cfg.Net != "tcp" {
		return nil, errors.New("a MySQL source must connect over tcp")
	}
	// With this on, the MySQL server may ask the client for any local file.
	cfg.AllowAllFiles = false
	cfg.DialFunc = sourceDialer{timeout: sourceDialTimeout}.DialContext
	conn, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, errors.New("invalid MySQL connection string")
	}
	return sql.OpenDB(conn), nil
}

// ErrCertificateAdminOnly is returned when someone who is not an admin saves a
// PostgreSQL source that loads certificate files.
var ErrCertificateAdminOnly = errors.New("only admins can use sslcert, sslkey or sslrootcert in a PostgreSQL connection string: they read files on the CH-UI server. Use sslinline=true to put the certificate in the string itself")

// ReadsCertificateFiles reports whether a node config is a PostgreSQL source
// whose connection string names certificate files on this server.
func ReadsCertificateFiles(nodeType string, fields map[string]interface{}) bool {
	if nodeType != "source_database" || dbTypeOf(fields) != "postgres" {
		return false
	}
	cfg, err := pq.NewConfig(strings.TrimSpace(stringField(fields, "connection_string", "")))
	if err != nil || cfg.SSLInline {
		return false // an invalid string never opens
	}
	// The driver fills these from the environment too; that is the choice of
	// whoever runs the server.
	named := func(v, env string) bool { return v != "" && v != os.Getenv(env) }
	return named(cfg.SSLCert, "PGSSLCERT") || named(cfg.SSLKey, "PGSSLKEY") ||
		(cfg.SSLRootCert != "system" && named(cfg.SSLRootCert, "PGSSLROOTCERT"))
}

func openPostgresSource(connStr string) (*sql.DB, error) {
	cfg, err := pq.NewConfig(strings.TrimSpace(connStr))
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection string, expected postgres://user:password@host:5432/database")
	}
	// The driver also reads PG* variables. Passwords this server has for
	// itself must not be sent to a host someone typed into a pipeline.
	if cfg.Passfile != "" || cfg.Service != "" {
		return nil, errors.New("a PostgreSQL source cannot use passfile or service; put the password in the connection string")
	}
	if env := os.Getenv("PGPASSWORD"); env != "" && cfg.Password == env {
		return nil, errors.New("a PostgreSQL source needs its own password in the connection string")
	}
	if cfg.Password == "" {
		// Without a password the driver falls back to ~/.pgpass.
		cfg.Passfile = os.DevNull
	}
	conn, err := pq.NewConnectorConfig(cfg)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection string")
	}
	// The dialer refuses Unix sockets.
	conn.Dialer(sourceDialer{timeout: sourceDialTimeout})
	return sql.OpenDB(conn), nil
}
