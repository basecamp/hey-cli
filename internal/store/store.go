package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"

	_ "modernc.org/sqlite" // Register pure-Go sqlite driver for CGO_ENABLED=0 builds.

	"github.com/basecamp/hey-cli/internal/config"
)

// Options configures opening a Store.
type Options struct {
	DBPath     string
	AvatarsDir string
}

// Store owns access to the local SQLite mail database and avatar cache.
type Store struct {
	db         *sql.DB
	path       string
	avatarsDir string
}

// Exists reports whether a regular file exists at path.
func Exists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Open opens (and initializes if needed) the SQLite store according to opts.
func Open(ctx context.Context, opts Options) (*Store, error) {
	defaultDB := config.DBPath()
	dbPath := opts.DBPath
	if dbPath == "" {
		dbPath = defaultDB
	}
	if dbPath == "" {
		return nil, errors.New("could not determine mail database path")
	}

	avatarsDir := opts.AvatarsDir
	if avatarsDir == "" {
		if opts.DBPath == "" || (defaultDB != "" && filepath.Clean(dbPath) == filepath.Clean(defaultDB)) {
			avatarsDir = config.AvatarsDir()
		} else {
			avatarsDir = filepath.Join(filepath.Dir(dbPath), "avatars")
		}
	}

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: "_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_txlock=immediate",
	}
	db, err := sql.Open("sqlite", u.String())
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

	s := &Store{db: db, path: dbPath, avatarsDir: avatarsDir}
	if err := s.initSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) Path() string       { return s.path }
func (s *Store) AvatarsDir() string { return s.avatarsDir }

// BindIdentity binds this database to a verified (origin, userID) pair under a
// write transaction, refusing mismatches or unbound populated DBs.
func (s *Store) BindIdentity(ctx context.Context, origin string, userID int64, extraMeta map[string]string) error {
	if origin == "" || userID <= 0 {
		return errors.New("verified origin and user_id are required to bind local store")
	}
	wantUser := strconv.FormatInt(userID, 10)

	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		existingBase, err := getMetaTx(ctx, tx, "base_url")
		if err != nil {
			return err
		}
		existingUser, err := getMetaTx(ctx, tx, "user_id")
		if err != nil {
			return err
		}
		existingAvatarURL, err := getMetaTx(ctx, tx, "user_avatar_url")
		if err != nil {
			return err
		}

		if (existingBase != "" && existingBase != origin) || (existingUser != "" && existingUser != wantUser) {
			return fmt.Errorf("%w: %s is bound to %s (user %s), not %s (user %d)",
				ErrIdentityMismatch, s.path, existingBase, existingUser, origin, userID)
		}
		if existingBase == "" || existingUser == "" {
			var hasRows int
			if scanErr := tx.QueryRowContext(ctx, `
				SELECT EXISTS(SELECT 1 FROM boxes) OR EXISTS(SELECT 1 FROM postings)
				    OR EXISTS(SELECT 1 FROM entries) OR EXISTS(SELECT 1 FROM clearances)
				    OR EXISTS(SELECT 1 FROM folders)
			`).Scan(&hasRows); scanErr != nil {
				return scanErr
			}
			if hasRows != 0 {
				return fmt.Errorf("%w: %s contains unbound data", ErrIdentityMismatch, s.path)
			}
		}

		kv := make(map[string]string, len(extraMeta)+3)
		for k, v := range extraMeta {
			kv[k] = v
		}
		kv["base_url"] = origin
		kv["user_id"] = wantUser
		if newURL, ok := extraMeta["user_avatar_url"]; ok && existingAvatarURL != "" && newURL != existingAvatarURL {
			kv["user_avatar_path"] = ""
		}

		stmt, err := tx.PrepareContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for k, v := range kv {
			if _, execErr := stmt.ExecContext(ctx, k, v); execErr != nil {
				return execErr
			}
		}
		return nil
	})
}

func getMetaTx(ctx context.Context, tx *sql.Tx, key string) (string, error) {
	var val string
	err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return val, err
}

func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return val, err
}

func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`, key, value)
		return err
	})
}

func (s *Store) withWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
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
