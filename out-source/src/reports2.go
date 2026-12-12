package main

// Section-wise party reports (1.8.1): GSTR-2B / GSTR-2A supplier wise and GSTR-1 customer wise,
// laid out like the portal utilities – a summary tab and a "… Report" (document detail) tab per
// section (B2B, CDN, B2BA, CDNA, ISD, ISDA, IMPG …). The Excel has one sheet per tab with every
// detail (period, filing status / date, document type, original no / date, POS, RCM, ITC availability,
// rates, values).

import (
	"fmt"
	"sort"
	"strings"
)

type repTab struct {
	ID    string           `json:"id"`
	Label string           `json:"label"`
	Cols  []repCol         `json:"cols"`
	Rows  []map[string]any `json:"rows"`
	Total map[string]any   `json:"total,omitempty"`
}

type rdoc struct {
	Sec, CTIN, Name, Status, FiledOn, Period string
	Type, No, Date, ONo, ODate, POS          string
	RCM, ITC, Reason, IRN                    string
	Val                                      float64
	Rates                                    map[float64]t5
}

func (d *rdoc) addRate(rt float64, v t5) {
	if d.Rates == nil {
		d.Rates = map[float64]t5{}
	}
	x := d.Rates[rt]
	x.add(v, 1)
	d.Rates[rt] = x
}

func (d rdoc) sum() t5 {
	var x t5
	for _, v := range d.Rates {
		x.add(v, 1)
	}
	return x
}

func (d rdoc) rateText() string {
	var rts []float64
	for rt := range d.Rates {
		rts = append(rts, rt)
	}
	sort.Float64s(rts)
	var s []string
	for _, rt := range rts {
		s = append(s, strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", rt), "0"), ".")+"%")
	}
	return strings.Join(s, ", ")
}

var ynMap = map[string]string{"Y": "Yes", "N": "No"}

// ---- GSTR-2B (docdata)
var b2Secs = []struct{ Key, Label string }{{"b2b", "B2B"}, {"cdnr", "CDN"}, {"b2ba", "B2BA"}, {"cdnra", "CDNA"}, {"isd", "ISD"}, {"isda", "ISDA"}, {"impg", "IMPG"}, {"impgsez", "IMPGSEZ"}}

func parse2B(p map[string]any) map[string][]rdoc {
	out := map[string][]rdoc{}
	dd, _ := p["docdata"].(map[string]any)
	items := func(d *rdoc, its []map[string]any, whole map[string]any) {
		if len(its) == 0 {
			its = []map[string]any{whole}
		}
		for _, it := range its {
			rt, v := b2T5(it)
			d.addRate(rt, v)
		}
	}
	for _, sec := range []string{"b2b", "b2ba"} {
		for _, g := range jarr(dd[sec]) {
			for _, inv := range jarr(g["inv"]) {
				d := rdoc{Sec: sec, CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), FiledOn: jstr(g, "supfildt"), Period: jstr(g, "supprd"),
					Type: map[string]string{"R": "Regular", "SEZWP": "SEZ with payment", "SEZWOP": "SEZ without payment", "DE": "Deemed export", "CBW": "Bill of supply (CBW)"}[jstr(inv, "typ")],
					No:   jstr(inv, "inum"), Date: jstr(inv, "dt"), ONo: jstr(inv, "oinum"), ODate: jstr(inv, "oidt"), POS: jstr(inv, "pos"),
					RCM: ynMap[jstr(inv, "rev")], ITC: ynMap[jstr(inv, "itcavl")], Reason: jstr(inv, "rsn"), IRN: jstr(inv, "irn"), Val: jnum(inv, "val")}
				if d.Type == "" {
					d.Type = jstr(inv, "typ")
				}
				items(&d, jarr(inv["items"]), inv)
				out[sec] = append(out[sec], d)
			}
		}
	}
	for _, sec := range []string{"cdnr", "cdnra"} {
		for _, g := range jarr(dd[sec]) {
			for _, n := range jarr(g["nt"]) {
				d := rdoc{Sec: sec, CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), FiledOn: jstr(g, "supfildt"), Period: jstr(g, "supprd"),
					Type: map[string]string{"C": "Credit note", "D": "Debit note"}[jstr(n, "typ")], No: firstNonEmpty(jstr(n, "ntnum"), jstr(n, "nt_num")), Date: jstr(n, "dt"),
					ONo: firstNonEmpty(jstr(n, "ontnum"), jstr(n, "onum")), ODate: jstr(n, "ontdt"), POS: jstr(n, "pos"), RCM: ynMap[jstr(n, "rev")], ITC: ynMap[jstr(n, "itcavl")], Reason: jstr(n, "rsn"), Val: jnum(n, "val")}
				items(&d, jarr(n["items"]), n)
				out[sec] = append(out[sec], d)
			}
		}
	}
	for _, sec := range []string{"isd", "isda"} {
		for _, g := range jarr(dd[sec]) {
			for _, x := range append(jarr(g["doclist"]), jarr(g["docs"])...) {
				d := rdoc{Sec: sec, CTIN: jstr(g, "ctin"), Name: jstr(g, "trdnm"), FiledOn: jstr(g, "supfildt"), Period: jstr(g, "supprd"),
					Type: map[string]string{"ISDI": "ISD invoice", "ISDC": "ISD credit note"}[jstr(x, "doctyp")], No: jstr(x, "docnum"), Date: jstr(x, "docdt"),
					ONo: jstr(x, "oinvnum", "odocnum"), ODate: jstr(x, "oinvdt", "odocdt"), ITC: ynMap[jstr(x, "itcelg")]}
				d.addRate(0, t5{0, jnum(x, "igst"), jnum(x, "cgst"), jnum(x, "sgst"), jnum(x, "cess")})
				out[sec] = append(out[sec], d)
			}
		}
	}
	for _, sec := range []string{"impg", "impgsez"} {
		for _, x := range jarr(dd[sec]) {
			ctin := jstr(x, "ctin")
			for _, b := range append([]map[string]any{x}, jarr(x["boe"])...) {
				if jstr(b, "boenum") == "" {
					continue
				}
				d := rdoc{Sec: sec, CTIN: ctin, Name: jstr(x, "trdnm"), Type: "Bill of entry", No: jstr(b, "boenum"), Date: jstr(b, "boedt"), POS: jstr(b, "portcode"), Period: jstr(b, "refdt")}
				d.addRate(0, t5{jnum(b, "txval"), jnum(b, "igst"), 0, 0, jnum(b, "cess")})
				out[sec] = append(out[sec], d)
			}
		}
	}
	return out
}

// ---- GSTR-2A
var a2Secs = []struct{ Key, Label string }{{"b2b", "B2B"}, {"cdn", "CDN"}, {"b2ba", "B2BA"}, {"cdna", "CDNA"}, {"isd", "ISD"}}

func parse2A(p map[string]any) map[string][]rdoc {
	out := map[string][]rdoc{}
	st := func(g map[string]any) string {
		s := map[string]string{"Y": "Filed", "N": "Not filed"}[strings.ToUpper(jstr(g, "cfs"))]
		if s == "" {
			s = jstr(g, "cfs")
		}
		if strings.ToUpper(jstr(g, "cfs3b")) == "Y" {
			s += " · 3B filed"
		}
		return s
	}
	for _, sec := range []string{"b2b", "b2ba"} {
		for _, g := range jarr(p[sec]) {
			for _, inv := range jarr(g["inv"]) {
				d := rdoc{Sec: sec, CTIN: jstr(g, "ctin"), Status: st(g), FiledOn: jstr(g, "fldtr1"), Period: jstr(g, "flprdr1"),
					Type: map[string]string{"R": "Regular", "SEWP": "SEZ with payment", "SEWOP": "SEZ without payment", "DE": "Deemed export", "CBW": "Bill of supply (CBW)"}[jstr(inv, "inv_typ")],
					No:   jstr(inv, "inum"), Date: jstr(inv, "idt"), ONo: jstr(inv, "oinum"), ODate: jstr(inv, "oidt"), POS: jstr(inv, "pos"), RCM: ynMap[jstr(inv, "rchrg")], IRN: jstr(inv, "irn"), Val: jnum(inv, "val")}
				for _, it := range jarr(inv["itms"]) {
					rt, v := itmT5(it)
					d.addRate(rt, v)
				}
				out[sec] = append(out[sec], d)
			}
		}
	}
	for _, sec := range []string{"cdn", "cdna"} {
		for _, g := range jarr(p[sec]) {
			for _, n := range jarr(g["nt"]) {
				d := rdoc{Sec: sec, CTIN: jstr(g, "ctin"), Status: st(g), FiledOn: jstr(g, "fldtr1"), Period: jstr(g, "flprdr1"),
					Type: map[string]string{"C": "Credit note", "D": "Debit note"}[strings.ToUpper(jstr(n, "ntty"))], No: jstr(n, "nt_num"), Date: jstr(n, "nt_dt"),
					ONo: jstr(n, "ont_num", "inum"), ODate: jstr(n, "ont_dt", "idt"), POS: jstr(n, "pos"), RCM: ynMap[jstr(n, "rchrg")], Val: jnum(n, "val")}
				for _, it := range jarr(n["itms"]) {
					rt, v := itmT5(it)
					d.addRate(rt, v)
				}
				out[sec] = append(out[sec], d)
			}
		}
	}
	for _, g := range jarr(p["isd"]) {
		for _, x := range jarr(g["doclist"]) {
			d := rdoc{Sec: "isd", CTIN: jstr(g, "ctin"), Status: st(g), Type: map[string]string{"ISDI": "ISD invoice", "ISDC": "ISD credit note"}[jstr(x, "isd_docty")],
				No: jstr(x, "docnum"), Date: jstr(x, "docdt"), ITC: ynMap[jstr(x, "itc_elg")]}
			d.addRate(0, t5{0, jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "cess")})
			out["isd"] = append(out["isd"], d)
		}
	}
	return out
}

// ---- GSTR-1 (as on the portal)
var g1Secs = []struct{ Key, Label string }{{"b2b", "B2B"}, {"cdnr", "CDNR"}, {"b2cl", "B2CL"}, {"exp", "EXP"}, {"cdnur", "CDNUR"}, {"b2cs", "B2CS"}}

func parseG1(p map[string]any) map[string][]rdoc {
	out := map[string][]rdoc{}
	itms := func(d *rdoc, its []map[string]any) {
		for _, it := range its {
			rt, v := itmT5(it)
			d.addRate(rt, v)
		}
	}
	for _, g := range jarr(p["b2b"]) {
		for _, inv := range jarr(g["inv"]) {
			d := rdoc{Sec: "b2b", CTIN: jstr(g, "ctin"), Status: map[string]string{"Y": "Filed", "N": "Saved"}[jstr(g, "cfs")],
				Type: map[string]string{"R": "Regular", "SEWP": "SEZ with payment", "SEWOP": "SEZ without payment", "DE": "Deemed export", "CBW": "Bill of supply (CBW)"}[jstr(inv, "inv_typ")],
				No:   jstr(inv, "inum"), Date: jstr(inv, "idt"), POS: jstr(inv, "pos"), RCM: ynMap[jstr(inv, "rchrg")], IRN: jstr(inv, "irn"), Val: jnum(inv, "val")}
			itms(&d, jarr(inv["itms"]))
			out["b2b"] = append(out["b2b"], d)
		}
	}
	for _, g := range jarr(p["cdnr"]) {
		for _, n := range jarr(g["nt"]) {
			d := rdoc{Sec: "cdnr", CTIN: jstr(g, "ctin"), Type: map[string]string{"C": "Credit note", "D": "Debit note"}[strings.ToUpper(jstr(n, "ntty"))], No: jstr(n, "nt_num"), Date: jstr(n, "nt_dt"),
				POS: jstr(n, "pos"), RCM: ynMap[jstr(n, "rchrg")], Val: jnum(n, "val")}
			itms(&d, jarr(n["itms"]))
			out["cdnr"] = append(out["cdnr"], d)
		}
	}
	for _, g := range jarr(p["b2cl"]) {
		for _, inv := range jarr(g["inv"]) {
			d := rdoc{Sec: "b2cl", Type: "B2C large", No: jstr(inv, "inum"), Date: jstr(inv, "idt"), POS: jstr(g, "pos"), Val: jnum(inv, "val")}
			itms(&d, jarr(inv["itms"]))
			out["b2cl"] = append(out["b2cl"], d)
		}
	}
	for _, g := range jarr(p["exp"]) {
		for _, inv := range jarr(g["inv"]) {
			d := rdoc{Sec: "exp", Type: strings.ToUpper(jstr(g, "exp_typ")), No: jstr(inv, "inum"), Date: jstr(inv, "idt"), POS: jstr(inv, "sbpcode"), ONo: jstr(inv, "sbnum"), ODate: jstr(inv, "sbdt"), Val: jnum(inv, "val")}
			itms(&d, jarr(inv["itms"]))
			out["exp"] = append(out["exp"], d)
		}
	}
	for _, n := range jarr(p["cdnur"]) {
		d := rdoc{Sec: "cdnur", Type: map[string]string{"C": "Credit note", "D": "Debit note"}[strings.ToUpper(jstr(n, "ntty"))] + optS(jstr(n, "typ"), " · "), No: jstr(n, "nt_num"), Date: jstr(n, "nt_dt"), POS: jstr(n, "pos"), Val: jnum(n, "val")}
		itms(&d, jarr(n["itms"]))
		out["cdnur"] = append(out["cdnur"], d)
	}
	for _, x := range jarr(p["b2cs"]) {
		d := rdoc{Sec: "b2cs", Type: jstr(x, "sply_ty") + optS(jstr(x, "typ"), " · "), POS: jstr(x, "pos")}
		d.addRate(jnum(x, "rt"), t5{jnum(x, "txval"), jnum(x, "iamt"), jnum(x, "camt"), jnum(x, "samt"), jnum(x, "csamt")})
		out["b2cs"] = append(out["b2cs"], d)
	}
	return out
}

func tabTotal(cols []repCol, rows []map[string]any) map[string]any {
	if len(rows) == 0 {
		return nil
	}
	t := map[string]any{}
	for _, c := range cols {
		if !c.Num || c.Key == "rate" || c.Key == "sr" {
			continue
		}
		var s float64
		for _, r := range rows {
			switch v := r[c.Key].(type) {
			case float64:
				s += v
			case int:
				s += float64(v)
			}
		}
		t[c.Key] = r2(s)
	}
	return t
}

// partyTabs: summary + document tabs per section. who = Supplier | Customer.
func partyTabs(secs []struct{ Key, Label string }, docs map[string][]rdoc, who string, names map[string]string, periodLab string) []repTab {
	var tabs []repTab
	money := []repCol{{"txval", "Total Taxable Value", true}, {"igst", "IGST Value", true}, {"cgst", "CGST Value", true}, {"sgst", "SGST Value", true}, {"cess", "Cess Value", true}, {"tax", "Total Tax", true}, {"val", "Total Invoice Value", true}}
	nm := func(d rdoc) string { return firstNonEmpty(d.Name, names[strings.ToUpper(d.CTIN)]) }
	for _, s := range secs {
		list := docs[s.Key]
		if len(list) == 0 && s.Key != "b2b" {
			continue
		}
		noun := "Invoices"
		if strings.Contains(s.Label, "CD") {
			noun = "Notes"
		} else if strings.HasPrefix(s.Label, "ISD") || strings.HasPrefix(s.Label, "IMPG") || s.Key == "b2cs" {
			noun = "Documents"
		}
		amend := strings.HasSuffix(s.Label, "A") && s.Label != "ISDA" || s.Label == "ISDA" || s.Key == "exp"
		// summary by party (B2CL / EXP / B2CS / CDNUR: by place of supply / type)
		byParty := s.Key == "b2b" || s.Key == "b2ba" || strings.HasPrefix(s.Key, "cdnr") || s.Key == "cdn" || s.Key == "cdna" || strings.HasPrefix(s.Key, "isd") || strings.HasPrefix(s.Key, "impg")
		type acc struct {
			gstin, name, status string
			n                   int
			v                   t5
			val                 float64
		}
		agg := map[string]*acc{}
		var keys []string
		for _, d := range list {
			k := d.CTIN
			if !byParty {
				k = "POS " + d.POS + optS(d.Type, " · ")
			}
			a := agg[k]
			if a == nil {
				a = &acc{gstin: d.CTIN, name: nm(d), status: firstNonEmpty(d.Status, map[bool]string{true: "Filed", false: ""}[d.FiledOn != ""])}
				if !byParty {
					a.gstin, a.name = "", k
				}
				agg[k] = a
				keys = append(keys, k)
			}
			a.n++
			a.v.add(d.sum(), 1)
			a.val += d.Val
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		cols := []repCol{{"sr", "Sr.No", true}, {"gstin", who + " GSTIN", false}, {"name", who + " Name", false}, {"status", "Return Status", false}, {"n", "No. of " + noun, true}}
		if !byParty {
			cols = []repCol{{"sr", "Sr.No", true}, {"name", "Place of supply / type", false}, {"n", "No. of " + noun, true}}
		}
		cols = append(cols, money...)
		var rows []map[string]any
		for i, k := range keys {
			a := agg[k]
			rows = append(rows, a.v.row(map[string]any{"sr": i + 1, "gstin": a.gstin, "name": a.name, "status": a.status, "n": a.n, "val": r2(a.val)}))
		}
		tabs = append(tabs, repTab{ID: s.Key, Label: s.Label, Cols: cols, Rows: rows, Total: tabTotal(cols, rows)})
		// document detail
		dc := []repCol{{"sr", "Sr.No", true}}
		if byParty {
			dc = append(dc, repCol{"gstin", who + " GSTIN", false}, repCol{"name", who + " Name", false}, repCol{"status", "Return Status", false}, repCol{"filed", "Filing date", false})
		}
		dc = append(dc, repCol{"period", periodLab, false}, repCol{"type", "Type", false}, repCol{"no", "Document No", false}, repCol{"date", "Document Date", false})
		if amend {
			lab := map[bool][2]string{true: {"Shipping bill / port", "Shipping bill date"}, false: {"Original No", "Original Date"}}[s.Key == "exp"]
			dc = append(dc, repCol{"ono", lab[0], false}, repCol{"odate", lab[1], false})
		}
		dc = append(dc, repCol{"pos", "Place of Supply", false}, repCol{"rcm", "Reverse Charge", false}, repCol{"itc", "ITC Available", false}, repCol{"rates", "Rate(s)", false})
		dc = append(dc, money...)
		dc = append(dc, repCol{"reason", "Reason / remarks", false})
		var drows []map[string]any
		sorted := append([]rdoc(nil), list...)
		sort.SliceStable(sorted, func(i, j int) bool {
			if sorted[i].CTIN != sorted[j].CTIN {
				return sorted[i].CTIN < sorted[j].CTIN
			}
			return ddmmyyyyToISO(sorted[i].Date) < ddmmyyyyToISO(sorted[j].Date)
		})
		for i, d := range sorted {
			r := d.sum().row(map[string]any{"sr": i + 1, "gstin": d.CTIN, "name": nm(d), "status": firstNonEmpty(d.Status, map[bool]string{true: "Filed", false: ""}[d.FiledOn != ""]), "filed": d.FiledOn, "period": d.Period, "type": d.Type, "no": d.No, "date": d.Date,
				"ono": d.ONo, "odate": d.ODate, "pos": posLabel(d.POS), "rcm": d.RCM, "itc": d.ITC, "rates": d.rateText(), "val": r2(d.Val), "reason": firstNonEmpty(d.Reason, map[bool]string{true: "IRN " + d.IRN, false: ""}[d.IRN != ""])})
			drows = append(drows, r)
		}
		tabs = append(tabs, repTab{ID: s.Key + "r", Label: s.Label + " Report", Cols: dc, Rows: drows, Total: tabTotal(dc, drows)})
	}
	return tabs
}

func posLabel(code string) string {
	if code == "" || len(code) > 2 {
		return code
	}
	if n := posName(code); n != "" {
		return n
	}
	return code
}

// mergeDocs: month lists into one map (the return period goes into Period when the source has none).
func mergeDocs(dst map[string][]rdoc, src map[string][]rdoc, month string) {
	for k, list := range src {
		for _, d := range list {
			if d.Period == "" {
				d.Period = fmtMonth(month)
			} else if len(d.Period) == 6 { // MMYYYY
				d.Period = fmtMonth(d.Period[2:] + "-" + d.Period[:2])
			}
			dst[k] = append(dst[k], d)
		}
	}
}
