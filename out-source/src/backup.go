package main

import (
	"archive/zip"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var backupMu sync.Mutex

// backupKeepLocal: the office NAS keeps its backup files on its own disk too (1.29.0).
var backupKeepLocal bool
var lastBackup struct {
	At   int64
	Path string
	Err  string
}

func (a *App) runBackup() (string, error) {
	backupMu.Lock()
	defer backupMu.Unlock()
	if a.backupDir == "" {
		return "", fmt.Errorf("no backup folder is set")
	}
	if err := os.MkdirAll(a.backupDir, 0o700); err != nil {
		return "", fmt.Errorf("cannot open backup folder %s: %v", a.backupDir, err)
	}
	name := filepath.Join(a.backupDir, "billing-backup-"+time.Now().Format("2006-01-02_1504")+".zip")
	tmp := name + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	zw := zip.NewWriter(f)
	a.st.mu.RLock()
	files, _ := filepath.Glob(filepath.Join(a.st.dir, "*.json"))
	more, _ := filepath.Glob(filepath.Join(a.st.dir, "*.jsonl"))
	files = append(files, more...)
	for _, p := range files {
		if strings.HasSuffix(p, "sessions.json") {
			continue
		}
		src, err := os.Open(p)
		if err != nil {
			continue
		}
		st, _ := src.Stat()
		h := &zip.FileHeader{Name: filepath.Base(p), Method: zip.Deflate}
		if st != nil {
			h.Modified = st.ModTime()
		}
		wr, _ := zw.CreateHeader(h)
		io.Copy(wr, src)
		src.Close()
	}
	a.st.mu.RUnlock()
	if err := zw.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	f.Close()
	if err := os.Rename(tmp, name); err != nil {
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(a.backupDir, "billing-backup-*.zip"))
	sort.Strings(old)
	for keep := a.set.sec().BackupKeep; len(old) > keep; {
		os.Remove(old[0])
		old = old[1:]
	}
	log.Printf("backup written to %s", name)
	if gdrive != nil {
		gdrive.push() // make sure Drive/data is current too
		if err := gdrive.uploadBackup(name, a.set.sec().BackupKeep); err != nil {
			return "", fmt.Errorf("backup made but not copied to Google Drive: %v", err)
		}
		if !backupKeepLocal {
			os.Remove(name)
		} else {
			return "Google Drive > " + gdrive.d.c.Folder + " > Backups > " + filepath.Base(name) + " (also on the NAS: " + name + ")", nil
		}
		return "Google Drive > " + gdrive.d.c.Folder + " > Backups > " + filepath.Base(name), nil
	}
	return name, nil
}

func (a *App) recordBackup() {
	p, err := a.runBackup()
	backupMu.Lock()
	lastBackup.At, lastBackup.Path, lastBackup.Err = now(), p, ""
	if err != nil {
		lastBackup.Err = err.Error()
		log.Printf("backup failed: %v", err)
	}
	backupMu.Unlock()
}

func (a *App) backupLoop() {
	time.Sleep(45 * time.Second)
	a.recordBackup()
	last := time.Now()
	for range time.Tick(time.Minute) {
		if time.Since(last) >= time.Duration(a.set.sec().BackupHours)*time.Hour {
			last = time.Now()
			a.recordBackup()
		}
	}
}

func (a *App) backupStatus(w http.ResponseWriter, r *http.Request, u *User) {
	backupMu.Lock()
	defer backupMu.Unlock()
	addrs := []string{}
	for _, ip := range lanIPs() {
		addrs = append(addrs, fmt.Sprintf("http://%s:%d", ip, a.port))
	}
	dir := a.backupDir
	if gdrive != nil {
		addrs = nil
		dir = "Google Drive > " + gdrive.d.c.Folder + " > Backups (live data synced to > data)"
		if ok, er := gdrive.status(); er != "" {
			dir += " - LAST SYNC FAILED: " + er
		} else if ok > 0 {
			dir += " - last synced " + time.UnixMilli(ok).Format("02-01-2006 15:04:05")
		}
	}
	jsonOut(w, 200, map[string]any{"dir": dir, "at": lastBackup.At, "path": lastBackup.Path, "error": lastBackup.Err, "addrs": addrs, "hours": a.set.sec().BackupHours, "keep": a.set.sec().BackupKeep, "server": serverLine()})
}

// serverLine: which server is answering (1.29.0) – shown in Users & Backup.
func serverLine() string {
	switch haRole {
	case "primary":
		return haName() + " – main server (backup server: Google Cloud, takes over if this one stops)"
	case "standby":
		return haName() + " – BACKUP server working, because the main server (office NAS) is off or cut off"
	}
	if cloudMode {
		return haName() + " – single server"
	}
	return ""
}

func (a *App) backupNow(w http.ResponseWriter, r *http.Request, u *User) {
	a.recordBackup()
	a.audit(r, u, "backup", "", "manual")
	backupMu.Lock()
	defer backupMu.Unlock()
	if lastBackup.Err != "" {
		fail(w, 500, "Backup failed: "+lastBackup.Err)
		return
	}
	jsonOut(w, 200, map[string]any{"path": lastBackup.Path, "at": lastBackup.At})
}

// lanIPs lists this PC's IPv4 addresses on real network adapters, office LAN first.
func lanIPs() []string {
	var pref, other []string
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		n := strings.ToLower(ifc.Name)
		virtual := false
		for _, v := range []string{"virtualbox", "vmware", "vethernet", "hyper-v", "wsl", "docker", "bluetooth", "loopback", "vpn", "tap", "tailscale", "zerotier"} {
			if strings.Contains(n, v) {
				virtual = true
			}
		}
		addrs, _ := ifc.Addrs()
		for _, ad := range addrs {
			ipn, ok := ad.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			if !virtual && ipn.IP.IsPrivate() {
				pref = append(pref, ipn.IP.String())
			} else {
				other = append(other, ipn.IP.String())
			}
		}
	}
	return append(pref, other...)
}
