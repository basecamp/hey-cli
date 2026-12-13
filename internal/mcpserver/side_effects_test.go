package mcpserver

import (
	"strings"
	"testing"

	"github.com/basecamp/mcp/mcptest"
)

// Each served action that can send mail says so: its summary, which the tool description
// lists, and its describe doc lead with the effect, a sentence of the model's that the
// effect contradicts is gone, and the ones no opposite action undoes are destructive.
func TestSideEffectsAreDescribedAndAnnotated(t *testing.T) {
	model := loadForTest(t)
	cat := loadForTest(t)
	describeSideEffects(cat)
	found := map[string]bool{}
	for i, d := range cat.Domains {
		for j, op := range d.Operations {
			effect := effectOf(op.ID)
			if effect == "" {
				continue
			}
			found[op.ID] = true
			before := model.Domains[i].Operations[j]
			if !strings.HasSuffix(op.Summary, effect) {
				t.Errorf("%s summary = %q, want it to end with the effect", op.ID, op.Summary)
			}
			if !strings.HasPrefix(op.Doc, effect) {
				t.Errorf("%s doc doesn't lead with the effect", op.ID)
			}
			if stale := staleDocs[op.ID]; stale != "" {
				if !strings.Contains(before.Doc, stale) {
					t.Errorf("%s: hey-sdk's doc no longer says %q; drop it from staleDocs", op.ID, stale)
				}
				if strings.Contains(op.Doc, stale) {
					t.Errorf("%s doc still says %q", op.ID, stale)
				}
			}
			if want := before.Destructive || irreversible[op.ID]; op.Destructive != want {
				t.Errorf("%s destructive = %v, want %v", op.ID, op.Destructive, want)
			}
		}
	}
	for id := range localEffects {
		if !found[id] {
			t.Errorf("%s has a described effect and isn't in the catalog", id)
		}
		if _, ok := sideEffects[id]; ok {
			t.Errorf("%s is described as both open-world and local", id)
		}
	}
	for id := range sideEffects {
		if !found[id] {
			t.Errorf("%s has a described effect and isn't in the catalog", id)
		}
	}
	for id := range irreversible {
		if effectOf(id) == "" {
			t.Errorf("%s is marked irreversible with no described effect", id)
		}
	}
}

// A tool serving an action that can send mail, other than a draft save, says
// openWorldHint true; the gateway's own hint is false on every tool. Read-only, no such
// action is served and the tool says false.
func TestOpenWorldHintFollowsTheModel(t *testing.T) {
	_, session := connect(t, &fakeAPI{}, Config{})
	tools := mcptest.ListTools(t, session)
	opened := 0
	for name, tool := range tools {
		if tool.Annotations == nil || tool.Annotations.OpenWorldHint == nil {
			continue
		}
		if *tool.Annotations.OpenWorldHint {
			opened++
		}
		if name == "hey_contacts" && *tool.Annotations.OpenWorldHint {
			t.Errorf("hey_contacts says openWorldHint true")
		}
	}
	threads := tools["hey_threads"]
	if threads == nil || threads.Annotations == nil || threads.Annotations.OpenWorldHint == nil || !*threads.Annotations.OpenWorldHint {
		t.Errorf("hey_threads serves mark_entry_spam and restore_entry, and doesn't say openWorldHint true")
	}
	if threads != nil && !strings.Contains(threads.Description, "Can send mail") {
		t.Errorf("hey_threads' description doesn't name the mail its actions can send")
	}
	if opened == 0 {
		t.Errorf("no tool says openWorldHint true")
	}

	_, readOnly := connect(t, &fakeAPI{}, Config{ReadOnly: true})
	for name, tool := range mcptest.ListTools(t, readOnly) {
		if tool.Annotations != nil && tool.Annotations.OpenWorldHint != nil && *tool.Annotations.OpenWorldHint {
			t.Errorf("read-only %s says openWorldHint true", name)
		}
	}
}
