package main

// Report gate core: statement grounding, the gate result body and its diagnostics,
// quote-support flags, elimination grounding and label-mismatch repair.

// Wiretové adaptéry agent loop zásobníka (requirements
// dispatch F Step 8; #25/#26/#32/#33). Jediné miesto, kde core
// porty (investigate.Executor/DeadLetterSink, agentloop.Evidence*/ReportSink)
// stretnú store repository — vrstvenie §4.5: adaptéry žijú v cmd
// core nesmie importovať store (D5).
//
// Disciplina: wiring-only. Žiadna business logika v adaptéroch — len mapovanie
// polí + nevyhnutná ochrana zápisu (jsonb-safe obálka, DS-08 truncácia je
// volanie agentloop pomôcky, nie lokálna logika).
//
// Per-investigation väzba: agentloop.EvidenceRecorder port NENESIE
// investigation_id (loop.go:81). Recorder sa preto viaže per-run —
// investigationExecutor stavia AgentLoop na každú investigáciu zvlášť
// (čistá konštrukcia, žiadny I/O) a recorder dostane ID do closure.
// Zdieľané zostávajú len stateless závislosti (LLM klient, fetcher, report
// sink, slot allocator).

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// labelMismatchRepairReason — P-3: menovka reasonu label_mismatch
// (D5: agentloop konštantu neexportuje; hodnota je zhodná s
// agentloop.repairReasonLabelMismatch — pin v
// citation_repair_label_mismatch_test.go).
const labelMismatchRepairReason = "label_mismatch"

// labelSelectorPattern — P-3: PRESNÝ label selector `{label="value"}` (jeden
// pár, dvojité úvodzovky, obyčajné =). Regex matchery (`=~`), negácie (`!=`)
// ani viacpárové selektory sa nehintujú — návod nesmie predpisovať prepis,
// ktorý by nebol presnou substitúciou hodnoty.
var labelSelectorPattern = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)="([^"]*)"\}`)

// labelSelector — jeden presný `{label="value"}` nález v claim texte.
type labelSelector struct {
	raw   string // celý selector vrátane zátvoriek
	label string
	value string
}

// exactLabelSelectors — všetky presné `{label="value"}` selektory claim textu
// (duplikáty odstránené, poradie prvého výskytu).
func exactLabelSelectors(text string) []labelSelector {
	matches := labelSelectorPattern.FindAllStringSubmatch(text, -1)
	out := make([]labelSelector, 0, len(matches))
	seen := make(map[string]bool, len(matches))
	for _, m := range matches {
		if seen[m[0]] {
			continue
		}
		seen[m[0]] = true
		out = append(out, labelSelector{raw: m[0], label: m[1], value: m[2]})
	}
	return out
}

// labelMismatchHint — P-3 PRECONDITION: ak investigation evidencia
// obsahuje loki_label_values(label) a claim v presnom selektore používa
// hodnotu, ktorá v jeho výsledku NIE je, claim sa vráti agentovi na prepis
// (reason label_mismatch) — nikdy hard-reject. Single-source: hodnoty aj
// navrhované náhrady pochádzajú VÝHRADNE z toho istého evidence riadku.
// Best-effort: chýbajúca/neparsovateľná evidencia = žiadny hint.
//
// P-3 rezíduum (note 7344): detekcia už NIE je vypnutá na PASS
// verdikte — kritériá sú IDENTICKÉ pre PASS aj non-PASS a rozhoduje až odpoveď:
// non-PASS → tento repair hint, PASS → report-only flag LabelMismatchPass
// (applyLabelMismatchPassFlags; PASS verdikty citationRepairHints preskakuje).
func (a *reportSinkAdapter) labelMismatchHint(ctx context.Context, investigationID string, cl agentloop.Claim, v citation.Verdict) (agentloop.GateRepairHint, bool) {
	if a.evidence == nil {
		return agentloop.GateRepairHint{}, false
	}
	sel, ev, ok := labelMismatchIn(cl, a.labelMismatchRows(ctx, investigationID))
	if !ok {
		return agentloop.GateRepairHint{}, false
	}
	return labelRewriteHint(ev, sel, cl, v)
}

// labelMismatchRows — P-3 rezíduum (note 7344): evidence riadky
// investigácie pre label-mismatch sken (single-source báza pre hint aj flag).
// Best-effort: neplatné ID alebo store chyba = nil (žiadny hint/flag) — rovnaká
// kultúra ako pôvodné telo labelMismatchHint.
func (a *reportSinkAdapter) labelMismatchRows(ctx context.Context, investigationID string) []store.Evidence {
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil
	}
	rows, lerr := a.evidence.ListByInvestigation(ctx, invID)
	if lerr != nil {
		a.log.Warn("citation_repair_lookup_failed", map[string]any{
			"investigation_id": investigationID, "err": lerr.Error(),
		})
		return nil
	}
	return rows
}

// labelMismatchIn — P-3 rezíduum (note 7344): prvý label-mismatch
// claimu voči evidence riadkom. Kritérium je VERDIKT-AGNOSTICKÉ (rovnaké pre
// PASS aj non-PASS): časť claimu musí byť presný `{label="value"}` selector a
// existovať musí riadok loki_label_values TOHTO labelu, ktorého zoznam hodnôt
// selektovanú hodnotu NEOBSAHUJE.
func labelMismatchIn(cl agentloop.Claim, rows []store.Evidence) (labelSelector, store.Evidence, bool) {
	for _, sel := range exactLabelSelectors(cl.Text) {
		for _, ev := range rows {
			if _, _, ok := labelMismatchEvidence(ev, sel); ok {
				return sel, ev, true
			}
		}
	}
	return labelSelector{}, store.Evidence{}, false
}

// applyLabelMismatchPassFlags — P-3 rezíduum (note 7344): PASS claim
// s label-mismatchom (detekcia labelMismatchIn — identické kritériá ako non-PASS
// repair vetva) dostane report-only flag LabelMismatchPass, viditeľný per claim
// v report.json. NIKDY repair hint, repair turn ani spotreba repair budgetu
// (citationRepairHints PASS verdikty preskakuje, runCitationRepairPass pri
// gate-PASS nebeží). Verdict ani evidence sa NEMENIA — flag je review-only.
// Beží PRED ApplyDowngrade: ClaimIndex verdiktov je index do pôvodného claims[].
func (a *reportSinkAdapter) applyLabelMismatchPassFlags(ctx context.Context, investigationID string, report agentloop.FinalReport, verdicts []citation.Verdict) agentloop.FinalReport {
	if a.evidence == nil {
		return report
	}
	var rows []store.Evidence
	loaded := false
	for _, v := range verdicts {
		if !v.Pass || v.ClaimIndex < 0 || v.ClaimIndex >= len(report.Claims) {
			continue
		}
		// Bez presného selektora claim nemôže mať label-mismatch — store sa
		// vtedy nečíta vôbec (PASS-only reporty bez labelov: žiadny nový I/O).
		if !labelSelectorPattern.MatchString(report.Claims[v.ClaimIndex].Text) {
			continue
		}
		if !loaded {
			rows = a.labelMismatchRows(ctx, investigationID)
			loaded = true
		}
		if _, _, ok := labelMismatchIn(report.Claims[v.ClaimIndex], rows); ok {
			report.Claims[v.ClaimIndex].LabelMismatchPass = true
		}
	}
	return report
}

// labelMismatchPassCleanClaims — P-3 rezíduum (note 7344): kópia
// claims s vynulovaným report-only flagom. Dve garancie naraz: (a) model nemôže
// flag podstrčiť vstupom claims[] a re-gate nezačne so zastaraným flagom (jediný
// writer je adaptér pri gate čase), (b) pôvodný draft volajúceho zostane
// nedotknutý — repair turn marshal-uje draft do modelu, flag do promptu nepatrí.
func labelMismatchPassCleanClaims(claims []agentloop.Claim) []agentloop.Claim {
	if claims == nil {
		return nil // tvar report.json sa nemení (nil zostáva nil)
	}
	out := make([]agentloop.Claim, len(claims))
	for i, cl := range claims {
		cl.LabelMismatchPass = false
		out[i] = cl
	}
	return out
}

// labelMismatchEvidence — P-3 rezíduum (note 7344): detekčné
// kritérium label-mismatchu pre JEDEN selector a JEDEN evidence riadok
// (verdikt-agnostické, zdieľané hint aj flag vetvou): riadok musí byť
// loki_label_values TOHTO labelu a hodnota zo selektora v množine CHÝBAŤ
// (prítomná hodnota = zhoda, žiadny nález). Vracia excerpt (bounded zoznam
// hodnôt) + presné náhrady z TOHO ISTÉHO riadku (single-source whitelist).
func labelMismatchEvidence(ev store.Evidence, sel labelSelector) (string, []string, bool) {
	if ev.Tool != toolLokiLabelValues || !lokiLabelMatches(ev.Query, sel.label) {
		return "", nil, false
	}
	text := lokiLabelValuesText(ev.RawResult)
	values := splitEvidenceLines(text)
	if len(values) == 0 || slices.Contains(values, sel.value) {
		return "", nil, false
	}
	excerpt := citation.BoundedExcerpt(text)
	return excerpt, labelReplacements(sel.label, splitEvidenceLines(excerpt)), true
}

// labelRewriteHint — jeden selector proti jednému evidence riadku: riadok
// musí byť loki_label_values TOHTO labelu a hodnota musí v množine CHÝBAŤ
// (prítomná hodnota = zhoda, žiadny hint). Excerpt = zoznam hodnôt (bounded).
func labelRewriteHint(ev store.Evidence, sel labelSelector, cl agentloop.Claim, v citation.Verdict) (agentloop.GateRepairHint, bool) {
	excerpt, replacements, ok := labelMismatchEvidence(ev, sel)
	if !ok {
		return agentloop.GateRepairHint{}, false
	}
	return agentloop.GateRepairHint{
		ClaimIndex:      v.ClaimIndex,
		Ratio:           v.Ratio,
		EvidenceID:      ev.ID.String(),
		Reason:          labelMismatchRepairReason,
		EvidenceExcerpt: excerpt,
		QuotedEvidence:  append([]string(nil), cl.QuotedEvidence...),
		LabelRewrite: &agentloop.GateRepairLabelRewrite{
			Selector:     sel.raw,
			Replacements: replacements,
		},
	}, true
}

// lokiLabelMatches — query riadku loki_label_values je JSON argumentov
// ({"label":"app"}); iný tvar = riadok sa preskakuje (best-effort).
func lokiLabelMatches(query, label string) bool {
	var args struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal([]byte(query), &args); err != nil {
		return false
	}
	return args.Label == label
}

// lokiLabelValuesText — raw_result riadku je jsonb obálka {"text":…}
// (jsonbSafeEvidence); iný tvar → "" (riadok sa preskakuje).
func lokiLabelValuesText(raw []byte) string {
	var env struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return ""
	}
	return env.Text
}

// splitEvidenceLines — hodnoty po riadkoch (trim, bez prázdnych riadkov).
func splitEvidenceLines(text string) []string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}

// labelReplacements — presné selektory `{label="hodnota"}` pre hodnoty
// viditeľné vo výreze (whitelist prijme iba tieto substitúcie).
func labelReplacements(label string, values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		out = append(out, "{"+label+"="+strconv.Quote(v)+"}")
	}
	return out
}

// crossWiredCandidates — S-D (AK-2): evidence záznamy investigácie
// (iní než citovaný), ktorých entity-view obsahuje nejaký quoted snippet
// BYTE-VERBATIM (substring). Návrh re-mapu: quote existuje, len bol pripojený
// k zlému evidence_id. Lookup je-best-effort (store chyba → WARN + žiadny
// kandidát; repair turn beží aj bez kandidátov). Containment proti VIEW (nie
// plnému raw) drží paritu s gate: re-map na kandidáta, ktorého quote vidí
// gate, štrukturálne PASSne re-gate.
func (a *reportSinkAdapter) crossWiredCandidates(ctx context.Context, investigationID, citedID string, quotes []string) []agentloop.GateRepairCandidate {
	if len(quotes) == 0 || a.evidence == nil {
		return nil
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil
	}
	rows, lerr := a.evidence.ListByInvestigation(ctx, invID)
	if lerr != nil {
		a.log.Warn("citation_repair_lookup_failed", map[string]any{
			"investigation_id": investigationID, "err": lerr.Error(),
		})
		return nil
	}
	view := evidenceStoreView{repo: a.evidence}
	var out []agentloop.GateRepairCandidate
	for _, ev := range rows {
		if len(out) >= maxCitationHintCandidates {
			break
		}
		id := ev.ID.String()
		if id == "" || id == citedID {
			continue
		}
		raw := string(view.material(ev).Raw)
		if q, idx := citation.FirstContainedQuote(raw, quotes); idx >= 0 {
			out = append(out, agentloop.GateRepairCandidate{
				EvidenceID: id,
				Excerpt:    citation.LineWindowExcerpt(raw, idx, len(q)),
			})
		}
	}
	return out
}

// statementGroundingEnforce — D13 switch (review finding phase-1).
// true = ENFORCE: PROVEN statement s nepodloženými číslami/entitami →
// UNRESOLVED (statement_not_grounded). false = FLAG-FIRST: len WARN
// (statement_grounding_would_flip), status sa NEMENÍ.
//
// Zapnuté v S1b kalibrácii (TASK-2026-10-22-issue204): S1 meranie dalo 6
// would-flipov / 52 PROVEN (gate nesplnený); kalibrácia FP tried A (chýbajúce
// basis id = fail-open), B (dot-boundary doménový suffix), C (endpoint host
// z `host:port` + oktetové skratky), D (odvodený cadence z párových delta
// timestampov) dala FP 0/52 pri TP 4/4 — phase-0 gate „FP ≤ 5/52 ∧ TP 4/4"
// splnený, enforce je sekvenčne správny. Dôkazy:
// ai_docs/tasks/TASK-2026-10-22-issue204/evidence/step1-grounding-measurement.md.
const statementGroundingEnforce = true

// applyStatementGrounding — D13 (review finding phase-1): deterministický
// grounding root_cause.statementu proti dôkazom root_cause.evidence_ids.
// Beží v gate ceste (draft gate pred verifierom, inak Save fallback), teda
// hneď po assembleFinalReport a pred aplikáciou verifier verdiktu; store
// vlastní tento adaptér (D5: agentloop nesmie importovať citation).
// Flip semantika je v citation.ApplyStatementGrounding (IBA PROVEN →
// UNRESOLVED + elimination_reason=statement_not_grounded); verdict_reason
// segment skladá adaptér (rovnaký vzor ako appendCitationGateVerdictReasons).
// Store nedostupný → grounding sa NEAPLIKUJE, ale NIE ticho: review finding (#228)
// fail-closed signál + groundingRan=false (viď nižšie).
//
// review finding — fail-closed konzumácia: grounding beží pre KAŽDÝ status
// (metric skipu sa počíta bez ohľadu na status, AK-2), ale flip aj flag sú
// striktne PROVEN-only:
//   - orezaný VIEW bázy (skip VIEW-groundingu) → counter
//     gnothective_statement_grounding_skipped_total{reason=basis_truncated},
//     grounding pokračuje nad plným uloženým raw (core, S1),
//   - Unverified tokeny (DS-08 obálka) → WARN statement_grounding_basis_unverified
//     VŽDY; pri PROVEN navyše report.UnverifiedClaims=true + verdict_reason
//     segment (degraded bunka A4 → review_queue disputed_proven, #208) a NIKDY
//     flip (neprítomnosť tokenu v obalenej báze nie je dôkaz nepodloženosti),
//   - ne-PROVEN statusy → iba WARN (flag je PROVEN-only semantika).
//
// review finding (P2/AK-1): store nedostupný UŽ NIE JE tichý passthrough —
// groundingRan=false, report nesie UnverifiedClaims + "gate_unavailable:
// d13_grounding" a volajúci gate nesmie vrátiť passed=true.
func (a *reportSinkAdapter) applyStatementGrounding(ctx context.Context, investigationID string, report agentloop.FinalReport, enforce bool) agentloop.FinalReport {
	report, _ = a.applyStatementGroundingGate(ctx, investigationID, report, enforce)
	return report
}

// statementGroundingOutcome — review finding (S4): výsledok D13 groundingu
// pre repair rozhodnutie gateDraftResult. Ran zrkadlí pôvodné groundingRan
// (review finding fail-closed: false = grounding nemohol bežať → gate nesmie PASSnúť).
// Demoted=true <=> citation.ApplyStatementGrounding flipol PROVEN→UNRESOLVED
// (iba enforce cesta); Tokens = Grounding.Ungrounded — presne ten materiál,
// z ktorého sa skladá demotion message "tokens=[…]" (statement hint ho
// dostane bez prepočtu).
type statementGroundingOutcome struct {
	ran     bool
	demoted bool
	tokens  []string
}

// applyStatementGroundingGate — review finding: applyStatementGrounding +
// výsledok dostupnosti. groundingRan=false znamená, že grounding sa nemohol
// vykonať (store chyba) — report už nesie fail-closed signál a gate konzument
// (gateDraftResult) musí passed znížiť. Nil evidence seam tu vracia ran=true
// (grounding nie je aplikovateľný; v gate ceste ho odchytí gateDraftResult
// skôr — P1 nil seam). Demoted nesie repair signál (review finding S4): flip sa stal
// statement hint sa smie postaviť (cap drží loop).
func (a *reportSinkAdapter) applyStatementGroundingGate(ctx context.Context, investigationID string, report agentloop.FinalReport, enforce bool) (agentloop.FinalReport, statementGroundingOutcome) {
	if a.evidence == nil {
		return report, statementGroundingOutcome{ran: true}
	}
	g, gErr := citation.GroundStatement(ctx, report.RootCause.Statement, report.RootCause.EvidenceIDs, evidenceStoreView{repo: a.evidence})
	if gErr != nil {
		a.log.Warn("statement_grounding_store_unavailable", map[string]any{
			"investigation_id": investigationID, "err": gErr.Error(),
		})
		// review finding (P2/AK-1): store chyba = grounding nič neoveril →
		// fail-closed signál + groundingRan=false (predtým tichý return).
		markGateUnavailable(&report, gateIDD13Grounding)
		return report, statementGroundingOutcome{}
	}
	// review finding (AK-2): meraný jav je skip VIEW-groundingu — počíta sa
	// bez ohľadu na status root cause aj bez ohľadu na to, či sa tokeny z plného
	// raw recoverli.
	a.recordStatementGroundingSkip(ctx, g)
	// review finding (rule 4): MissingBasis mal doteraz len zapisovateľa —
	// konzument je counter (vyššie) + WARN nižšie. Fail-open A pravidlo sa
	// NEMENÍ: neexistujúca báza sa preskočí a verdikt neflipuje (existencia id
	// je A4 unknown_evidence, nie D13 flip).
	if len(g.MissingBasis) > 0 {
		a.logStatementGroundingMissingBasis(investigationID, report, g)
	}
	// review finding: unverified tokeny = neprítomnosť nemožno dokázať
	// (DS-08 obálka). Flag unverified_claims je degraded bunka A4 (PROVEN-only).
	if len(g.Unverified) > 0 {
		a.logStatementGroundingUnverified(investigationID, report, g)
		if report.RootCause.Status == agentloop.StatusProven {
			report.UnverifiedClaims = true
			prependVerdictReason(&report, statementUnverifiedVerdictSegment(g))
		}
	}
	if report.RootCause.Status != agentloop.StatusProven {
		return report, statementGroundingOutcome{ran: true}
	}
	if g.Grounded() {
		return report, statementGroundingOutcome{ran: true}
	}
	if !enforce {
		a.log.Warn("statement_grounding_would_flip", map[string]any{
			"investigation_id": investigationID,
			"reason":           citation.ReasonStatementNotGrounded,
			"tokens":           g.Detail(),
		})
		return report, statementGroundingOutcome{ran: true}
	}
	gated, flipped := citation.ApplyStatementGrounding(report, g)
	if !flipped {
		return report, statementGroundingOutcome{ran: true}
	}
	prependVerdictReason(&gated, fmt.Sprintf(
		"PROVEN conclusion downgraded to UNRESOLVED: statement not grounded (reason=%s, tokens=[%s])",
		citation.ReasonStatementNotGrounded, g.Detail()))
	a.log.Warn("statement_not_grounded", map[string]any{
		"investigation_id": investigationID,
		"reason":           citation.ReasonStatementNotGrounded,
		"tokens":           g.Detail(),
	})
	return gated, statementGroundingOutcome{ran: true, demoted: true, tokens: append([]string(nil), g.Ungrounded...)}
}

// recordStatementGroundingSkip — review finding (AK-2): inkrementuje
// gnothective_statement_grounding_skipped_total o počet statementov, ktoré
// vošli do truncation cesty (reason=basis_truncated, orezaný VIEW → plné
// uložené raw) alebo narazili na cited evidence_id, ktorý store nepozná
// (reason=missing_basis, review finding rule 4 — konzument poľa
// Grounding.MissingBasis). Volaný z applyStatementGrounding PO úspešnom
// GroundStatement, takže store chyba (grounding sa neaplikoval) counter
// nezvyšuje. nil metrics = no-op (nil-seam kultúra, rovnaká ako
// verdictMetricsRecorder).
func (a *reportSinkAdapter) recordStatementGroundingSkip(ctx context.Context, g citation.Grounding) {
	if a == nil || a.metrics == nil {
		return
	}
	if g.TruncatedBasisStatements > 0 {
		a.metrics.StatementGroundingSkippedTotal.Add(ctx, int64(g.TruncatedBasisStatements),
			metric.WithAttributes(attribute.String("reason", telemetry.StatementGroundingSkipBasisTruncated)))
	}
	if len(g.MissingBasis) > 0 {
		// Jeden GroundStatement = jeden statement (rovnaká statement-level
		// jednotka ako TruncatedBasisStatements), preto +1 bez ohľadu na počet
		// chýbajúcich id; ids idú do logu, nie do labelu (§2.8 kardinalita).
		a.metrics.StatementGroundingSkippedTotal.Add(ctx, 1,
			metric.WithAttributes(attribute.String("reason", telemetry.StatementGroundingSkipMissingBasis)))
	}
}

// logStatementGroundingUnverified — review finding: WARN pre tokeny, ktorých
// neprítomnosť nemožno dokázať (aspoň jedna prispievajúca báza je DS-08
// head-obálka). Štruktúrované polia ako statement_grounding_store_unavailable /
// statement_grounding_would_flip (investigation_id + kontext reportu); tokeny
// idú do logu (forenzný detail), NIE do metrického labelu (§2.8 kardinalita).
func (a *reportSinkAdapter) logStatementGroundingUnverified(investigationID string, report agentloop.FinalReport, g citation.Grounding) {
	a.log.Warn("statement_grounding_basis_unverified", map[string]any{
		"investigation_id":  investigationID,
		"problem_id":        report.Problem.ID,
		"root_cause_status": report.RootCause.Status,
		"unverified_count":  len(g.Unverified),
		"tokens":            strings.Join(g.Unverified, ", "),
	})
}

// logStatementGroundingMissingBasis — review finding (rule 4): WARN pre
// statement s cited evidence_id, ktorý store nepozná (Grounding.MissingBasis).
// Pole bolo doteraz zapisované bez konzumenta; tu dostáva štruktúrovanú stopu
// (ids sú forenzný detail, NIE metrický label — §2.8 kardinalita). Fail-open
// A pravidlo ostáva: báza sa preskočí a verdikt sa nemení.
func (a *reportSinkAdapter) logStatementGroundingMissingBasis(investigationID string, report agentloop.FinalReport, g citation.Grounding) {
	a.log.Warn("statement_grounding_basis_missing", map[string]any{
		"investigation_id":  investigationID,
		"problem_id":        report.Problem.ID,
		"root_cause_status": report.RootCause.Status,
		"missing_count":     len(g.MissingBasis),
		"evidence_ids":      strings.Join(g.MissingBasis, ", "),
	})
}

// statementUnverifiedVerdictSegment — review finding verdict_reason segment
// pre PROVEN report s unverified statementom (degraded bunka A4). Marker
// statement_unverified drží strojovú stopu; segment ide aj do review_queue
// objectionu (#208 disputed_proven) — preto musí byť čitateľný sám o sebe.
// prependVerdictReason = rovnaká kompozícia ako flip segment (kvórum neskôr
// appenduje vlastný súhrn, takže sa segmenty nekryjú ani neprepisujú).
func statementUnverifiedVerdictSegment(g citation.Grounding) string {
	return fmt.Sprintf(
		"PROVEN conclusion unverified: statement tokens cannot be proven against DS-08 truncated basis (statement_unverified, orezaná báza, tokens=[%s])",
		strings.Join(g.Unverified, ", "))
}

// review finding — gate-id fail-closed kontraktu (system rule 1): stabilné
// snake_case identifikátory gate-ov, ktoré sa dostanú do
// report.VerdictReason ako segment "gate_unavailable: <gate-id>". Hodnota je
// verejný kontrakt report.json (review queue objection, operátorský audit) —
// meniť ju znamená meniť kontrakt.
const (
	gateIDCitation       = "citation_gate"
	gateIDD13Grounding   = "d13_grounding"
	gateIDSurvivorRepair = "survivor_repair"
	// gateIDLoadEvidenceRows — review finding (AK-3): evidence snapshot pre
	// data_coverage aj tool-call ledger; chyba čítania = coverage 0/0 a ledger 0
	// nesmie ostať bez stopy.
	gateIDLoadEvidenceRows = "load_evidence_rows"
	// gateIDStatementGrounding — review finding (AK-4): fail-closed signál
	// AK-4 decidera (claim-level podloženie statementu) — seed klasifikácia
	// nedostupná, gate nemohol overiť, PROVEN nesmie ostať ticho.
	gateIDStatementGrounding = "statement_grounding"
)

// statementGroundingInputUnavailable — review finding (AK-4): reason marker
// fail-closed vetvy AK-4 decidera v report.statement_grounding[]; normatívna
// degradácia (seed-only / mimo bázy) používa
// agentloop.ReasonNoNonSeedGroundingClaim.
const statementGroundingInputUnavailable = "input_unavailable"

// gateUnavailableVerdictPrefix — review finding (rule 1): prefix segmentu
// verdict_reasonu pre gate, ktorý nemohol bežať (store error / nil seam).
const gateUnavailableVerdictPrefix = "gate_unavailable: "

// markGateUnavailable — review finding (AK-1 + rule 2): JEDINÉ miesto
// fail-closed signálu "gate nemohol bežať". Nastaví UnverifiedClaims=true
// (OR-monotonicita — nikdy nenuluje; flag je review cesta #208, takže report
// ide do review_queue: PROVEN/unresolved → disputed_proven, UNPROVEN →
// unproven_finding) a prependne deterministický segment
// "gate_unavailable: <gate-id>" do verdict_reasonu. Duplicitný segment (gate
// môže bežať viackrát — repair re-gate) sa nepridáva, aby verdict_reason
// neopakoval ten istý dôvod. Status sa NEMENÍ: dostupnosť gate-u nie je
// verdikt (fail-closed signál je flag + reason + review bod).
func markGateUnavailable(report *agentloop.FinalReport, gateID string) {
	report.UnverifiedClaims = true
	segment := gateUnavailableVerdictPrefix + gateID
	if strings.Contains(report.VerdictReason, segment) {
		return
	}
	prependVerdictReason(report, segment)
}

// gateDraft — spoločná implementácia gate (Save fallback aj ReportGate port),
// S-D: tenký wrapper nad gateDraftVerdicts (plná logika + verdikty
// tam). passed=true: žiadny FAIL verdikt a žiadny gate nebol nedostupný
// (review finding #228: store chyba AJ nil evidence seam = passed=false — gate nič
// neoveril, nesmie sa tváriť ako PASS; report nesie fail-closed signál).
// CitationGateDone=true sa nastaví VŽDY, keď port bežal (aj pri short-circuite),
// aby Save gate neopakoval s inými vstupmi — marker znamená "gate cesta
// prebehla", NIE "gate overil" (overenie nesie verdict_reason/flag).
func (a *reportSinkAdapter) gateDraft(ctx context.Context, investigationID string, report agentloop.FinalReport) (agentloop.FinalReport, bool) {
	report, passed, _ := a.gateDraftVerdicts(ctx, investigationID, report)
	return report, passed
}

// gateDraftResult — review finding (S4): plný výstup gate cesty pre repair
// rozhodnutie — report, passed, claim verdikty (claim hinty) a report-level
// statement grounding outcome (statement hint). gateDraftVerdicts zostáva
// tenký 3-hodnotový wrapper pre Save/gateDraft a existujúcich volatákov.
type gateDraftResult struct {
	report    agentloop.FinalReport
	passed    bool
	verdicts  []citation.Verdict
	grounding statementGroundingOutcome
}

// gateDraftVerdicts — gateDraft + návrat verdiktov (S-D: zdroj
// ratio/reasonu pre stavbu repair hintov v GateWithRepair). Short-circuity
// (nil evidence, žiadne claims) vracajú prázdne verdicts — hinty volajúci
// nepotrebuje. review finding: gate, ktorý nemohol bežať, NIKDY nevráti
// passed=true — store chyba aj nil evidence seam nastavia fail-closed signál
// (markGateUnavailable) a passed=false; nedostupnosť D13 groundingu alebo
// survivor_repair gate-u (store chyba) takisto ruší passed (overenie sa nedokončilo).
// Control flow, logy aj downgrade zostávajú inak nezmenené.
func (a *reportSinkAdapter) gateDraftVerdicts(ctx context.Context, investigationID string, report agentloop.FinalReport) (agentloop.FinalReport, bool, []citation.Verdict) {
	res := a.gateDraftResult(ctx, investigationID, report)
	return res.report, res.passed, res.verdicts
}

// gateDraftResult — telo gate cesty (rovnaký control flow ako pôvodné
// gateDraftVerdicts; review finding S4 pridáva len statement grounding outcome do
// výstupu, žiadnu zmenu overovania).
func (a *reportSinkAdapter) gateDraftResult(ctx context.Context, investigationID string, report agentloop.FinalReport) gateDraftResult {
	report.CitationGateDone = true
	// P-3 rezíduum (note 7344): report-only label_mismatch_pass flag
	// sa nikdy nezdedí — gate začína na čistej kópii claims (model ho nemôže
	// podstrčiť vstupom; pôvodný draft volajúceho zostáva nedotknutý pre repair
	// turn, ktorý ho marshal-uje do modelu).
	report.Claims = labelMismatchPassCleanClaims(report.Claims)
	if a.evidence == nil {
		// review finding (rule 1): nil evidence seam = citation gate nemohol
		// bežať → fail-closed (predtým tichý passthrough passed=true) + WARN,
		// aby nedostupný seam nebol pozorovateľný len z reportu.
		a.log.Warn("citation_gate_seam_unavailable", map[string]any{
			"investigation_id": investigationID,
		})
		markGateUnavailable(&report, gateIDCitation)
		return gateDraftResult{report: report}
	}
	// D13 (review finding phase-1): statement grounding beží PRED claim
	// gate-om a nezávisle od claims[] (root_cause.statement je samostatný
	// povrch; report môže mať 0 claims).
	report, grounding := a.applyStatementGroundingGate(ctx, investigationID, report, statementGroundingEnforce)
	if len(report.Claims) == 0 {
		// review finding: report bez claims[] neprechádza claim gate vetvou
		// PROVEN deklarovaný bez claimov nesmie obstáť na negrounded eliminácii
		// (guard beží len pri PROVEN, inak claimless sémantika bez zmeny).
		report, elimGuardRan := a.applyClaimlessEliminationGuard(ctx, investigationID, report)
		return gateDraftResult{report: report, passed: grounding.ran && elimGuardRan, grounding: grounding}
	}
	// review finding (AK-4): unflagged absence detekcie v D12 eliminated_by
	// gate idú do gnothective_absence_unflagged_total (nil metrics = no-op).
	// review finding: absence kandidátov sa klasifikuje RAZ pred gate-om —
	// výsledok obsluhuje survivor_repair/recompute (obe množiny) aj
	// report.absence_kinds[].
	absence := a.classifyEliminationAbsence(ctx, investigationID, report.Hypotheses)
	gate, gErr := citation.GateReport(ctx, report, evidenceStoreView{repo: a.evidence}, a.threshold, newAbsenceUnflaggedMetric(a.metrics))
	if gErr != nil {
		a.log.Warn("citation_gate_store_unavailable", map[string]any{
			"investigation_id": investigationID, "err": gErr.Error(),
		})
		// review finding (P1/AK-1): store chyba = gate nič neoveril →
		// fail-closed signál + passed=false (predtým tichý passed=true).
		markGateUnavailable(&report, gateIDCitation)
		return gateDraftResult{report: report, grounding: grounding}
	}
	stage := a.claimGateStage(ctx, investigationID, report, gate)
	report = stage.report
	// review finding: adjudication vstupy (quote_does_not_support +
	// elimination grounding) — rozklad kvôli funlen (go:S3776/funlen).
	adjudication, elimGrounding, elimGroundingRan := a.adjudicationInputs(ctx, investigationID, report, stage.gate, stage.gatedClaims, stage.verified)
	if !elimGroundingRan {
		markGateUnavailable(&report, gateIDCitation)
	}
	// Q7/B8: gate-backed repair pass — nepodložené eliminácie sa
	// demujú na survivorov a survivor aritmetika sa prepočíta s AUTORITATÍVNOU
	// (gate-verified) množinou + reálnymi citation_failures. Zúžujúci gate:
	// nikdy neupgraduje (PROVEN → {UNPROVEN, UNRESOLVED}, UNPROVEN → UNRESOLVED).
	// review finding: adjudikátor dostáva aj quote-support failures a
	// negrounded eliminácie — verdikt sa prepočíta s nimi.
	report, repairRan, quoteBound := a.applySurvivorRepair(ctx, investigationID, report, stage.failures, stage.verified, absence, adjudication)
	report = a.applyGateHistorySurfaces(investigationID, report, elimGrounding, stage.claimFailures)
	report = a.applyGateFlagSurfaces(ctx, report, stage.gate, absence, quoteBound)
	// review finding (AK-1): passed nesie "neoverené" — ak D13 grounding
	// alebo survivor_repair gate nemohol bežať (store chyba), gate nesmie hlásiť PASS.
	// review finding: elimination grounding je ďalší fail-closed vstup.
	return gateDraftResult{
		report:    report,
		passed:    grounding.ran && repairRan && elimGroundingRan && citationGateFailedCount(stage.gate.Claims) == 0,
		verdicts:  stage.gate.Claims,
		grounding: grounding,
	}
}

// claimGateRun - claim-gate stage output: the mutated report plus the
// identity snapshots the post-repair surfaces are derived from.
type claimGateRun struct {
	report        agentloop.FinalReport
	gate          citation.GateResult
	gatedClaims   []agentloop.Claim
	verified      map[string]bool
	claimFailures []citation.ClaimCitationFailure
	failures      []string
}

// claimGateStage - review finding (S4) post-gate stage: failure logging
// label-mismatch flags, downgrade and failure surfacing. The store-error
// fail-closed branch stays in gateDraftResult (single decision point).
func (a *reportSinkAdapter) claimGateStage(ctx context.Context, investigationID string, report agentloop.FinalReport, gate citation.GateResult) claimGateRun {
	// rozlíšiteľný signál pre claim FAIL (vrátane non-UUID
	// existence-FAIL) — `citation_gate_claim_failed` per FAIL verdikt;
	// `citation_gate_store_unavailable` ostáva LEN pre store chybu (gErr != nil).
	a.logCitationGateFailures(investigationID, gate.Claims)
	// review finding: identita claimov, nad ktorými gate bežal — snapshot
	// MUSÍ byť pred ApplyDowngrade (ClaimIndex verdiktov je index do tohto
	// claims[]); failures sa po downgrade prečistia voči finálnym claims[].
	gatedClaims := report.Claims
	// P-3 rezíduum (note 7344): detekcia label-mismatchu beží AJ na
	// PASS claimoch, ale PASS NIKDY nedostane repair hint/turn (budget sa
	// nespotrebúva) — povrch je report-only flag LabelMismatchPass. Beží pred
	// ApplyDowngrade, lebo ClaimIndex verdiktov je index do pôvodného claims[].
	report = a.applyLabelMismatchPassFlags(ctx, investigationID, report, gate.Claims)
	// Gate-verified množina sa stavia EŠTE pred ApplyDowngrade — ClaimIndex
	// verdiktov je index do pôvodného claims[] a downgrade claims[] skracuje.
	verified := gateVerifiedEvidenceIDs(report, gate)
	// review finding AK-5: okrajový FAIL claim sa zahodí s auditom do
	// History.Timeline + counterom (rovnaký recorder seam ako repair dropy);
	// demócia ostáva viazaná VÝHRADNE na rozhodovaciu vetvu. Nil metrics =
	// no-op (nil-seam kultúra), audit je v reporte nezávisle od metriky.
	report, _ = citation.ApplyDowngradeObserved(report, gate.Claims, ctx, newCitationRepairMetric(a.metrics))
	// review finding: claim failures viazané na identitu claimu (index +
	// hash obsahu) a prečistené voči FINÁLNYM claims[] — failure pre claim,
	// ktorý downgrade odstránil alebo model prepísal, sa zahodí; claim so
	// zmeneným citovaným dôkazom sa prehodnotil v tomto gate behu. Povrchové
	// D12 failures (root_cause/surviving hypothesis) ostávajú nezmenené.
	claimFailures := citation.LiveClaimFailures(citation.ClaimFailures(gate.Claims, gatedClaims), report.Claims)
	failures := append(gateSurfaceCitationFailures(report, gate), citation.ClaimFailureDetails(claimFailures)...)
	return claimGateRun{report: report, gate: gate, gatedClaims: gatedClaims, verified: verified, claimFailures: claimFailures, failures: failures}
}

// applyGateHistorySurfaces - elimination grounding diagnostics and citation
// gate verdict reasons, applied in the original order.
func (a *reportSinkAdapter) applyGateHistorySurfaces(investigationID string, report agentloop.FinalReport, elimGrounding []citation.EliminationGroundingFailure, claimFailures []citation.ClaimCitationFailure) agentloop.FinalReport {
	a.applyEliminationGroundingDiagnostics(investigationID, &report, elimGrounding)
	appendCitationGateVerdictReasons(&report, claimFailures)
	return report
}

// applyGateFlagSurfaces - absence diagnostics, quote-support flags and the
// verifier/citation layers-conflict marker, applied in the original order.
func (a *reportSinkAdapter) applyGateFlagSurfaces(ctx context.Context, report agentloop.FinalReport, gate citation.GateResult, absence eliminationAbsence, quoteBound bool) agentloop.FinalReport {
	// review finding: report-only diagnostika klasifikácie absence —
	// deterministické poradie, nulový vplyv na status/verdikt.
	report = applyAbsenceKindDiagnostics(report, absence)
	// review finding (requirement I2) + review finding: quote-support flagy
	// ostávajú v reporte ako forenzný záznam pre review queue; ich VÁHA pre
	// verdikt je však od #270 záväzná (claim = UNVERIFIED rola — aplikované v
	// adjudikátore vyššie, flag sám passed nemení). I3 emituje counter flagov
	// (gnothective_citation_quote_support_flags_total{kind}).
	// review finding: quoteBound (adjudikátor pomenoval quote-support ako príčinu
	// ZÚŽENIA statusu) rozhoduje, či záznam patrí do verdict_reason alebo do
	// caveats[] — periférny flag nie je dôvod verdiktu.
	report = a.applyQuoteSupportFlags(ctx, report, gate.QuoteSupportFlags, gate.QuoteSupportTolerances, quoteBound)
	// requirement (layers conflict) — helper (funlen rozklad).
	applyVerifierApprovedLayersConflict(&report, gate.Claims)
	return report
}

// adjudicationInputs — review finding: zostaví aditívne vstupy
// adjudikátora: quote_does_not_support flagy viazané na identitu FINÁLNEHO
// claimu (claimIdentityHash — flagy sú indexované do gated claims pred
// downgrade) + negrounded eliminácie (elimination_reason grounding voči
// gate-verified eliminated_by dôkazu; rovnaká deterministická quote/entity/
// number kontrola ako claims[]). Store chyba = grounding nemohol bežať →
// ran=false (volajúci nastaví fail-closed signál a passed=false). Rozklad z
// gateDraftResult kvôli funlen (golangci advisory) — správanie identické.
func (a *reportSinkAdapter) adjudicationInputs(ctx context.Context, investigationID string, report agentloop.FinalReport, gate citation.GateResult, gatedClaims []agentloop.Claim, verified map[string]bool) (agentloop.AdjudicationVerifierInput, []citation.EliminationGroundingFailure, bool) {
	quoteFailures := citation.QuoteSupportVerifierFailures(gate.QuoteSupportFlags, gatedClaims, report.Claims)
	elimGrounding, err := citation.GateEliminationGrounding(ctx, report, evidenceStoreView{repo: a.evidence}, verified)
	ran := true
	if err != nil {
		a.log.Warn("elimination_grounding_store_unavailable", map[string]any{
			"investigation_id": investigationID, "err": err.Error(),
		})
		ran = false
	}
	return agentloop.AdjudicationVerifierInput{
		QuoteSupportFailures:   quoteFailures,
		Claims:                 report.Claims,
		RootCauseEvidenceIDs:   report.RootCause.EvidenceIDs,
		UngroundedEliminations: eliminationGroundingIndexes(elimGrounding),
		// backed-but-unverified counter-claim eliminovaného rivala
		// (failures na claim citovaný na eliminated_by dôkaz) — adjudikátor
		// z toho skladá UNPROVEN namiesto PROVEN/UNRESOLVED.
		UnverifiedEliminations: agentloop.UnverifiedEliminationIndexes(
			report.Hypotheses, quoteFailures, report.Claims, report.RootCause.EvidenceIDs),
	}, elimGrounding, ran
}

// applyVerifierApprovedLayersConflict — requirement: verifier "approved"
// + aspoň jeden !Pass gate verdikt = rozpor vrstiev (LayersConflict + segment na
// začiatok verdict_reason). S-F: pri gate-first poradí verifier ešte
// nebežal (VerifierVerdict == ""), takže vetva sa v loop ceste neuplatní —
// zostáva pre priame Save volania s už hotovým verifier verdiktom. Rozklad
// z gateDraftResult kvôli funlen (advisory) — správanie identické.
func applyVerifierApprovedLayersConflict(report *agentloop.FinalReport, verdicts []citation.Verdict) {
	if report.VerifierVerdict != "approved" {
		return
	}
	if n := citationGateFailedCount(verdicts); n > 0 {
		report.LayersConflict = true
		prependVerdictReason(report, fmt.Sprintf(
			"verifier approved but citation gate rejected %d claims", n))
	}
}

// logCitationGateFailures — S-F: WARN `citation_gate_claim_failed`
// per FAIL verdikt (claim_index + evidence_id + reason); PASS verdikty ticho.
// Extrahované z pôvodného applyCitationGate (go:S3776 budúca údržba); log
// polia aj semantika nezmenené (duálny emit je zakázaný — store
// chyba loguje gateDraft sám a sem sa nedostane).
func (a *reportSinkAdapter) logCitationGateFailures(investigationID string, verdicts []citation.Verdict) {
	for _, v := range verdicts {
		if v.Pass {
			continue
		}
		a.log.Warn("citation_gate_claim_failed", map[string]any{
			"investigation_id": investigationID,
			"claim_index":      v.ClaimIndex,
			"claim_text":       v.Text,
			"evidence_id":      v.EvidenceID,
			"reason":           v.Reason,
		})
	}
}

// appendCitationGateVerdictReasons — S2: surface FAIL verdikty aj
// do report.json (GUI povrch, nie len log). Jeden segment per LIVE failure
// zrkadlí WARN citation_gate_claim_failed kv (claim_index + trimmed
// claim_text + evidence_id + reason); join "; " = rovnaká semantika ako
// agentloop.appendVerdictReason, ktorá je NEPublikovaná (exportovaný nie
// je), adaptér je package main → kompozícia priamo do exportovaného
// report.VerdictReason poľa. D5 zachovaný (cmd importuje core, nikdy
// reverse). Volaná pred renderReportom (Save), takže segment sa
// marshalluje do report.json. Samostatný helper (nie inline v
// applyCitationGate) kvôli go:S3776 cognitive complexity cap 15.
//
// review finding: segment sa skladá VÝHRADNE z live failures viazaných
// na identitu claimu (citation.LiveClaimFailures voči finálnym claims[]).
// Failure pre claim, ktorý downgrade odstránil alebo model prepísal, sa do
// verdict_reason NEDOSTANE — verdict_reason nesmie obsahovať claim_index ani
// evidence_id, ktorý v záverečných claims[] neexistuje (AK: failure musí byť
// dohľadateľný z uloženého reportu). Forenzná stopa odmietnutého claimu
// ostáva v rejected_claims[].elimination_reason (a drop v History.Timeline).
func appendCitationGateVerdictReasons(report *agentloop.FinalReport, failures []citation.ClaimCitationFailure) {
	for _, f := range failures {
		appendVerdictReasonSegment(report, fmt.Sprintf(
			"citation gate claim failed (claim_index=%d, evidence_id=%s, reason=%s, claim_text=%q)",
			f.ClaimIndex, f.EvidenceID, f.Reason, verdictReasonClaimText(f.ClaimText),
		))
	}
}

// applyQuoteSupportFlags — review finding (requirement I2) + review finding
// quote-support flagy z deterministického checku (citation.GateReport) do
// report.json ako FORENZNÝ záznam + JEDEN verdict_reason segment. Flag sám
// passed nemení; jeho VÁHA pre verdikt je od #270 záväzná — claim s flagom je
// UNVERIFIED rola a blokuje PROVEN v adjudikátore (gateDraftResult →
// citation.QuoteSupportVerifierFailures → AdjudicationInput).
//
// Konverzia citation.QuoteSupportFlag → agentloop.QuoteSupportFlag (mirror typ;
// D5: agentloop neimportuje citation). ClaimIndex je index do PÔVODNÉHO
// claims[] — rovnaká konvencia ako Verdict (downgrade claims[] skracuje, index
// ostáva forenznou stopou). Pole sa pri každom gate passe NASTAVÍ (nil pri
// prázdnom výsledku), takže re-gate nikdy nezdedí zastarané flagy.
//
// Segment drží jazyk aj tvar appendCitationGateVerdictReasons (English,
// key=value v zátvorke, join "; ") — jeden štýl verdict_reason v reporte.
// review finding: segment ide do verdict_reason LEN keď flag verdikt zúžil
// (verdictBound z adjudikátora); periférny flag (claim mimo držiteľa, status
// nezmenený) končí v caveats[] — slovo "binding" sa smie objaviť len pri
// zlyhaní, ktoré verdikt naozaj zmenilo (AK #273 bod 3).
//
// I3 (requirement): metóda nad reportSinkAdapter, aby vedela emitovať
// telemetriu z tej istej metrics inštancie ako statement grounding
// (gnothective_citation_quote_support_flags_total{kind}); emisia je LEN keď
// flagy existujú (prázdny výsledok = žiadna séria), nil metrics = no-op.
// Emisia NEMENÍ návratovú hodnotu ani report — je to čistý side-channel.
func (a *reportSinkAdapter) applyQuoteSupportFlags(ctx context.Context, report agentloop.FinalReport, flags []citation.QuoteSupportFlag, tolerances []citation.QuoteSupportTolerance, verdictBound bool) agentloop.FinalReport {
	report.QuoteSupportFlags = nil
	report.QuoteSupportTolerances = quoteSupportToleranceMirror(tolerances)
	if len(flags) == 0 {
		return report
	}
	out := make([]agentloop.QuoteSupportFlag, 0, len(flags))
	for _, f := range flags {
		out = append(out, agentloop.QuoteSupportFlag{
			ClaimIndex: f.ClaimIndex,
			EvidenceID: f.EvidenceID,
			Kind:       f.Kind,
			Quote:      f.Quote,
			Reason:     f.Reason,
		})
	}
	report.QuoteSupportFlags = out
	// review finding (requirement I3): jeden Inc per flag s bounded labelom kind
	// (žiadne claim_index/evidence_id v labeli — §2.8 kardinalita). nil
	// metrics (staré/testovacie wiringy) = no-op.
	rec := newQuoteSupportMetric(a.metrics)
	for _, f := range out {
		rec.RecordQuoteSupportFlag(ctx, f.Kind)
	}
	// review finding (AK 2+3): záznam ide do verdict_reason LEN keď flag verdikt
	// naozaj zúžil (verdictBound) — vtedy je "binding" pravda a dôvod musí
	// pomenovať príčinu. Periférny flag (claim mimo držiteľa, status
	// nezmenený) patrí do caveats[]: verdict_reason PROVEN reportu nesmie
	// vyzerať ako „PROVEN s neoverenou citáciou".
	if verdictBound {
		appendVerdictReasonSegment(&report, fmt.Sprintf(
			"quote-support suspect (claims=%d, kind=%s, binding: claim is UNVERIFIED role)",
			len(out), citation.QuoteSupportKindDoesNotSupport,
		))
		// (AC: „s viditeľným dôvodom rejectu v reporte"): per-claim
		// detail — claim_index + evidence_id + kind + overlap počty. Segment
		// drží rovnaký tvar ako appendCitationGateVerdictReasons (jeden štýl
		// verdict_reason v reporte); zapisuje sa LEN keď flag verdikt zúžil.
		for _, f := range out {
			appendVerdictReasonSegment(&report, fmt.Sprintf(
				"quote-support claim rejected (claim_index=%d, evidence_id=%s, kind=%s, reason=%s)",
				f.ClaimIndex, f.EvidenceID, f.Kind, f.Reason,
			))
		}
		return report
	}
	appendCaveat(&report, fmt.Sprintf(
		"quote-support suspect (claims=%d, kind=%s, peripheral: claim mimo držiteľa verdiktu — verdikt nezmenený)",
		len(out), citation.QuoteSupportKindDoesNotSupport,
	))
	return report
}

// quoteSupportToleranceMirror —: citation tolerant-pass záznamy →
// agentloop mirror do report.json (quote_support_tolerances[]). NIE sú failure;
// prázdny vstup = nil (omitempty — report bez tolerancií kľúč nemá).
func quoteSupportToleranceMirror(tolerances []citation.QuoteSupportTolerance) []agentloop.QuoteSupportTolerance {
	if len(tolerances) == 0 {
		return nil
	}
	out := make([]agentloop.QuoteSupportTolerance, 0, len(tolerances))
	for _, t := range tolerances {
		out = append(out, agentloop.QuoteSupportTolerance{
			ClaimIndex: t.ClaimIndex,
			EvidenceID: t.EvidenceID,
			Kind:       t.Kind,
			Quote:      t.Quote,
			Reason:     t.Reason,
		})
	}
	return out
}

// eliminationGroundingIndexes — review finding: indexy eliminated
// hypotéz s negrounded elimination_reason pre
// AdjudicationVerifierInput.UngroundedEliminations (deterministické poradie
// reportu; prázdny vstup = nil).
func eliminationGroundingIndexes(failures []citation.EliminationGroundingFailure) []int {
	if len(failures) == 0 {
		return nil
	}
	out := make([]int, 0, len(failures))
	for _, f := range failures {
		out = append(out, f.HypothesisIndex)
	}
	return out
}

// applyEliminationGroundingDiagnostics — review finding: forenzná stopa pre
// každú elimináciu, ktorej elimination_reason nie je grounded v eliminated_by
// dôkaze (WARN + verdict_reason segment). Status mení výhradne adjudikátor
// (eliminácia nemá COUNTER rolu) — tento helper nič iné nemutuje.
func (a *reportSinkAdapter) applyEliminationGroundingDiagnostics(investigationID string, report *agentloop.FinalReport, failures []citation.EliminationGroundingFailure) {
	for _, f := range failures {
		appendVerdictReasonSegment(report, fmt.Sprintf(
			"elimination reason not grounded in eliminated_by evidence (hypothesis=%s, evidence_ids=%s, %s) — elimination cannot back COUNTER",
			f.HypothesisID, strings.Join(f.EvidenceIDs, ","), f.Reason))
		a.log.Warn("elimination_reason_not_grounded", map[string]any{
			"investigation_id": investigationID,
			"hypothesis_id":    f.HypothesisID,
			"evidence_ids":     len(f.EvidenceIDs),
			"grounding":        f.Reason,
		})
	}
}

// applyWeakAbsenceDiagnostics — #274 (review finding): forenzná stopa pre každú
// elimináciu, ktorá stojí VÝHRADNE na slabej absencii (prázdny alebo
// jednobodový výsledok bez meraného porovnania): WARN + verdict_reason segment.
// Status mení výhradne adjudikátor (weak-absence eliminácia nemá COUNTER rolu,
// takže rival ostáva nevyvrátený a R3 PROVEN je nemožné) — tento helper nič
// iné nemutuje. Rovnaký tvar ako applyEliminationGroundingDiagnostics.
func (a *reportSinkAdapter) applyWeakAbsenceDiagnostics(investigationID string, report *agentloop.FinalReport, hypotheses []agentloop.Hypothesis, indexes []int) {
	for _, idx := range indexes {
		if idx < 0 || idx >= len(hypotheses) {
			continue
		}
		h := hypotheses[idx]
		appendVerdictReasonSegment(report, fmt.Sprintf(
			"elimination rests on weak absence (empty/one-point without measured comparison) — cannot back COUNTER (hypothesis=%s, evidence_ids=%s)",
			h.ID, strings.Join(h.EliminatedBy, ",")))
		a.log.Warn("elimination_weak_absence_only", map[string]any{
			"investigation_id": investigationID,
			"hypothesis_id":    h.ID,
			"evidence_ids":     len(h.EliminatedBy),
		})
	}
}

// applyClaimlessEliminationGuard — review finding: report bez claims[]
// neprechádza claim gate vetvou (early return), takže adjudikátor nebeží.
// PROVEN deklarovaný bez claimov nesmie obstáť na eliminácii, ktorej
// elimination_reason nie je grounded v eliminated_by dôkaze: D12 pass nad
// eliminated_by (rovnaká surface semantika ako gateSurfaces) dá gate-verified
// os, grounding failure → downgrade PROVEN na UNRESOLVED. Report bez
// eliminated_by / bez PROVEN = no-op (claimless sémantika bez zmeny). Store
// chyba = fail-closed signál (guard nemohol overiť), návrat ran=false.
func (a *reportSinkAdapter) applyClaimlessEliminationGuard(ctx context.Context, investigationID string, report agentloop.FinalReport) (agentloop.FinalReport, bool) {
	if report.RootCause.Status != agentloop.StatusProven || len(report.Hypotheses) == 0 {
		return report, true
	}
	view := evidenceStoreView{repo: a.evidence}
	verified, ok := a.claimlessEliminationVerifiedIDs(ctx, investigationID, view, report.Hypotheses)
	if !ok {
		markGateUnavailable(&report, gateIDCitation)
		return report, false
	}
	failures, ok := a.claimlessEliminationGrounding(ctx, investigationID, report, view, verified)
	if !ok {
		markGateUnavailable(&report, gateIDCitation)
		return report, false
	}
	a.applyEliminationGroundingDiagnostics(investigationID, &report, failures)
	if len(failures) > 0 {
		agentloop.DowngradeRootCause(&report, agentloop.StatusUnresolved,
			"downgrade: PROVEN→UNRESOLVED (elimination grounding)",
			"elimination reason not grounded in eliminated_by evidence — PROVEN cannot stand on unverified counter-evidence (claimless report)")
	}
	return report, true
}

// claimlessEliminationVerifiedIDs — D12 pass nad eliminated_by claimless
// reportu (rovnaká surface semantika ako gateSurfaces): PASS ID tvoria
// gate-verified os pre grounding. Store chyba = ok=false (fail-closed).
func (a *reportSinkAdapter) claimlessEliminationVerifiedIDs(ctx context.Context, investigationID string, view evidenceStoreView, hypotheses []agentloop.Hypothesis) (map[string]bool, bool) {
	verified := make(map[string]bool)
	for i := range hypotheses {
		h := hypotheses[i]
		if !agentloop.IsEliminatedHypothesisStatus(h.Status) || len(h.EliminatedBy) == 0 {
			continue
		}
		verdicts, err := citation.GateEvidenceIDs(ctx, citation.SurfaceEliminatedBy, i, h.ID, h.EliminatedBy, view)
		if err != nil {
			a.log.Warn("claimless_elimination_grounding_gate_unavailable", map[string]any{
				"investigation_id": investigationID, "hypothesis_id": h.ID, "err": err.Error(),
			})
			return nil, false
		}
		for _, v := range verdicts {
			if v.Pass && v.EvidenceID != "" {
				verified[v.EvidenceID] = true
			}
		}
	}
	return verified, true
}

// claimlessEliminationGrounding — grounding pass nad claimless reportom; store
// chyba = ok=false (volajúci nastaví fail-closed signál).
func (a *reportSinkAdapter) claimlessEliminationGrounding(ctx context.Context, investigationID string, report agentloop.FinalReport, view evidenceStoreView, verified map[string]bool) ([]citation.EliminationGroundingFailure, bool) {
	failures, err := citation.GateEliminationGrounding(ctx, report, view, verified)
	if err != nil {
		a.log.Warn("claimless_elimination_grounding_store_unavailable", map[string]any{
			"investigation_id": investigationID, "err": err.Error(),
		})
		return nil, false
	}
	return failures, true
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
