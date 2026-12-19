package main

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// review finding (system rule 2) — carry z uloženého reportu je OR, nie
// plain overwrite: Degraded nastavený skôr v tomto behu (kolízia,
// gate_unavailable) nesmie zmiznúť, keď uložený report nesie
// quorum_degraded=false; a naopak carry=true flag nastaví. Chýbajúci report
// (prvý zápis) flag nemení.

// TestER44LoadExistingReportPreservesDegraded — OR-monotonicita carry.
func TestER44LoadExistingReportPreservesDegraded(t *testing.T) {
	cases := []struct {
		name       string
		existing   *store.Report
		preset     bool
		presetKind string
		wantFlag   bool
		wantKind   string
	}{
		{
			name:       "pre-set flag prežíva carry false",
			existing:   &store.Report{QuorumDegraded: false},
			preset:     true,
			presetKind: agentloop.DegradedKindQuorumChainCollision,
			wantFlag:   true,
			wantKind:   agentloop.DegradedKindQuorumChainCollision,
		},
		{
			name:     "carry true nastaví flag",
			existing: &store.Report{QuorumDegraded: true},
			wantFlag: true,
			wantKind: "",
		},
		{
			name:       "prvý report (ErrNotFound) flag nemení",
			existing:   nil,
			preset:     true,
			presetKind: agentloop.DegradedKindVerifierFailed,
			wantFlag:   true,
			wantKind:   agentloop.DegradedKindVerifierFailed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := newReportSink(&fakeReportRepo{existing: tc.existing}, &fakeEvidenceRepo{}, nil, nil, nilLogger())
			rep := agentloop.FinalReport{Degraded: tc.preset, DegradedKind: tc.presetKind}

			if _, _, err := sink.loadExistingReport(context.Background(), mustUUID(t, store.NewID().String()), &rep); err != nil {
				t.Fatalf("loadExistingReport: %v", err)
			}
			if rep.Degraded != tc.wantFlag {
				t.Fatalf("Degraded=%v, čakám %v (rule 2: carry je OR)", rep.Degraded, tc.wantFlag)
			}
			if rep.DegradedKind != tc.wantKind {
				t.Fatalf("DegradedKind=%q, čakám %q", rep.DegradedKind, tc.wantKind)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
