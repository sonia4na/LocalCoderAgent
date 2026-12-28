// Package session stores conversations as JSON Lines so they survive crashes and can be resumed.
//
// Each project (working folder) has its own folder under the sessions root. A session file holds one
// "meta" line, then one line per message. When the history is compacted a "reset" line replaces everything
// before it, so the file stays append-only and a crash can at worst lose the last line.
package session

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
)

type Meta struct {
	ID      string    `json:"id"`
	Cwd     string    `json:"cwd"`
	Model   string    `json:"model,omitempty"`
	Started time.Time `json:"started"`
}

type record struct {
	T    string        `json:"t"` // meta | msg | reset
	Meta *Meta         `json:"meta,omitempty"`
	Msg  *llm.Message  `json:"msg,omitempty"`
	Msgs []llm.Message `json:"msgs,omitempty"`
	At   time.Time     `json:"at,omitempty"`
}

// Store is the set of sessions for one project folder.
type Store struct {
	Dir string
}

var slugRE = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// ProjectDir returns the per-project folder under root for a working directory.
func ProjectDir(root, cwd string) string {
	clean := filepath.Clean(cwd)
	h := sha256.Sum256([]byte(strings.ToLower(clean)))
	name := strings.ToLower(slugRE.ReplaceAllString(filepath.Base(clean), "_"))
	if name == "" || name == "." || name == "_" {
		name = "root"
	}
	if len(name) > 40 {
		name = name[:40]
	}
	return filepath.Join(root, name+"-"+hex.EncodeToString(h[:4]))
}

// NewStore opens the store for a working directory under the sessions root.
func NewStore(root, cwd string) *Store { return &Store{Dir: ProjectDir(root, cwd)} }

// UndoDir is where the undo snapshots for this project live.
func (s *Store) UndoDir() string { return filepath.Join(s.Dir, "undo") }

// Session is an open session file.
type Session struct {
	Meta Meta
	path string

	mu sync.Mutex
	f  *os.File
}

func newID() string {
	return time.Now().Format("20060102-150405")
}

// Create starts a new session.
func (s *Store) Create(model, cwd string) (*Session, error) {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, err
	}
	id := newID()
	for n := 2; ; n++ {
		if _, err := os.Stat(filepath.Join(s.Dir, id+".jsonl")); errors.Is(err, os.ErrNotExist) {
			break
		}
		id = fmt.Sprintf("%s-%d", newID(), n)
	}
	se := &Session{Meta: Meta{ID: id, Cwd: cwd, Model: model, Started: time.Now()}, path: filepath.Join(s.Dir, id+".jsonl")}
	f, err := os.OpenFile(se.path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	se.f = f
	if err := se.write(record{T: "meta", Meta: &se.Meta, At: time.Now()}); err != nil {
		f.Close()
		return nil, err
	}
	return se, nil
}

func (se *Session) write(r record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.f == nil {
		return errors.New("session is closed")
	}
	_, err = se.f.Write(append(b, '\n'))
	return err
}

// Append stores one message.
func (se *Session) Append(m llm.Message) error {
	return se.write(record{T: "msg", Msg: &m, At: time.Now()})
}

// Reset replaces the stored history, used after compaction.
func (se *Session) Reset(msgs []llm.Message) error {
	return se.write(record{T: "reset", Msgs: msgs, At: time.Now()})
}

func (se *Session) Close() error {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.f == nil {
		return nil
	}
	err := se.f.Close()
	se.f = nil
	return err
}

// Path is the session file.
func (se *Session) Path() string { return se.path }

// Info summarises a stored session for listings.
type Info struct {
	ID       string
	Title    string
	Model    string
	Updated  time.Time
	Messages int
}

func (s *Store) file(id string) string { return filepath.Join(s.Dir, id+".jsonl") }

// load reads a session file, skipping lines that do not parse (a torn last line after a crash).
func load(path string) (Meta, []llm.Message, error) {
	f, err := os.Open(path)
	if err != nil {
		return Meta{}, nil, err
	}
	defer f.Close()
	var (
		meta Meta
		msgs []llm.Message
	)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var r record
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		switch r.T {
		case "meta":
			if r.Meta != nil {
				meta = *r.Meta
			}
		case "msg":
			if r.Msg != nil {
				msgs = append(msgs, *r.Msg)
			}
		case "reset":
			msgs = append([]llm.Message(nil), r.Msgs...)
		}
	}
	if err := sc.Err(); err != nil {
		return meta, msgs, err
	}
	return meta, msgs, nil
}

// Open resumes a stored session for appending and returns its messages.
func (s *Store) Open(id string) (*Session, []llm.Message, error) {
	path := s.file(id)
	meta, msgs, err := load(path)
	if err != nil {
		return nil, nil, err
	}
	if meta.ID == "" {
		meta.ID = id
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	return &Session{Meta: meta, path: path, f: f}, msgs, nil
}

// List returns the stored sessions, newest first.
func (s *Store) List() []Info {
	files, _ := filepath.Glob(filepath.Join(s.Dir, "*.jsonl"))
	var out []Info
	for _, p := range files {
		meta, msgs, err := load(p)
		if err != nil || len(msgs) == 0 {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(p), ".jsonl")
		out = append(out, Info{ID: id, Title: title(msgs), Model: meta.Model, Updated: st.ModTime(), Messages: len(msgs)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out
}

// Latest returns the most recently used session that has messages.
func (s *Store) Latest() (Info, bool) {
	l := s.List()
	if len(l) == 0 {
		return Info{}, false
	}
	return l[0], true
}

func title(msgs []llm.Message) string {
	for _, m := range msgs {
		if m.Role != "user" {
			continue
		}
		t := strings.TrimSpace(m.Content)
		// the first user message starts with the project context; the request is the last paragraph
		if i := strings.LastIndex(t, "\n\n"); i >= 0 && strings.HasPrefix(t, "<project") {
			t = strings.TrimSpace(t[i+2:])
		}
		t = strings.Join(strings.Fields(t), " ")
		if r := []rune(t); len(r) > 70 {
			t = string(r[:69]) + "…"
		}
		return t
	}
	return "(empty)"
}

// Prune deletes unused (empty) sessions and the oldest ones beyond keep, so the folder does not grow
// without bound. A session another lca has open cannot be deleted on Windows and is simply left.
func (s *Store) Prune(keep int) {
	files, _ := filepath.Glob(filepath.Join(s.Dir, "*.jsonl"))
	for _, p := range files {
		if _, msgs, err := load(p); err == nil && len(msgs) == 0 {
			_ = os.Remove(p)
		}
	}
	l := s.List()
	for i := keep; i < len(l); i++ {
		_ = os.Remove(s.file(l[i].ID))
	}
}
