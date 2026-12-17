package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

func TestPromptsArePassiveAndRequireCurrentToolGrants(t *testing.T) {
	t.Parallel()
	definition := workflowPrompts()[1]
	values := map[string]bool{}
	var defs []tool.Definition
	for _, name := range definition.tools {
		values[name] = true
		defs = append(defs, fixtureTool(name))
	}
	source := &fixturePolicy{enabled: true, clients: []string{"client"}, values: values}
	p, err := newPolicy(source, defs)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	runtime, err := newMCP(p, func(context.Context, identity.Principal) (*nextcloud.Session, error) {
		t.Fatal("prompt loaded credentials")
		return nil, nil
	}, "https://cloud.example.test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{Account: "user", ClientID: "client"}
	ctx := context.WithValue(t.Context(), principalKey{}, principal)
	result, err := runtime.prompt(ctx, definition, map[string]string{"message_id": "12", "instructions": "Reply that Tuesday works."})
	if err != nil || len(result.Messages) != 1 {
		t.Fatalf("prompt: %+v %v", result, err)
	}
	content, ok := result.Messages[0].Content.(*mcp.TextContent)
	if !ok || !strings.Contains(content.Text, "mail_reply_draft") || !strings.Contains(content.Text, "Tuesday works.") {
		t.Fatal("incorrect template")
	}
	if _, err := runtime.prompt(ctx, definition, map[string]string{"message_id": "12", "instructions": "Reply", "extra": "ignored?"}); !errors.Is(err, nextcloud.InvalidArgument) {
		t.Fatal("accepted unknown prompt argument")
	}
	source.set(map[string]bool{definition.tools[0]: true})
	p.state.Store(nil)
	p.mu.Lock()
	p.retryAfter = time.Time{}
	p.mu.Unlock()
	if _, err := runtime.prompt(ctx, definition, map[string]string{"message_id": "12", "instructions": "Reply"}); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("cached prompt bypassed tool revocation: %v", err)
	}
}

func TestPromptDiscoveryRequiresAllReferencedTools(t *testing.T) {
	t.Parallel()
	definition := workflowPrompts()[1]
	values := map[string]bool{}
	var defs []tool.Definition
	for _, name := range definition.tools {
		values[name] = true
		defs = append(defs, fixtureTool(name))
	}
	source := &fixturePolicy{enabled: true, clients: []string{"client"}, values: values}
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
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: "https://mcp.example.test/mcp", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), principalKey{}, identity.Principal{Account: "user", ClientID: "client"})))
		return w.Result(), nil
	})}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListPrompts(t.Context(), nil)
	if err != nil || len(listed.Prompts) != 1 || listed.Prompts[0].Name != "reply_draft" {
		t.Fatalf("list: %+v %v", listed, err)
	}
	source.set(map[string]bool{definition.tools[0]: true})
	p.state.Store(nil)
	p.mu.Lock()
	p.retryAfter = time.Time{}
	p.mu.Unlock()
	if err := p.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	listed, err = session.ListPrompts(t.Context(), nil)
	if err != nil || len(listed.Prompts) != 0 {
		t.Fatalf("revoked prompt listed: %+v %v", listed, err)
	}
}
