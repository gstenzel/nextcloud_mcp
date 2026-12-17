package caldav

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestCreateCollectionsSpecifyOnlyRequestedComponent(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{eventKind, taskKind} {
		t.Run(kind, func(t *testing.T) {
			requests := 0
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				requests++
				if req.Method != "MKCALENDAR" || !req.TrailingSlash || req.Header.Get("If-None-Match") != "*" ||
					!slices.Equal(req.Segments, []string{"remote.php", "dav", "calendars", "alice", "my-list"}) ||
					!slices.Equal(req.Expected, []int{201}) {
					t.Fatalf("unexpected collection create: %+v", req)
				}
				var doc struct {
					XMLName xml.Name `xml:"urn:ietf:params:xml:ns:caldav mkcalendar"`
					Set     struct {
						Prop struct {
							Name  string `xml:"DAV: displayname"`
							Color string `xml:"http://apple.com/ns/ical/ calendar-color"`
							Kinds struct {
								Components []struct {
									Name string `xml:"name,attr"`
								} `xml:"urn:ietf:params:xml:ns:caldav comp"`
							} `xml:"urn:ietf:params:xml:ns:caldav supported-calendar-component-set"`
						} `xml:"DAV: prop"`
					} `xml:"DAV: set"`
				}
				if xml.Unmarshal(req.Body, &doc) != nil || doc.Set.Prop.Name != "Plans <&> work" || doc.Set.Prop.Color != "#12345678" ||
					len(doc.Set.Prop.Kinds.Components) != 1 || doc.Set.Prop.Kinds.Components[0].Name != kind {
					t.Fatalf("invalid collection XML: %s", req.Body)
				}
				return nextcloud.Response{Status: http.StatusCreated}, nil
			})
			out, err := createCollection(t.Context(), s, CollectionCreate{CalendarID: "my-list", Name: "Plans <&> work", Color: "#12345678"}, kind)
			if err != nil || requests != 1 || out.CalendarID != "my-list" || !slices.Equal(out.Components, []string{kind}) || out.ReadOnly == nil || *out.ReadOnly || out.SupportsEvents != (kind == eventKind) || out.SupportsTasks != (kind == taskKind) {
				t.Fatalf("created collection = %+v, %v; requests %d", out, err, requests)
			}
		})
	}
}

func TestCollectionMetadataChecksEveryPropstat(t *testing.T) {
	t.Parallel()
	for _, success := range []bool{true, false} {
		t.Run(map[bool]string{true: "all accepted", false: "one rejected"}[success], func(t *testing.T) {
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method == "PROPFIND" {
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				}
				if req.Method != "PROPPATCH" || !strings.Contains(string(req.Body), `<d:displayname>New &lt;name&gt;</d:displayname>`) || !strings.Contains(string(req.Body), `<a:calendar-color>#abcdef</a:calendar-color>`) {
					t.Fatalf("unexpected metadata update: %+v", req)
				}
				status := "HTTP/1.1 200 OK"
				if !success {
					status = "HTTP/1.1 403 Forbidden"
				}
				return multistatusFixture(`<d:response><d:href>` + calFixtureRoot + `work/</d:href>` +
					`<d:propstat><d:prop><d:displayname/></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>` +
					`<d:propstat><d:prop><a:calendar-color/></d:prop><d:status>` + status + `</d:status></d:propstat></d:response>`), nil
			})
			name, color := "New <name>", "#abcdef"
			out, err := updateCollection(t.Context(), s, CollectionUpdate{CalendarID: "work", Name: &name, Color: &color}, taskKind)
			if success && (err != nil || out.Name != name || out.Color != color) || !success && !errors.Is(err, nextcloud.Unavailable) {
				t.Fatalf("metadata update = %+v, %v", out, err)
			}
		})
	}
}

func TestCollectionCreationDoesNotRetryConflicts(t *testing.T) {
	t.Parallel()
	calls := 0
	s := fakeSession(func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		calls++
		return nextcloud.Response{}, nextcloud.Conflict
	})
	if _, err := createCollection(t.Context(), s, CollectionCreate{CalendarID: "work", Name: "Work"}, taskKind); !errors.Is(err, nextcloud.Conflict) || calls != 1 {
		t.Fatalf("creation retried or hid collision: %v, %d calls", err, calls)
	}
	for _, in := range []CollectionCreate{
		{CalendarID: "../other", Name: "Work"},
		{CalendarID: "work", Name: ""},
		{CalendarID: "work", Name: "Work", Color: "red"},
		{CalendarID: "work", Name: "Work", Color: "#12345g"},
	} {
		if _, err := createCollection(t.Context(), s, in, taskKind); !errors.Is(err, nextcloud.InvalidArgument) {
			t.Fatalf("invalid create accepted: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("invalid collection input reached server: %d calls", calls)
	}
}

func TestDeleteTaskListRejectsMixedAndScheduledCollections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kinds, body string
		want              error
		deleted           bool
	}{
		{"mixed calendar", `<c:comp name="VTODO"/><c:comp name="VEVENT"/>`, taskFixture, nextcloud.Unsupported, false},
		{"scheduled task", `<c:comp name="VTODO"/>`, strings.Replace(taskFixture, "END:VTODO", "ATTENDEE:mailto:someone@example.org\r\nEND:VTODO", 1), nextcloud.Unsupported, false},
		{"all tasks", `<c:comp name="VTODO"/>`, strings.Replace(taskFixture, "END:VTODO", "RRULE:FREQ=DAILY\r\nEND:VTODO", 1), nil, true},
		{"empty list", `<c:comp name="VTODO"/>`, "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deleted := false
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if ownershipRequest(req) {
					return ownedCollectionFixture("work"), nil
				}
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", tc.kinds)), nil
				case "REPORT":
					if strings.Contains(tc.kinds, "VEVENT") {
						t.Fatal("mixed calendar should be rejected before task enumeration")
					}
					if tc.body == "" {
						return multistatusFixture(), nil
					}
					return multistatusFixture(objectFixture(calFixtureRoot+"work/resource.ics", tc.body)), nil
				case http.MethodDelete:
					if !tc.deleted || !req.TrailingSlash || !slices.Equal(req.Segments, []string{"remote.php", "dav", "calendars", "alice", "work"}) {
						t.Fatalf("unsafe collection delete: %+v", req)
					}
					deleted = true
					return nextcloud.Response{Status: http.StatusNoContent}, nil
				}
				t.Fatalf("unexpected request: %s", req.Method)
				return nextcloud.Response{}, nil
			})
			out, err := deleteTaskList(t.Context(), s, CollectionDelete{CalendarID: "work"})
			if !errors.Is(err, tc.want) || deleted != tc.deleted || out.Deleted != tc.deleted {
				t.Fatalf("delete list = %+v, %v; deleted=%v", out, err, deleted)
			}
		})
	}
}
