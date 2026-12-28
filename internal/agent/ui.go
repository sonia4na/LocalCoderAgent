package agent

import (
	"context"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

// Call is one tool call as the user sees it.
type Call struct {
	ID      string
	Name    string
	Args    string // validated JSON arguments (or the raw text when validation failed)
	Summary string // one line, e.g. "edit_file src/main.go"
}

// Approval is what the user is asked to confirm.
type Approval struct {
	Call      Call
	Reason    string
	Preview   *tools.Preview // set for file edits: the diff that would be applied
	Command   string         // set for run_command
	Dangerous bool
	CanAlways bool
	Outside   []string
}

// Decision is the user's answer.
type Decision struct {
	Allow   bool
	Always  bool
	Reason  string // when denying: fed back to the model
	Command string // when non-empty, run this command instead (the user edited it)
}

// Stats is shown after each model response.
type Stats struct {
	CtxUsed   int
	CtxMax    int
	CacheHit  float64 // 0..1 share of the prompt that was already cached
	DecodeTPS float64
	PrefillMS float64
	Prompt    int
	Output    int
}

// Notice levels.
const (
	Info = iota
	Warn
)

// UI receives everything the agent wants the user to see. Implementations must be safe to call from the
// agent goroutine only; Approve blocks until the user answers.
type UI interface {
	Text(delta string)
	Reasoning(delta string)
	ReasoningDone(took time.Duration, approxTokens int)
	// ToolStart fires as soon as the model has named a tool, while its arguments are still streaming.
	ToolStart(name string)
	// ToolRun fires when a call is about to run (after approval).
	ToolRun(c Call)
	ToolResult(c Call, r tools.Result, took time.Duration)
	Approve(ctx context.Context, a Approval) Decision
	Notice(level int, msg string)
	Stats(s Stats)
	// TurnEnd fires once when the model has finished answering.
	TurnEnd()
}

// NopUI discards everything and denies every approval; useful for tests and as a base to embed.
type NopUI struct{}

func (NopUI) Text(string)                                  {}
func (NopUI) Reasoning(string)                             {}
func (NopUI) ReasoningDone(time.Duration, int)             {}
func (NopUI) ToolStart(string)                             {}
func (NopUI) ToolRun(Call)                                 {}
func (NopUI) ToolResult(Call, tools.Result, time.Duration) {}
func (NopUI) Approve(context.Context, Approval) Decision {
	return Decision{Reason: "no one is available to approve this"}
}
func (NopUI) Notice(int, string) {}
func (NopUI) Stats(Stats)        {}
func (NopUI) TurnEnd()           {}
