//go:build !windows

package main

import (
	"fmt"
	"os/exec"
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
	IDOK           = 1
	IDCANCEL       = 2
	IDYES          = 6
	IDNO           = 7
)

func msgBox(title, text string, flags uintptr) int {
	fmt.Printf("[%s]\n%s\n", title, text)
	return IDCANCEL
}

func runElevated(exe, args string) bool { return false }

func hidden(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }
