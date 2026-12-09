package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/mailhtml"
	"github.com/basecamp/hey-cli/internal/output"
	"github.com/basecamp/hey-cli/internal/store"
	"github.com/basecamp/hey-cli/internal/terminal"
)

const rpcMaxLineBytes = 16 << 20 // 16 MiB

type rpcCommand struct {
	cmd *cobra.Command
}

func newRPCCommand() *rpcCommand {
	rc := &rpcCommand{}
	rc.cmd = &cobra.Command{
		Use:   "rpc",
		Short: "Run a persistent JSON-RPC worker over stdin/stdout",
		Long: "Start a persistent line-delimited JSON-RPC worker backed by a single heybrain.Engine instance. " +
			"Consolidates fast sync, Action Cable watch doorbells, persistent offline outbox, local SQLite queries, " +
			"thread/feed rendering, mutations, and fast agent routing into one long-lived process. " +
			"Local reads cover every linked account unless the CLI is set to one; a request's \"account_id\" " +
			"(an account's id, or \"all\") chooses for that request, and accounts.list lists them.",
		Example: "  hey rpc --json",
		RunE:    rc.run,
		Args:    cobra.NoArgs,
	}
	return rc
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

type rpcResponse struct {
	ID     json.RawMessage `json:"id"`
	OK     bool            `json:"ok"`
	Result any             `json:"result,omitempty"`
	Error  *rpcErrorBody   `json:"error,omitempty"`
}

type rpcEventEnvelope struct {
	Event   string `json:"event"`
	Kind    string `json:"kind,omitempty"`
	TopicID int64  `json:"topic_id,omitempty"`
	BoxKind string `json:"box_kind,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Data    any    `json:"data,omitempty"`
}

type rpcServer struct {
	eng          *heybrain.Engine
	out          io.Writer
	writeMu      sync.Mutex
	shuttingDown atomic.Bool
	shutdownOnce sync.Once
	shutdownCh   chan struct{}
}

func (s *rpcServer) writeLine(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	b = append(b, '\n')
	s.writeMu.Lock()
	_, _ = s.out.Write(b)
	s.writeMu.Unlock()
}

func (s *rpcServer) OnStoreChanged(eventJSON string) {
	var ev heybrain.ChangeEvent
	if err := json.Unmarshal([]byte(eventJSON), &ev); err != nil {
		return
	}
	eventName := "change"
	switch ev.Kind {
	case "outbox":
		eventName = "outbox"
	case "sync":
		eventName = "sync"
	}
	s.writeLine(rpcEventEnvelope{
		Event:   eventName,
		Kind:    ev.Kind,
		TopicID: ev.TopicID,
		BoxKind: ev.BoxKind,
		Reason:  ev.Reason,
		Data:    ev,
	})
}

func (s *rpcServer) triggerShutdown() {
	s.shuttingDown.Store(true)
	s.shutdownOnce.Do(func() {
		close(s.shutdownCh)
	})
}

func (c *rpcCommand) run(cmd *cobra.Command, _ []string) error {
	ctx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	srv := &rpcServer{
		out:        cmd.OutOrStdout(),
		shutdownCh: make(chan struct{}),
	}

	engCfg := heybrain.Config{
		BaseURL:        cfg.BaseURL,
		OAuthIssuerURL: cfg.OAuthIssuerURL,
		OAuthTokenURL:  cfg.OAuthTokenURL,
		DBPath:         config.DBPath(),
		AvatarsDir:     config.AvatarsDir(),
		CacheDir:       config.CacheDir(),
		AccountID:      cfg.AccountID,
		AuthManager:    authMgr,
	}
	eng, err := heybrain.Open(ctx, engCfg, nil, srv)
	if err != nil {
		return fmt.Errorf("open heybrain engine: %w", err)
	}
	srv.eng = eng
	if registeredAgentHandler != nil {
		eng.SetAgentHandler(registeredAgentHandler(eng))
	}

	pendingCount, _ := eng.PendingOutboxCount(ctx)
	srv.writeLine(rpcEventEnvelope{
		Event: "ready",
		Kind:  "ready",
		Data: map[string]any{
			"db_path":        eng.Store().Path(),
			"schema_version": store.CurrentSchemaVersion,
			"pending_outbox": pendingCount,
		},
	})

	reqCtx, cancelReqs := context.WithCancel(ctx)
	defer cancelReqs()

	var reqWG sync.WaitGroup
	linesCh := make(chan []byte, 32)
	scanErrCh := make(chan error, 1)

	go func() {
		defer close(linesCh)
		reader := bufio.NewReaderSize(cmd.InOrStdin(), 64*1024)
		for {
			line, readErr := reader.ReadBytes('\n')
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				if len(trimmed) > rpcMaxLineBytes {
					scanErrCh <- fmt.Errorf("rpc request exceeds %d bytes", rpcMaxLineBytes)
					return
				}
				select {
				case linesCh <- []byte(trimmed):
				case <-srv.shutdownCh:
					return
				case <-ctx.Done():
					return
				}
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					scanErrCh <- readErr
				}
				return
			}
		}
	}()

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-srv.shutdownCh:
			break loop
		case raw, open := <-linesCh:
			if !open {
				break loop
			}
			var req rpcRequest
			if decErr := json.Unmarshal(raw, &req); decErr != nil {
				srv.writeLine(rpcResponse{
					ID: json.RawMessage("null"),
					OK: false,
					Error: &rpcErrorBody{
						Code:    apierr.CodeUsage,
						Message: fmt.Sprintf("invalid JSON-RPC request: %v", decErr),
					},
				})
				continue
			}
			if len(req.ID) == 0 {
				req.ID = json.RawMessage("null")
			}

			if req.Method == "shutdown" {
				logAudit([]string{"hey", "rpc", "shutdown"}, 0, 0)
				srv.writeLine(rpcResponse{
					ID:     req.ID,
					OK:     true,
					Result: map[string]any{"shutting_down": true},
				})
				srv.triggerShutdown()
				cancelReqs()
				break loop
			}

			if srv.shuttingDown.Load() {
				srv.writeLine(rpcResponse{
					ID:    req.ID,
					OK:    false,
					Error: &rpcErrorBody{Code: apierr.CodeUsage, Message: "server is shutting down"},
				})
				continue
			}

			reqWG.Add(1)
			go func(r rpcRequest) {
				defer reqWG.Done()
				started := time.Now()
				res, callErr := srv.dispatch(reqCtx, r.Method, r.Params)
				dur := time.Since(started)
				if callErr != nil {
					ae := apierr.AsError(callErr)
					logAudit(rpcAuditArgs(r.Method, r.Params), output.ExitCodeFor(callErr), dur)
					srv.writeLine(rpcResponse{
						ID: r.ID,
						OK: false,
						Error: &rpcErrorBody{
							Code:    ae.Code,
							Message: ae.Message,
							Hint:    ae.Hint,
						},
					})
					return
				}
				logAudit(rpcAuditArgs(r.Method, r.Params), 0, dur)
				srv.writeLine(rpcResponse{
					ID:     r.ID,
					OK:     true,
					Result: res,
				})
			}(req)
		}
	}

	// Cancel in-flight HTTP/sync/retry RPCs immediately on shutdown or stdin EOF
	// before draining goroutines, then stop watch and close Engine cleanly.
	cancelReqs()
	_ = eng.StopWatch()
	reqWG.Wait()
	_ = eng.Close()

	select {
	case sErr := <-scanErrCh:
		return sErr
	default:
		return nil
	}
}

// registeredAgentHandler allows M3 (internal/cmd/agent.go + internal/heybrain/agent.go)
// to attach an AgentHandler to rpc.go's Engine without editing rpc.go.
var registeredAgentHandler func(eng *heybrain.Engine) heybrain.AgentHandler

func (s *rpcServer) dispatch(ctx context.Context, method string, params json.RawMessage) (any, error) {
	eng := s.eng
	ctx, err := withRPCAccount(ctx, params)
	if err != nil {
		return nil, err
	}
	switch method {
	case "ping":
		cnt, _ := eng.PendingOutboxCount(ctx)
		return map[string]any{
			"pong":           true,
			"db_path":        eng.Store().Path(),
			"schema_version": store.CurrentSchemaVersion,
			"pending_outbox": cnt,
		}, nil

	case "auth.status":
		return eng.AuthStatus(ctx)

	case "accounts.list":
		items, err := eng.ListAccounts(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "sync.now":
		var p struct {
			Full       bool `json:"full"`
			Phase1Only bool `json:"phase1_only"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.SyncOnceWithOptions(ctx, heybrain.FastSyncOptions{
			Full:       p.Full,
			Phase1Only: p.Phase1Only,
		})

	case "watch.start":
		if err := eng.StartWatch(); err != nil { //nolint:contextcheck // watch loop owns its lifecycle context inside Engine
			return nil, err
		}
		return map[string]any{"watching": true}, nil

	case "watch.stop":
		if err := eng.StopWatch(); err != nil {
			return nil, err
		}
		return map[string]any{"watching": false}, nil

	case "outbox.status":
		return eng.OutboxStatus(ctx)

	case "outbox.count":
		cnt, err := eng.PendingOutboxCount(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"count": cnt}, nil

	case "outbox.flush":
		return eng.FlushOutbox(ctx)

	case "imbox.state":
		return eng.GetImboxState(ctx)

	case "box.list":
		var p struct {
			BoxKind string `json:"box_kind"`
			Limit   int    `json:"limit"`
			Offset  int    `json:"offset"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.ListBox(ctx, p.BoxKind, p.Limit, p.Offset)

	case "box.sync":
		var p struct {
			BoxKind  string `json:"box_kind"`
			LoadMore bool   `json:"load_more"`
			Full     bool   `json:"full"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.SyncBox(ctx, p.BoxKind, p.LoadMore, p.Full)

	case "search":
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.Search(ctx, p.Query, p.Limit)
		if err != nil {
			return nil, err
		}
		return heybrain.SearchResultDTO{Query: p.Query, Items: items}, nil

	case "thread.get":
		var p struct {
			TopicID int64 `json:"topic_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetThread(ctx, p.TopicID)

	case "world.list":
		var p struct {
			ListEmail string `json:"list_email"`
			Limit     int    `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.ListWorldPosts(ctx, p.ListEmail, p.Limit)

	case "world.get":
		var p struct {
			Token     string `json:"token"`
			PostingID int64  `json:"posting_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetWorldPost(ctx, p.Token, p.PostingID)

	case "draft.get":
		var p struct {
			DraftID int64 `json:"draft_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetDraft(ctx, p.DraftID)

	case "draft.save":
		var p heybrain.DraftUpdateParams
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		p.Send = false
		return eng.SaveOrSendDraft(ctx, p)

	case "draft.send":
		var p heybrain.DraftUpdateParams
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		p.Send = true
		return eng.SaveOrSendDraft(ctx, p)

	case "draft.delete":
		var p struct {
			DraftID int64 `json:"draft_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.DeleteDraft(ctx, p.DraftID)

	case "agent_chat.get":
		var p struct {
			Key string `json:"key"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetAgentChat(ctx, p.Key)

	case "agent_chat.save":
		var p struct {
			Key       string          `json:"key"`
			Payload   json.RawMessage `json:"payload"`
			UpdatedAt string          `json:"updated_at"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.SaveAgentChat(ctx, p.Key, p.Payload, p.UpdatedAt)

	case "agent_chat.delete":
		var p struct {
			Key       string `json:"key"`
			DeletedAt string `json:"deleted_at"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.DeleteAgentChat(ctx, p.Key, p.DeletedAt)

	case "thread.html":
		var p heybrain.ThreadHTMLRequest
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.RenderThreadHTML(ctx, p)

	case "feed.html":
		var p struct {
			Palette           mailhtml.ThemeTokens `json:"palette"`
			Limit             int                  `json:"limit"`
			AllowRemoteImages bool                 `json:"allow_remote_images"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.RenderFeedHTML(ctx, p.Palette, p.Limit, p.AllowRemoteImages)

	case "screener.list":
		var p struct {
			Limit int `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.ListScreener(ctx, p.Limit)
		if err != nil {
			return nil, err
		}
		return heybrain.ScreenerListDTO{Items: items}, nil

	case "labels.list":
		items, err := eng.ListLabels(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "labels.for_topic":
		var p struct {
			TopicID int64 `json:"topic_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.GetThreadLabels(ctx, p.TopicID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "labels.postings":
		var p struct {
			FolderID int64 `json:"folder_id"`
			Limit    int   `json:"limit"`
			Offset   int   `json:"offset"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.ListLabelPostings(ctx, p.FolderID, p.Limit, p.Offset)

	case "contacts.list":
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.SearchContacts(ctx, p.Query, p.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "contacts.suggest":
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.SuggestContacts(ctx, p.Query, p.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "contacts.detail":
		var p struct {
			ContactID int64 `json:"contact_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetContactDetail(ctx, p.ContactID)

	case "files.search":
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.SearchFiles(ctx, p.Query, p.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "collections.list":
		items, err := eng.ListCollections(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "stickies.list":
		var p struct {
			Limit int `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		items, err := eng.ListStickies(ctx, p.Limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "bundle.view":
		var p struct {
			PostingID int64 `json:"posting_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetBundle(ctx, p.PostingID)

	case "drafts.list":
		items, err := eng.ListLocalDrafts()
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil

	case "drafts.save":
		var d heybrain.DraftRecord
		if err := decodeRPCParams(params, &d); err != nil {
			return nil, err
		}
		return eng.SaveLocalDraft(d)

	case "drafts.delete":
		var p struct {
			ID string `json:"id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := eng.DeleteLocalDraft(p.ID); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true}, nil

	case "reply.prefill":
		var p struct {
			TopicID int64 `json:"topic_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.ReplyPrefill(ctx, p.TopicID)

	case "attachment.download":
		var p struct {
			EntryID  int64  `json:"entry_id"`
			Selector string `json:"selector"`
			DestPath string `json:"dest_path"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.DownloadAttachment(ctx, p.EntryID, p.Selector, p.DestPath)

	case "mutation.enqueue":
		var req heybrain.MutationRequest
		if err := decodeRPCParams(params, &req); err != nil {
			return nil, err
		}
		writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancelWrite()
		res, err := eng.EnqueueAndApplyMutation(writeCtx, req)
		if err != nil {
			return nil, err
		}
		eng.ScheduleOutboxFlush()
		return res, nil

	case "triage.move":
		return s.enqueueWithKind(ctx, "move", params)
	case "triage.seen":
		return s.enqueueWithKind(ctx, "seen", params)
	case "triage.trash":
		return s.enqueueWithKind(ctx, "trash", params)
	case "triage.bubble_up":
		return s.enqueueWithKind(ctx, "bubble_up", params)
	case "triage.pop_bubble":
		return s.enqueueWithKind(ctx, "pop_bubble", params)
	case "screener.screen":
		return s.enqueueWithKind(ctx, "screen", params)
	case "labels.add":
		return s.enqueueWithKind(ctx, "label_add", params)
	case "labels.remove":
		return s.enqueueWithKind(ctx, "label_remove", params)
	case "labels.create":
		return s.enqueueWithKind(ctx, "label_create", params)
	case "thread.rename":
		return s.enqueueWithKind(ctx, "rename", params)
	case "thread.comment":
		return s.enqueueWithKind(ctx, "comment", params)
	case "contact.deliver":
		return s.enqueueWithKind(ctx, "contact_deliver", params)
	case "contact.bundle":
		return s.enqueueWithKind(ctx, "contact_bundle", params)
	case "contact.note":
		return s.enqueueWithKind(ctx, "contact_note", params)
	case "stickies.create":
		return s.enqueueWithKind(ctx, "sticky_create", params)
	case "stickies.update":
		return s.enqueueWithKind(ctx, "sticky_update", params)
	case "stickies.delete":
		return s.enqueueWithKind(ctx, "sticky_delete", params)
	case "stickies.move":
		return s.enqueueWithKind(ctx, "sticky_move", params)

	case "message.send":
		var req heybrain.SendMessageRequest
		if err := decodeRPCParams(params, &req); err != nil {
			return nil, err
		}
		kind := strings.ToLower(strings.TrimSpace(req.Kind))
		if kind == "" {
			if req.TopicID > 0 {
				kind = "reply"
			} else {
				kind = "compose"
			}
		}
		mutKind := "send_" + kind
		writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancelWrite()
		res, err := eng.EnqueueAndApplyMutation(writeCtx, heybrain.MutationRequest{
			Kind:            mutKind,
			TopicID:         req.TopicID,
			EntryID:         req.EntryID,
			From:            req.From,
			ActingSenderID:  req.ActingSenderID,
			To:              req.To,
			CC:              req.CC,
			BCC:             req.BCC,
			Subject:         req.Subject,
			BodyMarkdown:    req.BodyMarkdown,
			BodyHTML:        req.BodyHTML,
			AttachmentPaths: req.AttachmentPaths,
			DraftID:         req.DraftID,
			NoNameTag:       req.NoNameTag,
		})
		if err != nil {
			return nil, err
		}
		eng.ScheduleOutboxFlush()
		return res, nil

	case "collection.add":
		var p struct {
			TopicID      int64 `json:"topic_id"`
			CollectionID int64 `json:"collection_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := eng.AddToCollection(ctx, p.TopicID, p.CollectionID); err != nil {
			return nil, err
		}
		return map[string]any{"added": true}, nil

	case "collection.remove":
		var p struct {
			TopicID      int64 `json:"topic_id"`
			CollectionID int64 `json:"collection_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		if err := eng.RemoveFromCollection(ctx, p.TopicID, p.CollectionID); err != nil {
			return nil, err
		}
		return map[string]any{"removed": true}, nil

	case "ignore.set":
		var p struct {
			PostingIDs []int64 `json:"posting_ids"`
			PostingID  int64   `json:"posting_id"`
			Ignore     bool    `json:"ignore"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		ids := p.PostingIDs
		if len(ids) == 0 && p.PostingID > 0 {
			ids = []int64{p.PostingID}
		}
		if err := eng.IgnorePostings(ctx, ids, p.Ignore); err != nil {
			return nil, err
		}
		return map[string]any{"ignored": p.Ignore}, nil

	case "agent.turn":
		h := eng.AgentHandler()
		if h == nil {
			return nil, apierr.ErrUsage("agent handler not initialized")
		}
		return h.Turn(params)

	case "agent.search":
		h := eng.AgentHandler()
		if h == nil {
			return nil, apierr.ErrUsage("agent handler not initialized")
		}
		var p struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return h.Search(p.Query, p.Limit)

	case "agent.screen":
		h := eng.AgentHandler()
		if h == nil {
			return nil, apierr.ErrUsage("agent handler not initialized")
		}
		return h.Screen(params)

	default:
		return nil, apierr.ErrUsage("unknown RPC method: " + method)
	}
}

func (s *rpcServer) enqueueWithKind(ctx context.Context, kind string, params json.RawMessage) (any, error) {
	var req heybrain.MutationRequest
	if err := decodeRPCParams(params, &req); err != nil {
		return nil, err
	}
	req.Kind = kind
	writeCtx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancelWrite()
	res, err := s.eng.EnqueueAndApplyMutation(writeCtx, req)
	if err != nil {
		return nil, err
	}
	s.eng.ScheduleOutboxFlush()
	return res, nil
}

func rpcAuditArgs(method string, params json.RawMessage) []string {
	switch method {
	case "sync.now":
		args := []string{"hey", "sync", "--json"}
		var p struct {
			Full       bool `json:"full"`
			Phase1Only bool `json:"phase1_only"`
		}
		if json.Unmarshal(params, &p) == nil {
			if p.Full {
				args = append(args, "--full")
			}
			if p.Phase1Only {
				args = append(args, "--phase1-only")
			}
		}
		return args
	case "triage.seen":
		return rpcAuditArgsForMutation("seen", params)
	case "triage.trash":
		return rpcAuditArgsForMutation("trash", params)
	case "triage.move":
		return rpcAuditArgsForMutation("move", params)
	case "triage.bubble_up":
		return rpcAuditArgsForMutation("bubble_up", params)
	case "triage.pop_bubble":
		return rpcAuditArgsForMutation("pop_bubble", params)
	case "screener.screen":
		return rpcAuditArgsForMutation("screen", params)
	case "labels.add":
		return rpcAuditArgsForMutation("label_add", params)
	case "labels.remove":
		return rpcAuditArgsForMutation("label_remove", params)
	case "labels.create":
		return rpcAuditArgsForMutation("label_create", params)
	case "thread.rename":
		return rpcAuditArgsForMutation("rename", params)
	case "thread.comment":
		return rpcAuditArgsForMutation("comment", params)
	case "contact.deliver":
		return rpcAuditArgsForMutation("contact_deliver", params)
	case "contact.bundle":
		return rpcAuditArgsForMutation("contact_bundle", params)
	case "contact.note":
		return rpcAuditArgsForMutation("contact_note", params)
	case "stickies.create":
		return rpcAuditArgsForMutation("sticky_create", params)
	case "stickies.update":
		return rpcAuditArgsForMutation("sticky_update", params)
	case "stickies.delete":
		return rpcAuditArgsForMutation("sticky_delete", params)
	case "stickies.move":
		return rpcAuditArgsForMutation("sticky_move", params)
	case "mutation.enqueue":
		var req heybrain.MutationRequest
		if json.Unmarshal(params, &req) == nil && req.Kind != "" {
			return rpcAuditArgsForMutation(req.Kind, params)
		}
	case "message.send":
		var req heybrain.SendMessageRequest
		if json.Unmarshal(params, &req) == nil {
			kind := strings.ToLower(strings.TrimSpace(req.Kind))
			if kind == "" {
				if req.TopicID > 0 {
					kind = "reply"
				} else {
					kind = "compose"
				}
			}
			args := []string{"hey", kind}
			if req.TopicID > 0 {
				args = append(args, strconv.FormatInt(req.TopicID, 10))
			}
			return args
		}
	}
	return []string{"hey", "rpc", method}
}

func rpcAuditArgsForMutation(kind string, params json.RawMessage) []string {
	var req heybrain.MutationRequest
	_ = json.Unmarshal(params, &req)
	ids := append([]int64(nil), req.PostingIDs...)
	if len(ids) == 0 && req.PostingID != 0 {
		ids = []int64{req.PostingID}
	}
	appendIDs := func(args []string) []string {
		for _, id := range ids {
			args = append(args, strconv.FormatInt(id, 10))
		}
		return args
	}

	switch kind {
	case "seen":
		verb := "seen"
		if req.Seen != nil && !*req.Seen {
			verb = "unseen"
		}
		return appendIDs([]string{"hey", verb})
	case "trash":
		return appendIDs([]string{"hey", "trash"})
	case "move":
		args := appendIDs([]string{"hey", "move"})
		if req.TargetBoxKind != "" {
			args = append(args, "--to", req.TargetBoxKind)
		}
		return args
	case "bubble_up":
		return appendIDs([]string{"hey", "bubble", "up"})
	case "pop_bubble":
		return appendIDs([]string{"hey", "bubble", "pop"})
	case "screen":
		args := []string{"hey", "screen"}
		if req.Decision != "" {
			args = append(args, req.Decision)
		}
		if req.ClearanceID != 0 {
			args = append(args, strconv.FormatInt(req.ClearanceID, 10))
		}
		return args
	case "label_add":
		args := appendIDs([]string{"hey", "label", "add"})
		if req.FolderID != 0 {
			args = append(args, "--to", strconv.FormatInt(req.FolderID, 10))
		}
		return args
	case "label_remove":
		args := appendIDs([]string{"hey", "label", "remove"})
		if req.FolderID != 0 {
			args = append(args, "--from", strconv.FormatInt(req.FolderID, 10))
		}
		return args
	case "label_create":
		args := []string{"hey", "label", "create"}
		if req.Name != "" {
			args = append(args, req.Name)
		}
		return appendIDs(args)
	case "rename":
		return []string{"hey", "thread", "rename", strconv.FormatInt(req.TopicID, 10)}
	case "comment":
		return []string{"hey", "thread", "comment", strconv.FormatInt(req.TopicID, 10)}
	case "contact_deliver":
		args := []string{"hey", "contact", "deliver", strconv.FormatInt(req.ContactID, 10)}
		if req.Destination != "" {
			args = append(args, "--to", req.Destination)
		}
		return args
	case "contact_bundle":
		return []string{"hey", "contact", "bundle", strconv.FormatInt(req.ContactID, 10)}
	case "contact_note":
		return []string{"hey", "contact", "note", strconv.FormatInt(req.ContactID, 10)}
	case "sticky_create":
		return []string{"hey", "sticky", "create"}
	case "sticky_update":
		return []string{"hey", "sticky", "update", strconv.FormatInt(req.StickyID, 10)}
	case "sticky_delete":
		return []string{"hey", "sticky", "delete", strconv.FormatInt(req.StickyID, 10)}
	case "sticky_move":
		return []string{"hey", "sticky", "move", strconv.FormatInt(req.StickyID, 10)}
	case "send_compose":
		return []string{"hey", "compose"}
	case "send_reply":
		return []string{"hey", "reply", strconv.FormatInt(req.TopicID, 10)}
	case "send_forward":
		return []string{"hey", "forward", strconv.FormatInt(req.TopicID, 10)}
	default:
		return []string{"hey", "rpc", kind}
	}
}

// withRPCAccount narrows the local reads of one request to the account its params
// name. A request without one reads the account the CLI is set to.
func withRPCAccount(ctx context.Context, raw json.RawMessage) (context.Context, error) {
	id, named, err := parseRPCAccount(raw)
	if err != nil || !named {
		return ctx, err
	}
	return heybrain.WithAccount(ctx, id), nil
}

// parseRPCAccount reads a request's "account_id": a linked account's id, as a number
// or a string, or "all" (or 0) for every account. named is false when there is none.
func parseRPCAccount(raw json.RawMessage) (id int64, named bool, err error) {
	// Params that are not an object are left to the method's own decoding to refuse.
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") || !json.Valid(raw) {
		return 0, false, nil
	}
	var p struct {
		AccountID json.RawMessage `json:"account_id"`
	}
	_ = json.Unmarshal(raw, &p)
	if len(p.AccountID) == 0 || string(p.AccountID) == "null" {
		return 0, false, nil
	}
	value := string(p.AccountID)
	var text string
	if json.Unmarshal(p.AccountID, &text) == nil {
		if text == config.AllAccounts {
			return 0, true, nil
		}
		value = text
	}
	id, parseErr := strconv.ParseInt(value, 10, 64)
	if parseErr != nil || id < 0 {
		return 0, false, apierr.ErrUsage(fmt.Sprintf("invalid account_id %s: use a linked account's id or %q", terminal.SanitizeLine(value), config.AllAccounts))
	}
	return id, true, nil
}

func decodeRPCParams(raw json.RawMessage, dst any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return apierr.ErrUsage(fmt.Sprintf("invalid params: %v", err))
	}
	return nil
}
