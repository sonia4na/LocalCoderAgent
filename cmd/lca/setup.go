package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/catalog"
	"github.com/sonia4na/LocalCoderAgent/internal/dl"
	"github.com/sonia4na/LocalCoderAgent/internal/engine"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
	"github.com/sonia4na/LocalCoderAgent/internal/netguard"
	"github.com/sonia4na/LocalCoderAgent/internal/ui"
)

// slowLink is the download time above which the first run offers the small model to start with.
const slowLink = 10 * time.Minute

// ask puts a yes/no question to the user; Enter takes the default.
func ask(a *app, question string, def bool) bool {
	return confirmChoice(os.Stdin, a.out, question, def, false) == "yes"
}

func confirmChoice(in io.Reader, out io.Writer, question string, def, allowFull bool) string {
	hint := "[Y/n]"
	if allowFull {
		hint = "[Y/n/full]"
	} else if !def {
		hint = "[y/N]"
	}
	r := bufio.NewReader(in)
	for {
		fmt.Fprintf(out, "%s %s ", question, hint)
		line, err := r.ReadString('\n')
		if err != nil {
			fmt.Fprintln(out, "Input closed; skipped.")
			return "no"
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return "yes"
		case "n", "no":
			return "no"
		case "full":
			if allowFull {
				return "full"
			}
		case "":
			if def {
				return "yes"
			}
			return "no"
		}
	}
}

// measureLink downloads a few seconds of the model to learn the real download speed (bytes/second).
func measureLink(ctx context.Context, a *app, m catalog.Model) (float64, error) {
	if len(m.Files) == 0 {
		return 0, errors.New("model has no files")
	}
	const sample = 64 << 20
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, catalog.FileURL(m.Repo, m.Files[0].Path), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Range", "bytes=0-"+strconv.Itoa(sample-1))
	req.Header.Set("User-Agent", "lca")
	connect := time.AfterFunc(15*time.Second, cancel)
	resp, err := netguard.DownloadClient(a.cfg.Offline).Do(req)
	connect.Stop()
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("the download server answered %s", resp.Status)
	}
	start := time.Now()
	stop := time.AfterFunc(3*time.Second, cancel)
	defer stop.Stop()
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, sample))
	el := time.Since(start).Seconds()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if n < 64<<10 || el <= 0 {
		return 0, errors.New("the download server sent almost nothing")
	}
	return float64(n) / el, nil
}

func etaOf(bytes int64, rate float64) time.Duration {
	if rate <= 0 {
		return 0
	}
	return time.Duration(float64(bytes) / rate * float64(time.Second))
}

func hardwareLine(a *app, info hw.Info) string {
	parts := []string{}
	if g := info.BestGPU(); g != nil {
		parts = append(parts, fmt.Sprintf("%s (%.0f GiB)", g.Name, float64(g.TotalMiB)/1024))
	}
	parts = append(parts, fmt.Sprintf("%.0f GiB RAM", float64(info.RAMTotalMiB)/1024))
	if info.CPUName != "" {
		parts = append(parts, info.CPUName)
	}
	parts = append(parts, fmt.Sprintf("%.0f GiB free for models", hw.FreeDiskGiB(a.paths.Models)))
	return strings.Join(parts, " · ")
}

// firstRun gets a computer with no model ready to run: it shows the plan, measures the link and, when the best
// model would take long to download, offers to start with the small one while the best one downloads in
// the background. The returned bgPull is nil when nothing is downloading.
func firstRun(ctx context.Context, a *app, info hw.Info, cands []engine.Variant, st ui.Style, yes bool) (*bgPull, error) {
	w := a.out
	if a.cfg.Offline {
		return nil, fmt.Errorf("no model is installed and offline mode is on (%w). Copy one over with: lca import <file.gguf>", netguard.ErrOffline)
	}
	d, err := recommend(a, info)
	if err != nil {
		return nil, err
	}
	rec := d.Model
	fmt.Fprintln(w, st.Bold("Welcome. Setting up a coding model on this computer (one time only)."))
	fmt.Fprintln(w)
	label := func(k, v string) { fmt.Fprintf(w, " %s  %s\n", st.Dim(fmt.Sprintf("%-8s", k)), v) }
	label("Hardware", hardwareLine(a, info))
	label("Plan", fmt.Sprintf("%s  %s download, about %.0f GiB of memory while running", rec.Label(), gibStr(rec.TotalGiB()), rec.NeedGiB(d.Ctx)))
	for _, n := range d.Notes {
		label("Note", n)
	}
	if len(cands) > 0 && !engine.Installed(a.paths.Engine, cands[0]) {
		label("Engine", fmt.Sprintf("llama.cpp %s (%s), %s", engine.Build, cands[0].ID, humanBytes(cands[0].DownloadSize())))
	}

	starter, ok := catalog.Find("starter")
	canStartSmall := ok && rec.Role != "starter" && rec.Role != "tiny" && fits(d, starter)
	if canStartSmall {
		label("Optional", fmt.Sprintf("On slow links, start with %s (extra %s) while %s downloads. Type full to skip the starter.", starter.Name, gibStr(starter.TotalGiB()), rec.Name))
	}
	if !yes {
		switch confirmChoice(os.Stdin, w, "Check download speed and start setup?", true, canStartSmall) {
		case "no":
			return nil, errors.New("setup cancelled; no download started. Run lca to set up later")
		case "full":
			canStartSmall = false
		}
	}
	rate, err := measureLink(ctx, a, rec)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("cannot reach the model download server (%v). Connect to the internet once to download a model, or copy one over with: lca import <file.gguf>", err)
	}
	eta := etaOf(rec.RemainingBytes(a.paths.Models), rate)
	label("Link", fmt.Sprintf("measured %.1f MB/s, so about %s", rate/1e6, humanDuration(eta)))
	fmt.Fprintln(w)

	target := rec
	var later *catalog.Model
	if canStartSmall && eta > slowLink {
		when := "verifying cached file"
		if remaining := starter.RemainingBytes(a.paths.Models); remaining > 0 {
			when = "about " + humanDuration(max(time.Second, etaOf(remaining, rate)))
		}
		label("First", fmt.Sprintf("%s (%s), then %s in the background", starter.Name, when, rec.Name))
		target = starter
		later = &rec
	}

	offerInstall(a, yes)
	if _, err := ensureEngine(ctx, a, info, cands); err != nil {
		return nil, err
	}
	if _, err := pullModel(ctx, a, target.ID); err != nil {
		return nil, err
	}
	if later != nil {
		return startBackground(a, *later, "Downloading "+later.Name+" in the background; it will be offered when it is ready."), nil
	}
	return nil, nil
}

func fits(d catalog.Decision, m catalog.Model) bool {
	for _, c := range d.Candidates {
		if c.Model.ID == m.ID {
			return c.Fits
		}
	}
	return false
}

// bgPull downloads a model while the user works. It never prints on its own: the session asks for news
// at the prompt (notices) so the output of a running request is never interrupted.
type bgPull struct {
	model catalog.Model
	root  string

	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	intro    string
	rate     float64
	err      error
	reported int
	told     bool
	quiet    bool
}

// startBackground begins (or resumes) downloading m. intro is shown at the next prompt.
func startBackground(a *app, m catalog.Model, intro string) *bgPull {
	ctx, cancel := context.WithCancel(context.Background())
	b := &bgPull{model: m, root: a.paths.Models, cancel: cancel, done: make(chan struct{}), intro: intro}
	b.reported = b.percent() - b.percent()%25
	go func() {
		defer close(b.done)
		err := catalog.Pull(ctx, m, catalog.PullOptions{
			Root:   a.paths.Models,
			Client: netguard.DownloadClient(a.cfg.Offline),
			OnBytes: func(_ string, p dl.Progress) {
				b.mu.Lock()
				b.rate = p.Rate
				b.mu.Unlock()
			},
		})
		if errors.Is(err, dl.ErrBusy) {
			// Another lca is already fetching this model; leave it to that one.
			b.mu.Lock()
			b.quiet, b.told, b.intro = true, true, ""
			b.mu.Unlock()
		} else if err != nil && !errors.Is(err, context.Canceled) {
			b.mu.Lock()
			b.err = err
			b.mu.Unlock()
		}
	}()
	return b
}

func (b *bgPull) percent() int {
	total := b.model.TotalBytes()
	if total <= 0 {
		return 0
	}
	return int(100 - b.model.RemainingBytes(b.root)*100/total)
}

// notices returns what changed since the last call.
func (b *bgPull) notices() []string {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	if b.intro != "" {
		out = append(out, b.intro)
		b.intro = ""
	}
	if b.told {
		return out
	}
	select {
	case <-b.done:
		b.told = true
		if b.err != nil {
			out = append(out, fmt.Sprintf("The %s download stopped: %v. Run `lca pull %s` to continue it.", b.model.Name, b.err, b.model.ID))
		} else if b.model.Present(b.root) {
			out = append(out, fmt.Sprintf("%s finished downloading. Switch to it with /model %s (it is also what `lca` will use from now on).", b.model.Name, b.model.ID))
		}
	default:
		if pct := b.percent(); pct >= b.reported+25 && pct < 100 {
			b.reported = pct - pct%25
			msg := fmt.Sprintf("Downloading %s in the background: %d%%", b.model.Name, pct)
			if eta := etaOf(b.model.RemainingBytes(b.root), b.rate); eta > 0 {
				msg += ", about " + humanDuration(eta) + " left"
			}
			out = append(out, msg)
		}
	}
	return out
}

// stop pauses the download (it resumes the next time lca starts) and returns a closing note, if any.
func (b *bgPull) stop() string {
	if b == nil {
		return ""
	}
	b.cancel()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	if b.model.Present(b.root) {
		return ""
	}
	b.mu.Lock()
	quiet := b.quiet
	b.mu.Unlock()
	if quiet {
		return ""
	}
	return fmt.Sprintf("The %s download is paused at %d%%. It resumes the next time you start lca.", b.model.Name, b.percent())
}
