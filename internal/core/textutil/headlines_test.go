package textutil

import (
	"fmt"
	"strings"
	"testing"
)

// linesText — n riadkov "line-000..line-(n-1)" bez koncovej '\n' (zrkadlo
// agentloop loop_test.go linesN — parity testy musia sedieť na ten istý vstup;
// volá sa linesText, lebo linesN je v this package už obsadené tailkeep_test).
func linesText(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "line-%03d\n", i)
	}
	return strings.TrimRight(b.String(), "\n")
}

func TestHeadLines(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"prázdny vstup", "", 5, ""},
		{"n vacsi ako riadky", "a\nb", 50, "a\nb"},
		{"presne n riadkov", "a\nb\nc", 3, "a\nb\nc"},
		{"n+1 riadkov", "a\nb\nc", 2, "a\nb"},
		{"jeden riadok bez \n", "only", 1, "only"},
		{"n=0 → prázdny", "a\nb", 0, ""},
		{"n záporné → prázdny", "a\nb", -3, ""},
		{"trailing newline: prázdny riadok počíta (strings.Split geometria)", "a\nb\n", 2, "a\nb"},
		{"trailing newline: n=3 drží aj prázdny riadok", "a\nb\n", 3, "a\nb\n"},
		{"CRLF: '\\r' je obsah riadka, \\n štruktúra", "a\r\nb\r\n", 2, "a\r\nb\r"},
		{"80 riadkov na 50", linesText(80), 50, strings.Join(strings.Split(linesText(80), "\n")[:50], "\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HeadLines(tc.in, tc.n); got != tc.want {
				t.Fatalf("HeadLines(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}

// TestTruncateLinesParityAgentloop — zrkadlí agentloop TestTruncateLines
// (loop_test.go:769) byte-po-byte: delegát v agentloop MUSÍ správať identicky
// s povodným telom (parity pin pre refactor S1).
func TestTruncateLinesParityAgentloop(t *testing.T) {
	s := linesText(80)
	got := TruncateLines(s, 50)
	lines := strings.Split(got, "\n")
	// 50 content lines + 1 marker.
	if len(lines) != 51 {
		t.Fatalf("lines=%d, čakám 51 (50 + marker)", len(lines))
	}
	if !strings.Contains(got, "[truncated: 30 more lines]") {
		t.Fatalf("chýba truncation marker: %q", got)
	}
	if strings.Contains(got, "line-050") {
		t.Fatalf("truncation prepustil line-050")
	}
	// krátke reťazce bez zmeny.
	if g2 := TruncateLines("a\nb", 50); g2 != "a\nb" {
		t.Fatalf("krátky reťazec zmenený: %q", g2)
	}
}

func TestTruncateLinesEdges(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"n=0 → bez zmeny (parity hranica, inak ako HeadLines)", "a\nb\nc", 0, "a\nb\nc"},
		{"n záporné → bez zmeny", "a\nb\nc", -7, "a\nb\nc"},
		{"prázdny vstup", "", 5, ""},
		{"presne n riadkov → bez markeru", "a\nb\nc", 3, "a\nb\nc"},
		{"n+1 → marker s počtom 1", "a\nb\nc", 2, "a\nb\n... [truncated: 1 more lines]"},
		{"trailing newline: prázdny koncový riadok sa počíta (3−2=1)", "a\nb\n", 2, "a\nb\n... [truncated: 1 more lines]"},
		{"80→50 marker súčin presne", linesText(80), 50, fmt.Sprintf("%s\n... [truncated: %d more lines]", strings.Join(strings.Split(linesText(80), "\n")[:50], "\n"), 30)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TruncateLines(tc.in, tc.n); got != tc.want {
				t.Fatalf("TruncateLines(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}

// TestTruncateLinesUsesHeadLines — TruncateLines(s,n) == HeadLines(s,n) +
// marker pre všetky prekračujúce vstupy (definovaná identita, nie len test).
func TestTruncateLinesUsesHeadLines(t *testing.T) {
	in := linesText(80)
	got := TruncateLines(in, 50)
	want := HeadLines(in, 50) + "\n... [truncated: 30 more lines]"
	if got != want {
		t.Fatalf("TruncateLines ≠ HeadLines+marker")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
