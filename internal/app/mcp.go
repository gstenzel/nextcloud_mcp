package app

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/observability"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const maxToolOutput = 256 << 10

type principalKey struct{}
type loadSession func(context.Context, identity.Principal) (*nextcloud.Session, error)

type compiledTool struct {
	definition    tool.Definition
	input, output *jsonschema.Resolved
}

type mcpRuntime struct {
	policy *policy
	load   loadSession
	base   string
	log    *slog.Logger
	tools  []compiledTool
	mu     sync.Mutex
	state  *policySnapshot
	server *mcp.Server
}

func newMCP(p *policy, load loadSession, base string, log *slog.Logger) (*mcpRuntime, error) {
	r := &mcpRuntime{policy: p, load: load, base: base, log: log, tools: []compiledTool{}}
	for _, def := range p.defs {
		input, err := def.InputSchema.Resolve(nil)
		if err != nil {
			return nil, err
		}
		output, err := def.OutputSchema.Resolve(nil)
		if err != nil {
			return nil, err
		}
		r.tools = append(r.tools, compiledTool{definition: def, input: input, output: output})
	}
	return r, nil
}

func (r *mcpRuntime) handler() http.Handler {
	return mcp.NewStreamableHTTPHandler(r.getServer, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          2 << 20,
		Logger:                       slog.New(slog.DiscardHandler),
	})
}

func (r *mcpRuntime) getServer(_ *http.Request) *mcp.Server {
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.policy.state.Load()
	// Admission precedes reading the HTTP body. A slow body can outlive the
	// snapshot; never reuse an expired or disabled discovery catalog.
	if current == r.state && r.server != nil && current != nil &&
		r.policy.gate.Load().enabled && r.policy.now().Before(current.expires) {
		return r.server
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "nc-mcp", Title: "MCP Server", Version: appinfo.Version()}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}, Prompts: &mcp.PromptCapabilities{}},
	})
	server.AddReceivingMiddleware(r.logMethods)
	for _, item := range r.tools {
		def := item.definition
		if !r.policy.allowed(current, def.Name) {
			continue
		}
		openWorld := true
		server.AddTool(&mcp.Tool{
			Name: def.Name, Description: def.Description,
			InputSchema: def.InputSchema, OutputSchema: def.OutputSchema,
			Annotations: &mcp.ToolAnnotations{
				DestructiveHint: &def.Destructive, ReadOnlyHint: def.ReadOnly,
				IdempotentHint: def.Idempotent, OpenWorldHint: &openWorld,
			},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return r.call(ctx, item, req.Params.Arguments), nil
		})
	}
	for _, definition := range workflowPrompts() {
		available := true
		for _, name := range definition.tools {
			available = available && r.policy.allowed(current, name)
		}
		if !available {
			continue
		}
		server.AddPrompt(definition.prompt, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return r.prompt(ctx, definition, req.Params.Arguments)
		})
	}
	r.state, r.server = current, server
	return server
}

func (r *mcpRuntime) call(ctx context.Context, item compiledTool, raw json.RawMessage) (result *mcp.CallToolResult) {
	principal, ok := ctx.Value(principalKey{}).(identity.Principal)
	return r.callAs(ctx, item, raw, principal, func(ctx context.Context) error {
		if !ok || principal.Account == "" || principal.ClientID == "" {
			return nextcloud.Forbidden
		}
		return r.policy.require(ctx, item.definition.Name, principal.ClientID)
	})
}

// callAs shares the complete tool pipeline with the private integration runner.
// The production caller always supplies the OAuth client policy above.
func (r *mcpRuntime) callAs(ctx context.Context, item compiledTool, raw json.RawMessage, principal identity.Principal, authorize func(context.Context) error) (result *mcp.CallToolResult) {
	started := time.Now()
	def := item.definition
	code := nextcloud.Forbidden
	var status atomic.Int32
	allowed := principal.Account != ""
	if allowed {
		if err := authorize(ctx); err != nil {
			code = nextcloud.ErrorCode(err)
			allowed = false
		}
	}
	defer func() {
		level := slog.LevelInfo
		if code != "" {
			level = slog.LevelWarn
		}
		r.log.Log(ctx, level, "tool call", "tool", def.Name,
			"request_id", observability.RequestID(ctx), "allowed", allowed,
			"upstream_status", status.Load(), "duration_ms", time.Since(started).Milliseconds(), "code", string(code))
	}()
	if !allowed {
		return toolError(code)
	}
	code = nextcloud.Unavailable

	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	var arguments map[string]any
	if err := jsonv2.Unmarshal(raw, &arguments); err != nil || arguments == nil || item.input.Validate(arguments) != nil {
		code = nextcloud.InvalidArgument
		return toolError(code, "Arguments do not match the tool's input schema; check required fields, types and allowed values.")
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()

	// Bind AppAPI credentials only after domain validation. The verified subject
	// is the sole source of the downstream user context.
	var once sync.Once
	var upstream *nextcloud.Session
	var openErr error
	session := &nextcloud.Session{
		UserID:  principal.Account,
		BaseURL: r.base,
		Request: func(ctx context.Context, req nextcloud.Request) (nextcloud.Response, error) {
			if err := authorize(ctx); err != nil {
				return nextcloud.Response{}, err
			}
			once.Do(func() {
				upstream, openErr = r.load(ctx, principal)
			})
			if openErr != nil {
				return nextcloud.Response{}, openErr
			}
			resp, err := upstream.Request(ctx, req)
			status.Store(int32(resp.Status))
			return resp, err
		},
	}
	out, err := def.Handle(ctx, session, raw)
	if err != nil {
		code = nextcloud.ErrorCode(err)
		return toolError(code, nextcloud.ClientMessage(err))
	}
	data, err := json.Marshal(out)
	if err != nil {
		code = nextcloud.Unavailable
		return toolError(code)
	}
	if len(data) > maxToolOutput {
		code = nextcloud.SizeLimit
		return toolError(code)
	}
	var structured map[string]any
	if err := jsonv2.Unmarshal(data, &structured); err != nil ||
		structured == nil || item.output.Validate(structured) != nil {
		code = nextcloud.Unavailable
		return toolError(code)
	}
	code = ""
	return &mcp.CallToolResult{
		StructuredContent: json.RawMessage(data),
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
	}
}

func (r *mcpRuntime) logMethods(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (result mcp.Result, err error) {
		started := time.Now()
		defer func() {
			// SDK handlers run in their own goroutines, outside net/http's panic
			// recovery. Do not let a handler panic crash the process or print
			// sensitive data through a panic value/stack to the container log.
			panicked := recover() != nil
			if panicked {
				result = nil
				err = errors.New("internal_error")
			}
			failed := err != nil
			if out, ok := result.(*mcp.CallToolResult); ok && out != nil {
				failed = failed || out.IsError
			}
			level := slog.LevelInfo
			if failed {
				level = slog.LevelWarn
			}
			if panicked {
				level = slog.LevelError
			}
			// Method names are also untrusted input. Report only known protocol
			// operations; never serialize request parameters, results, or errors.
			switch method {
			case "initialize", "notifications/initialized", "ping", "tools/list", "tools/call", "prompts/list", "prompts/get":
			default:
				method = "other"
			}
			attrs := []any{"method", method, "failed", failed,
				"request_id", observability.RequestID(ctx), "duration_ms", time.Since(started).Milliseconds()}
			if panicked {
				attrs = append(attrs, "code", "handler_panic")
			}
			if out, ok := result.(*mcp.ListToolsResult); ok && out != nil {
				attrs = append(attrs, "listed_tools", len(out.Tools))
			}
			r.log.Log(ctx, level, "MCP request", attrs...)
		}()
		return next(ctx, method, req)
	}
}

func toolError(code nextcloud.Error, detail ...string) *mcp.CallToolResult {
	// Preserve the stable code as the prefix. Only explicitly safe domain
	// diagnostics or static fallback messages may reach the caller.
	message := ""
	if len(detail) > 0 {
		message = detail[0]
	}
	if message == "" {
		switch code {
		case nextcloud.InvalidArgument:
			message = "The supplied arguments are invalid for this operation. Check the tool schema and field constraints."
		case nextcloud.NotFound:
			message = "The requested resource was not found or is not accessible."
		case nextcloud.Forbidden:
			message = "This operation is not permitted for the current account or client."
		case nextcloud.Conflict:
			message = "The resource changed or conflicts with the requested operation. Read its current state before retrying."
		case nextcloud.RateLimited:
			message = "The request was rate limited. Try again later."
		case nextcloud.ReconnectRequired:
			message = "Reconnect the Nextcloud account before retrying."
		case nextcloud.Unsupported:
			message = "The resource or requested operation is not supported."
		case nextcloud.SizeLimit:
			message = "The request or result exceeds a supported size limit."
		default:
			message = "The operation could not be completed. Retry only after checking whether a write already took effect."
		}
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: code.Error() + ": " + message}},
	}
}
