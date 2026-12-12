package main

// B2C summary: month-wise consolidated sales, credit notes and debit notes to unregistered
// persons (GSTR-1 Table 7 – B2C small, with notes netted in), entered as rate / place-of-supply
// lines or loaded from a sales sheet, the GSTR-1 Excel workbook or a GSTR-1 JSON.
// Each (type, place of supply) becomes one consolidated document dated the last day of the month,
// so GSTR-1, the HSN summary, the GST abstract, Tally and the ledgers pick it up like any other.
// Individual inter-state B2C invoices above Rs 1 lakh (B2CL) must still be entered as invoices.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type b2cRow struct {
	Kind     string  `json:"kind"` // INV | CN | DN
	POS      string  `json:"pos"`
	HSN      string  `json:"hsn"`
	Desc     string  `json:"desc"`
	Rate     float64 `json:"rate"`
	Taxable  float64 `json:"taxable"`
	CessRate float64 `json:"cessRate"`
	Qty      float64 `json:"qty"`
	UQC      string  `json:"uqc"`
}

var b2cPrefix = map[string]string{"INV": "B2C", "CN": "B2CCN", "DN": "B2CDN"}

func monthEnd(m string) string {
	t, _ := time.Parse("2006-01", m)
	return t.AddDate(0, 1, -1).Format("2006-01-02")
}

func (s *Store) b2cVouchers(cid, month string) []*Voucher {
	var out []*Voucher
	for _, v := range s.Vouchers {
		if v.ClientID == cid && v.Consolidated && strings.HasPrefix(v.Date, month) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].No < out[j].No })
	return out
}

func validRate(r float64) bool {
	for _, x := range GSTRates {
		if math.Abs(x-r) < 0.0001 {
			return true
		}
	}
	return false
}

// GET /api/b2cs?client=&month=
func (a *App) b2cGet(w http.ResponseWriter, r *http.Request, u *User) {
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
	rows := []b2cRow{}
	var by, at string
	for _, v := range a.st.b2cVouchers(cid, month) {
		if v.Status == "cancelled" {
			continue
		}
		for _, l := range v.Lines {
			rows = append(rows, b2cRow{Kind: v.Type, POS: v.POS, HSN: l.HSN, Desc: l.Desc, Rate: l.GSTRate, Taxable: l.Taxable, CessRate: l.CessRate, Qty: l.Qty, UQC: l.UQC})
		}
		by, at = v.UpdatedBy, time.UnixMilli(v.UpdatedAt).Format("02-01-2006 15:04")
	}
	// individual B2C invoices / notes already in the books this month (reported separately)
	var n int
	var val float64
	for _, v := range a.st.vouchersOf(cid) {
		if !v.Consolidated && isOutward(v.Type) && v.Status != "cancelled" && v.BillTo.GSTIN == "" && strings.HasPrefix(v.Date, month) && !strings.HasPrefix(v.SupplyKind, "EXP") {
			n++
			if v.Type == "CN" {
				val -= v.Totals.Taxable
			} else {
				val += v.Totals.Taxable
			}
		}
	}
	jsonOut(w, 200, map[string]any{"rows": rows, "state": c.StateCode(), "locked": c.LockUpto != "" && monthEnd(month) <= c.LockUpto,
		"lockUpto": c.LockUpto, "updatedBy": by, "updatedAt": at, "singles": n, "singlesValue": r2(val)})
}

// POST /api/b2cs {client, month, rows}
func (a *App) b2cSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month string
		Rows          []b2cRow
	}
	if readBody(r, &in) != nil || !validMonth(in.Month) {
		fail(w, 400, "Bad request.")
		return
	}
	if !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	if len(in.Rows) > 2000 {
		fail(w, 400, "Too many lines (2000 at most).")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	c := a.st.Clients[in.Client]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	date := monthEnd(in.Month)
	if c.LockUpto != "" && date <= c.LockUpto {
		fail(w, 400, "Books are locked up to "+ddmmyyyy(c.LockUpto, "-")+" (return filed) – the B2C summary of this month can't be changed.")
		return
	}
	for _, v := range a.st.b2cVouchers(c.ID, in.Month) {
		if v.FiledIn != "" {
			fail(w, 400, "The B2C summary of "+fmtMonth(in.Month)+" was filed in GSTR-1 and is locked.")
			return
		}
	}
	states := map[string]bool{}
	for _, s := range a.st.States {
		states[s.Code] = true
	}
	type key struct{ kind, pos string }
	groups := map[key][]*Line{}
	var errs []string
	for i, x := range in.Rows {
		x.Kind = strings.ToUpper(strings.TrimSpace(x.Kind))
		x.POS = strings.TrimSpace(x.POS)
		x.HSN = strings.TrimSpace(x.HSN)
		if x.Taxable == 0 && x.Qty == 0 {
			continue
		}
		where := fmt.Sprintf("Line %d: ", i+1)
		switch {
		case b2cPrefix[x.Kind] == "":
			errs = append(errs, where+"type must be Sale, Credit note or Debit note")
		case !states[x.POS]:
			errs = append(errs, where+"choose the place of supply (state)")
		case !validRate(x.Rate):
			errs = append(errs, where+"GST rate "+strconv.FormatFloat(x.Rate, 'f', -1, 64)+"% is not a valid rate")
		case x.Taxable <= 0:
			errs = append(errs, where+"taxable value must be more than zero (credit notes are entered as positive amounts with type Credit note)")
		case x.HSN != "" && !reHSNOK(x.HSN):
			errs = append(errs, where+"HSN / SAC must be 4, 6 or 8 digits")
		case x.CessRate < 0 || x.CessRate > 400:
			errs = append(errs, where+"cess % is not valid")
		}
		if len(errs) > 20 {
			break
		}
		desc := strings.TrimSpace(x.Desc)
		if desc == "" {
			desc = map[string]string{"INV": "B2C sales", "CN": "B2C sales returns / credit notes", "DN": "B2C debit notes"}[x.Kind] + " @ " + strconv.FormatFloat(x.Rate, 'f', -1, 64) + "%"
		}
		l := &Line{Desc: trunc(desc, 120), HSN: x.HSN, IsService: strings.HasPrefix(x.HSN, "99"), GSTRate: x.Rate, CessRate: x.CessRate, UQC: strings.ToUpper(strings.TrimSpace(x.UQC))}
		if x.Qty > 0 {
			l.Qty = x.Qty
			l.Rate = math.Round(x.Taxable/x.Qty*10000) / 10000
			l.Discount = r2(l.Qty*l.Rate - x.Taxable)
		} else {
			l.Rate = r2(x.Taxable)
		}
		k := key{x.Kind, x.POS}
		groups[k] = append(groups[k], l)
	}
	if len(errs) > 0 {
		fail(w, 400, strings.Join(errs, " · "))
		return
	}
	old := map[string]*Voucher{}
	for _, v := range a.st.b2cVouchers(c.ID, in.Month) {
		old[v.Type+"|"+v.POS] = v
	}
	ym := strings.ReplaceAll(in.Month, "-", "")[2:]
	cash := firstNonEmpty(c.Tally.Cash, "Cash")
	kept := map[string]bool{}
	var nIn, nCN, nDN int
	for k, lines := range groups {
		id := k.kind + "|" + k.pos
		v := old[id]
		if v == nil {
			v = &Voucher{ID: rid(10), ClientID: c.ID, Type: k.kind, CreatedBy: u.Name, CreatedAt: now(), Consolidated: true}
		}
		kept[v.ID] = true
		v.No = b2cPrefix[k.kind] + "-" + ym + "-" + k.pos
		v.Date, v.POS, v.Status, v.SupplyKind = date, k.pos, "active", "B2B"
		v.BillTo = Address{Name: cash, StateCode: k.pos}
		v.ShipSame, v.DispatchSame, v.RoundOff = true, true, false
		v.Lines = lines
		v.Narration = "B2C summary for " + in.Month + " – " + a.st.stateName(k.pos)
		if k.kind == "CN" {
			v.Reason = "Sales returns / discounts to unregistered persons (consolidated)"
		}
		v.UpdatedBy, v.UpdatedAt = u.Name, now()
		compute(v, c)
		a.st.Vouchers[v.ID] = v
		switch k.kind {
		case "INV":
			nIn++
		case "CN":
			nCN++
		default:
			nDN++
		}
	}
	removed := 0
	for _, v := range old {
		if !kept[v.ID] {
			delete(a.st.Vouchers, v.ID)
			removed++
		}
	}
	a.st.persist("vouchers")
	a.audit(r, u, "b2c.summary", c.Name+" "+in.Month, fmt.Sprintf("%d line(s): sales %d, credit notes %d, debit notes %d document(s); %d removed", len(in.Rows), nIn, nCN, nDN, removed))
	jsonOut(w, 200, map[string]any{"ok": true, "documents": nIn + nCN + nDN, "removed": removed})
}

func reHSNOK(h string) bool {
	if len(h) != 4 && len(h) != 6 && len(h) != 8 {
		return false
	}
	for _, c := range h {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// POST /api/b2cs/parse  multipart: client, month, file – reads a sales sheet, the GSTR-1 Excel
// workbook (b2cs sheet) or a GSTR-1 JSON and returns summary lines (not saved).
func (a *App) b2cParse(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 30<<20)
	if err := r.ParseMultipartForm(30 << 20); err != nil {
		fail(w, 400, "The file is too large (30 MB).")
		return
	}
	cid, month := r.FormValue("client"), r.FormValue("month")
	if !u.canClient(cid) || !validMonth(month) {
		fail(w, 400, "Bad request.")
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Choose the file.")
		return
	}
	data, _ := io.ReadAll(io.LimitReader(f, 30<<20))
	f.Close()
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	stateByName := map[string]string{}
	for _, s := range a.st.States {
		stateByName[strings.ToLower(s.Name)] = s.Code
	}
	a.st.mu.RUnlock()
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	home := c.StateCode()
	posOf := func(s string) string {
		s = strings.TrimSpace(s)
		if s == "" {
			return home
		}
		if len(s) >= 2 && s[0] >= '0' && s[0] <= '9' && s[1] >= '0' && s[1] <= '9' {
			return s[:2]
		}
		if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
			return "0" + s
		}
		if x := stateByName[strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.SplitN(s, "-", 2)[len(strings.SplitN(s, "-", 2))-1], " ")))]; x != "" {
			return x
		}
		return stateByName[strings.ToLower(s)]
	}
	type ak struct {
		kind, pos, hsn, uqc string
		rate                float64
	}
	acc := map[ak]*[3]float64{} // taxable, cess amount, qty
	descs := map[ak]string{}
	var order []ak
	add := func(k ak, tx, cess, qty float64) {
		if acc[k] == nil {
			acc[k] = &[3]float64{}
			order = append(order, k)
		}
		acc[k][0] += tx
		acc[k][1] += cess
		acc[k][2] += qty
	}
	var notes []string
	src := ""
	s := bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	switch {
	case len(s) > 0 && (s[0] == '{' || s[0] == '['):
		var m map[string]any
		if json.Unmarshal(s, &m) != nil {
			fail(w, 400, "Not a valid JSON file.")
			return
		}
		if d, ok := m["data"].(map[string]any); ok && m["b2cs"] == nil {
			m = d
		}
		for _, x := range jarr(m["b2cs"]) {
			add(ak{"INV", posOf(jstr(x, "pos")), "", "", jnum(x, "rt")}, jnum(x, "txval"), jnum(x, "csamt"), 0)
		}
		src = "GSTR-1 JSON (B2CS)"
		if len(order) == 0 {
			fail(w, 400, "This JSON has no B2CS (Table 7) entries.")
			return
		}
		notes = append(notes, "GSTR-1 B2CS figures are already net of B2C credit / debit notes, so they come in as sales.")
	default:
		var table [][]string
		isXL := len(data) > 2 && data[0] == 'P' && data[1] == 'K'
		if isXL {
			names := xlsxSheetNames(data)
			sheet := ""
			for _, n := range names {
				if strings.EqualFold(strings.TrimSpace(n), "b2cs") {
					sheet = n
				}
			}
			table, err = readXLSXSheet(data, sheet)
			if sheet != "" {
				src = "GSTR-1 Excel workbook (b2cs sheet)"
			}
		} else {
			table, err = readCSV(data)
		}
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		norm := func(x string) string { return strings.ToLower(strings.Join(strings.Fields(x), " ")) }
		hdr := -1
		col := map[string]int{}
		for i := 0; i < len(table) && i < 15 && hdr < 0; i++ {
			for j, cell := range table[i] {
				h := norm(cell)
				if strings.Contains(h, "taxable") {
					hdr = i
				}
				set := func(k string) {
					if _, ok := col[k]; !ok {
						col[k] = j
					}
				}
				switch {
				case strings.Contains(h, "taxable"):
					set("tx")
				case strings.Contains(h, "cess"):
					set("cess")
				case strings.Contains(h, "applicable %"):
				case h == "rate" || strings.Contains(h, "gst rate") || strings.Contains(h, "gst %") || strings.Contains(h, "tax rate") || h == "gst" || strings.Contains(h, "rate (%)") || h == "rate %":
					set("rate")
				case strings.Contains(h, "place of supply") || h == "pos" || h == "state" || strings.Contains(h, "state code"):
					set("pos")
				case strings.Contains(h, "hsn") || strings.Contains(h, "sac"):
					set("hsn")
				case strings.Contains(h, "description") || h == "item" || strings.Contains(h, "item name") || strings.Contains(h, "particulars"):
					set("desc")
				case strings.Contains(h, "qty") || strings.Contains(h, "quantity"):
					set("qty")
				case h == "uqc" || h == "unit" || strings.Contains(h, "unit of"):
					set("uqc")
				case h == "type" || strings.Contains(h, "voucher type") || strings.Contains(h, "document type") || strings.Contains(h, "doc type") || h == "kind":
					set("kind")
				case h == "date" || strings.Contains(h, "bill date") || strings.Contains(h, "invoice date") || strings.Contains(h, "voucher date") || strings.Contains(h, "doc date"):
					set("date")
				}
			}
			if hdr < 0 {
				col = map[string]int{}
			}
		}
		if hdr < 0 || col["tx"] < 0 {
			fail(w, 400, "Could not find a \"Taxable value\" column. Use the B2C summary template, a sales sheet with Taxable value / GST rate columns, or the GSTR-1 Excel workbook.")
			return
		}
		if src == "" {
			src = "sales sheet"
		}
		skippedMonth, skippedBad := 0, 0
		for _, row := range table[hdr+1:] {
			get := func(k string) string {
				if i, ok := col[k]; ok && i < len(row) {
					return strings.TrimSpace(row[i])
				}
				return ""
			}
			tx := xlNum(get("tx"))
			if tx == 0 {
				continue
			}
			if d := get("date"); d != "" {
				iso := isoDate(d)
				if iso == "" {
					if n, err := strconv.ParseFloat(d, 64); err == nil && n > 20000 && n < 80000 {
						iso = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(n)).Format("2006-01-02")
					}
				}
				if iso != "" && !strings.HasPrefix(iso, month) {
					skippedMonth++
					continue
				}
			}
			kind := "INV"
			kt := strings.ToLower(get("kind"))
			switch {
			case strings.Contains(kt, "credit") || strings.Contains(kt, "return") || kt == "cn" || kt == "c":
				kind = "CN"
			case strings.Contains(kt, "debit") || kt == "dn" || kt == "d":
				kind = "DN"
			}
			if tx < 0 { // negative lines in a sales register are returns
				kind, tx = "CN", -tx
			}
			rate := xlNum(get("rate"))
			if rate > 0 && rate < 1 && !validRate(rate) {
				rate *= 100 // 0.05 written as a fraction
			}
			pos := posOf(get("pos"))
			if !validRate(rate) || pos == "" {
				skippedBad++
				continue
			}
			k := ak{kind, pos, strings.TrimSpace(get("hsn")), strings.ToUpper(strings.SplitN(get("uqc"), "-", 2)[0]), rate}
			add(k, tx, math.Abs(xlNum(get("cess"))), math.Abs(xlNum(get("qty"))))
			if descs[k] == "" {
				descs[k] = get("desc")
			}
		}
		if skippedMonth > 0 {
			notes = append(notes, fmt.Sprintf("%d row(s) dated outside %s were left out.", skippedMonth, month))
		}
		if skippedBad > 0 {
			notes = append(notes, fmt.Sprintf("%d row(s) with an unknown GST rate or state were left out.", skippedBad))
		}
		if len(order) == 0 {
			fail(w, 400, "No B2C lines found in this file.")
			return
		}
	}
	rows := []b2cRow{}
	for _, k := range order {
		x := acc[k]
		cr := 0.0
		if x[0] > 0 && x[1] > 0 {
			cr = math.Round(x[1]/x[0]*100*1000) / 1000
		}
		rows = append(rows, b2cRow{Kind: k.kind, POS: k.pos, HSN: k.hsn, Desc: trunc(descs[k], 120), Rate: k.rate, Taxable: r2(x[0]), CessRate: cr, Qty: r3(x[2]), UQC: k.uqc})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Kind != rows[j].Kind {
			return map[string]int{"INV": 0, "CN": 1, "DN": 2}[rows[i].Kind] < map[string]int{"INV": 0, "CN": 1, "DN": 2}[rows[j].Kind]
		}
		if rows[i].POS != rows[j].POS {
			return rows[i].POS < rows[j].POS
		}
		return rows[i].Rate < rows[j].Rate
	})
	jsonOut(w, 200, map[string]any{"rows": rows, "source": src, "notes": notes})
}

// GET /api/b2cs/template – sample sales sheet for the B2C summary.
func (a *App) b2cTemplate(w http.ResponseWriter, r *http.Request, u *User) {
	sh := Sheet{Name: "B2C sales",
		Header: []string{"Date", "Type", "Bill / Note No", "Place of supply", "HSN / SAC", "Description", "GST rate %", "Taxable value", "Cess amount", "Quantity", "Unit"},
		Widths: []float64{12, 14, 14, 18, 11, 24, 11, 14, 12, 10, 8},
		Rows: [][]any{
			{"05-09-2026", "Sale", "CB/101", "33-Tamil Nadu", "6109", "Cotton T-shirts", 5.0, 12000.0, 0.0, 60.0, "PCS"},
			{"05-09-2026", "Sale", "CB/102", "33-Tamil Nadu", "6203", "Trousers", 12.0, 8500.0, 0.0, 10.0, "PCS"},
			{"18-09-2026", "Credit note", "CR/7", "33-Tamil Nadu", "6109", "Return of T-shirts", 5.0, 600.0, 0.0, 3.0, "PCS"},
			{"20-09-2026", "Sale", "CB/140", "32-Kerala", "6109", "Cotton T-shirts", 5.0, 4000.0, 0.0, 20.0, "PCS"},
			{"25-09-2026", "Debit note", "DR/2", "33-Tamil Nadu", "6203", "Price revision", 12.0, 250.0, 0.0, 0.0, ""},
		}}
	var buf bytes.Buffer
	writeXLSX(&buf, []Sheet{sh})
	sendFile(w, "B2C_Summary_Template.xlsx", buf.Bytes())
}
