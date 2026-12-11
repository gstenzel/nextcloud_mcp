package caldav

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"time"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type Event struct {
	CalendarID  string `json:"calendar_id"`
	ResourceID  string `json:"resource_id"`
	UID         string `json:"uid"`
	ETag        string `json:"etag"`
	Title       string `json:"title"`
	Start       string `json:"start"`
	End         string `json:"end"`
	AllDay      bool   `json:"all_day"`
	Timezone    string `json:"timezone,omitempty"`
	Description string `json:"description,omitempty"`
	Location    string `json:"location,omitempty"`
	Status      string `json:"status,omitempty"`
	Recurring   bool   `json:"recurring"`
}

type EventList struct {
	CalendarID string `json:"calendar_id" jsonschema:"Identifier returned by calendar_list."`
	From       string `json:"from" jsonschema:"Inclusive range start as RFC3339 with second precision and an explicit offset."`
	To         string `json:"to" jsonschema:"Exclusive range end as RFC3339 with second precision, up to 366 days after from."`
	Limit      *int   `json:"limit,omitempty" jsonschema:"Maximum number of results, from 1 to 100. Defaults to 20."`
}

type Read struct {
	Ref EntityRef `json:"ref"`
}

type EventCreate struct {
	CalendarID  string `json:"calendar_id" jsonschema:"Calendar identifier from calendar_list."`
	Title       string `json:"title" jsonschema:"Nonempty event title."`
	Start       string `json:"start" jsonschema:"RFC3339 with an offset, or YYYY-MM-DD for an all-day event."`
	End         string `json:"end" jsonschema:"RFC3339 with an offset, or the exclusive YYYY-MM-DD end date."`
	AllDay      *bool  `json:"all_day,omitempty" jsonschema:"If provided, must match the type of start and end."`
	Timezone    string `json:"timezone,omitempty" jsonschema:"Optional IANA presentation timezone for a timed event."`
	Description string `json:"description,omitempty"`
	Location    string `json:"location,omitempty"`
}

type EventPatch struct {
	Title       *string `json:"title,omitempty"`
	Start       *string `json:"start,omitempty" jsonschema:"RFC3339 with an offset, or YYYY-MM-DD for an all-day event."`
	End         *string `json:"end,omitempty" jsonschema:"RFC3339 with an offset, or the exclusive YYYY-MM-DD end date."`
	AllDay      *bool   `json:"all_day,omitempty" jsonschema:"If provided, must match the type of start and end."`
	Timezone    *string `json:"timezone,omitempty" jsonschema:"IANA presentation timezone, or empty to clear."`
	Description *string `json:"description,omitempty" jsonschema:"Empty string clears the description."`
	Location    *string `json:"location,omitempty" jsonschema:"Empty string clears the location."`
}

type Change struct {
	Ref                   EntityRef `json:"ref"`
	ExpectedETag          string    `json:"expected_etag" jsonschema:"Strong ETag from the previous get or list."`
	HumanHasGivenApproval bool      `json:"human_has_given_approval" jsonschema:"Set true only when the human explicitly confirmed this action."`
}

type EventUpdate struct {
	Ref                   EntityRef  `json:"ref"`
	ExpectedETag          string     `json:"expected_etag" jsonschema:"Strong ETag from the previous get or list."`
	Patch                 EventPatch `json:"patch"`
	HumanHasGivenApproval bool       `json:"human_has_given_approval" jsonschema:"Set true only when the human explicitly confirmed this action."`
}

type Deleted struct {
	Deleted bool   `json:"deleted"`
	UID     string `json:"uid"`
}

func limitOrDefault(value *int) (int, error) {
	if value == nil {
		return 20, nil
	}
	if *value < 1 || *value > 100 {
		return 0, nextcloud.InvalidArgument
	}
	return *value, nil
}

func eventList(ctx context.Context, s *nextcloud.Session, in EventList) (List[Event], error) {
	out := List[Event]{Items: []Event{}}
	limit, err := limitOrDefault(in.Limit)
	if err != nil {
		return out, err
	}
	from, err := parseInputTime(in.From)
	if err != nil || from.date {
		return out, nextcloud.InvalidArgument
	}
	to, err := parseInputTime(in.To)
	if err != nil || to.date || !to.value.After(from.value) || to.value.Sub(from.value) > 366*24*time.Hour {
		return out, nextcloud.InvalidArgument
	}
	window := `<c:time-range start="` + from.value.UTC().Format(utcLayout) +
		`" end="` + to.value.UTC().Format(utcLayout) + `"/>`
	rows, err := report(ctx, s, in.CalendarID, eventKind, window)
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	for _, row := range rows {
		ref, tag, body, ok := rowObject(s, in.CalendarID, row)
		if !ok {
			out.Truncated = true
			continue
		}
		if seen[ref.ResourceID] {
			continue
		}
		o, err := parseObject(body, eventKind)
		if err != nil {
			out.Truncated = true
			continue
		}
		item, err := toEvent(ref, tag, o)
		if err != nil {
			out.Truncated = true
			continue
		}
		if len(out.Items) == limit {
			out.Truncated = true
			break
		}
		seen[ref.ResourceID] = true
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func eventTimes(c *component) (calendarTime, calendarTime, error) {
	start, err := readTime(c, "DTSTART")
	if err != nil {
		return start, calendarTime{}, err
	}
	if !start.present {
		return start, calendarTime{}, nextcloud.Unavailable
	}
	end, err := readTime(c, "DTEND")
	if err != nil {
		return start, end, err
	}
	duration := c.prop("DURATION").value
	switch {
	case end.present && duration != "":
		return start, end, nextcloud.Unavailable
	case duration != "":
		end, err = durationEnd(start, duration)
	case !end.present:
		end = start
		if start.date {
			end.value = end.value.AddDate(0, 0, 1)
		}
	}
	if err != nil {
		return start, end, err
	}
	if start.date != end.date || end.value.Before(start.value) || start.date && end.value.Equal(start.value) {
		return start, end, nextcloud.Unavailable
	}
	return start, end, nil
}

func toEvent(ref EntityRef, tag string, o calendarObject) (Event, error) {
	c := o.main
	start, end, err := eventTimes(c)
	if err != nil {
		return Event{}, err
	}
	title, description, location := c.text("SUMMARY"), c.text("DESCRIPTION"), c.text("LOCATION")
	if !boundedOutput(title, description, location) {
		return Event{}, nextcloud.SizeLimit
	}
	tz := c.prop("DTSTART").param("TZID")
	if tz == "" && !start.date {
		hint := o.calendar.prop("X-WR-TIMEZONE").value
		if loc, valid := timezone(hint); valid {
			tz = hint
			start.value = start.value.In(loc)
			end.value = end.value.In(loc)
		}
	}
	status := c.prop("STATUS").value
	switch status {
	case "", "TENTATIVE", "CONFIRMED", "CANCELLED":
	default:
		return Event{}, nextcloud.Unsupported
	}
	return Event{
		CalendarID: ref.CalendarID, ResourceID: ref.ResourceID, UID: c.text("UID"), ETag: tag,
		Title: title, Start: start.String(), End: end.String(), AllDay: start.date, Timezone: tz,
		Description: description, Location: location, Status: status, Recurring: o.recurring,
	}, nil
}

func boundedOutput(title, description, short string) bool {
	return len(title) <= 1024 && len(description) <= 8192 && len(short) <= 1024
}

func eventGet(ctx context.Context, s *nextcloud.Session, in Read) (Event, error) {
	o, tag, err := getObject(ctx, s, in.Ref, eventKind, false)
	if err != nil {
		return Event{}, err
	}
	return toEvent(in.Ref, tag, o)
}

func newRef(collection string) EntityRef {
	return EntityRef{CalendarID: collection, ResourceID: rand.Text() + ".ics"}
}

func timezone(value string) (*time.Location, bool) {
	if value == "" || value == "Local" || len(value) > 128 || strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_+-/.", r))
	}) {
		return nil, false
	}
	loc, err := time.LoadLocation(value)
	return loc, err == nil
}

func validateEventChange(p EventPatch) error {
	if p.Title != nil {
		if err := validateText(*p.Title, 1024, true); err != nil {
			return err
		}
	}
	if p.Description != nil {
		if err := validateText(*p.Description, 8192, false); err != nil {
			return err
		}
	}
	if p.Location != nil {
		if err := validateText(*p.Location, 1024, false); err != nil {
			return err
		}
	}
	for _, raw := range []*string{p.Start, p.End} {
		if raw == nil {
			continue
		}
		if _, err := parseInputTime(*raw); err != nil {
			return err
		}
	}
	if p.Timezone != nil && *p.Timezone != "" {
		if _, ok := timezone(*p.Timezone); !ok {
			return nextcloud.InvalidArgument
		}
	}
	return nil
}

func eventCreate(ctx context.Context, s *nextcloud.Session, in EventCreate) (Event, error) {
	p := EventPatch{
		Title: &in.Title, Start: &in.Start, End: &in.End, AllDay: in.AllDay,
		Timezone: &in.Timezone, Description: &in.Description, Location: &in.Location,
	}
	if err := validateEventChange(p); err != nil {
		return Event{}, err
	}
	ref := newRef(in.CalendarID)
	o := newObject(eventKind, rand.Text()+"@nc-mcp")
	if err := applyEventPatch(o, p, true); err != nil {
		return Event{}, err
	}
	if err := checkCollection(ctx, s, in.CalendarID, eventKind, true); err != nil {
		return Event{}, err
	}
	return saveEvent(ctx, s, ref, o, "")
}

func applyEventPatch(o calendarObject, p EventPatch, create bool) error {
	c := o.main
	var start, end calendarTime
	var err error
	if !create {
		start, end, err = eventTimes(c)
		if err != nil {
			return err
		}
	}
	if p.Start != nil {
		start, err = parseInputTime(*p.Start)
		if err != nil {
			return err
		}
	}
	if p.End != nil {
		end, err = parseInputTime(*p.End)
		if err != nil {
			return err
		}
	}
	if start.date != end.date || p.AllDay != nil && *p.AllDay != start.date {
		return nextcloud.InvalidArgument
	}
	if !end.value.After(start.value) && (create || p.Start != nil || p.End != nil) {
		return nextcloud.InvalidArgument
	}
	if start.date {
		o.calendar.remove("X-WR-TIMEZONE")
	}
	if p.Timezone != nil {
		tz := *p.Timezone
		if start.date && tz != "" {
			return nextcloud.InvalidArgument
		}
		o.calendar.remove("X-WR-TIMEZONE")
		if tz != "" {
			o.calendar.setValue("X-WR-TIMEZONE", tz)
		}
		// Changing the presentation timezone preserves the absolute interval.
		// UTC is serialized so the calendar does not require a synthetic VTIMEZONE.
		if !start.date {
			setTime(c, "DTSTART", start)
			setTime(c, "DTEND", end)
			c.remove("DURATION")
		}
	}
	if p.Start != nil {
		setTime(c, "DTSTART", start)
	}
	if p.End != nil || p.Start != nil && !c.has("DTEND") {
		setTime(c, "DTEND", end)
		c.remove("DURATION")
	}
	updateText(c, "SUMMARY", p.Title)
	updateText(c, "DESCRIPTION", p.Description)
	updateText(c, "LOCATION", p.Location)
	return nil
}

func updateText(c *component, name string, value *string) {
	if value == nil {
		return
	}
	if *value == "" {
		c.remove(name)
		return
	}
	c.setText(name, *value)
}

func checkedMutation(ctx context.Context, s *nextcloud.Session, in Change, kind string) (calendarObject, error) {
	if !in.HumanHasGivenApproval || !strongETag(in.ExpectedETag) || !validRef(in.Ref) {
		return calendarObject{}, nextcloud.InvalidArgument
	}
	o, tag, err := getObject(ctx, s, in.Ref, kind, true)
	if err != nil {
		return calendarObject{}, err
	}
	if tag != in.ExpectedETag {
		return calendarObject{}, nextcloud.Conflict
	}
	if !o.mutable() {
		return calendarObject{}, nextcloud.Unsupported
	}
	return o, nil
}

func eventUpdate(ctx context.Context, s *nextcloud.Session, in EventUpdate) (Event, error) {
	if in.Patch == (EventPatch{}) {
		return Event{}, nextcloud.InvalidArgument
	}
	if err := validateEventChange(in.Patch); err != nil {
		return Event{}, err
	}
	o, err := checkedMutation(ctx, s, Change{
		Ref: in.Ref, ExpectedETag: in.ExpectedETag, HumanHasGivenApproval: in.HumanHasGivenApproval,
	}, eventKind)
	if err != nil {
		return Event{}, err
	}
	if err := applyEventPatch(o, in.Patch, false); err != nil {
		return Event{}, err
	}
	o.main.setValue("LAST-MODIFIED", time.Now().UTC().Format(utcLayout))
	return saveEvent(ctx, s, in.Ref, o, in.ExpectedETag)
}

func saveEvent(ctx context.Context, s *nextcloud.Session, ref EntityRef, obj calendarObject, expected string) (Event, error) {
	out, err := toEvent(ref, "", obj)
	if err != nil {
		return Event{}, err
	}
	out.ETag, err = putObject(ctx, s, ref, obj, expected)
	return out, err
}

func deleteObject(ctx context.Context, s *nextcloud.Session, in Change, kind string) (Deleted, error) {
	o, err := checkedMutation(ctx, s, in, kind)
	if err != nil {
		return Deleted{}, err
	}
	_, err = s.Request(ctx, nextcloud.Request{
		Method: http.MethodDelete, Segments: home(s, in.Ref.CalendarID, in.Ref.ResourceID),
		Header: http.Header{"If-Match": []string{in.ExpectedETag}}, MaxBytes: maxObject,
		Expected: []int{http.StatusOK, http.StatusNoContent},
	})
	if err != nil {
		return Deleted{}, err
	}
	return Deleted{Deleted: true, UID: o.main.text("UID")}, nil
}
