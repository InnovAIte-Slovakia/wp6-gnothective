package citation

// citation_absence_override_test.go — requirement (S1): testy absence
// override entity kroku Gate (A2, absenceOverride) + citovateľnej prázdnej
// obálky ako použiteľnej bázy (A1 = S2 cesta bez override). Fixtúry sú
// offline (fakeStore), deterministické; vzory podľa gate_components_test.go.
//
// Zhrnutie semantiky (frozen spec S1):
//   - A2 override: claim s negáciou + PRÁVE JEDNA kotva chýbajúca všade
//     (target) + existuje kompletná (neprázdna, netruncovaná) báza pokrývajúca
//     ostatné (scope) kotvy → entitný FAIL sa prepne na PASS; scope musí byť
//     NEPRÁZDNE (D1, S4: vakuové scope override nezíska — GS-035 hole);
//   - A1: citovateľná prázdna obálka (IsCitableEmpty — "0 entries for …") je
//     použiteľná báza; entita zhodná s echo-nutou query prejde NORMÁLNE
//     (requirement zjednotka). S-3 (requirement, H3a) navyše robí
//     citable-empty bázu ELIGIBILNÚ pre A2 override (zrkadlí S-B/requirement
//     výnimku usableCited): target mimo bázy so scope kotvou pokrytou bázou
//     prejde override cestou (AK-4).

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// Fixtúry absence override (requirement): listing báza bez "sglang" v obsahu.
const (
	absListingRaw = "2026-10-16T08:00:01Z registry listing svc=litellm model=gpustack status=active\n" +
		"2026-10-16T08:00:02Z registry listing svc=litellm model=codeq status=active"
	absListingSnippet = "registry listing svc=litellm model=gpustack status=active"
	absOtherRaw       = "2026-10-16T08:00:03Z registry listing svc=grafana model=codeq status=active"

	// absEmptyRaw — citovateľná prázdna obálka presne v tvare S2b (loki 0
	// rows): text echo-nuté query (target sglang je V query → entita matchne).
	absEmptyRaw     = `{"text":"0 entries for {service_name=\"litellm\"} |= \"sglang\" from 1h","empty":true}`
	absEmptyQuery   = `{service_name="litellm"} |= "sglang"`
	absEmptySnippet = `0 entries for {service_name="litellm"} |= "sglang"`
)

// absGate — spusť Gate pre jeden claim proti store (pomocník pre testy nižšie).
func absGate(t *testing.T, store *fakeStore, cl agentloop.Claim) Verdict {
	t.Helper()
	verdicts, err := Gate(context.Background(), reportWithClaims(cl), store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("verdiktov = %d, want 1", len(verdicts))
	}
	return verdicts[0]
}

// assertEntityFailAfterQuoted — FAIL vetvy override testov: claim musí zlyhať
// ENTITNE (snippet krok prešiel — inak FAIL meria niečo iné) s neprázdnym
// EvidenceID (I-1 pin).
func assertEntityFailAfterQuoted(t *testing.T, v Verdict) {
	t.Helper()
	if v.Pass {
		t.Fatalf("očakávam FAIL, got PASS: %+v", v)
	}
	if v.Reason != ReasonEntityMismatch {
		t.Fatalf("reason = %q, want %q (snippet prešiel, FAIL má byť entitný)", v.Reason, ReasonEntityMismatch)
	}
	if v.Ratio < DefaultThreshold {
		t.Fatalf("snippet krok musí prejsť (ratio %.3f >= %.2f) — inak test nemeria entitnú vetvu", v.Ratio, DefaultThreshold)
	}
	if v.EvidenceID == "" {
		t.Fatal("EvidenceID nesmie byť prázdne (I-1 pin)")
	}
}

// TestGateAbsenceOverrideListingScope — requirement A2: netruncovaný neprázdny
// listing + claim s negáciou a jednou chýbajúcou kotvou (svc:sglang);
// end-to-end cez Gate.
// (a) claim s práve jednou kotvou (target; spec tvar „service registry does not
// contain model X") = vakuové scope → D1/S4 (S4 tightening, was S1 PASS):
// override sa NEUDELÍ → entitný FAIL (entity_mismatch) — dôkaz nekotví claim
// v žiadnej entite (GS-035 hallucination hole);
// (b) claim so scope kotvou (svc:litellm z bázy) + target — pokrytie scope
// bázou je load-bearing → absenceOverride prepne entitný FAIL na PASS.
func TestGateAbsenceOverrideListingScope(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(absListingRaw)}}

	cases := []struct {
		name  string
		claim string
		// wantPass — čo má vrátiť Gate pre claim (D1: vakuové scope FAIL).
		wantPass bool
		// directHelperWant — čo má vrátiť priamy volaním absenceOverride
		// s tou istou bázou (unit pin samotnej override logiky).
		directHelperWant bool
	}{
		{
			name:             "single target anchor (vacuous scope — D1: no override)",
			claim:            "The service registry listing does not contain sglang model entries.",
			wantPass:         false,
			directHelperWant: false,
		},
		{
			name:             "scope anchor covered by base",
			claim:            "The litellm service registry listing does not contain sglang model entries.",
			wantPass:         true,
			directHelperWant: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := agentloop.Claim{
				Text:           tc.claim,
				EvidenceIDs:    []string{"E1"},
				QuotedEvidence: []string{absListingSnippet},
			}
			if tc.wantPass {
				v := absGate(t, store, cl)
				if !v.Pass {
					t.Fatalf("očakávam PASS (absence override), got reason=%q ratio=%.3f", v.Reason, v.Ratio)
				}
				if v.Reason != "" {
					t.Fatalf("PASS verdikt nesie reason %q (absence PASS je normálny PASS)", v.Reason)
				}
				if v.Ratio < DefaultThreshold {
					t.Fatalf("ratio %.3f < prah %.2f (snippet z listingu)", v.Ratio, DefaultThreshold)
				}
			} else {
				assertEntityFailAfterQuoted(t, absGate(t, store, cl))
			}
			// Priamy unit pin override logiky (rovnaká báza ako cez Gate).
			bases := []cited{{id: "E1", raw: []byte(absListingRaw)}}
			if got := absenceOverride(tc.claim, bases); got != tc.directHelperWant {
				t.Fatalf("absenceOverride = %v, want %v", got, tc.directHelperWant)
			}
		})
	}
}

// TestGateAbsenceOverrideTruncatedFails — requirement A2 FAIL: tá istá báza s
// Truncated=true (orezaný head view) NIKDY neudelí override — chýbajúci riadok
// môže byť práve ten s hľadanou entitou → entity_mismatch ostáva.
func TestGateAbsenceOverrideTruncatedFails(t *testing.T) {
	store := &fakeStore{
		data:      map[string][]byte{"E1": []byte(absListingRaw)},
		truncated: map[string]bool{"E1": true},
	}
	cl := agentloop.Claim{
		Text:           "The service registry listing does not contain sglang model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absListingSnippet},
	}
	assertEntityFailAfterQuoted(t, absGate(t, store, cl))

	// Priamy unit pin: s truncated=true override nesmie prejsť.
	bases := []cited{{id: "E1", raw: []byte(absListingRaw), truncated: true}}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride nesmie prejsť na orezanej báze (Truncated=true)")
	}
}

// TestGateAbsenceOverrideNoCueFails — requirement A2 FAIL: claim bez negácie
// (lexikón cue) override nezíska — entitný FAIL ostáva (anti-hallucination).
func TestGateAbsenceOverrideNoCueFails(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(absListingRaw)}}
	cl := agentloop.Claim{
		Text:           "The service registry listing includes sglang model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absListingSnippet},
	}
	assertEntityFailAfterQuoted(t, absGate(t, store, cl))

	bases := []cited{{id: "E1", raw: []byte(absListingRaw)}}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride nesmie prejsť bez negácie v claim texte")
	}
}

// TestGateAbsenceOverrideMultiTargetFails — requirement A2 FAIL: DVE chýbajúce
// kotvy (sglang aj vllm) = multi-target absencia — override neudelí (môže
// chýbať čokoľvek; dôkaz nedokazuje absenciu oboch naraz).
func TestGateAbsenceOverrideMultiTargetFails(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(absListingRaw)}}
	cl := agentloop.Claim{
		Text:           "The service registry listing does not contain sglang or vllm model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absListingSnippet},
	}
	assertEntityFailAfterQuoted(t, absGate(t, store, cl))

	bases := []cited{{id: "E1", raw: []byte(absListingRaw)}}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride nesmie prejsť pri dvoch chýbajúcich kotvách")
	}
}

// TestGateAbsenceOverrideMultiTargetSourceIdentityPasses — S-A AK-5 (issue
// requirement): pozitívny náprotivok MultiTargetFails. Claim menuje DVA systémy
// ([loki, tekton]); báza = loki citovateľná prázdna obálka s TOOL identitou
// (loki_query) + listing dôkaz obsahujúci tekton. Post-S-A sú OBE kotvy
// prítomné (svc:loki z tool identity, svc:tekton z listingu) → miss=0 →
// claimAnchorsSubset prejde NORMÁLNOU cestou; absenceOverride sa vôbec
// neuplatní (missing=0 → false). Pre-S-A bola svc:loki chýbajúca (missing=1,
// scope=1) a PASS by šiel len cez override — priame piny nižšie (subset true,
// override false) preto nemôžu prejsť pred S-A.
func TestGateAbsenceOverrideMultiTargetSourceIdentityPasses(t *testing.T) {
	const (
		ak5LokiRaw       = `{"text":"0 entries for {container=\"checkout\"} from 1h","empty":true}`
		ak5LokiQuery     = `{container="checkout"}`
		ak5TektonRaw     = "2026-10-17T08:00:00Z tekton pipeline run pr-41 task=deploy status=succeeded"
		ak5TektonSnippet = "tekton pipeline run pr-41 task=deploy status=succeeded"
	)
	store := &fakeStore{
		data:    map[string][]byte{"E1": []byte(ak5LokiRaw), "E2": []byte(ak5TektonRaw)},
		sources: map[string]string{"E1": ak5LokiQuery},
		tools:   map[string]string{"E1": "loki_query"},
	}
	cl := agentloop.Claim{
		Text:           "No Loki logs and no Tekton pipeline runs were recorded.",
		EvidenceIDs:    []string{"E1", "E2"},
		QuotedEvidence: []string{ak5TektonSnippet},
	}
	v := absGate(t, store, cl)
	if !v.Pass {
		t.Fatalf("očakávam PASS (miss=0, obe identity v báze), got reason=%q ratio=%.3f", v.Reason, v.Ratio)
	}
	if v.Reason != "" {
		t.Fatalf("PASS verdikt nesie reason %q (S-A PASS je normálny PASS)", v.Reason)
	}
	if v.Ratio < DefaultThreshold {
		t.Fatalf("ratio %.3f < prah %.2f (snippet z tekton listingu)", v.Ratio, DefaultThreshold)
	}

	// Normálna cesta: subset prejde (svc:loki z tool identity + svc:tekton
	// z listingu); override nezasahuje (missing=0).
	citedRaw := []cited{
		{id: "E1", raw: []byte(ak5LokiRaw), query: ak5LokiQuery, tool: "loki_query"},
		{id: "E2", raw: []byte(ak5TektonRaw)},
	}
	if !claimAnchorsSubset(cl.Text, usableCited(citedRaw)) {
		t.Fatal("claimAnchorsSubset musí prejsť: svc:loki (tool identity) ∪ svc:tekton (listing)")
	}
	if absenceOverride(cl.Text, citedRaw) {
		t.Fatal("absenceOverride nesmie byť dôvodom PASS (miss=0 → normálna cesta S-A)")
	}
}

// TestGateAbsenceOverrideScopeNotCoveredFails — requirement A2 FAIL: scope kotvy
// (litellm, grafana) sú prítomné každá v INEJ báze, ale žiadna JEDNA báza
// nepokrýva obe → per-báza pokrytie zlyhá → entity_mismatch.
func TestGateAbsenceOverrideScopeNotCoveredFails(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"E1": []byte(absListingRaw), // svc:litellm
		"E2": []byte(absOtherRaw),   // svc:grafana
	}}
	cl := agentloop.Claim{
		Text:           "The litellm and grafana registry listings do not contain sglang model entries.",
		EvidenceIDs:    []string{"E1", "E2"},
		QuotedEvidence: []string{absListingSnippet},
	}
	assertEntityFailAfterQuoted(t, absGate(t, store, cl))

	bases := []cited{
		{id: "E1", raw: []byte(absListingRaw)},
		{id: "E2", raw: []byte(absOtherRaw)},
	}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride nesmie prejsť, keď scope kotvy nepokrýva ani jedna báza")
	}
}

// TestGateAbsenceOverrideCitableEmptyQueryNamedTargetPasses — requirement A1
// pass-marker: citovateľná prázdna obálka (S2b tvar) je použiteľná báza a
// target ECHO-NUTÝ V QUERY prejde NORMÁLNOU trojkrokovou cestou (existence →
// quoted → requirement zjednotka raw∪query) — BEZ override: target je v báze
// prítomný (missing=0), takže override sa ani neuplatní. Po S-3
// je báza pre override eligibility ROZHODNUTÁ inak (citable-empty JE
// eligible) — tento pin preto ostáva false z dôvodu missing=0, nie
// z neeligibility.
func TestGateAbsenceOverrideCitableEmptyQueryNamedTargetPasses(t *testing.T) {
	store := &fakeStore{
		data:    map[string][]byte{"E1": []byte(absEmptyRaw)},
		sources: map[string]string{"E1": absEmptyQuery},
	}
	cl := agentloop.Claim{
		Text:           "The litellm registry does not contain sglang model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absEmptySnippet},
	}
	v := absGate(t, store, cl)
	if !v.Pass {
		t.Fatalf("očakávam PASS (target sglang je v query echo), got reason=%q ratio=%.3f", v.Reason, v.Ratio)
	}
	if v.Reason != "" {
		t.Fatalf("PASS verdikt nesie reason %q", v.Reason)
	}
	if v.Ratio < DefaultThreshold {
		t.Fatalf("ratio %.3f < prah %.2f (snippet = text obálky)", v.Ratio, DefaultThreshold)
	}
	bases := []cited{{id: "E1", raw: []byte(absEmptyRaw), query: absEmptyQuery}}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride NESMIE byť dôvodom PASS pre citovateľnú obálku (PASS má prísť normálnou cestou A1/S2)")
	}
}

// TestGateAbsenceOverrideCitableEmptyForeignTargetPassesViaOverride — S-3
// (requirement, H3a; AK-4) — pin OBRÁTENÝ oproti requirement S1 (pôvodne
// „foreign target FAILs"): citovateľná prázdna obálka je pre override
// ELIGIBILNÁ (zrkadlí usableCited S-B/requirement výnimku), takže absence claim s
// práve jedným targetom mimo bázy (grafana) a scope kotvou pokrytou bázou
// (litellm) prejde override cestou. Pred S-3 IsEmptyEvidence v override
// slučke prebíjal S-B výnimku — ten istý text s empty:false override dostal,
// s empty:true nie (H3a).
func TestGateAbsenceOverrideCitableEmptyForeignTargetPassesViaOverride(t *testing.T) {
	store := &fakeStore{
		data:    map[string][]byte{"E1": []byte(absEmptyRaw)},
		sources: map[string]string{"E1": absEmptyQuery},
	}
	cl := agentloop.Claim{
		Text:           "The litellm registry does not contain grafana model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absEmptySnippet},
	}
	v := absGate(t, store, cl)
	if !v.Pass {
		t.Fatalf("očakávam PASS (S-3: citable-empty báza je override-eligible), got reason=%q ratio=%.3f", v.Reason, v.Ratio)
	}
	if v.Reason != "" {
		t.Fatalf("PASS verdikt nesie reason %q (absence PASS je normálny PASS)", v.Reason)
	}

	bases := []cited{{id: "E1", raw: []byte(absEmptyRaw), query: absEmptyQuery}}
	if !absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride = false, want true (S-3: citable-empty báza + scope pokrytý + práve 1 target)")
	}
	// Anti-halucinácia ostáva: OREZANÁ citable-empty báza override nezíska.
	truncated := []cited{{id: "E1", raw: []byte(absEmptyRaw), query: absEmptyQuery, truncated: true}}
	if absenceOverride(cl.Text, truncated) {
		t.Fatal("orezaná (Truncated) citable-empty báza nesmie udeliť override")
	}
}

// TestGateAbsenceOverrideCitableEmptyEligibilityParity — S-3 (AK-4) jadro
// H3a: ten ISTÝ text obálky musí dať ten istý override verdikt bez ohľadu na
// príznak empty — empty:false (obyčajná báza) aj empty:true (citovateľná
// prázdna obálka) → true. Pred S-3 bol druhý prípad false.
func TestGateAbsenceOverrideCitableEmptyEligibilityParity(t *testing.T) {
	claim := "The litellm registry does not contain grafana model entries."
	plain := cited{id: "P", raw: []byte(`{"text":"0 entries for {service_name=\"litellm\"}","empty":false}`)}
	citable := cited{id: "C", raw: []byte(`{"text":"0 entries for {service_name=\"litellm\"}","empty":true}`)}
	if IsEmptyEvidence(plain.raw) || !IsCitableEmpty(citable.raw) {
		t.Fatalf("fixtúra nesedí: plain IsEmptyEvidence=%v, citable IsCitableEmpty=%v", IsEmptyEvidence(plain.raw), IsCitableEmpty(citable.raw))
	}
	if !absenceOverride(claim, []cited{plain}) || !absenceOverride(claim, []cited{citable}) {
		t.Fatal("S-3: empty:false aj empty:true (citable-empty) báza musia dať override=true")
	}
}

// TestGateAbsenceOverridePresenceClaimFails — requirement anti-hallucination pin
// claim tvrdiaci PRÍTOMNOSŤ ("contains sglang") s entitou neprítomnou v báze
// musí stále FAIL entity_mismatch — override je len pre negáciu; presence
// claim nemá cue a override ho nikdy nezíska.
func TestGateAbsenceOverridePresenceClaimFails(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(absListingRaw)}}
	cl := agentloop.Claim{
		Text:           "The service registry listing contains sglang model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absListingSnippet},
	}
	assertEntityFailAfterQuoted(t, absGate(t, store, cl))

	bases := []cited{{id: "E1", raw: []byte(absListingRaw)}}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("override nesmie prejsť pre presence claim (žiadna negácia)")
	}
}

// TestGateAbsenceOverrideVacuousScopeEntityMismatch — requirement S4/D1 pin
// (zero-trust): claim s negáciou, ktorého JEDINÁ kotva je target (chýba
// všade) = vakuové scope → override sa NEUDELÍ (D1: override musí byť
// kotvený aspoň jednou scope kotvou pokrytou bázou — inak dôkaz nedokazuje
// nič o claimom tvrdenej entite) → entitný FAIL (entity_mismatch) ostáva.
// Presne tento tvar bol GS-035 hallucination hole (absence tvrdenie
// podopreté entitne cudzím argocd dôkazom).
func TestGateAbsenceOverrideVacuousScopeEntityMismatch(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(absListingRaw)}}
	cl := agentloop.Claim{
		Text:           "The service registry listing does not contain sglang model entries.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{absListingSnippet},
	}
	assertEntityFailAfterQuoted(t, absGate(t, store, cl))

	bases := []cited{{id: "E1", raw: []byte(absListingRaw)}}
	if absenceOverride(cl.Text, bases) {
		t.Fatal("absenceOverride nesmie prejsť pri vakuovom scope (D1: jediná kotva claimu = target)")
	}
}

// TestGateAbsenceOverrideCueLexiconExtension — requirement S2a
// rozšírený lexikón cue (only|solely|without|routine activity) — jedno
// tabuľkové podbehnutie na nové slovo. Claim nesie práve JEDNU chýbajúcu kotvu
// (svc:sglang = target) + scope kotvu svc:litellm pokrytú KOMPLETNOU
// netruncovanou listing bázou → absenceOverride prepne entitný FAIL na PASS.
// Báza je zámerne neprázdny listing, nie citovateľná prázdna obálka:
// IsEmptyEvidence bázy sú pre override neeligibilné (skip, citation.go:426) —
// prázdna obálka má vlastný PASS priechod normálnou A1/S2 cestou (testy vyššie).
func TestGateAbsenceOverrideCueLexiconExtension(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(absListingRaw)}}
	cases := []struct {
		name  string
		claim string
	}{
		{"only", "The litellm service registry listing contains only the gpustack model: sglang entries are excluded."},
		{"solely", "The litellm service registry listing consists solely of the gpustack model; sglang entries are excluded."},
		{"without", "The litellm service registry listing shows the gpustack model without sglang entries."},
		{"routine activity", "The litellm service registry listing logs routine activity for gpustack; sglang entries are excluded."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !absenceCueRe.MatchString(tc.claim) {
				t.Fatalf("claim %q nemá rozpoznaný cue (nové slovo %q nie je v lexikóne)", tc.claim, tc.name)
			}
			cl := agentloop.Claim{
				Text:           tc.claim,
				EvidenceIDs:    []string{"E1"},
				QuotedEvidence: []string{absListingSnippet},
			}
			v := absGate(t, store, cl)
			if !v.Pass {
				t.Fatalf("očakávam PASS (absence override cez cue %q), got reason=%q ratio=%.3f", tc.name, v.Reason, v.Ratio)
			}
			if v.Reason != "" {
				t.Fatalf("PASS verdikt nesie reason %q (absence PASS je normálny PASS)", v.Reason)
			}
			if v.Ratio < DefaultThreshold {
				t.Fatalf("ratio %.3f < prah %.2f (snippet z listingu)", v.Ratio, DefaultThreshold)
			}
			// Priamy unit pin override logiky (rovnaká báza ako cez Gate).
			bases := []cited{{id: "E1", raw: []byte(absListingRaw)}}
			if !absenceOverride(tc.claim, bases) {
				t.Fatalf("absenceOverride = false, want true (cue %q + target svc:sglang + scope svc:litellm pokrytý bázou)", tc.name)
			}
		})
	}
}

// TestGateCitableEmptyAbsenceNormalPath — S-C (requirement) AK-3/AK-4
// permanent regression pin: absence claim menujúci ZDROJOVÝ SYSTÉM („No Loki
// logs exist for the {app=\"foo\"} query.") nad loki citovateľnou prázdnu
// obálkou s tool identitou loki_query prejde NORMÁLNOU cestou (reason "" —
// svc:loki z SourceIdentity(tool, query) pokrýva claim kotvu; override
// nezasahuje: missing=0, teda žiadny target — po S-3 je báza override-
// eligible, ale override nemá čo overiť). No-tool kontrola (bez tools slotu)
// reprodukuje step-2 experiment ako trvalý pin: svc:loki chýba v báze (raw
// ani query {app=\"foo\"} ju nenesú) → FAIL entity_mismatch — práve táto
// diera bola dôvodom S-A tool identity.
func TestGateCitableEmptyAbsenceNormalPath(t *testing.T) {
	const (
		scLokiRaw     = `{"text":"0 entries for {app=\"foo\"}","empty":true}`
		scLokiQuery   = `{app="foo"}`
		scLokiSnippet = `0 entries for {app="foo"}`
	)
	cl := agentloop.Claim{
		Text:           `No Loki logs exist for the {app="foo"} query.`,
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{scLokiSnippet},
	}

	t.Run("s tool identitou → PASS normálnou cestou", func(t *testing.T) {
		store := &fakeStore{
			data:    map[string][]byte{"E1": []byte(scLokiRaw)},
			sources: map[string]string{"E1": scLokiQuery},
			tools:   map[string]string{"E1": "loki_query"},
		}
		v := absGate(t, store, cl)
		if !v.Pass {
			t.Fatalf("očakávam PASS (svc:loki z tool identity), got reason=%q ratio=%.3f", v.Reason, v.Ratio)
		}
		if v.Reason != "" {
			t.Fatalf("PASS verdikt nesie reason %q (normálna cesta, nie override)", v.Reason)
		}
		if v.Ratio < DefaultThreshold {
			t.Fatalf("ratio %.3f < prah %.2f (verbatim quoted_evidence)", v.Ratio, DefaultThreshold)
		}
		// Priamy pin: PASS neprichádza z absenceOverride — claim nemá
		// chýbajúcu (target) kotvu (svc:loki je v báze), takže override
		// nemá čo overiť (S-3 eligibility je irelevantná pri missing=0).
		bases := []cited{{id: "E1", raw: []byte(scLokiRaw), query: scLokiQuery, tool: "loki_query"}}
		if absenceOverride(cl.Text, bases) {
			t.Fatal("absenceOverride nesmie byť dôvodom PASS (normálna cesta S-C/S-A: missing=0)")
		}
	})

	t.Run("bez tool identity → FAIL entity_mismatch (step-2 pin)", func(t *testing.T) {
		store := &fakeStore{
			data:    map[string][]byte{"E1": []byte(scLokiRaw)},
			sources: map[string]string{"E1": scLokiQuery},
		}
		v := absGate(t, store, cl)
		if v.Pass {
			t.Fatalf("očakávam FAIL bez tool identity, got PASS ratio=%.3f", v.Ratio)
		}
		if v.Reason != ReasonEntityMismatch {
			t.Fatalf("reason = %q, want %q (svc:loki chýba v báze bez tool identity)", v.Reason, ReasonEntityMismatch)
		}
	})
}

// TestAbsenceCueLexiconNominals — S-4 (requirement, defekt H3b)
// nominálne tvary ("absence"/"absences") a explicitné frázy ("not present",
// "absent from", "missing from") musia byť cue. Reálny claim bfb2fee4#7
// („the anchor IP's absence is specific to…") bol pred S-4 cue=false, hoci
// S-E prompt explicitnú negáciu vyžaduje. Negatívne prípady držia \b hranice
// (annotation/notable/presence nie sú negácia).
func TestAbsenceCueLexiconNominals(t *testing.T) {
	for _, text := range []string{
		"the anchor IP's absence is specific to the ingress namespace",
		"the absences of the metric across windows are consistent",
		"the pod is not present in the namespace listing",
		"entries are absent from the index",
		"entries are missing from the index",
	} {
		if !absenceCueRe.MatchString(text) {
			t.Fatalf("cue(%q) = false, want true (S-4 nominálne tvary)", text)
		}
	}
	for _, text := range []string{
		"annotation count increased",
		"the presence of the pod is recorded",
		"notable latency spike",
	} {
		if absenceCueRe.MatchString(text) {
			t.Fatalf("cue(%q) = true, want false (žiadna negácia)", text)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
