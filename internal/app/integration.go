package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

// The only HTTP entry point is the opt-in ADMIN route. The runner is not an
// MCP HTTP endpoint and never accepts arbitrary tool names or arguments.
type integrationState struct {
	mu                       sync.Mutex
	owner, token, tokenOwner string
	expires                  time.Time
	running                  bool
	report                   integrationReport
}

type integrationRow struct {
	Name, Status, Detail string
}
type integrationReport struct {
	ID, Error string
	Rows      []integrationRow
}

func (s *Service) integrationAllowed(ctx context.Context, user string) error {
	if user == "" || !s.policy.gate.Load().enabled {
		return nextcloud.Forbidden
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	enabled, err := s.appapi.IntegrationTestsEnabled(ctx)
	if err != nil || !enabled {
		return nextcloud.Forbidden
	}
	enabled, err = s.appapi.State(ctx)
	if err != nil || !enabled {
		return nextcloud.Forbidden
	}
	session := s.appapi.Session(user)
	resp, err := session.Request(ctx, nextcloud.Request{
		Method: http.MethodGet, Segments: []string{"ocs", "v2.php", "cloud", "user"},
		Query: url.Values{"format": {"json"}}, Header: http.Header{"Accept": {"application/json"}},
		Expected: []int{http.StatusOK}, MaxBytes: 128 << 10,
	})
	var account struct {
		ID     string   `json:"id"`
		Groups []string `json:"groups"`
	}
	if err != nil || nextcloud.DecodeOCS(resp.Body, &account) != nil || account.ID != user {
		return nextcloud.Forbidden
	}
	for _, group := range account.Groups {
		if group == "admin" && s.policy.gate.Load().enabled {
			return nil
		}
	}
	return nextcloud.Forbidden
}

func integrationID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Never expose live data, credentials, or raw upstream errors in reports.
var integrationPage = template.Must(template.New("integration").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="referrer" content="same-origin"><title>MCP integration tests</title>
{{if .Running}}<meta http-equiv="refresh" content="5">{{end}}</head><body>
<h1>MCP integration tests</h1>
<p>Tests run as your Nextcloud administrator account, including disabled MCP tools.
No mail is sent; mutation scenarios target synthetic resources only. Synthetic resources use the run ID;
some empty folders, calendars, or trashed drafts may remain. Do not edit these resources during a run.</p>
{{if .Running}}<p>A test run is in progress. This page refreshes automatically.</p>
{{else}}<form method="post"><input type="hidden" name="token" value="{{.Token}}">
<button type="submit">Run integration tests</button></form>{{end}}
{{if .Report.ID}}<h2>{{.Report.ID}}</h2>{{if .Report.Error}}<p>{{.Report.Error}}</p>{{end}}
<table><thead><tr><th>Tool</th><th>Result</th><th>Details</th></tr></thead><tbody>
{{range .Report.Rows}}<tr><td>{{.Name}}</td><td>{{.Status}}</td><td>{{.Detail}}</td></tr>{{end}}
</tbody></table>{{end}}</body></html>`))

func (s *Service) integrationTests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	user, err := s.appapi.AuthenticatedUser(r)
	if err != nil || s.integrationAllowed(r.Context(), user) != nil {
		http.NotFound(w, r)
		return
	}
	state := &s.integration
	// Separate CSRF protection is required because the legacy AppAPI proxy is
	// NoCSRFRequired. Both exact browser Origin and one-time per-user nonce
	// are mandatory. Never use a proxy-supplied UID outside the verified envelope.
	if r.Method == http.MethodPost {
		if r.Header.Get("Origin") != s.origin {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if r.ParseForm() != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		state.mu.Lock()
		token := r.PostForm.Get("token")
		if state.tokenOwner != user || token == "" || time.Now().After(state.expires) ||
			subtle.ConstantTimeCompare([]byte(token), []byte(state.token)) != 1 {
			state.mu.Unlock()
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		state.token = ""
		if state.running {
			state.mu.Unlock()
			http.Error(w, "test already running", http.StatusConflict)
			return
		}
		id := "MCP-E2E-" + integrationID()
		state.running, state.owner, state.report = true, user, integrationReport{ID: id}
		state.mu.Unlock()
		go s.runIntegration(user, id)
		// Avoid replaying the POST on polling/refresh. Relative redirect
		// remains inside either the HaRP or PHP proxy prefix.
		w.Header().Set("Location", "integration-tests.html")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	state.mu.Lock()
	view := struct {
		Token   string
		Running bool
		Report  integrationReport
	}{Running: state.running}
	if !state.running {
		state.token, state.tokenOwner, state.expires = integrationID(), user, time.Now().Add(5*time.Minute)
		view.Token = state.token
	}
	if state.owner == user {
		view.Report = state.report
	}
	state.mu.Unlock()
	var body bytes.Buffer
	if integrationPage.Execute(&body, view) != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The global no-referrer policy causes browser form POSTs to carry Origin: null.
	// Keep the exception scoped to the authorized test page; never relax CSRF checks.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	_, _ = w.Write(body.Bytes())
}

func (s *Service) runIntegration(user, id string) {
	report := integrationReport{ID: id}
	defer func() {
		if recover() != nil {
			report.Error = "Internal test runner error; inspect synthetic resources manually."
		}
		s.integration.mu.Lock()
		s.integration.running = false
		s.integration.report = report
		s.integration.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	report = s.runtime.integrationRun(ctx, user, id, func(ctx context.Context) error {
		return s.integrationAllowed(ctx, user)
	})
}

type integrationArgs = map[string]any

type integrationSuite struct {
	ctx            context.Context
	client         *mcp.ClientSession
	id             string
	fileRoot       bool
	lastDiagnostic string
	rows           map[string]integrationRow
}

func (r *mcpRuntime) integrationServer(user string, authorize func(context.Context) error) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "nc-mcp-integration", Version: appinfo.Version()}, nil)
	server.AddReceivingMiddleware(r.logMethods)
	for _, item := range r.tools {
		def := item.definition
		server.AddTool(&mcp.Tool{Name: def.Name, Description: def.Description, InputSchema: def.InputSchema, OutputSchema: def.OutputSchema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return r.callAs(ctx, item, req.Params.Arguments, identity.Principal{Account: user}, authorize), nil
			})
	}
	return server
}

func (r *mcpRuntime) integrationRun(ctx context.Context, user, id string, authorize func(context.Context) error) integrationReport {
	report := integrationReport{ID: id}
	suite := &integrationSuite{ctx: ctx, id: id, rows: map[string]integrationRow{}}
	for _, item := range r.tools {
		suite.rows[item.definition.Name] = integrationRow{item.definition.Name, "SKIP", "No safe fixture or prerequisite unavailable."}
	}
	finish := func() integrationReport {
		for _, row := range suite.rows {
			report.Rows = append(report.Rows, row)
		}
		sort.Slice(report.Rows, func(i, j int) bool { return report.Rows[i].Name < report.Rows[j].Name })
		return report
	}
	server := r.integrationServer(user, authorize)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		report.Error = "MCP server connection failed."
		return finish()
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "nc-mcp-integration-client", Version: appinfo.Version()}, nil)
	suite.client, err = client.Connect(ctx, clientTransport, nil)
	if err != nil {
		report.Error = "MCP client connection failed."
		return finish()
	}
	defer suite.client.Close()
	// Verify catalog discovery, including publicly disabled tools, before writes.
	listed := map[string]bool{}
	for tool, err := range suite.client.Tools(ctx, nil) {
		if err != nil {
			report.Error = "MCP tool discovery failed."
			return finish()
		}
		listed[tool.Name] = true
	}
	if len(listed) != len(r.tools) {
		report.Error = "MCP tool discovery count mismatch."
		return finish()
	}
	for name := range suite.rows {
		if !listed[name] {
			report.Error = "MCP tool discovery mismatch."
			return finish()
		}
	}
	suite.call("nextcloud_capabilities", integrationArgs{})
	suite.files()
	suite.tasks()
	suite.calendars()
	suite.reads()
	suite.mail()
	if ctx.Err() != nil {
		report.Error = "Run timed out; inspect synthetic resources manually."
	}
	return finish()
}

func (s *integrationSuite) record(name, status, detail string) {
	old := s.rows[name]
	if old.Status == "FAIL" || (old.Status == "PASS" && status == "SKIP") {
		return
	}
	s.rows[name] = integrationRow{name, status, detail}
}

func (s *integrationSuite) check(name string, ok bool, description string) {
	if !ok {
		s.record(name, "FAIL", description)
	}
}

// A successful transport/handler response is necessary but not sufficient
// for mutating workflows: the scenarios below also read and assert state.
func (s *integrationSuite) invoke(name string, args integrationArgs) (integrationArgs, string) {
	s.lastDiagnostic = ""
	res, err := s.client.CallTool(s.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res == nil {
		return nil, "MCP protocol error"
	}
	if res.IsError {
		for _, content := range res.Content {
			if t, ok := content.(*mcp.TextContent); ok {
				code, _, _ := strings.Cut(t.Text, ":")
				switch code {
				case "invalid_argument", "not_found", "forbidden", "conflict", "rate_limited", "reconnect_required", "unsupported", "size_limit", "upstream_unavailable":
					// toolError only emits explicitly safe domain diagnostics.
					s.lastDiagnostic = t.Text
					return nil, code
				}
			}
		}
		return nil, "tool error"
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return nil, "invalid structured content"
	}
	var out integrationArgs
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return nil, "invalid structured content"
	}
	return out, ""
}

func (s *integrationSuite) call(name string, args integrationArgs, stage ...string) integrationArgs {
	out, code := s.invoke(name, args)
	if code != "" {
		detail := code
		if s.lastDiagnostic != "" {
			detail = s.lastDiagnostic
		}
		if len(stage) > 0 {
			detail = stage[0] + ": " + detail
		}
		s.record(name, "FAIL", detail)
		return nil
	}
	s.record(name, "PASS", "MCP call and response schema passed.")
	return out
}

func field(obj integrationArgs, key string) string {
	str, _ := obj[key].(string)
	return str
}
func object(obj integrationArgs, key string) integrationArgs {
	out, _ := obj[key].(map[string]any)
	return out
}
func items(obj integrationArgs) []integrationArgs {
	var out []integrationArgs
	arr, _ := obj["items"].([]any)
	for _, v := range arr {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
func first(obj integrationArgs) integrationArgs {
	for _, x := range items(obj) {
		return x
	}
	return nil
}
