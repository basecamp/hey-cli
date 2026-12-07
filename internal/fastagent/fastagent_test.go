package fastagent_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/basecamp/hey-cli/internal/fastagent"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/synthetic"
)

type recordingExecutor struct {
	mu    sync.Mutex
	specs []fastagent.MutationSpec
	seq   int64
}

func (r *recordingExecutor) ExecuteMutation(_ context.Context, spec fastagent.MutationSpec) (fastagent.MutationExecResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.specs = append(r.specs, spec)
	res := fastagent.MutationExecResult{
		OutboxID:   r.seq,
		ClientOpID: fmt.Sprintf("op-test-%d", r.seq),
	}
	if spec.Kind == "label_create" {
		res.TempFolderID = -r.seq
	}
	return res, nil
}

func (r *recordingExecutor) last() fastagent.MutationSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.specs[len(r.specs)-1]
}

func openSmallTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mail.db")
	st, err := store.Open(t.Context(), store.Options{DBPath: dbPath, AvatarsDir: filepath.Join(dir, "avatars")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	err = st.WithWriteTx(t.Context(), func(tx *sql.Tx) error {
		stmts := []string{
			`INSERT INTO boxes(id, account_id, kind, name) VALUES
				(1, 1, 'imbox', 'Imbox'),
				(2, 1, 'feedbox', 'The Feed'),
				(3, 1, 'trailbox', 'Paper Trail'),
				(4, 1, 'laterbox', 'Reply Later'),
				(5, 1, 'asidebox', 'Set Aside')`,
			`INSERT INTO folders(id, name) VALUES (10, 'Receipts'), (11, 'Projects')`,
			`INSERT INTO contacts(id, account_id, name, email_address) VALUES
				(201, 1, 'LedgerFlow Billing', 'notifications@ledger-flow.example.com'),
				(202, 1, 'Alex Rivera', 'alex@example.org'),
				(203, 1, 'Weekly Tech Brief', 'digest@weekly-brief.example.net')`,
			`INSERT INTO postings(id, account_id, box_id, box_kind, topic_id, kind, subject, summary, sender_name, sender_email, sender_contact_id, seen, bubbled_up, active_at, created_at, entry_count, has_attachments, hydrated) VALUES
				(1001, 1, 1, 'imbox', 5001, 'topic', 'Invoice #10421 Ready', 'Monthly statement attached', 'LedgerFlow Billing', 'notifications@ledger-flow.example.com', 201, 0, 0, '2026-12-06T12:00:00Z', '2026-12-06T12:00:00Z', 1, 1, 1),
				(1002, 1, 1, 'imbox', 5002, 'topic', 'API Migration Review', 'Please check the API rollout notes', 'Alex Rivera', 'alex@example.org', 202, 1, 0, '2026-12-06T11:00:00Z', '2026-12-06T11:00:00Z', 2, 0, 1),
				(1003, 1, 2, 'feedbox', 5003, 'topic', 'Issue #42: Distributed Systems', 'Weekly curated links', 'Weekly Tech Brief', 'digest@weekly-brief.example.net', 203, 0, 0, '2026-12-06T10:00:00Z', '2026-12-06T10:00:00Z', 1, 0, 1)`,
			`INSERT INTO entries(id, topic_id, account_id, kind, sender_name, sender_email, subject, body_html, body_text, created_at, has_body) VALUES
				(7001, 5001, 1, 'message', 'LedgerFlow Billing', 'notifications@ledger-flow.example.com', 'Invoice #10421 Ready', '<figure data-trix-attachment="{&quot;filename&quot;:&quot;invoice.pdf&quot;}"></figure>', 'Your monthly invoice #10421 is ready for review. Total due is $125.00. [Attachment: invoice.pdf (24000 bytes)]', '2026-12-06T12:00:00Z', 1),
				(7002, 5002, 1, 'message', 'Alex Rivera', 'alex@example.org', 'API Migration Review', '<p>Can we finalize the rollout tomorrow?</p>', 'Can we finalize the rollout tomorrow? Let me know if the staging metrics look clean.', '2026-12-06T11:00:00Z', 1),
				(7003, 5003, 1, 'message', 'Weekly Tech Brief', 'digest@weekly-brief.example.net', 'Issue #42: Distributed Systems', '<p>Top picks this week</p>', 'Weekly curated links on consensus protocols and storage engines.', '2026-12-06T10:00:00Z', 1)`,
			`INSERT INTO posting_folders(posting_id, folder_id) VALUES (1001, 10)`,
			`INSERT INTO clearances(id, account_id, topic_id, sender_name, sender_email, subject, summary, created_at) VALUES
				(901, 1, 6001, 'ParcelHub Tracking', 'updates@parcel-hub.example.org', 'Order #88412 Shipped', 'Your package is on the way', '2026-12-06T09:00:00Z'),
				(902, 1, 6002, 'Cold Sales Bot', 'pitch@outbound-sales.example.net', 'Quick 15 min chat', 'Boost your pipeline today', '2026-12-06T08:00:00Z')`,
			`INSERT INTO mail_fts(rowid, topic_id, subject, sender, summary, body) VALUES
				(5001, 5001, 'Invoice #10421 Ready', 'LedgerFlow Billing notifications@ledger-flow.example.com', 'Monthly statement attached', 'Your monthly invoice #10421 is ready for review. Total due is $125.00. Attachment invoice.pdf'),
				(5002, 5002, 'API Migration Review', 'Alex Rivera alex@example.org', 'Please check the API rollout notes', 'Can we finalize the rollout tomorrow? Let me know if the staging metrics look clean.'),
				(5003, 5003, 'Issue #42: Distributed Systems', 'Weekly Tech Brief digest@weekly-brief.example.net', 'Weekly curated links', 'Weekly curated links on consensus protocols and storage engines.')`,
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(t.Context(), s); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	readDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readDB.Close() })
	return readDB
}

func TestTier0TriageLabelsScreenerQueriesAndDraftReply(t *testing.T) {
	readDB := openSmallTestDB(t)
	exec := &recordingExecutor{}
	ag := fastagent.New(readDB, exec, "")

	baseCtx := fastagent.TurnContext{
		SelectedPostingID: 1001,
		SelectedTopicID:   5001,
		SelectedSubject:   "Invoice #10421 Ready",
		SelectedSender:    "LedgerFlow Billing",
		SelectedBoxKind:   "imbox",
		AvailableLabels:   []fastagent.LabelRef{{ID: 10, Name: "Receipts"}, {ID: 11, Name: "Projects"}},
	}

	t.Run("archive moves to trailbox with undo and link", func(t *testing.T) {
		resp := ag.Turn(t.Context(), fastagent.TurnRequest{
			Prompt:  "archive",
			Context: baseCtx,
			Execute: true,
		})
		if !resp.OK || resp.Tier != 0 || resp.Escalate {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		if len(resp.Actions) != 1 || resp.Actions[0].Type != "move" || resp.Actions[0].Target != "trailbox" || !resp.Actions[0].Executed {
			t.Fatalf("unexpected actions: %+v", resp.Actions)
		}
		if resp.Actions[0].Undo == nil || resp.Actions[0].Undo.UndoAction != "move" || resp.Actions[0].Undo.PreviousBoxKind != "imbox" {
			t.Fatalf("missing undo metadata: %+v", resp.Actions[0].Undo)
		}
		if !strings.Contains(resp.Answer, "hey://posting/1001") {
			t.Fatalf("expected clickable hey://posting/1001 link, got %q", resp.Answer)
		}
		if !strings.Contains(resp.HeyActionsMarkdown, "```hey-actions") {
			t.Fatalf("expected hey-actions block, got %q", resp.HeyActionsMarkdown)
		}
		if exec.last().Kind != "move" || exec.last().TargetBoxKind != "trailbox" {
			t.Fatalf("unexpected recorded mutation: %+v", exec.last())
		}
	})

	t.Run("move to reply later and set aside and mark unread", func(t *testing.T) {
		for _, tc := range []struct {
			prompt   string
			wantType string
			wantBox  string
		}{
			{"move to reply later", "move", "laterbox"},
			{"set aside", "move", "asidebox"},
			{"send to the feed", "move", "feedbox"},
			{"mark unread", "mark_unseen", ""},
			{"mark read", "mark_seen", ""},
			{"trash", "trash", ""},
		} {
			resp := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: tc.prompt, Context: baseCtx, Execute: true})
			if !resp.OK || resp.Tier != 0 || len(resp.Actions) != 1 {
				t.Fatalf("%q failed: %+v", tc.prompt, resp)
			}
			if resp.Actions[0].Type != tc.wantType || resp.Actions[0].Target != tc.wantBox {
				t.Fatalf("%q got type=%s target=%s, want %s/%s", tc.prompt, resp.Actions[0].Type, resp.Actions[0].Target, tc.wantType, tc.wantBox)
			}
		}

		moveFrom := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "move emails from ledgerflow to feed", Execute: true})
		if !moveFrom.OK || moveFrom.Tier != 0 || len(moveFrom.Actions) != 1 || moveFrom.Actions[0].Type != "move" || moveFrom.Actions[0].Target != "feedbox" || moveFrom.Actions[0].PostingID != 1001 {
			t.Fatalf("move emails from ledgerflow to feed failed: %+v", moveFrom)
		}
	})

	t.Run("bubble up and pop bubble", func(t *testing.T) {
		resp := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "bubble up tomorrow", Context: baseCtx, Execute: true})
		if !resp.OK || resp.Tier != 0 || len(resp.Actions) != 1 || resp.Actions[0].Type != "bubble_up" || resp.Actions[0].When != "tomorrow" {
			t.Fatalf("bubble up failed: %+v", resp)
		}
		if resp.Actions[0].Undo == nil || resp.Actions[0].Undo.UndoAction != "pop_bubble" {
			t.Fatalf("expected pop_bubble undo: %+v", resp.Actions[0].Undo)
		}

		pop := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "pop bubble", Context: baseCtx, Execute: true})
		if !pop.OK || pop.Tier != 0 || len(pop.Actions) != 1 || pop.Actions[0].Type != "pop_bubble" {
			t.Fatalf("pop bubble failed: %+v", pop)
		}
	})

	t.Run("add existing case-insensitive label and create new label and remove label", func(t *testing.T) {
		addExisting := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "add label projects", Context: baseCtx, Execute: true})
		if !addExisting.OK || len(addExisting.Actions) != 1 || addExisting.Actions[0].LabelID != 11 || addExisting.Actions[0].Label != "Projects" {
			t.Fatalf("add existing label failed: %+v", addExisting)
		}
		if exec.last().Kind != "label_add" || exec.last().FolderID != 11 {
			t.Fatalf("expected label_add folder 11, got %+v", exec.last())
		}

		addNew := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "add label Taxes", Context: baseCtx, Execute: true})
		if !addNew.OK || len(addNew.Actions) != 1 || addNew.Actions[0].Label != "Taxes" || addNew.Actions[0].LabelID >= 0 {
			t.Fatalf("add new label failed: %+v", addNew)
		}
		if exec.last().Kind != "label_create" || exec.last().Name != "Taxes" {
			t.Fatalf("expected label_create Taxes, got %+v", exec.last())
		}

		rem := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "remove label receipts", Context: baseCtx, Execute: true})
		if !rem.OK || len(rem.Actions) != 1 || rem.Actions[0].Type != "unlabel" || rem.Actions[0].LabelID != 10 {
			t.Fatalf("remove label failed: %+v", rem)
		}
	})

	t.Run("screener approve and deny", func(t *testing.T) {
		app := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "approve ParcelHub to paper trail", Execute: true})
		if !app.OK || len(app.Actions) != 1 || app.Actions[0].Type != "screen" || app.Actions[0].ClearanceID != 901 || app.Actions[0].Target != "trailbox" {
			t.Fatalf("screener approve failed: %+v", app)
		}
		if exec.last().Kind != "screen" || exec.last().Decision != "approved" || exec.last().TargetBoxKind != "trailbox" {
			t.Fatalf("unexpected screener mutation: %+v", exec.last())
		}

		deny := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "block Cold Sales Bot", Execute: true})
		if !deny.OK || len(deny.Actions) != 1 || deny.Actions[0].Type != "screen" || deny.Actions[0].ClearanceID != 902 || deny.Actions[0].Target != "deny" {
			t.Fatalf("screener deny failed: %+v", deny)
		}
	})

	t.Run("fast queries, summarize, open, draft reply", func(t *testing.T) {
		for _, q := range []string{
			"unread",
			"unread from ledgerflow",
			"emails from alex@example.org",
			"pdfs from ledgerflow",
			"find rollout in imbox",
			"open feed",
		} {
			resp := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: q})
			if !resp.OK || resp.Tier != 0 || len(resp.Matches) == 0 {
				t.Fatalf("query %q expected Tier 0 matches, got %+v", q, resp)
			}
		}

		sum := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "summarize thread", Context: baseCtx})
		if !sum.OK || sum.Tier != 0 || !strings.Contains(sum.Answer, "$125.00") {
			t.Fatalf("summarize failed: %+v", sum)
		}

		dr := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "draft reply saying Thanks, I got the invoice.", Context: baseCtx})
		if !dr.OK || dr.Tier != 0 || len(dr.Actions) != 1 || dr.Actions[0].Type != "draft_reply" || dr.Actions[0].Body != "Thanks, I got the invoice." {
			t.Fatalf("draft reply failed: %+v", dr)
		}

		quick := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "reply yes", Context: baseCtx})
		if !quick.OK || quick.Tier != 0 || len(quick.Actions) != 1 || quick.Actions[0].Type != "draft_reply" {
			t.Fatalf("quick reply failed: %+v", quick)
		}

		willDo := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "reply will do", Context: baseCtx})
		if !willDo.OK || willDo.Tier != 0 || len(willDo.Actions) != 1 || willDo.Actions[0].Type != "draft_reply" || willDo.Actions[0].Body != "Will do, thanks!" {
			t.Fatalf("reply will do failed: %+v", willDo)
		}

		convReply := ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "reply to Alex about tomorrow", Context: baseCtx})
		if !convReply.OK || !convReply.Escalate || convReply.Tier == 0 || len(convReply.Actions) != 0 {
			t.Fatalf("conversational reply should escalate rather than become a literal Tier 0 draft: %+v", convReply)
		}
	})
}

func TestTier1MockLocalLLMAndTier2Escalation(t *testing.T) {
	readDB := openSmallTestDB(t)
	exec := &recordingExecutor{}

	var callCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		callCount.Add(1)
		var reqBody struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		userMsg := ""
		if len(reqBody.Messages) > 0 {
			userMsg = reqBody.Messages[len(reqBody.Messages)-1].Content
		}

		var content string
		switch {
		case strings.Contains(userMsg, "clean up this invoice notification"):
			content = `{"escalate":false,"answer":"Moved [Invoice #10421 Ready](hey://posting/1001) to Paper Trail and tagged **Receipts**.","actions":[{"type":"move","posting_id":1001,"target":"trailbox"},{"type":"label","posting_id":1001,"label":"Receipts"}]}`
		case strings.Contains(userMsg, "Search:"):
			content = `{"escalate":false,"summary":"Searching for consensus and rollout discussions","queries":["consensus OR rollout"],"sender_hints":[],"box_kind":"","date_from":"","date_to":"","has_attachments":false}`
		case strings.Contains(userMsg, "Items:"):
			content = `{"summary":"Classified","decisions":[{"clearance_id":999,"decision":"feedbox","confidence":"high","reason":"Curated tech digest"}]}`
		default:
			content = `{"escalate":true,"escalate_reason":"Needs deep multi-thread analysis"}`
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": content}},
			},
		})
	}))
	defer srv.Close()

	// Test inactive status file + unreachable Ollama fast failover first (< 25ms, no HEY_LOCAL_LLM_URL).
	inactiveStatus := filepath.Join(t.TempDir(), "status.json")
	_ = os.WriteFile(inactiveStatus, []byte(`{"best":"inkling","models":{"inkling":{"kind":"text","unit":"inactive","endpoint":"http://127.0.0.1:11440/v1"}}}`), 0o600)
	t.Setenv("OMARCHY_AGENT_LOCAL_STATUS", inactiveStatus)
	t.Setenv("HEY_LOCAL_LLM_URL", "")

	agOffline := fastagent.New(readDB, exec, "")
	t0 := time.Now()
	escResp := agOffline.Turn(t.Context(), fastagent.TurnRequest{
		Prompt: "What did Alex Rivera say about the staging metrics and rollout?",
		Context: fastagent.TurnContext{
			SelectedPostingID: 1002,
			SelectedTopicID:   5002,
		},
	})
	if !escResp.OK || !escResp.Escalate || escResp.Tier != 2 {
		t.Fatalf("expected Tier 2 escalation when Tier 1 inactive, got %+v", escResp)
	}
	if escResp.Context == nil || len(escResp.Context.FTSMatches) == 0 || len(escResp.Context.MatchingContacts) == 0 || escResp.Context.SelectedThread == "" {
		t.Fatalf("expected populated PreInjectedContext on Tier 2 escalation, got %+v", escResp.Context)
	}
	// Repeat call hits cached probe (< 5ms).
	t1 := time.Now()
	_ = agOffline.Turn(t.Context(), fastagent.TurnRequest{Prompt: "What did Alex say about rollout?"})
	if time.Since(t1) > 25*time.Millisecond {
		t.Fatalf("cached offline Tier 1 failover too slow: %v (first=%v)", time.Since(t1), time.Since(t0))
	}

	// Now enable mock Tier 1 via HEY_LOCAL_LLM_URL.
	t.Setenv("HEY_LOCAL_LLM_URL", srv.URL)
	ag := fastagent.New(readDB, exec, "")

	// 1. Ambiguous NLU handled by Tier 1 -> executed with undo metadata.
	nluResp := ag.Turn(t.Context(), fastagent.TurnRequest{
		Prompt: "clean up this invoice notification",
		Context: fastagent.TurnContext{
			SelectedPostingID: 1001,
			SelectedTopicID:   5001,
		},
		Execute: true,
	})
	if !nluResp.OK || nluResp.Tier != 1 || nluResp.Escalate || len(nluResp.Actions) != 2 {
		t.Fatalf("expected Tier 1 NLU actions, got %+v", nluResp)
	}
	if !nluResp.Actions[0].Executed || nluResp.Actions[0].Undo == nil || nluResp.Actions[0].Undo.PreviousBoxKind != "imbox" {
		t.Fatalf("expected executed Tier 1 action with undo, got %+v", nluResp.Actions[0])
	}

	// 2. Tier 1 conceptual search expansion.
	sResp := ag.Search(t.Context(), fastagent.SearchRequest{
		Query:    "posts discussing raft or paxos",
		UseTier1: true,
	})
	if !sResp.OK || sResp.Tier != 1 || len(sResp.PostingIDs) == 0 {
		t.Fatalf("expected Tier 1 conceptual search hits, got %+v", sResp)
	}

	// 3. Tier 1 Screener refinement for unfamiliar sender.
	scrResp := ag.Screen(t.Context(), fastagent.ScreenRequest{
		UseTier1: true,
		Items: []fastagent.ScreenItem{
			{ClearanceID: 999, SenderName: "Tech Pulse", SenderEmail: "hello@techpulse.example.com", Subject: "Edition 9", Body: "Curated tech notes"},
		},
	})
	if !scrResp.OK || scrResp.Tier != 1 || len(scrResp.Decisions) != 1 || scrResp.Decisions[0].Decision != "feedbox" {
		t.Fatalf("expected Tier 1 screener feedbox decision, got %+v", scrResp)
	}

	// 4. Tier 1 signals escalate:true -> returns Tier 2 with pre-injected context.
	escT1 := ag.Turn(t.Context(), fastagent.TurnRequest{
		Prompt: "cross-reference Alex Rivera rollout schedule against last quarter",
	})
	if !escT1.OK || !escT1.Escalate || escT1.Tier != 2 || escT1.Context == nil || len(escT1.Context.FTSMatches) == 0 {
		t.Fatalf("expected Tier 1 -> Tier 2 escalation with pre-injected context, got %+v", escT1)
	}
	if callCount.Load() < 4 {
		t.Fatalf("expected mock Tier 1 called >=4 times, got %d", callCount.Load())
	}
}

func Test10kSyntheticLatencyVerification(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "synthetic_10k.db")
	stats, err := synthetic.ExportSQLiteContext(t.Context(), dbPath, synthetic.Config{
		Count:      10000,
		Seed:       synthetic.DefaultSeed,
		AvatarsDir: filepath.Join(dir, "avatars"),
	})
	if err != nil {
		t.Fatalf("ExportSQLiteContext(10000): %v", err)
	}
	if stats.PostingCount != 10000 {
		t.Fatalf("expected 10000 postings, got %d", stats.PostingCount)
	}

	readDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readDB.Close() }()

	var sampleID, sampleTopicID int64
	var sampleSubject, sampleSender, sampleBox string
	if err := readDB.QueryRowContext(t.Context(), `
		SELECT id, topic_id, subject, sender_name, box_kind
		FROM postings WHERE box_kind = 'imbox' LIMIT 1
	`).Scan(&sampleID, &sampleTopicID, &sampleSubject, &sampleSender, &sampleBox); err != nil {
		t.Fatal(err)
	}

	exec := &recordingExecutor{}
	ag := fastagent.New(readDB, exec, "")
	turnCtx := fastagent.TurnContext{
		SelectedPostingID: sampleID,
		SelectedTopicID:   sampleTopicID,
		SelectedSubject:   sampleSubject,
		SelectedSender:    sampleSender,
		SelectedBoxKind:   sampleBox,
		AvailableLabels:   []fastagent.LabelRef{{ID: 1, Name: "Receipts"}, {ID: 2, Name: "Finance"}},
	}

	// Warm up SQLite page cache.
	_ = ag.Turn(t.Context(), fastagent.TurnRequest{Prompt: "archive", Context: turnCtx})
	_ = ag.Search(t.Context(), fastagent.SearchRequest{Query: "invoice", Limit: 25})

	// 1. Tier 0 triage latency on 10k DB: p50 <= 10ms, p95 <= 25ms.
	triagePrompts := []string{"archive", "mark unread", "add label Receipts", "bubble up tomorrow", "move to reply later"}
	triageLat := make([]float64, 0, 30)
	for i := 0; i < 30; i++ {
		t0 := time.Now()
		resp := ag.Turn(t.Context(), fastagent.TurnRequest{
			Prompt:  triagePrompts[i%len(triagePrompts)],
			Context: turnCtx,
			Execute: true,
		})
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		if !resp.OK || resp.Tier != 0 {
			t.Fatalf("triage failed at iter %d: %+v", i, resp)
		}
		triageLat = append(triageLat, ms)
	}
	p50Triage, p95Triage := percentiles(triageLat)
	t.Logf("10k Tier 0 triage: p50=%.2fms p95=%.2fms", p50Triage, p95Triage)
	if !raceDetectorEnabled && (p50Triage > 10.0 || p95Triage > 25.0) {
		t.Fatalf("Tier 0 triage exceeded latency budget (p50=%.2fms<=10, p95=%.2fms<=25)", p50Triage, p95Triage)
	}

	// 2. Tier 0 search latency on 10k DB: p50 <= 15ms, p95 <= 40ms.
	searchQueries := []string{
		"invoice",
		"unread from ledger-flow",
		"pdfs from ledger-flow",
		"shipment in imbox",
		"in feed",
		"quarterly budget",
	}
	searchLat := make([]float64, 0, 30)
	byQuery := make(map[string][]float64, len(searchQueries))
	for i := 0; i < 30; i++ {
		q := searchQueries[i%len(searchQueries)]
		t0 := time.Now()
		sr := ag.Search(t.Context(), fastagent.SearchRequest{
			Query: q,
			Limit: 30,
		})
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		if !sr.OK || sr.Tier != 0 || len(sr.PostingIDs) == 0 {
			t.Fatalf("search %q failed at iter %d: %+v", q, i, sr)
		}
		searchLat = append(searchLat, ms)
		byQuery[q] = append(byQuery[q], ms)
	}
	for _, q := range searchQueries {
		qp50, qp95 := percentiles(byQuery[q])
		t.Logf("  query %q: p50=%.2fms p95=%.2fms (samples=%v)", q, qp50, qp95, byQuery[q])
	}
	p50Search, p95Search := percentiles(searchLat)
	t.Logf("10k Tier 0 search: p50=%.2fms p95=%.2fms", p50Search, p95Search)
	if !raceDetectorEnabled && (p50Search > 15.0 || p95Search > 25.0) {
		t.Fatalf("Tier 0 search exceeded latency budget (p50=%.2fms<=15, p95=%.2fms<=25)", p50Search, p95Search)
	}
	_, invoiceP95 := percentiles(byQuery["invoice"])
	if !raceDetectorEnabled && invoiceP95 > 15.0 {
		t.Fatalf("broad query \"invoice\" exceeded latency budget (p95=%.2fms<=15)", invoiceP95)
	}

	// 3. Tier 1 mock HTTP keep-alive round-trip: p50 <= 250ms.
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"escalate\":false,\"answer\":\"Done\",\"actions\":[{\"type\":\"mark_seen\",\"posting_id\":` + fmt.Sprintf("%d", sampleID) + `}]}"}}]}`))
	}))
	defer mockLLM.Close()

	agT1 := fastagent.New(readDB, exec, mockLLM.URL)
	t1Lat := make([]float64, 0, 15)
	for i := 0; i < 15; i++ {
		t0 := time.Now()
		resp := agT1.Turn(t.Context(), fastagent.TurnRequest{
			Prompt:  "do something clever with this notification",
			Context: turnCtx,
		})
		ms := float64(time.Since(t0).Microseconds()) / 1000.0
		if !resp.OK || resp.Tier != 1 {
			t.Fatalf("Tier 1 mock failed: %+v", resp)
		}
		t1Lat = append(t1Lat, ms)
	}
	p50T1, p95T1 := percentiles(t1Lat)
	t.Logf("10k Tier 1 mock round-trip: p50=%.2fms p95=%.2fms", p50T1, p95T1)
	if p50T1 > 250.0 {
		t.Fatalf("Tier 1 mock exceeded p50 latency budget (%.2fms > 250ms)", p50T1)
	}
}

func percentiles(vals []float64) (p50, p95 float64) {
	cp := append([]float64(nil), vals...)
	slices.Sort(cp)
	if len(cp) == 0 {
		return 0, 0
	}
	p50 = cp[len(cp)/2]
	idx95 := int(float64(len(cp)-1) * 0.95)
	p95 = cp[idx95]
	return p50, p95
}
