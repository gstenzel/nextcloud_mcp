package appapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const testSecret = "synthetic-secret-at-least-32-characters"

func testConfig(base string) Config {
	return Config{BaseURL: base, AppID: "nc_mcp", AppVersion: "0.1.0", AppSecret: testSecret}
}

func testClient(t *testing.T, base string, httpClient *http.Client) *Client {
	t.Helper()
	client, err := New(testConfig(base), httpClient)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func envelope() *http.Request {
	r := httptest.NewRequest(http.MethodPost, "https://exapp.example.test/mcp", nil)
	r.Header.Set("Ex-App-Id", "nc_mcp")
	r.Header.Set("Ex-App-Version", "0.1.0")
	r.Header.Set("Authorization-App-Api", base64.StdEncoding.EncodeToString([]byte(":"+testSecret)))
	return r
}

func TestConfigurationAndEnvelope(t *testing.T) {
	t.Parallel()
	c := testClient(t, "https://cloud.example.test/nextcloud/index.php", nil)
	if c.BaseURL() != "https://cloud.example.test/nextcloud" {
		t.Fatal("index.php was not normalized to the installation root")
	}
	for _, base := range []string{"ftp://cloud.test", "https://u:p@cloud.test", "https://cloud.test/?secret=x", "https://cloud.test/#x", "https://cloud.test/a/../b", "https://cloud.test/a/%252e"} {
		if _, err := New(testConfig(base), nil); err != ErrConfiguration {
			t.Errorf("accepted invalid base URL %q", base)
		}
	}
	if err := c.Authenticate(envelope()); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		edit func(*http.Request)
	}{
		{"missing secret", func(r *http.Request) { r.Header.Del("Authorization-App-Api") }},
		{"wrong app", func(r *http.Request) { r.Header.Set("Ex-App-Id", "other_app") }},
		{"missing version", func(r *http.Request) { r.Header.Del("Ex-App-Version") }},
		{"malformed base64", func(r *http.Request) { r.Header.Set("Authorization-App-Api", "%%") }},
		{"wrong secret", func(r *http.Request) {
			r.Header.Set("Authorization-App-Api", base64.StdEncoding.EncodeToString([]byte(":wrong")))
		}},
		{"missing separator", func(r *http.Request) {
			r.Header.Set("Authorization-App-Api", base64.StdEncoding.EncodeToString([]byte(testSecret)))
		}},
		{"duplicate header casing", func(r *http.Request) {
			r.Header["authorization-app-api"] = []string{r.Header.Get("Authorization-App-Api")}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := envelope()
			test.edit(r)
			if err := c.Authenticate(r); err != ErrAuthentication || strings.Contains(err.Error(), testSecret) {
				t.Fatalf("bad envelope was accepted or error exposed credential: %v", err)
			}
		})
	}
}

func TestBearerRequestRequiresEnvelopeAndRejectsAmbiguity(t *testing.T) {
	t.Parallel()
	c := testClient(t, "https://cloud.example.test", nil)
	cases := []struct {
		name, auth, original, want string
		allowed                    bool
	}{
		{"no bearer still reaches OAuth challenge", "", "", "", true},
		{"direct", "Bearer token", "", "Bearer token", true},
		{"socket proxy", "Basic proxy-credential", "Bearer token", "Bearer token", true},
		{"matching", "Bearer token", "Bearer token", "Bearer token", true},
		{"different bearer", "Bearer token-a", "Bearer token-b", "", false},
		{"original basic", "", "Basic abc", "", false},
		{"basic without original", "Basic abc", "", "", false},
		{"empty bearer", "Bearer ", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := envelope()
			r.Header.Set("Cookie", "nextcloud-session=never-forward")
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			if tc.original != "" {
				r.Header.Set("X-Original-Authorization", tc.original)
			}
			clean, err := c.BearerRequest(r)
			if !tc.allowed {
				if err != ErrAuthentication || clean != nil {
					t.Fatal("ambiguous credential accepted")
				}
				return
			}
			if err != nil || clean.Header.Get("Authorization") != tc.want {
				t.Fatalf("unexpected credential normalization: %v", err)
			}
			for _, key := range []string{"Cookie", "X-Original-Authorization", "Ex-App-Id", "Authorization-App-Api"} {
				if clean.Header.Get(key) != "" {
					t.Errorf("trusted envelope or cookie retained: %s", key)
				}
			}
			if r.Header.Get("Cookie") == "" {
				t.Fatal("input request was modified")
			}
		})
	}
	r := envelope()
	r.Header.Del("Authorization-App-Api")
	r.Header.Set("X-Original-Authorization", "Bearer token")
	if _, err := c.BearerRequest(r); err != ErrAuthentication {
		t.Fatal("trusted original bearer accepted without AppAPI envelope")
	}
	r = envelope()
	r.Header["Authorization"] = []string{"Bearer token", "Bearer token"}
	if _, err := c.BearerRequest(r); err != ErrAuthentication {
		t.Fatal("duplicate credential accepted")
	}
}

func writeOCS(t *testing.T, w http.ResponseWriter, data any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"ocs": map[string]any{
		"meta": map[string]any{"status": "ok", "statuscode": 200}, "data": data,
	}}); err != nil {
		t.Error(err)
	}
}

func TestAppAPIStateSettingsAndPolicyProtocol(t *testing.T) {
	t.Parallel()
	registered := map[string]settingsForm{}
	var unregistered []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization-App-Api") != base64.StdEncoding.EncodeToString([]byte(":"+testSecret)) ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Ex-App-Id") != "nc_mcp" ||
			r.Header.Get("Ex-App-Version") != "0.1.0" || r.Header.Get("Aa-Version") != MinimumVersion ||
			r.Header.Get("OCS-APIRequest") != "true" || r.URL.Query().Get("format") != "json" {
			t.Error("wrong AppAPI credential or leaked browser credential")
			w.WriteHeader(401)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /installation/ocs/v2.php/apps/app_api/ex-app/state":
			writeOCS(t, w, 1)
		case "PUT /installation/ocs/v2.php/apps/app_api/ex-app/status":
			var input struct{ Progress int }
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Progress != 100 {
				t.Error("incorrect progress request")
			}
			writeOCS(t, w, []any{})
		case "POST /installation/ocs/v2.php/apps/app_api/api/v1/ui/settings":
			var input struct {
				Form settingsForm `json:"formScheme"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil {
				t.Error("invalid settings request")
			}
			registered[input.Form.ID] = input.Form
			writeOCS(t, w, []any{})
		case "DELETE /installation/ocs/v2.php/apps/app_api/api/v1/ui/settings":
			var input struct {
				FormID string `json:"formId"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.FormID == "" {
				t.Error("incorrect unregister request")
			}
			unregistered = append(unregistered, input.FormID)
			if _, ok := registered[input.FormID]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeOCS(t, w, []any{})
		case "POST /installation/ocs/v2.php/apps/app_api/api/v1/ex-app/config/get-values":
			var input struct {
				Keys []string `json:"configKeys"`
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || !slices.Equal(input.Keys, []string{ClientIDsKey, ToolConfigKey("files_list"), ToolConfigKey("files_write")}) {
				t.Error("incorrect appconfig keys")
			}
			writeOCS(t, w, []map[string]string{{"configkey": ToolConfigKey("files_list"), "configvalue": "1"},
				{"configkey": ToolConfigKey("files_write"), "configvalue": "0"}, {"configkey": ClientIDsKey, "configvalue": "client-1, client-2"}})
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	c := testClient(t, server.URL+"/installation/index.php", server.Client())
	if enabled, err := c.State(t.Context()); err != nil || !enabled {
		t.Fatalf("state: enabled=%v err=%v", enabled, err)
	}
	if err := c.SetProgress(t.Context(), 100); err != nil {
		t.Fatal(err)
	}
	defs := []tool.Definition{
		{Name: "files_list", App: "files", ReadOnly: true},
		{Name: "files_write", App: "files"},
	}
	resource := "https://cloud.example/installation/exapps/nc_mcp/mcp"
	if err := c.RegisterSettings(t.Context(), defs, resource); err != nil {
		t.Fatal(err)
	}
	if len(registered) != 2 {
		t.Fatalf("want two separate forms, got %d", len(registered))
	}
	form := registered[FormID]
	if form.SectionType != "admin" || form.SectionID != "declarative_settings" ||
		form.Title != "MCP Server – General" || !strings.Contains(form.Description, resource) {
		t.Fatal("settings form is missing admin-only setup guidance or canonical resource")
	}
	if !strings.Contains(form.Description, "version "+appinfo.Version()) || !strings.Contains(form.Description, "2 tools available") {
		t.Fatalf("missing build version or accurate catalog count: %s", form.Description)
	}
	if len(form.Fields) != 2 || form.Fields[1].ID != IntegrationTestsKey || form.Fields[1].Default != false ||
		form.Fields[0].ID != ClientIDsKey || form.Fields[0].Type != "text" || form.Fields[0].Default != "" {
		t.Fatal("client allowlist is not a default-deny text field")
	}
	files := registered["permissions_files"]
	if files.SectionType != "admin" || files.Priority >= form.Priority || len(files.Fields) != 2 {
		t.Fatal("files group missing or misordered")
	}
	for i, name := range []string{"files_list", "files_write"} {
		field := files.Fields[i]
		if field.ID != ToolConfigKey(name) || field.Type != "checkbox" || field.Default != false ||
			!strings.Contains(field.Description, name) {
			t.Fatalf("bad checkbox %v", field)
		}
	}
	policy, err := c.AccessPolicy(t.Context(), defs)
	if err != nil || !policy.Tools["files_list"] || policy.Tools["files_write"] || policy.Tools["missing"] || !slices.Equal(policy.ClientIDs, []string{"client-1", "client-2"}) {
		t.Fatalf("incorrect policy decode: %v, %v", policy, err)
	}
	if err := c.UnregisterSettings(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(unregistered) != 9 || unregistered[0] != FormID || !slices.Contains(unregistered, "permissions_files") {
		t.Fatalf("incomplete unregister: %v", unregistered)
	}

}

func TestAppAPIRejectsOCSFailureAndMalformedState(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"ocs":{"meta":{"status":"failure","statuscode":401},"data":1}}`,
		`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":2}}`,
		`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":true}}`,
		`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":null}}`,
		`{"ocs":{"meta":{"statuscode":200},"data":1}}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		c := testClient(t, server.URL, server.Client())
		if state, err := c.State(context.Background()); err != ErrUnavailable || state {
			t.Errorf("malformed or failed state accepted: %s", body)
		}
		server.Close()
	}
}

func TestSetupCheckRegistrationContract(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"supported", 200, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":[]}}`, nil},
		{"missing route", 404, "not found", ErrUnsupported},
		{"missing method", 405, "method not allowed", ErrUnsupported},
		{"not implemented", 501, "not implemented", ErrUnsupported},
		{"unauthenticated", 401, "unauthorized", ErrUnavailable},
		{"forbidden", 403, "forbidden", ErrUnavailable},
		{"outage", 503, "private upstream details", ErrUnavailable},
		{"OCS auth error", 200, `{"ocs":{"meta":{"status":"failure","statuscode":401},"data":[]}}`, ErrUnavailable},
		{"malformed OCS", 200, `{}`, ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var methods []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/ocs/v2.php/apps/app_api/api/v1/setup_check" ||
					r.Header.Get("Authorization-App-Api") == "" || r.Header.Get("Ex-App-Id") != "nc_mcp" ||
					r.Header.Get("Authorization") != "" {
					t.Error("setup-check registration did not use authenticated AppAPI contract")
				}
				methods = append(methods, r.Method)
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			c := testClient(t, server.URL, server.Client())
			for _, enabled := range []bool{true, false} {
				if err := c.SetSetupChecks(t.Context(), enabled); err != test.want {
					t.Fatalf("enabled=%v: got %v, want %v", enabled, err, test.want)
				}
			}
			if !slices.Equal(methods, []string{http.MethodPost, http.MethodDelete}) {
				t.Fatalf("incorrect registration methods: %v", methods)
			}
		})
	}
}

func TestSessionRejectsEmptyOrUnsafeSubject(t *testing.T) {
	t.Parallel()
	c := testClient(t, "https://cloud.example.test", nil)
	for _, user := range []string{"", "admin:other", "../admin", "a/b", "a\x00b"} {
		_, err := c.Session(user).Request(t.Context(), nextcloud.Request{Method: "GET", Segments: []string{"status.php"}, Expected: []int{200}})
		if err != nextcloud.InvalidArgument {
			t.Errorf("invalid subject %q did not fail before request", user)
		}
	}
}

func TestFormIDSurvivesFrontendPrefixStripping(t *testing.T) {
	// Mirrors DeclarativeSection.vue: formId.replace(app + "_", "")
	ids := []string{FormID}
	for _, group := range settingsGroups {
		ids = append(ids, group.id)
	}
	for _, id := range ids {
		if got := strings.Replace(id, "nc_mcp_", "", 1); got != id {
			t.Fatalf("browser would save to form %q, registered is %q", got, id)
		}
	}
}

func TestAccessPolicyMissingAndMalformedConfiguration(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, data  string
		wantTools   int
		wantClients int
		wantError   bool
	}{
		{name: "first startup", data: `[]`},
		{name: "one enabled", data: `[{"configkey":"tool_files_list","configvalue":"1"}]`, wantTools: 1},
		{name: "explicitly disabled", data: `[{"configkey":"tool_files_list","configvalue":"0"}]`, wantTools: 1},
		{name: "PHP false", data: `[{"configkey":"tool_files_list","configvalue":""}]`, wantTools: 1},
		{name: "client but no tools", data: `[{"configkey":"oidc_client_ids","configvalue":"test-client"}]`, wantClients: 1},
		{name: "empty clients", data: `[{"configkey":"oidc_client_ids","configvalue":""}]`},
		{name: "null data", data: `null`, wantError: true},
		{name: "object data", data: `{}`, wantError: true},
		{name: "duplicate rows", data: `[{"configkey":"oidc_client_ids","configvalue":"one"},{"configkey":"oidc_client_ids","configvalue":"two"}]`, wantError: true},
		{name: "duplicate row key", data: `[{"configkey":"tool_files_list","configkey":"oidc_client_ids","configvalue":"client"}]`, wantError: true},
		{name: "unknown key", data: `[{"configkey":"unexpected","configvalue":"client"}]`, wantError: true},
		{name: "old policy not a recognized grant", data: `[{"configkey":"tool_status","configvalue":"{\"files_list\":true}"}]`, wantError: true},
		{name: "missing value", data: `[{"configkey":"oidc_client_ids"}]`, wantError: true},
		{name: "null value", data: `[{"configkey":"oidc_client_ids","configvalue":null}]`, wantError: true},
		{name: "numeric rather than config string", data: `[{"configkey":"tool_files_list","configvalue":1}]`, wantError: true},
		{name: "wrong type", data: `[{"configkey":"oidc_client_ids","configvalue":["client"]}]`, wantError: true},
		{name: "malformed clients invalidate tools", data: `[{"configkey":"tool_files_list","configvalue":"1"},{"configkey":"oidc_client_ids","configvalue":"one,,two"}]`, wantError: true},
		{name: "malformed tools invalidate clients", data: `[{"configkey":"oidc_client_ids","configvalue":"client"},{"configkey":"tool_files_list","configvalue":"true"}]`, wantError: true},
		{name: "noncanonical positive value", data: `[{"configkey":"tool_files_list","configvalue":"2"}]`, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeOCS(t, w, json.RawMessage(tc.data))
			}))
			defer server.Close()
			client := testClient(t, server.URL, server.Client())
			policy, err := client.AccessPolicy(t.Context(), []tool.Definition{{Name: "files_list"}})
			if tc.wantError {
				if err != ErrUnavailable || policy.Tools != nil || policy.ClientIDs != nil {
					t.Fatalf("malformed settings returned partial grants: %+v, %v", policy, err)
				}
				return
			}
			if err != nil || len(policy.Tools) != tc.wantTools || len(policy.ClientIDs) != tc.wantClients || policy.Tools["files_list"] != (tc.name == "one enabled") {
				t.Fatalf("settings: %+v, %v", policy, err)
			}
		})
	}
}

func TestClientAllowlistParsingIsBoundedAndExact(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{"", []string{}},
		{"  ", []string{}},
		{"client-one", []string{"client-one"}},
		{" client-one , client-TWO ", []string{"client-one", "client-TWO"}},
		{"A,a", []string{"A", "a"}},
		{strings.Repeat("a", maxClientIDBytes), []string{strings.Repeat("a", maxClientIDBytes)}},
	} {
		got, err := decodeClientIDs(tc.input)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("valid client IDs not preserved exactly: %v", err)
		}
	}
	for _, input := range []string{
		",", "client,", ",client", "client,,other", "client,client", "client, client ",
		"client one", "client\tone", "client\x00one", "client\u00a0one",
		strings.Repeat("a", maxClientIDBytes+1), strings.Repeat("a,", maxClientIDs) + "b",
		strings.Repeat("a", maxClientIDs*(maxClientIDBytes+2)+1),
	} {
		if got, err := decodeClientIDs(input); err != ErrUnavailable || got != nil {
			t.Error("invalid or duplicate client IDs accepted")
		}
	}
}

func TestSettingsRejectInvalidCatalog(t *testing.T) {
	t.Parallel()
	for _, defs := range [][]tool.Definition{
		{{Name: "files_list"}, {Name: "files_list"}},
		{{Name: "../files"}},
		{{Name: strings.Repeat("a", 60)}}, // tool_ would exceed AppAPI's 64-byte field ID limit
		{{Name: ""}},
	} {
		if _, err := settingsForms(defs, "https://cloud.example/mcp"); err != ErrConfiguration {
			t.Fatalf("invalid catalog was registered: %v", defs)
		}
	}
}

func TestSettingsSortReadThenWriteThenDestructive(t *testing.T) {
	t.Parallel()
	defs := []tool.Definition{
		{Name: "files_delete", Destructive: true},
		{Name: "files_create"},
		{Name: "files_list", ReadOnly: true},
		{Name: "files_stat", ReadOnly: true},
	}
	forms, err := settingsForms(defs, "https://cloud.example/mcp")
	if err != nil || len(forms) != 2 {
		t.Fatalf("forms: %v %v", forms, err)
	}
	want := []string{"files_list", "files_stat", "files_create", "files_delete"}
	for i, field := range forms[1].Fields {
		if field.ID != ToolConfigKey(want[i]) || field.Default != false {
			t.Fatalf("unexpected switch ordering or default: %v", field)
		}
	}
	if !strings.HasPrefix(forms[1].Fields[3].Title, "Write (destructive)") {
		t.Fatal("missing destructive label")
	}
}
