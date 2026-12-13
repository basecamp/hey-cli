package mcpserver

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/basecamp/mcp/mcptest"
)

// withheldActions maps each withheld operation's action name to the tool its mapped
// tag would serve it in, read from the model as synced.
func withheldActions(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, d := range loadForTest(t).Domains {
		for _, op := range d.Operations {
			if _, ok := withheld[op.ID]; ok {
				out[op.Action] = d.Tool
			}
		}
	}
	return out
}

// A withheld operation is one the model still serves through a mapped tag: once
// hey-sdk moves it elsewhere, its entry is stale and goes. The list is named here,
// not read from withheld, so dropping an entry fails.
func TestWithheldOperationsAreMappedOperations(t *testing.T) {
	got := withheldActions(t)
	want := map[string]string{
		"create_sudo_session": "hey_identity",
		"delete_all_drafts":   "hey_threads",
	}
	if !maps.Equal(got, want) {
		t.Errorf("withheld actions = %v, want %v", got, want)
	}
}

// No tool list offers a withheld action, read-only or not: no tool's name,
// description or schema names it. The model as synced does, so a resync that keeps
// them is held off by withholdOperations, not by the model.
func TestToolListsNeverOfferWithheldActions(t *testing.T) {
	names := []string{"create_sudo_session", "CreateSudoSession", "delete_all_drafts", "DeleteAllDrafts"}
	model, err := json.Marshal(loadForTest(t).Domains)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"create_sudo_session", "delete_all_drafts"} {
		if !strings.Contains(string(model), name) {
			t.Fatalf("the synced model no longer carries %s: retire it from withheld", name)
		}
	}
	for label, cfg := range map[string]Config{"read-write": {}, "read-only": {ReadOnly: true}} {
		t.Run(label, func(t *testing.T) {
			_, session := connect(t, &fakeAPI{}, cfg)
			listed, err := json.Marshal(mcptest.ListTools(t, session))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				if strings.Contains(string(listed), name) {
					t.Errorf("a tool list offers %s", name)
				}
			}
		})
	}
}

// A direct call to a withheld action, or to describe it, is refused before any
// request reaches HEY, and the refusal doesn't echo what was passed.
func TestWithheldCallIsRefusedBeforeAnyRequest(t *testing.T) {
	actions := withheldActions(t)
	for _, action := range slices.Sorted(maps.Keys(actions)) {
		tool := actions[action]
		t.Run(action, func(t *testing.T) {
			api := &fakeAPI{}
			_, session := connect(t, api, Config{})
			text, isError := mcptest.CallText(t, session, tool,
				map[string]any{"action": action, "params": map[string]any{"password": "hunter2"}})
			if !isError {
				t.Errorf("%s was served: %s", action, text)
			}
			if strings.Contains(text, "hunter2") {
				t.Errorf("the refusal echoes the params: %s", text)
			}
			text, isError = mcptest.CallText(t, session, tool,
				map[string]any{"action": "describe", "params": map[string]any{"action": action}})
			if !isError {
				t.Errorf("describe %s answered: %s", action, text)
			}
			if api.method != "" {
				t.Errorf("HEY was asked %s %s", api.method, api.path)
			}
		})
	}
}
