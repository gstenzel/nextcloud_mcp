package files

import (
	"context"
	"encoding/xml"
	"strconv"
	"strings"

	"github.com/gstenzel/nextcloud_mcp/internal/nextcloud"
)

type officeRelationships struct {
	Items []officeRelationship `xml:"http://schemas.openxmlformats.org/package/2006/relationships Relationship"`
}

type officeRelationship struct {
	ID     string `xml:"Id,attr"`
	Type   string `xml:"Type,attr"`
	Target string `xml:"Target,attr"`
	Mode   string `xml:"TargetMode,attr"`
}

func (archive documentArchive) decode(
	ctx context.Context,
	name string,
	root xml.Name,
	out any,
) error {
	raw, err := archive.part(ctx, name)
	if err != nil {
		return err
	}
	if err := xmlTokens(ctx, raw, root, nil); err != nil {
		return err
	}
	if err := xml.Unmarshal(raw, out); err != nil {
		return nextcloud.Unsupported
	}
	return nil
}

func (archive documentArchive) relationships(
	ctx context.Context,
	file string,
) (map[string]officeRelationship, error) {
	var rels officeRelationships
	err := archive.decode(ctx, file, xml.Name{Space: packageRelNS, Local: "Relationships"}, &rels)
	if err != nil {
		return nil, err
	}
	out := make(map[string]officeRelationship, len(rels.Items))
	for _, rel := range rels.Items {
		if rel.ID == "" || len(rel.ID) > 256 || out[rel.ID].ID != "" {
			return nil, nextcloud.Unsupported
		}
		out[rel.ID] = rel
	}
	return out, nil
}

func (rel officeRelationship) partPath(root, prefix, subtype string) (string, error) {
	if rel.Type != officeRelNS+"/"+subtype || (rel.Mode != "" && rel.Mode != "Internal") {
		return "", nextcloud.Unsupported
	}
	target := rel.Target
	if strings.HasPrefix(target, "/") {
		target = strings.TrimPrefix(target, "/")
	} else {
		target = root + "/" + target
	}
	number, ok := strings.CutPrefix(target, root+"/"+prefix)
	number, isXML := strings.CutSuffix(number, ".xml")
	if !ok || !isXML || strings.IndexFunc(number, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return "", nextcloud.Unsupported
	}
	n, err := strconv.Atoi(number)
	if err != nil || n <= 0 {
		return "", nextcloud.Unsupported
	}
	return target, nil
}

type presentation struct {
	Slides []slideReference `xml:"http://schemas.openxmlformats.org/presentationml/2006/main sldIdLst>sldId"`
}

type slideReference struct {
	RelID string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
}

func (archive documentArchive) extractSlides(
	ctx context.Context,
	text *documentText,
	start, end int,
	explicitEnd bool,
) (int, error) {
	var list presentation
	err := archive.decode(
		ctx,
		"ppt/presentation.xml",
		xml.Name{Space: presentationNS, Local: "presentation"},
		&list,
	)
	if err != nil {
		return 0, err
	}
	count := len(list.Slides)
	if count > maxArchiveEntries {
		return 0, nextcloud.SizeLimit
	}
	if count == 0 || start > count || explicitEnd && end > count {
		return 0, nextcloud.InvalidArgument
	}
	rels, err := archive.relationships(ctx, "ppt/_rels/presentation.xml.rels")
	if err != nil {
		return 0, err
	}
	for i := start - 1; i < min(count, end); i++ {
		file, err := rels[list.Slides[i].RelID].partPath("ppt", "slides/slide", "slide")
		if err != nil {
			return 0, err
		}
		raw, err := archive.part(ctx, file)
		if err != nil {
			return 0, err
		}
		if i >= start {
			text.add("\n")
		}
		err = xmlTokens(ctx, raw, xml.Name{Space: presentationNS, Local: "sld"}, runText(text, drawingNS))
		if err != nil {
			return 0, err
		}
		if text.truncated {
			break
		}
	}
	return count, nil
}

type workbook struct {
	Sheets []sheetReference `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main sheets>sheet"`
}

type sheetReference struct {
	RelID string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
	Name  string `xml:"name,attr"`
}

type cellText struct {
	Text string `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main t"`
	Runs []struct {
		Text string `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main t"`
	} `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main r"`
}

func (t cellText) plain() string {
	if len(t.Runs) == 0 {
		return t.Text
	}
	var text strings.Builder
	text.WriteString(t.Text)
	for _, run := range t.Runs {
		text.WriteString(run.Text)
	}
	return text.String()
}

type commonStrings struct {
	Items []cellText `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main si"`
}

type worksheet struct {
	Rows []row `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main sheetData>row"`
}

type row struct {
	Cells []cell `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main c"`
}

type cell struct {
	Type   string   `xml:"t,attr"`
	Value  string   `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main v"`
	Inline cellText `xml:"http://schemas.openxmlformats.org/spreadsheetml/2006/main is"`
}

func (archive documentArchive) extractSheets(ctx context.Context, text *documentText) error {
	var book workbook
	err := archive.decode(ctx, "xl/workbook.xml", xml.Name{Space: sheetNS, Local: "workbook"}, &book)
	if err != nil {
		return err
	}
	if len(book.Sheets) > maxArchiveEntries {
		return nextcloud.SizeLimit
	}
	rels, err := archive.relationships(ctx, "xl/_rels/workbook.xml.rels")
	if err != nil {
		return err
	}
	var common commonStrings
	if archive["xl/sharedStrings.xml"] != nil {
		err := archive.decode(ctx, "xl/sharedStrings.xml", xml.Name{Space: sheetNS, Local: "sst"}, &common)
		if err != nil {
			return err
		}
	}
	for i, ref := range book.Sheets {
		file, err := rels[ref.RelID].partPath("xl", "worksheets/sheet", "worksheet")
		if err != nil {
			return err
		}
		var sheet worksheet
		err = archive.decode(ctx, file, xml.Name{Space: sheetNS, Local: "worksheet"}, &sheet)
		if err != nil {
			return err
		}
		if i > 0 {
			text.add("\n")
		}
		text.add(ref.Name)
		text.add("\n")
		if err := sheet.extractRows(text, common.Items); err != nil {
			return err
		}
		if text.truncated {
			break
		}
	}
	return nil
}

func (sheet worksheet) extractRows(text *documentText, common []cellText) error {
	for _, row := range sheet.Rows {
		for column, cell := range row.Cells {
			value, err := cell.plain(common)
			if err != nil {
				return err
			}
			if column > 0 {
				text.add("\t")
			}
			text.add(value)
			if text.truncated {
				return nil
			}
		}
		text.add("\n")
	}
	return nil
}

func (c cell) plain(common []cellText) (string, error) {
	switch c.Type {
	case "s":
		id, err := strconv.Atoi(c.Value)
		if err != nil || id < 0 || id >= len(common) {
			return "", nextcloud.Unsupported
		}
		return common[id].plain(), nil
	case "inlineStr":
		return c.Inline.plain(), nil
	case "b":
		switch c.Value {
		case "0":
			return "false", nil
		case "1":
			return "true", nil
		default:
			return "", nextcloud.Unsupported
		}
	default:
		return c.Value, nil
	}
}
