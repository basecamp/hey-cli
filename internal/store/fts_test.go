package store

import (
	"testing"
	"time"
)

func seedSearchStore(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()

	if err := s.UpsertBoxes(ctx, []BoxRecord{
		{ID: 1, AccountID: 1, Kind: "imbox", Name: "Imbox", FullySynced: true},
		{ID: 2, AccountID: 1, Kind: "feedbox", Name: "The Feed", FullySynced: true},
		{ID: 3, AccountID: 2, Kind: "imbox", Name: "Imbox", FullySynced: true},
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.UpsertPostings(ctx, []PostingRecord{
		{
			ID: 101, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 1001, Kind: "topic",
			Subject: "Quarterly budget planning", Summary: "Reviewing Q4 numbers and roadmap",
			SenderName: "Grace Hopper", SenderEmail: "grace@example.com",
			ActiveAt: "2026-12-03T10:00:00Z", UpdatedAt: "2026-12-03T10:00:00Z", EntryCount: 1,
		},
		{
			ID: 102, AccountID: 1, BoxID: 2, BoxKind: "feedbox", TopicID: 1002, Kind: "topic",
			Subject: "Systems Craft Dispatch", Summary: "SQLite WAL and FTS5 benchmarks",
			SenderName: "Alan Turing", SenderEmail: "alan@example.org",
			ActiveAt: "2026-10-01T10:00:00Z", UpdatedAt: "2026-10-01T10:00:00Z", EntryCount: 1,
		},
		{
			ID: 103, AccountID: 1, BoxID: 1, BoxKind: "imbox", TopicID: 1003, Kind: "topic",
			Subject: "Release checklist", Summary: "Ready for launch",
			SenderName: "Margaret Hamilton", SenderEmail: "margaret@example.com",
			AlternativeSenderName: "Release Bot",
			ActiveAt:              "2025-05-12T08:00:00Z", UpdatedAt: "2025-05-12T08:00:00Z", EntryCount: 1,
		},
		{
			ID: 104, AccountID: 2, BoxID: 3, BoxKind: "imbox", TopicID: 1004, Kind: "topic",
			Subject: "Quarterly planning secondary account", Summary: "Separate workspace",
			SenderName: "Ada Lovelace", SenderEmail: "ada@example.org",
			ActiveAt: "2026-12-04T10:00:00Z", UpdatedAt: "2026-12-04T10:00:00Z", EntryCount: 1,
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.UpsertEntries(ctx, []EntryRecord{
		{
			ID: 2001, TopicID: 1001, AccountID: 1, Kind: "message",
			SenderName: "Grace Hopper", SenderEmail: "grace@example.com",
			ToList: "Ada Lovelace <ada@example.com>", CCList: "Linus Torvalds <linus@example.org>",
			Subject: "Quarterly budget planning", Summary: "Reviewing Q4 numbers and roadmap",
			BodyText: "Let us finalize the exact quarterly budget targets before Friday.", CreatedAt: "2026-12-03T10:00:00Z", HasBody: true,
		},
		{
			ID: 2002, TopicID: 1002, AccountID: 1, Kind: "message",
			SenderName: "Alan Turing", SenderEmail: "alan@example.org",
			ToList:  "Ada Lovelace <ada@example.com>",
			Subject: "Systems Craft Dispatch", Summary: "SQLite WAL and FTS5 benchmarks",
			BodyText: "Prefix tokenization in unicode61 makes incremental search instant.", CreatedAt: "2026-10-01T10:00:00Z", HasBody: true,
		},
		{
			ID: 2003, TopicID: 1003, AccountID: 1, Kind: "message",
			SenderName: "Margaret Hamilton", SenderEmail: "margaret@example.com",
			AlternativeSenderName: "Release Bot",
			ToList:                "team@example.org",
			Subject:               "Release checklist", Summary: "Ready for launch",
			BodyText: "Zero regressions in the checklist.", CreatedAt: "2025-05-12T08:00:00Z", HasBody: true,
		},
		{
			ID: 2004, TopicID: 1004, AccountID: 2, Kind: "message",
			SenderName: "Ada Lovelace", SenderEmail: "ada@example.org",
			ToList:  "ops@example.com",
			Subject: "Quarterly planning secondary account", Summary: "Separate workspace",
			BodyText: "Account 2 quarterly planning notes.", CreatedAt: "2026-12-04T10:00:00Z", HasBody: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSearchFiltersAndFTSQueries(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t)
	seedSearchStore(t, s)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		query     SearchQuery
		wantTopic int64
		wantCount int
	}{
		{
			name:      "free text scoped to account",
			query:     SearchQuery{Query: "quarterly", AccountID: 1},
			wantTopic: 1001,
			wantCount: 1,
		},
		{
			name:      "free text across all accounts",
			query:     SearchQuery{Query: "quarterly", AccountID: 0},
			wantCount: 2,
		},
		{
			name:      "exact phrase",
			query:     SearchQuery{ExactPhrase: "quarterly budget targets", AccountID: 1},
			wantTopic: 1001,
			wantCount: 1,
		},
		{
			name:      "any and none",
			query:     SearchQuery{Any: "quarterly checklist", None: "budget", AccountID: 1},
			wantTopic: 1003,
			wantCount: 1,
		},
		{
			name:      "unary none with from",
			query:     SearchQuery{None: "budget", From: "margaret@example.com", AccountID: 1},
			wantTopic: 1003,
			wantCount: 1,
		},
		{
			name:      "to filter matches cc",
			query:     SearchQuery{To: "linus@example.org", AccountID: 1},
			wantTopic: 1001,
			wantCount: 1,
		},
		{
			name:      "in feedbox",
			query:     SearchQuery{In: "feed", AccountID: 1},
			wantTopic: 1002,
			wantCount: 1,
		},
		{
			name:      "date last_7_days",
			query:     SearchQuery{Date: "last_7_days", AccountID: 1},
			wantTopic: 1001,
			wantCount: 1,
		},
		{
			name:      "date year 2025",
			query:     SearchQuery{Date: "2025", AccountID: 1},
			wantTopic: 1003,
			wantCount: 1,
		},
		{
			name:      "punctuation injection safety",
			query:     SearchQuery{Query: `"foo": (bar) NOT OR *`, AccountID: 1},
			wantCount: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			matches, hasMore, err := s.searchWithNow(ctx, tc.query, now)
			if err != nil {
				t.Fatalf("Search failed: %v", err)
			}
			if hasMore || len(matches) != tc.wantCount {
				t.Fatalf("got hasMore=%v len=%d, want %d (matches=%#v)", hasMore, len(matches), tc.wantCount, matches)
			}
			if tc.wantTopic > 0 && matches[0].TopicID != tc.wantTopic {
				t.Fatalf("topic = %d, want %d", matches[0].TopicID, tc.wantTopic)
			}
			for _, m := range matches {
				for _, e := range m.Entries {
					if e.BodyHTML != "" || e.BodyText != "" {
						t.Fatalf("search loaded full body columns unexpectedly: %+v", e)
					}
				}
			}
		})
	}
}
