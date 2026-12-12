package main

// TaxPro GSP (Chartered Information Systems, Nagpur) – 1.33.0
//
// The firm is registered with TaxPro GSP as an ASP. TaxPro's "URL based" (dec) APIs take the ASP ID and the
// ASP password in the query string and do the GSTN / NIC encryption themselves:
//
//   GST (taxpayer)   https://gstapi.charteredinfo.com      sandbox https://gstsandbox.charteredinfo.com
//     GET  /taxpayerapi/dec/v1.0/authenticate?action=OTPREQUEST|AUTHTOKEN|REFRESHTOKEN&aspid&password&gstin&username[&OTP][&authtoken]
//     GET  /taxpayerapi/dec/v4.1/returns/gstr1?action=B2B|B2CL|…&…&authtoken&ret_period=MMYYYY
//     GET  /taxpayerapi/dec/v7.0/returns/gstr3b?action=RETSUM
//     GET  /taxpayerapi/dec/v2.0/returns/gstr2a?action=B2B|B2BA|CDN|…
//     GET  /taxpayerapi/dec/v4.2/returns/gstr2b?action=GET2B&ret_period&rtnprd[&file_num]
//     GET  /taxpayerapi/dec/v0.3/ledgers?action=CASH|ITC&fr_dt=dd-mm-yyyy&to_dt   ·  action=BAL&ret_period
//   Public           /commonapi/v1.1/search?action=TP&gstin=<caller>&searchgstin   ·  /commonapi/v1.0/returns?action=RETTRACK&gstin&fy
//   e-Way Bill       https://einvapi.charteredinfo.com (backups einvapimum1 / einvapidel2)   sandbox gstsandbox…/ewaybillapi/dec
//     GET  …/v1.03/auth?action=ACCESSTOKEN&aspid&password&gstin&username&ewbpwd
//     POST …/v1.03/ewayapi?action=GENEWAYBILL|CANEWB&…&authtoken          GET …/ewayapi/GetEwayBill?ewbNo=
//     POST /aspapi/v1.0/printdetailewb   (body = GetEwayBill answer) → the PDF
//   e-Invoice        GET  /eivital/dec/v1.04/auth?aspid&password&Gstin&user_name&eInvPwd
//                    POST /eicore/dec/v1.03/Invoice?…&AuthToken&user_name&QrCodeSize=250     POST …/Invoice/Cancel
//
// Billing's GST code speaks the Sandbox (Quicko) REST shape everywhere, so this file TRANSLATES: tpRaw takes the
// same (method, path, token, body) that gspRaw takes and answers in the same shape ({status_cd, data}). Every
// page that reads GST data therefore works through TaxPro without change.
//
// Not through TaxPro yet (kept refused with a clear message until tested on TaxPro's sandbox with the firm's ASP
// account): saving and filing returns (RETSAVE / RETFILE / RETOFFSET / EVC), notices.
//
// The ASP password is a secret: stored sealed, never sent to the browser, never logged. Because it travels in
// the query string, NO URL of a TaxPro call is ever logged or put into an error message (tpDo scrubs them).

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type tpConf struct {
	AspID   string `json:"aspId"`
	PassEnc string `json:"passEnc"`
	Env     string `json:"env"`   // test | live
	Gstin   string `json:"gstin"` // the firm's own GSTIN: public look-ups are logged under it (optional)
	// 1.34.1: the "ASP Secret Key" TaxPro mails for production (sent encrypted with the ASP certificate; the admin
	// opens it with the private key and types it here). Used as the password of the GST taxpayer calls on LIVE;
	// the account password stays for the account calls (balance, print).
	SecretEnc string `json:"secretEnc,omitempty"`
	// 1.35.0: the ASP private key (AspDsc.key, PEM), sealed. Needed only for TaxPro's encrypted method (GetKey),
	// which is the only way TaxPro gives the public look-ups (GSTIN search, return track) on LIVE.
	KeyEnc string `json:"keyEnc,omitempty"`
}

func (t *tpConf) ready() bool { return t != nil && t.AspID != "" && t.PassEnc != "" }

// gspVia: which provider carries the GST taxpayer API – "taxpro" or "sandbox".
func (a *App) gspVia() string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.gspViaL()
}

func (s *Store) gspViaL() string {
	if (s.GSP.Provider == "taxpro" || s.GSP.SbxOff) && s.GSP.TP.ready() {
		return "taxpro"
	}
	return "sandbox"
}

// gspViaC: the provider for one client – TaxPro for everyone, or only for the pilot clients (1.34.0).
func (a *App) gspViaC(cid string) string {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return a.st.gspViaCL(cid)
}

func (s *Store) gspViaCL(cid string) string {
	if s.GSP.TP.ready() && (s.GSP.Provider == "taxpro" || s.GSP.SbxOff || s.GSP.TPClients[cid]) {
		return "taxpro"
	}
	return "sandbox"
}

// gspEnvCL / gspKeysCL: environment and "is it set up" for one client's provider.
func (s *Store) gspEnvCL(cid string) string {
	if s.gspViaCL(cid) == "taxpro" {
		return firstNonEmpty(s.GSP.TP.Env, "test")
	}
	return firstNonEmpty(s.GSP.Env, "test")
}
func (s *Store) gspKeysCL(cid string) bool {
	return s.gspViaCL(cid) == "taxpro" || (s.GSP.KeyEnc != "" && s.GSP.SecretEnc != "")
}

type tpCred struct{ id, pass, env, gstin, secret, key string }

func (a *App) tpCreds() (tpCred, error) {
	a.st.mu.RLock()
	var t tpConf
	if a.st.GSP.TP != nil {
		t = *a.st.GSP.TP
	}
	a.st.mu.RUnlock()
	if !t.ready() {
		return tpCred{}, errors.New("TaxPro GSP is not set up – admin: Settings › GST filing (GSP & AI) › TaxPro GSP (ASP ID and ASP password).")
	}
	p, err := openText(t.PassEnc)
	if err != nil {
		return tpCred{}, err
	}
	sec := ""
	if t.SecretEnc != "" {
		sec, _ = openText(t.SecretEnc)
	}
	key := ""
	if t.KeyEnc != "" {
		key, _ = openText(t.KeyEnc)
	}
	return tpCred{t.AspID, p, firstNonEmpty(t.Env, "test"), strings.ToUpper(t.Gstin), sec, key}, nil
}

// tpHosts: the hosts to try, in order. kind: gst | doc (e-invoice, e-way bill, print).
func tpHosts(kind, env string) []string {
	if b := os.Getenv("MB_TP_BASE"); b != "" { // tests / a mock
		return []string{strings.TrimRight(b, "/")}
	}
	if env != "live" {
		return []string{"https://gstsandbox.charteredinfo.com"}
	}
	if kind == "doc" {
		return []string{"https://einvapi.charteredinfo.com", "https://einvapimum1.charteredinfo.com", "https://einvapidel2.charteredinfo.com"}
	}
	return []string{"https://gstapi.charteredinfo.com"}
}

var tpHTTP = &http.Client{Timeout: 90 * time.Second}
var reURLish = regexp.MustCompile(`https?://\S+`)
var reSecretKV = regexp.MustCompile(`(?i)(password|ewbpwd|einvpwd|authtoken|aspid)=[^&\s"]+`)

// tpClean: text that came back from TaxPro, safe to show – no addresses, no key=value secrets.
func tpClean(s string) string {
	return reSecretKV.ReplaceAllString(reURLish.ReplaceAllString(s, "[address]"), "$1=…")
}

// tpScrub: an error text that can be shown / logged – never a URL (the ASP password is in the query string).
func tpScrub(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	return trunc(tpClean(err.Error()), 140)
}

// tpDo: one call. Tries the backup hosts only when the connection could not be made (nothing was sent).
func tpDo(method string, hosts []string, path string, q url.Values, body []byte, hdr map[string]string) ([]byte, int, string, error) {
	var last error
	for _, h := range hosts {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, h+path+"?"+q.Encode(), rd)
		if err != nil {
			return nil, 0, "", errors.New("could not build the request")
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := tpHTTP.Do(req)
		if err != nil {
			last = errors.New("TaxPro GSP not reachable: " + tpScrub(err))
			var ne *net.OpError
			if errors.As(err, &ne) && ne.Op == "dial" { // not connected: safe to try the next host
				continue
			}
			var de *net.DNSError
			if errors.As(err, &de) {
				continue
			}
			return nil, 0, "", last
		}
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 80<<20))
		res.Body.Close()
		return raw, res.StatusCode, res.Header.Get("Content-Type"), nil
	}
	return nil, 0, "", last
}

// tpJSON: parse a TaxPro answer. ok=false with code/msg when it is an error ({"status_cd":"0","error":{…}}).
func tpJSON(raw []byte, status int) (map[string]any, *gspError) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		var arr []any
		if json.Unmarshal(raw, &arr) == nil { // a bare list
			return map[string]any{"list": arr}, nil
		}
		return nil, &gspError{HTTP: status, Msg: fmt.Sprintf("TaxPro GSP answered %d: %s", status, trunc(tpClean(strings.TrimSpace(string(raw))), 160))}
	}
	sc := strings.ToLower(firstNonEmpty(str(m["status_cd"]), str(m["status"]), str(m["Status"])))
	if e, ok := m["error"].(map[string]any); ok && (sc == "0" || sc == "") {
		return nil, &gspError{HTTP: 200, Code: str(e["error_cd"]), Msg: tpErrText(str(e["error_cd"]), str(e["message"]))}
	}
	if sc == "0" {
		return nil, &gspError{HTTP: 200, Msg: tpClean(firstNonEmpty(str(m["message"]), str(m["ErrorMessage"]), "TaxPro GSP refused the request"))}
	}
	if status >= 400 {
		return nil, &gspError{HTTP: status, Msg: tpClean(firstNonEmpty(str(m["message"]), str(m["Message"]), fmt.Sprintf("TaxPro GSP answered %d", status)))}
	}
	return m, nil
}

// tpErrText: plain words for the GSP's own refusals.
func tpErrText(code, msg string) string {
	hint := map[string]string{
		"GSP001":  "the ASP ID did not reach TaxPro in the form it expects",
		"GSP013":  "TaxPro wants the ASP certificate – upload AspDsc.cer in your ASP profile (crm.gstefiling.co.in)",
		"GSP014":  "TaxPro could not verify the ASP certificate",
		"GSP016":  "the ASP ID or ASP password did not reach TaxPro",
		"GSP022":  "the TaxPro session has ended – try again",
		"GSP024A": "this call is allowed only for an ASP account",
		"GSP030":  "TaxPro could not connect to the GST system – try again in a few minutes",
		"GSP031":  "the GST system answered with an internal error – try again in a few minutes",
		"GSP032":  "the GST system did not answer in time – try again",
		"GSP052":  "enter the OTP",
		"GSP061":  "TaxPro could not sign in to the GST system for the public look-up – try again",
		"GSP062":  "TaxPro did not accept the action of this call",
		"GSP063":  "the GST system could not look up this GSTIN",
		"GSP064":  "the GST system could not give the filing status",
		"GSP099":  "no answer from the GST / e-way bill system – try again",
		"GSP101":  "the e-way bill sign-in is missing – try again",
		"GSP103":  "TaxPro could not make the e-way bill PDF",
		"GSP500":  "the GST system (GSTN) API is not available right now",
		"GSP501":  "the e-way bill system (NIC) API is not available right now",
		"GSP505":  "TaxPro has removed this API version – Billing needs an update",
		"GSP012":  "the ASP ID is not registered with TaxPro – check it in Settings",
		"GSP018":  "TaxPro did not accept the ASP password / secret key – on LIVE, save the ASP secret key from TaxPro's mail in Settings › TaxPro GSP",
		"GSP020":  "no ASP account matches this ASP ID – check it in Settings",
		"GSP020A": "the ASP password is wrong – check it in Settings",
		"GSP019":  "the TaxPro API credit is used up – recharge on crm.gstefiling.co.in",
		"GSP021":  "this server's internet address is not white-listed with TaxPro – ask TaxPro GSP to white-list your office internet (static) IP address",
		"GSP024":  "the ASP account is not active – contact TaxPro GSP",
		"GSP025":  "too many calls per second – wait a moment and try again",
		"GSP053":  "the GST sign-in has ended – press Get OTP again",
		"GSP054":  "press Get OTP first, then enter the OTP",
		"GSP102":  "the e-way bill sign-in has ended – it is made again by itself; try once more",
		"GSP502":  "this works only on TaxPro's sandbox",
		"GSP503":  "this works only on TaxPro's live (production) server",
	}[code]
	msg = tpClean(strings.TrimSpace(strings.TrimPrefix(msg, "Error:")))
	if hint != "" {
		return msg + " – " + hint
	}
	return firstNonEmpty(msg, "TaxPro GSP refused the request")
}

// Public APIs (GSTIN search, return track) and the ASP utility APIs. TaxPro's guide ("URL Based APIs"): the
// ASP ID and password go in the HEADERS for these ("Pass only in Header"); the parameter names are written in
// lower case in its table and with capitals in its sample. Billing tries the documented form first, falls back
// to the other spellings when the GSP says a parameter is missing, and remembers the form that worked.
type tpForm struct {
	hdr  bool // credentials in the headers (else in the query string)
	caps bool // Action / Gstin / SearchGstin
	one  bool // search: only the searched GSTIN as "gstin"
}

var tpForms = []tpForm{{hdr: true, caps: true}, {hdr: true}, {hdr: true, one: true}, {caps: true}, {}, {one: true}, {caps: true, one: true}}
var tpFormOK = map[string]*atomic.Int32{"search": {}, "track": {}}

func (f tpForm) label() string {
	return map[bool]string{true: "ID & password in headers", false: "ID & password in the address"}[f.hdr] + map[bool]string{true: ", capital names", false: ""}[f.caps] + map[bool]string{true: ", one GSTIN", false: ""}[f.one]
}

// tpPublicReq: the request of one form. what: search | track.
func tpPublicReq(cr tpCred, f tpForm, what, caller, gstin, fy string) (string, url.Values, map[string]string) {
	q, h := url.Values{}, map[string]string{}
	if f.hdr {
		h["aspid"], h["password"] = cr.id, cr.pass
	} else {
		q.Set("aspid", cr.id)
		q.Set("password", cr.pass)
	}
	ka, kg, ks := "action", "gstin", "searchgstin"
	if f.caps {
		ka, kg, ks = "Action", "Gstin", "SearchGstin"
	}
	if what == "track" {
		q.Set(ka, "RETTRACK")
		q.Set(kg, gstin)
		q.Set("fy", fy)
		return "/commonapi/v1.0/returns", q, h
	}
	q.Set(ka, "TP")
	if f.one {
		q.Set(kg, gstin)
	} else {
		q.Set(kg, caller)
		q.Set(ks, gstin)
	}
	return "/commonapi/v1.1/search", q, h
}

func tpPublic(cr tpCred, what, caller, gstin, fy string) (map[string]any, error) {
	if cr.key != "" && cr.env == "live" { // LIVE gives the look-ups only through the encrypted method
		return tpPublicEnc(cr, what, caller, gstin, fy)
	}
	m, err := tpPublicPlain(cr, what, caller, gstin, fy)
	var ge *gspError
	if err != nil && cr.key != "" && errors.As(err, &ge) && ge.Code == "GSP002" {
		return tpPublicEnc(cr, what, caller, gstin, fy)
	}
	return m, err
}

func tpPublicPlain(cr tpCred, what, caller, gstin, fy string) (map[string]any, error) {
	var last error
	okf := tpFormOK[what]
	for i := 0; i < len(tpForms); i++ {
		n := (int(okf.Load()) + i) % len(tpForms)
		f := tpForms[n]
		if what == "track" && f.one {
			continue
		}
		path, q, h := tpPublicReq(cr, f, what, caller, gstin, fy)
		raw, st, _, err := tpDo("GET", tpHosts("gst", cr.env), path, q, nil, h)
		if err != nil {
			return nil, &gspError{Msg: err.Error()}
		}
		m, ge := tpJSON(raw, st)
		if ge == nil {
			okf.Store(int32(n))
			return m, nil
		}
		last = ge
		if !tpParamErr(ge) {
			break
		}
	}
	return nil, last
}

// tpBalance: the ASP account's API credit (GetApiBalance) – also the simplest proof that the ASP ID and password
// are accepted. kind: gst | doc (the e-invoice / e-way bill servers).
func tpBalance(cr tpCred, kind string) (map[string]any, error) {
	var last error
	for _, v := range []string{"v1.1", "v1.0"} {
		raw, st, _, err := tpDo("GET", tpHosts(kind, cr.env), "/aspapi/"+v+"/getapibalance", url.Values{}, nil, map[string]string{"aspid": cr.id, "password": cr.pass})
		if err != nil {
			return nil, err
		}
		m, ge := tpJSON(raw, st)
		if ge == nil {
			return m, nil
		}
		last = ge
		if ge.HTTP != 404 && !tpParamErr(ge) {
			break
		}
	}
	return nil, last
}

// tpBalText: "GST 4,950 (till 31-03-2027) · EWB …" from whatever balance fields the answer has.
func tpBalText(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var out []string
	for _, k := range ks {
		lk := strings.ToLower(k)
		if !strings.Contains(lk, "bal") || strings.Contains(lk, "exp") {
			continue
		}
		t := strings.TrimSpace(strings.NewReplacer("ApiBal", "", "Api", "", "Bal", "").Replace(k))
		if t == "" {
			t = "API"
		}
		x := t + " " + str(m[k])
		for _, k2 := range ks {
			if strings.HasPrefix(strings.ToLower(k2), lk) && strings.Contains(strings.ToLower(k2), "exp") && str(m[k2]) != "" && !strings.HasPrefix(str(m[k2]), "0001") {
				x += " (till " + trunc(str(m[k2]), 10) + ")"
			}
		}
		out = append(out, x)
	}
	return strings.Join(out, " · ")
}

// tpParamErr: the GSP did not understand the request (not a refusal of the account, not a GST answer).
func tpParamErr(err error) bool {
	var ge *gspError
	if !errors.As(err, &ge) {
		return false
	}
	switch ge.Code {
	case "GSP001", "GSP001A", "GSP001G", "GSP001GA", "GSP002", "GSP003", "GSP004", "GSP005", "GSP005A", "GSP016", "GSP062":
		return true
	}
	// no code at all: an answer that is not TaxPro's or the GST system's (e.g. a 404 page)
	return ge.Code == "" && (ge.HTTP == 404 || strings.Contains(strings.ToLower(ge.Msg), "mandatory"))
}

// tpGstSide: the call got through TaxPro and the GST system itself answered with its own code (no data, not
// filed, not available on the sandbox …) – not a fault of the connection or of the ASP account.
func tpGstSide(err error) bool {
	var ge *gspError
	return errors.As(err, &ge) && ge.Code != "" && !strings.HasPrefix(ge.Code, "GSP")
}

/* ---------------- token: gstin | username | GSTN auth token ---------------- */

func tpPack(gstin, user, tok string) string { return "tp1|" + gstin + "|" + user + "|" + tok }

func tpUnpack(s string) (gstin, user, tok string, ok bool) {
	p := strings.SplitN(s, "|", 4)
	if len(p) != 4 || p[0] != "tp1" {
		return "", "", "", false
	}
	return p[1], p[2], p[3], true
}

var tpG1 = map[string]string{"b2b": "B2B", "b2ba": "B2BA", "b2cl": "B2CL", "b2cla": "B2CLA", "b2cs": "B2CS", "b2csa": "B2CSA", "cdnr": "CDNR", "cdnra": "CDNRA",
	"cdnur": "CDNUR", "cdnura": "CDNURA", "exp": "EXP", "expa": "EXPA", "at": "AT", "ata": "ATA", "txp": "TXP", "txpa": "TXPA", "nil": "NIL", "hsn": "HSNSUM",
	"doc": "DOCISS", "doc-issue": "DOCISS", "docs": "DOCISS", "supeco": "SUPECO", "ecom": "ECOM"}

var rePer = regexp.MustCompile(`^(.*)/(\d{4})/(\d{2})(/[a-z-]+)?$`)

// tpGstCred: which credential the GST taxpayer calls on LIVE take as "password": 0 = the ASP secret key (when
// one is saved), 1 = the account password. Billing starts with the secret key and remembers what TaxPro accepts.
var tpGstCred atomic.Int32

func tpCredRefused(err error) bool {
	var ge *gspError
	if !errors.As(err, &ge) {
		return false
	}
	switch ge.Code {
	case "GSP014A", "GSP017", "GSP018", "GSP020A":
		return true
	}
	return false
}

// tpRaw: Sandbox-shaped call → TaxPro URL call → Sandbox-shaped answer.
func (a *App) tpRaw(method, path, auth string, body any) (map[string]any, error) {
	cr, err := a.tpCreds()
	if err != nil {
		return nil, err
	}
	if cr.env != "live" || cr.secret == "" || cr.secret == cr.pass {
		return a.tpRawCred(cr, method, path, auth, body)
	}
	alt := cr
	alt.pass = cr.secret
	order := []tpCred{alt, cr}
	if tpGstCred.Load() == 1 {
		order = []tpCred{cr, alt}
	}
	m, err := a.tpRawCred(order[0], method, path, auth, body)
	if err != nil && tpCredRefused(err) { // refused as a credential: nothing was processed – try the other one
		if m2, err2 := a.tpRawCred(order[1], method, path, auth, body); err2 == nil || !tpCredRefused(err2) {
			tpGstCred.Store(1 - tpGstCred.Load())
			return m2, err2
		}
	}
	return m, err
}

func (a *App) tpRawCred(cr tpCred, method, path, auth string, body any) (map[string]any, error) {
	u, err := url.Parse(path)
	if err != nil {
		return nil, &gspError{Msg: "bad path"}
	}
	p, pq := u.Path, u.Query()
	bm := map[string]string{}
	if body != nil {
		b, _ := json.Marshal(body)
		var any1 map[string]any
		if json.Unmarshal(b, &any1) == nil {
			for k, v := range any1 {
				bm[k] = str(v)
			}
		}
	}
	base := url.Values{"aspid": {cr.id}, "password": {cr.pass}}
	gstHosts := tpHosts("gst", cr.env)
	wrap := func(m map[string]any) map[string]any { // TaxPro gives the GSTN payload itself; Billing expects {status_cd, data}
		if d, ok := m["data"].(map[string]any); ok && len(m) <= 3 && m["status_cd"] != nil {
			return map[string]any{"status_cd": "1", "data": d}
		}
		return map[string]any{"status_cd": "1", "data": m}
	}
	get := func(apiPath string, q url.Values) (map[string]any, error) {
		raw, st, _, err := tpDo("GET", gstHosts, apiPath, q, nil, nil)
		if err != nil {
			return nil, &gspError{Msg: err.Error()}
		}
		m, ge := tpJSON(raw, st)
		if ge != nil {
			return map[string]any{"status_cd": "0"}, ge
		}
		return m, nil
	}
	with := func(kv ...string) url.Values {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] != "" {
				q.Set(kv[i], kv[i+1])
			}
		}
		return q
	}
	const authPath = "/taxpayerapi/dec/v1.0/authenticate"
	switch {
	case p == "/authenticate": // Sandbox platform sign-in: nothing to do for TaxPro
		return map[string]any{"access_token": "tp-platform"}, nil

	case p == "/gst/compliance/tax-payer/otp":
		if _, err := get(authPath, with("action", "OTPREQUEST", "gstin", bm["gstin"], "username", bm["username"])); err != nil {
			return nil, err
		}
		return map[string]any{"status_cd": "1"}, nil

	case p == "/gst/compliance/tax-payer/otp/verify":
		m, err := get(authPath, with("action", "AUTHTOKEN", "gstin", bm["gstin"], "username", bm["username"], "OTP", pq.Get("otp")))
		if err != nil {
			return nil, err
		}
		tok := firstNonEmpty(str(m["auth_token"]), str(m["authtoken"]), str(m["AuthToken"]))
		if tok == "" {
			return nil, &gspError{Msg: "TaxPro GSP did not return a GST session token."}
		}
		mins := anyNum(m["expiry"])
		if mins <= 0 || mins > 24*60 {
			mins = 360
		}
		// TaxPro: the token lasts 6 hours and can be refreshed for 24 hours from the first sign-in
		return map[string]any{"access_token": tpPack(bm["gstin"], bm["username"], tok), "token_expiry": float64(now()) + mins*60000, "session_expiry": float64(now() + 24*3600000)}, nil

	case p == "/gst/compliance/tax-payer/session/refresh":
		g, us, tok, ok := tpUnpack(auth)
		if !ok {
			return nil, &gspError{Code: "NOSESSION", Msg: "This GST sign-in was made with the other provider – press Get OTP again."}
		}
		m, err := get(authPath, with("action", "REFRESHTOKEN", "gstin", g, "username", us, "authtoken", tok))
		if err != nil {
			return nil, err
		}
		nt := firstNonEmpty(str(m["auth_token"]), str(m["authtoken"]), tok)
		mins := anyNum(m["expiry"])
		if mins <= 0 || mins > 24*60 {
			mins = 360
		}
		return map[string]any{"access_token": tpPack(g, us, nt), "token_expiry": float64(now()) + mins*60000}, nil

	case p == "/gst/compliance/tax-payer/logout":
		if g, us, tok, ok := tpUnpack(auth); ok {
			get(authPath, with("action", "LOGOUT", "gstin", g, "username", us, "authtoken", tok))
		}
		return map[string]any{"status_cd": "1"}, nil

	case p == "/gst/compliance/public/gstin/search":
		m, err := tpPublic(cr, "search", firstNonEmpty(cr.gstin, bm["gstin"]), bm["gstin"], "")
		if err != nil {
			return nil, err
		}
		return wrap(m), nil

	case p == "/gst/compliance/public/gstrs/track":
		m, err := tpPublic(cr, "track", "", bm["gstin"], tpFY(pq.Get("financial_year")))
		if err != nil {
			return nil, err
		}
		return wrap(m), nil

	case strings.HasPrefix(p, "/gst/compliance/public/"):
		return nil, &gspError{Code: "TPNA", Msg: "This look-up is not available through TaxPro GSP."}
	}

	// ---- taxpayer calls: need the client's GST session
	if !strings.HasPrefix(p, "/gst/compliance/tax-payer/") {
		return nil, &gspError{Code: "TPNA", Msg: "This call is not available through TaxPro GSP."}
	}
	g, us, tok, ok := tpUnpack(auth)
	if !ok {
		return nil, &gspError{Code: "NOSESSION", HTTP: 401, Msg: "This GST sign-in was made with the other provider – press Get OTP again."}
	}
	tq := func(kv ...string) url.Values {
		return with(append([]string{"gstin", g, "username", us, "authtoken", tok}, kv...)...)
	}
	rest := strings.TrimPrefix(p, "/gst/compliance/tax-payer/")
	if method != "GET" {
		return nil, &gspError{Code: "TPWRITE", HTTP: 400, Msg: "Saving and filing returns through TaxPro GSP is not switched on yet in Billing (reading works). File on the GST portal, or switch the GST provider to Sandbox for filing – Settings › GST filing."}
	}
	dmy2 := func(s string) string { return strings.ReplaceAll(s, "/", "-") }
	switch {
	case rest == "ledgers/cash" || rest == "ledgers/itc":
		act := map[string]string{"ledgers/cash": "CASH", "ledgers/itc": "ITC"}[rest]
		m, err := get("/taxpayerapi/dec/v0.3/ledgers", tq("action", act, "fr_dt", dmy2(pq.Get("from")), "to_dt", dmy2(pq.Get("to"))))
		if err != nil {
			return m, err
		}
		return wrap(m), nil
	case strings.HasPrefix(rest, "ledgers/tax/"): // liability ledger of the month (GST Vault)
		ym := strings.Split(strings.TrimPrefix(rest, "ledgers/tax/"), "/")
		if len(ym) != 2 {
			return nil, &gspError{Code: "TPNA", Msg: "This call is not available through TaxPro GSP."}
		}
		m, err := get("/taxpayerapi/dec/v0.3/ledgers", tq("action", "TAX", "ret_period", ym[1]+ym[0]))
		if err != nil {
			return nil, err
		}
		return wrap(m), nil
	case strings.HasPrefix(rest, "ledgers/bal/"):
		ym := strings.Split(strings.TrimPrefix(rest, "ledgers/bal/"), "/")
		if len(ym) != 2 {
			break
		}
		m, err := get("/taxpayerapi/dec/v0.3/ledgers", tq("action", "BAL", "ret_period", ym[1]+ym[0]))
		if err != nil {
			return m, err
		}
		return wrap(m), nil
	case strings.HasPrefix(rest, "notices"):
		return nil, &gspError{Code: "TPNA", Msg: "Notices are not available through TaxPro GSP yet."}
	case rest == "gstrs/fytrack": // 1.35.2: filing status of a whole year through the client's own session
		m, err := tpTrackTaxpayer(get, tq, "", pq.Get("financial_year"))
		if err != nil {
			return nil, err
		}
		return wrap(m), nil
	}
	mm := rePer.FindStringSubmatch(rest) // gstrs/<what>/<yyyy>/<mm>[/track]
	if mm == nil || !strings.HasPrefix(mm[1], "gstrs") {
		return nil, &gspError{Code: "TPNA", Msg: "This report is not available through TaxPro GSP yet."}
	}
	what, per, tail := strings.Trim(strings.TrimPrefix(mm[1], "gstrs"), "/"), mm[3]+mm[2], mm[4]
	var m map[string]any
	switch {
	case what == "" && tail == "/track":
		m, err = tpTrackTaxpayer(get, tq, per, "")
	case what == "" && tail == "/status":
		m, err = get("/taxpayerapi/dec/v1.0/returns", tq("action", "RETSTATUS", "ret_period", per, "ref_id", pq.Get("reference_id")))
	case what == "gstr-3b":
		m, err = get("/taxpayerapi/dec/v7.0/returns/gstr3b", tq("action", "RETSUM", "ret_period", per))
	case what == "gstr-1":
		m, err = get("/taxpayerapi/dec/v4.1/returns/gstr1", tq("action", "RETSUM", "ret_period", per))
	case strings.HasPrefix(what, "gstr-1/"):
		act := tpG1[strings.TrimPrefix(what, "gstr-1/")]
		if act == "" {
			return nil, &gspError{Code: "TPNA", Msg: "This GSTR-1 section is not available through TaxPro GSP yet."}
		}
		m, err = get("/taxpayerapi/dec/v4.1/returns/gstr1", tq("action", act, "ret_period", per))
	case what == "gstr-2a": // 1.34.0: the whole 2A (a Sandbox extra, used by GST Vault) is put together from its sections
		all := map[string]any{}
		for _, sec := range []string{"B2B", "B2BA", "CDN", "CDNA", "ISD", "IMPG"} {
			sm, e := get("/taxpayerapi/dec/v2.0/returns/gstr2a", tq("action", sec, "ret_period", per))
			if e != nil {
				if sec == "B2B" && !tpGstSide(e) { // not "no documents": the connection or the sign-in failed
					return nil, e
				}
				continue
			}
			for k, v := range sm {
				if _, isList := v.([]any); isList {
					all[k] = v
				}
			}
		}
		return wrap(all), nil
	case strings.HasPrefix(what, "gstr-2a/"):
		m, err = get("/taxpayerapi/dec/v2.0/returns/gstr2a", tq("action", strings.ToUpper(strings.TrimPrefix(what, "gstr-2a/")), "ret_period", per))
	case what == "gstr-2b":
		m, err = get("/taxpayerapi/dec/v4.2/returns/gstr2b", tq("action", "GET2B", "ret_period", per, "rtnprd", per, "file_num", pq.Get("file_number")))
	default:
		return nil, &gspError{Code: "TPNA", Msg: "This report is not available through TaxPro GSP yet."}
	}
	if err != nil {
		return m, err
	}
	return wrap(m), nil
}

/* ---------------- settings ---------------- */

// POST /api/gsp/taxpro (admin) {aspId, password, env, gstin, provider, clear, test}
func (a *App) tpSettings(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		AspID, Password, Env, Gstin, Provider, Secret, PrivateKey string
		Clear, Test, ClearSecret, ClearKey                        bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.AspID, in.Password, in.Gstin = strings.TrimSpace(in.AspID), strings.TrimSpace(in.Password), strings.ToUpper(strings.TrimSpace(in.Gstin))
	if in.AspID != "" && (len(in.AspID) < 6 || len(in.AspID) > 20 || strings.Trim(in.AspID, "0123456789") != "") {
		fail(w, 400, "The ASP ID is the number TaxPro mailed you (digits only).")
		return
	}
	if in.Gstin != "" && (len(in.Gstin) != 15 || gstinCheckDigit(in.Gstin[:14]) != in.Gstin[14]) {
		fail(w, 400, "The firm's GSTIN is not valid (leave it blank if the firm has none).")
		return
	}
	a.st.mu.Lock()
	g := &a.st.GSP
	if g.TP == nil {
		g.TP = &tpConf{Env: "test"}
	}
	if in.Clear {
		g.TP = &tpConf{Env: "test"}
		g.Provider = ""
	}
	if in.AspID != "" {
		g.TP.AspID = in.AspID
	}
	if in.Password != "" {
		e, err := sealText(in.Password)
		if err != nil {
			a.st.mu.Unlock()
			fail(w, 500, "Could not protect the password: "+err.Error())
			return
		}
		g.TP.PassEnc = e
	}
	if sk := strings.Join(strings.Fields(in.Secret), ""); sk != "" {
		if len(sk) > 200 { // 1.37.1: the mail's ENCRYPTED text (344 characters) – Billing opens it with the saved private key itself
			pk := strings.TrimSpace(in.PrivateKey)
			if pk == "" && g.TP.KeyEnc != "" {
				pk, _ = openText(g.TP.KeyEnc)
			}
			if pk == "" {
				a.st.mu.Unlock()
				fail(w, 400, "This is the encrypted text from TaxPro's mail. Paste the ASP private key (AspDsc.key) in the box below as well and save again – Billing opens the mail's key with it.")
				return
			}
			plain, err := tpOpenMailSecret(pk, sk)
			if err != nil {
				a.st.mu.Unlock()
				fail(w, 400, "Could not open the mail's secret key with the saved private key: "+err.Error()+" Check that AspDsc.key is the key of the certificate you sent TaxPro.")
				return
			}
			sk = plain
		}
		e, err := sealText(sk)
		if err != nil {
			a.st.mu.Unlock()
			fail(w, 500, "Could not protect the secret key: "+err.Error())
			return
		}
		g.TP.SecretEnc = e
		tpGstCred.Store(0)
	}
	if in.ClearSecret {
		g.TP.SecretEnc = ""
	}
	if pk := strings.TrimSpace(in.PrivateKey); pk != "" {
		if _, err := tpParseKey(pk); err != nil {
			a.st.mu.Unlock()
			fail(w, 400, "This is not the private key file: "+err.Error()+" Paste the whole text of AspDsc.key, from -----BEGIN PRIVATE KEY----- to -----END PRIVATE KEY-----.")
			return
		}
		e, err := sealText(pk)
		if err != nil {
			a.st.mu.Unlock()
			fail(w, 500, "Could not protect the private key: "+err.Error())
			return
		}
		g.TP.KeyEnc = e
		tpEncDrop()
	}
	if in.ClearKey {
		g.TP.KeyEnc = ""
		tpEncDrop()
	}
	if in.Env == "test" || in.Env == "live" {
		g.TP.Env = in.Env
	}
	if !in.Clear {
		g.TP.Gstin = in.Gstin
	}
	switch in.Provider {
	case "taxpro":
		if !g.TP.ready() {
			a.st.mu.Unlock()
			fail(w, 400, "Enter the ASP ID and the ASP password first.")
			return
		}
		g.Provider = "taxpro"
	case "sandbox":
		g.Provider = ""
	}
	g.Updated, g.UpdatedBy = now(), u.Name
	a.st.persist("gsp")
	via := a.st.gspViaL()
	a.st.mu.Unlock()
	gspTok.Lock()
	gspTok.tok = ""
	gspTok.Unlock()
	a.audit(r, u, "gsp.taxpro", "TaxPro GSP", fmt.Sprintf("env %s; ASP ID %v; password %v; GST provider %s", in.Env, in.AspID != "", in.Password != "", via))
	out := map[string]any{"ok": true, "via": via}
	if in.Test {
		out["test"] = a.tpTest()
	}
	jsonOut(w, 200, out)
}

// tpTest: is the ASP account accepted? Uses the public search (no taxpayer OTP needed).
func (a *App) tpTest() map[string]any {
	cr, err := a.tpCreds()
	if err != nil {
		return map[string]any{"ok": false, "msg": err.Error()}
	}
	envTxt := map[string]string{"test": "sandbox", "live": "LIVE"}[cr.env]
	bal, err := tpBalance(cr, "gst")
	if err != nil {
		return map[string]any{"ok": false, "msg": "TaxPro GSP (" + envTxt + "): " + err.Error()}
	}
	msg := "TaxPro GSP accepted the ASP ID and password (" + envTxt + ")."
	if t := tpBalText(bal); t != "" {
		msg += " API credit: " + t + "."
	}
	out := map[string]any{"ok": true, "msg": msg, "balance": tpBalText(bal)}
	if _, err := tpPublic(cr, "search", firstNonEmpty(cr.gstin, "33AANCS2882A1ZG"), firstNonEmpty(cr.gstin, "33AANCS2882A1ZG"), ""); err != nil {
		var ge *gspError
		if errors.As(err, &ge) && (ge.Code == "GSP030" || ge.Code == "GSP031" || ge.Code == "GSP032" || ge.Code == "GSP099" || ge.Code == "GSP500") {
			out["msg"] = msg + " The GSTIN look-up got no answer from the GST system just now (" + ge.Code + ") – that is on the GST side; try again later."
		} else if errors.As(err, &ge) && ge.Code == "GSP002" {
			// seen on LIVE (17 Nov 2026): the public look-ups want TaxPro's encrypted method (asp-secret from GetKey)
			out["msg"] = msg + " Note: GSTIN look-ups and filing status are not available through TaxPro's simple method on LIVE – Billing keeps using Sandbox / WhiteBooks for them."
		} else if tpGstSide(err) && cr.env == "test" {
			// seen on the real sandbox (Nov 2026): GEN5001 / RET11404 for every public look-up, whatever the spelling
			out["msg"] = msg + " Note: the GST sandbox does not answer GSTIN look-ups (" + ge.Code + ") – they can only be checked on LIVE."
		} else if errors.As(err, &ge) && (strings.HasPrefix(ge.Code, "GSP") || tpParamErr(err)) {
			out["msg"] = msg + " But the GSTIN look-up failed: " + ge.Msg + " – run the sandbox self-test."
			out["ok"] = false
		}
	}
	return out
}

func (s *Store) tpStatus() map[string]any {
	t := s.GSP.TP
	if t == nil {
		return map[string]any{"ready": false, "env": "test", "active": false}
	}
	var pilots []map[string]string
	for id := range s.GSP.TPClients {
		if c := s.Clients[id]; c != nil {
			pilots = append(pilots, map[string]string{"id": id, "name": c.Name, "gstin": c.GSTIN})
		}
	}
	sort.Slice(pilots, func(i, j int) bool { return pilots[i]["name"] < pilots[j]["name"] })
	return map[string]any{"ready": t.ready(), "aspId": t.AspID, "pass": t.PassEnc != "", "secret": t.SecretEnc != "", "key": t.KeyEnc != "", "env": firstNonEmpty(t.Env, "test"), "gstin": t.Gstin,
		"active": s.GSP.Provider == "taxpro" && t.ready(), "pilots": pilots}
}

// POST /api/gsp/taxpro/pilot {client, on} (admin) – use TaxPro for this one client while the others stay as they are.
// The client's GST API sign-in is ended (its token belongs to the other provider) and needs a new OTP.
func (a *App) tpPilot(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client string
		On     bool
	}
	readBody(r, &in)
	a.st.mu.Lock()
	c := a.st.Clients[in.Client]
	if c == nil {
		a.st.mu.Unlock()
		fail(w, 404, "Client not found.")
		return
	}
	if in.On && !a.st.GSP.TP.ready() {
		a.st.mu.Unlock()
		fail(w, 400, "Save the TaxPro ASP ID and password first.")
		return
	}
	if a.st.GSP.TPClients == nil {
		a.st.GSP.TPClients = map[string]bool{}
	}
	was := a.st.GSP.TPClients[c.ID]
	if in.On {
		a.st.GSP.TPClients[c.ID] = true
	} else {
		delete(a.st.GSP.TPClients, c.ID)
	}
	name := c.Name
	a.st.persist("gsp")
	a.st.mu.Unlock()
	if was != in.On {
		a.gspEndSession(c.ID)
	}
	a.audit(r, u, "gsp.taxpro.pilot", name, map[bool]string{true: "TaxPro pilot ON", false: "TaxPro pilot off"}[in.On])
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	jsonOut(w, 200, map[string]any{"ok": true, "tp": a.st.tpStatus()})
}

/* ---------------- e-Invoice and e-Way Bill through TaxPro ---------------- */

// tpDocPath: the API path for an operation (from TaxPro's Postman collections, Nov 2026).
//
//	e-way bill   sandbox /ewaybillapi/dec/v1.03/{auth|ewayapi}     live /v1.03/dec/{auth|ewayapi}
//	e-invoice    /eivital/dec/v1.04/auth   /eicore/dec/v1.03/Invoice[/Cancel]   /eiewb/dec/v1.03/ewaybill
//
// alt: the other e-way bill layout (tried when the first answers 404 – nothing has been processed then).
func tpDocPath(op string, live, alt bool) string {
	ewb := "/ewaybillapi/dec/v1.03"
	if live != alt {
		ewb = "/v1.03/dec"
	}
	switch op {
	case "einvauth":
		return "/eivital/dec/v1.04/auth"
	case "gen":
		return "/eicore/dec/v1.03/Invoice"
	case "cancel":
		return "/eicore/dec/v1.03/Invoice/Cancel"
	case "einvgstin":
		return "/eivital/dec/v1.03/master/gstin/"
	case "ewbauth":
		return ewb + "/auth"
	case "ewbgen", "ewbcancel", "ewbget", "ewblist":
		return ewb + "/ewayapi"
	}
	return ""
}

// On the LIVE servers TaxPro's collections pass the ASP ID, password, GSTIN, user and tokens as request HEADERS;
// on the sandbox they are query parameters. Only the action and document numbers stay in the address on live.
var tpDocCred = map[string]bool{"aspid": true, "password": true, "gstin": true, "username": true, "user_name": true, "ewbpwd": true, "einvpwd": true, "authtoken": true}

func tpDocSplit(q url.Values, live bool) (url.Values, map[string]string) {
	if !live {
		return q, nil
	}
	rest, h := url.Values{}, map[string]string{}
	for k, v := range q {
		if tpDocCred[strings.ToLower(k)] && len(v) > 0 {
			h[k] = v[0]
			switch strings.ToLower(k) { // the collections use both spellings of the user header
			case "username":
				h["user_name"] = v[0]
			case "user_name":
				h["username"] = v[0]
			}
		} else {
			rest[k] = v
		}
	}
	return rest, h
}

// tpDocDo: one e-invoice / e-way bill call, parsed like the other providers (docParse). tail: added to the path.
func (x *docCtx) tpDocDo(method, op string, q url.Values, body any, tail ...string) (map[string]any, error) {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	q.Set("aspid", x.tp.id)
	q.Set("password", x.tp.pass)
	live := x.env == "live"
	hosts := tpHosts("doc", x.env)
	q2, hdr := tpDocSplit(q, live)
	t := strings.Join(tail, "")
	raw, st, _, err := tpDo(method, hosts, tpDocPath(op, live, false)+t, q2, b, hdr)
	if err == nil && st == 404 && strings.HasPrefix(op, "ewb") {
		raw, st, _, err = tpDo(method, hosts, tpDocPath(op, live, true)+t, q2, b, hdr)
	}
	if err != nil {
		return nil, &docError{Msg: err.Error() + ". If this was a generate, check the portal before trying again."}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil && m["error"] == nil && m["ErrorDetails"] == nil && st < 400 {
		// TaxPro's decrypted e-way bill answers are the bare NIC data ({"ewayBillNo":…}) or {"status":"1","authtoken":…}
		for _, k := range []string{"ewayBillNo", "ewbNo", "authtoken", "cancelDate"} {
			if m[k] != nil && str(m["status_cd"]) != "0" && str(m["status"]) != "0" {
				return m, nil
			}
		}
	}
	d, err := docParse([]byte(tpClean(string(raw))), st)
	var de *docError
	if errors.As(err, &de) {
		for i, c := range de.Codes {
			if strings.HasPrefix(c, "GSP") {
				de.Msg = tpErrText(c, de.Msg)
				de.Codes[i] = c
			}
		}
	}
	return d, err
}

// tpSession: sign in to the NIC e-invoice / e-way bill system for this client through TaxPro.
func (x *docCtx) tpSession() (string, time.Time, error) {
	exp := time.Now().Add(5*time.Hour + 30*time.Minute)
	if x.kind == "einv" {
		d, err := x.tpDocDo("GET", "einvauth", url.Values{"Gstin": {x.c.GSTIN}, "user_name": {x.user}, "eInvPwd": {x.pass}}, nil)
		if err != nil {
			return "", exp, fmt.Errorf("e-Invoice sign-in failed: %w", err)
		}
		tok := firstNonEmpty(str(d["AuthToken"]), str(d["authToken"]), str(d["authtoken"]))
		if tok == "" {
			return "", exp, errors.New("e-Invoice sign-in failed: no AuthToken in the answer")
		}
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", str(d["TokenExpiry"]), istZone()); err == nil && t.After(time.Now()) {
			exp = t.Add(-5 * time.Minute)
		}
		return tok, exp, nil
	}
	d, err := x.tpDocDo("GET", "ewbauth", url.Values{"action": {"ACCESSTOKEN"}, "gstin": {x.c.GSTIN}, "username": {x.user}, "ewbpwd": {x.pass}}, nil)
	if err != nil {
		return "", exp, fmt.Errorf("e-Way Bill sign-in failed: %w", err)
	}
	tok := firstNonEmpty(str(d["authtoken"]), str(d["authToken"]), str(d["AuthToken"]))
	if tok == "" {
		return "", exp, errors.New("e-Way Bill sign-in failed: no token in the answer")
	}
	return tok, exp, nil
}

// tpCall: generate / cancel.
func (x *docCtx) tpCall(op, tok string, body any) (map[string]any, error) {
	if x.kind == "einv" {
		q := url.Values{"Gstin": {x.c.GSTIN}, "user_name": {x.user}, "AuthToken": {tok}}
		if op == "gen" {
			q.Set("QrCodeSize", "250")
		}
		return x.tpDocDo("POST", op, q, body)
	}
	act := map[string]string{"ewbgen": "GENEWAYBILL", "ewbcancel": "CANEWB"}[op]
	return x.tpDocDo("POST", op, url.Values{"action": {act}, "gstin": {x.c.GSTIN}, "username": {x.user}, "authtoken": {tok}}, body)
}

// tpEwbPDF: TaxPro's detailed e-way bill print (the e-way bill system's "Print EWB › Detailed" layout) as a PDF.
// Works on the live server only (TaxPro: "Print eWay Bill API will work in Production Environment Only").
func (x *docCtx) tpEwbPDF(no string) ([]byte, error) {
	var det map[string]any
	for try := 0; try < 2; try++ {
		tok, err := x.session(try == 1)
		if err != nil {
			return nil, err
		}
		det, err = x.tpDocDo("GET", "ewbget", url.Values{"action": {"GetEwayBill"}, "gstin": {x.c.GSTIN}, "username": {x.user}, "authtoken": {tok}, "ewbNo": {no}}, nil)
		var de *docError
		if err != nil && errors.As(err, &de) && try == 0 && (de.has("238") || de.has("GSP102") || strings.Contains(strings.ToLower(de.Msg), "token")) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("e-way bill details: %w", err)
		}
		break
	}
	b, _ := json.Marshal(det)
	raw, st, ct, err := tpDo("POST", tpHosts("doc", x.env), "/aspapi/v1.0/printdetailewb", url.Values{}, b,
		map[string]string{"aspid": x.tp.id, "password": x.tp.pass, "Gstin": x.c.GSTIN})
	if err != nil {
		return nil, err
	}
	if st != 200 || len(raw) < 5 || string(raw[:5]) != "%PDF-" {
		if _, ge := tpJSON(raw, st); ge != nil {
			return nil, errors.New("e-way bill PDF: " + ge.Msg)
		}
		return nil, fmt.Errorf("e-way bill PDF: TaxPro answered %d (%s)", st, trunc(ct, 40))
	}
	return raw, nil
}

/* ---------------- sandbox self-test (admin) ---------------- */

// POST /api/gsp/taxpro/selftest {gstin, username, otp, docGstin, docUser, docPass}
// Runs every TaxPro call Billing uses against TaxPro's SANDBOX with TaxPro's own test taxpayer, whichever GST
// provider is in use – nothing of a real client is touched. Reports, per call: accepted or not, the GSP's code
// and message, and the names of the fields in the answer (no values, no addresses, no secrets).
func (a *App) tpSelfTest(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Gstin, Username, OTP, DocGstin, DocUser, DocPass string
		Generate                                         bool // also make and cancel one test e-way bill and one test e-invoice (sandbox test GSTIN)
	}
	readBody(r, &in)
	cr, err := a.tpCreds()
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if cr.env != "test" {
		fail(w, 400, "The self-test runs on TaxPro's sandbox only – set Environment to Sandbox / test first.")
		return
	}
	g := strings.ToUpper(firstNonEmpty(strings.TrimSpace(in.Gstin), "33AANCS2882A1ZG"))
	us := firstNonEmpty(strings.TrimSpace(in.Username), "TN_NT2.2265")
	otp := firstNonEmpty(strings.TrimSpace(in.OTP), "575757")
	type step struct {
		Step string `json:"step"`
		OK   bool   `json:"ok"`
		HTTP int    `json:"http"`
		Code string `json:"code,omitempty"`
		Msg  string `json:"msg,omitempty"`
		Keys string `json:"keys,omitempty"`
		Gst  bool   `json:"gst,omitempty"` // the call reached the GST system, which answered with its own message (e.g. no data)
	}
	var out []step
	gstSide := func(ge *gspError) bool { return ge.Code != "" && !strings.HasPrefix(ge.Code, "GSP") }
	hosts := tpHosts("gst", "test")
	keysOf := func(m map[string]any) string {
		var ks []string
		for k, v := range m {
			switch t := v.(type) {
			case map[string]any:
				var sub []string
				for k2 := range t {
					sub = append(sub, k2)
				}
				sort.Strings(sub)
				if len(sub) > 12 {
					sub = append(sub[:12], "…")
				}
				k += "{" + strings.Join(sub, ",") + "}"
			case []any:
				k += fmt.Sprintf("[%d]", len(t))
			}
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return trunc(strings.Join(ks, " "), 400)
	}
	probe := func(name, method, path string, body []byte, kv ...string) map[string]any {
		q := url.Values{"aspid": {cr.id}, "password": {cr.pass}}
		for i := 0; i+1 < len(kv); i += 2 {
			q.Set(kv[i], kv[i+1])
		}
		raw, st, _, err := tpDo(method, hosts, path, q, body, nil)
		if err != nil {
			out = append(out, step{Step: name, Msg: err.Error()})
			return nil
		}
		m, ge := tpJSON(raw, st)
		if ge != nil {
			out = append(out, step{Step: name, HTTP: st, Code: ge.Code, Msg: trunc(ge.Msg, 220), Gst: gstSide(ge)})
			return nil
		}
		out = append(out, step{Step: name, OK: true, HTTP: st, Keys: keysOf(m)})
		return m
	}
	caller := firstNonEmpty(cr.gstin, g)
	hprobe := func(name, path string, q url.Values, h map[string]string) bool {
		raw, st, _, err := tpDo("GET", hosts, path, q, nil, h)
		if err != nil {
			out = append(out, step{Step: name, Msg: err.Error()})
			return false
		}
		m, ge := tpJSON(raw, st)
		if ge != nil {
			out = append(out, step{Step: name, HTTP: st, Code: ge.Code, Msg: trunc(ge.Msg, 220), Gst: gstSide(ge)})
			return false
		}
		out = append(out, step{Step: name, OK: true, HTTP: st, Keys: keysOf(m)})
		return true
	}
	for _, v := range []string{"v1.1", "v1.0"} {
		if hprobe("API credit balance ("+v+")", "/aspapi/"+v+"/getapibalance", url.Values{}, map[string]string{"aspid": cr.id, "password": cr.pass}) {
			break
		}
	}
	for _, what := range []string{"search", "track"} {
		for n, f := range tpForms {
			if what == "track" && f.one {
				continue
			}
			path, q, h := tpPublicReq(cr, f, what, caller, g, "2021-22")
			if hprobe(map[string]string{"search": "GSTIN search", "track": "Filing status (public)"}[what]+" – "+f.label(), path, q, h) {
				tpFormOK[what].Store(int32(n))
				break
			}
			if last := out[len(out)-1]; last.Gst || !(strings.HasPrefix(last.Code, "GSP0") && last.Code < "GSP02" || last.Code == "GSP062") {
				break // TaxPro accepted the spelling; the answer (or the lack of one) is the GST system's
			}
		}
	}
	const ap = "/taxpayerapi/dec/v1.0/authenticate"
	probe("OTP request", "GET", ap, nil, "action", "OTPREQUEST", "gstin", g, "username", us)
	tok := ""
	if m := probe("OTP verify (auth token)", "GET", ap, nil, "action", "AUTHTOKEN", "gstin", g, "username", us, "OTP", otp); m != nil {
		tok = firstNonEmpty(str(m["auth_token"]), str(m["authtoken"]), str(m["AuthToken"]))
		if tok == "" {
			out[len(out)-1].OK, out[len(out)-1].Msg = false, "no auth token field in the answer"
		}
	}
	if tok != "" {
		t := func(name, path string, kv ...string) {
			probe(name, "GET", path, nil, append([]string{"gstin", g, "username", us, "authtoken", tok}, kv...)...)
		}
		t("GSTR-1 B2B 02/2022", "/taxpayerapi/dec/v4.1/returns/gstr1", "action", "B2B", "ret_period", "022022")
		t("GSTR-1 summary 02/2022", "/taxpayerapi/dec/v4.1/returns/gstr1", "action", "RETSUM", "ret_period", "022022")
		t("GSTR-1 HSN 02/2022", "/taxpayerapi/dec/v4.1/returns/gstr1", "action", "HSNSUM", "ret_period", "022022")
		t("GSTR-3B summary 02/2022", "/taxpayerapi/dec/v7.0/returns/gstr3b", "action", "RETSUM", "ret_period", "022022")
		t("GSTR-2A B2B 08/2017", "/taxpayerapi/dec/v2.0/returns/gstr2a", "action", "B2B", "ret_period", "082017")
		t("GSTR-2B 01/2022", "/taxpayerapi/dec/v4.2/returns/gstr2b", "action", "GET2B", "ret_period", "012022", "rtnprd", "012022")
		t("Cash ledger", "/taxpayerapi/dec/v0.3/ledgers", "action", "CASH", "fr_dt", "24-04-2022", "to_dt", "15-05-2022")
		t("Credit ledger", "/taxpayerapi/dec/v0.3/ledgers", "action", "ITC", "fr_dt", "24-04-2022", "to_dt", "15-05-2022")
		t("Ledger balance 02/2022", "/taxpayerapi/dec/v0.3/ledgers", "action", "BAL", "ret_period", "022022")
		t("Return status of the month (taxpayer)", "/taxpayerapi/dec/v1.0/returns", "action", "RETTRACK", "ret_period", "022022")
		t("Return status of the year (taxpayer, fy)", "/taxpayerapi/dec/v1.0/returns", "action", "RETTRACK", "fy", "2021-22")
		t("Return status of the year (taxpayer, fy, R1)", "/taxpayerapi/dec/v1.0/returns", "action", "RETTRACK", "fy", "2021-22", "type", "R1")
		t("Refresh token", ap, "action", "REFRESHTOKEN")
		t("Logout", ap, "action", "LOGOUT")
	}
	if dp := strings.TrimSpace(in.DocPass); dp != "" { // sandbox: everything in the query string, as in TaxPro's sandbox collections
		dg, du := strings.ToUpper(firstNonEmpty(strings.TrimSpace(in.DocGstin), "34AACCC1596Q002")), firstNonEmpty(strings.TrimSpace(in.DocUser), "TaxProEnvPON")
		hosts = tpHosts("doc", "test")
		m := probe("e-Way Bill sign-in", "GET", tpDocPath("ewbauth", false, false), nil, "action", "ACCESSTOKEN", "gstin", dg, "username", du, "ewbpwd", dp)
		if et := firstNonEmpty(str(m["authtoken"]), str(m["authToken"])); et != "" {
			probe("e-Way Bills of today (read only)", "GET", tpDocPath("ewblist", false, false), nil, "action", "GetEwayBillsByDate", "gstin", dg, "username", du, "authtoken", et, "date", time.Now().In(istZone()).Format("02/01/2006"))
		}
		m = probe("e-Invoice sign-in", "GET", tpDocPath("einvauth", false, false), nil, "Gstin", dg, "user_name", du, "eInvPwd", dp)
		var it string
		if d, ok := m["Data"].(map[string]any); ok {
			it = str(d["AuthToken"])
		}
		if it = firstNonEmpty(it, str(m["AuthToken"]), str(m["authToken"])); it != "" {
			probe("e-Invoice GSTIN look-up (read only)", "GET", tpDocPath("einvgstin", false, false)+"29AACCC1596Q000", nil, "Gstin", dg, "user_name", du, "AuthToken", it)
		}
		if in.Generate && dg == "34AACCC1596Q002" { // only ever with TaxPro's own sandbox taxpayer
			// through the same code as a real invoice (tpSession / tpCall / the answer parser), so this proves the whole path
			today, no := time.Now().In(istZone()).Format("02/01/2006"), "MB"+strings.ToUpper(rid(6))
			run := func(name string, x *docCtx, op string, body any, want ...string) map[string]any {
				tok, _, err := x.tpSession()
				if err != nil {
					out = append(out, step{Step: name, Msg: trunc(tpClean(err.Error()), 220)})
					return nil
				}
				d, err := x.tpCall(op, tok, body)
				if err != nil {
					st := step{Step: name, Msg: trunc(tpClean(err.Error()), 260)}
					var de *docError
					if errors.As(err, &de) {
						st.Code = strings.Join(de.Codes, ",")
					}
					out = append(out, st)
					return nil
				}
				st := step{Step: name, OK: true, HTTP: 200, Keys: keysOf(d)}
				for _, k := range want {
					if d[k] == nil {
						st.OK, st.Msg = false, "the answer has no "+k+" – Billing would not read it"
					}
				}
				out = append(out, st)
				return d
			}
			tc := &Client{ID: "tp-selftest", Name: "TaxPro sandbox taxpayer", GSTIN: dg}
			xe := &docCtx{a: a, c: tc, kind: "ewb", prov: "taxpro", env: "test", user: du, pass: dp, tp: cr}
			ewb := map[string]any{"supplyType": "O", "subSupplyType": "1", "subSupplyDesc": "", "docType": "INV", "docNo": no, "docDate": today,
				"fromGstin": dg, "fromTrdName": "welton", "fromAddr1": "2ND CROSS NO 59 19 A", "fromAddr2": "GROUND FLOOR OSBORNE ROAD", "fromPlace": "FRAZER TOWN", "fromPincode": 605001, "actFromStateCode": 34, "fromStateCode": 34,
				"toGstin": "29AACCC1596Q000", "toTrdName": "sthuthya", "toAddr1": "Shree Nilaya", "toAddr2": "Dasarahosahalli", "toPlace": "Beml Nagar", "toPincode": 562160, "actToStateCode": 29, "toStateCode": 29,
				"transactionType": 1, "otherValue": 0, "totalValue": 1000, "cgstValue": 0, "sgstValue": 0, "igstValue": 180, "cessValue": 0, "cessNonAdvolValue": 0, "totInvValue": 1180,
				"transporterId": "", "transporterName": "", "transDocNo": "", "transMode": "1", "transDistance": "362", "transDocDate": "", "vehicleNo": "PVC1234", "vehicleType": "R",
				"itemList": []map[string]any{{"productName": "Mobile phone", "productDesc": "Mobile phone", "hsnCode": 85171300, "quantity": 1, "qtyUnit": "NOS", "cgstRate": 0, "sgstRate": 0, "igstRate": 18, "cessRate": 0, "cessNonadvol": 0, "taxableAmount": 1000}}}
			if d := run("TEST e-way bill "+no+" – generate", xe, "ewbgen", ewb, "ewayBillNo"); d != nil && d["ewayBillNo"] != nil {
				run("TEST e-way bill – cancel", xe, "ewbcancel", map[string]any{"ewbNo": d["ewayBillNo"], "cancelRsnCode": 2, "cancelRmrk": "Test"})
			}
			xi := &docCtx{a: a, c: tc, kind: "einv", prov: "taxpro", env: "test", user: du, pass: dp, tp: cr}
			inv := map[string]any{"Version": "1.1", "TranDtls": map[string]any{"TaxSch": "GST", "SupTyp": "B2B", "RegRev": "N", "IgstOnIntra": "N"},
				"DocDtls":    map[string]any{"Typ": "INV", "No": no, "Dt": today},
				"SellerDtls": map[string]any{"Gstin": dg, "LglNm": "NIC company pvt ltd", "Addr1": "5th block, kuvempu layout", "Loc": "GANDHINAGAR", "Pin": 605001, "Stcd": "34"},
				"BuyerDtls":  map[string]any{"Gstin": "29AWGPV7107B1Z1", "LglNm": "XYZ company pvt ltd", "Pos": "29", "Addr1": "7th block, kuvempu layout", "Loc": "GANDHINAGAR", "Pin": 562160, "Stcd": "29"},
				"ItemList": []map[string]any{{"SlNo": "1", "PrdDesc": "Mobile phone", "IsServc": "N", "HsnCd": "85171300", "Qty": 1, "Unit": "NOS", "UnitPrice": 1000, "TotAmt": 1000, "Discount": 0, "AssAmt": 1000,
					"GstRt": 18, "IgstAmt": 180, "CgstAmt": 0, "SgstAmt": 0, "TotItemVal": 1180}},
				"ValDtls": map[string]any{"AssVal": 1000, "CgstVal": 0, "SgstVal": 0, "IgstVal": 180, "TotInvVal": 1180}}
			if d := run("TEST e-invoice "+no+" – generate IRN", xi, "gen", inv, "Irn", "AckNo", "SignedQRCode"); d != nil && str(d["Irn"]) != "" {
				run("TEST e-invoice – cancel IRN", xi, "cancel", map[string]any{"Irn": d["Irn"], "CnlRsn": "1", "CnlRem": "Test"})
			}
		}
	}
	n, ng := 0, 0
	for _, s := range out {
		if s.OK {
			n++
		} else if s.Gst {
			ng++
		}
	}
	a.audit(r, u, "gsp.taxpro.selftest", "TaxPro GSP", fmt.Sprintf("%d of %d calls accepted", n, len(out)))
	jsonOut(w, 200, map[string]any{"steps": out, "ok": n, "gst": ng, "all": len(out), "gstin": g})
}

// POST /api/gsp/taxpro/probe (admin; SANDBOX only; GET only) {path, query:{…}, headers:{…}, cred:"header"|"query"|"both", session:bool}
// One read-only call to TaxPro's sandbox, to settle how a call must be spelled without a new release each time.
// The ASP ID and password are added on the server and never returned. With session=true the test taxpayer is
// signed in first (test OTP) and gstin / username / authtoken are added. The answer is TaxPro's sandbox test data.
func (a *App) tpProbe(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Path, Cred, Kind string
		Query, Headers   map[string]string
		Session          bool
	}
	readBody(r, &in)
	cr, err := a.tpCreds()
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if cr.env != "test" {
		fail(w, 400, "Probes run on TaxPro's sandbox only.")
		return
	}
	okPath := false
	for _, p := range []string{"/commonapi/", "/taxpayerapi/", "/aspapi/", "/ewaybillapi/", "/eivital/", "/eicore/"} {
		okPath = okPath || strings.HasPrefix(in.Path, p)
	}
	if !okPath || strings.ContainsAny(in.Path, "?#@ ") || strings.Contains(in.Path, "..") {
		fail(w, 400, "Path not allowed.")
		return
	}
	hosts := tpHosts(firstNonEmpty(in.Kind, "gst"), "test")
	q, h := url.Values{}, map[string]string{}
	for k, v := range in.Query {
		q.Set(k, v)
	}
	for k, v := range in.Headers {
		if lk := strings.ToLower(k); lk == "host" || lk == "content-length" || strings.ContainsAny(k+v, "\r\n") {
			continue
		}
		h[k] = v
	}
	if in.Cred == "header" || in.Cred == "both" {
		h["aspid"], h["password"] = cr.id, cr.pass
	}
	if in.Cred != "header" {
		q.Set("aspid", cr.id)
		q.Set("password", cr.pass)
	}
	if in.Session {
		const g, us = "33AANCS2882A1ZG", "TN_NT2.2265"
		base := url.Values{"aspid": {cr.id}, "password": {cr.pass}, "gstin": {g}, "username": {us}}
		b1 := url.Values{"action": {"OTPREQUEST"}}
		b2 := url.Values{"action": {"AUTHTOKEN"}, "OTP": {"575757"}}
		for k, v := range base {
			b1[k], b2[k] = v, v
		}
		tpDo("GET", hosts, "/taxpayerapi/dec/v1.0/authenticate", b1, nil, nil)
		raw, st, _, err := tpDo("GET", hosts, "/taxpayerapi/dec/v1.0/authenticate", b2, nil, nil)
		if err != nil {
			fail(w, 502, err.Error())
			return
		}
		m, ge := tpJSON(raw, st)
		if ge != nil {
			fail(w, 502, "test sign-in: "+ge.Msg)
			return
		}
		q.Set("gstin", g)
		q.Set("username", us)
		q.Set("authtoken", str(m["auth_token"]))
	}
	raw, st, ct, err := tpDo("GET", hosts, in.Path, q, nil, h)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	a.audit(r, u, "gsp.taxpro.probe", "TaxPro GSP", in.Path)
	jsonOut(w, 200, map[string]any{"http": st, "type": trunc(ct, 60), "body": trunc(tpClean(string(raw)), 2500)})
}

/* ---------------- TaxPro encrypted method (GetKey) – public look-ups on LIVE (1.35.0) ----------------
   TaxPro's guide (GetKey API, Search TaxPayer, Track Return):
     POST /aspapi/v1.0/getKey   headers aspid, txn, ip-usr     body {timestamp, signed_content}
          timestamp       ddMMyyyyHHmmssffffff
          signed_content  Base64( RSA-SHA256 signature of aspid+timestamp with the ASP private key )
          answer          enc_key (the session key AspEK, encrypted with the ASP secret key), session_id, validity_min
     look-ups             headers aspid, asp-secret = Base64( AES/ECB/PKCS7( ASP secret key, AspEK ) ), session-id, txn, ip-usr
   The guide does not say how the secret key becomes an AES key or how enc_key is encoded, so the likely forms are
   tried and the one that gives a valid key is used. Not yet proven against TaxPro's servers. */

func tpParseKey(pemText string) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(pemText))
	if blk == nil {
		return nil, errors.New("no PEM block found.")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("it is not an RSA key.")
	}
	if rk, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		return rk, nil
	}
	if strings.Contains(blk.Type, "CERTIFICATE") {
		return nil, errors.New("this is the certificate (.cer), not the private key (.key).")
	}
	return nil, errors.New("the key could not be read (is it password-protected?).")
}

func aesECB(key, data []byte, enc bool) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	bs := c.BlockSize()
	if enc {
		pad := bs - len(data)%bs
		data = append(append([]byte{}, data...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	} else if len(data) == 0 || len(data)%bs != 0 {
		return nil, errors.New("not a whole number of blocks")
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += bs {
		if enc {
			c.Encrypt(out[i:], data[i:i+bs])
		} else {
			c.Decrypt(out[i:], data[i:i+bs])
		}
	}
	if !enc {
		pad := int(out[len(out)-1])
		if pad < 1 || pad > bs || pad > len(out) {
			return nil, errors.New("bad padding")
		}
		for _, b := range out[len(out)-pad:] {
			if int(b) != pad {
				return nil, errors.New("bad padding")
			}
		}
		out = out[:len(out)-pad]
	}
	return out, nil
}

func aesLen(n int) bool { return n == 16 || n == 24 || n == 32 }

// tpOpenMailSecret: TaxPro mails the ASP secret key RSA-encrypted with the ASP certificate (Base64). Opened with the
// private key. Printable text is kept as it is; binary key bytes are kept as Base64 – the form TaxPro's own .NET
// library (TaxProGST.API) expects for AspPassword: Convert.FromBase64String(AspPassword) is the AES key.
func tpOpenMailSecret(pemText, mail string) (string, error) {
	rk, err := tpParseKey(pemText)
	if err != nil {
		return "", err
	}
	ct, err := base64.StdEncoding.DecodeString(mail)
	if err != nil {
		if ct, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(mail, "=")); err != nil {
			return "", errors.New("the mail's text is not Base64")
		}
	}
	var plain []byte
	if plain, err = rsa.DecryptPKCS1v15(nil, rk, ct); err != nil {
		if plain, err = rsa.DecryptOAEP(sha1.New(), nil, rk, ct, nil); err != nil {
			if plain, err = rsa.DecryptOAEP(sha256.New(), nil, rk, ct, nil); err != nil {
				return "", errors.New("RSA decryption failed (wrong private key?)")
			}
		}
	}
	t := strings.TrimSpace(string(plain))
	printable := t != ""
	for _, c := range t {
		if c < 0x21 || c > 0x7e {
			printable = false
			break
		}
	}
	if printable {
		return t, nil
	}
	return base64.StdEncoding.EncodeToString(plain), nil
}

// tpSecretPlains: what goes inside asp-secret. TaxPro's .NET library encrypts Convert.FromBase64String(AspPassword)
// (the key bytes) with AspEK; the plain text is kept as a second try.
func tpSecretPlains(text string) [][]byte {
	var out [][]byte
	if b, err := base64.StdEncoding.DecodeString(text); err == nil && len(b) > 0 {
		out = append(out, b)
	}
	return append(out, []byte(text))
}

// tpKeyForms: the ways a text key may be meant as an AES key (TaxPro's guide does not say which).
func tpKeyForms(s string) [][]byte {
	var out [][]byte
	seen := map[string]bool{}
	add := func(b []byte) {
		if aesLen(len(b)) && !seen[string(b)] {
			seen[string(b)] = true
			out = append(out, b)
		}
	}
	add([]byte(s))
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			add(b)
		}
	}
	if b, err := hex.DecodeString(s); err == nil {
		add(b)
	}
	for _, n := range []int{32, 16, 24} { // shorter text padded with zero bytes, longer text cut
		b := make([]byte, n)
		copy(b, s)
		add(b)
	}
	h := sha256.Sum256([]byte(s))
	add(h[:])
	m5 := md5.Sum([]byte(s))
	add(m5[:])
	return out
}

// tpDescribe: length and kind of characters of a secret – for an error message, never the secret itself.
func tpDescribe(s string) string {
	if s == "" {
		return "not saved"
	}
	kind := "mixed characters"
	switch {
	case strings.Trim(s, "0123456789") == "":
		kind = "digits"
	case strings.Trim(s, "0123456789abcdefABCDEF") == "":
		kind = "hex characters"
	case strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") == "":
		kind = "letters and digits"
	case strings.Trim(s, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ+/=") == "":
		kind = "Base64 characters"
	}
	return fmt.Sprintf("%d characters, %s", len(s), kind)
}

type tpEncCand struct {
	ek   []byte
	text string // the secret key or the password this candidate was opened with
	pt   []byte // what goes into asp-secret (encrypted with the session key)
	how  string
}

type tpEncSess struct {
	id    string
	cands []tpEncCand
	use   int // the candidate TaxPro accepted (or the first)
	exp   time.Time
	owner string // aspid|env
}

var tpEnc struct {
	sync.Mutex
	s *tpEncSess
}

func tpEncDrop() { tpEnc.Lock(); tpEnc.s = nil; tpEnc.Unlock() }

// tpGetKey: the GSP session of the encrypted method, with the candidate session keys (best first).
func tpGetKey(cr tpCred, fresh bool) (*tpEncSess, error) {
	tpEnc.Lock()
	defer tpEnc.Unlock()
	owner := cr.id + "|" + cr.env
	if !fresh && tpEnc.s != nil && tpEnc.s.owner == owner && time.Now().Before(tpEnc.s.exp) {
		return tpEnc.s, nil
	}
	rk, err := tpParseKey(cr.key)
	if err != nil {
		return nil, &gspError{Code: "TPKEY", Msg: "The ASP private key saved in Settings cannot be used: " + err.Error()}
	}
	now := time.Now().In(istZone())
	ts := now.Format("02012006150405") + fmt.Sprintf("%06d", now.Nanosecond()/1000)
	sum := sha256.Sum256([]byte(cr.id + ts))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rk, crypto.SHA256, sum[:])
	if err != nil {
		return nil, &gspError{Code: "TPKEY", Msg: "Could not sign with the ASP private key: " + err.Error()}
	}
	body, _ := json.Marshal(map[string]string{"timestamp": ts, "signed_content": base64.StdEncoding.EncodeToString(sig)})
	raw, st, _, err := tpDo("POST", tpHosts("gst", cr.env), "/aspapi/v1.0/getKey", url.Values{}, body,
		map[string]string{"aspid": cr.id, "txn": rid(16), "ip-usr": "127.0.0.1", "Content-Type": "application/json; charset=utf-8"})
	if err != nil {
		return nil, &gspError{Msg: err.Error()}
	}
	m, ge := tpJSON(raw, st)
	if ge != nil {
		ge.Msg = "TaxPro session (GetKey): " + ge.Msg
		return nil, ge
	}
	ek64, sid := strings.TrimSpace(str(m["enc_key"])), str(m["session_id"])
	if ek64 == "" || sid == "" {
		return nil, &gspError{Code: "TPKEY", Msg: "TaxPro session (GetKey): the answer has no session key – " + trunc(tpClean(str(m["message"])), 120)}
	}
	encB, err := base64.StdEncoding.DecodeString(ek64)
	if err != nil {
		if encB, err = hex.DecodeString(ek64); err != nil {
			return nil, &gspError{Code: "TPKEY", Msg: fmt.Sprintf("TaxPro session (GetKey): the session key is neither Base64 nor hex (%d characters).", len(ek64))}
		}
	}
	// The session key is "encrypted using the ASP password / secret key" (AES/ECB/PKCS7). Try the secret key, then
	// the account password, each in every usual key form. A correct PKCS7 unpadding is the proof of the right form.
	var sure, maybe []tpEncCand
	tried := 0
	for _, src := range []struct{ text, name string }{{cr.secret, "secret key"}, {cr.pass, "password"}} {
		if src.text == "" {
			continue
		}
		for i, k := range tpKeyForms(src.text) {
			tried++
			how := fmt.Sprintf("%s, form %d", src.name, i+1)
			if plain, err := aesECB(k, encB, false); err == nil {
				if aesLen(len(plain)) {
					for _, pt := range tpSecretPlains(src.text) {
						sure = append(sure, tpEncCand{plain, src.text, pt, how})
					}
				} else if f := tpKeyForms(strings.TrimSpace(string(plain))); len(f) > 0 && len(plain) >= 16 && len(plain) <= 64 {
					for _, pt := range tpSecretPlains(src.text) {
						sure = append(sure, tpEncCand{f[0], src.text, pt, how + ", key sent as text"})
					}
				}
			}
			if aesLen(len(encB)) { // sent without padding: any key "opens" it – TaxPro's answer to a look-up decides
				if c, err := aes.NewCipher(k); err == nil {
					plain := make([]byte, len(encB))
					for j := 0; j < len(encB); j += 16 {
						c.Decrypt(plain[j:], encB[j:j+16])
					}
					maybe = append(maybe, tpEncCand{plain, src.text, []byte(src.text), how + ", no padding"})
				}
			}
		}
	}
	cands := append(sure, maybe...)
	if len(cands) > 12 {
		cands = cands[:12]
	}
	if len(cands) == 0 {
		return nil, &gspError{Code: "TPKEY", Msg: fmt.Sprintf("TaxPro gave a session, but its key could not be opened. Details for support: session key %d bytes; ASP secret key %s; ASP password %s; %d forms tried. Fix: Settings › TaxPro GSP › ASP secret key – paste the WHOLE encrypted text from TaxPro's mail (cat ~/aspcert/AspSecret.enc.txt on the NAS) and Save; Billing opens it with the saved private key.",
			len(encB), tpDescribe(cr.secret), tpDescribe(cr.pass), tried)}
	}
	mins := int(num(str(m["validity_min"])))
	if mins < 2 {
		mins = 30
	}
	tpEnc.s = &tpEncSess{id: sid, cands: cands, exp: time.Now().Add(time.Duration(mins-1) * time.Minute), owner: owner}
	return tpEnc.s, nil
}

// tpPublicEnc: GSTIN search / return track through the encrypted method.
func tpPublicEnc(cr tpCred, what, caller, gstin, fy string) (map[string]any, error) {
	refreshed := false
	for {
		ss, err := tpGetKey(cr, refreshed)
		if err != nil {
			return nil, err
		}
		tpEnc.Lock()
		start, n := ss.use, len(ss.cands)
		tpEnc.Unlock()
		var last *gspError
		again := false
		for i := 0; i < n; i++ {
			ci := (start + i) % n
			c := ss.cands[ci]
			as, err := aesECB(c.ek, c.pt, true)
			if err != nil {
				continue
			}
			path, q, _ := tpPublicReq(cr, tpForm{hdr: true}, what, caller, gstin, fy)
			h := map[string]string{"aspid": cr.id, "asp-secret": base64.StdEncoding.EncodeToString(as), "session-id": ss.id, "txn": rid(16),
				"ip-usr": "127.0.0.1", "Content-Type": "application/json; charset=utf-8", "appver": "MukundhaBilling " + version}
			// 1.37.2: LIVE answers GSP005 "Missing Parameter 'GSTIN' in Request Header" – the GSTIN goes in the headers as
			// well as in the query (search: the caller's GSTIN, track: the taxpayer's GSTIN).
			if gh := firstNonEmpty(q.Get("gstin"), caller, gstin); gh != "" {
				h["gstin"] = gh
				if what == "search" {
					h["searchgstin"] = gstin
				} else {
					h["fy"] = fy
				}
			}
			h["action"] = q.Get("action")
			raw, st, _, err := tpDo("GET", tpHosts("gst", cr.env), path, q, nil, h)
			if err != nil {
				return nil, &gspError{Msg: err.Error()}
			}
			m, ge := tpJSON(raw, st)
			if ge == nil || (ge.Code != "GSP017" && ge.Code != "GSP018" && ge.Code != "GSP014A" && ge.Code != "GSP022" && ge.Code != "GSP023") {
				tpEnc.Lock() // TaxPro accepted asp-secret made this way (whatever it answered after that)
				ss.use = ci
				tpEnc.Unlock()
				if ge != nil {
					return nil, ge
				}
				return m, nil
			}
			last = ge
			if (ge.Code == "GSP022" || ge.Code == "GSP023") && !refreshed { // session ended: a new one, once
				again = true
				break
			}
		}
		if again {
			refreshed = true
			continue
		}
		if last != nil {
			last.Msg += fmt.Sprintf(" [encrypted method: %d key form(s) tried; ASP secret key %s]", n, tpDescribe(cr.secret))
			return nil, last
		}
		return nil, &gspError{Code: "TPKEY", Msg: "Could not prepare asp-secret."}
	}
}

// POST /api/gsp/providers (admin) {sandbox, whitebooks} – switch a provider off or on without deleting its keys.
func (a *App) gspProviders(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Sandbox, Whitebooks *bool }
	readBody(r, &in)
	a.st.mu.Lock()
	g := &a.st.GSP
	was := a.st.gspViaL()
	var note []string
	if in.Sandbox != nil && g.SbxOff == *in.Sandbox {
		if !*in.Sandbox && !g.TP.ready() {
			a.st.mu.Unlock()
			fail(w, 400, "Sandbox can be switched off only when TaxPro GSP is set up – otherwise no client could sign in to the GST API.")
			return
		}
		g.SbxOff = !*in.Sandbox
		note = append(note, "Sandbox "+map[bool]string{true: "ON", false: "off"}[*in.Sandbox])
	}
	if in.Whitebooks != nil && g.WB != nil && g.WB.Off == *in.Whitebooks {
		g.WB.Off = !*in.Whitebooks
		note = append(note, "WhiteBooks "+map[bool]string{true: "ON", false: "off"}[*in.Whitebooks])
	}
	now := a.st.gspViaL()
	a.st.persist("gsp")
	a.st.mu.Unlock()
	gspTok.Lock()
	gspTok.tok = ""
	gspTok.Unlock()
	if len(note) > 0 {
		a.audit(r, u, "gsp.providers", "GST providers", strings.Join(note, ", "))
	}
	jsonOut(w, 200, map[string]any{"ok": true, "changed": was != now, "via": now})
}

// POST /api/gsp/taxpro/lookup {gstin} (admin) – one GSTIN look-up through TaxPro, whatever provider is in use:
// the test of the encrypted method. Says which stage failed.
func (a *App) tpLookup(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Gstin string }
	readBody(r, &in)
	in.Gstin = strings.ToUpper(strings.TrimSpace(in.Gstin))
	if len(in.Gstin) != 15 {
		fail(w, 400, "Enter a 15-character GSTIN.")
		return
	}
	cr, err := a.tpCreds()
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	m, err := tpPublic(cr, "search", firstNonEmpty(cr.gstin, in.Gstin), in.Gstin, "")
	how := map[bool]string{true: "encrypted method", false: "simple method"}[cr.key != "" && cr.env == "live"]
	a.audit(r, u, "gsp.taxpro.lookup", in.Gstin, how)
	if err != nil {
		jsonOut(w, 200, map[string]any{"ok": false, "msg": "Look-up through TaxPro (" + how + ") failed: " + err.Error()})
		return
	}
	jsonOut(w, 200, map[string]any{"ok": true, "msg": fmt.Sprintf("Look-up through TaxPro (%s) works: %s – %s, %s.", how, in.Gstin, firstNonEmpty(str(m["tradeNam"]), str(m["lgnm"]), "name not given"), firstNonEmpty(str(m["sts"]), "status not given"))})
}

// tpTrackTaxpayer: filing status through the client's own GST session (OTP). The GSTN guide gives the track call
// with a return period or a financial year; TaxPro's spelling is not documented, so the forms are tried in turn
// and the one that answers is remembered. per = MMYYYY (one month) or fy = 2026-27 (the whole year).
var tpTrackForm atomic.Int32

// tpFY: TaxPro wants the year as 2026-27; Billing's own requests carry "FY 2026-27" (1.38.0 – RTN_22 fix).
func tpFY(fy string) string {
	fy = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(fy), "FY"), "fy"))
	if len(fy) == 9 && fy[4] == '-' { // 2026-2027
		fy = fy[:5] + fy[7:]
	}
	return fy
}

func tpTrackTaxpayer(get func(string, url.Values) (map[string]any, error), tq func(...string) url.Values, per, fy string) (map[string]any, error) {
	fy = tpFY(fy)
	if fy == "" && len(per) == 6 {
		y, m := 0, 0
		fmt.Sscanf(per[2:], "%d", &y)
		fmt.Sscanf(per[:2], "%d", &m)
		if m < 4 {
			y--
		}
		fy = fmt.Sprintf("%d-%02d", y, (y+1)%100)
	}
	type form struct {
		path string
		kv   []string
	}
	var forms []form
	if per != "" {
		forms = append(forms, form{"/taxpayerapi/dec/v1.0/returns", []string{"action", "RETTRACK", "ret_period", per}})
	}
	forms = append(forms,
		form{"/taxpayerapi/dec/v1.0/returns", []string{"action", "RETTRACK", "fy", fy}},
		form{"/taxpayerapi/dec/v1.0/returns", []string{"action", "RETTRACK", "fy", fy, "type", "R1"}},
		form{"/taxpayerapi/dec/v0.3/returns", []string{"action", "RETTRACK", "fy", fy}},
		form{"/taxpayerapi/dec/v1.1/returns", []string{"action", "RETTRACK", "fy", fy}})
	if per != "" {
		forms = append(forms, form{"/taxpayerapi/dec/v1.0/returns", []string{"action", "RETTRACK", "ret_period", per, "type", "R1"}})
	}
	var first error
	start := int(tpTrackForm.Load()) % len(forms)
	for i := 0; i < len(forms); i++ {
		n := (start + i) % len(forms)
		m, err := get(forms[n].path, tq(forms[n].kv...))
		if err == nil {
			tpTrackForm.Store(int32(n))
			return m, nil
		}
		var ge *gspError
		if errors.As(err, &ge) && (ge.Code == "NOSESSION" || ge.Code == "GSP053" || ge.Code == "GSP054" || ge.Code == "GSP019" || ge.HTTP == 401) {
			return nil, err // sign-in or credit problem: the other forms would fail the same way
		}
		if first == nil {
			first = err
		}
	}
	return nil, first
}
