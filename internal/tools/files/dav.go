package files

import (
	"bytes"
	"context"
	"encoding/xml"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

const davLimit = 2 << 20

// oc:size is used for SEARCH. getcontentlength is used for PROPFIND.
const davProperties = `<oc:fileid/><d:resourcetype/><d:getetag/><d:getcontenttype/>
<d:getcontentlength/><oc:size/><d:getlastmodified/><oc:permissions/>`

const propfindBody = `<d:propfind xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:prop>` +
	davProperties + `</d:prop></d:propfind>`

type multiStatus struct {
	XMLName   xml.Name      `xml:"DAV: multistatus"`
	Responses []davResponse `xml:"DAV: response"`
}

type davResponse struct {
	Href      string     `xml:"DAV: href"`
	Status    string     `xml:"DAV: status"`
	PropStats []propStat `xml:"DAV: propstat"`
}

type propStat struct {
	Status string     `xml:"DAV: status"`
	Props  properties `xml:"DAV: prop"`
}

type resourceType struct {
	Collection *struct{} `xml:"DAV: collection"`
}

type properties struct {
	Type        *resourceType `xml:"DAV: resourcetype"`
	ID          string        `xml:"http://owncloud.org/ns fileid"`
	MIMEType    string        `xml:"DAV: getcontenttype"`
	ETag        string        `xml:"DAV: getetag"`
	Length      string        `xml:"DAV: getcontentlength"`
	Size        string        `xml:"http://owncloud.org/ns size"`
	Modified    string        `xml:"DAV: getlastmodified"`
	Permissions string        `xml:"http://owncloud.org/ns permissions"`
}

type searchInput struct {
	Name          string `json:"name,omitempty" jsonschema:"Case sensitivity follows Nextcloud. Literal substring, without % or _ wildcards."`
	Path          string `json:"path,omitempty" jsonschema:"Restrict the search to this folder's subtree."`
	MIMEType      string `json:"mime_type,omitempty" jsonschema:"Exact media type without parameters, e.g. application/pdf."`
	ModifiedAfter string `json:"modified_after,omitempty" jsonschema:"RFC3339 timestamp with offset. Return later modifications."`
	MinSize       *int64 `json:"min_size,omitempty" jsonschema:"Minimum file size in bytes, inclusive."`
	MaxSize       *int64 `json:"max_size,omitempty" jsonschema:"Maximum file size in bytes, inclusive."`
	Limit         *int   `json:"limit,omitempty" jsonschema:"Maximum entries from 1 to 100. Defaults to 20."`
}

func davHeaders() http.Header {
	headers := http.Header{}
	headers.Set("Content-Type", "application/xml; charset=utf-8")
	return headers
}

func propfind(ctx context.Context, session *nextcloud.Session, path []string, depth string) ([]node, error) {
	headers := davHeaders()
	headers.Set("Depth", depth)
	resp, err := session.Request(ctx, nextcloud.Request{
		Method: "PROPFIND", Segments: davPath(session, path), TrailingSlash: len(path) == 0,
		Header: headers, Body: []byte(propfindBody), MaxBytes: davLimit, Expected: []int{http.StatusMultiStatus},
	})
	if err != nil {
		return nil, err
	}
	return readMultiStatus(session, resp.Body)
}

func statPath(ctx context.Context, session *nextcloud.Session, path []string) (node, error) {
	nodes, err := propfind(ctx, session, path, "0")
	if err != nil {
		return node{}, err
	}
	if len(nodes) == 0 {
		return node{}, nextcloud.NotFound
	}
	if len(nodes) != 1 || nodes[0].Path != canonical(path) {
		return node{}, nextcloud.Unavailable
	}
	return nodes[0], nil
}

func readMultiStatus(session *nextcloud.Session, body []byte) ([]node, error) {
	var result multiStatus
	decoder := xml.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(&result); err != nil {
		return nil, nextcloud.Unavailable
	}
	out := make([]node, 0, len(result.Responses))
	paths := map[string]bool{}
	for _, entry := range result.Responses {
		path, err := davHref(session, entry.Href)
		if err != nil {
			return nil, err
		}
		if entry.Status != "" && responseCode(entry.Status) != 200 {
			switch responseCode(entry.Status) {
			case 404:
				continue
			case 403:
				return nil, nextcloud.Forbidden
			default:
				return nil, nextcloud.Unavailable
			}
		}

		n, err := davNode(session, path, entry.PropStats)
		if err != nil {
			return nil, err
		}
		if paths[n.Path] {
			return nil, nextcloud.Conflict
		}
		paths[n.Path] = true
		out = append(out, n)
	}
	return out, nil
}

func responseCode(status string) int {
	parts := strings.Fields(status)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return 0
	}
	code, _ := strconv.Atoi(parts[1])
	return code
}

func davNode(session *nextcloud.Session, path []string, stats []propStat) (node, error) {
	n := node{Path: canonical(path), Name: "/"}
	if len(path) != 0 {
		n.Name = path[len(path)-1]
	}
	for _, stat := range stats {
		code := responseCode(stat.Status)
		if code == 0 {
			return node{}, nextcloud.Unavailable
		}
		if code < 200 || code >= 300 {
			continue
		}
		p := stat.Props
		if p.Type != nil {
			n.Kind = "file"
			if p.Type.Collection != nil {
				n.Kind = "folder"
			}
		}
		if p.ID != "" {
			n.FileID, _ = strconv.ParseInt(p.ID, 10, 64)
		}
		if p.MIMEType != "" && len(p.MIMEType) <= 255 {
			n.MIMEType = p.MIMEType
		}
		if p.ETag != "" && len(p.ETag) <= 512 {
			n.ETag = p.ETag
		}
		if p.Permissions != "" && len(p.Permissions) <= 128 {
			n.Permissions = p.Permissions
		}
		size := p.Length
		if size == "" {
			size = p.Size
		}
		if length, err := strconv.ParseInt(size, 10, 64); err == nil && length >= 0 {
			n.SizeBytes = &length
		}
		if t, err := http.ParseTime(p.Modified); err == nil {
			n.Modified = t.UTC().Format(time.RFC3339)
		}
	}
	if n.FileID < 1 || n.Kind == "" {
		return node{}, nextcloud.Unavailable
	}
	if n.Kind == "folder" {
		n.SizeBytes = nil
	}
	n.URL = strings.TrimSuffix(session.BaseURL, "/") + "/index.php/f/" + strconv.FormatInt(n.FileID, 10)
	return n, nil
}

// davHref only accepts paths in the authenticated account's DAV subtree.
func davHref(session *nextcloud.Session, raw string) ([]string, error) {
	base, err := url.Parse(session.BaseURL)
	if err != nil || len(raw) > 16<<10 {
		return nil, nextcloud.Unavailable
	}
	href, err := url.Parse(raw)
	if err != nil || href.User != nil || href.RawQuery != "" || href.Fragment != "" || href.ForceQuery {
		return nil, nextcloud.Unavailable
	}
	if (href.IsAbs() || href.Host != "") && !sameOrigin(href, base) {
		return nil, nextcloud.Unavailable
	}
	rawPath := href.EscapedPath()
	if !strings.HasPrefix(rawPath, "/") || strings.HasPrefix(rawPath, "//") {
		return nil, nextcloud.Unavailable
	}
	root := strings.TrimSuffix(base.Path, "/") + "/remote.php/dav/files/" + session.UserID
	rootSegments := strings.Split(strings.TrimPrefix(root, "/"), "/")
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(rawPath, "/"), "/"), "/")
	if len(parts) < len(rootSegments) || len(parts) > len(rootSegments)+128 {
		return nil, nextcloud.Unavailable
	}
	decoded := make([]string, len(parts))
	for i, part := range parts {
		segment, err := url.PathUnescape(part)
		if err != nil || !validSegment(segment) {
			return nil, nextcloud.Unavailable
		}
		decoded[i] = segment
	}
	if !slices.Equal(decoded[:len(rootSegments)], rootSegments) {
		return nil, nextcloud.Unavailable
	}
	return decoded[len(rootSegments):], nil
}

func search(ctx context.Context, session *nextcloud.Session, in searchInput) (nodeList, error) {
	limit, err := boundedInt(in.Limit, 20, 1, 100)
	if err != nil {
		return nodeList{}, err
	}
	scope := []string{}
	if in.Path != "" {
		scope, err = parsePath(in.Path)
		if err != nil {
			return nodeList{}, err
		}
	}
	validFilters := in.Name != "" || in.MIMEType != "" || in.ModifiedAfter != "" || in.MinSize != nil || in.MaxSize != nil
	if len(scope) == 0 && !validFilters {
		return nodeList{}, nextcloud.InvalidArgument
	}
	clauses, err := searchClauses(in)
	if err != nil {
		return nodeList{}, err
	}
	nodes, err := davSearch(ctx, session, scope, clauses, limit+1)
	if err != nil {
		return nodeList{}, err
	}
	return capNodes(nodes, limit), nil
}

func lookupID(ctx context.Context, session *nextcloud.Session, id int64) (node, error) {
	nodes, err := davSearch(ctx, session, nil, []string{comparison("eq", "oc:fileid", strconv.FormatInt(id, 10))}, 2)
	if err != nil {
		return node{}, err
	}
	switch len(nodes) {
	case 0:
		return node{}, nextcloud.NotFound
	case 1:
		if nodes[0].FileID == id {
			return nodes[0], nil
		}
		return node{}, nextcloud.Unavailable
	default:
		return node{}, nextcloud.Conflict
	}
}

func searchClauses(in searchInput) ([]string, error) {
	clauses := []string{}
	if in.Name != "" {
		name := in.Name
		if len(name) > 256 || strings.TrimSpace(name) == "" || strings.ContainsAny(name, "%_\\") ||
			strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return nil, nextcloud.InvalidArgument
		}
		clauses = append(clauses, comparison("like", "d:displayname", "%"+name+"%"))
	}
	if in.MIMEType != "" {
		typ, params, err := mime.ParseMediaType(in.MIMEType)
		if err != nil || len(typ) > 255 || len(params) != 0 || !strings.Contains(typ, "/") ||
			strings.Contains(typ, "*") {
			return nil, nextcloud.InvalidArgument
		}
		clauses = append(clauses, comparison("eq", "d:getcontenttype", typ))
	}
	if in.ModifiedAfter != "" {
		t, err := time.Parse(time.RFC3339, in.ModifiedAfter)
		if err != nil {
			return nil, nextcloud.InvalidArgument
		}
		clauses = append(clauses, comparison("gt", "d:getlastmodified", t.UTC().Format(time.RFC3339Nano)))
	}
	if in.MinSize != nil {
		if *in.MinSize < 0 {
			return nil, nextcloud.InvalidArgument
		}
		clauses = append(clauses, comparison("gte", "oc:size", strconv.FormatInt(*in.MinSize, 10)))
	}
	if in.MaxSize != nil {
		if *in.MaxSize < 0 || in.MinSize != nil && *in.MaxSize < *in.MinSize {
			return nil, nextcloud.InvalidArgument
		}
		clauses = append(clauses, comparison("lte", "oc:size", strconv.FormatInt(*in.MaxSize, 10)))
	}
	return clauses, nil
}

func comparison(op, property, value string) string {
	return "<d:" + op + "><d:prop><" + property + "/></d:prop><d:literal>" + xmlText(value) +
		"</d:literal></d:" + op + ">"
}

func xmlText(value string) string {
	var escaped strings.Builder
	_ = xml.EscapeText(&escaped, []byte(value))
	return escaped.String()
}

func davSearch(
	ctx context.Context,
	session *nextcloud.Session,
	scope []string,
	clauses []string,
	limit int,
) ([]node, error) {
	scopePath := append([]string{"files", session.UserID}, scope...)
	// SearchDAV treats server-relative scopes as decoded paths rather than
	// URIs. The actual HTTP endpoint and emitted hrefs are URL encoded.
	body := `<d:searchrequest xmlns:d="DAV:" xmlns:oc="http://owncloud.org/ns"><d:basicsearch><d:select><d:prop>` +
		davProperties + "</d:prop></d:select><d:from><d:scope><d:href>" + xmlText(canonical(scopePath)) +
		"</d:href><d:depth>infinity</d:depth></d:scope></d:from>"
	if len(clauses) == 0 {
		// The v35.0.3 DAV backend expects a where operator even for a
		// folder-only query. Every normal DAV node has a nonnegative ID.
		clauses = []string{comparison("gte", "oc:fileid", "0")}
	}
	conditions := strings.Join(clauses, "")
	if len(clauses) > 1 {
		conditions = "<d:and>" + conditions + "</d:and>"
	}
	body += "<d:where>" + conditions + "</d:where>"
	body += "<d:orderby/><d:limit><d:nresults>" + strconv.Itoa(limit) +
		"</d:nresults></d:limit></d:basicsearch></d:searchrequest>"
	resp, err := session.Request(ctx, nextcloud.Request{
		Method: "SEARCH", Segments: []string{"remote.php", "dav"}, TrailingSlash: true,
		Header: davHeaders(), Body: []byte(body), MaxBytes: davLimit, Expected: []int{http.StatusMultiStatus},
	})
	if err != nil {
		return nil, err
	}
	items, err := readMultiStatus(session, resp.Body)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(canonical(scope), "/") + "/"
	for _, n := range items {
		if n.Path != canonical(scope) && !strings.HasPrefix(n.Path, prefix) {
			return nil, nextcloud.Unavailable
		}
	}
	return items, nil
}
