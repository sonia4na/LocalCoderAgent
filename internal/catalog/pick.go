package catalog

import (
	"errors"
	"fmt"

	"github.com/sonia4na/LocalCoderAgent/internal/hw"
)

// Budget is how much memory lca believes it can use.
type Budget struct {
	RAMGiB     float64 // usable system RAM after the reserve
	VRAMGiB    float64 // free memory of the best discrete GPU
	ReserveGiB float64
	UsableGiB  float64 // RAM + VRAM
}

// Candidate is one rung of the selection ladder with the verdict.
type Candidate struct {
	Model   Model
	Ctx     int // context length the verdict is for
	NeedGiB float64
	Fits    bool
	Reason  string
}

// Decision is the result of Pick.
type Decision struct {
	Model      Model
	Ctx        int // context length to start the engine with
	Budget     Budget
	Candidates []Candidate
	Notes      []string
}

// MinCtx is the smallest context Pick will shrink to before moving to a smaller model.
const MinCtx = 32768

// PickInput describes the computer and the user's constraints.
type PickInput struct {
	Info        hw.Info
	Ctx         int              // 0 = each model's default context
	DiskFreeGiB float64          // free space where models are stored; 0 = unknown
	Installed   func(Model) bool // optional; installed models need no free disk
	Only        func(Model) bool // optional filter, e.g. exclude a family
}

// ComputeBudget turns hardware facts into a usable memory budget. RAM is capped by what is free right now
// plus a quarter of the total, so a computer that is momentarily full does not flip to a smaller model,
// but one that is genuinely short does.
func ComputeBudget(info hw.Info) Budget {
	total := float64(info.RAMTotalMiB) / 1024
	avail := float64(info.RAMFreeMiB) / 1024
	reserve := max(3.0, 0.15*total)
	ram := total - reserve
	if limit := avail + 0.25*total; limit < ram {
		ram = limit
	}
	ram = max(ram, 0)
	var vram float64
	if g := info.BestGPU(); g != nil {
		if g.FreeMeasured {
			vram = float64(max(g.FreeMiB-hw.GPUReserveMiB, 0)) / 1024
		} else {
			free := float64(g.FreeMiB)
			if free <= 0 {
				free = 0.85 * float64(g.TotalMiB)
			}
			vram = max(free/1024-0.5, 0)
		}
	}
	return Budget{RAMGiB: ram, VRAMGiB: vram, ReserveGiB: reserve, UsableGiB: ram + vram}
}

// Pick chooses the best automatic model that fits: flagship quants first, then smaller models.
// A model is first tried at its default context and then at half of it, down to MinCtx, so a slightly
// short computer keeps the stronger model with a smaller window instead of dropping to a weaker one.
func Pick(in PickInput) (Decision, error) {
	b := ComputeBudget(in.Info)
	d := Decision{Budget: b}
	limit := 0.9 * b.UsableGiB
	chosen := -1
	for _, m := range models {
		if !m.Auto || (in.Only != nil && !in.Only(m)) {
			continue
		}
		ctxs := []int{in.Ctx}
		if in.Ctx <= 0 {
			ctxs = ctxs[:0]
			for c := m.DefaultCtx(); c >= MinCtx; c /= 2 {
				ctxs = append(ctxs, c)
			}
			if len(ctxs) == 0 {
				ctxs = []int{m.DefaultCtx()}
			}
		}
		c := Candidate{Model: m, Ctx: ctxs[0], NeedGiB: m.NeedGiB(ctxs[0])}
		for _, ctx := range ctxs {
			c.Ctx, c.NeedGiB = ctx, m.NeedGiB(ctx)
			if c.NeedGiB <= limit {
				break
			}
		}
		switch {
		case c.NeedGiB > limit:
			c.Reason = fmt.Sprintf("needs %.1f GiB of memory, %.1f GiB available", c.NeedGiB, limit)
		case in.DiskFreeGiB > 0 && !(in.Installed != nil && in.Installed(m)) && m.TotalGiB()+10 > in.DiskFreeGiB:
			c.Reason = fmt.Sprintf("needs %.0f GiB of free disk space, %.0f GiB free", m.TotalGiB()+10, in.DiskFreeGiB)
		default:
			c.Fits = true
			c.Reason = fmt.Sprintf("needs %.1f GiB with a %dK context, %.1f GiB available", c.NeedGiB, c.Ctx/1024, limit)
		}
		d.Candidates = append(d.Candidates, c)
		if c.Fits && chosen < 0 {
			chosen = len(d.Candidates) - 1
		}
	}
	if len(d.Candidates) == 0 {
		return d, errors.New("no models in the catalog")
	}
	if chosen < 0 {
		chosen = len(d.Candidates) - 1
		d.Notes = append(d.Notes, "This computer is below the recommended memory for every model; the smallest one will be slow or may not load.")
	}
	d.Model, d.Ctx = d.Candidates[chosen].Model, d.Candidates[chosen].Ctx
	if d.Model.Role == "mid" || d.Model.Role == "tiny" {
		d.Notes = append(d.Notes, "A larger model needs more memory or disk than is available; results with this one are more limited.")
	}
	return d, nil
}
