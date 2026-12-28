// Package perm decides whether a tool call may run, needs the user's approval, or is refused.
//
// Modes: ask (default; edits and commands are confirmed), edit (edits inside the workspace are automatic),
// yolo (commands are automatic too). In every mode reads inside the workspace are free, a short list of
// read-only commands is free, and anything dangerous or outside the workspace is never automatic.
package perm

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"

	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

type Mode string

const (
	ModeAsk  Mode = "ask"
	ModeEdit Mode = "edit"
	ModeYolo Mode = "yolo"
)

// ParseMode accepts the user-facing spellings.
func ParseMode(s string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ask", "":
		return ModeAsk, true
	case "edit", "edits", "auto-edit":
		return ModeEdit, true
	case "yolo", "auto":
		return ModeYolo, true
	}
	return ModeAsk, false
}

type Action int

const (
	Allow Action = iota
	Ask
	Deny
)

// Verdict is the policy's answer for one call.
type Verdict struct {
	Action    Action
	Reason    string   // why approval is needed, or why the call is refused
	Key       string   // when non-empty, "always allow this" is offered and remembered under this key
	Outside   []string // absolute paths outside the workspace that approving would unlock
	Dangerous bool
}

// Policy holds the mode and the session's "always" decisions.
type Policy struct {
	env *tools.Env

	mu     sync.Mutex
	mode   Mode
	always map[string]bool
}

func New(env *tools.Env, mode Mode) *Policy {
	return &Policy{env: env, mode: mode, always: map[string]bool{}}
}

func (p *Policy) Mode() Mode {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.mode
}

func (p *Policy) SetMode(m Mode) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = m
}

// Approve records the user's approval: paths outside the workspace become usable for this session, and
// with always the call's key is remembered.
func (p *Policy) Approve(v Verdict, always bool) {
	for _, o := range v.Outside {
		p.env.Grant(o)
	}
	if always && v.Key != "" {
		p.mu.Lock()
		p.always[v.Key] = true
		p.mu.Unlock()
	}
}

func (p *Policy) isAlways(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return key != "" && p.always[key]
}

// Check classifies a call.
func (p *Policy) Check(t tools.Tool, args json.RawMessage) Verdict {
	mode := p.Mode()
	name := t.Name()

	var outside []string
	if tg, ok := t.(tools.Targeter); ok {
		for _, raw := range tg.Targets(args) {
			if name == "run_command" && raw == "" {
				continue
			}
			abs, err := p.env.Locate(raw)
			if err != nil {
				return Verdict{Action: Deny, Reason: err.Error()}
			}
			if !p.env.Inside(abs) {
				outside = append(outside, abs)
			}
		}
	}
	if len(outside) > 0 {
		who := strings.Join(outside, ", ")
		if mode == ModeYolo {
			return Verdict{Action: Deny, Reason: fmt.Sprintf("%s is outside the workspace. Start lca with --add-dir to allow it", who)}
		}
		return Verdict{Action: Ask, Reason: "outside the workspace: " + who, Outside: outside}
	}

	switch name {
	case "todo":
		return Verdict{Action: Allow}
	case "edit_file", "write_file":
		return p.checkWrite(name, args, mode)
	case "run_command":
		return p.checkCommand(args, mode)
	}
	if t.ReadOnly() {
		return Verdict{Action: Allow}
	}
	return Verdict{Action: Ask, Reason: "run " + name}
}

func (p *Policy) checkWrite(name string, args json.RawMessage, mode Mode) Verdict {
	var a struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(args, &a)
	if abs, err := p.env.Locate(a.Path); err == nil {
		if inGitDir(p.env.Root, abs) {
			return Verdict{Action: Deny, Reason: "files inside .git must not be edited directly; use git commands instead"}
		}
	}
	if mode != ModeAsk || p.isAlways("edit") {
		return Verdict{Action: Allow}
	}
	return Verdict{Action: Ask, Reason: "change a file", Key: "edit"}
}

func inGitDir(root, abs string) bool {
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(part, ".git") {
			return true
		}
	}
	return false
}

func (p *Policy) checkCommand(args json.RawMessage, mode Mode) Verdict {
	var a struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(args, &a)
	cmd := strings.TrimSpace(a.Command)

	if reason := dangerous(cmd); reason != "" {
		return Verdict{Action: Ask, Reason: reason, Dangerous: true}
	}
	if readOnlyCommand(p.env, cmd) {
		return Verdict{Action: Allow}
	}
	key := commandKey(cmd)
	if mode == ModeYolo || p.isAlways(key) {
		return Verdict{Action: Allow}
	}
	return Verdict{Action: Ask, Reason: "run a command", Key: key}
}

// ---- command analysis ----

var metaRE = regexp.MustCompile("[;|&<>$`(){}\n\r]")

func hasMeta(cmd string) bool { return metaRE.MatchString(cmd) }

// tokens splits a command line on spaces, honouring simple quoting. It is only used on commands that
// contain no shell metacharacters.
func tokens(cmd string) []string {
	var out []string
	var cur strings.Builder
	var quote rune
	started := false
	for _, r := range cmd {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, started = r, true
		case r == ' ' || r == '\t':
			if started || cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if started || cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func progName(tok string) string {
	t := strings.ToLower(filepath.Base(strings.ReplaceAll(tok, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".ps1"} {
		t = strings.TrimSuffix(t, ext)
	}
	return t
}

var versionFlags = map[string]bool{"-v": true, "--version": true, "-version": true, "version": true, "-V": true}

// readOnlyCommand reports whether the command is on the short list of commands that can only look at things:
// no shell metacharacters, a known program, no arguments that make it write, and paths that stay in the workspace.
func readOnlyCommand(env *tools.Env, cmd string) bool {
	if cmd == "" || hasMeta(cmd) {
		return false
	}
	argv := tokens(cmd)
	if len(argv) == 0 {
		return false
	}
	prog := progName(argv[0])
	args := argv[1:]

	if len(args) == 1 && versionFlags[args[0]] {
		switch prog {
		case "go", "node", "npm", "npx", "pnpm", "yarn", "python", "python3", "pip", "pip3", "cargo", "rustc", "dotnet", "java", "git", "pwsh", "deno", "bun", "tsc":
			return true
		}
	}
	if prog == "go" && len(args) == 1 && args[0] == "version" {
		return true
	}

	switch prog {
	case "git":
		return gitReadOnly(args)
	case "ls", "dir", "cat", "type", "head", "tail", "wc", "tree", "get-childitem", "gci", "get-content", "gc", "select-string", "sls", "findstr", "stat", "file", "du":
		return allPathsInside(env, args)
	case "pwd", "get-location", "gl", "whoami", "hostname":
		return len(args) == 0
	case "which", "where", "where.exe", "get-command", "gcm":
		return len(args) == 1 && !strings.HasPrefix(args[0], "-") && !strings.ContainsAny(args[0], `/\`)
	case "echo", "write-output", "write-host":
		return true // no metacharacters can reach here, so it only prints
	}
	return false
}

// allPathsInside treats every non-flag argument as a path and requires it to be inside the workspace.
func allPathsInside(env *tools.Env, args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(a, "-") || (runtime.GOOS == "windows" && len(a) == 2 && a[0] == '/') {
			continue // a flag such as `dir /s`
		}
		abs, err := env.Locate(a)
		if err != nil || !env.Inside(abs) {
			return false
		}
	}
	return true
}

func gitReadOnly(args []string) bool {
	if len(args) == 0 {
		return false
	}
	sub, rest := args[0], args[1:]
	for _, a := range rest {
		l := strings.ToLower(a)
		if l == "--no-index" || l == "--ext-diff" || l == "--textconv" || l == "-o" ||
			strings.HasPrefix(l, "--output") || strings.HasPrefix(l, "--exec") || strings.HasPrefix(l, "--upload-pack") {
			return false
		}
	}
	switch sub {
	case "status", "diff", "log", "show", "blame", "describe", "rev-parse", "ls-files", "shortlog", "whatchanged", "reflog":
		if sub == "reflog" && len(rest) > 0 && rest[0] != "show" && !strings.HasPrefix(rest[0], "-") {
			return false
		}
		return true
	case "branch":
		for _, a := range rest {
			switch a {
			case "-a", "-r", "-v", "-vv", "--list", "-l", "--show-current", "--all", "--remotes", "--verbose":
			default:
				return false
			}
		}
		return true
	case "remote":
		return len(rest) == 0 || (len(rest) == 1 && rest[0] == "-v")
	case "tag":
		return len(rest) == 0 || (len(rest) == 1 && (rest[0] == "-l" || rest[0] == "--list"))
	}
	return false
}

// commandKey is what "always allow" remembers: the program plus its subcommand for well-known tools
// (so approving `go test ./...` also covers `go test -run X`), the exact command otherwise.
// Commands with shell metacharacters get no key, so they are always asked about.
func commandKey(cmd string) string {
	if cmd == "" || hasMeta(cmd) {
		return ""
	}
	argv := tokens(cmd)
	if len(argv) == 0 {
		return ""
	}
	prog := progName(argv[0])
	switch prog {
	case "git", "go", "npm", "npx", "pnpm", "yarn", "cargo", "dotnet", "pip", "pip3", "make", "pytest", "python", "python3", "node", "mvn", "gradle", "gradlew", "tsc", "deno", "bun":
		for _, a := range argv[1:] {
			if !strings.HasPrefix(a, "-") {
				return prog + " " + a // the subcommand, or the script being run
			}
		}
		return prog
	}
	return strings.Join(argv, " ")
}

var (
	pipeToShellRE = regexp.MustCompile(`(?i)\b(curl|wget|iwr|irm|invoke-webrequest|invoke-restmethod)\b.*\|\s*(sh|bash|zsh|iex|invoke-expression|pwsh|powershell|python3?)\b`)
	iexRE         = regexp.MustCompile(`(?i)\b(iex|invoke-expression)\b`)
	encodedRE     = regexp.MustCompile(`(?i)(-enc\b|-encodedcommand\b|frombase64string)`)
	systemPathRE  = regexp.MustCompile(`(?i)(c:\\windows|c:\\program files|\\system32|/etc/|/usr/|/bin/|/sbin/|/boot/|/dev/(sd|nvme|disk)|/system/library)`)
	registryRE    = regexp.MustCompile(`(?i)\b(reg\s+(add|delete|import|load)|regedit|set-itemproperty\s+.*(hklm|hkcu)|new-itemproperty\s+.*(hklm|hkcu)|remove-itemproperty\s+.*(hklm|hkcu))\b`)
	adminRE       = regexp.MustCompile(`(?i)(^|[\s;&|])(sudo|su|doas|runas|diskpart|format|mkfs(\.\w+)?|fdisk|shutdown|reboot|bcdedit|net\s+user|takeown|icacls)(\s|$)`)
	ddRE          = regexp.MustCompile(`(?i)\bdd\b.*\bof=`)
	chmodRootRE   = regexp.MustCompile(`(?i)\b(chmod|chown)\s+(-\w*r\w*|--recursive)\b`)
	gitDangerRE   = regexp.MustCompile(`(?i)\bgit\s+(push|reset\s+--hard|clean\s+-\w*[fd]\w*|checkout\s+--\s+\.|restore\s+\.|branch\s+-\w*d\w*|stash\s+(drop|clear)|rebase|filter-branch|update-ref\s+-d)(\s|$)`)
	segSplitRE    = regexp.MustCompile(`;|&&|\|\||\||\n`)
)

// dangerous returns a reason when the command must always be confirmed by the user, whatever the mode.
func dangerous(cmd string) string {
	switch {
	case pipeToShellRE.MatchString(cmd):
		return "downloads something and runs it"
	case iexRE.MatchString(cmd):
		return "runs text as code (Invoke-Expression)"
	case encodedRE.MatchString(cmd):
		return "runs an encoded command"
	case registryRE.MatchString(cmd):
		return "changes the Windows registry"
	case adminRE.MatchString(cmd):
		return "needs elevated rights or can damage the system"
	case ddRE.MatchString(cmd):
		return "writes raw data to a device or file"
	case systemPathRE.MatchString(cmd):
		return "touches system folders"
	case chmodRootRE.MatchString(cmd):
		return "changes permissions recursively"
	}
	if m := gitDangerRE.FindString(cmd); m != "" {
		return "git command that rewrites history, discards work or publishes (" + strings.TrimSpace(strings.ToLower(m)) + ")"
	}
	for _, seg := range segSplitRE.Split(cmd, -1) {
		if r := recursiveDeleteRisk(tokens(seg)); r != "" {
			return r
		}
	}
	return ""
}

func recursiveDeleteRisk(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	verb := progName(argv[0])
	recursive := false
	switch verb {
	case "rm", "remove-item", "ri", "del", "erase", "rd", "rmdir", "rimraf":
	default:
		return ""
	}
	if verb == "rimraf" {
		recursive = true
	}
	var targets []string
	for _, a := range argv[1:] {
		l := strings.ToLower(a)
		switch {
		case l == "-r" || l == "-recurse" || l == "--recursive" || l == "/s" || l == "-rf" || l == "-fr":
			recursive = true
		case strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "--") && len(l) > 1 && verb == "rm" && strings.ContainsAny(l[1:], "r"):
			recursive = true
		case strings.HasPrefix(l, "-") || (len(l) == 2 && l[0] == '/'):
			// other flag
		default:
			targets = append(targets, a)
		}
	}
	if !recursive {
		return ""
	}
	if len(targets) == 0 {
		return "deletes recursively"
	}
	for _, t := range targets {
		tt := strings.TrimRight(strings.ReplaceAll(t, `\`, "/"), "/")
		switch {
		case tt == "" || tt == "." || tt == ".." || tt == "*" || tt == "~" || strings.HasPrefix(tt, "~") || strings.HasPrefix(tt, "$"):
			return "deletes recursively from the workspace root or above"
		case filepath.IsAbs(t) || strings.HasPrefix(tt, "/") || (len(tt) >= 2 && tt[1] == ':'):
			return "deletes recursively using an absolute path"
		case strings.Contains(tt, ".."):
			return "deletes recursively outside its folder"
		case strings.Contains(tt, "*") && !strings.Contains(tt, "/"):
			return "deletes recursively with a wildcard"
		}
	}
	return ""
}
