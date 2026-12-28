// Package config holds user settings with the precedence
// flags > env > project .lca/config.json > user config > defaults.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Config is the full settings set. Zero-valued JSON fields never override earlier layers because each
// layer is decoded on top of the previous result.
type Config struct {
	Model        string `json:"model"`          // "auto", a catalog id, or a path to a .gguf
	Engine       string `json:"engine"`         // "auto", "cuda", "vulkan", "cpu"
	Ctx          int    `json:"ctx"`            // context tokens; 0 = auto (128K, reduced by the engine if needed)
	Effort       string `json:"effort"`         // off | low | high | xhigh
	Mode         string `json:"mode"`           // ask | edit | yolo
	Spec         string `json:"spec"`           // auto | mtp | ngram | none (speculative decoding)
	MaxToolCalls int    `json:"max_tool_calls"` // per user turn
	Offline      bool   `json:"offline"`        // refuse all non-loopback network use
	ModelsDir    string `json:"models_dir"`     // overrides the models directory
	NoColor      bool   `json:"no_color"`
}

// Defaults returns the built-in values.
func Defaults() Config {
	return Config{
		Model:        "auto",
		Engine:       "auto",
		Effort:       "high",
		Mode:         "ask",
		Spec:         "auto",
		MaxToolCalls: 60,
	}
}

var (
	efforts = []string{"off", "low", "high", "xhigh"}
	modes   = []string{"ask", "edit", "yolo"}
	engines = []string{"auto", "cuda", "vulkan", "cpu"}
	specs   = []string{"auto", "mtp", "ngram", "none"}
)

// Validate reports the first invalid setting.
func (c Config) Validate() error {
	if !in(c.Effort, efforts) {
		return fmt.Errorf("effort %q is invalid (use %s)", c.Effort, strings.Join(efforts, ", "))
	}
	if !in(c.Mode, modes) {
		return fmt.Errorf("mode %q is invalid (use %s)", c.Mode, strings.Join(modes, ", "))
	}
	if !in(c.Engine, engines) {
		return fmt.Errorf("engine %q is invalid (use %s)", c.Engine, strings.Join(engines, ", "))
	}
	if !in(c.Spec, specs) {
		return fmt.Errorf("spec %q is invalid (use %s)", c.Spec, strings.Join(specs, ", "))
	}
	if c.Ctx < 0 || (c.Ctx > 0 && c.Ctx < 2048) {
		return fmt.Errorf("ctx %d is invalid (0 for auto, or at least 2048)", c.Ctx)
	}
	if c.MaxToolCalls < 1 {
		return fmt.Errorf("max_tool_calls must be at least 1")
	}
	return nil
}

func in(v string, set []string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

// Load layers defaults, the user file and the project file (project may be "").
func Load(userFile, projectFile string) (Config, error) {
	c := Defaults()
	for _, f := range []string{userFile, projectFile} {
		if f == "" {
			continue
		}
		if err := mergeFile(&c, f); err != nil {
			return c, err
		}
	}
	return c, nil
}

func mergeFile(c *Config, path string) error {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// ApplyEnv overlays LCA_* environment variables.
func ApplyEnv(c *Config, getenv func(string) string) error {
	for _, k := range Keys() {
		if v := getenv("LCA_" + strings.ToUpper(k)); v != "" {
			if err := Set(c, k, v); err != nil {
				return fmt.Errorf("LCA_%s: %w", strings.ToUpper(k), err)
			}
		}
	}
	return nil
}

// Keys lists settable keys in a stable order.
func Keys() []string {
	k := []string{"model", "engine", "ctx", "effort", "mode", "spec", "max_tool_calls", "offline", "models_dir", "no_color"}
	sort.Strings(k)
	return k
}

// Get returns a setting as text.
func Get(c Config, key string) (string, error) {
	switch key {
	case "model":
		return c.Model, nil
	case "engine":
		return c.Engine, nil
	case "ctx":
		return strconv.Itoa(c.Ctx), nil
	case "effort":
		return c.Effort, nil
	case "mode":
		return c.Mode, nil
	case "spec":
		return c.Spec, nil
	case "max_tool_calls":
		return strconv.Itoa(c.MaxToolCalls), nil
	case "offline":
		return strconv.FormatBool(c.Offline), nil
	case "models_dir":
		return c.ModelsDir, nil
	case "no_color":
		return strconv.FormatBool(c.NoColor), nil
	}
	return "", fmt.Errorf("unknown setting %q (known: %s)", key, strings.Join(Keys(), ", "))
}

// Set parses and assigns a setting.
func Set(c *Config, key, val string) error {
	var err error
	switch key {
	case "model":
		c.Model = val
	case "engine":
		c.Engine = val
	case "ctx":
		c.Ctx, err = strconv.Atoi(val)
	case "effort":
		c.Effort = val
	case "mode":
		c.Mode = val
	case "spec":
		c.Spec = val
	case "max_tool_calls":
		c.MaxToolCalls, err = strconv.Atoi(val)
	case "offline":
		c.Offline, err = strconv.ParseBool(val)
	case "models_dir":
		c.ModelsDir = val
	case "no_color":
		c.NoColor, err = strconv.ParseBool(val)
	default:
		return fmt.Errorf("unknown setting %q (known: %s)", key, strings.Join(Keys(), ", "))
	}
	if err != nil {
		return fmt.Errorf("%s: %q is not a valid value", key, val)
	}
	return c.Validate()
}

// SaveKey writes a single key to a config file, preserving any other keys already in it.
func SaveKey(path, key, val string) error {
	var raw map[string]any
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &raw); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	if raw == nil {
		raw = map[string]any{}
	}
	probe := Defaults()
	if err := Set(&probe, key, val); err != nil {
		return err
	}
	typed, _ := json.Marshal(probe)
	var all map[string]any
	_ = json.Unmarshal(typed, &all)
	raw[key] = all[key]
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}
