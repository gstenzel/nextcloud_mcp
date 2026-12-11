package files

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

func zipFixture(t *testing.T, parts map[string]string) []byte {
	t.Helper()
	var raw bytes.Buffer
	archive := zip.NewWriter(&raw)
	for name, content := range parts {
		part, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func TestOfficeDocuments(t *testing.T) {
	t.Parallel()
	tests := []struct {
		format, want   string
		parts          map[string]string
		startSlide     *int
		expectedSlides int
	}{
		{
			format: "docx", want: "hello world",
			parts: map[string]string{
				"word/document.xml": fmt.Sprintf(
					`<w:document xmlns:w="%s"><w:body><w:p><w:r><w:t>hello world</w:t></w:r></w:p></w:body></w:document>`,
					wordNS,
				),
			},
		},
		{
			format: "odt", want: "hello  world",
			parts: map[string]string{
				"mimetype": "application/vnd.oasis.opendocument.text",
				"content.xml": fmt.Sprintf(
					`<office:document-content xmlns:office="%s" xmlns:text="%s"><office:body><office:text>
					<text:p>hello<text:s text:c="2"/>world</text:p></office:text></office:body></office:document-content>`,
					odfOfficeNS, odfTextNS,
				),
			},
		},
		{
			format: "xlsx", want: "Inputs\nlabel\t42\tinline",
			parts: map[string]string{
				"xl/workbook.xml": fmt.Sprintf(
					`<workbook xmlns="%s" xmlns:r="%s"><sheets><sheet name="Inputs" r:id="rSheet"/></sheets></workbook>`,
					sheetNS, officeRelNS,
				),
				"xl/_rels/workbook.xml.rels": fmt.Sprintf(
					`<Relationships xmlns="%s"><Relationship Id="rSheet" Type="%s/worksheet" Target="worksheets/sheet4.xml"/></Relationships>`,
					packageRelNS, officeRelNS,
				),
				"xl/sharedStrings.xml": fmt.Sprintf(
					`<sst xmlns="%s"><si><r><t>la</t></r><r><t>bel</t></r></si></sst>`,
					sheetNS,
				),
				"xl/worksheets/sheet4.xml": fmt.Sprintf(
					`<worksheet xmlns="%s"><sheetData><row><c t="s"><v>0</v></c>
					<c><v>42</v></c><c t="inlineStr"><is><t>inline</t></is></c>
					</row></sheetData></worksheet>`,
					sheetNS,
				),
			},
		},
		{
			format: "pptx", want: "Slide with higher filename", startSlide: new(2), expectedSlides: 2,
			parts: map[string]string{
				"ppt/presentation.xml": fmt.Sprintf(
					`<presentation xmlns="%s" xmlns:r="%s"><sldIdLst><sldId id="200" r:id="rFirst"/>
					<sldId id="123" r:id="rSecond"/></sldIdLst></presentation>`,
					presentationNS, officeRelNS,
				),
				"ppt/_rels/presentation.xml.rels": fmt.Sprintf(
					`<Relationships xmlns="%s"><Relationship Id="rFirst" Type="%s/slide" Target="slides/slide2.xml"/>
					<Relationship Id="rSecond" Type="%s/slide" Target="slides/slide9.xml"/></Relationships>`,
					packageRelNS, officeRelNS, officeRelNS,
				),
				"ppt/slides/slide2.xml": fmt.Sprintf(
					`<sld xmlns="%s" xmlns:a="%s"><a:p><a:r><a:t>First</a:t></a:r></a:p></sld>`,
					presentationNS, drawingNS,
				),
				"ppt/slides/slide9.xml": fmt.Sprintf(
					`<sld xmlns="%s" xmlns:a="%s"><a:p><a:r><a:t>Slide with higher filename</a:t></a:r></a:p></sld>`,
					presentationNS, drawingNS,
				),
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.format, func(t *testing.T) {
			t.Parallel()
			raw := zipFixture(t, tc.parts)
			path := "/docs/test." + tc.format
			session := fakeSession(func(_ context.Context, req nextcloud.Request) (nextcloud.Response, error) {
				if req.Method == "PROPFIND" {
					fixture := davFixture("/cloud/remote.php/dav/files/demo"+path, 12, false, int64(len(raw)))
					fixture = strings.ReplaceAll(fixture, "text/plain", "application/octet-stream")
					return multistatusFixture(fixture), nil
				}
				if req.Method != "GET" || req.MaxBytes != archiveLimit {
					t.Fatalf("unexpected retrieval: %+v", req)
				}
				return nextcloud.Response{Status: 200, Body: raw}, nil
			})
			out, err := extractDocument(t.Context(), session, documentInput{
				Ref: reference{Path: new(path)}, PageStart: tc.startSlide,
			})
			if err != nil || out.Format != tc.format || out.Text != tc.want || out.Pages != tc.expectedSlides {
				t.Fatalf("got %+v and %v, want %q", out, err, tc.want)
			}
		})
	}
}

func TestArchiveLimits(t *testing.T) {
	t.Parallel()
	t.Run("entry traversal", func(t *testing.T) {
		t.Parallel()
		raw := zipFixture(t, map[string]string{"../outside": "example"})
		_, err := readArchive(raw)
		if !errors.Is(err, nextcloud.Unsupported) {
			t.Fatalf("got %v, want unsupported", err)
		}
	})
	t.Run("declared inflated size", func(t *testing.T) {
		t.Parallel()
		raw := zipFixture(t, map[string]string{"word/document.xml": strings.Repeat("a", archiveInflated+1)})
		_, err := readArchive(raw)
		if !errors.Is(err, nextcloud.SizeLimit) {
			t.Fatalf("got %v, want size_limit", err)
		}
	})
	t.Run("directives", func(t *testing.T) {
		t.Parallel()
		raw := zipFixture(t, map[string]string{
			"word/document.xml": fmt.Sprintf(`<!DOCTYPE document SYSTEM "file:///ignored"><doc xmlns="%s"/>`, wordNS),
		})
		archive, err := readArchive(raw)
		if err != nil {
			t.Fatal(err)
		}
		err = archive.extractWord(t.Context(), &documentText{remaining: 100})
		if !errors.Is(err, nextcloud.Unsupported) {
			t.Fatalf("got %v, want unsupported", err)
		}
	})
}
