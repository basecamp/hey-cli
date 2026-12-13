package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/basecamp/mcp/catalog"
	"github.com/basecamp/mcp/gateway"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// sideEffects are what HEY does on a few actions beyond what their
// names say, each of which can send mail (hey-sdk's model marks them open-world since
// hey-sdk#335). They stay served, as hey-mcp-server serves them (basecamp/hey-mcp-server#105,
// on Jeremy's word of 2026-12-08 that every MCP action is offered), and say what they do
// instead of hiding it: describeSideEffects leads the action's summary, which the tool
// description lists, and the doc describe serves, with the effect, and marks destructive
// the ones no opposite action takes back. The tools that serve them say openWorldHint
// true (overlayOpenWorld).
//
// TestEveryServedOpenWorldOperationIsDraftFirstOrDescribed holds this total: a served
// operation the model marks open-world is held to drafts (draftFirst) or named here.
var sideEffects = map[string]string{
	"RestoreEntry":        "Can send mail: a message Undo Send is still holding is sent at once, where HEY can send it, and a trashed draft keeps its schedule, so it can send when that comes due. It acts on an entry wherever it is, spam included, not only in the Trash: an entry that was ever active becomes active again, which can approve the people it was addressed to, and one that never was becomes a draft.",
	"MarkEntrySpam":       "Can send mail: a message Undo Send is still holding is sent at once, where HEY can send it, before the entry is marked. When the entry wasn't spam already, its whole thread is marked spam too, which clears the mail-analysis exceptions stored for whoever started the thread when it was active. When every thread from the entry's sender that you can see is spam, that sender is denied (screened out) for you.",
	"MarkTopicHam":        "Can send mail: a thread that isn't active (in spam, or the Trash) becomes active, so a draft on it scheduled to send can then send, and its sender is approved (screened in) for everyone with access to the thread. Releases that sender's other spam threads you can see, routed as that sender's mail is. When HEY's mail analysis warned about this thread, it can store an exception for the sender, so later mail from them may not be warned about for the same issues.",
	"RestoreTopic":        "Can send mail: a draft keeps its schedule in the Trash, so a scheduled draft on the restored thread sends when it comes due.",
	"UpdateAutoResponder": "Sends mail: while the auto responder is active, HEY answers mail that arrives in the account with its reply, to the senders its audience covers, the screened ones or new contacts too. Turning it off stops further replies; the ones already sent stay sent.",
}

// localEffects are what HEY does on actions the model doesn't mark open-world, beyond what
// their names say, described the same way. DeleteMessage can cancel a send Undo Send is
// still holding (basecamp/hey-mcp-server#111).
var localEffects = map[string]string{
	"DeleteMessage": "Can cancel a send: a message Undo Send is still holding is trashed instead of delivered. restore_entry brings it back as a draft, unsent, to be sent again, and drops the hold; restore_topic on a thread the deletion trashed, before HEY has dropped the hold, lets the send go. To recover it unsent, call restore_entry first, then restore_topic if its thread is still in the Trash. It trashes the message for everyone with access to the thread, not only for you. The thread goes to the trash too when the message is its only entry, or when the thread is active and this was its last active message; a thread in Spam with other messages stays in Spam.",
}

// effectOf is an operation's described effect, open-world or local, or "" for none.
func effectOf(id string) string {
	if effect, ok := sideEffects[id]; ok {
		return effect
	}
	return localEffects[id]
}

// staleDocs are sentences of hey-sdk's description that these annotations contradict,
// taken out of the served doc. TestSideEffectsAreDescribedAndAnnotated fails when one is no
// longer there to take out, so a model change retires it. hey-sdk calls MarkTopicHam not
// destructive, since marking spam and screening out reverse it; a scheduled draft it lets
// send stays sent.
var staleDocs = map[string]string{
	"MarkTopicHam": "Not destructive: marking the\nthread spam again (MarkEntrySpam) puts it back, and screening the sender out reverses the\napproval.",
}

// irreversible are the described effects no opposite action takes back: a sent message, an
// approved sender, a cancelled send (restore_entry brings the message back a draft, and only
// a new send delivers it). hey-sdk's model already marks MarkEntrySpam destructive; it
// declares DeleteMessage not destructive, though the toolkit's trait means deletes or
// irreversibly alters data, and the declaration also keeps the catalog's
// DestructiveActions override from applying.
var irreversible = map[string]bool{
	"RestoreEntry":        true,
	"MarkTopicHam":        true,
	"RestoreTopic":        true,
	"DeleteMessage":       true,
	"UpdateAutoResponder": true,
}

// describeSideEffects writes sideEffects and localEffects into each affected operation's summary and doc,
// and marks the irreversible ones destructive. Describe serves the operation as it is, so
// this is what a client reading the tool or the action sees.
func describeSideEffects(cat *catalog.Catalog) {
	for _, d := range cat.Domains {
		for _, op := range d.Operations {
			effect := effectOf(op.ID)
			if effect == "" {
				continue
			}
			op.Summary = strings.TrimSuffix(op.Summary, ".") + ". " + effect
			op.Doc = effect + "\n\n" + strings.TrimSpace(strings.Replace(op.Doc, staleDocs[op.ID], "", 1))
			op.Destructive = op.Destructive || irreversible[op.ID]
		}
	}
}

// modelOpenWorld reports, per hey-sdk operation ID, whether the operation can reach people
// outside the mailbox (hey-sdk's "open_world" trait). The toolkit's catalog doesn't read
// the trait and its gateway says openWorldHint false on every tool, so the server
// overlays it (overlayOpenWorld). Every operation must declare it: a missing key must
// never read as false, the hint's unsafe direction.
func modelOpenWorld() (map[string]bool, error) {
	data, err := modelFS.ReadFile("model/behavior-model.json")
	if err != nil {
		return nil, fmt.Errorf("embedded behavior model: %w", err)
	}
	var model struct {
		Operations map[string]struct {
			OpenWorld *bool `json:"open_world"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(data, &model); err != nil {
		return nil, fmt.Errorf("embedded behavior model: %w", err)
	}
	openWorld := make(map[string]bool, len(model.Operations))
	for id, traits := range model.Operations {
		if traits.OpenWorld == nil {
			return nil, fmt.Errorf("operation %q declares no open_world trait", id)
		}
		openWorld[id] = *traits.OpenWorld
	}
	return openWorld, nil
}

// openWorldHints is each served tool's openWorldHint: true when one of its served
// operations is open-world and not held to drafts, which can deliver on the wire but never
// does through this server (drafts.go). It runs over the served domains, after read-only
// filtering.
func openWorldHints(domains []gateway.Domain) (map[string]bool, error) {
	traits, err := modelOpenWorld()
	if err != nil {
		return nil, err
	}
	hints := make(map[string]bool, len(domains))
	for _, d := range domains {
		domain, ok := d.(*catalog.Domain)
		if !ok {
			return nil, fmt.Errorf("domain %q is not a catalog domain", d.Name())
		}
		openWorld := false
		for _, op := range domain.Operations {
			declared, ok := traits[op.ID]
			if !ok {
				return nil, fmt.Errorf("operation %q is not in the behavior model", op.ID)
			}
			openWorld = openWorld || (declared && !draftFirst[op.ID])
		}
		hints[domain.ToolName()] = openWorld
	}
	return hints, nil
}

// overlayOpenWorld replaces the gateway's openWorldHint (false on every tool) with the
// hint derived from the model, on every tools/list answer. Tools are copied, never
// mutated: the listed pointers are the SDK server's own. Delete this once the toolkit
// derives openWorldHint itself.
func overlayOpenWorld(hints map[string]bool) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			list, ok := res.(*mcp.ListToolsResult)
			if err != nil || !ok {
				return res, err
			}
			overlaid := *list
			overlaid.Tools = make([]*mcp.Tool, len(list.Tools))
			for i, t := range list.Tools {
				openWorld, known := hints[t.Name]
				if !known || t.Annotations == nil {
					overlaid.Tools[i] = t
					continue
				}
				tool := *t
				annotations := *t.Annotations
				annotations.OpenWorldHint = &openWorld
				tool.Annotations = &annotations
				overlaid.Tools[i] = &tool
			}
			return &overlaid, nil
		}
	}
}
