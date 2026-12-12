package main

// Office ClientDesk server <-> Billing.
//
// The office already runs its own ClientDesk server (Django) and the phones sign in to it.
// Billing connects to that server as a client of its sync API, like one more phone:
//
//   - Connect: the admin enters the server address and the ClientDesk owner (or manager)
//     login once. Billing creates its own manager login there ("Mukundha Billing") with a
//     random password and uses only that from then on; the owner password is not stored.
//   - Staff: each Billing user is linked to a ClientDesk login (matched by email / name, or
//     chosen by the admin). Missing logins are created by Billing with a random password
//     that the admin can show and hand over.
//   - Every minute: pull changes since the last cursor (tasks, clients, calls / messages,
//     staff), then push Billing's changed tasks and clients. The newer updated_ms wins on
//     both sides, exactly as between a phone and the server.
//
// The ClientDesk API cannot rename or disable an existing login, so that is done on the
// ClientDesk server itself (Django admin).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type cdRemoteLogin struct {
	Username string `json:"username"`
	PassEnc  string `json:"passEnc"`
	Created  int64  `json:"created"`
}

type cdRemoteStaff struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Active   bool   `json:"is_active"`
}

type cdRemote struct {
	URL       string                    `json:"url"`
	Enabled   bool                      `json:"enabled"`
	Firm      string                    `json:"firm"`
	SyncUser  string                    `json:"syncUser"` // Billing's own manager login on the server
	SyncID    int64                     `json:"syncId"`
	PassEnc   string                    `json:"passEnc"`
	TokenEnc  string                    `json:"tokenEnc"`
	PrevUser  string                    `json:"prevUser,omitempty"` // kept after Disconnect, reused on Connect
	PrevPass  string                    `json:"prevPass,omitempty"`
	Cursor    string                    `json:"cursor"`
	LastSync  int64                     `json:"lastSync"`
	LastErr   string                    `json:"lastErr"`
	LastStats string                    `json:"lastStats"`
	StaffMap  map[string]int64          `json:"staffMap"` // Billing user -> ClientDesk staff id (-1 = do not link)
	Logins    map[string]*cdRemoteLogin `json:"logins"`   // logins Billing created (password sealed)
	Staff     []cdRemoteStaff           `json:"staff"`    // last staff list from the server
	Alias     map[string]string         `json:"alias"`    // Billing client -> client id already on the server
	// staff
	NoAutoStaff bool              `json:"noAutoStaff,omitempty"` // off = every Billing staff member gets a ClientDesk login automatically
	StaffErr    map[string]string `json:"staffErr,omitempty"`    // Billing user -> why the login could not be made / updated
	StaffSnap   map[string]string `json:"staffSnap,omitempty"`   // Billing user -> name|role|active last sent to the server
	NoStaffEdit bool              `json:"noStaffEdit,omitempty"` // the server cannot update logins (old ClientDesk server)
}

var cdSyncMu sync.Mutex // one sync at a time

func (r *cdRemote) init() {
	if r.StaffMap == nil {
		r.StaffMap = map[string]int64{}
	}
	if r.Logins == nil {
		r.Logins = map[string]*cdRemoteLogin{}
	}
	if r.Alias == nil {
		r.Alias = map[string]string{}
	}
	if r.StaffErr == nil {
		r.StaffErr = map[string]string{}
	}
	if r.StaffSnap == nil {
		r.StaffSnap = map[string]string{}
	}
}

/* ---------------- HTTP ---------------- */

var cdHTTP = &http.Client{Timeout: 40 * time.Second}

type cdHTTPError struct {
	Code int
	Msg  string
}

func (e *cdHTTPError) Error() string { return e.Msg }

func cdNormURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("Enter the ClientDesk server address, e.g. https://clientdesk.example.com")
	}
	h := u.Hostname()
	if u.Scheme == "http" && h != "localhost" && h != "127.0.0.1" {
		return "", errors.New("Use the https:// address of the ClientDesk server (passwords must not travel unencrypted).")
	}
	p := strings.TrimRight(u.Path, "/")
	p = strings.TrimSuffix(p, "/api")
	return u.Scheme + "://" + u.Host + p, nil
}

// cdCall: one request to the ClientDesk server; out may be nil.
func cdCall(base, token, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+"/api/"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "MukundhaBilling/"+version)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Token "+token)
	}
	res, err := cdHTTP.Do(req)
	if err != nil {
		return &cdHTTPError{0, "ClientDesk server not reachable: " + trunc(err.Error(), 160)}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 50<<20))
	if res.StatusCode >= 300 {
		msg := ""
		var d map[string]any
		if json.Unmarshal(data, &d) == nil {
			if s, ok := d["detail"].(string); ok {
				msg = s
			} else {
				b, _ := json.Marshal(d)
				msg = trunc(string(b), 200)
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("ClientDesk server answered %d", res.StatusCode)
			if res.StatusCode == 404 {
				msg += " – check the address (it should open the ClientDesk server, not a web page)"
			}
		}
		return &cdHTTPError{res.StatusCode, msg}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return &cdHTTPError{res.StatusCode, "The address did not answer like a ClientDesk server."}
		}
	}
	return nil
}

type cdLoginOut struct {
	Token string        `json:"token"`
	User  cdRemoteStaff `json:"user"`
	Firm  struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"firm"`
}

func cdRemoteLoginCall(base, user, pass string) (*cdLoginOut, error) {
	var o cdLoginOut
	if err := cdCall(base, "", "POST", "auth/login", map[string]string{"username": user, "password": pass}, &o); err != nil {
		return nil, err
	}
	if o.Token == "" {
		return nil, errors.New("The address did not answer like a ClientDesk server.")
	}
	return &o, nil
}

// cdToken: the sync login's token (signs in again with the saved password when it expired).
func (a *App) cdRemoteToken(fresh bool) (base, tok string, err error) {
	a.st.mu.RLock()
	rm := a.st.CD.Remote
	a.st.mu.RUnlock()
	if rm.URL == "" || rm.SyncUser == "" {
		return "", "", errors.New("Not connected to a ClientDesk server.")
	}
	if !fresh && rm.TokenEnc != "" {
		if t, e := openText(rm.TokenEnc); e == nil && t != "" {
			return rm.URL, t, nil
		}
	}
	pw, err := openText(rm.PassEnc)
	if err != nil || pw == "" {
		return "", "", errors.New("The Billing login on the ClientDesk server is missing – connect again.")
	}
	o, err := cdRemoteLoginCall(rm.URL, rm.SyncUser, pw)
	if err != nil {
		return "", "", fmt.Errorf("Billing's ClientDesk login failed (%s) – connect again with the owner login.", err.Error())
	}
	enc, _ := sealText(o.Token)
	a.st.mu.Lock()
	a.st.CD.Remote.TokenEnc, a.st.CD.Remote.SyncID = enc, o.User.ID
	a.st.persist("clientdesk")
	a.st.mu.Unlock()
	return rm.URL, o.Token, nil
}

// cdRemoteDo: call with the sync token; on 401 sign in again once.
func (a *App) cdRemoteDo(method, path string, body, out any) error {
	base, tok, err := a.cdRemoteToken(false)
	if err != nil {
		return err
	}
	err = cdCall(base, tok, method, path, body, out)
	var he *cdHTTPError
	if errors.As(err, &he) && (he.Code == 401 || he.Code == 403 && strings.Contains(strings.ToLower(he.Msg), "credentials")) {
		if base, tok, err = a.cdRemoteToken(true); err != nil {
			return err
		}
		err = cdCall(base, tok, method, path, body, out)
	}
	return err
}

/* ---------------- sync ---------------- */

type cdPullIn struct {
	Cursor  string        `json:"cursor"`
	Clients []cdClientIn  `json:"clients"`
	Tasks   []cdRemTaskIn `json:"tasks"`
	Inters  []struct {
		cdInterIn
		StaffID *int64 `json:"staff_id"`
	} `json:"interactions"`
	Staff []cdRemoteStaff `json:"staff"`
}

type cdRemTaskIn struct {
	cdTaskIn
	CreatedBy *int64 `json:"created_by"`
}

var reEmail = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

func remoteTaskID(id string) string {
	if reUUID.MatchString(id) {
		return strings.ToLower(id)
	}
	return stableUUID("task:" + id)
}

// remoteClientOf: the server's client id for a task's client.
func (s *Store) remoteClientOf(taskClient string) *string {
	if taskClient != "" && !strings.HasPrefix(taskClient, "cd:") {
		if al := s.CD.Remote.Alias[taskClient]; al != "" {
			return &al
		}
	}
	return s.cdClientOf(taskClient)
}

func (s *Store) remoteUserOf(id *int64) *User {
	if id == nil {
		return nil
	}
	for uid, n := range s.CD.Remote.StaffMap {
		if n == *id {
			if u := s.Users[uid]; u != nil {
				return u
			}
		}
	}
	return nil
}

func (s *Store) remoteStaffName(id *int64) string {
	if id == nil {
		return ""
	}
	for _, x := range s.CD.Remote.Staff {
		if x.ID == *id {
			return firstNonEmpty(x.Name, x.Username)
		}
	}
	return ""
}

func normPhone(p string) string {
	d := regexp.MustCompile(`\D`).ReplaceAllString(p, "")
	if len(d) > 10 {
		d = d[len(d)-10:]
	}
	if len(d) < 10 {
		return ""
	}
	return d
}

// cdAutoMap links Billing users to ClientDesk logins with the same email / username or name.
func (s *Store) cdAutoMap() {
	rm := &s.CD.Remote
	used := map[int64]bool{}
	for _, n := range rm.StaffMap {
		used[n] = true
	}
	for _, u := range s.Users {
		if u.Role == "client" || rm.StaffMap[u.ID] != 0 {
			continue
		}
		var hit int64
		for _, x := range rm.Staff {
			if used[x.ID] {
				continue
			}
			if strings.EqualFold(x.Username, u.Email) || (u.Email != "" && strings.EqualFold(x.Username, strings.Split(u.Email, "@")[0])) {
				hit = x.ID
				break
			}
		}
		if hit == 0 {
			n := 0
			for _, x := range rm.Staff {
				if !used[x.ID] && x.Name != "" && strings.EqualFold(strings.TrimSpace(x.Name), strings.TrimSpace(u.Name)) {
					hit, n = x.ID, n+1
				}
			}
			if n != 1 {
				hit = 0
			}
		}
		if hit != 0 {
			rm.StaffMap[u.ID], used[hit] = hit, true
		}
	}
}

// cdRemoteSync: one pull + push round.
func (a *App) cdRemoteSync() (string, error) {
	cdSyncMu.Lock()
	defer cdSyncMu.Unlock()
	a.st.mu.RLock()
	cursor := a.st.CD.Remote.Cursor
	a.st.mu.RUnlock()
	q := "sync/pull"
	if cursor != "" {
		q += "?since=" + url.QueryEscape(cursor)
	}
	var in cdPullIn
	err := a.cdRemoteDo("GET", q, nil, &in)
	if err != nil {
		a.cdRemoteErr(err)
		return "", err
	}

	a.st.mu.Lock()
	s := a.st
	s.cdEnsureClients()
	rm := &s.CD.Remote
	rm.init()
	if len(in.Staff) > 0 {
		rm.Staff = in.Staff
	}
	s.cdAutoMap()
	// Billing clients by GSTIN / PAN / phone / name for linking clients that already exist on the server
	byTax, byPhone, byName := map[string]string{}, map[string][]string{}, map[string][]string{}
	for _, c := range s.Clients {
		if c.GSTIN != "" {
			byTax[strings.ToUpper(c.GSTIN)] = c.ID
			if len(c.GSTIN) == 15 {
				byTax[strings.ToUpper(c.GSTIN[2:12])] = c.ID
			}
		}
		if c.PAN != "" {
			byTax[strings.ToUpper(c.PAN)] = c.ID
		}
		if p := normPhone(c.Phone); p != "" {
			byPhone[p] = append(byPhone[p], c.ID)
		}
		byName[strings.ToLower(strings.TrimSpace(c.Name))] = append(byName[strings.ToLower(strings.TrimSpace(c.Name))], c.ID)
	}
	nC, nT, nI := 0, 0, 0
	for _, x := range in.Clients {
		id := strings.ToLower(x.ID)
		if !reUUID.MatchString(id) {
			continue
		}
		c := s.CD.Clients[id]
		if c != nil && c.UpdatedMs >= x.UpdatedMs {
			continue
		}
		if c == nil {
			c = &cdClient{ID: id}
			s.CD.Clients[id] = c
		}
		if x.Deleted && c.BillingID != "" && c.ID == stableUUID(c.BillingID) {
			c.UpdatedMs, c.Mod = now(), now() // a Billing client is not deleted from ClientDesk: send it back
			continue
		}
		c.Name, c.Phone, c.AltPhones, c.Email = trunc(strings.TrimSpace(x.Name), 200), trunc(x.Phone, 20), trunc(x.AltPhones, 200), trunc(x.Email, 120)
		c.PAN, c.GSTIN = strings.ToUpper(strings.TrimSpace(x.PAN)), strings.ToUpper(strings.TrimSpace(x.GSTIN))
		c.Kind, c.Notes, c.Deleted = trunc(x.Kind, 12), trunc(x.Notes, 4000), x.Deleted
		c.UpdatedMs, c.RemoteMs, c.Mod = x.UpdatedMs, x.UpdatedMs, now()
		if c.BillingID == "" {
			bid := firstNonEmpty(byTax[c.GSTIN], byTax[c.PAN])
			if bid == "" {
				if l := byPhone[normPhone(c.Phone)]; len(l) == 1 {
					bid = l[0]
				} else if l := byName[strings.ToLower(c.Name)]; len(l) == 1 && len(byPhone[normPhone(c.Phone)]) == 0 {
					bid = l[0]
				}
			}
			if bid != "" {
				c.BillingID = bid
			}
		}
		if c.BillingID != "" && c.ID != stableUUID(c.BillingID) && !c.Deleted && rm.Alias[c.BillingID] == "" {
			rm.Alias[c.BillingID] = c.ID // the server already had this client: keep using its id
		}
		if c.Deleted && c.BillingID != "" && rm.Alias[c.BillingID] == c.ID {
			delete(rm.Alias, c.BillingID)
		}
		nC++
	}
	for _, x := range in.Inters {
		id := strings.ToLower(x.ID)
		if !reUUID.MatchString(id) {
			continue
		}
		it := s.CD.Inters[id]
		if it != nil && it.UpdatedMs >= x.UpdatedMs {
			continue
		}
		if it == nil {
			it = &cdInter{ID: id}
			s.CD.Inters[id] = it
		}
		if u := s.remoteUserOf(x.StaffID); u != nil {
			it.StaffID = s.staffID(u.ID)
		}
		cid := strings.ToLower(strp(x.ClientID))
		if s.CD.Clients[cid] == nil {
			cid = ""
		}
		it.ClientID, it.Kind, it.Phone, it.ContactName = cid, trunc(x.Kind, 12), trunc(x.Phone, 20), trunc(x.ContactName, 200)
		it.OccurredMs, it.DurationSec, it.Text, it.UpdatedMs, it.Deleted, it.Mod = x.OccurredMs, x.DurationSec, trunc(x.Text, 4000), x.UpdatedMs, x.Deleted, now()
		nI++
	}
	// tasks
	legacy := map[string]string{}
	for id := range s.TD.Tasks {
		if !reUUID.MatchString(id) {
			legacy[stableUUID("task:"+id)] = id
		}
	}
	syncName := "Phone"
	for _, x := range in.Tasks {
		id := strings.ToLower(x.ID)
		if l := legacy[id]; l != "" {
			id = l
		}
		t := s.TD.Tasks[id]
		if t != nil && t.Updated >= x.UpdatedMs {
			if t.RemoteMs < x.UpdatedMs && t.Updated == x.UpdatedMs {
				t.RemoteMs = x.UpdatedMs
			}
			continue
		}
		title := trunc(strings.TrimSpace(x.Title), 200)
		if t == nil && (title == "" || x.Deleted) {
			continue
		}
		who := firstNonEmpty(s.remoteStaffName(x.CreatedBy), syncName)
		newTask := t == nil
		if newTask {
			created := x.CreatedMs
			if created == 0 {
				created = now()
			}
			t = &Task{ID: id, Status: "open", Created: created, AssignedBy: who}
			if u := s.remoteUserOf(x.CreatedBy); u != nil {
				t.CreatedByID, t.AssignedBy = u.ID, u.Name
			}
		}
		oldStatus, oldAsg := t.Status, t.AssignedTo
		t.Title = firstNonEmpty(title, t.Title)
		desc := x.Description
		if i := strings.Index(desc, "\n\nLatest update ("); i >= 0 {
			desc = desc[:i]
		}
		t.Details = trunc(strings.TrimSpace(desc), 4000)
		t.ClientID = s.taskClientOf(strings.ToLower(strp(x.ClientID)))
		var note string
		if x.AssignedTo == nil {
			// left as it is in Billing
		} else if u := s.remoteUserOf(x.AssignedTo); u != nil && !u.Disabled {
			t.AssignedTo = u.ID
		} else if nm := s.remoteStaffName(x.AssignedTo); nm != "" && newTask {
			note = "Assigned in ClientDesk to " + nm + " (not linked to a Billing user – link them in 📱 Phone app)."
		}
		t.Category, t.Source = trunc(x.Category, 12), trunc(firstNonEmpty(x.Source, "manual"), 12)
		t.Priority = oneOf(x.Priority, "normal", "low", "normal", "high", "urgent")
		t.Due = ""
		if d := strp(x.DueDate); d != "" {
			if _, err := time.Parse("2006-01-02", d); err == nil {
				t.Due = d
			}
		}
		if iid := strings.ToLower(strp(x.InteractionID)); s.CD.Inters[iid] != nil {
			t.InteractionID = iid
		} else {
			t.InteractionID = ""
		}
		st := firstNonEmpty(cdStatusFrom[x.Status], "open")
		if t.Status == "cancelled" && x.Status != "done" {
			st = "cancelled"
		}
		t.Status = st
		if x.CompletedMs != nil && st == "done" {
			t.DoneAt = *x.CompletedMs
		} else if st != "done" {
			t.DoneAt = 0
		}
		t.Deleted = x.Deleted
		t.Updated, t.RemoteMs, t.Mod = x.UpdatedMs, x.UpdatedMs, now()
		by := syncName + " (ClientDesk)"
		switch {
		case newTask:
			t.Notes = append(t.Notes, TaskNote{By: who + " (ClientDesk)", At: now(), Text: "Created in ClientDesk" + optS(cdSourceName[t.Source], " – ")})
		case oldStatus != st:
			t.Notes = append(t.Notes, TaskNote{By: by, At: now(), Status: st})
		}
		if oldAsg != t.AssignedTo && !newTask {
			if u := s.Users[t.AssignedTo]; u != nil {
				t.Notes = append(t.Notes, TaskNote{By: by, At: now(), Text: "Reassigned to " + u.Name})
			}
		}
		if note != "" {
			t.Notes = append(t.Notes, TaskNote{By: by, At: now(), Text: note})
		}
		s.TD.Tasks[t.ID] = t
		nT++
	}
	rm.Cursor = firstNonEmpty(in.Cursor, rm.Cursor)
	s.persist("clientdesk")
	if nT > 0 {
		s.persist("tasks")
	}
	a.st.mu.Unlock()

	staffNote := a.cdStaffRound() // Billing staff -> ClientDesk logins (create / update)

	a.st.mu.Lock()

	// push: clients and tasks changed in Billing since they were last in step
	type pc struct {
		ID string
		Ms int64
	}
	pushC, pushT := []map[string]any{}, []map[string]any{}
	var sentC, sentT []pc
	for _, c := range s.CD.Clients {
		if c.UpdatedMs <= c.RemoteMs || (c.Deleted && c.RemoteMs == 0) {
			continue
		}
		if c.BillingID != "" && c.ID == stableUUID(c.BillingID) && rm.Alias[c.BillingID] != "" {
			continue // the server has its own copy of this client
		}
		o := s.cdClientOut(c)
		if !reEmail.MatchString(c.Email) {
			o["email"] = ""
		}
		o["name"] = trunc(firstNonEmpty(c.Name, "(no name)"), 200)
		o["phone"], o["pan"], o["gstin"] = trunc(c.Phone, 20), trunc(c.PAN, 10), trunc(c.GSTIN, 15)
		o["kind"] = oneOf(c.Kind, "individual", "individual", "huf", "firm", "llp", "company", "trust", "other")
		pushC = append(pushC, o)
		sentC = append(sentC, pc{c.ID, c.UpdatedMs})
	}
	for _, t := range s.TD.Tasks {
		if t.Updated <= t.RemoteMs || ((t.Deleted || t.Status == "cancelled") && t.RemoteMs == 0) {
			continue
		}
		o := s.cdTaskOut(t)
		o["id"] = remoteTaskID(t.ID)
		o["client_id"] = s.remoteClientOf(t.ClientID)
		o["title"] = trunc(firstNonEmpty(t.Title, "(no title)"), 200)
		o["category"] = oneOf(fmt.Sprint(o["category"]), "general", "gst", "itr", "tds", "roc", "accounts", "billing", "general")
		o["source"] = oneOf(t.Source, "manual", "call_in", "call_out", "missed_call", "sms", "whatsapp", "share", "manual")
		var asg any
		if n := rm.StaffMap[t.AssignedTo]; n > 0 {
			asg = n
		}
		o["assigned_to"] = asg
		delete(o, "created_by")
		if iid := t.InteractionID; iid == "" || !reUUID.MatchString(iid) {
			o["interaction_id"] = nil
		}
		pushT = append(pushT, o)
		sentT = append(sentT, pc{t.ID, t.Updated})
	}
	s.persist("clientdesk")
	if nT > 0 {
		s.persist("tasks")
	}
	a.st.mu.Unlock()

	pushed := 0
	const chunk = 300
	type rejRow struct {
		ID     string `json:"id"`
		Errors any    `json:"errors"`
	}
	var rejects []string
	send := func(clients, tasks []map[string]any, sc, stt []pc) error {
		var out struct {
			Accepted struct{ Clients, Tasks []string } `json:"accepted"`
			Rejected struct{ Clients, Tasks []rejRow } `json:"rejected"`
		}
		body := map[string]any{"clients": clients, "interactions": []any{}, "tasks": tasks}
		if err := a.cdRemoteDo("POST", "sync/push", body, &out); err != nil {
			return err
		}
		ok := map[string]bool{}
		for _, id := range out.Accepted.Clients {
			ok["c"+strings.ToLower(id)] = true
		}
		for _, id := range out.Accepted.Tasks {
			ok["t"+strings.ToLower(id)] = true
		}
		for _, r := range out.Rejected.Clients {
			if fmt.Sprint(r.Errors) != "stale" {
				rejects = append(rejects, "client "+fmt.Sprint(r.Errors))
			}
		}
		for _, r := range out.Rejected.Tasks {
			if fmt.Sprint(r.Errors) != "stale" {
				rejects = append(rejects, "task "+fmt.Sprint(r.Errors))
			}
		}
		a.st.mu.Lock()
		for _, x := range sc { // accepted, stale (the newer copy comes with the next pull) or refused: not resent until it changes
			if c := a.st.CD.Clients[x.ID]; c != nil && c.RemoteMs < x.Ms {
				c.RemoteMs = x.Ms
				if ok["c"+x.ID] {
					pushed++
				}
			}
		}
		for _, x := range stt {
			rid := remoteTaskID(x.ID)
			if t := a.st.TD.Tasks[x.ID]; t != nil && t.RemoteMs < x.Ms {
				t.RemoteMs = x.Ms
				if ok["t"+rid] {
					pushed++
				}
			}
		}
		a.st.persist("clientdesk")
		a.st.persist("tasks")
		a.st.mu.Unlock()
		return nil
	}
	for i := 0; i < len(pushC) || i < len(pushT); i += chunk {
		var cs, ts []map[string]any
		var scs, sts []pc
		if i < len(pushC) {
			j := min(i+chunk, len(pushC))
			cs, scs = pushC[i:j], sentC[i:j]
		}
		if i < len(pushT) {
			j := min(i+chunk, len(pushT))
			ts, sts = pushT[i:j], sentT[i:j]
		}
		if cs == nil {
			cs = []map[string]any{}
		}
		if ts == nil {
			ts = []map[string]any{}
		}
		if err := send(cs, ts, scs, sts); err != nil {
			a.cdRemoteErr(err)
			return "", err
		}
	}
	stats := fmt.Sprintf("received %d task(s), %d client(s), %d call/message(s); sent %d", nT, nC, nI, pushed) + staffNote
	a.st.mu.Lock()
	a.st.CD.Remote.LastSync, a.st.CD.Remote.LastErr = now(), ""
	if len(rejects) > 0 {
		a.st.CD.Remote.LastErr = fmt.Sprintf("%d row(s) refused by the server, e.g. %s", len(rejects), trunc(rejects[0], 160))
	}
	if nT+nC+nI+pushed > 0 || staffNote != "" || a.st.CD.Remote.LastStats == "" {
		a.st.CD.Remote.LastStats = stats
	}
	a.st.persist("clientdesk")
	a.st.mu.Unlock()
	return stats, nil
}

// cdKick: sync soon (caller may hold the store lock).
func (a *App) cdKick() {
	go func() {
		time.Sleep(time.Second)
		a.st.mu.RLock()
		on := a.st.CD.Remote.Enabled && a.st.CD.Remote.SyncUser != ""
		a.st.mu.RUnlock()
		if on {
			a.cdRemoteSync()
		}
	}()
}

func (a *App) cdRemoteErr(err error) {
	a.st.mu.Lock()
	a.st.CD.Remote.LastErr = trunc(err.Error(), 300)
	a.st.CD.Remote.LastSync = now()
	a.st.persist("clientdesk")
	a.st.mu.Unlock()
}

// cdRemoteLoop: sync every minute while connected (back off to 10 minutes after errors).
func (a *App) cdRemoteLoop() {
	time.Sleep(20 * time.Second)
	fails := 0
	for {
		a.st.mu.RLock()
		on := a.st.CD.Remote.Enabled && a.st.CD.Remote.URL != "" && a.st.CD.Remote.SyncUser != ""
		a.st.mu.RUnlock()
		wait := time.Minute
		if on {
			if _, err := a.cdRemoteSync(); err != nil {
				fails++
				wait = time.Duration(min(fails, 10)) * time.Minute
			} else {
				fails = 0
			}
		}
		time.Sleep(wait)
	}
}

/* ---------------- admin endpoints ---------------- */

// GET /api/cd/remote
func (a *App) cdRemoteGet(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	rm := &a.st.CD.Remote
	rm.init()
	type urow struct {
		ID, Name, Email, Role string
		RemoteID              int64
		RemoteUser            string
		HasPass               bool
		Err                   string
	}
	users := []urow{}
	for _, x := range a.st.Users {
		if x.Role == "client" {
			continue
		}
		ro := urow{ID: x.ID, Name: x.Name, Email: x.Email, Role: x.Role, RemoteID: rm.StaffMap[x.ID], Err: rm.StaffErr[x.ID]}
		for _, s := range rm.Staff {
			if s.ID == ro.RemoteID {
				ro.RemoteUser = s.Username
			}
		}
		if l := rm.Logins[x.ID]; l != nil && l.PassEnc != "" && strings.EqualFold(l.Username, ro.RemoteUser) {
			ro.HasPass = true
		}
		if x.Disabled {
			ro.Role += " (disabled)"
		}
		users = append(users, ro)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
	staff, only := []cdRemoteStaff{}, []cdRemoteStaff{}
	linked := map[int64]bool{}
	for _, n := range rm.StaffMap {
		linked[n] = true
	}
	for _, s := range rm.Staff {
		if s.ID != rm.SyncID && !strings.HasPrefix(s.Username, "mukundha-billing") {
			staff = append(staff, s)
			if !linked[s.ID] {
				only = append(only, s)
			}
		}
	}
	jsonOut(w, 200, map[string]any{"url": rm.URL, "enabled": rm.Enabled, "connected": rm.SyncUser != "", "firm": rm.Firm, "syncUser": rm.SyncUser,
		"lastSync": rm.LastSync, "lastErr": rm.LastErr, "lastStats": rm.LastStats, "staff": staff, "users": users,
		"onlyRemote": only, "autoStaff": !rm.NoAutoStaff, "staffEdit": !rm.NoStaffEdit})
}

// POST /api/cd/remote {action: connect|disconnect|enable|sync|link|create|password, ...}
func (a *App) cdRemotePost(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Action   string
		URL      string
		Username string
		Password string
		Enabled  bool
		User     string
		RemoteID int64
		Users    []string
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	switch in.Action {
	case "connect":
		a.cdConnect(w, r, u, in.URL, strings.TrimSpace(in.Username), in.Password)
	case "disconnect":
		a.st.mu.Lock()
		rm := &a.st.CD.Remote
		if rm.SyncUser != "" {
			rm.PrevUser, rm.PrevPass = rm.SyncUser, rm.PassEnc
		}
		rm.Enabled, rm.TokenEnc, rm.PassEnc, rm.SyncUser, rm.LastErr = false, "", "", "", ""
		a.st.persist("clientdesk")
		a.st.mu.Unlock()
		a.audit(r, u, "phone.app", "ClientDesk server", "disconnected")
		jsonOut(w, 200, map[string]any{"ok": true})
	case "enable":
		a.st.mu.Lock()
		a.st.CD.Remote.Enabled = in.Enabled && a.st.CD.Remote.SyncUser != ""
		a.st.persist("clientdesk")
		a.st.mu.Unlock()
		jsonOut(w, 200, map[string]any{"ok": true})
	case "autostaff":
		a.st.mu.Lock()
		a.st.CD.Remote.NoAutoStaff = !in.Enabled
		a.st.persist("clientdesk")
		a.st.mu.Unlock()
		if in.Enabled {
			go a.cdRemoteSync()
		}
		jsonOut(w, 200, map[string]any{"ok": true})
	case "sync":
		a.st.mu.Lock()
		a.st.CD.Remote.init()
		a.st.CD.Remote.StaffErr = map[string]string{} // Sync now retries staff that failed before
		a.st.CD.Remote.NoStaffEdit = false
		a.st.mu.Unlock()
		st, err := a.cdRemoteSync()
		if err != nil {
			fail(w, 502, err.Error())
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true, "stats": st})
	case "link":
		a.st.mu.Lock()
		rm := &a.st.CD.Remote
		rm.init()
		x := a.st.Users[in.User]
		if x == nil {
			a.st.mu.Unlock()
			fail(w, 404, "User not found.")
			return
		}
		if in.RemoteID > 0 {
			for uid, n := range rm.StaffMap {
				if n == in.RemoteID && uid != in.User {
					rm.StaffMap[uid] = -1 // one ClientDesk login belongs to one Billing user
				}
			}
			rm.StaffMap[in.User] = in.RemoteID
		} else {
			rm.StaffMap[in.User] = -1
		}
		for _, t := range a.st.TD.Tasks { // resend this person's open tasks with the new link
			if t.AssignedTo == in.User && t.Status != "done" && !t.Deleted {
				t.RemoteMs = 0
			}
		}
		a.st.persist("clientdesk")
		a.st.persist("tasks")
		a.st.mu.Unlock()
		a.audit(r, u, "phone.app", x.Name, fmt.Sprintf("linked to ClientDesk staff #%d", in.RemoteID))
		jsonOut(w, 200, map[string]any{"ok": true})
	case "create":
		a.cdCreateStaff(w, r, u, in.Users)
	case "password":
		a.st.mu.RLock()
		l := a.st.CD.Remote.Logins[in.User]
		a.st.mu.RUnlock()
		if l == nil || l.PassEnc == "" {
			fail(w, 404, "Billing did not create this login, so it doesn't know the password. Reset it on the ClientDesk server.")
			return
		}
		pw, err := openText(l.PassEnc)
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		a.audit(r, u, "phone.app", l.Username, "ClientDesk password shown")
		jsonOut(w, 200, map[string]any{"username": l.Username, "password": pw})
	default:
		fail(w, 400, "Unknown action.")
	}
}

func cdRandPass() string {
	const al = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := []byte(rid(12))
	out := make([]byte, 12)
	for i := range out {
		out[i] = al[int(b[i]+b[(i+12)%len(b)])%len(al)]
	}
	return string(out[:4]) + "-" + string(out[4:8]) + "-" + string(out[8:])
}

func (a *App) cdConnect(w http.ResponseWriter, r *http.Request, u *User, raw, user, pass string) {
	base, err := cdNormURL(raw)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if user == "" || pass == "" {
		fail(w, 400, "Enter the ClientDesk owner (or manager) username and password.")
		return
	}
	var h map[string]any
	if err := cdCall(base, "", "GET", "health", nil, &h); err != nil || h["ok"] != true {
		msg := "The address did not answer like a ClientDesk server."
		if err != nil {
			msg = err.Error()
		}
		fail(w, 502, msg)
		return
	}
	o, err := cdRemoteLoginCall(base, user, pass)
	if err != nil {
		fail(w, 401, "ClientDesk sign-in failed: "+err.Error())
		return
	}
	if o.User.Role != "owner" && o.User.Role != "manager" {
		fail(w, 403, "Use the ClientDesk owner or a manager login – a staff login can't add staff or see every task.")
		return
	}
	// Billing's own manager login on the server (the owner password is not kept, and the
	// owner signing out on a phone doesn't stop the sync).
	a.st.mu.RLock()
	old := a.st.CD.Remote
	a.st.mu.RUnlock()
	syncUser, syncPass, syncTok := "", "", ""
	var syncID int64
	for _, c := range [][2]string{{old.SyncUser, old.PassEnc}, {old.PrevUser, old.PrevPass}} {
		if old.URL != base || c[0] == "" || syncUser != "" {
			continue
		}
		if pw, e := openText(c[1]); e == nil && pw != "" {
			if so, e := cdRemoteLoginCall(base, c[0], pw); e == nil {
				syncUser, syncPass, syncTok, syncID = c[0], pw, so.Token, so.User.ID
			}
		}
	}
	if syncUser == "" {
		syncPass = cdRandPass() + cdRandPass()
		for i := 0; i < 3 && syncUser == ""; i++ {
			name := "mukundha-billing"
			if i > 0 {
				name += "-" + rid(2)
			}
			var st cdRemoteStaff
			err := cdCall(base, o.Token, "POST", "staff", map[string]string{"username": name, "password": syncPass, "name": "Mukundha Billing (sync)", "role": "manager"}, &st)
			if err == nil {
				syncUser = name
				break
			}
			var he *cdHTTPError
			if !(errors.As(err, &he) && he.Code == 400 && strings.Contains(he.Msg, "taken")) {
				fail(w, 502, "Could not create Billing's login on the ClientDesk server: "+err.Error())
				return
			}
		}
		if syncUser == "" {
			fail(w, 502, "Could not create Billing's login on the ClientDesk server.")
			return
		}
		so, err := cdRemoteLoginCall(base, syncUser, syncPass)
		if err != nil {
			fail(w, 502, "Billing's new ClientDesk login could not sign in: "+err.Error())
			return
		}
		syncTok, syncID = so.Token, so.User.ID
	}
	pe, err := sealText(syncPass)
	if err != nil {
		fail(w, 500, "Could not protect the password: "+err.Error())
		return
	}
	te, _ := sealText(syncTok)
	a.st.mu.Lock()
	rm := &a.st.CD.Remote
	rm.init()
	if rm.URL != base { // a different server: everything is sent again
		rm.Cursor, rm.Alias, rm.StaffMap, rm.Staff = "", map[string]string{}, map[string]int64{}, nil
		for _, t := range a.st.TD.Tasks {
			t.RemoteMs = 0
		}
		for _, c := range a.st.CD.Clients {
			c.RemoteMs = 0
		}
	}
	rm.URL, rm.Firm, rm.SyncUser, rm.SyncID, rm.PassEnc, rm.TokenEnc = base, o.Firm.Name, syncUser, syncID, pe, te
	rm.Enabled, rm.LastErr, rm.PrevUser, rm.PrevPass, rm.NoStaffEdit = true, "", "", "", false
	rm.StaffErr = map[string]string{}
	if rm.StaffMap[u.ID] <= 0 {
		taken := false
		for _, n := range rm.StaffMap {
			taken = taken || n == o.User.ID
		}
		if !taken {
			rm.StaffMap[u.ID] = o.User.ID // the admin who connects = the ClientDesk login used
		}
	}
	a.st.persist("clientdesk")
	a.st.persist("tasks")
	a.st.mu.Unlock()
	a.audit(r, u, "phone.app", "ClientDesk server", "connected to "+base+" as "+user+" (sync login "+syncUser+")")
	stats, err := a.cdRemoteSync()
	if err != nil {
		jsonOut(w, 200, map[string]any{"ok": true, "firm": o.Firm.Name, "warn": err.Error()})
		return
	}
	jsonOut(w, 200, map[string]any{"ok": true, "firm": o.Firm.Name, "stats": stats})
}

type cdMade struct{ Name, Username, Password, Error string }

func cdStaffRole(u *User) string {
	if u.Role == "admin" {
		return "manager"
	}
	return "staff"
}

func cdStaffSnap(u *User) string {
	return fmt.Sprintf("%s|%s|%v", strings.TrimSpace(u.Name), cdStaffRole(u), !u.Disabled)
}

// cdMakeLogin: a ClientDesk login for one Billing user (username = Billing email). When that
// username already exists on the server, the user is linked to it instead.
func (a *App) cdMakeLogin(id string) cdMade {
	a.st.mu.RLock()
	x := a.st.Users[id]
	var cur int64
	var staff []cdRemoteStaff
	if x != nil {
		cur = a.st.CD.Remote.StaffMap[id]
		staff = a.st.CD.Remote.Staff
	}
	a.st.mu.RUnlock()
	if x == nil || x.Role == "client" {
		return cdMade{Error: "not a staff user"}
	}
	if cur > 0 {
		return cdMade{Name: x.Name, Error: "already linked"}
	}
	uname := strings.ToLower(strings.TrimSpace(x.Email))
	if uname == "" {
		uname = strings.Trim(strings.ToLower(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(x.Name, ".")), ".")
	}
	uname = trunc(uname, 150)
	link := func(st cdRemoteStaff, pw string) {
		a.st.mu.Lock()
		rm := &a.st.CD.Remote
		rm.init()
		for uid, n := range rm.StaffMap {
			if n == st.ID && uid != id {
				rm.StaffMap[uid] = -1
			}
		}
		rm.StaffMap[id] = st.ID
		delete(rm.StaffErr, id)
		if pw != "" {
			pe, _ := sealText(pw)
			rm.Logins[id] = &cdRemoteLogin{Username: st.Username, PassEnc: pe, Created: now()}
			rm.Staff = append(rm.Staff, st)
			rm.StaffSnap[id] = cdStaffSnap(x)
		}
		for _, t := range a.st.TD.Tasks { // send their open tasks to the new login
			if t.AssignedTo == id && t.Status != "done" && !t.Deleted {
				t.RemoteMs = 0
			}
		}
		a.st.persist("clientdesk")
		a.st.persist("tasks")
		a.st.mu.Unlock()
	}
	for _, st := range staff { // same username already on the server: link it
		if strings.EqualFold(st.Username, uname) && st.ID > 0 {
			link(st, "")
			return cdMade{Name: x.Name, Username: st.Username, Error: "linked to the existing ClientDesk login"}
		}
	}
	pw := cdRandPass()
	role := cdStaffRole(x)
	var st cdRemoteStaff
	err := a.cdRemoteDo("POST", "staff", map[string]string{"username": uname, "password": pw, "name": trunc(x.Name, 150), "role": role}, &st)
	if err != nil {
		msg := err.Error()
		if strings.Contains(msg, "taken") {
			msg = "a ClientDesk login '" + uname + "' already exists – choose it in the list"
		}
		a.st.mu.Lock()
		a.st.CD.Remote.init()
		a.st.CD.Remote.StaffErr[id] = trunc(msg, 200)
		a.st.persist("clientdesk")
		a.st.mu.Unlock()
		return cdMade{Name: x.Name, Username: uname, Error: msg}
	}
	if st.ID == 0 {
		return cdMade{Name: x.Name, Username: uname, Error: "the server did not return the new login"}
	}
	st.Name, st.Role, st.Active = x.Name, role, true
	link(st, pw)
	a.audit(nil, x, "phone.app", x.Name, "ClientDesk login created: "+st.Username)
	return cdMade{Name: x.Name, Username: st.Username, Password: pw}
}

// cdStaffRound: every active Billing staff member gets a ClientDesk login (unless turned off),
// and name / role / disabled changes are sent to the server when it supports it.
func (a *App) cdStaffRound() string {
	a.st.mu.RLock()
	rm := a.st.CD.Remote
	var create, update []string
	for id, u := range a.st.Users {
		if u.Role == "client" {
			continue
		}
		n := rm.StaffMap[id]
		switch {
		case n == 0 && !u.Disabled && !rm.NoAutoStaff && rm.StaffErr[id] == "":
			create = append(create, id)
		case n > 0 && !rm.NoStaffEdit && rm.StaffSnap[id] != cdStaffSnap(u):
			update = append(update, id)
		}
	}
	a.st.mu.RUnlock()
	made, upd := 0, 0
	for _, id := range create {
		if m := a.cdMakeLogin(id); m.Error == "" || strings.HasPrefix(m.Error, "linked") {
			made++
		}
	}
	for _, id := range update {
		a.st.mu.RLock()
		u := a.st.Users[id]
		n := a.st.CD.Remote.StaffMap[id]
		owner := false
		for _, x := range a.st.CD.Remote.Staff {
			if x.ID == n && x.Role == "owner" {
				owner = true
			}
		}
		a.st.mu.RUnlock()
		if u == nil || n <= 0 {
			continue
		}
		a.st.mu.RLock()
		ours := a.st.CD.Remote.Logins[id] != nil
		a.st.mu.RUnlock()
		body := map[string]any{"name": trunc(u.Name, 150), "is_active": !u.Disabled}
		if !owner && (ours || u.Role == "admin") { // a login made elsewhere keeps its ClientDesk role (no demotion)
			body["role"] = cdStaffRole(u)
		} else {
			delete(body, "is_active") // the owner login is never switched off from Billing
		}
		var st cdRemoteStaff
		err := a.cdRemoteDo("PATCH", fmt.Sprintf("staff/%d", n), body, &st)
		var he *cdHTTPError
		a.st.mu.Lock()
		rm := &a.st.CD.Remote
		switch {
		case errors.As(err, &he) && (he.Code == 404 || he.Code == 405):
			rm.NoStaffEdit = true // old ClientDesk server: names / disabling are changed there
		case err != nil:
			rm.StaffErr[id] = "update: " + trunc(err.Error(), 180)
		default:
			rm.StaffSnap[id] = cdStaffSnap(u)
			delete(rm.StaffErr, id)
			for i := range rm.Staff {
				if rm.Staff[i].ID == n {
					rm.Staff[i].Name, rm.Staff[i].Active = u.Name, !u.Disabled
					if r, ok := body["role"].(string); ok {
						rm.Staff[i].Role = r
					}
				}
			}
			upd++
		}
		a.st.persist("clientdesk")
		a.st.mu.Unlock()
		if err != nil && rm.NoStaffEdit {
			break
		}
	}
	out := ""
	if made > 0 {
		out += fmt.Sprintf("; %d staff login(s) made", made)
	}
	if upd > 0 {
		out += fmt.Sprintf("; %d staff detail(s) updated", upd)
	}
	return out
}

// cdCreateStaff: logins for the ticked Billing users.
func (a *App) cdCreateStaff(w http.ResponseWriter, r *http.Request, u *User, ids []string) {
	out := []cdMade{}
	for _, id := range ids {
		a.st.mu.Lock()
		a.st.CD.Remote.init()
		delete(a.st.CD.Remote.StaffErr, id) // try again
		if a.st.CD.Remote.StaffMap[id] < 0 {
			a.st.CD.Remote.StaffMap[id] = 0
		}
		a.st.mu.Unlock()
		m := a.cdMakeLogin(id)
		if m.Name != "" {
			out = append(out, m)
		}
	}
	go a.cdRemoteSync()
	jsonOut(w, 200, map[string]any{"made": out})
}
