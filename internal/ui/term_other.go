//go:build !windows

package ui

import (
	"errors"
	"os"
)

// IsTerminal is always false on platforms without raw console support; lca then reads plain lines.
func IsTerminal(f *os.File) bool { return false }

func EnableVT(f *os.File) bool { return false }

func TermSize(f *os.File) (cols, rows int) { return 0, 0 }

type rawInput struct{}

func openRaw(f *os.File) (*rawInput, error) { return nil, errors.New("raw mode is not supported here") }

func (r *rawInput) set(processed bool) error { return nil }

func (r *rawInput) restore() {}
