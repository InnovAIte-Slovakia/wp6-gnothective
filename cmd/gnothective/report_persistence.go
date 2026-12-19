// Report persistence signál (review finding, S-M2, AK-2) — kompozičný koreň.
//
// Incident buildu 92e1d556: reportSinkAdapter.Save padal na SQLSTATE 42703
// (DB schéma v31 vs migrácia 000032), ale jediný signál bol WARN log —
// /healthz hlásil ok a 2 behy (≈1,1M tokénov) sa stratili ticho. Tento súbor
// drží ten istý signál na troch miestach naraz:
//  1. counter gnothective_report_save_failures_total{reason} — reason je
//     BOUNDED (SQLSTATE kód alebo pevný token "unknown"),
//  2. stav healthz dep report_persistence (down = ≥1 zlyhanie za
//     reportPersistenceWindow), ktorý číta healthStatusAdapter,
//  3. audit_log záznam (E-14, append-only) — zapisuje reportSinkAdapter.Save
//     error path, kde je známy investigation kontext.
//
// Vrstvenie §4.5: agentloop deklaruje seam
// (agentloop.ReportSaveFailureRecorder), telemetry NESMIE importovať agentloop
// — most je TU (rovnaká kultúra ako verdictMetricsRecorder/tokenUsageMetric/
// soEnvelopeMetric). Nil Metrics = no-op meranie (nil-seam kultúra).
package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// reportPersistenceDepName — meno healthz dep riadku (label `dep`) v tele
	// healthz. Nie je to pingovaná závislosť (§2.10 matica sa nemení)
	// je to interný signál perzistencie reportov, preto nežije v deps.Registry.
	reportPersistenceDepName = "report_persistence"
	// reportPersistenceWindow — okno, počas ktorého posledné zlyhanie drží dep
	// v stave down. 15 min = konzistentné s periódou non-DB sond (§2.10, 60 s
	// tick) a s dĺžkou jedného behu investigácie — kratšie okno by tiché
	// zlyhanie schovalo medzi dvoma scrape-mi, dlhšie by držalo červený badge
	// po jednorazovom výpadku. Konštanta, nie env: mení ju zmena signálu, nie
	// konfigurácia (rovnaká kultúra ako bounded label vocabular).
	reportPersistenceWindow = 15 * time.Minute
	// reportSaveReasonUnknown — pevný token pre chyby bez SQLSTATE (lokálna
	// validácia, marshalling, wrapping bez pgconn.PgError). Bounded vocabulary
	// {SQLSTATE kód, "unknown"}: raw err.Error() sa NIKDY nesmie stať labelom
	// (§2.8 kardinalita — nesie SQL a hodnoty).
	reportSaveReasonUnknown = "unknown"
	// reportSaveFailureMutationPrefix — audit_log.mutation prefix (reason
	// carrier, append-only; rovnaký režim ako lifecycle_sweep.go).
	reportSaveFailureMutationPrefix = "report_save_failed:"
	// reportSaveAuditRole / reportSaveAuditEndpoint — identita zápisu: report
	// ukladá background worker, nie HTTP autentikátor (email = "").
	reportSaveAuditRole     = "system"
	reportSaveAuditEndpoint = "report-sink"
	// reportSaveAuditTimeout — strop audit zápisu odpojeného od zrušeného run
	// ctx (rovnaký vzor ako investigate/manager.go persistCtx).
	reportSaveAuditTimeout = 10 * time.Second
)

// reportSaveFailureReason — bounded reason label z chyby Save. SQLSTATE kód
// (5 znakov, napr. "42703" z incidentu) ak je extrahovateľný z error chainu,
// inak reportSaveReasonUnknown. Sanitizácia na [A-Z0-9]{5} drží kardinalitu
// labelu aj keby server poslal nestandardný kód (ErrorResponse pole 'C' je
// textové — bez sanitizácie by sa do labelu dostal voľný text).
func reportSaveFailureReason(err error) string {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr == nil {
		return reportSaveReasonUnknown
	}
	if !isSQLState(pgErr.Code) {
		return reportSaveReasonUnknown
	}
	return pgErr.Code
}

// isSQLState — SQLSTATE tvar: presne 5 znakov [A-Z0-9].
func isSQLState(code string) bool {
	if len(code) != 5 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// reportPersistenceSignal — agentloop.ReportSaveFailureRecorder adaptér
// (review finding, S-M2): zaznamená zlyhanie do metriky a drží čas
// posledného zlyhania pre healthz dep.
//
// Thread-safe: healthz handler číta stav konkurrentne s worker gorutínami,
// ktoré zlyhania zapisujú → mutex (nie atomic, čas + okno sa čítajú spolu).
// Nil receiver aj nil Metrics = no-op (nil-seam kultúra: minimal binárka /
// testovacie wiringy bez metrík ostávajú funkčné, len bez signálu).
type reportPersistenceSignal struct {
	mu     sync.Mutex
	last   time.Time
	m      *telemetry.Metrics
	now    func() time.Time // nil = time.Now; injektovateľné pre testy
	window time.Duration    // 0 = reportPersistenceWindow; testy ho skracujú
}

// newReportPersistenceSignal — konštruktor (Metrics môže byť nil → no-op).
func newReportPersistenceSignal(m *telemetry.Metrics) *reportPersistenceSignal {
	return &reportPersistenceSignal{m: m, now: time.Now, window: reportPersistenceWindow}
}

// OnReportSaveFailure — jeden záznam zlyhania: counter s bounded reason +
// čas posledného zlyhania. Volané z AgentLoop.saveReport error path POPRI
// WARN logu (WARN zostáva — forenzný detail patrí do logu, nie do metriky).
func (s *reportPersistenceSignal) OnReportSaveFailure(ctx context.Context, err error) {
	if s == nil {
		return
	}
	reason := reportSaveFailureReason(err)
	if s.m != nil {
		s.m.ReportSaveFailuresTotal.Add(ctx, 1,
			metric.WithAttributes(attribute.String("reason", reason)))
	}
	s.mu.Lock()
	s.last = s.nowOrNow()
	s.mu.Unlock()
}

// State — stav healthz dep: "down" ak posledné zlyhanie spadá do okna
// reportPersistenceWindow, inak "ok". Kanonická množina api.HealthDep.State
// je ok|degraded|down|unknown (health.go) — preto "ok", nie "up" (task prose
// "up" = zdravý stav; kanonická hodnota má prednosť). Zotavenie je časové
// (okno vyprší), nie reset flag — žiadny stav navyše na údržbu.
func (s *reportPersistenceSignal) State() string {
	if s == nil {
		return "ok"
	}
	s.mu.Lock()
	last := s.last
	s.mu.Unlock()
	if last.IsZero() {
		return "ok"
	}
	if s.nowOrNow().Sub(last) < s.windowOrWindow() {
		return "down"
	}
	return "ok"
}

// nowOrNow — zdroj času (nil-safe, testy injektujú hodiny).
func (s *reportPersistenceSignal) nowOrNow() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// windowOrWindow — okno (nil-safe, testy ho skracujú).
func (s *reportPersistenceSignal) windowOrWindow() time.Duration {
	if s.window > 0 {
		return s.window
	}
	return reportPersistenceWindow
}

// compile-time dôkaz: adaptér splňuje core seam (agentloop nesmie importovať
// telemetry — one-way seam, most je v cmd).
var _ agentloop.ReportSaveFailureRecorder = (*reportPersistenceSignal)(nil)

// auditReportSaveFailure — E-14 audit_log záznam o zlyhaní uloženia reportu
// (append-only, §2 E-14). Best-effort: report sa aj tak neuložil —
// zlyhanie auditu nesmie zmeniť výsledok behu, preto WARN (mirror
// mcpToolsRunner.auditGitLabCreateIssue / lifecycleSweep.once).
//
// Mapovanie polí (rovnaká konvencia ako lifecycle_sweep.go / auditGitLabCreateIssue):
//   - subject = investigation_id (kontext zlyhania), email = "" (žiadny
//     autentikátor — background worker),
//   - role = "system", endpoint = "report-sink",
//   - mutation = "report_save_failed:<reason>" (reason carrier; bounded
//     vocabulary rovnaká ako metrický label),
//   - payload_hash = "" (žiadne telo požiadavky — §4.4 hashuje request body).
//
// Zápis beží na ctx odpojenom od zrušenia behu (WithoutCancel + timeout):
// zlyhanie Save často prichádza počas shutdownu (ctx canceled), a práve vtedy
// musí audit vzniknúť — inak by signál zomrel spolu s behom.
func auditReportSaveFailure(ctx context.Context, audit store.AuditRepository,
	log investigate.Logger, investigationID string, saveErr error) {
	if audit == nil {
		return
	}
	entry := store.AuditLog{
		ID:          store.NewID(),
		Ts:          time.Now().UTC(),
		Subject:     strings.TrimSpace(investigationID),
		Email:       "",
		Role:        reportSaveAuditRole,
		Endpoint:    reportSaveAuditEndpoint,
		PayloadHash: "",
		Mutation:    reportSaveFailureMutationPrefix + reportSaveFailureReason(saveErr),
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reportSaveAuditTimeout)
	defer cancel()
	if err := audit.Create(actx, entry); err != nil && log != nil {
		log.Warn("report_save_failed: audit záznam zlyhal (report aj tak neuložený)", map[string]any{
			"investigation_id": investigationID,
			"reason":           reportSaveFailureReason(saveErr),
			"err":              err.Error(),
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
