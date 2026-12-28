package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/proc"
)

const (
	defaultCmdTimeout = 120
	maxCmdTimeout     = 1800
	maxCmdOutput      = 24 << 10
	cmdHeadLines      = 60
	cmdTailLines      = 60
	captureEdge       = 64 << 10
)

type runCommand struct{}

func (runCommand) Name() string   { return "run_command" }
func (runCommand) ReadOnly() bool { return false }
func (runCommand) Def() llmDef {
	shell := "sh"
	if runtime.GOOS == "windows" {
		shell = "PowerShell"
	}
	return def("run_command",
		"Run a "+shell+" command in the workspace and return its combined output and exit code. It cannot read input, so do not start interactive programs. Default timeout 120 s.",
		`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"integer","description":"seconds, default 120"},"cwd":{"type":"string","description":"working folder, default is the workspace"}},"required":["command"]}`)
}

type cmdArgs struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
	Cwd     string `json:"cwd"`
}

func (runCommand) Targets(args json.RawMessage) []string {
	var a cmdArgs
	_ = decodeArgs(args, &a)
	if a.Cwd == "" {
		return nil
	}
	return []string{a.Cwd}
}

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func (runCommand) Run(ctx context.Context, env *Env, raw json.RawMessage) Result {
	var a cmdArgs
	if err := decodeArgs(raw, &a); err != nil {
		return errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(a.Command) == "" {
		return errorf("command is empty")
	}
	dir := env.Root
	if a.Cwd != "" {
		d, err := env.Resolve(a.Cwd)
		if err != nil {
			return errorf("%v", err)
		}
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			return errorf("cwd %s is not a folder", a.Cwd)
		}
		dir = d
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = defaultCmdTimeout
	}
	timeout = min(timeout, maxCmdTimeout)

	cmd, err := shellCommand(env, a.Command)
	if err != nil {
		return errorf("%v", err)
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "PAGER=cat", "NO_COLOR=1", "TERM=dumb", "CI=true",
		"PYTHONUNBUFFERED=1", "PYTHONIOENCODING=utf-8")
	out := &capture{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 3 * time.Second
	proc.Configure(cmd)

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return errorf("could not start the shell: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	defer timer.Stop()
	var werr error
	status := ""
	select {
	case werr = <-done:
	case <-timer.C:
		proc.Kill(cmd)
		werr = <-done
		status = fmt.Sprintf("timed out after %ds and was stopped", timeout)
	case <-ctx.Done():
		proc.Kill(cmd)
		werr = <-done
		status = "cancelled by the user"
	}
	elapsed := time.Since(start)

	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	_ = werr
	text := out.render()
	if text == "" {
		text = "(no output)"
	}
	var trailer string
	switch {
	case status != "":
		trailer = fmt.Sprintf("[%s; %.1fs]", status, elapsed.Seconds())
	default:
		trailer = fmt.Sprintf("[exit code %d; %.1fs]", code, elapsed.Seconds())
	}
	sum := fmt.Sprintf("exit %d (%.1fs)", code, elapsed.Seconds())
	if status != "" {
		sum = status
	}
	return Result{Output: text + "\n" + trailer, IsError: status != "", Summary: sum}
}

// shellCommand builds the interpreter invocation for a command line.
func shellCommand(env *Env, command string) (*exec.Cmd, error) {
	if len(env.Shell) > 0 {
		return exec.Command(env.Shell[0], append(append([]string{}, env.Shell[1:]...), command)...), nil
	}
	if runtime.GOOS == "windows" {
		exe := ""
		for _, n := range []string{"pwsh", "powershell"} {
			if p, err := exec.LookPath(n); err == nil {
				exe = p
				break
			}
		}
		if exe == "" {
			return nil, fmt.Errorf("PowerShell was not found on this computer")
		}
		script := "$ErrorActionPreference = 'Continue'\n$ProgressPreference = 'SilentlyContinue'\n" +
			"try { [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); $OutputEncoding = [System.Text.UTF8Encoding]::new($false) } catch {}\n" +
			command + "\nif ($LASTEXITCODE) { exit $LASTEXITCODE }\n"
		return exec.Command(exe, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script), nil
	}
	sh := "sh"
	if s := os.Getenv("SHELL"); s != "" {
		switch filepath.Base(s) {
		case "bash", "zsh":
			sh = s
		}
	}
	return exec.Command(sh, "-c", command), nil
}

// capture keeps the first and last part of a command's output without ever holding all of it.
type capture struct {
	head, tail []byte
	total      int64
	newlines   int64
}

func (c *capture) Write(p []byte) (int, error) {
	n := len(p)
	c.total += int64(n)
	c.newlines += int64(bytes.Count(p, []byte{'\n'}))
	if room := captureEdge - len(c.head); room > 0 {
		take := min(room, len(p))
		c.head = append(c.head, p[:take]...)
		p = p[take:]
	}
	if len(p) > 0 {
		c.tail = append(c.tail, p...)
		if len(c.tail) > 2*captureEdge {
			c.tail = append([]byte(nil), c.tail[len(c.tail)-captureEdge:]...)
		}
	}
	return n, nil
}

func (c *capture) render() string {
	var text string
	var gap bool
	switch {
	case c.total <= int64(len(c.head)):
		text = string(c.head)
	case len(c.tail) >= int(c.total)-len(c.head) && c.total <= int64(len(c.head))+int64(len(c.tail)):
		text = string(c.head) + string(c.tail[len(c.tail)-(int(c.total)-len(c.head)):])
	default:
		gap = true
	}
	clean := func(s string) string {
		s = strings.ToValidUTF8(s, "�")
		s = ansiRE.ReplaceAllString(s, "")
		s = strings.ReplaceAll(s, "\r\n", "\n")
		lines := strings.Split(s, "\n")
		for i, l := range lines {
			if j := strings.LastIndexByte(l, '\r'); j >= 0 && j < len(l)-1 {
				l = l[j+1:]
			}
			lines[i] = truncateLine(strings.TrimRight(l, "\r"), 500)
		}
		return strings.Join(lines, "\n")
	}
	if !gap {
		text = strings.TrimRight(clean(text), "\n ")
		if len(text) <= maxCmdOutput {
			return text
		}
		lines := strings.Split(text, "\n")
		if len(lines) <= cmdHeadLines+cmdTailLines {
			return text
		}
		hidden := len(lines) - cmdHeadLines - cmdTailLines
		return strings.Join(lines[:cmdHeadLines], "\n") + fmt.Sprintf("\n[... %d lines elided ...]\n", hidden) + strings.Join(lines[len(lines)-cmdTailLines:], "\n")
	}
	headLines := strings.Split(clean(string(c.head)), "\n")
	tailLines := strings.Split(strings.TrimRight(clean(string(c.tail)), "\n "), "\n")
	// The first line of the tail buffer may be cut in the middle.
	if len(tailLines) > 1 {
		tailLines = tailLines[1:]
	}
	headLines = headLines[:min(len(headLines)-1, cmdHeadLines)] // last head line may be cut
	tailLines = tailLines[max(0, len(tailLines)-cmdTailLines):]
	hidden := int(c.newlines) + 1 - len(headLines) - len(tailLines)
	return strings.Join(headLines, "\n") + fmt.Sprintf("\n[... %d lines elided ...]\n", max(hidden, 0)) + strings.Join(tailLines, "\n")
}
