package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Column aliases accepted in uploaded Excel / CSV files (header row, any order, case-insensitive).
var importCols = map[string]map[string][]string{
	"clients": {
		"code": {"code", "clientcode", "fileno", "fileno."}, "name": {"name", "tradename", "clientname"}, "legalName": {"legalname"},
		"scheme": {"gstscheme", "scheme"},
		"gstin":  {"gstin", "gstno", "gstnumber"}, "addr1": {"address1", "addr1", "address"}, "addr2": {"address2", "addr2"},
		"city": {"city", "place", "town"}, "district": {"district", "districtname"}, "state": {"state", "statename", "statecode"},
		"pin": {"pin", "pincode", "postalcode"}, "phone": {"phone", "mobile"}, "email": {"email", "emailid"},
		"aato": {"aatoabove5cr", "turnoverabove5cr", "above5cr"}, "einv": {"einvoice", "einvoiceapplicable"},
		"prefix": {"invoiceprefix", "prefix"},
	},
	"parties": {
		"name": {"name", "partyname", "customername", "suppliername", "ledgername"}, "legalName": {"legalname"},
		"gstin": {"gstin", "gstno", "gstnumber", "gstinuin"}, "addr1": {"address1", "addr1", "address"}, "addr2": {"address2", "addr2"},
		"city": {"city", "place", "town"}, "district": {"district", "districtname"}, "state": {"state", "statename", "statecode"},
		"pin": {"pin", "pincode", "postalcode"}, "phone": {"phone", "mobile"}, "email": {"email", "emailid"},
		"kind": {"type", "kind", "partytype"}, "creditDays": {"creditdays"}, "tally": {"tallyledger", "tallyledgername"},
	},
	"items": {
		"name": {"name", "itemname", "description", "productname"}, "detail": {"detail", "model", "details"},
		"hsn": {"hsn", "hsncode", "sac", "hsnsac"}, "service": {"service", "isservice", "goodsservice"},
		"uqc": {"uqc", "unit", "uom"}, "rate": {"rate", "price", "salerate"}, "gst": {"gstrate", "gst", "taxrate", "gstpercent"},
		"cess": {"cessrate", "cess"}, "part": {"partno", "partnumber"},
	},
	"pincodes": {
		"pin": {"pincode", "pin", "postalcode"}, "district": {"district", "districtname"}, "state": {"statename", "state"},
		"office": {"officename", "office", "postoffice"},
	},
	"districts": {"district": {"district", "districtname", "name"}, "state": {"statename", "state", "statecode"}},
	"hsn":       {"code": {"hsn", "hsncode", "code", "sac", "hsnsac"}, "desc": {"description", "desc", "goods"}, "rate": {"rate", "gstrate", "gst"}, "uqc": {"uqc", "unit"}},
	"states": {
		"code": {"code", "statecode", "gststatecode"}, "name": {"name", "statename", "state"}, "ut": {"ut", "utgst", "unionterritory"},
		"ewb": {"ewbintra", "ewaybillthreshold", "ewbthreshold", "intrastatethreshold"}, "abbr": {"abbr", "abbreviation", "vehicleprefix"},
	},
}

func normHead(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func yes(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "y" || s == "yes" || s == "true" || s == "1" || s == "service" || s == "s"
}

func num(s string) float64 {
	s = strings.NewReplacer(",", "", "%", "", "₹", "", " ", "").Replace(s)
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

func (a *App) importData(w http.ResponseWriter, r *http.Request, u *User) {
	kind := r.PathValue("kind")
	cols, ok := importCols[kind]
	if !ok {
		fail(w, 404, "Unknown list.")
		return
	}
	if u.Role != "admin" && kind != "parties" && kind != "items" {
		fail(w, 403, "Only the admin can upload this list.")
		return
	}
	var data []byte
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
		f, _, err := r.FormFile("file")
		if err != nil {
			fail(w, 400, "Attach an Excel (.xlsx) or CSV file.")
			return
		}
		data, _ = io.ReadAll(f)
	} else {
		data, _ = io.ReadAll(io.LimitReader(r.Body, 64<<20))
	}
	rows, err := readTable(data)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	// find header row (first row matching at least 2 known columns)
	hdr := -1
	idx := map[string]int{}
	for i := 0; i < len(rows) && i < 10 && hdr < 0; i++ {
		m := map[string]int{}
		for c, h := range rows[i] {
			n := normHead(h)
			for key, al := range cols {
				for _, x := range al {
					if n == x {
						if _, dup := m[key]; !dup {
							m[key] = c
						}
					}
				}
			}
		}
		if len(m) >= 2 || (len(m) == 1 && len(cols) <= 2) {
			hdr, idx = i, m
		}
	}
	if hdr < 0 {
		fail(w, 400, "Could not find the header row. Download the template to see the expected column names.")
		return
	}
	get := func(row []string, key string) string {
		if c, ok := idx[key]; ok && c < len(row) {
			return strings.TrimSpace(row[c])
		}
		return ""
	}
	cid := r.URL.Query().Get("client")
	mode := r.URL.Query().Get("mode") // "replace" for masters
	if r.PathValue("kind") == "clients" && u.Role != "admin" {
		fail(w, 403, "Only an admin can import clients.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	added, updated, skipped := 0, 0, 0
	var problems []string
	note := func(line int, msg string) {
		skipped++
		if len(problems) < 40 {
			problems = append(problems, fmt.Sprintf("Row %d: %s", line, msg))
		}
	}
	stateOf := func(s string) string {
		if len(s) == 2 && s[0] >= '0' && s[0] <= '9' {
			return s
		}
		if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
			return "0" + s
		}
		return a.st.stateByName(s)
	}
	body := rows[hdr+1:]
	switch kind {
	case "pincodes":
		if mode == "replace" {
			a.st.Pins = map[string]*Pin{}
		}
		for i, row := range body {
			p := strings.TrimSpace(get(row, "pin"))
			if p == "" {
				continue
			}
			if !rePin.MatchString(p) {
				note(hdr+i+2, "PIN "+p+" is not 6 digits")
				continue
			}
			sc := stateOf(get(row, "state"))
			if sc == "" {
				note(hdr+i+2, "unknown state '"+get(row, "state")+"'")
				continue
			}
			d := titleCase(get(row, "district"))
			if old := a.st.Pins[p]; old != nil {
				if old.District != d || old.StateCode != sc {
					old.District, old.StateCode = d, sc
					updated++
				}
				continue
			}
			a.st.Pins[p] = &Pin{Pin: p, District: d, StateCode: sc, Office: get(row, "office")}
			added++
		}
		a.st.persist("pincodes")
	case "districts":
		if mode == "replace" {
			a.st.Districts = nil
		}
		have := map[string]bool{}
		for _, d := range a.st.Districts {
			have[d.StateCode+"|"+strings.ToUpper(d.Name)] = true
		}
		for i, row := range body {
			d := titleCase(get(row, "district"))
			sc := stateOf(get(row, "state"))
			if d == "" {
				continue
			}
			if sc == "" {
				note(hdr+i+2, "unknown state '"+get(row, "state")+"'")
				continue
			}
			if have[sc+"|"+strings.ToUpper(d)] {
				skipped++
				continue
			}
			have[sc+"|"+strings.ToUpper(d)] = true
			a.st.Districts = append(a.st.Districts, &District{Name: d, StateCode: sc})
			added++
		}
		a.st.persist("districts")
	case "hsn":
		if mode == "replace" {
			a.st.HSNs = map[string]*HSN{}
		}
		for i, row := range body {
			c := strings.ReplaceAll(get(row, "code"), " ", "")
			if c == "" {
				continue
			}
			if !reHSN.MatchString(c) {
				note(hdr+i+2, "HSN "+c+" must be 4, 6 or 8 digits")
				continue
			}
			rt := -1.0
			if s := get(row, "rate"); s != "" {
				rt = num(s)
			}
			if a.st.HSNs[c] != nil {
				updated++
			} else {
				added++
			}
			a.st.HSNs[c] = &HSN{Code: c, Desc: get(row, "desc"), Rate: rt, UQC: strings.ToUpper(get(row, "uqc"))}
		}
		a.st.persist("hsn")
	case "states":
		sm := a.st.stateMap()
		for i, row := range body {
			code := get(row, "code")
			if len(code) == 1 {
				code = "0" + code
			}
			if len(code) != 2 {
				note(hdr+i+2, "state code must be 2 digits")
				continue
			}
			s := sm[code]
			if s == nil {
				s = &State{Code: code, Active: true, EwbIntra: 50000}
				a.st.States = append(a.st.States, s)
				sm[code] = s
				added++
			} else {
				updated++
			}
			if n := get(row, "name"); n != "" {
				s.Name = n
			}
			if _, ok := idx["ut"]; ok {
				s.UT = yes(get(row, "ut"))
			}
			if v := get(row, "ewb"); v != "" {
				s.EwbIntra = num(v)
			}
			if v := get(row, "abbr"); v != "" {
				s.Abbr = strings.ToUpper(v)
			}
		}
		sort.Slice(a.st.States, func(i, j int) bool { return a.st.States[i].Code < a.st.States[j].Code })
		a.st.persist("states")
	case "clients":
		for i, row := range body {
			name := get(row, "name")
			if name == "" {
				continue
			}
			g := strings.ToUpper(get(row, "gstin"))
			if sch := strings.ToLower(get(row, "scheme")); g == "" && (sch == "none" || sch == "") && idx["scheme"] > 0 {
				continue // Tax Practice Desk export: client without GST (ITR only) – not needed for billing
			}
			var c *Client
			for _, x := range a.st.Clients {
				if (g != "" && x.GSTIN == g) || (g == "" && strings.EqualFold(x.Name, name)) {
					c = x
				}
			}
			isNew := c == nil
			if isNew {
				c = &Client{ID: rid(8), Created: now(), Active: true, Series: map[string]*Series{}}
			}
			if g != "" {
				if chk := checkGSTIN(g, a.st.stateMap()); !chk.Valid {
					note(hdr+i+2, name+": "+strings.Join(chk.Errors, "; "))
					continue
				}
				c.GSTIN, c.PAN = g, g[2:12]
			}
			if isNew || c.Name == "" { // an existing client keeps the name used on its invoices
				c.Name = name
			}
			if strings.EqualFold(get(row, "scheme"), "composition") {
				c.Composition = true
			}
			if c.Addr.Pin == "" && get(row, "pin") == "" { // one-line address (Desk): pick the PIN code out of it
				if m := rePin6.FindString(get(row, "addr1")); m != "" {
					c.Addr.Pin = m
				}
			}
			setIf(&c.Code, get(row, "code"))
			setIf(&c.LegalName, get(row, "legalName"))
			fillAddr(&c.Addr, row, get, stateOf)
			setIf(&c.Phone, get(row, "phone"))
			setIf(&c.Email, get(row, "email"))
			if v := get(row, "aato"); v != "" {
				c.AATOAbove5Cr = yes(v)
			}
			if v := get(row, "einv"); v != "" {
				c.EInvoice = yes(v)
			}
			if v := get(row, "prefix"); v != "" {
				c.Series["INV"] = &Series{Prefix: v, Start: 1}
			}
			a.st.Clients[c.ID] = c
			if isNew {
				added++
			} else {
				updated++
			}
		}
		a.st.persist("clients")
	case "parties":
		if a.st.Clients[cid] == nil {
			fail(w, 400, "Select a client first.")
			return
		}
		for i, row := range body {
			name := get(row, "name")
			if name == "" {
				continue
			}
			g := strings.ToUpper(get(row, "gstin"))
			var p *Party
			for _, x := range a.st.Parties {
				if x.ClientID == cid && strings.EqualFold(x.Name, name) && (g == "" || x.GSTIN == g || x.GSTIN == "") {
					p = x
				}
			}
			isNew := p == nil
			if isNew {
				p = &Party{ClientID: cid}
			}
			p.Name, p.GSTIN = name, g
			setIf(&p.LegalName, get(row, "legalName"))
			fillAddr(&p.Addr, row, get, stateOf)
			setIf(&p.Phone, get(row, "phone"))
			setIf(&p.Email, get(row, "email"))
			setIf(&p.Kind, titleCase(get(row, "kind")))
			setIf(&p.TallyLedger, get(row, "tally"))
			if v := get(row, "creditDays"); v != "" {
				p.CreditDays = int(num(v))
			}
			if err := a.st.putParty(p); err != nil {
				note(hdr+i+2, err.Error())
				continue
			}
			if isNew {
				added++
			} else {
				updated++
			}
		}
		a.st.persist("parties")
	case "items":
		if a.st.Clients[cid] == nil {
			fail(w, 400, "Select a client first.")
			return
		}
		for i, row := range body {
			name := get(row, "name")
			if name == "" {
				continue
			}
			var it *Item
			for _, x := range a.st.Items {
				if x.ClientID == cid && strings.EqualFold(x.Name, name) {
					it = x
				}
			}
			isNew := it == nil
			if isNew {
				it = &Item{ClientID: cid, Active: true}
			}
			it.Name = name
			setIf(&it.Detail, get(row, "detail"))
			setIf(&it.HSN, strings.ReplaceAll(get(row, "hsn"), " ", ""))
			if v := get(row, "service"); v != "" {
				it.IsService = yes(v)
			} else if strings.HasPrefix(it.HSN, "99") {
				it.IsService = true
			}
			setIf(&it.UQC, get(row, "uqc"))
			if v := get(row, "rate"); v != "" {
				it.Rate = num(v)
			}
			if v := get(row, "gst"); v != "" {
				it.GSTRate = num(v)
			}
			if v := get(row, "cess"); v != "" {
				it.CessRate = num(v)
			}
			setIf(&it.PartNo, get(row, "part"))
			if err := a.st.putItem(it); err != nil {
				note(hdr+i+2, err.Error())
				continue
			}
			if isNew {
				added++
			} else {
				updated++
			}
		}
		a.st.persist("items")
	}
	jsonOut(w, 200, map[string]any{"added": added, "updated": updated, "skipped": skipped, "problems": problems})
}

func setIf(dst *string, v string) {
	if v != "" {
		*dst = v
	}
}

func fillAddr(ad *Address, row []string, get func([]string, string) string, stateOf func(string) string) {
	setIf(&ad.Addr1, get(row, "addr1"))
	setIf(&ad.Addr2, get(row, "addr2"))
	setIf(&ad.City, get(row, "city"))
	setIf(&ad.District, titleCase(get(row, "district")))
	if s := get(row, "state"); s != "" {
		ad.StateCode = stateOf(s)
	}
	setIf(&ad.Pin, get(row, "pin"))
}

func titleCase(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.ToUpper(s) != s {
		return s
	}
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

var templates = map[string]Sheet{
	"clients":   {Name: "Clients", Header: []string{"Code", "Trade Name", "Legal Name", "GSTIN", "Address 1", "Address 2", "City", "District", "State", "PIN Code", "Phone", "Email", "AATO Above 5Cr", "E-Invoice", "Invoice Prefix"}, Rows: [][]any{{"PAS", "PROVENT AIRCOOL SYSTEMS", "", "33GHYPA5652R1ZF", "97B/7, Kayidhey Millath Salai", "Ward 19, Palakkarai", "Tiruchirappalli", "Tiruchirappalli", "Tamil Nadu", "620001", "", "proventaircoolsystems@gmail.com", "No", "No", "PAS/{FY}/"}}},
	"parties":   {Name: "Parties", Header: []string{"Party Name", "Legal Name", "GSTIN", "Address 1", "Address 2", "City", "District", "State", "PIN Code", "Phone", "Email", "Type", "Credit Days", "Tally Ledger"}, Rows: [][]any{{"Kayzan Aircon Solutions Private Limited", "", "09AAICK8120C1ZP", "157, Prakash Industrial Estate", "Sahibabad", "Ghaziabad", "Ghaziabad", "Uttar Pradesh", "201005", "", "", "Customer", 30, ""}}},
	"items":     {Name: "Items", Header: []string{"Item Name", "Detail", "HSN", "Service", "UQC", "Rate", "GST Rate", "Cess Rate", "Part No"}, Rows: [][]any{{"Supply & Commissioning of Chiller", "Model: YVAG033", "84159000", "No", "NOS", 500000.0, 18.0, 0.0, ""}}},
	"pincodes":  {Name: "PIN Codes", Header: []string{"Pincode", "District", "StateName", "OfficeName"}, Rows: [][]any{{"620001", "Tiruchirappalli", "Tamil Nadu", "Tiruchirappalli H.O"}}},
	"districts": {Name: "Districts", Header: []string{"District", "State"}, Rows: [][]any{{"Tiruchirappalli", "Tamil Nadu"}}},
	"hsn":       {Name: "HSN", Header: []string{"HSN", "Description", "GST Rate", "UQC"}, Rows: [][]any{{"84159000", "Parts of air-conditioning machines", 18.0, "NOS"}}},
	"states":    {Name: "States", Header: []string{"State Code", "State Name", "UT", "EWB Intra Threshold", "Abbreviation"}},
	// Bills: imported through "Import from other software" (one row per item; rows with the same number form one bill)
	"sales": {Name: "Sales", Header: []string{"Document Type", "Invoice No", "Invoice Date", "Party Name", "Party GSTIN", "Place of Supply", "Supply Type", "Reverse Charge", "Item Name", "HSN/SAC", "Quantity", "Unit", "Rate", "Discount", "GST Rate", "Taxable Value", "IGST", "CGST", "SGST", "Cess Amount", "Total Amount", "Original Invoice No", "Original Invoice Date", "Reason", "E-way Bill No", "IRN", "Ack No", "Ack Date"},
		Rows: [][]any{
			{"Invoice", "INV/26-27/1", "05-09-2026", "DEEPALAKSHMI TRADERS", "33CPBPP6952E1ZW", "33-Tamil Nadu", "Regular", "N", "WASTE PLASTIC SCRAP", "39159042", 1000.0, "KGS", 15.0, 0.0, 18.0, 15000.0, 0.0, 1350.0, 1350.0, 0.0, 17700.0, "", "", "", "", "", "", ""},
			{"Invoice", "INV/26-27/1", "05-09-2026", "DEEPALAKSHMI TRADERS", "33CPBPP6952E1ZW", "33-Tamil Nadu", "Regular", "N", "HDPE GRANULES", "39012000", 200.0, "KGS", 80.0, 0.0, 18.0, 16000.0, 0.0, 1440.0, 1440.0, 0.0, 18880.0, "", "", "", "", "", "", ""},
			{"Invoice", "INV/26-27/2", "08-09-2026", "SEZ UNIT ONE", "33AAACS1234A1Z9", "33-Tamil Nadu", "SEZ without payment", "N", "HDPE GRANULES", "39012000", 100.0, "KGS", 80.0, 0.0, 18.0, 8000.0, 0.0, 0.0, 0.0, 0.0, 8000.0, "", "", "", "", "", "", ""},
			{"Credit Note", "CN/26-27/1", "20-09-2026", "DEEPALAKSHMI TRADERS", "33CPBPP6952E1ZW", "33-Tamil Nadu", "Regular", "N", "WASTE PLASTIC SCRAP", "39159042", 50.0, "KGS", 15.0, 0.0, 18.0, 750.0, 0.0, 67.5, 67.5, 0.0, 885.0, "INV/26-27/1", "05-09-2026", "Sales return", "", "", "", ""},
			{"Debit Note", "DN/26-27/1", "25-09-2026", "DEEPALAKSHMI TRADERS", "33CPBPP6952E1ZW", "33-Tamil Nadu", "Regular", "N", "HDPE GRANULES", "39012000", 0.0, "KGS", 0.0, 0.0, 18.0, 500.0, 0.0, 45.0, 45.0, 0.0, 590.0, "INV/26-27/1", "05-09-2026", "Price revision", "", "", "", ""}}},
	"purchases": {Name: "Purchases", Header: []string{"Supplier Bill No", "Bill Date", "Supplier Name", "Supplier GSTIN", "Place of Supply", "Reverse Charge", "ITC Eligibility", "Item Name", "HSN/SAC", "Quantity", "Unit", "Rate", "Discount", "GST Rate", "Taxable Value", "IGST", "CGST", "SGST", "Cess Amount", "Total Amount"},
		Rows: [][]any{
			{"SB-4521", "03-09-2026", "KAVERI POLYMERS", "33AAACK1234L1ZU", "33-Tamil Nadu", "N", "Inputs", "HDPE GRANULES", "39012000", 500.0, "KGS", 70.0, 0.0, 18.0, 35000.0, 0.0, 3150.0, 3150.0, 0.0, 41300.0},
			{"GTA-77", "10-09-2026", "SRI MURUGAN TRANSPORT", "33ABCPM1234D1ZE", "33-Tamil Nadu", "Y", "Input services", "Freight (GTA)", "996511", 1.0, "OTH", 12000.0, 0.0, 5.0, 12000.0, 0.0, 300.0, 300.0, 0.0, 12000.0},
			{"MC-12", "15-09-2026", "LAKSHMI MACHINES", "29AAACL5678E1Z9", "33-Tamil Nadu", "N", "Capital goods", "Extruder machine", "84771000", 1.0, "NOS", 250000.0, 0.0, 18.0, 250000.0, 45000.0, 0.0, 0.0, 0.0, 295000.0}}},
	"receipts": {Name: "Receipts", Header: []string{"Receipt No", "Receipt Date", "Party Name", "Party GSTIN", "Amount Received", "Mode", "Cheque / UTR No", "Against Invoice No", "Narration"},
		Rows: [][]any{{"RCT/26-27/1", "15-09-2026", "DEEPALAKSHMI TRADERS", "33CPBPP6952E1ZW", 36580.0, "NEFT", "UTR2026091512345", "INV/26-27/1", "Full payment"},
			{"", "16-09-2026", "RAMESH STORES", "", 2000.0, "Cash", "", "", "Advance – number given on import"}}},
	"payments": {Name: "Payments", Header: []string{"Payment No", "Payment Date", "Supplier Name", "Supplier GSTIN", "Amount Paid", "Mode", "Cheque / UTR No", "Against Bill No", "Narration"},
		Rows: [][]any{{"PAY/26-27/1", "20-09-2026", "KAVERI POLYMERS", "33AAACK1234L1ZU", 41300.0, "Cheque", "004512", "SB-4521", "Bill SB-4521"}}},
}

func (a *App) template(w http.ResponseWriter, r *http.Request, u *User) {
	kind := r.PathValue("kind")
	t, ok := templates[kind]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var buf bytes.Buffer
	writeXLSX(&buf, []Sheet{t})
	sendFile(w, "template-"+kind+".xlsx", buf.Bytes())
}

func (a *App) exportMaster(w http.ResponseWriter, r *http.Request, u *User) {
	kind := r.PathValue("kind")
	cid := r.URL.Query().Get("client")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	sm := a.st.stateMap()
	sn := func(c string) string {
		if s := sm[c]; s != nil {
			return s.Name
		}
		return c
	}
	sh := templates[kind]
	sh.Rows = nil
	switch kind {
	case "clients":
		for _, c := range a.st.Clients {
			if !u.canClient(c.ID) {
				continue
			}
			pre := ""
			if s := c.Series["INV"]; s != nil {
				pre = s.Prefix
			}
			sh.Rows = append(sh.Rows, []any{c.Code, c.Name, c.LegalName, c.GSTIN, c.Addr.Addr1, c.Addr.Addr2, c.Addr.City, c.Addr.District, sn(c.Addr.StateCode), c.Addr.Pin, c.Phone, c.Email, yn(c.AATOAbove5Cr), yn(c.EInvoice), pre})
		}
	case "parties":
		for _, p := range a.st.Parties {
			if p.ClientID == cid {
				sh.Rows = append(sh.Rows, []any{p.Name, p.LegalName, p.GSTIN, p.Addr.Addr1, p.Addr.Addr2, p.Addr.City, p.Addr.District, sn(p.Addr.StateCode), p.Addr.Pin, p.Phone, p.Email, p.Kind, p.CreditDays, p.TallyLedger})
			}
		}
	case "items":
		for _, it := range a.st.Items {
			if it.ClientID == cid {
				sh.Rows = append(sh.Rows, []any{it.Name, it.Detail, it.HSN, yn(it.IsService), it.UQC, it.Rate, it.GSTRate, it.CessRate, it.PartNo})
			}
		}
	case "pincodes":
		for _, k := range sortedKeys(a.st.Pins) {
			p := a.st.Pins[k]
			sh.Rows = append(sh.Rows, []any{p.Pin, p.District, sn(p.StateCode), p.Office})
		}
	case "districts":
		for _, d := range a.st.Districts {
			sh.Rows = append(sh.Rows, []any{d.Name, sn(d.StateCode)})
		}
	case "hsn":
		for _, k := range sortedKeys(a.st.HSNs) {
			h := a.st.HSNs[k]
			var rt any = h.Rate
			if h.Rate < 0 {
				rt = ""
			}
			sh.Rows = append(sh.Rows, []any{h.Code, h.Desc, rt, h.UQC})
		}
	case "states":
		for _, s := range a.st.States {
			sh.Rows = append(sh.Rows, []any{s.Code, s.Name, yn(s.UT), s.EwbIntra, s.Abbr})
		}
	default:
		http.NotFound(w, r)
		return
	}
	var buf bytes.Buffer
	writeXLSX(&buf, []Sheet{sh})
	sendFile(w, kind+".xlsx", buf.Bytes())
}

func yn(b bool) string {
	if b {
		return "Yes"
	}
	return "No"
}

func sendFile(w http.ResponseWriter, name string, b []byte) {
	ct := "application/octet-stream"
	switch {
	case strings.HasSuffix(name, ".xlsx"):
		ct = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case strings.HasSuffix(name, ".json"):
		ct = "application/json"
	case strings.HasSuffix(name, ".xml"):
		ct = "application/xml"
	case strings.HasSuffix(strings.ToLower(name), ".pdf"):
		ct = "application/pdf"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.NewReplacer(`"`, "", "/", "-", "\\", "-").Replace(name)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

var rePin6 = regexp.MustCompile(`\b[1-9][0-9]{5}\b`)
