package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/install"
	"golang.org/x/sys/windows/registry"
)

var loginKey = `Software\Microsoft\Windows\CurrentVersion\Run`

const loginName = "LocalCoderAgent"

func offerLogin(a *app, in *bufio.Reader) (string, bool, error) {
	if a.paths.Portable || a.common.home != "" || os.Getenv("LCA_HOME") != "" {
		return "", false, nil
	}
	dir, err := install.DefaultDir()
	if err != nil {
		return "", false, err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", false, err
	}
	if !strings.EqualFold(exe, filepath.Join(dir, install.ExeName())) {
		fmt.Fprintln(a.out, "For Windows sign-in startup, install with lca install and run setup from the installed copy.")
		return "", false, nil
	}
	enabled, err := loginEnabled(exe)
	if err != nil {
		return "", false, err
	}
	answer := confirmChoice(in, a.out, "Start this provider when you sign in to Windows?", enabled, false)
	return exe, answer == "yes", nil
}

func loginCommand(exe string) string { return `"` + exe + `" serve start --offline` }

func readLogin() (string, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, loginKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	s, _, err := k.GetStringValue(loginName)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return s, err
}

func loginEnabled(exe string) (bool, error) {
	value, err := readLogin()
	if err != nil || value == "" {
		return false, err
	}
	if !strings.EqualFold(value, loginCommand(exe)) {
		return false, errors.New("another LocalCoderAgent login entry exists; it will not be overwritten")
	}
	return true, nil
}

func setProviderLogin(exe string, enable bool) error {
	enabled, err := loginEnabled(exe)
	if err != nil || enabled == enable {
		return err
	}
	cmd := loginCommand(exe)
	if enable && len(cmd) > 260 {
		return fmt.Errorf("path too long for Windows login startup: %s", exe)
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, loginKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !enable {
		return k.DeleteValue(loginName)
	}
	return k.SetStringValue(loginName, cmd)
}

func removeProviderLogin(exe string) error {
	value, err := readLogin()
	if err != nil || !strings.EqualFold(value, loginCommand(exe)) {
		return err
	}
	return setProviderLogin(exe, false)
}
