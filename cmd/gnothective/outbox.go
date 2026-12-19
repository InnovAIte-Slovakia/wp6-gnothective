// Outbox drain worker (requirement;, F-503:199-200) —
// kompozičný koreň.
//
// Vrstvenie §4.5: core/notify je import-free voči store/config/
// telemetry. Tento súbor je JEDINÉ miesto, kde sa outbox engine
// (notify.DrainOnce) stretne s reálnym store (notification_outbox, 000023),
// configom (GNOT_NOTIFY_OUTBOX_*) a producentom gauge gnothective_outbox_depth
// — rovnaký vzor ako notify_adapters.go (tier/digest) a deps.go.
//
// M4b rozsah: transport (SMTP) je namontovaný z configu (main.go:305, #97) a
// reálne odosiela riadky @example.com. Od D1 (review finding) aj CHÝBAJÚCI
// transport znamená ZLYHANÝ pokus (notify.ErrOutboxNoTransport): riadky sa
// počítajú do stropu GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS a po ňom končia
// v dead-letteri — žiadne tiché „donekonečna pending".
package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// outboxSinkAdapter — adaptér store.OutboxRepository na notify.OutboxSink
// (outbox.go:159-168). Mapovanie UUID: core posiela `id string`, store chce
// pgtype.UUID — neplatný text je CHYBA (nikdy tichý no-op: preskočený riadok
// by znamenal tichú stratu plánu retry-u, DEP-01 „žiadna strata").
type outboxSinkAdapter struct {
	repo  store.OutboxRepository
	lease time.Duration
	// deadLetterCounter — producent metriky gnothective_notification_dead_letter_total
	// (D3, review finding): inkrementuje sa PRÁVE RAZ za úspešný prechod
	// do dead-letteru (nil counter = nemontovaná telemetria → no-op, rovnaká
	// nil-seam parita ako ostatné adaptéry).
	deadLetterCounter deadLetterCounter
}

// Due — claim due riadkov: deleguje na store.ClaimOutbox, ktorá
// due pending riadky (next_attempt_at <= now) jednoznačne zarezervuje pre tohto
// workera — SET next_attempt_at = now+lease (lease z configu, obrana ≤0 nižšie)
// urobí riadok ne-due pre ostatných workerov (READ COMMITTED + SKIP LOCKED).
// Vrátané riadky sú teda už rezervované: ich doručenie, alebo prepadnutie lease,
// garantuje, že ich iný worker medzitým nevezme dvakrát (ochrana proti
// double-delivery). Poradie ASC garantuje store; adaptér ho NEPRETRIEĎUJE (D2).
func (a outboxSinkAdapter) Due(ctx context.Context, now time.Time, limit int32) ([]notify.OutboxRow, error) {
	if a.repo == nil {
		return nil, nil
	}
	lease := a.lease
	if lease <= 0 {
		// Obrana pre ručne zostavený config v testoch (rovnaký dôvod ako
		// pollInterval :222-228): nulová lease by v store claimovala riadky bez
		// viditeľnostného okna, preto padáme na bezpečný default z configu.
		lease = config.DefaultNotifyOutboxLease
	}
	rows, err := a.repo.ClaimOutbox(ctx, now, lease, limit)
	if err != nil {
		return nil, err
	}
	out := make([]notify.OutboxRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, notify.OutboxRow{
			ID:         uuidString(r.ID),
			Tier:       r.Tier,
			Priority:   r.Priority,
			Attempts:   r.Attempts,
			Subject:    r.Subject,
			Body:       r.Body,
			Recipients: r.Recipients,
			// Threading metadáta (requirement #41): cluster_id + members z riadku
			// putujú cez row.Message() do buildMessage (smtp_transport.go).
			ClusterID: r.ClusterID,
			Members:   r.Members,
		})
	}
	return out, nil
}

// RecordAttempt — zlyhaný pokus: VŠETKY stavové polia z aktuálneho vstupu
// (pitfall note). Neplatné id = chyba (nikdy tichý no-op).
//
// PORADIE KONTROL (requirement S4, pinované testom): parsovanie UUID je PRED
// guardom nil repo. Keby nil repo vracal nil skôr, neplatný identifikátor by
// sa v nezmontovanej binárke ticho stratil — a presne tá istá vetva sa
// v produkcii nesmie stať tichou, keď riadok fronty neexistuje (DEP-01
// „žiadna strata": nezapísaný plán retry-u = stratená notifikácia).
func (a outboxSinkAdapter) RecordAttempt(ctx context.Context, id string, update notify.OutboxAttemptUpdate) error {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return err
	}
	if a.repo == nil {
		return nil
	}
	return a.repo.RecordOutboxAttempt(ctx, uid, update.Attempts,
		update.NextAttemptAt, update.LastAttemptAt, update.LastError)
}

// MarkDelivered — úspech: state = delivered + sent_at (jeden UPDATE v store).
// Parsovanie UUID je pred guardom nil repo (rovnaký dôvod ako RecordAttempt).
func (a outboxSinkAdapter) MarkDelivered(ctx context.Context, id string, sentAt time.Time) error {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return err
	}
	if a.repo == nil {
		return nil
	}
	return a.repo.MarkOutboxDelivered(ctx, uid, sentAt)
}

// MarkFailed — trvalé zlyhanie: state = failed, bez retry (D4, jeden UPDATE v
// store s guardom state='pending'). Parsovanie UUID je pred guardom nil repo
// (rovnaký dôvod ako MarkDelivered — neplatný identifikátor sa nesmie stratiť
// ani v nezmontovanej binárke, DEP-01 „žiadna strata").
func (a outboxSinkAdapter) MarkFailed(ctx context.Context, id string, at time.Time, reason string) error {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return err
	}
	if a.repo == nil {
		return nil
	}
	return a.repo.MarkOutboxFailed(ctx, uid, at, reason)
}

// MarkDeadLetter — terminálny dead-letter po vyčerpaní stropu pokusov (D1/D2,
// review finding): state = dead_letter + dead_lettered_at + last_error +
// attempts, jeden UPDATE v store s guardom state='pending'. Parsovanie UUID
// je pred guardom nil repo (rovnaký dôvod ako MarkFailed: neplatný
// identifikátor sa nesmie ticho stratiť). Metriku
// gnothective_notification_dead_letter_total (D3) inkrementuje tento adaptér
// PRÁVE RAZ za úspešný prechod — viď deadLetterCounter.
func (a outboxSinkAdapter) MarkDeadLetter(ctx context.Context, id string, attempts int32,
	at time.Time, reason string) error {
	uid, err := store.ParseUUID(id)
	if err != nil {
		return err
	}
	if a.repo == nil {
		return nil
	}
	if err := a.repo.MarkOutboxDeadLetter(ctx, uid, attempts, at, reason); err != nil {
		return err
	}
	a.deadLetterCounter.inc(ctx)
	return nil
}

// deadLetterCounter — producent metriky gnothective_notification_dead_letter_total
// (D3, review finding). Tenký obal nad OTel counterom
//   - nil counter = nemontovaná telemetria → no-op (nil-seam parita; worker
//     nesmie spadnúť na chýbajúcej montáži),
//   - inkrement volá VÝHRADNE outboxSinkAdapter.MarkDeadLetter po úspešnom
//     zápise terminálneho stavu → jeden prechod = prírastok 1 (AK-3).
type deadLetterCounter struct {
	counter metric.Int64Counter
}

// inc — jeden prechod do dead-letteru.
func (c deadLetterCounter) inc(ctx context.Context) {
	if c.counter == nil {
		return
	}
	c.counter.Add(ctx, 1)
}

// outboxInsertAdapter — adaptér store.OutboxRepository na notify.OutboxInserter
// (insert path requirement S3, D1). Zrkadlí outboxSinkAdapter, ale opačným smerom
// core rozhodnutie → riadok fronty. `id` prideľuje DB (RETURNING v store),
// zapisovateľovi sa nevracia — zaradenie nepotrebuje id.
type outboxInsertAdapter struct {
	repo store.OutboxRepository
}

// InsertOutbox — zaradenie správy; chyba sa vracia volajúcemu (nikdy tichý
// skip — ticho by znamenalo stratu notifikácie, DEP-01 „žiadna strata").
func (a outboxInsertAdapter) InsertOutbox(ctx context.Context, rec notify.OutboxInsert) error {
	if a.repo == nil {
		return nil
	}
	_, err := a.repo.InsertOutbox(ctx, store.OutboxRecord{
		CreatedAt:     rec.CreatedAt,
		Tier:          rec.Tier,
		Priority:      rec.Priority,
		NextAttemptAt: rec.NextAttemptAt,
		Subject:       rec.Subject,
		Body:          rec.Body,
		Recipients:    rec.Recipients,
		// Threading kontext (requirement #41): z input.Ctx (notify_adapters.go) ide
		// cluster_id + member fingerprinty priamo do riadku fronty.
		ClusterID: rec.ClusterID,
		Members:   rec.Members,
	})
	return err
}

// outboxDrainWiring — závislosti outbox drénovacieho workera (requirement S3, requirement M4b).
// `transport` je SMTP doručovací seam zmontovaný z configu (main.go); nil ostáva
// len testovací/fallback stav, nie chyba — worker tika ďalej (hĺbka gauge + plán
// pokusov). `depth` je producent gauge gnothective_outbox_depth (D5). `now` je
// injektovateľný čas (testy nikdy nespia).
type outboxDrainWiring struct {
	ctx       context.Context
	wg        *sync.WaitGroup
	repos     store.Repos
	depth     *outboxDepthProvider
	appCfg    config.Config
	transport notify.DeliverySeam // nil = M4a (ready-to-deliver, D3)
	now       func() time.Time
	logger    invLogger
	// deadLetter — producent metriky gnothective_notification_dead_letter_total
	// (D3, review finding); nil counter = no-op meranie.
	deadLetter deadLetterCounter
}

// nowOrNow — zdroj času (nil-safe; rovnaký vzor ako notifyTierWiring).
func (w outboxDrainWiring) nowOrNow() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// startOutboxDrainWorker — montáž outbox workera (vzor startNotifyDigest:
// vlastná gorutina odpočítaná WaitGroup-om, telo končí na ctx, jednorazový
// timer prepočítaný po každom ticku — žiadny Ticker, ktorý by na DST/suspend
// utekal; pattern).
//
// Nil seam: chýbajúci outbox repository = worker sa NESPUSTÍ (žiadna gorutina
// naprázdno — rovnaká úvaha ako digest worker). Naopak nil TRANSPORT worker
// NEZASTAVÍ: aj s namontovaným SMTP (M4b, main.go) ostáva táto vetva platná pre
// testovací/fallback stav — worker tika aspoň kvôli čerstvej hĺbke gauge a plánu
// pokusov (D5) a zaloguje viditeľný WARN.
func startOutboxDrainWorker(w outboxDrainWiring) {
	if w.repos.Outbox == nil {
		w.logger.Warn("notify: outbox worker nespustený — chýba outbox repository (000023)", nil)
		return
	}
	// Producent hĺbky: worker ho napojí SKÔR, ako začne tikať — gauge tak
	// nikdy nečíta „0" omylom namiesto skutočnej hĺbky (D5).
	w.depth.setProducer(w.repos.Outbox.OutboxDepth)
	if w.transport == nil {
		// Viditeľná, ale NIE chybová — chýbajúci transport je dokumentovaný stav,
		// avšak od D1 (review finding) je KAŽDÝ tik zlyhaným pokusom: fronta
		// bez transportu po strope pokusov končí v dead-letteri.
		w.logger.Warn("notify: outbox transport nie je zapojený — pokusy zlyhávajú, po strope dead-letter", nil)
	}

	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.run()
	}()
}

// run — slučka workera: select ctx.Done / jednorazový timer. Po KAŽDOM ticku
// sa timer prepočíta (interval z configu, default 30 s). `DrainOnce` je
// volaný s ctx workera (— žiadny context detach vo vnútri jobu
// trace sa nesmie rozbiť).
func (w outboxDrainWiring) run() {
	timer := time.NewTimer(w.pollInterval())
	defer timer.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-timer.C:
			w.tick()
			timer.Reset(w.pollInterval())
		}
	}
}

// tick — jedno prejdenie fronty + osvieženie hĺbky gauge. Chyba sa loguje
// WARN a beh pokračuje (crash-nesmie; výpadok DB nesmie zabiť worker a hĺbka
// ostáva na poslednej hodnote — nikdy tichá nula, D5).
func (w outboxDrainWiring) tick() {
	now := w.nowOrNow()
	result, err := notify.DrainOnce(w.ctx, notify.OutboxDeps{
		Sink: outboxSinkAdapter{repo: w.repos.Outbox, lease: w.appCfg.NotifyOutboxLease,
			deadLetterCounter: w.deadLetter},
		// nil Delivery = zlyhaný pokus (D1, review finding): fronta bez
		// transportu po strope pokusov končí v dead-letteri, nie v tichom pending.
		Delivery:    w.transport,
		Now:         now,
		Limit:       w.appCfg.NotifyOutboxBatchLimit,
		MaxAttempts: w.appCfg.NotifyOutboxMaxAttempts,
	})
	if err != nil {
		w.logger.Warn("notify: outbox čerpanie zlyhalo", map[string]any{"err": err.Error()})
	} else if result.Taken > 0 {
		w.logger.Info("notify: outbox čerpanie", map[string]any{
			"taken": result.Taken, "delivered": result.Delivered,
			"failed": result.Failed, "dead_lettered": result.DeadLettered,
			"skipped": result.Skipped,
		})
	}
	// Hĺbku číta aj gauge callback (scrape); tu ju čítame navyše len PRE WARN
	// pri výpadku (gauge sám ostáva na poslednej hodnote — nikdy tichá 0, D5).
	if _, depthErr := w.repos.Outbox.OutboxDepth(w.ctx); depthErr != nil &&
		!errors.Is(depthErr, context.Canceled) {
		w.logger.Warn("notify: čítanie hĺbky outboxu zlyhalo — gauge ostáva na poslednej hodnote",
			map[string]any{"err": depthErr.Error()})
	}
}

// pollInterval — perióda tiku z configu (GNOT_NOTIFY_OUTBOX_POLL, default
// 30 s). Nikdy ≤ 0 (posDurVar to vylučuje pri štarte; obrana pre ručne
// zostavený config v testoch — nula by spôsobila busy-loop).
func (w outboxDrainWiring) pollInterval() time.Duration {
	d := w.appCfg.NotifyOutboxPoll
	if d <= 0 {
		return config.DefaultNotifyOutboxPoll
	}
	return d
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: adapter Due → ClaimOutbox — claim via store.ClaimOutbox + lease z configu, fallback DefaultNotifyOutboxLease; outboxSinkAdapter gains lease field)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S3: outboxSinkAdapter.MarkFailed → store.MarkOutboxFailed, UUID-parse-before-nil-guard)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S5: outboxDrainWiring.transport = reálny SMTP z configu, main.go; M4a→M4b komentáre)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #41: e-mail threading — outboxInsertAdapter + Due mapujú cluster_id/members medzi notify.OutboxInsert a store.OutboxRecord/OutboxRow)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D1/D2: outboxSinkAdapter.MarkDeadLetter → store.MarkOutboxDeadLetter + deadLetterCounter inc (D3 seam); tick posiela MaxAttempts z GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS; nil transport = zlyhaný pokus, nie no-op)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
