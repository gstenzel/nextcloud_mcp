package identity

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

type providerFixture struct {
	server         *httptest.Server
	key            *rsa.PrivateKey
	keySet         atomic.Pointer[jose.JSONWebKeySet]
	keyCalls       atomic.Int64
	failKeys       atomic.Bool
	failDiscovery  atomic.Bool
	discoveryCalls atomic.Int64
	leaked         atomic.Bool
	clock          atomic.Int64
	config         Config
}

func newProviderFixture(t *testing.T) (*Service, *providerFixture) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &providerFixture{key: key}
	f.clock.Store(time.Now().Truncate(time.Second).Unix())
	f.keySet.Store(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: &key.PublicKey, KeyID: "current", Algorithm: "RS256", Use: "sig",
	}}})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /nc/index.php/apps/oidc/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		f.discoveryCalls.Add(1)
		if f.failDiscovery.Load() {
			http.Error(w, "provider not installed; private upstream detail", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": f.server.URL + "/nc", "jwks_uri": f.server.URL + "/nc/index.php/apps/oidc/jwks",
			"authorization_endpoint": f.server.URL + "/nc/index.php/apps/oidc/authorize",
			"token_endpoint":         f.server.URL + "/nc/index.php/apps/oidc/token",
		})
	})
	mux.HandleFunc("GET /nc/index.php/apps/oidc/jwks", func(w http.ResponseWriter, _ *http.Request) {
		f.keyCalls.Add(1)
		if f.failKeys.Load() {
			http.Error(w, "upstream secret must never escape", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(f.keySet.Load())
	})
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			f.leaked.Store(true)
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.server.Close)
	f.config = Config{
		Issuer:         f.server.URL + "/nc",
		Audience:       "https://cloud.example/nc/index.php/apps/app_api/proxy/nc_mcp/mcp",
		MetadataURL:    "https://cloud.example/nc/index.php/apps/app_api/proxy/nc_mcp/oauth-protected-resource",
		RequiredScopes: []string{"openid", "files"},
	}
	s, err := New(t.Context(), f.config, f.server.Client())
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Unix(f.clock.Load(), 0) }
	return s, f
}

func (f *providerFixture) claims() map[string]any {
	now := f.clock.Load()
	return map[string]any{
		"iss": f.config.Issuer, "sub": "employee", "aud": f.config.Audience,
		"exp": now + 3600, "iat": now, "client_id": "test-client", "azp": "test-client",
		"scope": "openid files", "jti": "access-token-id",
	}
}

func signClaims(t *testing.T, key *rsa.PrivateKey, kid, typ string, claims any) string {
	t.Helper()
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return signBody(t, key, kid, typ, body)
}

func signBody(t *testing.T, key *rsa.PrivateKey, kid, typ string, body []byte) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		new(jose.SignerOptions).WithType(jose.ContentType(typ)).WithHeader("kid", kid))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signer.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := signed.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func bearerRequest(raw string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	return r
}

func TestNextcloudAccessTokenClaims(t *testing.T) {
	t.Parallel()
	s, f := newProviderFixture(t)
	now := f.clock.Load()
	for _, test := range []struct {
		name, claim string
		value       any
		status      int
	}{
		{name: "valid", status: http.StatusOK},
		{name: "internal space in NC UID", claim: "sub", value: "John Smith", status: http.StatusOK},
		{name: "leading space in NC UID", claim: "sub", value: " employee", status: http.StatusUnauthorized},
		{name: "trailing space in NC UID", claim: "sub", value: "employee ", status: http.StatusUnauthorized},
		{name: "control in NC UID", claim: "sub", value: "John\tSmith", status: http.StatusUnauthorized},
		{name: "single array audience", claim: "aud", value: []string{f.config.Audience}, status: http.StatusOK},
		{name: "issuer mismatch", claim: "iss", value: f.config.Issuer + "/", status: http.StatusUnauthorized},
		{name: "other audience", claim: "aud", value: "https://other.invalid/mcp", status: http.StatusUnauthorized},
		{name: "client ID audience fallback", claim: "aud", value: "test-client", status: http.StatusUnauthorized},
		{name: "multiple audiences", claim: "aud", value: []string{f.config.Audience, "elsewhere"}, status: http.StatusUnauthorized},
		{name: "expired", claim: "exp", value: now, status: http.StatusUnauthorized},
		{name: "missing expiry", claim: "exp", status: http.StatusUnauthorized},
		{name: "missing issue time", claim: "iat", status: http.StatusUnauthorized},
		{name: "future issue time", claim: "iat", value: now + 60, status: http.StatusUnauthorized},
		{name: "unbounded lifetime", claim: "exp", value: now + 25*3600, status: http.StatusUnauthorized},
		{name: "future not before", claim: "nbf", value: now + 60, status: http.StatusUnauthorized},
		{name: "client conflicts with azp", claim: "client_id", value: "unregistered", status: http.StatusUnauthorized},
		{name: "missing client", claim: "client_id", status: http.StatusUnauthorized},
		{name: "empty client", claim: "client_id", value: "", status: http.StatusUnauthorized},
		{name: "client with whitespace", claim: "client_id", value: "bad client", status: http.StatusUnauthorized},
		{name: "client with control", claim: "client_id", value: "bad\x00client", status: http.StatusUnauthorized},
		{name: "client too long", claim: "client_id", value: strings.Repeat("a", 513), status: http.StatusUnauthorized},
		{name: "conflicting azp", claim: "azp", value: "other", status: http.StatusUnauthorized},
		{name: "missing jti", claim: "jti", status: http.StatusUnauthorized},
		{name: "missing scope", claim: "scope", status: http.StatusUnauthorized},
		{name: "wrong scope", claim: "scope", value: "openid", status: http.StatusForbidden},
		{name: "wrong scope type", claim: "scope", value: []string{"openid", "files"}, status: http.StatusUnauthorized},
		{name: "scope substring", claim: "scope", value: "openid files_extra", status: http.StatusForbidden},
		{name: "sender constrained", claim: "cnf", value: map[string]string{"jkt": "key"}, status: http.StatusUnauthorized},
		{name: "delegated", claim: "act", value: map[string]string{"sub": "actor"}, status: http.StatusUnauthorized},
		{name: "missing subject", claim: "sub", status: http.StatusUnauthorized},
		{name: "AppAPI delimiter", claim: "sub", value: "employee:secret", status: http.StatusUnauthorized},
		{name: "path segment", claim: "sub", value: "a/b", status: http.StatusUnauthorized},
		{name: "escaped path", claim: "sub", value: "a%2fb", status: http.StatusUnauthorized},
		{name: "dot path", claim: "sub", value: "..", status: http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			claims := f.claims()
			if test.claim != "" {
				if test.value == nil {
					delete(claims, test.claim)
				} else {
					claims[test.claim] = test.value
				}
			}
			if test.claim == "client_id" && test.name != "client conflicts with azp" {
				// Validate malformed client IDs independently of an azp mismatch.
				delete(claims, "azp")
			}
			p, err := s.Authenticate(bearerRequest(signClaims(t, f.key, "current", "at+jwt", claims)))
			w := httptest.NewRecorder()
			if err != nil {
				s.Challenge(w, err)
			}
			if w.Code != test.status {
				t.Fatalf("status %d, want %d", w.Code, test.status)
			}
			if test.status == http.StatusOK && (p.Issuer != f.config.Issuer || p.Subject != claims["sub"] || p.Account != claims["sub"] || p.ClientID != claims["client_id"]) {
				t.Fatalf("incorrect principal: %+v", p)
			}
		})
	}
}

func TestRejectIDTokensAndMalformedCredentials(t *testing.T) {
	t.Parallel()
	s, f := newProviderFixture(t)
	valid := signClaims(t, f.key, "current", "at+jwt", f.claims())
	parts := strings.Split(valid, ".")
	duplicateHeader := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"JWT","typ":"at+jwt","alg":"RS256","kid":"current"}`))
	body, err := json.Marshal(f.claims())
	if err != nil {
		t.Fatal(err)
	}
	duplicateSubject := strings.Replace(string(body), `"sub":"employee"`, `"sub":"other","sub":"employee"`, 1)
	for _, test := range []struct{ name, raw string }{
		{"ID token", signClaims(t, f.key, "current", "JWT", f.claims())},
		{"opaque", "opaque-access-token"},
		{"whitespace", valid + "\n"},
		{"oversized", strings.Repeat("a", maxTokenBytes+1)},
		{"alg none", "eyJhbGciOiJub25lIn0.e30."},
		{"tampered signature", parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 256))},
		{"duplicate header", duplicateHeader + "." + parts[1] + "." + parts[2]},
		{"duplicate claim", signBody(t, f.key, "current", "at+jwt", []byte(duplicateSubject))},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := s.Authenticate(bearerRequest(test.raw)); err == nil {
				t.Fatal("accepted invalid credential")
			}
		})
	}
	r := bearerRequest(valid)
	r.Header.Add("Authorization", "Bearer "+valid)
	if _, err := s.Authenticate(r); err == nil {
		t.Fatal("accepted repeated Authorization")
	}
	r = httptest.NewRequest(http.MethodPost, "/mcp?access_token="+valid, nil)
	r.AddCookie(&http.Cookie{Name: "token", Value: valid})
	r.Header.Set("X-Original-Authorization", "Bearer "+valid)
	if _, err := s.Authenticate(r); err != errNoToken {
		t.Fatal("identity accepted a token outside Authorization")
	}
	if f.leaked.Load() {
		t.Fatal("credential leaked into OIDC metadata fetch")
	}
}

func TestKeyRotationAndBoundedCache(t *testing.T) {
	t.Parallel()
	s, f := newProviderFixture(t)
	next, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.keySet.Store(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: &next.PublicKey, KeyID: "rotated", Algorithm: "RS256", Use: "sig",
	}}})
	f.clock.Add(6)
	rotated := signClaims(t, next, "rotated", "at+jwt", f.claims())
	if _, err := s.Authenticate(bearerRequest(rotated)); err != nil {
		t.Fatal("new key did not refresh JWKS")
	}
	if f.keyCalls.Load() != 2 {
		t.Fatalf("key calls: %d, want 2", f.keyCalls.Load())
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Go(func() {
			if _, err := s.Authenticate(bearerRequest(rotated)); err != nil {
				t.Error("cached key rejected under concurrency")
			}
		})
	}
	wg.Wait()
	unknown := signClaims(t, next, "unknown", "at+jwt", f.claims())
	for i := 0; i < 10; i++ {
		if _, err := s.Authenticate(bearerRequest(unknown)); err == nil {
			t.Fatal("unknown key accepted")
		}
	}
	if f.keyCalls.Load() != 2 {
		t.Fatal("unknown key bypassed refresh cooldown")
	}
	f.clock.Add(int64(jwksTTL/time.Second) + 1)
	f.failKeys.Store(true)
	if _, err := s.Authenticate(bearerRequest(rotated)); err == nil {
		t.Fatal("expired key cache failed open during outage")
	} else if strings.Contains(err.Error(), "secret") {
		t.Fatal("upstream response leaked")
	}
	if f.keyCalls.Load() != 3 {
		t.Fatal("expired JWKS cache was not refreshed")
	}
}

func TestMetadataAndChallengeKeepCanonicalProxyURL(t *testing.T) {
	t.Parallel()
	s, f := newProviderFixture(t)
	w := httptest.NewRecorder()
	s.Metadata(w, httptest.NewRequest(http.MethodGet, "https://attacker.invalid/metadata", nil))
	var document struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
	}
	if json.Unmarshal(w.Body.Bytes(), &document) != nil || document.Resource != f.config.Audience ||
		len(document.Servers) != 1 || document.Servers[0] != f.config.Issuer || !slices.Contains(document.Scopes, "offline_access") {
		t.Fatal("resource metadata did not preserve canonical configuration")
	}
	w = httptest.NewRecorder()
	s.Challenge(w, errNoToken)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("WWW-Authenticate"), f.config.MetadataURL) ||
		strings.Contains(w.Header().Get("WWW-Authenticate"), "error=") {
		t.Fatal("incorrect unauthenticated challenge")
	}
	w = httptest.NewRecorder()
	s.Challenge(w, errScope)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Header().Get("WWW-Authenticate"), `scope="openid files"`) {
		t.Fatal("incorrect insufficient-scope challenge")
	}
}

func TestRejectUntrustedDiscoveryAndKeys(t *testing.T) {
	t.Parallel()
	_, f := newProviderFixture(t)
	for _, test := range []struct{ name, field, value string }{
		{"insecure issuer", "issuer", "http://public.example"},
		{"issuer credentials", "issuer", "https://secret@cloud.example"},
		{"discovery other origin", "discovery", "https://other.example/configuration"},
		{"metadata other origin", "metadata", "https://other.example/metadata"},
		{"resource query", "audience", "https://cloud.example/mcp?token=secret"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := f.config
			switch test.field {
			case "issuer":
				cfg.Issuer = test.value
			case "discovery":
				cfg.DiscoveryURL = test.value
			case "metadata":
				cfg.MetadataURL = test.value
			case "audience":
				cfg.Audience = test.value
			}
			if _, err := New(t.Context(), cfg, nil); err == nil {
				t.Fatal("unsafe configuration accepted")
			}
			if _, err := NewDeferred(cfg, nil); err == nil {
				t.Fatal("deferred startup accepted unsafe deployment identity")
			}
		})
	}
	f.keySet.Store(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
		{Key: &f.key.PublicKey, KeyID: "duplicate", Algorithm: "RS256"},
		{Key: &f.key.PublicKey, KeyID: "duplicate", Algorithm: "RS256"},
	}})
	if _, err := New(t.Context(), f.config, nil); err == nil {
		t.Fatal("duplicate signing key IDs accepted")
	}
}

func TestDiscoveryIsBoundedAndNeverFollowsRedirects(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"redirect", "oversized", "wrong issuer", "off-origin jwks"} {
		t.Run(mode, func(t *testing.T) {
			var fetched atomic.Bool
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/destination" {
					fetched.Store(true)
					return
				}
				switch mode {
				case "redirect":
					http.Redirect(w, r, "/destination", http.StatusFound)
				case "oversized":
					_, _ = w.Write([]byte(strings.Repeat(" ", maxMetadataBytes+1)))
				case "wrong issuer":
					_ = json.NewEncoder(w).Encode(map[string]string{"issuer": "https://wrong.example", "jwks_uri": server.URL + "/destination"})
				case "off-origin jwks":
					_ = json.NewEncoder(w).Encode(map[string]string{"issuer": server.URL, "jwks_uri": "https://other.example/keys"})
				}
			}))
			defer server.Close()
			_, err := New(context.Background(), Config{
				Issuer: server.URL, Audience: server.URL + "/mcp", MetadataURL: server.URL + "/metadata",
			}, server.Client())
			if err == nil || fetched.Load() {
				t.Fatal("untrusted metadata accepted or redirect followed")
			}
		})
	}
}

// The verifier authenticates signed client identity. Current admin settings
// authorize that identity later, so changing a client list needs no restart.
func TestVerifiedClientIdentityDoesNotRequireStaticAllowlist(t *testing.T) {
	t.Parallel()
	s, f := newProviderFixture(t)
	claims := f.claims()
	claims["client_id"] = "newly-registered-client"
	claims["azp"] = "newly-registered-client"
	principal, err := s.Authenticate(bearerRequest(signClaims(t, f.key, "current", "at+jwt", claims)))
	if err != nil || principal.ClientID != "newly-registered-client" {
		t.Fatalf("verified client identity not preserved: %v", err)
	}
}

func TestDeferredProviderRecoveryAndSharedCooldown(t *testing.T) {
	t.Parallel()
	for _, missing := range []string{"discovery", "keys"} {
		t.Run(missing, func(t *testing.T) {
			_, f := newProviderFixture(t)
			f.discoveryCalls.Store(0)
			f.keyCalls.Store(0)
			f.failDiscovery.Store(missing == "discovery")
			f.failKeys.Store(missing == "keys")
			s, err := NewDeferred(f.config, f.server.Client())
			if err != nil {
				t.Fatal(err)
			}
			s.now = func() time.Time { return time.Unix(f.clock.Load(), 0) }
			if f.discoveryCalls.Load() != 0 || f.keyCalls.Load() != 0 {
				t.Fatal("deferred startup performed provider I/O")
			}
			w := httptest.NewRecorder()
			s.Metadata(w, httptest.NewRequest(http.MethodGet, "/oauth-protected-resource", nil))
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), f.config.Audience) {
				t.Fatal("unconfigured provider hid resource metadata")
			}
			raw := signClaims(t, f.key, "current", "at+jwt", f.claims())
			if _, err := s.Authenticate(bearerRequest(raw)); err != errMetadata {
				t.Fatalf("unavailable provider did not fail closed: %v", err)
			}
			w = httptest.NewRecorder()
			s.Challenge(w, errMetadata)
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" ||
				strings.Contains(w.Header().Get("WWW-Authenticate"), "invalid_token") ||
				strings.Contains(w.Body.String(), "private") {
				t.Fatal("unavailable verifier is not a sanitized retryable response")
			}
			discoveryCalls, keyCalls := f.discoveryCalls.Load(), f.keyCalls.Load()
			var wg sync.WaitGroup
			for range 30 {
				wg.Go(func() {
					if s.EnsureReady(t.Context()) == nil {
						t.Error("unconfigured readiness failed open")
					}
					if _, err := s.Authenticate(bearerRequest(raw)); err == nil {
						t.Error("unconfigured token verification failed open")
					}
				})
			}
			wg.Wait()
			if f.discoveryCalls.Load() != discoveryCalls || f.keyCalls.Load() != keyCalls {
				t.Fatal("concurrent requests bypassed shared discovery/JWKS cooldown")
			}
			f.failDiscovery.Store(false)
			f.failKeys.Store(false)
			f.clock.Add(6)
			for range 30 {
				wg.Go(func() {
					if err := s.EnsureReady(t.Context()); err != nil {
						t.Error("readiness did not recover")
					}
					if _, err := s.Authenticate(bearerRequest(raw)); err != nil {
						t.Error("token verification did not recover")
					}
				})
			}
			wg.Wait()
			if f.discoveryCalls.Load() != discoveryCalls+1 || f.keyCalls.Load() != keyCalls+1 {
				t.Fatal("recovery was not one shared discovery/JWKS attempt")
			}
			if f.leaked.Load() {
				t.Fatal("credential leaked during deferred recovery")
			}
		})
	}
}

func TestDeferredRefreshAndWaitersRespectCancellation(t *testing.T) {
	t.Parallel()
	entered, upstreamCanceled := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("cancellation caused another provider request")
			return
		}
		close(entered)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer server.Close()
	s, err := NewDeferred(Config{Issuer: server.URL, Audience: server.URL + "/mcp", MetadataURL: server.URL + "/metadata"}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.EnsureReady(ctx) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stopWaiting()
	waitDone := make(chan error, 1)
	go func() { waitDone <- s.EnsureReady(waitCtx) }()
	select {
	case err := <-waitDone:
		if err == nil {
			t.Fatal("canceled waiter reported ready")
		}
	case <-time.After(time.Second):
		t.Fatal("waiter ignored its context while another refresh was in flight")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled refresh reported ready")
		}
	case <-time.After(time.Second):
		t.Fatal("refresh did not stop with the request")
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(time.Second):
		t.Fatal("upstream request survived cancellation")
	}
	if s.EnsureReady(t.Context()) == nil || calls.Load() != 1 {
		t.Fatal("failed cancellation bypassed cooldown")
	}
}
