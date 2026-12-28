package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newTestEnv(t *testing.T, files map[string]string) *Env {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env, err := NewEnv(dir)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func run(t *testing.T, env *Env, tool string, args any) Result {
	t.Helper()
	reg := Default()
	tl, ok := reg.Get(tool)
	if !ok {
		t.Fatalf("no tool %s", tool)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	norm, _, err := Validate(tl.Def(), string(raw))
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	return tl.Run(context.Background(), env, norm)
}

func mustContain(t *testing.T, got string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(got, s) {
			t.Errorf("output missing %q:\n%s", s, got)
		}
	}
}

func readBack(t *testing.T, env *Env, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(env.Root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestValidateRepairsSmallModelSlips(t *testing.T) {
	d := readFile{}.Def()
	out, notes, err := Validate(d, `{"path":"a.go","start":"5","junk":1}`)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"path":"a.go","start":5}` || len(notes) != 1 || !strings.Contains(notes[0], "junk") {
		t.Errorf("out=%s notes=%v", out, notes)
	}
	if _, _, err := Validate(d, `{"start":3}`); err == nil || !strings.Contains(err.Error(), "path") || !strings.Contains(err.Error(), "Usage: read_file(path: string") {
		t.Errorf("missing-required error = %v", err)
	}
	if out, _, err := Validate(d, `Sure! {"path":"x"} done`); err != nil || string(out) != `{"path":"x"}` {
		t.Errorf("recovered = %s, %v", out, err)
	}
	if _, _, err := Validate(d, `not json`); err == nil {
		t.Error("expected error for non-JSON")
	}
	g := grepTool{}.Def()
	if out, _, err := Validate(g, `{"pattern":"x","ignore_case":"true","context":"2"}`); err != nil || string(out) != `{"context":2,"ignore_case":true,"pattern":"x"}` {
		t.Errorf("grep coercion = %s, %v", out, err)
	}
	td := todoTool{}.Def()
	if _, _, err := Validate(td, `{"items":[{"text":"a","status":"bogus"}]}`); err == nil {
		t.Error("enum violation should fail")
	}
	if out, _, err := Validate(td, `{"items":"[{\"text\":\"a\",\"status\":\"done\"}]"}`); err != nil || !strings.Contains(string(out), `"done"`) {
		t.Errorf("array-as-string = %s, %v", out, err)
	}
}

func TestSchemasAreCompact(t *testing.T) {
	total := 0
	for _, d := range Default().Defs() {
		b, _ := json.Marshal(d)
		total += len(b)
	}
	// ~4 chars per token: the docs budget is 1.2K tokens for all tools.
	if total > 5200 {
		t.Errorf("tool definitions are %d bytes (~%d tokens); keep them small", total, total/4)
	}
}

func TestReadFile(t *testing.T) {
	var big strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&big, "line %d\n", i)
	}
	env := newTestEnv(t, map[string]string{
		"small.txt":  "alpha\nbeta\n",
		"big.txt":    big.String(),
		"empty.txt":  "",
		"crlf.txt":   "\xEF\xBB\xBFone\r\ntwo\r\n",
		"bin.dat":    "abc\x00def",
		"sub/x.go":   "package x\n",
		"hello.go":   "package main\n",
		"readme.txt": "r\n",
	})
	r := run(t, env, "read_file", map[string]any{"path": "small.txt"})
	if r.IsError || r.Output != "1│alpha\n2│beta\n" {
		t.Errorf("small: %q", r.Output)
	}
	r = run(t, env, "read_file", map[string]any{"path": "big.txt"})
	mustContain(t, r.Output, "  1│line 1\n", "400│line 400\n", "[showing lines 1-400 of 1000. Call read_file with start=401 to continue]")
	if strings.Contains(r.Output, "line 401") {
		t.Error("default window too large")
	}
	r = run(t, env, "read_file", map[string]any{"path": "big.txt", "start": 995, "end": 1100})
	mustContain(t, r.Output, "995│line 995", "1000│line 1000")
	if strings.Contains(r.Output, "[showing") {
		t.Errorf("tail read should not say there is more:\n%s", r.Output)
	}
	r = run(t, env, "read_file", map[string]any{"path": "big.txt", "start": 5000})
	mustContain(t, r.Output, "ERROR", "past the end", "1000 lines")
	r = run(t, env, "read_file", map[string]any{"path": "empty.txt"})
	if r.IsError || r.Output != "(empty file)" {
		t.Errorf("empty: %+v", r)
	}
	r = run(t, env, "read_file", map[string]any{"path": "crlf.txt"})
	if r.Output != "1│one\n2│two\n" {
		t.Errorf("crlf/bom: %q", r.Output)
	}
	r = run(t, env, "read_file", map[string]any{"path": "bin.dat"})
	mustContain(t, r.Output, "ERROR", "binary")
	r = run(t, env, "read_file", map[string]any{"path": "sub"})
	mustContain(t, r.Output, "ERROR", "list_dir")
	r = run(t, env, "read_file", map[string]any{"path": "helo.go"})
	mustContain(t, r.Output, "ERROR", "no such file", "Did you mean: hello.go")
	outside := filepath.Join(filepath.Dir(env.Root), "outside.txt")
	r = run(t, env, "read_file", map[string]any{"path": outside})
	mustContain(t, r.Output, "ERROR", "outside the workspace")
	r = run(t, env, "read_file", map[string]any{"path": "../outside.txt"})
	mustContain(t, r.Output, "ERROR", "outside the workspace")
}

func TestReadFileByteCap(t *testing.T) {
	line := strings.Repeat("x", 1500)
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString(line + "\n")
	}
	env := newTestEnv(t, map[string]string{"wide.txt": b.String()})
	r := run(t, env, "read_file", map[string]any{"path": "wide.txt", "end": 200})
	if len(r.Output) > maxReadBytes+2000 {
		t.Errorf("output %d bytes exceeds cap", len(r.Output))
	}
	mustContain(t, r.Output, "output limit reached", "start=")
}

func TestListDirHonoursGitignore(t *testing.T) {
	env := newTestEnv(t, map[string]string{
		".gitignore":               "*.log\nbuild/\n",
		"main.go":                  "x",
		"a.log":                    "x",
		"build/out.bin":            "x",
		"node_modules/pkg/i.js":    "x",
		"src/app/deep/file.go":     "x",
		"src/app/util.go":          "x",
		"src/keep.go":              "x",
		".git/config":              "x",
		"docs/guide.md":            "x",
		"src/app/deep/er/more.txt": "x",
	})
	r := run(t, env, "list_dir", map[string]any{})
	mustContain(t, r.Output, "./\n", "  docs/\n", "    guide.md\n", "  src/\n", "    app/\n", "  main.go\n", "  .gitignore\n")
	for _, bad := range []string{"a.log", "build", "node_modules", ".git/", "deep"} {
		if strings.Contains(r.Output, bad) {
			t.Errorf("%q should be hidden at depth 2:\n%s", bad, r.Output)
		}
	}
	r = run(t, env, "list_dir", map[string]any{"path": "src", "depth": 4})
	mustContain(t, r.Output, "src/\n", "deep/", "more.txt")
}

func TestListDirCap(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 350; i++ {
		files[fmt.Sprintf("f%03d.txt", i)] = "x"
	}
	env := newTestEnv(t, files)
	r := run(t, env, "list_dir", map[string]any{})
	mustContain(t, r.Output, "[+50 more entries")
}

func TestFindFiles(t *testing.T) {
	env := newTestEnv(t, map[string]string{
		"main.go":           "x",
		"pkg/a/a.go":        "x",
		"pkg/a/a_test.go":   "x",
		"pkg/b/b.go":        "x",
		"README.md":         "x",
		"go.mod":            "x",
		"vendor/v.go":       "x",
		".gitignore":        "vendor/\n",
		"docs/deep/note.md": "x",
	})
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(env.Root, "main.go"), old, old)
	r := run(t, env, "find_files", map[string]any{"pattern": "**/*.go"})
	mustContain(t, r.Output, "main.go", "pkg/a/a.go", "pkg/a/a_test.go", "pkg/b/b.go")
	if strings.Contains(r.Output, "vendor") {
		t.Errorf("gitignored file listed:\n%s", r.Output)
	}
	if !strings.HasSuffix(strings.TrimSpace(r.Output), "main.go") {
		t.Errorf("oldest file should be last (newest first):\n%s", r.Output)
	}
	r = run(t, env, "find_files", map[string]any{"pattern": "*_test.go"})
	if strings.TrimSpace(r.Output) != "pkg/a/a_test.go" {
		t.Errorf("basename glob: %q", r.Output)
	}
	r = run(t, env, "find_files", map[string]any{"pattern": "*.{md,mod}"})
	mustContain(t, r.Output, "README.md", "go.mod", "docs/deep/note.md")
	r = run(t, env, "find_files", map[string]any{"pattern": "pkg/*/b.go"})
	if strings.TrimSpace(r.Output) != "pkg/b/b.go" {
		t.Errorf("path glob: %q", r.Output)
	}
	r = run(t, env, "find_files", map[string]any{"pattern": "*.go", "path": "pkg/a"})
	mustContain(t, r.Output, "pkg/a/a.go")
	if strings.Contains(r.Output, "b.go") {
		t.Errorf("path scoping failed:\n%s", r.Output)
	}
	r = run(t, env, "find_files", map[string]any{"pattern": "*.rs"})
	mustContain(t, r.Output, "No files match")
}

func TestGrep(t *testing.T) {
	env := newTestEnv(t, map[string]string{
		"a.go":       "package a\n\nfunc Hello() {}\nfunc hello2() {}\n// TODO fix\n",
		"b.txt":      "nothing here\nHELLO upper\n",
		"c/d.go":     "func Hello2() {}\n",
		"bin.dat":    "Hello\x00\x01",
		"skip.log":   "Hello in log\n",
		".gitignore": "*.log\n",
	})
	r := run(t, env, "grep", map[string]any{"pattern": `func Hello`})
	mustContain(t, r.Output, "a.go:3:func Hello() {}", "c/d.go:1:func Hello2() {}")
	if strings.Contains(r.Output, "skip.log") || strings.Contains(r.Output, "bin.dat") {
		t.Errorf("ignored/binary files searched:\n%s", r.Output)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "hello", "ignore_case": true, "glob": "*.txt"})
	if strings.TrimSpace(r.Output) != "b.txt:2:HELLO upper" {
		t.Errorf("glob+ignore_case: %q", r.Output)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "Hello", "files_only": true})
	if strings.TrimSpace(r.Output) != "a.go\nc/d.go" || r.Summary != "2 files" {
		t.Errorf("files_only: %q (%s)", r.Output, r.Summary)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "TODO", "context": 1})
	if r.Output != "a.go-4-func hello2() {}\na.go:5:// TODO fix\n" {
		t.Errorf("context: %q", r.Output)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "Hello", "path": "a.go"})
	if strings.TrimSpace(r.Output) != "a.go:3:func Hello() {}" {
		t.Errorf("single file: %q", r.Output)
	}
	r = run(t, env, "grep", map[string]any{"pattern": "(?=x)"})
	mustContain(t, r.Output, "ERROR", "RE2")
	r = run(t, env, "grep", map[string]any{"pattern": "zzzz"})
	if r.IsError || !strings.HasPrefix(r.Output, "No matches") {
		t.Errorf("no match: %+v", r)
	}
}

func TestGrepContextGroupsAndCap(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		if i == 3 || i == 20 {
			b.WriteString("HIT\n")
		} else {
			fmt.Fprintf(&b, "l%d\n", i)
		}
	}
	env := newTestEnv(t, map[string]string{"x.txt": b.String()})
	r := run(t, env, "grep", map[string]any{"pattern": "HIT", "context": 1})
	mustContain(t, r.Output, "x.txt-2-l2\nx.txt:3:HIT\nx.txt-4-l4\n--\nx.txt-19-l19\nx.txt:20:HIT\nx.txt-21-l21\n")

	var many strings.Builder
	for i := 0; i < 250; i++ {
		many.WriteString("match\n")
	}
	env2 := newTestEnv(t, map[string]string{"m.txt": many.String()})
	r = run(t, env2, "grep", map[string]any{"pattern": "match"})
	if strings.Count(r.Output, "m.txt:") != 100 {
		t.Errorf("want 100 shown, got %d", strings.Count(r.Output, "m.txt:"))
	}
	mustContain(t, r.Output, "[+150 more matches")
	if r.Summary != "250 matches" {
		t.Errorf("summary = %q", r.Summary)
	}
}

func TestIgnoreRules(t *testing.T) {
	f := parseIgnore("*.log\nbuild/\n/rootonly.txt\n!keep.log\n**/temp\ndocs/*.tmp\n# comment\n\\#hash\nsrc/**/gen\n", "")
	cases := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"a.log", false, true}, {"deep/er/a.log", false, true}, {"keep.log", false, false},
		{"build", true, true}, {"build", false, false}, {"x/build", true, true},
		{"rootonly.txt", false, true}, {"sub/rootonly.txt", false, false},
		{"temp", true, true}, {"a/b/temp", true, true},
		{"docs/a.tmp", false, true}, {"docs/sub/a.tmp", false, false},
		{"#hash", false, true}, {"src/a/b/gen", true, true}, {"src/gen", true, true}, {"other/gen", true, false},
	}
	for _, c := range cases {
		if got := isIgnored([]*ignoreFile{f}, c.rel, c.isDir); got != c.want {
			t.Errorf("isIgnored(%q, dir=%v) = %v, want %v", c.rel, c.isDir, got, c.want)
		}
	}
	// A nested .gitignore only applies below its own folder.
	nested := parseIgnore("*.gen\n", "sub")
	if !isIgnored([]*ignoreFile{nested}, "sub/x.gen", false) || isIgnored([]*ignoreFile{nested}, "other/x.gen", false) {
		t.Error("nested gitignore scope is wrong")
	}
}

func TestGitignoreFromAncestorApplies(t *testing.T) {
	env := newTestEnv(t, map[string]string{
		".gitignore":     "secret.txt\n",
		"pkg/secret.txt": "x",
		"pkg/ok.txt":     "x",
	})
	r := run(t, env, "find_files", map[string]any{"pattern": "*.txt", "path": "pkg"})
	if strings.TrimSpace(r.Output) != "pkg/ok.txt" {
		t.Errorf("ancestor .gitignore not applied:\n%s", r.Output)
	}
}

type fakeRecorder struct{ before, after []string }

func (f *fakeRecorder) Before(p string) error {
	f.before = append(f.before, filepath.Base(p))
	return nil
}
func (f *fakeRecorder) After(p string) { f.after = append(f.after, filepath.Base(p)) }

func TestEditFileExactAndRecorder(t *testing.T) {
	env := newTestEnv(t, map[string]string{"a.go": "package a\n\nfunc One() int {\n\treturn 1\n}\n\nfunc Two() int {\n\treturn 2\n}\n"})
	rec := &fakeRecorder{}
	env.Recorder = rec
	r := run(t, env, "edit_file", map[string]any{"path": "a.go", "old_string": "return 2", "new_string": "return 22"})
	if r.IsError {
		t.Fatal(r.Output)
	}
	mustContain(t, r.Output, "Edited a.go at line 8", "+1 -1", "-\treturn 2", "+\treturn 22")
	if !strings.Contains(readBack(t, env, "a.go"), "return 22") {
		t.Error("file not changed")
	}
	if strings.Join(rec.before, ",") != "a.go" || strings.Join(rec.after, ",") != "a.go" {
		t.Errorf("recorder: before=%v after=%v", rec.before, rec.after)
	}
	files, _ := filepath.Glob(filepath.Join(env.Root, ".lca-*"))
	if len(files) != 0 {
		t.Errorf("temp files left behind: %v", files)
	}

	r = run(t, env, "edit_file", map[string]any{"path": "a.go", "old_string": "return", "new_string": "yield"})
	mustContain(t, r.Output, "ERROR", "matches 2 places", "lines 4, 8")
	r = run(t, env, "edit_file", map[string]any{"path": "a.go", "old_string": "return", "new_string": "yield", "replace_all": true})
	mustContain(t, r.Output, "replaced 2 occurrences")
	if strings.Count(readBack(t, env, "a.go"), "yield") != 2 {
		t.Error("replace_all failed")
	}
	r = run(t, env, "edit_file", map[string]any{"path": "a.go", "old_string": "same", "new_string": "same"})
	mustContain(t, r.Output, "ERROR", "identical")
	r = run(t, env, "edit_file", map[string]any{"path": "a.go", "old_string": "", "new_string": "x"})
	mustContain(t, r.Output, "ERROR", "write_file")
	r = run(t, env, "edit_file", map[string]any{"path": "nope.go", "old_string": "a", "new_string": "b"})
	mustContain(t, r.Output, "ERROR", "does not exist", "write_file")
	r = run(t, env, "edit_file", map[string]any{"path": "fresh/new.txt", "old_string": "", "new_string": "hello\n"})
	mustContain(t, r.Output, "Created fresh/new.txt")
	if readBack(t, env, "fresh/new.txt") != "hello\n" {
		t.Error("create via edit failed")
	}
}

func TestEditFileFuzzyMatching(t *testing.T) {
	env := newTestEnv(t, map[string]string{
		"trail.txt":  "alpha   \nbeta\t\ngamma\n",
		"indent.py":  "class A:\n    def f(self):\n        x = 1\n        return x\n",
		"mixed.py":   "if a:\n\tx = 1\n        y = 2\n",
		"twice.txt":  "  foo()\n    foo()\n",
		"nomatch.go": "func Alpha() {}\nfunc Beta() {}\nfunc Gamma() {}\n",
	})
	// Trailing whitespace differences are tolerated.
	r := run(t, env, "edit_file", map[string]any{"path": "trail.txt", "old_string": "alpha\nbeta\n", "new_string": "ALPHA\nBETA\n"})
	if r.IsError || readBack(t, env, "trail.txt") != "ALPHA\nBETA\ngamma\n" {
		t.Errorf("trailing ws: %s\n%q", r.Output, readBack(t, env, "trail.txt"))
	}
	mustContain(t, r.Output, "ignoring trailing whitespace")

	// A uniform indentation shift is applied to the replacement.
	r = run(t, env, "edit_file", map[string]any{
		"path":       "indent.py",
		"old_string": "x = 1\nreturn x",
		"new_string": "x = 2\nif x:\n    return x",
	})
	if r.IsError {
		t.Fatal(r.Output)
	}
	want := "class A:\n    def f(self):\n        x = 2\n        if x:\n            return x\n"
	if got := readBack(t, env, "indent.py"); got != want {
		t.Errorf("reindent:\n%q\nwant\n%q", got, want)
	}
	mustContain(t, r.Output, "ignoring indentation")

	// A non-uniform difference is refused, never guessed.
	r = run(t, env, "edit_file", map[string]any{"path": "mixed.py", "old_string": "x = 1\n    y = 2", "new_string": "x = 9"})
	mustContain(t, r.Output, "ERROR")
	if readBack(t, env, "mixed.py") != "if a:\n\tx = 1\n        y = 2\n" {
		t.Error("file was modified by a refused edit")
	}

	// Ambiguous fuzzy matches are refused.
	r = run(t, env, "edit_file", map[string]any{"path": "twice.txt", "old_string": "foo()", "new_string": "bar()"})
	mustContain(t, r.Output, "ERROR", "matches 2 places")

	// Not found: the closest text is shown.
	r = run(t, env, "edit_file", map[string]any{"path": "nomatch.go", "old_string": "func Betta() {}", "new_string": "x"})
	mustContain(t, r.Output, "ERROR", "not found", "closest text is at lines", "2│func Beta() {}")
	r = run(t, env, "edit_file", map[string]any{"path": "nomatch.go", "old_string": "completely different thing", "new_string": "x"})
	mustContain(t, r.Output, "ERROR", "not found", "read_file or grep")
}

func TestEditFilePreservesLineEndingsAndBOM(t *testing.T) {
	env := newTestEnv(t, map[string]string{"w.txt": "\xEF\xBB\xBFone\r\ntwo\r\nthree"})
	r := run(t, env, "edit_file", map[string]any{"path": "w.txt", "old_string": "two\nthree", "new_string": "2\nthree\nfour"})
	if r.IsError {
		t.Fatal(r.Output)
	}
	if got := readBack(t, env, "w.txt"); got != "\xEF\xBB\xBFone\r\n2\r\nthree\r\nfour" {
		t.Errorf("got %q", got)
	}
}

func TestWriteFile(t *testing.T) {
	env := newTestEnv(t, map[string]string{"win.txt": "a\r\nb\r\n"})
	r := run(t, env, "write_file", map[string]any{"path": "deep/er/new.go", "content": "package x\n"})
	mustContain(t, r.Output, "Created deep/er/new.go (1 lines)")
	if readBack(t, env, "deep/er/new.go") != "package x\n" {
		t.Error("content mismatch")
	}
	r = run(t, env, "write_file", map[string]any{"path": "win.txt", "content": "a\nc\n"})
	mustContain(t, r.Output, "Overwrote win.txt", "+1 -1")
	if readBack(t, env, "win.txt") != "a\r\nc\r\n" {
		t.Errorf("CRLF not preserved: %q", readBack(t, env, "win.txt"))
	}
	var long strings.Builder
	for i := 0; i < 60; i++ {
		long.WriteString("x\n")
	}
	_ = os.WriteFile(filepath.Join(env.Root, "long.txt"), []byte(long.String()), 0o644)
	r = run(t, env, "write_file", map[string]any{"path": "long.txt", "content": "short\n"})
	mustContain(t, r.Output, "edit_file is safer")
	r = run(t, env, "write_file", map[string]any{"path": "deep", "content": "x"})
	mustContain(t, r.Output, "ERROR")
}

func TestPreview(t *testing.T) {
	env := newTestEnv(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
	raw, _ := json.Marshal(map[string]any{"path": "a.txt", "old_string": "two", "new_string": "2"})
	p, err := editFile{}.Preview(env, raw)
	if err != nil || p.Added != 1 || p.Removed != 1 || !strings.Contains(p.Diff, "-two") || !strings.Contains(p.Diff, "+2") || p.Create {
		t.Errorf("edit preview = %+v, %v", p, err)
	}
	if readBack(t, env, "a.txt") != "one\ntwo\nthree\n" {
		t.Error("preview modified the file")
	}
	raw, _ = json.Marshal(map[string]any{"path": "new.txt", "content": "x\ny\n"})
	p, err = writeFile{}.Preview(env, raw)
	if err != nil || !p.Create || p.Added != 2 {
		t.Errorf("write preview = %+v, %v", p, err)
	}
	if _, err := os.Stat(filepath.Join(env.Root, "new.txt")); err == nil {
		t.Error("preview created the file")
	}
	raw, _ = json.Marshal(map[string]any{"path": "a.txt", "old_string": "zzz", "new_string": "2"})
	if _, err := (editFile{}).Preview(env, raw); err == nil {
		t.Error("preview of a failing edit should fail")
	}
}

func TestSandbox(t *testing.T) {
	env := newTestEnv(t, map[string]string{"in.txt": "x"})
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "o.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0o644)

	if _, err := env.Resolve(outside); err == nil {
		t.Error("outside path accepted")
	}
	if _, err := env.Resolve(filepath.Join("..", filepath.Base(outsideDir), "o.txt")); err == nil {
		t.Error("dot-dot escape accepted")
	}
	if _, err := env.Resolve("in.txt"); err != nil {
		t.Errorf("inside path rejected: %v", err)
	}
	// New paths are judged by where they would land.
	if _, err := env.Resolve("new/dir/file.txt"); err != nil {
		t.Errorf("new inside path rejected: %v", err)
	}

	// Granting makes an outside directory usable.
	env.Grant(outsideDir)
	if _, err := env.Resolve(outside); err != nil {
		t.Errorf("granted path rejected: %v", err)
	}

	// A symlink (or junction) that points out of the workspace is not a way out.
	link := filepath.Join(env.Root, "link")
	other := t.TempDir()
	env2, _ := NewEnv(env.Root)
	if err := os.Symlink(other, link); err != nil {
		t.Skipf("cannot create symlink here: %v", err)
	}
	if _, err := env2.Resolve("link/file.txt"); err == nil {
		t.Error("symlink escape accepted")
	}
}

func TestWindowsPathRules(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	env := newTestEnv(t, nil)
	for _, p := range []string{"NUL", "con.txt", "sub/aux", "file.txt:stream", `\\?\C:\x`, "trailingdot.", "dir /x"} {
		if _, err := env.Resolve(p); err == nil {
			t.Errorf("%q should be rejected", p)
		}
	}
	if _, err := env.Resolve("normal.txt"); err != nil {
		t.Errorf("normal path rejected: %v", err)
	}
	if _, err := env.Resolve(filepath.Join(env.Root, "ok", "x.txt")); err != nil {
		t.Errorf("absolute inside path rejected: %v", err)
	}
}

func echoCmd(s string) string {
	if runtime.GOOS == "windows" {
		return "Write-Output '" + s + "'"
	}
	return "echo '" + s + "'"
}

func TestRunCommand(t *testing.T) {
	env := newTestEnv(t, map[string]string{"marker.txt": "x"})
	r := run(t, env, "run_command", map[string]any{"command": echoCmd("hello world")})
	if r.IsError || !strings.HasPrefix(r.Output, "hello world\n[exit code 0;") {
		t.Errorf("echo: %q", r.Output)
	}
	fail := "exit 3"
	r = run(t, env, "run_command", map[string]any{"command": fail})
	if r.IsError || !strings.Contains(r.Output, "[exit code 3;") || !strings.HasPrefix(r.Summary, "exit 3") {
		t.Errorf("exit code: %+v", r)
	}
	listCmd := "ls"
	if runtime.GOOS == "windows" {
		listCmd = "Get-ChildItem -Name"
	}
	r = run(t, env, "run_command", map[string]any{"command": listCmd})
	mustContain(t, r.Output, "marker.txt")
	r = run(t, env, "run_command", map[string]any{"command": "   "})
	mustContain(t, r.Output, "ERROR")
	r = run(t, env, "run_command", map[string]any{"command": echoCmd("x"), "cwd": ".."})
	mustContain(t, r.Output, "ERROR", "outside the workspace")
	r = run(t, env, "run_command", map[string]any{"command": echoCmd("x"), "cwd": "missing"})
	mustContain(t, r.Output, "ERROR")
}

func TestRunCommandTimeoutAndTruncation(t *testing.T) {
	env := newTestEnv(t, nil)
	sleep := "sleep 30"
	if runtime.GOOS == "windows" {
		sleep = "Start-Sleep -Seconds 30"
	}
	t0 := time.Now()
	r := run(t, env, "run_command", map[string]any{"command": sleep, "timeout": 1})
	if !r.IsError || !strings.Contains(r.Output, "timed out after 1s") {
		t.Errorf("timeout: %+v", r)
	}
	if time.Since(t0) > 15*time.Second {
		t.Errorf("timeout took %v", time.Since(t0))
	}

	gen := "i=1; while [ $i -le 2000 ]; do echo \"line number $i\"; i=$((i+1)); done"
	if runtime.GOOS == "windows" {
		gen = "1..2000 | ForEach-Object { \"line number $_\" }"
	}
	r = run(t, env, "run_command", map[string]any{"command": gen})
	mustContain(t, r.Output, "line number 1\n", "line number 60\n", "lines elided", "line number 1941\n", "line number 2000\n[exit code 0")
	if strings.Contains(r.Output, "line number 100\n") || len(r.Output) > maxCmdOutput {
		t.Errorf("not truncated (%d bytes)", len(r.Output))
	}
}

func TestCaptureMemoryIsBounded(t *testing.T) {
	c := &capture{}
	chunk := []byte(strings.Repeat("0123456789abcdef\n", 4096)) // 69 KB
	for i := 0; i < 400; i++ {                                  // ~27 MB
		_, _ = c.Write(chunk)
	}
	if len(c.head) > captureEdge || len(c.tail) > 2*captureEdge {
		t.Errorf("buffers grew: head=%d tail=%d", len(c.head), len(c.tail))
	}
	out := c.render()
	mustContain(t, out, "lines elided")
	if len(out) > maxCmdOutput*2 {
		t.Errorf("rendered %d bytes", len(out))
	}
}

func TestTodo(t *testing.T) {
	env := newTestEnv(t, nil)
	r := run(t, env, "todo", map[string]any{"items": []map[string]any{
		{"text": "write test", "status": "done"}, {"text": "fix bug", "status": "in_progress"}, {"text": "ship", "status": "pending"},
	}})
	mustContain(t, r.Output, "1 done, 1 in progress, 1 pending")
	if items := env.Todos.Items(); len(items) != 3 || items[1].Text != "fix bug" {
		t.Errorf("items = %+v", items)
	}
}
