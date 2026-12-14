package search

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

type appProvider struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	AppID   string            `json:"appId"`
	Filters map[string]string `json:"filters"`
}

type appProviderResult struct {
	Items     []appProvider `json:"items"`
	Truncated bool          `json:"truncated"`
}

type appEntry struct {
	ProviderID string            `json:"provider_id"`
	Title      string            `json:"title"`
	Subline    string            `json:"subline,omitempty"`
	URL        string            `json:"url,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

type appQueryResult struct {
	Items       []appEntry `json:"items"`
	NextCursor  string     `json:"next_cursor,omitempty"`
	IsPaginated bool       `json:"is_paginated"`
	Truncated   bool       `json:"truncated"`
}

// Nextcloud's SearchResultEntry serializes its default PHP attributes array as
// []; populated attributes are an object. Preserve both native representations
// without accepting arbitrary nonempty arrays or scalar payloads.
type rawAttributes map[string]json.RawMessage

func (a *rawAttributes) UnmarshalJSON(data []byte) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err == nil {
		*a = object
		return nil
	}
	var array []json.RawMessage
	if err := json.Unmarshal(data, &array); err == nil && len(array) == 0 {
		*a = map[string]json.RawMessage{}
		return nil
	}
	return nextcloud.Unavailable
}

// AppDefinitions is a separately enabled, broader search surface. Existing
// files-only grants keep their original meaning.
func AppDefinitions() []tool.Definition {
	defs := []tool.Definition{
		tool.New(tool.Definition{Name: "search_list_app_providers", App: "Search", Description: "List installed app search providers accessible to this account. This is broader than files-only search.", ReadOnly: true, Idempotent: true}, listAppProviders),
		tool.New(tool.Definition{Name: "search_query_app", App: "Search", Description: "Search one discovered app provider across this account's accessible content. Cursors are opaque; reuse them only for the same provider and query.", ReadOnly: true, Idempotent: true}, queryApp),
	}
	p := defs[1].InputSchema.Properties
	p["provider_id"].Pattern = "^[A-Za-z0-9_-]{1,128}$"
	p["query"].MinLength, p["query"].MaxLength = new(1), new(512)
	p["limit"].Minimum, p["limit"].Maximum = new(1.0), new(100.0)
	p["cursor"].MaxLength = new(1024)
	return defs
}

func providerID(id string) bool {
	if len(id) == 0 || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func listAppProviders(ctx context.Context, s *nextcloud.Session, _ struct{}) (appProviderResult, error) {
	var raw []appProvider
	if err := getOCS(ctx, s, providersPath, nil, &raw); err != nil {
		return appProviderResult{}, err
	}
	if raw == nil {
		return appProviderResult{}, nextcloud.Unavailable
	}
	out := appProviderResult{Items: []appProvider{}, Truncated: len(raw) > 100}
	seen := map[string]bool{}
	for _, p := range raw[:min(100, len(raw))] {
		if !providerID(p.ID) || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		p.Name = boundedLabel(p.Name, 256)
		p.AppID = boundedLabel(p.AppID, 128)
		if p.Name == "" {
			return appProviderResult{}, nextcloud.Unavailable
		}
		filters := map[string]string{}
		for key, kind := range p.Filters {
			if providerID(key) && len(filters) < 32 {
				filters[key] = boundedLabel(kind, 64)
			}
		}
		p.Filters = filters
		out.Items = append(out.Items, p)
	}
	return out, nil
}

func queryApp(ctx context.Context, s *nextcloud.Session, in queryInput) (appQueryResult, error) {
	term := strings.TrimSpace(in.Query)
	if !providerID(in.ProviderID) || term == "" || len(term) > 512 || strings.ContainsFunc(term, unicode.IsControl) || len(in.Cursor) > 1024 || strings.ContainsFunc(in.Cursor, unicode.IsControl) {
		return appQueryResult{}, nextcloud.InvalidArgument
	}
	limit := 20
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > 100 {
		return appQueryResult{}, nextcloud.InvalidArgument
	}
	providers, err := listAppProviders(ctx, s, struct{}{})
	if err != nil {
		return appQueryResult{}, err
	}
	found := false
	for _, p := range providers.Items {
		if p.ID == in.ProviderID {
			found = true
			break
		}
	}
	if !found {
		return appQueryResult{}, nextcloud.Unsupported
	}
	params := url.Values{"term": {term}, "limit": {strconv.Itoa(limit)}}
	if in.Cursor != "" {
		params.Set("cursor", in.Cursor)
	}
	var raw struct {
		Entries []struct {
			Title      string        `json:"title"`
			Subline    string        `json:"subline"`
			URL        string        `json:"resourceUrl"`
			Attributes rawAttributes `json:"attributes"`
		} `json:"entries"`
		Paginated *bool           `json:"isPaginated"`
		Cursor    json.RawMessage `json:"cursor"`
	}
	route := append(append([]string{}, providersPath...), in.ProviderID, "search")
	if err := getOCS(ctx, s, route, params, &raw); err != nil {
		return appQueryResult{}, err
	}
	if raw.Entries == nil || raw.Paginated == nil {
		return appQueryResult{}, nextcloud.Unavailable
	}
	out := appQueryResult{Items: []appEntry{}, IsPaginated: *raw.Paginated, Truncated: len(raw.Entries) > limit}
	for _, e := range raw.Entries[:min(limit, len(raw.Entries))] {
		p := appEntry{ProviderID: in.ProviderID, Title: boundedLabel(e.Title, 512), Subline: boundedLabel(e.Subline, 1024), URL: appResultURL(s.BaseURL, e.URL), Attributes: map[string]string{}}
		if p.Title == "" {
			return appQueryResult{}, nextcloud.Unavailable
		}
		for key, value := range e.Attributes {
			if !providerID(key) || len(p.Attributes) >= 16 {
				continue
			}
			var v string
			if json.Unmarshal(value, &v) == nil && len(v) <= 512 && !strings.ContainsFunc(v, unicode.IsControl) {
				p.Attributes[key] = v
			}
		}
		out.Items = append(out.Items, p)
	}
	if out.IsPaginated && !out.Truncated && len(out.Items) > 0 {
		cursor := rawCursor(raw.Cursor)
		if len(cursor) > 1024 || strings.ContainsFunc(cursor, unicode.IsControl) || cursor != "" && cursor == in.Cursor {
			return appQueryResult{}, nextcloud.Unavailable
		}
		out.NextCursor = cursor
	}
	out.Truncated = out.Truncated || out.NextCursor != ""
	return out, nil
}

func appResultURL(baseURL, raw string) string {
	if len(raw) > 4096 || strings.ContainsFunc(raw, unicode.IsControl) {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" {
		return ""
	}
	if !u.IsAbs() && u.Host == "" && strings.HasPrefix(u.Path, "/") {
		u = base.ResolveReference(u)
	}
	if !strings.EqualFold(base.Scheme, u.Scheme) || !strings.EqualFold(base.Host, u.Host) {
		return ""
	}
	p, ok := strings.CutPrefix(u.Path, strings.TrimSuffix(base.Path, "/")+"/")
	if !ok {
		return ""
	}
	p = strings.TrimPrefix(p, "index.php/")
	if !strings.HasPrefix(p, "apps/") && !strings.HasPrefix(p, "f/") {
		return ""
	}
	for _, segment := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if !nextcloud.SegmentOK(segment) {
			return ""
		}
	}
	return u.String()
}
