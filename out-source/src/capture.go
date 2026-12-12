package main

// Portal PDFs from Desk Capture (1.25.0).
//
// The GST portal's own GSTR-1 / GSTR-3B (and 2B, 9, CMP-08 …) PDFs and the e-way bill portal's PDFs are not
// available through any GSP API – only the portal makes them, after a login with captcha. Desk Capture
// (browser extension) sees the PDF the user downloads on the portal and sends a copy here:
//
//   POST /api/admin/capturekey        (admin) make a link key – shown once; {clear:true} removes it
//   POST /api/capture/pdf?name=&url=&ids=   X-Capture-Key, body = the PDF
//
// Billing reads the PDF text (and the file name) to find the client (GSTIN), the return and the month,
// and keeps it in Saved GST downloads (kind "Portal PDF") – or, for an e-way bill, with the invoice.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ledongthuc/pdf"
)

func captureKeyHash(k string) string {
	h := sha256.Sum256([]byte("mb-capture|" + strings.TrimSpace(k)))
	return hex.EncodeToString(h[:])
}

// POST /api/admin/capturekey {clear}
func (a *App) captureKeyAdmin(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Clear bool }
	readBody(r, &in)
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if in.Clear {
		a.st.GSP.CaptureKeyHash, a.st.GSP.CaptureKeyAt = "", 0
		a.st.persist("gsp")
		a.audit(r, u, "capture.key", "", "Desk Capture link removed")
		jsonOut(w, 200, map[string]any{"ok": true})
		return
	}
	b := make([]byte, 24)
	rand.Read(b)
	key := "mbc_" + hex.EncodeToString(b)
	a.st.GSP.CaptureKeyHash, a.st.GSP.CaptureKeyAt = captureKeyHash(key), now()
	a.st.persist("gsp")
	a.audit(r, u, "capture.key", "", "Desk Capture link key made")
	jsonOut(w, 200, map[string]any{"ok": true, "key": key, "at": a.st.GSP.CaptureKeyAt})
}

func (a *App) captureAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		k := r.Header.Get("X-Capture-Key")
		a.st.mu.RLock()
		want := a.st.GSP.CaptureKeyHash
		a.st.mu.RUnlock()
		if want == "" || k == "" || subtle.ConstantTimeCompare([]byte(captureKeyHash(k)), []byte(want)) != 1 {
			fail(w, 401, "Desk Capture link key is not valid – make one in Billing › Settings › GST filing › Desk Capture link.")
			return
		}
		next(w, r)
	}
}

// GET /api/capture/ping – the extension's "Test" button
func (a *App) capturePing(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, 200, map[string]any{"ok": true, "app": "Mukundha Billing", "version": version})
}

/* ---------- reading the PDF ---------- */

func pdfPlainText(b []byte, maxPages int) string {
	defer func() { recover() }() // a broken PDF must not stop the server
	rd, err := pdf.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return ""
	}
	var sb strings.Builder
	for i := 1; i <= rd.NumPage() && i <= maxPages; i++ {
		p := rd.Page(i)
		if p.V.IsNull() {
			continue
		}
		if rows, err := p.GetTextByRow(); err == nil && len(rows) > 0 {
			for _, row := range rows {
				for k, w := range row.Content {
					if k > 0 {
						sb.WriteString(" ")
					}
					sb.WriteString(w.S)
				}
				sb.WriteString("\n")
			}
		} else if s, err := p.GetPlainText(nil); err == nil {
			sb.WriteString(s)
		}
	}
	return sb.String()
}

var (
	reCapGSTIN  = regexp.MustCompile(`\b\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]\b`)
	reCapForm   = regexp.MustCompile(`(?i)\b(?:FORM\s*)?(GSTR\s*[-–]?\s*(?:3B|1A|1|2A|2B|4|5|6|7|8|9C|9|10)|CMP\s*[-–]?\s*08|IFF)\b`)
	reCapFileP  = regexp.MustCompile(`(?:^|[_\-\s])(0[1-9]|1[0-2])(20\d{2})(?:[_\-\s.]|$)`) // …_092026.pdf
	reCapFY     = regexp.MustCompile(`(?i)(?:Financial\s*Year|F\.?\s*Y\.?|Year)\s*[:\-]?\s*(20\d{2})\s*[-–]\s*(\d{2,4})`)
	reCapPeriod = regexp.MustCompile(`(?i)(?:Tax\s*Period|Return\s*Period|Period|Month)\s*[:\-]?\s*(January|February|March|April|May|June|July|August|September|October|November|December|Jan|Feb|Mar|Apr|Jun|Jul|Aug|Sep|Sept|Oct|Nov|Dec)\b(?:\s*[-–to]+\s*(January|February|March|April|May|June|July|August|September|October|November|December|Jan|Feb|Mar|Apr|Jun|Jul|Aug|Sep|Sept|Oct|Nov|Dec)\b)?`)
	reCapQtr    = regexp.MustCompile(`(?i)Quarter\s*[:\-]?\s*(?:Q\s*)?([1-4])\b`)
	reCapEwb    = regexp.MustCompile(`(?i)(?:e[\s-]*way\s*bill|EWB)\s*(?:No\.?|Number)?\s*[:\-]?\s*(\d{4}\s?\d{4}\s?\d{4})\b`)
	reCapEwbDt  = regexp.MustCompile(`(?i)(?:Generated\s*Date|EWB\s*Date|Date)\s*[:\-]?\s*(\d{2})[/-](\d{2})[/-](20\d{2})`)
	reCapMonFY  = regexp.MustCompile(`\b(0[1-9]|1[0-2])[/-]?(20\d{2})\b`)
)

var capMonths = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}

func capMonthNo(s string) int {
	s = strings.ToLower(s)
	if len(s) >= 3 {
		return capMonths[s[:3]]
	}
	return 0
}

// capRet: GSTR-3B → g3, GSTR-1 / IFF → g1, others by their own code
func capRet(form string) (code, name string) {
	f := strings.ToUpper(regexp.MustCompile(`[\s\-–]`).ReplaceAllString(form, ""))
	switch f {
	case "GSTR3B":
		return "g3", "GSTR-3B"
	case "GSTR1", "IFF":
		return "g1", map[string]string{"IFF": "IFF"}[f] + map[bool]string{true: "GSTR-1", false: ""}[f == "GSTR1"]
	case "GSTR1A":
		return "g1a", "GSTR-1A"
	case "GSTR2A":
		return "g2a", "GSTR-2A"
	case "GSTR2B":
		return "g2b", "GSTR-2B"
	case "GSTR9":
		return "g9", "GSTR-9"
	case "GSTR9C":
		return "g9c", "GSTR-9C"
	case "CMP08":
		return "cmp08", "CMP-08"
	}
	if strings.HasPrefix(f, "GSTR") {
		return strings.ToLower(f), "GSTR-" + strings.TrimPrefix(f, "GSTR")
	}
	return "", ""
}

type capInfo struct {
	GSTIN, Ret, RetName, Month, Ewb, EwbMonth string
}

// captureInfo: the client GSTIN, the return and its month (YYYY-MM), or the e-way bill number.
func captureInfo(name, text string, pageIDs []string, isEwbPortal bool) capInfo {
	var ci capInfo
	up := strings.ToUpper(text)
	// e-way bill
	if isEwbPortal || strings.Contains(up, "E-WAY BILL") || strings.Contains(up, "EWAY BILL") || strings.Contains(up, "E WAY BILL") {
		if m := reCapEwb.FindStringSubmatch(text); m != nil {
			ci.Ewb = strings.ReplaceAll(m[1], " ", "")
		} else if m := regexp.MustCompile(`\b(\d{12})\b`).FindStringSubmatch(name); m != nil {
			ci.Ewb = m[1]
		}
		if m := reCapEwbDt.FindStringSubmatch(text); m != nil {
			ci.EwbMonth = m[3] + "-" + m[2]
		}
	}
	// return form: the file name first (portal names it GSTR3B_<gstin>_<MMYYYY>.pdf), then the text
	if m := reCapForm.FindStringSubmatch(strings.ReplaceAll(name, "_", " ")); m != nil {
		ci.Ret, ci.RetName = capRet(m[1])
	}
	if ci.Ret == "" && ci.Ewb == "" {
		if m := reCapForm.FindStringSubmatch(text); m != nil {
			ci.Ret, ci.RetName = capRet(m[1])
		}
	}
	// GSTIN: in the file name, else the first one in the text, else the only one on the portal page
	if g := reCapGSTIN.FindString(strings.ToUpper(name)); g != "" {
		ci.GSTIN = g
	} else if g := reCapGSTIN.FindString(up); g != "" {
		ci.GSTIN = g
	} else if len(pageIDs) == 1 {
		ci.GSTIN = pageIDs[0]
	}
	// month
	if m := reCapFileP.FindStringSubmatch(name); m != nil {
		ci.Month = m[2] + "-" + m[1]
	} else if m := reCapPeriod.FindStringSubmatch(text); m != nil {
		mo := capMonthNo(m[1])
		if m[2] != "" { // a quarter "April - June": its last month
			mo = capMonthNo(m[2])
		}
		if fy := reCapFY.FindStringSubmatch(text); fy != nil && mo > 0 {
			y, _ := strconv.Atoi(fy[1])
			if mo <= 3 {
				y++
			}
			ci.Month = fmt.Sprintf("%d-%02d", y, mo)
		}
	} else if q := reCapQtr.FindStringSubmatch(text); q != nil {
		if fy := reCapFY.FindStringSubmatch(text); fy != nil {
			y, _ := strconv.Atoi(fy[1])
			mo := map[string]int{"1": 6, "2": 9, "3": 12, "4": 3}[q[1]]
			if mo == 3 {
				y++
			}
			ci.Month = fmt.Sprintf("%d-%02d", y, mo)
		}
	} else if ci.Ret == "g9" || ci.Ret == "g9c" {
		if fy := reCapFY.FindStringSubmatch(text); fy != nil {
			y, _ := strconv.Atoi(fy[1])
			ci.Month = fmt.Sprintf("%d-03", y+1) // annual returns sit in March of the year
		}
	} else if m := reCapMonFY.FindStringSubmatch(text); m != nil && ci.Ret != "" {
		ci.Month = m[2] + "-" + m[1]
	}
	return ci
}

func portalPDFKey(month, ret string) string { return "portal:" + month + ":" + ret }

// portalPDFFor: the newest GST portal PDF kept for this client, month and return (captured or uploaded).
func (a *App) portalPDFFor(cid, month, ret string) *gaMeta {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	var best *gaMeta
	for _, m := range a.st.GA[cid] {
		if m.Kind != "Portal PDF" || m.Period != month {
			continue
		}
		if m.Path == portalPDFKey(month, ret) || strings.HasPrefix(m.Path, "upload:"+month+":"+ret+":") {
			if best == nil || m.At > best.At {
				best = m
			}
		}
	}
	return best
}

func (a *App) portalPDFBytes(cid, month, ret string) ([]byte, string, bool) {
	m := a.portalPDFFor(cid, month, ret)
	if m == nil {
		return nil, "", false
	}
	e, err := a.gaGet(cid, m.ID)
	if err != nil {
		return nil, "", false
	}
	b, err := ungz64(e.Data)
	if err != nil {
		return nil, "", false
	}
	return b, m.File, true
}

// POST /api/capture/pdf
func (a *App) capturePDF(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 25<<20)
	b, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, 400, "The file is too big (25 MB at most).")
		return
	}
	if len(b) < 5 || string(b[:5]) != "%PDF-" {
		fail(w, 400, "Not a PDF.")
		return
	}
	q := r.URL.Query()
	name := filepath.Base(strings.ReplaceAll(firstNonEmpty(q.Get("name"), "portal.pdf"), "\\", "/"))
	src := q.Get("url")
	var ids []string
	for _, x := range strings.Split(strings.ToUpper(q.Get("ids")), ",") {
		if reCapGSTIN.MatchString(strings.TrimSpace(x)) {
			ids = append(ids, strings.TrimSpace(x))
		}
	}
	host := ""
	if i := strings.Index(src, "://"); i >= 0 {
		host = strings.ToLower(strings.SplitN(src[i+3:], "/", 2)[0])
	}
	if host != "" && !strings.HasSuffix(host, ".gst.gov.in") && !strings.HasSuffix(host, "ewaybillgst.gov.in") && host != "gst.gov.in" {
		jsonOut(w, 200, map[string]any{"ok": false, "skip": true, "msg": "Not a GST / e-way bill portal PDF."})
		return
	}
	if ref := strings.TrimSpace(q.Get("noticeRef")); ref != "" { // 1.36.1: a GST notice PDF → its notice in the register
		a.captureNoticePDF(w, r, ref, strings.ToUpper(strings.TrimSpace(q.Get("gstin"))), name, b)
		return
	}
	ci := captureInfo(name, pdfPlainText(b, 4), ids, strings.Contains(host, "ewaybill"))
	by := "Desk Capture"
	// e-way bill → kept with the invoice that has this e-way bill
	if ci.Ewb != "" {
		a.st.mu.RLock()
		var v *Voucher
		var c *Client
		for _, x := range a.st.Vouchers {
			hit := x.EwbNo == ci.Ewb
			for _, cx := range x.EwbCancel {
				hit = hit || cx.No == ci.Ewb
			}
			if hit {
				cp := *x
				v, c = &cp, a.st.Clients[x.ClientID]
				break
			}
		}
		if c == nil && ci.GSTIN != "" {
			for _, x := range a.st.Clients {
				if x.GSTIN == ci.GSTIN {
					c = x
				}
			}
		}
		a.st.mu.RUnlock()
		if c == nil {
			jsonOut(w, 200, map[string]any{"ok": false, "msg": "E-way bill " + ci.Ewb + ": no invoice or client with it in Billing."})
			return
		}
		period, label := firstNonEmpty(ci.EwbMonth, time.Now().In(istZone()).Format("2006-01")), "E-way bill "+ci.Ewb+" – e-way bill portal PDF"
		if v != nil {
			period = v.Date[:7]
			label = "E-way bill " + ci.Ewb + " – " + voucherTitles[v.Type] + " " + v.No + " (e-way bill portal PDF)"
		}
		a.gaSaveFile(c.ID, period, "E-way bill PDF", label, ewbPDFKey(ci.Ewb), name, by, b, 3)
		msg := "E-way bill " + ci.Ewb + " PDF kept for " + c.Name
		if v != nil {
			msg += " with " + voucherTitles[v.Type] + " " + v.No
		}
		a.audit(r, &User{Name: "Desk Capture"}, "capture.pdf", c.Name, msg)
		jsonOut(w, 200, map[string]any{"ok": true, "client": c.Name, "kind": "ewb", "ewbNo": ci.Ewb, "msg": msg})
		return
	}
	if ci.Ret == "" || ci.GSTIN == "" || !validMonth(ci.Month) {
		jsonOut(w, 200, map[string]any{"ok": false, "skip": true, "msg": "Not recognised as a return PDF (return, GSTIN or period not found) – add it by hand in Saved GST downloads if needed.", "found": ci})
		return
	}
	a.st.mu.RLock()
	var c *Client
	for _, x := range a.st.Clients {
		if x.GSTIN == ci.GSTIN {
			c = x
		}
	}
	a.st.mu.RUnlock()
	if c == nil {
		jsonOut(w, 200, map[string]any{"ok": false, "msg": "GSTIN " + ci.GSTIN + " is not a client in Billing."})
		return
	}
	std := fmt.Sprintf("%s_%s_%s%s_GST-portal.pdf", ci.RetName, c.GSTIN, ci.Month[5:], ci.Month[:4]) // GSTR-3B_33…_092026_GST-portal.pdf
	a.gaSaveFile(c.ID, ci.Month, "Portal PDF", ci.RetName+" – GST portal PDF ("+name+")", portalPDFKey(ci.Month, ci.Ret), std, by, b, 3)
	msg := ci.RetName + " " + fmtMonth(ci.Month) + " – GST portal PDF kept for " + c.Name
	a.audit(r, &User{Name: "Desk Capture"}, "capture.pdf", c.Name, msg)
	jsonOut(w, 200, map[string]any{"ok": true, "client": c.Name, "kind": "return", "ret": ci.RetName, "month": ci.Month, "msg": msg})
}
