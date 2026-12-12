package main

// 1.10.0:
//   POST /api/gstsync {client, month, steps[]}  – read one client's month from the GST portal in one go:
//        status (track returns), ledger (credit ledger + cash / credit balance), g1 (GSTR-1 vs books),
//        2b (GSTR-2B + reconciliation), 2a (GSTR-2A), g3 (GSTR-3B as on the portal), notices.
//   POST /api/filing/challan {client, month, rows, cpin, …} – the PMT-06 challan prepared / paid for the month.
//   GET  /api/returnpdf?client=&month=&ret=g1|g3&src=auto|portal|books&refresh=1 – GSTR-1 / GSTR-3B as PDF
//        in the layout of the portal's system-generated summary (from the portal data, or a marked draft
//        from the books).

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

type syncStep struct {
	Step string `json:"step"`
	OK   bool   `json:"ok"`
	Msg  string `json:"msg"`
	Sign bool   `json:"sign,omitempty"` // needs the client's OTP session
}

var syncAll = []string{"status", "ledger", "g1", "2b", "2a", "g3", "notices"}

func (a *App) gstSync(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month string
		Steps         []string
	}
	if readBody(r, &in) != nil || !validMonth(in.Month) {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	steps := in.Steps
	if len(steps) == 0 {
		steps = syncAll
	}
	var out []syncStep
	noSession := false
	isNoSession := func(err error) bool {
		var ge *gspError
		return errors.As(err, &ge) && ge.Code == "NOSESSION"
	}
	deadline := time.Now().Add(4 * time.Minute)
	for _, st := range steps {
		if time.Now().After(deadline) {
			out = append(out, syncStep{Step: st, Msg: "not read (time limit) – press Sync again"})
			continue
		}
		if noSession && st != "status" {
			out = append(out, syncStep{Step: st, Msg: "needs the client's GST sign-in (OTP)", Sign: true})
			continue
		}
		res := syncStep{Step: st}
		var err error
		switch st {
		case "status":
			var list []portalFiled
			list, err = a.gspTrack(c, trackFY(in.Month), in.Month)
			if err == nil {
				a.st.mu.Lock()
				n := a.st.applyTracked(c, list)
				a.st.GSP.Tracked[c.ID] = now()
				a.st.persist("filing")
				a.st.persist("gstwork")
				a.st.persist("gsp")
				a.st.mu.Unlock()
				var got []string
				for _, f := range list {
					if f.Month == in.Month {
						got = append(got, f.Ret+" filed "+dmyISO(f.Date))
					}
				}
				res.Msg = firstNonEmpty(strings.Join(got, " · "), "nothing filed for "+fmtMonth(in.Month)+" yet")
				if n > 0 {
					res.Msg += fmt.Sprintf(" (%d updated)", n)
				}
			}
		case "ledger":
			var L *portalLedger
			L, err = a.readLedger(c, in.Month, u.Name)
			if err == nil {
				a.saveLedger(c, in.Month, L)
				res.Msg = fmt.Sprintf("credit ledger: opening ₹%s, closing ₹%s · cash balance today ₹%s", inrFmt(L.OpenITC.sum()), inrFmt(L.CloseITC.sum()), inrFmt(L.CashNow.sum()))
			}
		case "g1":
			var s *g1Sync
			s, err = a.g1SyncRun(c, in.Month, u.Name)
			if err == nil {
				res.Msg = fmt.Sprintf("GSTR-1 on portal: %d matched, %d differ, %d only in books, %d only on portal", s.Counts["matched"], s.Counts["value"], s.Counts["books"], s.Counts["portal"])
				if s.Locked > 0 {
					res.Msg += fmt.Sprintf(" · %d filed document(s) locked", s.Locked)
				}
			}
		case "2b":
			var f *FilingRec
			var g *g2bImport
			f, g, err = a.fetch2B(c, in.Month, u.Name)
			if err == nil {
				res.Msg = fmt.Sprintf("GSTR-2B: %d document(s), ITC ₹%s", len(f.B2B), inrFmt(g.Tax.sum()))
				if f.Recon != nil {
					res.Msg += fmt.Sprintf(" · %d matched, %d only in 2B, %d only in books", f.Recon.Counts["matched"], f.Recon.Counts["portal"], f.Recon.Counts["books"])
				}
			} else if gstnNoData(err) {
				err, res.Msg = nil, "GSTR-2B not generated for this month yet (generated on the 14th)"
			}
		case "2a":
			var A *portal2A
			var D *a2Data
			A, D, err = a.fetch2A(c, in.Month, u.Name)
			if err == nil {
				res.Msg = a2Msg(A, D)
			} else if gstnNoData(err) {
				err, res.Msg = nil, "GSTR-2A: no documents for this month"
			}
		case "g3":
			n := 0
			var note string
			_, note, err = a.portalData(c, in.Month, st, u.Name, true, &n)
			if err == nil {
				res.Msg = map[string]string{"2a": "GSTR-2A read", "g3": "GSTR-3B read from the portal"}[st] + optS(note, " – ")
			}
		case "notices":
			var nr *noticeFetchRes
			nr, err = a.fetchNotices(c, u.Name, false)
			if err == nil {
				res.Msg = fmt.Sprintf("%d notice(s) / order(s) on the portal, %d new", nr.Total, nr.Added)
			}
		default:
			continue
		}
		if err != nil {
			res.Msg = err.Error()
			if isNoSession(err) {
				noSession, res.Sign = true, true
			}
		} else {
			res.OK = true
		}
		out = append(out, res)
	}
	ok := 0
	for _, s := range out {
		if s.OK {
			ok++
		}
	}
	a.audit(r, u, "gst.sync", c.Name, fmt.Sprintf("%s: %d of %d read", in.Month, ok, len(out)))
	jsonOut(w, 200, map[string]any{"steps": out, "ok": ok, "needSignIn": noSession})
}

/* ---------------- PMT-06 challan ---------------- */

// challanRec: the month's challan. Rows: IGST, CGST, SGST/UTGST, Cess × Tax, Interest, Penalty, Fee, Other.
type challanRec struct {
	Rows    [4][5]float64 `json:"rows"`
	Reason  string        `json:"reason,omitempty"` // Monthly payment for quarterly return | Any other payment
	CPIN    string        `json:"cpin,omitempty"`
	Created string        `json:"created,omitempty"` // challan date
	CIN     string        `json:"cin,omitempty"`
	PaidOn  string        `json:"paidOn,omitempty"`
	Mode    string        `json:"mode,omitempty"` // Net banking | UPI | Card | NEFT/RTGS | OTC
	Bank    string        `json:"bank,omitempty"`
	BRN     string        `json:"brn,omitempty"`
	Notes   string        `json:"notes,omitempty"`
	By      string        `json:"by,omitempty"`
	At      int64         `json:"at,omitempty"`
}

func (a *App) filingChallan(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month string
		Pay           challanRec
		Clear         bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	p := in.Pay
	for i := range p.Rows {
		for j := range p.Rows[i] {
			if p.Rows[i][j] < 0 || math.IsNaN(p.Rows[i][j]) || p.Rows[i][j] > 1e11 {
				fail(w, 400, "Challan amounts must be zero or more.")
				return
			}
			p.Rows[i][j] = math.Round(p.Rows[i][j])
		}
	}
	trim := func(s string, n int) string {
		s = strings.TrimSpace(s)
		if len(s) > n {
			s = s[:n]
		}
		return s
	}
	p.CPIN, p.CIN, p.BRN = strings.ToUpper(trim(p.CPIN, 20)), strings.ToUpper(trim(p.CIN, 30)), trim(p.BRN, 40)
	p.Mode, p.Bank, p.Reason, p.Notes = trim(p.Mode, 30), trim(p.Bank, 80), trim(p.Reason, 80), trim(p.Notes, 1000)
	for _, d := range []*string{&p.Created, &p.PaidOn} {
		if *d != "" {
			if _, err := time.Parse("2006-01-02", *d); err != nil {
				*d = ""
			}
		}
	}
	p.By, p.At = u.Name, now()
	a.st.mu.Lock()
	f := a.st.filing(c.ID, in.Month)
	if in.Clear {
		f.Pay = nil
	} else {
		f.Pay = &p
		tot := 0.0
		for i := range p.Rows {
			for j := range p.Rows[i] {
				tot += p.Rows[i][j]
			}
		}
		f.log(u.Name, "PMT-06", "challan", fmt.Sprintf("Rs %s%s%s", inrFmt(tot), optS(p.CPIN, " · CPIN "), optS(p.CIN, " · CIN ")), true)
	}
	a.st.persist("filing")
	out := f.view()
	a.st.mu.Unlock()
	a.audit(r, u, "gst.challan", c.Name, in.Month+optS(p.CPIN, " CPIN ")+optS(p.CIN, " CIN "))
	jsonOut(w, 200, map[string]any{"rec": out})
}

/* ---------------- GSTR-1 / GSTR-3B PDF ---------------- */

type pdfRow struct {
	Label string
	N     int
	Tx    float64
	T     tax4
	Bold  bool
	Head  bool // section heading (no numbers)
	NoN   bool // no record count
}

func wrapWords(s string, n int) []string {
	var out []string
	line := ""
	for _, w := range strings.Fields(s) {
		if line != "" && len(line)+1+len(w) > n {
			out = append(out, line)
			line = w
			continue
		}
		if line != "" {
			line += " "
		}
		line += w
	}
	if line != "" {
		out = append(out, line)
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

type retPDF struct {
	p *pdfDoc
	y float64
}

func (q *retPDF) need(h float64) {
	if q.y-h < 50 {
		q.p.page()
		q.y = 806
	}
}

func (q *retPDF) header(form, sub, rule string, c *Client, month, arn, arnDate string, draft string) {
	p := q.p
	p.page()
	p.text(297.5, 812, form, 13, true, "c")
	p.text(297.5, 798, rule, 8, false, "c")
	p.text(297.5, 785, sub, 9, true, "c")
	y := 766.0
	t, _ := time.Parse("2006-01", month)
	fy := t.Year()
	if t.Month() < 4 {
		fy--
	}
	kv := [][2]string{{"Financial year", fyLabel(fy)}, {"Tax period", t.Format("January")},
		{"1. GSTIN", c.GSTIN}, {"2(a). Legal name of the registered person", firstNonEmpty(c.LegalName, c.Name)},
		{"2(b). Trade name, if any", c.Name}, {"2(c). ARN", firstNonEmpty(arn, "-")}, {"2(d). Date of ARN", firstNonEmpty(arnDate, "-")}}
	for _, x := range kv {
		p.rect(36, y-4, 523, 14, 0.95, 0.96, 0.98)
		p.text(42, y, x[0], 8, true, "l")
		p.text(300, y, x[1], 8.5, false, "l")
		y -= 15
	}
	if draft != "" {
		y -= 2
		p.rect(36, y-5, 523, 16, 1, 0.93, 0.85)
		p.textRGB(297.5, y, draft, 8.5, true, "c", 0.6, 0.25, 0)
		y -= 18
	}
	q.y = y - 6
}

// table: description column + optional records column + amount columns
func (q *retPDF) table(title string, heads []string, rows []pdfRow, withN bool, txCol bool) {
	p := q.p
	q.need(60)
	p.rect(36, q.y-5, 523, 16, 0.06, 0.24, 0.2)
	p.textRGB(42, q.y, title, 8.5, true, "l", 1, 1, 1)
	q.y -= 18
	// right edges
	nAmt := len(heads)
	descR := 230.0
	if !withN {
		descR = 250
	}
	edges := make([]float64, nAmt)
	start := descR + 10
	if withN {
		start = 268
	}
	wcol := (559 - start) / float64(nAmt)
	for i := range edges {
		edges[i] = start + wcol*float64(i+1)
	}
	p.rect(36, q.y-4, 523, 14, 0.86, 0.93, 0.88)
	p.text(42, q.y, "Description", 7.5, true, "l")
	if withN {
		p.text(262, q.y, "Records", 7.5, true, "r")
	}
	for i, h := range heads {
		p.text(edges[i]-3, q.y, h, 7.5, true, "r")
	}
	q.y -= 14
	f := inr2
	maxCh := 52
	if !withN {
		maxCh = 58
	}
	for _, r := range rows {
		lines := wrapWords(r.Label, maxCh)
		h := float64(len(lines))*9.5 + 4
		q.need(h + 4)
		if r.Head {
			p.rect(36, q.y-h+9, 523, h, 0.96, 0.97, 0.97)
		}
		for i, l := range lines {
			p.text(42, q.y-float64(i)*9.5, l, 7.5, r.Bold || r.Head, "l")
		}
		if !r.Head {
			if withN && !r.NoN {
				p.text(262, q.y, itoa(r.N), 7.5, r.Bold, "r")
			}
			vals := []float64{}
			if txCol {
				vals = append(vals, r.Tx)
			}
			vals = append(vals, r.T[0], r.T[1], r.T[2], r.T[3])
			for i := 0; i < len(edges) && i < len(vals); i++ {
				p.text(edges[i]-3, q.y, f(vals[i]), 7.5, r.Bold, "r")
			}
		}
		q.y -= h
		p.line(36, q.y+7, 559, q.y+7, 0.85)
	}
	q.y -= 8
}

func (q *retPDF) note(s string) {
	for _, l := range wrapWords(s, 120) {
		q.need(12)
		q.p.textRGB(42, q.y, l, 7, false, "l", 0.35, 0.35, 0.35)
		q.y -= 10
	}
}

// g1PDFRows: table-wise summary of a GSTR-1 in GSTN JSON format (portal data or books payload).
func g1PDFRows(p map[string]any) []pdfRow {
	type acc struct {
		n  int
		tx float64
		t  tax4
	}
	add := func(x *acc, tx float64, t tax4, sign float64) {
		x.n++
		x.tx += tx * sign
		for i := range t {
			x.t[i] += t[i] * sign
		}
	}
	var b2b, b2bR, sez, de, b2cl, exp, b2cs, cdnr, cdnur, hsn acc
	for _, g := range jarr(p["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			tx, t := itmsTax(jarr(inv["itms"]), false)
			switch typ := strings.ToUpper(jstr(inv, "inv_typ")); {
			case typ == "SEWP" || typ == "SEWOP":
				add(&sez, tx, t, 1)
			case typ == "DE":
				add(&de, tx, t, 1)
			case strings.EqualFold(jstr(inv, "rchrg"), "Y"):
				add(&b2bR, tx, t, 1)
			default:
				add(&b2b, tx, t, 1)
			}
		}
	}
	for _, g := range jarr(p["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			tx, t := itmsTax(jarr(inv["itms"]), false)
			add(&b2cl, tx, t, 1)
		}
	}
	for _, g := range jarr(p["exp"]) {
		for _, inv := range jarr(g["inv"]) {
			tx, t := itmsTax(jarr(inv["itms"]), false)
			add(&exp, tx, t, 1)
		}
	}
	for _, x := range jarr(p["b2cs"]) {
		add(&b2cs, jnum(x, "txval"), tax4{jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "csamt")}, 1)
	}
	ns := func(n map[string]any) float64 {
		if strings.ToUpper(jstr(n, "ntty")) == "C" {
			return -1
		}
		return 1
	}
	for _, g := range jarr(p["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			tx, t := itmsTax(jarr(n["itms"]), false)
			add(&cdnr, tx, t, ns(n))
		}
	}
	for _, n := range jarr(p["cdnur"]) {
		tx, t := itmsTax(jarr(n["itms"]), false)
		add(&cdnur, tx, t, ns(n))
	}
	hs := []map[string]any{}
	switch h := p["hsn"].(type) {
	case map[string]any:
		hs = append(hs, jarr(h["data"])...)
		hs = append(hs, jarr(h["hsn_b2b"])...)
		hs = append(hs, jarr(h["hsn_b2c"])...)
	case []any:
		hs = jarr(h)
	}
	for _, x := range hs {
		add(&hsn, jnum(x, "txval"), tax4{jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "csamt")}, 1)
	}
	row := func(l string, x acc) pdfRow {
		return pdfRow{Label: l, N: x.n, Tx: r2(x.tx), T: tax4{r2(x.t[0]), r2(x.t[1]), r2(x.t[2]), r2(x.t[3])}}
	}
	rows := []pdfRow{
		row("4A - Taxable outward supplies made to registered persons (other than reverse charge supplies) - B2B Regular", b2b),
		row("4B - Taxable outward supplies made to registered persons attracting tax on reverse charge - B2B Reverse charge", b2bR),
		row("5 - Taxable outward inter-State supplies made to unregistered persons (invoice value more than Rs 1 lakh) - B2CL (Large)", b2cl),
		row("6A - Exports (with / without payment of tax)", exp),
		row("6B - Supplies made to SEZ unit or SEZ developer - SEZWP / SEZWOP", sez),
		row("6C - Deemed exports - DE", de),
		row("7 - Taxable supplies (net of debit / credit notes) to unregistered persons other than Table 5 - B2CS (Others)", b2cs),
		row("9B - Credit / Debit notes (Registered) - CDNR (net)", cdnr),
		row("9B - Credit / Debit notes (Unregistered) - CDNUR (net)", cdnur),
	}
	var tot acc
	for _, r := range rows {
		tot.n += r.N
		tot.tx += r.Tx
		for i := range r.T {
			tot.t[i] += r.T[i]
		}
	}
	// 1.23.0: Table 8 – nil rated, exempted and non-GST outward supplies (value only)
	var nilA acc
	nilSec := p["nil"]
	if m, ok := nilSec.(map[string]any); ok {
		nilSec = m["inv"]
	}
	for _, x := range jarr(nilSec) {
		nilA.n++
		nilA.tx += jnum(x, "expt_amt") + jnum(x, "nil_amt") + jnum(x, "ngsup_amt")
	}
	rows = append(rows, pdfRow{Label: "Total liability (outward supplies other than reverse charge, net of notes)", N: tot.n, Tx: r2(tot.tx - b2bR.tx), T: tax4{r2(tot.t[0] - b2bR.t[0]), r2(tot.t[1] - b2bR.t[1]), r2(tot.t[2] - b2bR.t[2]), r2(tot.t[3] - b2bR.t[3])}, Bold: true})
	if nilA.n > 0 || nilA.tx != 0 {
		rows = append(rows, pdfRow{Label: "8 - Nil rated, exempted and non-GST outward supplies (value)", N: nilA.n, Tx: r2(nilA.tx)})
	}
	if hsn.n > 0 {
		rows = append(rows, row("12 - HSN-wise summary of outward supplies", hsn))
	}
	return rows
}

func g3Row(label string, m map[string]any, withTx bool) pdfRow {
	x := g3Head(m)
	return pdfRow{Label: label, Tx: x.Txval, T: tax4{x.I, x.C, x.S, x.Cs}}
}

func (a *App) returnPDF(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	month, ret, src := q.Get("month"), q.Get("ret"), firstNonEmpty(q.Get("src"), "auto")
	if ret != "g1" && ret != "g3" {
		fail(w, 400, "ret?")
		return
	}
	c := a.filingClient(w, u, q.Get("client"), month)
	if c == nil {
		return
	}
	if src == "auto" || src == "portalpdf" { // 1.25.0: the GST portal's own PDF when one is kept (Desk Capture / added by hand)
		if b, file, ok := a.portalPDFBytes(c.ID, month, ret); ok {
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Disposition", `attachment; filename="`+strings.ReplaceAll(firstNonEmpty(file, "GST_portal.pdf"), `"`, "")+`"`)
			w.Header().Set("X-PDF-Source", "gst-portal")
			w.Write(b)
			a.audit(r, u, "gst.pdf", c.Name, file+" (GST portal PDF)")
			return
		}
		if src == "portalpdf" {
			fail(w, 404, "The GST portal's own PDF of this return is not kept yet. Download it on the GST portal (Returns Dashboard › View / Download PDF) with Desk Capture on – it is kept here by itself – or add it in Saved GST downloads.")
			return
		}
	}
	pdf, name, used, err := a.makeReturnPDF(c, month, ret, src, q.Get("refresh") == "1", u.Name)
	if err != nil {
		gspFail(w, err)
		return
	}
	w.Header().Set("X-PDF-Source", "mukundha-format")
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(pdf)
	a.audit(r, u, "gst.pdf", c.Name, name+" ("+used+")")
}

var errNoPortalData = errors.New("not read from the GST portal yet – sign in to the client (OTP) and read again")

// makeReturnPDF – src: auto (portal, else books draft) | portal (portal, read now if needed) | books |
// filed (portal data only: as kept, or read now when the client is signed in; never the books).
func (a *App) makeReturnPDF(c *Client, month, ret, src string, refresh bool, by string) ([]byte, string, string, error) {
	var data map[string]any
	used, note := "", ""
	key := c.ID + "|" + month + "|" + ret
	a.st.mu.RLock()
	f := a.st.FL[c.ID+"|"+month]
	var fr FilRet
	if f != nil {
		if ret == "g1" {
			fr = f.G1
		} else {
			fr = f.G3
		}
	}
	pd := a.st.PD[key]
	a.st.mu.RUnlock()
	if (src == "auto" || src == "portal" || src == "filed") && ret == "g3" && fr.Stage == "filed" && len(fr.Summary) > 0 && !refresh {
		if json.Unmarshal(fr.Summary, &data) == nil && data["sup_details"] != nil {
			used = "portal"
		} else {
			data = nil
		}
	}
	if data == nil && (src == "auto" || src == "portal" || src == "filed") && pd != nil && !refresh {
		if json.Unmarshal(pd.Data, &data) == nil {
			used = "portal"
			note = "Read from the GST portal on " + time.UnixMilli(pd.At).In(istZone()).Format("02-01-2006 15:04")
		}
	}
	if data == nil && (src == "portal" || (src == "auto" || src == "filed") && a.st.gspStatusOf(c.ID)["active"] == true || refresh) {
		var err error
		if ret == "g1" {
			var p map[string]any
			p, _, err = a.g1Portal(c, month)
			if err == nil {
				data = p
				b, _ := json.Marshal(p)
				a.st.mu.Lock()
				a.st.PD[key] = &portalDoc{At: now(), By: by, Data: b}
				a.st.persist("portaldata")
				a.st.mu.Unlock()
			}
		} else {
			n := 0
			data, _, err = a.portalData(c, month, "g3", by, true, &n)
		}
		if err != nil {
			if src == "portal" || src == "filed" {
				return nil, "", "", err
			}
			note = "GST portal not read (" + trunc(err.Error(), 90) + ")"
		} else {
			used = "portal"
			note = "Read from the GST portal on " + time.Now().In(istZone()).Format("02-01-2006 15:04")
		}
	}
	if data == nil && (src == "filed" || src == "auto") {
		// 1.22.4: not signed in – build it from the saved GST downloads (gstapi.go) if this return was read before
		if res, err := a.gaRun(c.ID, by, func() (any, error) {
			if ret == "g1" {
				p, _, err := a.g1Portal(c, month)
				return p, err
			}
			n := 0
			p, _, err := a.portalData(c, month, "g3", by, true, &n)
			return p, err
		}); err != nil {
			log.Printf("saved-download fallback %s %s %s: %v", c.ID, month, ret, err)
		} else {
			if p, ok := res.(map[string]any); ok && p != nil {
				data, used, note = p, "portal", "From the saved GST download"
				if b, err := json.Marshal(p); err == nil && ret == "g1" {
					a.st.mu.Lock()
					a.st.PD[key] = &portalDoc{At: now(), By: by, Data: b, Note: note}
					a.st.persist("portaldata")
					a.st.mu.Unlock()
				}
			}
		}
	}
	if data == nil && src == "filed" {
		return nil, "", "", errNoPortalData
	}
	if data == nil {
		a.st.mu.Lock()
		if ret == "g1" {
			ff := a.st.filing(c.ID, month)
			s := ff.G1.Source
			ff.G1.Source = "books"
			data, _, _ = a.g1Payload(c, month, ff)
			ff.G1.Source = s
		} else {
			data = a.build3B(c, month).Payload
		}
		a.st.mu.Unlock()
		used = "books"
	}
	if data == nil {
		data = map[string]any{}
	}
	if b, err := json.Marshal(data); err == nil { // plain JSON types for the readers below
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			data = m
		}
	}
	arnDate := ""
	if fr.FiledAt > 0 {
		arnDate = time.UnixMilli(fr.FiledAt).In(istZone()).Format("02/01/2006")
	}
	a.st.mu.RLock()
	if wk := a.st.GstWork[c.ID+"|"+month]; wk != nil && arnDate == "" {
		if ret == "g1" && wk.Gstr1Filed != "" {
			arnDate = dmyISO(wk.Gstr1Filed)
		}
		if ret == "g3" && wk.Gstr3bFiled != "" {
			arnDate = dmyISO(wk.Gstr3bFiled)
		}
	}
	a.st.mu.RUnlock()
	draft := ""
	if used == "books" {
		draft = "DRAFT - prepared from the books in Billing; this is not the return as on the GST portal"
	} else if fr.Stage != "filed" && arnDate == "" {
		draft = "Data on the GST portal (saved, not yet filed)"
	}
	P := &retPDF{p: newPDF()}
	fn := ""
	if ret == "g1" {
		P.header("Form GSTR-1", "Details of outward supplies of goods or services", "[See rule 59(1)]", c, month, fr.ARN, arnDate, draft)
		P.table("Summary of outward supplies (table-wise)", []string{"Taxable value", "Integrated tax", "Central tax", "State/UT tax", "Cess"}, g1PDFRows(data), true, true)
		fn = "GSTR-1"
	} else {
		P.header("Form GSTR-3B", "Monthly / quarterly return", "[See rule 61(5)]", c, month, fr.ARN, arnDate, draft)
		h5 := []string{"Taxable value", "Integrated tax", "Central tax", "State/UT tax", "Cess"}
		sd := g3Map(data, "sup_details")
		P.table("3.1 Details of outward supplies and inward supplies liable to reverse charge", h5, []pdfRow{
			g3Row("(a) Outward taxable supplies (other than zero rated, nil rated and exempted)", g3Map(sd, "osup_det"), true),
			g3Row("(b) Outward taxable supplies (zero rated)", g3Map(sd, "osup_zero"), true),
			g3Row("(c) Other outward supplies (nil rated, exempted)", g3Map(sd, "osup_nil_exmp"), true),
			g3Row("(d) Inward supplies (liable to reverse charge)", g3Map(sd, "isup_rev"), true),
			g3Row("(e) Non-GST outward supplies", g3Map(sd, "osup_nongst"), true)}, false, true)
		eco := g3Map(data, "eco_dtls")
		if eco != nil {
			P.table("3.1.1 Supplies notified under section 9(5) of the CGST Act", h5, []pdfRow{
				g3Row("(i) Taxable supplies on which electronic commerce operator pays tax u/s 9(5)", g3Map(eco, "eco_sup"), true),
				g3Row("(ii) Taxable supplies made by the registered person through electronic commerce operator u/s 9(5)", g3Map(eco, "eco_reg_sup"), true)}, false, true)
		}
		// 3.2 by place of supply
		is := g3Map(data, "inter_sup")
		var r32 []pdfRow
		for _, k := range [][2]string{{"unreg_details", "Unregistered persons"}, {"comp_details", "Composition taxable persons"}, {"uin_details", "UIN holders"}} {
			list := jarr(is[k[0]])
			sort.Slice(list, func(i, j int) bool { return jstr(list[i], "pos") < jstr(list[j], "pos") })
			for _, x := range list {
				r32 = append(r32, pdfRow{Label: k[1] + " - place of supply " + jstr(x, "pos") + " " + stateNameOf(a, jstr(x, "pos")), Tx: jnum(x, "txval"), T: tax4{jnum(x, "iamt")}})
			}
		}
		if len(r32) == 0 {
			r32 = []pdfRow{{Label: "No inter-State supplies to unregistered / composition / UIN holders", Head: true}}
		}
		P.table("3.2 Inter-State supplies to unregistered persons, composition taxable persons and UIN holders (out of 3.1(a))", []string{"Taxable value", "Integrated tax"}, r32, false, true)
		ie := g3Map(data, "itc_elg")
		ty := func(list []map[string]any, t string) map[string]any {
			for _, x := range list {
				if strings.EqualFold(jstr(x, "ty"), t) {
					return x
				}
			}
			return nil
		}
		avl, rev, inel := jarr(ie["itc_avl"]), jarr(ie["itc_rev"]), jarr(ie["itc_inelg"])
		h4 := []string{"Integrated tax", "Central tax", "State/UT tax", "Cess"}
		net := g3ITC(data)
		r4 := []pdfRow{{Label: "A. ITC available (whether in full or part)", Head: true},
			g3Row("(1) Import of goods", ty(avl, "IMPG"), false), g3Row("(2) Import of services", ty(avl, "IMPS"), false),
			g3Row("(3) Inward supplies liable to reverse charge (other than 1 & 2 above)", ty(avl, "ISRC"), false),
			g3Row("(4) Inward supplies from ISD", ty(avl, "ISD"), false), g3Row("(5) All other ITC", ty(avl, "OTH"), false),
			{Label: "B. ITC reversed", Head: true},
			g3Row("(1) As per rules 38, 42 & 43 of CGST Rules and section 17(5)", ty(rev, "RUL"), false),
			g3Row("(2) Others", ty(rev, "OTH"), false),
			{Label: "C. Net ITC available (A - B)", T: tax4{net.I, net.C, net.S, net.Cs}, Bold: true},
			{Label: "D. Other details", Head: true},
			g3Row("(1) ITC reclaimed which was reversed under Table 4(B)(2) in earlier tax period", ty(inel, "RUL"), false),
			g3Row("(2) Ineligible ITC under section 16(4) & ITC restricted due to PoS rules", ty(inel, "OTH"), false)}
		for i := range r4 {
			r4[i].Tx = 0
		}
		P.table("4. Eligible ITC", h4, shiftNoTx(r4), false, false)
		var inter, intra [2]float64
		for _, x := range jarr(g3Map(data, "inward_sup")["isup_details"]) {
			k := 0
			if strings.EqualFold(jstr(x, "ty"), "NONGST") {
				k = 1
			}
			inter[k] += jnum(x, "inter")
			intra[k] += jnum(x, "intra")
		}
		P.table("5. Values of exempt, nil-rated and non-GST inward supplies", []string{"Inter-State", "Intra-State"}, []pdfRow{
			{Label: "From a supplier under composition scheme, exempt and nil rated supply", T: tax4{inter[0], intra[0]}},
			{Label: "Non-GST supply", T: tax4{inter[1], intra[1]}}}, false, false)
		il := g3Map(data, "intr_ltfee")
		P.table("5.1 Interest and late fee for the current tax period", h4, []pdfRow{
			g3Row("Interest", g3Map(il, "intr_details"), false), g3Row("Late fee", g3Map(il, "ltfee_details"), false)}, false, false)
		// 6.1 payable: 3.1(a)+(b)+(d) and 5.1; paid through ITC / cash as computed
		var pay tax4
		for _, k := range []string{"osup_det", "osup_zero", "isup_rev"} {
			x := g3Head(g3Map(sd, k))
			pay[0] += x.I
			pay[1] += x.C
			pay[2] += x.S
			pay[3] += x.Cs
		}
		rc := g3Head(g3Map(sd, "isup_rev"))
		P.table("6.1 Payment of tax (summary)", h4, []pdfRow{
			{Label: "Tax payable (3.1 a, b and d)", T: pay},
			{Label: "of which reverse charge - to be paid in cash only", T: tax4{rc.I, rc.C, rc.S, rc.Cs}},
			{Label: "Net ITC available (4C) - set off as per section 49 / rule 88A", T: tax4{net.I, net.C, net.S, net.Cs}}}, false, false)
		P.note("Table 6.1 above is a summary. The tax paid through ITC and in cash, head by head, is in the GSTR-3B on the portal (and in Billing: GST workspace > Ledgers & payment).")
		fn = "GSTR-3B"
	}
	if note != "" {
		P.note(note)
	}
	P.note("Generated by Mukundha Billing on " + time.Now().In(istZone()).Format("02-01-2006 15:04") + " for " + c.Name + ". The GST portal remains the authoritative record.")
	_, _, fp := ymPath(month)
	out, name := P.p.bytes(), fmt.Sprintf("%s_%s_%s%s.pdf", fn, c.GSTIN, fp, map[bool]string{true: "_draft", false: "_MB-format"}[used == "books"])
	if used == "portal" { // 1.23.0: every return PDF made from the GST portal data is kept with the saved GST downloads
		lab := map[string]string{"g1": "GSTR-1", "g3": "GSTR-3B"}[ret]
		state := "as on the portal"
		if fr.ARN != "" {
			state = "filed · ARN " + fr.ARN
		}
		a.gaSaveFile(c.ID, month, "Return PDF", lab+" PDF – "+state, "pdf:"+ret+":"+month, name, by, out, 1)
	}
	return out, name, used, nil
}

// shiftNoTx: rows of a table without the taxable-value column (Tx unused)
func shiftNoTx(r []pdfRow) []pdfRow { return r }

func stateNameOf(a *App, code string) string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	if s := a.st.stateMap()[code]; s != nil {
		return "(" + s.Name + ")"
	}
	return ""
}

// inr2: Indian digit grouping with paise, e.g. 1,23,456.50
func inr2(x float64) string {
	x = math.Round(x*100) / 100
	neg := x < 0
	if neg {
		x = -x
	}
	whole := math.Floor(x + 1e-9)
	p := int(math.Round((x - whole) * 100))
	if p == 100 {
		whole++
		p = 0
	}
	s := inrFmt(whole) + fmt.Sprintf(".%02d", p)
	if neg && s != "0.00" {
		s = "-" + s
	}
	return s
}

/* ---------------- bulk download of filed GSTR-1 / GSTR-3B (1.10.1) ---------------- */

// GET /api/returnpdf/bulk?clients=id,id&from=YYYY-MM&to=YYYY-MM&rets=g1,g3&only=filed|all&status=1&json=1
// One ZIP: <Client>_<GSTIN>/<YYYY-MM>/GSTR-1_….pdf (+ the portal JSON), and an index of what was
// included or skipped. Returns are taken from the GST portal data (kept from earlier reads, or read now
// for clients signed in through OTP) – never the books. status=1 first reads the filing status (no OTP).
func (a *App) returnBulk(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	from, to := q.Get("from"), q.Get("to")
	if !validMonth(from) || !validMonth(to) || from > to {
		fail(w, 400, "Choose the months (from – to).")
		return
	}
	months := monthsBetween(from, to)
	if len(months) > 36 {
		fail(w, 400, "At most 36 months at a time.")
		return
	}
	rets := map[string]bool{}
	for _, x := range strings.Split(firstNonEmpty(q.Get("rets"), "g1,g3"), ",") {
		if x == "g1" || x == "g3" {
			rets[x] = true
		}
	}
	onlyFiled := q.Get("only") != "all"
	withJSON := q.Get("json") == "1"
	var clients []*Client
	a.st.mu.RLock()
	for _, id := range strings.Split(q.Get("clients"), ",") {
		if c := a.st.Clients[strings.TrimSpace(id)]; c != nil && len(c.GSTIN) == 15 && u.canClient(c.ID) {
			clients = append(clients, c)
		}
	}
	a.st.mu.RUnlock()
	if len(clients) == 0 || len(rets) == 0 {
		fail(w, 400, "Choose the clients and the returns.")
		return
	}
	sort.Slice(clients, func(i, j int) bool { return clients[i].Name < clients[j].Name })
	if q.Get("status") == "1" { // filing status from the portal (public track API), once per client and FY
		for _, c := range clients {
			done := map[string]bool{}
			for _, m := range months {
				fy := trackFY(m)
				if done[fy] {
					continue
				}
				done[fy] = true
				if list, err := a.gspTrack(c, fy, m); err == nil {
					a.st.mu.Lock()
					a.st.applyTracked(c, list)
					a.st.GSP.Tracked[c.ID] = now()
					a.st.mu.Unlock()
				}
			}
		}
		a.st.mu.Lock()
		a.st.persist("filing")
		a.st.persist("gstwork")
		a.st.persist("gsp")
		a.st.mu.Unlock()
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	idx := [][]string{{"Client", "GSTIN", "Month", "Return", "Result", "ARN", "Filed on", "File"}}
	deadline := time.Now().Add(4 * time.Minute)
	files, skipped := 0, 0
	safe := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if strings.ContainsRune(`\/:*?"<>|`, r) || r < 32 {
				return ' '
			}
			return r
		}, s)
		return strings.Join(strings.Fields(s), " ")
	}
	for _, c := range clients {
		dir := safe(c.Name) + "_" + c.GSTIN
		for _, m := range months {
			d := dueFor(c, m)
			for _, ret := range []string{"g1", "g3"} {
				if !rets[ret] {
					continue
				}
				label := map[string]string{"g1": "GSTR-1", "g3": "GSTR-3B"}[ret]
				if ret == "g1" && d.Freq == "Q" && d.QMonth < 3 {
					label = "IFF"
				}
				add := func(res, arn, on, file string) {
					idx = append(idx, []string{c.Name, c.GSTIN, m, label, res, arn, on, file})
				}
				if d.Freq == "C" || ret == "g3" && d.Freq == "Q" && d.QMonth < 3 {
					continue // no such return for the period
				}
				a.st.mu.RLock()
				var fr FilRet
				if f := a.st.FL[c.ID+"|"+m]; f != nil {
					fr = f.G1
					if ret == "g3" {
						fr = f.G3
					}
				}
				wd := ""
				if wk := a.st.GstWork[c.ID+"|"+m]; wk != nil {
					wd = map[string]string{"g1": wk.Gstr1Filed, "g3": wk.Gstr3bFiled}[ret]
				}
				a.st.mu.RUnlock()
				filed := fr.Stage == "filed" || wd != ""
				on := wd
				if fr.FiledAt > 0 {
					on = time.UnixMilli(fr.FiledAt).In(istZone()).Format("2006-01-02")
				}
				if onlyFiled && !filed {
					if ret == "g1" && d.Freq == "Q" && d.QMonth < 3 {
						continue // IFF not filed – optional
					}
					add("not filed (as per the last status read)", "", "", "")
					skipped++
					continue
				}
				if time.Now().After(deadline) {
					add("not done – time limit; download again (portal data already read is kept)", fr.ARN, on, "")
					skipped++
					continue
				}
				if pb, file, ok := a.portalPDFBytes(c.ID, m, ret); ok { // the GST portal's own PDF first
					if f, err := zw.Create(dir + "/" + m + "/" + firstNonEmpty(file, "GST_portal_"+ret+".pdf")); err == nil {
						f.Write(pb)
						files++
					}
					add("GST portal PDF (kept)", fr.ARN, on, firstNonEmpty(file, "GST_portal_"+ret+".pdf"))
					continue
				}
				pdf, name, _, err := a.makeReturnPDF(c, m, ret, "filed", false, u.Name)
				if err != nil {
					msg := "skipped – " + trunc(err.Error(), 140)
					if strings.Contains(err.Error(), "NOSESSION") || err == errNoPortalData {
						msg = "skipped – not read from the GST portal yet: sign in with OTP (GST month page › GST API sign-in) and download again"
					}
					add(msg, fr.ARN, on, "")
					skipped++
					continue
				}
				path := dir + "/" + m + "/" + name
				if f, err := zw.Create(path); err == nil {
					f.Write(pdf)
					files++
				}
				if withJSON {
					a.st.mu.RLock()
					var raw []byte
					if ret == "g3" && fr.Stage == "filed" && len(fr.Summary) > 0 {
						raw = fr.Summary
					} else if pd := a.st.PD[c.ID+"|"+m+"|"+ret]; pd != nil {
						raw = pd.Data
					}
					a.st.mu.RUnlock()
					if len(raw) > 0 {
						if f, err := zw.Create(strings.TrimSuffix(path, ".pdf") + ".json"); err == nil {
							f.Write(raw)
						}
					}
				}
				res := "included"
				if !filed {
					res = "included – not filed (portal data as saved)"
				}
				add(res, fr.ARN, on, path)
			}
		}
	}
	var csv strings.Builder
	for _, row := range idx {
		for i, x := range row {
			if i > 0 {
				csv.WriteByte(',')
			}
			csv.WriteString(`"` + strings.ReplaceAll(x, `"`, `""`) + `"`)
		}
		csv.WriteString("\r\n")
	}
	if f, err := zw.Create("index.csv"); err == nil {
		f.Write([]byte("\xef\xbb\xbf" + csv.String()))
	}
	zw.Close()
	name := fmt.Sprintf("GST-returns_%s_to_%s_%d-clients.zip", from, to, len(clients))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("X-Files", itoa(files))
	w.Header().Set("X-Skipped", itoa(skipped))
	w.Write(buf.Bytes())
	a.audit(r, u, "gst.pdf.bulk", itoa(len(clients))+" client(s)", fmt.Sprintf("%s–%s: %d file(s), %d skipped", from, to, files, skipped))
}
