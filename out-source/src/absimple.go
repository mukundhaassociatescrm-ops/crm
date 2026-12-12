package main

// Simpler GST abstract PDFs (1.26.0) – chosen when downloading:
//   table – short header, one table (sales tax, RCM, ITC, pay in cash, ITC carried forward) and a "pay by" box
//   card  – the amount to pay first, a few plain lines, the head-wise split small below
//   trim  – the usual sections A–D, without empty rows and with a 2-line header
// The detailed layout (gstAbsPDF) stays the default.

import (
	"math"
	"strings"
	"time"
)

// absTheme: colours of the abstract PDFs – dark (default), light, plain (black & white, no fills).
type rgb [3]float64

type absTheme struct {
	Name                       string
	Bar, BarText               rgb // title bar
	Head, HeadText             rgb // table heading rows
	Pay, Tot, Sec              rgb // pay-in-cash row, total rows, section rows (detailed layout)
	Box, BoxText, BoxAmt, BoxS rgb // PAY BY box
	Fill                       bool
}

var absThemes = map[string]absTheme{
	"dark": {Name: "dark", Bar: rgb{0.06, 0.24, 0.2}, BarText: rgb{1, 1, 1}, Head: rgb{0.08, 0.35, 0.26}, HeadText: rgb{1, 1, 1},
		Pay: rgb{1, 0.93, 0.55}, Tot: rgb{0.88, 0.94, 0.9}, Sec: rgb{0.86, 0.93, 0.88}, Box: rgb{0.06, 0.24, 0.2}, BoxText: rgb{1, 1, 1}, BoxAmt: rgb{1, 0.88, 0.45}, BoxS: rgb{0.85, 0.95, 0.9}, Fill: true},
	"light": {Name: "light", Bar: rgb{0.91, 0.96, 0.93}, BarText: rgb{0.05, 0.3, 0.22}, Head: rgb{0.94, 0.97, 0.95}, HeadText: rgb{0.1, 0.25, 0.2},
		Pay: rgb{1, 0.97, 0.85}, Tot: rgb{0.96, 0.98, 0.97}, Sec: rgb{0.94, 0.97, 0.95}, Box: rgb{0.95, 0.98, 0.96}, BoxText: rgb{0.1, 0.25, 0.2}, BoxAmt: rgb{0.05, 0.36, 0.25}, BoxS: rgb{0.3, 0.38, 0.35}, Fill: true},
	"plain": {Name: "plain", BarText: rgb{0, 0, 0}, HeadText: rgb{0, 0, 0}, BoxText: rgb{0, 0, 0}, BoxAmt: rgb{0, 0, 0}, BoxS: rgb{0.2, 0.2, 0.2}},
}

func absThemeOf(k string) absTheme {
	if t, ok := absThemes[k]; ok {
		return t
	}
	return absThemes["dark"]
}

// fillOr: a filled band, or in plain mode thin rules above and below it.
func (p *pdfDoc) band(t absTheme, x, y, w, h float64, c rgb, strong bool) {
	if t.Fill {
		p.rect(x, y, w, h, c[0], c[1], c[2])
		return
	}
	g := 0.75
	if strong {
		g = 0.2
	}
	p.line(x, y+h, x+w, y+h, g)
	p.line(x, y, x+w, y, g)
}

func absPayBy(due gstDue) string {
	d := firstNonEmpty(due.G3, due.PMT06, due.CMP08)
	if t, err := time.Parse("2006-01-02", d); err == nil {
		return t.Format("02-01-2006")
	}
	return d
}

func absZ(v float64) string {
	if math.Abs(v) < 0.5 {
		return "-"
	}
	return inrFmt(v)
}

func absSimplePDF(lay string, th absTheme, c *Client, wk *GstWork, x *absResult, month string, due gstDue, full bool, by string) []byte {
	mt, _ := time.Parse("2006-01", month)
	var liab, rcm tax4
	for h := 0; h < 4; h++ {
		liab[h] = x.NetOut[h] + x.RCM.Tax[h]
		rcm[h] = x.RCM.Tax[h]
	}
	pay := x.CashPayable
	if full {
		pay = x.Deposit // after the cash ledger balance
	}
	cess := false
	for _, t := range []tax4{x.NetOut, rcm, x.ITCTotal, pay, x.ClosingITC} {
		if math.Abs(t[3]) >= 0.5 {
			cess = true
		}
	}
	payBy := absPayBy(due)
	challan := "challan PMT-06"
	if c.Composition {
		challan = "CMP-08"
	}
	var exempt float64
	for _, rw := range x.Rows {
		if rw.Key == "ex" {
			exempt = rw.Value
		}
	}
	filed := ""
	if wk.Gstr1Filed != "" {
		filed = "GSTR-1 filed " + ddmmyyyyOrEmpty(wk.Gstr1Filed)
	}
	if wk.Gstr3bFiled != "" {
		filed += optS(filed, " · ") + "GSTR-3B filed " + ddmmyyyyOrEmpty(wk.Gstr3bFiled)
	}
	p := newPDF()
	p.page()
	// header: 2 lines
	p.band(th, 36, 796, 523, 24, th.Bar, true)
	p.textRGB(46, 804, strings.ToUpper(mt.Format("January 2006"))+" GST - "+clip(c.Name, 60), 12.5, true, "l", th.BarText[0], th.BarText[1], th.BarText[2])
	p.text(40, 780, strings.Join(nonEmpty(c.GSTIN, filed), "   ·   "), 8.5, false, "l")
	y := 760.0

	// head-wise table: label + IGST CGST SGST [Cess] Total
	edges := []float64{330, 390, 450, 510, 559}
	heads := []string{"IGST", "CGST", "SGST", "Total"}
	if cess {
		edges = []float64{300, 352, 404, 456, 508, 559}
		heads = []string{"IGST", "CGST", "SGST", "Cess", "Total"}
	}
	row := func(label string, t tax4, kind string, size float64) {
		switch kind {
		case "pay":
			p.band(th, 36, y-5, 523, size+8, th.Pay, true)
		case "tot":
			if th.Fill {
				p.rect(36, y-5, 523, size+8, th.Tot[0], th.Tot[1], th.Tot[2])
			}
		}
		bold := kind != ""
		p.text(42, y, label, size, bold, "l")
		vals := []float64{t[0], t[1], t[2]}
		if cess {
			vals = append(vals, t[3])
		}
		vals = append(vals, t.sum())
		for k, v := range vals {
			p.text(edges[k+1], y, absZ(v), size, bold || k == len(vals)-1, "r")
		}
		p.line(36, y-5.5, 559, y-5.5, 0.85)
		y -= size + 9
	}
	headRow := func(title string, size float64) {
		p.band(th, 36, y-5, 523, size+9, th.Head, true)
		ht := th.HeadText
		p.textRGB(42, y, title, size, true, "l", ht[0], ht[1], ht[2])
		for k, h := range heads {
			p.textRGB(edges[k+1], y, h, size, true, "r", ht[0], ht[1], ht[2])
		}
		y -= size + 11
	}
	payBox := func(top float64) {
		h := 52.0
		if th.Fill {
			p.rect(36, top-h, 523, h, th.Box[0], th.Box[1], th.Box[2])
		}
		if th.Name != "dark" { // a frame round the box
			g := map[bool]float64{true: 0.1, false: 0.55}[th.Name == "plain"]
			p.line(36, top, 559, top, g)
			p.line(36, top-h, 559, top-h, g)
			p.line(36, top, 36, top-h, g)
			p.line(559, top, 559, top-h, g)
		}
		bt, ba, bs := th.BoxText, th.BoxAmt, th.BoxS
		amt := pay.sum()
		if amt < 0.5 {
			p.textRGB(297.5, top-24, "NO GST TO PAY IN CASH THIS MONTH", 15, true, "c", bt[0], bt[1], bt[2])
			p.textRGB(297.5, top-40, "Input tax credit covers the tax. Credit left for next month: Rs "+absZ(x.ClosingITC.sum()), 9, false, "c", bs[0], bs[1], bs[2])
		} else {
			p.textRGB(297.5, top-24, "PAY  Rs "+inrFmt(amt)+optS(payBy, "  BY  "), 16, true, "c", ba[0], ba[1], ba[2])
			p.textRGB(297.5, top-40, "Deposit through "+challan+" on the GST portal"+map[bool]string{true: " before filing GSTR-3B", false: ""}[due.G3 != "" && !c.Composition], 9, false, "c", bs[0], bs[1], bs[2])
		}
	}
	why := func() { // why the totals don't simply net off
		if pay.sum() < 0.5 || x.ClosingITC.sum() < 0.5 {
			return
		}
		msg := "Credit of one tax head can pay only some heads (CGST credit cannot pay SGST, and the reverse), so the totals do not net off exactly."
		if rcm.sum() >= 0.5 && math.Abs(pay.sum()-rcm.sum()) < 1 {
			msg = "Tax on reverse-charge purchases must be paid in cash - input tax credit cannot be used for it."
		}
		p.text(40, y, "Note: "+msg, 8, false, "l")
		y -= 14
	}
	info := func() {
		parts := []string{"Sales value Rs " + absZ(x.NetValue)}
		if exempt >= 0.5 {
			parts = append(parts, "of which exempt / nil Rs "+absZ(exempt))
		}
		if x.PurBook.Value >= 0.5 {
			parts = append(parts, "Purchases Rs "+absZ(x.PurBook.Value))
		}
		p.text(40, y, strings.Join(parts, "   ·   "), 8.5, false, "l")
		y -= 16
	}

	switch lay {
	case "table":
		y -= 4
		headRow("GST FOR THE MONTH", 9.5)
		row("Tax on sales (after credit notes)", x.NetOut, "", 9.5)
		if rcm.sum() != 0 {
			row("Tax on reverse-charge purchases", rcm, "", 9.5)
		}
		row("Less: input tax credit"+map[bool]string{true: " (GSTR-2B)", false: " (purchases)"}[wk.ITCOverride], x.ITCTotal, "", 9.5)
		row("Pay in cash", pay, "pay", 10.5)
		row("Input tax credit carried forward", x.ClosingITC, "tot", 9.5)
		y -= 14
		payBox(y)
		y -= 70
		info()
		why()
	case "card":
		payBox(y)
		y -= 78
		line := func(label string, v float64, bold bool, rule bool) {
			if rule {
				p.line(120, y+12, 475, y+12, 0.4)
			}
			p.text(130, y, label, 11, bold, "l")
			p.text(465, y, "Rs "+absZ(v), 11, bold, "r")
			y -= 21
		}
		line("GST on your sales", x.NetOut.sum(), false, false)
		if rcm.sum() != 0 {
			line("+ GST on reverse-charge purchases", rcm.sum(), false, false)
		}
		line("- GST credit on your purchases", x.ITCTotal.sum(), false, false)
		line("= GST to pay in cash", pay.sum(), true, true)
		line("Credit left for next month", x.ClosingITC.sum(), false, false)
		y -= 10
		info()
		why()
		y -= 8
		p.text(40, y, "Head-wise split", 8.5, true, "l")
		y -= 14
		headRow("", 8)
		row("Tax on sales", x.NetOut, "", 8)
		if rcm.sum() != 0 {
			row("Reverse charge", rcm, "", 8)
		}
		row("Input tax credit", x.ITCTotal, "", 8)
		row("Pay in cash", pay, "pay", 8)
		row("Credit carried forward", x.ClosingITC, "", 8)
	case "trim":
		y -= 2
		sec := func(t string) { y -= 4; headRow(t, 8.5) }
		sec("A. OUTPUT TAX (SALES)")
		for _, rw := range x.Rows {
			t := rw.Tax
			if rw.Key == "cn" || rw.Key == "atadj" {
				t = tax4{-t[0], -t[1], -t[2], -t[3]}
			}
			if math.Abs(t.sum()) < 0.5 && math.Abs(rw.Value) < 0.5 {
				continue
			}
			row(rw.Label, t, "", 8.5)
		}
		if rcm.sum() != 0 {
			row("Reverse charge on purchases", rcm, "", 8.5)
		}
		row("Total tax liability", liab, "tot", 8.5)
		sec("B. INPUT TAX CREDIT")
		if wk.OpenITC.sum() != 0 {
			row("Opening credit ledger balance", wk.OpenITC, "", 8.5)
		}
		row(map[bool]string{true: "ITC of the month (GSTR-2B)", false: "ITC of the month (purchases)"}[wk.ITCOverride], x.ITCMonth, "", 8.5)
		if wk.Reversal.sum() != 0 {
			row("Less: ITC reversed", wk.Reversal, "", 8.5)
		}
		row("Total ITC available", x.ITCTotal, "tot", 8.5)
		sec("C. RESULT")
		row("Pay in cash", pay, "pay", 9.5)
		row("ITC carried forward", x.ClosingITC, "tot", 8.5)
		y -= 14
		payBox(y)
		y -= 70
		info()
		why()
	}
	p.text(40, 36, "Generated "+time.Now().In(istZone()).Format("02-01-2006 15:04")+" by "+by+" - Mukundha Billing", 7, false, "l")
	return p.bytes()
}
