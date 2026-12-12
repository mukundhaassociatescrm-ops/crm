package main

// Ledger downloads (1.18.0): one table model for Excel and PDF, so both look the same.
// The PDF is drawn page by page (A4, column header repeated on every page, page numbers),
// so the printout never has blank pages.

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

type tableOut struct {
	Title, Sub string
	Header     []string
	Widths     []float64 // relative widths
	Num        []bool    // right-aligned number columns
	Rows       [][]any
	Bold       map[int]bool // row index → bold (totals, opening)
	Landscape  bool
}

func drcr(b float64) (float64, string) {
	if b < 0 {
		return -b, "Cr"
	}
	return b, "Dr"
}

// partyBalancesLedger: closing balance of every party of the client (all-party list).
func (a *App) partyBalancesLedger(c *Client, to string) *ledgerOut {
	L := &ledgerOut{Kind: "partybal", Title: "Party balances", To: to}
	type pb struct {
		p   *Party
		bal float64
	}
	var list []pb
	for _, p := range a.st.Parties {
		if p.ClientID == c.ID {
			list = append(list, pb{p, a.st.partyBalance(c.ID, p.ID, to)})
		}
	}
	sort.Slice(list, func(i, j int) bool { return math.Abs(list[i].bal) > math.Abs(list[j].bal) })
	for _, x := range list {
		L.Summary = append(L.Summary, map[string]any{"name": x.p.Name, "gstin": x.p.GSTIN, "kind": x.p.Kind, "city": x.p.Addr.City, "bal": x.bal})
		if x.bal > 0 {
			L.TotDr += x.bal
		} else {
			L.TotCr -= x.bal
		}
	}
	L.TotDr, L.TotCr = r2(L.TotDr), r2(L.TotCr)
	return L
}

func ledgerTable(c *Client, L *ledgerOut) *tableOut {
	T := &tableOut{Title: c.Name + " – " + L.Title, Bold: map[int]bool{}}
	if L.From != "" || L.To != "" {
		T.Sub = "Period " + ddmmyyyy(L.From, "-") + " to " + ddmmyyyy(L.To, "-")
	}
	if L.Kind == "partybal" {
		T.Sub = "Balances as on " + ddmmyyyy(L.To, "-")
	}
	if L.Sub != "" {
		T.Sub = L.Sub + " · " + T.Sub
	}
	bold := func() { T.Bold[len(T.Rows)-1] = true }
	switch {
	case L.Kind == "partybal":
		T.Header = []string{"Party", "GSTIN", "Type", "City", "Balance", "Dr/Cr"}
		T.Widths = []float64{34, 18, 11, 14, 14, 6}
		T.Num = []bool{false, false, false, false, true, false}
		for _, m := range L.Summary {
			b, d := drcr(m["bal"].(float64))
			T.Rows = append(T.Rows, []any{m["name"], m["gstin"], m["kind"], m["city"], b, d})
		}
		T.Rows = append(T.Rows, []any{"Total receivable (Dr)", "", "", "", L.TotDr, "Dr"}, []any{"Total payable (Cr)", "", "", "", L.TotCr, "Cr"})
		T.Bold[len(T.Rows)-1], T.Bold[len(T.Rows)-2] = true, true
	case L.Kind == "item" && L.Summary != nil:
		T.Header = []string{"Item", "HSN", "Unit", "Opening", "In", "Out", "Closing", "Sales value"}
		T.Widths = []float64{32, 11, 7, 11, 11, 11, 11, 14}
		T.Num = []bool{false, false, false, true, true, true, true, true}
		for _, m := range L.Summary {
			T.Rows = append(T.Rows, []any{m["name"], m["hsn"], m["unit"], m["opening"], m["in"], m["out"], m["closing"], m["salesValue"]})
		}
	case L.Kind == "item":
		T.Header = []string{"Date", "Voucher", "No", "Party", "Rate", "In", "Out", "Balance"}
		T.Widths = []float64{11, 15, 14, 30, 10, 10, 10, 11}
		T.Num = []bool{false, false, false, false, true, true, true, true}
		T.Rows = append(T.Rows, []any{"", "Opening", "", "", nil, nil, nil, L.Opening})
		bold()
		for _, x := range L.Rows {
			T.Rows = append(T.Rows, []any{ddmmyyyy(x.Date, "-"), x.Particular, x.No, x.Party, x.Rate, x.Dr, x.Cr, x.Bal})
		}
		T.Rows = append(T.Rows, []any{"", "Total / closing", "", "", nil, L.TotDr, L.TotCr, L.Closing})
		bold()
	case L.Kind == "day":
		T.Header = []string{"Date", "Voucher", "No", "Party", "Debit", "Credit", "Amount", "Status"}
		T.Widths = []float64{11, 16, 15, 32, 13, 13, 13, 9}
		T.Num = []bool{false, false, false, false, true, true, true, false}
		for _, x := range L.Rows {
			stt := "Active"
			if x.Cancelled {
				stt = "Cancelled"
			} else if x.Memo {
				stt = "Memo"
			}
			T.Rows = append(T.Rows, []any{ddmmyyyy(x.Date, "-"), x.Particular, x.No, x.Party, x.Dr, x.Cr, x.Bal, stt})
		}
		T.Rows = append(T.Rows, []any{"", "Total", "", "", L.TotDr, L.TotCr, nil, ""})
		bold()
	default: // party ledger, cash & bank book
		T.Header = []string{"Date", "Particulars", "Voucher No", "Party", "Debit", "Credit", "Balance", "Dr/Cr"}
		T.Widths = []float64{11, 38, 14, 24, 13, 13, 13, 6}
		T.Num = []bool{false, false, false, false, true, true, true, false}
		b, d := drcr(L.Opening)
		T.Rows = append(T.Rows, []any{"", "Opening balance", "", "", nil, nil, b, d})
		bold()
		for _, x := range L.Rows {
			b, d := drcr(x.Bal)
			T.Rows = append(T.Rows, []any{ddmmyyyy(x.Date, "-"), x.Particular, x.No, x.Party, x.Dr, x.Cr, b, d})
		}
		T.Rows = append(T.Rows, []any{"", "Total", "", "", L.TotDr, L.TotCr, nil, ""})
		bold()
		b, d = drcr(L.Closing)
		T.Rows = append(T.Rows, []any{"", "Closing balance", "", "", nil, nil, b, d})
		bold()
	}
	return T
}

// inrG: Indian grouping with 2 decimals ("" for zero in number cells of the PDF).
func inrG(x float64) string {
	neg := x < 0
	x = math.Abs(x)
	s := fmt.Sprintf("%.2f", x)
	ip, dp := s[:len(s)-3], s[len(s)-2:]
	if len(ip) > 3 {
		h, t := ip[:len(ip)-3], ip[len(ip)-3:]
		var parts []string
		for len(h) > 2 {
			parts = append([]string{h[len(h)-2:]}, parts...)
			h = h[:len(h)-2]
		}
		if h != "" {
			parts = append([]string{h}, parts...)
		}
		ip = strings.Join(parts, ",") + "," + t
	}
	if neg {
		return "-" + ip + "." + dp
	}
	return ip + "." + dp
}

func cellText(v any, num bool) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		if num && x == 0 {
			return ""
		}
		return inrG(x)
	case int:
		return fmt.Sprint(x)
	default:
		return fmt.Sprint(x)
	}
}

// fitText cuts s so it fits width w (points) at the given size.
func fitText(s string, w, size float64, bold bool) string {
	s = pdfEsc(s)
	if pdfWidth(s, size, bold) <= w {
		return s
	}
	for len(s) > 1 && pdfWidth(s+"..", size, bold) > w {
		s = s[:len(s)-1]
	}
	return s + ".."
}

// pdfTable: A4 portrait, 20 pt margins, header repeated on each page, "Page x of y".
func pdfTable(T *tableOut) []byte {
	p := newPDF()
	p.land = T.Landscape
	left, right, top, bottom := 24.0, 571.0, 812.0, 40.0
	if T.Landscape {
		right, top = 818.0, 565.0
	}
	tw := 0.0
	for _, w := range T.Widths {
		tw += w
	}
	cols := make([]float64, len(T.Widths)) // x of each column start
	ws := make([]float64, len(T.Widths))
	x := left
	for i, w := range T.Widths {
		cols[i] = x
		ws[i] = w / tw * (right - left)
		x += ws[i]
	}
	size, rowH := 7.6, 12.0
	var y float64
	pageNo := 0
	head := func() {
		p.page()
		pageNo++
		y = top
		p.text(left, y, T.Title, 11, true, "l")
		y -= 13
		if T.Sub != "" {
			p.textRGB(left, y, T.Sub, 8, false, "l", .35, .35, .35)
			y -= 12
		}
		y -= 4
		p.rect(left, y-4, right-left, rowH+2, .9, .93, .97)
		for i, h := range T.Header {
			al, tx := "l", cols[i]+3
			if i < len(T.Num) && T.Num[i] {
				al, tx = "r", cols[i]+ws[i]-3
			}
			p.text(tx, y, fitText(h, ws[i]-6, size, true), size, true, al)
		}
		y -= rowH + 2
	}
	head()
	for ri, row := range T.Rows {
		if y < bottom+rowH {
			head()
		}
		b := T.Bold[ri]
		if b {
			p.rect(left, y-4, right-left, rowH, .96, .96, .96)
		}
		for i := range T.Header {
			if i >= len(row) {
				break
			}
			num := i < len(T.Num) && T.Num[i]
			s := cellText(row[i], num)
			if s == "" {
				continue
			}
			if len(row) == 1 { // a full-width text row
				p.text(cols[0]+3, y, fitText(s, right-left-6, size, true), size, true, "l")
				break
			}
			if num {
				p.text(cols[i]+ws[i]-3, y, fitText(s, ws[i]-4, size, b), size, b, "r")
			} else {
				p.text(cols[i]+3, y, fitText(s, ws[i]-6, size, b), size, b, "l")
			}
		}
		p.line(left, y-4, right, y-4, .85)
		y -= rowH
	}
	// page numbers
	n := len(p.pages)
	for i, pg := range p.pages {
		p.cur = pg
		p.textRGB(right, 22, fmt.Sprintf("Page %d of %d", i+1, n), 7, false, "r", .45, .45, .45)
		p.textRGB(left, 22, "Mukundha Billing", 7, false, "l", .45, .45, .45)
	}
	return p.bytes()
}
