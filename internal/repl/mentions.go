package repl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

const (
	maxInline   = 32 << 10 // larger files are left for read_file
	maxMentions = 6
)

var mentionRE = regexp.MustCompile(`(^|\s)@(\S+)`)

// expandMentions inlines the files named with @path so the model does not need a tool call to see them.
// It returns the text to send and the workspace paths that were mentioned.
func expandMentions(env *tools.Env, line string) (string, []string) {
	var attach strings.Builder
	var names []string
	seen := map[string]bool{}
	for _, m := range mentionRE.FindAllStringSubmatch(line, -1) {
		if len(names) >= maxMentions {
			break
		}
		for _, cand := range mentionCandidates(m[2]) {
			abs, err := env.Resolve(cand)
			if err != nil {
				continue
			}
			st, err := os.Stat(abs)
			if err != nil {
				continue
			}
			rel := env.Rel(abs)
			if seen[rel] {
				break
			}
			seen[rel] = true
			switch {
			case st.IsDir():
				fmt.Fprintf(&attach, "\n[@%s is a folder; use list_dir to look inside.]", rel)
			case st.Size() > maxInline:
				fmt.Fprintf(&attach, "\n[@%s is %d KB, too big to attach; use read_file with a line range.]", rel, st.Size()/1024)
			default:
				b, err := os.ReadFile(abs)
				if err != nil || looksBinary(b) {
					continue
				}
				fmt.Fprintf(&attach, "\n<file path=\"%s\">\n%s\n</file>", rel, strings.TrimRight(string(b), "\r\n"))
			}
			names = append(names, rel)
			break
		}
	}
	if attach.Len() == 0 {
		return line, nil
	}
	return line + "\n\nAttached by the user:" + attach.String(), names
}

// mentionCandidates lists the readings of a mention: as written, and without punctuation that ended the sentence.
func mentionCandidates(raw string) []string {
	out := []string{raw}
	if t := strings.TrimRight(raw, ".,;:!?)\"'`"); t != raw && t != "" {
		out = append(out, t)
	}
	return out
}

func looksBinary(b []byte) bool {
	if len(b) > 8192 {
		b = b[:8192]
	}
	for _, c := range b {
		if c == 0 {
			return true
		}
	}
	return false
}

// complete is the Tab completion for the prompt: /commands, their arguments, and @paths.
func (r *REPL) complete(buf []rune, cur int) (int, []string) {
	start := cur
	for start > 0 && !unicode.IsSpace(buf[start-1]) {
		start--
	}
	word := string(buf[start:cur])
	head := strings.Fields(string(buf[:start]))
	switch {
	case start == 0 && strings.HasPrefix(word, "/"):
		var out []string
		for _, c := range commands {
			if strings.HasPrefix("/"+c.name, strings.ToLower(word)) {
				out = append(out, "/"+c.name)
			}
		}
		return start, out
	case strings.HasPrefix(word, "@"):
		return start, r.completePath(word)
	case len(head) == 1 && strings.HasPrefix(head[0], "/"):
		c := lookup(head[0][1:])
		if c == nil || c.choices == nil {
			return start, nil
		}
		var out []string
		for _, ch := range c.choices(r) {
			if strings.HasPrefix(strings.ToLower(ch), strings.ToLower(word)) {
				out = append(out, ch)
			}
		}
		return start, out
	}
	return start, nil
}

var noisyDirs = map[string]bool{".git": true, "node_modules": true, "__pycache__": true, ".venv": true}

// completePath completes "@dir/na" to the entries of dir that start with "na".
func (r *REPL) completePath(word string) []string {
	p := strings.TrimPrefix(word, "@")
	dir, base := "", p
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		dir, base = p[:i+1], p[i+1:]
	}
	abs, err := r.Env.Resolve(dir)
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if noisyDirs[name] || (strings.HasPrefix(name, ".") && !strings.HasPrefix(base, ".")) {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(name), strings.ToLower(base)) {
			continue
		}
		isDir := e.IsDir()
		if !isDir && e.Type()&os.ModeSymlink != 0 {
			if st, err := os.Stat(filepath.Join(abs, name)); err == nil && st.IsDir() {
				isDir = true
			}
		}
		if isDir {
			name += "/"
		}
		out = append(out, "@"+dir+name)
	}
	sort.Strings(out)
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}

// runShell runs a command for the user (the "!command" shortcut): no approval, since the user typed it.
func (r *REPL) runShell(ctx context.Context, command string) tools.Result {
	tool, _ := r.Tools.Get("run_command")
	args := fmt.Sprintf(`{"command":%s}`, jsonString(command))
	return tool.Run(ctx, r.Env, []byte(args))
}
