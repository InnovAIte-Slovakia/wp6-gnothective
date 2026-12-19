package main

// Report sink (E-07): Save/prepareReport, verdict-reason choke points, hypothesis
// persistence, review-queue population and the citation/statement repair gates.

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
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/reportgen"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// reportSinkAdapter — E-07 report riadok (1:1 k investigácii). Reportgenerator
// (markdown + report.json + JSON-Schema validácia + data_coverage) je requirement
// (#34, internal/core/reportgen): markdown = reportgen.GenerateMarkdown,
// json = serializovaný FinalReport (obsahuje budget_used — AK requirement, root_cause
// hypotézy, claims, problem, degraded, data_coverage).
// NOT NULL stĺpce 000008 uspokojené: root_cause_status normalizovaný loopom
// ∈ {PROVEN, ELIMINATED_ALL, UNRESOLVED}; confidence NULL-able → platná
// hodnota; verifier_verdict NULL-able → NULL keď loop report nenesie verdikt
// (verifier nebežal/skipnutý kolíziou/zlyhal → VerifierVerdict="", requirement
// runQuorumVerifier píše "approved"/"degraded"/"rejected", #86); quorum_degraded
// = report surface field Degraded (requirement, S9/S10) — synthesizeReport ho nastaví
// true pre
// budget/turn/wall exhaust (nikdy-prázdny report je vždy degradovaný),
// runQuorumVerifier ho upraví per quorum ruling (kolízia→true, súhlas/nesúhlas
// →false). Heuristika status==UNRESOLVED je nahradená priamym surface fieldom.
type reportSinkAdapter struct {
	repo     store.ReportRepository
	evidence store.EvidenceRepository // requirement: data_coverage derived z evidence riadkov; requirement: citation gate zdroj evidence
	// hypotheses — S2: E-06 zrkadlo finálnych hypotéz reportu (po
	// citation gate, t. j. vrátane downgradovaných claimov). nil = časť nie je
	// zapojená (report-only, pôvodné správanie).
	hypotheses store.HypothesisRepository
	// pool — S2: tx-kapacita pre zápis report riadku a hypotéz v
	// JEDNEJ tx (AK-4 all-or-nothing). nil (test wiring) → fallback: report sa
	// zapíše ako doteraz a hypotézy netransakčne cez hypotheses repo + WARN raz.
	pool      *pgxpool.Pool
	log       investigate.Logger
	now       func() time.Time
	threshold float64 // GNOT_CITATION_THRESHOLD (requirement, default 0.95; requirement)
	// audit — review finding S-M2 (AK-2): E-14 zapis chybovej vetvy Save
	// (investigation kontext je tu; metrický signál nesie recorder seam v
	// AgentLoop). nil (testy / minimal wiring) → skip, WARN log ostáva.
	// Nastavuje sa po konštrukcii (sink.audit = e.repos.Audit, rovnaký vzor
	// ako unavailableAttempts) — bez zmeny signatúry newReportSink.
	audit store.AuditRepository
	// reviewQueue — review finding S2 (F3 population hook): review_queue
	// seam. Save zakladá review bod v TEJ ISTEJ tx ako report + hypotézy pre
	// dve bunky A4 tabuľky pravdy (UNPROVEN → unproven_finding, UnverifiedClaims
	// → disputed_proven). nil (staré/testovacie wiringy) → hook je no-op
	// (zero-diff pôvodných ciest), rovnaká kultúra ako hypotheses seam.
	// Nastavuje sa po konštrukcii (sink.reviewQueue = e.repos.ReviewQueue,
	// rovnaký vzor ako audit) — bez zmeny signatúry newReportSink.
	reviewQueue store.ReviewQueueRepository
	// metrics — review finding (AK-2): business metriky pre D13 statement
	// grounding (gnothective_statement_grounding_skipped_total{reason}). Rovnaká
	// inštancia ako v investigationExecutori (meter je idempotentný per meno,
	// §2.8). Nastavuje sa po konštrukcii (sink.metrics = e.metrics, rovnaký vzor
	// ako audit/reviewQueue) — bez zmeny signatúry newReportSink. nil (staré/
	// testovacie wiringy) → no-op (nil-seam kultúra).
	metrics *telemetry.Metrics
	// unavailableAttempts — requirement: per-run accessor zaznamenaných
	// pokusov o unavailable tool (mcpToolsRunner.unavailableAttemptSet; wiring
	// v investigationExecutor.Run). nil = bez merania (staré/testovacie
	// wiringy) → data_limited sa nepočíta (zero-diff).
	unavailableAttempts func() []string
	// unavailableTools — requirement: mená nástrojov bez handlera pre
	// tento beh (unavailableToolSetForRun — zdieľaný výpočet s
	// unavailableToolsNote); zdroj heuristického skenu renderovaného report
	// textu (provenance "heuristic"). Prázdne → sken sa preskočí (no-op).
	unavailableTools []string
	// datasourceVocabulary — review finding (#218 nález 1/AK-1(c)): ohraničený slovník
	// datasource mien pre matching free-text eliminačných dôvodov
	// (deployment source registry = katalóg registrovaných nástrojov;
	// nastavuje sa po konštrukcii, rovnaký vzor ako unavailableTools).
	datasourceVocabulary []string
	// txFallbackWarnOnce — jednorazový WARN, keď sink nemá tx-kapacitu a
	// hypotézy sa zapisujú netransakčne (slabšia atomicita; report ostáva
	// perzistentný — spec #161 S2 fallback kultúra).
	txFallbackWarnOnce sync.Once
	// memory — review finding S4 (AK-7): investigation_memory read pre
	// additive memory_summary v report.json (fakty + ich P3 full_backed).
	// Nil (staré/testovacie wiringy) → kľúč v reporte chýba (omitempty),
	// zero-diff pôvodných ciest; nastavuje sa po konštrukcii (sink.memory =
	// e.repos.InvestigationMemory, rovnaký vzor ako audit/reviewQueue).
	memory store.InvestigationMemoryRepository
}

var _ agentloop.ReportSink = (*reportSinkAdapter)(nil)

// S-F (AK-3): sink je zároveň ReportGate port — gate nad draftom
// beží v loop fáze pred quorum verifierom (fail-fast).
var _ agentloop.ReportGate = (*reportSinkAdapter)(nil)

func newReportSink(repo store.ReportRepository, evidence store.EvidenceRepository,
	hypotheses store.HypothesisRepository, pool *pgxpool.Pool, log investigate.Logger) *reportSinkAdapter {
	return &reportSinkAdapter{
		repo: repo, evidence: evidence, hypotheses: hypotheses, pool: pool, log: log, now: time.Now,
		// requirement: prah z env; neplatná hodnota → default + WARN (nie fail-fast
		// rovnaký loader ako report sink, nie config.Load).
		threshold: citation.LoadThreshold(os.LookupEnv, log),
	}
}

// Save — upsert reportu (unique index report_investigation_key = 1:1):
// neexistujúci → Create; existujúci → Update (prepís verdict, ID/created_at
// zachované — report patrí investigácii, nie pokusu). Materializácia
// excerptov pri close (OnClosed) beží AŽ PO tomto Save, takže excerpt kľúče
// v json neboli doteraz prepísané (poradie: Run→Save, close→materialize).
// R4 advisory refactor: kohézne bloky vyčlenené do loadExistingReport/
// fillNeverEmpty/renderReport — control flow, DB volania aj error returns
// sú byte-ekvivalentné s pôvodným telom (funlen parity).
//
// S2: finálny stav reportu (po citation gate — downgradované
// claimy už v report.Hypotheses) sa zrkadlí do E-06. Keď je k dispozícii
// pool, report riadok + hypotézy idú v JEDNEJ tx (store.NewRepos(tx), AK-4
// all-or-nothing); bez tx-kapacity (nil pool v testovom wiringu) sa report
// zapíše ako doteraz a hypotézy netransakčne cez pool-backed repo (WARN raz,
// slabšia atomicita).
//
// R1 (sonar go:S3776 16>15 + funlen 61>50): stavba vstupov pre
// riadok je v prepareReport, netransakčná cesta v saveReportFallback;
// control flow, error wrapping a WARN logy zostávajú nezmenené.
func (a *reportSinkAdapter) Save(ctx context.Context, investigationID string, report agentloop.FinalReport) (saveErr error) {
	// review finding S-M2 (AK-2): KAŽDÁ chybová vetva Save musí zanechať
	// E-14 audit záznam — incident 92e1d556: Save padal a jediná stopa bol
	// WARN log (healthz ok, report stratený). Deferred hook drží JEDNO miesto
	// namiesto šiestich `return err` (control flow sa nemení).
	defer func() {
		if saveErr != nil && a != nil && a.audit != nil {
			auditReportSaveFailure(ctx, a.audit, a.log, investigationID, saveErr)
		}
	}()
	if a == nil || a.repo == nil {
		return errors.New("investigate: report sink bez repository")
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return fmt.Errorf("investigate: report investigation id: %w", err)
	}

	existing, hasExisting, markdown, jsonBytes, err := a.prepareReport(ctx, investigationID, invID, &report)
	if err != nil {
		return err
	}

	// review finding S2 (F3): review bod sa stavia z FINÁLNEHO reportu
	// (prepareReport už aplikoval citation gate + data_limited), aby statement
	// a survivors snapshot zodpovedali tomu, čo sa perzistuje. nil = žiadny
	// review bod (staré cesty, nil seam, ani jedna bunka A4).
	review := a.reviewQueueRow(invID, report)

	// requirement (I3): riadok nesie tú istú data_limited anotáciu, akú má
	// report.json — applyDataLimited bežal v prepareReport vyššie (poradie:
	// loadExisting → fillNeverEmpty → citation gate → applyDataLimited →
	// renderReport), takže stĺpce a dokument sa marshallujú z toho istého stavu
	// reportu (write-through parita; testované).
	sourcesJSON, err := dataLimitedSourcesJSON(report.DataLimitedSources)
	if err != nil {
		return err
	}

	row := store.Report{
		ID:                 store.NewID(),
		InvestigationID:    invID,
		RootCauseStatus:    report.RootCause.Status,
		Confidence:         pgtype.Float8{Float64: report.RootCause.Confidence, Valid: true},
		Markdown:           markdown,
		JSON:               jsonBytes,
		VerifierVerdict:    pgtype.Text{String: report.VerifierVerdict, Valid: report.VerifierVerdict != ""}, // "" → NULL (requirement: verifier nebežal/skip/zlyhal)
		QuorumDegraded:     report.Degraded,                                                                  // requirement surface field (synthesizeReport/runQuorumVerifier), nie heuristika status==UNRESOLVED; review finding #218: stĺpec ostáva bool, dôvod nesie report.json degraded_kind (FinalReport marshal)
		DataLimited:        report.DataLimited,                                                               // requirement (#177): honest verdict príznak z applyDataLimited
		DataLimitedSources: sourcesJSON,                                                                      // requirement (#177): jsonb zrkadlo report.json data_limited_sources
		CreatedAt:          a.now(),
	}
	if hasExisting {
		row.ID = existing.ID
		row.CreatedAt = existing.CreatedAt
	}

	// S2: E-06 zrkadlo finálnych hypotéz (po citation gate —
	// downgradovaný claim má status UNRESOLVED + elimination_reason).
	// review finding #209 D3: rejected claims (mimo hypotheses[]) sa perzistujú tiež —
	// so statusom REJECTED_CLAIM, za hypotézami (ord H+1..H+R).
	hyps, persistHyps := a.hypothesisRowsForPersistence(investigationID, report.Hypotheses, report.RejectedClaims)
	if persistHyps && a.pool != nil {
		return a.saveReportAndHypotheses(ctx, row, hasExisting, invID, hyps, review)
	}
	return a.saveReportFallback(ctx, row, hasExisting, invID, hyps, persistHyps, review)
}

// prepareReport — R1 rozklad Save: load-existing (+carry degraded)
// never-empty normalizácia, citation gate, render a JSON-schema validácia.
// Control flow, DB volania aj error returns sú zhodné s pôvodným telom Save;
// report sa mutuje cez pointer (caller vidí finálne, gated Hypotheses).
func (a *reportSinkAdapter) prepareReport(ctx context.Context, investigationID string, invID pgtype.UUID,
	report *agentloop.FinalReport) (store.Report, bool, string, []byte, error) {
	existing, hasExisting, gErr := a.loadExistingReport(ctx, invID, report)
	if gErr != nil {
		return store.Report{}, false, "", nil, gErr
	}

	// D2 + review finding (#218 nález 5/AK-5): evidence riadky sa čítajú
	// RAZ pre celý report (data_coverage aj tool-call ledger) — dva nezávislé
	// ListByInvestigation by mohli vidieť iný snapshot a kniha by sa rozišla
	// s coverage v tom istom dokumente.
	evRows, evErr := a.loadEvidenceRows(ctx, invID)
	if evErr != nil {
		// review finding (AK-3 + pravidlo 1): chyba čítania evidence riadkov
		// znamená prázdne coverage aj ledger — to nie je čistý beh, takže sa
		// WARNuje a report nesie fail-closed signál (UnverifiedClaims +
		// "gate_unavailable: load_evidence_rows") namiesto tichého nil.
		a.log.Warn("evidence_rows_store_unavailable", map[string]any{
			"investigation_id": investigationID, "err": evErr.Error(),
		})
		markGateUnavailable(report, gateIDLoadEvidenceRows)
	}

	fillNeverEmpty(report, evRows)
	// S-F: ak gate už prebehla v loop fáze (ReportGate) nad draftom
	// verdikty sú aplikované v reporte a gate sa NEOPAKUJE — inak by sa gate
	// vykonal dvakrát s potenciálne inými vstupmi (Save normalizuje claims až
	// nižšie) a loop-ové rozhodnutie o verifierovi by stratilo oporu.
	if !report.CitationGateDone {
		*report = a.applyCitationGate(ctx, investigationID, *report)
	}
	// requirement (I2): data_limited detekcia AŽ po citation gate (text
	// reportu je finálny) a PRED renderReport (polia sa marshallujú do
	// report.json) — viď applyDataLimited.
	a.applyDataLimited(report, evRows)
	// review finding (#218 nález 2/AK-2): verdikt je po gate/data_limited FINÁLNY —
	// choke-point garantuje, že každý ne-PROVEN report nesie neprázdny
	// verdict_reason (writer bug = WARN, nie tichý report).
	a.ensureNonProvenVerdictReason(investigationID, report)
	// review finding: verifier failures sú ZÁVÄZNÉ — bunka (4) kvórum
	// tabuľky nemutuje status, takže druhý recompute tu (po gate bloku a po
	// ensure reason) musí pretaviť verifier verdikt do verdiktu reportu.
	// Narrowing write path: PROVEN smie padnúť na PC/UNRESOLVED, nikdy opačne;
	// report bez bunky (4) sa NEDOTKNE (zero-diff).
	a.applyVerifierFailureBinding(ctx, investigationID, report)
	// review finding: PROVEN verdikt musí tiež niesť strojový dôvod — choke-point
	// je ZÁMERNE až za verifier recompute (pred ním by PROVEN mohol padnúť a
	// report by si odniesol dôvod začínajúci "proven:" na ne-PROVEN verdikte).
	// Existujúci dôvod (survivor segment, downgrade segment) sa neprepisuje.
	a.ensureProvenVerdictReason(report)

	// review finding (#218 nález 5/AK-5): kniha tool callov — per-kind counters vs
	// budget_used.tool_calls vs evidence riadky (detail v
	// agentloop.ToolCallLedger). Až po gate/data_limited, PRED renderReport,
	// takže report.json aj riadok nesú ten istý dokument (write-through).
	attachToolCallLedger(report, evRows)

	// review finding S4 (AK-7 základ): additive memory_summary — fakty
	// pamäte + P3 podloženie eliminated_by dôkazov. Až po gate/data_limited
	// (hypotézy sú finálne) a PRED renderReport, takže report.json nesie
	// dokument z toho istého stavu ako riadok (write-through).
	a.populateMemorySummary(ctx, investigationID, report, evRows)

	markdown, jsonBytes, err := renderReport(*report)
	if err != nil {
		return store.Report{}, false, "", nil, err
	}
	// AC: validácia report.json per §2.4 JSON Schéma. Nevalidný report
	// NEzahadzujeme (never-empty F-402/F-303 > striktná validácia) — persistne sa
	// a dôvod sa zaloguje; validný tvar garantuje reportgen + unit testy.
	if verr := reportgen.ValidateReport(jsonBytes); verr != nil {
		a.log.Warn("report_json_nevalidny", map[string]any{
			"investigation_id": investigationID, "err": verr.Error(),
		})
	}
	return existing, hasExisting, markdown, jsonBytes, nil
}

// verdictReasonMissingFmt — review finding (#218 nález 2/AK-2): deterministický default
// verdict_reason pre ne-PROVEN report bez explicitného dôvodu. Vzniká len keď
// žiadny writer (quorum/gate/grounding/survivor aritmetika) dôvod nezapísal —
// teda writer bug, ktorý WARN verdikt_reason_missing surfacuje. Slovenské
// znenie drží produktový jazyk reportov (markdown sekcie sú slovenské).
const verdictReasonMissingFmt = "verdikt bez explicitného dôvodu (downgrade na %s)"

// verdictReasonMissingStatus — label pre prázdny status v default segmente
// (normalizácia statusu je zodpovednosť loopu; choke-point nesmie vygenerovať
// "downgrade na )").
const verdictReasonMissingStatus = "nezadaný"

// ensureNonProvenVerdictReason — review finding (#218 nález 2/AK-2) choke-point
// AK-2 hovorí "každý ne-PROVEN verdikt nesie neprázdny verdict_reason".
// Štrukturálna garancia je až tu — po finalizácii verdiktu (citation gate +
// data_limited) a pred renderom/validáciou:
//   - PROVEN → bez zásahu (reason nie je povinný),
//   - neprázdny reason → bez zásahu (writer dôvod dodal),
//   - ne-PROVEN + prázdny reason → deterministický default + WARN
//     verdikt_reason_missing (chýbajúci dôvod je writer bug, ktorý sa nesmie
//     stratiť ticho).
func (a *reportSinkAdapter) ensureNonProvenVerdictReason(investigationID string, report *agentloop.FinalReport) {
	if report.RootCause.Status == agentloop.StatusProven || report.VerdictReason != "" {
		return
	}
	status := report.RootCause.Status
	if strings.TrimSpace(status) == "" {
		status = verdictReasonMissingStatus
	}
	report.VerdictReason = fmt.Sprintf(verdictReasonMissingFmt, status)
	a.log.Warn("verdict_reason_missing", map[string]any{
		"investigation_id":  investigationID,
		"root_cause_status": status,
		"injected_reason":   report.VerdictReason,
	})
}

// provenVerdictReasonFmt — review finding: strojový dôvod PROVEN verdiktu. Do
// #273 platil kontrakt „každý verdikt nesie strojový reason" len pre ne-PROVEN
// (ensureNonProvenVerdictReason) — PROVEN reporty odchádzali s prázdnym
// verdict_reason (korpus: golden 52×, corpus-v2 15×, corpus-v3 8× PROVEN, z
// toho bdb96c6a je presne prípad z). Formát pomenúva tri veci, ktoré
// sú re-konštruovateľné z ULOŽENÉHO reportu (#263 invariant — žiadne
// runtime-only dáta): počet SUPPORT držiteľov, počet vyvrátených rivalov a
// decisive evidence ID; chvost „u drzitela" drží produktový jazyk issue.
const provenVerdictReasonFmt = "proven: %d support holder(s), %d rivals countered (evidence=%s), %d unverified u drzitela"

// provenVerdictReasonMaxEvidenceIDs — strop počtu evidence ID v dôvode; dôvod
// je čitateľný riadok reportu, nie dump celého decisive setu. Zvyšok sa
// signalizuje príponou "+N" (deterministické, žiadna strata informácie o počte).
const provenVerdictReasonMaxEvidenceIDs = 5

// provenVerdictReasonNoEvidence — explicitný placeholder: prázdny výraz
// "evidence=" by čitateľovi tvrdil, že dôkazy nie sú, nie že ich report
// neeviduje (legacy PROVEN reporty pred #204 decisive_evidence_ids nemajú).
const provenVerdictReasonNoEvidence = "none"

// provenHolderStatusSurvived — lifecycle status držiteľa v hypotézach[]
// (agentloop ho exportuje len ako neexportovanú konštantu; cmd drží text
// zrkadlovo, rovnako ako pri iných lifecycle slovách reportu).
const provenHolderStatusSurvived = "SURVIVED"

// ensureProvenVerdictReason — review finding choke-point, symetrický k
// ensureNonProvenVerdictReason: PROVEN verdikt bez dôvodu dostane strojový
// reason zložený VÝHRADNE z polí uloženého reportu. Volá sa po poslednom
// mieste, ktoré môže status zmeniť (applyVerifierFailureBinding) — inak by
// downgradovaný report niesol dôvod začínajúci "proven:". Existujúci dôvod sa
// NIKDY neprepisuje (survivor/PROVEN vetvy s vlastným segmentom si ho držia);
// status sa nemení (popisná vrstva, AK #273 „žiadna zmena statusov").
func (a *reportSinkAdapter) ensureProvenVerdictReason(report *agentloop.FinalReport) {
	if report.RootCause.Status != agentloop.StatusProven || report.VerdictReason != "" {
		return
	}
	report.VerdictReason = provenVerdictReason(report)
}

// provenVerdictReason — kompozícia PROVEN dôvodu (pure, deterministická;
// poradie evidence ID = poradie reportu, žiadne mapy v návrate).
func provenVerdictReason(report *agentloop.FinalReport) string {
	holders, holderIDs := provenSupportHolders(report.Hypotheses)
	if holders == 0 {
		// Report bez lifecycle hypotéz (legacy pred #204, resp. model
		// hypotézy nedodal): držiteľom je samotný root_cause — dôvod nesmie
		// tvrdiť „0 support holder(s)", keď verdikt drží statement.
		holders = 1
	}
	return fmt.Sprintf(provenVerdictReasonFmt,
		holders,
		provenCounteredRivals(report.Hypotheses),
		provenReasonEvidence(report.DecisiveEvidenceIDs, holderIDs, report.RootCause.EvidenceIDs),
		provenUnverifiedAtHolder(report, holderIDs),
	)
}

// provenSupportHolders — počet hypotéz v survivor stave (držitelia) +
// zjednotené evidence ID držiteľov v poradí reportu.
func provenSupportHolders(hypotheses []agentloop.Hypothesis) (int, []string) {
	holders := 0
	ids := make([]string, 0)
	for i := range hypotheses {
		if !isProvenHolderStatus(hypotheses[i].Status) {
			continue
		}
		holders++
		ids = appendUniqueEvidenceIDs(ids, hypotheses[i].EvidenceIDs)
	}
	return holders, ids
}

// isProvenHolderStatus — survivor status držiteľa (case-insensitive: model aj
// legacy korpus posielajú malé písmená).
func isProvenHolderStatus(status string) bool {
	up := strings.ToUpper(strings.TrimSpace(status))
	return up == agentloop.StatusProven || up == provenHolderStatusSurvived
}

// provenCounteredRivals — počet vyvrátených rivalov: eliminované hypotézy
// (legacy korpus pred #204 eliminated_by neniesol, status je tam jediná
// uložená stopa protidôkazu — dôvod preto počíta status, nie eliminated_by).
func provenCounteredRivals(hypotheses []agentloop.Hypothesis) int {
	countered := 0
	for i := range hypotheses {
		if agentloop.IsEliminatedHypothesisStatus(hypotheses[i].Status) {
			countered++
		}
	}
	return countered
}

// provenReasonEvidence — decisive evidence ID v dôvode: primárne
// decisive_evidence_ids (Q7/B9), fallback na dôkazy držiteľa a potom na bázu
// root_cause (legacy PROVEN reporty decisive pole ani hypotézy nenesú), inak
// explicitné "none". Strop provenVerdictReasonMaxEvidenceIDs + prípona "+N".
func provenReasonEvidence(decisive, holderIDs, rootCauseIDs []string) string {
	ids := decisive
	if len(ids) == 0 {
		ids = holderIDs
	}
	if len(ids) == 0 {
		ids = rootCauseIDs
	}
	if len(ids) == 0 {
		return provenVerdictReasonNoEvidence
	}
	shown := ids
	rest := 0
	if len(shown) > provenVerdictReasonMaxEvidenceIDs {
		rest = len(shown) - provenVerdictReasonMaxEvidenceIDs
		shown = shown[:provenVerdictReasonMaxEvidenceIDs]
	}
	out := strings.Join(shown, ",")
	if rest > 0 {
		out += fmt.Sprintf("+%d", rest)
	}
	return out
}

// provenUnverifiedAtHolder — počet evidence ID držiteľa, ktoré nesú uložený
// signál neverifikovanosti (citation_failures[] / quote_support_flags[]).
// Re-konštruovateľné z reportu: nič sa nedopočítava z behu. PROVEN prechádza
// R3 len s 0 takýmito ID, takže hodnota je pre korektný PROVEN 0 — pole
// existuje pre legacy/degradované reporty, kde môže byť nenulové.
func provenUnverifiedAtHolder(report *agentloop.FinalReport, holderIDs []string) int {
	if len(holderIDs) == 0 {
		return 0
	}
	holderSet := make(map[string]struct{}, len(holderIDs))
	for _, id := range holderIDs {
		holderSet[id] = struct{}{}
	}
	flagged := make(map[string]struct{})
	for i := range report.CitationFailures {
		if _, ok := holderSet[report.CitationFailures[i].EvidenceID]; ok {
			flagged[report.CitationFailures[i].EvidenceID] = struct{}{}
		}
	}
	for i := range report.QuoteSupportFlags {
		if _, ok := holderSet[report.QuoteSupportFlags[i].EvidenceID]; ok {
			flagged[report.QuoteSupportFlags[i].EvidenceID] = struct{}{}
		}
	}
	return len(flagged)
}

// appendUniqueEvidenceIDs — množinový append neprázdnych ID so zachovaním
// poradia (deterministický dôvod).
func appendUniqueEvidenceIDs(dst, ids []string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, id := range dst {
		seen[id] = struct{}{}
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		dst = append(dst, id)
	}
	return dst
}

// appendCaveat — review finding: periférne zlyhanie patrí do caveats[], nie do
// verdict_reason (čitateľ nesmie z PROVEN reportu vyčítať neoverenú citáciu).
func appendCaveat(report *agentloop.FinalReport, text string) {
	if report == nil || text == "" {
		return
	}
	report.Caveats = append(report.Caveats, text)
}

// hypothesisRowsForPersistence — E-06 riadky pre tento Save + príznak, či sa
// má hypotézová časť vôbec zapisovať. nil repository = časť nie je zapojená
// (staršie testovacie wiringy) → report-only (pôvodné správanie). Neplatné
// investigation id → mapReportHypotheses vráti ok=false + WARN; táto cesta
// NIKDY nezhodí Save (report sa uloží aj tak).
// review finding #209 D3: hyps = hypotheses[] (status cez normalize), rejected =
// rejected_claims[] (status REJECTED_CLAIM priamo, ord za hypotézami).
func (a *reportSinkAdapter) hypothesisRowsForPersistence(investigationID string, hyps, rejected []agentloop.Hypothesis) ([]store.Hypothesis, bool) {
	if a.hypotheses == nil {
		return nil, false
	}
	return mapReportHypotheses(investigationID, hyps, rejected, a.log)
}

// warnTxFallbackOnce — WARN raz per sink: hypotézy sa zapisujú netransakčne
// (chýbajúca tx-kapacita; report a hypotézy nie sú all-or-nothing).
func (a *reportSinkAdapter) warnTxFallbackOnce() {
	a.txFallbackWarnOnce.Do(func() {
		if a.log != nil {
			a.log.Warn("hypothesis_persist_without_tx", map[string]any{
				"reason": "report sink bez tx-kapacity (nil pool) — report a hypotézy nie sú atomické",
			})
		}
	})
}

// saveReportAndHypotheses — S2/AK-4: report riadok a E-06 hypotézy
// v JEDNEJ pgx tx cez store.NewRepos(tx) (repos podporujú tx, DS-05). Pri
// akejkoľvek chybe sa celá tx vráti (defer rollback) — all-or-nothing:
// nevznikne report bez svojich hypotéz ani hypotézy bez reportu. Commit je
// posledný krok; po ňom je rollback no-op (house vzor InvestigationBridge.
// Claim). Guard na tx-kapacitu robí volajúci (a.pool != nil, upstream db).
// review finding S2: review bod (review != nil) ide do TEJ ISTEJ tx — report
// bez review bodu by stratil review cestu, review bez reportu by ukazoval na
// verdikt, ktorý sa neuložil.
func (a *reportSinkAdapter) saveReportAndHypotheses(ctx context.Context, row store.Report,
	hasExisting bool, invID pgtype.UUID, hyps []store.Hypothesis, review *store.ReviewQueueRow) error {
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("investigate: report save begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // po Commit no-op; inak vráti report+hypotézy pár

	txRepos := store.NewRepos(tx)
	if hasExisting {
		err = txRepos.Reports.Update(ctx, row)
	} else {
		err = txRepos.Reports.Create(ctx, row)
	}
	if err == nil {
		err = txRepos.Hypotheses.UpsertAll(ctx, invID, hyps)
	}
	if err == nil && review != nil {
		err = txRepos.ReviewQueue.EnqueueReportReview(ctx, *review)
	}
	if err != nil {
		return fmt.Errorf("investigate: report save (tx): %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("investigate: report save commit: %w", err)
	}
	return nil
}

// saveReportFallback — R1 rozklad Save: netransakčná cesta zápisu
// (nil pool alebo hypotézová časť nie je zapojená) — report sa zapíše ako
// doteraz (Update existujúceho, inak Create) a pri zapojenej hypotézovej
// časti sa hypotézy zapíšu cez hypotheses repo s jednorazovým WARN (slabšia
// atomicita; report ostáva perzistentný — fallback kultúra #161 S2). Poradie
// volaní (WARN → report write → hypotézy) a error wrapping zhodné s pôvodným
// telom Save. review finding S2: review bod sa v tejto vetve zapisuje tiež
// netransakčne (posledný krok, rovnaká slabšia atomicita) — tx vetva drží
// all-or-nothing.
func (a *reportSinkAdapter) saveReportFallback(ctx context.Context, row store.Report,
	hasExisting bool, invID pgtype.UUID, hyps []store.Hypothesis, persistHyps bool,
	review *store.ReviewQueueRow) error {
	if persistHyps {
		a.warnTxFallbackOnce()
	}
	var err error
	if hasExisting {
		err = a.repo.Update(ctx, row)
	} else {
		err = a.repo.Create(ctx, row)
	}
	if err != nil {
		return err
	}
	if persistHyps {
		if hErr := a.hypotheses.UpsertAll(ctx, invID, hyps); hErr != nil {
			return fmt.Errorf("investigate: hypothesis upsert (bez tx): %w", hErr)
		}
	}
	if review != nil {
		if qErr := a.reviewQueue.EnqueueReportReview(ctx, *review); qErr != nil {
			return fmt.Errorf("investigate: review queue enqueue (bez tx): %w", qErr)
		}
	}
	return nil
}

// --- review finding S2: review_queue population hook ---------------------

// reviewQueueRow — F3 population hook (review finding, F-404): rozhodne
// či tento report zakladá review bod, a postaví riadok. Dve bunky A4 tabuľky
// pravdy, ktoré sa stavom reportu vyjadriť nedajú:
//
//   - UNPROVEN (Q8 cenný nález) → unproven_finding: statement root cause +
//     survivors snapshot [{id, evidence_ids}] z HYPOTÉZ reportu; bez TTL
//     (S-R3 TTL patrí len dispute ceste);
//   - UnverifiedClaims (degradovaná bunka 4) → disputed_proven: objection
//     z VerdictReason + clickable evidence ID z citation failures, TTL 7 dní
//     (store.ReviewDisputeTTL — žiadny env, rule 1).
//
// Priorita: UNPROVEN vyhráva — status je autoritatívny nad flagom, taký report
// nikdy nezakladá dva body. Ani jedna podmienka → nil = žiadny zápis (zero-diff
// starých ciest; unknown_evidence hard reject flag nikdy nenastaví — AK-3, takže
// sám queue bod nezakladá; jeho citation failures sa však od #204 mirrorujú do
// reportu — pri predchádzajúcom UnverifiedClaims nesú contradicting_evidence_ids
// aj phantom ID hard rejectu).
// nil reviewQueue seam (testy bez store) → nil, hook je no-op.
func (a *reportSinkAdapter) reviewQueueRow(invID pgtype.UUID, report agentloop.FinalReport) *store.ReviewQueueRow {
	if a == nil || a.reviewQueue == nil {
		return nil
	}
	now := a.now()
	row := store.ReviewQueueRow{
		InvestigationID: invID,
		Statement:       report.RootCause.Statement,
		CreatedAt:       now,
	}
	switch {
	case report.RootCause.Status == agentloop.StatusUnproven ||
		report.RootCause.Status == agentloop.StatusPotentialCandidate:
		// UNPROVEN (Q8 cenný nález) a od review finding (#265) aj POTENTIAL_CANDIDATE
		// (rozpoznaný kandidát s nevyvráteným rivalom) idú tou istou review
		// cestou — žiadny nový kind (bez zmeny 000036 CHECK, GUI aj API).
		row.Kind = store.ReviewKindUnprovenFinding
		row.Survivors = reviewSurvivorsJSON(survivorsFromHypotheses(report.Hypotheses))
	case report.UnverifiedClaims:
		row.Kind = store.ReviewKindDisputedProven
		row.VerifierObjection = reviewObjection(reviewObjectionText(report))
		row.ContradictingEvidenceIDs = citationFailureEvidenceIDs(report.CitationFailures)
		row.ExpiresAt = store.TstzOr(now.Add(store.ReviewDisputeTTL))
	default:
		return nil
	}
	return &row
}

// reviewSurvivorSnapshot — jsonb tvar review_queue.survivors (000036:
// [{id, evidence_ids}]). Doménový notify Survivor nemá JSON tagy (payload sa
// serializuje inak), preto lokálny snapshot typ s presne DDL tvarom.
type reviewSurvivorSnapshot struct {
	ID          string   `json:"id"`
	EvidenceIDs []string `json:"evidence_ids"`
}

// reviewSurvivorsJSON — survivors snapshot pre review bod; zdieľaná extrakcia
// survivorsFromHypotheses drží notify payload a queue na tej istej množine.
// Marshal snapshotu nemá chybovú cestu — err vetva je obranná (rovnaká
// konvencia ako hypothesisQuotedEvidence).
func reviewSurvivorsJSON(survivors []domain.Survivor) []byte {
	snapshot := make([]reviewSurvivorSnapshot, 0, len(survivors))
	for i := range survivors {
		snapshot = append(snapshot, reviewSurvivorSnapshot{
			ID:          survivors[i].ID,
			EvidenceIDs: survivors[i].EvidenceIDs,
		})
	}
	b, err := json.Marshal(snapshot)
	if err != nil {
		return nil
	}
	return b
}

// maxReviewObjectionBytes — strop verifier objection v review_queue (audit text
// v DB): VerdictReason nie je limitovaný (verifier reason = modelový text,
// citationFailureSummary rastie s počtom failures). 2000 bajtov drží objection
// čitateľný a riadok malý; truncateSeedFindingText reže na rune hranici a "…"
// je súčasť stropu (deterministické, bez env).
const maxReviewObjectionBytes = 2000

// reviewObjection — deterministický objection z textu verifier námietky
// (finálny report nesie segment quorum disagreement s citationFailureSummary +
// verifier reason, teda pole s objectionom). Prázdny text → NULL stĺpec (žiadny
// vymyslený text).
func reviewObjection(verdictReason string) pgtype.Text {
	reason := strings.TrimSpace(verdictReason)
	if reason == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: truncateSeedFindingText(reason, maxReviewObjectionBytes), Valid: true}
}

// quorumCaveatPrefix — review finding: bunka (4) tabuľky pravdy píše poznámku o
// kvórum degradácii do caveats[] (verdict_reason si necháva adjudikovaný PROVEN
// dôvod — #273 rezíduum). Review queue ju musí hľadať tam; inak by objection
// obsahoval "proven: …" namiesto verifier námietky.
const quorumCaveatPrefix = "quorum disagreement (classification="

// reviewObjectionText — text verifier objectionu z FINÁLNEHO reportu: prvý
// quorum-degraded caveat (bunka 4, #276) má prednosť; inak VerdictReason
// (legacy reporty a bunky, ktoré dôvod píšu priamo do verdict_reason).
func reviewObjectionText(report agentloop.FinalReport) string {
	for _, c := range report.Caveats {
		if strings.HasPrefix(c, quorumCaveatPrefix) {
			return c
		}
	}
	return report.VerdictReason
}

// citationFailureEvidenceIDs — distinct evidence ID z citation failures:
// prázdne sa zahodia, duplicity zlúčia, výsledok triedený (deterministický
// obsah review bodu). Po #204 (note 8341 item 4) nesie aj hard-reject report
// citation failures (unknown_evidence) — ak report zároveň nesie
// UnverifiedClaims zo skoršieho signálu, zoznam môže obsahovať phantom ID,
// ktoré nie sú clickable do E-05 (zámer: forenzná stopa, nie dôkaz).
func citationFailureEvidenceIDs(failures []agentloop.VerifierCitationFailure) []string {
	ids := make([]string, 0, len(failures))
	for i := range failures {
		ids = append(ids, failures[i].EvidenceID)
	}
	return sortedUniqueIDs(ids)
}

// mapReportHypotheses — agentloop hypotézy + rejected claims finálneho reportu
// → E-06 store riadky (S2; review finding #209 D3). hypotheses[] idú so
// statusom cez normalizeHypothesisStatus; rejected_claims[] (claimy zamietnuté
// citation gate / phantómovou demóciou) dostanú status REJECTED_CLAIM priamo
// (nie cez normalize — nemajú spúšťať WARN cestu) a radia sa ZA hypotézy:
// ord = 1..H, potom H+1..H+R. UpsertAll odvodzuje ord z poradia v slice a
// reconcile DELETE maže ord > posledný — opakovaný Save toho istého reportu
// je preto stabilný (žiadne duplicity). ID generuje store.NewID() (PK nemá
// default; UpsertAll pri konflikte (investigation_id, ord) existujúce id
// zachová). Neplatné investigation id → (nil, false): hypotézy sa preskočia,
// report sa uloží bez nich (Save to nikdy nezmení na chybu).
func mapReportHypotheses(investigationID string, hyps, rejected []agentloop.Hypothesis, log investigate.Logger) ([]store.Hypothesis, bool) {
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		if log != nil {
			log.Warn("hypothesis_persist_skipped", map[string]any{
				"investigation_id": investigationID, "err": err.Error(),
			})
		}
		return nil, false
	}
	rows := make([]store.Hypothesis, 0, len(hyps)+len(rejected))
	for i := range hyps {
		rows = append(rows, hypothesisRow(invID, hyps[i],
			agentloop.NormalizeHypothesisStatus(hyps[i].Status, log),
			hypothesisEvidenceIDs(investigationID, i, hyps[i].EvidenceIDs, log),
			hypothesisEvidenceIDs(investigationID, i, hyps[i].EliminatedBy, log)))
	}
	for i := range rejected {
		rows = append(rows, hypothesisRow(invID, rejected[i],
			agentloop.StatusRejectedClaim,
			hypothesisEvidenceIDs(investigationID, i, rejected[i].EvidenceIDs, log),
			hypothesisEvidenceIDs(investigationID, i, rejected[i].EliminatedBy, log)))
	}
	return rows, true
}

// hypothesisRow — jeden E-06 riadok zo vstupnej hypotézy/claimu; status je už
// normalizovaný volajúcim (hypotézy) alebo priamo REJECTED_CLAIM (rejected).
// eliminatedBy — Q7 (R1/B7): gate-verified ID podopierajúce
// elimináciu (migrácia 000038); konverzia je tá istá ako pri evidenceIDs.
func hypothesisRow(invID pgtype.UUID, h agentloop.Hypothesis, status string, evidenceIDs, eliminatedBy []pgtype.UUID) store.Hypothesis {
	return store.Hypothesis{
		ID:              store.NewID(),
		InvestigationID: invID,
		Text:            h.Text, // NOT NULL; "" je platná hodnota
		Status:          status,
		EvidenceIDs:     evidenceIDs,
		EliminatedBy:    eliminatedBy,
		QuotedEvidence:  hypothesisQuotedEvidence(h.QuotedEvidence),
		Reason:          hypothesisReason(h.EliminationReason),
	}
}

// hypothesisEvidenceIDs — []string evidence id → uuid[] (000007, NOT NULL
// DEFAULT '{}'). Neplatné UUID sa zahodia s WARN (model môže citovať garbage
// ako "E1"–"E7", #146); prázdny výsledok = prázdne pole (uuidArrayParam nil
// normalizuje na '{}').
func hypothesisEvidenceIDs(investigationID string, hypIndex int, ids []string, log investigate.Logger) []pgtype.UUID {
	out := make([]pgtype.UUID, 0, len(ids))
	for _, raw := range ids {
		id, err := store.ParseUUID(raw)
		if err != nil {
			if log != nil {
				log.Warn("hypothesis_evidence_id_dropped", map[string]any{
					"investigation_id": investigationID,
					"hypothesis_index": hypIndex,
					"evidence_id":      raw,
					"err":              err.Error(),
				})
			}
			continue
		}
		out = append(out, id)
	}
	return out
}

// hypothesisReason — EliminationReason → reason stĺpec (nullable TEXT,
// 000007). Prázdny dôvod → NULL (žiadny engine downgrade; agentloop pole
// vynecháva cez omitempty; doménovo rovnaké ako nulový Reason v ostatných
// E-06 zápisoch).
func hypothesisReason(reason string) pgtype.Text {
	if reason == "" {
		return store.NullText()
	}
	return store.Text(reason)
}

// hypothesisQuotedEvidence — S-7 (requirement): []string quoted_evidence
// → jsonb dokument E-06 (migrácia 000032, NOT NULL DEFAULT '[]'). Prázdny
// zoznam → nil a jsonbArrayParam ho normalizuje na '[]' (nikdy NULL); tvar
// poľa rešpektuje DEFAULT. Marshaling []string nemá chybovú cestu — vetva
// err != nil je obranná (store nikdy nedostane nevalidný JSON).
func hypothesisQuotedEvidence(quotes []string) []byte {
	if len(quotes) == 0 {
		return nil
	}
	b, err := json.Marshal(quotes)
	if err != nil {
		return nil
	}
	return b
}

// applyCitationGate — requirement citation gate: deterministická validácia claims[]
// citácií proti Evidence Store, EŠTE pred finálnym renderom/klasifikáciou
// (F-403). FAIL claim → ROOT CAUSE → HYPOTHESIS downgrade (ApplyDowngrade).
// Store nedostupný → gate nemohol bežať: report ostáva bez downgrade, dostane
// review finding (#228) fail-closed signál (UnverifiedClaims + "gate_unavailable
// citation_gate") + WARN, a passed=false (never-empty F-402/F-303 platí pre
// zápis reportu, NIE pre tichý PASS). Claim FAIL (vrátane #147
// non-UUID existence-FAIL) → downgrade + WARN `citation_gate_claim_failed`.
//
// S-F: legacy Save cesta (gate ešte nebežala v loop fáze). Logika je
// zdieľaná s ReportGate portom cez gateDraft — jedno pravidlo, žiadna divergencia.
func (a *reportSinkAdapter) applyCitationGate(ctx context.Context, investigationID string, report agentloop.FinalReport) agentloop.FinalReport {
	report, _ = a.gateDraft(ctx, investigationID, report)
	return report
}

// Gate — S-F (AK-3 fail-fast): reportSinkAdapter ako agentloop.ReportGate
// port. Citation gate nad DRAFT reportom v loop fáze PRED quorum verifierom;
// vráti gated report + passed (žiadny FAIL verdikt). passed=false → loop verifier
// preskočí (token saving), report sa uloží s FAIL verdiktmi (audit trail).
func (a *reportSinkAdapter) Gate(ctx context.Context, investigationID string, report agentloop.FinalReport) (agentloop.FinalReport, bool) {
	return a.gateDraft(ctx, investigationID, report)
}

// S-D (AK-1/AK-2): sink je zároveň ReportRepairGate — gate nad
// draftom + štruktúrované repair hinty pre near-miss claims (excerpt_mismatch
// s ratiom v [citation.RepairNearMissFloor, threshold)). Loop hinty konzumuje
// v JEDNOM repair turne lead agenta (agent rozhoduje, akcia je auditovaná —
// vylúčená alternatíva agentless auto-repair). Staré ReportGate wiringy sú
// ne-dotknuté (loop hinty žiada len cez GateWithRepair).
var _ agentloop.ReportRepairGate = (*reportSinkAdapter)(nil)

// review finding (S4): sink je zároveň ReportStatementRepairGate — repair
// hinty pre claimy AJ report-level statement hint pre D13 demotion (loop
// preferuje statement-aware port, ak ho port implementuje).
var _ agentloop.ReportStatementRepairGate = (*reportSinkAdapter)(nil)

// maxCitationHintCandidates — strop cross-wired kandidátov per claim (hint
// veľkosť; typický cross-wiring je 1-2 záznamy).
const maxCitationHintCandidates = 3

// GateWithRepair — S-D (AK-1): ReportRepairGate port — gate nad
// draftom + repair hinty pre eligible claims. Gate-PASS → bez hintov (verifier
// beží); gate-FAIL → hinty pre claims s excerpt_mismatch ratiom
// [0.8, threshold) a od review finding (#246) aj pre number_mismatch nad halucinačnou
// podlahou (halucinačné pásmo <0.3 a ostatné dôvody FAIL hinty NEdostanú —
// „cap na podozrenie"; anti-halucinačné piny L252/GS-112/GS-147 zostávajú
// nerepairovateľné). Hint sa stavba nad PÔVODNÝM draftom (claim indexy aj
// quoted_evidence z ne-downgradnutých claims).
//
// review finding S4: tento port statement hint NEvracia (spätná kompatibilita) —
// deleguje na GateWithStatementRepair a statement hint zahodí. Loop volá
// statement-aware port, ak ho gate implementuje.
func (a *reportSinkAdapter) GateWithRepair(ctx context.Context, investigationID string, report agentloop.FinalReport) (agentloop.FinalReport, bool, []agentloop.GateRepairHint) {
	gated, passed, hints, _ := a.GateWithStatementRepair(ctx, investigationID, report)
	return gated, passed, hints
}

// GateWithStatementRepair — review finding (S4): ReportStatementRepairGate
// port — GateWithRepair + report-level statement hint. Hint vzniká IBA keď
// D13 grounding reálne demoval PROVEN→UNRESOLVED (enforce cesta, grounding
// bežal — WARN mód aj review finding fail-closed store chyba hint nemajú, lebo nemajú
// čo repairnovať) a draft má aspoň jeden claim (zero-claims report je v gate
// ceste short-circuitnutý — statement repair tam no-opuje). Claim hinty
// ostávajú viazané na !passed; statement hint môže koexistovať s gate-PASS
// (demotion je report-level mutácia, nie claim FAIL). Cap 1/report drží loop
// (statementRepairUsed) — adaptér budget nepozná.
func (a *reportSinkAdapter) GateWithStatementRepair(ctx context.Context, investigationID string, report agentloop.FinalReport) (agentloop.FinalReport, bool, []agentloop.GateRepairHint, *agentloop.GateRepairStatementHint) {
	res := a.gateDraftResult(ctx, investigationID, report)
	var hints []agentloop.GateRepairHint
	if !res.passed {
		hints = a.citationRepairHints(ctx, investigationID, report, res.verdicts)
	}
	return res.report, res.passed, hints, statementRepairHint(report, res.grounding)
}

// statementRepairHint — review finding (S4): statement hint z D13 outcome.
// Tokens = Grounding.Ungrounded (bez prepočtu — rovnaký materiál ako demotion
// message) a Statement = text draftu (prepis sa porovnáva s ním).
func statementRepairHint(draft agentloop.FinalReport, g statementGroundingOutcome) *agentloop.GateRepairStatementHint {
	if !g.demoted || len(draft.Claims) == 0 {
		return nil
	}
	return &agentloop.GateRepairStatementHint{
		Statement: draft.RootCause.Statement,
		Tokens:    append([]string(nil), g.tokens...),
	}
}

// citationRepairHints — S-D + S-6/#195: jeden hint per eligible
// verdict. Eligibility rozhoduje cmd adaptér (D5: agentloop neimportuje
// citation) v repairHintForVerdict — excerpt near-miss (S-D), entity_mismatch
// absence podmienka (S-6a) a existence re-map reverse lookup (S-6b).
// Excerpt = entity-view citovaného dôkazu (ROVNAKÁ geometria, proti ktorej
// gate meria ratio — re-quote z excerptu štrukturálne passes re-gate;
// „gate báza ⊇ agent view" parita). Kandidáti = cross-wired evidence (quote
// byte-verbatim v INOM zázname — AK-2/S-6b).
func (a *reportSinkAdapter) citationRepairHints(ctx context.Context, investigationID string, draft agentloop.FinalReport, verdicts []citation.Verdict) []agentloop.GateRepairHint {
	var hints []agentloop.GateRepairHint
	for _, v := range verdicts {
		// P-3 rezíduum (note 7344): PASS verdikt NIKDY nedostane
		// repair hint — jeho povrchom je report-only flag LabelMismatchPass
		// (applyLabelMismatchPassFlags). Guard je tu štrukturálny (nielen v
		// label vetve), takže PASS claim neminie repair turn ani repair budget
		// bez ohľadu na to, aký reason by inak eligibility splnil.
		if v.Pass {
			continue
		}
		if v.ClaimIndex < 0 || v.ClaimIndex >= len(draft.Claims) {
			continue
		}
		if h, ok := a.repairHintForVerdict(ctx, investigationID, draft.Claims[v.ClaimIndex], v); ok {
			hints = append(hints, h)
		}
	}
	return hints
}

// repairHintForVerdict — S-D + S-6 (requirement) + C (review finding)
// rozhodnutie aj stavba hintu žijú v citation.RepairHintForVerdict (review finding
// #231); adaptér dodáva len závislosti (port nad Evidence Store, threshold,
// cmd seamy, ktoré potrebujú store riadky mimo portu). Poradie vetiev a
// excerpt utils sú tým pádom core-testované.
func (a *reportSinkAdapter) repairHintForVerdict(ctx context.Context, investigationID string, cl agentloop.Claim, v citation.Verdict) (agentloop.GateRepairHint, bool) {
	return citation.RepairHintForVerdict(ctx, investigationID, cl, v, citation.RepairHintEnv{
		Store:     evidenceStoreView{repo: a.evidence},
		Threshold: a.threshold,
		CrossWiredCandidates: func(ctx context.Context, investigationID, citedID string, quotes []string) []agentloop.GateRepairCandidate {
			return a.crossWiredCandidates(ctx, investigationID, citedID, quotes)
		},
		LabelMismatch: func(ctx context.Context, investigationID string, cl agentloop.Claim, v citation.Verdict) (agentloop.GateRepairHint, bool) {
			return a.labelMismatchHint(ctx, investigationID, cl, v)
		},
	})
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
