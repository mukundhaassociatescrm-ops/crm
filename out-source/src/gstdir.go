package main

// GSTIN directory (1.28.0) – one master of every GSTIN that is entered anywhere in Billing (clients, parties of
// every client, bill-to / ship-to on vouchers, transporters, lookups), with its public details from the GST
// database (legal / trade name, status, registration & cancellation dates, type, constitution, address,
// e-invoice status). Read once, used by every client: "Fetch from GST" answers from here when the record is fresh,
// and typing a GSTIN in any address form shows the directory record at once. GST Vault keeps a copy (vault link).
//
//   GET  /api/gstdir?q=&status=&page=     list (staff / admin)
//   GET  /api/gstdir/{g}                  one record (any login – public GST details only)
//   POST /api/gstdir/refresh {gstins,stale} read again from the GST database (staff / admin)
//   POST /api/gstdir/collect              scan all masters and vouchers for new GSTINs (staff / admin)
//   POST /api/gstdir/save {…}             a record pasted from the GST portal search (no API)
//   GET  /api/gstdir/export               Excel
//   GET  /api/vault/gstdir?since=         for GST Vault (vault key)
//   GET/POST /api/admin/gstdir            settings: auto-check on/off, refresh days, calls per day

import (
	"bytes"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type GDirEntry struct {
	GSTIN     string      `json:"gstin"`
	Profile   *GstProfile `json:"profile,omitempty"`
	Source    string      `json:"source,omitempty"` // gsp | portal (pasted) – where the details came from
	FirstSeen int64       `json:"firstSeen"`
	FetchedAt int64       `json:"fetchedAt,omitempty"`
	Changed   int64       `json:"changed"` // last change of this record (Vault sync)
	Err       string      `json:"err,omitempty"`
	Tries     int         `json:"tries,omitempty"`
	NextTry   int64       `json:"nextTry,omitempty"`
}

type gdirConf struct {
	Off   bool   `json:"off,omitempty"`   // automatic reading switched off
	Days  int    `json:"days,omitempty"`  // refresh a record older than this (default 30)
	Daily int    `json:"daily,omitempty"` // GST database reads a day by the automatic check (default 200)
	Today string `json:"today,omitempty"`
	Count int    `json:"count,omitempty"`
}

func (g gdirConf) days() int {
	if g.Days < 1 {
		return 30
	}
	return g.Days
}
func (g gdirConf) daily() int {
	if g.Daily < 1 {
		return 200
	}
	return g.Daily
}

func gdirValid(g string) bool {
	return len(g) == 15 && reGSTINAny.MatchString(g) && gstinCheckDigit(g[:14]) == g[14]
}

// gdirNote: remember a GSTIN (caller holds the write lock). True when it is new.
func (s *Store) gdirNote(g string) bool {
	g = strings.ToUpper(strings.TrimSpace(g))
	if !gdirValid(g) {
		return false
	}
	if s.GD == nil {
		s.GD = map[string]*GDirEntry{}
	}
	if _, ok := s.GD[g]; ok {
		return false
	}
	s.GD[g] = &GDirEntry{GSTIN: g, FirstSeen: now(), Changed: now()}
	return true
}

// gdirCollect: every GSTIN in clients, parties and vouchers (caller holds the write lock).
func (s *Store) gdirCollect() int {
	n := 0
	add := func(g string) {
		if s.gdirNote(g) {
			n++
		}
	}
	for _, c := range s.Clients {
		add(c.GSTIN)
	}
	for _, p := range s.Parties {
		add(p.GSTIN)
		if len(p.TransID) == 15 {
			add(p.TransID)
		}
	}
	for _, v := range s.Vouchers {
		add(v.BillTo.GSTIN)
		add(v.ShipTo.GSTIN)
		add(v.DispatchFrom.GSTIN)
	}
	if n > 0 {
		s.persist("gstdir")
	}
	return n
}

// gdirPut: store a profile read from the GST database (caller holds the write lock).
func (s *Store) gdirPut(g string, p *GstProfile, src string) {
	s.gdirNote(g)
	e := s.GD[g]
	if e == nil || p == nil {
		return
	}
	cp := *p
	cp.Preference, cp.PrefFY = "", "" // the filing preference is per FY – kept with the client, not here
	e.Profile, e.Source, e.FetchedAt, e.Changed, e.Err, e.Tries, e.NextTry = &cp, src, now(), now(), "", 0, 0
	s.persist("gstdir")
}

// gdirFresh: the directory record when it is new enough to use instead of reading the GST database again.
func (a *App) gdirFresh(g string) *GstProfile {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	e := a.st.GD[g]
	if e == nil || e.Profile == nil || e.Source != "gsp" {
		return nil
	}
	if time.Since(time.UnixMilli(e.FetchedAt)) > time.Duration(a.st.GSP.GDir.days())*24*time.Hour {
		return nil
	}
	cp := *e.Profile
	return &cp
}

// gdirFetch: read one GSTIN from the GST database and keep it.
func (a *App) gdirFetch(g string) (*GstProfile, error) {
	p, err := a.gspProfile(g, false) // gspProfile stores the result in the directory
	if err != nil {
		a.st.mu.Lock()
		a.st.gdirNote(g)
		if e := a.st.GD[g]; e != nil {
			e.Err, e.Tries = trunc(err.Error(), 200), e.Tries+1
			back := []int{1, 6, 24, 72, 168}[min(e.Tries-1, 4)]
			e.NextTry = time.Now().Add(time.Duration(back) * time.Hour).UnixMilli()
			e.Changed = now()
			a.st.persist("gstdir")
		}
		a.st.mu.Unlock()
	}
	return p, err
}

// gdirLoop: new GSTINs are read, old records refreshed – a few at a time, within the daily limit.
func (a *App) gdirLoop() {
	time.Sleep(90 * time.Second)
	for {
		a.gdirTick()
		time.Sleep(10 * time.Minute)
	}
}

var gdirBusy sync.Mutex

func (a *App) gdirTick() {
	if !gdirBusy.TryLock() { // one run at a time
		return
	}
	defer gdirBusy.Unlock()
	a.st.mu.Lock()
	a.st.gdirCollect()
	conf := a.st.GSP.GDir
	ready := a.st.publicReady()
	today := time.Now().In(istZone()).Format("2006-01-02")
	if conf.Today != today {
		a.st.GSP.GDir.Today, a.st.GSP.GDir.Count = today, 0
		conf = a.st.GSP.GDir
	}
	left := conf.daily() - conf.Count
	var due []string
	old := time.Now().Add(-time.Duration(conf.days()) * 24 * time.Hour).UnixMilli()
	nowMs := now()
	for g, e := range a.st.GD {
		if e.NextTry > nowMs {
			continue
		}
		if e.FetchedAt == 0 || (e.Source == "gsp" && e.FetchedAt < old) || e.Source == "portal" && e.FetchedAt < old {
			due = append(due, g)
		}
	}
	a.st.mu.Unlock()
	if conf.Off || !ready || left <= 0 || len(due) == 0 {
		return
	}
	sort.Slice(due, func(i, j int) bool { // never read first, then the oldest
		a.st.mu.RLock()
		ei, ej := a.st.GD[due[i]], a.st.GD[due[j]]
		a.st.mu.RUnlock()
		return ei.FetchedAt < ej.FetchedAt
	})
	n := min(min(len(due), 20), left)
	for _, g := range due[:n] {
		a.gdirFetch(g)
		a.st.mu.Lock()
		a.st.GSP.GDir.Count++
		a.st.persist("gsp")
		a.st.mu.Unlock()
		time.Sleep(1500 * time.Millisecond)
	}
}

/* ---------- API ---------- */

type gdirRow struct {
	GSTIN        string `json:"gstin"`
	Legal        string `json:"legal"`
	Trade        string `json:"trade"`
	Status       string `json:"status"`
	Type         string `json:"type"`
	Constitution string `json:"constitution"`
	RegDate      string `json:"regDate"`
	CancelDate   string `json:"cancelDate"`
	EInvoice     string `json:"eInvoice"`
	State        string `json:"state"`
	City         string `json:"city"`
	Pin          string `json:"pin"`
	Address      string `json:"address"`
	Source       string `json:"source"`
	FetchedAt    int64  `json:"fetchedAt"`
	Err          string `json:"err,omitempty"`
	UsedBy       int    `json:"usedBy,omitempty"` // clients whose books have this GSTIN (staff only)
	Own          bool   `json:"own,omitempty"`    // it is one of our clients
}

func (s *Store) gdirRow(e *GDirEntry, uses map[string]int, own map[string]bool) gdirRow {
	r := gdirRow{GSTIN: e.GSTIN, Source: e.Source, FetchedAt: e.FetchedAt, Err: e.Err, UsedBy: uses[e.GSTIN], Own: own[e.GSTIN]}
	if st := s.stateMap()[e.GSTIN[:2]]; st != nil {
		r.State = st.Name
	}
	if p := e.Profile; p != nil {
		r.Legal, r.Trade, r.Status, r.Type, r.Constitution, r.RegDate, r.CancelDate, r.EInvoice = p.Legal, p.Trade, p.Status, p.Type, p.Constitution, p.RegDate, p.CancelDate, p.EInvoice
		r.City, r.Pin = p.Addr.City, p.Addr.Pin
		r.Address = joinNonEmpty(", ", p.Addr.Addr1, p.Addr.Addr2, p.Addr.City, p.Addr.District, p.Addr.Pin)
	}
	return r
}

// gdirUses: for each GSTIN, how many clients have it in their parties (caller holds the read lock).
func (s *Store) gdirUses() (map[string]int, map[string]bool) {
	seen := map[string]map[string]bool{}
	own := map[string]bool{}
	for _, c := range s.Clients {
		if c.GSTIN != "" {
			own[strings.ToUpper(c.GSTIN)] = true
		}
	}
	for _, p := range s.Parties {
		g := strings.ToUpper(p.GSTIN)
		if g == "" {
			continue
		}
		if seen[g] == nil {
			seen[g] = map[string]bool{}
		}
		seen[g][p.ClientID] = true
	}
	out := map[string]int{}
	for g, m := range seen {
		out[g] = len(m)
	}
	return out, own
}

func (a *App) gdirFiltered(q, status string) []gdirRow {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	uses, own := a.st.gdirUses()
	q = strings.ToLower(strings.TrimSpace(q))
	var rows []gdirRow
	for _, e := range a.st.GD {
		r := a.st.gdirRow(e, uses, own)
		if q != "" && !strings.Contains(strings.ToLower(r.GSTIN+" "+r.Legal+" "+r.Trade+" "+r.City+" "+r.State), q) {
			continue
		}
		st := strings.ToLower(r.Status)
		switch status {
		case "active":
			if !strings.HasPrefix(st, "active") {
				continue
			}
		case "cancelled":
			if !strings.Contains(st, "cancel") && !strings.Contains(st, "suspend") && !strings.Contains(st, "inactive") {
				continue
			}
		case "pending":
			if r.FetchedAt != 0 {
				continue
			}
		case "error":
			if r.Err == "" {
				continue
			}
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if (rows[i].Legal == "") != (rows[j].Legal == "") {
			return rows[i].Legal != ""
		}
		return strings.ToLower(firstNonEmpty(rows[i].Legal, rows[i].GSTIN)) < strings.ToLower(firstNonEmpty(rows[j].Legal, rows[j].GSTIN))
	})
	return rows
}

// GET /api/gstdir
func (a *App) gdirList(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	rows := a.gdirFiltered(q.Get("q"), q.Get("status"))
	page, _ := strconv.Atoi(q.Get("page"))
	const per = 200
	total := len(rows)
	if page < 0 {
		page = 0
	}
	if page*per < len(rows) {
		rows = rows[page*per:]
	} else {
		rows = nil
	}
	if len(rows) > per {
		rows = rows[:per]
	}
	a.st.mu.RLock()
	all, read, bad, pend := len(a.st.GD), 0, 0, 0
	for _, e := range a.st.GD {
		if e.Profile != nil {
			read++
			st := strings.ToLower(e.Profile.Status)
			if strings.Contains(st, "cancel") || strings.Contains(st, "suspend") {
				bad++
			}
		} else {
			pend++
		}
	}
	conf := a.st.GSP.GDir
	ready := a.st.publicReady()
	a.st.mu.RUnlock()
	jsonOut(w, 200, map[string]any{"rows": rows, "total": total, "page": page, "per": per,
		"stats": map[string]int{"all": all, "read": read, "cancelled": bad, "pending": pend},
		"conf":  map[string]any{"off": conf.Off, "days": conf.days(), "daily": conf.daily(), "today": conf.Count}, "ready": ready})
}

// GET /api/gstdir/{g} – any login; only the public GST details.
func (a *App) gdirOne(w http.ResponseWriter, r *http.Request, u *User) {
	g := strings.ToUpper(strings.TrimSpace(r.PathValue("g")))
	if !gdirValid(g) {
		fail(w, 400, "Not a GSTIN")
		return
	}
	a.st.mu.RLock()
	e := a.st.GD[g]
	var row gdirRow
	var prof *GstProfile
	if e != nil {
		row = a.st.gdirRow(e, nil, nil)
		if e.Profile != nil {
			cp := *e.Profile
			prof = &cp
		}
	}
	a.st.mu.RUnlock()
	if e == nil || prof == nil {
		jsonOut(w, 200, map[string]any{"found": false})
		return
	}
	jsonOut(w, 200, map[string]any{"found": true, "row": row, "profile": prof})
}

// POST /api/gstdir/refresh {gstins:[], stale:true}
func (a *App) gdirRefresh(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		GSTINs []string
		Stale  bool
	}
	readBody(r, &in)
	a.st.mu.RLock()
	ready := a.st.publicReady()
	if in.Stale {
		old := time.Now().Add(-time.Duration(a.st.GSP.GDir.days()) * 24 * time.Hour).UnixMilli()
		for g, e := range a.st.GD {
			if e.FetchedAt < old {
				in.GSTINs = append(in.GSTINs, g)
			}
		}
	}
	a.st.mu.RUnlock()
	if !ready {
		fail(w, 400, "The GST API (GSP) keys are not set – Settings › GST filing.")
		return
	}
	if len(in.GSTINs) > 100 {
		in.GSTINs = in.GSTINs[:100]
	}
	ok, bad := 0, []string{}
	for _, g := range in.GSTINs {
		g = strings.ToUpper(strings.TrimSpace(g))
		if !gdirValid(g) {
			continue
		}
		if _, err := a.gdirFetch(g); err != nil {
			bad = append(bad, g+": "+err.Error())
		} else {
			ok++
		}
	}
	a.audit(r, u, "gstdir.refresh", "", strconv.Itoa(ok)+" read")
	jsonOut(w, 200, map[string]any{"ok": ok, "failed": bad, "more": len(in.GSTINs) == 100})
}

// POST /api/gstdir/collect
func (a *App) gdirCollectAPI(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.Lock()
	n := a.st.gdirCollect()
	a.st.mu.Unlock()
	go a.gdirTick()
	jsonOut(w, 200, map[string]any{"added": n})
}

// POST /api/gstdir/save – details pasted from the GST portal's search (when there is no GSP)
func (a *App) gdirSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		GSTIN, Legal, Trade, Status, Type, Constitution, RegDate string
		Addr                                                     Address
	}
	readBody(r, &in)
	g := strings.ToUpper(strings.TrimSpace(in.GSTIN))
	if !gdirValid(g) || (in.Legal == "" && in.Addr.Addr1 == "") {
		fail(w, 400, "GSTIN and the details are needed")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if e := a.st.GD[g]; e != nil && e.Source == "gsp" && e.FetchedAt > now()-7*86400000 {
		jsonOut(w, 200, map[string]any{"ok": true, "kept": "gsp"}) // a fresh GST database record wins
		return
	}
	in.Addr.StateCode = g[:2]
	p := &GstProfile{Legal: trunc(in.Legal, 200), Trade: trunc(in.Trade, 200), Status: trunc(in.Status, 40), Type: trunc(in.Type, 60),
		Constitution: trunc(in.Constitution, 80), RegDate: in.RegDate, Addr: in.Addr, SyncedAt: now(), SyncedBy: u.Name}
	a.st.gdirPut(g, p, "portal")
	jsonOut(w, 200, map[string]any{"ok": true})
}

// GET /api/gstdir/export
func (a *App) gdirExport(w http.ResponseWriter, r *http.Request, u *User) {
	rows := a.gdirFiltered(r.URL.Query().Get("q"), r.URL.Query().Get("status"))
	sh := Sheet{Name: "GSTIN directory", Title: "GSTIN directory – every GSTIN in Mukundha Billing",
		Sub:        []string{"Public details from the GST database · prepared " + time.Now().In(istZone()).Format("02-01-2006 15:04")},
		Header:     []string{"GSTIN", "Legal name", "Trade name", "Status", "Registered on", "Cancelled on", "Taxpayer type", "Constitution", "e-Invoice", "State", "City", "PIN", "Address", "Our client", "Clients using it", "Read from", "Read on"},
		FreezeCols: 2}
	for _, x := range rows {
		read := ""
		if x.FetchedAt > 0 {
			read = time.UnixMilli(x.FetchedAt).In(istZone()).Format("02-01-2006")
		}
		st := ""
		low := strings.ToLower(x.Status)
		if strings.Contains(low, "cancel") || strings.Contains(low, "suspend") {
			st = "err"
		}
		sh.Rows = append(sh.Rows, []any{x.GSTIN, x.Legal, x.Trade, x.Status, dmyOrEmpty(x.RegDate), dmyOrEmpty(x.CancelDate), x.Type, x.Constitution, x.EInvoice, x.State, x.City, x.Pin, x.Address,
			map[bool]string{true: "Yes", false: ""}[x.Own], x.UsedBy, map[string]string{"gsp": "GST database", "portal": "GST portal (pasted)"}[x.Source], read})
		sh.RowStyle = append(sh.RowStyle, st)
	}
	var buf bytes.Buffer
	writeXLSX(&buf, []Sheet{sh})
	sendFile(w, "GSTIN_directory.xlsx", buf.Bytes())
}

func dmyOrEmpty(iso string) string {
	if t, err := time.Parse("2006-01-02", iso); err == nil {
		return t.Format("02-01-2006")
	}
	return iso
}

// GET/POST /api/admin/gstdir
func (a *App) gdirAdmin(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method == "POST" {
		var in struct {
			Off         bool
			Days, Daily int
		}
		readBody(r, &in)
		a.st.mu.Lock()
		a.st.GSP.GDir.Off = in.Off
		a.st.GSP.GDir.Days = max(1, min(in.Days, 365))
		a.st.GSP.GDir.Daily = max(1, min(in.Daily, 5000))
		a.st.persist("gsp")
		a.st.mu.Unlock()
		a.audit(r, u, "gstdir.settings", "", "")
	}
	a.st.mu.RLock()
	c := a.st.GSP.GDir
	a.st.mu.RUnlock()
	jsonOut(w, 200, map[string]any{"off": c.Off, "days": c.days(), "daily": c.daily(), "today": c.Count})
}

// GET /api/vault/gstdir?since= – records changed since (GST Vault keeps its own copy)
func (a *App) vaultGDir(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	a.st.mu.RLock()
	uses, own := a.st.gdirUses()
	var rows []gdirRow
	var last int64
	for _, e := range a.st.GD {
		if e.Changed > since {
			rows = append(rows, a.st.gdirRow(e, uses, own))
		}
		last = max(last, e.Changed)
	}
	a.st.mu.RUnlock()
	jsonOut(w, 200, map[string]any{"rows": rows, "last": last, "count": len(rows)})
}
