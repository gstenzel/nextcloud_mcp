// Package collectives adapts the authenticated Nextcloud Collectives OCS API.
package collectives

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const (
	maxResultBytes   = 2 << 20
	maxMarkdownBytes = 1 << 20
	maxListItems     = 100
	maxPageChars     = 20_000
	maxID            = 1<<53 - 1
)

var basePath = []string{"ocs", "v2.php", "apps", "collectives", "api", "v1.0", "collectives"}

type collective struct {
	ID      int64  `json:"collective_id"`
	Name    string `json:"name"`
	Emoji   string `json:"emoji,omitempty"`
	CanEdit *bool  `json:"can_edit,omitempty"`
}

type page struct {
	CollectiveID   int64  `json:"collective_id"`
	ID             int64  `json:"page_id"`
	ParentID       int64  `json:"parent_id"`
	Title          string `json:"title"`
	ModifiedAt     string `json:"modified_at,omitempty"`
	Path           string `json:"path,omitempty"`
	ETag           string `json:"etag,omitempty"`
	TrashTimestamp *int64 `json:"trash_timestamp,omitempty" jsonschema:"Unix timestamp reported by Collectives when this page entered its trash."`
}

type list[T any] struct {
	Items     []T  `json:"items"`
	Truncated bool `json:"truncated"`
}

type pageContent struct {
	Page      page   `json:"page"`
	Markdown  string `json:"markdown"`
	ETag      string `json:"etag,omitempty"`
	Truncated bool   `json:"truncated"`
}

type pagesInput struct {
	ID    int64 `json:"collective_id" jsonschema:"Collective ID from collectives_list."`
	Limit *int  `json:"limit,omitempty" jsonschema:"Maximum results. Defaults to 20."`
}

type searchInput struct {
	ID    int64  `json:"collective_id" jsonschema:"Collective ID from collectives_list."`
	Query string `json:"query" jsonschema:"Words to find within this collective."`
	Limit *int   `json:"limit,omitempty" jsonschema:"Maximum results. Defaults to 20."`
}

type pageInput struct {
	ID       int64 `json:"collective_id" jsonschema:"Collective ID from collectives_list."`
	PageID   int64 `json:"page_id" jsonschema:"Page ID from collectives_list_pages or collectives_search_pages."`
	MaxChars *int  `json:"max_chars,omitempty" jsonschema:"Maximum Markdown characters. Defaults to 8000."`
}

type createInput struct {
	ID       int64  `json:"collective_id" jsonschema:"Collective ID from collectives_list."`
	ParentID int64  `json:"parent_page_id" jsonschema:"Existing parent page ID from collectives_list_pages."`
	Title    string `json:"title" jsonschema:"New page title without path separators."`
}

type apiCollective struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Emoji   string `json:"emoji"`
	CanEdit *bool  `json:"canEdit"`
}

type apiPage struct {
	ID             int64  `json:"id"`
	ParentID       int64  `json:"parentId"`
	Title          string `json:"title"`
	Timestamp      int64  `json:"timestamp"`
	TrashTimestamp *int64 `json:"trashTimestamp"`
	CollectivePath string `json:"collectivePath"`
	FilePath       string `json:"filePath"`
	FileName       string `json:"fileName"`
}

type pagesEnvelope struct {
	Pages []apiPage `json:"pages"`
}

type pageEnvelope struct {
	Page *apiPage `json:"page"`
}

func Definitions() []tool.Definition {
	defs := []tool.Definition{
		tool.New(read("collectives_list", "List collectives available to this Nextcloud account."), listCollectives),
		tool.New(read("collectives_list_pages", "List pages in a collective. Use page_id to read a page."), listPages),
		tool.New(read("collectives_get_page", "Read a page's Markdown and current ETag."), getPage),
		tool.New(read("collectives_search_pages", "Search for pages within one collective."), searchPages),
		tool.New(tool.Definition{
			Name: "collectives_create_page", App: "Collectives",
			Description: "Create a page below an existing parent. Nextcloud manages the parent page's storage.",
		}, createPage),
	}
	defs = append(defs, writeDefinitions()...)
	for i := range defs {
		props := defs[i].InputSchema.Properties
		if defs[i].Name == "collectives_delete_page" {
			defs[i].OutputSchema.Properties["recoverability"].Enum = []any{"trash_reported", "not_reported"}
		}
		for _, name := range []string{"collective_id", "page_id", "parent_page_id"} {
			if p := props[name]; p != nil {
				p.Minimum, p.Maximum = new(1.0), new(float64(maxID))
			}
		}
		if p := props["limit"]; p != nil {
			p.Minimum, p.Maximum = new(1.0), new(float64(maxListItems))
		}
		if p := props["max_chars"]; p != nil {
			p.Minimum, p.Maximum = new(1.0), new(float64(maxPageChars))
		}
		if p := props["query"]; p != nil {
			p.MinLength, p.MaxLength = new(1), new(512)
		}
		if p := props["title"]; p != nil {
			p.MinLength, p.MaxLength = new(1), new(200)
		}
	}
	return defs
}

func read(name, description string) tool.Definition {
	return tool.Definition{Name: name, App: "Collectives", Description: description, ReadOnly: true, Idempotent: true}
}

func listCollectives(ctx context.Context, s *nextcloud.Session, _ struct{}) (list[collective], error) {
	var envelope struct {
		Collectives []apiCollective `json:"collectives"`
	}
	if err := ocs(ctx, s, http.MethodGet, basePath, nil, nil, &envelope); err != nil {
		return list[collective]{}, err
	}
	if envelope.Collectives == nil {
		return list[collective]{}, nextcloud.Unavailable
	}
	items := envelope.Collectives[:min(len(envelope.Collectives), maxListItems)]
	result := list[collective]{
		Items: make([]collective, 0, len(items)), Truncated: len(items) < len(envelope.Collectives),
	}
	for _, c := range items {
		if !validID(c.ID) || c.Name == "" {
			return list[collective]{}, nextcloud.Unavailable
		}
		result.Items = append(result.Items, collective{
			ID: c.ID, Name: clip(c.Name, 256), Emoji: clip(c.Emoji, 16), CanEdit: c.CanEdit,
		})
	}
	return result, nil
}

func listPages(ctx context.Context, s *nextcloud.Session, in pagesInput) (list[page], error) {
	return fetchPages(ctx, s, in.ID, in.Limit, "pages", nil)
}

func searchPages(ctx context.Context, s *nextcloud.Session, in searchInput) (list[page], error) {
	query := strings.TrimSpace(in.Query)
	if !validText(query, 512) {
		return list[page]{}, nextcloud.InvalidArgument
	}
	return fetchPages(ctx, s, in.ID, in.Limit, "search", url.Values{"searchString": {query}})
}

func fetchPages(
	ctx context.Context,
	s *nextcloud.Session,
	id int64,
	limit *int,
	action string,
	query url.Values,
) (list[page], error) {
	count, ok := bounded(limit, 20, maxListItems)
	if !validID(id) || !ok {
		return list[page]{}, nextcloud.InvalidArgument
	}
	var envelope pagesEnvelope
	if err := ocs(ctx, s, http.MethodGet, collectivePath(id, action), query, nil, &envelope); err != nil {
		return list[page]{}, err
	}
	if envelope.Pages == nil {
		return list[page]{}, nextcloud.Unavailable
	}
	items := envelope.Pages[:min(len(envelope.Pages), count)]
	result := list[page]{Items: make([]page, 0, len(items)), Truncated: len(items) < len(envelope.Pages)}
	for _, p := range items {
		out, err := normalizePage(id, p)
		if err != nil {
			return list[page]{}, err
		}
		result.Items = append(result.Items, out)
	}
	return result, nil
}

func getPage(ctx context.Context, s *nextcloud.Session, in pageInput) (pageContent, error) {
	maxChars, ok := bounded(in.MaxChars, 8000, maxPageChars)
	if !validID(in.ID) || !validID(in.PageID) || !ok {
		return pageContent{}, nextcloud.InvalidArgument
	}
	var envelope pageEnvelope
	path := collectivePath(in.ID, "pages", strconv.FormatInt(in.PageID, 10))
	if err := ocs(ctx, s, http.MethodGet, path, nil, nil, &envelope); err != nil {
		return pageContent{}, err
	}
	if envelope.Page == nil || envelope.Page.ID != in.PageID {
		return pageContent{}, nextcloud.Unavailable
	}
	p, err := normalizePage(in.ID, *envelope.Page)
	if err != nil {
		return pageContent{}, err
	}
	parts, ok := pagePath(*envelope.Page)
	if !ok || !nextcloud.SegmentOK(s.UserID) {
		return pageContent{}, nextcloud.Unsupported
	}
	response, err := s.Request(ctx, nextcloud.Request{
		Method:   http.MethodGet,
		Segments: append([]string{"remote.php", "dav", "files", s.UserID}, parts...),
		Expected: []int{http.StatusOK},
		MaxBytes: maxMarkdownBytes,
	})
	if err != nil {
		return pageContent{}, err
	}
	if !markdown(response) {
		return pageContent{}, nextcloud.Unsupported
	}
	text := string(response.Body)
	out := clip(text, maxChars)
	p.ETag = etag(response.Header.Get("ETag"))
	return pageContent{Page: p, Markdown: out, ETag: p.ETag, Truncated: len(out) < len(text)}, nil
}

func createPage(ctx context.Context, s *nextcloud.Session, in createInput) (page, error) {
	title := strings.TrimSpace(in.Title)
	if !validID(in.ID) || !validID(in.ParentID) || !validText(title, 200) || !nextcloud.SegmentOK(title) {
		return page{}, nextcloud.InvalidArgument
	}
	body, err := json.Marshal(struct {
		Title string `json:"title"`
	}{Title: title})
	if err != nil {
		return page{}, nextcloud.InvalidArgument
	}
	var envelope pageEnvelope
	path := collectivePath(in.ID, "pages", strconv.FormatInt(in.ParentID, 10))
	if err := ocs(ctx, s, http.MethodPost, path, nil, body, &envelope); err != nil {
		return page{}, err
	}
	if envelope.Page == nil || envelope.Page.ParentID != in.ParentID {
		return page{}, nextcloud.Unavailable
	}
	return normalizePage(in.ID, *envelope.Page)
}

func collectivePath(id int64, path ...string) []string {
	prefix := append([]string{}, basePath...)
	prefix = append(prefix, strconv.FormatInt(id, 10))
	return append(prefix, path...)
}

func ocs(
	ctx context.Context,
	s *nextcloud.Session,
	method string,
	path []string,
	query url.Values,
	body []byte,
	out any,
) error {
	if query == nil {
		query = make(url.Values)
	}
	query.Set("format", "json")
	req := nextcloud.Request{
		Method: method, Segments: path, Query: query,
		Header: http.Header{"Accept": {"application/json"}},
		Body:   body, MaxBytes: maxResultBytes, Expected: []int{http.StatusOK},
	}
	req.Header.Set("OCS-APIRequest", "true")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := s.Request(ctx, req)
	if err != nil {
		return err
	}
	return nextcloud.DecodeOCS(response.Body, out)
}

func normalizePage(id int64, raw apiPage) (page, error) {
	if !validID(raw.ID) || raw.ParentID < 0 || raw.ParentID > maxID || raw.Title == "" {
		return page{}, nextcloud.Unavailable
	}
	if raw.TrashTimestamp != nil && (*raw.TrashTimestamp <= 0 || *raw.TrashTimestamp > 253402300799) {
		return page{}, nextcloud.Unavailable
	}
	result := page{
		CollectiveID: id, ID: raw.ID, ParentID: raw.ParentID, Title: clip(raw.Title, 256),
		TrashTimestamp: raw.TrashTimestamp,
	}
	if raw.Timestamp > 0 && raw.Timestamp <= 253402300799 {
		result.ModifiedAt = time.Unix(raw.Timestamp, 0).UTC().Format(time.RFC3339)
	}
	if parts, ok := pagePath(raw); ok {
		result.Path = "/" + strings.Join(parts, "/")
	}
	return result, nil
}

// PageInfo supplies the mount relative to the user's DAV root, the parent
// folder relative to the mount, and the page's filename as distinct fields.
func pagePath(p apiPage) ([]string, bool) {
	if p.CollectivePath == "" || !nextcloud.SegmentOK(p.FileName) ||
		!strings.HasSuffix(strings.ToLower(p.FileName), ".md") ||
		len(p.CollectivePath)+len(p.FilePath)+len(p.FileName) > 4096 {
		return nil, false
	}
	parts := strings.Split(p.CollectivePath, "/")
	if p.FilePath != "" {
		parts = append(parts, strings.Split(p.FilePath, "/")...)
	}
	parts = append(parts, p.FileName)
	for _, segment := range parts {
		if !nextcloud.SegmentOK(segment) {
			return nil, false
		}
	}
	return parts, true
}

func validID(id int64) bool { return id > 0 && id <= maxID }

func validText(text string, maxLength int) bool {
	return text != "" && len(text) <= maxLength && !strings.ContainsFunc(text, unicode.IsControl)
}

func bounded(value *int, def, maximum int) (int, bool) {
	if value == nil {
		return def, true
	}
	return *value, *value > 0 && *value <= maximum
}

func clip(s string, maxLength int) string {
	for i := range s {
		if maxLength == 0 {
			return s[:i]
		}
		maxLength--
	}
	return s
}

func markdown(response nextcloud.Response) bool {
	if media := response.Header.Get("Content-Type"); media != "" {
		kind, _, err := mime.ParseMediaType(media)
		if err != nil {
			return false
		}
		switch kind {
		case "text/markdown", "text/x-markdown", "text/plain", "application/octet-stream":
		default:
			return false
		}
	}
	return utf8.Valid(response.Body) && !strings.ContainsFunc(string(response.Body), func(r rune) bool {
		return unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t'
	})
}

func etag(value string) string {
	if len(value) < 2 || len(value) > 512 || value[0] != '"' || value[len(value)-1] != '"' {
		return ""
	}
	if strings.ContainsAny(value[1:len(value)-1], "\"\r\n") || strings.ContainsFunc(value, unicode.IsControl) {
		return ""
	}
	return value
}
