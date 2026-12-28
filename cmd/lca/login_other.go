//go:build !windows

package main

import (
	"bufio"
	"errors"
)

func offerLogin(*app, *bufio.Reader) (string, bool, error) { return "", false, nil }
func removeProviderLogin(string) error                     { return nil }
func setProviderLogin(string, bool) error {
	return errors.New("login startup is available on Windows only")
}
