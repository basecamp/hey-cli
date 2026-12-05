package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Register pure-Go sqlite driver for CGO_ENABLED=0 builds.

	"github.com/basecamp/hey-cli/internal/config"
)

// Options configures opening a Store.
type Options struct {
	DBPath          string
	LegacyDBPath    string
	LegacyAuditPath string
	AuditLogPath    string
	AvatarsDir      string
	ReadOnly        bool
	SkipMigrate     bool
}

// Store owns access to the local SQLite mail database and avatar cache.
type Store struct {
	db         *sql.DB
	path       string
	avatarsDir string
	readOnly   bool
	mu         sync.Mutex
}

// Exists reports whether a regular file exists at path.
func Exists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// OpenPath opens (and if needed migrates and initializes) a read-write Store at dbPath.
func OpenPath(ctx context.Context, dbPath string) (*Store, error) {
	return Open(ctx, Options{DBPath: dbPath})
}

// Open opens the SQLite store according to opts, running legacy migration from
// ~/.local/share/hey-qt/ when appropriate.
func Open(ctx context.Context, opts Options) (*Store, error) {
	dbPath := opts.DBPath
	if dbPath == "" {
		dbPath = config.DBPath()
	}
	if dbPath == "" {
		return nil, errors.New("could not determine mail database path")
	}

	avatarsDir := opts.AvatarsDir
	if avatarsDir == "" {
		if opts.DBPath == "" {
			avatarsDir = config.AvatarsDir()
		} else {
			avatarsDir = filepath.Join(filepath.Dir(dbPath), "avatars")
		}
	}

	if opts.ReadOnly {
		if !Exists(dbPath) {
			return nil, fmt.Errorf("mail database does not exist: %s", dbPath)
		}
		dsn := sqliteDSN(dbPath, []string{
			"_pragma=busy_timeout(5000)",
			"_pragma=query_only(ON)",
		})
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			return nil, fmt.Errorf("open read-only mail db: %w", err)
		}
		db.SetMaxOpenConns(1)
		if err := db.PingContext(ctx); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("ping read-only mail db: %w", err)
		}
		return &Store{
			db:         db,
			path:       dbPath,
			avatarsDir: avatarsDir,
			readOnly:   true,
		}, nil
	}

	if !opts.SkipMigrate && !Exists(dbPath) {
		legacyDB := opts.LegacyDBPath
		if legacyDB == "" && config.IsCanonicalDBPath(dbPath) {
			legacyDB = config.LegacyQtDBPath()
		}
		legacyAudit := opts.LegacyAuditPath
		if legacyAudit == "" && config.IsCanonicalDBPath(dbPath) {
			legacyAudit = config.LegacyQtAuditLogPath()
		}
		auditTarget := opts.AuditLogPath
		if auditTarget == "" {
			if opts.DBPath == "" {
				auditTarget = config.AuditLogPath()
			} else {
				auditTarget = filepath.Join(filepath.Dir(dbPath), "cli-audit.jsonl")
			}
		}
		if legacyDB != "" && Exists(legacyDB) {
			if _, err := MigrateFromLegacy(ctx, MigrateOptions{
				TargetDBPath:    dbPath,
				TargetAuditPath: auditTarget,
				LegacyDBPath:    legacyDB,
				LegacyAuditPath: legacyAudit,
			}); err != nil {
				return nil, err
			}
		}
	}

	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("secure data dir %s: %w", dir, err)
	}

	dsn := sqliteDSN(dbPath, []string{
		"_pragma=busy_timeout(10000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		"_pragma=temp_store(MEMORY)",
	})
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open mail db: %w", err)
	}
	db.SetMaxOpenConns(1)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping mail db: %w", err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil && !os.IsNotExist(err) {
		_ = db.Close()
		return nil, fmt.Errorf("secure mail db: %w", err)
	}

	if err := initSchema(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{
		db:         db,
		path:       dbPath,
		avatarsDir: avatarsDir,
	}, nil
}

// Close closes the underlying SQLite database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Path returns the filesystem path of the opened SQLite database.
func (s *Store) Path() string {
	return s.path
}

// AvatarsDir returns the directory where cached avatar files are stored.
func (s *Store) AvatarsDir() string {
	return s.avatarsDir
}

// GetMeta reads a metadata value by key, returning "" if not found.
func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read meta %q: %w", key, err)
	}
	return val, nil
}

// AllMeta returns all key/value pairs from the meta table.
func (s *Store) AllMeta(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM meta`)
	if err != nil {
		return nil, fmt.Errorf("read meta: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("scan meta: %w", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate meta: %w", err)
	}
	return out, nil
}

// SetMeta writes a single key/value pair into the meta table.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`, key, value)
		return err
	})
}

// SetMetaMap writes multiple key/value pairs into the meta table atomically.
func (s *Store) SetMetaMap(ctx context.Context, kv map[string]string) error {
	if len(kv) == 0 {
		return nil
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for k, v := range kv {
			if _, err := stmt.ExecContext(ctx, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) withWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.readOnly {
		return errors.New("store is opened read-only")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	const maxAttempts = 6
	var lastErr error
	for attempt := range maxAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.runTxOnce(ctx, fn)
		if err == nil {
			return nil
		}
		if !isSQLiteBusy(err) {
			return err
		}
		lastErr = err
		backoff := time.Duration(25*(1<<attempt)) * time.Millisecond
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

func (s *Store) runTxOnce(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	var coded interface{ Code() int }
	if errors.As(err, &coded) && (coded.Code()&0xff) == 5 {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

func sqliteDSN(path string, params []string) string {
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: strings.Join(params, "&"),
	}
	return u.String()
}
