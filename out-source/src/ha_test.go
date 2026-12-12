package main

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// a tiny fake Google Drive: files by name, modifiedTime settable
type fakeDrive struct {
	mu    sync.Mutex
	files map[string]*fdFile // id -> file
	n     int
}
type fdFile struct {
	id, name string
	data     []byte
	mod      time.Time
	trashed  bool
}

func (f *fakeDrive) byName(n string) *fdFile {
	for _, x := range f.files {
		if x.name == n && !x.trashed {
			return x
		}
	}
	return nil
}

func (f *fakeDrive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	p := r.URL.Path
	switch {
	case p == "/token":
		w.Write([]byte(`{"access_token":"t","expires_in":3600}`))
	case r.Method == "GET" && strings.HasSuffix(p, "/files"):
		m := regexp.MustCompile(`name='([^']+)'`).FindStringSubmatch(r.URL.Query().Get("q"))
		var out []map[string]string
		if m != nil {
			if x := f.byName(m[1]); x != nil {
				out = append(out, map[string]string{"id": x.id, "name": x.name, "modifiedTime": x.mod.Format(time.RFC3339Nano)})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"files": out})
	case r.Method == "POST" && strings.HasSuffix(p, "/files") && !strings.Contains(p, "upload"): // folder
		f.n++
		id := "F" + string(rune('a'+f.n))
		var meta map[string]any
		json.NewDecoder(r.Body).Decode(&meta)
		f.files[id] = &fdFile{id: id, name: meta["name"].(string), mod: time.Now()}
		w.Write([]byte(`{"id":"` + id + `"}`))
	case r.Method == "POST": // multipart create
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		pt, _ := mr.NextPart()
		var meta map[string]any
		json.NewDecoder(pt).Decode(&meta)
		pt, _ = mr.NextPart()
		b, _ := io.ReadAll(pt)
		f.n++
		id := "D" + string(rune('a'+f.n))
		f.files[id] = &fdFile{id: id, name: meta["name"].(string), data: b, mod: time.Now()}
		w.Write([]byte(`{"id":"` + id + `"}`))
	case r.Method == "PATCH":
		id := p[strings.LastIndex(p, "/")+1:]
		x := f.files[id]
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(p, "upload") {
			x.data, x.mod = b, time.Now()
		} else {
			x.trashed = true
		}
		w.Write([]byte(`{"id":"` + id + `"}`))
	case r.Method == "GET": // download
		id := p[strings.LastIndex(p, "/")+1:]
		if x := f.files[id]; x != nil {
			w.Write(x.data)
			return
		}
		w.WriteHeader(404)
	}
}

func TestStandbyTakeoverRules(t *testing.T) {
	fd := &fakeDrive{files: map[string]*fdFile{}}
	srv := httptest.NewServer(fd)
	defer srv.Close()
	driveAPI, driveUpload, oauthToken = srv.URL+"/drive/v3", srv.URL+"/upload/drive/v3", srv.URL+"/token"
	mk := func(role string) *Syncer {
		d := newDrive(DriveCreds{ClientID: "a", ClientSecret: "b", RefreshToken: "c", Folder: "MB"})
		if err := d.open(); err != nil {
			t.Fatal(err)
		}
		return &Syncer{d: d, id: rid(8), host: role, ids: map[string]string{}, sums: map[string][32]byte{}, kick: make(chan struct{}, 1)}
	}
	nas, cloud := mk("nas"), mk("cloud")
	setLock := func(l lockRec, age time.Duration) {
		b, _ := json.Marshal(l)
		fd.mu.Lock()
		x := fd.byName("server-lock.json")
		if x == nil {
			fd.n++
			x = &fdFile{id: "L", name: "server-lock.json"}
			fd.files["L"] = x
		}
		x.data, x.mod = b, time.Now().Add(-age)
		fd.mu.Unlock()
	}
	check := func(name string, want bool) {
		t.Helper()
		l, err := cloud.readLock()
		if err != nil {
			t.Fatal(err)
		}
		got, why := cloud.standbyMayTake(l)
		if got != want {
			t.Errorf("%s: take=%v want %v (%s)", name, got, want, why)
		}
	}
	setLock(lockRec{ID: nas.id, Role: "primary", Server: "Office NAS"}, 20*time.Second)
	check("NAS alive", false)
	setLock(lockRec{ID: nas.id, Role: "primary"}, 200*time.Second)
	check("NAS silent 200 s", true)
	setLock(lockRec{Role: "primary", Released: true}, 60*time.Second)
	check("NAS restarting for an update (released 1 min ago)", false)
	setLock(lockRec{Role: "primary", Released: true}, 6*time.Minute)
	check("NAS stopped 6 min ago", true)
	setLock(lockRec{Role: "standby", Released: true}, 20*time.Second)
	check("cloud just handed the data back", false)
	setLock(lockRec{Role: "standby", Released: true}, 4*time.Minute)
	check("handed back but nobody took it", true)
	// the NAS is asking for the data back: never take over, whatever the lock says
	if err := nas.askHandover(); err != nil {
		t.Fatal(err)
	}
	setLock(lockRec{Role: "primary", Released: true}, 10*time.Minute)
	check("NAS asks for the data back", false)
	nas.clearHandover()
	check("hand-over request cleared, NAS gone 10 min", true)
}
