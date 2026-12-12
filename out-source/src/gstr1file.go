package main

// GSTR-1 / GSTR-2B files for the GST abstract, and GSTR-1 in the official offline-tool Excel workbook.
//   - GSTR-1 JSON (offline tool / portal download / this app's export) or the GSTR-1 Excel workbook
//     template  ->  output-tax rows of the abstract (instead of the books)
//   - GSTR-2B JSON or the portal's GSTR-2B Excel  ->  ITC of the month
//   - books  ->  GSTR-1 in the official Excel workbook template (b2b, b2cl, b2cs, cdnr, cdnur, exp, hsn, docs)

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed assets/gstr1_offline.xlsx
var g1Template []byte

type g1Import struct {
	File  string   `json:"file"`
	Kind  string   `json:"kind"` // json | excel
	Fp    string   `json:"fp,omitempty"`
	GSTIN string   `json:"gstin,omitempty"`
	At    int64    `json:"at"`
	By    string   `json:"by"`
	Rows  []absRow `json:"rows"`
	Notes []string `json:"notes,omitempty"`
}

type g2bImport struct {
	File   string   `json:"file"`
	Kind   string   `json:"kind"`
	Period string   `json:"period,omitempty"`
	At     int64    `json:"at"`
	By     string   `json:"by"`
	Tax    tax4     `json:"tax"`
	Count  int      `json:"count"`
	Notes  []string `json:"notes,omitempty"`
}

var absKeys = []string{"b2b", "b2c", "zr", "zro", "ex", "dn", "cn", "at", "atadj"}
var absLabels = map[string]string{
	"b2b": "B2B sales (registered buyers)", "b2c": "B2C sales (unregistered / consumers)",
	"zr": "Exports / SEZ with payment of IGST", "zro": "Exports / SEZ under LUT (no tax)",
	"ex": "Nil-rated / exempt sales (0% GST, net of notes)",
	"dn": "Add: Debit notes", "cn": "Less: Credit notes",
	"at": "Add: Advances received (Table 11A)", "atadj": "Less: Advances adjusted (Table 11B)",
}

type g1acc struct {
	rows  map[string]*absRow
	seen  map[string]map[string]bool
	notes []string
}

func newG1acc() *g1acc {
	a := &g1acc{rows: map[string]*absRow{}, seen: map[string]map[string]bool{}}
	for _, k := range absKeys {
		a.rows[k] = &absRow{Key: k, Label: absLabels[k]}
		a.seen[k] = map[string]bool{}
	}
	return a
}

// add one invoice / rate line; doc = document number for counting ("" = count every line)
func (a *g1acc) add(key, doc string, txval float64, t tax4) {
	r := a.rows[key]
	if doc == "" || !a.seen[key][doc] {
		r.Count++
		if doc != "" {
			a.seen[key][doc] = true
		}
	}
	r.Value += txval
	for h := 0; h < 4; h++ {
		r.Tax[h] += t[h]
	}
}

func (a *g1acc) result() []absRow {
	var out []absRow
	for _, k := range absKeys {
		r := *a.rows[k]
		r.Value = r2(r.Value)
		for h := 0; h < 4; h++ {
			r.Tax[h] = r2(r.Tax[h])
		}
		out = append(out, r)
	}
	return out
}

func jnum(m map[string]any, keys ...string) float64 {
	for _, k := range keys {
		switch x := m[k].(type) {
		case float64:
			return x
		case string:
			if f, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(x), ",", ""), 64); err == nil {
				return f
			}
		}
	}
	return 0
}
func jstr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		switch x := m[k].(type) {
		case string:
			if x != "" {
				return x
			}
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64)
		}
	}
	return ""
}
func jarr(v any) []map[string]any {
	var out []map[string]any
	if a, ok := v.([]any); ok {
		for _, e := range a {
			if m, ok := e.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// itmsTax sums GSTR-1 "itms" (each with itm_det, or the fields directly).
func itmsTax(itms []map[string]any, advance bool) (float64, tax4) {
	var tx float64
	var t tax4
	for _, it := range itms {
		d := it
		if x, ok := it["itm_det"].(map[string]any); ok {
			d = x
		}
		if advance {
			tx += jnum(d, "ad_amt")
		} else {
			tx += jnum(d, "txval")
		}
		t[0] += jnum(d, "iamt")
		t[1] += jnum(d, "camt")
		t[2] += jnum(d, "samt")
		t[3] += jnum(d, "csamt")
	}
	return tx, t
}

// g1FromJSON reads a GSTR-1 JSON (any of the common shapes).
func g1FromJSON(b []byte) (*g1Import, error) {
	var root any
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &root); err != nil {
		return nil, fmt.Errorf("not a valid JSON file")
	}
	m, _ := root.(map[string]any)
	if m == nil {
		return nil, fmt.Errorf("not a GSTR-1 JSON")
	}
	if d, ok := m["data"].(map[string]any); ok && m["b2b"] == nil {
		m = d
	}
	acc := newG1acc()
	found := false
	for _, g := range jarr(m["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			tx, t := itmsTax(jarr(inv["itms"]), false)
			key := "b2b"
			switch strings.ToUpper(jstr(inv, "inv_typ")) {
			case "SEWP":
				key = "zr"
			case "SEWOP":
				key = "zro"
			}
			acc.add(key, jstr(g, "ctin")+"|"+jstr(inv, "inum"), tx, t)
			found = true
		}
	}
	for _, g := range jarr(m["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			tx, t := itmsTax(jarr(inv["itms"]), false)
			acc.add("b2c", jstr(inv, "inum"), tx, t)
			found = true
		}
	}
	for _, x := range jarr(m["b2cs"]) {
		acc.add("b2c", "", jnum(x, "txval"), tax4{jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "csamt")})
		found = true
	}
	for _, g := range jarr(m["exp"]) {
		key := map[bool]string{true: "zr", false: "zro"}[strings.ToUpper(jstr(g, "exp_typ")) == "WPAY"]
		for _, inv := range jarr(g["inv"]) {
			tx, t := itmsTax(jarr(inv["itms"]), false)
			acc.add(key, jstr(inv, "inum"), tx, t)
			found = true
		}
	}
	note := func(n map[string]any, ctin string) {
		tx, t := itmsTax(jarr(n["itms"]), false)
		key := map[bool]string{true: "cn", false: "dn"}[strings.ToUpper(jstr(n, "ntty")) == "C"]
		acc.add(key, ctin+"|"+jstr(n, "nt_num"), tx, t)
		found = true
	}
	for _, g := range jarr(m["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			note(n, jstr(g, "ctin"))
		}
	}
	for _, n := range jarr(m["cdnur"]) {
		note(n, "")
	}
	for _, x := range jarr(m["at"]) {
		tx, t := itmsTax(jarr(x["itms"]), true)
		acc.add("at", "", tx, t)
		found = true
	}
	for _, x := range jarr(m["txpd"]) {
		tx, t := itmsTax(jarr(x["itms"]), true)
		acc.add("atadj", "", tx, t)
		found = true
	}
	for _, k := range []string{"b2ba", "b2cla", "b2csa", "cdnra", "cdnura", "expa", "ata", "txpda"} {
		if n := len(jarr(m[k])); n > 0 {
			acc.notes = append(acc.notes, fmt.Sprintf("Amendment table %s has %d entr(ies) – not included (the change in tax depends on the original figures).", strings.ToUpper(k), n))
		}
	}
	if !found && m["hsn"] == nil && m["doc_issue"] == nil {
		return nil, fmt.Errorf("no GSTR-1 tables (b2b, b2cs, cdnr …) found in this JSON")
	}
	return &g1Import{Kind: "json", Fp: jstr(m, "fp", "ret_period"), GSTIN: jstr(m, "gstin"), Rows: acc.result(), Notes: acc.notes}, nil
}

/* ---------------- GSTR-1 Excel workbook (offline tool template) ---------------- */

func xlNum(s string) float64 {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, ",", ""), "%", ""))
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// taxOf: tax on a taxable value at rate%, with the applicable (differential) percentage.
func taxOf(tx, rate, app float64, igst bool) tax4 {
	if app <= 0 {
		app = 100
	} else if app <= 1 { // 0.65 written as a fraction
		app *= 100
	}
	t := tx * rate / 100 * app / 100
	if igst {
		return tax4{r2(t), 0, 0, 0}
	}
	h := r2(t / 2)
	return tax4{0, h, h, 0}
}

// sheetTable: header row (the one with "Taxable Value" / advance columns) and the data rows under it.
func sheetTable(t [][]string) (map[string]int, [][]string) {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	for i := 0; i < len(t) && i < 8; i++ {
		hit := false
		for _, c := range t[i] {
			n := norm(c)
			if n == "taxable value" || strings.HasPrefix(n, "gross advance") {
				hit = true
			}
		}
		if hit {
			col := map[string]int{}
			for j, c := range t[i] {
				if n := norm(c); n != "" {
					if _, ok := col[n]; !ok {
						col[n] = j
					}
				}
			}
			return col, t[i+1:]
		}
	}
	return nil, nil
}

func g1FromExcel(data []byte, state string) (*g1Import, error) {
	names := xlsxSheetNames(data)
	if len(names) == 0 {
		return nil, fmt.Errorf("not a valid Excel file")
	}
	have := map[string]bool{}
	for _, n := range names {
		have[strings.ToLower(n)] = true
	}
	if !have["b2b"] && !have["b2cs"] {
		return nil, fmt.Errorf("this is not the GSTR-1 Excel workbook (sheets b2b, b2cs, cdnr … not found)")
	}
	acc := newG1acc()
	posOf := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) >= 2 {
			return s[:2]
		}
		return s
	}
	read := func(name string, fn func(get func(string) string)) {
		if !have[name] {
			return
		}
		real := name
		for _, n := range names {
			if strings.ToLower(n) == name {
				real = n
			}
		}
		t, err := readXLSXSheet(data, real)
		if err != nil {
			return
		}
		col, rows := sheetTable(t)
		if col == nil {
			return
		}
		for _, r := range rows {
			get := func(h string) string {
				if i, ok := col[h]; ok && i < len(r) {
					return strings.TrimSpace(r[i])
				}
				return ""
			}
			empty := true
			for _, c := range r {
				if strings.TrimSpace(c) != "" {
					empty = false
					break
				}
			}
			if empty {
				continue
			}
			fn(get)
		}
	}
	read("b2b", func(g func(string) string) {
		tx, rt, app := xlNum(g("taxable value")), xlNum(g("rate")), xlNum(g("applicable % of tax rate"))
		if tx == 0 && g("invoice number") == "" {
			return
		}
		typ := strings.ToLower(g("invoice type"))
		key, igst := "b2b", posOf(g("place of supply")) != state
		switch {
		case strings.Contains(typ, "sez") && strings.Contains(typ, "without"):
			key, rt = "zro", 0
		case strings.Contains(typ, "sez"):
			key, igst = "zr", true
		case strings.Contains(typ, "attracting igst"):
			igst = true
		}
		t := taxOf(tx, rt, app, igst)
		t[3] = xlNum(g("cess amount"))
		acc.add(key, g("gstin/uin of recipient")+"|"+g("invoice number"), tx, t)
	})
	read("b2cl", func(g func(string) string) {
		tx := xlNum(g("taxable value"))
		t := taxOf(tx, xlNum(g("rate")), xlNum(g("applicable % of tax rate")), true)
		t[3] = xlNum(g("cess amount"))
		acc.add("b2c", g("invoice number"), tx, t)
	})
	read("b2cs", func(g func(string) string) {
		tx := xlNum(g("taxable value"))
		t := taxOf(tx, xlNum(g("rate")), xlNum(g("applicable % of tax rate")), posOf(g("place of supply")) != state)
		t[3] = xlNum(g("cess amount"))
		acc.add("b2c", "", tx, t)
	})
	read("exp", func(g func(string) string) {
		tx := xlNum(g("taxable value"))
		wp := strings.ToUpper(g("export type")) == "WPAY"
		var t tax4
		if wp {
			t = taxOf(tx, xlNum(g("rate")), 0, true)
		}
		t[3] = xlNum(g("cess amount"))
		acc.add(map[bool]string{true: "zr", false: "zro"}[wp], g("invoice number"), tx, t)
	})
	note := func(g func(string) string, igst bool, nil0 bool, doc string) {
		tx := xlNum(g("taxable value"))
		var t tax4
		if !nil0 {
			t = taxOf(tx, xlNum(g("rate")), xlNum(g("applicable % of tax rate")), igst)
		}
		t[3] = xlNum(g("cess amount"))
		key := map[bool]string{true: "cn", false: "dn"}[strings.ToUpper(strings.TrimSpace(g("note type"))) == "C"]
		acc.add(key, doc, tx, t)
	}
	read("cdnr", func(g func(string) string) {
		st := strings.ToLower(g("note supply type"))
		igst := posOf(g("place of supply")) != state || strings.Contains(st, "sez") || strings.Contains(st, "attracting igst")
		note(g, igst, strings.Contains(st, "without"), g("gstin/uin of recipient")+"|"+g("note number"))
	})
	read("cdnur", func(g func(string) string) {
		ur := strings.ToUpper(g("ur type"))
		note(g, true, ur == "EXPWOP", "U|"+g("note number"))
	})
	read("at", func(g func(string) string) {
		tx := xlNum(g("gross advance received"))
		t := taxOf(tx, xlNum(g("rate")), xlNum(g("applicable % of tax rate")), posOf(g("place of supply")) != state)
		t[3] = xlNum(g("cess amount"))
		acc.add("at", "", tx, t)
	})
	read("atadj", func(g func(string) string) {
		tx := xlNum(g("gross advance adjusted"))
		t := taxOf(tx, xlNum(g("rate")), xlNum(g("applicable % of tax rate")), posOf(g("place of supply")) != state)
		t[3] = xlNum(g("cess amount"))
		acc.add("atadj", "", tx, t)
	})
	for _, k := range []string{"b2ba", "b2cla", "b2csa", "cdnra", "cdnura", "expa", "ata", "atadja"} {
		n := 0
		read(k, func(g func(string) string) { n++ })
		if n > 0 {
			acc.notes = append(acc.notes, fmt.Sprintf("Amendment sheet %s has %d row(s) – not included (the change in tax depends on the original figures).", k, n))
		}
	}
	acc.notes = append(acc.notes, "Tax worked out from rate × taxable value (as the GST offline tool does); place of supply decides IGST or CGST + SGST.")
	return &g1Import{Kind: "excel", Rows: acc.result(), Notes: acc.notes}, nil
}

/* ---------------- GSTR-2B (ITC) ---------------- */

func g2bFromJSON(b []byte) (*g2bImport, error) {
	var root map[string]any
	if err := json.Unmarshal(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")), &root); err != nil {
		return nil, fmt.Errorf("not a valid JSON file")
	}
	m := root
	if d, ok := m["data"].(map[string]any); ok {
		m = d
	}
	dd, _ := m["docdata"].(map[string]any)
	if dd == nil {
		return nil, fmt.Errorf("this JSON is not a GSTR-2B (docdata not found)")
	}
	out := &g2bImport{Kind: "json", Period: jstr(m, "rtnprd")}
	var skipRev, skipNo int
	add := func(x map[string]any, sign float64) {
		out.Tax[0] += sign * jnum(x, "igst")
		out.Tax[1] += sign * jnum(x, "cgst")
		out.Tax[2] += sign * jnum(x, "sgst")
		out.Tax[3] += sign * jnum(x, "cess")
		out.Count++
	}
	ok := func(x map[string]any) bool {
		if strings.EqualFold(jstr(x, "rev"), "Y") {
			skipRev++
			return false
		}
		if strings.EqualFold(jstr(x, "itcavl"), "N") || strings.EqualFold(jstr(x, "itcelg"), "N") {
			skipNo++
			return false
		}
		return true
	}
	for _, g := range jarr(dd["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			if ok(inv) {
				add(inv, 1)
			}
		}
	}
	for _, g := range jarr(dd["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			if ok(n) {
				add(n, map[bool]float64{true: -1, false: 1}[strings.EqualFold(jstr(n, "typ"), "C")])
			}
		}
	}
	for _, k := range []string{"impg", "impgsez"} {
		for _, x := range jarr(dd[k]) {
			add(x, 1)
		}
	}
	for _, g := range jarr(dd["isd"]) {
		docs := jarr(g["doclist"])
		if len(docs) == 0 {
			docs = []map[string]any{g}
		}
		for _, x := range docs {
			if ok(x) {
				add(x, map[bool]float64{true: -1, false: 1}[strings.EqualFold(jstr(x, "doctyp"), "C")])
			}
		}
	}
	if skipRev > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d reverse-charge document(s) left out – their ITC is claimed after paying the tax in cash.", skipRev))
	}
	if skipNo > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d document(s) marked ITC not available left out.", skipNo))
	}
	for _, k := range []string{"b2ba", "cdnra", "isda"} {
		if n := len(jarr(dd[k])); n > 0 {
			out.Notes = append(out.Notes, fmt.Sprintf("Amendment table %s (%d) not included – check it on the portal.", strings.ToUpper(k), n))
		}
	}
	for h := 0; h < 4; h++ {
		out.Tax[h] = r2(math.Max(out.Tax[h], 0))
	}
	return out, nil
}

func g2bFromExcel(data []byte) (*g2bImport, error) {
	names := xlsxSheetNames(data)
	out := &g2bImport{Kind: "excel"}
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	found := false
	var skip int
	for _, n := range names {
		ln := norm(n)
		sign := 1.0
		switch {
		case ln == "b2b", ln == "impg", ln == "impgsez", ln == "isd":
		case ln == "b2b-cdnr":
		default:
			continue
		}
		t, err := readXLSXSheet(data, n)
		if err != nil {
			continue
		}
		hdr := -1
		col := map[string]int{}
		for i := 0; i < len(t) && i < 12; i++ {
			for j, c := range t[i] {
				h := norm(c)
				switch {
				case strings.HasPrefix(h, "integrated tax"):
					col["i"], hdr = j, i
				case strings.HasPrefix(h, "central tax"):
					col["c"] = j
				case strings.HasPrefix(h, "state/ut tax"), strings.HasPrefix(h, "state tax"):
					col["s"] = j
				case strings.HasPrefix(h, "cess"):
					col["x"] = j
				case strings.Contains(h, "itc availability"), strings.Contains(h, "eligibility of itc"):
					col["av"] = j
				case strings.Contains(h, "reverse charge"), strings.Contains(h, "supply attract reverse"):
					col["rc"] = j
				case h == "note type" || strings.Contains(h, "document type") || strings.Contains(h, "isd document type"):
					col["nt"] = j
				}
			}
		}
		if hdr < 0 {
			continue
		}
		found = true
		for _, r := range t[hdr+1:] {
			g := func(k string) string {
				if i, ok := col[k]; ok && i < len(r) {
					return strings.TrimSpace(r[i])
				}
				return ""
			}
			if len(r) == 0 || strings.TrimSpace(r[0]) == "" || (g("i") == "" && g("c") == "" && g("s") == "") {
				continue
			}
			if _, err := strconv.ParseFloat(strings.ReplaceAll(firstNonEmpty(g("i"), g("c"), "0"), ",", ""), 64); err != nil {
				continue // a second heading row
			}
			if strings.EqualFold(g("av"), "No") || strings.EqualFold(g("rc"), "Yes") {
				skip++
				continue
			}
			s := sign
			if strings.Contains(strings.ToLower(g("nt")), "credit") {
				s = -1
			}
			out.Tax[0] += s * xlNum(g("i"))
			out.Tax[1] += s * xlNum(g("c"))
			out.Tax[2] += s * xlNum(g("s"))
			out.Tax[3] += s * xlNum(g("x"))
			out.Count++
		}
	}
	if !found {
		return nil, fmt.Errorf("this Excel is not a GSTR-2B download (sheets B2B / B2B-CDNR with tax columns not found)")
	}
	if skip > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d row(s) with ITC not available or under reverse charge left out.", skip))
	}
	for h := 0; h < 4; h++ {
		out.Tax[h] = r2(math.Max(out.Tax[h], 0))
	}
	return out, nil
}

/* ---------------- books -> GSTR-1 Excel workbook (official template) ---------------- */

var monShort = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}

// g1DateSerial: GSTR-1 JSON dates are dd-mm-yyyy; the workbook wants Excel dates.
func g1DateSerial(s string) any {
	t, err := time.Parse("02-01-2006", s)
	if err != nil {
		return s
	}
	return t.Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)).Hours() / 24
}

func posName(code string) string {
	if p, ok := kdkPOS[code]; ok {
		return strings.TrimSpace(p)
	}
	return code
}

// g1Sheets converts the GSTR-1 JSON (as built by gstr1()) to rows of the workbook sheets (from column A).
func g1Sheets(out map[string]any, partyName map[string]string) map[string][][]any {
	b, _ := json.Marshal(out)
	var m map[string]any
	json.Unmarshal(b, &m)
	S := map[string][][]any{}
	invType := map[string]string{"R": "Regular", "SEWP": "SEZ supplies with payment", "SEWOP": "SEZ supplies without payment", "DE": "Deemed Exp"}
	rateRows := func(itms []map[string]any) [][3]float64 { // rate, taxable, cess
		var r [][3]float64
		for _, it := range itms {
			d := it
			if x, ok := it["itm_det"].(map[string]any); ok {
				d = x
			}
			r = append(r, [3]float64{jnum(d, "rt"), jnum(d, "txval"), jnum(d, "csamt")})
		}
		return r
	}
	for _, g := range jarr(m["b2b"]) {
		ct := jstr(g, "ctin")
		for _, inv := range jarr(g["inv"]) {
			for _, x := range rateRows(jarr(inv["itms"])) {
				S["b2b"] = append(S["b2b"], []any{ct, partyName[ct], jstr(inv, "inum"), g1DateSerial(jstr(inv, "idt")), jnum(inv, "val"),
					posName(jstr(inv, "pos")), firstNonEmpty(jstr(inv, "rchrg"), "N"), nil, invType[jstr(inv, "inv_typ")], nil, x[0], x[1], x[2]})
			}
		}
	}
	for _, g := range jarr(m["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			for _, x := range rateRows(jarr(inv["itms"])) {
				S["b2cl"] = append(S["b2cl"], []any{jstr(inv, "inum"), g1DateSerial(jstr(inv, "idt")), jnum(inv, "val"), posName(jstr(g, "pos")), nil, x[0], x[1], x[2], nil})
			}
		}
	}
	for _, x := range jarr(m["b2cs"]) {
		S["b2cs"] = append(S["b2cs"], []any{"OE", posName(jstr(x, "pos")), nil, jnum(x, "rt"), jnum(x, "txval"), jnum(x, "csamt"), nil})
	}
	for _, g := range jarr(m["cdnr"]) {
		ct := jstr(g, "ctin")
		for _, n := range jarr(g["nt"]) {
			st := map[string]string{"R": "Regular B2B", "SEWP": "SEZ supplies with payment", "SEWOP": "SEZ supplies without payment", "DE": "Deemed Exp"}[jstr(n, "inv_typ")]
			for _, x := range rateRows(jarr(n["itms"])) {
				S["cdnr"] = append(S["cdnr"], []any{ct, partyName[ct], jstr(n, "nt_num"), g1DateSerial(jstr(n, "nt_dt")), jstr(n, "ntty"), posName(jstr(n, "pos")),
					firstNonEmpty(jstr(n, "rchrg"), "N"), firstNonEmpty(st, "Regular B2B"), jnum(n, "val"), nil, x[0], x[1], x[2]})
			}
		}
	}
	for _, n := range jarr(m["cdnur"]) {
		for _, x := range rateRows(jarr(n["itms"])) {
			S["cdnur"] = append(S["cdnur"], []any{jstr(n, "typ"), jstr(n, "nt_num"), g1DateSerial(jstr(n, "nt_dt")), jstr(n, "ntty"), posName(jstr(n, "pos")), jnum(n, "val"), nil, x[0], x[1], x[2]})
		}
	}
	for _, g := range jarr(m["exp"]) {
		for _, inv := range jarr(g["inv"]) {
			for _, x := range rateRows(jarr(inv["itms"])) {
				S["exp"] = append(S["exp"], []any{jstr(g, "exp_typ"), jstr(inv, "inum"), g1DateSerial(jstr(inv, "idt")), jnum(inv, "val"), nil, nil, nil, x[0], x[1], x[2]})
			}
		}
	}
	if h, ok := m["hsn"].(map[string]any); ok {
		for sheet, key := range map[string]string{"hsn (b2b)": "hsn_b2b", "hsn (b2c)": "hsn_b2c"} {
			for _, x := range jarr(h[key]) {
				S[sheet] = append(S[sheet], []any{jstr(x, "hsn_sc"), jstr(x, "desc"), kdkUQCOf(jstr(x, "uqc")), jnum(x, "qty"),
					r2(jnum(x, "txval") + jnum(x, "iamt") + jnum(x, "camt") + jnum(x, "samt") + jnum(x, "csamt")), jnum(x, "txval"), jnum(x, "rt"),
					jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "csamt")})
			}
		}
	}
	if d, ok := m["doc_issue"].(map[string]any); ok {
		for _, det := range jarr(d["doc_det"]) {
			for _, x := range jarr(det["docs"]) {
				S["docs"] = append(S["docs"], []any{jstr(det, "doc_typ"), jstr(x, "from"), jstr(x, "to"), jnum(x, "totnum"), jnum(x, "cancel")})
			}
		}
	}
	return S
}

var reTplCell = regexp.MustCompile(`<c r="([A-Z]+)(\d+)" s="(\d+)"`)

// fillTplSheet writes rows from row 5 (headings are in row 4), keeping the template's own
// formatting, data-validation lists and the summary formulas in row 2.
func fillTplSheet(s string, rows [][]any) string {
	if len(rows) == 0 {
		return s
	}
	style := map[string]string{}
	if i := strings.Index(s, `<row r="6"`); i >= 0 {
		j := strings.Index(s[i:], "</row>") + i
		for _, m := range reTplCell.FindAllStringSubmatch(s[i:j], -1) {
			style[m[1]] = m[3]
		}
	}
	sd := strings.Index(s, "<sheetData>")
	ed := strings.Index(s, "</sheetData>")
	if sd < 0 || ed < 0 {
		return s
	}
	body := s[sd+len("<sheetData>") : ed]
	reRow := regexp.MustCompile(`<row r="(\d+)"[^>]*?(?:/>|>[\s\S]*?</row>)`)
	var head, tail strings.Builder
	last := len(rows) + 4
	for _, m := range reRow.FindAllStringSubmatchIndex(body, -1) {
		rn, _ := strconv.Atoi(body[m[2]:m[3]])
		switch {
		case rn < 5:
			head.WriteString(body[m[0]:m[1]])
		case rn > last:
			tail.WriteString(body[m[0]:m[1]])
		}
	}
	var sb strings.Builder
	for n, r := range rows {
		rn := n + 5
		sb.WriteString(fmt.Sprintf(`<row r="%d">`, rn))
		for ci, v := range r {
			col := colName(ci)
			attr := ""
			if st := style[col]; st != "" {
				attr = ` s="` + st + `"`
			}
			ref := fmt.Sprintf("%s%d", col, rn)
			switch x := v.(type) {
			case nil:
				if attr != "" {
					sb.WriteString(`<c r="` + ref + `"` + attr + `/>`)
				}
			case float64:
				sb.WriteString(`<c r="` + ref + `"` + attr + `><v>` + strconv.FormatFloat(r2(x), 'f', -1, 64) + `</v></c>`)
			case string:
				if x == "" {
					if attr != "" {
						sb.WriteString(`<c r="` + ref + `"` + attr + `/>`)
					}
					continue
				}
				sb.WriteString(`<c r="` + ref + `"` + attr + ` t="inlineStr"><is><t xml:space="preserve">` + xmlEsc(x) + `</t></is></c>`)
			}
		}
		sb.WriteString("</row>")
	}
	return s[:sd] + "<sheetData>" + head.String() + sb.String() + tail.String() + s[ed:]
}

// buildG1Workbook fills the official GSTR-1 Excel workbook template.
func buildG1Workbook(sheets map[string][][]any) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(g1Template), int64(len(g1Template)))
	if err != nil {
		return nil, err
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		files[f.Name] = f
	}
	readF := func(name string) []byte {
		f := files[name]
		if f == nil {
			return nil
		}
		rc, err := f.Open()
		if err != nil {
			return nil
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return b
	}
	var wb struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
			RID  string `xml:"http://schemas.openxmlformats.org/officeDocument/2006/relationships id,attr"`
		} `xml:"sheets>sheet"`
	}
	var rels struct {
		Rel []struct {
			ID     string `xml:"Id,attr"`
			Target string `xml:"Target,attr"`
		} `xml:"Relationship"`
	}
	xml.Unmarshal(readF("xl/workbook.xml"), &wb)
	xml.Unmarshal(readF("xl/_rels/workbook.xml.rels"), &rels)
	target := map[string]string{}
	for _, r := range rels.Rel {
		target[r.ID] = "xl/" + strings.TrimPrefix(r.Target, "/xl/")
	}
	byFile := map[string][][]any{}
	for _, s := range wb.Sheets {
		if rows, ok := sheets[strings.ToLower(s.Name)]; ok {
			byFile[target[s.RID]] = rows
		}
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	sort.SliceStable(names, func(i, j int) bool { return names[i] == "[Content_Types].xml" })
	for _, name := range names {
		if name == "xl/calcChain.xml" {
			continue // rebuilt by Excel
		}
		b := readF(name)
		switch {
		case byFile[name] != nil:
			b = []byte(fillTplSheet(string(b), byFile[name]))
		case name == "xl/workbook.xml":
			s := string(b)
			if strings.Contains(s, "<calcPr") {
				s = regexp.MustCompile(`<calcPr([^>]*?)/>`).ReplaceAllString(s, `<calcPr$1 fullCalcOnLoad="1"/>`)
			} else {
				s = strings.Replace(s, "</workbook>", `<calcPr fullCalcOnLoad="1"/></workbook>`, 1)
			}
			b = []byte(s)
		case name == "[Content_Types].xml":
			b = []byte(strings.Replace(string(b), `<Override PartName="/xl/calcChain.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.calcChain+xml"/>`, "", 1))
		case name == "xl/_rels/workbook.xml.rels":
			b = regexp.MustCompile(`<Relationship [^>]*calcChain\.xml"/>`).ReplaceAll(b, nil)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
		if err != nil {
			return nil, err
		}
		w.Write(b)
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
