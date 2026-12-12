package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const version = "1.42.1"

// cloudMode: the online edition (Cloud Run, behind Google's HTTPS front end, data in Google Drive).
var cloudMode bool

// %ProgramData%\MukundhaBilling\config.ini (written by setup):
//   port=8770
//   backup=D:\MUKUNDHA BILLING BACKUP

func baseDir() string {
	if runtime.GOOS == "windows" {
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "MukundhaBilling")
	}
	return filepath.Join(".", "mbill-data")
}

func readConfig() map[string]string {
	cfg := map[string]string{}
	f, err := os.Open(filepath.Join(baseDir(), "config.ini"))
	if err != nil {
		return cfg
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == ';' || line[0] == '#' {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			cfg[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return cfg
}

func main() {
	server := flag.Bool("server", false, "run the billing server")
	port := flag.Int("port", 0, "port (default 8770)")
	data := flag.String("data", "", "data folder")
	backup := flag.String("backup", "", "backup folder")
	check := flag.Bool("check", false, "show server status and the address for staff")
	startSrv := flag.Bool("start-server", false, "start the server task (admin)")
	cloud := flag.Bool("cloud", false, "run the online edition: port from $PORT, data kept in Google Drive")
	driveAuth := flag.Bool("drive-auth", false, "one-time: connect this program to the office Google Drive")
	clientID := flag.String("client-id", "", "OAuth client ID (with --drive-auth)")
	clientSecret := flag.String("client-secret", "", "OAuth client secret (with --drive-auth)")
	folder := flag.String("folder", "", "Google Drive folder name (default: Mukundha Billing)")
	drivePush := flag.String("drive-push", "", "upload this existing data folder to Google Drive")
	force := flag.Bool("force", false, "with --drive-push: overwrite data already in Google Drive")
	flag.Parse()
	switch {
	case *driveAuth:
		toolExit(runDriveAuth(*clientID, *clientSecret, *folder))
		return
	case *drivePush != "":
		c := driveCredsFromEnv()
		if *folder != "" {
			c.Folder = *folder
		}
		if !c.ok() {
			toolExit(fmt.Errorf("Google Drive is not connected yet - run --drive-auth first (it writes drive.ini next to this program)"))
			return
		}
		toolExit(pushFolder(c, *drivePush, *force))
		return
	case *cloud:
		runCloud(*data)
		return
	}
	cfg := readConfig()
	p := *port
	if p == 0 {
		p, _ = strconv.Atoi(cfg["port"])
	}
	if p == 0 {
		p = 8770
	}
	switch {
	case *server:
		dd := firstNonEmpty(*data, filepath.Join(baseDir(), "data"))
		bk := firstNonEmpty(*backup, cfg["backup"])
		if bk == "" && runtime.GOOS == "windows" {
			bk = `D:\MUKUNDHA BILLING BACKUP`
		}
		os.MkdirAll(dd, 0o700)
		if lf, err := os.OpenFile(filepath.Join(dd, "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil && runtime.GOOS == "windows" {
			log.SetOutput(lf)
		}
		if err := runServer(dd, p, bk); err != nil {
			log.Fatalf("server stopped: %v", err)
		}
	case *startSrv:
		hidden("schtasks", "/Run", "/TN", "Mukundha Billing Server").Run()
	case *check:
		runCheck(p)
	case !installed():
		runPortable(p)
	default:
		local := net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
		if !reachable(local) {
			if msgBox("Mukundha Billing", "The billing server is not running on this PC.\n\nStart it now? (Windows will ask for administrator permission.)", MB_YESNO|MB_ICONWARN) == IDYES {
				exe, _ := os.Executable()
				runElevated(exe, "--start-server")
				for i := 0; i < 10 && !reachable(local); i++ {
					time.Sleep(time.Second)
				}
			}
		}
		openBrowser(fmt.Sprintf("http://localhost:%d/", p))
	}
}

func reachable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func openBrowser(url string) {
	if runtime.GOOS != "windows" {
		fmt.Println("Open", url)
		return
	}
	exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func runCheck(port int) {
	running := reachable(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	var b strings.Builder
	if running {
		b.WriteString("Billing server: RUNNING on this PC\n\n")
	} else {
		b.WriteString("Billing server: NOT RUNNING on this PC\n\n")
	}
	ips := lanIPs()
	if len(ips) > 0 {
		b.WriteString("Staff open this address in Chrome or Edge:\n    http://" + ips[0] + ":" + strconv.Itoa(port) + "\n")
		for _, ip := range ips[1:] {
			b.WriteString("    (other network) http://" + ip + ":" + strconv.Itoa(port) + "\n")
		}
	}
	if running {
		msgBox("Mukundha Billing - server check", b.String(), MB_OK|MB_ICONINFO)
		return
	}
	if msgBox("Mukundha Billing - server check", b.String()+"\nStart the billing server now?", MB_YESNO|MB_ICONWARN) == IDYES {
		exe, _ := os.Executable()
		runElevated(exe, "--start-server")
	}
}

// runningVersion asks the server already on this port which version it is ("" if it does not say).
func runningVersion(port int) string {
	cl := http.Client{Timeout: 3 * time.Second}
	r, err := cl.Get(fmt.Sprintf("http://127.0.0.1:%d/api/info", port))
	if err != nil {
		return ""
	}
	defer r.Body.Close()
	var d struct{ Version string }
	json.NewDecoder(r.Body).Decode(&d)
	return d.Version
}

func installed() bool {
	_, err := os.Stat(filepath.Join(baseDir(), "config.ini"))
	return err == nil
}

// runPortable is the TEST BUILD mode: double-click the exe, data stays in a folder next to it.
func runPortable(port int) {
	exe, _ := os.Executable()
	dir := filepath.Join(filepath.Dir(exe), "MukundhaBilling-TestData")
	data, bk := filepath.Join(dir, "data"), filepath.Join(dir, "backup")
	local := fmt.Sprintf("http://localhost:%d/", port)
	if reachable(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
		running := runningVersion(port)
		if running == version {
			fmt.Println("Mukundha Billing", version, "is already running. Opening", local)
			openBrowser(local)
			time.Sleep(2 * time.Second)
			return
		}
		if running == "" {
			running = "unknown (older)"
		}
		fmt.Println("==============================================================")
		fmt.Println("  ANOTHER COPY IS ALREADY RUNNING:", running)
		fmt.Println("  This is version", version, "- the old copy would keep serving the")
		fmt.Println("  browser, so its old E-way bill / GST files would be downloaded.")
		fmt.Println()
		fmt.Println("  Close the OTHER black Mukundha Billing window (or restart the PC),")
		fmt.Println("  then double-click this file again.")
		fmt.Println("==============================================================")
		msgBox("Mukundha Billing "+version, "Another copy of Mukundha Billing (version "+running+") is still running.\n\nClose its black window first, then start this version again.", MB_OK|MB_ICONWARN)
		fmt.Println("Press Enter to close.")
		fmt.Scanln()
		return
	}
	fmt.Println("==============================================================")
	fmt.Println("  MUKUNDHA BILLING - TEST BUILD", version)
	fmt.Println("==============================================================")
	fmt.Println("  Open on this PC :", local)
	for _, ip := range lanIPs() {
		fmt.Printf("  Other office PCs: http://%s:%d/\n", ip, port)
	}
	fmt.Println("  Data folder     :", dir)
	fmt.Println("  Admin login     : configured by MB_ADMIN_EMAIL on first run")
	fmt.Println()
	fmt.Println("  KEEP THIS WINDOW OPEN while testing. Close it to stop.")
	fmt.Println("  Errors, if any, appear below - copy them to Claude.")
	fmt.Println("==============================================================")
	go func() {
		for i := 0; i < 20; i++ {
			time.Sleep(300 * time.Millisecond)
			if reachable(net.JoinHostPort("127.0.0.1", strconv.Itoa(port))) {
				openBrowser(local)
				return
			}
		}
	}()
	if err := runServer(data, port, bk); err != nil {
		fmt.Println()
		fmt.Println("ERROR:", err)
		fmt.Println("If the port is busy, another program is using", port, "- tell Claude this message.")
		fmt.Println("Press Enter to close.")
		fmt.Scanln()
	}
}

// toolExit prints the result of a command-line tool and waits, so a double-clicked
// .bat window does not vanish before it can be read.
func toolExit(err error) {
	if err != nil {
		fmt.Println()
		fmt.Println("ERROR:", err)
	}
	if runtime.GOOS == "windows" {
		fmt.Println()
		fmt.Println("Press Enter to close.")
		fmt.Scanln()
	}
	if err != nil {
		os.Exit(1)
	}
}

// runCloud starts the online edition. Google Drive is the lasting storage. On Cloud Run the local folder is a
// working copy that disappears when the server stops; on the office NAS (MB_ROLE=primary, 1.29.0) the working
// copy and the backups are kept on the NAS disk as well.
func runCloud(data string) {
	cloudMode = true
	haInit()
	port, _ := strconv.Atoi(os.Getenv("PORT"))
	if port == 0 {
		port = 8080
	}
	var dd, bk string
	if haRole == "primary" {
		home := firstNonEmpty(os.Getenv("MB_HOME"), "/data")
		dd = firstNonEmpty(data, os.Getenv("MB_DATA"), filepath.Join(home, "live"))
		bk = firstNonEmpty(os.Getenv("MB_BACKUP_DIR"), filepath.Join(home, "backup"))
		backupKeepLocal = true
	} else {
		work := filepath.Join(os.TempDir(), "mukundha-billing")
		dd = firstNonEmpty(data, os.Getenv("MB_DATA"), filepath.Join(work, "data"))
		bk = filepath.Join(work, "backup")
	}
	c := driveCredsFromEnv()
	if !c.ok() {
		log.Fatal("Google Drive is not configured: set MB_DRIVE_CLIENT_ID, MB_DRIVE_CLIENT_SECRET and MB_DRIVE_REFRESH_TOKEN")
	}
	// answer at once: a "please wait" page (503 + X-MB-State) until this server holds the data
	sw := &swHandler{}
	sw.set(http.HandlerFunc(passivePage))
	addr := fmt.Sprintf("0.0.0.0:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("cannot listen on %s: %v", addr, err)
	}
	go func() {
		srv := &http.Server{Handler: haWrap(sw), ReadHeaderTimeout: 20 * time.Second}
		log.Fatal(srv.Serve(ln))
	}()
	log.Printf("Mukundha Billing %s – %s (%s) on %s", version, haName(), firstNonEmpty(haRole, "single server"), addr)

	s, err := newSyncer(c, dd)
	for err != nil && haRole == "primary" { // the office server keeps trying (internet may come back)
		log.Printf("Google Drive: %v – trying again in 30 s", err)
		time.Sleep(30 * time.Second)
		s, err = newSyncer(c, dd)
	}
	if err != nil {
		log.Fatalf("Google Drive: %v", err)
	}
	switch haRole {
	case "primary":
		err = s.takePrimary()
	case "standby":
		err = s.waitStandby()
	default:
		err = s.acquire(os.Getenv("MB_DRIVE_TAKEOVER") != "0")
	}
	if err != nil {
		log.Fatalf("Google Drive: %v", err)
	}
	haState.Store("starting")
	if haRole == "primary" {
		keepPrevious(dd)
	} else if ents, _ := os.ReadDir(dd); len(ents) > 0 {
		log.Fatalf("working folder %s is not empty - refusing to mix it with Google Drive data", dd)
	}
	// 1.40.2: keep the claim fresh while the data is being loaded (a large pull must not look like a dead server)
	pulling := make(chan struct{})
	go func() {
		t := time.NewTicker(25 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-pulling:
				return
			case <-t.C:
				if err := s.writeLock(); err != nil {
					log.Printf("drive lock (loading): %v", err)
				}
			}
		}
	}()
	n, err := s.pull()
	close(pulling)
	if err != nil {
		s.release()
		log.Fatalf("Google Drive: could not load the billing data: %v", err)
	}
	if haRole == "primary" {
		s.clearHandover()
	}
	log.Printf("Google Drive: %d data files loaded from My Drive > %s > data", n, c.Folder)
	gdrive = s
	go s.loop()
	go s.heartbeat()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-sig
		haState.Store("stopping")
		log.Printf("stopping: saving pending changes to Google Drive")
		time.Sleep(time.Second)
		if err := s.push(); err != nil {
			log.Printf("final save: %v – the lock is kept, the other server waits for it to expire", err)
			os.Exit(0)
		}
		if err := s.release(); err != nil {
			log.Printf("release lock: %v", err)
		}
		os.Exit(0)
	}()
	h, err := buildServer(dd, port, bk)
	if err != nil {
		log.Fatalf("server stopped: %v", err)
	}
	sw.set(h)
	haState.Store("active")
	log.Printf("%s is now the active server", haName())
	select {}
}
