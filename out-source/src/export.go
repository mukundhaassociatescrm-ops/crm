package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (a *App) export(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[q.Get("client")]
	if c == nil {
		fail(w, 400, "Select a client.")
		return
	}
	if !u.canClient(c.ID) {
		fail(w, 403, noClientAccess)
		return
	}
	from, to := q.Get("from"), q.Get("to")
	var ids map[string]bool
	if s := q.Get("ids"); s != "" {
		ids = map[string]bool{}
		for _, id := range strings.Split(s, ",") {
			ids[id] = true
		}
	}
	var list []*Voucher
	for _, v := range a.st.vouchersOf(c.ID) {
		if v.Type == "PI" { // proforma: not a supply - never in GST returns, e-way / e-invoice or Tally
			continue
		}
		if k := r.PathValue("kind"); v.Type == "DC" && k != "ewb" && k != "gstr1" { // challan: e-way bill + Table 13 only
			continue
		}
		if ids != nil {
			if ids[v.ID] {
				list = append(list, v)
			}
			continue
		}
		if (from == "" || v.Date >= from) && (to == "" || v.Date <= to) {
			list = append(list, v)
		}
	}
	tag := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name))
	period := from + "_to_" + to
	if ids != nil && len(list) == 1 {
		period = strings.ReplaceAll(list[0].No, "/", "-")
	}
	switch r.PathValue("kind") {
	case "gstr1kdk":
		b, err := buildKDK(kdkRows(c, list))
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		sendFile(w, "GSTR1_KDK_"+tag+"_"+period+".xlsx", b)
		return
	case "gstr1xl":
		fp := q.Get("fp")
		if fp == "" && to != "" {
			if t, ok := parseDate(to); ok {
				fp = t.Format("012006")
			}
		}
		out, _ := a.gstr1(c, list, fp)
		names := map[string]string{}
		for _, v := range list {
			if v.BillTo.GSTIN != "" {
				names[v.BillTo.GSTIN] = firstNonEmpty(v.BillTo.LegalName, v.BillTo.Name)
			}
		}
		b, err := buildG1Workbook(g1Sheets(out, names))
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		sendFile(w, "GSTR1_Excel_"+tag+"_"+fp+".xlsx", b)
		return
	case "xlsx":
		var buf bytes.Buffer
		writeXLSX(&buf, xlTitled(a.excelSheets(c, list, q.Get("type")), c.Name+" – "+tag, "GSTIN "+firstNonEmpty(c.GSTIN, "–")+" · "+period, "Prepared "+time.Now().In(istZone()).Format("02-01-2006 15:04")+" · Mukundha Billing"))
		sendFile(w, tag+"_billing_"+period+".xlsx", buf.Bytes())
	case "gstr1":
		fp := q.Get("fp")
		if fp == "" && to != "" {
			if t, ok := parseDate(to); ok {
				fp = t.Format("012006")
			}
		}
		out, issues := a.gstr1(c, list, fp)
		if q.Get("preview") == "1" {
			jsonOut(w, 200, map[string]any{"json": out, "issues": issues})
			return
		}
		b, _ := json.Marshal(out)
		sendFile(w, "GSTR1_"+c.GSTIN+"_"+fp+".json", b)
	case "ewb":
		hdr, rows, skipped := a.rowsFromInvoices(c, list)
		sh := &EwbSheet{Header: hdr, Rows: rows}
		errs, top := validateEwb(sh)
		if q.Get("preview") == "1" {
			jsonOut(w, 200, map[string]any{"json": buildEwbJSON(sh), "skipped": skipped, "rowErrors": errs, "errors": top})
			return
		}
		b, _ := json.MarshalIndent(buildEwbJSON(sh), "", "  ")
		sendFile(w, "E-WayBill_JSON_"+tag+"_"+period+".json", b)
	case "einv":
		out := a.einvJSON(c, list)
		b, _ := json.MarshalIndent(out, "", " ")
		sendFile(w, "EINV_"+tag+"_"+period+".json", b)
	case "tally":
		types := map[string]bool{}
		for _, t := range strings.Split(firstNonEmpty(q.Get("types"), "INV,PUR,CN,DN,RCPT,PYMT"), ",") {
			types[t] = true
		}
		var sel []*Voucher
		for _, v := range list {
			if types[v.Type] && v.Status != "cancelled" {
				sel = append(sel, v)
			}
		}
		withLedgers := q.Get("ledgers") != "0"
		if q.Get("fmt") == "json" {
			b, _ := json.MarshalIndent(a.tallyJSON(c, sel, withLedgers), "", " ")
			sendFile(w, "Tally_"+tag+"_"+period+".json", b)
		} else {
			sendFile(w, "Tally_"+tag+"_"+period+".xml", []byte(a.tallyXML(c, sel, withLedgers)))
		}
	default:
		http.NotFound(w, r)
	}
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

/* ---------------- Excel ---------------- */

func (a *App) excelSheets(c *Client, list []*Voucher, typ string) []Sheet {
	sm := a.st.stateMap()
	sn := func(code string) string {
		if s := sm[code]; s != nil {
			return code + "-" + s.Name
		}
		return code
	}
	reg := Sheet{Name: "Register", Header: []string{"Type", "Voucher No", "Date", "Party", "GSTIN", "Place of Supply", "Supplier Inv No", "Taxable Value", "IGST", "CGST", "SGST/UTGST", "Cess", "Other Charges", "Round Off", "Invoice Value", "Status", "E-Way Bill No", "IRN", "Against", "Narration", "Entered By"},
		Widths: []float64{12, 18, 11, 34, 18, 20, 16, 15, 13, 13, 13, 10, 12, 10, 15, 10, 15, 20, 16, 30, 14}}
	lines := Sheet{Name: "Line Items", Header: []string{"Type", "Voucher No", "Date", "Party", "GSTIN", "Description", "HSN/SAC", "Goods/Service", "Qty", "UQC", "Rate", "Discount", "Taxable Value", "GST %", "IGST", "CGST", "SGST/UTGST", "Cess", "Line Total"},
		Widths: []float64{12, 18, 11, 30, 18, 34, 11, 10, 9, 7, 13, 11, 15, 7, 13, 13, 13, 10, 15}}
	rp := Sheet{Name: "Receipts & Payments", Header: []string{"Type", "Voucher No", "Date", "Party", "Mode", "Bank/Cash Ledger", "Instrument No", "Instrument Date", "Amount", "TDS", "Adjusted Against", "Narration"},
		Widths: []float64{10, 16, 11, 34, 10, 16, 14, 12, 15, 10, 30, 30}}
	type hk struct {
		b2b, hsn string
		rt       float64
	}
	huqc := map[hk]string{}
	hsn := map[hk]*[6]float64{}
	hdesc := map[hk]string{}
	for _, v := range list {
		if typ != "" && v.Type != typ {
			continue
		}
		title := voucherTitles[v.Type]
		sign := 1.0
		if v.Status == "cancelled" {
			reg.Rows = append(reg.Rows, []any{title, v.No, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.BillTo.GSTIN, "", "", 0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0, 0.0, "Cancelled: " + v.CancelWhy, "", "", "", v.Narration, v.CreatedBy})
			continue
		}
		if !isGoodsVoucher(v.Type) {
			var ag []string
			for _, al := range v.Allocs {
				ag = append(ag, al.No+" ("+inr(al.Amount)+")")
			}
			rp.Rows = append(rp.Rows, []any{title, v.No, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.PayMode, v.BankLedger, v.InstrNo, ddmmyyyy(v.InstrDate, "-"), v.Amount, v.TDS, strings.Join(ag, ", "), v.Narration})
			continue
		}
		t := v.Totals
		reg.Rows = append(reg.Rows, []any{title, v.No, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.BillTo.GSTIN, sn(v.POS), v.SupplierInvNo, t.Taxable, t.IGST, t.CGST, t.SGST, t.Cess, t.Other, t.RoundOff, t.Total, "Active", v.EwbNo, v.IRN, v.OrigNo, v.Narration, v.CreatedBy})
		for _, l := range v.Lines {
			gs := "Goods"
			if l.IsService {
				gs = "Service"
			}
			lines.Rows = append(lines.Rows, []any{title, v.No, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.BillTo.GSTIN, l.Desc, l.HSN, gs, l.Qty, l.UQC, l.Rate, r2(l.Discount + l.BillShare), l.Taxable, l.GSTRate, l.IGST, l.CGST, l.SGST, l.Cess, l.Total})
			if isOutward(v.Type) {
				if v.Type == "CN" {
					sign = -1
				}
				k := hk{map[bool]string{true: "B2B", false: "B2C"}[v.BillTo.GSTIN != ""], l.HSN, l.GSTRate}
				if u := uqcFor(l); huqc[k] == "" || (huqc[k] == "OTH" && l.Qty != 0) {
					huqc[k] = u
				}
				if hsn[k] == nil {
					hsn[k] = &[6]float64{}
					hdesc[k] = l.Desc
				}
				h := hsn[k]
				h[0] += sign * l.Qty
				h[1] += sign * l.Taxable
				h[2] += sign * l.IGST
				h[3] += sign * l.CGST
				h[4] += sign * l.SGST
				h[5] += sign * l.Cess
			}
		}
	}
	hs := Sheet{Name: "HSN Summary (Outward)", Header: []string{"B2B / B2C", "HSN/SAC", "Description", "UQC", "Total Qty", "Rate %", "Taxable Value", "IGST", "CGST", "SGST/UTGST", "Cess"},
		Widths: []float64{10, 12, 34, 7, 11, 8, 15, 13, 13, 13, 10}}
	keys := make([]hk, 0, len(hsn))
	for k := range hsn {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].b2b != keys[j].b2b {
			return keys[i].b2b < keys[j].b2b
		}
		if keys[i].hsn != keys[j].hsn {
			return keys[i].hsn < keys[j].hsn
		}
		return keys[i].rt < keys[j].rt
	})
	for _, k := range keys {
		h := hsn[k]
		hs.Rows = append(hs.Rows, []any{k.b2b, k.hsn, hdesc[k], huqc[k], r3(h[0]), k.rt, r2(h[1]), r2(h[2]), r2(h[3]), r2(h[4]), r2(h[5])})
	}
	os := Sheet{Name: "Outstanding", Header: []string{"Type", "Bill No", "Date", "Party", "Bill Amount", "Pending", "Days"}, Widths: []float64{10, 18, 11, 34, 15, 15, 7}}
	today := time.Now()
	for _, v := range list {
		if v.Status == "cancelled" || (v.Type != "INV" && v.Type != "PUR") {
			continue
		}
		if d := a.st.outstanding(v); d > 0.009 {
			days := 0
			if t, ok := parseDate(v.Date); ok {
				days = int(today.Sub(t).Hours() / 24)
			}
			os.Rows = append(os.Rows, []any{voucherTitles[v.Type], v.No, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.Totals.Total, d, days})
		}
	}
	out := []Sheet{reg, lines, hs}
	if len(rp.Rows) > 0 {
		out = append(out, rp)
	}
	out = append(out, os)
	return out
}

func uqcFor(l *Line) string {
	if l.IsService || strings.HasPrefix(l.HSN, "99") {
		return "NA"
	}
	if l.UQC == "" {
		return "OTH"
	}
	return l.UQC
}

/* ---------------- GSTR-1 JSON ---------------- */

type itmDet struct {
	Txval float64  `json:"txval"`
	Rt    float64  `json:"rt"`
	Iamt  *float64 `json:"iamt,omitempty"`
	Camt  *float64 `json:"camt,omitempty"`
	Samt  *float64 `json:"samt,omitempty"`
	Csamt float64  `json:"csamt"`
}

type gItm struct {
	Num    int    `json:"num"`
	ItmDet itmDet `json:"itm_det"`
}

func fp(x float64) *float64 { y := r2(x); return &y }

// rateItems groups lines of a voucher by GST rate.
func rateItems(v *Voucher, inter bool) []gItm {
	type acc struct{ tx, i, c, s, cs float64 }
	m := map[float64]*acc{}
	var rates []float64
	for _, l := range v.Lines {
		if m[l.GSTRate] == nil {
			m[l.GSTRate] = &acc{}
			rates = append(rates, l.GSTRate)
		}
		x := m[l.GSTRate]
		x.tx += l.Taxable
		x.i += l.IGST
		x.c += l.CGST
		x.s += l.SGST
		x.cs += l.Cess
	}
	sort.Float64s(rates)
	out := []gItm{}
	for n, rt := range rates {
		x := m[rt]
		d := itmDet{Txval: r2(x.tx), Rt: rt, Csamt: r2(x.cs)}
		if inter {
			d.Iamt = fp(x.i)
		} else {
			d.Camt, d.Samt = fp(x.c), fp(x.s)
		}
		out = append(out, gItm{Num: n + 1, ItmDet: d})
	}
	return out
}

func invTyp(v *Voucher) string {
	switch v.SupplyKind {
	case "SEZWP":
		return "SEWP"
	case "SEZWOP":
		return "SEWOP"
	case "DEXP":
		return "DE"
	}
	return "R"
}

func b2clLimit(date string) float64 {
	if date >= "2024-08-01" { // Notification 12/2024-CT: B2CL threshold reduced from Rs 2.5 lakh to Rs 1 lakh
		return 100000
	}
	return 250000
}

func (a *App) gstr1(c *Client, list []*Voucher, fp string) (map[string]any, []string) {
	var issues []string
	type b2bInv struct {
		Inum   string  `json:"inum"`
		Idt    string  `json:"idt"`
		Val    float64 `json:"val"`
		Pos    string  `json:"pos"`
		Rchrg  string  `json:"rchrg"`
		InvTyp string  `json:"inv_typ"`
		Itms   []gItm  `json:"itms"`
	}
	type b2clInv struct {
		Inum string  `json:"inum"`
		Idt  string  `json:"idt"`
		Val  float64 `json:"val"`
		Itms []gItm  `json:"itms"`
	}
	type note struct {
		Ntty   string  `json:"ntty"`
		NtNum  string  `json:"nt_num"`
		NtDt   string  `json:"nt_dt"`
		Val    float64 `json:"val"`
		Pos    string  `json:"pos"`
		Rchrg  string  `json:"rchrg"`
		InvTyp string  `json:"inv_typ"`
		Itms   []gItm  `json:"itms"`
	}
	type cdnurNote struct {
		Ntty  string  `json:"ntty"`
		NtNum string  `json:"nt_num"`
		NtDt  string  `json:"nt_dt"`
		Val   float64 `json:"val"`
		Typ   string  `json:"typ"`
		Pos   string  `json:"pos,omitempty"`
		Itms  []gItm  `json:"itms"`
	}
	type expInv struct {
		Inum string  `json:"inum"`
		Idt  string  `json:"idt"`
		Val  float64 `json:"val"`
		Itms []struct {
			Txval float64 `json:"txval"`
			Rt    float64 `json:"rt"`
			Iamt  float64 `json:"iamt"`
			Csamt float64 `json:"csamt"`
		} `json:"itms"`
	}
	b2b := map[string][]b2bInv{}
	b2cl := map[string][]b2clInv{}
	cdnr := map[string][]note{}
	var cdnur []cdnurNote
	exp := map[string][]expInv{}
	type b2csKey struct {
		ty, pos string
		rt      float64
	}
	b2cs := map[b2csKey]*[5]float64{}
	type hk struct {
		hsn string
		rt  float64
	}
	huqc := map[hk]string{}
	hsnB2B := map[hk]*[6]float64{}
	hsnB2C := map[hk]*[6]float64{}
	hdesc := map[hk]string{}
	type docRange struct {
		nums   []string
		cancel int
	}
	docs := map[int]map[string]*docRange{} // nature -> series prefix -> range
	// 1.23.0: Table 8 – nil-rated / exempt supplies (0 % lines of domestic sales and notes), by supply type
	nilSup := map[string]float64{}
	nilKey := func(inter, reg bool) string {
		return map[bool]string{true: "INTR", false: "INTRA"}[inter] + map[bool]string{true: "B2B", false: "B2C"}[reg]
	}
	for _, v := range list {
		if !isOutward(v.Type) && v.Type != "DC" {
			continue
		}
		if v.Consolidated && v.Status != "cancelled" { // B2C summary: Table 7 only, not a document issued
			ty := map[bool]string{true: "INTER", false: "INTRA"}[isInterState(v, c)]
			sign := map[bool]float64{true: -1, false: 1}[v.Type == "CN"]
			for _, l := range v.Lines {
				if l.GSTRate == 0 && l.Cess == 0 { // exempt / nil: Table 8, not Table 7
					nilSup[nilKey(isInterState(v, c), false)] += sign * l.Taxable
				} else {
					k := b2csKey{ty, v.POS, l.GSTRate}
					if b2cs[k] == nil {
						b2cs[k] = &[5]float64{}
					}
					x := b2cs[k]
					x[0] += sign * l.Taxable
					x[1] += sign * l.IGST
					x[2] += sign * l.CGST
					x[3] += sign * l.SGST
					x[4] += sign * l.Cess
				}
				hk0 := hk{l.HSN, l.GSTRate}
				if u := uqcFor(l); huqc[hk0] == "" || (huqc[hk0] == "OTH" && l.Qty != 0) {
					huqc[hk0] = u
				}
				if hsnB2C[hk0] == nil {
					hsnB2C[hk0] = &[6]float64{}
					hdesc[hk0] = l.Desc
				}
				h := hsnB2C[hk0]
				h[0] += sign * l.Qty
				h[1] += sign * l.Taxable
				h[2] += sign * l.IGST
				h[3] += sign * l.CGST
				h[4] += sign * l.SGST
				h[5] += sign * l.Cess
				if l.HSN == "" {
					issues = append(issues, v.No+" (B2C summary): a line has no HSN - Table 12 needs HSN")
				}
			}
			continue
		}
		nature := map[string]int{"INV": 1, "DN": 4, "CN": 5}[v.Type]
		if v.Type == "DC" {
			nature = dcReasons[v.Reason].Nature
			if nature == 0 {
				nature = 12
			}
		}
		if docs[nature] == nil {
			docs[nature] = map[string]*docRange{}
		}
		sp := docSeries(c, v)
		if docs[nature][sp] == nil {
			docs[nature][sp] = &docRange{}
		}
		docs[nature][sp].nums = append(docs[nature][sp].nums, v.No)
		if v.Status == "cancelled" {
			docs[nature][sp].cancel++
			continue
		}
		if v.Type == "DC" { // challans are only reported in Table 13 (documents issued)
			continue
		}
		inter := isInterState(v, c)
		reg := v.BillTo.GSTIN != ""
		idt := ddmmyyyy(v.Date, "-")
		rch := map[bool]string{true: "Y", false: "N"}[v.ReverseCharge]
		sign := 1.0
		if v.Type == "CN" {
			sign = -1
		}
		// exempt / nil-rated lines of domestic supplies go to Table 8; the rest of the document is reported as usual
		domestic := !strings.HasPrefix(v.SupplyKind, "EXP") && !strings.HasPrefix(v.SupplyKind, "SEZ")
		vt := v
		if domestic {
			var taxed []*Line
			for _, l := range v.Lines {
				if l.GSTRate == 0 && l.Cess == 0 {
					nilSup[nilKey(inter, reg)] += sign * l.Taxable
				} else {
					taxed = append(taxed, l)
				}
			}
			if len(taxed) < len(v.Lines) {
				cp := *v
				cp.Lines = taxed
				vt = &cp
			}
		}
		items := rateItems(vt, inter)
		switch {
		case domestic && len(vt.Lines) == 0: // wholly exempt: only Table 8 (and HSN / documents issued)
		case strings.HasPrefix(v.SupplyKind, "EXP") && v.Type == "INV":
			typ := map[bool]string{true: "WPAY", false: "WOPAY"}[v.SupplyKind == "EXPWP"]
			e := expInv{Inum: v.No, Idt: idt, Val: v.Totals.Total}
			for _, it := range items {
				e.Itms = append(e.Itms, struct {
					Txval float64 `json:"txval"`
					Rt    float64 `json:"rt"`
					Iamt  float64 `json:"iamt"`
					Csamt float64 `json:"csamt"`
				}{it.ItmDet.Txval, it.ItmDet.Rt, r2(v.Totals.IGST * safeDiv(it.ItmDet.Txval, v.Totals.Taxable)), it.ItmDet.Csamt})
			}
			exp[typ] = append(exp[typ], e)
			issues = append(issues, "Export invoice "+v.No+": add port code, shipping bill number and date on the portal (Table 6A)")
		case reg && v.Type == "INV":
			b2b[v.BillTo.GSTIN] = append(b2b[v.BillTo.GSTIN], b2bInv{v.No, idt, v.Totals.Total, v.POS, rch, invTyp(v), items})
		case reg:
			cdnr[v.BillTo.GSTIN] = append(cdnr[v.BillTo.GSTIN], note{map[string]string{"CN": "C", "DN": "D"}[v.Type], v.No, idt, v.Totals.Total, v.POS, rch, invTyp(v), items})
		case !reg && inter && v.Type == "INV" && !v.Consolidated && v.Totals.Total > b2clLimit(v.Date):
			b2cl[v.POS] = append(b2cl[v.POS], b2clInv{v.No, idt, v.Totals.Total, items})
		case !reg && inter && v.Type != "INV" && !v.Consolidated && v.Totals.Total > b2clLimit(v.Date):
			cdnur = append(cdnur, cdnurNote{map[string]string{"CN": "C", "DN": "D"}[v.Type], v.No, idt, v.Totals.Total, "B2CL", v.POS, items})
		default: // B2C small (incl. B2C notes netted)
			ty := map[bool]string{true: "INTER", false: "INTRA"}[inter]
			for _, l := range vt.Lines {
				k := b2csKey{ty, v.POS, l.GSTRate}
				if b2cs[k] == nil {
					b2cs[k] = &[5]float64{}
				}
				x := b2cs[k]
				x[0] += sign * l.Taxable
				x[1] += sign * l.IGST
				x[2] += sign * l.CGST
				x[3] += sign * l.SGST
				x[4] += sign * l.Cess
			}
		}
		for _, l := range v.Lines {
			k := hk{l.HSN, l.GSTRate}
			if u := uqcFor(l); huqc[k] == "" || (huqc[k] == "OTH" && l.Qty != 0) {
				huqc[k] = u
			}
			m := hsnB2C
			if reg {
				m = hsnB2B
			}
			if m[k] == nil {
				m[k] = &[6]float64{}
				hdesc[k] = l.Desc
			}
			x := m[k]
			x[0] += sign * l.Qty
			x[1] += sign * l.Taxable
			x[2] += sign * l.IGST
			x[3] += sign * l.CGST
			x[4] += sign * l.SGST
			x[5] += sign * l.Cess
			if l.HSN == "" {
				issues = append(issues, v.No+": a line has no HSN - Table 12 needs HSN")
			}
		}
	}
	out := map[string]any{"gstin": c.GSTIN, "fp": fp, "version": "GST3.2.2", "hash": "hash"}
	var nilInv []map[string]any
	for _, k := range []string{"INTRB2B", "INTRAB2B", "INTRB2C", "INTRAB2C"} {
		if v := r2(nilSup[k]); v != 0 {
			nilInv = append(nilInv, map[string]any{"sply_ty": k, "expt_amt": math.Max(0, v), "nil_amt": 0, "ngsup_amt": 0})
		}
	}
	if len(nilInv) > 0 {
		out["nil"] = map[string]any{"inv": nilInv}
	}
	if len(b2b) > 0 {
		var arr []map[string]any
		for _, g := range sortedKeys(b2b) {
			arr = append(arr, map[string]any{"ctin": g, "inv": b2b[g]})
		}
		out["b2b"] = arr
	}
	if len(b2cl) > 0 {
		var arr []map[string]any
		for _, p := range sortedKeys(b2cl) {
			arr = append(arr, map[string]any{"pos": p, "inv": b2cl[p]})
		}
		out["b2cl"] = arr
	}
	if len(b2cs) > 0 {
		keys := make([]b2csKey, 0, len(b2cs))
		for k := range b2cs {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].pos != keys[j].pos {
				return keys[i].pos < keys[j].pos
			}
			return keys[i].rt < keys[j].rt
		})
		var arr []map[string]any
		for _, k := range keys {
			x := b2cs[k]
			row := map[string]any{"sply_ty": k.ty, "pos": k.pos, "typ": "OE", "rt": k.rt, "txval": r2(x[0]), "csamt": r2(x[4])}
			if k.ty == "INTER" {
				row["iamt"] = r2(x[1])
			} else {
				row["camt"], row["samt"] = r2(x[2]), r2(x[3])
			}
			arr = append(arr, row)
		}
		out["b2cs"] = arr
	}
	if len(cdnr) > 0 {
		var arr []map[string]any
		for _, g := range sortedKeys(cdnr) {
			arr = append(arr, map[string]any{"ctin": g, "nt": cdnr[g]})
		}
		out["cdnr"] = arr
	}
	if len(cdnur) > 0 {
		out["cdnur"] = cdnur
	}
	if len(exp) > 0 {
		var arr []map[string]any
		for _, t := range sortedKeys(exp) {
			arr = append(arr, map[string]any{"exp_typ": t, "inv": exp[t]})
		}
		out["exp"] = arr
	}
	hsnRows := func(m map[hk]*[6]float64) []map[string]any {
		keys := make([]hk, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].hsn != keys[j].hsn {
				return keys[i].hsn < keys[j].hsn
			}
			return keys[i].rt < keys[j].rt
		})
		var arr []map[string]any
		for n, k := range keys {
			x := m[k]
			desc := hdesc[k]
			if h := a.st.hsn(k.hsn); h != nil && h.Desc != "" {
				desc = h.Desc
			}
			if len(desc) > 30 {
				desc = desc[:30]
			}
			arr = append(arr, map[string]any{"num": n + 1, "hsn_sc": k.hsn, "desc": desc, "uqc": huqc[k], "qty": r2(x[0]), "rt": k.rt,
				"txval": r2(x[1]), "iamt": r2(x[2]), "camt": r2(x[3]), "samt": r2(x[4]), "csamt": r2(x[5])})
		}
		return arr
	}
	hsn := map[string]any{}
	if len(hsnB2B) > 0 {
		hsn["hsn_b2b"] = hsnRows(hsnB2B)
	}
	if len(hsnB2C) > 0 {
		hsn["hsn_b2c"] = hsnRows(hsnB2C)
	}
	if len(hsn) > 0 {
		out["hsn"] = hsn
	}
	if len(docs) > 0 {
		names := map[int]string{1: "Invoices for outward supply", 4: "Debit Note", 5: "Credit Note", 9: "Delivery Challan for job work",
			10: "Delivery Challan for supply on approval", 11: "Delivery Challan in case of liquid gas",
			12: "Delivery Challan in cases other than by way of supply (excluding at S no. 9 to 11)"}
		var det []map[string]any
		for _, nat := range []int{1, 4, 5, 9, 10, 11, 12} {
			if docs[nat] == nil {
				continue
			}
			var rows []map[string]any
			n := 0
			for _, sp := range sortedKeys(docs[nat]) {
				d := docs[nat][sp]
				sort.Slice(d.nums, func(i, j int) bool { return natLess(d.nums[i], d.nums[j]) })
				n++
				rows = append(rows, map[string]any{"num": n, "from": d.nums[0], "to": d.nums[len(d.nums)-1], "totnum": len(d.nums), "cancel": d.cancel, "net_issue": len(d.nums) - d.cancel})
			}
			det = append(det, map[string]any{"doc_num": nat, "doc_typ": names[nat], "docs": rows})
		}
		out["doc_issue"] = map[string]any{"doc_det": det}
	}
	return out, issues
}

func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// natLess compares "PAS/25-26/9" < "PAS/25-26/10".
func natLess(a, b string) bool {
	na, nb := trailingNum(a), trailingNum(b)
	pa, pb := strings.TrimSuffix(a, strconv.Itoa(na)), strings.TrimSuffix(b, strconv.Itoa(nb))
	if pa == pb && na >= 0 && nb >= 0 {
		return na < nb
	}
	return a < b
}

func trailingNum(s string) int {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) {
		return -1
	}
	n, _ := strconv.Atoi(s[i:])
	return n
}

/* ---------------- e-way bill bulk JSON (ewaybillgst.gov.in > Generate Bulk) ---------------- */

func atoiSafe(s string) int { n, _ := strconv.Atoi(strings.TrimSpace(s)); return n }
func trunc(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

/* ---------------- e-invoice JSON (IRP schema v1.1, for bulk upload on einvoice1.gst.gov.in) ---------------- */

func (a *App) einvJSON(c *Client, list []*Voucher) []map[string]any {
	out := []map[string]any{}
	party := func(ad Address, pos string, withPos bool) map[string]any {
		m := map[string]any{"Gstin": firstNonEmpty(ad.GSTIN, "URP"), "LglNm": trunc(firstNonEmpty(ad.LegalName, ad.Name), 100), "TrdNm": trunc(ad.Name, 100),
			"Addr1": trunc(firstNonEmpty(ad.Addr1, ad.City), 100), "Loc": trunc(firstNonEmpty(ad.City, ad.District), 50), "Pin": atoiSafe(ad.Pin), "Stcd": ad.StateCode}
		if ad.Addr2 != "" {
			m["Addr2"] = trunc(ad.Addr2, 100)
		}
		if withPos {
			m["Pos"] = pos
		}
		return m
	}
	for _, v := range list {
		if !isOutward(v.Type) || v.Status == "cancelled" || v.BillTo.GSTIN == "" {
			continue
		}
		inter := isInterState(v, c)
		items := []map[string]any{}
		for i, l := range v.Lines {
			gross := l.Rate
			if l.Qty != 0 {
				gross = l.Qty * l.Rate
			}
			items = append(items, map[string]any{"SlNo": strconv.Itoa(i + 1), "PrdDesc": trunc(l.Desc, 300), "IsServc": map[bool]string{true: "Y", false: "N"}[l.IsService],
				"HsnCd": l.HSN, "Qty": r3(l.Qty), "Unit": firstNonEmpty(l.UQC, "OTH"), "UnitPrice": r3(l.Rate), "TotAmt": r2(gross), "Discount": r2(l.Discount + l.BillShare),
				"AssAmt": l.Taxable, "GstRt": l.GSTRate, "IgstAmt": l.IGST, "CgstAmt": l.CGST, "SgstAmt": l.SGST, "CesRt": l.CessRate, "CesAmt": l.Cess,
				"CesNonAdvlAmt": 0, "StateCesRt": 0, "StateCesAmt": 0, "StateCesNonAdvlAmt": 0, "OthChrg": 0, "TotItemVal": l.Total})
		}
		sup := firstNonEmpty(v.SupplyKind, "B2B")
		igstIntra := "N"
		if strings.HasPrefix(sup, "SEZ") && !inter {
			igstIntra = "Y"
		}
		doc := map[string]any{
			"Version":    "1.1",
			"TranDtls":   map[string]any{"TaxSch": "GST", "SupTyp": sup, "RegRev": map[bool]string{true: "Y", false: "N"}[v.ReverseCharge], "IgstOnIntra": igstIntra},
			"DocDtls":    map[string]any{"Typ": map[string]string{"INV": "INV", "CN": "CRN", "DN": "DBN"}[v.Type], "No": v.No, "Dt": ddmmyyyy(v.Date, "/")},
			"SellerDtls": party(c.Address(), "", false),
			"BuyerDtls":  party(v.BillTo, v.POS, true),
			"ItemList":   items,
			"ValDtls": map[string]any{"AssVal": v.Totals.Taxable, "CgstVal": v.Totals.CGST, "SgstVal": v.Totals.SGST, "IgstVal": v.Totals.IGST, "CesVal": v.Totals.Cess,
				"StCesVal": 0, "Discount": 0, "OthChrg": v.Totals.Other, "RndOffAmt": v.Totals.RoundOff, "TotInvVal": v.Totals.Total},
		}
		if c.Phone != "" {
			doc["SellerDtls"].(map[string]any)["Ph"] = c.Phone
		}
		if c.Email != "" {
			doc["SellerDtls"].(map[string]any)["Em"] = c.Email
		}
		if !v.DispatchSame {
			d := v.DispatchFrom
			doc["DispDtls"] = map[string]any{"Nm": trunc(firstNonEmpty(d.Name, c.Name), 100), "Addr1": trunc(d.Addr1, 100), "Addr2": trunc(d.Addr2, 100), "Loc": trunc(firstNonEmpty(d.City, d.District), 50), "Pin": atoiSafe(d.Pin), "Stcd": d.StateCode}
		}
		if !v.ShipSame {
			doc["ShipDtls"] = party(v.ShipTo, "", false)
		}
		if v.Type != "INV" && v.OrigNo != "" {
			doc["RefDtls"] = map[string]any{"PrecDocDtls": []map[string]any{{"InvNo": v.OrigNo, "InvDt": ddmmyyyy(v.OrigDate, "/")}}}
		}
		tr := v.Transport
		if v.Type == "INV" && (tr.VehicleNo != "" || tr.TransporterID != "") {
			e := map[string]any{"Distance": tr.Distance}
			if tr.TransporterID != "" {
				e["TransId"] = tr.TransporterID
			}
			if tr.TransporterName != "" {
				e["TransName"] = tr.TransporterName
			}
			if tr.VehicleNo != "" {
				e["TransMode"] = firstNonEmpty(tr.Mode, "1")
				e["VehNo"] = tr.VehicleNo
				e["VehType"] = firstNonEmpty(tr.VehicleType, "R")
			}
			if tr.DocNo != "" {
				e["TransDocNo"] = tr.DocNo
				e["TransDocDt"] = ddmmyyyy(tr.DocDate, "/")
			}
			doc["EwbDtls"] = e
		}
		out = append(out, doc)
	}
	return out
}

/* ---------------- Tally ---------------- */

type tEntry struct {
	Ledger string
	Amt    float64 // Tally sign: debit negative, credit positive
	Bills  []tBill
}
type tBill struct {
	Name, Type string
	Amt        float64
}

func ledgerNames(c *Client) map[string]string {
	t := c.Tally
	d := func(v, def string) string { return firstNonEmpty(strings.TrimSpace(v), def) }
	return map[string]string{"sales": d(t.Sales, "Sales"), "purchase": d(t.Purchase, "Purchase"),
		"oi": d(t.OutIGST, "Output IGST"), "oc": d(t.OutCGST, "Output CGST"), "os": d(t.OutSGST, "Output SGST"),
		"ii": d(t.InIGST, "Input IGST"), "ic": d(t.InCGST, "Input CGST"), "is": d(t.InSGST, "Input SGST"),
		"cess": d(t.Cess, "GST Cess"), "round": d(t.RoundOff, "Round Off"), "other": d(t.Other, "Freight & Other Charges"),
		"bank": d(t.Bank, "Bank Account"), "cash": d(t.Cash, "Cash"), "tds": d(t.TDS, "TDS Receivable")}
}

func (a *App) partyLedger(v *Voucher) string {
	if p := a.st.Parties[v.PartyID]; p != nil && p.TallyLedger != "" {
		return p.TallyLedger
	}
	return v.BillTo.Name
}

func (a *App) tallyEntries(c *Client, v *Voucher) (string, []tEntry) {
	L := ledgerNames(c)
	party := a.partyLedger(v)
	t := v.Totals
	var e []tEntry
	add := func(l string, amt float64) {
		if math.Abs(amt) >= 0.005 {
			e = append(e, tEntry{Ledger: l, Amt: r2(amt)})
		}
	}
	// amounts of the "main" side (sales/purchase ledgers), rate-wise if configured
	base := func(name string, s float64) {
		if !c.Tally.RateWise {
			add(name, s*t.Taxable)
			return
		}
		byRate := map[float64]float64{}
		var rates []float64
		for _, l := range v.Lines {
			if _, ok := byRate[l.GSTRate]; !ok {
				rates = append(rates, l.GSTRate)
			}
			byRate[l.GSTRate] += l.Taxable
		}
		sort.Float64s(rates)
		for _, rt := range rates {
			add(fmt.Sprintf("%s @%g%%", name, rt), s*byRate[rt])
		}
	}
	vchType := map[string]string{"INV": "Sales", "PUR": "Purchase", "CN": "Credit Note", "DN": "Debit Note", "RCPT": "Receipt", "PYMT": "Payment"}[v.Type]
	switch v.Type {
	case "INV", "DN": // party Dr, income & output tax Cr
		e = append(e, tEntry{Ledger: party, Amt: -t.Total, Bills: []tBill{{v.No, "New Ref", -t.Total}}})
		if v.Type == "DN" && v.OrigNo != "" {
			e[0].Bills = []tBill{{v.OrigNo, "Agst Ref", -t.Total}}
		}
		base(L["sales"], 1)
		add(L["oi"], t.IGST)
		add(L["oc"], t.CGST)
		add(L["os"], t.SGST)
		add(L["cess"], t.Cess)
		add(L["other"], t.Other)
		add(L["round"], t.RoundOff)
	case "CN": // party Cr, sales & output tax Dr
		bt := "New Ref"
		ref := v.No
		if v.OrigNo != "" {
			bt, ref = "Agst Ref", v.OrigNo
		}
		e = append(e, tEntry{Ledger: party, Amt: t.Total, Bills: []tBill{{ref, bt, t.Total}}})
		base(L["sales"], -1)
		add(L["oi"], -t.IGST)
		add(L["oc"], -t.CGST)
		add(L["os"], -t.SGST)
		add(L["cess"], -t.Cess)
		add(L["other"], -t.Other)
		add(L["round"], -t.RoundOff)
	case "PUR": // party Cr, purchase & input tax Dr
		e = append(e, tEntry{Ledger: party, Amt: t.Total, Bills: []tBill{{firstNonEmpty(v.SupplierInvNo, v.No), "New Ref", t.Total}}})
		base(L["purchase"], -1)
		add(L["ii"], -t.IGST)
		add(L["ic"], -t.CGST)
		add(L["is"], -t.SGST)
		add(L["cess"], -t.Cess)
		add(L["other"], -t.Other)
		add(L["round"], -t.RoundOff)
	case "RCPT", "PYMT":
		bank := firstNonEmpty(v.BankLedger, L["bank"])
		if strings.EqualFold(v.PayMode, "Cash") {
			bank = firstNonEmpty(v.BankLedger, L["cash"])
		}
		s := 1.0 // receipt: party Cr (+), bank Dr (-)
		if v.Type == "PYMT" {
			s = -1
		}
		gross := r2(v.Amount + v.TDS)
		pe := tEntry{Ledger: party, Amt: s * gross}
		left := gross
		for _, al := range v.Allocs {
			if al.Amount > 0 {
				pe.Bills = append(pe.Bills, tBill{al.No, "Agst Ref", s * al.Amount})
				left -= al.Amount
			}
		}
		if r2(left) > 0 {
			pe.Bills = append(pe.Bills, tBill{v.No, "On Account", s * r2(left)})
		}
		e = append(e, pe)
		add(bank, -s*v.Amount)
		if v.TDS != 0 {
			add(L["tds"], -s*v.TDS)
		}
	}
	return vchType, e
}

func xe(s string) string { return xmlEsc(s) }

func (a *App) tallyXML(c *Client, list []*Voucher, withLedgers bool) string {
	sm := a.st.stateMap()
	sname := func(code string) string {
		if s := sm[code]; s != nil {
			return s.Name
		}
		return ""
	}
	var b strings.Builder
	b.WriteString("<ENVELOPE>\n<HEADER><TALLYREQUEST>Import Data</TALLYREQUEST></HEADER>\n<BODY><IMPORTDATA>\n<REQUESTDESC><REPORTNAME>All Masters</REPORTNAME><STATICVARIABLES><SVCURRENTCOMPANY>" +
		xe(firstNonEmpty(c.Tally.Company, c.Name)) + "</SVCURRENTCOMPANY></STATICVARIABLES></REQUESTDESC>\n<REQUESTDATA>\n")
	if withLedgers {
		done := map[string]bool{}
		for _, v := range list {
			led := a.partyLedger(v)
			if done[led] || v.BillTo.Name == "" {
				continue
			}
			done[led] = true
			parent := "Sundry Debtors"
			if v.Type == "PUR" || v.Type == "PYMT" {
				parent = "Sundry Creditors"
			}
			ad := v.BillTo
			reg := "Regular"
			if ad.GSTIN == "" {
				reg = "Unregistered/Consumer"
			}
			b.WriteString(`<TALLYMESSAGE xmlns:UDF="TallyUDF"><LEDGER NAME="` + xe(led) + `" ACTION="Create">`)
			b.WriteString("<NAME.LIST><NAME>" + xe(led) + "</NAME></NAME.LIST><PARENT>" + parent + "</PARENT><ISBILLWISEON>Yes</ISBILLWISEON>")
			b.WriteString("<ADDRESS.LIST TYPE=\"String\">")
			for _, ln := range []string{ad.Addr1, ad.Addr2, strings.TrimSpace(ad.City + " " + ad.Pin)} {
				if ln != "" {
					b.WriteString("<ADDRESS>" + xe(ln) + "</ADDRESS>")
				}
			}
			b.WriteString("</ADDRESS.LIST><COUNTRYNAME>India</COUNTRYNAME><LEDSTATENAME>" + xe(sname(ad.StateCode)) + "</LEDSTATENAME><PINCODE>" + xe(ad.Pin) + "</PINCODE>")
			b.WriteString("<GSTREGISTRATIONTYPE>" + reg + "</GSTREGISTRATIONTYPE>")
			if ad.GSTIN != "" {
				b.WriteString("<PARTYGSTIN>" + xe(ad.GSTIN) + "</PARTYGSTIN>")
			}
			b.WriteString("</LEDGER></TALLYMESSAGE>\n")
		}
	}
	for _, v := range list {
		vt, entries := a.tallyEntries(c, v)
		d := strings.ReplaceAll(v.Date, "-", "")
		b.WriteString(`<TALLYMESSAGE xmlns:UDF="TallyUDF"><VOUCHER REMOTEID="MB-` + v.ID + `" VCHTYPE="` + vt + `" ACTION="Create" OBJVIEW="Accounting Voucher View">`)
		b.WriteString("<DATE>" + d + "</DATE><EFFECTIVEDATE>" + d + "</EFFECTIVEDATE><VOUCHERTYPENAME>" + vt + "</VOUCHERTYPENAME><VOUCHERNUMBER>" + xe(v.No) + "</VOUCHERNUMBER>")
		b.WriteString("<PERSISTEDVIEW>Accounting Voucher View</PERSISTEDVIEW><PARTYLEDGERNAME>" + xe(a.partyLedger(v)) + "</PARTYLEDGERNAME>")
		if isGoodsVoucher(v.Type) {
			b.WriteString("<PARTYNAME>" + xe(v.BillTo.Name) + "</PARTYNAME><BASICBUYERNAME>" + xe(v.BillTo.Name) + "</BASICBUYERNAME>")
			if v.BillTo.GSTIN != "" {
				b.WriteString("<PARTYGSTIN>" + xe(v.BillTo.GSTIN) + "</PARTYGSTIN>")
			}
			b.WriteString("<STATENAME>" + xe(sname(v.BillTo.StateCode)) + "</STATENAME><PLACEOFSUPPLY>" + xe(sname(v.POS)) + "</PLACEOFSUPPLY><COUNTRYOFRESIDENCE>India</COUNTRYOFRESIDENCE>")
			b.WriteString("<GSTREGISTRATIONTYPE>" + map[bool]string{true: "Regular", false: "Unregistered/Consumer"}[v.BillTo.GSTIN != ""] + "</GSTREGISTRATIONTYPE>")
			if !v.ShipSame && v.ShipTo.Name != "" {
				b.WriteString("<CONSIGNEEGSTIN>" + xe(v.ShipTo.GSTIN) + "</CONSIGNEEGSTIN><BASICSHIPPEDBY>" + xe(v.DispatchedThrough) + "</BASICSHIPPEDBY>")
			}
			if v.Type == "PUR" {
				b.WriteString("<REFERENCE>" + xe(v.SupplierInvNo) + "</REFERENCE><REFERENCEDATE>" + strings.ReplaceAll(v.SupplierInvDate, "-", "") + "</REFERENCEDATE>")
			} else if v.OrigNo != "" {
				b.WriteString("<REFERENCE>" + xe(v.OrigNo) + "</REFERENCE><REFERENCEDATE>" + strings.ReplaceAll(v.OrigDate, "-", "") + "</REFERENCEDATE>")
			}
			if v.BuyerOrderNo != "" {
				b.WriteString("<BASICPURCHASEORDERNO>" + xe(v.BuyerOrderNo) + "</BASICPURCHASEORDERNO>")
			}
			if v.Transport.VehicleNo != "" {
				b.WriteString("<BASICSHIPVESSELNO>" + xe(v.Transport.VehicleNo) + "</BASICSHIPVESSELNO>")
			}
			if v.Destination != "" {
				b.WriteString("<BASICFINALDESTINATION>" + xe(v.Destination) + "</BASICFINALDESTINATION>")
			}
		}
		narr := v.Narration
		if v.EwbNo != "" {
			narr = strings.TrimSpace(narr + " EWB " + v.EwbNo)
		}
		if v.InstrNo != "" {
			narr = strings.TrimSpace(narr + " " + v.PayMode + " " + v.InstrNo)
		}
		b.WriteString("<NARRATION>" + xe(narr) + "</NARRATION><ISINVOICE>No</ISINVOICE>")
		for _, en := range entries {
			pos := map[bool]string{true: "Yes", false: "No"}[en.Amt < 0]
			b.WriteString("<ALLLEDGERENTRIES.LIST><LEDGERNAME>" + xe(en.Ledger) + "</LEDGERNAME><ISDEEMEDPOSITIVE>" + pos + "</ISDEEMEDPOSITIVE><AMOUNT>" + fmtNum(en.Amt) + "</AMOUNT>")
			for _, bl := range en.Bills {
				b.WriteString("<BILLALLOCATIONS.LIST><NAME>" + xe(bl.Name) + "</NAME><BILLTYPE>" + bl.Type + "</BILLTYPE><AMOUNT>" + fmtNum(bl.Amt) + "</AMOUNT></BILLALLOCATIONS.LIST>")
			}
			b.WriteString("</ALLLEDGERENTRIES.LIST>")
		}
		b.WriteString("</VOUCHER></TALLYMESSAGE>\n")
	}
	b.WriteString("</REQUESTDATA>\n</IMPORTDATA></BODY>\n</ENVELOPE>\n")
	return b.String()
}

// tallyJSON mirrors the XML in TallyPrime's native JSON (JSONEx) shape, for TallyPrime 7.0+.
func (a *App) tallyJSON(c *Client, list []*Voucher, withLedgers bool) map[string]any {
	sm := a.st.stateMap()
	sname := func(code string) string {
		if s := sm[code]; s != nil {
			return s.Name
		}
		return ""
	}
	msgs := []map[string]any{}
	if withLedgers {
		done := map[string]bool{}
		for _, v := range list {
			led := a.partyLedger(v)
			if done[led] || v.BillTo.Name == "" {
				continue
			}
			done[led] = true
			parent := "Sundry Debtors"
			if v.Type == "PUR" || v.Type == "PYMT" {
				parent = "Sundry Creditors"
			}
			ad := v.BillTo
			m := map[string]any{"metadata": map[string]any{"type": "Ledger", "name": led, "action": "Create"},
				"name": led, "parent": parent, "isbillwiseon": true, "countryname": "India", "ledstatename": sname(ad.StateCode), "pincode": ad.Pin,
				"address":             []string{ad.Addr1, ad.Addr2, strings.TrimSpace(ad.City + " " + ad.Pin)},
				"gstregistrationtype": map[bool]string{true: "Regular", false: "Unregistered/Consumer"}[ad.GSTIN != ""]}
			if ad.GSTIN != "" {
				m["partygstin"] = ad.GSTIN
			}
			msgs = append(msgs, m)
		}
	}
	for _, v := range list {
		vt, entries := a.tallyEntries(c, v)
		d := strings.ReplaceAll(v.Date, "-", "")
		les := []map[string]any{}
		for _, en := range entries {
			le := map[string]any{"ledgername": en.Ledger, "isdeemedpositive": en.Amt < 0, "amount": r2(en.Amt)}
			if len(en.Bills) > 0 {
				var bl []map[string]any
				for _, x := range en.Bills {
					bl = append(bl, map[string]any{"name": x.Name, "billtype": x.Type, "amount": r2(x.Amt)})
				}
				le["billallocations"] = bl
			}
			les = append(les, le)
		}
		m := map[string]any{"metadata": map[string]any{"type": "Voucher", "remoteid": "MB-" + v.ID, "vchtype": vt, "action": "Create", "objview": "Accounting Voucher View"},
			"date": d, "effectivedate": d, "vouchertypename": vt, "vouchernumber": v.No, "persistedview": "Accounting Voucher View",
			"partyledgername": a.partyLedger(v), "narration": v.Narration, "isinvoice": false, "allledgerentries": les}
		if isGoodsVoucher(v.Type) {
			m["partyname"] = v.BillTo.Name
			m["partygstin"] = v.BillTo.GSTIN
			m["placeofsupply"] = sname(v.POS)
			m["statename"] = sname(v.BillTo.StateCode)
			if v.Type == "PUR" {
				m["reference"], m["referencedate"] = v.SupplierInvNo, strings.ReplaceAll(v.SupplierInvDate, "-", "")
			}
		}
		msgs = append(msgs, m)
	}
	return map[string]any{
		"static_variables": []map[string]any{{"name": "svVchImportFormat", "value": "jsonex"}, {"name": "svCurrentCompany", "value": firstNonEmpty(c.Tally.Company, c.Name)}},
		"tallymessage":     msgs,
	}
}
