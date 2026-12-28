package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/sonia4na/LocalCoderAgent/internal/config"
	"github.com/sonia4na/LocalCoderAgent/internal/logx"
	"github.com/sonia4na/LocalCoderAgent/internal/paths"
)

// common holds the flags every command understands.
type common struct {
	home     string
	model    string
	engine   string
	effort   string
	mode     string
	ctx      int
	yolo     bool
	offline  bool
	noColor  bool
	verbose  bool
	addDirs  multiFlag
	explicit map[string]string // config key -> value for flags the user actually passed
}

type multiFlag []string

func (m *multiFlag) String() string     { return fmt.Sprint(*m) }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.home, "home", "", "data directory (default: per-user app data; env LCA_HOME)")
	fs.StringVar(&c.model, "model", "", "model: auto, a catalog id, hf:owner/repo:quant, or a .gguf path")
	fs.StringVar(&c.engine, "engine", "", "engine variant: auto, cuda, vulkan, cpu")
	fs.StringVar(&c.effort, "effort", "", "reasoning effort: off, low, high, xhigh")
	fs.StringVar(&c.mode, "mode", "", "permission mode: ask, edit, yolo")
	fs.IntVar(&c.ctx, "ctx", 0, "context tokens (default: auto)")
	fs.BoolVar(&c.yolo, "yolo", false, "shorthand for --mode yolo (no approval prompts)")
	fs.BoolVar(&c.offline, "offline", false, "never touch the network (downloads are refused)")
	fs.BoolVar(&c.noColor, "no-color", false, "disable colors")
	fs.BoolVar(&c.verbose, "verbose", false, "verbose logging")
	fs.Var(&c.addDirs, "add-dir", "extra directory the agent may access (repeatable)")
}

// collect records which config-backed flags were set explicitly.
func (c *common) collect(fs *flag.FlagSet) {
	c.explicit = map[string]string{}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "model", "engine", "effort", "mode":
			c.explicit[f.Name] = f.Value.String()
		case "ctx":
			c.explicit["ctx"] = strconv.Itoa(c.ctx)
		case "offline":
			c.explicit["offline"] = strconv.FormatBool(c.offline)
		case "no-color":
			c.explicit["no_color"] = strconv.FormatBool(c.noColor)
		case "yolo":
			if c.yolo {
				c.explicit["mode"] = "yolo"
			}
		}
	})
}

// app is the resolved runtime context shared by commands.
type app struct {
	paths   paths.Paths
	cfg     config.Config
	log     *slog.Logger
	logPath string
	closeFn func()
	out     io.Writer
	errw    io.Writer
	cwd     string
	common  *common
}

func newApp(c *common, fs *flag.FlagSet, withLog bool) (*app, error) {
	return loadApp(c, fs, withLog, true)
}

// A persistent, machine-local provider must not inherit settings from a project.
func loadApp(c *common, fs *flag.FlagSet, withLog, project bool) (*app, error) {
	c.collect(fs)
	exe, _ := os.Executable()
	exeDir := filepath.Dir(exe)
	getenv := os.Getenv
	if c.home != "" {
		getenv = func(k string) string {
			if k == "LCA_HOME" {
				return c.home
			}
			return os.Getenv(k)
		}
	}
	p := paths.Resolve(exeDir, getenv)
	cwd, _ := os.Getwd()

	var projectConfig string
	if project {
		projectConfig = filepath.Join(cwd, ".lca", "config.json")
	}
	cfg, err := config.Load(p.ConfigFile(), projectConfig)
	if err != nil {
		return nil, err
	}
	if err := config.ApplyEnv(&cfg, getenv); err != nil {
		return nil, err
	}
	for _, k := range config.Keys() {
		if v, ok := c.explicit[k]; ok {
			if err := config.Set(&cfg, k, v); err != nil {
				return nil, err
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.ModelsDir != "" {
		p.Models = cfg.ModelsDir
	}
	a := &app{paths: p, cfg: cfg, out: os.Stdout, errw: os.Stderr, cwd: cwd, common: c, closeFn: func() {}}
	a.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	if withLog {
		if err := p.Ensure(); err != nil {
			return nil, fmt.Errorf("cannot create data directory %s: %w", p.Home, err)
		}
		a.log, a.logPath, a.closeFn = logx.Open(p.Logs, "lca", c.verbose)
	}
	return a, nil
}

func (a *app) close() { a.closeFn() }

// progress prints download progress where the user is looking: stdout, or stderr when stdout carries
// the answer (print mode).
func (a *app) progress() *progressPrinter {
	f := os.Stdout
	if a.out == a.errw {
		f = os.Stderr
	}
	return newProgress(a.out, f)
}
