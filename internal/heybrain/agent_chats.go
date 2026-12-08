package heybrain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// AgentChatGetResult is returned by agent_chat.get.
type AgentChatGetResult struct {
	Found       bool            `json:"found"`
	Key         string          `json:"key"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
}

// AgentChatWriteResult is returned by agent_chat.save and agent_chat.delete.
type AgentChatWriteResult struct {
	Key       string `json:"key"`
	UpdatedAt string `json:"updated_at"`
}

// GetAgentChat reads a persisted Ask Claude chat from local mail.db.
func (e *Engine) GetAgentChat(ctx context.Context, key string) (*AgentChatGetResult, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("key is required")
	}
	c, err := e.store.GetAgentChat(ctx, key)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return &AgentChatGetResult{Found: false, Key: key}, nil
	}
	raw := json.RawMessage(c.PayloadJSON)
	if !json.Valid(raw) {
		raw = json.RawMessage("{}")
	}
	return &AgentChatGetResult{
		Found:     true,
		Key:       c.Key,
		Payload:   raw,
		UpdatedAt: c.UpdatedAt,
	}, nil
}

// SaveAgentChat persists a thread's Ask Claude chat in local mail.db (dirty=true
// so future server sync can push it via LWW).
func (e *Engine) SaveAgentChat(ctx context.Context, key string, payload json.RawMessage, updatedAt string) (*AgentChatWriteResult, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("key is required")
	}
	payloadStr := strings.TrimSpace(string(payload))
	if payloadStr == "" {
		payloadStr = "{}"
	}
	if !json.Valid([]byte(payloadStr)) {
		return nil, fmt.Errorf("payload must be valid JSON")
	}
	ts, err := e.store.SaveAgentChat(ctx, key, payloadStr, updatedAt, true)
	if err != nil {
		return nil, err
	}
	return &AgentChatWriteResult{Key: key, UpdatedAt: ts}, nil
}

// DeleteAgentChat tombstones a thread's Ask Claude chat in local mail.db.
func (e *Engine) DeleteAgentChat(ctx context.Context, key, deletedAt string) (*AgentChatWriteResult, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("key is required")
	}
	ts, err := e.store.DeleteAgentChat(ctx, key, deletedAt, true)
	if err != nil {
		return nil, err
	}
	return &AgentChatWriteResult{Key: key, UpdatedAt: ts}, nil
}
