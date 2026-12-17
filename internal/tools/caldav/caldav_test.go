package caldav

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const (
	calFixtureRoot = "/cloud/remote.php/dav/calendars/alice/"
	eventFixture   = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:test-event\r\nDTSTAMP:20261210T100000Z\r\n" +
		"DTSTART;VALUE=DATE:20261212\r\nDTEND;VALUE=DATE:20261213\r\n" +
		"SUMMARY:Team\\, check-in\r\nX-KEEP:original\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	taskFixture = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n" +
		"BEGIN:VTODO\r\nUID:test-task\r\nDTSTAMP:20261210T100000Z\r\n" +
		"DTSTART:20261212T100000Z\r\nDUE:20261212T120000Z\r\n" +
		"SUMMARY:Task\r\nDESCRIPTION:Retain or clear\r\nPRIORITY:3\r\nSTATUS:NEEDS-ACTION\r\n" +
		"X-KEEP:original\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
)

var testRef = EntityRef{CalendarID: "work", ResourceID: "resource.ics"}

func fakeSession(request func(context.Context, nextcloud.Request) (nextcloud.Response, error)) *nextcloud.Session {
	return &nextcloud.Session{BaseURL: "https://cloud.example/cloud", UserID: "alice", Request: request}
}

func multistatusFixture(rows ...string) nextcloud.Response {
	doc := `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"
	xmlns:oc="http://owncloud.org/ns" xmlns:a="http://apple.com/ns/ical/">` +
		strings.Join(rows, "") + `</d:multistatus>`
	return nextcloud.Response{Status: http.StatusMultiStatus, Body: []byte(doc)}
}

func responseFixture(href, props string) string {
	return fmt.Sprintf(`<d:response><d:href>%s</d:href><d:propstat><d:prop>%s</d:prop>
		<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, href, props)
}

func collectionFixture(href, kinds string) string {
	props := `<d:resourcetype><d:collection/><c:calendar/></d:resourcetype>
		<d:displayname>Working group</d:displayname><a:calendar-color>#001122</a:calendar-color>
		<oc:read-only>0</oc:read-only><c:supported-calendar-component-set>` +
		kinds + `</c:supported-calendar-component-set>`
	return responseFixture(href, props)
}

func objectFixture(href, body string) string {
	var escaped bytes.Buffer
	_ = xml.EscapeText(&escaped, []byte(body))
	return responseFixture(href, "<d:getetag>&quot;v1&quot;</d:getetag><c:calendar-data>"+
		escaped.String()+"</c:calendar-data>")
}

func fixtureResponse(body, etag string, status int) nextcloud.Response {
	h := http.Header{}
	h.Set("ETag", etag)
	return nextcloud.Response{Status: status, Body: []byte(body), Header: h}
}

func TestCalDAVCollectionBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, href, want string
	}{
		{name: "decoded child", href: calFixtureRoot + "Work%20list/", want: "Work list"},
		{name: "same origin", href: "https://cloud.example" + calFixtureRoot + "work/", want: "work"},
		{name: "other account", href: "/cloud/remote.php/dav/calendars/bob/work/"},
		{name: "other origin", href: "https://other.example" + calFixtureRoot + "work/"},
		{name: "protocol relative", href: "//cloud.example" + calFixtureRoot + "work/"},
		{name: "encoded slash", href: calFixtureRoot + "work%2Fchild/"},
		{name: "encoded prefix slash", href: "/cloud/remote.php/dav/calendars%2Falice/work/"},
		{name: "double encoding", href: calFixtureRoot + "work%252Fchild/"},
		{name: "traversal", href: calFixtureRoot + "%2e%2e/"},
		{name: "descendant", href: calFixtureRoot + "work/child/"},
		{name: "query", href: calFixtureRoot + "work/?mode=other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fakeSession(nil)
			if got := hrefID(s, tc.href, home(s)); got != tc.want {
				t.Fatalf("hrefID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCalDAVDiscoveryAndEventReport(t *testing.T) {
	t.Parallel()
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if !req.TrailingSlash || !slices.Equal(req.Expected, []int{http.StatusMultiStatus}) {
			t.Fatalf("unexpected DAV request options: %+v", req)
		}
		switch req.Method {
		case "PROPFIND":
			if got := strings.Join(req.Segments, "/"); got == "remote.php/dav/calendars/alice" {
				return multistatusFixture(
					collectionFixture(calFixtureRoot+"work/", `<c:comp name="VEVENT"/>`),
					collectionFixture(calFixtureRoot+"todo/", `<c:comp name="VTODO"/>`),
					collectionFixture("https://else.example"+calFixtureRoot+"fake/", `<c:comp name="VEVENT"/>`),
				), nil
			} else if got != "remote.php/dav/calendars/alice/work" || req.Header.Get("Depth") != "0" {
				t.Fatalf("unexpected collection discovery: %+v", req)
			}
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VEVENT"/>`)), nil
		case "REPORT":
			if !strings.Contains(string(req.Body), `start="20261210T110000Z" end="20261214T110000Z"`) ||
				!strings.Contains(string(req.Body), `<c:comp-filter name="VEVENT">`) || req.Header.Get("Depth") != "1" {
				t.Fatalf("unexpected report: %s", req.Body)
			}
			return multistatusFixture(
				objectFixture(calFixtureRoot+"work/resource.ics", eventFixture),
				objectFixture(calFixtureRoot+"work/task.ics", taskFixture),
			), nil
		}
		return nextcloud.Response{}, nextcloud.InvalidArgument
	})
	collections, err := listCollections(t.Context(), s, eventKind)
	if err != nil || len(collections.Items) != 1 || collections.Items[0].CalendarID != "work" ||
		collections.Items[0].Color != "#001122" || collections.Items[0].ReadOnly == nil || *collections.Items[0].ReadOnly {
		t.Fatalf("unexpected collections: %+v, %v", collections, err)
	}
	out, err := eventList(t.Context(), s, EventList{
		CalendarID: "work", From: "2026-12-10T12:00:00+01:00", To: "2026-12-14T12:00:00+01:00",
	})
	if err != nil || len(out.Items) != 1 || !out.Truncated {
		t.Fatalf("unexpected event list: %+v, %v", out, err)
	}
	event := out.Items[0]
	if event.ResourceID != "resource.ics" || event.Title != "Team, check-in" || !event.AllDay || event.End != "2026-12-13" {
		t.Fatalf("unexpected event: %+v", event)
	}
}

func TestCalDAVTaskReportFilters(t *testing.T) {
	t.Parallel()
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		switch req.Method {
		case "PROPFIND":
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
		case "REPORT":
			if !strings.Contains(string(req.Body), `<c:comp-filter name="VTODO">`) {
				t.Fatalf("unexpected report: %s", req.Body)
			}
			completed := strings.Replace(taskFixture, "STATUS:NEEDS-ACTION",
				"STATUS:COMPLETED\r\nPERCENT-COMPLETE:100\r\nCOMPLETED:20261212T100000Z", 1)
			return multistatusFixture(objectFixture(calFixtureRoot+"work/resource.ics", taskFixture),
				objectFixture(calFixtureRoot+"work/done.ics", completed)), nil
		}
		return nextcloud.Response{}, nextcloud.InvalidArgument
	})
	out, err := taskList(t.Context(), s, TaskList{CalendarID: "work", Status: "open", DueBefore: "2026-12-13"})
	if err != nil || len(out.Items) != 1 || out.Truncated || out.Items[0].ResourceID != "resource.ics" {
		t.Fatalf("unexpected task list: %+v, %v", out, err)
	}
	out, err = taskList(t.Context(), s, TaskList{CalendarID: "work", Status: "completed", DueBefore: "2026-12-12"})
	if err != nil || len(out.Items) != 0 || out.Truncated {
		t.Fatalf("unexpected filtered task list: %+v, %v", out, err)
	}
}

func TestCalDAVEventCreateEscapesContent(t *testing.T) {
	t.Parallel()
	title := strings.Repeat("ü", 41) + "\r\nATTENDEE:mailto:no@example.org; note"
	var stored string
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method == "PROPFIND" {
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VEVENT"/>`)), nil
		}
		if req.Method == http.MethodGet && stored != "" {
			return fixtureResponse(stored, `"v1"`, http.StatusOK), nil
		}
		if req.Method != http.MethodPut || req.Header.Get("If-None-Match") != "*" ||
			req.Header.Get("If-Match") != "" || !strings.HasSuffix(req.Segments[len(req.Segments)-1], ".ics") {
			t.Fatalf("unexpected create request: %+v", req)
		}
		obj, err := parseObject(string(req.Body), eventKind)
		if err != nil || containsScheduling(obj.calendar) ||
			obj.main.text("SUMMARY") != strings.ReplaceAll(title, "\r\n", "\n") {
			t.Fatalf("serialized event did not round-trip: %v", err)
		}
		for _, line := range strings.Split(string(req.Body), "\r\n") {
			if len(line) > 75 {
				t.Fatalf("unfolded physical line too long: %d bytes", len(line))
			}
		}
		stored = string(req.Body)
		return fixtureResponse("", "", http.StatusCreated), nil
	})
	item, err := eventCreate(t.Context(), s, EventCreate{
		CalendarID: "work", Title: title, Start: "2026-12-12T10:00:00+01:00",
		End: "2026-12-12T11:00:00+01:00", Timezone: "Europe/Berlin",
	})
	if err != nil || item.Start != "2026-12-12T10:00:00+01:00" || item.Timezone != "Europe/Berlin" ||
		item.ETag != `"v1"` || !strings.HasSuffix(item.UID, "@nc-mcp") {
		t.Fatalf("unexpected created event: %+v, %v", item, err)
	}
}

func TestCalDAVTaskUpdatePreservesAndClears(t *testing.T) {
	t.Parallel()
	stored := taskFixture
	tag := `"v1"`
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		switch req.Method {
		case "PROPFIND":
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
		case http.MethodGet:
			return fixtureResponse(stored, tag, http.StatusOK), nil
		case http.MethodPut:
			if req.Header.Get("If-Match") != `"v1"` || req.Header.Get("If-None-Match") != "" {
				t.Fatalf("unexpected conditional headers: %+v", req.Header)
			}
			obj, err := parseObject(string(req.Body), taskKind)
			if err != nil || obj.main.has("DESCRIPTION") || obj.main.prop("X-KEEP").value != "original" ||
				obj.main.prop("PRIORITY").value != "3" {
				t.Fatalf("task update did not preserve unspecified fields: %v", err)
			}
			stored, tag = strings.Replace(string(req.Body), "SUMMARY:Task", "SUMMARY:Normalized task", 1), `"observed-v2"`
			return fixtureResponse("", `"stale-response"`, http.StatusNoContent), nil
		}
		return nextcloud.Response{}, nextcloud.InvalidArgument
	})
	raw := json.RawMessage(`{"ref":{"calendar_id":"work","resource_id":"resource.ics"},
		"expected_etag":"\"v1\"","patch":{"description":null,"status":"COMPLETED"}}`)
	var in TaskUpdate
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	updated, err := taskUpdate(t.Context(), s, in)
	if err != nil || updated.Status != "COMPLETED" || updated.CompletedAt == "" ||
		updated.PercentComplete == nil || *updated.PercentComplete != 100 || updated.Description != "" || updated.Title != "Normalized task" || updated.ETag != `"observed-v2"` {
		t.Fatalf("unexpected updated task: %+v, %v", updated, err)
	}
}

func TestCalDAVReadBackFailureDoesNotRetrySuccessfulWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, tag string
		err             error
	}{
		{name: "unavailable", err: nextcloud.Unavailable},
		{name: "different UID", body: taskWithUID("other", ""), tag: `"new"`},
		{name: "weak ETag", body: taskFixture, tag: `W/"new"`},
		{name: "missing ETag", body: taskFixture},
		{name: "malformed body", body: "not iCalendar", tag: `"new"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case http.MethodGet:
					if writes == 0 {
						return fixtureResponse(taskFixture, `"v1"`, http.StatusOK), nil
					}
					return fixtureResponse(tc.body, tc.tag, http.StatusOK), tc.err
				case http.MethodPut:
					writes++
					if req.Header.Get("If-Match") != `"v1"` {
						t.Fatal("missing write precondition")
					}
					return fixtureResponse("", `"unverified-response"`, http.StatusNoContent), nil
				}
				return nextcloud.Response{}, nextcloud.InvalidArgument
			})
			out, err := taskComplete(t.Context(), s, Change{Ref: testRef, ExpectedETag: `"v1"`})
			if err != nil || writes != 1 || out.Status != "COMPLETED" || out.UID != "test-task" || out.ETag != "" {
				t.Fatalf("successful write fallback = %+v, %v; writes = %d", out, err, writes)
			}
		})
	}
}

func TestCalDAVMutationRejectsUnsafeObject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, body, tag string
		want            error
	}{
		{name: "wrong type", body: eventFixture, tag: `"v1"`, want: nextcloud.Unsupported},
		{name: "stale ETag", body: taskFixture, tag: `"v2"`, want: nextcloud.Conflict},
		{
			name: "recurring task", tag: `"v1"`, want: nextcloud.Unsupported,
			body: strings.Replace(taskFixture, "END:VTODO", "RRULE:FREQ=DAILY\r\nEND:VTODO", 1),
		},
		{
			name: "scheduling task", tag: `"v1"`, want: nextcloud.Unsupported,
			body: strings.Replace(taskFixture, "END:VTODO", "ATTENDEE:mailto:no@example.org\r\nEND:VTODO", 1),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case http.MethodGet:
					return fixtureResponse(tc.body, tc.tag, http.StatusOK), nil
				default:
					t.Fatalf("unsafe object was submitted using %s", req.Method)
					return nextcloud.Response{}, nextcloud.InvalidArgument
				}
			})
			_, err := deleteObject(t.Context(), s, Change{
				Ref: testRef, ExpectedETag: `"v1"`,
			}, taskKind)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCalDAVToolCatalog(t *testing.T) {
	t.Parallel()
	defs := Definitions()
	if len(defs) != 23 {
		t.Fatalf("found %d definitions, want 23", len(defs))
	}
	for _, def := range defs {
		if def.InputSchema == nil || def.OutputSchema == nil {
			t.Fatalf("unexpected policy or schema for %s", def.Name)
		}
		if _, err := def.InputSchema.Resolve(nil); err != nil {
			t.Fatalf("invalid input schema for %s: %v", def.Name, err)
		}
		if _, exists := def.InputSchema.Properties["human_has_given_approval"]; exists {
			t.Fatalf("model self-attestation is not an authorization boundary: %s", def.Name)
		}
		if def.ReadOnly && !def.Idempotent {
			t.Fatalf("read-only definition lacks idempotence: %s", def.Name)
		}
	}
}

func TestCalDAVTaskSchemasAllowExplicitClearing(t *testing.T) {
	t.Parallel()
	defs := Definitions()
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"tasks_set_parent", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\"","parent":null}`, true},
		{"tasks_set_parent", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\""}`, false},
		{"tasks_update", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\"","patch":{"tags":null,"location":null,"url":null,"due":null}}`, true},
		{"tasks_update", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\"","patch":{"tags":["one","two"],"percent_complete":10}}`, true},
		{"tasks_update", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\"","patch":{"status":"all"}}`, false},
		{"tasks_update", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\"","patch":{"action":"delete"}}`, false},
		{"tasks_update", `{"ref":{"calendar_id":"work","resource_id":"task.ics"},"expected_etag":"\"v1\"","patch":{"title":"new"},"human_has_given_approval":true}`, false},
	} {
		for _, def := range defs {
			if def.Name != tc.name {
				continue
			}
			schema, err := def.InputSchema.Resolve(nil)
			if err != nil {
				t.Fatal(err)
			}
			var input any
			if err := json.Unmarshal([]byte(tc.raw), &input); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(input); (err == nil) != tc.valid {
				t.Fatalf("%s valid=%v: %s: %v", tc.name, tc.valid, tc.raw, err)
			}
		}
	}
}

func TestCalDAVAmbiguousLocalTimeUsesFirstOccurrence(t *testing.T) {
	t.Parallel()
	c := &component{kind: eventKind}
	c.set(property{name: "DTSTART", params: "TZID=Europe/Berlin", value: "20261025T023000"})
	got, err := readTime(c, "DTSTART")
	if err != nil || got.String() != "2026-10-25T02:30:00+02:00" {
		t.Fatalf("repeated local time = %q, %v", got.String(), err)
	}
	c.set(property{name: "DTSTART", params: "TZID=Europe/Berlin", value: "20260329T023000"})
	if _, err := readTime(c, "DTSTART"); err != nextcloud.Unsupported {
		t.Fatalf("missing local time: %v", err)
	}
}

func TestCalDAVSuccessfulSingleResourceOperations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, before string
		method             string
		call               func(context.Context, *nextcloud.Session) (any, error)
		check              func(*testing.T, nextcloud.Request)
	}{
		{
			name: "get event", kind: eventKind, before: eventFixture, method: http.MethodGet,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				return eventGet(ctx, s, Read{Ref: testRef})
			},
		},
		{
			name: "update event", kind: eventKind, before: eventFixture, method: http.MethodPut,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				title := "Updated event"
				return eventUpdate(ctx, s, EventUpdate{
					Ref: testRef, ExpectedETag: `"v1"`, Patch: EventPatch{Title: &title},
				})
			},
			check: func(t *testing.T, req nextcloud.Request) {
				if !strings.Contains(string(req.Body), "SUMMARY:Updated event\r\n") ||
					!strings.Contains(string(req.Body), "X-KEEP:original\r\n") {
					t.Fatal("event update lost unpatched data")
				}
			},
		},
		{
			name: "delete event", kind: eventKind, before: eventFixture, method: http.MethodDelete,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				return deleteObject(ctx, s, Change{
					Ref: testRef, ExpectedETag: `"v1"`,
				}, eventKind)
			},
		},
		{
			name: "get task", kind: taskKind, before: taskFixture, method: http.MethodGet,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				return taskGet(ctx, s, Read{Ref: testRef})
			},
		},
		{
			name: "create task", kind: taskKind, method: http.MethodPut,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				return taskCreate(ctx, s, TaskCreate{
					CalendarID: "work", Title: "New task", Due: "2026-12-15",
				})
			},
			check: func(t *testing.T, req nextcloud.Request) {
				if !strings.Contains(string(req.Body), "DUE;VALUE=DATE:20261215\r\n") ||
					!strings.Contains(string(req.Body), "STATUS:NEEDS-ACTION\r\n") {
					t.Fatal("new task missing due date or default status")
				}
			},
		},
		{
			name: "complete task", kind: taskKind, before: taskFixture, method: http.MethodPut,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				return taskComplete(ctx, s, Change{
					Ref: testRef, ExpectedETag: `"v1"`,
				})
			},
			check: func(t *testing.T, req nextcloud.Request) {
				if !strings.Contains(string(req.Body), "PERCENT-COMPLETE:100\r\n") ||
					!strings.Contains(string(req.Body), "STATUS:COMPLETED\r\n") {
					t.Fatal("completed task missing progress and status")
				}
			},
		},
		{
			name: "delete task", kind: taskKind, before: taskFixture, method: http.MethodDelete,
			call: func(ctx context.Context, s *nextcloud.Session) (any, error) {
				return deleteObject(ctx, s, Change{
					Ref: testRef, ExpectedETag: `"v1"`,
				}, taskKind)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var methods []string
			var stored string
			var writtenPath []string
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				methods = append(methods, req.Method)
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/",
						fmt.Sprintf(`<c:comp name="%s"/>`, tc.kind))), nil
				case http.MethodGet:
					if stored != "" {
						if !slices.Equal(req.Segments, writtenPath) {
							t.Fatalf("read-back requested unexpected resource: %v", req.Segments)
						}
						return fixtureResponse(stored, `"v2"`, http.StatusOK), nil
					}
					if !slices.Equal(req.Segments, []string{"remote.php", "dav", "calendars", "alice", "work", "resource.ics"}) {
						t.Fatalf("GET requested unexpected resource: %v", req.Segments)
					}
					return fixtureResponse(tc.before, `"v1"`, http.StatusOK), nil
				case http.MethodPut, http.MethodDelete:
					status := http.StatusNoContent
					if tc.before == "" {
						if req.Header.Get("If-None-Match") != "*" {
							t.Fatal("creation used no guard against overwrite")
						}
						status = http.StatusCreated
					} else if req.Header.Get("If-Match") != `"v1"` {
						t.Fatal("mutation used no matching ETag")
					}
					if tc.check != nil {
						tc.check(t, req)
					}
					if req.Method == http.MethodPut {
						stored, writtenPath = string(req.Body), slices.Clone(req.Segments)
					}
					return fixtureResponse("", `"v2"`, status), nil
				}
				return nextcloud.Response{}, nextcloud.InvalidArgument
			})
			if _, err := tc.call(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			want := []string{"PROPFIND"}
			if tc.before != "" && tc.method != http.MethodGet {
				want = append(want, http.MethodGet)
			}
			want = append(want, tc.method)
			if tc.method == http.MethodPut {
				want = append(want, "PROPFIND", http.MethodGet)
			}
			if !slices.Equal(methods, want) {
				t.Fatalf("methods = %v, want %v", methods, want)
			}
		})
	}
}

func TestTaskListSeparatesLimitAndSkippedRows(t *testing.T) {
	t.Parallel()
	matching := taskWithUID("match", "RELATED-TO:parent\r\n")
	matching = strings.Replace(matching, "SUMMARY:Task", "SUMMARY:TESTING- match", 1)
	other := strings.Replace(taskFixture, "DUE:20261212T120000Z", "DUE:invalid", 1)
	invalidMatch := strings.Replace(matching, "DUE:20261212T120000Z", "DUE:invalid", 1)
	one, two := 1, 2
	for _, tc := range []struct {
		name      string
		rows      []string
		limit     *int
		wantItems int
		skipped   int
		truncated bool
	}{
		{
			name: "unrelated unsupported task is filtered before projection",
			rows: []string{
				objectFixture(calFixtureRoot+"work/other.ics", other),
				objectFixture(calFixtureRoot+"work/a.ics", matching),
			},
			limit: &one, wantItems: 1,
		},
		{
			name: "exact result limit and duplicate do not truncate",
			rows: []string{
				objectFixture(calFixtureRoot+"work/a.ics", matching),
				objectFixture(calFixtureRoot+"work/a.ics", matching),
			},
			limit: &one, wantItems: 1,
		},
		{
			name: "additional matching task exceeds limit",
			rows: []string{
				objectFixture(calFixtureRoot+"work/a.ics", matching),
				objectFixture(calFixtureRoot+"work/b.ics", strings.Replace(matching, "UID:match", "UID:second", 1)),
			},
			limit: &one, wantItems: 1, truncated: true,
		},
		{
			name: "invalid matching and unparseable rows signal incomplete but not truncated",
			rows: []string{
				objectFixture(calFixtureRoot+"work/a.ics", matching),
				objectFixture(calFixtureRoot+"work/b.ics", invalidMatch),
				objectFixture(calFixtureRoot+"work/c.ics", "invalid calendar data"),
			},
			limit: &two, wantItems: 1, skipped: 2,
		},
		{
			name: "result limit and skipped rows are independent",
			rows: []string{
				objectFixture(calFixtureRoot+"work/a.ics", matching),
				objectFixture(calFixtureRoot+"work/b.ics", strings.Replace(matching, "UID:match", "UID:second", 1)),
				objectFixture(calFixtureRoot+"work/c.ics", "invalid calendar data"),
			},
			limit: &one, wantItems: 1, skipped: 1, truncated: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				switch req.Method {
				case "PROPFIND":
					return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VTODO"/>`)), nil
				case "REPORT":
					return multistatusFixture(tc.rows...), nil
				default:
					t.Fatalf("unexpected request: %s", req.Method)
					return nextcloud.Response{}, nextcloud.InvalidArgument
				}
			})
			out, err := taskList(t.Context(), s, TaskList{
				CalendarID: "work", Query: "testing-", ParentUID: "parent", Limit: tc.limit,
			})
			if err != nil || len(out.Items) != tc.wantItems || out.Truncated != tc.truncated ||
				out.SkippedRows != tc.skipped || out.Incomplete != (tc.truncated || tc.skipped > 0) {
				t.Fatalf("task list = %+v, %v", out, err)
			}
		})
	}
}
