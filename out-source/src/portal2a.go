package main

// GSTR-2A in full (1.20.0): every section of GSTR-2A read through the GSP (Sandbox GSTR-2A document API,
// one call; section by section when that is not available), kept with the month's filing record,
// shown on the GST month page and the GST e-ledgers page, and downloadable as Excel / PDF.
// The ledger read (Fetch in GST portal figures) also fills the GST e-ledgers page (credit and cash ledger).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

type a2Doc struct {
	Sec    string  `json:"sec"`             // B2B, B2BA, CDN, CDNA, ISD, ISDA, IMPG, IMPGSEZ, TDS, TDSA, TCS, ECOM, ECOMA
	CTIN   string  `json:"ctin,omitempty"`  // supplier / deductor / ISD / SEZ GSTIN
	Name   string  `json:"name,omitempty"`  // trade name when the portal gives it
	Kind   string  `json:"kind,omitempty"`  // INV | CN | DN | BOE | ISD | TDS | TCS
	No     string  `json:"no,omitempty"`    // document number
	Date   string  `json:"date,omitempty"`  // YYYY-MM-DD
	ONo    string  `json:"oNo,omitempty"`   // original number (amendments)
	ODate  string  `json:"oDate,omitempty"` // original date (amendments)
	Val    float64 `json:"val"`             // document value
	Txval  float64 `json:"txval"`           // taxable value
	Tax    tax4    `json:"tax"`
	Rate   string  `json:"rate,omitempty"`   // rates on the document
	POS    string  `json:"pos,omitempty"`    // place of supply
	Rev    string  `json:"rev,omitempty"`    // reverse charge Y/N
	InvTyp string  `json:"invTyp,omitempty"` // R, SEZWP, SEZWOP, DE, CBW …
	CFS    string  `json:"cfs,omitempty"`    // supplier filed GSTR-1 (Y/N)
	CFS3B  string  `json:"cfs3b,omitempty"`  // supplier filed GSTR-3B (Y/N)
	FilDt  string  `json:"filDt,omitempty"`  // supplier's GSTR-1 filing date
	FilPrd string  `json:"filPrd,omitempty"` // supplier's GSTR-1 period
	IRN    string  `json:"irn,omitempty"`
	Port   string  `json:"port,omitempty"` // import: port code
	Elig   string  `json:"elig,omitempty"` // ISD: ITC eligible
}

type a2Data struct {
	At     int64          `json:"at"`
	By     string         `json:"by"`
	Docs   []a2Doc        `json:"docs"`
	Counts map[string]int `json:"counts"`          // per section
	Notes  []string       `json:"notes,omitempty"` // sections that could not be read
	Via    string         `json:"via,omitempty"`   // document API | sections
}

var a2Sections = []string{"b2b", "b2ba", "cdn", "cdna", "isd", "isda", "impg", "impgsez", "tds", "tdsa", "tcs", "ecom", "ecoma"}

var a2SecNames = map[string]string{"B2B": "B2B invoices", "B2BA": "B2B amendments", "CDN": "Credit / debit notes", "CDNA": "Credit / debit note amendments",
	"ISD": "ISD credits", "ISDA": "ISD amendments", "IMPG": "Import of goods (BoE)", "IMPGSEZ": "Import from SEZ", "TDS": "TDS credits", "TDSA": "TDS amendments",
	"TCS": "TCS credits", "ECOM": "E-commerce supplies", "ECOMA": "E-commerce amendments"}

func secOrder(s string) int {
	for i, x := range a2Sections {
		if strings.EqualFold(x, s) {
			return i
		}
	}
	return 99
}

// a2Parse reads one GSTR-2A section (portal JSON) into documents.
func a2Parse(sec string, v any) []a2Doc {
	S := strings.ToUpper(sec)
	var out []a2Doc
	rates := func(itms []map[string]any) string {
		seen := map[string]bool{}
		var r []string
		for _, it := range itms {
			d := it
			if x, ok := it["itm_det"].(map[string]any); ok {
				d = x
			}
			if k := jstr(d, "rt"); k != "" && !seen[k] {
				seen[k] = true
				r = append(r, k+"%")
			}
		}
		return strings.Join(r, ", ")
	}
	direct := func(d map[string]any) (float64, tax4) {
		return jnum(d, "txval", "tax_val", "taxable_value", "amt", "amt_ded"), tax4{jnum(d, "iamt", "igst"), jnum(d, "camt", "cgst"), jnum(d, "samt", "sgst"), jnum(d, "csamt", "cess")}
	}
	doc := func(g, x map[string]any, kind string) a2Doc {
		d := a2Doc{Sec: S, Kind: kind, CTIN: jstr(g, "ctin", "stin", "gstin_ded", "gstin_ecom", "etin"), Name: jstr(g, "trdnm", "tradeName"),
			CFS: jstr(g, "cfs"), CFS3B: jstr(g, "cfs3b"), FilDt: ddmmyyyyToISO(jstr(g, "fldtr1", "dtcancel")), FilPrd: jstr(g, "flprdr1"),
			No: jstr(x, "inum", "nt_num", "docnum", "benum", "doc_num", "chnum"), Date: ddmmyyyyToISO(jstr(x, "idt", "nt_dt", "docdt", "bedt", "doc_dt", "dt")),
			ONo: jstr(x, "oinum", "ont_num", "odocnum", "obenum"), ODate: ddmmyyyyToISO(jstr(x, "oidt", "ont_dt", "odocdt", "obedt")),
			Val: jnum(x, "val", "doc_val", "bevalue"), POS: jstr(x, "pos"), Rev: jstr(x, "rchrg"), InvTyp: jstr(x, "inv_typ", "isd_docty"),
			IRN: jstr(x, "irn"), Port: jstr(x, "portcd"), Elig: jstr(x, "itc_elg")}
		if itms := jarr(x["itms"]); len(itms) > 0 {
			tx, t := itmsTax(itms, false)
			d.Txval, d.Tax, d.Rate = r2(tx), t, rates(itms)
		} else {
			d.Txval, d.Tax = direct(x)
			d.Txval = r2(d.Txval)
		}
		if d.Name == "" {
			d.Name = jstr(x, "trdnm")
		}
		if d.CTIN == "" {
			d.CTIN = jstr(x, "ctin", "stin", "sgstin")
		}
		if d.Val == 0 {
			d.Val = r2(d.Txval + d.Tax.sum())
		}
		return d
	}
	for _, g := range jarr(v) {
		switch {
		case g["inv"] != nil:
			for _, x := range jarr(g["inv"]) {
				out = append(out, doc(g, x, "INV"))
			}
		case g["nt"] != nil:
			for _, x := range jarr(g["nt"]) {
				k := "DN"
				if strings.EqualFold(jstr(x, "ntty"), "C") {
					k = "CN"
				}
				out = append(out, doc(g, x, k))
			}
		case g["doclist"] != nil:
			for _, x := range jarr(g["doclist"]) {
				k := "ISD"
				if strings.EqualFold(jstr(x, "isd_docty"), "ISDCN") {
					k = "CN"
				}
				out = append(out, doc(g, x, k))
			}
		case g["docs"] != nil:
			for _, x := range jarr(g["docs"]) {
				out = append(out, doc(g, x, map[bool]string{true: "BOE", false: "INV"}[strings.HasPrefix(S, "IMPG")]))
			}
		default: // one document per entry (IMPG, TDS, TCS)
			k := map[string]string{"IMPG": "BOE", "IMPGSEZ": "BOE", "TDS": "TDS", "TDSA": "TDS", "TCS": "TCS"}[S]
			out = append(out, doc(g, g, k))
		}
	}
	return out
}

// sign: credit notes reduce ITC.
func (d a2Doc) sign() float64 {
	if d.Kind == "CN" {
		return -1
	}
	return 1
}

// fetch2A reads all of GSTR-2A for the month and saves it (filing record + abstract summary).
func (a *App) fetch2A(c *Client, month, by string) (*portal2A, *a2Data, error) {
	y, m, _ := ymPath(month)
	D := &a2Data{At: now(), By: by, Counts: map[string]int{}}
	raw := map[string]any{}
	take := func(x map[string]any) {
		if dd, ok := x["data"].(map[string]any); ok && x["b2b"] == nil {
			x = dd
		}
		for _, sec := range a2Sections {
			if v, ok := x[sec]; ok {
				raw[sec] = v
				docs := a2Parse(sec, v)
				D.Docs = append(D.Docs, docs...)
				D.Counts[strings.ToUpper(sec)] += len(docs)
			}
		}
	}
	d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/gstr-2a/"+y+"/"+m, nil)
	var ge *gspError
	switch {
	case err == nil:
		take(inner(d))
		D.Via = "document API"
	case asGsp(err, &ge) && ge.Code == "NOSESSION":
		return nil, nil, err
	default: // section by section
		D.Via = "sections"
		for _, sec := range a2Sections {
			d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/gstr-2a/"+sec+"/"+y+"/"+m, nil)
			if err != nil {
				if asGsp(err, &ge) && ge.Code == "NOSESSION" {
					return nil, nil, err
				}
				if asGsp(err, &ge) && ge.HTTP == 200 && ge.Code != "" {
					continue // no documents in this section
				}
				if sec == "b2b" {
					return nil, nil, err
				}
				if sec != "isda" && sec != "tdsa" && sec != "ecom" && sec != "ecoma" { // not offered by every GSP
					D.Notes = append(D.Notes, strings.ToUpper(sec)+": "+trunc(err.Error(), 100))
				}
				continue
			}
			take(inner(d))
		}
	}
	sort.SliceStable(D.Docs, func(i, j int) bool {
		if a, b := secOrder(D.Docs[i].Sec), secOrder(D.Docs[j].Sec); a != b {
			return a < b
		}
		if D.Docs[i].CTIN != D.Docs[j].CTIN {
			return D.Docs[i].CTIN < D.Docs[j].CTIN
		}
		return D.Docs[i].Date < D.Docs[j].Date
	})
	// summary (as before: B2B + CDN, matched with the purchase book) + every section's count
	var recDocs []g2bInv
	A := &portal2A{At: now(), By: by, Notes: D.Notes}
	for _, x := range D.Docs {
		if x.Sec != "B2B" && x.Sec != "CDN" {
			continue
		}
		recDocs = append(recDocs, g2bInv{CTIN: x.CTIN, Name: x.Name, Kind: x.Kind, No: x.No, Date: x.Date, Val: x.Val, Txval: x.Txval, Tax: x.Tax, Rev: x.Rev})
		A.Count++
		A.Value += x.sign() * x.Txval
		for h := 0; h < 4; h++ {
			A.Tax[h] += x.sign() * x.Tax[h]
		}
	}
	A.Value = r2(A.Value)
	for h := 0; h < 4; h++ {
		A.Tax[h] = r2(A.Tax[h])
	}
	A.Secs = map[string]a2Sum{}
	for _, x := range D.Docs {
		s := A.Secs[x.Sec]
		s.N++
		s.Txval = r2(s.Txval + x.sign()*x.Txval)
		for h := 0; h < 4; h++ {
			s.Tax[h] = r2(s.Tax[h] + x.sign()*x.Tax[h])
		}
		A.Secs[x.Sec] = s
	}
	A.All = len(D.Docs)
	a.st.mu.Lock()
	rc := a.reconcile(c, month, recDocs)
	A.Counts = rc.Counts
	A.TaxDiff = r2(rc.Tax["portal"] - rc.Tax["books"])
	names := map[string]string{}
	for _, p := range a.st.Parties {
		if p.ClientID == c.ID && p.GSTIN != "" {
			names[strings.ToUpper(p.GSTIN)] = p.Name
		}
	}
	if f0 := a.st.FL[c.ID+"|"+month]; f0 != nil {
		for _, b := range f0.B2B {
			if b.Name != "" && names[strings.ToUpper(b.CTIN)] == "" {
				names[strings.ToUpper(b.CTIN)] = b.Name
			}
		}
	}
	for i := range D.Docs {
		if D.Docs[i].Name == "" {
			D.Docs[i].Name = names[strings.ToUpper(D.Docs[i].CTIN)]
		}
	}
	f := a.st.filing(c.ID, month)
	f.A2 = D
	f.log(by, "GSTR-2A", "download", fmt.Sprintf("%d documents (%s)", len(D.Docs), D.Via), true)
	wk, _ := a.st.gstWork(c.ID, month)
	if wk.Portal == nil {
		wk.Portal = &absPortal{}
	}
	wk.Portal.A2 = A
	a.st.GstWork[c.ID+"|"+month] = wk
	// the same data for GST reports (portal) › GSTR-2A
	if b, err := json.Marshal(raw); err == nil {
		a.st.PD[c.ID+"|"+month+"|2a"] = &portalDoc{At: now(), By: by, Note: strings.Join(D.Notes, "; "), Data: b}
		a.st.persist("portaldata")
	}
	a.st.persist("filing")
	a.st.persist("gstwork")
	a.st.mu.Unlock()
	return A, D, nil
}

type a2Sum struct {
	N     int     `json:"n"`
	Txval float64 `json:"txval"`
	Tax   tax4    `json:"tax"`
}

// POST /api/filing/g2a {client, month} – download GSTR-2A in full (GST month page)
func (a *App) filingG2A(w http.ResponseWriter, r *http.Request, u *User) {
	var in filIn
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	A, D, err := a.fetch2A(c, in.Month, u.Name)
	if err != nil {
		gspFail(w, err)
		return
	}
	a.audit(r, u, "gst.2a", c.Name, in.Month+" GSTR-2A downloaded ("+itoa(len(D.Docs))+" documents)")
	jsonOut(w, 200, map[string]any{"a2": A, "msg": a2Msg(A, D)})
}

func a2Msg(A *portal2A, D *a2Data) string {
	var parts []string
	keys := make([]string, 0, len(D.Counts))
	for k := range D.Counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return secOrder(keys[i]) < secOrder(keys[j]) })
	for _, k := range keys {
		if D.Counts[k] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", k, D.Counts[k]))
		}
	}
	s := fmt.Sprintf("GSTR-2A downloaded – %d document(s)", len(D.Docs))
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	s += fmt.Sprintf("; B2B + notes ITC ₹%s, %d matched with the purchase book.", inrFmt(A.Tax.sum()), A.Counts["matched"])
	if len(D.Notes) > 0 {
		s += " Not read: " + strings.Join(D.Notes, "; ")
	}
	return s
}

// GET /api/gstr2a?client&month=YYYY-MM | from&to (months) &fmt=json|xlsx|pdf&sec=
func (a *App) gstr2aOut(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid := q.Get("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	var months []string
	if mo := q.Get("month"); validMonth(mo) {
		months = []string{mo}
	} else if f, t := q.Get("from"), q.Get("to"); len(f) >= 7 && len(t) >= 7 {
		s, e := f[:7], t[:7]
		for mo := s; mo <= e && len(months) < 36; {
			months = append(months, mo)
			tm, err := time.Parse("2006-01", mo)
			if err != nil {
				break
			}
			mo = tm.AddDate(0, 1, 0).Format("2006-01")
		}
	}
	if len(months) == 0 {
		fail(w, 400, "Choose the month.")
		return
	}
	sec := strings.ToUpper(q.Get("sec"))
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	if c == nil {
		a.st.mu.RUnlock()
		fail(w, 404, "Client not found.")
		return
	}
	type mDocs struct {
		Month string  `json:"month"`
		At    int64   `json:"at"`
		By    string  `json:"by"`
		Docs  []a2Doc `json:"docs"`
	}
	var list []mDocs
	var fetched []string
	for _, mo := range months {
		f := a.st.FL[cid+"|"+mo]
		if f == nil || f.A2 == nil {
			continue
		}
		fetched = append(fetched, mo)
		md := mDocs{Month: mo, At: f.A2.At, By: f.A2.By}
		for _, d := range f.A2.Docs {
			if sec == "" || d.Sec == sec {
				md.Docs = append(md.Docs, d)
			}
		}
		list = append(list, md)
	}
	name, gstin, code := c.Name, c.GSTIN, firstNonEmpty(c.Code, c.Name)
	a.st.mu.RUnlock()
	fm := q.Get("fmt")
	if fm == "" || fm == "json" {
		jsonOut(w, 200, map[string]any{"months": list, "fetched": fetched, "secNames": a2SecNames})
		return
	}
	period := fmtMonth(months[0])
	if len(months) > 1 {
		period += " to " + fmtMonth(months[len(months)-1])
	}
	head := []string{"Month", "Section", "Supplier GSTIN", "Supplier", "Type", "Doc no", "Doc date", "Original no", "Original date", "Value", "Taxable", "IGST", "CGST", "SGST", "Cess", "Rates", "POS", "RCM", "GSTR-1 filed", "GSTR-3B filed", "Filed on", "IRN"}
	row := func(mo string, d a2Doc) []any {
		return []any{fmtMonth(mo), d.Sec, d.CTIN, d.Name, d.Kind, d.No, ddmmyyyy(d.Date, "-"), d.ONo, ddmmyyyy(d.ODate, "-"), d.Val, d.Txval, d.Tax[0], d.Tax[1], d.Tax[2], d.Tax[3],
			d.Rate, d.POS, d.Rev, d.CFS, d.CFS3B, ddmmyyyy(d.FilDt, "-"), d.IRN}
	}
	base := strings.NewReplacer("/", "-", " ", "_").Replace(code) + "_GSTR-2A_" + months[0]
	if len(months) > 1 {
		base += "_to_" + months[len(months)-1]
	}
	if fm == "xlsx" {
		// summary + one sheet with everything + one sheet per section
		sum := Sheet{Name: "Summary", Header: []string{"Month", "Section", "Documents", "Taxable", "IGST", "CGST", "SGST", "Cess", "Downloaded"}, Widths: []float64{12, 30, 11, 14, 12, 12, 12, 10, 22}}
		all := Sheet{Name: "All documents", Header: head, Widths: []float64{10, 9, 17, 26, 6, 16, 11, 14, 11, 13, 13, 11, 11, 11, 9, 12, 5, 5, 7, 7, 11, 30}}
		per := map[string]*Sheet{}
		var order []string
		for _, md := range list {
			ss := map[string]*a2Sum{}
			var so []string
			for _, d := range md.Docs {
				all.Rows = append(all.Rows, row(md.Month, d))
				if per[d.Sec] == nil {
					per[d.Sec] = &Sheet{Name: d.Sec, Header: head, Widths: all.Widths}
					order = append(order, d.Sec)
				}
				per[d.Sec].Rows = append(per[d.Sec].Rows, row(md.Month, d))
				if ss[d.Sec] == nil {
					ss[d.Sec] = &a2Sum{}
					so = append(so, d.Sec)
				}
				x := ss[d.Sec]
				x.N++
				x.Txval += d.sign() * d.Txval
				for h := 0; h < 4; h++ {
					x.Tax[h] += d.sign() * d.Tax[h]
				}
			}
			for _, s := range so {
				x := ss[s]
				sum.Rows = append(sum.Rows, []any{fmtMonth(md.Month), firstNonEmpty(a2SecNames[s], s), x.N, r2(x.Txval), r2(x.Tax[0]), r2(x.Tax[1]), r2(x.Tax[2]), r2(x.Tax[3]),
					time.UnixMilli(md.At).In(istZone()).Format("02-01-2006 15:04") + " · " + md.By})
			}
			if len(md.Docs) == 0 {
				sum.Rows = append(sum.Rows, []any{fmtMonth(md.Month), "No documents", 0, nil, nil, nil, nil, nil, time.UnixMilli(md.At).In(istZone()).Format("02-01-2006 15:04")})
			}
		}
		sort.SliceStable(order, func(i, j int) bool { return secOrder(order[i]) < secOrder(order[j]) })
		sheets := []Sheet{sum, all}
		for _, s := range order {
			sheets = append(sheets, *per[s])
		}
		var buf bytes.Buffer
		writeXLSX(&buf, xlTitled(sheets, code+" – GSTR-2A", fmtMonth(months[0])+map[bool]string{true: " to " + fmtMonth(months[len(months)-1]), false: ""}[len(months) > 1]+" · as read from the GST portal", "Prepared "+time.Now().In(istZone()).Format("02-01-2006 15:04")+" · Mukundha Billing"))
		sendFile(w, base+".xlsx", buf.Bytes())
		return
	}
	T := &tableOut{Title: name + " – GSTR-2A", Sub: gstin + " · " + period, Bold: map[int]bool{}, Landscape: true,
		Header: []string{"Sec", "Supplier GSTIN", "Supplier", "Type", "Doc no", "Date", "Taxable", "IGST", "CGST", "SGST", "Cess", "GSTR-1"},
		Widths: []float64{7, 17, 26, 5, 15, 10, 13, 11, 11, 11, 8, 6},
		Num:    []bool{false, false, false, false, false, false, true, true, true, true, true, false}}
	var tt float64
	var tx tax4
	n := 0
	for _, md := range list {
		if len(months) > 1 {
			T.Rows = append(T.Rows, []any{fmtMonth(md.Month)})
			T.Bold[len(T.Rows)-1] = true
		}
		for _, d := range md.Docs {
			T.Rows = append(T.Rows, []any{d.Sec, d.CTIN, d.Name, d.Kind, d.No, ddmmyyyy(d.Date, "-"), d.Txval, d.Tax[0], d.Tax[1], d.Tax[2], d.Tax[3], d.CFS})
			if d.Sec == "TDS" || d.Sec == "TDSA" || d.Sec == "TCS" {
				continue // credited to the cash ledger, not ITC
			}
			tt += d.sign() * d.Txval
			for h := 0; h < 4; h++ {
				tx[h] += d.sign() * d.Tax[h]
			}
			n++
		}
	}
	T.Rows = append(T.Rows, []any{"", "", "Total ITC documents (" + itoa(n) + "; notes deducted; TDS / TCS not included)", "", "", "", r2(tt), r2(tx[0]), r2(tx[1]), r2(tx[2]), r2(tx[3]), ""})
	T.Bold[len(T.Rows)-1] = true
	sendFile(w, base+".pdf", pdfTable(T))
}

/* ---------------- ledgers read through the GSP → GST e-ledgers page ---------------- */

func ledgerHeads(t map[string]any, suffix string) tax4 {
	return tax4{jnum(t, "igst"+suffix), jnum(t, "cgst"+suffix), jnum(t, "sgst"+suffix), jnum(t, "cess"+suffix)}
}

// headTot: cash ledger head {tx, intr, pen, fee, oth, tot}
func headTot(t map[string]any, head string) float64 {
	if h, ok := t[head].(map[string]any); ok {
		if v := jnum(h, "tot"); v != 0 {
			return v
		}
		return jnum(h, "tx") + jnum(h, "intr") + jnum(h, "pen") + jnum(h, "fee") + jnum(h, "oth")
	}
	return jnum(t, head)
}

// itcRowsFromAPI: Electronic Credit Ledger transactions (itcLdgDtls.tr).
func itcRowsFromAPI(tr []map[string]any) []*ELRow {
	var out []*ELRow
	for _, t := range tr {
		e := &ELRow{Date: ddmmyyyyToISO(jstr(t, "dt")), Ref: jstr(t, "ref_no"), Period: jstr(t, "ret_period"), Desc: jstr(t, "desc"),
			Amt: ledgerHeads(t, "TaxAmt"), Bal: ledgerHeads(t, "TaxBal"), HasBal: true}
		e.Type = "Credit"
		if strings.EqualFold(jstr(t, "tr_typ"), "Dr") {
			e.Type = "Debit"
		}
		e.Total = r2(firstNZf(jnum(t, "totTrAmt", "tot_tr_amt"), e.Amt.sum()))
		e.BalTot = r2(firstNZf(jnum(t, "totRngBal", "tot_rng_bal"), e.Bal.sum()))
		out = append(out, e)
	}
	return out
}

// cashRowsFromAPI: Electronic Cash Ledger transactions (tr) – each head {tx, intr, pen, fee, oth, tot}.
func cashRowsFromAPI(tr []map[string]any) []*ELRow {
	var out []*ELRow
	for _, t := range tr {
		e := &ELRow{Date: ddmmyyyyToISO(jstr(t, "dt")), Ref: jstr(t, "ref_no"), Period: jstr(t, "ret_period"), Desc: jstr(t, "desc"),
			Amt: tax4{headTot(t, "igst"), headTot(t, "cgst"), headTot(t, "sgst"), headTot(t, "cess")},
			Bal: tax4{headTot(t, "igstbal"), headTot(t, "cgstbal"), headTot(t, "sgstbal"), headTot(t, "cessbal")}, HasBal: true}
		e.Type = "Credit"
		if strings.EqualFold(jstr(t, "tr_typ"), "Dr") {
			e.Type = "Debit"
		}
		e.Total = r2(firstNZf(jnum(t, "tot_tr_amt", "totTrAmt"), e.Amt.sum()))
		e.BalTot = r2(firstNZf(jnum(t, "tot_rng_bal", "totRngBal"), e.Bal.sum()))
		out = append(out, e)
	}
	return out
}

// ledgersToEL: keep the ledger transactions read through the GSP in the GST e-ledgers page.
func (a *App) ledgersToEL(cid string, itc, cash []*ELRow, by string) (int, int) {
	if len(itc) == 0 && len(cash) == 0 {
		return 0, 0
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	n1, n2 := 0, 0
	if len(itc) > 0 {
		n1, _, _ = a.elMerge(cid, "credit", itc, "merge", "GST portal (GSP)", by)
	}
	if len(cash) > 0 {
		n2, _, _ = a.elMerge(cid, "cash", cash, "merge", "GST portal (GSP)", by)
	}
	a.st.persist("eledgers")
	return n1, n2
}

func noGstSession(err error) bool {
	var ge *gspError
	return asGsp(err, &ge) && ge.Code == "NOSESSION"
}

// POST /api/eledger/fetch {client, from, to} – Electronic Credit and Cash Ledger for the period, read through the GSP.
func (a *App) elFetch(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, From, To string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.gspClient(w, u, in.Client)
	if c == nil {
		return
	}
	f, e1 := time.Parse("2006-01-02", in.From)
	t, e2 := time.Parse("2006-01-02", in.To)
	if e1 != nil || e2 != nil || t.Before(f) {
		fail(w, 400, "Choose the period.")
		return
	}
	if today := time.Now().In(istZone()); t.After(today) {
		t = today
	}
	if f.After(t) {
		fail(w, 400, "The period starts in the future.")
		return
	}
	var itc, cash []*ELRow
	var notes []string
	d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/ledgers/itc?from="+dmy(f)+"&to="+dmy(t), nil)
	if err != nil {
		if noGstSession(err) {
			gspFail(w, err)
			return
		}
		notes = append(notes, "Credit ledger: "+trunc(err.Error(), 120))
	} else {
		x := inner(d)
		if dd, ok := x["data"].(map[string]any); ok {
			x = dd
		}
		ld, _ := x["itcLdgDtls"].(map[string]any)
		if ld == nil {
			ld = x
		}
		itc = itcRowsFromAPI(jarr(ld["tr"]))
	}
	d, err = a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/ledgers/cash?from="+dmy(f)+"&to="+dmy(t), nil)
	if err != nil {
		if noGstSession(err) {
			gspFail(w, err)
			return
		}
		notes = append(notes, "Cash ledger: "+trunc(err.Error(), 120))
	} else {
		x := inner(d)
		if dd, ok := x["data"].(map[string]any); ok {
			x = dd
		}
		if cd, ok := x["cashLdgDtls"].(map[string]any); ok {
			x = cd
		}
		cash = cashRowsFromAPI(jarr(x["tr"]))
	}
	if len(notes) == 2 {
		fail(w, 502, strings.Join(notes, " · "))
		return
	}
	n1, n2 := a.ledgersToEL(c.ID, itc, cash, u.Name)
	a.audit(r, u, "eledger.fetch", c.Name, fmt.Sprintf("%s to %s: credit %d new of %d, cash %d new of %d", in.From, in.To, n1, len(itc), n2, len(cash)))
	msg := fmt.Sprintf("Read from the GST portal (%s to %s): credit ledger %d entr(ies), %d new · cash ledger %d entr(ies), %d new.", f.Format("02-01-2006"), t.Format("02-01-2006"), len(itc), n1, len(cash), n2)
	if len(notes) > 0 {
		msg += " " + strings.Join(notes, " · ")
	}
	jsonOut(w, 200, map[string]any{"ok": true, "msg": msg})
}
