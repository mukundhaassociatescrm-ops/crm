package main

// Home: firm-wide dashboard (all clients the user may see) + small activity log.

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type homeClient struct {
	ID, Name, GSTIN                            string
	Invoices, Proforma, Challans, Notes, Purch int
	EWB, EInv                                  int
	Sales                                      float64
	LastDoc                                    string
}

type homeCount struct {
	FY, Month int
}

// home returns counts for the current financial year and month.
func (a *App) home(w http.ResponseWriter, r *http.Request, u *User) {
	now := time.Now()
	today := now.Format("2006-01-02")
	fy := fyOf(today)
	month := today[:7]
	cnt := map[string]*homeCount{}
	add := func(k string, d string) {
		c := cnt[k]
		if c == nil {
			c = &homeCount{}
			cnt[k] = c
		}
		if fyOf(d) == fy {
			c.FY++
			if strings.HasPrefix(d, month) {
				c.Month++
			}
		}
	}
	a.st.mu.RLock()
	per := map[string]*homeClient{}
	nClients := 0
	for _, c := range a.st.Clients {
		if !u.canClient(c.ID) {
			continue
		}
		nClients++
		per[c.ID] = &homeClient{ID: c.ID, Name: c.Name, GSTIN: c.GSTIN}
	}
	for _, v := range a.st.Vouchers {
		pc := per[v.ClientID]
		if pc == nil || v.Status == "cancelled" {
			continue
		}
		if v.Date > pc.LastDoc {
			pc.LastDoc = v.Date
		}
		add(v.Type, v.Date)
		if v.EwbNo != "" {
			add("EWB", v.Date)
		}
		if v.IRN != "" {
			add("EINV", v.Date)
		}
		if fyOf(v.Date) != fy {
			continue
		}
		switch v.Type {
		case "INV":
			pc.Invoices++
			pc.Sales += v.Totals.Taxable
		case "DN":
			pc.Notes++
			pc.Sales += v.Totals.Taxable
		case "CN":
			pc.Notes++
			pc.Sales -= v.Totals.Taxable
		case "PI":
			pc.Proforma++
		case "DC":
			pc.Challans++
		case "PUR":
			pc.Purch++
		}
		if v.EwbNo != "" {
			pc.EWB++
		}
		if v.IRN != "" {
			pc.EInv++
		}
	}
	users, active := 0, 0
	if u.Role == "admin" {
		for _, x := range a.st.Users {
			users++
			if !x.Disabled {
				active++
			}
		}
	}
	nParties, nItems := 0, 0
	for _, p := range a.st.Parties {
		if per[p.ClientID] != nil {
			nParties++
		}
	}
	for _, it := range a.st.Items {
		if per[it.ClientID] != nil {
			nItems++
		}
	}
	a.st.mu.RUnlock()

	// GST portal searches and portal logins, from the activity log
	names := map[string]bool{}
	for _, pc := range per {
		names[pc.Name] = true
	}
	if f, err := os.Open(filepath.Join(a.st.dir, "audit.jsonl")); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Bytes()
			if !strings.Contains(string(line), `"gst.search"`) && !strings.Contains(string(line), `"portal.password"`) {
				continue
			}
			var rec AuditRec
			if json.Unmarshal(line, &rec) != nil {
				continue
			}
			d := time.UnixMilli(rec.T).Format("2006-01-02")
			if rec.Act == "gst.search" {
				if u.Role == "admin" || rec.UID == u.ID {
					add("GSTSEARCH", d)
				}
			} else if names[rec.Ref] {
				add("PORTALLOGIN", d)
			}
		}
		f.Close()
	}
	list := make([]*homeClient, 0, len(per))
	for _, pc := range per {
		pc.Sales = r2(pc.Sales)
		list = append(list, pc)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].LastDoc != list[j].LastDoc {
			return list[i].LastDoc > list[j].LastDoc
		}
		return list[i].Name < list[j].Name
	})
	jsonOut(w, 200, map[string]any{"fy": fy, "month": month, "clients": nClients, "users": users, "activeUsers": active,
		"parties": nParties, "items": nItems, "counts": cnt, "perClient": list})
}

// logEvent records small UI events that are counted on Home (GST portal searches).
func (a *App) logEvent(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Kind, Ref string }
	readBody(r, &in)
	if in.Kind == "gstsearch" {
		ref := strings.ToUpper(strings.TrimSpace(in.Ref))
		if len(ref) > 15 {
			ref = ref[:15]
		}
		a.audit(r, u, "gst.search", ref, "GST portal search opened")
	}
	jsonOut(w, 200, map[string]bool{"ok": true})
}
