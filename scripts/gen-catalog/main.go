// Command gen-catalog regenerates internal/catalog/models.json from the Hugging Face API.
// Sizes and SHA-256 digests come from the repository's LFS metadata, so the shipped catalog can verify
// every download. Run it from the repository root: go run ./scripts/gen-catalog
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

type file struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type model struct {
	ID            string  `json:"id"`
	Family        string  `json:"family"`
	Name          string  `json:"name"`
	Quant         string  `json:"quant"`
	Repo          string  `json:"repo"`
	Role          string  `json:"role"`
	Auto          bool    `json:"auto"`
	Default       bool    `json:"default,omitempty"`
	Files         []file  `json:"files"`
	ResidentGiB   float64 `json:"resident_gib"`
	EngramGiB     float64 `json:"engram_gib,omitempty"`
	CtxNative     int     `json:"ctx_native"`
	CtxDefault    int     `json:"ctx_default"`
	KVKiBPerToken float64 `json:"kv_kib_per_token"`
	MoE           bool    `json:"moe,omitempty"`
	Engram        bool    `json:"engram,omitempty"`
	MTP           bool    `json:"mtp,omitempty"`
	Verified      bool    `json:"verified,omitempty"`
	Notes         string  `json:"notes,omitempty"`
}

type family struct {
	id, name, repo, role string
	ctxNative, ctxDef    int
	kv                   float64
	moe, engram, mtp     bool
	flat                 bool // single-file quants in the repo root instead of one directory per quant
	prefix               string
	quants               []quant
	notes                string
}

type quant struct {
	name     string
	auto     bool
	isDef    bool
	verified bool
}

// Order matters: auto-selected entries are tried top to bottom.
var families = []family{
	{
		id: "qwen4-35b-a3b", name: "Qwen4-35B-A3B", repo: "unsloth/Qwen4-35B-A3B-GGUF", role: "flagship",
		ctxNative: 1048576, ctxDef: 131072, kv: 20, moe: true, engram: true, mtp: true,
		notes: "Mixture-of-experts, about 3.8B parameters active per token. Shard 2 is the engram table and stays on disk/RAM.",
		quants: []quant{
			{name: "UD-Q4_K_XL", auto: true, isDef: true},
			{name: "UD-IQ4_XS", auto: true},
			{name: "UD-Q3_K_XL", auto: true},
			{name: "UD-IQ3_XXS", auto: true},
			{name: "UD-Q6_K"},
			{name: "UD-IQ2_XXS"},
		},
	},
	{
		id: "qwen3.5-9b", name: "Qwen3.5-9B", repo: "unsloth/Qwen3.5-9B-GGUF", role: "mid", flat: true, prefix: "Qwen3.5-9B-",
		ctxNative: 262144, ctxDef: 65536, kv: 24,
		notes:  "Dense model for computers with limited memory.",
		quants: []quant{{name: "UD-Q4_K_XL", auto: true, isDef: true}},
	},
	{
		id: "qwen3.5-4b", name: "Qwen3.5-4B", repo: "unsloth/Qwen3.5-4B-GGUF", role: "starter", flat: true, prefix: "Qwen3.5-4B-",
		ctxNative: 262144, ctxDef: 65536, kv: 16,
		notes:  "Small and quick; used first while a larger model downloads.",
		quants: []quant{{name: "UD-Q4_K_XL", auto: true, isDef: true, verified: true}},
	},
	{
		id: "qwen3.5-2b", name: "Qwen3.5-2B", repo: "unsloth/Qwen3.5-2B-GGUF", role: "tiny", flat: true, prefix: "Qwen3.5-2B-",
		ctxNative: 262144, ctxDef: 32768, kv: 12,
		notes:  "Last resort for very small computers; expect simple edits only.",
		quants: []quant{{name: "UD-Q4_K_XL", auto: true, isDef: true}},
	},
}

type treeEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

func tree(c *http.Client, repo, dir string) ([]treeEntry, error) {
	u := "https://huggingface.co/api/models/" + repo + "/tree/main"
	if dir != "" {
		u += "/" + dir
	}
	resp, err := c.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("%s: %s %s", u, resp.Status, b)
	}
	var t []treeEntry
	return t, json.NewDecoder(resp.Body).Decode(&t)
}

func gib(n int64) float64 { return float64(int64(float64(n)/(1<<30)*100+0.5)) / 100 }

func main() {
	out := flag.String("o", "internal/catalog/models.json", "output file")
	flag.Parse()
	c := &http.Client{Timeout: 60 * time.Second}
	var all []model
	for _, f := range families {
		for _, q := range f.quants {
			dir, want := q.name, ""
			if f.flat {
				dir, want = "", f.prefix+q.name+".gguf"
			}
			entries, err := tree(c, f.repo, dir)
			if err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
			m := model{
				ID: f.id + ":" + q.name, Family: f.id, Name: f.name, Quant: q.name, Repo: f.repo, Role: f.role,
				Auto: q.auto, Default: q.isDef, CtxNative: f.ctxNative, CtxDefault: f.ctxDef, KVKiBPerToken: f.kv,
				MoE: f.moe, Engram: f.engram, MTP: f.mtp, Verified: q.verified, Notes: f.notes,
			}
			for _, e := range entries {
				if e.Type != "file" || !strings.HasSuffix(e.Path, ".gguf") || e.LFS == nil {
					continue
				}
				if want != "" && e.Path != want {
					continue
				}
				m.Files = append(m.Files, file{Path: e.Path, Size: e.LFS.Size, SHA256: e.LFS.OID})
			}
			sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
			if len(m.Files) == 0 {
				fmt.Fprintf(os.Stderr, "error: no files for %s\n", m.ID)
				os.Exit(1)
			}
			m.ResidentGiB = gib(m.Files[0].Size)
			if len(m.Files) > 1 && f.engram {
				var rest int64
				for _, x := range m.Files[1:] {
					rest += x.Size
				}
				m.EngramGiB = gib(rest)
			}
			fmt.Printf("%-34s %d file(s) %.2f GiB resident", m.ID, len(m.Files), m.ResidentGiB)
			if m.EngramGiB > 0 {
				fmt.Printf(" + %.2f engram", m.EngramGiB)
			}
			fmt.Println(" ", path.Base(m.Files[0].Path))
			all = append(all, m)
		}
	}
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	fmt.Println("wrote", *out)
}
