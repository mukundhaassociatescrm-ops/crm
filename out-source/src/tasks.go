package main

// Tools › Tasks: the admin assigns work to staff (from the phone or the PC); staff update the
// status with a note. Recurring rules (GSTR-1, GSTR-3B, TDS …) create the month's tasks for
// each client automatically.

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

type TaskNote struct {
	By     string `json:"by"`
	At     int64  `json:"at"`
	Text   string `json:"text"`
	Status string `json:"status,omitempty"`
}

type Task struct {
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Details    string     `json:"details"`
	ClientID   string     `json:"clientId"`
	AssignedTo string     `json:"assignedTo"` // user ID
	AssignedBy string     `json:"assignedBy"` // name
	Due        string     `json:"due"`        // YYYY-MM-DD
	Priority   string     `json:"priority"`   // low | normal | high
	Status     string     `json:"status"`     // open | progress | waiting | review | done | cancelled
	Notes      []TaskNote `json:"notes"`
	RuleID     string     `json:"ruleId,omitempty"`
	Period     string     `json:"period,omitempty"` // YYYY-MM the recurring task is for
	Created    int64      `json:"created"`
	Updated    int64      `json:"updated"`
	DoneAt     int64      `json:"doneAt,omitempty"`
	// ClientDesk phone app
	Category      string `json:"category,omitempty"`
	Source        string `json:"source,omitempty"` // manual | call_in | call_out | missed_call | sms | whatsapp | share
	InteractionID string `json:"interactionId,omitempty"`
	CreatedByID   string `json:"createdById,omitempty"`
	Deleted       bool   `json:"deleted,omitempty"`
	Mod           int64  `json:"mod,omitempty"`      // server change time (phones pull changes after it)
	RemoteMs      int64  `json:"remoteMs,omitempty"` // Updated value last in step with the office ClientDesk server
}

type TaskRule struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`   // "{month}" is replaced, e.g. "GSTR-1 – {month}"
	DueDay     int      `json:"dueDay"`  // day of the following month
	Every      string   `json:"every"`   // monthly | quarterly
	Clients    string   `json:"clients"` // all | gst (GST abstract on) | einv | selected
	ClientIDs  []string `json:"clientIds,omitempty"`
	AssignTo   string   `json:"assignTo"` // user ID
	Priority   string   `json:"priority"`
	Details    string   `json:"details"`
	Active     bool     `json:"active"`
	CreateDays int      `json:"createDays"` // create the task this many days before it is due (default 10)
}

type taskData struct {
	Tasks map[string]*Task     `json:"tasks"`
	Rules map[string]*TaskRule `json:"rules"`
}

var taskPresets = []TaskRule{
	{Title: "GSTR-1 – {month}", DueDay: 11, Every: "monthly", Clients: "all", Priority: "high", Details: "Collect sales, credit / debit notes; check e-invoices; file GSTR-1 (or IFF)."},
	{Title: "GSTR-3B – {month}", DueDay: 20, Every: "monthly", Clients: "all", Priority: "high", Details: "GST abstract & ITC set-off (GSTR-2B), challan PMT-06, file GSTR-3B."},
	{Title: "TDS / TCS payment – {month}", DueDay: 7, Every: "monthly", Clients: "selected", Priority: "normal"},
	{Title: "Books / accounts update – {month}", DueDay: 10, Every: "monthly", Clients: "all", Priority: "normal"},
	{Title: "GSTR-1 (QRMP) – {month}", DueDay: 13, Every: "quarterly", Clients: "selected", Priority: "high"},
	{Title: "GSTR-3B (QRMP) – {month}", DueDay: 22, Every: "quarterly", Clients: "selected", Priority: "high"},
}

func (s *Store) taskLoad() {
	if s.TD.Tasks == nil {
		s.TD.Tasks = map[string]*Task{}
	}
	if s.TD.Rules == nil {
		s.TD.Rules = map[string]*TaskRule{}
	}
}

func taskView(t *Task) *Task { c := *t; return &c }

// canSeeTask: admin sees all; staff see what is assigned to them or what they assigned.
func (s *Store) canSeeTask(u *User, t *Task) bool {
	if u.Role == "admin" {
		return true
	}
	if u.Role == "client" {
		return false
	}
	return t.AssignedTo == u.ID || t.AssignedBy == u.Name
}

// GET /api/tasks?scope=mine|all&status=&client=
func (a *App) tasksList(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := []*Task{}
	for _, t := range a.st.TD.Tasks {
		if t.Deleted || !(a.st.canSeeTask(u, t) || t.CreatedByID == u.ID) {
			continue
		}
		if q.Get("scope") == "mine" && t.AssignedTo != u.ID {
			continue
		}
		if c := q.Get("client"); c != "" && t.ClientID != c {
			continue
		}
		if !a.st.cdCanClient(u, t.ClientID) {
			continue
		}
		out = append(out, taskView(t))
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := out[i].Status == "done" || out[i].Status == "cancelled", out[j].Status == "done" || out[j].Status == "cancelled"
		if di != dj {
			return !di
		}
		if out[i].Due != out[j].Due {
			if out[i].Due == "" {
				return false
			}
			if out[j].Due == "" {
				return true
			}
			return out[i].Due < out[j].Due
		}
		return out[i].Created > out[j].Created
	})
	users := []map[string]string{}
	for _, x := range a.st.Users {
		if !x.Disabled && x.Role != "client" {
			users = append(users, map[string]string{"id": x.ID, "name": x.Name, "role": x.Role})
		}
	}
	sort.Slice(users, func(i, j int) bool { return users[i]["name"] < users[j]["name"] })
	// phone-only clients and the calls / messages tasks came from
	cdNames, inters := map[string]string{}, map[string]any{}
	for _, t := range out {
		if strings.HasPrefix(t.ClientID, "cd:") {
			if c := a.st.CD.Clients[t.ClientID[3:]]; c != nil {
				cdNames[t.ClientID] = c.Name + optS(c.Phone, " · ")
			}
		}
		if x := a.st.CD.Inters[t.InteractionID]; x != nil {
			inters[x.ID] = map[string]any{"kind": x.Kind, "phone": x.Phone, "name": x.ContactName, "at": x.OccurredMs, "sec": x.DurationSec, "text": trunc(x.Text, 600)}
		}
	}
	jsonOut(w, 200, map[string]any{"tasks": out, "users": users, "today": time.Now().Format("2006-01-02"), "cdClients": cdNames, "inters": inters})
}

// POST /api/tasks  – create or edit (admin: everything; staff: only tasks they created)
func (a *App) taskSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in Task
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.Title = strings.TrimSpace(in.Title)
	in.Details = strings.TrimSpace(in.Details)
	if in.Title == "" || len(in.Title) > 200 || len(in.Details) > 4000 {
		fail(w, 400, "Give the task a title (up to 200 characters).")
		return
	}
	if in.Due != "" {
		if _, err := time.Parse("2006-01-02", in.Due); err != nil {
			fail(w, 400, "Due date?")
			return
		}
	}
	in.Priority = oneOf(in.Priority, "normal", "low", "normal", "high", "urgent")
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if strings.HasPrefix(in.ClientID, "cd:") {
		if c := a.st.CD.Clients[in.ClientID[3:]]; c == nil || c.Deleted {
			fail(w, 400, "Client not found.")
			return
		}
	} else if in.ClientID != "" && (a.st.Clients[in.ClientID] == nil || !u.canClient(in.ClientID)) {
		fail(w, 400, "Client not found.")
		return
	}
	asg := a.st.Users[in.AssignedTo]
	if asg == nil || asg.Disabled || asg.Role == "client" {
		fail(w, 400, "Choose who does the task.")
		return
	}
	if u.Role != "admin" && asg.ID != u.ID {
		fail(w, 403, "Only the admin assigns tasks to others. You can add tasks for yourself.")
		return
	}
	t := a.st.TD.Tasks[in.ID]
	if t == nil {
		t = &Task{ID: newUUID(), AssignedBy: u.Name, CreatedByID: u.ID, Status: "open", Created: now(), Source: "manual"}
		in.ID = t.ID
		a.st.TD.Tasks[t.ID] = t
	} else if t.Deleted || (u.Role != "admin" && t.AssignedBy != u.Name) {
		fail(w, 403, "Only the admin or the person who assigned it can change this task.")
		return
	}
	reassigned := t.AssignedTo != "" && t.AssignedTo != asg.ID
	t.Title, t.Details, t.ClientID, t.AssignedTo, t.Due, t.Priority = in.Title, in.Details, in.ClientID, asg.ID, in.Due, in.Priority
	t.Updated, t.Mod = now(), now()
	if reassigned {
		t.Notes = append(t.Notes, TaskNote{By: u.Name, At: now(), Text: "Reassigned to " + asg.Name})
	}
	a.st.persist("tasks")
	a.audit(r, u, "task.save", t.Title, "to "+asg.Name+optS(t.Due, " · due "))
	jsonOut(w, 200, taskView(t))
}

// POST /api/tasks/update {id, status, note} – the assignee (or admin) moves it along.
func (a *App) taskUpdate(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, Status, Note string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.Note = strings.TrimSpace(in.Note)
	if len(in.Note) > 2000 {
		fail(w, 400, "The note is too long.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	t := a.st.TD.Tasks[in.ID]
	if t == nil || t.Deleted || !(a.st.canSeeTask(u, t) || t.CreatedByID == u.ID) {
		fail(w, 404, "Task not found.")
		return
	}
	st := ""
	if in.Status != "" && in.Status != t.Status {
		st = oneOf(in.Status, "", "open", "progress", "waiting", "review", "done", "cancelled")
		if st == "" {
			fail(w, 400, "Status?")
			return
		}
		if st == "cancelled" && u.Role != "admin" && t.AssignedBy != u.Name {
			fail(w, 403, "Only the admin can cancel a task.")
			return
		}
		t.Status = st
		if st == "done" {
			t.DoneAt = now()
		} else {
			t.DoneAt = 0
		}
	}
	if in.Note == "" && st == "" {
		fail(w, 400, "Nothing to update.")
		return
	}
	t.Notes = append(t.Notes, TaskNote{By: u.Name, At: now(), Text: in.Note, Status: st})
	t.Updated, t.Mod = now(), now()
	a.st.persist("tasks")
	a.audit(r, u, "task.update", t.Title, firstNonEmpty(st, "note")+optS(in.Note, ": "))
	jsonOut(w, 200, taskView(t))
}

// POST /api/tasks/delete {id} – admin
func (a *App) taskDelete(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID string }
	readBody(r, &in)
	a.st.mu.Lock()
	t := a.st.TD.Tasks[in.ID]
	if t != nil { // kept as deleted so the phones remove it too
		t.Deleted, t.Updated, t.Mod = true, now(), now()
		a.st.persist("tasks")
	}
	a.st.mu.Unlock()
	if t == nil {
		fail(w, 404, "Task not found.")
		return
	}
	a.audit(r, u, "task.delete", t.Title, "")
	jsonOut(w, 200, map[string]bool{"ok": true})
}

/* ---------------- recurring rules ---------------- */

// GET /api/tasks/rules (admin)
func (a *App) taskRules(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := []*TaskRule{}
	for _, x := range a.st.TD.Rules {
		c := *x
		out = append(out, &c)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].DueDay < out[j].DueDay || (out[i].DueDay == out[j].DueDay && out[i].Title < out[j].Title)
	})
	jsonOut(w, 200, map[string]any{"rules": out, "presets": taskPresets})
}

// POST /api/tasks/rules {rule} or {id, delete:true} (admin) – saving creates any tasks now due.
func (a *App) taskRuleSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		TaskRule
		Delete bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	if in.Delete {
		delete(a.st.TD.Rules, in.ID)
		a.st.persist("tasks")
		a.st.mu.Unlock()
		jsonOut(w, 200, map[string]bool{"ok": true})
		return
	}
	x := in.TaskRule
	x.Title = strings.TrimSpace(x.Title)
	if x.Title == "" || len(x.Title) > 150 {
		a.st.mu.Unlock()
		fail(w, 400, "Give the rule a title, e.g. GSTR-1 – {month}.")
		return
	}
	if x.DueDay < 1 || x.DueDay > 28 {
		a.st.mu.Unlock()
		fail(w, 400, "Due day must be 1 to 28.")
		return
	}
	x.Every = oneOf(x.Every, "monthly", "monthly", "quarterly")
	x.Clients = oneOf(x.Clients, "all", "all", "gst", "einv", "selected")
	x.Priority = oneOf(x.Priority, "normal", "low", "normal", "high")
	if x.CreateDays <= 0 || x.CreateDays > 31 {
		x.CreateDays = 10
	}
	if asg := a.st.Users[x.AssignTo]; asg == nil || asg.Disabled || asg.Role == "client" {
		a.st.mu.Unlock()
		fail(w, 400, "Choose who does these tasks.")
		return
	}
	if x.ID == "" || a.st.TD.Rules[x.ID] == nil {
		x.ID = rid(8)
	}
	a.st.TD.Rules[x.ID] = &x
	a.st.persist("tasks")
	n := a.st.genTasks(time.Now())
	a.st.mu.Unlock()
	a.audit(r, u, "task.rule", x.Title, fmt.Sprintf("due day %d, %s, %s; %d task(s) created", x.DueDay, x.Every, x.Clients, n))
	jsonOut(w, 200, map[string]any{"ok": true, "created": n})
}

// genTasks creates the tasks of active rules whose create date has come. Caller holds the lock.
// A rule for period P (a month) is due on DueDay of the month after P.
func (s *Store) genTasks(now time.Time) int {
	n := 0
	exists := map[string]bool{}
	for _, t := range s.TD.Tasks {
		if t.RuleID != "" {
			exists[t.RuleID+"|"+t.ClientID+"|"+t.Period] = true
		}
	}
	months := map[string]string{"01": "Jan", "02": "Feb", "03": "Mar", "04": "Apr", "05": "May", "06": "Jun", "07": "Jul", "08": "Aug", "09": "Sep", "10": "Oct", "11": "Nov", "12": "Dec"}
	for _, ru := range s.TD.Rules {
		if !ru.Active || s.Users[ru.AssignTo] == nil {
			continue
		}
		// periods: last month and this month (covers a rule saved late in the month)
		for back := 1; back >= 0; back-- {
			p := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local).AddDate(0, -back, 0)
			if ru.Every == "quarterly" && p.Month()%3 != 0 {
				continue
			}
			due := time.Date(p.Year(), p.Month()+1, ru.DueDay, 0, 0, 0, 0, time.Local)
			if now.Before(due.AddDate(0, 0, -ru.CreateDays)) || now.After(due.AddDate(0, 0, 25)) {
				continue
			}
			period := p.Format("2006-01")
			label := months[p.Format("01")] + " " + p.Format("2006")
			if ru.Every == "quarterly" {
				label = "Q" + fmt.Sprint((int(p.Month())-1)/3+1) + " (" + months[p.AddDate(0, -2, 0).Format("01")] + "–" + months[p.Format("01")] + " " + p.Format("2006") + ")"
			}
			for _, c := range s.Clients {
				switch ru.Clients {
				case "gst":
					if !c.GstAbstract {
						continue
					}
				case "einv":
					if !c.EInvoice {
						continue
					}
				case "selected":
					ok := false
					for _, id := range ru.ClientIDs {
						if id == c.ID {
							ok = true
						}
					}
					if !ok {
						continue
					}
				}
				k := ru.ID + "|" + c.ID + "|" + period
				if exists[k] {
					continue
				}
				exists[k] = true
				t := &Task{ID: newUUID(), Mod: now.UnixMilli(), Category: cdGuessCategory(ru.Title), Source: "manual", Title: strings.ReplaceAll(ru.Title, "{month}", label), Details: ru.Details, ClientID: c.ID, AssignedTo: ru.AssignTo,
					AssignedBy: "Recurring rule", Due: due.Format("2006-01-02"), Priority: ru.Priority, Status: "open", RuleID: ru.ID, Period: period, Created: now.UnixMilli(), Updated: now.UnixMilli()}
				s.TD.Tasks[t.ID] = t
				n++
			}
		}
	}
	if n > 0 {
		s.persist("tasks")
	}
	return n
}

func (a *App) taskLoop() {
	for {
		a.st.mu.Lock()
		a.st.genTasks(time.Now())
		a.st.mu.Unlock()
		time.Sleep(3 * time.Hour)
	}
}

// taskCounts for the dashboard / menu badge.
func (s *Store) taskCounts(u *User) (open, overdue int) {
	today := time.Now().Format("2006-01-02")
	for _, t := range s.TD.Tasks {
		if t.Deleted || t.AssignedTo != u.ID || t.Status == "done" || t.Status == "cancelled" {
			continue
		}
		open++
		if t.Due != "" && t.Due < today {
			overdue++
		}
	}
	return
}

// GET /api/tasks/count
func (a *App) taskCount(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	o, d := a.st.taskCounts(u)
	no, nd := a.st.noticeCounts(u)
	a.st.mu.RUnlock()
	jsonOut(w, 200, map[string]int{"open": o, "overdue": d, "notices": no, "noticesDue": nd})
}

// POST /api/tasks/bulk {ids, status, assignedTo, due, priority, note}
// status / note: whoever may update each task; assignedTo, due, priority: admin (or the person who assigned it).
func (a *App) taskBulk(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		IDs                               []string
		Status, AssignedTo, Due, Priority string
		Note                              string
	}
	if readBody(r, &in) != nil || len(in.IDs) == 0 || len(in.IDs) > 500 {
		fail(w, 400, "Choose the tasks.")
		return
	}
	in.Note = strings.TrimSpace(in.Note)
	if in.Status != "" && oneOf(in.Status, "", "open", "progress", "waiting", "review", "done", "cancelled") == "" {
		fail(w, 400, "Status?")
		return
	}
	if in.Due != "" && in.Due != "-" {
		if _, err := time.Parse("2006-01-02", in.Due); err != nil {
			fail(w, 400, "Due date?")
			return
		}
	}
	if in.Priority != "" && oneOf(in.Priority, "", "low", "normal", "high", "urgent") == "" {
		fail(w, 400, "Priority?")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	var asg *User
	if in.AssignedTo != "" {
		asg = a.st.Users[in.AssignedTo]
		if asg == nil || asg.Disabled || asg.Role == "client" {
			fail(w, 400, "Choose who does the tasks.")
			return
		}
	}
	done, skipped := 0, 0
	for _, id := range in.IDs {
		t := a.st.TD.Tasks[id]
		if t == nil || t.Deleted || !(a.st.canSeeTask(u, t) || t.CreatedByID == u.ID) {
			skipped++
			continue
		}
		owner := u.Role == "admin" || t.AssignedBy == u.Name
		if (asg != nil || in.Due != "" || in.Priority != "") && !owner {
			skipped++
			continue
		}
		if in.Status == "cancelled" && !owner {
			skipped++
			continue
		}
		var bits []string
		if in.Status != "" && in.Status != t.Status {
			t.Status = in.Status
			if in.Status == "done" {
				t.DoneAt = now()
			} else {
				t.DoneAt = 0
			}
		}
		if asg != nil && asg.ID != t.AssignedTo {
			t.AssignedTo = asg.ID
			bits = append(bits, "Reassigned to "+asg.Name)
		}
		if in.Due == "-" {
			t.Due = ""
		} else if in.Due != "" && in.Due != t.Due {
			t.Due = in.Due
			bits = append(bits, "Due date "+dmyISO(in.Due))
		}
		if in.Priority != "" {
			t.Priority = in.Priority
		}
		if in.Note != "" {
			bits = append(bits, in.Note)
		}
		t.Notes = append(t.Notes, TaskNote{By: u.Name, At: now(), Text: strings.Join(bits, " · "), Status: in.Status})
		t.Updated, t.Mod = now(), now()
		done++
	}
	if done > 0 {
		a.st.persist("tasks")
		a.audit(r, u, "task.bulk", itoa(done)+" task(s)", firstNonEmpty(in.Status, "edit"))
	}
	jsonOut(w, 200, map[string]int{"updated": done, "skipped": skipped})
}
