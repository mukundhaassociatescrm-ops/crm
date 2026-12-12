package main

// Small styled XLSX writer for formatted reports (GST abstract, ledgers): fonts, fills,
// borders, number formats, merged cells, A4 print setup.

import (
	"archive/zip"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// cell styles (index into cellXfs below)
const (
	xsDefault  = 0
	xsTitle    = 1  // bold 14 white on dark fill
	xsLabel    = 2  // bold grey label
	xsText     = 3  // plain text
	xsSection  = 4  // section heading: bold white on teal
	xsColHead  = 5  // column heading: bold on light fill, centred, border
	xsNum      = 6  // #,##0.00 with border
	xsNumTot   = 7  // bold number, total fill
	xsNumHi    = 8  // bold number, highlight fill
	xsTextB    = 9  // text with border
	xsTextTot  = 10 // bold text, total fill
	xsTextHi   = 11 // bold text, highlight fill
	xsFoot     = 12 // small italic grey
	xsValue    = 13 // detail value: bold, left, bottom border
	xsNumOut   = 14 // bold number, output-total fill (pink)
	xsTextOut  = 15 // bold text, output-total fill (pink)
	xsSubtitle = 16 // bold 11 centred
	xsNumGood  = 17 // bold number, green fill (ITC)
	xsTextGood = 18
	xsNumCash  = 19 // bold number, orange fill (cash / challan)
	xsTextCash = 20
)

type xc struct {
	V any
	S int
}

type styledSheet struct {
	Name      string
	Widths    []float64
	Rows      [][]xc
	Merges    []string
	Landscape bool
	FitWidth  bool
}

func xcText(s string, st int) xc { return xc{s, st} }

func writeStyledXLSX(w io.Writer, sheets []styledSheet) error {
	z := zip.NewWriter(w)
	add := func(name, body string) {
		f, _ := z.Create(name)
		f.Write([]byte(body))
	}
	var ct, wb, rels strings.Builder
	ct.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`)
	wb.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><sheets>`)
	rels.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for i, sh := range sheets {
		n := i + 1
		ct.WriteString(fmt.Sprintf(`<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, n))
		name := sh.Name
		if len(name) > 31 {
			name = name[:31]
		}
		wb.WriteString(fmt.Sprintf(`<sheet name="%s" sheetId="%d" r:id="rId%d"/>`, xmlEsc(name), n, n))
		rels.WriteString(fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, n, n))
		var s strings.Builder
		s.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">`)
		if sh.FitWidth {
			s.WriteString(`<sheetPr><pageSetUpPr fitToPage="1"/></sheetPr>`)
		}
		s.WriteString(`<sheetViews><sheetView workbookViewId="0" showGridLines="0"/></sheetViews><sheetFormatPr defaultRowHeight="15"/><cols>`)
		for c, wd := range sh.Widths {
			s.WriteString(fmt.Sprintf(`<col min="%d" max="%d" width="%.1f" customWidth="1"/>`, c+1, c+1, wd))
		}
		s.WriteString(`</cols><sheetData>`)
		for ri, row := range sh.Rows {
			r := ri + 1
			ht := ""
			for _, c := range row {
				if c.S == xsTitle {
					ht = ` ht="24" customHeight="1"`
				} else if c.S == xsSection && ht == "" {
					ht = ` ht="18" customHeight="1"`
				}
			}
			s.WriteString(fmt.Sprintf(`<row r="%d"%s>`, r, ht))
			for ci, c := range row {
				ref := fmt.Sprintf("%s%d", colName(ci), r)
				st := ""
				if c.S != 0 {
					st = fmt.Sprintf(` s="%d"`, c.S)
				}
				switch x := c.V.(type) {
				case nil:
					if c.S != 0 {
						s.WriteString(fmt.Sprintf(`<c r="%s"%s/>`, ref, st))
					}
				case float64:
					s.WriteString(fmt.Sprintf(`<c r="%s"%s><v>%s</v></c>`, ref, st, strconv.FormatFloat(x, 'f', -1, 64)))
				case int:
					s.WriteString(fmt.Sprintf(`<c r="%s"%s><v>%d</v></c>`, ref, st, x))
				default:
					s.WriteString(fmt.Sprintf(`<c r="%s" t="inlineStr"%s><is><t xml:space="preserve">%s</t></is></c>`, ref, st, xmlEsc(fmt.Sprint(x))))
				}
			}
			s.WriteString(`</row>`)
		}
		s.WriteString(`</sheetData>`)
		if len(sh.Merges) > 0 {
			s.WriteString(fmt.Sprintf(`<mergeCells count="%d">`, len(sh.Merges)))
			for _, m := range sh.Merges {
				s.WriteString(`<mergeCell ref="` + m + `"/>`)
			}
			s.WriteString(`</mergeCells>`)
		}
		s.WriteString(`<printOptions horizontalCentered="1"/><pageMargins left="0.4" right="0.4" top="0.5" bottom="0.5" header="0.3" footer="0.3"/>`)
		orient := "portrait"
		if sh.Landscape {
			orient = "landscape"
		}
		fit := ""
		if sh.FitWidth {
			fit = ` fitToWidth="1" fitToHeight="0"`
		}
		s.WriteString(fmt.Sprintf(`<pageSetup paperSize="9" orientation="%s"%s/>`, orient, fit))
		s.WriteString(`</worksheet>`)
		add(fmt.Sprintf("xl/worksheets/sheet%d.xml", n), s.String())
	}
	ct.WriteString(`</Types>`)
	wb.WriteString(`</sheets></workbook>`)
	rels.WriteString(fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`, len(sheets)+1))
	add("[Content_Types].xml", ct.String())
	add("_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`)
	add("xl/workbook.xml", wb.String())
	add("xl/_rels/workbook.xml.rels", rels.String())
	add("xl/styles.xml", styledXLSXStyles)
	return z.Close()
}

// fonts: 0 normal 10, 1 bold 14 white, 2 bold 10 grey, 3 bold 10, 4 bold 10 white, 5 italic 8 grey, 6 bold 11
// fills: 0 none, 1 gray125, 2 dark navy, 3 teal, 4 light grey, 5 total blue, 6 highlight yellow, 7 pink, 8 green, 9 orange
// borders: 0 none, 1 thin all, 2 bottom hair
const styledXLSXStyles = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
	`<numFmts count="1"><numFmt numFmtId="164" formatCode="#,##0.00;[Red]-#,##0.00;&quot;-&quot;"/></numFmts>` +
	`<fonts count="7"><font><sz val="10"/><name val="Calibri"/></font><font><b/><sz val="14"/><color rgb="FFFFFFFF"/><name val="Calibri"/></font><font><b/><sz val="9"/><color rgb="FF5A6A64"/><name val="Calibri"/></font><font><b/><sz val="10"/><name val="Calibri"/></font><font><b/><sz val="10"/><color rgb="FFFFFFFF"/><name val="Calibri"/></font><font><i/><sz val="8"/><color rgb="FF808080"/><name val="Calibri"/></font><font><b/><sz val="11"/><name val="Calibri"/></font></fonts>` +
	`<fills count="10"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FF0F3D33"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FF1F8A5B"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FFEEF2EF"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FFDDEBF7"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FFFFEB9C"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FFFFC7D9"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FFC6EFCE"/></patternFill></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FFFCE4D6"/></patternFill></fill></fills>` +
	`<borders count="3"><border/><border><left style="thin"><color rgb="FFBFC9C4"/></left><right style="thin"><color rgb="FFBFC9C4"/></right><top style="thin"><color rgb="FFBFC9C4"/></top><bottom style="thin"><color rgb="FFBFC9C4"/></bottom></border><border><bottom style="hair"><color rgb="FF9AA8A2"/></bottom></border></borders>` +
	`<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="21">` +
	`<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/>` + // 0
	`<xf numFmtId="0" fontId="1" fillId="2" borderId="0" xfId="0" applyFont="1" applyFill="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>` + // 1 title
	`<xf numFmtId="0" fontId="2" fillId="0" borderId="0" xfId="0" applyFont="1" applyAlignment="1"><alignment vertical="center"/></xf>` + // 2 label
	`<xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0" applyAlignment="1"><alignment vertical="center" wrapText="1"/></xf>` + // 3 text
	`<xf numFmtId="0" fontId="4" fillId="3" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment vertical="center"/></xf>` + // 4 section
	`<xf numFmtId="0" fontId="4" fillId="3" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>` + // 5 col head
	`<xf numFmtId="164" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1"/>` + // 6 num
	`<xf numFmtId="164" fontId="3" fillId="5" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // 7 num tot
	`<xf numFmtId="164" fontId="3" fillId="6" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // 8 num hi
	`<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1" applyAlignment="1"><alignment vertical="center" wrapText="1"/></xf>` + // 9 text b
	`<xf numFmtId="0" fontId="3" fillId="5" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // 10 text tot
	`<xf numFmtId="0" fontId="3" fillId="6" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // 11 text hi
	`<xf numFmtId="0" fontId="5" fillId="0" borderId="0" xfId="0" applyFont="1"/>` + // 12 foot
	`<xf numFmtId="0" fontId="3" fillId="0" borderId="2" xfId="0" applyFont="1" applyBorder="1" applyAlignment="1"><alignment horizontal="left" vertical="center" wrapText="1"/></xf>` + // 13 value
	`<xf numFmtId="164" fontId="3" fillId="7" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // 14 num out
	`<xf numFmtId="0" fontId="3" fillId="7" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // 15 text out
	`<xf numFmtId="0" fontId="6" fillId="4" borderId="0" xfId="0" applyFont="1" applyFill="1" applyAlignment="1"><alignment horizontal="center" vertical="center"/></xf>` + // 16 subtitle
	`<xf numFmtId="164" fontId="3" fillId="8" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // 17 num good
	`<xf numFmtId="0" fontId="3" fillId="8" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // 18 text good
	`<xf numFmtId="164" fontId="3" fillId="9" borderId="1" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // 19 num cash
	`<xf numFmtId="0" fontId="3" fillId="9" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // 20 text cash
	`</cellXfs><cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`
