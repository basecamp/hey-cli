package cmd

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/basecamp/hey-cli/internal/store"
)

func TestValidateReadOnlySQL(t *testing.T) {
	valid := []string{
		"SELECT id, subject FROM postings LIMIT 5",
		"WITH cte AS (SELECT id FROM postings) SELECT * FROM cte;",
		"SELECT id FROM postings WHERE subject = 'DROP TABLE postings; DELETE FROM entries'",
	}
	for _, q := range valid {
		if _, err := validateReadOnlySQL(q); err != nil {
			t.Fatalf("expected valid query %q, got err=%v", q, err)
		}
	}

	rejected := []string{
		"",
		".shell id",
		"DELETE FROM postings",
		"UPDATE postings SET seen = 1",
		"INSERT INTO postings(id, box_kind) VALUES(1, 'imbox')",
		"PRAGMA query_only = OFF",
		"ATTACH DATABASE '/tmp/x' AS x",
		"SELECT 1; DELETE FROM postings",
		"SELECT load_extension('/tmp/evil.so')",
	}
	for _, q := range rejected {
		if _, err := validateReadOnlySQL(q); err == nil {
			t.Fatalf("expected query %q to be rejected", q)
		}
	}
}

func TestRunReadOnlyMailQueryReadsAndSanitizes(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "mail.db")
	st, err := store.Open(ctx, store.Options{DBPath: dbPath})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	smuggled := "Hello" + string([]rune{0xE0045, 0xE0056}) + " world"
	if err := st.CommitBoxPage(ctx, store.BoxPageCommit{
		BoxID: 1,
		Postings: []store.PostingRecord{{
			ID: 10, BoxID: 1, BoxKind: "imbox", TopicID: 50, Kind: "topic",
			Subject: smuggled, SenderEmail: "a@example.com",
		}},
	}); err != nil {
		t.Fatalf("CommitBoxPage: %v", err)
	}
	_ = st.Close()

	res, err := runReadOnlyMailQuery(ctx, dbPath, "SELECT id, subject FROM postings", 10)
	if err != nil {
		t.Fatalf("runReadOnlyMailQuery: %v", err)
	}
	if res.RowCount != 1 {
		t.Fatalf("got %d rows, want 1", res.RowCount)
	}
	if got := res.Rows[0]["subject"]; got != "Hello world" {
		t.Fatalf("expected invisible tag smuggling stripped, got %q", got)
	}
}
