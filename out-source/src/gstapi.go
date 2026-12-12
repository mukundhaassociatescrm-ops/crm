package main

// Saved GST API downloads (1.21.0): every report read from the GST portal through the GSP (GSTR-1, 2A, 2B, 3B,
// ledgers, filing status, notices) is kept against the client – the exact reply, compressed – so it can be
// viewed, downloaded (JSON / Excel) and used again at any time without the OTP session.
//
// Storage: an index (gstapi.json: client -> entries) and one data file per client and period
// (gstapi-<client>-<YYYY-MM | misc>.json), flat in the data folder so Google Drive keeps them like everything else.
// Up to 3 versions are kept for each path (newest first).

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type gaMeta struct {
	ID     string `json:"id"`     // hash of the path (+ version time)
	Key    string `json:"key"`    // hash of the path only
	Client string `json:"client"` // client ID
	Period string `json:"period"` // YYYY-MM | "" (not for one month)
	Kind   string `json:"kind"`   // GSTR-2B, GSTR-2A, GSTR-1, GSTR-3B, Credit ledger, Cash ledger, Ledger balance, Filing status, Notices, Other
	Label  string `json:"label"`  // e.g. "GSTR-2A · B2B", "Cash ledger 01-04-2026 to 03-11-2026"
	Path   string `json:"path"`
	At     int64  `json:"at"`
	By     string `json:"by,omitempty"`
	Size   int    `json:"size"`           // bytes of the JSON reply
	Mime   string `json:"mime,omitempty"` // "" = JSON reply; application/pdf for return PDFs (1.23.0)
	File   string `json:"file,omitempty"` // file name for PDFs
}

type gaEntry struct {
	gaMeta
	Data string `json:"data"` // gzip + base64 of the JSON reply
}

var gaMu sync.Mutex

var gaReplay sync.Map // client ID -> true while a saved download is used again

var gaBy sync.Map // client ID -> name of the user whose request is reading the portal (best effort)

func gaFileName(cid, period string) string {
	p := period
	if p == "" {
		p = "misc"
	}
	safe := regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(cid, "_")
	return "gstapi-" + safe + "-" + p + ".json"
}

func gaHash(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:8])
}

var reYM = regexp.MustCompile(`/(20\d\d)/(0[1-9]|1[0-2])(/|$|\?)`)

// gaDescribe: kind, label and period of a GSP path.
func gaDescribe(path string) (kind, label, period string) {
	u, _ := url.Parse(path)
	p, q := path, url.Values{}
	if u != nil {
		p, q = u.Path, u.Query()
	}
	if m := reYM.FindStringSubmatch(p + "/"); m != nil {
		period = m[1] + "-" + m[2]
	}
	seg := strings.Split(strings.Trim(p, "/"), "/")
	after := func(word string) string {
		for i, s := range seg {
			if s == word && i+1 < len(seg) {
				return seg[i+1]
			}
		}
		return ""
	}
	sec := func(form string) string {
		s := after(form)
		if s == "" || reYM.MatchString("/"+s+"/") || len(s) == 4 && s[:2] == "20" {
			return ""
		}
		return strings.ToUpper(s)
	}
	rng := func() string {
		f, t := q.Get("from"), q.Get("to")
		if f == "" && t == "" {
			return ""
		}
		ft, e1 := time.Parse("02/01/2006", f)
		tt, e2 := time.Parse("02/01/2006", t)
		if e1 == nil && e2 == nil && ft.Format("2006-01") == tt.Format("2006-01") && ft.Day() == 1 {
			period = ft.Format("2006-01")
		}
		return " " + strings.ReplaceAll(f, "/", "-") + " to " + strings.ReplaceAll(t, "/", "-")
	}
	switch {
	case strings.Contains(p, "/gstr-2b"):
		kind = "GSTR-2B"
		if n := q.Get("file_number"); n != "" {
			label = "GSTR-2B · part " + n
		}
	case strings.Contains(p, "/gstr-2a"):
		kind = "GSTR-2A"
		if s := sec("gstr-2a"); s != "" {
			label = "GSTR-2A · " + s
		} else {
			label = "GSTR-2A · all sections"
		}
	case strings.Contains(p, "/gstr-1"):
		kind = "GSTR-1"
		if s := sec("gstr-1"); s != "" {
			label = "GSTR-1 · " + s
		}
	case strings.Contains(p, "/gstr-3b"):
		kind = "GSTR-3B"
	case strings.Contains(p, "/ledgers/itc"):
		kind = "Credit ledger"
		label = "Credit ledger" + rng()
	case strings.Contains(p, "/ledgers/cash"):
		kind = "Cash ledger"
		label = "Cash ledger" + rng()
	case strings.Contains(p, "/ledgers/bal"):
		kind = "Ledger balance"
	case strings.Contains(p, "/ledgers/"):
		kind = "Liability ledger"
	case strings.HasSuffix(p, "/track"):
		kind = "Filing status"
	case strings.Contains(p, "/notices"):
		kind = "Notices"
		if len(seg) > 0 && seg[len(seg)-1] != "notices" {
			label = "Notice " + seg[len(seg)-1]
		}
	default:
		kind = "Other"
		label = strings.Join(seg[min(len(seg), 3):], " / ")
	}
	if label == "" {
		label = kind
	}
	return
}

// gaWanted: which GSP replies are reports worth keeping.
func gaWanted(method, path string) bool {
	return method == "GET" && strings.Contains(path, "/tax-payer/") && !strings.Contains(path, "/status?") && !strings.Contains(path, "reference_id=")
}

func gz64(b []byte) string {
	var buf bytes.Buffer
	w, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	w.Write(b)
	w.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func ungz64(s string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	r, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, 200<<20))
}

func (a *App) gaReadFile(cid, period string) map[string][]*gaEntry {
	m := map[string][]*gaEntry{}
	b, err := os.ReadFile(filepath.Join(a.st.dir, gaFileName(cid, period)))
	if err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// gaSave keeps one GSP reply (called from gspCall).
func (a *App) gaSave(cid, path string, d map[string]any) {
	b, err := json.Marshal(d)
	if err != nil || len(b) < 20 {
		return
	}
	kind, label, period := gaDescribe(path)
	by := ""
	if v, ok := gaBy.Load(cid); ok {
		by, _ = v.(string)
	}
	a.gaStore(gaMeta{Client: cid, Period: period, Kind: kind, Label: label, Path: path, By: by}, b, 3)
}

// gaSaveFile keeps a return PDF (made from the portal data, or the GST portal's own PDF uploaded) against the client.
func (a *App) gaSaveFile(cid, period, kind, label, key, file, by string, b []byte, keep int) {
	a.gaStore(gaMeta{Client: cid, Period: period, Kind: kind, Label: label, Path: key, By: by, Mime: "application/pdf", File: file}, b, keep)
}

// gaStore: one saved item (newest first, up to keep versions per path; the same bytes only refresh the date).
func (a *App) gaStore(m0 gaMeta, b []byte, keep int) {
	cid, path, period := m0.Client, m0.Path, m0.Period
	key := gaHash(path)
	at := now()
	m0.ID, m0.Key, m0.At, m0.Size = gaHash(path+fmt.Sprint(at)), key, at, len(b)
	e := &gaEntry{gaMeta: m0, Data: gz64(b)}
	gaMu.Lock()
	defer gaMu.Unlock()
	file := a.gaReadFile(cid, period)
	list := file[key]
	if len(list) > 0 { // same answer as the newest copy: only refresh its time
		if old, err := ungz64(list[0].Data); err == nil && bytes.Equal(old, b) {
			e.ID = list[0].ID
			list = list[1:]
		}
	}
	list = append([]*gaEntry{e}, list...)
	if len(list) > keep {
		list = list[:keep]
	}
	file[key] = list
	save(filepath.Join(a.st.dir, gaFileName(cid, period)), file)
	// index
	a.st.mu.Lock()
	if a.st.GA == nil {
		a.st.GA = map[string][]*gaMeta{}
	}
	idx := a.st.GA[cid][:0:0]
	kept := map[string]bool{}
	for _, x := range list {
		kept[x.ID] = true
	}
	for _, x := range a.st.GA[cid] {
		if x.Key != key || kept[x.ID] && x.ID != e.ID {
			idx = append(idx, x)
		}
	}
	m := e.gaMeta
	idx = append(idx, &m)
	a.st.GA[cid] = idx
	a.st.persist("gstapi")
	a.st.mu.Unlock()
}

// gaLookup: the saved reply for this exact path; else the newest for the same address without the query
// (a ledger read up to another date).
func (a *App) gaLookup(cid, path string) (map[string]any, *gaMeta, error) {
	_, _, period := gaDescribe(path)
	gaMu.Lock()
	file := a.gaReadFile(cid, period)
	gaMu.Unlock()
	var e *gaEntry
	if l := file[gaHash(path)]; len(l) > 0 {
		e = l[0]
	} else {
		base := strings.SplitN(path, "?", 2)[0]
		for _, l := range file {
			if len(l) > 0 && strings.SplitN(l[0].Path, "?", 2)[0] == base && (e == nil || l[0].At > e.At) {
				e = l[0]
			}
		}
	}
	if e == nil { // another section of the same return and month was saved: this one had no documents then
		if m := regexp.MustCompile(`/gstrs/(gstr-[0-9a-z]+)/`).FindStringSubmatch(path); m != nil && period != "" {
			for _, l := range file {
				if len(l) > 0 && strings.Contains(l[0].Path, "/gstrs/"+m[1]+"/") {
					return nil, nil, &gspError{Code: "NODATA", Msg: "No documents in this section (as saved)", HTTP: 200}
				}
			}
		}
	}
	if e == nil {
		_, label, _ := gaDescribe(path)
		return nil, nil, &gspError{Code: "NOTSAVED", Msg: label + " was not downloaded before – it is not in the saved GST downloads.", HTTP: 404}
	}
	b, err := ungz64(e.Data)
	if err != nil {
		return nil, nil, err
	}
	var d map[string]any
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, nil, err
	}
	m := e.gaMeta
	return d, &m, nil
}

func (a *App) gaGet(cid, id string) (*gaEntry, error) {
	a.st.mu.RLock()
	var meta *gaMeta
	for _, x := range a.st.GA[cid] {
		if x.ID == id {
			meta = x
		}
	}
	a.st.mu.RUnlock()
	if meta == nil {
		return nil, errors.New("This saved download is not there any more.")
	}
	gaMu.Lock()
	file := a.gaReadFile(cid, meta.Period)
	gaMu.Unlock()
	for _, e := range file[meta.Key] {
		if e.ID == id {
			return e, nil
		}
	}
	return nil, errors.New("The data of this saved download is missing.")
}

/* ---------------- endpoints ---------------- */

// GET /api/gstapi?client – the saved downloads of a client
func (a *App) gaList(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.RLock()
	list := append([]*gaMeta{}, a.st.GA[cid]...)
	a.st.mu.RUnlock()
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Period != list[j].Period {
			return list[i].Period > list[j].Period
		}
		if list[i].Kind != list[j].Kind {
			return list[i].Kind < list[j].Kind
		}
		if list[i].Label != list[j].Label {
			return list[i].Label < list[j].Label
		}
		return list[i].At > list[j].At
	})
	// newest version of each path first; older versions flagged
	seen := map[string]bool{}
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		old := seen[x.Key]
		seen[x.Key] = true
		out = append(out, map[string]any{"id": x.ID, "path": x.Path, "period": x.Period, "kind": x.Kind, "label": x.Label, "at": x.At, "by": x.By, "size": x.Size, "old": old, "pdf": x.Mime == "application/pdf",
			"reuse": x.Mime == "" && (gaReusable(x.Kind) && x.Period != "" || x.Kind == "Credit ledger" || x.Kind == "Cash ledger")})
	}
	jsonOut(w, 200, map[string]any{"items": out})
}

func gaReusable(kind string) bool {
	switch kind {
	case "GSTR-2B", "GSTR-2A", "GSTR-1", "GSTR-3B", "Credit ledger", "Cash ledger", "Ledger balance", "Notices":
		return true
	}
	return false
}

// GET /api/gstapi/get?client&id&fmt=json|xlsx
func (a *App) gaDownload(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid := q.Get("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	e, err := a.gaGet(cid, q.Get("id"))
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	b, err := ungz64(e.Data)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	code := cid
	if c != nil {
		code = firstNonEmpty(c.Code, c.Name)
	}
	a.st.mu.RUnlock()
	base := strings.NewReplacer("/", "-", " ", "_", "·", "", "__", "_").Replace(code + "_" + e.Label + optS(e.Period, "_"))
	if e.Mime == "application/pdf" {
		name := firstNonEmpty(e.File, base+".pdf")
		if q.Get("inline") == "1" {
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Disposition", `inline; filename="`+strings.ReplaceAll(name, `"`, "")+`"`)
			w.Write(b)
			return
		}
		sendFile(w, name, b)
		return
	}
	if q.Get("fmt") == "xlsx" {
		var v any
		json.Unmarshal(b, &v)
		sheets := gaSheets(v)
		about := Sheet{Name: "About", Header: []string{"Item", "Value"}, Widths: []float64{22, 70}, Rows: [][]any{
			{"Client", code}, {"Report", e.Label}, {"Period", fmtMonth(e.Period)}, {"Downloaded", time.UnixMilli(e.At).In(istZone()).Format("02-01-2006 15:04") + optS(e.By, " · ")},
			{"GSP address", e.Path}, {"Note", "Exactly as the GST portal answered – saved in Mukundha Billing › Saved GST downloads."}}}
		var buf bytes.Buffer
		writeXLSX(&buf, append([]Sheet{about}, xlTitled(sheets, code+" – "+e.Label, "Period "+fmtMonth(e.Period)+" · read from the GST portal "+time.UnixMilli(e.At).In(istZone()).Format("02-01-2006 15:04"))...))
		sendFile(w, base+".xlsx", buf.Bytes())
		return
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, b, "", "  ") == nil {
		b = pretty.Bytes()
	}
	sendFile(w, base+".json", b)
}

// POST /api/gstapi/reuse {client, id} – use a saved download again (no OTP session needed)
func (a *App) gaReuse(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, ID string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	if !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	e, err := a.gaGet(in.Client, in.ID)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[in.Client]
	a.st.mu.RUnlock()
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	mo := e.Period
	when := time.UnixMilli(e.At).In(istZone()).Format("02-01-2006 15:04")
	var msg string
	switch e.Kind {
	case "Credit ledger", "Cash ledger":
		b, err := ungz64(e.Data)
		if err != nil {
			fail(w, 500, err.Error())
			return
		}
		var d map[string]any
		json.Unmarshal(b, &d)
		x := inner(d)
		if dd, ok := x["data"].(map[string]any); ok {
			x = dd
		}
		var itc, cash []*ELRow
		if e.Kind == "Credit ledger" {
			ld, _ := x["itcLdgDtls"].(map[string]any)
			if ld == nil {
				ld = x
			}
			itc = itcRowsFromAPI(jarr(ld["tr"]))
		} else {
			if cd, ok := x["cashLdgDtls"].(map[string]any); ok {
				x = cd
			}
			cash = cashRowsFromAPI(jarr(x["tr"]))
		}
		n1, n2 := a.ledgersToEL(c.ID, itc, cash, u.Name)
		msg = fmt.Sprintf("%s (saved %s) put into GST e-ledgers – %d new row(s).", e.Label, when, n1+n2)
		if mo != "" {
			if L, err := a.gaRun(c.ID, u.Name, func() (any, error) { return a.readLedger(c, mo, u.Name) }); err == nil {
				a.saveLedger(c, mo, L.(*portalLedger))
				msg += " Month figures (GST portal figures) updated."
			}
		}
	default:
		if mo == "" || !validMonth(mo) {
			fail(w, 400, "This saved download can be viewed and downloaded; it is not for one month, so it cannot be used again automatically.")
			return
		}
		var res any
		res, err = a.gaRun(c.ID, u.Name, func() (any, error) {
			switch e.Kind {
			case "GSTR-2B":
				f, g, err := a.fetch2B(c, mo, u.Name)
				if err != nil {
					return nil, err
				}
				return fmt.Sprintf("GSTR-2B of %s used again – %d document(s), ITC ₹%s.", fmtMonth(mo), len(f.B2B), inrFmt(g.Tax.sum())), nil
			case "GSTR-2A":
				A, D, err := a.fetch2A(c, mo, u.Name)
				if err != nil {
					return nil, err
				}
				return strings.Replace(a2Msg(A, D), "GSTR-2A downloaded", "GSTR-2A of "+fmtMonth(mo)+" used again", 1), nil
			case "GSTR-1":
				s, err := a.g1SyncRun(c, mo, u.Name)
				if err != nil {
					return nil, err
				}
				return fmt.Sprintf("GSTR-1 of %s compared again: %d matched, %d differ, %d only in books, %d only on the portal.", fmtMonth(mo), s.Counts["matched"], s.Counts["value"], s.Counts["books"], s.Counts["portal"]), nil
			case "GSTR-3B":
				n := 0
				_, note, err := a.portalData(c, mo, "g3", u.Name, true, &n)
				if err != nil {
					return nil, err
				}
				return "GSTR-3B of " + fmtMonth(mo) + " loaded into GST reports" + optS(note, " – ") + ".", nil
			case "Ledger balance":
				L, err := a.readLedger(c, mo, u.Name)
				if err != nil {
					return nil, err
				}
				a.saveLedger(c, mo, L)
				return "Ledger figures of " + fmtMonth(mo) + " loaded into GST portal figures.", nil
			case "Notices":
				nr, err := a.fetchNotices(c, u.Name, false)
				if err != nil {
					return nil, err
				}
				return fmt.Sprintf("Notices loaded again – %d on the portal, %d new.", nr.Total, nr.Added), nil
			}
			return nil, errors.New("This saved download can be viewed and downloaded only.")
		})
		if err != nil {
			fail(w, 400, "Could not use it again: "+err.Error())
			return
		}
		msg = res.(string) + " (from the copy saved " + when + ")"
	}
	a.audit(r, u, "gstapi.reuse", c.Name, e.Label+optS(mo, " ")+" saved "+when)
	jsonOut(w, 200, map[string]any{"ok": true, "msg": msg})
}

// gaRun: run fn with every GSP read of this client answered from the saved downloads.
func (a *App) gaRun(cid, by string, fn func() (any, error)) (any, error) {
	if _, busy := gaReplay.LoadOrStore(cid, true); busy {
		return nil, errors.New("another saved download of this client is being used – try again in a moment")
	}
	defer gaReplay.Delete(cid)
	return fn()
}

// POST /api/gstapi/delete {client, id} (admin)
func (a *App) gaDelete(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, ID string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	e, err := a.gaGet(in.Client, in.ID)
	if err != nil {
		fail(w, 404, err.Error())
		return
	}
	gaMu.Lock()
	file := a.gaReadFile(in.Client, e.Period)
	var keep []*gaEntry
	for _, x := range file[e.Key] {
		if x.ID != e.ID {
			keep = append(keep, x)
		}
	}
	if len(keep) == 0 {
		delete(file, e.Key)
	} else {
		file[e.Key] = keep
	}
	save(filepath.Join(a.st.dir, gaFileName(in.Client, e.Period)), file)
	gaMu.Unlock()
	a.st.mu.Lock()
	var idx []*gaMeta
	for _, x := range a.st.GA[in.Client] {
		if x.ID != e.ID {
			idx = append(idx, x)
		}
	}
	a.st.GA[in.Client] = idx
	a.st.persist("gstapi")
	a.st.mu.Unlock()
	a.audit(r, u, "gstapi.delete", in.Client, e.Label+optS(e.Period, " "))
	jsonOut(w, 200, map[string]any{"ok": true})
}

/* ---------------- JSON → Excel (any GST portal reply) ---------------- */

// gaSheets: one sheet for each list of records in the reply; nested lists (invoices → items) become one row each,
// with the parent's fields repeated.
func gaSheets(v any) []Sheet {
	type found struct {
		name string
		list []any
	}
	var lists []found
	var scalars [][]any
	var walk func(prefix string, x any, depth int)
	walk = func(prefix string, x any, depth int) {
		switch t := x.(type) {
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if prefix != "" && prefix != "data" && prefix != "data.data" {
					p = prefix + "." + k
				} else if prefix != "" {
					p = k
				}
				switch c := t[k].(type) {
				case []any:
					if len(c) > 0 {
						if _, ok := c[0].(map[string]any); ok {
							lists = append(lists, found{p, c})
							continue
						}
					}
					scalars = append(scalars, []any{p, fmt.Sprint(c)})
				case map[string]any:
					if depth < 6 {
						walk(p, c, depth+1)
					}
				default:
					if k == "data" && prefix == "" {
						continue
					}
					scalars = append(scalars, []any{p, c})
				}
			}
		case []any:
			lists = append(lists, found{firstNonEmpty(prefix, "rows"), t})
		}
	}
	walk("", v, 0)
	var out []Sheet
	if len(scalars) > 0 {
		out = append(out, Sheet{Name: "Details", Header: []string{"Field", "Value"}, Widths: []float64{34, 50}, Rows: scalars})
	}
	used := map[string]int{}
	for _, f := range lists {
		var cols []string
		seen := map[string]bool{}
		var rows []map[string]any
		for _, it := range f.list {
			if m, ok := it.(map[string]any); ok {
				rows = append(rows, gaExpand(m, "")...)
			}
		}
		for _, r := range rows {
			ks := make([]string, 0, len(r))
			for k := range r {
				ks = append(ks, k)
			}
			sort.SliceStable(ks, func(i, j int) bool {
				return strings.Count(ks[i], ".") < strings.Count(ks[j], ".") || strings.Count(ks[i], ".") == strings.Count(ks[j], ".") && ks[i] < ks[j]
			})
			for _, k := range ks {
				if !seen[k] {
					seen[k] = true
					cols = append(cols, k)
				}
			}
		}
		sh := Sheet{Header: cols}
		for _, r := range rows {
			row := make([]any, len(cols))
			for i, k := range cols {
				row[i] = r[k]
			}
			sh.Rows = append(sh.Rows, row)
		}
		name := strings.ToUpper(strings.ReplaceAll(f.name, ".", " "))
		if len(name) > 28 {
			name = name[len(name)-28:]
		}
		used[name]++
		if used[name] > 1 {
			name = fmt.Sprintf("%s %d", name, used[name])
		}
		sh.Name = name
		for range cols {
			sh.Widths = append(sh.Widths, 14)
		}
		out = append(out, sh)
	}
	if len(out) == 0 {
		out = append(out, Sheet{Name: "Data", Header: []string{"Note"}, Rows: [][]any{{"No records in this reply."}}})
	}
	return out
}

// gaExpand flattens one record: nested objects as a.b columns, nested lists of records as extra rows.
func gaExpand(m map[string]any, prefix string) []map[string]any {
	base := map[string]any{}
	var subs [][]map[string]any
	for k, v := range m {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		switch t := v.(type) {
		case map[string]any:
			for _, r := range gaExpand(t, p) { // objects give one row
				for kk, vv := range r {
					base[kk] = vv
				}
				break
			}
		case []any:
			var child []map[string]any
			for _, it := range t {
				if mm, ok := it.(map[string]any); ok {
					child = append(child, gaExpand(mm, p)...)
				} else {
					base[p] = fmt.Sprint(t)
				}
			}
			if len(child) > 0 {
				subs = append(subs, child)
			}
		default:
			base[p] = v
		}
	}
	rows := []map[string]any{base}
	for _, child := range subs {
		var next []map[string]any
		for _, r := range rows {
			for _, c := range child {
				n := map[string]any{}
				for k, v := range r {
					n[k] = v
				}
				for k, v := range c {
					n[k] = v
				}
				next = append(next, n)
				if len(next) > 50000 {
					break
				}
			}
		}
		rows = next
	}
	return rows
}

/* ---------------- return PDFs kept with the saved downloads (1.23.0) ---------------- */

// POST /api/gstapi/makepdfs {client, from, to} – GSTR-1 and GSTR-3B PDFs for every month whose return data is saved
// (or can be read now), kept here permanently.
func (a *App) gaMakePDFs(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Client, From, To string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	if !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[in.Client]
	months := map[string]bool{}
	for _, x := range a.st.GA[in.Client] {
		if (x.Kind == "GSTR-1" || x.Kind == "GSTR-3B") && validMonth(x.Period) {
			months[x.Period] = true
		}
	}
	for k := range a.st.PD {
		if p := strings.Split(k, "|"); len(p) == 3 && p[0] == in.Client && (p[2] == "g1" || p[2] == "g3") {
			months[p[1]] = true
		}
	}
	a.st.mu.RUnlock()
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	if validMonth(in.From) && validMonth(in.To) {
		for _, m := range monthsBetween(in.From, in.To) {
			months[m] = true
		}
	}
	var list []string
	for m := range months {
		if (in.From == "" || m >= in.From) && (in.To == "" || m <= in.To) {
			list = append(list, m)
		}
	}
	sort.Strings(list)
	made, skipped := 0, []string{}
	deadline := time.Now().Add(4 * time.Minute)
	for _, m := range list {
		d := dueFor(c, m)
		for _, ret := range []string{"g1", "g3"} {
			if d.Freq == "C" || ret == "g3" && d.Freq == "Q" && d.QMonth < 3 {
				continue
			}
			if time.Now().After(deadline) {
				skipped = append(skipped, fmtMonth(m)+" (time limit – press again)")
				continue
			}
			if _, _, _, err := a.makeReturnPDF(c, m, ret, "filed", false, u.Name); err != nil {
				if ret == "g1" && d.Freq == "Q" && d.QMonth < 3 {
					continue // IFF is optional
				}
				skipped = append(skipped, fmtMonth(m)+" "+map[string]string{"g1": "GSTR-1", "g3": "GSTR-3B"}[ret])
				continue
			}
			made++
		}
	}
	a.audit(r, u, "gstapi.pdfs", c.Name, fmt.Sprintf("%d return PDF(s) kept", made))
	msg := fmt.Sprintf("%d return PDF(s) made from the saved GST portal data and kept here.", made)
	if len(skipped) > 0 {
		msg += " Not available (not read from the portal yet – sign in with OTP and read them): " + strings.Join(skipped, ", ") + "."
	}
	jsonOut(w, 200, map[string]any{"ok": true, "made": made, "msg": msg})
}

// POST /api/gstapi/upload (multipart: client, month, ret g1|g3|other, file) – the GST portal's own PDF, kept permanently
func (a *App) gaUpload(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 25<<20)
	if err := r.ParseMultipartForm(25 << 20); err != nil {
		fail(w, 400, "The file is too big (25 MB at most).")
		return
	}
	cid, mo, ret := r.FormValue("client"), r.FormValue("month"), r.FormValue("ret")
	if !u.canClient(cid) || !validMonth(mo) {
		fail(w, 400, "Choose the client and the month.")
		return
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Choose the PDF.")
		return
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	if len(b) < 5 || string(b[:5]) != "%PDF-" {
		fail(w, 400, fh.Filename+" is not a PDF.")
		return
	}
	a.st.mu.RLock()
	c := a.st.Clients[cid]
	a.st.mu.RUnlock()
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	name := map[string]string{"g1": "GSTR-1", "g3": "GSTR-3B", "g9": "GSTR-9", "other": "Return"}[ret]
	if name == "" {
		name = "Return"
	}
	file := filepath.Base(strings.ReplaceAll(fh.Filename, "\\", "/"))
	a.gaSaveFile(cid, mo, "Portal PDF", name+" – GST portal PDF ("+file+")", "upload:"+mo+":"+ret+":"+gaHash(string(b)), file, u.Name, b, 1)
	a.audit(r, u, "gstapi.upload", c.Name, mo+" "+name+" portal PDF "+file)
	jsonOut(w, 200, map[string]any{"ok": true, "msg": name + " PDF of " + fmtMonth(mo) + " kept for " + c.Name + "."})
}
