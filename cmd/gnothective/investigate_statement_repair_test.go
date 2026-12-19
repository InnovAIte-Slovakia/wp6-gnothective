// review finding (S4) — reportSinkAdapter statement repair surface: D13
// grounding demócia (statement_not_grounded) je report-level, preto hint
// vzniká v statement-aware portе (GateWithStatementRepair). Hint nesie PRESNE
// materiál demotion message (tokens=[…] — žiadny prepočet). Žiadny hint:
// enforce=false (WARN mód — nič sa nedemuje), review finding store chyba (fail-closed
// grounding nebežal) a zero-claims report (gate cesta je short-circuitnutá).
// Re-gate (druhé volanie portu s prepísaným statementom) je jediný arbiter —
// podložený statement demóciu nemá. Čisté (bez DB): fake evidence repository.
package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// statementRepairClaim — claim, ktorý citation gate PASSne (quote je
// byte-verbatim výrez z fixture dôkazu, žiadne čísla/entity na overenie).
func statementRepairClaim(evidID string) agentloop.Claim {
	const quote = "write: connection reset by peer"
	return agentloop.Claim{Text: quote, EvidenceIDs: []string{evidID}, QuotedEvidence: []string{quote}}
}

// statementRepairDraft — PROVEN draft s fabricovaným statementom (93.7% v
// dôkaze nie je) a jedným PASS claimom.
func statementRepairDraft(evidID string, claims []agentloop.Claim) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status: agentloop.StatusProven, Statement: fabricatedStatement, EvidenceIDs: []string{evidID},
		},
		Claims: claims,
	}
}

// TestGateWithStatementRepairDemotesWithHint — would-demote → report sa
// demuje presne ako dnes (status + elimination_reason + verdict_reason), ale
// statement-aware port vráti hint s tokenmi a textom draftu; tokens hintu sú
// TEN ISTÝ materiál, aký nesie demotion message (žiadny prepočet) a claim
// hinty ostávajú prázdne (claimy prešli).
func TestGateWithStatementRepairDemotesWithHint(t *testing.T) {
	sink, _, evidID := statementGroundingFixture(t)
	invID := store.NewID().String()
	draft := statementRepairDraft(evidID, []agentloop.Claim{statementRepairClaim(evidID)})

	gated, passed, hints, stmt := sink.GateWithStatementRepair(context.Background(), invID, draft)
	if !passed {
		t.Fatal("passed=false, čakám true (demotion je report-level, claim gate prešiel)")
	}
	if len(hints) != 0 {
		t.Fatalf("claim hints=%d, čakám 0 (claimy prešli)", len(hints))
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (D13 demotion)", gated.RootCause.Status)
	}
	if gated.RootCause.EliminationReason != "statement_not_grounded" {
		t.Fatalf("elimination_reason=%q, čakám statement_not_grounded", gated.RootCause.EliminationReason)
	}
	if stmt == nil {
		t.Fatal("statement hint=nil, čakám hint (grounding reálne demoval)")
	}
	if stmt.Statement != fabricatedStatement {
		t.Fatalf("hint statement=%q, čakám draft statement", stmt.Statement)
	}
	if !strings.Contains(strings.Join(stmt.Tokens, ", "), "93.7%") {
		t.Fatalf("hint tokens=%v, čakám nepodložený token 93.7%%", stmt.Tokens)
	}
	// Single-source: hint tokeny = materiál demotion message.
	if !strings.Contains(gated.VerdictReason, "tokens=["+stmt.Detail()+"]") {
		t.Fatalf("verdict_reason=%q, čakám tokens=[%s] (rovnaký materiál ako hint)", gated.VerdictReason, stmt.Detail())
	}
}

// TestGateWithStatementRepairGroundedNoHint — podložený statement: žiadna
// demócia, žiadny hint (nič nie je na repaire).
func TestGateWithStatementRepairGroundedNoHint(t *testing.T) {
	sink, _, evidID := statementGroundingFixture(t)
	draft := statementRepairDraft(evidID, []agentloop.Claim{statementRepairClaim(evidID)})
	draft.RootCause.Statement = groundedStatement

	gated, passed, _, stmt := sink.GateWithStatementRepair(context.Background(), store.NewID().String(), draft)
	if !passed || gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("passed=%v status=%q, čakám PASS + PROVEN", passed, gated.RootCause.Status)
	}
	if stmt != nil {
		t.Fatalf("statement hint=%+v, čakám nil (statement je podložený)", stmt)
	}
}

// TestStatementRepairHintWarnModeNoHint — enforce=false (WARN mód): grounding
// nič nedemuje, takže repair nemá čo opravovať → žiadny hint.
func TestStatementRepairHintWarnModeNoHint(t *testing.T) {
	sink, _, evidID := statementGroundingFixture(t)
	draft := statementRepairDraft(evidID, []agentloop.Claim{statementRepairClaim(evidID)})

	out, outcome := sink.applyStatementGroundingGate(context.Background(), store.NewID().String(), draft, false)
	if !outcome.ran || outcome.demoted {
		t.Fatalf("outcome=%+v, čakám ran=true demoted=false (WARN mód)", outcome)
	}
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (WARN mód nemení status)", out.RootCause.Status)
	}
	if h := statementRepairHint(draft, outcome); h != nil {
		t.Fatalf("statement hint=%+v, čakám nil (enforce=false → žiadny repair turn)", h)
	}
}

// TestStatementRepairHintStoreUnavailableNoHint — review finding fail-closed: store
// chyba = grounding nebežal (ran=false) → report nesie gate_unavailable
// signál a statement repair sa NEvymýšľa (fail-closed semantika ostáva).
func TestStatementRepairHintStoreUnavailableNoHint(t *testing.T) {
	evRepo := &fakeEvidenceRepo{getErr: errors.New("db down")}
	sink := newReportSink(&fakeReportRepo{}, evRepo, nil, nil, &captureLogger{})
	sink.threshold = 0.95
	draft := statementRepairDraft(store.NewID().String(), nil)

	out, outcome := sink.applyStatementGroundingGate(context.Background(), store.NewID().String(), draft, statementGroundingEnforce)
	if outcome.ran || outcome.demoted {
		t.Fatalf("outcome=%+v, čakám ran=false demoted=false (fail-closed)", outcome)
	}
	if !strings.Contains(out.VerdictReason, "gate_unavailable: d13_grounding") {
		t.Fatalf("verdict_reason=%q, čakám fail-closed segment", out.VerdictReason)
	}
	if h := statementRepairHint(draft, outcome); h != nil {
		t.Fatalf("statement hint=%+v, čakám nil (grounding nebežal)", h)
	}
}

// TestGateWithStatementRepairZeroClaimsNoHint — zero-claims report: gate cesta
// je short-circuitnutá (spec S4 bod 9) — grounding síce beží, ale statement
// repair sa neponúka.
func TestGateWithStatementRepairZeroClaimsNoHint(t *testing.T) {
	sink, _, evidID := statementGroundingFixture(t)
	draft := statementRepairDraft(evidID, nil)

	gated, passed, hints, stmt := sink.GateWithStatementRepair(context.Background(), store.NewID().String(), draft)
	if !passed {
		t.Fatal("passed=false, čakám true (groundingRan bez claim gate)")
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (grounding demuje aj bez claims[])", gated.RootCause.Status)
	}
	if len(hints) != 0 || stmt != nil {
		t.Fatalf("hints=%d stmt=%+v, čakám žiadny hint (zero-claims = no-op)", len(hints), stmt)
	}
}

// TestGateWithStatementRepairRegatedGrounded — re-gate (druhé volanie portu)
// s prepísaným statementom: grounding je jediný arbiter, demócia zmizne a
// hint sa už neponúka.
func TestGateWithStatementRepairRegatedGrounded(t *testing.T) {
	sink, _, evidID := statementGroundingFixture(t)
	invID := store.NewID().String()
	draft := statementRepairDraft(evidID, []agentloop.Claim{statementRepairClaim(evidID)})
	repaired := draft
	repaired.RootCause.Statement = groundedStatement

	gated, passed, _, stmt := sink.GateWithStatementRepair(context.Background(), invID, repaired)
	if !passed {
		t.Fatal("passed=false, čakám true (re-gate PASS)")
	}
	if gated.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (podložený statement → žiadna demócia)", gated.RootCause.Status)
	}
	if gated.RootCause.EliminationReason != "" {
		t.Fatalf("elimination_reason=%q, čakám prázdny", gated.RootCause.EliminationReason)
	}
	if stmt != nil {
		t.Fatalf("statement hint=%+v, čakám nil (re-gate prešiel)", stmt)
	}
}

// TestGateWithRepairLegacyNoStatementHint — starý ReportRepairGate port
// (GateWithRepair) ostáva bez statement surface (spätná kompatibilita);
// demócia aj passed semantika sú nezmenené.
func TestGateWithRepairLegacyNoStatementHint(t *testing.T) {
	sink, _, evidID := statementGroundingFixture(t)
	draft := statementRepairDraft(evidID, []agentloop.Claim{statementRepairClaim(evidID)})

	gated, passed, hints := sink.GateWithRepair(context.Background(), store.NewID().String(), draft)
	if !passed || len(hints) != 0 {
		t.Fatalf("passed=%v hints=%d, čakám true/0", passed, len(hints))
	}
	if gated.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám UNRESOLVED (legacy port demóciu nezamlča)", gated.RootCause.Status)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
