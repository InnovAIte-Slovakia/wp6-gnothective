//go:build qualityreplay

// AK-1(b) — no-drift guard pre zmrazený korpus (P-1 S5).
//
// Dôkaz: (1) LoadCorpus overí SHA-256 každého korpusového súboru proti
// manifestu (pitfall note: korpus je immutable; akákoľvek zmena fixture
// zlyhá fail-loud), (2) DVA replaye nad tým istým pristine korpusom dajú
// bajtovo identický metrics.json (artefakt, ktorý CI `replay-quality`
// porovnáva) — žiadny drift vstupov ani nededeterminizmus výstupu.
//
// Build tag `qualityreplay` = precedens balíka (determinism_test.go): 20 MB
// korpus + plný gate replay 466 claimov nepatrí do každého `go test ./...`.
// Spustenie: go test -tags qualityreplay ./internal/qualityreplay/
package qualityreplay

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestPristineCorpusMetricsNoDrift — pristine korpus + 2× replay → metrics.json
// bajtovo identický (AK-1(b): žiadny drift po zmenách v tool vrstve, ktoré
// korpus nijako nemenia).
func TestPristineCorpusMetricsNoDrift(t *testing.T) {
	if _, err := os.Stat(filepath.Join(realCorpusDir, "manifest.json")); err != nil {
		t.Skipf("realny korpus nie je k dispozicii: %v", err)
	}
	c, err := LoadCorpus(realCorpusDir) // hash-verifikácia = pristine dôkaz
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	if got, want := len(c.Investigations), c.Manifest.Counts.WithReport; got != want {
		t.Fatalf("nacitanych investigacii = %d, manifest with_report = %d", got, want)
	}

	first, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay #1: %v", err)
	}
	firstMetrics, err := json.MarshalIndent(c.MetricsFile(first), "", "  ")
	if err != nil {
		t.Fatalf("marshal metrics #1: %v", err)
	}

	second, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay #2: %v", err)
	}
	secondMetrics, err := json.MarshalIndent(c.MetricsFile(second), "", "  ")
	if err != nil {
		t.Fatalf("marshal metrics #2: %v", err)
	}

	if !bytes.Equal(firstMetrics, secondMetrics) {
		t.Fatalf("metrics.json NIE JE bajtovo stabilný (drift): #1=%d B, #2=%d B", len(firstMetrics), len(secondMetrics))
	}
	if first.CorpusDigest != second.CorpusDigest || first.CorpusDigest != c.Digest() {
		t.Fatalf("corpus digest sa líši: #1=%s #2=%s corpus=%s",
			first.CorpusDigest, second.CorpusDigest, c.Digest())
	}
	if first.ClaimsTotal != second.ClaimsTotal || first.ClaimsPass != second.ClaimsPass {
		t.Fatalf("claim počty sa líšia: #1=%d/%d #2=%d/%d",
			first.ClaimsTotal, first.ClaimsPass, second.ClaimsTotal, second.ClaimsPass)
	}
	t.Logf("AK-1(b): pristine korpus %d investigacii, %d claimov (%d PASS), metrics.json %d B stabilný",
		len(c.Investigations), first.ClaimsTotal, first.ClaimsPass, len(firstMetrics))
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
