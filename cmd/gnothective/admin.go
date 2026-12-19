// Admin adaptéry (requirement frozen-spec S6, scope items 6–9
// §2.7.4/§4.5 — vrstva 3, rola admin). Štyri seam-y deklarované
// konzumentom (api), implementácie + mapovanie doménových chýb nasadzuje tento
// kompozičný koreň (rovnaký režim ako ConfigControl/MuteRuleControl/
// InvestigationActions: api drží kontraktnú mapu HTTP statusov, jazyk chýb
// core/config/store ostáva mimo balíka):
//   - runtimeAdapter      → api.RuntimeControl (GET/PUT /api/v1/admin/runtime):
//     live slider config.RuntimeConfig + maintenance gate zrkadlo.
//   - maintenanceControlAdapter → api.MaintenanceControl (POST …/maintenance):
//     thread-safe maintenanceGate (D5).
//   - reprocessAdapter    → api.ReprocessControl (POST …/reprocess): async
//     re-ingest Loki okna {from,to} cez existujúci pull machinery
//     (LokiSource + lokiPullStore)
//   - usageReaderAdapter  → api.UsageReader (GET /api/v1/admin/usage): store
//     token_cost agregáty (repo_usage.go, E-04).
package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakty: každý adaptér plní práve svoj api seam.
var (
	_ api.RuntimeControl     = runtimeAdapter{}
	_ api.MaintenanceControl = maintenanceControlAdapter{}
	_ api.ReprocessControl   = reprocessAdapter{}
	_ api.UsageReader        = usageReaderAdapter{}
)

// ---- runtime (scope item 6) --------------------------------------------------

// runtimeAdapter — api.RuntimeControl nad config.RuntimeConfig sliderom (live
// SetMaxConcurrent + persist) a maintenance gate zrkadlom. Ingest interval je
// nemenný snapshot (core config IngestInterval immutability, §4.3), rate limit
// je fixná konštanta api balíka (rateLimitPerMinute = 30, ratelimit.go) — profil
// ich len zrkadlí, mení sa výlučne max_concurrent (PUT) a maintenance.
type runtimeAdapter struct {
	rt                 *config.RuntimeConfig
	ingestIntervalSec  int
	rateLimitPerMinute int
	gate               *maintenanceGate
}

func (a runtimeAdapter) Runtime() (api.RuntimeProfile, error) {
	return api.RuntimeProfile{
		MaxConcurrent:         a.rt.MaxConcurrent(),
		IngestIntervalSeconds: a.ingestIntervalSec,
		RateLimitPerMinute:    a.rateLimitPerMinute,
		Maintenance:           a.gate.Enabled(),
	}, nil
}

func (a runtimeAdapter) SetRuntime(ctx context.Context, maxConcurrent int) (api.RuntimeProfile, error) {
	// SetMaxConcurrent validuje rozsah (>= MinMaxConcurrent) a mení live;
	// persist za behu je mimo rozsahu (frozen-spec: live reload).
	if err := a.rt.SetMaxConcurrent(maxConcurrent); err != nil {
		return api.RuntimeProfile{}, err
	}
	return a.Runtime()
}

// ---- maintenance (scope item 8) ----------------------------------------------

// maintenanceControlAdapter — api.MaintenanceControl nad maintenanceGate (D5).
// SetMaintenance prepne pauzu (thread-safe) a vráti aktuálny stav; response
// envelope vždy nesie current state (D6). Žiadna perzistencia (D5).
type maintenanceControlAdapter struct {
	gate *maintenanceGate
}

func (a maintenanceControlAdapter) SetMaintenance(ctx context.Context, enabled bool) (api.MaintenanceState, error) {
	a.gate.Set(enabled)
	return api.MaintenanceState{Enabled: enabled}, nil
}

// ---- reprocess (scope item 7) ------------------------------------------------

// reprocessAdapter — api.ReprocessControl: async re-ingest Loki okna {from,to}
// („re-ingest Loki okna"). Využíva EXISTUJÚCI pull machinery —
// LokiSource (ingest.NewLokiSource, ten istý fetcher ako startLokiPull) +
// lokiPullStore (PullStore seam, repos.go) — len nad PEVNÝM oknom namiesto
// watermark-derivovaného (RunLokiPull okno odvodzuje od watermarku, reprocess
// dostáva okno od operátora). Prijíma okno async (gorutína) a hneď vracia
// Status="accepted" (frozen-spec: 200 {status:"accepted", window}).
type reprocessAdapter struct {
	pool    *pgxpool.Pool
	lokiURL string
	sources []string
	// filters — label filter prostredia na zdroj (#342) z GNOT_INGEST_SOURCES;
	// adapter ho odovzdáva zdieľanému lokiPullStore, takže backfill používa
	// ten istý efektívny filter ako živý pull loop.
	filters map[string]string
	log     *slog.Logger
	// gate — maintenance prepínač (requirement #47): keď Enabled, Reprocess zamietne
	// (api.ReprocessErrMaintenanceActive → 409, frozen-spec D3-rem1) namiesto
	// async backfillu — re-ingest je pauznutý spolu s ingestom aj agentmi
	// Rovnaký prepínač zdieľajú runtime/maintenance adaptéry.
	gate *maintenanceGate
}

// Reprocess — prijmi okno, odovzdaj ho async backfillu, vráť "accepted".
// Okno už overil handler (from<to, ≤24 h cap); adaptér ho len rozseká na
// ≤8 h chunky (ingest.SplitChunks, F-101) a pre každý whitelistovaný zdroj
// vykoná FetchWindow → CommitChunk. Backfill NEmovedie živý watermark
// (Advance=false) a NEtee do live funnela (lokiPullStore bez tee) — ide o
// doplnenie stratenej/degradovanej histórie, nie o nový forward tok.
func (a reprocessAdapter) Reprocess(ctx context.Context, from, to time.Time) (api.ReprocessOutcome, error) {
	// requirement #47 maintenance gate: ak je maintenance aktívny, re-ingest zamietneme
	// (D3-rem1: pauza ingestu aj agentov) — handler zmapuje na 409.
	// backfill sa NEspustí, aby sa nepúšťal nový forward/re-ingest tok počas pauzy.
	if a.gate != nil && a.gate.Enabled() {
		return api.ReprocessOutcome{}, api.NewReprocessMaintenanceActive()
	}
	// Async: re-ingest beží na pozadí, odpoveď je hneď "accepted" (frozen-spec).
	// Kontext servera (zruší sa pri shutdown) reže aj backfill — nedokončené
	// chunky sa zopakujú ďalším admin zásahom (at-least-once, nie strata).
	go a.backfill(ctx, from, to)
	return api.ReprocessOutcome{Status: "accepted"}, nil
}

// backfill — vyčerpá okno [from,to) po ≤8 h chunkoch pre každý zdroj. Chyba
// zdroja/dotazu/zápisu = WARN + ďalší chunk (rovnaká chyba-politika ako pull
// loop: watermark ostal, ďalší admin zásah okno zopakuje). Truncation recursion
// sa NEaplikuje (best-effort pre viazané ≤24 h okno; live loop DS-04 rekureziu
// rieši pre forward tok).
func (a reprocessAdapter) backfill(ctx context.Context, from, to time.Time) {
	storeAdapter := lokiPullStore{pool: a.pool, log: a.log, filters: a.filters}
	fetcher := ingest.NewLokiSource(a.lokiURL, nil)
	chunks := ingest.SplitChunks(ingest.Window{From: from, To: to}, ingest.MaxChunkWindow)
	for _, name := range a.sources {
		// requirement #47 shutdown rez: nedokončené zdroje sa zopakujú ďalším admin
		// zásahom (at-least-once).
		if err := ctx.Err(); err != nil {
			return
		}
		a.backfillSource(ctx, storeAdapter, fetcher, name, chunks)
	}
}

// backfillSource — vyčerpá okno [from,to) po ≤8 h chunkoch pre JEDEN zdroj
// (S3776: extrakcia vnútorného chunk-loopu z backfill). Načíta
// konfiguráciu zdroja (LoadSource), preskočí zakázaný, inak prejde chunky a
// každý FetchWindow → CommitChunk; chyba chunku = WARN + skip (ďalší admin
// zásah okno zopakuje, rovnaká chyba-politika ako pull loop). Pokračovanie
// (return) pri chybe zdroja = preskoč zdroj, ekvivalent pôvodného continue v
// outer cykle zdrojov.
func (a reprocessAdapter) backfillSource(ctx context.Context, storeAdapter lokiPullStore, fetcher *ingest.LokiSource, name string, chunks []ingest.Window) {
	src, err := storeAdapter.LoadSource(ctx, name)
	if err != nil {
		a.log.Warn("reprocess: zdroj sa nedá načítať (preskakujem)", "source", name, "error", err)
		return
	}
	if !src.Enabled {
		a.log.Debug("reprocess: zdroj zakázaný (preskakujem)", "source", name)
		return
	}
	for _, ch := range chunks {
		if err := ctx.Err(); err != nil {
			return
		}
		res, ferr := fetcher.FetchWindow(ctx, ingest.WindowQuery{
			From: ch.From, To: ch.To, LabelFilter: src.LabelFilter, Limit: ingest.LokiMaxRows,
		})
		if ferr != nil {
			a.log.Warn("reprocess: loki dotaz zlyhal (chunk opakujem ďalším zásahom)",
				"source", name, "window", ch.String(), "error", ferr)
			continue
		}
		// Backfill: neposúvame živý watermark (Advance=false), len obnovíme
		// last_poll_at keď zdroj už watermark má (HasWatermark). Events sa
		// uložia ON CONFLICT dedup (E-01) — prekrytie s existujúcimi riadkami
		// je no-op, nie duplikácia.
		cErr := storeAdapter.CommitChunk(ctx, ingest.ChunkCommit{
			Source: name, Window: ch, Events: res.Events, PolledAt: time.Now(),
			Advance: false, Watermark: src.Watermark, HasWatermark: !src.Watermark.IsZero(),
		})
		if cErr != nil {
			a.log.Warn("reprocess: zápis chunku zlyhal (chunk opakujem ďalším zásahom)",
				"source", name, "window", ch.String(), "error", cErr)
			continue
		}
		a.log.Info("reprocess: chunk uložený", "source", name, "window", ch.String(),
			"rows", res.Rows, "events", len(res.Events))
	}
}

// ---- usage (scope item 9) ----------------------------------------------------

// usageReaderAdapter — api.UsageReader nad store.UsageReader (repo_usage.go,
// E-04 token_cost agregáty). days už overil handler (1..90); okno je
// [now-days, now) UTC (polootvorené, dlaždicová konvencia). Tri granularity
// (Days/ByModel/Recent) mapuje 1:1, token_cost int64, finished_at *time.
type usageReaderAdapter struct {
	reader store.UsageReader
	now    func() time.Time
}

func (a usageReaderAdapter) Usage(ctx context.Context, days int) (api.UsageReport, error) {
	now := a.now().UTC()
	from := now.AddDate(0, 0, -days)
	daysR, err := a.reader.UsageByDay(ctx, from, now)
	if err != nil {
		return api.UsageReport{}, err
	}
	modelsR, err := a.reader.UsageByModel(ctx, from, now)
	if err != nil {
		return api.UsageReport{}, err
	}
	recentR, err := a.reader.UsageRecent(ctx, from, now, apiUsageRecentLimit)
	if err != nil {
		return api.UsageReport{}, err
	}
	report := api.UsageReport{
		Days:    make([]api.UsageDay, 0, len(daysR)),
		ByModel: make([]api.UsageModel, 0, len(modelsR)),
		Recent:  make([]api.UsageRecent, 0, len(recentR)),
	}
	for _, d := range daysR {
		report.Days = append(report.Days, api.UsageDay{
			Date:   d.Day.UTC().Format("2006-01-02"),
			Tokens: d.Tokens,
		})
	}
	for _, m := range modelsR {
		report.ByModel = append(report.ByModel, api.UsageModel{Model: m.Model, Tokens: m.Tokens})
	}
	for _, r := range recentR {
		item := api.UsageRecent{
			InvestigationID: uuidText(r.InvestigationID),
			AgentModel:      textVal(r.AgentModel),
			VerifierModel:   textVal(r.VerifierModel),
			Tokens:          r.TokenCost,
		}
		if r.FinishedAt.Valid {
			t := r.FinishedAt.Time.UTC()
			item.FinishedAt = &t
		}
		report.Recent = append(report.Recent, item)
	}
	return report, nil
}

// apiUsageRecentLimit — strop Recent riadkov (rovnaký default ako repo_usage
// UsageRecent, 30). Bounded, nie ladený.
const apiUsageRecentLimit = int32(30)

// adminOptionsInput — zoskupenie vstupov pre adminOptions (sonar S107: 8
// parametrov). Čisto signatúrová konsolidácia (serveStage/mountArgs precedent):
// hodnoty aj zdroje ostávajú tie isté, čítajú sa na tých istých miestach,
// poradie vedľajších efektov nezmenené.
type adminOptionsInput struct {
	pool           *pgxpool.Pool
	rt             *config.RuntimeConfig
	ingestInterval time.Duration
	gate           *maintenanceGate
	lokiURL        string
	sources        []string
	// sourceFilters — label filter prostredia na zdroj (#342) z
	// GNOT_INGEST_SOURCES (`meno:filter`); reprocess ho musí vidieť, inak
	// backfill ťahá findings z každého prostredia.
	sourceFilters map[string]string
	repos         store.Repos
	log           *slog.Logger
}

// adminOptions — montáž runtime/maintenance/reprocess/usage seamov pre api.Server
// (requirement S6). Všetky štyri seam-y sú prítomné vždy (slider + gate + loki machinery
// + usage reader sú bezstavové konštrukcie nad poolom), preto sa nasadzujú
// bezpodmienečne; route aj tak gateuje každý seam zvlášť (server.go: nil ⇒
// neregistrované). gate je shared inštancia medzi runtime + maintenance (ten
// istý prepínač čítajú aj workeri).
func adminOptions(in adminOptionsInput) []api.ServerOption {
	return []api.ServerOption{
		api.WithRuntimeControl(runtimeAdapter{
			rt:                 in.rt,
			ingestIntervalSec:  int(in.ingestInterval / time.Second),
			rateLimitPerMinute: 30,
			gate:               in.gate,
		}),
		api.WithMaintenanceControl(maintenanceControlAdapter{gate: in.gate}),
		api.WithReprocessControl(reprocessAdapter{
			pool: in.pool, lokiURL: in.lokiURL, sources: in.sources, log: in.log, gate: in.gate,
			filters: in.sourceFilters,
		}),
		api.WithUsageReader(usageReaderAdapter{reader: in.repos.Usage, now: time.Now}),
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: reprocess adaptér dostáva sourceFilters a backfill ich odovzdáva zdieľanému lokiPullStore — parita backfillu so živým pullom)
