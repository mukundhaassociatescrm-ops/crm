package main

// Voucher registers as downloads (1.18.1): every voucher list (sales, credit / debit notes, proforma,
// delivery challans, purchases, receipts, payments) and the B2C summary as PDF (A4 landscape) or Excel.

import (
	"bytes"
	"net/http"
	"sort"
	"strings"
)

// GET /api/register?client&type&from&to&fmt=pdf|xlsx&q=
func (a *App) register(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid, typ := q.Get("client"), q.Get("type")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	if voucherTitles[typ] == "" {
		fail(w, 400, "Unknown voucher type.")
		return
	}
	from, to, find := q.Get("from"), q.Get("to"), strings.ToLower(strings.TrimSpace(q.Get("q")))
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[cid]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	var list []*Voucher
	for _, v := range a.st.vouchersOf(cid) {
		if v.Type != typ || (from != "" && v.Date < from) || (to != "" && v.Date > to) {
			continue
		}
		if find != "" && !strings.Contains(strings.ToLower(v.No+" "+v.BillTo.Name+" "+v.BillTo.GSTIN), find) {
			continue
		}
		list = append(list, v)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Date != list[j].Date {
			return list[i].Date < list[j].Date
		}
		return natLess(list[i].No, list[j].No)
	})
	title := map[string]string{"INV": "Sales register", "CN": "Credit note register", "DN": "Debit note register", "PI": "Proforma invoices", "DC": "Delivery challans",
		"PUR": "Purchase register", "RCPT": "Receipts register", "PYMT": "Payments register"}[typ]
	if title == "" {
		title = voucherTitles[typ] + " register"
	}
	T := &tableOut{Title: c.Name + " – " + title, Sub: strings.TrimSpace(c.GSTIN + " · " + ddmmyyyy(from, "-") + " to " + ddmmyyyy(to, "-")), Bold: map[int]bool{}, Landscape: true}
	money := typ == "RCPT" || typ == "PYMT"
	var tTax, tI, tC, tS, tCess, tTot, tAmt, tTDS, tEx float64
	// 1.23.0: exempt / nil-rated value (0 % lines; exports and SEZ are zero-rated, not exempt)
	exOf := func(v *Voucher) float64 {
		if strings.HasPrefix(v.SupplyKind, "EXP") || strings.HasPrefix(v.SupplyKind, "SEZ") {
			return 0
		}
		x := 0.0
		for _, l := range v.Lines {
			if l.GSTRate == 0 && l.Cess == 0 {
				x += l.Taxable
			}
		}
		return r2(x)
	}
	n := 0
	if money {
		T.Header = []string{"Date", "No", "Party", "GSTIN", "Mode", "Cheque / UTR", "Against bills", "TDS", "Amount", "Status"}
		T.Widths = []float64{10, 14, 30, 17, 8, 14, 26, 10, 13, 9}
		T.Num = []bool{false, false, false, false, false, false, false, true, true, false}
	} else {
		T.Header = []string{"Date", "No", "Party", "GSTIN", "POS", "Taxable", "Exempt / nil", "IGST", "CGST", "SGST", "Cess", "Total", "Status"}
		T.Widths = []float64{10, 14, 28, 17, 5, 13, 11, 11, 11, 11, 8, 13, 9}
		T.Num = []bool{false, false, false, false, false, true, true, true, true, true, true, true, false}
	}
	for _, v := range list {
		st := "Active"
		if v.Status == "cancelled" {
			st = "Cancelled"
		}
		if money {
			var al []string
			for _, x := range v.Allocs {
				al = append(al, x.No)
			}
			T.Rows = append(T.Rows, []any{ddmmyyyy(v.Date, "-"), v.No, v.BillTo.Name, v.BillTo.GSTIN, v.PayMode, v.InstrNo, strings.Join(al, ", "), v.TDS, v.Amount, st})
			if st == "Active" {
				tAmt += v.Amount
				tTDS += v.TDS
				n++
			}
			continue
		}
		t := v.Totals
		ex := exOf(v)
		T.Rows = append(T.Rows, []any{ddmmyyyy(v.Date, "-"), v.No, v.BillTo.Name, v.BillTo.GSTIN, v.POS, t.Taxable - ex, ex, t.IGST, t.CGST, t.SGST, t.Cess, t.Total, st})
		if st == "Active" {
			tEx += ex
			tTax += t.Taxable - ex
			tI += t.IGST
			tC += t.CGST
			tS += t.SGST
			tCess += t.Cess
			tTot += t.Total
			n++
		}
	}
	if money {
		T.Rows = append(T.Rows, []any{"", "", "Total (" + itoa(n) + " active)", "", "", "", "", r2(tTDS), r2(tAmt), ""})
	} else {
		T.Rows = append(T.Rows, []any{"", "", "Total (" + itoa(n) + " active)", "", "", r2(tTax), r2(tEx), r2(tI), r2(tC), r2(tS), r2(tCess), r2(tTot), ""})
	}
	T.Bold[len(T.Rows)-1] = true
	base := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name) + "_" + title + "_" + from + "_" + to)
	if q.Get("fmt") == "xlsx" {
		sh := xlFromTable(T, title)
		sh.FreezeCols = 3
		var buf bytes.Buffer
		writeXLSX(&buf, []Sheet{sh})
		sendFile(w, base+".xlsx", buf.Bytes())
		return
	}
	sendFile(w, base+".pdf", pdfTable(T))
}

// GET /api/b2cs/export?client&month&fmt=pdf|xlsx
func (a *App) b2cExport(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid, month := q.Get("client"), q.Get("month")
	if !u.canClient(cid) || !validMonth(month) {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[cid]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	sm := a.st.stateMap()
	T := &tableOut{Title: c.Name + " – B2C summary (Table 7)", Sub: c.GSTIN + " · " + fmtMonth(month), Bold: map[int]bool{}, Landscape: true,
		Header: []string{"Type", "Place of supply", "HSN", "Description", "Qty", "Unit", "GST %", "Taxable", "IGST", "CGST", "SGST", "Cess"},
		Widths: []float64{9, 16, 9, 30, 8, 6, 7, 13, 11, 11, 11, 8},
		Num:    []bool{false, false, false, false, true, false, true, true, true, true, true, true}}
	kind := map[string]string{"INV": "Sale", "CN": "Credit note", "DN": "Debit note"}
	var tt, ti, tc, ts, tx float64
	for _, v := range a.st.b2cVouchers(cid, month) {
		if v.Status == "cancelled" {
			continue
		}
		pos := v.POS
		if s := sm[pos]; s != nil {
			pos = pos + " " + s.Name
		}
		sg := 1.0
		if v.Type == "CN" {
			sg = -1
		}
		for _, l := range v.Lines {
			T.Rows = append(T.Rows, []any{kind[v.Type], pos, l.HSN, l.Desc, l.Qty, l.UQC, l.GSTRate, l.Taxable, l.IGST, l.CGST, l.SGST, l.Cess})
			tt += sg * l.Taxable
			ti += sg * l.IGST
			tc += sg * l.CGST
			ts += sg * l.SGST
			tx += sg * l.Cess
		}
	}
	T.Rows = append(T.Rows, []any{"Net total", "", "", "(credit notes deducted)", nil, "", nil, r2(tt), r2(ti), r2(tc), r2(ts), r2(tx)})
	T.Bold[len(T.Rows)-1] = true
	base := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name)) + "_B2C_summary_" + month
	if q.Get("fmt") == "xlsx" {
		var buf bytes.Buffer
		writeXLSX(&buf, []Sheet{xlFromTable(T, "B2C summary")})
		sendFile(w, base+".xlsx", buf.Bytes())
		return
	}
	sendFile(w, base+".pdf", pdfTable(T))
}
