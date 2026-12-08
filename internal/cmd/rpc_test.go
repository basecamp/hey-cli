package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-cli/internal/store"
)

// testCmdSyncEnv isolates a command test's config, data, cache and credentials.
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

func TestRPCPersistentWorkerSyncsQueuesOfflineChangesAndShutsDown(t *testing.T) {
	var (
		serverOffline atomic.Bool
		seenCount     atomic.Int32
		movesCount    atomic.Int32
		sendCount     atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverOffline.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada Lovelace","primary_contact":{"id":100,"name":"Ada Lovelace","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"Ada Lovelace","email_address":"ada@example.com","default":true}]}`))
		case r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":13,"kind":"laterbox","name":"Reply Later"}]`))
		case r.URL.Path == "/imbox.json":
			_, _ = w.Write([]byte(`{"id":11,"kind":"imbox","name":"Imbox","postings":[{"id":1001,"account_id":1,"box_id":11,"kind":"topic","name":"Quarterly planning notes","summary":"Draft numbers attached","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","visible_entry_count":1,"creator":{"id":201,"name":"Grace Hopper","email_address":"grace@example.com"}}]}`))
		case r.URL.Path == "/laterbox.json", r.URL.Path == "/reply_later.json":
			_, _ = w.Write([]byte(`{"id":13,"kind":"laterbox","name":"Reply Later","postings":[]}`))
		case r.URL.Path == "/clearances.json":
			_, _ = w.Write([]byte(`{"pending_clearances_count":0,"clearances":[]}`))
		case r.URL.Path == "/topics/5001/entries.json":
			_, _ = w.Write([]byte(`[{"id":7001,"topic_id":5001,"kind":"message","created_at":"2026-12-06T12:00:00Z"}]`))
		case r.URL.Path == "/messages/7001.json":
			_, _ = w.Write([]byte(`{"id":7001,"topic_id":5001,"subject":"Quarterly planning notes","content":"<p>The draft numbers are in the sheet.</p>","created_at":"2026-12-06T12:00:00Z"}`))
		case (r.URL.Path == "/postings/seen.json" || r.URL.Path == "/postings/unseen.json") && r.Method == http.MethodPost:
			seenCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/postings/moves.json" && r.Method == http.MethodPost:
			movesCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/messages.json" && r.Method == http.MethodPost:
			sendCount.Add(1)
			_, _ = w.Write([]byte(`{"id":8805,"topic_id":6605,"delayed":false}`))
		case r.URL.Path == "/contacts.json":
			_, _ = w.Write([]byte(`[{"id":201,"name":"Grace Hopper","email_address":"grace@example.com"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	testCmdSyncEnv(t)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
	}()

	root := newRootCmd()
	root.SetIn(inR)
	root.SetOut(outW)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"rpc", "--json", "--base-url", srv.URL})

	execErrCh := make(chan error, 1)
	go func() {
		err := root.Execute()
		_ = outW.Close()
		execErrCh <- err
	}()

	type rpcMsg struct {
		Event  string          `json:"event"`
		Kind   string          `json:"kind"`
		Reason string          `json:"reason"`
		ID     json.RawMessage `json:"id"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *rpcErrorBody   `json:"error"`
		Data   json.RawMessage `json:"data"`
	}

	var (
		mu     sync.Mutex
		events []rpcMsg
		resps  = make(map[string]rpcMsg)
		notify = make(chan struct{}, 64)
	)
	go func() {
		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 64*1024), 4<<20)
		for scanner.Scan() {
			var msg rpcMsg
			if json.Unmarshal(scanner.Bytes(), &msg) != nil {
				continue
			}
			mu.Lock()
			if msg.Event != "" {
				events = append(events, msg)
			} else if len(msg.ID) > 0 {
				resps[strings.Trim(string(msg.ID), `"`)] = msg
			}
			mu.Unlock()
			select {
			case notify <- struct{}{}:
			default:
			}
		}
	}()

	waitEvent := func(evName string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			mu.Lock()
			for _, ev := range events {
				if ev.Event == evName {
					mu.Unlock()
					return
				}
			}
			mu.Unlock()
			select {
			case <-notify:
			case <-deadline:
				t.Fatalf("timed out waiting for event %q", evName)
			}
		}
	}

	callRPC := func(id, method string, params any) rpcMsg {
		t.Helper()
		reqObj := map[string]any{"id": id, "method": method}
		if params != nil {
			reqObj["params"] = params
		}
		b, err := json.Marshal(reqObj)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
		deadline := time.After(5 * time.Second)
		for {
			mu.Lock()
			if r, ok := resps[id]; ok {
				mu.Unlock()
				return r
			}
			mu.Unlock()
			select {
			case <-notify:
			case <-deadline:
				t.Fatalf("timed out waiting for RPC %s (%s)", method, id)
			}
		}
	}

	waitEvent("ready")

	// 1. Ping & auth status.
	pingResp := callRPC("1", "ping", nil)
	if !pingResp.OK || !strings.Contains(string(pingResp.Result), fmt.Sprintf(`"schema_version":%d`, store.CurrentSchemaVersion)) {
		t.Fatalf("unexpected ping response: %+v raw=%s", pingResp, string(pingResp.Result))
	}
	authResp := callRPC("2", "auth.status", nil)
	if !authResp.OK {
		t.Fatalf("auth.status failed: %+v", authResp)
	}

	// 2. Sync, then read a thread back from the local store.
	syncResp := callRPC("3", "sync.now", nil)
	if !syncResp.OK {
		t.Fatalf("sync.now failed: %+v", syncResp.Error)
	}
	waitEvent("sync")
	threadResp := callRPC("4", "thread.get", map[string]any{"topic_id": 5001})
	if !threadResp.OK || !strings.Contains(string(threadResp.Result), "The draft numbers are in the sheet.") {
		t.Fatalf("thread.get unexpected: %+v raw=%s", threadResp.Error, string(threadResp.Result))
	}

	// 3. Offline, changes apply locally at once and wait in the outbox.
	serverOffline.Store(true)
	seenTrue := true
	seenResp := callRPC("5", "triage.seen", map[string]any{"posting_id": 1001, "seen": &seenTrue})
	if !seenResp.OK {
		t.Fatalf("offline triage.seen failed: %+v", seenResp.Error)
	}
	mvResp := callRPC("6", "triage.move", map[string]any{"posting_id": 1001, "target_box_kind": "laterbox"})
	if !mvResp.OK {
		t.Fatalf("offline triage.move failed: %+v", mvResp.Error)
	}
	sendResp := callRPC("7", "message.send", map[string]any{"to": []string{"grace@example.com"}, "subject": "Planning follow-up", "body_markdown": "Thanks, the numbers look right."})
	if !sendResp.OK {
		t.Fatalf("offline message.send failed: %+v", sendResp.Error)
	}
	waitEvent("change")
	waitEvent("outbox")
	cntResp := callRPC("8", "outbox.count", nil)
	if !cntResp.OK || strings.Contains(string(cntResp.Result), `"count":0`) {
		t.Fatalf("expected outbox.count > 0 offline, got %s", string(cntResp.Result))
	}

	// 4. Back online, the outbox sends every queued change.
	serverOffline.Store(false)
	flushResp := callRPC("9", "outbox.flush", nil)
	if !flushResp.OK || !strings.Contains(string(flushResp.Result), `"remaining":0`) {
		t.Fatalf("expected outbox.flush remaining=0, got ok=%v raw=%s err=%+v", flushResp.OK, string(flushResp.Result), flushResp.Error)
	}
	if seenCount.Load() != 1 || movesCount.Load() != 1 || sendCount.Load() != 1 {
		t.Fatalf("unexpected flush HTTP counts: seen=%d moves=%d send=%d", seenCount.Load(), movesCount.Load(), sendCount.Load())
	}

	// 5. Graceful shutdown drains cleanly.
	shutResp := callRPC("14", "shutdown", nil)
	if !shutResp.OK || !strings.Contains(string(shutResp.Result), `"shutting_down":true`) {
		t.Fatalf("unexpected shutdown response: %+v raw=%s", shutResp, string(shutResp.Result))
	}
	select {
	case err := <-execErrCh:
		if err != nil {
			t.Fatalf("rpc returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rpc exit after shutdown")
	}
}

func TestRPCStdinEOFGracefulDrain(t *testing.T) {
	testCmdSyncEnv(t)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	root := newRootCmd()
	root.SetIn(inR)
	root.SetOut(outW)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"rpc", "--json"})

	execErrCh := make(chan error, 1)
	go func() {
		err := root.Execute()
		_ = outW.Close()
		execErrCh <- err
	}()

	reader := bufio.NewReader(outR)
	firstLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, `"event":"ready"`) {
		t.Fatalf("expected ready event before EOF, got %q err=%v", firstLine, err)
	}

	_, _ = inW.Write([]byte(`{"id":"eof-1","method":"ping"}` + "\n"))
	pongLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(pongLine, `"pong":true`) {
		t.Fatalf("expected pong response before EOF, got %q err=%v", pongLine, err)
	}

	// Close stdin without calling shutdown -> worker must drain and exit cleanly!
	_ = inW.Close()
	select {
	case err := <-execErrCh:
		if err != nil {
			t.Fatalf("expected nil exit on stdin EOF, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rpc stdin-EOF drain")
	}
}

func TestRPCShutdownAndEOFCancelBlockedHTTPRPCs(t *testing.T) {
	runBlockedCase := func(t *testing.T, useEOF bool) {
		t.Helper()
		hitCh := make(chan string, 4)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/identity.json":
				_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
			case "/boxes.json", "/my/navigation.json", "/navigation.json":
				select {
				case hitCh <- r.URL.Path:
				default:
				}
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
				http.Error(w, "aborted", http.StatusServiceUnavailable)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		testCmdSyncEnv(t)
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		defer func() {
			_ = inW.Close()
			_ = outR.Close()
		}()

		root := newRootCmd()
		root.SetIn(inR)
		root.SetOut(outW)
		root.SetErr(io.Discard)
		root.SetArgs([]string{"rpc", "--json", "--base-url", srv.URL})

		execErrCh := make(chan error, 1)
		go func() {
			err := root.Execute()
			_ = outW.Close()
			execErrCh <- err
		}()

		reader := bufio.NewReader(outR)
		readyLine, err := reader.ReadString('\n')
		if err != nil || !strings.Contains(readyLine, `"event":"ready"`) {
			t.Fatalf("expected ready event, got %q err=%v", readyLine, err)
		}
		go func() {
			_, _ = io.Copy(io.Discard, reader)
		}()

		_, _ = inW.Write([]byte(`{"id":"slow-sync","method":"sync.now"}` + "\n"))
		_, _ = inW.Write([]byte(`{"id":"slow-labels","method":"labels.list"}` + "\n"))

		// Wait until at least one slow HTTP request is actively blocked on the server.
		select {
		case <-hitCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for slow RPC to hit mock server")
		}

		start := time.Now()
		if useEOF {
			_ = inW.Close()
		} else {
			_, _ = inW.Write([]byte(`{"id":"bye","method":"shutdown"}` + "\n"))
		}

		select {
		case exitErr := <-execErrCh:
			if exitErr != nil {
				t.Fatalf("unexpected exit error: %v", exitErr)
			}
			if elapsed := time.Since(start); elapsed > 750*time.Millisecond {
				t.Fatalf("expected fast cancellation of blocked RPCs (<750ms), took %v", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("rpc deadlocked/hung behind blocked HTTP RPC during shutdown/EOF")
		}
	}

	t.Run("shutdown", func(t *testing.T) {
		runBlockedCase(t, false)
	})
	t.Run("stdin_eof", func(t *testing.T) {
		runBlockedCase(t, true)
	})
}
