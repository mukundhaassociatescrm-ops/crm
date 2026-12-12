package main

// Two servers, one Google Drive (1.29.0)
//
//   MB_ROLE=primary   the office NAS – the main server. Keeps its working copy and backups on the NAS disk.
//   MB_ROLE=standby   Google Cloud Run – the backup server. Stays idle while the main server is alive.
//   (not set)         one server only (as before 1.29.0)
//
// Only one server may write the data in Google Drive at a time (server-lock.json, refreshed every 30 s).
//
//   * The standby takes the data only when the lock is free (main server stopped cleanly) or the main
//     server has not refreshed it for 2½ minutes (NAS off, power cut, internet down).
//   * The main server stops accepting changes when it could not refresh the lock for 90 seconds, so the
//     standby can never get a different copy of the data while the NAS is cut off.
//   * When the main server comes back while the standby is working, it asks for the data (handover.json);
//     the standby saves everything to Drive, releases the lock and stops; the main server loads and continues.
//   * While a server is not the active one it shows a "please wait" page and answers 503 with
//     X-MB-State: standby / waiting, so the Cloudflare Worker sends people to the other server.

import (
	"crypto/subtle"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

var (
	haRole    string       // primary / standby / ""
	haState   atomic.Value // starting / waiting / standby / active / stopping
	haBeat    atomic.Int64 // last time this server refreshed the lock (ms)
	haEdgeKey string       // shared with the Cloudflare Worker: it may then tell the real client address
	haSeen    atomic.Value // lockRec last read by a waiting server (for the status page)
)

var (
	standbyGrace = envDur("MB_HA_STANDBY_GRACE", 150*time.Second) // the standby takes over when the main server is silent this long
	primaryRO    = envDur("MB_HA_PAUSE_AFTER", 90*time.Second)    // the main server pauses changes when it could not refresh the lock this long
	handoverWait = envDur("MB_HA_HANDOVER_WAIT", 2*time.Minute)   // the main server waits this long for the standby to give the data back
	releaseGrace = envDur("MB_HA_RELEASE_GRACE", 5*time.Minute)   // 1.40.2: a main server that stopped cleanly (update / restart) gets this long to come back
)

func envDur(k string, d time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return d
}

func haInit() {
	haRole = strings.ToLower(strings.TrimSpace(os.Getenv("MB_ROLE")))
	if haRole != "primary" && haRole != "standby" {
		haRole = ""
	}
	haEdgeKey = strings.TrimSpace(os.Getenv("MB_EDGE_KEY"))
	haState.Store("starting")
	haSeen.Store(lockRec{})
}

func haName() string {
	if n := strings.TrimSpace(os.Getenv("MB_SERVER_NAME")); n != "" {
		return n
	}
	switch haRole {
	case "primary":
		return "Office NAS"
	case "standby":
		return "Google Cloud"
	}
	return "Google Cloud"
}

func haStateNow() string {
	s, _ := haState.Load().(string)
	return s
}

// secureReq: send cookies only over HTTPS. Cloud Run is always reached over HTTPS; the NAS is reached over
// HTTPS through Cloudflare and over plain http inside the office (http://192.168.1.20:8770).
func secureReq(r *http.Request) bool {
	if !cloudMode {
		return false
	}
	if haRole != "primary" {
		return true
	}
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// edgeIP: the real client address told by the Cloudflare Worker (only when it proves it knows the edge key).
func edgeIP(r *http.Request) string {
	if haEdgeKey == "" {
		return ""
	}
	k := r.Header.Get("X-MB-Edge")
	if k == "" || subtle.ConstantTimeCompare([]byte(k), []byte(haEdgeKey)) != 1 {
		return ""
	}
	if ip := strings.TrimSpace(r.Header.Get("X-MB-Real-IP")); net.ParseIP(ip) != nil {
		return ip
	}
	return ""
}

// haWrap is the outermost handler of the online edition: /healthz, the state headers, and the write guard.
func haWrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := haStateNow()
		w.Header().Set("X-MB-State", st)
		w.Header().Set("X-MB-Server", haName())
		if r.URL.Path == "/healthz" {
			code := 200
			if st != "active" {
				code = 503
			}
			out := map[string]any{"state": st, "role": firstNonEmpty(haRole, "single"), "server": haName(), "version": version}
			if b := haBeat.Load(); b > 0 {
				out["lockAgeSec"] = (now() - b) / 1000
			}
			jsonOut(w, code, out)
			return
		}
		if st == "active" && writeReq(r) {
			if why := haWriteBlocked(); why != "" {
				if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/cd/api/") {
					w.Header().Set("Retry-After", "30")
					fail(w, 503, why)
					return
				}
			}
		}
		if st == "stopping" && writeReq(r) {
			w.Header().Set("Retry-After", "20")
			fail(w, 503, "The server is handing over to the main server – try again in a minute.")
			return
		}
		h.ServeHTTP(w, r)
	})
}

func writeReq(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return r.URL.Path != "/api/logout"
}

// haWriteBlocked: the main server pauses changes when it cannot keep its claim on the data in Google Drive.
func haWriteBlocked() string {
	if haRole != "primary" {
		return ""
	}
	if b := haBeat.Load(); b > 0 && time.Since(time.UnixMilli(b)) > primaryRO {
		return "The office server cannot reach Google Drive right now (internet down?). Changes are paused so that the backup server never gets a different copy. You can still view and print. Changes work again as soon as the internet is back."
	}
	return ""
}

// swHandler lets the online edition answer at once ("please wait") and switch to the real app when ready.
type swHandler struct{ h atomic.Value }

func (x *swHandler) set(h http.Handler) { x.h.Store(&h) }
func (x *swHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*x.h.Load().(*http.Handler)).ServeHTTP(w, r)
}

// passivePage: what people see while this server is not the active one.
func passivePage(w http.ResponseWriter, r *http.Request) {
	st := haStateNow()
	l, _ := haSeen.Load().(lockRec)
	other := firstNonEmpty(l.Server, l.Host, "the other server")
	var title, msg string
	switch st {
	case "waiting":
		title = "Taking the data back to the " + haName()
		msg = "The backup server (" + other + ") was working while this server was off. It is saving its last changes to Google Drive; this server then loads them. This takes about a minute."
	case "standby":
		title = haName() + " – backup server on standby"
		msg = "The main server (" + other + ") is running, so this backup server stays idle. Open billing.bill2file.in as usual. If the main server stops, this server takes over by itself within about 3 minutes."
		if l.Mod > 0 {
			msg += fmt.Sprintf(" The main server was last seen %s ago.", time.Since(time.UnixMilli(l.Mod)).Round(time.Second))
		}
	case "stopping":
		title = "Handing over"
		msg = "This server is handing the data to the main server. Refresh in a minute."
	default:
		title = "Starting"
		msg = "Loading the billing data from Google Drive…"
	}
	w.Header().Set("Retry-After", "15")
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/cd/api/") {
		fail(w, 503, title+": "+msg)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(503)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta http-equiv="refresh" content="15"><title>Mukundha Billing</title>
<body style="font:15px Segoe UI,system-ui,sans-serif;display:grid;place-items:center;min-height:90vh;margin:0 16px;background:#f2f4f8;color:#1d2433">
<div style="background:#fff;padding:26px 28px;border-radius:12px;max-width:480px;box-shadow:0 6px 24px #0002">
<h2 style="margin:0 0 10px;font-size:19px">%s</h2><p style="line-height:1.55;margin:0 0 12px">%s</p>
<p style="color:#667;font-size:13px;margin:0">This page refreshes itself every 15 seconds. · Mukundha Billing %s · %s</p></div>`,
		html.EscapeString(title), html.EscapeString(msg), version, html.EscapeString(haName()))
}

// takePrimary: the main server claims the data. If the standby is working, ask it to hand over and wait.
func (s *Syncer) takePrimary() error {
	asked := time.Time{}
	for {
		l, err := s.readLock()
		if err != nil {
			haState.Store("waiting")
			fmt.Fprintf(os.Stderr, "drive lock: %v – trying again in 15 s\n", err)
			time.Sleep(15 * time.Second)
			continue
		}
		haSeen.Store(l)
		if !s.live(l, lockFresh) {
			return s.writeLock()
		}
		haState.Store("waiting")
		if l.Role == "primary" { // an earlier run of the main server that did not stop cleanly – wait until its lock is old
			fmt.Fprintf(os.Stderr, "drive lock: an earlier main server (%s) still holds the lock – waiting until it expires\n", l.Host)
			time.Sleep(10 * time.Second)
			continue
		}
		if asked.IsZero() {
			if err := s.askHandover(); err != nil {
				fmt.Fprintf(os.Stderr, "hand-over: %v\n", err)
				time.Sleep(10 * time.Second)
				continue
			}
			asked = time.Now()
			fmt.Fprintf(os.Stderr, "hand-over: %s is working – asked it to give the data back\n", firstNonEmpty(l.Server, l.Host))
		}
		if time.Since(asked) > handoverWait {
			fmt.Fprintf(os.Stderr, "hand-over: no answer from %s in %s – taking over\n", firstNonEmpty(l.Server, l.Host), handoverWait)
			return s.writeLock()
		}
		time.Sleep(5 * time.Second)
	}
}

// standbyMayTake (1.40.2): may the backup server take the data now? Before 1.40.2 it took over whenever the
// lock was not a live main-server lock – also right after it had itself handed the data back (released lock of
// role standby) or while the NAS was restarting for an update. A new Cloud Run instance, woken by the Worker
// while the NAS was "starting", then grabbed the data from the NAS: the two servers took it from each other.
//   - a main server is asking for the data (handover.json, < 10 min)   -> never
//   - main server lock, not released          -> silent longer than standbyGrace (2½ min)
//   - main server lock, released (clean stop) -> stopped longer than releaseGrace (5 min: update / restart)
//   - backup server lock, released (it handed the data back) -> only when nobody took it for standbyGrace
//   - backup server lock, not released (an old instance that died) -> older than lockFresh
//   - no lock / single server lock            -> as before
func (s *Syncer) standbyMayTake(l lockRec) (bool, string) {
	if h, ok := s.handoverAsked(); ok {
		return false, "the main server (" + firstNonEmpty(h.Server, h.Host) + ") is taking the data back"
	}
	t := l.Mod
	if t == 0 {
		t = l.At
	}
	age := s.d.googleNow().Sub(time.UnixMilli(t))
	who := firstNonEmpty(l.Server, l.Host, "the main server")
	switch {
	case l.ID == "" && l.Host == "" && l.Role == "" && !l.Released:
		return true, "no server has used the data yet"
	case l.Role == "primary" && !l.Released:
		if age > standbyGrace {
			return true, fmt.Sprintf("the main server (%s) has been silent for %s", who, age.Round(time.Second))
		}
		return false, ""
	case l.Role == "primary" && l.Released:
		if age > releaseGrace {
			return true, fmt.Sprintf("the main server (%s) stopped %s ago and has not come back", who, age.Round(time.Second))
		}
		return false, fmt.Sprintf("the main server (%s) stopped %s ago – waiting up to %s for it to restart", who, age.Round(time.Second), releaseGrace)
	case l.Role == "standby" && l.Released:
		if age > standbyGrace {
			return true, "the data was given back but no main server took it"
		}
		return false, "the data was just handed to the main server"
	case l.Role == "standby":
		return !s.live(l, lockFresh), ""
	}
	return true, "" // a single server (no role) – as before 1.40.2
}

// waitStandby: the backup server waits while the main server is alive.
func (s *Syncer) waitStandby() error {
	said := false
	for {
		l, err := s.readLock()
		if err == nil {
			haSeen.Store(l)
			ok, why := s.standbyMayTake(l)
			if ok {
				fmt.Fprintf(os.Stderr, "standby: taking over – %s\n", firstNonEmpty(why, "the lock is free"))
				return s.writeLock()
			}
			if why != "" && !said {
				fmt.Fprintf(os.Stderr, "standby: %s\n", why)
			}
			if !said {
				fmt.Fprintf(os.Stderr, "standby: the main server (%s) is running – this server stays idle\n", firstNonEmpty(l.Server, l.Host))
				said = true
			}
			haState.Store("standby")
		} else {
			fmt.Fprintf(os.Stderr, "drive lock: %v\n", err)
		}
		time.Sleep(10 * time.Second)
	}
}

// keepPrevious moves the main server's old working copy aside before loading from Drive (kept: newest 5).
func keepPrevious(dd string) {
	ents, _ := os.ReadDir(dd)
	if len(ents) == 0 {
		return
	}
	prev := filepath.Join(filepath.Dir(dd), "previous")
	os.MkdirAll(prev, 0o700)
	dst := filepath.Join(prev, time.Now().Format("2006-01-02_150405"))
	if err := os.Rename(dd, dst); err != nil {
		fmt.Fprintf(os.Stderr, "could not keep the old working copy: %v\n", err)
		return
	}
	old, _ := filepath.Glob(filepath.Join(prev, "*"))
	sort.Strings(old)
	for len(old) > 5 {
		os.RemoveAll(old[0])
		old = old[1:]
	}
}
