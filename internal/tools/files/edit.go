package files

import (
	"context"
	"net/http"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type textEdit struct {
	OldText string `json:"old_text" jsonschema:"Exact nonempty text that occurs exactly once in the current intermediate content."`
	NewText string `json:"new_text" jsonschema:"Replacement UTF-8 text. An empty string removes the match."`
}

type editInput struct {
	Ref          reference  `json:"ref"`
	ExpectedETag string     `json:"expected_etag" jsonschema:"Strong ETag from files_stat or files_read_text."`
	Edits        []textEdit `json:"edits" jsonschema:"One to 50 sequential exact replacements. No write occurs if a match is absent or ambiguous."`
}

func editText(ctx context.Context, s *nextcloud.Session, in editInput) (node, error) {
	if !strongETag(in.ExpectedETag) || len(in.Edits) == 0 || len(in.Edits) > 50 {
		return node{}, nextcloud.InvalidArgument
	}
	for _, e := range in.Edits {
		if e.OldText == "" || !validText(e.OldText) || !validText(e.NewText) {
			return node{}, nextcloud.InvalidArgument
		}
		if len(e.OldText) > uploadLimit || len(e.NewText) > uploadLimit {
			return node{}, nextcloud.SizeLimit
		}
	}
	path, n, err := matchedFile(ctx, s, in.Ref, in.ExpectedETag)
	if err != nil {
		return node{}, err
	}
	if !textMIME(n.MIMEType) {
		return node{}, nextcloud.Unsupported
	}
	response, err := getFile(ctx, s, n, uploadLimit)
	if err != nil {
		return node{}, err
	}
	content := string(response.Body)
	if !validText(content) {
		return node{}, nextcloud.Unsupported
	}
	for _, e := range in.Edits {
		first := strings.Index(content, e.OldText)
		// Count counts non-overlapping matches, which would accept "ana" in
		// "banana". Every occurrence, including an overlapping one, is ambiguous.
		if first < 0 || strings.LastIndex(content, e.OldText) != first {
			return node{}, nextcloud.Conflict
		}
		content = content[:first] + e.NewText + content[first+len(e.OldText):]
		if len(content) > uploadLimit {
			return node{}, nextcloud.SizeLimit
		}
	}
	headers := http.Header{"If-Match": {in.ExpectedETag}, "Content-Type": {n.MIMEType}}
	return putFile(ctx, s, path, []byte(content), headers, http.StatusNoContent)
}
