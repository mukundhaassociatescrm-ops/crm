package main

// Refresh vouchers from the masters (1.28.0): after a party's address / GSTIN or an item's name / HSN / unit is
// corrected in the master, bring the change into documents already made.
//
//   POST /api/vouchers/refresh {client, ids[], party, items, tax, apply}
//     apply=false → preview: what would change in each document, and which are skipped and why
//     apply=true  → change them (audited)
//
// Never touched: cancelled documents, documents in a filed / locked period, documents with an IRN
// (the e-invoice is fixed on the IRP), and – for staff – documents the staff rules do not allow editing.
// Tax-changing fields (GST rate, cess rate, place of supply) change only when "tax" is ticked.

import (
	"fmt"
	"math"
	"net/http"
	"strings"
)

type vrChange struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	No          string   `json:"no"`
	Date        string   `json:"date"`
	Party       string   `json:"party"`
	Changes     []string `json:"changes"`
	Skip        string   `json:"skip,omitempty"`
	TotalBefore float64  `json:"totalBefore"`
	TotalAfter  float64  `json:"totalAfter"`
	TaxChanged  bool     `json:"taxChanged,omitempty"`
}

func addrText(a Address) string {
	return joinNonEmpty(", ", a.Addr1, a.Addr2, a.City, a.District, a.Pin)
}

func (a *App) refreshVouchers(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client                   string
		IDs                      []string
		Party, Items, Tax, Apply bool
	}
	if readBody(r, &in) != nil || in.Client == "" || len(in.IDs) == 0 {
		fail(w, 400, "Choose the documents.")
		return
	}
	if !in.Party && !in.Items {
		fail(w, 400, "Tick party details and / or item details.")
		return
	}
	if len(in.IDs) > 2000 {
		in.IDs = in.IDs[:2000]
	}
	if !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	if in.Apply {
		a.st.mu.Lock()
		defer a.st.mu.Unlock()
	} else {
		a.st.mu.RLock()
		defer a.st.mu.RUnlock()
	}
	c := a.st.Clients[in.Client]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	parties := map[string]*Party{}
	byGSTIN := map[string]*Party{}
	byName := map[string]*Party{}
	for _, p := range a.st.Parties {
		if p.ClientID != c.ID {
			continue
		}
		parties[p.ID] = p
		if p.GSTIN != "" {
			byGSTIN[strings.ToUpper(p.GSTIN)] = p
		}
		byName[strings.ToLower(strings.TrimSpace(p.Name))] = p
	}
	items := map[string]*Item{}
	itemByName := map[string]*Item{}
	for _, it := range a.st.Items {
		if it.ClientID == c.ID {
			items[it.ID] = it
			itemByName[strings.ToLower(strings.TrimSpace(it.Name))] = it
		}
	}
	perm := a.set.sec().Staff
	var out []vrChange
	changed := 0
	for _, id := range in.IDs {
		v0 := a.st.Vouchers[id]
		if v0 == nil || v0.ClientID != c.ID {
			continue
		}
		v := *v0
		v.Lines = make([]*Line, len(v0.Lines)) // copy the lines: the stored document changes only on apply
		for i, l := range v0.Lines {
			cp := *l
			v.Lines[i] = &cp
		}
		ch := vrChange{ID: v.ID, Type: v.Type, No: v.No, Date: v.Date, Party: v.BillTo.Name, TotalBefore: v.Totals.Total}
		switch {
		case v.Status == "cancelled":
			ch.Skip = "cancelled"
		case c.LockUpto != "" && v.Date <= c.LockUpto:
			ch.Skip = "locked period (return filed)"
		case v.filedLock() != "":
			ch.Skip = "return filed for " + fmtMonth(v.FiledIn)
		case v.IRN != "":
			ch.Skip = "e-invoice (IRN) issued – details are fixed on the IRP"
		case u.Role != "admin" && !perm.EditOthers && v.CreatedBy != u.Name:
			ch.Skip = "made by " + v.CreatedBy + " (staff may edit only their own)"
		case u.Role != "admin" && perm.EditDays > 0 && now()-v.CreatedAt > int64(perm.EditDays)*86400000:
			ch.Skip = fmt.Sprintf("older than %d day(s) – staff edit limit", perm.EditDays)
		}
		taxTouched := false
		if ch.Skip == "" && in.Party {
			p := parties[v.PartyID]
			if p == nil && v.BillTo.GSTIN != "" {
				p = byGSTIN[strings.ToUpper(v.BillTo.GSTIN)]
			}
			if p == nil {
				p = byName[strings.ToLower(strings.TrimSpace(v.BillTo.Name))]
			}
			if p != nil {
				nb := p.Addr
				nb.Name, nb.LegalName, nb.GSTIN = p.Name, p.LegalName, strings.ToUpper(p.GSTIN)
				if nb.Phone == "" {
					nb.Phone = p.Phone
				}
				if nb.Email == "" {
					nb.Email = p.Email
				}
				ob := v.BillTo
				if ob.Name != nb.Name {
					ch.Changes = append(ch.Changes, "Party name: "+ob.Name+" → "+nb.Name)
				}
				if ob.GSTIN != nb.GSTIN {
					ch.Changes = append(ch.Changes, "GSTIN: "+firstNonEmpty(ob.GSTIN, "none")+" → "+firstNonEmpty(nb.GSTIN, "none"))
				}
				if addrText(ob) != addrText(nb) {
					ch.Changes = append(ch.Changes, "Address: "+addrText(nb))
				}
				if ob.LegalName != nb.LegalName && nb.LegalName != "" {
					ch.Changes = append(ch.Changes, "Legal name: "+nb.LegalName)
				}
				if ob.StateCode != nb.StateCode && nb.StateCode != "" {
					if v.Type != "PUR" && v.POS == ob.StateCode {
						if in.Tax {
							v.POS = nb.StateCode
							taxTouched = true
							ch.Changes = append(ch.Changes, "Place of supply: "+ob.StateCode+" → "+nb.StateCode)
						} else {
							ch.Changes = append(ch.Changes, "State changes "+ob.StateCode+" → "+nb.StateCode+" (place of supply kept – tick tax changes to apply)")
						}
					}
				}
				v.BillTo = nb
				if v.PartyID == "" {
					v.PartyID = p.ID
				}
			}
		}
		if ch.Skip == "" && in.Items {
			for i := range v.Lines {
				l := v.Lines[i]
				it := items[l.ItemID]
				if it == nil && l.ItemID == "" {
					it = itemByName[strings.ToLower(strings.TrimSpace(l.Desc))]
				}
				if it == nil {
					continue
				}
				pre := fmt.Sprintf("Line %d: ", i+1)
				if it.Name != "" && l.Desc != it.Name {
					ch.Changes = append(ch.Changes, pre+"name "+l.Desc+" → "+it.Name)
					l.Desc = it.Name
				}
				if it.HSN != "" && l.HSN != it.HSN {
					ch.Changes = append(ch.Changes, pre+"HSN "+firstNonEmpty(l.HSN, "–")+" → "+it.HSN)
					l.HSN = it.HSN
				}
				if it.UQC != "" && l.UQC != it.UQC {
					ch.Changes = append(ch.Changes, pre+"unit "+firstNonEmpty(l.UQC, "–")+" → "+it.UQC)
					l.UQC = it.UQC
				}
				if it.PartNo != "" && l.PartNo != it.PartNo {
					ch.Changes = append(ch.Changes, pre+"part no. → "+it.PartNo)
					l.PartNo = it.PartNo
				}
				if l.IsService != it.IsService {
					ch.Changes = append(ch.Changes, pre+map[bool]string{true: "service", false: "goods"}[it.IsService])
					l.IsService = it.IsService
				}
				if l.GSTRate != it.GSTRate || l.CessRate != it.CessRate {
					if in.Tax {
						ch.Changes = append(ch.Changes, fmt.Sprintf("%sGST %g%% → %g%%", pre, l.GSTRate, it.GSTRate))
						l.GSTRate, l.CessRate = it.GSTRate, it.CessRate
						taxTouched = true
					} else {
						ch.Changes = append(ch.Changes, fmt.Sprintf("%sGST rate in master %g%% (kept %g%% – tick tax changes to apply)", pre, it.GSTRate, l.GSTRate))
					}
				}
				if l.ItemID == "" {
					l.ItemID = it.ID
				}
			}
		}
		if ch.Skip == "" {
			if taxTouched { // amounts are worked out again only when a rate or the place of supply changed
				compute(&v, c)
			}
			ch.TotalAfter = v.Totals.Total
			ch.TaxChanged = math.Abs(v.Totals.Total-ch.TotalBefore) > 0.005
			if in.Apply && len(ch.Changes) > 0 {
				v.UpdatedBy, v.UpdatedAt = u.Name, now()
				nv := v
				a.st.Vouchers[v.ID] = &nv
				changed++
			}
		} else {
			ch.TotalAfter = ch.TotalBefore
		}
		if len(ch.Changes) > 0 || ch.Skip != "" {
			out = append(out, ch)
		}
	}
	if in.Apply && changed > 0 {
		a.st.persist("vouchers")
		a.audit(r, u, "voucher.refresh", c.Name, fmt.Sprintf("%d document(s) refreshed from masters (party %v, items %v, tax %v)", changed, in.Party, in.Items, in.Tax))
	}
	jsonOut(w, 200, map[string]any{"rows": out, "changed": changed, "checked": len(in.IDs)})
}
