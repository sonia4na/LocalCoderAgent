package bench

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

func TestCreateChecksCodeAndCases(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("even.go", "package demo\n\n// IsEven tests parity.\nfunc IsEven(n int) bool {\n\treturn n % 2 == 0\n}\n")
	write("cases.json", `{"3":false, "-2":true,"0": true}`)
	if err := tasks[0].check(dir); err != nil {
		t.Fatal(err)
	}
	write("even.go", "package demo\nfunc IsEven(n int) bool { return n%2 != 0 }")
	if err := tasks[0].check(dir); err == nil {
		t.Fatal("wrong operator passed")
	}
}

func TestEvalHasNoShellAndRequiresRealFix(t *testing.T) {
	for _, tc := range tasks {
		if !tc.recheck {
			continue
		}
		reg := tools.WithRunner(checker{tc})
		if reg.Known("run_command") {
			t.Fatal("evaluation must not run arbitrary commands")
		}
		env, err := tools.NewEnv(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		check, ok := reg.Get("check_project")
		if !ok {
			t.Fatal("missing built-in checker")
		}
		for i, files := range []map[string]string{tc.files, tc.want} {
			for name, text := range files {
				if err := os.WriteFile(filepath.Join(env.Root, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if res := check.Run(t.Context(), env, nil); res.IsError != (i == 0) {
				t.Fatalf("step %d: %+v", i, res)
			}
		}
	}
}
