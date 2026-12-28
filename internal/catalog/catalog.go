// Package catalog describes the models lca knows about, chooses one for the current computer and
// manages the downloaded files.
package catalog

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

//go:embed models.json
var rawModels []byte

// File is one downloadable GGUF file (a model may be split into shards).
type File struct {
	Path   string `json:"path"` // path inside the Hugging Face repository
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Name is the file name on disk.
func (f File) Name() string { return path.Base(f.Path) }

// Model is one runnable model file set. The first file is the one passed to llama-server.
type Model struct {
	ID            string  `json:"id"` // family:quant
	Family        string  `json:"family"`
	Name          string  `json:"name"`
	Quant         string  `json:"quant"`
	Repo          string  `json:"repo"`
	Role          string  `json:"role"` // flagship | mid | starter | tiny | custom
	Auto          bool    `json:"auto"` // eligible for automatic selection
	Default       bool    `json:"default,omitempty"`
	Files         []File  `json:"files"`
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

	// Path is set only for a model given as a direct file path; it is never stored in the catalog.
	Path string `json:"-"`
}

var models = mustLoad()

func mustLoad() []Model {
	var m []Model
	if err := json.Unmarshal(rawModels, &m); err != nil {
		panic("catalog: models.json is invalid: " + err.Error())
	}
	return m
}

// All returns every catalog model in preference order.
func All() []Model { return append([]Model(nil), models...) }

// Aliases map friendly names to catalog families.
var aliases = map[string]string{
	"flagship": "qwen4-35b-a3b",
	"qwen4":    "qwen4-35b-a3b",
	"starter":  "qwen3.5-4b",
	"small":    "qwen3.5-4b",
}

// Find looks a model up by id ("family:quant"), family (its default quant) or alias.
func Find(spec string) (Model, bool) {
	s := strings.ToLower(strings.TrimSpace(spec))
	if a, ok := aliases[s]; ok {
		s = a
	}
	fam, q, hasQuant := strings.Cut(s, ":")
	for _, m := range models {
		if m.Family != fam {
			continue
		}
		if hasQuant && strings.EqualFold(m.Quant, q) {
			return m, true
		}
		if !hasQuant && m.Default {
			return m, true
		}
	}
	return Model{}, false
}

// TotalBytes is the combined size of all files.
func (m Model) TotalBytes() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// TotalGiB is TotalBytes in GiB.
func (m Model) TotalGiB() float64 { return float64(m.TotalBytes()) / (1 << 30) }

// Dir is where the model's files live under the models root.
func (m Model) Dir(root string) string { return filepath.Join(root, m.Family, m.Quant) }

// FilePath is the on-disk location of one file.
func (m Model) FilePath(root string, f File) string { return filepath.Join(m.Dir(root), f.Name()) }

// MainPath is the file passed to llama-server (it finds sibling shards itself).
func (m Model) MainPath(root string) string {
	if m.Path != "" {
		return m.Path
	}
	if len(m.Files) == 0 {
		return ""
	}
	return m.FilePath(root, m.Files[0])
}

// KVGiB estimates the KV-cache size for a context length.
func (m Model) KVGiB(ctx int) float64 {
	return float64(ctx) * m.KVKiBPerToken / (1 << 20)
}

// DefaultCtx is the context length lca asks for unless the user chose one.
func (m Model) DefaultCtx() int {
	if m.CtxDefault > 0 {
		return m.CtxDefault
	}
	return 32768
}

// NeedGiB estimates the memory the model needs: weights, KV cache and working space.
func (m Model) NeedGiB(ctx int) float64 {
	if ctx <= 0 {
		ctx = m.DefaultCtx()
	}
	return m.ResidentGiB + m.KVGiB(ctx) + 1.5
}

// Label is a short human description such as "Qwen4-35B-A3B (UD-Q4_K_XL)".
func (m Model) Label() string {
	if m.Quant == "" {
		return m.Name
	}
	return fmt.Sprintf("%s (%s)", m.Name, m.Quant)
}
