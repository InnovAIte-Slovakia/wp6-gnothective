package triage

// process_pairs_golden_test.go — AK-3 (requirement S3): FP/FN release-gate nad
// zmrazeným golden setom PROCESNÝCH PÁROV (testdata/golden/process_pairs.json).
//
// Vzor = citation golden set (requirement, citation_golden_set_test.go)
// deterministický, offline (žiadne I/O mimo zmrazeného JSON), fail-loud
// validácia (AI marking, label, duplicitné id, zmrazené okno) a labels =
// ground truth KONŠTRUKCIOU (nikdy odvodené z behu gate; žiadny -update flag).
//
//	FP = MERGE na expect_no_merge (rate < 0.10) — cross-flow/mimo okna NESMIE zlúčiť,
//	FN = NO-MERGE na expect_merge (rate < 0.05) — rovnaký proces v okne MUSÍ zlúčiť.
//
// Páry testujú L3 hranu `proc↔proc` (CR-12, #165): pozitíva = rovnaký proces
// producenta (rovnaká flow), negatíva = cross-flow (exkluzívna identita) a
// mimo okna (F-205). Harness počíta FP/FN naprieč VŠETKÝMI pármi súboru,
// takže pridané páry menia menovatele automaticky — žiadne magické konštanty
// viazané na konkrétny počet prípadov.

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

const (
	// ppGoldenPath — zmrazený golden set (relatívne k balíku, go test cwd = package).
	ppGoldenPath = "testdata/golden/process_pairs.json"

	// ppMarkingSubstring — canonical AI-marking substring, ktorý musí niesť
	// každý golden súbor (repo precedens dashboards/APP-GNOTHECTIVE.json +
	// citation golden set `_attribution`).
	ppMarkingSubstring = "Generated/modified by AI"

	// ppExpectedWindowMinutes — zmrazené kalibračné okno (F-205 default 30 min);
	// zmena okna pod zmrazenými labelmi je vedomá rekalibrácia → fail-loud.
	ppExpectedWindowMinutes = 30

	// ppMaxFPRate / ppMaxFNRate — kalibračné stropy AK-3 (requirement).
	ppMaxFPRate = 0.10
	ppMaxFNRate = 0.05
)

// ppProblemFixture — jeden člen páru. Korelácia vidí ANCHORY (proc), kategóriu
// a čas (offset); text/parafrázy modelov do predikátu nevstupujú.
type ppProblemFixture struct {
	Flow          string `json:"flow"`
	Category      string `json:"category"`
	Proc          string `json:"proc"`
	OffsetMinutes int    `json:"offset_minutes"`
}

// ppPair — jeden pár golden setu; label ∈ {expect_merge, expect_no_merge}.
type ppPair struct {
	ID         string           `json:"id"`
	Label      string           `json:"label"`
	Source     string           `json:"source"`
	Annotation string           `json:"annotation"`
	A          ppProblemFixture `json:"a"`
	B          ppProblemFixture `json:"b"`
}

// ppFile — celý súbor: marking + self-dokumentácia formátu + zmrazené okno + páry.
type ppFile struct {
	Marking       string   `json:"_attribution"`
	Format        string   `json:"_format"`
	WindowMinutes int      `json:"window_minutes"`
	Pairs         []ppPair `json:"pairs"`
}

// ppProblem — fixture → domain.Problem (kotva `proc` z F-105, t0 = `at` fixture
// correlation_test.go; pár je vždy identicky časovaný len offsetom).
func ppProblem(fp string, f ppProblemFixture) domain.Problem {
	return domain.Problem{
		Fingerprint: fp,
		Flow:        f.Flow,
		Category:    f.Category,
		FirstSeen:   at(time.Duration(f.OffsetMinutes)),
		LastSeen:    at(time.Duration(f.OffsetMinutes)),
		Anchors:     []domain.Anchor{{Type: "proc", Value: f.Proc}},
	}
}

// loadProcessPairsGolden — načítaj a zvalliduj zmrazený golden set; fail-loud
// na každú nekonzistenciu (rovnaká disciplína ako citation loadGoldenSet).
func loadProcessPairsGolden(t *testing.T) []ppPair {
	t.Helper()

	blob, err := os.ReadFile(ppGoldenPath)
	if err != nil {
		t.Fatalf("golden set %s: čítanie zlyhalo: %v", ppGoldenPath, err)
	}
	var gf ppFile
	if err := json.Unmarshal(blob, &gf); err != nil {
		t.Fatalf("golden set %s: malformed JSON (fail-loud, žiadny -update flag): %v", ppGoldenPath, err)
	}
	if !strings.Contains(gf.Marking, ppMarkingSubstring) {
		t.Fatalf("golden set %s: chýba AI marking (substring %q) v _attribution", ppGoldenPath, ppMarkingSubstring)
	}
	if gf.WindowMinutes != ppExpectedWindowMinutes {
		t.Fatalf("golden set %s: window_minutes=%d, zmrazené okno=%d (rekalibrácia len vedome, mimo testu)",
			ppGoldenPath, gf.WindowMinutes, ppExpectedWindowMinutes)
	}
	if len(gf.Pairs) == 0 {
		t.Fatalf("golden set %s: prázdne pairs[]", ppGoldenPath)
	}

	seen := make(map[string]bool, len(gf.Pairs))
	for _, p := range gf.Pairs {
		if p.ID == "" {
			t.Fatalf("golden set %s: pár bez id", ppGoldenPath)
		}
		if seen[p.ID] {
			t.Fatalf("golden set %s: duplicitné id %s", ppGoldenPath, p.ID)
		}
		seen[p.ID] = true
		switch p.Label {
		case "expect_merge", "expect_no_merge":
		default:
			t.Fatalf("golden set %s: %s neznámy label %q", ppGoldenPath, p.ID, p.Label)
		}
		for _, f := range []ppProblemFixture{p.A, p.B} {
			if f.Flow == "" || f.Category == "" || f.Proc == "" {
				t.Fatalf("golden set %s: %s člen páru bez flow/category/proc", ppGoldenPath, p.ID)
			}
		}
	}
	return gf.Pairs
}

// TestProcessPairsGoldenFPFN — AK-3 release gate: FP < 0.10 ∧ FN < 0.05 na
// zmrazenom golden sete procesných párov. FP = MERGE na expect_no_merge,
// FN = NO-MERGE na expect_merge.
func TestProcessPairsGoldenFPFN(t *testing.T) {
	pairs := loadProcessPairsGolden(t)
	window := time.Duration(ppExpectedWindowMinutes) * time.Minute

	var mergeTotal, noMergeTotal int
	var fpIDs, fnIDs []string
	for _, p := range pairs {
		wantMerge := p.Label == "expect_merge"
		if wantMerge {
			mergeTotal++
		} else {
			noMergeTotal++
		}
		got := ShouldMergeWithin(ppProblem(p.ID+"-a", p.A), ppProblem(p.ID+"-b", p.B), window)
		switch {
		case got && !wantMerge:
			fpIDs = append(fpIDs, p.ID)
		case !got && wantMerge:
			fnIDs = append(fnIDs, p.ID)
		}
	}

	if noMergeTotal > 0 {
		if rate := float64(len(fpIDs)) / float64(noMergeTotal); rate >= ppMaxFPRate {
			t.Errorf("FP rate %.3f >= %.2f (%d/%d) — zlúčené cross-flow/mimo-okna páry: %v",
				rate, ppMaxFPRate, len(fpIDs), noMergeTotal, fpIDs)
		}
	}
	if mergeTotal > 0 {
		if rate := float64(len(fnIDs)) / float64(mergeTotal); rate >= ppMaxFNRate {
			t.Errorf("FN rate %.3f >= %.2f (%d/%d) — nezlúčené rovnaké procesy v okne: %v",
				rate, ppMaxFNRate, len(fnIDs), mergeTotal, fnIDs)
		}
	}

	t.Logf("golden set process-pairs: %d párov (%d expect_merge / %d expect_no_merge), FP=%d/%d FN=%d/%d (stropy FP<%s FN<%s)",
		len(pairs), mergeTotal, noMergeTotal,
		len(fpIDs), noMergeTotal, len(fnIDs), mergeTotal,
		formatRate(ppMaxFPRate), formatRate(ppMaxFNRate))
}

// formatRate — čitateľný tvar stropu pre log (0.1 → "0.10").
func formatRate(r float64) string { return fmt.Sprintf("%.2f", r) }

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
