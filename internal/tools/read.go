package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	defaultReadLines = 400
	maxReadLines     = 2000
	maxReadBytes     = 60 << 10
	maxLineBytes     = 2000
	maxScanBytes     = 64 << 20
)

func decodeArgs(raw json.RawMessage, v any) error {
	return json.Unmarshal(raw, v)
}

func isBinary(head []byte) bool {
	return bytes.IndexByte(head, 0) >= 0
}

// ---- read_file ----

type readFile struct{}

func (readFile) Name() string   { return "read_file" }
func (readFile) ReadOnly() bool { return true }
func (readFile) Def() llmDef {
	return def("read_file",
		"Read a text file. Returns numbered lines. Without start/end it returns the first 400 lines; use start/end to read other ranges.",
		`{"type":"object","properties":{"path":{"type":"string"},"start":{"type":"integer","description":"first line (1-based)"},"end":{"type":"integer","description":"last line (inclusive)"}},"required":["path"]}`)
}

type readArgs struct {
	Path  string `json:"path"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

func (readFile) Targets(args json.RawMessage) []string {
	var a readArgs
	_ = decodeArgs(args, &a)
	return []string{a.Path}
}

func (readFile) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a readArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	abs, err := env.Resolve(a.Path)
	if err != nil {
		return errorf("%v", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return errorf("cannot read %s: %s%s", a.Path, humanErr(err), similarHint(env, abs))
	}
	if st.IsDir() {
		return errorf("%s is a directory; use list_dir to see what is in it", a.Path)
	}
	f, err := os.Open(abs)
	if err != nil {
		return errorf("cannot open %s: %s", a.Path, humanErr(err))
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 256<<10)
	head, _ := br.Peek(8192)
	if isBinary(head) {
		return errorf("%s looks like a binary file (%s); it cannot be shown as text", a.Path, humanSize(st.Size()))
	}
	// Skip a UTF-8 byte order mark.
	if bytes.HasPrefix(head, []byte{0xEF, 0xBB, 0xBF}) {
		_, _ = br.Discard(3)
	}

	start := a.Start
	if start < 1 {
		start = 1
	}
	end := a.End
	explicitEnd := end > 0
	switch {
	case !explicitEnd:
		end = start + defaultReadLines - 1
	case end < start:
		return errorf("end (%d) is before start (%d)", end, start)
	case end-start+1 > maxReadLines:
		end = start + maxReadLines - 1
	}

	type line struct {
		no   int
		text string
	}
	var shown []line
	total, outBytes := 0, 0
	stoppedAt := 0 // first line not shown because of the byte cap
	var scanned int64
	for {
		text, ok, rerr := readLine(br)
		if !ok {
			if rerr != nil && rerr != io.EOF {
				return errorf("reading %s: %v", a.Path, rerr)
			}
			break
		}
		total++
		scanned += int64(len(text)) + 1
		if total >= start && total <= end && stoppedAt == 0 {
			text = truncateLine(strings.TrimSuffix(text, "\r"), maxLineBytes)
			if outBytes+len(text) > maxReadBytes && len(shown) > 0 {
				stoppedAt = total
			} else {
				shown = append(shown, line{total, text})
				outBytes += len(text) + 8
			}
		}
		if scanned > maxScanBytes {
			total = -1 // unknown
			break
		}
		if ctx.Err() != nil {
			return errorf("cancelled")
		}
	}
	if total == 0 {
		return Result{Output: "(empty file)", Summary: a.Path + " (empty)"}
	}
	if len(shown) == 0 {
		return errorf("start line %d is past the end of the file (%d lines)", start, total)
	}
	width := len(fmt.Sprint(shown[len(shown)-1].no))
	var b strings.Builder
	for _, l := range shown {
		fmt.Fprintf(&b, "%*d│%s\n", width, l.no, l.text)
	}
	last := shown[len(shown)-1].no
	switch {
	case stoppedAt > 0:
		fmt.Fprintf(&b, "[stopped at line %d: output limit reached. Call read_file with start=%d to continue]\n", last, last+1)
	case total < 0:
		fmt.Fprintf(&b, "[file is very large; showing lines %d-%d. Call read_file with start=%d to continue]\n", shown[0].no, last, last+1)
	case last < total:
		fmt.Fprintf(&b, "[showing lines %d-%d of %d. Call read_file with start=%d to continue]\n", shown[0].no, last, total, last+1)
	}
	sum := fmt.Sprintf("%s %d-%d", env.Rel(abs), shown[0].no, last)
	if total > 0 {
		sum += fmt.Sprintf("/%d", total)
	}
	return Result{Output: b.String(), Summary: sum}
}

// readLine reads one line without its newline, keeping at most 4x maxLineBytes of an over-long line.
func readLine(br *bufio.Reader) (string, bool, error) {
	var buf []byte
	got := false
	for {
		frag, isPrefix, err := br.ReadLine()
		if err != nil {
			if got {
				return string(buf), true, nil
			}
			return "", false, err
		}
		got = true
		if len(buf) < maxLineBytes*4 {
			buf = append(buf, frag...)
		}
		if !isPrefix {
			return string(buf), true, nil
		}
	}
}

// ---- list_dir ----

type listDir struct{}

func (listDir) Name() string   { return "list_dir" }
func (listDir) ReadOnly() bool { return true }
func (listDir) Def() llmDef {
	return def("list_dir",
		"List files and folders as a tree (default depth 2). Respects .gitignore and hides .git, node_modules and similar.",
		`{"type":"object","properties":{"path":{"type":"string","description":"folder, default is the workspace"},"depth":{"type":"integer","description":"levels to show, default 2, max 5"}},"required":[]}`)
}

type listArgs struct {
	Path  string `json:"path"`
	Depth int    `json:"depth"`
}

func (listDir) Targets(args json.RawMessage) []string {
	var a listArgs
	_ = decodeArgs(args, &a)
	return []string{a.Path}
}

const maxListEntries = 300

func (listDir) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a listArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	abs, err := env.Resolve(a.Path)
	if err != nil {
		return errorf("%v", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return errorf("cannot list %s: %s%s", orDot(a.Path), humanErr(err), similarHint(env, abs))
	}
	if !st.IsDir() {
		return errorf("%s is a file, not a folder; use read_file", a.Path)
	}
	depth := a.Depth
	if depth <= 0 {
		depth = 2
	}
	depth = min(depth, 5)

	var lines []string
	count := 0
	truncated, _ := walk(ctx, env.Root, abs, walkOpts{MaxDepth: depth}, func(e walkEntry) error {
		count++
		if len(lines) < maxListEntries {
			name := filepath.Base(e.Rel)
			if e.Dir {
				name += "/"
			}
			lines = append(lines, strings.Repeat("  ", e.Depth)+name)
		}
		return nil
	})
	var b strings.Builder
	header := env.Rel(abs)
	if header == "." {
		header = "./"
	} else {
		header += "/"
	}
	b.WriteString(header + "\n")
	for _, l := range lines {
		b.WriteString(l + "\n")
	}
	if count > len(lines) {
		more := fmt.Sprintf("%d", count-len(lines))
		if truncated {
			more += "+"
		}
		fmt.Fprintf(&b, "[+%s more entries; list a subfolder or lower the depth]\n", more)
	}
	if count == 0 {
		b.WriteString("  (empty)\n")
	}
	return Result{Output: b.String(), Summary: fmt.Sprintf("%d entries", count)}
}

func orDot(p string) string {
	if p == "" {
		return "."
	}
	return p
}

// ---- find_files ----

type findFiles struct{}

func (findFiles) Name() string   { return "find_files" }
func (findFiles) ReadOnly() bool { return true }
func (findFiles) Def() llmDef {
	return def("find_files",
		"Find files by glob pattern, e.g. **/*.go or src/**/test_*.py. Newest first. Respects .gitignore.",
		`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string","description":"folder to search, default is the workspace"}},"required":["pattern"]}`)
}

type findArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

func (findFiles) Targets(args json.RawMessage) []string {
	var a findArgs
	_ = decodeArgs(args, &a)
	return []string{a.Path}
}

const maxFindResults = 200

func (findFiles) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a findArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(a.Pattern) == "" {
		return errorf("pattern is empty")
	}
	abs, err := env.Resolve(a.Path)
	if err != nil {
		return errorf("%v", err)
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return errorf("%s is not a folder", orDot(a.Path))
	}
	g, err := newGlob(a.Pattern)
	if err != nil {
		return errorf("bad glob pattern %q: %v", a.Pattern, err)
	}
	type hit struct {
		path string
		mod  int64
	}
	var hits []hit
	truncated, _ := walk(ctx, env.Root, abs, walkOpts{}, func(e walkEntry) error {
		if !e.Dir && g.match(e.Rel) {
			hits = append(hits, hit{env.Rel(e.Abs), e.Info.ModTime().UnixNano()})
		}
		return nil
	})
	if len(hits) == 0 {
		return Result{Output: fmt.Sprintf("No files match %q in %s", a.Pattern, env.Rel(abs)), Summary: "0 files"}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].mod > hits[j].mod })
	var b strings.Builder
	for i, h := range hits {
		if i >= maxFindResults {
			fmt.Fprintf(&b, "[+%d more files; use a more specific pattern or path]\n", len(hits)-i)
			break
		}
		b.WriteString(h.path + "\n")
	}
	if truncated {
		b.WriteString("[search stopped early: the folder is very large]\n")
	}
	return Result{Output: b.String(), Summary: fmt.Sprintf("%d files", len(hits))}
}

// ---- grep ----

type grepTool struct{}

func (grepTool) Name() string   { return "grep" }
func (grepTool) ReadOnly() bool { return true }
func (grepTool) Def() llmDef {
	return def("grep",
		"Search file contents with a regular expression (Go/RE2 syntax). Returns file:line:text. Respects .gitignore.",
		`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string","description":"file or folder, default is the workspace"},"glob":{"type":"string","description":"only files matching this glob, e.g. *.go"},"context":{"type":"integer","description":"lines of context around matches, 0-5"},"ignore_case":{"type":"boolean"},"files_only":{"type":"boolean","description":"list only the names of files that match"}},"required":["pattern"]}`)
}

type grepArgs struct {
	Pattern    string `json:"pattern"`
	Path       string `json:"path"`
	Glob       string `json:"glob"`
	Context    int    `json:"context"`
	IgnoreCase bool   `json:"ignore_case"`
	FilesOnly  bool   `json:"files_only"`
}

func (grepTool) Targets(args json.RawMessage) []string {
	var a grepArgs
	_ = decodeArgs(args, &a)
	return []string{a.Path}
}

const (
	maxGrepMatches   = 100
	maxGrepFileBytes = 2 << 20
	maxGrepCount     = 5000
)

func (grepTool) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a grepArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	if a.Pattern == "" {
		return errorf("pattern is empty")
	}
	expr := a.Pattern
	if a.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return errorf("invalid regular expression %q: %v. This is Go (RE2) syntax: no lookaheads or backreferences; escape special characters with a backslash", a.Pattern, err)
	}
	abs, err := env.Resolve(a.Path)
	if err != nil {
		return errorf("%v", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return errorf("cannot search %s: %s%s", orDot(a.Path), humanErr(err), similarHint(env, abs))
	}
	var gm *globMatcher
	if a.Glob != "" {
		if gm, err = newGlob(a.Glob); err != nil {
			return errorf("bad glob %q: %v", a.Glob, err)
		}
	}
	ctxLines := min(max(a.Context, 0), 5)

	s := &grepState{re: re, ctxLines: ctxLines, filesOnly: a.FilesOnly}
	if !st.IsDir() {
		s.searchFile(env.Rel(abs), abs)
	} else {
		walk(ctx, env.Root, abs, walkOpts{ByName: true}, func(e walkEntry) error {
			if e.Dir || e.Info.Size() > maxGrepFileBytes || e.Info.Size() == 0 {
				return nil
			}
			if gm != nil && !gm.match(e.Rel) {
				return nil
			}
			s.searchFile(env.Rel(e.Abs), e.Abs)
			if s.total >= maxGrepCount {
				return context.Canceled
			}
			return nil
		})
	}
	if s.total == 0 {
		return Result{Output: fmt.Sprintf("No matches for %q in %s", a.Pattern, env.Rel(abs)), Summary: "0 matches"}
	}
	out := s.out.String()
	if s.total > s.shown {
		more := fmt.Sprintf("%d", s.total-s.shown)
		if s.total >= maxGrepCount {
			more = fmt.Sprintf("%d+", maxGrepCount-s.shown)
		}
		out += fmt.Sprintf("[+%s more matches not shown; narrow the pattern, path or glob]\n", more)
	}
	sum := fmt.Sprintf("%d matches", s.total)
	if a.FilesOnly {
		sum = fmt.Sprintf("%d files", s.files)
	}
	return Result{Output: out, Summary: sum}
}

type grepState struct {
	re        *regexp.Regexp
	ctxLines  int
	filesOnly bool
	out       strings.Builder
	total     int // matches found (lines, or files when filesOnly)
	shown     int
	files     int
}

func (s *grepState) searchFile(display, abs string) {
	f, err := os.Open(abs)
	if err != nil {
		return
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 128<<10)
	head, _ := br.Peek(8192)
	if isBinary(head) || (len(head) > 0 && !utf8.Valid(head[:len(head)-min(len(head), 3)])) {
		return
	}
	type ctxLine struct {
		no   int
		text string
	}
	var before []ctxLine
	afterLeft := 0
	lastPrinted := 0
	matchedFile := false
	no := 0
	for {
		text, ok, _ := readLine(br)
		if !ok {
			break
		}
		no++
		text = strings.TrimSuffix(text, "\r")
		if s.re.MatchString(text) {
			if !matchedFile {
				matchedFile = true
				s.files++
				if s.filesOnly {
					s.total++
					if s.shown < maxGrepMatches {
						s.out.WriteString(display + "\n")
						s.shown++
					}
					return
				}
			}
			s.total++
			if s.shown < maxGrepMatches {
				if s.ctxLines > 0 {
					first := no
					if len(before) > 0 {
						first = before[0].no
					}
					if (lastPrinted > 0 && first > lastPrinted+1) || (lastPrinted == 0 && s.shown > 0) {
						s.out.WriteString("--\n")
					}
					for _, c := range before {
						fmt.Fprintf(&s.out, "%s-%d-%s\n", display, c.no, truncateLine(c.text, 300))
					}
				}
				fmt.Fprintf(&s.out, "%s:%d:%s\n", display, no, truncateLine(text, 300))
				lastPrinted = no
				s.shown++
				afterLeft = s.ctxLines
				before = before[:0]
			}
			continue
		}
		if afterLeft > 0 {
			fmt.Fprintf(&s.out, "%s-%d-%s\n", display, no, truncateLine(text, 300))
			lastPrinted = no
			afterLeft--
			continue
		}
		if s.ctxLines > 0 {
			before = append(before, ctxLine{no, text})
			if len(before) > s.ctxLines {
				before = before[1:]
			}
		}
	}
}
