package fastagent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultOllamaV1URL    = "http://127.0.0.1:11434/v1"
	defaultTier1MaxTokens = 180
	defaultTier1Temp      = 0.1
	tier1RequestTimeout   = 1500 * time.Millisecond
	statusCacheTTL        = 5 * time.Second
	ollamaProbeCacheTTL   = 30 * time.Second
)

type localLLMClient struct {
	httpClient *http.Client

	mu                 sync.Mutex
	statusCheckedAt    time.Time
	statusEndpoint     string
	statusModel        string
	ollamaCheckedAt    time.Time
	ollamaReachable    bool
	defaultOverrideURL string
}

func newLocalLLMClient(overrideURL string) *localLLMClient {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   150 * time.Millisecond,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		DisableKeepAlives:   false,
	}
	return &localLLMClient{
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   tier1RequestTimeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return fmt.Errorf("too many redirects")
				}
				if !isAllowedLocalLLMURL(req.URL.String()) {
					return fmt.Errorf("blocked redirect to non-loopback local LLM host %q", req.URL.Hostname())
				}
				return nil
			},
		},
		defaultOverrideURL: strings.TrimSpace(overrideURL),
	}
}

func (c *localLLMClient) setOverrideURL(url string) {
	c.mu.Lock()
	c.defaultOverrideURL = strings.TrimSpace(url)
	c.mu.Unlock()
}

type discoveredEndpoint struct {
	ChatURL string
	Model   string
}

func normalizeChatCompletionsURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	u = strings.TrimRight(u, "/")
	if strings.HasSuffix(u, "/chat/completions") {
		return u
	}
	if strings.HasSuffix(u, "/v1") {
		return u + "/chat/completions"
	}
	return u + "/v1/chat/completions"
}

type omarchyStatusFile struct {
	Best   string `json:"best"`
	Last   string `json:"last"`
	Models map[string]struct {
		Kind     string `json:"kind"`
		Name     string `json:"name"`
		Unit     string `json:"unit"`
		Endpoint string `json:"endpoint"`
	} `json:"models"`
}

func isAllowedLocalLLMURL(raw string) bool {
	if os.Getenv("HEY_ALLOW_REMOTE_LLM") == "1" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func (c *localLLMClient) discoverEndpoint(ctx context.Context, reqOverride string) (discoveredEndpoint, bool) {
	// 1. Explicit per-request override, engine override, or HEY_LOCAL_LLM_URL env var (loopback only by default).
	for _, cand := range []string{reqOverride, c.getOverrideURL(), os.Getenv("HEY_LOCAL_LLM_URL")} {
		if trimmed := strings.TrimSpace(cand); trimmed != "" && isAllowedLocalLLMURL(trimmed) {
			return discoveredEndpoint{
				ChatURL: normalizeChatCompletionsURL(trimmed),
				Model:   strings.TrimSpace(os.Getenv("HEY_LOCAL_LLM_MODEL")),
			}, true
		}
	}

	// 2. ~/.local/state/omarchy/agent-local/status.json (cached, loopback-checked).
	if ep, model, ok := c.readOmarchyLocalStatus(); ok && isAllowedLocalLLMURL(ep) {
		return discoveredEndpoint{ChatURL: normalizeChatCompletionsURL(ep), Model: model}, true
	}

	// 3. Ollama 127.0.0.1:11434/v1 (quick cached TCP probe so offline fails in < 2ms).
	if c.probeOllamaCached(ctx) {
		return discoveredEndpoint{
			ChatURL: normalizeChatCompletionsURL(defaultOllamaV1URL),
			Model:   "llama3.2:1b",
		}, true
	}

	return discoveredEndpoint{}, false
}

func (c *localLLMClient) getOverrideURL() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.defaultOverrideURL
}

func (c *localLLMClient) readOmarchyLocalStatus() (string, string, bool) {
	c.mu.Lock()
	if time.Since(c.statusCheckedAt) < statusCacheTTL {
		ep, mdl := c.statusEndpoint, c.statusModel
		c.mu.Unlock()
		return ep, mdl, ep != ""
	}
	c.mu.Unlock()

	statusPath := strings.TrimSpace(os.Getenv("OMARCHY_AGENT_LOCAL_STATUS"))
	if statusPath == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			statusPath = filepath.Join(home, ".local", "state", "omarchy", "agent-local", "status.json")
		}
	}

	var foundEP, foundModel string
	if statusPath != "" {
		if data, err := os.ReadFile(statusPath); err == nil {
			var parsed omarchyStatusFile
			if json.Unmarshal(data, &parsed) == nil && len(parsed.Models) > 0 {
				// Prefer best/last if active text model, otherwise scan.
				for _, key := range []string{parsed.Best, parsed.Last} {
					if m, ok := parsed.Models[key]; ok && m.Kind == "text" && strings.EqualFold(m.Unit, "active") && strings.TrimSpace(m.Endpoint) != "" {
						foundEP = strings.TrimSpace(m.Endpoint)
						foundModel = key
						break
					}
				}
				if foundEP == "" {
					for key, m := range parsed.Models {
						if m.Kind == "text" && strings.EqualFold(m.Unit, "active") && strings.TrimSpace(m.Endpoint) != "" {
							foundEP = strings.TrimSpace(m.Endpoint)
							foundModel = key
							break
						}
					}
				}
			}
		}
	}

	c.mu.Lock()
	c.statusCheckedAt = time.Now()
	c.statusEndpoint = foundEP
	c.statusModel = foundModel
	c.mu.Unlock()

	return foundEP, foundModel, foundEP != ""
}

func (c *localLLMClient) probeOllamaCached(ctx context.Context) bool {
	c.mu.Lock()
	if time.Since(c.ollamaCheckedAt) < ollamaProbeCacheTTL {
		ok := c.ollamaReachable
		c.mu.Unlock()
		return ok
	}
	c.mu.Unlock()

	dialer := net.Dialer{Timeout: 15 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", "127.0.0.1:11434")
	ok := err == nil
	if conn != nil {
		_ = conn.Close()
	}

	c.mu.Lock()
	c.ollamaCheckedAt = time.Now()
	c.ollamaReachable = ok
	c.mu.Unlock()
	return ok
}

type chatCompletionReq struct {
	Model          string            `json:"model"`
	Messages       []chatMessage     `json:"messages"`
	Temperature    float64           `json:"temperature"`
	MaxTokens      int               `json:"max_tokens"`
	Stream         bool              `json:"stream"`
	ResponseFormat map[string]string `json:"response_format,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatCompletionResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (c *localLLMClient) completeJSON(ctx context.Context, ep discoveredEndpoint, requestedModel, systemPrompt, userPrompt string) (string, error) {
	if !isAllowedLocalLLMURL(ep.ChatURL) {
		return "", fmt.Errorf("refusing non-loopback local LLM endpoint %q (set HEY_ALLOW_REMOTE_LLM=1 to override)", ep.ChatURL)
	}
	model := strings.TrimSpace(requestedModel)
	if model == "" {
		model = ep.Model
	}
	if model == "" {
		model = "local-model"
	}

	payload := chatCompletionReq{
		Model: model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Temperature:    defaultTier1Temp,
		MaxTokens:      defaultTier1MaxTokens,
		Stream:         false,
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, tier1RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, ep.ChatURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("local llm HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", err
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("empty local llm choices")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

func (a *Agent) hasActiveTier1(ctx context.Context, reqOverride string) bool {
	_, ok := a.llm.discoverEndpoint(ctx, reqOverride)
	return ok
}

type tier1TurnOutput struct {
	Escalate       bool     `json:"escalate"`
	EscalateReason string   `json:"escalate_reason"`
	Answer         string   `json:"answer"`
	Actions        []Action `json:"actions"`
}

func (a *Agent) tryTier1Turn(ctx context.Context, req TurnRequest) (TurnResponse, bool) {
	ep, ok := a.llm.discoverEndpoint(ctx, req.LocalLLMURL)
	if !ok {
		return TurnResponse{}, false
	}

	sysPrompt := `HEY email fast router. Output ONLY JSON:
{"escalate":bool,"escalate_reason":"","answer":"concise Markdown with [Title](hey://posting/ID)","actions":[]}
Allowed actions: move(posting_id,target:imbox|feedbox|trailbox|laterbox|asidebox), label/unlabel(posting_id,label), bubble_up(posting_id,when:now|later_today|tomorrow|weekend|next_week), pop_bubble(posting_id), mark_seen/mark_unseen(posting_id), trash(posting_id), screen(clearance_id,decision:imbox|feedbox|trailbox|deny), draft_reply(posting_id,body).
Set escalate=true for multi-step research, web search, attachments, or unknown facts.`

	var ctxBuf strings.Builder
	if req.Context.SelectedPostingID > 0 {
		fmt.Fprintf(&ctxBuf, "Selected: posting_id=%d topic_id=%d box=%s from=%q subj=%q\n",
			req.Context.SelectedPostingID, req.Context.SelectedTopicID, req.Context.SelectedBoxKind,
			clipStr(req.Context.SelectedSender, 60), clipStr(req.Context.SelectedSubject, 80))
	}
	if len(req.Context.VisiblePostings) > 0 {
		ctxBuf.WriteString("Visible:\n")
		capN := len(req.Context.VisiblePostings)
		if capN > 5 {
			capN = 5
		}
		for i := 0; i < capN; i++ {
			vp := req.Context.VisiblePostings[i]
			fmt.Fprintf(&ctxBuf, "- id=%d box=%s from=%q subj=%q\n",
				vp.ID, vp.BoxKind, clipStr(nonEmptyStr(vp.SenderName, vp.SenderEmail), 40), clipStr(vp.Subject, 60))
		}
	}
	if len(req.Context.AvailableLabels) > 0 {
		var lbls []string
		for i, l := range req.Context.AvailableLabels {
			if i >= 12 {
				break
			}
			lbls = append(lbls, l.Name)
		}
		fmt.Fprintf(&ctxBuf, "Labels: %s\n", strings.Join(lbls, ", "))
	}
	fmt.Fprintf(&ctxBuf, "User: %s", clipStr(req.Prompt, 320))

	rawOut, err := a.llm.completeJSON(ctx, ep, req.Model, sysPrompt, ctxBuf.String())
	if err != nil {
		return TurnResponse{}, false
	}

	var out tier1TurnOutput
	if !extractJSONObject(rawOut, &out) {
		return TurnResponse{}, false
	}

	if out.Escalate {
		return TurnResponse{
			OK:             true,
			Tier:           2,
			Engine:         "tier2_escalate",
			Escalate:       true,
			EscalateReason: nonEmptyStr(out.EscalateReason, "Tier 1 local model requested frontier escalation"),
		}, true
	}

	actions := normalizeAndValidateActions(out.Actions)
	if len(actions) == 0 && strings.TrimSpace(out.Answer) == "" {
		return TurnResponse{}, false
	}

	if err := a.enrichAndExecuteActions(ctx, actions, req); err != nil {
		return TurnResponse{OK: false, Tier: 1, Engine: "tier1", Error: err.Error()}, true
	}

	answer := strings.TrimSpace(out.Answer)
	if answer == "" && len(actions) > 0 {
		answer = "Done."
	}
	return TurnResponse{
		OK:                 true,
		Tier:               1,
		Engine:             "tier1",
		Answer:             answer,
		HeyActionsMarkdown: FormatHeyActionsMarkdown(answer, actions),
		Actions:            actions,
	}, true
}

type tier1SearchPlanOutput struct {
	ConceptualPlan
	Escalate bool   `json:"escalate"`
	Summary  string `json:"summary"`
}

func (a *Agent) tier1SearchPlan(ctx context.Context, req SearchRequest, query string) (*tier1SearchPlanOutput, bool, error) {
	ep, ok := a.llm.discoverEndpoint(ctx, req.LocalLLMURL)
	if !ok {
		return nil, false, nil
	}
	sysPrompt := `HEY FTS5 search planner. Output ONLY JSON:
{"escalate":false,"summary":"1-line","queries":["word1 OR word2"],"sender_hints":[],"box_kind":"","date_from":"","date_to":"","has_attachments":false}
box_kind: "", imbox, feedbox, trailbox, laterbox, asidebox, bubblebox.`
	userPrompt := "Search: " + clipStr(query, 240)

	rawOut, err := a.llm.completeJSON(ctx, ep, req.Model, sysPrompt, userPrompt)
	if err != nil {
		return nil, false, err
	}
	var out tier1SearchPlanOutput
	if !extractJSONObject(rawOut, &out) || out.Escalate {
		return nil, false, nil
	}
	if len(out.Queries) == 0 && len(out.SenderHints) == 0 && out.BoxKind == "" && !out.HasAttachments {
		return nil, false, nil
	}
	return &out, true, nil
}

type tier1ScreenOutput struct {
	Summary   string           `json:"summary"`
	Decisions []ScreenDecision `json:"decisions"`
}

func (a *Agent) tier1Screen(ctx context.Context, req ScreenRequest, items []ScreenItem) ([]ScreenDecision, bool) {
	ep, ok := a.llm.discoverEndpoint(ctx, req.LocalLLMURL)
	if !ok || len(items) == 0 {
		return nil, false
	}

	capN := len(items)
	if capN > 10 {
		capN = 10
	}
	compactItems := make([]map[string]any, 0, capN)
	validIDs := make(map[int64]bool, capN)
	for i := 0; i < capN; i++ {
		it := items[i]
		validIDs[it.ClearanceID] = true
		compactItems = append(compactItems, map[string]any{
			"clearance_id": it.ClearanceID,
			"from":         nonEmptyStr(it.SenderName, it.SenderEmail),
			"email":        it.SenderEmail,
			"spoof":        it.SpoofDomain,
			"subject":      clipStr(it.Subject, 80),
			"snippet":      clipStr(nonEmptyStr(it.Summary, it.Body), 140),
		})
	}
	itemsJSON, _ := json.Marshal(compactItems)

	sysPrompt := `HEY Screener classifier. Output ONLY JSON:
{"summary":"1-line","decisions":[{"clearance_id":1,"decision":"imbox|feedbox|trailbox|deny|ask_human","confidence":"high|medium|low","reason":"short"}]}
Rules: personal->imbox, newsletters->feedbox, receipts/orders->trailbox, spam/spoof->deny.`
	userPrompt := fmt.Sprintf("Rules: %s\nItems: %s", clipStr(req.Instructions, 180), string(itemsJSON))

	rawOut, err := a.llm.completeJSON(ctx, ep, req.Model, sysPrompt, userPrompt)
	if err != nil {
		return nil, false
	}
	var out tier1ScreenOutput
	if !extractJSONObject(rawOut, &out) || len(out.Decisions) == 0 {
		return nil, false
	}
	var clean []ScreenDecision
	for _, d := range out.Decisions {
		if !validIDs[d.ClearanceID] {
			continue
		}
		dec := NormalizeScreenerDecision(d.Decision)
		if dec == "" {
			dec = "ask_human"
		}
		conf := strings.ToLower(strings.TrimSpace(d.Confidence))
		if conf != "high" && conf != "medium" && conf != "low" {
			conf = "medium"
		}
		clean = append(clean, ScreenDecision{
			ClearanceID: d.ClearanceID,
			Decision:    dec,
			Confidence:  conf,
			Reason:      strings.TrimSpace(d.Reason),
		})
	}
	return clean, len(clean) > 0
}

func normalizeAndValidateActions(raw []Action) []Action {
	var out []Action
	for _, a := range raw {
		t := strings.ToLower(strings.TrimSpace(a.Type))
		t = strings.ReplaceAll(t, "-", "_")
		a.Type = t
		switch t {
		case "move":
			a.Target = NormalizeBoxTarget(a.Target)
			if a.PostingID <= 0 || a.Target == "" || a.Target == "bubblebox" {
				continue
			}
		case "label", "unlabel":
			a.Label = strings.TrimSpace(a.Label)
			if a.PostingID <= 0 || (a.Label == "" && a.LabelID == 0) {
				continue
			}
		case "bubble_up":
			a.When = NormalizeBubbleWhen(a.When)
			if a.When == "" {
				a.When = "now"
			}
			if a.PostingID <= 0 {
				continue
			}
		case "pop_bubble", "mark_seen", "mark_unseen", "trash", "open_thread":
			if a.PostingID <= 0 {
				continue
			}
		case "screen":
			dec := NormalizeScreenerDecision(nonEmptyStr(a.Decision, a.Target))
			if a.ClearanceID <= 0 || dec == "" || dec == "ask_human" {
				continue
			}
			a.Decision = dec
			a.Target = dec
		case "filter_postings":
			if len(a.PostingIDs) == 0 {
				continue
			}
		case "draft_reply":
			a.Body = strings.TrimSpace(a.Body)
			if a.Body == "" {
				continue
			}
		default:
			continue
		}
		out = append(out, a)
		if len(out) >= 25 {
			break
		}
	}
	return out
}

func extractJSONObject(raw string, dst any) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if json.Unmarshal([]byte(trimmed), dst) == nil {
		return true
	}
	start := strings.IndexByte(trimmed, '{')
	end := strings.LastIndexByte(trimmed, '}')
	if start >= 0 && end > start {
		return json.Unmarshal([]byte(trimmed[start:end+1]), dst) == nil
	}
	return false
}
