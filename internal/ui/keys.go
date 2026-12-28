package ui

import (
	"io"
	"strings"
	"time"
	"unicode/utf8"
)

type keyKind int

const (
	kRune keyKind = iota
	kEnter
	kNewline // Alt+Enter, Ctrl+J: a line break that does not submit
	kBackspace
	kDelete
	kLeft
	kRight
	kUp
	kDown
	kHome
	kEnd
	kWordLeft
	kWordRight
	kDelWordBack
	kDelWordFwd
	kTab
	kBackTab
	kEsc
	kCtrl // r holds the lower-case letter
	kPaste
	kEOF
)

type key struct {
	kind keyKind
	r    rune
	s    string // pasted text
}

// byteSource delivers raw input bytes.
type byteSource interface {
	// next waits up to d for a byte (forever when d < 0). ok is false on timeout or end of input.
	next(d time.Duration) (b byte, ok bool)
}

// chanSource reads a stream on its own goroutine so waits can time out and typed-ahead keys are kept.
type chanSource struct {
	ch     chan byte
	pushed []byte // bytes given back by unread
}

func newChanSource(r io.Reader) *chanSource {
	s := &chanSource{ch: make(chan byte, 8192)}
	go func() {
		defer close(s.ch)
		buf := make([]byte, 512)
		for {
			n, err := r.Read(buf)
			for _, b := range buf[:n] {
				s.ch <- b
			}
			if err != nil {
				return
			}
		}
	}()
	return s
}

func (s *chanSource) next(d time.Duration) (byte, bool) {
	if n := len(s.pushed); n > 0 {
		b := s.pushed[n-1]
		s.pushed = s.pushed[:n-1]
		return b, true
	}
	if d < 0 {
		b, ok := <-s.ch
		return b, ok
	}
	select {
	case b, ok := <-s.ch:
		return b, ok
	default:
	}
	if d == 0 {
		return 0, false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case b, ok := <-s.ch:
		return b, ok
	case <-t.C:
		return 0, false
	}
}

func (s *chanSource) unread(b byte) { s.pushed = append(s.pushed, b) }

// flush discards whatever has been typed ahead.
func (s *chanSource) flush() {
	s.pushed = nil
	for {
		select {
		case _, ok := <-s.ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

const (
	escWait   = 30 * time.Millisecond // how long a lone ESC waits for the rest of a sequence
	pasteWait = 12 * time.Millisecond // an Enter followed this quickly by more input is part of a paste
)

// readKey decodes the next key press. It returns false at the end of input.
func readKey(src byteSource) (key, bool) {
	b, ok := src.next(-1)
	if !ok {
		return key{kind: kEOF}, false
	}
	switch {
	case b == 0x1b:
		return readEscape(src), true
	case b == '\r':
		return key{kind: kEnter}, true
	case b == '\n':
		return key{kind: kNewline}, true
	case b == '\t':
		return key{kind: kTab}, true
	case b == 0x7f:
		return key{kind: kBackspace}, true
	case b == 0x08:
		return key{kind: kDelWordBack}, true // Ctrl+Backspace
	case b < 0x20:
		return key{kind: kCtrl, r: rune('a' + b - 1)}, true
	case b < 0x80:
		return key{kind: kRune, r: rune(b)}, true
	}
	need := 0
	switch {
	case b&0xe0 == 0xc0:
		need = 1
	case b&0xf0 == 0xe0:
		need = 2
	case b&0xf8 == 0xf0:
		need = 3
	default:
		return key{kind: kRune, r: utf8.RuneError}, true
	}
	buf := []byte{b}
	for i := 0; i < need; i++ {
		c, ok := src.next(escWait)
		if !ok {
			break
		}
		buf = append(buf, c)
	}
	r, _ := utf8.DecodeRune(buf)
	return key{kind: kRune, r: r}, true
}

func readEscape(src byteSource) key {
	b, ok := src.next(escWait)
	if !ok {
		return key{kind: kEsc}
	}
	switch b {
	case '[':
		return readCSI(src)
	case 'O':
		c, ok := src.next(escWait)
		if !ok {
			return key{kind: kEsc}
		}
		return csiKey("", c)
	case '\r', '\n':
		return key{kind: kNewline}
	case 'b':
		return key{kind: kWordLeft}
	case 'f':
		return key{kind: kWordRight}
	case 'd':
		return key{kind: kDelWordFwd}
	case 0x7f, 0x08:
		return key{kind: kDelWordBack}
	}
	return key{kind: kEsc}
}

func readCSI(src byteSource) key {
	var params strings.Builder
	for {
		c, ok := src.next(escWait)
		if !ok {
			return key{kind: kEsc}
		}
		if c >= 0x40 && c <= 0x7e {
			p := params.String()
			if c == '~' && p == "200" {
				return readPaste(src)
			}
			return csiKey(p, c)
		}
		params.WriteByte(c)
	}
}

func csiKey(params string, final byte) key {
	mod := 1
	if _, m, ok := strings.Cut(params, ";"); ok {
		mod = atoi(m)
	}
	ctrlOrAlt := mod >= 3 && mod != 2 && mod != 4 // 3 alt, 5 ctrl, 7 ctrl+alt (+shift variants vary)
	base := params
	if i := strings.IndexByte(params, ';'); i >= 0 {
		base = params[:i]
	}
	switch final {
	case 'A':
		return key{kind: kUp}
	case 'B':
		return key{kind: kDown}
	case 'C':
		if ctrlOrAlt {
			return key{kind: kWordRight}
		}
		return key{kind: kRight}
	case 'D':
		if ctrlOrAlt {
			return key{kind: kWordLeft}
		}
		return key{kind: kLeft}
	case 'H':
		return key{kind: kHome}
	case 'F':
		return key{kind: kEnd}
	case 'Z':
		return key{kind: kBackTab}
	case '~':
		switch base {
		case "1", "7":
			return key{kind: kHome}
		case "4", "8":
			return key{kind: kEnd}
		case "3":
			if ctrlOrAlt {
				return key{kind: kDelWordFwd}
			}
			return key{kind: kDelete}
		}
	}
	return key{kind: kEsc}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// readPaste collects a bracketed paste up to ESC [ 201 ~.
func readPaste(src byteSource) key {
	var sb strings.Builder
	const end = "\x1b[201~"
	var tail []byte
	for {
		b, ok := src.next(2 * time.Second)
		if !ok {
			break
		}
		tail = append(tail, b)
		if len(tail) > len(end) {
			sb.WriteByte(tail[0])
			tail = tail[1:]
		}
		if string(tail) == end {
			tail = nil
			break
		}
	}
	sb.Write(tail)
	s := strings.ReplaceAll(sb.String(), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return key{kind: kPaste, s: s}
}
