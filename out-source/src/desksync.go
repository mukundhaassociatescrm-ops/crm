package main

// Link with Tax Practice Desk (claude.ai): one sync file carries the client list and the month's
// GSTR-1 / GSTR-3B status worked out here (documents, GST abstract, filed dates). The Desk merges
// it by GSTIN, using the same filing keys it generates itself (client + return + "Sep 2026").

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

type deskClient struct {
	Name      string `json:"name"`
	LegalName string `json:"legalName,omitempty"`
	GSTIN     string `json:"gstin"`
	PAN       string `json:"pan"`
	Type      string `json:"type"`
	GSTScheme string `json:"gstScheme"`
	Phone     string `json:"phone,omitempty"`
	Email     string `json:"email,omitempty"`
	Address   string `json:"address,omitempty"`
	FileNo    string `json:"fileNo,omitempty"`
}

type deskFiling struct {
	GSTIN   string `json:"gstin"`
	Type    string `json:"type"`   // GSTR-1 / GSTR-3B
	Period  string `json:"period"` // "Sep 2026"
	Due     string `json:"due"`
	Status  string `json:"status"` // Pending / In progress / Ready for review / Filed
	FiledOn string `json:"filedOn,omitempty"`
	Notes   string `json:"notes"`
}

func panType(pan string) string {
	if len(pan) < 4 {
		return "Proprietorship"
	}
	switch pan[3] {
	case 'C':
		return "Company"
	case 'H':
		return "HUF"
	case 'F':
		return "Partnership Firm"
	case 'T':
		return "Trust / Society"
	case 'A', 'B':
		return "AOP / BOI"
	}
	return "Proprietorship"
}

// GET /api/desksync?month=YYYY-MM  (admin / staff) – the same data as a file
func (a *App) deskSync(w http.ResponseWriter, r *http.Request, u *User) {
	out := a.deskPayload(r.URL.Query().Get("month"), u.canClient, u.Name)
	b, _ := json.MarshalIndent(out, "", " ")
	a.audit(r, u, "desk.export", fmt.Sprint(out["period"]), fmt.Sprintf("%d clients, %d filings", len(out["clients"].([]deskClient)), len(out["filings"].([]deskFiling))))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="Mukundha_Billing_to_Desk_`+fmt.Sprint(out["month"])+`.json"`)
	w.Write(b)
}

// deskPayload: GST clients and the month's GSTR-1 / GSTR-3B status.
func (a *App) deskPayload(month string, allow func(string) bool, by string) map[string]any {
	if !validMonth(month) {
		month = time.Now().AddDate(0, -1, 0).Format("2006-01")
	}
	mt, _ := time.Parse("2006-01", month)
	period := mt.Format("Jan 2006")
	nx := mt.AddDate(0, 1, 0)
	due1, due3 := nx.AddDate(0, 0, 10).Format("2006-01-02"), nx.AddDate(0, 0, 19).Format("2006-01-02")

	a.st.mu.RLock()
	var clients []deskClient
	var filings []deskFiling
	var ids []string
	for id, c := range a.st.Clients {
		if allow(id) && c.GSTIN != "" {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return a.st.Clients[ids[i]].Name < a.st.Clients[ids[j]].Name })
	for _, id := range ids {
		c := a.st.Clients[id]
		addr := strings.Join(nonEmpty(c.Addr.Addr1, c.Addr.Addr2, c.Addr.City, c.Addr.District, a.st.stateName(c.Addr.StateCode), c.Addr.Pin), ", ")
		sch := "Monthly"
		if c.Composition {
			sch = "Composition"
		}
		clients = append(clients, deskClient{Name: c.Name, LegalName: c.LegalName, GSTIN: c.GSTIN, PAN: c.PAN, Type: panType(c.PAN), GSTScheme: sch,
			Phone: c.Phone, Email: c.Email, Address: addr, FileNo: c.Code})
		if c.Composition {
			continue // composition clients file CMP-08 / GSTR-4, not GSTR-1 / 3B
		}
		// the month's documents
		docs, inv := 0, 0
		var taxable float64
		for _, v := range a.st.Vouchers {
			if v.ClientID != id || v.Status == "cancelled" || !strings.HasPrefix(v.Date, month) {
				continue
			}
			switch v.Type {
			case "INV", "CN", "DN":
				docs++
				if v.Type == "INV" {
					inv++
				}
				if v.Type == "CN" {
					taxable -= v.Totals.Taxable
				} else {
					taxable += v.Totals.Taxable
				}
			case "PUR":
				docs++
			}
		}
		wk := a.st.GstWork[id+"|"+month]
		if docs == 0 && wk == nil {
			continue // nothing in the app for this month – leave the Desk as it is
		}
		f1 := deskFiling{GSTIN: c.GSTIN, Type: "GSTR-1", Period: period, Due: due1, Status: "In progress",
			Notes: fmt.Sprintf("Mukundha Billing: %d invoice(s), %d document(s), net taxable Rs %s.", inv, docs, inrFmt(taxable))}
		f3 := deskFiling{GSTIN: c.GSTIN, Type: "GSTR-3B", Period: period, Due: due3, Status: "In progress", Notes: "Mukundha Billing: documents entered."}
		if c.GstAbstract {
			wkc, _ := a.st.gstWork(id, month)
			x := a.st.computeAbstract(c, wkc)
			f3.Notes = fmt.Sprintf("Mukundha Billing: output tax Rs %s, ITC available Rs %s, cash payable Rs %s (challan PMT-06 Rs %s), ITC c/f Rs %s.",
				inrFmt(x.NetOut.sum()+x.RCM.Tax.sum()), inrFmt(x.ITCTotal.sum()), inrFmt(x.CashPayable.sum()), inrFmt(x.Deposit.sum()), inrFmt(x.ClosingITC.sum()))
			if wk != nil && wk.Saved {
				f3.Status = "Ready for review"
			}
		}
		if wk != nil && wk.Gstr1Filed != "" {
			f1.Status, f1.FiledOn = "Filed", wk.Gstr1Filed
		}
		if wk != nil && wk.Gstr3bFiled != "" {
			f3.Status, f3.FiledOn = "Filed", wk.Gstr3bFiled
		}
		filings = append(filings, f1, f3)
	}
	a.st.mu.RUnlock()

	return map[string]any{"format": "mukundha-billing/desk-sync", "version": 1, "generated": time.Now().Format(time.RFC3339), "by": by,
		"month": month, "period": period, "clients": clients, "filings": filings}
}

func nonEmpty(xs ...string) []string {
	var o []string
	for _, x := range xs {
		if x = strings.TrimSpace(x); x != "" {
			o = append(o, x)
		}
	}
	return o
}

func (s *Store) stateName(code string) string {
	for _, x := range s.States {
		if x.Code == code {
			return x.Name
		}
	}
	return ""
}
