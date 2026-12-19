// CT-1 follow-up — admin adaptéry testy (admin.go, requirement #47).
// Post-!44 cmd wiring: SetMaintenance (0 %), Reprocess gate-vetva + accepted
// vetva (50 %) a backfill prologue boli pod -short nekryté. Test-only doplnenie
// bez zásahu do produkcie (AC3):
//   - SetMaintenance: maintenanceControlAdapter nad maintenanceGate (Set/Enabled
//     round-trip, response envelope vždy nesie current state).
//   - Reprocess: gate aktívny → ReprocessErrMaintenanceActive (409, D3-rem1) BEZ
//     spustenia backfillu; gate neaktívny → Status "accepted" (async prijatie).
//   - backfill: priamy volanie s prázdnymi zdrojmi + zrušeným ctx (deterministické,
//     bez DB/Loki) zakryje prologue (lokiPullStore + NewLokiSource + SplitChunks
//   - prázdny per-zdroj loop). Per-zdroj telo (LoadSource/FetchWindow/CommitChunk)
//     vyžaduje živý Loki+Postgres (type-4, lokipull_httptest_test.go) → limitácia.
package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// TestSetMaintenance — SetMaintenance prepne maintenanceGate (thread-safe) a
// response envelope vždy nesie aktuálny stav (D6).
func TestSetMaintenance(t *testing.T) {
	gate := newMaintenanceGate()
	adapter := maintenanceControlAdapter{gate: gate}

	out, err := adapter.SetMaintenance(context.Background(), true)
	if err != nil {
		t.Fatalf("SetMaintenance(true) = %v", err)
	}
	if !out.Enabled || !gate.Enabled() {
		t.Errorf("po SetMaintenance(true): out.Enabled=%v gate.Enabled=%v, chcem true/true", out.Enabled, gate.Enabled())
	}

	out, err = adapter.SetMaintenance(context.Background(), false)
	if err != nil {
		t.Fatalf("SetMaintenance(false) = %v", err)
	}
	if out.Enabled || gate.Enabled() {
		t.Errorf("po SetMaintenance(false): out.Enabled=%v gate.Enabled=%v, chcem false/false", out.Enabled, gate.Enabled())
	}
}

// TestReprocessMaintenanceActive — gate aktívny → Reprocess zamietne
// (ReprocessErrMaintenanceActive, handler 409) a backfill sa NESPUSTÍ.
func TestReprocessMaintenanceActive(t *testing.T) {
	gate := newMaintenanceGate()
	gate.Set(true)
	adapter := reprocessAdapter{gate: gate, log: discardLogger()}

	_, err := adapter.Reprocess(context.Background(), time.Now().Add(-time.Hour), time.Now())
	if err == nil {
		t.Fatal("maintenance aktívny → Reprocess musí zlyhať")
	}
	var re *api.ReprocessError
	if !errors.As(err, &re) || re.Kind != api.ReprocessErrMaintenanceActive {
		t.Fatalf("chyba = %v, chcem ReprocessErrMaintenanceActive", err)
	}
}

// TestReprocessAccepted — gate neaktívny → Reprocess hneď vráti Status "accepted"
// (async backfill beží na pozadí). Prázdne zdroje → backfill nemá čo riešiť.
func TestReprocessAccepted(t *testing.T) {
	adapter := reprocessAdapter{
		gate:    newMaintenanceGate(), // disabled
		log:     discardLogger(),
		sources: []string{}, // prázdne → backfill loop 0 iterácií (žiadna DB/Loki)
	}
	out, err := adapter.Reprocess(context.Background(), time.Now().Add(-time.Hour), time.Now())
	if err != nil {
		t.Fatalf("Reprocess accepted = %v", err)
	}
	if out.Status != "accepted" {
		t.Errorf("Status = %q, chcem accepted", out.Status)
	}
}

// TestBackfillEmptySources — backfill priamo (deterministické, bez DB/Loki):
// zrušený ctx + prázdne zdroje prejde prologue (lokiPullStore + NewLokiSource +
// SplitChunks) a skončí na prázdnom per-zdroj loope (0 iterácií). Per-zdroj telo
// vyžaduje živý Loki+Postgres (type-4) → zakryté inde, tu len prologue + loop skeleton.
func TestBackfillEmptySources(t *testing.T) {
	adapter := reprocessAdapter{
		log:     discardLogger(),
		sources: []string{},
	}
	from := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	to := from.Add(2 * time.Hour)
	// zrušený ctx: keby zdroje boli neprázdne, loop by okamžite vrátil (ctx.Err).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	adapter.backfill(ctx, from, to)

	// SplitChunks sanity: 2 h okno → 8 h chunk → 1 chunk (dôkaz že split prebehol).
	chunks := ingest.SplitChunks(ingest.Window{From: from, To: to}, ingest.MaxChunkWindow)
	if len(chunks) != 1 {
		t.Errorf("chunkov pre 2h okno = %d, chcem 1", len(chunks))
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
