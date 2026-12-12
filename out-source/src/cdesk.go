package main

// ClientDesk phone app <-> Billing Tools › Tasks.
//
// The ClientDesk Android app (calls / SMS / WhatsApp -> tasks) talks to "<server>/api/...".
// Billing answers the same API under /cd, so on the phone the server address is
// https://<billing address>/cd and the app needs no change. Phone tasks become Billing tasks and
// Billing tasks (incl. the recurring GST ones) appear on the phones.
//
//	POST /cd/api/auth/login   {username (Billing email), password} -> {token, user, firm}
//	GET  /cd/api/auth/me      POST /cd/api/auth/logout   GET /cd/api/health
//	GET  /cd/api/staff        GET /cd/api/sync/pull?since=   POST /cd/api/sync/push
//
// Clients: every Billing client is sent to the phones (with a stable UUID); clients added on
// a phone (ITR-only individuals …) are kept in a phone client list and linked to a Billing
// client when the GSTIN / PAN matches. Calls and messages (interactions) are stored for the task
// history. Staff see the tasks given to them or by them; the admin (owner) sees everything.

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

type cdClient struct {
	ID        string `json:"id"`
	BillingID string `json:"billingId,omitempty"`
	Name      string `json:"name"`
	Phone     string `json:"phone"`
	AltPhones string `json:"altPhones"`
	Email     string `json:"email"`
	PAN       string `json:"pan"`
	GSTIN     string `json:"gstin"`
	Kind      string `json:"kind"`
	Notes     string `json:"notes"`
	UpdatedMs int64  `json:"updatedMs"`
	Deleted   bool   `json:"deleted"`
	Mod       int64  `json:"mod"`
	Snap      string `json:"snap,omitempty"` // Billing fields last copied
	RemoteMs  int64  `json:"remoteMs,omitempty"`
}

type cdInter struct {
	ID          string `json:"id"`
	ClientID    string `json:"clientId"`
	StaffID     int64  `json:"staffId"`
	Kind        string `json:"kind"`
	Phone       string `json:"phone"`
	ContactName string `json:"contactName"`
	OccurredMs  int64  `json:"occurredMs"`
	DurationSec int    `json:"durationSec"`
	Text        string `json:"text"`
	UpdatedMs   int64  `json:"updatedMs"`
	Deleted     bool   `json:"deleted"`
	Mod         int64  `json:"mod"`
}

type cdToken struct {
	UserID   string `json:"userId"`
	Created  int64  `json:"created"`
	LastUsed int64  `json:"lastUsed"`
	Device   string `json:"device"`
	IP       string `json:"ip"`
}

type cdData struct {
	Clients  map[string]*cdClient `json:"clients"`
	Inters   map[string]*cdInter  `json:"inters"`
	Tokens   map[string]*cdToken  `json:"tokens"` // sha256(token) -> session
	StaffIDs map[string]int64     `json:"staffIds"`
	NextID   int64                `json:"nextId"`
	Anywhere bool                 `json:"anywhere"` // phones may sign in from outside the allowed networks
	Remote   cdRemote             `json:"remote"`   // the office ClientDesk server (cdremote.go)
}

func (s *Store) cdLoad() {
	if s.CD.Clients == nil {
		s.CD.Clients = map[string]*cdClient{}
	}
	if s.CD.Inters == nil {
		s.CD.Inters = map[string]*cdInter{}
	}
	if s.CD.Tokens == nil {
		s.CD.Tokens = map[string]*cdToken{}
	}
	if s.CD.StaffIDs == nil {
		s.CD.StaffIDs = map[string]int64{}
	}
	s.CD.Remote.init()
	if s.CD.NextID == 0 {
		s.CD.NextID = 1
	}
}

func newUUID() string {
	b := []byte(rid(16))
	h := string(b)
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// stableUUID: the phone id of a Billing client.
func stableUUID(seed string) string {
	s := sha1.Sum([]byte("mukundha-billing:" + seed))
	h := hex.EncodeToString(s[:16])
	return h[0:8] + "-" + h[8:12] + "-5" + h[13:16] + "-8" + h[17:20] + "-" + h[20:32]
}

var reUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// staffID: the numeric id the app uses for a user (created on first use).
func (s *Store) staffID(uid string) int64 {
	if n := s.CD.StaffIDs[uid]; n != 0 {
		return n
	}
	n := s.CD.NextID
	s.CD.NextID++
	s.CD.StaffIDs[uid] = n
	s.persist("clientdesk")
	return n
}

func (s *Store) userOfStaffID(n int64) *User {
	for uid, x := range s.CD.StaffIDs {
		if x == n {
			return s.Users[uid]
		}
	}
	return nil
}

func cdTokenHash(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

func cdFail(w http.ResponseWriter, code int, msg string) {
	jsonOut(w, code, map[string]string{"detail": msg})
}

func cdRole(u *User) string {
	if u.Role == "admin" {
		return "owner"
	}
	return "staff"
}

func (a *App) cdStaff(u *User) map[string]any {
	return map[string]any{"id": a.st.staffID(u.ID), "username": u.Email, "name": u.Name, "role": cdRole(u), "phone": "", "is_active": !u.Disabled}
}

func (a *App) cdSession(u *User, tok string) map[string]any {
	firm := a.set.get().Look.AppName
	return map[string]any{"token": tok, "user": a.cdStaff(u), "firm": map[string]any{"id": 1, "name": firm}}
}

type cdHandler func(http.ResponseWriter, *http.Request, *User)

// cdAuth: "Authorization: Token <key>".
func (a *App) cdAuth(next cdHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Token "))
		if tok == "" {
			cdFail(w, 401, "Sign in again.")
			return
		}
		h := cdTokenHash(tok)
		a.st.mu.Lock()
		t := a.st.CD.Tokens[h]
		var u *User
		if t != nil {
			u = a.st.Users[t.UserID]
		}
		if t == nil || u == nil || u.Disabled || u.Role == "client" {
			a.st.mu.Unlock()
			cdFail(w, 401, "Your sign-in has expired. Sign in again.")
			return
		}
		if now()-t.LastUsed > 3600000 { // keep "last used" roughly current without writing on every call
			t.LastUsed, t.IP = now(), clientIP(r)
			a.st.persist("clientdesk")
		}
		a.st.mu.Unlock()
		next(w, r, u)
	}
}

// POST /cd/api/auth/login {username, password}
func (a *App) cdLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if readBody(r, &in) != nil {
		cdFail(w, 400, "Bad request.")
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Username))
	ip := clientIP(r)
	keys := []string{"ip:" + ip, "em:" + email}
	x := a.set.sec()
	a.lim.Lock()
	for _, k := range keys {
		if b := a.bad[k]; b[1] > now() {
			a.lim.Unlock()
			cdFail(w, 429, "Too many wrong attempts. Try again later or ask the admin.")
			return
		}
	}
	a.lim.Unlock()
	a.st.mu.Lock()
	var u *User
	for _, y := range a.st.Users {
		if strings.EqualFold(y.Email, email) {
			u = y
		}
	}
	if u == nil || !u.check(in.Password) {
		a.st.mu.Unlock()
		a.lim.Lock()
		for _, k := range keys {
			b := a.bad[k]
			b[0]++
			limit := int64(x.MaxAttempts)
			if strings.HasPrefix(k, "ip:") {
				limit *= 3
			}
			if b[0] >= limit {
				b = [2]int64{0, now() + int64(x.LockMin)*60000}
			}
			a.bad[k] = b
		}
		a.lim.Unlock()
		a.audit(r, u, "login.fail", email, "ClientDesk phone app")
		cdFail(w, 401, "Wrong email or password. Use your Mukundha Billing email ID and password.")
		return
	}
	if u.Disabled || u.Role == "client" {
		a.st.mu.Unlock()
		cdFail(w, 403, "This login can't use the phone app. Ask the admin.")
		return
	}
	tok := rid(24)
	a.st.CD.Tokens[cdTokenHash(tok)] = &cdToken{UserID: u.ID, Created: now(), LastUsed: now(), Device: trunc(r.Header.Get("User-Agent"), 80), IP: ip}
	a.st.persist("clientdesk")
	out := a.cdSession(u, tok)
	a.st.mu.Unlock()
	a.lim.Lock()
	delete(a.bad, "em:"+email)
	a.lim.Unlock()
	a.audit(r, u, "login.phone", email, "ClientDesk phone app")
	jsonOut(w, 200, out)
}

func (a *App) cdMe(w http.ResponseWriter, r *http.Request, u *User) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Token "))
	a.st.mu.Lock()
	out := a.cdSession(u, tok)
	a.st.mu.Unlock()
	jsonOut(w, 200, out)
}

func (a *App) cdLogout(w http.ResponseWriter, r *http.Request, u *User) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Token "))
	a.st.mu.Lock()
	delete(a.st.CD.Tokens, cdTokenHash(tok))
	a.st.persist("clientdesk")
	a.st.mu.Unlock()
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func (a *App) cdStaffList(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	jsonOut(w, 200, a.cdStaffAll())
}

func (a *App) cdStaffAll() []map[string]any {
	out := []map[string]any{}
	var us []*User
	for _, x := range a.st.Users {
		if x.Role != "client" {
			us = append(us, x)
		}
	}
	sort.Slice(us, func(i, j int) bool { return us[i].Name < us[j].Name })
	for _, x := range us {
		out = append(out, a.cdStaff(x))
	}
	return out
}

func (a *App) cdNoStaffAdd(w http.ResponseWriter, r *http.Request, u *User) {
	cdFail(w, 403, "Add staff logins in Mukundha Billing › Users & Backup. They then sign in here with their email and password.")
}

func cdNoRegister(w http.ResponseWriter, r *http.Request) {
	cdFail(w, 403, "This is the Mukundha Billing server. Choose Sign in and use your Billing email ID and password.")
}

func cdHealth(w http.ResponseWriter, r *http.Request) {
	jsonOut(w, 200, map[string]any{"ok": true, "server_time_ms": now()})
}

/* ---------------- mapping ---------------- */

var cdStatusTo = map[string]string{"open": "todo", "progress": "in_progress", "waiting": "waiting_client", "review": "review", "done": "done", "cancelled": "done"}
var cdStatusFrom = map[string]string{"todo": "open", "in_progress": "progress", "waiting_client": "waiting", "review": "review", "done": "done"}

// cdEnsureClients copies Billing clients to the phone client list (caller holds the lock).
func (s *Store) cdEnsureClients() {
	seen := map[string]bool{}
	for _, c := range s.Clients {
		id := stableUUID(c.ID)
		seen[id] = true
		pan := c.PAN
		if pan == "" && len(c.GSTIN) == 15 {
			pan = c.GSTIN[2:12]
		}
		kind := "firm"
		if len(pan) == 10 {
			switch pan[3] {
			case 'P':
				kind = "individual"
			case 'H':
				kind = "huf"
			case 'C':
				kind = "company"
			case 'T', 'A':
				kind = "trust"
			}
		}
		snap := c.Name + "|" + c.GSTIN + "|" + pan + "|" + c.Email + "|" + c.Phone
		x := s.CD.Clients[id]
		if x == nil {
			x = &cdClient{ID: id, BillingID: c.ID, Name: c.Name, Phone: c.Phone, Email: c.Email, PAN: pan, GSTIN: c.GSTIN, Kind: kind, UpdatedMs: now(), Mod: now(), Snap: snap}
			s.CD.Clients[id] = x
			continue
		}
		if x.Snap != snap || x.Deleted {
			x.Name, x.GSTIN, x.PAN, x.Deleted = c.Name, c.GSTIN, pan, false
			if c.Email != "" {
				x.Email = c.Email
			}
			if c.Phone != "" && x.Phone == "" {
				x.Phone = c.Phone
			}
			x.Snap, x.UpdatedMs, x.Mod = snap, now(), now()
		}
	}
	for _, x := range s.CD.Clients {
		if x.BillingID != "" && !seen[x.ID] && s.Clients[x.BillingID] == nil && !x.Deleted {
			x.Deleted, x.UpdatedMs, x.Mod = true, now(), now()
		}
	}
}

// task client id (Billing id or "cd:<uuid>") <-> phone client id
func (s *Store) cdClientOf(taskClient string) *string {
	if taskClient == "" {
		return nil
	}
	if strings.HasPrefix(taskClient, "cd:") {
		x := taskClient[3:]
		return &x
	}
	x := stableUUID(taskClient)
	return &x
}

func (s *Store) taskClientOf(cdID string) string {
	if cdID == "" {
		return ""
	}
	if c := s.CD.Clients[cdID]; c != nil {
		if c.BillingID != "" && s.Clients[c.BillingID] != nil {
			return c.BillingID
		}
		return "cd:" + cdID
	}
	return ""
}

func (s *Store) cdTaskOut(t *Task) map[string]any {
	var due any
	if t.Due != "" {
		due = t.Due
	}
	var asg any
	if t.AssignedTo != "" && s.Users[t.AssignedTo] != nil {
		asg = s.staffID(t.AssignedTo)
	}
	var by any
	if t.CreatedByID != "" && s.Users[t.CreatedByID] != nil {
		by = s.staffID(t.CreatedByID)
	}
	var done any
	if t.DoneAt != 0 {
		done = t.DoneAt
	}
	var inter any
	if t.InteractionID != "" {
		inter = t.InteractionID
	}
	desc := t.Details
	if len(t.Notes) > 0 { // latest office update visible on the phone
		n := t.Notes[len(t.Notes)-1]
		if n.Text != "" && !strings.HasSuffix(n.By, "(phone)") && !strings.HasSuffix(n.By, "(ClientDesk)") && !strings.Contains(desc, n.Text) {
			desc = strings.TrimSpace(desc + "\n\nLatest update (" + n.By + "): " + n.Text)
		}
	}
	pr := t.Priority
	if pr == "" {
		pr = "normal"
	}
	return map[string]any{"id": t.ID, "client_id": s.cdClientOf(t.ClientID), "title": t.Title, "description": desc,
		"category": firstNonEmpty(t.Category, cdGuessCategory(t.Title)), "status": firstNonEmpty(cdStatusTo[t.Status], "todo"), "priority": pr,
		"due_date": due, "assigned_to": asg, "created_by": by, "source": firstNonEmpty(t.Source, "manual"), "interaction_id": inter,
		"created_ms": t.Created, "completed_ms": done, "updated_ms": t.Updated, "deleted": t.Deleted || t.Status == "cancelled"}
}

func cdGuessCategory(title string) string {
	t := strings.ToLower(title)
	switch {
	case strings.Contains(t, "gst"), strings.Contains(t, "e-way"), strings.Contains(t, "ewb"), strings.Contains(t, "itc"):
		return "gst"
	case strings.Contains(t, "tds"), strings.Contains(t, "tcs"), strings.Contains(t, "24q"), strings.Contains(t, "26q"):
		return "tds"
	case strings.Contains(t, "itr"), strings.Contains(t, "income tax"), strings.Contains(t, "26as"), strings.Contains(t, "ais"):
		return "itr"
	case strings.Contains(t, "roc"), strings.Contains(t, "aoc"), strings.Contains(t, "mgt"), strings.Contains(t, "dir-3"):
		return "roc"
	case strings.Contains(t, "books"), strings.Contains(t, "account"), strings.Contains(t, "tally"), strings.Contains(t, "bank"):
		return "accounts"
	case strings.Contains(t, "invoice"), strings.Contains(t, "fee"), strings.Contains(t, "bill"):
		return "billing"
	}
	return "general"
}

func (s *Store) cdClientOut(c *cdClient) map[string]any {
	return map[string]any{"id": c.ID, "name": c.Name, "phone": c.Phone, "alt_phones": c.AltPhones, "email": c.Email, "pan": c.PAN,
		"gstin": c.GSTIN, "kind": firstNonEmpty(c.Kind, "individual"), "notes": c.Notes, "updated_ms": c.UpdatedMs, "deleted": c.Deleted}
}

func (s *Store) cdInterOut(x *cdInter) map[string]any {
	var cid, sid any
	if x.ClientID != "" {
		cid = x.ClientID
	}
	if x.StaffID != 0 {
		sid = x.StaffID
	}
	return map[string]any{"id": x.ID, "client_id": cid, "staff_id": sid, "kind": x.Kind, "phone": x.Phone, "contact_name": x.ContactName,
		"occurred_ms": x.OccurredMs, "duration_sec": x.DurationSec, "text": x.Text, "updated_ms": x.UpdatedMs, "deleted": x.Deleted}
}

// cdCanClient: a staff member restricted to some clients sees only those (phone-only clients: everyone).
func (s *Store) cdCanClient(u *User, taskClient string) bool {
	if taskClient == "" || strings.HasPrefix(taskClient, "cd:") {
		return true
	}
	return u.canClient(taskClient)
}

/* ---------------- sync ---------------- */

// GET /cd/api/sync/pull?since=<cursor>
func (a *App) cdPull(w http.ResponseWriter, r *http.Request, u *User) {
	var since int64
	if s := r.URL.Query().Get("since"); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			since = t.UnixMilli() - 5000
		}
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	a.st.cdEnsureClients()
	cursor := time.Now().UTC().Format(time.RFC3339Nano)
	admin := u.Role == "admin"
	me := a.st.staffID(u.ID)
	clients := []map[string]any{}
	for _, c := range a.st.CD.Clients {
		if (since == 0 && c.Deleted) || (since > 0 && c.Mod <= since) {
			continue
		}
		if c.BillingID != "" && !u.canClient(c.BillingID) {
			continue
		}
		clients = append(clients, a.st.cdClientOut(c))
	}
	tasks := []map[string]any{}
	for _, t := range a.st.TD.Tasks {
		if (since == 0 && (t.Deleted || t.Status == "cancelled")) || (since > 0 && t.Mod <= since) {
			continue
		}
		if !a.st.canSeeTask(u, t) && !(t.CreatedByID == u.ID) || !a.st.cdCanClient(u, t.ClientID) {
			continue
		}
		tasks = append(tasks, a.st.cdTaskOut(t))
	}
	inters := []map[string]any{}
	for _, x := range a.st.CD.Inters {
		if (since == 0 && (x.Deleted || x.OccurredMs < now()-90*86400000)) || (since > 0 && x.Mod <= since) {
			continue
		}
		if !admin && x.StaffID != me {
			continue
		}
		inters = append(inters, a.st.cdInterOut(x))
	}
	jsonOut(w, 200, map[string]any{"cursor": cursor, "clients": clients, "tasks": tasks, "interactions": inters, "staff": a.cdStaffAll()})
}

type cdTaskIn struct {
	ID            string  `json:"id"`
	ClientID      *string `json:"client_id"`
	Title         string  `json:"title"`
	Description   string  `json:"description"`
	Category      string  `json:"category"`
	Status        string  `json:"status"`
	Priority      string  `json:"priority"`
	DueDate       *string `json:"due_date"`
	AssignedTo    *int64  `json:"assigned_to"`
	Source        string  `json:"source"`
	InteractionID *string `json:"interaction_id"`
	CreatedMs     int64   `json:"created_ms"`
	CompletedMs   *int64  `json:"completed_ms"`
	UpdatedMs     int64   `json:"updated_ms"`
	Deleted       bool    `json:"deleted"`
}

type cdClientIn struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Phone     string `json:"phone"`
	AltPhones string `json:"alt_phones"`
	Email     string `json:"email"`
	PAN       string `json:"pan"`
	GSTIN     string `json:"gstin"`
	Kind      string `json:"kind"`
	Notes     string `json:"notes"`
	UpdatedMs int64  `json:"updated_ms"`
	Deleted   bool   `json:"deleted"`
}

type cdInterIn struct {
	ID          string  `json:"id"`
	ClientID    *string `json:"client_id"`
	Kind        string  `json:"kind"`
	Phone       string  `json:"phone"`
	ContactName string  `json:"contact_name"`
	OccurredMs  int64   `json:"occurred_ms"`
	DurationSec int     `json:"duration_sec"`
	Text        string  `json:"text"`
	UpdatedMs   int64   `json:"updated_ms"`
	Deleted     bool    `json:"deleted"`
}

func strp(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// POST /cd/api/sync/push {clients, interactions, tasks}
func (a *App) cdPush(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
	var in struct {
		Clients      []cdClientIn `json:"clients"`
		Interactions []cdInterIn  `json:"interactions"`
		Tasks        []cdTaskIn   `json:"tasks"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		cdFail(w, 400, "Bad request.")
		return
	}
	type rej struct {
		ID     string `json:"id"`
		Errors string `json:"errors"`
	}
	okC, okI, okT := []string{}, []string{}, []string{}
	badC, badI, badT := []rej{}, []rej{}, []rej{}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	a.st.cdEnsureClients()
	me := a.st.staffID(u.ID)
	billingByTax := map[string]string{}
	for _, c := range a.st.Clients {
		if c.GSTIN != "" {
			billingByTax[c.GSTIN] = c.ID
			if len(c.GSTIN) == 15 {
				billingByTax[c.GSTIN[2:12]] = c.ID
			}
		}
		if c.PAN != "" {
			billingByTax[c.PAN] = c.ID
		}
	}
	// clients
	for _, x := range in.Clients {
		if !reUUID.MatchString(x.ID) || strings.TrimSpace(x.Name) == "" && !x.Deleted {
			badC = append(badC, rej{x.ID, "invalid"})
			continue
		}
		c := a.st.CD.Clients[x.ID]
		if c != nil && c.UpdatedMs > x.UpdatedMs {
			badC = append(badC, rej{x.ID, "stale"})
			continue
		}
		if c != nil && c.BillingID != "" && !u.canClient(c.BillingID) {
			badC = append(badC, rej{x.ID, "not found"})
			continue
		}
		if c == nil {
			c = &cdClient{ID: x.ID}
			a.st.CD.Clients[x.ID] = c
		}
		if x.Deleted && c.BillingID != "" { // a Billing client is not deleted from a phone
			c.UpdatedMs, c.Mod = now(), now()
			okC = append(okC, x.ID)
			continue
		}
		c.Name, c.Phone, c.AltPhones, c.Email = trunc(strings.TrimSpace(x.Name), 200), trunc(x.Phone, 20), trunc(x.AltPhones, 200), trunc(x.Email, 120)
		c.PAN, c.GSTIN = strings.ToUpper(strings.TrimSpace(x.PAN)), strings.ToUpper(strings.TrimSpace(x.GSTIN))
		c.Kind, c.Notes, c.UpdatedMs, c.Deleted, c.Mod = trunc(x.Kind, 12), trunc(x.Notes, 4000), x.UpdatedMs, x.Deleted, now()
		if c.BillingID == "" {
			if id := firstNonEmpty(billingByTax[c.GSTIN], billingByTax[c.PAN]); id != "" && (c.GSTIN != "" || c.PAN != "") {
				// same GSTIN / PAN as a Billing client: use that client (the phone gets it under its Billing id)
				c.BillingID = id
			}
		}
		okC = append(okC, x.ID)
	}
	// interactions
	for _, x := range in.Interactions {
		if !reUUID.MatchString(x.ID) {
			badI = append(badI, rej{x.ID, "invalid"})
			continue
		}
		it := a.st.CD.Inters[x.ID]
		if it != nil && (it.StaffID != me || it.UpdatedMs > x.UpdatedMs) {
			badI = append(badI, rej{x.ID, "stale"})
			continue
		}
		if it == nil {
			it = &cdInter{ID: x.ID, StaffID: me}
			a.st.CD.Inters[x.ID] = it
		}
		cid := strp(x.ClientID)
		if a.st.CD.Clients[cid] == nil {
			cid = ""
		}
		it.ClientID, it.Kind, it.Phone, it.ContactName = cid, trunc(x.Kind, 12), trunc(x.Phone, 20), trunc(x.ContactName, 200)
		it.OccurredMs, it.DurationSec, it.Text, it.UpdatedMs, it.Deleted, it.Mod = x.OccurredMs, x.DurationSec, trunc(x.Text, 4000), x.UpdatedMs, x.Deleted, now()
		okI = append(okI, x.ID)
	}
	// tasks
	changed := false
	for _, x := range in.Tasks {
		if x.ID == "" || len(x.ID) > 64 {
			badT = append(badT, rej{x.ID, "invalid"})
			continue
		}
		t := a.st.TD.Tasks[x.ID]
		if t != nil {
			if !(a.st.canSeeTask(u, t) || t.CreatedByID == u.ID) || !a.st.cdCanClient(u, t.ClientID) {
				badT = append(badT, rej{x.ID, "not found"})
				continue
			}
			if t.Updated > x.UpdatedMs {
				badT = append(badT, rej{x.ID, "stale"})
				continue
			}
		}
		title := trunc(strings.TrimSpace(x.Title), 200)
		if title == "" && !x.Deleted {
			badT = append(badT, rej{x.ID, "title: this field may not be blank"})
			continue
		}
		newTask := t == nil
		if newTask {
			created := x.CreatedMs
			if created == 0 {
				created = now()
			}
			t = &Task{ID: x.ID, AssignedBy: u.Name, CreatedByID: u.ID, Status: "open", Created: created}
		}
		clientID := a.st.taskClientOf(strp(x.ClientID))
		if clientID != "" && !a.st.cdCanClient(u, clientID) {
			clientID = ""
		}
		asg := ""
		if x.AssignedTo != nil {
			if au := a.st.userOfStaffID(*x.AssignedTo); au != nil && !au.Disabled && au.Role != "client" {
				asg = au.ID
			}
		}
		var note string
		if asg == "" {
			asg = firstNonEmpty(t.AssignedTo, u.ID)
		}
		if u.Role != "admin" && asg != u.ID && asg != t.AssignedTo { // staff can't hand work to others
			if au := a.st.Users[asg]; au != nil {
				note = "Asked from the phone to assign this to " + au.Name + " – the admin assigns tasks to others."
			}
			asg = firstNonEmpty(t.AssignedTo, u.ID)
		}
		st := firstNonEmpty(cdStatusFrom[x.Status], "open")
		if t.Status == "cancelled" && !x.Deleted && x.Status != "done" {
			st = t.Status // a cancelled task stays cancelled
		}
		oldStatus := t.Status
		t.Title = firstNonEmpty(title, t.Title)
		if !strings.Contains(x.Description, "\n\nLatest update (") {
			t.Details = trunc(strings.TrimSpace(x.Description), 4000)
		}
		t.ClientID, t.AssignedTo, t.Category, t.Source = clientID, asg, trunc(x.Category, 12), trunc(firstNonEmpty(x.Source, "manual"), 12)
		t.Priority = oneOf(x.Priority, "normal", "low", "normal", "high", "urgent")
		t.Due = ""
		if d := strp(x.DueDate); d != "" {
			if _, err := time.Parse("2006-01-02", d); err == nil {
				t.Due = d
			}
		}
		t.InteractionID = ""
		if iid := strp(x.InteractionID); a.st.CD.Inters[iid] != nil {
			t.InteractionID = iid
		}
		t.Status = st
		if x.CompletedMs != nil && st == "done" {
			t.DoneAt = *x.CompletedMs
		} else if st != "done" {
			t.DoneAt = 0
		}
		t.Deleted = x.Deleted
		t.Updated, t.Mod = x.UpdatedMs, now()
		if note != "" {
			t.Notes = append(t.Notes, TaskNote{By: u.Name + " (phone)", At: now(), Text: note})
			t.Updated = now() + 1 // the phone takes the server copy back
		}
		switch {
		case newTask:
			t.Notes = append(t.Notes, TaskNote{By: u.Name + " (phone)", At: now(), Text: "Created from the ClientDesk app" + optS(cdSourceName[t.Source], " – ")})
		case oldStatus != st:
			t.Notes = append(t.Notes, TaskNote{By: u.Name + " (phone)", At: now(), Status: st})
		}
		a.st.TD.Tasks[t.ID] = t
		changed = true
		okT = append(okT, x.ID)
	}
	a.st.persist("clientdesk")
	if changed {
		a.st.persist("tasks")
	}
	jsonOut(w, 200, map[string]any{
		"accepted":       map[string]any{"clients": okC, "interactions": okI, "tasks": okT},
		"rejected":       map[string]any{"clients": badC, "interactions": badI, "tasks": badT},
		"server_time_ms": now(),
	})
}

var cdSourceName = map[string]string{"call_in": "incoming call", "call_out": "outgoing call", "missed_call": "missed call", "sms": "SMS", "whatsapp": "WhatsApp", "share": "shared message"}

/* ---------------- portal side: phones ---------------- */

// GET /api/cd/devices (admin) – signed-in phones
func (a *App) cdDevices(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type dev struct {
		ID, User, Device, IP string
		Created, LastUsed    int64
	}
	out := []dev{}
	for h, t := range a.st.CD.Tokens {
		nm := "(deleted user)"
		if x := a.st.Users[t.UserID]; x != nil {
			nm = x.Name
		}
		out = append(out, dev{h[:16], nm, t.Device, t.IP, t.Created, t.LastUsed})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastUsed > out[j].LastUsed })
	jsonOut(w, 200, map[string]any{"devices": out, "anywhere": a.st.CD.Anywhere, "path": "/cd"})
}

// POST /api/cd/devices {revoke: id | "all"} or {anywhere: bool} (admin)
func (a *App) cdDevicesSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Revoke   string
		Anywhere *bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	n := 0
	for h := range a.st.CD.Tokens {
		if in.Revoke == "all" || (in.Revoke != "" && strings.HasPrefix(h, in.Revoke)) {
			delete(a.st.CD.Tokens, h)
			n++
		}
	}
	if in.Anywhere != nil {
		a.st.CD.Anywhere = *in.Anywhere
	}
	a.st.persist("clientdesk")
	a.st.mu.Unlock()
	a.audit(r, u, "phone.app", "ClientDesk", fmt.Sprintf("%d sign-in(s) revoked%s", n, map[bool]string{true: "; phones allowed from anywhere", false: ""}[in.Anywhere != nil && *in.Anywhere]))
	jsonOut(w, 200, map[string]any{"ok": true, "revoked": n})
}
