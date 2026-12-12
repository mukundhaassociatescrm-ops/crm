package main

// Import from other billing software into one client:
//   - Tally XML / JSON export (masters: ledgers, stock items; vouchers: sales, notes, purchase)
//   - GSTR-1 JSON (any software / GST offline tool): B2B, B2CL, CDNR invoices + HSN list
//   - Excel / CSV reports (Vyapar, Swipe, Tally registers, ...): columns are recognised
//     automatically; the user can correct the column choice before importing.
// Always previewed first (dry run); existing parties / items / document numbers are not duplicated.

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// ---------------------------------------------------------------- generic tree (Tally XML / JSON)

type tnode struct {
	name  string
	attrs map[string]string
	text  string
	kids  []*tnode
}

func (n *tnode) attr(k string) string { return strings.TrimSpace(n.attrs[k]) }

// child: first direct child with one of the names
func (n *tnode) child(names ...string) *tnode {
	for _, k := range n.kids {
		for _, nm := range names {
			if k.name == nm {
				return k
			}
		}
	}
	return nil
}

func (n *tnode) val(names ...string) string {
	if c := n.child(names...); c != nil {
		return strings.TrimSpace(c.text)
	}
	return ""
}

// find: first descendant (depth-first) with one of the names
func (n *tnode) find(names ...string) *tnode {
	for _, k := range n.kids {
		for _, nm := range names {
			if k.name == nm {
				return k
			}
		}
		if f := k.find(names...); f != nil {
			return f
		}
	}
	return nil
}

func (n *tnode) findVal(names ...string) string {
	if f := n.find(names...); f != nil {
		return strings.TrimSpace(f.text)
	}
	return ""
}

func (n *tnode) all(name string, out *[]*tnode) {
	for _, k := range n.kids {
		if k.name == name {
			*out = append(*out, k)
		}
		k.all(name, out)
	}
}

func (n *tnode) children(names ...string) []*tnode {
	var out []*tnode
	for _, k := range n.kids {
		for _, nm := range names {
			if k.name == nm {
				out = append(out, k)
			}
		}
	}
	return out
}

var reBadXMLChar = regexp.MustCompile(`&#([xX]?[0-9a-fA-F]+);`)

// decodeText: UTF-16 (Tally's usual XML export) or UTF-8, without BOM.
func decodeText(b []byte) []byte {
	if len(b) >= 2 && ((b[0] == 0xFF && b[1] == 0xFE) || (b[0] == 0xFE && b[1] == 0xFF) || (len(b) > 3 && b[1] == 0 && b[3] == 0)) {
		be := b[0] == 0xFE
		if (b[0] == 0xFF && b[1] == 0xFE) || be {
			b = b[2:]
		}
		u := make([]uint16, len(b)/2)
		for i := range u {
			if be {
				u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
			} else {
				u[i] = uint16(b[2*i+1])<<8 | uint16(b[2*i])
			}
		}
		return []byte(string(utf16.Decode(u)))
	}
	return bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
}

// cleanXMLText makes Tally exports readable: raw control characters (U+0000–U+001F except tab,
// new line, carriage return) are dropped, and bytes that are not valid UTF-8 (ANSI / Windows-1252
// exports – rupee sign, curly quotes, accented names) are converted instead of failing.
func cleanXMLText(b []byte) []byte {
	cp1252 := map[byte]rune{0x80: '€', 0x82: '‚', 0x83: 'ƒ', 0x84: '„', 0x85: '…', 0x86: '†', 0x87: '‡', 0x88: 'ˆ', 0x89: '‰', 0x8A: 'Š', 0x8B: '‹', 0x8C: 'Œ', 0x8E: 'Ž',
		0x91: '‘', 0x92: '’', 0x93: '“', 0x94: '”', 0x95: '•', 0x96: '–', 0x97: '—', 0x98: '˜', 0x99: '™', 0x9A: 'š', 0x9B: '›', 0x9C: 'œ', 0x9E: 'ž', 0x9F: 'Ÿ'}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		r, n := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && n <= 1 { // not UTF-8: read the byte as Windows-1252 / Latin-1
			c := b[i]
			r = rune(c)
			if x, ok := cp1252[c]; ok {
				r = x
			} else if c >= 0x80 && c < 0xA0 {
				r = -1
			}
			n = 1
		}
		i += n
		if r < 0 || (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0xFFFE || r == 0xFFFF {
			continue
		}
		out = utf8.AppendRune(out, r)
	}
	return out
}

func parseXMLTree(b []byte) (*tnode, error) {
	b = cleanXMLText(b)
	// Tally writes control characters as &#4; which XML parsers reject
	b = reBadXMLChar.ReplaceAllFunc(b, func(m []byte) []byte {
		s := string(m[2 : len(m)-1])
		var v int64
		if strings.HasPrefix(s, "x") || strings.HasPrefix(s, "X") {
			v, _ = strconv.ParseInt(s[1:], 16, 32)
		} else {
			v, _ = strconv.ParseInt(s, 10, 32)
		}
		if v < 32 && v != 9 && v != 10 && v != 13 {
			return nil
		}
		return m
	})
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false
	d.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	root := &tnode{name: "#root"}
	stack := []*tnode{root}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the XML file could not be read: %v", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &tnode{name: strings.ToLower(t.Name.Local), attrs: map[string]string{}}
			for _, a := range t.Attr {
				n.attrs[strings.ToLower(a.Name.Local)] = a.Value
			}
			p := stack[len(stack)-1]
			p.kids = append(p.kids, n)
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			stack[len(stack)-1].text += string(t)
		}
	}
	return root, nil
}

func jsonToTree(name string, v any) []*tnode {
	switch x := v.(type) {
	case map[string]any:
		n := &tnode{name: strings.ToLower(name), attrs: map[string]string{}}
		for k, vv := range x {
			if s, ok := vv.(string); ok && (strings.EqualFold(k, "name") || strings.EqualFold(k, "vchtype") || strings.EqualFold(k, "objview")) {
				n.attrs[strings.ToLower(k)] = s
			}
			if strings.EqualFold(k, "metadata") {
				if m, ok := vv.(map[string]any); ok {
					for mk, mv := range m {
						if s, ok := mv.(string); ok {
							n.attrs[strings.ToLower(mk)] = s
						}
					}
				}
			}
			n.kids = append(n.kids, jsonToTree(k, vv)...)
		}
		return []*tnode{n}
	case []any:
		var out []*tnode
		for _, e := range x {
			out = append(out, jsonToTree(name, e)...)
		}
		return out
	case nil:
		return []*tnode{{name: strings.ToLower(name), attrs: map[string]string{}}}
	default:
		return []*tnode{{name: strings.ToLower(name), attrs: map[string]string{}, text: fmt.Sprint(x)}}
	}
}

// ---------------------------------------------------------------- import bundle

type migBundle struct {
	Check    map[*Voucher]float64 // tax as given in the file, to compare with the worked-out tax
	Format   string
	Parties  []*Party
	Items    []*Item
	Vouchers []*Voucher
	Notes    []string
	Update   bool // master workbook: existing parties / items are updated with the values in the file
}

func (b *migBundle) note(f string, a ...any) {
	if len(b.Notes) < 60 {
		b.Notes = append(b.Notes, fmt.Sprintf(f, a...))
	}
}

var reNum = regexp.MustCompile(`-?[0-9][0-9,]*\.?[0-9]*`)

// amount from "1,500.00", "(-)1500", "15.00/Kgs", "100 Kgs"
func migNum(s string) float64 {
	s = strings.TrimSpace(strings.ReplaceAll(s, "(-)", "-"))
	m := reNum.FindString(s)
	if m == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(strings.ReplaceAll(m, ",", ""), 64)
	return f
}

var unitMap = map[string]string{"NOS": "NOS", "NO": "NOS", "NUMBER": "NOS", "NUMBERS": "NOS", "PCS": "PCS", "PC": "PCS", "PIECE": "PCS", "PIECES": "PCS",
	"KGS": "KGS", "KG": "KGS", "KILOGRAM": "KGS", "KILOGRAMS": "KGS", "GMS": "GMS", "GM": "GMS", "G": "GMS", "GRAM": "GMS", "GRAMS": "GMS",
	"MTR": "MTR", "MTRS": "MTR", "METER": "MTR", "METRE": "MTR", "M": "MTR", "LTR": "LTR", "LTRS": "LTR", "LITRE": "LTR", "L": "LTR", "ML": "MLT",
	"BOX": "BOX", "BOXES": "BOX", "BAG": "BAG", "BAGS": "BAG", "SET": "SET", "SETS": "SET", "PKT": "PAC", "PACK": "PAC", "PACKET": "PAC",
	"DOZ": "DOZ", "DOZEN": "DOZ", "TON": "TON", "TONS": "TON", "MT": "MTS", "QTL": "QTL", "SQFT": "SQF", "SQ.FT": "SQF", "SQM": "SQM",
	"PAIR": "PRS", "PAIRS": "PRS", "ROLL": "ROL", "ROLLS": "ROL", "BTL": "BTL", "BOTTLE": "BTL", "CTN": "CTN", "CARTON": "CTN", "BUNDLE": "BDL", "BDL": "BDL",
	"UNIT": "UNT", "UNITS": "UNT", "CAN": "CAN", "DRUM": "DRM", "TUBE": "TUB", "GROSS": "GRS", "HRS": "OTH", "HOURS": "OTH"}

func toUQC(u string) string {
	k := strings.ToUpper(strings.Trim(strings.TrimSpace(u), "."))
	if v, ok := unitMap[k]; ok {
		return v
	}
	if len(k) == 3 {
		return k
	}
	if k == "" {
		return ""
	}
	return "OTH"
}

var stdRates = []float64{0, 0.1, 0.25, 1.5, 3, 5, 12, 18, 28, 40}

func nearestRate(r float64) float64 {
	best := 0.0
	for _, s := range stdRates {
		if math.Abs(s-r) < math.Abs(best-r) {
			best = s
		}
	}
	return best
}

var monthNo = map[string]string{"jan": "01", "feb": "02", "mar": "03", "apr": "04", "may": "05", "jun": "06", "jul": "07", "aug": "08", "sep": "09", "oct": "10", "nov": "11", "dec": "12"}
var reDMY = regexp.MustCompile(`^(\d{1,2})[-/. ](\d{1,2}|[A-Za-z]{3,9})[-/. ](\d{2,4})`)

// migDate understands 20260415, 2026-04-15, 15-04-2026, 15/4/26, 1-Apr-2026, Excel serial 46127
func migDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) == 8 && !strings.ContainsAny(s, "-/.") {
		if _, err := strconv.Atoi(s); err == nil && s[0] == '2' {
			return s[:4] + "-" + s[4:6] + "-" + s[6:]
		}
	}
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	if m := reDMY.FindStringSubmatch(s); m != nil {
		mo := m[2]
		if len(mo) >= 3 {
			mo = monthNo[strings.ToLower(mo[:3])]
		}
		y := m[3]
		if len(y) == 2 {
			y = "20" + y
		}
		if mo == "" {
			return ""
		}
		return fixDate(y + "-" + mo + "-" + m[1])
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 30000 && f < 80000 {
		return time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(f)).Format("2006-01-02")
	}
	return ""
}

func fixDate(d string) string {
	// normalise "2026-4-5" -> "2026-04-05"
	p := strings.Split(d, "-")
	if len(p) != 3 {
		return d
	}
	for i := 1; i < 3; i++ {
		if len(p[i]) == 1 {
			p[i] = "0" + p[i]
		}
	}
	return strings.Join(p, "-")
}

// ---------------------------------------------------------------- Tally

func (a *App) migTally(root *tnode, b *migBundle) {
	b.Format = "Tally export"
	var ledgers, stock, vouchers []*tnode
	root.all("ledger", &ledgers)
	root.all("stockitem", &stock)
	root.all("voucher", &vouchers)
	if len(ledgers)+len(stock)+len(vouchers) == 0 {
		// TallyPrime JSON: objects carry metadata.type
		var walk func(n *tnode)
		walk = func(n *tnode) {
			switch strings.ToLower(n.attr("type")) {
			case "ledger":
				ledgers = append(ledgers, n)
			case "stock item", "stockitem":
				stock = append(stock, n)
			case "voucher":
				vouchers = append(vouchers, n)
			}
			for _, k := range n.kids {
				walk(k)
			}
		}
		walk(root)
	}
	nameOf := func(n *tnode) string {
		if s := n.attr("name"); s != "" {
			return s
		}
		if s := n.val("name"); s != "" {
			return s
		}
		return n.findVal("name")
	}
	itemByName := map[string]*Item{}
	for _, s := range stock {
		nm := nameOf(s)
		if nm == "" {
			continue
		}
		it := &Item{Name: nm, Active: true, UQC: toUQC(s.findVal("baseunits"))}
		it.HSN = strings.TrimSpace(s.findVal("hsncode", "hsn"))
		// GST rate: IGST / Integrated Tax head; otherwise CGST+SGST
		var heads []*tnode
		s.all("ratedetails.list", &heads)
		if len(heads) == 0 {
			s.all("ratedetails", &heads)
		}
		igst, cg := -1.0, 0.0
		for _, h := range heads {
			head := strings.ToLower(h.val("gstratedutyhead"))
			r := migNum(h.val("gstrate"))
			switch {
			case strings.Contains(head, "igst") || strings.Contains(head, "integrated"):
				if r > igst {
					igst = r
				}
			case strings.Contains(head, "cgst") || strings.Contains(head, "central"):
				cg = r
			}
		}
		if igst >= 0 {
			it.GSTRate = igst
		} else if cg > 0 {
			it.GSTRate = cg * 2
		} else if r := s.findVal("gstrate", "rateofvat"); r != "" {
			it.GSTRate = migNum(r)
		}
		it.GSTRate = nearestRate(it.GSTRate)
		if sp := s.find("standardpricelist.list", "standardpricelist"); sp != nil {
			it.Rate = math.Abs(migNum(sp.findVal("rate")))
		}
		it.IsService = strings.HasPrefix(it.HSN, "99")
		b.Items = append(b.Items, it)
		itemByName[strings.ToLower(nm)] = it
	}
	partyByName := map[string]*Party{}
	for _, l := range ledgers {
		nm := nameOf(l)
		parent := strings.ToLower(l.findVal("parent"))
		gstin := strings.ToUpper(l.findVal("partygstin", "gstin", "gstregistrationnumber"))
		isDeb, isCred := strings.Contains(parent, "debtor"), strings.Contains(parent, "creditor")
		if nm == "" || (!isDeb && !isCred && gstin == "") {
			continue
		}
		p := &Party{Name: nm, GSTIN: gstin, Kind: "Both"}
		if isDeb {
			p.Kind = "Customer"
		} else if isCred {
			p.Kind = "Supplier"
		}
		var addr []*tnode
		l.all("address", &addr)
		var lines []string
		for _, x := range addr {
			if t := strings.TrimSpace(x.text); t != "" {
				lines = append(lines, t)
			}
		}
		if len(lines) > 0 {
			p.Addr.Addr1 = lines[0]
			if len(lines) > 1 {
				p.Addr.Addr2 = strings.Join(lines[1:], ", ")
			}
		}
		p.Addr.Pin = l.findVal("pincode")
		st := l.findVal("ledstatename", "statename", "state")
		if p.GSTIN != "" && len(p.GSTIN) >= 2 {
			p.Addr.StateCode = p.GSTIN[:2]
		} else if st != "" {
			p.Addr.StateCode = a.st.stateByName(st)
		}
		p.LegalName = l.findVal("mailingname")
		if strings.EqualFold(p.LegalName, nm) {
			p.LegalName = ""
		}
		p.Phone = firstNonEmpty(l.findVal("ledgermobile"), l.findVal("ledgerphone"))
		p.Email = l.findVal("email")
		p.TallyLedger = nm
		b.Parties = append(b.Parties, p)
		partyByName[strings.ToLower(nm)] = p
	}
	typeOf := map[string]string{"sales": "INV", "credit note": "CN", "debit note": "DN", "purchase": "PUR", "receipt": "RCPT", "payment": "PYMT"}
	skipped := map[string]int{}
	for _, vn := range vouchers {
		vt := strings.ToLower(firstNonEmpty(vn.attr("vchtype"), vn.val("vouchertypename")))
		typ := typeOf[vt]
		if typ == "" { // custom voucher types like "Sales GST" / "Tax Invoice"
			switch {
			case strings.Contains(vt, "credit"):
				typ = "CN"
			case strings.Contains(vt, "debit"):
				typ = "DN"
			case strings.Contains(vt, "purchase"):
				typ = "PUR"
			case strings.Contains(vt, "sale") || strings.Contains(vt, "invoice"):
				typ = "INV"
			case strings.Contains(vt, "receipt"):
				typ = "RCPT"
			case strings.Contains(vt, "payment"):
				typ = "PYMT"
			}
		}
		if typ == "" {
			skipped[firstNonEmpty(vt, "unknown")]++
			continue
		}
		if strings.EqualFold(vn.val("iscancelled"), "yes") || strings.EqualFold(vn.val("isdeleted"), "yes") {
			continue
		}
		if typ == "RCPT" || typ == "PYMT" {
			if rv := migTallyMoney(vn, typ, partyByName); rv != nil {
				b.Vouchers = append(b.Vouchers, rv)
			} else {
				b.note("Skipped a %s voucher without number, date, party or amount (%s %s)", vt, vn.val("vouchernumber"), vn.val("date"))
			}
			continue
		}
		v := &Voucher{Type: typ, ShipSame: true, DispatchSame: true}
		v.No = vn.val("vouchernumber")
		v.Date = migDate(vn.val("date"))
		pname := firstNonEmpty(vn.val("partyledgername"), vn.val("partyname"), vn.val("basicbuyername"))
		v.BillTo.Name = firstNonEmpty(vn.val("basicbuyername"), pname)
		v.BillTo.GSTIN = strings.ToUpper(firstNonEmpty(vn.val("partygstin"), vn.findVal("partygstin")))
		var ba []*tnode
		vn.all("basicbuyeraddress", &ba)
		if len(ba) > 0 {
			v.BillTo.Addr1 = strings.TrimSpace(ba[0].text)
			if len(ba) > 1 {
				var rest []string
				for _, x := range ba[1:] {
					rest = append(rest, strings.TrimSpace(x.text))
				}
				v.BillTo.Addr2 = strings.Join(rest, ", ")
			}
		}
		if p := partyByName[strings.ToLower(pname)]; p != nil {
			if v.BillTo.GSTIN == "" {
				v.BillTo.GSTIN = p.GSTIN
			}
			if v.BillTo.Addr1 == "" {
				v.BillTo.Addr1, v.BillTo.Addr2, v.BillTo.Pin = p.Addr.Addr1, p.Addr.Addr2, p.Addr.Pin
			}
			v.BillTo.StateCode = p.Addr.StateCode
		}
		if v.BillTo.GSTIN != "" && len(v.BillTo.GSTIN) >= 2 {
			v.BillTo.StateCode = v.BillTo.GSTIN[:2]
		}
		if pos := firstNonEmpty(vn.val("placeofsupply"), vn.val("statename")); pos != "" {
			v.POS = a.st.stateByName(pos)
		}
		if v.BillTo.StateCode == "" {
			v.BillTo.StateCode = v.POS
		}
		if typ == "PUR" {
			v.SupplierInvNo = firstNonEmpty(vn.val("reference"), v.No)
			v.SupplierInvDate = firstNonEmpty(migDate(vn.val("referencedate")), v.Date)
		}
		v.Narration = vn.val("narration")
		// inventory lines
		var inv []*tnode
		for _, tag := range []string{"allinventoryentries.list", "inventoryentries.list", "allinventoryentries", "inventoryentries"} {
			inv = append(inv, vn.children(tag)...)
		}
		taxable := 0.0
		for _, e := range inv {
			nm := e.val("stockitemname")
			amt := math.Abs(migNum(e.val("amount")))
			qtyS := firstNonEmpty(e.val("billedqty"), e.val("actualqty"))
			l := &Line{Desc: nm, Qty: math.Abs(migNum(qtyS)), Rate: math.Abs(migNum(e.val("rate"))), Discount: 0}
			if f := strings.Fields(strings.TrimSpace(qtyS)); len(f) > 1 {
				l.UQC = toUQC(f[len(f)-1])
			}
			if it := itemByName[strings.ToLower(nm)]; it != nil {
				l.HSN, l.GSTRate, l.IsService = it.HSN, it.GSTRate, it.IsService
				if l.UQC == "" {
					l.UQC = it.UQC
				}
			}
			if l.Qty == 0 {
				l.Qty = 1
			}
			if l.Rate == 0 || math.Abs(l.Qty*l.Rate-amt) > 1 {
				if d := migNum(e.val("discount")); d > 0 && l.Rate > 0 {
					l.Discount = r2(l.Qty*l.Rate - amt)
				} else {
					l.Rate = r2(amt / l.Qty)
				}
			}
			taxable += amt
			v.Lines = append(v.Lines, l)
		}
		// ledger lines: tax amount (to find the rate) and service / accounting invoices
		var led []*tnode
		for _, tag := range []string{"ledgerentries.list", "allledgerentries.list", "ledgerentries", "allledgerentries"} {
			led = append(led, vn.children(tag)...)
		}
		tax, cess := 0.0, 0.0
		for _, e := range led {
			ln := strings.ToLower(e.val("ledgername"))
			amt := math.Abs(migNum(e.val("amount")))
			switch {
			case strings.EqualFold(e.val("ledgername"), pname) || strings.EqualFold(e.val("ispartyledger"), "yes"):
			case strings.Contains(ln, "cess"):
				cess += amt
			case strings.Contains(ln, "gst") || strings.Contains(ln, "tax") || strings.Contains(ln, "cgst") || strings.Contains(ln, "sgst") || strings.Contains(ln, "igst"):
				tax += amt
			case strings.Contains(ln, "round"):
			default:
				if len(inv) == 0 && amt > 0 { // accounting invoice (no stock items): one line per sales ledger
					v.Lines = append(v.Lines, &Line{Desc: e.val("ledgername"), Qty: 1, Rate: amt})
					taxable += amt
				}
			}
		}
		if taxable > 0 && tax > 0 {
			rate := nearestRate(tax / taxable * 100)
			for _, l := range v.Lines {
				if l.GSTRate == 0 {
					l.GSTRate = rate
				}
			}
		}
		if taxable > 0 && cess > 0 {
			for _, l := range v.Lines {
				l.CessRate = r2(cess / taxable * 100)
			}
		}
		if v.No == "" || v.Date == "" || len(v.Lines) == 0 {
			b.note("Skipped a %s voucher without number, date or amount (%s %s)", vt, v.No, vn.val("date"))
			continue
		}
		b.Vouchers = append(b.Vouchers, v)
	}
	for k, n := range skipped {
		b.note("Not imported: %d %s voucher(s) – only sales, credit / debit notes and purchases are imported", n, k)
	}
}

// ---------------------------------------------------------------- GSTR-1 JSON

func (a *App) migGSTR1(j map[string]any, b *migBundle) {
	b.Format = "GSTR-1 JSON"
	str := func(m map[string]any, k string) string {
		if v, ok := m[k]; ok && v != nil {
			switch x := v.(type) {
			case string:
				return x
			case float64:
				return strconv.FormatFloat(x, 'f', -1, 64)
			}
			return fmt.Sprint(v)
		}
		return ""
	}
	f := func(m map[string]any, k string) float64 { return migNum(str(m, k)) }
	arr := func(m map[string]any, k string) []map[string]any {
		var out []map[string]any
		if x, ok := m[k].([]any); ok {
			for _, e := range x {
				if mm, ok := e.(map[string]any); ok {
					out = append(out, mm)
				}
			}
		}
		return out
	}
	lines := func(inv map[string]any) []*Line {
		var ls []*Line
		for _, it := range arr(inv, "itms") {
			d, _ := it["itm_det"].(map[string]any)
			if d == nil {
				continue
			}
			tx, rt := f(d, "txval"), f(d, "rt")
			l := &Line{Desc: fmt.Sprintf("Supply @ %s%%", strconv.FormatFloat(rt, 'f', -1, 64)), Qty: 1, Rate: tx, GSTRate: rt, UQC: "OTH"}
			if cs := f(d, "csamt"); cs > 0 && tx > 0 {
				l.CessRate = r2(cs / tx * 100)
			}
			ls = append(ls, l)
		}
		return ls
	}
	mkParty := func(ctin string) {
		for _, p := range b.Parties {
			if p.GSTIN == ctin {
				return
			}
		}
		b.Parties = append(b.Parties, &Party{Name: ctin, GSTIN: ctin, Kind: "Customer", Addr: Address{StateCode: ctin[:2]}})
	}
	for _, x := range arr(j, "b2b") {
		ctin := strings.ToUpper(str(x, "ctin"))
		if len(ctin) == 15 {
			mkParty(ctin)
		}
		for _, inv := range arr(x, "inv") {
			v := &Voucher{Type: "INV", No: str(inv, "inum"), Date: migDate(str(inv, "idt")), ShipSame: true, DispatchSame: true, POS: str(inv, "pos"),
				ReverseCharge: str(inv, "rchrg") == "Y", SupplyKind: "B2B"}
			switch str(inv, "inv_typ") {
			case "SEWP":
				v.SupplyKind = "SEZWP"
			case "SEWOP":
				v.SupplyKind = "SEZWOP"
			case "DE":
				v.SupplyKind = "DEXP"
			}
			v.BillTo = Address{Name: ctin, GSTIN: ctin}
			if len(ctin) >= 2 {
				v.BillTo.StateCode = ctin[:2]
			}
			v.Lines = lines(inv)
			b.Vouchers = append(b.Vouchers, v)
		}
	}
	for _, x := range arr(j, "b2cl") {
		pos := str(x, "pos")
		for _, inv := range arr(x, "inv") {
			v := &Voucher{Type: "INV", No: str(inv, "inum"), Date: migDate(str(inv, "idt")), ShipSame: true, DispatchSame: true, POS: pos, SupplyKind: "B2B",
				BillTo: Address{Name: "Unregistered buyer", StateCode: pos}}
			v.Lines = lines(inv)
			b.Vouchers = append(b.Vouchers, v)
		}
	}
	for _, x := range arr(j, "cdnr") {
		ctin := strings.ToUpper(str(x, "ctin"))
		if len(ctin) == 15 {
			mkParty(ctin)
		}
		for _, nt := range arr(x, "nt") {
			typ := "CN"
			if str(nt, "ntty") == "D" {
				typ = "DN"
			}
			v := &Voucher{Type: typ, No: str(nt, "nt_num"), Date: migDate(str(nt, "nt_dt")), ShipSame: true, DispatchSame: true, POS: str(nt, "pos"),
				BillTo: Address{Name: ctin, GSTIN: ctin}, Reason: "Others"}
			if len(ctin) >= 2 {
				v.BillTo.StateCode = ctin[:2]
				if v.POS == "" {
					v.POS = ctin[:2]
				}
			}
			v.Lines = lines(nt)
			b.Vouchers = append(b.Vouchers, v)
		}
	}
	if h, ok := j["hsn"].(map[string]any); ok {
		var rows []map[string]any
		for _, k := range []string{"data", "hsn_b2b", "hsn_b2c"} {
			rows = append(rows, arr(h, k)...)
		}
		seen := map[string]bool{}
		for _, r := range rows {
			code := str(r, "hsn_sc")
			if code == "" || seen[code] {
				continue
			}
			seen[code] = true
			nm := strings.TrimSpace(str(r, "desc"))
			if nm == "" {
				nm = "HSN " + code
			}
			b.Items = append(b.Items, &Item{Name: nm, HSN: code, UQC: toUQC(strings.Split(str(r, "uqc"), "-")[0]), GSTRate: nearestRate(f(r, "rt")), IsService: strings.HasPrefix(code, "99"), Active: true})
		}
	}
	if len(arr(j, "b2cs")) > 0 {
		b.note("B2C small (b2cs) rows are rate-wise totals, not invoices – they are not imported. Import the item-wise sales Excel from your software for those bills.")
	}
	if len(arr(j, "exp")) > 0 || len(arr(j, "cdnur")) > 0 {
		b.note("Export invoices and notes to unregistered persons are not imported from GSTR-1 JSON.")
	}
	if len(b.Vouchers) > 0 {
		b.note("GSTR-1 has no party names or item descriptions: parties are created with the GSTIN as the name (use 🔍 GST portal in the party to fill the name), and each invoice gets one line per tax rate.")
	}
}

// ---------------------------------------------------------------- Excel / CSV

// field -> header names used by Vyapar, Swipe, Tally registers, Zoho, myBillBook, Busy, Marg ...
var migFields = []struct {
	Key, Label string
	Alias      []string
}{
	{"invNo", "Invoice / bill / voucher no", []string{"invoice no", "invoice number", "invoice no.", "inv no", "inv. no.", "bill no", "bill no.", "bill number", "voucher no", "voucher no.", "vch no", "vch no.", "doc no", "document no", "document number", "ref no", "ref no.", "reference no", "invoice #", "invoice id", "sale no", "receipt no", "receipt no.", "receipt number", "payment no", "payment no.", "payment number", "voucher number", "purchase no", "purchase bill no", "supplier invoice no", "supplier bill no"}},
	{"date", "Date", []string{"date", "invoice date", "bill date", "voucher date", "inv date", "doc date", "document date", "txn date", "transaction date", "sale date", "receipt date", "payment date", "purchase date", "supplier invoice date"}},
	{"type", "Document type", []string{"type", "transaction type", "txn type", "voucher type", "vch type", "document type", "doc type"}},
	{"party", "Party / customer name", []string{"party name", "party", "customer name", "customer", "buyer name", "buyer", "client name", "client", "particulars", "ledger name", "name", "billing name", "company name", "supplier name", "vendor name", "account name"}},
	{"gstin", "Party GSTIN", []string{"gstin", "gstin/uin", "gstin / uin", "party gstin", "party gstin no", "customer gstin", "buyer gstin", "gst no", "gst no.", "gstin no", "gst number", "gst in", "tin", "supplier gstin", "gstin of party", "gstin/uin of recipient"}},
	{"pos", "Place of supply / state", []string{"place of supply", "pos", "state", "party state", "billing state", "customer state", "state name", "supply state"}},
	{"phone", "Phone", []string{"phone", "phone no", "phone no.", "mobile", "mobile no", "mobile no.", "contact", "contact no", "contact number", "phone number"}},
	{"email", "Email", []string{"email", "email id", "e-mail", "email address"}},
	{"address", "Address", []string{"address", "billing address", "party address", "customer address", "address 1", "address line 1", "addr1"}},
	{"address2", "Address line 2", []string{"address 2", "address line 2", "addr2"}},
	{"city", "City / place", []string{"city", "town", "place"}},
	{"pin", "PIN code", []string{"pin", "pin code", "pincode", "postal code", "zip", "zip code"}},
	{"item", "Item name", []string{"item name", "item", "product name", "product", "item description", "description", "service name", "stock item", "goods", "particulars of goods", "item details", "name of item", "product/service name"}},
	{"hsn", "HSN / SAC", []string{"hsn", "hsn/sac", "hsn / sac", "hsn code", "sac", "hsn/sac code", "hsn or sac", "hsn_sc"}},
	{"qty", "Quantity", []string{"qty", "quantity", "billed qty", "qty.", "no of units", "units sold"}},
	{"unit", "Unit", []string{"unit", "uom", "uqc", "units", "unit of measure"}},
	{"rate", "Rate / price", []string{"rate", "price", "price/unit", "price per unit", "unit price", "selling price", "sale price", "rate per unit", "item rate", "price/ unit", "sales price"}},
	{"discount", "Discount ₹", []string{"discount", "discount amount", "disc amount", "disc.", "disc", "discount amt"}},
	{"gstRate", "GST %", []string{"tax %", "gst %", "gst rate", "tax rate", "rate of tax", "gst rate %", "tax rate %", "igst rate", "gst(%)", "tax(%)", "gst percentage", "tax percent"}},
	{"taxable", "Taxable value", []string{"taxable value", "taxable amount", "taxable amt", "assessable value", "sub total", "subtotal", "amount before tax", "net amount", "value", "taxable"}},
	{"supply", "Supply type (Regular / SEZ / Export / Deemed)", []string{"supply type", "invoice type", "note supply type", "export type", "type of supply", "supply kind"}},
	{"rcm", "Reverse charge (Y / N)", []string{"reverse charge", "rcm", "reverse charge (y/n)", "supply attract reverse charge", "rcm applicable", "reverse charge applicable"}},
	{"itc", "ITC eligibility", []string{"itc eligibility", "itc availability", "eligibility for itc", "eligibility of itc", "itc type", "itc"}},
	{"igst", "IGST (check)", []string{"igst", "igst amount", "igst amt", "integrated tax", "integrated tax amount", "integrated tax(₹)"}},
	{"cgst", "CGST (check)", []string{"cgst", "cgst amount", "cgst amt", "central tax", "central tax amount", "central tax(₹)"}},
	{"sgst", "SGST / UTGST (check)", []string{"sgst", "sgst amount", "sgst amt", "utgst", "sgst/utgst", "state tax", "state/ut tax", "state/ut tax amount", "state/ut tax(₹)"}},
	{"cess", "Cess amount", []string{"cess", "cess amount", "cess amt", "cess(₹)"}},
	{"origNo", "Original invoice no (notes)", []string{"original invoice no", "original invoice number", "orig invoice no", "original inv no", "reference invoice no", "original bill no"}},
	{"origDate", "Original invoice date (notes)", []string{"original invoice date", "orig invoice date", "original inv date", "reference invoice date", "original bill date"}},
	{"reason", "Reason for note", []string{"reason", "note reason", "reason for issuing note", "reason for note"}},
	{"ewb", "E-way bill no", []string{"e-way bill no", "eway bill no", "e way bill no", "ewb no", "ewb number", "e-way bill number", "eway bill number"}},
	{"irn", "IRN", []string{"irn", "irn no", "irn number"}},
	{"ackNo", "Ack no (e-invoice)", []string{"ack no", "ack no.", "ack number", "acknowledgement no", "acknowledgement number"}},
	{"ackDate", "Ack date (e-invoice)", []string{"ack date", "ack dt", "acknowledgement date"}},
	{"tax", "Tax amount", []string{"tax amount", "gst amount", "total tax", "tax", "total gst", "tax amt", "gst"}},
	{"total", "Total / amount", []string{"total", "total amount", "invoice value", "invoice amount", "grand total", "gross total", "bill amount", "amount", "total value", "net total", "amount received", "amount paid", "received amount", "paid amount"}},
	{"mode", "Mode (cash / bank / UPI …)", []string{"mode", "payment mode", "mode of payment", "payment type", "paid by", "received in", "receipt mode", "txn mode", "payment method"}},
	{"ref", "Cheque / UTR no", []string{"cheque / utr no", "cheque no", "cheque no.", "chq no", "utr", "utr no", "utr no.", "transaction id", "txn id", "instrument no", "cheque/ref no", "reference number", "bank ref no"}},
	{"against", "Against invoice / bill no", []string{"against invoice no", "against invoice", "against bill no", "against bill", "agst ref", "agst. ref", "bill ref", "bill reference", "invoice ref", "adjusted against", "reference invoice"}},
	{"narration", "Narration / remarks", []string{"narration", "remarks", "remark", "note", "notes", "memo"}},
}

func migGuessMap(head []string) map[string]int {
	m := map[string]int{}
	used := map[int]bool{}
	for _, f := range migFields { // exact matches first
		for c, h := range head {
			if used[c] {
				continue
			}
			n := strings.ToLower(strings.TrimSpace(h))
			for _, al := range f.Alias {
				if n == al {
					if _, ok := m[f.Key]; !ok {
						m[f.Key], used[c] = c, true
					}
				}
			}
		}
	}
	for _, f := range migFields { // then "contains" for the rest
		if _, ok := m[f.Key]; ok {
			continue
		}
		for c, h := range head {
			n := strings.ToLower(strings.TrimSpace(h))
			if used[c] || n == "" {
				continue
			}
			for _, al := range f.Alias {
				if len(al) >= 4 && strings.Contains(n, al) {
					m[f.Key], used[c] = c, true
					break
				}
			}
			if _, ok := m[f.Key]; ok {
				break
			}
		}
	}
	return m
}

// find the header row: the row (within the first 15) that matches the most known columns
func migHeaderRow(rows [][]string) int {
	best, bi := 0, -1
	for i := 0; i < len(rows) && i < 15; i++ {
		if n := len(migGuessMap(rows[i])); n > best {
			best, bi = n, i
		}
	}
	if best < 2 {
		return -1
	}
	return bi
}

func migKind(m map[string]int) string { return migKindH(m, nil) }

// migKindH also looks at the headings: receipts / payments / purchases are told apart by words.
func migKindH(m map[string]int, head []string) string {
	_, inv := m["invNo"]
	_, item := m["item"]
	_, party := m["party"]
	_, taxable := m["taxable"]
	_, rate := m["gstRate"]
	_, qty := m["qty"]
	h := strings.ToLower(strings.Join(head, " | "))
	money := !taxable && !rate && !qty // no item-wise tax columns: a money receipt / payment list
	recv := strings.Contains(h, "received") || strings.Contains(h, "receipt") || strings.Contains(h, "payment-in") || strings.Contains(h, "payment in")
	paid := strings.Contains(h, "paid") || strings.Contains(h, "payment-out") || strings.Contains(h, "payment out") || (strings.Contains(h, "payment") && !recv)
	switch {
	case money && recv:
		return "receipts"
	case money && paid:
		return "payments"
	case inv && (strings.Contains(h, "supplier") || strings.Contains(h, "vendor") || strings.Contains(h, "purchase")):
		return "purchases"
	case inv:
		return "sales"
	case item:
		return "items"
	case party:
		return "parties"
	}
	return ""
}

func (a *App) migTable(rows [][]string, hdr int, m map[string]int, kind string, b *migBundle) {
	b.Format = "Excel / CSV"
	get := func(r []string, k string) string {
		if c, ok := m[k]; ok && c >= 0 && c < len(r) {
			return strings.TrimSpace(r[c])
		}
		return ""
	}
	body := rows[hdr+1:]
	seenParty := map[string]*Party{}
	addParty := func(r []string) *Party {
		nm := get(r, "party")
		g := strings.ToUpper(get(r, "gstin"))
		if nm == "" && g == "" {
			return nil
		}
		key := strings.ToLower(nm) + "|" + g
		if p := seenParty[key]; p != nil {
			return p
		}
		p := &Party{Name: firstNonEmpty(nm, g), GSTIN: g, Phone: get(r, "phone"), Email: get(r, "email"), Kind: "Customer"}
		p.Addr.Addr1, p.Addr.Addr2, p.Addr.City, p.Addr.Pin = get(r, "address"), get(r, "address2"), get(r, "city"), get(r, "pin")
		if len(g) == 15 {
			p.Addr.StateCode = g[:2]
		} else if s := get(r, "pos"); s != "" {
			p.Addr.StateCode = a.migState(s)
		}
		seenParty[key] = p
		b.Parties = append(b.Parties, p)
		return p
	}
	switch kind {
	case "parties":
		for _, r := range body {
			if p := addParty(r); p != nil && kind == "parties" {
				_ = p
			}
		}
	case "items":
		seen := map[string]bool{}
		for _, r := range body {
			nm := get(r, "item")
			if nm == "" || seen[strings.ToLower(nm)] {
				continue
			}
			seen[strings.ToLower(nm)] = true
			it := &Item{Name: nm, HSN: strings.TrimSpace(get(r, "hsn")), UQC: toUQC(get(r, "unit")), Rate: migNum(get(r, "rate")), GSTRate: nearestRate(migNum(get(r, "gstRate"))), Active: true}
			it.IsService = strings.HasPrefix(it.HSN, "99")
			b.Items = append(b.Items, it)
		}
	case "receipts", "payments":
		typ, kindName := "RCPT", "Customer"
		if kind == "payments" {
			typ, kindName = "PYMT", "Supplier"
		}
		var cur *Voucher
		curKey := ""
		auto := 0
		for i, r := range body {
			lower := strings.ToLower(strings.Join(r, " "))
			if strings.Contains(lower, "grand total") || strings.HasPrefix(strings.TrimSpace(lower), "total") {
				continue
			}
			amt := math.Abs(migNum(firstNonEmpty(get(r, "total"), get(r, "taxable"))))
			no, d := get(r, "invNo"), migDate(get(r, "date"))
			if amt == 0 && get(r, "party") == "" {
				continue
			}
			key := no
			if no == "" {
				auto++
				key = fmt.Sprintf("~%d", auto) // no voucher number: each row is its own voucher, numbered on import
			}
			if key != curKey || cur == nil {
				if d == "" {
					b.note("Row %d: no readable date – skipped", hdr+i+2)
					cur, curKey = nil, ""
					continue
				}
				cur = &Voucher{Type: typ, No: no, Date: fixDate(d), PayMode: migPayMode(get(r, "mode")), InstrNo: get(r, "ref"), Narration: firstNonEmpty(get(r, "narration"), get(r, "item"))}
				if p := addParty(r); p != nil {
					p.Kind = kindName
					cur.BillTo = p.Addr
					cur.BillTo.Name, cur.BillTo.GSTIN = p.Name, p.GSTIN
				}
				curKey = key
				b.Vouchers = append(b.Vouchers, cur)
			}
			cur.Amount = r2(cur.Amount + amt)
			if ag := get(r, "against"); ag != "" {
				// bills named here are settled on import, in order, each up to its outstanding amount
				for _, one := range strings.FieldsFunc(ag, func(c rune) bool { return c == ',' || c == ';' }) {
					if one = strings.TrimSpace(one); one != "" {
						cur.Allocs = append(cur.Allocs, &Alloc{No: one, Amount: -1})
					}
				}
			}
		}
	case "sales", "purchases":
		var cur *Voucher
		curKey := ""
		seenItem := map[string]bool{}
		for i, r := range body {
			no := get(r, "invNo")
			if no == "" && cur == nil {
				continue
			}
			lower := strings.ToLower(strings.Join(r, " "))
			if strings.Contains(lower, "grand total") || strings.HasPrefix(strings.TrimSpace(lower), "total") {
				continue
			}
			typ := "INV"
			if kind == "purchases" {
				typ = "PUR"
			}
			t := strings.ToLower(get(r, "type"))
			switch {
			case kind == "purchases" && (strings.Contains(t, "return") || strings.Contains(t, "debit")):
				if no != "" {
					b.note("Row %d: purchase return %s – enter it as a debit note in the app; skipped", hdr+i+2, no)
				}
				cur = nil
				continue
			case strings.Contains(t, "return") || strings.Contains(t, "credit"):
				typ = "CN"
			case strings.Contains(t, "debit"):
				typ = "DN"
			case strings.Contains(t, "purchase"):
				typ = "PUR"
			case t != "" && !strings.Contains(t, "sale") && !strings.Contains(t, "invoice") && !strings.Contains(t, "tax"):
				if cur == nil || no != "" {
					b.note("Row %d: '%s' is not a sale – skipped", hdr+i+2, get(r, "type"))
					cur = nil
					continue
				}
			}
			key := typ + "|" + no
			if no != "" && key != curKey {
				d := migDate(get(r, "date"))
				if d == "" {
					b.note("Row %d: invoice %s has no readable date – skipped", hdr+i+2, no)
					cur, curKey = nil, ""
					continue
				}
				cur = &Voucher{Type: typ, No: no, Date: fixDate(d), ShipSame: true, DispatchSame: true, SupplyKind: "B2B"}
				if typ == "CN" || typ == "DN" {
					cur.Reason = "Others"
				}
				p := addParty(r)
				if p != nil && typ == "PUR" {
					p.Kind = "Supplier"
				}
				if p != nil {
					cur.BillTo = p.Addr
					cur.BillTo.Name, cur.BillTo.GSTIN = p.Name, p.GSTIN
				}
				if s := get(r, "pos"); s != "" {
					cur.POS = a.migState(s)
				}
				if typ == "PUR" {
					cur.SupplierInvNo, cur.SupplierInvDate = no, cur.Date
					cur.ITC = migITC(get(r, "itc"))
				}
				cur.SupplyKind = migSupply(get(r, "supply"), cur.SupplyKind)
				if rc := strings.ToUpper(get(r, "rcm")); rc == "Y" || rc == "YES" || rc == "TRUE" {
					cur.ReverseCharge = true
				}
				if typ == "CN" || typ == "DN" {
					cur.OrigNo = get(r, "origNo")
					if d := migDate(get(r, "origDate")); d != "" {
						cur.OrigDate = fixDate(d)
					}
					if rs := get(r, "reason"); rs != "" {
						cur.Reason = rs
					}
				}
				if e := strings.ReplaceAll(get(r, "ewb"), " ", ""); len(e) == 12 {
					cur.EwbNo = e
				}
				if irn := strings.ToLower(get(r, "irn")); len(irn) == 64 {
					cur.IRN, cur.AckNo = irn, get(r, "ackNo")
					if d := migDate(get(r, "ackDate")); d != "" {
						cur.AckDate = fixDate(d)
					}
				}
				curKey = key
				b.Vouchers = append(b.Vouchers, cur)
			}
			if cur == nil {
				continue
			}
			// one line per row: item row, or invoice-level row (no item column)
			taxable, tax, total := migNum(get(r, "taxable")), migNum(get(r, "tax")), migNum(get(r, "total"))
			qty, rate, disc := migNum(get(r, "qty")), migNum(get(r, "rate")), migNum(get(r, "discount"))
			gr := migNum(get(r, "gstRate"))
			desc := get(r, "item")
			if desc == "" && taxable == 0 && total == 0 && rate == 0 {
				continue
			}
			if qty == 0 {
				qty = 1
			}
			if taxable == 0 {
				switch {
				case rate > 0:
					taxable = qty*rate - disc
				case total > 0 && tax > 0:
					taxable = total - tax
				case total > 0 && gr > 0:
					taxable = total / (1 + gr/100)
				default:
					taxable = total
				}
			}
			if gr == 0 && tax > 0 && taxable > 0 {
				gr = tax / taxable * 100
			}
			if rate == 0 || math.Abs(qty*rate-disc-taxable) > 1 {
				rate = r2((taxable + disc) / qty)
				if math.Abs(qty*rate-disc-taxable) > 0.5 {
					rate, disc = r2(taxable/qty), 0
				}
			}
			l := &Line{Desc: firstNonEmpty(desc, map[bool]string{true: "Purchase", false: "Sales"}[cur.Type == "PUR"]), HSN: strings.TrimSpace(get(r, "hsn")), Qty: qty, UQC: toUQC(get(r, "unit")), Rate: rate, Discount: disc, GSTRate: nearestRate(gr)}
			if cs := migNum(get(r, "cess")); cs != 0 && taxable != 0 {
				l.CessRate = math.Round(math.Abs(cs/taxable)*100*1000) / 1000
			}
			if ig, cg, sg := get(r, "igst"), get(r, "cgst"), get(r, "sgst"); ig != "" || cg != "" || sg != "" {
				if b.Check == nil {
					b.Check = map[*Voucher]float64{}
				}
				b.Check[cur] += math.Abs(migNum(ig)) + math.Abs(migNum(cg)) + math.Abs(migNum(sg))
			}
			l.IsService = strings.HasPrefix(l.HSN, "99")
			cur.Lines = append(cur.Lines, l)
			if desc != "" && !seenItem[strings.ToLower(desc)] {
				seenItem[strings.ToLower(desc)] = true
				b.Items = append(b.Items, &Item{Name: desc, HSN: l.HSN, UQC: l.UQC, Rate: rate, GSTRate: l.GSTRate, IsService: l.IsService, Active: true})
			}
		}
		for _, v := range b.Vouchers {
			if v.POS == "" {
				v.POS = v.BillTo.StateCode
			}
		}
	}
}

func (a *App) migState(s string) string {
	s = strings.TrimSpace(s)
	if m := regexp.MustCompile(`^\d{1,2}`).FindString(s); m != "" {
		if len(m) == 1 {
			m = "0" + m
		}
		return m
	}
	if i := strings.Index(s, "-"); i > 0 { // "33-Tamil Nadu"
		if c := a.st.stateByName(strings.TrimSpace(s[i+1:])); c != "" {
			return c
		}
	}
	return a.st.stateByName(s)
}

// ---------------------------------------------------------------- HTTP

// POST /api/migrate?client=..&step=inspect|preview|import  (multipart: file, map, kind, what)
func (a *App) migrate(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	step := r.URL.Query().Get("step")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	file, hdr, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Attach the exported file (Excel, CSV, Tally XML / JSON or GSTR-1 JSON).")
		return
	}
	raw, _ := io.ReadAll(file)
	data := decodeText(raw)
	trim := bytes.TrimSpace(data)
	b := &migBundle{}
	name := strings.ToLower(hdr.Filename)

	a.st.mu.RLock()
	c := a.st.Clients[cid]
	a.st.mu.RUnlock()
	if c == nil {
		fail(w, 400, "Select a client first.")
		return
	}
	switch {
	case len(trim) > 0 && (trim[0] == '{' || trim[0] == '['):
		var j any
		if err := json.Unmarshal(trim, &j); err != nil {
			fail(w, 400, "The JSON file could not be read: "+err.Error())
			return
		}
		if m, ok := j.(map[string]any); ok && (m["b2b"] != nil || m["b2cl"] != nil || m["cdnr"] != nil || (m["fp"] != nil && m["gstin"] != nil)) {
			if g, _ := m["gstin"].(string); g != "" && c.GSTIN != "" && !strings.EqualFold(g, c.GSTIN) {
				b.note("This GSTR-1 belongs to GSTIN %s, not %s (%s). Check that the right client is selected.", g, c.GSTIN, c.Name)
			}
			a.st.mu.RLock()
			a.migGSTR1(m, b)
			a.st.mu.RUnlock()
		} else {
			root := &tnode{name: "#root", kids: jsonToTree("root", j)}
			a.st.mu.RLock()
			a.migTally(root, b)
			a.st.mu.RUnlock()
			if b.Format == "Tally export" && len(b.Parties)+len(b.Items)+len(b.Vouchers) == 0 {
				fail(w, 400, "This JSON file is not a GSTR-1 or Tally export that the app understands.")
				return
			}
		}
	case len(trim) > 0 && trim[0] == '<':
		root, err := parseXMLTree(trim)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		a.st.mu.RLock()
		a.migTally(root, b)
		a.st.mu.RUnlock()
		if len(b.Parties)+len(b.Items)+len(b.Vouchers) == 0 {
			fail(w, 400, "No ledgers, stock items or vouchers were found in this XML file. In Tally use Export › Masters or Export › Transactions (format XML).")
			return
		}
	case isMasterWorkbook(raw):
		a.st.mu.RLock()
		a.migMaster(raw, c, b)
		a.st.mu.RUnlock()
		if step == "inspect" {
			jsonOut(w, 200, map[string]any{"format": "master", "file": hdr.Filename})
			return
		}
	default:
		rows, err := readTable(raw)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		h := migHeaderRow(rows)
		if h < 0 {
			fail(w, 400, "Could not find the column headings (Invoice No, Party Name, Item, GSTIN …) in the first rows of "+hdr.Filename+".")
			return
		}
		mp := migGuessMap(rows[h])
		if s := r.FormValue("map"); s != "" {
			var um map[string]int
			if json.Unmarshal([]byte(s), &um) == nil {
				mp = map[string]int{}
				for k, v := range um {
					if v >= 0 {
						mp[k] = v
					}
				}
			}
		}
		kind := firstNonEmpty(r.FormValue("kind"), migKindH(mp, rows[h]))
		if step == "inspect" {
			sample := [][]string{}
			for i := h + 1; i < len(rows) && len(sample) < 6; i++ {
				sample = append(sample, rows[i])
			}
			type fld struct {
				Key, Label string
			}
			var fl []fld
			for _, f := range migFields {
				fl = append(fl, fld{f.Key, f.Label})
			}
			jsonOut(w, 200, map[string]any{"format": "table", "file": hdr.Filename, "headers": rows[h], "headerRow": h + 1, "map": mp, "kind": kind,
				"fields": fl, "sample": sample, "rows": len(rows) - h - 1, "software": guessSoftware(rows[h], name)})
			return
		}
		if kind == "" {
			fail(w, 400, "Choose what the file contains (sales invoices, parties or items).")
			return
		}
		a.st.mu.RLock()
		a.migTable(rows, h, mp, kind, b)
		a.st.mu.RUnlock()
	}
	what := r.FormValue("what") // "parties,items,vouchers"
	if what == "" {
		what = "parties,items,vouchers"
	}
	a.migApply(w, r, u, c, b, step != "import", what)
}

func guessSoftware(head []string, file string) string {
	h := strings.ToLower(strings.Join(head, "|"))
	switch {
	case strings.Contains(file, "vyapar") || strings.Contains(h, "price/unit") || strings.Contains(h, "party name|"):
		return "Vyapar"
	case strings.Contains(file, "swipe") || strings.Contains(h, "customer gstin") && strings.Contains(h, "product name"):
		return "Swipe"
	case strings.Contains(h, "particulars") && strings.Contains(h, "voucher"):
		return "Tally register"
	}
	return ""
}

type migSummary struct {
	No, Date, Type, Party string
	Taxable, Tax, Total   float64
	Lines                 int
	Status                string
}

func (a *App) migApply(w http.ResponseWriter, r *http.Request, u *User, c *Client, b *migBundle, dry bool, what string) {
	doP, doI, doV := strings.Contains(what, "parties"), strings.Contains(what, "items"), strings.Contains(what, "vouchers")
	if dry {
		a.st.mu.RLock()
		defer a.st.mu.RUnlock()
	} else {
		a.st.mu.Lock()
		defer a.st.mu.Unlock()
	}
	findParty := func(name, gstin string) *Party {
		var byName *Party
		for _, p := range a.st.Parties {
			if p.ClientID != c.ID {
				continue
			}
			if gstin != "" && p.GSTIN == gstin {
				return p
			}
			if strings.EqualFold(p.Name, name) && (gstin == "" || p.GSTIN == "") {
				byName = p
			}
		}
		return byName
	}
	findItem := func(name string) *Item {
		for _, it := range a.st.Items {
			if it.ClientID == c.ID && strings.EqualFold(it.Name, name) {
				return it
			}
		}
		return nil
	}
	pNew, pOld, iNew, iOld, vNew, vDup, vLock := 0, 0, 0, 0, 0, 0, 0
	pUpd, iUpd := 0, 0
	if dry && b.Update { // preview: work on copies so nothing changes
		b.Update = false
		defer func() { b.Update = true }()
		for _, p := range b.Parties {
			if ex := findParty(p.Name, strings.ToUpper(strings.TrimSpace(p.GSTIN))); ex != nil && doP {
				cp := *ex
				if mwUpdateParty(&cp, p) {
					pUpd++
				}
			}
		}
		for _, it := range b.Items {
			if ex := findItem(it.Name); ex != nil && doI {
				cp := *ex
				if mwUpdateItem(&cp, it) {
					iUpd++
				}
			}
		}
	}
	newParties := map[string]*Party{}
	var problems []string
	prob := func(f string, x ...any) {
		if len(problems) < 60 {
			problems = append(problems, fmt.Sprintf(f, x...))
		}
	}
	// parties
	for _, p := range b.Parties {
		p.GSTIN = strings.ToUpper(strings.TrimSpace(p.GSTIN))
		if ex := findParty(p.Name, p.GSTIN); ex != nil {
			pOld++
			if b.Update && doP && mwUpdateParty(ex, p) {
				pUpd++
			}
			continue
		}
		key := strings.ToLower(p.Name) + "|" + p.GSTIN
		if newParties[key] != nil {
			continue
		}
		if !doP {
			continue
		}
		p.ClientID = c.ID
		if p.GSTIN != "" {
			if g := checkGSTIN(p.GSTIN, a.st.stateMap()); !g.Valid {
				prob("Party %s: GSTIN %s is not valid (%s) – saved without GSTIN", p.Name, p.GSTIN, strings.Join(g.Errors, "; "))
				p.GSTIN = ""
			}
		}
		if !dry {
			if err := a.st.putParty(p); err != nil {
				prob("Party %s: %v", p.Name, err)
				continue
			}
		}
		newParties[key] = p
		pNew++
	}
	// items
	newItems := map[string]bool{}
	for _, it := range b.Items {
		if ex := findItem(it.Name); ex != nil {
			iOld++
			if b.Update && doI && mwUpdateItem(ex, it) {
				iUpd++
			}
			continue
		}
		if newItems[strings.ToLower(it.Name)] || !doI {
			continue
		}
		it.ClientID, it.Active = c.ID, true
		if !dry {
			if err := a.st.putItem(it); err != nil {
				prob("Item %s: %v", it.Name, err)
				continue
			}
		}
		newItems[strings.ToLower(it.Name)] = true
		iNew++
	}
	// vouchers
	exists := map[string]bool{}
	for _, v := range a.st.Vouchers {
		if v.ClientID == c.ID {
			exists[v.Type+"|"+fyOf(v.Date)+"|"+strings.ToUpper(v.No)] = true
		}
	}
	var list []migSummary
	byType := map[string]int{}
	if doV {
		sort.SliceStable(b.Vouchers, func(i, j int) bool { return b.Vouchers[i].Date < b.Vouchers[j].Date })
		for _, v := range b.Vouchers {
			v.ClientID = c.ID
			st := "new"
			k := v.Type + "|" + fyOf(v.Date) + "|" + strings.ToUpper(v.No)
			switch {
			case exists[k]:
				st, vDup = "already in the app – skipped", vDup+1
			case c.LockUpto != "" && v.Date <= c.LockUpto:
				st, vLock = "locked period – skipped", vLock+1
			}
			// link party and items
			if p := findParty(v.BillTo.Name, v.BillTo.GSTIN); p != nil {
				v.PartyID = p.ID
				if v.BillTo.Addr1 == "" {
					nm := v.BillTo.Name
					v.BillTo = p.Addr
					v.BillTo.Name = firstNonEmpty(p.Name, nm)
				}
				if p.Name != "" && p.Name != p.GSTIN {
					v.BillTo.Name = p.Name
				}
			} else if p := newParties[strings.ToLower(v.BillTo.Name)+"|"+strings.ToUpper(v.BillTo.GSTIN)]; p != nil && !dry {
				v.PartyID = p.ID
			}
			for _, l := range v.Lines {
				if it := findItem(l.Desc); it != nil {
					l.ItemID = it.ID
					if l.HSN == "" {
						l.HSN = it.HSN
					}
					if l.UQC == "" {
						l.UQC = it.UQC
					}
				}
				if l.UQC == "" {
					l.UQC = "NOS"
				}
			}
			if v.POS == "" {
				v.POS = firstNonEmpty(v.BillTo.StateCode, c.StateCode())
			}
			if v.Type == "RCPT" || v.Type == "PYMT" {
				if v.No == "" && st == "new" {
					v.No = a.st.nextNumber(c, v.Type, v.Date)
					k = v.Type + "|" + fyOf(v.Date) + "|" + strings.ToUpper(v.No)
					if exists[k] { // preview: numbers are not reserved yet
						v.No += "*"
					}
				}
				a.migAllocs(c, v, b)
			}
			if v.BillTo.StateCode == "" {
				v.BillTo.StateCode = v.POS
			}
			if _, err := a.prepare(v); err != nil {
				st = "error: " + err.Error()
			} else if want, ok := b.Check[v]; ok {
				got := v.Totals.IGST + v.Totals.CGST + v.Totals.SGST
				if math.Abs(got-want) > 1 {
					prob("%s %s: tax in the file ₹%.2f, worked out ₹%.2f – check the GST rate / place of supply", voucherTitles[v.Type], v.No, want, got)
				}
			}
			if st == "new" {
				vNew++
				byType[v.Type]++
				exists[k] = true
				if !dry {
					v.ID = rid(10)
					v.Status = "active"
					v.CreatedBy, v.CreatedAt = u.Name+" (import)", now()
					v.UpdatedBy, v.UpdatedAt = v.CreatedBy, v.CreatedAt
					v.Narration = strings.TrimSpace(v.Narration + " [Imported from " + b.Format + "]")
					a.st.Vouchers[v.ID] = v
				}
			}
			if len(list) < 200 {
				list = append(list, migSummary{No: v.No, Date: v.Date, Type: v.Type, Party: v.BillTo.Name, Taxable: v.Totals.Taxable,
					Tax: r2(v.Totals.Total - v.Totals.Taxable), Total: v.Totals.Total, Lines: len(v.Lines), Status: st})
			}
		}
	}
	if !dry {
		if pNew+pUpd > 0 {
			a.st.persist("parties")
		}
		if iNew+iUpd > 0 {
			a.st.persist("items")
		}
		if vNew > 0 {
			a.st.persist("vouchers")
		}
		a.audit(r, u, "import", c.Name, fmt.Sprintf("%s: %d parties, %d items, %d documents", b.Format, pNew, iNew, vNew))
	}
	jsonOut(w, 200, map[string]any{"dry": dry, "format": b.Format, "notes": b.Notes, "problems": problems,
		"parties":  map[string]int{"new": pNew, "existing": pOld, "updated": pUpd, "total": len(b.Parties)},
		"items":    map[string]int{"new": iNew, "existing": iOld, "updated": iUpd, "total": len(b.Items)},
		"vouchers": map[string]any{"new": vNew, "duplicate": vDup, "locked": vLock, "total": len(b.Vouchers), "byType": byType},
		"list":     list})
}

// migPayMode maps the payment mode words used by other software to the app's modes.
func migPayMode(s string) string {
	t := strings.ToLower(strings.TrimSpace(s))
	switch {
	case t == "":
		return "Bank"
	case strings.Contains(t, "cash"):
		return "Cash"
	case strings.Contains(t, "upi") || strings.Contains(t, "gpay") || strings.Contains(t, "phonepe") || strings.Contains(t, "paytm"):
		return "UPI"
	case strings.Contains(t, "cheque") || strings.Contains(t, "chq") || strings.Contains(t, "check"):
		return "Cheque"
	case strings.Contains(t, "neft"):
		return "NEFT"
	case strings.Contains(t, "rtgs"):
		return "RTGS"
	}
	return "Bank"
}

// migAllocs links "against invoice / bill" references to the client's documents and settles them
// in order, each up to its outstanding amount; whatever is left stays on account.
func (a *App) migAllocs(c *Client, v *Voucher, b *migBundle) {
	left := v.Amount + v.TDS
	var out []*Alloc
	for _, al := range v.Allocs {
		ref := strings.ToUpper(strings.TrimSpace(al.No))
		var bill *Voucher
		for _, o := range a.st.Vouchers {
			if o.ClientID != c.ID || o.Status == "cancelled" {
				continue
			}
			if v.Type == "RCPT" && (o.Type == "INV" || o.Type == "DN") && strings.ToUpper(o.No) == ref {
				bill = o
			}
			if v.Type == "PYMT" && o.Type == "PUR" && (strings.ToUpper(o.SupplierInvNo) == ref || strings.ToUpper(o.No) == ref) {
				bill = o
			}
			if bill != nil {
				break
			}
		}
		if bill == nil {
			b.note("%s %s: bill %s not found in the app – amount kept on account", voucherTitles[v.Type], firstNonEmpty(v.No, v.Date), al.No)
			continue
		}
		amt := al.Amount
		if due := a.st.outstanding(bill); amt < 0 || amt > due {
			amt = due
		}
		if amt > left {
			amt = left
		}
		if amt <= 0.004 {
			continue
		}
		left -= amt
		out = append(out, &Alloc{VoucherID: bill.ID, No: bill.No, Amount: r2(amt)})
	}
	v.Allocs = out
}

// migTallyMoney reads a Tally receipt / payment voucher: party ledger, bank / cash ledger,
// instrument (cheque / UTR) and bill-wise "Agst Ref" allocations.
func migTallyMoney(vn *tnode, typ string, partyByName map[string]*Party) *Voucher {
	type ent struct {
		name string
		amt  float64
		n    *tnode
	}
	var es []ent
	for _, tag := range []string{"allledgerentries.list", "ledgerentries.list", "allledgerentries", "ledgerentries"} {
		for _, e := range vn.children(tag) {
			if nm := e.val("ledgername"); nm != "" {
				es = append(es, ent{nm, migNum(e.val("amount")), e})
			}
		}
	}
	if len(es) == 0 {
		return nil
	}
	pname := strings.TrimSpace(firstNonEmpty(vn.val("partyledgername"), vn.val("partyname")))
	pi := -1
	for i, e := range es {
		if pname != "" && strings.EqualFold(e.name, pname) {
			pi = i
			break
		}
	}
	if pi < 0 {
		for i, e := range es {
			if partyByName[strings.ToLower(e.name)] != nil {
				pi = i
				break
			}
		}
	}
	if pi < 0 { // receipt: party is credited (positive in Tally XML); payment: party is debited
		for i, e := range es {
			if (typ == "RCPT" && e.amt > 0) || (typ == "PYMT" && e.amt < 0) {
				pi = i
				break
			}
		}
	}
	if pi < 0 {
		return nil
	}
	pe := es[pi]
	v := &Voucher{Type: typ, No: vn.val("vouchernumber"), Date: migDate(vn.val("date")), Narration: vn.val("narration"), Amount: r2(math.Abs(pe.amt))}
	v.BillTo.Name = pe.name
	if p := partyByName[strings.ToLower(pe.name)]; p != nil {
		v.BillTo = p.Addr
		v.BillTo.Name, v.BillTo.GSTIN = p.Name, p.GSTIN
	}
	bank := ""
	big := 0.0
	for i, e := range es {
		if i != pi && math.Abs(e.amt) > big {
			bank, big = e.name, math.Abs(e.amt)
		}
	}
	v.BankLedger = bank
	v.PayMode = "Bank"
	if strings.Contains(strings.ToLower(bank), "cash") {
		v.PayMode = "Cash"
	}
	v.InstrNo = vn.findVal("instrumentnumber")
	if d := migDate(vn.findVal("instrumentdate")); d != "" {
		v.InstrDate = fixDate(d)
	}
	for _, tag := range []string{"billallocations.list", "billallocations"} {
		for _, ba := range pe.n.children(tag) {
			if bt := strings.ToLower(ba.val("billtype")); strings.Contains(bt, "agst") {
				if nm := ba.val("name"); nm != "" {
					v.Allocs = append(v.Allocs, &Alloc{No: nm, Amount: r2(math.Abs(migNum(ba.val("amount"))))})
				}
			}
		}
	}
	if v.No == "" || v.Date == "" || v.Amount == 0 {
		return nil
	}
	v.Date = fixDate(v.Date)
	return v
}

// migSupply: supply type words -> SupplyKind
func migSupply(s, def string) string {
	t := strings.ToLower(s)
	switch {
	case t == "":
		return def
	case strings.Contains(t, "sez") && (strings.Contains(t, "without") || strings.Contains(t, "wop")):
		return "SEZWOP"
	case strings.Contains(t, "sez"), t == "sewp":
		return "SEZWP"
	case t == "sewop":
		return "SEZWOP"
	case strings.Contains(t, "deemed"), t == "de":
		return "DEXP"
	case strings.Contains(t, "export") && (strings.Contains(t, "without") || strings.Contains(t, "lut") || strings.Contains(t, "wop")), t == "wopay", t == "expwop":
		return "EXPWOP"
	case strings.Contains(t, "export"), t == "wpay", t == "expwp":
		return "EXPWP"
	}
	return def
}

// migITC: ITC eligibility words -> purchase ITC type
func migITC(s string) string {
	t := strings.ToLower(strings.TrimSpace(s))
	switch {
	case t == "":
		return ""
	case strings.Contains(t, "capital"):
		return "Capital goods"
	case strings.Contains(t, "service"):
		return "Input services"
	case strings.Contains(t, "inelig") || strings.Contains(t, "blocked") || t == "no" || t == "n" || strings.Contains(t, "not"):
		return "Ineligible"
	}
	return "Inputs"
}
