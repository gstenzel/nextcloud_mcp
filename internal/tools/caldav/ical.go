package caldav

import (
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // IANA zone data for the minimal container image.
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const (
	dateLayout     = "20060102"
	dateTimeLayout = "20060102T150405"
	utcLayout      = dateTimeLayout + "Z"
)

type component struct {
	kind     string
	props    []property
	children []*component
}

type property struct {
	name   string
	params string
	value  string
}

type calendarObject struct {
	calendar  *component
	main      *component
	recurring bool
}

func parseCalendar(raw string) (*component, error) {
	if len(raw) > maxObject {
		return nil, nextcloud.SizeLimit
	}
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return nil, nextcloud.Unavailable
	}

	// XML calendar-data normalizes CRLF to LF before this parser sees it.
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.ContainsRune(raw, '\r') {
		return nil, nextcloud.Unavailable
	}
	raw = strings.ReplaceAll(raw, "\n ", "")
	raw = strings.ReplaceAll(raw, "\n\t", "")
	var calendar *component
	stack := make([]*component, 0, 4)
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		p, ok := splitProperty(line)
		if !ok {
			return nil, nextcloud.Unavailable
		}
		switch p.name {
		case "BEGIN":
			if p.params != "" || !validName(p.value) || len(stack) == 8 {
				return nil, nextcloud.Unavailable
			}
			child := &component{kind: strings.ToUpper(p.value)}
			if len(stack) != 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, child)
			} else {
				if calendar != nil || child.kind != "VCALENDAR" {
					return nil, nextcloud.Unavailable
				}
				calendar = child
			}
			stack = append(stack, child)
		case "END":
			if len(stack) == 0 || p.params != "" || !strings.EqualFold(stack[len(stack)-1].kind, p.value) {
				return nil, nextcloud.Unavailable
			}
			stack = stack[:len(stack)-1]
		default:
			if len(stack) == 0 {
				return nil, nextcloud.Unavailable
			}
			c := stack[len(stack)-1]
			c.props = append(c.props, p)
		}
	}
	if len(stack) != 0 || calendar == nil || calendar.prop("VERSION").value != "2.0" {
		return nil, nextcloud.Unavailable
	}
	return calendar, nil
}

func parseObject(raw string, kind string) (calendarObject, error) {
	calendar, err := parseCalendar(raw)
	if err != nil {
		return calendarObject{}, err
	}
	obj := calendarObject{calendar: calendar}
	for _, child := range calendar.children {
		if child.kind == "VTIMEZONE" {
			continue
		}
		if child.kind != kind {
			return calendarObject{}, nextcloud.Unsupported
		}
		if child.has("RECURRENCE-ID") {
			obj.recurring = true
			continue
		}
		if obj.main != nil {
			return calendarObject{}, nextcloud.Unsupported
		}
		obj.main = child
		obj.recurring = obj.recurring || child.has("RRULE") || child.has("RDATE") || child.has("EXDATE") || child.has("EXRULE")
	}
	if obj.main == nil {
		return calendarObject{}, nextcloud.Unsupported
	}
	uid := obj.main.prop("UID").value
	if uid == "" || len(uid) > 1024 || obj.main.count("UID") != 1 {
		return calendarObject{}, nextcloud.Unavailable
	}
	for _, child := range calendar.children {
		if child.kind == kind && child.prop("UID").value != uid {
			return calendarObject{}, nextcloud.Unsupported
		}
	}
	return obj, nil
}

func validName(s string) bool {
	return s != "" && len(s) <= 128 && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	})
}

func splitProperty(line string) (property, bool) {
	quoted := false
	for i, r := range line {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ':' && !quoted:
			name, params, _ := strings.Cut(line[:i], ";")
			if !validName(name) {
				return property{}, false
			}
			return property{name: strings.ToUpper(name), params: params, value: line[i+1:]}, true
		}
	}
	return property{}, false
}

func (p property) param(name string) string {
	for s := p.params; s != ""; {
		key, value, ok := strings.Cut(s, "=")
		if !ok {
			return ""
		}
		var part string
		if after, quoted := strings.CutPrefix(value, `"`); quoted {
			part, s, ok = strings.Cut(after, `"`)
			if !ok {
				return ""
			}
			s = strings.TrimPrefix(s, ";")
		} else {
			part, s, _ = strings.Cut(value, ";")
		}
		if strings.EqualFold(key, name) {
			return part
		}
	}
	return ""
}

func (c *component) prop(name string) property {
	for _, p := range c.props {
		if p.name == name {
			return p
		}
	}
	return property{}
}

func (c *component) count(name string) int {
	count := 0
	for _, p := range c.props {
		if p.name == name {
			count++
		}
	}
	return count
}

func (c *component) has(name string) bool { return c.prop(name).name != "" }

func (c *component) set(p property) {
	c.remove(p.name)
	c.props = append(c.props, p)
}

func (c *component) remove(name string) {
	props := c.props[:0]
	for _, p := range c.props {
		if p.name != name {
			props = append(props, p)
		}
	}
	c.props = props
}

func (c *component) setValue(name, value string) {
	c.set(property{name: name, value: value})
}

var textEscape = strings.NewReplacer("\\", "\\\\", "\r\n", "\\n", "\r", "\\n", "\n", "\\n", ";", "\\;", ",", "\\,")
var textUnescape = strings.NewReplacer("\\\\", "\\", "\\n", "\n", "\\N", "\n", "\\;", ";", "\\,", ",")

func (c *component) setText(name, value string) {
	c.setValue(name, textEscape.Replace(value))
}

func (c *component) text(name string) string {
	return textUnescape.Replace(c.prop(name).value)
}

func newObject(kind, uid string) calendarObject {
	c := &component{kind: "VCALENDAR"}
	c.setValue("VERSION", "2.0")
	c.setValue("PRODID", "-//nc-mcp//MCP Server//EN")
	main := &component{kind: kind}
	main.setValue("UID", uid)
	main.setValue("DTSTAMP", time.Now().UTC().Format(utcLayout))
	c.children = append(c.children, main)
	return calendarObject{calendar: c, main: main}
}

func (o calendarObject) encode() string {
	var b strings.Builder
	o.calendar.write(&b)
	return b.String()
}

func (c *component) write(b *strings.Builder) {
	writeFolded(b, "BEGIN:"+c.kind)
	for _, p := range c.props {
		head := p.name
		if p.params != "" {
			head += ";" + p.params
		}
		writeFolded(b, head+":"+p.value)
	}
	for _, child := range c.children {
		child.write(b)
	}
	writeFolded(b, "END:"+c.kind)
}

func writeFolded(b *strings.Builder, value string) {
	width := 75
	for len(value) > width {
		cut := width
		for !utf8.RuneStart(value[cut]) {
			cut--
		}
		b.WriteString(value[:cut])
		b.WriteString("\r\n ")
		value = value[cut:]
		width = 74
	}
	b.WriteString(value)
	b.WriteString("\r\n")
}

func containsScheduling(c *component) bool {
	if c.has("ATTENDEE") || c.has("ORGANIZER") || c.has("METHOD") ||
		strings.EqualFold(c.prop("ACTION").value, "EMAIL") {
		return true
	}
	for _, child := range c.children {
		if containsScheduling(child) {
			return true
		}
	}
	return false
}

func (o calendarObject) mutable() bool {
	if o.recurring || containsScheduling(o.calendar) {
		return false
	}
	for _, child := range o.calendar.children {
		if child.kind == "VTIMEZONE" {
			for _, rule := range child.children {
				if rule.kind != "STANDARD" && rule.kind != "DAYLIGHT" || len(rule.children) != 0 {
					return false
				}
			}
			continue
		}
		for _, nested := range child.children {
			if nested.kind != "VALARM" || len(nested.children) != 0 {
				return false
			}
		}
	}
	return true
}

type calendarTime struct {
	value   time.Time
	date    bool
	present bool
}

func (t calendarTime) String() string {
	if !t.present {
		return ""
	}
	if t.date {
		return t.value.Format(time.DateOnly)
	}
	return t.value.Format(time.RFC3339)
}

func parseInputTime(raw string) (calendarTime, error) {
	t, err := time.Parse(time.DateOnly, raw)
	if err == nil && t.Year() >= 1 {
		return calendarTime{value: t, date: true, present: true}, nil
	}
	t, err = time.Parse(time.RFC3339, raw)
	if err != nil || t.Nanosecond() != 0 || t.Year() < 1 || t.UTC().Year() < 1 || t.UTC().Year() > 9999 {
		return calendarTime{}, nextcloud.InvalidArgument
	}
	// Require the canonical zone representation to reject out-of-range offsets
	// that the time package normalizes, such as a 60-minute offset component.
	canonical := raw
	if before, ok := strings.CutSuffix(raw, "+00:00"); ok {
		canonical = before + "Z"
	}
	if t.Format(time.RFC3339) != canonical {
		return calendarTime{}, nextcloud.InvalidArgument
	}
	return calendarTime{value: t, present: true}, nil
}

func readTime(c *component, name string) (calendarTime, error) {
	if c.count(name) > 1 {
		return calendarTime{}, nextcloud.Unavailable
	}
	p := c.prop(name)
	if p.name == "" {
		return calendarTime{}, nil
	}
	if p.param("VALUE") == "DATE" {
		result, err := time.Parse(dateLayout, p.value)
		if err != nil || p.param("TZID") != "" {
			return calendarTime{}, nextcloud.Unavailable
		}
		return calendarTime{value: result, date: true, present: true}, nil
	}
	if strings.HasSuffix(p.value, "Z") {
		result, err := time.Parse(utcLayout, p.value)
		if err != nil || p.param("TZID") != "" {
			return calendarTime{}, nextcloud.Unavailable
		}
		return calendarTime{value: result, present: true}, nil
	}
	loc, ok := timezone(p.param("TZID"))
	if !ok {
		return calendarTime{}, nextcloud.Unsupported
	}
	wall, err := time.Parse(dateTimeLayout, p.value)
	if err != nil {
		return calendarTime{}, nextcloud.Unavailable
	}
	result, ok := interpretWallTime(wall, loc)
	if !ok {
		return calendarTime{}, nextcloud.Unsupported
	}
	return calendarTime{value: result, present: true}, nil
}

// Fall-back times can have two valid instants. RFC 5545 selects the first.
// We reject nonexistent local times instead of presenting a shifted wall time.
func interpretWallTime(wall time.Time, loc *time.Location) (time.Time, bool) {
	var first time.Time
	found := false
	for _, probe := range []time.Time{wall.Add(-36 * time.Hour), wall, wall.Add(36 * time.Hour)} {
		_, offset := probe.In(loc).Zone()
		candidate := wall.Add(-time.Duration(offset) * time.Second).In(loc)
		if offset%60 != 0 || candidate.Format(dateTimeLayout) != wall.Format(dateTimeLayout) {
			continue
		}
		if !found || candidate.Before(first) {
			first, found = candidate, true
		}
	}
	return first, found
}

func setTime(c *component, name string, value calendarTime) {
	switch {
	case !value.present:
		c.remove(name)
	case value.date:
		c.set(property{name: name, params: "VALUE=DATE", value: value.value.Format(dateLayout)})
	default:
		c.setValue(name, value.value.UTC().Format(utcLayout))
	}
}

func validateText(value string, max int, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return nextcloud.InvalidArgument
	}
	if !utf8.ValidString(value) || len(value) > max || strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsControl(r) && r != '\t' && r != '\r' && r != '\n'
	}) {
		return nextcloud.InvalidArgument
	}
	return nil
}

// durationEnd handles RFC 5545's positive day/week/time forms. Calendar days
// are added in the start's zone before exact hours, minutes or seconds.
func durationEnd(start calendarTime, raw string) (calendarTime, error) {
	raw = strings.TrimPrefix(raw, "+")
	tail, ok := strings.CutPrefix(raw, "P")
	if !ok || tail == "" {
		return calendarTime{}, nextcloud.Unsupported
	}
	now := start.value
	inTime, last, seen, timeItems := false, -1, false, false
	for len(tail) > 0 {
		if tail[0] == 'T' && !inTime && !start.date {
			tail = tail[1:]
			inTime = true
		}
		i := 0
		for i < len(tail) && tail[i] >= '0' && tail[i] <= '9' {
			i++
		}
		if i == 0 || i == len(tail) || i > 5 {
			return calendarTime{}, nextcloud.Unsupported
		}
		n, _ := strconv.Atoi(tail[:i])
		unit := tail[i]
		tail = tail[i+1:]
		if !inTime {
			if seen || (unit != 'D' && unit != 'W') || unit == 'W' && tail != "" {
				return calendarTime{}, nextcloud.Unsupported
			}
			if unit == 'W' {
				n *= 7
			}
			now = now.AddDate(0, 0, n)
		} else {
			rank := strings.IndexByte("HMS", unit)
			if rank <= last {
				return calendarTime{}, nextcloud.Unsupported
			}
			last, timeItems = rank, true
			scales := [3]time.Duration{time.Hour, time.Minute, time.Second}
			now = now.Add(time.Duration(n) * scales[rank])
		}
		seen = true
	}
	if inTime && !timeItems || !now.After(start.value) || now.Year() > 9999 {
		return calendarTime{}, nextcloud.Unsupported
	}
	return calendarTime{value: now, date: start.date, present: true}, nil
}
