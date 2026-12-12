package main

// Books ⇄ returns (1.6.0)
//
//   1. Choose what goes to filing: every sales invoice, credit / debit note and purchase of the month is
//      included by default; a document can be held back, and a held (or late-entered) document from an
//      earlier month can be reported in this month's return.            GET/POST /api/filing/select
//   2. After GSTR-1 is filed: the filed data is read back from the GST portal, compared document by
//      document with the books, and the month's sales / notes are locked (FiledIn). Purchases are locked
//      when GSTR-3B is filed.                                           POST /api/filing/g1sync, /unlock
//   3. Abstract page: credit ledger, GSTR-1 (as on the portal), GSTR-2A and GSTR-2B per client-month,
//      plus filing status counts.                                       POST /api/gstabs/portal

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

/* ---------------- 1. what goes to filing ---------------- */

type selDoc struct {
	ID       string  `json:"id"`
	Type     string  `json:"type"`
	No       string  `json:"no"`
	Date     string  `json:"date"`
	Party    string  `json:"party"`
	GSTIN    string  `json:"gstin,omitempty"`
	Taxable  float64 `json:"taxable"`
	Tax      float64 `json:"tax"`
	Total    float64 `json:"total"`
	Period   string  `json:"period"` // where it goes now ("" = held)
	State    string  `json:"state"`  // in | held | later | filed | pending (earlier month, not filed)
	FiledIn  string  `json:"filedIn,omitempty"`
	Match    string  `json:"match,omitempty"` // comparison with the filed return
	Errors   int     `json:"errors,omitempty"`
	B2CSumm  bool    `json:"b2cSumm,omitempty"`
	Cancel   bool    `json:"cancelled,omitempty"`
	ReturnOf string  `json:"returnOf"` // GSTR-1 | GSTR-3B
	Reason   string  `json:"reason,omitempty"`
	ARN      string  `json:"arn,omitempty"`
}

// gstState: where a sales / note / purchase document stands for its GST return (shown in the voucher lists).
type gstState struct {
	State  string `json:"state"`            // filed | due | held | later | pending
	Period string `json:"period,omitempty"` // return month
	Return string `json:"return"`           // GSTR-1 | GSTR-3B
	ARN    string `json:"arn,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (s *Store) gstStateOf(v *Voucher) *gstState {
	if !selType(v.Type) || len(v.Date) < 7 || v.Status == "cancelled" && v.FiledIn == "" {
		return nil
	}
	g := &gstState{Return: map[bool]string{true: "GSTR-3B", false: "GSTR-1"}[v.Type == "PUR"], ARN: v.FiledARN, Reason: v.HoldReason}
	p := v.period()
	switch {
	case v.FiledIn != "":
		g.State, g.Period = "filed", v.FiledIn
	case p == "":
		g.State = "held"
	case s.filedFor(v.ClientID, p, v.Type):
		g.State, g.Period = "pending", p // that month's return is already filed – choose a later month
	case p > v.Date[:7]:
		g.State, g.Period = "later", p
	default:
		g.State, g.Period = "due", p
	}
	return g
}

// filedFor: is the return that a document of this kind belongs to already filed for the period?
func (s *Store) filedFor(cid, period, typ string) bool {
	f := s.FL[cid+"|"+period]
	if f == nil {
		return false
	}
	if typ == "PUR" {
		return f.G3.Stage == "filed"
	}
	return f.G1.Stage == "filed"
}

func selType(t string) bool { return t == "INV" || t == "CN" || t == "DN" || t == "PUR" }

// selDocs: documents shown on the selection list of a month (caller holds the lock).
func (s *Store) selDocs(c *Client, month string) []selDoc {
	var out []selDoc
	for _, v := range s.vouchersOf(c.ID) {
		if !selType(v.Type) || v.Date > monthEnd(month) || len(v.Date) < 7 {
			continue
		}
		p := v.period()
		own := v.Date[:7] == month
		st := ""
		switch {
		case v.FiledIn == month:
			st = "filed"
		case v.FiledIn != "":
			continue
		case p == month:
			st = "in"
		case own && p == "":
			st = "held"
		case own && p > month:
			st = "later"
		case !own && p == "": // held in an earlier month
			st = "pending"
		case !own && p < month && !s.filedFor(c.ID, p, v.Type): // earlier month, its return not filed yet – stays there
			continue
		case !own && p < month: // entered after that month's return was filed
			st = "pending"
		default:
			continue
		}
		if v.Status == "cancelled" && st != "filed" && st != "in" {
			continue
		}
		d := selDoc{ID: v.ID, Type: v.Type, No: v.No, Date: v.Date, Party: v.BillTo.Name, GSTIN: v.BillTo.GSTIN, Taxable: r2(v.Totals.Taxable),
			Tax: r2(v.Totals.IGST + v.Totals.CGST + v.Totals.SGST + v.Totals.Cess), Total: r2(v.Totals.Total), Period: p, State: st,
			FiledIn: v.FiledIn, Match: v.FiledMatch, Errors: v.ErrCount, B2CSumm: v.Consolidated, Cancel: v.Status == "cancelled", ReturnOf: "GSTR-1",
			Reason: v.HoldReason, ARN: v.FiledARN}
		if v.Type == "PUR" {
			d.ReturnOf = "GSTR-3B"
			if v.SupplierInvNo != "" {
				d.No = v.SupplierInvNo
			}
		}
		out = append(out, d)
	}
	return out
}

type selCount struct {
	In, Held, Later, Pending, Filed int
	InTax                           float64
}

func selCounts(docs []selDoc) map[string]*selCount {
	out := map[string]*selCount{"INV": {}, "CN": {}, "DN": {}, "PUR": {}}
	for _, d := range docs {
		x := out[d.Type]
		switch d.State {
		case "in":
			x.In++
			x.InTax += d.Tax
		case "held":
			x.Held++
		case "later":
			x.Later++
		case "pending":
			x.Pending++
		case "filed":
			x.Filed++
		}
	}
	for _, x := range out {
		x.InTax = r2(x.InTax)
	}
	return out
}

// GET /api/filing/select?client=&month=
func (a *App) filingSelGet(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	c := a.filingClient(w, u, q.Get("client"), q.Get("month"))
	if c == nil {
		return
	}
	month := q.Get("month")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	docs := a.st.selDocs(c, month)
	f := a.st.FL[c.ID+"|"+month]
	var g1, g3 string
	if f != nil {
		g1, g3 = f.G1.Stage, f.G3.Stage
	}
	jsonOut(w, 200, map[string]any{"docs": docs, "counts": selCounts(docs), "g1": g1, "g3": g3, "month": month})
}

// POST /api/filing/select {client, month, include:[ids], hold:[ids], later:{id:"YYYY-MM"}}
func (a *App) filingSelPost(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month, Reason string
		Include, Hold         []string
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	var bad []string
	changed := 0
	apply := func(id string, include bool) {
		v := a.st.Vouchers[id]
		if v == nil || v.ClientID != c.ID || !selType(v.Type) {
			return
		}
		name := voucherTitles[v.Type] + " " + v.No
		if v.FiledIn != "" {
			bad = append(bad, name+": already filed ("+fmtMonth(v.FiledIn)+")")
			return
		}
		if v.Date > monthEnd(in.Month) {
			bad = append(bad, name+": dated after "+fmtMonth(in.Month))
			return
		}
		if a.st.filedFor(c.ID, in.Month, v.Type) {
			bad = append(bad, name+": the "+map[bool]string{true: "GSTR-3B", false: "GSTR-1"}[v.Type == "PUR"]+" of "+fmtMonth(in.Month)+" is already filed")
			return
		}
		own := v.Date[:7] == in.Month
		oh, of := v.Hold, v.FileIn
		if include {
			v.HoldReason = ""
			if own {
				v.Hold, v.FileIn = false, ""
			} else {
				v.Hold, v.FileIn = true, in.Month // held in its own month, reported now
			}
		} else {
			if !own && v.period() != in.Month {
				return // not in this month anyway
			}
			v.Hold, v.FileIn = true, ""
			if r := strings.TrimSpace(in.Reason); r != "" {
				if len(r) > 200 {
					r = r[:200]
				}
				v.HoldReason = r
			}
		}
		if oh != v.Hold || of != v.FileIn {
			changed++
			v.UpdatedBy, v.UpdatedAt = u.Name, now()
		}
	}
	for _, id := range in.Include {
		apply(id, true)
	}
	for _, id := range in.Hold {
		apply(id, false)
	}
	if changed > 0 {
		a.st.persist("vouchers")
		f := a.st.filing(c.ID, in.Month)
		f.log(u.Name, "Books", "select", fmt.Sprintf("%d document(s) included, %d held back", len(in.Include), len(in.Hold)), true)
		a.st.persist("filing")
		a.audit(r, u, "gst.select", c.Name, fmt.Sprintf("%s: %d included, %d held back", in.Month, len(in.Include), len(in.Hold)))
	}
	docs := a.st.selDocs(c, in.Month)
	jsonOut(w, 200, map[string]any{"changed": changed, "refused": bad, "docs": docs, "counts": selCounts(docs)})
}

/* ---------------- 2. lock filed documents ---------------- */

// lockFiled: lock the documents of a filed return (caller holds the lock). ret: g1 | g3.
func (s *Store) lockFiled(c *Client, month, ret, arn string) int {
	n := 0
	for _, v := range s.Vouchers {
		if v.ClientID != c.ID || v.FiledIn != "" || v.period() != month {
			continue
		}
		if (ret == "g1" && !isOutward(v.Type)) || (ret == "g3" && v.Type != "PUR") {
			continue
		}
		v.FiledIn, v.FiledOn, v.FiledARN = month, now(), arn
		n++
	}
	if ret == "g3" { // purchases: the 2B reconciliation result is the comparison
		if f := s.FL[c.ID+"|"+month]; f != nil && f.Recon != nil {
			lab := map[string]string{"matched": "matched with GSTR-2B", "value": "tax differs from GSTR-2B", "date": "date differs from GSTR-2B", "books": "not in GSTR-2B"}
			for _, rw := range f.Recon.Rows {
				if v := s.Vouchers[rw.VID]; v != nil && v.FiledIn == month {
					v.FiledMatch = firstNonEmpty(lab[rw.Status], rw.Status)
				}
			}
		}
	}
	if n > 0 {
		s.persist("vouchers")
	}
	return n
}

// POST /api/filing/unlock {client, month, ids:[…] (empty = all of the month), ret, reason} – admin only
func (a *App) filingUnlock(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month, Ret, Reason string
		IDs                        []string
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	if u.Role != "admin" {
		fail(w, 403, "Only the admin can unlock filed documents.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Give a reason for unlocking.")
		return
	}
	want := map[string]bool{}
	for _, id := range in.IDs {
		want[id] = true
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	n := 0
	for _, v := range a.st.Vouchers {
		if v.ClientID != c.ID || v.FiledIn != in.Month || (len(want) > 0 && !want[v.ID]) {
			continue
		}
		if in.Ret == "g1" && !isOutward(v.Type) || in.Ret == "g3" && v.Type != "PUR" {
			continue
		}
		v.FiledIn, v.FiledOn, v.FiledARN, v.FiledMatch = "", 0, "", ""
		if v.Date[:7] != in.Month { // keep it in the period it was filed in
			v.Hold, v.FileIn = true, in.Month
		}
		n++
	}
	a.st.persist("vouchers")
	a.st.filing(c.ID, in.Month).log(u.Name, "Books", "unlock", fmt.Sprintf("%d document(s) unlocked – %s", n, in.Reason), true)
	a.st.persist("filing")
	a.audit(r, u, "gst.unlock", c.Name, fmt.Sprintf("%s: %d filed document(s) unlocked – %s", in.Month, n, in.Reason))
	jsonOut(w, 200, map[string]any{"unlocked": n})
}

/* ---------------- GSTR-1 as on the GST portal ---------------- */

var g1PortalSecs = []string{"b2b", "b2cl", "b2cs", "cdnr", "cdnur", "exp", "nil", "hsn"}

// g1Portal: the GSTR-1 sections of a month as saved / filed on the GST portal, in GSTN JSON form.
func (a *App) g1Portal(c *Client, month string) (map[string]any, []string, error) {
	y, m, fp := ymPath(month)
	out := map[string]any{"gstin": c.GSTIN, "fp": fp}
	var notes []string
	got := 0
	for _, sec := range g1PortalSecs {
		d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/gstr-1/"+sec+"/"+y+"/"+m, nil)
		if err != nil {
			var ge *gspError
			if asGsp(err, &ge) && ge.Code != "" && ge.Code != "NOSESSION" && ge.HTTP == 200 { // "no invoices found" and the like
				continue
			}
			if got == 0 && sec == "b2b" {
				return nil, nil, err
			}
			notes = append(notes, strings.ToUpper(sec)+": "+trunc(err.Error(), 120))
			continue
		}
		x := inner(d)
		if v, ok := x[sec]; ok {
			out[sec] = v
			got++
		}
	}
	return out, notes, nil
}

// g1DocKeys: document-level view of a GSTR-1 (books payload or portal data).
type g1Doc struct {
	Sec, Key, No, Date, CTIN string
	Val, Txval               float64
	Tax                      float64
	Sign                     float64 // -1 for credit notes
}

func g1Docs(p map[string]any) map[string]*g1Doc {
	out := map[string]*g1Doc{}
	add := func(sec, ctin, no, dt string, val float64, itms []map[string]any, sign float64) {
		tx, t := itmsTax(itms, false)
		k := sec + "|" + strings.ToUpper(ctin) + "|" + invKey(no)
		out[k] = &g1Doc{Sec: sec, Key: k, No: no, Date: dt, CTIN: ctin, Val: r2(val), Txval: r2(tx), Tax: r2(t.sum()), Sign: sign}
	}
	nsign := func(n map[string]any) float64 {
		if strings.ToUpper(jstr(n, "ntty")) == "C" {
			return -1
		}
		return 1
	}
	for _, g := range jarr(p["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			add("b2b", jstr(g, "ctin"), jstr(inv, "inum"), jstr(inv, "idt"), jnum(inv, "val"), jarr(inv["itms"]), 1)
		}
	}
	for _, g := range jarr(p["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			add("b2cl", "", jstr(inv, "inum"), jstr(inv, "idt"), jnum(inv, "val"), jarr(inv["itms"]), 1)
		}
	}
	for _, g := range jarr(p["exp"]) {
		for _, inv := range jarr(g["inv"]) {
			add("exp", "", jstr(inv, "inum"), jstr(inv, "idt"), jnum(inv, "val"), jarr(inv["itms"]), 1)
		}
	}
	for _, g := range jarr(p["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			add("cdnr", jstr(g, "ctin"), jstr(n, "nt_num"), jstr(n, "nt_dt"), jnum(n, "val"), jarr(n["itms"]), nsign(n))
		}
	}
	for _, n := range jarr(p["cdnur"]) {
		add("cdnur", "", jstr(n, "nt_num"), jstr(n, "nt_dt"), jnum(n, "val"), jarr(n["itms"]), nsign(n))
	}
	return out
}

func b2csTotal(p map[string]any) (txval, tax float64) {
	for _, x := range jarr(p["b2cs"]) {
		txval += jnum(x, "txval")
		tax += jnum(x, "iamt") + jnum(x, "camt") + jnum(x, "samt") + jnum(x, "csamt")
	}
	return r2(txval), r2(tax)
}

type g1SyncRow struct {
	Sec     string  `json:"sec"`
	No      string  `json:"no"`
	Date    string  `json:"date"`
	CTIN    string  `json:"ctin,omitempty"`
	BookVal float64 `json:"bookVal"`
	PortVal float64 `json:"portVal"`
	BookTax float64 `json:"bookTax"`
	PortTax float64 `json:"portTax"`
	Status  string  `json:"status"` // matched | value | books | portal
	VID     string  `json:"vid,omitempty"`
	Type    string  `json:"type,omitempty"`
}

type g1Sync struct {
	At      int64          `json:"at"`
	By      string         `json:"by"`
	Filed   bool           `json:"filed"`
	Rows    []g1SyncRow    `json:"rows"`
	Counts  map[string]int `json:"counts"`
	B2CS    [4]float64     `json:"b2cs"` // books taxable, books tax, portal taxable, portal tax
	Locked  int            `json:"locked"`
	Notes   []string       `json:"notes,omitempty"`
	TaxBook float64        `json:"taxBook"`
	TaxPort float64        `json:"taxPort"`
}

// g1SyncRun: read GSTR-1 back from the portal, compare with the books, lock when filed.
func (a *App) g1SyncRun(c *Client, month, by string) (*g1Sync, error) {
	portal, notes, err := a.g1Portal(c, month)
	if err != nil {
		return nil, err
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	f := a.st.filing(c.ID, month)
	src := f.G1.Source
	f.G1.Source = "books"
	books, _, _ := a.g1Payload(c, month, f)
	f.G1.Source = src
	if b, err := json.Marshal(portal); err == nil { // keep it for reports / the GSTR-1 PDF
		a.st.PD[c.ID+"|"+month+"|g1"] = &portalDoc{At: now(), By: by, Data: b}
		a.st.persist("portaldata")
	}
	bd, pd := g1Docs(books), g1Docs(portal)
	res := &g1Sync{At: now(), By: by, Filed: f.G1.Stage == "filed", Counts: map[string]int{}, Notes: notes}
	// voucher of each book document
	vid := map[string]*Voucher{}
	for _, v := range a.st.Vouchers {
		if v.ClientID == c.ID && isOutward(v.Type) && v.period() == month && !v.Consolidated {
			vid[invKey(v.No)] = v
		}
	}
	keys := map[string]bool{}
	for k := range bd {
		keys[k] = true
	}
	for k := range pd {
		keys[k] = true
	}
	var kl []string
	for k := range keys {
		kl = append(kl, k)
	}
	sort.Strings(kl)
	match := map[string]string{} // voucher id -> result
	for _, k := range kl {
		b, p := bd[k], pd[k]
		row := g1SyncRow{}
		switch {
		case b != nil && p != nil:
			row = g1SyncRow{Sec: b.Sec, No: b.No, Date: b.Date, CTIN: b.CTIN, BookVal: b.Txval, PortVal: p.Txval, BookTax: b.Tax, PortTax: p.Tax, Status: "matched"}
			if math.Abs(b.Txval-p.Txval) > 1 || math.Abs(b.Tax-p.Tax) > 1 {
				row.Status = "value"
			}
		case b != nil:
			row = g1SyncRow{Sec: b.Sec, No: b.No, Date: b.Date, CTIN: b.CTIN, BookVal: b.Txval, BookTax: b.Tax, Status: "books"}
		default:
			row = g1SyncRow{Sec: p.Sec, No: p.No, Date: p.Date, CTIN: p.CTIN, PortVal: p.Txval, PortTax: p.Tax, Status: "portal"}
		}
		if v := vid[invKey(row.No)]; v != nil {
			row.VID, row.Type = v.ID, v.Type
			match[v.ID] = map[string]string{"matched": "matched with the filed GSTR-1", "value": fmt.Sprintf("differs – portal: taxable ₹%s, tax ₹%s", inrFmt(row.PortVal), inrFmt(row.PortTax)), "books": "not in the filed GSTR-1"}[row.Status]
		}
		res.Rows = append(res.Rows, row)
		res.Counts[row.Status]++
		sg := 1.0
		if b != nil {
			sg = b.Sign
		} else if p != nil {
			sg = p.Sign
		}
		res.TaxBook += sg * row.BookTax
		res.TaxPort += sg * row.PortTax
	}
	res.B2CS[0], res.B2CS[1] = b2csTotal(books)
	res.B2CS[2], res.B2CS[3] = b2csTotal(portal)
	res.TaxBook, res.TaxPort = r2(res.TaxBook+res.B2CS[1]), r2(res.TaxPort+res.B2CS[3])
	b2csOK := math.Abs(res.B2CS[0]-res.B2CS[2]) <= 1 && math.Abs(res.B2CS[1]-res.B2CS[3]) <= 1
	if res.Filed {
		res.Locked = a.st.lockFiled(c, month, "g1", f.G1.ARN)
		for _, v := range a.st.Vouchers {
			if v.ClientID != c.ID || v.FiledIn != month || !isOutward(v.Type) {
				continue
			}
			if m, ok := match[v.ID]; ok {
				v.FiledMatch = m
			} else if v.Status != "cancelled" { // B2C (rate-wise summary, Table 7)
				v.FiledMatch = map[bool]string{true: "in the B2C summary – totals match", false: "in the B2C summary – totals differ"}[b2csOK]
			}
		}
		a.st.persist("vouchers")
	}
	// the portal figures also feed the abstract's "Books v. GSTR-1"
	if raw, e := json.Marshal(portal); e == nil {
		if g, e := g1FromJSON(raw); e == nil {
			g.File, g.Kind, g.At, g.By = "GST portal (GSP)", "portal", now(), by
			wk, _ := a.st.gstWork(c.ID, month)
			wk.G1 = g
			a.st.GstWork[c.ID+"|"+month] = wk
			a.st.persist("gstwork")
		}
	}
	f.G1Sync = res
	f.log(by, "GSTR-1", "sync", fmt.Sprintf("Compared with the GST portal: %d matched, %d differ, %d only in books, %d only on portal%s", res.Counts["matched"], res.Counts["value"], res.Counts["books"], res.Counts["portal"],
		map[bool]string{true: fmt.Sprintf(" · %d document(s) locked", res.Locked), false: ""}[res.Filed]), true)
	a.st.persist("filing")
	return res, nil
}

// POST /api/filing/g1sync {client, month}
func (a *App) filingG1Sync(w http.ResponseWriter, r *http.Request, u *User) {
	var in filIn
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	res, err := a.g1SyncRun(c, in.Month, u.Name)
	if err != nil {
		gspFail(w, err)
		return
	}
	a.audit(r, u, "gst.g1sync", c.Name, in.Month+" GSTR-1 compared with the GST portal")
	jsonOut(w, 200, map[string]any{"sync": res})
}

func asGsp(err error, ge **gspError) bool {
	if e, ok := err.(*gspError); ok {
		*ge = e
		return true
	}
	return false
}

// gspFail: 412 (not 401) when the OTP session is missing, so Billing doesn't sign the user out.
func gspFail(w http.ResponseWriter, err error) {
	var ge *gspError
	if asGsp(err, &ge) && ge.Code == "NOSESSION" {
		fail(w, 412, err.Error())
		return
	}
	if asGsp(err, &ge) && ge.Code == "ZNSESSION" { // 1.38.0: GSTZen needs its own OTP for this client
		fail(w, 428, err.Error())
		return
	}
	fail(w, 502, err.Error())
}

/* ---------------- 3. abstract page: data from the GST portal ---------------- */

type absPortal struct {
	Ledger *portalLedger `json:"ledger,omitempty"`
	A2     *portal2A     `json:"a2,omitempty"`
}

type portalLedger struct {
	At       int64  `json:"at"`
	By       string `json:"by"`
	From     string `json:"from"`
	To       string `json:"to"`
	OpenITC  tax4   `json:"openItc"`  // credit ledger at the start of the month
	CloseITC tax4   `json:"closeItc"` // credit ledger at the end of the month (or today)
	ITCNow   tax4   `json:"itcNow"`   // balance today
	CashNow  tax4   `json:"cashNow"`  // cash ledger balance today
	Credits  tax4   `json:"credits"`  // credits in the month
	Debits   tax4   `json:"debits"`   // debits (utilisation) in the month
	Entries  int    `json:"entries"`
	ELCredit int    `json:"elCredit,omitempty"` // rows added to GST e-ledgers (1.20.0)
	ELCash   int    `json:"elCash,omitempty"`
}

type portal2A struct {
	At      int64            `json:"at"`
	By      string           `json:"by"`
	Count   int              `json:"count"`
	Value   float64          `json:"value"`
	Tax     tax4             `json:"tax"`
	Counts  map[string]int   `json:"counts"`
	TaxDiff float64          `json:"taxDiff"` // 2A tax − matched purchase tax
	Notes   []string         `json:"notes,omitempty"`
	All     int              `json:"all,omitempty"`  // documents in every section (1.20.0)
	Secs    map[string]a2Sum `json:"secs,omitempty"` // per section
}

func ledgerTax(m map[string]any) tax4 {
	return tax4{jnum(m, "igstTaxBal"), jnum(m, "cgstTaxBal"), jnum(m, "sgstTaxBal"), jnum(m, "cessTaxBal")}
}

func dmy(t time.Time) string { return t.Format("02/01/2006") }

// POST /api/gstabs/portal {client, month, what: ledger | g1 | 2a}
func (a *App) gstAbsPortal(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Month, What string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	a.st.mu.RLock()
	ok := c.GstAbstract
	a.st.mu.RUnlock()
	if !ok {
		fail(w, 403, "The GST abstract is not switched on for this client.")
		return
	}
	save := func(fn func(wk *GstWork)) {
		a.st.mu.Lock()
		wk, _ := a.st.gstWork(c.ID, in.Month)
		if wk.Portal == nil {
			wk.Portal = &absPortal{}
		}
		fn(wk)
		a.st.GstWork[c.ID+"|"+in.Month] = wk
		a.st.persist("gstwork")
		a.st.mu.Unlock()
	}
	msg := ""
	switch in.What {
	case "ledger":
		L, err := a.readLedger(c, in.Month, u.Name)
		if err != nil {
			gspFail(w, err)
			return
		}
		save(func(wk *GstWork) { wk.Portal.Ledger = L })
		msg = fmt.Sprintf("Credit ledger read – opening ITC ₹%s, closing ₹%s.", inrFmt(L.OpenITC.sum()), inrFmt(L.CloseITC.sum()))
	case "g1":
		res, err := a.g1SyncRun(c, in.Month, u.Name)
		if err != nil {
			gspFail(w, err)
			return
		}
		msg = fmt.Sprintf("GSTR-1 read from the GST portal – %d matched, %d differ, %d only in books, %d only on the portal.", res.Counts["matched"], res.Counts["value"], res.Counts["books"], res.Counts["portal"])
		if res.Locked > 0 {
			msg += fmt.Sprintf(" %d filed document(s) locked.", res.Locked)
		}
	case "2a":
		A, D, err := a.fetch2A(c, in.Month, u.Name)
		if err != nil {
			gspFail(w, err)
			return
		}
		msg = a2Msg(A, D)
	default:
		fail(w, 400, "Unknown item.")
		return
	}
	a.audit(r, u, "gst.portal", c.Name, in.Month+" "+in.What+" read from the GST portal")
	a.st.mu.RLock()
	wk, prev := a.st.gstWork(c.ID, in.Month)
	res := a.st.computeAbstract(c, wk)
	res.PrevSaved = prev
	a.absExtras(res, c, in.Month, u)
	a.st.mu.RUnlock()
	jsonOut(w, 200, map[string]any{"msg": msg, "abs": res})
}

/* ---------------- filing status counts (abstract page) ---------------- */

type absStatus struct {
	Docs     map[string]*selCount `json:"docs"` // this client-month: documents by type
	G1       string               `json:"g1"`   // stage of this month's returns
	G3       string               `json:"g3"`
	G1ARN    string               `json:"g1Arn,omitempty"`
	G3ARN    string               `json:"g3Arn,omitempty"`
	Session  bool                 `json:"session"`
	GstUser  string               `json:"gstUser,omitempty"` // OTP session active
	Keys     bool                 `json:"keys"`              // GSP keys set
	Office   map[string]int       `json:"office,omitempty"`  // all clients: clients, g1Filed, g3Filed, g1Pending, g3Pending
	Sync     *g1Sync              `json:"sync,omitempty"`
	G2BAt    int64                `json:"g2bAt,omitempty"`
	Recon    map[string]int       `json:"recon,omitempty"`
	Portal   *absPortal           `json:"portal,omitempty"`
	Locked   int                  `json:"locked"`
	Unlocked int                  `json:"unlocked"`     // documents of a filed month that are not locked yet
	EL       map[string]*elOut    `json:"el,omitempty"` // uploaded GST portal e-ledgers (cash / credit) for the month (1.18.3)
}

// absExtras: filing status and portal data for the abstract page (caller holds a read lock).
func (a *App) absExtras(res *absResult, c *Client, month string, u *User) {
	if u.Role == "client" {
		return
	}
	docs := a.st.selDocs(c, month)
	st := &absStatus{Docs: selCounts(docs), Keys: a.st.gspKeysOK()}
	if f := a.st.FL[c.ID+"|"+month]; f != nil {
		st.G1, st.G3, st.G1ARN, st.G3ARN, st.Sync = f.G1.Stage, f.G3.Stage, f.G1.ARN, f.G3.ARN, f.G1Sync
		st.G2BAt = f.B2BAt
		if f.Recon != nil {
			st.Recon = f.Recon.Counts
		}
	}
	for _, k := range []string{"cash", "credit"} {
		if L := a.st.EL[c.ID+"|"+k]; L != nil && len(L.Rows) > 0 {
			o := a.elView(c.ID, k, month+"-01", monthEnd(month))
			o.Rows = nil
			if st.EL == nil {
				st.EL = map[string]*elOut{}
			}
			st.EL[k] = o
		}
	}
	st.GstUser = c.Portal.GstUser
	if s := a.st.GSP.Sessions[c.ID]; s != nil {
		st.GstUser = firstNonEmpty(s.Username, st.GstUser)
		st.Session = s.TokenEnc != "" && s.TokenExp > now()
	}
	for _, d := range docs {
		if d.State == "filed" {
			st.Locked++
		} else if d.State == "in" && a.st.filedFor(c.ID, month, d.Type) {
			st.Unlocked++
		}
	}
	if wk := a.st.GstWork[c.ID+"|"+month]; wk != nil {
		st.Portal = wk.Portal
	}
	off := map[string]int{}
	for _, cl := range a.st.Clients {
		if len(cl.GSTIN) != 15 || !u.canClient(cl.ID) {
			continue
		}
		off["clients"]++
		f := a.st.FL[cl.ID+"|"+month]
		wk := a.st.GstWork[cl.ID+"|"+month]
		g1 := f != nil && f.G1.Stage == "filed" || wk != nil && wk.Gstr1Filed != ""
		g3 := f != nil && f.G3.Stage == "filed" || wk != nil && wk.Gstr3bFiled != ""
		if g1 {
			off["g1Filed"]++
		} else {
			off["g1Pending"]++
		}
		if g3 {
			off["g3Filed"]++
		} else {
			off["g3Pending"]++
		}
		if g1 && g3 {
			off["both"]++
		}
	}
	st.Office = off
	res.Status = st
}

// readLedger: credit ledger of the month + cash / credit balance today (taxpayer session).
func (a *App) readLedger(c *Client, month, by string) (*portalLedger, error) {
	y, m, _ := ymPath(month)
	start, _ := time.Parse("2006-01", month)
	end := start.AddDate(0, 1, -1)
	if t := time.Now(); end.After(t) {
		end = t
	}
	L := &portalLedger{At: now(), By: by, From: start.Format("2006-01-02"), To: end.Format("2006-01-02")}
	d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/ledgers/itc?from="+dmy(start)+"&to="+dmy(end), nil)
	if err != nil {
		return nil, err
	}
	x := inner(d)
	if dd, ok := x["data"].(map[string]any); ok {
		x = dd
	}
	ld, _ := x["itcLdgDtls"].(map[string]any)
	op, _ := ld["op_bal"].(map[string]any)
	cl, _ := ld["cl_bal"].(map[string]any)
	L.OpenITC, L.CloseITC = ledgerTax(op), ledgerTax(cl)
	itcRows := itcRowsFromAPI(jarr(ld["tr"]))
	for _, t := range jarr(ld["tr"]) {
		amt := tax4{jnum(t, "igstTaxAmt"), jnum(t, "cgstTaxAmt"), jnum(t, "sgstTaxAmt"), jnum(t, "cessTaxAmt")}
		for h := 0; h < 4; h++ {
			if strings.EqualFold(jstr(t, "tr_typ"), "Dr") {
				L.Debits[h] += amt[h]
			} else {
				L.Credits[h] += amt[h]
			}
		}
		L.Entries++
	}
	if d2, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/ledgers/bal/"+y+"/"+m, nil); err == nil {
		b := inner(d2)
		itc, _ := b["itc_bal"].(map[string]any)
		cash, _ := b["cash_bal"].(map[string]any)
		for h, n := range []string{"igst", "cgst", "sgst", "cess"} {
			L.ITCNow[h], L.CashNow[h] = jnum(itc, n+"_bal"), jnum(cash, n+"_tot_bal")
		}
	}
	// 1.20.0: keep the transactions in GST e-ledgers (credit ledger above + the cash ledger of the month)
	var cashRows []*ELRow
	if d3, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/ledgers/cash?from="+dmy(start)+"&to="+dmy(end), nil); err == nil {
		x3 := inner(d3)
		if dd, ok := x3["data"].(map[string]any); ok {
			x3 = dd
		}
		if cd, ok := x3["cashLdgDtls"].(map[string]any); ok {
			x3 = cd
		}
		cashRows = cashRowsFromAPI(jarr(x3["tr"]))
	}
	L.ELCredit, L.ELCash = a.ledgersToEL(c.ID, itcRows, cashRows, by)
	return L, nil
}

// saveLedger keeps the ledger read in the month's GST work (also without the GST abstract switch).
func (a *App) saveLedger(c *Client, month string, L *portalLedger) {
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	wk, _ := a.st.gstWork(c.ID, month)
	if wk.Portal == nil {
		wk.Portal = &absPortal{}
	}
	wk.Portal.Ledger = L
	a.st.GstWork[c.ID+"|"+month] = wk
	a.st.persist("gstwork")
}
