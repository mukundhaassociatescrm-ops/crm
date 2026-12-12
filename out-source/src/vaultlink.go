package main

// GST Vault link (1.24.0): the separate GST Vault container reads GST portal reports through Billing's
// GST API connection (keys, OTP sign-ins, token keep-alive), so the OTP is entered once, in Billing.
//
//   POST /api/admin/vaultkey            (admin) make a new link key – shown once; {clear:true} removes it
//   GET  /api/vault/clients             X-Vault-Key: clients with a GSTIN and their GST API sign-in state
//   POST /api/vault/call {gstin, method, path, body}
//        GET  /gst/compliance/tax-payer/… (read-only reports, through the client's OTP session)
//        POST /gst/compliance/public/gstin/search | gstrs/track | gstrs/preference (no OTP)
//
// Only reads are allowed – nothing can be saved or filed through the link.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"time"
)

func vaultKeyHash(k string) string {
	h := sha256.Sum256([]byte("mb-vault|" + strings.TrimSpace(k)))
	return hex.EncodeToString(h[:])
}

// POST /api/admin/vaultkey {clear}
func (a *App) vaultKeyAdmin(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Clear bool }
	readBody(r, &in)
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if in.Clear {
		a.st.GSP.VaultKeyHash, a.st.GSP.VaultKeyAt = "", 0
		a.st.persist("gsp")
		a.audit(r, u, "vault.key", "", "GST Vault link removed")
		jsonOut(w, 200, map[string]any{"ok": true})
		return
	}
	b := make([]byte, 24)
	rand.Read(b)
	key := "mbv_" + hex.EncodeToString(b)
	a.st.GSP.VaultKeyHash, a.st.GSP.VaultKeyAt = vaultKeyHash(key), now()
	a.st.persist("gsp")
	a.audit(r, u, "vault.key", "", "GST Vault link key made")
	jsonOut(w, 200, map[string]any{"ok": true, "key": key, "at": a.st.GSP.VaultKeyAt})
}

func (a *App) vaultAuth(next func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		k := r.Header.Get("X-Vault-Key")
		a.st.mu.RLock()
		want := a.st.GSP.VaultKeyHash
		a.st.mu.RUnlock()
		if want == "" || k == "" || subtle.ConstantTimeCompare([]byte(vaultKeyHash(k)), []byte(want)) != 1 {
			fail(w, 401, "GST Vault link key is not valid – make a new one in Billing › Settings › GST filing › GST Vault link.")
			return
		}
		next(w, r)
	}
}

// GET /api/vault/clients
func (a *App) vaultClients(w http.ResponseWriter, r *http.Request) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type row struct {
		ID, Name, Code, GSTIN, GstUser, Freq string
		SignedIn                             bool
		SessionExp, TokenExp                 int64
	}
	var out []row
	for _, c := range a.st.Clients {
		if len(c.GSTIN) != 15 {
			continue
		}
		st := a.st.gspStatusOf(c.ID)
		x := row{ID: c.ID, Name: c.Name, Code: c.Code, GSTIN: c.GSTIN, GstUser: c.Portal.GstUser, SignedIn: st["active"] == true}
		if s := a.st.GSP.Sessions[c.ID]; s != nil {
			x.SessionExp, x.TokenExp = s.SessionExp, s.TokenExp
			x.GstUser = firstNonEmpty(s.Username, x.GstUser)
		}
		x.Freq = dueFor(c, prevMonth(time.Now().In(istZone()).Format("2006-01"))).Freq
		out = append(out, x)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	jsonOut(w, 200, map[string]any{"clients": out, "env": a.st.gspEnvL(), "keys": a.st.gspKeysOK(), "version": version})
}

var vaultPublic = []string{"/gst/compliance/public/gstin/search", "/gst/compliance/public/gstrs/track", "/gst/compliance/public/gstrs/preference"}

// POST /api/vault/call
func (a *App) vaultCall(w http.ResponseWriter, r *http.Request) {
	var in struct {
		GSTIN, Method, Path string
		Body                map[string]any
		// 1.37.0: "prefer" = answer from Billing's saved GST downloads when a fresh copy is there (no API call),
		// "only" = only from the saved downloads (never an API call); MaxAgeH = how old a saved copy may be for "prefer".
		Saved   string
		MaxAgeH int
	}
	if readBody(r, &in) != nil || in.Path == "" {
		fail(w, 400, "Bad request.")
		return
	}
	in.Method = strings.ToUpper(firstNonEmpty(in.Method, "GET"))
	if strings.Contains(in.Path, "..") || strings.ContainsAny(in.Path, " \n\r") {
		fail(w, 400, "Bad path.")
		return
	}
	public := false
	for _, p := range vaultPublic {
		if strings.HasPrefix(in.Path, p) {
			public = true
		}
	}
	switch {
	case public && in.Method == "POST":
	case !public && in.Method == "GET" && strings.HasPrefix(in.Path, "/gst/compliance/tax-payer/"):
	default:
		fail(w, 403, "Only GST report reads are allowed through the GST Vault link.")
		return
	}
	if public {
		pt, err := a.gspPlatform(false)
		if err != nil {
			fail(w, 502, err.Error())
			return
		}
		d, err := a.gspRaw("POST", in.Path, pt, nil, in.Body)
		vaultReply(w, d, err)
		return
	}
	g := strings.ToUpper(strings.TrimSpace(in.GSTIN))
	var cid string
	a.st.mu.RLock()
	for _, c := range a.st.Clients {
		if c.GSTIN == g {
			cid = c.ID
		}
	}
	a.st.mu.RUnlock()
	if cid == "" {
		fail(w, 404, "No client with GSTIN "+g+" in Billing.")
		return
	}
	if in.Saved == "prefer" || in.Saved == "only" {
		d, meta, err := a.gaLookup(cid, in.Path)
		var ge *gspError
		switch {
		case err == nil && meta != nil && meta.Path == in.Path:
			maxAge := time.Duration(firstNonZero(in.MaxAgeH, 24)) * time.Hour
			cur := time.Now().In(istZone()).AddDate(0, -1, 0).Format("2006-01")
			closed := meta.Period != "" && meta.Period < cur && time.UnixMilli(meta.At).Format("2006-01") > meta.Period // read after the month ended
			if in.Saved == "only" || time.Since(time.UnixMilli(meta.At)) < maxAge || closed {
				jsonOut(w, 200, map[string]any{"ok": true, "data": d, "saved": true, "savedAt": meta.At, "savedBy": meta.By})
				return
			}
		case err != nil && asGsp(err, &ge) && ge.Code == "NODATA":
			jsonOut(w, 200, map[string]any{"error": ge.Msg, "code": "NODATA", "nodata": true, "saved": true})
			return
		}
		if in.Saved == "only" {
			jsonOut(w, 200, map[string]any{"error": "Not in Billing's saved GST downloads.", "code": "NOTSAVED", "notsaved": true})
			return
		}
	}
	gaBy.Store(cid, "GST Vault")
	d, err := a.gspCall(cid, "GET", in.Path, nil)
	vaultReply(w, d, err)
}

func firstNonZero(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}

func vaultReply(w http.ResponseWriter, d map[string]any, err error) {
	if err != nil {
		out := map[string]any{"error": err.Error()}
		var ge *gspError
		if asGsp(err, &ge) {
			out["code"], out["http"] = ge.Code, ge.HTTP
			out["nosession"] = ge.Code == "NOSESSION"
			out["nodata"] = gstnNoData(err)
		}
		jsonOut(w, 200, out)
		return
	}
	jsonOut(w, 200, map[string]any{"ok": true, "data": d})
}
