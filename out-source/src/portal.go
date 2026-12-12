package main

// Portal results upload: reads what the e-invoice (IRP) and e-way bill portals give back –
// JSON responses, ZIP downloads, Excel / CSV reports, PDF print-outs or copied text – for
// both generation and cancellation, matches each record to a document and records it.

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
)

type portalRec struct {
	Kind       string `json:"kind"`   // einv | ewb
	Action     string `json:"action"` // gen | cancel
	DocNo      string `json:"docNo"`
	DocDate    string `json:"docDate"`
	GSTIN      string `json:"gstin"`
	IRN        string `json:"irn"`
	AckNo      string `json:"ackNo"`
	AckDate    string `json:"ackDate"`
	QR         string `json:"qr"`
	EwbNo      string `json:"ewbNo"`
	EwbDate    string `json:"ewbDate"`
	Valid      string `json:"valid"`
	CancelDate string `json:"cancelDate"`
	Reason     string `json:"reason"`
	Src        string `json:"src"`
	// match
	VoucherID string `json:"voucherId"`
	VNo       string `json:"vNo"`
	VType     string `json:"vType"`
	VDate     string `json:"vDate"`
	Party     string `json:"party"`
	State     string `json:"state"` // new | same | conflict | nomatch
	Note      string `json:"note"`
}

var (
	reIRN     = regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`)
	reJWT     = regexp.MustCompile(`eyJ[\w-]+\.[\w-]+\.[\w-]+`)
	reEwbLbl  = regexp.MustCompile(`(?i)(?:e-?\s?way\s*bill|ewb)\s*(?:no|number)\.?\s*[:\-]?\s*((?:\d[\s]?){12})`)
	reAnyDate = regexp.MustCompile(`(\d{1,2})[/\-.](\d{1,2}|[A-Za-z]{3})[/\-.](\d{4})(?:\s+(\d{1,2}:\d{2}(?::\d{2})?\s*(?:[AaPp][Mm])?))?|(\d{4})-(\d{2})-(\d{2})(?:[ T](\d{2}:\d{2}(?::\d{2})?))?`)
	reDigits  = regexp.MustCompile(`\D`)
)

var monAbbr = map[string]string{"jan": "01", "feb": "02", "mar": "03", "apr": "04", "may": "05", "jun": "06", "jul": "07", "aug": "08", "sep": "09", "oct": "10", "nov": "11", "dec": "12"}

// isoDate: first date in s as YYYY-MM-DD ("" if none).
func isoDate(s string) string {
	m := reAnyDate.FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	if m[5] != "" {
		return m[5] + "-" + m[6] + "-" + m[7]
	}
	mon := m[2]
	if x, ok := monAbbr[strings.ToLower(mon)]; ok {
		mon = x
	}
	if len(mon) == 1 {
		mon = "0" + mon
	}
	d := m[1]
	if len(d) == 1 {
		d = "0" + d
	}
	if _, err := time.Parse("2006-01-02", m[3]+"-"+mon+"-"+d); err != nil {
		return ""
	}
	return m[3] + "-" + mon + "-" + d
}

// dateTime keeps the time part as shown by the portal (for "valid until").
func dateTime(s string) string {
	m := reAnyDate.FindString(s)
	return strings.TrimSpace(m)
}

func normDoc(s string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
}

/* ---------------- extraction ---------------- */

type portalCtx struct {
	recs  []*portalRec
	files int
	notes []string
}

func (pc *portalCtx) add(r *portalRec) {
	r.IRN = strings.ToLower(strings.TrimSpace(r.IRN))
	r.EwbNo = reDigits.ReplaceAllString(r.EwbNo, "")
	r.AckNo = reDigits.ReplaceAllString(r.AckNo, "")
	r.DocNo = strings.TrimSpace(r.DocNo)
	if len(r.IRN) != 64 {
		r.IRN = ""
	}
	if len(r.EwbNo) != 12 {
		r.EwbNo = ""
	}
	if r.IRN == "" && r.EwbNo == "" {
		return
	}
	if r.Kind == "" {
		r.Kind = map[bool]string{true: "einv", false: "ewb"}[r.IRN != ""]
	}
	if r.Action == "" {
		r.Action = "gen"
	}
	pc.recs = append(pc.recs, r)
}

func (pc *portalCtx) file(name string, data []byte, depth int) {
	pc.files++
	if pc.files > 300 {
		return
	}
	low := strings.ToLower(name)
	ext := path.Ext(low)
	switch {
	case len(data) > 2 && data[0] == 'P' && data[1] == 'K' && ext != ".xlsx" && ext != ".xlsm":
		if depth > 2 {
			return
		}
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			pc.notes = append(pc.notes, name+": not a readable ZIP")
			return
		}
		for _, f := range zr.File {
			if f.FileInfo().IsDir() || strings.HasPrefix(path.Base(f.Name), ".") || strings.Contains(f.Name, "__MACOSX") {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(rc, 20<<20))
			rc.Close()
			pc.file(f.Name, b, depth+1)
		}
	case ext == ".xlsx" || ext == ".xlsm" || (len(data) > 2 && data[0] == 'P' && data[1] == 'K'):
		names := xlsxSheetNames(data)
		if len(names) == 0 {
			names = []string{""}
		}
		for _, sn := range names {
			t, err := readXLSXSheet(data, sn)
			if err == nil {
				pc.table(name+optS(sn, " › "), t)
			}
		}
	case ext == ".xls":
		pc.notes = append(pc.notes, name+": old Excel 97-2003 format – open it in Excel and Save As .xlsx, then upload")
	case ext == ".pdf" || bytes.HasPrefix(data, []byte("%PDF")):
		pc.pdf(name, data)
	case ext == ".csv":
		t, _ := readCSV(data)
		pc.table(name, t)
	default:
		s := strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
		if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
			var v any
			if json.Unmarshal([]byte(s), &v) == nil {
				n := len(pc.recs)
				pc.json(name, v, map[string]string{}, 0)
				if len(pc.recs) > n {
					return
				}
			}
		}
		pc.text(name, s)
	}
}

func xlsxSheetNames(data []byte) []string {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil
	}
	for _, f := range zr.File {
		if f.Name != "xl/workbook.xml" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		var wb struct {
			Sheets []struct {
				Name string `xml:"name,attr"`
			} `xml:"sheets>sheet"`
		}
		xml.Unmarshal(b, &wb)
		var out []string
		for _, s := range wb.Sheets {
			out = append(out, s.Name)
		}
		return out
	}
	return nil
}

// json walks any JSON (IRP / EWB API responses, GSTR-1 e-invoice downloads, lists of results).
func (pc *portalCtx) json(src string, v any, ctx map[string]string, depth int) {
	if depth > 12 {
		return
	}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			pc.json(src, e, ctx, depth+1)
		}
	case map[string]any:
		low := map[string]any{}
		for k, e := range x {
			low[strings.ToLower(k)] = e
		}
		str := func(keys ...string) string {
			for _, k := range keys {
				if e, ok := low[k]; ok && e != nil {
					switch t := e.(type) {
					case string:
						if t != "" {
							return t
						}
					case float64:
						return fmt.Sprintf("%.0f", t)
					}
				}
			}
			return ""
		}
		// "data" sometimes holds the JSON as a string
		if s, ok := low["data"].(string); ok && (strings.HasPrefix(strings.TrimSpace(s), "{") || strings.HasPrefix(strings.TrimSpace(s), "[")) {
			var inner any
			if json.Unmarshal([]byte(s), &inner) == nil {
				pc.json(src, inner, ctx, depth+1)
			}
		}
		nctx := map[string]string{}
		for k, e := range ctx {
			nctx[k] = e
		}
		if g := str("ctin", "buyergstin", "togstin", "gstin_of_buyer", "recipientgstin"); g != "" {
			nctx["gstin"] = g
		}
		docNo := str("docno", "inum", "nt_num", "documentnumber", "docnumber", "invoiceno", "invno", "doc_no")
		docDt := str("docdate", "docdt", "idt", "nt_dt", "documentdate", "invoicedate", "doc_dt")
		if dd, ok := low["docdtls"].(map[string]any); ok {
			for k, e := range dd {
				if s, ok := e.(string); ok {
					switch strings.ToLower(k) {
					case "no":
						docNo = s
					case "dt":
						docDt = s
					}
				}
			}
		}
		if docNo != "" {
			nctx["docNo"], nctx["docDt"] = docNo, docDt
		}
		irn := str("irn")
		ewb := str("ewaybillno", "ewbno", "ewb_no", "ewaybillnumber")
		if irn != "" || ewb != "" {
			r := &portalRec{Src: src, IRN: irn, EwbNo: ewb, DocNo: nctx["docNo"], DocDate: isoDate(nctx["docDt"]), GSTIN: nctx["gstin"],
				AckNo: str("ackno", "ack_no"), AckDate: isoDate(str("ackdt", "ackdate", "ack_dt", "irngendate")), QR: str("signedqrcode", "signedqr"),
				EwbDate: isoDate(str("ewaybilldate", "ewbdt", "ewbdate", "ewb_date")), Valid: dateTime(str("validupto", "ewbvalidtill", "valid_upto", "validtill"))}
			cd := str("canceldate", "cnldt", "canceldt", "cancel_date", "cancelleddate")
			stt := strings.ToUpper(str("status", "irnstatus", "ewbstatus"))
			if cd != "" || stt == "CNL" || strings.Contains(stt, "CANCEL") {
				r.Action, r.CancelDate = "cancel", firstNonEmpty(isoDate(cd), time.Now().Format("2006-01-02"))
				r.Reason = str("cnlrem", "cancelrmrk", "cancelremark", "cnlrsn", "cancelrsncode", "reason")
				if irn == "" {
					r.Kind = "ewb"
				}
			}
			pc.add(r)
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			switch x[k].(type) {
			case map[string]any, []any:
				pc.json(src, x[k], nctx, depth+1)
			}
		}
	}
}

// table reads Excel / CSV reports (IRP bulk results, EWB reports, cancelled lists ...).
func (pc *portalCtx) table(src string, t [][]string) {
	norm := func(s string) string {
		return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }), " ")
	}
	has := func(h string, w ...string) bool {
		for _, x := range w {
			if strings.Contains(h, x) {
				return true
			}
		}
		return false
	}
	hdr := -1
	for i := 0; i < len(t) && i < 30; i++ {
		for _, c := range t[i] {
			h := norm(c)
			if h == "irn" || (has(h, "ewb", "eway", "e way") && has(h, " no", "number")) {
				hdr = i
			}
		}
		if hdr >= 0 {
			break
		}
	}
	if hdr < 0 {
		// no headings: treat as text
		var b strings.Builder
		for _, row := range t {
			b.WriteString(strings.Join(row, "  ") + "\n")
		}
		pc.text(src, b.String())
		return
	}
	col := map[string]int{}
	set := func(k string, i int) {
		if _, ok := col[k]; !ok {
			col[k] = i
		}
	}
	for i, c := range t[hdr] {
		h := norm(c)
		ewbish := has(h, "ewb", "eway", "e way")
		switch {
		case h == "irn" || h == "irn no" || h == "irn number":
			set("irn", i)
		case has(h, "ack") && has(h, "date", "dt"):
			set("ackDate", i)
		case has(h, "ack") && has(h, "no", "number"):
			set("ackNo", i)
		case has(h, "qr"):
			set("qr", i)
		case has(h, "cancel") && has(h, "date", "dt", "on"):
			set("cancelDate", i)
		case has(h, "reason", "remark"):
			set("reason", i)
		case has(h, "valid"):
			set("valid", i)
		case ewbish && has(h, "date", "dt"):
			set("ewbDate", i)
		case ewbish && has(h, "no", "number"):
			set("ewbNo", i)
		case has(h, "status"):
			set("status", i)
		case has(h, "gstin") && !has(h, "supplier", "from", "seller", "generator"):
			set("gstin", i)
		case has(h, "doc", "invoice", "inv ", "bill") && has(h, "date", "dt"):
			set("docDate", i)
		case has(h, "doc", "invoice", "inv ", "bill no") && has(h, "no", "number", "num"):
			set("docNo", i)
		}
	}
	get := func(row []string, k string) string {
		if i, ok := col[k]; ok && i < len(row) {
			return strings.TrimSpace(row[i])
		}
		return ""
	}
	xlDate := func(s string) string {
		if s == "" || strings.ContainsAny(s, "/-.") {
			return isoDate(s)
		}
		var n float64
		if _, err := fmt.Sscanf(s, "%g", &n); err == nil && n > 20000 && n < 80000 {
			return time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(n)).Format("2006-01-02")
		}
		return ""
	}
	for ri, row := range t[hdr+1:] {
		r := &portalRec{Src: fmt.Sprintf("%s · row %d", src, hdr+ri+2), IRN: get(row, "irn"), AckNo: get(row, "ackNo"), AckDate: xlDate(get(row, "ackDate")),
			QR: get(row, "qr"), EwbNo: get(row, "ewbNo"), EwbDate: xlDate(get(row, "ewbDate")), Valid: get(row, "valid"),
			DocNo: get(row, "docNo"), DocDate: xlDate(get(row, "docDate")), GSTIN: strings.ToUpper(get(row, "gstin"))}
		if !reJWT.MatchString(r.QR) {
			r.QR = ""
		}
		stt := strings.ToUpper(get(row, "status"))
		if strings.Contains(stt, "FAIL") || strings.Contains(stt, "ERROR") || strings.Contains(stt, "REJECT") {
			continue
		}
		if cd := get(row, "cancelDate"); cd != "" || strings.Contains(stt, "CANCEL") || stt == "CNL" {
			r.Action = "cancel"
			r.CancelDate = firstNonEmpty(xlDate(cd), time.Now().Format("2006-01-02"))
			r.Reason = get(row, "reason")
			if r.IRN == "" {
				r.Kind = "ewb"
			}
		}
		pc.add(r)
	}
}

func (pc *portalCtx) pdf(src string, data []byte) {
	rd, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		pc.notes = append(pc.notes, src+": could not open the PDF")
		return
	}
	n := len(pc.recs)
	for i := 1; i <= rd.NumPage() && i <= 500; i++ {
		p := rd.Page(i)
		if p.V.IsNull() {
			continue
		}
		var b strings.Builder
		rows, err := p.GetTextByRow()
		if err == nil && len(rows) > 0 {
			for _, row := range rows {
				for k, w := range row.Content {
					if k > 0 {
						b.WriteString(" ")
					}
					b.WriteString(w.S)
				}
				b.WriteString("\n")
			}
		} else if s, err := p.GetPlainText(nil); err == nil {
			b.WriteString(s)
		}
		pc.text(fmt.Sprintf("%s · page %d", src, i), b.String())
	}
	if len(pc.recs) == n {
		pc.notes = append(pc.notes, src+": no IRN or e-way bill number found (a scanned / image PDF can't be read – download the PDF or JSON from the portal instead)")
	}
}

// text reads print views, PDF pages and copied screens. Several bills in one text are split.
func (pc *portalCtx) text(src, t string) {
	t = strings.ReplaceAll(t, "\r", "")
	var anchors []int
	if irns := reIRN.FindAllStringIndex(t, -1); len(irns) > 0 {
		seen := map[string]bool{}
		for _, ix := range irns {
			k := strings.ToLower(t[ix[0]:ix[1]])
			if !seen[k] {
				seen[k] = true
				anchors = append(anchors, ix[0])
			}
		}
	} else {
		for _, ix := range reEwbLbl.FindAllStringIndex(t, -1) {
			anchors = append(anchors, ix[0])
		}
	}
	if len(anchors) == 0 {
		// a bare 12-digit number on its own (bulk-generation result screen)
		if m := regexp.MustCompile(`\b\d{4}\s?\d{4}\s?\d{4}\b`).FindString(t); m != "" && regexp.MustCompile(`(?i)e-?\s?way|ewb`).MatchString(t) {
			anchors = []int{0}
		} else {
			return
		}
	}
	segs := []string{}
	if len(anchors) == 1 {
		segs = append(segs, t)
	} else {
		// fields printed before the first number belong to the first bill
		for i, a := range anchors {
			s, e := a, len(t)
			if i == 0 {
				s = 0
			}
			if i+1 < len(anchors) {
				e = anchors[i+1]
			}
			segs = append(segs, t[s:e])
		}
	}
	lab := func(s string, re string) string {
		m := regexp.MustCompile(re).FindStringSubmatch(s)
		if m == nil {
			return ""
		}
		return strings.TrimSpace(m[1])
	}
	for _, s := range segs {
		r := &portalRec{Src: src}
		r.IRN = strings.ToLower(reIRN.FindString(s))
		if r.IRN != "" {
			r.AckNo = lab(s, `(?i)Ack\.?\s*(?:No|Number)\.?\s*[:\-]?\s*(\d{12,20})`)
			r.AckDate = isoDate(lab(s, `(?i)Ack\.?\s*(?:Dt|Date)\.?\s*[:\-]?\s*([0-9A-Za-z/\-. :]{8,25})`))
			r.QR = reJWT.FindString(s)
		}
		if m := reEwbLbl.FindStringSubmatch(s); m != nil {
			r.EwbNo = m[1]
		} else if r.IRN == "" {
			r.EwbNo = regexp.MustCompile(`\b\d{4}\s?\d{4}\s?\d{4}\b`).FindString(s)
		}
		r.EwbDate = isoDate(lab(s, `(?i)(?:e-?\s?way\s*bill|ewb|generated)\s*(?:date|dt)\.?\s*[:\-]?\s*([0-9A-Za-z/\-. :]{8,25})`))
		r.Valid = dateTime(lab(s, `(?i)valid\s*(?:upto|up to|until|untill|till)\s*[:\-]?\s*([0-9A-Za-z/\-. :]{8,30}(?:[AaPp][Mm])?)`))
		r.DocNo = lab(s, `(?i)(?:document|doc\.?|invoice|inv\.?)\s*(?:no|number)\.?\s*[:\-]?\s*([A-Za-z0-9/\-]{1,16})`)
		if r.DocNo == "" { // EWB print: "Document Details : Tax Invoice - INV/001 - 05/10/2026"
			r.DocNo = lab(s, `(?i)(?:Tax Invoice|Bill of Supply|Delivery Challan|Credit Note|Debit Note|Others)\s*[-–]\s*([A-Za-z0-9/\-]{1,16})\s*[-–]`)
		}
		r.DocDate = isoDate(lab(s, `(?i)(?:document|doc\.?|invoice|inv\.?)\s*(?:date|dt)\.?\s*[:\-]?\s*([0-9A-Za-z/\-.]{8,12})`))
		if r.DocDate == "" {
			r.DocDate = isoDate(lab(s, `(?i)(?:Tax Invoice|Bill of Supply|Delivery Challan|Credit Note|Debit Note|Others)\s*[-–]\s*[A-Za-z0-9/\-]{1,16}\s*[-–]\s*([0-9/\-.]{8,10})`))
		}
		if cd := lab(s, `(?i)cancel(?:led|lation)?\s*(?:date|dt|on)\.?\s*[:\-]?\s*([0-9A-Za-z/\-. :]{8,25})`); cd != "" || regexp.MustCompile(`(?i)\b(?:status\s*[:\-]?\s*(?:cnl|cancelled)|has been cancelled|cancelled successfully|ewb\s+cancelled|irn\s+cancelled)\b`).MatchString(s) {
			r.Action = "cancel"
			r.CancelDate = firstNonEmpty(isoDate(cd), time.Now().Format("2006-01-02"))
			r.Reason = lab(s, `(?i)(?:cancel(?:lation)?\s*)?(?:reason|remarks?)\s*[:\-]?\s*([^\n]{2,80})`)
		}
		pc.add(r)
	}
}

/* ---------------- matching ---------------- */

func (s *Store) matchPortal(c *Client, recs []*portalRec, vid, kindHint, actHint string) {
	vs := s.vouchersOf(c.ID)
	for _, r := range recs {
		if kindHint == "ewb" && r.EwbNo != "" {
			r.Kind = "ewb"
		}
		if actHint == "cancel" && r.Action != "cancel" {
			r.Action, r.CancelDate = "cancel", firstNonEmpty(r.CancelDate, time.Now().Format("2006-01-02"))
		}
		var hit *Voucher
		how := ""
		for _, v := range vs {
			if r.IRN != "" && v.IRN == r.IRN {
				hit, how = v, "IRN"
				break
			}
		}
		if hit == nil && r.EwbNo != "" {
			for _, v := range vs {
				if v.EwbNo == r.EwbNo {
					hit, how = v, "e-way bill no"
					break
				}
				for _, x := range v.EwbCancel {
					if x.No == r.EwbNo {
						hit, how = v, "e-way bill no"
					}
				}
			}
		}
		if hit == nil && r.DocNo != "" {
			d := normDoc(r.DocNo)
			var cands []*Voucher
			for _, v := range vs {
				if normDoc(v.No) == d || (v.Type == "PUR" && normDoc(v.SupplierInvNo) == d) {
					cands = append(cands, v)
				}
			}
			if len(cands) > 1 && r.DocDate != "" {
				var f []*Voucher
				for _, v := range cands {
					if v.Date == r.DocDate || v.SupplierInvDate == r.DocDate {
						f = append(f, v)
					}
				}
				if len(f) > 0 {
					cands = f
				}
			}
			if len(cands) > 1 {
				sort.SliceStable(cands, func(i, j int) bool { return cands[i].Type == "INV" && cands[j].Type != "INV" })
			}
			if len(cands) > 0 {
				hit, how = cands[0], "document no"
			}
		}
		if hit == nil && vid != "" && len(recs) == 1 {
			if v := s.Vouchers[vid]; v != nil && v.ClientID == c.ID {
				hit, how = v, "this document"
			}
		}
		if hit == nil {
			r.State, r.Note = "nomatch", "No matching document"+optS(r.DocNo, " for "+r.DocNo)+" in "+c.Name
			continue
		}
		r.VoucherID, r.VNo, r.VType, r.VDate, r.Party = hit.ID, hit.No, hit.Type, hit.Date, hit.BillTo.Name
		r.State, r.Note = portalCheck(hit, r)
		if r.State != "conflict" && how != "" && how != "IRN" && how != "e-way bill no" {
			r.Note = strings.TrimSpace(r.Note + " (matched by " + how + ")")
		}
	}
}

// portalCheck: new | same | conflict, with a note.
func portalCheck(v *Voucher, r *portalRec) (string, string) {
	if r.Action == "cancel" {
		if r.Kind == "einv" && r.IRN != "" {
			if v.IRN != "" && v.IRN != r.IRN {
				return "conflict", "This document has a different IRN"
			}
			if v.IrnCancel != "" {
				return "same", "IRN cancellation already recorded"
			}
			return "new", "IRN cancelled – the document will be marked cancelled"
		}
		for _, x := range v.EwbCancel {
			if x.No == r.EwbNo {
				return "same", "E-way bill cancellation already recorded"
			}
		}
		if v.EwbNo != "" && v.EwbNo != r.EwbNo {
			return "conflict", "This document carries another e-way bill (" + v.EwbNo + ")"
		}
		return "new", "E-way bill cancelled – it is removed from the document (a new one can be generated)"
	}
	for _, x := range v.EwbCancel {
		if r.Kind == "ewb" && x.No == r.EwbNo {
			return "same", "This e-way bill was cancelled on " + ddmmyyyy(x.On, "-") + " – not recorded again"
		}
	}
	if r.Kind == "einv" && v.IrnCancel != "" && v.IRN == r.IRN {
		return "same", "This IRN was cancelled – not recorded again"
	}
	if r.Kind == "einv" {
		if v.IRN == r.IRN && (r.QR == "" || v.SignedQR == r.QR) && (r.EwbNo == "" || v.EwbNo == r.EwbNo) {
			return "same", "Already recorded"
		}
		if v.IRN != "" && v.IRN != r.IRN && v.IrnCancel == "" {
			return "conflict", "This document already has another IRN"
		}
		return "new", "IRN, Ack no / date" + map[bool]string{true: ", signed QR", false: ""}[r.QR != ""] + map[bool]string{true: " and e-way bill", false: ""}[r.EwbNo != ""] + " will be recorded"
	}
	if v.EwbNo == r.EwbNo {
		if r.Valid != "" && v.EwbValid != r.Valid {
			return "new", "Validity will be updated"
		}
		return "same", "Already recorded"
	}
	if v.EwbNo != "" {
		return "conflict", "This document already has e-way bill " + v.EwbNo + " – upload its cancellation first"
	}
	return "new", "E-way bill no, date and validity will be recorded"
}

/* ---------------- handlers ---------------- */

// POST /api/portal/parse  multipart: client, voucher (optional), kind (einv|ewb|""), action (gen|cancel|""), files…, text
func (a *App) portalParse(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 40<<20)
	if err := r.ParseMultipartForm(40 << 20); err != nil {
		fail(w, 400, "The files are too large (40 MB at a time).")
		return
	}
	cid := r.FormValue("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	pc := &portalCtx{}
	if t := strings.TrimSpace(r.FormValue("text")); t != "" {
		pc.file("pasted text", []byte(t), 0)
	}
	if r.MultipartForm != nil {
		for _, fh := range r.MultipartForm.File["files"] {
			f, err := fh.Open()
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(io.LimitReader(f, 30<<20))
			f.Close()
			pc.file(fh.Filename, b, 0)
		}
	}
	// one record per IRN / e-way bill (+ action); later sources fill gaps
	seen := map[string]*portalRec{}
	var recs []*portalRec
	for _, x := range pc.recs {
		k := x.Action + "|" + firstNonEmpty(x.IRN, x.EwbNo)
		if p := seen[k]; p != nil {
			for _, f := range []struct {
				dst *string
				src string
			}{{&p.DocNo, x.DocNo}, {&p.DocDate, x.DocDate}, {&p.AckNo, x.AckNo}, {&p.AckDate, x.AckDate}, {&p.QR, x.QR}, {&p.EwbNo, x.EwbNo}, {&p.EwbDate, x.EwbDate}, {&p.Valid, x.Valid}, {&p.GSTIN, x.GSTIN}, {&p.Reason, x.Reason}} {
				if *f.dst == "" {
					*f.dst = f.src
				}
			}
			continue
		}
		seen[k] = x
		recs = append(recs, x)
	}
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	if c == nil {
		a.st.mu.RUnlock()
		fail(w, 404, "Client not found.")
		return
	}
	a.st.matchPortal(c, recs, r.FormValue("voucher"), r.FormValue("kind"), r.FormValue("action"))
	a.st.mu.RUnlock()
	if recs == nil {
		recs = []*portalRec{}
	}
	jsonOut(w, 200, map[string]any{"recs": recs, "notes": pc.notes, "files": pc.files})
}

// POST /api/portal/apply {client, cancelDoc, recs:[…]} – records the selected results.
func (a *App) portalApply(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client    string
		CancelDoc bool
		Recs      []*portalRec
	}
	if readBody(r, &in) != nil || len(in.Recs) == 0 {
		fail(w, 400, "Nothing selected.")
		return
	}
	if !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	d12 := regexp.MustCompile(`^\d{12}$`)
	type done struct{ No, What string }
	var ok []done
	var skipped []string
	a.st.mu.Lock()
	c := a.st.Clients[in.Client]
	for _, x := range in.Recs {
		v := a.st.Vouchers[x.VoucherID]
		if c == nil || v == nil || v.ClientID != c.ID {
			continue
		}
		x.IRN, x.EwbNo = strings.ToLower(strings.TrimSpace(x.IRN)), reDigits.ReplaceAllString(x.EwbNo, "")
		if (x.IRN != "" && !hex64.MatchString(x.IRN)) || (x.EwbNo != "" && !d12.MatchString(x.EwbNo)) || len(x.QR) > 6000 || (x.QR != "" && !reJWT.MatchString(x.QR)) {
			skipped = append(skipped, v.No+": invalid data")
			continue
		}
		st, why := portalCheck(v, x)
		if st != "new" {
			if st == "conflict" {
				skipped = append(skipped, v.No+": "+why)
			}
			continue
		}
		what := ""
		switch {
		case x.Action == "cancel" && x.Kind == "einv":
			v.IrnCancel = firstNonEmpty(isoDate(x.CancelDate), time.Now().Format("2006-01-02"))
			if v.IRN == "" {
				v.IRN = x.IRN
			}
			what = "IRN cancelled on " + ddmmyyyy(v.IrnCancel, "-")
			if in.CancelDoc && v.Status != "cancelled" && (c.LockUpto == "" || v.Date > c.LockUpto) && v.FiledIn == "" {
				v.Status, v.CancelWhy = "cancelled", "IRN cancelled on the e-invoice portal"+optS(strings.TrimSpace(x.Reason), " – ")
				what += "; document cancelled"
			}
		case x.Action == "cancel":
			v.EwbCancel = append(v.EwbCancel, EwbCx{No: x.EwbNo, Date: firstNonEmpty(v.EwbDate, x.EwbDate), On: firstNonEmpty(isoDate(x.CancelDate), time.Now().Format("2006-01-02")), Reason: strings.TrimSpace(x.Reason)})
			if v.EwbNo == x.EwbNo {
				v.EwbNo, v.EwbDate, v.EwbValid = "", "", ""
			}
			what = "e-way bill " + x.EwbNo + " cancelled"
		case x.Kind == "einv":
			v.IRN = x.IRN
			v.IrnCancel = ""
			if x.AckNo != "" {
				v.AckNo = x.AckNo
			}
			if x.AckDate != "" {
				v.AckDate = x.AckDate
			}
			if x.QR != "" {
				v.SignedQR = x.QR
			}
			if x.EwbNo != "" {
				v.EwbNo, v.EwbDate, v.EwbValid = x.EwbNo, firstNonEmpty(x.EwbDate, v.EwbDate), firstNonEmpty(x.Valid, v.EwbValid)
			}
			what = "IRN recorded" + optS(x.EwbNo, " with e-way bill ")
		default:
			v.EwbNo, v.EwbDate, v.EwbValid = x.EwbNo, firstNonEmpty(x.EwbDate, v.EwbDate), firstNonEmpty(x.Valid, v.EwbValid)
			what = "e-way bill " + x.EwbNo + " recorded"
		}
		v.UpdatedBy, v.UpdatedAt = u.Name, now()
		ok = append(ok, done{v.No, what})
	}
	if len(ok) > 0 {
		a.st.persist("vouchers")
	}
	cname := ""
	if c != nil {
		cname = c.Name
	}
	a.st.mu.Unlock()
	for _, d := range ok {
		a.audit(r, u, "portal.result", cname+" "+d.No, d.What)
	}
	jsonOut(w, 200, map[string]any{"applied": len(ok), "done": ok, "skipped": skipped})
}
