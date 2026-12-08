package cmd

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
)

func buildCmdArchiveBytes(t *testing.T, lines []any) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, line := range lines {
		b, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = gz.Write(append(b, '\n'))
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func testCmdSyncEnv(t *testing.T) {
	t.Helper()
	tmpDir := t.TempDir()
	t.Setenv("HEY_TOKEN", "test-token")
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_BASE_URL", "")
	t.Setenv("HEY_ACCOUNT", "")
	t.Setenv("XDG_DATA_HOME", tmpDir)
	t.Setenv("XDG_CONFIG_HOME", tmpDir)
	t.Setenv("XDG_STATE_HOME", tmpDir)
	t.Setenv("XDG_CACHE_HOME", tmpDir)
}

func TestSyncFastPhase1Only403FallbackAndLabelWriteThrough(t *testing.T) {
	var (
		archiveDownloadCalls atomic.Int32
		forbidExports        atomic.Bool
		archiveImported      bool
	)
	archiveBytes := buildCmdArchiveBytes(t, []any{
		map[string]any{"t": "header", "v": 1, "server_time": "2026-12-06T12:00:00.000Z", "changes_since": "2026-12-06T11:59:00.000Z", "changes_version": 1},
		map[string]any{"t": "box", "id": 11, "account_id": 1, "kind": "imbox", "name": "Imbox"},
		map[string]any{"t": "box", "id": 12, "account_id": 1, "kind": "feedbox", "name": "The Feed"},
		map[string]any{"t": "folder", "id": 88, "name": "Finance"},
		map[string]any{"t": "posting", "id": 1009, "account_id": 1, "box_id": 11, "box_kind": "imbox", "topic_id": 5009, "kind": "topic", "name": "Archive Thread", "seen": true, "active_at": "2026-12-05T10:00:00Z", "folder_ids": []int64{88}},
		map[string]any{"t": "entry", "id": 7009, "topic_id": 5009, "account_id": 1, "kind": "message", "subject": "Archive Thread", "content": "<p>From archive</p>", "created_at": "2026-12-05T10:00:00Z"},
		map[string]any{"t": "footer", "posting_count": 1, "entry_count": 1},
	})

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/exports/1.ndjson.gz" {
			archiveDownloadCalls.Add(1)
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(archiveBytes)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case "/sync/snapshot.json":
			_, _ = w.Write([]byte(`{"server_time":"2026-12-06T12:00:00.000Z","changes_since":"2026-12-06T11:59:00.000Z","changes_version":1,"identity":{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"}},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active","user_id":10,"contact_id":100,"owned":true}],"boxes":[{"id":11,"account_id":1,"kind":"imbox","name":"Imbox"},{"id":12,"account_id":1,"kind":"feedbox","name":"The Feed"}],"folders":[{"id":77,"name":"Receipt"},{"id":88,"name":"Finance"}],"clearances":{"items":[],"truncated":false}}`))
		case "/sync/boxes/11/postings.json":
			_, _ = w.Write([]byte(`{"box_id":11,"box_kind":"imbox","has_more":false,"postings":[{"id":1001,"account_id":1,"box_id":11,"box_kind":"imbox","topic_id":5001,"kind":"topic","name":"Imbox Hot","summary":"Hot","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","visible_entry_count":1,"folder_ids":[77],"creator":{"id":201,"name":"Bob","email_address":"bob@example.com"}}]}`))
		case "/sync/boxes/12/postings.json":
			_, _ = w.Write([]byte(`{"box_id":12,"box_kind":"feedbox","has_more":false,"postings":[{"id":1002,"account_id":1,"box_id":12,"box_kind":"feedbox","topic_id":5002,"kind":"topic","name":"Feed Issue","summary":"News","app_url":"https://app.hey.com/topics/5002","seen":false,"active_at":"2026-12-06T11:30:00Z","created_at":"2026-12-06T11:30:00Z","visible_entry_count":1,"creator":{"id":202,"name":"News","email_address":"news@example.com"}}]}`))
		case "/sync/folders/postings.json":
			_, _ = w.Write([]byte(`{"folder_ids":[77],"postings":[{"id":1001,"account_id":1,"box_id":11,"box_kind":"imbox","topic_id":5001,"kind":"topic","name":"Imbox Hot","summary":"Hot","app_url":"https://app.hey.com/topics/5001","active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","folder_ids":[77]}]}`))
		case "/sync/entries.json":
			_, _ = w.Write([]byte(`{"topics":[{"topic_id":5001,"account_id":1,"complete":true,"entries":[{"id":7001,"topic_id":5001,"account_id":1,"kind":"message","subject":"Imbox Hot","content":"<p>Hot body</p>","created_at":"2026-12-06T12:00:00Z"}]},{"topic_id":5002,"account_id":1,"complete":true,"entries":[{"id":7002,"topic_id":5002,"account_id":1,"kind":"message","subject":"Feed Issue","content":"<p>Feed offline readable</p>","created_at":"2026-12-06T11:30:00Z"}]}]}`))
		case "/sync/exports.json":
			if forbidExports.Load() {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":1,"status":"processed","download_url":"%s/exports/1.ndjson.gz"}`, srv.URL)
		case "/sync/changes.json":
			_, _ = w.Write([]byte(`{"next_since":"2026-12-06T12:00:00.000Z","has_more":false}`))
		case "/postings/filings.json", "/postings/unfilings.json":
			w.WriteHeader(http.StatusNoContent)
		case "/postings/folders.json":
			w.WriteHeader(http.StatusCreated)
		case "/my/navigation.json", "/navigation.json":
			_, _ = w.Write([]byte(`{"items":[{"title":"Labels","icon":{"name":"folders"},"menu_items":[{"title":"Receipt","app_url":"/folders/77"},{"title":"Finance","app_url":"/folders/88"},{"title":"Urgent","app_url":"/folders/99"}]}]}`))
		default:
			if strings.HasPrefix(r.URL.Path, "/sync/exports/") {
				if forbidExports.Load() {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				_, _ = fmt.Fprintf(w, `{"id":1,"status":"processed","download_url":"%s/exports/1.ndjson.gz"}`, srv.URL)
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. CLI `hey sync --phase1-only --json` skips exports and hydrates Imbox + Feed + labels!
	testCmdSyncEnv(t)
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"sync", "--phase1-only", "--json", "--base-url", srv.URL})
	if err := root.Execute(); err != nil {
		t.Fatalf("hey sync --phase1-only failed: %v\noutput=%s", err, buf.String())
	}
	if archiveDownloadCalls.Load() != 0 {
		t.Fatalf("--phase1-only should not download Phase 2 archive, got %d downloads", archiveDownloadCalls.Load())
	}
	var resp output.Response
	if err := json.Unmarshal(buf.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal sync response: %v raw=%s", err, buf.String())
	}

	s, err := store.Open(t.Context(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	if folders, fErr := s.Folders(t.Context()); fErr != nil || len(folders) < 2 {
		t.Fatalf("expected folders persisted in SQLite, got %+v err=%v", folders, fErr)
	}
	if fids, fErr := s.PostingFolderIDs(t.Context(), 1001); fErr != nil || len(fids) != 1 || fids[0] != 77 {
		t.Fatalf("expected posting 1001 folder 77, got %v err=%v", fids, fErr)
	}
	if unhyd, _ := s.UnhydratedFromList(t.Context(), []int64{5002}); len(unhyd) != 0 {
		t.Fatalf("expected feedbox topic 5002 hydrated in Phase 1, got unhydrated=%v", unhyd)
	}

	// 2. Full two-phase sync via syncEngine resumes pending_export_id and imports archive postings + entries + folder associations!
	eng := newSyncEngine(s, rootSDK, sdk, authMgr, cfg)
	eng.core.ExportPollBase = time.Millisecond
	fastRes, err := eng.runFastSync(t.Context(), heybrain.FastSyncOptions{Full: false, Phase1Only: false})
	if err != nil {
		t.Fatalf("runFastSync Phase 2 failed: %v", err)
	}
	archiveImported = fastRes.ArchiveImported
	if !fastRes.UsedFastSync || !archiveImported {
		t.Fatalf("expected fast sync with ArchiveImported=true, got %+v", fastRes)
	}
	if p1009, ok, _ := s.PostingByTopicID(t.Context(), 5009); !ok || p1009.Subject != "Archive Thread" {
		t.Fatalf("expected archive posting 1009 in SQLite, got %+v ok=%v", p1009, ok)
	}

	// 3. CLI `hey sync --full --json` with 403 export fallback still succeeds cleanly!
	forbidExports.Store(true)
	root403 := newRootCmd()
	var buf403 bytes.Buffer
	root403.SetOut(&buf403)
	root403.SetErr(&buf403)
	root403.SetArgs([]string{"sync", "--full", "--json", "--base-url", srv.URL})
	if err := root403.Execute(); err != nil {
		t.Fatalf("hey sync with 403 export should fall back gracefully: %v\noutput=%s", err, buf403.String())
	}

	// 4. Label CLI write-throughs: create, add, remove update SQLite immediately!
	runLabelCmd := func(args ...string) {
		t.Helper()
		c := newRootCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(append(args, "--json", "--base-url", srv.URL))
		if err := c.Execute(); err != nil {
			t.Fatalf("hey %v failed: %v\n%s", args, err, out.String())
		}
	}
	runLabelCmd("label", "create", "Urgent", "1001")
	if fids, _ := s.PostingFolderIDs(t.Context(), 1001); len(fids) != 2 {
		t.Fatalf("expected Urgent (99) written through to posting 1001, got %v", fids)
	}
	runLabelCmd("label", "add", "1002", "--to", "99")
	if fids, _ := s.PostingFolderIDs(t.Context(), 1002); len(fids) != 1 || fids[0] != 99 {
		t.Fatalf("expected label 99 added to posting 1002 in SQLite, got %v", fids)
	}
	runLabelCmd("label", "remove", "1002", "--from", "99")
	if fids, _ := s.PostingFolderIDs(t.Context(), 1002); len(fids) != 0 {
		t.Fatalf("expected label 99 removed from posting 1002 in SQLite, got %v", fids)
	}
}
