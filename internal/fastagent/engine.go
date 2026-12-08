package fastagent

import (
	"context"
	"database/sql"
	"time"
)

// Agent implements HEY's 3-tier fast agent router:
//   - Tier 0: Deterministic fast-path (< 15ms, offline, zero LLM calls)
//   - Tier 1: Warm local small-model inference (HTTP keep-alive, compact prompt)
//   - Tier 2: Escalation signal with pre-injected SQLite/FTS5/contact context
type Agent struct {
	readDB   *sql.DB
	executor MutationExecutor
	llm      *localLLMClient
}

// New creates a fastagent Agent backed by readDB and an optional MutationExecutor.
func New(readDB *sql.DB, executor MutationExecutor, defaultLocalLLMURL string) *Agent {
	return &Agent{
		readDB:   readDB,
		executor: executor,
		llm:      newLocalLLMClient(defaultLocalLLMURL),
	}
}

// SetLocalLLMURL updates the explicit local LLM endpoint override.
func (a *Agent) SetLocalLLMURL(url string) {
	if a != nil && a.llm != nil {
		a.llm.setOverrideURL(url)
	}
}

// Turn routes a user prompt through Tier 0 -> Tier 1 -> Tier 2 escalation.
func (a *Agent) Turn(ctx context.Context, req TurnRequest) TurnResponse {
	start := time.Now()

	// Tier 0: Deterministic fast-path.
	if resp, ok := a.tryTier0Turn(ctx, req); ok {
		resp.LatencyMs = elapsedMs(start)
		return resp
	}

	// Tier 1: Warm local small-model inference (if active/configured).
	if resp, ok := a.tryTier1Turn(ctx, req); ok {
		if resp.Escalate {
			resp.Context = a.BuildEscalationContext(ctx, req.Prompt, req.Context)
		}
		resp.LatencyMs = elapsedMs(start)
		return resp
	}

	// Tier 2: Escalation signal + pre-injected local SQLite/FTS5/contact context.
	reason := "Requires frontier agent reasoning"
	if req.Context.HasImages {
		reason = "Image inspection requires frontier multimodal agent"
	}
	pre := a.BuildEscalationContext(ctx, req.Prompt, req.Context)
	return TurnResponse{
		OK:             true,
		Tier:           2,
		Engine:         "tier2_escalate",
		Escalate:       true,
		EscalateReason: reason,
		Context:        pre,
		LatencyMs:      elapsedMs(start),
	}
}

func (a *Agent) enrichAndExecuteActions(ctx context.Context, actions []Action, req TurnRequest) error {
	for i := range actions {
		act := &actions[i]
		if act.PostingID > 0 && act.TopicID == 0 {
			if p, ok := a.lookupPostingByIDOrTopic(ctx, act.PostingID, req.Context); ok {
				act.TopicID = p.TopicID
			}
		}

		switch act.Type {
		case "move":
			var prevBox string
			if p, ok := a.lookupPostingByIDOrTopic(ctx, act.PostingID, req.Context); ok {
				prevBox = p.BoxKind
			}
			act.Undo = &UndoMetadata{
				Kind:            "move",
				UndoAction:      "move",
				PostingID:       act.PostingID,
				TopicID:         act.TopicID,
				PreviousBoxKind: prevBox,
			}
			if req.Execute && a.executor != nil {
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:          "move",
					PostingIDs:    []int64{act.PostingID},
					PostingID:     act.PostingID,
					TopicID:       act.TopicID,
					TargetBoxKind: act.Target,
				})
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}

		case "mark_seen", "mark_unseen":
			wantSeen := act.Type == "mark_seen"
			prevSeen := !wantSeen
			if p, ok := a.lookupPostingByIDOrTopic(ctx, act.PostingID, req.Context); ok {
				prevSeen = p.Seen
			}
			undoAct := "mark_unseen"
			if !wantSeen {
				undoAct = "mark_seen"
			}
			act.Undo = &UndoMetadata{
				Kind:         act.Type,
				UndoAction:   undoAct,
				PostingID:    act.PostingID,
				TopicID:      act.TopicID,
				PreviousSeen: &prevSeen,
			}
			if req.Execute && a.executor != nil {
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "seen",
					PostingIDs: []int64{act.PostingID},
					PostingID:  act.PostingID,
					TopicID:    act.TopicID,
					Seen:       &wantSeen,
				})
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}

		case "trash":
			var prevBox string
			if p, ok := a.lookupPostingByIDOrTopic(ctx, act.PostingID, req.Context); ok {
				prevBox = p.BoxKind
			}
			act.Undo = &UndoMetadata{
				Kind:            "trash",
				UndoAction:      "none",
				PostingID:       act.PostingID,
				TopicID:         act.TopicID,
				PreviousBoxKind: prevBox,
			}
			if req.Execute && a.executor != nil {
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "trash",
					PostingIDs: []int64{act.PostingID},
					PostingID:  act.PostingID,
					TopicID:    act.TopicID,
				})
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}

		case "bubble_up":
			act.Undo = &UndoMetadata{
				Kind:       "bubble_up",
				UndoAction: "pop_bubble",
				PostingID:  act.PostingID,
				TopicID:    act.TopicID,
			}
			if req.Execute && a.executor != nil {
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "bubble_up",
					PostingIDs: []int64{act.PostingID},
					PostingID:  act.PostingID,
					TopicID:    act.TopicID,
					Slot:       act.When,
					OnDate:     act.OnDate,
				})
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}

		case "pop_bubble":
			act.Undo = &UndoMetadata{
				Kind:       "pop_bubble",
				UndoAction: "bubble_up",
				PostingID:  act.PostingID,
				TopicID:    act.TopicID,
			}
			if req.Execute && a.executor != nil {
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "pop_bubble",
					PostingIDs: []int64{act.PostingID},
					PostingID:  act.PostingID,
					TopicID:    act.TopicID,
				})
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}

		case "label", "unlabel":
			isAdd := act.Type == "label"
			if act.LabelID == 0 && act.Label != "" {
				fid, resolved := a.resolveLabel(ctx, act.Label, req.Context.AvailableLabels)
				act.LabelID = fid
				if resolved != "" {
					act.Label = resolved
				}
			}
			undoAct := "unlabel"
			if !isAdd {
				undoAct = "label"
			}
			act.Undo = &UndoMetadata{
				Kind:       act.Type,
				UndoAction: undoAct,
				PostingID:  act.PostingID,
				TopicID:    act.TopicID,
				LabelID:    act.LabelID,
				Label:      act.Label,
			}
			if req.Execute && a.executor != nil {
				var res MutationExecResult
				var err error
				if isAdd && act.LabelID == 0 {
					res, err = a.executor.ExecuteMutation(ctx, MutationSpec{
						Kind:       "label_create",
						PostingIDs: []int64{act.PostingID},
						PostingID:  act.PostingID,
						TopicID:    act.TopicID,
						Name:       act.Label,
					})
					if err == nil && res.TempFolderID != 0 {
						act.LabelID = res.TempFolderID
						act.Undo.LabelID = res.TempFolderID
					}
				} else if isAdd && act.LabelID != 0 {
					res, err = a.executor.ExecuteMutation(ctx, MutationSpec{
						Kind:       "label_add",
						PostingIDs: []int64{act.PostingID},
						PostingID:  act.PostingID,
						TopicID:    act.TopicID,
						FolderID:   act.LabelID,
					})
				} else if !isAdd && act.LabelID != 0 {
					res, err = a.executor.ExecuteMutation(ctx, MutationSpec{
						Kind:       "label_remove",
						PostingIDs: []int64{act.PostingID},
						PostingID:  act.PostingID,
						TopicID:    act.TopicID,
						FolderID:   act.LabelID,
					})
				}
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}

		case "screen":
			act.Undo = &UndoMetadata{
				Kind:        "screen",
				UndoAction:  "none",
				ClearanceID: act.ClearanceID,
				TopicID:     act.TopicID,
			}
			if req.Execute && a.executor != nil {
				mutDec := "approved"
				targetBox := act.Decision
				if act.Decision == "deny" {
					mutDec = "denied"
					targetBox = ""
				}
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:          "screen",
					ClearanceID:   act.ClearanceID,
					TopicID:       act.TopicID,
					Decision:      mutDec,
					TargetBoxKind: targetBox,
				})
				if err != nil {
					return err
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}
		}
	}
	return nil
}
