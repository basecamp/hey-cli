package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/auth"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/mcpserver"
)

func TestMCPCommandRegistration(t *testing.T) {
	root := newRootCmd()
	command, _, err := root.Find([]string{"mcp"})
	if err != nil || command.Name() != "mcp" {
		t.Fatalf("mcp command not registered: %v", err)
	}

	readOnly := command.Flags().Lookup("read-only")
	if readOnly == nil || readOnly.DefValue != "false" {
		t.Errorf("read-only flag = %#v", readOnly)
	}
	domains := command.Flags().Lookup("domains")
	if domains == nil {
		t.Error("domains flag missing")
	}

	// hey mcp scopes its own clients to the configured account, on its own credential;
	// the pre-run's account scoping would ask HEY with the CLI's.
	if commandUsesAccountScope(command) {
		t.Error("the pre-run must not scope hey mcp's account with the CLI's credential")
	}
}

// hey mcp refuses to start without its own credential, even with the CLI signed in
// and HEY_TOKEN set: both hold full, and serving on either would undo the scoped
// sign-in. Nothing reaches HEY.
func TestMCPCommandRefusesWithoutItsOwnCredential(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(upstream.Close)

	tmpDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmpDir)
	t.Setenv("XDG_STATE_HOME", tmpDir)
	t.Setenv("XDG_CACHE_HOME", tmpDir)
	t.Setenv("HEY_NO_KEYRING", "1")
	t.Setenv("HEY_TOKEN", "a-full-token")
	stubInteractive(t, false)
	if err := auth.NewManager(upstream.URL, upstream.Client(), config.ConfigDir()).LoginWithToken("the-clis-full-token"); err != nil {
		t.Fatal(err)
	}

	// If hey mcp started serving instead of refusing, it would wait on this transport.
	_ = stubMCPTransport(t)
	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"mcp", "--base-url", upstream.URL})

	done := make(chan error, 1)
	go func() { done <- root.Execute() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hey mcp started serving without its own credential")
	}
	var refusal *apierr.Error
	if !errors.As(err, &refusal) || refusal.Code != apierr.CodeAuth || !strings.Contains(refusal.Hint, "hey auth login --mcp") {
		t.Fatalf("err = %#v, want an auth error pointing at hey auth login --mcp", err)
	}
}

// stubMCPTransport swaps the stdio transport for the server side of an
// in-memory pipe and returns the client side.
func stubMCPTransport(t *testing.T) mcp.Transport {
	t.Helper()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	orig := mcpTransport
	mcpTransport = func() mcp.Transport { return serverTransport }
	t.Cleanup(func() { mcpTransport = orig })
	return clientTransport
}

// mcpTestToken is the access token of the hey mcp credential the tests store.
const mcpTestToken = "mcp-scoped-token"

// mcpTokenExpiresIn is how long the stored test credential's token lives.
var mcpTokenExpiresIn = time.Hour

// storeMCPCredential stores a hey mcp credential granted scope, as `hey auth login
// --mcp` would, signed in a week ago.
func storeMCPCredential(t *testing.T, baseURL, scope string) {
	t.Helper()
	mgr := auth.NewMCPManager(baseURL, http.DefaultClient, config.ConfigDir(), "LocalMcpClient0000000001")
	creds := &auth.Credentials{
		AccessToken: mcpTestToken, RefreshToken: "mcp-refresh", OAuthType: "oauth",
		ExpiresAt: time.Now().Add(mcpTokenExpiresIn).Unix(), Scope: scope, ClientID: "LocalMcpClient0000000001",
		GrantKey: "test-grant", GrantedAt: time.Now().Add(-7 * 24 * time.Hour).Unix(),
	}
	if err := mgr.GetStore().Save(mgr.CredentialKey(), creds); err != nil {
		t.Fatal(err)
	}
}

// runMCPCommand runs `hey mcp` against a stub HEY server, signed in on its own
// credential with read write send, and connects a real MCP client to it over the
// transport seam. The command exits when the client session closes.
func runMCPCommand(t *testing.T, upstream *httptest.Server, args ...string) *mcp.ClientSession {
	t.Helper()
	return runMCPCommandWith(t, upstream, auth.MCPScope, nil, args...)
}

// runMCPCommandWith is runMCPCommand with the credential's scope and the client's
// options given.
func runMCPCommandWith(t *testing.T, upstream *httptest.Server, scope string, clientOpts *mcp.ClientOptions, args ...string) *mcp.ClientSession {
	t.Helper()
	// HEY_TOKEN holds whatever a person exported; hey mcp must never send it.
	t.Setenv("HEY_TOKEN", "a-full-token-hey-mcp-must-not-use")
	t.Setenv("HEY_NO_KEYRING", "1")
	tmpDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmpDir)
	t.Setenv("XDG_STATE_HOME", tmpDir)
	t.Setenv("XDG_CACHE_HOME", tmpDir)
	storeMCPCredential(t, upstream.URL, scope)

	clientTransport := stubMCPTransport(t)

	root := newRootCmd()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(append([]string{"mcp", "--base-url", upstream.URL}, args...))

	done := make(chan error, 1)
	go func() { done <- root.Execute() }()
	t.Cleanup(func() {
		if err := <-done; err != nil {
			t.Errorf("hey mcp exited with error: %v\n%s", err, buf.String())
		}
	})

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.0"}, clientOpts)
	session, err := client.Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatalf("MCP initialize failed: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// askingClient is an MCP client that can be asked (it declares elicitation, and
// declines), so hey_send is listed to it wherever it's served: hey_send is listed only
// to a client that can answer its confirmation.
func askingClient() *mcp.ClientOptions {
	return &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}}
}

func TestMCPCommandServesMCP(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/boxes.json" {
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		// Tool calls ride on hey mcp's own credential, never the CLI's or HEY_TOKEN.
		if got := r.Header.Get("Authorization"); got != "Bearer "+mcpTestToken {
			t.Errorf("Authorization = %q, want hey mcp's own token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1,"name":"Imbox"}]`))
	}))
	t.Cleanup(upstream.Close)

	session := runMCPCommandWith(t, upstream, auth.MCPScope, askingClient())

	if got := session.InitializeResult().ServerInfo.Name; got != "hey-cli" {
		t.Errorf("server name = %q, want hey-cli", got)
	}

	var names []string
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	if len(names) != 12 || !slices.Contains(names, "hey_send") || !slices.Contains(names, "hey_attach") {
		t.Fatalf("tools = %v, want the 10 domain tools, hey_attach and hey_send", names)
	}

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "hey_boxes",
		Arguments: map[string]any{"action": "list_boxes", "params": map[string]any{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("list_boxes failed: %v", result.Content)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content = %T", result.Content[0])
	}
	var boxes []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(text.Text), &boxes); err != nil || len(boxes) == 0 || boxes[0].Name != "Imbox" {
		t.Fatalf("list_boxes result = %q (%v)", text.Text, err)
	}
}

func TestMCPCommandFlagPassthrough(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)

	session := runMCPCommand(t, upstream, "--read-only", "--domains", "boxes")

	var tools []*mcp.Tool
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		tools = append(tools, tool)
	}
	if len(tools) != 1 || tools[0].Name != "hey_boxes" {
		t.Fatalf("tools = %v, want just hey_boxes", tools)
	}
	if !strings.Contains(tools[0].Description, "list_boxes") {
		t.Error("read-only hey_boxes lost its read actions")
	}
	if strings.Contains(tools[0].Description, "create_box_designation") {
		t.Error("read-only hey_boxes still lists a write action")
	}
}

func TestMCPCommandDoesNotRetryMutations(t *testing.T) {
	var deliveries atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/messages/1") {
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		deliveries.Add(1)
		// An ambiguous failure on a delivery: a retry could send the mail
		// twice, so the client must surface it instead.
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(upstream.Close)

	session := runMCPCommand(t, upstream)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "hey_threads",
		Arguments: map[string]any{"action": "update_message", "params": map[string]any{
			"messageId":        "1",
			"acting_sender_id": 7,
			"message":          map[string]any{"subject": "s", "content": "c"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatalf("update_message against a 429 upstream did not surface an error: %v", result.Content)
	}
	if got := deliveries.Load(); got != 1 {
		t.Errorf("upstream saw %d delivery attempts, want exactly 1 — a delivery must never be retried", got)
	}
}

// `hey mcp` never delivers: a request to send is refused before HEY is
// contacted, and a plain compose is saved as a draft.
func TestMCPCommandSavesDraftsAndNeverSends(t *testing.T) {
	var requests atomic.Int32
	var status atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/messages.json" {
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body struct {
			Entry struct {
				Status string `json:"status"`
			} `json:"entry"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		status.Store(body.Entry.Status)
		w.Header().Set("Location", "/messages/42")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(upstream.Close)

	session := runMCPCommand(t, upstream)
	call := func(entry map[string]any) *mcp.CallToolResult {
		t.Helper()
		params := map[string]any{"acting_sender_id": 7, "message": map[string]any{"subject": "s", "content": "c"}}
		if entry != nil {
			params["entry"] = entry
		}
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "hey_threads",
			Arguments: map[string]any{"action": "create_message", "params": params},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	refused := call(map[string]any{"status": "sent"})
	if !refused.IsError {
		t.Fatalf("a send request was accepted: %v", refused.Content)
	}
	if text := refused.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "hey draft send <id>") {
		t.Errorf("refusal doesn't say how to send: %s", text)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("a refused send reached HEY (%d requests)", got)
	}

	saved := call(nil)
	if saved.IsError {
		t.Fatalf("draft save failed: %v", saved.Content)
	}
	if got := status.Load(); got != "drafted" {
		t.Errorf("HEY received entry.status %v, want drafted", got)
	}
	if text := saved.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, `"drafted": true`) || !strings.Contains(text, "hey draft send 42") {
		t.Errorf("result = %s", text)
	}
}

func toolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	var names []string
	for tool, err := range session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	return names
}

// The tools follow the scope HEY granted: a sign-in with send unchecked serves no
// hey_send, and one without write serves nothing that writes.
func TestMCPCommandServesWhatTheGrantAllows(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
	}))
	t.Cleanup(upstream.Close)

	t.Run("send unchecked", func(t *testing.T) {
		names := toolNames(t, runMCPCommandWith(t, upstream, "read write", askingClient()))
		if slices.Contains(names, "hey_send") || !slices.Contains(names, "hey_attach") || len(names) != 11 {
			t.Errorf("tools = %v, want the 10 domain tools, hey_attach and no hey_send", names)
		}
	})
	t.Run("read only", func(t *testing.T) {
		session := runMCPCommandWith(t, upstream, "read", askingClient())
		for tool, err := range session.Tools(context.Background(), nil) {
			if err != nil {
				t.Fatal(err)
			}
			if tool.Name == "hey_send" || tool.Name == "hey_attach" || strings.Contains(tool.Description, "- trash_topic") {
				t.Errorf("a read-only grant serves a write: %s", tool.Name)
			}
		}
	})
	t.Run("--read-only", func(t *testing.T) {
		if names := toolNames(t, runMCPCommandWith(t, upstream, auth.MCPScope, askingClient(), "--read-only")); slices.Contains(names, "hey_send") || slices.Contains(names, "hey_attach") {
			t.Errorf("--read-only serves hey_send: %v", names)
		}
	})
	t.Run("a client that can't be asked", func(t *testing.T) {
		if names := toolNames(t, runMCPCommand(t, upstream)); slices.Contains(names, "hey_send") || len(names) != 11 {
			t.Errorf("tools = %v, want the 10 domain tools, hey_attach and no hey_send for a client that can't confirm a send", names)
		}
	})
}

// End to end through the command: send_draft reads the draft, asks the person, and
// sends the approved snapshot once, on hey mcp's own credential, through the client
// that never retries.
func TestMCPCommandSendsAConfirmedDraftOnce(t *testing.T) {
	var puts atomic.Int32
	var putBody atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+mcpTestToken {
			t.Errorf("%s %s Authorization = %q, want hey mcp's own token", r.Method, r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/messages/5/edit.json":
			_, _ = w.Write([]byte(`{"id":5,"subject":"Re: Q3 plan","content":"<div>Hi Ann</div>","sender":{"id":77,"name":"Jeremy Daer","email_address":"jeremy@hey.example"},"addressed":{"directly":[{"id":1,"name":"Ann Example","email_address":"ann@example.com"}]}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/messages/5.json":
			puts.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			putBody.Store(body)
			_, _ = w.Write([]byte(`{"id":5,"topic_id":900}`))
		default:
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	var prompt string
	session := runMCPCommandWith(t, upstream, auth.MCPScope, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			prompt = req.Params.Message
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	})
	call := func() *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "hey_send",
			Arguments: map[string]any{"action": "send_draft", "params": map[string]any{"draft_id": 5}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	sent := call()
	if sent.IsError {
		t.Fatalf("send_draft failed: %v", sent.Content)
	}
	if !strings.Contains(prompt, `To:       "Ann Example" <ann@example.com>`) || !strings.Contains(prompt, "    Hi Ann") {
		t.Errorf("prompt = %s", prompt)
	}
	body, _ := putBody.Load().(map[string]any)
	entry, _ := body["entry"].(map[string]any)
	if entry["status"] != nil || entry["addressed"] == nil {
		t.Errorf("delivery entry = %v, want recipients and no drafted status", entry)
	}

	again := call()
	if !again.IsError {
		t.Fatalf("a second send_draft of the same draft went through: %v", again.Content)
	}
	if got := puts.Load(); got != 1 {
		t.Errorf("HEY saw %d deliveries, want 1", got)
	}
}

// A delivery answered 401 isn't resent: the SDK would refresh and resend, and a send
// is one request.
func TestMCPCommandNeverResendsADeliveryAfterA401(t *testing.T) {
	var puts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/messages/5/edit.json":
			_, _ = w.Write([]byte(`{"id":5,"subject":"Re: Q3 plan","content":"<div>Hi Ann</div>","sender":{"id":77,"email_address":"jeremy@hey.example"},"addressed":{"directly":[{"id":1,"email_address":"ann@example.com"}]}}`))
		case r.Method == http.MethodPut && r.URL.Path == "/messages/5.json":
			puts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/tokens":
			_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"fresh-refresh","expires_in":3600,"scope":"read write send"}`))
		default:
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	session := runMCPCommandWith(t, upstream, auth.MCPScope, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	})
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "hey_send",
		Arguments: map[string]any{"action": "send_draft", "params": map[string]any{"draft_id": 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Errorf("a 401 delivery reported success: %v", result.Content)
	}
	if got := puts.Load(); got != 1 {
		t.Errorf("HEY saw %d delivery requests, want 1", got)
	}
}

// A token that can't be renewed refuses the send without claiming the draft. The reads
// before the claim renew too, so this holds the outcome; the check right before the
// claim is held by mcpserver's TestAGrantNarrowedDuringTheReviewDoesntClaimTheDraft.
func TestMCPCommandDoesntClaimWhenTheTokenCantBeRenewed(t *testing.T) {
	var puts, refreshes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/messages/5/edit.json":
			_, _ = w.Write([]byte(`{"id":5,"subject":"Re: Q3 plan","content":"<div>Hi Ann</div>","sender":{"id":77,"email_address":"jeremy@hey.example"},"addressed":{"directly":[{"id":1,"email_address":"ann@example.com"}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/tokens":
			refreshes.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`<html>private upstream trace at oauth_controller.rb:12</html>`))
		case r.Method == http.MethodPut:
			puts.Add(1)
			_, _ = w.Write([]byte(`{"id":5,"topic_id":900}`))
		default:
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	orig := mcpTokenExpiresIn
	mcpTokenExpiresIn = -time.Minute // expired: every use asks for a renewal
	t.Cleanup(func() { mcpTokenExpiresIn = orig })
	session := runMCPCommandWith(t, upstream, auth.MCPScope, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	})
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "hey_send",
		Arguments: map[string]any{"action": "send_draft", "params": map[string]any{"draft_id": 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || puts.Load() != 0 {
		t.Fatalf("sent (%d PUTs) on a token that couldn't be renewed: %v", puts.Load(), result.Content)
	}
	if refreshes.Load() == 0 {
		t.Fatal("the renewal was never tried, so this doesn't test a failed one")
	}
	// A claimed draft would answer "already sent" from here on; an unclaimed one is
	// reviewed again and refused for the token again.
	again, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "hey_send",
		Arguments: map[string]any{"action": "send_draft", "params": map[string]any{"draft_id": 5}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*mcp.CallToolResult{result, again} {
		text := r.Content[0].(*mcp.TextContent).Text
		if strings.Contains(text, "already sent") {
			t.Errorf("the draft was claimed: %v", r.Content)
		}
		// The renewal's failure is named by its status, never the endpoint's body.
		if !strings.Contains(text, "couldn't renew its sign-in") || strings.Contains(text, "private") || strings.Contains(text, "oauth_controller") {
			t.Errorf("%q: want the renewal named without the endpoint's body", text)
		}
	}
	if puts.Load() != 0 {
		t.Errorf("sent (%d PUTs) on a token that couldn't be renewed", puts.Load())
	}
}

// A renewal HEY's token endpoint fails (a 502 with a body of its own) is said in hey
// mcp's words: the status, and that the request wasn't sent, never the endpoint's body.
func TestMCPCommandWordsAFailedRenewalWithoutItsBody(t *testing.T) {
	var refreshes atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/oauth/tokens":
			refreshes.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`<html>private upstream trace at oauth_controller.rb:12</html>`))
		default:
			t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)

	orig := mcpTokenExpiresIn
	mcpTokenExpiresIn = -time.Minute // expired: every use asks for a renewal
	t.Cleanup(func() { mcpTokenExpiresIn = orig })
	session := runMCPCommand(t, upstream)
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "hey_todos",
		Arguments: map[string]any{"action": "create_calendar_todo", "params": map[string]any{"calendar_todo": map[string]any{"title": "Ship it"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if refreshes.Load() == 0 {
		t.Fatal("the renewal was never tried, so this doesn't test a failed one")
	}
	text := result.Content[0].(*mcp.TextContent).Text
	want := "Error: hey mcp couldn't renew its sign-in: HEY answered HTTP 502, so this request wasn't sent\nNext: Try again later."
	if !result.IsError || text != want {
		t.Errorf("got  %q\nwant %q", text, want)
	}
	for _, leak := range []string{"private", "oauth_controller", "<html>", "token refresh failed"} {
		if strings.Contains(text, leak) {
			t.Errorf("%q carries %q", text, leak)
		}
	}
}

// A token due for renewal is renewed before the tools are chosen, so a renewal that
// narrows the grant is what the tools follow.
func TestMCPCommandChoosesItsToolsAfterRenewing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/oauth/tokens" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"` + mcpTestToken + `","refresh_token":"mcp-refresh-2","token_type":"bearer","expires_in":3600,"scope":"read"}`))
			return
		}
		t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(upstream.Close)

	orig := mcpTokenExpiresIn
	mcpTokenExpiresIn = -time.Minute
	t.Cleanup(func() { mcpTokenExpiresIn = orig })
	names := toolNames(t, runMCPCommandWith(t, upstream, auth.MCPScope, askingClient()))
	if slices.Contains(names, "hey_send") {
		t.Errorf("tools = %v: hey_send served on a grant renewed down to read", names)
	}
}

// hey mcp's sign-in reaches only the accounts the person chose when they connected it.
// The account hey is set to use may not be one of them, and HEY answers it as one that
// isn't there: hey mcp says which, and how to reach it from wherever the selection came
// from, before serving anything. `hey account use` saves only the global default, which a
// flag or HEY_ACCOUNT_ID outranks.
func TestMCPCommandExplainsAnAccountItsSignInWasntGiven(t *testing.T) {
	for _, tc := range []struct {
		name, env, remedy string
		args              []string
	}{
		{name: "flag", args: []string{"--account", "1"}, remedy: "--account all"},
		{name: "env", env: "1", remedy: "set HEY_ACCOUNT_ID to all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/identity.json" {
					t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":1,"accounts":[{"id":2,"name":"Work","purpose":"work","status":"active"}],
					"all_users":[{"id":22,"account_id":2,"contact":{"id":202,"email_address":"jane@company.example"}}]}`))
			}))
			t.Cleanup(upstream.Close)

			t.Setenv("HEY_TOKEN", "a-full-token-hey-mcp-must-not-use")
			t.Setenv("HEY_NO_KEYRING", "1")
			t.Setenv("HEY_ACCOUNT_ID", tc.env)
			tmpDir := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", tmpDir)
			t.Setenv("XDG_STATE_HOME", tmpDir)
			t.Setenv("XDG_CACHE_HOME", tmpDir)
			storeMCPCredential(t, upstream.URL, auth.MCPScope)
			previousAccountFlag := accountFlag
			accountFlag = ""
			t.Cleanup(func() { accountFlag = previousAccountFlag })

			_ = stubMCPTransport(t)
			root := newRootCmd()
			var buf bytes.Buffer
			root.SetOut(&buf)
			root.SetErr(&buf)
			root.SetArgs(append([]string{"mcp", "--base-url", upstream.URL}, tc.args...))

			done := make(chan error, 1)
			go func() { done <- root.Execute() }()
			var err error
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("hey mcp started serving an account its sign-in wasn't given")
			}
			var refusal *apierr.Error
			if !errors.As(err, &refusal) || refusal.Code != apierr.CodeNotFound {
				t.Fatalf("err = %#v, want not_found", err)
			}
			if !strings.Contains(refusal.Message, "wasn't given access to account 1") ||
				!strings.Contains(refusal.Hint, "hey auth login --mcp") || !strings.Contains(refusal.Hint, tc.remedy) {
				t.Fatalf("refusal = %q / %q, want it to name the account, point at hey auth login --mcp, and say %q", refusal.Message, refusal.Hint, tc.remedy)
			}
		})
	}
}

func TestMCPAccountRemedyFollowsTheSelectionsSource(t *testing.T) {
	for source, want := range map[config.Source]string{
		config.SourceFlag:   "--account all",
		config.SourceEnv:    "HEY_ACCOUNT_ID",
		config.SourceLocal:  ".hey/config.json",
		config.SourceGlobal: "hey account use all",
	} {
		if got := mcpAccountRemedy(source); !strings.Contains(got, want) {
			t.Errorf("mcpAccountRemedy(%s) = %q, want it to mention %q", source, got, want)
		}
	}
}

// hey mcp reads stdio frames up to mcpserver.MaxFrameBytes, so hey_attach's largest file
// fits in one (mcpserver's TestTheLargestFileFitsInAFrame).
func TestMCPCommandReadsFramesAsLargeAsTheLargestFile(t *testing.T) {
	tr, ok := mcpTransport().(*mcp.StdioTransport)
	if !ok || tr.MaxLineLength != mcpserver.MaxFrameBytes {
		t.Fatalf("hey mcp's transport = %#v, want stdio framed at %d bytes", mcpTransport(), mcpserver.MaxFrameBytes)
	}
}
