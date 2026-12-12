package main

// GST › Notices & orders (1.9.0): notices, orders and intimations issued on the GST portal,
// read through the GSP (Sandbox):
//
//	GET /gst/compliance/tax-payer/notices[?date=DD/MM/YYYY]   -> {notices:[{refId, arn, moduleCd, alertCd, dateOfIssue, dateOfRespond}]}
//	GET /gst/compliance/tax-payer/notices/{refId}             -> {arn, dateOfIssue, noticeType, dueDateOfReply, taxPeriod{…}, maindocs[], suppdocs[]}
//
// Both need the client's taxpayer session (OTP). What is read is kept (Store.NT, "notices") so the list
// works without a session; the office adds its own status (new → open → replied → closed), remarks and a task.

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

type NoticeDoc struct {
	Name string `json:"name"`
	CT   string `json:"ct,omitempty"`
	Ty   string `json:"ty,omitempty"`
	ID   string `json:"id,omitempty"`
	Hash string `json:"hash,omitempty"`
	Supp bool   `json:"supp,omitempty"`
	// 1.36.1: a PDF captured from the portal by Desk Capture and kept in Saved GST downloads (gstapi path)
	Saved  string `json:"saved,omitempty"`
	Period string `json:"period,omitempty"`
}

type GstNotice struct {
	ID         string      `json:"id"` // client|refId
	ClientID   string      `json:"clientId"`
	RefID      string      `json:"refId"`
	ARN        string      `json:"arn,omitempty"`
	Module     string      `json:"module,omitempty"`
	AlertCd    string      `json:"alertCd,omitempty"`
	NoticeType string      `json:"noticeType,omitempty"`
	Kind       string      `json:"kind"`  // Notice | Order | Intimation | Reminder
	Title      string      `json:"title"` // readable form name
	Issued     string      `json:"issued,omitempty"`
	Due        string      `json:"due,omitempty"`
	Responded  string      `json:"responded,omitempty"`
	Period     string      `json:"period,omitempty"`
	Docs       []NoticeDoc `json:"docs,omitempty"`
	Status     string      `json:"status"` // new | open | replied | closed
	Remarks    string      `json:"remarks,omitempty"`
	TaskID     string      `json:"taskId,omitempty"`
	First      int64       `json:"first"`
	Fetched    int64       `json:"fetched"`
	DetailAt   int64       `json:"detailAt,omitempty"`
	UpdatedBy  string      `json:"updatedBy,omitempty"`
	Updated    int64       `json:"updated,omitempty"`
}

type noticeData struct {
	Notices map[string]*GstNotice `json:"notices"`
	Synced  map[string]int64      `json:"synced"` // client -> last read from the portal
	SyncBy  map[string]string     `json:"syncBy"`
}

func (s *Store) noticeLoad() {
	if s.NT.Notices == nil {
		s.NT.Notices = map[string]*GstNotice{}
	}
	if s.NT.Synced == nil {
		s.NT.Synced = map[string]int64{}
	}
	if s.NT.SyncBy == nil {
		s.NT.SyncBy = map[string]string{}
	}
}

// GST forms seen in notices / orders, most specific first. Kind: N notice, O order, I intimation, R reply/other.
var noticeForms = []struct{ code, label, kind string }{
	{"DRC01A", "DRC-01A · Intimation of tax ascertained (before SCN)", "I"},
	{"DRC01B", "DRC-01B · GSTR-1 vs GSTR-3B liability difference", "I"},
	{"DRC01C", "DRC-01C · ITC claimed more than GSTR-2B", "I"},
	{"DRC01D", "DRC-01D · Recovery of tax shown in returns", "I"},
	{"DRC01", "DRC-01 · Show cause notice (summary)", "N"},
	{"DRC07A", "DRC-07A · Demand under earlier law", "O"},
	{"DRC07", "DRC-07 · Summary of demand order", "O"},
	{"DRC08", "DRC-08 · Rectification of order", "O"},
	{"DRC09", "DRC-09 · Recovery through other authority", "O"},
	{"DRC10", "DRC-10 · Auction notice", "N"},
	{"DRC13", "DRC-13 · Recovery from third person", "N"},
	{"DRC16", "DRC-16 · Attachment of property", "O"},
	{"DRC22", "DRC-22 · Provisional attachment", "O"},
	{"ASMT10", "ASMT-10 · Scrutiny of returns – discrepancies", "N"},
	{"ASMT12", "ASMT-12 · Scrutiny closed – order", "O"},
	{"ASMT13", "ASMT-13 · Best judgement assessment order", "O"},
	{"ASMT14", "ASMT-14 · SCN for assessment (unregistered)", "N"},
	{"ASMT15", "ASMT-15 · Assessment order (unregistered)", "O"},
	{"ASMT16", "ASMT-16 · Summary assessment order", "O"},
	{"ASMT02", "ASMT-02 · Provisional assessment – clarification", "N"},
	{"ASMT04", "ASMT-04 · Provisional assessment order", "O"},
	{"ASMT06", "ASMT-06 · Final assessment – clarification", "N"},
	{"ASMT07", "ASMT-07 · Final assessment order", "O"},
	{"ADT01", "ADT-01 · Audit by tax authorities – notice", "N"},
	{"ADT02", "ADT-02 · Audit report", "O"},
	{"ADT03", "ADT-03 · Special audit", "N"},
	{"GSTR3A", "GSTR-3A · Notice to return defaulter", "N"},
	{"REG03", "REG-03 · Clarification on registration application", "N"},
	{"REG05", "REG-05 · Rejection of registration", "O"},
	{"REG17", "REG-17 · SCN for cancellation of registration", "N"},
	{"REG18", "REG-18 · Reply to cancellation SCN", "R"},
	{"REG19", "REG-19 · Order of cancellation", "O"},
	{"REG20", "REG-20 · Cancellation proceedings dropped", "O"},
	{"REG22", "REG-22 · Revocation of cancellation – order", "O"},
	{"REG23", "REG-23 · SCN for rejecting revocation", "N"},
	{"REG24", "REG-24 · Reply to revocation SCN", "R"},
	{"REG27", "REG-27 · SCN – migrated registration", "N"},
	{"REG31", "REG-31 · Intimation for suspension", "I"},
	{"RFD03", "RFD-03 · Refund deficiency memo", "N"},
	{"RFD04", "RFD-04 · Provisional refund order", "O"},
	{"RFD06", "RFD-06 · Refund sanction / rejection order", "O"},
	{"RFD07", "RFD-07 · Refund adjustment / withholding", "O"},
	{"RFD08", "RFD-08 · SCN for rejection of refund", "N"},
	{"MOV07", "MOV-07 · Notice – goods / conveyance detained", "N"},
	{"MOV09", "MOV-09 · Order of penalty (goods in transit)", "O"},
	{"MOV10", "MOV-10 · Notice for confiscation", "N"},
	{"MOV11", "MOV-11 · Order of confiscation", "O"},
	{"APL01", "APL-01 · Appeal to Appellate Authority", "R"},
	{"APL02", "APL-02 · Acknowledgement of appeal", "I"},
	{"APL04", "APL-04 · Appellate order", "O"},
	{"PMT03", "PMT-03 · Re-credit of rejected refund", "O"},
	{"PMT07", "PMT-07 · Payment not reflected", "I"},
	{"CMP05", "CMP-05 · SCN – composition eligibility", "N"},
	{"CMP07", "CMP-07 · Composition – order", "O"},
	{"ITC03", "ITC-03 · ITC reversal on opting composition", "I"},
	{"INS01", "INS-01 · Authorisation for inspection / search", "N"},
	{"INS02", "INS-02 · Seizure order", "O"},
	{"INS04", "INS-04 · Bond for release of seized goods", "R"},
	{"GSTR10", "GSTR-10 · Final return reminder", "R"},
	{"ENFS", "Enforcement notice", "N"},
}

var reNonAlnum = regexp.MustCompile(`[^A-Z0-9]`)

// noticeName: a readable title and kind from the codes the portal sends.
func noticeName(codes ...string) (title, kind string) {
	all := ""
	for _, c := range codes {
		all += " " + reNonAlnum.ReplaceAllString(strings.ToUpper(c), "")
	}
	for _, f := range noticeForms {
		if strings.Contains(all, f.code) {
			title, kind = f.label, f.kind
			break
		}
	}
	switch {
	case kind != "":
	case strings.Contains(all, "ORD"):
		kind = "O"
	case strings.Contains(all, "SCN") || strings.Contains(all, "NOT"):
		kind = "N"
	case strings.Contains(all, "INT"):
		kind = "I"
	case strings.Contains(all, "REM"):
		kind = "R"
	default:
		kind = "N"
	}
	kn := map[string]string{"N": "Notice", "O": "Order", "I": "Intimation", "R": "Reminder / other"}[kind]
	if title == "" {
		t := ""
		for _, c := range codes {
			if c = strings.TrimSpace(c); c != "" {
				t = c
				break
			}
		}
		title = kn + optS(t, " · ")
		if strings.Contains(all, "SCN") {
			title = "Show cause notice" + optS(t, " · ")
		}
	}
	return title, kn
}

var monNum = map[string]string{"JAN": "01", "FEB": "02", "MAR": "03", "APR": "04", "MAY": "05", "JUN": "06", "JUL": "07", "AUG": "08", "SEP": "09", "OCT": "10", "NOV": "11", "DEC": "12"}

func noticePeriod(tp map[string]any) string {
	if tp == nil {
		return ""
	}
	fm, tm, fy, ty := strings.ToUpper(str(tp["fromMonth"])), strings.ToUpper(str(tp["toMonth"])), str(tp["fromYear"]), str(tp["toYear"])
	if fm == "" && fy == "" {
		return ""
	}
	cap3 := func(m string) string {
		if len(m) >= 3 {
			return m[:1] + strings.ToLower(m[1:3])
		}
		return m
	}
	a, b := strings.TrimSpace(cap3(fm)+" "+fy), strings.TrimSpace(cap3(tm)+" "+ty)
	if b == "" || a == b {
		return a
	}
	return a + " – " + b
}

func noticeDocs(v any, supp bool) []NoticeDoc {
	arr, _ := v.([]any)
	var out []NoticeDoc
	for _, x := range arr {
		m, _ := x.(map[string]any)
		if m == nil {
			continue
		}
		d, _ := m["dcupdtls"].(map[string]any)
		if d == nil {
			d = m
		}
		nd := NoticeDoc{Name: str(d["docName"]), CT: str(d["ct"]), Ty: str(d["ty"]), ID: str(d["id"]), Hash: firstNonEmpty(str(d["hash"]), str(m["hash"])), Supp: supp}
		if nd.Name != "" || nd.ID != "" {
			out = append(out, nd)
		}
	}
	return out
}

func (s *Store) noticeOut(n *GstNotice) map[string]any {
	c := s.Clients[n.ClientID]
	cn, cg := "", ""
	if c != nil {
		cn, cg = c.Name, c.GSTIN
	}
	return map[string]any{"n": n, "client": cn, "gstin": cg}
}

// GET /api/notices?client=   (no client: every client the user can see)
func (a *App) noticesList(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	if cid != "" && !u.canClient(cid) {
		fail(w, 403, "Not allowed.")
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	list := []map[string]any{}
	for _, n := range a.st.NT.Notices {
		if cid != "" && n.ClientID != cid || cid == "" && !u.canClient(n.ClientID) || a.st.Clients[n.ClientID] == nil {
			continue
		}
		list = append(list, a.st.noticeOut(n))
	}
	sort.Slice(list, func(i, j int) bool {
		x, y := list[i]["n"].(*GstNotice), list[j]["n"].(*GstNotice)
		if x.Issued != y.Issued {
			return x.Issued > y.Issued
		}
		return x.RefID > y.RefID
	})
	sessions := []string{}
	for id, c := range a.st.Clients {
		if c != nil && u.canClient(id) && a.st.gspStatusOf(id)["active"] == true {
			sessions = append(sessions, id)
		}
	}
	out := map[string]any{"notices": list, "today": time.Now().In(istZone()).Format("2006-01-02"), "sessions": sessions, "synced": map[string]any{}}
	if cid != "" {
		out["synced"] = map[string]any{"at": a.st.NT.Synced[cid], "by": a.st.NT.SyncBy[cid]}
		out["session"] = a.st.gspStatusOf(cid)
	}
	jsonOut(w, 200, out)
}

// POST /api/notices/fetch {client, details(bool, default true)}
func (a *App) noticesFetch(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client string `json:"client"`
		All    bool   `json:"all"` // re-read the details of every notice, not only new ones
	}
	if readBody(r, &in) != nil {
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
	res, err := a.fetchNotices(c, u.Name, in.All)
	if err != nil {
		gspFail(w, err)
		return
	}
	a.audit(r, u, "notices.fetch", c.Name, itoa(res.Total)+" on portal, "+itoa(res.Added)+" new")
	jsonOut(w, 200, res)
}

// POST /api/notices/update {id, status, remarks, due}
func (a *App) noticeUpdate(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, Status, Remarks, Due string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	a.st.noticeLoad()
	n := a.st.NT.Notices[in.ID]
	if n == nil || !u.canClient(n.ClientID) {
		fail(w, 404, "Notice not found.")
		return
	}
	if in.Status != "" {
		if st := oneOf(in.Status, "", "new", "open", "replied", "closed"); st != "" {
			n.Status = st
		}
	}
	if len(in.Remarks) > 4000 {
		fail(w, 400, "Remarks are too long.")
		return
	}
	n.Remarks = strings.TrimSpace(in.Remarks)
	if in.Due != "" {
		if _, err := time.Parse("2006-01-02", in.Due); err == nil {
			n.Due = in.Due
		}
	}
	n.Updated, n.UpdatedBy = now(), u.Name
	a.st.persist("notices")
	a.audit(r, u, "notice.update", n.RefID, n.Status)
	jsonOut(w, 200, a.st.noticeOut(n))
}

// POST /api/notices/task {id, assignTo} – a task to reply, due on the reply date
func (a *App) noticeTask(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, AssignTo string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	a.st.noticeLoad()
	n := a.st.NT.Notices[in.ID]
	if n == nil || !u.canClient(n.ClientID) {
		fail(w, 404, "Notice not found.")
		return
	}
	if t := a.st.TD.Tasks[n.TaskID]; t != nil && !t.Deleted {
		jsonOut(w, 200, map[string]any{"task": taskView(t), "existing": true})
		return
	}
	asg := a.st.Users[firstNonEmpty(in.AssignTo, u.ID)]
	if asg == nil || asg.Disabled || asg.Role == "client" {
		fail(w, 400, "Choose who does the task.")
		return
	}
	if u.Role != "admin" && asg.ID != u.ID {
		fail(w, 403, "Only the admin assigns tasks to others.")
		return
	}
	c := a.st.Clients[n.ClientID]
	title := "Reply: " + n.Title
	if len(title) > 190 {
		title = title[:190]
	}
	det := "GST portal " + strings.ToLower(n.Kind) + " · Ref " + n.RefID + optS(n.ARN, " · ARN ") + optS(n.Period, "\nTax period: ") + optS(dmyISO(n.Issued), "\nIssued: ") + optS(dmyISO(n.Due), "\nReply due: ") +
		"\nPortal: Services › User Services › View Additional Notices / Orders (or Notices and Orders)."
	pr := "high"
	if n.Due != "" && n.Due <= time.Now().In(istZone()).AddDate(0, 0, 7).Format("2006-01-02") {
		pr = "urgent"
	}
	t := &Task{ID: newUUID(), Title: title, Details: det, ClientID: c.ID, AssignedTo: asg.ID, AssignedBy: u.Name, CreatedByID: u.ID, Status: "open", Created: now(), Source: "manual",
		Due: n.Due, Priority: pr, Category: "GST notice"}
	t.Updated, t.Mod = now(), now()
	a.st.TD.Tasks[t.ID] = t
	n.TaskID = t.ID
	if n.Status == "new" {
		n.Status = "open"
	}
	a.st.persist("tasks")
	a.st.persist("notices")
	a.audit(r, u, "notice.task", n.RefID, "to "+asg.Name)
	jsonOut(w, 200, map[string]any{"task": taskView(t)})
}

// counts for the dashboard / menu: open notices and those due within 7 days
func (s *Store) noticeCounts(u *User) (open, dueSoon int) {
	soon := time.Now().In(istZone()).AddDate(0, 0, 7).Format("2006-01-02")
	for _, n := range s.NT.Notices {
		if !u.canClient(n.ClientID) || s.Clients[n.ClientID] == nil || n.Status == "closed" || n.Status == "replied" {
			continue
		}
		open++
		if n.Due != "" && n.Due <= soon {
			dueSoon++
		}
	}
	return
}

func dmyISO(d string) string {
	if len(d) == 10 && d[4] == '-' {
		return d[8:10] + "/" + d[5:7] + "/" + d[:4]
	}
	return d
}

// cleanBiz: trims the business profile; nil when empty.
func cleanBiz(b *BizProfile) *BizProfile {
	if b == nil {
		return nil
	}
	t := func(s *string, n int, up bool) {
		*s = strings.TrimSpace(*s)
		if up {
			*s = strings.ToUpper(*s)
		}
		if len(*s) > n {
			*s = (*s)[:n]
		}
	}
	for _, f := range []*string{&b.Constitution, &b.Activity, &b.Sector, &b.RegType, &b.Filing, &b.Turnover, &b.Accounting, &b.MSMEType, &b.Licence, &b.FeeCycle, &b.Handler} {
		t(f, 200, false)
	}
	for _, f := range []*string{&b.TAN, &b.CIN, &b.Udyam, &b.IEC, &b.FSSAI, &b.PTax, &b.ESI, &b.PF} {
		t(f, 40, true)
	}
	for _, f := range []*string{&b.GstRegDate, &b.StartDate, &b.Since} {
		if *f = strings.TrimSpace(*f); *f != "" {
			if _, err := time.Parse("2006-01-02", *f); err != nil {
				*f = ""
			}
		}
	}
	if len(b.Notes) > 4000 {
		b.Notes = b.Notes[:4000]
	}
	if b.Fee < 0 {
		b.Fee = 0
	}
	var ps []BizPerson
	for _, p := range b.Persons {
		t(&p.Name, 120, false)
		t(&p.Role, 60, false)
		t(&p.PAN, 10, true)
		t(&p.DIN, 12, false)
		t(&p.Mobile, 20, false)
		t(&p.Email, 120, false)
		if p.Name != "" {
			ps = append(ps, p)
		}
	}
	b.Persons = ps
	if len(b.Nature) > 20 {
		b.Nature = b.Nature[:20]
	}
	if len(b.Services) > 30 {
		b.Services = b.Services[:30]
	}
	return b
}

type noticeFetchRes struct {
	Total    int      `json:"total"`
	Added    int      `json:"added"`
	Updated  int      `json:"updated"`
	Detailed int      `json:"detailed"`
	Errors   []string `json:"errors"`
}

// fetchNotices: list + details of new notices for one client (taxpayer session).
func (a *App) fetchNotices(c *Client, by string, all bool) (*noticeFetchRes, error) {
	viaZN := a.route("notice") == "gstzen" // 1.38.0: notices through GSTZen (its own OTP session)
	listCall := func() (map[string]any, error) {
		if viaZN {
			return a.znNoticeList(c.GSTIN)
		}
		return a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/notices", nil)
	}
	detailCall := func(ref string) (map[string]any, error) {
		if viaZN {
			return a.znNoticeDetail(c.GSTIN, ref)
		}
		return a.gspCall(c.ID, "GET", "/gst/compliance/tax-payer/notices/"+ref, nil)
	}
	d, err := listCall()
	var rows []any
	if err != nil {
		if !gstnNoData(err) {
			return nil, err
		}
	} else {
		x := inner(d)
		if viaZN {
			x = d
		}
		rows, _ = x["notices"].([]any)
		if rows == nil {
			rows, _ = d["notices"].([]any)
		}
	}
	added, updated, detailed := 0, 0, 0
	errs := []string{}
	type job struct{ id, ref string }
	var jobs []job
	a.st.mu.Lock()
	a.st.noticeLoad()
	for _, x := range rows {
		m, _ := x.(map[string]any)
		ref := strings.TrimSpace(str(m["refId"]))
		if ref == "" {
			continue
		}
		id := c.ID + "|" + ref
		n := a.st.NT.Notices[id]
		if n == nil {
			n = &GstNotice{ID: id, ClientID: c.ID, RefID: ref, Status: "new", First: now()}
			a.st.NT.Notices[id] = n
			added++
		} else {
			updated++
		}
		n.ARN = firstNonEmpty(str(m["arn"]), n.ARN)
		n.Module = firstNonEmpty(str(m["moduleCd"]), n.Module)
		n.AlertCd = firstNonEmpty(str(m["alertCd"]), n.AlertCd)
		n.Issued = firstNonEmpty(isoDate(str(m["dateOfIssue"])), n.Issued)
		if rd := isoDate(str(m["dateOfRespond"])); rd != "" {
			n.Responded = rd
			if n.Status == "new" || n.Status == "open" {
				n.Status = "replied"
			}
		}
		n.Title, n.Kind = noticeName(n.NoticeType, n.AlertCd, n.Module)
		n.Fetched = now()
		if all || n.DetailAt == 0 {
			jobs = append(jobs, job{id, ref})
		}
	}
	a.st.mu.Unlock()
	if len(jobs) > 25 {
		jobs = jobs[:25] // keep one run short; the next Fetch reads the rest
	}
	for _, j := range jobs {
		dd, err := detailCall(j.ref)
		if err != nil {
			if !gstnNoData(err) {
				errs = append(errs, j.ref+": "+err.Error())
			}
			continue
		}
		x := inner(dd)
		a.st.mu.Lock()
		if n := a.st.NT.Notices[j.id]; n != nil {
			n.ARN = firstNonEmpty(str(x["arn"]), n.ARN)
			n.NoticeType = firstNonEmpty(str(x["noticeType"]), n.NoticeType)
			n.Issued = firstNonEmpty(isoDate(str(x["dateOfIssue"])), n.Issued)
			n.Due = firstNonEmpty(isoDate(str(x["dueDateOfReply"])), n.Due)
			tp, _ := x["taxPeriod"].(map[string]any)
			n.Period = firstNonEmpty(noticePeriod(tp), n.Period)
			n.Docs = append(noticeDocs(x["maindocs"], false), noticeDocs(x["suppdocs"], true)...)
			n.Title, n.Kind = noticeName(n.NoticeType, n.AlertCd, n.Module)
			n.DetailAt = now()
			detailed++
		}
		a.st.mu.Unlock()
	}
	a.st.mu.Lock()
	a.st.NT.Synced[c.ID], a.st.NT.SyncBy[c.ID] = now(), by
	a.st.persist("notices")
	a.st.mu.Unlock()
	return &noticeFetchRes{Total: len(rows), Added: added, Updated: updated, Detailed: detailed, Errors: errs}, nil
}

/* ---------------- 1.36.0: notices read from the portal pages by Desk Capture (no API) ---------------- */

// POST /api/capture/notices (X-Capture-Key) {gstin, url, tab, rows:[{ref, title, issued, due, section, period, by, status, arn, hasDoc}]}
// Rows come from "View Notices and Orders" / "View Additional Notices and Orders" on services.gst.gov.in.
// They are merged into the same register as the API notices (same id client|ref), so nothing is counted twice.
func (a *App) captureNotices(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Gstin, URL, Tab string
		Rows            []struct{ Ref, Title, Type, Issued, Due, Section, Period, By, Status, Arn, Amount string }
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&in); err != nil {
		fail(w, 400, "Could not read the notices.")
		return
	}
	in.Gstin = strings.ToUpper(strings.TrimSpace(in.Gstin))
	if !strings.HasPrefix(strings.ToLower(in.URL), "https://services.gst.gov.in/") {
		fail(w, 400, "Only notices from the GST portal are taken.")
		return
	}
	clip := func(s string, n int) string { return trunc(strings.TrimSpace(s), n) }
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	var c *Client
	for _, x := range a.st.Clients {
		if in.Gstin != "" && strings.EqualFold(x.GSTIN, in.Gstin) {
			c = x
			break
		}
	}
	if c == nil {
		fail(w, 404, "No client with GSTIN "+firstNonEmpty(in.Gstin, "(not found on the page)")+" in Billing.")
		return
	}
	a.st.noticeLoad()
	added, updated := 0, 0
	var fresh []string
	for _, x := range in.Rows {
		ref := clip(x.Ref, 60)
		if ref == "" {
			continue
		}
		id := c.ID + "|" + ref
		n := a.st.NT.Notices[id]
		if n == nil {
			n = &GstNotice{ID: id, ClientID: c.ID, RefID: ref, Status: "new", First: now()}
			a.st.NT.Notices[id] = n
			added++
			fresh = append(fresh, ref)
		} else {
			updated++
		}
		if n.Module == "" {
			n.Module = "PORTAL"
		}
		if t := clip(x.Title, 160); t != "" {
			n.NoticeType = firstNonEmpty(n.NoticeType, t)
		}
		n.ARN = firstNonEmpty(n.ARN, clip(x.Arn, 40))
		n.Issued = firstNonEmpty(isoDate(x.Issued), n.Issued)
		n.Due = firstNonEmpty(isoDate(x.Due), n.Due)
		n.Period = firstNonEmpty(n.Period, clip(x.Period, 40))
		st := strings.ToLower(x.Status)
		switch {
		case strings.Contains(st, "closed") || strings.Contains(st, "dropped"):
			if n.Status != "closed" {
				n.Status = "closed"
			}
		case strings.Contains(st, "replied") || strings.Contains(st, "reply filed") || strings.Contains(st, "submitted"):
			if n.Status == "new" || n.Status == "open" {
				n.Status = "replied"
			}
		}
		title, kind := noticeName(n.NoticeType, x.Type, x.Section)
		if strings.HasPrefix(title, "Notice · ") || strings.HasPrefix(title, "Order · ") || title == "" {
			title = firstNonEmpty(clip(x.Title, 120), title) // keep the portal's own wording when no form code is known
		}
		n.Title, n.Kind = title, kind
		if n.Remarks == "" { // the office's own remarks are never overwritten
			var p []string
			if s := clip(x.Section, 60); s != "" {
				p = append(p, "Section "+s)
			}
			if s := clip(x.By, 80); s != "" {
				p = append(p, "issued by "+s)
			}
			if s := clip(x.Amount, 30); s != "" && s != "-" && s != "0" && s != "0.00" {
				p = append(p, "demand ₹"+s)
			}
			n.Remarks = strings.Join(p, " · ")
		}
		n.Fetched = now()
	}
	a.st.NT.Synced[c.ID], a.st.NT.SyncBy[c.ID] = now(), "Desk Capture (portal page)"
	a.st.persist("notices")
	jsonOut(w, 200, map[string]any{"ok": true, "client": c.Name, "added": added, "updated": updated, "new": fresh, "tab": in.Tab})
}

var reNoticeRef = regexp.MustCompile(`^[A-Za-z0-9/_.-]{6,60}$`)

// captureNoticePDF (1.36.1): a notice PDF read by Desk Capture from View Notices and Orders. Kept in Saved GST
// downloads of the client (kind "Notice PDF") and listed with the notice; the notice is made if it is not known yet.
func (a *App) captureNoticePDF(w http.ResponseWriter, r *http.Request, ref, gstin, name string, b []byte) {
	if !reNoticeRef.MatchString(ref) {
		fail(w, 400, "The notice reference is not valid.")
		return
	}
	a.st.mu.Lock()
	var c *Client
	for _, x := range a.st.Clients {
		if gstin != "" && strings.EqualFold(x.GSTIN, gstin) {
			c = x
			break
		}
	}
	if c == nil {
		a.st.mu.Unlock()
		fail(w, 404, "No client with GSTIN "+firstNonEmpty(gstin, "(not given)")+" in Billing.")
		return
	}
	a.st.noticeLoad()
	id := c.ID + "|" + ref
	n := a.st.NT.Notices[id]
	if n == nil {
		n = &GstNotice{ID: id, ClientID: c.ID, RefID: ref, Status: "new", Module: "PORTAL", Kind: "Notice", Title: "Notice " + ref, First: now(), Fetched: now()}
		a.st.NT.Notices[id] = n
	}
	period := firstNonEmpty(n.Issued, time.Now().In(istZone()).Format("2006-01-02"))[:7]
	key := "notice/" + strings.NewReplacer("/", "-", " ", "_").Replace(ref) + "/" + name
	known := false
	for i := range n.Docs {
		if n.Docs[i].Saved == key || (n.Docs[i].Saved == "" && strings.EqualFold(n.Docs[i].Name, name)) {
			n.Docs[i].Saved, n.Docs[i].Period = key, period
			known = true
		}
	}
	if !known {
		n.Docs = append(n.Docs, NoticeDoc{Name: name, Saved: key, Period: period})
	}
	n.Updated, n.UpdatedBy = now(), "Desk Capture"
	cid, cname, title := c.ID, c.Name, n.Title
	a.st.persist("notices")
	a.st.mu.Unlock()
	a.gaSaveFile(cid, period, "Notice PDF", title+" – "+ref+" ("+name+")", key, name, "Desk Capture", b, 3)
	msg := "Notice " + ref + " – PDF kept for " + cname
	a.audit(r, &User{Name: "Desk Capture"}, "capture.noticepdf", cname, msg)
	jsonOut(w, 200, map[string]any{"ok": true, "client": cname, "kind": "notice", "ref": ref, "name": name, "msg": msg})
}
