package search

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const responseLimit = 1 << 20

var providersPath = []string{"ocs", "v2.php", "search", "providers"}

// Only providers whose implementation and returned attributes are known are
// supported. Config must explicitly allow every provider that may be used.
func KnownProvider(id string) bool { return id == "files" }

type provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	App  string `json:"app,omitempty"`
}

type providersResult struct {
	Items     []provider `json:"items"`
	Truncated bool       `json:"truncated"`
}

type queryInput struct {
	ProviderID string `json:"provider_id" jsonschema:"Provider ID from search_list_providers."`
	Query      string `json:"query" jsonschema:"Nonempty search term up to 512 bytes."`
	Limit      *int   `json:"limit,omitempty" jsonschema:"Maximum entries from 1 to 100. Defaults to 20; server caps may be lower."`
	Cursor     string `json:"cursor,omitempty" jsonschema:"Pass next_cursor from the same provider and query."`
}

type attributes struct {
	FileID int64 `json:"file_id"`
}

type entry struct {
	ProviderID string      `json:"provider_id"`
	Title      string      `json:"title"`
	Subline    string      `json:"subline,omitempty"`
	URL        string      `json:"url,omitempty"`
	Attributes *attributes `json:"attributes,omitempty"`
}

type queryResult struct {
	Items       []entry `json:"items"`
	NextCursor  string  `json:"next_cursor,omitempty"`
	IsPaginated bool    `json:"is_paginated"`
	Truncated   bool    `json:"truncated"`
}

type upstreamEntry struct {
	Title       string `json:"title"`
	Subline     string `json:"subline"`
	ResourceURL string `json:"resourceUrl"`
	Attributes  struct {
		FileID json.RawMessage `json:"fileId"`
	} `json:"attributes"`
}

type upstreamResult struct {
	Entries     []upstreamEntry `json:"entries"`
	IsPaginated *bool           `json:"isPaginated"`
	Cursor      json.RawMessage `json:"cursor"`
}

type adapter struct {
	allowed map[string]bool
}

func Definitions(providers []string) []tool.Definition {
	a := adapter{allowed: map[string]bool{}}
	for _, id := range providers {
		if KnownProvider(id) {
			a.allowed[id] = true
		}
	}
	definitions := []tool.Definition{
		tool.New(tool.Definition{
			Name: "search_list_providers", App: "search",
			Description: "List authorized Nextcloud search providers available to this account.",
			ReadOnly:    true, Idempotent: true,
		}, a.list),
		tool.New(tool.Definition{
			Name: "search_query", App: "search",
			Description: "Search one provider listed by search_list_providers. Pass next_cursor to continue that query.",
			ReadOnly:    true, Idempotent: true,
		}, a.query),
	}
	input := definitions[1].InputSchema.Properties
	input["query"].MinLength, input["query"].MaxLength = new(1), new(512)
	input["limit"].Minimum, input["limit"].Maximum = new(1.0), new(100.0)
	input["cursor"].Pattern = "^(0|[1-9][0-9]{0,18})$"
	return definitions
}

func (a adapter) list(ctx context.Context, session *nextcloud.Session, _ struct{}) (providersResult, error) {
	out := providersResult{Items: []provider{}}
	if len(a.allowed) == 0 {
		return out, nil
	}
	var providers []provider
	if err := getOCS(ctx, session, providersPath, nil, &providers); err != nil {
		return providersResult{}, err
	}
	if providers == nil {
		return providersResult{}, nextcloud.Unavailable
	}
	seen := map[string]bool{}
	for _, p := range providers {
		if !a.allowed[p.ID] || seen[p.ID] {
			continue
		}
		p.Name = boundedLabel(p.Name, 256)
		if p.Name == "" {
			return providersResult{}, nextcloud.Unavailable
		}
		p.App = boundedLabel(p.App, 128)
		seen[p.ID] = true
		out.Items = append(out.Items, p)
	}
	return out, nil
}

func (a adapter) query(ctx context.Context, session *nextcloud.Session, in queryInput) (queryResult, error) {
	if !a.allowed[in.ProviderID] {
		return queryResult{}, nextcloud.Forbidden
	}
	query := strings.TrimSpace(in.Query)
	if query == "" || len(query) > 512 || strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return queryResult{}, nextcloud.InvalidArgument
	}
	limit := 20
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > 100 {
		return queryResult{}, nextcloud.InvalidArgument
	}
	params := url.Values{"term": {query}, "limit": {strconv.Itoa(limit)}}
	if in.Cursor != "" {
		if !offsetCursor(in.Cursor) {
			return queryResult{}, nextcloud.InvalidArgument
		}
		params.Set("cursor", in.Cursor)
	}
	path := append([]string{}, providersPath...)
	path = append(path, in.ProviderID, "search")
	var result upstreamResult
	if err := getOCS(ctx, session, path, params, &result); err != nil {
		return queryResult{}, err
	}
	if result.Entries == nil || result.IsPaginated == nil {
		return queryResult{}, nextcloud.Unavailable
	}
	out := queryResult{
		Items:       make([]entry, 0, min(len(result.Entries), limit)),
		IsPaginated: *result.IsPaginated,
		Truncated:   len(result.Entries) > limit,
	}
	for _, item := range result.Entries[:min(len(result.Entries), limit)] {
		title := boundedLabel(item.Title, 512)
		if title == "" {
			return queryResult{}, nextcloud.Unavailable
		}
		value := entry{
			ProviderID: in.ProviderID,
			Title:      title,
			Subline:    boundedLabel(item.Subline, 1024),
			URL:        resultURL(session.BaseURL, item.ResourceURL),
		}
		id, err := strconv.ParseInt(rawCursor(item.Attributes.FileID), 10, 64)
		if err == nil && id > 0 {
			value.Attributes = &attributes{FileID: id}
		}
		out.Items = append(out.Items, value)
	}
	if out.IsPaginated && !out.Truncated && len(out.Items) != 0 {
		cursor := rawCursor(result.Cursor)
		if cursor != "" {
			if !offsetCursor(cursor) || cursor == in.Cursor {
				return queryResult{}, nextcloud.Unavailable
			}
			out.NextCursor = cursor
		}
	}
	out.Truncated = out.Truncated || out.NextCursor != ""
	return out, nil
}

func getOCS(
	ctx context.Context,
	session *nextcloud.Session,
	path []string,
	params url.Values,
	out any,
) error {
	if params == nil {
		params = url.Values{}
	}
	params.Set("format", "json")
	headers := http.Header{}
	headers.Set("Accept", "application/json")
	headers.Set("OCS-APIRequest", "true")
	resp, err := session.Request(ctx, nextcloud.Request{
		Method: http.MethodGet, Segments: path, Query: params, Header: headers,
		MaxBytes: responseLimit, Expected: []int{http.StatusOK},
	})
	if err != nil {
		return err
	}
	return nextcloud.DecodeOCS(resp.Body, out)
}

func boundedLabel(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	if len(value) > limit {
		for !utf8.RuneStart(value[limit]) {
			limit--
		}
		value = value[:limit]
	}
	return strings.TrimSpace(value)
}

func rawCursor(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var cursor string
		_ = json.Unmarshal(raw, &cursor)
		return cursor
	}
	if bytes.Equal(raw, []byte("null")) {
		return ""
	}
	return string(raw)
}

func offsetCursor(value string) bool {
	number, err := strconv.ParseInt(value, 10, 64)
	return err == nil && number >= 0 && value == strconv.FormatInt(number, 10)
}

// Files search uses internal file links. Drop upstream URLs with credentials,
// arbitrary paths, origins, queries or fragments.
func resultURL(baseURL, raw string) string {
	if len(raw) > 2048 {
		return ""
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	link, err := url.Parse(raw)
	if err != nil || link.User != nil || link.Fragment != "" || link.RawQuery != "" ||
		link.ForceQuery || link.Opaque != "" || link.RawPath != "" {
		return ""
	}
	if !link.IsAbs() && link.Host == "" && strings.HasPrefix(link.Path, "/") {
		link = base.ResolveReference(link)
	}
	if !strings.EqualFold(link.Scheme, base.Scheme) || !strings.EqualFold(link.Host, base.Host) {
		return ""
	}
	mount := strings.TrimSuffix(base.Path, "/") + "/"
	path, ok := strings.CutPrefix(link.Path, mount)
	if !ok {
		return ""
	}
	path = strings.TrimPrefix(path, "index.php/")
	id, ok := strings.CutPrefix(path, "f/")
	if !ok || !offsetCursor(id) || id == "0" {
		return ""
	}
	return link.String()
}
