package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// AgentChat holds a persisted Ask Claude conversation scoped to a thread
// (topic_<id>), HEY World post (world_<token>), posting, or global view.
// Last-write-wins ordering uses updated_at (RFC3339Nano UTC), with deleted_at
// serving as a tombstone and dirty=1 marking unsynced local mutations for
// future server sync.
type AgentChat struct {
	Key         string `json:"key"`
	PayloadJSON string `json:"payload_json"`
	UpdatedAt   string `json:"updated_at"`
	DeletedAt   string `json:"deleted_at,omitempty"`
	Dirty       bool   `json:"dirty"`
}

func normalizeAgentChatTimestamp(ts string) string {
	ts = strings.TrimSpace(ts)
	if ts != "" {
		return ts
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// GetAgentChat returns the active (non-tombstoned) chat for key, or nil if none exists.
func (s *Store) GetAgentChat(ctx context.Context, key string) (*AgentChat, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	var c AgentChat
	var dirty int
	err := s.db.QueryRowContext(ctx, `
		SELECT key, payload_json, updated_at, deleted_at, dirty
		FROM agent_chats
		WHERE key = ? AND deleted_at = ''
	`, key).Scan(&c.Key, &c.PayloadJSON, &c.UpdatedAt, &c.DeletedAt, &dirty)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get agent chat %q: %w", key, err)
	}
	c.Dirty = dirty != 0
	return &c, nil
}

// SaveAgentChat upserts payloadJSON for key using last-write-wins on updatedAt.
// Stale writes (updatedAt < existing updated_at) are ignored so older devices
// cannot clobber newer chat context.
func (s *Store) SaveAgentChat(ctx context.Context, key, payloadJSON, updatedAt string, dirty bool) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", fmt.Errorf("agent chat key is required")
	}
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	ts := normalizeAgentChatTimestamp(updatedAt)
	dirtyInt := 0
	if dirty {
		dirtyInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_chats (key, payload_json, updated_at, deleted_at, dirty)
		VALUES (?, ?, ?, '', ?)
		ON CONFLICT(key) DO UPDATE SET
			payload_json = excluded.payload_json,
			updated_at = excluded.updated_at,
			deleted_at = '',
			dirty = excluded.dirty
		WHERE excluded.updated_at >= agent_chats.updated_at
	`, key, payloadJSON, ts, dirtyInt)
	if err != nil {
		return "", fmt.Errorf("save agent chat %q: %w", key, err)
	}
	return ts, nil
}

// DeleteAgentChat tombstones key using last-write-wins on deletedAt so future
// multi-device sync propagates clears without resurrecting cleared threads.
func (s *Store) DeleteAgentChat(ctx context.Context, key, deletedAt string, dirty bool) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", fmt.Errorf("agent chat key is required")
	}
	ts := normalizeAgentChatTimestamp(deletedAt)
	dirtyInt := 0
	if dirty {
		dirtyInt = 1
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_chats (key, payload_json, updated_at, deleted_at, dirty)
		VALUES (?, '{}', ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			payload_json = '{}',
			updated_at = excluded.updated_at,
			deleted_at = excluded.deleted_at,
			dirty = excluded.dirty
		WHERE excluded.updated_at >= agent_chats.updated_at
	`, key, ts, ts, dirtyInt)
	if err != nil {
		return "", fmt.Errorf("delete agent chat %q: %w", key, err)
	}
	return ts, nil
}

// DirtyAgentChats returns locally modified rows (including delete tombstones)
// waiting to be synced to HEY.
func (s *Store) DirtyAgentChats(ctx context.Context) ([]AgentChat, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT key, payload_json, updated_at, deleted_at, dirty
		FROM agent_chats
		WHERE dirty = 1
		ORDER BY updated_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list dirty agent chats: %w", err)
	}
	defer rows.Close()

	var out []AgentChat
	for rows.Next() {
		var c AgentChat
		var dirty int
		if err := rows.Scan(&c.Key, &c.PayloadJSON, &c.UpdatedAt, &c.DeletedAt, &dirty); err != nil {
			return nil, err
		}
		c.Dirty = dirty != 0
		out = append(out, c)
	}
	return out, rows.Err()
}
