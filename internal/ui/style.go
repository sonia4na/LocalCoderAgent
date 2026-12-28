// Package ui is the terminal front end: colours, a line editor and the renderer behind the agent.
package ui

import (
	"os"
	"strings"
	"unicode"
)

// Style wraps text in ANSI colours, or leaves it alone when colours are off.
type Style struct{ On bool }

// ColorOK decides whether to emit colours on f.
func ColorOK(f *os.File, disabled bool) bool {
	if disabled || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return IsTerminal(f) || os.Getenv("FORCE_COLOR") != ""
}

func (s Style) wrap(code, t string) string {
	if !s.On || t == "" {
		return t
	}
	return "\x1b[" + code + "m" + t + "\x1b[0m"
}

func (s Style) Bold(t string) string   { return s.wrap("1", t) }
func (s Style) Dim(t string) string    { return s.wrap("2", t) }
func (s Style) Red(t string) string    { return s.wrap("31", t) }
func (s Style) Green(t string) string  { return s.wrap("32", t) }
func (s Style) Yellow(t string) string { return s.wrap("33", t) }
func (s Style) Cyan(t string) string   { return s.wrap("36", t) }

// Code styles inline code and code blocks.
func (s Style) Code(t string) string { return s.wrap("36", t) }

// visibleWidth is the number of terminal columns text occupies, ignoring ANSI sequences.
func visibleWidth(t string) int {
	w := 0
	in := false
	for _, r := range t {
		switch {
		case in:
			if r >= '@' && r <= '~' && r != '[' {
				in = false
			}
		case r == 0x1b:
			in = true
		default:
			w += runeWidth(r)
		}
	}
	return w
}

// runeWidth is the number of terminal columns a rune occupies.
func runeWidth(r rune) int {
	switch {
	case r == 0 || r == 0x200d || r == 0xfe0f || (r >= 0x200b && r <= 0x200f):
		return 0
	case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r):
		return 0
	case r < 0x1100:
		return 1
	case r <= 0x115f,
		r >= 0x2e80 && r <= 0xa4cf,
		r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe30 && r <= 0xfe6f,
		r >= 0xff00 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1f64f,
		r >= 0x1f900 && r <= 0x1f9ff,
		r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func repeat(s string, n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(s, n)
}
