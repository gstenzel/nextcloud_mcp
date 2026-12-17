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

// Existing manual-install deployment with a legacy tool_status value: the
// general form replaces the old UI, each new switch starts off, and OAuth
// client IDs stay intact. Subsequent startups preserve per-tool values.
func TestStartupSettingsSyncPublishesSeparateForms(t *testing.T) {
	t.Parallel()
	var registrations atomic.Int32
	var enabled, granted, grantAll atomic.Bool
	var failNext atomic.Bool
	enabled.Store(true)
	failNext.Store(true)
	defs := definitions()
	const oldGrant = "files_list"
	const clients = "existing-client"
	resource := "https://cloud.example/exapps/nc_mcp/mcp"
	type form struct {
		ID          string
		Title       string
		Description string
		SectionType string `json:"section_type"`
		SectionID   string `json:"section_id"`
		Priority    int
		Fields      []struct {
			ID, Title, Type, Description string
			Default                      json.RawMessage
		}
	}
	forms := map[string]form{}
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
			var input struct {
				Form form `json:"formScheme"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			// Fail partway through the first batch. Retrying must safely
			// replace already registered forms, not duplicate them.
			if input.Form.ID == "permissions_files" && failNext.Swap(false) {
				http.Error(w, "temporary unavailable", http.StatusServiceUnavailable)
				return
			}
			forms[input.Form.ID] = input.Form
		case "POST /ocs/v2.php/apps/app_api/api/v1/ex-app/config/get-values":
			var input struct {
				Keys []string `json:"configKeys"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			stored := map[string]string{
				"tool_status":       `{"files_list":true,"mail_send":true}`,
				appapi.ClientIDsKey: clients,
			}
			if granted.Load() {
				stored[appapi.ToolConfigKey(oldGrant)] = "1"
			}
			if grantAll.Load() {
				for _, def := range defs {
					stored[appapi.ToolConfigKey(def.Name)] = "1"
				}
			}
			rows := []map[string]string{}
			if len(input.Keys) != len(defs)+1 {
				t.Errorf("wrong number of keys: %d", len(input.Keys))
			}
			for _, key := range input.Keys {
				if key == "tool_status" {
					t.Error("legacy policy requested")
				}
				if value, ok := stored[key]; ok {
					rows = append(rows, map[string]string{"configkey": key, "configvalue": value})
				}
			}
			data = rows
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
	newService := func() *Service {
		t.Helper()
		s, err := New(t.Context(), config, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := newService()
	if err := s.syncSettingsOnce(t.Context()); err == nil || s.settingsSynced {
		t.Fatal("partial registration marked synced")
	}
	s.SyncSettings(t.Context())
	attempts := registrations.Load()
	s.SyncSettings(t.Context())
	if !s.settingsSynced || registrations.Load() != attempts || len(forms) != 9 {
		t.Fatal("registration did not recover or was duplicated")
	}
	names := map[string]bool{}
	catalog := map[string]int{"permissions_mail": 27, "permissions_files": 14, "permissions_sharing": 7,
		"permissions_calendar": 11, "permissions_tasks": 12, "permissions_collectives": 12, "permissions_search": 4, "permissions_system": 1}
	general := forms[appapi.FormID]
	if !strings.Contains(general.Description, appinfo.Version()) ||
		!strings.Contains(general.Description, fmt.Sprintf("%d tools available", len(defs))) ||
		len(general.Fields) != 2 || general.Fields[0].ID != appapi.ClientIDsKey ||
		general.Fields[1].ID != appapi.IntegrationTestsKey || general.Fields[1].Type != "checkbox" || string(general.Fields[1].Default) != "false" {
		t.Fatal("general form is missing version/count/OAuth or contains legacy field")
	}
	for id, n := range catalog {
		f := forms[id]
		if f.SectionType != "admin" || f.SectionID != "declarative_settings" || f.Priority >= general.Priority || len(f.Fields) != n {
			t.Fatalf("wrong group %s: %v", id, f)
		}
		for _, field := range f.Fields {
			if field.Type != "checkbox" || string(field.Default) != "false" || names[field.ID] || len(field.ID) > 64 {
				t.Fatalf("bad or duplicate checkbox: %v", field)
			}
			names[field.ID] = true
		}
	}
	for _, def := range defs {
		if !names[appapi.ToolConfigKey(def.Name)] {
			t.Fatalf("missing %s", def.Name)
		}
	}
	if len(names) != len(defs) {
		t.Fatalf("wrong count: %d", len(names))
	}
	if err := s.policy.requireClient(t.Context(), clients); err != nil {
		t.Fatal("client ID lost", err)
	}
	if len(s.policy.state.Load().enabled) != 0 {
		t.Fatal("legacy grants must not enable new switches")
	}

	granted.Store(true)
	restarted := newService()
	restarted.SyncSettings(t.Context())
	if err := restarted.policy.require(t.Context(), oldGrant, clients); err != nil {
		t.Fatal("new tool grant did not survive restart", err)
	}
	if len(restarted.policy.state.Load().enabled) != 1 {
		t.Fatal("unexpected grants")
	}
	grantAll.Store(true)
	all := newService()
	if err := all.policy.requireClient(t.Context(), clients); err != nil {
		t.Fatal(err)
	}
	if got := len(all.policy.state.Load().enabled); got != len(defs) {
		t.Fatalf("all individually enabled tools: got %d want %d", got, len(defs))
	}
	for _, def := range defs {
		if err := all.policy.require(t.Context(), def.Name, clients); err != nil {
			t.Fatalf("admin grant not respected: %s: %v", def.Name, err)
		}
	}
	// A disabled installation must not register the forms at startup.
	enabled.Store(false)
	count := registrations.Load()
	disabled := newService()
	disabled.SyncSettings(t.Context())
	if registrations.Load() != count || disabled.settingsSynced {
		t.Fatal("registered forms for disabled app")
	}
}
