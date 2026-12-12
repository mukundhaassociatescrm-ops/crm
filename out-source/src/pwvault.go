package main

// 1.42.0: "All portal passwords" for the admin.
//
// Seeing a saved password is admin only and needs the admin to type their own Billing
// password again ("unlock"). An unlock lasts 10 minutes for that one browser session,
// is kept in memory only (a restart locks again), and every password shown or changed
// is written to the audit log. Passwords are never sent in a list – only one at a time.

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

const pwUnlockMs = 10 * 60 * 1000

type pwKind struct {
	Key, Label string
	user, enc  func(p *PortalLogins) *string
}

var pwKinds = []pwKind{
	{"gst", "GST portal", func(p *PortalLogins) *string { return &p.GstUser }, func(p *PortalLogins) *string { return &p.GstPassEnc }},
	{"ewb", "E-way bill", func(p *PortalLogins) *string { return &p.EwbUser }, func(p *PortalLogins) *string { return &p.EwbPassEnc }},
	{"einv", "E-invoice", func(p *PortalLogins) *string { return &p.EinvUser }, func(p *PortalLogins) *string { return &p.EinvPassEnc }},
	{"it", "Income Tax", func(p *PortalLogins) *string { return &p.ItUser }, func(p *PortalLogins) *string { return &p.ItPassEnc }},
	{"traces", "TRACES", func(p *PortalLogins) *string { return &p.TracesUser }, func(p *PortalLogins) *string { return &p.TracesPassEnc }},
	{"einvapi", "E-invoice API user", func(p *PortalLogins) *string { return &p.EinvApiUser }, func(p *PortalLogins) *string { return &p.EinvApiPassEnc }},
	{"ewbapi", "E-way bill API user", func(p *PortalLogins) *string { return &p.EwbApiUser }, func(p *PortalLogins) *string { return &p.EwbApiPassEnc }},
}

func pwKindOf(k string) *pwKind {
	if k == "" {
		k = "ewb"
	}
	for i := range pwKinds {
		if pwKinds[i].Key == k {
			return &pwKinds[i]
		}
	}
	return nil
}

func sessKey(r *http.Request) string {
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value
	}
	return ""
}

// pwUnlockedUntil: when this browser session's unlock ends (0 = locked).
func (a *App) pwUnlockedUntil(r *http.Request, u *User) int64 {
	if u == nil || u.Role != "admin" {
		return 0
	}
	k := sessKey(r)
	a.lim.Lock()
	defer a.lim.Unlock()
	t := a.pwOpen[k]
	if t <= now() {
		delete(a.pwOpen, k)
		return 0
	}
	return t
}

// GET  /api/admin/pwunlock            -> {until}
// POST /api/admin/pwunlock {password} -> {until}   (type your own Billing password)
// POST /api/admin/pwunlock {lock:true} -> locks again
func (a *App) pwUnlock(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method == http.MethodGet {
		jsonOut(w, 200, map[string]int64{"until": a.pwUnlockedUntil(r, u)})
		return
	}
	var in struct {
		Password string
		Lock     bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	k := sessKey(r)
	if in.Lock {
		a.lim.Lock()
		delete(a.pwOpen, k)
		a.lim.Unlock()
		jsonOut(w, 200, map[string]int64{"until": 0})
		return
	}
	bk := "pw:" + u.ID
	a.lim.Lock()
	if b := a.bad[bk]; b[1] > now() {
		a.lim.Unlock()
		fail(w, 429, fmt.Sprintf("Too many wrong tries. Try again after %d minute(s).", (b[1]-now()+59999)/60000))
		return
	}
	a.lim.Unlock()
	a.st.mu.RLock()
	ok := u.check(in.Password)
	a.st.mu.RUnlock()
	if !ok {
		a.lim.Lock()
		b := a.bad[bk]
		b[0]++
		if b[0] >= 5 {
			b = [2]int64{0, now() + 15*60000}
		}
		a.bad[bk] = b
		a.lim.Unlock()
		a.audit(r, u, "portal.unlock.fail", "", "wrong Billing password")
		fail(w, 403, "That is not your Billing password.")
		return
	}
	until := now() + pwUnlockMs
	a.lim.Lock()
	delete(a.bad, bk)
	a.pwOpen[k] = until
	a.lim.Unlock()
	a.audit(r, u, "portal.unlock", "", "saved portal passwords unlocked for 10 minutes")
	jsonOut(w, 200, map[string]int64{"until": until})
}

// GET /api/admin/portallogins – every client's portal user names and which passwords are saved.
// No passwords in here.
func (a *App) portalLoginsAll(w http.ResponseWriter, r *http.Request, u *User) {
	type cell struct {
		User string `json:"user"`
		Has  bool   `json:"has"`
		Tan  string `json:"tan,omitempty"`
	}
	type row struct {
		ID     string          `json:"id"`
		Name   string          `json:"name"`
		Trade  string          `json:"trade,omitempty"`
		GSTIN  string          `json:"gstin,omitempty"`
		PAN    string          `json:"pan,omitempty"`
		Active bool            `json:"active"`
		Cells  map[string]cell `json:"cells"`
	}
	var out []row
	a.st.mu.RLock()
	for _, c := range a.st.Clients {
		p := c.Portal
		x := row{ID: c.ID, Name: c.Name, GSTIN: c.GSTIN, PAN: c.PAN, Active: c.Active, Cells: map[string]cell{}}
		if c.Profile != nil {
			x.Trade = c.Profile.Trade
		}
		for _, k := range pwKinds {
			cl := cell{User: *k.user(&p), Has: *k.enc(&p) != ""}
			if k.Key == "traces" {
				cl.Tan = p.TracesTan
			}
			if cl.User != "" || cl.Has {
				x.Cells[k.Key] = cl
			}
		}
		out = append(out, x)
	}
	a.st.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	kinds := []map[string]string{}
	for _, k := range pwKinds {
		kinds = append(kinds, map[string]string{"key": k.Key, "label": k.Label})
	}
	jsonOut(w, 200, map[string]any{"rows": out, "kinds": kinds, "until": a.pwUnlockedUntil(r, u)})
}

// POST /api/admin/portalpw {client, kind, user, pass, clear}
// Admin only: change one portal login (user name and/or password) without opening the client form.
// A blank pass keeps the saved one; clear removes it.
func (a *App) portalPwSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Kind, User, Pass, Tan string
		Clear                         bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	k := pwKindOf(in.Kind)
	if k == nil {
		fail(w, 400, "Unknown portal.")
		return
	}
	in.User = strings.TrimSpace(in.User)
	if k.Key == "it" {
		in.User = strings.ToUpper(in.User)
	}
	if len(in.User) > 120 || len(in.Pass) > 200 || len(in.Tan) > 20 {
		fail(w, 400, "Too long.")
		return
	}
	sealed := ""
	if in.Pass != "" && !in.Clear {
		s, err := sealText(in.Pass)
		if err != nil {
			fail(w, 400, "Password not saved: "+err.Error())
			return
		}
		sealed = s
	}
	a.st.mu.Lock()
	c := a.st.Clients[in.Client]
	if c == nil {
		a.st.mu.Unlock()
		fail(w, 404, "Client not found.")
		return
	}
	nc := *c
	p := &nc.Portal
	*k.user(p) = in.User
	what := "user name"
	switch {
	case in.Clear:
		*k.enc(p) = ""
		what = "password removed"
	case sealed != "":
		*k.enc(p) = sealed
		what = "password changed"
	}
	if k.Key == "traces" {
		p.TracesTan = strings.ToUpper(strings.TrimSpace(in.Tan))
	}
	a.st.Clients[c.ID] = &nc
	a.st.persist("clients")
	a.st.mu.Unlock()
	a.audit(r, u, "portal.edit", c.Name, k.Label+": "+what)
	jsonOut(w, 200, map[string]any{"ok": true, "has": *k.enc(p) != "", "user": in.User})
}
