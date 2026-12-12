package main

import (
	"bytes"
	"net/http"
	"sort"
	"strings"
)

/* ---------------- ledgers: party, item, day book, cash & bank book ---------------- */

type ledgerRow struct {
	ID         string  `json:"id,omitempty"`
	Type       string  `json:"type,omitempty"`
	Date       string  `json:"date"`
	No         string  `json:"no"`
	Party      string  `json:"party,omitempty"`
	Particular string  `json:"particular"`
	Dr         float64 `json:"dr"`
	Cr         float64 `json:"cr"`
	Bal        float64 `json:"bal"`
	Qty        float64 `json:"qty,omitempty"`
	Rate       float64 `json:"rate,omitempty"`
	Memo       bool    `json:"memo,omitempty"` // not an accounting voucher (proforma, challan)
	Cancelled  bool    `json:"cancelled,omitempty"`
}

type ledgerOut struct {
	Kind    string           `json:"kind"`
	Title   string           `json:"title"`
	Sub     string           `json:"sub"`
	From    string           `json:"from"`
	To      string           `json:"to"`
	Opening float64          `json:"opening"`
	Rows    []ledgerRow      `json:"rows"`
	TotDr   float64          `json:"totDr"`
	TotCr   float64          `json:"totCr"`
	Closing float64          `json:"closing"`
	Unit    string           `json:"unit,omitempty"`
	Summary []map[string]any `json:"summary,omitempty"`
}

// partyEffect: + debit (party owes us more), - credit.
func partyEffect(v *Voucher) (dr, cr float64) {
	switch v.Type {
	case "INV", "DN":
		return v.Totals.Total, 0
	case "CN", "PUR":
		return 0, v.Totals.Total
	case "RCPT":
		return 0, r2(v.Amount + v.TDS)
	case "PYMT":
		return r2(v.Amount + v.TDS), 0
	}
	return 0, 0
}

func vParticular(v *Voucher) string {
	switch v.Type {
	case "RCPT", "PYMT":
		s := firstNonEmpty(v.PayMode, "Bank")
		if v.InstrNo != "" {
			s += " " + v.InstrNo
		}
		if v.TDS != 0 {
			s += " (incl. TDS " + inrFmt(v.TDS) + ")"
		}
		return s
	case "PUR":
		if v.SupplierInvNo != "" {
			return "Supplier bill " + v.SupplierInvNo
		}
	case "CN", "DN":
		if v.OrigNo != "" {
			return "Against " + v.OrigNo + optS(v.Reason, " – ")
		}
	}
	return v.Narration
}

func optS(s, pre string) string {
	if s == "" {
		return ""
	}
	return pre + s
}

func (s *Store) partyBalance(cid, pid, upto string) float64 {
	bal := 0.0
	if p := s.Parties[pid]; p != nil {
		bal = p.Opening
	}
	for _, v := range s.Vouchers {
		if v.ClientID != cid || v.PartyID != pid || v.Status == "cancelled" || (upto != "" && v.Date > upto) {
			continue
		}
		dr, cr := partyEffect(v)
		bal += dr - cr
	}
	return r2(bal)
}

func bankOf(v *Voucher, c *Client) string {
	if v.BankLedger != "" {
		return v.BankLedger
	}
	if strings.EqualFold(v.PayMode, "Cash") {
		return firstNonEmpty(c.Tally.Cash, "Cash")
	}
	return firstNonEmpty(c.Tally.Bank, "Bank Account")
}

func lineMatches(l *Line, it *Item) bool {
	if l.ItemID != "" {
		return l.ItemID == it.ID
	}
	return strings.EqualFold(strings.TrimSpace(l.Desc), strings.TrimSpace(it.Name))
}

// qtyEffect: + stock in, - stock out (accounting vouchers only).
func qtyEffect(t string) float64 {
	switch t {
	case "PUR", "CN":
		return 1
	case "INV":
		return -1
	}
	return 0
}

func (a *App) buildLedger(c *Client, kind, id, from, to string) (*ledgerOut, string) {
	st := a.st
	out := &ledgerOut{Kind: kind, From: from, To: to, Rows: []ledgerRow{}}
	vs := st.vouchersOf(c.ID)
	inRange := func(d string) bool { return (from == "" || d >= from) && (to == "" || d <= to) }
	switch kind {
	case "party":
		p := st.Parties[id]
		if p == nil || p.ClientID != c.ID {
			return nil, "Choose a party."
		}
		out.Title = p.Name
		out.Sub = strings.TrimSpace(firstNonEmpty(p.GSTIN, "Unregistered") + " · " + p.Addr.City)
		bal := p.Opening
		for _, v := range vs {
			if v.PartyID != p.ID || v.Status == "cancelled" || from == "" || v.Date >= from {
				continue
			}
			dr, cr := partyEffect(v)
			bal += dr - cr
		}
		out.Opening = r2(bal)
		for _, v := range vs {
			if v.PartyID != p.ID || !inRange(v.Date) {
				continue
			}
			dr, cr := partyEffect(v)
			memo := dr == 0 && cr == 0
			row := ledgerRow{ID: v.ID, Type: v.Type, Date: v.Date, No: v.No, Particular: voucherTitles[v.Type] + optS(vParticular(v), " · "), Memo: memo, Cancelled: v.Status == "cancelled"}
			if row.Cancelled || memo {
				row.Bal = r2(bal)
				if row.Cancelled {
					row.Particular += " (cancelled)"
				}
				out.Rows = append(out.Rows, row)
				continue
			}
			row.Dr, row.Cr = dr, cr
			bal += dr - cr
			row.Bal = r2(bal)
			out.TotDr += dr
			out.TotCr += cr
			out.Rows = append(out.Rows, row)
		}
		out.Closing = r2(bal)
	case "item":
		if id == "" { // stock summary of all items
			out.Title = "Stock summary"
			out.Sub = c.Name
			for _, it := range st.Items {
				if it.ClientID != c.ID || it.IsService {
					continue
				}
				open, in, outq, val := it.OpenQty, 0.0, 0.0, 0.0
				for _, v := range vs {
					f := qtyEffect(v.Type)
					if f == 0 || v.Status == "cancelled" || (to != "" && v.Date > to) {
						continue
					}
					for _, l := range v.Lines {
						if !lineMatches(l, it) {
							continue
						}
						if from != "" && v.Date < from {
							open += f * l.Qty
						} else if f > 0 {
							in += l.Qty
						} else {
							outq += l.Qty
							val += l.Taxable
						}
					}
				}
				out.Summary = append(out.Summary, map[string]any{"id": it.ID, "name": it.Name, "hsn": it.HSN, "unit": it.UQC,
					"opening": r2(open), "in": r2(in), "out": r2(outq), "closing": r2(open + in - outq), "salesValue": r2(val)})
			}
			sort.Slice(out.Summary, func(i, j int) bool {
				return strings.ToLower(out.Summary[i]["name"].(string)) < strings.ToLower(out.Summary[j]["name"].(string))
			})
			return out, ""
		}
		it := st.Items[id]
		if it == nil || it.ClientID != c.ID {
			return nil, "Choose an item."
		}
		out.Title, out.Sub, out.Unit = it.Name, strings.TrimSpace("HSN "+it.HSN+" · "+it.UQC), it.UQC
		bal := it.OpenQty
		for _, v := range vs {
			f := qtyEffect(v.Type)
			if f == 0 || v.Status == "cancelled" || from == "" || v.Date >= from {
				continue
			}
			for _, l := range v.Lines {
				if lineMatches(l, it) {
					bal += f * l.Qty
				}
			}
		}
		out.Opening = r2(bal)
		for _, v := range vs {
			if !inRange(v.Date) || !isGoodsVoucher(v.Type) {
				continue
			}
			f := qtyEffect(v.Type)
			for _, l := range v.Lines {
				if !lineMatches(l, it) {
					continue
				}
				row := ledgerRow{ID: v.ID, Type: v.Type, Date: v.Date, No: v.No, Party: v.BillTo.Name, Particular: voucherTitles[v.Type], Qty: l.Qty, Rate: l.Rate,
					Memo: f == 0, Cancelled: v.Status == "cancelled"}
				if !row.Memo && !row.Cancelled {
					if f > 0 {
						row.Dr = l.Qty
					} else {
						row.Cr = l.Qty
					}
					bal += f * l.Qty
					out.TotDr += row.Dr
					out.TotCr += row.Cr
				}
				row.Bal = r2(bal)
				out.Rows = append(out.Rows, row)
			}
		}
		out.Closing = r2(bal)
	case "day":
		out.Title, out.Sub = "Day book", c.Name
		byType := map[string][]float64{}
		for _, v := range vs {
			if !inRange(v.Date) {
				continue
			}
			amt := v.Totals.Total
			if v.Type == "RCPT" || v.Type == "PYMT" {
				amt = v.Amount
			}
			dr, cr := partyEffect(v)
			row := ledgerRow{ID: v.ID, Type: v.Type, Date: v.Date, No: v.No, Party: v.BillTo.Name, Particular: voucherTitles[v.Type], Dr: dr, Cr: cr,
				Memo: dr == 0 && cr == 0, Cancelled: v.Status == "cancelled", Bal: amt}
			out.Rows = append(out.Rows, row)
			if !row.Cancelled {
				x := byType[v.Type]
				if x == nil {
					x = []float64{0, 0}
				}
				x[0]++
				x[1] += amt
				byType[v.Type] = x
				if !row.Memo {
					out.TotDr += dr
					out.TotCr += cr
				}
			}
		}
		for _, t := range []string{"INV", "CN", "DN", "PUR", "RCPT", "PYMT", "PI", "DC"} {
			if x := byType[t]; x != nil {
				out.Summary = append(out.Summary, map[string]any{"type": t, "title": voucherTitles[t], "count": x[0], "amount": r2(x[1])})
			}
		}
	case "bank":
		out.Title = firstNonEmpty(id, "Cash & bank book")
		out.Sub = c.Name
		books := map[string][]float64{}
		bal := 0.0
		for _, v := range vs {
			if (v.Type != "RCPT" && v.Type != "PYMT") || v.Status == "cancelled" {
				continue
			}
			bk := bankOf(v, c)
			if id != "" && bk != id {
				continue
			}
			in, outA := 0.0, 0.0
			if v.Type == "RCPT" {
				in = v.Amount
			} else {
				outA = v.Amount
			}
			if from != "" && v.Date < from {
				bal += in - outA
				continue
			}
			if !inRange(v.Date) {
				continue
			}
			x := books[bk]
			if x == nil {
				x = []float64{0, 0}
			}
			x[0] += in
			x[1] += outA
			books[bk] = x
			bal += in - outA
			out.TotDr += in
			out.TotCr += outA
			out.Rows = append(out.Rows, ledgerRow{ID: v.ID, Type: v.Type, Date: v.Date, No: v.No, Party: v.BillTo.Name,
				Particular: bk + " · " + firstNonEmpty(v.PayMode, "") + optS(v.InstrNo, " "), Dr: in, Cr: outA, Bal: 0})
		}
		out.Opening = r2(bal - out.TotDr + out.TotCr)
		run := out.Opening
		for i := range out.Rows {
			run += out.Rows[i].Dr - out.Rows[i].Cr
			out.Rows[i].Bal = r2(run)
		}
		out.Closing = r2(run)
		names := []string{}
		for k := range books {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			out.Summary = append(out.Summary, map[string]any{"book": k, "in": r2(books[k][0]), "out": r2(books[k][1]), "net": r2(books[k][0] - books[k][1])})
		}
	default:
		return nil, "Unknown ledger."
	}
	out.TotDr, out.TotCr = r2(out.TotDr), r2(out.TotCr)
	return out, ""
}

// GET /api/ledger?client=&kind=party|item|day|bank&id=&from=&to=[&fmt=xlsx]
func (a *App) ledger(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid := q.Get("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	if c == nil {
		a.st.mu.RUnlock()
		fail(w, 404, "Client not found.")
		return
	}
	out := q.Get("fmt")
	var L *ledgerOut
	why := ""
	if q.Get("kind") == "party" && q.Get("id") == "" && (out == "xlsx" || out == "pdf") {
		L = a.partyBalancesLedger(c, q.Get("to"))
	} else {
		L, why = a.buildLedger(c, q.Get("kind"), q.Get("id"), q.Get("from"), q.Get("to"))
	}
	a.st.mu.RUnlock()
	if L == nil {
		fail(w, 400, why)
		return
	}
	if out != "xlsx" && out != "pdf" {
		jsonOut(w, 200, L)
		return
	}
	if !a.can(u, "export") {
		fail(w, 403, "You don't have permission to export.")
		return
	}
	T := ledgerTable(c, L)
	base := strings.NewReplacer("/", "-", " ", "_", "\\", "-").Replace(firstNonEmpty(c.Code, c.Name)+"_"+L.Title) + "_Ledger"
	if out == "pdf" {
		sendFile(w, base+".pdf", pdfTable(T))
		return
	}
	sh := xlFromTable(T, "Ledger")
	var buf bytes.Buffer
	if err := writeXLSX(&buf, []Sheet{sh}); err != nil {
		fail(w, 500, err.Error())
		return
	}
	sendFile(w, base+".xlsx", buf.Bytes())
}

// GET /api/ledger/balances?client=&to= – closing balance of every party (for the party list).
func (a *App) ledgerBalances(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid := q.Get("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := map[string]float64{}
	for _, p := range a.st.Parties {
		if p.ClientID == cid {
			out[p.ID] = p.Opening
		}
	}
	to := q.Get("to")
	for _, v := range a.st.Vouchers {
		if v.ClientID != cid || v.Status == "cancelled" || (to != "" && v.Date > to) {
			continue
		}
		if _, ok := out[v.PartyID]; !ok {
			continue
		}
		dr, cr := partyEffect(v)
		out[v.PartyID] += dr - cr
	}
	for k, v := range out {
		out[k] = r2(v)
	}
	jsonOut(w, 200, out)
}
