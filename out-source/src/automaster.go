package main

// Masters kept up to date from the vouchers (1.8.3): when a voucher is saved,
//   - a party (bill-to) that is not in Customers & Suppliers is added; blanks of an existing party
//     (GSTIN, address, phone …) are filled from the voucher;
//   - the transporter (e-way bill part) is added as a party of type "Transporter";
//   - an item that is not in Items / HSN is added (unless the client requires picking from the master);
//     for an existing item the last rate (sales rate from sales documents, purchase rate from purchases),
//     the HSN / SAC, GST rate and unit are updated to what was used.

import (
	"fmt"
	"strings"
)

func normName(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

// autoMasters: caller holds the write lock. Returns what was added / updated, and which masters changed.
func (a *App) autoMasters(v *Voucher, c *Client) (msgs []string, parties, items bool) {
	if !isGoodsVoucher(v.Type) {
		return
	}
	pur := v.Type == "PUR"
	// ---- party
	if name := strings.TrimSpace(v.BillTo.Name); name != "" {
		var p *Party
		if x := a.st.Parties[v.PartyID]; x != nil && x.ClientID == c.ID {
			p = x
		}
		g := strings.ToUpper(strings.TrimSpace(v.BillTo.GSTIN))
		if p == nil {
			for _, x := range a.st.Parties {
				if x.ClientID != c.ID {
					continue
				}
				if g != "" && x.GSTIN == g || g == "" && x.GSTIN == "" && normName(x.Name) == normName(name) {
					p = x
					break
				}
			}
		}
		kind := map[bool]string{true: "Supplier", false: "Customer"}[pur]
		if p == nil {
			np := &Party{ClientID: c.ID, Name: name, LegalName: v.BillTo.LegalName, GSTIN: g, Kind: kind, Addr: v.BillTo, Phone: v.BillTo.Phone, Email: v.BillTo.Email}
			if err := a.st.putParty(np); err == nil {
				p = np
				msgs = append(msgs, map[bool]string{true: "supplier", false: "customer"}[pur]+" "+name+" added to Customers & Suppliers")
				parties = true
			} else {
				msgs = append(msgs, "party not added: "+err.Error())
			}
		} else {
			var upd []string
			fill := func(dst *string, src, what string) {
				if strings.TrimSpace(*dst) == "" && strings.TrimSpace(src) != "" {
					*dst = strings.TrimSpace(src)
					upd = append(upd, what)
				}
			}
			if p.GSTIN == "" && g != "" {
				if gc := checkGSTIN(g, a.st.stateMap()); gc.Valid {
					p.GSTIN, p.Addr.GSTIN = g, g
					if p.RegType == "" || p.RegType == "Unregistered" {
						p.RegType = "Regular"
					}
					upd = append(upd, "GSTIN")
				}
			}
			fill(&p.LegalName, v.BillTo.LegalName, "legal name")
			fill(&p.Addr.Addr1, v.BillTo.Addr1, "address")
			fill(&p.Addr.Addr2, v.BillTo.Addr2, "")
			fill(&p.Addr.City, v.BillTo.City, "city")
			fill(&p.Addr.District, v.BillTo.District, "")
			fill(&p.Addr.StateCode, v.BillTo.StateCode, "state")
			fill(&p.Addr.Pin, v.BillTo.Pin, "PIN")
			fill(&p.Phone, v.BillTo.Phone, "phone")
			fill(&p.Email, v.BillTo.Email, "email")
			if p.Kind == "Customer" && pur || p.Kind == "Supplier" && !pur {
				p.Kind = "Both"
				parties = true
				msgs = append(msgs, p.Name+" is now Customer & Supplier")
			}
			var shown []string
			for _, x := range upd {
				if x != "" {
					shown = append(shown, x)
				}
			}
			if len(upd) > 0 {
				parties = true
				if len(shown) > 0 {
					msgs = append(msgs, p.Name+": "+strings.Join(shown, ", ")+" filled from this voucher")
				}
			}
		}
		if p != nil {
			v.PartyID = p.ID
		}
	}
	// ---- transporter
	if tn, tid := strings.TrimSpace(v.Transport.TransporterName), strings.ToUpper(strings.TrimSpace(v.Transport.TransporterID)); tn != "" || tid != "" {
		var t *Party
		for _, x := range a.st.Parties {
			if x.ClientID != c.ID {
				continue
			}
			if tid != "" && (x.TransID == tid || x.GSTIN == tid) || tid == "" && x.Kind == "Transporter" && normName(x.Name) == normName(tn) {
				t = x
				break
			}
		}
		if t == nil && tn != "" {
			nt := &Party{ClientID: c.ID, Name: tn, Kind: "Transporter", TransID: tid}
			if len(tid) == 15 {
				if gc := checkGSTIN(tid, a.st.stateMap()); gc.Valid {
					nt.GSTIN = tid
				}
			}
			if err := a.st.putParty(nt); err == nil {
				msgs = append(msgs, "transporter "+tn+" added")
				parties = true
			}
		} else if t != nil {
			if t.TransID == "" && tid != "" {
				t.TransID = tid
				parties = true
			}
			if v.Transport.TransporterName == "" {
				v.Transport.TransporterName = t.Name
			}
		}
	}
	// ---- items
	if c.ItemsFromMaster {
		return
	}
	byName := map[string]*Item{}
	for _, it := range a.st.Items {
		if it.ClientID == c.ID {
			byName[normName(it.Name)] = it
		}
	}
	var added, rated, hsned []string
	for _, l := range v.Lines {
		if strings.TrimSpace(l.Desc) == "" {
			continue
		}
		it := a.st.Items[l.ItemID]
		if it == nil || it.ClientID != c.ID {
			it = byName[normName(l.Desc)]
		}
		if it == nil {
			ni := &Item{ClientID: c.ID, Name: strings.TrimSpace(l.Desc), Detail: l.Detail, HSN: l.HSN, IsService: l.IsService, UQC: l.UQC, GSTRate: l.GSTRate, CessRate: l.CessRate, PartNo: l.PartNo}
			if pur {
				ni.PurRate = l.Rate
			} else {
				ni.Rate = l.Rate
			}
			if err := a.st.putItem(ni); err != nil {
				ni.HSN = "" // keep the item even when the HSN typed is not valid
				if a.st.putItem(ni) != nil {
					continue
				}
			}
			byName[normName(ni.Name)] = ni
			l.ItemID = ni.ID
			added = append(added, ni.Name)
			continue
		}
		l.ItemID = it.ID
		changed := false
		if l.Rate > 0 {
			if pur && it.PurRate != l.Rate {
				it.PurRate, changed = l.Rate, true
				rated = append(rated, it.Name)
			} else if !pur && v.Type != "CN" && v.Type != "DN" && it.Rate != l.Rate {
				it.Rate, changed = l.Rate, true
				rated = append(rated, it.Name)
			}
		}
		if l.HSN != "" && l.HSN != it.HSN && reHSN.MatchString(l.HSN) {
			it.HSN, it.IsService, changed = l.HSN, l.IsService, true
			hsned = append(hsned, it.Name)
		}
		if l.GSTRate != it.GSTRate && l.HSN != "" {
			it.GSTRate, changed = l.GSTRate, true
		}
		if it.UQC == "" && l.UQC != "" {
			it.UQC, changed = l.UQC, true
		}
		if changed {
			items = true
		}
	}
	if len(added) > 0 {
		items = true
		msgs = append(msgs, fmt.Sprintf("%d item(s) added to Items / HSN: %s", len(added), strings.Join(firstN(added, 4), ", ")))
	}
	if len(rated) > 0 {
		msgs = append(msgs, fmt.Sprintf("last %s rate updated: %s", map[bool]string{true: "purchase", false: "sales"}[pur], strings.Join(firstN(rated, 4), ", ")))
	}
	if len(hsned) > 0 {
		msgs = append(msgs, "HSN / GST rate updated: "+strings.Join(firstN(hsned, 4), ", "))
	}
	return
}
