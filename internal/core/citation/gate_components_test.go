package citation

// gate_components_test.go — requirement: izolované testy troch zložiek
// F-403 gate v novej podobe: (1) existencia evidence_id, (2) quoted_evidence
// snippet vs použiteľná báza (≥ DefaultThreshold), (3) entitný subset claim
// text ⊆ entity báz + poradie FAIL dôvodov. Súvisiace e2e/regresné dráhy
// (d60, golden, adaptér) žijú vo vlastných _test.go súboroch balíka.

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
)

// TestGateEntityBasisIdentifierSplit — S-2 (requirement, defekt H2)
// GATE-SCOPED rozdelenie tokenov s `_` v entitnej báze. `_` je word char,
// takže `\b` svcRe sa v `cnpg_io_cluster` / `litellm_proxy_…` nerozhodí —
// kontrolný bod testu to dokazuje holým anchorextract.Anchors (prázdne).
// gateAnchors preto extrahuje kotvy aj z tokenu rozdeleného na medzery
// (nadmnožina pôvodných kotiev) a claimAnchorsSubset aj baseAnchorSet
// (absenceOverride cesta) ho používajú. anchorextract.svcRe zostáva
// nedotknutý — globálny split rozbíja triage pins (MND3/AK-2).
func TestGateEntityBasisIdentifierSplit(t *testing.T) {
	cases := []struct {
		name  string
		claim string
		raw   string
	}{
		{"cnpg metric identifier", "CNPG cluster healthy", "cnpg_io_cluster state=ok"},
		{"litellm metric identifier", "LiteLLM proxy serving", "litellm_proxy_total_requests_metric_total 42"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// H2 kontrolný bod: holé Anchors nad identifikátorom nič nenájdu —
			// fail je deterministický, bez splitu sa svc kotva nikdy nezíska.
			if got := anchorextract.Anchors(tc.raw); len(got) != 0 {
				t.Fatalf("Anchors(%q) = %v, want prázdne (H2 kontrolný bod)", tc.raw, got)
			}
			claimAnchors := anchorextract.Anchors(tc.claim)
			if len(claimAnchors) == 0 {
				t.Fatalf("Anchors(claim %q) = prázdne, want svc kotvu", tc.claim)
			}

			base := cited{id: "E1", raw: []byte(tc.raw)}
			if !claimAnchorsSubset(tc.claim, []cited{base}) {
				t.Fatalf("claimAnchorsSubset(%q, %q) = false, want true (S-2 split bázy)", tc.claim, tc.raw)
			}
			sets, present := baseAnchorSets([]cited{base})
			for _, a := range claimAnchors {
				if !present[anchorKey(a)] || !sets[0][anchorKey(a)] {
					t.Fatalf("báza neobsahuje claim kotvu %s (baseAnchorSet split zlyhal)", anchorKey(a))
				}
			}
		})
	}

	// Negatívna kontrola: split nesmie vyrobiť cudziu identitu — claim
	// menujúci iný systém nesmie prejsť s cnpg bázou.
	if claimAnchorsSubset("Grafana dashboards broken", []cited{{id: "E2", raw: []byte("cnpg_io_cluster state=ok")}}) {
		t.Fatal("claim o grafane nesmie prejsť s cnpg bázou (split nesmie fabrikovať entity)")
	}
}

// TestGateComponentsExistenceFirst — existencia má prednosť pred snippetom aj
// entitami: chýbajúce evidence_id → evidence_not_found (prvé chýbajúce id),
// aj keď snippet/entity vyzerajú dobre.
func TestGateComponentsExistenceFirst(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte("alpha beta gamma delta epsilon")}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "alpha beta gamma",
		EvidenceIDs:    []string{"E1", "ghost"},
		QuotedEvidence: []string{"alpha beta gamma"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonEvidenceNotFound || verdicts[0].EvidenceID != "ghost" {
		t.Fatalf("reason=%q evidence_id=%q, want evidence_not_found + ghost (prvé chýbajúce)",
			verdicts[0].Reason, verdicts[0].EvidenceID)
	}
}

// TestGateComponentsNoUsableEvidence — všetky citované bázy prázdne/pod
// minUsableEvidenceTokens → no_usable_evidence (N-3), a to aj keď claim nesie
// snippet: prázdna báza sa vylúči PRED snippet krokom (F-403 poradie dôvodov).
func TestGateComponentsNoUsableEvidence(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"EMPTY": []byte(""),
		"TINY":  []byte("ab"), // 1 normalizovaný token < minUsableEvidenceTokens
	}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "anything",
		EvidenceIDs:    []string{"EMPTY", "TINY"},
		QuotedEvidence: []string{"anything at all"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonNoUsableEvidence || verdicts[0].Ratio != 0 {
		t.Fatalf("reason=%q ratio=%.3f, want no_usable_evidence + 0",
			verdicts[0].Reason, verdicts[0].Ratio)
	}
}

// TestGateComponentsEmptyShapesNoUsableEvidence — requirement (AK-3)
// každý syntakticky prázdny tvar citovanej bázy → no_usable_evidence s ratio 0
// (báza vylúčená klasifikátorom IsEmptyEvidence; kanonický stamp má 3 tokeny,
// takže táto dráha nie je závislá len od token flooru); quoted snippet je
// prítomný → pár pinuje aj precedenciu dôvodov (báza pred snippetom).
func TestGateComponentsEmptyShapesNoUsableEvidence(t *testing.T) {
	cases := []struct{ name, raw string }{
		{"empty bytes", ""},
		{"whitespace only", " \n\t "},
		{"json null", "null"},
		{"empty array", "[]"},
		{"empty object", "{}"},
		{"text shell empty", `{"text":""}`},
		{"text shell blank", `{"text":"  "}`},
		{"text shell flagged", `{"text":"","empty":true}`},
		{"canonical stamp", EmptyEvidenceStamp},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{data: map[string][]byte{"E1": []byte(tc.raw)}}
			report := reportWithClaims(agentloop.Claim{
				Text:           "anything at all",
				EvidenceIDs:    []string{"E1"},
				QuotedEvidence: []string{"anything at all"},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate neočakával chybu: %v", err)
			}
			if len(verdicts) != 1 || verdicts[0].Pass {
				t.Fatalf("očakávam FAIL, got %+v", verdicts)
			}
			if verdicts[0].Reason != ReasonNoUsableEvidence || verdicts[0].Ratio != 0 {
				t.Fatalf("reason=%q ratio=%.3f, want no_usable_evidence + 0", verdicts[0].Reason, verdicts[0].Ratio)
			}
		})
	}
}

// TestGateComponentsEmptyBaseMixPasses — AK-3 mix (requirement): jedna
// prázdna báza (kanonický stamp) + jedna použiteľná báza s doslovným
// snippetom → claim PASSne; vylúčenie prázdnej bázy nesmie zabiť platnú
// citáciu druhej bázy.
func TestGateComponentsEmptyBaseMixPasses(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"EMPTY": []byte(EmptyEvidenceStamp),
		"BASE":  []byte("alpha beta gamma delta epsilon"),
	}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "alpha beta gamma",
		EvidenceIDs:    []string{"EMPTY", "BASE"},
		QuotedEvidence: []string{"alpha beta gamma"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("očakávam PASS (prázdna báza vylúčená, druhá matchne), got %+v", verdicts)
	}
	if verdicts[0].EvidenceID != "BASE" {
		t.Fatalf("EvidenceID=%q, want BASE (best snippet báza)", verdicts[0].EvidenceID)
	}
}

// TestGateComponentsPrecedenceEmptyBaseQuoted — precedencia pin (AK-3,
// requirement): prázdna báza + prítomný quoted snippet →
// no_usable_evidence, NIE excerpt_mismatch (báza sa vylúči pred snippet
// krokom — F-403 poradie dôvodov).
func TestGateComponentsPrecedenceEmptyBaseQuoted(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte(EmptyEvidenceStamp)}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "state active anchors",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{"state active anchors"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonNoUsableEvidence {
		t.Fatalf("reason=%q, want no_usable_evidence (NIE excerpt_mismatch)", verdicts[0].Reason)
	}
	if verdicts[0].Ratio != 0 {
		t.Fatalf("ratio=%.3f, want 0 (porovnanie sa nekonalo)", verdicts[0].Ratio)
	}
}

// TestGateComponentsSnippetThreshold — snippet musí prejsť prahom: 1 substitúcia
// z 20 tokenov (ratio presne 0.95 = prah) → PASS (>=), 2 substitúcie (0.90) pod
// prahom → FAIL excerpt_mismatch s ratio 0.90 a EvidenceID bázy.
func TestGateComponentsSnippetThreshold(t *testing.T) {
	view := "alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma tau upsilon"
	store := &fakeStore{data: map[string][]byte{"E1": []byte(view)}}
	atThreshold := agentloop.Claim{
		Text:           "claim",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{"alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma tau omega"},
	}
	belowThreshold := agentloop.Claim{
		Text:           "claim",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{"alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron pi rho sigma omega psi"},
	}

	pass, err := Gate(context.Background(), reportWithClaims(atThreshold), store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate (at threshold) neočakával chybu: %v", err)
	}
	if !pass[0].Pass {
		t.Fatalf("ratio 0.95 (= prah) musí PASS, got %+v", pass[0])
	}

	fail, err := Gate(context.Background(), reportWithClaims(belowThreshold), store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate (below threshold) neočakával chybu: %v", err)
	}
	if fail[0].Pass {
		t.Fatalf("ratio 0.90 nesmie PASS, got %+v", fail[0])
	}
	if fail[0].Reason != ReasonExcerptMismatch {
		t.Fatalf("reason=%q, want %q", fail[0].Reason, ReasonExcerptMismatch)
	}
	if fail[0].Ratio < 0.89 || fail[0].Ratio > 0.91 {
		t.Fatalf("ratio=%.3f, want ~0.90 (best snippet ratio)", fail[0].Ratio)
	}
	if fail[0].EvidenceID != "E1" {
		t.Fatalf("EvidenceID=%q, want E1 (best-matching báza)", fail[0].EvidenceID)
	}
}

// TestGateComponentsEntityMismatch — entitný subset: claim nesie IP 10.0.0.9,
// citovaná báza obsahuje len 10.0.0.7; snippet pritom matchne (≥ prah) →
// entity_mismatch (ratio snippet kroku ostáva vo verdikte, EvidenceID bázy).
func TestGateComponentsEntityMismatch(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"E1": []byte("connection refused to 10.0.0.7 port 8080 (ECONNREFUSED)"),
	}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "connection to 10.0.0.9 was refused",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{"connection refused to"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL (entity mismatch), got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonEntityMismatch {
		t.Fatalf("reason=%q, want %q", verdicts[0].Reason, ReasonEntityMismatch)
	}
	if verdicts[0].Ratio < DefaultThreshold {
		t.Fatalf("snippet krok mal prejsť (ratio %.3f >= %.2f), FAIL má byť entitný",
			verdicts[0].Ratio, DefaultThreshold)
	}
	if verdicts[0].EvidenceID != "E1" {
		t.Fatalf("EvidenceID=%q, want E1", verdicts[0].EvidenceID)
	}
}

// TestGateComponentsEntitySubsetPassAndVacuous — (a) claim entita (IP +
// error) je v citovanej báze → PASS; (b) claim bez entít → vacuus PASS
// (entitný krok nemá čo verifikovať) — oba so snippetom nad prahom.
func TestGateComponentsEntitySubsetPassAndVacuous(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"E1": []byte("connection refused to 10.0.0.7 port 8080 (ECONNREFUSED)"),
	}}
	cases := []struct {
		name string
		text string
	}{
		{"entity present", "connection to 10.0.0.7 refused (ECONNREFUSED)"},
		{"vacuous entity set", "the socket layer gave up"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := reportWithClaims(agentloop.Claim{
				Text:           tc.text,
				EvidenceIDs:    []string{"E1"},
				QuotedEvidence: []string{"connection refused to"},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate neočakával chybu: %v", err)
			}
			if len(verdicts) != 1 || !verdicts[0].Pass {
				t.Fatalf("očakávam PASS, got %+v", verdicts)
			}
		})
	}
}

// TestGateComponentsEntitySourceIdentityAK1 — requirement (AK-1): entitná
// báza kroku 3 = excerpt ∪ zdrojová identita dôkazu (F-311: zdrojová query
// uložená pri evidence, napr. LogQL selektor). Claim menuje službu
// (svc:litellm) + IP; excerpt nesie len IP (service_name v log riadku nie je);
// služba je prítomná v zdrojovej query {service_name="litellm-proxy"} →
// entitný subset prejde. Offline surrogate run 25621af0 (AK-4 live reprocess
// je mimo scope). Kontrolná vetva: prázdna query = excerpt-only báza (pôvodné
// správanie) → svc-implicitný claim FAILne entity_mismatch.
func TestGateComponentsEntitySourceIdentityAK1(t *testing.T) {
	const (
		ak1Excerpt = `2026-10-10T15:02:15.323638481Z | 192.0.2.18:0 - "GET /key/info HTTP/1.1" 200`
		ak1Query   = `{service_name="litellm-proxy"}`
		ak1Claim   = `Client 192.0.2.18 probes litellm every minute: 'GET /key/info HTTP/1.1' 200`
	)
	cases := []struct {
		name    string
		sources map[string]string
		pass    bool
		reason  string
	}{
		// Zdrojová identita prítomná: svc:litellm ⊆ Anchors(query) → PASS.
		{"source identity present", map[string]string{"E1": ak1Query}, true, ""},
		// Bez zdroja: excerpt-only báza → svc:litellm chýba → entity_mismatch.
		{"empty source query", nil, false, ReasonEntityMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{
				data:    map[string][]byte{"E1": []byte(ak1Excerpt)},
				sources: tc.sources,
			}
			report := reportWithClaims(agentloop.Claim{
				Text:           ak1Claim,
				EvidenceIDs:    []string{"E1"},
				QuotedEvidence: []string{ak1Excerpt},
			})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate neočakával chybu: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, want 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.pass {
				t.Fatalf("Pass = %v, want %v (reason=%q ratio=%.3f)", v.Pass, tc.pass, v.Reason, v.Ratio)
			}
			if tc.reason != "" && v.Reason != tc.reason {
				t.Fatalf("reason = %q, want %q", v.Reason, tc.reason)
			}
			// FAIL vetva musí byť entitná (snippet prešiel prahom), nie excerpt.
			if v.Ratio < DefaultThreshold {
				t.Fatalf("snippet krok musí prejsť (ratio %.3f >= %.2f) — FAIL má byť entitný",
					v.Ratio, DefaultThreshold)
			}
		})
	}
}

// TestGateComponentsEntitySourceIdentityAK2 — requirement (AK-2)
// anti-halucinácia — claim menuje službu (svc:grafana), ktorá nie je ANI
// v excerpte ANI v zdrojovej query dôkazu; zdrojová báza nesmie „požičať"
// entitu, ktorú dôkaz nemá → entity_mismatch (snippet pritom prejde prahom).
func TestGateComponentsEntitySourceIdentityAK2(t *testing.T) {
	const (
		ak2Excerpt = `2026-10-10T15:02:15.323638481Z | 192.0.2.18:0 - "GET /key/info HTTP/1.1" 200`
		ak2Query   = `{service_name="litellm-proxy"}`
		ak2Claim   = `Client 192.0.2.18 probes grafana every minute: 'GET /key/info HTTP/1.1' 200`
	)
	store := &fakeStore{
		data:    map[string][]byte{"E1": []byte(ak2Excerpt)},
		sources: map[string]string{"E1": ak2Query},
	}
	report := reportWithClaims(agentloop.Claim{
		Text:           ak2Claim,
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{ak2Excerpt},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL (svc:grafana nikde v excerpte ani zdroji), got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonEntityMismatch {
		t.Fatalf("reason = %q, want %q", verdicts[0].Reason, ReasonEntityMismatch)
	}
	if verdicts[0].Ratio < DefaultThreshold {
		t.Fatalf("snippet krok musí prejsť (ratio %.3f >= %.2f) — FAIL má byť entitný",
			verdicts[0].Ratio, DefaultThreshold)
	}
}

// TestGateComponentsSourceIdentityToolBase — S-A (requirement): tool
// identita dôkazu vstupuje do entitnej bázy cez sourceIdentity(tool, query) —
// claim menujúci ZDROJOVÝ SYSTÉM ("No Loki logs…") nájde svc:loki kotvu
// v báze dôkazu získaného nástrojom loki_query, a to aj keď raw obálka ani
// query samotná systém neobsahujú. Kontrolná vetva: bez tool identity (nil
// tools) báza degeneruje na excerpt ∪ query → svc:loki chýba → entitný FAIL
// (pôvodné správanie; tool identita je load-bearing, nie dekorácia).
func TestGateComponentsSourceIdentityToolBase(t *testing.T) {
	const (
		saEnvelope = `{"text":"0 entries for {container=\"api\"} from 1h","empty":true}`
		saQuery    = `{container="api"}`
		saSnippet  = `0 entries for {container="api"} from 1h`
	)
	cases := []struct {
		name   string
		tools  map[string]string
		pass   bool
		reason string
	}{
		// Tool identita prítomná: svc:loki ∈ Anchors(sourceIdentity("loki_query", query)) → normálny PASS.
		{"tool identity present", map[string]string{"E1": "loki_query"}, true, ""},
		// Bez tool identity: excerpt-only báza → svc:loki chýba → entity_mismatch (vakuové scope, D1).
		{"no tool identity", nil, false, ReasonEntityMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{
				data:    map[string][]byte{"E1": []byte(saEnvelope)},
				sources: map[string]string{"E1": saQuery},
				tools:   tc.tools,
			}
			cl := agentloop.Claim{
				Text:           "No Loki logs exist for the container=api query.",
				EvidenceIDs:    []string{"E1"},
				QuotedEvidence: []string{saSnippet},
			}
			verdicts, err := Gate(context.Background(), reportWithClaims(cl), store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate neočakával chybu: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov = %d, want 1", len(verdicts))
			}
			v := verdicts[0]
			if v.Pass != tc.pass {
				t.Fatalf("Pass = %v, want %v (reason=%q ratio=%.3f)", v.Pass, tc.pass, v.Reason, v.Ratio)
			}
			if tc.reason != "" && v.Reason != tc.reason {
				t.Fatalf("reason = %q, want %q", v.Reason, tc.reason)
			}
			if v.Ratio < DefaultThreshold {
				t.Fatalf("snippet krok musí prejsť (ratio %.3f >= %.2f)", v.Ratio, DefaultThreshold)
			}
			// Priame unit piny cesty: PASS vetva MUSÍ ísť normálnou cestou
			// (claimAnchorsSubset true) — absenceOverride na citovateľnej
			// prázdnej obálke nie je dôvodom PASS (missing=0 → false).
			citedRaw := []cited{{id: "E1", raw: []byte(saEnvelope), query: saQuery, tool: tc.tools["E1"]}}
			if got := claimAnchorsSubset(cl.Text, usableCited(citedRaw)); got != tc.pass {
				t.Fatalf("claimAnchorsSubset = %v, want %v (S-A: svc:loki z tool identity)", got, tc.pass)
			}
			if absenceOverride(cl.Text, citedRaw) {
				t.Fatal("absenceOverride nesmie byť dôvodom PASS (normálna cesta, S-A)")
			}
		})
	}
}

// TestGateComponentsSourceIdentityToolForeignFails — S-A anti-hallucinácia
// (doktrína 1:1): tool identita pridáva do bázy LEN systém vlastného toolu —
// claim menujúci systém, ktorý v žiadnej báze nie je (grafana nad loki
// dôkazom), stále FAILuje entity_mismatch; alias tabuľka nesmie „požičať"
// cudziu identitu (cudzie identity sa do bázy nedostanú).
func TestGateComponentsSourceIdentityToolForeignFails(t *testing.T) {
	const (
		saForeignEnvelope = `{"text":"0 entries for {container=\"api\"} from 1h","empty":true}`
		saForeignQuery    = `{container="api"}`
		saForeignSnippet  = `0 entries for {container="api"} from 1h`
	)
	store := &fakeStore{
		data:    map[string][]byte{"E1": []byte(saForeignEnvelope)},
		sources: map[string]string{"E1": saForeignQuery},
		tools:   map[string]string{"E1": "loki_query"},
	}
	cl := agentloop.Claim{
		Text:           "No Grafana dashboards were recorded for the container=api query.",
		EvidenceIDs:    []string{"E1"},
		QuotedEvidence: []string{saForeignSnippet},
	}
	v := absGate(t, store, cl)
	assertEntityFailAfterQuoted(t, v)

	// Priamy pin: báza nesie svc:loki (tool identita), NIE svc:grafana.
	citedRaw := []cited{{id: "E1", raw: []byte(saForeignEnvelope), query: saForeignQuery, tool: "loki_query"}}
	if claimAnchorsSubset(cl.Text, usableCited(citedRaw)) {
		t.Fatal("claimAnchorsSubset nesmie prejsť pre cudziu identitu (svc:grafana nie je v báze)")
	}
}

// TestGateComponentsEmptyQuotesFail — strict (requirement): claim bez
// quoted_evidence je neoveriteľný → excerpt_mismatch (žiadne tiché
// exonerovanie); ratio 0 (porovnanie sa nekonalo).
func TestGateComponentsEmptyQuotesFail(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"E1": []byte("alpha beta gamma delta epsilon")}}
	report := reportWithClaims(agentloop.Claim{
		Text:        "alpha beta gamma",
		EvidenceIDs: []string{"E1"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || verdicts[0].Pass {
		t.Fatalf("očakávam FAIL, got %+v", verdicts)
	}
	if verdicts[0].Reason != ReasonExcerptMismatch || verdicts[0].Ratio != 0 {
		t.Fatalf("reason=%q ratio=%.3f, want excerpt_mismatch + 0",
			verdicts[0].Reason, verdicts[0].Ratio)
	}
}

// TestGateComponentsMultiEvidenceBestMatch — (b) snippet matchne jednu bázu
// (EA → best ratio 1.0), (c) entity sú pokryté INOU bázou (EB; zjednotenie
// entít cez všetky použiteľné bázy) → PASS s EvidenceID = EA.
func TestGateComponentsMultiEvidenceBestMatch(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"EA": []byte("queue depth exceeded watermark alfa bravo"),
		"EB": []byte("client 192.0.2.21 reported ECONNREFUSED at startup"),
	}}
	report := reportWithClaims(agentloop.Claim{
		Text:           "client 192.0.2.21 gets ECONNREFUSED at startup",
		EvidenceIDs:    []string{"EA", "EB"},
		QuotedEvidence: []string{"queue depth exceeded watermark"},
	})
	verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if len(verdicts) != 1 || !verdicts[0].Pass {
		t.Fatalf("očakávam PASS (snippet z EA + entity z EB), got %+v", verdicts)
	}
	if verdicts[0].EvidenceID != "EA" {
		t.Fatalf("EvidenceID=%q, want EA (best snippet báza)", verdicts[0].EvidenceID)
	}
}

// TestGateComponentsReasonPrecedence — poradie FAIL dôvodov: evidence_not_found
// > no_usable_evidence > excerpt_mismatch > entity_mismatch (prvý zlyhaný krok).
func TestGateComponentsReasonPrecedence(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{"EMPTY": []byte("")}}
	// missing ID + prázdna báza + prázdne snippety → evidence_not_found.
	first := reportWithClaims(agentloop.Claim{Text: "x", EvidenceIDs: []string{"EMPTY", "ghost"}})
	verdicts, err := Gate(context.Background(), first, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if verdicts[0].Reason != ReasonEvidenceNotFound {
		t.Fatalf("reason=%q, want evidence_not_found (existencia pred všetkým)", verdicts[0].Reason)
	}
	// existujúca prázdna báza + prázdne snippety → no_usable_evidence.
	second := reportWithClaims(agentloop.Claim{Text: "x", EvidenceIDs: []string{"EMPTY"}})
	verdicts, err = Gate(context.Background(), second, store, DefaultThreshold)
	if err != nil {
		t.Fatalf("Gate neočakával chybu: %v", err)
	}
	if verdicts[0].Reason != ReasonNoUsableEvidence {
		t.Fatalf("reason=%q, want no_usable_evidence (báza pred snippetom)", verdicts[0].Reason)
	}
}

// TestDecomposeAnchorValueB2 — B2 (review finding): tabuľka dekompozície
// anchor hodnôt (host:port, user@host[:port], k8s ns/name) a identitného
// komponentu (ktorý komponent nesie entitu kotvy).
func TestDecomposeAnchorValueB2(t *testing.T) {
	cases := []struct {
		name         string
		value        string
		want         []string
		wantIdentity string
	}{
		{name: "ip s portom", value: "192.0.2.8:5432", want: []string{"192.0.2.8", "5432"}, wantIdentity: "192.0.2.8"},
		{name: "holá ip nedeliteľná", value: "192.0.2.8"},
		{name: "user@ip", value: "user@203.0.113.64"},
		{name: "user@ip:port", value: "deploy@203.0.113.64:22", want: []string{"203.0.113.64", "22"}, wantIdentity: "203.0.113.64"},
		{name: "host:port", value: "redis-prod:6379", want: []string{"redis-prod", "6379"}, wantIdentity: "redis-prod"},
		{name: "holý host nedeliteľný", value: "api.example.com"},
		{name: "k8s ns/name", value: "prod/web-worker", want: []string{"prod", "web-worker"}, wantIdentity: "web-worker"},
		{name: "k8s holé meno", value: "web-worker"},
		{name: "nečíselný port sa nedelí", value: "redis-prod:redis"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decomposeAnchorValue(tc.value)
			if !equalStrings(got, tc.want) {
				t.Fatalf("decomposeAnchorValue(%q) = %v, want %v", tc.value, got, tc.want)
			}
			identity, ok := anchorIdentityComponent(tc.value)
			if tc.wantIdentity == "" {
				if ok {
					t.Fatalf("anchorIdentityComponent(%q) = (%q, true), want false", tc.value, identity)
				}
				return
			}
			if !ok || identity != tc.wantIdentity {
				t.Fatalf("anchorIdentityComponent(%q) = (%q, %v), want (%q, true)", tc.value, identity, ok, tc.wantIdentity)
			}
		})
	}
}

// TestClaimAnchorsSubsetDecompositionB2 — B2 (review finding): entitný
// subset claimu je splnený presným kľúčom ALEBO identitným komponentom
// kotvy; báza registruje aj komponenty svojich hodnôt. Aditívne only —
// cudzia entita ostáva entity_mismatch (žiadny blanket pass).
func TestClaimAnchorsSubsetDecompositionB2(t *testing.T) {
	cases := []struct {
		name  string
		claim string
		raw   string
		want  bool
	}{
		{name: "claim ip:port ↔ holá ip bázy", claim: "connection to 192.0.2.8:5432 refused", raw: "endpoint 192.0.2.8 refused the connection", want: true},
		{name: "claim holá ip ↔ ip:port bázy", claim: "connection to 192.0.2.8 refused", raw: "endpoint 192.0.2.8:5432 refused the connection", want: true},
		{name: "claim user@host ↔ holá ip bázy", claim: "ssh from deploy@203.0.113.64 refused", raw: "endpoint 203.0.113.64 refused the connection", want: true},
		{name: "claim k8s ns/name ↔ holé meno bázy", claim: `pod="prod/web-worker" keeps crashlooping`, raw: `pod="web-worker" keeps crashlooping`, want: true},
		{name: "claim k8s holé meno ↔ ns/name bázy", claim: `pod="web-worker" keeps crashlooping`, raw: `pod="prod/web-worker" keeps crashlooping`, want: true},
		{name: "adversariálna cudzia entita ostáva FAIL", claim: "connection to 10.9.9.9 refused", raw: "endpoint 192.0.2.8:5432 refused the connection", want: false},
		{name: "cudzí k8s objekt ostáva FAIL", claim: `pod="prod/other-worker" keeps crashlooping`, raw: `pod="prod/web-worker" keeps crashlooping`, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := cited{id: "E1", raw: []byte(tc.raw)}
			if got := claimAnchorsSubset(tc.claim, []cited{base}); got != tc.want {
				t.Fatalf("claimAnchorsSubset(%q, %q) = %v, want %v", tc.claim, tc.raw, got, tc.want)
			}
			// Bázová registrácia komponentov (baseAnchorSets/baseAnchorSet cesta
			// absence override) musí byť aditívna: presná kotva ostáva a komponent
			// pribudne.
			sets, present := baseAnchorSets([]cited{base})
			for _, a := range anchorextract.Anchors(tc.raw) {
				if !sets[0][anchorKey(a)] || !present[anchorKey(a)] {
					t.Fatalf("báza %q nestratila presnú kotvu %s", tc.raw, anchorKey(a))
				}
			}
		})
	}
	// Komponenty bázy sú registrované ako kľúče toho istého typu (aditívne).
	sets, present := baseAnchorSets([]cited{{id: "E1", raw: []byte("endpoint 192.0.2.8:5432 refused")}})
	for _, key := range []string{"ip|192.0.2.8", "ip|5432"} {
		if !present[key] || !sets[0][key] {
			t.Fatalf("baseAnchorSets neobsahuje komponent %s (aditívna registrácia zlyhala)", key)
		}
	}
}

// TestGateEntityDecompositionB2 — B2 (review finding) e2e: claim menujúci
// holú IP prejde entitným krokom, keď báza nesie `IP:port` (a naopak k8s
// ns/name ↔ holé meno); cudzia entita ostáva entity_mismatch.
func TestGateEntityDecompositionB2(t *testing.T) {
	store := &fakeStore{data: map[string][]byte{
		"ev-endpoint": []byte("endpoint 192.0.2.8:5432 refused the connection"),
		"ev-pod":      []byte(`pod="web-worker" keeps crashlooping`),
	}}
	cases := []struct {
		name     string
		text     string
		evid     string
		quote    string
		wantPass bool
	}{
		{name: "holá ip claim ↔ ip:port báza", text: "the connection to 192.0.2.8 was refused", evid: "ev-endpoint", quote: "refused the connection", wantPass: true},
		{name: "k8s ns/name claim ↔ holé meno bázy", text: `the pod "prod/web-worker" keeps crashlooping`, evid: "ev-pod", quote: "keeps crashlooping", wantPass: true},
		{name: "cudzia ip ostáva entity_mismatch", text: "the connection to 10.9.9.9 was refused", evid: "ev-endpoint", quote: "refused the connection", wantPass: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := reportWithClaims(agentloop.Claim{Text: tc.text, EvidenceIDs: []string{tc.evid}, QuotedEvidence: []string{tc.quote}})
			verdicts, err := Gate(context.Background(), report, store, DefaultThreshold)
			if err != nil {
				t.Fatalf("Gate: %v", err)
			}
			if len(verdicts) != 1 {
				t.Fatalf("verdiktov=%d, want 1", len(verdicts))
			}
			if verdicts[0].Pass != tc.wantPass {
				t.Fatalf("verdict=%+v, want Pass=%v", verdicts[0], tc.wantPass)
			}
			if !tc.wantPass && verdicts[0].Reason != ReasonEntityMismatch {
				t.Fatalf("reason=%q, want %q", verdicts[0].Reason, ReasonEntityMismatch)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
