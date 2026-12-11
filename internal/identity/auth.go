// Package identity verifies resource-bound access tokens issued by Nextcloud's
// oidc app. It is an OAuth resource server, not an OAuth client or token store.
package identity

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	jose "github.com/go-jose/go-jose/v4"
)

const (
	maxTokenBytes     = 16 << 10
	maxMetadataBytes  = 256 << 10
	maxSigningKeys    = 32
	jwksTTL           = 5 * time.Minute
	jwksRetryInterval = 5 * time.Second
	clockSkew         = 30 * time.Second
	maxTokenLifetime  = 24 * time.Hour
)

var (
	errNoToken      = errors.New("bearer token required")
	errInvalidToken = errors.New("invalid bearer token")
	errScope        = errors.New("required scope missing")
	errMetadata     = errors.New("OIDC metadata unavailable or invalid")
)

// Config contains only public configuration. Nextcloud's issuer is its public
// base URL, whereas its discovery endpoint lives under the oidc app's routes.
type Config struct {
	Issuer, DiscoveryURL, Audience, MetadataURL string
	RequiredScopes                              []string
}

type Principal struct {
	Issuer, Subject, Account, ClientID string
}

type Service struct {
	cfg     Config
	client  *http.Client
	jwksURL string
	now     func() time.Time

	// The single refresh slot also protects the key cache. Unlike a mutex, a
	// caller waiting for another refresh can stop when its request is canceled.
	refreshSlot chan struct{}
	keys        map[string]*rsa.PublicKey
	refreshedAt time.Time
	nextAttempt time.Time
}

// New fetches bounded, same-origin discovery and public signing keys. No cookie,
// OAuth client secret, access token or refresh token is sent to these endpoints.
func New(ctx context.Context, cfg Config, client *http.Client) (*Service, error) {
	s, err := NewDeferred(cfg, client)
	if err != nil {
		return nil, err
	}
	if err := s.EnsureReady(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// NewDeferred validates deployment identity without contacting the provider.
// It lets ExApp lifecycle and settings start before OIDC is installed. MCP
// authentication remains closed until bounded discovery and key loading succeed.
func NewDeferred(cfg Config, client *http.Client) (*Service, error) {
	issuer, err := endpointURL(cfg.Issuer)
	if err != nil {
		return nil, errors.New("invalid OIDC issuer URL")
	}
	if cfg.DiscoveryURL == "" {
		cfg.DiscoveryURL = strings.TrimSuffix(cfg.Issuer, "/") + "/index.php/apps/oidc/openid-configuration"
	}
	discovery, err := endpointURL(cfg.DiscoveryURL)
	if err != nil || !sameOrigin(issuer, discovery) {
		return nil, errors.New("OIDC discovery must use the issuer origin")
	}
	audience, err := endpointURL(cfg.Audience)
	if err != nil || audience.Path == "" {
		return nil, errors.New("invalid MCP resource URL")
	}
	metadata, err := endpointURL(cfg.MetadataURL)
	if err != nil || metadata.Path == "" || !sameOrigin(audience, metadata) {
		return nil, errors.New("resource metadata must use the MCP origin")
	}
	if len(cfg.RequiredScopes) == 0 {
		cfg.RequiredScopes = []string{"openid"}
	}
	if len(cfg.RequiredScopes) > 32 {
		return nil, errors.New("too many required OIDC scopes")
	}
	for _, scope := range cfg.RequiredScopes {
		if !scopeOK(scope) {
			return nil, errors.New("invalid required OIDC scope")
		}
	}
	cfg.RequiredScopes = slices.Clone(cfg.RequiredScopes)
	safeClient := &http.Client{Timeout: 10 * time.Second, CheckRedirect: refuseRedirect}
	if client != nil {
		safeClient.Transport = client.Transport
	}
	return &Service{cfg: cfg, client: safeClient, now: time.Now, refreshSlot: make(chan struct{}, 1)}, nil
}

// discoveryKeysURL only uses the configured issuer origin, never an inbound
// request header. No credentials are sent to discovery or signing-key endpoints.
func (s *Service) discoveryKeysURL(ctx context.Context) (string, error) {
	var document struct {
		Issuer string `json:"issuer"`
		JWKS   string `json:"jwks_uri"`
	}
	if err := s.getJSON(ctx, s.cfg.DiscoveryURL, &document); err != nil || document.Issuer != s.cfg.Issuer {
		return "", errMetadata
	}
	issuer, _ := endpointURL(s.cfg.Issuer) // validated before the service is created
	jwks, err := endpointURL(document.JWKS)
	if err != nil || jwks.Path == "" || !sameOrigin(issuer, jwks) {
		return "", errMetadata
	}
	return document.JWKS, nil
}

func endpointURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errMetadata
	}
	if u.Scheme == "https" || (u.Scheme == "http" &&
		(strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())) {
		return u, nil
	}
	return nil, errMetadata
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && originPort(a) == originPort(b)
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func refuseRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func (s *Service) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errMetadata
	}
	req.Header.Set("Accept", "application/json")
	response, err := s.client.Do(req)
	if err != nil {
		return errMetadata
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.ContentLength > maxMetadataBytes {
		return errMetadata
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxMetadataBytes+1))
	if err != nil || len(body) > maxMetadataBytes || jsonv2.Unmarshal(body, out) != nil {
		return errMetadata
	}
	return nil
}

// refreshKeys runs while holding refreshSlot. A failed refresh never extends
// the lifetime of cached keys. There is one bounded attempt at a time, followed
// by a cooldown even on failure; no retry worker outlives the incoming request.
func (s *Service) refreshKeys(ctx context.Context, now time.Time) error {
	s.nextAttempt = now.Add(jwksRetryInterval)
	defer func() { s.nextAttempt = s.now().Add(jwksRetryInterval) }()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	jwksURL := s.jwksURL
	if jwksURL == "" {
		var err error
		jwksURL, err = s.discoveryKeysURL(ctx)
		if err != nil {
			return errMetadata
		}
	}
	// Retry discovery after any failed key load. This also recovers if an
	// initially incomplete provider configuration later changes its JWKS path.
	s.jwksURL = ""
	var document struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if s.getJSON(ctx, jwksURL, &document) != nil || len(document.Keys) == 0 || len(document.Keys) > maxSigningKeys {
		return errMetadata
	}
	keys := make(map[string]*rsa.PublicKey)
	seen := make(map[string]bool)
	for _, raw := range document.Keys {
		// Decode the outer JSON with v2 first to reject duplicate names even in
		// fields handled by go-jose's custom JSON decoder.
		var fields map[string]any
		var key jose.JSONWebKey
		if jsonv2.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &key) != nil ||
			!identifierOK(key.KeyID, 256) || seen[key.KeyID] {
			return errMetadata
		}
		seen[key.KeyID] = true
		pub, ok := key.Key.(*rsa.PublicKey)
		if !ok || (key.Algorithm != "" && key.Algorithm != string(jose.RS256)) ||
			(key.Use != "" && key.Use != "sig") {
			continue
		}
		if !key.Valid() || pub.N.BitLen() < 2048 || pub.N.BitLen() > 8192 {
			return errMetadata
		}
		keys[key.KeyID] = pub
	}
	if len(keys) == 0 {
		return errMetadata
	}
	s.keys, s.refreshedAt, s.jwksURL = keys, now, jwksURL
	return nil
}

func (s *Service) lock(ctx context.Context) error {
	if ctx.Err() != nil {
		return errMetadata
	}
	select {
	case s.refreshSlot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return errMetadata
	}
}

// EnsureReady retries initialization or an expired cache on demand. Callers
// share the same cooldown as token verification; failures contain no upstream
// response details. Valid cached keys remain usable only for their original TTL.
func (s *Service) EnsureReady(ctx context.Context) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer func() { <-s.refreshSlot }()
	now := s.now()
	if len(s.keys) != 0 && now.Before(s.refreshedAt.Add(jwksTTL)) {
		return nil
	}
	if now.Before(s.nextAttempt) {
		return errMetadata
	}
	return s.refreshKeys(ctx, now)
}

func (s *Service) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.refreshSlot }()
	now := s.now()
	fresh := len(s.keys) != 0 && now.Before(s.refreshedAt.Add(jwksTTL))
	if key := s.keys[kid]; key != nil && fresh {
		return key, nil
	}
	if now.Before(s.nextAttempt) || s.refreshKeys(ctx, now) != nil {
		if !fresh {
			return nil, errMetadata
		}
		return nil, errInvalidToken
	}
	if key := s.keys[kid]; key != nil {
		return key, nil
	}
	return nil, errInvalidToken
}

func (s *Service) Authenticate(r *http.Request) (Principal, error) {
	values := r.Header.Values("Authorization")
	if len(values) == 0 {
		return Principal{}, errNoToken
	}
	scheme, raw, found := strings.Cut(values[0], " ")
	if len(values) != 1 || !found || !strings.EqualFold(scheme, "Bearer") ||
		len(raw) == 0 || len(raw) > maxTokenBytes || strings.ContainsFunc(raw, unicode.IsSpace) {
		return Principal{}, errInvalidToken
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return Principal{}, errInvalidToken
	}
	headerBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	var header map[string]string
	if err != nil || jsonv2.Unmarshal(headerBytes, &header) != nil || len(header) != 3 ||
		header["typ"] != "at+jwt" || header["alg"] != string(jose.RS256) || !identifierOK(header["kid"], 256) {
		return Principal{}, errInvalidToken
	}
	key, err := s.signingKey(r.Context(), header["kid"])
	if err != nil {
		return Principal{}, err
	}
	signed, err := jose.ParseSignedCompact(raw, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		return Principal{}, errInvalidToken
	}
	payload, err := signed.Verify(key)
	if err != nil {
		return Principal{}, errInvalidToken
	}
	return s.principal(payload)
}

func (s *Service) principal(payload []byte) (Principal, error) {
	var claims struct {
		Issuer    string          `json:"iss"`
		Subject   string          `json:"sub"`
		Audience  json.RawMessage `json:"aud"`
		Expires   int64           `json:"exp"`
		Issued    int64           `json:"iat"`
		NotBefore *int64          `json:"nbf"`
		ClientID  string          `json:"client_id"`
		Party     *string         `json:"azp"`
		Scope     string          `json:"scope"`
		TokenID   string          `json:"jti"`
		Actor     json.RawMessage `json:"act"`
		Confirm   json.RawMessage `json:"cnf"`
	}
	if jsonv2.Unmarshal(payload, &claims) != nil {
		return Principal{}, errInvalidToken
	}
	now := s.now().Unix()
	skew := int64(clockSkew / time.Second)
	if claims.Issuer != s.cfg.Issuer || !exactAudience(claims.Audience, s.cfg.Audience) ||
		!validAccount(claims.Subject) || !identifierOK(claims.ClientID, 512) ||
		(claims.Party != nil && *claims.Party != claims.ClientID) || !identifierOK(claims.TokenID, 512) ||
		claims.Issued <= 0 || claims.Issued > now+skew || claims.Expires <= now ||
		claims.Expires <= claims.Issued || claims.Expires-claims.Issued > int64(maxTokenLifetime/time.Second) ||
		(claims.NotBefore != nil && (*claims.NotBefore <= 0 || *claims.NotBefore > now+skew || *claims.NotBefore >= claims.Expires)) ||
		claims.Actor != nil || claims.Confirm != nil {
		return Principal{}, errInvalidToken
	}
	scopes := strings.Split(claims.Scope, " ")
	for _, scope := range scopes {
		if !scopeOK(scope) {
			return Principal{}, errInvalidToken
		}
	}
	for _, required := range s.cfg.RequiredScopes {
		if !slices.Contains(scopes, required) {
			return Principal{}, errScope
		}
	}
	// Client authorization is evaluated against current Nextcloud admin settings
	// on every MCP request and upstream operation, not cached in the verifier.
	return Principal{Issuer: claims.Issuer, Subject: claims.Subject, Account: claims.Subject, ClientID: claims.ClientID}, nil
}

func exactAudience(raw json.RawMessage, expected string) bool {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return single == expected
	}
	var multiple []string
	return json.Unmarshal(raw, &multiple) == nil && len(multiple) == 1 && multiple[0] == expected
}

func identifierOK(value string, limit int) bool {
	return value != "" && len(value) <= limit && !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	})
}

func validAccount(account string) bool {
	// Nextcloud permits internal ASCII spaces in user IDs. Preserve the exact
	// signed UID, without allowing an AppAPI delimiter or DAV path separator.
	return account != "" && len(account) <= 255 && strings.TrimSpace(account) == account &&
		account != "." && account != ".." && !strings.ContainsAny(account, ":/\\%") &&
		!strings.ContainsFunc(account, func(r rune) bool { return unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') })
}

// scope-token from RFC 6749; quoting and backslash are not allowed.
func scopeOK(scope string) bool {
	if scope == "" || len(scope) > 256 {
		return false
	}
	for _, c := range scope {
		if c < 0x21 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func (s *Service) Challenge(w http.ResponseWriter, err error) {
	value := fmt.Sprintf("Bearer resource_metadata=%q", s.cfg.MetadataURL)
	status := http.StatusUnauthorized
	if errors.Is(err, errMetadata) {
		// An unavailable verifier is not proof that a credential is invalid.
		// Keep the canonical challenge, but don't induce unnecessary re-login.
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "5")
	} else if errors.Is(err, errScope) {
		value += fmt.Sprintf(", error=\"insufficient_scope\", scope=%q", strings.Join(s.cfg.RequiredScopes, " "))
		status = http.StatusForbidden
	} else if !errors.Is(err, errNoToken) {
		value += ", error=\"invalid_token\""
	}
	w.Header().Set("WWW-Authenticate", value)
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, http.StatusText(status), status)
}

func (s *Service) Metadata(w http.ResponseWriter, _ *http.Request) {
	scopes := slices.Clone(s.cfg.RequiredScopes)
	if !slices.Contains(scopes, "offline_access") {
		scopes = append(scopes, "offline_access")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resource":                 s.cfg.Audience,
		"authorization_servers":    []string{s.cfg.Issuer},
		"scopes_supported":         scopes,
		"bearer_methods_supported": []string{"header"},
	})
}
