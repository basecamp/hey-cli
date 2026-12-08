package heybrain

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/fastagent"
)

type engineMutationExecutor struct {
	eng *Engine
}

func (x *engineMutationExecutor) ExecuteMutation(ctx context.Context, spec fastagent.MutationSpec) (fastagent.MutationExecResult, error) {
	if x.eng == nil {
		return fastagent.MutationExecResult{}, apierr.ErrUsage("engine not initialized")
	}
	res, err := x.eng.EnqueueAndApplyMutation(ctx, MutationRequest{
		Kind:          spec.Kind,
		PostingIDs:    spec.PostingIDs,
		PostingID:     spec.PostingID,
		TopicID:       spec.TopicID,
		ClearanceID:   spec.ClearanceID,
		FolderID:      spec.FolderID,
		ContactID:     spec.ContactID,
		TargetBoxKind: spec.TargetBoxKind,
		Seen:          spec.Seen,
		Slot:          spec.Slot,
		OnDate:        spec.OnDate,
		Decision:      spec.Decision,
		Name:          spec.Name,
	})
	if err != nil {
		return fastagent.MutationExecResult{}, err
	}
	x.eng.ScheduleOutboxFlush()
	return fastagent.MutationExecResult{
		OutboxID:     res.OutboxID,
		ClientOpID:   res.ClientOpID,
		TempFolderID: res.TempFolderID,
	}, nil
}

// FastAgentHandler implements AgentHandler backed by internal/fastagent and Engine.
type FastAgentHandler struct {
	eng   *Engine
	mu    sync.Mutex
	agent *fastagent.Agent
}

// NewAgentHandler creates an AgentHandler backed by eng and internal/fastagent.
func NewAgentHandler(eng *Engine) *FastAgentHandler {
	return &FastAgentHandler{
		eng:   eng,
		agent: fastagent.New(eng.ReadDB(), &engineMutationExecutor{eng: eng}, ""),
	}
}

func (h *FastAgentHandler) getAgent() *fastagent.Agent {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.agent == nil && h.eng != nil {
		h.agent = fastagent.New(h.eng.ReadDB(), &engineMutationExecutor{eng: h.eng}, "")
	}
	return h.agent
}

// SetLocalLLMURL updates the explicit Tier 1 local LLM endpoint override.
func (h *FastAgentHandler) SetLocalLLMURL(url string) {
	if ag := h.getAgent(); ag != nil {
		ag.SetLocalLLMURL(url)
	}
}

// Turn handles `agent.turn` RPC requests.
func (h *FastAgentHandler) Turn(raw json.RawMessage) (any, error) {
	if h.eng == nil {
		return nil, apierr.ErrUsage("engine not initialized")
	}
	req, err := decodeTurnRequest(raw)
	if err != nil {
		return nil, err
	}
	ctx := h.eng.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return h.getAgent().Turn(ctx, req), nil
}

// Search handles `agent.search` RPC requests.
func (h *FastAgentHandler) Search(query string, limit int) (any, error) {
	if h.eng == nil {
		return nil, apierr.ErrUsage("engine not initialized")
	}
	ctx := h.eng.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return h.getAgent().Search(ctx, fastagent.SearchRequest{
		Query: query,
		Limit: limit,
	}), nil
}

// Screen handles `agent.screen` RPC requests.
func (h *FastAgentHandler) Screen(raw json.RawMessage) (any, error) {
	if h.eng == nil {
		return nil, apierr.ErrUsage("engine not initialized")
	}
	var req fastagent.ScreenRequest
	trimmed := strings.TrimSpace(string(raw))
	if trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, apierr.ErrUsage(fmt.Sprintf("invalid agent.screen params: %v", err))
		}
	}
	ctx := h.eng.rootCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return h.getAgent().Screen(ctx, req), nil
}

// EnsureFastAgentHandler returns the Engine's FastAgentHandler, registering one if absent.
func (e *Engine) EnsureFastAgentHandler() *FastAgentHandler {
	if existing, ok := e.AgentHandler().(*FastAgentHandler); ok && existing != nil {
		return existing
	}
	h := NewAgentHandler(e)
	e.SetAgentHandler(h)
	return h
}

// FastAgentTurn runs a tiered fast-agent turn against Engine.
func (e *Engine) FastAgentTurn(ctx context.Context, req fastagent.TurnRequest) (fastagent.TurnResponse, error) {
	if e == nil {
		return fastagent.TurnResponse{}, apierr.ErrUsage("engine not initialized")
	}
	return e.EnsureFastAgentHandler().getAgent().Turn(ctx, req), nil
}

// FastAgentSearch runs a fast-agent search against Engine.
func (e *Engine) FastAgentSearch(ctx context.Context, req fastagent.SearchRequest) (fastagent.SearchResponse, error) {
	if e == nil {
		return fastagent.SearchResponse{}, apierr.ErrUsage("engine not initialized")
	}
	return e.EnsureFastAgentHandler().getAgent().Search(ctx, req), nil
}

// FastAgentScreen runs Screener classification against Engine.
func (e *Engine) FastAgentScreen(ctx context.Context, req fastagent.ScreenRequest) (fastagent.ScreenResponse, error) {
	if e == nil {
		return fastagent.ScreenResponse{}, apierr.ErrUsage("engine not initialized")
	}
	return e.EnsureFastAgentHandler().getAgent().Screen(ctx, req), nil
}

// SetFastAgentLocalLLMURL configures an explicit Tier 1 local LLM endpoint on Engine's fast agent.
func (e *Engine) SetFastAgentLocalLLMURL(url string) {
	if e == nil {
		return
	}
	e.EnsureFastAgentHandler().SetLocalLLMURL(url)
}

func decodeTurnRequest(raw json.RawMessage) (fastagent.TurnRequest, error) {
	var req fastagent.TurnRequest
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return req, nil
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, apierr.ErrUsage(fmt.Sprintf("invalid agent.turn params: %v", err))
	}
	// Also accept flat convenience fields if caller omitted nested "context".
	var flat struct {
		TopicID    int64  `json:"topic_id"`
		PostingID  int64  `json:"posting_id"`
		BoxKind    string `json:"box_kind"`
		CurrentBox string `json:"current_box"`
		ActivePage string `json:"active_page"`
	}
	if json.Unmarshal(raw, &flat) == nil {
		if req.Context.SelectedTopicID == 0 && flat.TopicID != 0 {
			req.Context.SelectedTopicID = flat.TopicID
		}
		if req.Context.SelectedPostingID == 0 && flat.PostingID != 0 {
			req.Context.SelectedPostingID = flat.PostingID
		}
		if req.Context.CurrentBox == "" {
			if flat.CurrentBox != "" {
				req.Context.CurrentBox = flat.CurrentBox
			} else if flat.BoxKind != "" {
				req.Context.CurrentBox = flat.BoxKind
			}
		}
		if req.Context.ActivePage == "" && flat.ActivePage != "" {
			req.Context.ActivePage = flat.ActivePage
		}
	}
	return req, nil
}
