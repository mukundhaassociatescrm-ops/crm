package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// runDriveAuth: one-time Google sign-in on a PC. Opens the browser, the office
// Google account allows "see and edit files created by this app", and the
// refresh token is saved to drive.ini next to the program.
func runDriveAuth(clientID, secret, folder string) error {
	if clientID == "" || secret == "" {
		ini := readIni(driveIniPath())
		clientID = firstNonEmpty(clientID, ini["client_id"])
		secret = firstNonEmpty(secret, ini["client_secret"])
	}
	if clientID == "" || secret == "" {
		return fmt.Errorf("give the OAuth client ID and secret: --client-id ... --client-secret ... (from Google Cloud Console > APIs & Services > Credentials)")
	}
	if folder == "" {
		folder = "Mukundha Billing"
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	redirect := fmt.Sprintf("http://127.0.0.1:%d/", ln.Addr().(*net.TCPAddr).Port)
	verifier := rid(32)
	sum := sha256.Sum256([]byte(verifier))
	state := rid(8)
	auth := oauthAuth + "?" + url.Values{
		"client_id": {clientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {driveScope}, "access_type": {"offline"}, "prompt": {"consent"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode()

	codeCh := make(chan string, 1)
	errCh := make(chan error, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state {
			http.Error(w, "wrong state", 400)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if e := q.Get("error"); e != "" {
			fmt.Fprint(w, "<h2>Google Drive permission was not given.</h2>You can close this tab.")
			errCh <- fmt.Errorf("Google said: %s", e)
			return
		}
		fmt.Fprint(w, `<body style="font:16px Segoe UI,sans-serif;padding:40px"><h2>Mukundha Billing is connected to Google Drive.</h2>You can close this tab and go back to the black window.</body>`)
		codeCh <- q.Get("code")
	})}
	go srv.Serve(ln)
	defer srv.Close()

	fmt.Println("Opening Google sign-in in your browser.")
	fmt.Println("Sign in with the OFFICE Google account that should hold the billing data, then click Allow.")
	fmt.Println("If the browser does not open, copy this link into Chrome:\n\n" + auth + "\n")
	openBrowser(auth)

	var code string
	select {
	case code = <-codeCh:
	case err := <-errCh:
		return err
	case <-time.After(10 * time.Minute):
		return fmt.Errorf("no answer from Google within 10 minutes")
	}
	r, err := http.PostForm(oauthToken, url.Values{"client_id": {clientID}, "client_secret": {secret}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {redirect}, "grant_type": {"authorization_code"}})
	if err != nil {
		return err
	}
	defer r.Body.Close()
	var out struct {
		Refresh string `json:"refresh_token"`
		Error   string `json:"error"`
		Desc    string `json:"error_description"`
	}
	json.NewDecoder(r.Body).Decode(&out)
	if out.Refresh == "" {
		return fmt.Errorf("Google did not return a refresh token: %s %s", out.Error, out.Desc)
	}
	c := DriveCreds{ClientID: clientID, ClientSecret: secret, RefreshToken: out.Refresh, Folder: folder}
	d := newDrive(c)
	if err := d.open(); err != nil {
		return fmt.Errorf("signed in, but could not create the Drive folder: %v", err)
	}
	ini := strings.Join([]string{
		"# Mukundha Billing - Google Drive access. KEEP THIS FILE PRIVATE (it opens the billing data).",
		"client_id=" + clientID, "client_secret=" + secret, "refresh_token=" + out.Refresh, "folder=" + folder, ""}, "\r\n")
	if err := os.WriteFile(driveIniPath(), []byte(ini), 0o600); err != nil {
		return err
	}
	fmt.Println("==============================================================")
	fmt.Println("  CONNECTED. Google Drive folder ready: My Drive >", folder)
	fmt.Println("  Saved to:", driveIniPath())
	fmt.Println()
	fmt.Println("  Refresh token (paste into the Cloud Run secret mb-drive-token):")
	fmt.Println()
	fmt.Println("  " + out.Refresh)
	fmt.Println("==============================================================")
	return nil
}
