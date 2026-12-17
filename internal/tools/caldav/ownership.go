package caldav

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const ownershipProperties = `<d:propfind xmlns:d="DAV:"><d:prop><d:owner/><d:current-user-principal/></d:prop></d:propfind>`

type principalHref struct {
	Value string                       `xml:",chardata"`
	Other []struct{ XMLName xml.Name } `xml:",any"`
}

type principalProperty struct {
	Hrefs []principalHref              `xml:"DAV: href"`
	Other []struct{ XMLName xml.Name } `xml:",any"`
	Text  string                       `xml:",chardata"`
}

// Collection ownership is different from writable access: deleting a shared
// Nextcloud calendar removes the share, and shared queries hide private tasks.
// Compare the server's owner and current-user-principal properties rather than
// guessing an owner from the caller-visible collection URL.
func requireOwnedCollection(ctx context.Context, s *nextcloud.Session, id string) error {
	if !validSegment(id) {
		return nextcloud.InvalidArgument
	}
	resp, err := s.Request(ctx, nextcloud.Request{
		Method: "PROPFIND", Segments: home(s, id), TrailingSlash: true,
		Header: http.Header{"Depth": []string{"0"}, "Content-Type": []string{"application/xml; charset=utf-8"}, "Accept": []string{"application/xml"}},
		Body:   []byte(ownershipProperties), MaxBytes: maxObject, Expected: []int{http.StatusMultiStatus},
	})
	if err != nil {
		return err
	}
	var result struct {
		XMLName   xml.Name `xml:"DAV: multistatus"`
		Responses []struct {
			Hrefs     []string `xml:"DAV: href"`
			Statuses  []string `xml:"DAV: status"`
			Propstats []struct {
				Statuses []string `xml:"DAV: status"`
				Props    []struct {
					Owners     []principalProperty `xml:"DAV: owner"`
					Principals []principalProperty `xml:"DAV: current-user-principal"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if xml.Unmarshal(resp.Body, &result) != nil {
		return nextcloud.Unavailable
	}
	if len(result.Responses) != 1 {
		return nextcloud.Forbidden
	}
	row := result.Responses[0]
	if len(row.Hrefs) != 1 || hrefID(s, row.Hrefs[0], home(s)) != id || len(row.Statuses) != 0 {
		return nextcloud.Forbidden
	}
	owner, principal := "", ""
	for _, stat := range row.Propstats {
		if len(stat.Statuses) != 1 || len(stat.Props) != 1 {
			return nextcloud.Forbidden
		}
		props := stat.Props[0]
		if len(props.Owners) == 0 && len(props.Principals) == 0 {
			continue
		}
		if !successful(stat.Statuses[0]) {
			return nextcloud.Forbidden
		}
		for _, p := range props.Owners {
			value, ok := principalPath(s, p)
			if !ok || owner != "" {
				return nextcloud.Forbidden
			}
			owner = value
		}
		for _, p := range props.Principals {
			value, ok := principalPath(s, p)
			if !ok || principal != "" {
				return nextcloud.Forbidden
			}
			principal = value
		}
	}
	if owner == "" || principal == "" || owner != principal {
		return nextcloud.Forbidden
	}
	return nil
}

func principalPath(s *nextcloud.Session, p principalProperty) (string, bool) {
	if len(p.Hrefs) != 1 || len(p.Other) != 0 || strings.TrimSpace(p.Text) != "" || len(p.Hrefs[0].Other) != 0 {
		return "", false
	}
	base, err := url.Parse(s.BaseURL)
	if err != nil || base.Host == "" || base.User != nil || base.Opaque != "" || base.Scheme != "https" && base.Scheme != "http" {
		return "", false
	}
	u, err := url.Parse(p.Hrefs[0].Value)
	if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", false
	}
	if u.IsAbs() {
		if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Hostname(), base.Hostname()) || effectivePort(u) != effectivePort(base) {
			return "", false
		}
	} else if u.Host != "" {
		return "", false
	}
	parts, ok := canonicalPathParts(u.EscapedPath())
	if !ok {
		return "", false
	}
	prefix, ok := canonicalPathParts(base.EscapedPath())
	if !ok || len(parts) <= len(prefix) || !slices.Equal(parts[:len(prefix)], prefix) {
		return "", false
	}
	return "/" + strings.Join(parts, "/"), true
}

func canonicalPathParts(path string) ([]string, bool) {
	if path == "" || path == "/" {
		return []string{}, true
	}
	if !strings.HasPrefix(path, "/") {
		return nil, false
	}
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), "/")
	for i, part := range parts {
		value, err := url.PathUnescape(part)
		if err != nil || !validSegment(value) {
			return nil, false
		}
		parts[i] = value
	}
	return parts, true
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}
