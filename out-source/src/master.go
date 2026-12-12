package main

// Master workbook (1.18.0): ONE Excel file for all imports and exports of a client's books –
// Parties (with opening balances), Items (with opening stock), Sales, Credit notes, Debit notes,
// Purchases, Receipts and Payments. The same layout is exported and imported, so a file taken out
// of one client (or another office) can be loaded into another. Drop-downs for state, unit, GST
// rate, party type, mode and ITC type; a "How to fill" sheet; required columns in orange.
// Import goes through the normal import check (preview first, then save).

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

type mwCol struct {
	Key, Head string
	W         float64
	Req       bool
	List      string // Lists sheet column letter
	Calc      bool   // exported only (worked out by the app), ignored when importing
}

var mwListCols = map[string]string{"state": "A", "uqc": "B", "rate": "C", "ptype": "D", "drcr": "E", "gs": "F", "yn": "G", "mode": "H", "itc": "I"}

var mwVoucherSheets = []struct{ Sheet, Type string }{{"Sales", "INV"}, {"Credit notes", "CN"}, {"Debit notes", "DN"}, {"Purchases", "PUR"}, {"Receipts", "RCPT"}, {"Payments", "PYMT"}}

var MasterSheetNames = []string{"Parties", "Items", "Sales", "Credit notes", "Debit notes", "Purchases", "Receipts", "Payments"}

func mwCols(sheet string) []mwCol {
	switch sheet {
	case "Parties":
		return []mwCol{{"name", "Party name", 30, true, "", false}, {"kind", "Type", 12, false, "ptype", false}, {"gstin", "GSTIN", 18, false, "", false},
			{"legal", "Legal name", 26, false, "", false}, {"addr1", "Address 1", 28, false, "", false}, {"addr2", "Address 2", 20, false, "", false},
			{"city", "City", 14, false, "", false}, {"district", "District", 14, false, "", false}, {"state", "State", 16, false, "state", false},
			{"pin", "PIN", 8, false, "", false}, {"phone", "Phone", 13, false, "", false}, {"email", "Email", 22, false, "", false},
			{"credit", "Credit days", 9, false, "", false}, {"opening", "Opening balance", 14, false, "", false}, {"drcr", "Dr/Cr", 6, false, "drcr", false},
			{"tally", "Tally ledger name", 22, false, "", false}}
	case "Items":
		return []mwCol{{"name", "Item name", 30, true, "", false}, {"detail", "Detail / model", 18, false, "", false}, {"hsn", "HSN / SAC", 10, false, "", false},
			{"gs", "Goods / Service", 10, false, "gs", false}, {"uqc", "Unit (UQC)", 9, false, "uqc", false}, {"rate", "Sales rate", 11, false, "", false},
			{"purrate", "Purchase rate", 11, false, "", false}, {"gst", "GST %", 7, false, "rate", false}, {"cess", "Cess %", 7, false, "", false},
			{"part", "Part No", 12, false, "", false}, {"openqty", "Opening qty", 10, false, "", false},
			{"openrate", "Opening rate", 10, false, "", false}, {"group", "Stock group", 16, false, "", false}, {"category", "Category", 14, false, "", false},
			{"mrp", "MRP", 10, false, "", false}, {"reorder", "Re-order level", 10, false, "", false}, {"barcode", "Barcode", 16, false, "", false}}
	case "Receipts", "Payments":
		return []mwCol{{"no", "Voucher No", 14, false, "", false}, {"date", "Date", 11, true, "", false}, {"party", "Party name", 28, true, "", false},
			{"gstin", "Party GSTIN", 18, false, "", false}, {"amount", "Amount", 12, true, "", false}, {"tds", "TDS", 9, false, "", false},
			{"mode", "Mode", 9, false, "mode", false}, {"bank", "Cash / bank ledger", 18, false, "", false}, {"instr", "Cheque / UTR No", 16, false, "", false},
			{"instrdate", "Cheque date", 11, false, "", false}, {"against", "Against bills (No:amount; …)", 30, false, "", false}, {"narr", "Narration", 30, false, "", false}}
	}
	// sales, notes, purchases: one row per item line; voucher columns repeat on every line
	c := []mwCol{{"no", "Voucher No", 14, true, "", false}, {"date", "Date", 11, true, "", false}, {"party", "Party name", 28, true, "", false},
		{"gstin", "Party GSTIN", 18, false, "", false}, {"pos", "Place of supply", 16, false, "state", false}, {"rcm", "Reverse charge", 8, false, "yn", false}}
	switch sheet {
	case "Purchases":
		c = append(c, mwCol{"supinv", "Supplier invoice No", 16, false, "", false}, mwCol{"supdate", "Supplier invoice date", 12, false, "", false}, mwCol{"itc", "ITC type", 14, false, "itc", false})
	case "Credit notes", "Debit notes":
		c = append(c, mwCol{"orig", "Original invoice No", 16, false, "", false}, mwCol{"origdate", "Original invoice date", 12, false, "", false}, mwCol{"reason", "Reason", 18, false, "", false})
	}
	c = append(c, mwCol{"item", "Item / description", 28, true, "", false}, mwCol{"detail", "Detail", 14, false, "", false}, mwCol{"hsn", "HSN / SAC", 10, false, "", false},
		mwCol{"qty", "Qty", 8, false, "", false}, mwCol{"uqc", "Unit", 7, false, "uqc", false}, mwCol{"rate", "Rate", 10, false, "", false},
		mwCol{"disc", "Discount %", 8, false, "", false}, mwCol{"gst", "GST %", 7, false, "rate", false}, mwCol{"cess", "Cess %", 7, false, "", false},
		mwCol{"other", "Other charges (bill)", 11, false, "", false}, mwCol{"narr", "Narration", 24, false, "", false},
		mwCol{"taxable", "Taxable value (calc.)", 13, false, "", true}, mwCol{"igst", "IGST (calc.)", 10, false, "", true}, mwCol{"cgst", "CGST (calc.)", 10, false, "", true},
		mwCol{"sgst", "SGST (calc.)", 10, false, "", true}, mwCol{"cessamt", "Cess (calc.)", 9, false, "", true}, mwCol{"total", "Bill total (calc.)", 13, false, "", true})
	return c
}

func mwSheet(name string, rows [][]any, nLists map[string]int) Sheet {
	cols := mwCols(name)
	sh := Sheet{Name: name, Rows: rows}
	for i, c := range cols {
		sh.Header = append(sh.Header, c.Head)
		sh.Widths = append(sh.Widths, c.W)
		sh.Req = append(sh.Req, c.Req)
		if c.List != "" {
			L := mwListCols[c.List]
			sh.Valid = append(sh.Valid, DV{Col: i, List: fmt.Sprintf("Lists!$%s$2:$%s$%d", L, L, nLists[c.List]+1), Title: c.Head, Prompt: "Choose from the list"})
		}
	}
	return sh
}

func dmyX(d string) string {
	if d == "" {
		return ""
	}
	return ddmmyyyy(d, "-")
}

// masterWorkbook: the sheets for one client. from/to limit the vouchers ("" = all); want = sheet names (nil = all).
func (a *App) masterWorkbook(c *Client, from, to string, want map[string]bool, blank bool) []Sheet {
	st := a.st
	sm := st.stateMap()
	sn := func(code string) string {
		if s := sm[code]; s != nil {
			return s.Name
		}
		return code
	}
	on := func(n string) bool { return want == nil || want[n] }
	// ---- lists
	lists := map[string][]string{"ptype": {"Customer", "Supplier", "Both", "Transporter"}, "drcr": {"Dr", "Cr"}, "gs": {"Goods", "Service"}, "yn": {"No", "Yes"},
		"mode": {"Cash", "Bank", "UPI", "Cheque", "NEFT", "RTGS"}, "itc": {"Inputs", "Capital goods", "Input services", "Ineligible"}}
	for _, s := range st.States {
		lists["state"] = append(lists["state"], s.Name)
	}
	lists["uqc"] = append(lists["uqc"], UQCs...)
	for _, r := range GSTRates {
		lists["rate"] = append(lists["rate"], strconv.FormatFloat(r, 'f', -1, 64))
	}
	n := map[string]int{}
	order := []string{"state", "uqc", "rate", "ptype", "drcr", "gs", "yn", "mode", "itc"}
	maxN := 0
	for _, k := range order {
		n[k] = len(lists[k])
		if n[k] > maxN {
			maxN = n[k]
		}
	}
	ls := Sheet{Name: "Lists", Header: []string{"States", "Units", "GST rates", "Party types", "Dr/Cr", "Goods/Service", "Yes/No", "Modes", "ITC types"}, Hidden: true, NoFilter: true}
	for i := 0; i < maxN; i++ {
		row := make([]any, len(order))
		for j, k := range order {
			if i < len(lists[k]) {
				row[j] = lists[k][i]
			}
		}
		ls.Rows = append(ls.Rows, row)
	}
	inRange := func(d string) bool { return (from == "" || d >= from) && (to == "" || d <= to) }
	var out []Sheet
	help := Sheet{Name: "How to fill", Header: []string{"", "Master workbook – " + c.Name}, Widths: []float64{4, 120}, NoFilter: true}
	for i, t := range []string{
		"One file for everything: parties, items, opening balances and all vouchers. Fill only the sheets you need; leave the others empty or delete them.",
		"Orange column headings must be filled. Do not rename the headings or the sheets. Columns marked (calc.) are worked out by the app and are ignored when you import.",
		"Dates: dd-mm-yyyy (e.g. 05-09-2026). Amounts: numbers only, without ₹ or commas. GST % and units: pick from the drop-down.",
		"Parties: Opening balance with Dr (receivable) or Cr (payable). The party is matched by GSTIN, else by name; an existing party is updated with the values given.",
		"Items: Opening qty is the stock at the start of the books. An existing item (same name) is updated with the rates / HSN / GST % given.",
		"Sales, Credit notes, Debit notes, Purchases: one row per item. Repeat Voucher No, Date and Party on every row of the same bill. Other charges: put on the first row of the bill.",
		"Place of supply: leave empty to use the party's state. Same state = CGST + SGST, other state = IGST.",
		"Receipts / Payments: one row per voucher. Against bills: e.g. SMT/26-27/101:25000; SMT/26-27/102  (amount optional – the balance of the bill is used).",
		"Import: Import › choose this file › Check. The check lists what will be added, what is already in the app and any errors – nothing is saved until you press Import.",
		"Vouchers already in the app (same type, number and financial year) and vouchers in a filed / locked period are skipped, never changed.",
	} {
		help.Rows = append(help.Rows, []any{strconv.Itoa(i + 1), t})
	}
	out = append(out, help)
	if on("Parties") {
		var rows [][]any
		if !blank {
			var ps []*Party
			for _, p := range st.Parties {
				if p.ClientID == c.ID {
					ps = append(ps, p)
				}
			}
			sort.Slice(ps, func(i, j int) bool { return strings.ToLower(ps[i].Name) < strings.ToLower(ps[j].Name) })
			for _, p := range ps {
				ob, dc := drcr(p.Opening)
				var obv any = ob
				if ob == 0 {
					obv, dc = nil, ""
				}
				var cd any = p.CreditDays
				if p.CreditDays == 0 {
					cd = nil
				}
				rows = append(rows, []any{p.Name, p.Kind, p.GSTIN, p.LegalName, p.Addr.Addr1, p.Addr.Addr2, p.Addr.City, p.Addr.District, sn(p.Addr.StateCode), p.Addr.Pin, p.Phone, p.Email, cd, obv, dc, p.TallyLedger})
			}
		} else {
			rows = append(rows, []any{"Lakshmi Knits (sample – delete)", "Customer", "33AAFFL5678K1ZW", "", "12, Avinashi Road", "", "Tiruppur", "Tiruppur", "Tamil Nadu", "641602", "", "", 30.0, 25000.0, "Dr", ""})
		}
		out = append(out, mwSheet("Parties", rows, n))
	}
	if on("Items") {
		var rows [][]any
		if !blank {
			var its []*Item
			for _, it := range st.Items {
				if it.ClientID == c.ID {
					its = append(its, it)
				}
			}
			sort.Slice(its, func(i, j int) bool { return strings.ToLower(its[i].Name) < strings.ToLower(its[j].Name) })
			for _, it := range its {
				gs := "Goods"
				if it.IsService {
					gs = "Service"
				}
				rows = append(rows, []any{it.Name, it.Detail, it.HSN, gs, it.UQC, nz(it.Rate), nz(it.PurRate), it.GSTRate, nz(it.CessRate), it.PartNo, nz(it.OpenQty), nz(it.OpenRate), it.Group, it.Category, nz(it.MRP), nz(it.Reorder), it.Barcode})
			}
		} else {
			rows = append(rows, []any{"Cotton Yarn 40s (sample – delete)", "", "5205", "Goods", "KGS", 300.0, 280.0, 5.0, nil, "", 100.0, 275.0, "Yarn", "Cotton", nil, 20.0, ""})
		}
		out = append(out, mwSheet("Items", rows, n))
	}
	vs := st.vouchersOf(c.ID)
	sort.SliceStable(vs, func(i, j int) bool {
		if vs[i].Date != vs[j].Date {
			return vs[i].Date < vs[j].Date
		}
		return natLess(vs[i].No, vs[j].No)
	})
	for _, ms := range mwVoucherSheets {
		if !on(ms.Sheet) {
			continue
		}
		var rows [][]any
		for _, v := range vs {
			if blank || v.Type != ms.Type || v.Status == "cancelled" || !inRange(v.Date) || v.Consolidated {
				continue
			}
			B := v.BillTo
			if ms.Type == "RCPT" || ms.Type == "PYMT" {
				var al []string
				for _, x := range v.Allocs {
					al = append(al, x.No+":"+strconv.FormatFloat(x.Amount, 'f', -1, 64))
				}
				rows = append(rows, []any{v.No, dmyX(v.Date), B.Name, B.GSTIN, v.Amount, nz(v.TDS), v.PayMode, v.BankLedger, v.InstrNo, dmyX(v.InstrDate), strings.Join(al, "; "), v.Narration})
				continue
			}
			rcm := "No"
			if v.ReverseCharge {
				rcm = "Yes"
			}
			for li, l := range v.Lines {
				row := []any{v.No, dmyX(v.Date), B.Name, B.GSTIN, sn(v.POS), rcm}
				switch ms.Type {
				case "PUR":
					row = append(row, v.SupplierInvNo, dmyX(v.SupplierInvDate), v.ITC)
				case "CN", "DN":
					row = append(row, v.OrigNo, dmyX(v.OrigDate), v.Reason)
				}
				disc := l.DiscPct
				if disc == 0 && l.Discount != 0 && l.Qty*l.Rate != 0 {
					disc = r2(l.Discount / (l.Qty * l.Rate) * 100)
				}
				var other, total any
				if li == 0 {
					other, total = nz(v.Totals.Other), v.Totals.Total
				}
				row = append(row, l.Desc, l.Detail, l.HSN, l.Qty, l.UQC, l.Rate, nz(disc), l.GSTRate, nz(l.CessRate), other, v.Narration,
					l.Taxable, nz(l.IGST), nz(l.CGST), nz(l.SGST), nz(l.Cess), total)
				rows = append(rows, row)
			}
		}
		if blank {
			switch ms.Type {
			case "INV":
				rows = append(rows, []any{"SMT/26-27/001", "05-09-2026", "Lakshmi Knits (sample – delete)", "33AAFFL5678K1ZW", "", "No", "Cotton Yarn 40s", "", "5205", 50.0, "KGS", 300.0, nil, 5.0, nil, nil, "Sample row"})
			case "RCPT":
				rows = append(rows, []any{"", "10-09-2026", "Lakshmi Knits (sample – delete)", "", 15750.0, nil, "Bank", "", "UTR123", "", "SMT/26-27/001", ""})
			}
		}
		out = append(out, mwSheet(ms.Sheet, rows, n))
	}
	return append(out, ls)
}

func nz(x float64) any {
	if x == 0 {
		return nil
	}
	return x
}

// GET /api/master/export?client=ID[,ID…]&from=&to=&sheets=Parties,Items,…&blank=1
func (a *App) masterExport(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	var want map[string]bool
	if s := q.Get("sheets"); s != "" {
		want = map[string]bool{}
		for _, x := range strings.Split(s, ",") {
			want[strings.TrimSpace(x)] = true
		}
	}
	blank := q.Get("blank") == "1"
	ids := strings.Split(q.Get("client"), ",")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type wbk struct {
		name string
		data []byte
	}
	var books []wbk
	for _, id := range ids {
		c := a.st.Clients[strings.TrimSpace(id)]
		if c == nil || !u.canClient(c.ID) {
			continue
		}
		var buf bytes.Buffer
		if err := writeXLSX(&buf, a.masterWorkbook(c, q.Get("from"), q.Get("to"), want, blank)); err != nil {
			fail(w, 500, err.Error())
			return
		}
		nm := strings.NewReplacer("/", "-", " ", "_", "\\", "-", ":", "-").Replace(firstNonEmpty(c.Code, c.Name))
		suffix := "_Master_workbook"
		if blank {
			suffix = "_Master_template"
		}
		books = append(books, wbk{nm + suffix + ".xlsx", buf.Bytes()})
	}
	if len(books) == 0 {
		fail(w, 400, "Choose a client.")
		return
	}
	if len(books) == 1 {
		sendFile(w, books[0].name, books[0].data)
		return
	}
	var zb bytes.Buffer
	z := zip.NewWriter(&zb)
	for _, b := range books {
		f, _ := z.Create(b.name)
		f.Write(b.data)
	}
	z.Close()
	sendFile(w, fmt.Sprintf("Master_workbooks_%d_clients.zip", len(books)), zb.Bytes())
}

// isMasterWorkbook: an .xlsx with our sheet names.
func isMasterWorkbook(raw []byte) bool {
	if len(raw) < 4 || raw[0] != 'P' || raw[1] != 'K' {
		return false
	}
	if _, err := readXLSXSheet(raw, "How to fill"); err == nil {
		return true
	}
	hits := 0
	for _, s := range MasterSheetNames {
		if _, err := readXLSXSheet(raw, s); err == nil {
			hits++
		}
	}
	return hits >= 2
}

// migMaster reads the master workbook into the import bundle. Caller holds the read lock.
func (a *App) migMaster(raw []byte, c *Client, b *migBundle) {
	b.Format, b.Update = "Master workbook", true
	b.Check = map[*Voucher]float64{}
	sheetRows := func(name string) ([]map[string]string, []int) {
		rows, err := readXLSXSheet(raw, name)
		if err != nil || len(rows) < 2 {
			return nil, nil
		}
		cols := mwCols(name)
		idx := map[string]int{}
		for i, h := range rows[0] {
			hn := normHead(h)
			for _, c := range cols {
				if normHead(c.Head) == hn {
					idx[c.Key] = i
				}
			}
		}
		var out []map[string]string
		var lines []int
		for ri, r := range rows[1:] {
			m := map[string]string{}
			empty := true
			for k, i := range idx {
				if i < len(r) {
					v := strings.TrimSpace(r[i])
					if v != "" {
						m[k] = v
						empty = false
					}
				}
			}
			if !empty {
				out = append(out, m)
				lines = append(lines, ri+2)
			}
		}
		return out, lines
	}
	stateOf := func(s string) string {
		if s == "" {
			return ""
		}
		return a.migState(s)
	}
	numOf := func(s string) float64 { return migNum(s) }
	sample := func(s string) bool { return strings.Contains(strings.ToLower(s), "(sample") }
	// parties
	rows, lines := sheetRows("Parties")
	for i, m := range rows {
		if m["name"] == "" {
			b.note("Parties row %d: party name is empty – skipped", lines[i])
			continue
		}
		if sample(m["name"]) {
			continue
		}
		p := &Party{Name: m["name"], LegalName: m["legal"], GSTIN: strings.ToUpper(m["gstin"]), Kind: firstNonEmpty(m["kind"], "Customer"),
			Phone: m["phone"], Email: m["email"], TallyLedger: m["tally"]}
		p.Addr = Address{Name: p.Name, GSTIN: p.GSTIN, Addr1: m["addr1"], Addr2: m["addr2"], City: m["city"], District: m["district"], StateCode: stateOf(m["state"]), Pin: m["pin"]}
		if p.Addr.StateCode == "" && len(p.GSTIN) >= 2 {
			p.Addr.StateCode = p.GSTIN[:2]
		}
		p.CreditDays = int(numOf(m["credit"]))
		ob := numOf(m["opening"])
		if strings.EqualFold(m["drcr"], "Cr") {
			ob = -ob
		}
		p.Opening = r2(ob)
		if p.GSTIN != "" {
			p.RegType = "Regular"
		} else {
			p.RegType = "Unregistered"
		}
		b.Parties = append(b.Parties, p)
	}
	// items
	rows, lines = sheetRows("Items")
	for i, m := range rows {
		if m["name"] == "" {
			b.note("Items row %d: item name is empty – skipped", lines[i])
			continue
		}
		if sample(m["name"]) {
			continue
		}
		it := &Item{Name: m["name"], Detail: m["detail"], HSN: strings.ReplaceAll(m["hsn"], " ", ""), IsService: strings.HasPrefix(strings.ToLower(m["gs"]), "s"),
			UQC: toUQC(m["uqc"]), Rate: numOf(m["rate"]), PurRate: numOf(m["purrate"]), GSTRate: nearestRate(numOf(m["gst"])), CessRate: numOf(m["cess"]),
			PartNo: m["part"], OpenQty: numOf(m["openqty"]), Active: true,
			OpenRate: numOf(m["openrate"]), Group: m["group"], Category: m["category"], MRP: numOf(m["mrp"]), Reorder: numOf(m["reorder"]), Barcode: m["barcode"]}
		b.Items = append(b.Items, it)
	}
	// vouchers
	for _, ms := range mwVoucherSheets {
		rows, lines = sheetRows(ms.Sheet)
		if ms.Type == "RCPT" || ms.Type == "PYMT" {
			for i, m := range rows {
				if sample(m["party"]) {
					continue
				}
				d := migDate(m["date"])
				if d == "" || m["party"] == "" || numOf(m["amount"]) == 0 {
					b.note("%s row %d: date, party and amount are needed – skipped", ms.Sheet, lines[i])
					continue
				}
				v := &Voucher{Type: ms.Type, No: m["no"], Date: d, Amount: numOf(m["amount"]), TDS: numOf(m["tds"]), PayMode: firstNonEmpty(migPayMode(m["mode"]), "Bank"),
					BankLedger: m["bank"], InstrNo: m["instr"], InstrDate: migDate(m["instrdate"]), Narration: m["narr"]}
				v.BillTo = Address{Name: m["party"], GSTIN: strings.ToUpper(m["gstin"])}
				for _, part := range strings.FieldsFunc(m["against"], func(r rune) bool { return r == ';' || r == '\n' }) {
					part = strings.TrimSpace(part)
					if part == "" {
						continue
					}
					no, amt := part, -1.0
					if k := strings.LastIndex(part, ":"); k > 0 {
						no, amt = strings.TrimSpace(part[:k]), numOf(part[k+1:])
					}
					v.Allocs = append(v.Allocs, &Alloc{No: no, Amount: amt})
				}
				b.Vouchers = append(b.Vouchers, v)
			}
			continue
		}
		byNo := map[string]*Voucher{}
		var order []*Voucher
		for i, m := range rows {
			if sample(m["party"]) {
				continue
			}
			no, d := m["no"], migDate(m["date"])
			if no == "" || d == "" || m["party"] == "" {
				b.note("%s row %d: Voucher No, Date and Party are needed – skipped", ms.Sheet, lines[i])
				continue
			}
			key := strings.ToUpper(no) + "|" + fyOf(d)
			v := byNo[key]
			if v == nil {
				v = &Voucher{Type: ms.Type, No: no, Date: d, POS: stateOf(m["pos"]), ReverseCharge: strings.HasPrefix(strings.ToLower(m["rcm"]), "y"), Narration: m["narr"],
					SupplierInvNo: m["supinv"], SupplierInvDate: migDate(m["supdate"]), ITC: m["itc"], OrigNo: m["orig"], OrigDate: migDate(m["origdate"]), Reason: m["reason"]}
				if ms.Type == "PUR" && v.ITC == "" {
					v.ITC = "Inputs"
				}
				v.BillTo = Address{Name: m["party"], GSTIN: strings.ToUpper(m["gstin"])}
				if len(v.BillTo.GSTIN) >= 2 {
					v.BillTo.StateCode = v.BillTo.GSTIN[:2]
				}
				byNo[key] = v
				order = append(order, v)
			} else if v.Date != d {
				b.note("%s row %d: %s has a different date on another row – the first date is used", ms.Sheet, lines[i], no)
			}
			v.OtherCharges += numOf(m["other"])
			if m["item"] == "" && numOf(m["rate"]) == 0 {
				continue
			}
			qty := numOf(m["qty"])
			if qty == 0 {
				qty = 1
			}
			l := &Line{Desc: firstNonEmpty(m["item"], "Item"), Detail: m["detail"], HSN: strings.ReplaceAll(m["hsn"], " ", ""), Qty: qty, UQC: toUQC(m["uqc"]),
				Rate: numOf(m["rate"]), GSTRate: nearestRate(numOf(m["gst"])), CessRate: numOf(m["cess"])}
			if dp := numOf(m["disc"]); dp != 0 {
				l.DiscIn, l.DiscPct = "pct", dp
			}
			l.IsService = strings.HasPrefix(l.HSN, "99")
			v.Lines = append(v.Lines, l)
		}
		for _, v := range order {
			if len(v.Lines) == 0 {
				b.note("%s %s: no item rows – skipped", ms.Sheet, v.No)
				continue
			}
			b.Vouchers = append(b.Vouchers, v)
		}
	}
	// parties and items used in the vouchers but not listed on their sheets are added too
	haveP, haveI := map[string]bool{}, map[string]bool{}
	for _, p := range b.Parties {
		haveP[strings.ToLower(p.Name)] = true
		if p.GSTIN != "" {
			haveP[p.GSTIN] = true
		}
	}
	for _, it := range b.Items {
		haveI[strings.ToLower(it.Name)] = true
	}
	for _, v := range b.Vouchers {
		nm, g := strings.TrimSpace(v.BillTo.Name), v.BillTo.GSTIN
		if nm != "" && !haveP[strings.ToLower(nm)] && (g == "" || !haveP[g]) {
			kind := "Customer"
			if v.Type == "PUR" || v.Type == "PYMT" {
				kind = "Supplier"
			}
			p := &Party{Name: nm, GSTIN: g, Kind: kind, RegType: map[bool]string{true: "Regular", false: "Unregistered"}[g != ""]}
			p.Addr = Address{Name: nm, GSTIN: g, StateCode: v.BillTo.StateCode}
			b.Parties = append(b.Parties, p)
			haveP[strings.ToLower(nm)] = true
			if g != "" {
				haveP[g] = true
			}
		}
		for _, l := range v.Lines {
			if k := strings.ToLower(l.Desc); !haveI[k] {
				it := &Item{Name: l.Desc, HSN: l.HSN, IsService: l.IsService, UQC: l.UQC, GSTRate: l.GSTRate, CessRate: l.CessRate, Active: true}
				if v.Type == "PUR" {
					it.PurRate = l.Rate
				} else {
					it.Rate = l.Rate
				}
				b.Items = append(b.Items, it)
				haveI[k] = true
			}
		}
	}
	if len(b.Parties)+len(b.Items)+len(b.Vouchers) == 0 {
		b.note("The workbook has no rows to import (sample rows are ignored).")
	}
}

// mwUpdateParty copies the non-empty values of the file onto an existing party. true = something changed.
func mwUpdateParty(ex, p *Party) bool {
	ch := false
	set := func(dst *string, v string) {
		if v != "" && *dst != v {
			*dst, ch = v, true
		}
	}
	set(&ex.LegalName, p.LegalName)
	set(&ex.Kind, p.Kind)
	set(&ex.Phone, p.Phone)
	set(&ex.Email, p.Email)
	set(&ex.TallyLedger, p.TallyLedger)
	set(&ex.Addr.Addr1, p.Addr.Addr1)
	set(&ex.Addr.Addr2, p.Addr.Addr2)
	set(&ex.Addr.City, p.Addr.City)
	set(&ex.Addr.District, p.Addr.District)
	set(&ex.Addr.StateCode, p.Addr.StateCode)
	set(&ex.Addr.Pin, p.Addr.Pin)
	if ex.GSTIN == "" && p.GSTIN != "" {
		ex.GSTIN, ex.Addr.GSTIN, ch = p.GSTIN, p.GSTIN, true
	}
	if p.CreditDays != 0 && ex.CreditDays != p.CreditDays {
		ex.CreditDays, ch = p.CreditDays, true
	}
	if p.Opening != 0 && ex.Opening != p.Opening {
		ex.Opening, ch = p.Opening, true
	}
	return ch
}

func mwUpdateItem(ex, it *Item) bool {
	ch := false
	setS := func(dst *string, v string) {
		if v != "" && *dst != v {
			*dst, ch = v, true
		}
	}
	setF := func(dst *float64, v float64) {
		if v != 0 && *dst != v {
			*dst, ch = v, true
		}
	}
	setS(&ex.Detail, it.Detail)
	if it.HSN != "" && reHSN.MatchString(it.HSN) && ex.HSN != it.HSN {
		ex.HSN, ex.IsService, ch = it.HSN, it.IsService, true
	}
	setS(&ex.UQC, it.UQC)
	setS(&ex.PartNo, it.PartNo)
	setF(&ex.Rate, it.Rate)
	setF(&ex.PurRate, it.PurRate)
	setF(&ex.CessRate, it.CessRate)
	setF(&ex.OpenQty, it.OpenQty)
	setF(&ex.OpenRate, it.OpenRate)
	setF(&ex.MRP, it.MRP)
	setF(&ex.Reorder, it.Reorder)
	setS(&ex.Group, it.Group)
	setS(&ex.Category, it.Category)
	setS(&ex.Barcode, it.Barcode)
	if it.GSTRate != ex.GSTRate && (it.GSTRate != 0 || it.HSN != "") {
		ex.GSTRate, ch = it.GSTRate, true
	}
	return ch
}
