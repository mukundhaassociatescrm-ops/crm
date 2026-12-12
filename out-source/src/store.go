package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type User struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	Salt       string `json:"salt,omitempty"`
	Hash       string `json:"hash,omitempty"`
	Role       string `json:"role"` // admin | staff
	Disabled   bool   `json:"disabled"`
	MustChange bool   `json:"mustChange"`
	Created    int64  `json:"created"`
	PwChanged  int64  `json:"pwChanged"`
	LastLogin  int64  `json:"lastLogin"`
	Prefs      Prefs  `json:"prefs"`
	// Client restriction for staff: "" or "all" = every client; "selected" = only Clients.
	ClientAccess string   `json:"clientAccess,omitempty"`
	Clients      []string `json:"clients,omitempty"`
	// Client logins only (1.15.0): what GST pages they may see – both off unless the admin turns them on.
	SeeAbstract bool `json:"seeAbstract,omitempty"` // GST abstract & ITC set-off
	SeeGST      bool `json:"seeGst,omitempty"`      // GST return status of documents, GSTIN check
	// Client logins (1.19.0): may generate e-invoices / e-way bills through the API (admin must also allow clients).
	ApiEinv bool `json:"apiEinv,omitempty"`
	ApiEwb  bool `json:"apiEwb,omitempty"`
}

// clientGST / clientAbs: may this user see the GST options / the GST abstract?
func (u *User) clientGST() bool { return u.Role != "client" || u.SeeGST }
func (u *User) clientAbs() bool { return u.Role != "client" || u.SeeAbstract }

// PrintFmt: how this client's documents are printed.
type PrintFmt struct {
	Paper     string `json:"paper"`            // A4 (default) | A5 | A5L | LETTER | LEGAL
	Font      string `json:"font"`             // font family name; "" = Arial
	Style     string `json:"style"`            // classic (default) | modern | minimal
	WmMode    string `json:"wmMode"`           // none | text | logo
	WmText    string `json:"wmText"`           // watermark text
	WmOpacity int    `json:"wmOpacity"`        // 3..40 (%)
	Accent    string `json:"accent,omitempty"` // 1.27.0: #rrggbb for the ★ layouts
	UPI       string `json:"upi,omitempty"`    // 1.27.0: UPI ID printed as a payment QR (★ layouts)
	Weight    string `json:"weight,omitempty"` // 1.30.0: normal | bold – text weight on the printed / PDF documents
}

var (
	reAccent = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	reUPI    = regexp.MustCompile(`^[A-Za-z0-9._-]{2,256}@[A-Za-z][A-Za-z0-9]{1,63}$`)
)

// clean: only a real colour and a real UPI ID are kept.
func (f PrintFmt) clean() PrintFmt {
	f.Weight = oneOf(f.Weight, "", "normal", "bold")
	if !reAccent.MatchString(f.Accent) {
		f.Accent = ""
	}
	f.UPI = strings.TrimSpace(f.UPI)
	if !reUPI.MatchString(f.UPI) {
		f.UPI = ""
	}
	return f
}

// PortalLogins: e-way bill / e-invoice portal user names; passwords are stored encrypted.
type PortalLogins struct {
	EwbUser     string `json:"ewbUser"`
	EinvUser    string `json:"einvUser"`
	GstUser     string `json:"gstUser"`
	EwbPassEnc  string `json:"ewbPassEnc,omitempty"`
	EinvPassEnc string `json:"einvPassEnc,omitempty"`
	GstPassEnc  string `json:"gstPassEnc,omitempty"`
	GstPass     string `json:"gstPass,omitempty"`
	ClearGst    bool   `json:"clearGst,omitempty"`
	HasGstPass  bool   `json:"hasGstPass,omitempty"`
	// Only in requests/responses, never stored:
	EwbPass     string `json:"ewbPass,omitempty"`  // new password typed in the client form
	EinvPass    string `json:"einvPass,omitempty"` // "
	ClearEwb    bool   `json:"clearEwb,omitempty"`
	ClearEinv   bool   `json:"clearEinv,omitempty"`
	HasEwbPass  bool   `json:"hasEwbPass,omitempty"`
	HasEinvPass bool   `json:"hasEinvPass,omitempty"`
	// 1.37.0: Income Tax portal (PAN / user ID) and TRACES (user ID + TAN) for portal auto-login.
	ItUser        string `json:"itUser,omitempty"`
	ItPassEnc     string `json:"itPassEnc,omitempty"`
	TracesUser    string `json:"tracesUser,omitempty"`
	TracesTan     string `json:"tracesTan,omitempty"`
	TracesPassEnc string `json:"tracesPassEnc,omitempty"`
	ItPass        string `json:"itPass,omitempty"`     // request only
	TracesPass    string `json:"tracesPass,omitempty"` // request only
	ClearIt       bool   `json:"clearIt,omitempty"`
	ClearTraces   bool   `json:"clearTraces,omitempty"`
	HasItPass     bool   `json:"hasItPass,omitempty"`
	HasTracesPass bool   `json:"hasTracesPass,omitempty"`
	// API users (1.19.0) – created on the e-invoice / e-way bill portal under API Registration › through GSP.
	EinvApiUser    string `json:"einvApiUser,omitempty"`
	EwbApiUser     string `json:"ewbApiUser,omitempty"`
	EinvApiPassEnc string `json:"einvApiPassEnc,omitempty"`
	EwbApiPassEnc  string `json:"ewbApiPassEnc,omitempty"`
	EinvApiPass    string `json:"einvApiPass,omitempty"` // request only
	EwbApiPass     string `json:"ewbApiPass,omitempty"`  // request only
	ClearEinvApi   bool   `json:"clearEinvApi,omitempty"`
	ClearEwbApi    bool   `json:"clearEwbApi,omitempty"`
	HasEinvApiPass bool   `json:"hasEinvApiPass,omitempty"`
	HasEwbApiPass  bool   `json:"hasEwbApiPass,omitempty"`
}

// canClient reports whether the user may see and work on this client. Admins see all.
func (u *User) canClient(cid string) bool {
	if u == nil {
		return false
	}
	if u.Role == "admin" || u.ClientAccess != "selected" {
		return true
	}
	for _, c := range u.Clients {
		if c == cid {
			return true
		}
	}
	return false
}

type Session struct {
	UID      string `json:"uid"`
	Expires  int64  `json:"expires"`
	Created  int64  `json:"created"`
	LastSeen int64  `json:"lastSeen"`
	IP       string `json:"ip"`
	Agent    string `json:"agent"`
}

type Series struct {
	Prefix string `json:"prefix"` // e.g. "PAS/{FY}/" ; {FY} -> 25-26
	Start  int    `json:"start"`
	Pad    int    `json:"pad"`
}

type Place struct {
	Label string  `json:"label"`
	Addr  Address `json:"addr"`
}

type Client struct {
	ID           string  `json:"id"`
	Code         string  `json:"code"`
	Name         string  `json:"name"` // trade name printed on invoice
	LegalName    string  `json:"legalName"`
	GSTIN        string  `json:"gstin"`
	PAN          string  `json:"pan"`
	Addr         Address `json:"addr"`
	Places       []Place `json:"places"` // additional places of business / godowns (dispatch from)
	Phone        string  `json:"phone"`
	Email        string  `json:"email"`
	AATOAbove5Cr bool    `json:"aatoAbove5Cr"`
	EInvoice     bool    `json:"eInvoice"`
	Composition  bool    `json:"composition"`
	Bank         struct {
		Name   string `json:"name"`
		Acc    string `json:"acc"`
		IFSC   string `json:"ifsc"`
		Branch string `json:"branch"`
	} `json:"bank"`
	Series          map[string]*Series `json:"series"`
	Terms           string             `json:"terms"`
	Declaration     string             `json:"declaration"`
	Jurisdiction    string             `json:"jurisdiction"`
	Signatory       string             `json:"signatory"`
	LockUpto        string             `json:"lockUpto"`
	Portal          PortalLogins       `json:"portal"`
	ItemCfg         *ItemCfg           `json:"itemCfg,omitempty"` // 1.41.0: stock item configuration (POST /api/itemcfg)
	PrintFmt        PrintFmt           `json:"printFmt"`
	Folder          string             `json:"folder"`          // client's working folder (path or link) shown at the top
	GstAbstract     bool               `json:"gstAbstract"`     // admin switch: monthly GST abstract / ITC set-off for this client
	ItemsFromMaster bool               `json:"itemsFromMaster"` // invoice lines must be picked from the Item master
	Tally           struct {
		Company  string `json:"company"`
		Sales    string `json:"sales"`
		Purchase string `json:"purchase"`
		OutIGST  string `json:"outIgst"`
		OutCGST  string `json:"outCgst"`
		OutSGST  string `json:"outSgst"`
		InIGST   string `json:"inIgst"`
		InCGST   string `json:"inCgst"`
		InSGST   string `json:"inSgst"`
		Cess     string `json:"cess"`
		RoundOff string `json:"roundOff"`
		Other    string `json:"other"`
		Bank     string `json:"bank"`
		Cash     string `json:"cash"`
		TDS      string `json:"tds"`
		RateWise bool   `json:"rateWise"` // e.g. "Sales @18%"
	} `json:"tally"`
	Active   bool         `json:"active"`
	Created  int64        `json:"created"`
	HasLogo  bool         `json:"hasLogo"`
	Profile  *GstProfile  `json:"gstProfile,omitempty"` // read from the GST database through the GSP
	Biz      *BizProfile  `json:"biz,omitempty"`        // business profile (1.9.0)
	FinAdj   []*FinAdj    `json:"finAdj,omitempty"`     // entries for P&L / balance sheet (1.17.0 test)
	PrintSet *ClientPrint `json:"printSet,omitempty"`   // invoice print options of this client (1.14.0)
}

// ClientPrint: tax-invoice print options for one client (paper, font, style and watermark are in PrintFmt).
type ClientPrint struct {
	Copies      []int  `json:"copies"`
	PartNo      bool   `json:"partNo"`
	Discount    bool   `json:"discount"`
	Bank        bool   `json:"bank"`
	HSNSummary  bool   `json:"hsnSummary"`
	ClientLogo  bool   `json:"clientLogo"`
	FontSize    int    `json:"fontSize"`
	Footer      string `json:"footer"`
	PrintedBy   bool   `json:"printedBy"`
	SignSpaceMM int    `json:"signSpace"`
}

func (p *ClientPrint) clean() *ClientPrint {
	if p == nil {
		return nil
	}
	var cp []int
	for _, x := range p.Copies {
		if x >= 0 && x <= 2 {
			cp = append(cp, x)
		}
	}
	p.Copies = cp
	if p.FontSize < 8 || p.FontSize > 13 {
		p.FontSize = 10
	}
	if p.SignSpaceMM < 0 || p.SignSpaceMM > 40 {
		p.SignSpaceMM = 13
	}
	if len(p.Footer) > 300 {
		p.Footer = p.Footer[:300]
	}
	return p
}

// BizProfile: what the office keeps about the client's business (Client › Business profile).
type BizProfile struct {
	Constitution string      `json:"constitution,omitempty"` // Proprietorship, Partnership, LLP, Pvt Ltd …
	Nature       []string    `json:"nature,omitempty"`       // Manufacturer, Trader, Service provider …
	Activity     string      `json:"activity,omitempty"`     // line of business, e.g. Textiles – knitted garments
	Sector       string      `json:"sector,omitempty"`
	RegType      string      `json:"regType,omitempty"` // Regular, Composition, SEZ, Casual, ISD, TDS, TCS, Non-resident
	Filing       string      `json:"filing,omitempty"`  // Monthly | Quarterly (QRMP)
	GstRegDate   string      `json:"gstRegDate,omitempty"`
	StartDate    string      `json:"startDate,omitempty"`  // commencement of business
	Turnover     string      `json:"turnover,omitempty"`   // band
	Accounting   string      `json:"accounting,omitempty"` // Tally, Busy, Zoho, Manual …
	Staff        int         `json:"staff,omitempty"`
	TAN          string      `json:"tan,omitempty"`
	CIN          string      `json:"cin,omitempty"` // CIN / LLPIN
	Udyam        string      `json:"udyam,omitempty"`
	MSMEType     string      `json:"msmeType,omitempty"` // Micro | Small | Medium
	IEC          string      `json:"iec,omitempty"`
	FSSAI        string      `json:"fssai,omitempty"`
	PTax         string      `json:"ptax,omitempty"`    // professional tax
	Licence      string      `json:"licence,omitempty"` // trade / shop & establishment licence
	ESI          string      `json:"esi,omitempty"`
	PF           string      `json:"pf,omitempty"`
	Services     []string    `json:"services,omitempty"` // what the office does for the client
	Fee          float64     `json:"fee,omitempty"`
	FeeCycle     string      `json:"feeCycle,omitempty"` // Monthly | Quarterly | Yearly
	Handler      string      `json:"handler,omitempty"`  // user ID in charge of the client
	Since        string      `json:"since,omitempty"`    // client of the office since
	Persons      []BizPerson `json:"persons,omitempty"`
	Notes        string      `json:"notes,omitempty"`
}

type BizPerson struct {
	Name   string `json:"name"`
	Role   string `json:"role,omitempty"` // Proprietor, Partner, Director, Accountant …
	PAN    string `json:"pan,omitempty"`
	DIN    string `json:"din,omitempty"`
	Mobile string `json:"mobile,omitempty"`
	Email  string `json:"email,omitempty"`
}

func (c *Client) StateCode() string {
	if len(c.GSTIN) >= 2 {
		return c.GSTIN[:2]
	}
	return c.Addr.StateCode
}

func (c *Client) Address() Address {
	a := c.Addr
	a.Name = c.Name
	a.LegalName = c.LegalName
	a.GSTIN = c.GSTIN
	if a.StateCode == "" {
		a.StateCode = c.StateCode()
	}
	return a
}

type Party struct {
	ID          string  `json:"id"`
	ClientID    string  `json:"clientId"`
	Name        string  `json:"name"`
	LegalName   string  `json:"legalName"`
	GSTIN       string  `json:"gstin"`
	PAN         string  `json:"pan"`
	RegType     string  `json:"regType"`           // Regular, Composition, Unregistered, SEZ, Overseas, UIN
	Kind        string  `json:"kind"`              // Customer, Supplier, Both, Transporter
	TransID     string  `json:"transId,omitempty"` // transporter ID (GSTIN / TRANSIN) for e-way bills
	Addr        Address `json:"addr"`
	ShipAddrs   []Place `json:"shipAddrs"` // 1.41.0: additional places of business (godowns, branches, sites) – Addr is the principal place
	Phone       string  `json:"phone"`
	Email       string  `json:"email"`
	CreditDays  int     `json:"creditDays"`
	TallyLedger string  `json:"tallyLedger"`
	Opening     float64 `json:"opening"` // opening balance: + receivable (Dr), - payable (Cr)
	Verified    struct {
		On        string `json:"on"`
		Status    string `json:"status"` // Active / Cancelled / Suspended
		LegalName string `json:"legalName"`
		By        string `json:"by"`
	} `json:"verified"`
	Active  bool  `json:"active"`
	Created int64 `json:"created"`
}

type Item struct {
	ID        string  `json:"id"`
	ClientID  string  `json:"clientId"`
	Name      string  `json:"name"`
	Detail    string  `json:"detail"`
	HSN       string  `json:"hsn"`
	IsService bool    `json:"isService"`
	UQC       string  `json:"uqc"`
	Rate      float64 `json:"rate"`              // sales rate (last used on a sales document)
	PurRate   float64 `json:"purRate,omitempty"` // last purchase rate
	GSTRate   float64 `json:"gstRate"`
	CessRate  float64 `json:"cessRate"`
	PartNo    string  `json:"partNo"`
	OpenQty   float64 `json:"openQty"` // opening stock (quantity)
	Active    bool    `json:"active"`
	// 1.41.0: stock item configuration (fields shown as switched on in the client's ItemCfg)
	Group      string  `json:"group,omitempty"`      // stock group (e.g. Fabrics, Garments)
	Category   string  `json:"category,omitempty"`   // stock category (e.g. Cotton, Polyester)
	Taxability string  `json:"taxability,omitempty"` // Taxable (default) | Exempt | Nil | NonGST
	AltUQC     string  `json:"altUqc,omitempty"`     // alternate unit, e.g. BOX
	AltConv    float64 `json:"altConv,omitempty"`    // 1 alternate unit = AltConv base units
	MRP        float64 `json:"mrp,omitempty"`
	Barcode    string  `json:"barcode,omitempty"`
	Reorder    float64 `json:"reorder,omitempty"`  // re-order level (qty)
	MinQty     float64 `json:"minQty,omitempty"`   // minimum order quantity
	OpenRate   float64 `json:"openRate,omitempty"` // opening stock rate (value = qty × rate)
	Disc       float64 `json:"disc,omitempty"`     // default discount %
	Notes      string  `json:"notes,omitempty"`
}

// ItemCfg (1.41.0): how a client keeps its stock items – which extra fields are used, the lists of groups and
// categories, and the defaults for a new item.
type ItemCfg struct {
	Use        map[string]bool `json:"use,omitempty"` // group category tax alt mrp barcode reorder minqty openrate disc notes partno cess
	Groups     []string        `json:"groups,omitempty"`
	Categories []string        `json:"categories,omitempty"`
	DefUQC     string          `json:"defUqc,omitempty"`
	DefGST     float64         `json:"defGst,omitempty"`
	DefService bool            `json:"defService,omitempty"`
	DefTax     string          `json:"defTax,omitempty"`
	NameCase   string          `json:"nameCase,omitempty"` // "" as typed | upper | title
	DupWarn    bool            `json:"dupWarn,omitempty"`  // refuse two items with the same name
}

type HSN struct {
	Code string  `json:"code"`
	Desc string  `json:"desc"`
	Rate float64 `json:"rate"` // -1 unknown
	UQC  string  `json:"uqc"`
}

type Pin struct {
	Pin       string `json:"pin"`
	District  string `json:"district"`
	StateCode string `json:"stateCode"`
	Office    string `json:"office,omitempty"`
}

type District struct {
	Name      string `json:"name"`
	StateCode string `json:"stateCode"`
}

type Store struct {
	mu        sync.RWMutex
	dir       string
	Users     map[string]*User
	Sessions  map[string]Session
	Clients   map[string]*Client
	Parties   map[string]*Party
	Items     map[string]*Item
	Vouchers  map[string]*Voucher
	States    []*State
	HSNs      map[string]*HSN
	Pins      map[string]*Pin
	Districts []*District
	GstWork   map[string]*GstWork   // client|YYYY-MM -> monthly GST abstract inputs
	EL        map[string]*ELedger   // client|kind -> GST portal e-ledger rows (1.18.0)
	TD        taskData              // Tools › Tasks
	CD        cdData                // ClientDesk phone app
	GSP       gspConf               // GSP (GST returns API) + AI settings, taxpayer sessions
	FL        map[string]*FilingRec // client|YYYY-MM -> GSTR-1 / 3B filing through the GSP
	PD        map[string]*portalDoc // client|YYYY-MM|kind -> data read from the GST portal (reports)
	NT        noticeData            // GST notices & orders read from the portal
	GA        map[string][]*gaMeta  // client -> saved GST API downloads (gstapi.go, 1.21.0)
	GD        map[string]*GDirEntry // GSTIN -> directory record, shared by all clients (gstdir.go, 1.28.0)
}

func rid(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func now() int64 { return time.Now().UnixMilli() }

const pbkdfIter = 210000

func hashPw(pw, saltHex string) string {
	s, _ := hex.DecodeString(saltHex)
	k, _ := pbkdf2.Key(sha256.New, pw, s, pbkdfIter, 32)
	return hex.EncodeToString(k)
}
func (u *User) check(pw string) bool {
	return subtle.ConstantTimeCompare([]byte(hashPw(pw, u.Salt)), []byte(u.Hash)) == 1
}
func (u *User) setPw(pw string) { u.Salt = rid(16); u.Hash = hashPw(pw, u.Salt); u.PwChanged = now() }

func initialAdminFromEnv() (*User, error) {
	email := strings.ToLower(strings.TrimSpace(os.Getenv("MB_ADMIN_EMAIL")))
	password := os.Getenv("MB_ADMIN_PASSWORD")
	name := strings.TrimSpace(os.Getenv("MB_ADMIN_NAME"))
	if name == "" {
		name = "Admin"
	}
	if email == "" || password == "" {
		return nil, fmt.Errorf("no users are configured: set MB_ADMIN_EMAIL and MB_ADMIN_PASSWORD to create the first admin account")
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || !strings.EqualFold(addr.Address, email) {
		return nil, fmt.Errorf("MB_ADMIN_EMAIL must be a valid email address")
	}
	if len([]rune(name)) > 150 {
		return nil, fmt.Errorf("MB_ADMIN_NAME must be 150 characters or fewer")
	}
	if err := defaultSettings().Security.checkPw(password, email, name); err != nil {
		return nil, fmt.Errorf("MB_ADMIN_PASSWORD does not meet the password policy: %w", err)
	}
	admin := &User{ID: rid(8), Name: name, Email: email, Role: "admin", Created: now()}
	admin.setPw(password)
	return admin, nil
}

func (s *Store) file(name string) string { return filepath.Join(s.dir, name+".json") }

func load(path string, v any) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if err := json.Unmarshal(b, v); err != nil {
		log.Printf("read %s: %v", path, err)
	}
}

func save(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("encode %s: %v", path, err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Printf("write %s: %v", path, err)
		return
	}
	os.Rename(tmp, path)
	if gdrive != nil {
		gdrive.Kick()
	}
}

func openStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, Users: map[string]*User{}, Sessions: map[string]Session{}, Clients: map[string]*Client{},
		Parties: map[string]*Party{}, Items: map[string]*Item{}, Vouchers: map[string]*Voucher{}, HSNs: map[string]*HSN{}, Pins: map[string]*Pin{}, GstWork: map[string]*GstWork{}}
	load(s.file("users"), &s.Users)
	load(s.file("sessions"), &s.Sessions)
	load(s.file("clients"), &s.Clients)
	load(s.file("parties"), &s.Parties)
	load(s.file("items"), &s.Items)
	load(s.file("vouchers"), &s.Vouchers)
	load(s.file("states"), &s.States)
	load(s.file("hsn"), &s.HSNs)
	load(s.file("pincodes"), &s.Pins)
	load(s.file("districts"), &s.Districts)
	load(s.file("gstwork"), &s.GstWork)
	load(s.file("tasks"), &s.TD)
	s.taskLoad()
	load(s.file("clientdesk"), &s.CD)
	s.cdLoad()
	load(s.file("gsp"), &s.GSP)
	load(s.file("filing"), &s.FL)
	load(s.file("portaldata"), &s.PD)
	load(s.file("notices"), &s.NT)
	load(s.file("eledgers"), &s.EL)
	load(s.file("gstapi"), &s.GA)
	load(s.file("gstdir"), &s.GD)
	if s.GD == nil {
		s.GD = map[string]*GDirEntry{}
	}
	s.noticeLoad()
	if s.PD == nil {
		s.PD = map[string]*portalDoc{}
	}
	if s.GSP.Sessions == nil {
		s.GSP.Sessions = map[string]*gspSession{}
	}
	if s.GSP.Tracked == nil {
		s.GSP.Tracked = map[string]int64{}
	}
	if s.FL == nil {
		s.FL = map[string]*FilingRec{}
	}
	if s.GstWork == nil {
		s.GstWork = map[string]*GstWork{}
	}
	if len(s.Users) == 0 {
		admin, err := initialAdminFromEnv()
		if err != nil {
			return nil, err
		}
		s.Users[admin.ID] = admin
		s.persist("users")
	}
	if len(s.States) == 0 {
		s.States = defaultStates()
		s.persist("states")
	}
	return s, nil
}

// persist writes one collection. Caller holds the lock (read or write).
func (s *Store) persist(name string) {
	var v any
	switch name {
	case "users":
		v = s.Users
	case "sessions":
		v = s.Sessions
	case "clients":
		v = s.Clients
	case "parties":
		v = s.Parties
	case "items":
		v = s.Items
	case "vouchers":
		v = s.Vouchers
	case "states":
		v = s.States
	case "hsn":
		v = s.HSNs
	case "pincodes":
		v = s.Pins
	case "districts":
		v = s.Districts
	case "gstwork":
		v = s.GstWork
	case "tasks":
		v = s.TD
	case "clientdesk":
		v = s.CD
	case "gsp":
		v = s.GSP
	case "filing":
		v = s.FL
	case "portaldata":
		v = s.PD
	case "notices":
		v = s.NT
	case "eledgers":
		v = s.EL
	case "gstapi":
		v = s.GA
	case "gstdir":
		v = s.GD
	default:
		return
	}
	save(s.file(name), v)
}

func (s *Store) stateMap() map[string]*State {
	m := map[string]*State{}
	for _, x := range s.States {
		m[x.Code] = x
	}
	return m
}

func (s *Store) stateByName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	n = strings.ReplaceAll(n, "&", "and")
	if n == "" {
		return ""
	}
	for _, x := range s.States {
		xn := strings.ToLower(x.Name)
		if xn == n || strings.ToLower(x.Abbr) == n || x.Code == n {
			return x.Code
		}
	}
	aliases := map[string]string{"orissa": "21", "pondicherry": "34", "uttaranchal": "05", "jammu & kashmir": "01",
		"the dadra and nagar haveli and daman and diu": "26", "dadra and nagar haveli": "26", "daman and diu": "26",
		"andaman and nicobar": "35", "nct of delhi": "07", "chhatisgarh": "22", "telengana": "36"}
	if c, ok := aliases[n]; ok {
		return c
	}
	for _, x := range s.States {
		if strings.Contains(n, strings.ToLower(x.Name)) {
			return x.Code
		}
	}
	return ""
}

func (s *Store) pin(p string) *Pin { return s.Pins[p] }

func (s *Store) hsn(code string) *HSN {
	if h := s.HSNs[code]; h != nil {
		return h
	}
	return nil
}

func (s *Store) vouchersOf(clientID string) []*Voucher {
	out := []*Voucher{}
	for _, v := range s.Vouchers {
		if v.ClientID == clientID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].No < out[j].No
	})
	return out
}

// nextNumber suggests the next document number for a client, type and financial year.
// The series is either a prefix ("PAS/{FY}/" -> PAS/26-27/1) or a full pattern containing
// {NO} with the parts in any order, e.g. "AT209-{NO}-{FY}" or "{FYS}_{NO}_AT".
// Tokens: {FY}=26-27  {FYL}=2026-27  {FYS}=2627  {NO}=running number.
func (s *Store) nextNumber(c *Client, typ, date string) string {
	pat, se := seriesPattern(c, typ, date)
	re := seriesRegexp(pat)
	fy := fyOf(date)
	max := se.Start - 1
	for _, v := range s.Vouchers {
		if v.ClientID == c.ID && v.Type == typ && fyOf(v.Date) == fy {
			if m := re.FindStringSubmatch(v.No); m != nil {
				if n, err := strconv.Atoi(m[1]); err == nil && n > max {
					max = n
				}
			}
		}
	}
	return strings.Replace(pat, "{NO}", itoaPad(max+1, se.Pad), 1)
}

// seriesPattern: the client's number pattern for a document type and date, always containing {NO}.
func seriesPattern(c *Client, typ, date string) (string, *Series) {
	se := c.Series[typ]
	if se == nil {
		def := map[string]string{"INV": "INV/{FY}/", "PUR": "PUR/{FY}/", "CN": "CN/{FY}/", "DN": "DN/{FY}/", "RCPT": "RCT/{FY}/", "PYMT": "PAY/{FY}/", "PI": "PI/{FY}/", "DC": "DC/{FY}/"}
		se = &Series{Prefix: def[typ], Start: 1}
	}
	pat := fyTokens(se.Prefix, fyOf(date))
	if !strings.Contains(pat, "{NO}") {
		// prefix style: keep a separator before the number ("AT/209/{FY}" -> AT/209/26-27/1)
		if n := len(pat); n > 0 {
			if ch := pat[n-1]; (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
				pat += "/"
			}
		}
		pat += "{NO}"
	}
	return pat, se
}

func seriesRegexp(pat string) *regexp.Regexp {
	i := strings.Index(pat, "{NO}")
	return regexp.MustCompile("^" + regexp.QuoteMeta(pat[:i]) + `(\d+)` + regexp.QuoteMeta(strings.ReplaceAll(pat[i+4:], "{NO}", "")) + "$")
}

// docSeries groups document numbers for GSTR-1 Table 13: the number's pattern with the
// running number blanked out (works whether the number is at the start, middle or end).
func docSeries(c *Client, v *Voucher) string {
	pat, _ := seriesPattern(c, v.Type, v.Date)
	if seriesRegexp(pat).MatchString(v.No) {
		return strings.Replace(pat, "{NO}", "#", 1)
	}
	i := len(v.No)
	for i > 0 && v.No[i-1] >= '0' && v.No[i-1] <= '9' {
		i--
	}
	return v.No[:i]
}

// fyTokens fills the financial-year tokens: fy is "26-27".
func fyTokens(p, fy string) string {
	long, short := fy, strings.ReplaceAll(fy, "-", "")
	if len(fy) == 5 {
		long = "20" + fy
	}
	return strings.NewReplacer("{FYL}", long, "{FYS}", short, "{FY}", fy).Replace(p)
}

func itoaPad(n, pad int) string {
	s := strings.TrimLeft(strings.Repeat("0", 12)+itoa(n), "0")
	if s == "" {
		s = "0"
	}
	for len(s) < pad {
		s = "0" + s
	}
	return s
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	b := []byte{}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

// outstanding for an invoice/purchase: total - allocations - linked notes.
func (s *Store) outstanding(v *Voucher) float64 {
	if v.Consolidated { // B2C summary: cash sales, nothing to collect
		return 0
	}
	due := v.Totals.Total
	for _, o := range s.Vouchers {
		if o.ClientID != v.ClientID || o.Status == "cancelled" {
			continue
		}
		for _, a := range o.Allocs {
			if a.VoucherID == v.ID {
				due -= a.Amount
			}
		}
		if o.OrigID == v.ID {
			if o.Type == "CN" {
				due -= o.Totals.Total
			} else if o.Type == "DN" {
				due += o.Totals.Total
			}
		}
	}
	return r2(due)
}

// portalMask (1.37.0): the copy of the logins that leaves the server – "has password" flags, never the passwords.
func (p *PortalLogins) mask() {
	p.HasEwbPass, p.HasEinvPass, p.HasGstPass = p.EwbPassEnc != "", p.EinvPassEnc != "", p.GstPassEnc != ""
	p.HasEinvApiPass, p.HasEwbApiPass = p.EinvApiPassEnc != "", p.EwbApiPassEnc != ""
	p.HasItPass, p.HasTracesPass = p.ItPassEnc != "", p.TracesPassEnc != ""
	p.EwbPassEnc, p.EinvPassEnc, p.GstPassEnc, p.EinvApiPassEnc, p.EwbApiPassEnc, p.ItPassEnc, p.TracesPassEnc = "", "", "", "", "", "", ""
}
