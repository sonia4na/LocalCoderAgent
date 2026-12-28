package diff

import (
	"strings"
	"testing"
)

func TestUnifiedSingleChange(t *testing.T) {
	a := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\n"
	b := "one\ntwo\nthree\nFOUR\nfive\nsix\nseven\neight\n"
	got := Unified(a, b, 1, 0)
	want := "@@ -3,3 +3,3 @@\n three\n-four\n+FOUR\n five"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if ad, rm := Stats(a, b); ad != 1 || rm != 1 {
		t.Errorf("stats = +%d -%d", ad, rm)
	}
}

func TestUnifiedEqualAndNewFile(t *testing.T) {
	if Unified("a\nb\n", "a\r\nb\r\n", 3, 0) != "" {
		t.Error("CRLF-only difference should be ignored")
	}
	got := Unified("", "x\ny\n", 3, 0)
	if got != "@@ -1,0 +1,2 @@\n+x\n+y" {
		t.Errorf("new file diff = %q", got)
	}
}

func TestUnifiedMultipleHunksAndCap(t *testing.T) {
	var a, b []string
	for i := 0; i < 40; i++ {
		a = append(a, "line")
		b = append(b, "line")
	}
	b[3], b[35] = "X", "Y"
	got := Unified(strings.Join(a, "\n"), strings.Join(b, "\n"), 1, 0)
	if strings.Count(got, "@@ ") != 2 {
		t.Errorf("want 2 hunks:\n%s", got)
	}
	capped := Unified(strings.Join(a, "\n"), strings.Join(b, "\n"), 1, 4)
	if !strings.Contains(capped, "more diff lines") {
		t.Errorf("cap not applied:\n%s", capped)
	}
}
