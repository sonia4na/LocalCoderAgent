package ui

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// screen is a tiny terminal emulator, just enough to check what the editor leaves on the display. It
// models the deferred wrap at the last column the way real terminals do.
type screen struct {
	w, h    int
	rows    [][]rune
	r, c    int
	pending bool
}

func newScreen(w, h int) *screen {
	s := &screen{w: w, h: h}
	for i := 0; i < h; i++ {
		s.rows = append(s.rows, s.blank())
	}
	return s
}

func (s *screen) blank() []rune {
	r := make([]rune, s.w)
	for i := range r {
		r[i] = ' '
	}
	return r
}

func (s *screen) lineFeed() {
	s.pending = false
	if s.r == s.h-1 {
		s.rows = append(s.rows[1:], s.blank())
		return
	}
	s.r++
}

func (s *screen) Write(p []byte) (int, error) {
	str := string(p)
	for i := 0; i < len(str); {
		ch, size := utf8.DecodeRuneInString(str[i:])
		i += size
		switch {
		case ch == '\r':
			s.c, s.pending = 0, false
		case ch == '\n':
			s.lineFeed()
		case ch == 0x1b:
			if i < len(str) && str[i] == '[' {
				j := i + 1
				for j < len(str) && (str[j] < 0x40 || str[j] > 0x7e) {
					j++
				}
				if j >= len(str) {
					return len(p), nil
				}
				s.csi(str[i+1:j], str[j])
				i = j + 1
			}
		default:
			w := runeWidth(ch)
			if w == 0 {
				continue
			}
			if s.pending || s.c+w > s.w {
				s.c = 0
				s.lineFeed()
			}
			s.rows[s.r][s.c] = ch
			if w == 2 && s.c+1 < s.w {
				s.rows[s.r][s.c+1] = 0
			}
			s.c += w
			if s.c >= s.w {
				s.c = s.w - 1
				s.pending = true
			}
		}
	}
	return len(p), nil
}

func (s *screen) csi(params string, final byte) {
	n := 1
	if params != "" {
		n = atoi(params)
		if n == 0 {
			n = 1
		}
	}
	s.pending = false
	switch final {
	case 'A':
		s.r = max(s.r-n, 0)
	case 'B':
		s.r = min(s.r+n, s.h-1)
	case 'C':
		s.c = min(s.c+n, s.w-1)
	case 'D':
		s.c = max(s.c-n, 0)
	case 'K':
		for i := s.c; i < s.w; i++ {
			s.rows[s.r][i] = ' '
		}
	case 'J':
		for i := s.c; i < s.w; i++ {
			s.rows[s.r][i] = ' '
		}
		for r := s.r + 1; r < s.h; r++ {
			s.rows[r] = s.blank()
		}
	case 'H':
		s.r, s.c = 0, 0
		for r := range s.rows {
			s.rows[r] = s.blank()
		}
	}
}

// String is the visible text, without trailing blanks or blank lines.
func (s *screen) String() string {
	var lines []string
	for _, row := range s.rows {
		var sb strings.Builder
		for _, r := range row {
			if r != 0 {
				sb.WriteRune(r)
			}
		}
		lines = append(lines, strings.TrimRight(sb.String(), " "))
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func (s *screen) cursor() string { return fmt.Sprintf("%d,%d", s.r, s.c) }
