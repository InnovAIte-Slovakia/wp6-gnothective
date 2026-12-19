package main

// review finding — e2e (reportSinkAdapter.gateDraftVerdicts) dôkaz, že
// elimination_reason a quote_does_not_support sú ZÁVÄZNÉ pre verdikt.
//
// Fixtúry (fakeEvidenceRepo, žiadna DB):
//   - 52fae1c2-shaped: PROVEN report, claim citovaný na dôkaz držiteľa, citát
//     je doslovný ale claim nepodopiera (review finding flag) → verdict NIE JE PROVEN
//     (quote flag = UNVERIFIED rola), flag zostáva v reporte ako forenzný
//     záznam a verdict_reason pomenúva quote-support,
//   - negrounded eliminácia: elimination_reason nesúvisí s eliminated_by
//     dôkazom → eliminácia nemá COUNTER rolu, rival je nevyvrátený →
//     POTENTIAL_CANDIDATE (nikdy PROVEN), forenzný segment v verdict_reason,
//   - kontrola: grounded reason → PROVEN zostáva (zero-diff správanie).

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// er85SupportRaw — dôkaz držiteľa: Loki RBAC zamietnutie.
const er85SupportRaw = `cannot get resource "pods/log" in namespace "prod"`

// er85CounterRaw — POZITÍVNY protidôkaz eliminovanej hypotézy (absence
// payload nesmie podložiť elimináciu — review finding RC-F, D12 absence_backing).
const er85CounterRaw = `minio-0 | state=RUNNING | disk online | heal complete`

// er85FabricatedClaim — claim bez kotiev/čísel, ktorého doslovný citát
// (er85SupportRaw) claim nepodopiera → deterministický quote-support flag.
const er85FabricatedClaim = "DNS resolution of the anchor fails with no such host"

// er85EvidenceRow — jeden store.Evidence riadok pre fake repo.
func er85EvidenceRow(t *testing.T, id, raw string) store.Evidence {
	t.Helper()
	return store.Evidence{ID: mustUUID(t, id), RawResult: []byte(raw)}
}

// er85SinkWithEvidence — sink nad viacerými dôkazmi (fake repo byID mapa).
func er85SinkWithEvidence(t *testing.T, rows ...store.Evidence) *reportSinkAdapter {
	t.Helper()
	repo := &fakeEvidenceRepo{byID: make(map[pgtype.UUID]store.Evidence, len(rows))}
	for _, row := range rows {
		repo.byID[row.ID] = row
	}
	sink := newReportSink(&fakeReportRepo{}, repo, nil, nil, &captureLogger{})
	sink.threshold = 0.95
	return sink
}

// er85Report — PROVEN report s držiteľom (supportID) a eliminovaným rivalom
// (counterID + reason); claimText/quoted riadia quote-support flag.
func er85Report(supportID, counterID, reason, claimText, quoted string) agentloop.FinalReport {
	return agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusProven,
			Statement:   er85SupportRaw,
			Confidence:  0.9,
			EvidenceIDs: []string{supportID},
		},
		Claims: []agentloop.Claim{{
			Text:           claimText,
			EvidenceIDs:    []string{supportID},
			QuotedEvidence: []string{quoted},
		}},
		Hypotheses: []agentloop.Hypothesis{
			{ID: "H1", Status: agentloop.StatusActive, EvidenceIDs: []string{supportID}},
			{ID: "H2", Status: "eliminated", EliminatedBy: []string{counterID}, EliminationReason: reason},
		},
	}
}

// TestER85QuoteSupportBindingEndToEnd — 52fae1c2-shaped: quote flag sa stáva
// záväzným, flagy ostávajú v reporte (forenzný záznam), passed sa nemení.
func TestER85QuoteSupportBindingEndToEnd(t *testing.T) {
	supportID := "01a16212-7e5c-72ad-9c54-01f60981861b"
	counterID := "01a16212-91c7-7ab9-a979-82f22cfd51af"
	sink := er85SinkWithEvidence(t,
		er85EvidenceRow(t, supportID, er85SupportRaw),
		er85EvidenceRow(t, counterID, er85CounterRaw),
	)
	report := er85Report(supportID, counterID,
		"minio state RUNNING disk online heal complete", er85FabricatedClaim, er85SupportRaw)

	out, passed, verdicts := sink.gateDraftVerdicts(context.Background(), "inv-er85-quote", report)
	if !passed {
		t.Fatalf("passed=false, čakám true (quote flag nie je gate failure); verdicts=%+v", verdicts)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("claim verdicts=%+v, čakám 1× PASS (gate vidí len doslovný citát)", verdicts)
	}
	if out.RootCause.Status == agentloop.StatusProven {
		t.Fatal("AK #270: 52fae1c2-shaped report nesmie zostať PROVEN — quote flag je záväzný")
	}
	if out.RootCause.Status != agentloop.StatusUnresolved {
		t.Fatalf("status=%q, čakám %q (holder UNVERIFIED, rivali vyvrátení)", out.RootCause.Status, agentloop.StatusUnresolved)
	}
	// AK #270 bod 3: flagy ostávajú v reporte ako forenzný záznam.
	if len(out.QuoteSupportFlags) != 1 {
		t.Fatalf("QuoteSupportFlags=%+v, čakám 1 (forenzný záznam pre review queue)", out.QuoteSupportFlags)
	}
	if out.QuoteSupportFlags[0].Kind != citation.QuoteSupportKindDoesNotSupport {
		t.Fatalf("flag.Kind=%q, čakám %q", out.QuoteSupportFlags[0].Kind, citation.QuoteSupportKindDoesNotSupport)
	}
	if !strings.Contains(out.VerdictReason, "quote-support downgrade") {
		t.Fatalf("verdict_reason=%q nepomenúva quote-support príčinu", out.VerdictReason)
	}
	if !strings.Contains(out.VerdictReason, "quote-support suspect") {
		t.Fatalf("verdict_reason=%q nemá forenzný quote-support segment", out.VerdictReason)
	}
	if len(out.DecisiveEvidenceIDs) != 0 {
		t.Fatalf("decisive_evidence_ids=%v, čakám prázdne po PROVEN downgrade", out.DecisiveEvidenceIDs)
	}
}

// TestER85UngroundedEliminationEndToEnd — elimination_reason mimo eliminated_by
// dôkazu: eliminácia nesmie byť COUNTER → rival nevyvrátený → POTENTIAL_CANDIDATE.
func TestER85UngroundedEliminationEndToEnd(t *testing.T) {
	supportID := "01a16212-7e5c-72ad-9c54-01f60981861b"
	counterID := "01a16212-91c7-7ab9-a979-82f22cfd51af"
	sink := er85SinkWithEvidence(t,
		er85EvidenceRow(t, supportID, er85SupportRaw),
		er85EvidenceRow(t, counterID, er85CounterRaw),
	)
	report := er85Report(supportID, counterID,
		"The hypothesis is impossible because of a configuration mistake", er85SupportRaw, er85SupportRaw)

	out, passed, _ := sink.gateDraftVerdicts(context.Background(), "inv-er85-elim", report)
	if !passed {
		t.Fatal("passed=false, čakám true (grounding failure nie je gate failure)")
	}
	if out.RootCause.Status == agentloop.StatusProven {
		t.Fatal("AK #270: negrounded elimination_reason nikdy nesmie vydať PROVEN")
	}
	if out.RootCause.Status != agentloop.StatusPotentialCandidate {
		t.Fatalf("status=%q, čakám %q (nevyvrátený rival)", out.RootCause.Status, agentloop.StatusPotentialCandidate)
	}
	if !strings.Contains(out.VerdictReason, "elimination reason not grounded") {
		t.Fatalf("verdict_reason=%q nemá forenzný elimination-grounding segment", out.VerdictReason)
	}
	if len(out.PotentialRivals) != 1 || out.PotentialRivals[0].HypothesisID != "H2" {
		t.Fatalf("rivals=%+v, čakám H2 s chýbajúcim COUNTER", out.PotentialRivals)
	}
	if out.PotentialRivals[0].MissingRole != agentloop.PotentialRivalMissingCounter {
		t.Fatalf("missing_role=%q, čakám %q", out.PotentialRivals[0].MissingRole, agentloop.PotentialRivalMissingCounter)
	}
	if out.QuoteSupportFlags != nil {
		t.Fatalf("QuoteSupportFlags=%+v, čakám nil (claim podopretý citátom)", out.QuoteSupportFlags)
	}
}

// TestER85GroundedEliminationControl — kontrola: grounded reason nezúžuje
// verdikt (zero-diff správanie pre legitímne eliminácie).
func TestER85GroundedEliminationControl(t *testing.T) {
	supportID := "01a16212-7e5c-72ad-9c54-01f60981861b"
	counterID := "01a16212-91c7-7ab9-a979-82f22cfd51af"
	sink := er85SinkWithEvidence(t,
		er85EvidenceRow(t, supportID, er85SupportRaw),
		er85EvidenceRow(t, counterID, er85CounterRaw),
	)
	report := er85Report(supportID, counterID,
		"minio state RUNNING disk online heal complete", er85SupportRaw, er85SupportRaw)

	out, passed, _ := sink.gateDraftVerdicts(context.Background(), "inv-er85-control", report)
	if !passed {
		t.Fatal("passed=false, čakám true")
	}
	if out.RootCause.Status != agentloop.StatusProven {
		t.Fatalf("status=%q, čakám PROVEN (grounded eliminácia drží PROVEN)", out.RootCause.Status)
	}
	if len(out.DecisiveEvidenceIDs) == 0 {
		t.Fatal("decisive_evidence_ids prázdne, čakám support ∪ counter")
	}
	if out.PotentialRivals != nil {
		t.Fatalf("rivals=%+v, čakám nil pri PROVEN", out.PotentialRivals)
	}
	if strings.Contains(out.VerdictReason, "elimination reason not grounded") {
		t.Fatalf("verdict_reason=%q nemá obsahovať grounding failure pri grounded reason", out.VerdictReason)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
