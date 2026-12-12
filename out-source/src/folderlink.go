package main

// Client folder links. A browser page cannot open a folder on the PC by itself, so the
// office installs a small "mbfolder:" link handler once per PC (no admin rights needed):
// clicking the folder chip then opens the client's folder in File Explorer. The handler only
// opens existing folders – never files or programs.

import (
	"encoding/base64"
	"net/http"
	"strings"
	"unicode/utf16"
)

const folderHandlerPS = `param([string]$u)
$p = $u -replace '^mbfolder:(//)?', ''
try { $p = [uri]::UnescapeDataString($p) } catch { }
$p = $p.Trim().Trim('"').TrimEnd('/')
if (($p -match '^[A-Za-z]:\\' -or $p -match '^\\\\[^\\]+\\') -and (Test-Path -LiteralPath $p -PathType Container)) {
  Start-Process -FilePath "$env:WINDIR\explorer.exe" -ArgumentList ('"' + $p + '"')
} else {
  Add-Type -AssemblyName PresentationFramework
  [System.Windows.MessageBox]::Show("This folder was not found on this PC:` + "`n`n" + `$p", "Mukundha Billing") | Out-Null
}
`

func folderInstallerPS() string {
	return `$ErrorActionPreference = 'Stop'
$d = Join-Path $env:LOCALAPPDATA 'MukundhaBilling'
New-Item -ItemType Directory -Force -Path $d | Out-Null
$f = Join-Path $d 'open-folder.ps1'
Set-Content -LiteralPath $f -Encoding UTF8 -Value @'
` + folderHandlerPS + `'@
$k = 'HKCU:\Software\Classes\mbfolder'
New-Item -Force -Path $k | Out-Null
Set-ItemProperty -Path $k -Name '(default)' -Value 'URL:Mukundha Billing folder link'
Set-ItemProperty -Path $k -Name 'URL Protocol' -Value ''
New-Item -Force -Path "$k\shell\open\command" | Out-Null
Set-ItemProperty -Path "$k\shell\open\command" -Name '(default)' -Value ('"' + $env:WINDIR + '\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File "' + $f + '" "%1"')
Write-Host ''
Write-Host 'Done. Client folder links in Mukundha Billing now open in File Explorer on this PC.' -ForegroundColor Green
Write-Host 'The first time, the browser asks "Open Windows PowerShell?" - tick "Always allow" and click Open.'
`
}

// GET /api/folderhelper – one-time installer (.cmd) for this PC.
func (a *App) folderHelper(w http.ResponseWriter, r *http.Request, u *User) {
	ps := folderInstallerPS()
	u16 := utf16.Encode([]rune(ps))
	b := make([]byte, len(u16)*2)
	for i, c := range u16 {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	enc := base64.StdEncoding.EncodeToString(b)
	var sb strings.Builder
	sb.WriteString("@echo off\r\nrem Mukundha Billing - client folder links for this PC (no admin rights needed)\r\n")
	sb.WriteString("powershell -NoProfile -ExecutionPolicy Bypass -EncodedCommand " + enc + "\r\n")
	sb.WriteString("echo.\r\npause\r\n")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="Mukundha-Folder-Links-Setup.cmd"`)
	w.Write([]byte(sb.String()))
}

// POST /api/admin/clients/folders {root, all} – fills every client's folder as <root>\<client name>
// (only clients without a folder, unless all=true). Also remembers the root in Settings.
func (a *App) setClientFolders(w http.ResponseWriter, r *http.Request, u *User) {
	var in struct {
		Root string
		All  bool
	}
	if readBody(r, &in) != nil {
		fail(w, 400, "Bad request.")
		return
	}
	root := strings.TrimRight(strings.TrimSpace(strings.Trim(strings.TrimSpace(in.Root), `"`)), `\/`)
	if root == "" || len(root) > 300 || strings.ContainsAny(root, "\x00\n\r<>|?*") {
		fail(w, 400, "Give the parent folder, e.g. D:\\Clients or \\\\OFFICE-PC\\Clients.")
		return
	}
	sep := `\`
	if strings.HasPrefix(root, "http") || (strings.Contains(root, "/") && !strings.Contains(root, `\`)) {
		sep = "/"
	}
	clean := strings.NewReplacer(`\`, " ", "/", " ", ":", " ", "*", " ", "?", " ", `"`, " ", "<", " ", ">", " ", "|", " ")
	a.st.mu.Lock()
	n := 0
	for _, c := range a.st.Clients {
		if c.Folder != "" && !in.All {
			continue
		}
		nm := strings.Join(strings.Fields(clean.Replace(c.Name)), " ")
		if nm == "" {
			continue
		}
		c.Folder = root + sep + nm
		n++
	}
	if n > 0 {
		a.st.persist("clients")
	}
	a.st.mu.Unlock()
	st := a.set.get()
	st.Look.FolderRoot = root
	a.set.mu.Lock()
	a.set.s = st
	save(a.set.path, st)
	a.set.mu.Unlock()
	a.audit(r, u, "client.folder", "all clients", root+" ("+itoa(n)+" set)")
	jsonOut(w, 200, map[string]any{"ok": true, "set": n})
}
