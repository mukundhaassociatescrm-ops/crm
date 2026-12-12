package main

// Link key for Tax Practice Desk (the office exe). The Desk's office server calls these endpoints
// over the internet with "Authorization: Bearer <key>". Only a SHA-256 of the key is stored.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

type LinkKey struct {
	Hash     string `json:"hash,omitempty"`
	Created  int64  `json:"created,omitempty"`
	By       string `json:"by,omitempty"`
	LastUsed int64  `json:"lastUsed,omitempty"`
	LastIP   string `json:"lastIp,omitempty"`
}

var linkFail = struct {
	sync.Mutex
	m map[string][]int64
}{m: map[string][]int64{}}

func keyHash(k string) string { h := sha256.Sum256([]byte(k)); return hex.EncodeToString(h[:]) }

// GET/POST /api/admin/linkkey  {action: "create" | "revoke"}
func (a *App) linkKeyAdmin(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method == http.MethodPost {
		var in struct{ Action string }
		readBody(r, &in)
		a.set.mu.Lock()
		s := a.set.s
		switch in.Action {
		case "create":
			b := make([]byte, 24)
			rand.Read(b)
			key := "mbk_" + hex.EncodeToString(b)
			s.Link = LinkKey{Hash: keyHash(key), Created: now(), By: u.Name}
			a.set.s = s
			save(a.set.path, s)
			a.set.mu.Unlock()
			a.audit(r, u, "link.key", "Tax Practice Desk", "new link key created")
			jsonOut(w, 200, map[string]any{"key": key, "created": s.Link.Created})
			return
		case "revoke":
			s.Link = LinkKey{}
			a.set.s = s
			save(a.set.path, s)
			a.set.mu.Unlock()
			a.audit(r, u, "link.key", "Tax Practice Desk", "link key revoked")
			jsonOut(w, 200, map[string]bool{"ok": true})
			return
		}
		a.set.mu.Unlock()
		fail(w, 400, "Unknown action.")
		return
	}
	l := a.set.get().Link
	jsonOut(w, 200, map[string]any{"exists": l.Hash != "", "created": l.Created, "by": l.By, "lastUsed": l.LastUsed, "lastIp": l.LastIP})
}

// linkAuth checks the bearer key; 5 wrong keys from one address in 10 minutes block it for a while.
func (a *App) linkAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		linkFail.Lock()
		var recent []int64
		for _, t := range linkFail.m[ip] {
			if now()-t < 10*60*1000 {
				recent = append(recent, t)
			}
		}
		linkFail.m[ip] = recent
		blocked := len(recent) >= 5
		linkFail.Unlock()
		if blocked {
			fail(w, 429, "Too many wrong link keys – try again in 10 minutes.")
			return
		}
		key := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		l := a.set.get().Link
		if l.Hash == "" || key == "" || subtle.ConstantTimeCompare([]byte(keyHash(key)), []byte(l.Hash)) != 1 {
			linkFail.Lock()
			linkFail.m[ip] = append(linkFail.m[ip], now())
			linkFail.Unlock()
			time.Sleep(700 * time.Millisecond)
			a.audit(r, nil, "link.denied", "Tax Practice Desk", "wrong or missing link key")
			fail(w, 401, "The link key is not valid. Create a new one in Mukundha Billing › Clients › Tax Practice Desk.")
			return
		}
		a.set.mu.Lock()
		s := a.set.s
		s.Link.LastUsed, s.Link.LastIP = now(), ip
		a.set.s = s
		save(a.set.path, s)
		a.set.mu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		next(w, r)
	}
}

// GET /api/link/desk?month=YYYY-MM – GST clients + the month's GSTR-1 / GSTR-3B status
func (a *App) linkDesk(w http.ResponseWriter, r *http.Request) {
	out := a.deskPayload(r.URL.Query().Get("month"), func(string) bool { return true }, "Tax Practice Desk link")
	a.audit(r, nil, "link.pull", "Tax Practice Desk", fmt.Sprintf("%v: %d clients, %d filings", out["period"], len(out["clients"].([]deskClient)), len(out["filings"].([]deskFiling))))
	jsonOut(w, 200, out)
}

// POST /api/link/clients {clients:[{name, pan, gstin, phone, email, address, fileNo, gstScheme}]}
// Adds GST clients that are missing (by GSTIN) and fills empty details of existing ones.
func (a *App) linkClients(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Clients []deskClient `json:"clients"`
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	added, filled, skipped := 0, 0, 0
	var problems []string
	states := a.st.stateMap()
	for _, x := range in.Clients {
		g := strings.ToUpper(strings.TrimSpace(x.GSTIN))
		name := strings.TrimSpace(x.Name)
		if g == "" || name == "" {
			skipped++
			continue
		}
		var c *Client
		for _, o := range a.st.Clients {
			if o.GSTIN == g {
				c = o
				break
			}
		}
		if c == nil {
			if chk := checkGSTIN(g, states); !chk.Valid { // only new clients are checked
				problems = append(problems, name+": "+strings.Join(chk.Errors, "; "))
				continue
			}
			c = &Client{ID: rid(8), Created: now(), Active: true, Series: map[string]*Series{}, Name: name, GSTIN: g, PAN: g[2:12]}
			c.Addr.StateCode = g[:2]
			c.Addr.Addr1 = strings.TrimSpace(x.Address)
			if m := rePin6.FindString(x.Address); m != "" {
				c.Addr.Pin = m
			}
			c.Phone, c.Email, c.Code = strings.TrimSpace(x.Phone), strings.TrimSpace(x.Email), strings.TrimSpace(x.FileNo)
			c.Composition = strings.EqualFold(x.GSTScheme, "Composition")
			a.st.Clients[c.ID] = c
			added++
			continue
		}
		ch := false
		set := func(dst *string, v string) {
			if v = strings.TrimSpace(v); *dst == "" && v != "" {
				*dst, ch = v, true
			}
		}
		set(&c.Phone, x.Phone)
		set(&c.Email, x.Email)
		set(&c.Code, x.FileNo)
		set(&c.Addr.Addr1, x.Address)
		if ch {
			filled++
		}
	}
	if added+filled > 0 {
		a.st.persist("clients")
	}
	a.st.mu.Unlock()
	a.audit(r, nil, "link.clients", "Tax Practice Desk", fmt.Sprintf("%d added, %d filled in, %d without GSTIN skipped", added, filled, skipped))
	jsonOut(w, 200, map[string]any{"added": added, "filled": filled, "skipped": skipped, "problems": problems})
}
