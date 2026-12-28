package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
)

const (
	compactAt      = 0.70 // start compacting when the context is this full
	compactTarget  = 0.55 // summarise if stage 1 did not get below this
	charsPerToken  = 3.6
	stubMinBytes   = 1024
	protectUsers   = 6 // user turns that keep their tool results intact
	protectResults = 8 // most recent tool results that are always kept
	reserveTokens  = 4096
)

var errNothingToCompact = errors.New("nothing left to compact")

// budget is the number of tokens the history may use, leaving room for the reply.
func (a *Agent) budget() int {
	reserve := reserveTokens
	if a.cfg.Ctx/4 < reserve {
		reserve = a.cfg.Ctx / 4
	}
	return a.cfg.Ctx - reserve
}

func estimate(m llm.Message) int {
	n := len(m.Content) + len(m.Reasoning) + 16
	for _, c := range m.ToolCalls {
		n += len(c.Function.Name) + len(c.Function.Arguments) + 16
	}
	return int(float64(n) / charsPerToken)
}

func (a *Agent) fixedTokens() int {
	n := len(a.system)
	if b, err := json.Marshal(a.cfg.Tools.Defs()); err == nil {
		n += len(b)
	}
	return int(float64(n) / charsPerToken)
}

// ContextUsed estimates the tokens the next request will use: the server's last count plus an estimate
// for what was added since.
func (a *Agent) ContextUsed() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.usedLocked()
}

func (a *Agent) usedLocked() int {
	if a.lastLen > 0 && a.lastLen <= len(a.msgs) {
		n := a.lastUse
		for _, m := range a.msgs[a.lastLen:] {
			n += estimate(m)
		}
		return n
	}
	n := a.fixedTokens()
	for _, m := range a.msgs {
		n += estimate(m)
	}
	return n
}

// fit compacts the history when it is getting full.
func (a *Agent) fit(ctx context.Context) error {
	if float64(a.ContextUsed()) <= compactAt*float64(a.budget()) {
		return nil
	}
	a.mu.Lock()
	n := len(a.msgs)
	hold := n < a.noCompactUntil
	a.mu.Unlock()
	if hold {
		return nil // a recent attempt failed; do not hammer the model every step
	}
	if err := a.compact(ctx, false); err != nil && !errors.Is(err, errNothingToCompact) {
		a.mu.Lock()
		a.noCompactUntil = len(a.msgs) + 6
		a.mu.Unlock()
		a.ui.Notice(Warn, "Could not compact the conversation: "+err.Error())
	}
	return nil
}

// Compact shrinks the history on request (/compact): stubbing old tool output, then summarising.
func (a *Agent) Compact(ctx context.Context) error {
	err := a.compact(ctx, true)
	if errors.Is(err, errNothingToCompact) {
		a.ui.Notice(Info, "Nothing to compact yet.")
		return nil
	}
	return err
}

// compact runs stage 1 (replace old large tool results with one-line stubs) and, if the history is still
// above the target (or force is set), stage 2 (summarise the older half with the model).
func (a *Agent) compact(ctx context.Context, force bool) error {
	before := a.ContextUsed()
	stubbed := a.stubOldResults()
	changed := stubbed > 0
	if changed {
		a.invalidateUsage()
	}
	target := compactTarget * float64(a.budget())
	if !force && float64(a.ContextUsed()) <= target {
		if changed {
			a.ui.Notice(Info, fmt.Sprintf("Compacted the conversation: %d old tool results shortened (~%dk → ~%dk tokens).", stubbed, before/1000, a.ContextUsed()/1000))
			a.persist()
		}
		return nil
	}

	if err := a.summarizeOlder(ctx); err != nil {
		if changed {
			a.persist()
		}
		if errors.Is(err, errNothingToCompact) && changed {
			return nil
		}
		return err
	}
	a.invalidateUsage()
	a.persist()
	a.ui.Notice(Info, fmt.Sprintf("Compacted the conversation: earlier work was summarised (~%dk → ~%dk tokens). The next reply re-reads the history, so it may be slower.", before/1000, a.ContextUsed()/1000))
	return nil
}

func (a *Agent) invalidateUsage() {
	a.mu.Lock()
	a.lastUse, a.lastLen = 0, 0
	a.mu.Unlock()
}

func (a *Agent) persist() {
	if a.cfg.Session == nil {
		return
	}
	if err := a.cfg.Session.Reset(a.History()); err != nil {
		a.ui.Notice(Warn, "could not save the session: "+err.Error())
		a.cfg.Session = nil
	}
}

// stubOldResults replaces large tool results that are no longer recent with a one-line stub. It returns
// how many it changed.
func (a *Agent) stubOldResults() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	// everything before `cut` is old: before the Nth-last user message, and before the Mth-last tool result
	cutUsers, cutTools, users, results := 0, 0, 0, 0
	for i := len(a.msgs) - 1; i >= 0; i-- {
		switch a.msgs[i].Role {
		case "user":
			users++
			if users == protectUsers && cutUsers == 0 {
				cutUsers = i
			}
		case "tool":
			results++
			if results == protectResults && cutTools == 0 {
				cutTools = i
			}
		}
	}
	cut := cutUsers
	if cutTools > cut {
		cut = cutTools
	}

	calls := map[string]llm.ToolCall{}
	n := 0
	for i := 0; i < len(a.msgs); i++ {
		m := &a.msgs[i]
		for _, c := range m.ToolCalls {
			calls[c.ID] = c
		}
		if i >= cut || m.Role != "tool" || len(m.Content) < stubMinBytes || strings.HasPrefix(m.Content, "[") && strings.Contains(m.Content, "elided") {
			continue
		}
		c := calls[m.ToolCallID]
		desc := c.Function.Name
		if c.Function.Name != "" {
			desc = Summarize(c.Function.Name, json.RawMessage(c.Function.Arguments))
		}
		if desc == "" {
			desc = "tool result"
		}
		m.Content = fmt.Sprintf("[%s: %d bytes elided to save space; run the tool again if you need it]", desc, len(m.Content))
		n++
	}
	return n
}

const summarizerSystem = `You compress the earlier part of a coding-agent session into notes that let the agent carry on the work without the original messages. Write plain, concise notes with these headings:
Goal - what the user wants.
Done - what has been changed or created so far (file paths) and why.
Findings - facts learned about the code, errors seen, commands that worked or failed.
Decisions - choices made and constraints from the user.
Next - open to-dos and the next step.
Keep exact file paths, function names, command lines and error messages. No preamble, no apology.`

// summarizeOlder replaces the oldest half of the history (after the first message) with a summary.
func (a *Agent) summarizeOlder(ctx context.Context) error {
	a.mu.Lock()
	msgs := append([]llm.Message(nil), a.msgs...)
	a.mu.Unlock()
	if len(msgs) < 4 {
		return errNothingToCompact
	}
	rest := msgs[1:]

	total := 0
	for _, m := range rest {
		total += estimate(m)
	}
	k, acc := 0, 0
	for k < len(rest) && acc < total/2 {
		acc += estimate(rest[k])
		k++
	}
	// never split an assistant message from its tool results, and keep the last two messages
	for k < len(rest) && rest[k].Role == "tool" {
		k++
	}
	for k > len(rest)-2 {
		k--
		for k > 0 && rest[k].Role == "tool" {
			k--
		}
	}
	if k <= 0 {
		return errNothingToCompact
	}

	limit := int(float64(a.cfg.Ctx-reserveTokens-2048) * 2.8)
	if limit < 4000 {
		limit = 4000
	}
	transcript := renderTranscript(rest[:k], limit)
	req := llm.Request{
		Messages: []llm.Message{
			{Role: "system", Content: summarizerSystem},
			{Role: "user", Content: "Session so far:\n\n" + transcript + "\n\nWrite the notes now."},
		},
		Sampling:  llm.Sampling{Temperature: 0.4, TopP: 0.9, TopK: 20, PresencePenalty: 0.5},
		MaxTokens: 1600,
		Template:  map[string]any{"enable_thinking": false},
	}
	a.ui.Notice(Info, "Summarising the earlier part of the conversation to free up space…")
	resp, err := a.cfg.Client.Chat(ctx, req, llm.Handler{})
	if err != nil {
		return err
	}
	notes := strings.TrimSpace(resp.Message.Content)
	if notes == "" {
		return errors.New("the model returned empty notes")
	}

	out := make([]llm.Message, 0, len(msgs)-k)
	out = append(out, msgs[0], llm.Message{Role: "user", Content: "[Notes on the earlier part of this session, which was summarised to save space]\n" + notes})
	out = append(out, rest[k:]...)
	a.mu.Lock()
	a.msgs = out
	a.mu.Unlock()
	return nil
}

// renderTranscript turns messages into plain text, shortening long parts until it fits in limit characters.
func renderTranscript(msgs []llm.Message, limit int) string {
	for _, per := range []int{1500, 600, 250, 100} {
		var b strings.Builder
		for _, m := range msgs {
			switch m.Role {
			case "user":
				fmt.Fprintf(&b, "USER: %s\n", clip(m.Content, per*2))
			case "assistant":
				if t := strings.TrimSpace(m.Content); t != "" {
					fmt.Fprintf(&b, "ASSISTANT: %s\n", clip(t, per))
				}
				for _, c := range m.ToolCalls {
					fmt.Fprintf(&b, "CALL: %s\n", clip(Summarize(c.Function.Name, json.RawMessage(c.Function.Arguments)), 200))
				}
			case "tool":
				fmt.Fprintf(&b, "RESULT: %s\n", clip(m.Content, per/2))
			}
		}
		if b.Len() <= limit {
			return b.String()
		}
		if per == 100 {
			s := b.String()
			return s[len(s)-limit:] // keep the most recent part
		}
	}
	return ""
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 { // do not cut inside a UTF-8 sequence
		cut--
	}
	return s[:cut] + fmt.Sprintf(" [+%d chars]", len(s)-cut)
}

// RepairHistory makes a stored history valid again after a crash: every tool call gets exactly one result
// and results without a call are dropped.
func RepairHistory(in []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(in))
	for i := 0; i < len(in); i++ {
		m := in[i]
		switch m.Role {
		case "tool":
			continue // handled together with its assistant message
		case "assistant":
			out = append(out, m)
			if len(m.ToolCalls) == 0 {
				continue
			}
			have := map[string]llm.Message{}
			j := i + 1
			for ; j < len(in) && in[j].Role == "tool"; j++ {
				have[in[j].ToolCallID] = in[j]
			}
			for _, c := range m.ToolCalls {
				if r, ok := have[c.ID]; ok {
					out = append(out, r)
				} else {
					out = append(out, llm.Message{Role: "tool", ToolCallID: c.ID, Name: c.Function.Name, Content: "ERROR: this call was interrupted before it finished."})
				}
			}
			i = j - 1
		default:
			out = append(out, m)
		}
	}
	return out
}
