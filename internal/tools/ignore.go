package tools

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// globToRegexp converts a glob (supporting *, **, ?, [...] and \ escapes) to an anchored regular expression
// over slash-separated paths. An unanchored pattern may match at any depth.
func globToRegexp(pat string, anchored bool) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	r := []rune(pat)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch c {
		case '*':
			if i+1 < len(r) && r[i+1] == '*' {
				j := i + 2
				atStart := i == 0 || r[i-1] == '/'
				switch {
				case atStart && j < len(r) && r[j] == '/':
					b.WriteString("(?:.*/)?")
					i = j
				case atStart && j >= len(r):
					b.WriteString(".*")
					i = j - 1
				default:
					b.WriteString(".*")
					i = j - 1
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := i + 1
			if j < len(r) && (r[j] == '!' || r[j] == '^') {
				j++
			}
			if j < len(r) && r[j] == ']' {
				j++
			}
			for j < len(r) && r[j] != ']' {
				j++
			}
			if j >= len(r) {
				b.WriteString(`\[`)
				continue
			}
			class := string(r[i+1 : j])
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i = j
		case '\\':
			if i+1 < len(r) {
				i++
				b.WriteString(regexp.QuoteMeta(string(r[i])))
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// expandBraces expands one level of {a,b} alternation: "*.{go,mod}" -> ["*.go", "*.mod"].
func expandBraces(p string) []string {
	i := strings.IndexByte(p, '{')
	if i < 0 {
		return []string{p}
	}
	j := strings.IndexByte(p[i:], '}')
	if j < 0 {
		return []string{p}
	}
	j += i
	var out []string
	for _, alt := range strings.Split(p[i+1:j], ",") {
		out = append(out, expandBraces(p[:i]+alt+p[j+1:])...)
	}
	return out
}

// globMatcher matches slash-separated relative paths against a glob. A pattern without "/" matches
// the final name at any depth (like *.go); a pattern with "/" is matched from the search root.
type globMatcher struct{ res []*regexp.Regexp }

func newGlob(pattern string) (*globMatcher, error) {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	pattern = strings.TrimPrefix(pattern, "./")
	g := &globMatcher{}
	for _, p := range expandBraces(pattern) {
		re, err := globToRegexp(p, strings.Contains(p, "/"))
		if err != nil {
			return nil, err
		}
		g.res = append(g.res, re)
	}
	return g, nil
}

func (g *globMatcher) match(rel string) bool {
	for _, re := range g.res {
		if re.MatchString(rel) {
			return true
		}
	}
	return false
}

type ignoreRule struct {
	re      *regexp.Regexp
	negate  bool
	dirOnly bool
}

type ignoreFile struct {
	base  string // slash path of the directory holding the file, relative to the walk root ("" = root)
	rules []ignoreRule
}

func parseIgnore(data, base string) *ignoreFile {
	f := &ignoreFile{base: base}
	for _, line := range strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n") {
		// Trailing spaces are ignored unless escaped.
		for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, `\ `) {
			line = strings.TrimSuffix(line, " ")
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var rule ignoreRule
		if strings.HasPrefix(line, "!") {
			rule.negate = true
			line = line[1:]
		} else if strings.HasPrefix(line, `\!`) || strings.HasPrefix(line, `\#`) {
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if line == "" {
			continue
		}
		anchored := strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		re, err := globToRegexp(line, anchored)
		if err != nil {
			continue
		}
		rule.re = re
		f.rules = append(f.rules, rule)
	}
	return f
}

// alwaysSkip are never walked: version-control internals and dependency caches that are never what a
// coding question is about. A path given explicitly to a tool is still readable.
var alwaysSkip = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, "__pycache__": true, ".venv": true,
	"venv": true, ".mypy_cache": true, ".pytest_cache": true, ".gradle": true, ".idea": true,
}

type walkOpts struct {
	MaxDepth   int  // 0 = unlimited; 1 = only the direct children of the base
	MaxVisited int  // safety cap on directory entries examined
	SkipHidden bool // skip dot-files and dot-folders
	ByName     bool // plain name order instead of folders first
}

type walkEntry struct {
	Rel   string // slash path relative to the walk base
	Abs   string
	Dir   bool
	Depth int // 1 for direct children
	Info  fs.FileInfo
}

// walk visits the tree under base in a stable order, honouring .gitignore files, including those in the
// directories between root and base. visit may return filepath.SkipDir to prune a directory.
// The bool result is true when the visit cap was hit.
func walk(ctx context.Context, root, base string, o walkOpts, visit func(walkEntry) error) (truncated bool, err error) {
	if o.MaxVisited == 0 {
		o.MaxVisited = 200_000
	}
	if !Within(root, base) {
		root = base
	}
	baseRel := relSlash(root, base)
	if baseRel == "." {
		baseRel = ""
	}
	var initial []*ignoreFile
	if baseRel != "" {
		cur, rel := root, ""
		for _, comp := range strings.Split(baseRel, "/") {
			if data, rerr := os.ReadFile(filepath.Join(cur, ".gitignore")); rerr == nil {
				initial = append(initial, parseIgnore(string(data), rel))
			}
			cur = filepath.Join(cur, comp)
			if rel == "" {
				rel = comp
			} else {
				rel += "/" + comp
			}
		}
	}
	visited := 0
	var rec func(dir, rel string, depth int, stack []*ignoreFile) error
	rec = func(dir, rel string, depth int, stack []*ignoreFile) error {
		if data, rerr := os.ReadFile(filepath.Join(dir, ".gitignore")); rerr == nil {
			stack = append(stack[:len(stack):len(stack)], parseIgnore(string(data), rel))
		}
		entries, rerr := os.ReadDir(dir)
		if rerr != nil {
			return nil
		}
		sort.Slice(entries, func(i, j int) bool {
			if !o.ByName {
				di, dj := entries[i].IsDir(), entries[j].IsDir()
				if di != dj {
					return di
				}
			}
			return entries[i].Name() < entries[j].Name()
		})
		for _, de := range entries {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if visited++; visited > o.MaxVisited {
				truncated = true
				return nil
			}
			name := de.Name()
			if alwaysSkip[name] || (o.SkipHidden && strings.HasPrefix(name, ".") && name != ".github") {
				continue
			}
			// Never follow symlinks or junctions: they can lead out of the workspace or loop.
			if de.Type()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
				continue
			}
			erel := name
			if rel != "" {
				erel = rel + "/" + name
			}
			isDir := de.IsDir()
			if isIgnored(stack, erel, isDir) {
				continue
			}
			info, ierr := de.Info()
			if ierr != nil {
				continue
			}
			shown := erel
			if baseRel != "" {
				shown = strings.TrimPrefix(erel, baseRel+"/")
			}
			e := walkEntry{Rel: shown, Abs: filepath.Join(dir, name), Dir: isDir, Depth: depth, Info: info}
			if verr := visit(e); verr != nil {
				if verr == filepath.SkipDir {
					continue
				}
				return verr
			}
			if isDir && (o.MaxDepth == 0 || depth < o.MaxDepth) {
				if rerr := rec(e.Abs, erel, depth+1, stack); rerr != nil {
					return rerr
				}
				if truncated {
					return nil
				}
			}
		}
		return nil
	}
	err = rec(base, baseRel, 1, initial)
	return truncated, err
}

func isIgnored(stack []*ignoreFile, rel string, isDir bool) bool {
	ignored := false
	for _, f := range stack {
		sub := rel
		if f.base != "" {
			if !strings.HasPrefix(rel, f.base+"/") {
				continue
			}
			sub = rel[len(f.base)+1:]
		}
		for _, r := range f.rules {
			if r.dirOnly && !isDir {
				continue
			}
			if r.re.MatchString(sub) {
				ignored = !r.negate
			}
		}
	}
	return ignored
}

// relSlash returns a slash path of abs relative to base.
func relSlash(base, abs string) string {
	rel, err := filepath.Rel(base, abs)
	if err != nil {
		return path.Clean(filepath.ToSlash(abs))
	}
	return filepath.ToSlash(rel)
}
