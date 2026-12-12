package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

/* ---------------- settings model ---------------- */

type Appearance struct {
	AppName    string      `json:"appName"`
	Tagline    string      `json:"tagline"`
	Theme      string      `json:"theme"`   // light | dark | system
	Accent     string      `json:"accent"`  // #rrggbb
	Density    string      `json:"density"` // comfortable | compact | roomy (1.30.0)
	FontSize   int         `json:"fontSize"`
	Weight     string      `json:"weight,omitempty"`     // 1.30.0: normal | bold (screen text)
	Contrast   string      `json:"contrast,omitempty"`   // 1.30.0: normal | high
	DateFmt    string      `json:"dateFmt"`              // dd-mm-yyyy | dd/mm/yyyy | dd-mon-yyyy | dd.mm.yyyy
	Landing    string      `json:"landing"`              // dash | list/INV | pick
	Sidebar    string      `json:"sidebar"`              // full | icons
	Layout     string      `json:"layout"`               // side | top
	Menu       string      `json:"menu"`                 // classic | grouped
	MenuLayout *MenuLayout `json:"menuLayout,omitempty"` // office menu arrangement (grouped menu)
	Skin       string      `json:"skin"`                 // classic | ocean | royal | sunset | slate | paper | forest | midnight
	Font       string      `json:"font"`                 // segoe | calibri | verdana | georgia | system
	Corners    string      `json:"corners"`              // rounded | square | soft
	FolderRoot string      `json:"folderRoot"`           // default parent folder of client folders
	Width      string      `json:"width,omitempty"`      // full | wide | boxed
	Cards      string      `json:"cards,omitempty"`      // shadow | outline | flat
	Tables     string      `json:"tables,omitempty"`     // striped | plain | lines
	Header     string      `json:"header,omitempty"`     // light | accent | dark
	Buttons    string      `json:"buttons,omitempty"`    // normal | pill
	SideBg     string      `json:"sideBg,omitempty"`     // own menu colour #rrggbb
	MainBg     string      `json:"mainBg,omitempty"`     // own page background #rrggbb
	Hints      string      `json:"hints,omitempty"`      // icon (tap i) | text (always shown)
}

type PrintSet struct {
	Copies      []int  `json:"copies"` // default ticked copies for a tax invoice (0 original,1 duplicate,2 triplicate)
	PartNo      bool   `json:"partNo"`
	Discount    bool   `json:"discount"`
	Bank        bool   `json:"bank"`
	HSNSummary  bool   `json:"hsnSummary"`
	ClientLogo  bool   `json:"clientLogo"`
	FontSize    int    `json:"fontSize"` // 9..11 pt-ish
	Footer      string `json:"footer"`
	PrintedBy   bool   `json:"printedBy"`
	SignSpaceMM int    `json:"signSpace"`
	PrintFmt           // firm-wide paper / font / style / watermark (a client can override)
}

type Perms struct {
	Cancel        bool `json:"cancel"`
	DeleteMasters bool `json:"deleteMasters"`
	Export        bool `json:"export"`
	Import        bool `json:"import"`
	EditOthers    bool `json:"editOthers"`
	EditDays      int  `json:"editDays"` // 0 = no limit
}

type Security struct {
	MinLen       int      `json:"minLen"`
	NeedUpper    bool     `json:"needUpper"`
	NeedDigit    bool     `json:"needDigit"`
	NeedSymbol   bool     `json:"needSymbol"`
	ExpiryDays   int      `json:"expiryDays"`   // 0 = never
	IdleMin      int      `json:"idleMin"`      // 0 = off
	SessionHours int      `json:"sessionHours"` // max session age
	MaxSessions  int      `json:"maxSessions"`  // per user, 0 = unlimited
	MaxAttempts  int      `json:"maxAttempts"`
	LockMin      int      `json:"lockMin"`
	AllowedNets  []string `json:"allowedNets"` // blank = any PC on the office network
	Staff        Perms    `json:"staff"`
	BackupHours  int      `json:"backupHours"`
	BackupKeep   int      `json:"backupKeep"`
	// Compliance: "remind" (default) = errors are shown but the bill can still be saved
	// (old bills, special cases); "block" = errors must be fixed before saving.
	Compliance string `json:"compliance"`
}

type Settings struct {
	Look     Appearance `json:"look"`
	Print    PrintSet   `json:"print"`
	Security Security   `json:"security"`
	Link     LinkKey    `json:"link"` // Tax Practice Desk link key (only a hash is kept)
	Updated  int64      `json:"updated"`
	By       string     `json:"by"`
}

type Prefs struct {
	Theme      string                 `json:"theme,omitempty"`
	Accent     string                 `json:"accent,omitempty"`
	Density    string                 `json:"density,omitempty"`
	FontSize   int                    `json:"fontSize,omitempty"`
	Weight     string                 `json:"weight,omitempty"`   // 1.30.0: normal | bold
	Contrast   string                 `json:"contrast,omitempty"` // 1.30.0: normal | high
	Zoom       int                    `json:"zoom,omitempty"`     // 1.30.0: screen size in % (100 = normal)
	Landing    string                 `json:"landing,omitempty"`
	Sidebar    string                 `json:"sidebar,omitempty"`
	Layout     string                 `json:"layout,omitempty"`
	Menu       string                 `json:"menu,omitempty"`
	MenuLayout *MenuLayout            `json:"menuLayout,omitempty"` // own menu arrangement
	Skin       string                 `json:"skin,omitempty"`
	Font       string                 `json:"font,omitempty"`
	Corners    string                 `json:"corners,omitempty"`
	Width      string                 `json:"width,omitempty"`   // full | wide | boxed
	Cards      string                 `json:"cards,omitempty"`   // shadow | outline | flat
	Tables     string                 `json:"tables,omitempty"`  // striped | plain | lines
	Header     string                 `json:"header,omitempty"`  // light | accent | dark
	Buttons    string                 `json:"buttons,omitempty"` // normal | pill
	SideBg     string                 `json:"sideBg,omitempty"`  // own menu colour #rrggbb
	MainBg     string                 `json:"mainBg,omitempty"`  // own page background #rrggbb
	Hints      string                 `json:"hints,omitempty"`   // icon (tap i) | text (always shown)
	Sound      *SoundPref             `json:"sound,omitempty"`   // notification sounds (1.11.0)
	Chrome     *ChromePref            `json:"chrome,omitempty"`  // 1.38.0: own sidebar tools and header
	Design     map[string]*PageDesign `json:"design,omitempty"`  // 1.39.0: own layout of dashboards / GST workspace
}

// PageDesign: the user's own arrangement of one page – order of the blocks, hidden blocks, width of each block
// (columns out of 12) and folded blocks. Keys are made by the page (id or heading of each block).
type PageDesign struct {
	Order []string       `json:"order,omitempty"`
	Hide  []string       `json:"hide,omitempty"`
	W     map[string]int `json:"w,omitempty"`
	Fold  []string       `json:"fold,omitempty"`
}

func cleanKeys(in []string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k == "" || len(k) > 100 || seen[k] {
			continue
		}
		seen[k] = true
		if out = append(out, k); len(out) >= max {
			break
		}
	}
	return out
}

func cleanDesign(m map[string]*PageDesign) map[string]*PageDesign {
	if len(m) == 0 {
		return nil
	}
	out := map[string]*PageDesign{}
	for pg, d := range m {
		if d == nil || len(pg) > 60 || len(out) >= 30 {
			continue
		}
		c := &PageDesign{Order: cleanKeys(d.Order, 300), Hide: cleanKeys(d.Hide, 300), Fold: cleanKeys(d.Fold, 300), W: map[string]int{}}
		for k, v := range d.W {
			if len(k) <= 100 && len(c.W) < 300 && (v == 3 || v == 4 || v == 6 || v == 8 || v == 9 || v == 12) {
				c.W[k] = v
			}
		}
		if len(c.W) == 0 {
			c.W = nil
		}
		if len(c.Order)+len(c.Hide)+len(c.Fold)+len(c.W) > 0 {
			out[pg] = c
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ChromePref: where each tool sits – side (menu bar) | head (top bar) | hide – and how the side tools look.
type ChromePref struct {
	Place map[string]string `json:"place,omitempty"`
	Style string            `json:"style,omitempty"` // list | icons
}

var chromeItems = []string{"folder", "calc", "disp", "user", "editc", "fy", "search", "portal", "theme"}

func (c *ChromePref) clean() *ChromePref {
	if c == nil {
		return nil
	}
	out := &ChromePref{Place: map[string]string{}, Style: oneOf(c.Style, "list", "list", "icons")}
	for _, k := range chromeItems {
		if v := c.Place[k]; v == "side" || v == "head" || v == "hide" {
			if k == "user" && v == "hide" {
				v = "side" // sign-out and password must stay reachable
			}
			out.Place[k] = v
		}
	}
	return out
}

// SoundPref: notification sound of one user.
type SoundPref struct {
	Tone    string          `json:"tone"`              // chime, ding, bell, … or off
	ErrTone string          `json:"errTone,omitempty"` // tone for errors
	Volume  int             `json:"volume"`            // 0–100
	Events  map[string]bool `json:"events,omitempty"`  // task, overdue, notice, gst, error, all
	Desktop bool            `json:"desktop,omitempty"` // Windows notification when the portal is in the background
	Quiet   string          `json:"quiet,omitempty"`   // "HH:MM-HH:MM" no sound in this window
}

func defaultSettings() Settings {
	return Settings{
		Look: Appearance{AppName: "Mukundha Billing", Tagline: "Client billing · GST · E-way bill · Tally", Theme: "light", Accent: "#1f8a5b",
			Density: "comfortable", FontSize: 13, DateFmt: "dd-mm-yyyy", Landing: "dash", Sidebar: "full"},
		Print: PrintSet{Copies: []int{0}, PartNo: true, Discount: true, Bank: true, HSNSummary: true, ClientLogo: true, FontSize: 10, SignSpaceMM: 13},
		Security: Security{MinLen: 8, NeedDigit: true, ExpiryDays: 0, IdleMin: 30, SessionHours: 12, MaxSessions: 0, MaxAttempts: 5, LockMin: 5,
			Staff: Perms{Cancel: true, DeleteMasters: true, Export: true, Import: true, EditOthers: true}, BackupHours: 6, BackupKeep: 60},
	}
}

var reHex = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

func oneOf(v, def string, ok ...string) string {
	for _, o := range ok {
		if v == o {
			return v
		}
	}
	return def
}
func clampI(v, lo, hi, def int) int {
	if v == 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// normalise fills gaps and keeps every value in a safe range.
func (s *Settings) normalise() {
	d := defaultSettings()
	L := &s.Look
	L.AppName = strings.TrimSpace(L.AppName)
	if L.AppName == "" {
		L.AppName = d.Look.AppName
	}
	if len([]rune(L.AppName)) > 40 {
		L.AppName = string([]rune(L.AppName)[:40])
	}
	if len([]rune(L.Tagline)) > 80 {
		L.Tagline = string([]rune(L.Tagline)[:80])
	}
	L.Theme = oneOf(L.Theme, "light", "light", "dark", "system")
	if !reHex.MatchString(L.Accent) {
		L.Accent = d.Look.Accent
	}
	L.Density = oneOf(L.Density, "comfortable", "comfortable", "compact", "roomy")
	L.FontSize = clampI(L.FontSize, 12, 20, 13)
	L.Weight = oneOf(L.Weight, "", "normal", "bold")
	L.Contrast = oneOf(L.Contrast, "", "normal", "high")
	L.DateFmt = oneOf(L.DateFmt, "dd-mm-yyyy", "dd-mm-yyyy", "dd/mm/yyyy", "dd-mon-yyyy", "dd.mm.yyyy")
	L.Landing = oneOf(L.Landing, "dash", "dash", "mydash", "list/INV", "pick")
	L.Sidebar = oneOf(L.Sidebar, "full", "full", "icons")
	L.Layout = oneOf(L.Layout, "side", "side", "right", "float", "top")
	normLook(&L.Width, &L.Cards, &L.Tables, &L.Header, &L.Buttons, &L.SideBg, &L.MainBg)
	L.Hints = oneOf(L.Hints, "", "icon", "text")
	L.Menu = oneOf(L.Menu, "classic", "classic", "grouped")
	L.MenuLayout = L.MenuLayout.clean()
	L.Skin = oneOf(L.Skin, "classic", skinNames...)
	L.Font = oneOf(L.Font, "segoe", fontNames...)
	L.Corners = oneOf(L.Corners, "rounded", "rounded", "soft", "square")
	L.FolderRoot = strings.TrimSpace(L.FolderRoot)
	if len(L.FolderRoot) > 300 {
		L.FolderRoot = L.FolderRoot[:300]
	}
	P := &s.Print
	P.FontSize = clampI(P.FontSize, 9, 12, 10)
	if P.SignSpaceMM < 0 || P.SignSpaceMM > 40 {
		P.SignSpaceMM = 13
	}
	cp := []int{}
	for _, c := range P.Copies {
		if c >= 0 && c <= 2 {
			cp = append(cp, c)
		}
	}
	if len(cp) == 0 {
		cp = []int{0}
	}
	P.Copies = cp
	if len([]rune(P.Footer)) > 300 {
		P.Footer = string([]rune(P.Footer)[:300])
	}
	X := &s.Security
	X.MinLen = clampI(X.MinLen, 8, 32, 8)
	if X.ExpiryDays < 0 || X.ExpiryDays > 365 {
		X.ExpiryDays = 0
	}
	if X.IdleMin < 0 || X.IdleMin > 480 {
		X.IdleMin = 30
	}
	X.SessionHours = clampI(X.SessionHours, 1, 720, 12)
	if X.MaxSessions < 0 || X.MaxSessions > 20 {
		X.MaxSessions = 0
	}
	X.MaxAttempts = clampI(X.MaxAttempts, 3, 20, 5)
	X.LockMin = clampI(X.LockMin, 1, 1440, 5)
	if X.Staff.EditDays < 0 || X.Staff.EditDays > 3650 {
		X.Staff.EditDays = 0
	}
	X.BackupHours = clampI(X.BackupHours, 1, 48, 6)
	X.BackupKeep = clampI(X.BackupKeep, 5, 500, 60)
	nets := []string{}
	for _, n := range X.AllowedNets {
		if n = strings.TrimSpace(n); n != "" {
			nets = append(nets, n)
		}
	}
	X.AllowedNets = nets
}

func (p *Prefs) normalise() {
	if x := p.Sound; x != nil {
		tones := []string{"off", "chime", "ding", "bell", "pop", "marimba", "softping", "doublebeep", "bubble", "xylophone", "harp", "alert", "buzz"}
		x.Tone = oneOf(x.Tone, "chime", tones...)
		x.ErrTone = oneOf(x.ErrTone, "buzz", tones...)
		if x.Volume < 0 || x.Volume > 100 {
			x.Volume = 60
		}
		ev := map[string]bool{}
		for _, k := range []string{"task", "overdue", "notice", "gst", "error", "all"} {
			if v, ok := x.Events[k]; ok {
				ev[k] = v
			}
		}
		x.Events = ev
		if x.Quiet != "" && !regexp.MustCompile(`^\d{2}:\d{2}-\d{2}:\d{2}$`).MatchString(x.Quiet) {
			x.Quiet = ""
		}
	}
	p.Theme = oneOf(p.Theme, "", "light", "dark", "system")
	if p.Accent != "" && !reHex.MatchString(p.Accent) {
		p.Accent = ""
	}
	p.Density = oneOf(p.Density, "", "comfortable", "compact", "roomy")
	if p.FontSize != 0 {
		p.FontSize = clampI(p.FontSize, 12, 20, 13)
	}
	p.Weight = oneOf(p.Weight, "", "normal", "bold")
	p.Contrast = oneOf(p.Contrast, "", "normal", "high")
	if p.Zoom != 0 {
		p.Zoom = clampI(p.Zoom, 90, 160, 100)
	}
	p.Landing = oneOf(p.Landing, "", "dash", "mydash", "list/INV", "pick")
	p.Sidebar = oneOf(p.Sidebar, "", "full", "icons")
	p.Layout = oneOf(p.Layout, "", "side", "right", "float", "top")
	p.Menu = oneOf(p.Menu, "", "classic", "grouped")
	p.MenuLayout = p.MenuLayout.clean()
	p.Chrome = p.Chrome.clean()
	p.Design = cleanDesign(p.Design)
	p.Skin = oneOf(p.Skin, "", skinNames...)
	p.Font = oneOf(p.Font, "", fontNames...)
	p.Corners = oneOf(p.Corners, "", "rounded", "soft", "square")
	normLook(&p.Width, &p.Cards, &p.Tables, &p.Header, &p.Buttons, &p.SideBg, &p.MainBg)
	p.Hints = oneOf(p.Hints, "", "icon", "text")
}

// normLook: the 1.15.0 look options ("" = default)
func normLook(width, cards, tables, header, buttons, side, main *string) {
	*width = oneOf(*width, "", "full", "wide", "boxed")
	*cards = oneOf(*cards, "", "shadow", "outline", "flat")
	*tables = oneOf(*tables, "", "striped", "plain", "lines")
	*header = oneOf(*header, "", "light", "accent", "dark")
	*buttons = oneOf(*buttons, "", "normal", "pill")
	for _, c := range []*string{side, main} {
		if *c != "" && !reHex.MatchString(*c) {
			*c = ""
		}
	}
}

var skinNames = []string{"classic", "ocean", "royal", "sunset", "slate", "paper", "forest", "midnight", "tally"}
var fontNames = []string{"segoe", "calibri", "verdana", "tahoma", "georgia", "system", "cofo-sans", "lato", "abolition", "forum", "sofia-pro", "graphik", "bd-supper", "palatino", "barlow", "publico", "fs-me", "magnific-caos", "diastema", "caponi", "caudex", "eleven-twenty", "fs-ostro", "ratio-modern", "lil-grotesk", "poppins", "museo", "avenir", "lobster", "din-neuzeit-grotesk", "kepler", "snell-roundhand", "oswald", "raleway"} // 1.21.0: + font library (index.html FONTLIB)

// parseNets turns "192.168.0.0/24", "192.168.0.15" or "192.168.0.10-192.168.0.40" into matchers.
func parseNets(list []string) ([]func(net.IP) bool, error) {
	out := []func(net.IP) bool{}
	for _, s := range list {
		s = strings.TrimSpace(s)
		switch {
		case strings.Contains(s, "/"):
			_, n, err := net.ParseCIDR(s)
			if err != nil {
				return nil, fmt.Errorf("%q is not a valid network (example 192.168.0.0/24)", s)
			}
			out = append(out, n.Contains)
		case strings.Contains(s, "-"):
			a, b, _ := strings.Cut(s, "-")
			lo, hi := net.ParseIP(strings.TrimSpace(a)).To4(), net.ParseIP(strings.TrimSpace(b)).To4()
			if lo == nil || hi == nil {
				return nil, fmt.Errorf("%q is not a valid range (example 192.168.0.10-192.168.0.40)", s)
			}
			out = append(out, func(ip net.IP) bool {
				ip4 := ip.To4()
				if ip4 == nil {
					return false
				}
				return string(ip4) >= string(lo) && string(ip4) <= string(hi)
			})
		default:
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("%q is not a valid IP address", s)
			}
			out = append(out, ip.Equal)
		}
	}
	return out, nil
}

/* ---------------- settings holder ---------------- */

type setHolder struct {
	mu    sync.RWMutex
	s     Settings
	nets  []func(net.IP) bool
	path  string
	logos map[string]string // id -> data URL ; "_app" is the office logo
}

func (h *setHolder) get() Settings {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.s
}

func (h *setHolder) sec() Security { return h.get().Security }

func loadSettings(dir string) *setHolder {
	h := &setHolder{s: defaultSettings(), path: filepath.Join(dir, "settings.json"), logos: map[string]string{}}
	if b, err := os.ReadFile(h.path); err == nil {
		var s Settings = defaultSettings()
		if json.Unmarshal(b, &s) == nil {
			h.s = s
		}
	}
	h.s.normalise()
	h.nets, _ = parseNets(h.s.Security.AllowedNets)
	load(filepath.Join(dir, "logos.json"), &h.logos)
	return h
}

func (h *setHolder) allowed(ip net.IP) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.nets) == 0 || ip == nil || ip.IsLoopback() {
		return true
	}
	for _, f := range h.nets {
		if f(ip) {
			return true
		}
	}
	return false
}

/* ---------------- password policy ---------------- */

func (x Security) policyText() string {
	t := fmt.Sprintf("at least %d characters", x.MinLen)
	need := []string{}
	if x.NeedUpper {
		need = append(need, "a capital and a small letter")
	}
	if x.NeedDigit {
		need = append(need, "a number")
	}
	if x.NeedSymbol {
		need = append(need, "a symbol such as @ # $ !")
	}
	if len(need) > 0 {
		t += ", with " + strings.Join(need, ", ")
	}
	return t
}

func (x Security) checkPw(pw, email, name string) error {
	if len([]rune(pw)) < x.MinLen {
		return fmt.Errorf("Password must have %s.", x.policyText())
	}
	var up, lo, dg, sy bool
	for _, r := range pw {
		switch {
		case unicode.IsUpper(r):
			up = true
		case unicode.IsLower(r):
			lo = true
		case unicode.IsDigit(r):
			dg = true
		default:
			sy = true
		}
	}
	if (x.NeedUpper && !(up && lo)) || (x.NeedDigit && !dg) || (x.NeedSymbol && !sy) {
		return fmt.Errorf("Password must have %s.", x.policyText())
	}
	l := strings.ToLower(pw)
	if local, _, _ := strings.Cut(strings.ToLower(email), "@"); len(local) >= 4 && strings.Contains(l, local) {
		return fmt.Errorf("Password must not contain your email ID.")
	}
	for _, bad := range []string{"password", "12345678", "qwerty", "mukundha", "billing"} {
		if strings.Contains(l, bad) {
			return fmt.Errorf("That password is too easy to guess (it contains %q).", bad)
		}
	}
	return nil
}

/* ---------------- audit log ---------------- */

type AuditRec struct {
	T      int64  `json:"t"`
	UID    string `json:"uid,omitempty"`
	User   string `json:"user,omitempty"`
	IP     string `json:"ip,omitempty"`
	Act    string `json:"act"`
	Ref    string `json:"ref,omitempty"`
	Detail string `json:"detail,omitempty"`
}

var auditMu sync.Mutex

func (a *App) audit(r *http.Request, u *User, act, ref, detail string) {
	rec := AuditRec{T: now(), Act: act, Ref: ref, Detail: detail}
	if r != nil {
		rec.IP = clientIP(r)
	}
	if u != nil {
		rec.UID, rec.User = u.ID, u.Name
	}
	b, _ := json.Marshal(rec)
	auditMu.Lock()
	defer auditMu.Unlock()
	f, err := os.OpenFile(filepath.Join(a.st.dir, "audit.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	f.Write(append(b, '\n'))
	f.Close()
}

var auditNames = map[string]string{
	"login": "Signed in", "login.fail": "Wrong password", "login.locked": "Sign-in blocked (too many attempts)", "login.ipblock": "Blocked PC (not in allowed list)",
	"logout": "Signed out", "session.idle": "Auto sign-out (idle)", "session.revoke": "Session ended by user/admin",
	"password": "Password changed", "user.create": "User created", "user.update": "User changed", "user.reset": "Password reset by admin",
	"settings": "Settings changed", "logo": "Logo changed", "client.save": "Client saved", "voucher.create": "Document created",
	"voucher.edit": "Document edited", "voucher.cancel": "Document cancelled", "party.delete": "Party deleted", "item.delete": "Item deleted",
	"import": "List uploaded", "export": "Export downloaded", "backup": "Backup taken", "ewb.generate": "E-way bill JSON generated", "denied": "Action refused (no permission)",
}

func (a *App) readAudit(from, to, uid, act, q string, limit int) []AuditRec {
	auditMu.Lock()
	defer auditMu.Unlock()
	f, err := os.Open(filepath.Join(a.st.dir, "audit.jsonl"))
	if err != nil {
		return []AuditRec{}
	}
	defer f.Close()
	var fromT, toT int64
	if t, err := time.ParseInLocation("2006-01-02", from, time.Local); err == nil {
		fromT = t.UnixMilli()
	}
	if t, err := time.ParseInLocation("2006-01-02", to, time.Local); err == nil {
		toT = t.Add(24 * time.Hour).UnixMilli()
	}
	q = strings.ToLower(q)
	out := []AuditRec{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		var x AuditRec
		if json.Unmarshal(sc.Bytes(), &x) != nil {
			continue
		}
		if (fromT > 0 && x.T < fromT) || (toT > 0 && x.T >= toT) || (uid != "" && x.UID != uid) || (act != "" && !strings.HasPrefix(x.Act, act)) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(x.User+" "+x.IP+" "+x.Ref+" "+x.Detail+" "+auditNames[x.Act]), q) {
			continue
		}
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].T > out[j].T })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (a *App) auditList(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	list := a.readAudit(q.Get("from"), q.Get("to"), q.Get("user"), q.Get("act"), q.Get("q"), 0)
	if q.Get("format") == "xlsx" {
		sh := Sheet{Name: "Audit log", Widths: []float64{20, 18, 15, 30, 22, 50}, Header: []string{"Date & time", "User", "PC (IP)", "Action", "Reference", "Details"}}
		for _, x := range list {
			sh.Rows = append(sh.Rows, []any{time.UnixMilli(x.T).Format("02-01-2006 15:04:05"), x.User, x.IP, firstNonEmpty(auditNames[x.Act], x.Act), x.Ref, x.Detail})
		}
		var buf bytes.Buffer
		writeXLSX(&buf, xlTitled([]Sheet{sh}, "Audit log", "Prepared "+time.Now().In(istZone()).Format("02-01-2006 15:04")))
		sendFile(w, "audit-log.xlsx", buf.Bytes())
		a.audit(r, u, "export", "audit log", fmt.Sprintf("%d rows", len(list)))
		return
	}
	total := len(list)
	if len(list) > 1500 {
		list = list[:1500]
	}
	jsonOut(w, 200, map[string]any{"rows": list, "total": total, "names": auditNames})
}

/* ---------------- sessions ---------------- */

func sessID(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:6])
}

func (s Session) started() int64 {
	if s.Created > 0 {
		return s.Created
	}
	return s.Expires - sessionTTL.Milliseconds()
}

func (a *App) listSessions(w http.ResponseWriter, r *http.Request, u *User) {
	all := r.URL.Query().Get("all") == "1" && u.Role == "admin"
	cur := ""
	if c, err := r.Cookie(cookieName); err == nil {
		cur = c.Value
	}
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	type row struct {
		ID       string `json:"id"`
		UID      string `json:"uid"`
		User     string `json:"user"`
		IP       string `json:"ip"`
		Agent    string `json:"agent"`
		Started  int64  `json:"started"`
		LastSeen int64  `json:"lastSeen"`
		Current  bool   `json:"current"`
	}
	out := []row{}
	for tok, s := range a.st.Sessions {
		if !all && s.UID != u.ID {
			continue
		}
		name := ""
		if x := a.st.Users[s.UID]; x != nil {
			name = x.Name
		}
		out = append(out, row{sessID(tok), s.UID, name, s.IP, s.Agent, s.started(), s.LastSeen, tok == cur})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen > out[j].LastSeen })
	jsonOut(w, 200, out)
}

func (a *App) revokeSessions(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		ID     string `json:"id"`
		UID    string `json:"uid"`
		Others bool   `json:"others"`
	}
	readBody(r, &in)
	cur := ""
	if c, err := r.Cookie(cookieName); err == nil {
		cur = c.Value
	}
	a.st.mu.Lock()
	n := 0
	for tok, s := range a.st.Sessions {
		mine := s.UID == u.ID
		if !mine && u.Role != "admin" {
			continue
		}
		hit := (in.ID != "" && sessID(tok) == in.ID) || (in.UID != "" && s.UID == in.UID && tok != cur) || (in.Others && mine && tok != cur)
		if hit {
			delete(a.st.Sessions, tok)
			n++
		}
	}
	a.st.persist("sessions")
	a.st.mu.Unlock()
	a.audit(r, u, "session.revoke", "", fmt.Sprintf("%d session(s) signed out", n))
	jsonOut(w, 200, map[string]int{"count": n})
}

/* ---------------- settings API ---------------- */

func (a *App) publicSettings(u *User) map[string]any {
	s := a.set.get()
	x := s.Security
	comp := firstNonEmpty(x.Compliance, "remind")
	sec := map[string]any{"idleMin": x.IdleMin, "policy": x.policyText(), "minLen": x.MinLen, "compliance": comp}
	if u != nil && u.Role == "admin" {
		sec = map[string]any{"full": x, "idleMin": x.IdleMin, "policy": x.policyText(), "minLen": x.MinLen, "compliance": comp}
	}
	a.set.mu.RLock()
	_, hasLogo := a.set.logos["_app"]
	a.set.mu.RUnlock()
	return map[string]any{"look": s.Look, "print": s.Print, "security": sec, "hasLogo": hasLogo, "updated": s.Updated, "by": s.By}
}

func (a *App) getSettings(w http.ResponseWriter, r *http.Request, u *User) {
	jsonOut(w, 200, a.publicSettings(u))
}

func (a *App) saveSettings(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Look     *Appearance `json:"look"`
		Print    *PrintSet   `json:"print"`
		Security *Security   `json:"security"`
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	s := a.set.get()
	parts := []string{}
	if in.Look != nil {
		s.Look = *in.Look
		parts = append(parts, "appearance")
	}
	if in.Print != nil {
		in.Print.PrintFmt = in.Print.PrintFmt.clean()
		s.Print = *in.Print
		parts = append(parts, "printing")
	}
	var nets []func(net.IP) bool
	if in.Security != nil {
		n, err := parseNets(in.Security.AllowedNets)
		if err != nil {
			fail(w, 400, "Allowed PCs: "+err.Error())
			return
		}
		if ip := net.ParseIP(clientIP(r)); len(n) > 0 && ip != nil && !ip.IsLoopback() {
			ok := false
			for _, f := range n {
				ok = ok || f(ip)
			}
			if !ok {
				fail(w, 400, "Your own PC ("+ip.String()+") is not in the allowed list - add it, or you would lock yourself out.")
				return
			}
		}
		nets = n
		s.Security = *in.Security
		parts = append(parts, "security")
	}
	s.normalise()
	s.Updated, s.By = now(), u.Name
	a.set.mu.Lock()
	a.set.s = s
	if in.Security != nil {
		a.set.nets = nets
	}
	save(a.set.path, s)
	a.set.mu.Unlock()
	a.audit(r, u, "settings", strings.Join(parts, ", "), "")
	jsonOut(w, 200, a.publicSettings(u))
}

func (a *App) savePrefs(w http.ResponseWriter, r *http.Request, u *User) {
	var p Prefs
	if readBody(r, &p) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	p.normalise()
	a.st.mu.Lock()
	u.Prefs = p
	a.st.persist("users")
	a.st.mu.Unlock()
	jsonOut(w, 200, p)
}

/* ---------------- logos ---------------- */

var reDataURL = regexp.MustCompile(`^data:image/(png|jpeg|webp);base64,([A-Za-z0-9+/=]+)$`)

func (a *App) getLogo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id != "_app" {
		// client logos need a signed-in user
		if c, err := r.Cookie(cookieName); err != nil || !a.validSession(c.Value) {
			http.NotFound(w, r)
			return
		}
	}
	a.set.mu.RLock()
	d := a.set.logos[id]
	a.set.mu.RUnlock()
	m := reDataURL.FindStringSubmatch(d)
	if m == nil {
		if id == "_app" {
			b, _ := webFS.ReadFile("web/logo.jpg")
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "no-cache")
			w.Write(b)
			return
		}
		http.NotFound(w, r)
		return
	}
	b, _ := base64.StdEncoding.DecodeString(m[2])
	w.Header().Set("Content-Type", "image/"+m[1])
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

func (a *App) saveLogo(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.PathValue("id")
	var in struct{ Data string }
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	if id != "_app" {
		a.st.mu.RLock()
		ok := a.st.Clients[id] != nil
		a.st.mu.RUnlock()
		if !ok {
			fail(w, 404, "Client not found.")
			return
		}
	}
	if in.Data != "" {
		if !reDataURL.MatchString(in.Data) {
			fail(w, 400, "Use a PNG, JPG or WEBP picture.")
			return
		}
		if len(in.Data) > 700*1024 {
			fail(w, 400, "The picture is too big - use one under 500 KB.")
			return
		}
	}
	a.set.mu.Lock()
	if in.Data == "" {
		delete(a.set.logos, id)
	} else {
		a.set.logos[id] = in.Data
	}
	save(filepath.Join(a.st.dir, "logos.json"), a.set.logos)
	a.set.mu.Unlock()
	a.audit(r, u, "logo", id, map[bool]string{true: "removed", false: "uploaded"}[in.Data == ""])
	jsonOut(w, 200, map[string]bool{"ok": true})
}

func (a *App) validSession(tok string) bool {
	a.st.mu.RLock()
	defer a.st.mu.RUnlock()
	s, ok := a.st.Sessions[tok]
	return ok && s.Expires > now()
}

/* ---------------- permissions ---------------- */

func (a *App) can(u *User, what string) bool {
	if u.Role == "admin" {
		return true
	}
	if u.Role == "client" { // client login: billing only – no cancelling, deleting masters, uploads or GST / Tally exports
		return false
	}
	p := a.set.sec().Staff
	switch what {
	case "cancel":
		return p.Cancel
	case "delete":
		return p.DeleteMasters
	case "export":
		return p.Export
	case "import":
		return p.Import
	}
	return true
}

// notClient blocks client logins (GST / Tally exports, import from other software, ITC set-off).
func (a *App) notClient(next authed) authed {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		if u.Role == "client" {
			a.audit(r, u, "denied", "client role", r.URL.Path)
			fail(w, 403, "Not available for client logins.")
			return
		}
		next(w, r, u)
	}
}

var permMsg = map[string]string{
	"cancel": "The admin has not allowed staff to cancel documents.",
	"delete": "The admin has not allowed staff to delete parties or items.",
	"export": "The admin has not allowed staff to download exports.",
	"import": "The admin has not allowed staff to upload lists.",
}

func (a *App) perm(what string, next authed) authed {
	return func(w http.ResponseWriter, r *http.Request, u *User) {
		clientOK := u.Role == "client" && what == "export" && (r.PathValue("kind") == "ewb" || r.PathValue("kind") == "einv" || strings.HasPrefix(r.URL.Path, "/api/ewbtool/"))
		if !clientOK && !a.can(u, what) {
			if u.Role == "client" {
				a.audit(r, u, "denied", what, r.URL.Path)
				fail(w, 403, "Not available for client logins.")
				return
			}
			a.audit(r, u, "denied", what, r.URL.Path)
			fail(w, 403, permMsg[what])
			return
		}
		if (what == "export" || what == "import") && r.URL.Query().Get("preview") == "" {
			ref := r.PathValue("kind")
			if ref == "" {
				ref = strings.TrimPrefix(r.URL.Path, "/api/")
			}
			q := r.URL.Query()
			det := strings.TrimSpace(q.Get("from") + " " + q.Get("to") + " " + q.Get("type") + " " + q.Get("fp"))
			if q.Get("client") != "" {
				a.st.mu.RLock()
				if c := a.st.Clients[q.Get("client")]; c != nil {
					det = strings.TrimSpace(c.Name + " " + det)
				}
				a.st.mu.RUnlock()
			}
			a.audit(r, u, what, ref, det)
		}
		next(w, r, u)
	}
}

func (a *App) permsFor(u *User) map[string]any {
	p := a.set.sec().Staff
	if u.Role == "admin" {
		return map[string]any{"cancel": true, "delete": true, "export": true, "import": true, "editOthers": true, "editDays": 0}
	}
	if u.Role == "client" {
		return map[string]any{"cancel": false, "delete": false, "export": false, "import": false, "editOthers": true, "editDays": p.EditDays, "ewbJson": true}
	}
	return map[string]any{"cancel": p.Cancel, "delete": p.DeleteMasters, "export": p.Export, "import": p.Import, "editOthers": p.EditOthers, "editDays": p.EditDays}
}

/* ---------------- menu arrangement (grouped menu, edited in Settings › Menu) ---------------- */

type MenuGroup struct {
	ID    string   `json:"id"`
	Label string   `json:"label"`
	Icon  string   `json:"icon,omitempty"`
	Mode  string   `json:"mode"` // section (heading + links) | group (opens and closes)
	Items []string `json:"items"`
}

type MenuLayout struct {
	Groups []MenuGroup       `json:"groups"`
	Labels map[string]string `json:"labels,omitempty"` // item id -> own name
	Hidden []string          `json:"hidden,omitempty"` // items not shown
}

var reMenuID = regexp.MustCompile(`^[a-z0-9_-]{1,24}$`)

// clean keeps a menu arrangement within sane limits (nil when empty or broken).
func (m *MenuLayout) clean() *MenuLayout {
	if m == nil || len(m.Groups) == 0 {
		return nil
	}
	out := &MenuLayout{Labels: map[string]string{}}
	seenG, seenI := map[string]bool{}, map[string]bool{}
	for _, g := range m.Groups {
		if len(out.Groups) >= 30 || !reMenuID.MatchString(g.ID) || seenG[g.ID] {
			continue
		}
		seenG[g.ID] = true
		g.Label = trunc(strings.TrimSpace(g.Label), 40)
		g.Mode = oneOf(g.Mode, "group", "section", "group")
		if !reMenuID.MatchString(g.Icon) {
			g.Icon = ""
		}
		var items []string
		for _, it := range g.Items {
			if reMenuID.MatchString(it) && !seenI[it] && len(items) < 60 {
				seenI[it] = true
				items = append(items, it)
			}
		}
		g.Items = items
		out.Groups = append(out.Groups, g)
	}
	for _, it := range m.Hidden {
		if reMenuID.MatchString(it) && !seenI[it] && len(out.Hidden) < 80 {
			seenI[it] = true
			out.Hidden = append(out.Hidden, it)
		}
	}
	for k, v := range m.Labels {
		if v = trunc(strings.TrimSpace(v), 40); reMenuID.MatchString(k) && v != "" && len(out.Labels) < 80 {
			out.Labels[k] = v
		}
	}
	if len(out.Groups) == 0 {
		return nil
	}
	return out
}
