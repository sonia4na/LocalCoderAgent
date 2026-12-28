package ui

import (
	"bytes"
	"strings"
	"testing"
)

func renderMD(chunks ...string) string {
	var b bytes.Buffer
	m := newMD(&b, Style{On: true})
	for _, c := range chunks {
		m.Write(c)
	}
	m.Flush()
	return b.String()
}

func TestMarkdownStyles(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain text", "plain text"},
		{"use `go test` now", "use \x1b[0;36mgo test\x1b[0m now"},
		{"a **bold** word", "a \x1b[0;1mbold\x1b[0m word"},
		{"# Title\ntext", "\x1b[0;1m# Title\n\x1b[0mtext"},
		{"- one\n* two", "• one\n• two"},
		{"```go\nx := 1\n```\nafter", "\x1b[0;2m```go\n\x1b[0;36mx := 1\n\x1b[0;2m```\n\x1b[0mafter"},
		{"2 * 3", "2 * 3"},
		{"#hashtag", "#hashtag"},
		{"- ", "• "},
	}
	for _, c := range cases {
		if got := renderMD(c.in); got != c.want {
			t.Errorf("%q\n got  %q\n want %q", c.in, got, c.want)
		}
	}
}

func TestMarkdownIsChunkIndependent(t *testing.T) {
	text := "# Head\nSome **bold** and `code` here.\n\n- item one\n* item **two**\n```go\nfunc main() {}\n```\nDone: 2 * 3 `unclosed"
	want := renderMD(text)
	var chunks []string
	for _, r := range text {
		chunks = append(chunks, string(r))
	}
	if got := renderMD(chunks...); got != want {
		t.Errorf("one rune at a time differs:\n got  %q\n want %q", got, want)
	}
	for n := 2; n < 9; n++ {
		var cs []string
		for i := 0; i < len(text); i += n {
			cs = append(cs, text[i:min(i+n, len(text))])
		}
		if got := renderMD(cs...); got != want {
			t.Errorf("chunks of %d differ:\n got  %q\n want %q", n, got, want)
		}
	}
	if !strings.HasSuffix(want, "\x1b[0m") {
		t.Errorf("the style must be reset at the end: %q", want)
	}
}

func TestMarkdownHoldsBackOnlyMarkers(t *testing.T) {
	var b bytes.Buffer
	m := newMD(&b, Style{On: true})
	m.Write("hello wor")
	if b.String() != "hello wor" {
		t.Errorf("ordinary text must stream immediately: %q", b.String())
	}
	m.Write("*")
	if strings.HasSuffix(b.String(), "*") {
		t.Errorf("a lone star may start **: %q", b.String())
	}
	m.Flush()
	if !strings.Contains(b.String(), "wor*") {
		t.Errorf("flush releases it: %q", b.String())
	}
}
