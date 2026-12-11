package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/observability"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestExAppAuthenticatedHTTPFlow(t *testing.T) {
	t.Parallel()
	const secret = "fixture-secret-which-is-at-least-thirty-two-characters"
	const resource = "https://cloud.example/nc/index.php/apps/app_api/proxy/nc_mcp/mcp"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var backend *httptest.Server
	var calls, registrations atomic.Int32
	var granted atomic.Bool
	var clientGranted atomic.Bool
	granted.Store(true)
	ocs := func(w http.ResponseWriter, data any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ocs": map[string]any{"meta": map[string]any{"statuscode": 200, "status": "ok"}, "data": data}})
	}
	backend = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/nc/index.php/apps/oidc/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": backend.URL + "/nc", "jwks_uri": backend.URL + "/nc/jwks"})
			return
		case "/nc/jwks":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "fixture", Algorithm: "RS256", Use: "sig"}}})
			return
		}
		credential, e := base64.StdEncoding.DecodeString(r.Header.Get("Authorization-App-Api"))
		if e != nil || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("invalid or leaked downstream credential")
		}
		want := ":" + secret
		if r.URL.Path == "/nc/ocs/v2.php/cloud/user" {
			want = "alice:" + secret
		}
		if string(credential) != want {
			t.Errorf("wrong downstream identity: got %q prefix", strings.SplitN(string(credential), ":", 2)[0])
		}
		switch r.URL.Path {
		case "/nc/ocs/v2.php/apps/app_api/ex-app/state":
			ocs(w, 1)
		case "/nc/ocs/v2.php/apps/app_api/api/v1/ex-app/config/get-values":
			policy, _ := json.Marshal(map[string]bool{"probe": granted.Load()})
			clients := ""
			if clientGranted.Load() {
				clients = "test-client"
			}
			ocs(w, []map[string]string{{"configkey": "tool_status", "configvalue": string(policy)}, {"configkey": "oidc_client_ids", "configvalue": clients}})
		case "/nc/ocs/v2.php/apps/app_api/api/v1/ui/settings":
			registrations.Add(1)
			ocs(w, []any{})
		case "/nc/ocs/v2.php/cloud/user":
			calls.Add(1)
			ocs(w, map[string]string{"id": "alice"})
		default:
			t.Errorf("unexpected upstream route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer backend.Close()
	cfg := Config{AppAPI: appapi.Config{BaseURL: backend.URL + "/nc", AppID: "nc_mcp", AppVersion: "0.2.0", AppSecret: secret},
		Identity: identity.Config{Issuer: backend.URL + "/nc", Audience: resource, MetadataURL: strings.TrimSuffix(resource, "/mcp") + "/oauth-protected-resource"}, ResourceURL: resource}
	s, err := New(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the real transport/auth/policy/Nextcloud HTTP client together,
	// using a small typed tool rather than production data or a real account.
	def := tool.New(tool.Definition{Name: "probe", App: "fixture", ReadOnly: true}, func(ctx context.Context, nc *nextcloud.Session, in testInput) (testOutput, error) {
		_, e := nc.Request(ctx, nextcloud.Request{Method: "GET", Segments: []string{"ocs", "v2.php", "cloud", "user"}, Expected: []int{200}})
		return testOutput(in), e
	})
	s.policy, err = newPolicy(s.appapi, []tool.Definition{def})
	if err != nil {
		t.Fatal(err)
	}
	s.runtime, err = newMCP(s.policy, func(_ context.Context, p identity.Principal) (*nextcloud.Session, error) {
		return s.appapi.Session(p.Account), nil
	}, s.appapi.BaseURL(), s.log)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, new(jose.SignerOptions).WithType("at+jwt").WithHeader("kid", "fixture"))
	if err != nil {
		t.Fatal(err)
	}
	claims, _ := json.Marshal(map[string]any{"iss": cfg.Identity.Issuer, "sub": "alice", "aud": resource, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "client_id": "test-client", "jti": "fixture-token", "scope": "openid"})
	signed, err := signer.Sign(claims)
	if err != nil {
		t.Fatal(err)
	}
	token, err := signed.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	envelope := func(r *http.Request) {
		r.Header.Set("Ex-App-Id", "nc_mcp")
		r.Header.Set("Ex-App-Version", "0.2.0")
		r.Header.Set("Authorization-App-Api", base64.StdEncoding.EncodeToString([]byte("mallory:"+secret)))
	}
	handler := observability.HTTP(s.log, s.Handler())
	for _, path := range []string{"/mcp", "/mcp/"} {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("direct request without envelope: %d", w.Code)
		}
		r = httptest.NewRequest("POST", path, nil)
		envelope(r)
		w = httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), cfg.Identity.MetadataURL) {
			t.Fatalf("missing JWT challenge: %d", w.Code)
		}
	}
	// An untrusted URL/Host cannot alter the publicly advertised resource.
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "http://spoof.invalid/oauth-protected-resource", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), resource) || strings.Contains(w.Body.String(), "spoof.invalid") {
		t.Fatal("metadata trusted incoming Host")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/init", nil))
	if w.Code != 404 {
		t.Fatal("optional init should be absent")
	}
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("PUT", "/enabled?enabled=0", nil))
	if w.Code != 401 {
		t.Fatal("unauthenticated lifecycle")
	}
	lifecycle := func(value string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PUT", "/enabled?enabled="+value, nil)
		envelope(r)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := lifecycle("1"); w.Code != 200 || !strings.Contains(w.Body.String(), `"error":""`) {
		t.Fatalf("enable: %d %s", w.Code, w.Body.String())
	}
	// An unconfigured installation must still register its admin settings, but
	// the correctly signed token may not access MCP until an admin allows it.
	r := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	envelope(r)
	r.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || calls.Load() != 0 {
		t.Fatalf("unconfigured client accepted: status=%d, upstream=%d", w.Code, calls.Load())
	}
	refreshPolicy := func() {
		s.policy.mu.Lock()
		s.policy.retryAfter = time.Time{}
		s.policy.state.Store(nil)
		s.policy.mu.Unlock()
	}
	clientGranted.Store(true)
	refreshPolicy()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: "https://cloud.example/mcp/", DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		envelope(r)
		r.Header.Set("Authorization", "Basic transport-auth")
		r.Header.Set("X-Original-Authorization", "Bearer "+token)
		r.Header.Set("Cookie", "never-forward=this")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Result(), nil
	})}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 1 {
		t.Fatalf("list: %v %v", listed, err)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"id": 42}})
	if err != nil || result.IsError || calls.Load() != 1 {
		t.Fatalf("call: %v %v, upstream=%d", result, err, calls.Load())
	}
	// Revoke the client while its access token and SDK connection remain valid.
	clientGranted.Store(false)
	refreshPolicy()
	if _, err := session.ListTools(t.Context(), nil); err == nil {
		t.Fatal("revoked client still listed tools")
	}
	result, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"id": 42}})
	if err == nil && !result.IsError {
		t.Fatal("revoked client called a cached tool")
	}
	if calls.Load() != 1 {
		t.Fatal("revoked client reached the user API")
	}
	clientGranted.Store(true)
	refreshPolicy()
	if listed, err := session.ListTools(t.Context(), nil); err != nil || len(listed.Tools) != 1 {
		t.Fatalf("restored client requires process restart/reconnect: %v, %v", listed, err)
	}
	granted.Store(false)
	refreshPolicy()
	listed, err = session.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 0 {
		t.Fatal("disabled tool still listed")
	}
	result, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe", Arguments: map[string]any{"id": 42}})
	if err == nil && !result.IsError {
		t.Fatal("cached call accepted disabled tool")
	}
	if calls.Load() != 1 {
		t.Fatal("denied call reached user API")
	}
	if w := lifecycle("0"); w.Code != 200 {
		t.Fatal("disable failed")
	}
	if registrations.Load() != 2 {
		t.Fatalf("settings registration/removal: %d", registrations.Load())
	}
	if err := s.policy.require(t.Context(), "probe", "test-client"); err == nil {
		t.Fatal("disabled app accepted tool")
	}
}

func TestExampleAndUnsafeConfig(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../config.example.env")
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			values[k] = v
		}
	}
	get := func(key string) string { return values[key] }
	cfg, err := LoadConfig(get)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Identity.Audience != cfg.ResourceURL || cfg.ListenAddr != "0.0.0.0:8080" {
		t.Fatal("incorrect derived config")
	}
	for _, change := range []struct{ k, v string }{{"NCMCP_RESOURCE_URL", "https://cloud.example/mcp/"}, {"NCMCP_RESOURCE_URL", "http://remote.example/mcp"}, {"APP_PORT", "0"}, {"APP_HOST", "unsafe:8080"}, {"APP_SECRET", ""}} {
		old := values[change.k]
		values[change.k] = change.v
		if _, err := LoadConfig(get); err == nil {
			t.Errorf("accepted %s", change.k)
		}
		values[change.k] = old
	}
}
