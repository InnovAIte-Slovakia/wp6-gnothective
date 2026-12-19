package citation

// Unit testy deterministického quote-support checku (review finding
// sub-item A requirement). Tabuľka pokrýva Frozen Spec prípady T1-T8; každý
// prípad overuje REPORT-ONLY kontrakt: flag vzniká/nevzniká, nič iné sa
// nemení (check nemá vedľajšie účinky — pure funkcia).

import (
	"strconv"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

func TestQuoteSupportCheckKindString(t *testing.T) {
	// Menovka je súčasť kontraktu (telemetria + LLM verifier kind) — zmena
	// konštanty bez zmeny testu by rozbila párovanie kindov.
	if QuoteSupportKindDoesNotSupport != "quote_does_not_support" {
		t.Fatalf("Kind = %q, want %q", QuoteSupportKindDoesNotSupport, "quote_does_not_support")
	}
	if minQuoteSupportTokenOverlap != 2 {
		t.Fatalf("minQuoteSupportTokenOverlap = %d, want 2 (I4 kalibrácia mení konštantu vedome)", minQuoteSupportTokenOverlap)
	}
}

func TestQuoteSupportCheck(t *testing.T) {
	const unrelatedQuote = `cannot get resource "pods/log" in namespace "prod"`

	cases := []struct {
		name        string
		claim       agentloop.Claim
		wantSuspect bool
		// wantOverlap — očakávaný tokenOverlap v Reason (iba pri suspect).
		wantOverlap int
	}{
		{
			// T1 (AK-1 pattern): claim bez kotiev a čísel, citát doslovne
			// požičaný z NESÚVISIACECHO dôkazu → podozrenie.
			name: "T1_AK1_unrelated_quote_no_anchors_no_numbers",
			claim: agentloop.Claim{
				Text:           "DNS resolution of the anchor fails with no such host",
				EvidenceIDs:    []string{"ev-unrelated"},
				QuotedEvidence: []string{unrelatedQuote},
			},
			wantSuspect: true,
			wantOverlap: 0,
		},
		{
			// T2: zdieľaná kotva (host) → citát claim podopiera.
			name: "T2_shared_anchor_host",
			claim: agentloop.Claim{
				Text:           "connection to api.example.com fails",
				EvidenceIDs:    []string{"ev-host"},
				QuotedEvidence: []string{"dial api.example.com:443: connection refused"},
			},
			wantSuspect: false,
		},
		{
			// T3: zdieľané číslo (rovnaká hodnota 154) → podporené.
			name: "T3_shared_number",
			claim: agentloop.Claim{
				Text:           "pod restart count reached 154",
				EvidenceIDs:    []string{"ev-count"},
				QuotedEvidence: []string{"RESTARTS | 154"},
			},
			wantSuspect: false,
		},
		{
			// T4a: bez kotiev/čísel, ale ≥2 zdieľané obsahové tokeny → podporené.
			name: "T4a_content_overlap_two_tokens",
			claim: agentloop.Claim{
				Text:           "cache eviction pressure rising steadily",
				EvidenceIDs:    []string{"ev-cache"},
				QuotedEvidence: []string{"cache eviction thresholds unchanged"},
			},
			wantSuspect: false,
		},
		{
			// T4b: presne 1 zdieľaný obsahový token (< N=2) → podozrenie.
			name: "T4b_content_overlap_one_token",
			claim: agentloop.Claim{
				Text:           "cache eviction pressure rising steadily",
				EvidenceIDs:    []string{"ev-cache"},
				QuotedEvidence: []string{"cache warming completed"},
			},
			wantSuspect: true,
			wantOverlap: 1,
		},
		{
			// T5: placeholdery ([num]) sa NEPOČÍTAJÚ ako obsahová zhoda —
			// rôzne čísla (154/93 vs 77/42) normalizujú na [num] na oboch
			// stranách, takže bez vylúčenia placeholderov by overlap vyšiel 2
			// ("after" + [num]) a claim by falošne prešiel; so vylúčením
			// zostáva overlap 1 → podozrenie.
			name: "T5_placeholder_tokens_not_content_overlap",
			claim: agentloop.Claim{
				Text:           "shard 154 failed after 93 retries",
				EvidenceIDs:    []string{"ev-numbers"},
				QuotedEvidence: []string{"queue 77 drained after 42 ticks"},
			},
			wantSuspect: true,
			wantOverlap: 1,
		},
		{
			// T6: žiadna quoted evidencia → skip, žiadny flag (chýbajúci
			// citát rieši gate krok 2 excerpt_mismatch, nie tento check).
			name: "T6_empty_quoted_evidence_skips",
			claim: agentloop.Claim{
				Text:        "api.example.com unreachable",
				EvidenceIDs: []string{"ev-1"},
			},
			wantSuspect: false,
		},
		{
			// T6b: whitespace-only citát = žiadny použiteľný citát → skip.
			name: "T6b_blank_quoted_evidence_skips",
			claim: agentloop.Claim{
				Text:           "api.example.com unreachable",
				EvidenceIDs:    []string{"ev-1"},
				QuotedEvidence: []string{"   ", "\n\t "},
			},
			wantSuspect: false,
		},
		{
			// T7: viac citovaných dôkazov na claim — podpora z KTORÉHOKOĽVEK
			// stačí (zjednotenie quoted textov); citát B zdieľa host.
			name: "T7_multi_evidence_union",
			claim: agentloop.Claim{
				Text:           "connection to api.example.com fails",
				EvidenceIDs:    []string{"ev-a", "ev-b"},
				QuotedEvidence: []string{unrelatedQuote, "dial api.example.com:443: connection refused"},
			},
			wantSuspect: false,
		},
		{
			// T8 (probe, behavior documentation): absence claim + nesúvisiaci
			// citát. Absence claimy SÚ na úrovni checku rozpoznateľné
			// (absenceCueRe, citation.go:716 — "no" je cue), ale tento check
			// podľa Frozen Spec žiadny skip pre absence nemá: výsledok je
			// podozrenie. I4 (korpusová flag-rate, D13-style) rozhodne, či
			// absence skip pravidlo treba; dovtedy je to REPORT-ONLY flag bez
			// dopadu na verdikt, takže FP trieda je merateľná, nie blokujúca.
			name: "T8_absence_claim_probe_flagged_pending_I4",
			claim: agentloop.Claim{
				Text:           "no evidence of host api.example.com in logs",
				EvidenceIDs:    []string{"ev-absence"},
				QuotedEvidence: []string{"cache eviction thresholds unchanged"},
			},
			wantSuspect: true,
			wantOverlap: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags := QuoteSupportCheck([]agentloop.Claim{tc.claim})
			if !tc.wantSuspect {
				if len(flags) != 0 {
					t.Fatalf("flags = %+v, want none", flags)
				}
				return
			}
			if len(flags) != 1 {
				t.Fatalf("flags = %+v, want exactly 1", flags)
			}
			f := flags[0]
			if f.ClaimIndex != 0 {
				t.Errorf("ClaimIndex = %d, want 0", f.ClaimIndex)
			}
			if f.Kind != QuoteSupportKindDoesNotSupport {
				t.Errorf("Kind = %q, want %q", f.Kind, QuoteSupportKindDoesNotSupport)
			}
			if f.EvidenceID != tc.claim.EvidenceIDs[0] {
				t.Errorf("EvidenceID = %q, want %q", f.EvidenceID, tc.claim.EvidenceIDs[0])
			}
			if strings.TrimSpace(f.Quote) == "" {
				t.Error("Quote = empty, want first non-empty quoted snippet")
			}
			wantReason := "sharedAnchors=0 sharedNumbers=0 tokenOverlap="
			if !strings.Contains(f.Reason, wantReason) {
				t.Errorf("Reason = %q, want prefix %q", f.Reason, wantReason)
			}
			if wantTail := strings.TrimSpace(strings.TrimPrefix(f.Reason, wantReason)); wantTail != strconv.Itoa(tc.wantOverlap) {
				t.Errorf("Reason overlap = %q, want %d", wantTail, tc.wantOverlap)
			}
		})
	}
}

// TestQuoteSupportCheckAbsenceClaimDistinguishable — I1 investigácia (Frozen
// Spec bod 6): absence claimy sú na úrovni checku ROZPOZNATEĽNÉ deterministicky
// cez absenceCueRe (citation.go:716). Cue je NUTNÁ, nie postačujúca podmienka
// (absenceOverride navyše žiada práve 1 target kotvu + neprázdny scope +
// kompletnú bázu), ale pre I4 meranie FP triedy stačí lexikálna
// rozpoznateľnosť. Skip pravidlo sa V I1 NEIMPLEMENTUJE (rozhodnutie až po I4).
func TestQuoteSupportCheckAbsenceClaimDistinguishable(t *testing.T) {
	cases := []struct {
		claim string
		want  bool
	}{
		{"no evidence of host api.example.com in logs", true},
		{"litellm logs contain zero entries for pod=\"api-7d9f\"", true},
		// Holá číslica 0 zámerne NIE je cue (citation.go:697-698 — IP adresy
		// ako 10.0.0.9 by inak falošne prepli absence override).
		{"litellm logs contain 0 entries for pod=\"api-7d9f\"", false},
		{"connection to api.example.com fails", false},
		{"cache eviction thresholds unchanged", false},
	}
	for _, tc := range cases {
		if got := absenceCueRe.MatchString(tc.claim); got != tc.want {
			t.Errorf("absenceCueRe.MatchString(%q) = %v, want %v", tc.claim, got, tc.want)
		}
	}
}

// TestQuoteSupportCheckMultipleClaims — indexovanie a poradie: flagy nesú
// index do report.Claims; podporené claimy flag nevytvoria.
func TestQuoteSupportCheckMultipleClaims(t *testing.T) {
	claims := []agentloop.Claim{
		{Text: "connection to api.example.com fails", QuotedEvidence: []string{"dial api.example.com:443: connection refused"}},
		{Text: "DNS resolution of the anchor fails with no such host", EvidenceIDs: []string{"ev-2"}, QuotedEvidence: []string{`cannot get resource "pods/log" in namespace "prod"`}},
		{Text: "cache eviction pressure rising steadily", QuotedEvidence: []string{"cache eviction thresholds unchanged"}},
	}
	flags := QuoteSupportCheck(claims)
	if len(flags) != 1 {
		t.Fatalf("flags = %+v, want exactly 1", flags)
	}
	if flags[0].ClaimIndex != 1 {
		t.Errorf("ClaimIndex = %d, want 1", flags[0].ClaimIndex)
	}
	if flags[0].EvidenceID != "ev-2" {
		t.Errorf("EvidenceID = %q, want %q", flags[0].EvidenceID, "ev-2")
	}
}

// TestQuoteSupportCheckIssue328Fixtures — (RCA 2026-11-26): verbatim
// fixtúry oboch živých prípadov (claim texty = report.json claims[], citáty =
// quote_support_flags[].quote). Všetky tri flagované claimy musia byť
// PODPORENÉ — semanticky podopierajú citát, literálny overlap padal na
// abstrakcii konkrétnych hodnôt (R-a/R-b/R-c). Tolerant-pass sa NIKDY
// nezapisuje ako failure flag; nesie vlastný audit marker.
func TestQuoteSupportCheckIssue328Fixtures(t *testing.T) {
	cases := []struct {
		name          string
		claim         agentloop.Claim
		wantTolerance string // "" = podporené už literálnou/R-a zhodou
		wantReason    string
	}{
		{
			// 57a0d43b claim[2] (rival counter-claim): IP zoznam vs abstraktný
			// "multiple A/AAAA addresses" → R-c summary tolerancia.
			name: "case1_ip_list_summary_RC",
			claim: agentloop.Claim{
				Text:        "External DNS works: cloud.google.com resolves to multiple A/AAAA addresses.",
				EvidenceIDs: []string{"01a21739-b8a8-7feb-9f79-e95da34cddb8"},
				QuotedEvidence: []string{
					"142.250.130.101, 142.250.130.100, 142.250.130.102",
				},
			},
			wantTolerance: QuoteSupportKindSummaryTolerated,
			wantReason:    "specifics=0",
		},
		{
			// d97e12cb claim[1] (holder claim): polyId enumerácia — R-a loose
			// tokenizácia dá zhodu polyId fragmentov (pôvodne tokenOverlap=1).
			name: "case2_polyid_overlap_RA",
			claim: agentloop.Claim{
				Text:        "The recurring polycontext ids are PC-20251207-260000049-049 and PC-20251213-260000021-021.",
				EvidenceIDs: []string{"01a2134b-a06d-7af4-8859-73586a18ec63"},
				QuotedEvidence: []string{
					"polyId: PC-20251207-260000049-049",
					"polyId: PC-20251213-260000021-021",
				},
			},
		},
		{
			// d97e12cb claim[3] (rival counter-claim): health počítadlá vs
			// "listed among healthy_endpoints" → R-c summary tolerancia
			// (R-a zdvihne overlap na 1 — healthy — čo je pod prahom N=2).
			name: "case2_health_summary_RC",
			claim: agentloop.Claim{
				Text:        "The model hosted_vllm/mistral-small-3.2-24b-Instruct-AWQ-W4A16 is listed among LiteLLM healthy_endpoints, so it is not a model-availability failure.",
				EvidenceIDs: []string{"01a2134b-f578-7a44-8dd1-6993030b7fbd"},
				QuotedEvidence: []string{
					"healthy=71 unhealthy=14",
				},
			},
			wantTolerance: QuoteSupportKindSummaryTolerated,
			wantReason:    "specifics=0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags, tolerances := QuoteSupportCheckDetailed([]agentloop.Claim{tc.claim})
			if len(flags) != 0 {
				t.Fatalf("flags = %+v, want none (issue #328: semanticky podporený citát)", flags)
			}
			if tc.wantTolerance == "" {
				if len(tolerances) != 0 {
					t.Fatalf("tolerances = %+v, want none (literálna/R-a zhoda)", tolerances)
				}
				return
			}
			if len(tolerances) != 1 {
				t.Fatalf("tolerances = %+v, want exactly 1", tolerances)
			}
			tol := tolerances[0]
			if tol.Kind != tc.wantTolerance {
				t.Fatalf("kind = %q, want %q", tol.Kind, tc.wantTolerance)
			}
			if !strings.Contains(tol.Reason, tc.wantReason) {
				t.Fatalf("reason = %q, want contains %q", tol.Reason, tc.wantReason)
			}
			if tol.ClaimIndex != 0 || tol.EvidenceID != tc.claim.EvidenceIDs[0] {
				t.Fatalf("identity = (%d,%q), want (0,%q)", tol.ClaimIndex, tol.EvidenceID, tc.claim.EvidenceIDs[0])
			}
			if tol.Quote != tc.claim.QuotedEvidence[0] {
				t.Fatalf("quote = %q, want %q", tol.Quote, tc.claim.QuotedEvidence[0])
			}
		})
	}
}

// TestQuoteSupportSpecificsSubsetRule — R-b: VŠETKY konkrétne
// hodnoty claimu (identifikátory s ≥4-ciferným runom, numerické tokeny)
// prítomné v citáte → tolerant-pass specifics-subset; chýbajúca hodnota →
// R-d (žiadna tolerancia). Reálna polyId fixtúra je po R-a už podporená
// fast-path overlapom, preto rule test volá rozhodovaciu funkciu priamo
// (defense-in-depth pravidlo zostáva merateľné).
func TestQuoteSupportSpecificsSubsetRule(t *testing.T) {
	claim := agentloop.Claim{
		Text:        "The recurring polycontext ids are PC-20251207-260000049-049 and PC-20251213-260000021-021.",
		EvidenceIDs: []string{"ev-1"},
		QuotedEvidence: []string{
			"polyId: PC-20251207-260000049-049",
			"polyId: PC-20251213-260000021-021",
		},
	}
	specifics := quoteSupportClaimSpecifics(claim.Text)
	if len(specifics) != 2 {
		t.Fatalf("specifics = %+v, want 2 polyId identifikátory", specifics)
	}
	quote := quoteSupportQuoteUnion(claim.QuotedEvidence)
	if got := quoteSupportSpecificsPresent(specifics, quote); got != 2 {
		t.Fatalf("present = %d, want 2 (oba polyId sú v citáte)", got)
	}
	tol, ok := quoteSupportToleranceFor(0, claim, quote)
	if !ok || tol.Kind != QuoteSupportKindSpecificsSubset {
		t.Fatalf("tolerance = %+v ok=%v, want %s", tol, ok, QuoteSupportKindSpecificsSubset)
	}
	if !strings.Contains(tol.Reason, "specifics=2/2") {
		t.Fatalf("reason = %q, want specifics=2/2", tol.Reason)
	}
	// R-d: jeden polyId s inou hodnotou → hodnota chýba → žiadna tolerancia.
	hallucinated := quoteSupportQuoteUnion([]string{"polyId: PC-20251207-999999999-999"})
	if _, ok := quoteSupportToleranceFor(0, claim, hallucinated); ok {
		t.Fatal("tolerancia pri chýbajúcej konkrétnej hodnote = R-d porušenie")
	}
}

// TestQuoteSupportCheckHallucinationGuardR-D — R-d: konkrétna
// hodnota claimu, ktorá v citáte CHÝBA, nesmie byť tolerovaná (R-b/R-c sa
// neuplatnia) — flag quote_does_not_support zostáva.
func TestQuoteSupportCheckHallucinationGuardR_D(t *testing.T) {
	cases := []struct {
		name  string
		claim agentloop.Claim
	}{
		{
			name: "absent_polyId_value",
			claim: agentloop.Claim{
				Text:           "The recurring polycontext id is PC-20251207-999999999-999.",
				EvidenceIDs:    []string{"ev-1"},
				QuotedEvidence: []string{"polyId: PC-20251207-260000049-049"},
			},
		},
		{
			name: "absent_numeric_value",
			claim: agentloop.Claim{
				Text:           "The guardrails run finished with findings=42.",
				EvidenceIDs:    []string{"ev-1"},
				QuotedEvidence: []string{"healthy=71 unhealthy=14"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags, tolerances := QuoteSupportCheckDetailed([]agentloop.Claim{tc.claim})
			if len(flags) != 1 {
				t.Fatalf("flags = %+v, want exactly 1 (R-d guard)", flags)
			}
			if tolerances != nil {
				t.Fatalf("tolerances = %+v, want nil pri flagu", tolerances)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
