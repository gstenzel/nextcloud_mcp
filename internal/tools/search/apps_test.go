package search

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func appEnvelope(data string) nextcloud.Response {
	return nextcloud.Response{Status: 200, Body: fmt.Appendf(nil, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":%s}}`, data)}
}

func TestAppSearchDiscoversProviderAndPreservesOpaqueCursor(t *testing.T) {
	t.Parallel()
	calls := 0
	session := &nextcloud.Session{BaseURL: "https://cloud.example/nc", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		calls++
		if req.Method != http.MethodGet {
			t.Fatal("search wrote")
		}
		if calls == 1 {
			if !slices.Equal(req.Segments, providersPath) {
				t.Fatal("missing discovery")
			}
			return appEnvelope(`[{"id":"mail-messages","name":"Mail","appId":"mail","filters":{"term":"string"}}]`), nil
		}
		if !slices.Equal(req.Segments, append(append([]string{}, providersPath...), "mail-messages", "search")) || req.Query.Get("cursor") != "opaque/token+value" || req.Query.Get("limit") != "2" {
			t.Fatal("incorrect provider/cursor mapping")
		}
		return appEnvelope(`{"entries":[{"title":"Meeting","subline":"Agenda","resourceUrl":"/nc/index.php/apps/mail/box/7?thread=1#message","attributes":{"accountId":"2","nested":{"password":"drop"}}}],"isPaginated":true,"cursor":"next-token"}`), nil
	}}
	out, err := queryApp(t.Context(), session, queryInput{ProviderID: "mail-messages", Query: "meeting", Cursor: "opaque/token+value", Limit: new(2)})
	if err != nil || calls != 2 || len(out.Items) != 1 || out.NextCursor != "next-token" || out.Items[0].URL != "https://cloud.example/nc/index.php/apps/mail/box/7?thread=1#message" || len(out.Items[0].Attributes) != 1 {
		t.Fatalf("search: %+v %v", out, err)
	}
}

func TestAppSearchDoesNotInvokeUndiscoveredProvider(t *testing.T) {
	t.Parallel()
	calls := 0
	session := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		calls++
		if !slices.Equal(req.Segments, providersPath) {
			t.Fatal("unknown provider invoked")
		}
		return appEnvelope(`[{"id":"files","name":"Files","appId":"files"}]`), nil
	}}
	_, err := queryApp(t.Context(), session, queryInput{ProviderID: "mail-messages", Query: "meeting"})
	if !errors.Is(err, nextcloud.Unsupported) || calls != 1 {
		t.Fatalf("unknown provider = %v calls=%d", err, calls)
	}
}

func TestAppResultURLRejectsExternalAndEscapedTraversal(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"https://outside.example/nc/apps/mail/1", "https://cloud.example/nc/apps/mail/%2e%2e/secret", "/nc/ocs/v2.php/cloud/users", "javascript:alert(1)", "https://user@cloud.example/nc/apps/mail/1"} {
		if got := appResultURL("https://cloud.example/nc", raw); got != "" {
			t.Fatalf("accepted %q as %q", raw, got)
		}
	}
}

func TestAppSearchHandlesNativeAttributeShapes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, raw string
		wantCount int
		wantError bool
	}{
		{name: "native empty array", raw: `[]`},
		{name: "empty array whitespace", raw: `[ ]`},
		{name: "empty object", raw: `{}`},
		{name: "populated object", raw: `{"pageId":"7","nested":{"ignored":true}}`, wantCount: 1},
		{name: "nonempty array", raw: `[{}]`, wantError: true},
		{name: "scalar", raw: `"invalid"`, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			session := &nextcloud.Session{BaseURL: "https://cloud.example/nc", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				calls++
				if calls == 1 {
					return appEnvelope(`[{"id":"collectives-pages","name":"Collectives pages","appId":"collectives"}]`), nil
				}
				if calls != 2 || req.Method != http.MethodGet {
					t.Fatal("unexpected search action")
				}
				return appEnvelope(`{"entries":[{"title":"Notes","resourceUrl":"/nc/index.php/apps/collectives/Team/Notes-7","attributes":` + test.raw + `}],"isPaginated":false,"cursor":null}`), nil
			}}
			out, err := queryApp(t.Context(), session, queryInput{ProviderID: "collectives-pages", Query: "notes"})
			if test.wantError {
				if !errors.Is(err, nextcloud.Unavailable) {
					t.Fatalf("malformed attributes accepted: %+v %v", out, err)
				}
				return
			}
			if err != nil || len(out.Items) != 1 || len(out.Items[0].Attributes) != test.wantCount {
				t.Fatalf("native attributes: %+v %v", out, err)
			}
		})
	}
}
