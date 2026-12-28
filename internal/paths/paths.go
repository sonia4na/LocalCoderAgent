// Package paths decides where lca keeps its engine, models, caches and config.
package paths

import (
	"os"
	"path/filepath"
	"runtime"
)

// PortableMarker is a file placed next to lca.exe to keep all data in ./data beside it.
const PortableMarker = "lca.portable"

const appDir = "LocalCoderAgent"

// Paths holds every directory lca reads or writes. All fields are absolute.
type Paths struct {
	Home      string // data root
	ConfigDir string // directory containing config.json
	Engine    string // Home/engine/<build>/<variant>
	Models    string // Home/models/<family>/<quant>
	Cache     string // Home/cache
	Downloads string // Home/cache/downloads (resumable partials and archives)
	Logs      string // Home/logs
	Sessions  string // Home/sessions/<project-hash>
	Portable  bool
}

// Resolve picks the layout. Priority: LCA_HOME, portable marker next to the executable, OS default.
func Resolve(exeDir string, getenv func(string) string) Paths {
	var home, cfg string
	portable := false
	switch {
	case getenv("LCA_HOME") != "":
		home = abs(getenv("LCA_HOME"))
		cfg = home
	case exeDir != "" && fileExists(filepath.Join(exeDir, PortableMarker)):
		home = filepath.Join(exeDir, "data")
		cfg = home
		portable = true
	default:
		home, cfg = osDefaults(getenv)
	}
	p := Paths{
		Home:      home,
		ConfigDir: cfg,
		Engine:    filepath.Join(home, "engine"),
		Models:    filepath.Join(home, "models"),
		Cache:     filepath.Join(home, "cache"),
		Downloads: filepath.Join(home, "cache", "downloads"),
		Logs:      filepath.Join(home, "logs"),
		Sessions:  filepath.Join(home, "sessions"),
		Portable:  portable,
	}
	if d := getenv("LCA_MODELS_DIR"); d != "" {
		p.Models = abs(d)
	}
	return p
}

// ConfigFile is the user-level config path.
func (p Paths) ConfigFile() string { return filepath.Join(p.ConfigDir, "config.json") }

// Ensure creates the directories lca writes to.
func (p Paths) Ensure() error {
	for _, d := range []string{p.Home, p.ConfigDir, p.Engine, p.Models, p.Downloads, p.Logs, p.Sessions} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func osDefaults(getenv func(string) string) (home, cfg string) {
	switch runtime.GOOS {
	case "windows":
		local := getenv("LOCALAPPDATA")
		if local == "" {
			local = filepath.Join(userHome(getenv), "AppData", "Local")
		}
		roaming := getenv("APPDATA")
		if roaming == "" {
			roaming = filepath.Join(userHome(getenv), "AppData", "Roaming")
		}
		return filepath.Join(local, appDir), filepath.Join(roaming, appDir)
	case "darwin":
		base := filepath.Join(userHome(getenv), "Library", "Application Support", appDir)
		return base, base
	default:
		data := getenv("XDG_DATA_HOME")
		if data == "" {
			data = filepath.Join(userHome(getenv), ".local", "share")
		}
		conf := getenv("XDG_CONFIG_HOME")
		if conf == "" {
			conf = filepath.Join(userHome(getenv), ".config")
		}
		return filepath.Join(data, appDir), filepath.Join(conf, appDir)
	}
}

func userHome(getenv func(string) string) string {
	for _, k := range []string{"USERPROFILE", "HOME"} {
		if v := getenv(k); v != "" {
			return v
		}
	}
	h, _ := os.UserHomeDir()
	return h
}

func abs(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
