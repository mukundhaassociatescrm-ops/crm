//go:build windows

package main

import (
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	user32         = syscall.NewLazyDLL("user32.dll")
	shell32        = syscall.NewLazyDLL("shell32.dll")
	procMessageBox = user32.NewProc("MessageBoxW")
	procShellExec  = shell32.NewProc("ShellExecuteW")
)

const (
	MB_OK          = 0x0
	MB_OKCANCEL    = 0x1
	MB_YESNOCANCEL = 0x3
	MB_YESNO       = 0x4
	MB_ICONERROR   = 0x10
	MB_ICONQUEST   = 0x20
	MB_ICONWARN    = 0x30
	MB_ICONINFO    = 0x40
	MB_TOPMOST     = 0x40000
	IDOK           = 1
	IDCANCEL       = 2
	IDYES          = 6
	IDNO           = 7
)

func msgBox(title, text string, flags uintptr) int {
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(title)
	r, _, _ := procMessageBox.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags|MB_TOPMOST)
	return int(r)
}

// runElevated starts exe with args through the UAC "Run as administrator" prompt.
func runElevated(exe, args string) bool {
	verb, _ := syscall.UTF16PtrFromString("runas")
	file, _ := syscall.UTF16PtrFromString(exe)
	params, _ := syscall.UTF16PtrFromString(args)
	r, _, _ := procShellExec.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)), uintptr(unsafe.Pointer(params)), 0, 1)
	return r > 32
}

// hidden runs a console tool without flashing a window.
func hidden(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd
}
