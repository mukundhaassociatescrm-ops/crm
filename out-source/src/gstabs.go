package main

// Monthly GST abstract (GSTR-1 / GSTR-3B working) with ITC set-off:
//   output tax from the month's invoices / notes, ITC from purchases (or GSTR-2B figures),
//   Rule 86B minimum cash, set-off in the order of Sec 49(5) & Rule 88A, cash ledger,
//   closing ITC carried to the next month. Enabled per client by the admin.

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// heads: 0 IGST, 1 CGST, 2 SGST, 3 Cess
type tax4 [4]float64

type GstWork struct {
	ClientID    string     `json:"clientId"`
	Month       string     `json:"month"` // YYYY-MM
	Rule86B     bool       `json:"rule86b"`
	MinCashPct  float64    `json:"minCashPct"` // default 1
	OpenITC     tax4       `json:"openItc"`    // electronic credit ledger at the start of the month
	OpenCash    tax4       `json:"openCash"`   // electronic cash ledger at the start of the month
	ITCOverride bool       `json:"itcOverride"`
	ITC         tax4       `json:"itc"`      // month's eligible ITC when typed (e.g. from GSTR-2B)
	Reversal    tax4       `json:"reversal"` // ITC reversed (Rule 37/42/43, ineligible ...)
	Gstr1Filed  string     `json:"gstr1Filed"`
	Gstr3bFiled string     `json:"gstr3bFiled"`
	Notes       string     `json:"notes"`
	Saved       bool       `json:"saved"`
	ClosingITC  tax4       `json:"closingItc"`
	ClosingCash tax4       `json:"closingCash"`
	UpdatedBy   string     `json:"updatedBy"`
	UpdatedAt   int64      `json:"updatedAt"`
	Source      string     `json:"source"`           // books (default) | file – where the output tax comes from
	G1          *g1Import  `json:"g1,omitempty"`     // uploaded GSTR-1 (JSON / Excel workbook)
	G2B         *g2bImport `json:"g2b,omitempty"`    // uploaded GSTR-2B (ITC)
	Portal      *absPortal `json:"portal,omitempty"` // credit ledger / GSTR-2A read from the GST portal
}

type absCmp struct {
	BooksValue float64 `json:"booksValue"`
	BooksTax   tax4    `json:"booksTax"`
	FileValue  float64 `json:"fileValue"`
	FileTax    tax4    `json:"fileTax"`
	Rows       []struct {
		Key, Label        string
		BooksVal, FileVal float64
		BooksTax, FileTax float64
	} `json:"rows"`
}

type absRow struct {
	Key   string  `json:"key"`
	Label string  `json:"label"`
	Count int     `json:"count"`
	Value float64 `json:"value"`
	Tax   tax4    `json:"tax"`
}

type absResult struct {
	Rows        []absRow   `json:"rows"` // output side
	NetOut      tax4       `json:"netOut"`
	NetValue    float64    `json:"netValue"`
	RCM         absRow     `json:"rcm"`
	PurBook     absRow     `json:"purBook"`
	ITCMonth    tax4       `json:"itcMonth"`
	ITCTotal    tax4       `json:"itcTotal"`
	MinCash     tax4       `json:"minCash"`
	Cap         tax4       `json:"cap"`    // liability that may be discharged through ITC
	Used        [4]tax4    `json:"used"`   // used[from][to]
	UsedBy      tax4       `json:"usedBy"` // ITC used per credit head
	UsedOn      tax4       `json:"usedOn"` // ITC used against each liability head
	AfterITC    tax4       `json:"afterItc"`
	CashPayable tax4       `json:"cashPayable"`
	CashUsed    tax4       `json:"cashUsed"`
	Deposit     tax4       `json:"deposit"`
	ClosingCash tax4       `json:"closingCash"`
	ClosingITC  tax4       `json:"closingItc"`
	Hint86B     string     `json:"hint86b"`
	Taxable     float64    `json:"taxable"` // taxable supplies of the month (for Rule 86B)
	Gstr1       []absCount `json:"gstr1"`
	Work        *GstWork   `json:"work"`
	PrevSaved   bool       `json:"prevSaved"`
	Limited     bool       `json:"limited"` // client login: set-off details hidden
	Source      string     `json:"source"`  // books | file (what the output rows are from)
	Cmp         *absCmp    `json:"cmp,omitempty"`
	Status      *absStatus `json:"status,omitempty"` // filing status counts and portal data (admin / staff)
}

type absCount struct {
	Table, Label string
	Count        int
	Value        float64
}

func (t tax4) sum() float64 { return t[0] + t[1] + t[2] + t[3] }
func r0(x float64) float64  { return math.Round(x) }
func ceil0(x float64) float64 {
	return math.Ceil(x - 0.0001)
}

func prevMonth(m string) string {
	t, err := time.Parse("2006-01", m)
	if err != nil {
		return ""
	}
	return t.AddDate(0, -1, 0).Format("2006-01")
}

// defaults for a month: saved work, else opening balances from the previous month's closing
func (s *Store) gstWork(cid, month string) (*GstWork, bool) {
	if w := s.GstWork[cid+"|"+month]; w != nil {
		c := *w
		return &c, s.GstWork[cid+"|"+prevMonth(month)] != nil
	}
	w := &GstWork{ClientID: cid, Month: month, MinCashPct: 1}
	p := s.GstWork[cid+"|"+prevMonth(month)]
	if p != nil {
		w.OpenITC, w.OpenCash, w.Rule86B, w.MinCashPct = p.ClosingITC, p.ClosingCash, p.Rule86B, p.MinCashPct
	}
	return w, p != nil
}

// computeAbstract: caller holds the read lock.
func (s *Store) computeAbstract(c *Client, w *GstWork) *absResult {
	if w.MinCashPct <= 0 {
		w.MinCashPct = 1
	}
	res := &absResult{Work: w}
	rows := map[string]*absRow{
		"b2b": {Key: "b2b", Label: "B2B sales (registered buyers)"},
		"b2c": {Key: "b2c", Label: "B2C sales (unregistered / consumers)"},
		"zr":  {Key: "zr", Label: "Exports / SEZ with payment of IGST"},
		"zro": {Key: "zro", Label: "Exports / SEZ under LUT (no tax)"},
		"ex":  {Key: "ex", Label: "Nil-rated / exempt sales (0% GST, net of notes)"},
		"dn":  {Key: "dn", Label: "Add: Debit notes"},
		"cn":  {Key: "cn", Label: "Less: Credit notes"},
	}
	res.RCM = absRow{Key: "rcm", Label: "Reverse charge on purchases (paid in cash only)"}
	res.PurBook = absRow{Key: "pur", Label: "Taxable purchases as per book"}
	// 1.23.0: 0 % lines of domestic sales / notes are exempt turnover – shown on their own row, not in B2B / B2C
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
		return x
	}
	add := func(r *absRow, v *Voucher) {
		ex := 0.0
		if r.Key == "b2b" || r.Key == "b2c" || r.Key == "dn" || r.Key == "cn" {
			if ex = exOf(v); ex != 0 {
				e := rows["ex"]
				e.Count++
				if r.Key == "cn" {
					e.Value -= ex
				} else {
					e.Value += ex
				}
				if ex >= v.Totals.Taxable-0.005 { // wholly exempt document
					r.Value += v.Totals.Taxable - ex
					return
				}
			}
		}
		r.Count++
		r.Value += v.Totals.Taxable - ex
		r.Tax[0] += v.Totals.IGST
		r.Tax[1] += v.Totals.CGST
		r.Tax[2] += v.Totals.SGST
		r.Tax[3] += v.Totals.Cess
	}
	g1 := map[string]*absCount{}
	cnt := func(table, label string, v float64) {
		x := g1[table]
		if x == nil {
			x = &absCount{Table: table, Label: label}
			g1[table] = x
		}
		x.Count++
		x.Value += v
	}
	for _, v := range s.Vouchers {
		if v.ClientID != c.ID || v.Status == "cancelled" || v.period() != w.Month {
			continue
		}
		if v.Consolidated && v.Type != "PUR" {
			k := map[string]string{"INV": "b2c", "CN": "cn", "DN": "dn"}[v.Type]
			add(rows[k], v)
			cnt("7", "B2C summary (Table 7, notes netted)", map[bool]float64{true: -1, false: 1}[v.Type == "CN"]*v.Totals.Taxable)
			continue
		}
		switch v.Type {
		case "INV":
			reg := v.BillTo.GSTIN != ""
			switch {
			case v.SupplyKind == "EXPWOP" || v.SupplyKind == "SEZWOP":
				add(rows["zro"], v)
				cnt("6A/6B", "Exports / SEZ", v.Totals.Total)
			case v.SupplyKind == "EXPWP" || v.SupplyKind == "SEZWP":
				add(rows["zr"], v)
				cnt("6A/6B", "Exports / SEZ", v.Totals.Total)
			case reg:
				add(rows["b2b"], v)
				cnt("4A", "B2B invoices", v.Totals.Total)
			default:
				add(rows["b2c"], v)
				if isInterState(v, c) && v.Totals.Total > 100000 {
					cnt("5", "B2C large (inter-state > Rs 1 lakh)", v.Totals.Total)
				} else {
					cnt("7", "B2C others (rate-wise summary)", v.Totals.Taxable)
				}
			}
		case "DN":
			add(rows["dn"], v)
			cnt(map[bool]string{true: "9B", false: "9B (unreg.)"}[v.BillTo.GSTIN != ""], "Debit notes", v.Totals.Total)
		case "CN":
			add(rows["cn"], v)
			cnt(map[bool]string{true: "9B", false: "9B (unreg.)"}[v.BillTo.GSTIN != ""], "Credit notes", v.Totals.Total)
		case "PUR":
			add(&res.PurBook, v)
			if v.ReverseCharge {
				add(&res.RCM, v)
			}
		}
	}
	bookRows := map[string]*absRow{}
	for k, r := range rows {
		bookRows[k] = r
	}
	outRows := rows
	res.Source = "books"
	if w.Source == "file" && w.G1 != nil {
		outRows = map[string]*absRow{}
		for i := range w.G1.Rows {
			r := w.G1.Rows[i]
			outRows[r.Key] = &r
		}
		res.Source = "file"
	}
	for _, k := range absKeys {
		r := outRows[k]
		if r == nil {
			continue
		}
		res.Rows = append(res.Rows, *r)
		sign := 1.0
		if k == "cn" || k == "atadj" {
			sign = -1
		}
		for h := 0; h < 4; h++ {
			res.NetOut[h] += sign * r.Tax[h]
		}
		res.NetValue += sign * r.Value
		if k == "b2b" || k == "b2c" || k == "dn" || k == "cn" {
			res.Taxable += sign * r.Value
		}
	}
	for h := 0; h < 4; h++ {
		res.NetOut[h] = r2(math.Max(0, res.NetOut[h]))
	}
	if w.G1 != nil { // books v. return, row by row
		cmp := &absCmp{}
		fileRows := map[string]absRow{}
		for _, r := range w.G1.Rows {
			fileRows[r.Key] = r
		}
		for _, k := range absKeys {
			sign := 1.0
			if k == "cn" || k == "atadj" {
				sign = -1
			}
			var b absRow
			if x := bookRows[k]; x != nil {
				b = *x
			}
			f := fileRows[k]
			if b.Count == 0 && f.Count == 0 && b.Value == 0 && f.Value == 0 {
				continue
			}
			cmp.BooksValue += sign * b.Value
			cmp.FileValue += sign * f.Value
			for h := 0; h < 4; h++ {
				cmp.BooksTax[h] += sign * b.Tax[h]
				cmp.FileTax[h] += sign * f.Tax[h]
			}
			cmp.Rows = append(cmp.Rows, struct {
				Key, Label        string
				BooksVal, FileVal float64
				BooksTax, FileTax float64
			}{k, absLabels[k], r2(b.Value), r2(f.Value), r2(b.Tax.sum()), r2(f.Tax.sum())})
		}
		cmp.BooksValue, cmp.FileValue = r2(cmp.BooksValue), r2(cmp.FileValue)
		for h := 0; h < 4; h++ {
			cmp.BooksTax[h], cmp.FileTax[h] = r2(cmp.BooksTax[h]), r2(cmp.FileTax[h])
		}
		res.Cmp = cmp
	}
	if res.Source == "file" { // GSTR-1 table counts from the file
		g1 = map[string]*absCount{}
		for _, r := range res.Rows {
			if r.Count == 0 {
				continue
			}
			tb := map[string]string{"b2b": "4A", "b2c": "5 / 7", "zr": "6A / 6B", "zro": "6A / 6B", "dn": "9B", "cn": "9B", "at": "11A", "atadj": "11B"}[r.Key]
			g1[r.Key] = &absCount{Table: tb, Label: r.Label, Count: r.Count, Value: r.Value}
		}
	}
	var keys []string
	for k := range g1 {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		g1[k].Value = r2(g1[k].Value)
		res.Gstr1 = append(res.Gstr1, *g1[k])
	}
	// RCM tax is a liability in cash; its ITC is part of the purchase book (claimed after payment)
	if w.ITCOverride {
		res.ITCMonth = w.ITC
	} else {
		res.ITCMonth = res.PurBook.Tax
	}
	for h := 0; h < 4; h++ {
		res.ITCTotal[h] = r2(math.Max(0, w.OpenITC[h]+res.ITCMonth[h]-w.Reversal[h]))
	}
	if res.Taxable > 5000000 {
		res.Hint86B = fmt.Sprintf("Taxable supplies this month are Rs %s (above Rs 50 lakh) – Rule 86B applies unless an exception (income tax > Rs 1 lakh, refunds > Rs 1 lakh, PSU ...) is available.", inrFmt(res.Taxable))
	}

	// ---- Rule 86B: at least the chosen % of each head in cash
	for h := 0; h < 4; h++ {
		if w.Rule86B {
			res.MinCash[h] = ceil0(res.NetOut[h] * w.MinCashPct / 100)
		}
		res.Cap[h] = math.Max(0, res.NetOut[h]-res.MinCash[h])
	}

	// ---- set-off: Sec 49(5) & Rule 88A
	a := res.ITCTotal
	cap := res.Cap
	use := func(from, to int, amt float64) {
		amt = r2(math.Max(0, math.Min(amt, math.Min(a[from], cap[to]))))
		if amt <= 0 {
			return
		}
		res.Used[from][to] += amt
		a[from] -= amt
		cap[to] -= amt
	}
	// 1. IGST credit first: IGST, then CGST / SGST - first the part their own credit cannot cover,
	//    then the rest equally, so the IGST credit is exhausted before CGST / SGST credit is used.
	use(0, 0, cap[0])
	use(0, 1, cap[1]-a[1])
	use(0, 2, cap[2]-a[2])
	if a[0] > 0 {
		half := r2(a[0] / 2)
		use(0, 1, half)
		use(0, 2, a[0])
		use(0, 1, a[0])
	}
	// 2. CGST credit: CGST, then IGST.  3. SGST credit: SGST, then IGST.  (never CGST <-> SGST)
	use(1, 1, cap[1])
	use(1, 0, cap[0])
	use(2, 2, cap[2])
	use(2, 0, cap[0])
	// 4. cess credit only against cess
	use(3, 3, cap[3])

	for f := 0; f < 4; f++ {
		for t := 0; t < 4; t++ {
			res.UsedBy[f] += res.Used[f][t]
			res.UsedOn[t] += res.Used[f][t]
		}
	}
	for h := 0; h < 4; h++ {
		res.UsedBy[h], res.UsedOn[h] = r2(res.UsedBy[h]), r2(res.UsedOn[h])
		res.AfterITC[h] = r2(res.NetOut[h] - res.UsedOn[h])
		res.CashPayable[h] = r0(res.AfterITC[h] + res.RCM.Tax[h])
		res.CashUsed[h] = math.Min(r0(w.OpenCash[h]), res.CashPayable[h])
		res.Deposit[h] = res.CashPayable[h] - res.CashUsed[h]
		res.ClosingCash[h] = r2(w.OpenCash[h] - res.CashUsed[h])
		res.ClosingITC[h] = r2(res.ITCTotal[h] - res.UsedBy[h])
	}
	return res
}

func inrFmt(x float64) string {
	s := fmt.Sprintf("%.0f", math.Round(x))
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	if len(s) > 3 {
		head, tail := s[:len(s)-3], s[len(s)-3:]
		var parts []string
		for len(head) > 2 {
			parts = append([]string{head[len(head)-2:]}, parts...)
			head = head[:len(head)-2]
		}
		if head != "" {
			parts = append([]string{head}, parts...)
		}
		s = strings.Join(parts, ",") + "," + tail
	}
	if neg {
		s = "-" + s
	}
	return s
}

func (a *App) absClient(w http.ResponseWriter, u *User, cid string) *Client {
	c := a.st.Clients[cid]
	if c == nil || !u.canClient(cid) {
		fail(w, 404, "Not found.")
		return nil
	}
	if !u.clientAbs() {
		fail(w, 403, "The GST abstract is not available for this login. Ask the office to turn it on.")
		return nil
	}
	if !c.GstAbstract {
		fail(w, 403, "The GST abstract is not switched on for this client. Admin: Clients › Edit › Business › GST abstract.")
		return nil
	}
	return c
}

func validMonth(m string) bool {
	_, err := time.Parse("2006-01", m)
	return err == nil
}

// GET /api/gstabs?client=&month=YYYY-MM
func (a *App) gstAbs(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	month := q.Get("month")
	if !validMonth(month) {
		month = time.Now().AddDate(0, -1, 0).Format("2006-01")
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.absClient(w, u, q.Get("client"))
	if c == nil {
		return
	}
	wk, prev := a.st.gstWork(c.ID, month)
	res := a.st.computeAbstract(c, wk)
	res.PrevSaved = prev
	if u.Role == "client" {
		res.hideSetOff()
	}
	a.absExtras(res, c, month, u)
	jsonOut(w, 200, res)
}

// POST /api/gstabs/calc  (no save) and POST /api/gstabs (save)
func (a *App) gstAbsCalc(w http.ResponseWriter, r *http.Request, u *User) { a.gstAbsDo(w, r, u, false) }
func (a *App) gstAbsSave(w http.ResponseWriter, r *http.Request, u *User) { a.gstAbsDo(w, r, u, true) }

func (a *App) gstAbsDo(w http.ResponseWriter, r *http.Request, u *User, save bool) {
	var in GstWork
	if readBody(r, &in) != nil || !validMonth(in.Month) {
		fail(w, 400, "Bad request.")
		return
	}
	if save {
		a.st.mu.Lock()
		defer a.st.mu.Unlock()
	} else {
		a.st.mu.RLock()
		defer a.st.mu.RUnlock()
	}
	c := a.absClient(w, u, in.ClientID)
	if c == nil {
		return
	}
	if in.MinCashPct <= 0 || in.MinCashPct > 100 {
		in.MinCashPct = 1
	}
	in.Notes = strings.TrimSpace(in.Notes)
	if old := a.st.GstWork[c.ID+"|"+in.Month]; old != nil { // uploaded returns stay with the month
		in.G1, in.G2B, in.Portal = old.G1, old.G2B, old.Portal
	}
	if in.Source != "file" || in.G1 == nil {
		in.Source = "books"
	}
	res := a.st.computeAbstract(c, &in)
	_, res.PrevSaved = a.st.GstWork[c.ID+"|"+prevMonth(in.Month)]
	if save {
		in.Saved, in.ClosingITC, in.ClosingCash = true, res.ClosingITC, res.ClosingCash
		in.UpdatedBy, in.UpdatedAt = u.Name, now()
		cp := in
		a.st.GstWork[c.ID+"|"+in.Month] = &cp
		a.st.persist("gstwork")
		a.audit(r, u, "gst.abstract", c.Name, fmt.Sprintf("%s saved · cash Rs %s · ITC c/f Rs %s", in.Month, inrFmt(res.Deposit.sum()), inrFmt(res.ClosingITC.sum())))
	}
	a.absExtras(res, c, in.Month, u)
	jsonOut(w, 200, res)
}

// absLine: one row of the printed abstract (Excel / PDF).
type absLine struct {
	Label string
	Value any // float64, string or nil
	Tax   tax4
	Kind  string // "head" section heading, "sub" column headings, "tot" total, "hi" highlight, "" normal
}

// absLines lays out the abstract: OUTPUT, INPUT, LIABILITY for everyone; Rule 86B / set-off and
// cash ledger only for admin and staff (full=true).
func absLines(wk *GstWork, x *absResult, full bool) []absLine { return absLinesOpt(wk, x, full, full) }

// absLinesOpt: setoff=false leaves out section D (and the "discharged through ITC" line) – used for
// PDFs given to the client; full=false (client login) also leaves out the cash ledger.
func absLinesOpt(wk *GstWork, x *absResult, full, setoff bool) []absLine {
	var L []absLine
	add := func(label string, v any, t tax4, kind string) { L = append(L, absLine{label, v, t, kind}) }
	add("A. OUTPUT TAX (SALES)", "Value", tax4{}, "head")
	for _, rw := range x.Rows {
		if rw.Count == 0 && rw.Key != "b2b" && rw.Key != "b2c" && rw.Key != "cn" {
			continue
		}
		v, t := rw.Value, rw.Tax
		if rw.Key == "cn" || rw.Key == "atadj" {
			v = -v
			t = tax4{-t[0], -t[1], -t[2], -t[3]}
		}
		add(fmt.Sprintf("%s (%d)", rw.Label, rw.Count), r2(v), t, "")
	}
	add("Total output tax", r2(x.NetValue), x.NetOut, "tot")
	if x.RCM.Count > 0 {
		add(fmt.Sprintf("Reverse charge on purchases (%d)", x.RCM.Count), r2(x.RCM.Value), x.RCM.Tax, "")
	}
	add("B. INPUT TAX CREDIT (PURCHASES)", nil, tax4{}, "head")
	add(fmt.Sprintf("Taxable purchases as per book (%d)", x.PurBook.Count), r2(x.PurBook.Value), x.PurBook.Tax, "")
	add("Opening ITC - electronic credit ledger", nil, wk.OpenITC, "")
	add(map[bool]string{true: "ITC of the month - as per GSTR-2B", false: "ITC of the month - purchase book"}[wk.ITCOverride], nil, x.ITCMonth, "")
	if wk.Reversal.sum() != 0 {
		add("Less: ITC reversed", nil, wk.Reversal, "")
	}
	add("Total input tax credit available", nil, x.ITCTotal, "tot")
	add("C. LIABILITY", nil, tax4{}, "head")
	var liab tax4
	for h := 0; h < 4; h++ {
		liab[h] = x.NetOut[h] + x.RCM.Tax[h]
	}
	add("Output tax liability (incl. reverse charge)", nil, liab, "")
	if setoff {
		add("Discharged through ITC (see set-off)", nil, x.UsedOn, "")
	}
	add("Net tax payable in cash", nil, x.CashPayable, "hi")
	add("ITC carried forward to next month", nil, x.ClosingITC, "hi")
	if !full {
		return L
	}
	if setoff {
		add("D. ITC SET-OFF - SEC 49(5) & RULE 88A", nil, tax4{}, "head")
		if wk.Rule86B {
			add(fmt.Sprintf("Rule 86B minimum cash payment (%.1f%%)", wk.MinCashPct), nil, x.MinCash, "")
			add("Liability dischargeable through ITC", nil, x.Cap, "")
		}
		for f, nm := range []string{"IGST credit used (IGST first, then CGST / SGST)", "CGST credit used (CGST, then IGST)", "SGST credit used (SGST, then IGST)", "Cess credit used (cess only)"} {
			if f == 3 && x.Used[3].sum() == 0 {
				continue
			}
			add(nm, nil, x.Used[f], "")
		}
		add("Total ITC utilised", nil, x.UsedOn, "tot")
	}
	add(map[bool]string{true: "E. CASH", false: "D. CASH"}[setoff], nil, tax4{}, "head")
	add("Net tax payable in cash", nil, x.CashPayable, "")
	add("Less: electronic cash ledger balance used", nil, x.CashUsed, "")
	add("Net cash to be deposited - challan PMT-06", nil, x.Deposit, "hi")
	add("Closing balance in electronic cash ledger", nil, x.ClosingCash, "")
	return L
}

func (a *App) absLoad(w http.ResponseWriter, r *http.Request, u *User) (*Client, *GstWork, *absResult, string, bool) {
	q := r.URL.Query()
	month := q.Get("month")
	if !validMonth(month) {
		fail(w, 400, "Month?")
		return nil, nil, nil, "", false
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.absClient(w, u, q.Get("client"))
	if c == nil {
		return nil, nil, nil, "", false
	}
	wk, _ := a.st.gstWork(c.ID, month)
	x := a.st.computeAbstract(c, wk)
	return c, wk, x, month, true
}

func absTitle(c *Client, month string) string {
	mt, _ := time.Parse("2006-01", month)
	return strings.ToUpper(mt.Format("January 2006")) + " GST ABSTRACT - " + c.Name
}

// absDetails: the client block printed at the top of the abstract (Excel / PDF).
func (a *App) absDetails(c *Client, wk *GstWork, month string, full bool) [][2]string {
	mt, _ := time.Parse("2006-01", month)
	addr := strings.Join(nonEmpty(c.Addr.Addr1, c.Addr.Addr2, c.Addr.City, c.Addr.District, a.st.stateName(c.Addr.StateCode), c.Addr.Pin), ", ")
	pan := c.PAN
	if pan == "" && len(c.GSTIN) == 15 {
		pan = c.GSTIN[2:12]
	}
	st := c.StateCode()
	stn := a.st.stateName(st)
	if stn != "" {
		st = st + " - " + stn
	}
	kind := "Regular"
	if c.Composition {
		kind = "Composition"
	}
	if c.EInvoice {
		kind += " · e-invoice applicable"
	}
	d := [][2]string{
		{"Trade name", c.Name}, {"Legal name", firstNonEmpty(c.LegalName, c.Name)},
		{"GSTIN", c.GSTIN}, {"PAN", pan},
		{"Address", addr}, {"State", st},
		{"Return period", mt.Format("January 2006") + " (FY 20" + fyOf(month+"-01") + ")"}, {"Registration", kind},
	}
	if c.Phone != "" || c.Email != "" {
		d = append(d, [2]string{"Phone", c.Phone}, [2]string{"Email", c.Email})
	}
	if full {
		r86 := "Not applicable"
		if wk.Rule86B {
			r86 = fmt.Sprintf("Applicable - minimum cash %.1f%%", wk.MinCashPct)
		}
		d = append(d, [2]string{"Rule 86B", r86})
	}
	src := "Books (sales, notes)"
	if wk.Source == "file" && wk.G1 != nil {
		src = "GSTR-1 uploaded: " + wk.G1.File
	}
	itc := "Purchase book"
	if wk.ITCOverride {
		itc = "GSTR-2B (as typed)"
		if wk.G2B != nil {
			itc = "GSTR-2B uploaded: " + wk.G2B.File
		}
	}
	d = append(d, [2]string{"Output tax from", src}, [2]string{"ITC from", itc})
	if wk.Gstr1Filed != "" || wk.Gstr3bFiled != "" {
		d = append(d, [2]string{"GSTR-1 filed on", ddmmyyyyOrEmpty(wk.Gstr1Filed)}, [2]string{"GSTR-3B filed on", ddmmyyyyOrEmpty(wk.Gstr3bFiled)})
	}
	return d
}

// absStyle picks the colour band of a printed line.
func absStyle(l absLine, sec int) (txt, num int) {
	lb := strings.ToLower(l.Label)
	switch {
	case strings.HasPrefix(lb, "net cash to be deposited"):
		return xsTextCash, xsNumCash
	case l.Kind == "tot" && sec == 0:
		return xsTextOut, xsNumOut
	case l.Kind == "tot" && sec == 1:
		return xsTextGood, xsNumGood
	case l.Kind == "tot":
		return xsTextTot, xsNumTot
	case l.Kind == "hi":
		return xsTextHi, xsNumHi
	}
	return xsTextB, xsNum
}

// GET /api/gstabs/xlsx?client=&month=
func (a *App) gstAbsXLSX(w http.ResponseWriter, r *http.Request, u *User) {
	c, wk, x, month, ok := a.absLoad(w, r, u)
	if !ok {
		return
	}
	full := u.Role != "client"
	lines := absLinesOpt(wk, x, full, full && r.URL.Query().Get("setoff") != "0")
	sh := styledSheet{Name: "GST abstract", Widths: []float64{46, 17, 15, 15, 15, 12, 17}, FitWidth: true}
	row := func(cells ...xc) { sh.Rows = append(sh.Rows, cells) }
	n := func() int { return len(sh.Rows) }
	row(xcText(absTitle(c, month)+optS(c.GSTIN, " (")+map[bool]string{true: ")", false: ""}[c.GSTIN != ""], xsTitle), xc{nil, xsTitle}, xc{nil, xsTitle}, xc{nil, xsTitle}, xc{nil, xsTitle}, xc{nil, xsTitle}, xc{nil, xsTitle})
	sh.Merges = append(sh.Merges, fmt.Sprintf("A%d:G%d", n(), n()))
	a.st.mu.RLock()
	det := a.absDetails(c, wk, month, full)
	a.st.mu.RUnlock()
	row(xcText("CLIENT DETAILS", xsSubtitle), xc{nil, xsSubtitle}, xc{nil, xsSubtitle}, xc{nil, xsSubtitle}, xc{nil, xsSubtitle}, xc{nil, xsSubtitle}, xc{nil, xsSubtitle})
	sh.Merges = append(sh.Merges, fmt.Sprintf("A%d:G%d", n(), n()))
	for i := 0; i < len(det); i += 2 {
		// label | value (B:C) | label (D) | value (E:G); the address takes the full width
		if det[i][0] == "Address" {
			row(xcText(det[i][0], xsLabel), xcText(det[i][1], xsValue), xc{nil, xsValue}, xc{nil, xsValue}, xc{nil, xsValue}, xc{nil, xsValue}, xc{nil, xsValue})
			sh.Merges = append(sh.Merges, fmt.Sprintf("B%d:G%d", n(), n()))
			if i+1 < len(det) {
				row(xcText(det[i+1][0], xsLabel), xcText(det[i+1][1], xsValue), xc{nil, xsValue})
				sh.Merges = append(sh.Merges, fmt.Sprintf("B%d:C%d", n(), n()))
			}
			continue
		}
		cells := []xc{xcText(det[i][0], xsLabel), xcText(det[i][1], xsValue), xc{nil, xsValue}}
		if i+1 < len(det) {
			cells = append(cells, xcText(det[i+1][0], xsLabel), xcText(det[i+1][1], xsValue), xc{nil, xsValue}, xc{nil, xsValue})
		}
		row(cells...)
		sh.Merges = append(sh.Merges, fmt.Sprintf("B%d:C%d", n(), n()))
		if i+1 < len(det) {
			sh.Merges = append(sh.Merges, fmt.Sprintf("E%d:G%d", n(), n()))
		}
	}
	sec := -1
	for _, l := range lines {
		if l.Kind == "head" {
			sec++
			row()
			v := ""
			if s, ok := l.Value.(string); ok {
				v = s
			}
			row(xcText(l.Label, xsSection), xcText(v, xsColHead), xcText("IGST", xsColHead), xcText("CGST", xsColHead), xcText("SGST", xsColHead), xcText("Cess", xsColHead), xcText("Total", xsColHead))
			continue
		}
		ts, ns := absStyle(l, sec)
		var val xc
		if v, ok := l.Value.(float64); ok {
			val = xc{v, ns}
		} else {
			val = xc{nil, ns}
		}
		row(xcText(l.Label, ts), val, xc{r2(l.Tax[0]), ns}, xc{r2(l.Tax[1]), ns}, xc{r2(l.Tax[2]), ns}, xc{r2(l.Tax[3]), ns}, xc{r2(l.Tax.sum()), ns})
	}
	if full && strings.TrimSpace(wk.Notes) != "" {
		row()
		row(xcText("Notes: "+wk.Notes, xsText))
		sh.Merges = append(sh.Merges, fmt.Sprintf("A%d:G%d", n(), n()))
	}
	row()
	row(xcText("Generated "+time.Now().Format("02-01-2006 15:04")+" by "+u.Name+" - Mukundha Billing", xsFoot))
	var buf bytes.Buffer
	if err := writeStyledXLSX(&buf, []styledSheet{sh}); err != nil {
		fail(w, 500, err.Error())
		return
	}
	name := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name)) + "_GST_Abstract_" + month + ".xlsx"
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(buf.Bytes())
}

// GET /api/gstabs/pdf?client=&month=
func (a *App) gstAbsPDF(w http.ResponseWriter, r *http.Request, u *User) {
	c, wk, x, month, ok := a.absLoad(w, r, u)
	if !ok {
		return
	}
	full := u.Role != "client"
	if lay := r.URL.Query().Get("layout"); lay == "table" || lay == "card" || lay == "trim" { // 1.26.0: simpler layouts
		a.st.mu.RLock()
		due := dueFor(c, month)
		a.st.mu.RUnlock()
		b := absSimplePDF(lay, absThemeOf(r.URL.Query().Get("colour")), c, wk, x, month, due, full, u.Name)
		name := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name)) + "_GST_Abstract_" + month + ".pdf"
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
		w.Write(b)
		return
	}
	lines := absLinesOpt(wk, x, full, full && r.URL.Query().Get("setoff") == "1")
	cess := false
	for _, l := range lines {
		if l.Tax[3] != 0 {
			cess = true
		}
	}
	th := absThemeOf(r.URL.Query().Get("colour"))
	p := newPDF()
	p.page()
	p.band(th, 36, 796, 523, 22, th.Bar, true)
	p.textRGB(297.5, 803, absTitle(c, month), 12.5, true, "c", th.BarText[0], th.BarText[1], th.BarText[2])
	a.st.mu.RLock()
	det := a.absDetails(c, wk, month, full && r.URL.Query().Get("setoff") == "1")
	a.st.mu.RUnlock()
	dy := 780.0
	for i := 0; i < len(det); i += 2 {
		if det[i][0] == "Address" {
			p.text(40, dy, "Address", 7.5, true, "l")
			p.text(110, dy, clip(det[i][1], 105), 8, false, "l")
			dy -= 12
			if i+1 < len(det) {
				p.text(40, dy, det[i+1][0], 7.5, true, "l")
				p.text(110, dy, clip(det[i+1][1], 48), 8, false, "l")
				dy -= 12
			}
			continue
		}
		p.text(40, dy, det[i][0], 7.5, true, "l")
		p.text(110, dy, clip(det[i][1], 48), 8, false, "l")
		if i+1 < len(det) {
			p.text(320, dy, det[i+1][0], 7.5, true, "l")
			p.text(390, dy, clip(det[i+1][1], 40), 8, false, "l")
		}
		dy -= 12
	}
	p.line(36, dy+4, 559, dy+4, 0.6)
	// columns: label, value, IGST, CGST, SGST, [Cess], Total  (right edges)
	edges := []float64{300, 362, 424, 486, 559}
	heads := []string{"", "IGST", "CGST", "SGST", "Total"}
	if cess {
		edges = []float64{290, 343, 396, 449, 502, 559}
		heads = []string{"", "IGST", "CGST", "SGST", "Cess", "Total"}
	}
	y := dy - 12
	z := func(v float64) string {
		if math.Abs(v) < 0.5 {
			return "-"
		}
		return inrFmt(v)
	}
	for _, l := range lines {
		if y < 60 {
			p.page()
			y = 800
		}
		switch l.Kind {
		case "head":
			y -= 6
			p.band(th, 36, y-4, 523, 15, th.Sec, true)
			p.text(40, y, l.Label, 8.5, true, "l")
			if s, ok := l.Value.(string); ok {
				p.text(edges[0], y, s, 8, true, "r")
			}
			for k := 1; k < len(heads); k++ {
				p.text(edges[k], y, heads[k], 8, true, "r")
			}
		default:
			switch l.Kind {
			case "tot":
				if th.Fill {
					p.rect(36, y-4, 523, 14, th.Tot[0], th.Tot[1], th.Tot[2])
				}
			case "hi":
				p.band(th, 36, y-4, 523, 14, th.Pay, false)
			}
			bold := l.Kind != ""
			p.text(40, y, l.Label, 8, bold, "l")
			if v, ok := l.Value.(float64); ok {
				p.text(edges[0], y, z(v), 8, bold, "r")
			}
			vals := []float64{l.Tax[0], l.Tax[1], l.Tax[2]}
			if cess {
				vals = append(vals, l.Tax[3])
			}
			vals = append(vals, l.Tax.sum())
			for k, v := range vals {
				p.text(edges[k+1], y, z(v), 8, bold, "r")
			}
			p.line(36, y-4.5, 559, y-4.5, 0.85)
		}
		y -= 15
	}
	p.text(40, 36, "Generated "+time.Now().Format("02-01-2006 15:04")+" by "+u.Name+" - Mukundha Billing", 7, false, "l")
	name := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name)) + "_GST_Abstract_" + month + ".pdf"
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(p.bytes())
}

// hideSetOff: client logins see output, input and the resulting liability, not the set-off working.
func (x *absResult) hideSetOff() {
	x.Used, x.UsedBy, x.UsedOn, x.MinCash, x.Cap, x.AfterITC, x.CashUsed = [4]tax4{}, tax4{}, tax4{}, tax4{}, tax4{}, tax4{}, tax4{}
	x.Limited = true
	if x.Work != nil {
		w := *x.Work
		w.OpenCash, w.ClosingCash, w.Notes = tax4{}, tax4{}, ""
		x.Work = &w
	}
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// POST /api/gstabs/upload  multipart: client, month, kind (g1 | g2b), file
// Reads a GSTR-1 (JSON or the Excel workbook) or a GSTR-2B (JSON or Excel) for the month.
func (a *App) gstAbsUpload(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 30<<20)
	if err := r.ParseMultipartForm(30 << 20); err != nil {
		fail(w, 400, "The file is too large (30 MB).")
		return
	}
	month, kind := r.FormValue("month"), r.FormValue("kind")
	if !validMonth(month) || (kind != "g1" && kind != "g2b") {
		fail(w, 400, "Bad request.")
		return
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Choose the file.")
		return
	}
	data, _ := io.ReadAll(io.LimitReader(f, 30<<20))
	f.Close()
	if len(data) > 2 && data[0] == 'P' && data[1] == 'K' && !strings.HasSuffix(strings.ToLower(fh.Filename), ".xlsx") && !strings.HasSuffix(strings.ToLower(fh.Filename), ".xlsm") {
		// a ZIP from the portal: take the first JSON / Excel inside
		if zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
			for _, zf := range zr.File {
				ln := strings.ToLower(zf.Name)
				if strings.HasSuffix(ln, ".json") || strings.HasSuffix(ln, ".xlsx") {
					rc, err := zf.Open()
					if err == nil {
						data, _ = io.ReadAll(io.LimitReader(rc, 30<<20))
						rc.Close()
						fh.Filename = zf.Name
						break
					}
				}
			}
		}
	}
	isXL := len(data) > 2 && data[0] == 'P' && data[1] == 'K'
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	c := a.absClient(w, u, r.FormValue("client"))
	if c == nil {
		return
	}
	var warn []string
	wk, _ := a.st.gstWork(c.ID, month)
	mt, _ := time.Parse("2006-01", month)
	wantFp := mt.Format("012006")
	if kind == "g1" {
		var g *g1Import
		if isXL {
			g, err = g1FromExcel(data, c.StateCode())
		} else {
			g, err = g1FromJSON(data)
		}
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		if g.GSTIN != "" && c.GSTIN != "" && !strings.EqualFold(g.GSTIN, c.GSTIN) {
			fail(w, 400, "This GSTR-1 is for GSTIN "+g.GSTIN+", not "+c.Name+" ("+c.GSTIN+").")
			return
		}
		if g.Fp != "" && g.Fp != wantFp {
			warn = append(warn, "The file is for return period "+g.Fp+"; the abstract month is "+wantFp+".")
		}
		g.File, g.At, g.By = fh.Filename, now(), u.Name
		wk.G1, wk.Source = g, "file"
	} else {
		var g *g2bImport
		if isXL {
			g, err = g2bFromExcel(data)
		} else {
			g, err = g2bFromJSON(data)
		}
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		if g.Period != "" && g.Period != wantFp {
			warn = append(warn, "The GSTR-2B is for period "+g.Period+"; the abstract month is "+wantFp+".")
		}
		g.File, g.At, g.By = fh.Filename, now(), u.Name
		wk.G2B, wk.ITCOverride, wk.ITC = g, true, g.Tax
		if docs, _, err := g2bDocsFromFile(data, fh.Filename); err == nil && len(docs) > 0 { // invoice list for the 2B reconciliation
			f := a.st.filing(c.ID, month)
			f.B2B, f.B2BAt, f.B2BBy = docs, now(), u.Name
			f.Recon = a.reconcile(c, month, docs)
			f.Recon.At, f.Recon.By = now(), u.Name
			f.log(u.Name, "GSTR-2B", "load", fmt.Sprintf("%d documents from %s (GST abstract upload)", len(docs), fh.Filename), true)
			a.st.persist("filing")
		}
	}
	res := a.st.computeAbstract(c, wk)
	if wk.Saved {
		wk.ClosingITC, wk.ClosingCash = res.ClosingITC, res.ClosingCash
	}
	wk.UpdatedBy, wk.UpdatedAt = u.Name, now()
	a.st.GstWork[c.ID+"|"+month] = wk
	a.st.persist("gstwork")
	a.audit(r, u, "gst.upload", c.Name, month+" "+map[string]string{"g1": "GSTR-1", "g2b": "GSTR-2B"}[kind]+" "+fh.Filename)
	_, res.PrevSaved = a.st.GstWork[c.ID+"|"+prevMonth(month)]
	jsonOut(w, 200, map[string]any{"abs": res, "warn": warn})
}

// POST /api/gstabs/unload {client, month, kind} – removes an uploaded return.
func (a *App) gstAbsUnload(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Month, Kind string }
	if readBody(r, &in) != nil || !validMonth(in.Month) {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	c := a.absClient(w, u, in.Client)
	if c == nil {
		return
	}
	wk := a.st.GstWork[c.ID+"|"+in.Month]
	if wk != nil {
		if in.Kind == "g1" {
			wk.G1, wk.Source = nil, "books"
		} else if wk.G2B != nil {
			wk.G2B, wk.ITCOverride, wk.ITC = nil, false, tax4{}
		}
		a.st.persist("gstwork")
	}
	jsonOut(w, 200, map[string]bool{"ok": true})
}
