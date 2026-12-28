package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/dl"
	"github.com/sonia4na/LocalCoderAgent/internal/hw"
)

// ErrNoSpace means the target drive cannot hold the download.
var ErrNoSpace = errors.New("not enough free disk space")

// FileURL is the download location of a repository file.
func FileURL(repo, path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return "https://huggingface.co/" + repo + "/resolve/main/" + strings.Join(parts, "/")
}

// PullOptions configures Pull.
type PullOptions struct {
	Root     string
	Client   *http.Client
	OnStatus func(msg string)
	OnBytes  func(file string, p dl.Progress)
}

// Pull downloads every missing file of m, resuming partial downloads and verifying checksums.
func Pull(ctx context.Context, m Model, o PullOptions) error {
	if m.Present(o.Root) {
		return nil
	}
	if m.Path != "" || len(m.Files) == 0 {
		return fmt.Errorf("%s cannot be downloaded", m.ID)
	}
	if err := os.MkdirAll(m.Dir(o.Root), 0o755); err != nil {
		return err
	}
	need := float64(m.RemainingBytes(o.Root))/(1<<30) + 1
	if free := hw.FreeDiskGiB(o.Root); free > 0 && free < need {
		return fmt.Errorf("%w: %.1f GiB needed in %s, %.1f GiB free", ErrNoSpace, need, o.Root, free)
	}
	for _, f := range m.Files {
		dest := m.FilePath(o.Root, f)
		if st, err := os.Stat(dest); err == nil && st.Size() == f.Size {
			continue
		}
		if o.OnStatus != nil {
			o.OnStatus("downloading " + f.Name())
		}
		name := f.Name()
		err := dl.Fetch(ctx, dl.Spec{URL: FileURL(m.Repo, f.Path), Dest: dest, Size: f.Size, SHA256: f.SHA256}, dl.Options{
			Client: o.Client,
			OnProgress: func(p dl.Progress) {
				if o.OnBytes != nil {
					o.OnBytes(name, p)
				}
			},
		})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

type hfEntry struct {
	Type string `json:"type"`
	Path string `json:"path"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

func hfTree(ctx context.Context, c *http.Client, repo, dir string) ([]hfEntry, error) {
	u := "https://huggingface.co/api/models/" + repo + "/tree/main"
	if dir != "" {
		u += "/" + dir
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("repository %q was not found on Hugging Face", repo)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("Hugging Face answered %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var t []hfEntry
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&t); err != nil {
		return nil, err
	}
	return t, nil
}

// ResolveHF turns hf:owner/repo:quant into a downloadable model by reading the repository listing.
// The quant selects a directory or a file whose name contains it (for example Q4_K_M).
func ResolveHF(ctx context.Context, c *http.Client, spec string) (Model, error) {
	body := strings.TrimPrefix(strings.TrimPrefix(spec, "hf:"), "HF:")
	repo, quant, _ := strings.Cut(body, ":")
	if strings.Count(repo, "/") != 1 {
		return Model{}, fmt.Errorf("%q is not of the form hf:owner/repo:quant", spec)
	}
	root, err := hfTree(ctx, c, repo, "")
	if err != nil {
		return Model{}, err
	}
	var ggufs []hfEntry
	var dirs []string
	for _, e := range root {
		switch {
		case e.Type == "directory":
			dirs = append(dirs, e.Path)
		case e.Type == "file" && strings.HasSuffix(strings.ToLower(e.Path), ".gguf") && e.LFS != nil && !strings.Contains(strings.ToLower(e.Path), "mmproj"):
			ggufs = append(ggufs, e)
		}
	}
	if quant == "" {
		var opts []string
		for _, g := range ggufs {
			opts = append(opts, g.Path)
		}
		opts = append(opts, dirs...)
		sort.Strings(opts)
		return Model{}, fmt.Errorf("say which quantization you want, e.g. %s:Q4_K_M. Available: %s", spec, strings.Join(opts, ", "))
	}
	var chosen []hfEntry
	for _, d := range dirs {
		if strings.EqualFold(d, quant) {
			sub, err := hfTree(ctx, c, repo, d)
			if err != nil {
				return Model{}, err
			}
			for _, e := range sub {
				if e.Type == "file" && strings.HasSuffix(strings.ToLower(e.Path), ".gguf") && e.LFS != nil {
					chosen = append(chosen, e)
				}
			}
		}
	}
	if len(chosen) == 0 {
		for _, g := range ggufs {
			if strings.Contains(strings.ToLower(g.Path), strings.ToLower(quant)) {
				chosen = append(chosen, g)
			}
		}
	}
	if len(chosen) == 0 {
		return Model{}, fmt.Errorf("no .gguf file matching %q in %s", quant, repo)
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].Path < chosen[j].Path })
	if len(chosen) > 1 {
		// Several matches are fine only when they are the shards of one model.
		for _, e := range chosen {
			if !shardRe.MatchString(e.Path) {
				return Model{}, fmt.Errorf("%q matches several files (%s, ...); be more specific", quant, e.Path)
			}
		}
	}
	m := Model{
		ID: "hf:" + repo + ":" + quant, Family: customFamily(repo), Name: repo, Quant: quant, Repo: repo, Role: "custom",
		CtxDefault: 32768, CtxNative: 32768, KVKiBPerToken: 24,
		Notes: "Custom model; lca uses conservative defaults for it.",
	}
	for _, e := range chosen {
		m.Files = append(m.Files, File{Path: e.Path, Size: e.LFS.Size, SHA256: e.LFS.OID})
	}
	m.ResidentGiB = float64(m.Files[0].Size) / (1 << 30)
	return m, nil
}
