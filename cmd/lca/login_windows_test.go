package main

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestLoginIsOptionalAndOnlyRemovesOwnEntry(t *testing.T) {
	old := loginKey
	loginKey = fmt.Sprintf(`Software\LCA-Test-Login-%d`, os.Getpid())
	t.Cleanup(func() { registry.DeleteKey(registry.CURRENT_USER, loginKey); loginKey = old })
	exe := `C:\Programs With Spaces\lca.exe`
	if err := setProviderLogin(exe, true); err != nil {
		t.Fatal(err)
	}
	if err := removeProviderLogin(`D:\Other\lca.exe`); err != nil {
		t.Fatal(err)
	}
	if value, err := readLogin(); err != nil || value != `"C:\Programs With Spaces\lca.exe" serve start --offline` {
		t.Fatalf("wrong command %q: %v", value, err)
	}
	if err := setProviderLogin(`D:\Other\lca.exe`, true); err == nil {
		t.Fatal("overwrote another installation's startup entry")
	}
	if err := removeProviderLogin(exe); err != nil {
		t.Fatal(err)
	}
	if value, err := readLogin(); err != nil || value != "" {
		t.Fatal("entry not removed")
	}
}
