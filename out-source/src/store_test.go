package main

import (
	"strings"
	"testing"
)

func TestOpenStoreRequiresAdminCredentialsOnFirstRun(t *testing.T) {
	t.Setenv("MB_ADMIN_EMAIL", "")
	t.Setenv("MB_ADMIN_PASSWORD", "")
	t.Setenv("MB_ADMIN_NAME", "")

	_, err := openStore(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "MB_ADMIN_EMAIL and MB_ADMIN_PASSWORD") {
		t.Fatalf("openStore error = %v, want missing first-admin credentials", err)
	}
}

func TestOpenStoreCreatesAdminFromEnvironment(t *testing.T) {
	t.Setenv("MB_ADMIN_EMAIL", "ops@example.com")
	t.Setenv("MB_ADMIN_PASSWORD", "Secure-River-9274!")
	t.Setenv("MB_ADMIN_NAME", "Billing Admin")

	dir := t.TempDir()
	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Users) != 1 {
		t.Fatalf("users = %d, want 1", len(s.Users))
	}
	var admin *User
	for _, u := range s.Users {
		admin = u
	}
	if admin.Email != "ops@example.com" || admin.Name != "Billing Admin" || admin.Role != "admin" {
		t.Fatalf("admin account = %#v", admin)
	}
	if admin.Hash == "" || admin.Hash == "Secure-River-9274!" || !admin.check("Secure-River-9274!") {
		t.Fatal("admin password was not stored as a valid hash")
	}
	if admin.check("wrong-password") {
		t.Fatal("admin accepted an incorrect password")
	}

	t.Setenv("MB_ADMIN_PASSWORD", "Different-Cedar-8372!")
	reloaded, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.Users) != 1 {
		t.Fatalf("users after reload = %d, want 1", len(reloaded.Users))
	}
	for _, u := range reloaded.Users {
		if u.ID != admin.ID || !u.check("Secure-River-9274!") {
			t.Fatal("reloading replaced the existing admin credentials")
		}
	}
}

func TestOpenStoreRejectsWeakInitialAdminPassword(t *testing.T) {
	t.Setenv("MB_ADMIN_EMAIL", "admin@example.com")
	t.Setenv("MB_ADMIN_PASSWORD", "password")

	_, err := openStore(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "password policy") {
		t.Fatalf("openStore error = %v, want password policy error", err)
	}
}
