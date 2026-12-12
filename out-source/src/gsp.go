package main

// GST returns through a GSP (GST Suvidha Provider).
//
// Provider: Sandbox (sandbox.co.in, a TSP on Quicko GSP). Sandbox does the GSTN encryption,
// HMAC and signing; Billing only calls its REST API:
//
//	POST /authenticate                                   x-api-key + x-api-secret -> platform token (24 h)
//	POST /gst/compliance/tax-payer/otp                   {username, gstin}  -> OTP to the taxpayer
//	POST /gst/compliance/tax-payer/otp/verify?otp=       -> taxpayer token (6 h), session expiry
//	POST /gst/compliance/tax-payer/session/refresh       -> new taxpayer token while the session lasts
//	POST /gst/compliance/tax-payer/evc/otp?gstr=         {pan} -> EVC OTP for filing
//	... gstrs/gstr-1|gstr-3b|gstr-2b/{yyyy}/{mm}/...     (filing.go)
//
// Test keys use https://test-api.sandbox.co.in, live keys https://api.sandbox.co.in.
// Every response is {code, data:{status_cd "1"|"0", data | error{error_cd,message}}}.
//
// Prerequisite on the GST portal for each client: My Profile › Manage API Access › Enable,
// choose the GSP / ASP and duration. The OTP goes to the taxpayer's registered mobile / email.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type gspSession struct {
	Username   string `json:"username"`
	TokenEnc   string `json:"tokenEnc"`
	TokenExp   int64  `json:"tokenExp"`   // ms
	SessionExp int64  `json:"sessionExp"` // ms – after this a new OTP is needed
	At         int64  `json:"at"`
	By         string `json:"by"`
	SignPAN    string `json:"signPan,omitempty"` // authorised signatory PAN for EVC
	LastUse    int64  `json:"lastUse,omitempty"` // last GSP call for this client (keep-alive, 1.22.4)
}

type gspConf struct {
	Env            string                 `json:"env"` // test | live
	KeyEnc         string                 `json:"keyEnc"`
	SecretEnc      string                 `json:"secretEnc"`
	StaffCanFile   bool                   `json:"staffCanFile"`
	AIKeyEnc       string                 `json:"aiKeyEnc"`
	AIModel        string                 `json:"aiModel"`
	AIOff          bool                   `json:"aiOff"`
	Sessions       map[string]*gspSession `json:"sessions"`               // client ID
	Tracked        map[string]int64       `json:"tracked,omitempty"`      // client ID -> filing status last read from the GST portal
	Provider       string                 `json:"provider,omitempty"`     // GST taxpayer API through: "" = Sandbox · "taxpro" (1.33.0)
	TP             *tpConf                `json:"tp,omitempty"`           // TaxPro GSP – ASP account (taxpro.go)
	SbxOff         bool                   `json:"sbxOff,omitempty"`       // 1.35.0: Sandbox (Quicko) keys kept but not used
	TPClients      map[string]bool        `json:"tpClients,omitempty"`    // 1.34.0 pilot: these clients use TaxPro while the others stay on Sandbox
	WB             *wbConf                `json:"wb,omitempty"`           // WhiteBooks – public lookups (whitebooks.go)
	PO             *wbConf                `json:"po,omitempty"`           // 1.38.0 PeriOne – same API as WhiteBooks (whitebooks.go)
	ZN             *znConf                `json:"zn,omitempty"`           // 1.38.0 GSTZen (gstzen.go)
	Route          map[string]string      `json:"route,omitempty"`        // 1.38.0 work -> provider (gstzen.go: gspSvcs)
	Doc            *docAPIConf            `json:"doc,omitempty"`          // e-invoice / e-way bill API (docapi.go)
	VaultKeyHash   string                 `json:"vaultKeyHash,omitempty"` // GST Vault link (vaultlink.go)
	VaultKeyAt     int64                  `json:"vaultKeyAt,omitempty"`
	GDir           gdirConf               `json:"gdir"`                     // GSTIN directory (gstdir.go)
	CaptureKeyHash string                 `json:"captureKeyHash,omitempty"` // Desk Capture link (capture.go)
	CaptureKeyAt   int64                  `json:"captureKeyAt,omitempty"`
	Updated        int64                  `json:"updated"`
	UpdatedBy      string                 `json:"updatedBy"`
}

type gspError struct {
	Code string
	Msg  string
	HTTP int
}

func (e *gspError) Error() string {
	if e.Code != "" {
		return e.Msg + " (" + e.Code + ")" + gspAuthHint(e.Code, e.Msg)
	}
	return e.Msg
}

// gspAuthHint: what to do for the usual GST sign-in refusals (1.22.0).
func gspAuthHint(code, msg string) string {
	m := strings.ToLower(msg)
	switch {
	case code == "AUTH403" || strings.Contains(m, "maximum session"):
		return " – too many API sessions are open for this taxpayer with this GSP. Sign out where it is open, wait about 6 hours, or on the GST portal turn Manage API Access off and on again."
	case code == "AUTH4033" || strings.Contains(m, "invalid session"):
		return " – the OTP is wrong or has expired. Press Get OTP again and use the newest OTP."
	case code == "AUTH4037" || strings.Contains(m, "api access"):
		return " – the taxpayer must turn on API access: GST portal › My Profile › Manage API Access › Yes (choose the GSP and duration)."
	case strings.Contains(m, "username"):
		return " – check the GST portal username saved for the client."
	}
	return ""
}

var gspHTTP = &http.Client{Timeout: 90 * time.Second}

var gspTok struct {
	sync.Mutex
	tok, key string
	exp      time.Time
}

func (a *App) gspBase() string {
	if b := os.Getenv("MB_GSP_BASE"); b != "" { // tests / a mock
		return strings.TrimRight(b, "/")
	}
	a.st.mu.RLock()
	env := a.st.GSP.Env
	a.st.mu.RUnlock()
	if env == "live" {
		return "https://api.sandbox.co.in"
	}
	return "https://test-api.sandbox.co.in"
}

func (a *App) gspKeys() (key, secret string, err error) {
	a.st.mu.RLock()
	ke, se := a.st.GSP.KeyEnc, a.st.GSP.SecretEnc
	a.st.mu.RUnlock()
	if ke == "" || se == "" {
		return "", "", errors.New("GSP API keys are not set – admin: Settings › GST filing (GSP & AI).")
	}
	if a.st.GSP.SbxOff { // read without the lock: a plain flag
		return "", "", errors.New("Sandbox (Quicko) is switched off – admin: Settings › GST filing › Providers in use.")
	}
	if key, err = openText(ke); err != nil {
		return
	}
	secret, err = openText(se)
	return
}

// gspRaw: one HTTP call; returns the "data" object of the envelope.
func (a *App) gspRaw(method, path, auth string, extra map[string]string, body any) (map[string]any, error) {
	// 1.33.0: the same call through TaxPro GSP. 1.34.0: the sign-in decides – a TaxPro token (or the TaxPro
	// "platform" marker of a pilot client) goes to TaxPro even while the other clients are on Sandbox.
	if _, _, _, isTP := tpUnpack(auth); isTP || auth == "tp-platform" || (auth == "" && a.gspVia() == "taxpro" && !a.sbxKeys()) {
		return a.tpRaw(method, path, auth, body)
	}
	key, _, err := a.gspKeys()
	if err != nil {
		return nil, err
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.gspBase()+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("x-api-version", "1.0.0")
	req.Header.Set("accept", "application/json")
	if body != nil {
		req.Header.Set("content-type", "application/json")
	}
	if auth != "" {
		req.Header.Set("authorization", auth) // not "Bearer"
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	res, err := gspHTTP.Do(req)
	if err != nil {
		return nil, &gspError{Msg: "GSP not reachable: " + trunc(err.Error(), 160)}
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 80<<20))
	var env struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil, &gspError{HTTP: res.StatusCode, Msg: fmt.Sprintf("GSP answered %d: %s", res.StatusCode, trunc(strings.TrimSpace(string(raw)), 200))}
	}
	if res.StatusCode >= 300 || env.Code >= 300 {
		msg := firstNonEmpty(env.Message, fmt.Sprintf("GSP answered %d", firstNZ(env.Code, res.StatusCode)))
		if e, ok := env.Data["error"].(map[string]any); ok {
			msg = firstNonEmpty(str(e["message"]), msg)
		}
		return nil, &gspError{HTTP: firstNZ(res.StatusCode, env.Code), Msg: msg}
	}
	if env.Data == nil {
		env.Data = map[string]any{}
	}
	if sc := str(env.Data["status_cd"]); sc == "0" {
		e, _ := env.Data["error"].(map[string]any)
		return env.Data, &gspError{HTTP: 200, Code: str(e["error_cd"]), Msg: firstNonEmpty(str(e["message"]), "GSTN refused the request")}
	}
	return env.Data, nil
}

func firstNZ(a, b int) int {
	if a != 0 {
		return a
	}
	return b
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprint(x)
	}
	return fmt.Sprint(v)
}

func anyNum(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case string:
		var f float64
		fmt.Sscan(x, &f)
		return f
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return 0
}

// sbxKeys: the Sandbox (Quicko) API key and secret are saved.
func (a *App) sbxKeys() bool {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	return !a.st.GSP.SbxOff && a.st.GSP.KeyEnc != "" && a.st.GSP.SecretEnc != ""
}

// gspPlatformC: the platform token for a client's sign-in (a TaxPro pilot client gets the TaxPro marker).
func (a *App) gspPlatformC(cid string) (string, error) {
	if a.gspViaC(cid) == "taxpro" {
		if _, err := a.tpCreds(); err != nil {
			return "", err
		}
		return "tp-platform", nil
	}
	return a.gspPlatform(false)
}

// gspPlatform: the 24-hour platform token.
func (a *App) gspPlatform(fresh bool) (string, error) {
	// TaxPro has no platform sign-in: the ASP ID and password go with every call. 1.34.1: the public look-ups
	// (GSTIN search, filing status) stay on Sandbox whenever its keys are saved – on LIVE TaxPro gives them only
	// through its encrypted method (GSP002 "Missing Parameter 'asp-secret'").
	if a.gspVia() == "taxpro" && !a.sbxKeys() {
		if _, err := a.tpCreds(); err != nil {
			return "", err
		}
		return "tp-platform", nil
	}
	key, secret, err := a.gspKeys()
	if err != nil {
		return "", err
	}
	gspTok.Lock()
	defer gspTok.Unlock()
	if !fresh && gspTok.tok != "" && gspTok.key == key+a.gspBase() && time.Now().Before(gspTok.exp) {
		return gspTok.tok, nil
	}
	d, err := a.gspRaw("POST", "/authenticate", "", map[string]string{"x-api-secret": secret}, nil)
	if err != nil {
		return "", fmt.Errorf("GSP sign-in failed: %w", err)
	}
	tok := str(d["access_token"])
	if tok == "" {
		return "", errors.New("GSP sign-in failed: no token in the answer")
	}
	gspTok.tok, gspTok.key, gspTok.exp = tok, key+a.gspBase(), time.Now().Add(23*time.Hour)
	return tok, nil
}

// gspTaxpayer: the client's taxpayer token, refreshed while the GST portal session lasts.
func (a *App) gspTaxpayer(cid string) (string, error) {
	a.st.mu.RLock()
	s := a.st.GSP.Sessions[cid]
	var cp gspSession
	if s != nil {
		cp = *s
	}
	a.st.mu.RUnlock()
	if s == nil || cp.TokenEnc == "" {
		return "", &gspError{Code: "NOSESSION", Msg: "Not signed in to this client's GST account – press Get OTP."}
	}
	tok, err := openText(cp.TokenEnc)
	if err != nil {
		return "", err
	}
	if _, _, _, isTP := tpUnpack(tok); isTP != (a.gspViaC(cid) == "taxpro") { // the GST provider was changed after this sign-in
		a.gspEndSession(cid)
		return "", &gspError{Code: "NOSESSION", Msg: "The GST provider was changed – press Get OTP to sign in again."}
	}
	// 1.22.4: the GSP refuses to extend a token that has already expired ("Insufficient privilege"), so the token is
	// extended while it is still valid – 30 minutes before it runs out (and by the keep-alive while someone is working).
	if cp.TokenExp > now()+30*60000 {
		return tok, nil
	}
	if cp.SessionExp != 0 && cp.SessionExp < now() {
		a.gspEndSession(cid)
		return "", &gspError{Code: "NOSESSION", Msg: "The GST API sign-in for this client has ended – press Get OTP again."}
	}
	nt, err := a.gspRefresh(cid, tok)
	if err != nil {
		if cp.TokenExp > now()+30000 { // still valid: use it, try extending again next time
			return tok, nil
		}
		a.gspEndSession(cid)
		return "", &gspError{Code: "NOSESSION", Msg: "The GST API sign-in has ended (the 6-hour token ran out before it could be extended: " + trunc(err.Error(), 80) + ") – press Get OTP again."}
	}
	return nt, nil
}

// gspRefresh: extend the taxpayer token (POST /gst/compliance/tax-payer/session/refresh with the current token).
func (a *App) gspRefresh(cid, tok string) (string, error) {
	d, err := a.gspRaw("POST", "/gst/compliance/tax-payer/session/refresh", tok, nil, nil)
	if err != nil {
		return "", err
	}
	nt := firstNonEmpty(str(d["access_token"]), tok)
	enc, _ := sealText(nt)
	a.st.mu.Lock()
	if x := a.st.GSP.Sessions[cid]; x != nil {
		x.TokenEnc = enc
		x.TokenExp = int64(firstNZf(anyNum(d["token_expiry"]), float64(now()+6*3600*1000)))
		if se := anyNum(d["session_expiry"]); se > 0 {
			x.SessionExp = int64(se)
		}
	}
	a.st.persist("gsp")
	a.st.mu.Unlock()
	return nt, nil
}

// gspEndSession: the token can no longer be used – show the client as signed out.
func (a *App) gspEndSession(cid string) {
	a.st.mu.Lock()
	if x := a.st.GSP.Sessions[cid]; x != nil && x.TokenEnc != "" {
		x.TokenEnc, x.TokenExp = "", 0
		a.st.persist("gsp")
	}
	a.st.mu.Unlock()
}

// gspKeepAlive: every 10 minutes, extend the tokens of clients worked on in the last 8 hours that expire within
// 40 minutes, so a long job (a year of returns, a sync of many clients) doesn't stop half way.
func (a *App) gspKeepAlive() {
	for {
		time.Sleep(10 * time.Minute)
		a.st.mu.RLock()
		var due []string
		for cid, s := range a.st.GSP.Sessions {
			t := now()
			if s != nil && s.TokenEnc != "" && s.TokenExp > t+30000 && s.TokenExp < t+40*60000 && (s.SessionExp == 0 || s.SessionExp > t) && s.LastUse > t-8*3600000 {
				due = append(due, cid)
			}
		}
		a.st.mu.RUnlock()
		for _, cid := range due {
			a.st.mu.RLock()
			enc := ""
			if s := a.st.GSP.Sessions[cid]; s != nil {
				enc = s.TokenEnc
			}
			a.st.mu.RUnlock()
			if tok, err := openText(enc); err == nil && tok != "" {
				if _, err := a.gspRefresh(cid, tok); err != nil {
					log.Printf("gsp keep-alive %s: %v", cid, err)
				}
			}
		}
	}
}

func firstNZf(a, b float64) float64 {
	if a != 0 {
		return a
	}
	return b
}

// gspCall: a taxpayer call for one client.
func (a *App) gspCall(cid, method, path string, body any) (map[string]any, error) {
	if _, ok := gaReplay.Load(cid); ok { // using a saved download again (gstapi.go)
		if method != "GET" {
			return nil, &gspError{Code: "NOTSAVED", Msg: "Only reports can be used from the saved downloads.", HTTP: 400}
		}
		d, _, err := a.gaLookup(cid, path)
		return d, err
	}
	d, err := a.gspCall1(cid, method, path, body)
	if err == nil && gaWanted(method, path) {
		a.gaSave(cid, path, d) // 1.21.0: every report read through the GSP is kept against the client
	}
	return d, err
}

func (a *App) gspCall1(cid, method, path string, body any) (map[string]any, error) {
	a.st.mu.Lock()
	if x := a.st.GSP.Sessions[cid]; x != nil {
		x.LastUse = now()
	}
	a.st.mu.Unlock()
	tok, err := a.gspTaxpayer(cid)
	if err != nil {
		return nil, err
	}
	d, err := a.gspRaw(method, path, tok, nil, body)
	var ge *gspError
	if errors.As(err, &ge) && (ge.HTTP == 401 || ge.HTTP == 403 || strings.HasPrefix(ge.Code, "AUTH4033")) {
		a.st.mu.Lock()
		if x := a.st.GSP.Sessions[cid]; x != nil {
			x.TokenExp = 0 // force a refresh next time
		}
		a.st.mu.Unlock()
		if tok, err2 := a.gspTaxpayer(cid); err2 == nil {
			return a.gspRaw(method, path, tok, nil, body)
		}
	}
	return d, err
}

// inner: data.data of a call
func inner(d map[string]any) map[string]any {
	if x, ok := d["data"].(map[string]any); ok {
		return x
	}
	return map[string]any{}
}

/* ---------------- endpoints ---------------- */

func (s0 *Store) gspStatusOf(cid string) map[string]any {
	s := s0.GSP.Sessions[cid]
	out := map[string]any{"active": false}
	if s != nil {
		out["username"] = s.Username
		out["signPan"] = s.SignPAN
		out["sessionExp"] = s.SessionExp
		out["tokenExp"] = s.TokenExp
		out["at"], out["by"] = s.At, s.By
		out["active"] = s.TokenEnc != "" && s.TokenExp > now() && (s.SessionExp == 0 || s.SessionExp > now())
	}
	return out
}

// GET /api/gsp?client=
func (a *App) gspGet(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	g := a.st.GSP
	out := map[string]any{"env": a.st.gspEnvL(), "keys": a.st.gspKeysOK(), "sbxEnv": firstNonEmpty(g.Env, "test"), "sbxKeys": g.KeyEnc != "" && g.SecretEnc != "",
		"via": a.st.gspViaL(), "tp": a.st.tpStatus(), "ai": g.AIKeyEnc != "" && !g.AIOff,
		"aiKey": g.AIKeyEnc != "", "aiOff": g.AIOff, "aiModel": firstNonEmpty(g.AIModel, aiDefaultModel), "staffCanFile": g.StaffCanFile,
		"canFile": u.Role == "admin" || g.StaffCanFile, "updated": g.Updated, "updatedBy": g.UpdatedBy, "provider": map[string]string{"taxpro": "TaxPro GSP (Chartered Information Systems)", "sandbox": "Sandbox (sandbox.co.in) · Quicko GSP"}[a.st.gspViaL()],
		"wb": a.st.wbStatus(), "sbxOff": g.SbxOff, "publicVia": a.st.publicVia(), "public": a.st.publicReady(), "vault": g.VaultKeyHash != "", "vaultAt": g.VaultKeyAt, "capture": g.CaptureKeyHash != "", "captureAt": g.CaptureKeyAt,
		"po": a.st.wbStatusW("po"), "zn": a.st.znStatus(), "route": a.st.routeView(), "routeSet": g.Route, "support": gspSupports}
	if cid != "" && u.canClient(cid) {
		out["session"] = a.st.gspStatusOf(cid)
		if c := a.st.Clients[cid]; c != nil {
			out["gstUser"] = c.Portal.GstUser
		}
	}
	jsonOut(w, 200, out)
}

// POST /api/gsp/settings (admin)
func (a *App) gspSettings(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Env, Key, Secret, AIKey, AIModel string
		ClearKeys, ClearAI, AIOff        bool
		StaffCanFile                     bool
		Test                             bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.Key, in.Secret, in.AIKey = strings.TrimSpace(in.Key), strings.TrimSpace(in.Secret), strings.TrimSpace(in.AIKey)
	if in.Key != "" && strings.HasPrefix(in.Key, "key_live") && in.Env != "live" {
		in.Env = "live"
	}
	if in.Key != "" && strings.HasPrefix(in.Key, "key_test") {
		in.Env = "test"
	}
	seal := func(s string) (string, bool) {
		e, err := sealText(s)
		if err != nil {
			fail(w, 500, "Could not protect the key: "+err.Error())
			return "", false
		}
		return e, true
	}
	a.st.mu.Lock()
	g := &a.st.GSP
	if in.Env == "live" || in.Env == "test" {
		g.Env = in.Env
	}
	if in.ClearKeys {
		g.KeyEnc, g.SecretEnc = "", ""
	}
	if in.Key != "" {
		e, ok := seal(in.Key)
		if !ok {
			a.st.mu.Unlock()
			return
		}
		g.KeyEnc = e
	}
	if in.Secret != "" {
		e, ok := seal(in.Secret)
		if !ok {
			a.st.mu.Unlock()
			return
		}
		g.SecretEnc = e
	}
	if in.ClearAI {
		g.AIKeyEnc = ""
	}
	if in.AIKey != "" {
		e, ok := seal(in.AIKey)
		if !ok {
			a.st.mu.Unlock()
			return
		}
		g.AIKeyEnc = e
	}
	g.AIModel = strings.TrimSpace(in.AIModel)
	g.AIOff, g.StaffCanFile = in.AIOff, in.StaffCanFile
	g.Updated, g.UpdatedBy = now(), u.Name
	a.st.persist("gsp")
	a.st.mu.Unlock()
	gspTok.Lock()
	gspTok.tok = ""
	gspTok.Unlock()
	a.audit(r, u, "gsp.settings", "GSP & AI", fmt.Sprintf("env %s; keys %v; AI %v", in.Env, in.Key != "", in.AIKey != ""))
	out := map[string]any{"ok": true}
	if in.Test {
		if _, err := a.gspPlatform(true); err != nil {
			out["gspErr"] = err.Error()
		} else {
			out["gspOk"] = true
		}
		if in.AIKey != "" || !in.ClearAI {
			if _, err := a.aiAsk("Reply with the single word OK.", "ping", 10); err != nil {
				out["aiErr"] = err.Error()
			} else {
				out["aiOk"] = true
			}
		}
	}
	jsonOut(w, 200, out)
}

func (a *App) gspClient(w http.ResponseWriter, u *User, cid string) *Client {
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	a.st.mu.RUnlock()
	if c == nil || !u.canClient(cid) || u.Role == "client" {
		fail(w, 404, "Not found.")
		return nil
	}
	if len(c.GSTIN) != 15 {
		fail(w, 400, c.Name+" has no GSTIN.")
		return nil
	}
	gaBy.Store(cid, u.Name)
	return c
}

// POST /api/gsp/otp {client, username}
func (a *App) gspOTP(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, Username string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.gspClient(w, u, in.Client)
	if c == nil {
		return
	}
	user := firstNonEmpty(strings.TrimSpace(in.Username), c.Portal.GstUser)
	if user == "" {
		fail(w, 400, "Enter the client's GST portal username.")
		return
	}
	pt, err := a.gspPlatformC(c.ID)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	_, err = a.gspRaw("POST", "/gst/compliance/tax-payer/otp", pt, map[string]string{"x-source": "primary"}, map[string]string{"username": user, "gstin": c.GSTIN})
	if err != nil {
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "api") && strings.Contains(strings.ToLower(msg), "access") || strings.Contains(msg, "AUTH4037") || strings.Contains(msg, "AUTH4038") {
			msg += " – on the GST portal: My Profile › Manage API Access › Enable API request = Yes (choose the GSP and duration)."
		}
		fail(w, 502, msg)
		return
	}
	a.st.mu.Lock()
	if x := a.st.Clients[c.ID]; x != nil && x.Portal.GstUser != user {
		x.Portal.GstUser = user
		a.st.persist("clients")
	}
	s := a.st.GSP.Sessions[c.ID]
	if s == nil {
		s = &gspSession{}
		a.st.GSP.Sessions[c.ID] = s
	}
	s.Username = user
	a.st.persist("gsp")
	a.st.mu.Unlock()
	a.audit(r, u, "gsp.otp", c.Name, "OTP requested for "+user)
	jsonOut(w, 200, map[string]any{"ok": true, "msg": "OTP sent to " + c.Name + "'s registered mobile / email."})
}

// POST /api/gsp/verify {client, otp}
func (a *App) gspVerify(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, OTP string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.gspClient(w, u, in.Client)
	if c == nil {
		return
	}
	otp := strings.TrimSpace(in.OTP)
	if len(otp) < 4 || len(otp) > 8 || strings.Trim(otp, "0123456789") != "" {
		fail(w, 400, "Enter the OTP (digits).")
		return
	}
	a.st.mu.RLock()
	user := ""
	if s := a.st.GSP.Sessions[c.ID]; s != nil {
		user = s.Username
	}
	a.st.mu.RUnlock()
	user = firstNonEmpty(user, c.Portal.GstUser)
	pt, err := a.gspPlatformC(c.ID)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	d, err := a.gspRaw("POST", "/gst/compliance/tax-payer/otp/verify?otp="+otp, pt, map[string]string{"x-source": "primary"}, map[string]string{"username": user, "gstin": c.GSTIN})
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	tok := str(d["access_token"])
	if tok == "" {
		tok = str(inner(d)["access_token"])
	}
	if tok == "" {
		fail(w, 502, "The GSP did not return a session token.")
		return
	}
	enc, err := sealText(tok)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	a.st.mu.Lock()
	s := a.st.GSP.Sessions[c.ID]
	if s == nil {
		s = &gspSession{Username: user}
		a.st.GSP.Sessions[c.ID] = s
	}
	s.TokenEnc, s.At, s.By = enc, now(), u.Name
	s.TokenExp = int64(firstNZf(anyNum(d["token_expiry"]), float64(now()+6*3600*1000)))
	s.SessionExp = int64(anyNum(d["session_expiry"]))
	a.st.persist("gsp")
	st := a.st.gspStatusOf(c.ID)
	a.st.mu.Unlock()
	a.audit(r, u, "gsp.login", c.Name, "GST API session started")
	jsonOut(w, 200, map[string]any{"ok": true, "session": st})
}

// POST /api/gsp/logout {client}
func (a *App) gspLogout(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.gspClient(w, u, in.Client)
	if c == nil {
		return
	}
	if tok, err := a.gspTaxpayer(c.ID); err == nil {
		a.gspRaw("POST", "/gst/compliance/tax-payer/logout", tok, nil, nil)
	}
	a.st.mu.Lock()
	if s := a.st.GSP.Sessions[c.ID]; s != nil {
		s.TokenEnc, s.TokenExp, s.SessionExp = "", 0, 0
	}
	a.st.persist("gsp")
	a.st.mu.Unlock()
	jsonOut(w, 200, map[string]any{"ok": true})
}

// gspKeysOK: is the GST taxpayer API usable (keys of the provider in use)? Caller holds the lock.
func (s *Store) gspKeysOK() bool {
	if s.gspViaL() == "taxpro" {
		return true
	}
	return s.GSP.KeyEnc != "" && s.GSP.SecretEnc != ""
}

// gspEnvL: test | live of the provider in use. Caller holds the lock.
func (s *Store) gspEnvL() string {
	if s.gspViaL() == "taxpro" {
		return firstNonEmpty(s.GSP.TP.Env, "test")
	}
	return firstNonEmpty(s.GSP.Env, "test")
}
