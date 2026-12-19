// Loki pull adaptér (requirement) — kompozičný koreň.
//
// Vrstvenie §4.5: core/ingest nepozná store ani telemetry. RunLokiPull
// volá seam-y ingest.PullStore a ingest.TruncationRecorder; implementáciami sú
// tento tenký adaptér na store repository (cez pgx tx) a na business counter
// gnothective_ingest_truncated_lines_total. Rovnaké pravidlo kompozície ako
// orbitEnvStore (requirement) a lifecycle S2.
//
// DS-05: insert eventov A watermark v JEDNEJ transakcii — adaptér je
// jediné miesto, kde sa to viaže (core o tom vie len prostredníctvom
// ChunkCommit.Advance). Forward-only guard je v repo_ingest.go; pri
// Advance=false sa watermark zapisuje tá istá hodnota = obnoví sa len
// last_poll_at (AC requirement: prázdny dotaz watermark neposunie).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// lokiPullStore — ingest.PullStore nad pgx poolom (E-11 watermark + E-01 eventy).
//
// tee (requirement): funnel odoberá eventy, ktoré SKUTOČNE pribudli do
// E-01. Forward ide až po úspešnom tx.Commit (measure-after-success — tá istá
// invariancia ako počítanie truncácií za commitom, ingest/lokipull.go:438-441),
// takže rollback sub-chunku nikdy nenakŕmi funnel. Dvojité započítanie
// (recurrence_count) vylúči filter po inserted=flagu z ON CONFLICT DO NOTHING
// (store/repo_events.go:63): prekryté okno (watermark−1 min, DefaultPullOverlap)
// číta tie isté riadky znova, E-01 ich zrazí na dedup_hash a funnel ich nevidí
// druhykrát — žiadna vlastná dedup pamäť v kompozičnom koreni.
type lokiPullStore struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	tee  *funnel
	// gate — maintenance prepínač (requirement #47): keď enabled, LoadSource vráti
	// disabled zdroj ⇒ pull loop zdroj preskočí (ingest pauza).
	gate *maintenanceGate
	// dedup — requirement #53 (D2): počítadlo insertovaných vs. duplicitných eventov
	// (gnothective_ingest_events_total / gnothective_ingest_duplicates_total).
	// Nulová metrika = no-op: zápis eventov ostáva byte-identický (nil-seam
	// kultúra; tá istá guard ako truncationMetric).
	dedup dedupMetric
	// filters — label filter prostredia na zdroj z GNOT_INGEST_SOURCES
	// (`meno:filter`, #342): seeduje sa do nového riadka E-11 a je fallbackom,
	// keď DB override (loki_label_filter) ostal prázdny.
	filters map[string]string
}

func (s lokiPullStore) logger() *slog.Logger {
	if s.log != nil {
		return s.log
	}
	return slog.Default()
}

// LoadSource — watermark + label filter zdroja. Whitelisted zdroj bez riadka
// E-11 sa ZRIADI (Create): bez riadka nemá kde watermark žiť a tichý
// preskoč by znamenal, že ingest pre daný zdroj nikdy nebeží. Ops potom môže
// prepínať enabled/loki_label_filter (config = whitelist, DB = stav).
func (s lokiPullStore) LoadSource(ctx context.Context, name string) (ingest.SourceState, error) {
	if s.gate != nil && s.gate.Enabled() {
		// requirement #47 maintenance gate: ingest pauza — zdroj sa nahlási ako
		// disabled, takže pullSource ho preskočí (pull loop beží, ale neťahá).
		return ingest.SourceState{Name: name, Enabled: false}, nil
	}
	repos := store.NewRepos(s.pool)

	src, err := repos.IngestSources.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		// #342: nový riadok sa seeduje S config filtrom prostredia — prázdny
		// seed by zopakoval pôvodnú chybu (ingest ťahal findings z každého
		// prostredia). Existujúci riadok sa NEupravuje: DB stav je auditované
		// rozhodnutie operátora (override).
		if cErr := repos.IngestSources.Create(ctx, store.IngestSource{
			Name: name, Enabled: true, LokiLabelFilter: s.filters[name],
		}); cErr != nil {
			return ingest.SourceState{}, fmt.Errorf("cmd: ingest_source register %s: %w", name, cErr)
		}
		s.logger().Info("ingest pull: zdroj zriadený v E-11 (watermark=NULL, seedne sa pri prvom čerpaní)",
			"source", name)
		if src, err = repos.IngestSources.Get(ctx, name); err != nil {
			return ingest.SourceState{}, fmt.Errorf("cmd: ingest_source %s po registrácii: %w", name, err)
		}
	} else if err != nil {
		return ingest.SourceState{}, fmt.Errorf("cmd: ingest_source %s: %w", name, err)
	}

	return ingest.SourceState{
		Name:    src.Name,
		Enabled: src.Enabled,
		// #342: efektívny filter = DB override, inak config filter zdroja.
		LabelFilter: ingest.EffectiveLabelFilter(src.LokiLabelFilter, s.filters[name]),
		Watermark:   tstzTime(src.Watermark),
	}, nil
}

// CommitChunk — sub-chunk atomicky: insert eventov + watermark (DS-05).
// Zlyhanie = rollback celého sub-chunku → watermark ostáva ďalšiemu ticku.
func (s lokiPullStore) CommitChunk(ctx context.Context, c ingest.ChunkCommit) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("cmd: pull begin tx: %w", err)
	}
	// Rollback po úspešnom Commite je neúspešný no-op — držíme ho ako poistku
	// proti neukončenej tx pri skôrnej chybe (pool by inak unikal).
	defer func() { _ = tx.Rollback(ctx) }()

	repos := store.NewRepos(tx)

	skippedZeroTS := 0
	// persisted = eventy, ktoré naozaj pribudli (inserted=true). Allokujeme len
	// keď je tee nainštalovaný — bez neho sa správanie ani alokácie nemenia.
	var persisted []domain.OrbitEvent
	collect := s.tee != nil
	for _, ev := range c.Events {
		// ts je NOT NULL a vedúci stĺpec dedup indexu — event bez pečiatky
		// by sa nedal ani zapísať, ani zdeduplikovať. Preskočíme HLASNE
		// (WARN s počtom), nie potichu; v praxi nastane len pri salvage riadku
		// bez časovej pečiatky (Loki pečiatka inak vždy je).
		if ev.Timestamp.IsZero() {
			skippedZeroTS++
			continue
		}
		inserted, err := repos.Events.Create(ctx, pullStoreEvent(ev))
		if err != nil {
			return fmt.Errorf("cmd: pull insert okno %s/%s: %w", c.Source, c.Window, err)
		}
		// D2: každý dosiahnutý insert nakŕmi counter (inserted → nové eventy,
		// !inserted → dedup kolízia). Nezávisí od tee (collect) — je to dôsledok
		// ON CONFLICT DO NOTHING, nie odberateľ funnela.
		s.dedup.RecordCommit(ctx, c.Source, inserted)
		if collect && inserted {
			persisted = append(persisted, ev)
		}
	}
	if skippedZeroTS > 0 {
		s.logger().Warn("ingest pull: eventy bez časovej pečiatky preskočené (ts je súčasťou dedup kľúča)",
			"source", c.Source, "window", c.Window.String(), "skipped", skippedZeroTS)
	}

	// Watermark len (a) po úspešnom čerpaní, alebo (b) zapisovaný rovnaký pre
	// obnovu last_poll_at pri prázdnom dotaze. NULL watermark + prázdny dotaz
	// = žiadny zápis (nesedíme now, AC "nikdy skok na now").
	if c.Advance || c.HasWatermark {
		if err := repos.IngestSources.AdvanceWatermark(ctx, c.Source, c.Watermark, c.PolledAt); err != nil {
			return fmt.Errorf("cmd: pull watermark %s: %w", c.Source, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("cmd: pull commit %s/%s: %w", c.Source, c.Window, err)
	}

	// AŽ po commite: funnel je odberateľ perzistentného stavu, nie participant
	// transakcie (DS-05 atomicita ostáva nedotknutá — decision record).
	s.forward(ctx, c, persisted)
	return nil
}

// forward — tee do funnela. Zlyhanie NEMENÍ chybovú cestu CommitChunk: E-01 sú
// perzistentné a watermark posunutý, takže ide o pod-count funnela (a najhoršie
// meškanie, nie stratu — pri ďalšom ticku sa okno prekryje). Ticho by bolo
// F-101 DS-04, preto WARN.
func (s lokiPullStore) forward(ctx context.Context, c ingest.ChunkCommit, events []domain.OrbitEvent) {
	if s.tee == nil || len(events) == 0 {
		return
	}
	if err := s.tee.Submit(ctx, events); err != nil {
		s.logger().Warn("ingest pull: funnel prijmutie eventov zlyhalo (E-01 perzistentné, funnel pod-count)",
			"source", c.Source, "window", c.Window.String(), "events", len(events), "err", err)
	}
}

// pullStoreEvent — domain.OrbitEvent → E-01 row. Fingerprint je kanonický
// triage.Fingerprint (single source of truth, F-105); stĺpec je NOT NULL
// preto sa počíta aj pre eventy bez findings (fallback cesta anchorless).
//
// dedup_hash (requirement, plan D1) sa počíta z PÔVODNÉHO ev.Raw a z Loki pečiatky
// (ev.Timestamp — FetchWindow ju overrides Loki timestampom), NIE z jsonb
// obalu nižšie: F-102 definuje kľúč nad raw_line. Poradie je viazané — hash
// MUSÍ byť pred obalom, inak by salvage riadok dostal kľúč z obaleného textu
// a replay by sa nezrazil na ON CONFLICT.
//
// truncated (requirement, plan D2) sa perzistuje ako príznak salvage riadka
// (256 KB strop Loki) — event nikdy nie je ticho zahodený.
func pullStoreEvent(ev domain.OrbitEvent) store.OrbitEvent {
	dedupHash := ingest.DedupHash(ev.Timestamp.UTC(), ev.Raw)

	raw := ev.Raw
	if len(raw) > 0 && !json.Valid(raw) {
		// Salvage riadok (256 KB truncation, F-103) nie je JSON a stĺpec je
		// jsonb NOT NULL. Surový riadok preto OBALÍME (nikdy ho nezahodíme —
		// retencia 30 dní sa viaže na E-01).
		if wrapped, err := json.Marshal(map[string]string{"_unparsed_line": string(raw)}); err == nil {
			raw = wrapped
		}
	}
	sev := store.NullText()
	if ev.MaxSeverity != "" {
		sev = store.Text(string(ev.MaxSeverity))
	}
	return store.OrbitEvent{
		ID:          store.NewID(),
		Ts:          ev.Timestamp.UTC(),
		Flow:        ev.Flow,
		FlowType:    string(ev.FlowType),
		Source:      ev.Source,
		Raw:         raw,
		Fingerprint: triage.Fingerprint(ev),
		Severity:    sev,
		DedupHash:   dedupHash,
		Truncated:   ev.Truncated,
	}
}

// tstzTime — pgtype.Timestamptz → time.Time; NULL (Valid=false) → nulový čas,
// čo je v core signál "watermark ešte nie je" (SourceState.Watermark.IsZero).
func tstzTime(t pgtype.Timestamptz) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time
}

// truncationMetric — ingest.TruncationRecorder nad kontraktovým counterom
// gnothective_ingest_truncated_lines_total (F-702, §2.8).
// Label source je bounded z whitelisty GNOT_INGEST_SOURCES (cardinality
// pravidlo §2.8). nil Metrics = no-op: loop aj tak loguje WARN + degradáciu.
type truncationMetric struct{ m *telemetry.Metrics }

func (t truncationMetric) RecordTruncated(ctx context.Context, source string, lines int64) {
	if t.m == nil {
		return
	}
	t.m.IngestTruncatedLinesTotal.Add(ctx, lines,
		metric.WithAttributes(attribute.String("source", source)))
}

// dedupMetric — počítadlo insertovaných vs. duplicitných eventov ingestu nad
// kontraktovými countermi gnothective_ingest_events_total{source} a
// gnothective_ingest_duplicates_total{source} (F-702, §2.8
// requirement #53 D2). RecordCommit(true) = nový event (ON CONFLICT DO NOTHING
// insert), RecordCommit(false) = dedup_hash kolízia (prekryté okno číta tie
// isté riadky znova, E-01 ich zrazí). Label source je bounded z whitelisty
// GNOT_INGEST_SOURCES (kardinalita §2.8) — rovnaký derivovaný zdroj ako
// truncationMetric. nil Metrics = no-op: zápis eventov ostáva byte-identický
// (nil-seam kultúra; tá istá guard ako truncationMetric).
type dedupMetric struct{ m *telemetry.Metrics }

func (d dedupMetric) RecordCommit(ctx context.Context, source string, inserted bool) {
	if d.m == nil {
		return
	}
	if inserted {
		d.m.IngestEventsTotal.Add(ctx, 1,
			metric.WithAttributes(attribute.String("source", source)))
		return
	}
	d.m.IngestDuplicatesTotal.Add(ctx, 1,
		metric.WithAttributes(attribute.String("source", source)))
}

// lokiDegradationLog — ingest.DegradationListener nad telemetrickým loggerom
// (requirement, F-101 DS-04 + §2.10 riadok Loki).
//
// Prečo samostatný odberateľ, keď loop WARN píše sám: loop loguje ladiaci
// detail (okno, streams, hint), tento adaptér je miestom, kde sa degradácia
// stáva viditeľnou na úrovni kompozičného koreňa — bez neho by seam bol
// nainštalovaný ale nikto by ho nepočúval (F-101: degradácia NESMIE byť
// tichá ani vtedy, keď metrický transport ešte nie je).
//
// Kardinalita (§2.8): WARN je log, nie metrika → žiadne labely. Pole source
// je bounded z whitelisty GNOT_INGEST_SOURCES, reason je konštanta core,
// window/at sú ladiace hodnoty (ASCII RFC 3339, Window.String).
//
// Vedom NEZASAHUJE do gnothective_deps_state: stav závislostí je výhradne
// vecou health pingu (requirement F-801, §2.10) — ingest degradácia nie je výpadok
// závislosti a zamiešal by sa do readiness agregátu (F-803).
type lokiDegradationLog struct {
	log *slog.Logger
}

func (d lokiDegradationLog) logger() *slog.Logger {
	if d.log != nil {
		return d.log
	}
	return slog.Default()
}

func (d lokiDegradationLog) Degraded(_ context.Context, ev ingest.Degradation) {
	d.logger().Warn("ingest pull: degradácia hlásená odberateľovi — riadky nad limit boli vynechané (nikdy tiché zahodenie)",
		"source", ev.Source,
		"window", ev.Window.String(),
		"skipped_estimate", ev.Skipped,
		"reason", ev.Reason,
		"at", ev.At.UTC().Format(time.RFC3339))
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: lokiPullStore seeduje nový riadok E-11 s config filtrom a vracia efektívny filter — DB override pred configom)
