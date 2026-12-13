package mcpserver

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/basecamp/mcp/confirm"
	"github.com/basecamp/mcp/gateway"

	"github.com/basecamp/hey-cli/internal/version"
)

// Name identifies the server in the MCP initialize handshake. The version is
// the CLI's own: `hey mcp` is the CLI serving MCP, not a separate product.
const Name = "hey-cli"

// Config selects the served tool surface.
type Config struct {
	// ReadOnly drops every write action from the catalog and refuses write
	// dispatch outright. Without it, the operations that can deliver mail
	// still only save drafts (drafts.go).
	ReadOnly bool
	// Domains narrows the served domains by key ("boxes", "search", ...).
	// Empty means all. Unknown keys are a startup error — fail closed.
	Domains []string
	// Send is set when the sign-in can send. It serves send_draft in its own hey_send
	// tool (send.go) when the threads domain is served and the server isn't read-only.
	// Nil serves no way to send.
	Send *SendConfig
	// Attach serves attach_file in its own hey_attach tool (attach.go) when the threads
	// domain is served and the server isn't read-only. Nil serves none.
	Attach *AttachConfig
}

// Server wraps the toolkit gateway serving hey's derived catalog, dispatching
// through the CLI's authenticated SDK client.
type Server struct {
	gw        *gateway.Server
	openWorld map[string]bool
	sender    *sender
	attacher  *attacher
}

// New derives the catalog and hands it to the gateway, which applies the
// config's domain and read-only filters. Tool calls dispatch through api.
func New(api API, cfg Config) (*Server, error) {
	if api == nil {
		return nil, fmt.Errorf("mcpserver: API client is required")
	}

	cat, err := loadCatalog(cfg.ReadOnly)
	if err != nil {
		return nil, fmt.Errorf("derive catalog: %w", err)
	}
	withholdOperations(cat)
	if err = holdToDrafts(cat); err != nil {
		return nil, fmt.Errorf("hold sending operations to drafts: %w", err)
	}
	describeSideEffects(cat)

	var send *sender
	if cfg.Send != nil && !cfg.ReadOnly && servesDomain(cfg.Domains, "threads") {
		if send, err = newSender(*cfg.Send); err != nil {
			return nil, fmt.Errorf("serve send_draft: %w", err)
		}
	}

	var attach *attacher
	if cfg.Attach != nil && !cfg.ReadOnly && servesDomain(cfg.Domains, "threads") {
		if attach, err = newAttacher(*cfg.Attach); err != nil {
			return nil, fmt.Errorf("serve attach_file: %w", err)
		}
	}

	gw, err := gateway.New(cat.GatewayDomains(), gateway.Config{
		ReadOnly: cfg.ReadOnly,
		Domains:  cfg.Domains,
		Handler:  dispatcher{api: api}.handle,
	})
	if err != nil {
		return nil, err
	}

	openWorld, err := openWorldHints(gw.Domains())
	if err != nil {
		return nil, fmt.Errorf("derive open-world hints: %w", err)
	}

	return &Server{gw: gw, openWorld: openWorld, sender: send, attacher: attach}, nil
}

// servesDomain reports whether a domain selection includes key; empty selects all.
func servesDomain(selected []string, key string) bool {
	return len(selected) == 0 || slices.Contains(selected, key)
}

// ServesAttach reports whether attach_file is served.
func (s *Server) ServesAttach() bool {
	return s.attacher != nil
}

// ServesSend reports whether send_draft is served.
func (s *Server) ServesSend() bool {
	return s.sender != nil
}

// Domains returns the served domains.
func (s *Server) Domains() []gateway.Domain {
	return s.gw.Domains()
}

// BuildMCPServer constructs the SDK MCP server with one gateway tool per
// served domain, hey_attach when attach_file is served, and hey_send when
// send_draft is served.
func (s *Server) BuildMCPServer(logger *slog.Logger) *mcp.Server {
	server := s.gw.BuildMCPServer(&mcp.Implementation{Name: Name, Version: version.Version}, logger)
	server.AddReceivingMiddleware(overlayOpenWorld(s.openWorld))
	if s.attacher != nil {
		server.AddTool(s.attacher.tool(), s.attacher.handle)
	}
	if s.sender != nil {
		server.AddTool(s.sender.tool(), s.sender.handle)
		server.AddReceivingMiddleware(markSendable, confirm.FilterTools(listSendToClientsThatCanAsk))
	}
	return server
}

// listSendToClientsThatCanAsk lists hey_send only to a client that can be asked,
// since send_draft sends only on the person's answer to its confirmation: a client
// that can't answer one isn't offered a tool it can't complete, and its draft saves
// name the draft's page in HEY instead.
//
// Only the list changes. A call from a client whose list is cached still runs, and
// gets the draft's link with nothing sent (sending-safety D3).
func listSendToClientsThatCanAsk(req *mcp.ListToolsRequest) func(name string) bool {
	asks := canElicitForm(req)
	return func(name string) bool { return asks || name != sendToolName }
}

// markSendable tells each tool call whether its client is offered hey_send
// (sendable), so a draft save's note says what tools/list does.
func markSendable(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == "tools/call" {
			ctx = context.WithValue(ctx, sendableKey{}, canElicitForm(req))
		}
		return next(ctx, method, req)
	}
}

type sendableKey struct{}

// sendable reports whether this tool call's client is offered hey_send.
func sendable(ctx context.Context) bool {
	asks, _ := ctx.Value(sendableKey{}).(bool)
	return asks
}
