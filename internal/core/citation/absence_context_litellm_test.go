package citation

// review finding — litellm hedge notice + per-resource doména + exact-token
// kotva.
//
// Defekt (adversariálna verifikácia #236/#237): rodinná doména `litellm`
// (family OR hard-coded anchor "litellm") znamenala, že POZITÍVNY health riadok
// aktivoval doménu aj pre absenciu v logoch/metrics. Hedge notice („no DB
// backend", „cold counters", „metrics disabled") tak klasifikoval
// falsifies_existence → podložil elimináciu, hoci text SÁM hovorí, že doména je
// nepozorovateľná.
//
// Testy pinujú obe strany: hedge notice nikdy nie je protidôkaz (AC-1), ale
// skutočne konkluzívna absencia (bez hedge, aktívny logs stream) ním ostáva
// (AC-2) — konzervatívna oprava nesmie prestreliť opačným smerom.

import (
	"fmt"
	"testing"
)

// er57HealthRaw — reálny pozitívny litellm health riadok (obsah, nie absence).
const er57HealthRaw = `{"data":[{"model":"glm-5.3-flash","status":"healthy","api_base":"https://a.example/v1"}]}`

// er57MetricsRaw — reálny pozitívny litellm metrics riadok (obsah).
const er57MetricsRaw = `litellm_requests_total{model="glm-5.3-flash"} 42`

// er57LogsRaw — reálny pozitívny litellm logs riadok (obsah).
const er57LogsRaw = `{"request_id":"req-A","model":"glm-5.3-flash","status":"success","latency_ms":812}`

// er57HedgeNotices — tri kanonické hedge notice tvary (logs, deployment
// no-match s filter echo suffixom, deployment cold counters).
var er57HedgeNotices = []struct {
	name     string
	resource string
	text     string
}{
	{"logs_empty_no_db_backend", absenceLiteLLMLogsResource, AbsenceLiteLLMLogsEmpty},
	{"deployment_no_match", "deployment_health", AbsenceLiteLLMDeploymentNoMatch + " (api_base=https://a.example/v1, model=glm-5.3-flash)"},
	{"deployment_cold_counters", "deployment_health", AbsenceLiteLLMDeploymentCold},
}

// absenceLiteLLMLogsResource — hodnota resource argumentu pre logs.
const absenceLiteLLMLogsResource = "logs"

// er57AbsenceEnvelope — kanonická citovateľná prázdna obálka.
func er57AbsenceEnvelope(text string) []byte {
	return []byte(fmt.Sprintf(`{"text":%q,"empty":true}`, text))
}

// er57PositiveIndex — pozitívne dôkazy inej resource tej istej rodiny
// (health + metrics): doménu LOGS ani deployment_health neaktivujú.
func er57PositiveIndex() AbsenceEvidenceIndex {
	return NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "litellm_api", Query: `{"limit":100,"resource":"health"}`, Raw: []byte(er57HealthRaw)},
		{Tool: "litellm_api", Query: `{"limit":100,"resource":"metrics"}`, Raw: []byte(er57MetricsRaw)},
	})
}

// TestLiteLLMHedgeNoticeNotConclusive — AC-1: každý z troch hedge notice
// tvarov + pozitívny health riadok → kontext NEAKTIVUJE doménu resource
// (per-resource) a klasifikácia je partial s reason markerom — taká absencia
// nepodloží elimináciu.
func TestLiteLLMHedgeNoticeNotConclusive(t *testing.T) {
	ix := er57PositiveIndex()
	for _, tc := range er57HedgeNotices {
		t.Run(tc.name, func(t *testing.T) {
			raw := er57AbsenceEnvelope(tc.text)
			query := fmt.Sprintf(`{"limit":50,"resource":%q}`, tc.resource)
			ctx := BuildAbsenceContext(raw, "litellm_api", query, "litellm application logs contain the error signature", ix)
			if ctx.DomainActive {
				t.Fatalf("DomainActive=true — pozitívny health/metrics riadok nesmie aktivovať doménu resource %q (per-resource)", tc.resource)
			}
			if ctx.EntityExists {
				t.Fatal("EntityExists=true — hedge notice nedeklaruje pozorovaný podmet")
			}
			kind, reason := ClassifyAbsence(raw, ctx)
			if kind != AbsencePartial || reason != absenceReasonDomainHedge {
				t.Fatalf("kind=%q reason=%q, čakám %q/%q", kind, reason, AbsencePartial, absenceReasonDomainHedge)
			}
			if IsConclusiveAbsenceKind(kind) {
				t.Fatalf("kind=%q je konkluzívna — hedge notice nesmie podložiť elimináciu", kind)
			}
		})
	}
}

// TestLiteLLMHedgeNoticeWinsOverActiveDomain — hedge notice + pozitívny riadok
// TOHO ISTÉHO resource: doména je pozorovaná, ale text sám deklaruje
// nepozorovateľnosť (prázdne okno / bez DB backendu) → stále partial.
func TestLiteLLMHedgeNoticeWinsOverActiveDomain(t *testing.T) {
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "litellm_api", Query: `{"limit":100,"resource":"logs"}`, Raw: []byte(er57LogsRaw)},
	})
	raw := er57AbsenceEnvelope(AbsenceLiteLLMLogsEmpty)
	ctx := BuildAbsenceContext(raw, "litellm_api", `{"limit":50,"resource":"logs"}`, "litellm proxy logs contain the error signature", ix)
	if !ctx.DomainActive || !ctx.EntityExists {
		t.Fatalf("kontext má mať aktívnu logs doménu (pozitívny logs riadok): %+v", ctx)
	}
	if kind, reason := ClassifyAbsence(raw, ctx); kind != AbsencePartial || reason != absenceReasonDomainHedge {
		t.Fatalf("kind=%q reason=%q, čakám %q/%q (hedge vyhráva nad aktívnou doménou)", kind, reason, AbsencePartial, absenceReasonDomainHedge)
	}
}

// TestLiteLLMConclusiveAbsenceActiveLogsStream — AC-2 (zachované správanie):
// reálne prázdny logs výsledok BEZ hedge frázy pri aktívnom logs streame je
// konkluzívna absencia (falsifies_existence).
func TestLiteLLMConclusiveAbsenceActiveLogsStream(t *testing.T) {
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "litellm_api", Query: `{"limit":100,"resource":"logs"}`, Raw: []byte(er57LogsRaw)},
		{Tool: "litellm_api", Query: `{"limit":100,"resource":"health"}`, Raw: []byte(er57HealthRaw)},
	})
	raw := er57AbsenceEnvelope(
		`0 entries for litellm proxy request logs in from 2026-10-21T14:15:00Z to 2026-10-21T17:55:00Z`)
	ctx := BuildAbsenceContext(raw, "litellm_api", `{"limit":50,"resource":"logs"}`, "litellm proxy logs contain the error signature", ix)
	if !ctx.DomainActive || !ctx.EntityExists {
		t.Fatalf("aktívny logs stream musí aktivovať logs doménu: %+v", ctx)
	}
	if !ctx.WindowCovers {
		t.Fatal("echo okna v texte → WindowCovers true")
	}
	kind, reason := ClassifyAbsence(raw, ctx)
	if kind != AbsenceFalsifiesExistence || reason != absenceReasonExistenceObserved {
		t.Fatalf("kind=%q reason=%q, čakám %q/%q", kind, reason, AbsenceFalsifiesExistence, absenceReasonExistenceObserved)
	}
	if !IsConclusiveAbsenceKind(kind) {
		t.Fatal("konkluzívna litellm absencia musí podložiť elimináciu (AC-2)")
	}
}

// TestAnchorActiveExactTokenMatch — AC-3: kotva je EXACT-TOKEN — cudzí subjekt
// s rovnakým prefixom („payments-billing") nesmie aktivovať doménu pre
// „payments"; podčiarknikové mená (prefix metriky, tool meno) ostávajú tokeny.
func TestAnchorActiveExactTokenMatch(t *testing.T) {
	ix := NewAbsenceEvidenceIndex([]AbsenceEvidenceRow{
		{Tool: "loki_query", Query: `{app="payments-billing"}`, Raw: []byte(er57LogsRaw)},
		{Tool: "prom_query", Query: `sum(rate(minio_s3_requests_errors_total[5m])) by (api)`, Raw: []byte(er57MetricsRaw)},
	})
	cases := []struct {
		anchor string
		want   bool
		why    string
	}{
		{"payments", false, "cudzí subjekt payments-billing nesmie aktivovať payments"},
		{"billing", false, "token nesmie byť viditeľný ako substring za pomlčkou"},
		{"payments-billing", true, "presný token cudzieho subjektu sa nájde"},
		{"PAYMENTS-BILLING", true, "match je case-insensitive"},
		{"minio", true, "prefix metriky pred podčiarknikom je token"},
		{"mini", false, "prefix tokenu nie je token"},
		{"", false, "prázdna kotva nikdy nie je aktívna"},
	}
	for _, c := range cases {
		if got := ix.AnchorActive(c.anchor); got != c.want {
			t.Fatalf("AnchorActive(%q)=%v, čakám %v (%s)", c.anchor, got, c.want, c.why)
		}
	}
}

// TestAbsenceDomainKeyPerResource — kľúč domény: litellm je per-resource,
// ostatné rodiny ostávajú rodinové (zachované správanie).
func TestAbsenceDomainKeyPerResource(t *testing.T) {
	cases := []struct{ tool, query, want string }{
		{"litellm_api", `{"resource":"logs"}`, "litellm:logs"},
		{"litellm_api", `{"resource":"health","limit":1}`, "litellm:health"},
		{"litellm_api", `{"limit":50}`, "litellm:"},
		{"prom_query", `up{pod="api-1"}`, absenceFamilyProm},
		{"loki_query", `{app="x"}`, absenceFamilyLoki},
	}
	for _, c := range cases {
		if got := absenceDomainKey(c.tool, c.query); got != c.want {
			t.Fatalf("absenceDomainKey(%q,%q)=%q, čakám %q", c.tool, c.query, got, c.want)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
