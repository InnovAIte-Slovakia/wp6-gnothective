// review finding (#218 nález 3/AK-3) — report.problem fill z agentloop-lokálneho seedu.
// Testy pokrývajú OBE report cesty (assembleFinalReport pre model report,
// synthesizeReport pre budget/turn/wall exhaust — AK-3 hovorí o každom
// reporte), no-op pri nil seed (staré/syntetické cesty bez klastra) a bounded
// deterministické summary (D5: žiadny LLM call).
package agentloop

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

const testProblemLongFingerprintLen = 500

func testProblemSeed() *ProblemContext {
	return &ProblemContext{
		ID:              "11111111-2222-3333-4444-555555555555",
		Fingerprint:     "fp-k8s-disk-full-node-a",
		Severity:        "high",
		Category:        "k8s",
		FirstSeen:       "2026-10-01T12:00:00Z",
		RecurrenceCount: 7,
		AnchorsDigest:   "host:node-a,svc:api",
	}
}

func newProblemSeedGuard() *investigate.BudgetGuard {
	guard := investigate.NewBudgetGuard(investigate.DefaultBudgetLimits(), time.Now)
	guard.Begin(time.Now())
	return guard
}

func assertProblemSeedFilled(t *testing.T, got Problem, seed *ProblemContext) {
	t.Helper()
	if got.ID != seed.ID {
		t.Fatalf("problem.id = %q, čakám %q", got.ID, seed.ID)
	}
	if got.Fingerprint != seed.Fingerprint {
		t.Fatalf("problem.fingerprint = %q, čakám %q", got.Fingerprint, seed.Fingerprint)
	}
	if got.Severity != seed.Severity {
		t.Fatalf("problem.severity = %q, čakám %q", got.Severity, seed.Severity)
	}
	if got.FirstSeen != seed.FirstSeen {
		t.Fatalf("problem.first_seen = %q, čakám %q", got.FirstSeen, seed.FirstSeen)
	}
	if got.RecurrenceCount != seed.RecurrenceCount {
		t.Fatalf("problem.recurrence_count = %d, čakám %d", got.RecurrenceCount, seed.RecurrenceCount)
	}
	// AK-3 "summary" je problem.title (tvar problem.title) —
	// deterministicky komponovaný, nie modelom (D5).
	for _, want := range []string{
		"category=" + seed.Category,
		"severity=" + seed.Severity,
		"recurrence=7",
		"first_seen=" + seed.FirstSeen,
		"anchors=" + seed.AnchorsDigest,
	} {
		if !strings.Contains(got.Title, want) {
			t.Fatalf("problem.title = %q, chýba segment %q", got.Title, want)
		}
	}
}

func TestProblemSeedFillsAssembledReport(t *testing.T) {
	seed := testProblemSeed()
	loop := NewAgentLoop(Config{ProblemSeed: seed, Logger: nopLogger{}})
	rep := loop.assembleFinalReport(newProblemSeedGuard(), &ModelResponse{FinalReport: &FinalReport{
		RootCause: RootCause{Status: StatusUnresolved, Statement: "partial"},
	}}, nil, "inv-problem-1")
	assertProblemSeedFilled(t, rep.Problem, seed)
}

func TestProblemSeedFillsSynthesizedReport(t *testing.T) {
	seed := testProblemSeed()
	loop := NewAgentLoop(Config{ProblemSeed: seed, Logger: nopLogger{}})
	rep := loop.synthesizeReport(newProblemSeedGuard(), []string{"finding"}, []string{"ev-1"}, "budget exhausted", nil)
	assertProblemSeedFilled(t, rep.Problem, seed)
	if !rep.Degraded {
		t.Fatal("syntetizovaný report musí ostať degraded=true (seed nesmie meniť verdict pole)")
	}
}

func TestProblemSeedNilKeepsProblemEmpty(t *testing.T) {
	loop := NewAgentLoop(Config{Logger: nopLogger{}})
	rep := loop.assembleFinalReport(newProblemSeedGuard(), &ModelResponse{FinalReport: &FinalReport{
		RootCause: RootCause{Status: StatusUnresolved, Statement: "partial"},
	}}, nil, "inv-problem-2")
	if rep.Problem != (Problem{}) {
		t.Fatalf("problem = %+v, čakám prázdny objekt (nil seed = no-op)", rep.Problem)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	problem, ok := doc["problem"].(map[string]any)
	if !ok {
		t.Fatalf("report.json nemá problem objekt: %s", raw)
	}
	if len(problem) != 0 {
		t.Fatalf("problem = %v, čakám prázdny objekt pri nil seed (omitempty polia)", problem)
	}
}

func TestProblemSummaryBounded(t *testing.T) {
	seed := testProblemSeed()
	seed.Fingerprint = strings.Repeat("x", testProblemLongFingerprintLen)
	title := problemSummary(seed)
	if strings.Contains(title, seed.Fingerprint) {
		t.Fatal("summary nesie plný fingerprint (bounded strop zlyhal)")
	}
	if len(title) >= testProblemLongFingerprintLen {
		t.Fatalf("summary dlhé %d B, čakám bounded text (< %d B)", len(title), testProblemLongFingerprintLen)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
