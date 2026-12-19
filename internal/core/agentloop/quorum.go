// 2-model quorum verifier (requirement F-404/F-306, §2.5
// §200). Volané Z dispatchAction (ActionFinalReport) MEDZI assembleFinalReport
// a saveReport: assemble → verifier-adjust (statement zostáva; len status
// downgrade pri zamietnutí + degraded/verdict metadáta) → save.
//
// Účel: po lead final_report so statusom PROVEN spustiť druhý, nezávislý model
// (mimo-2.6-flash = modelconfig.RoleVerify reťaz, mini-cap 30K, 1 call) s
// úlohou overiť IBA CITÁCIE — či fakty, čísla a tvrdenia naozaj stoja na dodanej
// evidencii (citation-only; kauzalitu NEHODNOTÍ, #204 A2/A5). Verdikt sa mapuje
// jedinou tabuľkou pravdy A4 podľa citation_failures[] (F-404 "2-model quorum",
// §2.5:200). Nie je to ďalší sub-agent (nie call_agent) — je to
// samostatný lead-level call po zostavení reportu.
//
// Trigger (VŠETKY musia platiť, inak tichý skip = behavior-preserving):
//   - report.RootCause.Status == StatusProven
//   - chainFor(RoleVerify) je neprázdna (requirement verify reťaz nakonfigurovaná)
//   - report.VerifierVerdict == "" (ešte neverifikované)
//
// Rulingy (frozen-spec v1.1 U4/U5 — binding):
//
//	a) kolízia: KAŽDÝ trimmed člen verify reťaze == producerModel (nech beží
//	   ktorýkoľvek člen, verifier pristane na producentskom modeli) → NEvolať
//	   verifier, report.Degraded=true, VerifierVerdict="" (NULL row), WARN
//	   quorum_collided, PROVEN zostáva (citation-gate-only, F-306). Jeden
//	   nekolízny člen (typicky primár) kvórum NESKIPNE — #204 note 8341 item 3.
//	b) verifier call: chatWithSlot(verifyChain), system=buildVerifierPrompt,
//	   user = statement + status=PROVEN + claims (text + evidence_ids) + excerpts
//	   (EvidenceFetcher.Fetch, bounded first 8, každý ≤ verifierExcerptMax run
//	   tail-keep + hlavička — freshest-first)
//	   MaxTokens=0 (verify reťaz config wins per requirement; deepseek=4096)
//	   ReasoningEffort="".
//	c) budget: AccountCall(VerifierAgent, CallTool) SKÔR (mini-cap/step-limit
//	   enforcement); po odpovedi AccountTokens(in+out) — overflow (ErrBudgetTokens)
//	   → verifier-failed. Nikdy-nevracať budget chybu z tejto fázy (report už je
//	   zostavený; never-empty vyhráva).
//	d) ctx deadline: min(zostávajúca wall z guard.CallDeadline(VerifierAgent),
//	   now+verifierMaxCallWall). VerifierAgent nemá per-call dur cap (budget.go
//	   perCallDuration) → CallDeadline vracia investigation wall, reznuté na 5 min.
//	e) parse + map (A3/A4, #204): strict JSON {verdict, reason,
//	   citation_failures[]}; chýbajúce citation_failures = nil slice, žiadna
//	   chyba (backward compat). Verdikt sa mapuje JEDINOU tabuľkou pravdy (D2)
//	   podľa citation_failures[]; verdict string je len conformance guard:
//	   0 failures + approved → approved (Degraded=false, INFO quorum_verdict);
//	   0 failures + rejected → degraded (unsupported rejection podľa #205 P-2:
//	   objection bez vlastného evidence_id je unsupported, nie contradicted);
//	   failures bez unknown_evidence → degraded (PROVEN zostáva,
//	   UnverifiedClaims flag = review cesta #208);
//	   failures, ale objection nenesie evidence_id vlastného claimu → degraded
//	   ako unsupported objection (R-P2 rezíduum #205 note 7344 item 3:
//	   prompt-only pravidlo "objection must carry own evidence_id" má
//	   strojovú kontrolu; PROVEN zostáva, review cesta, žiadny hard fail);
//	   čokoľvek s unknown_evidence → hard reject (UNRESOLVED, Degraded=false,
//	   AK-3: phantom evidence ID = halucinácia, žiadna review cesta);
//	   verdict ∉ {approved,rejected} → verifier-failed (ONE call, hard rule:
//	   žiadny repair resend pre verifier).
//	f) verifierModel: nastavený z usedModel verifier callu (quorum tracking;
//	   QuorumDegraded() význam nezmenený — komentár viaže producer-vs-verifier).
//
// ČISTÉ core jadro: stdlib-only + investigate + modelconfig (D5 layering).
package agentloop

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// Quorum verifier konštanty (normatívne, pravidlo 1).
const (
	// verifierMaxExcerpts — max počet evidence excerptov vložených do promptu
	// (bounded first N evidence_ids; zvyšok označený markerom).
	verifierMaxExcerpts = 8
	// verifierExcerptMax — max RUN (znakov) na jeden evidence excerpt vložený do
	// verifier promptu; dlhšie raw_resulty sa orežú TAIL-KEEP (freshest-first):
	// drží sa POSLEDNÝCH `verifierExcerptMax` run + hlavička s počtami (issue
	// #144). 8192 = 8 kB rozpočet pre time-series evidence; head-keep (starý
	// 2000-run prefix) ticho zahadzoval najnovšie vzorky, verifier tak
	// systematicky odmietal PRAVDIVÉ claims, ktorých dôkaz bol za hranicou
	// prefixu (forenzný nález bd93633d: claim context-switch storm @ 08:32–33
	// ležal na pozícii >2000 v 4238-znakovom evidence). Orezáva
	// textutil.TailKeepChars (rune-safe, pitfall note).
	verifierExcerptMax = 8192
	// verifierMaxCallWall — horný wall-clock strop jedného verifier callu.
	// Guard neposkytuje per-call dur cap pre VerifierAgent (budget.go
	// perCallDuration vracia 0), preto rezneme investigation wall na túto
	// hodnotu (min(wall, now+5min)).
	verifierMaxCallWall = 5 * time.Minute
	// verifierVerdictApproved — verifier súhlas (PROVEN zachovaný, quorum full).
	verifierVerdictApproved = "approved"
	// verifierVerdictRejected — verifier nesúhlas (status → UNRESOLVED, spor
	// zaevidovaný; hodnoty z store test precedentu, frozen-spec U5).
	verifierVerdictRejected = "rejected"
	// verifierVerdictDegraded — verifier nesúhlas NAD seedovaným/validne
	// citovaným kontextom (AK-86-2): near-verbatim citácia uložených
	// excerptov je platná korelácia, takže nesúhlas sám nesmie zhodiť gate.
	// Status zostáva PROVEN, Degraded=true (degradované kvórum = review cesta),
	// spor sa eviduje WARN quorum_disagreement. Free-text verdict (store
	// verifier_verdict je voľný text, stats group-by) — bez DB/API zmeny.
	// review finding (#267): hodnota je alias verejnej konštanty (sink gateuje podľa nej).
	verifierVerdictDegraded = VerifierVerdictDegraded
	// verifierCitationKindUnknownEvidence — A4/AK-3 (#204): jediný failure kind,
	// ktorý NIKDY nejde review cestou — odkaz na evidence_id bez EVIDENCE
	// EXCERPTS entry je halucinácia → hard reject na UNRESOLVED. review finding (#235
	// AK-2) zužuje definíciu: kind platí len pre ID, ktoré v feede NIE SÚ
	// vôbec — ID uvedené v BUDGET sekcii je reálne, len bez excerptu.
	verifierCitationKindUnknownEvidence = "unknown_evidence"
	// verifierCitationKindNumberNotInQuote — A4/DEF-1 (#204) kind pre číslo,
	// ktoré verifier nenašiel v quote ani v excerptoch claimu. review finding
	// kind sa po novom DETERMINISTICKY preveruje proti PLNÉMU textu dokazu —
	// číslo prítomné v plnom texte je slabý (report-only) caveat, nie
	// degradačné zlyhanie (false positive pri orezanom excerpte).
	verifierCitationKindNumberNotInQuote = "number_not_in_quote"
	// verifierFeedTruncReasonExcerpts — review finding (#235, AK-4): jediný meraný
	// dôvod orezu verifier feedu — excerpt budget (verifierMaxExcerpts).
	// Reťazcové zrkadlo telemetry.VerifierFeedTruncReasonExcerpts (telemetry
	// nesmie importovať agentloop — vrstvenie §4.5, rovnaká kultúra ako verdict).
	verifierFeedTruncReasonExcerpts = "excerpts"
)

// Log key literals (S1192 pre-empt, pitfall note): zdieľané všetkými
// quorum log payloadmi v tomto súbore (verifier/producer model, dôvod,
// klasifikácia, investigation identita).
const (
	quorumKeyInvestigationID = "investigation_id"
	quorumKeyVerifierModel   = "verifier_model"
	quorumKeyProducerModel   = "producer_model"
	quorumKeyReason          = "reason"
	quorumKeyClassification  = "classification"
	quorumKeyCitationCount   = "citation_failures"
)

// A1 (review finding) — labely sekcií verifier feedu. Single-source konštanty drží
// builder AJ golden testy (S1192: žiadny duplicitný literál naprieč feedom).
const (
	verifierFeedRootCauseLabel  = "ROOT_CAUSE_EVIDENCE_IDS:"
	verifierFeedHypothesesLabel = "HYPOTHESES:"
	verifierFeedHypothesisLabel = "- hypothesis: "
	verifierFeedStatusLabel     = "  status: "
	verifierFeedEvidenceLabel   = "  evidence_ids: "
	verifierFeedQuotedLabel     = "  quoted_evidence: "
	verifierFeedDerivedLabel    = "  derived_from: "
	// verifierFeedBudgetLabel — review finding (AK-1/AK-2): sekcia ID, ktoré
	// existujú v evidence store, ale ostali mimo excerpt budgetu. Formát ID-ov
	// je zámerne PLAIN (bez "[evidence_id=" prefixu) — excerpt bloky a budget
	// listing tak zostávajú strojovo odlíšiteľné (golden helpery aj review).
	verifierFeedBudgetLabel = "BUDGET-LISTED EVIDENCE IDS (real evidence, no excerpt due to excerpt budget — these are NOT unknown_evidence):"
)

// VerifierVerdictRecorder — zaznamená kvórum verdikt do metriky (requirement #53
// D1) tam, kde agentloop NEmá priamy prístup k telemetry counteru: pure
// one-way seam (agentloop nesmie importovať telemetry, vrstvenie §4.5
// rovnaká kultúra ako FallbackRecorder llm_fallback.go:59). cmd adaptér
// (investigate_adapters.go) napojí rozhranie na kontraktový counter
// gnothective_verifier_verdicts_total; agentloop len volá recordVerifierVerdict
// s kvórum konštantou (verifierVerdict*, reťazce zrkadlia label verdict ∈
// {approved,rejected,degraded}). nil seam = no-op (nil-seam kultúra): keď
// metrika nie je zainštalovaná, kvórum správanie ostáva identické.
type VerifierVerdictRecorder interface {
	RecordVerdict(ctx context.Context, verdict string)
}

// recordVerifierVerdict — jedna metrická observácia kvórum verdiktu (requirement #53
// D1). Volané v KAŽDEJ vetve, ktorá určí reálny verdikt (approved/rejected/
// degraded); NULL row (verdict "") sa nezaznamenáva — nie je to rozhodnutie
// kvóra (kolízia / parse-fail / budget-token-transport zlyhanie). nil seam =
// no-op (behavior-preserving pre behy bez metriky).
func (l *AgentLoop) recordVerifierVerdict(ctx context.Context, verdict string) {
	if l.verdictRec == nil {
		return
	}
	l.verdictRec.RecordVerdict(ctx, verdict)
}

// VerifierFeedTruncatedRecorder — review finding (AK-4): zaznamená orezanie
// verifier feedu excerpt budgetom do metriky
// gnothective_verifier_feed_truncated_total{reason} tam, kde agentloop NEMÁ
// priamy prístup k telemetry counteru (rovnaká one-way seam kultúra ako
// VerifierVerdictRecorder; cmd adaptér mapuje reason na bounded label).
type VerifierFeedTruncatedRecorder interface {
	RecordFeedTruncated(ctx context.Context, reason string)
}

// recordVerifierFeedTruncated — jedna metrická observácia orezu feedu (review finding
// #235, AK-4). Volané RAZ za verifier feed, ktorý orezal excerpt budget;
// reason ∈ bounded slovník (dnes len verifierFeedTruncReasonExcerpts).
// nil seam = no-op (behavior-preserving pre behy bez metriky).
func (l *AgentLoop) recordVerifierFeedTruncated(ctx context.Context, reason string) {
	if l.feedTruncRec == nil {
		return
	}
	l.feedTruncRec.RecordFeedTruncated(ctx, reason)
}

// runQuorumVerifier — 2-model quorum overenie PROVEN záveru (F-404). Až táto
// metóda (nie assembleFinalReport) rozhoduje o requirement verdict/degraded; control
// flow v dispatchAction: assembleFinalReport (requirement sub-agent kolízia) →
// runQuorumVerifier (requirement lead-level verifier) → saveReport.
func (l *AgentLoop) runQuorumVerifier(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, report *FinalReport) {
	verifyChain := l.chainFor(modelconfig.RoleVerify)

	// Trigger gate: len PROVEN + nakonfigurovaná verify reťaz + ešte neoverené.
	// Inak tichý skip (behavior-preserving pre všetky existujúce behy).
	if report.RootCause.Status != StatusProven {
		return
	}
	if len(verifyChain) == 0 {
		return
	}
	if report.VerifierVerdict != "" {
		return // alreadyVerified — hotová verifikácia, neopakuje sa
	}

	producer := strings.TrimSpace(l.producerModel)

	// (a) Collision precheck (#204 note 8341 item 3): SKIP len keď KAŽDÝ člen
	// verify reťaze == producent — vtedy nech beží ktorýkoľvek člen, verifier by
	// nevyhnutne pristal na modeli producenta (citation-gate-only, F-306).
	// Jeden kolidujúci fallback člen ešte nie je garancia (primár je nezávislý)
	// → kvórum beží. PROVEN zostáva + degraded=true + verdict NULL;
	// QuorumDegraded() už mohol značiť degraded z verify sub-agenta, táto
	// runtime kolízia ju garantuje tiež.
	if producer != "" && chainAllModels(verifyChain, producer) {
		report.Degraded = true
		report.DegradedKind = DegradedKindQuorumChainCollision
		report.VerifierVerdict = ""
		l.log.Warn("quorum_collided", map[string]any{
			quorumKeyProducerModel:   producer,
			"verifier_models":        strings.Join(trimmedModels(verifyChain), ","),
			quorumKeyInvestigationID: in.InvestigationID,
		})
		return
	}

	// (b) Verifier request: statement + status + claims + evidence excerpts.
	req := l.buildVerifierRequest(ctx, report)
	// review finding (AK-3): bounded role label pre llm_empty_output_total —
	// verifier beží na RoleVerify reťazi (verifyChain vyššie), takže rola je
	// známa tu; NIE je súčasťou wire requestu.
	req.Role = string(modelconfig.RoleVerify)

	// (c) Budget accounting SKÔR: AccountCall(VerifierAgent) stráži shared
	// tool-call budget AJ verifier step-limit (VerifierMaxSteps=1, mini-cap).
	// Vyčerpanie → verifier-failed (verdict "", degraded=true, PROVEN zostáva).
	if aerr := guard.AccountCall(investigate.VerifierAgent, investigate.CallTool); aerr != nil {
		l.verifierFailed(report, in, "budget: "+aerr.Error())
		return
	}
	l.verifierCalls++ // review finding AK-5: verifier slot spotrebovaný (kvórum beží)

	// (d)+(b)+(c)+(e) call + parse: extrahované do callAndParseVerifier
	// (funlen). Všetky logy, mutácie reportu aj control flow identické.
	l.callAndParseVerifier(ctx, in, guard, report, req, verifyChain, producer)
}

// callAndParseVerifier — (d) ctx deadline, (b) verifier call cez chatWithSlot,
// (c) token accounting, (e) strict JSON parse + verdict switch. Extrahované z
// runQuorumVerifier (funlen): správanie identické (rovnaké log správy + key sety
// + verdict semantika + ordering), len presunuté do samostatnej metódy. Volané
// až po AccountCall(VerifierAgent) (S9c) a po collision prechecku (S9a).
func (l *AgentLoop) callAndParseVerifier(ctx context.Context, in investigate.ExecutionInput, guard *investigate.BudgetGuard, report *FinalReport, req LLMRequest, verifyChain []string, producer string) (verdict, usedModel, reason string) {
	// (d) ctx deadline: min(investigation wall z guard, now+5min cap). ctx sám
	// už nesie toolCtx investigation wall (dispatchAction caller), WithDeadline
	// zoberie skorší z oboch.
	callDeadline := guard.CallDeadline(investigate.VerifierAgent, investigate.CallTool)
	if capDeadline := l.now().Add(verifierMaxCallWall); callDeadline.After(capDeadline) {
		callDeadline = capDeadline
	}
	vctx, cancel := context.WithDeadline(ctx, callDeadline)
	defer cancel()

	resp, um, cerr := l.chatWithSlot(vctx, in, req, verifyChain)
	usedModel = um
	// (f) verifierModel pre quorum tracking: precheck vyššie skipne kvórum LEN
	// pri full kolízii (chainAllModels — KAŽDÝ člen verify reťaze == producent).
	// Pri čiastočnej kolízii (napr. fallback == producent) kvórum BEŽÍ a verifier
	// môže spadnúť práve na producentský model → usedModel == producerModel;
	// taká kolízia sa deteguje až neskoro cez QuorumDegraded() (producerModel ==
	// verifierModel), NIE týmto precheckom.
	if usedModel != "" {
		l.verifierModel = usedModel
	}

	// (c) Token accounting po odpovedi: overflow (ErrBudgetTokens) → už niet kam
	// účtovať (budget vyčerpaný) → verifier-failed handling; tokeny sú aspoň
	// čiastočne zaevidované do zamietnutia (AccountTokens pool nemení pri zamietnutí).
	if terr := guard.AccountTokens(resp.TokensIn + resp.TokensOut); terr != nil {
		l.verifierFailed(report, in, "tokens: "+terr.Error())
		return
	}
	if cerr != nil {
		l.verifierFailed(report, in, "transport: "+chatErr(cerr).Error())
		return
	}

	// (e) Parse strict JSON {verdict, reason, citation_failures}.
	parsed := parseVerifierVerdict(resp.Content)
	verdict, reason = parsed.Verdict, parsed.Reason
	// Conformance guard (A4 bunka 1): verdict mimo {approved, rejected} =
	// parse-fail / neznáma hodnota → verifier-failed (ONE call, žiadny repair
	// resend — hard rule mini-cap 1 call).
	if verdict != verifierVerdictApproved && verdict != verifierVerdictRejected {
		l.verifierFailed(report, in, "parse: verdict="+verdict)
		return
	}
	l.applyVerifierVerdict(ctx, in, report, usedModel, producer, parsed)
	return // named returns (verdict, usedModel, reason) už dosadené
}

// applyVerifierVerdict — A4 (#204, D2): JEDINÁ tabuľka pravdy mapovania
// verifier verdiktu. Kľúč = citation_failures[]; verdict string je len
// conformance guard (overený callerom). Bunky:
//
//	(2) failures∅ + approved        → approved (Degraded=false);
//	(3) failures∅ + rejected        → degraded (unsupported rejection, #205 P-2);
//	(3b) failures≠∅, objection bez evidence_id vlastného claimu → degraded
//	     (unsupported objection, R-P2 rezíduum #205 note 7344 item 3);
//	(4) failures bez unknown_evidence → degraded (PROVEN + UnverifiedClaims);
//	(5) failures s unknown_evidence → hard reject (UNRESOLVED, Degraded=false).
//
// Bunka (6) — verdict=approved ∧ failures neprázdne — sa mapuje PODĽA failures
// (tabuľka je pravda) a navyše sa loguje WARN verdict_mismatch. Metric label
// zostáva v bounded sete {approved,rejected,degraded}: approve bunka → approved,
// degraded bunky → degraded, hard reject → rejected. NULL verdict (parse-fail /
// infra) sa nepočíta (verifierFailed, žiadny RecordVerdict).
func (l *AgentLoop) applyVerifierVerdict(ctx context.Context, in investigate.ExecutionInput, report *FinalReport, usedModel, producer string, parsed verifierVerdictPayload) {
	if parsed.Verdict == verifierVerdictApproved && len(parsed.CitationFailures) > 0 {
		l.log.Warn("verdict_mismatch", map[string]any{
			quorumKeyVerifierModel:   usedModel,
			"verdict":                parsed.Verdict,
			quorumKeyCitationCount:   len(parsed.CitationFailures),
			quorumKeyInvestigationID: in.InvestigationID,
		})
	}
	// review finding (#235, AK-2): verifier môže unknown_evidence nahlásiť aj na ID
	// ktoré je REÁLNE a bolo vo feede uvedené bez excerptu kvôli budgetu —
	// taký failure sa deterministicky vyhodí (prompt-only pravidlo nestačí).
	// AK-3 zostáva: phantom ID (store ho nepozná, v feede nie je) → hard reject.
	failures := parsed.CitationFailures
	if hasUnknownEvidenceFailure(failures) {
		if shielded := l.budgetListedUnknownEvidenceIDs(ctx, report, failures); len(shielded) > 0 {
			failures = withoutUnknownEvidenceIDs(failures, shielded)
			parsed.CitationFailures = failures
			l.log.Warn("quorum_unknown_evidence_budget_listed", map[string]any{
				quorumKeyVerifierModel:   usedModel,
				quorumKeyProducerModel:   producer,
				"budget_listed_ids":      strings.Join(shielded, ","),
				quorumKeyInvestigationID: in.InvestigationID,
			})
		}
	}
	failures, demotedNumbers := l.applyNumberDemotion(ctx, in, report, usedModel, producer, failures)
	parsed.CitationFailures = failures
	// AK-3: phantom evidence ID = halucinácia → hard reject bez ohľadu na verdict.
	if hasUnknownEvidenceFailure(failures) {
		l.applyVerifierHardReject(ctx, in, report, usedModel, producer, parsed)
		return
	}
	if len(parsed.CitationFailures) == 0 {
		// review finding: samotné rejected bez zvyšných failures by inak spadlo do
		// bunky (3) (unsupported objection). Keď failures vznikli VÝHRADNE z
		// demotovaných number_not_in_quote, verdikt nesie caveat a kvórum je
		// plné (approved) — slabé zlyhanie nesmie zhodiť PROVEN.
		if parsed.Verdict == verifierVerdictApproved || len(demotedNumbers) > 0 {
			l.applyVerifierApproval(ctx, in, report, usedModel)
			return
		}
		l.applyUnsupportedRejection(ctx, in, report, usedModel, producer, parsed.Reason)
		return
	}
	// Bunka (3b), R-P2 rezíduum (#205 note 7344 item 3): prompt pravidlo
	// "Every objection you raise MUST carry the evidence_id of its own claim"
	// (verifierRejectionPolicy) malo doteraz len textovú podobu — tu dostáva
	// strojovú kontrolu. Objection bez evidence_id VLASTNÉHO claimu je
	// unsupported (rovnaká sémantika ako bunka (3)), NIE contradicted.
	if detail := objectionEvidenceMissing(parsed.CitationFailures, report); detail != "" {
		l.applyUnsupportedObjection(ctx, in, report, usedModel, producer, unsupportedObjection{
			detail: detail,
			event:  "unsupported_objection_no_evidence",
			reason: parsed.Reason,
		})
		return
	}
	l.applyVerifierDegraded(ctx, in, report, usedModel, producer, parsed)
}

// applyNumberDemotion — review finding Z-demotion (Zadanie 1+2): number_not_in_quote
// ktorého číslo je v PLNOM texte dokazu, nie je halucinácia — demotuje sa na
// report-only caveat PRED tabuľkou pravdy, takže kvórum nezhodí na degraded.
// Recheck je deterministický (claim text → číselné tokeny vs. surový text
// dokazu), verifier text do rozhodnutia nevstupuje. Vracia failures po
// demócii; funlen applyVerifierVerdict ho drží pod limitom (advisory gate).
func (l *AgentLoop) applyNumberDemotion(ctx context.Context, in investigate.ExecutionInput, report *FinalReport,
	usedModel, producer string, failures []VerifierCitationFailure) ([]VerifierCitationFailure, []demotedNumberFailure) {
	failures, demoted := l.demoteFullTextNumbers(ctx, report, failures)
	if len(demoted) > 0 {
		appendCaveat(report, numberDemotionCaveat(demoted))
		l.log.Warn("quorum_number_failure_demoted", map[string]any{
			quorumKeyVerifierModel:   usedModel,
			quorumKeyProducerModel:   producer,
			"demoted_failures":       len(demoted),
			quorumKeyInvestigationID: in.InvestigationID,
		})
	}
	return failures, demoted
}

// applyVerifierApproval — A4 bunka (2): žiadne citačné zlyhanie + approved →
// quorum full (PROVEN zachovaný, INFO quorum_verdict). Degraded sa NENULUJE
// (review finding rule 2): ak ho nastavil skorší signál (sub-agent/lead
// kolízia, verifier-failed), prežíva aj po approved verdikte — approval je
// explicitný upgrade stavu verdiktu, nie dôkaz, že degradácia nikdy
// nenastala; DegradedKind sa preto čistí len keď flag nie je nastavený.
func (l *AgentLoop) applyVerifierApproval(ctx context.Context, in investigate.ExecutionInput, report *FinalReport, usedModel string) {
	if !report.Degraded {
		report.DegradedKind = ""
	}
	report.VerifierVerdict = verifierVerdictApproved
	l.recordVerifierVerdict(ctx, verifierVerdictApproved)
	l.log.Info("quorum_verdict", map[string]any{
		"model":                  usedModel,
		"verdict":                verifierVerdictApproved,
		quorumKeyInvestigationID: in.InvestigationID,
	})
}

// unsupportedObjection — parametre spoločnej unsupported degradačnej vetvy
// (A4 bunka (3) a jej R-P2 súrodenec): detail ide do VerdictReason, event do
// mena WARN správy, reason je verifier reason. Drží applyUnsupportedObjection
// na nízkom počte parametrov (Sonar) a bez duplikovaného tela.
type unsupportedObjection struct {
	detail string
	event  string
	reason string
}

// applyUnsupportedRejection — A4 bunka (3): verdict=rejected BEZ
// citation_failures = objection bez vlastného evidence_id → #205 P-2 hovorí
// "unsupported, not contradicted" → degraded (PROVEN zostáva, review cesta),
// NIE hard reject. UnverifiedClaims flag nesie review signál pre #208.
func (l *AgentLoop) applyUnsupportedRejection(ctx context.Context, in investigate.ExecutionInput, report *FinalReport, usedModel, producer, reason string) {
	l.applyUnsupportedObjection(ctx, in, report, usedModel, producer, unsupportedObjection{
		detail: "objection without citation_failures",
		event:  "unsupported_rejection",
		reason: reason,
	})
}

// applyUnsupportedObjection — spoločné telo unsupported buniek tabuľky pravdy:
// (3) objection bez citation_failures a (3b) objection s evidence_id, ktorý
// nie je evidence row vlastného claimu (R-P2 rezíduum #205 note 7344 item 3).
// Semantika oboch: PROVEN zostáva, Degraded=true, rovnaký DegradedKind
// (rovnaký review mechanizmus — review_queue číta UnverifiedClaims, nie kind),
// UnverifiedClaims=true, VerdictReason nesie detail + verifier reason.
// CitationFailures sa NEzrkadlia: objection bez vlastného dôkazu nie je
// contradicting evidence (na rozdiel od bunky (4)).
func (l *AgentLoop) applyUnsupportedObjection(ctx context.Context, in investigate.ExecutionInput, report *FinalReport, usedModel, producer string, o unsupportedObjection) {
	report.VerifierVerdict = verifierVerdictDegraded
	report.Degraded = true
	report.DegradedKind = DegradedKindVerifierUnsupportedRejection
	report.UnverifiedClaims = true
	appendVerdictReason(report, quorumDisagreementSegment(verifierVerdictDegraded, withVerifierReason(o.detail, o.reason)))
	l.recordVerifierVerdict(ctx, verifierVerdictDegraded)
	l.log.Warn(o.event, map[string]any{
		quorumKeyVerifierModel:   usedModel,
		quorumKeyProducerModel:   producer,
		quorumKeyReason:          o.reason,
		quorumKeyClassification:  verifierVerdictDegraded,
		quorumKeyInvestigationID: in.InvestigationID,
	})
}

// objectionEvidenceMissing — R-P2 rezíduum (#205 note 7344 item 3): strojová
// kontrola prompt pravidla "Every objection you raise MUST carry the evidence_id
// of its own claim" (verifierRejectionPolicy). Vracia detail PRVÉHO objectionu,
// ktorý nenesie evidence_id resolvovateľný na evidence row claimu, na ktorý
// ukazuje (chýbajúce ID, claim_index mimo claims, cudzia row); "" = každý
// objection vlastní svoj dôkaz → normálna cesta bunky (4).
func objectionEvidenceMissing(failures []VerifierCitationFailure, report *FinalReport) string {
	for i := range failures {
		f := failures[i]
		if claimOwnsEvidence(report, f) {
			continue
		}
		eid := f.EvidenceID
		if eid == "" {
			eid = "(missing)"
		}
		return "objection without its own evidence_id (claim_index=" + itoa(f.ClaimIndex) + evidenceIDSegmentPrefix + eid + ")"
	}
	return ""
}

// claimOwnsEvidence — true keď failure nesie evidence_id, ktorý patrí claimu
// vybranému claim_indexom. Autoritatívna množina = report.Claims[idx].EvidenceIDs
// (presne tá, ktorú verifier dostal v EVIDENCE EXCERPTS); root_cause-only alebo
// neexistujúce ID = objection neunesie vlastný dôkaz.
func claimOwnsEvidence(report *FinalReport, f VerifierCitationFailure) bool {
	if f.EvidenceID == "" || f.ClaimIndex < 0 || f.ClaimIndex >= len(report.Claims) {
		return false
	}
	for _, id := range report.Claims[f.ClaimIndex].EvidenceIDs {
		if id == f.EvidenceID {
			return true
		}
	}
	return false
}

// numberSeparatorChars — separátory, ktoré držia číselný token pokope
// (timestamp 10:10:02.128, IP, verzia, cesta). Separátor sa prijíma len keď za
// ním nasleduje číslica, takže token nekončí na interpunkcii vety ("5xx." → "5").
const numberSeparatorChars = ":.-_/"

// timestampZoneSuffix — UTC prípona timestampu (…T10:10:02.128Z): patrí do
// tokenu len keď token obsahuje ':' (inak by "5Z" zlepil hocijaké číslo s Z).
const timestampZoneSuffix = 'Z'

// isASCIIDigitRune — ASCII číslica (number tokeny sú vždy ASCII; rune test
// preto nestačí — unicode.IsDigit by zlepil arabsko-indické číslice do tokenu,
// ktorý sa v surovom texte nedá nájsť ako bajtový substring).
func isASCIIDigitRune(r rune) bool { return r >= '0' && r <= '9' }

// verifierNumbersInText — deterministický zoznam číselných tokenov v texte
// (claim text; poradie prvých výskytov, bez duplicít). Slúži DVOM veciam:
// (a) review finding Z-demotion — ktoré čísla claimu sa overujú proti PLNÉMU
// textu dokazu; (b) Z-feed — ktoré riadky surového dokazu sa do feedu doplnia,
// keď excerpt číslo neobsahuje. Žiadne mapy v návrate ⇒ stabilné poradie.
func verifierNumbersInText(text string) []string {
	runes := []rune(text)
	out := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	for i := 0; i < len(runes); {
		if !isASCIIDigitRune(runes[i]) {
			i++
			continue
		}
		start := i
		i = numberTokenEnd(runes, start)
		token := string(runes[start:i])
		if !seen[token] {
			seen[token] = true
			out = append(out, token)
		}
	}
	return out
}

// numberTokenEnd — koniec číselného tokenu začínajúceho na indexe start
// (digit-run so zabudovanými separátormi + voliteľná UTC prípona 'Z').
func numberTokenEnd(runes []rune, start int) int {
	i := start
	for i < len(runes) {
		if isASCIIDigitRune(runes[i]) {
			i++
			continue
		}
		if i+1 < len(runes) && strings.ContainsRune(numberSeparatorChars, runes[i]) && isASCIIDigitRune(runes[i+1]) {
			i += 2
			continue
		}
		break
	}
	return extendTimestampZone(runes, start, i)
}

// extendTimestampZone — pripojí 'Z' k timestamp tokenu, ktorý už obsahuje ':'
// (10:10:02.128Z); inak vráti koniec nezmenený.
func extendTimestampZone(runes []rune, start, end int) int {
	if end >= len(runes) || runes[end] != timestampZoneSuffix {
		return end
	}
	for _, r := range runes[start:end] {
		if r == ':' {
			return end + 1
		}
	}
	return end
}

// numbersAllInText — true keď KAŽDÝ token je (bajtový) substring textu.
// Prázdny zoznam tokenov = false: claim bez čísel nemôže byť dôvodom demócie
// number_not_in_quote (kind vtedy nemá čo overovať → zlyhanie ostáva).
func numbersAllInText(numbers []string, text string) bool {
	if len(numbers) == 0 {
		return false
	}
	for _, n := range numbers {
		if !strings.Contains(text, n) {
			return false
		}
	}
	return true
}

// evidenceFullText — surový text dokazu pre deterministické preverenie čísel
// (review finding Zadanie 1: "overit pritomnost v celom texte dokazu, nie len v
// skratenom excerpte"). Chýbajúci fetcher / chyba / prázdne ID → "": volajúci
// potom NEDEMOVUJE (konzervatívne — bez plného textu sa tvrdenie nedá vyvrátiť).
func (l *AgentLoop) evidenceFullText(ctx context.Context, eid string) string {
	if l.fetch == nil || eid == "" {
		return ""
	}
	raw, _, err := l.fetch.Fetch(ctx, eid)
	if err != nil {
		return ""
	}
	return string(raw)
}

// demotedNumberFailure — jeden demotovaný number_not_in_quote failure
// (forenzná stopa do caveats[]: claim_index + evidence_id).
type demotedNumberFailure struct {
	ClaimIndex int
	EvidenceID string
}

// demoteFullTextNumbers — review finding Z-demotion (Zadanie 2): number_not_in_quote
// failure, ktorého číslo je v PLNOM texte dokazu, je slabý (report-only)
// caveat — quote claimu číslo necituje, ale dôkaz ho obsahuje, takže nejde o
// halucináciu. Deterministické: claim text → číselné tokeny, plný text dokazu
// → substring test; žiadny verifier text vstupe. Failures bez čísel v claime,
// bez plného textu alebo s číslom, ktoré v plnom texte NIE JE, ostávajú v
// zozname (skutočné zlyhanie). Poradie pôvodných failures sa zachováva.
func (l *AgentLoop) demoteFullTextNumbers(ctx context.Context, report *FinalReport, failures []VerifierCitationFailure) ([]VerifierCitationFailure, []demotedNumberFailure) {
	kept := make([]VerifierCitationFailure, 0, len(failures))
	var demoted []demotedNumberFailure
	for i := range failures {
		f := failures[i]
		if !l.numberFailureDemotable(ctx, report, f) {
			kept = append(kept, f)
			continue
		}
		demoted = append(demoted, demotedNumberFailure{ClaimIndex: f.ClaimIndex, EvidenceID: f.EvidenceID})
	}
	return kept, demoted
}

// numberFailureDemotable — jedna failure: true len pre number_not_in_quote,
// ktorého claim má číselné tokeny a VŠETKY sú v plnom texte dokazu.
func (l *AgentLoop) numberFailureDemotable(ctx context.Context, report *FinalReport, f VerifierCitationFailure) bool {
	if f.Kind != verifierCitationKindNumberNotInQuote {
		return false
	}
	numbers := verifierNumbersInText(claimTextAt(report, f.ClaimIndex))
	full := l.evidenceFullText(ctx, f.EvidenceID)
	return full != "" && numbersAllInText(numbers, full)
}

// claimTextAt — text claimu podľa claim_index (mimo rozsahu = ""; neplatný
// index nikdy nedemovuje — bez claim textu niet čo overiť).
func claimTextAt(report *FinalReport, idx int) string {
	if report == nil || idx < 0 || idx >= len(report.Claims) {
		return ""
	}
	return report.Claims[idx].Text
}

// numberDemotionCaveatPrefix — review finding: text caveatu pre demotované
// number_not_in_quote failures. Drží obe tvrdenia, ktoré issue žiada: číslo JE
// v plnom texte dokazu (žiadna halucinácia) a chýba LEN v citácii claimu.
const numberDemotionCaveatPrefix = "number_not_in_quote (report-only, weak): asserted number IS present in the evidence full text — missing from the claim quote only"

// evidenceIDSegmentPrefix — zdieľaný ` evidence_id=` separator diagnostických
// segmentov (go:S1192: tri miesta skladajú ten istý key=value token).
const evidenceIDSegmentPrefix = " evidence_id="

// numberDemotionCaveat — deterministický caveat text z demotovaných failures.
func numberDemotionCaveat(demoted []demotedNumberFailure) string {
	if len(demoted) == 0 {
		return ""
	}
	parts := make([]string, 0, len(demoted))
	for _, d := range demoted {
		parts = append(parts, "claim_index="+itoa(d.ClaimIndex)+evidenceIDSegmentPrefix+d.EvidenceID)
	}
	return numberDemotionCaveatPrefix + ": " + strings.Join(parts, "; ")
}

// applyVerifierDegraded — A4 bunka (4): citation_failures[] neprázdne a ŽIADNE
// unknown_evidence → citačné zlyhanie je opraviteľné review cestou: PROVEN
// zostáva, Degraded=true, UnverifiedClaims=true, WARN quorum_disagreement
// (classification=degraded). review finding S2: failures sa zrkadlia do report
// metadata (CitationFailures) — review queue z nich berie
// contradicting_evidence_ids.
//
// review finding (Zadanie 4, addendum k #273): poznámka o kvórum degradácii ide do
// caveats[], NIE do verdict_reason — verdict_reason nesie výhradne príčiny,
// ktoré verdikt zmenili (#263 invariant) a adjudikovaný PROVEN dôvod sa nesmie
// prepísať. Sink preto po tejto bunke doplní `proven: …` (ensure
// provenVerdictReason), ktorý ostáva čitateľný; detail degradu je caveat.
func (l *AgentLoop) applyVerifierDegraded(ctx context.Context, in investigate.ExecutionInput, report *FinalReport, usedModel, producer string, parsed verifierVerdictPayload) {
	report.VerifierVerdict = verifierVerdictDegraded
	report.Degraded = true
	report.DegradedKind = DegradedKindVerifierDegraded
	report.UnverifiedClaims = true
	report.CitationFailures = parsed.CitationFailures
	appendCaveat(report, quorumDisagreementSegment(verifierVerdictDegraded,
		withVerifierReason(citationFailureSummary(parsed.CitationFailures), parsed.Reason)))
	l.recordVerifierVerdict(ctx, verifierVerdictDegraded)
	l.log.Warn("quorum_disagreement", map[string]any{
		quorumKeyVerifierModel:   usedModel,
		quorumKeyProducerModel:   producer,
		quorumKeyReason:          parsed.Reason,
		quorumKeyClassification:  verifierVerdictDegraded,
		quorumKeyCitationCount:   len(parsed.CitationFailures),
		quorumKeyInvestigationID: in.InvestigationID,
	})
}

// applyVerifierHardReject — A4 bunka (5) / AK-3: failures obsahujú
// unknown_evidence → phantom evidence ID je halucinácia, NIE review cesta:
// RootCause → UNRESOLVED, verdict "rejected". Bunka (5) sama žiadny flag
// nenastavuje ani NENULUJE (review finding rule 2): Degraded aj
// UnverifiedClaims, ktoré nastavil skorší signál (gate_unavailable, kolízia),
// prežívajú — v normálnom behu vstupujú false, takže report ostáva bez flagu
// a bez review cesty z hard rejectu. #204 note 8341 item 4: CitationFailures
// sa ZRKADLIA do report metadata (forenzná stopa phantom ID pre review queue
// a report.json) — flagy sa pritom nemenia.
func (l *AgentLoop) applyVerifierHardReject(ctx context.Context, in investigate.ExecutionInput, report *FinalReport, usedModel, producer string, parsed verifierVerdictPayload) {
	detail := "unknown evidence ids [" + strings.Join(unknownEvidenceIDs(parsed.CitationFailures), ", ") + "]; " + citationFailureSummary(parsed.CitationFailures)
	report.CitationFailures = parsed.CitationFailures
	// review finding (#218 nález 6/AK-6): hard reject je deterministický downgrade
	// PROVEN→UNRESOLVED → engine zníži modelom pridelenú confidence + zapíše dôvod.
	// review finding (#228, pravidlo 5): status + penalty + verdict_reason cez jediný
	// downgrade helper.
	DowngradeRootCause(report, StatusUnresolved, "downgrade: quorum hard reject",
		quorumDisagreementSegment(verifierVerdictRejected, withVerifierReason(detail, parsed.Reason)))
	report.VerifierVerdict = verifierVerdictRejected
	l.recordVerifierVerdict(ctx, verifierVerdictRejected)
	l.log.Warn("quorum_disagreement", map[string]any{
		quorumKeyVerifierModel:   usedModel,
		quorumKeyProducerModel:   producer,
		quorumKeyReason:          parsed.Reason,
		quorumKeyClassification:  verifierVerdictRejected,
		quorumKeyCitationCount:   len(parsed.CitationFailures),
		quorumKeyInvestigationID: in.InvestigationID,
	})
}

// quorumDisagreementSegment — jeden deterministický VerdictReason segment
// "quorum disagreement (classification=<c>): <detail>".
func quorumDisagreementSegment(classification, detail string) string {
	return "quorum disagreement (classification=" + classification + "): " + detail
}

// withVerifierReason — pripojí verifier reason k detailu, keď je neprázdny
// (prázdny reason nesmie nechať visiaci label).
func withVerifierReason(detail, reason string) string {
	if reason == "" {
		return detail
	}
	return detail + "; verifier reason: " + reason
}

// buildVerifierRequest — zloží LLMRequest pre verifier: system=buildVerifierPrompt
// (lowercase helper, testy in-package), single user message so statement +
// status=PROVEN + claims (text + evidence_ids) + evidence excerpts. MaxTokens=0
// (verify reťaz config wins per requirement), ReasoningEffort="" (requirement: žiadny
// reasoning knob pre verifier; deepseek thinking_token_budget nepoužívať).
//
// A1 (review finding) — feed je ADITÍVNE rozšírený (legacy telo bajtovo stabilné)
// per-claim quoted_evidence[] + derived_from[] (len neprázdne), nová sekcia
// ROOT_CAUSE_EVIDENCE_IDS (root_cause.evidence_ids) a HYPOTHESES (text + status
// + citácie). Nové sekcie idú ZA legacy obsah (excerpts), prázdne sa
// neemitujú → report bez nových dát renderuje presne starý feed.
func (l *AgentLoop) buildVerifierRequest(ctx context.Context, report *FinalReport) LLMRequest {
	var b strings.Builder
	b.WriteString("INDEPENDENT VERIFICATION REQUEST\n")
	b.WriteString("Lead root_cause status: PROVEN\n\n")
	b.WriteString("STATEMENT:\n")
	b.WriteString(report.RootCause.Statement)
	b.WriteString("\n\nCLAIMS:\n")
	if len(report.Claims) == 0 {
		b.WriteString("(none)\n")
	} else {
		for _, cl := range report.Claims {
			b.WriteString("- claim: " + cl.Text + "\n")
			b.WriteString(verifierFeedEvidenceLabel + joinOrNone(cl.EvidenceIDs) + "\n")
			writeClaimCitations(&b, cl)
		}
	}
	b.WriteString("\nEVIDENCE EXCERPTS:\n")
	// review finding (#235, AK-1): priorita v budgete — root_cause.evidence_ids a
	// claims[].derived_from PRED legacy claims[].evidence_ids. Prvých
	// verifierMaxExcerpts ID dostane excerpt; reálne ID za budgetom idú do
	// BUDGET sekcie bez excerptu (AK-2: nesmú byť unknown_evidence);
	// fantómové ID (store ich nepozná) sa v feede NEobjavia vôbec → verifier
	// ich klasifikuje ako unknown_evidence správne (AK-3).
	ids := verifierEvidenceIDs(report)
	// review finding Z-feed: čísla, ktoré claimy tvrdia — pre orezané excerpty sa
	// doplnia riadky surového dokazu s týmito číslami (Zadanie 3).
	numbers := verifierReportNumbers(report)
	overflow := ids
	if len(overflow) > verifierMaxExcerpts {
		overflow = overflow[verifierMaxExcerpts:]
	} else {
		overflow = nil
	}
	for _, eid := range ids[:len(ids)-len(overflow)] {
		b.WriteString("[evidence_id=")
		b.WriteString(eid)
		b.WriteString("]\n")
		b.WriteString(l.fetchEvidenceExcerpt(ctx, eid, numbers))
		b.WriteString("\n\n")
	}
	if len(overflow) > 0 {
		b.WriteString("... [truncated: ")
		b.WriteString(itoa(len(overflow)))
		b.WriteString(" more evidence excerpts]\n")
		l.recordVerifierFeedTruncated(ctx, verifierFeedTruncReasonExcerpts)
		writeBudgetListedEvidenceIDs(&b, l.budgetListedEvidenceIDs(ctx, overflow))
	}
	// A1 (review finding): nové sekcie AŽ za legacy obsahom (excerpts) — legacy
	// telo feedu tak zostáva bajtovo identické; prázdne sekcie sa neemitujú.
	writeRootCauseEvidenceIDs(&b, report.RootCause)
	writeVerifierHypotheses(&b, report.Hypotheses)
	return LLMRequest{
		System:          buildVerifierPrompt(),
		Messages:        []ChatMessage{{Role: roleUser, Content: b.String()}},
		MaxTokens:       0, // verify reťaz config wins (requirement); deepseek=4096
		ReasoningEffort: "",
	}
}

// budgetListedEvidenceIDs — review finding (#235, AK-1/AK-3): z ID za excerpt budgetom
// vráti tie, ktoré evidence store POZNÁ (Fetch bez chyby). Fantómové ID sa z
// feedu vynechajú úplne — verifier ich legitímne klasifikuje ako
// unknown_evidence (AK-3). nil fetcher → prázdny výsledok (konzervatívne: bez
// store sa existencia nedá potvrdiť). Gate defense (applyVerifierVerdict)
// počíta tú istú množinu deterministicky z reportu, takže shield nepracuje s
// verifier textom.
func (l *AgentLoop) budgetListedEvidenceIDs(ctx context.Context, overflow []string) []string {
	if l.fetch == nil {
		return nil
	}
	listed := make([]string, 0, len(overflow))
	for _, eid := range overflow {
		if _, _, err := l.fetch.Fetch(ctx, eid); err == nil {
			listed = append(listed, eid)
		}
	}
	return listed
}

// writeBudgetListedEvidenceIDs — review finding (#235, AK-1/AK-2): explicitná sekcia
// reálnych ID bez excerptu (budget). Prázdny zoznam → sekcia sa neemituje
// (žiadny prázdny label).
func writeBudgetListedEvidenceIDs(b *strings.Builder, ids []string) {
	if len(ids) == 0 {
		return
	}
	b.WriteString(verifierFeedBudgetLabel + "\n")
	for _, eid := range ids {
		b.WriteString(eid + "\n")
	}
}

// writeClaimCitations — A1 (review finding): per-claim quoted_evidence[] +
// derived_from[] do CLAIMS bloku (za legacy evidence_ids riadok). Emitujú sa
// IBA neprázdne polia (omit-when-empty): frozen korpus derived_from nemá a
// quoted_evidence má prázdne → legacy riadky claimov zostávajú bajtovo rovnaké.
func writeClaimCitations(b *strings.Builder, cl Claim) {
	if len(cl.QuotedEvidence) > 0 {
		b.WriteString(verifierFeedQuotedLabel + quotedList(cl.QuotedEvidence) + "\n")
	}
	if len(cl.DerivedFrom) > 0 {
		b.WriteString(verifierFeedDerivedLabel + strings.Join(cl.DerivedFrom, ", ") + "\n")
	}
}

// writeRootCauseEvidenceIDs — A1 (review finding): root_cause.evidence_ids v
// explicitnom riadku (verifier doteraz videl len claims[].evidence_ids).
// Prázdny zoznam → sekcia sa neemituje (žiadny prázdny label).
func writeRootCauseEvidenceIDs(b *strings.Builder, rc RootCause) {
	if len(rc.EvidenceIDs) == 0 {
		return
	}
	b.WriteString(verifierFeedRootCauseLabel + " " + strings.Join(rc.EvidenceIDs, ", ") + "\n")
}

// writeVerifierHypotheses — A1 (review finding): hypotheses[] (text + status +
// citácie) ako nová záverečná sekcia feedu. quoted_evidence sa emituje len keď
// ho hypotéza nesie (frozen korpus má prázdne polia → legacy feed bez zmeny).
func writeVerifierHypotheses(b *strings.Builder, hyps []Hypothesis) {
	if len(hyps) == 0 {
		return
	}
	b.WriteString(verifierFeedHypothesesLabel + "\n")
	for _, h := range hyps {
		b.WriteString(verifierFeedHypothesisLabel + h.Text + "\n")
		b.WriteString(verifierFeedStatusLabel + h.Status + "\n")
		b.WriteString(verifierFeedEvidenceLabel + joinOrNone(h.EvidenceIDs) + "\n")
		if len(h.QuotedEvidence) > 0 {
			b.WriteString(verifierFeedQuotedLabel + quotedList(h.QuotedEvidence) + "\n")
		}
	}
}

// buildVerifierPrompt — systémový prompt pre quorum verifiera (F-404) v režime
// CITATION-ONLY (review finding A2/A5). Lowercase helper (testy in-package
// nie exportovaný seam).
//
// A2 (#204): verifier overuje VÝHRADNE citácie — či sa tvrdenia, fakty a čísla
// naozaj nachádzajú v dodanej evidencii. Kauzalitu NEHODNOTÍ vôbec; prompt
// explicitne forbídne jej tri typické zamietacie dôvody (mechanism not proven /
// only correlation / causal chain not derivable) a definuje presne päť druhov
// citačných zlyhaní. Pravidlo polarity prázdneho výsledku je prevzaté verbatim
// z #205 P-2 (0 series = séria neexistuje, NIE hodnota 0).
//
// A5 (#204): vety "REFUTE or CONFIRM the conclusion", "prefer rejected" a
// "claims are not derivable" ODSTRÁNENÉ — nútili verifiera hľadať kauzálny
// dôkaz, ktorý korelačný A1 feed (claims + excerpts + ROOT_CAUSE_EVIDENCE_IDS +
// HYPOTHESES) nikdy nenesie.
//
// #146/L1 prompt hygiene (nezmenené): produkčný verifier je ADVERSARIAL; veta
// "context is seeded/golden-sourced …" sa NESMIE vrátiť (phantom-claims pasca
// 117002c0) — buildVerifierPrompt je jediný prompt pre všetky režimy.
// CORROBORATION NORM riadky (near-verbatim + hostnames/error codes/timestamps)
// ostávajú verbatim (produkčne platné, A5 ich výslovne zachováva).
func buildVerifierPrompt() string {
	return strings.Join([]string{
		"You are an INDEPENDENT VERIFIER in an observability root-cause investigation.",
		"Your single task: check CITATIONS ONLY — whether the claims, facts and numbers",
		"below are actually present in the provided evidence.",
		"You do NOT judge causality and you do NOT judge whether the mechanism is",
		"plausible; causal adjudication is out of scope for you.",
		"Do not introduce new hypotheses and do not speculate beyond the evidence.",
		"",
		verifierCitationFailureKinds(),
		"",
		verifierRejectionPolicy(),
		"",
		"WHAT YOU RECEIVE: STATEMENT, CLAIMS (each with evidence_ids, quoted_evidence",
		"and derived_from), EVIDENCE EXCERPTS keyed by [evidence_id=...],",
		"BUDGET-LISTED EVIDENCE IDS (real IDs without excerpt due to budget),",
		"ROOT_CAUSE_EVIDENCE_IDS and HYPOTHESES with status plus citations.",
		"",
		verifierOutputContract(),
	}, "\n")
}

// verifierCitationFailureKinds — päť druhov citačných zlyhaní + grounding čísel
// v quote ∪ excerptoch claimu (DEF-1). Riadky promptu, verbatim.
func verifierCitationFailureKinds() string {
	return strings.Join([]string{
		"CITATION FAILURE KINDS (report these identifiers verbatim; nothing else):",
		"- missing_quote: the claim asserts a fact but carries no quote for it.",
		"- quote_does_not_support: the quoted text does not contain the asserted fact.",
		// review finding remediácia DEF-1 (#204 §4): number check je grounded v quote ∪
		// excerptoch claimu — číslo podložené excerptom, ale chýbajúce v quote
		// snippets, NIE je citačné zlyhanie (false-degraded m3-exit-check).
		"- number_not_in_quote: a number in the claim appears in NEITHER its own quote",
		"  NOR the EVIDENCE EXCERPTS blocks ([evidence_id=...]) provided for that claim's",
		"  evidence_ids — i.e. the number is unsupported by any of the claim's evidence.",
		"- unknown_evidence: a referenced evidence_id is absent from the feed entirely.",
		"  An ID listed under BUDGET-LISTED EVIDENCE IDS is NOT unknown_evidence: it",
		"  is real evidence whose excerpt was omitted only due to the excerpt budget.",
		"- statement_fact_not_in_evidence: a fact in STATEMENT is backed by no evidence.",
		"",
		"A number that is present in the underlying evidence excerpt but missing from the",
		"quoted snippet is NOT a citation failure: quote-selection completeness is not",
		"your concern, grounding is.",
	}, "\n")
}

// verifierRejectionPolicy — čo NESMIE byť dôvodom zamietnutia (kauzálne dôvody),
// CORROBORATION NORM a polarita prázdneho výsledku (#205 P-2). Riadky promptu, verbatim.
func verifierRejectionPolicy() string {
	return strings.Join([]string{
		"FORBIDDEN REASONS — never reject for any of these:",
		"- mechanism not proven",
		"- only correlation",
		"- causal chain not derivable",
		"A correlation that is really quoted passes. Reject ONLY on a citation failure",
		"kind from the list above.",
		"",
		"CORROBORATION NORM (authoritative): near-verbatim quoting of the stored",
		"evidence excerpts IS valid corroboration when the evidence itself contains",
		"corroborating detail (hostnames, error codes, timestamps). Claims restating",
		"such detail remain valid corroboration; do NOT reject solely because",
		"excerpts restate the evidence.",
		"",
		"EMPTY-RESULT POLARITY (authoritative):",
		"A `metric == N` query that returns 0 series REFUTES N; a `metric != N` query",
		"returning 0 series is uninformative (it neither refutes nor supports N).",
		"0 series = series does not exist, NOT value 0.",
		"Every objection you raise MUST carry the evidence_id of its own claim; an",
		"objection without its own evidence_id is `unsupported`, not `contradicted`.",
	}, "\n")
}

// verifierOutputContract — JSON kontrakt odpovede verifiera. Riadky promptu, verbatim.
func verifierOutputContract() string {
	return strings.Join([]string{
		"Answer with EXACTLY one strict JSON object (no prose, no markdown).",
		"verdict is approved or rejected; citation_failures lists every failed citation.",
		`{"verdict": "approved", "reason": "one-line justification"}`,
		`{"verdict": "rejected", "reason": "one-line justification", "citation_failures": [{"claim_index": 0, "evidence_id": "01900000-0000-7000-8000-0000000000aa", "kind": "missing_quote", "quote": "exact quoted text"}]}`,
		`- "claim_index": 0-based index of the claim in CLAIMS.`,
		`- "evidence_id": the evidence the failed citation points at.`,
		`- "kind": one of the five citation failure kinds above.`,
		`- "quote": the quote that failed, or "" when no quote was given.`,
	}, "\n")
}

// verifierEvidenceIDs — unique evidence IDs v poradí, ktoré rozhoduje o
// excerpt budgete (verifierMaxExcerpts, spoločný). Poradie má dve vetvy
// (review finding #238, AK-2)
//
//  1. Report NESIE aspoň jedno neprázdne claims[].derived_from → #235
//     (review finding) priorita: root_cause.evidence_ids → claims[].derived_from →
//     legacy claims[].evidence_ids. Derived ID nesú odvodené claimy; bez
//     excerptu by ich verifier klasifikoval ako unknown_evidence (falošný
//     hard reject, probe G2).
//  2. Report derived_from NEMÁ → pre-#235 poradie (S5 #204): claims[].evidence_ids
//     → root_cause.evidence_ids → claims[].derived_from (prázdne, no-op).
//     #235 aplikovalo rc-prioritu plošne, takže na necieľových reportoch
//     rc ID vytlačili legacy claim ID z excerpt budgetu do BUDGET-LISTED a
//     zmenili vstup verifiera (probe D: e5–e7 displaced); pre tieto reporty
//     neexistuje dôvod meniť zabehnuté feed poradie.
//
// Poradie je deterministické (claim poradie + derived_from poradie, prvé
// výskyty vyhrávajú); prázdne ID preskočené. Budget, BUDGET-LISTED sekcia a
// gate shield ostávajú nezmenené — mení sa len poradie kandidátov.
func verifierEvidenceIDs(report *FinalReport) []string {
	seen := make(map[string]bool)
	var out []string
	if reportHasDerivedFrom(report) {
		out = appendUniqueIDs(out, seen, report.RootCause.EvidenceIDs)
		for _, cl := range report.Claims {
			out = appendUniqueIDs(out, seen, cl.DerivedFrom)
		}
	} else {
		for _, cl := range report.Claims {
			out = appendUniqueIDs(out, seen, cl.EvidenceIDs)
		}
		out = appendUniqueIDs(out, seen, report.RootCause.EvidenceIDs)
	}
	for _, cl := range report.Claims {
		out = appendUniqueIDs(out, seen, cl.EvidenceIDs)
	}
	return out
}

// reportHasDerivedFrom — true keď report nesie aspoň jedno NEPRÁZDNE
// claims[].derived_from ID (review finding #238, AK-2): jediná podmienka, ktorá zapína
// #235 rc-prioritu. Prázdny reťazec v derived_from nenúti poradie meniť.
func reportHasDerivedFrom(report *FinalReport) bool {
	for i := range report.Claims {
		for _, id := range report.Claims[i].DerivedFrom {
			if id != "" {
				return true
			}
		}
	}
	return false
}

// appendUniqueIDs — dedup append do poradia ID (prvé výskyty vyhrávajú,
// prázdne ID preskočené); spoločný mechanizmus oboch vetiev
// verifierEvidenceIDs.
func appendUniqueIDs(out []string, seen map[string]bool, ids []string) []string {
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// fetchEvidenceExcerpt — EvidenceFetcher.Fetch(eid), orezaný TAIL-KEEP na
// verifierExcerptMax RUN (freshest-first, issues #144). nil fetcher / chyba →
// krátky záznam (verifier dostane signál, nie prázdny úsek).
//
// review finding S8 (D3 + W4): bounded excerpt nesie JSON príznak orezania
// (truncated/total/shown, jednotka RUNY) HNED ZA zmrazenou review finding runovou
// hlavičkou — tail-keep orezáva HEAD, takže príznak pred hlavičkou by zanikol
// s orezaným začiatkom; kompletný excerpt nesie truncated=false (R2).
//
// review finding Z-feed (Zadanie 3): keď je excerpt OREZANÝ, dopĺňajú sa riadky
// surového dokazu obsahujúce čísla z claimov, ktoré v excерpte chýbajú —
// verifier bez plného textu nesmie tvrdiť "number appears in neither"
// (false positive number_not_in_quote). Neorezaný excerpt sa NEMENÍ
// (bajtová stabilita feedu pre malé dôkazy).
func (l *AgentLoop) fetchEvidenceExcerpt(ctx context.Context, eid string, numbers []string) string {
	if l.fetch == nil {
		return "(evidence unavailable: fetcher not wired)"
	}
	// requirement S2: Fetch nesie aj zdrojovú query; verifier excerpt
	// používa len raw (tail-keep) — zdrojová identita tu nie je treba.
	raw, _, err := l.fetch.Fetch(ctx, eid)
	if err != nil {
		return "(evidence " + eid + " fetch failed: " + err.Error() + ")"
	}
	full := string(raw)
	excerpt, truncated := textutil.RenderBoundedTailFlagRunesJSON(full, verifierExcerptMax)
	if !truncated || len(numbers) == 0 {
		return excerpt
	}
	return excerpt + numberLineBlock(full, excerpt, numbers)
}

// Verifier excerpt number-line extension (review finding Z-feed) — stropy držia
// doplnok bounded: feed nesmie narásť nad rozpočet excerptu.
const (
	// verifierExcerptNumberLineMax — max počet doplnených riadkov na excerpt.
	verifierExcerptNumberLineMax = 8
	// verifierExcerptNumberRunesMax — max RUN doplnku na excerpt.
	verifierExcerptNumberRunesMax = 2048
	// verifierExcerptNumberLineRunes — max RUN jedného doplneného riadku
	// (surový riadok dokazu môže byť celý JSON blob).
	verifierExcerptNumberLineRunes = 400
	// verifierFeedNumberLinesLabel — labely sekcie doplnených riadkov (single
	// source pre builder aj testy).
	verifierFeedNumberLinesLabel = "\nASSERTED-NUMBER LINES (from full evidence; excerpt truncated):"
)

// numberLineBlock — doplnok k orezanému excerptu: pre každé číslo claimu,
// ktoré v excерpte NIE JE, prvý riadok surového dokazu s tým číslom. Determin-
// istické poradie (poradie čísel), bounded počtom riadkov aj runmi. Prázdny
// výsledok = číslo v excерpte je alebo v dokaze nie je → excerpt bez zmeny.
func numberLineBlock(full, excerpt string, numbers []string) string {
	var b strings.Builder
	runes := 0
	added := 0
	for _, n := range numbers {
		if added >= verifierExcerptNumberLineMax {
			break
		}
		if strings.Contains(excerpt, n) || strings.Contains(b.String(), n) {
			continue
		}
		line, ok := firstLineContaining(full, n)
		if !ok {
			continue
		}
		entry := "\n- " + n + ": " + truncateChars(line, verifierExcerptNumberLineRunes)
		if w := len([]rune(entry)); runes+w > verifierExcerptNumberRunesMax {
			break
		} else {
			runes += w
		}
		if added == 0 {
			b.WriteString(verifierFeedNumberLinesLabel)
		}
		b.WriteString(entry)
		added++
	}
	return b.String()
}

// firstLineContaining — prvý riadok textu obsahujúci podreťazec (trimovaný;
// CRLF-safe). Druhá hodnota = našlo sa (inak volajúci riadok preskočí).
func firstLineContaining(text, needle string) (string, bool) {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, needle) {
			return strings.TrimSpace(strings.TrimSuffix(line, "\r")), true
		}
	}
	return "", false
}

// verifierReportNumbers — čísla, ktoré report v claimoch TVRDÍ (deterministické
// poradie claimov + poradie prvých výskytov, dedup). Strop
// verifierExcerptNumberTokensMax drží doplnok feedu bounded. Prázdny report =
// nil (feed bez zmeny).
func verifierReportNumbers(report *FinalReport) []string {
	if report == nil {
		return nil
	}
	out := make([]string, 0, 8)
	seen := make(map[string]bool, 8)
	for i := range report.Claims {
		for _, n := range verifierNumbersInText(report.Claims[i].Text) {
			if seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, n)
			if len(out) == verifierExcerptNumberTokensMax {
				return out
			}
		}
	}
	return out
}

// verifierExcerptNumberTokensMax — strop počtu číselných tokenov, ktoré sa
// hľadajú v surovom dokaze (bounded práca aj doplnok; deterministic first-N).
const verifierExcerptNumberTokensMax = 16

// quorumVerifierFailedSegmentPrefix — verdict_reason prefix verifier-failed
// vetvy (review finding #218 nález 2/AK-2): kvórum neprebehlo (budget/token/transport/
// parse), takže konzument musí vidieť dôvod, prečo report nemá verifier
// verdict — nie tichý degraded stav. Rovnaký ';'-join štýl ako
// quorumDisagreementSegment.
const quorumVerifierFailedSegmentPrefix = "quorum verifier failed: "

// verifierFailed — unitárna verifier-failed vetva (requirement): verdict "" (NULL
// row), degraded=true, PROVEN zostáva (never-empty invariant), VerdictReason
// nesie dôvod zlyhania (review finding #218 nález 2), WARN quorum_verifier_failed
// {reason}. Volané pri budget/token/transport/parse zlyhaní — žiadny retry
// (mini-cap 1 call hard rule).
func (l *AgentLoop) verifierFailed(report *FinalReport, in investigate.ExecutionInput, reason string) {
	report.VerifierVerdict = ""
	report.Degraded = true
	report.DegradedKind = DegradedKindVerifierFailed
	appendVerdictReason(report, quorumVerifierFailedSegmentPrefix+reason)
	l.log.Warn("quorum_verifier_failed", map[string]any{
		quorumKeyReason:          reason,
		quorumKeyInvestigationID: in.InvestigationID,
	})
}

// VerifierCitationFailure — A3 (review finding): jedna citačná chyba z verifier
// odpovede, presne podľa JSON kontraktu buildVerifierPrompt (claim_index,
// evidence_id, kind, quote). Kind ∈ päť druhov z promptu; unknown_evidence =
// AK-3 hard reject (phantom evidence ID, žiadna review cesta).
type VerifierCitationFailure struct {
	ClaimIndex int    `json:"claim_index"`
	EvidenceID string `json:"evidence_id"`
	Kind       string `json:"kind"`
	Quote      string `json:"quote"`
}

// verifierVerdictPayload — parsed verifier odpoveď (A3): verdict + reason +
// citation_failures[]. Staré odpovede bez citation_failures → nil slice, žiadna
// chyba (backward compat: json.Unmarshal chýbajúci kľúč ignoruje).
type verifierVerdictPayload struct {
	Verdict          string                    `json:"verdict"`
	Reason           string                    `json:"reason"`
	CitationFailures []VerifierCitationFailure `json:"citation_failures"`
}

// parseVerifierVerdict — strict JSON {verdict, reason, citation_failures}.
// Vracia trimovaný payload; verdict "" keď JSON nevalidné alebo pole chýba →
// caller ide conformance-guard/verifier-failed vetvou. reason prázdny ak pole
// neprítomné. Chýbajúce citation_failures → nil slice (backward compat).
func parseVerifierVerdict(content string) verifierVerdictPayload {
	var p verifierVerdictPayload
	if err := json.Unmarshal([]byte(strings.TrimSpace(content)), &p); err != nil {
		return verifierVerdictPayload{}
	}
	p.Verdict = strings.TrimSpace(p.Verdict)
	p.Reason = strings.TrimSpace(p.Reason)
	for i := range p.CitationFailures {
		p.CitationFailures[i].EvidenceID = strings.TrimSpace(p.CitationFailures[i].EvidenceID)
		p.CitationFailures[i].Kind = strings.TrimSpace(p.CitationFailures[i].Kind)
		p.CitationFailures[i].Quote = strings.TrimSpace(p.CitationFailures[i].Quote)
	}
	return p
}

// hasUnknownEvidenceFailure — A4 bunka (5)/AK-3: ktorýkoľvek failure s kind
// unknown_evidence zhadzuje záver na UNRESOLVED (phantom evidence ID).
func hasUnknownEvidenceFailure(failures []VerifierCitationFailure) bool {
	for i := range failures {
		if failures[i].Kind == verifierCitationKindUnknownEvidence {
			return true
		}
	}
	return false
}

// unknownEvidenceIDs — distinct evidence_id z unknown_evidence failures
// (forenzná stopa do VerdictReason; poradie výskytu zachované).
func unknownEvidenceIDs(failures []VerifierCitationFailure) []string {
	seen := make(map[string]bool, len(failures))
	out := make([]string, 0, len(failures))
	for i := range failures {
		f := failures[i]
		if f.Kind != verifierCitationKindUnknownEvidence || seen[f.EvidenceID] {
			continue
		}
		seen[f.EvidenceID] = true
		out = append(out, f.EvidenceID)
	}
	return out
}

// budgetListedUnknownEvidenceIDs — review finding (#235, AK-2): vráti tie verifierom
// nahlásené unknown_evidence ID, ktoré sú REÁLNE (evidence store ich pozná) a
// ostali za excerpt budgetom — feed ich uviedol v BUDGET sekcii. Množina sa
// počíta deterministicky z reportu + store, nikdy z verifier textu. Prázdny
// výsledok = žiadny shield (AK-3 phantom cesta zostáva nezmenená).
func (l *AgentLoop) budgetListedUnknownEvidenceIDs(ctx context.Context, report *FinalReport, failures []VerifierCitationFailure) []string {
	reported := make(map[string]bool)
	for _, id := range unknownEvidenceIDs(failures) {
		reported[id] = true
	}
	ids := verifierEvidenceIDs(report)
	if len(ids) <= verifierMaxExcerpts || len(reported) == 0 {
		return nil
	}
	candidates := make([]string, 0, len(ids)-verifierMaxExcerpts)
	for _, eid := range ids[verifierMaxExcerpts:] {
		if reported[eid] {
			candidates = append(candidates, eid)
		}
	}
	return l.budgetListedEvidenceIDs(ctx, candidates)
}

// withoutUnknownEvidenceIDs — kópia failures bez unknown_evidence záznamov pre
// shielded (budget-listed) ID; zvyšné failures idú tabuľkou pravdy bez zmeny.
// Poradie pôvodných failures sa zachováva.
func withoutUnknownEvidenceIDs(failures []VerifierCitationFailure, shielded []string) []VerifierCitationFailure {
	drop := make(map[string]bool, len(shielded))
	for _, id := range shielded {
		drop[id] = true
	}
	kept := make([]VerifierCitationFailure, 0, len(failures))
	for _, f := range failures {
		if f.Kind == verifierCitationKindUnknownEvidence && drop[f.EvidenceID] {
			continue
		}
		kept = append(kept, f)
	}
	return kept
}

// citationFailureSummary — deterministický one-line súhrn failures pre
// VerdictReason: "N citation failure(s): claim_index=K kind=... evidence_id=...".
func citationFailureSummary(failures []VerifierCitationFailure) string {
	parts := make([]string, 0, len(failures))
	for i := range failures {
		f := failures[i]
		parts = append(parts, "claim_index="+itoa(f.ClaimIndex)+" kind="+f.Kind+evidenceIDSegmentPrefix+f.EvidenceID)
	}
	return itoa(len(failures)) + " citation failure(s): " + strings.Join(parts, "; ")
}

// chainAllModels — true keď KAŽDÝ člen reťaze (po trime) je model, teda nech
// beží ktorýkoľvek člen, volanie pristane na tomto modeli (#204 note 8341
// item 3: skip kvóra len pri all-member kolízii, nie pri jednom fallback člene).
func chainAllModels(chain []string, model string) bool {
	if len(chain) == 0 {
		return false
	}
	for _, m := range chain {
		if strings.TrimSpace(m) != model {
			return false
		}
	}
	return true
}

// trimmedModels — orezaní členovia reťaze (len na logovaciu čitateľnosť).
func trimmedModels(chain []string) []string {
	out := make([]string, 0, len(chain))
	for _, m := range chain {
		out = append(out, strings.TrimSpace(m))
	}
	return out
}

// joinOrNone — comma-join reťazcov; prázdne → "none" (citácie v prompte).
func joinOrNone(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// truncateChars — orež reťazec na maxChars RUN (nie bajtov) + marker; krátky
// reťazec alebo maxChars<=0 vracia vstup nezmenený.
func truncateChars(s string, maxChars int) string {
	if maxChars <= 0 || len([]rune(s)) <= maxChars {
		return s
	}
	return string([]rune(s)[:maxChars]) + "... [excerpt truncated]"
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4b: verifier request dostáva Role=RoleVerify — bounded role label pre gnothective_llm_empty_output_total{model,role}; NIE je súčasťou wire requestu)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: precheck skipne kvórum len pri all-member kolízii — chainContainsModel → chainAllModels)
// Generated/modified by AI Ornith Agent v1.0, used model gti-litellm/ornith-1.0
