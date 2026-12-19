// 2-model quorum verifier testy (requirement F-404/F-306
// §2.5:200). Čisto in-memory: fakeLLM (skriptované odpovede pre lead AJ
// verifier call), fakeFetcher (evidence excerpts), fakeSink. Deterministické.
//
// Spoločný setup: ModelChains vedie lead aj verify reťaz, aby chatWithSlot
// vrátil usedModel (producerModel/verifierModel) a aby runQuorumVerifier mal
// chainFor(RoleVerify) neprázdnu. Behy bez verify reťaze (existujúce loop_testy)
// ostávajú behavior-preserving — verifier sa NEvolá.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

// quorumChainConfig — lead na glm-5.3 (producent), verify reťaz podľa testu.
func quorumChainConfig(verify modelconfig.Chain) map[modelconfig.Role]modelconfig.Chain {
	return map[modelconfig.Role]modelconfig.Chain{
		modelconfig.RoleLead:   {"glm-5.3"},
		modelconfig.RoleVerify: verify,
	}
}

// testValidEvidenceID — kanonický UUID (36-znakový) používaný ako "zapísané"
// evidence_id v quorum fixture (L3: NU-4 valid-ID vyžaduje UUID
// formát; predtým stačil neprázdny string "ev-1"). Produkčné ID sú UUIDv7 z
// EvidenceRecorder, takže fixture zrkadlí reálny tvar (UUIDv7 prefix 0190...).
const testValidEvidenceID = "01900000-0000-7000-8000-000000000001"

// provenFinalReport — lead final_report PROVEN s claimom citujúcim
// testValidEvidenceID.
func provenFinalReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"Litellm 5xx je root cause","confidence":0.9,"evidence_ids":["`+testValidEvidenceID+`"]},"claims":[{"text":"5xx rástlo po nasadení","evidence_ids":["`+testValidEvidenceID+`"]}]}}`, 50, 50)
}

// verifierRejected — verifier odpoveď REJECTED (confabulácia).
func verifierRejected() LLMResponse {
	return resp(`{"verdict":"rejected","reason":"evidence insufficient: claim bez priamej citácie"}`, 40, 40)
}

// verifierApproved — verifier odpoveď APPROVED.
func verifierApproved() LLMResponse {
	return resp(`{"verdict":"approved","reason":"evidence priamo podporuje záver"}`, 40, 40)
}

// TestQuorumVerifier_CitedProvenDisagreementDegraded — AK-86-2 GOLDEN
// (predtým requirement "confabulovany PROVEN → UNRESOLVED"). Lead vyprodukuje PROVEN
// s claimom citujúcim ev-1 (validná citácia → citation gate prejde), nezávislý
// verifier (deepseek, mimo producer modelu) vráti REJECTED → po #86 sa nesúhlas
// NAD validnou citáciou NErejectuje: RootCause.Status zostáva PROVEN,
// VerifierVerdict == "degraded", Degraded == true (degradované kvórum + spor =
// review cesta per F-404). Hard-reject vetva (claims bez citácií) je pokrytá
// TestQuorumVerifier_DisagreementNoClaimsRejected.
func TestQuorumVerifier_CitedProvenDisagreementDegraded(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead turn (PROVEN, claim cituje ev-1)
		verifierRejected(),      // verifier call (REJECTED)
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:        llm,
		ToolRunner:       &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{},
		EvidenceFetcher:  &fakeFetcher{raw: []byte("raw evidence excerpt pre " + testValidEvidenceID)},
		ReportSink:       sink,
		ModelChains:      quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (verifier disagreement nie je chyba behu)", out.Err)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1 (final_report po verifieri)", sink.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (disagreement nad validnou citáciou → degraded, nie reject)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != verifierVerdictDegraded {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictDegraded)
	}
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (degradované kvórum, spor per F-404)")
	}
	// verifierModel nastavený z verifier callu; producent z lead turnu.
	if loop.producerModel != "glm-5.3" {
		t.Fatalf("producerModel=%q, čakám glm-5.3", loop.producerModel)
	}
	if loop.verifierModel != "mimo-2.6-flash" {
		t.Fatalf("verifierModel=%q, čakám mimo-2.6-flash (nezávislý model)", loop.verifierModel)
	}
	// lead turn + verifier call = 2 Complete.
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + verifier)", llm.calls)
	}
	// verifier prompt niesol statement + claim + excerpt.
	conts := allContents(llm.reqs)
	if !hasContent(conts, "INDEPENDENT VERIFICATION REQUEST") ||
		!hasContent(conts, "Litellm 5xx je root cause") ||
		!hasContent(conts, "5xx rástlo po nasadení") ||
		!hasContent(conts, "raw evidence excerpt pre "+testValidEvidenceID) {
		t.Fatalf("verifier prompt neobsahuje statement/claim/excerpt: %v", conts)
	}
}

// TestQuorumVerifier_Approved — verifier súhlas → PROVEN zachovaný, verdict
// "approved", degraded=false (quorum full).
func TestQuorumVerifier_Approved(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(),
		verifierApproved(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (verifier schválil)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictApproved)
	}
	if rep.Degraded {
		t.Fatalf("report.Degraded=true, čakám false (quorum full)")
	}
	// approved (zhoda) nie je downgrade → VerdictReason ostáva prázdny.
	if rep.VerdictReason != "" {
		t.Fatalf("VerdictReason=%q, čakám prázdny (approved = žiadny downgrade segment)", rep.VerdictReason)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + verifier)", llm.calls)
	}
}

// TestQuorumVerifier_CollisionSkipped — KAŽDÝ člen verify reťaze == producer
// model → verifier sa NEvolá (citation-gate-only, F-306): report degraded=true,
// verdict "" (NULL), PROVEN zostáva; LLM volaný len raz (lead turn).
// (#204 note 8341 item 3: skip len pri all-member kolízii.)
func TestQuorumVerifier_CollisionSkipped(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead turn; verifier by bol 2. Complete — NEpríde
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:   llm,
		ReportSink:  sink,
		ModelChains: quorumChainConfig(modelconfig.Chain{"glm-5.3", "glm-5.3"}), // všetci = producer
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (verifier preskočený pre kolíziu)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (kolízia → citation-gate-only, PROVEN zostáva)", rep.RootCause.Status)
	}
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (kolízia → degraded)")
	}
	if rep.DegradedKind != DegradedKindQuorumChainCollision {
		t.Fatalf("DegradedKind=%q, čakám %q (all-member kolízia)", rep.DegradedKind, DegradedKindQuorumChainCollision)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\" (NULL row pri skip)", rep.VerifierVerdict)
	}
}

// TestQuorumVerifier_SingleCollidingFallbackRunsVerifier — verify reťaz má teda
// kolidujúci FALLBACK člen (glm-5.3 = producer), primár je nezávislý → kolízia
// NIE je garantovaná, verifier sa volá na primári a kvórum beží (#204 note 8341
// item 3; predtým precheck skipol pri jedinom kolidujúcom člene).
func TestQuorumVerifier_SingleCollidingFallbackRunsVerifier(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead turn
		verifierApproved(),      // verifier call — MUSÍ prísť
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash", "glm-5.3"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + verifier — jeden fallback člen kvórum neskipne)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q (verifier bežal)", rep.VerifierVerdict, verifierVerdictApproved)
	}
	if rep.Degraded {
		t.Fatalf("report.Degraded=true, čakám false (kvórum bežalo, žiadna kolízia)")
	}
	if rep.DegradedKind == DegradedKindQuorumChainCollision {
		t.Fatalf("DegradedKind=%q, čakám žiadny collision kind (skip sa nesmel spustiť)", rep.DegradedKind)
	}
}

// TestQuorumVerifier_DefaultConfigRunsVerifier — end-to-end s §2.3b default
// reťazami (#204 note 8341 item 3): lead glm-5.3, verify mimo-2.6-flash →
// glm-5.3-flash. Default už neobsahuje lead primár → verifier sa volá, kvórum
// nie je degraded kolíziou.
func TestQuorumVerifier_DefaultConfigRunsVerifier(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead turn (glm-5.3)
		verifierApproved(),      // verifier call (mimo-2.6-flash)
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     modelconfig.Load(nil).Map(), // §2.3b defaulty (žiadny env)
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (default reťaz nesmie skipnúť verifier)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q (default verifier beží)", rep.VerifierVerdict, verifierVerdictApproved)
	}
	if rep.DegradedKind == DegradedKindQuorumChainCollision {
		t.Fatalf("DegradedKind=%q, čakám žiadny collision kind na default reťazi", rep.DegradedKind)
	}
}

// TestQuorumVerifier_VerifierTransportFailure — verifier transportná chyba
// (5xx/timeout simulovaný vyčerpaním fakeLLM queue) → verdict "", degraded=true,
// PROVEN zostáva (never-empty); žiadny repair resend (ONE call).
func TestQuorumVerifier_VerifierTransportFailure(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead turn; verifier call → "no more responses" err
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ReportSink:      sink,
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (transportná chyba verifiera nie je Err behu)", out.Err)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (infra zlyhanie → PROVEN zostáva)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\" (fake verdict zakázaný)", rep.VerifierVerdict)
	}
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (verifier zlyhal → degraded)")
	}
	// lead turn + verifier attempt = 2 requesty. calls zostáva 1 (fakeLLM
	// inkrementuje calls len pri úspechu; verifier call zlyhal → error cesta).
	if len(llm.reqs) != 2 {
		t.Fatalf("LLM reqs=%d, čakám 2 (lead + verifier attempt)", len(llm.reqs))
	}
}

// TestQuorumVerifier_BudgetOverflow — AccountTokens overflow po verifier odpovedi
// (token budget vyčerpaný) → rovnaká verifier-failed vetva: verdict "",
// degraded=true, PROVEN zostáva. TokenTotal nastavený tak, že lead turn prejde
// (100 tok) ale verifier (200 tok) už pretečie.
func TestQuorumVerifier_BudgetOverflow(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // 100 tok
		verifierApproved(),      // 200 tok — pretečie TokenTotal
	}}
	sink := &fakeSink{}
	limits := investigate.DefaultBudgetLimits()
	limits.TokenTotal = 150 // 100 (lead) prejde, +200 (verifier) už nie
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ReportSink:      sink,
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
		LimitsOverride:  limits,
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (budget overflow verifiera → never-empty, nie Err behu)", out.Err)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (budget overflow → PROVEN zostáva)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\"", rep.VerifierVerdict)
	}
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (budget overflow → degraded)")
	}
}

// TestQuorumVerifier_NonProvenSkipped — finálny report nie je PROVEN → verifier
// sa NEvolá (behavior-preserving); len 1 LLM call, verdict "", degraded false.
func TestQuorumVerifier_NonProvenSkipped(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"UNRESOLVED","statement":"nedostatok evidencie","confidence":0.3}}}`, 50, 50),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:   llm,
		ReportSink:  sink,
		ModelChains: quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (verifier preskočený pre non-PROVEN)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusUnresolved {
		t.Fatalf("RootCause.Status=%q, čakám UNRESOLVED", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\"", rep.VerifierVerdict)
	}
	if rep.Degraded {
		t.Fatalf("report.Degraded=true, čakám false (non-PROVEN → verifier skip)")
	}
}

// TestQuorumVerifier_NoVerifyChainBehaviorPreserving — žiadna verify reťaz
// (nil ModelChains, ako existujúce loop_testy) → verifier sa NEvolá; staré
// behavior-preserving testy ostávajú platné.
func TestQuorumVerifier_NoVerifyChainBehaviorPreserving(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:  llm,
		ReportSink: sink,
		// ModelChains nil → chainFor(RoleVerify) == nil → skip
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("LLM calls=%d, čakám 1 (žiaden verify chain → verifier skip)", llm.calls)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (nezmenené, žiadny verifier)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != "" {
		t.Fatalf("VerifierVerdict=%q, čakám \"\"", rep.VerifierVerdict)
	}
}

// --- unit testy helperov (in-package) ---

// TestBuildVerifierPrompt_CorroborationNorm (AK-86-1, L1
// review finding A5): prompt nesie normatívny blok o near-verbatim citácii ako
// platnej korelácii (hostnames/error codes/timestamps — produkčne validné).
// A5 (#204) starú vetu „Be strict … prefer rejected" ODSTRÁNIL: verifier už
// nie je kauzálny sudca, len citačný kontrolór (citation-only prompt).
// #146/L1 prompt hygiene: veta „context is seeded/golden-sourced …" bola z
// promptu ODSTRÁNENÁ; buildVerifierPrompt je jediný prompt pre všetky režimy
// (žiadny golden/CI variant neexistuje) → veta sa NESMIE objaviť.
func TestBuildVerifierPrompt_CorroborationNorm(t *testing.T) {
	p := buildVerifierPrompt()
	for _, want := range []string{
		"CORROBORATION NORM",
		"near-verbatim quoting of the stored",
		"valid corroboration when the evidence itself contains",
		"do NOT reject solely because",
		"Do not introduce new hypotheses",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("verifier prompt neobsahuje %q:\n%s", want, p)
		}
	}
	// #146/L1 + A5 (#204): produkčný prompt NESMIE niesť seeded/golden-sourced
	// vetu (phantom-claims pasca 117002c0) ani kauzálne sudcovské formulácie.
	for _, forbidden := range []string{"seeded", "golden-sourced", "do not require additional independent corroboration beyond it", "REFUTE or CONFIRM", "prefer rejected", "claims are not derivable"} {
		if strings.Contains(p, forbidden) {
			t.Fatalf("verifier prompt nesmie obsahovať %q (produkčný verifier je citation-only):\n%s", forbidden, p)
		}
	}
}

// TestQuorumVerifier_DisagreementDegraded (AK-86-2, matica b): lead
// PROVEN s claimom citujúcim ev-1, verifier NESÚHLASÍ → NEreject: status
// PROVEN zostáva, VerifierVerdict="degraded", Degraded=true (degradované
// kvórum + spor = review cesta per F-404), stopa vo WARN (cez log; tu
// overujeme report shape, green-run e2e asserts sú nedotknuté).
func TestQuorumVerifier_DisagreementDegraded(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		provenFinalReportResp(), // lead PROVEN, claim cituje ev-1
		verifierRejected(),      // verifier nesúhlasí
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:        llm,
		ToolRunner:       &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{},
		EvidenceFetcher:  &fakeFetcher{raw: []byte("raw evidence excerpt pre " + testValidEvidenceID)},
		ReportSink:       sink,
		ModelChains:      quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (disagreement nad validnou citáciou → degraded, nie reject)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != verifierVerdictDegraded {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictDegraded)
	}
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (degradované kvórum)")
	}
	// spor je surfaceovaný aj v report.VerdictReason (verifier reason
	// z odpovede + klasifikácia), nie len v WARN logu.
	if !strings.Contains(rep.VerdictReason, "quorum disagreement (classification=degraded)") ||
		!strings.Contains(rep.VerdictReason, "evidence insufficient: claim bez priamej citácie") {
		t.Fatalf("VerdictReason=%q, čakám quorum disagreement segment s verifier reason", rep.VerdictReason)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (lead + verifier)", llm.calls)
	}
	// verifier prompt niesol novú normu (AK-86-1 regresná ochrana na úrovni behu:
	// norma je v System prompte 2. requestu — verifier callu).
	if len(llm.reqs) != 2 || !strings.Contains(llm.reqs[1].System, "CORROBORATION NORM") {
		t.Fatalf("verifier System prompt bez corroboration normy: %v", llm.reqs)
	}
}

// TestQuorumVerifier_UnsupportedRejectionDegraded (A4 #204 bunka 3; pôvodne
// AK-86-2 matica c): lead PROVEN, verifier rejected BEZ citation_failures →
// objection bez vlastného evidence_id je podľa #205 P-2 "unsupported, not
// contradicted" → degraded (PROVEN zostáva, UnverifiedClaims=true), NIE hard
// reject. Hard reject je vyhradený pre unknown_evidence (AK-3).
func TestQuorumVerifier_UnsupportedRejectionDegraded(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		// PROVEN, žiadne claims → quorum feed excerpts empty → verifier reject.
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"tvrdím bez claimov","confidence":0.9,"evidence_ids":["ev-1"]},"claims":[]}}`, 50, 50),
		verifierRejected(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte("excerpt")},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (unsupported objection → degraded, nie reject)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != verifierVerdictDegraded {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictDegraded)
	}
	if !rep.Degraded {
		t.Fatalf("report.Degraded=false, čakám true (degradované kvórum)")
	}
	if !rep.UnverifiedClaims {
		t.Fatalf("report.UnverifiedClaims=false, čakám true (review cesta #208)")
	}
	// aj degraded vetva nesie klasifikáciu + verifier reason.
	if !strings.Contains(rep.VerdictReason, "quorum disagreement (classification=degraded)") ||
		!strings.Contains(rep.VerdictReason, "evidence insufficient: claim bez priamej citácie") {
		t.Fatalf("VerdictReason=%q, čakám quorum disagreement segment s verifier reason", rep.VerdictReason)
	}
}

// numberClaimReportResp — review finding: PROVEN report, ktorého claim tvrdí
// timestamp, ktorý v quote NIE JE (quote cituje len "Socket timeout after 2
// attempt(s)") — presne tvar z issue (W4 report).
func numberClaimReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"Socket timeout na hoste X","confidence":0.9,"evidence_ids":["`+testValidEvidenceID+`"]},"claims":[{"text":"Socket timeout after 2 attempt(s) na 2026-11-07T10:10:02.128Z","evidence_ids":["`+testValidEvidenceID+`"],"quoted_evidence":["Socket timeout after 2 attempt(s)"]}]}}`, 50, 50)
}

// verifierNumberNotInQuote — verifier failure kind number_not_in_quote pre
// claim 0 (timestamp nie je v quote ani v (orezanom) excerpte).
func verifierNumberNotInQuote() LLMResponse {
	return resp(`{"verdict":"rejected","reason":"Claim 0 asserts timestamp 2026-11-07T10:10:02.128Z, which appears in neither its quote nor the provided evidence excerpt","citation_failures":[{"claim_index":0,"evidence_id":"`+testValidEvidenceID+`","kind":"number_not_in_quote","quote":"Socket timeout after 2 attempt(s)"}]}`, 40, 40)
}

// TestQuorumVerifier_NumberInFullTextDemotedToCaveat — review finding S3
// (Zadanie 1+2, AK-1/AK-2): číslo, ktoré je v PLNOM texte dokazu (fakeFetcher
// raw), nesmie skončiť ako degradačné zlyhanie. Verdikt ostáva PROVEN, kvórum
// je plné (approved), CitationFailures sa NEzrkadlia a záznam ide do caveats[].
func TestQuorumVerifier_NumberInFullTextDemotedToCaveat(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		numberClaimReportResp(),    // lead turn (PROVEN)
		verifierNumberNotInQuote(), // verifier: FP number_not_in_quote
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:  llm,
		ReportSink: sink,
		// Plný text dokazu OBSAHUJE timestamp aj "2" → deterministický recheck
		// demotuje failure; orezaný excerpt ho obsahovať nemusí.
		EvidenceFetcher: &fakeFetcher{raw: []byte(`{"text":"2026-11-07T10:10:02.000Z Socket timeout after 2 attempt(s) ... 2026-11-07T10:10:02.128Z"}`)},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (demotovaný number failure nie je chyba behu)", out.Err)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven {
		t.Fatalf("RootCause.Status=%q, čakám PROVEN (číslo je v plnom texte dokazu)", rep.RootCause.Status)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q (demoted-only failures = plné kvórum)", rep.VerifierVerdict, verifierVerdictApproved)
	}
	if rep.Degraded {
		t.Fatalf("report.Degraded=true, čakám false (žiadne zvyšné citation failures)")
	}
	if rep.UnverifiedClaims {
		t.Fatalf("report.UnverifiedClaims=true, čakám false (slabý caveat nie je review bunka)")
	}
	if len(rep.CitationFailures) != 0 {
		t.Fatalf("CitationFailures=%+v, čakám prázdne (demotované failure sa nezrkadlí)", rep.CitationFailures)
	}
	if len(rep.Caveats) != 1 || !strings.Contains(rep.Caveats[0], "number_not_in_quote") {
		t.Fatalf("Caveats=%v, čakám jeden number_not_in_quote caveat", rep.Caveats)
	}
}

// TestQuorumVerifier_NumberNotInFullTextStaysDegraded — review finding negatívna
// strana: číslo, ktoré v plnom texte dokazu NIE JE, ostáva skutočným
// number_not_in_quote zlyhaním → bunka (4) (degraded + CitationFailures).
func TestQuorumVerifier_NumberNotInFullTextStaysDegraded(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		numberClaimReportResp(),
		verifierNumberNotInQuote(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte(`{"text":"Socket timeout after 2 attempt(s), ine timestampy 05:13:30"}`)},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	rep := sink.reports[0]
	if rep.VerifierVerdict != verifierVerdictDegraded {
		t.Fatalf("VerifierVerdict=%q, čakám %q (číslo chýba v plnom texte → degraded)", rep.VerifierVerdict, verifierVerdictDegraded)
	}
	if !rep.Degraded || !rep.UnverifiedClaims {
		t.Fatalf("Degraded=%v UnverifiedClaims=%v, čakám oba true", rep.Degraded, rep.UnverifiedClaims)
	}
	if len(rep.CitationFailures) != 1 {
		t.Fatalf("CitationFailures=%+v, čakám 1 (failure nebol demotovaný)", rep.CitationFailures)
	}
	// review finding (Zadanie 4): poznámka bunky (4) patrí do caveats[], verdict_reason
	// sa nepíše — PROVEN dôvod doplní až sink a nesmie sa prepísať.
	if rep.VerdictReason != "" {
		t.Fatalf("VerdictReason=%q, čakám prázdny (bunka 4 nepíše verdict_reason)", rep.VerdictReason)
	}
	if len(rep.Caveats) != 1 || !strings.Contains(rep.Caveats[0], "quorum disagreement (classification=degraded)") {
		t.Fatalf("Caveats=%v, čakám quorum-degraded caveat", rep.Caveats)
	}
}

// TestVerifierNumbersInText — review finding: deterministický číselný tokenizer
// (timestamp drží pokope, separátor bez číslice za ním token ukončí, duplicity
// sa zlučujú, poradie prvých výskytov).
func TestVerifierNumbersInText(t *testing.T) {
	cases := []struct {
		text string
		want []string
	}{
		{"Socket timeout after 2 attempt(s) na 2026-11-07T10:10:02.128Z", []string{"2", "2026-11-07", "10:10:02.128Z"}},
		{"05:13:30, 04:58:45", []string{"05:13:30", "04:58:45"}},
		{"bez čísel", nil},
		{"5xx a 5xx", []string{"5"}},
		{"verzia 1.2.3.", []string{"1.2.3"}},
	}
	for _, tc := range cases {
		got := verifierNumbersInText(tc.text)
		if len(got) != len(tc.want) {
			t.Fatalf("verifierNumbersInText(%q)=%v, čakám %v", tc.text, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("verifierNumbersInText(%q)=%v, čakám %v", tc.text, got, tc.want)
			}
		}
	}
}

// bigNumberEvidenceHead — review finding Z-feed: dôkaz, ktorého číslo je na ZAČIATKU
// (tail-keep ho oreže) a zvyšok je bez číslic (~10 kB > verifierExcerptMax).
func bigNumberEvidenceHead() []byte {
	return []byte("2026-11-07T10:10:02.128Z Socket timeout after 2 attempt(s)\n" +
		strings.Repeat("podporny riadok bez cislic\n", 400))
}

// TestQuorumVerifier_TruncatedExcerptCarriesAssertedNumberLine — review finding S4
// (Zadanie 3, AK-2): keď je excerpt orezaný a číslo claimu v ňom chýba, feed
// MUSÍ niesť riadok surového dokazu s tým číslom — verifier potom nemá dôvod
// tvrdiť "appears in neither".
func TestQuorumVerifier_TruncatedExcerptCarriesAssertedNumberLine(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		numberClaimReportResp(),
		verifierNumberNotInQuote(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: bigNumberEvidenceHead()},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(llm.reqs) != 2 {
		t.Fatalf("LLM reqs=%d, čakám 2 (lead + verifier)", len(llm.reqs))
	}
	feed := llm.reqs[1].Messages[0].Content
	if !strings.Contains(feed, `"truncated": true`) {
		t.Fatalf("excerpt nemá príznak orezania (test nemá čo dokázať): %s", feed)
	}
	if !strings.Contains(feed, verifierFeedNumberLinesLabel) ||
		!strings.Contains(feed, "2026-11-07T10:10:02.128Z") {
		t.Fatalf("feed neobsahuje doplnený riadok s číslom claimu:\n%s", feed)
	}
	// Doplnený riadok rieši false positive už na strane verifiera; demotion
	// (S3) je navyše safety net nad plným textom.
	if sink.reports[0].Degraded {
		t.Fatalf("report.Degraded=true, čakám false (feed + plný text číslo obsahujú)")
	}
}

// TestQuorumVerifier_LargeEvidenceNumberAtEndNoDegraded — review finding AK-3
// verbatim: >=200-riadkový dôkaz s číslom na konci → žiadny degraded. Verifier
// v teste hlasuje FP number_not_in_quote (najhorší prípad), engine ho nesmie
// preniesť do degraded stavu.
func TestQuorumVerifier_LargeEvidenceNumberAtEndNoDegraded(t *testing.T) {
	evidence := strings.Repeat("podporny riadok bez cislic\n", 199) +
		"2026-11-07T10:10:02.128Z Socket timeout after 2 attempt(s)\n"
	if lines := strings.Count(evidence, "\n"); lines < 200 {
		t.Fatalf("fixture má %d riadkov, AK žiada >=200", lines)
	}
	llm := &fakeLLM{responses: []LLMResponse{
		numberClaimReportResp(),
		verifierNumberNotInQuote(),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient:       llm,
		ReportSink:      sink,
		EvidenceFetcher: &fakeFetcher{raw: []byte(evidence)},
		ModelChains:     quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	feed := llm.reqs[1].Messages[0].Content
	if !strings.Contains(feed, "2026-11-07T10:10:02.128Z") {
		t.Fatalf("feed neobsahuje číslo z konca dôkazu:\n%s", feed)
	}
	rep := sink.reports[0]
	if rep.RootCause.Status != StatusProven || rep.Degraded {
		t.Fatalf("status=%q degraded=%v, čakám PROVEN bez degraded (AK-3)", rep.RootCause.Status, rep.Degraded)
	}
	if rep.VerifierVerdict != verifierVerdictApproved {
		t.Fatalf("VerifierVerdict=%q, čakám %q", rep.VerifierVerdict, verifierVerdictApproved)
	}
	if len(rep.Caveats) == 0 || !strings.Contains(rep.Caveats[0], "number_not_in_quote") {
		t.Fatalf("Caveats=%v, čakám number_not_in_quote caveat", rep.Caveats)
	}
}

// TestNumberLineBlock — review finding: doplnok sa emituje LEN pre číslo, ktoré
// v excерpte chýba; číslo prítomné v excерpte ani číslo chýbajúce v dokaze
// doplnok nevytvorí.
func TestNumberLineBlock(t *testing.T) {
	full := "hlava\nb 42 riadok\nchvost"
	if got := numberLineBlock(full, "chvost", []string{"42"}); !strings.Contains(got, "- 42: b 42 riadok") {
		t.Fatalf("block=%q, čakám riadok s číslom 42", got)
	}
	if got := numberLineBlock(full, "b 42 riadok", []string{"42"}); got != "" {
		t.Fatalf("block=%q, čakané prázdne (číslo je v excерpte)", got)
	}
	if got := numberLineBlock(full, "chvost", []string{"999"}); got != "" {
		t.Fatalf("block=%q, čakané prázdne (číslo nie je v dokaze)", got)
	}
}

// TestVerifierReportNumbers — review finding: čísla claimov v poradí prvých
// výskytov, dedup, strop tokenov.
func TestVerifierReportNumbers(t *testing.T) {
	rep := FinalReport{Claims: []Claim{
		{Text: "timeout 2x na 10:10:02.128Z"},
		{Text: "2x a 10:10:02.128Z"},
	}}
	got := verifierReportNumbers(&rep)
	want := []string{"2", "10:10:02.128Z"}
	if len(got) != len(want) {
		t.Fatalf("verifierReportNumbers=%v, čakám %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("verifierReportNumbers=%v, čakám %v", got, want)
		}
	}
}

// fakeVerdictRecorder — capture RecordVerdict volania (requirement #53: metrický
// seam kvórum verdiktov).
type fakeVerdictRecorder struct{ verdicts []string }

func (f *fakeVerdictRecorder) RecordVerdict(_ context.Context, verdict string) {
	f.verdicts = append(f.verdicts, verdict)
}

// TestQuorumVerifier_VerdictRecorder (requirement #53, D1): každý reálny kvórum
// verdikt (approved/degraded/rejected) vyprodukuje PRÁVE JEDNO RecordVerdict
// volanie s očakávaným reťazcom; NULL row (parse-fail, verdict "") by sa
// nezaznamenala (tu nepokryté — tie končia verifierFailed bez verdiktu).
// A4 (#204): "rejected" label už nesie IBA hard-reject bunka (unknown_evidence).
func TestQuorumVerifier_VerdictRecorder(t *testing.T) {
	cases := []struct {
		name      string
		responses []LLMResponse
		want      string
	}{
		{"approved", []LLMResponse{provenFinalReportResp(), verifierApproved()}, verifierVerdictApproved},
		{"degraded", []LLMResponse{provenFinalReportResp(), verifierRejected()}, verifierVerdictDegraded},
		{"rejected", []LLMResponse{provenFinalReportResp(), verifierUnknownEvidence()}, verifierVerdictRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &fakeVerdictRecorder{}
			sink := &fakeSink{}
			loop := NewAgentLoop(Config{
				LLMClient:               &fakeLLM{responses: tc.responses},
				ToolRunner:              &fakeToolRunner{},
				EvidenceRecorder:        &fakeRecorder{},
				EvidenceFetcher:         &fakeFetcher{raw: []byte("raw evidence excerpt pre " + testValidEvidenceID)},
				ReportSink:              sink,
				ModelChains:             quorumChainConfig(modelconfig.Chain{"mimo-2.6-flash"}),
				VerifierVerdictRecorder: rec,
			})
			out := loop.Run(context.Background(), baseInput())
			if out.Err != nil {
				t.Fatalf("Err=%v, čakám nil (verdict record nie je chyba behu)", out.Err)
			}
			if len(rec.verdicts) != 1 {
				t.Fatalf("RecordVerdict volaní=%d, čakám práve 1 (jeden verdikt na beh), got %v", len(rec.verdicts), rec.verdicts)
			}
			if rec.verdicts[0] != tc.want {
				t.Fatalf("verdict=%q, čakám %q", rec.verdicts[0], tc.want)
			}
		})
	}
}

// --- unit testy helperov (in-package) ---

func TestParseVerifierVerdict(t *testing.T) {
	cases := []struct {
		name         string
		content      string
		wantVerdict  string
		wantReason   string
		wantFailPath bool // verdict "" → caller ide verifier-failed
	}{
		{"approved", `{"verdict":"approved","reason":"ok"}`, verifierVerdictApproved, "ok", false},
		{"rejected", `{"verdict":"rejected","reason":"slabé citácie"}`, verifierVerdictRejected, "slabé citácie", false},
		{"no verdict", `{"reason":"x"}`, "", "x", true},
		{"unknown verdict", `{"verdict":"maybe"}`, "maybe", "", true},
		{"not json", `{bad`, "", "", true},
		{"whitespace", "  " + `{"verdict":"approved","reason":"ok"}` + "  ", verifierVerdictApproved, "ok", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := parseVerifierVerdict(tc.content)
			if p.Verdict != tc.wantVerdict || p.Reason != tc.wantReason {
				t.Fatalf("parse(%q) = (%q,%q), čakám (%q,%q)", tc.content, p.Verdict, p.Reason, tc.wantVerdict, tc.wantReason)
			}
			if len(p.CitationFailures) != 0 {
				t.Fatalf("legacy odpoveď nesmie mať citation_failures: %+v", p.CitationFailures)
			}
		})
	}
}

func TestTruncateChars(t *testing.T) {
	s := "abcdefghij"
	if got := truncateChars(s, 5); got != "abcde... [excerpt truncated]" {
		t.Fatalf("truncateChars=%q", got)
	}
	if got := truncateChars(s, 20); got != s {
		t.Fatalf("krátky reťazec zmenený: %q", got)
	}
	if got := truncateChars(s, 0); got != s {
		t.Fatalf("maxChars=0 mal vrátiť vstup: %q", got)
	}
	// multi-byte run (Slovak): orezanie nerozbije znak.
	mb := "žeň"
	if got := truncateChars(mb+"extra", 3); got != "žeň... [excerpt truncated]" {
		t.Fatalf("multi-byte truncate=%q", got)
	}
}

func TestVerifierEvidenceIDs(t *testing.T) {
	rep := FinalReport{
		RootCause: RootCause{EvidenceIDs: []string{"ev-3", "ev-1"}},
		Claims: []Claim{
			{Text: "c1", EvidenceIDs: []string{"ev-1", "ev-2"}},
			{Text: "c2", EvidenceIDs: []string{"ev-2"}, DerivedFrom: []string{"ev-4"}},
		},
	}
	got := verifierEvidenceIDs(&rep)
	// review finding (#235 AK-1): priorita root_cause → derived_from → legacy claims
	// unique, poradie prvých výskytov.
	want := []string{"ev-3", "ev-1", "ev-4", "ev-2"}
	if len(got) != len(want) {
		t.Fatalf("len=%d, čakám %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got=%v want=%v", got, want)
		}
	}
}

func TestChainAllModels(t *testing.T) {
	cases := []struct {
		name  string
		chain modelconfig.Chain
		model string
		want  bool
	}{
		{"všetci členovia po trime", modelconfig.Chain{" glm-5.3 ", "glm-5.3"}, "glm-5.3", true},
		{"jeden nekolízny člen", modelconfig.Chain{"mimo-2.6-flash", "glm-5.3"}, "glm-5.3", false},
		{"prázdna reťaz", modelconfig.Chain{}, "glm-5.3", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := chainAllModels(tc.chain, tc.model); got != tc.want {
				t.Fatalf("chainAllModels(%v, %q)=%v, čakám %v", tc.chain, tc.model, got, tc.want)
			}
		})
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: all-member skip test, single-colliding-fallback runs test, default-config e2e test, TestChainAllModels)
// Generated/modified by AI Ornith Agent v1.0, used model gti-litellm/ornith-1.0
