package main

// Taxpayer profile from the GST database through the GSP (no OTP needed):
//
//	POST /gst/compliance/public/gstin/search            {gstin}  -> lgnm, tradeNam, sts, rgdt, ctb, dty, cxdt, einvoiceStatus,
//	                                                                nba[], ctj, stj, lstupdt, pradr{addr}, adadr[]{addr}
//	POST /gst/compliance/public/gstrs/preference?financial_year=FY 2026-27 {gstin} -> response[]{quarter, preference M|Q}
//
// Used for: "Fetch from GST" in every address form (clients, parties), "+ New client from GSTIN"
// and "Sync profiles from GST" in the client list (status, registration, filing frequency).

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

type GstProfile struct {
	Legal        string    `json:"legal"`
	Trade        string    `json:"trade"`
	Status       string    `json:"status"` // Active | Cancelled | Suspended …
	RegDate      string    `json:"regDate"`
	CancelDate   string    `json:"cancelDate,omitempty"`
	Constitution string    `json:"constitution"`
	Type         string    `json:"type"` // Regular | Composition | …
	EInvoice     string    `json:"eInvoice,omitempty"`
	Nature       []string  `json:"nature,omitempty"`
	CentreJur    string    `json:"centreJur,omitempty"`
	StateJur     string    `json:"stateJur,omitempty"`
	LastUpdated  string    `json:"lastUpdated,omitempty"`
	Preference   string    `json:"preference,omitempty"` // Monthly | Quarterly (QRMP)
	PrefFY       string    `json:"prefFy,omitempty"`
	Addr         Address   `json:"addr"`
	Places       []Address `json:"places,omitempty"`
	SyncedAt     int64     `json:"syncedAt"`
	SyncedBy     string    `json:"syncedBy,omitempty"`
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(strings.Trim(strings.TrimSpace(p), ","))
		if p != "" && !seen[strings.ToLower(p)] {
			out = append(out, p)
			seen[strings.ToLower(p)] = true
		}
	}
	return strings.Join(out, sep)
}

func gspAddr(x map[string]any, gstin string) Address {
	a, _ := x["addr"].(map[string]any)
	if a == nil {
		return Address{}
	}
	ad := Address{
		Addr1:    trunc(joinNonEmpty(", ", jstr(a, "bno"), jstr(a, "flno"), jstr(a, "bnm")), 100),
		Addr2:    trunc(joinNonEmpty(", ", jstr(a, "st"), firstNonEmpty(jstr(a, "locality"), ""), jstr(a, "landMark")), 100),
		City:     firstNonEmpty(jstr(a, "loc"), jstr(a, "city"), jstr(a, "dst")),
		District: jstr(a, "dst"),
		Pin:      jstr(a, "pncd"),
	}
	if len(gstin) >= 2 {
		ad.StateCode = gstin[:2]
	}
	return ad
}

// profileFromGST: the GSTN taxpayer record (same fields from Sandbox and WhiteBooks).
func profileFromGST(x map[string]any, gstin string) *GstProfile {
	p := &GstProfile{Legal: jstr(x, "lgnm"), Trade: jstr(x, "tradeNam"), Status: jstr(x, "sts"), RegDate: ddmmyyyyToISO(jstr(x, "rgdt")),
		CancelDate: ddmmyyyyToISO(firstNonEmpty(jstr(x, "cxdt"), jstr(x, "canclDt"))), Constitution: jstr(x, "ctb"), Type: jstr(x, "dty"),
		EInvoice: jstr(x, "einvoiceStatus"), CentreJur: jstr(x, "ctj"), StateJur: jstr(x, "stj"), LastUpdated: ddmmyyyyToISO(jstr(x, "lstupdt")), SyncedAt: now()}
	if arr, ok := x["nba"].([]any); ok {
		for _, v := range arr {
			p.Nature = append(p.Nature, fmt.Sprint(v))
		}
	}
	if pr, ok := x["pradr"].(map[string]any); ok {
		p.Addr = gspAddr(pr, gstin)
	}
	for _, ad := range jarr(x["adadr"]) {
		if aa := gspAddr(ad, gstin); aa.Addr1 != "" || aa.City != "" {
			p.Places = append(p.Places, aa)
		}
	}
	return p
}

// prefNow: the filing preference for the current quarter (Apr–Jun = Q1) from response[]{quarter, preference}.
func prefNow(list []map[string]any) string {
	q := fmt.Sprintf("Q%d", (int(time.Now().Month())+8)%12/3+1)
	out := ""
	for _, r := range list {
		if jstr(r, "quarter") == q || out == "" {
			out = map[string]string{"M": "Monthly", "Q": "Quarterly (QRMP)"}[strings.ToUpper(jstr(r, "preference"))]
		}
	}
	return out
}

// gspProfile reads a GSTIN from the GST database (and the filing preference when asked).
// WhiteBooks is used when its keys are saved, otherwise Sandbox.
func (a *App) gspProfile(gstin string, withPref bool) (*GstProfile, error) {
	gstin = strings.ToUpper(strings.TrimSpace(gstin))
	if len(gstin) != 15 {
		return nil, fmt.Errorf("GSTIN must be 15 characters")
	}
	if rt := a.route("verify"); rt != "" && rt != "sandbox" { // 1.38.0: the provider chosen for GSTIN look-up
		var p *GstProfile
		var err error
		switch rt {
		case "whitebooks":
			p, err = a.wbProfileW("wb", gstin, withPref)
		case "perione":
			p, err = a.wbProfileW("po", gstin, withPref)
		case "gstzen":
			p, err = a.znProfile(gstin)
		case "taxpro":
			var cr tpCred
			if cr, err = a.tpCreds(); err == nil {
				var m map[string]any
				if m, err = tpPublic(cr, "search", firstNonEmpty(cr.gstin, gstin), gstin, ""); err == nil {
					if x := inner(m); len(x) > 0 && (jstr(x, "lgnm") != "" || jstr(x, "gstin") != "") {
						m = x
					}
					p = profileFromGST(m, gstin)
				}
			}
		}
		if err == nil && p != nil {
			a.st.mu.Lock()
			a.st.gdirPut(gstin, p, "gsp")
			a.st.mu.Unlock()
		}
		return p, err
	}
	if a.wbOn() && a.route("verify") == "" {
		p, err := a.wbProfile(gstin, withPref)
		if err == nil && p != nil {
			a.st.mu.Lock()
			a.st.gdirPut(gstin, p, "gsp")
			a.st.mu.Unlock()
		}
		return p, err
	}
	pt, err := a.gspPlatform(false)
	if err != nil {
		return nil, err
	}
	d, err := a.gspRaw("POST", "/gst/compliance/public/gstin/search", pt, nil, map[string]string{"gstin": gstin})
	if err != nil {
		return nil, err
	}
	x := inner(d)
	if len(x) == 0 {
		return nil, fmt.Errorf("No record found for %s in the GST database", gstin)
	}
	p := profileFromGST(x, gstin)
	a.st.mu.Lock()
	a.st.gdirPut(gstin, p, "gsp") // 1.28.0: every read goes into the GSTIN directory
	a.st.mu.Unlock()
	if withPref {
		fy := trackFY(time.Now().Format("2006-01"))
		if dp, err := a.gspRaw("POST", "/gst/compliance/public/gstrs/preference?financial_year="+url.QueryEscape(fy), pt, nil, map[string]string{"gstin": gstin}); err == nil {
			p.Preference, p.PrefFY = prefNow(jarr(inner(dp)["response"])), fy
		}
	}
	return p, nil
}

// GET /api/gsp/gstin?gstin= – details for the "Fetch from GST" button and the new-client form
func (a *App) gspGSTIN(w http.ResponseWriter, r *http.Request, u *User) {
	g := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("gstin")))
	a.st.mu.RLock()
	chk := checkGSTIN(g, a.st.stateMap())
	a.st.mu.RUnlock()
	if !chk.Valid {
		fail(w, 400, "GSTIN: "+strings.Join(chk.Errors, "; "))
		return
	}
	if r.URL.Query().Get("pref") != "1" && r.URL.Query().Get("refresh") != "1" {
		if p := a.gdirFresh(g); p != nil { // read before for any client – no new GST database call
			jsonOut(w, 200, map[string]any{"legal": p.Legal, "trade": p.Trade, "status": p.Status, "regDate": p.RegDate, "cancelDate": p.CancelDate,
				"constitution": p.Constitution, "type": p.Type, "eInvoice": p.EInvoice, "nature": p.Nature, "addr": p.Addr, "places": p.Places,
				"syncedAt": p.SyncedAt, "fromDirectory": true})
			return
		}
	}
	p, err := a.gspProfile(g, r.URL.Query().Get("pref") == "1")
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	jsonOut(w, 200, p)
}

type profDiff struct {
	Field, Label, Book, GST string
}

// clientDiffs: where the client master differs from the GST record.
func clientDiffs(c *Client, p *GstProfile) []profDiff {
	var d []profDiff
	add := func(f, l, b, g string) {
		if g != "" && !strings.EqualFold(strings.Join(strings.Fields(b), " "), strings.Join(strings.Fields(g), " ")) {
			d = append(d, profDiff{f, l, b, g})
		}
	}
	add("legalName", "Legal name", c.LegalName, p.Legal)
	add("name", "Trade name", c.Name, p.Trade)
	ga := joinNonEmpty(", ", p.Addr.Addr1, p.Addr.Addr2, p.Addr.City, p.Addr.Pin)
	ba := joinNonEmpty(", ", c.Addr.Addr1, c.Addr.Addr2, c.Addr.City, c.Addr.Pin)
	add("addr", "Address", ba, ga)
	comp := strings.Contains(strings.ToLower(p.Type), "composition")
	if comp != c.Composition && p.Type != "" {
		d = append(d, profDiff{"composition", "Composition", map[bool]string{true: "Yes", false: "No"}[c.Composition], p.Type})
	}
	if strings.EqualFold(p.EInvoice, "Yes") && !c.EInvoice {
		d = append(d, profDiff{"eInvoice", "e-Invoice", "No", "Yes (as per GST database)"})
	}
	return d
}

// applyProfile copies the chosen fields (caller holds the lock).
func applyProfile(c *Client, p *GstProfile, fields []string) {
	for _, f := range fields {
		switch f {
		case "legalName":
			if p.Legal != "" {
				c.LegalName = p.Legal
			}
		case "name":
			if p.Trade != "" {
				c.Name = p.Trade
			}
		case "addr":
			if p.Addr.Addr1 != "" || p.Addr.City != "" {
				c.Addr.Addr1, c.Addr.Addr2, c.Addr.City, c.Addr.Pin = p.Addr.Addr1, p.Addr.Addr2, p.Addr.City, p.Addr.Pin
				if p.Addr.District != "" {
					c.Addr.District = p.Addr.District
				}
				c.Addr.StateCode = p.Addr.StateCode
			}
		case "composition":
			c.Composition = strings.Contains(strings.ToLower(p.Type), "composition")
		case "eInvoice":
			c.EInvoice = strings.EqualFold(p.EInvoice, "Yes")
		}
	}
}

// POST /api/admin/clients/gspsync {ids:[…] (empty = all with GSTIN)} – profile of each client from the GST database.
// Empty fields of the client (legal name, address) are filled; other differences are returned for the admin to apply.
func (a *App) clientsGspSync(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ IDs []string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	want := map[string]bool{}
	for _, id := range in.IDs {
		want[id] = true
	}
	var list []*Client
	a.st.mu.RLock()
	for _, c := range a.st.Clients {
		if len(c.GSTIN) == 15 && (len(want) == 0 || want[c.ID]) {
			list = append(list, c)
		}
	}
	a.st.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	type res struct {
		ID, Name, GSTIN, Error string
		Status, Preference     string
		Filled                 []string
		Diffs                  []profDiff
	}
	var out []res
	deadline := time.Now().Add(4 * time.Minute)
	for _, c := range list {
		rr := res{ID: c.ID, Name: c.Name, GSTIN: c.GSTIN}
		if time.Now().After(deadline) {
			rr.Error = "not done (time limit) – press again"
			out = append(out, rr)
			continue
		}
		p, err := a.gspProfile(c.GSTIN, true)
		if err != nil {
			rr.Error = err.Error()
			out = append(out, rr)
			continue
		}
		p.SyncedBy = u.Name
		a.st.mu.Lock()
		cc := a.st.Clients[c.ID]
		if cc != nil {
			if cc.LegalName == "" && p.Legal != "" {
				cc.LegalName = p.Legal
				rr.Filled = append(rr.Filled, "legal name")
			}
			if cc.Addr.Addr1 == "" && cc.Addr.City == "" && (p.Addr.Addr1 != "" || p.Addr.City != "") {
				applyProfile(cc, p, []string{"addr"})
				rr.Filled = append(rr.Filled, "address")
			}
			cc.Profile = p
			rr.Diffs = clientDiffs(cc, p)
			rr.Status, rr.Preference = p.Status, p.Preference
		}
		a.st.mu.Unlock()
		out = append(out, rr)
	}
	a.st.mu.Lock()
	a.st.persist("clients")
	a.st.mu.Unlock()
	a.audit(r, u, "client.gspsync", "Clients", fmt.Sprintf("%d client profile(s) read from the GST database", len(out)))
	jsonOut(w, 200, map[string]any{"results": out})
}

// POST /api/admin/clients/gspapply {id, fields:[legalName|name|addr|composition|eInvoice]}
func (a *App) clientsGspApply(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		ID     string
		Fields []string
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	c := a.st.Clients[in.ID]
	if c == nil || c.Profile == nil {
		fail(w, 404, "Sync the profile first.")
		return
	}
	applyProfile(c, c.Profile, in.Fields)
	a.st.persist("clients")
	a.audit(r, u, "client.gspapply", c.Name, "from GST database: "+strings.Join(in.Fields, ", "))
	jsonOut(w, 200, map[string]any{"ok": true, "diffs": clientDiffs(c, c.Profile)})
}
