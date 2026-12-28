package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
)

type llmDef = llm.ToolDef

func humanErr(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "no such file or directory"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// similarHint suggests existing names next to a path that was not found ("Did you mean ...").
func similarHint(env *Env, abs string) string {
	dir := filepath.Dir(abs)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	want := strings.ToLower(filepath.Base(abs))
	type cand struct {
		path  string
		score float64
	}
	var cs []cand
	for _, e := range entries {
		if s := dice(want, strings.ToLower(e.Name())); s >= 0.5 {
			p := env.Rel(filepath.Join(dir, e.Name()))
			if e.IsDir() {
				p += "/"
			}
			cs = append(cs, cand{p, s})
		}
	}
	if len(cs) == 0 {
		return ""
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].score > cs[j].score })
	var names []string
	for i, c := range cs {
		if i == 3 {
			break
		}
		names = append(names, c.path)
	}
	return ". Did you mean: " + strings.Join(names, ", ") + "?"
}

// dice is the Sørensen–Dice coefficient over character bigrams: 1 for identical strings, 0 for unrelated.
func dice(a, b string) float64 {
	if a == b {
		return 1
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) < 2 || len(rb) < 2 {
		return 0
	}
	counts := map[[2]rune]int{}
	for i := 0; i+1 < len(ra); i++ {
		counts[[2]rune{ra[i], ra[i+1]}]++
	}
	inter := 0
	for i := 0; i+1 < len(rb); i++ {
		k := [2]rune{rb[i], rb[i+1]}
		if counts[k] > 0 {
			counts[k]--
			inter++
		}
	}
	return 2 * float64(inter) / float64(len(ra)-1+len(rb)-1)
}
