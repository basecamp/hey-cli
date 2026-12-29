package cmd

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const workflowIdentityJSON = `{
	"id":1,
	"accounts":[
		{"id":1,"name":"Personal","purpose":"home","status":"active"},
		{"id":2,"name":"Work","purpose":"work","status":"active"}
	],
	"all_users":[],
	"senders":[]
}`

func TestWorkflowsCommandListsEveryLinkedAccount(t *testing.T) {
	response, err := runJSONCommand(t, workflowHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/workflows.json":
			_, _ = io.WriteString(w, `[{"id":101,"name":"Home projects","account_id":1},{"id":202,"name":"Hiring","account_id":2},{"id":203,"name":"Sales pipeline","account_id":2}]`)
		default:
			http.NotFound(w, r)
		}
	}), "workflow", "list")
	if err != nil {
		t.Fatalf("execute workflows: %v", err)
	}
	if response.Summary != "3 workflows" {
		t.Errorf("summary = %q", response.Summary)
	}
	items := response.Data.([]any)
	if len(items) != 3 {
		t.Fatalf("items = %#v", items)
	}
	first := items[0].(map[string]any)
	if first["id"] != float64(101) || first["account_id"] != float64(1) || first["account_name"] != "Personal" {
		t.Errorf("first workflow = %#v", first)
	}
}

func TestWorkflowsCommandHonorsSelectedAccount(t *testing.T) {
	var listed []string
	response, err := runJSONCommand(t, workflowHandler(t, func(w http.ResponseWriter, r *http.Request) {
		listed = append(listed, r.URL.Path)
		if r.URL.Path != "/workflows.json" || r.URL.Query().Get("filtered_account_id") != "2" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `[{"id":101,"name":"Home projects","account_id":1},{"id":202,"name":"Hiring","account_id":2}]`)
	}), "workflow", "list", "--account", "2")
	if err != nil {
		t.Fatalf("execute account-scoped workflows: %v", err)
	}
	if len(listed) != 1 || len(response.Data.([]any)) != 1 {
		t.Errorf("listed = %v, response = %#v", listed, response)
	}
}

func TestWorkflowsCommandLimitAndFormats(t *testing.T) {
	handler := workflowHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/workflows.json" {
			_, _ = io.WriteString(w, `[{"id":101,"name":"Home projects","account_id":1},{"id":102,"name":"Travel plans","account_id":1},{"id":201,"name":"Hiring","account_id":2},{"id":202,"name":"Sales pipeline","account_id":2}]`)
			return
		}
		http.NotFound(w, r)
	})

	response, err := runJSONCommand(t, handler, "workflow", "list", "--limit", "1")
	if err != nil {
		t.Fatalf("execute workflows --limit: %v", err)
	}
	if response.Summary != "1 workflow" || response.Notice != "Showing 1 of 4 results. Use --all to see everything." {
		t.Errorf("response = %#v", response)
	}

	ids, err := runFormattedCommand(t, handler, []string{"--ids-only"}, "workflow", "list", "--limit", "1", "--all")
	if err != nil || ids != "101\n102\n201\n202\n" {
		t.Errorf("ids = %q, err = %v", ids, err)
	}
	count, err := runFormattedCommand(t, handler, []string{"--count"}, "workflow", "list")
	if err != nil || count != "4\n" {
		t.Errorf("count = %q, err = %v", count, err)
	}
	markdown, err := runFormattedCommand(t, handler, []string{"--markdown"}, "workflow", "list", "--limit", "1")
	if err != nil || !strings.Contains(markdown, "| account_id |") || !strings.Contains(markdown, "Home projects") {
		t.Errorf("markdown = %q, err = %v", markdown, err)
	}
	styled, err := runStyledCommand(t, handler, "workflow", "list", "--limit", "1")
	if err != nil || !strings.Contains(styled, "Account ID") || !strings.Contains(styled, "Home projects") {
		t.Errorf("styled = %q, err = %v", styled, err)
	}
}

func TestWorkflowsCommandPreservesEmptyList(t *testing.T) {
	response, err := runJSONCommand(t, workflowHandler(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[]`)
	}), "workflow", "list")
	if err != nil {
		t.Fatalf("execute workflows: %v", err)
	}
	items, ok := response.Data.([]any)
	if !ok || len(items) != 0 || response.Summary != "0 workflows" {
		t.Errorf("response = %#v", response)
	}
}

func TestWorkflowCommandReturnsStagesInPositionOrder(t *testing.T) {
	response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/workflows/8801.json" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":8801,"name":"Hiring","app_url":"/workflows/8801","stages":[{"id":5512,"name":"Applied"},{"id":5513,"name":"Interviewing"}]}`)
	}), "workflow", "8801")
	if err != nil {
		t.Fatalf("execute workflow: %v", err)
	}
	if response.Summary != "Workflow 8801 with 2 stages" {
		t.Errorf("summary = %q", response.Summary)
	}
	detail := response.Data.(map[string]any)
	stages := detail["stages"].([]any)
	if stages[0].(map[string]any)["id"] != float64(5512) || stages[1].(map[string]any)["name"] != "Interviewing" {
		t.Errorf("stages = %#v", stages)
	}
}

func TestWorkflowCommandOutputFormats(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":8801,"name":"Hiring","stages":[{"id":5512,"name":"Applied"},{"id":5513,"name":"Interviewing"}]}`)
	})
	ids, err := runFormattedCommand(t, handler, []string{"--ids-only"}, "workflow", "8801")
	if err != nil || ids != "5512\n5513\n" {
		t.Errorf("ids = %q, err = %v", ids, err)
	}
	count, err := runFormattedCommand(t, handler, []string{"--count"}, "workflow", "8801")
	if err != nil || count != "2\n" {
		t.Errorf("count = %q, err = %v", count, err)
	}
	markdown, err := runFormattedCommand(t, handler, []string{"--markdown"}, "workflow", "8801")
	if err != nil || !strings.Contains(markdown, "# Hiring") || !strings.Contains(markdown, "| 5512 | Applied |") {
		t.Errorf("markdown = %q, err = %v", markdown, err)
	}
	styled, err := runStyledCommand(t, handler, "workflow", "8801")
	if err != nil || !strings.Contains(styled, "Workflow: Hiring (8801)") || !strings.Contains(styled, "Interviewing") {
		t.Errorf("styled = %q, err = %v", styled, err)
	}
}

func TestWorkflowStageViewListsThreads(t *testing.T) {
	response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/workflows/8801/stages/5512" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Accept"); got != "text/html" {
			t.Errorf("Accept = %q, want text/html", got)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<section id="container_workflow_stage_5512"><h2>Applied</h2><div id="topic_4471829" data-identifier="91"><h3>Application</h3><p class="card__detail">3 emails</p></div></section>`)
	}), "workflow", "stage", "view", "8801", "5512")
	if err != nil {
		t.Fatalf("execute workflow stage view: %v", err)
	}
	if response.Summary != "1 thread in workflow stage Applied" {
		t.Errorf("summary = %q", response.Summary)
	}
	stage, ok := response.Data.(map[string]any)
	if !ok || stage["id"] != float64(5512) || stage["name"] != "Applied" {
		t.Fatalf("stage = %#v", response.Data)
	}
	topics, ok := stage["topics"].([]any)
	if !ok || len(topics) != 1 {
		t.Fatalf("topics = %#v", stage["topics"])
	}
	topic := topics[0].(map[string]any)
	if topic["topic_id"] != float64(4471829) || topic["entry_count"] != float64(3) || topic["subject"] != "Application" {
		t.Errorf("topic = %#v", topic)
	}
}

func TestWorkflowStageViewOutputFormats(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<section id="container_workflow_stage_5512"><h2>Applied</h2><div id="topic_4471829" data-identifier="91"><h3>Application</h3><p class="card__detail">3 emails</p></div></section>`)
	})

	ids, err := runFormattedCommand(t, handler, []string{"--ids-only"}, "workflow", "stage", "view", "8801", "5512")
	if err != nil || ids != "4471829\n" {
		t.Errorf("ids = %q, err = %v", ids, err)
	}
	count, err := runFormattedCommand(t, handler, []string{"--count"}, "workflow", "stage", "view", "8801", "5512")
	if err != nil || count != "1\n" {
		t.Errorf("count = %q, err = %v", count, err)
	}
	markdown, err := runFormattedCommand(t, handler, []string{"--markdown"}, "workflow", "stage", "view", "8801", "5512")
	wantMarkdown := "| entry_count | subject | topic_id |\n| --- | --- | --- |\n| 3 | Application | 4471829 |\n"
	if err != nil || markdown != wantMarkdown {
		t.Errorf("markdown = %q, err = %v", markdown, err)
	}
	styled, err := runStyledCommand(t, handler, "workflow", "stage", "view", "8801", "5512")
	if err != nil || !strings.Contains(styled, "Thread") || !strings.Contains(styled, "Application") || !strings.Contains(styled, "3") {
		t.Errorf("styled = %q, err = %v", styled, err)
	}
}

func TestWorkflowMarkdownEscapesMetadata(t *testing.T) {
	cmd := newWorkflowCommand().cmd
	var output strings.Builder
	cmd.SetOut(&output)
	if err := writeWorkflowMarkdown(cmd, workflowDetailView{
		ID:   8801,
		Name: `[Hiring](https://example.invalid)`,
		Stages: []workflowStageView{{
			ID:   5512,
			Name: `[Applied](https://example.invalid)`,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "[Hiring](") || !strings.Contains(output.String(), `\[Hiring\]\(https\:\/\/example\.invalid\)`) {
		t.Errorf("unsafe Markdown output: %q", output.String())
	}
}

func TestWorkflowMarkdownSurfacesWriteFailure(t *testing.T) {
	cmd := newWorkflowCommand().cmd
	cmd.SetOut(failingWriter{})
	if err := writeWorkflowMarkdown(cmd, workflowDetailView{ID: 8801, Name: "Hiring"}); err == nil {
		t.Fatal("expected the write failure")
	}
}

func TestWorkflowStyledOutputSanitizesNames(t *testing.T) {
	dangerous := "Hiring\x1b[31m\nspoofed"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":8801,"name":"Hiring\u001b[31m\nspoofed","stages":[{"id":5512,"name":"Applied\u001b[2J"}]}`)
	})
	styled, err := runStyledCommand(t, handler, "workflow", "8801")
	if err != nil {
		t.Fatalf("styled workflow: %v", err)
	}
	if strings.Contains(styled, "\x1b[31m") || strings.Contains(styled, "\nspoofed") || !strings.Contains(styled, "Hiring spoofed") {
		t.Errorf("unsafe styled output for %q: %q", dangerous, styled)
	}
}

func TestWorkflowCreateUsesTheOnlyLinkedAccount(t *testing.T) {
	oneAccountIdentity := `{
		"id":1,
		"accounts":[{"id":1,"name":"Personal","purpose":"home","status":"active"}],
		"all_users":[],
		"senders":[]
	}`
	response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/identity.json":
			_, _ = io.WriteString(w, oneAccountIdentity)
		case "/workflows.json":
			if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("request = %s, Content-Type %q", r.Method, r.Header.Get("Content-Type"))
			}
			var body struct {
				AccountID int64 `json:"account_id"`
				Workflow  struct {
					Name string `json:"name"`
				} `json:"workflow"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if body.AccountID != 1 || body.Workflow.Name != "Hiring" {
				t.Errorf("body = %+v", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":8801,"name":"Hiring","account_id":1}`)
		default:
			http.NotFound(w, r)
		}
	}), "workflow", "create", "Hiring")
	if err != nil {
		t.Fatalf("create workflow: %v", err)
	}
	if response.Summary != `Workflow "Hiring" created` || response.Data != nil {
		t.Errorf("response = %#v", response)
	}
}

func TestWorkflowCreateRequiresAnAccountWhenSeveralAreAvailable(t *testing.T) {
	var writes atomic.Int32
	_, err := runJSONCommand(t, workflowHandler(t, func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
	}), "workflow", "create", "Hiring")
	if err == nil || !strings.Contains(err.Error(), "requires one linked mail account") {
		t.Fatalf("error = %v", err)
	}
	if writes.Load() != 0 {
		t.Errorf("writes = %d", writes.Load())
	}
}

func TestWorkflowMutationCommands(t *testing.T) {
	tests := []struct {
		name, method, path, body, response, wantSummary string
		args                                            []string
	}{
		{name: "update", args: []string{"workflow", "update", "8801", "--name", "Recruiting"}, method: http.MethodPatch, path: "/workflows/8801.json", body: `{"workflow":{"name":"Recruiting"}}`, wantSummary: `Workflow 8801 renamed to "Recruiting"`},
		{name: "delete", args: []string{"workflow", "delete", "8801"}, method: http.MethodDelete, path: "/workflows/8801.json", wantSummary: "Workflow 8801 deleted"},
		{name: "create stage", args: []string{"workflow", "stage", "create", "8801"}, method: http.MethodPost, path: "/workflows/8801/stages.json", body: `{}`, response: `{"id":5514,"name":"Untitled"}`, wantSummary: "Untitled stage added to workflow 8801"},
		{name: "update stage", args: []string{"workflow", "stage", "update", "8801", "5512", "--name", "Applied"}, method: http.MethodPatch, path: "/workflows/8801/stages/5512.json", body: `{"workflow_stage":{"name":"Applied"}}`, wantSummary: `Stage 5512 renamed to "Applied"`},
		{name: "delete stage", args: []string{"workflow", "stage", "delete", "8801", "5512"}, method: http.MethodDelete, path: "/workflows/8801/stages/5512.json", wantSummary: "Stage 5512 deleted from workflow 8801"},
		{name: "move", args: []string{"workflow", "move", "4471829", "--workflow", "8801", "--to", "5513"}, method: http.MethodPatch, path: "/topics/4471829/workflows/8801/stagings.json", body: `{"workflow_staging":{"workflow_stage_id":5513}}`, wantSummary: "1 thread moved to workflow 8801 stage 5513"},
		{name: "remove", args: []string{"workflow", "remove", "4471829", "--from", "8801"}, method: http.MethodDelete, path: "/topics/4471829/workflows/8801/stagings.json", wantSummary: "1 thread removed from workflow 8801"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tt.method || r.URL.Path != tt.path || r.Header.Get("Accept") != "application/json" {
					t.Errorf("request = %s %s (%s), want %s %s as JSON", r.Method, r.URL.Path, r.Header.Get("Accept"), tt.method, tt.path)
					http.NotFound(w, r)
					return
				}
				body, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					t.Error(readErr)
				}
				if tt.body == "" {
					if len(body) != 0 {
						t.Errorf("unexpected body: %s", body)
					}
				} else {
					var got, want any
					if err := json.Unmarshal(body, &got); err != nil {
						t.Error(err)
					}
					if err := json.Unmarshal([]byte(tt.body), &want); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("body = %s, want %s", body, tt.body)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				if tt.response != "" {
					w.WriteHeader(http.StatusCreated)
					_, _ = io.WriteString(w, tt.response)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			}), tt.args...)
			if err != nil {
				t.Fatalf("execute %v: %v", tt.args, err)
			}
			if response.Summary != tt.wantSummary || response.Data != nil {
				t.Errorf("response = %#v", response)
			}
		})
	}
}

func TestWorkflowAddSetsRequestedStageForNewAndExistingMembership(t *testing.T) {
	for _, initial := range []int64{0, 5513} {
		t.Run(strconv.FormatInt(initial, 10), func(t *testing.T) {
			var requests atomic.Int32
			var stage atomic.Int64
			stage.Store(initial)
			response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request := requests.Add(1)
				method := http.MethodPost
				if request == 2 {
					method = http.MethodPatch
				}
				if r.Method != method || r.URL.Path != "/topics/4471829/workflows/8801/stagings.json" {
					t.Errorf("request = %s %s, want %s staging", r.Method, r.URL.Path, method)
				}
				var body struct {
					Staging struct {
						StageID int64 `json:"workflow_stage_id"`
					} `json:"workflow_staging"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if body.Staging.StageID != 5512 {
					t.Errorf("body = %+v", body)
				}
				// POST creates a new membership, but is a no-op for an existing one.
				if r.Method == http.MethodPatch || stage.Load() == 0 {
					stage.Store(body.Staging.StageID)
				}
				w.WriteHeader(http.StatusNoContent)
			}), "workflow", "add", "4471829", "--to", "8801", "--stage", "5512")
			if err != nil {
				t.Fatalf("add to workflow: %v", err)
			}
			if requests.Load() != 2 || stage.Load() != 5512 || response.Summary != "1 thread added to workflow 8801 stage 5512" {
				t.Errorf("requests = %d, stage = %d, response = %#v", requests.Load(), stage.Load(), response)
			}
		})
	}
}

func TestWorkflowAddReportsMoveFailure(t *testing.T) {
	var requests atomic.Int32
	response, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, "invalid stage", http.StatusUnprocessableEntity)
	}), "workflow", "add", "4471829", "--to", "8801", "--stage", "5512")
	if err == nil || requests.Load() != 2 || response.Summary != "" {
		t.Errorf("error = %v, requests = %d, response = %+v", err, requests.Load(), response)
	}
}

func TestWorkflowAddSurfacesStageSelectionError(t *testing.T) {
	var requests atomic.Int32
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "invalid stage", http.StatusUnprocessableEntity)
	}), "workflow", "add", "4471829", "--to", "8801", "--stage", "9999")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "validation") {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 1 {
		t.Errorf("requests = %d, want one JSON staging request", requests.Load())
	}
}

func TestWorkflowCommandValidation(t *testing.T) {
	tests := [][]string{
		{"workflow", "0"},
		{"workflow", "update", "bad", "--name", "Hiring"},
		{"workflow", "update", "1"},
		{"workflow", "create", "   "},
		{"workflow", "stage", "create", "-1"},
		{"workflow", "stage", "update", "1", "0", "--name", "Applied"},
		{"workflow", "stage", "update", "1", "2"},
		{"workflow", "stage", "delete", "1", "bad"},
		{"workflow", "add", "501", "--stage", "2"},
		{"workflow", "add", "501", "--to", "1"},
		{"workflow", "add", "501", "501", "--to", "1", "--stage", "2"},
		{"workflow", "move", "501", "--to", "2"},
		{"workflow", "move", "bad", "--workflow", "1", "--to", "2"},
		{"workflow", "remove", "501"},
	}
	for _, args := range tests {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var requests atomic.Int32
			_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
			}), args...)
			if err == nil {
				t.Fatalf("expected %v to fail", args)
			}
			if requests.Load() != 0 {
				t.Errorf("requests = %d", requests.Load())
			}
		})
	}
}

func TestWorkflowCommandSurfacesAPIErrors(t *testing.T) {
	_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	}), "workflow", "8801")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not found") {
		t.Fatalf("error = %v", err)
	}
}

func workflowHandler(t *testing.T, fallback http.HandlerFunc) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/identity.json" {
			_, _ = io.WriteString(w, workflowIdentityJSON)
			return
		}
		fallback(w, r)
	}
}
