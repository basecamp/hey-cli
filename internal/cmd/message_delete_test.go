package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
)

type messageDeleteFixture struct {
	mu            sync.Mutex
	threads       map[int64][]generated.Entry
	accounts      map[int64]int64
	messages      map[int64]generated.Message
	messageStatus map[int64]int
	deleteStatus  map[int64]int
	deletes       []int64
	requests      []string
	paginate      bool
}

func newMessageDeleteFixture() *messageDeleteFixture {
	fixture := &messageDeleteFixture{
		threads: make(map[int64][]generated.Entry), accounts: map[int64]int64{100: 1},
		messages: make(map[int64]generated.Message), messageStatus: make(map[int64]int), deleteStatus: make(map[int64]int),
	}
	for _, row := range []struct {
		id            int64
		kind, address string
	}{
		{15, "message", "owner@example.com"},
		{14, "access_notice", "jane@example.com"},
		{13, "message", "jane@example.com"},
		{12, "comment", "jane@example.com"},
		{11, "message", "mary@example.org"},
		{10, "message", "jane@example.com"},
	} {
		contact := generated.Contact{Id: row.id + 1000, Name: "Jane Dawson", EmailAddress: row.address}
		entry := generated.Entry{Id: row.id, Kind: row.kind, Creator: contact, Summary: "Kitchen renovation", CreatedAt: time.Date(2026, 6, 15, 9, int(row.id), 0, 0, time.UTC)}
		fixture.threads[100] = append(fixture.threads[100], entry)
		fixture.messages[row.id] = generated.Message{Id: row.id, TopicId: 100, Creator: contact, Subject: "Kitchen renovation", Content: "<p>The drawings are ready.</p>", CreatedAt: entry.CreatedAt}
	}
	// A matching display name, recipient or delivery address is not a From match.
	message := fixture.messages[11]
	message.Addressed.Directly = []generated.Contact{{EmailAddress: "jane@example.com"}}
	message.ReceivedVia = []generated.MessageReceivedVia{{EmailAddress: "jane@example.com"}}
	fixture.messages[11] = message
	message = fixture.messages[15]
	message.Sender = generated.Contact{Id: 900, Name: "Billing", EmailAddress: "billing@example.org"}
	fixture.messages[15] = message
	return fixture
}

func (f *messageDeleteFixture) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/identity.json" {
			fmt.Fprint(w, workflowIdentityJSON)
			return
		}
		for id, entries := range f.threads {
			if r.URL.Path == fmt.Sprintf("/topics/%d.json", id) {
				_ = json.NewEncoder(w).Encode(generated.Topic{Id: id, AccountId: f.accounts[id], Name: "Kitchen renovation", Status: "active"})
				return
			}
			if r.URL.Path == fmt.Sprintf("/topics/%d/entries.json", id) {
				if f.paginate && len(entries) > 3 {
					if r.URL.Query().Get("page") == "older" {
						entries = entries[3:]
					} else {
						w.Header().Set("Link", fmt.Sprintf("<http://%s/topics/%d/entries.json?page=older>; rel=\"next\"", r.Host, id))
						entries = entries[:3]
					}
				}
				_ = json.NewEncoder(w).Encode(entries)
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/messages/") && strings.HasSuffix(r.URL.Path, ".json") {
			id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/messages/"), ".json"), 10, 64)
			message, exists := f.messages[id]
			if err != nil || !exists {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodDelete {
				f.deletes = append(f.deletes, id)
				if r.Header.Get("Accept") != "application/json" || r.URL.Query().Has("status") {
					t.Errorf("delete request = %s, Accept %q", r.URL.String(), r.Header.Get("Accept"))
				}
				if r.URL.Query().Get("filtered_account_id") != fmt.Sprint(f.accounts[message.TopicId]) {
					t.Errorf("delete was not bound to its account: %s", r.URL.String())
				}
				if status := f.deleteStatus[id]; status != 0 {
					w.WriteHeader(status)
					return
				}
				entries := f.threads[message.TopicId]
				for i, entry := range entries {
					if entry.Id == id {
						f.threads[message.TopicId] = append(entries[:i:i], entries[i+1:]...)
						break
					}
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if status := f.messageStatus[id]; status != 0 {
				w.WriteHeader(status)
				return
			}
			_ = json.NewEncoder(w).Encode(message)
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
		http.NotFound(w, r)
	}
}

func TestMessageDeleteBySender(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry_run_%t", dryRun), func(t *testing.T) {
			fixture := newMessageDeleteFixture()
			fixture.paginate = true
			args := []string{"message", "delete", "--thread", "100", "--from", "JANE@example.com"}
			if dryRun {
				args = append(args, "--dry-run")
			}
			response, err := runJSONCommand(t, fixture.handler(t), args...)
			if err != nil {
				t.Fatal(err)
			}
			data := response.Data.(map[string]any)
			items := data["messages"].([]any)
			if len(items) != 2 || items[0].(map[string]any)["id"] != float64(10) || items[1].(map[string]any)["id"] != float64(13) {
				t.Fatalf("selection = %#v", items)
			}
			first := items[0].(map[string]any)
			if first["from"] != "jane@example.com" || first["thread_id"] != float64(100) || first["created_at"] != "2026-06-15T09:10:00Z" {
				t.Errorf("preview metadata = %#v", first)
			}
			if data["dry_run"] != dryRun || !strings.Contains(response.Notice, "everyone with access") {
				t.Errorf("response = %+v", response)
			}
			if dryRun {
				if len(fixture.deletes) != 0 || len(data["deleted_ids"].([]any)) != 0 {
					t.Errorf("dry run deleted: %#v", data)
				}
			} else {
				if !reflect.DeepEqual(fixture.deletes, []int64{10, 13}) {
					t.Errorf("deletes = %v", fixture.deletes)
				}
				if len(fixture.threads[100]) != 4 {
					t.Errorf("other entries changed: %+v", fixture.threads[100])
				}
			}
		})
	}
}

func TestMessageDeleteUsesActualSendAsAddress(t *testing.T) {
	for _, test := range []struct {
		from string
		want int
	}{{"billing@example.org", 1}, {"owner@example.com", 0}, {"jane+news@example.com", 0}, {"mary", -1}} {
		t.Run(test.from, func(t *testing.T) {
			fixture := newMessageDeleteFixture()
			response, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "--thread", "100", "--from", test.from, "--dry-run")
			if test.want < 0 {
				if err == nil {
					t.Fatal("invalid address accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			items := response.Data.(map[string]any)["messages"].([]any)
			if len(items) != test.want {
				t.Errorf("selection = %#v", items)
			}
			if len(items) == 1 && items[0].(map[string]any)["id"] != float64(15) {
				t.Errorf("selected creator instead of send-as: %#v", items)
			}
			if len(fixture.deletes) != 0 {
				t.Errorf("dry run deleted %v", fixture.deletes)
			}
		})
	}
}

func TestMessageDeleteSenderWithoutOptionalTopicMetadata(t *testing.T) {
	fixture := newMessageDeleteFixture()
	for id, message := range fixture.messages {
		message.TopicId = 0
		fixture.messages[id] = message
	}
	response, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "--thread", "100", "--from", "owner@example.com", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if items := response.Data.(map[string]any)["messages"].([]any); len(items) != 0 {
		t.Errorf("missing optional topic metadata over-selected a send-as message: %#v", items)
	}
	response, err = runJSONCommand(t, fixture.handler(t), "message", "delete", "--thread", "100", "--from", "jane@example.com", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if items := response.Data.(map[string]any)["messages"].([]any); len(items) != 2 {
		t.Errorf("selection = %#v", items)
	}
	if len(fixture.deletes) != 0 {
		t.Errorf("dry run deleted %v", fixture.deletes)
	}
}

func TestMessageDeleteExplicitIDs(t *testing.T) {
	fixture := newMessageDeleteFixture()
	response, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "13", "10")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.deletes, []int64{13, 10}) || response.Summary != "2 messages deleted" {
		t.Errorf("deletes = %v, response = %+v", fixture.deletes, response)
	}
}

func TestMessageDeletePreflightsEveryTarget(t *testing.T) {
	for _, id := range []string{"12", "14", "999", "21"} {
		t.Run(id, func(t *testing.T) {
			fixture := newMessageDeleteFixture()
			fixture.messages[21] = generated.Message{Id: 21, TopicId: 200}
			fixture.threads[200] = []generated.Entry{{Id: 21, Kind: "message"}}
			fixture.accounts[200] = 2
			_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "10", id)
			if err == nil {
				t.Fatal("unsafe target accepted")
			}
			if len(fixture.deletes) != 0 {
				t.Errorf("partial preflight deleted %v", fixture.deletes)
			}
		})
	}
}

func TestMessageDeleteRefusesEveryIndexedEntry(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		fixture := newMessageDeleteFixture()
		fixture.threads[100] = []generated.Entry{{Id: 10, Kind: "message"}, {Id: 13, Kind: "message"}}
		args := []string{"message", "delete", "--thread", "100", "--from", "jane@example.com"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		_, err := runJSONCommand(t, fixture.handler(t), args...)
		if err == nil || !strings.Contains(err.Error(), "every indexed entry") {
			t.Fatalf("error = %v", err)
		}
		if len(fixture.deletes) != 0 {
			t.Errorf("deleted %v", fixture.deletes)
		}
	}
}

func TestMessageDeleteRefusesPartialIndex(t *testing.T) {
	old := threadLimits
	threadLimits.MaxPages = 1
	t.Cleanup(func() { threadLimits = old })
	fixture := newMessageDeleteFixture()
	fixture.paginate = true
	_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "10")
	if err == nil || !strings.Contains(err.Error(), "completely") {
		t.Fatalf("error = %v", err)
	}
	if len(fixture.deletes) != 0 {
		t.Errorf("deleted %v", fixture.deletes)
	}
}

func TestMessageDeleteRefusesMissingSenderMetadata(t *testing.T) {
	for _, failure := range []string{"missing message", "unclassified entry", "empty sender", "name-only sender", "wrong thread", "wrong message"} {
		t.Run(failure, func(t *testing.T) {
			fixture := newMessageDeleteFixture()
			message := fixture.messages[15]
			switch failure {
			case "missing message":
				fixture.messageStatus[15] = 404
			case "unclassified entry":
				fixture.threads[100][0].Kind = ""
			case "empty sender":
				message.Sender.EmailAddress = ""
			case "name-only sender":
				message.Sender = generated.Contact{Name: "Billing"}
			case "wrong thread":
				message.TopicId = 900
			case "wrong message":
				message.Id = 901
			}
			fixture.messages[15] = message
			_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "--thread", "100", "--from", "jane@example.com")
			if err == nil {
				t.Fatal("missing or mismatched metadata accepted")
			}
			if len(fixture.deletes) != 0 {
				t.Errorf("deleted %v", fixture.deletes)
			}
		})
	}
}

func TestMessageDeleteHonorsSelectedAccount(t *testing.T) {
	fixture := newMessageDeleteFixture()
	_, err := runJSONCommand(t, fixture.handler(t), "--account", "2", "message", "delete", "--thread", "100", "--from", "jane@example.com")
	if err == nil || !strings.Contains(err.Error(), "not selected account 2") {
		t.Fatalf("error = %v", err)
	}
	if len(fixture.deletes) != 0 {
		t.Errorf("deleted %v", fixture.deletes)
	}
}

func TestMessageDeleteReportsPartialFailure(t *testing.T) {
	fixture := newMessageDeleteFixture()
	fixture.deleteStatus[13] = 500
	_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "10", "13", "15")
	var failure *apierr.Error
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v", err)
	}
	if !reflect.DeepEqual(fixture.deletes, []int64{10, 13}) {
		t.Errorf("deletes = %v", fixture.deletes)
	}
	if !strings.Contains(failure.Message, "message 13") || !strings.Contains(failure.Message, "1 already acknowledged") {
		t.Errorf("partial result was not visible in the human error: %s", failure.Message)
	}
	if !reflect.DeepEqual(failure.Meta["deleted_ids"], []int64{10}) || failure.Meta["unconfirmed_id"] != int64(13) || !reflect.DeepEqual(failure.Meta["not_attempted_ids"], []int64{15}) {
		t.Errorf("failure metadata = %#v", failure.Meta)
	}
}

func TestMessageDeleteStyledPreviewSanitizesMetadata(t *testing.T) {
	fixture := newMessageDeleteFixture()
	message := fixture.messages[10]
	message.Subject = "Kitchen\x1b[2J\nspoofed"
	fixture.messages[10] = message
	text, err := runStyledCommand(t, fixture.handler(t), "message", "delete", "10", "--dry-run")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "\x1b[2J") || strings.Contains(text, "\nspoofed") || !strings.Contains(text, "Kitchen spoofed") {
		t.Errorf("unsafe preview: %q", text)
	}
	if !strings.Contains(text, "jane@example.com") || !strings.Contains(text, "Dry run") || len(fixture.deletes) != 0 {
		t.Errorf("preview = %q, deletes = %v", text, fixture.deletes)
	}
}

func TestMessageDeleteBindsEachExplicitThreadToItsAccount(t *testing.T) {
	fixture := newMessageDeleteFixture()
	fixture.messages[21] = generated.Message{Id: 21, TopicId: 200, Subject: "Garden plans"}
	fixture.threads[200] = []generated.Entry{{Id: 22, Kind: "message"}, {Id: 21, Kind: "message"}}
	fixture.accounts[200] = 2
	_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "10", "21")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fixture.deletes, []int64{10, 21}) {
		t.Errorf("deletes = %v", fixture.deletes)
	}
}

func TestMessageDeleteRejectsUnverifiableIndex(t *testing.T) {
	for _, invalid := range []string{"duplicate ID", "zero ID", "unknown kind", "missing entry", "missing thread ID"} {
		t.Run(invalid, func(t *testing.T) {
			fixture := newMessageDeleteFixture()
			switch invalid {
			case "duplicate ID":
				fixture.threads[100] = append(fixture.threads[100], fixture.threads[100][0])
			case "zero ID":
				fixture.threads[100][0].Id = 0
			case "unknown kind":
				fixture.threads[100][len(fixture.threads[100])-1].Kind = ""
			case "missing entry":
				fixture.threads[100] = fixture.threads[100][:len(fixture.threads[100])-1]
			case "missing thread ID":
				message := fixture.messages[10]
				message.TopicId = 0
				fixture.messages[10] = message
			}
			_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "10")
			if err == nil {
				t.Fatal("unverifiable selection accepted")
			}
			if len(fixture.deletes) != 0 {
				t.Errorf("deleted %v", fixture.deletes)
			}
		})
	}
}

func TestMessageDeleteBoundsRetainedSelectionMetadata(t *testing.T) {
	old := threadLimits
	threadLimits.MaxRetainedBytes = 400
	t.Cleanup(func() { threadLimits = old })
	fixture := newMessageDeleteFixture()
	_, err := runJSONCommand(t, fixture.handler(t), "message", "delete", "10", "13")
	if err == nil || !strings.Contains(err.Error(), "selection metadata") {
		t.Fatalf("error = %v", err)
	}
	if len(fixture.deletes) != 0 {
		t.Errorf("deleted %v", fixture.deletes)
	}
}

func TestMessageDeleteRejectsListFormatsBeforeReads(t *testing.T) {
	for _, flag := range []string{"--count", "--ids-only"} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dry_run_%t", flag, dryRun), func(t *testing.T) {
				fixture := newMessageDeleteFixture()
				args := []string{"message", "delete", "10", flag}
				if dryRun {
					args = append(args, "--dry-run")
				}
				_, err := runJSONCommand(t, fixture.handler(t), args...)
				if err == nil || apierr.AsError(err).Code != apierr.CodeUsage || !strings.Contains(err.Error(), flag) {
					t.Fatalf("error = %v", err)
				}
				if len(fixture.requests) != 0 || len(fixture.deletes) != 0 {
					t.Errorf("unsupported format made requests %v and deleted %v", fixture.requests, fixture.deletes)
				}
			})
		}
	}
}

func TestMessageDeleteValidationBeforeReads(t *testing.T) {
	for _, args := range [][]string{
		{}, {"0"}, {"-1"}, {"not-an-id"}, {"10", "10"}, {"10", "invalid"},
		{"--from", "jane@example.com"}, {"--thread", "100"}, {"--thread", "0", "--from", "jane@example.com"},
		{"--thread", "100", "--from", ""}, {"--thread", "100", "--from", "jane@example.com,mary@example.org"},
		{"10", "--thread", "100", "--from", "jane@example.com"}, {"10", "--from", ""},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var requests atomic.Int32
			_, err := runJSONCommand(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1) }), append([]string{"message", "delete"}, args...)...)
			if err == nil {
				t.Fatal("invalid invocation accepted")
			}
			if requests.Load() != 0 {
				t.Errorf("invalid input made %d requests", requests.Load())
			}
		})
	}
}
