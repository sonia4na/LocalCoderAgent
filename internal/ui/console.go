package ui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

// Options configures a Console.
type Options struct {
	Out   io.Writer // progress, tool lines, prompts
	Text  io.Writer // the model's answer; defaults to Out (print mode sends it to stdout and Out to stderr)
	Style Style
	In    *Input
	// Spinner draws a live "working" line; use it only on a terminal.
	Spinner bool
	// Quiet hides tool lines and notices (print mode without --verbose).
	Quiet bool
}

// Console renders the agent's events to a terminal. It implements agent.UI.
type Console struct {
	st    Style
	in    *Input
	quiet bool

	// ShowThinking prints the model's reasoning instead of a one-line summary.
	ShowThinking bool
	// Interrupt, when set, cancels the running turn (used if the user presses Ctrl+C at a prompt).
	Interrupt func()

	mu      sync.Mutex
	out     *tracker
	textW   io.Writer
	md      *mdStream
	spin    spinState
	think   thinkState
	shown   map[string]bool // calls whose diff was shown at the approval prompt
	stats   agent.Stats
	hasStat bool
	quit    chan struct{}
	once    sync.Once
}

type spinState struct {
	on    bool
	drawn bool
	label string
	since time.Time
}

type thinkState struct {
	on    bool
	start time.Time
	chars int
}

// tracker remembers whether the cursor is at the start of a line.
type tracker struct {
	w    io.Writer
	col0 bool
}

func (t *tracker) Write(p []byte) (int, error) {
	in := false
	for _, b := range p {
		switch {
		case in:
			if b >= '@' && b <= '~' && b != '[' {
				in = false
			}
		case b == 0x1b:
			in = true
		case b == '\n':
			t.col0 = true
		case b == '\r':
		default:
			t.col0 = false
		}
	}
	return t.w.Write(p)
}

// NewConsole creates a renderer.
func NewConsole(o Options) *Console {
	c := &Console{st: o.Style, in: o.In, quiet: o.Quiet, out: &tracker{w: o.Out, col0: true}, shown: map[string]bool{}, quit: make(chan struct{})}
	c.textW = c.out
	if o.Text != nil && o.Text != o.Out {
		c.textW = o.Text
	}
	if o.Style.On {
		c.md = newMD(c.textW, o.Style)
	}
	if o.Spinner {
		go c.spinLoop()
	}
	return c
}

// Close stops the spinner.
func (c *Console) Close() {
	c.once.Do(func() { close(c.quit) })
	c.mu.Lock()
	c.spinStop()
	c.mu.Unlock()
}

func (c *Console) spinLoop() {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-c.quit:
			return
		case <-t.C:
		}
		c.mu.Lock()
		if c.spin.on {
			c.spinDraw()
		}
		c.mu.Unlock()
	}
}

func (c *Console) spinDraw() {
	if c.out.col0 || c.spin.drawn {
		el := time.Since(c.spin.since).Seconds()
		line := fmt.Sprintf("  ◌ %s %.1fs", c.spin.label, el)
		io.WriteString(c.out, "\r"+c.st.Dim(line)+"\x1b[K")
		c.spin.drawn = true
	}
}

// spinStart shows a live status line until the next thing is printed.
func (c *Console) spinStart(label string) {
	if c.spin.on {
		c.spin.label = label
		return
	}
	c.spin = spinState{on: true, label: label, since: time.Now()}
}

// spinStop removes the status line. The caller holds c.mu.
func (c *Console) spinStop() {
	if c.spin.drawn {
		io.WriteString(c.out, "\r\x1b[K")
	}
	c.spin = spinState{}
}

// freshLine starts a new line unless the cursor is already at the start of one.
func (c *Console) freshLine() {
	if !c.out.col0 {
		io.WriteString(c.out, "\n")
	}
}

func (c *Console) print(format string, a ...any) {
	fmt.Fprintf(c.out, format, a...)
}

// BeginTurn is called when a request has been sent to the model.
func (c *Console) BeginTurn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hasStat = false
	c.think = thinkState{}
	c.spinStart("working…")
}

func (c *Console) Text(delta string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishThinking()
	c.spinStop()
	if c.md != nil {
		c.md.Write(delta)
		return
	}
	io.WriteString(c.textW, delta)
}

func (c *Console) Reasoning(delta string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.think.on {
		c.think = thinkState{on: true, start: time.Now()}
	}
	c.think.chars += len(delta)
	if c.ShowThinking {
		c.spinStop()
		io.WriteString(c.out, c.st.Dim(delta))
		return
	}
	c.spinStart("thinking…")
	c.spin.label = fmt.Sprintf("thinking… ~%d tok", c.think.chars/4)
}

func (c *Console) ReasoningDone(took time.Duration, approxTokens int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishThinkingWith(took, approxTokens)
}

func (c *Console) finishThinking() {
	if c.think.on {
		c.finishThinkingWith(time.Since(c.think.start), c.think.chars/4)
	}
}

func (c *Console) finishThinkingWith(took time.Duration, tokens int) {
	if !c.think.on {
		return
	}
	c.think.on = false
	c.spinStop()
	if c.ShowThinking {
		c.freshLine()
		return
	}
	if took >= time.Second && !c.quiet {
		c.freshLine()
		c.print("%s\n", c.st.Dim(fmt.Sprintf("  ✓ thought for %s · ~%d tok", humanSecs(took), tokens)))
	}
}

func humanSecs(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.0fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func (c *Console) ToolStart(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishThinking()
	c.flushText()
	if !c.quiet {
		c.spinStart("preparing " + name + "…")
	}
}

// flushText ends the assistant's streamed text so tool lines start on their own line.
func (c *Console) flushText() {
	if c.md != nil {
		c.md.Flush()
	}
	c.spinStop()
	c.freshLine()
}

func (c *Console) ToolRun(call agent.Call) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishThinking()
	c.flushText()
	if !c.quiet {
		c.spinStart(clip(call.Summary, 80))
	}
}

func (c *Console) ToolResult(call agent.Call, r tools.Result, took time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spinStop()
	if !c.quiet {
		c.freshLine()
		head := "  " + c.st.Cyan("⚙") + " " + call.Summary
		switch {
		case r.IsError:
			head += "  " + c.st.Red("✗ "+clip(oneLine(r.Summary, 100), 100))
		default:
			tail := r.Summary
			if took >= time.Second {
				if tail != "" {
					tail += " · "
				}
				tail += fmt.Sprintf("%.1fs", took.Seconds())
			}
			if tail != "" {
				head += "  " + c.st.Dim("→ "+tail)
			}
		}
		c.print("%s\n", head)
		c.details(call, r)
		c.spinStart("working…")
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return clip(s, max)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// details prints the part of a result worth reading: the diff of an edit, the tail of command output.
func (c *Console) details(call agent.Call, r tools.Result) {
	switch call.Name {
	case "edit_file", "write_file":
		if r.IsError || c.shown[call.ID] {
			return
		}
		var lines []string
		for _, l := range strings.Split(r.Output, "\n") {
			if l != "" && strings.ContainsRune("@+- ", rune(l[0])) {
				lines = append(lines, l)
			}
		}
		c.printDiff(lines, 14, "    ")
	case "run_command":
		body := r.Output
		if i := strings.LastIndex(body, "\n["); i >= 0 {
			body = body[:i]
		}
		lines := strings.Split(strings.TrimRight(body, "\r\n"), "\n")
		if r.IsError || len(lines) > 1 || (len(lines) == 1 && lines[0] != "(no output)") {
			limit := 6
			if r.IsError {
				limit = 12
			}
			if len(lines) > limit {
				c.print("%s\n", c.st.Dim(fmt.Sprintf("    … %d earlier lines", len(lines)-limit)))
				lines = lines[len(lines)-limit:]
			}
			for _, l := range lines {
				if l == "(no output)" {
					continue
				}
				c.print("%s\n", c.st.Dim("    "+clip(l, 160)))
			}
		}
	}
}

func (c *Console) printDiff(lines []string, limit int, indent string) {
	for i, l := range lines {
		if i >= limit {
			c.print("%s\n", c.st.Dim(fmt.Sprintf("%s… %d more diff lines", indent, len(lines)-limit)))
			return
		}
		l = clip(l, 160)
		switch {
		case strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ "):
			l = c.st.Bold(l)
		case strings.HasPrefix(l, "+"):
			l = c.st.Green(l)
		case strings.HasPrefix(l, "-"):
			l = c.st.Red(l)
		default:
			l = c.st.Dim(l)
		}
		c.print("%s%s\n", indent, l)
	}
}

func (c *Console) Notice(level int, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spinStop()
	c.freshLine()
	if level == agent.Warn {
		c.print("%s\n", c.st.Yellow("  ! "+msg))
		return
	}
	if !c.quiet {
		c.print("%s\n", c.st.Dim("  · "+msg))
	}
}

func (c *Console) Stats(s agent.Stats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats, c.hasStat = s, true
}

// LastStats returns the most recent statistics of the current turn.
func (c *Console) LastStats() (agent.Stats, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats, c.hasStat
}

func (c *Console) TurnEnd() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishThinking()
	c.flushText()
}

// Footer prints the dim status line under an answer. extra comes first (e.g. "3 files +24 −2").
func (c *Console) Footer(extra string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushText()
	if c.quiet {
		return
	}
	var parts []string
	if extra != "" {
		parts = append(parts, extra)
	}
	if c.hasStat {
		s := c.stats
		if s.CtxMax > 0 {
			parts = append(parts, fmt.Sprintf("ctx %s/%s", kfmt(s.CtxUsed), kfmt(s.CtxMax)))
		}
		if s.DecodeTPS > 0 {
			parts = append(parts, fmt.Sprintf("%.0f tok/s", s.DecodeTPS))
		}
		if s.Prompt > 2000 {
			parts = append(parts, fmt.Sprintf("cache hit %.0f%%", s.CacheHit*100))
		}
	}
	if len(parts) > 0 {
		c.print("%s\n", c.st.Dim("  ─ "+strings.Join(parts, " · ")+" ─"))
	}
}

func kfmt(n int) string {
	switch {
	case n < 1000:
		return fmt.Sprint(n)
	case n < 10000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%dk", (n+500)/1000)
}

// Say prints a line of ordinary program output (used by slash commands).
func (c *Console) Say(format string, a ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spinStop()
	c.freshLine()
	c.print(format+"\n", a...)
}

// Busy shows the live status line with label until the returned function is called.
func (c *Console) Busy(label string) (stop func()) {
	c.mu.Lock()
	c.spinStart(label)
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.spinStop()
		c.mu.Unlock()
	}
}

// Idle settles the display after a turn that ended abnormally (cancelled, failed): it removes the status
// line, finishes any half-printed answer and leaves the cursor at the start of a line.
func (c *Console) Idle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishThinking()
	c.flushText()
}

// ShowDiff prints unified-diff text with colours, indented, showing at most limit lines.
func (c *Console) ShowDiff(text string, limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spinStop()
	c.freshLine()
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		lines = append(lines, l)
	}
	c.printDiff(lines, limit, "  ")
}

// Style exposes the colour helper so commands can match the rest of the output.
func (c *Console) Style() Style { return c.st }

func (c *Console) Approve(ctx context.Context, a agent.Approval) agent.Decision {
	c.mu.Lock()
	c.finishThinking()
	c.flushText()
	c.shown[a.Call.ID] = a.Preview != nil
	c.print("  %s %s\n", c.st.Cyan("⚙"), c.st.Bold(a.Call.Summary))
	if a.Dangerous {
		c.print("%s\n", c.st.Red("  ⚠ This looks dangerous: "+a.Reason))
	} else if a.Reason != "" {
		c.print("%s\n", c.st.Dim("    "+a.Reason))
	}
	for _, p := range a.Outside {
		c.print("%s\n", c.st.Yellow("    outside the workspace: "+p))
	}
	if a.Preview != nil && a.Preview.Diff != "" {
		c.printDiff(strings.Split(strings.TrimRight(a.Preview.Diff, "\n"), "\n"), 40, "    ")
	}
	if a.Command != "" {
		for _, l := range strings.Split(a.Command, "\n") {
			c.print("    %s\n", c.st.Bold("$ "+clip(l, 200)))
		}
	}
	c.mu.Unlock()

	valid := "yn"
	opts := "[Y]es  "
	if a.Dangerous {
		opts = "[y]es  "
	}
	if a.CanAlways {
		valid += "a"
		opts += "[a]lways  "
	}
	if a.Command != "" {
		valid += "e"
		opts += "[e]dit  "
	}
	if a.Dangerous {
		opts += "[N]o"
	} else {
		opts += "[n]o"
	}
	c.mu.Lock()
	c.print("  Allow? %s ", c.st.Bold(opts))
	c.mu.Unlock()

	if c.in != nil {
		c.in.Running(false)
		defer c.in.Running(true)
	}
	var key rune = 'n'
	if c.in != nil {
		var err error
		if key, err = c.in.ReadChoice(valid); err != nil {
			key = 'n'
		}
	}
	if key == '\r' {
		key = 'y'
		if a.Dangerous {
			key = 'n'
		}
	}

	say := func(s string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.st.On {
			io.WriteString(c.out, "\r\x1b[K") // replace the question with the answer
			c.out.col0 = true
		} else {
			c.freshLine()
		}
		c.print("%s\n", c.st.Dim("  "+s))
	}
	switch key {
	case 'y':
		say("✓ allowed")
		return agent.Decision{Allow: true}
	case 'a':
		say("✓ allowed, and the same kind of action won't ask again this session")
		return agent.Decision{Allow: true, Always: true}
	case 'e':
		cmd, err := c.in.ReadLine("  edit › ", a.Command)
		if err != nil || strings.TrimSpace(cmd) == "" {
			say("✗ declined")
			return agent.Decision{Reason: "the user cancelled editing the command"}
		}
		say("✓ allowed (edited)")
		return agent.Decision{Allow: true, Command: strings.TrimSpace(cmd)}
	case 0x03:
		say("✗ interrupted")
		if c.Interrupt != nil {
			c.Interrupt()
		}
		return agent.Decision{Reason: "interrupted by the user"}
	}
	say("✗ declined")
	reason := ""
	if c.in != nil && c.in.TTY() && key == 'n' {
		reason, _ = c.in.ReadLine("  Tell the model what to do instead (Enter to skip): ", "")
	}
	return agent.Decision{Reason: strings.TrimSpace(reason)}
}
