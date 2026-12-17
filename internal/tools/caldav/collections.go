package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type CollectionCreate struct {
	CalendarID string `json:"calendar_id" jsonschema:"New collection identifier, one path segment. A stable identifier prevents duplicate collections on retry."`
	Name       string `json:"name" jsonschema:"Display name."`
	Color      string `json:"color,omitempty" jsonschema:"Optional #RRGGBB or #RRGGBBAA color."`
}

type CollectionUpdate struct {
	CalendarID string  `json:"calendar_id"`
	Name       *string `json:"name,omitempty" jsonschema:"New display name; omitted keeps the current name."`
	Color      *string `json:"color,omitempty" jsonschema:"New #RRGGBB or #RRGGBBAA color; omitted keeps the current color."`
}

type CollectionDelete struct {
	CalendarID string `json:"calendar_id" jsonschema:"Task-only list owned by the authenticated user. All tasks in that list will be deleted; shared lists, mixed calendars and scheduled tasks are unsupported."`
}

type DeletedCollection struct {
	CalendarID string `json:"calendar_id"`
	Deleted    bool   `json:"deleted"`
}

func xmlText(value string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

func validColor(value string) bool {
	if (len(value) != 7 && len(value) != 9) || value[0] != '#' {
		return false
	}
	return !strings.ContainsFunc(value[1:], func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F')
	})
}

func createCollection(ctx context.Context, s *nextcloud.Session, in CollectionCreate, kind string) (Collection, error) {
	if !validSegment(in.CalendarID) || validateText(in.Name, 1024, true) != nil || in.Color != "" && !validColor(in.Color) {
		return Collection{}, nextcloud.InvalidArgument
	}
	props := `<d:displayname>` + xmlText(in.Name) + `</d:displayname><c:supported-calendar-component-set><c:comp name="` + kind + `"/></c:supported-calendar-component-set>`
	if in.Color != "" {
		props += `<a:calendar-color>` + xmlText(in.Color) + `</a:calendar-color>`
	}
	body := `<c:mkcalendar xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav" xmlns:a="http://apple.com/ns/ical/"><d:set><d:prop>` + props + `</d:prop></d:set></c:mkcalendar>`
	_, err := s.Request(ctx, nextcloud.Request{
		Method: "MKCALENDAR", Segments: home(s, in.CalendarID), TrailingSlash: true,
		Header: http.Header{"Content-Type": []string{"application/xml; charset=utf-8"}, "If-None-Match": []string{"*"}},
		Body:   []byte(body), MaxBytes: maxObject, Expected: []int{http.StatusCreated},
	})
	if err != nil {
		return Collection{}, err
	}
	// Do not retry creation if a follow-up read fails. The operation has succeeded;
	// the list/get discovery path can read the stored properties independently.
	readOnly := false
	return Collection{CalendarID: in.CalendarID, Name: in.Name, Color: in.Color,
		SupportsEvents: kind == eventKind, SupportsTasks: kind == taskKind, ReadOnly: &readOnly, Components: []string{kind}}, nil
}

func updateCollection(ctx context.Context, s *nextcloud.Session, in CollectionUpdate, kind string) (Collection, error) {
	if !validSegment(in.CalendarID) || in.Name == nil && in.Color == nil || in.Name != nil && validateText(*in.Name, 1024, true) != nil || in.Color != nil && !validColor(*in.Color) {
		return Collection{}, nextcloud.InvalidArgument
	}
	c, err := readCollection(ctx, s, in.CalendarID, kind, true)
	if err != nil {
		return Collection{}, err
	}
	props := ""
	wanted := map[xml.Name]bool{}
	if in.Name != nil {
		props += `<d:displayname>` + xmlText(*in.Name) + `</d:displayname>`
		wanted[xml.Name{Space: "DAV:", Local: "displayname"}] = true
		c.Name = *in.Name
	}
	if in.Color != nil {
		props += `<a:calendar-color>` + xmlText(*in.Color) + `</a:calendar-color>`
		wanted[xml.Name{Space: "http://apple.com/ns/ical/", Local: "calendar-color"}] = true
		c.Color = *in.Color
	}
	body := `<d:propertyupdate xmlns:d="DAV:" xmlns:a="http://apple.com/ns/ical/"><d:set><d:prop>` + props + `</d:prop></d:set></d:propertyupdate>`
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: "PROPPATCH", Segments: home(s, in.CalendarID), TrailingSlash: true,
		Header: http.Header{"Content-Type": []string{"application/xml; charset=utf-8"}},
		Body:   []byte(body), MaxBytes: maxObject, Expected: []int{http.StatusMultiStatus},
	})
	if err != nil {
		return Collection{}, err
	}
	var result struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Href      string `xml:"DAV: href"`
			Propstats []struct {
				Status string `xml:"DAV: status"`
				Prop   struct {
					Names []struct{ XMLName xml.Name } `xml:",any"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if xml.Unmarshal(resp.Body, &result) != nil {
		return Collection{}, nextcloud.Unavailable
	}
	for _, row := range result.Responses {
		if hrefID(s, row.Href, home(s)) != in.CalendarID {
			continue
		}
		for _, p := range row.Propstats {
			for _, name := range p.Prop.Names {
				if !wanted[name.XMLName] {
					continue
				}
				if !successful(p.Status) {
					return Collection{}, nextcloud.Unavailable
				}
				delete(wanted, name.XMLName)
			}
		}
	}
	if len(wanted) != 0 {
		return Collection{}, nextcloud.Unavailable
	}
	return c, nil
}

func deleteTaskList(ctx context.Context, s *nextcloud.Session, in CollectionDelete) (DeletedCollection, error) {
	c, err := readCollection(ctx, s, in.CalendarID, taskKind, true)
	if err != nil {
		return DeletedCollection{}, err
	}
	if len(c.Components) != 1 || c.Components[0] != taskKind {
		return DeletedCollection{}, nextcloud.Unsupported
	}
	if err := requireOwnedCollection(ctx, s, in.CalendarID); err != nil {
		return DeletedCollection{}, err
	}
	rows, err := report(ctx, s, in.CalendarID, taskKind, "")
	if err != nil {
		return DeletedCollection{}, err
	}
	for _, row := range rows {
		_, _, body, ok := rowObject(s, in.CalendarID, row)
		if !ok {
			return DeletedCollection{}, nextcloud.Unsupported
		}
		o, err := parseObject(body, taskKind)
		if err != nil || containsScheduling(o.calendar) {
			return DeletedCollection{}, nextcloud.Unsupported
		}
	}
	_, err = s.Request(ctx, nextcloud.Request{
		Method: http.MethodDelete, Segments: home(s, in.CalendarID), TrailingSlash: true,
		MaxBytes: maxObject, Expected: []int{http.StatusNoContent, http.StatusOK},
	})
	if err != nil {
		return DeletedCollection{}, err
	}
	return DeletedCollection{CalendarID: in.CalendarID, Deleted: true}, nil
}
