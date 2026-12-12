package main

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

/* ---------------- XLSX writer (stdlib only) ----------------
   1.25.0 template: title block (opt-in), dark header with wrap, frozen header (and first columns),
   filter, banded rows, totals bold, flagged rows coloured, negatives in red, auto column widths,
   A4 landscape fit-to-width with the header repeated on every page and "Page x of y". */

type Sheet struct {
	Name     string
	Header   []string
	Rows     [][]any
	Widths   []float64
	Valid    []DV   // drop-down lists (1.18.0)
	Req      []bool // required columns: header shown in orange
	Hidden   bool   // hidden sheet (lists for drop-downs)
	NoFilter bool
	// 1.25.0 – all optional
	Title      string   // big title above the table (not for upload templates)
	Sub        []string // lines under the title: client, GSTIN, period, prepared on …
	RowStyle   []string // per row: "" | "total" | "err" | "warn" | "sub" (section heading)
	FreezeCols int      // keep the first n columns in view
	Tab        string   // sheet tab colour, e.g. "C62828"
	Notes      []string // lines under the table
	Wrap       []bool   // wrap long text in these columns (columns that reach the widest width wrap anyway)
}

// DV: a drop-down on a column (rows 2 … 2000) from a list range, e.g. "Lists!$A$2:$A$40".
type DV struct {
	Col    int
	List   string
	Title  string
	Prompt string
}

func colName(i int) string {
	s := ""
	for i++; i > 0; i = (i - 1) / 26 {
		s = string(rune('A'+(i-1)%26)) + s
	}
	return s
}

func xmlEsc(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// xlTitled: give every sheet the same title block (for downloads that are read, not re-uploaded).
func xlTitled(sheets []Sheet, title string, sub ...string) []Sheet {
	for i := range sheets {
		if sheets[i].Hidden || len(sheets[i].Valid) > 0 {
			continue
		}
		if sheets[i].Title == "" {
			sheets[i].Title = title
			if sheets[i].Name != "" && len(sheets) > 1 && !strings.Contains(title, sheets[i].Name) {
				sheets[i].Title = title + " – " + sheets[i].Name
			}
		}
		if len(sheets[i].Sub) == 0 {
			sheets[i].Sub = sub
		}
	}
	return sheets
}

// xlFromTable: a report table (the same one the PDF uses) as a titled sheet; bold rows become total rows.
func xlFromTable(T *tableOut, name string) Sheet {
	sh := Sheet{Name: name, Title: T.Title, Header: T.Header, Rows: T.Rows, Widths: T.Widths}
	if T.Sub != "" {
		sh.Sub = []string{T.Sub}
	}
	if len(T.Bold) > 0 {
		sh.RowStyle = make([]string, len(T.Rows))
		for i := range T.Rows {
			if T.Bold[i] {
				sh.RowStyle[i] = "total"
			}
		}
	}
	return sh
}

// cell styles (index into cellXfs)
const (
	xgText = iota
	xgHead
	xgNum
	xgHeadReq
	xgTextB
	xgNumB
	xgInt
	xgIntB
	xgTotT
	xgTotN
	xgTotI
	xgTitle
	xgSub
	xgErrT
	xgErrN
	xgErrI
	xgWarnT
	xgWarnN
	xgWarnI
	xgSecT
	xgNote
	xgTextW
	xgTextBW
	xgErrTW
	xgWarnTW
)

const xlStyles = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><styleSheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">` +
	`<numFmts count="2"><numFmt numFmtId="164" formatCode="#,##0.00;[Red]-#,##0.00;&quot;-&quot;"/><numFmt numFmtId="165" formatCode="#,##0;[Red]-#,##0;&quot;-&quot;"/></numFmts>` +
	`<fonts count="6"><font><sz val="10"/><name val="Calibri"/><family val="2"/></font><font><b/><sz val="10"/><color rgb="FFFFFFFF"/><name val="Calibri"/><family val="2"/></font><font><b/><sz val="10"/><name val="Calibri"/><family val="2"/></font><font><b/><sz val="14"/><color rgb="FF0F3D31"/><name val="Calibri"/><family val="2"/></font><font><sz val="9"/><color rgb="FF5F6B66"/><name val="Calibri"/><family val="2"/></font><font><i/><sz val="9"/><color rgb="FF5F6B66"/><name val="Calibri"/><family val="2"/></font></fonts>` +
	`<fills count="9"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill>` +
	`<fill><patternFill patternType="solid"><fgColor rgb="FF145A43"/></patternFill></fill>` + // 2 header
	`<fill><patternFill patternType="solid"><fgColor rgb="FFC2410C"/></patternFill></fill>` + // 3 required header
	`<fill><patternFill patternType="solid"><fgColor rgb="FFF3F7F5"/></patternFill></fill>` + // 4 band
	`<fill><patternFill patternType="solid"><fgColor rgb="FFDCEDE4"/></patternFill></fill>` + // 5 total
	`<fill><patternFill patternType="solid"><fgColor rgb="FFFDE2E1"/></patternFill></fill>` + // 6 err
	`<fill><patternFill patternType="solid"><fgColor rgb="FFFFF2CC"/></patternFill></fill>` + // 7 warn
	`<fill><patternFill patternType="solid"><fgColor rgb="FFE8EEF4"/></patternFill></fill>` + // 8 section
	`</fills>` +
	`<borders count="4"><border/>` +
	`<border><left/><right/><top/><bottom style="thin"><color rgb="FFDCE3DF"/></bottom></border>` +
	`<border><left/><right/><top style="medium"><color rgb="FF145A43"/></top><bottom style="medium"><color rgb="FF145A43"/></bottom></border>` +
	`<border><left style="thin"><color rgb="FF0F3D31"/></left><right style="thin"><color rgb="FF0F3D31"/></right><top/><bottom style="thin"><color rgb="FF0F3D31"/></bottom></border>` +
	`</borders><cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs><cellXfs count="25">` +
	`<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1"><alignment vertical="top"/></xf>` + // text
	`<xf numFmtId="0" fontId="1" fillId="2" borderId="3" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment wrapText="1" vertical="center" horizontal="center"/></xf>` + // head
	`<xf numFmtId="164" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1"><alignment vertical="top"/></xf>` + // num
	`<xf numFmtId="0" fontId="1" fillId="3" borderId="3" xfId="0" applyFont="1" applyFill="1" applyBorder="1" applyAlignment="1"><alignment wrapText="1" vertical="center" horizontal="center"/></xf>` + // head req
	`<xf numFmtId="0" fontId="0" fillId="4" borderId="1" xfId="0" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` + // text band
	`<xf numFmtId="164" fontId="0" fillId="4" borderId="1" xfId="0" applyNumberFormat="1" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` + // num band
	`<xf numFmtId="165" fontId="0" fillId="0" borderId="1" xfId="0" applyNumberFormat="1" applyBorder="1"><alignment vertical="top"/></xf>` + // int
	`<xf numFmtId="165" fontId="0" fillId="4" borderId="1" xfId="0" applyNumberFormat="1" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` + // int band
	`<xf numFmtId="0" fontId="2" fillId="5" borderId="2" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // total text
	`<xf numFmtId="164" fontId="2" fillId="5" borderId="2" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // total num
	`<xf numFmtId="165" fontId="2" fillId="5" borderId="2" xfId="0" applyNumberFormat="1" applyFont="1" applyFill="1" applyBorder="1"/>` + // total int
	`<xf numFmtId="0" fontId="3" fillId="0" borderId="0" xfId="0" applyFont="1"/>` + // title
	`<xf numFmtId="0" fontId="4" fillId="0" borderId="0" xfId="0" applyFont="1"/>` + // sub
	`<xf numFmtId="0" fontId="0" fillId="6" borderId="1" xfId="0" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` + // err
	`<xf numFmtId="164" fontId="0" fillId="6" borderId="1" xfId="0" applyNumberFormat="1" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` +
	`<xf numFmtId="165" fontId="0" fillId="6" borderId="1" xfId="0" applyNumberFormat="1" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` +
	`<xf numFmtId="0" fontId="0" fillId="7" borderId="1" xfId="0" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` + // warn
	`<xf numFmtId="164" fontId="0" fillId="7" borderId="1" xfId="0" applyNumberFormat="1" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` +
	`<xf numFmtId="165" fontId="0" fillId="7" borderId="1" xfId="0" applyNumberFormat="1" applyFill="1" applyBorder="1"><alignment vertical="top"/></xf>` +
	`<xf numFmtId="0" fontId="2" fillId="8" borderId="1" xfId="0" applyFont="1" applyFill="1" applyBorder="1"/>` + // section heading
	`<xf numFmtId="0" fontId="5" fillId="0" borderId="0" xfId="0" applyFont="1" applyAlignment="1"><alignment wrapText="0"/></xf>` + // note
	`<xf numFmtId="0" fontId="0" fillId="0" borderId="1" xfId="0" applyBorder="1" applyAlignment="1"><alignment vertical="top" wrapText="1"/></xf>` +
	`<xf numFmtId="0" fontId="0" fillId="4" borderId="1" xfId="0" applyFill="1" applyBorder="1" applyAlignment="1"><alignment vertical="top" wrapText="1"/></xf>` +
	`<xf numFmtId="0" fontId="0" fillId="6" borderId="1" xfId="0" applyFill="1" applyBorder="1" applyAlignment="1"><alignment vertical="top" wrapText="1"/></xf>` +
	`<xf numFmtId="0" fontId="0" fillId="7" borderId="1" xfId="0" applyFill="1" applyBorder="1" applyAlignment="1"><alignment vertical="top" wrapText="1"/></xf>` +
	`</cellXfs><cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>`

var reTotalRow = regexp.MustCompile(`(?i)^\s*(grand\s+)?total\b|^\s*net\s+(total|payable)\b|^\s*closing\s+balance\b`)

func xlCellLen(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case float64:
		return len(strconv.FormatFloat(x, 'f', 2, 64)) + 3
	case int:
		return len(strconv.Itoa(x)) + 1
	default:
		s := fmt.Sprint(x)
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[:i]
		}
		return len([]rune(s))
	}
}

func writeXLSX(w io.Writer, sheets []Sheet) error {
	z := zip.NewWriter(w)
	add := func(name, body string) {
		f, _ := z.Create(name)
		f.Write([]byte(body))
	}
	var ct, wb, rels, names strings.Builder
	ct.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/><Override PartName="/xl/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.styles+xml"/>`)
	wb.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><bookViews><workbookView activeTab="0"/></bookViews><sheets>`)
	rels.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	used := map[string]bool{}
	for i, sh := range sheets {
		n := i + 1
		ct.WriteString(fmt.Sprintf(`<Override PartName="/xl/worksheets/sheet%d.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>`, n))
		name := strings.NewReplacer(":", " ", "/", "-", "\\", "-", "?", "", "*", "", "[", "(", "]", ")").Replace(sh.Name)
		if name == "" {
			name = fmt.Sprintf("Sheet%d", n)
		}
		if r := []rune(name); len(r) > 31 {
			name = string(r[:31])
		}
		for k := 2; used[strings.ToLower(name)]; k++ { // sheet names must be unique
			suf := fmt.Sprintf(" (%d)", k)
			r := []rune(name)
			if len(r)+len(suf) > 31 {
				r = r[:31-len(suf)]
			}
			name = string(r) + suf
		}
		used[strings.ToLower(name)] = true
		hid := ""
		if sh.Hidden {
			hid = ` state="hidden"`
		}
		wb.WriteString(fmt.Sprintf(`<sheet name="%s" sheetId="%d"%s r:id="rId%d"/>`, xmlEsc(name), n, hid, n))
		rels.WriteString(fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet%d.xml"/>`, n, n))
		ncol := len(sh.Header)
		for _, r := range sh.Rows {
			if len(r) > ncol {
				ncol = len(r)
			}
		}
		// title block
		top := 0
		if sh.Title != "" {
			top = 1 + len(sh.Sub) + 1 // title, sub lines, one empty row
		}
		hr := top + 1 // header row number
		// widths
		widths := make([]float64, ncol)
		wrapCol := make([]bool, ncol)
		for c := 0; c < ncol; c++ {
			if c < len(sh.Widths) && sh.Widths[c] > 0 {
				widths[c] = sh.Widths[c]
				continue
			}
			m := 6
			if c < len(sh.Header) {
				for _, part := range strings.Fields(sh.Header[c]) { // the header wraps: its longest word counts
					if l := len([]rune(part)); l > m {
						m = l
					}
				}
				if l := len([]rune(sh.Header[c])); l <= 16 && l > m {
					m = l
				}
			}
			for k, r := range sh.Rows {
				if k > 800 {
					break
				}
				if c < len(r) {
					if l := xlCellLen(r[c]); l > m && !(k < len(sh.RowStyle) && sh.RowStyle[k] == "sub") {
						m = l
					}
				}
			}
			wd := float64(m)*1.05 + 2
			if wd > 55 {
				wd = 55
				wrapCol[c] = true
			}
			widths[c] = wd
		}
		for c := range sh.Wrap {
			if c < ncol && sh.Wrap[c] {
				wrapCol[c] = true
			}
		}
		var s strings.Builder
		s.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">`)
		s.WriteString(`<sheetPr>`)
		if sh.Tab != "" {
			s.WriteString(`<tabColor rgb="FF` + strings.TrimPrefix(sh.Tab, "#") + `"/>`)
		}
		s.WriteString(`<pageSetUpPr fitToPage="1"/></sheetPr>`)
		fc := sh.FreezeCols
		if fc >= ncol {
			fc = 0
		}
		switch {
		case fc > 0:
			s.WriteString(fmt.Sprintf(`<sheetViews><sheetView workbookViewId="0"%s><pane xSplit="%d" ySplit="%d" topLeftCell="%s%d" activePane="bottomRight" state="frozen"/><selection pane="bottomRight"/></sheetView></sheetViews>`, map[bool]string{true: ` tabSelected="1"`, false: ""}[i == 0], fc, hr, colName(fc), hr+1))
		default:
			s.WriteString(fmt.Sprintf(`<sheetViews><sheetView workbookViewId="0"%s><pane ySplit="%d" topLeftCell="A%d" activePane="bottomLeft" state="frozen"/><selection pane="bottomLeft"/></sheetView></sheetViews>`, map[bool]string{true: ` tabSelected="1"`, false: ""}[i == 0], hr, hr+1))
		}
		s.WriteString(`<sheetFormatPr defaultRowHeight="15"/>`)
		if ncol > 0 {
			s.WriteString(`<cols>`)
			for c := 0; c < ncol; c++ {
				s.WriteString(fmt.Sprintf(`<col min="%d" max="%d" width="%.1f" customWidth="1"/>`, c+1, c+1, widths[c]))
			}
			s.WriteString(`</cols>`)
		}
		s.WriteString(`<sheetData>`)
		var merges []string
		textRow := func(r int, text string, st int, ht string) {
			s.WriteString(fmt.Sprintf(`<row r="%d"%s><c r="A%d" t="inlineStr" s="%d"><is><t xml:space="preserve">%s</t></is></c></row>`, r, ht, r, st, xmlEsc(text)))
		}
		if sh.Title != "" {
			textRow(1, sh.Title, xgTitle, ` ht="22" customHeight="1"`)
			for k, l := range sh.Sub {
				textRow(2+k, l, xgSub, "")
			}
		}
		writeRow := func(r int, cells []any, kind string, band bool) {
			ht := ""
			if kind == "head" {
				ht = ` ht="30" customHeight="1"`
			}
			s.WriteString(fmt.Sprintf(`<row r="%d"%s>`, r, ht))
			n := len(cells)
			if kind != "head" && kind != "sub" && n < ncol && (kind == "total" || kind == "err" || kind == "warn" || band) {
				n = ncol // colour the whole row
			}
			for c := 0; c < n; c++ {
				var v any
				if c < len(cells) {
					v = cells[c]
				}
				ref := fmt.Sprintf("%s%d", colName(c), r)
				t, num, it := xgText, xgNum, xgInt
				switch kind {
				case "head":
					t = xgHead
					if c < len(sh.Req) && sh.Req[c] {
						t = xgHeadReq
					}
				case "total":
					t, num, it = xgTotT, xgTotN, xgTotI
				case "err":
					t, num, it = xgErrT, xgErrN, xgErrI
				case "warn":
					t, num, it = xgWarnT, xgWarnN, xgWarnI
				case "sub":
					t = xgSecT
				default:
					if band {
						t, num, it = xgTextB, xgNumB, xgIntB
					}
				}
				switch x := v.(type) {
				case nil:
					if kind == "head" || kind == "sub" && c > 0 || kind == "total" || kind == "err" || kind == "warn" || band {
						s.WriteString(fmt.Sprintf(`<c r="%s" s="%d"/>`, ref, t))
					}
				case float64:
					s.WriteString(fmt.Sprintf(`<c r="%s" s="%d"><v>%s</v></c>`, ref, num, strconv.FormatFloat(x, 'f', -1, 64)))
				case int:
					s.WriteString(fmt.Sprintf(`<c r="%s" s="%d"><v>%d</v></c>`, ref, it, x))
				case int64:
					s.WriteString(fmt.Sprintf(`<c r="%s" s="%d"><v>%d</v></c>`, ref, it, x))
				default:
					str := fmt.Sprint(x)
					if c < len(wrapCol) && wrapCol[c] && kind != "head" && kind != "sub" && kind != "total" {
						t = map[int]int{xgText: xgTextW, xgTextB: xgTextBW, xgErrT: xgErrTW, xgWarnT: xgWarnTW}[t]
						if t == 0 {
							t = xgTextW
						}
					}
					s.WriteString(fmt.Sprintf(`<c r="%s" t="inlineStr" s="%d"><is><t xml:space="preserve">%s</t></is></c>`, ref, t, xmlEsc(str)))
				}
			}
			s.WriteString(`</row>`)
		}
		if len(sh.Header) > 0 {
			hdr := make([]any, len(sh.Header))
			for i, h := range sh.Header {
				hdr[i] = h
			}
			writeRow(hr, hdr, "head", false)
		}
		band := false
		last := hr
		for k, row := range sh.Rows {
			kind := ""
			if k < len(sh.RowStyle) {
				kind = sh.RowStyle[k]
			}
			if kind == "" {
				for c := 0; c < len(row) && c < 4; c++ { // "Total …" in one of the first columns
					if s0, ok := row[c].(string); ok && strings.TrimSpace(s0) != "" {
						if reTotalRow.MatchString(s0) {
							kind = "total"
						}
						if c > 0 || !reTotalRow.MatchString(s0) {
							break
						}
					}
				}
			}
			if kind == "sub" {
				band = false
				if len(row) > 0 && ncol > 1 {
					merges = append(merges, fmt.Sprintf("A%d:%s%d", hr+1+k, colName(ncol-1), hr+1+k))
				}
			}
			writeRow(hr+1+k, row, kind, kind == "" && band && sh.Title != "")
			if kind == "" {
				band = !band
			}
			last = hr + 1 + k
		}
		for k, nt := range sh.Notes {
			textRow(last+2+k, nt, xgNote, "")
		}
		s.WriteString(`</sheetData>`)
		if len(sh.Header) > 0 && !sh.NoFilter && len(sh.Rows) > 0 {
			s.WriteString(fmt.Sprintf(`<autoFilter ref="A%d:%s%d"/>`, hr, colName(len(sh.Header)-1), last))
			names.WriteString(fmt.Sprintf(`<definedName name="_xlnm._FilterDatabase" localSheetId="%d" hidden="1">'%s'!$A$%d:$%s$%d</definedName>`, i, xmlEsc(strings.ReplaceAll(name, "'", "''")), hr, colName(len(sh.Header)-1), last))
		}
		if len(merges) > 0 {
			s.WriteString(fmt.Sprintf(`<mergeCells count="%d">`, len(merges)))
			for _, m := range merges {
				s.WriteString(`<mergeCell ref="` + m + `"/>`)
			}
			s.WriteString(`</mergeCells>`)
		}
		if len(sh.Valid) > 0 {
			s.WriteString(fmt.Sprintf(`<dataValidations count="%d">`, len(sh.Valid)))
			for _, d := range sh.Valid {
				col := colName(d.Col)
				pr := ""
				if d.Prompt != "" {
					pr = fmt.Sprintf(` showInputMessage="1" promptTitle="%s" prompt="%s"`, xmlEsc(d.Title), xmlEsc(d.Prompt))
				}
				s.WriteString(fmt.Sprintf(`<dataValidation type="list" allowBlank="1" showErrorMessage="1" errorStyle="warning" errorTitle="Not in the list" error="Choose from the list (you can still keep your own value)."%s sqref="%s2:%s2000"><formula1>%s</formula1></dataValidation>`, pr, col, col, xmlEsc(d.List)))
			}
			s.WriteString(`</dataValidations>`)
		}
		orient := "landscape"
		if ncol <= 4 {
			orient = "portrait"
		}
		s.WriteString(`<pageMargins left="0.4" right="0.4" top="0.5" bottom="0.6" header="0.25" footer="0.3"/>`)
		s.WriteString(`<pageSetup paperSize="9" orientation="` + orient + `" fitToWidth="1" fitToHeight="0"/>`)
		s.WriteString(`<headerFooter><oddFooter>&amp;L&amp;8&amp;A&amp;R&amp;8Page &amp;P of &amp;N</oddFooter></headerFooter>`)
		s.WriteString(`</worksheet>`)
		if len(sh.Header) > 0 && !sh.Hidden {
			names.WriteString(fmt.Sprintf(`<definedName name="_xlnm.Print_Titles" localSheetId="%d">'%s'!$%d:$%d</definedName>`, i, xmlEsc(strings.ReplaceAll(name, "'", "''")), hr, hr))
		}
		add(fmt.Sprintf("xl/worksheets/sheet%d.xml", n), s.String())
	}
	ct.WriteString(`</Types>`)
	wb.WriteString(`</sheets>`)
	if names.Len() > 0 {
		wb.WriteString(`<definedNames>` + names.String() + `</definedNames>`)
	}
	wb.WriteString(`</workbook>`)
	rels.WriteString(fmt.Sprintf(`<Relationship Id="rId%d" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/></Relationships>`, len(sheets)+1))
	add("[Content_Types].xml", ct.String())
	add("_rels/.rels", `<?xml version="1.0" encoding="UTF-8" standalone="yes"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="xl/workbook.xml"/></Relationships>`)
	add("xl/workbook.xml", wb.String())
	add("xl/_rels/workbook.xml.rels", rels.String())
	add("xl/styles.xml", xlStyles)
	return z.Close()
}

/* ---------------- XLSX / CSV reader for uploads ---------------- */

func readTable(data []byte) ([][]string, error) {
	if len(data) > 2 && data[0] == 'P' && data[1] == 'K' {
		return readXLSX(data)
	}
	return readCSV(data)
}

func readCSV(data []byte) ([][]string, error) {
	s := strings.TrimPrefix(string(data), "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var rows [][]string
	var row []string
	var cell strings.Builder
	inQ := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inQ && ch == '"' && i+1 < len(s) && s[i+1] == '"':
			cell.WriteByte('"')
			i++
		case ch == '"':
			inQ = !inQ
		case !inQ && ch == ',':
			row = append(row, strings.TrimSpace(cell.String()))
			cell.Reset()
		case !inQ && (ch == '\n' || ch == '\r'):
			row = append(row, strings.TrimSpace(cell.String()))
			cell.Reset()
			rows = append(rows, row)
			row = nil
		default:
			cell.WriteByte(ch)
		}
	}
	if cell.Len() > 0 || len(row) > 0 {
		row = append(row, strings.TrimSpace(cell.String()))
		rows = append(rows, row)
	}
	return rows, nil
}

func readXLSX(data []byte) ([][]string, error) { return readXLSXSheet(data, "") }

// readXLSXSheet reads the named sheet (or the first sheet when name is "").
func readXLSXSheet(data []byte, sheetName string) ([][]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("not a valid Excel file")
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	read := func(name string) []byte {
		f := files[name]
		if f == nil {
			return nil
		}
		rc, err := f.Open()
		if err != nil {
			return nil
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return b
	}
	var shared []string
	if b := read("xl/sharedStrings.xml"); b != nil {
		var sst struct {
			SI []struct {
				T string `xml:"t"`
				R []struct {
					T string `xml:"t"`
				} `xml:"r"`
			} `xml:"si"`
		}
		xml.Unmarshal(b, &sst)
		for _, si := range sst.SI {
			t := si.T
			for _, r := range si.R {
				t += r.T
			}
			shared = append(shared, t)
		}
	}
	var sheet []byte
	if sheetName != "" {
		var wb struct {
			Sheets []struct {
				Name string `xml:"name,attr"`
				RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
			} `xml:"sheets>sheet"`
		}
		var rels struct {
			Rel []struct {
				ID     string `xml:"Id,attr"`
				Target string `xml:"Target,attr"`
			} `xml:"Relationship"`
		}
		xml.Unmarshal(read("xl/workbook.xml"), &wb)
		xml.Unmarshal(read("xl/_rels/workbook.xml.rels"), &rels)
		for _, sh := range wb.Sheets {
			if strings.EqualFold(sh.Name, sheetName) {
				for _, rl := range rels.Rel {
					if rl.ID == sh.RID {
						sheet = read("xl/" + strings.TrimPrefix(rl.Target, "/xl/"))
					}
				}
			}
		}
		if sheet == nil {
			return nil, fmt.Errorf("the Excel file has no sheet named %q", sheetName)
		}
	}
	if sheet == nil {
		sheet = read("xl/worksheets/sheet1.xml")
	}
	if sheet == nil {
		for n := range files {
			if strings.HasPrefix(n, "xl/worksheets/sheet") {
				sheet = read(n)
				break
			}
		}
	}
	if sheet == nil {
		return nil, fmt.Errorf("the Excel file has no sheet")
	}
	var ws struct {
		Rows []struct {
			C []struct {
				R  string `xml:"r,attr"`
				T  string `xml:"t,attr"`
				V  string `xml:"v"`
				IS struct {
					T string `xml:"t"`
				} `xml:"is"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	if err := xml.Unmarshal(sheet, &ws); err != nil {
		return nil, fmt.Errorf("could not read the Excel sheet")
	}
	var out [][]string
	for _, r := range ws.Rows {
		var row []string
		for _, c := range r.C {
			col := 0
			for _, ch := range c.R {
				if ch >= 'A' && ch <= 'Z' {
					col = col*26 + int(ch-'A'+1)
				} else {
					break
				}
			}
			col--
			for len(row) < col {
				row = append(row, "")
			}
			v := c.V
			switch c.T {
			case "s":
				if i, err := strconv.Atoi(c.V); err == nil && i < len(shared) {
					v = shared[i]
				}
			case "inlineStr":
				v = c.IS.T
			default:
				// numeric: drop ".0" artefacts such as 620001.0
				if f, err := strconv.ParseFloat(v, 64); err == nil && f == float64(int64(f)) && !strings.Contains(v, "E") {
					v = strconv.FormatInt(int64(f), 10)
				}
			}
			row = append(row, strings.TrimSpace(v))
		}
		out = append(out, row)
	}
	return out, nil
}
