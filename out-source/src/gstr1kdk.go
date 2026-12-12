package main

// GSTR-1 in the KDK Excel template (one row per invoice line: invoice, tax and HSN detail).
// The original template (formats, frozen panes, drop-down lists, master sheet) is filled in place.

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

//go:embed assets/gstr1_kdk.xlsx
var kdkTemplate []byte

var kdkUQC = strings.Split("BAG-BAGS|BAL-BALE|BDL-BUNDLES|BKL-BUCKLES|BOU-BILLION OF UNITS|BOX-BOX|BTL-BOTTLES|BUN-BUNCHES|CAN-CANS|CBM-CUBIC METERS|CCM-CUBIC CENTIMETERS|CMS-CENTIMETERS|CTN-CARTONS|DOZ-DOZENS|DRM-DRUMS|GGK-GREAT GROSS|GMS-GRAMMES|GRS-GROSS|GYD-GROSS YARDS|KGS-KILOGRAMS|KLR-KILOLITRE|KME-KILOMETRE|LTR-LITRES|MLT-MILILITRE|MTR-METERS|MTS-METRIC TON|NOS-NUMBERS|PAC-PACKS|PCS-PIECES|PRS-PAIRS|QTL-QUINTAL|ROL-ROLLS|SET-SETS|SQF-SQUARE FEET|SQM-SQUARE METERS|SQY-SQUARE YARDS|TBS-TABLETS|TGM-TEN GROSS|THD-THOUSANDS|TON-TONNES|TUB-TUBES|UGS-US GALLONS|UNT-UNITS|YDS-YARDS|OTH-OTHERS", "|")

var kdkPOS = func() map[string]string {
	m := map[string]string{}
	for _, s := range strings.Split("01-Jammu & Kashmir|02-Himachal Pradesh|03-Punjab|04-Chandigarh|05-Uttarakhand|06-Haryana|07-Delhi|08-Rajasthan|09-Uttar Pradesh|10-Bihar|11-Sikkim|12-Arunachal Pradesh|13-Nagaland|14-Manipur|15-Mizoram|16-Tripura|17-Meghalaya|18-Assam|19-West Bengal|20-Jharkhand|21-Odisha|22-Chhattisgarh|23-Madhya Pradesh|24-Gujarat|25-Daman & Diu|26-Dadra & Nagar Haveli & Daman & Diu |27-Maharashtra|29-Karnataka|30-Goa|31-Lakshdweep|32-Kerala|33-Tamil Nadu|34-Puducherry|35-Andaman & Nicobar Islands|36-Telangana|37-Andhra Pradesh|38-Ladakh|96-Foreign Country|97-Other Territory", "|") {
		m[s[:2]] = s
	}
	return m
}()

func kdkUQCOf(u string) string {
	u = strings.ToUpper(strings.TrimSpace(u))
	for _, x := range kdkUQC {
		if strings.HasPrefix(x, u+"-") {
			return x
		}
	}
	if u == "" {
		return ""
	}
	return "OTH-OTHERS"
}

func excelSerial(d string) float64 {
	t, err := time.Parse("2006-01-02", d)
	if err != nil {
		return 0
	}
	return t.Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)).Hours() / 24
}

// kdkRows: one row per invoice line, values keyed by column letter.
func kdkRows(c *Client, list []*Voucher) []map[string]any {
	var rows []map[string]any
	for _, v := range list {
		if v.Status == "cancelled" || (v.Type != "INV" && v.Type != "CN" && v.Type != "DN") {
			continue
		}
		reg := v.BillTo.GSTIN != ""
		inter := isInterState(v, c)
		exp := v.SupplyKind == "EXPWP" || v.SupplyKind == "EXPWOP"
		doc, invType, noteUnreg, expType := "", "", "", ""
		sign := 1.0
		switch {
		case v.Type == "INV" && exp:
			doc = "Export"
			expType = map[bool]string{true: "WPAY", false: "WOPAY"}[v.SupplyKind == "EXPWP"]
		case v.Type == "INV" && reg:
			doc = "B2B"
		case v.Type == "INV" && inter && !v.Consolidated && v.Totals.Total > 100000:
			doc = "B2CL"
		case v.Type == "INV":
			doc = "B2CS"
		case reg:
			doc = v.Type
		case exp:
			doc, noteUnreg = v.Type, v.SupplyKind
		case inter && !v.Consolidated && v.Totals.Total > 100000:
			doc, noteUnreg = v.Type, "B2CL"
		default: // small unregistered notes adjust the B2C (small) figures
			doc = "B2CS"
			if v.Type == "CN" {
				sign = -1
			}
		}
		if doc == "B2B" || ((doc == "CN" || doc == "DN") && reg) {
			invType = map[string]string{"SEZWP": "SEZ supplies with payment", "SEZWOP": "SEZ supplies without payment", "DEXP": "Deemed Exp"}[v.SupplyKind]
			if invType == "" {
				invType = "Regular"
			}
		}
		for _, l := range v.Lines {
			rows = append(rows, map[string]any{
				"A": doc, "B": v.BillTo.GSTIN, "C": v.BillTo.Name, "D": v.No, "E": excelSerial(v.Date), "F": r2(v.Totals.Total),
				"G": kdkPOS[firstNonEmpty(v.POS, v.BillTo.StateCode)], "H": map[bool]string{true: "Y", false: "N"}[v.ReverseCharge],
				"I": invType, "J": noteUnreg, "L": r2(sign * l.Taxable), "M": l.GSTRate,
				"N": r2(sign * l.IGST), "O": r2(sign * l.CGST), "P": r2(sign * l.SGST), "Q": r2(sign * l.Cess),
				"R": l.HSN, "S": strings.TrimSpace(l.Desc), "T": kdkUQCOf(l.UQC), "U": l.Qty, "V": expType,
			})
		}
	}
	return rows
}

var reCellStyle = regexp.MustCompile(`<c r="([A-Z]+)3" s="(\d+)"`)


// buildKDK fills the embedded template with the rows and returns the workbook.
func buildKDK(rows []map[string]any) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(kdkTemplate), int64(len(kdkTemplate)))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		if f.Name == "xl/worksheets/sheet1.xml" {
			b = []byte(fillKDKSheet(string(b), rows))
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: time.Now()})
		if err != nil {
			return nil, err
		}
		w.Write(b)
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func fillKDKSheet(s string, rows []map[string]any) string {
	i := strings.Index(s, `<row r="3"`)
	j := strings.Index(s[i:], "</row>") + i
	style := map[string]string{}
	for _, m := range reCellStyle.FindAllStringSubmatch(s[i:j], -1) {
		style[m[1]] = m[2]
	}
	cols := []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O", "P", "Q", "R", "S", "T", "U", "V"}
	var sb strings.Builder
	for n, r := range rows {
		rn := n + 3
		sb.WriteString(fmt.Sprintf(`<row r="%d" spans="1:46">`, rn))
		for _, col := range cols {
			val, ok := r[col]
			st := style[col]
			attr := ""
			if st != "" {
				attr = ` s="` + st + `"`
			}
			ref := fmt.Sprintf("%s%d", col, rn)
			switch x := val.(type) {
			case string:
				if ok && x != "" {
					sb.WriteString(`<c r="` + ref + `"` + attr + ` t="inlineStr"><is><t xml:space="preserve">` + xmlEsc(x) + `</t></is></c>`)
					continue
				}
			case float64:
				if ok && (x != 0 || col == "M" || col == "L") {
					sb.WriteString(`<c r="` + ref + `"` + attr + `><v>` + strconv.FormatFloat(x, 'f', -1, 64) + `</v></c>`)
					continue
				}
			}
			if st != "" {
				sb.WriteString(`<c r="` + ref + `"` + attr + `/>`)
			}
		}
		sb.WriteString("</row>")
	}
	// keep the template's empty formatted rows after the data
	start := i
	end := strings.Index(s, "</sheetData>")
	rest := s[start:end]
	reRow := regexp.MustCompile(`<row r="(\d+)"[\s\S]*?</row>`)
	var keep strings.Builder
	for _, m := range reRow.FindAllStringSubmatchIndex(rest, -1) {
		rn, _ := strconv.Atoi(rest[m[2]:m[3]])
		if rn >= len(rows)+3 {
			keep.WriteString(rest[m[0]:m[1]])
		}
	}
	return s[:start] + sb.String() + keep.String() + s[end:]
}
