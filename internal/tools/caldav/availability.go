package caldav

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const freeBusyUnverified = "server_reported_unverified"

type FreeBusyQuery struct {
	CalendarID string `json:"calendar_id" jsonschema:"One accessible event calendar identifier from calendar_list, including an accessible shared calendar. This does not query another person's schedule."`
	From       string `json:"from" jsonschema:"Inclusive RFC3339 range start with second precision and an explicit offset."`
	To         string `json:"to" jsonschema:"Exclusive RFC3339 range end, at most 366 days after from."`
}

type BusyPeriod struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Type  string `json:"type" jsonschema:"BUSY, BUSY-TENTATIVE, or BUSY-UNAVAILABLE as reported by the server."`
}

type FreeBusy struct {
	CalendarID   string       `json:"calendar_id"`
	From         string       `json:"from"`
	To           string       `json:"to"`
	Completeness string       `json:"completeness" jsonschema:"Always server_reported_unverified. The native server report can omit occurrences; absence of a busy period does not prove availability."`
	Periods      []BusyPeriod `json:"periods" jsonschema:"Server-reported busy intervals for this calendar only. An empty set or a gap is not proof of free time; recurrence completeness is unverified."`
}

func queryRange(fromRaw, toRaw string) (time.Time, time.Time, error) {
	from, err := parseInputTime(fromRaw)
	if err != nil || from.date {
		return time.Time{}, time.Time{}, nextcloud.InvalidArgument
	}
	to, err := parseInputTime(toRaw)
	if err != nil || to.date || !to.value.After(from.value) || to.value.Sub(from.value) > 366*24*time.Hour {
		return time.Time{}, time.Time{}, nextcloud.InvalidArgument
	}
	return from.value.UTC(), to.value.UTC(), nil
}

// Let the CalDAV server apply recurrence rules, exceptions, EXDATE, timezones and
// DST. Expanding a master locally without those semantics could invent free time.
func eventOccurrences(ctx context.Context, s *nextcloud.Session, in EventList) (List[Event], error) {
	out := List[Event]{Items: []Event{}}
	limit, err := limitOrDefault(in.Limit)
	if err != nil {
		return out, err
	}
	from, to, err := queryRange(in.From, in.To)
	if err != nil {
		return out, err
	}
	if err := checkCollection(ctx, s, in.CalendarID, eventKind, false); err != nil {
		return out, err
	}
	interval := `start="` + from.Format(utcLayout) + `" end="` + to.Format(utcLayout) + `"`
	body := `<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop>` +
		`<d:getetag/><c:calendar-data><c:expand ` + interval + `/></c:calendar-data></d:prop>` +
		`<c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"><c:time-range ` +
		interval + `/></c:comp-filter></c:comp-filter></c:filter></c:calendar-query>`
	m, err := xmlRequest(ctx, s, "REPORT", home(s, in.CalendarID), "1", body)
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, row := range m.Responses {
		ref, tag, body, ok := rowObject(s, in.CalendarID, row)
		if !ok {
			return out, nextcloud.Unavailable
		}
		if seen[ref.ResourceID] {
			return out, nextcloud.Unavailable
		}
		seen[ref.ResourceID] = true
		items, err := expandedEvents(ref, tag, body)
		if err != nil {
			// Never silently return the master as if it were the requested
			// occurrence, or present a malformed partial set as complete.
			return List[Event]{Items: []Event{}}, err
		}
		out.Items = append(out.Items, items...)
		if len(out.Items) > 10000 {
			return List[Event]{Items: []Event{}}, nextcloud.SizeLimit
		}
	}
	slices.SortStableFunc(out.Items, func(a, b Event) int {
		aStart, _ := parseInputTime(a.Start)
		bStart, _ := parseInputTime(b.Start)
		if result := aStart.value.Compare(bStart.value); result != 0 {
			return result
		}
		if result := strings.Compare(a.ResourceID, b.ResourceID); result != 0 {
			return result
		}
		return strings.Compare(a.RecurrenceID, b.RecurrenceID)
	})
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.Truncated = true
	}
	return out, nil
}

func expandedEvents(ref EntityRef, tag, raw string) ([]Event, error) {
	calendar, err := parseCalendar(raw)
	if err != nil {
		return nil, err
	}
	items := []Event{}
	uid := ""
	seen := map[string]bool{}
	masters := 0
	for _, child := range calendar.children {
		if child.kind == "VTIMEZONE" {
			continue
		}
		if child.kind != eventKind || child.has("RRULE") || child.has("RDATE") || child.has("EXDATE") || child.has("EXRULE") {
			return nil, nextcloud.Unsupported
		}
		itemUID := child.text("UID")
		if itemUID == "" || len(itemUID) > 1024 || child.count("UID") != 1 || uid != "" && itemUID != uid {
			return nil, nextcloud.Unavailable
		}
		uid = itemUID
		o := calendarObject{calendar: calendar, main: child, recurring: child.has("RECURRENCE-ID")}
		item, err := toEvent(ref, tag, o)
		if err != nil {
			return nil, err
		}
		if item.RecurrenceID == "" {
			masters++
			if masters > 1 {
				return nil, nextcloud.Unavailable
			}
		}
		if seen[item.RecurrenceID] {
			return nil, nextcloud.Unavailable
		}
		seen[item.RecurrenceID] = true
		items = append(items, item)
	}
	if len(items) == 0 {
		return nil, nextcloud.Unavailable
	}
	if len(items) > 1 {
		for i := range items {
			items[i].Recurring = true
		}
	}
	return items, nil
}

func calendarFreeBusy(ctx context.Context, s *nextcloud.Session, in FreeBusyQuery) (FreeBusy, error) {
	from, to, err := queryRange(in.From, in.To)
	if err != nil {
		return FreeBusy{}, err
	}
	if err := checkCollection(ctx, s, in.CalendarID, eventKind, false); err != nil {
		return FreeBusy{}, err
	}
	body := `<c:free-busy-query xmlns:c="urn:ietf:params:xml:ns:caldav"><c:time-range start="` +
		from.Format(utcLayout) + `" end="` + to.Format(utcLayout) + `"/></c:free-busy-query>`
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: "REPORT", Segments: home(s, in.CalendarID), TrailingSlash: true,
		Header: http.Header{"Content-Type": []string{"application/xml; charset=utf-8"}, "Accept": []string{"text/calendar"}, "Depth": []string{"1"}},
		Body:   []byte(body), MaxBytes: maxObject, Expected: []int{http.StatusOK},
	})
	if err != nil {
		return FreeBusy{}, err
	}
	periods, err := parseFreeBusy(string(resp.Body), from, to)
	if err != nil {
		return FreeBusy{}, err
	}
	return FreeBusy{CalendarID: in.CalendarID, From: from.Format(time.RFC3339), To: to.Format(time.RFC3339), Completeness: freeBusyUnverified, Periods: periods}, nil
}

func parseFreeBusy(raw string, from, to time.Time) ([]BusyPeriod, error) {
	calendar, err := parseCalendar(raw)
	if err != nil {
		return nil, err
	}
	periods := []BusyPeriod{}
	count := 0
	for _, c := range calendar.children {
		if c.kind != "VFREEBUSY" || len(c.children) != 0 {
			return nil, nextcloud.Unsupported
		}
		count++
		if count != 1 {
			return nil, nextcloud.Unavailable
		}
		startBound, err := readTime(c, "DTSTART")
		if err != nil || startBound.present && (startBound.date || !strings.HasSuffix(c.prop("DTSTART").value, "Z") || startBound.value.After(from)) {
			return nil, nextcloud.Unavailable
		}
		endBound, err := readTime(c, "DTEND")
		if err != nil || endBound.present && (endBound.date || !strings.HasSuffix(c.prop("DTEND").value, "Z") || endBound.value.Before(to)) {
			return nil, nextcloud.Unavailable
		}
		for _, p := range c.props {
			if p.name != "FREEBUSY" {
				continue
			}
			kind := p.param("FBTYPE")
			if kind == "" {
				kind = "BUSY"
			}
			switch kind {
			case "FREE", "BUSY", "BUSY-TENTATIVE", "BUSY-UNAVAILABLE":
			default:
				return nil, nextcloud.Unsupported
			}
			if p.param("TZID") != "" || p.param("VALUE") != "" && p.param("VALUE") != "PERIOD" {
				return nil, nextcloud.Unsupported
			}
			for _, value := range strings.Split(p.value, ",") {
				startRaw, endRaw, ok := strings.Cut(value, "/")
				if !ok {
					return nil, nextcloud.Unavailable
				}
				start, err := time.Parse(utcLayout, startRaw)
				if err != nil {
					return nil, nextcloud.Unavailable
				}
				var end time.Time
				if strings.HasPrefix(endRaw, "P") || strings.HasPrefix(endRaw, "+P") {
					duration, err := durationEnd(calendarTime{value: start, present: true}, endRaw)
					if err != nil {
						return nil, err
					}
					end = duration.value
				} else {
					end, err = time.Parse(utcLayout, endRaw)
					if err != nil {
						return nil, nextcloud.Unavailable
					}
				}
				if !end.After(start) {
					return nil, nextcloud.Unavailable
				}
				if kind == "FREE" || !end.After(from) || !start.Before(to) {
					continue
				}
				if start.Before(from) {
					start = from
				}
				if end.After(to) {
					end = to
				}
				if len(periods) == 1000 {
					return nil, nextcloud.SizeLimit
				}
				periods = append(periods, BusyPeriod{Start: start.Format(time.RFC3339), End: end.Format(time.RFC3339), Type: kind})
			}
		}
	}
	if count == 0 {
		return nil, nextcloud.Unavailable
	}
	slices.SortStableFunc(periods, func(a, b BusyPeriod) int {
		if cmp := strings.Compare(a.Start, b.Start); cmp != 0 {
			return cmp
		}
		if cmp := strings.Compare(a.End, b.End); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Type, b.Type)
	})
	return periods, nil
}
