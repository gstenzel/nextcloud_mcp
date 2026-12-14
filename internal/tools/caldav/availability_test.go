package caldav

import (
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func TestExpandedOccurrencesPreserveExceptionAndDST(t *testing.T) {
	t.Parallel()
	fixture, err := os.ReadFile("testdata/expanded_dst.ics")
	if err != nil {
		t.Fatal(err)
	}
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method == "PROPFIND" {
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VEVENT"/>`)), nil
		}
		if req.Method != "REPORT" || req.Header.Get("Depth") != "1" || !strings.Contains(string(req.Body),
			`<c:calendar-data><c:expand start="20260327T230000Z" end="20260330T220000Z"/></c:calendar-data>`) ||
			!strings.Contains(string(req.Body), `<c:time-range start="20260327T230000Z" end="20260330T220000Z"/>`) {
			t.Fatalf("unexpected occurrence query: %+v", req)
		}
		return multistatusFixture(objectFixture(calFixtureRoot+"work/series.ics", string(fixture))), nil
	})
	in := EventList{CalendarID: "work", From: "2026-03-28T00:00:00+01:00", To: "2026-03-31T00:00:00+02:00"}
	out, err := eventOccurrences(t.Context(), s, in)
	if err != nil || len(out.Items) != 3 || out.Truncated {
		t.Fatalf("occurrences = %+v, %v", out, err)
	}
	starts := []string{out.Items[0].Start, out.Items[1].Start, out.Items[2].Start}
	if !slices.Equal(starts, []string{"2026-03-28T10:00:00+01:00", "2026-03-29T12:00:00+02:00", "2026-03-30T10:00:00+02:00"}) {
		t.Fatalf("DST/exception starts changed: %v", starts)
	}
	if out.Items[1].RecurrenceID != "2026-03-29T08:00:00Z" || out.Items[1].Title != "Moved exception" {
		t.Fatalf("exception identity lost: %+v", out.Items[1])
	}
	for _, item := range out.Items {
		if !item.Recurring || item.ETag != `"v1"` || item.ResourceID != "series.ics" || item.UID != "daily-berlin" {
			t.Fatalf("occurrence lost resource identity: %+v", item)
		}
	}
	limit := 2
	in.Limit = &limit
	out, err = eventOccurrences(t.Context(), s, in)
	if err != nil || !out.Truncated || len(out.Items) != 2 || out.Items[0].Start != starts[0] || out.Items[1].Start != starts[1] {
		t.Fatalf("limit did not return earliest occurrences with partial indicator: %+v, %v", out, err)
	}
}

func TestExpandedOccurrencesRejectUnexpandedOrIncompleteSeries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, fixture string
		want          error
	}{
		{"unexpanded rule", strings.Replace(eventFixture, "END:VEVENT", "RRULE:FREQ=DAILY\r\nEND:VEVENT", 1), nextcloud.Unsupported},
		{"unexpanded dates", strings.Replace(eventFixture, "END:VEVENT", "RDATE;VALUE=DATE:20261214\r\nEND:VEVENT", 1), nextcloud.Unsupported},
		{"unknown timezone", strings.ReplaceAll(strings.ReplaceAll(eventFixture, ";VALUE=DATE", ";TZID=Custom/Unknown"), ":20261212\r\n", ":20261212T100000\r\n"), nextcloud.Unsupported},
		{"mixed component", strings.Replace(eventFixture, "END:VCALENDAR", "BEGIN:VTODO\r\nUID:other\r\nEND:VTODO\r\nEND:VCALENDAR", 1), nextcloud.Unsupported},
		{"missing uid", strings.Replace(eventFixture, "UID:test-event\r\n", "", 1), nextcloud.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := expandedEvents(testRef, `"v1"`, tc.fixture); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	// An all-day instance has an exclusive date end and no invented timezone.
	fixture := strings.Replace(eventFixture, "DTSTART;", "RECURRENCE-ID;VALUE=DATE:20261212\r\nDTSTART;", 1)
	items, err := expandedEvents(testRef, `"v1"`, fixture)
	if err != nil || len(items) != 1 || !items[0].AllDay || items[0].Start != "2026-12-12" || items[0].End != "2026-12-13" || items[0].RecurrenceID != "2026-12-12" {
		t.Fatalf("all-day occurrence = %+v, %v", items, err)
	}
	// Duplicate recurrence identities cannot be interpreted as two occurrences.
	part := strings.TrimSuffix(strings.TrimPrefix(fixture, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n"), "END:VCALENDAR\r\n")
	duplicate := strings.Replace(fixture, "END:VCALENDAR", part+"END:VCALENDAR", 1)
	if _, err := expandedEvents(testRef, `"v1"`, duplicate); !errors.Is(err, nextcloud.Unavailable) {
		t.Fatalf("duplicate recurrence accepted: %v", err)
	}
}

const freeBusyFixture = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Test//EN\r\n" +
	"BEGIN:VFREEBUSY\r\nDTSTART:20261212T090000Z\r\nDTEND:20261212T140000Z\r\n" +
	"FREEBUSY;FBTYPE=BUSY-TENTATIVE:20261212T120000Z/PT30M\r\n" +
	"FREEBUSY:20261212T080000Z/20261212T100000Z,20261212T130000Z/PT2H\r\n" +
	"FREEBUSY;FBTYPE=FREE:20261212T100000Z/20261212T120000Z\r\n" +
	"END:VFREEBUSY\r\nEND:VCALENDAR\r\n"

func TestNativeCalendarFreeBusyScopeAndPeriods(t *testing.T) {
	t.Parallel()
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if !slices.Equal(req.Segments, []string{"remote.php", "dav", "calendars", "alice", "work"}) {
			t.Fatalf("freebusy escaped selected calendar: %v", req.Segments)
		}
		if req.Method == "PROPFIND" {
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VEVENT"/>`)), nil
		}
		if req.Method != "REPORT" || req.Header.Get("Accept") != "text/calendar" || !slices.Equal(req.Expected, []int{200}) ||
			!strings.Contains(string(req.Body), `<c:free-busy-query`) ||
			!strings.Contains(string(req.Body), `start="20261212T090000Z" end="20261212T140000Z"`) {
			t.Fatalf("unexpected freebusy request: %+v", req)
		}
		return fixtureResponse(freeBusyFixture, "", http.StatusOK), nil
	})
	out, err := calendarFreeBusy(t.Context(), s, FreeBusyQuery{CalendarID: "work", From: "2026-12-12T10:00:00+01:00", To: "2026-12-12T15:00:00+01:00"})
	want := []BusyPeriod{
		{Start: "2026-12-12T09:00:00Z", End: "2026-12-12T10:00:00Z", Type: "BUSY"},
		{Start: "2026-12-12T12:00:00Z", End: "2026-12-12T12:30:00Z", Type: "BUSY-TENTATIVE"},
		{Start: "2026-12-12T13:00:00Z", End: "2026-12-12T14:00:00Z", Type: "BUSY"},
	}
	if err != nil || out.CalendarID != "work" || out.Completeness != freeBusyUnverified || !slices.Equal(out.Periods, want) {
		t.Fatalf("freebusy = %+v, %v", out, err)
	}
}

func TestEmptyFreeBusyReportDoesNotClaimAvailability(t *testing.T) {
	t.Parallel()
	const empty = "BEGIN:VCALENDAR\nVERSION:2.0\nBEGIN:VFREEBUSY\nDTSTART:20261212T090000Z\nDTEND:20261212T140000Z\nEND:VFREEBUSY\nEND:VCALENDAR\n"
	s := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
		if req.Method == "PROPFIND" {
			return multistatusFixture(collectionFixture(calFixtureRoot+"work/", `<c:comp name="VEVENT"/>`)), nil
		}
		if req.Method != "REPORT" {
			t.Fatalf("unexpected freebusy request: %s", req.Method)
		}
		return fixtureResponse(empty, "", http.StatusOK), nil
	})
	out, err := calendarFreeBusy(t.Context(), s, FreeBusyQuery{CalendarID: "work", From: "2026-12-12T09:00:00Z", To: "2026-12-12T14:00:00Z"})
	if err != nil || out.Completeness != freeBusyUnverified || out.Periods == nil || len(out.Periods) != 0 {
		t.Fatalf("empty server report = %+v, %v", out, err)
	}
	for _, def := range Definitions() {
		if def.Name != "calendar_freebusy" {
			continue
		}
		if !slices.Contains(def.OutputSchema.Required, "completeness") || !slices.Equal(def.OutputSchema.Properties["completeness"].Enum, []any{freeBusyUnverified}) {
			t.Fatal("freebusy schema does not require the unverified completeness marker")
		}
	}
}

func TestFreeBusyNeverReturnsMalformedDataAsAvailable(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	to := from.Add(5 * time.Hour)
	for _, tc := range []struct{ name, from, to string }{
		{"reversed period", "20261212T080000Z/20261212T100000Z", "20261212T110000Z/20261212T100000Z"},
		{"floating time", "20261212T080000Z", "20261212T080000"},
		{"unknown type", "FBTYPE=BUSY-TENTATIVE", "FBTYPE=X-UNKNOWN"},
		{"wrong component", "VFREEBUSY", "VTODO"},
		{"narrower reported interval", "DTEND:20261212T140000Z", "DTEND:20261212T130000Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseFreeBusy(strings.ReplaceAll(freeBusyFixture, tc.from, tc.to), from, to); err == nil {
				t.Fatal("malformed availability accepted")
			}
		})
	}
	empty := "BEGIN:VCALENDAR\nVERSION:2.0\nBEGIN:VFREEBUSY\nDTSTART:20261212T090000Z\nDTEND:20261212T140000Z\nEND:VFREEBUSY\nEND:VCALENDAR\n"
	periods, err := parseFreeBusy(empty, from, to)
	if err != nil || periods == nil || len(periods) != 0 {
		t.Fatalf("valid empty busy set = %v, %v", periods, err)
	}
	noRequests := fakeSession(func(context.Context, nextcloud.Request) (nextcloud.Response, error) {
		t.Fatal("invalid query reached server")
		return nextcloud.Response{}, nil
	})
	for _, in := range []FreeBusyQuery{
		{CalendarID: "work", From: "2026-12-12", To: "2026-12-13"},
		{CalendarID: "work", From: "2026-12-12T10:00:00Z", To: "2026-12-12T09:00:00Z"},
		{CalendarID: "work", From: "2026-01-01T10:00:00Z", To: "2028-01-01T10:00:00Z"},
	} {
		if _, err := calendarFreeBusy(t.Context(), noRequests, in); !errors.Is(err, nextcloud.InvalidArgument) {
			t.Fatalf("invalid range accepted: %v", err)
		}
	}
}
