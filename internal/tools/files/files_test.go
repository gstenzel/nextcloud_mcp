package files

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

const sampleHref = "/cloud/remote.php/dav/files/demo/docs/Work%20%26%20Life.txt"
const samplePath = "/docs/Work & Life.txt"

func fakeSession(request func(context.Context, nextcloud.Request) (nextcloud.Response, error)) *nextcloud.Session {
	return &nextcloud.Session{
		UserID: "demo", BaseURL: "https://cloud.example/cloud", Request: request,
	}
}

func multistatusFixture(responses ...string) nextcloud.Response {
	return nextcloud.Response{
		Status: 207,
		Body: []byte(`<d:multistatus xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns">` +
			strings.Join(responses, "") + "</d:multistatus>"),
	}
}

func davFixture(href string, id int64, folder bool, length int64) string {
	resourceType := ""
	if folder {
		resourceType = "<d:collection/>"
	}
	return fmt.Sprintf(`<d:response><d:href>%s</d:href>
	  <d:propstat><d:prop><oc:fileid>%d</oc:fileid><d:resourcetype>%s</d:resourcetype>
	  </d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
	  <d:propstat><d:prop><d:getetag>"revision"</d:getetag><d:getcontenttype>text/plain</d:getcontenttype>
	  <d:getcontentlength>%d</d:getcontentlength></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>
	  <d:propstat><d:prop><oc:fileid>777</oc:fileid></d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat>
	</d:response>`, href, id, resourceType, length)
}

func TestDefinitions(t *testing.T) {
	t.Parallel()
	const expected = 13
	definitions := Definitions()
	if len(definitions) != expected {
		t.Fatalf("got %d definitions, want %d", len(definitions), expected)
	}
	names := map[string]bool{}
	for _, definition := range definitions {
		if names[definition.Name] {
			t.Fatalf("duplicate tool %s", definition.Name)
		}
		names[definition.Name] = true
		if definition.NeedsWriteVerification == definition.ReadOnly {
			t.Fatalf("invalid activation metadata for %s", definition.Name)
		}
		if _, err := definition.InputSchema.Resolve(nil); err != nil {
			t.Fatalf("invalid input schema for %s: %v", definition.Name, err)
		}
		if _, err := json.Marshal(definition.OutputSchema); err != nil {
			t.Fatalf("invalid output schema for %s: %v", definition.Name, err)
		}
	}
}

func TestList(t *testing.T) {
	t.Parallel()
	session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		want := []string{"remote.php", "dav", "files", "demo", "docs"}
		if req.Method != "PROPFIND" || req.Header.Get("Depth") != "1" || !slices.Equal(req.Segments, want) ||
			!strings.Contains(string(req.Body), "<oc:fileid/>") {
			t.Fatalf("unexpected DAV list request: %+v", req)
		}
		return multistatusFixture(
			davFixture("/cloud/remote.php/dav/files/demo/docs/", 10, true, 0),
			davFixture(sampleHref, 11, false, 5),
			davFixture("/cloud/remote.php/dav/files/demo/docs/another.txt", 12, false, 12),
		), nil
	})
	out, err := list(t.Context(), session, listInput{Path: "/docs", Limit: new(1)})
	if err != nil || len(out.Items) != 1 || !out.Truncated {
		t.Fatalf("want one item and truncation: %+v, %v", out, err)
	}
	file := out.Items[0]
	if file.Path != samplePath || file.Name != "Work & Life.txt" || file.FileID != 11 || file.Kind != "file" ||
		file.ETag != `"revision"` || file.SizeBytes == nil || *file.SizeBytes != 5 {
		t.Fatalf("unexpected DAV file %+v", file)
	}
}

func TestStat(t *testing.T) {
	t.Parallel()
	session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		want := []string{"remote.php", "dav", "files", "demo", "docs", "Work & Life.txt"}
		if req.Method != "PROPFIND" || req.Header.Get("Depth") != "0" || !slices.Equal(req.Segments, want) {
			t.Fatalf("unexpected stat request: %+v", req)
		}
		return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
	})
	n, err := stat(t.Context(), session, statInput{Ref: reference{Path: new(samplePath)}})
	if err != nil || n.FileID != 11 || n.URL != "https://cloud.example/cloud/index.php/f/11" {
		t.Fatalf("unexpected stat result: %+v, %v", n, err)
	}
}

func TestStatRejectsUnsafeReferences(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"/../x", "/x//y", "/x/%2e%2e/y", "/x%2Fy", "/x\\y", "https://elsewhere.example/x", "//elsewhere.example/x",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := fakeSession(func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
				t.Fatal("invalid reference reached Nextcloud")
				return nextcloud.Response{}, nil
			})
			_, err := stat(t.Context(), s, statInput{Ref: reference{Path: new(name)}})
			if !errors.Is(err, nextcloud.InvalidArgument) {
				t.Fatalf("got %v, want invalid_argument", err)
			}
		})
	}
}

func TestResolveLink(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, link string
		wantCall   bool
	}{
		{name: "plain", link: "https://cloud.example/cloud/f/11", wantCall: true},
		{name: "index.php", link: "https://cloud.example/cloud/index.php/f/11", wantCall: true},
		{name: "external origin", link: "https://different.example/cloud/f/11"},
		{name: "encoded slash", link: "https://cloud.example/cloud/f%2F11"},
		{name: "outside mount", link: "https://cloud.example/f/11"},
		{name: "query", link: "https://cloud.example/cloud/f/11?key=data"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			called := false
			session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				called = true
				query := string(req.Body)
				if req.Method != "SEARCH" || !req.TrailingSlash || !slices.Equal(req.Segments, []string{"remote.php", "dav"}) ||
					!strings.Contains(query, "<d:href>/files/demo</d:href>") ||
					!strings.Contains(query, "<d:eq><d:prop><oc:fileid/>") ||
					!strings.Contains(query, "<d:literal>11</d:literal>") {
					t.Fatalf("unexpected file ID lookup: %+v", req)
				}
				return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
			})
			out, err := resolveLink(t.Context(), session, linkInput{URL: tc.link})
			if called != tc.wantCall {
				t.Fatalf("Nextcloud was called: %t, want %t", called, tc.wantCall)
			}
			if tc.wantCall && (err != nil || out.FileID != 11) ||
				!tc.wantCall && !errors.Is(err, nextcloud.InvalidArgument) {
				t.Fatalf("unexpected result %+v, %v", out, err)
			}
		})
	}
}

func TestReadText(t *testing.T) {
	t.Parallel()
	session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		switch req.Method {
		case "PROPFIND":
			return multistatusFixture(davFixture(sampleHref, 11, false, 22)), nil
		case http.MethodGet:
			if req.Header.Get("If-Match") != `"revision"` || req.MaxBytes != textLimit {
				t.Fatalf("unexpected GET request: %+v", req)
			}
			return nextcloud.Response{
				Status: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}},
				Body: []byte("\ufefffirst\r\nsecond\nthird"),
			}, nil
		default:
			t.Fatalf("unexpected method %s", req.Method)
			return nextcloud.Response{}, nil
		}
	})
	out, err := readText(t.Context(), session, textInput{
		Ref: reference{Path: new(samplePath)}, StartLine: new(2), MaxLines: new(1),
	})
	if err != nil || out.Text != "second\n" || out.NextLine != 3 || !out.Truncated {
		t.Fatalf("unexpected text page: %+v, %v", out, err)
	}
	session.Request = func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method == "PROPFIND" {
			return multistatusFixture(davFixture(sampleHref, 11, false, 3)), nil
		}
		return nextcloud.Response{Status: 200, Body: []byte("a\x00b")}, nil
	}
	_, err = readText(t.Context(), session, textInput{Ref: reference{Path: new(samplePath)}})
	if !errors.Is(err, nextcloud.Unsupported) {
		t.Fatalf("got %v for binary data marked as text", err)
	}
}

func TestDownloadChunk(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		etag, spans string
		want        error
	}{
		{name: "verified", etag: `"revision"`, spans: "bytes 1-3/5"},
		{name: "changed", etag: `"other"`, spans: "bytes 1-3/5", want: nextcloud.Conflict},
		{name: "unsatisfied range", etag: `"revision"`, spans: "bytes 1-4/5", want: nextcloud.Unavailable},
		{name: "unknown total", etag: `"revision"`, spans: "bytes 1-3/*", want: nextcloud.Unavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method == "PROPFIND" {
					return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
				}
				if req.Method != http.MethodGet || req.Header.Get("Range") != "bytes=1-3" ||
					req.Header.Get("If-Match") != `"revision"` || req.MaxBytes != 3 {
					t.Fatalf("unexpected chunk request: %+v", req)
				}
				headers := http.Header{}
				headers.Set("ETag", tc.etag)
				headers.Set("Content-Range", tc.spans)
				return nextcloud.Response{Status: 206, Header: headers, Body: []byte("bcd")}, nil
			})
			out, err := downloadChunk(t.Context(), session, chunkInput{
				Ref: reference{Path: new(samplePath)}, Length: new(3), Offset: 1, ExpectedETag: `"revision"`,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want == nil && (out.EOF || out.NextOffset != 4 || out.BytesBase64 != "YmNk" || out.TotalBytes != 5) {
				t.Fatalf("unexpected chunk: %+v", out)
			}
		})
	}
}
