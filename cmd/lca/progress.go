package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/dl"
)

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// progressPrinter renders one self-updating line on a terminal, or sparse lines when piped.
type progressPrinter struct {
	w     io.Writer
	tty   bool
	last  time.Time
	label string
	width int
}

func newProgress(w io.Writer, f *os.File) *progressPrinter {
	return &progressPrinter{w: w, tty: isTerminal(f)}
}

func humanBytes(n int64) string {
	const k = 1024.0
	f := float64(n)
	switch {
	case f >= k*k*k:
		return fmt.Sprintf("%.1f GiB", f/(k*k*k))
	case f >= k*k:
		return fmt.Sprintf("%.0f MiB", f/(k*k))
	default:
		return fmt.Sprintf("%.0f KiB", f/k)
	}
}

func humanDuration(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d <= 0:
		return "--"
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func (p *progressPrinter) bytes(label string, pr dl.Progress) {
	interval := time.Second
	if !p.tty {
		interval = 15 * time.Second
	}
	done := pr.Total > 0 && pr.Done >= pr.Total
	if !done && time.Since(p.last) < interval {
		return
	}
	p.last = time.Now()
	pct := 0
	if pr.Total > 0 {
		pct = int(float64(pr.Done) / float64(pr.Total) * 100)
	}
	line := fmt.Sprintf("  %s  %3d%%  %s / %s  %.1f MB/s  ETA %s", label, pct, humanBytes(pr.Done), humanBytes(pr.Total), pr.Rate/1e6, humanDuration(pr.ETA()))
	if p.tty {
		pad := ""
		if n := p.width - len(line); n > 0 {
			pad = strings.Repeat(" ", n)
		}
		p.width = len(line)
		fmt.Fprint(p.w, "\r"+line+pad)
		if done {
			fmt.Fprintln(p.w)
		}
		return
	}
	fmt.Fprintln(p.w, line)
}

// status prints a normal line, first ending any in-place progress line.
func (p *progressPrinter) status(msg string) {
	if p.tty && p.width > 0 {
		fmt.Fprintln(p.w)
		p.width = 0
	}
	fmt.Fprintln(p.w, msg)
}
