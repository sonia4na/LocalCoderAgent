package ui

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

const (
	up    = "\x1b[A"
	down  = "\x1b[B"
	right = "\x1b[C"
	left  = "\x1b[D"
	home  = "\x1b[H"
	end   = "\x1b[F"
	del   = "\x1b[3~"
	enter = "\r"
)

func edit(t *testing.T, width int, keys string, prep func(*Input)) (string, error, *screen) {
	t.Helper()
	sc := newScreen(width, 30)
	in := newTestInput(strings.NewReader(keys), sc, width)
	if prep != nil {
		prep(in)
	}
	got, err := in.ReadLine("› ", "")
	return got, err, sc
}

func TestReadLineBasics(t *testing.T) {
	cases := []struct{ name, keys, want string }{
		{"plain", "hello" + enter, "hello"},
		{"insert in middle", "helo" + left + left + "l" + enter, "hello"},
		{"backspace", "abc" + "\x7f" + enter, "ab"},
		{"delete", "abc" + home + del + enter, "bc"},
		{"home end", "bc" + home + "a" + end + "d" + enter, "abcd"},
		{"ctrl+a ctrl+e", "bc\x01a\x05d" + enter, "abcd"},
		{"kill to end", "hello world" + home + right + right + "\x0b" + enter, "he"},
		{"kill to start", "hello world" + "\x15" + enter, ""},
		{"delete word", "one two three" + "\x17" + enter, "one two "},
		{"alt+b then insert", "one two" + "\x1bb" + "X" + enter, "one Xtwo"},
		{"ctrl+left", "one two" + "\x1b[1;5D" + "X" + enter, "one Xtwo"},
		{"utf8", "héllo wörld ✓" + enter, "héllo wörld ✓"},
		{"alt+enter", "one\x1b\rtwo" + enter, "one\ntwo"},
		{"burst enter is a paste", "a\rb\rc" + enter, "a\nb\nc"},
		{"bracketed paste", "\x1b[200~line1\r\nline2\x1b[201~" + enter, "line1\nline2"},
		{"ctrl+c clears", "abc\x03def" + enter, "def"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err, _ := edit(t, 40, c.keys, nil)
			if err != nil || got != c.want {
				t.Errorf("got %q err %v, want %q", got, err, c.want)
			}
		})
	}
}

// typed delivers each chunk after a pause, the way a person types (as opposed to a paste, which arrives
// in one burst).
func typed(t *testing.T, chunks ...string) string {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		for _, c := range chunks {
			pw.Write([]byte(c))
			time.Sleep(60 * time.Millisecond)
		}
		pw.Close()
	}()
	in := newTestInput(pr, io.Discard, 40)
	got, err := in.ReadLine("› ", "")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestSlowKeys(t *testing.T) {
	if got := typed(t, "one\\", enter, "two", enter); got != "one\ntwo" {
		t.Errorf("backslash then Enter continues the line: %q", got)
	}
	if got := typed(t, "a", "\x1b", "b", enter); got != "ab" {
		t.Errorf("a lone Esc is ignored: %q", got)
	}
}

func TestReadLineEndsAndInterrupts(t *testing.T) {
	if _, err, _ := edit(t, 40, "\x03", nil); !errors.Is(err, ErrInterrupt) {
		t.Errorf("ctrl+c on an empty line: %v", err)
	}
	if _, err, _ := edit(t, 40, "\x04", nil); !errors.Is(err, io.EOF) {
		t.Errorf("ctrl+d on an empty line: %v", err)
	}
	if got, err, _ := edit(t, 40, "abc\x04"+enter, nil); err != nil || got != "ac" && got != "abc" {
		t.Errorf("ctrl+d inside text deletes: %q %v", got, err)
	}
	if got, err, _ := edit(t, 40, "abc", nil); err != nil || got != "abc" {
		t.Errorf("closed input returns the text: %q %v", got, err)
	}
}

func TestHistory(t *testing.T) {
	prep := func(in *Input) { in.History = []string{"first", "second multi\nline"} }
	if got, _, _ := edit(t, 40, up+enter, prep); got != "second multi\nline" {
		t.Errorf("up: %q", got)
	}
	if got, _, _ := edit(t, 40, "draft"+up+down+enter, prep); got != "draft" {
		t.Errorf("the draft comes back: %q", got)
	}
	// the cursor starts at the end of a recalled multi-line entry, so up first moves inside it
	if got, _, _ := edit(t, 40, up+up+up+enter, prep); got != "first" {
		t.Errorf("walking back: %q", got)
	}
}

func TestAddHistoryPersists(t *testing.T) {
	path := t.TempDir() + `\nested\history`
	in := &Input{histPath: path}
	in.AddHistory("one")
	in.AddHistory("one")
	in.AddHistory("two\nlines")
	in.AddHistory("  ")
	re := &Input{histPath: path}
	re.loadHistory()
	if len(re.History) != 2 || re.History[0] != "one" || re.History[1] != "two\nlines" {
		t.Errorf("%q", re.History)
	}
}

func TestWrappingKeepsTheScreenConsistent(t *testing.T) {
	// 20 columns: the prompt takes 2, so 18 characters fit on the first row and 20 on the others
	text := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	got, err, sc := edit(t, 20, text+enter, nil)
	if err != nil || got != text {
		t.Fatalf("%q %v", got, err)
	}
	want := "› abcdefghijklmnopqr\nstuvwxyz0123456789AB\nCDEFGHIJKLMNOPQRSTUV\nWXYZ"
	if sc.String() != want {
		t.Errorf("screen:\n%s\nwant:\n%s", sc.String(), want)
	}
	// editing in the wrapped region must redraw cleanly
	_, _, sc = edit(t, 20, text+strings.Repeat("\x7f", 30)+enter, nil)
	if want := "› abcdefghijklmnopqr\nstuvwxyz012345"; sc.String() != want {
		t.Errorf("after backspacing:\n%s\nwant:\n%s", sc.String(), want)
	}
	// an exactly full row must not eat its last character
	_, _, sc = edit(t, 20, "abcdefghijklmnopqr"+enter, nil)
	if sc.String() != "› abcdefghijklmnopqr" {
		t.Errorf("full row: %q", sc.String())
	}
}

func TestCursorLandsWhereExpected(t *testing.T) {
	sc := newScreen(20, 30)
	in := newTestInput(strings.NewReader(strings.Repeat("x", 30)+home), sc, 20)
	// no Enter: input closes with the text still being edited, and the screen shows the last redraw
	got, _ := in.ReadLine("› ", "")
	if got != strings.Repeat("x", 30) {
		t.Fatalf("%q", got)
	}
	e := &editor{in: in, prompt: "› ", pw: 2, buf: []rune(strings.Repeat("x", 30)), cur: 0}
	sc = newScreen(20, 30)
	in.out = sc
	e.redraw()
	if sc.cursor() != "0,2" {
		t.Errorf("cursor at start: %s", sc.cursor())
	}
	e.cur = 25
	e.redraw()
	// 18 on the first row, 12 more on the second row (cols 0..11), then position 25 is row 1 col 7
	if sc.cursor() != "1,7" {
		t.Errorf("cursor mid-text: %s", sc.cursor())
	}
	e.cur = 30
	e.redraw()
	if sc.cursor() != "1,12" {
		t.Errorf("cursor at end: %s", sc.cursor())
	}
}

func TestWideRunesWrapBeforeTheLastColumn(t *testing.T) {
	_, _, sc := edit(t, 10, strings.Repeat("字", 6)+enter, nil)
	// width 10, prompt 2: three wide runes fill the first row exactly (2+6=8, the fourth would end at 10)
	lines := strings.Split(sc.String(), "\n")
	if len(lines) != 2 || lines[0] != "› 字字字字" || lines[1] != "字字" {
		t.Errorf("%q", lines)
	}
}

func TestMultilineScreen(t *testing.T) {
	_, _, sc := edit(t, 40, "one\x1b\rtwo\x1b\rthree"+enter, nil)
	if want := "› one\n  two\n  three"; sc.String() != want {
		t.Errorf("%q want %q", sc.String(), want)
	}
	// moving between lines keeps the column
	got, _, _ := edit(t, 40, "abcd\x1b\refgh"+left+up+"X"+enter, nil)
	if got != "abcXd\nefgh" {
		t.Errorf("up inside a multi-line buffer: %q", got)
	}
}

func TestCompletion(t *testing.T) {
	cmds := []string{"/help", "/history", "/model", "/mode"}
	prep := func(in *Input) {
		in.Complete = func(buf []rune, cur int) (int, []string) {
			s := string(buf[:cur])
			var out []string
			for _, c := range cmds {
				if strings.HasPrefix(c, s) {
					out = append(out, c)
				}
			}
			return 0, out
		}
	}
	if got, _, _ := edit(t, 40, "/mod\t"+enter, prep); got != "/mode" {
		t.Errorf("common prefix: %q", got)
	}
	if got, _, _ := edit(t, 40, "/mo\t"+"l\t"+enter, prep); got != "/model" {
		t.Errorf("unique: %q", got)
	}
	got, _, sc := edit(t, 40, "/h\t"+enter, prep)
	if got != "/h" || !strings.Contains(sc.String(), "/help") || !strings.Contains(sc.String(), "/history") {
		t.Errorf("ambiguous should list candidates: %q\n%s", got, sc.String())
	}
}

func TestReadChoiceIgnoresTypeAhead(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	in := newTestInput(pr, io.Discard, 40)
	pw.Write([]byte("y")) // typed while the agent was busy
	time.Sleep(60 * time.Millisecond)
	type res struct {
		r   rune
		err error
	}
	ch := make(chan res, 1)
	go func() { r, err := in.ReadChoice("yan"); ch <- res{r, err} }()
	time.Sleep(60 * time.Millisecond)
	pw.Write([]byte("x")) // not a valid answer
	pw.Write([]byte("N"))
	select {
	case r := <-ch:
		if r.err != nil || r.r != 'n' {
			t.Errorf("got %q %v", r.r, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no answer")
	}
}

func TestLayoutMatchesRender(t *testing.T) {
	out, pos, end := render("› ", 2, []rune("ab\ncd"), 10)
	if end != (pt{1, 4}) || pos[3] != (pt{1, 2}) {
		t.Errorf("end %v pos %v (%q)", end, pos, out)
	}
}
