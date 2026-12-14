package pipelines

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"modernc.org/sqlite"
)

// sqliteMemory is the in-memory database name.
const sqliteMemory = ":memory:"

// ErrSQLiteAdminOnly is returned when someone who is not an admin saves or
// starts a pipeline with a SQLite source.
var ErrSQLiteAdminOnly = errors.New("only admins can use a pipeline with a SQLite source: it reads files on the CH-UI server")

// sqliteKeptParams are the connection string parameters a SQLite source may
// set. Everything else (mode, vfs, cache, _pragma, ...) is dropped: the
// source always opens its file read-only.
var sqliteKeptParams = []string{"immutable", "nolock", "_texttotime", "_inttotime", "_timezone"}

// sqliteTarget resolves a SQLite connection string to the absolute file it
// names, reading file: URIs the way SQLite does, and returns the parameters
// the source keeps. The path is sqliteMemory for an in-memory database. The
// data directory check and the open both use it, so they cannot disagree on
// which file a connection string means.
func sqliteTarget(connStr string) (string, url.Values, error) {
	p := strings.TrimSpace(connStr)
	rawQuery := ""
	if rest, isURI := strings.CutPrefix(p, "file:"); isURI {
		rest, _, _ = strings.Cut(rest, "#")
		rest, rawQuery, _ = strings.Cut(rest, "?")
		if after, ok := strings.CutPrefix(rest, "//"); ok {
			host, _, found := strings.Cut(after, "/")
			if !found || (host != "" && host != "localhost") {
				return "", nil, errors.New("a file: URI must name a local path, like file:/path/to/app.db")
			}
			rest = after[len(host):]
		}
		decoded, err := url.PathUnescape(rest)
		if err != nil {
			return "", nil, fmt.Errorf("file: URI: %w", err)
		}
		p = decoded
		// file:///C:/app.db names C:/app.db.
		if runtime.GOOS == "windows" && len(p) > 2 && p[0] == '/' && p[2] == ':' {
			p = p[1:]
		}
	} else if i := strings.IndexByte(p, '?'); i >= 0 {
		p, rawQuery = p[:i], p[i+1:]
	}
	if strings.IndexByte(p, 0) >= 0 {
		return "", nil, errors.New("the path contains a NUL byte")
	}
	given, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", nil, fmt.Errorf("connection string parameters: %w", err)
	}
	kept := url.Values{}
	for _, k := range sqliteKeptParams {
		if v := given.Get(k); v != "" {
			kept.Set(k, v)
		}
	}
	if p == "" || p == sqliteMemory {
		return sqliteMemory, kept, nil
	}
	abs, err := canonicalPath(p)
	if err != nil {
		return "", nil, err
	}
	return abs, kept, nil
}

// CheckSQLitePath refuses a SQLite connection string that points inside
// CH-UI's own data directory (its database, keys and backups live there).
func CheckSQLitePath(connStr, dataDir string) error {
	target, _, err := sqliteTarget(connStr)
	if err != nil {
		return fmt.Errorf("sqlite path: %w", err)
	}
	if target == sqliteMemory || dataDir == "" {
		return nil
	}
	dir, err := canonicalPath(dataDir)
	if err != nil {
		return fmt.Errorf("data directory: %w", err)
	}
	dirInfo, dirErr := os.Stat(dir)
	// Walk up from the file. Comparing the directories themselves, not only
	// their names, also catches a case-insensitive file system and a second
	// mount of the data directory.
	for p := target; ; p = filepath.Dir(p) {
		inside := p == dir
		if !inside && dirErr == nil {
			if info, err := os.Stat(p); err == nil {
				inside = os.SameFile(info, dirInfo)
			}
		}
		if inside {
			return errors.New("a SQLite source cannot read files inside CH-UI's data directory")
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// canonicalPath returns an absolute path with symlinks resolved as far as the
// path exists.
func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Resolve the existing parent so a not-yet-existing file under a
	// symlinked directory is still compared correctly.
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return abs, nil
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

// sourceSQLite opens the files SQLite sources read. It is a driver of its
// own so its hook does not reach CH-UI's own database connections. ATTACH is
// refused on every connection: the query is free text, and ATTACH (also used
// by VACUUM INTO) would open any other file on the server, past the data
// directory check and not read-only.
var sourceSQLite = func() *sqlite.Driver {
	d := &sqlite.Driver{}
	d.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		reg, ok := conn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return errors.New("SQLite driver has no authorizer")
		}
		return reg.RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, _, _, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite.AuthAttach {
				return sqlite.AuthorizerDeny
			}
			return sqlite.AuthorizerOK
		})
	})
	return d
}()

type sqliteConnector struct{ dsn string }

func (c sqliteConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sourceSQLite.Open(c.dsn)
}

func (c sqliteConnector) Driver() driver.Driver { return sourceSQLite }

// openSQLiteSource opens a SQLite file read-only.
func openSQLiteSource(connStr string) (*sql.DB, error) {
	target, params, err := sqliteTarget(connStr)
	if err != nil {
		return nil, fmt.Errorf("sqlite path: %w", err)
	}
	if target == sqliteMemory {
		return sql.OpenDB(sqliteConnector{sqliteMemory}), nil
	}
	params.Set("mode", "ro")
	params.Set("_pragma", "busy_timeout(5000)")
	path := filepath.ToSlash(target)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	dsn := "file://" + (&url.URL{Path: path}).EscapedPath() + "?" + params.Encode()
	return sql.OpenDB(sqliteConnector{dsn}), nil
}
