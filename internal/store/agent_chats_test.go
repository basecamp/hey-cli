package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestAgentChatsLWWAndTombstone(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, Options{DBPath: filepath.Join(t.TempDir(), "mail.db")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Empty lookup returns nil without error.
	got, err := st.GetAgentChat(ctx, "topic_502")
	if err != nil || got != nil {
		t.Fatalf("expected nil chat, got %+v, err=%v", got, err)
	}

	// Save initial chat.
	if _, err := st.SaveAgentChat(ctx, "topic_502", `{"messages":[{"role":"user","text":"hi"}]}`, "2026-12-08T10:00:00Z", true); err != nil {
		t.Fatalf("SaveAgentChat: %v", err)
	}
	got, err = st.GetAgentChat(ctx, "topic_502")
	if err != nil || got == nil {
		t.Fatalf("GetAgentChat after save: got=%+v err=%v", got, err)
	}
	if !got.Dirty || got.UpdatedAt != "2026-12-08T10:00:00Z" {
		t.Fatalf("unexpected row: %+v", got)
	}

	// Older write is ignored by last-write-wins.
	if _, err := st.SaveAgentChat(ctx, "topic_502", `{"messages":[{"role":"user","text":"stale"}]}`, "2026-12-08T09:00:00Z", true); err != nil {
		t.Fatalf("stale SaveAgentChat: %v", err)
	}
	got, _ = st.GetAgentChat(ctx, "topic_502")
	if got.PayloadJSON != `{"messages":[{"role":"user","text":"hi"}]}` {
		t.Fatalf("stale write clobbered newer payload: %s", got.PayloadJSON)
	}

	// Newer write replaces payload.
	if _, err := st.SaveAgentChat(ctx, "topic_502", `{"messages":[{"role":"user","text":"newer"}]}`, "2026-12-08T11:00:00Z", true); err != nil {
		t.Fatalf("newer SaveAgentChat: %v", err)
	}
	got, _ = st.GetAgentChat(ctx, "topic_502")
	if got.PayloadJSON != `{"messages":[{"role":"user","text":"newer"}]}` {
		t.Fatalf("newer write did not update payload: %s", got.PayloadJSON)
	}

	// Delete creates a dirty tombstone and hides the chat from GetAgentChat.
	if _, err := st.DeleteAgentChat(ctx, "topic_502", "2026-12-08T12:00:00Z", true); err != nil {
		t.Fatalf("DeleteAgentChat: %v", err)
	}
	got, err = st.GetAgentChat(ctx, "topic_502")
	if err != nil || got != nil {
		t.Fatalf("expected nil after delete, got=%+v err=%v", got, err)
	}
	dirty, err := st.DirtyAgentChats(ctx)
	if err != nil || len(dirty) != 1 || dirty[0].DeletedAt != "2026-12-08T12:00:00Z" {
		t.Fatalf("expected 1 dirty tombstone, got=%+v err=%v", dirty, err)
	}

	// A newer write after tombstone revives the chat cleanly.
	if _, err := st.SaveAgentChat(ctx, "topic_502", `{"messages":[{"role":"user","text":"fresh"}]}`, "2026-12-08T13:00:00Z", true); err != nil {
		t.Fatalf("revive SaveAgentChat: %v", err)
	}
	got, err = st.GetAgentChat(ctx, "topic_502")
	if err != nil || got == nil || got.DeletedAt != "" || got.PayloadJSON != `{"messages":[{"role":"user","text":"fresh"}]}` {
		t.Fatalf("expected revived chat, got=%+v err=%v", got, err)
	}
}
