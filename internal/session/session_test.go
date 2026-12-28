package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sonia4na/LocalCoderAgent/internal/llm"
)

func TestRoundTripAndReset(t *testing.T) {
	st := NewStore(t.TempDir(), `C:\Work\My Project`)
	se, err := st.Create("m", "/x")
	if err != nil {
		t.Fatal(err)
	}
	se.Append(llm.Message{Role: "user", Content: "hello"})
	se.Append(llm.Message{Role: "assistant", Content: "hi", Reasoning: "thinking", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.FuncCall{Name: "read_file", Arguments: `{"path":"a"}`}}}})
	se.Append(llm.Message{Role: "tool", ToolCallID: "c1", Content: "contents"})
	se.Close()

	se2, msgs, err := st.Open(se.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 || msgs[1].Reasoning != "thinking" || msgs[1].ToolCalls[0].Function.Name != "read_file" || msgs[2].ToolCallID != "c1" {
		t.Fatalf("round trip: %+v", msgs)
	}
	se2.Reset([]llm.Message{{Role: "user", Content: "summary"}})
	se2.Append(llm.Message{Role: "assistant", Content: "after"})
	se2.Close()

	se3, msgs, err := st.Open(se.Meta.ID)
	if err != nil || len(msgs) != 2 || msgs[0].Content != "summary" || msgs[1].Content != "after" {
		t.Fatalf("after reset: %+v %v", msgs, err)
	}
	se3.Close()
}

func TestTornLastLineIsSkipped(t *testing.T) {
	st := NewStore(t.TempDir(), "/p")
	se, _ := st.Create("m", "/p")
	se.Append(llm.Message{Role: "user", Content: "one"})
	se.Close()
	f, _ := os.OpenFile(se.Path(), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"t":"msg","msg":{"role":"assis`) // crash mid-write
	f.Close()

	se2, msgs, err := st.Open(se.Meta.ID)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("got %+v, %v", msgs, err)
	}
	se2.Close()
}

func TestListLatestTitleAndPrune(t *testing.T) {
	st := NewStore(t.TempDir(), "/p")
	var ids []string
	for i, text := range []string{"first task", "<project>\nstuff\n\nfix the login bug please"} {
		se, err := st.Create("m", "/p")
		if err != nil {
			t.Fatal(err)
		}
		se.Append(llm.Message{Role: "user", Content: text})
		se.Close()
		ts := time.Now().Add(time.Duration(i) * time.Minute)
		os.Chtimes(se.Path(), ts, ts)
		ids = append(ids, se.Meta.ID)
	}
	empty, _ := st.Create("m", "/p") // never used: must not be listed
	empty.Close()

	l := st.List()
	if len(l) != 2 || l[0].ID != ids[1] || l[0].Title != "fix the login bug please" || l[1].Title != "first task" {
		t.Fatalf("list: %+v", l)
	}
	if got, ok := st.Latest(); !ok || got.ID != ids[1] {
		t.Fatalf("latest: %+v", got)
	}
	st.Prune(1)
	if l := st.List(); len(l) != 1 || l[0].ID != ids[1] {
		t.Fatalf("after prune: %+v", l)
	}
	if _, err := os.Stat(empty.Path()); !os.IsNotExist(err) {
		t.Fatalf("the unused session file should be deleted: %v", err)
	}
}

func TestProjectDirIsStableAndSafe(t *testing.T) {
	a := ProjectDir("/r", `C:\Users\Me\My Project`)
	b := ProjectDir("/r", `c:\users\me\my project`)
	if a != b {
		t.Errorf("case-insensitive paths should map to one folder: %s vs %s", a, b)
	}
	if ProjectDir("/r", "/a/x") == ProjectDir("/r", "/b/x") {
		t.Error("different folders with the same name must not collide")
	}
	if strings.ContainsAny(filepath.Base(a), ` :\/`) {
		t.Errorf("unsafe folder name %q", filepath.Base(a))
	}
}
