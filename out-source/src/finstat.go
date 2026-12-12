package main

// Profit & loss account and balance sheet from the books (1.17.0 – TEST feature).
// Tally-style vertical statements built only from what the billing books know:
//   sales / notes / purchases (taxable value, GST, other charges, round off), receipts & payments,
//   party opening balances, item opening stock, and simple "entries" typed in by the office
//   (expenses, other income, capital, drawings, loans, fixed assets …, contra = cash/bank or opening balance).
// Stock is valued at the weighted average purchase rate (else the item's last purchase rate).
// Anything the books cannot explain shows as "Difference in opening balances", as Tally does.

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// FinAdj: one simple entry for the statements.
type FinAdj struct {
	ID     string  `json:"id"`
	Date   string  `json:"date"`  // YYYY-MM-DD
	Group  string  `json:"group"` // see finGroups
	Name   string  `json:"name"`
	Amount float64 `json:"amount"`
	Contra string  `json:"contra"` // cash | opening
}

var finGroups = map[string]string{
	"direct_exp": "Direct expenses", "indirect_exp": "Indirect expenses", "indirect_inc": "Indirect incomes",
	"capital": "Capital account", "drawings": "Drawings", "loans": "Loans (liability)", "cur_liab": "Current liabilities",
	"fixed": "Fixed assets", "invest": "Investments", "cur_assets": "Current assets", "cash": "Cash & bank (opening)",
}

type fsLine struct {
	Name  string    `json:"name"`
	Amt   float64   `json:"amt"`
	Items []*fsLine `json:"items,omitempty"`
	Note  string    `json:"note,omitempty"`
}

func (l *fsLine) add(name string, amt float64) {
	if r2(amt) == 0 {
		return
	}
	for _, x := range l.Items {
		if x.Name == name {
			x.Amt = r2(x.Amt + amt)
			l.Amt = r2(l.Amt + amt)
			return
		}
	}
	l.Items = append(l.Items, &fsLine{Name: name, Amt: r2(amt)})
	l.Amt = r2(l.Amt + amt)
}

type finOut struct {
	From, To    string
	Client      string    `json:"client"`
	TradingDr   []*fsLine `json:"tradingDr"`
	TradingCr   []*fsLine `json:"tradingCr"`
	TradingTot  float64   `json:"tradingTot"`
	GrossProfit float64   `json:"grossProfit"` // negative = gross loss
	PLDr        []*fsLine `json:"plDr"`
	PLCr        []*fsLine `json:"plCr"`
	PLTot       float64   `json:"plTot"`
	NetProfit   float64   `json:"netProfit"`
	Liab        []*fsLine `json:"liab"`
	Assets      []*fsLine `json:"assets"`
	BSTot       float64   `json:"bsTot"`
	Diff        float64   `json:"diff"` // difference in opening balances (+ shown on liabilities side)
	Notes       []string  `json:"notes"`
	Adj         []*FinAdj `json:"adj"`
}

// periodFigures: P&L figures of the documents with from <= date <= to.
type plFig struct {
	sales, purch, dirExp, indExp, indInc *fsLine
	openStock, closeStock                float64
	openItems, closeItems                []*fsLine
}

func (a *App) finStatements(c *Client, from, to string) *finOut {
	st := a.st
	vs := st.vouchersOf(c.ID)
	o := &finOut{From: from, To: to, Client: c.Name, Adj: c.FinAdj}
	if o.Adj == nil {
		o.Adj = []*FinAdj{}
	}
	act := func(v *Voucher) bool {
		return v.Status != "cancelled" && v.Date <= to && (v.Type == "INV" || v.Type == "CN" || v.Type == "DN" || v.Type == "PUR" || v.Type == "RCPT" || v.Type == "PYMT")
	}
	// ---- stock valuation: weighted average purchase rate up to "to"
	items := []*Item{}
	for _, it := range st.Items {
		if it.ClientID == c.ID && !it.IsService {
			items = append(items, it)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	rate := map[string]float64{}
	noRate := 0
	for _, it := range items {
		q, val := 0.0, 0.0
		for _, v := range vs {
			if v.Type != "PUR" || !act(v) {
				continue
			}
			for _, l := range v.Lines {
				if lineMatches(l, it) && l.Qty > 0 {
					q += l.Qty
					val += l.Taxable
				}
			}
		}
		if it.OpenQty > 0 && it.OpenRate > 0 { // 1.41.0: opening stock at its own rate joins the average
			q += it.OpenQty
			val += it.OpenQty * it.OpenRate
		}
		switch {
		case q > 0:
			rate[it.ID] = val / q
		case it.PurRate > 0:
			rate[it.ID] = it.PurRate
		default:
			rate[it.ID] = 0
		}
	}
	stockAt := func(before string, incl bool) (float64, []*fsLine) { // value of stock at the start of "before" (incl=false) or end of it
		tot := 0.0
		var lines []*fsLine
		for _, it := range items {
			q := it.OpenQty
			for _, v := range vs {
				f := qtyEffect(v.Type)
				if f == 0 || !act(v) || v.Date > before || (!incl && v.Date == before) {
					continue
				}
				for _, l := range v.Lines {
					if lineMatches(l, it) {
						q += f * l.Qty
					}
				}
			}
			if q <= 0 {
				continue
			}
			if rate[it.ID] == 0 {
				noRate++
			}
			val := r2(q * rate[it.ID])
			tot += val
			if val != 0 {
				lines = append(lines, &fsLine{Name: it.Name + " (" + trimNum(q) + " " + strings.ToLower(firstNonEmpty(it.UQC, "nos")) + ")", Amt: val})
			}
		}
		return r2(tot), lines
	}
	// ---- P&L of a period
	period := func(f, t string) *plFig {
		p := &plFig{sales: &fsLine{Name: "Sales accounts"}, purch: &fsLine{Name: "Purchase accounts"}, dirExp: &fsLine{Name: "Direct expenses"},
			indExp: &fsLine{Name: "Indirect expenses"}, indInc: &fsLine{Name: "Indirect incomes"}}
		in := func(d string) bool { return (f == "" || d >= f) && d <= t }
		for _, v := range vs {
			if !act(v) || !in(v.Date) {
				continue
			}
			T := v.Totals
			switch v.Type {
			case "INV", "DN", "CN":
				sg := 1.0
				if v.Type == "CN" {
					sg = -1
				}
				for k, amt := range byRate(v) {
					name := "Sales @ " + k
					if v.Type == "CN" {
						name = "Less: credit notes @ " + k
					} else if v.Type == "DN" {
						name = "Add: debit notes @ " + k
					}
					p.sales.add(name, sg*amt)
				}
				p.indInc.add("Other charges collected", sg*T.Other)
				p.indInc.add("Round off", sg*T.RoundOff)
			case "PUR":
				switch v.ITC {
				case "Capital goods":
					// goes to fixed assets (balance sheet)
				case "Input services":
					p.indExp.add("Expenses – services bought (GST bills)", T.Taxable)
				default:
					for k, amt := range byRate(v) {
						p.purch.add("Purchase @ "+k, amt)
					}
				}
				if v.ITC == "Ineligible" {
					p.purch.add("GST not claimable (ineligible ITC)", T.IGST+T.CGST+T.SGST+T.Cess)
				}
				p.dirExp.add("Freight & other charges on purchases", T.Other)
				p.indInc.add("Round off", -T.RoundOff)
			case "RCPT":
			case "PYMT":
			}
		}
		for _, x := range c.FinAdj {
			if !in(x.Date) {
				continue
			}
			switch x.Group {
			case "direct_exp":
				p.dirExp.add(x.Name, x.Amount)
			case "indirect_exp":
				p.indExp.add(x.Name, x.Amount)
			case "indirect_inc":
				p.indInc.add(x.Name, x.Amount)
			}
		}
		// round off: net debit goes to expenses
		for i, x := range p.indInc.Items {
			if x.Name == "Round off" && x.Amt < 0 {
				p.indInc.Items = append(p.indInc.Items[:i], p.indInc.Items[i+1:]...)
				p.indInc.Amt = r2(p.indInc.Amt - x.Amt)
				p.indExp.add("Round off", -x.Amt)
				break
			}
		}
		if f != "" {
			p.openStock, p.openItems = stockAt(f, false)
		} else {
			for _, it := range items {
				if it.OpenQty > 0 {
					val := r2(it.OpenQty * rate[it.ID])
					p.openStock += val
					p.openItems = append(p.openItems, &fsLine{Name: it.Name, Amt: val})
				}
			}
			p.openStock = r2(p.openStock)
		}
		p.closeStock, p.closeItems = stockAt(t, true)
		return p
	}
	cur := period(from, to)
	noRateCur := noRate
	gp := r2(cur.sales.Amt + cur.closeStock - cur.openStock - cur.purch.Amt - cur.dirExp.Amt)
	np := r2(gp + cur.indInc.Amt - cur.indExp.Amt)
	o.GrossProfit, o.NetProfit = gp, np
	// trading account
	o.TradingDr = []*fsLine{{Name: "Opening stock", Amt: cur.openStock, Items: cur.openItems}, cur.purch, cur.dirExp}
	o.TradingCr = []*fsLine{cur.sales, {Name: "Closing stock", Amt: cur.closeStock, Items: cur.closeItems}}
	if gp >= 0 {
		o.TradingDr = append(o.TradingDr, &fsLine{Name: "Gross profit c/o", Amt: gp})
	} else {
		o.TradingCr = append(o.TradingCr, &fsLine{Name: "Gross loss c/o", Amt: -gp})
	}
	o.TradingTot = r2(sumFs(o.TradingDr))
	if t2 := r2(sumFs(o.TradingCr)); t2 > o.TradingTot {
		o.TradingTot = t2
	}
	// profit & loss account
	o.PLDr, o.PLCr = []*fsLine{}, []*fsLine{}
	if gp < 0 {
		o.PLDr = append(o.PLDr, &fsLine{Name: "Gross loss b/f", Amt: -gp})
	} else {
		o.PLCr = append(o.PLCr, &fsLine{Name: "Gross profit b/f", Amt: gp})
	}
	o.PLDr = append(o.PLDr, cur.indExp)
	o.PLCr = append(o.PLCr, cur.indInc)
	if np >= 0 {
		o.PLDr = append(o.PLDr, &fsLine{Name: "Net profit", Amt: np})
	} else {
		o.PLCr = append(o.PLCr, &fsLine{Name: "Net loss", Amt: -np})
	}
	o.PLTot = r2(sumFs(o.PLDr))
	if t2 := r2(sumFs(o.PLCr)); t2 > o.PLTot {
		o.PLTot = t2
	}
	// ---- balance sheet as on "to"
	earlier := 0.0
	if from != "" {
		ep := period("", prevDay(from))
		earlier = r2(ep.sales.Amt + ep.closeStock - ep.openStock - ep.purch.Amt - ep.dirExp.Amt + ep.indInc.Amt - ep.indExp.Amt)
	}
	debt, cred := &fsLine{Name: "Sundry debtors"}, &fsLine{Name: "Sundry creditors"}
	bal, names := map[string]float64{}, map[string]string{}
	for _, p := range st.Parties {
		if p.ClientID == c.ID {
			bal[p.ID] += p.Opening
			names[p.ID] = p.Name
		}
	}
	for _, v := range vs {
		if !act(v) {
			continue
		}
		k := v.PartyID
		if names[k] == "" {
			k = "n:" + normName(firstNonEmpty(v.BillTo.Name, "Cash / unnamed party"))
			if names[k] == "" {
				names[k] = firstNonEmpty(strings.TrimSpace(v.BillTo.Name), "Cash / unnamed party")
			}
		}
		dr, cr := partyEffect(v)
		bal[k] += dr - cr
	}
	for k, b := range bal {
		if b = r2(b); b > 0 {
			debt.add(names[k], b)
		} else if b < 0 {
			cred.add(names[k], -b)
		}
	}
	sortFs(debt)
	sortFs(cred)
	cash := &fsLine{Name: "Cash & bank balances"}
	gstOut, gstIn, tdsRec, tdsPay := 0.0, 0.0, 0.0, 0.0
	fixed := &fsLine{Name: "Fixed assets"}
	for _, v := range vs {
		if !act(v) {
			continue
		}
		T := v.Totals
		tax := T.IGST + T.CGST + T.SGST + T.Cess
		switch v.Type {
		case "INV", "DN":
			gstOut += tax
		case "CN":
			gstOut -= tax
		case "PUR":
			if v.ITC != "Ineligible" {
				gstIn += tax
			}
			if v.ITC == "Capital goods" {
				fixed.add(firstNonEmpty(strings.TrimSpace(v.Narration), "Capital goods bought")+" ("+v.No+")", T.Taxable)
			}
		case "RCPT":
			cash.add(bankOf(v, c), v.Amount)
			tdsRec += v.TDS
		case "PYMT":
			cash.add(bankOf(v, c), -v.Amount)
			tdsPay += v.TDS
		}
	}
	capital := &fsLine{Name: "Capital account"}
	loans, curLiab := &fsLine{Name: "Loans (liability)"}, &fsLine{Name: "Current liabilities"}
	invest, curAs := &fsLine{Name: "Investments"}, &fsLine{Name: "Current assets"}
	openDiff := 0.0 // + = more assets than liabilities came in as opening balances
	for _, p := range st.Parties {
		if p.ClientID == c.ID {
			openDiff += p.Opening
		}
	}
	for _, it := range items {
		openDiff += it.OpenQty * rate[it.ID]
	}
	for _, x := range c.FinAdj {
		if x.Date > to {
			continue
		}
		viaCash := x.Contra != "opening" && x.Group != "cash"
		amt := x.Amount
		switch x.Group {
		case "direct_exp", "indirect_exp":
			if viaCash {
				cash.add("Cash / bank (from entries)", -amt)
			} else {
				openDiff -= amt
			}
		case "indirect_inc":
			if viaCash {
				cash.add("Cash / bank (from entries)", amt)
			} else {
				openDiff += amt
			}
		case "capital", "loans", "cur_liab":
			l := map[string]*fsLine{"capital": capital, "loans": loans, "cur_liab": curLiab}[x.Group]
			l.add(x.Name, amt)
			if viaCash {
				cash.add("Cash / bank (from entries)", amt)
			} else {
				openDiff -= amt
			}
		case "drawings":
			capital.add("Less: drawings – "+x.Name, -amt)
			if viaCash {
				cash.add("Cash / bank (from entries)", -amt)
			} else {
				openDiff += amt
			}
		case "fixed", "invest", "cur_assets":
			l := map[string]*fsLine{"fixed": fixed, "invest": invest, "cur_assets": curAs}[x.Group]
			l.add(x.Name, amt)
			if viaCash {
				cash.add("Cash / bank (from entries)", -amt)
			} else {
				openDiff += amt
			}
		case "cash":
			cash.add(firstNonEmpty(x.Name, "Opening cash / bank"), amt)
			openDiff += amt
		}
	}
	if earlier != 0 {
		capital.add(map[bool]string{true: "Profit of earlier periods", false: "Loss of earlier periods"}[earlier >= 0], earlier)
	}
	if np >= 0 {
		capital.add("Add: net profit for the period", np)
	} else {
		capital.add("Less: net loss for the period", np)
	}
	duties := &fsLine{Name: "Duties & taxes"}
	gstNet := r2(gstOut - gstIn)
	if gstNet > 0 {
		duties.add("GST payable (output − ITC, payments not entered)", gstNet)
	}
	if tdsPay > 0 {
		duties.add("TDS deducted from suppliers – payable", tdsPay)
	}
	if gstNet < 0 {
		curAs.add("GST input tax credit (balance)", -gstNet)
	}
	if tdsRec > 0 {
		curAs.add("TDS deducted by customers – receivable", tdsRec)
	}
	closeStock, _ := stockAt(to, true)
	stockLine := &fsLine{Name: "Closing stock", Amt: closeStock}
	// cash below zero = overdraft (or opening balance not entered)
	var od *fsLine
	if cash.Amt < 0 {
		od = &fsLine{Name: "Bank overdraft / cash shortfall", Amt: -cash.Amt, Note: "Payments exceed receipts – enter the opening cash / bank balance in Entries."}
		cash = nil
	}
	o.Liab = nonZero(capital, loans, curLiab, cred, duties, od)
	o.Assets = nonZero(fixed, invest, stockLine, debt, curAs, cash)
	la, aa := r2(sumFs(o.Liab)), r2(sumFs(o.Assets))
	o.Diff = r2(aa - la)
	if o.Diff > 0 {
		o.Liab = append(o.Liab, &fsLine{Name: "Difference in opening balances", Amt: o.Diff, Note: "Opening balances (parties, stock, entries) that have no other side yet – usually the opening capital."})
	} else if o.Diff < 0 {
		o.Assets = append(o.Assets, &fsLine{Name: "Difference in opening balances", Amt: -o.Diff, Note: "Opening balances that have no other side yet."})
	}
	o.BSTot = r2(sumFs(o.Liab))
	if t2 := r2(sumFs(o.Assets)); t2 > o.BSTot {
		o.BSTot = t2
	}
	_ = openDiff
	if noRateCur > 0 {
		o.Notes = append(o.Notes, itoa(noRateCur)+" stock item(s) have no purchase rate – valued at zero. Enter the purchase rate in Items.")
	}
	o.Notes = append(o.Notes, "TEST version – built only from the billing books plus your entries. GST and TDS paid to the government, salaries, rent and other expenses are not in the books unless you add them under Entries.")
	return o
}

func byRate(v *Voucher) map[string]float64 {
	m := map[string]float64{}
	sum := 0.0
	for _, l := range v.Lines {
		sum += l.Taxable
	}
	f := 1.0
	if sum != 0 {
		f = v.Totals.Taxable / sum
	}
	for _, l := range v.Lines {
		m[trimNum(l.GSTRate)+"%"] += l.Taxable * f
	}
	if len(v.Lines) == 0 && v.Totals.Taxable != 0 {
		m["–"] = v.Totals.Taxable
	}
	return m
}

func sumFs(ls []*fsLine) float64 {
	t := 0.0
	for _, l := range ls {
		t += l.Amt
	}
	return t
}

func sortFs(l *fsLine) {
	sort.Slice(l.Items, func(i, j int) bool { return l.Items[i].Amt > l.Items[j].Amt })
}

func nonZero(ls ...*fsLine) []*fsLine {
	out := []*fsLine{}
	for _, l := range ls {
		if l != nil && (r2(l.Amt) != 0 || len(l.Items) > 0) {
			out = append(out, l)
		}
	}
	return out
}

func trimNum(f float64) string {
	s := strings.TrimRight(strings.TrimRight(strconv.FormatFloat(f, 'f', 3, 64), "0"), ".")
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

func prevDay(d string) string {
	t, ok := parseDate(d)
	if !ok {
		return d
	}
	return t.AddDate(0, 0, -1).Format("2006-01-02")
}

func (a *App) finStat(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid := q.Get("client")
	if !u.canClient(cid) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[cid]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	from, to := q.Get("from"), q.Get("to")
	if len(to) != 10 {
		fail(w, 400, "Choose the period.")
		return
	}
	jsonOut(w, 200, a.finStatements(c, from, to))
}

func (a *App) finAdjSave(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client string    `json:"client"`
		Items  []*FinAdj `json:"items"`
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	if !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	c := a.st.Clients[in.Client]
	if c == nil {
		fail(w, 404, "Client not found.")
		return
	}
	out := []*FinAdj{}
	for _, x := range in.Items {
		if x == nil || finGroups[x.Group] == "" || len(x.Date) != 10 || r2(x.Amount) == 0 {
			continue
		}
		if _, ok := parseDate(x.Date); !ok {
			continue
		}
		x.Name = strings.TrimSpace(x.Name)
		if len(x.Name) > 80 {
			x.Name = x.Name[:80]
		}
		if x.Name == "" {
			x.Name = finGroups[x.Group]
		}
		if x.Contra != "opening" {
			x.Contra = "cash"
		}
		if x.ID == "" {
			x.ID = rid(6)
		}
		x.Amount = r2(x.Amount)
		out = append(out, x)
		if len(out) >= 300 {
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	c.FinAdj = out
	a.st.persist("clients")
	a.audit(r, u, "client.finadj", c.Name, itoa(len(out))+" entries")
	jsonOut(w, 200, out)
}
