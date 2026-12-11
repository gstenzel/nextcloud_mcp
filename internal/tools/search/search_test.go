package search

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestProviders(t *testing.T) {
	t.Parallel()
	a := adapter{allowed: map[string]bool{"files": true}}
	s := &nextcloud.Session{Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet || !slices.Equal(req.Segments, providersPath) ||
			req.Query.Get("format") != "json" || req.Header.Get("OCS-APIRequest") != "true" ||
			req.Header.Get("Accept") != "application/json" {
			t.Fatalf("unexpected providers request: %+v", req)
		}
		return nextcloud.Response{
			Status: 200,
			Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":200},"data":[
				{"id":"files","name":"Files","app":"files"},{"id":"external","name":"External search"}
			]}}`),
		}, nil
	}}
	out, err := a.list(t.Context(), s, struct{}{})
	if err != nil || len(out.Items) != 1 || out.Items[0].ID != "files" || out.Truncated {
		t.Fatalf("unexpected providers result: %+v, %v", out, err)
	}
}

func TestQuery(t *testing.T) {
	t.Parallel()
	a := adapter{allowed: map[string]bool{"files": true}}
	s := &nextcloud.Session{
		BaseURL: "https://cloud.example/cloud",
		Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
			want := []string{"ocs", "v2.php", "search", "providers", "files", "search"}
			if req.Method != http.MethodGet || !slices.Equal(req.Segments, want) ||
				req.Query.Get("term") != "a & b" || req.Query.Get("cursor") != "2" ||
				req.Query.Get("limit") != "2" || req.MaxBytes != responseLimit {
				t.Fatalf("unexpected query request: %+v", req)
			}
			return nextcloud.Response{
				Status: 200,
				Body: []byte(`{"ocs":{"meta":{"status":"ok","statuscode":100},"data":{
				  "entries":[
				    {"title":"A","resourceUrl":"https://cloud.example/cloud/index.php/f/7","attributes":{"fileId":"7","unrecognized":"drop"}},
				    {"title":"B","resourceUrl":"https://outside.example/cloud/f/8","attributes":{"fileId":"8"}}
				  ],"isPaginated":true,"cursor":4
				}}}`),
			}, nil
		},
	}
	out, err := a.query(t.Context(), s, queryInput{ProviderID: "files", Query: "a & b", Cursor: "2", Limit: new(2)})
	if err != nil || !out.IsPaginated || out.NextCursor != "4" || !out.Truncated || len(out.Items) != 2 {
		t.Fatalf("unexpected query result: %+v, %v", out, err)
	}
	one, two := out.Items[0], out.Items[1]
	if one.URL != "https://cloud.example/cloud/index.php/f/7" || one.Attributes == nil ||
		one.Attributes.FileID != 7 || two.URL != "" {
		t.Fatalf("unexpected link or attributes: %+v %+v", one, two)
	}
}

func TestQueryDenials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, provider, cursor string
		want                   error
	}{
		{name: "unknown provider", provider: "external", want: nextcloud.Forbidden},
		{name: "path in provider", provider: "../files", want: nextcloud.Forbidden},
		{name: "URL cursor", provider: "files", cursor: "https://outside.example", want: nextcloud.InvalidArgument},
	}
	a := adapter{allowed: map[string]bool{"files": true}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
				t.Fatal("invalid search made upstream request")
				return nextcloud.Response{}, nil
			}}
			_, err := a.query(t.Context(), s, queryInput{ProviderID: tc.provider, Query: "term", Cursor: tc.cursor})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestQueryRejectsOCSFailure(t *testing.T) {
	t.Parallel()
	a := adapter{allowed: map[string]bool{"files": true}}
	s := &nextcloud.Session{
		Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
			return nextcloud.Response{
				Status: 200,
				Body:   []byte(`{"ocs":{"meta":{"status":"failure","statuscode":403,"message":"ignored"},"data":[]}}`),
			}, nil
		},
	}
	_, err := a.query(t.Context(), s, queryInput{ProviderID: "files", Query: "term"})
	if !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("got %v, want forbidden", err)
	}
}
