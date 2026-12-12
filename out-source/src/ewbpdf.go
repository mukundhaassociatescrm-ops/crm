package main

// E-way bill PDF from the e-way bill system (1.25.0).
//
// Sandbox: GET /gst/compliance/e-way-bill/tax-payer/bill/{ewb}/pdf/generate (IRP token of the e-way bill or
// e-invoice sign-in) answers a short-lived download address of the PDF made by the e-way bill system; the
// PDF is downloaded at once and kept with the client's Saved GST downloads (kind "E-way bill PDF").
// WhiteBooks gives no PDF API, so for WhiteBooks the PDF is kept when it is downloaded from the
// e-way bill portal with Desk Capture (or added by hand).
//
//   POST /api/docapi/ewbpdf {id}      fetch (again) from the e-way bill system
//   GET  /api/docapi/ewbpdf?id=&inline=1   the saved PDF

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func pdfURLOf(m map[string]any) string {
	for k, v := range m {
		if strings.HasSuffix(strings.ToLower(k), "pdf_url") {
			if s := str(v); strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://127.0.0.1") {
				return s
			}
		}
	}
	return ""
}

func ewbPDFKey(no string) string { return "ewbpdf:" + no }

// ewbPDFSaved: the newest saved PDF of this e-way bill.
func (a *App) ewbPDFSaved(cid, no string) *gaMeta {
	if no == "" {
		return nil
	}
	key := gaHash(ewbPDFKey(no))
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	var best *gaMeta
	for _, m := range a.st.GA[cid] {
		if m.Key == key && (best == nil || m.At > best.At) {
			best = m
		}
	}
	return best
}

// fetchEwbPDF: get the PDF of the voucher's e-way bill from the e-way bill system and keep it.
func (a *App) fetchEwbPDF(c *Client, v *Voucher, no, by string) error {
	if no == "" {
		return errors.New("This document has no e-way bill.")
	}
	x, err := a.docContext(c, "ewb")
	if err != nil { // no e-way bill API user: the e-invoice sign-in also works for this API
		if x2, err2 := a.docContext(c, "einv"); err2 == nil {
			x, err = x2, nil
		}
	}
	if err != nil {
		return err
	}
	if x.prov == "taxpro" { // 1.33.0: TaxPro's own detailed print
		if x.kind != "ewb" {
			return errors.New("The e-Way Bill API user of " + c.Name + " is not saved – Clients › Edit › Portal logins.")
		}
		b, err := x.tpEwbPDF(no)
		if err != nil {
			return err
		}
		period := ""
		if len(v.Date) >= 7 {
			period = v.Date[:7]
		}
		a.gaSaveFile(c.ID, period, "E-way bill PDF", "E-way bill "+no+" – "+voucherTitles[v.Type]+" "+v.No+" (TaxPro GSP detailed print)",
			ewbPDFKey(no), "EWB_"+no+"_"+safeFile(v.No)+".pdf", by, b, 3)
		return nil
	}
	if x.prov != "sandbox" {
		return errors.New("WhiteBooks has no e-way bill PDF API. Download it on ewaybillgst.gov.in (Print EWB › Detailed) with Desk Capture on – it is kept here by itself.")
	}
	var d map[string]any
	for try := 0; try < 2; try++ {
		tok, err := x.session(try == 1)
		if err != nil {
			return err
		}
		d, err = docDo("GET", x.base+"/gst/compliance/e-way-bill/tax-payer/bill/"+url.PathEscape(no)+"/pdf/generate",
			map[string]string{"authorization": tok, "x-api-key": x.sbKey, "x-api-version": "1.0.0"}, nil)
		var de *docError
		if err != nil && errors.As(err, &de) && try == 0 && (de.has("1005") || de.has("238") || strings.Contains(strings.ToLower(de.Msg), "invalid token")) {
			continue
		}
		if err != nil {
			return fmt.Errorf("e-way bill PDF: %w", err)
		}
		break
	}
	u := pdfURLOf(d)
	if u == "" {
		return errors.New("The e-way bill system gave no PDF address – try again in a minute.")
	}
	req, _ := http.NewRequest("GET", u, nil) // a signed storage address: no keys are sent
	res, err := docHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("e-way bill PDF download failed: %v", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 20<<20))
	if res.StatusCode != 200 || len(b) < 5 || string(b[:5]) != "%PDF-" {
		return fmt.Errorf("e-way bill PDF download failed (%d) – try again", res.StatusCode)
	}
	period := ""
	if len(v.Date) >= 7 {
		period = v.Date[:7]
	}
	a.gaSaveFile(c.ID, period, "E-way bill PDF", "E-way bill "+no+" – "+voucherTitles[v.Type]+" "+v.No+" (e-way bill system PDF)",
		ewbPDFKey(no), "EWB_"+no+"_"+safeFile(v.No)+".pdf", by, b, 3)
	return nil
}

func safeFile(s string) string {
	return strings.NewReplacer("/", "-", "\\", "-", " ", "_", ":", "-", "\"", "").Replace(s)
}

// POST /api/docapi/ewbpdf {id}  ·  GET /api/docapi/ewbpdf?id=[&inline=1]
func (a *App) docEwbPDF(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.URL.Query().Get("id")
	if r.Method == "POST" {
		var in struct{ ID string }
		readBody(r, &in)
		id = in.ID
	}
	v, c := a.docVoucher(w, u, id)
	if v == nil {
		return
	}
	no := v.EwbNo
	if no == "" && len(v.EwbCancel) > 0 {
		no = v.EwbCancel[len(v.EwbCancel)-1].No
	}
	if r.Method == "POST" {
		a.st.mu.RLock()
		ok := a.docAllowed(u, "ewb", false)
		a.st.mu.RUnlock()
		if !ok {
			fail(w, 403, "You are not allowed to use the e-way bill API – ask the admin.")
			return
		}
		if err := a.fetchEwbPDF(c, v, no, u.Name); err != nil {
			fail(w, 400, err.Error())
			return
		}
		a.audit(r, u, "ewb.pdf", voucherTitles[v.Type]+" "+v.No, c.Name+" · EWB "+no)
		jsonOut(w, 200, map[string]any{"ok": true, "ewbNo": no})
		return
	}
	m := a.ewbPDFSaved(c.ID, no)
	if m == nil {
		fail(w, 404, "The e-way bill PDF is not saved yet – use Get e-way bill PDF.")
		return
	}
	e, err := a.gaGet(c.ID, m.ID)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	b, err := ungz64(e.Data)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	name := "EWB_" + no + "_" + safeFile(v.No) + ".pdf"
	if r.URL.Query().Get("inline") == "1" {
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `inline; filename="`+strings.ReplaceAll(name, `"`, "")+`"`)
		w.Write(b)
		return
	}
	sendFile(w, name, b)
}

// ewbPDFInfo: for the voucher list / page – is a PDF saved for this voucher's e-way bill?
func (a *App) ewbPDFInfo(cid, no string) map[string]any {
	if m := a.ewbPDFSaved(cid, no); m != nil {
		return map[string]any{"at": m.At, "size": m.Size, "when": time.UnixMilli(m.At).In(istZone()).Format("02-01-2006 15:04")}
	}
	return nil
}
