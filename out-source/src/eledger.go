package main

// GST portal electronic ledgers (1.18.0): Electronic Cash Ledger, Electronic Credit Ledger (ITC) and
// Electronic Liability Register, uploaded from the Excel the GST portal gives (Services › Ledgers ›
// … › Download / Save as Excel), kept per client, shown, and exported again in the same layout
// (Excel or PDF). The reader is tolerant: it finds the heading rows itself, joins two- and three-row
// headings (Integrated Tax › Tax / Interest / … / Total) and picks the Total of each head.

import (
	"bytes"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ELRow struct {
	Date    string  `json:"date"`
	Ref     string  `json:"ref,omitempty"`
	Period  string  `json:"period,omitempty"`
	Desc    string  `json:"desc,omitempty"`
	Type    string  `json:"type,omitempty"` // Credit | Debit | Opening
	Amt     tax4    `json:"amt"`
	Total   float64 `json:"total"`
	Bal     tax4    `json:"bal"`
	BalTot  float64 `json:"balTot"`
	HasBal  bool    `json:"hasBal,omitempty"`
	Source  string  `json:"source,omitempty"` // file name
	AddedAt int64   `json:"addedAt,omitempty"`
}

type ELedger struct {
	Client  string   `json:"client"`
	Kind    string   `json:"kind"` // cash | credit | liability
	Rows    []*ELRow `json:"rows"`
	Updated int64    `json:"updated"`
	By      string   `json:"by"`
}

var elKinds = map[string]string{"cash": "Electronic Cash Ledger", "credit": "Electronic Credit Ledger (ITC)", "liability": "Electronic Liability Register"}

func (s *Store) eledger(cid, kind string) *ELedger {
	if s.EL == nil {
		s.EL = map[string]*ELedger{}
	}
	k := cid + "|" + kind
	if s.EL[k] == nil {
		s.EL[k] = &ELedger{Client: cid, Kind: kind}
	}
	return s.EL[k]
}

var reHeads = []struct {
	h  int
	re *regexp.Regexp
}{{0, regexp.MustCompile(`integrated|igst`)}, {1, regexp.MustCompile(`central|cgst`)}, {2, regexp.MustCompile(`state|sgst|ut tax|utgst`)}, {3, regexp.MustCompile(`cess`)}}

// parseELedger reads the portal's Excel / CSV. kind "" = detect.
func parseELedger(rows [][]string, kind, fname string) ([]*ELRow, string, []string) {
	var notes []string
	low := strings.ToLower(fname)
	for i := 0; i < len(rows) && i < 12 && kind == ""; i++ {
		t := strings.ToLower(strings.Join(rows[i], " "))
		switch {
		case strings.Contains(t, "cash ledger"):
			kind = "cash"
		case strings.Contains(t, "credit ledger"):
			kind = "credit"
		case strings.Contains(t, "liability"):
			kind = "liability"
		}
	}
	if kind == "" {
		switch {
		case strings.Contains(low, "cash"):
			kind = "cash"
		case strings.Contains(low, "credit") || strings.Contains(low, "itc"):
			kind = "credit"
		case strings.Contains(low, "liab"):
			kind = "liability"
		}
	}
	// heading row: has "date" and ("description" or "reference")
	h := -1
	for i := 0; i < len(rows) && i < 25; i++ {
		t := strings.ToLower(strings.Join(rows[i], "|"))
		if strings.Contains(t, "date") && (strings.Contains(t, "description") || strings.Contains(t, "reference") || strings.Contains(t, "ref")) {
			h = i
			break
		}
	}
	if h < 0 {
		return nil, kind, []string{"Could not find the heading row (Date, Reference No., Description …) in the file."}
	}
	// join up to 3 heading rows; carry merged group names to the right
	width := 0
	for i := h; i < len(rows) && i < h+3; i++ {
		if len(rows[i]) > width {
			width = len(rows[i])
		}
	}
	head := make([]string, width)
	sub := make([]string, width)
	dataStart := h + 1
	for i := h; i < len(rows) && i < h+3; i++ {
		r := rows[i]
		if i > h { // a sub-heading row has no date-like value in the first columns
			isData := false
			for c := 0; c < len(r) && c < 3; c++ {
				if migDate(r[c]) != "" {
					isData = true
				}
			}
			nonEmpty := 0
			for _, x := range r {
				if strings.TrimSpace(x) != "" {
					nonEmpty++
				}
			}
			if isData || nonEmpty == 0 {
				break
			}
			nums := 0
			for _, x := range r {
				if x = strings.ReplaceAll(strings.TrimSpace(x), ",", ""); x != "" {
					if _, err := strconv.ParseFloat(x, 64); err == nil {
						nums++
					}
				}
			}
			if nums > 0 || strings.Contains(strings.ToLower(strings.Join(r, " ")), "opening") {
				break
			}
			dataStart = i + 1
		}
		carry := ""
		for c := 0; c < width; c++ {
			v := ""
			if c < len(r) {
				v = strings.ToLower(strings.TrimSpace(r[c]))
			}
			if v == "" && i < h+2 {
				v = carry
			} else {
				carry = v
			}
			if v != "" {
				head[c] += " " + v
				if i > h {
					sub[c] = v
				}
			}
		}
	}
	col := func(pred func(string) bool) int {
		for c, s := range head {
			if pred(s) {
				return c
			}
		}
		return -1
	}
	cDate := col(func(s string) bool {
		return strings.Contains(s, "date") && !strings.Contains(s, "reporting") && !strings.Contains(s, "time")
	})
	cRef := col(func(s string) bool {
		return strings.Contains(s, "reference") || strings.Contains(s, "ref no") || strings.Contains(s, "ref.")
	})
	cPer := col(func(s string) bool { return strings.Contains(s, "period") })
	cDesc := col(func(s string) bool { return strings.Contains(s, "description") || strings.Contains(s, "particular") })
	cType := col(func(s string) bool {
		return (strings.Contains(s, "transaction") || strings.Contains(s, "type")) && !strings.Contains(s, "amount")
	})
	// amount and balance columns per head
	type grp struct{ cols []int }
	amt, bal := map[int]*grp{}, map[int]*grp{}
	totAmt, totBal := -1, -1
	for c, s := range head {
		if c == cDate || c == cRef || c == cPer || c == cDesc || c == cType {
			continue
		}
		isBal := strings.Contains(s, "balance")
		hd := -1
		for _, x := range reHeads {
			if x.re.MatchString(s) {
				hd = x.h
				break
			}
		}
		if hd < 0 {
			if strings.Contains(s, "total") {
				if isBal {
					totBal = c
				} else if totAmt < 0 {
					totAmt = c
				}
			}
			continue
		}
		m := amt
		if isBal {
			m = bal
		}
		if m[hd] == nil {
			m[hd] = &grp{}
		}
		m[hd].cols = append(m[hd].cols, c)
	}
	pick := func(g *grp) []int { // the "total" sub-column of a head, else all its columns
		if g == nil {
			return nil
		}
		for _, c := range g.cols {
			if strings.Contains(sub[c], "total") {
				return []int{c}
			}
		}
		return g.cols
	}
	num := func(r []string, c int) float64 {
		if c < 0 || c >= len(r) {
			return 0
		}
		return migNum(r[c])
	}
	get := func(r []string, c int) string {
		if c < 0 || c >= len(r) {
			return ""
		}
		return strings.TrimSpace(r[c])
	}
	if cDate < 0 || len(amt)+len(bal) == 0 {
		return nil, kind, []string{"The file does not look like a GST portal ledger (no Date / Integrated Tax / Central Tax columns)."}
	}
	var out []*ELRow
	for _, r := range rows[dataStart:] {
		d := migDate(strings.Fields(get(r, cDate) + " x")[0])
		desc := get(r, cDesc)
		if d == "" {
			if strings.Contains(strings.ToLower(desc+get(r, 0)+get(r, 1)), "opening") { // opening balance row without a date
				d = "0000-00-00"
			} else {
				continue
			}
		}
		e := &ELRow{Date: d, Ref: get(r, cRef), Period: get(r, cPer), Desc: desc}
		t := strings.ToLower(get(r, cType))
		switch {
		case strings.Contains(strings.ToLower(desc), "opening"):
			e.Type = "Opening"
		case strings.HasPrefix(t, "d") || strings.Contains(t, "debit") || t == "dr":
			e.Type = "Debit"
		case t != "":
			e.Type = "Credit"
		}
		for h := 0; h < 4; h++ {
			for _, c := range pick(amt[h]) {
				e.Amt[h] += num(r, c)
			}
			for _, c := range pick(bal[h]) {
				e.Bal[h] += num(r, c)
				e.HasBal = true
			}
			e.Amt[h], e.Bal[h] = r2(e.Amt[h]), r2(e.Bal[h])
		}
		e.Total = r2(e.Amt.sum())
		if totAmt >= 0 && num(r, totAmt) != 0 {
			e.Total = r2(num(r, totAmt))
		}
		e.BalTot = r2(e.Bal.sum())
		if totBal >= 0 && num(r, totBal) != 0 {
			e.BalTot = r2(num(r, totBal))
		}
		if e.Total == 0 && e.BalTot == 0 && e.Desc == "" {
			continue
		}
		if e.Type == "" {
			e.Type = "Credit"
		}
		out = append(out, e)
	}
	if kind == "" {
		notes = append(notes, "Could not tell which ledger this is – choose Cash, Credit or Liability.")
	}
	return out, kind, notes
}

func elKey(e *ELRow) string {
	return e.Date + "|" + strings.ToUpper(e.Ref) + "|" + strings.ToLower(e.Desc) + "|" + strconv.FormatFloat(e.Total, 'f', 2, 64) + "|" + e.Type
}

// POST /api/eledger/upload (multipart: client, kind, mode=merge|replace, file)
func (a *App) elUpload(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 30<<20)
	cid, kind, mode := r.FormValue("client"), r.FormValue("kind"), r.FormValue("mode")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Choose the ledger file downloaded from the GST portal.")
		return
	}
	data, _ := io.ReadAll(f)
	f.Close()
	if elKinds[kind] == "" {
		kind = ""
	}
	type part struct {
		kind string
		list []*ELRow
	}
	var parts []part
	var notes []string
	// this app's own export: one sheet per ledger
	if kind == "" && len(data) > 2 && data[0] == 'P' && data[1] == 'K' {
		for k, sn := range map[string]string{"cash": "Cash ledger", "credit": "Credit ledger", "liability": "Liability register"} {
			if rows, err := readXLSXSheet(data, sn); err == nil {
				if l, _, _ := parseELedger(rows, k, fh.Filename); len(l) > 0 {
					parts = append(parts, part{k, l})
				}
			}
		}
	}
	if len(parts) == 0 {
		rows, err := readTable(data)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		var list []*ELRow
		list, kind, notes = parseELedger(rows, kind, fh.Filename)
		if kind == "" {
			jsonOut(w, 422, map[string]any{"error": "Choose which ledger this file is (Cash, Credit or Liability).", "needKind": true})
			return
		}
		if len(list) == 0 {
			msg := "No ledger rows found in " + fh.Filename + "."
			if len(notes) > 0 {
				msg = notes[0]
			}
			fail(w, 400, msg)
			return
		}
		parts = append(parts, part{kind, list})
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if a.st.Clients[cid] == nil {
		fail(w, 404, "Client not found.")
		return
	}
	added, dup, total := 0, 0, 0
	var kinds []string
	for _, pt := range parts {
		a1, d1, n1 := a.elMerge(cid, pt.kind, pt.list, mode, fh.Filename, u.Name)
		added, dup, total = added+a1, dup+d1, total+n1
		kinds = append(kinds, pt.kind)
	}
	a.st.persist("eledgers")
	a.audit(r, u, "eledger.upload", a.st.Clients[cid].Name, strings.Join(kinds, ", ")+": "+itoa(added)+" rows")
	jsonOut(w, 200, map[string]any{"kind": kinds[0], "kinds": kinds, "added": added, "duplicate": dup, "rows": total, "notes": notes})
}

func (a *App) elMerge(cid, kind string, list []*ELRow, mode, fname, by string) (added, dup, total int) {
	L := a.st.eledger(cid, kind)
	if mode == "replace" {
		L.Rows = nil
	}
	have := map[string]bool{}
	for _, e := range L.Rows {
		have[elKey(e)] = true
	}
	for _, e := range list {
		if have[elKey(e)] {
			dup++
			continue
		}
		e.Source, e.AddedAt = fname, now()
		L.Rows = append(L.Rows, e)
		have[elKey(e)] = true
		added++
	}
	sort.SliceStable(L.Rows, func(i, j int) bool { return L.Rows[i].Date < L.Rows[j].Date })
	L.Updated, L.By = now(), by
	return added, dup, len(L.Rows)
}

type elOut struct {
	Kind    string   `json:"kind"`
	Title   string   `json:"title"`
	Rows    []*ELRow `json:"rows"`
	Opening tax4     `json:"opening"`
	Credits tax4     `json:"credits"`
	Debits  tax4     `json:"debits"`
	Closing tax4     `json:"closing"`
	Updated int64    `json:"updated"`
	By      string   `json:"by"`
	Count   int      `json:"count"`
}

func (a *App) elView(cid, kind, from, to string) *elOut {
	o := &elOut{Kind: kind, Title: elKinds[kind], Rows: []*ELRow{}}
	L := a.st.EL[cid+"|"+kind]
	if L == nil {
		return o
	}
	o.Updated, o.By, o.Count = L.Updated, L.By, len(L.Rows)
	var last *ELRow
	for _, e := range L.Rows {
		if e.Date == "0000-00-00" || (from != "" && e.Date < from) {
			if e.HasBal {
				last = e
			}
			if e.Type == "Opening" && e.Date == "0000-00-00" && from == "" {
				o.Rows = append(o.Rows, e)
			}
			continue
		}
		if to != "" && e.Date > to {
			continue
		}
		o.Rows = append(o.Rows, e)
	}
	if last != nil {
		o.Opening = last.Bal
	}
	for _, e := range o.Rows {
		if e.Type == "Opening" && e.HasBal {
			o.Opening = e.Bal
		}
	}
	for _, e := range o.Rows {
		for h := 0; h < 4; h++ {
			switch e.Type {
			case "Debit":
				o.Debits[h] += e.Amt[h]
			case "Credit":
				o.Credits[h] += e.Amt[h]
			}
		}
		if e.HasBal {
			o.Closing = e.Bal
		}
	}
	for h := 0; h < 4; h++ {
		o.Credits[h], o.Debits[h] = r2(o.Credits[h]), r2(o.Debits[h])
	}
	return o
}

// GET /api/eledger?client&kind&from&to
func (a *App) elGet(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid, kind := q.Get("client"), q.Get("kind")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	if elKinds[kind] == "" {
		kind = "cash"
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	o := a.elView(cid, kind, q.Get("from"), q.Get("to"))
	cnt := map[string]int{}
	for k := range elKinds {
		if L := a.st.EL[cid+"|"+k]; L != nil {
			cnt[k] = len(L.Rows)
		}
	}
	jsonOut(w, 200, map[string]any{"ledger": o, "counts": cnt})
}

var elHeader = []string{"Sr. No.", "Date", "Reference No.", "Tax Period", "Description", "Transaction Type", "Integrated Tax (₹)", "Central Tax (₹)", "State/UT Tax (₹)", "CESS (₹)", "Total Amount (₹)",
	"Balance – Integrated Tax (₹)", "Balance – Central Tax (₹)", "Balance – State/UT Tax (₹)", "Balance – CESS (₹)", "Balance – Total (₹)"}

func elSheet(name string, o *elOut) Sheet {
	sh := Sheet{Name: name, Header: elHeader, Widths: []float64{6, 11, 20, 10, 40, 11, 13, 13, 13, 10, 14, 14, 14, 14, 10, 14}}
	for i, e := range o.Rows {
		d := dmyX(e.Date)
		if e.Date == "0000-00-00" {
			d = ""
		}
		row := []any{i + 1, d, e.Ref, e.Period, e.Desc, e.Type, nz(e.Amt[0]), nz(e.Amt[1]), nz(e.Amt[2]), nz(e.Amt[3]), nz(e.Total)}
		if e.HasBal {
			row = append(row, e.Bal[0], e.Bal[1], e.Bal[2], e.Bal[3], e.BalTot)
		}
		sh.Rows = append(sh.Rows, row)
	}
	return sh
}

// GET /api/eledger/export?client&kind=cash|credit|liability|all&from&to&fmt=xlsx|pdf&blank=1
func (a *App) elExport(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid, kind := q.Get("client"), q.Get("kind")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[cid]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	kinds := []string{kind}
	if kind == "all" || elKinds[kind] == "" {
		kinds = []string{"cash", "credit", "liability"}
	}
	base := strings.NewReplacer("/", "-", " ", "_").Replace(firstNonEmpty(c.Code, c.Name))
	if q.Get("fmt") == "pdf" && len(kinds) == 1 {
		o := a.elView(cid, kinds[0], q.Get("from"), q.Get("to"))
		T := &tableOut{Title: c.Name + " – " + o.Title, Sub: c.GSTIN + optS(ddmmyyyy(q.Get("from"), "-"), " · ") + optS(ddmmyyyy(q.Get("to"), "-"), " to "), Bold: map[int]bool{},
			Header: []string{"Date", "Reference No.", "Description", "Type", "IGST", "CGST", "SGST", "Cess", "Total", "Balance"},
			Widths: []float64{13, 18, 27, 9, 11, 11, 11, 8, 12, 12}, Num: []bool{false, false, false, false, true, true, true, true, true, true}}
		for _, e := range o.Rows {
			d := ddmmyyyy(e.Date, "-")
			if e.Date == "0000-00-00" {
				d = ""
			}
			var b any
			if e.HasBal {
				b = e.BalTot
			}
			T.Rows = append(T.Rows, []any{d, e.Ref, e.Desc, e.Type, e.Amt[0], e.Amt[1], e.Amt[2], e.Amt[3], e.Total, b})
		}
		T.Rows = append(T.Rows, []any{"", "", "Total credits", "", o.Credits[0], o.Credits[1], o.Credits[2], o.Credits[3], o.Credits.sum(), nil},
			[]any{"", "", "Total debits", "", o.Debits[0], o.Debits[1], o.Debits[2], o.Debits[3], o.Debits.sum(), nil},
			[]any{"", "", "Closing balance", "", o.Closing[0], o.Closing[1], o.Closing[2], o.Closing[3], o.Closing.sum(), nil})
		for i := len(T.Rows) - 3; i < len(T.Rows); i++ {
			T.Bold[i] = true
		}
		sendFile(w, base+"_"+kinds[0]+"_ledger.pdf", pdfTable(T))
		return
	}
	var sheets []Sheet
	for _, k := range kinds {
		o := &elOut{Title: elKinds[k]}
		if q.Get("blank") != "1" {
			o = a.elView(cid, k, q.Get("from"), q.Get("to"))
		}
		sheets = append(sheets, elSheet(map[string]string{"cash": "Cash ledger", "credit": "Credit ledger", "liability": "Liability register"}[k], o))
	}
	var buf bytes.Buffer
	if q.Get("blank") != "1" {
		sheets = xlTitled(sheets, strings.ReplaceAll(base, "_", " ")+" – GST electronic ledgers", "Period "+q.Get("from")+" to "+q.Get("to"), "Prepared "+time.Now().In(istZone()).Format("02-01-2006 15:04")+" · Mukundha Billing")
	}
	writeXLSX(&buf, sheets)
	nm := base + "_GST_eledgers.xlsx"
	if len(kinds) == 1 {
		nm = base + "_" + kinds[0] + "_ledger.xlsx"
	}
	if q.Get("blank") == "1" {
		nm = "GST_portal_ledger_template.xlsx"
	}
	sendFile(w, nm, buf.Bytes())
}

// POST /api/eledger/clear {client, kind}
func (a *App) elClear(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Kind string }
	if readBody(r, &in) != nil || elKinds[in.Kind] == "" || !u.canClient(in.Client) {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	delete(a.st.EL, in.Client+"|"+in.Kind)
	a.st.persist("eledgers")
	a.audit(r, u, "eledger.clear", in.Client, elKinds[in.Kind])
	jsonOut(w, 200, map[string]bool{"ok": true})
}
