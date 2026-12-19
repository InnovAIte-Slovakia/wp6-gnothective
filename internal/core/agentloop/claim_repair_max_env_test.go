package agentloop

// claim_repair_max_env_test.go — unit testy env prepisu GNOT_CLAIM_REPAIR_MAX
// (wave note: per-claim repair cap; UNSET = maxCitationRepairsPerClaim
// = 1 = pôvodné správanie; valid >0 env cap zvýši; garbage/0/negatívny →
// default + WARN, nikdy nepadá štart). Seam claimRepairMaxEnvLookup
// (os.LookupEnv v produkcii). Symetria s llm_max_tokens_env_test.go.
//

import (
	"testing"
)

func TestClaimRepairMaxEnvOverride(t *testing.T) {
	cases := []struct {
		name     string
		env      string
		set      bool
		want     int
		wantWarn bool
	}{
		{"unset → default 1", "", false, maxCitationRepairsPerClaim, false},
		{"3 (navrhovaný repair cap z #328 wave note)", "3", true, 3, false},
		{"10", "10", true, 10, false},
		{"garbage → default (fail-safe)", "3pokusy", true, maxCitationRepairsPerClaim, true},
		{"prázdny → default + WARN", "", true, maxCitationRepairsPerClaim, true},
		{"nula → default + WARN", "0", true, maxCitationRepairsPerClaim, true},
		{"negatívny → default + WARN", "-2", true, maxCitationRepairsPerClaim, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := claimRepairMaxEnvLookup
			defer func() { claimRepairMaxEnvLookup = orig }()
			if tc.set {
				claimRepairMaxEnvLookup = func(k string) (string, bool) {
					if k == EnvClaimRepairMax {
						return tc.env, true
					}
					return "", false
				}
			} else {
				claimRepairMaxEnvLookup = func(string) (string, bool) { return "", false }
			}
			logger := &captureLogger{}
			l := NewAgentLoop(Config{Logger: logger}) // applyDefaults prebehne env lookupom
			if l.maxClaimRepairs != tc.want {
				t.Fatalf("maxClaimRepairs = %d, chcem %d", l.maxClaimRepairs, tc.want)
			}
			if gotWarn := logger.findWarn("claim_repair_max_invalid") != nil; gotWarn != tc.wantWarn {
				t.Fatalf("WARN claim_repair_max_invalid = %v, chcem %v", gotWarn, tc.wantWarn)
			}
		})
	}
}

// TestClaimRepairMaxEnvConstPin — env meno a default cap sú verejný kontrakt
// (unset = 1 = pôvodné správanie; zmena konštanty bez testu by rozbila
// byte-compat).
func TestClaimRepairMaxEnvConstPin(t *testing.T) {
	if EnvClaimRepairMax != "GNOT_CLAIM_REPAIR_MAX" {
		t.Fatalf("EnvClaimRepairMax = %q, chcem GNOT_CLAIM_REPAIR_MAX", EnvClaimRepairMax)
	}
	if maxCitationRepairsPerClaim != 1 {
		t.Fatalf("maxCitationRepairsPerClaim = %d, chcem 1 (default = pôvodné správanie)", maxCitationRepairsPerClaim)
	}
}

// TestClaimRepairCapThreadedToApplyAndDrop —: env cap sa premieta do
// apply AJ drop predikátu (jedna hodnota, žiadny druhý výklad capu):
// counts={0:1} pri max=2 ešte aplikuje, pri max=1 už nie.
func TestClaimRepairCapThreadedToApplyAndDrop(t *testing.T) {
	claim := Claim{Text: "claim", EvidenceIDs: []string{"ev-1"}, QuotedEvidence: []string{"quote"}}
	response := []Claim{{Text: "claim", EvidenceIDs: []string{"ev-2"}, QuotedEvidence: []string{"pažba"}}}
	hint := GateRepairHint{ClaimIndex: 0}
	draft := FinalReport{Claims: []Claim{claim}}

	counts := map[int]int{0: 1}
	if change := applyOneCitationRepair(&FinalReport{Claims: []Claim{claim}}, response, hint, counts, 2); change == "" {
		t.Fatal("applyOneCitationRepair pri cap=2 a counts=1 neaplikoval")
	}
	if change := applyOneCitationRepair(&FinalReport{Claims: []Claim{claim}}, response, hint, counts, 1); change != "" {
		t.Fatal("applyOneCitationRepair pri cap=1 a counts=1 aplikoval (cap porušený)")
	}
	if !claimDroppable(counts, 0, 2) {
		t.Fatal("claimDroppable(cap=2) = false, čakám true")
	}
	if claimDroppable(counts, 0, 1) {
		t.Fatal("claimDroppable(cap=1) = true, čakám false")
	}
	// drop vetva s cap=2 pri counts=1 aplikuje drop; cap=1 nie.
	dropped := draft
	changes := applyClaimDrops(&dropped, []Claim{{Drop: true, DropReason: "x"}}, []GateRepairHint{hint}, []int{0}, counts, 2)
	if len(changes) != 1 || len(dropped.Claims) != 0 {
		t.Fatalf("drop pri cap=2: changes=%v claims=%d, čakám 1/0", changes, len(dropped.Claims))
	}
	dropped = draft
	if changes := applyClaimDrops(&dropped, []Claim{{Drop: true}}, []GateRepairHint{hint}, []int{0}, counts, 1); len(changes) != 0 || len(dropped.Claims) != 1 {
		t.Fatalf("drop pri cap=1: changes=%v claims=%d, čakám 0/1", changes, len(dropped.Claims))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
