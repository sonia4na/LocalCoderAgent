package ui

import (
	"io"
	"strings"
	"unicode/utf8"
)

// mdStream renders the model's markdown as it arrives: headings and **bold** in bold, `code` and fenced
// blocks in colour, "- " bullets as dots. It keeps no more than a few characters back, only while they
// might be the start of a marker.
type mdStream struct {
	w    io.Writer
	st   Style
	pend string

	lineStart bool
	fence     bool // inside a ``` block
	fenceLine bool // on the ``` line itself
	code      bool
	bold      bool
	head      bool
	cur       string // active SGR parameters
	out       strings.Builder
}

func newMD(w io.Writer, st Style) *mdStream {
	return &mdStream{w: w, st: st, lineStart: true}
}

func (m *mdStream) Write(s string) {
	m.pend += s
	m.run(false)
}

// Flush renders everything held back and resets the style.
func (m *mdStream) Flush() {
	m.run(true)
	m.code, m.bold, m.head, m.fence, m.fenceLine = false, false, false, false, false
	m.restyle()
	m.write()
}

func (m *mdStream) write() {
	if m.out.Len() > 0 {
		io.WriteString(m.w, m.out.String())
		m.out.Reset()
	}
}

func (m *mdStream) restyle() {
	var codes []string
	switch {
	case m.fenceLine:
		codes = []string{"2"}
	case m.fence:
		codes = []string{"36"}
	default:
		if m.head || m.bold {
			codes = append(codes, "1")
		}
		if m.code {
			codes = append(codes, "36")
		}
	}
	want := strings.Join(codes, ";")
	if want == m.cur {
		return
	}
	m.cur = want
	if !m.st.On {
		return
	}
	if want == "" {
		m.out.WriteString("\x1b[0m")
	} else {
		m.out.WriteString("\x1b[0;" + want + "m")
	}
}

func (m *mdStream) endLine() {
	m.out.WriteByte('\n')
	m.lineStart = true
	m.head, m.code, m.fenceLine = false, false, false
	m.restyle()
}

// needMore reports whether s is too short to tell whether it opens a line-start construct.
func needMore(s string) bool {
	switch {
	case s == "`" || s == "``" || s == "*" || s == "-":
		return true
	case len(s) <= 6 && strings.Trim(s, "#") == "":
		return true
	}
	return false
}

func headerLen(s string) int {
	n := 0
	for n < len(s) && n < 6 && s[n] == '#' {
		n++
	}
	if n > 0 && n < len(s) && s[n] == ' ' {
		return n + 1
	}
	return 0
}

func (m *mdStream) run(final bool) {
	defer m.write()
	for len(m.pend) > 0 {
		s := m.pend
		if m.lineStart {
			if !final && needMore(s) {
				return
			}
			m.lineStart = false
			switch {
			case strings.HasPrefix(s, "```"):
				m.fence = !m.fence
				m.fenceLine = true
				m.restyle()
				m.out.WriteString("```")
				m.pend = s[3:]
				continue
			case !m.fence && headerLen(s) > 0:
				n := headerLen(s)
				m.head = true
				m.restyle()
				m.out.WriteString(s[:n])
				m.pend = s[n:]
				continue
			case !m.fence && (strings.HasPrefix(s, "* ") || strings.HasPrefix(s, "- ")):
				m.out.WriteString("• ")
				m.pend = s[2:]
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size <= 1 && !final && !utf8.FullRuneInString(s) {
			return
		}
		switch {
		case r == '\n':
			m.endLine()
		case m.fence || m.fenceLine:
			m.out.WriteString(s[:size])
		case r == '`':
			m.code = !m.code
			m.restyle()
		case r == '*':
			if len(s) == 1 && !final {
				return
			}
			if strings.HasPrefix(s, "**") {
				m.bold = !m.bold
				m.restyle()
				size = 2
			} else {
				m.out.WriteByte('*')
			}
		default:
			m.out.WriteString(s[:size])
		}
		m.pend = s[size:]
	}
}
