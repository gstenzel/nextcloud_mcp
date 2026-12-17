package appapi

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/appinfo"
	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const toolKeyPrefix = "tool_"

const IntegrationTestsKey = "integration_tests_enabled"

// ToolConfigKey is the durable Nextcloud AppConfig key for an individual tool.
// The legacy tool_status JSON map is deliberately not consulted: an upgrade
// from that layout requires the admin to select the permitted tools again.
func ToolConfigKey(name string) string { return toolKeyPrefix + name }

type settingsGroup struct {
	prefix, id, title string
}

// Nextcloud sorts priority in descending order. Use stable form IDs so
// re-registering on container startup replaces existing forms rather than
// creating duplicates. The system group also accepts future uncategorized tools.
var settingsGroups = []settingsGroup{
	{"mail", "permissions_mail", "Mail"},
	{"files", "permissions_files", "Files"},
	{"shares", "permissions_sharing", "Sharing"},
	{"calendar", "permissions_calendar", "Calendar"},
	{"tasks", "permissions_tasks", "Tasks"},
	{"collectives", "permissions_collectives", "Collectives"},
	{"search", "permissions_search", "Search"},
	{"nextcloud", "permissions_system", "System"},
}

type settingField struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	Default     any    `json:"default"`
	Placeholder string `json:"placeholder,omitempty"`
}
type settingsForm struct {
	DocURL      string         `json:"doc_url,omitempty"`
	ID          string         `json:"id"`
	SectionType string         `json:"section_type"`
	SectionID   string         `json:"section_id"`
	Title       string         `json:"title"`
	Priority    int            `json:"priority"`
	Description string         `json:"description"`
	Fields      []settingField `json:"fields"`
}

func adminForm(id, title, description string, priority int, fields []settingField) settingsForm {
	return settingsForm{ID: id, SectionType: "admin", SectionID: "declarative_settings",
		Title: title, Priority: priority, Description: description, Fields: fields}
}

// AppAPI limits stored field IDs to 64 bytes. Validate before registering
// anything or reading any grants, including duplicate or ambiguous keys.
func policyKeys(defs []tool.Definition) ([]string, map[string]string, error) {
	names := make(map[string]string, len(defs))
	keys := []string{ClientIDsKey}
	for _, def := range defs {
		key := ToolConfigKey(def.Name)
		if !nameOK(def.Name) || len(key) > 64 || key == ClientIDsKey {
			return nil, nil, ErrConfiguration
		}
		if _, exists := names[key]; exists {
			return nil, nil, ErrConfiguration
		}
		names[key] = def.Name
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys, names, nil
}

func toolGroup(name string) int {
	prefix, _, _ := strings.Cut(name, "_")
	for i, group := range settingsGroups {
		if group.prefix == prefix {
			return i
		}
	}
	return len(settingsGroups) - 1
}

func toolEffect(def tool.Definition) int {
	if def.ReadOnly {
		return 0
	}
	if def.Destructive {
		return 2
	}
	return 1
}

// Most names translate directly into concise UI labels. Override ambiguous
// collection-level verbs and acronyms; the exact MCP name remains in the hint.
var friendlyToolNames = map[string]string{
	"calendar_create":           "Create calendar",
	"calendar_list":             "List calendars",
	"calendar_update":           "Update calendar settings",
	"calendar_freebusy":         "Query busy intervals",
	"calendar_list_occurrences": "List event occurrences",
	"collectives_list":          "List collectives",
	"files_copy":                "Copy file",
	"files_create":              "Create file",
	"files_delete":              "Delete file",
	"files_list":                "List folder contents",
	"files_move":                "Move file",
	"files_search":              "Search files",
	"files_stat":                "Get file metadata",
	"files_update":              "Replace file content",
	"mail_send":                 "Send mail",
	"mail_list_outbox":          "List outgoing messages",
	"mail_get_outbox":           "Get outgoing message status",
	"mail_set_flags":            "Set message flags",
	"nextcloud_capabilities":    "Read Nextcloud capabilities",
	"search_query":              "Search files via unified search",
	"search_query_app":          "Search app content",
	"search_list_providers":     "List file search providers",
	"shares_create":             "Create local share",
	"shares_create_link":        "Create public link",
	"shares_delete":             "Remove share",
	"shares_get":                "Get share details",
	"shares_list":               "List shares",
	"shares_update":             "Update share permissions",
	"tasks_complete":            "Complete or reopen task",
	"tasks_create":              "Create task",
	"tasks_delete":              "Delete task",
	"tasks_get":                 "Get task details",
	"tasks_list":                "List tasks",
	"tasks_list_lists":          "List task lists",
	"tasks_move":                "Move task",
	"tasks_update":              "Update task",
	"tasks_set_parent":          "Set parent task",
}

func toolField(def tool.Definition) settingField {
	title := friendlyToolNames[def.Name]
	if title == "" {
		_, suffix, ok := strings.Cut(def.Name, "_")
		if !ok || suffix == "" {
			suffix = def.Name
		}
		title = strings.ReplaceAll(suffix, "_", " ")
		// Validated names are non-empty lowercase ASCII.
		title = strings.ToUpper(title[:1]) + title[1:]
	}
	effect := [...]string{"Read", "Write", "Write (destructive)"}[toolEffect(def)]
	return settingField{ID: ToolConfigKey(def.Name), Title: effect + " · " + title,
		Type: "checkbox", Default: false, Description: def.Name + " — " + def.Description}
}

func settingsForms(defs []tool.Definition, resourceURL string) ([]settingsForm, error) {
	if _, _, err := policyKeys(defs); err != nil {
		return nil, err
	}
	// Reuse the legacy form ID so the old multi-checkbox disappears on upgrade.
	// Keeping oidc_client_ids at the same field ID preserves client access.
	forms := []settingsForm{adminForm(FormID, "MCP Server – General",
		fmt.Sprintf("MCP Server version %s. %d tools available for administrator selection. Enable Nextcloud's OpenID Connect Provider and allow the exact OAuth client IDs below. MCP resource URL: %s. See Administration > Overview for setup warnings. Select tools individually in the following sections. Only explicitly allowed OAuth clients and enabled tools can access Nextcloud. Changes apply within two seconds. Reload the tool list in ChatGPT after changing tools. Upgrading from the old combined list? Select your tools again; the old list is not used.", appinfo.Version(), len(defs), resourceURL),
		100, []settingField{{ID: ClientIDsKey, Title: "Allowed OAuth client IDs", Type: "text",
			Description: "Comma-separated exact client IDs registered in the Nextcloud OIDC provider. Leave empty to deny all clients. At most 64 IDs, each up to 512 bytes; no duplicates or whitespace inside an ID.",
			Placeholder: "client-id-1, client-id-2", Default: ""},
			{ID: IntegrationTestsKey, Title: "Enable admin integration tests", Type: "checkbox", Default: false,
				Description: "Opt-in live tests using the signed-in administrator account, including disabled tools. Open " + strings.TrimSuffix(resourceURL, "/mcp") + "/integration-tests.html after saving. Creates isolated test resources; no mail is sent."}})}
	forms[0].DocURL = strings.TrimSuffix(resourceURL, "/mcp") + "/integration-tests.html"
	buckets := make([][]tool.Definition, len(settingsGroups))
	for _, def := range defs {
		i := toolGroup(def.Name)
		buckets[i] = append(buckets[i], def)
	}
	for i, group := range settingsGroups {
		items := buckets[i]
		if len(items) == 0 {
			continue
		}
		slices.SortFunc(items, func(a, b tool.Definition) int {
			if order := toolEffect(a) - toolEffect(b); order != 0 {
				return order
			}
			return strings.Compare(a.Name, b.Name)
		})
		fields := make([]settingField, 0, len(items))
		reads := 0
		for _, def := range items {
			if def.ReadOnly {
				reads++
			}
			fields = append(fields, toolField(def))
		}
		forms = append(forms, adminForm(group.id, "MCP Server – "+group.title,
			fmt.Sprintf("%d read-only · %d write tools. Each switch grants only the named operation. Write tools may change data or have external effects as described. All new tools are off by default.", reads, len(items)-reads),
			90-i, fields))
	}
	return forms, nil
}

func (c *Client) RegisterSettings(ctx context.Context, defs []tool.Definition, resourceURL string) error {
	forms, err := settingsForms(defs, resourceURL)
	if err != nil {
		return err
	}
	for _, form := range forms {
		var out json.RawMessage
		if err := c.ocs(ctx, http.MethodPost, []string{"api", "v1", "ui", "settings"}, map[string]any{"formScheme": form}, &out); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) UnregisterSettings(ctx context.Context) error {
	// All possible form IDs, even if an earlier registration failed partway.
	// A missing form is already unregistered; retain errors from other calls.
	ids := []string{FormID}
	for _, group := range settingsGroups {
		ids = append(ids, group.id)
	}
	var result error
	for _, id := range ids {
		result = errors.Join(result, c.unregisterForm(ctx, id))
	}
	return result
}

func (c *Client) unregisterForm(ctx context.Context, id string) error {
	body, err := json.Marshal(map[string]string{"formId": id})
	if err != nil {
		return ErrUnavailable
	}
	resp, err := c.session("").Request(ctx, nextcloud.Request{
		Method: http.MethodDelete, Segments: []string{"ocs", "v2.php", "apps", "app_api", "api", "v1", "ui", "settings"},
		Query: url.Values{"format": {"json"}}, Header: http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}},
		Body: body, Expected: []int{http.StatusOK, http.StatusNotFound}, MaxBytes: 512 << 10,
	})
	if err != nil {
		return ErrUnavailable
	}
	if resp.Status == http.StatusNotFound {
		return nil
	}
	var out json.RawMessage
	if nextcloud.DecodeOCS(resp.Body, &out) != nil {
		return ErrUnavailable
	}
	return nil
}

// AccessPolicy loads every known individual switch and client authorization in
// one AppAPI request. Missing keys deny access. Unknown or invalid values fail
// closed, with no fallback to the legacy multi-checkbox settings.
func (c *Client) AccessPolicy(ctx context.Context, defs []tool.Definition) (Policy, error) {
	keys, names, err := policyKeys(defs)
	if err != nil {
		return Policy{}, err
	}
	var raw json.RawMessage
	if err := c.ocs(ctx, http.MethodPost, []string{"api", "v1", "ex-app", "config", "get-values"}, map[string]any{"configKeys": keys}, &raw); err != nil {
		return Policy{}, err
	}
	var values []struct {
		Key   string  `json:"configkey"`
		Value *string `json:"configvalue"`
	}
	if jsonv2.Unmarshal(raw, &values) != nil || values == nil || len(values) > len(keys) {
		return Policy{}, ErrUnavailable
	}
	result := Policy{Tools: map[string]bool{}, ClientIDs: []string{}}
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value.Key] || value.Value == nil {
			return Policy{}, ErrUnavailable
		}
		seen[value.Key] = true
		if value.Key == ClientIDsKey {
			result.ClientIDs, err = decodeClientIDs(*value.Value)
			if err != nil {
				return Policy{}, ErrUnavailable
			}
			continue
		}
		name, ok := names[value.Key]
		if !ok {
			return Policy{}, ErrUnavailable
		}
		// Nextcloud 35 DeclarativeSection.vue submits +value (numeric 0/1);
		// AppAPI's ExAppConfigService stringifies it. Empty is also false
		// for PHP boolean false or an unreadable stored value.
		switch *value.Value {
		case "1":
			result.Tools[name] = true
		case "", "0":
			result.Tools[name] = false
		default:
			return Policy{}, ErrUnavailable
		}
	}
	return result, nil
}

// IntegrationTestsEnabled is independent of the public MCP tool policy.
func (c *Client) IntegrationTestsEnabled(ctx context.Context) (bool, error) {
	var raw json.RawMessage
	if err := c.ocs(ctx, http.MethodPost, []string{"api", "v1", "ex-app", "config", "get-values"}, map[string]any{"configKeys": []string{IntegrationTestsKey}}, &raw); err != nil {
		return false, err
	}
	var rows []struct {
		Key   string  `json:"configkey"`
		Value *string `json:"configvalue"`
	}
	if jsonv2.Unmarshal(raw, &rows) != nil || rows == nil || len(rows) > 1 {
		return false, ErrUnavailable
	}
	if len(rows) == 0 {
		return false, nil
	}
	if rows[0].Key != IntegrationTestsKey || rows[0].Value == nil {
		return false, ErrUnavailable
	}
	switch *rows[0].Value {
	case "1":
		return true, nil
	case "", "0":
		return false, nil
	default:
		return false, ErrUnavailable
	}
}
