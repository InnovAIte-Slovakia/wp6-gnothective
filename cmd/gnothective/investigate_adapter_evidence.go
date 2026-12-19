package main

// Evidence, memory and store-view adapters plus the per-run recorders: fallback
// collector, verdict/token/quote-support metrics and the dead-letter sink.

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
	"math"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// fallbackEvent — review finding (#218 nález 4/AK-4): jeden perzistovaný fallback
// záznam v investigation.fallback_used (tvar
// {agent_role,from,to,reason,ts}[]). ts = RFC3339Nano UTC (per-run čas
// prepnutia, nie čas zápisu).
type fallbackEvent struct {
	AgentRole string `json:"agent_role"`
	From      string `json:"from"`
	To        string `json:"to"`
	Reason    string `json:"reason"`
	TS        string `json:"ts"`
}

const (
	// fallbackUsedEmptyJSON — explicitný prázdny JSON ARRAY pre beh bez
	// fallbacku. Stĺpec je jsonb pole; `{}` (jsonbParam default pre prázdne
	// bajty) by bol nesprávny tvar a mazal by rozdiel "nemerané" vs "merané,
	// nula fallbackov" (AK-4).
	fallbackUsedEmptyJSON = "[]"
	// fallbackTimestampLayout — ts formát záznamu (UTC, nano pre poradie
	// viacerých prepnutí v tej istej sekunde).
	fallbackTimestampLayout = time.RFC3339Nano
)

// fallbackCollector — review finding (#218 nález 4/AK-4): per-run thread-safe
// akumulátor fallback eventov. Mutex je povinný: sub-agenti (search/analyze/
// verify) môžu prepínať model súbežne s leadom; záznamy sa nesmú stratiť ani
// rozbiť slice. Životnosť = jeden Executor.Run (executor je singleton, preto
// NIE je stav v štruktúre — rovnaká per-run disciplina ako mcpToolsRunner).
type fallbackCollector struct {
	mu     sync.Mutex
	events []fallbackEvent
	// now — testovací seam pre deterministický ts; nil → time.Now.
	now func() time.Time
}

// newFallbackCollector — collector s produkčným časom.
func newFallbackCollector() *fallbackCollector {
	return &fallbackCollector{now: time.Now}
}

// record — pripočíta jeden fallback event (nil collector = no-op). Čas sa
// číta PRED zamknutím (krátka kritická sekcia), formát UTC RFC3339Nano.
func (c *fallbackCollector) record(role, from, to, reason string) {
	if c == nil {
		return
	}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	ev := fallbackEvent{
		AgentRole: role,
		From:      from,
		To:        to,
		Reason:    reason,
		TS:        now().UTC().Format(fallbackTimestampLayout),
	}
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

// usedJSON — snapshot do jsonb parametra: `[]` keď beh nemal fallback (explicit
// prázdne pole, NIKDY `{}`), inak JSON array záznamov. Marshal chyba je pri
// slice reťazcov nemožná; defenzívne padá na `[]` (nikdy nezhodí beh).
func (c *fallbackCollector) usedJSON() []byte {
	if c == nil {
		return []byte(fallbackUsedEmptyJSON)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.events) == 0 {
		return []byte(fallbackUsedEmptyJSON)
	}
	raw, err := json.Marshal(c.events)
	if err != nil {
		return []byte(fallbackUsedEmptyJSON)
	}
	return raw
}

// fallbackEventRecorder — agentloop.FallbackRecorder adaptér (requirement S2b): každý
// fallback prepín loguje ako „fallback_used" event (from/to model + dôvod +
// investigation_id väzba) do investigate loggera. investigation_id je reachable
// z ExecutionInput (Run ho má) → recorder sa viaže per-run (rovnaký vzor ako
// EvidenceRecorder, loop.go:81), nie globálne. event-seq vyšetrovania vlastní
// Manager (requirement), preto logger-based record; rozhranie je injektované, aby
// neskoršia requirement integrácia mohla prepínače persistovať.
//
// review finding (#218 nález 4/AK-4): recorder zároveň plní per-run collector (role =
// agent_role); collector ide cez ExecutionOutcome do investigation.fallback_used
// (Manager → prechodový Update, precedens #154). Metrika aj WARN ostávajú
// nezmenené (counter gnothective_llm_fallback_total + fallback_used log).
type fallbackEventRecorder struct {
	log             investigate.Logger
	investigationID string
	// m — kontraktový counter gnothective_llm_fallback_total{from,to,reason}
	// (review finding, F4c): čitateľ pre "podiel behov s fallbackom" panel.
	// nil = metrika nie je zainštalovaná (log ostáva nezmenený).
	m *telemetry.Metrics
	// collector — per-run fallback_used akumulátor (AK-4). nil → záznam sa
	// nepersistuje (staré/testovacie wiringy bez kolektora; log aj metrika
	// ostávajú funkčné).
	collector *fallbackCollector
}

var _ agentloop.FallbackRecorder = fallbackEventRecorder{}

func (r fallbackEventRecorder) RecordFallback(ctx context.Context, role, from, to, reason string) {
	// review finding (F4c): metrika sa emituje PRED log-guardom — log môže
	// chýbať (nil logger), metrika nie; obe vetvy sú nil-safe a na sebe
	// nezávislé. Labely from/to/reason sú bounded (modelconfig reťazce,
	// fallbackReason slovník), investigation_id sa do labelov NEDÁVA (§2.8
	// kardinalita — ostáva len v logu).
	if r.m != nil {
		r.m.LLMFallbackTotal.Add(ctx, 1, metric.WithAttributes(
			attribute.String("from", from),
			attribute.String("to", to),
			attribute.String("reason", reason),
		))
	}
	// AK-4: záznam do per-run kolektora — PRED log-guardom (nil logger nesmie
	// stratiť perzistentnú stopu; rovnaká nezávislosť ako metrika).
	r.collector.record(role, from, to, reason)
	if r.log == nil {
		return
	}
	r.log.Warn("fallback_used", map[string]any{
		"from": from, "to": to, "reason": reason,
		"investigation_id": r.investigationID,
	})
}

// verdictMetricsRecorder — agentloop.VerifierVerdictRecorder adaptér (requirement #53
// D1): každý reálny kvórum verdikt {approved,rejected,degraded} pripočíta 1 do
// kontraktového counteru gnothective_verifier_verdicts_total{verdict}. Label verdict je
// bounded (reťazce zrkadlia kvórum konštanty quorum.go; telemetry nesmie
// importovať agentloop — one-way seam, vrstvenie §4.5, rovnaká kultúra ako
// fallbackEventRecorder). nil Metrics = no-op (nil-seam kultúra): kvórum
// rozhodovanie ostáva byte-identické.
type verdictMetricsRecorder struct{ m *telemetry.Metrics }

func newVerifierVerdictMetric(m *telemetry.Metrics) verdictMetricsRecorder {
	return verdictMetricsRecorder{m: m}
}

func (r verdictMetricsRecorder) RecordVerdict(ctx context.Context, verdict string) {
	if r.m == nil {
		return
	}
	r.m.VerifierVerdictsTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("verdict", verdict)))
}

var _ agentloop.VerifierVerdictRecorder = verdictMetricsRecorder{}

// verifierFeedTruncatedMetric — agentloop.VerifierFeedTruncatedRecorder adaptér
// (review finding, AK-4): orez verifier feedu excerpt budgetom pripočíta 1
// do kontraktového counteru gnothective_verifier_feed_truncated_total{reason}.
// Label reason je bounded (dnes len telemetry.VerifierFeedTruncReasonExcerpts;
// telemetry nesmie importovať agentloop — one-way seam, rovnaká kultúra ako
// verdictMetricsRecorder). nil Metrics = no-op (nil-seam kultúra).
type verifierFeedTruncatedMetric struct{ m *telemetry.Metrics }

func newVerifierFeedTruncatedMetric(m *telemetry.Metrics) verifierFeedTruncatedMetric {
	return verifierFeedTruncatedMetric{m: m}
}

func (r verifierFeedTruncatedMetric) RecordFeedTruncated(ctx context.Context, reason string) {
	if r.m == nil {
		return
	}
	r.m.VerifierFeedTruncatedTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("reason", reason)))
}

var _ agentloop.VerifierFeedTruncatedRecorder = verifierFeedTruncatedMetric{}

// quoteSupportMetricsRecorder — review finding (requirement I3): adaptér
// report-only quote-support flagu na kontraktový counter
// gnothective_citation_quote_support_flags_total{kind}. Zrkadlí
// verdictMetricsRecorder (rovnaký tvar, nil-seam, žiadne voľné labely):
// kind je BOUNDED na kind slovník LLM verifiera (dnes jediná hodnota
// quote_does_not_support, reťazcové zrkadlo citation.QuoteSupportKind
// DoesNotSupport — telemetry nesmie importovať citation, vrstvenie §4.5).
// Flag NEMENÍ verdikt ani status reportu, preto counter meria výskyt
// podozrenia, nie zlyhanie gate-u. nil Metrics = no-op (nil-seam kultúra):
// staré/testovacie wiringy emitujú ticho a správanie reportu ostáva
// byte-identické.
type quoteSupportMetricsRecorder struct{ m *telemetry.Metrics }

func newQuoteSupportMetric(m *telemetry.Metrics) quoteSupportMetricsRecorder {
	return quoteSupportMetricsRecorder{m: m}
}

// RecordQuoteSupportFlag — jeden Inc pre jeden flag (kind = jeho menovka).
func (r quoteSupportMetricsRecorder) RecordQuoteSupportFlag(ctx context.Context, kind string) {
	if r.m == nil {
		return
	}
	r.m.CitationQuoteSupportFlagsTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("kind", kind)))
}

// tokenUsageMetric — agentloop.TokenUsageRecorder adaptér (requirement #53, D4)
// každý úspešný LLM call → DVE inkrementy do framework counteru
// gen_ai_client_token_usage_total — token_type=input (spotreba promptu) a
// token_type=output (completion + reasoning). Label model je identita modelu
// reportovaná LLM klientom (bounded modelconfig reťazcami, §2.8 kardinalita;
// one-way seam, telemetry neimportuje agentloop/modelconfig — rovnaká kultúra
// ako verdictMetricsRecorder). nil Metrics = no-op (nil-seam kultúra): LLM
// volania aj budget accounting ostávajú byte-identické.
type tokenUsageMetric struct{ m *telemetry.Metrics }

func newTokenUsageMetric(m *telemetry.Metrics) tokenUsageMetric {
	return tokenUsageMetric{m: m}
}

func (m tokenUsageMetric) RecordTokens(ctx context.Context, model string, input, output int64) {
	if m.m == nil {
		return
	}
	m.m.GenAITokenUsageTotal.Add(ctx, input,
		metric.WithAttributes(attribute.String("model", model), attribute.String("token_type", "input")))
	m.m.GenAITokenUsageTotal.Add(ctx, output,
		metric.WithAttributes(attribute.String("model", model), attribute.String("token_type", "output")))
}

var _ agentloop.TokenUsageRecorder = tokenUsageMetric{}

// --- dlqSinkAdapter: investigate.DeadLetterSink ----------------------------

// dlqSinkAdapter — E-17 dead_letter zápis po exhauste (requirement, D1 paralelná
// kópia). Chyba sa propaguje Návratovou hodnotou (manager ju zaloguje a
// NEpropaguje ďalej — best-effort, §2.10 bod 8); adaptér ju nesmie
// prehltnúť, inak by Manager stratil dôkaz o zlyhaní zápisu.
type dlqSinkAdapter struct {
	repo store.DeadLetterRepository
}

var _ investigate.DeadLetterSink = (*dlqSinkAdapter)(nil)

// WriteDLQ — DeadLetterEntry → store.DeadLetter riadok. entity_type prichádza
// z Managera ako "investigation" (E-17); id = UUIDv7 (§5).
func (a *dlqSinkAdapter) WriteDLQ(ctx context.Context, e investigate.DeadLetterEntry) error {
	if a == nil || a.repo == nil {
		return errors.New("investigate: dlq sink bez repository")
	}
	return a.repo.Create(ctx, store.DeadLetter{
		ID:         store.NewID(),
		EntityType: e.EntityType,
		EntityID:   e.EntityID,
		Reason:     string(e.Reason),
		Payload:    e.Payload,
		FailedAt:   e.FailedAt,
		Attempts:   clampInt32(e.Attempts),
	})
}

// clampInt32 — int → int32 bez pretečenia (attempts je radovo 1..3; clamp je
// obrana proti programovej anomalii, gosec G115).
func clampInt32(n int) int32 {
	if n < 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// --- evidenceRecorderAdapter: agentloop.EvidenceRecorder -------------------

// evidenceRecorderAdapter — E-05 evidence riadok (requirement). DS-08 app-level
// enforcement je PRÁVE tu ( dispatch F): hash cez agentloop.HashEvidence
// (verbatim = pôvodný pre-truncation obsah), 16 MiB guardrail cez
// agentloop.TruncateEvidence PRED Create (plný payload sa ukladá; obálka je
// len anomália > strop, review finding D1). DB CHECK (000043) je poisťovňa.
type evidenceRecorderAdapter struct {
	repo store.EvidenceRepository
	// status — review finding S4 (P3): zápis complete=false, keď uložená forma
	// nesie part-A príznak orezania (truncated=true). nil (staré/testovacie
	// wiringy) → detekcia sa preskočí (feature off, pôvodné správanie).
	status store.EvidenceStatusRepository
	// investigationID — väzba z ExecutionInput; recorder je per-run closure
	// (port EvidenceRecorder je inak bezinvestigačný — viz hlavička súboru).
	investigationID string
	log             investigate.Logger
	// metrics — review finding S6: gnothective_evidence_bytes_total
	// (kumulatívne bajty uloženej formy pri record). Nastavuje sa po konštrukcii
	// (vzor sink.metrics); nil (testovacie wiringy) → meranie vypnuté.
	metrics *telemetry.Metrics
}

var _ agentloop.EvidenceRecorder = (*evidenceRecorderAdapter)(nil)

func newEvidenceRecorder(repo store.EvidenceRepository, status store.EvidenceStatusRepository,
	investigationID string, log investigate.Logger,
) *evidenceRecorderAdapter {
	return &evidenceRecorderAdapter{repo: repo, status: status, investigationID: investigationID, log: log}
}

// Record — ulož dôkaz, vráť evidence_id (kanonický UUID reťazec, rovnaký tvar
// aký parsuje evidenceFetcherAdapter). raw_result MUSÍ byť platné JSON
// (jsonb stĺpec): tool output, ktorý JSON nie je (alebo nie je UTF-8), sa
// obalí do {"text":...} — hash ostáva odtlačkom PÔVODNých bajtov.
func (a *evidenceRecorderAdapter) Record(ctx context.Context, tool, query string, ts time.Time, rawResult []byte) (string, error) {
	if a == nil || a.repo == nil {
		return "", errors.New("investigate: evidence recorder bez repository")
	}
	invID, err := store.ParseUUID(a.investigationID)
	if err != nil {
		return "", fmt.Errorf("investigate: evidence investigation id: %w", err)
	}
	// D4: hash = odtlačok payloadu BEZ hint bloku (hint nie je
	// dôkaz; s hintom aj bez neho musí byť result_hash identický).
	hash := agentloop.HashEvidence(stripHintPayload(rawResult)) // verbatim odtlačok celku (F-401) mínus hint metadata
	stored, _, _ := agentloop.TruncateEvidence(rawResult, agentloop.MaxEvidenceRawBytes)
	stored, err = jsonbSafeEvidence(stored)
	if err != nil {
		return "", err
	}
	id := store.NewID()
	if err := a.repo.Create(ctx, store.Evidence{
		ID:              id,
		InvestigationID: invID,
		Tool:            tool,
		Query:           query,
		Ts:              ts,
		RawResult:       stored,
		ResultHash:      hash,
	}); err != nil {
		return "", err
	}
	// review finding S6 (owner addendum): kumulatívne bajty ULOŽENEJ formy
	// (po DS-08 stropovej obálke aj jsonb normalizácii) — menovateľ retained-
	// ratio výrazu. Až po úspešnom Create; nil metrics = no-op.
	if a.metrics != nil {
		a.metrics.EvidenceBytesTotal.Add(ctx, int64(len(stored)))
	}
	// review finding S4 (P3): uložená forma nesie part-A príznak orezania
	// (truncated=true) → complete=false. Detekcia je READ-ONLY prefix check
	// (textutil.HasTruncationFlag) — ingest/render sa nemení; plný payload
	// ostáva v raw_result. Chyba značky beh neprerušuje (audit je sekundárny).
	if a.status != nil && textutil.HasTruncationFlag(stored) {
		if merr := a.status.MarkIncomplete(ctx, id); merr != nil && a.log != nil {
			a.log.Warn("evidence_mark_incomplete_failed", map[string]any{
				"evidence_id": id.String(), "err": merr.Error(),
			})
		}
	}
	return id.String(), nil
}

// jsonbSafeEvidence — stropová istota pre jsonb stĺpec raw_result: prázdny
// payload sa normalizuje na kanonický stamp s empty=true (requirement
// F-403 N-3; gate ho klasifikátorom vylúči z porovnávacích krokov)
// VÝNIMKA: citovateľná prázdna obálka s obsahom (IsCitableEmpty — requirement
// absence report) ostáva verbatim — kanonický stamp by zahodil
// porovnávaciu bázu gate; platné UTF-8 JSON ostáva verbatim (excerpt v reporte
// je čitateľný štruktúrovaný dokument), inak textová obálka {"text":...}.
// TruncateEvidence už garantuje JSON pre truncnutej obálke; toto pokrýva bežný
// neptruncnutý tool output. Hash pôvodných bajtov sa počíta PRED touto
// normalizáciou (F-401 verbatim nedotknutý).
func jsonbSafeEvidence(b []byte) ([]byte, error) {
	if citation.IsCitableEmpty(b) {
		// Absence report: prázdna obálka s citovateľným textom sa NEprepisuje
		// kanonickým stampom — gate musí vidieť text (requirement).
		return b, nil
	}
	if citation.IsEmptyEvidence(b) {
		// Kanonický tvar (stable, rovnaký pre všetky prázdne vstupy).
		return []byte(citation.EmptyEvidenceStamp), nil
	}
	if utf8.Valid(b) && json.Valid(b) {
		return b, nil
	}
	wrapped, err := json.Marshal(map[string]string{"text": string(b)})
	if err != nil {
		// Marshal stringu zlyhá len na neplatnom UTF-8 → strata znakov cez
		// replacement, nie chyba: hash pôvodných bajtov ostáva veritatívny.
		return nil, fmt.Errorf("investigate: evidence jsonb obálka: %w", err)
	}
	return wrapped, nil
}

// --- evidenceFetcherAdapter: agentloop.EvidenceFetcher ---------------------

// evidenceFetcherAdapter — refetch_evidence pseudo-nástroj (loop.go doRefetch):
// vráti uložený raw_result (už jsonb-safe, prípadne DS-08 obálka).
type evidenceFetcherAdapter struct {
	repo store.EvidenceRepository
}

var _ agentloop.EvidenceFetcher = (*evidenceFetcherAdapter)(nil)

func newEvidenceFetcher(repo store.EvidenceRepository) *evidenceFetcherAdapter {
	return &evidenceFetcherAdapter{repo: repo}
}

// Fetch — Get podľa evidence_id; vracia (raw_result, query, nil). Chyba
// (vrátane ErrNotFound) propaguje — loop ju modelu vráti ako refetch_error
// hlášku (rozhodne model, nie store).
//
// requirement S2: druhý návrat = zdrojová identita dôkazu (F-311
// ev.Query) — agentloop z nej počíta key-line entity-view (anchors =
// anchorextract.Values(query)), takže agent dostane riadky okolo entít,
// na ktoré sa pýtal (aj za head-50 hranicou).
//
// requirement S-A: návrat je KOMPOZÍCIA citation.SourceIdentity(ev.Tool
// ev.Query) — normalizovaná tool identita (alias loki_query→loki, …) + query.
// Agent view tak kotví na TEJ ISTEJ množine anchorov ako gate báza
// (evidenceStoreView.Get počíta key-line anchory z tej istej kompozície) —
// parita gate⊇agent drží konštrukciou, doRefetch (loop.go) ostáva bez zmeny.
//
// requirement S-1 (defekt H1): agent dostáva DEKÓDOVANÝ text single-key
// {"text":...} obálky cez textutil.EnvelopeText — ROVNAKÝ helper ako gate báza
// (evidenceStoreView.material). Bez toho agent vidí escapovaný JSON a jeho
// key-line anchory sa nad zlepeným `nLiteLLM` neotvoria (rovnaký H1 defekt na
// oboch stranách); nerozbaľované tvary (vrátane {"lines":[...]} a empty stampov)
// prechádzajú byte-identicky (#153/#190 piny nezmenené).
func (a *evidenceFetcherAdapter) Fetch(ctx context.Context, evidenceID string) ([]byte, string, error) {
	if a == nil || a.repo == nil {
		return nil, "", errors.New("investigate: evidence fetcher bez repository")
	}
	id, err := store.ParseUUID(evidenceID)
	if err != nil {
		return nil, "", fmt.Errorf("investigate: evidence fetch id: %w", err)
	}
	ev, err := a.repo.Get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	return []byte(textutil.EnvelopeText(string(ev.RawResult))), citation.SourceIdentity(ev.Tool, ev.Query), nil
}

// --- investigationMemoryAdapter: agentloop.InvestigationMemoryWriter --------

// investigationMemoryAdapter — memory_write core nástroj (review finding
// P2/P3): append-only zápis faktu do investigation_memory + per-id P3 stav
// (complete || full_loaded_at) + full_loaded_at audit. D5: agentloop definuje
// port, tento adaptér je jediné miesto, kde sa pamäť stretáva so store.
//
// investigation_id sa overuje PER-ID cez Evidence.Get (riadený dôkaz musí
// patriť TEJTO investigácii) — id z inej investigácie sa správa ako neexistujúce
// (Exists=false), riadok sa neuloží a model dostane chybu na retry s platnými
// id. CreatedAt sa nastavuje explicitne (S1 handoff: INSERT posiela $6, DB
// default sa neuplatní).
type investigationMemoryAdapter struct {
	mem    store.InvestigationMemoryRepository
	status store.EvidenceStatusRepository
	evid   store.EvidenceRepository
	// metrics — review finding S6: gnothective_memory_facts_total +
	// gnothective_memory_facts_with_full_evidence_total (P3 podiel AK-3).
	// Nastavuje sa po konštrukcii (vzor sink.metrics); nil = meranie vypnuté.
	metrics *telemetry.Metrics
}

var _ agentloop.InvestigationMemoryWriter = (*investigationMemoryAdapter)(nil)

func newInvestigationMemoryAdapter(repos store.Repos) *investigationMemoryAdapter {
	return &investigationMemoryAdapter{
		mem:    repos.InvestigationMemory,
		status: repos.EvidenceStatus,
		evid:   repos.Evidence,
	}
}

// SaveFact — validácia existencie/scoping → zápis. Ak ktorýkoľvek id nie je
// dôkazom tejto investigácie, vráti Backing s Exists=false a riadok NEULOŽÍ
// (bez erroru — volajúci renderuje chybu s menami id, model môže retry).
func (a *investigationMemoryAdapter) SaveFact(ctx context.Context, investigationID string,
	turn int, fact string, evidenceIDs []string,
) (agentloop.MemoryFactSaveResult, error) {
	if a.mem == nil || a.evid == nil {
		return agentloop.MemoryFactSaveResult{}, errors.New("investigate: investigation memory bez repository")
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return agentloop.MemoryFactSaveResult{}, fmt.Errorf("investigate: memory save — investigation id: %w", err)
	}
	backing, ids, allExist, err := a.evidenceBackingFor(ctx, invID, evidenceIDs)
	if err != nil {
		return agentloop.MemoryFactSaveResult{}, err
	}
	res := agentloop.MemoryFactSaveResult{Backing: backing}
	if !allExist {
		return res, nil
	}
	row := store.InvestigationMemory{
		ID:              store.NewID(),
		InvestigationID: invID,
		Turn:            clampInt32(turn), // gosec G115: clamp namiesto konverzie (precedens arbitrate_db.go:150)
		Fact:            fact,
		EvidenceIDs:     ids,
		CreatedAt:       time.Now(),
	}
	if cerr := a.mem.Create(ctx, row); cerr != nil {
		return agentloop.MemoryFactSaveResult{}, fmt.Errorf("investigate: memory save: %w", cerr)
	}
	res.FactID = row.ID.String()
	// review finding S6 (owner addendum): fakt sa uložil → facts_total; ak
	// VŠETKY jeho evidence_ids boli plne podložené (P3 complete || full_loaded_at),
	// aj facts_with_full_evidence_total (čitateľ AK-3 podielu). Až po úspešnom
	// Create; nil metrics = no-op.
	a.recordFactSaved(ctx, backing)
	return res, nil
}

// evidenceBackingFor — P3 backing a scoped UUID zoznam pre evidence_ids faktu
// (vydelené zo SaveFact kvôli funlen advisory limitu, S8). Chýbajúci
// alebo cudzí dôkaz = Exists=false (riadok sa neuloží, volajúci renderuje chybu
// s menami id, model môže retry).
func (a *investigationMemoryAdapter) evidenceBackingFor(ctx context.Context, invID pgtype.UUID,
	evidenceIDs []string,
) ([]agentloop.EvidenceBacking, []pgtype.UUID, bool, error) {
	backing := make([]agentloop.EvidenceBacking, 0, len(evidenceIDs))
	ids := make([]pgtype.UUID, 0, len(evidenceIDs))
	allExist := true
	for _, raw := range evidenceIDs {
		id, perr := store.ParseUUID(raw)
		if perr != nil {
			backing = append(backing, agentloop.EvidenceBacking{ID: raw})
			allExist = false
			continue
		}
		ev, gerr := a.evid.Get(ctx, id)
		if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
			return nil, nil, false, fmt.Errorf("investigate: memory save — evidence %q: %w", raw, gerr)
		}
		exists := gerr == nil && ev.InvestigationID == invID
		backing = append(backing, agentloop.EvidenceBacking{
			ID: raw, Exists: exists, Complete: ev.Complete, FullLoaded: ev.FullLoadedAt.Valid,
		})
		if !exists {
			allExist = false
			continue
		}
		ids = append(ids, id)
	}
	return backing, ids, allExist, nil
}

// recordFactSaved — metrický záznam úspešného zápisu pamäte (review finding
// S6). full-evidence vetva používa PRESNE P3 predikát zo špecifikácie
// (Exists && (Complete || FullLoadedAt)) — backing je už scoped na túto
// investigáciu (SaveFact validácia vyššie). Bez labelov (§2.8).
func (a *investigationMemoryAdapter) recordFactSaved(ctx context.Context, backing []agentloop.EvidenceBacking) {
	if a.metrics == nil {
		return
	}
	a.metrics.MemoryFactsTotal.Add(ctx, 1)
	allFull := len(backing) > 0
	for i := range backing {
		if !backing[i].Exists || (!backing[i].Complete && !backing[i].FullLoaded) {
			allFull = false
			break
		}
	}
	if allFull {
		a.metrics.MemoryFactsWithFullEvidenceTotal.Add(ctx, 1)
	}
}

// MarkEvidenceFullLoaded — P3 audit: model dostal plnú uloženú formu dôkazu
// (supplementation render v memory_write). Chyba sa loguje volajúcim; fakt
// ostáva uložený (audit je sekundárny voči doručenému renderu).
func (a *investigationMemoryAdapter) MarkEvidenceFullLoaded(ctx context.Context, evidenceID string) error {
	if a.status == nil {
		return errors.New("investigate: evidence status bez repository")
	}
	id, err := store.ParseUUID(evidenceID)
	if err != nil {
		return fmt.Errorf("investigate: mark full loaded — evidence id: %w", err)
	}
	return a.status.MarkFullLoaded(ctx, id)
}

// ListFacts — read cesta pre per-turn injekciu (review finding S3, P2)
// chronologické poradie behu zo store (ORDER BY turn, created_at, id) sa
// mapuje na agentloop.MemoryFact (turn/fact/evidence ids ako kanonické UUID
// reťazce — tvar, ktorý model vidí v tool výsledkoch). Read error vracia
// volajúcemu; agentloop ho loguje a turn pokračuje bez bloku.
func (a *investigationMemoryAdapter) ListFacts(ctx context.Context, investigationID string) ([]agentloop.MemoryFact, error) {
	if a.mem == nil {
		return nil, errors.New("investigate: investigation memory bez repository")
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, fmt.Errorf("investigate: memory list — investigation id: %w", err)
	}
	rows, err := a.mem.ListByInvestigation(ctx, invID)
	if err != nil {
		return nil, fmt.Errorf("investigate: memory list: %w", err)
	}
	facts := make([]agentloop.MemoryFact, 0, len(rows))
	for _, row := range rows {
		ids := make([]string, 0, len(row.EvidenceIDs))
		for _, id := range row.EvidenceIDs {
			ids = append(ids, uuidString(id))
		}
		facts = append(facts, agentloop.MemoryFact{Turn: int(row.Turn), Fact: row.Fact, EvidenceIDs: ids})
	}
	return facts, nil
}

// EvidenceFullBacked — P3 dotaz pri final_report (review finding S4): pre
// každé evidence id vráti, či je plne podložené (Complete || FullLoadedAt) A
// patrí TEJTO investigácii. Neznáme id, ne-UUID a dôkaz inej investigácie =
// false (nikdy ticho "backed"). Chyba čítania (iná než ErrNotFound) sa
// propaguje — volajúci (agentloop) doplnenie preskočí, report pokračuje.
// Rovnaká per-id scoping geometria ako SaveFact (jedna definícia hranice).
func (a *investigationMemoryAdapter) EvidenceFullBacked(ctx context.Context, investigationID string,
	evidenceIDs []string,
) (map[string]bool, error) {
	if a.evid == nil {
		return nil, errors.New("investigate: investigation memory bez evidence repository")
	}
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, fmt.Errorf("investigate: evidence full-backed — investigation id: %w", err)
	}
	out := make(map[string]bool, len(evidenceIDs))
	for _, raw := range evidenceIDs {
		out[raw] = false
		id, perr := store.ParseUUID(raw)
		if perr != nil {
			continue
		}
		ev, gerr := a.evid.Get(ctx, id)
		if gerr != nil && !errors.Is(gerr, store.ErrNotFound) {
			return nil, fmt.Errorf("investigate: evidence full-backed %q: %w", raw, gerr)
		}
		if gerr == nil && ev.InvestigationID == invID {
			out[raw] = ev.Complete || ev.FullLoadedAt.Valid
		}
	}
	return out, nil
}

// --- evidenceStoreView: citation.EvidenceStore -----------------------------

// evidenceStoreView — citation.EvidenceStore nad store.EvidenceRepository
// (requirement): gate potrebuje existenciu + porovnávaciu bázu; core citation nepozná
// store (D5 layering), preto tenký adaptér v cmd. store.ErrNotFound → found=false
// (deterministická existencia), iná chyba → gate nemôže validovať (vráti chybu).
// ne-UUID formát evidence_id tiež → found=false (neexistencia)
// NIE store chyba (ne-UUID nemôže byť kľúč v store → deterministický FAIL).
//
// (RC-C / CR-10(c)): Get NEvracia plný raw_result, ale AGENT VIEW
// = prvých lineTrunc riadkov raw_resultu bez truncation markeru
// (textutil.HeadLines). Dôvod: agent v transcripts videl tool result orezaný
// agentloop truncateLines na LineTruncate riadkov (loop.go), zatiaľ čo gate
// porovnával claim s celým raw (~5K tokenov, ~220 riadkov) → ratio bolo
// matematicky ≤0.02 aj pre verbatim citát → systematické falošné
// excerpt_mismatch FAILy (run d60bff9f: 5× 0.007–0.018 pri prahu 0.85).
// Existencia sa aj naďalej overuje proti PLNÉMU záznamu (repo.Get), orezáva sa až
// porovnávacia báza — a uložený raw_result ostáva nezmenený (E-07 verbatim,
// F-401; refetch_evidence vedome vracia plný raw, nie head view).
//
// requirement (review finding): view je od tejto zmeny KEY-LINE ENTITY-VIEW —
// head ∪ ±DefaultKeyLineWindow okolo anchor matchov zdrojovej query (viac
// v komentári Get nižšie). Bez anchorov byte-parita #153 zachovaná.
//
// requirement: Get nesie aj ZDROJOVÚ IDENTITU dôkazu (F-311) — Material.
// SourceQuery = ev.Query (agentom autorovaná query, napr. LogQL selektor
// {service_name="..."}). Entitná báza gate kroku 3 je potom excerpt ∪ zdroj;
// bez nej service-implicitné claimy (služba len v selektore, v logu nie)
// padali na entity_mismatch (run 25621af0). Query sa NEorezáva — je krátka a
// je to identita dôkazu, nie obsah.
//
// lineTrunc = head-N strop. Nula → agentloop.DefaultLineTruncate (ten istý
// efektívny strop, aký používa loop pri nenastavenom Config.LineTruncate —
// jediný zdroj pravdy, žiadny druhý literál 50). Testovací seam (rovnaký
// princíp ako reportSinkAdapter.threshold).
type evidenceStoreView struct {
	repo      store.EvidenceRepository
	lineTrunc int
}

var _ citation.EvidenceStore = evidenceStoreView{}

// effectiveLineTrunc — efektívny head-N strop porovnávacej bázy (0 → zdieľaný
// agentloop default, nikdy hlava o 0 riadkoch).
func (v evidenceStoreView) effectiveLineTrunc() int {
	if v.lineTrunc > 0 {
		return v.lineTrunc
	}
	return agentloop.DefaultLineTruncate
}

func (v evidenceStoreView) Get(ctx context.Context, evidenceID string) (citation.Material, bool, error) {
	if v.repo == nil {
		return citation.Material{}, false, errors.New("citation: evidence store bez repository")
	}
	id, err := store.ParseUUID(evidenceID)
	if err != nil {
		// ne-UUID formát ID = neexistujúce ID (deterministický
		// existence-FAIL), NIE store chyba — per citation.EvidenceStore zmluva
		// (nl. ne-UUID nemôže byť kľúč v Evidence Store). Návrat (Material{},
		// false, nil) → Gate vyhodí ReasonEvidenceNotFound → ApplyDowngrade
		// (predtým tu bol error → gate vnímal store ako nedostupný → phantom
		// claim passthrough).
		return citation.Material{}, false, nil
	}
	ev, err := v.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return citation.Material{}, false, nil // neexistuje → existence FAIL (nie store chyba)
		}
		return citation.Material{}, false, err // store nedostupný
	}
	// Agent ENTITY-VIEW (requirement S3; predtým head view #153)
	// head riadkov (lineTrunc) ∪ ±DefaultKeyLineWindow okolo riadkov
	// obsahujúcich anchory zdrojovej query dôkazu (F-311, ev.Query) —
	// ROVNAKÁ textutil geometria ako agentloop doRefetch (parita "gate báza ⊇
	// agent view", dizajn (3): obe strany volajú textutil.KeyLine*).
	// Porovnávacia báza je MARKERLESS (KeyLineView; doktrína #153 — marker by
	// bol token navyše meniaci ratio). Bez anchorov (prázdna query) = presná
	// byte-parita HeadLines(raw, lineTrunc) (#153 pin nezmenený).
	// Prázdny/nil raw_result → prázdna báza → normalizeTokens nil → ratio 0 →
	// deterministický excerpt_mismatch FAIL (žiadny špeciálny case, žiadny
	// phantom PASS).
	// SourceQuery (requirement): zdrojová identita dôkazu z F-311 —
	// ev.Query ide do entitnej bázy kroku 3 (excerpt ∪ zdroj) AJ do anchov
	// key-line view.
	// requirement S-A: anchory key-line view sa počítajú z KOMPOZÍCIE
	// citation.SourceIdentity(ev.Tool, ev.Query) (tool systém ∪ query) —
	// ROVNAKÁ kompozícia, akú vracia evidenceFetcherAdapter.Fetch agentovi
	// (parita gate⊇agent konštrukciou). Material.SourceTool nesie kanonické
	// meno toolu; kompozíciu skladá gate (sourceIdentity v core). SourceQuery
	// ostáva čistá ev.Query (F-311; komentár vyššie).
	// Truncated (requirement): teraz = !covered — view NEPOKRÝVA celý
	// raw (existuje vynechaný riadok). S key-line oknami je to striktne presný
	// význam "pohľad nie je kompletný" (absence override vyžaduje kompletný
	// pohľad); bez anchorov identické s pôvodným počtom riadkov > head strop.
	mat := v.material(ev)
	return mat, true, nil
}

// GetGroundingRaw — review finding: PLNÉ uložené raw_result pre D13
// statement grounding. Get vracia orezaný key-line view (porovnávacia báza
// claimu, #153/#190); grounding na orezanej báze nesmie tvrdiť
// "nepodložené" (fail-open defekt #216), takže si vyžiada plné raw — presne
// to, z čoho Get view postavil. Hrany zrkadlia Get (deterministická
// existencia): ne-UUID id aj store.ErrNotFound → found=false, iná chyba →
// err (grounding sa nesmie aplikovať naslepo).
//
// storageTruncated: uložené raw_result je DS-08 head-obálka
// (citation.StoredRawTruncated) → pôvodný obsah je nezvratne preč; core
// vtedy chýbajúce tokeny klasifikuje ako unverified (nie nepodložené).
// Hranica zmluvy: flag = DS-08 obálka. Tail-keep hlavička
// (textutil.TailKeepTruncated) je už súčasťou uloženého raw a nesie ju
// Material.Truncated — vyhodnotenie jej vplyvu je meranie S3, nie tento krok.
func (v evidenceStoreView) GetGroundingRaw(ctx context.Context, evidenceID string) (raw []byte, storageTruncated, found bool, err error) {
	if v.repo == nil {
		return nil, false, false, errors.New("citation: evidence store bez repository")
	}
	id, err := store.ParseUUID(evidenceID)
	if err != nil {
		return nil, false, false, nil // ne-UUID = neexistencia (mirror Get, #147)
	}
	ev, err := v.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	return ev.RawResult, citation.StoredRawTruncated(ev.RawResult), true, nil
}

// material — entity-view (S-D extrakcia, behavior-preserving): key-
// line view nad raw dôkazu s anchorami zdrojovej identity — ROVNAKÁ geometria
// pre gate bázu (Get) aj repair hinty (crossWiredCandidates): excerpt v hintu
// je presne to, proti čomu gate meria ratio (re-quote z neho štrukturálne
// passes; „gate báza ⊇ agent view" parita konštrukciou).
//
// S-1 (requirement, defekt H1): raw sa NAJPRV dekóduje cez zdieľaný
// textutil.EnvelopeText (single-key {"text":...} obálka → payload) — ROVNAKÝ
// helper ako agent view (evidenceFetcherAdapter.Fetch). Materiálová báza tak
// nikdy neobsahuje escapovaný JSON; Anchors(entity basis) aj excerpt ratio
// bežia nad reálnym textom dôkazu. Nerozbaľované tvary byte-identicky.
//
// S-M1: transformácia je presunutá do citation.BuildMaterial
// (internal/core/citation/material.go) — replay harness ju volá bez importu
// cmd balíka. Telo je čistý presun, chovanie bajtovo identické.
func (v evidenceStoreView) material(ev store.Evidence) citation.Material {
	return citation.BuildMaterial(string(ev.RawResult), ev.Tool, ev.Query, v.effectiveLineTrunc())
}

// --- reportSinkAdapter: agentloop.ReportSink -------------------------------

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
