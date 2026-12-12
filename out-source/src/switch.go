package main

// LAN / web switch (1.29.1). The office NAS answers on two addresses:
//   office LAN  http://192.168.1.20:8770          (MB_LAN_URL)  – fast, works when the internet is down
//   web         https://billing.bill2file.in       (MB_WEB_URL)  – from anywhere
// Each address has its own sign-in cookie, so "Switch" hands the sign-in over with a one-time pass:
//
//   POST /api/switch {to:"lan"|"web", hash}  → {url}   (signed in; pass valid 60 s, used once)
//   GET  /switch?t=…&h=#page                  → new sign-in on the other address, same user, same expiry
//
// The new sign-in keeps the original one's start time and expiry (no longer session through switching).
// Office public addresses are learnt from switches, so the web page can tell "you are in the office".

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

type swPass struct {
	UID, IP, To      string
	Created, Expires int64
	At               int64
}

var (
	swHash    = regexp.MustCompile(`^#[A-Za-z0-9/_.=&%-]{0,200}$`) // the page to return to (only safe characters)
	swMu      sync.Mutex
	swPasses  = map[string]swPass{}
	officeIPs sync.Map // public address seen from the office → last seen (ms)
)

// switchURLs: the two addresses (only the office NAS, the main server, has both).
func switchURLs() (lan, web string) {
	if haRole != "primary" {
		return "", ""
	}
	lan = strings.TrimRight(firstNonEmpty(os.Getenv("MB_LAN_URL"), "http://192.168.1.20:8770"), "/")
	web = strings.TrimRight(firstNonEmpty(os.Getenv("MB_WEB_URL"), "https://billing.bill2file.in"), "/")
	return
}

func noteOffice(ip string) {
	if ip != "" {
		officeIPs.Store(ip, now())
	}
}

func isOffice(ip string) bool {
	t, ok := officeIPs.Load(ip)
	return ok && now()-t.(int64) < 30*86400000
}

// switchInfo: for /api/info – where the switch button leads from this address.
func switchInfo(r *http.Request) map[string]any {
	lan, web := switchURLs()
	if lan == "" || web == "" {
		return nil
	}
	if secureReq(r) { // on the web address now
		return map[string]any{"to": "lan", "label": "Office LAN", "url": lan, "office": isOffice(clientIP(r)),
			"hint": "Open on the office network (http://" + hostOf(lan) + ") – only inside the office"}
	}
	return map[string]any{"to": "web", "label": "Web", "url": web, "office": true,
		"hint": "Open on the web address (" + hostOf(web) + ") – works from anywhere"}
}

func hostOf(u string) string {
	if p, err := url.Parse(u); err == nil {
		return p.Host
	}
	return u
}

// POST /api/switch
func (a *App) switchStart(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ To, Hash string }
	readBody(r, &in)
	lan, web := switchURLs()
	base := map[string]string{"lan": lan, "web": web}[in.To]
	if base == "" {
		fail(w, 400, "Switching is only available on the office server.")
		return
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		fail(w, 401, "Please sign in.")
		return
	}
	a.st.mu.RLock()
	s, ok := a.st.Sessions[c.Value]
	a.st.mu.RUnlock()
	if !ok {
		fail(w, 401, "Please sign in.")
		return
	}
	ip := clientIP(r)
	tok := rid(32)
	swMu.Lock()
	for k, p := range swPasses {
		if now()-p.At > 120000 {
			delete(swPasses, k)
		}
	}
	swPasses[tok] = swPass{UID: u.ID, IP: ip, To: in.To, Created: s.started(), Expires: s.Expires, At: now()}
	swMu.Unlock()
	h := ""
	if swHash.MatchString(in.Hash) {
		h = "&h=" + url.QueryEscape(in.Hash)
	}
	a.audit(r, u, "switch", in.To, "to "+hostOf(base))
	jsonOut(w, 200, map[string]any{"url": base + "/switch?t=" + tok + h})
}

// GET /switch?t=&h=
func (a *App) switchFinish(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	swMu.Lock()
	p, ok := swPasses[q.Get("t")]
	delete(swPasses, q.Get("t")) // used once
	swMu.Unlock()
	page := func(msg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Mukundha Billing</title><body style="font:15px Segoe UI,system-ui,sans-serif;margin:40px 16px">%s</body>`, msg)
	}
	if !ok || now()-p.At > 60000 {
		w.WriteHeader(400)
		page(`<p>This switch link has expired or was already used.</p><p><a href="/">Open the sign-in page</a></p>`)
		return
	}
	a.st.mu.Lock()
	u := a.st.Users[p.UID]
	if u == nil || u.Disabled || p.Expires < now() {
		a.st.mu.Unlock()
		w.WriteHeader(403)
		page(`<p>Please sign in again.</p><p><a href="/">Open the sign-in page</a></p>`)
		return
	}
	tok := rid(32)
	t := now()
	a.st.Sessions[tok] = Session{UID: u.ID, Expires: p.Expires, Created: p.Created, LastSeen: t, IP: clientIP(r), Agent: shortAgent(r.UserAgent())}
	a.st.persist("sessions")
	a.st.mu.Unlock()
	// learn the office public address: the web side of a switch made inside the office
	if p.To == "web" {
		noteOffice(clientIP(r))
	} else {
		noteOffice(p.IP)
	}
	a.audit(r, u, "switch.in", p.To, "signed in on "+r.Host+" by switching")
	ttl := time.Until(time.UnixMilli(p.Expires))
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true, Secure: secureReq(r), SameSite: http.SameSiteStrictMode, MaxAge: int(ttl.Seconds())})
	h := q.Get("h")
	if !swHash.MatchString(h) {
		h = ""
	}
	// a page of this address opens the app, so the Strict cookie is sent (a redirect from the other address would not)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=/%s"><title>Mukundha Billing</title><body style="font:15px Segoe UI,system-ui,sans-serif;margin:40px 16px"><p>Opening Mukundha Billing… <a href="/%s">continue</a></p>`, h, h)
}
