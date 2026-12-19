package citation

// E15 (review finding, item 15) — testy diskriminátora tool_error obálky a
// zákazu „error = absence": AK-1 (ten istý záznam je citovateľný ako TVRDENIE
// o zlyhaní — claim aj root_cause/surviving povrch PASS) vs AK-2 (NIKDY
// nepodloží elimináciu — eliminated_by FAIL s vlastným dôvodom).
// Deterministické, čisto in-memory (fakeStore).

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

const (
	// toolErrFixtureID — id evidence riadku s tool_error obálkou.
	toolErrFixtureID = "te-1"
	// toolErrFixtureText — verbatim text chyby (≥3 tokeny → citovateľný).
	toolErrFixtureText = "timeout exceeded for service checkout-api after 30000ms retry budget exhausted upstream"
	// toolErrFixtureQuote — doslovný výsek z textu chyby (claim quote).
	toolErrFixtureQuote = "retry budget exhausted upstream"
)

// toolErrFixtureRaw — obálka postavená PRODUKČNÝM builderom agentloop (nie
// ručne písaný JSON): ekvivalenčný pin single-source markera medzi builderom a
// diskriminátorom (pattern).
func toolErrFixtureRaw(t *testing.T) []byte {
	t.Helper()
	raw, err := agentloop.BuildToolErrorEnvelope(
		"loki_query", `{service_name="checkout-api"}`,
		errors.New(toolErrFixtureText),
		time.Date(2026, 10, 25, 6, 30, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("BuildToolErrorEnvelope: %v", err)
	}
	return raw
}

// TestIsToolErrorEnvelope — klasifikačná tabuľka: produkčný builder TRUE,
// prázdne tvary requirements FALSE (disjunktnosť), marker bez textu chyby FALSE
// iný typ FALSE, malformed/non-objekt FALSE, rozšírený objekt (jsonb readback
// s extra kľúčmi) TRUE — rozhoduje štruktúra, nie bajtová identita
// (pitfall note: jsonb normalizuje).
func TestIsToolErrorEnvelope(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want bool
	}{
		{"builder output", toolErrFixtureRaw(t), true},
		{"jsonb readback s extra kľúčmi", []byte(`{"class":"timeout","error":"loki_query timeout","query":"q","tool":"loki_query","ts":"2026-10-25T06:30:00Z","type":"tool_error","x_extra":1}`), true},
		{"kanonický prázdny stamp", []byte(EmptyEvidenceStamp), false},
		{"citovateľná absence", []byte(`{"text":"0 entries for foo","empty":true}`), false},
		{"marker bez textu chyby", []byte(`{"type":"tool_error","tool":"loki_query"}`), false},
		{"iný typ", []byte(`{"type":"other","error":"boom"}`), false},
		{"plain text", []byte("loki_query failed after retries"), false},
		{"json null", []byte("null"), false},
		{"malformed", []byte(`{"type":`), false},
		{"whitespace", []byte("   "), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsToolErrorEnvelope(tc.raw); got != tc.want {
				t.Fatalf("IsToolErrorEnvelope(%q) = %v, čakám %v", tc.raw, got, tc.want)
			}
		})
	}
}

// TestToolErrorEnvelopeDisjointFromEmptyClasses — obálka NIE JE prázdny tvar:
// prázdno (tool zbehol, nič nevrátil) a chyba (tool zlyhal) musia zostať
// rozlíšiteľné aj po jsonb readbacku; inak by E15 guard ticho prepadol do
// requirements klasifikácie.
func TestToolErrorEnvelopeDisjointFromEmptyClasses(t *testing.T) {
	raw := toolErrFixtureRaw(t)
	if IsEmptyEvidence(raw) {
		t.Fatal("tool_error obálka klasifikovaná ako prázdna evidence (kolízia s T-917)")
	}
	if IsCitableEmpty(raw) {
		t.Fatal("tool_error obálka klasifikovaná ako citovateľná prázdna obálka (kolízia s T-937)")
	}
	if !IsToolErrorEnvelope(raw) {
		t.Fatal("builder output neuznaný vlastným diskriminátorom")
	}
}

// TestGateEvidenceIDsToolErrorBackingMatrix — AK-1/AK-2 v jednej matici: TEN
// ISTÝ tool_error záznam PASSuje na root_cause aj surviving hypothesis povrchu
// (citovateľné tvrdenie o zlyhaní), ale na eliminated_by FAILuje s dôvodom
// tool_error_backing (zlyhanie nie je protidôkaz).
func TestGateEvidenceIDsToolErrorBackingMatrix(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{toolErrFixtureID: toolErrFixtureRaw(t)}}
	ids := []string{toolErrFixtureID}

	for _, surface := range []string{SurfaceRootCause, SurfaceHypothesis} {
		verdicts, err := GateEvidenceIDs(context.Background(), surface, -1, "", ids, store)
		if err != nil {
			t.Fatalf("%s: GateEvidenceIDs: %v", surface, err)
		}
		if len(verdicts) != 1 || !verdicts[0].Pass {
			t.Fatalf("%s: verdikty=%+v, čakám PASS (AK-1: zlyhanie je citovateľné)", surface, verdicts)
		}
	}

	verdicts, err := GateEvidenceIDs(context.Background(), SurfaceEliminatedBy, 0, "h-elim", ids, store)
	if err != nil {
		t.Fatalf("eliminated_by: GateEvidenceIDs: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("eliminated_by: verdikty=%+v, čakám FAIL (AK-2: error nesmie podložiť elimináciu)", verdicts)
	}
	if verdicts[0].Reason != ReasonToolErrorBacking {
		t.Fatalf("eliminated_by: reason=%q, čakám %q", verdicts[0].Reason, ReasonToolErrorBacking)
	}
	if verdicts[0].Detail() == "" {
		t.Fatal("eliminated_by: Detail() prázdny pre tool_error_backing")
	}
}

// TestGateClaimCitesToolErrorEnvelope — AK-1 claim cesta: claim s doslovným
// výsekom textu chyby a tool_error evidence_id prejde claim gate-om (model
// môže tvrdiť „nástroj zlyhal s X" a gate to overí).
func TestGateClaimCitesToolErrorEnvelope(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{toolErrFixtureID: toolErrFixtureRaw(t)}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "service checkout-api timeout exceeded",
		EvidenceIDs:    []string{toolErrFixtureID},
		QuotedEvidence: []string{toolErrFixtureQuote},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("claim verdikty=%+v, čakám PASS (AK-1: claim o zlyhaní prejde gate)", verdicts)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
