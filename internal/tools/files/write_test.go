package files

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestWriteRequests(t *testing.T) {
	t.Parallel()
	const etag = `"revision"`
	ref := reference{Path: new(samplePath)}
	tests := []struct {
		name, method, path, body string
		wantStatus               int
		confirmed                bool
		run                      func(*testing.T, *nextcloud.Session) error
	}{
		{
			name: "folder", method: "MKCOL", path: "new folder", wantStatus: 201,
			run: func(t *testing.T, s *nextcloud.Session) error {
				_, err := createFolder(t.Context(), s, createFolderInput{Path: "/docs/new folder"})
				return err
			},
		},
		{
			name: "create", method: http.MethodPut, path: "new.txt", body: "abc", wantStatus: 201,
			run: func(t *testing.T, s *nextcloud.Session) error {
				_, err := createFile(t.Context(), s, createInput{
					Path: "/docs/new.txt", Content: "YWJj", Encoding: "base64",
				})
				return err
			},
		},
		{
			name: "update", method: http.MethodPut, path: "Work & Life.txt", body: "new",
			wantStatus: 204, confirmed: true,
			run: func(t *testing.T, s *nextcloud.Session) error {
				_, err := updateFile(t.Context(), s, updateInput{
					Ref: ref, Content: "new", Encoding: "utf8", ExpectedETag: etag, Approval: true,
				})
				return err
			},
		},
		{
			name: "copy", method: "COPY", path: "Work & Life.txt", wantStatus: 201, confirmed: true,
			run: func(t *testing.T, s *nextcloud.Session) error {
				_, err := transfer("COPY")(t.Context(), s, transferInput{
					Source: ref, Destination: "/docs/new.txt", ExpectedETag: etag, Approval: true,
				})
				return err
			},
		},
		{
			name: "move", method: "MOVE", path: "Work & Life.txt", wantStatus: 201, confirmed: true,
			run: func(t *testing.T, s *nextcloud.Session) error {
				_, err := transfer("MOVE")(t.Context(), s, transferInput{
					Source: ref, Destination: "/docs/new.txt", ExpectedETag: etag, Approval: true,
				})
				return err
			},
		},
		{
			name: "delete", method: http.MethodDelete, path: "Work & Life.txt", wantStatus: 204, confirmed: true,
			run: func(t *testing.T, s *nextcloud.Session) error {
				result, err := deleteFile(t.Context(), s, deleteInput{Ref: ref, ExpectedETag: etag, Approval: true})
				if err == nil && (!result.Deleted || result.Path != samplePath) {
					t.Fatalf("unexpected result %+v", result)
				}
				return err
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			writes := 0
			session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method == "PROPFIND" {
					name := req.Segments[len(req.Segments)-1]
					href := map[string]string{
						"Work & Life.txt": sampleHref,
						"new.txt":         "/cloud/remote.php/dav/files/demo/docs/new.txt",
						"new folder":      "/cloud/remote.php/dav/files/demo/docs/new%20folder/",
					}[name]
					if href == "" {
						t.Fatalf("unexpected stat path %+v", req.Segments)
					}
					return multistatusFixture(davFixture(href, 11, name == "new folder", 5)), nil
				}
				writes++
				want := []string{"remote.php", "dav", "files", "demo", "docs", tc.path}
				if req.Method != tc.method || !slices.Equal(req.Segments, want) ||
					!slices.Equal(req.Expected, []int{tc.wantStatus}) || string(req.Body) != tc.body {
					t.Fatalf("unexpected write request: %+v", req)
				}
				if tc.confirmed {
					if req.Header.Get("If-Match") != etag {
						t.Fatalf("missing write precondition: %+v", req.Header)
					}
				} else if req.Header.Get("If-None-Match") != "*" {
					t.Fatalf("missing create precondition: %+v", req.Header)
				}
				if tc.method == "COPY" || tc.method == "MOVE" {
					if req.Header.Get("Destination") != "https://cloud.example/cloud/remote.php/dav/files/demo/docs/new.txt" ||
						req.Header.Get("Overwrite") != "F" {
						t.Fatalf("unexpected transfer headers: %+v", req.Header)
					}
				}
				return nextcloud.Response{Status: tc.wantStatus}, nil
			})
			if err := tc.run(t, session); err != nil || writes != 1 {
				t.Fatalf("got %d writes and error %v, want one write", writes, err)
			}
		})
	}
}

func TestWriteConflictNeverCallsMutation(t *testing.T) {
	t.Parallel()
	writes := 0
	session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != "PROPFIND" {
			writes++
			t.Fatalf("precondition mismatch caused a mutation: %s", req.Method)
		}
		return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
	})
	_, err := updateFile(t.Context(), session, updateInput{
		Ref: reference{Path: new(samplePath)}, Content: "new", Encoding: "utf8",
		ExpectedETag: `"stale"`, Approval: true,
	})
	if writes != 0 || !errors.Is(err, nextcloud.Conflict) {
		t.Fatalf("got %d writes and error %v, want conflict without writes", writes, err)
	}
}

func TestMissingApprovalNeverCallsUpstream(t *testing.T) {
	t.Parallel()
	session := fakeSession(func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		t.Fatal("unapproved request reached Nextcloud")
		return nextcloud.Response{}, nil
	})
	_, err := deleteFile(t.Context(), session, deleteInput{
		Ref: reference{Path: new(samplePath)}, ExpectedETag: `"revision"`,
	})
	if !errors.Is(err, nextcloud.InvalidArgument) {
		t.Fatalf("got %v, want invalid_argument", err)
	}
}
