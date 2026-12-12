package main

// GST due dates per client (1.10.0). Rules (CGST Act s.37, 39; Rules 59, 61, 61A, 62; Notifications on QRMP):
//   Monthly filer:  GSTR-1 by the 11th, GSTR-3B by the 20th of the next month.
//   QRMP (AATO up to Rs 5 crore, opted quarterly):
//     month 1 and 2 of the quarter – IFF (optional, B2B only) by the 13th; tax by PMT-06 by the 25th
//     (fixed-sum 35 % method or self-assessed), no GSTR-3B;
//     month 3 – quarterly GSTR-1 by the 13th; GSTR-3B by the 22nd (category A states) or 24th (category B).
//   Composition: CMP-08 by the 18th of the month after the quarter; GSTR-4 (annual) by 30 April.
//   Annual: GSTR-9 / 9C by 31 December after the financial year.
// Due dates are not moved for Sundays / holidays unless the Government extends them by notification.

import (
	"strings"
	"time"
)

// States whose QRMP GSTR-3B is due on the 22nd (category A); every other state / UT: 24th.
var qrmpCatA = map[string]bool{"22": true, "23": true, "24": true, "26": true, "25": true, "27": true, "29": true, "30": true, "31": true,
	"32": true, "33": true, "34": true, "35": true, "36": true, "37": true} // Ladakh (38), Delhi, Punjab, UP, WB … are category B

type gstDue struct {
	Freq      string `json:"freq"`      // M monthly | Q QRMP | C composition
	FreqLabel string `json:"freqLabel"` // Monthly | Quarterly (QRMP) | Composition
	QMonth    int    `json:"qMonth"`    // QRMP: 1, 2 or 3 (month of the quarter)
	Quarter   string `json:"quarter"`   // e.g. Jul–Sep 2026
	G1        string `json:"g1"`        // due date of GSTR-1 / IFF ("" when none)
	G1Label   string `json:"g1Label"`
	G1Must    bool   `json:"g1Must"`
	G3        string `json:"g3"` // due date of GSTR-3B ("" when none this month)
	G3Label   string `json:"g3Label"`
	PMT06     string `json:"pmt06,omitempty"` // QRMP months 1-2
	CMP08     string `json:"cmp08,omitempty"`
	StateCat  string `json:"stateCat,omitempty"` // A | B (QRMP 3B)
	Annual    string `json:"annual"`             // GSTR-9 / GSTR-4 due for the FY of the month
	AnnualLbl string `json:"annualLabel"`
	ITCLast   string `json:"itcLast"` // s.16(4): ITC of the FY can be claimed up to 30 Nov of the next FY
	Source    string `json:"source"`  // where the frequency came from
}

func clientFreq(c *Client) (freq, src string) {
	if c.Biz != nil {
		f := strings.ToLower(c.Biz.Filing)
		switch {
		case strings.Contains(f, "compos"):
			return "C", "client business profile"
		case strings.Contains(f, "quarter") || strings.Contains(f, "qrmp"):
			return "Q", "client business profile"
		case strings.Contains(f, "month"):
			return "M", "client business profile"
		}
		if strings.Contains(strings.ToLower(c.Biz.RegType), "compos") {
			return "C", "client business profile"
		}
	}
	if c.Composition {
		return "C", "client setting"
	}
	if c.Profile != nil {
		if strings.Contains(strings.ToLower(c.Profile.Type), "compos") {
			return "C", "GST database"
		}
		if strings.Contains(strings.ToLower(c.Profile.Preference), "quarter") {
			return "Q", "GST database (filing preference)"
		}
		if c.Profile.Preference != "" {
			return "M", "GST database (filing preference)"
		}
	}
	return "M", "default – set Return filing in Client › Business profile"
}

func dueFor(c *Client, month string) gstDue {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		t = time.Now()
	}
	next := t.AddDate(0, 1, 0).Format("2006-01")
	freq, src := clientFreq(c)
	d := gstDue{Freq: freq, Source: src}
	fyStart := t.Year()
	if t.Month() < 4 {
		fyStart--
	}
	m := int(t.Month())
	qm := ((m-4+12)%12)%3 + 1 // Apr=1, May=2, Jun=3 …
	qStart := t.AddDate(0, -(qm - 1), 0)
	qEnd := qStart.AddDate(0, 2, 0)
	d.Quarter = qStart.Format("Jan") + "–" + qEnd.Format("Jan 2006")
	afterQ := qEnd.AddDate(0, 1, 0).Format("2006-01")
	d.ITCLast = itoa(fyStart+1) + "-11-30"
	switch freq {
	case "C":
		d.FreqLabel = "Composition"
		d.QMonth = qm
		d.CMP08 = afterQ + "-18"
		d.G1Label, d.G3Label = "No GSTR-1 (composition)", "No GSTR-3B – CMP-08 quarterly"
		d.Annual, d.AnnualLbl = itoa(fyStart+1)+"-04-30", "GSTR-4 (annual)"
	case "Q":
		d.FreqLabel = "Quarterly (QRMP)"
		d.QMonth = qm
		if qm < 3 {
			d.G1, d.G1Label = next+"-13", "IFF (optional – B2B invoices only)"
			d.PMT06 = next + "-25"
			d.G3Label = "No GSTR-3B this month – pay by PMT-06"
		} else {
			d.G1, d.G1Label, d.G1Must = next+"-13", "GSTR-1 (quarterly)", true
			cat, day := "B", "-24"
			if len(c.GSTIN) >= 2 && qrmpCatA[c.GSTIN[:2]] {
				cat, day = "A", "-22"
			}
			d.StateCat = cat
			d.G3, d.G3Label = next+day, "GSTR-3B (quarterly)"
		}
		d.Annual, d.AnnualLbl = itoa(fyStart+1)+"-12-31", "GSTR-9 (annual)"
	default:
		d.FreqLabel = "Monthly"
		d.G1, d.G1Label, d.G1Must = next+"-11", "GSTR-1", true
		d.G3, d.G3Label = next+"-20", "GSTR-3B"
		d.Annual, d.AnnualLbl = itoa(fyStart+1)+"-12-31", "GSTR-9 (annual)"
	}
	return d
}
