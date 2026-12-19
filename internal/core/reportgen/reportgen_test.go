package reportgen

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// validReport — validný report (root_cause.statement prítomný, claims nesú
// evidence_ids, data_coverage korektné) pre testy validácie.
func validReport() agentloop.FinalReport {
	return agentloop.FinalReport{
		Problem:    agentloop.Problem{ID: "p1", Title: "Litellm 5xx", Severity: "high"},
		RootCause:  agentloop.RootCause{Status: agentloop.StatusProven, Statement: "Root cause statement.", Confidence: 0.9, EvidenceIDs: []string{"ev-1"}},
		Hypotheses: []agentloop.Hypothesis{{ID: "H1", Text: "h1", Status: agentloop.StatusEliminatedAll, EvidenceIDs: []string{"ev-1"}}},
		History:    agentloop.History{FirstSeen: "2026-09-10T00:00:00Z"},
		ProposedSolution: agentloop.ProposedSolution{
			Steps:            []string{"step1"},
			Risk:             "low",
			VerificationPlan: []string{"verify1"},
		},
		OpenQuestions: []string{"q1"},
		Degraded:      false,
		DataCoverage: agentloop.DataCoverage{
			Ratio:   0.5,
			Sources: []agentloop.DataCoverageSource{{Tool: "loki_query", Status: "ok"}, {Tool: "zabbix_api", Status: "skipped"}},
		},
		Claims: []agentloop.Claim{{Text: "5xx rástlo o 20 %", EvidenceIDs: []string{"ev-1"}}},
	}
}

func mustJSON(t *testing.T, r agentloop.FinalReport) []byte {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	return b
}

// (1) valid report validates against schema.
func TestValidateReport_ValidPasses(t *testing.T) {
	if err := ValidateReport(mustJSON(t, validReport())); err != nil {
		t.Fatalf("valid report should pass: %v", err)
	}
}

// (2) report with a claim missing evidence_ids FAILS validation.
func TestValidateReport_ClaimWithoutEvidenceFails(t *testing.T) {
	r := validReport()
	r.Claims = []agentloop.Claim{{Text: "claim bez citácie"}}
	if err := ValidateReport(mustJSON(t, r)); err == nil {
		t.Fatal("claim bez evidence_ids mal PADNÚŤ validáciu")
	}
	// prázdne evidence_ids [] tiež padne (minItems 1).
	r.Claims = []agentloop.Claim{{Text: "claim s prázdnym poľom", EvidenceIDs: []string{}}}
	if err := ValidateReport(mustJSON(t, r)); err == nil {
		t.Fatal("claim s prázdnym evidence_ids mal PADNÚŤ validáciu")
	}
}

// (2b) malformed JSON je úprimne reportovaný, nie ticho prehltnutý.
func TestValidateReport_MalformedJSONFails(t *testing.T) {
	if err := ValidateReport([]byte("{not json")); err == nil {
		t.Fatal("malformed JSON mal PADNÚŤ")
	}
}

// (2c) never-empty syntetizovaný report (prázdne hypotheses/claims, UNRESOLVED)
// ostáva validný — schéma nevyžaduje claim ani hypotézu.
func TestValidateReport_SynthesizedNeverEmptyPasses(t *testing.T) {
	r := agentloop.FinalReport{
		RootCause: agentloop.RootCause{
			Status:      agentloop.StatusUnresolved,
			Statement:   "Report generated from accumulated evidence after budget exhausted; 0 findings.",
			Confidence:  0.3,
			EvidenceIDs: []string{"ev-1"},
		},
		Hypotheses:       []agentloop.Hypothesis{},
		ProposedSolution: agentloop.ProposedSolution{Steps: []string{"Resume the investigation."}, Risk: "partial", VerificationPlan: []string{"Re-run."}},
		OpenQuestions:    []string{},
		Claims:           []agentloop.Claim{},
		DataCoverage:     agentloop.DataCoverage{Ratio: 0, Sources: []agentloop.DataCoverageSource{}},
	}
	if err := ValidateReport(mustJSON(t, r)); err != nil {
		t.Fatalf("never-empty syntetizovaný report mal prejsť: %v", err)
	}
}

// (2d) schéma toleruje dodatočné properties: report s verifier_verdict (requirement
// S10) ostáva validný (properties bez additionalProperties:false, draft 2020-12).
// Overuje, že pridanie nového reportového poľa nezlučuje JSON-Schema validáciu.
func TestValidateReport_AdditionalPropertiesTolerated(t *testing.T) {
	r := validReport()
	// Simuluj serializovaný report s verifier_verdict (omitempty → prítomný keď
	// loop verdikt niesol). Schéma ho nepozná, ale musí ho akceptovať.
	js := mustJSON(t, r)
	var doc map[string]any
	if err := json.Unmarshal(js, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	doc["verifier_verdict"] = "approved"
	ext, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("re-marshal s verifier_verdict: %v", err)
	}
	if err := ValidateReport(ext); err != nil {
		t.Fatalf("schéma má tolerovať dodatočnú property verifier_verdict: %v", err)
	}
}

// (2e) layers_conflict (requirement, AK-1/AK-2): schéma registruje
// boolean property, NIE required — report bez poľa (starý tvar) validuje aj
// naďalej; report s layers_conflict=true validuje a kľúč sa serializuje
// (omitempty: false sa neemituje).
func TestValidateReport_LayersConflictProperty(t *testing.T) {
	r := validReport()
	js := mustJSON(t, r)
	if strings.Contains(string(js), `"layers_conflict"`) {
		t.Fatal("zero LayersConflict sa nemá serializovať (omitempty)")
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report bez layers_conflict musí validovať (staré reporty): %v", err)
	}
	r.LayersConflict = true
	js2 := mustJSON(t, r)
	if !strings.Contains(string(js2), `"layers_conflict":true`) {
		t.Fatalf("report.json musí niesť layers_conflict=true: %s", js2)
	}
	if err := ValidateReport(js2); err != nil {
		t.Fatalf("report s layers_conflict=true musí validovať: %v", err)
	}
}

// (2f) data_limited + data_limited_sources (requirement, I2; v1.1 I9)
// schéma registruje boolean property + pole objektov {name, provenance}, NIE
// sú required (staré reporty bez kľúčov validujú ďalej). omitempty: false/nil
// sa neemituje (zero-diff); true+sources validuje a serializuje sa; "cite-only"
// (false + neprázdne sources) je od v1.1 len LEGACY tvar — nový kód ho už
// negeneruje (flag := len(sources)>0), ale staré uložené dokumenty tohto tvaru
// musia ďalej validovať a marshallovať sa tak ako sú.
func TestValidateReport_DataLimitedProperty(t *testing.T) {
	// (a) report bez involvementu → ani jeden kľúč (zero-diff).
	r := validReport()
	js := mustJSON(t, r)
	if strings.Contains(string(js), `"data_limited"`) {
		t.Fatalf("zero DataLimited nesmie emitovať kľúč data_limited/sources: %s", js)
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report bez data_limited musí validovať (staré reporty): %v", err)
	}

	// (b) true + sources → oba kľúče + validácia proti schéme.
	r2 := validReport()
	r2.DataLimited = true
	r2.DataLimitedSources = []agentloop.DataLimitedSource{
		{Name: "k8s_read", Provenance: agentloop.ProvenanceAttempt},
		{Name: "db_select", Provenance: agentloop.ProvenanceHeuristic},
	}
	js2 := mustJSON(t, r2)
	if !strings.Contains(string(js2), `"data_limited":true`) {
		t.Fatalf("report.json musí niesť data_limited=true: %s", js2)
	}
	if !strings.Contains(string(js2), `"data_limited_sources":[{"name":"k8s_read","provenance":"attempt"},`) {
		t.Fatalf("report.json musí niesť sources s provenance: %s", js2)
	}
	if err := ValidateReport(js2); err != nil {
		t.Fatalf("report s data_limited+sources musí validovať: %v", err)
	}

	// (c) LEGACY tolerancia: false + neprázdne sources — v1.1 generátor tento
	// tvar už negeneruje (flag := len(sources)>0), ale starý uložený report
	// musí ďalej validovať a marshallovať sa presne ako je (žiadne DTO/
	// render-side prepisovanie); emituje sa LEN kľúč sources.
	r3 := validReport()
	r3.DataLimitedSources = []agentloop.DataLimitedSource{
		{Name: "db_select", Provenance: agentloop.ProvenanceHeuristic},
	}
	js3 := mustJSON(t, r3)
	if strings.Contains(string(js3), `"data_limited":`) {
		t.Fatalf("DataLimited=false sa nesmie emitovať (len sources): %s", js3)
	}
	if !strings.Contains(string(js3), `"data_limited_sources"`) {
		t.Fatalf("legacy report musí emitovať kľúč data_limited_sources: %s", js3)
	}
	if err := ValidateReport(js3); err != nil {
		t.Fatalf("legacy tvar (false + sources) musí validovať: %v", err)
	}
}

// (3) data_coverage computed correctly from fake evidence rows (mix ok/error/skipped).
func TestComputeDataCoverage_MixedStatuses(t *testing.T) {
	sources := []agentloop.DataCoverageSource{
		{Tool: "loki_query", Status: "ok"},
		{Tool: "prom_query", Status: "ok"},
		{Tool: "db_select", Status: "error"},
		{Tool: "zabbix_api", Status: "skipped"},
	}
	got := ComputeDataCoverage(sources)
	if got.Ratio != 0.5 {
		t.Fatalf("ratio: want 0.5, got %v", got.Ratio)
	}
	if len(got.Sources) != 4 {
		t.Fatalf("sources: want 4 distinct, got %d", len(got.Sources))
	}
	// deterministické triedenie podľa tool.
	wantOrder := []string{"db_select", "loki_query", "prom_query", "zabbix_api"}
	for i, s := range got.Sources {
		if s.Tool != wantOrder[i] {
			t.Fatalf("sources[%d]: want %s, got %s", i, wantOrder[i], s.Tool)
		}
	}
}

// (3b) jeden pokus = jeden záznam (D2: dedup podľa tool už
// neplatí — pomer musí zodpovedať pokusom, inak prázdny beh vyzerá ako 1.0);
// prázdny vstup → ratio 0 + sources=[] (nie null).
func TestComputeDataCoverage_AttemptsAndEmpty(t *testing.T) {
	// rovnaký tool dvakrát = dva pokusy (ok + empty) → 1/2, nie 1/1.
	got := ComputeDataCoverage([]agentloop.DataCoverageSource{
		{Tool: "loki_query", Status: agentloop.CoverageStatusOK},
		{Tool: "loki_query", Status: agentloop.CoverageStatusEmpty},
	})
	if len(got.Sources) != 2 {
		t.Fatalf("pokusy: want 2 záznamy (ok + empty), got %+v", got.Sources)
	}
	// deterministické poradie (tool, status): empty < ok.
	if got.Sources[0].Status != agentloop.CoverageStatusEmpty || got.Sources[1].Status != agentloop.CoverageStatusOK {
		t.Fatalf("poradie pokusov: want [empty, ok], got %+v", got.Sources)
	}
	if got.Ratio != 0.5 {
		t.Fatalf("ratio: want 0.5, got %v", got.Ratio)
	}
	empty := ComputeDataCoverage(nil)
	if empty.Ratio != 0.0 || empty.Sources == nil || len(empty.Sources) != 0 {
		t.Fatalf("empty: want ratio 0 + empty non-nil sources, got %+v", empty)
	}
	// JSON prázdnych sources je [] nie null.
	b, _ := json.Marshal(empty)
	if !strings.Contains(string(b), `"sources":[]`) {
		t.Fatalf("empty sources sa majú serializovať ako []: %s", b)
	}
}

// AK-B (D2, note 7371) — prázdne a chybové evidences NIE sú `ok`
// ratio < 1.0, kým sa zo sources[] nedá overiť; 1.0 len keď sú všetky pokusy
// ok. Presne to je rozdiel voči pôvodnému správaniu (natvrdo `ok` + dedup
// podľa tool → 1.0 aj nad 112/240 prázdnymi evidencami).
func TestComputeDataCoverageEmptyAndErrorNotOK(t *testing.T) {
	mixed := ComputeDataCoverage([]agentloop.DataCoverageSource{
		{Tool: "loki_query", Status: agentloop.CoverageStatusOK},
		{Tool: "loki_query", Status: agentloop.CoverageStatusEmpty},
		{Tool: "prom_query", Status: agentloop.CoverageStatusError},
		{Tool: "zabbix_api", Status: agentloop.CoverageStatusOK},
	})
	if mixed.Ratio != 0.5 {
		t.Fatalf("ratio (2 ok zo 4 pokusov) = %v, chcem 0.5", mixed.Ratio)
	}
	if mixed.Ratio >= 1.0 {
		t.Fatalf("ratio s prázdnymi/chybovými pokusmi NESMIE byť 1.0 (dostal %v)", mixed.Ratio)
	}
	// Pomer je overiteľný zo sources[] (markdown vypisuje countOK/len).
	if okN, all := countOK(mixed.Sources), len(mixed.Sources); okN != 2 || all != 4 {
		t.Fatalf("sources: %d ok z %d, chcem 2 zo 4", okN, all)
	}
	allOK := ComputeDataCoverage([]agentloop.DataCoverageSource{
		{Tool: "loki_query", Status: agentloop.CoverageStatusOK},
		{Tool: "prom_query", Status: agentloop.CoverageStatusOK},
	})
	if allOK.Ratio != 1.0 {
		t.Fatalf("ratio pri všetkých ok = %v, chcem 1.0", allOK.Ratio)
	}
}

// (4) degraded flag sa prejaví v markdown baneri.
func TestGenerateMarkdown_DegradedBanner(t *testing.T) {
	r := validReport()
	r.Degraded = true
	md := GenerateMarkdown(r)
	if !strings.Contains(md, "DEGRADED VERIFICATION") {
		t.Fatal("degraded report musí obsahovať degraded banner")
	}
	if !strings.Contains(md, "# Investigative Report") {
		t.Fatal("markdown musí začínať hlavičkou reportu")
	}
}

// (5) markdown je vždy nenulový aj pre prázdny report (never-empty).
func TestGenerateMarkdown_NeverEmpty(t *testing.T) {
	md := GenerateMarkdown(agentloop.FinalReport{})
	if strings.TrimSpace(md) == "" {
		t.Fatal("markdown nesmie byť prázdny ani pre zero-value report")
	}
	if !strings.Contains(md, "# Investigative Report") {
		t.Fatal("markdown musí začínať hlavičkou reportu")
	}
}

// roundtrip: validný report → JSON → validácia → markdown → opäť štruktúra.
func TestReportRoundTrip(t *testing.T) {
	r := validReport()
	js := mustJSON(t, r)
	if err := ValidateReport(js); err != nil {
		t.Fatalf("roundtrip JSON invalid: %v", err)
	}
	md := GenerateMarkdown(r)
	// markdown odkazuje claim + evidence.
	if !strings.Contains(md, "5xx rástlo o 20 %") || !strings.Contains(md, "ev-1") {
		t.Fatal("markdown musí renderiť claim a jeho evidence_ids")
	}
	// JSON zachováva kľúč claims (F-403) aj evidence_excerpts-nezlučiteľný key.
	var round map[string]any
	if err := json.Unmarshal(js, &round); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	if _, ok := round["claims"]; !ok {
		t.Fatal("report.json musí obsahovať kľúč claims")
	}
	if _, ok := round["data_coverage"]; !ok {
		t.Fatal("report.json musí obsahovať kľúč data_coverage")
	}
	if _, ok := round["degraded"]; !ok {
		t.Fatal("report.json musí obsahovať kľúč degraded")
	}
}

// (6) verdict_reason: sekcia sa renderuje keď je pole nastavené
// (za Root Cause), chýba keď prázdne; report s verdict_reason validuje voči
// schéme (property zaregistrovaná, nie required; kľúč v JSON len keď neprázdny
// — omitempty).
func TestGenerateMarkdown_VerdictReason(t *testing.T) {
	r := validReport()
	r.VerdictReason = "quorum disagreement (classification=degraded): verifier reason: evidence insufficient"
	md := GenerateMarkdown(r)
	if !strings.Contains(md, "## Verdict Reason") || !strings.Contains(md, "evidence insufficient") {
		t.Fatal("report s VerdictReason musí renderovať sekciu ## Verdict Reason s obsahom")
	}
	iRC, iVR := strings.Index(md, "## Root Cause"), strings.Index(md, "## Verdict Reason")
	if iRC < 0 || iVR < 0 || iVR < iRC {
		t.Fatal("## Verdict Reason musí nasledovať za ## Root Cause")
	}
	js := mustJSON(t, r)
	if !strings.Contains(string(js), `"verdict_reason"`) {
		t.Fatal("report.json musí niesť kľúč verdict_reason")
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report s verdict_reason musí validovať voči schéme: %v", err)
	}
	// prázdny VerdictReason → žiadna sekcia, žiadny kľúč (omitempty).
	r2 := validReport()
	if strings.Contains(GenerateMarkdown(r2), "## Verdict Reason") {
		t.Fatal("prázdny VerdictReason nesmie emitovať sekciu")
	}
	if strings.Contains(string(mustJSON(t, r2)), `"verdict_reason"`) {
		t.Fatal("prázdny VerdictReason sa nemá serializovať (omitempty)")
	}
}

// (7) data_limited markdown note (S3): DataLimited=true → viditeľná
// poznámka + zoznam zdrojov (name + provenance); DataLimited=false → nič sa
// nerenderuje (ani s legacy neprázdnymi sources).
func TestGenerateMarkdown_DataLimitedNote(t *testing.T) {
	r := validReport()
	if strings.Contains(GenerateMarkdown(r), "DATA LIMITED") {
		t.Fatal("report bez DataLimited nesmie renderovať data-limited poznámku")
	}
	r.DataLimited = true
	r.DataLimitedSources = []agentloop.DataLimitedSource{
		{Name: "k8s_read", Provenance: agentloop.ProvenanceAttempt},
		{Name: "db_select", Provenance: agentloop.ProvenanceHeuristic},
	}
	md := GenerateMarkdown(r)
	if !strings.Contains(md, "DATA LIMITED") {
		t.Fatal("DataLimited=true musí renderovať viditeľnú poznámku")
	}
	if !strings.Contains(md, "restricted tool set") || !strings.Contains(md, "the conclusion is based on the available sources") {
		t.Fatalf("poznámka musí niesť anglické znenie: %s", md)
	}
	if !strings.Contains(md, "without `k8s_read`, `db_select`") {
		t.Fatalf("poznámka musí menovať nedostupné tooly: %s", md)
	}
	for _, want := range []string{"`k8s_read` — provenance: attempt", "`db_select` — provenance: heuristic"} {
		if !strings.Contains(md, want) {
			t.Fatalf("poznámka musí listovať zdroj %q: %s", want, md)
		}
	}
	// prázdne sources → poznámka ostáva, zoznam sa vynechá.
	r.DataLimitedSources = nil
	md2 := GenerateMarkdown(r)
	if !strings.Contains(md2, "DATA LIMITED") {
		t.Fatal("DataLimited=true bez sources musí stále renderovať poznámku")
	}
	if strings.Contains(md2, "provenance:") {
		t.Fatal("prázdne sources nesmie renderovať zoznam zdrojov")
	}
	// DataLimited=false s neprázdnymi (legacy) sources → žiadna poznámka.
	r2 := validReport()
	r2.DataLimitedSources = []agentloop.DataLimitedSource{{Name: "db_select", Provenance: agentloop.ProvenanceHeuristic}}
	if strings.Contains(GenerateMarkdown(r2), "DATA LIMITED") {
		t.Fatal("DataLimited=false nesmie renderovať poznámku")
	}
}

// TestValidateReport_RootCauseStatusEnum — Q8/#204 C10: report schema musí
// prijať UNPROVEN (≥2 survivori = cenný nález) a zároveň odmietnuť hodnotu
// mimo enumu (schema kontrakt ostáva uzavretý).
func TestValidateReport_RootCauseStatusEnum(t *testing.T) {
	rc := agentloop.RootCause{Status: agentloop.StatusUnproven, Statement: "Dve podložené hypotézy.", Confidence: 0.5, EvidenceIDs: []string{"ev-1"}}
	r := validReport()
	r.RootCause = rc
	if err := ValidateReport(mustJSON(t, r)); err != nil {
		t.Fatalf("UNPROVEN má byť validný: %v", err)
	}

	r.RootCause = agentloop.RootCause{Status: "MAYBE", Statement: "x"}
	if err := ValidateReport(mustJSON(t, r)); err == nil {
		t.Fatalf("neznámy status MAYBE má padnúť na enum")
	}
}

// TestValidateReport_UnverifiedClaimsProperty — A4 (review finding, D2): schéma
// registruje boolean property unverified_claims, NIE required — report bez
// poľa (starý tvar) validuje aj naďalej; report s true validuje a kľúč sa
// serializuje (omitempty: false sa neemituje).
func TestValidateReport_UnverifiedClaimsProperty(t *testing.T) {
	r := validReport()
	js := mustJSON(t, r)
	if strings.Contains(string(js), `"unverified_claims"`) {
		t.Fatal("zero UnverifiedClaims sa nemá serializovať (omitempty)")
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report bez unverified_claims musí validovať (staré reporty): %v", err)
	}
	r.UnverifiedClaims = true
	js2 := mustJSON(t, r)
	if !strings.Contains(string(js2), `"unverified_claims":true`) {
		t.Fatalf("report.json musí niesť unverified_claims=true: %s", js2)
	}
	if err := ValidateReport(js2); err != nil {
		t.Fatalf("report s unverified_claims=true musí validovať: %v", err)
	}
}

// TestValidateReport_CitationFailuresProperty — review finding S2
// F-402 N3, citation failures v report metadata): schéma registruje array
// property citation_failures, NIE required — report bez poľa (starý tvar)
// validuje aj naďalej; report so failures validuje a kľúč sa serializuje
// (omitempty: nil sa neemituje → byte-identický JSON pre bunky bez failures).
func TestValidateReport_CitationFailuresProperty(t *testing.T) {
	r := validReport()
	js := mustJSON(t, r)
	if strings.Contains(string(js), `"citation_failures"`) {
		t.Fatal("nil CitationFailures sa nemá serializovať (omitempty)")
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report bez citation_failures musí validovať (staré reporty): %v", err)
	}
	r.CitationFailures = []agentloop.VerifierCitationFailure{{
		ClaimIndex: 0, EvidenceID: "ev-1", Kind: "missing_quote", Quote: "q",
	}}
	js2 := mustJSON(t, r)
	if !strings.Contains(string(js2), `"citation_failures":[`) {
		t.Fatalf("report.json musí niesť citation_failures: %s", js2)
	}
	if err := ValidateReport(js2); err != nil {
		t.Fatalf("report s citation_failures musí validovať: %v", err)
	}
}

// TestProblemMeta_AllFieldsOrder — meta riadky problem sekcie v pôvodnom poradí
// (id, fingerprint, severity, first_seen, recurrence_count); nulová
// recurrence_count sa neemituje.
func TestProblemMeta_AllFieldsOrder(t *testing.T) {
	p := agentloop.Problem{
		ID:              "p-1",
		Fingerprint:     "fp-1",
		Severity:        "high",
		FirstSeen:       "2026-09-10T00:00:00Z",
		RecurrenceCount: 3,
	}
	got := problemMeta(p)
	want := []string{
		"id: p-1",
		"fingerprint: fp-1",
		"severity: high",
		"first_seen: 2026-09-10T00:00:00Z",
		"recurrence_count: 3",
	}
	if len(got) != len(want) {
		t.Fatalf("problemMeta = %v, chcem %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("problemMeta[%d] = %q, chcem %q", i, got[i], want[i])
		}
	}
	if meta := problemMeta(agentloop.Problem{}); len(meta) != 0 {
		t.Fatalf("prázdny Problem nemá mať meta riadky: %v", meta)
	}
}

// TestGenerateMarkdown_ProblemMetaAndTimeline — problem meta riadky + história
// s timeline sa renderujú (writeProblem/problemMeta/writeHistory vetvy).
func TestGenerateMarkdown_ProblemMetaAndTimeline(t *testing.T) {
	md := GenerateMarkdown(agentloop.FinalReport{
		Problem: agentloop.Problem{
			ID:              "p-1",
			Title:           "Litellm 5xx",
			Fingerprint:     "fp-1",
			Severity:        "high",
			FirstSeen:       "2026-09-10T00:00:00Z",
			RecurrenceCount: 2,
		},
		RootCause: agentloop.RootCause{Status: agentloop.StatusProven, Statement: "root cause"},
		History: agentloop.History{
			FirstSeen:         "2026-09-10T00:00:00Z",
			RecurrencePattern: "weekly",
			Timeline:          []string{"2026-09-10 incident", "2026-09-17 incident"},
		},
	})
	for _, want := range []string{
		"## Problem",
		"**Litellm 5xx**",
		"id: p-1  \n",
		"fingerprint: fp-1  \n",
		"severity: high  \n",
		"first_seen: 2026-09-10T00:00:00Z  \n",
		"recurrence_count: 2",
		"  - 2026-09-10 incident\n",
		"  - 2026-09-17 incident\n",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown neobsahuje %q:\n%s", want, md)
		}
	}
}

// TestGenerateMarkdown_HypothesisEliminationReason — elimination_reason sa
// renderuje za textom hypotézy (forenzná stopa downgradu).
func TestGenerateMarkdown_HypothesisEliminationReason(t *testing.T) {
	md := GenerateMarkdown(agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusEliminatedAll, Statement: "s"},
		Hypotheses: []agentloop.Hypothesis{{
			ID:                "H1",
			Text:              "hypothesis text",
			Status:            "ELIMINATED", // kanonický E-06 status (agentloop nemá exportovanú konštantu)
			EvidenceIDs:       []string{"ev-1"},
			EliminationReason: "phantom_evidence_ids",
		}},
	})
	if want := " — phantom_evidence_ids\n"; !strings.Contains(md, want) {
		t.Fatalf("markdown neobsahuje elimination reason %q:\n%s", want, md)
	}
}

// TestComputeDataCoverage_SkipsUnnamedTool — pokus bez mena nástroja nie je
// zdroj (preskočí sa skôr, než vstúpi do menovateľa).
func TestComputeDataCoverage_SkipsUnnamedTool(t *testing.T) {
	dc := ComputeDataCoverage([]agentloop.DataCoverageSource{
		{Tool: "", Status: agentloop.CoverageStatusOK},
		{Tool: "loki_query", Status: agentloop.CoverageStatusOK},
		{Tool: "prom_query", Status: agentloop.CoverageStatusEmpty},
	})
	if len(dc.Sources) != 2 {
		t.Fatalf("sources = %+v, chcem 2 (bez mena sa preskakuje)", dc.Sources)
	}
	if dc.Ratio != 0.5 {
		t.Fatalf("ratio = %v, chcem 0.5 (1 ok z 2 pokusov)", dc.Ratio)
	}
}

// TestValidateReport_DegradedKindProperty — review finding (#218 nález 8/D2): schéma
// registruje degraded_kind mimo required (staré reporty bez kľúča validujú,
// zero-diff serializácia) a report s bounded hodnotou validuje.
func TestValidateReport_DegradedKindProperty(t *testing.T) {
	legacy := validReport()
	if strings.Contains(string(mustJSON(t, legacy)), "degraded_kind") {
		t.Fatal("degraded_kind sa nesmie serializovať, keď je prázdny (omitempty)")
	}
	if err := ValidateReport(mustJSON(t, legacy)); err != nil {
		t.Fatalf("starý report bez degraded_kind musí validovať: %v", err)
	}
	r := validReport()
	r.Degraded = true
	r.DegradedKind = agentloop.DegradedKindVerifierDegraded
	js := mustJSON(t, r)
	if !strings.Contains(string(js), `"degraded_kind":"`+agentloop.DegradedKindVerifierDegraded+`"`) {
		t.Fatalf("report s degraded_kind sa neserializoval: %s", js)
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report s degraded_kind musí validovať: %v", err)
	}
}

// TestValidateReport_ConfidencePenaltyProperties — review finding (#218 nález 6/AK-6)
// schéma registruje confidence_adjusted/confidence_reason mimo required (staré
// reporty bez kľúčov validujú, zero-diff serializácia) a report s penalizáciou
// validuje.
func TestValidateReport_ConfidencePenaltyProperties(t *testing.T) {
	legacy := validReport()
	js := string(mustJSON(t, legacy))
	if strings.Contains(js, "confidence_adjusted") || strings.Contains(js, "confidence_reason") {
		t.Fatalf("penalty polia sa nesmú serializovať, keď sú prázdne (omitempty): %s", js)
	}
	if err := ValidateReport(mustJSON(t, legacy)); err != nil {
		t.Fatalf("starý report bez penalty polí musí validovať: %v", err)
	}
	r := validReport()
	r.ConfidenceAdjusted = true
	r.ConfidenceReason = "downgrade: quorum hard reject"
	penalizedJSON := mustJSON(t, r)
	if !strings.Contains(string(penalizedJSON), `"confidence_adjusted":true`) {
		t.Fatalf("report s confidence_adjusted sa neserializoval: %s", penalizedJSON)
	}
	if !strings.Contains(string(penalizedJSON), `"confidence_reason":"downgrade: quorum hard reject"`) {
		t.Fatalf("report s confidence_reason sa neserializoval: %s", penalizedJSON)
	}
	if err := ValidateReport(penalizedJSON); err != nil {
		t.Fatalf("report s penalty poľami musí validovať: %v", err)
	}
}

// TestValidateReport_ToolCallLedgerProperty — review finding (#218 nález 5/AK-5)
// schéma registruje tool_call_ledger mimo required (staré reporty bez kľúča
// validujú, zero-diff serializácia) a report s knihou validuje; nesprávny typ
// (string namiesto objektu) padne.
func TestValidateReport_ToolCallLedgerProperty(t *testing.T) {
	legacy := validReport()
	if strings.Contains(string(mustJSON(t, legacy)), "tool_call_ledger") {
		t.Fatal("tool_call_ledger sa nesmie serializovať, keď je nil (omitempty)")
	}
	if err := ValidateReport(mustJSON(t, legacy)); err != nil {
		t.Fatalf("starý report bez knihy musí validovať: %v", err)
	}
	r := validReport()
	r.ToolCallLedger = &agentloop.ToolCallLedger{
		BudgetTotal: 3, RealToolCalls: 2, SkippedCalls: 1,
		EvidenceRows: 2, SeedRows: 0, Difference: 0,
	}
	js := mustJSON(t, r)
	if !strings.Contains(string(js), `"tool_call_ledger":{"budget_total":3`) {
		t.Fatalf("report s knihou sa neserializoval: %s", js)
	}
	if err := ValidateReport(js); err != nil {
		t.Fatalf("report s knihou musí validovať: %v", err)
	}
	bad := []byte(`{"root_cause":{"status":"UNRESOLVED","statement":"x"},"degraded":false,"data_coverage":{"ratio":0,"sources":[]},"tool_call_ledger":"nie-objekt"}`)
	if err := ValidateReport(bad); err == nil {
		t.Fatal("tool_call_ledger ako string musí schému zhodiť (property type object)")
	}
}

// TestGenerateMarkdownPotentialRivals — review finding: rivals payload sa
// renderuje medzi Root Cause a Verdict Reason, a len keď je prítomný.
func TestGenerateMarkdownPotentialRivals(t *testing.T) {
	t.Parallel()
	rep := agentloop.FinalReport{
		RootCause: agentloop.RootCause{Status: agentloop.StatusPotentialCandidate, Statement: "kandidát", Confidence: 0.5},
		PotentialRivals: []agentloop.PotentialRival{
			{HypothesisID: "H2", MissingRole: agentloop.PotentialRivalMissingCounter,
				NextStep: agentloop.PotentialRivalNextStep(agentloop.PotentialRivalMissingCounter)},
		},
		VerdictReason: "potential candidate: single supported candidate with unrefuted rival(s) (reason=potential_candidate)",
	}
	md := GenerateMarkdown(rep)
	rc := strings.Index(md, "## Root Cause")
	pr := strings.Index(md, "## Potential Rivals")
	vr := strings.Index(md, "## Verdict Reason")
	if rc < 0 || pr < 0 || vr < 0 || rc >= pr || pr >= vr {
		t.Fatalf("poradie sekcií root=%d rivals=%d verdict=%d\n%s", rc, pr, vr, md)
	}
	if !strings.Contains(md, "missing counter: contrast evidence needed") {
		t.Fatalf("rivals payload chýba v markdown-e:\n%s", md)
	}
	// Bez payloadu sa sekcia NErenderuje (zero-diff starých reportov).
	plain := GenerateMarkdown(agentloop.FinalReport{RootCause: agentloop.RootCause{Status: agentloop.StatusUnproven, Statement: "x"}})
	if strings.Contains(plain, "## Potential Rivals") {
		t.Fatalf("sekcia sa nesmie renderovať bez rivals payloadu:\n%s", plain)
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (lint fix: TestGenerateMarkdownPotentialRivals — De Morgan rewrite podľa QF1001, sémantika identická)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
