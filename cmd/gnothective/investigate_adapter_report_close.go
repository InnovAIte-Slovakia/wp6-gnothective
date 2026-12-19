package main

// Report finalization: data coverage, tool-call ledger and memory summary, load-existing
// helpers, close-hook hypothesis abandonment and report_missing transitions.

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
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/reportgen"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// loadExistingReport — existujúci report (E-07 1:1): zachová ID/created_at
// (report patrí investigácii, nie pokusu) a carry quorum_degraded metadáta →
// degraded surface field (requirement implementované, S9/S10): existujúci report už
// nesie Degraded z report.json, takže ho prenesieme späť do surface fieldu.
// ErrNotFound → prvý report investigácie (degraded ostáva false); iná chyba sa
// propaguje nezmenená.
func (a *reportSinkAdapter) loadExistingReport(ctx context.Context, invID pgtype.UUID, report *agentloop.FinalReport) (store.Report, bool, error) {
	existing, gErr := a.repo.GetByInvestigation(ctx, invID)
	switch {
	case gErr == nil:
		// review finding (rule 2): OR-monotonicita — carry z uloženého
		// reportu nesmie vynulovať flag, ktorý už v tomto behu nastavil skorší
		// signál (sub-agent/lead kolízia, gate_unavailable). Predtým plain
		// overwrite (existing false → report false) erázoval nastavený flag.
		report.Degraded = report.Degraded || existing.QuorumDegraded
		// review finding (#218 nález 8/D2): carry-over diskriminátora z report.json —
		// staré reporty kľúč nemajú (degraded_kind "") a D2 tolerancia platí;
		// novší report si dôvod ponechá aj po re-save.
		if report.Degraded && report.DegradedKind == "" {
			report.DegradedKind = degradedKindFromExisting(existing.JSON)
		}
		return existing, true, nil
	case errors.Is(gErr, store.ErrNotFound):
		// prvý report investigácie → degraded ostáva false.
		return store.Report{}, false, nil
	default:
		return store.Report{}, false, gErr
	}
}

// degradedKindFromExisting — review finding (#218 nález 8/D2): best-effort čítanie
// degraded_kind z existujúceho report.json (E-07 1:1). Staré reporty kľúč
// nemajú → "" (omitempty, spätná kompatibilita); nevalidný JSON → "" (nikdy
// nezhodí Save — degraded bool stĺpec je autoritatívny).
func degradedKindFromExisting(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var doc struct {
		DegradedKind string `json:"degraded_kind"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ""
	}
	return doc.DegradedKind
}

// fillNeverEmpty — requirement data_coverage: derived z evidence-store riadkov
// investigácie (distinct tool, status ok; store prístup má adaptér, nie core
// reportgen — D5 layering) + nil→[] normalizácia hypotheses/open_questions/
// claims. Nikdy-prázdne polia → JSON [] nie null.
//
// review finding (#218 nález 5/AK-5): riadky dodáva caller (prepareReport ich čítal
// raz pre coverage aj ledger) — funkcia je preto čistá, bez I/O.
func fillNeverEmpty(report *agentloop.FinalReport, evRows []store.Evidence) {
	report.DataCoverage = computeReportDataCoverage(evRows)
	if report.Hypotheses == nil {
		report.Hypotheses = []agentloop.Hypothesis{}
	}
	if report.OpenQuestions == nil {
		report.OpenQuestions = []string{}
	}
	if report.Claims == nil {
		report.Claims = []agentloop.Claim{}
	}
}

// applyDataLimited — requirement (I2; v1.1 semantic amendment I9) +
// review finding (#218 nález 1/AK-1) widening: deterministická detekcia obmedzených
// dát. Politika (prahy 7 / 0.40, poradie štyroch legov, monotónny OR flagu)
// žije v reportgen.ApplyDataLimited (review finding #231); adaptér dodáva len dáta
// unavailable set, pokusy o unavailable tool, renderovaný markdown, evidence
// riadky (seed drop + coverage status) a datasource slovník.
func (a *reportSinkAdapter) applyDataLimited(report *agentloop.FinalReport, evRows []store.Evidence) {
	if report == nil {
		return
	}
	var attempts []string
	if a.unavailableAttempts != nil {
		attempts = a.unavailableAttempts()
	}
	reportgen.ApplyDataLimited(report, reportgen.DataLimitedInput{
		UnavailableTools:     a.unavailableTools,
		UnavailableAttempts:  attempts,
		RenderedMarkdown:     reportgen.GenerateMarkdown(*report),
		Rows:                 dataLimitedRows(evRows),
		DatasourceVocabulary: a.datasourceVocabulary,
	})
}

// dataLimitedRows — evidence snapshot → reportgen.DataRow: seed riadky
// cluster_context_seed sa vynechávajú (nie sú tool výsledky, len pred-seednutý
// kontext; započítanie seedov umelo dvíha empty-rate) a status nesie existujúca
// klasifikácia evidenceCoverageStatus (requirement E14; žiadna druhá definícia prázdna).
func dataLimitedRows(evRows []store.Evidence) []reportgen.DataRow {
	rows := make([]reportgen.DataRow, 0, len(evRows))
	for i := range evRows {
		if evRows[i].Tool == clusterContextSeedTool {
			continue
		}
		rows = append(rows, reportgen.DataRow{
			Tool:   evRows[i].Tool,
			Status: evidenceCoverageStatus(evRows[i].RawResult),
		})
	}
	return rows
}

// renderReport — requirement report generator: human markdown + machine report.json.
// evidence_excerpts NEgenerujeme ani neprepisujeme — kľúč doplní až
// MaterializeExcerpts pri close (jsonb merge || '{"evidence_excerpts":[...]}',
// DS-02 poradie: Run→Save, close→materialize).
func renderReport(report agentloop.FinalReport) (string, []byte, error) {
	markdown := reportgen.GenerateMarkdown(report)
	jsonBytes, err := json.Marshal(report)
	if err != nil {
		return "", nil, fmt.Errorf("investigate: report json: %w", err)
	}
	return markdown, jsonBytes, nil
}

// dataLimitedSourcesJSON — requirement (I3): jsonb hodnota pre stĺpec
// report.data_limited_sources perzistovaného riadku (write-through parita s
// report.json). nil/prázdny → '[]' (prázdny zoznam = žiadne obmedzené zdroje,
// nie chýbajúca hodnota; stĺpec NOT NULL DEFAULT '[]'::jsonb). Inak json.Marshal
// TEJ ISTEJ hodnoty, ktorá je aj v report.json → stĺpec a dokument sa nemôžu
// rozísť (parita testovaná v investigate_datalimited_test.go).
func dataLimitedSourcesJSON(sources []agentloop.DataLimitedSource) ([]byte, error) {
	if len(sources) == 0 {
		return []byte("[]"), nil
	}
	b, err := json.Marshal(sources)
	if err != nil {
		return nil, fmt.Errorf("investigate: report data_limited_sources json: %w", err)
	}
	return b, nil
}

// computeReportDataCoverage — data_coverage z evidence riadkov investigácie
// (requirement, F-402): JEDEN pokus na evidence riadok, status z obsahu —
// `error` (tool_error obálka, zlyhaný call), `empty` (syntakticky prázdna
// evidence, requirement), inak `ok`. D2 (note 7371): pôvodné natvrdo
// `ok` pre každý riadok stavalo ratio 1.0 aj v behu, kde väčšina evidencií
// nič nevrátila. Chybové/skipped zdroje bez evidence riadku prichádzajú zo
// stall-classifiera (tu neprístupný — reportgen.ComputeDataCoverage status
// podporuje, unit-testovaný); riadky nedodané (store neprístupný) → prázdne
// coverage a caller (prepareReport) ich nedodanie zaloguje a premietne do
// fail-closed flagu — review finding (AK-3).
func computeReportDataCoverage(evRows []store.Evidence) agentloop.DataCoverage {
	if len(evRows) == 0 {
		return agentloop.DataCoverage{Sources: []agentloop.DataCoverageSource{}}
	}
	sources := make([]agentloop.DataCoverageSource, 0, len(evRows))
	for _, ev := range evRows {
		sources = append(sources, agentloop.DataCoverageSource{
			Tool:   ev.Tool,
			Status: evidenceCoverageStatus(ev.RawResult),
		})
	}
	return reportgen.ComputeDataCoverage(sources)
}

// loadEvidenceRows — jeden snapshot evidence riadkov investigácie pre report
// (data_coverage + tool-call ledger + data_limited widening). nil repo (adaptér
// bez store-u) → (nil, nil): nie je to chyba čítania. review finding (AK-3)
// chyba čítania sa už NEprehltáva — vracia sa volajúcemu, ktorý ju zaloguje a
// premietne do report flagu (predtým tichý `return nil` → coverage 0/0 a ledger
// 0 vyzerali ako čistý beh).
func (a *reportSinkAdapter) loadEvidenceRows(ctx context.Context, invID pgtype.UUID) ([]store.Evidence, error) {
	if a == nil || a.evidence == nil {
		return nil, nil
	}
	evs, err := a.evidence.ListByInvestigation(ctx, invID)
	if err != nil {
		return nil, err
	}
	return evs, nil
}

// attachToolCallLedger — review finding (#218 nález 5/AK-5): vyrovnanie knihy tool
// callov z per-kind counters (agentloop) voči autoritatívnemu
// budget_used.tool_calls (guard) a voči evidence riadkom (sink data).
//
// Identity (viď agentloop.ToolCallLedger):
//
//	budget_total == real + skipped + refetch + unknown + verifier + agent
//	evidence_rows == real + unknown + seed_rows
//
// Každé rezíduum sa NIKDY nezamlčí: menuje sa const trieda v
// difference_reasons[] (issue-named exempts — D3 skip, refetch, seed riadky —
// majú vlastný counter, preto rezíduum nikdy nevytvoria). difference =
// |budget rezíduum| + |evidence rezíduum| = počet callov/riadkov bez
// protistrany; 0 znamená úplnú stopu (cieľ AK-5, cyklus 6: ≥9 % bez stopy).
func attachToolCallLedger(report *agentloop.FinalReport, evRows []store.Evidence) {
	if report == nil {
		return
	}
	seedRows := 0
	for i := range evRows {
		if evRows[i].Tool == clusterContextSeedTool {
			seedRows++
		}
	}
	tally := report.RealToolCalls + report.SkippedToolCalls + report.RefetchAttempts +
		report.UnknownToolAttempts + report.VerifierCalls + report.AgentCalls
	budgetDiff := report.BudgetUsed.ToolCalls - tally
	evidenceDiff := len(evRows) - (report.RealToolCalls + report.UnknownToolAttempts + seedRows)
	reasons := make([]string, 0, 2)
	if budgetDiff != 0 {
		reasons = append(reasons, agentloop.LedgerReasonUnaccountedBudgetCalls)
	}
	if evidenceDiff != 0 {
		reasons = append(reasons, evidenceDifferenceReason(evidenceDiff))
	}
	report.ToolCallLedger = &agentloop.ToolCallLedger{
		BudgetTotal:         report.BudgetUsed.ToolCalls,
		RealToolCalls:       report.RealToolCalls,
		SkippedCalls:        report.SkippedToolCalls,
		RefetchCalls:        report.RefetchAttempts,
		UnknownToolAttempts: report.UnknownToolAttempts,
		VerifierCalls:       report.VerifierCalls,
		AgentCalls:          report.AgentCalls,
		EvidenceRows:        len(evRows),
		SeedRows:            seedRows,
		Difference:          absInt(budgetDiff) + absInt(evidenceDiff),
		DifferenceReasons:   reasons,
	}
}

// evidenceDifferenceReason — klasifikácia rezídua evidence identity podľa
// znamienka: chýbajúci riadok na vykonaný call (sub-agent zlyhanie — E14 je
// len lead cesta) vs riadok bez callu v knihe (zápis mimo tool cesty).
func evidenceDifferenceReason(diff int) string {
	if diff < 0 {
		return agentloop.LedgerReasonSubagentToolErrorNoEvidence
	}
	return agentloop.LedgerReasonEvidenceOutsideToolCalls
}

// absInt — |n| bez math importu (ledger rezíduum je vždy nezáporné).
func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// populateMemorySummary — review finding S4 (AK-7 základ): additive
// memory_summary blok report.json — „čo sme zistili a na čom to stojí".
// Fakty = chronologické riadky investigation_memory (ListByInvestigation);
// eliminácie = per hypotéza eliminated_by id so stavom plnej podloženosti
// (P3: complete || full_loaded_at z evRows — JEDEN snapshot, rovnaké riadky
// ako ledger/coverage). nil memory repo → blok sa neplní (omitempty,
// zero-diff starých wiringov). Chyba čítania pamäte → WARN a blok zostáva
// nil — additive summary nikdy nezhodí Save reportu.
func (a *reportSinkAdapter) populateMemorySummary(ctx context.Context, investigationID string,
	report *agentloop.FinalReport, evRows []store.Evidence) {
	if a == nil || a.memory == nil || report == nil {
		return
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		a.log.Warn("memory_summary_unavailable", map[string]any{
			"investigation_id": investigationID, "err": err.Error(),
		})
		return
	}
	rows, err := a.memory.ListByInvestigation(ctx, invID)
	if err != nil {
		a.log.Warn("memory_summary_unavailable", map[string]any{
			"investigation_id": investigationID, "err": err.Error(),
		})
		return
	}
	backed := evidenceFullBackedSet(evRows)
	report.MemorySummary = &agentloop.ReportMemorySummary{
		Facts:        memoryFactSummaries(rows, backed),
		Eliminations: eliminationBackingSummaries(report.Hypotheses, backed),
	}
}

// memoryFactSummaries — per riadok pamäte: evidence ids v kanonickom UUID
// tvare (rovnaký tvar, aký model vidí v tool výsledkoch) + full_backed =
// VŠETKY id plne podložené. Prázdne ids = false (fakt bez dôkazu nie je
// fakt; DB CHECK ich nepripúšťa — guard pre staré dáta).
func memoryFactSummaries(rows []store.InvestigationMemory,
	backed map[string]bool,
) []agentloop.MemoryFactSummary {
	out := make([]agentloop.MemoryFactSummary, 0, len(rows))
	for _, row := range rows {
		ids := make([]string, 0, len(row.EvidenceIDs))
		for _, id := range row.EvidenceIDs {
			ids = append(ids, uuidString(id))
		}
		out = append(out, agentloop.MemoryFactSummary{
			Turn:        int(row.Turn),
			Fact:        row.Fact,
			EvidenceIDs: ids,
			FullBacked:  allFullBacked(ids, backed),
		})
	}
	return out
}

// eliminationBackingSummaries — per hypotéza (ord = index v report.hypotheses)
// každý eliminated_by dôkaz so stavom plnej podloženosti. Neznáme id → false
// (map lookup, nikdy ticho "backed").
func eliminationBackingSummaries(hyps []agentloop.Hypothesis,
	backed map[string]bool,
) []agentloop.EliminationBackingSummary {
	out := make([]agentloop.EliminationBackingSummary, 0)
	for ord, hyp := range hyps {
		for _, id := range hyp.EliminatedBy {
			out = append(out, agentloop.EliminationBackingSummary{
				HypothesisOrd: ord,
				EvidenceID:    id,
				FullBacked:    backed[id],
			})
		}
	}
	return out
}

// evidenceFullBackedSet — P3 mapa evidence_id → plne podložené
// (complete || full_loaded_at) z JEDNÉHO snapshotu evRows (stavy 000044).
// Kľúč = kanonický UUID tvar (uuidString) — rovnaký tvar ako v pamäti aj v
// report hypotézach.
func evidenceFullBackedSet(evRows []store.Evidence) map[string]bool {
	set := make(map[string]bool, len(evRows))
	for i := range evRows {
		set[uuidString(evRows[i].ID)] = evRows[i].Complete || evRows[i].FullLoadedAt.Valid
	}
	return set
}

// allFullBacked — fakt je plne podložený len keď VŠETKY jeho evidence ids sú
// plne podložené; prázdny zoznam = false (žiadny dôkaz, žiadne podloženie).
func allFullBacked(ids []string, set map[string]bool) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range ids {
		if !set[id] {
			return false
		}
	}
	return true
}

// evidenceCoverageStatus — status pokusu o zdroj z uloženého raw_resultu.
// Poradie klasifikátorov: tool_error obálka (E14/E15 — call zlyhal, nie
// prázdno) → necitovateľné prázdno (requirement; citovateľná prázdna obálka nesie
// porovnávací obsah, preto ostáva `ok`) → ok.
func evidenceCoverageStatus(raw []byte) string {
	switch {
	case citation.IsToolErrorEnvelope(raw):
		return agentloop.CoverageStatusError
	case citation.IsEmptyEvidence(raw) && !citation.IsCitableEmpty(raw):
		return agentloop.CoverageStatusEmpty
	default:
		return agentloop.CoverageStatusOK
	}
}

// --- onClosedMaterialize: Manager.OnClosed hook ----------------------------

// onClosedMaterialize — housekeeping po closed prechode (requirement F-401)
// materializuj evidence excerpty do report.json (self-contained po 90 dňoch,
// DS-02 ordering — excerpt MUSÍ existovať pred retention
// mazaním, DeleteOlderThan komentár v repo_findings.go). reportFound=false =
// reportový riadok ešte neexistuje (requirement poradie). S-M3 (review finding
// AK-3, D2=(a)): namiesto tichého INFO skipu sa investigácia reklasifikuje
// na failed + stall_reason=report_missing (reportMissingMarkFailed), aby
// strata reportu bola viditeľná v problems zozname. review finding (nález 7)
// keď report existuje (investigácia ostáva closed), ACTIVE hypotézy sa
// prepnú na ABANDONED (abandonActiveHypotheses) — failed vetva sa ich
// NEDOTÝKA (failed nie je uzavretie rozhodnutím). Chyba hooku sa do
// stavového stroja nevracia (Manager.OnClosed je best-effort).
func onClosedMaterialize(repos store.Repos, log invLogger) func(context.Context, string) {
	return func(ctx context.Context, investigationID string) {
		if repos.Evidence == nil {
			return
		}
		invID, err := store.ParseUUID(investigationID)
		if err != nil {
			log.Warn("investigate: onClosed materializácia — neplatné investigation id", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
			return
		}
		found, err := repos.Evidence.MaterializeExcerpts(ctx, invID)
		switch {
		case err != nil:
			log.Error("investigate: onClosed materializácia excerptov zlyhala", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
		case !found:
			reportMissingMarkFailed(ctx, repos, log, invID)
		default:
			// Report existuje → investigácia ostáva closed; ACTIVE hypotézy
			// nemajú po uzavretí čo znamenať "ešte sa rozhoduje".
			abandonActiveHypotheses(ctx, repos, log, invID)
		}
	}
}

// hypothesisReasonAbandonedOnClose — reason stĺpec E-06 (nullable TEXT) pre
// hypotézu prepnutú na ABANDONED pri uzavretí investigácie (review finding
// nález 7). Strojovo čitateľný prefix + slovenský dôvod: prefix drží
// filtrovateľnosť v analytike (konvencia reason tokenov ako
// phantom_evidence_ids), slovenský text je audit trail pre editora.
const hypothesisReasonAbandonedOnClose = "abandoned_on_close: hypotéza ostala otvorená po uzavretí investigácie (bez ďalšieho sledovania)"

// abandonActiveHypotheses — close hook (review finding nález 7): po uzavretí
// investigácie nesmie ostať hypotéza ACTIVE — ACTIVE je survivor stav behu,
// po closed už nič nečaká na rozhodnutie. Každý ACTIVE riadok sa prepne na
// ABANDONED (migrácia 000040) s reason textom; ostatné statusy (PROVEN,
// ELIMINATED, UNRESOLVED, REJECTED_CLAIM) sa NEMENIA. report.json sa
// nemutuje — zdroj pravdy o stave hypotéz je tabuľka hypothesis (Frozen Spec
// v2 D7), doručený snapshot ostáva forenzným záznamom.
//
// Ord law (TRAP): ListByInvestigation vracia riadky ORDER BY ord, UpsertAll
// odvodzuje ord z indexu slice a reconcile DELETE maže ord > len. Slice sa
// preto NESMIE preusporiadať ani prefiltrovať — inak by sa stav zapísal na
// cudzí ord a riadok by sa stratil.
//
// Best-effort kontrakt OnClosed: nil repo = tichý skip, chyby sa logujú
// (ERROR) a hook pokračuje; stavový stroj sa nedotýka, žiadna panika.
func abandonActiveHypotheses(ctx context.Context, repos store.Repos, log invLogger, invID pgtype.UUID) {
	if repos.Hypotheses == nil {
		return
	}
	rows, err := repos.Hypotheses.ListByInvestigation(ctx, invID)
	if err != nil {
		log.Error("investigate: onClosed — načítanie hypotéz zlyhalo, ABANDONED sa nezapísal", map[string]any{
			"investigation_id": invID.String(), "err": err.Error(),
		})
		return
	}
	changed := 0
	for i := range rows {
		if rows[i].Status != agentloop.StatusActive {
			continue
		}
		rows[i].Status = agentloop.StatusAbandoned
		rows[i].Reason = store.Text(hypothesisReasonAbandonedOnClose)
		changed++
	}
	if changed == 0 {
		// Žiadna ACTIVE hypotéza → žiadny zápis (idempotentný re-run hooku,
		// žiadny ord churn pri uzavretí bez survivorov).
		return
	}
	if err := repos.Hypotheses.UpsertAll(ctx, invID, rows); err != nil {
		log.Error("investigate: onClosed — zápis ABANDONED hypotéz zlyhal", map[string]any{
			"investigation_id": invID.String(), "abandoned": changed, "err": err.Error(),
		})
	}
}

// reportMissingMarkFailed — S-M3 (review finding, AK-3): reportový riadok po
// closed neexistuje (MaterializeExcerpts found=false) → investigation
// state=failed + stall_reason=report_missing (hodnota z migrácie 000033).
//
// Prechod closed→failed NIE JE v core matici (state.go: closed je sink) —
// OnClosed hook beží až PO housekeeping prechode, mimo Managera. Preto sa
// zapisuje presne tou istou dvojicou ako Manager.applyTransition: najprv
// Update riadku, potom inv.state_transition event (seq = LastSeq+1) — žiadna
// nová generická cesta, matica ani jej testy sa nemenia. Recover failed
// neenumeruje (nonTerminalWorkStates), takže tu nevzniká auto-retry (žiadne
// ďalšie tokeny). Chyba je best-effort (OnClosed kontrakt): loguje sa, ale
// hook nespadne. Telo je rozdelené (funlen, lint-advisory): orchestrácia tu,
// row→event zápis v persistReportMissingFailed/appendReportMissingTransition.
func reportMissingMarkFailed(ctx context.Context, repos store.Repos, log invLogger, invID pgtype.UUID) {
	if repos.Investigations == nil || repos.InvEvents == nil {
		log.Warn("investigate: onClosed — report riadok neexistuje, failed sa nezapísal (store nedostupný)", map[string]any{
			"investigation_id": invID.String(), "stall_reason": string(investigate.StallReasonReportMissing),
		})
		return
	}
	inv, err := repos.Investigations.Get(ctx, invID)
	if err != nil {
		log.Error("investigate: onClosed — načítanie investigácie zlyhalo, failed sa nezapísal", map[string]any{
			"investigation_id": invID.String(), "err": err.Error(),
		})
		return
	}
	if inv.State != string(investigate.StateClosed) {
		// Idempotencia/obrana: už preklasifikovaná alebo cudzí stav — nič
		// neprepisujeme (opakovaný hook nesmie zmeniť iný stav).
		log.Warn("investigate: onClosed — report riadok neexistuje, stav nie je closed (bez zmeny)", map[string]any{
			"investigation_id": invID.String(), "state": inv.State,
		})
		return
	}
	if !persistReportMissingFailed(ctx, repos, log, invID, inv) {
		return
	}
	log.Warn("investigate: onClosed — report riadok neexistuje, investigácia → failed", map[string]any{
		"investigation_id": invID.String(), "stall_reason": string(investigate.StallReasonReportMissing),
	})
}

// persistReportMissingFailed — row update + inv.state_transition event
// (seq = LastSeq+1) v poradí Manager.applyTransition. false = zápis zlyhal
// a chyba už bola zalogovaná (volajúci nesmie logovať úspech).
func persistReportMissingFailed(ctx context.Context, repos store.Repos, log invLogger,
	invID pgtype.UUID, inv store.Investigation) bool {
	from := investigate.State(inv.State)
	inv.State = string(investigate.StateFailed)
	inv.StallReason = pgtype.Text{String: string(investigate.StallReasonReportMissing), Valid: true}
	if err := repos.Investigations.Update(ctx, inv); err != nil {
		log.Error("investigate: onClosed — zápis failed zlyhal", map[string]any{
			"investigation_id": invID.String(), "err": err.Error(),
		})
		return false
	}
	payload, err := investigate.TransitionPayload{
		From:    from,
		To:      investigate.StateFailed,
		Attempt: int(inv.Attempt),
		Reason:  string(investigate.StallReasonReportMissing),
	}.Marshal()
	if err != nil {
		log.Error("investigate: onClosed — payload prechodu sa nepodarilo zostaviť", map[string]any{
			"investigation_id": invID.String(), "err": err.Error(),
		})
		return false
	}
	seq, err := repos.InvEvents.LastSeq(ctx, invID)
	if err != nil {
		log.Error("investigate: onClosed — posledná event seq zlyhala", map[string]any{
			"investigation_id": invID.String(), "err": err.Error(),
		})
		return false
	}
	return appendReportMissingTransition(ctx, repos, log, invID, seq+1, payload)
}

// appendReportMissingTransition — E-04 event zápis s jediným ERROR logom
// (best-effort: false = hook pokračuje bez paniky).
func appendReportMissingTransition(ctx context.Context, repos store.Repos, log invLogger,
	invID pgtype.UUID, seq int64, payload []byte) bool {
	err := repos.InvEvents.Append(ctx, store.InvestigationEvent{
		ID:              store.NewID(),
		InvestigationID: invID,
		Seq:             seq,
		Type:            investigate.EventTypeStateTransition,
		Payload:         payload,
		Ts:              time.Now().UTC(),
	})
	if err != nil {
		log.Error("investigate: onClosed — event prechodu sa nepodarilo zapísať", map[string]any{
			"investigation_id": invID.String(), "err": err.Error(),
		})
		return false
	}
	return true
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement AK-3b: SOEnvelopeDisabledRecorder wiring na konstrukčnom mieste Config (newSOEnvelopeMetric) — jediná zmena v tomto súbore, adaptér žije v so_envelope_adapter.go)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (review finding remediation cyklus 2: reportMissingMarkFailed rozdelený na persistReportMissingFailed + appendReportMissingTransition — funlen 63→27/30/16, poradie row→event a log hlášky nezmenené)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4b: Config.LLMEmptyOutputRecorder wiring — newLLMEmptyOutputMetric(e.metrics) vedľa ToolEmptyResultRecorder; nil metrics = no-op adaptér, adaptér žije v llm_empty_output_adapter.go)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S1: AK-3 createClusterContextSeedRow zapisuje raw_result cez kanonický choke point jsonbSafeEvidence (hash pôvodných bajtov nedotknutý); AK-1 eliminationAbsenceIDs klasifikuje aj IsAbsenceLike (absence text bez empty flagu) a počíta gnothective_absence_unflagged_total; AK-4 GateReport dostáva absenceUnflaggedMetric recorder)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S4/AK-5: gateDraftResult — citation.ApplyDowngrade → ApplyDowngradeObserved s newCitationRepairMetric(a.metrics) recorderom (nil-safe); okrajové dropy idú do claim-drop countera rovnakým seamom ako review finding repair dropy)

// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S6: evidenceRecorderAdapter.metrics → evidence_bytes_total po úspešnom Create; investigationMemoryAdapter.metrics → memory_facts_total + memory_facts_with_full_evidence_total (P3 predikát Exists && (Complete || FullLoaded)) v recordFactSaved; obe metriky nastavované po konštrukcii, nil = no-op)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S1: unbackedEliminationIndexes + applyDerivedSurvivorVerdict call sites — seeds=nil + step-3 plan markers (seed kompozícia implementovaná v S3); správanie adaptéra v tomto kroku nezmenené)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: eliminationAbsence.seeds z jedného ListByInvestigation snapshotu (clusterContextSeedIDs, ok=false fail-closed), seed-aware unbackedEliminationIndexes/applyDerivedSurvivorVerdict, AK-4 applyStatementClaimGrounding decider po survivor recompute (PROVEN-only, DowngradeRootCause→UNPROVEN, StatementGrounding diagnostika, gate_unavailable pri nedostupnej seed klasifikácii))

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
