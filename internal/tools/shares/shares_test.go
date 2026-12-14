package shares

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const sampleShare = `{"id":"7","share_type":3,"path":"/Projects/brief.md","permissions":1,"url":"https://cloud.example.test/nc/index.php/s/abc123","token":"secret-token","password":"secret-password","note":"Project brief"}`

func envelope(data string) nextcloud.Response {
	return nextcloud.Response{Status: http.StatusOK, Body: fmt.Appendf(nil, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":%s}}`, data)}
}

func fixture(t *testing.T, run func(nextcloud.Request) (nextcloud.Response, error)) *nextcloud.Session {
	t.Helper()
	return &nextcloud.Session{BaseURL: "https://cloud.example.test/nc", UserID: "test-user", Request: func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Header.Get("OCS-APIRequest") != "true" || req.Query.Get("format") != "json" || !slices.Equal(req.Segments[:len(base)], base) || !slices.Equal(req.Expected, []int{200}) {
			t.Fatalf("invalid OCS request: %+v", req)
		}
		return run(req)
	}}
}

func TestCreateShareAndLinkHaveSeparateEffects(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"user", "group", "link"} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			calls := 0
			session := fixture(t, func(req nextcloud.Request) (nextcloud.Response, error) {
				calls++
				if req.Method != http.MethodPost || !slices.Equal(req.Segments, append(append([]string{}, base...), "shares")) || req.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Fatal("wrong create contract")
				}
				values, err := url.ParseQuery(string(req.Body))
				if err != nil {
					t.Fatal(err)
				}
				if values.Get("sendMail") != "false" || values.Get("permissions") != "1" || values.Get("path") != "/Projects/brief.md" {
					t.Fatalf("unsafe defaults: %v", values)
				}
				want := map[string]string{"user": "0", "group": "1", "link": "3"}[typ]
				if values.Get("shareType") != want {
					t.Fatal("wrong share type")
				}
				if typ == "link" {
					if values.Get("password") != "fixture-password" || values.Get("expireDate") != "2027-01-30" || values.Has("shareWith") {
						t.Fatal("incorrect public link fields")
					}
				} else if values.Get("shareWith") != "project-team" || values.Has("password") {
					t.Fatal("incorrect local recipient fields")
				}
				return envelope(strings.Replace(sampleShare, `"share_type":3`, `"share_type":`+want, 1)), nil
			})
			var got share
			var err error
			if typ == "link" {
				got, err = createLink(t.Context(), session, linkInput{Path: "/Projects/brief.md", Password: "fixture-password", ExpireDate: "2027-01-30"})
			} else {
				got, err = createShare(t.Context(), session, createInput{Path: "/Projects/brief.md", RecipientType: typ, RecipientID: "project-team"})
			}
			if err != nil || calls != 1 || got.ID != "7" || got.URL == "" {
				t.Fatalf("create = %+v, %v, %d calls", got, err, calls)
			}
			serialized, _ := json.Marshal(got)
			if strings.Contains(string(serialized), "secret-") {
				t.Fatal("returned secret")
			}
		})
	}
}

func TestUpdatePreservesUnspecifiedFieldsAndChecksIdentity(t *testing.T) {
	t.Parallel()
	calls := 0
	session := fixture(t, func(req nextcloud.Request) (nextcloud.Response, error) {
		calls++
		if !slices.Equal(req.Segments, append(append([]string{}, base...), "shares", "7")) {
			t.Fatal("wrong share route")
		}
		if calls == 1 {
			if req.Method != http.MethodGet {
				t.Fatal("missing current type check")
			}
			return envelope("[" + sampleShare + "]"), nil
		}
		values, _ := url.ParseQuery(string(req.Body))
		if req.Method != http.MethodPut || len(values) != 2 || values.Get("sendMail") != "false" || !values.Has("password") || values.Get("password") != "" {
			t.Fatalf("partial update contract: %s %v", req.Method, values)
		}
		return envelope(sampleShare), nil
	})
	result, err := updateShare(t.Context(), session, updateInput{reference: reference{ID: "7"}, Password: new("")})
	if err != nil || calls != 2 || result.ID != "7" {
		t.Fatalf("update = %+v %v", result, err)
	}
}

func TestInvalidWritesDoNotReachUpstream(t *testing.T) {
	t.Parallel()
	session := &nextcloud.Session{Request: func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		t.Fatal("invalid arguments reached upstream")
		return nextcloud.Response{}, nil
	}}
	tests := []func() error{
		func() error {
			_, err := createShare(t.Context(), session, createInput{Path: "../secret", RecipientType: "user", RecipientID: "alice"})
			return err
		},
		func() error {
			_, err := createShare(t.Context(), session, createInput{Path: "/file", RecipientType: "email", RecipientID: "user@example.test"})
			return err
		},
		func() error {
			_, err := createLink(t.Context(), session, linkInput{Path: "/file", ExpireDate: "2027-02-31"})
			return err
		},
		func() error {
			_, err := updateShare(t.Context(), session, updateInput{reference: reference{ID: "7"}})
			return err
		},
		func() error { _, err := deleteShare(t.Context(), session, reference{ID: "7/../8"}); return err },
	}
	for i, run := range tests {
		if err := run(); !errors.Is(err, nextcloud.InvalidArgument) {
			t.Fatalf("case %d: %v", i, err)
		}
	}
}

func TestDeleteDoesNotClaimSuccessOnOCSFailure(t *testing.T) {
	t.Parallel()
	session := fixture(t, func(req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodDelete || req.Segments[len(req.Segments)-1] != "7" || len(req.Body) != 0 {
			t.Fatal("wrong revoke contract")
		}
		return nextcloud.Response{Status: 200, Body: []byte(`{"ocs":{"meta":{"status":"failure","statuscode":403},"data":[]}}`)}, nil
	})
	out, err := deleteShare(t.Context(), session, reference{ID: "7"})
	if err == nil || out.Deleted {
		t.Fatal("false revoke success")
	}
	session = fixture(t, func(nextcloud.Request) (nextcloud.Response, error) { return envelope(`[]`), nil })
	out, err = deleteShare(t.Context(), session, reference{ID: "7"})
	if err != nil || !out.Deleted || out.ID != "7" {
		t.Fatalf("revoke: %+v %v", out, err)
	}
}

func TestShareRecipientLookupIsLocalBoundedAndDeduplicated(t *testing.T) {
	t.Parallel()
	session := fixture(t, func(req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet || req.Segments[len(req.Segments)-1] != "sharees" || req.Query.Get("lookup") != "false" || !slices.Equal(req.Query["shareType[]"], []string{"0", "1"}) || req.Query.Get("search") != "project" || req.Query.Get("perPage") != "2" {
			t.Fatal("incorrect recipient search")
		}
		return envelope(`{"exact":{"users":[{"label":"Alice","value":{"shareType":0,"shareWith":"alice"}}],"groups":[]},"users":[{"label":"Alice","value":{"shareType":0,"shareWith":"alice"}},{"label":"Email","value":{"shareType":4,"shareWith":"mail@example.test"}}],"groups":[{"label":"Project","value":{"shareType":1,"shareWith":"project"}}]}`), nil
	})
	out, err := searchRecipients(t.Context(), session, recipientInput{Query: "project", Limit: new(2)})
	if err != nil || len(out.Items) != 2 || out.Items[0].ID != "alice" || out.Items[1].Type != "group" {
		t.Fatalf("recipients: %+v %v", out, err)
	}
}

func TestListStripsExternalLinksAndBoundsResults(t *testing.T) {
	t.Parallel()
	raw := strings.Replace(sampleShare, "https://cloud.example.test/nc/index.php/s/abc123", "https://external.example.test/s/abc123", 1)
	session := fixture(t, func(req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method != http.MethodGet || req.Query.Get("shared_with_me") != "true" || req.Query.Get("path") != "/Projects/brief.md" {
			t.Fatal("incorrect list query")
		}
		return envelope("[" + raw + "," + raw + "]"), nil
	})
	out, err := listShares(t.Context(), session, listInput{Path: "/Projects/brief.md", SharedWithMe: true, Limit: new(1)})
	if err != nil || len(out.Items) != 1 || !out.Truncated || out.Items[0].URL != "" {
		t.Fatalf("list: %+v %v", out, err)
	}
}

func TestRecipientServerPageCapPreservesNextPageSignal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, link string
		truncated  bool
	}{
		{name: "capped page has next", link: `<https://cloud.example.test/nc/ocs/v2.php/apps/files_sharing/api/v1/sharees?page=2&perPage=1>; rel="next"`, truncated: true},
		{name: "multiple relations", link: `<https://outside.example/never-follow>; rel="prev next"`, truncated: true},
		{name: "previous only", link: `<https://cloud.example.test/previous>; rel=prev`},
		{name: "no next link"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			session := fixture(t, func(req nextcloud.Request) (nextcloud.Response, error) {
				calls++
				if calls != 1 || req.Query.Get("perPage") != "100" || req.Segments[len(req.Segments)-1] != "sharees" {
					t.Fatal("unexpected pagination request or link followed")
				}
				out := envelope(`{"exact":{"users":[],"groups":[]},"users":[{"label":"Alice","value":{"shareType":0,"shareWith":"alice"}}],"groups":[]}`)
				out.Header = http.Header{"Link": {test.link}}
				return out, nil
			})
			out, err := searchRecipients(t.Context(), session, recipientInput{Query: "ali", Limit: new(100)})
			if err != nil || calls != 1 || len(out.Items) != 1 || out.Truncated != test.truncated {
				t.Fatalf("capped page result: %+v %v calls=%d", out, err, calls)
			}
		})
	}
}
