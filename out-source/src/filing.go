package main

// GST filing desk: GSTR-1 and GSTR-3B through the GSP (gsp.go), GSTR-2B download and
// reconciliation, rule-based pre-filing checks and the AI assistant (ai.go).
//
// GSTR-1:  save (books or an uploaded GSTR-1 JSON; split into parts when large) → status
//          → proceed to file → summary → EVC OTP → file (ARN kept)
// GSTR-3B: built from the month's GST abstract → save → status → ledger balance + GSTN's
//          liability (tx_pmt) → set-off plan (Sec 49 / Rule 88A, Rule 86B) → offset
//          → EVC OTP → file
// Filing is final: it needs the admin (or staff when allowed), the EVC OTP and "FILE" typed.

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type FilLog struct {
	At  int64  `json:"at"`
	By  string `json:"by"`
	Ret string `json:"ret"`
	Act string `json:"act"`
	Msg string `json:"msg"`
	OK  bool   `json:"ok"`
}

type FilRet struct {
	Stage      string             `json:"stage"` // "" saving saved error proceeding ready offset filed
	Ref        string             `json:"ref,omitempty"`
	RefAct     string             `json:"refAct,omitempty"` // save | proceed | reset
	Status     string             `json:"status,omitempty"` // P PE ER IP REC
	ErrReport  json.RawMessage    `json:"errReport,omitempty"`
	Summary    json.RawMessage    `json:"summary,omitempty"` // GSTR-1 summary / GSTR-3B details from GSTN
	Ledger     json.RawMessage    `json:"ledger,omitempty"`
	Plan       json.RawMessage    `json:"plan,omitempty"` // 3B offset plan
	Parts      int                `json:"parts,omitempty"`
	PartsDone  int                `json:"partsDone,omitempty"`
	Source     string             `json:"source,omitempty"` // books | upload
	Upload     json.RawMessage    `json:"upload,omitempty"`
	UploadName string             `json:"uploadName,omitempty"`
	Sent       map[string]float64 `json:"sent,omitempty"` // totals sent
	ARN        string             `json:"arn,omitempty"`
	FiledAt    int64              `json:"filedAt,omitempty"`
	FiledBy    string             `json:"filedBy,omitempty"`
	FileResp   json.RawMessage    `json:"fileResp,omitempty"`
	LastReq    string             `json:"lastReq,omitempty"` // what was sent in the last failed step (for support)
	LastErr    string             `json:"lastErr,omitempty"`
	Updated    int64              `json:"updated,omitempty"`
}

type g2bInv struct {
	CTIN   string  `json:"ctin"`
	Name   string  `json:"name"`
	Kind   string  `json:"kind"` // INV | CN | DN
	No     string  `json:"no"`
	Date   string  `json:"date"` // YYYY-MM-DD
	Val    float64 `json:"val"`
	Txval  float64 `json:"txval"`
	Tax    tax4    `json:"tax"`
	ITCAvl string  `json:"itcAvl"`
	Rev    string  `json:"rev"`
	SupPrd string  `json:"supPrd,omitempty"`
}

type aiItem struct {
	Severity string `json:"severity"` // error | warn | info | ok
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Action   string `json:"action,omitempty"`
}

type aiNote struct {
	At    int64    `json:"at"`
	By    string   `json:"by"`
	Text  string   `json:"text,omitempty"`
	Items []aiItem `json:"items,omitempty"`
	Model string   `json:"model,omitempty"`
}

type FilingRec struct {
	ClientID string             `json:"clientId"`
	Month    string             `json:"month"`
	G1       FilRet             `json:"g1"`
	G3       FilRet             `json:"g3"`
	B2B      []g2bInv           `json:"b2b,omitempty"` // GSTR-2B documents (downloaded)
	B2BAt    int64              `json:"b2bAt,omitempty"`
	B2BBy    string             `json:"b2bBy,omitempty"`
	Recon    *reconResult       `json:"recon,omitempty"`
	A2       *a2Data            `json:"a2,omitempty"`     // GSTR-2A in full (1.20.0)
	G1Sync   *g1Sync            `json:"g1sync,omitempty"` // GSTR-1 read back from the portal and compared with the books
	Pay      *challanRec        `json:"pay,omitempty"`    // PMT-06 challan prepared / paid (1.10.0)
	AI       map[string]*aiNote `json:"ai,omitempty"`
	Log      []FilLog           `json:"log,omitempty"`
}

var filMu sync.Map // client ID -> *sync.Mutex: one GSP step at a time per client

var g1PartsMem = map[string][][]byte{} // pending GSTR-1 parts (client|month)

func (s *Store) filing(cid, month string) *FilingRec {
	k := cid + "|" + month
	f := s.FL[k]
	if f == nil {
		f = &FilingRec{ClientID: cid, Month: month}
		s.FL[k] = f
	}
	if f.AI == nil {
		f.AI = map[string]*aiNote{}
	}
	return f
}

// view: the record for the browser (without the uploaded JSON itself)
func (f *FilingRec) view() *FilingRec {
	c := *f
	c.G1.Upload = nil
	c.A2 = nil // large; GET /api/gstr2a
	return &c
}

func (f *FilingRec) log(by, ret, act, msg string, ok bool) {
	f.Log = append(f.Log, FilLog{now(), by, ret, act, trunc(msg, 600), ok})
	if len(f.Log) > 200 {
		f.Log = f.Log[len(f.Log)-200:]
	}
}

func fmtMonth(m string) string {
	t, err := time.Parse("2006-01", m)
	if err != nil {
		return m
	}
	return t.Format("Jan 2006")
}

func ymPath(month string) (string, string, string) { // "2026-09" -> 2026, 09, 092026
	return month[:4], month[5:7], month[5:7] + month[:4]
}

func dueDates(month string) (g1, g3 string) {
	t, _ := time.Parse("2006-01", month)
	n := t.AddDate(0, 1, 0)
	return n.Format("2006-01") + "-11", n.Format("2006-01") + "-20"
}

/* ---------------- GSTR-1 payload ---------------- */

func (a *App) g1Payload(c *Client, month string, f *FilingRec) (map[string]any, []string, error) {
	_, _, fp := ymPath(month)
	if f.G1.Source == "upload" && len(f.G1.Upload) > 0 {
		var m map[string]any
		if err := json.Unmarshal(f.G1.Upload, &m); err != nil {
			return nil, nil, errors.New("the uploaded GSTR-1 JSON can't be read")
		}
		if d, ok := m["data"].(map[string]any); ok && m["b2b"] == nil && m["b2cs"] == nil {
			m = d
		}
		m["gstin"], m["fp"] = c.GSTIN, firstNonEmpty(str(m["fp"]), fp)
		delete(m, "version")
		delete(m, "hash")
		return m, nil, nil
	}
	var list []*Voucher
	for _, v := range a.st.vouchersOf(c.ID) {
		if v.Type == "PI" || v.period() != month {
			continue
		}
		list = append(list, v)
	}
	typed, issues := a.gstr1(c, list, fp)
	b, _ := json.Marshal(typed) // plain maps / slices (the generator uses typed structs)
	var out map[string]any
	json.Unmarshal(b, &out)
	delete(out, "version")
	delete(out, "hash")
	return out, issues, nil
}

// g1Totals: counts and values per section of a GSTR-1 payload.
func g1Totals(p map[string]any) map[string]float64 {
	t := map[string]float64{}
	addItms := func(prefix string, itms []map[string]any) {
		for _, it := range itms {
			d := it
			if x, ok := it["itm_det"].(map[string]any); ok {
				d = x
			}
			t[prefix+"_txval"] += jnum(d, "txval")
			t["tax"] += jnum(d, "iamt") + jnum(d, "camt") + jnum(d, "samt") + jnum(d, "csamt")
		}
	}
	for _, g := range jarr(p["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			t["b2b"]++
			addItms("b2b", jarr(inv["itms"]))
		}
	}
	for _, g := range jarr(p["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			t["b2cl"]++
			addItms("b2cl", jarr(inv["itms"]))
		}
	}
	if n, ok := p["nil"].(map[string]any); ok { // Table 8 (1.23.0)
		for _, x := range jarr(n["inv"]) {
			t["nil"]++
			t["nil_txval"] += jnum(x, "expt_amt") + jnum(x, "nil_amt") + jnum(x, "ngsup_amt")
		}
	}
	for _, x := range jarr(p["b2cs"]) {
		t["b2cs"]++
		t["b2cs_txval"] += jnum(x, "txval")
		t["tax"] += jnum(x, "iamt") + jnum(x, "camt") + jnum(x, "samt") + jnum(x, "csamt")
	}
	for _, g := range jarr(p["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			t["cdnr"]++
			sign := 1.0
			if jstr(n, "ntty") == "C" {
				sign = -1
			}
			for _, it := range jarr(n["itms"]) {
				d := it
				if x, ok := it["itm_det"].(map[string]any); ok {
					d = x
				}
				t["cdnr_txval"] += sign * jnum(d, "txval")
				t["tax"] += sign * (jnum(d, "iamt") + jnum(d, "camt") + jnum(d, "samt") + jnum(d, "csamt"))
			}
		}
	}
	for _, n := range jarr(p["cdnur"]) {
		t["cdnur"]++
		sign := 1.0
		if jstr(n, "ntty") == "C" {
			sign = -1
		}
		for _, it := range jarr(n["itms"]) {
			d := it
			if x, ok := it["itm_det"].(map[string]any); ok {
				d = x
			}
			t["cdnur_txval"] += sign * jnum(d, "txval")
			t["tax"] += sign * (jnum(d, "iamt") + jnum(d, "camt") + jnum(d, "samt") + jnum(d, "csamt"))
		}
	}
	for _, g := range jarr(p["exp"]) {
		for _, inv := range jarr(g["inv"]) {
			t["exp"]++
			for _, it := range jarr(inv["itms"]) {
				t["exp_txval"] += jnum(it, "txval")
				t["tax"] += jnum(it, "iamt") + jnum(it, "csamt")
			}
		}
	}
	if h, ok := p["hsn"].(map[string]any); ok {
		for _, k := range []string{"hsn_b2b", "hsn_b2c", "data"} {
			t["hsn"] += float64(len(jarr(h[k])))
		}
	}
	for k, v := range t {
		t[k] = r2(v)
	}
	return t
}

// g1Split: parts of at most ~3.5 MB (GSTN refuses large saves); b2cs, HSN, documents go with the first.
func g1Split(p map[string]any) [][]byte {
	b, _ := json.Marshal(p)
	if len(b) < 3_500_000 {
		return [][]byte{b}
	}
	head := map[string]any{}
	for k, v := range p {
		if k != "b2b" && k != "cdnr" && k != "b2cl" {
			head[k] = v
		}
	}
	parts := []map[string]any{head}
	cur := map[string]any{"gstin": p["gstin"], "fp": p["fp"]}
	size := 0
	flush := func() {
		if len(cur) > 2 {
			parts = append(parts, cur)
		}
		cur, size = map[string]any{"gstin": p["gstin"], "fp": p["fp"]}, 0
	}
	for _, sec := range []string{"b2b", "cdnr", "b2cl"} {
		for _, g := range jarr(p[sec]) {
			gb, _ := json.Marshal(g)
			if size+len(gb) > 3_000_000 {
				flush()
			}
			arr, _ := cur[sec].([]map[string]any)
			cur[sec] = append(arr, g)
			size += len(gb)
		}
	}
	flush()
	var out [][]byte
	for _, x := range parts {
		b, _ := json.Marshal(x)
		out = append(out, b)
	}
	return out
}

/* ---------------- GSTR-3B payload (from the GST abstract) ---------------- */

type g3Built struct {
	Payload map[string]any `json:"payload"`
	Notes   []string       `json:"notes"`
	Abs     *absResult     `json:"abs"`
}

// amt: GSTR-3B amounts in whole rupees (the offset / payment API takes integers, and paise in
// the liability make an exact payment impossible).
func amt(x float64) float64 { return math.Round(x) }

func t4obj(t tax4, keys ...string) map[string]any {
	m := map[string]any{}
	names := []string{"iamt", "camt", "samt", "csamt"}
	for i, n := range names {
		m[n] = amt(t[i])
	}
	for _, k := range keys {
		delete(m, k)
	}
	return m
}

func (a *App) build3B(c *Client, month string) *g3Built {
	wk, _ := a.st.gstWork(c.ID, month)
	if wk.Source != "file" || wk.G1 == nil {
		wk.Source = "books"
	}
	res := a.st.computeAbstract(c, wk)
	_, _, fp := ymPath(month)
	b := &g3Built{Abs: res}
	row := map[string]absRow{}
	for _, r := range res.Rows {
		row[r.Key] = r
	}
	var osup tax4
	var osupVal float64
	for _, k := range []string{"b2b", "b2c", "dn", "at"} {
		osupVal += row[k].Value
		for h := 0; h < 4; h++ {
			osup[h] += row[k].Tax[h]
		}
	}
	for _, k := range []string{"cn", "atadj"} {
		osupVal -= row[k].Value
		for h := 0; h < 4; h++ {
			osup[h] -= row[k].Tax[h]
		}
	}
	// nil-rated / exempt sales and 3.2 inter-state supplies from the books
	var nilVal, inwExIntra, inwExInter float64
	type posAgg struct{ txval, iamt float64 }
	unreg, comp, uin := map[string]*posAgg{}, map[string]*posAgg{}, map[string]*posAgg{}
	for _, v := range a.st.Vouchers {
		if v.ClientID != c.ID || v.Status == "cancelled" || v.period() != month {
			continue
		}
		sign := 1.0
		if v.Type == "CN" {
			sign = -1
		}
		switch {
		case v.Type == "PUR":
			for _, l := range v.Lines {
				if l.GSTRate == 0 {
					if isInterState(v, c) {
						inwExInter += l.Taxable
					} else {
						inwExIntra += l.Taxable
					}
				}
			}
		case isOutward(v.Type) && !strings.HasPrefix(v.SupplyKind, "EXP") && !strings.HasPrefix(v.SupplyKind, "SEZ"):
			for _, l := range v.Lines {
				if l.GSTRate == 0 {
					nilVal += sign * l.Taxable
				}
			}
			if !isInterState(v, c) || res.Source == "file" {
				continue
			}
			var dst map[string]*posAgg
			rt := ""
			if p := a.st.Parties[v.PartyID]; p != nil {
				rt = strings.ToLower(p.RegType)
			}
			switch {
			case strings.Contains(rt, "compos"):
				dst = comp
			case strings.Contains(rt, "uin"):
				dst = uin
			case v.BillTo.GSTIN == "":
				dst = unreg
			}
			if dst == nil {
				continue
			}
			x := dst[v.POS]
			if x == nil {
				x = &posAgg{}
				dst[v.POS] = x
			}
			x.txval += sign * (v.Totals.Taxable - zeroRatedTaxable(v))
			x.iamt += sign * v.Totals.IGST
		}
	}
	if res.Source == "file" {
		b.Notes = append(b.Notes, "Output tax is from the uploaded GSTR-1; table 3.2 (inter-state supplies to unregistered persons) is not filled – check it on the portal.")
		nilVal = 0
	}
	posArr := func(m map[string]*posAgg) []map[string]any {
		arr := []map[string]any{}
		for _, k := range sortedKeys(m) {
			if m[k].txval <= 0 {
				continue
			}
			arr = append(arr, map[string]any{"pos": k, "txval": amt(m[k].txval), "iamt": amt(m[k].iamt)})
		}
		return arr
	}
	zr := row["zr"]
	zro := row["zro"]
	osupDet := t4obj(osup)
	osupDet["txval"] = amt(osupVal - nilVal)
	zero := map[string]any{"txval": amt(zr.Value + zro.Value), "iamt": amt(zr.Tax[0]), "csamt": amt(zr.Tax[3])}
	rcm := t4obj(res.RCM.Tax)
	rcm["txval"] = amt(res.RCM.Value)
	// ITC
	var oth, isrc tax4
	isrc = res.RCM.Tax
	for h := 0; h < 4; h++ {
		oth[h] = res.ITCMonth[h]
		if !wk.ITCOverride { // purchase book includes the reverse-charge purchases
			oth[h] = math.Max(0, oth[h]-res.RCM.Tax[h])
		}
	}
	avl := []map[string]any{}
	for _, ty := range []string{"IMPG", "IMPS", "ISRC", "ISD", "OTH"} {
		var t tax4
		switch ty {
		case "ISRC":
			t = isrc
		case "OTH":
			t = oth
		}
		m := t4obj(t)
		m["ty"] = ty
		avl = append(avl, m)
	}
	rev := []map[string]any{}
	for _, ty := range []string{"RUL", "OTH"} {
		var t tax4
		if ty == "RUL" {
			t = wk.Reversal
		}
		m := t4obj(t)
		m["ty"] = ty
		rev = append(rev, m)
	}
	var net tax4
	for h := 0; h < 4; h++ {
		net[h] = oth[h] + isrc[h] - wk.Reversal[h]
	}
	inelg := []map[string]any{}
	for _, ty := range []string{"RUL", "OTH"} {
		m := t4obj(tax4{})
		m["ty"] = ty
		inelg = append(inelg, m)
	}
	p := map[string]any{
		"gstin": c.GSTIN, "ret_period": fp,
		"sup_details": map[string]any{
			"osup_det": osupDet, "osup_zero": zero,
			"osup_nil_exmp": map[string]any{"txval": amt(nilVal)},
			"isup_rev":      rcm,
			"osup_nongst":   map[string]any{"txval": 0},
		},
		"inter_sup": map[string]any{"unreg_details": posArr(unreg), "comp_details": posArr(comp), "uin_details": posArr(uin)},
		"itc_elg":   map[string]any{"itc_avl": avl, "itc_rev": rev, "itc_net": t4obj(net), "itc_inelg": inelg},
		"inward_sup": map[string]any{"isup_details": []map[string]any{
			{"ty": "GST", "inter": amt(inwExInter), "intra": amt(inwExIntra)},
			{"ty": "NONGST", "inter": 0, "intra": 0},
		}},
		"intr_ltfee": map[string]any{"intr_details": t4obj(tax4{})},
	}
	if wk.ITCOverride && wk.G2B != nil {
		b.Notes = append(b.Notes, "ITC (table 4A(5)) is from the GSTR-2B"+optS(wk.G2B.File, ": ")+".")
	} else {
		b.Notes = append(b.Notes, "ITC (table 4A(5)) is from the purchase book – download the GSTR-2B and reconcile before filing (Sec 16(2)(aa), Rule 36(4)).")
	}
	if res.RCM.Count > 0 {
		b.Notes = append(b.Notes, "Reverse charge: tax goes in 3.1(d) (cash only) and the same ITC in 4A(3).")
	}
	if nilVal != 0 {
		b.Notes = append(b.Notes, fmt.Sprintf("Nil-rated / exempt sales of Rs %s moved to 3.1(c).", inrFmt(nilVal)))
	}
	b.Notes = append(b.Notes, "Interest and late fee (table 5.1) are not filled – the portal computes late fee; enter interest on the portal if due.")
	b.Payload = p
	return b
}

func zeroRatedTaxable(v *Voucher) float64 {
	var t float64
	for _, l := range v.Lines {
		if l.GSTRate == 0 {
			t += l.Taxable
		}
	}
	return t
}

/* ---------------- rule-based checks ---------------- */

func (a *App) filingChecks(c *Client, month string, f *FilingRec) []aiItem {
	var out []aiItem
	add := func(sev, title, detail, action string) { out = append(out, aiItem{sev, title, detail, action}) }
	var errs, warns []string
	nOut, noIRN, noEWB, cnNoRef := 0, 0, 0, 0
	for _, v := range a.st.vouchersOf(c.ID) {
		if v.period() != month || v.Status == "cancelled" || v.Type == "PI" {
			continue
		}
		if isOutward(v.Type) {
			nOut++
			if c.EInvoice && v.BillTo.GSTIN != "" && v.IRN == "" && !v.Consolidated {
				noIRN++
			}
			if v.Type == "CN" && v.OrigNo == "" && !v.Consolidated && v.BillTo.GSTIN != "" {
				cnNoRef++
			}
			goods := false
			for _, l := range v.Lines {
				if !l.IsService && !strings.HasPrefix(l.HSN, "99") {
					goods = true
				}
			}
			if v.Type == "INV" && goods && v.EwbNo == "" && v.Totals.Total > 50000 && !v.Consolidated {
				noEWB++
			}
		}
		if v.Type == "DC" || v.Type == "RCPT" || v.Type == "PYMT" || (v.Type == "PUR" && v.OtherRefs == from2B) {
			continue
		}
		for _, is := range validate(v, c, a.st) {
			msg := voucherTitles[v.Type] + " " + v.No + ": " + is.Msg
			if is.Level == "error" {
				errs = append(errs, msg)
			} else if is.Level == "warn" {
				warns = append(warns, msg)
			}
		}
	}
	if len(errs) > 0 {
		add("error", fmt.Sprintf("%d error(s) in this month's documents", len(errs)), strings.Join(firstN(errs, 12), "\n"), "Open the documents and correct them before saving to the GST portal.")
	}
	if len(warns) > 0 {
		add("warn", fmt.Sprintf("%d warning(s) in this month's documents", len(warns)), strings.Join(firstN(warns, 12), "\n"), "Review – these may be fine, but GSTN validations often reject them.")
	}
	if noIRN > 0 {
		add("error", fmt.Sprintf("%d B2B document(s) without IRN", noIRN), c.Name+" is an e-invoice taxpayer: B2B invoices / notes need an IRN (Rule 48(4)); without it the document is not a valid invoice.", "Generate the e-invoices, then upload the IRP results (Portal results upload).")
	}
	if noEWB > 0 {
		add("warn", fmt.Sprintf("%d goods invoice(s) above Rs 50,000 without e-way bill number", noEWB), "Rule 138 – e-way bill for movement of goods above Rs 50,000 (Tamil Nadu intra-state: Rs 1 lakh).", "Record the EWB numbers or confirm no movement was involved.")
	}
	if cnNoRef > 0 {
		add("warn", fmt.Sprintf("%d credit note(s) to registered buyers without original invoice", cnNoRef), "Sec 34 – a credit note refers to the invoice(s) it adjusts.", "Fill the original invoice number / date.")
	}
	wk, _ := a.st.gstWork(c.ID, month)
	res := a.st.computeAbstract(c, wk)
	if res.Cmp != nil && math.Abs(res.Cmp.BooksValue-res.Cmp.FileValue) > 1 {
		add("warn", "Books and the uploaded GSTR-1 differ", fmt.Sprintf("Taxable value: books Rs %s, GSTR-1 file Rs %s.", inrFmt(res.Cmp.BooksValue), inrFmt(res.Cmp.FileValue)), "Find the missing / extra documents (GST abstract › comparison).")
	}
	if wk.G2B == nil && len(f.B2B) == 0 {
		add("warn", "GSTR-2B not downloaded", "ITC is taken from the purchase book. Under Sec 16(2)(aa) only ITC appearing in GSTR-2B may be claimed.", "Press Download GSTR-2B (after the 14th of the next month).")
	} else {
		var book tax4
		for _, v := range a.st.Vouchers {
			if v.ClientID == c.ID && v.Type == "PUR" && v.Status != "cancelled" && v.period() == month && !v.ReverseCharge {
				book[0] += v.Totals.IGST
				book[1] += v.Totals.CGST
				book[2] += v.Totals.SGST
				book[3] += v.Totals.Cess
			}
		}
		if wk.G2B != nil {
			d := wk.G2B.Tax.sum() - book.sum()
			switch {
			case d > 100:
				add("info", "GSTR-2B shows more ITC than the purchase book", fmt.Sprintf("2B Rs %s, books Rs %s (difference Rs %s).", inrFmt(wk.G2B.Tax.sum()), inrFmt(book.sum()), inrFmt(d)), "Check for purchases not recorded (run 2B reconciliation).")
			case d < -100:
				add("warn", "Purchase book has ITC not in GSTR-2B", fmt.Sprintf("Books Rs %s, 2B Rs %s (Rs %s not in 2B).", inrFmt(book.sum()), inrFmt(wk.G2B.Tax.sum()), inrFmt(-d)), "Claim only what is in 2B; follow up with suppliers for the rest (run 2B reconciliation).")
			}
		}
	}
	if res.RCM.Count > 0 {
		add("info", fmt.Sprintf("Reverse charge on %d purchase(s)", res.RCM.Count), fmt.Sprintf("Tax Rs %s must be paid in cash (no ITC set-off); its ITC is claimed in 4A(3).", inrFmt(res.RCM.Tax.sum())), "")
	}
	if res.Hint86B != "" {
		add("warn", "Rule 86B", res.Hint86B, "Tick Rule 86B in the GST abstract if no exception applies.")
	}
	d1, d3 := dueDates(month)
	today := time.Now().Format("2006-01-02")
	lateDays := func(due string) int {
		t1, _ := time.Parse("2006-01-02", due)
		t2, _ := time.Parse("2006-01-02", today)
		return int(t2.Sub(t1).Hours() / 24)
	}
	nilRet := nOut == 0
	if f.G1.Stage != "filed" && today > d1 {
		n := lateDays(d1)
		fee := float64(n) * map[bool]float64{true: 20, false: 50}[nilRet]
		add("warn", fmt.Sprintf("GSTR-1 is %d day(s) late (due %s)", n, ddmmyyyy(d1, "-")), fmt.Sprintf("Late fee about Rs %s (Rs %v/day, CGST+SGST, Sec 47; capped by Notification 19/2021 and later).", inrFmt(fee), map[bool]int{true: 20, false: 50}[nilRet]), "File today to stop the fee growing.")
	}
	if f.G3.Stage != "filed" && today > d3 {
		n := lateDays(d3)
		cash := res.Deposit.sum()
		add("warn", fmt.Sprintf("GSTR-3B is %d day(s) late (due %s)", n, ddmmyyyy(d3, "-")), fmt.Sprintf("Late fee about Rs %s and interest @18%% p.a. on tax paid in cash (Sec 50) – about Rs %s on Rs %s.", inrFmt(float64(n)*50), inrFmt(r2(cash*0.18*float64(n)/365)), inrFmt(cash)), "Pay through the 3B (table 5.1) – the portal adds the late fee.")
	}
	if p := a.st.FL[c.ID+"|"+prevMonth(month)]; p != nil && p.G3.Stage != "filed" {
		if pw := a.st.GstWork[c.ID+"|"+prevMonth(month)]; pw == nil || pw.Gstr3bFiled == "" {
			add("warn", "Previous month's GSTR-3B not marked filed", "GSTR-3B can't be filed while an earlier period is pending (Sec 39(10)).", "File / mark the previous month first.")
		}
	}
	if len(out) == 0 {
		add("ok", "No problems found by the rule checks", fmt.Sprintf("%d sales document(s) checked.", nOut), "")
	}
	return out
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return append(append([]string{}, s[:n]...), fmt.Sprintf("… and %d more", len(s)-n))
	}
	return s
}

/* ---------------- GSTR-2B download and reconciliation ---------------- */

func ddmmyyyyToISO(s string) string {
	s = strings.TrimSpace(s)
	if t, err := time.Parse("02-01-2006", s); err == nil {
		return t.Format("2006-01-02")
	}
	if t, err := time.Parse("02/01/2006", s); err == nil {
		return t.Format("2006-01-02")
	}
	return s
}

func g2bDocs(dd map[string]any) []g2bInv {
	var out []g2bInv
	tax := func(x map[string]any) (tax4, float64) {
		t := tax4{jnum(x, "igst"), jnum(x, "cgst"), jnum(x, "sgst"), jnum(x, "cess")}
		tv := jnum(x, "txval")
		if items := jarr(x["items"]); len(items) > 0 && tv == 0 { // pre-Oct-2024 layout
			for _, it := range items {
				tv += jnum(it, "txval")
				t[0] += jnum(it, "igst")
				t[1] += jnum(it, "cgst")
				t[2] += jnum(it, "sgst")
				t[3] += jnum(it, "cess")
			}
		}
		return t, tv
	}
	for _, g := range jarr(dd["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			t, tv := tax(inv)
			out = append(out, g2bInv{CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), Kind: "INV", No: jstr(inv, "inum"), Date: ddmmyyyyToISO(jstr(inv, "dt")),
				Val: jnum(inv, "val"), Txval: tv, Tax: t, ITCAvl: jstr(inv, "itcavl"), Rev: jstr(inv, "rev"), SupPrd: jstr(g, "supprd")})
		}
	}
	for _, g := range jarr(dd["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			t, tv := tax(n)
			k := "CN"
			if strings.EqualFold(jstr(n, "typ"), "D") {
				k = "DN"
			}
			out = append(out, g2bInv{CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), Kind: k, No: firstNonEmpty(jstr(n, "ntnum"), jstr(n, "nt_num")), Date: ddmmyyyyToISO(jstr(n, "dt")),
				Val: jnum(n, "val"), Txval: tv, Tax: t, ITCAvl: jstr(n, "itcavl"), Rev: jstr(n, "rev"), SupPrd: jstr(g, "supprd")})
		}
	}
	for i := range out {
		out[i].Txval, out[i].Val = r2(out[i].Txval), r2(out[i].Val)
		for h := 0; h < 4; h++ {
			out[i].Tax[h] = r2(out[i].Tax[h])
		}
	}
	return out
}

type reconRow struct {
	Status  string  `json:"status"` // matched | value | date | books | portal
	CTIN    string  `json:"ctin"`
	Name    string  `json:"name"`
	BookNo  string  `json:"bookNo,omitempty"`
	BookDt  string  `json:"bookDt,omitempty"`
	BookTax float64 `json:"bookTax"`
	BookVal float64 `json:"bookVal"`
	PortNo  string  `json:"portNo,omitempty"`
	PortDt  string  `json:"portDt,omitempty"`
	PortTax float64 `json:"portTax"`
	PortVal float64 `json:"portVal"`
	ITCAvl  string  `json:"itcAvl,omitempty"`
	VID     string  `json:"vid,omitempty"`
	Note    string  `json:"note,omitempty"`
}

type reconResult struct {
	At     int64              `json:"at"`
	By     string             `json:"by"`
	Rows   []reconRow         `json:"rows"`
	Counts map[string]int     `json:"counts"`
	Tax    map[string]float64 `json:"tax"` // ITC by status (portal side for matched / portal-only, books side for books-only)
}

var reInvNorm = regexp.MustCompile(`[^A-Z0-9]`)

func invKey(s string) string {
	s = reInvNorm.ReplaceAllString(strings.ToUpper(s), "")
	return strings.TrimLeft(s, "0")
}

// reconcile: purchase register (books) against GSTR-2B documents.
func (a *App) reconcile(c *Client, month string, docs []g2bInv) *reconResult {
	type bk struct {
		v   *Voucher
		key string
		tax float64
	}
	var books []*bk
	for _, v := range a.st.Vouchers {
		if v.ClientID != c.ID || v.Type != "PUR" || v.Status == "cancelled" || v.period() != month || v.BillTo.GSTIN == "" {
			continue
		}
		books = append(books, &bk{v, invKey(firstNonEmpty(v.SupplierInvNo, v.No)), r2(v.Totals.IGST + v.Totals.CGST + v.Totals.SGST + v.Totals.Cess)})
	}
	used := map[int]bool{}
	res := &reconResult{Counts: map[string]int{}, Tax: map[string]float64{}}
	addRow := func(r reconRow) {
		res.Rows = append(res.Rows, r)
		res.Counts[r.Status]++
		if r.Status == "books" {
			res.Tax[r.Status] += r.BookTax
		} else {
			res.Tax[r.Status] += r.PortTax
		}
	}
	for _, b := range books {
		gst := strings.ToUpper(b.v.BillTo.GSTIN)
		best, bestScore := -1, 0
		for i, d := range docs {
			if used[i] || !strings.EqualFold(d.CTIN, gst) || d.Kind != "INV" {
				continue
			}
			score := 0
			dk := invKey(d.No)
			switch {
			case dk == b.key:
				score = 3
			case dk != "" && b.key != "" && (strings.HasSuffix(dk, b.key) || strings.HasSuffix(b.key, dk)):
				score = 2
			case math.Abs(d.Tax.sum()-b.tax) <= 1 && d.Date == firstNonEmpty(b.v.SupplierInvDate, b.v.Date):
				score = 1
			}
			if score > bestScore {
				best, bestScore = i, score
			}
		}
		r := reconRow{CTIN: gst, Name: b.v.BillTo.Name, BookNo: firstNonEmpty(b.v.SupplierInvNo, b.v.No), BookDt: firstNonEmpty(b.v.SupplierInvDate, b.v.Date),
			BookTax: b.tax, BookVal: r2(b.v.Totals.Total), VID: b.v.ID}
		if best < 0 {
			r.Status, r.Note = "books", "Not in GSTR-2B – supplier has not filed / reported it, or it is in another month's 2B"
			addRow(r)
			continue
		}
		used[best] = true
		d := docs[best]
		r.PortNo, r.PortDt, r.PortTax, r.PortVal, r.ITCAvl = d.No, d.Date, r2(d.Tax.sum()), d.Val, d.ITCAvl
		r.Name = firstNonEmpty(d.Name, r.Name)
		switch {
		case math.Abs(r.PortTax-r.BookTax) > 1:
			r.Status, r.Note = "value", fmt.Sprintf("Tax differs by Rs %s", inrFmt(r2(r.BookTax-r.PortTax)))
		case d.Date != "" && d.Date != r.BookDt:
			r.Status, r.Note = "date", "Invoice date differs"
		default:
			r.Status = "matched"
		}
		if bestScore < 3 {
			r.Note = strings.TrimSpace(r.Note + " · invoice number written differently")
		}
		if strings.EqualFold(d.ITCAvl, "N") {
			r.Note = strings.TrimSpace(r.Note + " · ITC not available as per 2B")
		}
		addRow(r)
	}
	for i, d := range docs {
		if used[i] {
			continue
		}
		r := reconRow{Status: "portal", CTIN: d.CTIN, Name: d.Name, PortNo: d.No, PortDt: d.Date, PortTax: r2(d.Tax.sum()), PortVal: d.Val, ITCAvl: d.ITCAvl,
			Note: "In GSTR-2B but not in the purchase book"}
		if d.Kind != "INV" {
			r.Note = map[string]string{"CN": "Credit note from supplier – reduce ITC", "DN": "Debit note from supplier"}[d.Kind]
			if d.Kind == "CN" {
				r.PortTax = -r.PortTax
			}
		}
		if strings.EqualFold(d.Rev, "Y") {
			r.Note += " (reverse charge)"
		}
		addRow(r)
	}
	order := map[string]int{"value": 0, "date": 1, "books": 2, "portal": 3, "matched": 4}
	sort.SliceStable(res.Rows, func(i, j int) bool {
		if order[res.Rows[i].Status] != order[res.Rows[j].Status] {
			return order[res.Rows[i].Status] < order[res.Rows[j].Status]
		}
		return res.Rows[i].Name < res.Rows[j].Name
	})
	for k, v := range res.Tax {
		res.Tax[k] = r2(v)
	}
	return res
}

/* ---------------- 3B set-off plan ---------------- */

type offsetPlan struct {
	PdCash  []map[string]any `json:"pdcash"`
	PdITC   map[string]any   `json:"pditc"`
	NetTax  []any            `json:"nettaxpay"`
	Cash    tax4             `json:"cash"`    // cash needed per head (tax + interest + fee)
	CashBal tax4             `json:"cashBal"` // cash ledger balance per head
	Short   tax4             `json:"short"`   // challan needed
	ITCBal  tax4             `json:"itcBal"`  // credit available for set-off
	ITCUsed tax4             `json:"itcUsed"` // per credit head
	Liab    tax4             `json:"liab"`    // other than reverse charge, tax
	Notes   []string         `json:"notes"`
}

// planOffset: Sec 49(5) / Rule 88A order; Rule 86B minimum cash when ticked in the abstract.
func planOffset(details, ledger map[string]any, minCash tax4, addMonthITC bool) *offsetPlan {
	p := &offsetPlan{PdITC: map[string]any{}}
	txp, _ := details["tx_pmt"].(map[string]any)
	rows := jarr(txp["net_tax_pay"])
	if len(rows) == 0 {
		rows = jarr(txp["tx_py"])
	}
	heads := []string{"igst", "cgst", "sgst", "cess"}
	itc, _ := ledger["itc_bal"].(map[string]any)
	cash, _ := ledger["cash_bal"].(map[string]any)
	for h, n := range heads {
		p.ITCBal[h] = jnum(itc, n+"_bal")
		p.CashBal[h] = jnum(cash, n+"_tot_bal")
	}
	if addMonthITC {
		if ie, ok := details["itc_elg"].(map[string]any); ok {
			if nt, ok := ie["itc_net"].(map[string]any); ok {
				for h, n := range []string{"iamt", "camt", "samt", "csamt"} {
					p.ITCBal[h] += jnum(nt, n)
				}
			}
		}
		p.Notes = append(p.Notes, "Credit for set-off = credit ledger balance + this month's net ITC (table 4C).")
	}
	var other map[string]any
	part := func(r map[string]any, head, f string) float64 {
		x, _ := r[head].(map[string]any)
		return math.Round(jnum(x, f))
	}
	for _, r := range rows {
		hd := func(n string) map[string]any {
			return map[string]any{"intr": part(r, n, "intr"), "tx": part(r, n, "tx"), "fee": part(r, n, "fee")}
		}
		p.NetTax = append(p.NetTax, map[string]any{"trans_typ": int(anyNum(r["trans_typ"])), "trans_desc": firstNonEmpty(str(r["trans_desc"]), str(r["tran_desc"])),
			"liab_ldg_id": int(anyNum(r["liab_ldg_id"])), "igst": hd("igst"), "cgst": hd("cgst"), "sgst": hd("sgst"), "cess": hd("cess")})
		if str(r["trans_typ"]) == "30002" {
			other = r
		}
	}
	for h := 0; h < 4; h++ { // whole rupees
		p.ITCBal[h], p.CashBal[h] = math.Floor(p.ITCBal[h]), math.Floor(p.CashBal[h])
	}
	var L tax4
	if other != nil {
		for h, n := range heads {
			L[h] = math.Max(0, part(other, n, "tx")-minCash[h])
		}
	}
	p.Liab = L
	A := p.ITCBal
	var used [4][4]float64
	take := func(from, to int, amount float64) {
		amount = math.Max(0, math.Min(amount, math.Min(A[from], L[to])))
		amount = math.Floor(amount)
		used[from][to] += amount
		A[from] -= amount
		L[to] -= amount
	}
	// IGST credit: IGST, then CGST / SGST where their own credit falls short, then the rest
	take(0, 0, L[0])
	take(0, 1, L[1]-A[1])
	take(0, 2, L[2]-A[2])
	take(0, 1, L[1])
	take(0, 2, L[2])
	// CGST credit: CGST then IGST; SGST credit: SGST then IGST (never CGST <-> SGST)
	take(1, 1, L[1])
	take(2, 2, L[2])
	take(1, 0, L[0])
	take(2, 0, L[0])
	take(3, 3, L[3])
	ldg := func(r map[string]any) int {
		if r == nil {
			return 0
		}
		return int(anyNum(r["liab_ldg_id"]))
	}
	p.PdITC = map[string]any{"liab_ldg_id": ldg(other), "trans_typ": 30002,
		"i_pdi": r2(used[0][0]), "i_pdc": r2(used[0][1]), "i_pds": r2(used[0][2]),
		"c_pdi": r2(used[1][0]), "c_pdc": r2(used[1][1]), "s_pdi": r2(used[2][0]), "s_pds": r2(used[2][2]), "cs_pdcs": r2(used[3][3])}
	for f := 0; f < 4; f++ {
		for t := 0; t < 4; t++ {
			p.ITCUsed[f] += used[f][t]
		}
	}
	for _, r := range rows {
		tt := str(r["trans_typ"])
		var tx tax4
		for h, n := range heads {
			tx[h] = part(r, n, "tx")
		}
		if tt == "30002" {
			for t := 0; t < 4; t++ {
				var u float64
				for f := 0; f < 4; f++ {
					u += used[f][t]
				}
				tx[t] = math.Max(0, tx[t]-u)
			}
		}
		pc := map[string]any{"liab_ldg_id": int(anyNum(r["liab_ldg_id"])), "trans_typ": int(anyNum(r["trans_typ"])),
			"ipd": r2(tx[0]), "cpd": r2(tx[1]), "spd": r2(tx[2]), "cspd": r2(tx[3]),
			"i_intrpd": part(r, "igst", "intr"), "c_intrpd": part(r, "cgst", "intr"), "s_intrpd": part(r, "sgst", "intr"), "cs_intrpd": part(r, "cess", "intr"),
			"c_lfeepd": part(r, "cgst", "fee"), "s_lfeepd": part(r, "sgst", "fee")}
		p.PdCash = append(p.PdCash, pc)
		for h, n := range heads {
			p.Cash[h] += tx[h] + part(r, n, "intr") + part(r, n, "fee")
		}
	}
	for h := 0; h < 4; h++ {
		p.Cash[h] = r2(p.Cash[h])
		p.Short[h] = r2(math.Max(0, p.Cash[h]-p.CashBal[h]))
		p.ITCUsed[h] = r2(p.ITCUsed[h])
	}
	if p.Short.sum() > 0 {
		p.Notes = append(p.Notes, fmt.Sprintf("Cash ledger is short by Rs %s – create a challan (PMT-06) on the GST portal, pay, then refresh the ledger here.", inrFmt(p.Short.sum())))
	}
	if minCash.sum() > 0 {
		p.Notes = append(p.Notes, fmt.Sprintf("Rule 86B: Rs %s kept for payment in cash.", inrFmt(minCash.sum())))
	}
	return p
}

/* ---------------- endpoints ---------------- */

func (a *App) filingClient(w http.ResponseWriter, u *User, cid, month string) *Client {
	if !validMonth(month) {
		fail(w, 400, "Choose the month.")
		return nil
	}
	return a.gspClient(w, u, cid)
}

// GET /api/filing?client=&month=
func (a *App) filingGet(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	month := q.Get("month")
	if !validMonth(month) {
		month = time.Now().AddDate(0, -1, 0).Format("2006-01")
	}
	c := a.filingClient(w, u, q.Get("client"), month)
	if c == nil {
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	f := a.st.filing(c.ID, month)
	payload, issues, perr := a.g1Payload(c, month, f)
	var tot map[string]float64
	if perr == nil {
		tot = g1Totals(payload)
	}
	b3 := a.build3B(c, month)
	due := dueFor(c, month)
	d1, d3 := due.G1, due.G3
	wk, _ := a.st.gstWork(c.ID, month)
	out := map[string]any{"month": month, "rec": f.view(), "g1Totals": tot, "g1Issues": issues, "g3": b3.Payload, "g3Notes": b3.Notes,
		"abs":  map[string]any{"netOut": b3.Abs.NetOut, "itcMonth": b3.Abs.ITCMonth, "deposit": b3.Abs.Deposit, "minCash": b3.Abs.MinCash, "source": b3.Abs.Source},
		"due1": d1, "due3": d3, "dues": due, "ledger": func() *portalLedger {
			if wk.Portal != nil {
				return wk.Portal.Ledger
			}
			return nil
		}(), "aato5": c.AATOAbove5Cr, "session": a.st.gspStatusOf(c.ID), "gstUser": c.Portal.GstUser, "checks": a.filingChecks(c, month, f),
		"g2b": wk.G2B, "a2": func() *portal2A {
			if wk.Portal != nil {
				return wk.Portal.A2
			}
			return nil
		}(), "gstAbstract": c.GstAbstract, "aiReady": a.st.GSP.AIKeyEnc != "" && !a.st.GSP.AIOff,
		"keys": a.st.gspKeysCL(c.ID), "gsp": a.st.gspViaCL(c.ID), "pilot": a.st.GSP.TPClients[c.ID] && a.st.GSP.Provider != "taxpro", "public": a.st.publicReady(), "via": a.st.publicVia(), "env": a.st.gspEnvCL(c.ID), "tracked": a.st.GSP.Tracked[c.ID], "canFile": u.Role == "admin" || a.st.GSP.StaffCanFile,
		"defaultPan": func() string {
			if s := a.st.GSP.Sessions[c.ID]; s != nil && s.SignPAN != "" {
				return s.SignPAN
			}
			return c.GSTIN[2:12]
		}()}
	if perr != nil {
		out["g1Err"] = perr.Error()
	}
	sel := a.st.selDocs(c, month)
	out["sel"], out["selCounts"], out["admin"] = sel, selCounts(sel), u.Role == "admin"
	jsonOut(w, 200, out)
}

// POST /api/filing/g1upload (multipart: client, month, file) – a GSTR-1 JSON (offline tool / other software)
func (a *App) filingG1Upload(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 40<<20)
	if err := r.ParseMultipartForm(40 << 20); err != nil {
		fail(w, 400, "The file is too large.")
		return
	}
	month := r.FormValue("month")
	c := a.filingClient(w, u, r.FormValue("client"), month)
	if c == nil {
		return
	}
	file, fh, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Choose the file.")
		return
	}
	defer file.Close()
	var m map[string]any
	if err := json.NewDecoder(file).Decode(&m); err != nil {
		fail(w, 400, "Not a JSON file.")
		return
	}
	if d, ok := m["data"].(map[string]any); ok && m["b2b"] == nil {
		m = d
	}
	if g := str(m["gstin"]); g != "" && !strings.EqualFold(g, c.GSTIN) {
		fail(w, 400, "This GSTR-1 is for "+g+", not "+c.GSTIN+".")
		return
	}
	_, _, fp := ymPath(month)
	if p := str(m["fp"]); p != "" && p != fp {
		fail(w, 400, "This GSTR-1 is for period "+p+", not "+fp+".")
		return
	}
	b, _ := json.Marshal(m)
	a.st.mu.Lock()
	f := a.st.filing(c.ID, month)
	f.G1.Upload, f.G1.UploadName, f.G1.Source = b, fh.Filename, "upload"
	f.log(u.Name, "GSTR-1", "upload", "JSON "+fh.Filename+" will be saved instead of the books", true)
	a.st.persist("filing")
	a.st.mu.Unlock()
	jsonOut(w, 200, map[string]any{"ok": true, "totals": g1Totals(m)})
}

type filIn struct {
	Client, Month, Action, OTP, PAN, Confirm, Source string
	Plan                                             *offsetPlan
	AddMonthITC                                      *bool
	Nil                                              bool
	Paid                                             bool // GSTR-3B: tax already paid (set off) on the GST portal
}

func (a *App) filingStep(w http.ResponseWriter, r *http.Request, u *User, ret string) {
	var in filIn
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	mx, _ := filMu.LoadOrStore(c.ID, &sync.Mutex{})
	lk := mx.(*sync.Mutex)
	if !lk.TryLock() {
		fail(w, 409, "Another GST portal step is running for this client – try again in a moment.")
		return
	}
	defer lk.Unlock()
	y, m, fp := ymPath(in.Month)
	gstr := map[string]string{"g1": "gstr-1", "g3": "gstr-3b"}[ret]
	label := map[string]string{"g1": "GSTR-1", "g3": "GSTR-3B"}[ret]
	base := "/gst/compliance/tax-payer/gstrs/" + gstr + "/" + y + "/" + m
	a.st.mu.Lock()
	f := a.st.filing(c.ID, in.Month)
	R := &f.G1
	if ret == "g3" {
		R = &f.G3
	}
	a.st.mu.Unlock()
	done := func(msg string, ok bool) {
		a.st.mu.Lock()
		if ok {
			R.LastErr, R.LastReq = "", ""
		}
		f.log(u.Name, label, in.Action, msg, ok)
		R.Updated = now()
		a.st.persist("filing")
		a.st.mu.Unlock()
	}
	var sent any // request body of the step, kept when it fails
	gerr := func(err error) {
		a.st.mu.Lock()
		R.LastErr, R.LastReq = trunc(err.Error(), 500), ""
		if sent != nil {
			b, _ := json.MarshalIndent(sent, "", " ")
			R.LastReq = in.Action + " → " + trunc(string(b), 30000)
		}
		a.st.mu.Unlock()
		done(err.Error(), false)
		code := 502
		var ge *gspError
		if errors.As(err, &ge) && ge.Code == "NOSESSION" {
			code = 412 // not 401: that would sign the user out of Billing
		}
		fail(w, code, err.Error())
	}
	reply := func(extra map[string]any) {
		a.st.mu.RLock()
		out := map[string]any{"rec": f.view()}
		a.st.mu.RUnlock()
		for k, v := range extra {
			out[k] = v
		}
		jsonOut(w, 200, out)
	}
	if R.Stage == "filed" && in.Action != "status" && in.Action != "details" && in.Action != "summary" {
		fail(w, 400, label+" for "+fmtMonth(in.Month)+" is already filed (ARN "+R.ARN+").")
		return
	}
	saveRef := func(d map[string]any, stage, act string) {
		a.st.mu.Lock()
		R.Ref, R.RefAct, R.Stage, R.Status, R.ErrReport = str(inner(d)["reference_id"]), act, stage, "", nil
		a.st.mu.Unlock()
	}
	switch in.Action {
	case "save":
		var body []byte
		var parts [][]byte
		a.st.mu.Lock()
		if ret == "g1" {
			if in.Source == "books" || in.Source == "upload" {
				f.G1.Source = in.Source
			}
			p, _, err := a.g1Payload(c, in.Month, f)
			if err != nil {
				a.st.mu.Unlock()
				fail(w, 400, err.Error())
				return
			}
			R.Sent = g1Totals(p)
			parts = g1Split(p)
			body = parts[0]
			g1PartsMem[c.ID+"|"+in.Month] = parts[1:]
			R.Parts, R.PartsDone = len(parts), 0
		} else {
			b3 := a.build3B(c, in.Month)
			body, _ = json.Marshal(b3.Payload)
			R.Sent = map[string]float64{"tax": r2(b3.Abs.NetOut.sum()), "itc": r2(b3.Abs.ITCMonth.sum())}
		}
		a.st.mu.Unlock()
		if len(body) < 200000 {
			sent = json.RawMessage(body)
		}
		d, err := a.gspCall(c.ID, "POST", base, json.RawMessage(body))
		if err != nil {
			gerr(err)
			return
		}
		saveRef(d, "saving", "save")
		msg := "Sent to the GST portal – checking the result"
		if len(parts) > 1 {
			msg += fmt.Sprintf(" (part 1 of %d)", len(parts))
		}
		done(msg, true)
		reply(map[string]any{"msg": msg})
	case "status":
		if R.Ref == "" {
			fail(w, 400, "Nothing is waiting for a result.")
			return
		}
		d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/"+y+"/"+m+"/status?reference_id="+R.Ref, nil)
		if err != nil {
			gerr(err)
			return
		}
		x := inner(d)
		st := str(x["status_cd"])
		a.st.mu.Lock()
		R.Status = st
		if er, ok := x["error_report"]; ok && er != nil {
			R.ErrReport, _ = json.Marshal(er)
		}
		a.st.mu.Unlock()
		msg := ""
		switch st {
		case "P":
			switch R.RefAct {
			case "save":
				key := c.ID + "|" + in.Month
				a.st.mu.Lock()
				rest := g1PartsMem[key]
				a.st.mu.Unlock()
				if ret == "g1" && len(rest) > 0 {
					d2, err := a.gspCall(c.ID, "POST", base, json.RawMessage(rest[0]))
					if err != nil {
						gerr(err)
						return
					}
					a.st.mu.Lock()
					g1PartsMem[key] = rest[1:]
					R.PartsDone++
					a.st.mu.Unlock()
					saveRef(d2, "saving", "save")
					msg = fmt.Sprintf("Part %d saved – sending part %d of %d", R.PartsDone, R.PartsDone+1, R.Parts)
				} else {
					a.st.mu.Lock()
					R.Stage, R.PartsDone = "saved", R.Parts
					a.st.mu.Unlock()
					msg = "Saved on the GST portal without errors"
				}
			case "proceed":
				a.st.mu.Lock()
				R.Stage = "proceeded"
				a.st.mu.Unlock()
				msg = "Ready to file – get the summary"
			case "reset":
				a.st.mu.Lock()
				R.Stage, R.Summary = "", nil
				a.st.mu.Unlock()
				msg = "Data saved on the GST portal was removed (reset)"
			}
		case "PE", "ER":
			a.st.mu.Lock()
			R.Stage = "error"
			a.st.mu.Unlock()
			msg = map[string]string{"PE": "Saved with errors – some records were rejected", "ER": "Rejected by GSTN"}[st] + " (see the error report)"
		default:
			msg = "Still processing on the GST portal (" + firstNonEmpty(st, "waiting") + ") – check again in a few seconds"
		}
		done(msg, st == "P")
		reply(map[string]any{"msg": msg, "pending": st != "P" && st != "PE" && st != "ER"})
	case "proceed":
		if ret != "g1" {
			fail(w, 400, "Bad request.")
			return
		}
		isNil := map[bool]string{true: "Y", false: "N"}[in.Nil]
		d, err := a.gspCall(c.ID, "POST", base+"/new-proceed?is_nil="+isNil, map[string]any{"gstin": c.GSTIN, "ret_period": fp})
		if err != nil {
			gerr(err)
			return
		}
		saveRef(d, "proceeding", "proceed")
		if R.Ref == "" { // some answers are immediate
			a.st.mu.Lock()
			R.Stage = "proceeded"
			a.st.mu.Unlock()
		}
		done("Proceed to file requested", true)
		reply(map[string]any{"msg": "Proceed to file requested – checking the result"})
	case "reset":
		if strings.TrimSpace(in.Confirm) != "RESET" {
			fail(w, 400, "Type RESET to remove the data saved on the GST portal.")
			return
		}
		d, err := a.gspCall(c.ID, "POST", base+"/reset", map[string]any{"gstin": c.GSTIN, "ret_period": fp})
		if err != nil {
			gerr(err)
			return
		}
		saveRef(d, "saving", "reset")
		done("Reset requested", true)
		reply(map[string]any{"msg": "Reset requested"})
	case "summary", "details":
		path := base
		if ret == "g1" {
			path += "?summary_type=long"
		}
		d, err := a.gspCall(c.ID, "GET", path, nil)
		if err != nil {
			gerr(err)
			return
		}
		b, _ := json.Marshal(inner(d))
		a.st.mu.Lock()
		R.Summary = b
		if ret == "g1" && (R.Stage == "proceeded" || R.Stage == "saved") {
			R.Stage = "ready"
		}
		a.st.mu.Unlock()
		done(map[string]string{"g1": "Summary fetched from the GST portal", "g3": "GSTR-3B details fetched"}[ret], true)
		reply(nil)
	case "ledger":
		d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/ledgers/bal/"+y+"/"+m, nil)
		if err != nil {
			gerr(err)
			return
		}
		b, _ := json.Marshal(inner(d))
		a.st.mu.Lock()
		R.Ledger = b
		a.st.mu.Unlock()
		done("Cash / credit ledger balance fetched", true)
		reply(nil)
	case "plan":
		if ret != "g3" || len(R.Summary) == 0 || len(R.Ledger) == 0 {
			fail(w, 400, "Fetch the GSTR-3B details and the ledger balance first.")
			return
		}
		var det, led map[string]any
		json.Unmarshal(R.Summary, &det)
		json.Unmarshal(R.Ledger, &led)
		a.st.mu.RLock()
		wk, _ := a.st.gstWork(c.ID, in.Month)
		res := a.st.computeAbstract(c, wk)
		a.st.mu.RUnlock()
		add := in.AddMonthITC == nil || *in.AddMonthITC
		p := planOffset(det, led, res.MinCash, add)
		b, _ := json.Marshal(p)
		a.st.mu.Lock()
		R.Plan = b
		a.st.mu.Unlock()
		reply(map[string]any{"plan": p})
	case "offset":
		if ret != "g3" || in.Plan == nil {
			fail(w, 400, "Make the set-off plan first.")
			return
		}
		if in.Plan.Short.sum() > 0 {
			fail(w, 400, "Cash ledger is short – pay the challan first, then refresh the ledger and the plan.")
			return
		}
		body := map[string]any{"pdcash": in.Plan.PdCash, "pditc": in.Plan.PdITC, "nettaxpay": in.Plan.NetTax}
		sent = body
		if _, err := a.gspCall(c.ID, "POST", base+"/offset-liability", body); err != nil {
			gerr(err)
			return
		}
		b, _ := json.Marshal(in.Plan)
		a.st.mu.Lock()
		R.Stage, R.Plan = "offset", b
		a.st.mu.Unlock()
		done("Tax paid – ITC and cash set off", true)
		reply(map[string]any{"msg": "Set-off done. Fetch the details again, then file."})
	case "evcotp":
		pan := strings.ToUpper(strings.TrimSpace(in.PAN))
		if !regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`).MatchString(pan) {
			fail(w, 400, "Enter the PAN of the authorised signatory.")
			return
		}
		if _, err := a.gspCall(c.ID, "POST", "/gst/compliance/tax-payer/evc/otp?gstr="+gstr, map[string]string{"pan": pan}); err != nil {
			gerr(err)
			return
		}
		a.st.mu.Lock()
		if s := a.st.GSP.Sessions[c.ID]; s != nil {
			s.SignPAN = pan
		}
		a.st.persist("gsp")
		a.st.mu.Unlock()
		done("EVC OTP sent to the authorised signatory", true)
		reply(map[string]any{"msg": "EVC OTP sent to the authorised signatory's mobile / email."})
	case "file":
		a.st.mu.RLock()
		canFile := u.Role == "admin" || a.st.GSP.StaffCanFile
		a.st.mu.RUnlock()
		if !canFile {
			fail(w, 403, "Only the admin can file returns (Settings › GST filing).")
			return
		}
		if strings.TrimSpace(in.Confirm) != "FILE" {
			fail(w, 400, "Type FILE to confirm. Filing can't be undone.")
			return
		}
		pan := strings.ToUpper(strings.TrimSpace(in.PAN))
		otp := strings.TrimSpace(in.OTP)
		if pan == "" || len(otp) < 4 || strings.Trim(otp, "0123456789") != "" {
			fail(w, 400, "Enter the signatory PAN and the EVC OTP.")
			return
		}
		if len(R.Summary) == 0 {
			fail(w, 400, map[string]string{"g1": "Get the GSTR-1 summary first.", "g3": "Fetch the GSTR-3B details first."}[ret])
			return
		}
		if ret == "g3" && R.Stage != "offset" && !in.Paid {
			fail(w, 400, "Pay the tax (set-off) first – or tick \"Tax already paid on the GST portal\" if it was paid there.")
			return
		}
		var sum map[string]any
		json.Unmarshal(R.Summary, &sum)
		body := map[string]any{}
		if ret == "g1" {
			for _, k := range []string{"ret_period", "sec_sum", "chksum", "newSumFlag"} {
				if v, ok := sum[k]; ok {
					body[k] = v
				}
			}
			body["gstin"], body["ret_period"] = c.GSTIN, fp
			if _, ok := body["newSumFlag"]; !ok {
				body["newSumFlag"] = true
			}
		} else {
			for _, k := range []string{"ret_period", "inward_sup", "tx_pmt", "sup_details", "intr_ltfee", "inter_sup", "itc_elg", "eco_dtls"} {
				if v, ok := sum[k]; ok {
					body[k] = v
				}
			}
			body["gstin"], body["ret_period"] = c.GSTIN, fp
		}
		sent = body
		d, err := a.gspCall(c.ID, "POST", base+"/file?pan="+pan+"&otp="+otp, body)
		if err != nil {
			low := strings.ToLower(err.Error())
			if strings.Contains(low, "already filed") || strings.Contains(err.Error(), "FIL_02") { // filed earlier (e.g. on the portal): read the ARN
				if list, e2 := a.gspTrack(c, trackFY(in.Month), in.Month); e2 == nil {
					a.st.mu.Lock()
					a.st.applyTracked(c, list)
					a.st.persist("filing")
					a.st.mu.Unlock()
				}
			}
			gerr(err)
			return
		}
		x := inner(d)
		arn := firstNonEmpty(str(x["ack_num"]), str(x["arn"]), str(x["ack_no"]), str(d["ack_num"]), str(d["arn"]))
		b, _ := json.Marshal(d)
		a.st.mu.Lock()
		R.Stage, R.ARN, R.FiledAt, R.FiledBy, R.FileResp = "filed", arn, now(), u.Name, b
		locked := a.st.lockFiled(c, in.Month, ret, arn)
		f.log(u.Name, label, "lock", fmt.Sprintf("%d document(s) of %s locked (filed)", locked, fmtMonth(in.Month)), true)
		if wk := a.st.GstWork[c.ID+"|"+in.Month]; wk != nil {
			if ret == "g1" {
				wk.Gstr1Filed = time.Now().Format("2006-01-02")
			} else {
				wk.Gstr3bFiled = time.Now().Format("2006-01-02")
			}
			a.st.persist("gstwork")
		}
		a.st.mu.Unlock()
		a.audit(r, u, "gst.file", c.Name, label+" "+in.Month+" filed"+optS(arn, " ARN "))
		done(label+" filed"+optS(arn, " · ARN "), true)
		if ret == "g1" { // read the filed return back and compare it with the books
			go func() {
				time.Sleep(20 * time.Second)
				if _, err := a.g1SyncRun(c, in.Month, "auto after filing"); err != nil {
					a.st.mu.Lock()
					a.st.filing(c.ID, in.Month).log("auto after filing", "GSTR-1", "sync", "Compare with the portal: "+err.Error(), false)
					a.st.persist("filing")
					a.st.mu.Unlock()
				}
			}()
		}
		reply(map[string]any{"msg": label + " filed" + optS(arn, " – ARN ")})
	default:
		fail(w, 400, "Unknown step.")
	}
}

func (a *App) filingG1(w http.ResponseWriter, r *http.Request, u *User) { a.filingStep(w, r, u, "g1") }
func (a *App) filingG3(w http.ResponseWriter, r *http.Request, u *User) { a.filingStep(w, r, u, "g3") }

// POST /api/filing/g2b {client, month} – download GSTR-2B, use it as the month's ITC, reconcile.
func (a *App) filingG2B(w http.ResponseWriter, r *http.Request, u *User) {
	var in filIn
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	f, g, err := a.fetch2B(c, in.Month, u.Name)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	a.audit(r, u, "gst.2b", c.Name, in.Month+" GSTR-2B downloaded")
	jsonOut(w, 200, map[string]any{"rec": f.view(), "g2b": g})
}

// POST /api/filing/recon {client, month} – reconcile again (after correcting purchases)
func (a *App) filingRecon(w http.ResponseWriter, r *http.Request, u *User) {
	var in filIn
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
	f := a.st.filing(c.ID, in.Month)
	if len(f.B2B) == 0 {
		fail(w, 400, "Download the GSTR-2B first.")
		return
	}
	f.Recon = a.reconcile(c, in.Month, f.B2B)
	f.Recon.At, f.Recon.By = now(), u.Name
	a.st.persist("filing")
	jsonOut(w, 200, map[string]any{"rec": f.view()})
}

/* ---------------- AI ---------------- */

// POST /api/filing/ai {client, month, action: checks|recon|explain1|explain3|message}
func (a *App) filingAI(w http.ResponseWriter, r *http.Request, u *User) {
	var in filIn
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	if !a.aiReady() {
		fail(w, 400, "AI is not set up – admin: Settings › GST filing (GSP & AI).")
		return
	}
	a.st.mu.Lock()
	f := a.st.filing(c.ID, in.Month)
	ctx := map[string]any{"client": map[string]any{"name": c.Name, "gstin": c.GSTIN, "state": c.StateCode(), "eInvoice": c.EInvoice}, "month": in.Month}
	var task string
	switch in.Action {
	case "checks":
		p, issues, _ := a.g1Payload(c, in.Month, f)
		b3 := a.build3B(c, in.Month)
		ctx["gstr1Totals"] = g1Totals(p)
		ctx["gstr1Issues"] = firstN(issues, 30)
		ctx["gstr3b"] = b3.Payload
		ctx["gstr3bNotes"] = b3.Notes
		ctx["ruleChecks"] = a.filingChecks(c, in.Month, f)
		ctx["abstract"] = map[string]any{"outputTax": b3.Abs.NetOut, "itcMonth": b3.Abs.ITCMonth, "itcTotal": b3.Abs.ITCTotal, "cashPayable": b3.Abs.Deposit, "rcm": b3.Abs.RCM, "purchases": b3.Abs.PurBook}
		if f.Recon != nil {
			ctx["reconCounts"], ctx["reconTax"] = f.Recon.Counts, f.Recon.Tax
		}
		task = `Review this client's GSTR-1 and GSTR-3B for the month before filing. Look for: tax mismatches between GSTR-1 and 3B, ITC claimed beyond GSTR-2B, reverse charge treatment, wrong place of supply, B2C large invoices, nil/exempt classification, missing HSN, Rule 86B, late fee/interest exposure, and anything unusual compared with the figures.
Return {"items":[{"severity":"error|warn|info|ok","title":"short","detail":"what and why (1-3 sentences, with amounts)","action":"what the staff should do"}]} – at most 10 items, most important first. Do not repeat a rule check unless you add something.`
	case "recon":
		if f.Recon == nil {
			a.st.mu.Unlock()
			fail(w, 400, "Download the GSTR-2B first.")
			return
		}
		var rows []reconRow
		for _, x := range f.Recon.Rows {
			if x.Status != "matched" {
				rows = append(rows, x)
			}
		}
		if len(rows) > 300 {
			rows = rows[:300]
		}
		ctx["unmatched"] = rows
		ctx["counts"], ctx["tax"] = f.Recon.Counts, f.Recon.Tax
		task = `These are the purchase-register (books) vs GSTR-2B differences. Status: value = tax differs, date = date differs, books = only in books, portal = only in GSTR-2B.
1) Find likely pairs between "books" and "portal" rows (same supplier, invoice number written differently, typing errors, wrong GSTIN, different month).
2) For each group, say whether ITC can be claimed now, must be deferred until the supplier reports it, or should be reversed, with the reason (Sec 16(2)(aa), Rule 36(4), Sec 16(4) time limit, credit notes from suppliers).
Return {"items":[{"severity":"error|warn|info|ok","title":"supplier / invoice","detail":"finding with amounts","action":"claim / defer / reverse / correct the book entry / ask the supplier"}]} – at most 15 items, biggest amounts first.`
	case "explain1", "explain3":
		R := f.G1
		if in.Action == "explain3" {
			R = f.G3
		}
		var er any
		json.Unmarshal(R.ErrReport, &er)
		var logs []FilLog
		for _, l := range f.Log {
			if !l.OK {
				logs = append(logs, l)
			}
		}
		if len(logs) > 10 {
			logs = logs[len(logs)-10:]
		}
		if er == nil && len(logs) == 0 {
			a.st.mu.Unlock()
			fail(w, 400, "There is no error to explain.")
			return
		}
		ctx["errorReport"], ctx["failedSteps"] = er, logs
		task = `Explain these GSTN / GSP errors to the office staff in plain language: what each error means, which record is affected, and exactly how to fix it in the billing software or on the GST portal.
Return {"items":[{"severity":"error|warn|info","title":"error code – record","detail":"meaning","action":"how to fix"}]}.`
	case "message":
		b3 := a.build3B(c, in.Month)
		ctx["outputTax"], ctx["itc"], ctx["cashPayable"] = b3.Abs.NetOut, b3.Abs.ITCMonth, b3.Abs.Deposit
		ctx["closingITC"] = b3.Abs.ClosingITC
		ctx["gstr1"] = map[string]any{"stage": f.G1.Stage, "arn": f.G1.ARN}
		ctx["gstr3b"] = map[string]any{"stage": f.G3.Stage, "arn": f.G3.ARN}
		d1, d3 := dueDates(in.Month)
		ctx["dueDates"] = map[string]string{"gstr1": d1, "gstr3b": d3}
		if f.Recon != nil {
			ctx["notInGstr2b"] = f.Recon.Tax["books"]
		}
		task = `Write a short WhatsApp message (and below it a slightly more formal email version) from Mukundha Associates to the client about this month's GST: tax payable in cash per head (IGST/CGST/SGST/cess), ITC used, ITC carried forward, filing status / ARN, due dates, and any purchase invoices whose ITC is pending because suppliers have not reported them. Plain, polite, English. Amounts in Indian format with Rs. No placeholders.
Return {"text":"the WhatsApp message\n\n---\n\nthe email"}.`
	default:
		a.st.mu.Unlock()
		fail(w, 400, "Unknown request.")
		return
	}
	a.st.mu.Unlock()
	data, _ := json.Marshal(ctx)
	var out struct {
		Items []aiItem `json:"items"`
		Text  string   `json:"text"`
	}
	if err := a.aiJSON(aiGSTSystem, task+"\n\nDATA:\n"+string(data), 3000, &out); err != nil {
		fail(w, 502, err.Error())
		return
	}
	a.st.mu.Lock()
	model := firstNonEmpty(a.st.GSP.AIModel, aiDefaultModel)
	f.AI[in.Action] = &aiNote{At: now(), By: u.Name, Text: out.Text, Items: out.Items, Model: model}
	a.st.persist("filing")
	a.st.mu.Unlock()
	a.audit(r, u, "gst.ai", c.Name, in.Month+" AI "+in.Action)
	jsonOut(w, 200, map[string]any{"rec": f.view()})
}

// fetch2B: GSTR-2B through the GSP into the month's GST work + reconciliation with the purchases.
func (a *App) fetch2B(c *Client, month, by string) (*FilingRec, *g2bImport, error) {
	y, m, _ := ymPath(month)
	path := "/gst/compliance/tax-payer/gstrs/gstr-2b/" + y + "/" + m
	d, err := a.gspCall(c.ID, "GET", path, nil)
	if err != nil {
		return nil, nil, err
	}
	x := inner(d)
	if dd, ok := x["data"].(map[string]any); ok { // data.data.data
		x = dd
	}
	docdata, _ := x["docdata"].(map[string]any)
	if docdata == nil {
		docdata = map[string]any{}
	}
	if fc := int(anyNum(x["fc"])); fc > 1 || str(d["status_cd"]) == "3" { // large 2B in several files
		for i := 1; i <= fc; i++ {
			d2, err := a.gspCall(c.ID, "GET", fmt.Sprintf("%s?file_number=%d", path, i), nil)
			if err != nil {
				return nil, nil, err
			}
			x2 := inner(d2)
			if dd, ok := x2["data"].(map[string]any); ok {
				x2 = dd
			}
			dd2, _ := x2["docdata"].(map[string]any)
			for k, v := range dd2 {
				arr, _ := docdata[k].([]any)
				more, _ := v.([]any)
				docdata[k] = append(arr, more...)
			}
		}
		x["docdata"] = docdata
	}
	raw, _ := json.Marshal(map[string]any{"data": x})
	g, err := g2bFromJSON(raw)
	if err != nil {
		return nil, nil, errors.New("GSTR-2B: " + err.Error())
	}
	docs := g2bDocs(docdata)
	g.File, g.At, g.By, g.Kind = "downloaded through GSP", now(), by, "api"
	a.st.mu.Lock()
	wk, _ := a.st.gstWork(c.ID, month)
	wk.G2B, wk.ITCOverride, wk.ITC = g, true, g.Tax
	wk.UpdatedBy, wk.UpdatedAt = by, now()
	a.st.GstWork[c.ID+"|"+month] = wk
	f := a.st.filing(c.ID, month)
	f.B2B, f.B2BAt, f.B2BBy = docs, now(), by
	f.Recon = a.reconcile(c, month, docs)
	f.Recon.At, f.Recon.By = now(), by
	f.log(by, "GSTR-2B", "download", fmt.Sprintf("%d documents, ITC Rs %s", len(docs), inrFmt(g.Tax.sum())), true)
	a.st.persist("gstwork")
	a.st.persist("filing")
	a.st.mu.Unlock()
	return f, g, nil
}
