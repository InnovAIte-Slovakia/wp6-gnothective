// Testy textutil.TailKeepLines: tail-keep selekcia + hlavička
// pomenúvajúca smer orezania. Žiadne externé závislosti, čistá deterministika.
package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// linesN — n jednoduchých riadkov "L%02d" (deterministické, rozlíšiteľné).
func linesN(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, "L"+pad2(i))
	}
	return out
}

func pad2(i int) string {
	tens := i / 10
	ones := i % 10
	return string([]byte{'0' + byte(tens), '0' + byte(ones)})
}

func TestTailKeepLinesKeepsLastN(t *testing.T) {
	got, header := TailKeepLines(linesN(93), 30)
	if len(got) != 30 {
		t.Fatalf("kept = %d, chcelo sa 30", len(got))
	}
	if got[0] != "L63" || got[29] != "L92" {
		t.Errorf("musia to byť POSLEDNÉ riadky L63..L92, dostali sme %q..%q", got[0], got[29])
	}
	want := "[limit: zobrazených posledných 30 z 93 riadkov, 63 najstarších orezaných]"
	if header != want {
		t.Errorf("hlavička = %q, chcelo sa %q", header, want)
	}
}

func TestTailKeepLinesUnderLimitAllNoHeader(t *testing.T) {
	in := linesN(5)
	got, header := TailKeepLines(in, 10)
	if header != "" {
		t.Errorf("pod limitom žiadna hlavička, dostali sme %q", header)
	}
	if len(got) != 5 {
		t.Fatalf("kept = %d, chcelo sa 5", len(got))
	}
	for i, ln := range got {
		if ln != in[i] {
			t.Errorf("riadok %d = %q, chcelo sa %q (všetky, v poradí)", i, ln, in[i])
		}
	}
}

func TestTailKeepLinesExactLimitNoHeader(t *testing.T) {
	got, header := TailKeepLines(linesN(5), 5)
	if header != "" {
		t.Errorf("len == limit → žiadne orezanie, hlavička = %q", header)
	}
	if len(got) != 5 {
		t.Errorf("kept = %d, chcelo sa 5", len(got))
	}
}

func TestTailKeepLinesEmptyInput(t *testing.T) {
	got, header := TailKeepLines(nil, 10)
	if len(got) != 0 || header != "" {
		t.Errorf("prázdny vstup → prázdne kept a prázdna hlavička, dostali (%v, %q)", got, header)
	}
}

func TestTailKeepLinesLimitZeroEdge(t *testing.T) {
	// limit <= 0 = ponechať 0 riadkov, všetko orezané (deterministicky, bez
	// skrytého fallbacku — default rieši volajúci PRED volaním).
	got, header := TailKeepLines(linesN(5), 0)
	if len(got) != 0 {
		t.Errorf("limit 0 → kept = %d, chcelo sa 0", len(got))
	}
	want := "[limit: zobrazených posledných 0 z 5 riadkov, 5 najstarších orezaných]"
	if header != want {
		t.Errorf("hlavička = %q, chcelo sa %q", header, want)
	}
}

func TestTailKeepLinesHeaderCountsEquality(t *testing.T) {
	// total - shown == trimmed (najstarších orezaných) — invariant hlavičky.
	for _, tc := range []struct{ total, limit int }{
		{93, 30}, {5, 2}, {100, 1}, {1001, 100}, {7, 6},
	} {
		_, header := TailKeepLines(linesN(tc.total), tc.limit)
		want := header
		// Vytiahni čísla z hlavičky a over konzistenciu total-shown == trimmed.
		if !strings.Contains(want, "z "+itoa(tc.total)+" riadkov") {
			t.Errorf("total %d sa musí objaviť v hlavičke: %q", tc.total, want)
		}
		if !strings.Contains(want, "zobrazených posledných "+itoa(tc.limit)+" ") {
			t.Errorf("shown %d sa musí objaviť v hlavičke: %q", tc.limit, want)
		}
		trimmed := tc.total - tc.limit
		if !strings.Contains(want, itoa(trimmed)+" najstarších orezaných") {
			t.Errorf("trimmed %d sa musí objaviť v hlavičke: %q", trimmed, want)
		}
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}

// --- TailKeepChars testy ---

// TestTailKeepCharsUnderBudgetUntouched — vstup <= budget → celý, bez hlavičky
// (žiadny marker v texte).
func TestTailKeepCharsUnderBudgetUntouched(t *testing.T) {
	s := "line-a\nline-b\nline-c"
	if got := TailKeepChars(s, 100); got != s {
		t.Fatalf("pod budgetom musí vrátiť vstup nezmenený, dostali %q", got)
	}
	if strings.Contains(TailKeepChars(s, 100), "excerpt truncated") {
		t.Fatalf("pod budgetom nesmie byť marker")
	}
	if got := TailKeepChars("", 10); got != "" {
		t.Fatalf("prázdny vstup → prázdny výstup, dostali %q", got)
	}
}

// TestTailKeepCharsKeepsExactTail — > budget → hlavička + PRESNE posledných
// budget run; najstaršie runy vstupu musia byť neprítomné.
func TestTailKeepCharsKeepsExactTail(t *testing.T) {
	s := "AAAA\nBBBB\nCCCC\nDDDD" // 19 run
	got := TailKeepChars(s, 10)
	// Posledných 10 run = "CC\nDDDD" (C C \n D D D D → 10 run od "C").
	if !strings.HasSuffix(got, "CC\nDDDD") {
		t.Fatalf("tail musí byť posledných 10 run, dostali %q", got)
	}
	if strings.Contains(got, "AAAA") {
		t.Fatalf("najstaršie runy musia byť orezané, dostali %q", got)
	}
	wantHeader := "[excerpt truncated: shown last 10 of 19 runes, first 9 trimmed]"
	if !strings.HasPrefix(got, wantHeader) {
		t.Fatalf("hlavička = %q, chcelo sa prefix %q", got, wantHeader)
	}
}

// TestTailKeepCharsMultibyteRuneSafe — accented znaky na hranici rezu; výstup
// musí byť platné UTF-8 (žiadny invalid rune) a nesmie rozrezať znak.
func TestTailKeepCharsMultibyteRuneSafe(t *testing.T) {
	// Každý znak je 2-bajtový; rez na rune hranici musí držať celé znaky.
	s := "žeňapodešva" // 11 run
	got := TailKeepChars(s, 4)
	if !strings.HasPrefix(got, "[excerpt truncated:") {
		t.Fatalf("chýba hlavička: %q", got)
	}
	if !strings.HasSuffix(got, "ešva") {
		t.Fatalf("posledné 4 runy = ešva, dostali %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("výstup nie je platné UTF-8: %q", got)
	}
	// Header musí mať runové (nie bajtové) počty.
	if !strings.Contains(got, "shown last 4 of 11 runes, first 7 trimmed") {
		t.Fatalf("hlavička runové počty = %q", got)
	}
}

// TestTailKeepCharsHeaderCounts — header nesie trimmed = total - shown, a to v
// RUNOCH (nie bajtoch).
func TestTailKeepCharsHeaderCounts(t *testing.T) {
	cases := []struct{ total, budget int }{
		{20, 8}, {100, 1}, {11, 4}, {8192, 100}, {50, 50},
	}
	for _, tc := range cases {
		s := strings.Repeat("x", tc.total)
		got := TailKeepChars(s, tc.budget)
		if tc.total <= tc.budget {
			if got != s {
				t.Errorf("total %d <= budget %d → nezmenené, dostali dĺžka %d", tc.total, tc.budget, len(got))
			}
			continue
		}
		shown := tc.budget
		trimmed := tc.total - tc.budget
		want := "[excerpt truncated: shown last " + itoa(shown) + " of " + itoa(tc.total) + " runes, first " + itoa(trimmed) + " trimmed]"
		if !strings.HasPrefix(got, want) {
			t.Errorf("hlavička = %q, chcelo sa prefix %q", got, want)
		}
	}
}

// TestTailKeepCharsTinyBudgetHeaderSurvives — budget menší než hlavička:
// deterministický, rune-safe, hlavička ostáva celá (telo 1 run).
func TestTailKeepCharsTinyBudgetHeaderSurvives(t *testing.T) {
	got := TailKeepChars("žeňa", 1)
	if !strings.HasPrefix(got, "[excerpt truncated: shown last 1 of 4 runes, first 3 trimmed]\n") {
		t.Fatalf("hlavička pri tiny budgete = %q", got)
	}
	if !strings.HasSuffix(got, "a") {
		t.Fatalf("tail.last run = a, dostali %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("tiny budget nie je UTF-8: %q", got)
	}
	if got2 := TailKeepChars("žeňa", 1); got2 != got {
		t.Fatalf("nedeterministické: %q vs %q", got2, got)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
