package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCallbackBindsStateHostAndSingleUse(t *testing.T) {
	redirect, _ := url.Parse("http://127.0.0.1:8765/callback")
	result := make(chan callbackResult, 1)
	h := callbackHandler(redirect, "good-state", result)
	for _, target := range []string{
		"http://127.0.0.1:8765/callback?state=bad&code=secret",
		"http://127.0.0.1:8765/callback?state=good-state&state=good-state&code=secret",
		"http://attacker.invalid:8765/callback?state=good-state&code=secret",
	} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, target, nil))
		if r.Code != http.StatusBadRequest || len(result) != 0 || strings.Contains(r.Body.String(), "secret") {
			t.Fatalf("bad callback: status=%d consumed=%d", r.Code, len(result))
		}
	}
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/callback?state=good-state&code=secret", nil))
	if r.Code != http.StatusSeeOther || r.Header().Get("Location") != "/done" || len(result) != 1 || (<-result).code != "secret" {
		t.Fatal("valid callback was not accepted")
	}
	r = httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/callback?state=good-state&code=secret", nil))
	if r.Code != http.StatusConflict || len(result) != 0 {
		t.Fatal("callback replay accepted")
	}
}

func TestPKCES256AndResource(t *testing.T) {
	// RFC 7636 Appendix B test vector: do not mirror the hashing implementation.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	c := config{clientID: "test-client", resource: "https://cloud.example/mcp", redirect: "http://127.0.0.1:8765/callback", scopes: []string{"openid", "offline_access"}}
	u, err := url.Parse(authorizationURL(c, discovery{Auth: "https://cloud.example/authorize"}, "state", verifier))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge") != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" || q.Get("code_challenge_method") != "S256" || q.Get("resource") != c.resource || q.Get("state") != "state" || q.Get("redirect_uri") != c.redirect {
		t.Fatal("incorrect authorization parameters")
	}
	if strings.Contains(u.String(), verifier) {
		t.Fatal("PKCE verifier exposed in authorization URL")
	}
}

func TestDiscoveryRejectsMetadataEscapeBeforeFetch(t *testing.T) {
	var requests atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(http.StatusOK) }))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+other.URL+`/metadata"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	c := config{resource: server.URL + "/mcp", issuer: server.URL, discovery: server.URL + "/discovery"}
	if _, err := discover(context.Background(), newClient(), c, io.Discard); err == nil || requests.Load() != 0 {
		t.Fatalf("metadata escape accepted or fetched: calls=%d", requests.Load())
	}
}

func TestDiscoveryAndReadProbeOutputDoesNotExposeContent(t *testing.T) {
	var server *httptest.Server
	var calls []string
	const privateContent = "private-file-name-and-mail-address"
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{"resource": server.URL + "/mcp", "authorization_servers": []string{server.URL}})
		case "/discovery":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": server.URL, "authorization_endpoint": server.URL + "/authorize", "token_endpoint": server.URL + "/token", "jwks_uri": server.URL + "/keys", "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none", "client_secret_post"}})
		case "/mcp":
			if r.Header.Get("Authorization") != "Bearer access-secret" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/metadata"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var envelope struct {
				Method string `json:"method"`
				ID     int    `json:"id"`
				Params struct {
					Name string `json:"name"`
				} `json:"params"`
			}
			if json.NewDecoder(r.Body).Decode(&envelope) != nil {
				t.Error("invalid request")
				return
			}
			var result any
			switch envelope.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-11-25"}
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				result = map[string]any{"tools": []map[string]string{{"name": "files_list"}, {"name": "mail_list_accounts"}, {"name": "files_delete"}}}
			case "tools/call":
				calls = append(calls, envelope.Params.Name)
				result = map[string]any{"structuredContent": map[string]any{"items": []map[string]string{{"name": privateContent}}}}
			default:
				t.Error("unexpected MCP method")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": envelope.ID, "result": result})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c := config{resource: server.URL + "/mcp", issuer: server.URL, discovery: server.URL + "/discovery"}
	var out bytes.Buffer
	if _, err := discover(context.Background(), newClient(), c, &out); err != nil {
		t.Fatal(err)
	}
	if err := probeMCP(context.Background(), newClient(), c, tokens{Access: "access-secret", ID: "id-secret"}, &out); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "files_list" || calls[1] != "mail_list_accounts" {
		t.Fatalf("unexpected calls: %v", calls)
	}
	for _, secret := range []string{privateContent, "access-secret", "id-secret"} {
		if strings.Contains(out.String(), secret) {
			t.Fatal("sensitive value appeared in output")
		}
	}
	if !strings.Contains(out.String(), "ID-token rejection          PASS") || !strings.Contains(out.String(), "SKIP") {
		t.Fatal("missing diagnostic status")
	}
}

func TestExchangeDoesNotFollowCredentialRedirect(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { leaked.Add(1); w.WriteHeader(http.StatusOK) }))
	defer other.Close()
	var validForm bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		validForm = r.Form.Get("client_id") == "client" && r.Form.Get("client_secret") == "secret" && r.Form.Get("code_verifier") == "verifier"
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	_, err := exchange(context.Background(), newClient(), config{clientID: "client", clientSecret: "secret"}, discovery{Token: server.URL, Methods: []string{"client_secret_post"}}, url.Values{"grant_type": {"authorization_code"}, "code": {"code-secret"}, "code_verifier": {"verifier"}})
	if err == nil || !validForm || leaked.Load() != 0 || strings.Contains(err.Error(), "code-secret") || strings.Contains(err.Error(), "verifier") {
		t.Fatal("unsafe token exchange")
	}
}

func TestURLTrustAndLimits(t *testing.T) {
	for _, value := range []string{"http://cloud.example/mcp", "https://user:secret@cloud.example/mcp", "https://cloud.example/mcp?token=secret", "https://cloud.example/mcp#fragment", "file:///etc/passwd"} {
		if _, err := trustedURL(value); err == nil {
			t.Fatalf("unsafe URL accepted: %s", value)
		}
	}
	for _, value := range []string{"http://0.0.0.0:8765/callback", "http://localhost:8765/callback", "https://127.0.0.1:8765/callback", "http://127.0.0.1:0/callback"} {
		if _, err := callbackURL(value); err == nil {
			t.Fatalf("unsafe callback accepted: %s", value)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, strings.Repeat("x", maxBody+1)) }))
	defer server.Close()
	if _, err := request(context.Background(), newClient(), http.MethodGet, server.URL, "", "", "", nil); err == nil {
		t.Fatal("oversized response accepted")
	}
}

func TestRateLimitedReadDiagnosticRetriesWithoutChangingRequest(t *testing.T) {
	var calls atomic.Int32
	var firstBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			firstBody = string(body)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if string(body) != firstBody || r.Header.Get("Authorization") != "Bearer access" {
			t.Error("retried request changed")
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"items":[]}}}`)
	}))
	defer server.Close()
	_, err := rpc(context.Background(), newClient(), config{resource: server.URL}, "access", "2025-11-25", "tools/call", 1, map[string]any{"name": "files_list", "arguments": map[string]any{"limit": 1}})
	if err != nil || calls.Load() != 2 {
		t.Fatalf("read probe did not recover from rate limit: calls=%d err=%v", calls.Load(), err)
	}
}

func TestRateLimitRetryBoundAndOAuthNeverRetried(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	c := config{resource: server.URL, clientID: "client"}
	_, err := rpc(context.Background(), newClient(), c, "access", "", "tools/list", 1, map[string]any{})
	if err == nil || calls.Load() != 4 {
		t.Fatalf("retry bound not enforced: calls=%d err=%v", calls.Load(), err)
	}
	for _, grant := range []string{"authorization_code", "refresh_token"} {
		calls.Store(0)
		_, err := exchange(context.Background(), newClient(), c, discovery{Token: server.URL}, url.Values{"grant_type": {grant}})
		if err == nil || calls.Load() != 1 {
			t.Fatalf("OAuth %s retried: calls=%d", grant, calls.Load())
		}
	}
	calls.Store(0)
	_, err = rpc(context.Background(), newClient(), c, "access", "", "tools/call", 1, map[string]any{"name": "files_delete", "arguments": map[string]any{}})
	if err == nil || calls.Load() != 1 {
		t.Fatal("non-read diagnostic retried")
	}
}

func TestRetryAfterBoundsAndCancellation(t *testing.T) {
	for _, value := range []string{"6", "-1", "invalid", "999999999999999999999999", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)} {
		if _, ok := retryDelay(value); ok {
			t.Fatalf("unsafe Retry-After accepted: %s", value)
		}
	}
	if delay, ok := retryDelay("0"); !ok || delay != 500*time.Millisecond {
		t.Fatal("zero Retry-After needs bounded pacing")
	}
	if delay, ok := retryDelay("5"); !ok || delay != 5*time.Second {
		t.Fatal("valid Retry-After rejected")
	}
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		cancel()
	}))
	defer server.Close()
	_, err := rpc(ctx, newClient(), config{resource: server.URL}, "access", "", "tools/list", 1, map[string]any{})
	if err == nil || calls.Load() != 1 {
		t.Fatal("canceled retry sent another request")
	}
}

func TestDiscoveryOnlyNeedsNoOAuthClient(t *testing.T) {
	t.Setenv("NCMCP_RESOURCE_URL", "https://cloud.example/mcp")
	t.Setenv("NCMCP_OIDC_ISSUER", "https://cloud.example")
	t.Setenv("NCMCP_OIDC_DISCOVERY_URL", "https://cloud.example/discovery")
	t.Setenv("NCMCP_TEST_METADATA_URL", "")
	t.Setenv("NCMCP_TEST_CLIENT_ID", "")
	t.Setenv("NCMCP_TEST_CLIENT_SECRET", "")
	t.Setenv("NCMCP_TEST_REDIRECT_URI", "")
	if _, err := loadConfig(true); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(false); err == nil {
		t.Fatal("interactive OAuth accepted missing client ID")
	}
}
