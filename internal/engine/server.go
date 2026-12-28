package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/proc"
)

// FailKind classifies why an engine launch failed.
type FailKind int

const (
	FailUnknown FailKind = iota
	FailOOM
	FailBadFlag
	FailArch
	FailPort
	FailTimeout
)

// StartError is returned when the engine did not become ready.
type StartError struct {
	Kind    FailKind
	Hint    string
	LogPath string
	Tail    string
}

func (e *StartError) Error() string {
	msg := e.Hint
	if msg == "" {
		msg = "the engine stopped before it was ready"
	}
	if e.LogPath != "" {
		msg += " (log: " + e.LogPath + ")"
	}
	return msg
}

// Classify inspects the tail of an engine log.
func Classify(tail string) (FailKind, string) {
	t := strings.ToLower(tail)
	switch {
	case containsAny(t, "out of memory", "failed to allocate", "erroroutofdevicememory", "cudamalloc failed", "unable to allocate", "not enough memory", "alloc_buffer: failed"):
		return FailOOM, "not enough memory for this model and context size"
	case containsAny(t, "unknown model architecture", "unsupported model architecture", "unknown architecture"):
		return FailArch, "this engine build does not support the model's architecture"
	case containsAny(t, "invalid argument", "unknown argument", "error: invalid value", "unrecognized argument"):
		return FailBadFlag, "the engine rejected one of the launch options"
	case containsAny(t, "address already in use", "couldn't bind", "failed to bind"):
		return FailPort, "the port is already in use"
	}
	return FailUnknown, ""
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// Server is a running llama-server child.
type Server struct {
	BaseURL string
	APIKey  string
	Port    int
	LogPath string
	Args    []string

	cmd    *exec.Cmd
	logf   *os.File
	exited chan struct{}
	once   sync.Once
}

// Exited is closed when the process ends.
func (s *Server) Exited() <-chan struct{} { return s.exited }

// PID is the process id of the engine.
func (s *Server) PID() int {
	if s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// Stop terminates the engine and waits briefly for it to exit.
func (s *Server) Stop() {
	s.once.Do(func() {
		select {
		case <-s.exited:
			// A crashed engine's PID may already belong to another process.
		default:
			proc.Kill(s.cmd)
			select {
			case <-s.exited:
			case <-time.After(5 * time.Second):
			}
		}
		if s.logf != nil {
			s.logf.Close()
		}
	})
}

// FreePort asks the OS for an unused loopback port.
func FreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// NewAPIKey returns a random per-launch key.
func NewAPIKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// LogTail returns the last n lines of a log file.
func LogTail(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(b) > 64<<10 {
		b = b[len(b)-(64<<10):]
	}
	lines := strings.Split(strings.TrimRight(string(b), "\r\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Start launches llama-server and waits until /health reports ready.
// progress (optional) is called about once a second while the model loads.
func Start(ctx context.Context, exe string, o Options, logPath string, progress func(elapsed time.Duration)) (*Server, error) {
	if o.Port == 0 {
		p, err := FreePort()
		if err != nil {
			return nil, err
		}
		o.Port = p
	}
	if o.APIKey == "" {
		o.APIKey = NewAPIKey()
	}
	args := BuildArgs(o)
	logf, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	// Record the command line without the key.
	fmt.Fprintf(logf, "# %s %s\n", exe, strings.ReplaceAll(strings.Join(args, " "), o.APIKey, "***"))

	cmd := exec.Command(exe, args...)
	cmd.Dir = filepath.Dir(exe)
	cmd.Stdout, cmd.Stderr = logf, logf
	proc.Configure(cmd)
	if err := cmd.Start(); err != nil {
		logf.Close()
		return nil, fmt.Errorf("cannot start %s: %w", exe, err)
	}
	s := &Server{
		BaseURL: fmt.Sprintf("http://127.0.0.1:%d", o.Port),
		APIKey:  o.APIKey, Port: o.Port, LogPath: logPath, Args: args,
		cmd: cmd, logf: logf, exited: make(chan struct{}),
	}
	go func() { _ = cmd.Wait(); close(s.exited) }()

	if err := s.waitReady(ctx, 5*time.Minute, progress); err != nil {
		tail := LogTail(logPath, 60)
		s.Stop()
		kind, hint := Classify(tail)
		var se *StartError
		if errors.As(err, &se) {
			se.Tail = tail
			if hint != "" && se.Kind != FailTimeout {
				se.Kind, se.Hint = kind, hint
			}
			return nil, se
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &StartError{Kind: kind, Hint: hint, LogPath: logPath, Tail: tail}
	}
	return s, nil
}

var healthClient = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}

func (s *Server) waitReady(ctx context.Context, timeout time.Duration, progress func(time.Duration)) error {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, &StartError{
		Kind:    FailTimeout,
		Hint:    fmt.Sprintf("the engine did not become ready within %s; try --engine cpu or a smaller model", timeout),
		LogPath: s.LogPath,
	})
	defer cancel()
	start := time.Now()
	tick := time.NewTicker(400 * time.Millisecond)
	defer tick.Stop()
	lastProgress := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-s.exited:
			return &StartError{LogPath: s.LogPath}
		case <-tick.C:
		}
		if s.Healthy(ctx) == nil {
			return nil
		}
		if progress != nil && time.Since(lastProgress) >= time.Second {
			lastProgress = time.Now()
			progress(time.Since(start))
		}
	}
}

// Healthy returns nil when the server answers /health with 200.
func (s *Server) Healthy(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.BaseURL+"/health", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.APIKey)
	resp, err := healthClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health: %s", resp.Status)
	}
	return nil
}

// StartWithFallback launches the engine and, on recoverable failures, retries with a smaller context
// or without the optional tuning flags. notice receives a one-line explanation for every retry.
func StartWithFallback(ctx context.Context, exe string, o Options, logPath string, progress func(time.Duration), notice func(string)) (*Server, Options, error) {
	const minCtx = 32768
	say := func(s string) {
		if notice != nil {
			notice(s)
		}
	}
	base := strings.TrimSuffix(logPath, ".log")
	for attempt := 0; attempt < 6; attempt++ {
		path := logPath
		if attempt > 0 {
			path = fmt.Sprintf("%s-try%d.log", base, attempt+1)
		}
		s, err := Start(ctx, exe, o, path, progress)
		if err == nil {
			return s, o, nil
		}
		var se *StartError
		if !errors.As(err, &se) || ctx.Err() != nil {
			return nil, o, err
		}
		switch {
		case se.Kind == FailOOM && o.Ctx > minCtx:
			o.Ctx = max(o.Ctx/2, minCtx)
			say(fmt.Sprintf("not enough memory; retrying with a %dK context", o.Ctx/1024))
		case (se.Kind == FailBadFlag || se.Kind == FailOOM) && !o.Minimal:
			o.Minimal = true
			say("retrying without the optional performance flags")
		case se.Kind == FailPort:
			o.Port = 0
		default:
			return nil, o, err
		}
		o.APIKey = ""
	}
	return nil, o, errors.New("the engine could not be started")
}
