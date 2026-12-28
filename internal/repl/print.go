package repl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/agent"
	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/sonia4na/LocalCoderAgent/internal/ui"
)

// Exit codes of print mode.
const (
	ExitOK          = 0
	ExitError       = 1
	ExitIncomplete  = 2 // the agent gave up or hit its limits before finishing
	ExitInterrupted = 130
)

// Print answers one request and returns the process exit code: the answer goes to stdout, progress and
// problems to stderr. It never asks anything; calls that need approval are declined.
func Print(ctx context.Context, ag *agent.Agent, con *ui.Console, env *tools.Env, stdout io.Writer, stderr io.Writer, request string) int {
	text, _ := expandMentions(env, request)
	con.BeginTurn()
	res, err := ag.Run(ctx, text)
	con.Idle()
	switch {
	case errors.Is(err, agent.ErrInterrupted):
		fmt.Fprintln(stderr, "interrupted")
		return ExitInterrupted
	case err != nil:
		fmt.Fprintln(stderr, "error: "+describe(err))
		return ExitError
	}
	if t := res.Text; t != "" && !strings.HasSuffix(t, "\n") {
		fmt.Fprintln(stdout)
	}
	if res.Reason != "" {
		fmt.Fprintln(stderr, "incomplete: "+res.Reason)
		return ExitIncomplete
	}
	return ExitOK
}
