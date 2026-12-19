//go:build qualityreplay

// Determinizmus replayu nad REÁLNYM zmrazeným korpusom (AK-1).
// Beží len na vyžiadanie: go test -tags qualityreplay ./internal/qualityreplay/
// (20 MB korpus, plný gate replay 466 claimov — nie pre každý `go test ./...`).

package qualityreplay

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// realCorpusDir — korpus z Group A (relatívne k package adresáru:
// internal/qualityreplay → repo root je ../../).
const realCorpusDir = "../../tools/claim-audit/golden"

// maxReplayDuration — strop behu (AK-1: replay musí byť prakticky použiteľný).
const maxReplayDuration = 10 * time.Minute

// TestQualityReplayDeterminism — celý replay 2×, bajtová zhoda JSON výstupu
// a runtime pod stropom. Toto je AK-1 dôkaz determinizmu.
func TestQualityReplayDeterminism(t *testing.T) {
	if _, err := os.Stat(filepath.Join(realCorpusDir, "manifest.json")); err != nil {
		t.Skipf("realny korpus nie je k dispozicii: %v", err)
	}
	c, err := LoadCorpus(realCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	if got, want := len(c.Investigations), c.Manifest.Counts.WithReport; got != want {
		t.Fatalf("nacitanych investigacii = %d, manifest with_report = %d", got, want)
	}

	start := time.Now()
	first, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay #1: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > maxReplayDuration {
		t.Fatalf("replay trval %v, strop je %v", elapsed, maxReplayDuration)
	}

	second, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay #2: %v", err)
	}

	a, err := json.MarshalIndent(first, "", "  ")
	if err != nil {
		t.Fatalf("marshal #1: %v", err)
	}
	b, err := json.MarshalIndent(second, "", "  ")
	if err != nil {
		t.Fatalf("marshal #2: %v", err)
	}
	if string(a) != string(b) {
		t.Fatalf("replay NIE JE deterministicky: dva behy sa lisia (len #1=%d, len #2=%d)", len(a), len(b))
	}

	t.Logf("AK-1: replay %d investigacii, %d claimov, %d PASS, %d FAIL, gate chyby %d, runtime %v, vystup %d B",
		len(first.Investigations), first.ClaimsTotal, first.ClaimsPass, first.ClaimsFailed,
		first.GateErrorCount, elapsed, len(a))
}

// TestQualityReplayDeterminismRuntimeVerdicts — requirement
// §5.5): determinizmus E3-aktívneho replayu. Ten istý korpus 2× → rovnaký
// verdikt, survivorská množina AJ trieda absence pre každú investigáciu.
// Bez tohto testu by determinizmus pokrýval len claim gate (ReplayResult),
// kým nová vetva klasifikátora (StreamLive) by mohla byť nedeterministická
// a gate by to nezachytil. Názov začína TestQualityReplayDeterminism, takže
// ho CI job quality-replay-delta spúšťa svojím -run filtrom.
func TestQualityReplayDeterminismRuntimeVerdicts(t *testing.T) {
	for _, tc := range akRuntimeGateCorpora {
		t.Run(tc.Label, func(t *testing.T) {
			if _, err := os.Stat(tc.Dir); err != nil {
				t.Skipf("korpus %s nie je dostupný (%v)", tc.Dir, err)
			}
			corpus, err := LoadCorpus(tc.Dir)
			if err != nil {
				t.Fatalf("%s: LoadCorpus: %v", tc.Label, err)
			}
			first := akRuntimeOutcomes(t, corpus)
			second := akRuntimeOutcomes(t, corpus)
			if !akRuntimeOutcomeEqual(first, second) {
				t.Fatalf("%s: runtime verdikty NIE SÚ deterministické (dva behy sa líšia)", tc.Label)
			}
			t.Logf("%s: 2× rovnaký verdikt + survivors + triedy absence (%d investigácií)", tc.Label, len(first))
		})
	}
}

// akRuntimeOutcomeEqual — hlboká zhoda dvoch outcome snapshotov (determinizmus
// gate-u: 2× beh musí dať presne tie isté verdikty/survivorov/triedy).
// Definované v tagovanom súbore, lebo mimo qualityreplay tagu nemá volajúceho.
func akRuntimeOutcomeEqual(a, b []akRuntimeSnapEntry) bool {
	return reflect.DeepEqual(a, b)
}

// TestRealCorpusReportRoundtrip — drift check: každý report.json z reálneho
// korpusu sa unmarshal do agentloop.FinalReport a počet claimov/hypotéz v
// typovanom reporte sedí s počtom v surovom JSON (žiadne ticho stratené polia).
func TestRealCorpusReportRoundtrip(t *testing.T) {
	if _, err := os.Stat(filepath.Join(realCorpusDir, "manifest.json")); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
	c, err := LoadCorpus(realCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	var withReport, claims, hyps int
	for _, inv := range c.Investigations {
		if inv.Report == nil {
			continue
		}
		withReport++
		claims += len(inv.Report.Final.Claims)
		hyps += len(inv.Report.Final.Hypotheses)

		var raw struct {
			Claims     []json.RawMessage `json:"claims"`
			Hypotheses []json.RawMessage `json:"hypotheses"`
		}
		if err := json.Unmarshal(inv.Report.JSON, &raw); err != nil {
			t.Fatalf("%s: raw parse: %v", inv.InvestigationID, err)
		}
		if len(raw.Claims) != len(inv.Report.Final.Claims) {
			t.Fatalf("%s: claims drift %d vs %d", inv.InvestigationID, len(raw.Claims), len(inv.Report.Final.Claims))
		}
		if len(raw.Hypotheses) != len(inv.Report.Final.Hypotheses) {
			t.Fatalf("%s: hypotheses drift %d vs %d", inv.InvestigationID, len(raw.Hypotheses), len(inv.Report.Final.Hypotheses))
		}
	}
	if withReport != c.Manifest.Counts.WithReport {
		t.Fatalf("reportov = %d, manifest with_report = %d", withReport, c.Manifest.Counts.WithReport)
	}
	if claims != 466 {
		t.Fatalf("claimov = %d, korpus v1 ma 466", claims)
	}
	t.Logf("roundtrip OK: %d reportov, %d claimov, %d hypotez", withReport, claims, hyps)
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding requirement: TestQualityReplayDeterminismRuntimeVerdicts — 2× determinizmus E3-aktívneho replayu na verdikt + survivors + triedy absence pre golden/v2/v3; názov zámerne začína TestQualityReplayDeterminism, aby ho CI quality-replay-delta -run filter spúšťal)
