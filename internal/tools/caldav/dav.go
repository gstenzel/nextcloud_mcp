package caldav

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const (
	eventKind = "VEVENT"
	taskKind  = "VTODO"
	maxObject = 256 << 10
	maxReport = 4 << 20
)

const collectionProperties = `<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"
	xmlns:oc="http://owncloud.org/ns" xmlns:a="http://apple.com/ns/ical/"><d:prop>
	<d:resourcetype/><d:displayname/><c:supported-calendar-component-set/><a:calendar-color/><oc:read-only/>
</d:prop></d:propfind>`

type Collection struct {
	CalendarID     string   `json:"calendar_id"`
	Name           string   `json:"name"`
	Color          string   `json:"color,omitempty"`
	SupportsEvents bool     `json:"supports_events"`
	SupportsTasks  bool     `json:"supports_tasks"`
	ReadOnly       *bool    `json:"read_only,omitempty"`
	Components     []string `json:"components"`
}

type EntityRef struct {
	CalendarID string `json:"calendar_id" jsonschema:"Calendar identifier from calendar_list or tasks_list_lists."`
	ResourceID string `json:"resource_id" jsonschema:"Resource identifier from the corresponding list, within this calendar."`
}

type List[T any] struct {
	Items     []T  `json:"items"`
	Truncated bool `json:"truncated"`
}

type multistatus struct {
	XMLName   xml.Name      `xml:"DAV: multistatus"`
	Responses []davResponse `xml:"DAV: response"`
}

type davResponse struct {
	Href      string     `xml:"DAV: href"`
	Status    string     `xml:"DAV: status"`
	Propstats []propstat `xml:"DAV: propstat"`
}

type propstat struct {
	Status string `xml:"DAV: status"`
	Prop   struct {
		ETag          string `xml:"DAV: getetag"`
		Name          string `xml:"DAV: displayname"`
		Color         string `xml:"http://apple.com/ns/ical/ calendar-color"`
		ReadOnly      string `xml:"http://owncloud.org/ns read-only"`
		CalendarData  string `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
		ResourceTypes struct {
			Calendar *struct{} `xml:"urn:ietf:params:xml:ns:caldav calendar"`
		} `xml:"DAV: resourcetype"`
		ComponentSet struct {
			Components []struct {
				Name string `xml:"name,attr"`
			} `xml:"urn:ietf:params:xml:ns:caldav comp"`
		} `xml:"urn:ietf:params:xml:ns:caldav supported-calendar-component-set"`
	} `xml:"DAV: prop"`
}

func successful(status string) bool {
	fields := strings.Fields(status)
	return len(fields) >= 2 && strings.HasPrefix(fields[0], "HTTP/") && fields[1] == "200"
}

func validSegment(s string) bool {
	return s != "" && len(s) <= 255 && s != "." && s != ".." && utf8.ValidString(s) &&
		!strings.ContainsAny(s, "/\\%?#") && !strings.ContainsFunc(s, unicode.IsControl)
}

func validRef(ref EntityRef) bool {
	return validSegment(ref.CalendarID) && validSegment(ref.ResourceID)
}

func home(s *nextcloud.Session, children ...string) []string {
	return append([]string{"remote.php", "dav", "calendars", s.UserID}, children...)
}

// hrefID accepts a direct child of the requested calendar home or collection.
func hrefID(s *nextcloud.Session, href string, parents []string) string {
	base, err := url.Parse(s.BaseURL)
	if err != nil {
		return ""
	}
	u, err := url.Parse(href)
	if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	if u.IsAbs() {
		if u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) {
			return ""
		}
	} else if u.Host != "" {
		return ""
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	fields := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(fields) == 0 {
		return ""
	}
	id, err := url.PathUnescape(fields[len(fields)-1])
	if err != nil || !validSegment(id) {
		return ""
	}
	for i, field := range fields[:len(fields)-1] {
		fields[i], err = url.PathUnescape(field)
		if err != nil || !validSegment(fields[i]) {
			return ""
		}
	}
	prefix := strings.Trim(base.Path, "/")
	if prefix != "" {
		parents = append(strings.Split(prefix, "/"), parents...)
	}
	if !slices.Equal(fields[:len(fields)-1], parents) {
		return ""
	}
	return id
}

func xmlRequest(
	ctx context.Context,
	s *nextcloud.Session,
	method string,
	path []string,
	depth string,
	body string,
) (multistatus, error) {
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: method, Segments: path, TrailingSlash: true,
		Header: http.Header{
			"Depth": []string{depth}, "Content-Type": []string{"application/xml; charset=utf-8"},
			"Accept": []string{"application/xml"},
		},
		Body: []byte(body), MaxBytes: maxReport, Expected: []int{http.StatusMultiStatus},
	})
	if err != nil {
		return multistatus{}, err
	}
	var result multistatus
	if xml.Unmarshal(resp.Body, &result) != nil {
		return multistatus{}, nextcloud.Unavailable
	}
	return result, nil
}

func collectionFrom(id string, row davResponse) (Collection, bool) {
	c := Collection{CalendarID: id, Components: []string{}}
	isCalendar := false
	for _, p := range row.Propstats {
		if !successful(p.Status) {
			continue
		}
		isCalendar = isCalendar || p.Prop.ResourceTypes.Calendar != nil
		if p.Prop.Name != "" {
			c.Name = p.Prop.Name
		}
		if p.Prop.Color != "" {
			c.Color = p.Prop.Color
		}
		if p.Prop.ReadOnly == "1" || p.Prop.ReadOnly == "0" {
			readOnly := p.Prop.ReadOnly == "1"
			c.ReadOnly = &readOnly
		}
		for _, k := range p.Prop.ComponentSet.Components {
			if !slices.Contains(c.Components, k.Name) {
				c.Components = append(c.Components, k.Name)
			}
			c.SupportsEvents = c.SupportsEvents || k.Name == eventKind
			c.SupportsTasks = c.SupportsTasks || k.Name == taskKind
		}
	}
	if c.Name == "" {
		c.Name = id
	}
	if len(c.Name) > 1024 || len(c.Color) > 64 {
		return Collection{}, false
	}
	return c, isCalendar
}

func (c Collection) supports(kind string) bool {
	return kind == eventKind && c.SupportsEvents || kind == taskKind && c.SupportsTasks
}

func listCollections(ctx context.Context, s *nextcloud.Session, kind string) (List[Collection], error) {
	result := List[Collection]{Items: []Collection{}}
	parents := home(s)
	m, err := xmlRequest(ctx, s, "PROPFIND", parents, "1", collectionProperties)
	if err != nil {
		return result, err
	}
	seen := map[string]bool{}
	for _, row := range m.Responses {
		id := hrefID(s, row.Href, parents)
		if id == "" || seen[id] {
			continue
		}
		c, ok := collectionFrom(id, row)
		if !ok || !c.supports(kind) {
			continue
		}
		if len(result.Items) == 100 {
			result.Truncated = true
			break
		}
		result.Items = append(result.Items, c)
		seen[id] = true
	}
	return result, nil
}

func checkCollection(ctx context.Context, s *nextcloud.Session, id, kind string, write bool) error {
	_, err := readCollection(ctx, s, id, kind, write)
	return err
}

func readCollection(ctx context.Context, s *nextcloud.Session, id, kind string, write bool) (Collection, error) {
	if !validSegment(id) {
		return Collection{}, nextcloud.InvalidArgument
	}
	m, err := xmlRequest(ctx, s, "PROPFIND", home(s, id), "0", collectionProperties)
	if err != nil {
		return Collection{}, err
	}
	for _, row := range m.Responses {
		if hrefID(s, row.Href, home(s)) != id {
			continue
		}
		c, ok := collectionFrom(id, row)
		if !ok || !c.supports(kind) {
			return Collection{}, nextcloud.Unsupported
		}
		if write && c.ReadOnly != nil && *c.ReadOnly {
			return Collection{}, nextcloud.Forbidden
		}
		return c, nil
	}
	return Collection{}, nextcloud.NotFound
}

func report(ctx context.Context, s *nextcloud.Session, collection, kind, rangeXML string) ([]davResponse, error) {
	if err := checkCollection(ctx, s, collection, kind, false); err != nil {
		return nil, err
	}
	// kind and rangeXML are constructed from local constants and parsed timestamps.
	body := `<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
		<d:prop><d:getetag/><c:calendar-data/></d:prop><c:filter><c:comp-filter name="VCALENDAR">
		<c:comp-filter name="` + kind + `">` + rangeXML + `</c:comp-filter></c:comp-filter></c:filter></c:calendar-query>`
	m, err := xmlRequest(ctx, s, "REPORT", home(s, collection), "1", body)
	return m.Responses, err
}

func rowObject(s *nextcloud.Session, collection string, row davResponse) (EntityRef, string, string, bool) {
	id := hrefID(s, row.Href, home(s, collection))
	if id == "" {
		return EntityRef{}, "", "", false
	}
	var etag, body string
	for _, p := range row.Propstats {
		if successful(p.Status) {
			if p.Prop.ETag != "" {
				etag = p.Prop.ETag
			}
			if p.Prop.CalendarData != "" {
				body = p.Prop.CalendarData
			}
		}
	}
	ok := etag != "" && len(etag) <= 256 && body != "" && len(body) <= maxObject
	return EntityRef{CalendarID: collection, ResourceID: id}, etag, body, ok
}

func getObject(ctx context.Context, s *nextcloud.Session, ref EntityRef, kind string, write bool) (calendarObject, string, error) {
	if !validRef(ref) {
		return calendarObject{}, "", nextcloud.InvalidArgument
	}
	if err := checkCollection(ctx, s, ref.CalendarID, kind, write); err != nil {
		return calendarObject{}, "", err
	}
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: http.MethodGet, Segments: home(s, ref.CalendarID, ref.ResourceID),
		Header: http.Header{"Accept": []string{"text/calendar"}}, MaxBytes: maxObject,
		Expected: []int{http.StatusOK},
	})
	if err != nil {
		return calendarObject{}, "", err
	}
	tag := resp.Header.Get("ETag")
	if tag == "" || len(tag) > 256 {
		return calendarObject{}, "", nextcloud.Unavailable
	}
	obj, err := parseObject(string(resp.Body), kind)
	return obj, tag, err
}

func putObject(ctx context.Context, s *nextcloud.Session, ref EntityRef, obj calendarObject, expected string) error {
	body := obj.encode()
	if len(body) > maxObject {
		return nextcloud.SizeLimit
	}
	header := http.Header{"Content-Type": []string{"text/calendar; charset=utf-8"}}
	if expected == "" {
		header.Set("If-None-Match", "*")
	} else {
		header.Set("If-Match", expected)
	}
	statuses := []int{http.StatusNoContent, http.StatusOK}
	if expected == "" {
		statuses = []int{http.StatusCreated}
	}
	_, err := s.Request(ctx, nextcloud.Request{
		Method: http.MethodPut, Segments: home(s, ref.CalendarID, ref.ResourceID), Header: header,
		Body: []byte(body), MaxBytes: maxObject, Expected: statuses,
	})
	return err
}

// A successful mutation must not be reported as failed just because its
// read-back is unavailable. Use a fresh representation and its validator
// together, never attach a new ETag to the pre-write snapshot. An empty ETag
// in the fallback forces the caller to read before another conditional write.
func readAfterWrite[T any](ctx context.Context, s *nextcloud.Session, ref EntityRef, obj calendarObject, fallback T, project func(EntityRef, string, calendarObject) (T, error)) T {
	current, tag, err := getObject(ctx, s, ref, obj.main.kind, false)
	if err != nil || !strongETag(tag) || current.main.text("UID") != obj.main.text("UID") {
		return fallback
	}
	out, err := project(ref, tag, current)
	if err != nil {
		return fallback
	}
	return out
}

func strongETag(s string) bool {
	if len(s) < 2 || len(s) > 256 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}
	return !strings.ContainsFunc(s[1:len(s)-1], func(r rune) bool {
		return r < 0x21 || r == 0x7f || r == '"' || r == '\\'
	})
}

func optionalInt(value string, max int) *int {
	i, err := strconv.Atoi(value)
	if err != nil || i < 0 || i > max {
		return nil
	}
	return &i
}
