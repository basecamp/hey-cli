package heybrain

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/basecamp/hey-cli/internal/store"
)

// boxWalkServer serves one Imbox (id 11) shared by two linked accounts, as HEY does:
// every account lists the same box ids, and filtered_account_id narrows a page to that
// account's postings. Unscoped, the Imbox's two pages hold both accounts' mail.
func boxWalkServer(t *testing.T, scopedReads *atomic.Int32) *httptest.Server {
	t.Helper()
	posting := func(id, accountID int64, subject string) string {
		return fmt.Sprintf(`{"id":%d,"account_id":%d,"box_id":11,"kind":"topic","name":%q,"app_url":"https://app.hey.com/topics/%d","active_at":"2026-12-01T10:00:00Z","created_at":"2026-12-01T10:00:00Z","visible_entry_count":1}`,
			id, accountID, subject, id+4000)
	}
	pages := map[string][]string{
		"1:":  {posting(1001, 1, "Quarterly planning notes")},
		"1:2": {posting(1003, 1, "Offsite hotel confirmation")},
		"2:":  {posting(1002, 2, "Dentist appointment on Thursday")},
		"2:2": {posting(1004, 2, "Your library books are due")},
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		account := r.URL.Query().Get("filtered_account_id")
		if account != "" && r.URL.Path == "/imbox.json" {
			scopedReads.Add(1)
		}
		switch r.URL.Path {
		case "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada Lovelace","primary_contact":{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Analytical Engines","purpose":"work","status":"active"},{"id":2,"name":"Ada Lovelace","purpose":"home","status":"active"}]}`))
		case "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox","posting_changes_url":"https://app.hey.com/boxes/11/postings/changes.json?since=2026-12-01T10%3A00%3A00Z&v=1"}]`))
		case "/imbox.json":
			page := r.URL.Query().Get("page")
			var postings []string
			for _, acc := range []string{"1", "2"} {
				if account == "" || account == acc {
					postings = append(postings, pages[acc+":"+page]...)
				}
			}
			next := ""
			if page == "" {
				next = fmt.Sprintf(`"next_history_url":"%s/imbox.json?page=2",`, srv.URL)
			}
			body := "[" + joinComma(postings) + "]"
			_, _ = fmt.Fprintf(w, `{"id":11,"kind":"imbox","name":"Imbox",%s"postings":%s}`, next, body)
		case "/boxes/11/postings/changes.json":
			_, _ = w.Write([]byte(`{"added":[],"updated":[],"deleted":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func joinComma(items []string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

// walkBoxHistory steps until the Imbox's history is read to its end.
func walkBoxHistory(t *testing.T, eng *Engine, accounts []int64) {
	t.Helper()
	for range 10 {
		box, ok, err := eng.store.BoxByID(t.Context(), 11)
		if err != nil || !ok {
			t.Fatalf("BoxByID: ok=%v err=%v", ok, err)
		}
		if box.FullySynced {
			return
		}
		if _, _, _, err := eng.syncer.Step(t.Context(), accounts, map[int64]bool{}); err != nil {
			t.Fatalf("Step: %v", err)
		}
	}
	t.Fatal("Imbox history never finished")
}

// storedImboxPostingIDs lists which of the four Imbox postings the store holds.
func storedImboxPostingIDs(t *testing.T, eng *Engine) []int64 {
	t.Helper()
	var ids []int64
	for _, id := range []int64{1001, 1002, 1003, 1004} {
		if _, ok, err := eng.store.PostingByID(t.Context(), id); err != nil {
			t.Fatalf("PostingByID(%d): %v", id, err)
		} else if ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func TestBoxHistoryIsWalkedOnceUnscopedForLinkedAccounts(t *testing.T) {
	var scopedReads atomic.Int32
	srv := boxWalkServer(t, &scopedReads)
	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")

	accounts, err := eng.syncer.VerifyAndBind(t.Context())
	if err != nil || len(accounts) != 2 {
		t.Fatalf("VerifyAndBind: accounts=%v err=%v", accounts, err)
	}
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes: %v", err)
	}
	walkBoxHistory(t, eng, accounts)

	if got := fmt.Sprint(storedImboxPostingIDs(t, eng)); got != "[1001 1002 1003 1004]" {
		t.Fatalf("expected both accounts' history, got %s", got)
	}
	if n := scopedReads.Load(); n != 0 {
		t.Fatalf("expected Imbox pages read without filtered_account_id, got %d scoped reads", n)
	}
	if p, _, err := eng.store.PostingByID(t.Context(), 1004); err != nil || p.AccountID != 2 {
		t.Fatalf("expected posting 1004 to keep account 2, got %d (err=%v)", p.AccountID, err)
	}
	if scope, _ := eng.store.GetMeta(t.Context(), metaBoxWalkScope); scope != boxWalkScopeAll {
		t.Fatalf("expected %s=%s, got %q", metaBoxWalkScope, boxWalkScopeAll, scope)
	}
}

func TestBoxWalkedPerAccountIsRewalkedUnscoped(t *testing.T) {
	var scopedReads atomic.Int32
	srv := boxWalkServer(t, &scopedReads)
	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")
	if _, err := eng.syncer.VerifyAndBind(t.Context()); err != nil {
		t.Fatalf("VerifyAndBind: %v", err)
	}

	// The store an earlier build left: the Imbox walked as account 1 only, and marked
	// fully synced at the end of that one account's history.
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), []int64{1}, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes as account 1: %v", err)
	}
	walkBoxHistory(t, eng, []int64{1})
	if got := fmt.Sprint(storedImboxPostingIDs(t, eng)); got != "[1001 1003]" {
		t.Fatalf("setup: expected account 1's history only, got %s", got)
	}

	accounts := []int64{1, 2}
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes: %v", err)
	}
	box, _, _ := eng.store.BoxByID(t.Context(), 11)
	if box.FullySynced || box.NextHistoryURL == "" {
		t.Fatalf("expected the Imbox reopened for a re-walk, got %+v", box)
	}
	walkBoxHistory(t, eng, accounts)

	if got := fmt.Sprint(storedImboxPostingIDs(t, eng)); got != "[1001 1002 1003 1004]" {
		t.Fatalf("expected the re-walk to add account 2's history, got %s", got)
	}

	// Recorded once, the re-walk is not repeated: the next discovery keeps the box synced.
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes again: %v", err)
	}
	if box, _, _ := eng.store.BoxByID(t.Context(), 11); !box.FullySynced {
		t.Fatalf("expected the Imbox to stay fully synced, got %+v", box)
	}
}

// syncedTwoAccountEngine is an engine whose store holds both accounts' Imbox history.
func syncedTwoAccountEngine(t *testing.T) *Engine {
	t.Helper()
	var scopedReads atomic.Int32
	srv := boxWalkServer(t, &scopedReads)
	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")
	accounts, err := eng.syncer.VerifyAndBind(t.Context())
	if err != nil {
		t.Fatalf("VerifyAndBind: %v", err)
	}
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes: %v", err)
	}
	walkBoxHistory(t, eng, accounts)
	eng.identityVerified.Store(true)
	return eng
}

func listedImbox(ctx context.Context, t *testing.T, eng *Engine) string {
	t.Helper()
	box, err := eng.ListBox(ctx, "imbox", 50, 0)
	if err != nil {
		t.Fatalf("ListBox: %v", err)
	}
	ids := make([]int64, len(box.Items))
	for i, p := range box.Items {
		ids[i] = p.ID
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if box.TotalCount != len(ids) {
		t.Fatalf("total_count %d for %d items", box.TotalCount, len(ids))
	}
	return fmt.Sprint(ids)
}

func TestStoreSyncsEveryAccountWhateverTheCLIIsSetTo(t *testing.T) {
	var scopedReads atomic.Int32
	srv := boxWalkServer(t, &scopedReads)
	eng := openTestEngine(t, srv.URL, nil)
	_ = eng.LoginWithToken("tok")
	eng.syncer.AccountID = "2"

	accounts, err := eng.syncer.VerifyAndBind(t.Context())
	if err != nil {
		t.Fatalf("VerifyAndBind: %v", err)
	}
	if fmt.Sprint(accounts) != "[1 2]" {
		t.Fatalf("expected the store to sync both accounts, got %v", accounts)
	}
	if _, err := eng.syncer.DiscoverAndRefreshBoxes(t.Context(), accounts, false); err != nil {
		t.Fatalf("DiscoverAndRefreshBoxes: %v", err)
	}
	walkBoxHistory(t, eng, accounts)
	if got := fmt.Sprint(storedImboxPostingIDs(t, eng)); got != "[1001 1002 1003 1004]" {
		t.Fatalf("expected both accounts' history, got %s", got)
	}
}

func TestLocalReadsServeOneAccountOrAll(t *testing.T) {
	eng := syncedTwoAccountEngine(t)
	ctx := t.Context()

	if got := listedImbox(ctx, t, eng); got != "[1001 1002 1003 1004]" {
		t.Fatalf("all accounts: got %s", got)
	}
	if got := listedImbox(WithAccount(ctx, 2), t, eng); got != "[1002 1004]" {
		t.Fatalf("account 2: got %s", got)
	}

	// Set to account 1, reads default to it; a request can still ask for all.
	eng.cfg.AccountID = "1"
	if got := listedImbox(ctx, t, eng); got != "[1001 1003]" {
		t.Fatalf("configured account 1: got %s", got)
	}
	if got := listedImbox(WithAccount(ctx, 0), t, eng); got != "[1001 1002 1003 1004]" {
		t.Fatalf("all accounts while set to account 1: got %s", got)
	}

	state, err := eng.GetImboxState(WithAccount(ctx, 2))
	if err != nil {
		t.Fatalf("GetImboxState: %v", err)
	}
	if state.LocalCount != 2 {
		t.Fatalf("account 2 local count: got %d", state.LocalCount)
	}
	found, err := eng.Search(WithAccount(ctx, 2), "library", 10)
	if err != nil || len(found) != 1 || found[0].ID != 1004 {
		t.Fatalf("account 2 search for library: %+v err=%v", found, err)
	}
	if found, _ := eng.Search(WithAccount(ctx, 1), "library", 10); len(found) != 0 {
		t.Fatalf("account 1 search for library should find nothing, got %+v", found)
	}
}

func TestListAccountsCountsEachAccountsLocalMail(t *testing.T) {
	eng := syncedTwoAccountEngine(t)
	accounts, err := eng.ListAccounts(WithAccount(t.Context(), 2))
	if err != nil {
		t.Fatalf("ListAccounts: %v", err)
	}
	got := fmt.Sprintf("%+v", accounts)
	want := "[{ID:1 Name:Analytical Engines Purpose:work Status:active Selected:false LocalCount:2} {ID:2 Name:Ada Lovelace Purpose:home Status:active Selected:true LocalCount:2}]"
	if got != want {
		t.Fatalf("ListAccounts:\n got %s\nwant %s", got, want)
	}
}

func TestWatchKeepsASharedBoxUnscoped(t *testing.T) {
	eng := syncedTwoAccountEngine(t)
	// A row an older per-account sync left behind names one account.
	if err := eng.store.UpsertBoxes(t.Context(), []store.BoxRecord{{ID: 11, AccountID: 2, Kind: "imbox", Name: "Imbox"}}); err != nil {
		t.Fatalf("UpsertBoxes: %v", err)
	}
	watched, err := eng.discoverWatchedBoxes(t.Context())
	if err != nil {
		t.Fatalf("discoverWatchedBoxes: %v", err)
	}
	if watched[11] == nil || watched[11].AccountID != 0 {
		t.Fatalf("expected the shared Imbox watched unscoped, got %+v", watched[11])
	}
}
