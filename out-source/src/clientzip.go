package main

// One client's data as a ZIP (admin): JSON of everything for that client, readable Excel
// registers, the logo and a summary. Saved portal passwords are left out.

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (a *App) clientZip(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	a.st.mu.RLock()
	c0 := a.st.Clients[cid]
	if c0 == nil {
		a.st.mu.RUnlock()
		fail(w, 404, "Client not found.")
		return
	}
	c := *c0
	c.Portal.mask() // passwords never leave the server
	var parties []*Party
	for _, p := range a.st.Parties {
		if p.ClientID == cid {
			parties = append(parties, p)
		}
	}
	var items []*Item
	for _, it := range a.st.Items {
		if it.ClientID == cid {
			items = append(items, it)
		}
	}
	var vouchers []*Voucher
	for _, v := range a.st.Vouchers {
		if v.ClientID == cid {
			vouchers = append(vouchers, v)
		}
	}
	work := map[string]*GstWork{}
	for k, gw := range a.st.GstWork {
		if gw.ClientID == cid {
			work[k] = gw
		}
	}
	sort.Slice(parties, func(i, j int) bool { return parties[i].Name < parties[j].Name })
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	sort.Slice(vouchers, func(i, j int) bool {
		if vouchers[i].Date != vouchers[j].Date {
			return vouchers[i].Date < vouchers[j].Date
		}
		return natLess(vouchers[i].No, vouchers[j].No)
	})
	// readable registers
	reg := func(name string, types map[string]bool, pur bool) Sheet {
		sh := Sheet{Name: name, Header: []string{"Type", "Number", "Date", "Party", "GSTIN", "Taxable", "IGST", "CGST", "SGST", "Cess", "Total", "Status", "E-way bill", "IRN"},
			Widths: []float64{16, 18, 12, 34, 18, 14, 12, 12, 12, 10, 14, 10, 14, 20}}
		if pur {
			sh.Header[1] = "Supplier bill no"
		}
		for _, v := range vouchers {
			if !types[v.Type] {
				continue
			}
			no := v.No
			if pur && v.SupplierInvNo != "" {
				no = v.SupplierInvNo
			}
			t := v.Totals
			sh.Rows = append(sh.Rows, []any{voucherTitles[v.Type], no, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.BillTo.GSTIN, t.Taxable, t.IGST, t.CGST, t.SGST, t.Cess, t.Total,
				firstNonEmpty(v.Status, "active"), v.EwbNo, v.IRN})
		}
		return sh
	}
	money := func(name, typ string) Sheet {
		sh := Sheet{Name: name, Header: []string{"Number", "Date", "Party", "Amount", "Mode", "Cheque / UTR", "Against bills", "Status", "Narration"}, Widths: []float64{18, 12, 34, 14, 10, 18, 30, 10, 40}}
		for _, v := range vouchers {
			if v.Type != typ {
				continue
			}
			var ag []string
			for _, al := range v.Allocs {
				ag = append(ag, fmt.Sprintf("%s (%.2f)", al.No, al.Amount))
			}
			sh.Rows = append(sh.Rows, []any{v.No, ddmmyyyy(v.Date, "-"), v.BillTo.Name, v.Amount, v.PayMode, v.InstrNo, strings.Join(ag, ", "), firstNonEmpty(v.Status, "active"), v.Narration})
		}
		return sh
	}
	ps := Sheet{Name: "Parties", Header: []string{"Name", "GSTIN", "Type", "Address", "City", "PIN", "State", "Phone", "Email"}, Widths: []float64{34, 18, 10, 40, 16, 8, 6, 14, 26}}
	for _, p := range parties {
		ps.Rows = append(ps.Rows, []any{p.Name, p.GSTIN, p.Kind, strings.TrimSpace(p.Addr.Addr1 + " " + p.Addr.Addr2), p.Addr.City, p.Addr.Pin, p.Addr.StateCode, p.Phone, p.Email})
	}
	is := Sheet{Name: "Items", Header: []string{"Name", "HSN/SAC", "Unit", "Rate", "GST %", "Service"}, Widths: []float64{40, 12, 8, 12, 8, 8}}
	for _, it := range items {
		is.Rows = append(is.Rows, []any{it.Name, it.HSN, it.UQC, it.Rate, it.GSTRate, map[bool]string{true: "Yes", false: "No"}[it.IsService]})
	}
	sheets := []Sheet{
		reg("Sales", map[string]bool{"INV": true, "CN": true, "DN": true}, false),
		reg("Purchases", map[string]bool{"PUR": true}, true),
		money("Receipts", "RCPT"), money("Payments", "PYMT"),
		reg("Proforma & challans", map[string]bool{"PI": true, "DC": true}, false),
		ps, is,
	}
	counts := map[string]int{}
	for _, v := range vouchers {
		counts[v.Type]++
	}
	a.st.mu.RUnlock()

	a.set.mu.RLock()
	logo := a.set.logos[cid]
	a.set.mu.RUnlock()

	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	put := func(name string, b []byte) {
		f, _ := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Now()})
		f.Write(b)
	}
	js := func(name string, v any) {
		b, _ := json.MarshalIndent(v, "", " ")
		put("data/"+name, b)
	}
	js("client.json", c)
	js("parties.json", parties)
	js("items.json", items)
	js("vouchers.json", vouchers)
	js("gstwork.json", work)
	var xb bytes.Buffer
	if err := writeXLSX(&xb, sheets); err == nil {
		put("registers.xlsx", xb.Bytes())
	}
	if m := reDataURL.FindStringSubmatch(logo); m != nil {
		if b, err := base64.StdEncoding.DecodeString(m[2]); err == nil {
			put("logo."+map[string]string{"jpeg": "jpg"}[m[1]]+map[bool]string{true: "", false: m[1]}[m[1] == "jpeg"], b)
		}
	}
	var types []string
	for t := range counts {
		types = append(types, t)
	}
	sort.Strings(types)
	var lines []string
	for _, t := range types {
		lines = append(lines, fmt.Sprintf("  %-22s %d", voucherTitles[t], counts[t]))
	}
	readme := fmt.Sprintf("Mukundha Billing – client data\r\n\r\nClient : %s\r\nGSTIN  : %s\r\nCode   : %s\r\nCreated: %s by %s\r\n\r\nParties: %d\r\nItems  : %d\r\nDocuments:\r\n%s\r\n\r\n"+
		"registers.xlsx – sales, purchases, receipts, payments, proforma / challans, parties and items (readable).\r\n"+
		"data/*.json    – complete data of this client (for restore or moving to another office).\r\n"+
		"Saved portal passwords are not included.\r\n",
		c.Name, c.GSTIN, c.Code, time.Now().Format("02-01-2006 15:04"), u.Name, len(parties), len(items), strings.Join(lines, "\r\n"))
	put("README.txt", []byte(readme))
	z.Close()

	a.audit(r, u, "client.export", c.Name, fmt.Sprintf("data zip: %d parties, %d items, %d documents", len(parties), len(items), len(vouchers)))
	name := strings.NewReplacer("/", "-", " ", "_", "\\", "-").Replace(firstNonEmpty(c.Code, c.Name)) + "_data_" + time.Now().Format("2006-01-02") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Write(buf.Bytes())
}

// POST /api/admin/clients/delete {id, confirm, dry}
// dry=true returns what would be removed. Otherwise the confirmation must be the client's code or
// name; a full backup is taken first (the delete is refused if that backup fails).
func (a *App) deleteClient(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		ID, Confirm string
		Dry         bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	count := func() (c *Client, np, ni, nv, ng int) {
		c = a.st.Clients[in.ID]
		if c == nil {
			return
		}
		for _, p := range a.st.Parties {
			if p.ClientID == c.ID {
				np++
			}
		}
		for _, it := range a.st.Items {
			if it.ClientID == c.ID {
				ni++
			}
		}
		for _, v := range a.st.Vouchers {
			if v.ClientID == c.ID {
				nv++
			}
		}
		for _, gw := range a.st.GstWork {
			if gw.ClientID == c.ID {
				ng++
			}
		}
		return
	}
	a.st.mu.RLock()
	c, np, ni, nv, ng := count()
	a.st.mu.RUnlock()
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	summary := map[string]any{"name": c.Name, "code": c.Code, "gstin": c.GSTIN, "parties": np, "items": ni, "documents": nv, "gstMonths": ng}
	if in.Dry {
		jsonOut(w, 200, summary)
		return
	}
	cf := strings.TrimSpace(in.Confirm)
	if cf == "" || !(strings.EqualFold(cf, strings.TrimSpace(c.Name)) || (c.Code != "" && strings.EqualFold(cf, strings.TrimSpace(c.Code)))) {
		fail(w, 400, "Type the client's code or trade name exactly to confirm.")
		return
	}
	// safety net: a full backup first
	a.recordBackup()
	backupMu.Lock()
	bErr, bPath := lastBackup.Err, lastBackup.Path
	backupMu.Unlock()
	if bErr != "" {
		fail(w, 500, "Not deleted – the safety backup failed: "+bErr)
		return
	}
	a.st.mu.Lock()
	for k, p := range a.st.Parties {
		if p.ClientID == c.ID {
			delete(a.st.Parties, k)
		}
	}
	for k, it := range a.st.Items {
		if it.ClientID == c.ID {
			delete(a.st.Items, k)
		}
	}
	for k, v := range a.st.Vouchers {
		if v.ClientID == c.ID {
			delete(a.st.Vouchers, k)
		}
	}
	for k, gw := range a.st.GstWork {
		if gw.ClientID == c.ID {
			delete(a.st.GstWork, k)
		}
	}
	for _, t := range a.st.TD.Tasks {
		if t.ClientID == c.ID && !t.Deleted {
			t.Deleted, t.Updated, t.Mod = true, now(), now() // phones remove it on their next sync
		}
	}
	a.st.persist("tasks")
	for _, us := range a.st.Users { // drop it from staff client lists
		var keep []string
		for _, id := range us.Clients {
			if id != c.ID {
				keep = append(keep, id)
			}
		}
		us.Clients = keep
	}
	delete(a.st.Clients, c.ID)
	for _, n := range []string{"clients", "parties", "items", "vouchers", "gstwork", "users"} {
		a.st.persist(n)
	}
	a.st.mu.Unlock()
	a.set.mu.Lock()
	if _, ok := a.set.logos[c.ID]; ok {
		delete(a.set.logos, c.ID)
		save(filepath.Join(a.st.dir, "logos.json"), a.set.logos)
	}
	a.set.mu.Unlock()
	a.audit(r, u, "client.delete", c.Name, fmt.Sprintf("%s · %d documents, %d parties, %d items removed · backup %s", c.GSTIN, nv, np, ni, bPath))
	summary["backup"] = bPath
	jsonOut(w, 200, summary)
}
