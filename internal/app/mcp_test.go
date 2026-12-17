package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"

	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/observability"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
	servertools "github.com/gstenzel/nextcloud_mcp/internal/tools/server"
)

type testInput struct {
	ID int `json:"id"`
}

type testOutput struct {
	ID int `json:"id"`
}

func fixtureTool(name string) tool.Definition {
	return tool.New(
		tool.Definition{Name: name, App: "Test", Description: "Read a fixture.", ReadOnly: true},
		func(ctx context.Context, session *nextcloud.Session, in testInput) (testOutput, error) {
			if in.ID == -2 {
				return testOutput{}, errors.New("private upstream error")
			}
			if in.ID <= 0 {
				return testOutput{}, nextcloud.WithMessage(nextcloud.InvalidArgument, "ID must be positive.")
			}
			_, err := session.Request(ctx, nextcloud.Request{})
			return testOutput(in), err
		},
	)
}

func TestMCPPolicyAndTypedCalls(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"test_allowed": true}}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("test_allowed"), fixtureTool("test_hidden")})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(ctx); err != nil {
		t.Fatal(err)
	}

	var upstream, credentials atomic.Int32
	runtime, err := newMCP(p, func(context.Context, identity.Principal) (*nextcloud.Session, error) {
		credentials.Add(1)
		return &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
			upstream.Add(1)
			return nextcloud.Response{Status: http.StatusOK}, nil
		}}, nil
	}, "https://cloud.example.test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	employee := identity.Principal{Issuer: "https://id.example.test", Subject: "employee", Account: "employee", ClientID: "test-client"}
	handler := runtime.handler()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: "https://mcp.example.test/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), principalKey{}, employee)))
			return w.Result(), nil
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	discovery, err := session.ListTools(ctx, nil)
	if err != nil || len(discovery.Tools) != 1 || discovery.Tools[0].Name != "test_allowed" {
		t.Fatalf("unexpected discovery: %v, %v", discovery, err)
	}

	for _, testCase := range []struct {
		name      string
		arguments map[string]any
	}{
		{name: "unknown_field", arguments: map[string]any{"id": 42, "extra": true}},
		{name: "missing_field", arguments: map[string]any{}},
		{name: "semantic_validation", arguments: map[string]any{"id": -1}},
		{name: "unknown_error", arguments: map[string]any{"id": -2}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			out, err := session.CallTool(ctx, &mcp.CallToolParams{
				Name: "test_allowed", Arguments: testCase.arguments,
			})
			if err != nil || !out.IsError {
				t.Fatalf("invalid call accepted: %v, %v", out, err)
			}
			if len(out.Content) != 1 {
				t.Fatalf("unexpected error content: %v", out.Content)
			}
			content, ok := out.Content[0].(*mcp.TextContent)
			if !ok {
				t.Fatalf("expected text error content: %v", out.Content)
			}
			switch testCase.name {
			case "semantic_validation":
				if content.Text != "invalid_argument: ID must be positive." {
					t.Fatalf("expected safe diagnostic, got %q", content.Text)
				}
			case "unknown_error":
				if !strings.HasPrefix(content.Text, "upstream_unavailable: ") || strings.Contains(content.Text, "private upstream error") {
					t.Fatalf("unsafe or missing error diagnostic: %q", content.Text)
				}
			}
		})
	}
	if credentials.Load() != 0 || upstream.Load() != 0 {
		t.Fatal("invalid input accessed credentials or the upstream")
	}
	out, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "test_allowed", Arguments: map[string]any{"id": 42},
	})
	if err != nil || out.IsError {
		t.Fatalf("valid tool call failed: %v, %v", out, err)
	}
	if credentials.Load() != 1 || upstream.Load() != 1 {
		t.Fatal("valid call did not reach the upstream exactly once")
	}

	source.set(map[string]bool{})
	p.state.Store(nil)
	p.mu.Lock()
	p.retryAfter = time.Time{}
	p.mu.Unlock()
	if err := p.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	newDiscovery, err := session.ListTools(ctx, nil)
	if err != nil || len(newDiscovery.Tools) != 0 {
		t.Fatalf("disabled tool in discovery: %v, %v", newDiscovery, err)
	}
	cached := runtime.call(context.WithValue(ctx, principalKey{}, employee), runtime.tools[0], json.RawMessage(`{"id":42}`))
	if !cached.IsError {
		t.Fatal("stale registration called a disabled tool")
	}
	for _, name := range []string{"test_allowed", "test_hidden"} {
		out, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: map[string]any{"id": 42}})
		if err == nil && !out.IsError {
			t.Fatalf("called disabled tool %q", name)
		}
	}
	if credentials.Load() != 1 || upstream.Load() != 1 {
		t.Fatal("denied tool accessed credentials or the upstream")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestMCPRejectsBatchEnvelopes(t *testing.T) {
	t.Parallel()
	calls := 0
	handler := singleMCPMessage(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls++
		body, err := io.ReadAll(req.Body)
		if err != nil || string(body) != `{"jsonrpc":"2.0","id":1,"method":"ping"}` {
			t.Fatalf("unexpected forwarded message %q, %v", body, err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	for _, version := range []string{"", "2025-03-26"} {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(" \r\n []"))
		r.Header.Set("MCP-Protocol-Version", version)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || calls != 0 {
			t.Fatalf("batch reached transport for protocol version %q", version)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	if w.Code != http.StatusAccepted || calls != 1 {
		t.Fatal("single MCP message was not forwarded")
	}
}

func TestCatalogCompilesWithoutPersistence(t *testing.T) {
	t.Parallel()
	defs := definitions()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{}}
	p, err := newPolicy(source, defs)
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) < 35 {
		t.Fatalf("incomplete catalog: %d", len(defs))
	}
	if _, err := newMCP(p, nil, "https://cloud.example.test", slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, def := range defs {
		if p.allowed(p.state.Load(), def.Name) {
			t.Fatalf("tool enabled by default: %s", def.Name)
		}
	}
}

func TestMCPCapabilitiesValidatesNativeNestedJSON(t *testing.T) {
	t.Parallel()
	defs := servertools.Definitions()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"nextcloud_capabilities": true}}
	p, err := newPolicy(source, defs)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := newMCP(p, func(context.Context, identity.Principal) (*nextcloud.Session, error) {
		return &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
			if req.Method != http.MethodGet || strings.Join(req.Segments, "/") != "ocs/v2.php/cloud/capabilities" {
				t.Fatal("incorrect capabilities route")
			}
			return nextcloud.Response{Status: 200, Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"version":{"string":"35.0.0"},"capabilities":{"core":{"webdav-root":"remote.php/webdav"},"files":{"bigfilechunking":true,"versions":["1.0"],"limit":100,"optional":null}}}}}`)}, nil
		}}, nil
	}, "https://cloud.example.test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), principalKey{}, identity.Principal{Account: "user", ClientID: "test-client"})
	result := runtime.call(ctx, runtime.tools[0], json.RawMessage(`{}`))
	if result.IsError {
		t.Fatalf("native capability groups failed runtime/schema validation: %+v", result)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Version      string                    `json:"server_version"`
		Capabilities map[string]map[string]any `json:"capabilities"`
	}
	if json.Unmarshal(data, &out) != nil || out.Version != "35.0.0" || out.Capabilities["files"]["bigfilechunking"] != true || out.Capabilities["core"]["webdav-root"] != "remote.php/webdav" {
		t.Fatalf("capabilities content not preserved: %s", data)
	}
}

func TestMCPRevocationStopsFurtherUpstreamRequests(t *testing.T) {
	t.Parallel()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"read_twice": true}}
	def := tool.New(tool.Definition{Name: "read_twice", App: "test", ReadOnly: true},
		func(ctx context.Context, session *nextcloud.Session, in testInput) (testOutput, error) {
			for range 2 {
				if _, err := session.Request(ctx, nextcloud.Request{}); err != nil {
					return testOutput{}, err
				}
			}
			return testOutput(in), nil
		})
	p, err := newPolicy(source, []tool.Definition{def})
	if err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	p.now = func() time.Time { return time.Unix(0, clock.Load()) }
	var calls atomic.Int32
	runtime, err := newMCP(p, func(context.Context, identity.Principal) (*nextcloud.Session, error) {
		return &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
			calls.Add(1)
			source.mu.Lock()
			source.clients = nil
			source.mu.Unlock()
			clock.Add(int64(policyTTL) + 1)
			return nextcloud.Response{Status: http.StatusOK}, nil
		}}, nil
	}, "https://cloud.example.test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{Account: "employee", ClientID: "test-client"}
	ctx := context.WithValue(t.Context(), principalKey{}, principal)
	out := runtime.call(ctx, runtime.tools[0], json.RawMessage(`{"id":42}`))
	if !out.IsError || calls.Load() != 1 {
		t.Fatalf("client removal failed to stop subsequent upstream operation: out=%v calls=%d", out, calls.Load())
	}
}

func TestMCPLogsCorrelateWithoutProtocolContent(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	runtime := &mcpRuntime{log: logger}
	secret := "private-message-and-token-value"
	w := httptest.NewRecorder()
	handler := observability.HTTP(logger, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The SDK may return errors containing a client's parameters; these must
		// not reach operational logs, including for an unknown method name.
		method := runtime.logMethods(func(context.Context, string, mcp.Request) (mcp.Result, error) {
			return nil, errors.New(secret)
		})
		_, _ = method(req.Context(), secret, nil)
		method = runtime.logMethods(func(context.Context, string, mcp.Request) (mcp.Result, error) {
			return &mcp.ListToolsResult{Tools: []*mcp.Tool{{Name: secret}}}, nil
		})
		_, _ = method(req.Context(), "tools/list", nil)
		w.WriteHeader(http.StatusNoContent)
	}))
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(secret)))
	if strings.Contains(logs.String(), secret) {
		t.Fatal("protocol content leaked into logs")
	}
	id := w.Header().Get("X-Request-ID")
	if id == "" {
		t.Fatal("missing request ID")
	}
	decoder := json.NewDecoder(&logs)
	for i := 0; i < 3; i++ {
		var entry map[string]any
		if err := decoder.Decode(&entry); err != nil {
			t.Fatal(err)
		}
		if entry["request_id"] != id {
			t.Fatal("MCP and HTTP logs do not share their request ID")
		}
		if i == 0 && (entry["method"] != "other" || entry["level"] != "WARN" || entry["failed"] != true) {
			t.Fatalf("unsafe or uninformative error log: %v", entry)
		}
		if i == 1 && (entry["method"] != "tools/list" || entry["listed_tools"] != float64(1)) {
			t.Fatalf("missing discovery log: %v", entry)
		}
	}
}

func TestMCPHandlerPanicIsContainedAndRedacted(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	runtime := &mcpRuntime{log: slog.New(slog.NewJSONHandler(&logs, nil))}
	marker := "private-panic-with-access-token"
	handler := runtime.logMethods(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		panic(marker)
	})
	out, err := handler(t.Context(), "tools/call", nil)
	if out != nil || err == nil || err.Error() != "internal_error" {
		t.Fatalf("unsafe panic result: %v, %v", out, err)
	}
	if strings.Contains(logs.String(), marker) {
		t.Fatal("panic value leaked into logs")
	}
	var entry map[string]any
	if err := json.Unmarshal(logs.Bytes(), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["level"] != "ERROR" || entry["code"] != "handler_panic" || entry["failed"] != true {
		t.Fatalf("missing panic diagnostic: %v", entry)
	}
}

func TestMCPDiscoveryDoesNotReuseExpiredSnapshot(t *testing.T) {
	t.Parallel()
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: map[string]bool{"read": true}}
	p, err := newPolicy(source, []tool.Definition{fixtureTool("read")})
	if err != nil {
		t.Fatal(err)
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	p.now = func() time.Time { return time.Unix(0, clock.Load()) }
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	runtime, err := newMCP(p, nil, "https://cloud.example.test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	handler := runtime.handler()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "https://mcp.example.test/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			return w.Result(), nil
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 1 {
		t.Fatalf("initial catalog missing: %v, %v", listed, err)
	}
	// Model the delay between HTTP admission and finishing its request body.
	clock.Add(int64(policyTTL) + 1)
	listed, err = session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 0 {
		t.Fatalf("expired catalog exposed: %v, %v", listed, err)
	}
}

func TestAdminCanDiscoverEveryRegisteredTool(t *testing.T) {
	t.Parallel()
	defs := definitions()
	if len(defs) != 88 {
		t.Fatalf("unexpected catalog count: %d", len(defs))
	}
	values := map[string]bool{"unknown_tool": true}
	for _, def := range defs {
		values[def.Name] = true
	}
	source := &fixturePolicy{enabled: true, clients: []string{"test-client"}, values: values}
	p, err := newPolicy(source, defs)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	runtime, err := newMCP(p, nil, "https://cloud.example.test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	handler := runtime.handler()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: "https://mcp.example.test/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			return w.Result(), nil
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	// Paginate the actual MCP tools/list response, rather than counting only
	// policy entries or constructing a synthetic discovery result.
	seen := map[string]bool{}
	for item, err := range session.Tools(t.Context(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if seen[item.Name] {
			t.Fatalf("duplicate tool: %s", item.Name)
		}
		seen[item.Name] = true
	}
	if len(seen) != len(defs) {
		t.Fatalf("listed %d of %d tools", len(seen), len(defs))
	}
	if got := session.InitializeResult().ServerInfo.Version; got != appinfo.Version() {
		t.Fatalf("MCP advertises %s, built version is %s", got, appinfo.Version())
	}
	for _, def := range defs {
		if !seen[def.Name] {
			t.Fatalf("not discoverable even with administrator grant: %s", def.Name)
		}
		if err := p.require(t.Context(), def.Name, "test-client"); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.require(t.Context(), "unknown_tool", "test-client"); err == nil {
		t.Fatal("unknown tool authorized")
	}
}
