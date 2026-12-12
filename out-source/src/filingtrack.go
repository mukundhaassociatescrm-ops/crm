package main

// Filing status from the GST portal, GSTR-2B reconciliation from an uploaded file, and a
// connection test for the GSP.
//
//	POST /gst/compliance/public/gstrs/track?financial_year=FY 2026-27  {gstin}   (platform token – no OTP)
//	GET  /gst/compliance/tax-payer/gstrs/{yyyy}/{mm}/track?return_type=     (taxpayer token, fallback)
//	-> data.data.EFiledlist[]{arn, dof dd-mm-yyyy, mof, ret_prd MMYYYY, rtntype GSTR1|GSTR3B…, status, valid}

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type portalFiled struct {
	Ret    string `json:"ret"` // GSTR1 | GSTR3B | …
	Month  string `json:"month"`
	ARN    string `json:"arn"`
	Date   string `json:"date"` // YYYY-MM-DD
	Mode   string `json:"mode"`
	Status string `json:"status"`
}

func trackFY(month string) string { // "2026-09" -> "FY 2026-27"
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return ""
	}
	y := t.Year()
	if t.Month() < 4 {
		y--
	}
	return fmt.Sprintf("FY %d-%02d", y, (y+1)%100)
}

func normRet(s string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(s))
}

// gspTrack: returns filed for the client in a financial year.
func (a *App) gspTrack(c *Client, fy, month string) ([]portalFiled, error) {
	var list []map[string]any
	var err error
	var pt string
	rt := a.route("track") // 1.38.0: the provider chosen for filing status
	if rt == "whitebooks" || rt == "perione" {
		list, err = a.wbTrackW(map[string]string{"whitebooks": "wb", "perione": "po"}[rt], c.GSTIN, fy)
	} else if rt == "gstzen" {
		list, err = a.znTrack(c.GSTIN, fy)
	} else if rt == "taxpro" {
		var cr tpCred
		if cr, err = a.tpCreds(); err == nil {
			var m map[string]any
			if m, err = tpPublic(cr, "track", "", c.GSTIN, tpFY(fy)); err == nil {
				list = jarr(inner(m)["EFiledlist"])
				if list == nil {
					list = jarr(m["EFiledlist"])
				}
			} else {
				var ge *gspError
				if errors.As(err, &ge) && (ge.Code == "RET11416" || strings.Contains(strings.ToLower(ge.Msg), "no record")) {
					err, list = nil, nil
				}
			}
		}
	} else if rt == "" && a.wbOn() {
		list, err = a.wbTrack(c.GSTIN, fy)
	} else if pt, err = a.gspPlatform(false); err == nil {
		var d map[string]any
		d, err = a.gspRaw("POST", "/gst/compliance/public/gstrs/track?financial_year="+url.QueryEscape(fy), pt, nil, map[string]string{"gstin": c.GSTIN})
		if err == nil {
			list = jarr(inner(d)["EFiledlist"])
		} else {
			var ge *gspError
			if errors.As(err, &ge) && (ge.Code == "RET11416" || strings.Contains(strings.ToLower(ge.Msg), "no record")) {
				err, list = nil, nil
			}
		}
	}
	if err != nil && a.gspViaC(c.ID) == "taxpro" { // 1.35.2: the whole year through the client's own session (TaxPro)
		d, e2 := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/fytrack?financial_year="+url.QueryEscape(fy), nil)
		if e2 == nil {
			list, err = jarr(inner(d)["EFiledlist"]), nil
		} else {
			// 1.35.3: say both reasons – the look-up and the client's own session
			var ge *gspError
			why := e2.Error()
			if errors.As(e2, &ge) && (ge.Code == "NOSESSION" || ge.HTTP == 401) || strings.Contains(strings.ToLower(why), "sign in") || strings.Contains(strings.ToLower(why), "otp") {
				why = "the client is not signed in – press Get OTP, then read again"
			}
			env := ""
			a.st.mu.RLock()
			if a.st.GSP.TP != nil && a.st.GSP.TP.Env != "live" {
				env = " Note: TaxPro is set to SANDBOX – real clients need Environment = LIVE (Settings › TaxPro GSP)."
			}
			a.st.mu.RUnlock()
			err = fmt.Errorf("Filing status through TaxPro: look-up refused (%s); through the client's session: %s.%s", err.Error(), why, env)
		}
	}
	if err != nil && month != "" { // fall back to the taxpayer API when signed in
		y, m, _ := ymPath(month)
		if d, e2 := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/"+y+"/"+m+"/track", nil); e2 == nil {
			list, err = jarr(inner(d)["EFiledlist"]), nil
		}
	}
	if err != nil {
		return nil, err
	}
	var out []portalFiled
	for _, x := range list {
		rp := jstr(x, "ret_prd")
		if len(rp) != 6 {
			continue
		}
		f := portalFiled{Ret: normRet(jstr(x, "rtntype")), Month: rp[2:] + "-" + rp[:2], ARN: jstr(x, "arn"), Date: ddmmyyyyToISO(jstr(x, "dof")),
			Mode: jstr(x, "mof"), Status: jstr(x, "status")}
		if strings.EqualFold(jstr(x, "valid"), "N") {
			f.Status += " (not valid)"
		}
		out = append(out, f)
	}
	return out, nil
}

// applyTracked marks returns filed on the portal (caller holds the lock). Returns how many changed.
func (s *Store) applyTracked(c *Client, list []portalFiled) int {
	n := 0
	for _, f := range list {
		if !strings.EqualFold(strings.TrimSpace(strings.Split(f.Status, " ")[0]), "filed") || strings.Contains(f.Status, "not valid") {
			continue
		}
		var R *FilRet
		rec := s.filing(c.ID, f.Month)
		switch f.Ret {
		case "GSTR1", "GSTR1IFF", "IFF":
			R = &rec.G1
		case "GSTR3B":
			R = &rec.G3
		default:
			continue
		}
		if R.Stage != "filed" || (R.ARN == "" && f.ARN != "") {
			R.Stage, R.ARN, R.FiledBy = "filed", firstNonEmpty(R.ARN, f.ARN), firstNonEmpty(R.FiledBy, "GST portal"+optS(f.Mode, " · "))
			if t, err := time.Parse("2006-01-02", f.Date); err == nil && R.FiledAt == 0 { // noon IST of the filing date
				t = t.Add(6*time.Hour + 30*time.Minute)
				R.FiledAt = t.UnixMilli()
			}
			if R.FiledAt == 0 {
				R.FiledAt = now()
			}
			rec.log("GST portal", map[string]string{"GSTR1": "GSTR-1", "GSTR3B": "GSTR-3B"}[f.Ret], "track", "Filed on the GST portal"+optS(f.ARN, " · ARN ")+optS(f.Date, " · "), true)
			if n := s.lockFiled(c, f.Month, map[bool]string{true: "g3", false: "g1"}[f.Ret == "GSTR3B"], R.ARN); n > 0 {
				rec.log("GST portal", map[string]string{"GSTR1": "GSTR-1", "GSTR3B": "GSTR-3B"}[f.Ret], "lock", fmt.Sprintf("%d document(s) locked (filed)", n), true)
			}
			n++
		}
		if wk := s.GstWork[c.ID+"|"+f.Month]; wk != nil {
			if f.Ret == "GSTR3B" && wk.Gstr3bFiled == "" {
				wk.Gstr3bFiled = f.Date
			} else if f.Ret != "GSTR3B" && wk.Gstr1Filed == "" {
				wk.Gstr1Filed = f.Date
			}
		}
	}
	return n
}

// POST /api/filing/track {client, month} or {all:true, month}
func (a *App) filingTrack(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month string
		All           bool
		IDs           []string
	}
	if readBody(r, &in) != nil || !validMonth(in.Month) {
		fail(w, 400, "Bad request.")
		return
	}
	var clients []*Client
	a.st.mu.RLock()
	if in.All {
		for _, c := range a.st.Clients {
			if len(c.GSTIN) == 15 && u.canClient(c.ID) {
				clients = append(clients, c)
			}
		}
	} else if len(in.IDs) > 0 {
		for _, id := range in.IDs {
			if c := a.st.Clients[id]; c != nil && len(c.GSTIN) == 15 && u.canClient(c.ID) {
				clients = append(clients, c)
			}
		}
	} else if c := a.st.Clients[in.Client]; c != nil && u.canClient(c.ID) && len(c.GSTIN) == 15 {
		clients = append(clients, c)
	}
	a.st.mu.RUnlock()
	if u.Role == "client" || len(clients) == 0 {
		fail(w, 404, "No client with a GSTIN.")
		return
	}
	sort.Slice(clients, func(i, j int) bool { return clients[i].Name < clients[j].Name })
	fy := trackFY(in.Month)
	type res struct {
		Client, Name, GSTIN, Error string
		Changed                    int
		Filed                      []portalFiled
	}
	var out []res
	changed := 0
	deadline := time.Now().Add(4 * time.Minute)
	for _, c := range clients {
		if time.Now().After(deadline) {
			out = append(out, res{Client: c.ID, Name: c.Name, GSTIN: c.GSTIN, Error: "not checked (time limit) – press again"})
			continue
		}
		list, err := a.gspTrack(c, fy, in.Month)
		rr := res{Client: c.ID, Name: c.Name, GSTIN: c.GSTIN, Filed: list}
		if err != nil {
			rr.Error = err.Error()
		} else {
			a.st.mu.Lock()
			rr.Changed = a.st.applyTracked(c, list)
			a.st.GSP.Tracked[c.ID] = now()
			a.st.mu.Unlock()
			changed += rr.Changed
		}
		out = append(out, rr)
	}
	a.st.mu.Lock()
	a.st.persist("filing")
	a.st.persist("gstwork")
	a.st.persist("gsp")
	a.st.mu.Unlock()
	if len(out) == 1 && out[0].Error != "" && len(in.IDs) == 0 {
		fail(w, 502, out[0].Error)
		return
	}
	jsonOut(w, 200, map[string]any{"fy": fy, "results": out, "changed": changed})
}

// GET /api/filing/year?client=&fy=2026 – 1.40.0: GSTR-1 / 3B of every month of a financial year (April–March)
func (a *App) filingYear(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.URL.Query().Get("client")
	y, err := strconv.Atoi(r.URL.Query().Get("fy"))
	if err != nil || y < 2017 || y > 2100 {
		t := time.Now().In(istZone())
		y = t.Year()
		if t.Month() < 4 {
			y--
		}
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[id]
	if c == nil || !u.canClient(id) || len(c.GSTIN) != 15 {
		fail(w, 404, "Client not found (or it has no GSTIN).")
		return
	}
	type mrow struct {
		Month  string
		Due    gstDue
		G1, G3 map[string]any
		Pay    *challanRec
	}
	var out []mrow
	for i := 0; i < 12; i++ {
		t := time.Date(y, time.April, 1, 0, 0, 0, 0, time.UTC).AddDate(0, i, 0)
		mo := t.Format("2006-01")
		var rec FilingRec
		if f := a.st.FL[c.ID+"|"+mo]; f != nil {
			rec = *f
		}
		d1, d3 := "", ""
		if wk := a.st.GstWork[c.ID+"|"+mo]; wk != nil {
			d1, d3 = wk.Gstr1Filed, wk.Gstr3bFiled
		}
		v := func(R FilRet, wkDate string) map[string]any {
			return map[string]any{"stage": R.Stage, "arn": R.ARN, "filedAt": R.FiledAt, "by": R.FiledBy, "date": wkDate}
		}
		out = append(out, mrow{mo, dueFor(c, mo), v(rec.G1, d1), v(rec.G3, d3), rec.Pay})
	}
	jsonOut(w, 200, map[string]any{"fy": fmt.Sprintf("%d-%02d", y, (y+1)%100), "fyStart": y, "months": out, "tracked": a.st.GSP.Tracked[c.ID],
		"today": time.Now().In(istZone()).Format("2006-01-02")})
}

// GET /api/filing/status?month= – GSTR-1 / 3B status of every client for the month
func (a *App) filingStatusAll(w http.ResponseWriter, r *http.Request, u *User) {
	month := r.URL.Query().Get("month")
	if !validMonth(month) {
		month = time.Now().AddDate(0, -1, 0).Format("2006-01")
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type row struct {
		ID, Name, GSTIN string
		G1, G3          map[string]any
		Tracked         int64
		Session         bool
		Due             gstDue
		Handler         string
		Notices         int
		Pay             *challanRec
		// 1.37.0: how long the GST API sign-in is valid, and the notice counts
		TokenExp, SessionExp int64
		NtNew, NtDue, NtLate int
		// 1.40.0: what the Home page and the GST dashboard show for each client
		Legal, Phone, Email string
		PortalGst           bool // GST portal user name and password saved (Portal login)
	}
	nopen, nnew, ndue, nlate := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	today := time.Now().In(istZone()).Format("2006-01-02")
	soon := time.Now().In(istZone()).AddDate(0, 0, 7).Format("2006-01-02")
	for _, n := range a.st.NT.Notices {
		if n.Status == "new" || n.Status == "open" {
			nopen[n.ClientID]++
			if n.Status == "new" {
				nnew[n.ClientID]++
			}
			if n.Due != "" && n.Due < today {
				nlate[n.ClientID]++
			} else if n.Due != "" && n.Due <= soon {
				ndue[n.ClientID]++
			}
		}
	}
	view := func(R FilRet, wkDate string) map[string]any {
		return map[string]any{"stage": R.Stage, "arn": R.ARN, "filedAt": R.FiledAt, "by": R.FiledBy, "date": wkDate}
	}
	var out []row
	for _, c := range a.st.Clients {
		if len(c.GSTIN) != 15 || !u.canClient(c.ID) {
			continue
		}
		var rec FilingRec
		if f := a.st.FL[c.ID+"|"+month]; f != nil {
			rec = *f
		}
		d1, d3 := "", ""
		if wk := a.st.GstWork[c.ID+"|"+month]; wk != nil {
			d1, d3 = wk.Gstr1Filed, wk.Gstr3bFiled
		}
		s := a.st.GSP.Sessions[c.ID]
		h := ""
		if c.Biz != nil {
			h = c.Biz.Handler
		}
		var te, se int64
		if s != nil && s.TokenEnc != "" {
			te, se = s.TokenExp, s.SessionExp
		}
		out = append(out, row{c.ID, c.Name, c.GSTIN, view(rec.G1, d1), view(rec.G3, d3), a.st.GSP.Tracked[c.ID], s != nil && s.TokenEnc != "" && s.TokenExp > now(),
			dueFor(c, month), h, nopen[c.ID], rec.Pay, te, se, nnew[c.ID], ndue[c.ID], nlate[c.ID],
			c.LegalName, c.Phone, c.Email, c.Portal.GstUser != "" && c.Portal.GstPassEnc != ""})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	d1, d3 := dueDates(month)
	users := map[string]string{}
	for _, x := range a.st.Users {
		if x.Role != "client" {
			users[x.ID] = x.Name
		}
	}
	jsonOut(w, 200, map[string]any{"month": month, "rows": out, "due1": d1, "due3": d3, "keys": a.st.gspKeysOK(), "public": a.st.publicReady(), "via": a.st.publicVia(), "env": firstNonEmpty(a.st.GSP.Env, "test"), "users": users, "today": time.Now().In(istZone()).Format("2006-01-02")})
}

/* ---------------- GSTR-2B documents from an uploaded file ---------------- */

// g2bDocsExcel: invoice-level rows of the portal's GSTR-2B Excel (sheets B2B and B2B-CDNR).
func g2bDocsExcel(data []byte) []g2bInv {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	var out []g2bInv
	for _, n := range xlsxSheetNames(data) {
		ln := norm(n)
		kind := ""
		switch ln {
		case "b2b":
			kind = "INV"
		case "b2b-cdnr":
			kind = "CN"
		default:
			continue
		}
		t, err := readXLSXSheet(data, n)
		if err != nil {
			continue
		}
		col := map[string]int{}
		hdr := -1
		for i := 0; i < len(t) && i < 12; i++ {
			for j, c := range t[i] {
				h := norm(c)
				set := func(k string) {
					if _, ok := col[k]; !ok {
						col[k] = j
					}
				}
				switch {
				case strings.Contains(h, "gstin of supplier"):
					set("g")
				case strings.Contains(h, "trade/legal name") || strings.Contains(h, "trade name"):
					set("n")
				case strings.HasPrefix(h, "invoice number") || strings.HasPrefix(h, "note number"):
					set("no")
				case strings.HasPrefix(h, "invoice date") || strings.HasPrefix(h, "note date"):
					set("dt")
				case strings.HasPrefix(h, "invoice value") || strings.HasPrefix(h, "note value"):
					set("val")
				case strings.HasPrefix(h, "taxable value"):
					set("tv")
				case strings.HasPrefix(h, "integrated tax"):
					set("i")
					hdr = i
				case strings.HasPrefix(h, "central tax"):
					set("c")
				case strings.HasPrefix(h, "state/ut tax"), strings.HasPrefix(h, "state tax"):
					set("s")
				case strings.HasPrefix(h, "cess"):
					set("x")
				case strings.Contains(h, "itc availability"):
					set("av")
				case strings.Contains(h, "reverse charge"):
					set("rc")
				case strings.HasPrefix(h, "note type"):
					set("nt")
				}
			}
		}
		if hdr < 0 || col["g"] == col["i"] {
			continue
		}
		for _, r := range t[hdr+1:] {
			g := func(k string) string {
				if i, ok := col[k]; ok && i < len(r) {
					return strings.TrimSpace(r[i])
				}
				return ""
			}
			gst := strings.ToUpper(g("g"))
			if len(gst) != 15 {
				continue
			}
			k := kind
			if kind == "CN" && strings.Contains(strings.ToLower(g("nt")), "debit") {
				k = "DN"
			}
			d := g("dt")
			if f, err := strconv.ParseFloat(d, 64); err == nil && f > 20000 { // Excel serial date
				d = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(f)).Format("2006-01-02")
			} else {
				d = ddmmyyyyToISO(d)
			}
			av := "Y"
			if strings.EqualFold(g("av"), "No") {
				av = "N"
			}
			rv := "N"
			if strings.EqualFold(g("rc"), "Yes") {
				rv = "Y"
			}
			out = append(out, g2bInv{CTIN: gst, Name: g("n"), Kind: k, No: g("no"), Date: d, Val: r2(xlNum(g("val"))), Txval: r2(xlNum(g("tv"))),
				Tax: tax4{r2(xlNum(g("i"))), r2(xlNum(g("c"))), r2(xlNum(g("s"))), r2(xlNum(g("x")))}, ITCAvl: av, Rev: rv})
		}
	}
	return out
}

// g2bDocsFromFile: documents of a GSTR-2B JSON / Excel / portal ZIP.
func g2bDocsFromFile(data []byte, name string) ([]g2bInv, *g2bImport, error) {
	if len(data) > 2 && data[0] == 'P' && data[1] == 'K' && !strings.HasSuffix(strings.ToLower(name), ".xlsx") {
		if zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err == nil {
			for _, zf := range zr.File {
				ln := strings.ToLower(zf.Name)
				if strings.HasSuffix(ln, ".json") || strings.HasSuffix(ln, ".xlsx") {
					if rc, err := zf.Open(); err == nil {
						data, _ = io.ReadAll(io.LimitReader(rc, 40<<20))
						rc.Close()
						name = zf.Name
						break
					}
				}
			}
		}
	}
	if len(data) > 2 && data[0] == 'P' && data[1] == 'K' {
		g, err := g2bFromExcel(data)
		if err != nil {
			return nil, nil, err
		}
		docs := g2bDocsExcel(data)
		if len(docs) == 0 {
			return nil, nil, errors.New("no invoices found in the GSTR-2B Excel (sheets B2B / B2B-CDNR)")
		}
		return docs, g, nil
	}
	g, err := g2bFromJSON(data)
	if err != nil {
		return nil, nil, err
	}
	var root map[string]any
	json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &root)
	m := root
	for i := 0; i < 3; i++ { // data / data.data
		if d, ok := m["data"].(map[string]any); ok && m["docdata"] == nil {
			m = d
		}
	}
	dd, _ := m["docdata"].(map[string]any)
	return g2bDocs(dd), g, nil
}

// POST /api/filing/g2bupload (multipart: client, month, file) – GSTR-2B JSON / Excel from the portal
func (a *App) filingG2BUpload(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 40<<20)
	if err := r.ParseMultipartForm(40 << 20); err != nil {
		fail(w, 400, "The file is too large.")
		return
	}
	month := r.FormValue("month")
	c := a.filingClient(w, u, r.FormValue("client"), month)
	if c == nil {
		return
	}
	file, fh, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Choose the file.")
		return
	}
	data, _ := io.ReadAll(io.LimitReader(file, 40<<20))
	file.Close()
	docs, g, err := g2bDocsFromFile(data, fh.Filename)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	g.File, g.At, g.By = fh.Filename, now(), u.Name
	a.st.mu.Lock()
	a.st.setG2B(c, month, g, docs, u.Name)
	f := a.st.filing(c.ID, month)
	a.st.mu.Unlock()
	a.audit(r, u, "gst.2b", c.Name, month+" GSTR-2B uploaded "+fh.Filename)
	jsonOut(w, 200, map[string]any{"rec": f.view(), "g2b": g})
}

// setG2B: the month's ITC from GSTR-2B and a fresh reconciliation (caller holds the lock).
func (s *Store) setG2B(c *Client, month string, g *g2bImport, docs []g2bInv, by string) {
	wk, _ := s.gstWork(c.ID, month)
	wk.G2B, wk.ITCOverride, wk.ITC = g, true, g.Tax
	wk.UpdatedBy, wk.UpdatedAt = by, now()
	s.GstWork[c.ID+"|"+month] = wk
	f := s.filing(c.ID, month)
	f.B2B, f.B2BAt, f.B2BBy = docs, now(), by
	f.Recon = (&App{st: s}).reconcile(c, month, docs)
	f.Recon.At, f.Recon.By = now(), by
	f.log(by, "GSTR-2B", "load", fmt.Sprintf("%d documents (%s), ITC Rs %s", len(docs), firstNonEmpty(g.File, g.Kind), inrFmt(g.Tax.sum())), true)
	s.persist("gstwork")
	s.persist("filing")
}

/* ---------------- connection test ---------------- */

// POST /api/gsp/test {client, month}
func (a *App) gspTest(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Month string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	type step struct {
		Step, Result string
		OK           bool
	}
	var out []step
	add := func(s, res string, ok bool) { out = append(out, step{s, res, ok}) }
	a.st.mu.RLock()
	env, hasKeys := a.st.gspEnvCL(in.Client), a.st.gspKeysCL(in.Client)
	c := a.st.Clients[in.Client]
	a.st.mu.RUnlock()
	viaTP := a.gspViaC(in.Client) == "taxpro"
	if viaTP {
		add("Provider", "TaxPro GSP (ASP account of the firm) – "+map[string]string{"test": "SANDBOX: gstsandbox.charteredinfo.com, test GSTINs only (test OTP 575757)", "live": "LIVE: gstapi.charteredinfo.com (real GST portal)"}[env], true)
	} else {
		add("Environment", map[string]string{"test": "TEST – test-api.sandbox.co.in. Works only with the sandbox test GSTINs / usernames that Sandbox gives you; real clients need LIVE keys.", "live": "LIVE – api.sandbox.co.in (real GST portal)"}[env], true)
	}
	if a.wbOn() { // public lookups (filing status, GSTIN, preference) go through WhiteBooks
		g := ""
		if c != nil && u.canClient(c.ID) {
			g = c.GSTIN
		}
		for _, s := range a.wbTest(g) {
			add("WhiteBooks · "+s.Step, s.Result, s.OK)
		}
	}
	if !hasKeys {
		add("Sandbox API keys (OTP & filing)", "Not saved – Settings › GST filing (GSP & AI). Needed only for OTP sign-in and filing.", false)
		jsonOut(w, 200, map[string]any{"steps": out})
		return
	}
	if key, _, err := a.gspKeys(); err == nil {
		kind := "unknown type"
		switch {
		case strings.HasPrefix(key, "key_live"):
			kind = "live key"
		case strings.HasPrefix(key, "key_test"):
			kind = "test key"
		}
		ok := !(kind == "live key" && env == "test") && !(kind == "test key" && env == "live")
		msg := kind + " (" + key[:min(len(key), 12)] + "…)"
		if !ok {
			msg += " – does not match the environment; change the environment in Settings"
		}
		add("API key", msg, ok)
	}
	if viaTP {
		if cr, err := a.tpCreds(); err != nil {
			add("TaxPro account", err.Error(), false)
			jsonOut(w, 200, map[string]any{"steps": out})
			return
		} else if bal, err := tpBalance(cr, "gst"); err != nil {
			add("TaxPro account", err.Error(), false)
			jsonOut(w, 200, map[string]any{"steps": out})
			return
		} else {
			add("TaxPro account", "accepted – API credit: "+firstNonEmpty(tpBalText(bal), "not shown"), true)
		}
	} else if _, err := a.gspPlatform(true); err != nil {
		add("Sign-in to the GSP", err.Error(), false)
		jsonOut(w, 200, map[string]any{"steps": out})
		return
	}
	if !viaTP {
		add("Sign-in to the GSP", "OK", true)
	}
	if c == nil || len(c.GSTIN) != 15 || !u.canClient(c.ID) {
		jsonOut(w, 200, map[string]any{"steps": out})
		return
	}
	month := in.Month
	if !validMonth(month) {
		month = time.Now().AddDate(0, -1, 0).Format("2006-01")
	}
	if a.wbOn() {
		// already checked above through WhiteBooks
	} else if list, err := a.gspTrack(c, trackFY(month), ""); err != nil {
		add("Filing status of "+c.GSTIN+" (no OTP needed)", err.Error(), false)
	} else {
		add("Filing status of "+c.GSTIN+" (no OTP needed)", fmt.Sprintf("OK – %d return(s) filed in %s", len(list), trackFY(month)), true)
	}
	a.st.mu.RLock()
	st := a.st.gspStatusOf(c.ID)
	a.st.mu.RUnlock()
	if st["active"] != true {
		add("Taxpayer session (OTP)", "Not signed in – Get OTP on the GST filing page. The client must have API access enabled on the GST portal.", false)
	} else {
		y, m, _ := ymPath(month)
		if _, err := a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/gstrs/"+y+"/"+m+"/track", nil); err != nil {
			add("Taxpayer session (OTP)", err.Error(), false)
		} else {
			add("Taxpayer session (OTP)", "OK – signed in as "+fmt.Sprint(st["username"]), true)
		}
	}
	jsonOut(w, 200, map[string]any{"steps": out})
}

/* ---------------- GSTR-2B invoices -> purchase book ---------------- */

const from2B = "From GSTR-2B"

// splitRate: one or two lines at standard GST rates that give the invoice's taxable value and tax.
func splitRate(txval, tax float64) [][2]float64 { // {rate, taxable}
	if txval <= 0 {
		return nil
	}
	eff := tax / txval * 100
	std := []float64{0, 5, 12, 18, 28}
	for _, r := range std {
		if math.Abs(eff-r) < 0.06 {
			return [][2]float64{{r, txval}}
		}
	}
	lo, hi := 0.0, 28.0
	for _, r := range std {
		if r <= eff {
			lo = r
		}
		if r >= eff && hi == 28 && r != 0 {
			hi = r
			break
		}
	}
	if eff > 28 || hi == lo {
		return [][2]float64{{math.Round(eff*100) / 100, txval}}
	}
	// lo*a + hi*b = tax*100, a + b = txval
	b := (tax*100 - lo*txval) / (hi - lo)
	b = math.Round(b*100) / 100
	return [][2]float64{{lo, r2(txval - b)}, {hi, b}}
}

// POST /api/filing/b2bimport {client, month, keys:["ctin|no",...]} – adds GSTR-2B invoices missing in the books as purchases
func (a *App) filingB2BImport(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month string
		Keys          []string
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	want := map[string]bool{}
	for _, k := range in.Keys {
		want[k] = true
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	f := a.st.filing(c.ID, in.Month)
	if len(f.B2B) == 0 {
		fail(w, 400, "Load the GSTR-2B first.")
		return
	}
	have := map[string]bool{}
	for _, v := range a.st.Vouchers {
		if v.ClientID == c.ID && v.Type == "PUR" && v.Status != "cancelled" {
			have[strings.ToUpper(v.BillTo.GSTIN)+"|"+invKey(firstNonEmpty(v.SupplierInvNo, v.No))] = true
		}
	}
	t, _ := time.Parse("2006-01", in.Month)
	monthEnd := t.AddDate(0, 1, -1).Format("2006-01-02")
	added, skipped := 0, 0
	for _, d := range f.B2B {
		if d.Kind != "INV" || (len(want) > 0 && !want[d.CTIN+"|"+d.No]) {
			continue
		}
		if have[strings.ToUpper(d.CTIN)+"|"+invKey(d.No)] {
			skipped++
			continue
		}
		date := monthEnd
		if strings.HasPrefix(d.Date, in.Month) {
			date = d.Date
		}
		v := &Voucher{ClientID: c.ID, Type: "PUR", Date: date, No: a.st.nextNumber(c, "PUR", date), SupplierInvNo: d.No, SupplierInvDate: d.Date,
			BillTo: Address{Name: firstNonEmpty(d.Name, d.CTIN), GSTIN: d.CTIN, StateCode: d.CTIN[:2]}, POS: c.StateCode(), ReverseCharge: strings.EqualFold(d.Rev, "Y"),
			ITC: map[bool]string{true: "Ineligible", false: "Inputs"}[strings.EqualFold(d.ITCAvl, "N")], DispatchSame: true, ShipSame: true, OtherRefs: from2B}
		for _, x := range splitRate(d.Txval, d.Tax.sum()-d.Tax[3]) {
			v.Lines = append(v.Lines, &Line{Desc: "Purchases as per GSTR-2B", Qty: 1, Rate: x[1], GSTRate: x[0], IsService: false, UQC: "OTH"})
		}
		if len(v.Lines) == 0 {
			skipped++
			continue
		}
		compute(v, c)
		v.ID, v.Status, v.CreatedBy, v.CreatedAt, v.UpdatedBy, v.UpdatedAt = rid(10), "active", u.Name, now(), u.Name, now()
		a.st.Vouchers[v.ID] = v
		have[strings.ToUpper(d.CTIN)+"|"+invKey(d.No)] = true
		added++
	}
	a.st.persist("vouchers")
	f.Recon = a.reconcile(c, in.Month, f.B2B)
	f.Recon.At, f.Recon.By = now(), u.Name
	f.log(u.Name, "GSTR-2B", "import", fmt.Sprintf("%d GSTR-2B invoice(s) added to the purchase book", added), true)
	a.st.persist("filing")
	a.audit(r, u, "gst.2b", c.Name, fmt.Sprintf("%s: %d 2B invoice(s) added as purchases", in.Month, added))
	jsonOut(w, 200, map[string]any{"rec": f.view(), "added": added, "skipped": skipped})
}
