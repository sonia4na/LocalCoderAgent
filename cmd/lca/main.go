package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/config"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/proc"
)

// Set at build time via -ldflags "-X main.version=... -X main.commit=...".
var (
	version = "dev"
	commit  = "unknown"
)

const usage = `LocalCoderAgent (lca) - a coding agent that runs entirely on your computer.

Usage:
  lca                         start an interactive session in this folder
  lca "fix the failing test"  start a session with a first request
  lca -c                      continue the last conversation in this folder
  lca -p "explain main.go"    run once, print the answer, exit (also: type log.txt | lca -p "why?")

Setup and maintenance:
  lca setup                   connect VS Code, OpenCode or other local apps
  lca serve [model]           serve installed models to editors on 127.0.0.1:8080
  lca serve start|status|stop manage the background model server
  lca serve key               show the local API key for other apps
  lca doctor [--audit]        show status; optionally check offline inference and local TCP sockets
  lca models                  list models and what is recommended for this computer
  lca pull [model]            download a model (default: the recommended one)
  lca use <model|auto>        choose which model to run
  lca import <file|folder>    add a GGUF you downloaded elsewhere
  lca bundle [model] [--zip]  pack lca, the engine and a model into a folder for offline computers
  lca bench [model]           measure speed and memory use of a model on this computer
  lca eval [model]            try six offline coding tasks in temporary folders
  lca rm <model>              delete a downloaded model
  lca engine [status|install] manage the local inference engine
  lca config [get|set|list]   view or change settings
  lca install                 put lca on your PATH (per user, no admin rights)
  lca uninstall [--purge]     remove lca (and with --purge also its downloaded data)
  lca version

Common flags:
  --model, --engine, --ctx, --effort, --mode, --yolo, --add-dir, --offline, --home, --verbose, --no-color
  -y/--yes accepts the first-run download without asking
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func containChildren() {
	if err := proc.ContainSelf(); err != nil {
		// Not fatal: the engine is still stopped explicitly on a normal exit.
		fmt.Fprintln(os.Stderr, "warning: could not create process job:", err)
	}
}

func run(args []string) int {
	cmds := map[string]func([]string) error{
		"version":   cmdVersion,
		"doctor":    cmdDoctor,
		"config":    cmdConfig,
		"engine":    cmdEngine,
		"serve":     cmdServe,
		"setup":     cmdSetup,
		"models":    cmdModels,
		"pull":      cmdPull,
		"rm":        cmdRm,
		"use":       cmdUse,
		"import":    cmdImport,
		"install":   cmdInstall,
		"uninstall": cmdUninstall,
		"bundle":    cmdBundle,
		"bench":     cmdBench,
		"eval":      cmdEval,
	}
	args = commandFirst(args, cmds)
	// Launchers must not put the background provider in a kill-on-exit job.
	if len(args) == 0 || (args[0] != "serve" && args[0] != "setup") {
		containChildren()
	}
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Print(usage)
			return 0
		case "--version", "-v":
			args = []string{"version"}
		}
		if fn, ok := cmds[args[0]]; ok {
			if err := fn(args[1:]); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintln(os.Stderr, "error:", err)
				return 1
			}
			return 0
		}
		if len(args) == 1 {
			if guess := nearCommand(args[0], cmds); guess != "" {
				fmt.Fprintf(os.Stderr, "lca has no command %q. Did you mean `lca %s`?\nTo ask the agent something, write a full request, e.g. lca \"explain the config file\".\n", args[0], guess)
				return 2
			}
		}
	}
	return cmdChat(args)
}

// Let the same flag definitions identify leading common options. Chat-only flags and
// an explicit "--" keep the remainder a request, even if it starts with a command name.
func commandFirst(args []string, cmds map[string]func([]string) error) []string {
	if len(args) < 2 || !strings.HasPrefix(args[0], "-") {
		return args
	}
	fs := flag.NewFlagSet("lca", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	(&common{}).register(fs)
	if err := fs.Parse(args); err != nil || fs.NArg() == 0 {
		return args
	}
	i := len(args) - fs.NArg()
	if i == 0 || args[i-1] == "--" || cmds[args[i]] == nil {
		return args
	}
	out := append([]string{args[i]}, args[:i]...)
	return append(out, args[i+1:]...)
}

// nearCommand returns the command a mistyped single word most likely meant, or "".
func nearCommand(word string, cmds map[string]func([]string) error) string {
	if len(word) < 3 || strings.ContainsAny(word, " \t-") {
		return ""
	}
	best, bestD := "", 3
	for name := range cmds {
		if d := editDistance(strings.ToLower(word), name); d < bestD || (d == bestD && best != "" && name < best) {
			best, bestD = name, d
		}
	}
	if bestD > 2 || bestD >= len(word)-1 {
		return ""
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func cmdVersion(args []string) error {
	fmt.Printf("lca %s (%s)\n", version, commit)
	return nil
}

func cmdConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	rest, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fs, false)
	if err != nil {
		return err
	}
	if len(rest) == 0 || rest[0] == "list" {
		for _, k := range config.Keys() {
			v, _ := config.Get(a.cfg, k)
			fmt.Printf("%-16s %s\n", k, v)
		}
		fmt.Println("\nconfig file:", a.paths.ConfigFile())
		return nil
	}
	switch rest[0] {
	case "get":
		if len(rest) != 2 {
			return fmt.Errorf("usage: lca config get <key>")
		}
		v, err := config.Get(a.cfg, rest[1])
		if err != nil {
			return err
		}
		fmt.Println(v)
	case "set":
		if len(rest) != 3 {
			return fmt.Errorf("usage: lca config set <key> <value>")
		}
		if err := config.SaveKey(a.paths.ConfigFile(), rest[1], rest[2]); err != nil {
			return err
		}
		fmt.Printf("saved %s = %s (%s)\n", rest[1], rest[2], a.paths.ConfigFile())
	default:
		return fmt.Errorf("unknown config command %q (use list, get, set)", rest[0])
	}
	return nil
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	c := &common{}
	c.register(fs)
	audit := fs.Bool("audit", false, "run a local inference and sample lca and engine TCP sockets")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	a, err := newApp(c, fs, *audit)
	if err != nil {
		return err
	}
	defer a.close()
	info := hw.Probe(context.Background())
	w := a.out
	fmt.Fprintf(w, "lca %s doctor\n\n", version)
	section(w, "Hardware")
	row(w, "OS", fmt.Sprintf("%s/%s", info.OS, info.Arch))
	row(w, "CPU", fmt.Sprintf("%s (%d threads)", orUnknown(info.CPUName), info.Threads))
	row(w, "RAM", fmt.Sprintf("%.1f GiB (%.1f free)", float64(info.RAMTotalMiB)/1024, float64(info.RAMFreeMiB)/1024))
	if len(info.GPUs) == 0 {
		row(w, "GPU", "none detected by nvidia-smi (other GPUs are detected once the engine is installed)")
	}
	for _, g := range info.GPUs {
		extra := ""
		if g.Driver != "" {
			extra = fmt.Sprintf(", driver %s", g.Driver)
		}
		if g.CUDAMajor > 0 {
			extra += fmt.Sprintf(", CUDA %d.%d", g.CUDAMajor, g.CUDAMinor)
		}
		row(w, "GPU", g.String()+extra)
	}
	fmt.Fprintln(w)
	section(w, "Storage")
	row(w, "Data", a.paths.Home)
	row(w, "Models", fmt.Sprintf("%s (%.0f GiB free)", a.paths.Models, hw.FreeDiskGiB(a.paths.Models)))
	row(w, "Config", a.paths.ConfigFile())
	if a.paths.Portable {
		row(w, "Mode", "portable (data lives next to lca.exe)")
	}
	fmt.Fprintln(w)
	section(w, "Engine")
	if cands, err := engine.Candidates(info, a.cfg.Engine); err != nil {
		row(w, "Variant", err.Error())
	} else if v, ok := firstInstalled(a, cands); ok {
		exe := engine.ServerExe(engine.Dir(a.paths.Engine, v))
		row(w, "Installed", fmt.Sprintf("%s (llama.cpp %s)", v.ID, engine.Build))
		if devs, err := engine.ListDevices(context.Background(), exe); err == nil {
			for _, d := range devs {
				row(w, "Device", fmt.Sprintf("%s: %s (%d MiB, %d MiB free)", d.ID, d.Name, d.TotalMiB, d.FreeMiB))
			}
			dev := engine.PickDevice(devs, info, a.cfg.Engine)
			row(w, "Will use", dev.String())
			if dev.LowVRAM {
				row(w, "Note", "Using the CPU because the GPU has 1 GiB or less free.")
			} else if dev.FitTargetMiB > 0 {
				row(w, "GPU margin", fmt.Sprintf("%d MiB (accounting for other applications)", dev.FitTargetMiB))
			}
			if dev.ID == "none" {
				info.GPUs = nil
			}
		} else {
			row(w, "Device error", err.Error())
		}
	} else {
		row(w, "Installed", "no")
		row(w, "Will install", fmt.Sprintf("%s (%s download) on first run", cands[0].ID, humanBytes(cands[0].DownloadSize())))
	}
	fmt.Fprintln(w)
	section(w, "Model")
	if d, err := recommend(a, info); err == nil {
		row(w, "Recommended", fmt.Sprintf("%s, %dK context", d.Model.Label(), d.Ctx/1024))
		row(w, "Memory budget", fmt.Sprintf("%.1f GiB (%.1f RAM + %.1f GPU, %.1f reserved)", d.Budget.UsableGiB, d.Budget.RAMGiB, d.Budget.VRAMGiB, d.Budget.ReserveGiB))
		for _, n := range d.Notes {
			row(w, "Note", n)
		}
	}
	var have []string
	for _, m := range catalog.Installed(a.paths.Models) {
		have = append(have, m.ID)
	}
	if len(have) == 0 {
		have = []string{"none yet (run: lca pull)"}
	}
	row(w, "Installed", strings.Join(have, ", "))
	fmt.Fprintln(w)
	section(w, "Settings")
	for _, k := range config.Keys() {
		v, _ := config.Get(a.cfg, k)
		row(w, k, v)
	}
	if *audit {
		return auditOffline(a)
	}
	return nil
}

func section(w io.Writer, title string) { fmt.Fprintln(w, title) }

func row(w io.Writer, k, v string) { fmt.Fprintf(w, "  %-14s %s\n", k, v) }

func orUnknown(s string) string {
	if strings.TrimSpace(s) == "" {
		return "unknown"
	}
	return s
}
