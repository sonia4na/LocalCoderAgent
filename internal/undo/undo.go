// Package undo keeps a copy of every file the agent changes so a turn can be rolled back.
//
// Before a file is first changed in a turn its old content is saved; after each write the new content's hash
// is recorded. Undo refuses to touch a file whose content no longer matches what the agent wrote, so it can
// never overwrite work the user (or a command) did afterwards.
package undo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"github.com/sonia4na/LocalCoderAgent/internal/diff"
)

const maxSnapshot = 64 << 20

type entry struct {
	Path        string      `json:"path"`
	Existed     bool        `json:"existed"`
	Snap        string      `json:"snap,omitempty"` // file name inside the turn folder
	Mode        os.FileMode `json:"mode,omitempty"`
	Before      string      `json:"before,omitempty"` // hash of the original content
	After       string      `json:"after,omitempty"`  // hash of the content the agent wrote
	Done        bool        `json:"done"`             // After is valid
	CreatedDirs []string    `json:"created_dirs,omitempty"`
}

type turn struct {
	Seq     int     `json:"seq"`
	Label   string  `json:"label"`
	Entries []entry `json:"entries"`
}

// Store implements tools.Recorder.
type Store struct {
	dir string

	mu      sync.Mutex
	turns   []*turn // oldest first
	cur     *turn
	nextSeq int
	label   string
}

// Open loads (or starts) the undo history in dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, nextSeq: 1}
	names, _ := filepath.Glob(filepath.Join(dir, "*", "manifest.json"))
	for _, m := range names {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var t turn
		if json.Unmarshal(b, &t) != nil || t.Seq == 0 {
			continue
		}
		s.turns = append(s.turns, &t)
		if t.Seq >= s.nextSeq {
			s.nextSeq = t.Seq + 1
		}
	}
	sort.Slice(s.turns, func(i, j int) bool { return s.turns[i].Seq < s.turns[j].Seq })
	return s, nil
}

// Begin marks the start of a user turn. Nothing is stored until the first file is changed.
func (s *Store) Begin(label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = nil
	s.label = label
}

func (s *Store) turnDir(t *turn) string { return filepath.Join(s.dir, fmt.Sprintf("%04d", t.Seq)) }

func (s *Store) current() (*turn, error) {
	if s.cur != nil {
		return s.cur, nil
	}
	t := &turn{Seq: s.nextSeq, Label: s.label}
	if err := os.MkdirAll(s.turnDir(t), 0o755); err != nil {
		return nil, err
	}
	s.nextSeq++
	s.turns = append(s.turns, t)
	s.cur = t
	return t, nil
}

func (s *Store) save(t *turn) {
	b, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return
	}
	tmp := filepath.Join(s.turnDir(t), "manifest.json.tmp")
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(s.turnDir(t), "manifest.json"))
	}
}

func hashBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashFile(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return hashBytes(b), true
}

func (t *turn) find(path string) *entry {
	for i := range t.Entries {
		if t.Entries[i].Path == path {
			return &t.Entries[i]
		}
	}
	return nil
}

// Before implements tools.Recorder. It saves the file's content the first time it is touched in the turn.
func (s *Store) Before(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.current()
	if err != nil {
		return err
	}
	if t.find(path) != nil {
		return nil
	}
	e := entry{Path: path}
	st, statErr := os.Stat(path)
	switch {
	case statErr == nil && st.IsDir():
		return fmt.Errorf("%s is a folder", path)
	case statErr == nil:
		if st.Size() > maxSnapshot {
			return fmt.Errorf("%s is too large to keep an undo copy (%d MB)", filepath.Base(path), st.Size()>>20)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		e.Existed, e.Mode, e.Before = true, st.Mode().Perm(), hashBytes(b)
		e.Snap = fmt.Sprintf("%03d.bak", len(t.Entries))
		if err := os.WriteFile(filepath.Join(s.turnDir(t), e.Snap), b, 0o600); err != nil {
			return err
		}
	case errors.Is(statErr, os.ErrNotExist):
		for d := filepath.Dir(path); ; d = filepath.Dir(d) {
			if _, err := os.Stat(d); err == nil {
				break
			}
			e.CreatedDirs = append(e.CreatedDirs, d)
			if filepath.Dir(d) == d {
				break
			}
		}
	default:
		return statErr
	}
	t.Entries = append(t.Entries, e)
	s.save(t)
	return nil
}

// After implements tools.Recorder. It records the hash of what was written.
func (s *Store) After(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return
	}
	e := s.cur.find(path)
	if e == nil {
		return
	}
	if h, ok := hashFile(path); ok {
		e.After, e.Done = h, true
		s.save(s.cur)
	}
}

// Turns returns how many turns can be undone.
func (s *Store) Turns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, t := range s.turns {
		for _, e := range t.Entries {
			if e.Done {
				n++
				break
			}
		}
	}
	return n
}

// Summary describes the change a turn made.
type Summary struct {
	Seq     int
	Label   string
	Files   []string
	Added   int
	Removed int
}

func (s *Store) readSnap(t *turn, e *entry) []byte {
	if !e.Existed {
		return nil
	}
	b, _ := os.ReadFile(filepath.Join(s.turnDir(t), e.Snap))
	return b
}

// Last describes the most recent turn that changed files.
func (s *Store) Last() (Summary, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.lastWithChanges()
	if t == nil {
		return Summary{}, false
	}
	sum := Summary{Seq: t.Seq, Label: t.Label}
	for i := range t.Entries {
		e := &t.Entries[i]
		if !e.Done {
			continue
		}
		sum.Files = append(sum.Files, e.Path)
		cur, _ := os.ReadFile(e.Path)
		a, r := diff.Stats(string(s.readSnap(t, e)), string(cur))
		sum.Added += a
		sum.Removed += r
	}
	return sum, len(sum.Files) > 0
}

func (s *Store) lastWithChanges() *turn {
	for i := len(s.turns) - 1; i >= 0; i-- {
		for _, e := range s.turns[i].Entries {
			if e.Done {
				return s.turns[i]
			}
		}
	}
	return nil
}

// Diff renders the changes made by the last turn that changed files, with paths shown through rel.
func (s *Store) Diff(rel func(string) string, maxLines int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.lastWithChanges()
	if t == nil {
		return ""
	}
	var out bytes.Buffer
	for i := range t.Entries {
		e := &t.Entries[i]
		if !e.Done {
			continue
		}
		cur, _ := os.ReadFile(e.Path)
		fmt.Fprintf(&out, "--- %s\n", rel(e.Path))
		out.WriteString(diff.Unified(string(s.readSnap(t, e)), string(cur), 3, maxLines))
		out.WriteString("\n")
	}
	return out.String()
}

// Result of an undo.
type Result struct {
	Seq      int
	Label    string
	Restored []string // put back to the previous content
	Removed  []string // files the agent created, now deleted
}

// ConflictError lists files that changed after the agent wrote them.
type ConflictError struct{ Files []string }

func (c *ConflictError) Error() string {
	return fmt.Sprintf("%d file(s) changed since the agent wrote them, so nothing was undone: %v", len(c.Files), c.Files)
}

// ErrNothing means there is nothing to undo.
var ErrNothing = errors.New("nothing to undo")

// Undo rolls back the most recent turn that changed files. If any of its files was modified since, it
// changes nothing and returns a *ConflictError.
func (s *Store) Undo() (Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.lastWithChanges()
	if t == nil {
		return Result{}, ErrNothing
	}
	var conflicts []string
	for i := range t.Entries {
		e := &t.Entries[i]
		if !e.Done {
			continue
		}
		if h, ok := hashFile(e.Path); !ok || h != e.After {
			conflicts = append(conflicts, e.Path)
		}
	}
	if len(conflicts) > 0 {
		return Result{}, &ConflictError{Files: conflicts}
	}

	res := Result{Seq: t.Seq, Label: t.Label}
	for i := len(t.Entries) - 1; i >= 0; i-- {
		e := &t.Entries[i]
		if !e.Done {
			continue
		}
		if e.Existed {
			mode := e.Mode
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(e.Path, s.readSnap(t, e), mode); err != nil {
				return res, fmt.Errorf("restore %s: %w", e.Path, err)
			}
			res.Restored = append(res.Restored, e.Path)
			continue
		}
		if err := os.Remove(e.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return res, fmt.Errorf("remove %s: %w", e.Path, err)
		}
		for _, d := range e.CreatedDirs { // deepest first
			if os.Remove(d) != nil {
				break // not empty: someone else put something there
			}
		}
		res.Removed = append(res.Removed, e.Path)
	}
	s.drop(t)
	return res, nil
}

func (s *Store) drop(t *turn) {
	_ = os.RemoveAll(s.turnDir(t))
	for i, x := range s.turns {
		if x == t {
			s.turns = append(s.turns[:i], s.turns[i+1:]...)
			break
		}
	}
	if s.cur == t {
		s.cur = nil
	}
}
