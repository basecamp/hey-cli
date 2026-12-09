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
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/config"
	"github.com/basecamp/hey-cli/internal/heybrain"
	"github.com/basecamp/hey-cli/internal/store"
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
			"Serves sync, the Action Cable watch, local SQLite reads and changes to mail to a desktop client " +
			"from one long-lived process. The local store holds every linked account.",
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
	if ev.Kind == "sync" {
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
	eng, err := heybrain.Open(ctx, engCfg, srv)
	if err != nil {
		return fmt.Errorf("open heybrain engine: %w", err)
	}
	srv.eng = eng

	srv.writeLine(rpcEventEnvelope{
		Event: "ready",
		Kind:  "ready",
		Data: map[string]any{
			"db_path":        eng.Store().Path(),
			"schema_version": store.CurrentSchemaVersion,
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
				res, callErr := srv.dispatch(reqCtx, r.Method, r.Params)
				if callErr != nil {
					ae := apierr.AsError(callErr)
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

func (s *rpcServer) dispatch(ctx context.Context, method string, params json.RawMessage) (any, error) {
	eng := s.eng
	switch method {
	case "ping":
		return map[string]any{
			"pong":           true,
			"db_path":        eng.Store().Path(),
			"schema_version": store.CurrentSchemaVersion,
		}, nil

	case "auth.status":
		return eng.AuthStatus(ctx)

	case "sync.now":
		var p struct {
			Full bool `json:"full"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.SyncOnce(ctx, p.Full)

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

	case "thread.get":
		var p struct {
			TopicID int64 `json:"topic_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetThread(ctx, p.TopicID)

	case "labels.list":
		items, err := eng.ListLabels(ctx)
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

	case "contacts.detail":
		var p struct {
			ContactID int64 `json:"contact_id"`
		}
		if err := decodeRPCParams(params, &p); err != nil {
			return nil, err
		}
		return eng.GetContactDetail(ctx, p.ContactID)

	case "collections.list":
		items, err := eng.ListCollections(ctx)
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

	case "triage.move":
		return s.applyWithKind(ctx, "move", params)
	case "triage.seen":
		return s.applyWithKind(ctx, "seen", params)
	case "triage.trash":
		return s.applyWithKind(ctx, "trash", params)
	case "triage.bubble_up":
		return s.applyWithKind(ctx, "bubble_up", params)
	case "triage.pop_bubble":
		return s.applyWithKind(ctx, "pop_bubble", params)
	case "screener.screen":
		return s.applyWithKind(ctx, "screen", params)
	case "labels.add":
		return s.applyWithKind(ctx, "label_add", params)
	case "labels.remove":
		return s.applyWithKind(ctx, "label_remove", params)
	case "labels.create":
		return s.applyWithKind(ctx, "label_create", params)
	case "thread.rename":
		return s.applyWithKind(ctx, "rename", params)
	case "thread.comment":
		return s.applyWithKind(ctx, "comment", params)
	case "contact.deliver":
		return s.applyWithKind(ctx, "contact_deliver", params)
	case "contact.bundle":
		return s.applyWithKind(ctx, "contact_bundle", params)
	case "contact.note":
		return s.applyWithKind(ctx, "contact_note", params)

	case "message.send":
		var req heybrain.SendMessageRequest
		if err := decodeRPCParams(params, &req); err != nil {
			return nil, err
		}
		return eng.SendMessage(ctx, req)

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

	default:
		return nil, apierr.ErrUsage("unknown RPC method: " + method)
	}
}

// applyWithKind makes the change a mutation RPC names on HEY now, through the
// engine's direct path.
func (s *rpcServer) applyWithKind(ctx context.Context, kind string, params json.RawMessage) (any, error) {
	var req heybrain.MutationRequest
	if err := decodeRPCParams(params, &req); err != nil {
		return nil, err
	}
	req.Kind = kind
	return s.eng.ApplyMutation(ctx, req)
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
