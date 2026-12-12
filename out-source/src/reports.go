package main

// GST reports from the GST portal through the GSP (1.8.0)
//
// Data read once per client-month and kept (Store.PD, "portaldata"), so a report can be re-run,
// filtered and downloaded without another OTP:
//   g1 – GSTR-1 sections b2b, b2cl, b2cs, cdnr, cdnur, exp, hsn   GET gstrs/gstr-1/<sec>/{y}/{m}
//   g3 – GSTR-3B details                                           GET gstrs/gstr-3b/{y}/{m}
//   2a – GSTR-2A b2b, cdn                                          GET gstrs/gstr-2a/<sec>/{y}/{m}
//   2b – GSTR-2B document                                          GET gstrs/gstr-2b/{y}/{m} (+file_number pages)
// POST /api/gstreports {client, report, from, to, refresh, clients[]} → table; GET /api/gstreports/xlsx → Excel.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

type portalDoc struct {
	At   int64           `json:"at"`
	By   string          `json:"by"`
	Note string          `json:"note,omitempty"` // e.g. "no data on the portal"
	Data json.RawMessage `json:"data"`
}

type repCol struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Num   bool   `json:"num,omitempty"`
}

type repOut struct {
	Report  string           `json:"report"`
	Title   string           `json:"title"`
	Group   string           `json:"group"`
	Cols    []repCol         `json:"cols"`
	Rows    []map[string]any `json:"rows"`
	Total   map[string]any   `json:"total,omitempty"`
	Notes   []string         `json:"notes,omitempty"`
	Months  []string         `json:"months"`
	Tabs    []repTab         `json:"tabs,omitempty"` // section-wise reports (summary + document detail per section)
	Fetched int              `json:"fetched"`        // months read from the portal now
	Cached  int              `json:"cached"`
}

var gstReports = []struct{ ID, Group, Title string }{
	{"g1rate", "GSTR-1", "GSTR-1 Rate wise report"},
	{"g1sum", "GSTR-1", "GSTR-1 Summary report"},
	{"g1hsn", "GSTR-1", "GSTR-1 HSN summary report"},
	{"g1cust", "GSTR-1", "GSTR-1 Customer wise report"},
	{"g1err", "GSTR-1", "GSTR-1 Error log"},
	{"g1py", "GSTR-1", "GSTR-1 (P.Y. invoices shown in C.Y.)"},
	{"g3vg1tax", "GSTR-3B", "GSTR-3B vs GSTR-1 Tax report"},
	{"g3vg1", "GSTR-3B", "GSTR-3B vs GSTR-1 Comparison"},
	{"g3v2a", "GSTR-3B", "GSTR-3B vs GSTR-2A ITC report"},
	{"g3liab", "GSTR-3B", "GSTR-3B Liability report"},
	{"g3off", "GSTR-3B", "GSTR-3B Offset summary"},
	{"g3annual", "GSTR-3B", "GSTR-3B Annual summary report"},
	{"g3v2b", "GSTR-3B", "GSTR-3B vs GSTR-2B ITC report"},
	{"a2rate", "GSTR-2A/2B", "GSTR-2A Rate wise report"},
	{"b2rate", "GSTR-2A/2B", "GSTR-2B Rate wise report"},
	{"a2sup", "GSTR-2A/2B", "GSTR-2A Supplier wise report"},
	{"b2sup", "GSTR-2A/2B", "GSTR-2B Supplier wise report"},
	{"purrate", "GSTR-2A/2B", "Purchase Rate wise report (books)"},
	{"b2py", "GSTR-2A/2B", "GSTR-2B (P.Y. invoices shown in C.Y.)"},
	{"a2py", "GSTR-2A/2B", "GSTR-2A (P.Y. invoices shown in C.Y.)"},
	{"multi", "GSTR-2A/2B", "GSTR-2A/2B Multiple company report"},
}

func repMeta(id string) (string, string) {
	for _, r := range gstReports {
		if r.ID == id {
			return r.Group, r.Title
		}
	}
	return "", ""
}

// monthsBetween: YYYY-MM list from..to (at most 24).
func monthsBetween(from, to string) []string {
	a, e1 := time.Parse("2006-01", from)
	b, e2 := time.Parse("2006-01", to)
	if e1 != nil || e2 != nil || b.Before(a) {
		return nil
	}
	var out []string
	for t := a; !t.After(b) && len(out) < 24; t = t.AddDate(0, 1, 0) {
		out = append(out, t.Format("2006-01"))
	}
	return out
}

// fyStartYear: 2026-09 -> 2026, 2027-02 -> 2026.
func fyStartYear(month string) int {
	y, _ := strconv.Atoi(month[:4])
	if m, _ := strconv.Atoi(month[5:7]); m < 4 {
		return y - 1
	}
	return y
}

// fyOfDate: "05-09-2026" or "2026-09-05" -> FY start year (0 if unknown).
func fyOfDate(d string) int {
	iso := d
	if len(d) == 10 && d[2] == '-' {
		iso = ddmmyyyyToISO(d)
	}
	if len(iso) < 7 {
		return 0
	}
	return fyStartYear(iso[:7])
}

func fyLabel(y int) string { return fmt.Sprintf("%d-%02d", y, (y+1)%100) }

/* ---------------- reading from the portal (cached) ---------------- */

func gstnNoData(err error) bool {
	var ge *gspError
	return asGsp(err, &ge) && ge.HTTP == 200 && ge.Code != "" && ge.Code != "NOSESSION" && ge.Code != "ZNSESSION" && ge.Code != "ZNNET"
}

// g1Section reads one GSTR-1 section; ok=false when the portal has none for the month.
func (a *App) g1Section(c *Client, y, m, sec string) (any, bool, error) {
	d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/gstr-1/"+sec+"/"+y+"/"+m, nil)
	if err != nil {
		if gstnNoData(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	x := inner(d)
	keys := []string{sec}
	if sec == "nil" { // some providers name Table 8 differently
		keys = append(keys, "nil_sup", "nilsup", "NIL", "nil_supplies")
	}
	for _, k := range keys {
		if v, ok := x[k]; ok && v != nil {
			return v, true, nil
		}
	}
	if sec == "nil" { // the section itself returned as {inv:[...]}
		if _, ok := x["inv"]; ok {
			return x, true, nil
		}
	}
	return nil, false, nil
}

func (a *App) portalFetch(c *Client, month, kind string) (map[string]any, string, error) {
	y, m, _ := ymPath(month)
	out := map[string]any{}
	note := ""
	switch kind {
	case "g1":
		got := 0
		for _, sec := range []string{"b2b", "b2cl", "b2cs", "cdnr", "cdnur", "exp", "nil", "hsn"} {
			v, ok, err := a.g1Section(c, y, m, sec)
			if err != nil {
				return nil, "", err
			}
			if sec == "nil" {
				out["_nil"] = true // 1.42.1: Table 8 was asked for (even when there is none)
			}
			if ok {
				out[sec] = v
				got++
			}
		}
		if got == 0 {
			note = "no GSTR-1 data on the portal"
		}
	case "g3":
		d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/gstr-3b/"+y+"/"+m, nil)
		if err != nil {
			if gstnNoData(err) {
				return out, "GSTR-3B not saved / filed", nil
			}
			return nil, "", err
		}
		out = inner(d)
	case "2a":
		for _, sec := range []string{"b2b", "cdn", "b2ba", "cdna", "isd"} {
			d, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/gstr-2a/"+sec+"/"+y+"/"+m, nil)
			if err != nil {
				if gstnNoData(err) {
					continue
				}
				return nil, "", err
			}
			if v, ok := inner(d)[sec]; ok {
				out[sec] = v
			}
		}
	case "2b":
		path := "/gst/compliance/tax-payer/gstrs/gstr-2b/" + y + "/" + m
		d, err := a.gspCall(c.ID, "GET", path, nil)
		if err != nil {
			if gstnNoData(err) {
				return out, "GSTR-2B not generated", nil
			}
			return nil, "", err
		}
		x := inner(d)
		if dd, ok := x["data"].(map[string]any); ok {
			x = dd
		}
		docdata, _ := x["docdata"].(map[string]any)
		if docdata == nil {
			docdata = map[string]any{}
		}
		if fc := int(anyNum(x["fc"])); fc > 1 {
			for i := 2; i <= fc; i++ {
				d2, err := a.gspCall(c.ID, "GET", fmt.Sprintf("%s?file_number=%d", path, i), nil)
				if err != nil {
					return nil, "", err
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
		}
		out["docdata"] = docdata
	}
	return out, note, nil
}

// portalData: one client-month-kind, from the cache unless refresh; fetched counts reads from the portal.
func (a *App) portalData(c *Client, month, kind, by string, refresh bool, fetched *int) (map[string]any, string, error) {
	key := c.ID + "|" + month + "|" + kind
	a.st.mu.RLock()
	pd := a.st.PD[key]
	a.st.mu.RUnlock()
	if pd != nil && !refresh {
		var m map[string]any
		json.Unmarshal(pd.Data, &m)
		// 1.42.1: GSTR-1 months read before 1.23.0 never asked for Table 8 (nil / exempt / non-GST).
		// Read just that section once and keep it with the month.
		if kind == "g1" && m != nil && m["_nil"] == nil && m["nil"] == nil && !strings.HasPrefix(pd.Note, "no GSTR-1") {
			y, mm, _ := ymPath(month)
			if v, ok, err := a.g1Section(c, y, mm, "nil"); err == nil {
				m["_nil"] = true
				if ok {
					m["nil"] = v
				}
				*fetched++
				b, _ := json.Marshal(m)
				a.st.mu.Lock()
				a.st.PD[key] = &portalDoc{At: pd.At, By: pd.By, Note: pd.Note, Data: b}
				a.st.persist("portaldata")
				a.st.mu.Unlock()
			} else {
				return m, strings.TrimSpace(pd.Note + " (nil / exempt not read yet – sign in to GST and press Refresh)"), nil
			}
		}
		return m, pd.Note, nil
	}
	m, note, err := a.portalFetch(c, month, kind)
	if err != nil {
		if pd != nil { // keep showing what was read before
			var old map[string]any
			json.Unmarshal(pd.Data, &old)
			return old, pd.Note + " (portal not reachable now: " + trunc(err.Error(), 80) + ")", nil
		}
		return nil, "", err
	}
	*fetched++
	b, _ := json.Marshal(m)
	a.st.mu.Lock()
	a.st.PD[key] = &portalDoc{At: now(), By: by, Note: note, Data: b}
	a.st.persist("portaldata")
	a.st.mu.Unlock()
	return m, note, nil
}

/* ---------------- small helpers ---------------- */

type t5 struct{ Txval, I, C, S, Cs float64 }

func (x *t5) add(o t5, sign float64) {
	x.Txval += sign * o.Txval
	x.I += sign * o.I
	x.C += sign * o.C
	x.S += sign * o.S
	x.Cs += sign * o.Cs
}
func (x t5) tax() float64 { return x.I + x.C + x.S + x.Cs }
func (x t5) row(r map[string]any) map[string]any {
	r["txval"], r["igst"], r["cgst"], r["sgst"], r["cess"], r["tax"] = r2(x.Txval), r2(x.I), r2(x.C), r2(x.S), r2(x.Cs), r2(x.tax())
	return r
}

var t5Cols = []repCol{{"txval", "Taxable value", true}, {"igst", "IGST", true}, {"cgst", "CGST", true}, {"sgst", "SGST", true}, {"cess", "Cess", true}, {"tax", "Total tax", true}}

// itmT5: GSTN itm_det {rt, txval, iamt, camt, samt, csamt}
func itmT5(it map[string]any) (float64, t5) {
	d, _ := it["itm_det"].(map[string]any)
	if d == nil {
		d = it
	}
	return jnum(d, "rt"), t5{jnum(d, "txval"), jnum(d, "iamt"), jnum(d, "camt"), jnum(d, "samt"), jnum(d, "csamt")}
}

// b2Items: GSTR-2B items {rt, txval, igst, cgst, sgst, cess}
func b2T5(it map[string]any) (float64, t5) {
	return jnum(it, "rt"), t5{jnum(it, "txval"), jnum(it, "igst"), jnum(it, "cgst"), jnum(it, "sgst"), jnum(it, "cess")}
}

type pdoc struct {
	Sec, CTIN, Name, No, Date, Kind string // Kind INV | CN | DN
	Val                             float64
	Rates                           map[float64]t5
}

func (d pdoc) sum() t5 {
	var x t5
	for _, v := range d.Rates {
		x.add(v, 1)
	}
	return x
}
func (d pdoc) sign() float64 {
	if d.Kind == "CN" {
		return -1
	}
	return 1
}

// g1PortalDocs: document list of a GSTR-1 (portal JSON); b2cs as one summary entry per rate / POS.
func g1PortalDocs(p map[string]any) []pdoc {
	var out []pdoc
	addItms := func(d *pdoc, itms []map[string]any) {
		d.Rates = map[float64]t5{}
		for _, it := range itms {
			rt, v := itmT5(it)
			x := d.Rates[rt]
			x.add(v, 1)
			d.Rates[rt] = x
		}
	}
	for _, g := range jarr(p["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			d := pdoc{Sec: "B2B", CTIN: jstr(g, "ctin"), No: jstr(inv, "inum"), Date: jstr(inv, "idt"), Kind: "INV", Val: jnum(inv, "val")}
			if t := strings.ToUpper(jstr(inv, "inv_typ")); t == "SEWP" || t == "SEWOP" {
				d.Sec = "SEZ"
			}
			addItms(&d, jarr(inv["itms"]))
			out = append(out, d)
		}
	}
	for _, g := range jarr(p["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			d := pdoc{Sec: "B2CL", No: jstr(inv, "inum"), Date: jstr(inv, "idt"), Kind: "INV", Val: jnum(inv, "val")}
			addItms(&d, jarr(inv["itms"]))
			out = append(out, d)
		}
	}
	for _, g := range jarr(p["exp"]) {
		for _, inv := range jarr(g["inv"]) {
			d := pdoc{Sec: "EXP " + strings.ToUpper(jstr(g, "exp_typ")), No: jstr(inv, "inum"), Date: jstr(inv, "idt"), Kind: "INV", Val: jnum(inv, "val")}
			addItms(&d, jarr(inv["itms"]))
			out = append(out, d)
		}
	}
	for _, g := range jarr(p["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			k := map[bool]string{true: "CN", false: "DN"}[strings.ToUpper(jstr(n, "ntty")) == "C"]
			d := pdoc{Sec: "CDNR", CTIN: jstr(g, "ctin"), No: jstr(n, "nt_num"), Date: jstr(n, "nt_dt"), Kind: k, Val: jnum(n, "val")}
			addItms(&d, jarr(n["itms"]))
			out = append(out, d)
		}
	}
	for _, n := range jarr(p["cdnur"]) {
		k := map[bool]string{true: "CN", false: "DN"}[strings.ToUpper(jstr(n, "ntty")) == "C"]
		d := pdoc{Sec: "CDNUR", No: jstr(n, "nt_num"), Date: jstr(n, "nt_dt"), Kind: k, Val: jnum(n, "val")}
		addItms(&d, jarr(n["itms"]))
		out = append(out, d)
	}
	for _, x := range jarr(p["b2cs"]) {
		rt := jnum(x, "rt")
		v := t5{jnum(x, "txval"), jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "csamt")}
		out = append(out, pdoc{Sec: "B2CS", No: "POS " + jstr(x, "pos") + " · " + jstr(x, "sply_ty"), Kind: "INV", Rates: map[float64]t5{rt: v}})
	}
	// 1.23.0: Table 8 – nil rated / exempt / non-GST (value only, shown at 0 %)
	nilSec := p["nil"]
	if m, ok := nilSec.(map[string]any); ok {
		nilSec = m["inv"]
	}
	for _, x := range jarr(nilSec) {
		v := jnum(x, "expt_amt") + jnum(x, "nil_amt") + jnum(x, "ngsup_amt")
		if v != 0 {
			out = append(out, pdoc{Sec: "NIL / EXEMPT", No: jstr(x, "sply_ty"), Kind: "INV", Rates: map[float64]t5{0: {Txval: v}}})
		}
	}
	return out
}

func a2Docs(p map[string]any) []pdoc {
	var out []pdoc
	for _, g := range jarr(p["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			d := pdoc{Sec: "B2B", CTIN: jstr(g, "ctin"), No: jstr(inv, "inum"), Date: jstr(inv, "idt"), Kind: "INV", Val: jnum(inv, "val"), Rates: map[float64]t5{}}
			for _, it := range jarr(inv["itms"]) {
				rt, v := itmT5(it)
				x := d.Rates[rt]
				x.add(v, 1)
				d.Rates[rt] = x
			}
			out = append(out, d)
		}
	}
	for _, g := range jarr(p["cdn"]) {
		for _, n := range jarr(g["nt"]) {
			k := map[bool]string{true: "CN", false: "DN"}[strings.ToUpper(jstr(n, "ntty")) == "C"]
			d := pdoc{Sec: "CDN", CTIN: jstr(g, "ctin"), No: jstr(n, "nt_num"), Date: jstr(n, "nt_dt"), Kind: k, Val: jnum(n, "val"), Rates: map[float64]t5{}}
			for _, it := range jarr(n["itms"]) {
				rt, v := itmT5(it)
				x := d.Rates[rt]
				x.add(v, 1)
				d.Rates[rt] = x
			}
			out = append(out, d)
		}
	}
	return out
}

func b2Docs(p map[string]any) []pdoc {
	var out []pdoc
	dd, _ := p["docdata"].(map[string]any)
	items := func(d *pdoc, its []map[string]any, inv map[string]any) {
		d.Rates = map[float64]t5{}
		if len(its) == 0 { // invoice-level figures only
			its = []map[string]any{inv}
		}
		for _, it := range its {
			rt, v := b2T5(it)
			x := d.Rates[rt]
			x.add(v, 1)
			d.Rates[rt] = x
		}
	}
	for _, sec := range []string{"b2b", "b2ba"} {
		for _, g := range jarr(dd[sec]) {
			for _, inv := range jarr(g["inv"]) {
				d := pdoc{Sec: strings.ToUpper(sec), CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), No: jstr(inv, "inum"), Date: jstr(inv, "dt"), Kind: "INV", Val: jnum(inv, "val")}
				items(&d, jarr(inv["items"]), inv)
				out = append(out, d)
			}
		}
	}
	for _, sec := range []string{"cdnr", "cdnra"} {
		for _, g := range jarr(dd[sec]) {
			for _, n := range jarr(g["nt"]) {
				k := map[bool]string{true: "CN", false: "DN"}[strings.ToUpper(jstr(n, "typ")) == "C"]
				d := pdoc{Sec: strings.ToUpper(sec), CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), No: firstNonEmpty(jstr(n, "ntnum"), jstr(n, "nt_num")), Date: jstr(n, "dt"), Kind: k, Val: jnum(n, "val")}
				items(&d, jarr(n["items"]), n)
				out = append(out, d)
			}
		}
	}
	return out
}

// g3Head: one GSTR-3B block {txval, iamt, camt, samt, csamt}
func g3Head(m map[string]any) t5 {
	if m == nil {
		return t5{}
	}
	return t5{jnum(m, "txval"), jnum(m, "iamt"), jnum(m, "camt"), jnum(m, "samt"), jnum(m, "csamt")}
}

func g3Map(p map[string]any, keys ...string) map[string]any {
	cur := p
	for _, k := range keys {
		n, _ := cur[k].(map[string]any)
		if n == nil {
			return nil
		}
		cur = n
	}
	return cur
}

// g3Out: 3.1 (a)+(b)+(c? no tax)+(d excluded) – outward tax as per GSTR-3B
const nilRate = 999

// g3Exempt: 3.1(c) nil / exempt + 3.1(e) non-GST value.
func g3Exempt(p map[string]any) float64 {
	return g3Head(g3Map(p, "sup_details", "osup_nil_exmp")).Txval + g3Head(g3Map(p, "sup_details", "osup_nongst")).Txval
}

func g3Out(p map[string]any) t5 {
	var x t5
	x.add(g3Head(g3Map(p, "sup_details", "osup_det")), 1)
	x.add(g3Head(g3Map(p, "sup_details", "osup_zero")), 1)
	return x
}

// g3ITC: 4(C) net ITC, else 4(A) − 4(B)
func g3ITC(p map[string]any) t5 {
	if n := g3Map(p, "itc_elg", "itc_net"); n != nil {
		return g3Head(n)
	}
	var x t5
	ie := g3Map(p, "itc_elg")
	for _, r := range jarr(ie["itc_avl"]) {
		x.add(g3Head(r), 1)
	}
	for _, r := range jarr(ie["itc_rev"]) {
		x.add(g3Head(r), -1)
	}
	return x
}

func monthLabel(m string) string { return fmtMonth(m) }

func partyNames(s *Store, cid string) map[string]string {
	out := map[string]string{}
	for _, p := range s.Parties {
		if p.ClientID == cid && len(p.GSTIN) == 15 {
			out[strings.ToUpper(p.GSTIN)] = p.Name
		}
	}
	return out
}

/* ---------------- the reports ---------------- */

func (a *App) buildReport(c *Client, rep string, months []string, by string, refresh bool, clientIDs []string, u *User) (*repOut, error) {
	grp, title := repMeta(rep)
	if title == "" {
		return nil, fmt.Errorf("unknown report")
	}
	out := &repOut{Report: rep, Title: title, Group: grp, Months: months, Rows: []map[string]any{}}
	note := func(m, n string) {
		if n != "" {
			out.Notes = append(out.Notes, fmtMonth(m)+": "+n)
		}
	}
	get := func(m, kind string) (map[string]any, error) {
		before := out.Fetched
		d, n, err := a.portalData(c, m, kind, by, refresh, &out.Fetched)
		if err == nil && out.Fetched == before {
			out.Cached++
		}
		note(m, n)
		return d, err
	}
	a.st.mu.RLock()
	names := partyNames(a.st, c.ID)
	a.st.mu.RUnlock()
	nameOf := func(ctin, fallback string) string {
		return firstNonEmpty(names[strings.ToUpper(ctin)], fallback)
	}
	fyNow := fyStartYear(months[len(months)-1])

	switch rep {
	case "g1rate", "a2rate", "b2rate":
		kind := map[string]string{"g1rate": "g1", "a2rate": "2a", "b2rate": "2b"}[rep]
		out.Cols = append([]repCol{{"month", "Month", false}, {"rate", "Rate %", true}, {"docs", "Documents", true}}, t5Cols...)
		for _, m := range months {
			p, err := get(m, kind)
			if err != nil {
				return nil, err
			}
			var docs []pdoc
			switch kind {
			case "g1":
				docs = g1PortalDocs(p)
			case "2a":
				docs = a2Docs(p)
			default:
				docs = b2Docs(p)
			}
			agg, cnt := map[float64]*t5{}, map[float64]int{}
			for _, d := range docs {
				for rt, v := range d.Rates {
					if d.Sec == "NIL / EXEMPT" {
						rt = nilRate // 1.42.1: own row, not mixed with 0 % taxable lines
					}
					if agg[rt] == nil {
						agg[rt] = &t5{}
					}
					agg[rt].add(v, d.sign())
					cnt[rt]++
				}
			}
			var rts []float64
			for rt := range agg {
				rts = append(rts, rt)
			}
			sort.Float64s(rts)
			for _, rt := range rts {
				var rv any = rt
				if rt == nilRate {
					rv = "Nil / exempt / non-GST"
				}
				out.Rows = append(out.Rows, agg[rt].row(map[string]any{"month": fmtMonth(m), "rate": rv, "docs": cnt[rt]}))
			}
		}
		out.Notes = append(out.Notes, "Credit notes are deducted. B2C (small) is counted as one entry per rate and place of supply.")
		if kind == "g1" {
			out.Notes = append(out.Notes, "Nil / exempt / non-GST = GSTR-1 Table 8 (value only, counted once per supply type).")
		}

	case "g1sum":
		out.Cols = append([]repCol{{"month", "Month", false}, {"section", "Section", false}, {"docs", "Records", true}}, t5Cols...)
		for _, m := range months {
			p, err := get(m, "g1")
			if err != nil {
				return nil, err
			}
			agg, cnt := map[string]*t5{}, map[string]int{}
			var order []string
			for _, d := range g1PortalDocs(p) {
				k := d.Sec
				if d.Kind != "INV" {
					k += " (" + d.Kind + ")"
				}
				if agg[k] == nil {
					agg[k] = &t5{}
					order = append(order, k)
				}
				agg[k].add(d.sum(), d.sign())
				cnt[k]++
			}
			for _, k := range order {
				out.Rows = append(out.Rows, agg[k].row(map[string]any{"month": fmtMonth(m), "section": k, "docs": cnt[k]}))
			}
		}

	case "g1hsn":
		out.Cols = []repCol{{"hsn", "HSN / SAC", false}, {"desc", "Description", false}, {"uqc", "UQC", false}, {"rate", "Rate %", true}, {"qty", "Quantity", true}, {"txval", "Taxable value", true}, {"igst", "IGST", true}, {"cgst", "CGST", true}, {"sgst", "SGST", true}, {"cess", "Cess", true}, {"tax", "Total tax", true}, {"part", "Table", false}}
		type hk struct {
			hsn, uqc, part string
			rt             float64
		}
		agg := map[hk]*struct {
			desc string
			qty  float64
			v    t5
		}{}
		var keys []hk
		for _, m := range months {
			p, err := get(m, "g1")
			if err != nil {
				return nil, err
			}
			h, _ := p["hsn"].(map[string]any)
			parts := map[string][]map[string]any{"": jarr(h["data"]), "B2B": jarr(h["hsn_b2b"]), "B2C": jarr(h["hsn_b2c"])}
			for part, rows := range parts {
				for _, r := range rows {
					k := hk{jstr(r, "hsn_sc"), jstr(r, "uqc"), part, jnum(r, "rt")}
					x := agg[k]
					if x == nil {
						x = &struct {
							desc string
							qty  float64
							v    t5
						}{desc: jstr(r, "desc", "user_desc")}
						agg[k] = x
						keys = append(keys, k)
					}
					x.qty += jnum(r, "qty")
					x.v.add(t5{jnum(r, "txval"), jnum(r, "iamt"), jnum(r, "camt"), jnum(r, "samt"), jnum(r, "csamt")}, 1)
				}
			}
		}
		sort.Slice(keys, func(i, j int) bool {
			return keys[i].hsn < keys[j].hsn || keys[i].hsn == keys[j].hsn && keys[i].rt < keys[j].rt
		})
		for _, k := range keys {
			x := agg[k]
			out.Rows = append(out.Rows, x.v.row(map[string]any{"hsn": k.hsn, "desc": x.desc, "uqc": k.uqc, "rate": k.rt, "qty": r2(x.qty), "part": firstNonEmpty(k.part, "12")}))
		}

	case "g1cust", "a2sup", "b2sup":
		kind := map[string]string{"g1cust": "g1", "a2sup": "2a", "b2sup": "2b"}[rep]
		who := map[bool]string{true: "Customer", false: "Supplier"}[rep == "g1cust"]
		all := map[string][]rdoc{}
		for _, m := range months {
			p, err := get(m, kind)
			if err != nil {
				return nil, err
			}
			switch kind {
			case "g1":
				mergeDocs(all, parseG1(p), m)
			case "2a":
				mergeDocs(all, parse2A(p), m)
			default:
				mergeDocs(all, parse2B(p), m)
			}
		}
		secs, plab := b2Secs, "Supplier period"
		if kind == "2a" {
			secs = a2Secs
		} else if kind == "g1" {
			secs, plab = g1Secs, "Return period"
		}
		out.Tabs = partyTabs(secs, all, who, names, plab)
		if len(out.Tabs) > 0 {
			out.Cols, out.Rows = out.Tabs[0].Cols, out.Tabs[0].Rows
		}
		if kind == "2b" {
			out.Notes = append(out.Notes, "Return status / filing date = the supplier's GSTR-1 / IFF filing as shown in GSTR-2B. ITC Available = as per GSTR-2B (Y/N).")
		} else if kind == "2a" {
			out.Notes = append(out.Notes, "Return status = supplier's GSTR-1 filing status (cfs) and GSTR-3B (cfs3b) as shown in GSTR-2A.")
		}

	case "g1py", "a2py", "b2py":
		kind := map[string]string{"g1py": "g1", "a2py": "2a", "b2py": "2b"}[rep]
		out.Cols = append([]repCol{{"month", "Return period", false}, {"section", "Section", false}, {"gstin", "GSTIN", false}, {"name", "Party", false}, {"no", "Document no", false}, {"date", "Document date", false}, {"fy", "Document FY", false}}, t5Cols...)
		for _, m := range months {
			p, err := get(m, kind)
			if err != nil {
				return nil, err
			}
			fy := fyStartYear(m)
			var docs []pdoc
			switch kind {
			case "g1":
				docs = g1PortalDocs(p)
			case "2a":
				docs = a2Docs(p)
			default:
				docs = b2Docs(p)
			}
			for _, d := range docs {
				if f := fyOfDate(d.Date); f != 0 && f < fy {
					s := d.sum()
					if d.Kind == "CN" {
						s = t5{-s.Txval, -s.I, -s.C, -s.S, -s.Cs}
					}
					out.Rows = append(out.Rows, s.row(map[string]any{"month": fmtMonth(m), "section": d.Sec + map[bool]string{true: "", false: " " + d.Kind}[d.Kind == "INV"], "gstin": d.CTIN, "name": nameOf(d.CTIN, d.Name), "no": d.No, "date": d.Date, "fy": fyLabel(f)}))
				}
			}
		}
		out.Notes = append(out.Notes, "Documents dated in an earlier financial year than the return period they are reported in (Sec 16(4) / 37 time limits apply).")

	case "g1err":
		out.Cols = []repCol{{"month", "Month", false}, {"at", "When", false}, {"step", "Step", false}, {"code", "Error code", false}, {"msg", "Message", false}, {"ref", "Document / section", false}}
		a.st.mu.RLock()
		for _, m := range months {
			f := a.st.FL[c.ID+"|"+m]
			if f == nil {
				continue
			}
			if len(f.G1.ErrReport) > 0 {
				var er any
				json.Unmarshal(f.G1.ErrReport, &er)
				var walk func(sec string, v any)
				walk = func(sec string, v any) {
					switch x := v.(type) {
					case []any:
						for _, e := range x {
							walk(sec, e)
						}
					case map[string]any:
						if x["error_cd"] != nil || x["error_msg"] != nil {
							ref := firstNonEmpty(str(x["inum"]), str(x["nt_num"]), str(x["ctin"]), str(x["pos"]))
							if inv := jarr(x["inv"]); len(inv) > 0 {
								ref = firstNonEmpty(jstr(inv[0], "inum"), ref)
							}
							out.Rows = append(out.Rows, map[string]any{"month": fmtMonth(m), "at": "", "step": "GSTN error report · " + strings.ToUpper(sec), "code": str(x["error_cd"]), "msg": str(x["error_msg"]), "ref": ref})
							return
						}
						for k, e := range x {
							walk(firstNonEmpty(sec, k), e)
						}
					}
				}
				walk("", er)
			}
			for _, l := range f.Log {
				if !l.OK && l.Ret == "GSTR-1" && !strings.Contains(l.Msg, "Still processing") {
					out.Rows = append(out.Rows, map[string]any{"month": fmtMonth(m), "at": time.UnixMilli(l.At).In(istZone()).Format("02-01-2006 15:04"), "step": l.Act + " · " + l.By, "code": "", "msg": l.Msg, "ref": ""})
				}
			}
		}
		a.st.mu.RUnlock()
		out.Notes = append(out.Notes, "From this portal's filing records (error reports returned by GSTN and failed steps). Errors from filings done elsewhere are not included.")

	case "g3vg1tax", "g3vg1":
		if rep == "g3vg1" {
			out.Cols = []repCol{{"month", "Month", false}, {"g1txval", "GSTR-1 taxable", true}, {"g3txval", "GSTR-3B taxable", true}, {"dtxval", "Diff. taxable", true},
				{"g1ex", "GSTR-1 nil / exempt (8)", true}, {"g3ex", "3B nil / exempt (3.1c+e)", true}, {"dex", "Diff. exempt", true},
				{"g1igst", "GSTR-1 IGST", true}, {"g3igst", "3B IGST", true}, {"g1cgst", "GSTR-1 CGST", true}, {"g3cgst", "3B CGST", true}, {"g1sgst", "GSTR-1 SGST", true}, {"g3sgst", "3B SGST", true}, {"g1cess", "GSTR-1 Cess", true}, {"g3cess", "3B Cess", true}, {"dtax", "Diff. tax", true}}
		} else {
			out.Cols = []repCol{{"month", "Month", false}, {"g1tax", "Tax as per GSTR-1", true}, {"g3tax", "Tax as per GSTR-3B", true}, {"dtax", "Difference (3B − 1)", true}, {"status", "Status", false}}
		}
		for _, m := range months {
			p1, err := get(m, "g1")
			if err != nil {
				return nil, err
			}
			p3, err := get(m, "g3")
			if err != nil {
				return nil, err
			}
			var g1 t5
			g1ex := 0.0
			for _, d := range g1PortalDocs(p1) {
				if d.Sec == "NIL / EXEMPT" { // 1.42.1: compared with 3.1(c)+(e), not with taxable
					g1ex += d.sum().Txval * d.sign()
					continue
				}
				g1.add(d.sum(), d.sign())
			}
			g3 := g3Out(p3)
			r := map[string]any{"month": fmtMonth(m), "dtax": r2(g3.tax() - g1.tax())}
			if rep == "g3vg1" {
				r["g1txval"], r["g3txval"], r["dtxval"] = r2(g1.Txval), r2(g3.Txval), r2(g3.Txval-g1.Txval)
				g3ex := g3Exempt(p3)
				r["g1ex"], r["g3ex"], r["dex"] = r2(g1ex), r2(g3ex), r2(g3ex-g1ex)
				r["g1igst"], r["g3igst"], r["g1cgst"], r["g3cgst"], r["g1sgst"], r["g3sgst"], r["g1cess"], r["g3cess"] = r2(g1.I), r2(g3.I), r2(g1.C), r2(g3.C), r2(g1.S), r2(g3.S), r2(g1.Cs), r2(g3.Cs)
			} else {
				r["g1tax"], r["g3tax"] = r2(g1.tax()), r2(g3.tax())
				r["status"] = map[bool]string{true: "Matches", false: map[bool]string{true: "3B higher", false: "3B lower – short paid?"}[g3.tax() > g1.tax()]}[math.Abs(g3.tax()-g1.tax()) < 1]
			}
			out.Rows = append(out.Rows, r)
		}
		out.Notes = append(out.Notes, "GSTR-1 = B2B + B2C + exports + SEZ ± notes (advances / amendments not included). GSTR-3B = tables 3.1(a) + 3.1(b).")

	case "g3v2a", "g3v2b":
		kind := map[string]string{"g3v2a": "2a", "g3v2b": "2b"}[rep]
		lab := strings.ToUpper(kind)
		out.Cols = []repCol{{"month", "Month", false}, {"g3igst", "3B IGST", true}, {"xigst", lab + " IGST", true}, {"g3cgst", "3B CGST", true}, {"xcgst", lab + " CGST", true}, {"g3sgst", "3B SGST", true}, {"xsgst", lab + " SGST", true}, {"g3cess", "3B Cess", true}, {"xcess", lab + " Cess", true}, {"g3tax", "3B ITC", true}, {"xtax", lab + " ITC", true}, {"diff", "Excess claimed (3B − " + lab + ")", true}}
		for _, m := range months {
			p3, err := get(m, "g3")
			if err != nil {
				return nil, err
			}
			px, err := get(m, kind)
			if err != nil {
				return nil, err
			}
			var docs []pdoc
			if kind == "2a" {
				docs = a2Docs(px)
			} else {
				docs = b2Docs(px)
			}
			var x t5
			for _, d := range docs {
				x.add(d.sum(), d.sign())
			}
			g3 := g3ITC(p3)
			out.Rows = append(out.Rows, map[string]any{"month": fmtMonth(m), "g3igst": r2(g3.I), "xigst": r2(x.I), "g3cgst": r2(g3.C), "xcgst": r2(x.C), "g3sgst": r2(g3.S), "xsgst": r2(x.S), "g3cess": r2(g3.Cs), "xcess": r2(x.Cs), "g3tax": r2(g3.tax()), "xtax": r2(x.tax()), "diff": r2(g3.tax() - x.tax())})
		}
		out.Notes = append(out.Notes, "3B ITC = table 4(C) net ITC. A positive difference is ITC claimed above "+lab+" (Rule 36(4) / DRC-01C).")

	case "g3liab", "g3annual":
		out.Cols = []repCol{{"month", "Month", false}, {"part", "Table", false}, {"txval", "Value", true}, {"igst", "IGST", true}, {"cgst", "CGST", true}, {"sgst", "SGST", true}, {"cess", "Cess", true}, {"tax", "Total", true}}
		parts := []struct {
			lab  string
			path []string
		}{{"3.1(a) Outward taxable", []string{"sup_details", "osup_det"}}, {"3.1(b) Zero rated", []string{"sup_details", "osup_zero"}}, {"3.1(c) Nil / exempt", []string{"sup_details", "osup_nil_exmp"}}, {"3.1(d) Reverse charge", []string{"sup_details", "isup_rev"}}, {"3.1(e) Non-GST", []string{"sup_details", "osup_nongst"}}, {"5.1 Interest", []string{"intr_ltfee", "intr_details"}}, {"5.1 Late fee", []string{"intr_ltfee", "ltfee_details"}}}
		annual := map[string]*t5{}
		var aorder []string
		for _, m := range months {
			p3, err := get(m, "g3")
			if err != nil {
				return nil, err
			}
			rows := []struct {
				lab string
				v   t5
			}{}
			for _, pt := range parts {
				rows = append(rows, struct {
					lab string
					v   t5
				}{pt.lab, g3Head(g3Map(p3, pt.path...))})
			}
			if rep == "g3annual" {
				ie := g3Map(p3, "itc_elg")
				var avl, rev t5
				for _, r := range jarr(ie["itc_avl"]) {
					avl.add(g3Head(r), 1)
				}
				for _, r := range jarr(ie["itc_rev"]) {
					rev.add(g3Head(r), 1)
				}
				rows = append(rows, struct {
					lab string
					v   t5
				}{"4(A) ITC available", avl}, struct {
					lab string
					v   t5
				}{"4(B) ITC reversed", rev}, struct {
					lab string
					v   t5
				}{"4(C) Net ITC", g3ITC(p3)})
				for _, r := range rows {
					if annual[r.lab] == nil {
						annual[r.lab] = &t5{}
						aorder = append(aorder, r.lab)
					}
					annual[r.lab].add(r.v, 1)
				}
				continue
			}
			for _, r := range rows {
				if r.v.Txval != 0 || r.v.tax() != 0 {
					out.Rows = append(out.Rows, r.v.row(map[string]any{"month": fmtMonth(m), "part": r.lab}))
				}
			}
		}
		if rep == "g3annual" {
			out.Cols[0].Label = "Period"
			for _, k := range aorder {
				out.Rows = append(out.Rows, annual[k].row(map[string]any{"month": fmtMonth(months[0]) + " – " + fmtMonth(months[len(months)-1]), "part": k}))
			}
			out.Notes = append(out.Notes, "Totals of the GSTR-3B returns of the period (FY "+fyLabel(fyNow)+" when a full year is chosen).")
		}

	case "g3off":
		out.Cols = []repCol{{"month", "Month", false}, {"head", "Tax head", false}, {"liab", "Liability", true}, {"itc", "Paid by ITC", true}, {"cash", "Paid in cash", true}, {"intr", "Interest (cash)", true}, {"fee", "Late fee (cash)", true}}
		for _, m := range months {
			p3, err := get(m, "g3")
			if err != nil {
				return nil, err
			}
			tp := g3Map(p3, "tx_pmt")
			if tp == nil {
				note(m, "no payment details (GSTR-3B not offset / filed)")
				continue
			}
			pi, _ := tp["pditc"].(map[string]any)
			itc := [4]float64{jnum(pi, "i_pdi") + jnum(pi, "c_pdi") + jnum(pi, "s_pdi"), jnum(pi, "i_pdc") + jnum(pi, "c_pdc"), jnum(pi, "i_pds") + jnum(pi, "s_pds"), jnum(pi, "cs_pdcs")}
			var cash, intr, fee, liab [4]float64
			for _, r := range jarr(tp["pdcash"]) {
				for h, k := range []string{"ipd", "cpd", "spd", "cspd"} {
					cash[h] += jnum(r, k)
				}
				for h, k := range []string{"i_intrpd", "c_intrpd", "s_intrpd", "cs_intrpd"} {
					intr[h] += jnum(r, k)
				}
				for h, k := range []string{"i_lfeepd", "c_lfeepd", "s_lfeepd", "cs_lfeepd"} {
					fee[h] += jnum(r, k)
				}
			}
			rows := jarr(tp["tx_py"])
			if len(rows) == 0 {
				rows = jarr(tp["net_tax_pay"])
			}
			for _, r := range rows {
				for h, k := range []string{"igst", "cgst", "sgst", "cess"} {
					if x, ok := r[k].(map[string]any); ok {
						liab[h] += jnum(x, "tx")
					}
				}
			}
			for h, name := range []string{"IGST", "CGST", "SGST", "Cess"} {
				if liab[h]+itc[h]+cash[h]+intr[h]+fee[h] == 0 {
					continue
				}
				out.Rows = append(out.Rows, map[string]any{"month": fmtMonth(m), "head": name, "liab": r2(liab[h]), "itc": r2(itc[h]), "cash": r2(cash[h]), "intr": r2(intr[h]), "fee": r2(fee[h])})
			}
		}

	case "purrate":
		out.Cols = append([]repCol{{"month", "Month", false}, {"rate", "Rate %", true}, {"docs", "Lines", true}}, t5Cols...)
		a.st.mu.RLock()
		for _, m := range months {
			agg, cnt := map[float64]*t5{}, map[float64]int{}
			for _, v := range a.st.Vouchers {
				if v.ClientID != c.ID || v.Type != "PUR" || v.Status == "cancelled" || v.period() != m {
					continue
				}
				for _, l := range v.Lines {
					if agg[l.GSTRate] == nil {
						agg[l.GSTRate] = &t5{}
					}
					agg[l.GSTRate].add(t5{l.Taxable, l.IGST, l.CGST, l.SGST, l.Cess}, 1)
					cnt[l.GSTRate]++
				}
			}
			var rts []float64
			for rt := range agg {
				rts = append(rts, rt)
			}
			sort.Float64s(rts)
			for _, rt := range rts {
				out.Rows = append(out.Rows, agg[rt].row(map[string]any{"month": fmtMonth(m), "rate": rt, "docs": cnt[rt]}))
			}
		}
		a.st.mu.RUnlock()
		out.Notes = append(out.Notes, "From the purchase book of this portal (no GST portal call).")

	case "multi":
		out.Cols = []repCol{{"client", "Client", false}, {"gstin", "GSTIN", false}, {"a2docs", "2A docs", true}, {"a2itc", "2A ITC", true}, {"b2docs", "2B docs", true}, {"b2itc", "2B ITC", true}, {"diff", "2B − 2A", true}, {"status", "Status", false}}
		var list []*Client
		a.st.mu.RLock()
		want := map[string]bool{}
		for _, id := range clientIDs {
			want[id] = true
		}
		for _, cl := range a.st.Clients {
			if len(cl.GSTIN) == 15 && u.canClient(cl.ID) && (len(want) == 0 && cl.ID == c.ID || want[cl.ID]) {
				list = append(list, cl)
			}
		}
		a.st.mu.RUnlock()
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		for _, cl := range list {
			row := map[string]any{"client": cl.Name, "gstin": cl.GSTIN}
			var a2, b2 t5
			n2a, n2b := 0, 0
			status := "OK"
			for _, m := range months {
				pa, _, err := a.portalData(cl, m, "2a", by, refresh, &out.Fetched)
				if err != nil {
					status = trunc(err.Error(), 90)
					break
				}
				for _, d := range a2Docs(pa) {
					a2.add(d.sum(), d.sign())
					n2a++
				}
				pb, _, err := a.portalData(cl, m, "2b", by, refresh, &out.Fetched)
				if err != nil {
					status = trunc(err.Error(), 90)
					break
				}
				for _, d := range b2Docs(pb) {
					b2.add(d.sum(), d.sign())
					n2b++
				}
			}
			row["a2docs"], row["a2itc"], row["b2docs"], row["b2itc"], row["diff"], row["status"] = n2a, r2(a2.tax()), n2b, r2(b2.tax()), r2(b2.tax()-a2.tax()), status
			out.Rows = append(out.Rows, row)
		}
		out.Notes = append(out.Notes, "Clients need a GST portal sign-in (OTP) unless their data was read earlier.")
	}
	// totals of number columns
	if len(out.Rows) > 0 {
		out.Total = map[string]any{}
		for _, col := range out.Cols {
			if !col.Num || col.Key == "rate" {
				continue
			}
			var s float64
			for _, r := range out.Rows {
				switch v := r[col.Key].(type) {
				case float64:
					s += v
				case int:
					s += float64(v)
				}
			}
			out.Total[col.Key] = r2(s)
		}
	}
	return out, nil
}

func istZone() *time.Location {
	if l, err := time.LoadLocation("Asia/Kolkata"); err == nil {
		return l
	}
	return time.FixedZone("IST", 19800)
}

type repIn struct {
	Client, Report, From, To string
	Refresh                  bool
	Clients                  []string
}

func (a *App) repRun(w http.ResponseWriter, u *User, in repIn) *repOut {
	c := a.filingClient(w, u, in.Client, in.To)
	if c == nil {
		return nil
	}
	months := monthsBetween(in.From, in.To)
	if len(months) == 0 {
		fail(w, 400, "Choose the period (from – to, at most 24 months).")
		return nil
	}
	res, err := a.buildReport(c, in.Report, months, u.Name, in.Refresh, in.Clients, u)
	if err != nil {
		gspFail(w, err)
		return nil
	}
	return res
}

// GET /api/gstreports – the list; POST /api/gstreports – run one
func (a *App) gstReportList(w http.ResponseWriter, r *http.Request, u *User) {
	jsonOut(w, 200, map[string]any{"reports": gstReports})
}

func (a *App) gstReportRun(w http.ResponseWriter, r *http.Request, u *User) {
	var in repIn
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	res := a.repRun(w, u, in)
	if res == nil {
		return
	}
	if res.Fetched > 0 {
		a.audit(r, u, "gst.report", in.Client, fmt.Sprintf("%s %s–%s (%d read from the GST portal)", res.Title, in.From, in.To, res.Fetched))
	}
	jsonOut(w, 200, res)
}

// GET /api/gstreports/xlsx?client=&report=&from=&to=&clients=a,b
func (a *App) gstReportXLSX(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	in := repIn{Client: q.Get("client"), Report: q.Get("report"), From: q.Get("from"), To: q.Get("to")}
	if s := q.Get("clients"); s != "" {
		in.Clients = strings.Split(s, ",")
	}
	res := a.repRun(w, u, in)
	if res == nil {
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[in.Client]
	a.st.mu.RUnlock()
	tabs := res.Tabs
	if len(tabs) == 0 {
		tabs = []repTab{{ID: "r", Label: "Report", Cols: res.Cols, Rows: res.Rows, Total: res.Total}}
	}
	sub := c.Name + " · " + c.GSTIN + " · " + fmtMonth(res.Months[0]) + " to " + fmtMonth(res.Months[len(res.Months)-1])
	var sheets []styledSheet
	used := map[string]bool{}
	for _, t := range tabs {
		cols := t.Cols
		if len(cols) == 0 || cols[0].Key != "sr" {
			cols = append([]repCol{{"sr", "Sr.No", true}}, cols...)
		}
		ncol := len(cols)
		title := res.Title
		if len(res.Tabs) > 0 {
			title += " – " + t.Label
		}
		rows := [][]xc{{xcText(title, xsTitle)}, {xcText(sub, xsSubtitle)}, {}}
		var head []xc
		widths := make([]float64, ncol)
		for i, col := range cols {
			head = append(head, xcText(col.Label, xsColHead))
			widths[i] = 15
			switch {
			case col.Key == "sr":
				widths[i] = 7
			case col.Key == "name":
				widths[i] = 34
			case col.Key == "gstin":
				widths[i] = 18
			case !col.Num:
				widths[i] = 16
			}
		}
		rows = append(rows, head)
		for n, rr := range t.Rows {
			var line []xc
			for _, col := range cols {
				v := rr[col.Key]
				if col.Key == "sr" && v == nil {
					v = n + 1
				}
				if col.Num {
					st := xsNum
					if col.Key == "sr" || col.Key == "n" || col.Key == "rate" || col.Key == "docs" || col.Key == "inv" || col.Key == "notes" {
						st = xsTextB
					}
					line = append(line, xc{v, st})
				} else {
					line = append(line, xcText(fmt.Sprint(firstNZv(v)), xsTextB))
				}
			}
			rows = append(rows, line)
		}
		if t.Total != nil {
			var line []xc
			for i, col := range cols {
				if i == 0 {
					line = append(line, xcText("Total", xsTextTot))
					continue
				}
				if v, ok := t.Total[col.Key]; ok {
					line = append(line, xc{v, xsNumTot})
				} else {
					line = append(line, xcText("", xsTextTot))
				}
			}
			rows = append(rows, line)
		}
		rows = append(rows, []xc{})
		for _, n := range res.Notes {
			rows = append(rows, []xc{xcText(n, xsFoot)})
		}
		last := colName(ncol - 1)
		name := trunc(strings.NewReplacer("/", "-", ":", " ").Replace(t.Label), 31)
		for used[name] {
			name = trunc(name, 28) + "_" + fmt.Sprint(len(used))
		}
		used[name] = true
		sheets = append(sheets, styledSheet{Name: name, Widths: widths, Rows: rows, Merges: []string{"A1:" + last + "1", "A2:" + last + "2"}, Landscape: ncol > 7, FitWidth: true})
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	fn := strings.NewReplacer(" ", "_", "/", "-", ".", "", "(", "", ")", "").Replace(res.Title) + "_" + c.GSTIN + "_" + res.Months[0] + "_" + res.Months[len(res.Months)-1] + ".xlsx"
	w.Header().Set("Content-Disposition", `attachment; filename="`+fn+`"`)
	writeStyledXLSX(w, sheets)
}

func firstNZv(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// GET /api/gstreports/cache?client= – months already read (for the page)
func (a *App) gstReportCache(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	if !u.canClient(cid) || u.Role == "client" {
		fail(w, 404, "Not found.")
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := map[string]int64{}
	for k, v := range a.st.PD {
		if strings.HasPrefix(k, cid+"|") {
			out[strings.TrimPrefix(k, cid+"|")] = v.At
		}
	}
	jsonOut(w, 200, out)
}
