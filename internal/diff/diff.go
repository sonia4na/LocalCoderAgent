// Package diff produces compact unified diffs for showing edits to people and to the model.
package diff

import (
	"fmt"
	"strings"
)

type op struct {
	kind byte // ' ', '-', '+'
	text string
}

// Lines splits text into lines without terminators (a trailing newline does not add an empty line).
func Lines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// Stats returns the number of added and removed lines between two texts.
func Stats(oldText, newText string) (added, removed int) {
	for _, o := range compute(Lines(oldText), Lines(newText)) {
		switch o.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return
}

// Unified renders the change between two texts with the given number of context lines.
// It returns "" when the texts are equal. At most maxLines output lines are produced (0 = no limit).
func Unified(oldText, newText string, context, maxLines int) string {
	ops := compute(Lines(oldText), Lines(newText))
	changed := false
	for _, o := range ops {
		if o.kind != ' ' {
			changed = true
			break
		}
	}
	if !changed {
		return ""
	}
	// Mark which ops are within `context` of a change.
	keep := make([]bool, len(ops))
	for i, o := range ops {
		if o.kind == ' ' {
			continue
		}
		for j := max(0, i-context); j <= min(len(ops)-1, i+context); j++ {
			keep[j] = true
		}
	}
	var out []string
	oldNo, newNo := 1, 1
	i := 0
	for i < len(ops) {
		if !keep[i] {
			if ops[i].kind != '+' {
				oldNo++
			}
			if ops[i].kind != '-' {
				newNo++
			}
			i++
			continue
		}
		j := i
		oc, nc := 0, 0
		for j < len(ops) && keep[j] {
			if ops[j].kind != '+' {
				oc++
			}
			if ops[j].kind != '-' {
				nc++
			}
			j++
		}
		out = append(out, fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldNo, oc, newNo, nc))
		for k := i; k < j; k++ {
			out = append(out, string(ops[k].kind)+ops[k].text)
		}
		oldNo += oc
		newNo += nc
		i = j
	}
	if maxLines > 0 && len(out) > maxLines {
		extra := len(out) - maxLines
		out = append(out[:maxLines], fmt.Sprintf("... %d more diff lines", extra))
	}
	return strings.Join(out, "\n")
}

const maxCells = 4_000_000

// compute returns the edit script between a and b. Common prefix and suffix are trimmed first, so the
// quadratic core only sees the changed middle.
func compute(a, b []string) []op {
	p := 0
	for p < len(a) && p < len(b) && a[p] == b[p] {
		p++
	}
	s := 0
	for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
		s++
	}
	ma, mb := a[p:len(a)-s], b[p:len(b)-s]

	var ops []op
	for _, l := range a[:p] {
		ops = append(ops, op{' ', l})
	}
	switch {
	case len(ma) == 0:
		for _, l := range mb {
			ops = append(ops, op{'+', l})
		}
	case len(mb) == 0:
		for _, l := range ma {
			ops = append(ops, op{'-', l})
		}
	case len(ma)*len(mb) > maxCells:
		for _, l := range ma {
			ops = append(ops, op{'-', l})
		}
		for _, l := range mb {
			ops = append(ops, op{'+', l})
		}
	default:
		ops = append(ops, lcsOps(ma, mb)...)
	}
	for _, l := range a[len(a)-s:] {
		ops = append(ops, op{' ', l})
	}
	return ops
}

func lcsOps(a, b []string) []op {
	n, m := len(a), len(b)
	// dp[i][j] = LCS length of a[i:] and b[j:]
	dp := make([][]int32, n+1)
	for i := range dp {
		dp[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else {
				dp[i][j] = max(dp[i+1][j], dp[i][j+1])
			}
		}
	}
	var ops []op
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, op{' ', a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, op{'-', a[i]})
			i++
		default:
			ops = append(ops, op{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, op{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, op{'+', b[j]})
	}
	return ops
}
