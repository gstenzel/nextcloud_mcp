package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

func TestIntegrationRouteIsOptInAndAdminOnly(t *testing.T) {
	const secret = "fixture-secret-which-is-at-least-thirty-two-characters"
	const resource = "https://cloud.example/exapps/nc_mcp/mcp"
	var optedIn, admin atomic.Bool
	var calls atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch r.URL.Path {
		case "/ocs/v2.php/apps/app_api/api/v1/ex-app/config/get-values":
			var input struct {
				Keys []string `json:"configKeys"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || len(input.Keys) != 1 || input.Keys[0] != appapi.IntegrationTestsKey {
				t.Error("integration route must read only its own opt-in")
			}
			data = []any{}
			if optedIn.Load() {
				data = []map[string]string{{"configkey": appapi.IntegrationTestsKey, "configvalue": "1"}}
			}
		case "/ocs/v2.php/apps/app_api/ex-app/state":
			data = 1
		case "/ocs/v2.php/cloud/user":
			groups := []string{"users"}
			if admin.Load() {
				groups = append(groups, "admin")
			}
			data = map[string]any{"id": "test-admin", "groups": groups}
		default:
			calls.Add(1)
			t.Errorf("unexpected upstream operation: %s %s", r.Method, r.URL.Path)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ocs": map[string]any{"meta": map[string]any{"statuscode": 200, "status": "ok"}, "data": data}})
	}))
	defer backend.Close()
	service, err := New(t.Context(), Config{
		AppAPI:      appapi.Config{BaseURL: backend.URL, AppID: "nc_mcp", AppVersion: "0.2.0", AppSecret: secret},
		Identity:    identity.Config{Issuer: backend.URL, Audience: resource, MetadataURL: strings.TrimSuffix(resource, "/mcp") + "/oauth-protected-resource"},
		ResourceURL: resource,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, user, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/integration-tests.html", strings.NewReader(body))
		if user != "" {
			r.Header.Set("Ex-App-Id", "nc_mcp")
			r.Header.Set("Ex-App-Version", "0.2.0")
			r.Header.Set("Authorization-App-Api", base64.StdEncoding.EncodeToString([]byte(user+":"+secret)))
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		service.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request("GET", "test-admin", "", ""); w.Code != http.StatusNotFound {
		t.Fatal("enabled by default", w.Code)
	}
	optedIn.Store(true)
	if w := request("GET", "", "", ""); w.Code != http.StatusNotFound {
		t.Fatal("missing envelope accepted", w.Code)
	}
	if w := request("GET", "test-admin", "", ""); w.Code != http.StatusNotFound {
		t.Fatal("non-admin accepted", w.Code)
	}
	admin.Store(true)
	if w := request("GET", "test-admin", "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Run integration tests") {
		t.Fatal("admin route unavailable", w.Code)
	} else if w.Header().Get("Referrer-Policy") != "same-origin" || !strings.Contains(w.Body.String(), `<meta name="referrer" content="same-origin">`) {
		t.Fatal("integration page must preserve the same-origin form POST origin")
	}
	token := service.integration.token
	for _, origin := range []string{"", "null"} {
		if w := request("POST", "test-admin", origin, "token="+token); w.Code != http.StatusForbidden {
			t.Fatal("missing or opaque Origin accepted", w.Code)
		}
	}
	if w := request("POST", "test-admin", "https://other.example", "token="+token); w.Code != http.StatusForbidden {
		t.Fatal("cross-origin POST accepted", w.Code)
	}
	if w := request("POST", "test-admin", "https://cloud.example", "token=invalid"); w.Code != http.StatusForbidden {
		t.Fatal("invalid CSRF accepted", w.Code)
	}
	optedIn.Store(false)
	if w := request("POST", "test-admin", "https://cloud.example", "token="+token); w.Code != http.StatusNotFound {
		t.Fatal("disabled route accepted POST", w.Code)
	}
	if service.integration.running || calls.Load() != 0 {
		t.Fatal("test ran without authorization")
	}
}

func TestIntegrationTransportDoesNotGrantPublicAccess(t *testing.T) {
	ctx := t.Context()
	p, err := newPolicy(&fixturePolicy{enabled: true, clients: []string{"client"}, values: map[string]bool{}}, []tool.Definition{fixtureTool("test_hidden")})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	runtime, err := newMCP(p, func(_ context.Context, principal identity.Principal) (*nextcloud.Session, error) {
		if principal.Account != "test-admin" || principal.ClientID != "" {
			t.Error("integration identity not bound to administrator")
		}
		return &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
			calls.Add(1)
			return nextcloud.Response{Status: http.StatusOK}, nil
		}}, nil
	}, "https://cloud.example", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var allow atomic.Bool
	allow.Store(true)
	server := runtime.integrationServer("test-admin", func(context.Context) error {
		if !allow.Load() {
			return nextcloud.Forbidden
		}
		return nil
	})
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "test_hidden" {
		t.Fatal("disabled tool missing from private catalog", err)
	}
	params := &mcp.CallToolParams{Name: "test_hidden", Arguments: map[string]any{"id": 42}}
	out, err := cs.CallTool(ctx, params)
	if err != nil || out.IsError || calls.Load() != 1 {
		t.Fatal("private tool did not use production handler", err)
	}
	allow.Store(false)
	out, err = cs.CallTool(ctx, params)
	if err != nil || !out.IsError || calls.Load() != 1 {
		t.Fatal("private gate revocation did not stop tool", err)
	}
	if p.require(ctx, "test_hidden", "client") == nil {
		t.Fatal("private server granted public MCP access")
	}
}
