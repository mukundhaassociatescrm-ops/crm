package main

// Mark a return as filed by hand (1.18.2) – for returns filed directly on the GST portal when the
// app cannot read the filing status (no GSP keys / API access). The ARN and filing date are typed in;
// the return shows as filed everywhere and the month's documents are locked, as after an app filing.
// An admin can undo it (reason needed), which also unlocks the documents.

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var reARN = regexp.MustCompile(`^[A-Z0-9]{10,20}$`)

// POST /api/filing/markfiled {client, month, ret: g1|g3, arn, date, undo, reason}
func (a *App) filingMarkFiled(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client, Month, Ret, ARN, Date, Reason string
		Undo                                  bool
		IncludeLater, IncludeHeld             bool // bring back bills of the month moved to a later month / held back
		Relock                                bool // return already filed: only lock what is still open
	}
	if readBody(r, &in) != nil || (in.Ret != "g1" && in.Ret != "g3") {
		fail(w, 400, "Bad request.")
		return
	}
	c := a.filingClient(w, u, in.Client, in.Month)
	if c == nil {
		return
	}
	label := map[string]string{"g1": "GSTR-1", "g3": "GSTR-3B"}[in.Ret]
	in.ARN = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(in.ARN), " ", ""))
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	f := a.st.filing(c.ID, in.Month)
	R := &f.G1
	if in.Ret == "g3" {
		R = &f.G3
	}
	if in.Undo {
		if u.Role != "admin" {
			fail(w, 403, "Only the admin can undo a filed status.")
			return
		}
		if strings.TrimSpace(in.Reason) == "" {
			fail(w, 400, "Give a reason.")
			return
		}
		n := 0
		for _, v := range a.st.Vouchers {
			if v.ClientID != c.ID || v.FiledIn != in.Month || (in.Ret == "g1" && !isOutward(v.Type)) || (in.Ret == "g3" && v.Type != "PUR") {
				continue
			}
			v.FiledIn, v.FiledOn, v.FiledARN, v.FiledMatch = "", 0, "", ""
			if v.Date[:7] != in.Month {
				v.Hold, v.FileIn = true, in.Month
			}
			n++
		}
		R.Stage, R.ARN, R.FiledAt, R.FiledBy = "", "", 0, ""
		if wk := a.st.GstWork[c.ID+"|"+in.Month]; wk != nil {
			if in.Ret == "g1" {
				wk.Gstr1Filed = ""
			} else {
				wk.Gstr3bFiled = ""
			}
			a.st.persist("gstwork")
		}
		f.log(u.Name, label, "unlock", fmt.Sprintf("Filed status removed, %d document(s) unlocked – %s", n, in.Reason), true)
		a.st.persist("vouchers")
		a.st.persist("filing")
		a.audit(r, u, "gst.unmarkfiled", c.Name, fmt.Sprintf("%s %s – %s", label, in.Month, in.Reason))
		jsonOut(w, 200, map[string]any{"unlocked": n})
		return
	}
	if in.Relock {
		if R.Stage != "filed" {
			fail(w, 400, label+" of "+fmtMonth(in.Month)+" is not marked filed yet.")
			return
		}
		back := a.st.bringBack(c, in.Month, in.Ret, in.IncludeLater, in.IncludeHeld)
		n := a.st.lockFiled(c, in.Month, in.Ret, R.ARN)
		if back > 0 {
			a.st.persist("vouchers")
		}
		f.log(u.Name, label, "lock", fmt.Sprintf("%d more document(s) locked (%d brought back from a later month / held)", n, back), true)
		a.st.persist("filing")
		a.audit(r, u, "gst.relock", c.Name, fmt.Sprintf("%s %s: %d locked", label, in.Month, n))
		jsonOut(w, 200, map[string]any{"locked": n, "back": back})
		return
	}
	if R.Stage == "filed" {
		fail(w, 400, label+" of "+fmtMonth(in.Month)+" is already marked filed"+optS(R.ARN, " (ARN ")+map[bool]string{true: ")", false: ""}[R.ARN != ""]+".")
		return
	}
	if in.ARN != "" && !reARN.MatchString(in.ARN) {
		fail(w, 400, "The ARN looks wrong – it is 15 letters / digits, e.g. AA330926123456X.")
		return
	}
	d, err := time.Parse("2006-01-02", in.Date)
	if err != nil {
		fail(w, 400, "Enter the filing date.")
		return
	}
	if mEnd, _ := time.Parse("2006-01", in.Month); d.Before(mEnd) || d.After(time.Now().Add(24*time.Hour)) {
		fail(w, 400, "The filing date must be after the end of "+fmtMonth(in.Month)+" and not in the future.")
		return
	}
	back := a.st.bringBack(c, in.Month, in.Ret, in.IncludeLater, in.IncludeHeld)
	R.Stage, R.ARN, R.FiledAt, R.FiledBy = "filed", in.ARN, d.Add(6*time.Hour+30*time.Minute).UnixMilli(), u.Name+" (marked by hand)"
	n := a.st.lockFiled(c, in.Month, in.Ret, in.ARN)
	if back > 0 {
		a.st.persist("vouchers")
	}
	if wk := a.st.GstWork[c.ID+"|"+in.Month]; wk != nil {
		if in.Ret == "g1" {
			wk.Gstr1Filed = in.Date
		} else {
			wk.Gstr3bFiled = in.Date
		}
		a.st.persist("gstwork")
	}
	f.log(u.Name, label, "lock", fmt.Sprintf("Marked filed by hand on %s%s – %d document(s) locked", ddmmyyyy(in.Date, "-"), optS(in.ARN, " · ARN "), n), true)
	a.st.persist("filing")
	a.audit(r, u, "gst.markfiled", c.Name, fmt.Sprintf("%s %s%s", label, in.Month, optS(in.ARN, " ARN ")))
	jsonOut(w, 200, map[string]any{"locked": n, "arn": in.ARN, "back": back})
}

// retDocs: documents dated in the month that belong to the return (g1: sales & notes, g3: purchases), not filed anywhere.
func (s *Store) retDocs(c *Client, month, ret string) []*Voucher {
	var out []*Voucher
	for _, v := range s.Vouchers {
		if v.ClientID != c.ID || v.FiledIn != "" || v.Status == "cancelled" || len(v.Date) < 7 || v.Date[:7] != month {
			continue
		}
		if (ret == "g1" && !isOutward(v.Type)) || (ret == "g3" && v.Type != "PUR") || !selType(v.Type) {
			continue
		}
		out = append(out, v)
	}
	return out
}

// bringBack puts the month's own bills that were moved to a later month (and / or held back) back into the month.
func (s *Store) bringBack(c *Client, month, ret string, later, held bool) int {
	n := 0
	for _, v := range s.retDocs(c, month, ret) {
		switch {
		case later && v.FileIn != "" && v.FileIn != month:
			v.Hold, v.FileIn, v.HoldReason = false, "", ""
			n++
		case held && v.Hold && v.FileIn == "":
			v.Hold, v.HoldReason = false, ""
			n++
		}
	}
	return n
}

// GET /api/filing/markinfo?client&month&ret – counts for the Mark-as-filed window
func (a *App) filingMarkInfo(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	c := a.filingClient(w, u, q.Get("client"), q.Get("month"))
	if c == nil {
		return
	}
	ret := q.Get("ret")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	later, held, open := 0, 0, 0
	for _, v := range a.st.retDocs(c, q.Get("month"), ret) {
		switch {
		case v.FileIn != "" && v.FileIn != q.Get("month"):
			later++
		case v.Hold && v.FileIn == "":
			held++
		default:
			open++
		}
	}
	f := a.st.FL[c.ID+"|"+q.Get("month")]
	filed := f != nil && ((ret == "g1" && f.G1.Stage == "filed") || (ret == "g3" && f.G3.Stage == "filed"))
	jsonOut(w, 200, map[string]any{"later": later, "held": held, "open": open, "filed": filed})
}
