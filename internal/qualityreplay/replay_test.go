package qualityreplay

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

// TestReplayMiniCorpus — replay na syntetickom mini korpuse: 4 claimy, 3 PASS,
// 1 FAIL (zámerne zlý citát), žiadna gate chyba. Verdikty sú v poradí claimov.
func TestReplayMiniCorpus(t *testing.T) {
	c, err := LoadCorpus(filepath.Join("testdata", "mini"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	res, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if res.Threshold != ReplayThreshold {
		t.Fatalf("threshold = %v, chcem %v", res.Threshold, ReplayThreshold)
	}
	if res.GateErrorCount != 0 {
		t.Fatalf("gate chyby = %d", res.GateErrorCount)
	}
	if res.ClaimsTotal != 4 || res.ClaimsPass != 3 || res.ClaimsFailed != 1 {
		t.Fatalf("claims total/pass/fail = %d/%d/%d, chcem 4/3/1",
			res.ClaimsTotal, res.ClaimsPass, res.ClaimsFailed)
	}
	ir, ok := res.InvestigationReplay("mini-unresolved-multi")
	if !ok {
		t.Fatalf("chyba replay mini-unresolved-multi")
	}
	if len(ir.Verdicts) != 1 || ir.Verdicts[0].Pass {
		t.Fatalf("zlý citát musí FAIL: %+v", ir.Verdicts)
	}
	if ir.Verdicts[0].Reason == "" {
		t.Fatalf("FAIL verdikt musi niest dovod")
	}
}

// TestReplayDeterministicInProcess — dve volania replayu dávajú bajtovo
// identický JSON (bez tagu, aby determinizmus bežal v každom `go test`).
// Plný beh nad reálnym korpusom je v determinism_test.go (tag qualityreplay).
func TestReplayDeterministicInProcess(t *testing.T) {
	c, err := LoadCorpus(filepath.Join("testdata", "mini"))
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	first, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay #1: %v", err)
	}
	second, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay #2: %v", err)
	}
	a, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal #1: %v", err)
	}
	b, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal #2: %v", err)
	}
	if string(a) != string(b) {
		t.Fatalf("replay nie je deterministicky:\n#1=%s\n#2=%s", a, b)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
