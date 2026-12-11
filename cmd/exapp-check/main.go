// exapp-check exercises the public ExApp OAuth/MCP path using only read tools.
// It retains tokens in memory and deliberately never prints server data bodies.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxBody = 2 << 20

type config struct {
	resource, issuer, discovery, metadata string
	clientID, clientSecret, redirect      string
	scopes                                []string
}

func loadConfig(discoveryOnly bool) (config, error) {
	c := config{
		resource: os.Getenv("NCMCP_RESOURCE_URL"), issuer: os.Getenv("NCMCP_OIDC_ISSUER"),
		discovery: os.Getenv("NCMCP_OIDC_DISCOVERY_URL"), metadata: os.Getenv("NCMCP_TEST_METADATA_URL"),
		clientID: os.Getenv("NCMCP_TEST_CLIENT_ID"), clientSecret: os.Getenv("NCMCP_TEST_CLIENT_SECRET"),
		redirect: os.Getenv("NCMCP_TEST_REDIRECT_URI"), scopes: []string{"openid", "offline_access"},
	}
	base := strings.TrimSuffix(strings.TrimSuffix(os.Getenv("NEXTCLOUD_URL"), "/"), "/index.php")
	if c.issuer == "" {
		c.issuer = base
	}
	if c.discovery == "" && base != "" {
		c.discovery = base + "/index.php/apps/oidc/openid-configuration"
	}
	if c.redirect == "" {
		c.redirect = "http://127.0.0.1:8765/callback"
	}
	for _, value := range strings.Split(os.Getenv("NCMCP_REQUIRED_SCOPES"), ",") {
		value = strings.TrimSpace(value)
		if value != "" && !slices.Contains(c.scopes, value) {
			c.scopes = append(c.scopes, value)
		}
	}
	if (!discoveryOnly && c.clientID == "") || len(c.clientID) > 1024 || len(c.clientSecret) > 4096 {
		return config{}, errors.New("set NCMCP_TEST_CLIENT_ID (client secrets belong only in NCMCP_TEST_CLIENT_SECRET)")
	}
	for _, value := range []string{c.resource, c.issuer, c.discovery} {
		if _, err := trustedURL(value); err != nil {
			return config{}, errors.New("set valid HTTPS NCMCP_RESOURCE_URL, NCMCP_OIDC_ISSUER and NCMCP_OIDC_DISCOVERY_URL (loopback HTTP is allowed)")
		}
	}
	if !sameOrigin(c.issuer, c.discovery) {
		return config{}, errors.New("OIDC discovery must have the configured issuer's origin")
	}
	if c.metadata != "" && !sameOrigin(c.resource, c.metadata) {
		return config{}, errors.New("resource metadata must have the MCP resource's origin")
	}
	if _, err := callbackURL(c.redirect); err != nil {
		return config{}, err
	}
	return c, nil
}

func trustedURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 8192 || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, errors.New("HTTPS required")
	}
	return u, nil
}

func sameOrigin(base, target string) bool {
	a, errA := trustedURL(base)
	b, errB := trustedURL(target)
	if errA != nil || errB != nil {
		return false
	}
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func callbackURL(raw string) (*url.URL, error) {
	u, err := trustedURL(raw)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Path == "" || u.Path == "/done" {
		return nil, errors.New("NCMCP_TEST_REDIRECT_URI must be an HTTP loopback-IP URL with a callback path and explicit port")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("callback port must be between 1 and 65535")
	}
	return u, nil
}

func newClient() *http.Client {
	return &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type reply struct {
	status int
	header http.Header
	body   []byte
}

func request(ctx context.Context, client *http.Client, method, target, contentType, bearer, protocol string, body io.Reader) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return reply{}, errors.New("cannot construct request")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if protocol != "" {
		req.Header.Set("MCP-Protocol-Version", protocol)
	}
	response, err := client.Do(req)
	if err != nil {
		return reply{}, errors.New("request failed (URL and response body omitted)")
	}
	defer response.Body.Close()
	r := reply{status: response.StatusCode, header: response.Header.Clone()}
	if response.ContentLength > maxBody {
		return r, errors.New("response exceeds diagnostic size limit")
	}
	r.body, err = io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil || len(r.body) > maxBody {
		return r, errors.New("response unreadable or exceeds diagnostic size limit")
	}
	return r, nil
}

type discovery struct {
	Issuer  string   `json:"issuer"`
	Auth    string   `json:"authorization_endpoint"`
	Token   string   `json:"token_endpoint"`
	JWKS    string   `json:"jwks_uri"`
	PKCE    []string `json:"code_challenge_methods_supported"`
	Methods []string `json:"token_endpoint_auth_methods_supported"`
}

var metadataParameter = regexp.MustCompile(`(?:^|[,[:space:]])resource_metadata="([^"\r\n]+)"`)

func discover(ctx context.Context, client *http.Client, c config, out io.Writer) (discovery, error) {
	r, err := request(ctx, client, http.MethodPost, c.resource, "application/json", "", "", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	if err != nil {
		return discovery{}, err
	}
	if r.status != http.StatusUnauthorized {
		return discovery{}, fmt.Errorf("anonymous MCP must return HTTP 401; received %d", r.status)
	}
	fmt.Fprintln(out, "Anonymous MCP rejection     PASS  HTTP 401")
	metadataURL := c.metadata
	if metadataURL == "" {
		match := metadataParameter.FindStringSubmatch(r.header.Get("WWW-Authenticate"))
		if len(match) != 2 {
			return discovery{}, errors.New("MCP challenge has no quoted resource_metadata URL; set NCMCP_TEST_METADATA_URL to test an explicit endpoint")
		}
		metadataURL = match[1]
	}
	if !sameOrigin(c.resource, metadataURL) {
		return discovery{}, errors.New("MCP resource metadata points outside the configured resource origin")
	}
	r, err = request(ctx, client, http.MethodGet, metadataURL, "", "", "", nil)
	var metadata struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	if err != nil || r.status != http.StatusOK || json.Unmarshal(r.body, &metadata) != nil || metadata.Resource != c.resource || !slices.Contains(metadata.Servers, c.issuer) {
		return discovery{}, errors.New("MCP resource metadata does not match the pinned resource and issuer")
	}
	fmt.Fprintln(out, "Resource metadata           PASS  resource and issuer match")
	r, err = request(ctx, client, http.MethodGet, c.discovery, "", "", "", nil)
	var d discovery
	if err != nil || r.status != http.StatusOK || json.Unmarshal(r.body, &d) != nil || d.Issuer != c.issuer || !sameOrigin(c.issuer, d.Auth) || !sameOrigin(c.issuer, d.Token) || !sameOrigin(c.issuer, d.JWKS) || !slices.Contains(d.PKCE, "S256") {
		return discovery{}, errors.New("OIDC discovery is invalid, mismatched, cross-origin or missing PKCE S256")
	}
	fmt.Fprintln(out, "OIDC discovery              PASS  pinned issuer, origin and PKCE S256")
	return d, nil
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Type    string `json:"token_type"`
	Expires int64  `json:"expires_in"`
}

type callbackResult struct {
	code string
	err  error
}

func callbackHandler(redirect *url.URL, state string, result chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	var once sync.Once
	mux.HandleFunc("GET "+redirect.Path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		if r.Host != redirect.Host || len(r.URL.RawQuery) > 16384 {
			http.Error(w, "Invalid callback", http.StatusBadRequest)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid state", http.StatusBadRequest)
			return
		}
		a := callbackResult{code: q.Get("code")}
		if q.Has("error") || len(q["code"]) != 1 || a.code == "" || len(a.code) > 8192 {
			a = callbackResult{err: errors.New("authorization denied or missing code")}
		}
		accepted := false
		once.Do(func() { accepted = true; result <- a })
		if !accepted {
			http.Error(w, "Callback already used", http.StatusConflict)
			return
		}
		http.Redirect(w, r, "/done", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /done", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		fmt.Fprintln(w, "Callback received. Return to the terminal.")
	})
	return mux
}

func authorizationURL(c config, d discovery, state, verifier string) string {
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {c.clientID}, "redirect_uri": {c.redirect},
		"scope": {strings.Join(c.scopes, " ")}, "state": {state}, "resource": {c.resource},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	return d.Auth + "?" + q.Encode()
}

func authorize(ctx context.Context, client *http.Client, c config, d discovery, out io.Writer) (tokens, error) {
	redirect, err := callbackURL(c.redirect)
	if err != nil {
		return tokens{}, err
	}
	listener, err := net.Listen("tcp", redirect.Host)
	if err != nil {
		return tokens{}, errors.New("cannot listen on configured loopback callback port")
	}
	state, verifier := rand.Text(), rand.Text()+rand.Text()
	result := make(chan callbackResult, 1)
	server := &http.Server{Handler: callbackHandler(redirect, state, result), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10}
	defer server.Close()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	fmt.Fprintln(out, "Open this one-time authorization URL in your local browser (do not share it):")
	fmt.Fprintln(out, authorizationURL(c, d, state, verifier))
	wait, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	select {
	case answer := <-result:
		if answer.err != nil {
			return tokens{}, answer.err
		}
		return exchange(ctx, client, c, d, url.Values{"grant_type": {"authorization_code"}, "code": {answer.code}, "redirect_uri": {c.redirect}, "code_verifier": {verifier}, "resource": {c.resource}})
	case <-wait.Done():
		return tokens{}, errors.New("authorization timed out or canceled")
	case <-serveDone:
		return tokens{}, errors.New("loopback callback server stopped")
	}
}

func exchange(ctx context.Context, client *http.Client, c config, d discovery, form url.Values) (tokens, error) {
	form.Set("client_id", c.clientID)
	if c.clientSecret != "" {
		if !slices.Contains(d.Methods, "client_secret_post") {
			return tokens{}, errors.New("diagnostic confidential client requires advertised client_secret_post authentication")
		}
		form.Set("client_secret", c.clientSecret)
	}
	r, err := request(ctx, client, http.MethodPost, d.Token, "application/x-www-form-urlencoded", "", "", strings.NewReader(form.Encode()))
	var t tokens
	if err != nil || r.status != http.StatusOK || json.Unmarshal(r.body, &t) != nil || t.Access == "" || !strings.EqualFold(t.Type, "Bearer") || t.Expires <= 0 || len(t.Access) > 64<<10 || len(t.Refresh) > 64<<10 || len(t.ID) > 64<<10 {
		return tokens{}, errors.New("OAuth token exchange failed or returned an invalid token response (contents omitted)")
	}
	return t, nil
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

// Only known read-only diagnostics can be replayed after an explicit HTTP 429.
// OAuth code/refresh exchanges deliberately continue to use request directly.
func retryableDiagnostic(method string, params any) bool {
	if method == "initialize" || method == "tools/list" || method == "notifications/initialized" {
		return true
	}
	if method != "tools/call" {
		return false
	}
	args, ok := params.(map[string]any)
	if !ok {
		return false
	}
	switch args["name"] {
	case "files_list", "search_list_providers", "mail_list_accounts", "calendar_list", "tasks_list_lists", "collectives_list":
		return true
	default:
		return false
	}
}

func retryDelay(value string) (time.Duration, bool) {
	delay := time.Second
	if value != "" {
		if seconds, err := strconv.Atoi(value); err == nil {
			if seconds < 0 || seconds > 5 {
				return 0, false
			}
			delay = time.Duration(seconds) * time.Second
		} else if target, err := http.ParseTime(value); err == nil {
			delay = time.Until(target)
		} else {
			return 0, false
		}
	}
	if delay > 5*time.Second {
		return 0, false
	}
	// Avoid a busy loop for zero/past Retry-After; the server refills at 2/s.
	return max(delay, 500*time.Millisecond), true
}

func diagnosticRequest(ctx context.Context, client *http.Client, c config, bearer, protocol string, data []byte, retryable bool) (reply, error) {
	for attempt := 0; ; attempt++ {
		r, err := request(ctx, client, http.MethodPost, c.resource, "application/json", bearer, protocol, strings.NewReader(string(data)))
		if err != nil || r.status != http.StatusTooManyRequests || !retryable || attempt >= 3 {
			return r, err
		}
		delay, retry := retryDelay(r.header.Get("Retry-After"))
		if !retry {
			return r, nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return r, errors.New("MCP diagnostic retry canceled")
		}
	}
}

func rpc(ctx context.Context, client *http.Client, c config, bearer, protocol, method string, id int, params any) (json.RawMessage, error) {
	envelope := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	data, err := json.Marshal(envelope)
	if err != nil {
		return nil, errors.New("cannot encode MCP request")
	}
	r, err := diagnosticRequest(ctx, client, c, bearer, protocol, data, retryableDiagnostic(method, params))
	if err != nil {
		return nil, err
	}
	var response rpcResponse
	if r.status != http.StatusOK || json.Unmarshal(r.body, &response) != nil || response.JSONRPC != "2.0" || response.ID != id || len(response.Error) != 0 || len(response.Result) == 0 || string(response.Result) == "null" {
		return nil, fmt.Errorf("MCP request rejected or invalid JSON response (HTTP %d; contents omitted)", r.status)
	}
	return response.Result, nil
}

func rejects(ctx context.Context, client *http.Client, c config, bearer string) error {
	r, err := request(ctx, client, http.MethodPost, c.resource, "application/json", bearer, "", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	if err != nil || r.status != http.StatusUnauthorized {
		return fmt.Errorf("expected HTTP 401, received %d (response body omitted)", r.status)
	}
	return nil
}

func probeMCP(ctx context.Context, client *http.Client, c config, t tokens, out io.Writer) error {
	if err := rejects(ctx, client, c, "invalid-diagnostic-token"); err != nil {
		return fmt.Errorf("invalid bearer rejection: %w", err)
	}
	fmt.Fprintln(out, "Invalid bearer rejection    PASS  HTTP 401")
	if t.ID != "" {
		if err := rejects(ctx, client, c, t.ID); err != nil {
			return fmt.Errorf("ID-token rejection: %w", err)
		}
		fmt.Fprintln(out, "ID-token rejection          PASS  HTTP 401")
	} else {
		fmt.Fprintln(out, "ID-token rejection          SKIP  provider returned no ID token")
	}
	data, err := rpc(ctx, client, c, t.Access, "", "initialize", 1, map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "nc-mcp-exapp-check", "version": "0.1.0"}})
	var init struct {
		Protocol string `json:"protocolVersion"`
	}
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if json.Unmarshal(data, &init) != nil || init.Protocol == "" || len(init.Protocol) > 64 || strings.ContainsAny(init.Protocol, "\r\n") {
		return errors.New("invalid MCP initialize response")
	}
	fmt.Fprintln(out, "MCP initialize              PASS  JSON-RPC result")
	r, err := diagnosticRequest(ctx, client, c, t.Access, init.Protocol, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), true)
	if err != nil || (r.status != http.StatusAccepted && r.status != http.StatusNoContent && r.status != http.StatusOK) {
		return errors.New("MCP initialized notification rejected")
	}
	data, err = rpc(ctx, client, c, t.Access, init.Protocol, "tools/list", 2, map[string]any{})
	var catalog struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
		NextCursor string `json:"nextCursor"`
	}
	if err != nil {
		return fmt.Errorf("tools/list: %w", err)
	}
	if json.Unmarshal(data, &catalog) != nil || catalog.Tools == nil || catalog.NextCursor != "" {
		return errors.New("invalid or unexpectedly paginated tools/list response")
	}
	fmt.Fprintf(out, "MCP tools/list              PASS  %d tools\n", len(catalog.Tools))
	available := make(map[string]bool, len(catalog.Tools))
	for _, item := range catalog.Tools {
		available[item.Name] = true
	}
	probes := []struct {
		name string
		args map[string]any
	}{
		{"files_list", map[string]any{"path": "/", "limit": 1}},
		{"search_list_providers", map[string]any{}},
		{"mail_list_accounts", map[string]any{}},
		{"calendar_list", map[string]any{}},
		{"tasks_list_lists", map[string]any{}},
		{"collectives_list", map[string]any{}},
	}
	failed := false
	for i, probe := range probes {
		if !available[probe.name] {
			fmt.Fprintf(out, "%-28sSKIP  not enabled\n", probe.name)
			continue
		}
		data, err = rpc(ctx, client, c, t.Access, init.Protocol, "tools/call", i+3, map[string]any{"name": probe.name, "arguments": probe.args})
		var result struct {
			IsError    bool `json:"isError"`
			Structured struct {
				Items []json.RawMessage `json:"items"`
			} `json:"structuredContent"`
		}
		if err != nil || json.Unmarshal(data, &result) != nil || result.IsError || result.Structured.Items == nil {
			fmt.Fprintf(out, "%-28sFAIL  response omitted\n", probe.name)
			failed = true
			continue
		}
		fmt.Fprintf(out, "%-28sPASS  %d entries; contents omitted\n", probe.name, len(result.Structured.Items))
	}
	if failed {
		return errors.New("one or more enabled read probes failed")
	}
	return nil
}

func run(ctx context.Context, c config, client *http.Client, out io.Writer, refresh, discoveryOnly bool) error {
	d, err := discover(ctx, client, c, out)
	if err != nil {
		return err
	}
	if discoveryOnly {
		return nil
	}
	t, err := authorize(ctx, client, c, d, out)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "OAuth                       PASS  bearer received; refresh=%t; expires_in=%ds\n", t.Refresh != "", t.Expires)
	if err := probeMCP(ctx, client, c, t, out); err != nil {
		return err
	}
	if refresh {
		if t.Refresh == "" {
			return errors.New("refresh requested but provider issued no refresh token")
		}
		next, err := exchange(ctx, client, c, d, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}, "resource": {c.resource}})
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Refresh                     PASS  access_rotated=%t; refresh_rotated=%t; expires_in=%ds\n", next.Access != t.Access, next.Refresh != "" && next.Refresh != t.Refresh, next.Expires)
		if err := probeMCP(ctx, client, c, next, out); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "Completed. Tokens were held only in memory. Server-side grants remain until expiry/revocation.")
	return nil
}

func main() {
	refresh := flag.Bool("refresh", false, "also rotate the diagnostic OAuth grant and repeat read probes")
	discoveryOnly := flag.Bool("discovery-only", false, "check public discovery and anonymous rejection without creating an OAuth grant")
	flag.Parse()
	if flag.NArg() != 0 || (*refresh && *discoveryOnly) {
		fmt.Fprintln(os.Stderr, "Use only --refresh or --discovery-only; configuration belongs in environment variables.")
		os.Exit(2)
	}
	c, err := loadConfig(*discoveryOnly)
	if err == nil {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
		defer cancel()
		err = run(ctx, c, newClient(), os.Stdout, *refresh, *discoveryOnly)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAIL:", err)
		os.Exit(1)
	}
}
