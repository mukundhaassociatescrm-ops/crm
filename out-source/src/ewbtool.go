package main

// Built-in replica of the NIC "EWB Preparation Tool" (EWB_Preparation_Tool_08122025.xlsm):
// same 45 columns as its "eWayBill" sheet, same master codes, same validations (ported from the
// tool's VBA) and the same JSON (version 1.0.0621) that the tool writes for
// ewaybillgst.gov.in > e-Waybill > Generate Bulk.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ewbCol struct{ Key, Head string }

// Columns A..AS exactly as in the tool's eWayBill sheet (row 3).
var ewbCols = []ewbCol{
	{"supplyType", "Supply Type *"}, {"subType", "Sub Type *"}, {"docType", "Doc Type *"}, {"docNo", "Doc No *"}, {"docDate", "Doc Date *"},
	{"transType", "Transaction Type *"}, {"fromName", "From_OtherPartyName"}, {"fromGstin", "From_GSTIN *"}, {"fromAddr1", "From_Address1"},
	{"fromAddr2", "From_Address2"}, {"fromPlace", "From_Place"}, {"dispPin", "Dispatch_Pin Code *"}, {"billFromState", "Bill From_State *"},
	{"dispFromState", "Dispatch From_State *"}, {"toName", "To_OtherPartyName"}, {"toGstin", "To_GSTIN *"}, {"toAddr1", "To_Address1"},
	{"toAddr2", "To_Address2"}, {"toPlace", "To_Place"}, {"shipPin", "Ship To_Pin Code *"}, {"billToState", "Bill To_State *"},
	{"shipToState", "Ship To_State *"}, {"product", "Product"}, {"desc", "Description"}, {"hsn", "HSN *"}, {"unit", "Unit"}, {"qty", "Qty"},
	{"assVal", "Assessable Value *"}, {"taxRate", "Tax Rate (S+C+I+Cess+Cess Non Advol)"}, {"cgst", "CGST Amount"}, {"sgst", "SGST Amount"},
	{"igst", "IGST Amount"}, {"cess", "CESS Amount"}, {"cessNonAdvol", "CESS Non Advol Amount"}, {"others", "Others"},
	{"totInv", "Total Invoice Value *"}, {"transMode", "Trans Mode"}, {"distance", "Distance (Km) *"}, {"transName", "Trans Name"},
	{"transId", "Trans ID"}, {"transDocNo", "Trans DocNo"}, {"transDate", "Trans Date"}, {"vehicleNo", "Vehicle No"},
	{"vehicleType", "Vehicle Type"}, {"subTypeDesc", "Supply_type_desc"},
}

// Master codes from the tool's "Master Codes" sheet.
var (
	ewbSupplyTypes = map[string]string{"Inward": "I", "Outward": "O"}
	ewbSubTypes    = map[string]int{"Supply": 1, "Import": 2, "Export": 3, "Job Work": 4, "For Own Use": 5, "Job work Returns": 6, "Sales Return": 7,
		"Others": 8, "SKD/CKD/Lots": 9, "Lines Sales": 10, "Recipient Not Known": 11, "Exhibition or Fairs": 12}
	ewbSubInward  = []string{"Supply", "Import", "SKD/CKD/Lots", "Job work Returns", "Sales Return", "Exhibition or Fairs", "For Own Use", "Others"}
	ewbSubOutward = []string{"Supply", "Export", "Job Work", "SKD/CKD/Lots", "Recipient Not Known", "For Own Use", "Exhibition or Fairs", "Lines Sales", "Others"}
	ewbDocTypes   = map[string]string{"Tax Invoice": "INV", "Bill of Supply": "BIL", "Bill of Entry": "BOE", "Delivery Challan": "CHL", "Others": "OTH"}
	ewbTransModes = map[string]int{"Road": 1, "Rail": 2, "Air": 3, "Ship/Road cum Ship": 4}
	ewbTranTypes  = map[string]int{"Regular": 1, "Bill To-Ship To": 2, "Bill From-Dispatch From": 3, "Combination of 2 and 3": 4}
	ewbVehTypes   = map[string]string{"Regular": "R", "ODC": "O"}
	ewbStates     = map[string]int{"ANDAMAN AND NICOBAR": 35, "ANDHRA PRADESH": 37, "ARUNACHAL PRADESH": 12, "ASSAM": 18, "BIHAR": 10, "CHANDIGARH": 4,
		"CHHATTISGARH": 22, "DADRA AND NAGAR HAVELI": 26, "DELHI": 7, "GOA": 30, "GUJARAT": 24, "HARYANA": 6, "HIMACHAL PRADESH": 2,
		"JAMMU AND KASHMIR": 1, "JHARKHAND": 20, "KARNATAKA": 29, "KERALA": 32, "LAKSHADWEEP": 31, "LADAKH": 38, "MADHYA PRADESH": 23,
		"MAHARASHTRA": 27, "MANIPUR": 14, "MEGHALAYA": 17, "MIZORAM": 15, "NAGALAND": 13, "ORISSA": 21, "PONDICHERRY": 34, "PUNJAB": 3,
		"RAJASTHAN": 8, "SIKKIM": 11, "TAMIL NADU": 33, "TELANGANA": 36, "TRIPURA": 16, "UTTAR PRADESH": 9, "UTTARAKHAND": 5,
		"WEST BENGAL": 19, "OTHER TERRITORY": 97, "OTHER COUNTRIES": 99}
	ewbUnits = [][2]string{{"BAGS", "BAG"}, {"BALE", "BAL"}, {"BUNDLES", "BDL"}, {"BUCKLES", "BKL"}, {"BILLION OF UNITS", "BOU"}, {"BOX", "BOX"},
		{"BOTTLES", "BTL"}, {"BUNCHES", "BUN"}, {"CANS", "CAN"}, {"CUBIC METERS", "CBM"}, {"CUBIC CENTIMETERS", "CCM"}, {"CENTI METERS", "CMS"},
		{"CARTONS", "CTN"}, {"DOZENS", "DOZ"}, {"DRUMS", "DRM"}, {"GREAT GROSS", "GGK"}, {"GRAMMES", "GMS"}, {"GROSS", "GRS"}, {"GROSS YARDS", "GYD"},
		{"KILOGRAMS", "KGS"}, {"KILOLITRE", "KLR"}, {"KILOMETRE", "KME"}, {"LITRES", "LTR"}, {"MILILITRE", "MLT"}, {"METERS", "MTR"},
		{"METRIC TON", "MTS"}, {"NUMBERS", "NOS"}, {"OTHERS", "OTH"}, {"PACKS", "PAC"}, {"PIECES", "PCS"}, {"PAIRS", "PRS"}, {"QUINTAL", "QTL"},
		{"ROLLS", "ROL"}, {"SETS", "SET"}, {"SQUARE FEET", "SQF"}, {"SQUARE METERS", "SQM"}, {"SQUARE YARDS", "SQY"}, {"TABLETS", "TBS"},
		{"TEN GROSS", "TGM"}, {"THOUSANDS", "THD"}, {"TONNES", "TON"}, {"TUBES", "TUB"}, {"US GALLONS", "UGS"}, {"UNITS", "UNT"}, {"YARDS", "YDS"}}
	// Table 2 of the tool's Validation sheet: allowed Doc Types per Supply / Sub Type.
	ewbDocRule = map[string][]string{
		"O|Supply": {"Tax Invoice", "Bill of Supply"}, "O|Export": {"Tax Invoice", "Bill of Supply"}, "O|Job Work": {"Delivery Challan"},
		"O|SKD/CKD/Lots": {"Tax Invoice", "Bill of Supply", "Delivery Challan"}, "O|Recipient Not Known": {"Delivery Challan", "Others"},
		"O|For Own Use": {"Delivery Challan"}, "O|Exhibition or Fairs": {"Delivery Challan"}, "O|Lines Sales": {"Delivery Challan"},
		"O|Others": {"Delivery Challan", "Others"},
		"I|Supply": {"Tax Invoice", "Bill of Supply"}, "I|Import": {"Bill of Entry"}, "I|SKD/CKD/Lots": {"Bill of Entry", "Tax Invoice", "Bill of Supply", "Delivery Challan"},
		"I|Job work Returns": {"Delivery Challan"}, "I|Sales Return": {"Delivery Challan"}, "I|Exhibition or Fairs": {"Delivery Challan"},
		"I|For Own Use": {"Delivery Challan"}, "I|Others": {"Delivery Challan", "Others"},
	}
	// Vehicle number formats accepted by the tool (prefix match, length 5-20).
	ewbVehRe = []*regexp.Regexp{regexp.MustCompile(`^[A-Z]{2}[0-9]{2}[A-Z]{2}[0-9]{4}`), regexp.MustCompile(`^[A-Z]{2}[0-9]{2}[A-Z][0-9]{4}`),
		regexp.MustCompile(`^[A-Z]{2}[0-9]{6}`), regexp.MustCompile(`^[A-Z]{3}[0-9]{4}`), regexp.MustCompile(`^[A-Z]{2}[0-9]{3}[A-Z][0-9]{4}`),
		regexp.MustCompile(`^DF[0-9A-Z]*`), regexp.MustCompile(`^TM[0-9A-Z]*`), regexp.MustCompile(`^[A-Z]{2}[0-9]{2}[A-Z]{3}[0-9]{4}`),
		regexp.MustCompile(`^BP[0-9A-Z]*`), regexp.MustCompile(`^NP[0-9A-Z]*`)}
	ewbGstinRe   = regexp.MustCompile(`^([0-9]{2}[A-Z]{5}[0-9]{4}[A-Z][0-9A-Z]{3}|[0-9]{2}[A-Z]{4}[0-9]{5}[A-Z][0-9A-Z]{3}|[0-9]{4}[A-Z]{3}[0-9]{5}[0-9A-Z]{3})$`)
	ewbDateRe    = regexp.MustCompile(`^(3[01]|[12][0-9]|0[1-9])[/-](1[0-2]|0[1-9])[/-][0-9]{4}$`)
	ewbPinRe     = regexp.MustCompile(`^[1-9][0-9]{5}$`)
	ewbDocChars  = " abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-/0123456789."
	ewbAddrChars = " abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@#-/,&."
)

func ewbUnitCode(name string) string {
	n := strings.ToUpper(strings.TrimSpace(name))
	for _, u := range ewbUnits {
		if u[0] == n || u[1] == n {
			return u[1]
		}
	}
	return ""
}

func ewbUnitName(code string) string {
	for _, u := range ewbUnits {
		if u[1] == code {
			return u[0]
		}
	}
	return ""
}

var ewbStateByCode = func() map[string]string {
	m := map[string]string{}
	for n, c := range ewbStates {
		m[fmt.Sprintf("%02d", c)] = n
	}
	m["96"] = "OTHER COUNTRIES"
	return m
}()

func onlyChars(s, allowed string) bool {
	for _, r := range s {
		if !strings.ContainsRune(allowed, r) {
			return false
		}
	}
	return true
}

type EwbRow map[string]string

func (r EwbRow) g(k string) string { return strings.TrimSpace(r[k]) }
func (r EwbRow) f(k string) (float64, bool) {
	s := strings.ReplaceAll(r.g(k), ",", "")
	if s == "" {
		return 0, true
	}
	x, err := strconv.ParseFloat(s, 64)
	return x, err == nil
}

type EwbHeader struct {
	Role      string `json:"role"` // Taxpayer | Transporter
	GSTIN     string `json:"gstin"`
	LegalName string `json:"legalName"`
	Address   string `json:"address"`
	Place     string `json:"place"`
	State     string `json:"state"` // tool state name
	Pin       string `json:"pin"`
}

type EwbSheet struct {
	Header EwbHeader `json:"header"`
	Rows   []EwbRow  `json:"rows"`
}

func ewbDocKey(r EwbRow) string {
	return strings.Join([]string{r.g("docNo"), r.g("fromGstin"), r.g("supplyType"), r.g("docDate"), r.g("subType"), r.g("toGstin")}, "|")
}

func parseEwbDate(s string) (time.Time, bool) {
	s = strings.ReplaceAll(strings.TrimSpace(s), "-", "/")
	t, err := time.Parse("02/01/2006", s)
	return t, err == nil
}

// validateEwb ports the tool's errorLog1 checks. Returns one message list per row and sheet-level errors.
func validateEwb(sh *EwbSheet) ([][]string, []string) {
	var top []string
	h := sh.Header
	if !ewbGstinRe.MatchString(strings.ToUpper(h.GSTIN)) {
		top = append(top, "Please enter valid GSTIN/Transporter ID in the header")
	}
	if _, ok := ewbStates[strings.ToUpper(h.State)]; !ok {
		top = append(top, "Please select valid State in the header")
	}
	if !ewbPinRe.MatchString(h.Pin) {
		top = append(top, "Please enter valid PinCode in the header")
	}
	if !onlyChars(h.Address, ewbAddrChars) || !onlyChars(h.Place, ewbAddrChars) {
		top = append(top, "Special Characters(except # / , - &) are not allowed in Address / Place in the header")
	}
	user := strings.ToUpper(h.GSTIN)
	out := make([][]string, len(sh.Rows))
	type docAgg struct {
		rows          []int
		sum, tot, oth float64
		others        map[string]bool
		prods         map[string]bool
		dup           bool
	}
	docs := map[string]*docAgg{}
	var order []string
	for i, r := range sh.Rows {
		var e []string
		add := func(col, msg string) { e = append(e, msg+" (column "+col+")") }
		st := r.g("supplyType")
		stc, okST := ewbSupplyTypes[st]
		if !okST {
			add("A", "Please enter valid Supply Type (Inward / Outward)")
		}
		sub := r.g("subType")
		if okST {
			list := ewbSubOutward
			if stc == "I" {
				list = ewbSubInward
			}
			found := false
			for _, x := range list {
				if x == sub {
					found = true
				}
			}
			if !found {
				add("B", "Please enter valid Sub Type for the Supply Type "+st)
			}
		}
		dt := r.g("docType")
		if _, ok := ewbDocTypes[dt]; !ok {
			add("C", "Please enter valid Doc Type")
		} else if allowed, ok := ewbDocRule[stc+"|"+sub]; ok {
			good := false
			for _, x := range allowed {
				if x == dt {
					good = true
				}
			}
			if !good {
				add("C", fmt.Sprintf("For %s / %s only %s is allowed as Doc Type", st, sub, strings.Join(allowed, " or ")))
			}
		}
		dn := r.g("docNo")
		if dn == "" || len(dn) > 16 || !onlyChars(dn, ewbDocChars) {
			add("D", "Please enter valid Doc No. (max 16 characters: letters, digits, / - .)")
		}
		dd := r.g("docDate")
		if !ewbDateRe.MatchString(dd) {
			add("E", "Please enter valid Date in DD/MM/YYYY format")
		} else if t, ok := parseEwbDate(dd); !ok {
			add("E", "Please enter valid Date")
		} else if t.After(time.Now()) {
			add("E", "Doc Date cannot be a future date")
		}
		tt := r.g("transType")
		if _, ok := ewbTranTypes[tt]; !ok {
			add("F", "Please enter valid Transaction Type")
		}
		if n := r.g("fromName"); n != "" && !onlyChars(n, ewbAddrChars) {
			add("G", "Special characters are not allowed in From_OtherPartyName")
		}
		if n := r.g("toName"); n != "" && !onlyChars(n, ewbAddrChars) {
			add("O", "Special characters are not allowed in To_OtherPartyName")
		}
		fg, tg := strings.ToUpper(r.g("fromGstin")), strings.ToUpper(r.g("toGstin"))
		if fg != "URP" && !ewbGstinRe.MatchString(fg) {
			add("H", "Please enter valid From_GSTIN (or URP)")
		}
		if tg != "URP" && !ewbGstinRe.MatchString(tg) {
			add("P", "Please enter valid To_GSTIN (or URP)")
		}
		if h.Role != "Transporter" {
			if stc == "O" && fg != user {
				add("H", "Your From_GSTIN should match with GSTIN in the header (Outward)")
			}
			if stc == "I" && tg != user {
				add("P", "Your To_GSTIN should match with GSTIN in the header (Inward)")
			}
		}
		if sub == "Export" && tg != "URP" {
			add("P", "For Export, To_GSTIN should be URP")
		}
		if sub == "Import" && fg != "URP" {
			add("H", "For Import, From_GSTIN should be URP")
		}
		for _, x := range [][3]string{{"fromAddr1", "I", "From_Address1"}, {"fromAddr2", "J", "From_Address2"}, {"fromPlace", "K", "From_Place"},
			{"toAddr1", "Q", "To_Address1"}, {"toAddr2", "R", "To_Address2"}, {"toPlace", "S", "To_Place"}, {"product", "W", "Product"},
			{"desc", "X", "Description"}, {"transName", "AM", "Trans Name"}} {
			if !onlyChars(r.g(x[0]), ewbAddrChars) {
				add(x[1], "Special Characters(except # / , - &) are not allowed in "+x[2])
			}
		}
		bfs, dfs, bts, sts := strings.ToUpper(r.g("billFromState")), strings.ToUpper(r.g("dispFromState")), strings.ToUpper(r.g("billToState")), strings.ToUpper(r.g("shipToState"))
		for _, x := range [][3]string{{bfs, "M", "Bill From_State"}, {dfs, "N", "Dispatch From_State"}, {bts, "U", "Bill To_State"}, {sts, "V", "Ship To_State"}} {
			if _, ok := ewbStates[x[0]]; !ok {
				add(x[1], "Please select valid "+x[2])
			}
		}
		if dfs == "OTHER COUNTRIES" {
			add("N", "OTHER COUNTRIES is not allowed for Dispatch From_State")
		}
		if sts == "OTHER COUNTRIES" {
			add("V", "OTHER COUNTRIES is not allowed for Ship To_State")
		}
		if sub == "Export" && stc == "O" && bts != "OTHER COUNTRIES" {
			add("U", "If Sub Type is Export then select Bill To_State as OTHER COUNTRIES")
		}
		if sub == "Import" && stc == "I" && bfs != "OTHER COUNTRIES" {
			add("M", "If Sub Type is Import then select Bill From_State as OTHER COUNTRIES")
		}
		switch tt {
		case "Regular":
			if bfs != dfs {
				add("N", "If Transaction Type is Regular, Bill From_State and Dispatch From_State should be same")
			}
			if bts != sts {
				add("V", "If Transaction Type is Regular, Bill To_State and Ship To_State should be same")
			}
		case "Bill To-Ship To":
			if bfs != dfs {
				add("N", "If Transaction Type is Bill to-Ship to, Bill From_State and Dispatch From_State should be same")
			}
		case "Bill From-Dispatch From":
			if bts != sts {
				add("V", "If Transaction Type is Bill from-Dispatch from, Bill To_State and Ship To_State should be same")
			}
		}
		if fg != "URP" && len(fg) == 15 && fg[0] >= '0' && fg[0] <= '9' {
			if c, ok := ewbStates[bfs]; ok && fmt.Sprintf("%02d", c) != fg[:2] {
				add("M", "Your From_Gstin state code should match with the Bill From_State code")
			}
		}
		if tg != "URP" && len(tg) == 15 && tg[0] >= '0' && tg[0] <= '9' {
			if c, ok := ewbStates[bts]; ok && fmt.Sprintf("%02d", c) != tg[:2] {
				add("U", "Your To_Gstin state code should match with the Bill To_State code")
			}
		}
		dp, sp := r.g("dispPin"), r.g("shipPin")
		if !ewbPinRe.MatchString(dp) {
			add("L", "Please enter valid Dispatch_Pin Code")
		} else if dfs == "OTHER TERRITORY" && dp != "999999" {
			add("L", "If Dispatch From_State is OTHER TERRITORY then Dispatch_Pin Code should be 999999")
		}
		if !ewbPinRe.MatchString(sp) {
			add("T", "Please enter valid Ship To_Pin Code")
		} else if sts == "OTHER TERRITORY" && sp != "999999" {
			add("T", "If Ship To_State is OTHER TERRITORY then Ship To_Pin Code should be 999999")
		}
		hs := r.g("hsn")
		if !reHSN.MatchString(hs) {
			add("Y", "Please enter valid HSN Code (4, 6 or 8 digits)")
		}
		if u := r.g("unit"); u != "" && ewbUnitCode(u) == "" {
			add("Z", "Please select valid Unit from the list")
		}
		if q, ok := r.f("qty"); !ok || q < 0 {
			add("AA", "Please enter valid Quantity")
		}
		av, okAV := r.f("assVal")
		if !okAV || r.g("assVal") == "" || av < 0 {
			add("AB", "Please enter valid Assessable Value")
		}
		if rt := r.g("taxRate"); rt != "" {
			p := strings.Split(rt, "+")
			if len(p) != 5 {
				add("AC", "Please enter Tax Rate in the form SGST+CGST+IGST+CESS+Cess Non Advol, e.g. 9+9+0+0+0")
			} else {
				lim := []float64{100, 100, 100, 999, 1e9}
				nm := []string{"SGST", "CGST", "IGST", "CESS", "Cess Non Advol"}
				for k, x := range p {
					v, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
					if err != nil || v < 0 || v >= lim[k] {
						add("AC", nm[k]+" rate is not valid")
					}
				}
			}
		}
		for _, x := range [][3]string{{"cgst", "AD", "CGST Amount"}, {"sgst", "AE", "SGST Amount"}, {"igst", "AF", "IGST Amount"}, {"cess", "AG", "CESS Amount"},
			{"cessNonAdvol", "AH", "CESS Non Advol Amount"}, {"others", "AI", "Others Amount"}} {
			if _, ok := r.f(x[0]); !ok {
				add(x[1], "Please enter valid "+x[2])
			}
		}
		ti, okTI := r.f("totInv")
		if !okTI || r.g("totInv") == "" || ti < 0 {
			add("AJ", "Please enter valid Total Invoice Value")
		}
		tm := r.g("transMode")
		if tm != "" {
			if _, ok := ewbTransModes[tm]; !ok {
				add("AK", "Please enter valid Trans Mode")
			}
		}
		if d := r.g("distance"); d == "" || !onlyChars(d, "0123456789") || atoiSafe(d) > 4000 {
			add("AL", "Only numbers are allowed and Distance <= 4000 (0 = portal calculates)")
		}
		if id := strings.ToUpper(r.g("transId")); id != "" && !ewbGstinRe.MatchString(id) {
			add("AN", "Please enter valid Trans ID")
		}
		if n := r.g("transDocNo"); n != "" && (len(n) > 15 || !onlyChars(n, ewbDocChars)) {
			add("AO", "Please enter valid Trans DocNo.")
		}
		td := r.g("transDate")
		if td != "" {
			if !ewbDateRe.MatchString(td) {
				add("AP", "Please enter valid Trans Date in DD/MM/YYYY format")
			} else if t1, ok1 := parseEwbDate(td); ok1 {
				if t0, ok0 := parseEwbDate(dd); ok0 && t1.Before(t0) {
					add("AP", "Trans Date cannot be before Doc Date")
				}
			}
		}
		vn := strings.ToUpper(strings.ReplaceAll(r.g("vehicleNo"), " ", ""))
		if vn != "" {
			if len(vn) < 5 || len(vn) > 20 {
				add("AQ", "Please enter valid Vehicle No. of length Min 5 and Max 20")
			} else {
				ok := false
				for _, re := range ewbVehRe {
					if re.MatchString(vn) {
						ok = true
					}
				}
				if !ok {
					add("AQ", "Please enter valid Vehicle No. (e.g. TN45AB1234)")
				}
			}
		}
		vt := r.g("vehicleType")
		if vt != "" {
			if _, ok := ewbVehTypes[vt]; !ok {
				add("AR", "Please enter valid Vehicle Type (Regular / ODC)")
			}
		}
		if tm == "Rail" || tm == "Air" {
			if r.g("transDocNo") == "" || td == "" {
				add("AO", "If Trans Mode is Rail/Air then enter Trans DocNo and Trans Date")
			}
			if vt == "ODC" {
				add("AR", "If Trans Mode is Rail/Air then Vehicle Type must be Regular")
			}
		}
		if tm == "Ship/Road cum Ship" && vt == "Regular" {
			add("AR", "If Trans Mode is Ship/Road cum Ship then select Vehicle Type as ODC")
		}
		if (tm == "Road" || tm == "Ship/Road cum Ship" || tm == "") && td == "" && r.g("transDocNo") != "" {
			add("AP", "Please enter Trans Date as Trans DocNo is entered")
		}
		out[i] = e

		// per-document aggregates
		k := ewbDocKey(r)
		d := docs[k]
		if d == nil {
			d = &docAgg{others: map[string]bool{}, prods: map[string]bool{}}
			docs[k] = d
			order = append(order, k)
		}
		d.rows = append(d.rows, i)
		c1, _ := r.f("cgst")
		c2, _ := r.f("sgst")
		c3, _ := r.f("igst")
		c4, _ := r.f("cess")
		c5, _ := r.f("cessNonAdvol")
		d.sum += av + c1 + c2 + c3 + c4 + c5
		ot, _ := r.f("others")
		d.oth = ot
		d.others[r.g("others")] = true
		d.tot = ti
		pk := strings.ToUpper(r.g("product") + "|" + r.g("desc") + "|" + hs + "|" + r.g("qty") + "|" + r.g("assVal"))
		if d.prods[pk] {
			d.dup = true
		}
		d.prods[pk] = true
	}
	for _, k := range order {
		d := docs[k]
		first := d.rows[0]
		no := sh.Rows[first].g("docNo")
		if len(d.others) > 1 {
			out[first] = append(out[first], "Enter the same Others value on every item row of Doc No "+no)
		}
		if d.dup {
			out[first] = append(out[first], "Duplicate products in Doc No "+no+" - change Product or Description")
		}
		if len(d.rows) > 250 {
			out[first] = append(out[first], "More than 250 items in Doc No "+no)
		}
		if tot := r2(d.sum + d.oth); tot-d.tot > 2 {
			out[first] = append(out[first], fmt.Sprintf("Sum of Assessable value, taxes, cess and Others (%s) exceeds the Total Invoice Value (%s) for Doc No %s", inr(tot), inr(d.tot), no))
		}
	}
	return out, top
}

// ordered JSON object (the portal does not care, but the file then matches the tool line by line)
type okv struct {
	k string
	v any
}
type ojson []okv

func (o ojson) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, x := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(x.k)
		b.Write(kb)
		b.WriteByte(':')
		switch v := x.v.(type) {
		case float64:
			b.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
		default:
			vb, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			b.Write(vb)
		}
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func ewbNum(r EwbRow, k string) float64 { v, _ := r.f(k); return v }

func toolDate(s string) string {
	if t, ok := parseEwbDate(s); ok {
		return t.Format("02/01/2006")
	}
	return s
}

// buildEwbJSON writes the same structure as the tool's "Generate JSON" button.
func buildEwbJSON(sh *EwbSheet) ojson {
	user := strings.ToUpper(sh.Header.GSTIN)
	groups := map[string][]EwbRow{}
	var order []string
	for _, r := range sh.Rows {
		k := ewbDocKey(r)
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	bills := []ojson{}
	for _, k := range order {
		rows := groups[k]
		r := rows[0]
		stc := ewbSupplyTypes[r.g("supplyType")]
		st := func(name string) float64 { return float64(ewbStates[strings.ToUpper(name)]) }
		b := ojson{{"userGstin", user}, {"supplyType", stc}, {"subSupplyType", float64(ewbSubTypes[r.g("subType")])}, {"subSupplyDesc", r.g("subTypeDesc")},
			{"docType", ewbDocTypes[r.g("docType")]}, {"docNo", strings.ReplaceAll(r.g("docNo"), `"`, "")}, {"docDate", toolDate(r.g("docDate"))},
			{"transType", float64(ewbTranTypes[r.g("transType")])}}
		fromG, toG := strings.ToUpper(r.g("fromGstin")), strings.ToUpper(r.g("toGstin"))
		if stc == "O" {
			fromG = user
		} else {
			toG = user
		}
		b = append(b, ojson{{"fromGstin", fromG}, {"fromTrdName", r.g("fromName")}, {"fromAddr1", r.g("fromAddr1")}, {"fromAddr2", r.g("fromAddr2")},
			{"fromPlace", r.g("fromPlace")}, {"fromPincode", float64(atoiSafe(r.g("dispPin")))}, {"fromStateCode", st(r.g("billFromState"))},
			{"actualFromStateCode", st(r.g("dispFromState"))}, {"toGstin", toG}, {"toTrdName", r.g("toName")}, {"toAddr1", r.g("toAddr1")},
			{"toAddr2", r.g("toAddr2")}, {"toPlace", r.g("toPlace")}, {"toPincode", float64(atoiSafe(r.g("shipPin")))}, {"toStateCode", st(r.g("billToState"))},
			{"actualToStateCode", st(r.g("shipToState"))}}...)
		var sAss, sC, sS, sI, sCs, sNA float64
		mainHSN, mainVal := "", -1.0
		items := []ojson{}
		for n, x := range rows {
			av := ewbNum(x, "assVal")
			sAss += av
			sC += ewbNum(x, "cgst")
			sS += ewbNum(x, "sgst")
			sI += ewbNum(x, "igst")
			sCs += ewbNum(x, "cess")
			sNA += ewbNum(x, "cessNonAdvol")
			lineVal := av + ewbNum(x, "cgst") + ewbNum(x, "sgst") + ewbNum(x, "igst") + ewbNum(x, "cess") + ewbNum(x, "cessNonAdvol")
			if lineVal > mainVal {
				mainHSN, mainVal = x.g("hsn"), lineVal
			}
			rates := []float64{-1, -1, -1, -1, -1}
			if rt := x.g("taxRate"); rt != "" {
				for i, p := range strings.Split(rt, "+") {
					if i < 5 {
						rates[i], _ = strconv.ParseFloat(strings.TrimSpace(p), 64)
					}
				}
			}
			items = append(items, ojson{{"itemNo", float64(n + 1)}, {"productName", x.g("product")}, {"productDesc", x.g("desc")}, {"hsnCode", x.g("hsn")},
				{"quantity", ewbNum(x, "qty")}, {"qtyUnit", ewbUnitCode(x.g("unit"))}, {"taxableAmount", av},
				{"sgstRate", rates[0]}, {"cgstRate", rates[1]}, {"igstRate", rates[2]}, {"cessRate", rates[3]}, {"cessNonAdvol", rates[4]}})
		}
		tm := r.g("transMode")
		mode := 1.0
		if c, ok := ewbTransModes[tm]; ok {
			mode = float64(c)
		}
		veh := strings.ToUpper(strings.ReplaceAll(r.g("vehicleNo"), " ", ""))
		if tm == "Rail" || tm == "Air" {
			veh = ""
		}
		vt := "R"
		if c, ok := ewbVehTypes[r.g("vehicleType")]; ok && (tm == "Road" || tm == "") {
			vt = c
		} else if tm == "Ship/Road cum Ship" {
			vt = "O"
		}
		td := ""
		if r.g("transDate") != "" {
			td = toolDate(r.g("transDate"))
		}
		b = append(b, ojson{{"totalValue", r2(sAss)}, {"cgstValue", r2(sC)}, {"sgstValue", r2(sS)}, {"igstValue", r2(sI)}, {"cessValue", r2(sCs)},
			{"TotNonAdvolVal", r2(sNA)}, {"OthValue", ewbNum(r, "others")}, {"totInvValue", ewbNum(r, "totInv")},
			{"transMode", mode}, {"transDistance", float64(atoiSafe(r.g("distance")))}, {"transporterName", r.g("transName")},
			{"transporterId", strings.ToUpper(r.g("transId"))}, {"transDocNo", r.g("transDocNo")}, {"transDocDate", td}, {"vehicleNo", veh},
			{"vehicleType", vt}, {"mainHsnCode", float64(atoiSafe(mainHSN))}, {"itemList", items}}...)
		bills = append(bills, b)
	}
	return ojson{{"version", "1.0.0621"}, {"billLists", bills}}
}

// rowsFromInvoices fills the tool sheet from saved tax invoices (one row per item line).
// rowsFromInvoices: e-way bill rows from invoices / challans. forPrint (1.32.1): also documents that already have
// an e-way bill – used to print an e-way bill already made.
func (a *App) rowsFromInvoices(c *Client, list []*Voucher, forPrint ...bool) (EwbHeader, []EwbRow, []string) {
	printing := len(forPrint) > 0 && forPrint[0]
	ca := c.Address()
	hdr := EwbHeader{Role: "Taxpayer", GSTIN: c.GSTIN, LegalName: firstNonEmpty(c.LegalName, c.Name),
		Address: ewbClean(strings.Trim(ca.Addr1+", "+ca.Addr2, ", "), 120), Place: ewbClean(firstNonEmpty(ca.City, ca.District), 50),
		State: ewbStateByCode[c.StateCode()], Pin: ca.Pin}
	var rows []EwbRow
	var skipped []string
	subName := map[string]string{"1": "Supply", "3": "Export", "4": "Job Work", "5": "For Own Use", "8": "Others"}
	ttName := map[int]string{1: "Regular", 2: "Bill To-Ship To", 3: "Bill From-Dispatch From", 4: "Combination of 2 and 3"}
	vtName := map[string]string{"R": "Regular", "O": "ODC"}
	modeName := map[string]string{"1": "Road", "2": "Rail", "3": "Air", "4": "Ship/Road cum Ship"}
	for _, v := range list {
		if (v.Type != "INV" && v.Type != "DC") || v.Status == "cancelled" {
			continue
		}
		if v.EwbNo != "" && !printing {
			skipped = append(skipped, v.No+" (e-way bill "+v.EwbNo+" already entered)")
			continue
		}
		disp := ca
		if !v.DispatchSame {
			disp = v.DispatchFrom
		}
		ship := v.BillTo
		if !v.ShipSame {
			ship = v.ShipTo
		}
		sub := firstNonEmpty(subName[v.Transport.SubSupplyType], "Supply")
		docType, subDesc := "Tax Invoice", ""
		if v.Type == "DC" {
			docType, sub = "Delivery Challan", firstNonEmpty(dcReasons[v.Reason].EwbSub, "Others")
			if sub == "Others" {
				subDesc = firstNonEmpty(dcReasons[v.Reason].Label, "Delivery challan")
			}
		}
		if strings.HasPrefix(v.SupplyKind, "EXP") {
			sub = "Export"
		}
		toG := firstNonEmpty(v.BillTo.GSTIN, "URP")
		billTo := ewbStateByCode[firstNonEmpty(v.BillTo.StateCode, v.POS)]
		if sub == "Export" {
			toG, billTo = "URP", "OTHER COUNTRIES"
		}
		inter := isInterState(v, c)
		tr := v.Transport
		oth := r2(v.Totals.Other + v.Totals.RoundOff)
		for _, l := range v.Lines {
			rt := "0+0+0"
			if inter {
				rt = "0+0+" + fmtRate(l.GSTRate)
			} else {
				rt = fmtRate(l.GSTRate/2) + "+" + fmtRate(l.GSTRate/2) + "+0"
			}
			rt += "+" + fmtRate(l.CessRate) + "+0"
			unit := ewbUnitName(firstNonEmpty(l.UQC, "OTH"))
			row := EwbRow{
				"supplyType": "Outward", "subType": sub, "subTypeDesc": subDesc, "docType": docType, "docNo": v.No, "docDate": ddmmyyyy(v.Date, "/"),
				"transType": ttName[ewbTransactionType(v)], "fromName": firstNonEmpty(c.LegalName, c.Name), "fromGstin": c.GSTIN,
				"fromAddr1": disp.Addr1, "fromAddr2": disp.Addr2, "fromPlace": firstNonEmpty(disp.City, disp.District), "dispPin": disp.Pin,
				"billFromState": ewbStateByCode[c.StateCode()], "dispFromState": ewbStateByCode[firstNonEmpty(disp.StateCode, c.StateCode())],
				"toName": firstNonEmpty(v.BillTo.LegalName, v.BillTo.Name), "toGstin": toG, "toAddr1": ship.Addr1, "toAddr2": ship.Addr2,
				"toPlace": firstNonEmpty(ship.City, ship.District), "shipPin": ship.Pin, "billToState": billTo,
				"shipToState": ewbStateByCode[firstNonEmpty(ship.StateCode, v.POS)],
				"product":     trunc(l.Desc, 100), "desc": trunc(firstNonEmpty(l.Detail, l.Desc), 100), "hsn": l.HSN, "unit": unit,
				"qty": fmtRate(l.Qty), "assVal": fmtNum(l.Taxable), "taxRate": rt, "cgst": fmtNum(l.CGST), "sgst": fmtNum(l.SGST),
				"igst": fmtNum(l.IGST), "cess": fmtNum(l.Cess), "cessNonAdvol": "0", "others": fmtNum(oth), "totInv": fmtNum(v.Totals.Total),
				"transMode": modeName[firstNonEmpty(tr.Mode, "1")], "distance": strconv.Itoa(tr.Distance), "transName": tr.TransporterName,
				"transId": tr.TransporterID, "transDocNo": tr.DocNo, "transDate": ddmmyyyyOrEmpty(tr.DocDate), "vehicleNo": tr.VehicleNo,
				"vehicleType": vtName[firstNonEmpty(tr.VehicleType, "R")], "_voucher": v.ID,
			}
			for k, lim := range map[string]int{"fromName": 100, "fromAddr1": 120, "fromAddr2": 120, "fromPlace": 50, "toName": 100, "toAddr1": 120,
				"toAddr2": 120, "toPlace": 50, "product": 100, "desc": 100, "transName": 100} {
				row[k] = ewbClean(row[k], lim)
			}
			rows = append(rows, row)
		}
	}
	return hdr, rows, skipped
}

// ewbClean replaces characters the portal rejects (e.g. ":" in "MODEL: X") with spaces.
func ewbClean(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(ewbAddrChars, r) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return trunc(strings.Join(strings.Fields(b.String()), " "), max)
}

func fmtRate(x float64) string { return strconv.FormatFloat(r3(x), 'f', -1, 64) }
func ddmmyyyyOrEmpty(d string) string {
	if d == "" {
		return ""
	}
	return ddmmyyyy(d, "/")
}

/* ---------------- HTTP ---------------- */

func (a *App) ewbMeta(w http.ResponseWriter, r *http.Request, u *User) {
	states := make([]string, 0, len(ewbStates))
	for n := range ewbStates {
		states = append(states, n)
	}
	sort.Strings(states)
	units := make([]string, 0, len(ewbUnits))
	for _, x := range ewbUnits {
		units = append(units, x[0])
	}
	cols := make([]map[string]string, 0, len(ewbCols))
	for i, c := range ewbCols {
		cols = append(cols, map[string]string{"key": c.Key, "head": c.Head, "col": colName(i)})
	}
	jsonOut(w, 200, map[string]any{"cols": cols, "states": states, "units": units, "subOutward": ewbSubOutward, "subInward": ewbSubInward,
		"docTypes":  []string{"Tax Invoice", "Bill of Supply", "Bill of Entry", "Delivery Challan", "Others"},
		"tranTypes": []string{"Regular", "Bill To-Ship To", "Bill From-Dispatch From", "Combination of 2 and 3"},
		"modes":     []string{"Road", "Rail", "Air", "Ship/Road cum Ship"}, "vehTypes": []string{"Regular", "ODC"}, "version": "1.0.0621"})
}

func (a *App) ewbLoad(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[q.Get("client")]
	if c == nil {
		fail(w, 400, "Select a client.")
		return
	}
	var list []*Voucher
	ids := map[string]bool{}
	for _, id := range strings.Split(q.Get("ids"), ",") {
		if id != "" {
			ids[id] = true
		}
	}
	states := a.st.stateMap()
	for _, v := range a.st.vouchersOf(c.ID) {
		if len(ids) > 0 {
			if ids[v.ID] {
				list = append(list, v)
			}
			continue
		}
		if v.Date >= q.Get("from") && (q.Get("to") == "" || v.Date <= q.Get("to")) {
			goods := 0.0
			for _, l := range v.Lines {
				if !l.IsService {
					goods += l.Total
				}
			}
			if goods > ewbThreshold(v, c, states) {
				list = append(list, v)
			}
		}
	}
	hdr, rows, skipped := a.rowsFromInvoices(c, list)
	if rows == nil {
		rows = []EwbRow{}
	}
	jsonOut(w, 200, map[string]any{"header": hdr, "rows": rows, "skipped": skipped})
}

func (a *App) ewbValidate(w http.ResponseWriter, r *http.Request, u *User) {
	var sh EwbSheet
	if readBody(r, &sh) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	errs, top := validateEwb(&sh)
	n := len(top)
	for _, e := range errs {
		n += len(e)
	}
	jsonOut(w, 200, map[string]any{"rowErrors": errs, "errors": top, "count": n, "docs": countDocs(sh.Rows)})
}

func countDocs(rows []EwbRow) int {
	m := map[string]bool{}
	for _, r := range rows {
		m[ewbDocKey(r)] = true
	}
	return len(m)
}

func (a *App) ewbGenerate(w http.ResponseWriter, r *http.Request, u *User) {
	var sh EwbSheet
	if readBody(r, &sh) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	errs, top := validateEwb(&sh)
	n := len(top)
	for _, e := range errs {
		n += len(e)
	}
	if n > 0 {
		jsonOut(w, 422, map[string]any{"error": fmt.Sprintf("%d error(s) - fix the rows marked in red, then generate again.", n), "rowErrors": errs, "errors": top})
		return
	}
	if len(sh.Rows) == 0 {
		fail(w, 400, "There are no rows.")
		return
	}
	b, _ := json.MarshalIndent(buildEwbJSON(&sh), "", "  ")
	sendFile(w, "E-WayBill_JSON_"+strings.ToUpper(sh.Header.GSTIN)+"_"+time.Now().Format("20060102_1504")+".json", b)
}

// ewbImport reads a filled official tool (.xlsm/.xlsx, sheet "eWayBill") or a CSV with the same columns.
func (a *App) ewbImport(w http.ResponseWriter, r *http.Request, u *User) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	f, _, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "Attach the filled EWB Preparation Tool (.xlsm / .xlsx) or a CSV.")
		return
	}
	data, _ := io.ReadAll(f)
	var table [][]string
	if len(data) > 2 && data[0] == 'P' && data[1] == 'K' {
		table, err = readXLSXSheet(data, "eWayBill")
	} else {
		table, err = readCSV(data)
	}
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	hdrRow := -1
	idx := map[string]int{}
	for i := 0; i < len(table) && i < 10; i++ {
		m := map[string]int{}
		for c, h := range table[i] {
			for _, col := range ewbCols {
				if normHead(h) == normHead(col.Head) {
					m[col.Key] = c
				}
			}
		}
		if len(m) >= 20 {
			hdrRow, idx = i, m
			break
		}
	}
	if hdrRow < 0 {
		fail(w, 400, "Could not find the tool's column headings (Supply Type *, Sub Type *, Doc Type * ...).")
		return
	}
	var sh EwbSheet
	// header text boxes are ActiveX controls in the tool and are not stored in the sheet; use the client
	for _, row := range table[hdrRow+1:] {
		er := EwbRow{}
		empty := true
		for _, col := range ewbCols {
			if c, ok := idx[col.Key]; ok && c < len(row) {
				v := strings.TrimSpace(row[c])
				if (col.Key == "docDate" || col.Key == "transDate") && v != "" && !strings.Contains(v, "/") && !strings.Contains(v, "-") {
					if n, err := strconv.ParseFloat(v, 64); err == nil { // Excel serial date
						v = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(n)).Format("02/01/2006")
					}
				}
				er[col.Key] = v
				if v != "" {
					empty = false
				}
			}
		}
		if !empty {
			sh.Rows = append(sh.Rows, er)
		}
	}
	jsonOut(w, 200, map[string]any{"rows": sh.Rows})
}

// ewbExcel writes the rows with the tool's exact headings (to paste into the official tool if ever needed).
func (a *App) ewbExcel(w http.ResponseWriter, r *http.Request, u *User) {
	var sh EwbSheet
	if readBody(r, &sh) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	s := Sheet{Name: "eWayBill"}
	for _, c := range ewbCols {
		s.Header = append(s.Header, c.Head)
	}
	for _, rw := range sh.Rows {
		var row []any
		for _, c := range ewbCols {
			row = append(row, rw[c.Key])
		}
		s.Rows = append(s.Rows, row)
	}
	var buf bytes.Buffer
	writeXLSX(&buf, []Sheet{s})
	sendFile(w, "EWB_rows_"+time.Now().Format("20060102_1504")+".xlsx", buf.Bytes())
}

// ewbSaveNos records the EWB numbers returned by the portal back on the invoices.
func (a *App) ewbSaveNos(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Items []struct{ VoucherID, EwbNo, EwbDate string }
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	n := 0
	for _, it := range in.Items {
		v := a.st.Vouchers[it.VoucherID]
		no := strings.ReplaceAll(it.EwbNo, " ", "")
		if v == nil || no == "" || !u.canClient(v.ClientID) {
			continue
		}
		if !regexp.MustCompile(`^[0-9]{12}$`).MatchString(no) {
			fail(w, 400, "E-way bill number "+it.EwbNo+" must be 12 digits.")
			return
		}
		v.EwbNo, v.EwbDate, v.UpdatedBy, v.UpdatedAt = no, it.EwbDate, u.Name, now()
		n++
	}
	a.st.persist("vouchers")
	jsonOut(w, 200, map[string]int{"saved": n})
}
