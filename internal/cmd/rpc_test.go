package cmd

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRPCPersistentWorkerRoundTripsOfflineOutboxEventsAndShutdown(t *testing.T) {
	var (
		serverOffline atomic.Bool
		movesCount    atomic.Int32
		sendCount     atomic.Int32
		createdFolder atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverOffline.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}],"senders":[{"id":1,"account_id":1,"name":"Ada","email_address":"ada@example.com","default":true}]}`))
		case r.URL.Path == "/sync/snapshot.json":
			_, _ = w.Write([]byte(`{"server_time":"2026-12-06T12:00:00.000Z","changes_since":"2026-12-06T11:59:00.000Z","changes_version":1,"identity":{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"}},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active","user_id":10,"contact_id":100,"owned":true}],"boxes":[{"id":11,"account_id":1,"kind":"imbox","name":"Imbox"},{"id":12,"account_id":1,"kind":"feedbox","name":"The Feed"},{"id":13,"account_id":1,"kind":"laterbox","name":"Reply Later"}],"folders":[{"id":77,"name":"Receipt"}],"clearances":{"items":[],"truncated":false}}`))
		case r.URL.Path == "/sync/boxes/11/postings.json":
			_, _ = w.Write([]byte(`{"box_id":11,"box_kind":"imbox","has_more":false,"postings":[{"id":1001,"account_id":1,"box_id":11,"box_kind":"imbox","topic_id":5001,"kind":"topic","name":"RPC Test Thread","summary":"Summary RPC","app_url":"https://app.hey.com/topics/5001","seen":false,"active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","visible_entry_count":1,"folder_ids":[77],"creator":{"id":201,"name":"Bob","email_address":"bob@example.com"}}]}`))
		case r.URL.Path == "/sync/boxes/12/postings.json":
			_, _ = w.Write([]byte(`{"box_id":12,"box_kind":"feedbox","has_more":false,"postings":[{"id":1002,"account_id":1,"box_id":12,"box_kind":"feedbox","topic_id":5002,"kind":"topic","name":"RPC Feed","summary":"News","app_url":"https://app.hey.com/topics/5002","seen":false,"active_at":"2026-12-06T11:00:00Z","created_at":"2026-12-06T11:00:00Z","visible_entry_count":1,"creator":{"id":202,"name":"News","email_address":"news@example.com"}}]}`))
		case r.URL.Path == "/sync/boxes/13/postings.json":
			_, _ = w.Write([]byte(`{"box_id":13,"box_kind":"laterbox","has_more":false,"postings":[]}`))
		case r.URL.Path == "/sync/folders/postings.json":
			_, _ = w.Write([]byte(`{"folder_ids":[77],"postings":[{"id":1001,"account_id":1,"box_id":11,"box_kind":"imbox","topic_id":5001,"kind":"topic","name":"RPC Test Thread","summary":"Summary RPC","app_url":"https://app.hey.com/topics/5001","active_at":"2026-12-06T12:00:00Z","created_at":"2026-12-06T12:00:00Z","folder_ids":[77]}]}`))
		case r.URL.Path == "/sync/entries.json":
			_, _ = w.Write([]byte(`{"topics":[{"topic_id":5001,"account_id":1,"complete":true,"entries":[{"id":7001,"topic_id":5001,"account_id":1,"kind":"message","subject":"RPC Test Thread","content":"<p>Thread body for RPC</p>","created_at":"2026-12-06T12:00:00Z"}]},{"topic_id":5002,"account_id":1,"complete":true,"entries":[{"id":7002,"topic_id":5002,"account_id":1,"kind":"message","subject":"RPC Feed","content":"<p>RPC feed body</p>","created_at":"2026-12-06T11:00:00Z"}]}]}`))
		case r.URL.Path == "/sync/exports.json":
			http.Error(w, "skip in phase1", http.StatusForbidden)
		case r.URL.Path == "/postings/moves.json" && r.Method == http.MethodPost:
			movesCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case (r.URL.Path == "/postings/seen.json" || r.URL.Path == "/postings/unseen.json") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/postings/folders.json" && r.Method == http.MethodPost:
			createdFolder.Add(1)
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/my/navigation.json", r.URL.Path == "/navigation.json":
			_, _ = w.Write([]byte(`{"items":[{"title":"Labels","icon":{"name":"folders"},"menu_items":[{"title":"Receipt","app_url":"/folders/77"},{"title":"RPCLabel","app_url":"/folders/901"}]}]}`))
		case r.URL.Path == "/messages.json" && r.Method == http.MethodPost:
			sendCount.Add(1)
			_, _ = w.Write([]byte(`{"id":8805,"topic_id":6605,"delayed":false}`))
		case r.URL.Path == "/messages/8805/edit.json":
			http.NotFound(w, r)
		case r.URL.Path == "/boxes.json":
			_, _ = w.Write([]byte(`[{"id":11,"kind":"imbox","name":"Imbox"},{"id":12,"kind":"feedbox","name":"The Feed"},{"id":13,"kind":"laterbox","name":"Reply Later"}]`))
		case r.URL.Path == "/contacts.json":
			_, _ = w.Write([]byte(`[{"id":201,"name":"Bob","email_address":"bob@example.com"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	testCmdSyncEnv(t)
	auditPath := filepath.Join(t.TempDir(), "cli-audit.jsonl")
	t.Setenv("HEY_AUDIT_LOG", auditPath)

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
	if !pingResp.OK || !strings.Contains(string(pingResp.Result), `"schema_version":6`) {
		t.Fatalf("unexpected ping response: %+v raw=%s", pingResp, string(pingResp.Result))
	}
	authResp := callRPC("2", "auth.status", nil)
	if !authResp.OK {
		t.Fatalf("auth.status failed: %+v", authResp)
	}

	// 2. Sync phase 1 & inspect box/feed/thread/labels/contacts over RPC.
	syncResp := callRPC("3", "sync.now", map[string]any{"phase1_only": true})
	if !syncResp.OK {
		t.Fatalf("sync.now failed: %+v", syncResp.Error)
	}
	waitEvent("sync")

	boxResp := callRPC("4", "box.list", map[string]any{"box_kind": "imbox", "limit": 20})
	if !boxResp.OK || !strings.Contains(string(boxResp.Result), "RPC Test Thread") {
		t.Fatalf("box.list unexpected: %+v raw=%s", boxResp.Error, string(boxResp.Result))
	}
	feedResp := callRPC("5", "feed.html", map[string]any{"limit": 10})
	if !feedResp.OK || !strings.Contains(string(feedResp.Result), "RPC feed body") {
		t.Fatalf("feed.html unexpected: %+v raw=%s", feedResp.Error, string(feedResp.Result))
	}
	threadResp := callRPC("6", "thread.get", map[string]any{"topic_id": 5001})
	if !threadResp.OK || !strings.Contains(string(threadResp.Result), "Thread body for RPC") {
		t.Fatalf("thread.get unexpected: %+v raw=%s", threadResp.Error, string(threadResp.Result))
	}
	searchResp := callRPC("7", "search", map[string]any{"query": "Thread body", "limit": 10})
	if !searchResp.OK || !strings.Contains(string(searchResp.Result), "5001") {
		t.Fatalf("search unexpected: %+v raw=%s", searchResp.Error, string(searchResp.Result))
	}

	// 3. Go offline and perform optimistic mutations -> outbox queues + async change/outbox events!
	serverOffline.Store(true)
	seenTrue := true
	seenResp := callRPC("7b", "triage.seen", map[string]any{"posting_id": 1001, "seen": &seenTrue})
	if !seenResp.OK {
		t.Fatalf("offline triage.seen failed: %+v", seenResp.Error)
	}
	mvResp := callRPC("8", "triage.move", map[string]any{"posting_id": 1001, "target_box_kind": "laterbox"})
	if !mvResp.OK {
		t.Fatalf("offline triage.move failed: %+v", mvResp.Error)
	}
	lblResp := callRPC("9", "labels.create", map[string]any{"name": "RPCLabel", "posting_id": 1001})
	if !lblResp.OK {
		t.Fatalf("offline labels.create failed: %+v", lblResp.Error)
	}
	sendResp := callRPC("10", "message.send", map[string]any{"to": []string{"bob@example.com"}, "subject": "Queued RPC Mail", "body_markdown": "Hi from RPC"})
	if !sendResp.OK {
		t.Fatalf("offline message.send failed: %+v", sendResp.Error)
	}
	waitEvent("change")
	waitEvent("outbox")

	// Optimistic move immediately visible in laterbox via RPC!
	laterResp := callRPC("11", "box.list", map[string]any{"box_kind": "laterbox", "limit": 20})
	if !laterResp.OK || !strings.Contains(string(laterResp.Result), "RPC Test Thread") {
		t.Fatalf("expected optimistic move in laterbox: raw=%s", string(laterResp.Result))
	}
	cntResp := callRPC("12", "outbox.count", nil)
	if !cntResp.OK || strings.Contains(string(cntResp.Result), `"count":0`) {
		t.Fatalf("expected outbox.count > 0 offline, got %s", string(cntResp.Result))
	}

	// 4. Come back online and flush outbox!
	serverOffline.Store(false)
	flushResp := callRPC("13", "outbox.flush", nil)
	if !flushResp.OK || !strings.Contains(string(flushResp.Result), `"remaining":0`) {
		t.Fatalf("expected outbox.flush remaining=0, got ok=%v raw=%s err=%+v", flushResp.OK, string(flushResp.Result), flushResp.Error)
	}
	if movesCount.Load() != 1 || createdFolder.Load() != 1 || sendCount.Load() != 1 {
		t.Fatalf("unexpected flush HTTP counts: moves=%d folder=%d send=%d", movesCount.Load(), createdFolder.Load(), sendCount.Load())
	}

	// Verify HEY_AUDIT_LOG exists and recorded sync & mutations BEFORE shutdown!
	auditBytes, aErr := os.ReadFile(auditPath)
	if aErr != nil {
		t.Fatalf("expected HEY_AUDIT_LOG %s to exist while rpc alive: %v", auditPath, aErr)
	}
	auditText := string(auditBytes)
	for _, want := range []string{`"sync","--json"`, `"seen","1001"`, `"move","1001"`, `"label","create","RPCLabel","1001"`, `"compose"`} {
		if !strings.Contains(auditText, want) {
			t.Fatalf("HEY_AUDIT_LOG missing %s; got:\n%s", want, auditText)
		}
	}
	if strings.Contains(auditText, "test-token") {
		t.Fatalf("HEY_AUDIT_LOG leaked token:\n%s", auditText)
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
	auditPath := filepath.Join(t.TempDir(), "cli-audit.jsonl")
	t.Setenv("HEY_AUDIT_LOG", auditPath)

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
			case "/sync/snapshot.json", "/my/navigation.json", "/navigation.json":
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

		_, _ = inW.Write([]byte(`{"id":"slow-sync","method":"sync.now","params":{"phase1_only":true}}` + "\n"))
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

func TestRPCBoxSyncAndListSent(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/identity.json":
			_, _ = w.Write([]byte(`{"id":10,"name":"Ada","primary_contact":{"id":100,"name":"Ada","email_address":"ada@example.com"},"accounts":[{"id":1,"name":"Personal","purpose":"personal","status":"active"}]}`))
		case r.URL.Path == "/topics/sent.json":
			if r.URL.Query().Get("page") == "p2" {
				_, _ = w.Write([]byte(`{"title":"Sent","topics":[{"id":6002,"account_id":1,"name":"Sent Page 2","app_url":"https://app.hey.com/topics/6002","active_at":"2026-12-07T10:00:00Z","contacts":[{"id":202,"name":"Jason Fried","email_address":"jason@example.com","contactable_type":"Contact"}],"latest_entry":{"id":8002,"summary":"Page 2 summary"}}]}`))
				return
			}
			w.Header().Set("Link", `<`+srv.URL+`/topics/sent.json?page=p2>; rel="next"`)
			_, _ = w.Write([]byte(`{"title":"Sent","topics":[{"id":6001,"account_id":1,"name":"Sent Page 1","app_url":"https://app.hey.com/topics/6001","active_at":"2026-12-08T10:00:00Z","contacts":[{"id":100,"name":"Ada","email_address":"ada@example.com","contactable_type":"User"},{"id":201,"name":"Laura Cantos","email_address":"laura@example.com","contactable_type":"Contact"}],"latest_entry":{"id":8001,"summary":"Page 1 summary"}}]}`))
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
		ID     string          `json:"id"`
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	resps := make(map[string]chan rpcMsg)
	var respMu sync.Mutex
	readyCh := make(chan struct{}, 1)

	go func() {
		reader := bufio.NewReader(outR)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			var msg rpcMsg
			if json.Unmarshal([]byte(strings.TrimSpace(line)), &msg) != nil {
				continue
			}
			if msg.Event == "ready" {
				select {
				case readyCh <- struct{}{}:
				default:
				}
				continue
			}
			if msg.ID != "" {
				respMu.Lock()
				ch := resps[msg.ID]
				respMu.Unlock()
				if ch != nil {
					ch <- msg
				}
			}
		}
	}()

	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for rpc ready")
	}

	callRPC := func(id, method string, params any) rpcMsg {
		t.Helper()
		ch := make(chan rpcMsg, 1)
		respMu.Lock()
		resps[id] = ch
		respMu.Unlock()
		payload, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
		_, _ = inW.Write(append(payload, '\n'))
		select {
		case msg := <-ch:
			return msg
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for RPC %s (%s)", method, id)
			return rpcMsg{}
		}
	}

	sync1 := callRPC("1", "box.sync", map[string]any{"box_kind": "sent"})
	if !sync1.OK || !strings.Contains(string(sync1.Result), `"box_kind":"sentbox"`) || !strings.Contains(string(sync1.Result), `"has_more":true`) {
		t.Fatalf("box.sync(sent) unexpected: ok=%v res=%s err=%+v", sync1.OK, string(sync1.Result), sync1.Error)
	}

	list1 := callRPC("2", "box.list", map[string]any{"box_kind": "sent", "limit": 20})
	if !list1.OK || !strings.Contains(string(list1.Result), "Sent Page 1") || !strings.Contains(string(list1.Result), "Laura Cantos") {
		t.Fatalf("box.list(sent) unexpected: ok=%v res=%s err=%+v", list1.OK, string(list1.Result), list1.Error)
	}

	sync2 := callRPC("3", "box.sync", map[string]any{"box_kind": "sentbox", "load_more": true})
	if !sync2.OK || !strings.Contains(string(sync2.Result), `"has_more":false`) || !strings.Contains(string(sync2.Result), `"synced":1`) {
		t.Fatalf("box.sync(sentbox, load_more) unexpected: ok=%v res=%s err=%+v", sync2.OK, string(sync2.Result), sync2.Error)
	}

	list2 := callRPC("4", "box.list", map[string]any{"box_kind": "sentbox", "limit": 20})
	if !list2.OK || !strings.Contains(string(list2.Result), "Sent Page 2") || !strings.Contains(string(list2.Result), `"total_count":2`) {
		t.Fatalf("box.list(sentbox) after load_more unexpected: ok=%v res=%s err=%+v", list2.OK, string(list2.Result), list2.Error)
	}

	shut := callRPC("5", "shutdown", nil)
	if !shut.OK {
		t.Fatalf("shutdown failed: %+v", shut.Error)
	}
	select {
	case err := <-execErrCh:
		if err != nil {
			t.Fatalf("rpc exit err: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rpc exit")
	}
}
