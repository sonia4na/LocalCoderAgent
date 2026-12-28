package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sonia4na/LocalCoderAgent/internal/tools"
	"github.com/tailscale/hujson"
)

const editorGroup = "LocalCoderAgent"
const vsKey = "${input:lcaApiKey}"

type editorModel struct {
	id, label string
	window    int
}

type editorChange struct {
	path          string
	before, after []byte
}

func editorPath(vscode bool) (string, error) {
	if vscode {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dir, "Code", "User", "chatLanguageModels.json"), nil
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	path := filepath.Join(dir, "opencode", "opencode.json")
	if _, err := os.Stat(path + "c"); err == nil {
		return path + "c", nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return path, nil
}

func vsCodeGroup(base string, models []editorModel) map[string]any {
	var entries []map[string]any
	for _, m := range models {
		output := min(m.window/4, 8192)
		entries = append(entries, map[string]any{
			"id": m.id, "name": "LCA - " + m.label, "url": base + "/chat/completions",
			"toolCalling": true, "vision": false, "maxInputTokens": m.window - output, "maxOutputTokens": output,
		})
	}
	return map[string]any{"name": editorGroup, "vendor": "customendpoint", "apiType": "chat-completions", "apiKey": vsKey, "models": entries}
}

func openCodeGroup(base, keyPath string, models []editorModel, legacy bool) map[string]any {
	settings := map[string]string{"baseURL": base, "apiKey": "{file:" + keyPath + "}"}
	entries := map[string]any{}
	for _, m := range models {
		output := min(m.window/4, 8192)
		entry := map[string]any{"name": m.label, "limit": map[string]int{"context": m.window, "output": output}}
		if !legacy {
			entry["capabilities"] = map[string]any{"tools": true, "input": []string{"text"}, "output": []string{"text"}}
			entry["compatibility"] = map[string]string{"reasoningField": "reasoning_content"}
		}
		entries[m.id] = entry
	}
	if legacy {
		return map[string]any{"name": editorGroup, "npm": "@ai-sdk/openai-compatible", "options": settings, "models": entries}
	}
	return map[string]any{"name": editorGroup, "package": "@opencode/ai/providers/openai-compatible", "settings": settings, "models": entries}
}

func jsonString(root *hujson.Value, path string) string {
	if v := root.Find(path); v != nil {
		if lit, ok := v.Value.(hujson.Literal); ok {
			return lit.String()
		}
	}
	return ""
}

func patchEditor(root *hujson.Value, vscode bool, base, keyPath string, models []editorModel) error {
	if vscode {
		group := vsCodeGroup(base, models)
		groups, ok := root.Value.(*hujson.Array)
		if !ok {
			return errors.New("expected a VS Code model group array")
		}
		path := ""
		for i := range groups.Elements {
			p := "/" + strconv.Itoa(i)
			if jsonString(root, p+"/name") != editorGroup {
				continue
			}
			// Update API Key replaces our placeholder with VS Code's own secret reference.
			key := jsonString(root, p+"/apiKey")
			if path != "" || jsonString(root, p+"/vendor") != "customendpoint" ||
				jsonString(root, p+"/apiType") != "chat-completions" ||
				!strings.HasPrefix(key, "${input:") || !strings.HasSuffix(key, "}") ||
				!strings.HasPrefix(jsonString(root, p+"/models/0/name"), "LCA - ") ||
				!strings.HasPrefix(jsonString(root, p+"/models/0/url"), "http://127.0.0.1:") {
				return errors.New("a different LocalCoderAgent group exists; rename it first")
			}
			path = p + "/models"
		}
		if path != "" {
			return putEditorValue(root, path, group["models"])
		}
		return putEditorValue(root, "/"+strconv.Itoa(len(groups.Elements)), group)
	}

	if _, ok := root.Value.(*hujson.Object); !ok {
		return errors.New("expected an OpenCode settings object")
	}
	section, pkg, settings := "/providers", "package", "settings"
	legacy := root.Find("/provider") != nil
	if legacy {
		if root.Find(section) != nil {
			return errors.New("both provider and providers exist; keep only the section your OpenCode version uses")
		}
		section, pkg, settings = "/provider", "npm", "options"
	}
	group := openCodeGroup(base, keyPath, models, legacy)
	if root.Find(section) == nil {
		return putEditorValue(root, section, map[string]any{"lca": group})
	}
	if root.Find(section).Value.Kind() != '{' {
		return errors.New("expected an OpenCode provider map")
	}
	path := section + "/lca"
	if root.Find(path) == nil {
		return putEditorValue(root, path, group)
	}
	prefix := path + "/" + settings
	if jsonString(root, path+"/name") != editorGroup || jsonString(root, path+"/"+pkg) != group[pkg] ||
		!strings.HasPrefix(jsonString(root, prefix+"/baseURL"), "http://127.0.0.1:") ||
		jsonString(root, prefix+"/apiKey") != "{file:"+keyPath+"}" {
		return errors.New("OpenCode provider ID lca is already in use; rename it first")
	}
	root.Find(prefix + "/baseURL").Value = hujson.String(base)
	return putEditorValue(root, path+"/models", group["models"])
}

// Format only the managed subtree. Patching the syntax tree keeps surrounding JSONC intact.
func putEditorValue(root *hujson.Value, path string, value any) error {
	indent := strings.Repeat("  ", strings.Count(path, "/"))
	b, err := json.MarshalIndent(value, indent, "  ")
	if err != nil {
		return err
	}
	v, err := hujson.Parse(b)
	if err != nil {
		return err
	}
	target := root.Find(path)
	if target == nil {
		patch, err := json.Marshal([]map[string]any{{"op": "add", "path": path, "value": nil}})
		if err != nil {
			return err
		}
		if err := root.Patch(patch); err != nil {
			return err
		}
		target = root.Find(path)
		if target == nil {
			return fmt.Errorf("could not insert %s", path)
		}
		parent := root.Find(path[:strings.LastIndexByte(path, '/')])
		before := &target.BeforeExtra
		if obj, ok := parent.Value.(*hujson.Object); ok {
			before = &obj.Members[len(obj.Members)-1].Name.BeforeExtra
			target.BeforeExtra = hujson.Extra(" ")
		}
		*before = append(*before, "\n"+indent...)
	}
	target.Value = v.Value
	return nil
}

func readEditor(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular settings file: %s", path)
	}
	return os.ReadFile(path)
}

func planEditor(path string, vscode bool, base, keyPath string, models []editorModel) (editorChange, error) {
	change := editorChange{path: path}
	before, err := readEditor(path)
	if err != nil {
		return change, err
	}
	change.before = before
	bom := []byte{0xef, 0xbb, 0xbf}
	src := bytes.TrimPrefix(before, bom)
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("{}")
		if vscode {
			src = []byte("[]")
		}
	}
	root, err := hujson.Parse(bytes.Clone(src))
	if err != nil {
		return change, fmt.Errorf("cannot parse %s: %w", path, err)
	}
	for v := range root.All() {
		if obj, ok := v.Value.(*hujson.Object); ok {
			names := make(map[string]bool)
			for _, member := range obj.Members {
				name := member.Name.Value.(hujson.Literal).String()
				if names[name] {
					return change, fmt.Errorf("duplicate setting in %s; remove duplicate keys before running setup", path)
				}
				names[name] = true
			}
		}
	}
	if err := patchEditor(&root, vscode, base, keyPath, models); err != nil {
		return change, fmt.Errorf("cannot update %s: %w", path, err)
	}
	out := root.Pack()
	if len(bytes.TrimSpace(src)) == 2 {
		var formatted bytes.Buffer
		if err := json.Indent(&formatted, out, "", "  "); err != nil {
			return change, err
		}
		out = append(formatted.Bytes(), '\n')
	}
	if _, err := hujson.Parse(out); err != nil {
		return change, fmt.Errorf("invalid updated settings for %s: %w", path, err)
	}
	if bytes.HasPrefix(before, bom) {
		out = append(bom, out...)
	}
	if bytes.Contains(before, []byte("\r\n")) {
		out = bytes.ReplaceAll(bytes.ReplaceAll(out, []byte("\r\n"), []byte("\n")), []byte("\n"), []byte("\r\n"))
	}
	change.after = out
	return change, nil
}

func (c editorChange) apply(w io.Writer) error {
	if bytes.Equal(c.before, c.after) {
		return nil
	}
	now, err := readEditor(c.path)
	if err != nil {
		return err
	}
	if !bytes.Equal(now, c.before) || (now == nil) != (c.before == nil) {
		return fmt.Errorf("%s changed after the preview; run lca setup again", c.path)
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if now != nil {
		st, err := os.Stat(c.path)
		if err != nil {
			return err
		}
		mode = st.Mode().Perm()
		f, err := os.CreateTemp(dir, filepath.Base(c.path)+".lca-backup-*")
		if err != nil {
			return err
		}
		_, err = f.Write(now)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		fmt.Fprintln(w, "Backup:", f.Name())
	}
	if err := tools.AtomicWrite(c.path, c.after, mode); err != nil {
		return err
	}
	fmt.Fprintln(w, "Updated:", c.path)
	return nil
}
