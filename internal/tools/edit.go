package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/diff"
)

const maxEditFileBytes = 5 << 20

// fileState is a text file decoded into a canonical form (LF line endings, no BOM) plus what is needed to
// write it back exactly as the user had it.
type fileState struct {
	exists  bool
	content string
	bom     bool
	crlf    bool
	mode    os.FileMode
}

func loadFile(abs string) (fileState, error) {
	st, err := os.Stat(abs)
	if errors.Is(err, os.ErrNotExist) {
		return fileState{mode: 0o644}, nil
	}
	if err != nil {
		return fileState{}, err
	}
	if st.IsDir() {
		return fileState{}, errors.New("is a directory")
	}
	if st.Size() > maxEditFileBytes {
		return fileState{}, fmt.Errorf("file is too large to edit (%s)", humanSize(st.Size()))
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return fileState{}, err
	}
	if isBinary(data[:min(len(data), 8192)]) {
		return fileState{}, errors.New("looks like a binary file")
	}
	s := fileState{exists: true, mode: st.Mode().Perm()}
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		s.bom = true
		data = data[3:]
	}
	text := string(data)
	crlf := strings.Count(text, "\r\n")
	lf := strings.Count(text, "\n") - crlf
	s.crlf = crlf > 0 && crlf >= lf
	s.content = strings.ReplaceAll(text, "\r\n", "\n")
	return s, nil
}

// encode converts canonical content back to the file's own line endings and BOM.
func (s fileState) encode(content string) []byte {
	if s.crlf {
		content = strings.ReplaceAll(content, "\n", "\r\n")
	}
	out := []byte(content)
	if s.bom {
		out = append([]byte{0xEF, 0xBB, 0xBF}, out...)
	}
	return out
}

// AtomicWrite writes via a temporary file in the same folder and renames it into place, so a crash
// never leaves a half-written file.
func AtomicWrite(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".lca-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() { _ = os.Remove(name) }
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(name, mode)
	if err := os.Rename(name, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// commit records the change for undo, creates parent folders and writes the file.
func commit(env *Env, abs string, data []byte, mode os.FileMode) error {
	if env.Recorder != nil {
		if err := env.Recorder.Before(abs); err != nil {
			return fmt.Errorf("could not save an undo copy: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	if err := AtomicWrite(abs, data, mode); err != nil {
		return err
	}
	if env.Recorder != nil {
		env.Recorder.After(abs)
	}
	return nil
}

// ---- edit_file ----

type editFile struct{}

func (editFile) Name() string   { return "edit_file" }
func (editFile) ReadOnly() bool { return false }
func (editFile) Def() llmDef {
	return def("edit_file",
		"Replace text in an existing file. old_string must match exactly once (include enough surrounding lines to be unique), or set replace_all. Prefer this over write_file for existing files.",
		`{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string","description":"exact text to replace"},"new_string":{"type":"string"},"replace_all":{"type":"boolean","description":"replace every occurrence"}},"required":["path","old_string","new_string"]}`)
}

type editArgs struct {
	Path       string `json:"path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

func (editFile) Targets(args json.RawMessage) []string {
	var a editArgs
	_ = decodeArgs(args, &a)
	return []string{a.Path}
}

type editPlan struct {
	abs      string
	state    fileState
	newText  string
	how      string // "" for an exact match, otherwise what was relaxed
	count    int
	firstLn  int
	creating bool
}

func planEdit(env *Env, a editArgs) (*editPlan, error) {
	abs, err := env.Resolve(a.Path)
	if err != nil {
		return nil, err
	}
	st, err := loadFile(abs)
	if err != nil {
		return nil, fmt.Errorf("cannot edit %s: %s", a.Path, humanErr(err))
	}
	p := &editPlan{abs: abs, state: st}
	oldS := strings.ReplaceAll(a.OldString, "\r\n", "\n")
	newS := strings.ReplaceAll(a.NewString, "\r\n", "\n")
	if !st.exists {
		if oldS == "" {
			p.creating, p.newText, p.count = true, newS, 1
			return p, nil
		}
		return nil, fmt.Errorf("%s does not exist%s. To create a new file use write_file", a.Path, similarHint(env, abs))
	}
	if oldS == "" {
		return nil, errors.New("old_string is empty. To replace the whole file use write_file; to edit, give the exact text to replace")
	}
	if oldS == newS {
		return nil, errors.New("old_string and new_string are identical, so nothing would change")
	}
	res, err := applyEdit(st.content, oldS, newS, a.ReplaceAll)
	if err != nil {
		return nil, withContext(err, a.Path, st.content, oldS)
	}
	p.newText, p.how, p.count, p.firstLn = res.text, res.how, res.count, res.line
	return p, nil
}

// withContext adds a "closest text" hint to a not-found error.
func withContext(err error, path, content, old string) error {
	var nf *notFoundError
	if !errors.As(err, &nf) {
		return err
	}
	return fmt.Errorf("old_string was not found in %s.%s", path, closestSnippet(content, old))
}

func (editFile) Preview(env *Env, raw json.RawMessage) (Preview, error) {
	var a editArgs
	if err := decodeArgs(raw, &a); err != nil {
		return Preview{}, err
	}
	p, err := planEdit(env, a)
	if err != nil {
		return Preview{}, err
	}
	return makePreview(p.abs, p.creating, p.state.content, p.newText), nil
}

func makePreview(abs string, create bool, oldText, newText string) Preview {
	ad, rm := diff.Stats(oldText, newText)
	return Preview{Path: abs, Create: create, Diff: diff.Unified(oldText, newText, 3, 80), Added: ad, Removed: rm}
}

func (editFile) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a editArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	p, err := planEdit(env, a)
	if err != nil {
		return errorf("%v", err)
	}
	if err := commit(env, p.abs, p.state.encode(p.newText), p.state.mode); err != nil {
		return errorf("could not write %s: %s", a.Path, humanErr(err))
	}
	rel := env.Rel(p.abs)
	ad, rm := diff.Stats(p.state.content, p.newText)
	var b strings.Builder
	switch {
	case p.creating:
		fmt.Fprintf(&b, "Created %s (%d lines).\n", rel, len(diff.Lines(p.newText)))
	case p.count > 1:
		fmt.Fprintf(&b, "Edited %s: replaced %d occurrences (+%d -%d).\n", rel, p.count, ad, rm)
	default:
		fmt.Fprintf(&b, "Edited %s at line %d (+%d -%d).\n", rel, p.firstLn, ad, rm)
	}
	if p.how != "" {
		fmt.Fprintf(&b, "Note: old_string matched %s; the replacement was adjusted to fit. Check the diff.\n", p.how)
	}
	if d := diff.Unified(p.state.content, p.newText, 2, 40); d != "" && !p.creating {
		b.WriteString(d + "\n")
	}
	return Result{Output: b.String(), Summary: fmt.Sprintf("%s +%d -%d", rel, ad, rm)}
}

type editResult struct {
	text  string
	how   string
	count int
	line  int
}

type notFoundError struct{}

func (*notFoundError) Error() string { return "old_string was not found" }

// applyEdit replaces old by new in content (both LF-normalised). It first needs an exact match; failing
// that it tolerates trailing-whitespace and uniform indentation differences, but only when the match is
// unique. It never guesses between candidates.
func applyEdit(content, old, new string, replaceAll bool) (editResult, error) {
	if n := strings.Count(content, old); n > 0 {
		if n > 1 && !replaceAll {
			return editResult{}, fmt.Errorf("old_string matches %d places (lines %s). Include more surrounding lines so it is unique, or set replace_all=true to change every occurrence", n, matchLines(content, old, 6))
		}
		first := strings.Index(content, old)
		line := 1 + strings.Count(content[:first], "\n")
		if replaceAll {
			return editResult{strings.ReplaceAll(content, old, new), "", n, line}, nil
		}
		return editResult{content[:first] + new + content[first+len(old):], "", 1, line}, nil
	}

	lines := strings.Split(content, "\n")
	oldLines, newLines := splitBlock(old), splitBlock(new)
	if len(oldLines) == 0 {
		return editResult{}, &notFoundError{}
	}
	for _, level := range []struct {
		name string
		norm func(string) string
	}{
		{"ignoring trailing whitespace", func(s string) string { return strings.TrimRight(s, " \t") }},
		{"ignoring indentation", strings.TrimSpace},
	} {
		starts := findBlock(lines, oldLines, level.norm)
		switch {
		case len(starts) == 1:
			repl := newLines
			if level.name == "ignoring indentation" {
				var err error
				if repl, err = reindent(lines[starts[0]:starts[0]+len(oldLines)], oldLines, newLines); err != nil {
					return editResult{}, err
				}
			}
			out := append(append(append([]string{}, lines[:starts[0]]...), repl...), lines[starts[0]+len(oldLines):]...)
			return editResult{strings.Join(out, "\n"), level.name, 1, starts[0] + 1}, nil
		case len(starts) > 1:
			var ln []string
			for _, s := range starts[:min(len(starts), 6)] {
				ln = append(ln, fmt.Sprint(s+1))
			}
			return editResult{}, fmt.Errorf("old_string matches %d places %s (lines %s). Include more surrounding lines so it is unique", len(starts), level.name, strings.Join(ln, ", "))
		}
	}
	return editResult{}, &notFoundError{}
}

// splitBlock splits text into lines, ignoring one trailing newline.
func splitBlock(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

func findBlock(lines, block []string, norm func(string) string) []int {
	var out []int
	nb := make([]string, len(block))
	for i, l := range block {
		nb[i] = norm(l)
	}
	for i := 0; i+len(block) <= len(lines); i++ {
		ok := true
		for k := range block {
			if norm(lines[i+k]) != nb[k] {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, i)
		}
	}
	return out
}

func leadingWS(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

// reindent re-indents the replacement so it sits at the file's real indentation. It only does so when the
// whole matched block differs from old_string by one uniform indentation prefix.
func reindent(fileLines, oldLines, newLines []string) ([]string, error) {
	mode, shift := "", ""
	for k := range oldLines {
		if strings.TrimSpace(oldLines[k]) == "" {
			continue
		}
		fi, oi := leadingWS(fileLines[k]), leadingWS(oldLines[k])
		if mode == "" {
			switch {
			case fi == oi:
				mode = "same"
			case strings.HasPrefix(fi, oi):
				mode, shift = "add", fi[len(oi):]
			case strings.HasPrefix(oi, fi):
				mode, shift = "remove", oi[len(fi):]
			default:
				return nil, errors.New("old_string has different indentation from the file and it is not a uniform shift (tabs vs spaces?). Copy the text exactly as read_file shows it")
			}
			continue
		}
		var ok bool
		switch mode {
		case "same":
			ok = fi == oi
		case "add":
			ok = fi == shift+oi
		case "remove":
			ok = oi == shift+fi
		}
		if !ok {
			return nil, errors.New("old_string's indentation differs from the file inconsistently. Copy the text exactly as read_file shows it")
		}
	}
	out := make([]string, len(newLines))
	for i, l := range newLines {
		switch {
		case strings.TrimSpace(l) == "" || mode == "same":
			out[i] = l
		case mode == "add":
			out[i] = shift + l
		case mode == "remove":
			if !strings.HasPrefix(l, shift) {
				return nil, errors.New("new_string is not indented like old_string; indent it consistently")
			}
			out[i] = strings.TrimPrefix(l, shift)
		}
	}
	return out, nil
}

func matchLines(content, old string, limit int) string {
	var out []string
	from := 0
	for len(out) < limit {
		i := strings.Index(content[from:], old)
		if i < 0 {
			break
		}
		out = append(out, fmt.Sprint(1+strings.Count(content[:from+i], "\n")))
		from += i + max(len(old), 1)
	}
	return strings.Join(out, ", ")
}

// closestSnippet shows the part of the file that looks most like old, so the model can copy it exactly.
func closestSnippet(content, old string) string {
	lines := strings.Split(content, "\n")
	oldLines := splitBlock(old)
	key := ""
	for _, l := range oldLines {
		if t := strings.TrimSpace(l); t != "" {
			key = t
			break
		}
	}
	if key == "" {
		return ""
	}
	best, bestScore := -1, 0.0
	for i, l := range lines {
		if s := dice(strings.ToLower(key), strings.ToLower(strings.TrimSpace(l))); s > bestScore {
			best, bestScore = i, s
		}
	}
	if best < 0 || bestScore < 0.45 {
		return " Use read_file or grep to see the current text, then retry with an exact copy."
	}
	// Align the window with where the first non-blank line of old_string would start.
	from := max(0, best-1)
	to := min(len(lines), from+max(len(oldLines), 3)+2)
	to = min(to, from+14)
	width := len(fmt.Sprint(to))
	var b strings.Builder
	fmt.Fprintf(&b, " The closest text is at lines %d-%d (copy it exactly, including indentation):\n", from+1, to)
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "%*d│%s\n", width, i+1, truncateLine(lines[i], 200))
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- write_file ----

type writeFile struct{}

func (writeFile) Name() string   { return "write_file" }
func (writeFile) ReadOnly() bool { return false }
func (writeFile) Def() llmDef {
	return def("write_file",
		"Create a file or completely replace its content. Creates parent folders. For small changes to an existing file use edit_file.",
		`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string","description":"the full file content"}},"required":["path","content"]}`)
}

type writeArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (writeFile) Targets(args json.RawMessage) []string {
	var a writeArgs
	_ = decodeArgs(args, &a)
	return []string{a.Path}
}

func planWrite(env *Env, a writeArgs) (abs string, st fileState, newText string, err error) {
	abs, err = env.Resolve(a.Path)
	if err != nil {
		return
	}
	st, err = loadFile(abs)
	if err != nil {
		err = fmt.Errorf("cannot write %s: %s", a.Path, humanErr(err))
		return
	}
	newText = strings.ReplaceAll(a.Content, "\r\n", "\n")
	return
}

func (writeFile) Preview(env *Env, raw json.RawMessage) (Preview, error) {
	var a writeArgs
	if err := decodeArgs(raw, &a); err != nil {
		return Preview{}, err
	}
	abs, st, newText, err := planWrite(env, a)
	if err != nil {
		return Preview{}, err
	}
	return makePreview(abs, !st.exists, st.content, newText), nil
}

func (writeFile) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a writeArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	abs, st, newText, err := planWrite(env, a)
	if err != nil {
		return errorf("%v", err)
	}
	if err := commit(env, abs, st.encode(newText), st.mode); err != nil {
		return errorf("could not write %s: %s", a.Path, humanErr(err))
	}
	rel := env.Rel(abs)
	n := len(diff.Lines(newText))
	if !st.exists {
		return Result{Output: fmt.Sprintf("Created %s (%d lines).", rel, n), Summary: fmt.Sprintf("%s created, %d lines", rel, n)}
	}
	ad, rm := diff.Stats(st.content, newText)
	out := fmt.Sprintf("Overwrote %s (%d lines, +%d -%d).", rel, n, ad, rm)
	if len(diff.Lines(st.content)) > 50 {
		out += " Note: for changes to an existing file, edit_file is safer and cheaper because it only sends the changed part."
	}
	return Result{Output: out, Summary: fmt.Sprintf("%s +%d -%d", rel, ad, rm)}
}
