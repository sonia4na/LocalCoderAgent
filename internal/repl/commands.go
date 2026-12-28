package repl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/perm"
	"github.com/sonia4na/LocalCoderAgent/internal/session"
	"github.com/sonia4na/LocalCoderAgent/internal/undo"
)

type command struct {
	name    string
	usage   string
	help    string
	run     func(r *REPL, ctx context.Context, arg string) (exit bool)
	choices func(r *REPL) []string // values for Tab completion of the argument
}

var commands []command

func init() {
	commands = []command{
		{name: "help", help: "show this list", run: cmdHelp},
		{name: "model", usage: "[id]", help: "show the installed models, or switch to one", run: cmdModel,
			choices: func(r *REPL) []string {
				var ids []string
				if r.Backend != nil {
					for _, m := range r.Backend.Models() {
						ids = append(ids, m.ID)
					}
				}
				return ids
			}},
		{name: "effort", usage: "[off|low|high|xhigh]", help: "how long the model thinks before answering", run: cmdEffort,
			choices: func(*REPL) []string { return []string{"off", "low", "high", "xhigh"} }},
		{name: "mode", usage: "[ask|edit|yolo]", help: "what the agent may do without asking", run: cmdMode,
			choices: func(*REPL) []string { return []string{"ask", "edit", "yolo"} }},
		{name: "undo", help: "revert the files the agent changed in its last turn", run: cmdUndo},
		{name: "diff", help: "show what the agent changed in its last turn", run: cmdDiff},
		{name: "compact", help: "shrink the conversation to free up context", run: cmdCompact},
		{name: "clear", help: "start a fresh conversation", run: cmdClear},
		{name: "think", help: "show or hide the model's reasoning", run: cmdThink},
		{name: "todo", help: "show the agent's checklist", run: cmdTodo},
		{name: "init", help: "have the agent write an AGENTS.md describing this project", run: cmdInit},
		{name: "tokens", help: "how full the context window is", run: cmdTokens},
		{name: "save", usage: "[file]", help: "write this conversation to a markdown file", run: cmdSave},
		{name: "resume", usage: "[n]", help: "continue an earlier conversation from this folder", run: cmdResume},
		{name: "exit", help: "leave (Ctrl+D works too)", run: func(*REPL, context.Context, string) bool { return true }},
	}
}

// lookup finds a command by name or by an unambiguous prefix.
func lookup(name string) *command {
	name = strings.ToLower(name)
	if name == "quit" || name == "q" {
		name = "exit"
	}
	if name == "?" {
		name = "help"
	}
	var hit *command
	for i := range commands {
		if commands[i].name == name {
			return &commands[i]
		}
		if name != "" && strings.HasPrefix(commands[i].name, name) {
			if hit != nil {
				return nil
			}
			hit = &commands[i]
		}
	}
	return hit
}

// nearest suggests the command a typo most likely meant.
func nearest(name string) string {
	best, bestD := "", 3
	for _, c := range commands {
		if d := editDistance(name, c.name); d < bestD {
			best, bestD = c.name, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

func (r *REPL) command(ctx context.Context, line string) bool {
	name, arg, _ := strings.Cut(line, " ")
	name = strings.ToLower(strings.TrimPrefix(name, "/"))
	arg = strings.TrimSpace(arg)
	c := lookup(name)
	if c == nil {
		msg := "  Unknown command /" + name + "."
		if s := nearest(name); s != "" {
			msg += " Did you mean /" + s + "?"
		} else {
			msg += " /help lists the commands."
		}
		r.say(r.Con.Style().Yellow(msg))
		return false
	}
	return c.run(r, ctx, arg)
}

func cmdHelp(r *REPL, _ context.Context, _ string) bool {
	st := r.Con.Style()
	r.say(st.Bold("Commands"))
	for _, c := range commands {
		r.say(fmt.Sprintf("  %-26s %s", strings.TrimSpace("/"+c.name+" "+c.usage), c.help))
	}
	r.say("")
	r.say(st.Bold("Shortcuts"))
	r.say("  @path       attach a file to your message (Tab completes names)")
	r.say("  !command    run a command yourself; the model sees the output with your next message")
	r.say("  Alt+Enter   new line in a message (or end a line with \\)")
	r.say("  Up / Down   earlier messages · Ctrl+C stops a reply · Ctrl+D exits")
	r.say("")
	return false
}

func cmdModel(r *REPL, ctx context.Context, arg string) bool {
	st := r.Con.Style()
	if r.Backend == nil {
		r.say(st.Dim("  Model switching is not available in this session."))
		return false
	}
	models := r.Backend.Models()
	if arg == "" {
		if len(models) == 0 {
			r.say(st.Dim("  No models installed. Run `lca models` to see what fits this computer."))
			return false
		}
		for _, m := range models {
			mark := "  "
			if m.Active {
				mark = st.Green("● ")
			}
			line := fmt.Sprintf("  %s%-22s %s", mark, m.ID, m.Label)
			if m.Note != "" {
				line += st.Dim("  " + m.Note)
			}
			r.say(line)
		}
		r.say(st.Dim("  Switch with /model <id>. The conversation carries over."))
		return false
	}
	var target *ModelEntry
	resolved, ok := catalog.Find(arg)
	for i := range models {
		if strings.EqualFold(models[i].ID, arg) || (ok && models[i].ID == resolved.ID) {
			target = &models[i]
			break
		}
	}
	if target == nil {
		r.say(st.Yellow("  No installed model called " + arg + ". /model lists them; `lca pull <id>` downloads more."))
		return false
	}
	if target.Active {
		r.say(st.Dim("  " + target.ID + " is already in use."))
		return false
	}
	var eng Engine
	var err error
	r.running(ctx, func(tctx context.Context) {
		stop := r.Con.Busy("loading " + target.ID + "…")
		defer stop()
		eng, err = r.Backend.Switch(tctx, target.ID)
	})
	r.Con.Idle()
	// A failed switch may hand back the previous model, restarted on a new port.
	if eng.Client != nil {
		r.Agent.SetEngine(eng.Client, eng.Ctx)
		r.Label, r.Ctx = eng.Label, eng.Ctx
	}
	if err != nil {
		r.say(st.Red("  ✗ Could not switch: " + err.Error()))
		return false
	}
	r.say(st.Green("  ✓ Now using "+eng.Label) + st.Dim(fmt.Sprintf(" · ctx %s. The next reply re-reads the conversation, so it starts slower.", kfmt(eng.Ctx))))
	return false
}

var effortHelp = map[string]string{
	"off":   "no thinking: fastest, best for small edits and questions",
	"low":   "a little thinking",
	"high":  "the default: thinks first, best for debugging and design",
	"xhigh": "thinks the longest: slow, for the hardest problems",
}

func cmdEffort(r *REPL, _ context.Context, arg string) bool {
	st := r.Con.Style()
	if arg == "" {
		cur := r.Agent.Effort()
		r.say(fmt.Sprintf("  Reasoning effort: %s", st.Bold(cur)) + st.Dim(" ("+effortHelp[cur]+")"))
		r.say(st.Dim("  Change it with /effort off | low | high | xhigh"))
		return false
	}
	if _, ok := effortHelp[strings.ToLower(arg)]; !ok {
		r.say(st.Yellow("  Use /effort off, low, high or xhigh."))
		return false
	}
	r.Agent.SetEffort(arg)
	cur := r.Agent.Effort()
	r.say(fmt.Sprintf("  Reasoning effort: %s", st.Bold(cur)) + st.Dim(" ("+effortHelp[cur]+")"))
	return false
}

var modeHelp = map[perm.Mode]string{
	perm.ModeAsk:  "asks before every edit and command (safest)",
	perm.ModeEdit: "edits files in this folder freely, asks before running commands",
	perm.ModeYolo: "edits and runs commands without asking (risky commands still ask)",
}

func cmdMode(r *REPL, _ context.Context, arg string) bool {
	st := r.Con.Style()
	if arg == "" {
		cur := r.Policy.Mode()
		r.say(fmt.Sprintf("  Mode: %s", st.Bold(string(cur))) + st.Dim(" — "+modeHelp[cur]))
		r.say(st.Dim("  Change it with /mode ask | edit | yolo"))
		return false
	}
	m, ok := perm.ParseMode(arg)
	if !ok {
		r.say(st.Yellow("  Use /mode ask, edit or yolo."))
		return false
	}
	r.Policy.SetMode(m)
	r.say(fmt.Sprintf("  Mode: %s", st.Bold(string(m))) + st.Dim(" — "+modeHelp[m]))
	return false
}

func cmdUndo(r *REPL, _ context.Context, _ string) bool {
	st := r.Con.Style()
	if r.Undo == nil {
		r.say(st.Dim("  Undo is not available in this session."))
		return false
	}
	res, err := r.Undo.Undo()
	var conflict *undo.ConflictError
	switch {
	case errors.Is(err, undo.ErrNothing):
		r.say(st.Dim("  Nothing to undo: the agent has not changed any files yet."))
	case errors.As(err, &conflict):
		r.say(st.Yellow("  Nothing was undone: these files were edited after the agent wrote them:"))
		for _, f := range conflict.Files {
			r.say("    " + r.Env.Rel(f))
		}
		r.say(st.Dim("  /diff shows the agent's changes. Revert those files by hand, or ask the agent to."))
	case err != nil:
		r.say(st.Red("  ✗ " + err.Error()))
	default:
		r.say(st.Green("  ✓ Undid ") + fmt.Sprintf("“%s”", res.Label))
		var told []string
		for _, f := range res.Restored {
			r.say(st.Dim("    restored " + r.Env.Rel(f)))
			told = append(told, "restored "+r.Env.Rel(f))
		}
		for _, f := range res.Removed {
			r.say(st.Dim("    removed  " + r.Env.Rel(f)))
			told = append(told, "removed "+r.Env.Rel(f))
		}
		r.Agent.Note("The user reverted your last changes with /undo (" + strings.Join(told, ", ") + "). Those edits are no longer on disk.")
	}
	return false
}

func cmdDiff(r *REPL, _ context.Context, _ string) bool {
	st := r.Con.Style()
	if r.Undo == nil {
		r.say(st.Dim("  Not available in this session."))
		return false
	}
	d := r.Undo.Diff(r.Env.Rel, 400)
	if strings.TrimSpace(d) == "" {
		r.say(st.Dim("  The agent has not changed any files yet."))
		return false
	}
	if sum, ok := r.Undo.Last(); ok {
		r.say(st.Dim(fmt.Sprintf("  Last change: “%s” — %d file%s +%d −%d", sum.Label, len(sum.Files), plural(len(sum.Files)), sum.Added, sum.Removed)))
	}
	r.Con.ShowDiff(d, 400)
	return false
}

func cmdCompact(r *REPL, ctx context.Context, _ string) bool {
	st := r.Con.Style()
	before := r.Agent.ContextUsed()
	if len(r.Agent.History()) == 0 {
		r.say(st.Dim("  The conversation is empty."))
		return false
	}
	var err error
	r.running(ctx, func(tctx context.Context) {
		if err = r.ensureEngine(tctx); err != nil {
			return
		}
		stop := r.Con.Busy("compacting the conversation…")
		defer stop()
		err = r.Agent.Compact(tctx)
	})
	r.Con.Idle()
	if err != nil {
		r.say(st.Yellow("  Could not compact: " + err.Error()))
		return false
	}
	r.say(st.Green("  ✓ Compacted") + st.Dim(fmt.Sprintf(" · context %s → %s of %s", kfmt(before), kfmt(r.Agent.ContextUsed()), kfmt(r.Agent.Ctx()))))
	return false
}

func (r *REPL) newSession() {
	var s = r.Session
	if r.Store != nil {
		ns, err := r.Store.Create(r.Label, r.Env.Root)
		if err != nil {
			r.say(r.Con.Style().Yellow("  ! Could not start a new session file: " + err.Error()))
			ns = nil
		}
		if r.Session != nil {
			_ = r.Session.Close()
		}
		s = ns
	}
	r.Session = s
	r.Agent.Reset(s)
}

func cmdClear(r *REPL, _ context.Context, _ string) bool {
	r.newSession()
	r.say(r.Con.Style().Dim("  Started a fresh conversation. /resume brings the old one back."))
	return false
}

func cmdThink(r *REPL, _ context.Context, _ string) bool {
	r.Con.ShowThinking = !r.Con.ShowThinking
	if r.Con.ShowThinking {
		r.say(r.Con.Style().Dim("  The model's reasoning will be shown. /think again hides it."))
	} else {
		r.say(r.Con.Style().Dim("  The model's reasoning will be summarised in one line."))
	}
	return false
}

func cmdTodo(r *REPL, _ context.Context, _ string) bool {
	st := r.Con.Style()
	items := r.Env.Todos.Items()
	if len(items) == 0 {
		r.say(st.Dim("  No checklist yet. The agent makes one for multi-step tasks."))
		return false
	}
	for _, it := range items {
		mark := "☐"
		switch it.Status {
		case "done":
			mark = st.Green("☑")
		case "in_progress":
			mark = st.Yellow("◐")
		}
		r.say("  " + mark + " " + it.Text)
	}
	return false
}

const initPrompt = "Look through this project (README, build files, tests, the main folders) and write a concise AGENTS.md in the project root for a coding assistant: how to build, test and run it; how the code is laid out; and the conventions to follow. Keep it under 60 lines and state only what you verified by reading files. If AGENTS.md already exists, improve it instead of replacing it."

func cmdInit(r *REPL, ctx context.Context, _ string) bool {
	r.send(ctx, initPrompt)
	return false
}

func cmdTokens(r *REPL, _ context.Context, _ string) bool {
	st := r.Con.Style()
	used, total := r.Agent.ContextUsed(), r.Agent.Ctx()
	pct := 0
	if total > 0 {
		pct = used * 100 / total
	}
	r.say(fmt.Sprintf("  Context: %d of %d tokens (%d%%) · %d messages", used, total, pct, len(r.Agent.History())))
	r.say(st.Dim("  Old tool output is trimmed automatically when it fills up; /compact summarises the rest, /clear starts over."))
	return false
}

func cmdSave(r *REPL, _ context.Context, arg string) bool {
	st := r.Con.Style()
	msgs := r.Agent.History()
	if len(msgs) == 0 {
		r.say(st.Dim("  Nothing to save yet."))
		return false
	}
	path := arg
	if path == "" {
		id := time.Now().Format("20060102-150405")
		if r.Session != nil {
			id = r.Session.Meta.ID
		}
		path = "lca-" + id + ".md"
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Env.Root, path)
	}
	if err := os.WriteFile(path, []byte(transcript(msgs)), 0o644); err != nil {
		r.say(st.Red("  ✗ " + err.Error()))
		return false
	}
	r.say(st.Green("  ✓ Saved ") + r.Env.Rel(path))
	return false
}

// transcript renders a conversation as markdown.
func transcript(msgs []llm.Message) string {
	var sb strings.Builder
	sb.WriteString("# LocalCoderAgent conversation\n")
	for _, m := range msgs {
		switch m.Role {
		case "user":
			sb.WriteString("\n## You\n\n" + userRequest(m.Content) + "\n")
		case "assistant":
			sb.WriteString("\n## Assistant\n\n")
			if t := strings.TrimSpace(m.Content); t != "" {
				sb.WriteString(t + "\n")
			}
			for _, c := range m.ToolCalls {
				sb.WriteString(fmt.Sprintf("\n- `%s` %s\n", c.Function.Name, clip(strings.Join(strings.Fields(c.Function.Arguments), " "), 200)))
			}
		case "tool":
			lines := strings.Split(strings.TrimRight(m.Content, "\n"), "\n")
			extra := ""
			if len(lines) > 12 {
				extra = fmt.Sprintf("\n… %d more lines", len(lines)-12)
				lines = lines[:12]
			}
			sb.WriteString("\n```\n" + strings.Join(lines, "\n") + extra + "\n```\n")
		}
	}
	return sb.String()
}

func cmdResume(r *REPL, _ context.Context, arg string) bool {
	st := r.Con.Style()
	if r.Store == nil {
		r.say(st.Dim("  Sessions are not stored in this run."))
		return false
	}
	var list = r.Store.List()
	cur := ""
	if r.Session != nil {
		cur = r.Session.Meta.ID
	}
	list = filterSessions(list, cur)
	if len(list) == 0 {
		r.say(st.Dim("  No earlier conversations in this folder."))
		return false
	}
	if len(list) > 10 {
		list = list[:10]
	}
	pick := -1
	if n, err := strconv.Atoi(arg); err == nil && n >= 1 && n <= len(list) {
		pick = n - 1
	}
	if arg != "" && pick < 0 {
		for i, s := range list {
			if s.ID == arg {
				pick = i
			}
		}
		if pick < 0 {
			r.say(st.Yellow("  No such conversation. /resume lists them."))
			return false
		}
	}
	if pick < 0 {
		for i, s := range list {
			r.say(fmt.Sprintf("  %2d  %s  %s", i+1, st.Dim(s.Updated.Format("Jan 02 15:04")), s.Title))
		}
		ans, err := r.In.ReadLine(st.Dim("  Resume which? (number, Enter cancels) "), "")
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(ans))
		if err != nil || n < 1 || n > len(list) {
			return false
		}
		pick = n - 1
	}
	s, msgs, err := r.Store.Open(list[pick].ID)
	if err != nil {
		r.say(st.Red("  ✗ " + err.Error()))
		return false
	}
	if r.Session != nil {
		_ = r.Session.Close()
	}
	r.Session = s
	r.Agent.Load(s, msgs)
	r.recap(msgs)
	return false
}

func filterSessions(l []session.Info, skip string) []session.Info {
	var out []session.Info
	for _, s := range l {
		if s.ID != skip {
			out = append(out, s)
		}
	}
	return out
}
