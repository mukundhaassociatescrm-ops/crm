package main

// GST Vault backups into the firm's Google Drive (1.29.0). The Vault has no Google sign-in of its own: it
// sends its backup ZIP through the Vault link (X-Vault-Key) and Billing passes it on to
// My Drive / <Billing folder> / GST Vault Backups, in 8 MB pieces (resumable – a broken line resumes).
//
//   POST /api/vault/backup/start  {name, size, keep}   → {token, chunk}
//   PUT  /api/vault/backup/chunk?t=&off=   (bytes)    → {next, done}
//   GET  /api/vault/backup/list                       → newest first

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const vbChunk = 8 << 20 // a multiple of 256 KB, as Drive wants

var (
	vbName = regexp.MustCompile(`^gstvault-backup-\d{4}-\d{2}-\d{2}_\d{4}\.zip$`)
	vbMu   sync.Mutex
	vbUp   = map[string]*vbSession{}
)

type vbSession struct {
	Session, Name string
	Size, Next    int64
	Keep          int
	At            time.Time
}

func (a *App) vaultBackupStart(w http.ResponseWriter, r *http.Request) {
	if gdrive == nil {
		fail(w, 409, "This Billing server does not keep its data in Google Drive, so it cannot store GST Vault backups.")
		return
	}
	var in struct {
		Name string
		Size int64
		Keep int
	}
	if readBody(r, &in) != nil || !vbName.MatchString(in.Name) || in.Size <= 0 || in.Size > 50<<30 {
		fail(w, 400, "Backup name or size is not valid.")
		return
	}
	if in.Keep < 3 || in.Keep > 200 {
		in.Keep = 14
	}
	parent, err := gdrive.d.vaultFolder()
	if err != nil {
		fail(w, 502, "Google Drive: "+err.Error())
		return
	}
	sess, err := gdrive.d.startResumable(parent, in.Name, in.Size)
	if err != nil {
		fail(w, 502, "Google Drive: "+err.Error())
		return
	}
	b := make([]byte, 16)
	rand.Read(b)
	tok := hex.EncodeToString(b)
	vbMu.Lock()
	for k, v := range vbUp { // forget uploads older than a day
		if time.Since(v.At) > 24*time.Hour {
			delete(vbUp, k)
		}
	}
	vbUp[tok] = &vbSession{Session: sess, Name: in.Name, Size: in.Size, Keep: in.Keep, At: time.Now()}
	vbMu.Unlock()
	jsonOut(w, 200, map[string]any{"token": tok, "chunk": vbChunk})
}

func (a *App) vaultBackupChunk(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vbMu.Lock()
	s := vbUp[q.Get("t")]
	vbMu.Unlock()
	if s == nil || gdrive == nil {
		fail(w, 404, "This backup upload is not known (Billing restarted?) – start the backup again.")
		return
	}
	off, err := strconv.ParseInt(q.Get("off"), 10, 64)
	if err != nil || off < 0 || off > s.Size {
		fail(w, 400, "Bad offset.")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, vbChunk+1024))
	if err != nil {
		fail(w, 413, "Piece too large.")
		return
	}
	last := off+int64(len(data)) == s.Size
	if !last && (len(data) == 0 || len(data)%(256<<10) != 0) {
		fail(w, 400, "Pieces must be a multiple of 256 KB (except the last).")
		return
	}
	next, fid, err := gdrive.d.putChunk(s.Session, off, s.Size, data)
	if err != nil {
		// ask Drive what it has, so the Vault can resume from there
		if got, _, err2 := gdrive.d.putChunk(s.Session, 0, s.Size, nil); err2 == nil {
			jsonOut(w, 200, map[string]any{"next": got, "done": false, "retry": err.Error()})
			return
		}
		fail(w, 502, "Google Drive: "+err.Error())
		return
	}
	vbMu.Lock()
	s.Next, s.At = next, time.Now()
	vbMu.Unlock()
	done := fid != ""
	if done {
		vbMu.Lock()
		delete(vbUp, q.Get("t"))
		vbMu.Unlock()
		go gdrive.d.pruneVault(s.Keep)
		a.audit(r, nil, "vault.backup", s.Name, fmt.Sprintf("GST Vault backup stored in Google Drive (%.1f MB)", float64(s.Size)/(1<<20)))
	}
	jsonOut(w, 200, map[string]any{"next": next, "done": done})
}

func (a *App) vaultBackupList(w http.ResponseWriter, r *http.Request) {
	if gdrive == nil {
		fail(w, 409, "This Billing server does not keep its data in Google Drive.")
		return
	}
	id, err := gdrive.d.vaultFolder()
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	fs, err := gdrive.d.filesIn(id)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	type row struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
		At   string `json:"at"`
	}
	var out []row
	for _, f := range fs {
		if strings.HasPrefix(f.Name, "gstvault-backup-") {
			n, _ := strconv.ParseInt(f.Size, 10, 64)
			out = append(out, row{f.Name, n, f.ModifiedTime})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	jsonOut(w, 200, map[string]any{"rows": out, "folder": "Google Drive > " + gdrive.d.c.Folder + " > GST Vault Backups"})
}
