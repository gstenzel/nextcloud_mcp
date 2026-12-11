package files

import (
	"context"
	"encoding/base64"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const uploadLimit = 1 << 20

type createFolderInput struct {
	Path string `json:"path" jsonschema:"Path of one new folder. Its parent must already exist."`
}

type createInput struct {
	Path     string `json:"path" jsonschema:"Path of a new file. Existing resources are preserved."`
	Content  string `json:"content" jsonschema:"Content of the file, up to 1 MiB decoded."`
	Encoding string `json:"encoding" jsonschema:"Use utf8 for text or base64 for RFC 4648 encoded bytes."`
	MIMEType string `json:"mime_type,omitempty" jsonschema:"Optional media type without parameters."`
}

type updateInput struct {
	Ref          reference `json:"ref" jsonschema:"Identify an existing file by path or file_id."`
	Content      string    `json:"content" jsonschema:"Replacement content, up to 1 MiB decoded."`
	Encoding     string    `json:"encoding" jsonschema:"Use utf8 for text or base64 for RFC 4648 encoded bytes."`
	ExpectedETag string    `json:"expected_etag" jsonschema:"Strong ETag from files_stat or a previous write."`
	Approval     bool      `json:"human_has_given_approval"`
}

type transferInput struct {
	Source       reference `json:"source" jsonschema:"Identify an existing source file by path or file_id."`
	Destination  string    `json:"destination_path" jsonschema:"Destination path. Must not already exist."`
	ExpectedETag string    `json:"expected_source_etag" jsonschema:"Strong ETag of the source file."`
	Approval     bool      `json:"human_has_given_approval"`
}

type deleteInput struct {
	Ref          reference `json:"ref" jsonschema:"Identify a single file by path or file_id."`
	ExpectedETag string    `json:"expected_etag" jsonschema:"Strong ETag of the file."`
	Approval     bool      `json:"human_has_given_approval"`
}

type deleteResult struct {
	Deleted bool   `json:"deleted"`
	Path    string `json:"path"`
}

func writeDefinitions() []tool.Definition {
	return []tool.Definition{
		tool.New(
			writeDefinition("files_create_folder", "Create one folder in an existing parent folder.", false, false),
			createFolder,
		),
		tool.New(
			writeDefinition("files_create", "Create a file without overwriting existing resources.", false, false),
			createFile,
		),
		tool.New(
			writeDefinition("files_update", "Replace a file only when its strong ETag matches.", true, true),
			updateFile,
		),
		tool.New(
			writeDefinition("files_copy", "Copy one file to an unused path. Requires the source file's strong ETag.", false, true),
			transfer("COPY"),
		),
		tool.New(
			writeDefinition("files_move", "Move one file to an unused path. Requires the source file's strong ETag.", true, true),
			transfer("MOVE"),
		),
		tool.New(
			writeDefinition("files_delete", "Delete one file if its strong ETag matches. Folder deletion is unsupported.", true, true),
			deleteFile,
		),
	}
}

func writeDefinition(name, description string, destructive, approval bool) tool.Definition {
	return tool.Definition{
		Name:                   name,
		App:                    "files",
		Description:            description,
		Destructive:            destructive,
		Idempotent:             true,
		Approval:               approval,
		NeedsWriteVerification: true,
	}
}

func nonRootPath(raw string) ([]string, error) {
	path, err := parsePath(raw)
	if err != nil || len(path) == 0 {
		return nil, nextcloud.InvalidArgument
	}
	return path, nil
}

func createFolder(ctx context.Context, session *nextcloud.Session, in createFolderInput) (node, error) {
	path, err := nonRootPath(in.Path)
	if err != nil {
		return node{}, err
	}
	headers := http.Header{}
	headers.Set("If-None-Match", "*")
	_, err = session.Request(ctx, nextcloud.Request{
		Method: "MKCOL", Segments: davPath(session, path), Header: headers,
		MaxBytes: davLimit, Expected: []int{http.StatusCreated},
	})
	if err != nil {
		return node{}, err
	}
	return statPath(ctx, session, path)
}

func createFile(ctx context.Context, session *nextcloud.Session, in createInput) (node, error) {
	path, err := nonRootPath(in.Path)
	if err != nil {
		return node{}, err
	}
	body, contentType, err := fileBody(in.Content, in.Encoding, in.MIMEType)
	if err != nil {
		return node{}, err
	}
	headers := http.Header{}
	headers.Set("Content-Type", contentType)
	headers.Set("If-None-Match", "*")
	return putFile(ctx, session, path, body, headers, http.StatusCreated)
}

func updateFile(ctx context.Context, session *nextcloud.Session, in updateInput) (node, error) {
	if !in.Approval || !strongETag(in.ExpectedETag) {
		return node{}, nextcloud.InvalidArgument
	}
	body, contentType, err := fileBody(in.Content, in.Encoding, "")
	if err != nil {
		return node{}, err
	}
	path, n, err := matchedFile(ctx, session, in.Ref, in.ExpectedETag)
	if err != nil {
		return node{}, err
	}
	if typ, _, err := mime.ParseMediaType(n.MIMEType); err == nil && strings.Contains(typ, "/") {
		contentType = typ
	}
	headers := http.Header{}
	headers.Set("Content-Type", contentType)
	headers.Set("If-Match", in.ExpectedETag)
	return putFile(ctx, session, path, body, headers, http.StatusNoContent)
}

func fileBody(content, encoding, contentType string) ([]byte, string, error) {
	var body []byte
	switch encoding {
	case "utf8":
		if len(content) > uploadLimit {
			return nil, "", nextcloud.SizeLimit
		}
		if !utf8.ValidString(content) {
			return nil, "", nextcloud.InvalidArgument
		}
		body = []byte(content)
		if contentType == "" {
			contentType = "text/plain; charset=utf-8"
		}
	case "base64":
		if len(content) > base64.StdEncoding.EncodedLen(uploadLimit) {
			return nil, "", nextcloud.SizeLimit
		}
		data, err := base64.StdEncoding.Strict().DecodeString(content)
		if err != nil || strings.ContainsAny(content, "\r\n") {
			return nil, "", nextcloud.InvalidArgument
		}
		if len(data) > uploadLimit {
			return nil, "", nextcloud.SizeLimit
		}
		body = data
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	default:
		return nil, "", nextcloud.InvalidArgument
	}
	typ, _, err := mime.ParseMediaType(contentType)
	if err != nil || len(contentType) > 255 || !strings.Contains(typ, "/") ||
		strings.Contains(typ, "*") || strings.ContainsAny(contentType, "\r\n") {
		return nil, "", nextcloud.InvalidArgument
	}
	return body, contentType, nil
}

func putFile(
	ctx context.Context,
	session *nextcloud.Session,
	path []string,
	body []byte,
	headers http.Header,
	expected int,
) (node, error) {
	_, err := session.Request(ctx, nextcloud.Request{
		Method: http.MethodPut, Segments: davPath(session, path), Header: headers,
		Body: body, MaxBytes: davLimit, Expected: []int{expected},
	})
	if err != nil {
		return node{}, err
	}
	return statPath(ctx, session, path)
}

func matchedFile(
	ctx context.Context,
	session *nextcloud.Session,
	ref reference,
	expectedETag string,
) ([]string, node, error) {
	n, err := stat(ctx, session, statInput{Ref: ref})
	if err != nil {
		return nil, node{}, err
	}
	if n.Kind != "file" {
		return nil, node{}, nextcloud.InvalidArgument
	}
	if n.ETag != expectedETag {
		return nil, node{}, nextcloud.Conflict
	}
	path, err := nonRootPath(n.Path)
	if err != nil {
		return nil, node{}, nextcloud.Unavailable
	}
	return path, n, nil
}

func transfer(method string) func(context.Context, *nextcloud.Session, transferInput) (node, error) {
	return func(ctx context.Context, session *nextcloud.Session, in transferInput) (node, error) {
		if !in.Approval || !strongETag(in.ExpectedETag) {
			return node{}, nextcloud.InvalidArgument
		}
		dest, err := nonRootPath(in.Destination)
		if err != nil {
			return node{}, err
		}
		source, _, err := matchedFile(ctx, session, in.Source, in.ExpectedETag)
		if err != nil {
			return node{}, err
		}
		if canonical(source) == canonical(dest) {
			return node{}, nextcloud.InvalidArgument
		}
		escapedDest := davPath(session, dest)
		for i, segment := range escapedDest {
			escapedDest[i] = url.PathEscape(segment)
		}
		headers := http.Header{}
		headers.Set("Destination", strings.TrimSuffix(session.BaseURL, "/")+canonical(escapedDest))
		headers.Set("Overwrite", "F")
		headers.Set("If-Match", in.ExpectedETag)
		_, err = session.Request(ctx, nextcloud.Request{
			Method: method, Segments: davPath(session, source), Header: headers,
			MaxBytes: davLimit, Expected: []int{http.StatusCreated},
		})
		if err != nil {
			return node{}, err
		}
		return statPath(ctx, session, dest)
	}
}

func deleteFile(ctx context.Context, session *nextcloud.Session, in deleteInput) (deleteResult, error) {
	if !in.Approval || !strongETag(in.ExpectedETag) {
		return deleteResult{}, nextcloud.InvalidArgument
	}
	path, _, err := matchedFile(ctx, session, in.Ref, in.ExpectedETag)
	if err != nil {
		return deleteResult{}, err
	}
	headers := http.Header{}
	headers.Set("If-Match", in.ExpectedETag)
	_, err = session.Request(ctx, nextcloud.Request{
		Method: http.MethodDelete, Segments: davPath(session, path), Header: headers,
		MaxBytes: davLimit, Expected: []int{http.StatusNoContent},
	})
	if err != nil {
		return deleteResult{}, err
	}
	return deleteResult{Deleted: true, Path: canonical(path)}, nil
}
