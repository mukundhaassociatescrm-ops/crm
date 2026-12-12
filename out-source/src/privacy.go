package main

import "net/http"

// privacyPage: public privacy policy (needed to publish the Google sign-in app).
func privacyPage(w http.ResponseWriter, r *http.Request) {
    w.Header().Set("Content-Type", "text/html; charset=utf-8")
    w.Write([]byte(privacyHTML))
}

const privacyHTML = `<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Mukundha Billing - Privacy Policy</title>
<style>body{font:16px/1.6 Segoe UI,Arial,sans-serif;max-width:760px;margin:40px auto;padding:0 20px;color:#222}h1{font-size:26px}h2{font-size:18px;margin-top:28px}</style>
</head><body>
<h1>Mukundha Billing - Privacy Policy</h1>
<p>Mukundha Billing is an internal billing application of Mukundha Associates, Tiruppur, used only by its own staff to prepare invoices and GST returns for the firm's clients.</p>
<h2>Google Drive access</h2>
<p>The application uses the Google Drive permission "drive.file". It can only see and change the files and folders that it creates itself (the folder "Mukundha Billing" with its data and backups). It cannot read any other file in the Google account.</p>
<h2>What data is stored</h2>
<p>Staff logins, client and party details, invoices, settings, an activity log and backup copies. All of it is kept in the firm's own Google Drive and on the application server while it runs.</p>
<h2>Sharing</h2>
<p>The data is not sold, shared with or shown to anyone outside Mukundha Associates, and is not used for advertising.</p>
<h2>Removing access</h2>
<p>The Drive permission can be removed at any time from Google Account &gt; Security &gt; Third-party apps. The data can be deleted by removing the "Mukundha Billing" folder from Google Drive.</p>
<h2>Contact</h2>
<p>tpksathyan@gmail.com</p>
</body></html>`
