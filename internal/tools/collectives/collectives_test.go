package collectives

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const samplePage = `{
	"id":7,"parentId":2,"title":"Project notes","timestamp":1735689600,
	"collectivePath":"Collectives/Engineering","filePath":"Projects/Launch",
	"fileName":"Project notes.md","shareToken":"fixture-private-share-token"
}`

func envelope(data string) nextcloud.Response {
	return nextcloud.Response{
		Status: http.StatusOK,
		Body:   fmt.Appendf(nil, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":%s}}`, data),
	}
}

func TestListCollectivesTypedAndBounded(t *testing.T) {
	t.Parallel()
	session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet || !slices.Equal(req.Segments, basePath) || req.Query.Get("format") != "json" {
			t.Fatal("incorrect list request")
		}
		return envelope(`{"collectives":[{"id":42,"name":"Engineering","canEdit":true,"shareToken":"private"}]}`), nil
	}}
	out, err := listCollectives(t.Context(), session, struct{}{})
	if err != nil || len(out.Items) != 1 || out.Items[0].ID != 42 || out.Items[0].CanEdit == nil || !*out.Items[0].CanEdit {
		t.Fatalf("unexpected collectives result: %+v, %v", out, err)
	}
	output, err := json.Marshal(out)
	if err != nil || strings.Contains(string(output), "private") {
		t.Fatal("share credential leaked into result")
	}
}

func TestListAndSearchPages(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, route, query string
	}{
		{name: "list", route: "pages"},
		{name: "search", route: "search", query: "launch & updates"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method != http.MethodGet || !slices.Equal(req.Segments, collectivePath(42, test.route)) ||
					req.Query.Get("searchString") != test.query || req.Query.Get("format") != "json" {
					t.Fatal("incorrect pages request")
				}
				return envelope(`{"pages":[` + samplePage + "," + samplePage + `]}`), nil
			}}
			var out list[page]
			var err error
			if test.query == "" {
				out, err = listPages(t.Context(), session, pagesInput{ID: 42, Limit: new(1)})
			} else {
				out, err = searchPages(t.Context(), session, searchInput{ID: 42, Query: test.query, Limit: new(1)})
			}
			if err != nil || !out.Truncated || len(out.Items) != 1 || out.Items[0].ID != 7 {
				t.Fatalf("unexpected pages result: %+v, %v", out, err)
			}
		})
	}
}

func TestGetReadsValidatedMarkdownPath(t *testing.T) {
	t.Parallel()
	calls := 0
	session := &nextcloud.Session{
		UserID: "example",
		Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
			calls++
			if req.Method != http.MethodGet {
				t.Fatal("get page sent a write request")
			}
			if calls == 1 {
				if !slices.Equal(req.Segments, collectivePath(42, "pages", "7")) {
					t.Fatal("incorrect metadata route")
				}
				return envelope(`{"page":` + samplePage + `}`), nil
			}
			want := []string{
				"remote.php", "dav", "files", "example", "Collectives", "Engineering", "Projects", "Launch", "Project notes.md",
			}
			if !slices.Equal(req.Segments, want) || req.MaxBytes != maxMarkdownBytes {
				t.Fatal("incorrect DAV mapping or response cap")
			}
			return nextcloud.Response{
				Status: http.StatusOK,
				Header: http.Header{"Content-Type": {"text/markdown; charset=utf-8"}, "Etag": {`"v1"`}},
				Body:   []byte("äéü\n"),
			}, nil
		},
	}
	out, err := getPage(t.Context(), session, pageInput{ID: 42, PageID: 7, MaxChars: new(2)})
	if err != nil || out.Markdown != "äé" || !out.Truncated || out.ETag != `"v1"` ||
		out.Page.Path != "/Collectives/Engineering/Projects/Launch/Project notes.md" {
		t.Fatalf("unexpected Markdown result: %+v, %v", out, err)
	}
}

func TestGetRejectsUntrustedMetadataBeforeDAV(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, match, replacement string
	}{
		{name: "wrong page id", match: `"id":7`, replacement: `"id":8`},
		{name: "absolute mount", match: "Collectives/Engineering", replacement: "/Collectives/Engineering"},
		{name: "URL mount", match: "Collectives/Engineering", replacement: "https://elsewhere.invalid"},
		{name: "path traversal", match: "Projects/Launch", replacement: "../Private"},
		{name: "encoded path separator", match: "Projects/Launch", replacement: "Projects%2fLaunch"},
		{name: "double encoded path separator", match: "Projects/Launch", replacement: "Projects%252fLaunch"},
		{name: "non-Markdown filename", match: "Project notes.md", replacement: "Notebook.exe"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			session := &nextcloud.Session{
				UserID: "example",
				Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
					if !slices.Equal(req.Segments, collectivePath(42, "pages", "7")) {
						t.Fatal("unexpected DAV request")
					}
					body := strings.Replace(samplePage, test.match, test.replacement, 1)
					return envelope(`{"page":` + body + `}`), nil
				},
			}
			out, err := getPage(t.Context(), session, pageInput{ID: 42, PageID: 7})
			if err == nil || out.Markdown != "" {
				t.Fatal("unsafe page metadata accepted")
			}
		})
	}
}

func TestCreatePageIsAvailableAndUsesOnlyTitle(t *testing.T) {
	t.Parallel()
	last := Definitions()[4]
	if last.NeedsWriteVerification || last.ReadOnly || last.Idempotent {
		t.Fatal("unsafe write metadata")
	}
	session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodPost || !slices.Equal(req.Segments, collectivePath(42, "pages", "2")) ||
			string(req.Body) != `{"title":"Project notes"}` || req.Header.Get("Content-Type") != "application/json" {
			t.Fatal("incorrect page creation request")
		}
		return envelope(`{"page":` + samplePage + `}`), nil
	}}
	out, err := createPage(t.Context(), session, createInput{ID: 42, ParentID: 2, Title: "Project notes"})
	if err != nil || out.ID != 7 {
		t.Fatalf("page creation result = %+v, %v", out, err)
	}
	if _, err := createPage(
		t.Context(), session, createInput{ID: 42, ParentID: 2, Title: "../Private"},
	); !errors.Is(err, nextcloud.InvalidArgument) {
		t.Fatalf("invalid title = %v", err)
	}
}
