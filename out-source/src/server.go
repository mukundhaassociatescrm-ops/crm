package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/*
var webFS embed.FS

const (
	cookieName = "mb_session"
	sessionTTL = 30 * 24 * time.Hour
)

type App struct {
	st        *Store
	port      int
	backupDir string
	lim       sync.Mutex
	bad       map[string][2]int64
	set       *setHolder
	seenSave  int64
	pwOpen    map[string]int64 // 1.42.0: session cookie -> saved-password unlock ends (memory only)
}

func runServer(dataDir string, port int, backupDir string) error {
	h, err := buildServer(dataDir, port, backupDir)
	if err != nil {
		return err
	}
	addr := fmt.Sprintf("0.0.0.0:%d", port)
	log.Printf("Mukundha Billing %s listening on %s, data in %s", version, addr, dataDir)
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 20 * time.Second}
	return srv.ListenAndServe()
}

// buildServer opens the data and makes the app's handler (1.29.0: the online edition listens by itself).
func buildServer(dataDir string, port int, backupDir string) (http.Handler, error) {
	st, err := openStore(dataDir)
	if err != nil {
		return nil, err
	}
	keyDir = dataDir
	a := &App{st: st, port: port, backupDir: backupDir, bad: map[string][2]int64{}, pwOpen: map[string]int64{}, set: loadSettings(dataDir)}
	go a.backupLoop()
	go a.taskLoop()
	go a.gspKeepAlive()
	go a.gdirLoop()
	go a.cdRemoteLoop()
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.index)
	mux.HandleFunc("GET /assets/{name}", assets)
	mux.HandleFunc("GET /privacy", privacyPage)
	mux.HandleFunc("GET /api/info", a.info)
	mux.HandleFunc("POST /api/switch", a.auth(a.switchStart))
	mux.HandleFunc("GET /switch", a.switchFinish)
	mux.HandleFunc("GET /api/logo/{id}", a.getLogo)
	mux.HandleFunc("POST /api/logo/{id}", a.auth(a.admin(a.saveLogo)))
	mux.HandleFunc("GET /api/settings", a.auth(a.getSettings))
	mux.HandleFunc("GET /api/ping", a.auth(func(w http.ResponseWriter, r *http.Request, u *User) { jsonOut(w, 200, map[string]bool{"ok": true}) }))
	mux.HandleFunc("POST /api/settings", a.auth(a.admin(a.saveSettings)))
	mux.HandleFunc("POST /api/prefs", a.auth(a.savePrefs))
	mux.HandleFunc("GET /api/sessions", a.auth(a.listSessions))
	mux.HandleFunc("POST /api/sessions/revoke", a.auth(a.revokeSessions))
	mux.HandleFunc("GET /api/admin/audit", a.auth(a.admin(a.auditList)))
	mux.HandleFunc("POST /api/login", a.login)
	mux.HandleFunc("POST /api/logout", a.logout)
	mux.HandleFunc("GET /api/me", a.auth(a.me))
	mux.HandleFunc("POST /api/password", a.auth(a.password))
	mux.HandleFunc("GET /api/meta", a.auth(a.meta))
	mux.HandleFunc("GET /api/gstin/{g}", a.auth(a.gstin))
	mux.HandleFunc("GET /api/pin/{pin}", a.auth(a.pinLookup))
	mux.HandleFunc("GET /api/hsn", a.auth(a.hsnSearch))

	mux.HandleFunc("GET /api/clients", a.auth(a.listClients))
	mux.HandleFunc("GET /api/portalcred", a.auth(a.portalCred))
	mux.HandleFunc("/api/admin/pwunlock", a.auth(a.admin(a.pwUnlock)))
	mux.HandleFunc("GET /api/admin/portallogins", a.auth(a.admin(a.portalLoginsAll)))
	mux.HandleFunc("POST /api/admin/portalpw", a.auth(a.admin(a.portalPwSave)))
	mux.HandleFunc("GET /api/home", a.auth(a.home))
	mux.HandleFunc("GET /api/desksync", a.auth(a.notClient(a.deskSync)))
	mux.HandleFunc("GET /api/admin/linkkey", a.auth(a.admin(a.linkKeyAdmin)))
	mux.HandleFunc("POST /api/admin/linkkey", a.auth(a.admin(a.linkKeyAdmin)))
	mux.HandleFunc("GET /api/link/desk", a.linkAuth(a.linkDesk))
	mux.HandleFunc("POST /api/link/clients", a.linkAuth(a.linkClients))
	mux.HandleFunc("GET /api/admin/clientzip", a.auth(a.admin(a.clientZip)))
	mux.HandleFunc("POST /api/admin/clients/delete", a.auth(a.admin(a.deleteClient)))
	mux.HandleFunc("GET /api/gstabs", a.auth(a.gstAbs))
	mux.HandleFunc("GET /api/gstabs/xlsx", a.auth(a.gstAbsXLSX))
	mux.HandleFunc("POST /api/gstabs/calc", a.auth(a.notClient(a.gstAbsCalc)))
	mux.HandleFunc("POST /api/gstabs", a.auth(a.notClient(a.gstAbsSave)))
	mux.HandleFunc("GET /api/gstabs/pdf", a.auth(a.gstAbsPDF))
	mux.HandleFunc("POST /api/log", a.auth(a.logEvent))
	mux.HandleFunc("POST /api/migrate", a.auth(a.notClient(a.migrate)))
	mux.HandleFunc("POST /api/clients", a.auth(a.notClient(a.saveClient)))
	mux.HandleFunc("GET /api/parties", a.auth(a.listParties))
	mux.HandleFunc("POST /api/parties", a.auth(a.saveParty))
	mux.HandleFunc("POST /api/parties/delete", a.auth(a.perm("delete", a.deleteParty)))
	mux.HandleFunc("GET /api/items", a.auth(a.listItems))
	mux.HandleFunc("POST /api/items", a.auth(a.saveItem))
	mux.HandleFunc("POST /api/itemcfg", a.auth(a.notClient(a.saveItemCfg)))
	mux.HandleFunc("POST /api/items/delete", a.auth(a.perm("delete", a.deleteItem)))

	mux.HandleFunc("GET /api/vouchers", a.auth(a.listVouchers))
	mux.HandleFunc("GET /api/vouchers/{id}", a.auth(a.getVoucher))
	mux.HandleFunc("POST /api/vouchers", a.auth(a.saveVoucher))
	mux.HandleFunc("POST /api/vouchers/check", a.auth(a.checkVoucher))
	mux.HandleFunc("POST /api/vouchers/cancel", a.auth(a.perm("cancel", a.cancelVoucher)))
	mux.HandleFunc("POST /api/vouchers/delete", a.auth(a.admin(a.deleteVoucher)))
	mux.HandleFunc("GET /api/nextno", a.auth(a.nextNo))
	mux.HandleFunc("GET /api/outstanding", a.auth(a.outstandingList))
	mux.HandleFunc("GET /api/ledger", a.auth(a.ledger))
	mux.HandleFunc("GET /api/ledger/balances", a.auth(a.ledgerBalances))
	mux.HandleFunc("GET /api/finstat", a.auth(a.finStat))
	mux.HandleFunc("POST /api/finadj", a.auth(a.notClient(a.finAdjSave)))
	mux.HandleFunc("POST /api/vouchers/delete-many", a.auth(a.admin(a.deleteVouchers)))
	mux.HandleFunc("POST /api/gstabs/upload", a.auth(a.notClient(a.gstAbsUpload)))
	mux.HandleFunc("POST /api/gstabs/unload", a.auth(a.notClient(a.gstAbsUnload)))
	mux.HandleFunc("GET /cd/api/health", cdHealth)
	mux.HandleFunc("POST /cd/api/auth/login", a.cdLogin)
	mux.HandleFunc("GET /cd/api/auth/me", a.cdAuth(a.cdMe))
	mux.HandleFunc("POST /cd/api/auth/logout", a.cdAuth(a.cdLogout))
	mux.HandleFunc("POST /cd/api/firms/register", cdNoRegister)
	mux.HandleFunc("GET /cd/api/staff", a.cdAuth(a.cdStaffList))
	mux.HandleFunc("POST /cd/api/staff", a.cdAuth(a.cdNoStaffAdd))
	mux.HandleFunc("GET /cd/api/sync/pull", a.cdAuth(a.cdPull))
	mux.HandleFunc("POST /cd/api/sync/push", a.cdAuth(a.cdPush))
	mux.HandleFunc("GET /api/cd/devices", a.auth(a.admin(a.cdDevices)))
	mux.HandleFunc("POST /api/cd/devices", a.auth(a.admin(a.cdDevicesSave)))
	mux.HandleFunc("GET /api/gsp", a.auth(a.notClient(a.gspGet)))
	mux.HandleFunc("POST /api/gsp/settings", a.auth(a.admin(a.gspSettings)))
	mux.HandleFunc("POST /api/wb/settings", a.auth(a.admin(a.wbSettings)))
	mux.HandleFunc("POST /api/gsp/otp", a.auth(a.notClient(a.gspOTP)))
	mux.HandleFunc("POST /api/gsp/verify", a.auth(a.notClient(a.gspVerify)))
	mux.HandleFunc("POST /api/gsp/logout", a.auth(a.notClient(a.gspLogout)))
	mux.HandleFunc("GET /api/filing", a.auth(a.notClient(a.filingGet)))
	mux.HandleFunc("POST /api/filing/g1upload", a.auth(a.notClient(a.filingG1Upload)))
	mux.HandleFunc("POST /api/filing/g1", a.auth(a.notClient(a.filingG1)))
	mux.HandleFunc("POST /api/filing/g3", a.auth(a.notClient(a.filingG3)))
	mux.HandleFunc("POST /api/filing/g2b", a.auth(a.notClient(a.filingG2B)))
	mux.HandleFunc("POST /api/filing/g2a", a.auth(a.notClient(a.filingG2A)))
	mux.HandleFunc("GET /api/gstr2a", a.auth(a.notClient(a.gstr2aOut)))
	mux.HandleFunc("POST /api/filing/recon", a.auth(a.notClient(a.filingRecon)))
	mux.HandleFunc("POST /api/filing/ai", a.auth(a.notClient(a.filingAI)))
	mux.HandleFunc("POST /api/filing/track", a.auth(a.notClient(a.filingTrack)))
	mux.HandleFunc("GET /api/filing/status", a.auth(a.notClient(a.filingStatusAll)))
	mux.HandleFunc("GET /api/filing/year", a.auth(a.notClient(a.filingYear)))
	mux.HandleFunc("POST /api/filing/b2bimport", a.auth(a.notClient(a.filingB2BImport)))
	mux.HandleFunc("POST /api/filing/g2bupload", a.auth(a.notClient(a.filingG2BUpload)))
	mux.HandleFunc("GET /api/filing/select", a.auth(a.notClient(a.filingSelGet)))
	mux.HandleFunc("POST /api/filing/select", a.auth(a.notClient(a.filingSelPost)))
	mux.HandleFunc("POST /api/filing/g1sync", a.auth(a.notClient(a.filingG1Sync)))
	mux.HandleFunc("POST /api/filing/unlock", a.auth(a.notClient(a.filingUnlock)))
	mux.HandleFunc("POST /api/filing/markfiled", a.auth(a.notClient(a.filingMarkFiled)))
	mux.HandleFunc("POST /api/docapi/einv", a.auth(a.docEinv))
	mux.HandleFunc("POST /api/docapi/ewb", a.auth(a.docEwb))
	mux.HandleFunc("GET /api/docapi/ewbview", a.auth(a.docEwbView))
	mux.HandleFunc("POST /api/gsp/taxpro", a.auth(a.admin(a.tpSettings)))
	mux.HandleFunc("POST /api/gsp/taxpro/selftest", a.auth(a.admin(a.tpSelfTest)))
	mux.HandleFunc("POST /api/gsp/taxpro/probe", a.auth(a.admin(a.tpProbe)))
	mux.HandleFunc("POST /api/gsp/taxpro/pilot", a.auth(a.admin(a.tpPilot)))
	mux.HandleFunc("POST /api/gsp/providers", a.auth(a.admin(a.gspProviders)))
	mux.HandleFunc("POST /api/gsp/route", a.auth(a.admin(a.gspRoute)))
	mux.HandleFunc("POST /api/gstzen/settings", a.auth(a.admin(a.znSettings)))
	mux.HandleFunc("POST /api/gstzen/otp", a.auth(a.notClient(a.znOTP)))
	mux.HandleFunc("POST /api/gsp/taxpro/lookup", a.auth(a.admin(a.tpLookup)))
	mux.HandleFunc("POST /api/docapi/ewbpdf", a.auth(a.docEwbPDF))
	mux.HandleFunc("GET /api/docapi/ewbpdf", a.auth(a.docEwbPDF))
	mux.HandleFunc("POST /api/docapi/test", a.auth(a.notClient(a.docTest)))
	mux.HandleFunc("GET /api/admin/docapi", a.auth(a.admin(a.docSettings)))
	mux.HandleFunc("POST /api/admin/docapi", a.auth(a.admin(a.docSettings)))
	mux.HandleFunc("GET /api/filing/markinfo", a.auth(a.notClient(a.filingMarkInfo)))
	mux.HandleFunc("POST /api/gstabs/portal", a.auth(a.notClient(a.gstAbsPortal)))
	mux.HandleFunc("POST /api/gstsync", a.auth(a.notClient(a.gstSync)))
	mux.HandleFunc("POST /api/filing/challan", a.auth(a.notClient(a.filingChallan)))
	mux.HandleFunc("GET /api/returnpdf", a.auth(a.notClient(a.returnPDF)))
	mux.HandleFunc("GET /api/returnpdf/bulk", a.auth(a.notClient(a.returnBulk)))
	mux.HandleFunc("GET /api/gstreports", a.auth(a.notClient(a.gstReportList)))
	mux.HandleFunc("POST /api/gstreports", a.auth(a.notClient(a.gstReportRun)))
	mux.HandleFunc("GET /api/gstreports/xlsx", a.auth(a.notClient(a.gstReportXLSX)))
	mux.HandleFunc("GET /api/gstreports/cache", a.auth(a.notClient(a.gstReportCache)))
	mux.HandleFunc("GET /api/notices", a.auth(a.notClient(a.noticesList)))
	mux.HandleFunc("POST /api/notices/fetch", a.auth(a.notClient(a.noticesFetch)))
	mux.HandleFunc("POST /api/notices/update", a.auth(a.notClient(a.noticeUpdate)))
	mux.HandleFunc("POST /api/notices/task", a.auth(a.notClient(a.noticeTask)))
	mux.HandleFunc("POST /api/tasks/bulk", a.auth(a.notClient(a.taskBulk)))
	mux.HandleFunc("GET /api/gsp/gstin", a.auth(a.notClient(a.gspGSTIN)))
	mux.HandleFunc("POST /api/admin/clients/gspsync", a.auth(a.admin(a.clientsGspSync)))
	mux.HandleFunc("POST /api/admin/clients/printcopy", a.auth(a.admin(a.clientsPrintCopy)))
	mux.HandleFunc("POST /api/admin/clients/gspapply", a.auth(a.admin(a.clientsGspApply)))
	mux.HandleFunc("POST /api/gsp/test", a.auth(a.notClient(a.gspTest)))
	mux.HandleFunc("GET /api/cd/remote", a.auth(a.admin(a.cdRemoteGet)))
	mux.HandleFunc("POST /api/cd/remote", a.auth(a.admin(a.cdRemotePost)))
	mux.HandleFunc("GET /api/tasks", a.auth(a.notClient(a.tasksList)))
	mux.HandleFunc("GET /api/tasks/count", a.auth(a.notClient(a.taskCount)))
	mux.HandleFunc("POST /api/tasks", a.auth(a.notClient(a.taskSave)))
	mux.HandleFunc("POST /api/tasks/update", a.auth(a.notClient(a.taskUpdate)))
	mux.HandleFunc("POST /api/tasks/delete", a.auth(a.admin(a.taskDelete)))
	mux.HandleFunc("GET /api/tasks/rules", a.auth(a.admin(a.taskRules)))
	mux.HandleFunc("POST /api/tasks/rules", a.auth(a.admin(a.taskRuleSave)))
	mux.HandleFunc("GET /api/b2cs", a.auth(a.b2cGet))
	mux.HandleFunc("POST /api/b2cs", a.auth(a.notClient(a.b2cSave)))
	mux.HandleFunc("POST /api/b2cs/parse", a.auth(a.notClient(a.b2cParse)))
	mux.HandleFunc("GET /api/b2cs/template", a.auth(a.b2cTemplate))
	mux.HandleFunc("POST /api/clients/folder", a.auth(a.notClient(a.saveClientFolder)))
	mux.HandleFunc("POST /api/admin/clients/folders", a.auth(a.admin(a.setClientFolders)))
	mux.HandleFunc("GET /api/folderhelper", a.auth(a.folderHelper))
	mux.HandleFunc("POST /api/portal/parse", a.auth(a.portalParse))
	mux.HandleFunc("POST /api/portal/apply", a.auth(a.portalApply))

	mux.HandleFunc("POST /api/import/{kind}", a.auth(a.perm("import", a.importData)))
	mux.HandleFunc("GET /api/template/{kind}", a.auth(a.template))
	mux.HandleFunc("GET /api/masters/{kind}", a.auth(a.perm("export", a.exportMaster)))
	mux.HandleFunc("POST /api/states", a.auth(a.admin(a.saveStates)))

	mux.HandleFunc("GET /api/export/{kind}", a.auth(a.perm("export", a.export)))
	mux.HandleFunc("GET /api/master/export", a.auth(a.perm("export", a.masterExport)))
	mux.HandleFunc("GET /api/register", a.auth(a.perm("export", a.register)))
	mux.HandleFunc("GET /api/b2cs/export", a.auth(a.perm("export", a.b2cExport)))
	mux.HandleFunc("GET /api/eledger", a.auth(a.notClient(a.elGet)))
	mux.HandleFunc("POST /api/eledger/upload", a.auth(a.notClient(a.elUpload)))
	mux.HandleFunc("GET /api/eledger/export", a.auth(a.notClient(a.perm("export", a.elExport))))
	mux.HandleFunc("POST /api/eledger/clear", a.auth(a.notClient(a.elClear)))
	mux.HandleFunc("POST /api/eledger/fetch", a.auth(a.notClient(a.elFetch)))
	mux.HandleFunc("GET /api/gstapi", a.auth(a.notClient(a.gaList)))
	mux.HandleFunc("GET /api/gstapi/get", a.auth(a.notClient(a.gaDownload)))
	mux.HandleFunc("POST /api/gstapi/reuse", a.auth(a.notClient(a.gaReuse)))
	mux.HandleFunc("POST /api/gstapi/makepdfs", a.auth(a.notClient(a.gaMakePDFs)))
	mux.HandleFunc("POST /api/gstapi/upload", a.auth(a.notClient(a.gaUpload)))
	mux.HandleFunc("POST /api/admin/vaultkey", a.auth(a.admin(a.vaultKeyAdmin)))
	mux.HandleFunc("POST /api/admin/capturekey", a.auth(a.admin(a.captureKeyAdmin)))
	mux.HandleFunc("POST /api/capture/pdf", a.captureAuth(a.capturePDF))
	mux.HandleFunc("GET /api/capture/ping", a.captureAuth(a.capturePing))
	mux.HandleFunc("POST /api/capture/notices", a.captureAuth(a.captureNotices))
	mux.HandleFunc("GET /api/vault/clients", a.vaultAuth(a.vaultClients))
	mux.HandleFunc("GET /api/vault/gstdir", a.vaultAuth(a.vaultGDir))
	mux.HandleFunc("GET /api/gstdir", a.auth(a.notClient(a.gdirList)))
	mux.HandleFunc("POST /api/vouchers/refresh", a.auth(a.refreshVouchers))
	mux.HandleFunc("GET /api/gstdir/export", a.auth(a.notClient(a.gdirExport)))
	mux.HandleFunc("GET /api/gstdir/{g}", a.auth(a.gdirOne))
	mux.HandleFunc("POST /api/gstdir/refresh", a.auth(a.notClient(a.gdirRefresh)))
	mux.HandleFunc("POST /api/gstdir/collect", a.auth(a.notClient(a.gdirCollectAPI)))
	mux.HandleFunc("POST /api/gstdir/save", a.auth(a.gdirSave))
	mux.HandleFunc("GET /api/admin/gstdir", a.auth(a.admin(a.gdirAdmin)))
	mux.HandleFunc("POST /api/admin/gstdir", a.auth(a.admin(a.gdirAdmin)))
	mux.HandleFunc("POST /api/vault/call", a.vaultAuth(a.vaultCall))
	mux.HandleFunc("POST /api/vault/backup/start", a.vaultAuth(a.vaultBackupStart))
	mux.HandleFunc("PUT /api/vault/backup/chunk", a.vaultAuth(a.vaultBackupChunk))
	mux.HandleFunc("GET /api/vault/backup/list", a.vaultAuth(a.vaultBackupList))
	mux.HandleFunc("POST /api/gstapi/delete", a.auth(a.admin(a.gaDelete)))
	mux.HandleFunc("GET /api/ewbtool/meta", a.auth(a.ewbMeta))
	mux.HandleFunc("GET /api/ewbtool/load", a.auth(a.ewbLoad))
	mux.HandleFunc("POST /api/ewbtool/validate", a.auth(a.ewbValidate))
	mux.HandleFunc("POST /api/ewbtool/generate", a.auth(a.perm("export", a.ewbGenerate)))
	mux.HandleFunc("POST /api/ewbtool/import", a.auth(a.ewbImport))
	mux.HandleFunc("POST /api/ewbtool/excel", a.auth(a.perm("export", a.ewbExcel)))
	mux.HandleFunc("POST /api/ewbtool/ewbno", a.auth(a.ewbSaveNos))

	mux.HandleFunc("GET /api/admin/users", a.auth(a.admin(a.listUsers)))
	mux.HandleFunc("POST /api/admin/users", a.auth(a.admin(a.saveUser)))
	mux.HandleFunc("GET /api/admin/backup", a.auth(a.admin(a.backupStatus)))
	mux.HandleFunc("POST /api/admin/backup", a.auth(a.admin(a.backupNow)))

	return a.secHeaders(mux), nil
}

func (a *App) secHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if e := recover(); e != nil {
				log.Printf("ERROR in %s %s: %v\n%s", r.Method, r.URL.Path, e, debug.Stack())
				fail(w, 500, fmt.Sprintf("Internal error: %v (details are in the server window)", e))
			}
		}()
		if secureReq(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; frame-ancestors 'none'; form-action 'self'")
		linkCall := strings.HasPrefix(r.URL.Path, "/api/link/") || strings.HasPrefix(r.URL.Path, "/api/vault/") || strings.HasPrefix(r.URL.Path, "/api/capture/") // Tax Practice Desk / GST Vault: authorised by a link key, not a browser login
		cdCall := strings.HasPrefix(r.URL.Path, "/cd/api/")                                                                                                       // ClientDesk phone app: its own token (no cookies)
		if cdCall {
			a.st.mu.RLock()
			anywhere := a.st.CD.Anywhere
			a.st.mu.RUnlock()
			if anywhere {
				linkCall = true
			} else if !a.set.allowed(net.ParseIP(clientIP(r))) {
				cdFail(w, 403, "Phones can sign in only from the office network. The admin can allow phones from anywhere in Tools › Tasks › Phone app.")
				return
			}
			linkCall = true
		}
		if !linkCall && !a.set.allowed(net.ParseIP(clientIP(r))) {
			a.noteBlocked(r)
			if strings.HasPrefix(r.URL.Path, "/api/") {
				fail(w, 403, "This PC is not allowed to open the billing app. Ask the admin to add it in Settings > Security.")
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(403)
			fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>Access blocked</title><body style="font:15px Segoe UI,sans-serif;display:grid;place-items:center;height:90vh;background:#f2f4f8"><div style="background:#fff;padding:28px;border-radius:12px;max-width:440px;box-shadow:0 6px 24px #0002"><h2 style="margin-top:0">Access blocked</h2><p>This PC (%s) is not in the list of computers allowed to use Mukundha Billing.</p><p>Ask the admin to add it in <b>Settings &rarr; Security &rarr; Allowed PCs</b>.</p></div>`, clientIP(r))
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("X-MB") != "1" && !linkCall {
			http.Error(w, "bad request", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func jsonOut(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, code int, msg string) {
	jsonOut(w, code, map[string]string{"error": msg})
}
func readBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(v)
}

type authed func(w http.ResponseWriter, r *http.Request, u *User)

func (a *App) auth(next authed) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil {
			fail(w, 401, "Please sign in.")
			return
		}
		x := a.set.sec()
		t := now()
		a.st.mu.Lock()
		s, ok := a.st.Sessions[c.Value]
		u := a.st.Users[s.UID]
		why := ""
		switch {
		case !ok || u == nil || u.Disabled || s.Expires < t:
			why = "Please sign in."
		case s.started()+int64(x.SessionHours)*3600000 < t:
			why = fmt.Sprintf("Your session is older than %d hours - please sign in again.", x.SessionHours)
		case x.IdleMin > 0 && s.LastSeen > 0 && s.LastSeen+int64(x.IdleMin)*60000 < t:
			why = fmt.Sprintf("You were signed out after %d minutes without activity.", x.IdleMin)
		}
		if why != "" {
			if ok {
				delete(a.st.Sessions, c.Value)
				a.st.persist("sessions")
			}
			a.st.mu.Unlock()
			if ok && u != nil && strings.Contains(why, "without activity") {
				a.audit(r, u, "session.idle", "", "")
			}
			fail(w, 401, why)
			return
		}
		// passive calls (background checks) must not keep an idle session alive
		if r.Header.Get("X-MB-Passive") == "" {
			s.LastSeen = t
			if ip := clientIP(r); ip != "" {
				s.IP = ip
			}
			a.st.Sessions[c.Value] = s
			if t-a.seenSave > 60000 {
				a.seenSave = t
				a.st.persist("sessions")
			}
		}
		a.st.mu.Unlock()
		if r.Method == http.MethodPost && r.URL.Path != "/api/password" && r.URL.Path != "/api/prefs" {
			if exp, _ := a.pwExpired(u); u.MustChange || exp {
				fail(w, 403, "Change your password first (menu at the top right).")
				return
			}
		}
		if cid := r.URL.Query().Get("client"); cid != "" && !u.canClient(cid) {
			fail(w, 403, noClientAccess)
			return
		}
		next(w, r, u)
	}
}

const noClientAccess = "You don't have access to this client. Ask the admin to add it to your login."

func (a *App) admin(next authed) authed {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		if u.Role != "admin" {
			fail(w, 403, "Only the admin can do that.")
			return
		}
		next(w, r, u)
	}
}

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, _ := webFS.ReadFile("web/index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

var reFontAsset = regexp.MustCompile(`^font-[a-z]+-(400|700)\.woff2$`)

func assets(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name != "icon.png" && name != "logo.jpg" && name != "html2canvas.min.js" && name != "jspdf.umd.min.js" && name != "desk-capture-1.5.0.zip" && !reFontAsset.MatchString(name) { // PDF makers (MIT licence) for voucher downloads; fonts (SIL OFL)
		http.NotFound(w, r)
		return
	}
	b, err := webFS.ReadFile("web/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(name, ".woff2") {
		w.Header().Set("Content-Type", "font/woff2")
		w.Header().Set("Cache-Control", "public, max-age=2592000")
	} else {
		w.Header().Set("Content-Type", mime.TypeByExtension(filepath.Ext(name)))
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	w.Write(b)
}

func clientIP(r *http.Request) string {
	if ip := edgeIP(r); ip != "" { // told by the Cloudflare Worker (1.29.0)
		return ip
	}
	if cloudMode && haRole != "primary" {
		// Google's front end appends the real client address as the LAST entry;
		// anything before it could have been typed by the client.
		if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
			parts := strings.Split(xf, ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	return h
}

func (a *App) info(w http.ResponseWriter, r *http.Request) {
	lk := a.set.get().Look
	out := map[string]any{"version": version, "look": map[string]any{"appName": lk.AppName, "tagline": lk.Tagline, "accent": lk.Accent, "theme": lk.Theme}}
	if ip := net.ParseIP(clientIP(r)); ip != nil && ip.IsLoopback() {
		addrs := []string{}
		for _, x := range lanIPs() {
			addrs = append(addrs, fmt.Sprintf("http://%s:%d", x, a.port))
		}
		out["addrs"] = addrs
	}
	if sw := switchInfo(r); sw != nil {
		out["switch"] = sw
	}
	jsonOut(w, 200, out)
}

var blockedSeen sync.Map

func (a *App) noteBlocked(r *http.Request) {
	ip := clientIP(r)
	if t, ok := blockedSeen.Load(ip); ok && now()-t.(int64) < 3600000 {
		return
	}
	blockedSeen.Store(ip, now())
	a.audit(r, nil, "login.ipblock", ip, r.UserAgent())
}

func shortAgent(ua string) string {
	br := "Browser"
	switch {
	case strings.Contains(ua, "Edg/"):
		br = "Edge"
	case strings.Contains(ua, "OPR/"):
		br = "Opera"
	case strings.Contains(ua, "Chrome/"):
		br = "Chrome"
	case strings.Contains(ua, "Firefox/"):
		br = "Firefox"
	case strings.Contains(ua, "Safari/"):
		br = "Safari"
	}
	os := ""
	switch {
	case strings.Contains(ua, "Windows"):
		os = "Windows"
	case strings.Contains(ua, "Android"):
		os = "Android"
	case strings.Contains(ua, "iPhone"), strings.Contains(ua, "iPad"):
		os = "iOS"
	case strings.Contains(ua, "Mac OS"):
		os = "Mac"
	case strings.Contains(ua, "Linux"):
		os = "Linux"
	}
	return strings.TrimSpace(br + " on " + os)
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	x := a.set.sec()
	var in struct{ Email, Password string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	keys := []string{"ip:" + ip, "em:" + email}
	a.lim.Lock()
	for _, k := range keys {
		if b := a.bad[k]; b[1] > now() {
			a.lim.Unlock()
			mins := (b[1] - now() + 59999) / 60000
			fail(w, 429, fmt.Sprintf("Too many wrong attempts. Try again after %d minute(s), or ask the admin.", mins))
			return
		}
	}
	a.lim.Unlock()
	a.st.mu.Lock()
	var u *User
	for _, x := range a.st.Users {
		if strings.EqualFold(x.Email, email) {
			u = x
		}
	}
	ok := u != nil && u.check(in.Password)
	if ok && u.Disabled {
		a.st.mu.Unlock()
		a.audit(r, u, "login.fail", email, "account disabled")
		fail(w, 403, "This account has been disabled. Contact the admin.")
		return
	}
	if !ok {
		a.st.mu.Unlock()
		locked := false
		a.lim.Lock()
		for _, k := range keys {
			b := a.bad[k]
			b[0]++
			limit := int64(x.MaxAttempts)
			if strings.HasPrefix(k, "ip:") {
				limit *= 3 // a PC is blocked only after repeated guessing across accounts
			}
			if b[0] >= limit {
				b = [2]int64{0, now() + int64(x.LockMin)*60000}
				locked = true
			}
			a.bad[k] = b
		}
		left := int64(x.MaxAttempts) - a.bad["em:"+email][0]
		a.lim.Unlock()
		if locked {
			a.audit(r, u, "login.locked", email, fmt.Sprintf("locked for %d min", x.LockMin))
			fail(w, 429, fmt.Sprintf("Too many wrong attempts. Sign-in is blocked for %d minute(s).", x.LockMin))
			return
		}
		a.audit(r, u, "login.fail", email, "")
		msg := "Email ID or password is incorrect."
		if left > 0 && left <= 2 {
			msg += fmt.Sprintf(" %d attempt(s) left before sign-in is blocked.", left)
		}
		fail(w, 401, msg)
		return
	}
	a.lim.Lock()
	for _, k := range keys {
		delete(a.bad, k)
	}
	a.lim.Unlock()
	tok := rid(32)
	t := now()
	ttl := time.Duration(x.SessionHours) * time.Hour
	a.st.Sessions[tok] = Session{UID: u.ID, Expires: t + ttl.Milliseconds(), Created: t, LastSeen: t, IP: ip, Agent: shortAgent(r.UserAgent())}
	mine := []string{}
	for k, s := range a.st.Sessions {
		if s.Expires < t {
			delete(a.st.Sessions, k)
		} else if s.UID == u.ID && k != tok {
			mine = append(mine, k)
		}
	}
	if x.MaxSessions > 0 && len(mine) >= x.MaxSessions {
		sort.Slice(mine, func(i, j int) bool { return a.st.Sessions[mine[i]].LastSeen < a.st.Sessions[mine[j]].LastSeen })
		for _, k := range mine[:len(mine)-x.MaxSessions+1] {
			delete(a.st.Sessions, k)
		}
	}
	u.LastLogin = t
	a.st.persist("sessions")
	a.st.persist("users")
	a.st.mu.Unlock()
	a.audit(r, u, "login", "", shortAgent(r.UserAgent()))
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true, Secure: secureReq(r), SameSite: http.SameSiteStrictMode, MaxAge: int(ttl.Seconds())})
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.st.mu.Lock()
		s, ok := a.st.Sessions[c.Value]
		u := a.st.Users[s.UID]
		delete(a.st.Sessions, c.Value)
		a.st.persist("sessions")
		a.st.mu.Unlock()
		if ok && u != nil {
			a.audit(r, u, "logout", "", "")
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func pubUser(u *User) map[string]any {
	return map[string]any{"id": u.ID, "name": u.Name, "email": u.Email, "role": u.Role, "disabled": u.Disabled, "created": u.Created,
		"lastLogin": u.LastLogin, "pwChanged": u.PwChanged, "mustChange": u.MustChange,
		"clientAccess": firstNonEmpty(u.ClientAccess, "all"), "clients": append([]string{}, u.Clients...),
		"seeAbstract": u.Role != "client" || u.SeeAbstract, "seeGst": u.Role != "client" || u.SeeGST, "apiEinv": u.ApiEinv, "apiEwb": u.ApiEwb}
}

func (a *App) pwExpired(u *User) (bool, int) {
	days := a.set.sec().ExpiryDays
	if days == 0 {
		return false, 0
	}
	since := u.PwChanged
	if since == 0 {
		since = u.Created
	}
	left := int((since + int64(days)*86400000 - now()) / 86400000)
	return left < 0, left
}

func (a *App) me(w http.ResponseWriter, r *http.Request, u *User) {
	out := pubUser(u)
	exp, left := a.pwExpired(u)
	out["mustChange"] = u.MustChange || exp
	out["pwExpired"] = exp
	out["pwDaysLeft"] = left
	out["defaultPw"] = false
	out["prefs"] = u.Prefs
	out["perms"] = a.permsFor(u)
	out["settings"] = a.publicSettings(u)
	out["ip"] = clientIP(r)
	out["docApi"] = a.docPerms(u)
	jsonOut(w, 200, out)
}

func (a *App) password(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ Old, New string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	if err := a.set.sec().checkPw(in.New, u.Email, u.Name); err != nil {
		fail(w, 400, err.Error())
		return
	}
	cur := ""
	if c, err := r.Cookie(cookieName); err == nil {
		cur = c.Value
	}
	a.st.mu.Lock()
	if !u.check(in.Old) {
		a.st.mu.Unlock()
		fail(w, 400, "Your current password is incorrect.")
		return
	}
	if u.check(in.New) {
		a.st.mu.Unlock()
		fail(w, 400, "Choose a password different from the current one.")
		return
	}
	u.setPw(in.New)
	u.MustChange = false
	for k, s := range a.st.Sessions {
		if s.UID == u.ID && k != cur {
			delete(a.st.Sessions, k)
		}
	}
	a.st.persist("sessions")
	a.st.persist("users")
	a.st.mu.Unlock()
	a.audit(r, u, "password", "", "other sessions signed out")
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func (a *App) meta(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	dists := map[string][]string{}
	seen := map[string]bool{}
	add := func(sc, d string) {
		k := sc + "|" + strings.ToUpper(d)
		if d == "" || seen[k] {
			return
		}
		seen[k] = true
		dists[sc] = append(dists[sc], d)
	}
	for _, d := range a.st.Districts {
		add(d.StateCode, d.Name)
	}
	for _, p := range a.st.Pins {
		add(p.StateCode, p.District)
	}
	for k := range dists {
		sort.Strings(dists[k])
	}
	jsonOut(w, 200, map[string]any{
		"version": version, "states": a.st.States, "uqc": UQCs, "rates": GSTRates, "districts": dists,
		"pinCount": len(a.st.Pins), "hsnCount": len(a.st.HSNs), "gst2Date": gst2Date,
	})
}

func (a *App) gstin(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	res := checkGSTIN(r.PathValue("g"), a.st.stateMap())
	a.st.mu.RUnlock()
	jsonOut(w, 200, res)
}

func (a *App) pinLookup(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	p := a.st.Pins[r.PathValue("pin")]
	a.st.mu.RUnlock()
	if p == nil {
		fail(w, 404, "PIN code not in the PIN master")
		return
	}
	jsonOut(w, 200, p)
}

func (a *App) hsnSearch(w http.ResponseWriter, r *http.Request, u *User) {
	// Search by code (digits) or by description words, in any order: "waste paper" finds
	// "Recovered (waste and scrap) paper". Best matches first.
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	words := strings.Fields(q)
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type hit struct {
		h     *HSN
		score int
	}
	hits := []hit{}
	for _, h := range a.st.HSNs {
		if q == "" {
			hits = append(hits, hit{h, 0})
			continue
		}
		d := " " + strings.ToLower(h.Desc)
		ok, score := true, 0
		for i, wd := range words {
			switch {
			case strings.HasPrefix(h.Code, wd):
				// code typed
			case strings.Contains(d, " "+wd), strings.Contains(d, "("+wd):
				if i == 0 && strings.HasPrefix(d, " "+wd) {
					score -= 2
				}
			case len(wd) >= 3 && strings.Contains(d, wd):
				score += 2
			default:
				ok = false
			}
			if !ok {
				break
			}
		}
		if ok {
			hits = append(hits, hit{h, score})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score < hits[j].score
		}
		return hits[i].h.Code < hits[j].h.Code
	})
	if len(hits) > 60 {
		hits = hits[:60]
	}
	out := make([]*HSN, len(hits))
	for i, x := range hits {
		out[i] = x.h
	}
	jsonOut(w, 200, out)
}

/* ---------------- clients, parties, items ---------------- */

func (a *App) listClients(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := []*Client{}
	a.set.mu.RLock()
	for _, c := range a.st.Clients {
		if !u.canClient(c.ID) {
			continue
		}
		x := *c
		_, x.HasLogo = a.set.logos[c.ID]
		x.Portal.mask()
		if u.Role == "client" {
			x.Folder = "" // office working folder is internal
		}
		out = append(out, &x)
	}
	a.set.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	jsonOut(w, 200, out)
}

func cleanAddr(a *Address) {
	a.GSTIN = strings.ToUpper(strings.TrimSpace(a.GSTIN))
	a.Pin = strings.TrimSpace(a.Pin)
	a.Name = strings.TrimSpace(a.Name)
	if a.StateCode == "" && len(a.GSTIN) >= 2 {
		a.StateCode = a.GSTIN[:2]
	}
}

func (a *App) saveClient(w http.ResponseWriter, r *http.Request, u *User) {
	var c Client
	if readBody(r, &c) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	c.GSTIN = strings.ToUpper(strings.TrimSpace(c.GSTIN))
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		fail(w, 400, "Enter the client's trade name.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	staff := u.Role != "admin" // 1.37.0: staff edit existing clients; new clients, passwords and admin switches stay with the admin
	if staff {
		old := a.st.Clients[c.ID]
		if c.ID == "" || old == nil {
			fail(w, 403, "Only an admin can add a new client.")
			return
		}
		if !u.canClient(c.ID) {
			fail(w, 403, noClientAccess)
			return
		}
		pl := &c.Portal
		pl.GstPass, pl.EwbPass, pl.EinvPass, pl.EinvApiPass, pl.EwbApiPass, pl.ItPass, pl.TracesPass = "", "", "", "", "", "", ""
		pl.ClearGst, pl.ClearEwb, pl.ClearEinv, pl.ClearEinvApi, pl.ClearEwbApi, pl.ClearIt, pl.ClearTraces = false, false, false, false, false, false, false
		c.Active, c.GstAbstract, c.ItemsFromMaster = old.Active, old.GstAbstract, old.ItemsFromMaster
	}
	if c.GSTIN != "" {
		if g := checkGSTIN(c.GSTIN, a.st.stateMap()); !g.Valid {
			fail(w, 400, "GSTIN: "+strings.Join(g.Errors, "; "))
			return
		}
		c.PAN = c.GSTIN[2:12]
		for _, o := range a.st.Clients {
			if o.ID != c.ID && o.GSTIN == c.GSTIN {
				fail(w, 400, "Another client already has this GSTIN.")
				return
			}
		}
	}
	cleanAddr(&c.Addr)
	c.Biz = cleanBiz(c.Biz)
	c.PrintSet = c.PrintSet.clean()
	c.PrintFmt = c.PrintFmt.clean()
	c.HasLogo = false
	if c.ID == "" {
		c.ID = rid(8)
		c.Created = now()
		c.Active = true
	} else if old := a.st.Clients[c.ID]; old != nil {
		c.Created = old.Created
		c.FinAdj = old.FinAdj   // kept: edited only on the P&L page
		c.ItemCfg = old.ItemCfg // 1.41.0: kept: edited only in Items › Item configuration
		c.Portal.EwbPassEnc, c.Portal.EinvPassEnc, c.Portal.GstPassEnc = old.Portal.EwbPassEnc, old.Portal.EinvPassEnc, old.Portal.GstPassEnc
		c.Portal.EinvApiPassEnc, c.Portal.EwbApiPassEnc = old.Portal.EinvApiPassEnc, old.Portal.EwbApiPassEnc
		c.Portal.ItPassEnc, c.Portal.TracesPassEnc = old.Portal.ItPassEnc, old.Portal.TracesPassEnc
		if c.Profile == nil || (old.Profile != nil && c.Profile.SyncedAt <= old.Profile.SyncedAt) || len(c.GSTIN) < 2 || c.Profile.Addr.StateCode != c.GSTIN[:2] {
			c.Profile = old.Profile // keep the synced profile unless a newer one was fetched in the form
		}
		if old.GSTIN != c.GSTIN && (c.Profile == old.Profile) {
			c.Profile = nil
		}
	} else if c.Profile != nil && !strings.EqualFold(c.Profile.Addr.StateCode+"", c.GSTIN[:min(2, len(c.GSTIN))]) {
		c.Profile = nil
	}
	// portal logins: passwords are write-only and kept encrypted
	c.Folder = strings.TrimSpace(strings.Trim(strings.TrimSpace(c.Folder), `"`))
	if len(c.Folder) > 400 || strings.ContainsAny(c.Folder, "\x00\n\r<>") {
		c.Folder = ""
	}
	pl := &c.Portal
	pl.EwbUser, pl.EinvUser, pl.GstUser = strings.TrimSpace(pl.EwbUser), strings.TrimSpace(pl.EinvUser), strings.TrimSpace(pl.GstUser)
	if pl.ClearGst {
		pl.GstPassEnc = ""
	}
	if pl.ClearEwb {
		pl.EwbPassEnc = ""
	}
	if pl.ClearEinv {
		pl.EinvPassEnc = ""
	}
	pl.EinvApiUser, pl.EwbApiUser = strings.TrimSpace(pl.EinvApiUser), strings.TrimSpace(pl.EwbApiUser)
	if pl.ClearEinvApi {
		pl.EinvApiPassEnc = ""
	}
	if pl.ClearEwbApi {
		pl.EwbApiPassEnc = ""
	}
	pl.ItUser, pl.TracesUser, pl.TracesTan = strings.ToUpper(strings.TrimSpace(pl.ItUser)), strings.TrimSpace(pl.TracesUser), strings.ToUpper(strings.TrimSpace(pl.TracesTan))
	if pl.ClearIt {
		pl.ItPassEnc = ""
	}
	if pl.ClearTraces {
		pl.TracesPassEnc = ""
	}
	for _, x := range []struct {
		plain *string
		enc   *string
	}{{&pl.EwbPass, &pl.EwbPassEnc}, {&pl.EinvPass, &pl.EinvPassEnc}, {&pl.GstPass, &pl.GstPassEnc}, {&pl.EinvApiPass, &pl.EinvApiPassEnc}, {&pl.EwbApiPass, &pl.EwbApiPassEnc}, {&pl.ItPass, &pl.ItPassEnc}, {&pl.TracesPass, &pl.TracesPassEnc}} {
		if *x.plain != "" {
			s, err := sealText(*x.plain)
			if err != nil {
				fail(w, 400, "Portal password not saved: "+err.Error())
				return
			}
			*x.enc = s
		}
	}
	pl.EwbPass, pl.EinvPass, pl.ClearEwb, pl.ClearEinv, pl.HasEwbPass, pl.HasEinvPass = "", "", false, false, false, false
	pl.GstPass, pl.ClearGst, pl.HasGstPass = "", false, false
	pl.EinvApiPass, pl.EwbApiPass, pl.ClearEinvApi, pl.ClearEwbApi, pl.HasEinvApiPass, pl.HasEwbApiPass = "", "", false, false, false, false
	pl.ItPass, pl.TracesPass, pl.ClearIt, pl.ClearTraces, pl.HasItPass, pl.HasTracesPass = "", "", false, false, false, false
	if c.Series == nil {
		c.Series = map[string]*Series{}
	}
	a.st.Clients[c.ID] = &c
	a.st.persist("clients")
	if a.st.gdirNote(c.GSTIN) {
		a.st.persist("gstdir")
	}
	a.audit(r, u, "client.save", c.Name, c.GSTIN+map[bool]string{true: " (staff)", false: ""}[staff])
	out := c
	out.Portal.mask()
	jsonOut(w, 200, out)
}

func (a *App) listParties(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := []*Party{}
	for _, p := range a.st.Parties {
		if p.ClientID == cid {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	jsonOut(w, 200, out)
}

func (a *App) saveParty(w http.ResponseWriter, r *http.Request, u *User) {
	var p Party
	if readBody(r, &p) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if old := a.st.Parties[p.ID]; !u.canClient(p.ClientID) || (p.ID != "" && old != nil && !u.canClient(old.ClientID)) {
		fail(w, 403, noClientAccess)
		return
	}
	if err := a.st.putParty(&p); err != nil {
		fail(w, 400, err.Error())
		return
	}
	a.st.persist("parties")
	if a.st.gdirNote(p.GSTIN) { // 1.28.0: into the GSTIN directory at once
		a.st.persist("gstdir")
		go a.gdirTick()
	}
	jsonOut(w, 200, p)
}

func (s *Store) putParty(p *Party) error {
	p.Name = strings.TrimSpace(p.Name)
	// 1.41.0: additional places of business – drop empty rows, number the unnamed ones
	var pl []Place
	for _, x := range p.ShipAddrs {
		x.Label = strings.TrimSpace(x.Label)
		a := &x.Addr
		a.Addr1, a.Addr2, a.City, a.Pin = strings.TrimSpace(a.Addr1), strings.TrimSpace(a.Addr2), strings.TrimSpace(a.City), strings.TrimSpace(a.Pin)
		a.GSTIN = strings.ToUpper(strings.TrimSpace(a.GSTIN))
		if a.Addr1 == "" && a.City == "" && a.Pin == "" {
			continue
		}
		if a.Pin != "" && !regexp.MustCompile(`^[1-9][0-9]{5}$`).MatchString(a.Pin) {
			return fmt.Errorf("%s – additional place %q: PIN code must be 6 digits.", p.Name, firstNonEmpty(x.Label, a.City))
		}
		if a.GSTIN != "" {
			if g := checkGSTIN(a.GSTIN, s.stateMap()); !g.Valid {
				return fmt.Errorf("%s – additional place %q: GSTIN %s", p.Name, firstNonEmpty(x.Label, a.City), strings.Join(g.Errors, "; "))
			}
			if a.StateCode == "" {
				a.StateCode = a.GSTIN[:2]
			}
		}
		if x.Label == "" {
			x.Label = firstNonEmpty(a.City, fmt.Sprintf("Place %d", len(pl)+1))
		}
		if len(pl) < 50 {
			pl = append(pl, x)
		}
	}
	p.ShipAddrs = pl
	p.GSTIN = strings.ToUpper(strings.TrimSpace(p.GSTIN))
	if p.Name == "" {
		return fmt.Errorf("Enter the party name.")
	}
	if s.Clients[p.ClientID] == nil {
		return fmt.Errorf("Select a client first.")
	}
	if p.GSTIN != "" {
		if g := checkGSTIN(p.GSTIN, s.stateMap()); !g.Valid {
			return fmt.Errorf("%s GSTIN: %s", p.Name, strings.Join(g.Errors, "; "))
		}
		if len(p.GSTIN) == 15 && reGSTINRegular.MatchString(p.GSTIN) {
			p.PAN = p.GSTIN[2:12]
		}
		if p.RegType == "" || p.RegType == "Unregistered" {
			p.RegType = "Regular"
		}
	} else if p.RegType == "" {
		p.RegType = "Unregistered"
	}
	p.Addr.Name = p.Name
	p.Addr.GSTIN = p.GSTIN
	p.Addr.LegalName = p.LegalName
	cleanAddr(&p.Addr)
	for _, o := range s.Parties {
		if o.ID != p.ID && o.ClientID == p.ClientID && p.GSTIN != "" && o.GSTIN == p.GSTIN && strings.EqualFold(o.Name, p.Name) {
			return fmt.Errorf("%s with this GSTIN already exists.", p.Name)
		}
	}
	if p.Kind == "" {
		p.Kind = "Both"
	}
	if p.ID == "" {
		p.ID = rid(8)
		p.Created = now()
		p.Active = true
	}
	s.Parties[p.ID] = p
	return nil
}

func (a *App) deleteParty(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID string }
	readBody(r, &in)
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if p := a.st.Parties[in.ID]; p != nil && !u.canClient(p.ClientID) {
		fail(w, 403, noClientAccess)
		return
	}
	if p := a.st.Parties[in.ID]; p != nil {
		n := 0
		for _, v := range a.st.Vouchers { // linked by id, or (imported bills) by GSTIN / name of the same client
			if v.PartyID == in.ID || (v.ClientID == p.ClientID && ((p.GSTIN != "" && v.BillTo.GSTIN == p.GSTIN) || (v.PartyID == "" && strings.EqualFold(strings.TrimSpace(v.BillTo.Name), strings.TrimSpace(p.Name))))) {
				n++
			}
		}
		if n > 0 {
			fail(w, 400, fmt.Sprintf("%s is used in %d document(s), so it can't be deleted – untick Active to hide it instead, or delete those documents first.", p.Name, n))
			return
		}
	}
	if p := a.st.Parties[in.ID]; p != nil {
		a.audit(r, u, "party.delete", p.Name, p.GSTIN)
	}
	delete(a.st.Parties, in.ID)
	a.st.persist("parties")
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func (a *App) listItems(w http.ResponseWriter, r *http.Request, u *User) {
	cid := r.URL.Query().Get("client")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := []*Item{}
	for _, it := range a.st.Items {
		if it.ClientID == cid {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	jsonOut(w, 200, out)
}

func (s *Store) putItem(it *Item) error {
	it.Name = strings.TrimSpace(it.Name)
	it.HSN = strings.TrimSpace(it.HSN)
	it.UQC = strings.ToUpper(strings.TrimSpace(it.UQC))
	if it.Name == "" {
		return fmt.Errorf("Enter the item name.")
	}
	if s.Clients[it.ClientID] == nil {
		return fmt.Errorf("Select a client first.")
	}
	if it.HSN != "" && !reHSN.MatchString(it.HSN) {
		return fmt.Errorf("%s: HSN/SAC must be 4, 6 or 8 digits.", it.Name)
	}
	// 1.41.0: stock item configuration
	cfg := s.Clients[it.ClientID].ItemCfg
	if cfg != nil {
		switch cfg.NameCase {
		case "upper":
			it.Name = strings.ToUpper(it.Name)
		case "title":
			it.Name = titleCase(it.Name)
		}
		if cfg.DupWarn {
			for _, o := range s.Items {
				if o.ClientID == it.ClientID && o.ID != it.ID && strings.EqualFold(strings.TrimSpace(o.Name), it.Name) {
					return fmt.Errorf("An item named %q already exists – use a different name or edit that item.", o.Name)
				}
			}
		}
	}
	it.Group, it.Category, it.Barcode, it.Notes = strings.TrimSpace(it.Group), strings.TrimSpace(it.Category), strings.TrimSpace(it.Barcode), strings.TrimSpace(it.Notes)
	it.AltUQC = strings.ToUpper(strings.TrimSpace(it.AltUQC))
	switch it.Taxability {
	case "Exempt", "Nil", "NonGST":
		it.GSTRate, it.CessRate = 0, 0
	default:
		it.Taxability = ""
	}
	if it.AltUQC == "" || it.AltUQC == it.UQC || it.AltConv <= 0 {
		it.AltUQC, it.AltConv = "", 0
	}
	for _, v := range []*float64{&it.MRP, &it.Reorder, &it.MinQty, &it.OpenRate, &it.Disc} {
		if *v < 0 {
			*v = 0
		}
	}
	if it.Disc > 100 {
		return fmt.Errorf("%s: discount cannot be more than 100%%.", it.Name)
	}
	if it.ID == "" {
		it.ID = rid(8)
		it.Active = true
	}
	s.Items[it.ID] = it
	return nil
}

func (a *App) saveItem(w http.ResponseWriter, r *http.Request, u *User) {
	var it Item
	if readBody(r, &it) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if old := a.st.Items[it.ID]; !u.canClient(it.ClientID) || (it.ID != "" && old != nil && !u.canClient(old.ClientID)) {
		fail(w, 403, noClientAccess)
		return
	}
	if err := a.st.putItem(&it); err != nil {
		fail(w, 400, err.Error())
		return
	}
	a.st.persist("items")
	jsonOut(w, 200, it)
}

func (a *App) deleteItem(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID string }
	readBody(r, &in)
	a.st.mu.Lock()
	if it := a.st.Items[in.ID]; it != nil && !u.canClient(it.ClientID) {
		a.st.mu.Unlock()
		fail(w, 403, noClientAccess)
		return
	}
	if it := a.st.Items[in.ID]; it != nil {
		n := 0
		for _, v := range a.st.Vouchers {
			for _, l := range v.Lines {
				if l.ItemID == in.ID {
					n++
					break
				}
			}
		}
		if n > 0 {
			a.st.mu.Unlock()
			fail(w, 400, fmt.Sprintf("%s is used in %d document(s), so it can't be deleted – untick Active to hide it from new bills instead.", it.Name, n))
			return
		}
		a.audit(r, u, "item.delete", it.Name, it.HSN)
	}
	delete(a.st.Items, in.ID)
	a.st.persist("items")
	a.st.mu.Unlock()
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func (a *App) saveStates(w http.ResponseWriter, r *http.Request, u *User) {
	var in []*State
	if readBody(r, &in) != nil || len(in) == 0 {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	a.st.States = in
	a.st.persist("states")
	a.st.mu.Unlock()
	jsonOut(w, 200, map[string]bool{"ok": true})
}

/* ---------------- vouchers ---------------- */

func (a *App) listVouchers(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	cid, typ, from, to := q.Get("client"), q.Get("type"), q.Get("from"), q.Get("to")
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type row struct {
		ID, Type, No, Date, Party, GSTIN, Status, EwbNo, IRN string
		ErrCount                                             int
		B2C                                                  bool
		Taxable, Tax, Total, Due                             float64
		Gst                                                  *gstState `json:"Gst,omitempty"`
	}
	out := []row{}
	for _, v := range a.st.vouchersOf(cid) {
		if (typ != "" && v.Type != typ) || (from != "" && v.Date < from) || (to != "" && v.Date > to) {
			continue
		}
		due := 0.0
		if v.Type == "INV" || v.Type == "PUR" || v.Type == "DN" {
			due = a.st.outstanding(v)
		}
		out = append(out, row{v.ID, v.Type, v.No, v.Date, v.BillTo.Name, v.BillTo.GSTIN, v.Status, v.EwbNo, v.IRN, v.ErrCount, v.Consolidated,
			v.Totals.Taxable, r2(v.Totals.IGST + v.Totals.CGST + v.Totals.SGST + v.Totals.Cess), v.Totals.Total, due, nil})
		if u.clientGST() {
			out[len(out)-1].Gst = a.st.gstStateOf(v)
		}
	}
	jsonOut(w, 200, out)
}

func (a *App) getVoucher(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	v := a.st.Vouchers[r.PathValue("id")]
	if v == nil || !u.canClient(v.ClientID) {
		fail(w, 404, "Not found.")
		return
	}
	c := a.st.Clients[v.ClientID]
	jsonOut(w, 200, map[string]any{"voucher": v, "issues": validate(v, c, a.st), "words": amountInWords(v.Totals.Total),
		"taxWords": amountInWords(v.Totals.IGST + v.Totals.CGST + v.Totals.SGST + v.Totals.Cess), "client": c})
}

func (a *App) prepare(v *Voucher) (*Client, error) {
	c := a.st.Clients[v.ClientID]
	if c == nil {
		return nil, fmt.Errorf("Select a client first.")
	}
	if voucherTitles[v.Type] == "" {
		return nil, fmt.Errorf("Unknown voucher type.")
	}
	v.No = strings.TrimSpace(v.No)
	cleanAddr(&v.BillTo)
	cleanAddr(&v.ShipTo)
	cleanAddr(&v.DispatchFrom)
	if v.ShipSame {
		v.ShipTo = Address{}
	}
	if v.DispatchSame {
		v.DispatchFrom = Address{}
	}
	if v.POS == "" && v.Type != "PUR" {
		v.POS = v.BillTo.StateCode
	}
	if v.Type == "PUR" && v.POS == "" {
		v.POS = c.StateCode()
	}
	v.Transport.VehicleNo = strings.ToUpper(strings.NewReplacer(" ", "", "-", "").Replace(v.Transport.VehicleNo))
	v.Transport.TransporterID = strings.ToUpper(strings.TrimSpace(v.Transport.TransporterID))
	if v.Transport.VehicleType == "" {
		v.Transport.VehicleType = "R"
	}
	for i := 0; i < len(v.Lines); i++ {
		l := v.Lines[i]
		if strings.TrimSpace(l.Desc) == "" && l.Qty == 0 && l.Rate == 0 {
			v.Lines = append(v.Lines[:i], v.Lines[i+1:]...)
			i--
			continue
		}
		l.HSN = strings.TrimSpace(l.HSN)
		l.UQC = strings.ToUpper(l.UQC)
	}
	for _, al := range v.Allocs {
		if o := a.st.Vouchers[al.VoucherID]; o != nil {
			al.No = o.No
		}
	}
	if v.OrigID != "" {
		if o := a.st.Vouchers[v.OrigID]; o != nil {
			v.OrigNo, v.OrigDate = o.No, o.Date
		}
	}
	compute(v, c)
	return c, nil
}

func (a *App) checkVoucher(w http.ResponseWriter, r *http.Request, u *User) {
	var v Voucher
	if readBody(r, &v) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	if !u.canClient(v.ClientID) {
		fail(w, 403, noClientAccess)
		return
	}
	c, err := a.prepare(&v)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	jsonOut(w, 200, map[string]any{"voucher": v, "issues": validate(&v, c, a.st), "words": amountInWords(v.Totals.Total)})
}

func (a *App) saveVoucher(w http.ResponseWriter, r *http.Request, u *User) {
	var v Voucher
	if readBody(r, &v) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	if old := a.st.Vouchers[v.ID]; !u.canClient(v.ClientID) || (v.ID != "" && old != nil && !u.canClient(old.ClientID)) {
		fail(w, 403, noClientAccess)
		return
	}
	c, err := a.prepare(&v)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if old := a.st.Vouchers[v.ID]; v.ID != "" && old != nil {
		if old.Status == "cancelled" {
			fail(w, 400, "A cancelled document cannot be edited.")
			return
		}
		if c.LockUpto != "" && old.Date <= c.LockUpto {
			fail(w, 400, "This document is in a locked period (return filed).")
			return
		}
		if msg := old.filedLock(); msg != "" {
			fail(w, 400, msg)
			return
		}
		if u.Role != "admin" {
			p := a.set.sec().Staff
			if !p.EditOthers && old.CreatedBy != u.Name {
				a.audit(r, u, "denied", old.No, "edit another user's document")
				fail(w, 403, "Staff can edit only the documents they created ("+old.No+" was created by "+old.CreatedBy+").")
				return
			}
			if p.EditDays > 0 && now()-old.CreatedAt > int64(p.EditDays)*86400000 {
				a.audit(r, u, "denied", old.No, "edit after time limit")
				fail(w, 403, fmt.Sprintf("Staff can edit a document only within %d day(s) of creating it. Ask the admin.", p.EditDays))
				return
			}
		}
		v.CreatedBy, v.CreatedAt = old.CreatedBy, old.CreatedAt
		v.EwbCancel, v.IrnCancel = old.EwbCancel, old.IrnCancel                                                                                         // recorded only from portal results
		v.Hold, v.FileIn, v.FiledIn, v.FiledOn, v.FiledARN, v.FiledMatch = old.Hold, old.FileIn, old.FiledIn, old.FiledOn, old.FiledARN, old.FiledMatch // set only from the filing page
		v.HoldReason = old.HoldReason
	}
	// Compliance is a reminder by default: the bill is saved and the errors stay listed on it.
	// Only a missing / duplicate number or date and a locked period always stop the save.
	issues := validate(&v, c, a.st)
	block := a.set.sec().Compliance == "block"
	v.ErrCount = 0
	for _, is := range issues {
		if is.Level != "error" {
			continue
		}
		v.ErrCount++
		if block || hardIssue(is.Msg) {
			msg := "Fix the errors before saving."
			if !block {
				msg = "This must be fixed before saving: " + is.Msg
			}
			jsonOut(w, 422, map[string]any{"error": msg, "issues": issues, "voucher": v})
			return
		}
	}
	act := "voucher.edit"
	if v.ID == "" {
		v.ID = rid(10)
		v.CreatedBy, v.CreatedAt = u.Name, now()
		act = "voucher.create"
	}
	v.Status = "active"
	v.UpdatedBy, v.UpdatedAt = u.Name, now()
	masters, pc, ic := a.autoMasters(&v, c)
	if pc {
		a.st.persist("parties")
	}
	if ic {
		a.st.persist("items")
	}
	a.st.Vouchers[v.ID] = &v
	a.st.persist("vouchers")
	a.audit(r, u, act, voucherTitles[v.Type]+" "+v.No, fmt.Sprintf("%s · %s · Rs %.2f", c.Name, v.BillTo.Name, v.Totals.Total))
	jsonOut(w, 200, map[string]any{"voucher": v, "issues": issues, "masters": masters})
}

func (a *App) cancelVoucher(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, Reason string }
	readBody(r, &in)
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	v := a.st.Vouchers[in.ID]
	if v == nil || !u.canClient(v.ClientID) {
		fail(w, 404, "Not found.")
		return
	}
	if c := a.st.Clients[v.ClientID]; c != nil && c.LockUpto != "" && v.Date <= c.LockUpto {
		fail(w, 400, "This document is in a locked period (return filed). Issue a credit note instead.")
		return
	}
	if msg := v.filedLock(); msg != "" {
		fail(w, 400, msg)
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Give a reason for cancelling.")
		return
	}
	v.Status = "cancelled"
	v.CancelWhy = in.Reason
	v.UpdatedBy, v.UpdatedAt = u.Name, now()
	a.st.persist("vouchers")
	a.audit(r, u, "voucher.cancel", voucherTitles[v.Type]+" "+v.No, in.Reason)
	jsonOut(w, 200, v)
}

func (a *App) nextNo(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	c := a.st.Clients[q.Get("client")]
	if c == nil {
		fail(w, 400, "Select a client.")
		return
	}
	d := q.Get("date")
	if d == "" {
		d = time.Now().Format("2006-01-02")
	}
	jsonOut(w, 200, map[string]string{"no": a.st.nextNumber(c, q.Get("type"), d)})
}

func (a *App) outstandingList(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type row struct {
		ID, No, Date string
		Total, Due   float64
	}
	want := "INV"
	if q.Get("side") == "pay" {
		want = "PUR"
	}
	out := []row{}
	for _, v := range a.st.vouchersOf(q.Get("client")) {
		if v.Status == "cancelled" || (v.Type != want && !(want == "INV" && v.Type == "DN")) || v.PartyID != q.Get("party") {
			continue
		}
		if d := a.st.outstanding(v); d > 0.009 || v.ID == q.Get("include") {
			out = append(out, row{v.ID, v.No, v.Date, v.Totals.Total, d})
		}
	}
	jsonOut(w, 200, out)
}

/* ---------------- users ---------------- */

func (a *App) listUsers(w http.ResponseWriter, r *http.Request, u *User) {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	out := []map[string]any{}
	for _, x := range a.st.Users {
		out = append(out, pubUser(x))
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["created"].(int64) < out[j]["created"].(int64) })
	jsonOut(w, 200, out)
}

func (a *App) saveUser(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		ID, Name, Email, Password, Role string
		Disabled, MustChange            bool
		ClientAccess                    *string   // "all" | "selected"; nil = leave unchanged
		Clients                         *[]string // client IDs for "selected"
		SeeAbstract, SeeGST             *bool     // client logins: GST abstract / GST options
		ApiEinv, ApiEwb                 *bool     // client logins: e-invoice / e-way bill generation (1.19.0)
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	defer a.cdKick() // staff changes reach the ClientDesk server right away
	t := a.st.Users[in.ID]
	if t == nil {
		in.Email = strings.ToLower(strings.TrimSpace(in.Email))
		if in.Name == "" || !strings.Contains(in.Email, "@") || in.Password == "" {
			fail(w, 400, "Enter name, email ID and a temporary password.")
			return
		}
		for _, x := range a.st.Users {
			if strings.EqualFold(x.Email, in.Email) {
				fail(w, 400, "A user with this email ID already exists.")
				return
			}
		}
		if err := a.set.sec().checkPw(in.Password, in.Email, in.Name); err != nil {
			fail(w, 400, err.Error())
			return
		}
		t = &User{ID: rid(8), Email: in.Email, Created: now()}
		a.st.Users[t.ID] = t
		defer a.audit(r, u, "user.create", in.Email, in.Role)
	} else if in.Password != "" {
		if err := a.set.sec().checkPw(in.Password, t.Email, t.Name); err != nil {
			fail(w, 400, err.Error())
			return
		}
		defer a.audit(r, u, "user.reset", t.Email, "")
	} else {
		defer a.audit(r, u, "user.update", t.Email, fmt.Sprintf("role %s, disabled %v", in.Role, in.Disabled))
	}
	if t.ID == u.ID && (in.Disabled || (in.Role != "" && in.Role != "admin")) {
		fail(w, 400, "You cannot disable or demote your own admin account.")
		return
	}
	if in.Name != "" {
		t.Name = strings.TrimSpace(in.Name)
	}
	if in.Role == "admin" || in.Role == "staff" || in.Role == "client" {
		t.Role = in.Role
	} else if t.Role == "" {
		t.Role = "staff"
	}
	if in.Password != "" {
		t.setPw(in.Password)
		t.MustChange = in.MustChange
	}
	t.Disabled = in.Disabled
	if in.SeeAbstract != nil {
		t.SeeAbstract = *in.SeeAbstract
	}
	if in.SeeGST != nil {
		t.SeeGST = *in.SeeGST
	}
	if in.ApiEinv != nil {
		t.ApiEinv = *in.ApiEinv
	}
	if in.ApiEwb != nil {
		t.ApiEwb = *in.ApiEwb
	}
	if in.ClientAccess != nil {
		if *in.ClientAccess == "selected" {
			ids := []string{}
			if in.Clients != nil {
				seen := map[string]bool{}
				for _, id := range *in.Clients {
					if a.st.Clients[id] != nil && !seen[id] {
						seen[id] = true
						ids = append(ids, id)
					}
				}
			}
			t.ClientAccess, t.Clients = "selected", ids
		} else {
			t.ClientAccess, t.Clients = "all", nil
		}
		names := []string{}
		for _, id := range t.Clients {
			names = append(names, a.st.Clients[id].Name)
		}
		desc := "all clients"
		if t.ClientAccess == "selected" {
			desc = fmt.Sprintf("%d client(s): %s", len(names), strings.Join(names, ", "))
		}
		defer a.audit(r, u, "user.clients", t.Email, desc)
	}
	if t.Disabled || in.Password != "" {
		for k, s := range a.st.Sessions {
			if s.UID == t.ID && t.ID != u.ID {
				delete(a.st.Sessions, k)
			}
		}
		a.st.persist("sessions")
	}
	a.st.persist("users")
	jsonOut(w, 200, pubUser(t))
}

// portalCred returns one saved portal login for a client the user may work on.
// Every call is written to the audit log.
func (a *App) portalCred(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	a.st.mu.RLock()
	c := a.st.Clients[q.Get("client")]
	var p PortalLogins
	if c != nil {
		p = c.Portal
	}
	a.st.mu.RUnlock()
	if c == nil || !u.canClient(c.ID) {
		fail(w, 404, "Not found.")
		return
	}
	k := pwKindOf(q.Get("kind"))
	if k == nil {
		fail(w, 400, "Unknown portal.")
		return
	}
	view := q.Get("purpose") == "view"
	// 1.42.0: API-user passwords and the "show password" view are admin only, and the view needs
	// the admin to have unlocked with their own Billing password in the last 10 minutes.
	if (view || k.Key == "einvapi" || k.Key == "ewbapi") && u.Role != "admin" {
		fail(w, 403, "Only the admin can see saved passwords.")
		return
	}
	if view && a.pwUnlockedUntil(r, u) == 0 {
		fail(w, 423, "LOCKED: type your Billing password to see saved passwords.")
		return
	}
	user, enc, label := *k.user(&p), *k.enc(&p), k.Label
	if enc == "" {
		fail(w, 404, "No "+label+" password saved for this client.")
		return
	}
	pw, err := openText(enc)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	how := " login copied"
	switch q.Get("purpose") {
	case "autofill":
		how = " login auto-filled (browser helper)"
	case "view":
		how = " password viewed by admin"
	}
	a.audit(r, u, "portal.password", c.Name, label+how)
	out := map[string]string{"user": user, "pass": pw}
	if k.Key == "traces" {
		out["tan"] = p.TracesTan
	}
	jsonOut(w, 200, out)
}

// hardIssue: problems that would corrupt the books, so they stop a save even in reminder mode.
func hardIssue(msg string) bool {
	for _, k := range []string{"number is required", "is already used", "already entered", "Date is required", "Books are locked"} {
		if strings.Contains(msg, k) {
			return true
		}
	}
	return false
}

// POST /api/vouchers/delete {id, dry}
// Admin only. Removes a document completely – only when that is safe: not in a locked (filed) period,
// no IRN / e-way bill, and no receipt, payment or note depends on it. Issued documents that are
// already reported should be cancelled instead. A full backup is taken first.
func (a *App) deleteVoucher(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		ID  string
		Dry bool
	}
	readBody(r, &in)
	check := func() (*Voucher, string) { return a.delBlock(u, in.ID, nil) }
	a.st.mu.RLock()
	v, why := check()
	a.st.mu.RUnlock()
	if v == nil {
		fail(w, 404, why)
		return
	}
	if why != "" {
		fail(w, 400, why)
		return
	}
	if in.Dry {
		jsonOut(w, 200, map[string]any{"ok": true, "no": v.No, "type": v.Type, "total": v.Totals.Total})
		return
	}
	a.recordBackup() // safety net
	backupMu.Lock()
	bErr := lastBackup.Err
	backupMu.Unlock()
	if bErr != "" {
		fail(w, 500, "Not deleted – the safety backup failed: "+bErr)
		return
	}
	a.st.mu.Lock()
	v, why = check() // again, now under the write lock
	if v == nil || why != "" {
		a.st.mu.Unlock()
		fail(w, 400, firstNonEmpty(why, "Not found."))
		return
	}
	delete(a.st.Vouchers, v.ID)
	a.st.persist("vouchers")
	a.st.mu.Unlock()
	a.audit(r, u, "voucher.delete", voucherTitles[v.Type]+" "+v.No, fmt.Sprintf("%s · %s · Rs %.2f (deleted; backup taken)", v.BillTo.Name, ddmmyyyy(v.Date, "-"), v.Totals.Total))
	jsonOut(w, 200, map[string]any{"ok": true, "no": v.No})
}

// delBlock says why a voucher can't be deleted ("" = it can). skip: vouchers being deleted in the same batch.
func (a *App) delBlock(u *User, id string, skip map[string]bool) (*Voucher, string) {
	v := a.st.Vouchers[id]
	if v == nil || !u.canClient(v.ClientID) {
		return nil, "Not found."
	}
	c := a.st.Clients[v.ClientID]
	if c != nil && c.LockUpto != "" && v.Date <= c.LockUpto {
		return v, "This document is in a locked period (books locked up to " + ddmmyyyy(c.LockUpto, "-") + " – return filed), so it can't be deleted. Cancel it or issue a note instead."
	}
	if msg := v.filedLock(); msg != "" {
		return v, msg
	}
	if v.IRN != "" {
		return v, "An IRN was generated for this document – cancel the IRN on the e-invoice portal and use Cancel here instead of deleting."
	}
	if v.EwbNo != "" {
		return v, "An e-way bill (" + v.EwbNo + ") is linked to this document – cancel the e-way bill on the portal and use Cancel here instead of deleting."
	}
	var deps []string
	for _, o := range a.st.Vouchers {
		if o.ClientID != v.ClientID || o.ID == v.ID || o.Status == "cancelled" || skip[o.ID] {
			continue
		}
		for _, al := range o.Allocs {
			if al.VoucherID == v.ID {
				deps = append(deps, voucherTitles[o.Type]+" "+o.No)
				break
			}
		}
		if o.OrigID == v.ID {
			deps = append(deps, voucherTitles[o.Type]+" "+o.No)
		}
	}
	if len(deps) > 0 {
		return v, "These documents refer to it: " + strings.Join(deps, ", ") + ". Delete or change them first."
	}
	return v, ""
}

// POST /api/vouchers/delete-many {ids, dry} – deletes the ones that are free to go, reports the rest.
func (a *App) deleteVouchers(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		IDs []string
		Dry bool
	}
	if readBody(r, &in) != nil || len(in.IDs) == 0 {
		fail(w, 400, "Select the documents first.")
		return
	}
	if len(in.IDs) > 2000 {
		fail(w, 400, "At most 2000 documents at a time.")
		return
	}
	type res struct {
		ID, No, Type, Party, Date, Why string
		Total                          float64
	}
	plan := func() ([]res, []res) {
		skip := map[string]bool{}
		for _, id := range in.IDs {
			skip[id] = true
		}
		var ok, bad []res
		for _, id := range in.IDs {
			v, why := a.delBlock(u, id, skip)
			if v == nil {
				continue
			}
			x := res{v.ID, v.No, v.Type, v.BillTo.Name, v.Date, why, v.Totals.Total}
			if v.Type == "RCPT" || v.Type == "PYMT" {
				x.Total = v.Amount
			}
			if why == "" {
				ok = append(ok, x)
			} else {
				bad = append(bad, x)
			}
		}
		return ok, bad
	}
	a.st.mu.RLock()
	ok, bad := plan()
	a.st.mu.RUnlock()
	if in.Dry || len(ok) == 0 {
		jsonOut(w, 200, map[string]any{"ok": ok, "blocked": bad, "deleted": 0})
		return
	}
	a.recordBackup()
	backupMu.Lock()
	bErr := lastBackup.Err
	backupMu.Unlock()
	if bErr != "" {
		fail(w, 500, "Nothing deleted – the safety backup failed: "+bErr)
		return
	}
	a.st.mu.Lock()
	ok, bad = plan() // again under the write lock
	for _, x := range ok {
		delete(a.st.Vouchers, x.ID)
	}
	if len(ok) > 0 {
		a.st.persist("vouchers")
	}
	a.st.mu.Unlock()
	for _, x := range ok {
		a.audit(r, u, "voucher.delete", voucherTitles[x.Type]+" "+x.No, fmt.Sprintf("%s · %s · Rs %.2f (bulk delete; backup taken)", x.Party, ddmmyyyy(x.Date, "-"), x.Total))
	}
	jsonOut(w, 200, map[string]any{"ok": ok, "blocked": bad, "deleted": len(ok)})
}

// POST /api/clients/folder {id, folder} – admin and staff can set the client's working folder.
func (a *App) saveClientFolder(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct{ ID, Folder string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	in.Folder = strings.TrimSpace(strings.Trim(strings.TrimSpace(in.Folder), `"`))
	if len(in.Folder) > 400 || strings.ContainsAny(in.Folder, "\x00\n\r<>") {
		fail(w, 400, "That folder path is not valid.")
		return
	}
	a.st.mu.Lock()
	c := a.st.Clients[in.ID]
	if c == nil || !u.canClient(c.ID) {
		a.st.mu.Unlock()
		fail(w, 404, "Client not found.")
		return
	}
	c.Folder = in.Folder
	a.st.persist("clients")
	a.st.mu.Unlock()
	a.audit(r, u, "client.folder", c.Name, in.Folder)
	jsonOut(w, 200, map[string]any{"ok": true, "folder": in.Folder})
}

// POST /api/admin/clients/printcopy {from, ids} – copy one client's print settings (format + options) to others
func (a *App) clientsPrintCopy(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		From string   `json:"from"`
		IDs  []string `json:"ids"`
	}
	if readBody(r, &in) != nil || len(in.IDs) == 0 {
		fail(w, 400, "Choose the clients.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	src := a.st.Clients[in.From]
	if src == nil {
		fail(w, 404, "Client not found.")
		return
	}
	n := 0
	for _, id := range in.IDs {
		c := a.st.Clients[id]
		if c == nil || c.ID == src.ID {
			continue
		}
		c.PrintFmt = src.PrintFmt
		if src.PrintSet != nil {
			ps := *src.PrintSet
			ps.Copies = append([]int(nil), src.PrintSet.Copies...)
			c.PrintSet = &ps
		} else {
			c.PrintSet = nil
		}
		n++
	}
	a.st.persist("clients")
	a.audit(r, u, "client.printcopy", src.Name, itoa(n)+" client(s)")
	jsonOut(w, 200, map[string]int{"copied": n})
}

// POST /api/itemcfg {client, cfg} – 1.41.0 stock item configuration of one client (office logins).
func (a *App) saveItemCfg(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Client string
		Cfg    *ItemCfg
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	a.st.mu.Lock()
	defer a.st.mu.Unlock()
	c := a.st.Clients[in.Client]
	if c == nil || !u.canClient(in.Client) {
		fail(w, 403, noClientAccess)
		return
	}
	if in.Cfg == nil {
		c.ItemCfg = nil
	} else {
		x := in.Cfg
		clean := func(l []string) []string {
			var o []string
			seen := map[string]bool{}
			for _, v := range l {
				v = strings.TrimSpace(v)
				if v != "" && len(v) <= 60 && !seen[strings.ToLower(v)] && len(o) < 200 {
					seen[strings.ToLower(v)] = true
					o = append(o, v)
				}
			}
			return o
		}
		x.Groups, x.Categories = clean(x.Groups), clean(x.Categories)
		x.DefUQC = strings.ToUpper(strings.TrimSpace(x.DefUQC))
		if x.NameCase != "upper" && x.NameCase != "title" {
			x.NameCase = ""
		}
		if x.DefTax != "Exempt" && x.DefTax != "Nil" && x.DefTax != "NonGST" {
			x.DefTax = ""
		}
		use := map[string]bool{}
		for _, k := range []string{"group", "category", "tax", "alt", "mrp", "barcode", "reorder", "minqty", "openrate", "disc", "notes", "partno", "cess"} {
			if x.Use[k] {
				use[k] = true
			}
		}
		x.Use = use
		c.ItemCfg = x
	}
	a.st.persist("clients")
	a.audit(r, u, "itemcfg", c.Name, "stock item configuration saved")
	jsonOut(w, 200, map[string]any{"ok": true, "itemCfg": c.ItemCfg})
}
