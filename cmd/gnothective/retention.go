package main

// retention-run — CronJob gnot-retention entrypoint (requirement
// §DS-02). Jednorazový beh: zoznam uzavretých investigácií so starou evidenciou
// → per investigáciu MaterializeExcerpts → batch delete evidence (90 d) →
// batch delete orbit_event (30 d). DS-02 ordering (report closed + excerpt
// materializovaný pred mazaním) garantuje tento job, nie store (AK-2 guard:
// state='closed' filter).
//
// Montáž (vzor main.run): env → store pool → telemetry.Init BEZ metric readera
// (one-shot, žiadny /metrics endpoint; business inštrumenty pre kontrakt paritu
// §2.8, pozorovateľné hodnoty v JSON slogu; odkaz requirement +) → run loop
// → flush telemetrie na KAŽDEJ exit pointe (defer, vzor run).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// Premenné prostredia retention behu (mená, nikdy hodnoty — §4.4 secret).
// Kultúra: mená ako konštanty (sonar S1192), defaulty ako konštanty.
const (
	retEnvDays          = "GNOT_RETENTION_DAYS"
	retEnvEventDays     = "GNOT_EVENT_RETENTION_DAYS"
	retEnvBatch         = "GNOT_RETENTION_BATCH"
	retDefaultDays      = 90  // evidence retencia (§DS-02)
	retDefaultEventDays = 30  // orbit_event retencia (§DS-02)
	retDefaultBatch     = 500 // batch per delete iteráciu (DS-02 dávkovanie)
	retPoolTimeout      = 30 * time.Second
)

// retentionConfig — validované premenné prostredia pre jeden retention beh.
type retentionConfig struct {
	RetentionDays      int
	EventRetentionDays int
	Batch              int32
}

// retentionDeps — montážne zdroje runRetentionOnce (vzor serveStage: sonar S107,
// hodnoty + ich zdroje na jednom mieste). Časový zdroj je samostatný parameter
// runRetentionOnce (testy kotvia pevný čas; produkcia time.Now).
type retentionDeps struct {
	ctx      context.Context
	repos    store.Repos
	deleted  metric.Int64Counter
	errs     metric.Int64Counter
	duration metric.Float64Histogram
	// downsizedBytes — review finding S6: kumulatívne bajty odobraté
	// selektívnym downsizingom plných payloadov v backstope (rovnaký counter
	// ako close hook — jedna séria, jeden význam).
	downsizedBytes metric.Int64Counter
	logger         *slog.Logger
	cfg            retentionConfig
}

// retentionSummary — výsledok jedného behu (testovacie asserty + final INFO log).
type retentionSummary struct {
	DeletedEvidence int64
	DeletedEvents   int64
	Investigations  int
	ErrCount        int
	EvidenceCutoff  time.Time
	EventCutoff     time.Time
	// DownsizedRows/DownsizedBytes — backstop selektívnej retencie plných
	// payloadov (review finding S5); meria sa per investigácia.
	DownsizedRows  int64
	DownsizedBytes int64
}

// retentionKind — bounded label `kind` pre retention inštrumenty (DS-02 fázy).
// Reťazcové hodnoty ZRKADLIA kind v metrics.go (telemetry nesmie importovať
// cmd), duplikované rovnako ako Result* v notify_route_total.
const (
	retKindEnumerate   = "enumerate"
	retKindMaterialize = "materialize"
	retKindDeleteEv    = "delete_evidence"
	retKindDeleteEvent = "delete_event"
	retKindDownsize    = "downsize"
	retKindEvidence    = "evidence"
	retKindEvent       = "event"
)

// runRetention — retention-run entrypoint (code int, vzor run). Boot logger →
// config → telemetry → store pool → run loop. pool.Close() je defer registrovaný
// až po vytvorení poolu; flushTelemetry defer je registrovaný hneď po Init
// (vzor run: LIFO → pool sa uzavrie pred flushom, flush na KAŽDEJ exit pointe).
func runRetention() (code int) {
	boot := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	cfg, cerr := retentionConfigFromEnv()
	if cerr != nil {
		telemetry.LogError(context.Background(), boot, "retention: konfigurácia zlyhala — beh rušený", cerr)
		return 1
	}

	// Init s vlastným context.Background(), NIE signal ctx: zrušenie počas
	// štartu by spôsobilo falošné zlyhanie namiesto korektného štartu (vzor
	// initTelemetry). BEZ WithMetricReader: one-shot CronJob nemá /metrics
	// endpoint (requirement transport nie je úlohou behu; parita §2.8 +).
	tel, err := bootRetentionTel(context.Background(), boot)
	if err != nil {
		telemetry.LogError(context.Background(), boot, "retention: telemetria zlyhala — beh rušený", err)
		return 1
	}
	defer func() {
		if sErr := flushTelemetry(tel); sErr != nil {
			telemetry.LogError(context.Background(), tel.Logger("retention"),
				"retention: shutdown zlyhal (nezapsané spany)", sErr)
			code = 1
		}
	}()

	// signal ctx: SIGTERM z kube graceful shutdown (body iterácií sú ctx-aware).
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// store pool: config → pool (retentionBootStore). pool.Close() je defer
	// registrovaný až po vytvorení poolu; flushTelemetry defer je registrovaný
	// hneď po Init (vzor run: LIFO → pool sa uzavrie pred flushom).
	pool, pErr := retentionBootStore(ctx, tel)
	if pErr != nil {
		return 1
	}
	defer pool.Close()

	metrics, mErr := telemetry.NewMetrics(tel.Meter())
	if mErr != nil {
		telemetry.LogError(ctx, tel.Logger("retention"), "retention: metriky zlyhali — beh rušený", mErr)
		return 1
	}

	_, scode := runRetentionOnce(retentionDeps{
		ctx:            ctx,
		repos:          store.NewRepos(pool),
		deleted:        metrics.RetentionDeletedTotal,
		errs:           metrics.RetentionErrorsTotal,
		duration:       metrics.RetentionDurationSeconds,
		downsizedBytes: metrics.EvidenceDownsizedBytesTotal,
		logger:         tel.Logger("retention"),
		cfg:            cfg,
	}, time.Now)
	return scode
}

// retentionBootStore — store bootstrap (config → pool) pre retention beh.
// Samostatná funkcia (sonar S107: runRetention by inak prekročil funlen limit).
// Pool sa tu NEUZATVÁRA (defer pool.Close() ostáva v runRetention — LIFO poradie
// s flushTelemetry, vzor run). cancel() je deferovaný (po NewPool už pool beží,
// timeout context splnil úlohu). Do logu ide REDAGOVANÉ DSN (store.RedactDSN),
// nikdy plné (secret §4.4) — rovnaký štandard ako pôvodný inline kód.
func retentionBootStore(ctx context.Context, tel *telemetry.Telemetry) (*pgxpool.Pool, error) {
	storeCfg, serr := store.ConfigFromEnv()
	if serr != nil {
		telemetry.LogError(ctx, tel.Logger("retention"), "store: konfigurácia DB zlyhala — beh rušený", serr)
		return nil, serr
	}
	poolCtx, cancel := context.WithTimeout(context.Background(), retPoolTimeout)
	defer cancel()
	pool, perr := store.NewPool(poolCtx, storeCfg)
	if perr != nil {
		telemetry.LogError(ctx, tel.Logger("retention"), "store: pool nedostupný — beh rušený",
			fmt.Errorf("%w (dsn=%s)", perr, store.RedactDSN(storeCfg.DatabaseURL)))
		return nil, perr
	}
	return pool, nil
}

// bootRetentionTel — env → Config → Init (bez metric readera, viz runRetention).
// ServiceVersion z ldflags build-info (jediný zdroj, vzor initTelemetry).
func bootRetentionTel(ctx context.Context, boot *slog.Logger) (*telemetry.Telemetry, error) {
	cfg := telemetry.ConfigFromEnv()
	cfg.ServiceVersion = domain.ServiceVersion
	tel, err := telemetry.Init(ctx, cfg)
	if err != nil {
		// Fatálne: štart bez identity/okolia by znamenal telemetriu, ktorú
		// nikto nedokáže dohľadať (§2.8 Identita, AK requirement).
		telemetry.LogError(context.Background(), boot, "telemetry: init zlyhal — beh rušený", err)
	}
	return tel, err
}

// retentionConfigFromEnv — tri premenné z prostredia, fail-fast, chyba menuje
// PREMENNÚ nikdy hodnotu (secret §4.4). Collect-all errors (errors.Join):
// všetky tri neplatné hodnoty sa nahlásia naraz, nie len prvá.
func retentionConfigFromEnv() (retentionConfig, error) {
	cfg := retentionConfig{
		RetentionDays:      retDefaultDays,
		EventRetentionDays: retDefaultEventDays,
		Batch:              retDefaultBatch,
	}
	var errs []error
	// tri explicitné vetvy (každá iná premenná + iný default) sú čitateľnejšie
	// ako loop cez tabuľku — closure by skryla rozdielne defaulty.
	if v, ok := os.LookupEnv(retEnvDays); ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("%s: must be a positive integer (days)", retEnvDays))
		} else {
			cfg.RetentionDays = n
		}
	}
	if v, ok := os.LookupEnv(retEnvEventDays); ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("%s: must be a positive integer (days)", retEnvEventDays))
		} else {
			cfg.EventRetentionDays = n
		}
	}
	if v, ok := os.LookupEnv(retEnvBatch); ok {
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 32)
		if err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("%s: must be a positive integer (batch)", retEnvBatch))
		} else {
			cfg.Batch = int32(n)
		}
	}
	return cfg, errors.Join(errs...)
}

// runRetentionOnce — jadro retention behu (testy ho volajú priamo, bez exec,
// m4 in-process precedent). now je injektovateľný (testy = pevná kotva).
//
// Poradie DS-02: enumerate closed-with-old-evidence → per investigácia
// MaterializeExcerpts → batch delete evidence (90 d) → globálny batch delete
// orbit_event (30 d). reportFound=false → WARN + skip (self-contained garantia:
// evidence sa NEmazá). Chyba per investigácia/fáza → ERROR + errors counter,
// loop pokračuje (best-effort denná job); errors>0 → exit 1.
func runRetentionOnce(d retentionDeps, now func() time.Time) (retentionSummary, int) {
	start := now()
	evCutoff := start.AddDate(0, 0, -d.cfg.RetentionDays).UTC()
	eventCutoff := start.AddDate(0, 0, -d.cfg.EventRetentionDays).UTC()
	s := retentionSummary{EvidenceCutoff: evCutoff, EventCutoff: eventCutoff}

	// enumerate: uzavreté investigácie so starou evidenciou (AK-2 guard).
	invIDs, err := d.repos.Retention.ListClosedWithOldEvidence(d.ctx, evCutoff)
	if err != nil {
		telemetry.LogError(d.ctx, d.logger, "retention: enumerate closed-with-old-evidence zlyhal — beh nemožno pokračovať (DS-02)", err)
		s.retentionErr(d, retKindEnumerate)
		return s, 1
	}
	s.Investigations = len(invIDs)

	// per investigácia: materialize OKREJ pred batch delete (DS-02 ordering).
	for _, inv := range invIDs {
		if d.ctx.Err() != nil {
			d.logger.Warn("retention: zrušené pred investigáciou (SIGTERM) — čiastočný beh, nie tichý úspech")
			return s, 1
		}
		retentionProcessInvestigation(d, &s, inv, evCutoff)
	}

	// review finding S5 backstop: idempotentný downsizing plných payloadov
	// uzavretých investigácií (close hook mohol zlyhať alebo ešte neexistoval
	// pre historické riadky). Beží pred globálnym delete events, aby poradie
	// DS-02 (materialize → delete) ostalo nedotknuté.
	retentionSweepDownsize(d, &s)

	// events: globálny batch delete orbit_event (30 d), rovnaký batch tvar.
	retentionDeleteEvents(d, &s, eventCutoff)

	d.duration.Record(d.ctx, time.Since(start).Seconds())
	d.logger.Info("retention: hotovo",
		"deleted_evidence", s.DeletedEvidence,
		"deleted_events", s.DeletedEvents,
		"investigations", s.Investigations,
		"errors", s.ErrCount,
		"downsized_rows", s.DownsizedRows,
		"downsized_bytes", s.DownsizedBytes,
		"evidence_cutoff", evCutoff.Format(time.RFC3339),
		"event_cutoff", eventCutoff.Format(time.RFC3339))

	if s.ErrCount != 0 {
		return s, 1
	}
	// DS-02 integrita: čiastočný beh po SIGTERM (ctx zrušený v evidence/event
	// slučke) sa NEmôže tváriť ako čistý úspech — exit 1. Per-loop WARN už bol
	// lognutý (retentionProcessInvestigation L303-308, retentionDeleteEvents
	// L316-319); tu je len konsolidovaná final gate (nie nová chyba v ErrCount).
	if d.ctx.Err() != nil {
		return s, 1
	}
	return s, 0
}

// retentionProcessInvestigation — jedna investigácia DS-02 poradia: Materialize
// OKREJ pred batch delete evidence; report absent → WARN + skip (evidence sa
// NEmazá, self-contained garantia). Mení s (pointer) — DeletedEvidence + ErrCount.
func retentionProcessInvestigation(d retentionDeps, s *retentionSummary, inv pgtype.UUID, evCutoff time.Time) {
	found, mErr := d.repos.Evidence.MaterializeExcerpts(d.ctx, inv)
	if mErr != nil {
		telemetry.LogError(d.ctx, d.logger, "retention: materialize excerpt zlyhal", mErr, "investigation_id", inv.String())
		s.retentionErr(d, retKindMaterialize)
		return
	}
	if !found {
		d.logger.Warn("retention: report chýba — evidence investigácie sa NEmazá (DS-02 self-contained garantia)", "investigation_id", inv.String())
		return
	}
	for {
		n, dErr := d.repos.Retention.DeleteOlderThanForInvestigation(d.ctx, inv, evCutoff, d.cfg.Batch)
		if dErr != nil {
			telemetry.LogError(d.ctx, d.logger, "retention: delete evidence batch zlyhal", dErr, "investigation_id", inv.String())
			s.retentionErr(d, retKindDeleteEv)
			return
		}
		if n > 0 {
			d.deleted.Add(d.ctx, n, metric.WithAttributes(attribute.String("kind", retKindEvidence)))
			s.DeletedEvidence += n
		}
		if n < int64(d.cfg.Batch) || d.ctx.Err() != nil {
			if d.ctx.Err() != nil {
				d.logger.Warn("retention: zrušené počas delete evidence (SIGTERM) — čiastočný beh", "investigation_id", inv.String())
			}
			return
		}
	}
}

// retentionDeleteEvents — globálny batch delete orbit_event (30 d cutoff).
// Rovnaký batch tvar ako evidence loop (dočítané keď n < batch). Mení s.
func retentionDeleteEvents(d retentionDeps, s *retentionSummary, eventCutoff time.Time) {
	for {
		if d.ctx.Err() != nil {
			d.logger.Warn("retention: zrušené pred event loop (SIGTERM) — čiastočný beh, nie tichý úspech")
			return
		}
		n, eErr := d.repos.Events.DeleteOlderThan(d.ctx, eventCutoff, d.cfg.Batch)
		if eErr != nil {
			telemetry.LogError(d.ctx, d.logger, "retention: delete events batch zlyhal", eErr)
			s.retentionErr(d, retKindDeleteEvent)
			return
		}
		if n > 0 {
			d.deleted.Add(d.ctx, n, metric.WithAttributes(attribute.String("kind", retKindEvent)))
			s.DeletedEvents += n
		}
		if n < int64(d.cfg.Batch) {
			return
		}
	}
}

// retentionSweepDownsize — idempotentný backstop selektívnej retencie plných
// payloadov (review finding S5). Enumerácia = closed investigácie s ešte
// plnými payloadmi nad bajtovým stropom (ListClosedWithCompleteEvidence —
// rovnaký state='closed' guard ako mazanie; failed/stalled/canceled si plné
// payloady ponechávajú, D-S5 simplifikácia). Pre každú investigáciu sa použije
// ZDIEĽANÝ keep-set z close hooku a store batch; complete=false riadky sa už
// nevracajú → opakovaný beh je no-op. Chyba per investigácia = ERROR +
// errors counter, loop pokračuje (best-effort denný job).
func retentionSweepDownsize(d retentionDeps, s *retentionSummary) {
	if d.repos.EvidenceStatus == nil || d.repos.Retention == nil {
		return
	}
	invIDs, err := d.repos.Retention.ListClosedWithCompleteEvidence(d.ctx, evidenceDownsizeHeadBytes)
	if err != nil {
		telemetry.LogError(d.ctx, d.logger, "retention: enumerate downsize kandidátov zlyhal", err)
		s.retentionErr(d, retKindDownsize)
		return
	}
	for _, inv := range invIDs {
		if d.ctx.Err() != nil {
			d.logger.Warn("retention: zrušené pred downsize sweep (SIGTERM) — čiastočný beh, nie tichý úspech")
			return
		}
		retentionDownsizeInvestigation(d, s, inv)
	}
}

// retentionDownsizeInvestigation — jedna investigácia backstopu: keep-set
// (fail-closed pri chybe) → per-row downsizing. Mení s (pointer) —
// DownsizedRows/DownsizedBytes + ErrCount.
func retentionDownsizeInvestigation(d retentionDeps, s *retentionSummary, inv pgtype.UUID) {
	keep, kErr := memoryRetentionKeepSet(d.ctx, d.repos, inv)
	if kErr != nil {
		telemetry.LogError(d.ctx, d.logger, "retention: keep-set pre downsize nedostupný — investigácia sa preskakuje (fail-closed)", kErr, "investigation_id", inv.String())
		s.retentionErr(d, retKindDownsize)
		return
	}
	count, removed, dErr := downsizeInvestigationEvidence(d.ctx, d.repos.EvidenceStatus, inv, keep)
	if dErr != nil {
		telemetry.LogError(d.ctx, d.logger, "retention: downsize evidence zlyhal", dErr, "investigation_id", inv.String())
		s.retentionErr(d, retKindDownsize)
		return
	}
	s.DownsizedRows += count
	s.DownsizedBytes += removed
	if removed > 0 {
		// review finding S6: bajty odobraté backstopom idú do tej istej
		// série ako close hook (evidence_downsized_bytes_total); guard drží
		// nulové behy bez zbytočnej observácie.
		d.downsizedBytes.Add(d.ctx, removed)
	}
	if count > 0 {
		d.logger.Info("retention: downsize plných payloadov",
			"investigation_id", inv.String(), "rows", count,
			"bytes_removed", removed, "keep_ids", len(keep))
	}
}

// retentionErr — errors counter (kind) + ErrCount inkrement; jednotné miesto
// pre všetky štyri fázy (sonar S1192: jednotný tvar counter-hlášky).
func (s *retentionSummary) retentionErr(d retentionDeps, kind string) {
	d.errs.Add(d.ctx, 1, metric.WithAttributes(attribute.String("kind", kind)))
	s.ErrCount++
}

// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S5: retentionSweepDownsize + retentionDownsizeInvestigation — idempotentný backstop downsizingu plných payloadov closed investigácií (zdieľaný keep-set + store batch), retKindDownsize errors label, DownsizedRows/Bytes v summary a final logu)
// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S6: retentionDeps.downsizedBytes + retentionDownsizeInvestigation inkrementuje evidence_downsized_bytes_total o removed (>0 guard) — backstop delí jednu sériu s close hookom)
// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
