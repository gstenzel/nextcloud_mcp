package files

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"mime"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
	"github.com/gstenzel/nextcloud_mcp/internal/tool"
)

const (
	archiveLimit      = 2 << 20
	archiveInflated   = 16 << 20
	partLimit         = 2 << 20
	maxArchiveEntries = 1024
	maxXMLDepth       = 64
	maxXMLTokens      = 150_000

	wordNS         = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	sheetNS        = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	presentationNS = "http://schemas.openxmlformats.org/presentationml/2006/main"
	drawingNS      = "http://schemas.openxmlformats.org/drawingml/2006/main"
	officeRelNS    = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	packageRelNS   = "http://schemas.openxmlformats.org/package/2006/relationships"
	odfOfficeNS    = "urn:oasis:names:tc:opendocument:xmlns:office:1.0"
	odfTextNS      = "urn:oasis:names:tc:opendocument:xmlns:text:1.0"
)

type documentInput struct {
	Ref       reference `json:"ref" jsonschema:"Identify a DOCX, XLSX, PPTX, or ODT document by file ID or path."`
	PageStart *int      `json:"page_start,omitempty" jsonschema:"First 1-based slide, supported for PPTX only."`
	PageEnd   *int      `json:"page_end,omitempty" jsonschema:"Last 1-based slide, inclusive, supported for PPTX only."`
	MaxChars  *int      `json:"max_chars,omitempty" jsonschema:"Maximum characters, 1 to 100000. Defaults to 20000."`
}

type documentResult struct {
	Node      node     `json:"node"`
	Text      string   `json:"text"`
	Format    string   `json:"format"`
	Pages     int      `json:"pages,omitempty"`
	Truncated bool     `json:"truncated"`
	Warnings  []string `json:"warnings"`
}

type documentArchive map[string]*zip.File

func documentDefinition() tool.Definition {
	return tool.New(
		readDefinition(
			"files_extract_text",
			"Extract text from a small DOCX, XLSX, PPTX, or ODT document (up to 2 MiB compressed). "+
				"PPTX accepts a slide range. PDF, layout, macros, and external resources are unsupported.",
		),
		extractDocument,
	)
}

func extractDocument(ctx context.Context, session *nextcloud.Session, in documentInput) (documentResult, error) {
	limit, err := boundedInt(in.MaxChars, 20_000, 1, 100_000)
	if err != nil {
		return documentResult{}, err
	}
	start, err := boundedInt(in.PageStart, 1, 1, maxArchiveEntries)
	if err != nil {
		return documentResult{}, err
	}
	end, err := boundedInt(in.PageEnd, maxArchiveEntries, start, maxArchiveEntries)
	if err != nil {
		return documentResult{}, err
	}
	n, err := stat(ctx, session, statInput{Ref: in.Ref})
	if err != nil {
		return documentResult{}, err
	}
	format := documentFormat(n)
	if n.Kind != "file" || format == "" {
		return documentResult{}, nextcloud.Unsupported
	}
	if format != "pptx" && (in.PageStart != nil || in.PageEnd != nil) {
		return documentResult{}, nextcloud.InvalidArgument
	}
	resp, err := getFile(ctx, session, n, archiveLimit)
	if err != nil {
		return documentResult{}, err
	}
	archive, err := readArchive(resp.Body)
	if err != nil {
		return documentResult{}, err
	}
	out := documentResult{Node: n, Format: format, Warnings: []string{}}
	text := documentText{remaining: limit}
	switch format {
	case "docx":
		err = archive.extractWord(ctx, &text)
	case "odt":
		err = archive.extractODT(ctx, &text)
	case "xlsx":
		err = archive.extractSheets(ctx, &text)
		out.Warnings = append(out.Warnings, "Values are stored cell values. Formatting and formula recalculation are unavailable.")
	case "pptx":
		out.Pages, err = archive.extractSlides(ctx, &text, start, end, in.PageEnd != nil)
	}
	if err != nil {
		return documentResult{}, err
	}
	out.Text = strings.TrimSpace(text.builder.String())
	out.Truncated = text.truncated
	return out, nil
}

func documentFormat(n node) string {
	switch typ, _, _ := mime.ParseMediaType(n.MIMEType); typ {
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return "xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return "pptx"
	case "application/vnd.oasis.opendocument.text":
		return "odt"
	case "application/octet-stream", "application/zip", "":
		extension := strings.ToLower(path.Ext(n.Name))
		switch extension {
		case ".docx", ".xlsx", ".pptx", ".odt":
			return extension[1:]
		}
	}
	return ""
}

func readArchive(raw []byte) (documentArchive, error) {
	if len(raw) > archiveLimit {
		return nil, nextcloud.SizeLimit
	}
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, nextcloud.Unsupported
	}
	if len(reader.File) > maxArchiveEntries {
		return nil, nextcloud.SizeLimit
	}
	archive := documentArchive{}
	var total uint64
	for _, file := range reader.File {
		name := strings.TrimSuffix(file.Name, "/")
		if name == "" || !utf8.ValidString(name) || !archivePath(name) || file.Flags&1 != 0 {
			return nil, nextcloud.Unsupported
		}
		if file.FileInfo().IsDir() {
			continue
		}
		if !file.Mode().IsRegular() || archive[name] != nil {
			return nil, nextcloud.Unsupported
		}
		if file.UncompressedSize64 > archiveInflated-total {
			return nil, nextcloud.SizeLimit
		}
		total += file.UncompressedSize64
		archive[name] = file
	}
	return archive, nil
}

func archivePath(name string) bool {
	if strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (archive documentArchive) part(ctx context.Context, name string) ([]byte, error) {
	file := archive[name]
	if file == nil {
		return nil, nextcloud.Unsupported
	}
	if file.UncompressedSize64 > partLimit {
		return nil, nextcloud.SizeLimit
	}
	handle, err := file.Open()
	if err != nil {
		return nil, nextcloud.Unsupported
	}
	defer handle.Close()
	reader := contextReader{ctx: ctx, reader: handle}
	raw, err := io.ReadAll(io.LimitReader(reader, int64(file.UncompressedSize64)+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, nextcloud.Unavailable
		}
		return nil, nextcloud.Unsupported
	}
	if uint64(len(raw)) != file.UncompressedSize64 {
		return nil, nextcloud.Unsupported
	}
	return raw, nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// xmlTokens enforces depth and work limits on every selected part. The XML
// decoder has no external entity resolver; directives are rejected entirely.
func xmlTokens(
	ctx context.Context,
	raw []byte,
	expected xml.Name,
	consume func(xml.Token),
) error {
	decoder := xml.NewDecoder(contextReader{ctx: ctx, reader: bytes.NewReader(raw)})
	depth := 0
	rootSeen := false
	for count := 0; count < maxXMLTokens; count++ {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			if depth != 0 || !rootSeen {
				return nextcloud.Unsupported
			}
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return nextcloud.Unavailable
			}
			return nextcloud.Unsupported
		}
		switch t := token.(type) {
		case xml.Directive:
			return nextcloud.Unsupported
		case xml.StartElement:
			if depth == 0 {
				if rootSeen || t.Name != expected {
					return nextcloud.Unsupported
				}
				rootSeen = true
			}
			depth++
			if depth > maxXMLDepth {
				return nextcloud.SizeLimit
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) != 0 {
				return nextcloud.Unsupported
			}
		}
		if consume != nil {
			consume(token)
		}
	}
	return nextcloud.SizeLimit
}

type documentText struct {
	builder   strings.Builder
	remaining int
	truncated bool
}

func (t *documentText) add(value string) {
	for _, r := range value {
		if unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t' {
			continue
		}
		if t.remaining == 0 {
			t.truncated = true
			return
		}
		t.builder.WriteRune(r)
		t.remaining--
	}
}

func (archive documentArchive) extractWord(ctx context.Context, text *documentText) error {
	raw, err := archive.part(ctx, "word/document.xml")
	if err != nil {
		return err
	}
	return xmlTokens(
		ctx,
		raw,
		xml.Name{Space: wordNS, Local: "document"},
		runText(text, wordNS),
	)
}

func runText(text *documentText, namespace string) func(xml.Token) {
	insideRun := false
	return func(token xml.Token) {
		switch t := token.(type) {
		case xml.StartElement:
			if t.Name.Space != namespace {
				return
			}
			switch t.Name.Local {
			case "t":
				insideRun = true
			case "tab":
				text.add("\t")
			case "br":
				text.add("\n")
			}
		case xml.EndElement:
			if t.Name.Space != namespace {
				return
			}
			switch t.Name.Local {
			case "t":
				insideRun = false
			case "p":
				text.add("\n")
			}
		case xml.CharData:
			if insideRun {
				text.add(string(t))
			}
		}
	}
}

func (archive documentArchive) extractODT(ctx context.Context, text *documentText) error {
	mediaType, err := archive.part(ctx, "mimetype")
	if err != nil {
		return err
	}
	if string(mediaType) != "application/vnd.oasis.opendocument.text" {
		return nextcloud.Unsupported
	}
	raw, err := archive.part(ctx, "content.xml")
	if err != nil {
		return err
	}
	depth, visibleDepth, hiddenDepth := 0, 0, 0
	return xmlTokens(
		ctx,
		raw,
		xml.Name{Space: odfOfficeNS, Local: "document-content"},
		func(token xml.Token) {
			switch t := token.(type) {
			case xml.StartElement:
				depth++
				if hiddenDepth != 0 {
					return
				}
				if t.Name.Space != odfTextNS {
					if visibleDepth != 0 {
						hiddenDepth = depth
					}
					return
				}
				switch t.Name.Local {
				case "p", "h":
					if visibleDepth == 0 {
						visibleDepth = depth
					}
				case "span", "a":
				case "s":
					if visibleDepth != 0 {
						count := 1
						for _, a := range t.Attr {
							if a.Name == (xml.Name{Space: odfTextNS, Local: "c"}) {
								if n, err := strconv.Atoi(a.Value); err == nil && n > 0 {
									count = min(n, text.remaining+1)
								}
							}
						}
						text.add(strings.Repeat(" ", count))
					}
				case "line-break":
					if visibleDepth != 0 {
						text.add("\n")
					}
				case "tab":
					if visibleDepth != 0 {
						text.add("\t")
					}
				default:
					if visibleDepth != 0 {
						hiddenDepth = depth
					}
				}
			case xml.EndElement:
				if hiddenDepth == depth {
					hiddenDepth = 0
				}
				if visibleDepth == depth {
					visibleDepth = 0
					text.add("\n")
				}
				depth--
			case xml.CharData:
				if visibleDepth != 0 && hiddenDepth == 0 {
					text.add(string(t))
				}
			}
		},
	)
}
