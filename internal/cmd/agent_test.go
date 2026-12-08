package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/basecamp/hey-cli/internal/synthetic"
)

func TestAgentCommandAndRPCAgentMethods(t *testing.T) {
	testCmdSyncEnv(t)

	dbPath := filepath.Join(t.TempDir(), "synth_small.db")
	if _, err := synthetic.ExportSQLiteContext(t.Context(), dbPath, synthetic.Config{
		Count:      60,
		Seed:       42,
		AvatarsDir: filepath.Join(t.TempDir(), "avatars"),
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEY_DB_PATH", dbPath)

	// 1. Direct `hey agent "unread" --json` CLI execution.
	var outBuf bytes.Buffer
	root := newRootCmd()
	root.SetOut(&outBuf)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"agent", "unread", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("hey agent unread failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), `"tier": 0`) && !strings.Contains(outBuf.String(), `"tier":0`) {
		t.Fatalf("expected Tier 0 JSON output, got: %s", outBuf.String())
	}

	// 2. `hey rpc --json` serving agent.turn, agent.search, agent.screen via registeredAgentHandler.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer func() {
		_ = inW.Close()
		_ = outR.Close()
	}()

	rpcRoot := newRootCmd()
	rpcRoot.SetIn(inR)
	rpcRoot.SetOut(outW)
	rpcRoot.SetErr(io.Discard)
	rpcRoot.SetArgs([]string{"rpc", "--json"})

	doneCh := make(chan error, 1)
	go func() {
		err := rpcRoot.Execute()
		_ = outW.Close()
		doneCh <- err
	}()

	reader := bufio.NewReader(outR)
	readyLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(readyLine, `"event":"ready"`) {
		t.Fatalf("expected ready line, got %q err=%v", readyLine, err)
	}

	call := func(id, method string, params any) string {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
		_, _ = inW.Write(append(b, '\n'))
		for {
			line, rErr := reader.ReadString('\n')
			if rErr != nil {
				t.Fatalf("read rpc line for %s: %v", method, rErr)
			}
			if strings.Contains(line, `"id":"`+id+`"`) {
				return line
			}
		}
	}

	searchLine := call("a1", "agent.search", map[string]any{"query": "invoice", "limit": 5})
	if !strings.Contains(searchLine, `"ok":true`) || !strings.Contains(searchLine, `"tier":0`) {
		t.Fatalf("unexpected agent.search response: %s", searchLine)
	}

	turnLine := call("a2", "agent.turn", map[string]any{"prompt": "unread", "limit": 5})
	if !strings.Contains(turnLine, `"ok":true`) || !strings.Contains(turnLine, `"engine":"tier0"`) {
		t.Fatalf("unexpected agent.turn response: %s", turnLine)
	}

	screenLine := call("a3", "agent.screen", map[string]any{
		"items": []map[string]any{
			{"clearance_id": 1, "sender_name": "Receipts", "sender_email": "receipts@example.com", "subject": "Order #101", "body": "Payment receipt"},
		},
	})
	if !strings.Contains(screenLine, `"ok":true`) || !strings.Contains(screenLine, `"trailbox"`) {
		t.Fatalf("unexpected agent.screen response: %s", screenLine)
	}

	_ = call("a4", "shutdown", nil)
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("rpc exit error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rpc shutdown")
	}
}
