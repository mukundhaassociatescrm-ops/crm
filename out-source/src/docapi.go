package main

// e-Invoice (IRN) and e-Way Bill generation through a GSP API (1.19.0).
//
// Two providers, chosen by the admin (Settings › GST filing › e-Invoice & e-Way Bill):
//
//   WhiteBooks (api.whitebooks.in / apisandbox.whitebooks.in) – headers client_id, client_secret, ip_address, gstin, query email
//     e-Invoice  GET  /einvoice/authenticate                       username + password headers → data.AuthToken
//                POST /einvoice/type/GENERATE/version/V1_03         auth-token + username headers, body = NIC e-invoice schema 1.1
//                POST /einvoice/type/CANCEL/version/V1_03           {Irn, CnlRsn, CnlRem}
//     e-Way Bill GET  /ewaybillapi/v1.03/authenticate?username&password   (no token kept – WhiteBooks keeps the NIC session)
//                POST /ewaybillapi/v1.03/ewayapi/genewaybill        body = NIC e-way bill API schema
//                POST /ewaybillapi/v1.03/ewayapi/canewb             {ewbNo, cancelRsnCode, cancelRmrk}
//
//   Sandbox (api.sandbox.co.in / test-api.sandbox.co.in) – x-api-key + platform JWT (POST /authenticate) in "authorization"
//     e-Invoice  POST /gst/compliance/e-invoice/tax-payer/authenticate  {username,password,gstin} → data.access_token
//                POST /gst/compliance/e-invoice/tax-payer/invoice       (e-invoice token in "authorization")
//                POST /gst/compliance/e-invoice/tax-payer/invoice/{irn}/cancel
//     e-Way Bill POST /gst/compliance/e-way-bill/tax-payer/authenticate {username,password,gstin} → data.access_token
//                POST /gst/compliance/e-way-bill/consignor/bill
//                POST /gst/compliance/e-way-bill/consignor/bill/{ewb}/cancel
//
// The NIC API user (username / password) of each client is created on the e-invoice / e-way bill portal under
// API Registration › "Through GSP", choosing the provider; it is stored sealed with the client (never sent to the browser).
// Who may generate is set by the admin: staff (all) and client logins (each login ticked separately); cancelling is
// admin only unless staff are allowed.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type docAPIConf struct {
	Provider        string `json:"provider"` // whitebooks | sandbox | "" (off)
	WBEinvIDEnc     string `json:"wbEinvIdEnc,omitempty"`
	WBEinvSecretEnc string `json:"wbEinvSecretEnc,omitempty"`
	WBEwbIDEnc      string `json:"wbEwbIdEnc,omitempty"`
	WBEwbSecretEnc  string `json:"wbEwbSecretEnc,omitempty"`
	// Sandbox (sandbox.co.in) keys only for e-invoice / e-way bill (1.19.1); blank = the GST filing keys.
	SbxKeyEnc    string `json:"sbxKeyEnc,omitempty"`
	SbxSecretEnc string `json:"sbxSecretEnc,omitempty"`
	// Environment of this feature: "" = same as the provider card; test | live.
	Env         string `json:"env,omitempty"`
	StaffEinv   bool   `json:"staffEinv"`
	StaffEwb    bool   `json:"staffEwb"`
	StaffCancel bool   `json:"staffCancel"`
	ClientEinv  bool   `json:"clientEinv"`
	ClientEwb   bool   `json:"clientEwb"`
	Updated     int64  `json:"updated"`
	UpdatedBy   string `json:"updatedBy"`
}

// docAllowed: may this login generate (or cancel) e-invoices / e-way bills? kind einv | ewb. Lock held by caller (read).
func (a *App) docAllowed(u *User, kind string, cancel bool) bool {
	d := a.st.GSP.Doc
	if d == nil || d.Provider == "" {
		return false
	}
	if u.Role == "admin" {
		return true
	}
	if cancel {
		return u.Role != "client" && d.StaffCancel
	}
	if u.Role == "client" {
		if kind == "einv" {
			return d.ClientEinv && u.ApiEinv
		}
		return d.ClientEwb && u.ApiEwb
	}
	if kind == "einv" {
		return d.StaffEinv
	}
	return d.StaffEwb
}

func (a *App) docPerms(u *User) map[string]any {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	d := a.st.GSP.Doc
	p := ""
	if d != nil {
		p = d.Provider
	}
	return map[string]any{"provider": p, "einv": a.docAllowed(u, "einv", false), "ewb": a.docAllowed(u, "ewb", false),
		"cancel": a.docAllowed(u, "einv", true)}
}

/* ---------------- sessions ---------------- */

type docSess struct {
	tok string
	exp time.Time
}

var docSessions = struct {
	sync.Mutex
	m map[string]docSess
}{m: map[string]docSess{}}

func docSessKey(prov, kind, cid, env string) string { return prov + "|" + kind + "|" + cid + "|" + env }

type docError struct {
	Codes []string
	Msg   string
	Info  any // InfoDtls (duplicate IRN details)
}

func (e *docError) Error() string {
	var parts []string
	for _, c := range e.Codes {
		if t := nicErrText[c]; t != "" && !strings.Contains(e.Msg, t) {
			parts = append(parts, c+": "+t)
		} else {
			parts = append(parts, c)
		}
	}
	m := strings.TrimSpace(e.Msg)
	if len(parts) > 0 {
		if m != "" {
			return m + " (" + strings.Join(parts, "; ") + ")"
		}
		return "Refused: " + strings.Join(parts, "; ")
	}
	return firstNonEmpty(m, "The portal refused the request.")
}

func (e *docError) has(code string) bool {
	for _, c := range e.Codes {
		if c == code {
			return true
		}
	}
	return strings.Contains(e.Msg, code)
}

// docParse reads any of the reply shapes (WhiteBooks, Sandbox, NIC inside either).
func docParse(raw []byte, httpStatus int) (map[string]any, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		if httpStatus >= 400 {
			return nil, &docError{Msg: fmt.Sprintf("The provider answered %d: %s", httpStatus, trunc(strings.TrimSpace(string(raw)), 200))}
		}
		return nil, &docError{Msg: "Unreadable answer from the provider: " + trunc(strings.TrimSpace(string(raw)), 200)}
	}
	inner := m
	if t := m["access_token"]; t != nil && httpStatus < 400 { // Sandbox platform sign-in answers at the top level
		return map[string]any{"access_token": t}, nil
	}
	if d, ok := m["data"].(map[string]any); ok && (m["transaction_id"] != nil || m["timestamp"] != nil || m["code"] != nil) { // Sandbox envelope
		inner = d
	}
	sub := func(v any) map[string]any {
		switch x := v.(type) {
		case map[string]any:
			return x
		case string:
			var mm map[string]any
			if json.Unmarshal([]byte(x), &mm) == nil {
				return mm
			}
		}
		return nil
	}
	ok := false
	var data map[string]any
	switch {
	case str(inner["Status"]) == "1" || str(inner["Status"]) == "ACT" && inner["Irn"] != nil:
		ok, data = true, sub(inner["Data"])
		if data == nil {
			data = inner
		}
	case func() bool {
		s := strings.ToLower(str(inner["status_cd"]))
		return s == "1" || s == "sucess" || s == "success"
	}():
		ok, data = true, sub(inner["data"])
	case str(inner["status"]) == "1":
		ok, data = true, sub(inner["data"])
	case inner["access_token"] != nil && str(inner["Status"]) != "0":
		ok, data = true, inner
	case pdfURLOf(inner) != "" && str(inner["status"]) != "0": // Sandbox PDF APIs: {"@entity": "...pdf", "e-way-bill_pdf_url": ...}
		ok, data = true, inner
	}
	if ok && httpStatus < 400 {
		if data == nil {
			data = map[string]any{}
		}
		if info, has := inner["InfoDtls"]; has && info != nil {
			data["_info"] = info
		}
		return data, nil
	}
	// errors
	e := &docError{}
	addList := func(v any) {
		for _, x := range jarr(v) {
			e.Codes = append(e.Codes, str(x["ErrorCode"]))
			if msg := str(x["ErrorMessage"]); msg != "" && !strings.Contains(e.Msg, msg) {
				e.Msg = strings.TrimSpace(e.Msg + " " + msg)
			}
		}
	}
	addList(inner["ErrorDetails"])
	if sd := str(inner["status_desc"]); sd != "" {
		var arr []any
		if json.Unmarshal([]byte(sd), &arr) == nil {
			addList(arr)
		} else if !strings.Contains(e.Msg, sd) {
			e.Msg = strings.TrimSpace(e.Msg + " " + sd)
		}
	}
	if er, ok := inner["error"].(map[string]any); ok {
		if c := str(er["error_cd"]); c != "" {
			e.Codes = append(e.Codes, c)
		}
		if c := strings.Trim(str(er["errorCodes"]), ", "); c != "" {
			for _, x := range strings.Split(c, ",") {
				e.Codes = append(e.Codes, strings.TrimSpace(x))
			}
		}
		if msg := str(er["message"]); msg != "" {
			if mm := sub(msg); mm != nil && mm["errorCodes"] != nil {
				for _, x := range strings.Split(strings.Trim(str(mm["errorCodes"]), ", "), ",") {
					e.Codes = append(e.Codes, strings.TrimSpace(x))
				}
			} else {
				e.Msg = strings.TrimSpace(e.Msg + " " + msg)
			}
		}
	}
	if e.Msg == "" {
		e.Msg = firstNonEmpty(str(m["message"]), str(inner["message"]), str(inner["info"]))
	}
	// schema errors ("Invalid request body"): add the field details the provider sends, if any
	for _, k := range []string{"errors", "error_details", "details", "validation_errors"} {
		if v, ok := m[k]; ok && v != nil {
			if b, err := json.Marshal(v); err == nil && len(b) > 2 {
				e.Msg = strings.TrimSpace(e.Msg + " – " + trunc(string(b), 300))
			}
		}
	}
	if info, has := inner["InfoDtls"]; has {
		e.Info = info
	}
	if len(e.Codes) == 0 && e.Msg == "" {
		e.Msg = fmt.Sprintf("The provider answered %d with no details.", httpStatus)
	}
	return nil, e
}

var docHTTP = &http.Client{Timeout: 60 * time.Second}

func docDo(method, u string, hdr map[string]string, body any) (map[string]any, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("accept", "application/json")
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	for k, v := range hdr {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	res, err := docHTTP.Do(req)
	if err != nil {
		return nil, &docError{Msg: "The provider did not answer (" + trunc(err.Error(), 120) + "). If this was a generate, check the portal before trying again."}
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 20<<20))
	return docParse(raw, res.StatusCode)
}

/* ---------------- provider plumbing ---------------- */

type docCtx struct {
	a      *App
	c      *Client
	kind   string // einv | ewb
	prov   string
	env    string
	user   string
	pass   string
	wbID   string
	wbSec  string
	wbMail string
	base   string // provider base URL for this feature
	sbKey  string
	sbSec  string
	tp     tpCred // TaxPro GSP (1.33.0)
}

var docPlat = struct {
	sync.Mutex
	m map[string]docSess
}{m: map[string]docSess{}}

// sbPlatform: Sandbox platform token for the keys of this feature.
func (x *docCtx) sbPlatform(fresh bool) (string, error) {
	k := x.sbKey + "|" + x.base
	docPlat.Lock()
	defer docPlat.Unlock()
	if s, ok := docPlat.m[k]; ok && !fresh && time.Now().Before(s.exp) {
		return s.tok, nil
	}
	d, err := docDo("POST", x.base+"/authenticate", map[string]string{"x-api-key": x.sbKey, "x-api-secret": x.sbSec, "x-api-version": "1.0.0"}, nil)
	if err != nil {
		return "", fmt.Errorf("Sandbox sign-in failed (check the API key / secret and the environment): %w", err)
	}
	tok := str(d["access_token"])
	if tok == "" {
		return "", errors.New("Sandbox sign-in failed: no token in the answer")
	}
	docPlat.m[k] = docSess{tok, time.Now().Add(23 * time.Hour)}
	return tok, nil
}

// docContext: provider, keys and the client's NIC API user. Caller must NOT hold the lock.
func (a *App) docContext(c *Client, kind string) (*docCtx, error) {
	a.st.mu.RLock()
	d := a.st.GSP.Doc
	var cp docAPIConf
	if d != nil {
		cp = *d
	}
	rt := a.st.routeL(kind) // 1.38.0: e-invoice and e-way bill may each have their own provider
	wbWho := "wb"
	if rt == "perione" || rt == "" && cp.Provider == "perione" {
		wbWho = "po"
	}
	wb := a.st.wbConfOf(wbWho)
	var wbc wbConf
	if wb != nil {
		wbc = *wb
	}
	env := a.st.GSP.Env
	gk, gs := a.st.GSP.KeyEnc, a.st.GSP.SecretEnc
	pl := c.Portal
	pilot := a.st.GSP.TPClients[c.ID] && a.st.GSP.TP.ready()
	a.st.mu.RUnlock()
	x := &docCtx{a: a, c: c, kind: kind, prov: cp.Provider}
	if rt != "" {
		x.prov = rt
	}
	if pilot { // 1.34.0: a TaxPro pilot client uses TaxPro for e-invoice / e-way bill too (its API user is registered under TaxPro)
		x.prov = "taxpro"
	}
	if x.prov == "" {
		return nil, errors.New("e-Invoice / e-Way Bill API is not switched on – admin: Settings › GST filing (GSP & AI).")
	}
	if x.prov == "gstzen" { // the NIC API user of each GSTIN is kept in the GSTZen account
		if len(c.GSTIN) != 15 {
			return nil, errors.New(c.Name + " has no GSTIN.")
		}
		x.env = "live"
		return x, nil
	}
	user, enc, label := pl.EinvApiUser, pl.EinvApiPassEnc, "e-Invoice"
	if kind == "ewb" {
		user, enc, label = pl.EwbApiUser, pl.EwbApiPassEnc, "e-Way Bill"
	}
	if user == "" || enc == "" {
		return nil, fmt.Errorf("The %s API user of %s is not saved – Clients › Edit › Portal logins › API user (through GSP %s).", label, c.Name, map[string]string{"whitebooks": "WhiteBooks", "perione": "PeriOne", "sandbox": "Sandbox / Quicko", "taxpro": "TaxPro GSP – Chartered Information Systems"}[x.prov])
	}
	pass, err := openText(enc)
	if err != nil {
		return nil, err
	}
	x.user, x.pass = user, pass
	if len(c.GSTIN) != 15 {
		return nil, errors.New(c.Name + " has no GSTIN.")
	}
	switch x.prov {
	case "whitebooks", "perione":
		idEnc, secEnc := wbc.IDEnc, wbc.SecretEnc
		if x.prov == "whitebooks" && kind == "einv" && cp.WBEinvIDEnc != "" {
			idEnc, secEnc = cp.WBEinvIDEnc, cp.WBEinvSecretEnc
		}
		if x.prov == "whitebooks" && kind == "ewb" && cp.WBEwbIDEnc != "" {
			idEnc, secEnc = cp.WBEwbIDEnc, cp.WBEwbSecretEnc
		}
		if idEnc == "" || secEnc == "" || wbc.Email == "" {
			if x.prov == "perione" {
				return nil, errors.New("PeriOne keys are not set – admin: Settings › GST filing (GSP & AI) › PeriOne (e-mail + client ID / secret).")
			}
			return nil, errors.New("WhiteBooks keys are not set – admin: Settings › GST filing (GSP & AI) › WhiteBooks (e-mail + client ID / secret, or the e-Invoice / e-Way Bill product keys).")
		}
		if x.wbID, err = openText(idEnc); err != nil {
			return nil, err
		}
		if x.wbSec, err = openText(secEnc); err != nil {
			return nil, err
		}
		x.wbMail, x.env = wbc.Email, firstNonEmpty(wbc.Env, "sandbox")
		if cp.Env != "" {
			x.env = map[string]string{"test": "sandbox", "live": "live"}[cp.Env]
		}
		x.base = wbHost(wbWho, x.env)
	case "sandbox":
		ke, se := gk, gs
		if cp.SbxKeyEnc != "" {
			ke, se = cp.SbxKeyEnc, cp.SbxSecretEnc
		}
		if ke == "" || se == "" {
			return nil, errors.New("Sandbox keys are not set – admin: Settings › GST filing › e-Invoice & e-Way Bill (Sandbox keys), or the GSP keys of GST filing.")
		}
		if x.sbKey, err = openText(ke); err != nil {
			return nil, err
		}
		if x.sbSec, err = openText(se); err != nil {
			return nil, err
		}
		x.env = firstNonEmpty(cp.Env, env, "test")
		x.base = map[string]string{"live": "https://api.sandbox.co.in", "test": "https://test-api.sandbox.co.in"}[x.env]
		if b := os.Getenv("MB_GSP_BASE"); b != "" {
			x.base = strings.TrimRight(b, "/")
		}
	case "taxpro":
		if x.tp, err = a.tpCreds(); err != nil {
			return nil, err
		}
		x.env = firstNonEmpty(cp.Env, x.tp.env, "test")
		x.base = tpHosts("doc", x.env)[0]
	default:
		return nil, errors.New("Unknown provider.")
	}
	return x, nil
}

func (x *docCtx) wbHdr(extra map[string]string) map[string]string {
	h := map[string]string{"client_id": x.wbID, "client_secret": x.wbSec, "ip_address": wbIP(), "gstin": x.c.GSTIN}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func (x *docCtx) wbURL(path string, q url.Values) string {
	if q == nil {
		q = url.Values{}
	}
	q.Set("email", x.wbMail)
	return x.base + path + "?" + q.Encode()
}

// session: sign in (or reuse) for this client and kind.
func (x *docCtx) session(fresh bool) (string, error) {
	key := docSessKey(x.prov, x.kind, x.c.ID, x.env)
	docSessions.Lock()
	s, ok := docSessions.m[key]
	docSessions.Unlock()
	if ok && !fresh && time.Now().Before(s.exp) {
		return s.tok, nil
	}
	var tok string
	exp := time.Now().Add(5*time.Hour + 30*time.Minute)
	switch x.prov {
	case "taxpro":
		var err error
		if tok, exp, err = x.tpSession(); err != nil {
			return "", err
		}
	case "gstzen":
		tok = "zn-key"
	case "whitebooks", "perione":
		if x.kind == "einv" {
			d, err := docDo("GET", x.wbURL("/einvoice/authenticate", nil), x.wbHdr(map[string]string{"username": x.user, "password": x.pass}), nil)
			if err != nil {
				return "", fmt.Errorf("e-Invoice sign-in failed: %w", err)
			}
			tok = firstNonEmpty(str(d["AuthToken"]), str(d["authToken"]), str(d["auth_token"]))
			if tok == "" {
				return "", errors.New("e-Invoice sign-in failed: no AuthToken in the answer")
			}
			if t, err := time.ParseInLocation("2006-01-02 15:04:05", str(d["TokenExpiry"]), istZone()); err == nil && t.After(time.Now()) {
				exp = t.Add(-5 * time.Minute)
			}
		} else {
			q := url.Values{"username": {x.user}, "password": {x.pass}}
			if _, err := docDo("GET", x.wbURL("/ewaybillapi/v1.03/authenticate", q), x.wbHdr(nil), nil); err != nil {
				return "", fmt.Errorf("e-Way Bill sign-in failed: %w", err)
			}
			tok = "wb-session"
		}
	case "sandbox":
		pt, err := x.sbPlatform(fresh)
		if err != nil {
			return "", err
		}
		key := x.sbKey
		path := "/gst/compliance/e-invoice/tax-payer/authenticate?force=" + strconv.FormatBool(fresh)
		if x.kind == "ewb" {
			path = "/gst/compliance/e-way-bill/tax-payer/authenticate"
		}
		d, err := docDo("POST", x.base+path, map[string]string{"authorization": pt, "x-api-key": key, "x-api-version": "1.0.0"},
			map[string]string{"username": x.user, "password": x.pass, "gstin": x.c.GSTIN})
		if err != nil {
			return "", fmt.Errorf("%s sign-in failed: %w", map[string]string{"einv": "e-Invoice", "ewb": "e-Way Bill"}[x.kind], err)
		}
		tok = str(d["access_token"])
		if tok == "" {
			return "", errors.New("sign-in failed: no access token in the answer")
		}
		if e := anyNum(d["expiry"]); e > 1e12 {
			if t := time.UnixMilli(int64(e)); t.After(time.Now()) {
				exp = t.Add(-10 * time.Minute)
			}
		}
	}
	docSessions.Lock()
	docSessions.m[key] = docSess{tok, exp}
	docSessions.Unlock()
	return tok, nil
}

// call: one signed-in call; on "invalid token" (1005 / 238) sign in again once.
func (x *docCtx) call(method, op string, body any, pathArg string) (map[string]any, error) {
	for try := 0; try < 2; try++ {
		tok, err := x.session(try == 1)
		if err != nil {
			return nil, err
		}
		var u string
		var hdr map[string]string
		if x.prov == "gstzen" {
			return x.a.znDoc(x.c.GSTIN, op, body)
		}
		if x.prov == "taxpro" {
			d, err := x.tpCall(op, tok, body)
			var de *docError
			if err != nil && errors.As(err, &de) && try == 0 && (de.has("1005") || de.has("238") || de.has("GSP102") || strings.Contains(strings.ToLower(de.Msg), "invalid token")) {
				continue
			}
			return d, err
		}
		switch x.prov {
		case "whitebooks", "perione":
			p := map[string]string{"gen": "/einvoice/type/GENERATE/version/V1_03", "cancel": "/einvoice/type/CANCEL/version/V1_03",
				"ewbgen": "/ewaybillapi/v1.03/ewayapi/genewaybill", "ewbcancel": "/ewaybillapi/v1.03/ewayapi/canewb"}[op]
			u = x.wbURL(p, nil)
			hdr = x.wbHdr(map[string]string{"username": x.user})
			if x.kind == "einv" {
				hdr["auth-token"] = tok
			}
		case "sandbox":
			key := x.sbKey
			p := map[string]string{"gen": "/gst/compliance/e-invoice/tax-payer/invoice", "cancel": "/gst/compliance/e-invoice/tax-payer/invoice/" + url.PathEscape(pathArg) + "/cancel",
				"ewbgen": "/gst/compliance/e-way-bill/consignor/bill", "ewbcancel": "/gst/compliance/e-way-bill/consignor/bill/" + url.PathEscape(pathArg) + "/cancel"}[op]
			u = x.base + p
			hdr = map[string]string{"authorization": tok, "x-api-key": key, "x-api-version": "1.0.0"}
		}
		d, err := docDo(method, u, hdr, body)
		var de *docError
		if err != nil && errors.As(err, &de) && try == 0 && (de.has("1005") || de.has("238") || strings.Contains(strings.ToLower(de.Msg), "invalid token")) {
			continue
		}
		return d, err
	}
	return nil, errors.New("sign-in did not hold")
}

/* ---------------- payloads ---------------- */

func ewbAPIBody(bill ojson) map[string]any {
	ren := map[string]string{"actualFromStateCode": "actFromStateCode", "actualToStateCode": "actToStateCode", "transType": "transactionType",
		"TotNonAdvolVal": "cessNonAdvolValue", "OthValue": "otherValue"}
	out := map[string]any{}
	for _, kv := range bill {
		k := kv.k
		if k == "userGstin" || k == "mainHsnCode" {
			continue
		}
		if n, ok := ren[k]; ok {
			k = n
		}
		if k == "itemList" {
			var items []map[string]any
			if arr, ok := kv.v.([]ojson); ok {
				for _, it := range arr {
					m := map[string]any{}
					for _, f := range it {
						switch f.k {
						case "itemNo":
							continue
						case "cessNonAdvol":
							m["cessNonadvol"] = f.v
						case "hsnCode":
							m["hsnCode"] = atoiSafe(fmt.Sprint(f.v))
						default:
							if n, ok := f.v.(float64); ok && n < 0 { // rate not given
								f.v = 0.0
							}
							m[f.k] = f.v
						}
					}
					items = append(items, m)
				}
			}
			out["itemList"] = items
			continue
		}
		out[k] = kv.v
	}
	if v, ok := out["transMode"].(float64); ok {
		out["transMode"] = strconv.Itoa(int(v))
	}
	if v, ok := out["transDistance"].(float64); ok {
		out["transDistance"] = strconv.Itoa(int(v))
	}
	if v, ok := out["subSupplyType"].(float64); ok {
		out["subSupplyType"] = strconv.Itoa(int(v))
	}
	for _, k := range []string{"fromStateCode", "toStateCode", "actFromStateCode", "actToStateCode", "fromPincode", "toPincode", "transactionType"} {
		if v, ok := out[k].(float64); ok {
			out[k] = int(v)
		}
	}
	// 1.22.3: the providers check the body against the NIC schema – an optional field sent as "" (e.g. transporterId)
	// fails its pattern ("Invalid request body"), and amounts must be in paise (multipleOf 0.01), rates multipleOf 0.001.
	for k, v := range out {
		if sv, ok := v.(string); ok && strings.TrimSpace(sv) == "" && !ewbRequired[k] {
			delete(out, k)
		}
		if f, ok := v.(float64); ok {
			out[k] = r2(f)
		}
	}
	if items, ok := out["itemList"].([]map[string]any); ok {
		for _, m := range items {
			for k, v := range m {
				if sv, ok := v.(string); ok && strings.TrimSpace(sv) == "" {
					delete(m, k)
					continue
				}
				if f, ok := v.(float64); ok {
					if strings.HasSuffix(k, "Rate") {
						m[k] = math.Round(f*1000) / 1000
					} else if k != "hsnCode" {
						m[k] = r2(f)
					}
				}
			}
			if u, ok := m["qtyUnit"].(string); ok && len(u) != 3 {
				m["qtyUnit"] = "OTH"
			}
		}
	}
	return out
}

var ewbRequired = map[string]bool{"supplyType": true, "subSupplyType": true, "docType": true, "docNo": true, "docDate": true, "fromGstin": true,
	"toGstin": true, "transDistance": true}

var reEwbVeh = regexp.MustCompile(`^[A-Z0-9]{7,15}$`)
var reEwbTrans = regexp.MustCompile(`^[0-9]{2}[0-9A-Z]{13}$`)

// ewbAPICheck: the NIC / provider rules that would otherwise come back as "Invalid request body".
func ewbAPICheck(b map[string]any) []string {
	var e []string
	pin := func(k, label string) {
		if n, _ := b[k].(int); n < 100000 || n > 999999 {
			e = append(e, label+" PIN code is missing or wrong (6 digits)")
		}
	}
	pin("fromPincode", "Dispatch-from")
	pin("toPincode", "Ship-to")
	if no, _ := b["docNo"].(string); len(no) > 16 {
		e = append(e, "document number is longer than 16 characters (NIC limit)")
	}
	if d, _ := strconv.Atoi(fmt.Sprint(b["transDistance"])); d > 4000 {
		e = append(e, "distance must be below 4000 km")
	}
	if v, ok := b["vehicleNo"].(string); ok && !reEwbVeh.MatchString(v) {
		e = append(e, "vehicle number "+v+" is not valid (7–15 letters / digits, no spaces)")
	}
	if t, ok := b["transporterId"].(string); ok && !reEwbTrans.MatchString(t) {
		e = append(e, "transporter ID "+t+" is not a 15-character GSTIN / TRANSIN")
	}
	if _, hasVeh := b["vehicleNo"]; !hasVeh {
		if _, hasT := b["transporterId"]; !hasT {
			e = append(e, "enter the vehicle number (Part B) or the transporter ID")
		}
	}
	if items, _ := b["itemList"].([]map[string]any); len(items) == 0 {
		e = append(e, "no items")
	} else {
		for i, m := range items {
			if h, _ := m["hsnCode"].(int); h < 1000 {
				e = append(e, fmt.Sprintf("item %d: HSN code missing", i+1))
			}
		}
	}
	return e
}

/* ---------------- endpoints ---------------- */

func (a *App) docVoucher(w http.ResponseWriter, u *User, id string) (*Voucher, *Client) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	v := a.st.Vouchers[id]
	if v == nil || !u.canClient(v.ClientID) {
		fail(w, 404, "Document not found.")
		return nil, nil
	}
	c := a.st.Clients[v.ClientID]
	if c == nil {
		fail(w, 404, "Client not found.")
		return nil, nil
	}
	cp := *v
	return &cp, c
}

func docFail(w http.ResponseWriter, err error) {
	var de *docError
	if errors.As(err, &de) {
		jsonOut(w, 422, map[string]any{"error": de.Error(), "codes": de.Codes})
		return
	}
	fail(w, 400, err.Error())
}

// POST /api/docapi/einv {id, action: generate|cancel, reason, remark}
func (a *App) docEinv(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, Action, Reason, Remark string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	cancel := in.Action == "cancel"
	a.st.mu.RLock()
	ok := a.docAllowed(u, "einv", cancel)
	a.st.mu.RUnlock()
	if !ok {
		fail(w, 403, map[bool]string{true: "Only the admin can cancel an IRN (Settings › GST filing).", false: "You are not allowed to generate e-invoices – ask the admin."}[cancel])
		return
	}
	v, c := a.docVoucher(w, u, in.ID)
	if v == nil {
		return
	}
	x, err := a.docContext(c, "einv")
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if cancel {
		if v.IRN == "" || v.IrnCancel != "" {
			fail(w, 400, "This document has no active IRN.")
			return
		}
		rsn := map[string]string{"1": "1", "2": "2", "3": "3", "4": "4"}[in.Reason]
		if rsn == "" {
			fail(w, 400, "Choose the reason.")
			return
		}
		d, err := x.call("POST", "cancel", map[string]string{"Irn": v.IRN, "CnlRsn": rsn, "CnlRem": trunc(firstNonEmpty(strings.TrimSpace(in.Remark), "Cancelled"), 100)}, v.IRN)
		if err != nil {
			docFail(w, err)
			return
		}
		on := time.Now().In(istZone()).Format("2006-01-02")
		a.st.mu.Lock()
		if vv := a.st.Vouchers[v.ID]; vv != nil {
			vv.IrnCancel = on
			vv.UpdatedBy, vv.UpdatedAt = u.Name, now()
		}
		a.st.persist("vouchers")
		a.st.mu.Unlock()
		a.audit(r, u, "einv.cancel", voucherTitles[v.Type]+" "+v.No, c.Name+" · IRN "+trunc(v.IRN, 12)+"… · "+str(d["CancelDate"]))
		jsonOut(w, 200, map[string]any{"ok": true, "cancelDate": str(d["CancelDate"])})
		return
	}
	// generate
	if v.Status == "cancelled" {
		fail(w, 400, "A cancelled document cannot get an IRN.")
		return
	}
	if v.IRN != "" && v.IrnCancel == "" {
		fail(w, 400, "This document already has an IRN.")
		return
	}
	if !isOutward(v.Type) || v.BillTo.GSTIN == "" {
		fail(w, 400, "e-Invoices are only for sales invoices, credit and debit notes to registered buyers (B2B / SEZ / exports).")
		return
	}
	a.st.mu.RLock()
	list := a.einvJSON(c, []*Voucher{v})
	a.st.mu.RUnlock()
	if len(list) == 0 {
		fail(w, 400, "Nothing to send for this document.")
		return
	}
	d, err := x.call("POST", "gen", list[0], "")
	var de *docError
	if err != nil && errors.As(err, &de) && de.has("2150") { // duplicate IRN: take the details of the existing one
		if info := dupIRN(de.Info); info != nil {
			d, err = info, nil
		}
	}
	if err != nil {
		docFail(w, err)
		return
	}
	irn := firstNonEmpty(str(d["Irn"]), str(d["irn"]))
	if irn == "" {
		fail(w, 502, "The portal did not return an IRN.")
		return
	}
	a.st.mu.Lock()
	vv := a.st.Vouchers[v.ID]
	if vv != nil {
		vv.IRN, vv.IrnCancel = irn, ""
		vv.AckNo, vv.AckDate = str(d["AckNo"]), str(d["AckDt"])
		if q := str(d["SignedQRCode"]); q != "" {
			vv.SignedQR = q
		}
		if e := str(d["EwbNo"]); e != "" && e != "0" {
			vv.EwbNo, vv.EwbDate, vv.EwbValid = e, str(d["EwbDt"]), str(d["EwbValidTill"])
		}
		vv.UpdatedBy, vv.UpdatedAt = u.Name, now()
	}
	a.st.persist("vouchers")
	a.st.mu.Unlock()
	a.audit(r, u, "einv.generate", voucherTitles[v.Type]+" "+v.No, c.Name+" · Ack "+str(d["AckNo"]))
	out := map[string]any{"ok": true, "irn": irn, "ackNo": str(d["AckNo"]), "ackDate": str(d["AckDt"]), "ewbNo": str(d["EwbNo"]), "duplicate": de != nil}
	if e := str(d["EwbNo"]); e != "" && e != "0" && (x.prov == "sandbox" || x.prov == "taxpro") {
		if err := a.fetchEwbPDF(c, v, e, u.Name); err != nil {
			out["pdfError"] = err.Error()
		} else {
			out["pdf"] = true
		}
	}
	jsonOut(w, 200, out)
}

// dupIRN: the existing IRN details sent with error 2150 (InfoDtls [{InfCd:"DUPIRN", Desc:{AckNo, AckDt, Irn}}]).
func dupIRN(info any) map[string]any {
	for _, x := range jarr(info) {
		if strings.EqualFold(str(x["InfCd"]), "DUPIRN") {
			switch d := x["Desc"].(type) {
			case map[string]any:
				return d
			case string:
				var m map[string]any
				if json.Unmarshal([]byte(d), &m) == nil {
					return m
				}
			}
		}
	}
	return nil
}

// POST /api/docapi/ewb {id, action: generate|cancel, reason, remark}
func (a *App) docEwb(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, Action, Reason, Remark string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	cancel := in.Action == "cancel"
	a.st.mu.RLock()
	ok := a.docAllowed(u, "ewb", cancel)
	a.st.mu.RUnlock()
	if !ok {
		fail(w, 403, map[bool]string{true: "Only the admin can cancel an e-way bill (Settings › GST filing).", false: "You are not allowed to generate e-way bills – ask the admin."}[cancel])
		return
	}
	v, c := a.docVoucher(w, u, in.ID)
	if v == nil {
		return
	}
	x, err := a.docContext(c, "ewb")
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if cancel {
		if v.EwbNo == "" {
			fail(w, 400, "This document has no e-way bill.")
			return
		}
		rsn := atoiSafe(in.Reason)
		if rsn < 1 || rsn > 4 {
			fail(w, 400, "Choose the reason.")
			return
		}
		no, _ := strconv.ParseInt(v.EwbNo, 10, 64)
		d, err := x.call("POST", "ewbcancel", map[string]any{"ewbNo": no, "cancelRsnCode": rsn, "cancelRmrk": trunc(firstNonEmpty(strings.TrimSpace(in.Remark), "Cancelled"), 50)}, v.EwbNo)
		if err != nil {
			docFail(w, err)
			return
		}
		reason := map[int]string{1: "Duplicate", 2: "Order cancelled", 3: "Data entry mistake", 4: "Others"}[rsn] + optS(strings.TrimSpace(in.Remark), " – ")
		a.st.mu.Lock()
		if vv := a.st.Vouchers[v.ID]; vv != nil {
			vv.EwbCancel = append(vv.EwbCancel, EwbCx{No: vv.EwbNo, Date: vv.EwbDate, On: time.Now().In(istZone()).Format("2006-01-02"), Reason: reason})
			vv.EwbNo, vv.EwbDate, vv.EwbValid = "", "", ""
			vv.UpdatedBy, vv.UpdatedAt = u.Name, now()
		}
		a.st.persist("vouchers")
		a.st.mu.Unlock()
		a.audit(r, u, "ewb.cancel", voucherTitles[v.Type]+" "+v.No, c.Name+" · EWB "+v.EwbNo+" · "+reason)
		jsonOut(w, 200, map[string]any{"ok": true, "cancelDate": str(d["cancelDate"])})
		return
	}
	if v.Status == "cancelled" {
		fail(w, 400, "A cancelled document cannot get an e-way bill.")
		return
	}
	if v.EwbNo != "" {
		fail(w, 400, "This document already has e-way bill "+v.EwbNo+".")
		return
	}
	if v.Type != "INV" && v.Type != "DC" {
		fail(w, 400, "e-Way bills are made from tax invoices and delivery challans.")
		return
	}
	bill, msg := a.ewbBillFor(c, v)
	if bill == nil {
		fail(w, 400, msg)
		return
	}
	body := ewbAPIBody(bill)
	if bad := ewbAPICheck(body); len(bad) > 0 {
		fail(w, 400, "Fix before generating: "+strings.Join(bad, " · ")+".")
		return
	}
	d, err := x.call("POST", "ewbgen", body, "")
	if err != nil {
		docFail(w, err)
		return
	}
	no := firstNonEmpty(str(d["ewayBillNo"]), str(d["ewbNo"]), str(d["EwbNo"]))
	if no == "" {
		fail(w, 502, "The portal did not return an e-way bill number.")
		return
	}
	a.st.mu.Lock()
	if vv := a.st.Vouchers[v.ID]; vv != nil {
		vv.EwbNo, vv.EwbDate, vv.EwbValid = no, str(d["ewayBillDate"]), str(d["validUpto"])
		vv.UpdatedBy, vv.UpdatedAt = u.Name, now()
	}
	a.st.persist("vouchers")
	a.st.mu.Unlock()
	a.audit(r, u, "ewb.generate", voucherTitles[v.Type]+" "+v.No, c.Name+" · EWB "+no)
	out := map[string]any{"ok": true, "ewbNo": no, "ewbDate": str(d["ewayBillDate"]), "validUpto": str(d["validUpto"]), "alert": str(d["alert"])}
	if err := a.fetchEwbPDF(c, v, no, u.Name); err != nil { // the e-way bill system's own PDF, kept with the invoice
		out["pdfError"] = err.Error()
	} else {
		out["pdf"] = true
	}
	jsonOut(w, 200, out)
}

// POST /api/docapi/test {client, kind} – sign in only (admin / staff)
func (a *App) docTest(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Kind string }
	if readBody(r, &in) != nil || (in.Kind != "einv" && in.Kind != "ewb") {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[in.Client]
	a.st.mu.RUnlock()
	if c == nil || !u.canClient(in.Client) {
		fail(w, 404, "Client not found.")
		return
	}
	x, err := a.docContext(c, in.Kind)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if _, err := x.session(true); err != nil {
		docFail(w, err)
		return
	}
	jsonOut(w, 200, map[string]any{"ok": true, "msg": fmt.Sprintf("Signed in to the %s API for %s (%s, %s).", map[string]string{"einv": "e-Invoice", "ewb": "e-Way Bill"}[in.Kind], c.Name,
		map[string]string{"whitebooks": "WhiteBooks", "sandbox": "Sandbox", "taxpro": "TaxPro GSP"}[x.prov], map[string]string{"live": "LIVE", "sandbox": "sandbox / test", "test": "test"}[x.env])})
}

// GET / POST /api/admin/docapi – the settings
func (a *App) docSettings(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method == "POST" {
		var in struct {
			docAPIConf
			WBEinvID, WBEinvSecret, WBEwbID, WBEwbSecret string
			SbxKey, SbxSecret                            string
			ClearWBEinv, ClearWBEwb, ClearSbx            bool
		}
		if readBody(r, &in) != nil {
			fail(w, 400, "Bad request.")
			return
		}
		if in.Provider != "" && in.Provider != "whitebooks" && in.Provider != "sandbox" && in.Provider != "taxpro" {
			fail(w, 400, "Choose WhiteBooks, Sandbox or TaxPro GSP.")
			return
		}
		a.st.mu.Lock()
		d := a.st.GSP.Doc
		if d == nil {
			d = &docAPIConf{}
			a.st.GSP.Doc = d
		}
		d.Provider, d.StaffEinv, d.StaffEwb, d.StaffCancel, d.ClientEinv, d.ClientEwb = in.Provider, in.StaffEinv, in.StaffEwb, in.StaffCancel, in.ClientEinv, in.ClientEwb
		seal := func(plain string, dst *string) error {
			if strings.TrimSpace(plain) == "" {
				return nil
			}
			s, err := sealText(strings.TrimSpace(plain))
			if err == nil {
				*dst = s
			}
			return err
		}
		if in.ClearWBEinv {
			d.WBEinvIDEnc, d.WBEinvSecretEnc = "", ""
		}
		if in.ClearWBEwb {
			d.WBEwbIDEnc, d.WBEwbSecretEnc = "", ""
		}
		if in.ClearSbx {
			d.SbxKeyEnc, d.SbxSecretEnc = "", ""
		}
		if in.Env != "" && in.Env != "test" && in.Env != "live" {
			in.Env = ""
		}
		d.Env = in.Env
		if (strings.TrimSpace(in.SbxKey) == "") != (strings.TrimSpace(in.SbxSecret) == "") && d.SbxKeyEnc == "" {
			a.st.mu.Unlock()
			fail(w, 400, "Enter both the Sandbox API key and the secret.")
			return
		}
		for _, p := range []struct {
			v   string
			dst *string
		}{{in.WBEinvID, &d.WBEinvIDEnc}, {in.WBEinvSecret, &d.WBEinvSecretEnc}, {in.WBEwbID, &d.WBEwbIDEnc}, {in.WBEwbSecret, &d.WBEwbSecretEnc}, {in.SbxKey, &d.SbxKeyEnc}, {in.SbxSecret, &d.SbxSecretEnc}} {
			if err := seal(p.v, p.dst); err != nil {
				a.st.mu.Unlock()
				fail(w, 400, err.Error())
				return
			}
		}
		d.Updated, d.UpdatedBy = now(), u.Name
		a.st.persist("gsp")
		a.st.mu.Unlock()
		docSessions.Lock()
		docSessions.m = map[string]docSess{}
		docSessions.Unlock()
		docPlat.Lock()
		docPlat.m = map[string]docSess{}
		docPlat.Unlock()
		a.audit(r, u, "docapi.settings", d.Provider, fmt.Sprintf("staff einv %v ewb %v cancel %v · clients einv %v ewb %v", d.StaffEinv, d.StaffEwb, d.StaffCancel, d.ClientEinv, d.ClientEwb))
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	d := a.st.GSP.Doc
	out := map[string]any{"provider": "", "wbReady": a.st.GSP.WB.ready(), "sandboxReady": a.st.GSP.KeyEnc != "", "tpReady": a.st.GSP.TP.ready(), "tpEnv": firstNonEmpty(func() string {
		if a.st.GSP.TP != nil {
			return a.st.GSP.TP.Env
		}
		return ""
	}(), "test"), "wbEnv": "", "sandboxEnv": firstNonEmpty(a.st.GSP.Env, "test")}
	if a.st.GSP.WB != nil {
		out["wbEnv"] = firstNonEmpty(a.st.GSP.WB.Env, "sandbox")
	}
	if d != nil {
		out["provider"], out["staffEinv"], out["staffEwb"], out["staffCancel"], out["clientEinv"], out["clientEwb"] = d.Provider, d.StaffEinv, d.StaffEwb, d.StaffCancel, d.ClientEinv, d.ClientEwb
		out["hasWbEinv"], out["hasWbEwb"], out["updated"], out["updatedBy"] = d.WBEinvIDEnc != "", d.WBEwbIDEnc != "", d.Updated, d.UpdatedBy
		out["hasSbx"], out["env"] = d.SbxKeyEnc != "", d.Env
		if d.SbxKeyEnc != "" {
			out["sandboxReady"] = true
		}
	}
	jsonOut(w, 200, out)
}

// ewbBillFor builds the e-way bill of one document exactly as it is sent to the e-way bill system.
func (a *App) ewbBillFor(c *Client, v *Voucher, forPrint ...bool) (ojson, string) {
	printing := len(forPrint) > 0 && forPrint[0]
	a.st.mu.RLock()
	hdr, rows, skipped := a.rowsFromInvoices(c, []*Voucher{v}, printing)
	a.st.mu.RUnlock()
	if len(rows) == 0 {
		return nil, "This document cannot become an e-way bill" + optS(strings.Join(skipped, "; "), ": ") + "."
	}
	sh := &EwbSheet{Header: hdr, Rows: rows}
	errs, top := validateEwb(sh)
	if printing { // the e-way bill exists already: print what the document holds, without blocking on checks
		errs, top = nil, nil
	}
	msgs := append([]string{}, top...)
	for i, e := range errs {
		if len(e) > 0 {
			msgs = append(msgs, fmt.Sprintf("line %d: %s", i+1, strings.Join(e, "; ")))
		}
	}
	if len(msgs) > 0 {
		return nil, "Fix before generating: " + trunc(strings.Join(msgs, " · "), 400)
	}
	for _, kv := range buildEwbJSON(sh) {
		if kv.k == "billLists" {
			if arr, ok := kv.v.([]ojson); ok && len(arr) > 0 {
				return arr[0], ""
			}
		}
	}
	return nil, "Could not prepare the e-way bill."
}

// GET /api/docapi/ewbview?id= (1.32.0) – the e-way bill's details for the print in the e-way bill portal's own
// layout (Print EWB › Detailed): the same data that was sent to generate it, plus its number, date and validity.
func (a *App) docEwbView(w http.ResponseWriter, r *http.Request, u *User) {
	v, c := a.docVoucher(w, u, r.URL.Query().Get("id"))
	if v == nil {
		return
	}
	if v.EwbNo == "" {
		fail(w, 400, "This document has no e-way bill yet.")
		return
	}
	bill, msg := a.ewbBillFor(c, v, true)
	if bill == nil {
		fail(w, 400, msg)
		return
	}
	body := ewbAPIBody(bill)
	m := a.ewbPDFSaved(c.ID, v.EwbNo)
	portal := m != nil // a PDF from the e-way bill system / GSP / portal is saved: it is given instead of Billing's own print
	jsonOut(w, 200, map[string]any{"bill": body, "ewbNo": v.EwbNo, "ewbDate": v.EwbDate, "validUpto": v.EwbValid,
		"userGstin": strings.ToUpper(c.GSTIN), "docNo": v.No, "docDate": v.Date, "portalPdf": portal,
		"entered": v.UpdatedAt})
}
