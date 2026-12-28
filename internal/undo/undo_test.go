package undo

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sonia4na/LocalCoderAgent/internal/tools"
)

type rig struct {
	t    *testing.T
	root string
	env  *tools.Env
	reg  *tools.Registry
	st   *Store
}

func newRig(t *testing.T) *rig {
	t.Helper()
	root := t.TempDir()
	env, err := tools.NewEnv(root)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(filepath.Join(t.TempDir(), "undo"))
	if err != nil {
		t.Fatal(err)
	}
	env.Recorder = st
	return &rig{t: t, root: env.Root, env: env, reg: tools.Default(), st: st}
}

func (r *rig) run(name string, args map[string]any) tools.Result {
	r.t.Helper()
	tl, _ := r.reg.Get(name)
	raw, _ := json.Marshal(args)
	res := tl.Run(context.Background(), r.env, raw)
	if res.IsError {
		r.t.Fatalf("%s failed: %s", name, res.Output)
	}
	return res
}

func (r *rig) path(p string) string { return filepath.Join(r.root, p) }

func (r *rig) read(p string) string {
	b, err := os.ReadFile(r.path(p))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func (r *rig) write(p, s string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.path(p)), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(r.path(p), []byte(s), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func TestUndoRestoresEditsAndRemovesCreations(t *testing.T) {
	r := newRig(t)
	r.write("a.txt", "one\ntwo\n")

	r.st.Begin("change things")
	r.run("edit_file", map[string]any{"path": "a.txt", "old_string": "two", "new_string": "TWO"})
	r.run("edit_file", map[string]any{"path": "a.txt", "old_string": "one", "new_string": "ONE"}) // second edit, same turn
	r.run("write_file", map[string]any{"path": "deep/er/new.txt", "content": "fresh"})

	if got := r.read("a.txt"); got != "ONE\nTWO\n" {
		t.Fatalf("edit failed: %q", got)
	}
	sum, ok := r.st.Last()
	if !ok || len(sum.Files) != 2 || sum.Label != "change things" || sum.Added == 0 {
		t.Fatalf("summary: %+v", sum)
	}
	if d := r.st.Diff(r.env.Rel, 100); !strings.Contains(d, "-two") || !strings.Contains(d, "+TWO") || !strings.Contains(d, "new.txt") {
		t.Fatalf("diff:\n%s", d)
	}

	res, err := r.st.Undo()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restored) != 1 || len(res.Removed) != 1 {
		t.Fatalf("result: %+v", res)
	}
	if got := r.read("a.txt"); got != "one\ntwo\n" {
		t.Errorf("not restored: %q", got)
	}
	if _, err := os.Stat(r.path("deep")); !os.IsNotExist(err) {
		t.Errorf("folders created by the agent should be removed: %v", err)
	}
	if _, err := r.st.Undo(); !errors.Is(err, ErrNothing) {
		t.Errorf("second undo: %v", err)
	}
}

func TestUndoRefusesWhenFileChangedSince(t *testing.T) {
	r := newRig(t)
	r.write("a.txt", "x\n")
	r.write("b.txt", "y\n")
	r.st.Begin("t")
	r.run("edit_file", map[string]any{"path": "a.txt", "old_string": "x", "new_string": "X"})
	r.run("edit_file", map[string]any{"path": "b.txt", "old_string": "y", "new_string": "Y"})

	r.write("b.txt", "Y plus my own work\n")

	_, err := r.st.Undo()
	var ce *ConflictError
	if !errors.As(err, &ce) || len(ce.Files) != 1 || filepath.Base(ce.Files[0]) != "b.txt" {
		t.Fatalf("want a conflict on b.txt, got %v", err)
	}
	if r.read("a.txt") != "X\n" || r.read("b.txt") != "Y plus my own work\n" {
		t.Error("a refused undo must not change any file")
	}
}

func TestTurnsAreUndoneNewestFirstAndSurviveReopen(t *testing.T) {
	r := newRig(t)
	r.write("a.txt", "v0\n")

	r.st.Begin("first")
	r.run("write_file", map[string]any{"path": "a.txt", "content": "v1\n"})
	r.st.Begin("second")
	r.run("write_file", map[string]any{"path": "a.txt", "content": "v2\n"})
	r.st.Begin("read only") // a turn without edits must not count
	if r.st.Turns() != 2 {
		t.Fatalf("turns = %d", r.st.Turns())
	}

	st2, err := Open(r.st.dir) // as after restarting lca with --continue
	if err != nil {
		t.Fatal(err)
	}
	if res, err := st2.Undo(); err != nil || res.Label != "second" {
		t.Fatalf("undo: %+v %v", res, err)
	}
	if r.read("a.txt") != "v1\n" {
		t.Fatalf("got %q", r.read("a.txt"))
	}
	if res, err := st2.Undo(); err != nil || res.Label != "first" {
		t.Fatalf("undo: %+v %v", res, err)
	}
	if r.read("a.txt") != "v0\n" {
		t.Fatalf("got %q", r.read("a.txt"))
	}
}

func TestBeforeKeepsFirstSnapshotOnly(t *testing.T) {
	r := newRig(t)
	r.write("a.txt", "orig")
	r.st.Begin("t")
	for i := 0; i < 3; i++ {
		if err := r.st.Before(r.path("a.txt")); err != nil {
			t.Fatal(err)
		}
		r.write("a.txt", strings.Repeat("z", i+1))
		r.st.After(r.path("a.txt"))
	}
	if _, err := r.st.Undo(); err != nil {
		t.Fatal(err)
	}
	if r.read("a.txt") != "orig" {
		t.Errorf("got %q", r.read("a.txt"))
	}
}

func TestFailedWriteLeavesNothingToUndo(t *testing.T) {
	r := newRig(t)
	r.write("a.txt", "orig")
	r.st.Begin("t")
	if err := r.st.Before(r.path("a.txt")); err != nil {
		t.Fatal(err) // Before succeeded but the write never happened, so After is never called
	}
	if _, err := r.st.Undo(); !errors.Is(err, ErrNothing) {
		t.Errorf("want ErrNothing, got %v", err)
	}
	if r.read("a.txt") != "orig" {
		t.Error("file touched")
	}
}
