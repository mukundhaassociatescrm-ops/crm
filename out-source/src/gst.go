package main

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

/* ---------------- masters seeded with the app ---------------- */

type State struct {
	Code     string  `json:"code"` // 2-digit GST state code
	Name     string  `json:"name"`
	UT       bool    `json:"ut"`       // UT without legislature -> UTGST instead of SGST
	EwbIntra float64 `json:"ewbIntra"` // intra-state e-way bill threshold (Rs)
	Abbr     string  `json:"abbr"`     // vehicle-number prefix
	Active   bool    `json:"active"`
}

func defaultStates() []*State {
	raw := []struct {
		c, n, a string
		ut      bool
	}{
		{"01", "Jammu and Kashmir", "JK", false}, {"02", "Himachal Pradesh", "HP", false}, {"03", "Punjab", "PB", false},
		{"04", "Chandigarh", "CH", true}, {"05", "Uttarakhand", "UK", false}, {"06", "Haryana", "HR", false},
		{"07", "Delhi", "DL", false}, {"08", "Rajasthan", "RJ", false}, {"09", "Uttar Pradesh", "UP", false},
		{"10", "Bihar", "BR", false}, {"11", "Sikkim", "SK", false}, {"12", "Arunachal Pradesh", "AR", false},
		{"13", "Nagaland", "NL", false}, {"14", "Manipur", "MN", false}, {"15", "Mizoram", "MZ", false},
		{"16", "Tripura", "TR", false}, {"17", "Meghalaya", "ML", false}, {"18", "Assam", "AS", false},
		{"19", "West Bengal", "WB", false}, {"20", "Jharkhand", "JH", false}, {"21", "Odisha", "OD", false},
		{"22", "Chhattisgarh", "CG", false}, {"23", "Madhya Pradesh", "MP", false}, {"24", "Gujarat", "GJ", false},
		{"26", "Dadra and Nagar Haveli and Daman and Diu", "DD", true}, {"27", "Maharashtra", "MH", false},
		{"29", "Karnataka", "KA", false}, {"30", "Goa", "GA", false}, {"31", "Lakshadweep", "LD", true},
		{"32", "Kerala", "KL", false}, {"33", "Tamil Nadu", "TN", false}, {"34", "Puducherry", "PY", false},
		{"35", "Andaman and Nicobar Islands", "AN", true}, {"36", "Telangana", "TS", false},
		{"37", "Andhra Pradesh", "AP", false}, {"38", "Ladakh", "LA", true},
		{"97", "Other Territory", "OT", true}, {"96", "Foreign Country", "FC", false},
	}
	out := []*State{}
	for _, r := range raw {
		th := 50000.0
		if r.c == "33" { // Tamil Nadu notified Rs 1 lakh for intra-state movement
			th = 100000
		}
		out = append(out, &State{Code: r.c, Name: r.n, UT: r.ut, EwbIntra: th, Abbr: r.a, Active: true})
	}
	return out
}

var UQCs = []string{"BAG", "BAL", "BDL", "BKL", "BOU", "BOX", "BTL", "BUN", "CAN", "CBM", "CCM", "CMS", "CTN", "DOZ", "DRM",
	"GGK", "GMS", "GRS", "GYD", "KGS", "KLR", "KME", "LTR", "MLT", "MTR", "MTS", "NOS", "OTH", "PAC", "PCS", "PRS", "QTL",
	"ROL", "SET", "SQF", "SQM", "SQY", "TBS", "TGM", "THD", "TON", "TUB", "UGS", "UNT", "YDS"}

var GSTRates = []float64{0, 0.1, 0.25, 1, 1.5, 3, 5, 6, 7.5, 12, 18, 28, 40}

// GST 2.0 rate rationalisation effective 22-Sep-2025 (12% and 28% slabs merged into 5% / 18% / 40%).
const gst2Date = "2025-09-22"

/* ---------------- GSTIN ---------------- */

const gstinChars = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"

var (
	reGSTINRegular = regexp.MustCompile(`^[0-9]{2}[A-Z]{5}[0-9]{4}[A-Z][1-9A-Z]Z[0-9A-Z]$`)
	reGSTINAny     = regexp.MustCompile(`^[0-9]{2}[0-9A-Z]{13}$`)
	rePAN          = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)
	rePin          = regexp.MustCompile(`^[1-9][0-9]{5}$`)
	reDocNo        = regexp.MustCompile(`^[A-Za-z0-9/-]{1,16}$`)
	reHSN          = regexp.MustCompile(`^[0-9]{4}([0-9]{2}([0-9]{2})?)?$`)
	reVehicle      = regexp.MustCompile(`^([A-Z]{2}[0-9]{1,2}[A-Z]{0,3}[0-9]{1,4}|[A-Z]{2}[0-9]{2}[A-Z]{1,2}[0-9]{4}|TMP[A-Z0-9]{3,12}|[0-9]{2}BH[0-9]{4}[A-Z]{1,2})$`)
)

func gstinCheckDigit(g14 string) byte {
	sum := 0
	for i := 0; i < 14; i++ {
		v := strings.IndexByte(gstinChars, g14[i])
		if v < 0 {
			return 0
		}
		f := 1
		if i%2 == 1 {
			f = 2
		}
		p := v * f
		sum += p/36 + p%36
	}
	return gstinChars[(36-sum%36)%36]
}

type GSTINCheck struct {
	GSTIN     string   `json:"gstin"`
	Valid     bool     `json:"valid"`
	StateCode string   `json:"stateCode"`
	StateName string   `json:"stateName"`
	PAN       string   `json:"pan"`
	Kind      string   `json:"kind"`
	Errors    []string `json:"errors"`
}

func checkGSTIN(g string, states map[string]*State) GSTINCheck {
	g = strings.ToUpper(strings.TrimSpace(g))
	r := GSTINCheck{GSTIN: g, Errors: []string{}}
	if len(g) != 15 {
		r.Errors = append(r.Errors, "GSTIN must be 15 characters")
		return r
	}
	if !reGSTINAny.MatchString(g) {
		r.Errors = append(r.Errors, "GSTIN may contain only capital letters and digits, starting with a 2-digit state code")
		return r
	}
	r.StateCode = g[:2]
	if s, ok := states[r.StateCode]; ok {
		r.StateName = s.Name
	} else {
		r.Errors = append(r.Errors, "State code "+r.StateCode+" is not a valid GST state code")
	}
	if reGSTINRegular.MatchString(g) {
		r.Kind = "Regular / Composition"
		r.PAN = g[2:12]
		switch g[5] { // 4th PAN character = holder type
		case 'C':
			r.Kind += " (Company)"
		case 'F':
			r.Kind += " (Firm / LLP)"
		case 'P':
			r.Kind += " (Individual / Proprietor)"
		case 'H':
			r.Kind += " (HUF)"
		case 'T':
			r.Kind += " (Trust)"
		case 'A':
			r.Kind += " (AOP)"
		case 'G':
			r.Kind += " (Government)"
		}
	} else {
		r.Kind = "Special (UIN / TDS / TCS / NRTP / OIDAR)"
	}
	if gstinCheckDigit(g[:14]) != g[14] {
		r.Errors = append(r.Errors, fmt.Sprintf("Check digit is wrong (last character should be %c) - the GSTIN is mistyped", gstinCheckDigit(g[:14])))
	}
	r.Valid = len(r.Errors) == 0
	return r
}

/* ---------------- numbers & dates ---------------- */

func r2(x float64) float64 { return math.Round(x*100+math.Copysign(1e-9, x)) / 100 }
func r3(x float64) float64 { return math.Round(x*1000) / 1000 }

func parseDate(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02", s)
	return t, err == nil
}

// fyOf returns "25-26" for dates in Apr-2025..Mar-2026.
func fyOf(d string) string {
	t, ok := parseDate(d)
	if !ok {
		t = time.Now()
	}
	y := t.Year()
	if t.Month() < time.April {
		y--
	}
	return fmt.Sprintf("%02d-%02d", y%100, (y+1)%100)
}

func ddmmyyyy(d, sep string) string {
	t, ok := parseDate(d)
	if !ok {
		return d
	}
	return t.Format("02" + sep + "01" + sep + "2006")
}

func fmtNum(x float64) string { return strconv.FormatFloat(r2(x), 'f', 2, 64) }

/* ---------------- vouchers ---------------- */

type Address struct {
	Name      string `json:"name"`
	LegalName string `json:"legalName,omitempty"`
	GSTIN     string `json:"gstin"`
	Addr1     string `json:"addr1"`
	Addr2     string `json:"addr2"`
	City      string `json:"city"`
	District  string `json:"district"`
	StateCode string `json:"stateCode"`
	Pin       string `json:"pin"`
	Phone     string `json:"phone,omitempty"`
	Email     string `json:"email,omitempty"`
}

type Line struct {
	ItemID    string  `json:"itemId,omitempty"`
	Desc      string  `json:"desc"`
	Detail    string  `json:"detail,omitempty"` // second line, e.g. model / serial
	HSN       string  `json:"hsn"`
	IsService bool    `json:"isService"`
	PartNo    string  `json:"partNo,omitempty"`
	Qty       float64 `json:"qty"`
	UQC       string  `json:"uqc"`
	Rate      float64 `json:"rate"`
	Discount  float64 `json:"discount"`            // amount (worked out from DiscPct when DiscIn = "pct")
	DiscIn    string  `json:"discIn,omitempty"`    // "" amount | "pct" percent
	DiscPct   float64 `json:"discPct,omitempty"`   // line discount %
	BillShare float64 `json:"billShare,omitempty"` // share of the bill discount (reduces the taxable value)
	GSTRate   float64 `json:"gstRate"`
	CessRate  float64 `json:"cessRate"`
	// computed
	Taxable float64 `json:"taxable"`
	IGST    float64 `json:"igst"`
	CGST    float64 `json:"cgst"`
	SGST    float64 `json:"sgst"`
	Cess    float64 `json:"cess"`
	Total   float64 `json:"total"`
}

// EwbCx records an e-way bill that was cancelled on the portal.
type EwbCx struct {
	No     string `json:"no"`
	Date   string `json:"date"`
	On     string `json:"on"`
	Reason string `json:"reason,omitempty"`
}

type Transport struct {
	Mode            string `json:"mode"` // 1 road 2 rail 3 air 4 ship
	Distance        int    `json:"distance"`
	TransporterID   string `json:"transporterId"`
	TransporterName string `json:"transporterName"`
	DocNo           string `json:"docNo"`
	DocDate         string `json:"docDate"`
	VehicleNo       string `json:"vehicleNo"`
	VehicleType     string `json:"vehicleType"` // R / O
	SubSupplyType   string `json:"subSupplyType"`
}

type Alloc struct {
	VoucherID string  `json:"voucherId"`
	No        string  `json:"no"`
	Amount    float64 `json:"amount"`
}

type Totals struct {
	Taxable  float64 `json:"taxable"`
	IGST     float64 `json:"igst"`
	CGST     float64 `json:"cgst"`
	SGST     float64 `json:"sgst"`
	Cess     float64 `json:"cess"`
	Other    float64 `json:"other"`
	RoundOff float64 `json:"roundOff"`
	Total    float64 `json:"total"`
	Qty      float64 `json:"qty"`
	Gross    float64 `json:"gross,omitempty"`    // qty × rate before discounts
	Discount float64 `json:"discount,omitempty"` // line discounts + bill discount
	BillDisc float64 `json:"billDisc,omitempty"` // bill discount amount
}

type Voucher struct {
	ID        string `json:"id"`
	ClientID  string `json:"clientId"`
	Type      string `json:"type"` // INV PUR CN DN RCPT PYMT
	No        string `json:"no"`
	Date      string `json:"date"` // YYYY-MM-DD
	PartyID   string `json:"partyId"`
	Status    string `json:"status"` // active | cancelled
	CancelWhy string `json:"cancelWhy,omitempty"`

	BillTo        Address `json:"billTo"`
	ShipTo        Address `json:"shipTo"`
	DispatchFrom  Address `json:"dispatchFrom"`
	ShipSame      bool    `json:"shipSame"`
	DispatchSame  bool    `json:"dispatchSame"`
	POS           string  `json:"pos"` // state code
	ReverseCharge bool    `json:"reverseCharge"`
	SupplyKind    string  `json:"supplyKind"` // B2B, SEZWP, SEZWOP, EXPWP, EXPWOP, DEXP (B2C decided by GSTIN)

	// Tally-style header references (printed on the invoice)
	DeliveryNote      string `json:"deliveryNote"`
	PaymentTerms      string `json:"paymentTerms"`
	RefNoDate         string `json:"refNoDate"`
	OtherRefs         string `json:"otherRefs"`
	BuyerOrderNo      string `json:"buyerOrderNo"`
	BuyerOrderDate    string `json:"buyerOrderDate"`
	DispatchDocNo     string `json:"dispatchDocNo"`
	DeliveryNoteDate  string `json:"deliveryNoteDate"`
	DispatchedThrough string `json:"dispatchedThrough"`
	Destination       string `json:"destination"`
	BillOfLading      string `json:"billOfLading"`
	TermsOfDelivery   string `json:"termsOfDelivery"`

	Transport Transport `json:"transport"`
	EwbNo     string    `json:"ewbNo"`
	EwbDate   string    `json:"ewbDate"`
	EwbValid  string    `json:"ewbValid"` // valid until, as shown by the portal
	SignedQR  string    `json:"signedQR"`
	ErrCount  int       `json:"errCount,omitempty"` // compliance errors left when it was saved (reminder mode) // e-invoice signed QR code (JWT) from the IRP - printed as a QR image
	IRN       string    `json:"irn"`
	IrnCancel string    `json:"irnCancel,omitempty"` // date the IRN was cancelled on the IRP
	EwbCancel []EwbCx   `json:"ewbCancel,omitempty"` // e-way bills cancelled on the portal
	AckNo     string    `json:"ackNo"`
	AckDate   string    `json:"ackDate"`

	Lines        []*Line `json:"lines"`
	OtherCharges float64 `json:"otherCharges"`
	BillDiscIn   string  `json:"billDiscIn,omitempty"` // "" amount | "pct" percent – discount on the whole bill, before tax
	BillDisc     float64 `json:"billDisc,omitempty"`   // amount, or % when BillDiscIn = "pct"
	OtherLabel   string  `json:"otherLabel"`
	RoundOff     bool    `json:"roundOff"`
	Totals       Totals  `json:"totals"`

	// Credit / debit note
	OrigNo   string `json:"origNo"`
	OrigDate string `json:"origDate"`
	OrigID   string `json:"origId"`
	Reason   string `json:"reason"`

	// Purchase
	SupplierInvNo   string `json:"supplierInvNo"`
	SupplierInvDate string `json:"supplierInvDate"`
	ITC             string `json:"itc"` // Inputs / Capital goods / Input services / Ineligible

	// Receipt / payment
	Amount     float64  `json:"amount"`
	PayMode    string   `json:"payMode"` // Cash Bank UPI Cheque NEFT RTGS
	BankLedger string   `json:"bankLedger"`
	InstrNo    string   `json:"instrNo"`
	InstrDate  string   `json:"instrDate"`
	Allocs     []*Alloc `json:"allocs"`
	TDS        float64  `json:"tds"`

	Consolidated bool `json:"consolidated,omitempty"` // B2C summary document (month-wise, Table 7)

	// Books → returns: which return period the document goes to, and the lock once that return is filed.
	Hold       bool   `json:"hold,omitempty"`       // kept out of the returns for now (chosen on the filing page)
	HoldReason string `json:"holdReason,omitempty"` // why it was held back (1.15.0)
	FileIn     string `json:"fileIn,omitempty"`     // YYYY-MM: reported in this later return period
	FiledIn    string `json:"filedIn,omitempty"`    // return period it was filed in (GSTR-1: sales / notes, GSTR-3B: purchases) – locked
	FiledOn    int64  `json:"filedOn,omitempty"`    // when it was locked
	FiledARN   string `json:"filedArn,omitempty"`   // ARN of that return
	FiledMatch string `json:"filedMatch,omitempty"` // result of the comparison with the filed return ("" = not compared yet)

	Narration string `json:"narration"`
	CreatedBy string `json:"createdBy"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedBy string `json:"updatedBy"`
	UpdatedAt int64  `json:"updatedAt"`
}

// period: the return period (YYYY-MM) the document is reported in; "" = held back from the returns.
func (v *Voucher) period() string {
	if v.FiledIn != "" {
		return v.FiledIn
	}
	if v.FileIn != "" {
		return v.FileIn
	}
	if v.Hold || len(v.Date) < 7 {
		return ""
	}
	return v.Date[:7]
}

// filedLock: why a filed document can't be changed ("" = it can).
func (v *Voucher) filedLock() string {
	if v.FiledIn == "" {
		return ""
	}
	ret := "GSTR-1"
	if v.Type == "PUR" {
		ret = "GSTR-3B"
	}
	return "This document was filed in " + ret + " of " + fmtMonth(v.FiledIn) + optS(v.FiledARN, " (ARN ") + map[bool]string{true: ")", false: ""}[v.FiledARN != ""] +
		" and is locked. Correct it with a credit / debit note or an amendment (GSTR-1A / next return), or ask the admin to unlock it."
}

func isGoodsVoucher(t string) bool {
	return t == "INV" || t == "PUR" || t == "CN" || t == "DN" || t == "PI" || t == "DC"
}

// Delivery challan purposes (Rule 55): label, e-way bill sub-type, GSTR-1 Table 13 document nature.
var dcReasons = map[string]struct {
	Label, EwbSub string
	Nature        int
}{
	"JOB":      {"Job work", "Job Work", 9},
	"APPROVAL": {"Supply on approval", "Others", 10},
	"LIQGAS":   {"Liquid gas - quantity not known at removal", "Others", 11},
	"OWNUSE":   {"Transfer to own branch / own use", "For Own Use", 12},
	"EXHIB":    {"Exhibition or fair", "Exhibition or Fairs", 12},
	"LINE":     {"Line sales", "Lines Sales", 12},
	"RNK":      {"Recipient not known", "Recipient Not Known", 12},
	"SKD":      {"SKD / CKD / supply in lots", "SKD/CKD/Lots", 12},
	"OTH":      {"Other than by way of supply", "Others", 12},
}

func isOutward(t string) bool { return t == "INV" || t == "CN" || t == "DN" }

var voucherTitles = map[string]string{"DC": "Delivery Challan", "PI": "Proforma Invoice", "INV": "Tax Invoice", "PUR": "Purchase", "CN": "Credit Note", "DN": "Debit Note", "RCPT": "Receipt", "PYMT": "Payment"}

// supplierState is the GST registration state of the supplier of this document.
func supplierState(v *Voucher, c *Client) string {
	if v.Type == "PUR" {
		if v.BillTo.GSTIN != "" && len(v.BillTo.GSTIN) >= 2 {
			return v.BillTo.GSTIN[:2]
		}
		return v.BillTo.StateCode
	}
	return c.StateCode()
}

// isInterState decides IGST vs CGST+SGST.
func isInterState(v *Voucher, c *Client) bool {
	if strings.HasPrefix(v.SupplyKind, "SEZ") || strings.HasPrefix(v.SupplyKind, "EXP") {
		return true
	}
	pos := v.POS
	if v.Type == "PUR" && pos == "" {
		pos = c.StateCode()
	}
	return pos != "" && supplierState(v, c) != pos
}

// compute recalculates every line and the totals (authoritative, also mirrored in the web page).
func compute(v *Voucher, c *Client) {
	if !isGoodsVoucher(v.Type) {
		v.Totals = Totals{Total: r2(v.Amount)}
		return
	}
	inter := isInterState(v, c)
	var t Totals
	// 1. line discounts (amount or %), 2. bill discount shared over the lines in proportion to their value
	net := make([]float64, len(v.Lines))
	var sumNet float64
	for i, l := range v.Lines {
		amt := l.Rate
		if l.Qty != 0 {
			amt = l.Qty * l.Rate
		}
		amt = r2(amt)
		t.Gross += amt
		if l.DiscIn == "pct" {
			l.DiscPct = math.Max(0, math.Min(100, l.DiscPct))
			l.Discount = r2(amt * l.DiscPct / 100)
		} else {
			l.DiscIn, l.DiscPct = "", 0
		}
		net[i] = r2(amt - l.Discount)
		sumNet += net[i]
		l.BillShare = 0
	}
	bill := 0.0
	if v.BillDiscIn == "pct" {
		v.BillDisc = math.Max(0, math.Min(100, v.BillDisc))
		bill = r2(sumNet * v.BillDisc / 100)
	} else {
		v.BillDiscIn = ""
		bill = r2(math.Max(0, math.Min(v.BillDisc, sumNet)))
	}
	if bill > 0 && sumNet > 0 {
		left, last := bill, -1
		for i := range v.Lines {
			if net[i] > 0 {
				last = i
			}
		}
		for i, l := range v.Lines {
			if net[i] <= 0 {
				continue
			}
			if i == last {
				l.BillShare = r2(left)
				break
			}
			l.BillShare = r2(bill * net[i] / sumNet)
			left -= l.BillShare
		}
	}
	t.BillDisc = bill
	for i, l := range v.Lines {
		l.Taxable = r2(net[i] - l.BillShare)
		t.Discount += l.Discount + l.BillShare
		l.IGST, l.CGST, l.SGST = 0, 0, 0
		noTax := v.SupplyKind == "SEZWOP" || v.SupplyKind == "EXPWOP"
		if !noTax {
			if inter {
				l.IGST = r2(l.Taxable * l.GSTRate / 100)
			} else {
				l.CGST = r2(l.Taxable * l.GSTRate / 200)
				l.SGST = l.CGST
			}
		}
		l.Cess = r2(l.Taxable * l.CessRate / 100)
		l.Total = r2(l.Taxable + l.IGST + l.CGST + l.SGST + l.Cess)
		t.Taxable += l.Taxable
		t.IGST += l.IGST
		t.CGST += l.CGST
		t.SGST += l.SGST
		t.Cess += l.Cess
		t.Qty += l.Qty
	}
	t.Taxable, t.IGST, t.CGST, t.SGST, t.Cess = r2(t.Taxable), r2(t.IGST), r2(t.CGST), r2(t.SGST), r2(t.Cess)
	t.Gross, t.Discount = r2(t.Gross), r2(t.Discount)
	t.Other = r2(v.OtherCharges)
	gross := r2(t.Taxable + t.IGST + t.CGST + t.SGST + t.Cess + t.Other)
	if v.RoundOff {
		t.RoundOff = r2(math.Round(gross) - gross)
	}
	t.Total = r2(gross + t.RoundOff)
	t.Qty = r3(t.Qty)
	v.Totals = t
}

/* ---------------- compliance checks ---------------- */

type Issue struct {
	Level string `json:"level"` // error | warn | info
	Field string `json:"field"`
	Msg   string `json:"msg"`
}

type checker struct{ out []Issue }

func (c *checker) err(f, m string)  { c.out = append(c.out, Issue{"error", f, m}) }
func (c *checker) warn(f, m string) { c.out = append(c.out, Issue{"warn", f, m}) }
func (c *checker) info(f, m string) { c.out = append(c.out, Issue{"info", f, m}) }

// validate applies Rule 46 (tax invoice), Sec 34 (notes), e-way bill (Rule 138) and GSTR-1 checks.
func validate(v *Voucher, c *Client, st *Store) []Issue {
	ck := &checker{}
	states := st.stateMap()
	title := voucherTitles[v.Type]

	// document number & date
	if v.No == "" {
		ck.err("no", title+" number is required")
	} else if isOutward(v.Type) && !reDocNo.MatchString(v.No) {
		ck.err("no", "Document number must be at most 16 characters, using only letters, digits, / and - (Rule 46(b))")
	}
	d, ok := parseDate(v.Date)
	if !ok {
		ck.err("date", "Date is required")
	} else {
		if d.After(time.Now().AddDate(0, 0, 1)) {
			ck.err("date", "Date cannot be in the future (portals reject future-dated documents)")
		}
		if c.LockUpto != "" && v.Date <= c.LockUpto {
			ck.err("date", "Books are locked up to "+ddmmyyyy(c.LockUpto, "-")+" (return filed). Ask the admin to unlock.")
		}
	}
	if v.No != "" && ok {
		fy := fyOf(v.Date)
		for _, o := range st.vouchersOf(c.ID) {
			if o.ID != v.ID && o.Type == v.Type && strings.EqualFold(o.No, v.No) && fyOf(o.Date) == fy {
				if v.Type == "PUR" {
					if o.PartyID == v.PartyID {
						ck.err("no", "This supplier's bill number is already entered in FY "+fy)
					}
				} else {
					ck.err("no", "Number "+v.No+" is already used in FY "+fy+" - invoice numbers must be unique per financial year")
				}
			}
		}
	}

	// parties
	if v.BillTo.Name == "" {
		if v.Type == "PUR" || v.Type == "PYMT" {
			ck.err("billTo", "Select the supplier")
		} else {
			ck.err("billTo", "Select the customer (Bill to)")
		}
	}
	if !isGoodsVoucher(v.Type) {
		if v.Amount <= 0 {
			ck.err("amount", "Enter the amount")
		}
		var al float64
		for _, a := range v.Allocs {
			al += a.Amount
		}
		if r2(al) > r2(v.Amount+v.TDS) {
			ck.err("allocs", "Amount adjusted against bills is more than the amount received/paid")
		}
		return ck.out
	}

	if c.GSTIN == "" {
		ck.err("client", "Client GSTIN is missing in the client master")
	} else if g := checkGSTIN(c.GSTIN, states); !g.Valid {
		ck.err("client", "Client GSTIN: "+strings.Join(g.Errors, "; "))
	}
	checkAddr := func(field, label string, a Address, needGSTIN bool) {
		if a.GSTIN != "" {
			if g := checkGSTIN(a.GSTIN, states); !g.Valid {
				ck.err(field, label+" GSTIN: "+strings.Join(g.Errors, "; "))
			} else if a.StateCode != "" && g.StateCode != a.StateCode && a.StateCode != "96" {
				ck.warn(field, label+" state ("+a.StateCode+") differs from the GSTIN state code ("+g.StateCode+")")
			}
		} else if needGSTIN {
			ck.err(field, label+" GSTIN is required")
		}
		if a.StateCode == "" {
			ck.err(field, label+" state is required")
		}
		if a.Addr1 == "" {
			ck.warn(field, label+" address is empty")
		}
		if a.Pin != "" && !rePin.MatchString(a.Pin) {
			ck.err(field, label+" PIN code must be 6 digits")
		} else if a.Pin != "" {
			if p := st.pin(a.Pin); p != nil && p.StateCode != "" && a.StateCode != "" && p.StateCode != a.StateCode {
				ck.warn(field, label+" PIN "+a.Pin+" belongs to "+states[p.StateCode].Name+" in the PIN master")
			}
		}
	}
	if v.Type == "PUR" {
		checkAddr("billTo", "Supplier", v.BillTo, false)
		if v.SupplierInvNo == "" {
			ck.err("supplierInvNo", "Enter the supplier's invoice number")
		}
		if v.BillTo.GSTIN == "" && !v.ReverseCharge {
			ck.info("reverseCharge", "Unregistered supplier: no ITC unless reverse charge applies (Sec 9(4) notified goods/services only)")
		}
	} else {
		checkAddr("billTo", "Bill to", v.BillTo, v.SupplyKind == "SEZWP" || v.SupplyKind == "SEZWOP" || v.SupplyKind == "DEXP")
		if !v.ShipSame {
			checkAddr("shipTo", "Ship to", v.ShipTo, false)
		}
		if !v.DispatchSame {
			checkAddr("dispatchFrom", "Dispatch from", v.DispatchFrom, false)
		}
		if v.BillTo.GSTIN != "" && strings.EqualFold(v.BillTo.GSTIN, c.GSTIN) {
			ck.err("billTo", "Bill to GSTIN is the client's own GSTIN")
		}
	}

	// place of supply (Sec 10 IGST Act)
	if v.POS == "" {
		ck.err("pos", "Place of supply is required")
	} else if _, ok := states[v.POS]; !ok {
		ck.err("pos", "Place of supply state code is not valid")
	} else if v.Type != "PUR" {
		hasGoods := false
		for _, l := range v.Lines {
			if !l.IsService {
				hasGoods = true
			}
		}
		if hasGoods && v.BillTo.StateCode != "" && v.POS != v.BillTo.StateCode && !strings.HasPrefix(v.SupplyKind, "EXP") {
			ck.warn("pos", "For goods, place of supply is normally the Bill-to state (delivery location, or the buyer's state in a bill-to/ship-to sale - Sec 10(1)(a)/(b) IGST Act). Please confirm.")
		}
	}
	if v.BillTo.GSTIN == "" && v.Type != "PUR" && isInterState(v, c) && v.Totals.Total > 100000 {
		ck.info("pos", "Inter-state sale to an unregistered buyer above Rs 1,00,000: reported invoice-wise in GSTR-1 Table 5 (B2CL)")
	}

	// lines & HSN (Notification 78/2020-CT)
	if len(v.Lines) == 0 {
		ck.err("lines", "Add at least one item")
	}
	minHSN := 4
	if c.AATOAbove5Cr {
		minHSN = 6
	}
	b2b := v.BillTo.GSTIN != ""
	d2 := v.Date
	for i, l := range v.Lines {
		f := fmt.Sprintf("lines.%d", i)
		n := fmt.Sprintf("Line %d", i+1)
		if strings.TrimSpace(l.Desc) == "" {
			ck.err(f, n+": description is required")
		} else if c.ItemsFromMaster {
			if it := st.Items[l.ItemID]; l.ItemID == "" || it == nil || it.ClientID != c.ID {
				ck.err(f, n+": pick the item from the list (this client allows only items from the Item master)")
			}
		}
		if l.HSN == "" {
			if b2b || c.AATOAbove5Cr {
				ck.err(f, n+": HSN/SAC code is required")
			} else {
				ck.warn(f, n+": HSN/SAC is optional on B2C invoices for turnover up to Rs 5 crore, but needed for GSTR-1 Table 12")
			}
		} else if !reHSN.MatchString(l.HSN) {
			ck.err(f, n+": HSN/SAC must be 4, 6 or 8 digits")
		} else {
			if (b2b || c.AATOAbove5Cr) && len(l.HSN) < minHSN {
				ck.err(f, fmt.Sprintf("%s: at least %d-digit HSN is mandatory for this client (aggregate turnover %s Rs 5 crore)", n, minHSN, map[bool]string{true: "above", false: "up to"}[c.AATOAbove5Cr]))
			}
			if l.IsService && !strings.HasPrefix(l.HSN, "99") {
				ck.warn(f, n+": services use SAC codes starting with 99")
			}
			if !l.IsService && strings.HasPrefix(l.HSN, "99") {
				ck.warn(f, n+": HSN starting with 99 is a service (SAC) - tick 'Service' for this line")
			}
			if h := st.hsn(l.HSN); h != nil && h.Rate >= 0 && h.Rate != l.GSTRate {
				ck.warn(f, fmt.Sprintf("%s: HSN master rate for %s is %g%%, invoice uses %g%%", n, l.HSN, h.Rate, l.GSTRate))
			}
		}
		validRate := false
		for _, r := range GSTRates {
			if r == l.GSTRate {
				validRate = true
			}
		}
		if !validRate {
			ck.err(f, fmt.Sprintf("%s: %g%% is not a GST rate", n, l.GSTRate))
		} else if (l.GSTRate == 12 || l.GSTRate == 28) && d2 >= gst2Date {
			ck.warn(f, fmt.Sprintf("%s: the %g%% slab was rationalised from 22-Sep-2025 (GST 2.0 - now 5%%/18%%/40%%). Confirm the rate for this HSN.", n, l.GSTRate))
		}
		if !l.IsService && l.Qty <= 0 && v.Type != "CN" && v.Type != "DN" {
			ck.err(f, n+": quantity is required for goods")
		}
		if l.UQC == "" && !l.IsService && l.Qty > 0 {
			ck.err(f, n+": unit (UQC) is required for goods")
		}
		if l.Taxable < 0 {
			ck.err(f, n+": taxable value cannot be negative")
		}
	}
	if v.RoundOff && math.Abs(v.Totals.RoundOff) > 1 {
		ck.err("roundOff", "Round off cannot exceed Rs 1")
	}

	// credit / debit notes (Sec 34)
	if v.Type == "CN" || v.Type == "DN" {
		if v.OrigNo == "" {
			ck.warn("origNo", "Link the original invoice number and date (required on the note and in GSTR-1 for one or more invoices)")
		}
		if v.Reason == "" {
			ck.warn("reason", "State the reason (sales return, rate difference, discount, deficiency etc.)")
		}
		if v.Type == "CN" && v.OrigDate != "" && ok {
			if od, ok2 := parseDate(v.OrigDate); ok2 {
				y := od.Year()
				if od.Month() >= time.April {
					y++
				}
				limit := time.Date(y, time.November, 30, 0, 0, 0, 0, time.UTC)
				if d.After(limit) {
					ck.err("date", "Sec 34(2): a credit note for an invoice of FY "+fyOf(v.OrigDate)+" can be declared only up to 30-Nov-"+strconv.Itoa(y)+" - GST cannot be reduced now")
				}
			}
		}
	}

	// e-invoice (Rule 48(4))
	if isOutward(v.Type) && c.EInvoice && b2b {
		if v.IRN == "" {
			ck.warn("irn", "E-invoice applies to this client: upload the e-invoice JSON on the IRP and enter the IRN / Ack before printing. (AATO >= Rs 10 crore: report within 30 days of the invoice date)")
		}
	}

	// e-way bill (Rule 138)
	// e-way bill is generated by the consignor for the movement of goods: checked on tax invoices only
	// (credit notes for returns / discounts and purchase entries do not need one from this client)
	if v.Type == "INV" || v.Type == "DC" {
		ewbCheck(v, c, st, ck, states)
	}
	if v.Type == "DC" {
		if _, ok := dcReasons[v.Reason]; !ok {
			ck.err("reason", "Choose the purpose of the delivery challan (job work, supply on approval, own branch ...)")
		}
		if v.Reason == "JOB" && isInterState(v, c) && v.EwbNo == "" {
			ck.warn("ewb", "Inter-state movement for job work needs an e-way bill whatever the value (Rule 138(1) proviso)")
		}
	}
	return ck.out
}

func ewbThreshold(v *Voucher, c *Client, states map[string]*State) float64 {
	from := supplierState(v, c)
	if !v.DispatchSame && v.DispatchFrom.StateCode != "" {
		from = v.DispatchFrom.StateCode
	}
	to := v.BillTo.StateCode
	if !v.ShipSame && v.ShipTo.StateCode != "" {
		to = v.ShipTo.StateCode
	}
	if from == to {
		if s := states[from]; s != nil && s.EwbIntra > 0 {
			return s.EwbIntra
		}
	}
	return 50000
}

func ewbCheck(v *Voucher, c *Client, st *Store, ck *checker, states map[string]*State) {
	goodsVal := 0.0
	for _, l := range v.Lines {
		if !l.IsService {
			goodsVal += l.Total
		}
	}
	if goodsVal == 0 {
		return
	}
	th := ewbThreshold(v, c, states)
	needed := goodsVal > th
	tr := v.Transport
	if needed && v.EwbNo == "" && v.Type != "PUR" {
		ck.warn("ewb", fmt.Sprintf("E-way bill required: goods value Rs %s exceeds Rs %s. Export the e-way bill JSON and enter the EWB number after generation.", inr(goodsVal), inr(th)))
	}
	if v.EwbNo != "" && !regexp.MustCompile(`^[0-9]{12}$`).MatchString(v.EwbNo) {
		ck.err("ewbNo", "E-way bill number must be 12 digits")
	}
	if !needed && tr.VehicleNo == "" && tr.TransporterID == "" {
		return
	}
	if tr.Mode == "" && tr.TransporterID == "" {
		ck.warn("transport", "Transport mode or transporter ID is needed for the e-way bill (Part B)")
	}
	if tr.Mode == "1" {
		vn := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(tr.VehicleNo, " ", ""), "-", ""))
		if vn == "" && tr.TransporterID == "" {
			ck.warn("vehicleNo", "Vehicle number is needed for road transport (or give the transporter ID and let them update Part B)")
		} else if vn != "" && !vehicleOK(vn) {
			ck.err("vehicleNo", "Vehicle number format is not accepted by the e-way bill portal (e.g. TN45AB1234)")
		}
	}
	if (tr.Mode == "2" || tr.Mode == "3" || tr.Mode == "4") && tr.DocNo == "" {
		ck.err("transDocNo", "Transport document number (RR / airway bill / bill of lading) is required for rail, air and ship")
	}
	if tr.DocDate != "" && tr.DocDate < v.Date {
		ck.err("transDocDate", "Transport document date cannot be before the invoice date")
	}
	if tr.Distance < 0 || tr.Distance > 4000 {
		ck.err("distance", "Approximate distance must be between 0 and 4000 km (0 = portal calculates PIN-to-PIN)")
	}
	if tr.TransporterID != "" {
		if g := checkGSTIN(tr.TransporterID, states); !g.Valid && !regexp.MustCompile(`^[0-9]{2}[0-9A-Z]{13}$`).MatchString(tr.TransporterID) {
			ck.err("transporterId", "Transporter ID must be a 15-character GSTIN or TRANSIN")
		}
	}
	from := v.DispatchFrom
	if v.DispatchSame {
		from = c.Address()
	}
	to := v.ShipTo
	if v.ShipSame {
		to = v.BillTo
	}
	if !rePin.MatchString(from.Pin) {
		ck.err("dispatchFrom", "Dispatch-from PIN code is required for the e-way bill")
	}
	if !rePin.MatchString(to.Pin) {
		ck.err("shipTo", "Ship-to PIN code is required for the e-way bill")
	}
	if tr.Distance > 0 && from.Pin != "" && from.Pin == to.Pin && tr.Distance > 100 {
		ck.warn("distance", "Same PIN code but distance above 100 km - the portal allows at most 100 km for the same PIN")
	}
	if tr.Distance > 0 {
		days := (tr.Distance + 199) / 200
		if tr.VehicleType == "O" {
			days = (tr.Distance + 19) / 20
		}
		ck.info("ewb", fmt.Sprintf("E-way bill validity for %d km: %d day(s)", tr.Distance, days))
	}
}

// ewbTransactionType: 1 regular, 2 bill-to/ship-to, 3 bill-from/dispatch-from, 4 combination.
func ewbTransactionType(v *Voucher) int {
	switch {
	case !v.ShipSame && !v.DispatchSame:
		return 4
	case !v.ShipSame:
		return 2
	case !v.DispatchSame:
		return 3
	}
	return 1
}

/* ---------------- amount in words (Indian system) ---------------- */

var ones = []string{"", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Nine", "Ten", "Eleven", "Twelve",
	"Thirteen", "Fourteen", "Fifteen", "Sixteen", "Seventeen", "Eighteen", "Nineteen"}
var tens = []string{"", "", "Twenty", "Thirty", "Forty", "Fifty", "Sixty", "Seventy", "Eighty", "Ninety"}

func words99(n int) string {
	if n < 20 {
		return ones[n]
	}
	s := tens[n/10]
	if n%10 > 0 {
		s += " " + ones[n%10]
	}
	return s
}

func wordsInt(n int64) string {
	if n == 0 {
		return "Zero"
	}
	parts := []string{}
	units := []struct {
		v int64
		n string
	}{{10000000, "Crore"}, {100000, "Lakh"}, {1000, "Thousand"}, {100, "Hundred"}}
	for _, u := range units {
		if n >= u.v {
			q := n / u.v
			if u.v == 10000000 && q >= 100 {
				parts = append(parts, wordsInt(q)+" "+u.n)
			} else {
				parts = append(parts, words99(int(q))+" "+u.n)
			}
			n %= u.v
		}
	}
	if n > 0 {
		parts = append(parts, words99(int(n)))
	}
	return strings.Join(parts, " ")
}

func amountInWords(x float64) string {
	x = r2(x)
	neg := x < 0
	if neg {
		x = -x
	}
	rs := int64(x)
	ps := int64(math.Round((x - float64(rs)) * 100))
	s := "INR " + wordsInt(rs)
	if ps > 0 {
		s += " and " + words99(int(ps)) + " Paise"
	}
	s += " Only"
	if neg {
		s = "Minus " + s
	}
	return s
}

// inr formats 2360000 as 23,60,000.00
func inr(x float64) string {
	s := fmtNum(x)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	ip, dp, _ := strings.Cut(s, ".")
	if len(ip) > 3 {
		head, tail := ip[:len(ip)-3], ip[len(ip)-3:]
		var groups []string
		for len(head) > 2 {
			groups = append([]string{head[len(head)-2:]}, groups...)
			head = head[:len(head)-2]
		}
		if head != "" {
			groups = append([]string{head}, groups...)
		}
		ip = strings.Join(groups, ",") + "," + tail
	}
	if neg {
		ip = "-" + ip
	}
	return ip + "." + dp
}

func sortedKeys[M ~map[string]V, V any](m M) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func vehicleOK(vn string) bool {
	if len(vn) < 5 || len(vn) > 20 {
		return false
	}
	for _, re := range ewbVehRe {
		if re.MatchString(vn) {
			return true
		}
	}
	return false
}
