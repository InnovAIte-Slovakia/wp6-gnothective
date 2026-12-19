// White-box testy priority round-trip mapovania (requirement fáza 1).
// Sú v package store (nie store_test), aby videli neexportované mapovacie
// funkcie storePriority/toCoreRow — out-of-range hodnotu na čítacej strane
// nemožno cez DB vyrobiť (CHECK 000030 ju nepripustí), preto sa normalizácia
// overuje priamo na mapovaní. DB round-trip (AK-2/AK-3) je v
// investigate_integration_test.go.
package store

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// TestStorePriorityMapping — zápisová strana core→SMALLINT (storePriority):
// (1) platné P1..P4 idú 1:1; (2) zero-value (Trigger bez WithPriority) → 4;
// (3) hodnota mimo rozsah → 4. DB CHECK (1..4) tak nikdy nevidí neplatnú
// hodnotu (migrácia 000030).
func TestStorePriorityMapping(t *testing.T) {
	cases := []struct {
		in   investigate.Priority
		want int16
	}{
		{investigate.PrioP1, 1},
		{investigate.PrioP2, 2},
		{investigate.PrioP3, 3},
		{investigate.PrioP4, 4},
		{0, 4},  // zero-value — no WithPriority Trigger
		{9, 4},  // mimo rozsah (obrana)
		{-1, 4}, // mimo rozsah (obrana)
	}
	for _, c := range cases {
		if got := storePriority(c.in); got != c.want {
			t.Errorf("storePriority(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestToCoreRowPriorityNormalization — čítacia strana row→core (toCoreRow):
// (1) platná 1..4 sa prenáša nezmenená (round-trip P1 → PrioP1 — AK-2 jadro);
// (2) zero-value riadku → PrioP4; (3) mimo rozsah (poškodený/starnutý riadok) →
// PrioP4. Poistka claimu: ExecutionInput.Priority nikdy nedostane neplatnú
// hodnotu (executingChain → NormalizePriority).
func TestToCoreRowPriorityNormalization(t *testing.T) {
	cases := []struct {
		in   int16
		want investigate.Priority
	}{
		{1, investigate.PrioP1},
		{2, investigate.PrioP2},
		{3, investigate.PrioP3},
		{4, investigate.PrioP4},
		{0, investigate.PrioP4},
		{9, investigate.PrioP4},
		{-1, investigate.PrioP4},
	}
	for _, c := range cases {
		got := toCoreRow(Investigation{Priority: c.in})
		if got.Priority != c.want {
			t.Errorf("toCoreRow(priority=%d).Priority = %v, want %v", c.in, got.Priority, c.want)
		}
	}
}

// TestPriorityOrDefault — INSERT guard (repo Create): validné 1..4 ostávajú,
// zero aj mimo rozsah → 4 (zrkadlo DB DEFAULT 4, D3). Priame store riadky
// (mimo bridge) tak nikdy neporušia CHECK 000030.
func TestPriorityOrDefault(t *testing.T) {
	cases := []struct {
		in, want int16
	}{
		{1, 1}, {2, 2}, {3, 3}, {4, 4},
		{0, 4}, {9, 4}, {-1, 4},
	}
	for _, c := range cases {
		if got := priorityOrDefault(c.in); got != c.want {
			t.Errorf("priorityOrDefault(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
