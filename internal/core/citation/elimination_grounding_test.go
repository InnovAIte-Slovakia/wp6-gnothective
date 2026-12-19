package citation

// review finding — testy deterministického elimination_reason groundingu.
//
// Kotvy:
//   - grounded = zdieľaná entita (anchor) ALEBO zdieľané číslo ALEBO obsahový
//     token overlap ≥ 2 s gate-verified eliminated_by dôkazom (rovnaké helpery
//     ako quote-support check, review finding)
//   - prázdny reason = NOT grounded (fail-closed: bez textual justification
//     nemá eliminácia textual oporu),
//   - eliminated_by bez gate-verified ID = mimo checku (nepodloženú elimináciu
//     rieši existujúci Q7 repair pass — žiadny druhý výklad backingu),
//   - source query dôkazu je súčasť porovnávacej bázy (rovnaká zmluva ako
//     entitná báza claim gate-u).

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// TestEliminationReasonGroundedPredicate — tri zložky groundingu + fail-closed
// hrany. Fixtúry sú reálne tvary elimination_reason/evidence z korpusu.
func TestEliminationReasonGroundedPredicate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		reason   string
		evidence []string
		want     bool
	}{
		{
			name:     "zdieľané obsahové tokeny (query + 0 entries) → grounded",
			reason:   `Query for slow|heal|disk|offline|timeout|i/o on app=minio returned 0 entries.`,
			evidence: []string{`0 entries for {app="minio"} |~ "slow|heal|disk|offline|timeout|i/o"`},
			want:     true,
		},
		{
			name:     "zdieľané číslo (0 series) → grounded",
			reason:   "0 series for metric node_cpu_seconds_total",
			evidence: []string{"node_cpu_seconds_total{cpu=\"0\"} 0"},
			want:     true,
		},
		{
			name:     "zdieľaná entita (IP anchor) → grounded",
			reason:   "connection reset from 203.0.113.184 observed in logs",
			evidence: []string{"write tcp 203.0.113.183:9000->203.0.113.184:60426: connection reset by peer"},
			want:     true,
		},
		{
			name:     "nesúvisiaci reason (všeobecná veta) → NOT grounded",
			reason:   "The hypothesis is impossible because of a configuration mistake",
			evidence: []string{"cpu saturation 95 percent on node-7"},
			want:     false,
		},
		{
			name:     "prázdny reason → NOT grounded (fail-closed)",
			reason:   "   ",
			evidence: []string{"cpu saturation 95 percent on node-7"},
			want:     false,
		},
		{
			name:     "prázdna báza → NOT grounded",
			reason:   "0 series for metric node_cpu_seconds_total",
			evidence: nil,
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := EliminationReasonGrounded(tc.reason, tc.evidence); got != tc.want {
				t.Fatalf("EliminationReasonGrounded=%v, čakám %v (reason=%q evidence=%q)", got, tc.want, tc.reason, tc.evidence)
			}
		})
	}
}

// TestGateEliminationGroundingReport — report-level pass: grounded eliminácia
// bez failure, ungrounded nesie index + diagnostiku, legacy (bez eliminated_by)
// a neverifikovaný eliminated_by sú mimo checku.
func TestGateEliminationGroundingReport(t *testing.T) {
	t.Parallel()
	store := &fakeStore{data: map[string][]byte{
		"ev-counter": []byte("0 entries for {app=\"minio\"} |~ \"slow|heal|disk|offline|timeout|i/o\""),
		"ev-other":   []byte("cpu saturation 95 percent on node-7"),
	}}
	store.sources = map[string]string{"ev-counter": `{app="minio"} |~ "slow|heal"`}
	report := agentloop.FinalReport{Hypotheses: []agentloop.Hypothesis{
		{ID: "H1", Status: "active", EvidenceIDs: []string{"ev-other"}},
		{ID: "H2", Status: "eliminated", EliminatedBy: []string{"ev-counter"}, EliminationReason: "0 entries on app=minio for slow/heal/disk queries"},
		{ID: "H3", Status: "eliminated", EliminatedBy: []string{"ev-other"}, EliminationReason: "The hypothesis is impossible because of a configuration mistake"},
		{ID: "H4", Status: "eliminated", EliminationReason: "legacy elimination without eliminated_by"},
		{ID: "H5", Status: "eliminated", EliminatedBy: []string{"ev-unverified"}, EliminationReason: "not covered by grounding basis"},
	}}
	verified := map[string]bool{"ev-counter": true, "ev-other": true}

	got, err := GateEliminationGrounding(context.Background(), report, store, verified)
	if err != nil {
		t.Fatalf("GateEliminationGrounding: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("failures=%+v, čakám presne 1 (H3 — ungrounded)", got)
	}
	if got[0].HypothesisIndex != 2 || got[0].HypothesisID != "H3" {
		t.Fatalf("failure index/id=%d/%q, čakám 2/H3", got[0].HypothesisIndex, got[0].HypothesisID)
	}
	if len(got[0].EvidenceIDs) != 1 || got[0].EvidenceIDs[0] != "ev-other" {
		t.Fatalf("failure evidence_ids=%v, čakám [ev-other]", got[0].EvidenceIDs)
	}
	if got[0].Reason == "" {
		t.Fatal("failure reason je prázdny — diagnostika sharedAnchors/sharedNumbers/tokenOverlap chýba")
	}
}

// TestGateEliminationGroundingStoreError — store chyba v grounding passe sa
// NESMIE ticho ignorovať (grounding by sa aplikoval naslepo).
func TestGateEliminationGroundingStoreError(t *testing.T) {
	t.Parallel()
	store := &fakeStore{failAll: true}
	report := agentloop.FinalReport{Hypotheses: []agentloop.Hypothesis{
		{ID: "H1", Status: "eliminated", EliminatedBy: []string{"ev-1"}, EliminationReason: "0 series for metric x"},
	}}
	_, err := GateEliminationGrounding(context.Background(), report, store, map[string]bool{"ev-1": true})
	if err == nil {
		t.Fatal("err=nil, čakám store chybu (grounding nesmie bežať naslepo)")
	}
}

// er85StorageTruncatedStore — Material nesie DS-08 head-obálku (StorageTruncated):
// chýbajúci token je nedokázateľný → grounding sa nesmie vyhlásiť ako failure.
type er85StorageTruncatedStore struct{ fakeStore }

func (s *er85StorageTruncatedStore) Get(ctx context.Context, id string) (Material, bool, error) {
	mat, found, err := s.fakeStore.Get(ctx, id)
	mat.StorageTruncated = true
	return mat, found, err
}

// TestGateEliminationGroundingTruncatedBasis — D13 precedens (review finding #216)
// orezaný KEY-LINE VIEW nesmie vytvoriť falošný ungrounded — báza sa rozšíri
// na plné uložené raw; DS-08 obálka naopak ungrounded NEDOKAZUJE (fail-open).
func TestGateEliminationGroundingTruncatedBasis(t *testing.T) {
	t.Parallel()
	lines := make([]string, 0, 60)
	for i := 0; i < 59; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d filler without payload", i))
	}
	lines = append(lines, "sustained ingest latency 4321 ms")
	fullRaw := []byte(strings.Join(lines, "\n"))
	report := agentloop.FinalReport{Hypotheses: []agentloop.Hypothesis{
		{ID: "H1", Status: "eliminated", EliminatedBy: []string{"ev-trunc"},
			EliminationReason: "sustained ingest latency 4321 ms observed on the node"},
	}}
	verified := map[string]bool{"ev-trunc": true}

	viewStore := &fakeStore{data: map[string][]byte{"ev-trunc": fullRaw}, truncated: map[string]bool{"ev-trunc": true}}
	if got, err := GateEliminationGrounding(context.Background(), report, viewStore, verified); err != nil || len(got) != 0 {
		t.Fatalf("truncated view: failures=%+v err=%v, čakám 0 (plné raw obsahuje reason)", got, err)
	}

	envelopeStore := &er85StorageTruncatedStore{fakeStore{data: map[string][]byte{"ev-trunc": fullRaw}}}
	unrelated := agentloop.FinalReport{Hypotheses: []agentloop.Hypothesis{
		{ID: "H1", Status: "eliminated", EliminatedBy: []string{"ev-trunc"}, EliminationReason: "completely unrelated prose about configuration"},
	}}
	if got, err := GateEliminationGrounding(context.Background(), unrelated, envelopeStore, verified); err != nil || len(got) != 0 {
		t.Fatalf("storage-truncated: failures=%+v err=%v, čakám 0 (neprítomnosť tokenu je nedokázateľná)", got, err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
