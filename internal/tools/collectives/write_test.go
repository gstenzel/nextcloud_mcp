package collectives

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestMetadataWritesUseDocumentedRoutesAndFields(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"rename", "move", "copy", "trash", "restore"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			mutation := pageMutation{pageReference: pageReference{ID: 42, PageID: 7}, ExpectedTitle: "Project notes"}
			session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				calls++
				if req.Header.Get("OCS-APIRequest") != "true" || req.Query.Get("format") != "json" {
					t.Fatal("missing OCS contract")
				}
				if name != "restore" && calls == 1 {
					if req.Method != http.MethodGet || !slices.Equal(req.Segments, collectivePath(42, "pages", "7")) {
						t.Fatal("missing title pre-read")
					}
					return envelope(`{"page":` + samplePage + `}`), nil
				}
				method := http.MethodPut
				path := collectivePath(42, "pages", "7")
				if name == "trash" {
					method = http.MethodDelete
				}
				if name == "restore" {
					method = http.MethodPatch
					path = collectivePath(42, "pages", "trash", "7")
				}
				if req.Method != method || !slices.Equal(req.Segments, path) {
					t.Fatal("wrong mutation route")
				}
				if method == http.MethodPut {
					var data map[string]any
					if json.Unmarshal(req.Body, &data) != nil {
						t.Fatal("invalid JSON")
					}
					if name == "rename" {
						if len(data) != 1 || data["title"] != "Renamed" {
							t.Fatalf("rename payload %v", data)
						}
					} else if len(data) != 2 || data["parentId"] != float64(9) || data["copy"] != (name == "copy") {
						t.Fatalf("move/copy payload %v", data)
					}
				} else if len(req.Body) != 0 {
					t.Fatal("unexpected mutation body")
				}
				return envelope(`{"page":` + samplePage + `}`), nil
			}}
			var got page
			var err error
			switch name {
			case "rename":
				got, err = renamePage(t.Context(), session, renameInput{pageMutation: mutation, Title: "Renamed"})
			case "move", "copy":
				got, err = movePage(name == "copy")(t.Context(), session, moveInput{pageMutation: mutation, ParentID: 9})
			case "trash":
				var deletion deletionResult
				deletion, err = deletePage(t.Context(), session, mutation)
				got = deletion.Page
			case "restore":
				got, err = restorePage(t.Context(), session, mutation.pageReference)
			}
			wantCalls := 2
			if name == "restore" {
				wantCalls = 1
			}
			if err != nil || got.ID != 7 || calls != wantCalls {
				t.Fatalf("%s: %+v %v calls=%d", name, got, err, calls)
			}
		})
	}
}

func TestTitleConflictAndLandingPagePreventMutation(t *testing.T) {
	t.Parallel()
	for _, landing := range []bool{false, true} {
		t.Run(map[bool]string{false: "title conflict", true: "landing page"}[landing], func(t *testing.T) {
			t.Parallel()
			session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatal("unsafe metadata mutation")
				}
				raw := samplePage
				if landing {
					raw = strings.Replace(raw, `"parentId":2`, `"parentId":0`, 1)
				}
				return envelope(`{"page":` + raw + `}`), nil
			}}
			expected := "stale title"
			want := nextcloud.Conflict
			if landing {
				expected = "Project notes"
				want = nextcloud.Unsupported
			}
			_, err := deletePage(t.Context(), session, pageMutation{pageReference: pageReference{ID: 42, PageID: 7}, ExpectedTitle: expected})
			if !errors.Is(err, want) {
				t.Fatalf("want %v, got %v", want, err)
			}
		})
	}
}

func TestPageDeletionReportsNativeTrashState(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, timestamp, want string
	}{
		{name: "trash backend", timestamp: "1735689600", want: "trash_reported"},
		{name: "permanent delete without backend", timestamp: "null", want: "not_reported"},
		{name: "missing recovery metadata", want: "not_reported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				calls++
				if !slices.Equal(req.Segments, collectivePath(42, "pages", "7")) {
					t.Fatal("unexpected deletion route or invented recovery preflight")
				}
				if calls == 1 {
					if req.Method != http.MethodGet {
						t.Fatal("missing expected-title read")
					}
					return envelope(`{"page":` + samplePage + `}`), nil
				}
				if calls != 2 || req.Method != http.MethodDelete {
					t.Fatal("unexpected extra deletion action")
				}
				raw := samplePage
				if test.timestamp != "" {
					raw = strings.Replace(raw, `"id":7`, `"id":7,"trashTimestamp":`+test.timestamp, 1)
				}
				return envelope(`{"page":` + raw + `}`), nil
			}}
			out, err := deletePage(t.Context(), session, pageMutation{pageReference: pageReference{ID: 42, PageID: 7}, ExpectedTitle: "Project notes"})
			if err != nil || !out.Deleted || calls != 2 || out.Page.ID != 7 || out.Recoverability != test.want {
				t.Fatalf("delete result = %+v, %v, calls=%d", out, err, calls)
			}
			if test.want == "trash_reported" {
				if out.Page.TrashTimestamp == nil || *out.Page.TrashTimestamp != 1735689600 {
					t.Fatal("native trash timestamp was lost")
				}
			} else if out.Page.TrashTimestamp != nil {
				t.Fatal("recovery timestamp was invented")
			}
			var payload map[string]any
			data, err := json.Marshal(out)
			if err != nil || json.Unmarshal(data, &payload) != nil {
				t.Fatal("invalid structured deletion output")
			}
			for _, def := range Definitions() {
				if def.Name != "collectives_delete_page" {
					continue
				}
				schema, err := def.OutputSchema.Resolve(nil)
				if err != nil || schema.Validate(payload) != nil {
					t.Fatalf("deletion output fails its published schema: %v", err)
				}
			}
		})
	}
}

func TestPageContentUpdateUsesDAVAndStrongETag(t *testing.T) {
	t.Parallel()
	calls := 0
	session := &nextcloud.Session{UserID: "demo", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		calls++
		if calls == 1 {
			return envelope(`{"page":` + samplePage + `}`), nil
		}
		if !slices.Equal(req.Segments, []string{"remote.php", "dav", "files", "demo", "Collectives", "Engineering", "Projects", "Launch", "Project notes.md"}) {
			t.Fatal("wrong page content path")
		}
		if calls == 2 {
			return nextcloud.Response{Status: 200, Header: http.Header{"Etag": {`"before"`}, "Content-Type": {"text/markdown"}}, Body: []byte("old")}, nil
		}
		if req.Method != http.MethodPut || req.Header.Get("If-Match") != `"before"` || req.Header.Get("Content-Type") != "text/markdown; charset=utf-8" || string(req.Body) != "# Updated\n" {
			t.Fatal("unsafe page content update")
		}
		return nextcloud.Response{Status: 204, Header: http.Header{"Etag": {`"after"`}}}, nil
	}}
	out, err := updateContent(t.Context(), session, contentInput{pageReference: pageReference{ID: 42, PageID: 7}, ExpectedETag: `"before"`, Markdown: "# Updated\n"})
	if err != nil || !out.Updated || out.Page.ETag != `"after"` || calls != 3 {
		t.Fatalf("update: %+v %v calls=%d", out, err, calls)
	}
}

func TestPageContentConflictDoesNotWrite(t *testing.T) {
	t.Parallel()
	calls := 0
	session := &nextcloud.Session{UserID: "demo", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		calls++
		if req.Method != http.MethodGet {
			t.Fatal("write after stale ETag")
		}
		if calls == 1 {
			return envelope(`{"page":` + samplePage + `}`), nil
		}
		return nextcloud.Response{Status: 200, Header: http.Header{"Etag": {`"new"`}}, Body: []byte("old")}, nil
	}}
	_, err := updateContent(t.Context(), session, contentInput{pageReference: pageReference{ID: 42, PageID: 7}, ExpectedETag: `"old"`, Markdown: "new"})
	if !errors.Is(err, nextcloud.Conflict) || calls != 2 {
		t.Fatalf("conflict = %v calls=%d", err, calls)
	}
}

func TestTrashListUsesEnvelopeAndLimit(t *testing.T) {
	t.Parallel()
	session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet || !slices.Equal(req.Segments, collectivePath(42, "pages", "trash")) {
			t.Fatal("wrong trash route")
		}
		return envelope(`{"pages":[` + samplePage + `,` + samplePage + `]}`), nil
	}}
	out, err := listDeletedPages(t.Context(), session, pagesInput{ID: 42, Limit: new(1)})
	if err != nil || !out.Truncated || len(out.Items) != 1 {
		t.Fatalf("trash: %+v %v", out, err)
	}
}
