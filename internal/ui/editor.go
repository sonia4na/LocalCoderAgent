package ui

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// ErrInterrupt is returned by ReadLine when the user pressed Ctrl+C on an empty line.
var ErrInterrupt = errors.New("interrupted")

// Completer proposes replacements for buf[start:cur].
type Completer func(buf []rune, cur int) (start int, candidates []string)

// Input reads what the user types: an editable line on a terminal, plain lines when piped.
type Input struct {
	// History holds previous entries, oldest first.
	History  []string
	Complete Completer

	out      io.Writer
	tty      bool
	src      *chanSource
	br       *bufio.Reader
	raw      *rawInput
	width    func() int
	histPath string
	running  bool
}

const historyMax = 500

// NewInput prepares reading from in. When in is a console it is switched to character mode until Close.
func NewInput(in, out *os.File, histPath string) *Input {
	i := &Input{out: out, histPath: histPath, width: func() int {
		if w, _ := TermSize(out); w > 0 {
			return w
		}
		return 80
	}}
	if IsTerminal(in) {
		if raw, err := openRaw(in); err == nil {
			i.raw, i.tty = raw, true
			i.src = newChanSource(in)
		}
	}
	if !i.tty {
		i.br = bufio.NewReader(in)
	}
	i.loadHistory()
	return i
}

// newTestInput is a terminal input fed from r, drawn to w with a fixed width.
func newTestInput(r io.Reader, w io.Writer, width int) *Input {
	return &Input{out: w, tty: true, src: newChanSource(r), width: func() int { return width }}
}

// NewLineInput reads plain lines from r (a pipe or a file): no editing, no key handling.
func NewLineInput(r io.Reader, out io.Writer) *Input {
	return &Input{out: out, br: bufio.NewReader(r)}
}

// TTY reports whether keys are read one at a time.
func (i *Input) TTY() bool { return i.tty }

// Close restores the console.
func (i *Input) Close() {
	if i.raw != nil {
		i.raw.restore()
		i.raw = nil
	}
}

// Running tells the input whether a request is being processed. While it is, Ctrl+C raises an interrupt
// signal; while the user is typing, it is an ordinary key.
func (i *Input) Running(on bool) {
	i.running = on
	if i.raw != nil {
		_ = i.raw.set(on)
	}
}

// typing makes Ctrl+C an ordinary key while the user answers a question in the middle of a request.
func (i *Input) typing() (done func()) {
	if i.raw != nil && i.running {
		_ = i.raw.set(false)
		return func() { _ = i.raw.set(true) }
	}
	return func() {}
}

func (i *Input) loadHistory() {
	if i.histPath == "" {
		return
	}
	f, err := os.Open(i.histPath)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var s string
		if json.Unmarshal(sc.Bytes(), &s) == nil && s != "" {
			i.History = append(i.History, s)
		}
	}
	if len(i.History) > historyMax {
		i.History = i.History[len(i.History)-historyMax:]
	}
}

// AddHistory remembers an entry for the up-arrow and stores it on disk.
func (i *Input) AddHistory(s string) {
	s = strings.TrimSpace(s)
	if s == "" || (len(i.History) > 0 && i.History[len(i.History)-1] == s) {
		return
	}
	i.History = append(i.History, s)
	if len(i.History) > historyMax {
		i.History = i.History[len(i.History)-historyMax:]
	}
	if i.histPath == "" {
		return
	}
	if err := os.MkdirAll(dirOf(i.histPath), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(i.histPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	b, _ := json.Marshal(s)
	_, _ = f.Write(append(b, '\n'))
	f.Close()
}

func dirOf(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i > 0 {
		return p[:i]
	}
	return "."
}

// Flush drops anything typed while the program was busy.
func (i *Input) Flush() {
	if i.src != nil {
		i.src.flush()
	}
}

// ReadChoice waits for one key from valid (case-insensitive). Enter yields '\r', Esc yields 0x1b and
// Ctrl+C yields 0x03. Anything typed earlier is ignored so a stray key cannot answer a question.
func (i *Input) ReadChoice(valid string) (rune, error) {
	if !i.tty {
		line, err := i.br.ReadString('\n')
		line = strings.TrimSpace(line)
		if line == "" {
			if err != nil {
				return 0, err
			}
			return 0x1b, nil // a blank line is never a yes when answers come from a pipe
		}
		r := []rune(strings.ToLower(line))[0]
		if !strings.ContainsRune(valid, r) {
			return 0x1b, nil
		}
		return r, nil
	}
	i.Flush()
	defer i.typing()()
	for {
		k, ok := readKey(i.src)
		if !ok {
			return 0, io.EOF
		}
		switch k.kind {
		case kEnter:
			return '\r', nil
		case kEsc:
			return 0x1b, nil
		case kCtrl:
			if k.r == 'c' {
				return 0x03, nil
			}
		case kRune:
			r := []rune(strings.ToLower(string(k.r)))[0]
			if strings.ContainsRune(valid, r) {
				return r, nil
			}
		}
	}
}

// ReadLine shows prompt and returns the edited text. initial pre-fills the buffer.
func (i *Input) ReadLine(prompt, initial string) (string, error) {
	if !i.tty {
		fmt.Fprint(i.out, stripANSI(prompt))
		line, err := i.br.ReadString('\n')
		if err != nil && line == "" {
			fmt.Fprintln(i.out)
			return "", err
		}
		line = strings.TrimRight(line, "\r\n")
		fmt.Fprintln(i.out, line) // nothing echoes piped input, so a transcript would otherwise lose it
		return line, nil
	}
	defer i.typing()()
	e := &editor{in: i, prompt: prompt, pw: visibleWidth(prompt), buf: []rune(initial), hist: len(i.History)}
	e.cur = len(e.buf)
	return e.run()
}

func stripANSI(s string) string {
	var sb strings.Builder
	in := false
	for _, r := range s {
		switch {
		case in:
			if r >= '@' && r <= '~' && r != '[' {
				in = false
			}
		case r == 0x1b:
			in = true
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

type editor struct {
	in     *Input
	prompt string
	pw     int
	buf    []rune
	cur    int
	row    int // row of the cursor, counted from the row holding the prompt
	hist   int
	draft  []rune
}

type pt struct{ row, col int }

// render lays the prompt and text out for a terminal of the given width. It returns the bytes to write,
// where each rune starts, and where the cursor ends up after writing. Lines are wrapped explicitly so the
// layout never depends on how a terminal handles a full last column.
func render(prompt string, pw int, buf []rune, width int) (out string, pos []pt, end pt) {
	var sb strings.Builder
	sb.WriteString(prompt)
	row, col := 0, pw
	pos = make([]pt, len(buf)+1)
	wrap := func(clear bool) {
		if clear {
			sb.WriteString("\x1b[K")
		}
		sb.WriteString("\r\n")
		row++
		col = 0
	}
	if width < pw+2 {
		width = pw + 2
	}
	if col >= width {
		wrap(false)
	}
	for i, r := range buf {
		if r == '\n' {
			pos[i] = pt{row, col}
			sb.WriteString("\x1b[K\r\n")
			sb.WriteString(repeat(" ", pw))
			row++
			col = pw
			continue
		}
		w := runeWidth(r)
		if col+w > width {
			wrap(true) // a wide rune does not fit in the last column
		}
		pos[i] = pt{row, col}
		sb.WriteRune(r)
		col += w
		if col >= width {
			// A full row leaves the terminal in "pending wrap"; erasing then would eat the last character.
			wrap(false)
		}
	}
	pos[len(buf)] = pt{row, col}
	sb.WriteString("\x1b[K")
	return sb.String(), pos, pt{row, col}
}

func (e *editor) redraw() {
	width := e.in.width()
	out, pos, end := render(e.prompt, e.pw, e.buf, width)
	var sb strings.Builder
	if e.row > 0 {
		fmt.Fprintf(&sb, "\x1b[%dA", e.row)
	}
	sb.WriteString("\r")
	sb.WriteString(out)
	sb.WriteString("\x1b[J")
	target := pos[e.cur]
	if d := end.row - target.row; d > 0 {
		fmt.Fprintf(&sb, "\x1b[%dA", d)
	}
	sb.WriteString("\r")
	if target.col > 0 {
		fmt.Fprintf(&sb, "\x1b[%dC", target.col)
	}
	e.row = target.row
	io.WriteString(e.in.out, sb.String())
}

// finish moves the cursor below the input so later output starts on a fresh line.
func (e *editor) finish() {
	_, pos, end := render(e.prompt, e.pw, e.buf, e.in.width())
	var sb strings.Builder
	if d := end.row - pos[e.cur].row; d > 0 {
		fmt.Fprintf(&sb, "\x1b[%dB", d)
	}
	sb.WriteString("\r\n")
	io.WriteString(e.in.out, sb.String())
}

func (e *editor) insert(rs []rune) {
	if len(rs) == 0 {
		return
	}
	nb := make([]rune, 0, len(e.buf)+len(rs))
	nb = append(nb, e.buf[:e.cur]...)
	nb = append(nb, rs...)
	nb = append(nb, e.buf[e.cur:]...)
	e.buf = nb
	e.cur += len(rs)
}

func (e *editor) deleteRange(from, to int) {
	if from < 0 {
		from = 0
	}
	if to > len(e.buf) {
		to = len(e.buf)
	}
	if from >= to {
		return
	}
	e.buf = append(e.buf[:from:from], e.buf[to:]...)
	e.cur = from
}

func isWordRune(r rune) bool {
	return r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r > 127
}

func (e *editor) wordLeft() int {
	i := e.cur
	for i > 0 && !isWordRune(e.buf[i-1]) {
		i--
	}
	for i > 0 && isWordRune(e.buf[i-1]) {
		i--
	}
	return i
}

func (e *editor) wordRight() int {
	i := e.cur
	for i < len(e.buf) && !isWordRune(e.buf[i]) {
		i++
	}
	for i < len(e.buf) && isWordRune(e.buf[i]) {
		i++
	}
	return i
}

// lineStart and lineEnd bound the logical line (between line breaks) holding the cursor.
func (e *editor) lineStart() int {
	i := e.cur
	for i > 0 && e.buf[i-1] != '\n' {
		i--
	}
	return i
}

func (e *editor) lineEnd() int {
	i := e.cur
	for i < len(e.buf) && e.buf[i] != '\n' {
		i++
	}
	return i
}

func (e *editor) moveVertical(dir int) bool {
	ls := e.lineStart()
	col := e.cur - ls
	if dir < 0 {
		if ls == 0 {
			return false
		}
		prevEnd := ls - 1
		ps := prevEnd
		for ps > 0 && e.buf[ps-1] != '\n' {
			ps--
		}
		e.cur = ps + min(col, prevEnd-ps)
		return true
	}
	le := e.lineEnd()
	if le >= len(e.buf) {
		return false
	}
	ns := le + 1
	ne := ns
	for ne < len(e.buf) && e.buf[ne] != '\n' {
		ne++
	}
	e.cur = ns + min(col, ne-ns)
	return true
}

func (e *editor) setBuffer(s []rune) {
	e.buf = append([]rune(nil), s...)
	e.cur = len(e.buf)
}

func (e *editor) historyMove(dir int) {
	h := e.in.History
	n := e.hist + dir
	if n < 0 || n > len(h) {
		return
	}
	if e.hist == len(h) {
		e.draft = append([]rune(nil), e.buf...)
	}
	e.hist = n
	if n == len(h) {
		e.setBuffer(e.draft)
		return
	}
	e.setBuffer([]rune(h[n]))
}

func (e *editor) complete() {
	if e.in.Complete == nil {
		return
	}
	start, cands := e.in.Complete(e.buf, e.cur)
	if len(cands) == 0 || start < 0 || start > e.cur {
		return
	}
	cur := string(e.buf[start:e.cur])
	if len(cands) == 1 {
		e.deleteRange(start, e.cur)
		e.insert([]rune(cands[0]))
		return
	}
	p := commonPrefix(cands)
	if len(p) > len(cur) {
		e.deleteRange(start, e.cur)
		e.insert([]rune(p))
		return
	}
	// ambiguous: list the options under the input and carry on editing below them
	e.finish()
	var sb strings.Builder
	for _, c := range cands {
		sb.WriteString("  " + c + "\r\n")
	}
	io.WriteString(e.in.out, sb.String())
	e.row = 0
}

func commonPrefix(ss []string) string {
	p := ss[0]
	for _, s := range ss[1:] {
		n := 0
		for n < len(p) && n < len(s) && p[n] == s[n] {
			n++
		}
		p = p[:n]
	}
	return p
}

func (e *editor) run() (string, error) {
	e.redraw()
	for {
		k, ok := readKey(e.in.src)
		if !ok {
			e.finish()
			if len(e.buf) > 0 {
				return string(e.buf), nil
			}
			return "", io.EOF
		}
		switch k.kind {
		case kRune:
			e.insert([]rune{k.r})
		case kPaste:
			e.insert([]rune(k.s))
		case kNewline:
			e.insert([]rune{'\n'})
		case kEnter:
			if b, more := e.in.src.next(pasteWait); more { // pasted text: keep the line break
				e.in.src.unread(b)
				e.insert([]rune{'\n'})
				break
			}
			if e.cur == len(e.buf) && e.cur > 0 && e.buf[e.cur-1] == '\\' {
				e.buf[e.cur-1] = '\n'
				break
			}
			e.finish()
			return string(e.buf), nil
		case kBackspace:
			e.deleteRange(e.cur-1, e.cur)
		case kDelete:
			e.deleteRange(e.cur, e.cur+1)
		case kDelWordBack:
			e.deleteRange(e.wordLeft(), e.cur)
		case kDelWordFwd:
			e.deleteRange(e.cur, e.wordRight())
		case kLeft:
			e.cur = max(e.cur-1, 0)
		case kRight:
			e.cur = min(e.cur+1, len(e.buf))
		case kWordLeft:
			e.cur = e.wordLeft()
		case kWordRight:
			e.cur = e.wordRight()
		case kHome:
			e.cur = e.lineStart()
		case kEnd:
			e.cur = e.lineEnd()
		case kUp:
			if !e.moveVertical(-1) {
				e.historyMove(-1)
			}
		case kDown:
			if !e.moveVertical(1) {
				e.historyMove(1)
			}
		case kTab:
			e.complete()
		case kCtrl:
			switch k.r {
			case 'c':
				if len(e.buf) > 0 {
					e.finish()
					io.WriteString(e.in.out, "^C\r\n")
					e.buf, e.cur, e.row = nil, 0, 0
					break
				}
				e.finish()
				return "", ErrInterrupt
			case 'd':
				if len(e.buf) == 0 {
					e.finish()
					return "", io.EOF
				}
				e.deleteRange(e.cur, e.cur+1)
			case 'a':
				e.cur = e.lineStart()
			case 'e':
				e.cur = e.lineEnd()
			case 'b':
				e.cur = max(e.cur-1, 0)
			case 'f':
				e.cur = min(e.cur+1, len(e.buf))
			case 'p':
				if !e.moveVertical(-1) {
					e.historyMove(-1)
				}
			case 'n':
				if !e.moveVertical(1) {
					e.historyMove(1)
				}
			case 'k':
				e.deleteRange(e.cur, e.lineEnd())
			case 'u':
				e.deleteRange(e.lineStart(), e.cur)
			case 'w':
				e.deleteRange(e.wordLeft(), e.cur)
			case 'l':
				io.WriteString(e.in.out, "\x1b[2J\x1b[H")
				e.row = 0
			}
		}
		e.redraw()
	}
}
