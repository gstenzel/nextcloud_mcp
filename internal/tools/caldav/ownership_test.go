package caldav

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const alicePrincipal = "/cloud/remote.php/dav/principals/users/alice/"

func ownershipRequest(req nextcloud.Request) bool {
	return req.Method == "PROPFIND" && strings.Contains(string(req.Body), "<d:owner/>")
}

func ownerProperties(owner, current string) string {
	return `<d:owner><d:href>` + xmlText(owner) + `</d:href></d:owner>` +
		`<d:current-user-principal><d:href>` + xmlText(current) + `</d:href></d:current-user-principal>`
}

func ownedCollectionFixture(id string) nextcloud.Response {
	return multistatusFixture(responseFixture(calFixtureRoot+url.PathEscape(id)+"/", ownerProperties(alicePrincipal, alicePrincipal)))
}

func TestTaskListDeletionRequiresUnambiguousOwnerProof(t *testing.T) {
	t.Parallel()
	valid := ownerProperties(alicePrincipal, alicePrincipal)
	for _, tc := range []struct {
		name    string
		props   string
		failed  bool
		allowed bool
	}{
		{name: "owned", props: valid, allowed: true},
		{name: "absolute owner and relative principal", props: ownerProperties("https://CLOUD.example:443"+alicePrincipal, strings.TrimSuffix(alicePrincipal, "/")), allowed: true},
		{name: "equivalent percent encoding", props: ownerProperties(strings.Replace(alicePrincipal, "alice", "%61lice", 1), "https://cloud.example"+alicePrincipal), allowed: true},
		{name: "shared from another user", props: ownerProperties(strings.Replace(alicePrincipal, "alice", "bob", 1), alicePrincipal)},
		{name: "missing owner", props: `<d:current-user-principal><d:href>` + alicePrincipal + `</d:href></d:current-user-principal>`},
		{name: "missing current principal", props: `<d:owner><d:href>` + alicePrincipal + `</d:href></d:owner>`},
		{name: "failed properties", props: valid, failed: true},
		{name: "same foreign origin", props: ownerProperties("https://other.example"+alicePrincipal, "https://other.example"+alicePrincipal)},
		{name: "foreign owner origin", props: ownerProperties("https://other.example"+alicePrincipal, alicePrincipal)},
		{name: "protocol relative", props: ownerProperties("//cloud.example"+alicePrincipal, alicePrincipal)},
		{name: "outside configured base", props: ownerProperties("/elsewhere/principals/alice/", "/elsewhere/principals/alice/")},
		{name: "query on principal", props: ownerProperties(alicePrincipal+"?user=bob", alicePrincipal)},
		{name: "encoded path separator", props: ownerProperties(strings.Replace(alicePrincipal, "users/alice", "users%2Falice", 1), alicePrincipal)},
		{name: "ambiguous owner properties", props: valid + `<d:owner><d:href>` + alicePrincipal + `</d:href></d:owner>`},
		{name: "ambiguous owner hrefs", props: strings.Replace(valid, `</d:owner>`, `<d:href>`+alicePrincipal+`</d:href></d:owner>`, 1)},
		{name: "unauthenticated principal", props: `<d:owner><d:href>` + alicePrincipal + `</d:href></d:owner><d:current-user-principal><d:unauthenticated/></d:current-user-principal>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted, reported := false, false
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if ownershipRequest(req) {
					if req.Header.Get("Depth") != "0" || !req.TrailingSlash || !slices.Equal(req.Segments, []string{"remote.php", "dav", "calendars", "alice", "work"}) || !strings.Contains(string(req.Body), "<d:current-user-principal/>") {
						t.Fatalf("invalid ownership discovery: %+v", req)
					}
					row := responseFixture(calFixtureRoot+"work/", tc.props)
					if tc.failed {
						row = strings.Replace(row, "HTTP/1.1 200 OK", "HTTP/1.1 403 Forbidden", 1)
					}
					return multistatusFixture(row), nil
				}
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case "REPORT":
					reported = true
					if !tc.allowed {
						t.Fatal("unowned list was enumerated for deletion")
					}
					return multistatusFixture(), nil
				case http.MethodDelete:
					deleted = true
					if !tc.allowed {
						t.Fatal("unowned list reached DELETE")
					}
					return nextcloud.Response{Status: http.StatusNoContent}, nil
				}
				t.Fatalf("unexpected method %s", req.Method)
				return nextcloud.Response{}, nil
			})
			out, err := deleteTaskList(t.Context(), s, CollectionDelete{CalendarID: "work"})
			if tc.allowed {
				if err != nil || !out.Deleted || !deleted || !reported {
					t.Fatalf("owned deletion = %+v, %v", out, err)
				}
			} else if !errors.Is(err, nextcloud.Forbidden) || out.Deleted || deleted || reported {
				t.Fatalf("unproven deletion = %+v, %v", out, err)
			}
		})
	}
}

func TestOwnerProofRejectsFailedDuplicateAndForeignResponseRows(t *testing.T) {
	t.Parallel()
	valid := responseFixture(calFixtureRoot+"work/", ownerProperties(alicePrincipal, alicePrincipal))
	owner := `<d:owner><d:href>` + alicePrincipal + `</d:href></d:owner>`
	for _, body := range []nextcloud.Response{
		multistatusFixture(valid, valid),
		multistatusFixture(strings.Replace(valid, calFixtureRoot+"work/", calFixtureRoot+"another/", 1)),
		multistatusFixture(strings.Replace(valid, calFixtureRoot+"work/", "https://other.example"+calFixtureRoot+"work/", 1)),
		multistatusFixture(strings.Replace(valid, `</d:response>`, `<d:propstat><d:prop>`+owner+`</d:prop><d:status>HTTP/1.1 404 Not Found</d:status></d:propstat></d:response>`, 1)),
		multistatusFixture(strings.Replace(valid, `</d:propstat>`, `</d:propstat><d:propstat><d:prop>`+owner+`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>`, 1)),
	} {
		s := fakeSession(func(context.Context, nextcloud.Request) (nextcloud.Response, error) { return body, nil })
		if err := requireOwnedCollection(t.Context(), s, "work"); !errors.Is(err, nextcloud.Forbidden) {
			t.Fatalf("ambiguous/foreign ownership accepted: %v", err)
		}
	}
}

func TestTaskMoveRequiresOwnedSource(t *testing.T) {
	t.Parallel()
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if ownershipRequest(req) {
			return multistatusFixture(responseFixture(calFixtureRoot+"work/", ownerProperties(strings.Replace(alicePrincipal, "alice", "bob", 1), alicePrincipal))), nil
		}
		switch req.Method {
		case "PROPFIND":
			if req.Segments[len(req.Segments)-1] != "work" {
				t.Fatal("shared source reached destination check")
			}
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
		case http.MethodGet:
			return fixtureResponse(taskFixture, `"v1"`, http.StatusOK), nil
		default:
			t.Fatalf("shared source reached %s before complete hierarchy can be proven", req.Method)
		}
		return nextcloud.Response{}, nil
	})
	if _, err := taskMove(t.Context(), s, Move{Ref: testRef, ExpectedETag: `"v1"`, DestinationCalendarID: "other"}); !errors.Is(err, nextcloud.Forbidden) {
		t.Fatalf("shared-source move accepted: %v", err)
	}
}
