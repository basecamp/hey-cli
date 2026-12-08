package store

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
)

func TestSQLiteURIRoundTripAndReadOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"relative.db", filepath.Join(t.TempDir(), "Quarterly notes 100% # &.db")} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, Options{DBPath: path})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if err := s.SetMeta(ctx, "uri_probe", "Ada Lovelace"); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			uri, err := SQLiteURI(path, "mode=ro&_pragma=busy_timeout(1000)")
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := url.Parse(uri)
			if err != nil || parsed.Host != "" || parsed.Query().Get("mode") != "ro" {
				t.Fatalf("not a local read-only URI: %q (%v)", uri, err)
			}
			db, err := sql.Open("sqlite", uri)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			var value string
			if err := db.QueryRowContext(ctx, "SELECT value FROM meta WHERE key='uri_probe'").Scan(&value); err != nil {
				t.Fatal(err)
			}
			if value != "Ada Lovelace" {
				t.Fatalf("read %q from the wrong database", value)
			}
			if _, err := db.ExecContext(ctx, "DELETE FROM meta"); err == nil {
				t.Fatal("read-only URI allowed a write")
			}
		})
	}
}
