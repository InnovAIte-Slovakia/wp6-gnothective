// S-D (AK-1) — RepairEligible eligibility pásma pre near-miss
// re-quote repair pass: IBA excerpt_mismatch s ratiom [RepairNearMissFloor,
// threshold). Halucinačné pásmo (< RepairHallucinationFloor, pattern
// 09ec8ee2#3) a všetky ostatné FAIL dôvody (existence/no_usable/entity)
// NIE sú repairovateľné („cap na podozrenie"); anti-halucinačné piny
// (citation_absence_override_test.go L252, golden GS-112/GS-147) musia ostať
// FAIL bez repairu. Pure funkcia — deterministické, žiadne I/O.
package citation

import "testing"

// TestRepairEligibleNearMissBand — AK-1 jadro: eligibility je výhradne
// excerpt_mismatch × ratio band. Hranice sú interval [0.8, threshold):
// spodná hrana zahrnutá, horná (threshold) nie (claim na prahu už PASSne).
func TestRepairEligibleNearMissBand(t *testing.T) {
	const threshold = DefaultThreshold // 0.95
	cases := []struct {
		name string
		v    Verdict
		want bool
	}{
		{"near-miss stred bandu", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.87}, true},
		{"near-miss spodná hrana 0.8", Verdict{Reason: ReasonExcerptMismatch, Ratio: RepairNearMissFloor}, true},
		{"pod bandom 0.79 (parafráza príliš ďaleko)", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.79}, false},
		{"stredné pásmo 0.5", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.5}, false},
		{"halucinačné pásmo 0.29 (09ec8ee2#3)", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.29}, false},
		{"podozrivé stredné pásmo 0.3 — nad podlahou, pod bandom", Verdict{Reason: ReasonExcerptMismatch, Ratio: RepairHallucinationFloor}, false},
		{"prázdne quoted (ratio 0)", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0}, false},
		{"na prahu 0.95 — gate by PASSol", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.95}, false},
		{"nad prahom", Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.99}, false},
		{"PASS verdikt nikdy repairovateľný", Verdict{Pass: true, Reason: ReasonExcerptMismatch, Ratio: 0.9}, false},
		{"entity_mismatch nie je mapping error", Verdict{Reason: ReasonEntityMismatch, Ratio: 0.9}, false},
		{"evidence_not_found nie je repair", Verdict{Reason: ReasonEvidenceNotFound, Ratio: 0.9}, false},
		{"no_usable_evidence nie je repair", Verdict{Reason: ReasonNoUsableEvidence, Ratio: 0.9}, false},
	}
	for _, tc := range cases {
		if got := RepairEligible(tc.v, threshold); got != tc.want {
			t.Errorf("%s: RepairEligible=%v, čakám %v (reason=%q ratio=%.2f)",
				tc.name, got, tc.want, tc.v.Reason, tc.v.Ratio)
		}
	}
}

// TestRepairEligibleNumberMismatch — review finding S2a: number_mismatch je
// repairovateľný s anti-halucinačnou podlahou (AK-4: ratio < 0.3 nikdy, žiadny
// reason) a sanity Number. Near-miss pásmo sa NEaplikuje — krok 4 gate beží po
// quoted kroku, takže number_mismatch má vždy Ratio >= threshold (default 0.95);
// test to pinuje (0.95/0.97 eligible), inak by band bol mŕtvy kód.
func TestRepairEligibleNumberMismatch(t *testing.T) {
	const threshold = DefaultThreshold // 0.95
	cases := []struct {
		name string
		v    Verdict
		want bool
	}{
		{"nad prahom + Number (typický number_mismatch)", Verdict{Reason: ReasonNumberMismatch, Ratio: 0.97, Number: "4"}, true},
		{"presne na prahu (quoted krok prešiel)", Verdict{Reason: ReasonNumberMismatch, Ratio: threshold, Number: "4"}, true},
		{"presne na podlahe 0.3 — podlaha je dolná hranica", Verdict{Reason: ReasonNumberMismatch, Ratio: RepairHallucinationFloor, Number: "4"}, true},
		{"AK-4: pod podlahou 0.29 — nikdy repair", Verdict{Reason: ReasonNumberMismatch, Ratio: 0.29, Number: "4"}, false},
		{"AK-4: prázdna báza (ratio 0) — nikdy repair", Verdict{Reason: ReasonNumberMismatch, Ratio: 0, Number: "4"}, false},
		{"bez chýbajúceho čísla (sanity) — žiadny hint základ", Verdict{Reason: ReasonNumberMismatch, Ratio: 0.97, Number: ""}, false},
		{"PASS verdikt nikdy repairovateľný", Verdict{Pass: true, Reason: ReasonNumberMismatch, Ratio: 0.97, Number: "4"}, false},
	}
	for _, tc := range cases {
		if got := RepairEligible(tc.v, threshold); got != tc.want {
			t.Errorf("%s: RepairEligible=%v, čakám %v (reason=%q ratio=%.2f number=%q)",
				tc.name, got, tc.want, tc.v.Reason, tc.v.Ratio, tc.v.Number)
		}
	}
}

// TestRepairEligibleCustomThreshold — horná hranica sleduje konfigurovaný
// prah gate (GNOT_CITATION_THRESHOLD): [0.8, 0.85) pri prahu 0.85.
func TestRepairEligibleCustomThreshold(t *testing.T) {
	v := Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.84}
	if !RepairEligible(v, 0.85) {
		t.Fatal("ratio 0.84 @ threshold 0.85 má byť eligible (0.8 <= 0.84 < 0.85)")
	}
	atEdge := Verdict{Reason: ReasonExcerptMismatch, Ratio: 0.85}
	if RepairEligible(atEdge, 0.85) {
		t.Fatal("ratio 0.85 @ threshold 0.85 nesmie byť eligible (claim na prahu PASSne)")
	}
}

// TestEntityMismatchRepairEligible — S-6(a) (requirement): entity_mismatch
// hint eligibility = absence cue + práve jedna chýbajúca kotva (target) +
// neprázdny scope pokrytý jednou bázou. Rovnaká deterministická podmienka ako
// absenceOverride, ale bez požiadavky na kompletnú bázu (orezaná báza je
// práve dôvod repairu: agent má re-quote/re-map).
func TestEntityMismatchRepairEligible(t *testing.T) {
	// claim: target ip (chýba) + scope svc litellm (báza ho má)
	const claim = "No pod holds 203.0.113.64 in service litellm"
	base := []Material{{Raw: []byte("litellm is running with healthy replicas")}}
	cases := []struct {
		name   string
		claim  string
		bases  []Material
		expect bool
	}{
		{
			name: "eligible: cue + one missing + scope covered", claim: claim, bases: base, expect: true,
		},
		{
			name: "no cue", claim: "Pod holds 203.0.113.64 in service litellm",
			bases: base, expect: false,
		},
		{
			name: "two missing anchors", claim: "No pod holds 203.0.113.64 for service litellm on host api.example.com",
			bases: base, expect: false,
		},
		{
			name: "vacuous scope (only target)", claim: "No pod holds 203.0.113.64",
			bases: base, expect: false,
		},
		{
			name: "scope not covered by any base", claim: claim,
			bases: []Material{{Raw: []byte("unrelated noisy component is degraded")}}, expect: false,
		},
		{
			name:  "two scope anchors covered by one base",
			claim: "No pod holds 203.0.113.64 in service litellm on host api.example.com",
			bases: []Material{{Raw: []byte("litellm is running on api.example.com")}}, expect: true,
		},
		{
			name:  "scope split across two bases (no single base covers scope)",
			claim: "No pod holds 203.0.113.64 in service litellm on host api.example.com",
			bases: []Material{{Raw: []byte("litellm is running")}, {Raw: []byte("healthy replicas on api.example.com")}}, expect: false,
		},
		{
			name: "empty bases", claim: claim, bases: nil, expect: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EntityMismatchRepairEligible(tc.claim, tc.bases); got != tc.expect {
				t.Fatalf("EntityMismatchRepairEligible=%v, čakám %v", got, tc.expect)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
