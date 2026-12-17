package files

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestEditTextAppliesAtomicallyWithETag(t *testing.T) {
	t.Parallel()
	writes := 0
	s := fakeSession(func(_ context.Context, r nextcloud.Request) (nextcloud.Response, error) {
		switch r.Method {
		case "PROPFIND":
			return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
		case "GET":
			if r.Header.Get("If-Match") != `"revision"` {
				t.Fatal("missing conditional read")
			}
			return nextcloud.Response{Status: 200, Body: []byte("one two")}, nil
		case "PUT":
			writes++
			if string(r.Body) != "eins zwei" || r.Header.Get("If-Match") != `"revision"` {
				t.Fatalf("bad write: %+v", r)
			}
			return nextcloud.Response{Status: http.StatusNoContent}, nil
		default:
			t.Fatalf("unexpected method %s", r.Method)
			return nextcloud.Response{}, nil
		}
	})
	_, err := editText(t.Context(), s, editInput{Ref: reference{Path: new(samplePath)}, ExpectedETag: `"revision"`, Edits: []textEdit{{"one", "eins"}, {"two", "zwei"}}})
	if err != nil || writes != 1 {
		t.Fatalf("writes=%d err=%v", writes, err)
	}
}

func TestEditTextRejectsAmbiguousLaterEditWithoutWrite(t *testing.T) {
	t.Parallel()
	s := fakeSession(func(_ context.Context, r nextcloud.Request) (nextcloud.Response, error) {
		switch r.Method {
		case "PROPFIND":
			return multistatusFixture(davFixture(sampleHref, 11, false, 5)), nil
		case "GET":
			return nextcloud.Response{Status: 200, Body: []byte("one two two")}, nil
		default:
			t.Fatal("invalid patch wrote content")
			return nextcloud.Response{}, nil
		}
	})
	_, err := editText(t.Context(), s, editInput{Ref: reference{Path: new(samplePath)}, ExpectedETag: `"revision"`, Edits: []textEdit{{"one", "eins"}, {"two", "zwei"}}})
	if !errors.Is(err, nextcloud.Conflict) {
		t.Fatalf("got %v", err)
	}
}

func TestEditTextRejectsOverlappingMatchesWithoutWrite(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ content, match string }{{"banana", "ana"}, {"äää", "ää"}} {
		t.Run(test.content, func(t *testing.T) {
			t.Parallel()
			writes := 0
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(davFixture(sampleHref, 11, false, int64(len(test.content)))), nil
				case "GET":
					return nextcloud.Response{Status: 200, Body: []byte(test.content)}, nil
				case "PUT":
					writes++
					return nextcloud.Response{Status: 204}, nil
				default:
					t.Fatalf("unexpected method %s", req.Method)
					return nextcloud.Response{}, nil
				}
			})
			_, err := editText(t.Context(), s, editInput{Ref: reference{Path: new(samplePath)}, ExpectedETag: `"revision"`, Edits: []textEdit{{OldText: test.match, NewText: "X"}}})
			if !errors.Is(err, nextcloud.Conflict) || writes != 0 {
				t.Fatalf("ambiguous overlap: err=%v writes=%d", err, writes)
			}
		})
	}
}
