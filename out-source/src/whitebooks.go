package main

// WhiteBooks (BVM IT Consulting Services India Pvt Ltd, a licensed GSP) – public GST APIs.
//
// When WhiteBooks keys are saved, the three no-OTP lookups go through WhiteBooks instead of Sandbox:
//
//	GET /public/search?email&gstin                  -> taxpayer profile (lgnm, tradeNam, sts, pradr …)
//	GET /public/rettrack?email&gstin&fy=2026-27     -> EFiledlist[] (filing status + ARN)
//	GET /public/pref?email&gstin&fy=2026-27         -> response[]{quarter, preference M|Q}  (headers state_cd, ip_address)
//
// Every call carries the headers client_id / client_secret and the query "email" (the e-mail registered
// with WhiteBooks – any other address gives WB_ERR_9001). Answers are HTTP 200 either way:
// {status_cd "1", data} on success, {status_cd "0", error{errorCode, errorMessage} | status_desc} on failure.
//
// Taxpayer (OTP) calls and filing stay on the Sandbox GSP in gsp.go.
//
// Sandbox: https://apisandbox.whitebooks.in   Live: https://api.whitebooks.in

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

type wbConf struct {
	Env       string `json:"env"` // sandbox | live
	Email     string `json:"email"`
	IDEnc     string `json:"idEnc"`
	SecretEnc string `json:"secretEnc"`
	Off       bool   `json:"off,omitempty"`     // keys kept but not used
	GstPath   string `json:"gstPath,omitempty"` // 1.40.1 PeriOne: base path of its GST API (e.g. /gstapi/v1.0) – not published
	Calls     int64  `json:"calls"`             // calls made since CallsFrom
	CallsFrom int64  `json:"callsFrom"`
	LastErr   string `json:"lastErr,omitempty"`
	LastErrAt int64  `json:"lastErrAt,omitempty"`
	Updated   int64  `json:"updated"`
	UpdatedBy string `json:"updatedBy"`
}

var wbHTTP = &http.Client{Timeout: 45 * time.Second}
var wbPending atomic.Int64 // calls not yet persisted

// wbOn: WhiteBooks keys are saved and switched on (caller must NOT hold the lock).
func (a *App) wbOn() bool {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.GSP.WB.ready()
}

func (w *wbConf) ready() bool {
	return w != nil && !w.Off && w.IDEnc != "" && w.SecretEnc != "" && w.Email != ""
}

// publicReady: GSTIN fetch / preference / filing-status can run (WhiteBooks or Sandbox keys). Lock held by caller.
func (s *Store) publicReady() bool {
	return s.GSP.WB.ready() || s.gspKeysOK()
}

func (s *Store) publicVia() string {
	if s.GSP.WB.ready() {
		return "WhiteBooks"
	}
	if !s.GSP.SbxOff && s.GSP.KeyEnc != "" && s.GSP.SecretEnc != "" {
		return "Sandbox"
	}
	if s.gspViaL() == "taxpro" {
		return "TaxPro GSP"
	}
	return ""
}

// 1.38.0: PeriOne (perione.in) runs the same API as WhiteBooks (same paths, headers and e-mail query) on its own
// hosts, so one code path serves both. who = "wb" (WhiteBooks) | "po" (PeriOne).
func (s *Store) wbConfOf(who string) *wbConf {
	if who == "po" {
		return s.GSP.PO
	}
	return s.GSP.WB
}

func wbName(who string) string {
	if who == "po" {
		return "PeriOne"
	}
	return "WhiteBooks"
}

func wbHost(who, env string) string {
	if who == "po" {
		if b := os.Getenv("MB_PO_BASE"); b != "" {
			return strings.TrimRight(b, "/")
		}
		if env == "live" {
			return "https://api.perione.in"
		}
		return "https://staging.perione.in"
	}
	if b := os.Getenv("MB_WB_BASE"); b != "" { // tests / a mock
		return strings.TrimRight(b, "/")
	}
	if env == "live" {
		return "https://api.whitebooks.in"
	}
	return "https://apisandbox.whitebooks.in"
}

func (a *App) wbBase() string { return a.wbBaseW("wb") }

func (a *App) wbBaseW(who string) string {
	a.st.mu.RLock()
	env := ""
	if c := a.st.wbConfOf(who); c != nil {
		env = c.Env
	}
	a.st.mu.RUnlock()
	return wbHost(who, env)
}

func wbIP() string {
	return firstNonEmpty(os.Getenv("MB_WB_IP"), "127.0.0.1")
}

// wbFY: "FY 2026-27" -> "2026-27"
func wbFY(fy string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(fy), "FY"))
}

// wbGet: one public call; returns the "data" of a successful answer.
func (a *App) wbGet(path string, q url.Values, hdr map[string]string) (any, error) {
	return a.wbGetW("wb", path, q, hdr)
}

func (a *App) wbGetW(who, path string, q url.Values, hdr map[string]string) (any, error) {
	nm := wbName(who)
	a.st.mu.RLock()
	w := a.st.wbConfOf(who)
	var cp wbConf
	if w != nil {
		cp = *w
	}
	a.st.mu.RUnlock()
	if !cp.ready() {
		return nil, errors.New(nm + " keys are not set – admin: Settings › GST filing (GSP & AI).")
	}
	id, err := openText(cp.IDEnc)
	if err != nil {
		return nil, err
	}
	sec, err := openText(cp.SecretEnc)
	if err != nil {
		return nil, err
	}
	if q == nil {
		q = url.Values{}
	}
	q.Set("email", cp.Email)
	req, err := http.NewRequest("GET", wbHost(who, cp.Env)+cp.GstPath+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("client_id", id)
	req.Header.Set("client_secret", sec)
	req.Header.Set("accept", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	a.wbCount(who)
	res, err := wbHTTP.Do(req)
	if err != nil {
		return nil, a.wbFail(who, &gspError{Msg: nm + " not reachable: " + trunc(err.Error(), 160)})
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	var env map[string]any
	if json.Unmarshal(raw, &env) != nil {
		if res.StatusCode == 404 && strings.Contains(string(raw), "Cannot GET") { // 1.40.1: the address does not exist on that server
			hint := ""
			if who == "po" {
				hint = " – PeriOne has not opened its GST API at " + wbHost(who, cp.Env) + optS(cp.GstPath, "") + path + ". PeriOne publishes only the e-Invoice and e-Way Bill addresses; ask PeriOne (hello@perione.in · 85005 02211) for the GST API base path and enter it in Settings › PeriOne › GST API path, or keep GSTIN verification and filing status on another provider."
			}
			return nil, a.wbFail(who, &gspError{HTTP: 404, Code: "NOPATH", Msg: fmt.Sprintf("%s: %s not found%s", nm, path, hint)})
		}
		return nil, a.wbFail(who, &gspError{HTTP: res.StatusCode, Msg: fmt.Sprintf(nm+" answered %d: %s", res.StatusCode, trunc(strings.TrimSpace(string(raw)), 200))})
	}
	if str(env["status_cd"]) != "1" || res.StatusCode >= 300 {
		ge := &gspError{HTTP: res.StatusCode}
		if e, ok := env["error"].(map[string]any); ok {
			ge.Code = firstNonEmpty(str(e["errorCode"]), str(e["error_cd"]))
			ge.Msg = firstNonEmpty(str(e["errorMessage"]), str(e["message"]))
		}
		sd := str(env["status_desc"])
		if ge.Code == "" && strings.HasPrefix(sd, "WB_ERR_") { // "WB_ERR_9001 : Invalid credentials …"
			if i := strings.Index(sd, ":"); i > 0 {
				ge.Code, sd = strings.TrimSpace(sd[:i]), strings.TrimSpace(sd[i+1:])
			}
		}
		ge.Msg = firstNonEmpty(ge.Msg, sd, fmt.Sprintf(nm+" answered %d", res.StatusCode))
		if ge.Code == "WB_ERR_9001" {
			ge.Msg += " – check the client ID / secret, the " + nm + " e-mail and that the GST API plan is active"
		}
		if isNoRecord(ge) {
			return nil, ge // normal answer, not an error worth remembering
		}
		return nil, a.wbFail(who, ge)
	}
	return env["data"], nil
}

func isNoRecord(ge *gspError) bool {
	m := strings.ToLower(ge.Msg)
	return ge.Code == "RET13510" || ge.Code == "RET11416" || strings.Contains(m, "no record")
}

func (a *App) wbCount(who string) {
	n := wbPending.Add(1)
	a.st.mu.Lock()
	w := a.st.wbConfOf(who)
	if w != nil {
		if w.CallsFrom == 0 {
			w.CallsFrom = now()
		}
		w.Calls++
		if n >= 25 { // persist the counter now and then, not on every call
			wbPending.Store(0)
			a.st.persist("gsp")
		}
	}
	a.st.mu.Unlock()
}

func (a *App) wbFail(who string, e *gspError) error {
	a.st.mu.Lock()
	if w := a.st.wbConfOf(who); w != nil {
		w.LastErr, w.LastErrAt = e.Error(), now()
	}
	a.st.mu.Unlock()
	return e
}

/* ---------------- the three lookups ---------------- */

func wbObj(d any) map[string]any {
	m, _ := d.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	if x, ok := m["data"].(map[string]any); ok && len(m) <= 2 { // {data:{…}} wrapper
		return x
	}
	return m
}

func (a *App) wbProfile(gstin string, withPref bool) (*GstProfile, error) {
	return a.wbProfileW("wb", gstin, withPref)
}

func (a *App) wbProfileW(who, gstin string, withPref bool) (*GstProfile, error) {
	d, err := a.wbGetW(who, "/public/search", url.Values{"gstin": {gstin}}, nil)
	if err != nil {
		var ge *gspError
		if errors.As(err, &ge) && (ge.Code == "SWEB_9035" || isNoRecord(ge)) {
			if b := a.wbBaseW(who); !(strings.Contains(b, "api.whitebooks.in") || strings.Contains(b, "api.perione.in")) || strings.Contains(b, "sandbox") {
				return nil, fmt.Errorf("No record found for %s – %s is in SANDBOX mode, which knows only test GSTINs. Settings › GST filing › %s: switch to Live with production keys", gstin, wbName(who), wbName(who))
			}
			return nil, fmt.Errorf("No record found for %s in the GST database", gstin)
		}
		return nil, err
	}
	x := wbObj(d)
	if jstr(x, "gstin") == "" && jstr(x, "lgnm") == "" {
		return nil, fmt.Errorf("No record found for %s in the GST database", gstin)
	}
	p := profileFromGST(x, gstin)
	if withPref {
		fy := trackFY(time.Now().Format("2006-01"))
		if pref, err := a.wbPrefW(who, gstin, fy); err == nil {
			p.Preference, p.PrefFY = pref, fy
		}
	}
	return p, nil
}

// wbPref: "Monthly" | "Quarterly (QRMP)" | "" for the current quarter of the financial year.
func (a *App) wbPref(gstin, fy string) (string, error) { return a.wbPrefW("wb", gstin, fy) }

func (a *App) wbPrefW(who, gstin, fy string) (string, error) {
	d, err := a.wbGetW(who, "/public/pref", url.Values{"gstin": {gstin}, "fy": {wbFY(fy)}}, map[string]string{"state_cd": gstin[:2], "ip_address": wbIP()})
	if err != nil {
		return "", err
	}
	return prefNow(jarr(wbObj(d)["response"])), nil
}

func (a *App) wbTrack(gstin, fy string) ([]map[string]any, error) { return a.wbTrackW("wb", gstin, fy) }

func (a *App) wbTrackW(who, gstin, fy string) ([]map[string]any, error) {
	d, err := a.wbGetW(who, "/public/rettrack", url.Values{"gstin": {gstin}, "fy": {wbFY(fy)}}, nil)
	if err != nil {
		var ge *gspError
		if errors.As(err, &ge) && isNoRecord(ge) {
			return nil, nil
		}
		return nil, err
	}
	x := wbObj(d)
	if l := jarr(x["EFiledlist"]); l != nil {
		return l, nil
	}
	return jarr(inner(x)["EFiledlist"]), nil
}

/* ---------------- settings ---------------- */

func (s *Store) wbStatus() map[string]any { return s.wbStatusW("wb") }

func (s *Store) wbStatusW(who string) map[string]any {
	w := s.wbConfOf(who)
	if w == nil {
		return map[string]any{"keys": false, "env": "sandbox", "via": s.publicVia()}
	}
	return map[string]any{"keys": w.IDEnc != "" && w.SecretEnc != "", "on": w.ready(), "off": w.Off, "env": firstNonEmpty(w.Env, "sandbox"), "gstPath": w.GstPath,
		"email": w.Email, "calls": w.Calls, "callsFrom": w.CallsFrom, "lastErr": w.LastErr, "lastErrAt": w.LastErrAt,
		"updated": w.Updated, "updatedBy": w.UpdatedBy, "via": s.publicVia()}
}

// POST /api/wb/settings (admin) {env, email, id, secret, off, clear, test, gstin}
func (a *App) wbSettings(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Env, Email, ID, Secret, GSTIN, Who string
		Off, Clear, Test, ResetCount       bool
		GstPath                            *string
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.ID, in.Secret, in.Email = strings.TrimSpace(in.ID), strings.TrimSpace(in.Secret), strings.ToLower(strings.TrimSpace(in.Email))
	if in.Email != "" && !strings.Contains(in.Email, "@") {
		fail(w, 400, "Enter the e-mail registered with WhiteBooks.")
		return
	}
	var idE, secE string
	var err error
	if in.ID != "" {
		if idE, err = sealText(in.ID); err != nil {
			fail(w, 500, "Could not protect the key: "+err.Error())
			return
		}
	}
	if in.Secret != "" {
		if secE, err = sealText(in.Secret); err != nil {
			fail(w, 500, "Could not protect the key: "+err.Error())
			return
		}
	}
	who := map[bool]string{true: "po", false: "wb"}[in.Who == "po"]
	a.st.mu.Lock()
	if who == "po" {
		if a.st.GSP.PO == nil || in.Clear {
			a.st.GSP.PO = &wbConf{}
		}
	} else if a.st.GSP.WB == nil || in.Clear {
		a.st.GSP.WB = &wbConf{}
	}
	c := a.st.wbConfOf(who)
	if who == "po" && in.GstPath != nil {
		gp := strings.TrimRight(strings.TrimSpace(*in.GstPath), "/")
		if gp != "" && !strings.HasPrefix(gp, "/") {
			gp = "/" + gp
		}
		if len(gp) > 60 || strings.ContainsAny(gp, "?#: ") {
			a.st.mu.Unlock()
			fail(w, 400, "GST API path should look like /gstapi/v1.0")
			return
		}
		c.GstPath = gp
	}
	if in.Env == "live" || in.Env == "sandbox" {
		c.Env = in.Env
	}
	if in.Email != "" {
		c.Email = in.Email
	}
	if idE != "" {
		c.IDEnc = idE
	}
	if secE != "" {
		c.SecretEnc = secE
	}
	if !in.Clear {
		c.Off = in.Off
	}
	if in.ResetCount || idE != "" {
		c.Calls, c.CallsFrom = 0, now()
	}
	c.LastErr, c.LastErrAt = "", 0
	c.Updated, c.UpdatedBy = now(), u.Name
	a.st.persist("gsp")
	a.st.mu.Unlock()
	a.audit(r, u, "wb.settings", wbName(who), fmt.Sprintf("env %s; keys %v; off %v; clear %v", in.Env, in.ID != "", in.Off, in.Clear))
	out := map[string]any{"ok": true}
	if in.Test && !in.Clear {
		out["test"] = a.wbTestW(who, in.GSTIN)
	}
	a.st.mu.RLock()
	out["wb"] = a.st.wbStatus()
	out["po"] = a.st.wbStatusW("po")
	a.st.mu.RUnlock()
	jsonOut(w, 200, out)
}

type wbStep struct {
	Step, Result string
	OK           bool
}

// wbTest: search + preference + filing status for one GSTIN (default: the sandbox test GSTIN / the office GSTIN).
func (a *App) wbTest(gstin string) []wbStep { return a.wbTestW("wb", gstin) }

func (a *App) wbTestW(who, gstin string) []wbStep {
	var out []wbStep
	add := func(s, res string, ok bool) { out = append(out, wbStep{s, res, ok}) }
	nm := wbName(who)
	a.st.mu.RLock()
	wc := a.st.wbConfOf(who)
	ready, env := wc.ready(), "sandbox"
	if wc != nil {
		env = firstNonEmpty(wc.Env, "sandbox")
	}
	a.st.mu.RUnlock()
	if !ready {
		add(nm+" keys", "Client ID, client secret and e-mail are all needed (and "+nm+" must not be switched off).", false)
		return out
	}
	gstin = strings.ToUpper(strings.TrimSpace(gstin))
	if len(gstin) != 15 {
		if env == "live" {
			gstin = a.officeGSTIN()
		} else {
			gstin = "27AAACR5055K1Z7" // a WhiteBooks / PeriOne sandbox test GSTIN
		}
	}
	add("Environment", map[string]string{"sandbox": "SANDBOX – " + strings.TrimPrefix(wbHost(who, "sandbox"), "https://") + " (test GSTINs only)", "live": "LIVE – " + strings.TrimPrefix(wbHost(who, "live"), "https://") + " (real GST database)"}[env], true)
	if len(gstin) != 15 {
		add("Test GSTIN", "Enter a GSTIN to test with.", false)
		return out
	}
	p, err := a.wbProfileW(who, gstin, false)
	if err != nil {
		add("GSTIN search "+gstin, err.Error(), false)
		var ge *gspError
		if errors.As(err, &ge) && (ge.Code == "WB_ERR_9001" || ge.Code == "NOPATH") {
			if ge.Code == "NOPATH" && who == "po" {
				add("e-Invoice / e-Way Bill", "Not affected – those use PeriOne's published addresses (/einvoice, /ewaybillapi/v1.03) with each client's NIC API user.", true)
			}
			return out
		}
	} else {
		add("GSTIN search "+gstin, firstNonEmpty(p.Trade, p.Legal)+" · "+p.Status+optS(p.Type, " · "), true)
	}
	fy := trackFY(time.Now().Format("2006-01"))
	if pref, err := a.wbPrefW(who, gstin, fy); err != nil {
		add("Filing preference "+fy, err.Error(), false)
	} else {
		add("Filing preference "+fy, firstNonEmpty(pref, "not opted / not available"), true)
	}
	if list, err := a.wbTrackW(who, gstin, fy); err != nil {
		add("Filing status "+fy, err.Error(), false)
	} else {
		add("Filing status "+fy, fmt.Sprintf("OK – %d return(s) filed%s", len(list), map[bool]string{true: " (the sandbox keeps no filing records)", false: ""}[len(list) == 0 && env != "live"]), true)
	}
	return out
}

// officeGSTIN: a GSTIN to test the live keys with (the first client with a GSTIN).
func (a *App) officeGSTIN() string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	best := ""
	for _, c := range a.st.Clients {
		if len(c.GSTIN) == 15 && (best == "" || c.GSTIN < best) {
			best = c.GSTIN
		}
	}
	return best
}
