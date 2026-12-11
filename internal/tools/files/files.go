package files

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const (
	textLimit   = 2 << 20
	resultLimit = 64 << 10
	chunkLimit  = 64 << 10
)

type reference struct {
	Path   *string `json:"path,omitempty" jsonschema:"Unescaped path within your Nextcloud files. Use / for the root."`
	FileID *int64  `json:"file_id,omitempty" jsonschema:"Positive Nextcloud file ID, used instead of path."`
}

type node struct {
	Path        string `json:"path"`
	FileID      int64  `json:"file_id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	MIMEType    string `json:"mime_type,omitempty"`
	SizeBytes   *int64 `json:"size_bytes,omitempty"`
	Modified    string `json:"modified_at,omitempty"`
	ETag        string `json:"etag,omitempty"`
	Permissions string `json:"permissions,omitempty"`
	URL         string `json:"url,omitempty"`
}

type nodeList struct {
	Items     []node `json:"items"`
	Truncated bool   `json:"truncated"`
}

type listInput struct {
	Path  string `json:"path,omitempty" jsonschema:"Folder path. Defaults to /."`
	Limit *int   `json:"limit,omitempty" jsonschema:"Maximum entries from 1 to 100. Defaults to 20."`
}

type statInput struct {
	Ref reference `json:"ref" jsonschema:"Identify the file or folder by exactly one of path and file_id."`
}

type linkInput struct {
	URL string `json:"url" jsonschema:"An absolute internal Nextcloud /f/{id} or /index.php/f/{id} link."`
}

type textInput struct {
	Ref       reference `json:"ref" jsonschema:"Identify a UTF-8 text file by path or file_id."`
	StartLine *int      `json:"start_line,omitempty" jsonschema:"First 1-based line. Defaults to 1."`
	MaxLines  *int      `json:"max_lines,omitempty" jsonschema:"Maximum lines from 1 to 1000. Defaults to 200."`
}

type textResult struct {
	Node      node   `json:"node"`
	Text      string `json:"text"`
	StartLine int    `json:"start_line"`
	NextLine  int    `json:"next_line,omitempty"`
	Truncated bool   `json:"truncated"`
}

type chunkInput struct {
	Ref          reference `json:"ref" jsonschema:"Identify the file by path or file_id."`
	Offset       int64     `json:"offset" jsonschema:"Zero-based byte offset."`
	Length       *int      `json:"length,omitempty" jsonschema:"Length from 1 byte to 65536 bytes. Defaults to 65536."`
	ExpectedETag string    `json:"expected_etag,omitempty" jsonschema:"Strong ETag from the first chunk; required for a nonzero offset."`
}

type chunkResult struct {
	FileID      int64  `json:"file_id"`
	Name        string `json:"name"`
	MIMEType    string `json:"mime_type"`
	ETag        string `json:"etag"`
	TotalBytes  int64  `json:"total_bytes"`
	Offset      int64  `json:"offset"`
	BytesBase64 string `json:"bytes_base64"`
	NextOffset  int64  `json:"next_offset,omitempty"`
	EOF         bool   `json:"eof"`
}

func Definitions() []tool.Definition {
	reads := []tool.Definition{
		tool.New(readDefinition("files_list", "List direct children of a folder. Returns up to 100 file and folder records."), list),
		tool.New(readDefinition("files_stat", "Get metadata and ETag for a file or folder by path or internal file ID."), stat),
		tool.New(readDefinition("files_resolve_link", "Resolve an internal Nextcloud file link to a file or folder record."), resolveLink),
		tool.New(readDefinition("files_search", "Search files or folders by name, scope, MIME type, modified date, or size."), search),
		tool.New(
			readDefinition("files_read_text", "Read lines from a small UTF-8 text file. Use next_line to continue if present."),
			readText,
		),
		tool.New(
			readDefinition(
				"files_download_chunk",
				"Read up to 64 KiB as base64. Start at offset 0, then pass next_offset and the first chunk's ETag.",
			),
			downloadChunk,
		),
	}
	reads = append(reads, documentDefinition())
	definitions := append(reads, writeDefinitions()...)
	for _, definition := range definitions {
		constrainInput(definition.InputSchema)
	}
	return definitions
}

func constrainInput(input *jsonschema.Schema) {
	for name, prop := range input.Properties {
		switch name {
		case "source", "ref":
			prop.OneOf = []*jsonschema.Schema{
				{Required: []string{"path"}},
				{Required: []string{"file_id"}},
			}
			prop.Properties["path"].MinLength = new(1)
			prop.Properties["path"].MaxLength = new(4096)
			prop.Properties["file_id"].Minimum = new(1.0)
		case "path", "destination_path", "url":
			prop.MinLength, prop.MaxLength = new(1), new(4096)
		case "limit":
			prop.Minimum, prop.Maximum = new(1.0), new(100.0)
		case "max_lines":
			prop.Minimum, prop.Maximum = new(1.0), new(1000.0)
		case "start_line":
			prop.Minimum, prop.Maximum = new(1.0), new(float64(textLimit))
		case "length":
			prop.Minimum, prop.Maximum = new(1.0), new(float64(chunkLimit))
		case "page_start", "page_end":
			prop.Minimum, prop.Maximum = new(1.0), new(float64(maxArchiveEntries))
		case "max_chars":
			prop.Minimum, prop.Maximum = new(1.0), new(100_000.0)
		case "encoding":
			prop.Enum = []any{"utf8", "base64"}
		case "modified_after":
			prop.Format = "date-time"
		case "offset", "min_size", "max_size":
			prop.Minimum = new(0.0)
		}
	}
}

func readDefinition(name, description string) tool.Definition {
	return tool.Definition{
		Name: name, App: "files", Description: description, ReadOnly: true, Idempotent: true,
	}
}

func boundedInt(input *int, def, min, max int) (int, error) {
	if input == nil {
		return def, nil
	}
	if *input < min || *input > max {
		return 0, nextcloud.InvalidArgument
	}
	return *input, nil
}

// parsePath accepts raw user-relative paths. Encoded forms are deliberately
// rejected, so a client cannot create a second interpretation of a segment.
func parsePath(value string) ([]string, error) {
	if value == "/" {
		return []string{}, nil
	}
	if value == "" || len(value) > 4096 || strings.Contains(value, "://") {
		return nil, nextcloud.InvalidArgument
	}
	segments := strings.Split(strings.TrimPrefix(value, "/"), "/")
	if len(segments) > 128 {
		return nil, nextcloud.InvalidArgument
	}
	for _, segment := range segments {
		if !validSegment(segment) {
			return nil, nextcloud.InvalidArgument
		}
	}
	return segments, nil
}

func validSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." || len(segment) > 255 {
		return false
	}
	if !utf8.ValidString(segment) || strings.ContainsAny(segment, "/\\") ||
		strings.IndexFunc(segment, unicode.IsControl) >= 0 {
		return false
	}
	// A literal % is a valid filename character; a % followed by two hex
	// digits is indistinguishable from a pre-encoded user path.
	for i := 0; i+2 < len(segment); i++ {
		if segment[i] == '%' && isHex(segment[i+1]) && isHex(segment[i+2]) {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func canonical(segments []string) string {
	return "/" + strings.Join(segments, "/")
}

func davPath(session *nextcloud.Session, path []string) []string {
	return append([]string{"remote.php", "dav", "files", session.UserID}, path...)
}

func list(ctx context.Context, session *nextcloud.Session, in listInput) (nodeList, error) {
	limit, err := boundedInt(in.Limit, 20, 1, 100)
	if err != nil {
		return nodeList{}, err
	}
	path := in.Path
	if path == "" {
		path = "/"
	}
	segments, err := parsePath(path)
	if err != nil {
		return nodeList{}, err
	}
	nodes, err := propfind(ctx, session, segments, "1")
	if err != nil {
		return nodeList{}, err
	}
	parentPath := canonical(segments)
	parentFound := false
	items := make([]node, 0, min(len(nodes), limit+1))
	for _, n := range nodes {
		if n.Path == parentPath {
			if n.Kind != "folder" {
				return nodeList{}, nextcloud.InvalidArgument
			}
			parentFound = true
			continue
		}
		suffix, descendant := strings.CutPrefix(n.Path, strings.TrimSuffix(parentPath, "/")+"/")
		if !descendant || strings.Contains(suffix, "/") || suffix == "" {
			return nodeList{}, nextcloud.Unavailable
		}
		if len(items) <= limit {
			items = append(items, n)
		}
	}
	if !parentFound {
		return nodeList{}, nextcloud.Unavailable
	}
	return capNodes(items, limit), nil
}

func capNodes(items []node, limit int) nodeList {
	truncated := len(items) > limit
	if truncated {
		items = items[:limit]
	}
	return nodeList{Items: items, Truncated: truncated}
}

func stat(ctx context.Context, session *nextcloud.Session, in statInput) (node, error) {
	switch {
	case in.Ref.Path != nil && in.Ref.FileID == nil:
		path, err := parsePath(*in.Ref.Path)
		if err != nil {
			return node{}, err
		}
		return statPath(ctx, session, path)
	case in.Ref.Path == nil && in.Ref.FileID != nil && *in.Ref.FileID > 0:
		return lookupID(ctx, session, *in.Ref.FileID)
	default:
		return node{}, nextcloud.InvalidArgument
	}
}

func resolveLink(ctx context.Context, session *nextcloud.Session, in linkInput) (node, error) {
	base, err := url.Parse(session.BaseURL)
	if err != nil {
		return node{}, nextcloud.Unavailable
	}
	if len(in.URL) > 4096 {
		return node{}, nextcloud.InvalidArgument
	}
	link, err := url.Parse(in.URL)
	if err != nil {
		return node{}, nextcloud.InvalidArgument
	}
	if !sameOrigin(link, base) || link.User != nil || link.RawQuery != "" ||
		link.ForceQuery || link.Fragment != "" {
		return node{}, nextcloud.InvalidArgument
	}
	relative, ok := strings.CutPrefix(link.EscapedPath(), strings.TrimSuffix(base.EscapedPath(), "/")+"/")
	if !ok {
		return node{}, nextcloud.InvalidArgument
	}
	relative = strings.TrimPrefix(relative, "index.php/")
	fileID, ok := strings.CutPrefix(relative, "f/")
	if !ok || fileID == "" || strings.IndexFunc(fileID, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return node{}, nextcloud.InvalidArgument
	}
	id, err := strconv.ParseInt(fileID, 10, 64)
	if err != nil || id < 1 {
		return node{}, nextcloud.InvalidArgument
	}
	return lookupID(ctx, session, id)
}

func sameOrigin(u, base *url.URL) bool {
	return u.Host != "" && strings.EqualFold(u.Scheme, base.Scheme) &&
		strings.EqualFold(u.Host, base.Host)
}

func readText(ctx context.Context, session *nextcloud.Session, in textInput) (textResult, error) {
	start, err := boundedInt(in.StartLine, 1, 1, textLimit)
	if err != nil {
		return textResult{}, err
	}
	lines, err := boundedInt(in.MaxLines, 200, 1, 1000)
	if err != nil {
		return textResult{}, err
	}
	n, err := stat(ctx, session, statInput{Ref: in.Ref})
	if err != nil {
		return textResult{}, err
	}
	if n.Kind != "file" || !textMIME(n.MIMEType) {
		return textResult{}, nextcloud.Unsupported
	}
	resp, err := getFile(ctx, session, n, textLimit)
	if err != nil {
		return textResult{}, err
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		// Nextcloud may substitute a download-safe MIME type on GET.
		typ, _, _ := mime.ParseMediaType(contentType)
		if typ != "application/octet-stream" && !textMIME(contentType) {
			return textResult{}, nextcloud.Unsupported
		}
	}
	text := strings.TrimPrefix(string(resp.Body), "\ufeff")
	if !validText(text) {
		return textResult{}, nextcloud.Unsupported
	}
	return sliceLines(n, text, start, lines), nil
}

func textMIME(raw string) bool {
	typ, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return false
	}
	switch typ {
	case "application/json", "application/xml", "application/javascript", "application/yaml", "application/x-yaml":
		return true
	}
	return strings.HasPrefix(typ, "text/") || strings.HasSuffix(typ, "+json") || strings.HasSuffix(typ, "+xml")
}

func validText(text string) bool {
	return utf8.ValidString(text) && strings.IndexFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) == -1
}

func sliceLines(n node, text string, start, lines int) textResult {
	out := textResult{Node: n, StartLine: start}
	var result strings.Builder
	line := 1
	for fragment := range strings.SplitAfterSeq(text, "\n") {
		if fragment == "" {
			break
		}
		current := line
		line++
		if current < start {
			continue
		}
		if current-start >= lines || len(fragment) > resultLimit-result.Len() {
			if result.Len() == 0 {
				// A single long line cannot be paginated with a line offset.
				result.WriteString(fragment[:utf8Boundary(fragment, resultLimit)])
			} else {
				out.NextLine = current
			}
			out.Truncated = true
			break
		}
		result.WriteString(fragment)
	}
	out.Text = result.String()
	return out
}

func utf8Boundary(value string, length int) int {
	for length > 0 && length < len(value) && !utf8.RuneStart(value[length]) {
		length--
	}
	return length
}

func getFile(ctx context.Context, session *nextcloud.Session, n node, limit int) (nextcloud.Response, error) {
	if n.SizeBytes != nil && *n.SizeBytes > int64(limit) {
		return nextcloud.Response{}, nextcloud.SizeLimit
	}
	path, err := parsePath(n.Path)
	if err != nil {
		return nextcloud.Response{}, nextcloud.Unavailable
	}
	headers := http.Header{}
	if strongETag(n.ETag) {
		headers.Set("If-Match", n.ETag)
	}
	return session.Request(ctx, nextcloud.Request{
		Method: http.MethodGet, Segments: davPath(session, path), Header: headers,
		MaxBytes: int64(limit), Expected: []int{http.StatusOK},
	})
}

func downloadChunk(ctx context.Context, session *nextcloud.Session, in chunkInput) (chunkResult, error) {
	length, err := boundedInt(in.Length, chunkLimit, 1, chunkLimit)
	if err != nil {
		return chunkResult{}, err
	}
	if in.Offset < 0 || (in.Offset > 0 || in.ExpectedETag != "") && !strongETag(in.ExpectedETag) {
		return chunkResult{}, nextcloud.InvalidArgument
	}
	n, err := stat(ctx, session, statInput{Ref: in.Ref})
	if err != nil {
		return chunkResult{}, err
	}
	if n.Kind != "file" || !strongETag(n.ETag) || n.SizeBytes == nil {
		return chunkResult{}, nextcloud.Unsupported
	}
	if in.ExpectedETag != "" && n.ETag != in.ExpectedETag {
		return chunkResult{}, nextcloud.Conflict
	}
	total := *n.SizeBytes
	if in.Offset > total {
		return chunkResult{}, nextcloud.InvalidArgument
	}
	out := chunkResult{
		FileID: n.FileID, Name: n.Name, MIMEType: n.MIMEType, ETag: n.ETag, TotalBytes: total, Offset: in.Offset,
	}
	if out.MIMEType == "" {
		out.MIMEType = "application/octet-stream"
	}
	if in.Offset == total {
		out.EOF = true
		return out, nil
	}
	end := in.Offset + min(int64(length), total-in.Offset) - 1
	path, err := parsePath(n.Path)
	if err != nil {
		return chunkResult{}, nextcloud.Unavailable
	}
	headers := http.Header{}
	headers.Set("Range", fmt.Sprintf("bytes=%d-%d", in.Offset, end))
	headers.Set("If-Match", n.ETag)
	headers.Set("Accept-Encoding", "identity")
	resp, err := session.Request(ctx, nextcloud.Request{
		Method: http.MethodGet, Segments: davPath(session, path), Header: headers,
		MaxBytes: int64(length), Expected: []int{http.StatusPartialContent},
	})
	if err != nil {
		return chunkResult{}, err
	}
	if resp.Header.Get("ETag") != n.ETag {
		return chunkResult{}, nextcloud.Conflict
	}
	if !validRange(resp, in.Offset, end, total) {
		return chunkResult{}, nextcloud.Unavailable
	}
	out.BytesBase64 = base64.StdEncoding.EncodeToString(resp.Body)
	out.EOF = end+1 == total
	if !out.EOF {
		out.NextOffset = end + 1
	}
	return out, nil
}

func validRange(resp nextcloud.Response, start, end, total int64) bool {
	value, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes ")
	bounds, size, sizeOK := strings.Cut(value, "/")
	first, last, rangeOK := strings.Cut(bounds, "-")
	a, errA := strconv.ParseInt(first, 10, 64)
	b, errB := strconv.ParseInt(last, 10, 64)
	n, errN := strconv.ParseInt(size, 10, 64)
	encoding := resp.Header.Get("Content-Encoding")
	identity := encoding == "" || encoding == "identity"
	expected := a == start && b == end && n == total && int64(len(resp.Body)) == end-start+1
	return resp.Status == http.StatusPartialContent && identity && ok && sizeOK && rangeOK &&
		errors.Join(errA, errB, errN) == nil && expected
}

func strongETag(value string) bool {
	if len(value) < 2 || len(value) > 512 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	return strings.IndexFunc(value[1:len(value)-1], func(r rune) bool {
		return r < 0x21 || r == 0x7f || r == '"' || r == '\\'
	}) == -1
}
