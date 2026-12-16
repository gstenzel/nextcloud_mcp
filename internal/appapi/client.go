// Package appapi implements the Nextcloud ExApp HTTP contract without local
// credential or configuration persistence.
package appapi

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const (
	MinimumVersion = "2.2.0"
	// Must not contain "<APP_ID>_": the Nextcloud frontend strips it when saving,
	// then AppAPI finds no form and silently discards the value while replying OK.
	FormID           = "tool_settings"
	PolicyKey        = "tool_status"
	ClientIDsKey     = "oidc_client_ids"
	maxClientIDs     = 64
	maxClientIDBytes = 512
)

var (
	ErrAuthentication = errors.New("invalid AppAPI authentication")
	ErrUnavailable    = errors.New("nextcloud AppAPI unavailable")
	ErrConfiguration  = errors.New("invalid AppAPI configuration")
	ErrUnsupported    = errors.New("AppAPI setup checks are unsupported")
)

type Config struct {
	BaseURL, AppID, AppVersion, AppSecret string
}

// Policy is one coherent read of Nextcloud's admin authorization settings.
// An empty client list or tool map grants no access.
type Policy struct {
	Tools     map[string]bool
	ClientIDs []string
}

type Client struct {
	config Config
	http   *http.Client
}

// New accepts HTTP for private development/container networks; an external
// deployment must use HTTPS. The configured host, never a request header,
// determines where the ExApp credential is sent.
func New(config Config, client *http.Client) (*Client, error) {
	u, err := url.Parse(config.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Opaque != "" || strings.ContainsAny(u.Path, "\\") ||
		strings.ContainsFunc(u.Path, unicode.IsControl) {
		return nil, ErrConfiguration
	}
	// AppAPI may provide NEXTCLOUD_URL ending in index.php. The API adapters
	// explicitly select index.php or remote.php and therefore need the webroot.
	u.Path = strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/index.php")
	if u.Path != "" && path.Clean(u.Path) != u.Path {
		return nil, ErrConfiguration
	}
	for _, segment := range strings.Split(strings.TrimPrefix(u.Path, "/"), "/") {
		if segment != "" && !nextcloud.SegmentOK(segment) {
			return nil, ErrConfiguration
		}
	}
	u.RawPath = ""
	if !nameOK(config.AppID) || config.AppVersion == "" || len(config.AppVersion) > 128 ||
		strings.ContainsFunc(config.AppVersion, unicode.IsControl) ||
		len(config.AppSecret) < 32 || len(config.AppSecret) > 4096 ||
		strings.ContainsFunc(config.AppSecret, unicode.IsControl) {
		return nil, ErrConfiguration
	}
	config.BaseURL = strings.TrimRight(u.String(), "/")
	if client == nil {
		client = http.DefaultClient
	}
	return &Client{config: config, http: client}, nil
}

func (c *Client) BaseURL() string { return c.config.BaseURL }

// Authenticate validates the trusted Nextcloud-to-ExApp envelope. Its user ID
// is deliberately not returned: only the access JWT selects the MCP account.
func (c *Client) Authenticate(r *http.Request) error {
	appID, ok := singleHeader(r.Header, "Ex-App-Id")
	if !ok || appID != c.config.AppID {
		return ErrAuthentication
	}
	version, ok := singleHeader(r.Header, "Ex-App-Version")
	if !ok || version == "" || len(version) > 128 || strings.ContainsFunc(version, unicode.IsControl) {
		return ErrAuthentication
	}
	encoded, ok := singleHeader(r.Header, "Authorization-App-Api")
	if !ok || encoded == "" || len(encoded) > 8192 {
		return ErrAuthentication
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return ErrAuthentication
	}
	uid, secret, found := strings.Cut(string(decoded), ":")
	if !found || (uid != "" && !nextcloud.SegmentOK(uid)) ||
		subtle.ConstantTimeCompare([]byte(secret), []byte(c.config.AppSecret)) != 1 {
		return ErrAuthentication
	}
	return nil
}

// BearerRequest normalizes the caller credential after validating the AppAPI
// envelope. Old Docker Socket Proxy deployments move the original bearer into
// X-Original-Authorization while occupying Authorization with proxy Basic auth.
// Conflicting bearer values or duplicate headers fail closed. No identity or
// cookie forwarded by Nextcloud is used as an alternative to an OAuth bearer.
func (c *Client) BearerRequest(r *http.Request) (*http.Request, error) {
	if err := c.Authenticate(r); err != nil {
		return nil, err
	}
	authorization, ok := singleHeader(r.Header, "Authorization")
	if !ok {
		return nil, ErrAuthentication
	}
	original, ok := singleHeader(r.Header, "X-Original-Authorization")
	if !ok {
		return nil, ErrAuthentication
	}
	if original != "" {
		if !isBearer(original) {
			return nil, ErrAuthentication
		}
		if authorization != "" && !strings.HasPrefix(strings.ToLower(authorization), "basic ") && authorization != original {
			return nil, ErrAuthentication
		}
		authorization = original
	}
	if authorization != "" && !isBearer(authorization) {
		return nil, ErrAuthentication
	}
	copy := r.Clone(r.Context())
	for key := range copy.Header {
		switch strings.ToLower(key) {
		case "authorization", "x-original-authorization", "cookie", "proxy-authorization",
			"authorization-app-api", "ex-app-id", "ex-app-version", "aa-version", "aa-request-id":
			delete(copy.Header, key)
		}
	}
	if authorization != "" {
		copy.Header.Set("Authorization", authorization)
	}
	return copy, nil
}

func isBearer(value string) bool {
	parts := strings.Split(value, " ")
	return len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") &&
		parts[1] != "" && len(parts[1]) <= 16384 &&
		!strings.ContainsFunc(parts[1], unicode.IsSpace) && !strings.ContainsFunc(parts[1], unicode.IsControl)
}

// singleHeader also detects non-canonical map keys used by adapters/tests.
func singleHeader(headers http.Header, name string) (string, bool) {
	var values []string
	for key, list := range headers {
		if strings.EqualFold(key, name) {
			values = append(values, list...)
		}
	}
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 {
		return "", false
	}
	return values[0], true
}

// Session binds a validated token subject to requests as this Nextcloud user.
// Invalid subjects produce a session whose requests always fail before network
// I/O. Empty subjects are never elevated into app-level requests.
func (c *Client) Session(userID string) *nextcloud.Session {
	if !nextcloud.SegmentOK(userID) || strings.Contains(userID, ":") {
		return &nextcloud.Session{UserID: userID, BaseURL: c.config.BaseURL,
			Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
				return nextcloud.Response{}, nextcloud.InvalidArgument
			}}
	}
	return c.session(userID)
}

func (c *Client) session(userID string) *nextcloud.Session {
	return nextcloud.NewAppAPISession(c.config.BaseURL, userID, c.config.AppID,
		c.config.AppVersion, c.config.AppSecret, c.http)
}

func (c *Client) ocs(ctx context.Context, method string, endpoint []string, body any, out any) error {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return ErrUnavailable
		}
	}
	spec := nextcloud.Request{
		Method: method, Segments: append([]string{"ocs", "v2.php", "apps", "app_api"}, endpoint...),
		Query:  url.Values{"format": {"json"}},
		Header: http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}},
		Body:   data, Expected: []int{http.StatusOK}, MaxBytes: 512 << 10,
	}
	resp, err := c.session("").Request(ctx, spec)
	if err != nil {
		return ErrUnavailable
	}
	if err := nextcloud.DecodeOCS(resp.Body, out); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (c *Client) State(ctx context.Context) (bool, error) {
	var state int
	if err := c.ocs(ctx, http.MethodGet, []string{"ex-app", "state"}, nil, &state); err != nil {
		return false, err
	}
	if state != 0 && state != 1 {
		return false, ErrUnavailable
	}
	return state == 1, nil
}

func (c *Client) SetProgress(ctx context.Context, progress int) error {
	if progress < 0 || progress > 100 {
		return ErrConfiguration
	}
	var out json.RawMessage
	return c.ocs(ctx, http.MethodPut, []string{"ex-app", "status"}, map[string]int{"progress": progress}, &out)
}

func (c *Client) RegisterSettings(ctx context.Context, definitions []tool.Definition, resourceURL string) error {
	type option struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	options := make([]option, 0, len(definitions))
	defaults := make(map[string]bool)
	for _, definition := range definitions {
		if !nameOK(definition.Name) {
			return ErrConfiguration
		}
		if _, duplicate := defaults[definition.Name]; duplicate {
			return ErrConfiguration
		}
		defaults[definition.Name] = false
		label := definition.Name
		if definition.App != "" {
			label += " (" + definition.App + ")"
		}
		if definition.ReadOnly {
			label += " — read"
		} else if definition.Destructive {
			label += " — changes or deletes existing data"
		} else {
			label += " — write"
		}
		options = append(options, option{Name: label, Value: definition.Name})
	}
	slices.SortFunc(options, func(a, b option) int { return strings.Compare(a.Value, b.Value) })
	form := map[string]any{
		"id": FormID, "section_type": "admin", "section_id": "declarative_settings",
		"title": "MCP Server", "priority": 10,
		"description": fmt.Sprintf("MCP Server version %s. %d tools available for administrator selection. Enable Nextcloud's OpenID Connect Provider, register your OAuth client, then allow its exact client ID and select tools below. MCP resource URL: %s. See Administration > Overview for setup warnings. Only explicitly allowed OAuth clients and enabled tools can access Nextcloud. Changes apply within two seconds. Reload the tool list in ChatGPT after changing tools.", appinfo.Version(), len(options), resourceURL),
		"fields": []any{map[string]any{
			"id": PolicyKey, "title": "Enabled MCP tools", "type": "multi-checkbox",
			"description": "Select each operation independently. A write tool grants its documented effects, including sending mail or creating public links where stated. Disabled tools cannot be listed or executed. New tools remain disabled until explicitly enabled by an administrator.",
			"default":     defaults, "options": options,
		}, map[string]any{
			"id": ClientIDsKey, "title": "Allowed OAuth client IDs", "type": "text",
			"description": "Comma-separated exact client IDs registered in the Nextcloud OIDC provider. Leave empty to deny all clients. At most 64 IDs, each up to 512 bytes; no duplicates or whitespace inside an ID.",
			"placeholder": "client-id-1, client-id-2", "default": "",
		}},
	}
	var out json.RawMessage
	return c.ocs(ctx, http.MethodPost, []string{"api", "v1", "ui", "settings"}, map[string]any{"formScheme": form}, &out)
}

func (c *Client) UnregisterSettings(ctx context.Context) error {
	var out json.RawMessage
	return c.ocs(ctx, http.MethodDelete, []string{"api", "v1", "ui", "settings"}, map[string]string{"formId": FormID}, &out)
}

// SetSetupChecks opts into Nextcloud 35's authenticated /setup_checks callback.
// It needs no public ExApp route. Only an unsupported HTTP endpoint is optional;
// authentication failures, malformed OCS responses and outages remain errors.
func (c *Client) SetSetupChecks(ctx context.Context, enabled bool) error {
	method := http.MethodDelete
	if enabled {
		method = http.MethodPost
	}
	response, err := c.session("").Request(ctx, nextcloud.Request{
		Method:   method,
		Segments: []string{"ocs", "v2.php", "apps", "app_api", "api", "v1", "setup_check"},
		Query:    url.Values{"format": {"json"}},
		Header:   http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}},
		Body:     []byte("{}"), MaxBytes: 512 << 10,
		Expected: []int{http.StatusOK, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented},
	})
	if err != nil {
		return ErrUnavailable
	}
	if response.Status != http.StatusOK {
		return ErrUnsupported
	}
	var out json.RawMessage
	if nextcloud.DecodeOCS(response.Body, &out) != nil {
		return ErrUnavailable
	}
	return nil
}

// AccessPolicy loads tool and client authorization together. A failed or
// malformed read never returns partial grants; callers must discard stale data.
func (c *Client) AccessPolicy(ctx context.Context) (Policy, error) {
	var raw json.RawMessage
	err := c.ocs(ctx, http.MethodPost, []string{"api", "v1", "ex-app", "config", "get-values"},
		map[string]any{"configKeys": []string{PolicyKey, ClientIDsKey}}, &raw)
	if err != nil {
		return Policy{}, err
	}
	var values []struct {
		Key   string  `json:"configkey"`
		Value *string `json:"configvalue"`
	}
	// v2 rejects duplicate member names in individual rows as well as invalid
	// UTF-8. Missing/null values differ from an intentionally empty client list.
	if jsonv2.Unmarshal(raw, &values) != nil || len(values) > 2 {
		return Policy{}, ErrUnavailable
	}
	result := Policy{Tools: map[string]bool{}, ClientIDs: []string{}}
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value.Key] || value.Value == nil {
			return Policy{}, ErrUnavailable
		}
		seen[value.Key] = true
		switch value.Key {
		case PolicyKey:
			result.Tools, err = decodePolicy(*value.Value)
		case ClientIDsKey:
			result.ClientIDs, err = decodeClientIDs(*value.Value)
		default:
			return Policy{}, ErrUnavailable
		}
		if err != nil {
			return Policy{}, ErrUnavailable
		}
	}
	return result, nil
}

func decodeClientIDs(value string) ([]string, error) {
	if len(value) > maxClientIDs*(maxClientIDBytes+2) {
		return nil, ErrUnavailable
	}
	if strings.TrimSpace(value) == "" {
		return []string{}, nil
	}
	parts := strings.Split(value, ",")
	if len(parts) > maxClientIDs {
		return nil, ErrUnavailable
	}
	ids := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		id := strings.TrimSpace(part)
		if id == "" || len(id) > maxClientIDBytes || seen[id] || strings.ContainsFunc(id, func(r rune) bool {
			return unicode.IsControl(r) || unicode.IsSpace(r)
		}) {
			return nil, ErrUnavailable
		}
		ids = append(ids, id)
		seen[id] = true
	}
	return ids, nil
}

func decodePolicy(value string) (map[string]bool, error) {
	decoder := json.NewDecoder(strings.NewReader(value))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, ErrUnavailable
	}
	result := make(map[string]bool)
	for decoder.More() {
		token, err := decoder.Token()
		key, isString := token.(string)
		if err != nil || !isString || !nameOK(key) || len(result) >= 2048 {
			return nil, ErrUnavailable
		}
		if _, duplicate := result[key]; duplicate {
			return nil, ErrUnavailable
		}
		token, err = decoder.Token()
		allowed, isBool := token.(bool)
		if err != nil || !isBool {
			return nil, ErrUnavailable
		}
		result[key] = allowed
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, ErrUnavailable
	}
	var extra json.RawMessage
	if decoder.Decode(&extra) != io.EOF {
		return nil, ErrUnavailable
	}
	return result, nil
}

func nameOK(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i, char := range name {
		if (char >= 'a' && char <= 'z') || (i > 0 && char >= '0' && char <= '9') || char == '_' {
			continue
		}
		return false
	}
	return true
}
