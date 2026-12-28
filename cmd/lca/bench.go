package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/llm"
	"github.com/sonia4na/LocalCoderAgent/internal/proc"
)

// benchResult is one measured request.
type benchResult struct {
	TTFT       time.Duration
	PromptN    int
	PrefillTPS float64
	DecodeN    int
	DecodeTPS  float64
	Cached     int
}

func cmdBench(args []string) error {
	fset := flag.NewFlagSet("bench", flag.ContinueOnError)
	c := &common{}
	c.register(fset)
	spec := fset.String("spec", "", "speculative decoding: none, mtp or ngram (default: the configured one)")
	tune := fset.Bool("tune", false, "compare speculative decoding modes and save the fastest for this model and device")
	promptTokens := fset.Int("prompt", 4096, "approximate tokens in the prefill test")
	decodeTokens := fset.Int("decode", 256, "tokens to generate in the decode test")
	runs := fset.Int("runs", 2, "measured runs of each test (the average is reported)")
	cpuMoE := fset.Int("n-cpu-moe", 0, "keep this many expert layers on the CPU")
	cache := fset.Int("moe-cache-mib", 0, "expert GPU cache in MiB (default: auto)")
	pos, err := parseArgs(fset, args)
	if err != nil {
		return err
	}
	a, err := newApp(c, fset, true)
	if err != nil {
		return err
	}
	defer a.close()
	if len(pos) > 1 {
		return errors.New("usage: lca bench [model] [--tune | --spec none|mtp|ngram] [--prompt N] [--decode N] [--runs N]")
	}
	switch *spec {
	case "":
	case "none", "mtp", "ngram":
		a.cfg.Spec = *spec
	default:
		return fmt.Errorf("--spec must be none, mtp or ngram, not %q", *spec)
	}
	if *runs < 1 || *promptTokens < 1 || *decodeTokens < 2 || *cpuMoE < 0 || *cache < 0 {
		return errors.New("use --runs and --prompt of at least 1, --decode of at least 2 and non-negative MoE settings")
	}
	if *tune && (*spec != "" || *cpuMoE != 0 || *cache != 0) {
		return errors.New("--tune cannot be combined with manual tuning flags")
	}
	m, err := installedModel(a, pos)
	if err != nil {
		return err
	}
	if *spec == "mtp" && !m.MTP {
		return fmt.Errorf("%s does not advertise MTP support", m.Label())
	}
	if !m.MoE && (*cpuMoE != 0 || *cache != 0) {
		return fmt.Errorf("%s is not a mixture-of-experts model", m.Label())
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	h, err := localHost(ctx, a)
	if err != nil {
		return err
	}
	if *cpuMoE > 0 {
		h.extra = append(h.extra, "--n-cpu-moe", strconv.Itoa(*cpuMoE))
	}
	if *cache > 0 {
		h.extra = append(h.extra, "--moe-cache-mib", strconv.Itoa(*cache))
	}
	want := h.fitCtx(m, a.cfg.Ctx)
	if *promptTokens > min(want-256, 1<<20) || *decodeTokens > want-512 {
		return fmt.Errorf("reduce --prompt or --decode to fit the %d-token context (max prompt 1M)", want)
	}
	modes := []string{h.spec(m, want)}
	if *tune {
		modes = []string{"none", "ngram"}
		if m.MTP {
			modes = append(modes, "mtp")
		}
	}
	var baseline, best float64
	winner := "none"
	device := h.device
	for i, mode := range modes {
		if i > 0 {
			fmt.Fprintln(a.out, "Cooling down for 15 seconds...")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(15 * time.Second):
			}
			if err := h.refreshDevice(ctx); err != nil {
				return err
			}
			if h.device.ID != device.ID || h.device.Name != device.Name {
				return fmt.Errorf("device changed from %s to %s; repeat --tune when the device is available", device, h.device)
			}
		}
		a.cfg.Spec = mode
		speed, err := measureModel(ctx, h, m, want, *runs, *promptTokens, *decodeTokens, *tune)
		if err != nil {
			if i == 0 || ctx.Err() != nil {
				return err
			}
			fmt.Fprintf(a.errw, "Skipping %s: %v\n", mode, err)
			continue
		}
		if i == 0 {
			baseline = speed
		}
		if speed > best && speed >= 1.05*baseline {
			best, winner = speed, mode
		}
	}
	if *tune {
		if err := os.WriteFile(h.tuningPath(m, want), []byte(winner+"\n"), 0o600); err != nil {
			return fmt.Errorf("save tuning result: %w", err)
		}
		fmt.Fprintf(a.out, "Saved %s for this model, engine, hardware and context (used when spec is auto).\n", winner)
	}
	return nil
}

func measureModel(ctx context.Context, h *host, m catalog.Model, want, runs, promptTokens, decodeTokens int, tuning bool) (float64, error) {
	a := h.a
	w := a.out
	vramBefore := freeVRAM(h.info, h.device.Name)
	fmt.Fprintf(w, "Loading %s (spec: %s) ...\n", m.Label(), a.cfg.Spec)
	t0 := time.Now()
	eng, err := h.start(ctx, m, want, nil, func(s string) { fmt.Fprintln(w, " ", s) })
	if err != nil {
		return 0, fmt.Errorf("the model could not be started: %w", err)
	}
	defer h.stop()
	load := time.Since(t0)
	if tuning && eng.Ctx != want {
		return 0, fmt.Errorf("context reduced; repeat --tune with --ctx %d", eng.Ctx)
	}
	if a.cfg.Spec != "none" && !slices.Contains(h.srv.Args, "--spec-type") {
		return 0, fmt.Errorf("engine fell back without %s; result not comparable", a.cfg.Spec)
	}
	if _, err := runBench(ctx, eng.Client, benchWrite, 8, false); err != nil {
		return 0, err
	}
	prefill, err := averageBench(ctx, eng.Client, runs, benchPrompt(promptTokens), 8, true)
	if err != nil {
		return 0, err
	}
	write, err := averageBench(ctx, eng.Client, runs, benchWrite, decodeTokens, false)
	if err != nil {
		return 0, err
	}
	rewrite, err := averageBench(ctx, eng.Client, runs, benchRewrite, decodeTokens, false)
	if err != nil {
		return 0, err
	}

	ramMiB := proc.WorkingSetMiB(h.srv.PID())
	vramUsed := 0
	if before, after := vramBefore, freeVRAM(hw.Probe(ctx), h.device.Name); before > 0 && after > 0 && before > after {
		vramUsed = before - after
	}
	where := h.device.String()
	fmt.Fprintf(w, "\nBenchmark: %s on %s, %dK context, speculative decoding %s\n", m.Label(), where, eng.Ctx/1024, a.cfg.Spec)
	fmt.Fprintf(w, "  Load       %6.1f s\n", load.Seconds())
	fmt.Fprintf(w, "  Prefill    %6.0f tok/s   (%d-token prompt, first token after %.1f s)\n", prefill.PrefillTPS, prefill.PromptN, prefill.TTFT.Seconds())
	fmt.Fprintf(w, "  Follow-up  %6d cached tokens\n", prefill.Cached)
	fmt.Fprintf(w, "  Write      %6.1f tok/s   (new code, %d tokens)\n", write.DecodeTPS, write.DecodeN)
	fmt.Fprintf(w, "  Rewrite    %6.1f tok/s   (editing existing code, %d tokens)\n", rewrite.DecodeTPS, rewrite.DecodeN)
	if ramMiB > 0 {
		fmt.Fprintf(w, "  Memory     engine holds %.1f GiB of RAM", float64(ramMiB)/1024)
		if vramUsed > 0 {
			fmt.Fprintf(w, ", GPU memory in use grew by %.1f GiB", float64(vramUsed)/1024)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "  Flags      %s\n", strings.Join(visibleArgs(h.srv.Args), " "))

	f, err := os.OpenFile(filepath.Join(a.paths.Logs, "bench.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	err = json.NewEncoder(f).Encode(map[string]any{
		"time": time.Now().Format(time.RFC3339), "model": m.ID, "device": where, "ctx": eng.Ctx, "spec": a.cfg.Spec,
		"engine": filepath.Base(filepath.Dir(h.exe)), "cached_tokens": prefill.Cached, "runs": runs,
		"load_s": load.Seconds(), "prefill_tps": prefill.PrefillTPS, "prefill_tokens": prefill.PromptN,
		"ttft_s": prefill.TTFT.Seconds(), "write_tps": write.DecodeTPS, "rewrite_tps": rewrite.DecodeTPS,
		"ram_mib": ramMiB, "vram_mib": vramUsed, "flags": visibleArgs(h.srv.Args),
	})
	if err := errors.Join(err, f.Close()); err != nil {
		return 0, fmt.Errorf("record benchmark: %w", err)
	}
	// Compare time for equal amounts of writing and rewriting.
	return 2 / (1/write.DecodeTPS + 1/rewrite.DecodeTPS), nil
}

func freeVRAM(info hw.Info, name string) int {
	for _, g := range info.GPUs {
		if name != "" && g.Name == name {
			return g.FreeMiB
		}
	}
	return 0
}

// visibleArgs is the engine command line without the model path, the address and the key.
func visibleArgs(args []string) []string {
	skip := map[string]bool{"-m": true, "--host": true, "--port": true, "--api-key": true}
	var out []string
	for i := 0; i < len(args); i++ {
		if skip[args[i]] {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// averageBench averages several measured requests of one kind.
func averageBench(ctx context.Context, c *llm.Client, runs int, text string, maxTokens int, followUp bool) (benchResult, error) {
	var sum benchResult
	for i := 0; i < runs; i++ {
		r, err := runBench(ctx, c, text, maxTokens, followUp)
		if err != nil {
			return benchResult{}, err
		}
		sum.TTFT += r.TTFT
		sum.PromptN += r.PromptN
		sum.PrefillTPS += r.PrefillTPS
		sum.DecodeN += r.DecodeN
		sum.DecodeTPS += r.DecodeTPS
		sum.Cached += r.Cached
	}
	n := float64(runs)
	sum.TTFT = time.Duration(float64(sum.TTFT) / n)
	sum.PromptN /= runs
	sum.DecodeN /= runs
	sum.PrefillTPS /= n
	sum.DecodeTPS /= n
	sum.Cached /= runs
	return sum, nil
}

// runBench sends one request and measures it. A unique tag leads every prompt so the engine's prompt
// cache (and earlier output, which speculative decoding could copy) cannot shortcut the next run.
func runBench(ctx context.Context, c *llm.Client, text string, maxTokens int, followUp bool) (benchResult, error) {
	text = fmt.Sprintf("[run %d]\n%s", time.Now().UnixNano(), text)
	start := time.Now()
	var first time.Duration
	mark := func(string) {
		if first == 0 {
			first = time.Since(start)
		}
	}
	req := llm.Request{
		Messages:  []llm.Message{{Role: "user", Content: text}},
		Sampling:  llm.Sampling{TopP: 1, TopK: 1},
		MaxTokens: maxTokens,
		Template:  map[string]any{"enable_thinking": false},
	}
	resp, err := c.Chat(ctx, req, llm.Handler{OnText: mark, OnReasoning: mark})
	if err != nil {
		return benchResult{}, err
	}
	if first == 0 || resp.Timings.PromptN <= 0 || resp.Timings.PromptPerSecond <= 0 || (!followUp && resp.Timings.PredictedPerSec <= 0) {
		return benchResult{}, errors.New("engine returned no output or incomplete benchmark timings")
	}
	var cached int
	if followUp {
		req.Messages = append(req.Messages, resp.Message, llm.Message{Role: "user", Content: "Say OK again."})
		next, err := c.Chat(ctx, req, llm.Handler{})
		if err != nil {
			return benchResult{}, err
		}
		cached = max(next.Timings.CacheN, next.Usage.CachedTokens)
	}
	return benchResult{
		Cached:     cached,
		TTFT:       first,
		PromptN:    resp.Timings.PromptN,
		PrefillTPS: resp.Timings.PromptPerSecond,
		DecodeN:    resp.Timings.PredictedN,
		DecodeTPS:  resp.Timings.PredictedPerSec,
	}, nil
}

const benchWrite = "Write a Go implementation of an LRU cache with generics, with comments and a table-driven test. Do not stop early."

// benchRewrite asks for existing code back with one change, the way an agent edits a file.
const benchRewrite = "Reproduce this Go code exactly, only renaming the function Total to Sum. Output only the code.\n\n" +
	"```go\npackage cart\n\n" +
	"// Item is one line of an order.\ntype Item struct {\n\tName  string\n\tPrice float64\n\tQty   int\n}\n\n" +
	"// Total adds up the price of every item in the cart.\nfunc Total(items []Item) float64 {\n\tvar sum float64\n\tfor _, it := range items {\n\t\tsum += it.Price * float64(it.Qty)\n\t}\n\treturn sum\n}\n\n" +
	"// Discount applies a percentage discount to an amount.\nfunc Discount(amount, percent float64) float64 {\n\tif percent <= 0 {\n\t\treturn amount\n\t}\n\tif percent >= 100 {\n\t\treturn 0\n\t}\n\treturn amount * (100 - percent) / 100\n}\n```"

// benchPrompt builds source-code-like text of roughly n tokens that ends with a one-word question.
func benchPrompt(n int) string {
	var b strings.Builder
	b.WriteString("Read this code and answer with the single word OK.\n\n")
	for i := 0; b.Len() < n*3; i++ {
		fmt.Fprintf(&b, "func handler%d(ctx context.Context, in Request%d) (Result, error) { return Result{ID: %d, Name: \"item-%d\"}, nil }\n", i, i%17, i*7, i)
	}
	b.WriteString("\nReply with the single word OK.")
	return b.String()
}
