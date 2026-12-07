package synthetic

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// Regression test: PATCH /clearances/<id>.json on ProtocolServer must not
// self-deadlock on s.mu (Lock -> serializeClearance -> URL -> RLock).
func TestProtocolServerClearanceUpdateNoDeadlock(t *testing.T) {
	ds, err := Generate(Config{Count: 20, Seed: DefaultSeed})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(ds.Clearances) == 0 {
		t.Fatal("expected at least 1 synthetic clearance")
	}
	srv := NewProtocolServer(ds)
	defer func() {
		done := make(chan struct{})
		go func() {
			srv.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(1 * time.Second):
		}
	}()

	cid := ds.Clearances[0].Record.ID
	client := &http.Client{Timeout: 3 * time.Second}

	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPatch,
		fmt.Sprintf("%s/clearances/%d.json", srv.URL(), cid),
		bytes.NewBufferString(`{"status":"approved"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PATCH /clearances/%d.json failed (deadlock?): %v", cid, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("decode clearance response: %v", err)
	}
	if decoded["status"] != "approved" {
		t.Fatalf("status field = %v, want approved", decoded["status"])
	}
}
