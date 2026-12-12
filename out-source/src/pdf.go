package main

// Minimal PDF writer (A4, Helvetica / Helvetica-Bold, text, filled boxes and lines) – enough
// for reports such as the GST abstract, without any outside library.

import (
	"bytes"
	"fmt"
	"strings"
)

type pdfDoc struct {
	pages []*bytes.Buffer
	cur   *bytes.Buffer
	land  bool // A4 landscape
}

func newPDF() *pdfDoc { return &pdfDoc{} }

func (p *pdfDoc) page() {
	p.cur = &bytes.Buffer{}
	p.pages = append(p.pages, p.cur)
}

// Helvetica glyph widths (1/1000 em) for the characters we right-align; others ~ 556.
func pdfWidth(s string, size float64, bold bool) float64 {
	w := 0.0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			w += 556
		case r == ',' || r == '.' || r == ' ':
			w += 278
		case r == '-':
			w += 333
		case r >= 'A' && r <= 'Z':
			w += 667
		case r == 'i' || r == 'l' || r == 'I' || r == 'j' || r == 't' || r == 'f':
			w += 278
		default:
			w += 556
		}
	}
	if bold {
		w *= 1.05
	}
	return w * size / 1000
}

func pdfEsc(s string) string {
	s = strings.NewReplacer("₹", "Rs ", "–", "-", "—", "-", "›", ">", "…", "...", "·", "-", "’", "'", "“", "\"", "”", "\"").Replace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '(' || r == ')' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 128:
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

// text: align "l" left at x, "r" right edge at x, "c" centred on x.
func (p *pdfDoc) text(x, y float64, s string, size float64, bold bool, align string) {
	p.textRGB(x, y, s, size, bold, align, 0, 0, 0)
}

func (p *pdfDoc) textRGB(x, y float64, s string, size float64, bold bool, align string, cr, cg, cb float64) {
	s = pdfEsc(s)
	switch align {
	case "r":
		x -= pdfWidth(s, size, bold)
	case "c":
		x -= pdfWidth(s, size, bold) / 2
	}
	f := "F1"
	if bold {
		f = "F2"
	}
	fmt.Fprintf(p.cur, "BT /%s %.1f Tf %.3f %.3f %.3f rg %.2f %.2f Td (%s) Tj ET\n", f, size, cr, cg, cb, x, y, s)
}

func (p *pdfDoc) rect(x, y, w, h, r, g, b float64) {
	fmt.Fprintf(p.cur, "%.3f %.3f %.3f rg %.2f %.2f %.2f %.2f re f\n", r, g, b, x, y, w, h)
}

func (p *pdfDoc) line(x1, y1, x2, y2, grey float64) {
	fmt.Fprintf(p.cur, "%.3f G 0.4 w %.2f %.2f m %.2f %.2f l S\n", grey, x1, y1, x2, y2)
}

func (p *pdfDoc) bytes() []byte {
	var out bytes.Buffer
	var offs []int
	obj := func(body string) {
		offs = append(offs, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", len(offs), body)
	}
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	n := len(p.pages)
	// 1 catalog, 2 pages, 3 F1, 4 F2, then page/content pairs
	kids := make([]string, n)
	for i := range p.pages {
		kids[i] = fmt.Sprintf("%d 0 R", 5+2*i)
	}
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	obj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), n))
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	for i, pg := range p.pages {
		box := "0 0 595 842"
		if p.land {
			box = "0 0 842 595"
		}
		obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [%s] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>", box, 6+2*i))
		obj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", pg.Len(), pg.String()))
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offs)+1)
	for _, o := range offs {
		fmt.Fprintf(&out, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offs)+1, xref)
	return out.Bytes()
}
