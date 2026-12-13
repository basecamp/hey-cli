package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	hey "github.com/basecamp/hey-sdk/go/pkg/hey"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/basecamp/mcp/catalog"
	"github.com/basecamp/mcp/gateway"
)

// API is the slice of the hey-sdk client the dispatcher drives. *hey.Client
// satisfies it; the client carries auth, account scoping, retry, and base
// URL resolution, so the dispatcher only assembles paths and bodies. Retry
// policy is the implementation's to choose per verb — the CLI wires reads
// through a retrying client and every mutation through one that never
// retries, because a retried PUT can deliver a message twice.
type API interface {
	Get(ctx context.Context, path string) (*hey.Response, error)
	Post(ctx context.Context, path string, body any) (*hey.Response, error)
	Put(ctx context.Context, path string, body any) (*hey.Response, error)
	Patch(ctx context.Context, path string, body any) (*hey.Response, error)
	Delete(ctx context.Context, path string) (*hey.Response, error)
}

// The CLI hands New its mcpAPI, two *hey.Clients behind this interface; a
// *hey.Client alone satisfies it too, as the tests use it.
var (
	_ API               = (*hey.Client)(nil)
	_ redirectAnswering = (*hey.Client)(nil)
)

// dispatcher turns catalog operations into hey-sdk requests.
//
// Calling convention: the tool call's params object carries the operation's
// path and query parameters by name, and every remaining entry becomes a
// request body property. The describe action serves the schema for all
// three. Failures are in-band isError results per MCP convention.
type dispatcher struct {
	api API
}

func (d dispatcher) handle(ctx context.Context, dom gateway.Domain, op gateway.Operation, params map[string]any) (*mcp.CallToolResult, error) {
	domain, ok := dom.(*catalog.Domain)
	if !ok {
		return gateway.ErrorResult("internal error: domain %q is not a catalog domain", dom.Name()), nil
	}
	full, ok := domain.Operation(op.Action)
	if !ok {
		return gateway.ErrorResult("internal error: action %q not in domain %q", op.Action, dom.Name()), nil
	}

	// Draft-first (drafts.go): a sending operation is forced to a draft, and
	// a request to send, schedule or triage is refused here, before HEY is
	// contacted.
	draft := draftFirst[full.ID]
	if draft {
		forced, err := draftOnly(full.Action, params)
		if err != nil {
			return gateway.ErrorResult("%v", err), nil
		}
		params = forced
	}

	if err := checkAccountFilter(d.api, params); err != nil {
		return gateway.ErrorResult("%v", err), nil
	}

	if full.ID == "UpdateMessage" {
		kept, err := keepSavedSender(ctx, d.api, full.Action, params)
		if err != nil {
			return gateway.ErrorResult("%v", err), nil
		}
		params = kept
	}

	path, body, err := buildRequest(full, params)
	if err != nil {
		return gateway.ErrorResult("%v", err), nil
	}

	if answer, answered := d.answerRedirectedWrite(ctx, full, gateway.KindOf(op), params); answered {
		return answer, nil
	}
	resp, err := d.call(ctx, full.Method, path, body)
	if err != nil {
		if status, redirected := redirectStatus(err); draft && redirected {
			return gateway.ErrorResult("%s", unconfirmedDraftStatus(full.Action, status, "")), nil
		}
		if draft && !refusedByHEY(err) {
			if answer := heyUpstreamFailure(err, gateway.KindWrite, unsettledDraftNext); answer != nil {
				return answer, nil
			}
			return gateway.ErrorResult("%s", unsettledDraft(full.Action, err)), nil
		}
		return heyFailure(err, gateway.KindOf(op)), nil
	}
	if draft {
		if !savedAsDraft(resp) {
			return gateway.ErrorResult("%s", unconfirmedDraft(full.Action, resp)), nil
		}
		return gateway.JSONResult(draftResult(resp, sendable(ctx)))
	}
	if want, ok := acknowledgedBy[full.ID]; ok && resp.StatusCode != want {
		return gateway.ErrorResult("%s was not acknowledged: HEY answered HTTP %d, not %d, so nothing was changed",
			full.Action, resp.StatusCode, want), nil
	}
	if len(bytes.TrimSpace(resp.Data)) == 0 {
		result := map[string]any{"status": resp.StatusCode}
		// A draft save answers 204 with the saved entry's path in Location;
		// without it the caller would have no way to address what it just
		// created.
		if location := resp.Headers.Get("Location"); location != "" {
			result["location"] = location
		}
		return gateway.JSONResult(result)
	}
	if fields := nextCursorFields(resp.Headers, resp.Data); len(fields) > 0 {
		result := make(map[string]any, len(fields)+1)
		for name, value := range fields {
			result[name] = value
		}
		result["results"] = resp.Data
		if wrapped, err := json.Marshal(result); err == nil {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(wrapped)}}}, nil
		}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(resp.Data)}}}, nil
}

// pinnedAccount is an API whose client is scoped to one account: hey mcp started
// with an account selected. The SDK sends that account as every request's
// filtered_account_id, replacing any the request carried.
type pinnedAccount interface {
	AccountID() (int64, bool)
}

// accountFilterParam is HEY's account filter, which the catalog offers as an
// optional query parameter on the reads that take it (hey-sdk#289).
const accountFilterParam = "filtered_account_id"

// checkAccountFilter refuses an account filter the server can't honor: on a
// server pinned to one account, the SDK would replace it with that account and
// answer with another account's data than the one asked for. The pinned
// account itself, or no filter, goes through; an unpinned server passes any
// filter on to HEY.
func checkAccountFilter(api API, params map[string]any) error {
	raw, ok := params[accountFilterParam]
	if !ok {
		return nil
	}
	pinned, ok := api.(pinnedAccount)
	if !ok {
		return nil
	}
	accountID, scoped := pinned.AccountID()
	if !scoped {
		return nil
	}
	value, err := scalarString(raw)
	if err != nil {
		return fmt.Errorf("query parameter %q: %w", accountFilterParam, err)
	}
	if value == strconv.FormatInt(accountID, 10) {
		return nil
	}
	return fmt.Errorf("%s %s can't be honored here: hey mcp is serving account %d only, and every request goes to that account. "+
		"Leave %s out, or restart hey mcp with --account all to filter by account", accountFilterParam, value, accountID, accountFilterParam)
}

// acknowledgedBy names the mutations whose success is one exact status, as the typed
// Topics().Rename takes only its 204. HEY redirects a topic merged into another before
// updating it (TopicsController's redirect_merged_topic), and the SDK now refuses that
// redirect itself (hey-sdk 0.41.0); any other answer but the 204 is no acknowledgement
// either.
var acknowledgedBy = map[string]int{
	"RenameTopic": http.StatusNoContent,
}

// redirectAnswering is the slice of the hey-sdk client whose conveniences read a
// redirect as the answer it is, and ForAccount to carry a call's account filter to
// them. *hey.Client has it, as does the CLI's mcpAPI.
type redirectAnswering interface {
	Entries() *hey.EntriesService
	Topics() *hey.TopicsService
	ForAccount(ctx context.Context, accountID int64) (*hey.Client, error)
}

// answerRedirectedWrite makes the served writes HEY answers with a redirect when they go
// through. The SDK follows no write's redirect (hey-sdk 0.41.0): a raw PUT or POST
// answered with one is an error carrying its status, though the restore or the undo was
// made. The SDK's conveniences read the Location instead, and tell a redirect that is
// the answer from one that says nothing was done. Every other write's redirect stays an
// error: a merged thread's rename, a shared thread's trash awaiting confirmation, a
// draft save HEY didn't keep as a draft (dispatch's draft path).
func (d dispatcher) answerRedirectedWrite(ctx context.Context, full *catalog.Operation, kind gateway.Kind, params map[string]any) (*mcp.CallToolResult, bool) {
	api, ok := d.api.(redirectAnswering)
	if !ok || (full.ID != "RestoreEntry" && full.ID != "UndoTopicSend") {
		return nil, false
	}
	client, err := d.accountClient(ctx, api, params)
	if err != nil {
		// Nothing was sent: the account filter is checked before the write.
		var unreachable unreachableAccountError
		if errors.As(err, &unreachable) {
			return gateway.ErrorResult("%s was not sent: account %d isn't one hey mcp's sign-in can reach; leave %s out or name one it can", full.Action, int64(unreachable), accountFilterParam), true
		}
		return gateway.ErrorResult("%s was not sent: %s", full.Action, heyReason(err)), true
	}
	switch full.ID {
	case "RestoreEntry":
		entryID, err := pathID(params, "entryId")
		if err != nil {
			return gateway.ErrorResult("%v", err), true
		}
		if restoreErr := client.Entries().Restore(ctx, entryID); restoreErr != nil {
			return heyFailure(restoreErr, kind), true
		}
		result, err := gateway.JSONResult(map[string]any{"restored": true, "entry_id": entryID})
		return resultOrError(result, err), true
	case "UndoTopicSend":
		topicID, err := pathID(params, "topicId")
		if err != nil {
			return gateway.ErrorResult("%v", err), true
		}
		entryID, err := client.Topics().UndoSend(ctx, topicID)
		if err != nil {
			return heyFailure(err, kind), true
		}
		if entryID == 0 {
			// A redirect that names no draft is no undo HEY confirmed; another undo
			// could call back the next held message, so it says to look first.
			return gateway.ErrorResult("%s may not have called the message back: HEY's answer named no draft. Check the thread and Drafts in HEY before trying again.", full.Action), true
		}
		// The entry names the draft. The topic asked for doesn't: a breakout reply
		// goes back to the thread it answered, and its emptied thread is deleted.
		result, err := gateway.JSONResult(map[string]any{"undone": true, "entry_id": entryID})
		return resultOrError(result, err), true
	default:
		return nil, false
	}
}

// accountClient is api, or, when the call carries an account filter the client isn't
// already pinned to (checkAccountFilter refused any other on a pinned server), a client
// for that account, as a raw request would carry it in its query.
func (d dispatcher) accountClient(ctx context.Context, api redirectAnswering, params map[string]any) (redirectAnswering, error) {
	raw, filtered := params[accountFilterParam]
	if !filtered {
		return api, nil
	}
	value, err := scalarString(raw)
	if err != nil {
		return nil, fmt.Errorf("query parameter %q: %w", accountFilterParam, err)
	}
	accountID, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("query parameter %q must be an account ID, got %q", accountFilterParam, value)
	}
	if pinned, ok := api.(pinnedAccount); ok {
		if current, scoped := pinned.AccountID(); scoped && current == accountID {
			return api, nil
		}
	}
	client, err := api.ForAccount(ctx, accountID)
	var heyErr *hey.Error
	if errors.As(err, &heyErr) && heyErr.Code == hey.CodeNotFound && heyErr.HTTPStatus == 0 {
		// ForAccount's own refusal, made from the identity HEY answered: no 404 came back.
		return nil, unreachableAccountError(accountID)
	}
	if err != nil {
		return nil, err
	}
	return client, nil
}

// unreachableAccountError is an account filter naming an account the sign-in's identity
// doesn't list as accessible.
type unreachableAccountError int64

func (a unreachableAccountError) Error() string {
	return fmt.Sprintf("account %d isn't one this sign-in can reach", int64(a))
}

// pathID reads a path parameter buildRequest has already checked is present.
func pathID(params map[string]any, name string) (int64, error) {
	value, err := scalarString(params[name])
	if err != nil {
		return 0, fmt.Errorf("path parameter %q: %w", name, err)
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("path parameter %q must be a positive ID, got %q", name, value)
	}
	return id, nil
}

func resultOrError(result *mcp.CallToolResult, err error) *mcp.CallToolResult {
	if err != nil {
		return gateway.ErrorResult("%v", err)
	}
	return result
}

// nextCursorFields extracts the next-read cursor from a geared_pagination Link
// header, falling back to a next_history_url in the response body (how box
// reads carry theirs). HEY pages by cursor, not number — a numeric page is
// answered with the first page forever — so when a listing has more, the
// result is wrapped as {"next_page": cursor, "results": ...} and the caller
// passes the cursor back as the action's page parameter. The changes feed's
// last page names the next incremental poll instead: its Link URL carries
// since (and v) rather than page, surfaced as {"next_since": ..., "next_v": ...}
// for the caller to pass back as the action's since and v parameters.
func nextCursorFields(headers http.Header, data []byte) map[string]string {
	for _, link := range headers.Values("Link") {
		for part := range strings.SplitSeq(link, ",") {
			if !strings.Contains(part, `rel="next"`) {
				continue
			}
			start := strings.Index(part, "<")
			end := strings.Index(part, ">")
			if start < 0 || end <= start+1 {
				continue
			}
			if fields := linkCursorFields(part[start+1 : end]); len(fields) > 0 {
				return fields
			}
		}
	}
	if cursor := bodyNextCursor(data); cursor != "" {
		return map[string]string{"next_page": cursor}
	}
	return nil
}

// linkCursorFields reads the cursor out of one rel="next" URL: a page cursor
// while the read has more pages now, or — on the changes feed's last page —
// the since (and v) where the next incremental poll resumes.
func linkCursorFields(rawURL string) map[string]string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil
	}
	query := u.Query()
	if page := query.Get("page"); page != "" {
		return map[string]string{"next_page": page}
	}
	if since := query.Get("since"); since != "" {
		fields := map[string]string{"next_since": since}
		if v := query.Get("v"); v != "" {
			fields["next_v"] = v
		}
		return fields
	}
	return nil
}

// bodyNextCursor finds a next_history_url at the top level of the response —
// or one envelope down, for the nested wire variant box reads may use — and
// returns its page cursor.
func bodyNextCursor(data []byte) string {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(data, &body); err != nil {
		return ""
	}
	if raw, ok := body["next_history_url"]; ok {
		return pageParamJSON(raw)
	}
	if len(body) == 1 {
		for _, raw := range body {
			var nested map[string]json.RawMessage
			if err := json.Unmarshal(raw, &nested); err == nil {
				if inner, ok := nested["next_history_url"]; ok {
					return pageParamJSON(inner)
				}
			}
		}
	}
	return ""
}

func pageParamJSON(raw json.RawMessage) string {
	var next string
	if err := json.Unmarshal(raw, &next); err != nil {
		return ""
	}
	return pageParam(next)
}

// pageParam returns the page query parameter of a pagination URL.
func pageParam(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("page")
}

func (d dispatcher) call(ctx context.Context, method, path string, body any) (*hey.Response, error) {
	switch method {
	case "GET":
		return d.api.Get(ctx, path)
	case "POST":
		return d.api.Post(ctx, path, body)
	case "PUT":
		return d.api.Put(ctx, path, body)
	case "PATCH":
		return d.api.Patch(ctx, path, body)
	case "DELETE":
		// No catalog DELETE takes a body; buildRequest already rejected
		// stray params for body-less operations.
		return d.api.Delete(ctx, path)
	default:
		return nil, fmt.Errorf("internal error: unsupported method %s", method)
	}
}

// buildRequest resolves the operation's path template and query string from
// params and gathers the remaining entries into the request body. Missing
// path parameters, stray parameters, and non-scalar path or query values are
// errors pointing at the describe action.
// positiveDecimal reports whether s is a positive integer in plain decimal digits that
// fits an int64: no sign, no leading zero, nothing else.
func positiveDecimal(s string) bool {
	if s == "" || s[0] == '0' {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func buildRequest(op *catalog.Operation, params map[string]any) (string, any, error) {
	consumed := map[string]bool{}

	path := op.Path
	for _, p := range op.Params {
		if p.In != "path" {
			continue
		}
		raw, ok := params[p.Name]
		if !ok {
			return "", nil, fmt.Errorf("missing required path parameter %q for action %q (describe the action for its schema)", p.Name, op.Action)
		}
		value, err := scalarString(raw)
		if err != nil {
			return "", nil, fmt.Errorf("path parameter %q: %w", p.Name, err)
		}
		if p.Schema["type"] == "integer" && !positiveDecimal(value) {
			// An ID is digits alone: url.PathEscape leaves "." as it is, so "all.json"
			// for delete_draft's entryId would name the withheld bulk delete.
			return "", nil, fmt.Errorf("path parameter %q must be a positive integer, got %q", p.Name, value)
		}
		path = strings.ReplaceAll(path, "{"+p.Name+"}", url.PathEscape(value))
		consumed[p.Name] = true
	}

	query := url.Values{}
	for _, p := range op.Params {
		if p.In != "query" {
			continue
		}
		raw, ok := params[p.Name]
		if !ok {
			if p.Required {
				return "", nil, fmt.Errorf("missing required query parameter %q for action %q (describe the action for its schema)", p.Name, op.Action)
			}
			continue
		}
		value, err := scalarString(raw)
		if err != nil {
			return "", nil, fmt.Errorf("query parameter %q: %w", p.Name, err)
		}
		query.Set(p.Name, value)
		consumed[p.Name] = true
	}

	body := map[string]any{}
	for name, value := range params {
		if consumed[name] {
			continue
		}
		if op.Body == nil {
			return "", nil, fmt.Errorf("unknown parameter %q for action %q (describe the action for its schema)", name, op.Action)
		}
		if !bodyAllows(op, name) {
			return "", nil, fmt.Errorf("unknown parameter %q for action %q (describe the action for its body schema)", name, op.Action)
		}
		body[name] = value
	}

	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	if len(body) == 0 && (op.Body == nil || !op.BodyRequired) {
		return path, nil, nil
	}
	return path, body, nil
}

// bodyAllows reports whether the operation's body schema accepts a property
// named name. A schema without declared properties passes everything
// through; otherwise unknown names are rejected unless additionalProperties
// allows them. This is a typo guard, not schema validation: types, required
// properties, and nested constraints are the server's to enforce, and its
// errors come back in-band.
func bodyAllows(op *catalog.Operation, name string) bool {
	properties, ok := op.Body["properties"].(map[string]any)
	if !ok {
		return true
	}
	if _, ok := properties[name]; ok {
		return true
	}
	if extra, present := op.Body["additionalProperties"]; present {
		allowed, isBool := extra.(bool)
		return !isBool || allowed
	}
	return false
}

// scalarString renders a JSON-decoded path or query value for the wire.
func scalarString(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("must be a string, number, or boolean, got %T", value)
	}
}
