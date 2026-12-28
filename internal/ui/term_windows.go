//go:build windows

package ui

import (
	"os"

	"golang.org/x/sys/windows"
)

func handle(f *os.File) windows.Handle { return windows.Handle(f.Fd()) }

// IsTerminal reports whether f is an interactive console.
func IsTerminal(f *os.File) bool {
	var m uint32
	return f != nil && windows.GetConsoleMode(handle(f), &m) == nil
}

// EnableVT makes an output console understand ANSI escape sequences and UTF-8. It reports whether the
// console accepted that.
func EnableVT(f *os.File) bool {
	var m uint32
	h := handle(f)
	if windows.GetConsoleMode(h, &m) != nil {
		return false
	}
	_ = windows.SetConsoleOutputCP(65001)
	if m&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(h, m|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.ENABLE_PROCESSED_OUTPUT) == nil
}

// TermSize returns the visible size of the console behind f, or 0, 0.
func TermSize(f *os.File) (cols, rows int) {
	var info windows.ConsoleScreenBufferInfo
	if f == nil || windows.GetConsoleScreenBufferInfo(handle(f), &info) != nil {
		return 0, 0
	}
	return int(info.Window.Right-info.Window.Left) + 1, int(info.Window.Bottom-info.Window.Top) + 1
}

// rawInput switches an input console to character mode: no echo, no line buffering and escape sequences
// for special keys. With processed set, Ctrl+C still raises an interrupt signal.
type rawInput struct {
	h    windows.Handle
	orig uint32
}

func openRaw(f *os.File) (*rawInput, error) {
	h := handle(f)
	var orig uint32
	if err := windows.GetConsoleMode(h, &orig); err != nil {
		return nil, err
	}
	r := &rawInput{h: h, orig: orig}
	if err := r.set(true); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *rawInput) set(processed bool) error {
	m := r.orig &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT)
	m |= windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	if processed {
		m |= windows.ENABLE_PROCESSED_INPUT
	}
	return windows.SetConsoleMode(r.h, m)
}

func (r *rawInput) restore() { _ = windows.SetConsoleMode(r.h, r.orig) }
