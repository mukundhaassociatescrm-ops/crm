package main

// 1.38.0 – five GST Suvidha Providers and the work each one does, plus the GSTZen adapter.
//
// Providers: sandbox (Quicko) · whitebooks · taxpro · gstzen · perione.
// Work ("services"):  verify = GSTIN look-up / profile · track = filing status (GSTR-1 / 3B) · otp = GST sign-in,
// downloads and ledgers · einv = e-Invoice (IRN) · ewb = e-Way Bill · notice = notices & orders.
// GSP.Route[service] = provider. An empty route keeps the old behaviour (WhiteBooks if on, else Sandbox / TaxPro).
//
// GSTZen (my.gstzen.in, CloudZen Software Labs) – one host for test and live; the API key decides.
//   Token header (the API key from the GSTZen profile page):
//     POST /api/gstin-validator/                          {gstin}                       -> company_details
//     POST /api/vendor-return-filing-status/              {gstin, period:"Yearly", year} -> data[].financial_years
//     POST /~gstzen/a/post-einvoice-data/einvoice-json/   NIC e-invoice JSON 1.1          -> Irn, AckNo, SignedQRCode …
//     POST /~gstzen/a/post-einvoice-data/einvoice-json/cancel/
//     POST /~gstzen/a/ewbapi/generate/   (+ header gstin) NIC e-way bill JSON             -> ewayBillNo, validUpto …
//     POST /~gstzen/a/ewbapi/cancel/     (+ header gstin) {ewbNo, cancelRsnCode, cancelRmrk}
//   Bearer JWT (POST /accounts/api/login/token/ form username + password; valid 24 h):
//     POST /api/gstn-generate-otp/       {gstin, username}  – the GST portal OTP of the client
//     POST /api/gstn-establish-session/  {gstin, otp}
//     POST /api/notices/get-list/        {gstin}            -> message = GST portal answer {notices:[…]}
//     POST /api/notices/get-detail/      {gstin, ref_id}
//     POST /api/notices/get-document/    {gstin, doc_id, form_typ}
// e-Invoice / e-Way Bill credentials of each GSTIN are kept in the GSTZen account (GSTZen › GSTIN › credentials);
// Billing sends no NIC password to GSTZen.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var gspSvcs = []string{"verify", "track", "otp", "einv", "ewb", "notice"}

var gspSupports = map[string][]string{
	"sandbox":    {"verify", "track", "otp", "einv", "ewb", "notice"},
	"whitebooks": {"verify", "track", "einv", "ewb"},
	"taxpro":     {"verify", "track", "otp", "einv", "ewb", "notice"},
	"gstzen":     {"verify", "track", "einv", "ewb", "notice"},
	"perione":    {"verify", "track", "einv", "ewb"},
}

var gspProvNames = map[string]string{"sandbox": "Sandbox (Quicko)", "whitebooks": "WhiteBooks", "taxpro": "TaxPro GSP", "gstzen": "GSTZen", "perione": "PeriOne"}

func gspSupportsSvc(prov, svc string) bool {
	for _, x := range gspSupports[prov] {
		if x == svc {
			return true
		}
	}
	return false
}

// provReadyL: keys of the provider are saved and it is not switched off. Lock held by caller.
func (s *Store) provReadyL(p string) bool {
	g := s.GSP
	switch p {
	case "sandbox":
		return g.KeyEnc != "" && g.SecretEnc != "" && !g.SbxOff
	case "whitebooks":
		return g.WB.ready()
	case "perione":
		return g.PO.ready()
	case "taxpro":
		return g.TP.ready()
	case "gstzen":
		return g.ZN.ready()
	}
	return false
}

// routeL: the provider chosen for a work, when it is ready; "" = the old automatic choice. Lock held by caller.
func (s *Store) routeL(svc string) string {
	if svc == "otp" {
		return "" // decided by GSP.Provider / SbxOff (gspViaL)
	}
	p := s.GSP.Route[svc]
	if p != "" && s.provReadyL(p) && gspSupportsSvc(p, svc) {
		return p
	}
	return ""
}

func (a *App) route(svc string) string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.routeL(svc)
}

// routeView: what each work goes through now (for the settings page). Lock held by caller.
func (s *Store) routeView() map[string]string {
	out := map[string]string{}
	for _, svc := range gspSvcs {
		p := s.routeL(svc)
		if p == "" {
			switch svc {
			case "otp":
				p = s.gspViaL()
			case "verify", "track":
				switch {
				case s.GSP.WB.ready():
					p = "whitebooks"
				case !s.GSP.SbxOff && s.GSP.KeyEnc != "":
					p = "sandbox"
				case s.GSP.TP.ready():
					p = "taxpro"
				}
			case "einv", "ewb":
				if s.GSP.Doc != nil {
					p = s.GSP.Doc.Provider
				}
			case "notice":
				p = s.gspViaL()
			}
		}
		out[svc] = p
	}
	return out
}

// POST /api/gsp/route {svc, prov} (admin) – one work to one provider. prov "" = automatic.
func (a *App) gspRoute(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Svc, Prov string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	known := false
	for _, s := range gspSvcs {
		known = known || s == in.Svc
	}
	if !known || (in.Prov != "" && gspProvNames[in.Prov] == "") {
		fail(w, 400, "Unknown work or provider.")
		return
	}
	if in.Prov != "" && !gspSupportsSvc(in.Prov, in.Svc) {
		fail(w, 400, gspProvNames[in.Prov]+" does not offer this work.")
		return
	}
	a.st.mu.Lock()
	g := &a.st.GSP
	if in.Prov != "" && !a.st.provReadyL(in.Prov) && !(in.Prov == "sandbox" && g.KeyEnc != "") {
		a.st.mu.Unlock()
		fail(w, 400, "Save the "+gspProvNames[in.Prov]+" keys first (its card below).")
		return
	}
	signOut := false
	if in.Svc == "otp" {
		was := a.st.gspViaL()
		switch in.Prov {
		case "taxpro":
			g.Provider = "taxpro"
		case "sandbox", "":
			g.Provider, g.SbxOff = "", false
		}
		signOut = was != a.st.gspViaL()
	} else {
		if g.Route == nil {
			g.Route = map[string]string{}
		}
		if in.Prov == "" {
			delete(g.Route, in.Svc)
		} else {
			g.Route[in.Svc] = in.Prov
		}
		if (in.Svc == "einv" || in.Svc == "ewb") && in.Prov != "" && in.Prov != "gstzen" {
			if g.Doc == nil {
				g.Doc = &docAPIConf{}
			}
			if g.Doc.Provider == "" { // switch the e-invoice / e-way bill feature on
				g.Doc.Provider = in.Prov
			}
		}
		if (in.Svc == "einv" || in.Svc == "ewb") && in.Prov == "gstzen" && g.Doc == nil {
			g.Doc = &docAPIConf{Provider: "gstzen"}
		}
	}
	g.Updated, g.UpdatedBy = now(), u.Name
	a.st.persist("gsp")
	view := a.st.routeView()
	a.st.mu.Unlock()
	if signOut {
		gspTok.Lock()
		gspTok.tok = ""
		gspTok.Unlock()
	}
	a.audit(r, u, "gsp.route", in.Svc, firstNonEmpty(gspProvNames[in.Prov], "automatic"))
	jsonOut(w, 200, map[string]any{"ok": true, "route": view, "signOut": signOut})
}

/* ---------------- GSTZen ---------------- */

type znConf struct {
	TokenEnc  string `json:"tokenEnc,omitempty"` // API key (Token header)
	User      string `json:"user,omitempty"`     // GSTZen login e-mail (JWT – notices, OTP)
	PassEnc   string `json:"passEnc,omitempty"`
	Off       bool   `json:"off,omitempty"`
	Calls     int64  `json:"calls"`
	CallsFrom int64  `json:"callsFrom"`
	LastErr   string `json:"lastErr,omitempty"`
	LastErrAt int64  `json:"lastErrAt,omitempty"`
	Updated   int64  `json:"updated"`
	UpdatedBy string `json:"updatedBy"`
}

func (z *znConf) ready() bool { return z != nil && !z.Off && z.TokenEnc != "" }

func znBase() string {
	if b := os.Getenv("MB_ZN_BASE"); b != "" {
		return strings.TrimRight(b, "/")
	}
	return "https://my.gstzen.in"
}

var znHTTP = &http.Client{Timeout: 60 * time.Second}

var znJWT = struct {
	sync.Mutex
	tok string
	exp time.Time
	who string
}{}

func (s *Store) znStatus() map[string]any {
	z := s.GSP.ZN
	if z == nil {
		return map[string]any{"keys": false}
	}
	return map[string]any{"keys": z.TokenEnc != "", "on": z.ready(), "off": z.Off, "user": z.User, "pass": z.PassEnc != "",
		"calls": z.Calls, "callsFrom": z.CallsFrom, "lastErr": z.LastErr, "lastErrAt": z.LastErrAt, "updated": z.Updated, "updatedBy": z.UpdatedBy}
}

// znDo: one call. auth "token" (API key) or "jwt". Returns the answer map; status 0 / HTTP error -> gspError.
func (a *App) znDo(path string, body any, auth string, hdr map[string]string) (map[string]any, error) {
	a.st.mu.RLock()
	var z znConf
	if a.st.GSP.ZN != nil {
		z = *a.st.GSP.ZN
	}
	a.st.mu.RUnlock()
	if !z.ready() {
		return nil, errors.New("GSTZen API key is not set – admin: Settings › GST filing › GSTZen.")
	}
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", znBase()+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json")
	if auth == "jwt" {
		tok, err := a.znLogin(z, false)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	} else {
		key, err := openText(z.TokenEnc)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Token", key)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	a.znCount()
	res, err := znHTTP.Do(req)
	if err != nil {
		return nil, a.znFail(&gspError{Code: "ZNNET", Msg: "GSTZen not reachable: " + trunc(err.Error(), 160)})
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 30<<20))
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil, a.znFail(&gspError{HTTP: res.StatusCode, Msg: fmt.Sprintf("GSTZen answered %d: %s", res.StatusCode, trunc(strings.TrimSpace(string(raw)), 200))})
	}
	if res.StatusCode == 401 && auth == "jwt" {
		znJWT.Lock()
		znJWT.tok = ""
		znJWT.Unlock()
	}
	if st, has := m["status"]; (has && str(st) == "0") || res.StatusCode >= 400 {
		msg := firstNonEmpty(str(m["message"]), str(m["detail"]), fmt.Sprintf("GSTZen answered %d", res.StatusCode))
		ge := &gspError{HTTP: res.StatusCode, Msg: msg}
		if strings.Contains(strings.ToLower(msg), "session to gstn is not established") || strings.Contains(strings.ToLower(msg), "session") && strings.Contains(strings.ToLower(msg), "not") {
			ge.Code = "ZNSESSION"
			ge.Msg = "GSTZen has no GST portal session for this client – send the OTP through GSTZen and enter it (" + msg + ")"
			return nil, ge
		}
		if strings.Contains(strings.ToLower(msg), "no record") {
			return nil, ge
		}
		return nil, a.znFail(ge)
	}
	return m, nil
}

func (a *App) znLogin(z znConf, fresh bool) (string, error) {
	znJWT.Lock()
	defer znJWT.Unlock()
	if !fresh && znJWT.tok != "" && znJWT.who == z.User && time.Now().Before(znJWT.exp) {
		return znJWT.tok, nil
	}
	if z.User == "" || z.PassEnc == "" {
		return "", errors.New("GSTZen login e-mail and password are not saved – needed for notices and the GST OTP through GSTZen (Settings › GST filing › GSTZen).")
	}
	pass, err := openText(z.PassEnc)
	if err != nil {
		return "", err
	}
	form := url.Values{"username": {z.User}, "password": {pass}}
	res, err := znHTTP.Post(znBase()+"/accounts/api/login/token/", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("GSTZen not reachable: " + trunc(err.Error(), 160))
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var m map[string]any
	json.Unmarshal(raw, &m)
	tok := str(m["access"])
	if tok == "" {
		return "", errors.New("GSTZen login refused: " + firstNonEmpty(str(m["detail"]), trunc(string(raw), 160)))
	}
	znJWT.tok, znJWT.exp, znJWT.who = tok, time.Now().Add(23*time.Hour), z.User
	return tok, nil
}

func (a *App) znCount() {
	a.st.mu.Lock()
	if z := a.st.GSP.ZN; z != nil {
		if z.CallsFrom == 0 {
			z.CallsFrom = now()
		}
		z.Calls++
	}
	a.st.mu.Unlock()
}

func (a *App) znFail(e *gspError) error {
	a.st.mu.Lock()
	if z := a.st.GSP.ZN; z != nil {
		z.LastErr, z.LastErrAt = e.Error(), now()
	}
	a.st.mu.Unlock()
	return e
}

// znProfile: GSTIN validator -> the same GstProfile the other providers give.
func (a *App) znProfile(gstin string) (*GstProfile, error) {
	m, err := a.znDo("/api/gstin-validator/", map[string]string{"gstin": gstin}, "token", nil)
	if err != nil {
		return nil, err
	}
	if v, ok := m["valid"].(bool); ok && !v {
		return nil, fmt.Errorf("%s is not a valid GSTIN (GSTZen)", gstin)
	}
	cd, _ := m["company_details"].(map[string]any)
	if cd == nil {
		return nil, fmt.Errorf("No record found for %s in the GST database", gstin)
	}
	p := &GstProfile{Legal: jstr(cd, "legal_name"), Trade: jstr(cd, "trade_name"), Status: jstr(cd, "company_status"),
		RegDate: znISO(jstr(cd, "registration_date")), CancelDate: znISO(firstNonEmpty(jstr(cd, "cancellation_date"), jstr(cd, "cxdt"))),
		Constitution: jstr(cd, "ctb"), Type: jstr(cd, "gst_type"), EInvoice: jstr(cd, "einvoice_status"),
		CentreJur: jstr(cd, "ctj"), StateJur: jstr(cd, "stj"), LastUpdated: znISO(jstr(cd, "lstupddt")), SyncedAt: now()}
	if arr, ok := cd["nba"].([]any); ok {
		for _, v := range arr {
			p.Nature = append(p.Nature, fmt.Sprint(v))
		}
	}
	addr := func(x map[string]any) Address {
		ad := Address{Addr1: trunc(joinNonEmpty(", ", jstr(x, "addr1"), jstr(x, "floor_number"), jstr(x, "building_name")), 100),
			Addr2: trunc(joinNonEmpty(", ", jstr(x, "addr2"), jstr(x, "street"), jstr(x, "locality"), jstr(x, "landmark")), 100),
			City:  firstNonEmpty(jstr(x, "city"), jstr(x, "loc"), jstr(x, "district")), District: jstr(x, "district"),
			Pin: firstNonEmpty(jstr(x, "pinc"), jstr(x, "pincode"))}
		if ad.Addr1 == "" {
			ad.Addr1 = trunc(jstr(x, "addr"), 100)
		}
		ad.StateCode = gstin[:2]
		return ad
	}
	switch pr := cd["pradr"].(type) {
	case map[string]any:
		p.Addr = addr(pr)
	case []any:
		if len(pr) > 0 {
			if x, ok := pr[0].(map[string]any); ok {
				p.Addr = addr(x)
			}
		}
	}
	for _, x := range jarr(cd["adadr"]) {
		if aa := addr(x); aa.Addr1 != "" || aa.City != "" {
			p.Places = append(p.Places, aa)
		}
	}
	return p, nil
}

// znISO: "2017-07-01" or "01/07/2017" -> "2017-07-01"
func znISO(d string) string {
	d = strings.TrimSpace(d)
	if len(d) >= 10 && d[4] == '-' {
		return d[:10]
	}
	return ddmmyyyyToISO(d)
}

// znTrack: filing status of a financial year ("FY 2026-27" / "2026-27") in the GSTN EFiledlist shape.
func (a *App) znTrack(gstin, fy string) ([]map[string]any, error) {
	f := tpFY(fy)
	y, _ := strconv.Atoi(f[:min(4, len(f))])
	if y < 2017 {
		return nil, errors.New("Financial year not understood: " + fy)
	}
	m, err := a.znDo("/api/vendor-return-filing-status/", map[string]any{"gstin": gstin, "period": "Yearly", "year": y + 1}, "token", nil)
	if err != nil {
		var ge *gspError
		if errors.As(err, &ge) && isNoRecord(ge) {
			return nil, nil
		}
		return nil, err
	}
	var out []map[string]any
	for _, d := range jarr(m["data"]) {
		fys, _ := d["financial_years"].(map[string]any)
		for _, v := range fys {
			yr, _ := v.(map[string]any)
			for k, lv := range yr {
				if !strings.HasSuffix(k, "_list") {
					continue
				}
				for _, x := range jarr(lv) {
					rp := str(x["return_period"]) // 2024-04-01
					prd := ""
					if len(rp) >= 7 {
						prd = rp[5:7] + rp[:4]
					}
					dof := str(x["date_of_filing"])
					if len(dof) == 10 && dof[4] == '-' {
						dof = dof[8:10] + "-" + dof[5:7] + "-" + dof[:4]
					}
					out = append(out, map[string]any{"rtntype": strings.ToUpper(firstNonEmpty(str(x["return_type_name"]), strings.TrimSuffix(k, "_list"))),
						"ret_prd": prd, "dof": dof, "arn": str(x["acknowledgement_number"]), "status": str(x["status"]), "mof": str(x["mode_of_filing"])})
				}
			}
		}
	}
	return out, nil
}

// znNotices: list / detail through GSTZen in the GST portal's own shape (message = portal answer).
func (a *App) znNoticeList(gstin string) (map[string]any, error) {
	m, err := a.znDo("/api/notices/get-list/", map[string]string{"gstin": gstin}, "jwt", nil)
	if err != nil {
		return nil, err
	}
	return znMsg(m), nil
}

func (a *App) znNoticeDetail(gstin, ref string) (map[string]any, error) {
	m, err := a.znDo("/api/notices/get-detail/", map[string]string{"gstin": gstin, "ref_id": ref}, "jwt", nil)
	if err != nil {
		return nil, err
	}
	return znMsg(m), nil
}

func znMsg(m map[string]any) map[string]any {
	switch x := m["message"].(type) {
	case map[string]any:
		return x
	case string:
		var mm map[string]any
		if json.Unmarshal([]byte(x), &mm) == nil {
			return mm
		}
	}
	return m
}

// POST /api/gstzen/otp {client} and {client, otp} – the GST portal session inside GSTZen (for notices).
func (a *App) znOTP(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Otp string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[in.Client]
	a.st.mu.RUnlock()
	if c == nil || !u.canClient(in.Client) || len(c.GSTIN) != 15 {
		fail(w, 404, "Client not found (or it has no GSTIN).")
		return
	}
	in.Otp = strings.TrimSpace(in.Otp)
	if in.Otp == "" {
		if c.Portal.GstUser == "" {
			fail(w, 400, "The GST portal user name of "+c.Name+" is not saved – Clients › Edit › Portal logins.")
			return
		}
		if _, err := a.znDo("/api/gstn-generate-otp/", map[string]string{"gstin": c.GSTIN, "username": c.Portal.GstUser}, "jwt", nil); err != nil {
			fail(w, 502, err.Error())
			return
		}
		a.audit(r, u, "gstzen.otp", c.Name, "OTP requested")
		jsonOut(w, 200, map[string]any{"ok": true, "msg": "OTP sent to the client's registered mobile / e-mail (through GSTZen)."})
		return
	}
	if _, err := a.znDo("/api/gstn-establish-session/", map[string]string{"gstin": c.GSTIN, "otp": in.Otp}, "jwt", nil); err != nil {
		fail(w, 502, err.Error())
		return
	}
	a.audit(r, u, "gstzen.session", c.Name, "GST portal session made in GSTZen")
	jsonOut(w, 200, map[string]any{"ok": true, "msg": "Signed in through GSTZen (valid up to 12 hours)."})
}

// POST /api/gstzen/settings (admin) {token, user, password, off, clear, test, gstin}
func (a *App) znSettings(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Token, User, Password, Gstin string
		Off, Clear, Test             bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.Token, in.User = strings.TrimSpace(in.Token), strings.ToLower(strings.TrimSpace(in.User))
	var tE, pE string
	var err error
	if in.Token != "" {
		if tE, err = sealText(in.Token); err != nil {
			fail(w, 500, err.Error())
			return
		}
	}
	if in.Password != "" {
		if pE, err = sealText(in.Password); err != nil {
			fail(w, 500, err.Error())
			return
		}
	}
	a.st.mu.Lock()
	g := &a.st.GSP
	if g.ZN == nil || in.Clear {
		g.ZN = &znConf{}
	}
	z := g.ZN
	if tE != "" {
		z.TokenEnc, z.Calls, z.CallsFrom = tE, 0, now()
	}
	if in.User != "" {
		z.User = in.User
	}
	if pE != "" {
		z.PassEnc = pE
	}
	if !in.Clear {
		z.Off = in.Off
	}
	z.LastErr, z.LastErrAt = "", 0
	z.Updated, z.UpdatedBy = now(), u.Name
	a.st.persist("gsp")
	a.st.mu.Unlock()
	znJWT.Lock()
	znJWT.tok = ""
	znJWT.Unlock()
	a.audit(r, u, "gstzen.settings", "GSTZen", fmt.Sprintf("key %v; login %v; off %v; clear %v", in.Token != "", in.Password != "", in.Off, in.Clear))
	out := map[string]any{"ok": true}
	if in.Test && !in.Clear {
		var steps []wbStep
		gs := strings.ToUpper(strings.TrimSpace(in.Gstin))
		if len(gs) != 15 {
			gs = a.officeGSTIN()
		}
		if len(gs) == 15 {
			if p, err := a.znProfile(gs); err != nil {
				steps = append(steps, wbStep{"GSTIN validator " + gs, err.Error(), false})
			} else {
				steps = append(steps, wbStep{"GSTIN validator " + gs, firstNonEmpty(p.Trade, p.Legal) + " · " + p.Status, true})
			}
			fy := trackFY(time.Now().Format("2006-01"))
			if l, err := a.znTrack(gs, fy); err != nil {
				steps = append(steps, wbStep{"Filing status " + fy, err.Error(), false})
			} else {
				steps = append(steps, wbStep{"Filing status " + fy, fmt.Sprintf("OK – %d return(s) filed", len(l)), true})
			}
		}
		a.st.mu.RLock()
		z := *a.st.GSP.ZN
		a.st.mu.RUnlock()
		if z.User != "" && z.PassEnc != "" {
			if _, err := a.znLogin(z, true); err != nil {
				steps = append(steps, wbStep{"GSTZen login (notices, OTP)", err.Error(), false})
			} else {
				steps = append(steps, wbStep{"GSTZen login (notices, OTP)", "OK", true})
			}
		}
		out["test"] = steps
	}
	a.st.mu.RLock()
	out["zn"] = a.st.znStatus()
	a.st.mu.RUnlock()
	jsonOut(w, 200, out)
}

// znDoc: e-invoice / e-way bill through GSTZen. op gen | cancel | ewbgen | ewbcancel.
func (a *App) znDoc(gstin, op string, body any) (map[string]any, error) {
	path := map[string]string{"gen": "/~gstzen/a/post-einvoice-data/einvoice-json/", "cancel": "/~gstzen/a/post-einvoice-data/einvoice-json/cancel/",
		"ewbgen": "/~gstzen/a/ewbapi/generate/", "ewbcancel": "/~gstzen/a/ewbapi/cancel/"}[op]
	var hdr map[string]string
	if strings.HasPrefix(op, "ewb") {
		hdr = map[string]string{"gstin": gstin}
	}
	if op == "cancel" { // GSTZen finds the invoice by IRN and the seller GSTIN
		if m, ok := body.(map[string]string); ok {
			bm := map[string]any{"SellerDtls": map[string]string{"Gstin": gstin}}
			for k, v := range m {
				bm[k] = v
			}
			body = bm
		}
	}
	m, err := a.znDo(path, body, "token", hdr)
	if err != nil {
		var ge *gspError
		if errors.As(err, &ge) {
			return nil, &docError{Msg: ge.Msg}
		}
		return nil, err
	}
	delete(m, "status")
	return m, nil
}
