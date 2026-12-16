package app

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/appapi"
	"github.com/gstenzel/nextcloud_mcp/internal/identity"
)

// Simulate an existing, enabled manual-install ExApp whose old UI registration
// and previous grants survived the deployment. The startup path must replace
// only the form schema and must offer every tool, without an enable callback
// or a configured OIDC provider.
func TestStartupSettingsSyncPreservesGrantsAndPublishesFullCatalog(t *testing.T) {
	t.Parallel()
	var registrations atomic.Int32
	var enabled atomic.Bool
	var failing atomic.Bool
	enabled.Store(true)
	failing.Store(true)
	defs := definitions()
	const oldGrant = "files_list"
	const clients = "existing-client"
	const oldPolicy = `{"files_list":true}`
	resource := "https://cloud.example/exapps/nc_mcp/mcp"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any = []any{}
		switch r.Method + " " + r.URL.Path {
		case "GET /ocs/v2.php/apps/app_api/ex-app/state":
			data = 0
			if enabled.Load() {
				data = 1
			}
		case "POST /ocs/v2.php/apps/app_api/api/v1/ui/settings":
			registrations.Add(1)
			if failing.Load() {
				http.Error(w, "temporary unavailable", http.StatusServiceUnavailable)
				return
			}
			var input struct {
				Form struct {
					ID          string
					Description string
					Fields      []struct {
						ID      string
						Default json.RawMessage
						Options []struct{ Name, Value string }
					}
				} `json:"formScheme"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad fixture request", http.StatusBadRequest)
				return
			}
			form := input.Form
			if form.ID != appapi.FormID || !strings.Contains(form.Description, appinfo.Version()) ||
				!strings.Contains(form.Description, fmt.Sprintf("%d tools available", len(defs))) ||
				len(form.Fields) != 2 || form.Fields[0].ID != appapi.PolicyKey || form.Fields[1].ID != appapi.ClientIDsKey {
				t.Errorf("wrong registered schema: %v", form)
				break
			}
			field := form.Fields[0]
			var defaults map[string]bool
			if err := json.Unmarshal(field.Default, &defaults); err != nil {
				t.Error(err)
			}
			names := map[string]bool{}
			for _, option := range field.Options {
				if names[option.Value] {
					t.Errorf("duplicate %s", option.Value)
				}
				names[option.Value] = true
			}
			if len(names) != len(defs) || len(defaults) != len(defs) {
				t.Errorf("incomplete schema: %d options, %d defaults", len(names), len(defaults))
			}
			for _, def := range defs {
				value, ok := defaults[def.Name]
				if !names[def.Name] || !ok || value {
					t.Errorf("missing or default-on tool: %s", def.Name)
				}
			}
		case "POST /ocs/v2.php/apps/app_api/api/v1/ex-app/config/get-values":
			data = []map[string]string{{"configkey": appapi.PolicyKey, "configvalue": oldPolicy}, {"configkey": appapi.ClientIDsKey, "configvalue": clients}}
		default:
			t.Errorf("startup sync must not change config or require OIDC, got %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ocs": map[string]any{"meta": map[string]any{"statuscode": 200, "status": "ok"}, "data": data}})
	}))
	defer backend.Close()
	config := Config{AppAPI: appapi.Config{BaseURL: backend.URL, AppID: "nc_mcp", AppVersion: "0.1.0", AppSecret: "fixture-secret-which-is-at-least-thirty-two-characters"},
		Identity: identity.Config{Issuer: backend.URL, Audience: resource, MetadataURL: strings.TrimSuffix(resource, "/mcp") + "/oauth-protected-resource"}, ResourceURL: resource}
	s, err := New(t.Context(), config, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.syncSettingsOnce(t.Context()); err == nil || s.settingsSynced {
		t.Fatal("failed registration incorrectly marked synced")
	}
	failing.Store(false)
	s.SyncSettings(t.Context())
	s.SyncSettings(t.Context())
	if registrations.Load() != 2 || !s.settingsSynced {
		t.Fatal("registration did not recover or was repeated")
	}
	if err := s.policy.require(t.Context(), oldGrant, clients); err != nil {
		t.Fatal(err)
	}
	snapshot := s.policy.state.Load()
	if len(snapshot.enabled) != 1 || !snapshot.enabled[oldGrant] {
		t.Fatal("old permission not preserved")
	}
	for _, def := range defs {
		if def.Name != oldGrant && s.policy.allowed(snapshot, def.Name) {
			t.Fatalf("new tool enabled without admin consent: %s", def.Name)
		}
	}
	enabled.Store(false)
	disabled, err := New(t.Context(), config, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	disabled.SyncSettings(t.Context())
	if registrations.Load() != 2 || disabled.settingsSynced {
		t.Fatal("registered settings for disabled app")
	}
}
