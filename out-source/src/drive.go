package main

// Google Drive storage for the online (cloud) edition.
//
// Layout in the owner's Google Drive (created by the app, scope drive.file):
//   My Drive / Mukundha Billing /
//        data/               users.json, clients.json, vouchers.json, ... (the live data)
//        Backups/            billing-backup-YYYY-MM-DD_HHMM.zip
//        server-lock.json    which server is currently writing (only one may)
//
// The server keeps working copies in a local folder. On start it downloads data/
// from Drive; every change is uploaded back within a few seconds; on shutdown
// (SIGTERM) everything pending is flushed. Only one server may write at a time.

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	driveAPI    = "https://www.googleapis.com/drive/v3"
	driveUpload = "https://www.googleapis.com/upload/drive/v3"
	oauthToken  = "https://oauth2.googleapis.com/token"
	oauthAuth   = "https://accounts.google.com/o/oauth2/v2/auth"
)

const (
	driveScope   = "https://www.googleapis.com/auth/drive.file"
	folderMime   = "application/vnd.google-apps.folder"
	lockFresh    = 75 * time.Second
	lockBeat     = 30 * time.Second
	syncInterval = 4 * time.Second
)

// DriveCreds are read from environment variables (cloud) or drive.ini next to the exe (Windows tools).
type DriveCreds struct {
	ClientID, ClientSecret, RefreshToken, Folder string
}

func (c DriveCreds) ok() bool {
	return c.ClientID != "" && c.ClientSecret != "" && c.RefreshToken != ""
}

func driveCredsFromEnv() DriveCreds {
	c := DriveCreds{
		ClientID:     os.Getenv("MB_DRIVE_CLIENT_ID"),
		ClientSecret: os.Getenv("MB_DRIVE_CLIENT_SECRET"),
		RefreshToken: os.Getenv("MB_DRIVE_REFRESH_TOKEN"),
		Folder:       os.Getenv("MB_DRIVE_FOLDER"),
	}
	if !c.ok() {
		// fall back to drive.ini next to the program (written by --drive-auth)
		ini := readIni(driveIniPath())
		c.ClientID = firstNonEmpty(c.ClientID, ini["client_id"])
		c.ClientSecret = firstNonEmpty(c.ClientSecret, ini["client_secret"])
		c.RefreshToken = firstNonEmpty(c.RefreshToken, ini["refresh_token"])
		c.Folder = firstNonEmpty(c.Folder, ini["folder"])
	}
	if c.Folder == "" {
		c.Folder = "Mukundha Billing"
	}
	return c
}

func driveIniPath() string {
	exe, _ := os.Executable()
	return filepath.Join(filepath.Dir(exe), "drive.ini")
}

func readIni(path string) map[string]string {
	m := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return m
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			m[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return m
}

// ---------------------------------------------------------------- Drive REST client

type Drive struct {
	c        DriveCreds
	hc       *http.Client
	mu       sync.Mutex
	tok      string
	exp      time.Time
	rootID   string
	dataID   string
	backupID string
	vaultID  string    // GST Vault Backups (1.29.0), made when first needed
	gnow     time.Time // Google's clock (Date header of the last reply) – lock ages use it, not this server's clock
	gnowAt   time.Time
}

// googleNow: Google's time now, so that two servers with slightly different clocks agree on lock ages.
func (d *Drive) googleNow() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gnow.IsZero() {
		return time.Now()
	}
	return d.gnow.Add(time.Since(d.gnowAt))
}

type dFile struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	ModifiedTime string `json:"modifiedTime"`
	Size         string `json:"size"`
}

func newDrive(c DriveCreds) *Drive {
	return &Drive{c: c, hc: &http.Client{Timeout: 120 * time.Second}}
}

func (d *Drive) token() (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tok != "" && time.Now().Before(d.exp) {
		return d.tok, nil
	}
	form := url.Values{"client_id": {d.c.ClientID}, "client_secret": {d.c.ClientSecret},
		"refresh_token": {d.c.RefreshToken}, "grant_type": {"refresh_token"}}
	r, err := d.hc.PostForm(oauthToken, form)
	if err != nil {
		return "", fmt.Errorf("Google sign-in: %v", err)
	}
	defer r.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Desc        string `json:"error_description"`
	}
	json.NewDecoder(r.Body).Decode(&out)
	if out.AccessToken == "" {
		msg := out.Error + " " + out.Desc
		if out.Error == "invalid_grant" {
			msg += " (the Google Drive permission has expired or was removed - run --drive-auth again and update MB_DRIVE_REFRESH_TOKEN)"
		}
		return "", fmt.Errorf("Google sign-in failed: %s", strings.TrimSpace(msg))
	}
	d.tok = out.AccessToken
	d.exp = time.Now().Add(time.Duration(out.ExpiresIn-120) * time.Second)
	return d.tok, nil
}

// do sends a request with the access token, retrying temporary failures.
func (d *Drive) do(method, u string, body []byte, ctype string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<attempt) * time.Second)
		}
		tok, err := d.token()
		if err != nil {
			return nil, err
		}
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, _ := http.NewRequest(method, u, rd)
		req.Header.Set("Authorization", "Bearer "+tok)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		r, err := d.hc.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if dt, err := http.ParseTime(r.Header.Get("Date")); err == nil {
			d.mu.Lock()
			d.gnow, d.gnowAt = dt, time.Now()
			d.mu.Unlock()
		}
		switch {
		case r.StatusCode < 300:
			return b, nil
		case r.StatusCode == 401:
			d.mu.Lock()
			d.tok = ""
			d.mu.Unlock()
			lastErr = fmt.Errorf("Drive: 401 %s", short(b))
		case r.StatusCode == 429 || r.StatusCode >= 500 || (r.StatusCode == 403 && bytes.Contains(b, []byte("ateLimit"))):
			lastErr = fmt.Errorf("Drive: %d %s", r.StatusCode, short(b))
		default:
			return nil, fmt.Errorf("Drive: %d %s", r.StatusCode, short(b))
		}
	}
	return nil, lastErr
}

func short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func qEsc(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `'`, `\'`) }

func (d *Drive) list(q string) ([]dFile, error) {
	var all []dFile
	page := ""
	for {
		v := url.Values{"q": {q}, "fields": {"nextPageToken,files(id,name,modifiedTime,size)"}, "pageSize": {"1000"}, "spaces": {"drive"}}
		if page != "" {
			v.Set("pageToken", page)
		}
		b, err := d.do("GET", driveAPI+"/files?"+v.Encode(), nil, "")
		if err != nil {
			return nil, err
		}
		var out struct {
			Files []dFile `json:"files"`
			Next  string  `json:"nextPageToken"`
		}
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Files...)
		if out.Next == "" {
			return all, nil
		}
		page = out.Next
	}
}

func (d *Drive) folder(name, parent string) (string, error) {
	q := fmt.Sprintf("name='%s' and mimeType='%s' and trashed=false", qEsc(name), folderMime)
	if parent != "" {
		q += fmt.Sprintf(" and '%s' in parents", parent)
	}
	fs, err := d.list(q)
	if err != nil {
		return "", err
	}
	if len(fs) > 0 {
		return fs[0].ID, nil
	}
	meta := map[string]any{"name": name, "mimeType": folderMime}
	if parent != "" {
		meta["parents"] = []string{parent}
	}
	mb, _ := json.Marshal(meta)
	b, err := d.do("POST", driveAPI+"/files?fields=id", mb, "application/json")
	if err != nil {
		return "", err
	}
	var f dFile
	json.Unmarshal(b, &f)
	if f.ID == "" {
		return "", errors.New("Drive: folder was not created")
	}
	return f.ID, nil
}

// open finds (or creates) the app folders.
func (d *Drive) open() error {
	var err error
	if d.rootID, err = d.folder(d.c.Folder, ""); err != nil {
		return err
	}
	if d.dataID, err = d.folder("data", d.rootID); err != nil {
		return err
	}
	d.backupID, err = d.folder("Backups", d.rootID)
	return err
}

func (d *Drive) filesIn(parent string) ([]dFile, error) {
	return d.list(fmt.Sprintf("'%s' in parents and trashed=false and mimeType!='%s'", parent, folderMime))
}

func (d *Drive) download(id string) ([]byte, error) {
	return d.do("GET", driveAPI+"/files/"+id+"?alt=media", nil, "")
}

// put creates a file (id == "") or replaces its content. Returns the file id.
func (d *Drive) put(parent, id, name string, data []byte) (string, error) {
	if id != "" {
		_, err := d.do("PATCH", driveUpload+"/files/"+id+"?uploadType=media&fields=id", data, "application/octet-stream")
		return id, err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mh := textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}}
	pw, _ := mw.CreatePart(mh)
	json.NewEncoder(pw).Encode(map[string]any{"name": name, "parents": []string{parent}})
	pw, _ = mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	pw.Write(data)
	mw.Close()
	b, err := d.do("POST", driveUpload+"/files?uploadType=multipart&fields=id", buf.Bytes(), "multipart/related; boundary="+mw.Boundary())
	if err != nil {
		return "", err
	}
	var f dFile
	json.Unmarshal(b, &f)
	return f.ID, nil
}

func (d *Drive) trash(id string) error {
	_, err := d.do("PATCH", driveAPI+"/files/"+id, []byte(`{"trashed":true}`), "application/json")
	return err
}

// ---------------------------------------------------------------- data folder sync

type Syncer struct {
	d      *Drive
	dir    string
	id     string // this server's lock id
	host   string
	mu     sync.Mutex // one scan/upload at a time
	ids    map[string]string
	sums   map[string][32]byte
	kick   chan struct{}
	lockID string // Drive file id of server-lock.json
	lastOK int64
	lastEr string
}

var gdrive *Syncer // nil unless the Google Drive edition is running

func syncable(name string) bool {
	return (strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".jsonl")) && !strings.HasSuffix(name, ".tmp")
}

func newSyncer(c DriveCreds, dir string) (*Syncer, error) {
	d := newDrive(c)
	if err := d.open(); err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	return &Syncer{d: d, dir: dir, id: rid(8), host: host, ids: map[string]string{}, sums: map[string][32]byte{}, kick: make(chan struct{}, 1)}, nil
}

type lockRec struct {
	ID       string `json:"id"`
	Host     string `json:"host"`
	At       int64  `json:"at"`
	Ver      string `json:"version"`
	Role     string `json:"role,omitempty"`     // primary (NAS) / standby (Cloud Run) / "" single server (1.29.0)
	Server   string `json:"server,omitempty"`   // name shown to people: NAS, Google Cloud
	Released bool   `json:"released,omitempty"` // the server stopped cleanly – anyone may take over at once
	Mod      int64  `json:"-"`                  // Drive's modified time of the lock file (ms, Google's clock)
}

// live: the lock is held by another server that wrote it less than `fresh` ago (Google's clock).
func (s *Syncer) live(l lockRec, fresh time.Duration) bool {
	if l.ID == "" || l.ID == s.id || l.Released {
		return false
	}
	t := l.Mod
	if t == 0 {
		t = l.At
	}
	return s.d.googleNow().Sub(time.UnixMilli(t)) < fresh
}

func (s *Syncer) readLock() (lockRec, error) {
	var l lockRec
	fs, err := s.d.list(fmt.Sprintf("name='server-lock.json' and '%s' in parents and trashed=false", s.d.rootID))
	if err != nil || len(fs) == 0 {
		return l, err
	}
	s.lockID = fs[0].ID
	b, err := s.d.download(s.lockID)
	if err != nil {
		return l, err
	}
	json.Unmarshal(b, &l)
	if t, err := time.Parse(time.RFC3339Nano, fs[0].ModifiedTime); err == nil {
		l.Mod = t.UnixMilli()
	}
	return l, nil
}

func (s *Syncer) writeLock() error {
	b, _ := json.Marshal(lockRec{ID: s.id, Host: s.host, At: now(), Ver: version, Role: haRole, Server: haName()})
	id, err := s.d.put(s.d.rootID, s.lockID, "server-lock.json", b)
	if err == nil {
		s.lockID = id
		haBeat.Store(now())
	}
	return err
}

// release: this server stops writing – the other server may take over at once (clean stop, hand-over).
func (s *Syncer) release() error {
	l, err := s.readLock()
	if err != nil {
		return err
	}
	if l.ID != s.id { // not ours (any more)
		return nil
	}
	b, _ := json.Marshal(lockRec{Host: s.host, At: now(), Ver: version, Role: haRole, Server: haName(), Released: true})
	_, err = s.d.put(s.d.rootID, s.lockID, "server-lock.json", b)
	return err
}

// acquire makes this server the only writer. takeover=true replaces a live lock
// (used on Cloud Run, where a new revision replaces the old one).
func (s *Syncer) acquire(takeover bool) error {
	l, err := s.readLock()
	if err != nil {
		return err
	}
	if l.ID != "" && l.ID != s.id && time.Since(time.UnixMilli(l.At)) < lockFresh && !takeover {
		return fmt.Errorf("another Mukundha Billing server (%s, version %s) is using this Google Drive folder right now. Only one server may run at a time", l.Host, l.Ver)
	}
	return s.writeLock()
}

// heartbeat keeps the lock fresh; if another server took over, this one stops.
// A standby (Cloud Run) that is running also gives the data back when the main server (NAS) asks (1.29.0).
func (s *Syncer) heartbeat() {
	n := 0
	for range time.Tick(10 * time.Second) {
		n++
		l, err := s.readLock()
		if err != nil {
			log.Printf("drive lock: %v", err)
			continue
		}
		if l.ID != s.id {
			who := firstNonEmpty(l.Server, l.Host)
			if l.Released || l.ID == "" {
				who = "nobody (lock released)"
			}
			log.Printf("drive lock: %s holds the data now – this server stops without writing", who)
			os.Exit(0)
		}
		if haRole == "standby" {
			if h, ok := s.handoverAsked(); ok {
				log.Printf("hand-over: the main server (%s) asks for the data – saving and stepping back", firstNonEmpty(h.Server, h.Host))
				haState.Store("stopping")
				time.Sleep(1500 * time.Millisecond) // let requests that are running finish their save
				if err := s.push(); err != nil {
					log.Printf("hand-over: last save failed (%v) – keeping the data, the main server takes it in 2 minutes", err)
					haState.Store("active")
					continue
				}
				if err := s.release(); err != nil {
					log.Printf("hand-over: release: %v", err)
				}
				log.Printf("hand-over: done – the main server has the data now")
				os.Exit(0)
			}
		}
		if n%3 == 0 {
			if err := s.writeLock(); err != nil {
				log.Printf("drive lock: %v", err)
			}
		}
	}
}

// ---- hand-over request: the main server writes handover.json; the standby that runs answers by releasing.

func (s *Syncer) handoverFile() (dFile, bool) {
	fs, err := s.d.list(fmt.Sprintf("name='handover.json' and '%s' in parents and trashed=false", s.d.rootID))
	if err != nil || len(fs) == 0 {
		return dFile{}, false
	}
	return fs[0], true
}

func (s *Syncer) handoverAsked() (lockRec, bool) {
	f, ok := s.handoverFile()
	if !ok {
		return lockRec{}, false
	}
	b, err := s.d.download(f.ID)
	if err != nil {
		return lockRec{}, false
	}
	var h lockRec
	json.Unmarshal(b, &h)
	t, _ := time.Parse(time.RFC3339Nano, f.ModifiedTime)
	if h.ID == "" || h.ID == s.id || s.d.googleNow().Sub(t) > 10*time.Minute {
		return lockRec{}, false
	}
	return h, true
}

func (s *Syncer) askHandover() error {
	b, _ := json.Marshal(lockRec{ID: s.id, Host: s.host, At: now(), Ver: version, Role: haRole, Server: haName()})
	id := ""
	if f, ok := s.handoverFile(); ok {
		id = f.ID
	}
	_, err := s.d.put(s.d.rootID, id, "handover.json", b)
	return err
}

func (s *Syncer) clearHandover() {
	if f, ok := s.handoverFile(); ok {
		s.d.trash(f.ID)
	}
}

// pull downloads data/ into the local folder (start-up). Returns how many files.
func (s *Syncer) pull() (int, error) {
	fs, err := s.d.filesIn(s.d.dataID)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return 0, err
	}
	// if a file name appears twice, use the most recently changed copy
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].ModifiedTime > fs[j].ModifiedTime })
	n := 0
	for _, f := range fs {
		if !syncable(f.Name) || f.Name != filepath.Base(f.Name) {
			continue
		}
		if _, dup := s.ids[f.Name]; dup {
			log.Printf("drive: duplicate %s in data folder ignored (id %s)", f.Name, f.ID)
			continue
		}
		b, err := s.d.download(f.ID)
		if err != nil {
			return n, fmt.Errorf("download %s: %v", f.Name, err)
		}
		if err := os.WriteFile(filepath.Join(s.dir, f.Name), b, 0o600); err != nil {
			return n, err
		}
		s.ids[f.Name] = f.ID
		s.sums[f.Name] = sha256.Sum256(b)
		n++
	}
	return n, nil
}

// Kick asks for an upload soon (called after every save).
func (s *Syncer) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// push uploads every local file whose content changed since the last upload.
func (s *Syncer) push() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var firstErr error
	checked := false
	for _, e := range ents {
		if e.IsDir() || !syncable(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		if old, ok := s.sums[e.Name()]; ok && old == sum {
			continue
		}
		if !checked {
			// something changed: make sure no newer server has taken over before writing
			if l, err := s.readLock(); err == nil && l.ID != "" && l.ID != s.id {
				log.Printf("drive lock: server %s has taken over - this server stops without writing", l.Host)
				os.Exit(0)
			}
			checked = true
		}
		id, err := s.d.put(s.d.dataID, s.ids[e.Name()], e.Name(), b)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %v", e.Name(), err)
			}
			continue
		}
		s.ids[e.Name()] = id
		s.sums[e.Name()] = sum
	}
	if firstErr != nil {
		s.lastEr = firstErr.Error()
		log.Printf("drive upload: %v", firstErr)
	} else {
		s.lastOK, s.lastEr = now(), ""
	}
	return firstErr
}

func (s *Syncer) loop() {
	t := time.NewTicker(syncInterval)
	for {
		select {
		case <-s.kick:
			time.Sleep(800 * time.Millisecond) // let a burst of saves finish
		case <-t.C:
		}
		s.push()
	}
}

func (s *Syncer) status() (int64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastOK, s.lastEr
}

// uploadBackup copies a backup zip to Drive/Backups and keeps the newest `keep`.
func (s *Syncer) uploadBackup(path string, keep int) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if _, err := s.d.put(s.d.backupID, "", filepath.Base(path), b); err != nil {
		return err
	}
	fs, err := s.d.filesIn(s.d.backupID)
	if err != nil {
		return nil
	}
	var bk []dFile
	for _, f := range fs {
		if strings.HasPrefix(f.Name, "billing-backup-") && strings.HasSuffix(f.Name, ".zip") {
			bk = append(bk, f)
		}
	}
	sort.Slice(bk, func(i, j int) bool { return bk[i].Name < bk[j].Name })
	for keep > 0 && len(bk) > keep {
		s.d.trash(bk[0].ID)
		bk = bk[1:]
	}
	return nil
}

// ---------------------------------------------------------------- Windows / admin tools

// pushFolder uploads an existing data folder (e.g. MukundhaBilling-TestData\data) to Drive.
func pushFolder(c DriveCreds, dir string, force bool) error {
	d := newDrive(c)
	if err := d.open(); err != nil {
		return err
	}
	fs, err := d.filesIn(d.dataID)
	if err != nil {
		return err
	}
	ids := map[string]string{}
	for _, f := range fs {
		ids[f.Name] = f.ID
	}
	if ids["users.json"] != "" && !force {
		return fmt.Errorf("Google Drive already has billing data in %q/data. Nothing was changed. Add --force to overwrite it", c.Folder)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	n := 0
	for _, e := range ents {
		if e.IsDir() || !syncable(e.Name()) || e.Name() == "sessions.json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		if _, err := d.put(d.dataID, ids[e.Name()], e.Name(), b); err != nil {
			return fmt.Errorf("%s: %v", e.Name(), err)
		}
		fmt.Println("  uploaded", e.Name())
		n++
	}
	if n == 0 {
		return fmt.Errorf("no data files (users.json, vouchers.json, ...) found in %s", dir)
	}
	fmt.Printf("Done: %d files uploaded to Google Drive > %s > data\n", n, c.Folder)
	return nil
}

func init() {
	// test hook: point at a local fake of the Google APIs
	if v := os.Getenv("MB_GOOGLE_TEST_BASE"); v != "" {
		driveAPI, driveUpload, oauthToken = v+"/drive/v3", v+"/upload/drive/v3", v+"/token"
	}
}

// ---------------------------------------------------------------- large files (GST Vault backups, 1.29.0)

// vaultFolder: My Drive / <folder> / GST Vault Backups
func (d *Drive) vaultFolder() (string, error) {
	d.mu.Lock()
	id := d.vaultID
	d.mu.Unlock()
	if id != "" {
		return id, nil
	}
	id, err := d.folder("GST Vault Backups", d.rootID)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	d.vaultID = id
	d.mu.Unlock()
	return id, nil
}

// raw sends one request and returns status, headers and body (no retries – the caller decides).
func (d *Drive) raw(method, u string, body []byte, hdr map[string]string) (int, http.Header, []byte, error) {
	tok, err := d.token()
	if err != nil {
		return 0, nil, nil, err
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, u, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	r, err := d.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if r.StatusCode == 401 {
		d.mu.Lock()
		d.tok = ""
		d.mu.Unlock()
	}
	return r.StatusCode, r.Header, b, nil
}

// startResumable opens a resumable upload of `size` bytes into parent; returns the session address.
func (d *Drive) startResumable(parent, name string, size int64) (string, error) {
	meta, _ := json.Marshal(map[string]any{"name": name, "parents": []string{parent}})
	var last error
	for try := 0; try < 4; try++ {
		if try > 0 {
			time.Sleep(time.Duration(1<<try) * time.Second)
		}
		code, h, b, err := d.raw("POST", driveUpload+"/files?uploadType=resumable&fields=id", meta, map[string]string{
			"Content-Type": "application/json; charset=UTF-8", "X-Upload-Content-Type": "application/zip",
			"X-Upload-Content-Length": fmt.Sprint(size)})
		if err != nil {
			last = err
			continue
		}
		if code == 200 && h.Get("Location") != "" {
			return h.Get("Location"), nil
		}
		last = fmt.Errorf("Drive: %d %s", code, short(b))
		if code < 500 && code != 429 && code != 401 {
			break
		}
	}
	return "", last
}

// putChunk sends bytes [off, off+len(data)) of a resumable upload. It answers the offset Drive has
// received so far (the caller resends from there) and the file id once the upload is complete.
func (d *Drive) putChunk(session string, off, total int64, data []byte) (int64, string, error) {
	end := off + int64(len(data)) - 1
	cr := fmt.Sprintf("bytes %d-%d/%d", off, end, total)
	if len(data) == 0 {
		cr = fmt.Sprintf("bytes */%d", total)
	}
	code, h, b, err := d.raw("PUT", session, data, map[string]string{"Content-Range": cr, "Content-Type": "application/zip"})
	if err != nil {
		return off, "", err
	}
	switch {
	case code == 200 || code == 201:
		var f dFile
		json.Unmarshal(b, &f)
		return total, firstNonEmpty(f.ID, "done"), nil
	case code == 308: // more expected; Range says what arrived
		got := int64(0)
		if rg := h.Get("Range"); rg != "" {
			var a, z int64
			if _, err := fmt.Sscanf(rg, "bytes=%d-%d", &a, &z); err == nil {
				got = z + 1
			}
		}
		return got, "", nil
	case code == 404 || code == 410:
		return off, "", errors.New("the upload session has expired – start the backup again")
	default:
		return off, "", fmt.Errorf("Drive: %d %s", code, short(b))
	}
}

// pruneVault keeps the newest `keep` GST Vault backups (by name: gstvault-backup-YYYY-MM-DD_HHMM.zip).
func (d *Drive) pruneVault(keep int) {
	id, err := d.vaultFolder()
	if err != nil || keep <= 0 {
		return
	}
	fs, err := d.filesIn(id)
	if err != nil {
		return
	}
	var bk []dFile
	for _, f := range fs {
		if strings.HasPrefix(f.Name, "gstvault-backup-") && strings.HasSuffix(f.Name, ".zip") {
			bk = append(bk, f)
		}
	}
	sort.Slice(bk, func(i, j int) bool { return bk[i].Name < bk[j].Name })
	for len(bk) > keep {
		d.trash(bk[0].ID)
		bk = bk[1:]
	}
}
