package fastagent

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	reExplicitPostingID = regexp.MustCompile(`(?i)\b(?:posting|thread)\s+#?(\d+)\b|#(\d+)\b`)
	reBubbleOnDate      = regexp.MustCompile(`(?i)\bon\s+(\d{4}-\d{2}-\d{2})\b`)
	reMultiPartComplex  = regexp.MustCompile(`(?i)\b(?:compare|analyze|analyse|explain|why\s+did|how\s+do|web\s*search|search\s+the\s+web|fetch\s+url|read\s+the\s+(?:pdf|doc|docx|xlsx|attachment)|extract\s+all)\b`)
)

func (a *Agent) tryTier0Turn(ctx context.Context, req TurnRequest) (TurnResponse, bool) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return TurnResponse{
			OK:     true,
			Tier:   0,
			Engine: "tier0",
			Answer: "Please enter a request.",
		}, true
	}

	// Images or explicitly complex / web / attachment-parsing questions belong to Tier 2.
	if req.Context.HasImages || reMultiPartComplex.MatchString(prompt) {
		return TurnResponse{}, false
	}

	norm := normalizeCommandText(prompt)
	if norm == "" {
		return TurnResponse{}, false
	}

	// 1. Draft reply prefill.
	if resp, ok := a.tryTier0DraftReply(ctx, prompt, norm, req); ok {
		return resp, true
	}

	// 2. Screener decisions (approve/screen in / deny/block).
	if resp, ok := a.tryTier0Screener(ctx, norm, req); ok {
		return resp, true
	}

	// 3. Labels (add/remove/create label).
	if resp, ok := a.tryTier0Label(ctx, norm, req); ok {
		return resp, true
	}

	// 4. Bubble up / pop bubble.
	if resp, ok := a.tryTier0Bubble(ctx, prompt, norm, req); ok {
		return resp, true
	}

	// 5. Triage actions (archive, done, move, mark read/unread, trash, reply later, set aside).
	if resp, ok := a.tryTier0Triage(ctx, prompt, norm, req); ok {
		return resp, true
	}

	// 6. Summarize open/selected thread (fast extractive summary).
	if resp, ok := a.tryTier0Summarize(ctx, norm, req); ok {
		return resp, true
	}

	// 7. Open thread / box navigation.
	if resp, ok := a.tryTier0Open(ctx, norm, req); ok {
		return resp, true
	}

	// 8. Fast queries (unread, emails from, attachments/pdfs from, find/search in box/label).
	if resp, ok := a.tryTier0Query(ctx, prompt, norm, req); ok {
		return resp, true
	}

	return TurnResponse{}, false
}

func normalizeCommandText(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, ".!?")
	s = strings.TrimSpace(s)
	lower := strings.ToLower(s)
	for _, pfx := range []string{
		"please ", "can you please ", "could you please ",
		"can you ", "could you ", "would you ", "hey ",
	} {
		if strings.HasPrefix(lower, pfx) {
			s = strings.TrimSpace(s[len(pfx):])
			break
		}
	}
	return s
}

func stripTargetPronouns(s string) string {
	fields := strings.Fields(s)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		switch strings.ToLower(f) {
		case "this", "it", "email", "thread", "message", "the", "current", "selected":
			continue
		default:
			out = append(out, f)
		}
	}
	return strings.Join(out, " ")
}

func (a *Agent) tryTier0DraftReply(ctx context.Context, rawPrompt, _ string, req TurnRequest) (TurnResponse, bool) {
	// Preserve trailing punctuation inside draft body; strip only polite lead-in from rawPrompt.
	trimmedRaw := strings.TrimSpace(rawPrompt)
	lowerRaw := strings.ToLower(trimmedRaw)
	for _, pfx := range []string{
		"please ", "can you please ", "could you please ",
		"can you ", "could you ", "would you ", "hey ",
	} {
		if strings.HasPrefix(lowerRaw, pfx) {
			trimmedRaw = strings.TrimSpace(trimmedRaw[len(pfx):])
			break
		}
	}

	norm := trimmedRaw
	lower := strings.ToLower(norm)
	saveDraft := false
	if strings.HasPrefix(lower, "save ") {
		saveDraft = true
		lower = strings.TrimSpace(lower[5:])
		norm = strings.TrimSpace(norm[5:])
	}

	var body string
	matched := false

	// Pattern A: explicit text ("draft reply saying ...", "reply saying ...", "reply: ...", "draft a reply: ...")
	for _, pfx := range []string{
		"draft a reply saying ", "draft reply saying ", "draft a reply with ", "draft reply with ",
		"draft a reply: ", "draft reply: ",
		"reply saying ", "reply with ", "reply: ",
	} {
		if strings.HasPrefix(lower, pfx) {
			body = strings.TrimSpace(norm[len(pfx):])
			body = strings.Trim(body, `"'`)
			matched = true
			break
		}
	}

	// Pattern B: quick canned confirmations only ("reply yes", "reply ok", "reply will do", etc.)
	if !matched && strings.HasPrefix(lower, "reply ") {
		rest := strings.TrimSpace(norm[6:])
		restLower := strings.ToLower(strings.TrimRight(strings.Trim(rest, `"'`), ".!?"))
		quickMap := map[string]string{
			"yes":         "Yes, sounds good.",
			"ok":          "OK, thanks!",
			"okay":        "Okay, thanks!",
			"thanks":      "Thanks!",
			"thank you":   "Thank you!",
			"sounds good": "Sounds good!",
			"got it":      "Got it, thanks!",
			"confirmed":   "Confirmed, thank you.",
			"approved":    "Approved, thank you.",
			"will do":     "Will do, thanks!",
		}
		if canned, ok := quickMap[restLower]; ok {
			body = canned
			matched = true
		}
	}

	if !matched || body == "" {
		return TurnResponse{}, false
	}

	targets := a.resolveActionTargets(ctx, rawPrompt, req.Context, 1)
	if len(targets) == 0 {
		return TurnResponse{}, false
	}
	target := targets[0]

	act := Action{
		Type:      "draft_reply",
		PostingID: target.ID,
		TopicID:   target.TopicID,
		Body:      body,
		SaveDraft: saveDraft,
		Reason:    target.Subject,
	}
	answer := fmt.Sprintf("Prepared draft reply for %s:\n\n> %s", postingLink(target.Subject, target.ID), body)
	if saveDraft {
		answer = fmt.Sprintf("Saved draft reply for %s:\n\n> %s", postingLink(target.Subject, target.ID), body)
	}
	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, []Action{act}),
		Actions:            []Action{act},
		Matches:            []PostingSummary{target},
	}, true
}

func (a *Agent) tryTier0Screener(ctx context.Context, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	var decision string
	var rest string

	for _, pfx := range []string{"screen in ", "approve ", "allow ", "let in "} {
		if strings.HasPrefix(lower, pfx) {
			decision = "imbox"
			rest = strings.TrimSpace(norm[len(pfx):])
			break
		}
	}
	if decision == "" {
		for _, pfx := range []string{"screen out ", "deny ", "block ", "reject "} {
			if strings.HasPrefix(lower, pfx) {
				decision = "deny"
				rest = strings.TrimSpace(norm[len(pfx):])
				break
			}
		}
	}
	if decision == "" {
		return TurnResponse{}, false
	}

	// Check optional destination "to imbox|feed|the feed|paper trail"
	if decision == "imbox" {
		restLower := strings.ToLower(rest)
		for _, dest := range []struct {
			suffix string
			target string
		}{
			{" to the feed", "feedbox"},
			{" to feedbox", "feedbox"},
			{" to feed", "feedbox"},
			{" to paper trail", "trailbox"},
			{" to trailbox", "trailbox"},
			{" to trail", "trailbox"},
			{" to imbox", "imbox"},
			{" to inbox", "imbox"},
		} {
			if strings.HasSuffix(restLower, dest.suffix) {
				decision = dest.target
				rest = strings.TrimSpace(rest[:len(rest)-len(dest.suffix)])
				break
			}
		}
	}

	senderQuery := strings.TrimSpace(strings.Trim(rest, `"'`))
	if senderQuery == "" {
		return TurnResponse{}, false
	}

	matches := a.resolveClearances(ctx, senderQuery, req.Context)
	if len(matches) == 0 {
		// If user said "block <sender>" and there's no screener item, don't fake success; escalate.
		return TurnResponse{}, false
	}

	actions := make([]Action, 0, len(matches))
	var lines []string
	for _, c := range matches {
		act := Action{
			Type:        "screen",
			ClearanceID: c.ID,
			TopicID:     c.TopicID,
			Target:      decision,
			Decision:    decision,
			Reason:      nonEmptyStr(c.SenderName, c.SenderEmail),
			Undo: &UndoMetadata{
				Kind:        "screen",
				UndoAction:  "none",
				ClearanceID: c.ID,
				TopicID:     c.TopicID,
			},
		}
		if req.Execute && a.executor != nil {
			mutDecision := "approved"
			targetBox := decision
			if decision == "deny" {
				mutDecision = "denied"
				targetBox = ""
			}
			res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
				Kind:          "screen",
				ClearanceID:   c.ID,
				TopicID:       c.TopicID,
				Decision:      mutDecision,
				TargetBoxKind: targetBox,
			})
			if err != nil {
				return TurnResponse{OK: false, Tier: 0, Engine: "tier0", Error: err.Error()}, true
			}
			act.Executed = true
			act.ClientOpID = res.ClientOpID
			act.OutboxID = res.OutboxID
		}
		actions = append(actions, act)
		who := nonEmptyStr(c.SenderName, c.SenderEmail)
		lines = append(lines, fmt.Sprintf("- **%s** (`%s`) → **%s**", who, c.SenderEmail, HumanBoxName(decision)))
	}

	verb := "Screened"
	if decision == "deny" {
		verb = "Denied"
	}
	answer := fmt.Sprintf("%s %d sender(s):\n%s", verb, len(actions), strings.Join(lines, "\n"))
	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
		Actions:            actions,
	}, true
}

func (a *Agent) tryTier0Label(ctx context.Context, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	var isAdd bool
	var matched bool
	var rest string

	for _, pfx := range []string{"add label ", "apply label ", "create label ", "label ", "tag "} {
		if strings.HasPrefix(lower, pfx) {
			isAdd = true
			matched = true
			rest = strings.TrimSpace(norm[len(pfx):])
			break
		}
	}
	if !matched {
		for _, pfx := range []string{"remove label ", "delete label ", "unlabel ", "untag "} {
			if strings.HasPrefix(lower, pfx) {
				isAdd = false
				matched = true
				rest = strings.TrimSpace(norm[len(pfx):])
				break
			}
		}
	}
	if !matched || rest == "" {
		return TurnResponse{}, false
	}

	// Separate optional target clause: "... to <target>" / "... from <sender>"
	labelRaw := rest
	targetPhrase := ""
	restLower := strings.ToLower(rest)
	for _, sep := range []string{" to ", " on ", " from "} {
		if idx := strings.LastIndex(restLower, sep); idx > 0 {
			candidateTarget := strings.TrimSpace(rest[idx+len(sep):])
			// Only treat "from <sender>" as target if it looks like a target clause (not part of a label name unless "from" or "emails")
			if sep != " from " || !isAdd || strings.Contains(strings.ToLower(candidateTarget), "email") || a.hasSenderMatch(ctx, candidateTarget) || strings.HasPrefix(strings.ToLower(candidateTarget), "this") {
				labelRaw = strings.TrimSpace(rest[:idx])
				targetPhrase = candidateTarget
				break
			}
		}
	}
	labelName := strings.TrimSpace(strings.Trim(labelRaw, `"'`))
	if labelName == "" {
		return TurnResponse{}, false
	}

	targets := a.resolveActionTargets(ctx, targetPhrase, req.Context, 10)
	if len(targets) == 0 {
		return TurnResponse{}, false
	}

	labelID, resolvedName := a.resolveLabel(ctx, labelName, req.Context.AvailableLabels)
	if !isAdd && labelID == 0 {
		return TurnResponse{}, false
	}
	if resolvedName == "" {
		resolvedName = labelName
	}

	actionType := "label"
	if !isAdd {
		actionType = "unlabel"
	}

	actions := make([]Action, 0, len(targets))
	var links []string
	for _, t := range targets {
		undoAct := "unlabel"
		if !isAdd {
			undoAct = "label"
		}
		act := Action{
			Type:      actionType,
			PostingID: t.ID,
			TopicID:   t.TopicID,
			LabelID:   labelID,
			Label:     resolvedName,
			Reason:    t.Subject,
			Undo: &UndoMetadata{
				Kind:       actionType,
				UndoAction: undoAct,
				PostingID:  t.ID,
				TopicID:    t.TopicID,
				LabelID:    labelID,
				Label:      resolvedName,
			},
		}
		if req.Execute && a.executor != nil {
			var mutErr error
			var res MutationExecResult
			if isAdd && labelID == 0 {
				res, mutErr = a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "label_create",
					PostingIDs: []int64{t.ID},
					PostingID:  t.ID,
					TopicID:    t.TopicID,
					Name:       resolvedName,
				})
				if mutErr == nil && res.TempFolderID != 0 {
					labelID = res.TempFolderID
					act.LabelID = res.TempFolderID
					act.Undo.LabelID = res.TempFolderID
				}
			} else if isAdd {
				res, mutErr = a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "label_add",
					PostingIDs: []int64{t.ID},
					PostingID:  t.ID,
					TopicID:    t.TopicID,
					FolderID:   labelID,
				})
			} else {
				res, mutErr = a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "label_remove",
					PostingIDs: []int64{t.ID},
					PostingID:  t.ID,
					TopicID:    t.TopicID,
					FolderID:   labelID,
				})
			}
			if mutErr != nil {
				return TurnResponse{OK: false, Tier: 0, Engine: "tier0", Error: mutErr.Error()}, true
			}
			act.Executed = true
			act.ClientOpID = res.ClientOpID
			act.OutboxID = res.OutboxID
		}
		actions = append(actions, act)
		links = append(links, postingLink(t.Subject, t.ID))
	}

	verb := "Added label"
	if !isAdd {
		verb = "Removed label"
	}
	answer := fmt.Sprintf("%s **%s** on %s.", verb, resolvedName, strings.Join(links, ", "))
	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
		Actions:            actions,
		Matches:            targets,
	}, true
}

func (a *Agent) tryTier0Bubble(ctx context.Context, rawPrompt, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	if strings.Contains(lower, "pop bubble") || strings.Contains(lower, "unbubble") || strings.Contains(lower, "remove bubble") || strings.Contains(lower, "clear bubble") {
		targets := a.resolveActionTargets(ctx, rawPrompt, req.Context, 10)
		if len(targets) == 0 {
			return TurnResponse{}, false
		}
		actions := make([]Action, 0, len(targets))
		var links []string
		for _, t := range targets {
			act := Action{
				Type:      "pop_bubble",
				PostingID: t.ID,
				TopicID:   t.TopicID,
				Reason:    t.Subject,
				Undo: &UndoMetadata{
					Kind:       "pop_bubble",
					UndoAction: "bubble_up",
					PostingID:  t.ID,
					TopicID:    t.TopicID,
				},
			}
			if req.Execute && a.executor != nil {
				res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
					Kind:       "pop_bubble",
					PostingIDs: []int64{t.ID},
					PostingID:  t.ID,
					TopicID:    t.TopicID,
				})
				if err != nil {
					return TurnResponse{OK: false, Tier: 0, Engine: "tier0", Error: err.Error()}, true
				}
				act.Executed = true
				act.ClientOpID = res.ClientOpID
				act.OutboxID = res.OutboxID
			}
			actions = append(actions, act)
			links = append(links, postingLink(t.Subject, t.ID))
		}
		answer := fmt.Sprintf("Popped bubble on %s.", strings.Join(links, ", "))
		return TurnResponse{
			OK:                 true,
			Tier:               0,
			Engine:             "tier0",
			Answer:             answer,
			HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
			Actions:            actions,
			Matches:            targets,
		}, true
	}

	if !strings.Contains(lower, "bubble up") && !strings.HasPrefix(lower, "bubble ") {
		return TurnResponse{}, false
	}

	when := "now"
	onDate := ""
	switch {
	case reBubbleOnDate.MatchString(lower):
		m := reBubbleOnDate.FindStringSubmatch(lower)
		when = "on_date"
		onDate = m[1]
	case strings.Contains(lower, "next week"):
		when = "next_week"
	case strings.Contains(lower, "this weekend") || strings.Contains(lower, "weekend"):
		when = "weekend"
	case strings.Contains(lower, "tomorrow"):
		when = "tomorrow"
	case strings.Contains(lower, "later today") || strings.Contains(lower, "today"):
		when = "later_today"
	}

	targets := a.resolveActionTargets(ctx, rawPrompt, req.Context, 10)
	if len(targets) == 0 {
		return TurnResponse{}, false
	}
	actions := make([]Action, 0, len(targets))
	var links []string
	for _, t := range targets {
		act := Action{
			Type:      "bubble_up",
			PostingID: t.ID,
			TopicID:   t.TopicID,
			When:      when,
			OnDate:    onDate,
			Reason:    t.Subject,
			Undo: &UndoMetadata{
				Kind:       "bubble_up",
				UndoAction: "pop_bubble",
				PostingID:  t.ID,
				TopicID:    t.TopicID,
			},
		}
		if req.Execute && a.executor != nil {
			res, err := a.executor.ExecuteMutation(ctx, MutationSpec{
				Kind:       "bubble_up",
				PostingIDs: []int64{t.ID},
				PostingID:  t.ID,
				TopicID:    t.TopicID,
				Slot:       when,
				OnDate:     onDate,
			})
			if err != nil {
				return TurnResponse{OK: false, Tier: 0, Engine: "tier0", Error: err.Error()}, true
			}
			act.Executed = true
			act.ClientOpID = res.ClientOpID
			act.OutboxID = res.OutboxID
		}
		actions = append(actions, act)
		links = append(links, postingLink(t.Subject, t.ID))
	}
	labelWhen := strings.ReplaceAll(when, "_", " ")
	if onDate != "" {
		labelWhen = "on " + onDate
	}
	answer := fmt.Sprintf("Bubbled up %s (%s).", strings.Join(links, ", "), labelWhen)
	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
		Actions:            actions,
		Matches:            targets,
	}, true
}

func (a *Agent) tryTier0Triage(ctx context.Context, rawPrompt, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	clean := strings.ToLower(stripTargetPronouns(lower))

	var actionType string
	var targetBox string

	switch {
	case clean == "archive" || strings.HasPrefix(clean, "archive ") || clean == "done" || clean == "mark done":
		actionType = "move"
		targetBox = "trailbox"
	case clean == "seen" || clean == "read" || clean == "mark seen" || clean == "mark read" || clean == "mark as read" || clean == "mark as seen" || strings.HasPrefix(clean, "mark read ") || strings.HasPrefix(clean, "mark seen "):
		actionType = "mark_seen"
	case clean == "unread" || clean == "unseen" || clean == "mark unread" || clean == "mark unseen" || clean == "mark as unread" || clean == "mark as unseen" || strings.HasPrefix(clean, "mark unread ") || strings.HasPrefix(clean, "mark unseen "):
		// Note: bare "unread" without a selected posting is a query ("show unread"), so only treat bare "unread" as mark_unseen if user explicitly said "mark ..." or selected posting is open and "unread this".
		if clean == "unread" || clean == "unseen" {
			return TurnResponse{}, false
		}
		actionType = "mark_unseen"
	case clean == "trash" || clean == "delete" || strings.HasPrefix(clean, "trash ") || strings.HasPrefix(clean, "delete "):
		actionType = "trash"
	case clean == "reply later" || strings.HasPrefix(clean, "reply later ") || strings.Contains(clean, "to reply later") || strings.Contains(clean, "to laterbox"):
		actionType = "move"
		targetBox = "laterbox"
	case clean == "set aside" || strings.HasPrefix(clean, "set aside ") || strings.Contains(clean, "to set aside") || strings.Contains(clean, "to asidebox"):
		actionType = "move"
		targetBox = "asidebox"
	case strings.Contains(clean, "to paper trail") || strings.Contains(clean, "to trailbox") || strings.Contains(clean, "to trail"):
		actionType = "move"
		targetBox = "trailbox"
	case strings.Contains(clean, "to the feed") || strings.Contains(clean, "to feedbox") || strings.Contains(clean, "to feed"):
		actionType = "move"
		targetBox = "feedbox"
	case strings.Contains(clean, "to imbox") || strings.Contains(clean, "to inbox") || strings.Contains(clean, "in imbox"):
		actionType = "move"
		targetBox = "imbox"
	}

	if actionType == "" {
		return TurnResponse{}, false
	}

	// Ensure "move/send/put/file/archive/trash/mark" isn't a question like "why did this move to feed".
	if strings.HasPrefix(lower, "why ") || strings.HasPrefix(lower, "when ") || strings.HasPrefix(lower, "who ") {
		return TurnResponse{}, false
	}

	targets := a.resolveActionTargets(ctx, rawPrompt, req.Context, 10)
	if len(targets) == 0 {
		return TurnResponse{}, false
	}

	actions := make([]Action, 0, len(targets))
	var links []string
	for _, t := range targets {
		prevSeen := t.Seen
		var undo *UndoMetadata
		switch actionType {
		case "move":
			undo = &UndoMetadata{
				Kind:            "move",
				UndoAction:      "move",
				PostingID:       t.ID,
				TopicID:         t.TopicID,
				PreviousBoxKind: t.BoxKind,
			}
		case "mark_seen":
			undo = &UndoMetadata{
				Kind:         "mark_seen",
				UndoAction:   "mark_unseen",
				PostingID:    t.ID,
				TopicID:      t.TopicID,
				PreviousSeen: &prevSeen,
			}
		case "mark_unseen":
			undo = &UndoMetadata{
				Kind:         "mark_unseen",
				UndoAction:   "mark_seen",
				PostingID:    t.ID,
				TopicID:      t.TopicID,
				PreviousSeen: &prevSeen,
			}
		case "trash":
			undo = &UndoMetadata{
				Kind:            "trash",
				UndoAction:      "none",
				PostingID:       t.ID,
				TopicID:         t.TopicID,
				PreviousBoxKind: t.BoxKind,
			}
		}

		act := Action{
			Type:      actionType,
			PostingID: t.ID,
			TopicID:   t.TopicID,
			Target:    targetBox,
			Reason:    t.Subject,
			Undo:      undo,
		}

		if req.Execute && a.executor != nil {
			var spec MutationSpec
			switch actionType {
			case "move":
				spec = MutationSpec{Kind: "move", PostingIDs: []int64{t.ID}, PostingID: t.ID, TopicID: t.TopicID, TargetBoxKind: targetBox}
			case "mark_seen":
				v := true
				spec = MutationSpec{Kind: "seen", PostingIDs: []int64{t.ID}, PostingID: t.ID, TopicID: t.TopicID, Seen: &v}
			case "mark_unseen":
				v := false
				spec = MutationSpec{Kind: "seen", PostingIDs: []int64{t.ID}, PostingID: t.ID, TopicID: t.TopicID, Seen: &v}
			case "trash":
				spec = MutationSpec{Kind: "trash", PostingIDs: []int64{t.ID}, PostingID: t.ID, TopicID: t.TopicID}
			}
			res, err := a.executor.ExecuteMutation(ctx, spec)
			if err != nil {
				return TurnResponse{OK: false, Tier: 0, Engine: "tier0", Error: err.Error()}, true
			}
			act.Executed = true
			act.ClientOpID = res.ClientOpID
			act.OutboxID = res.OutboxID
		}

		actions = append(actions, act)
		links = append(links, postingLink(t.Subject, t.ID))
	}

	var answer string
	switch actionType {
	case "move":
		answer = fmt.Sprintf("Moved %s to **%s**.", strings.Join(links, ", "), HumanBoxName(targetBox))
	case "mark_seen":
		answer = fmt.Sprintf("Marked %s as read.", strings.Join(links, ", "))
	case "mark_unseen":
		answer = fmt.Sprintf("Marked %s as unread.", strings.Join(links, ", "))
	case "trash":
		answer = fmt.Sprintf("Moved %s to Trash.", strings.Join(links, ", "))
	}

	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
		Actions:            actions,
		Matches:            targets,
	}, true
}

func (a *Agent) tryTier0Summarize(ctx context.Context, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	clean := strings.ToLower(stripTargetPronouns(lower))
	isSummarize := clean == "summarize" || clean == "summary" || clean == "tldr" || clean == "tl;dr" ||
		strings.HasPrefix(lower, "summarize this") || strings.HasPrefix(lower, "summarize thread") ||
		strings.HasPrefix(lower, "summarize the thread") || strings.HasPrefix(lower, "summarize email")
	if !isSummarize {
		return TurnResponse{}, false
	}

	targets := a.resolveActionTargets(ctx, norm, req.Context, 1)
	if len(targets) == 0 {
		return TurnResponse{}, false
	}
	t := targets[0]

	// Collect entry snippets from DB if available, else fall back to ThreadPlainText / summary.
	type entrySnippet struct {
		Sender string
		Date   string
		Text   string
	}
	var snippets []entrySnippet
	if a.readDB != nil && t.TopicID > 0 {
		rows, err := a.readDB.QueryContext(ctx, `
			SELECT COALESCE(NULLIF(trim(alternative_sender_name), ''), sender_name), sender_email, created_at, body_text
			FROM entries
			WHERE topic_id = ?
			ORDER BY created_at DESC, id DESC
			LIMIT 4
		`, t.TopicID)
		if err == nil {
			for rows.Next() {
				var sn, se, ca, bt string
				if rows.Scan(&sn, &se, &ca, &bt) == nil {
					snippets = append(snippets, entrySnippet{
						Sender: nonEmptyStr(sn, se),
						Date:   shortDate(ca),
						Text:   bt,
					})
				}
			}
			_ = rows.Close()
		}
	}

	var bullets []string
	if len(snippets) > 0 {
		for i := len(snippets) - 1; i >= 0; i-- {
			s := snippets[i]
			line := firstMeaningfulSentence(s.Text, t.Subject, 220)
			if line == "" {
				line = t.Summary
			}
			if line != "" {
				bullets = append(bullets, fmt.Sprintf("- **%s** (%s): %s", s.Sender, s.Date, line))
			}
		}
	} else if txt := strings.TrimSpace(req.Context.ThreadPlainText); txt != "" {
		bullets = append(bullets, "- "+firstMeaningfulSentence(txt, t.Subject, 260))
	} else if t.Summary != "" {
		bullets = append(bullets, "- "+t.Summary)
	}

	if len(bullets) == 0 {
		return TurnResponse{}, false
	}

	sender := nonEmptyStr(t.SenderName, t.SenderEmail)
	answer := fmt.Sprintf("**Summary of %s**\nFrom **%s** (%s)\n\n%s",
		postingLink(t.Subject, t.ID), sender, HumanBoxName(t.BoxKind), strings.Join(bullets, "\n"))

	return TurnResponse{
		OK:      true,
		Tier:    0,
		Engine:  "tier0",
		Answer:  answer,
		Matches: []PostingSummary{t},
	}, true
}

func (a *Agent) tryTier0Open(ctx context.Context, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	if !strings.HasPrefix(lower, "open ") {
		return TurnResponse{}, false
	}
	targetStr := strings.TrimSpace(norm[5:])
	if targetStr == "" {
		return TurnResponse{}, false
	}

	// Box shortcut: "open imbox", "open feed", "open paper trail", etc.
	if bk := NormalizeBoxTarget(targetStr); bk != "" {
		rows, err := a.runFilteredSearch(ctx, parsedSearchFilter{BoxKind: bk}, 10)
		if err != nil {
			return TurnResponse{}, false
		}
		var ids []int64
		var lines []string
		for i, r := range rows {
			ids = append(ids, r.ID)
			if i < 5 {
				lines = append(lines, fmt.Sprintf("- %s — %s", postingLink(r.Subject, r.ID), nonEmptyStr(r.SenderName, r.SenderEmail)))
			}
		}
		var actions []Action
		if len(ids) > 0 {
			actions = append(actions, Action{
				Type:       "filter_postings",
				PostingIDs: ids,
				Summary:    HumanBoxName(bk),
			})
		}
		answer := fmt.Sprintf("**%s** (%d recent):\n%s", HumanBoxName(bk), len(rows), strings.Join(lines, "\n"))
		if len(rows) == 0 {
			answer = fmt.Sprintf("**%s** has no emails.", HumanBoxName(bk))
		}
		return TurnResponse{
			OK:                 true,
			Tier:               0,
			Engine:             "tier0",
			Answer:             answer,
			HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
			Actions:            actions,
			Matches:            rows,
		}, true
	}

	targets := a.resolveActionTargets(ctx, targetStr, req.Context, 1)
	if len(targets) == 0 {
		// Search by subject/sender directly.
		rows, err := a.runFilteredSearch(ctx, parseSearchQuery(targetStr), 1)
		if err == nil && len(rows) > 0 {
			targets = rows
		}
	}
	if len(targets) == 0 {
		return TurnResponse{}, false
	}
	t := targets[0]
	act := Action{
		Type:      "open_thread",
		PostingID: t.ID,
		TopicID:   t.TopicID,
		Reason:    t.Subject,
	}
	answer := fmt.Sprintf("Opening %s from **%s**.", postingLink(t.Subject, t.ID), nonEmptyStr(t.SenderName, t.SenderEmail))
	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, []Action{act}),
		Actions:            []Action{act},
		Matches:            []PostingSummary{t},
	}, true
}

func (a *Agent) tryTier0Query(ctx context.Context, rawPrompt, norm string, req TurnRequest) (TurnResponse, bool) {
	lower := strings.ToLower(norm)
	// Recognize fast query patterns.
	isQuery := lower == "unread" ||
		lower == "unread emails" ||
		lower == "new emails" ||
		strings.HasPrefix(lower, "unread ") ||
		strings.HasPrefix(lower, "emails from ") ||
		strings.HasPrefix(lower, "mail from ") ||
		strings.HasPrefix(lower, "messages from ") ||
		strings.HasPrefix(lower, "threads from ") ||
		strings.HasPrefix(lower, "from ") ||
		strings.HasPrefix(lower, "attachments ") ||
		strings.HasPrefix(lower, "pdfs ") ||
		strings.HasPrefix(lower, "files ") ||
		strings.HasPrefix(lower, "find ") ||
		strings.HasPrefix(lower, "search ") ||
		strings.HasPrefix(lower, "show ") ||
		strings.HasPrefix(lower, "list ")
	if !isQuery {
		return TurnResponse{}, false
	}

	// Special default: bare "unread" / "unread emails" defaults to imbox unread first.
	parsed := parseSearchQuery(norm)
	if (lower == "unread" || lower == "unread emails" || lower == "new emails" || lower == "show unread") && parsed.BoxKind == "" {
		parsed.BoxKind = "imbox"
		parsed.UnreadOnly = true
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	rows, err := a.runFilteredSearch(ctx, parsed, limit)
	if err != nil {
		return TurnResponse{OK: false, Tier: 0, Engine: "tier0", Error: err.Error()}, true
	}

	// If conceptual query yielded 0 local hits, let Tier 1 / Tier 2 handle it!
	if len(rows) == 0 && parsed.Conceptual {
		return TurnResponse{}, false
	}

	if len(rows) == 0 {
		answer := fmt.Sprintf("No matching emails found for %q.", rawPrompt)
		return TurnResponse{
			OK:      true,
			Tier:    0,
			Engine:  "tier0",
			Answer:  answer,
			Matches: []PostingSummary{},
		}, true
	}

	ids := make([]int64, len(rows))
	var lines []string
	for i, r := range rows {
		ids[i] = r.ID
		if i < 10 {
			who := nonEmptyStr(r.SenderName, r.SenderEmail)
			unreadTag := ""
			if !r.Seen {
				unreadTag = " *(unread)*"
			}
			attTag := ""
			if r.HasAttachments {
				attTag = " [att]"
			}
			lines = append(lines, fmt.Sprintf("- %s — %s (%s)%s%s",
				postingLink(r.Subject, r.ID), who, HumanBoxName(r.BoxKind), unreadTag, attTag))
		}
	}
	summary := buildSearchSummary(parsed, len(rows))
	answer := summary + "\n\n" + strings.Join(lines, "\n")
	if len(rows) > 10 {
		answer += fmt.Sprintf("\n\nShowing top 10 of %d matches.", len(rows))
	}

	act := Action{
		Type:       "filter_postings",
		PostingIDs: ids,
		Summary:    summary,
	}
	return TurnResponse{
		OK:                 true,
		Tier:               0,
		Engine:             "tier0",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, []Action{act}),
		Actions:            []Action{act},
		Matches:            rows,
	}, true
}

func extractActionTargetQuery(prompt string) string {
	work := strings.ToLower(strings.TrimSpace(prompt))
	for _, pfx := range []string{"please ", "can you ", "could you "} {
		if strings.HasPrefix(work, pfx) {
			work = strings.TrimSpace(work[len(pfx):])
		}
	}
	for _, pfx := range []string{
		"move ", "send ", "put ", "file ", "archive ", "trash ", "delete ",
		"mark read ", "mark seen ", "mark unread ", "mark unseen ", "mark ",
		"bubble up ", "pop bubble on ",
	} {
		if strings.HasPrefix(work, pfx) {
			work = strings.TrimSpace(work[len(pfx):])
			break
		}
	}
	for _, dest := range []string{
		" to the feed", " to feedbox", " to feed",
		" into the feed", " into feedbox", " into feed",
		" to paper trail", " to trailbox", " to trail",
		" into paper trail", " into trailbox", " into trail",
		" to reply later", " to laterbox",
		" into reply later", " into laterbox",
		" to set aside", " to asidebox",
		" into set aside", " into asidebox",
		" to imbox", " to inbox",
		" into imbox", " into inbox",
		" as read", " as seen", " as unread", " as unseen",
	} {
		if idx := strings.Index(work, dest); idx > 0 {
			work = strings.TrimSpace(work[:idx] + " " + work[idx+len(dest):])
		}
	}
	work = strings.ReplaceAll(work, " matching ", " ")
	return strings.TrimSpace(work)
}

func (a *Agent) resolveActionTargets(ctx context.Context, prompt string, tctx TurnContext, maxTargets int) []PostingSummary {
	if maxTargets <= 0 {
		maxTargets = 10
	}
	// 1. Explicit posting/topic ID in prompt.
	if m := reExplicitPostingID.FindStringSubmatch(prompt); len(m) > 0 {
		idStr := m[1]
		if idStr == "" && len(m) > 2 {
			idStr = m[2]
		}
		if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id > 0 {
			if p, ok := a.lookupPostingByIDOrTopic(ctx, id, tctx); ok {
				return []PostingSummary{p}
			}
		}
	}

	// 2. Explicit "from <sender>" or "matching <terms>" in prompt.
	lower := strings.ToLower(prompt)
	hasSenderOrMatch := strings.Contains(lower, " from ") || strings.HasPrefix(lower, "from ") || strings.Contains(lower, " matching ")
	if hasSenderOrMatch {
		parsed := parseSearchQuery(extractActionTargetQuery(prompt))
		if parsed.SenderHint != "" || parsed.FTSQuery != "" {
			if rows, err := a.runFilteredSearch(ctx, parsed, maxTargets); err == nil && len(rows) > 0 {
				return rows
			}
		}
	}

	// 3. Selected posting or topic from UI/CLI context.
	if tctx.SelectedPostingID > 0 {
		if p, ok := a.lookupPostingByIDOrTopic(ctx, tctx.SelectedPostingID, tctx); ok {
			return []PostingSummary{p}
		}
		return []PostingSummary{{
			ID:         tctx.SelectedPostingID,
			TopicID:    tctx.SelectedTopicID,
			BoxKind:    tctx.SelectedBoxKind,
			Subject:    tctx.SelectedSubject,
			SenderName: tctx.SelectedSender,
		}}
	}
	if tctx.SelectedTopicID > 0 {
		if p, ok := a.lookupPostingByTopicID(ctx, tctx.SelectedTopicID); ok {
			return []PostingSummary{p}
		}
	}

	// 4. If prompt directly names a visible posting's sender or subject (e.g. "archive LedgerFlow").
	stripped := strings.TrimSpace(stripTargetPronouns(lower))
	if stripped != "" && len(tctx.VisiblePostings) > 0 {
		var matched []PostingSummary
		for _, vp := range tctx.VisiblePostings {
			if strings.Contains(strings.ToLower(vp.SenderName), stripped) ||
				strings.Contains(strings.ToLower(vp.SenderEmail), stripped) ||
				strings.Contains(strings.ToLower(vp.Subject), stripped) {
				matched = append(matched, vp)
				if len(matched) >= maxTargets {
					break
				}
			}
		}
		if len(matched) > 0 {
			return matched
		}
	}

	return nil
}

func (a *Agent) lookupPostingByIDOrTopic(ctx context.Context, id int64, tctx TurnContext) (PostingSummary, bool) {
	for _, vp := range tctx.VisiblePostings {
		if vp.ID == id {
			return vp, true
		}
	}
	if a.readDB != nil {
		rows, err := queryPostingSummaries(ctx, a.readDB, `
			SELECT id, topic_id, box_kind, subject, summary,
				COALESCE(NULLIF(trim(alternative_sender_name), ''), sender_name), sender_email, seen, bubbled_up, active_at, has_attachments
			FROM postings WHERE id = ? LIMIT 1
		`, id)
		if err == nil && len(rows) > 0 {
			return rows[0], true
		}
		return a.lookupPostingByTopicID(ctx, id)
	}
	return PostingSummary{}, false
}

func (a *Agent) lookupPostingByTopicID(ctx context.Context, topicID int64) (PostingSummary, bool) {
	if a.readDB == nil || topicID <= 0 {
		return PostingSummary{}, false
	}
	rows, err := queryPostingSummaries(ctx, a.readDB, `
		SELECT id, topic_id, box_kind, subject, summary,
			COALESCE(NULLIF(trim(alternative_sender_name), ''), sender_name), sender_email, seen, bubbled_up, active_at, has_attachments
		FROM postings WHERE topic_id = ? ORDER BY CASE WHEN box_kind = 'sentbox' THEN 1 ELSE 0 END ASC, id DESC LIMIT 1
	`, topicID)
	if err == nil && len(rows) > 0 {
		return rows[0], true
	}
	return PostingSummary{}, false
}

func (a *Agent) resolveClearances(ctx context.Context, senderQuery string, tctx TurnContext) []ClearanceSummary {
	q := strings.ToLower(strings.TrimSpace(senderQuery))
	var out []ClearanceSummary
	seen := make(map[int64]bool)

	for _, c := range tctx.ScreenerItems {
		if q == "all" || strings.Contains(strings.ToLower(c.SenderName), q) ||
			strings.Contains(strings.ToLower(c.SenderEmail), q) ||
			strings.Contains(strings.ToLower(c.Subject), q) {
			seen[c.ID] = true
			out = append(out, c)
		}
	}
	if len(out) > 0 || a.readDB == nil {
		return out
	}

	var rows *sql.Rows
	var err error
	if q == "all" {
		rows, err = a.readDB.QueryContext(ctx, `
			SELECT id, topic_id, sender_name, sender_email, subject, summary
			FROM clearances ORDER BY created_at DESC, id DESC LIMIT 25
		`)
	} else {
		like := "%" + escapeSQLiteLike(q) + "%"
		rows, err = a.readDB.QueryContext(ctx, `
			SELECT id, topic_id, sender_name, sender_email, subject, summary
			FROM clearances
			WHERE lower(sender_name) LIKE ? ESCAPE '\'
			   OR lower(sender_email) LIKE ? ESCAPE '\'
			   OR lower(subject) LIKE ? ESCAPE '\'
			ORDER BY created_at DESC, id DESC LIMIT 10
		`, like, like, like)
	}
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var c ClearanceSummary
		if rows.Scan(&c.ID, &c.TopicID, &c.SenderName, &c.SenderEmail, &c.Subject, &c.Summary) == nil {
			if !seen[c.ID] {
				seen[c.ID] = true
				out = append(out, c)
			}
		}
	}
	return out
}

func (a *Agent) resolveLabel(ctx context.Context, name string, ctxLabels []LabelRef) (int64, string) {
	trimmed := strings.TrimSpace(name)
	for _, l := range ctxLabels {
		if strings.EqualFold(l.Name, trimmed) {
			return l.ID, l.Name
		}
	}
	if a.readDB != nil {
		var id int64
		var dbName string
		err := a.readDB.QueryRowContext(ctx, `SELECT id, name FROM folders WHERE lower(name) = lower(?) LIMIT 1`, trimmed).Scan(&id, &dbName)
		if err == nil && id != 0 {
			return id, dbName
		}
	}
	return 0, trimmed
}

func (a *Agent) hasSenderMatch(ctx context.Context, candidate string) bool {
	if a.readDB == nil {
		return false
	}
	like := "%" + escapeSQLiteLike(strings.ToLower(strings.TrimSpace(candidate))) + "%"
	var exists int
	err := a.readDB.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM postings WHERE lower(sender_name) LIKE ? ESCAPE '\' OR lower(alternative_sender_name) LIKE ? ESCAPE '\' OR lower(sender_email) LIKE ? ESCAPE '\')
	`, like, like, like).Scan(&exists)
	return err == nil && exists != 0
}

func firstMeaningfulSentence(bodyText, subject string, maxLen int) string {
	txt := strings.TrimSpace(bodyText)
	if txt == "" {
		return ""
	}
	lines := strings.Split(txt, "\n")
	var picked []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" || strings.EqualFold(t, strings.TrimSpace(subject)) || strings.HasPrefix(t, "[Attachment:") {
			continue
		}
		picked = append(picked, t)
		if len(strings.Join(picked, " ")) >= maxLen {
			break
		}
	}
	joined := strings.Join(picked, " ")
	if len(joined) > maxLen {
		joined = strings.TrimSpace(joined[:maxLen-1]) + "…"
	}
	return joined
}

func shortDate(iso string) string {
	if len(iso) >= 10 {
		return iso[:10]
	}
	return iso
}

func nonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
