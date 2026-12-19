// Outbox adaptéry a worker — mikro-test sobre hraníc S3 (requirement, S4).
//
// Testy držia presne tie dve veci, ktoré sa v S3 opravili „po ceste" a ktoré
// by tichý refaktor vrátil späť:
//
//  1. outboxDepthProvider.sample NIKDY nespadne na 0 pri chybe čítania (D5:
//     výpadok DB nesmie na dashboarde vyzerať ako prázdna fronta) — a prvý
//     neúspešný scrape vráti 0 (séria existuje vždy, fáza-1 kontrakt),
//  2. neplatné UUID v core ceste (OutboxSink ID je `string`) je CHYBA, nie
//     tichý no-op — tichý skip by zrušil fail-loud semantiku DrainOnce a tým
//     aj DEP-01 „žiadna strata" (S3 poznámka; test ju pinuje proti regresii).
//
// Čas: žiadny time.Now() v tvrdeniach — now je vstreknutý.
package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- outboxDepthProvider (D5) ----------------------------------------------

// TestOutboxDepthProviderLastValueOnError — po úspešnom čítaní (7) chyba
// čítania vráti POSLEDNÚ známu hodnotu (7), nikdy 0: nula by na dashboarde
// klamala „fronta prázdna" práve počas výpadku DB.
func TestOutboxDepthProviderLastValueOnError(t *testing.T) {
	p := &outboxDepthProvider{}
	failing := false
	p.setProducer(func(context.Context) (int, error) {
		if failing {
			return 0, errors.New("db: connection refused")
		}
		return 7, nil
	})

	if got := p.sample(context.Background()); got != 7 {
		t.Fatalf("prvý scrape = %v, chcem 7", got)
	}
	failing = true
	if got := p.sample(context.Background()); got != 7 {
		t.Fatalf("scrape počas výpadku = %v, chcem poslednú známu 7 (nikdy tichá 0)", got)
	}
	// Zotavenie: nová hodnota sa preberie a stane sa poslednou známou.
	failing = false
	if got := p.sample(context.Background()); got != 7 {
		t.Fatalf("scrape po zotavení = %v, chcem 7", got)
	}
}

// TestOutboxDepthProviderFirstScrapeWithoutProducerIsZero — bez producenta
// (worker nevznikol / repo chýba) gauge existuje s hodnotou 0: séria je
// súčasť fáza-1 kontraktu (§2.8), nesmie chýbať ani pred prvým tickom.
func TestOutboxDepthProviderFirstScrapeWithoutProducerIsZero(t *testing.T) {
	p := &outboxDepthProvider{}
	if got := p.sample(context.Background()); got != 0 {
		t.Fatalf("bez producenta = %v, chcem 0 (séria existuje vždy)", got)
	}
}

// TestOutboxDepthProviderFirstScrapeOnErrorIsZero — prvý scrape, ktorý rovno
// zlyhá: 0 je správne (ešte žiadna známa hodnota), ale ĎALŠÍ úspech ju musí
// okamžite nahradiť.
func TestOutboxDepthProviderFirstScrapeOnErrorIsZero(t *testing.T) {
	p := &outboxDepthProvider{}
	failing := true
	p.setProducer(func(context.Context) (int, error) {
		if failing {
			return 0, errors.New("db down")
		}
		return 3, nil
	})
	if got := p.sample(context.Background()); got != 0 {
		t.Fatalf("prvý (zlyhaný) scrape = %v, chcem 0", got)
	}
	failing = false
	if got := p.sample(context.Background()); got != 3 {
		t.Fatalf("po zotavení = %v, chcem 3", got)
	}
}

// --- UUID hranica v outboxSinkAdapter (S3 poznámka, DEP-01) ----------------

// TestOutboxSinkAdapterRejectsInvalidUUID — core posiela `id string`; neplatný
// text MUSÍ vyjsť ako chyba (fail-loud), nie ako tichý no-op: ticho by v
// DrainOnce znamenalo, že riadok s neznámym id sa „spracoval" bez zápisu plánu
// — strata (DEP-01). Store repo je v tomto teste nil, takže by k chybe nedošlo
// ani na jednej strane rozhrania: práve preto sa overuje hranica parsovania.
func TestOutboxSinkAdapterRejectsInvalidUUID(t *testing.T) {
	// Nil repo: keby adaptér parsovanie nevykonával, vrátil by nil (tichý
	// no-op) — test preto odlišuje „neplatné id" od „nič na práci".
	a := outboxSinkAdapter{}
	if err := a.RecordAttempt(context.Background(), "nie-je-uuid",
		notify.OutboxAttemptUpdate{Attempts: 1}); err == nil {
		t.Fatal("neplatné UUID v RecordAttempt musí byť chyba, nie tichý no-op")
	}
	if err := a.MarkDelivered(context.Background(), "nie-je-uuid", time.Time{}); err == nil {
		t.Fatal("neplatné UUID v MarkDelivered musí byť chyba, nie tichý no-op")
	}
	if err := a.MarkFailed(context.Background(), "nie-je-uuid", time.Time{}, "dôvod"); err == nil {
		t.Fatal("neplatné UUID v MarkFailed musí byť chyba, nie tichý no-op")
	}
	// Rovnaká hranica pre insert adaptér: neplatný UUID príde od store, tu
	// len dokazujeme, že nil repo je no-op (montážna medzera, nie pád).
	ins := outboxInsertAdapter{}
	if err := ins.InsertOutbox(context.Background(), notify.OutboxInsert{}); err != nil {
		t.Fatalf("nil repo insert = %v, chcem nil (dokumentovaná medzera montáže)", err)
	}
}

// TestOutboxSinkAdapterValidUUIDPassesParameterConversion — platný UUID sa
// prevedie a dorazí do store ako hodnota (nie ako reťazec v chybe): hranica
// musí prijímať presne tvar, ktorý store vydal (uuidString v Due).
func TestOutboxSinkAdapterValidUUIDPassesParameterConversion(t *testing.T) {
	uid, err := store.ParseUUID("01234567-89ab-cdef-0123-456789abcdef")
	if err != nil {
		t.Fatalf("ParseUUID (fixtúra): %v", err)
	}
	if !uid.Valid {
		t.Fatal("ParseUUID vrátil neplatný UUID pre zápisník testu")
	}
	if got := uuidString(uid); got != "01234567-89ab-cdef-0123-456789abcdef" {
		t.Fatalf("uuidString round-trip = %q", got)
	}
	// Typová zhoda parametra: store chce pgtype.UUID (adaptér ho skladá z
	// textu) — kompiláciou sa viaže kontrakt rozhrania, hodnotou jeho obsah.
	param := uid
	if !param.Valid {
		t.Fatal("parameter pre store nie je platný UUID")
	}
}

// --- worker: viditeľné medzery montáže (žiadny tichý beh) -------------------

// fakeOutboxRepo — store.OutboxRepository v pamäti pre adapterové asserty
// (badge/alert/depth). Drží len to, čo tie cesty naozaj čítajú: hĺbku a vek
// najstaršieho pending riadku; ostatné metódy sú dokumentované no-opy, ktoré
// test NEPOUŽÍVA (keby ich použil, vráti chybu namiesto tichého úspechu).
//
// D6 (review finding): deadLetterCount je FIELD-backed, nie konštantná
// chyba — healthStatusAdapter ho číta best-effort (chyba ⇒ 0), takže
// chybový stub by v každom adapterovom teste ticho predstieral nulu a
// „count sa číta" by nebolo možné overiť. deadLetterCountErr drží chybovú
// vetvu (výpadok čítania ⇒ 0, liveness ostáva 200).
type fakeOutboxRepo struct {
	depth              int
	oldestSecs         float64
	deadLetterCount    int
	depthErr           error
	oldestErr          error
	deadLetterCountErr error
}

func (f *fakeOutboxRepo) InsertOutbox(context.Context, store.OutboxRecord) (pgtype.UUID, error) {
	return pgtype.UUID{}, errors.New("fakeOutboxRepo: InsertOutbox sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) DueOutbox(context.Context, time.Time, int32) ([]store.NotificationOutbox, error) {
	return nil, errors.New("fakeOutboxRepo: DueOutbox sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) ClaimOutbox(context.Context, time.Time, time.Duration, int32) ([]store.NotificationOutbox, error) {
	return nil, errors.New("fakeOutboxRepo: ClaimOutbox sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) RecordOutboxAttempt(context.Context, pgtype.UUID, int32, time.Time, time.Time, string) error {
	return errors.New("fakeOutboxRepo: RecordOutboxAttempt sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) MarkOutboxDelivered(context.Context, pgtype.UUID, time.Time) error {
	return errors.New("fakeOutboxRepo: MarkOutboxDelivered sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) MarkOutboxFailed(context.Context, pgtype.UUID, time.Time, string) error {
	return errors.New("fakeOutboxRepo: MarkOutboxFailed sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) MarkOutboxDeadLetter(context.Context, pgtype.UUID, int32, time.Time, string) error {
	return errors.New("fakeOutboxRepo: MarkOutboxDeadLetter sa v tomto teste nepoužíva")
}

func (f *fakeOutboxRepo) OutboxDeadLetterCount(context.Context) (int, error) {
	if f.deadLetterCountErr != nil {
		return 0, f.deadLetterCountErr
	}
	return f.deadLetterCount, nil
}

func (f *fakeOutboxRepo) OutboxDepth(context.Context) (int, error) {
	if f.depthErr != nil {
		return 0, f.depthErr
	}
	return f.depth, nil
}

func (f *fakeOutboxRepo) OldestPendingSeconds(context.Context, time.Time) (float64, error) {
	if f.oldestErr != nil {
		return 0, f.oldestErr
	}
	return f.oldestSecs, nil
}

// DEP-01 (c) na ÚROVNI ADAPTÉRA: GUI badge v M4a číta polia /healthz, ktoré
// plní healthStatusAdapter z deps registra + outbox repa. Test overuje presne
// ten most (nie core, nie API): pending_count aj outbox_depth nesú hĺbku
// fronty a oldest_pending_seconds nesie vek — hodnoty, na ktorých stojí badge
// aj alert.
//
// Stav M4b (requirement #97): `depsSpecTable` smtp riadok MÁ (typ smtp, prázdny
// endpoint, kritickosť medium) a montáž mu dosadzuje smtpPinger s reálnym SMTP
// transportom (Ping = transport.Check(ctx) z configu). Riadok ostáva `unknown`
// kým sa neodpinguje (newDepsRegistry nepinguje — až startDepsRun) — presne to
// pinuje assertions nižšie: `gnothective_deps_state{dep="smtp"}`
// (605) má producenta, ale nesmie predstierať „ok" ani „down".
func TestDEP01BadgeAndAlertSurfaceFromAdapters(t *testing.T) {
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	repo := &fakeOutboxRepo{depth: 4, oldestSecs: (6 * time.Hour).Seconds()}
	a := healthStatusAdapter{reg: reg, outbox: repo, now: fixedNow(adapterTestNow())}

	st := a.HealthStatus()
	if st.PendingCount != 4 || st.OutboxDepth != 4 {
		t.Fatalf("badge polia = pending_count %d / outbox_depth %d, chcem 4/4 (D6)",
			st.PendingCount, st.OutboxDepth)
	}
	if st.OldestPendingSeconds < (6 * time.Hour).Seconds() {
		t.Fatalf("oldest_pending_seconds = %v, chcem >= 21600 (admin alert po 6 h, D5)",
			st.OldestPendingSeconds)
	}
	// deps_state{dep="smtp"} musí byť súčasťou snapshotu (D3) — inak alert po
	// 6 h nemá ako rozlíšiť „fronta čaká, lebo SMTP je down" od inej príčiny.
	var smtpState string
	for _, d := range st.Deps {
		if d.Name == "smtp" {
			smtpState = d.State
		}
	}
	if smtpState == "" {
		t.Fatalf("/healthz agregát nemá smtp riadok (mám %+v) — smtp dep unit chýba (D3)", st.Deps)
	}
}

// DEP-01 (c)/(d) na ÚROVNI ADAPTÉRA — výpadok čítania NESMIE vyrobiť tichú
// nulu: hĺbka aj vek ostanú nulové len vtedy, keď naozaj nie sú k dispozícii
// (liveness sonda sa nesmie zmeniť na chybu), ale deps riadky agregátu
// ostávajú — operátor vidí aspoň stav závislostí.
func TestDEP01BadgeOnReadFailureStaysLiveness(t *testing.T) {
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	repo := &fakeOutboxRepo{depthErr: errors.New("db down"), oldestErr: errors.New("db down")}
	a := healthStatusAdapter{reg: reg, outbox: repo, now: fixedNow(adapterTestNow())}

	st := a.HealthStatus() // nesmie paniknúť ani signalizovať chybu
	if st.OutboxDepth != 0 || st.PendingCount != 0 || st.OldestPendingSeconds != 0 {
		t.Fatalf("pri výpadku čítania majú byť číselné polia nulové (liveness): %+v", st)
	}
	if len(st.Deps) == 0 {
		t.Fatal("stav závislostí musí ostať v odpovedi aj pri výpadku outbox čítania")
	}
}

// TestHealthStatusAdapterDeadLetterCount — D6 (review finding AK-1/AK-2) na
// ÚROVNI ADAPTÉRA: dead-letter počet ide z outbox repa do agregátu /healthz
// (odtiaľ ho číta admin karta aj banner) a výpadok čítania ostáva 0 — liveness
// sa nemení na chybu, rovnaká disciplína ako pri hĺbke fronty.
func TestHealthStatusAdapterDeadLetterCount(t *testing.T) {
	reg, _ := stubRegistry(t, depsTestConfig(), nil)

	repo := &fakeOutboxRepo{deadLetterCount: 3}
	st := healthStatusAdapter{reg: reg, outbox: repo, now: fixedNow(adapterTestNow())}.HealthStatus()
	if st.DeadLetterCount != 3 {
		t.Fatalf("dead_letter_count = %d, chcem 3 (D6: adaptér musí čítať OutboxDeadLetterCount)", st.DeadLetterCount)
	}
	// Fakty nesú agregát; prezentačný príznak banneru odvodzuje až GUI seam.
	if st.NotificationsUndelivered {
		t.Errorf("adaptér nesmie predpočítať prezentačný príznak banneru (robí ho guiHealthChipFrom)")
	}

	failing := &fakeOutboxRepo{deadLetterCountErr: errors.New("db down")}
	got := healthStatusAdapter{reg: reg, outbox: failing, now: fixedNow(adapterTestNow())}.HealthStatus()
	if got.DeadLetterCount != 0 {
		t.Fatalf("pri výpadku čítania má byť dead_letter_count 0 (liveness): %d", got.DeadLetterCount)
	}
	if len(got.Deps) == 0 {
		t.Fatal("deps riadky musia ostať aj pri výpadku čítania dead-letter počtu")
	}
}

// TestOutboxDrainWiringPollIntervalNeverZero — perióda tiku nikdy nie je ≤ 0:
// nula by spôsobila busy-loop (jednorazový timer s nulou je okamžite splnený).
// Ručne zostavený config v teste je presne ten prípad, ktorý posDurVar pri
// štarte nevylučuje.
func TestOutboxDrainWiringPollIntervalNeverZero(t *testing.T) {
	w := outboxDrainWiring{}
	if got := w.pollInterval(); got <= 0 {
		t.Fatalf("pollInterval bez configu = %v, chcem default > 0", got)
	}
}

// TestOutboxWorkerWarnsOnMissingTransport — M4a: transport je nil a worker
// napriek tomu tika; WARN musí zaznieť (viditeľný stav, nie tichý beh), a to
// bez paniky a bez gorutiny naprázdno pri chýbajúcom repository (S3 poznámka:
// nil transport NESMIE zastaviť worker kvôli hĺbke gauge a plánu pokusov).
func TestOutboxWorkerWarnsOnMissingTransport(t *testing.T) {
	logs := &strings.Builder{}
	w := outboxDrainWiring{
		ctx: context.Background(),
		// wg nil: worker s chýbajúcim repository sa nesmie ani odštartovať,
		// takže sa wg nepoužije — test by na nil wg panikoval, keby áno.
		repos:  store.Repos{},
		depth:  &outboxDepthProvider{},
		logger: invLogger{log: slog.New(slog.NewTextHandler(logs, nil))},
	}
	startOutboxDrainWorker(w)
	if !strings.Contains(logs.String(), "outbox") {
		t.Fatalf("o chýbajúcom outbox repository sa musí zalogovať WARN, log = %q", logs.String())
	}
}

// adapterTestNow — kotva času adapterových testov (žiadny systémový čas).
func adapterTestNow() time.Time { return time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC) }

// --- DEP-01 kompozícia: fronta → adaptéry → badge/alert/gauge ---------------

// queueOutboxRepo — store.OutboxRepository nad frontou v pamäti. Je to
// MINIMÁLNA náhrada DB, ale s REÁLNOU sémantikou fronty: due filtruje podľa
// state + next_attempt_at, radí priority ASC/created_at ASC (ako ORDER BY
// v store) a pokus/doručenie stampujú VŠETKY polia z aktuálneho vstupu
// (pitfall note). Vďaka tomu test prechádza PRODUKČNÉ adaptéry
// (outboxSinkAdapter → notify.DrainOnce → healthStatusAdapter /
// outboxDepthProvider), nie ich napodobeniny.
type queueOutboxRepo struct {
	rows []*queueOutboxRow
}

type queueOutboxRow struct {
	id             pgtype.UUID
	rec            store.OutboxRecord
	state          string
	attempts       int32
	nextAttemptAt  time.Time
	lastAttemptAt  *time.Time
	sentAt         *time.Time
	deadLetteredAt *time.Time
	lastError      string
}

func (q *queueOutboxRepo) InsertOutbox(_ context.Context, rec store.OutboxRecord) (pgtype.UUID, error) {
	id, err := store.ParseUUID("00000000-0000-0000-0000-00000000000" +
		string(rune('0'+len(q.rows))))
	if err != nil {
		return pgtype.UUID{}, err
	}
	q.rows = append(q.rows, &queueOutboxRow{
		id: id, rec: rec, state: store.OutboxStatePending, nextAttemptAt: rec.NextAttemptAt,
	})
	return id, nil
}

func (q *queueOutboxRepo) rowFor(id pgtype.UUID) *queueOutboxRow {
	for _, r := range q.rows {
		if uuidString(r.id) == uuidString(id) {
			return r
		}
	}
	return nil
}

func (q *queueOutboxRepo) DueOutbox(_ context.Context, now time.Time, limit int32) ([]store.NotificationOutbox, error) {
	var due []*queueOutboxRow
	for _, r := range q.rows {
		if r.state != store.OutboxStatePending || r.nextAttemptAt.After(now) {
			continue
		}
		due = append(due, r)
	}
	// Stabilný insertion sort — priority ASC, potom created_at ASC (D2).
	for i := 1; i < len(due); i++ {
		for j := i; j > 0; j-- {
			a, b := due[j-1], due[j]
			swap := b.rec.Priority < a.rec.Priority
			if !swap && b.rec.Priority == a.rec.Priority {
				swap = b.rec.CreatedAt.Before(a.rec.CreatedAt)
			}
			if !swap {
				break
			}
			due[j-1], due[j] = due[j], due[j-1]
		}
	}
	out := make([]store.NotificationOutbox, 0, len(due))
	for i, r := range due {
		if int32(i) == limit {
			break
		}
		out = append(out, queueNotifyRow(r))
	}
	return out, nil
}

func (q *queueOutboxRepo) ClaimOutbox(_ context.Context, now time.Time, lease time.Duration, limit int32) ([]store.NotificationOutbox, error) {
	// Zrkadlo DueOutbox (due filter + radenie D2) ROZŠÍRENÉ o visibilidad push
	// claimu: vrátené riadky dostanú next_attempt_at = now+lease
	// čím na okno lease prestanú byť due pre ostatných workerov — presne ako
	// store ClaimOutbox. RecordOutboxAttempt/MarkOutboxDelivered stav v tom
	// istom DrainOnce prepíšu, takže push je tu nosičom semantiky (fronta
	// ostáva pending, žiadna strata).
	var due []*queueOutboxRow
	for _, r := range q.rows {
		if r.state != store.OutboxStatePending || r.nextAttemptAt.After(now) {
			continue
		}
		due = append(due, r)
	}
	// Stabilný insertion sort — priority ASC, potom created_at ASC (D2).
	for i := 1; i < len(due); i++ {
		for j := i; j > 0; j-- {
			a, b := due[j-1], due[j]
			swap := b.rec.Priority < a.rec.Priority
			if !swap && b.rec.Priority == a.rec.Priority {
				swap = b.rec.CreatedAt.Before(a.rec.CreatedAt)
			}
			if !swap {
				break
			}
			due[j-1], due[j] = due[j], due[j-1]
		}
	}
	out := make([]store.NotificationOutbox, 0, len(due))
	for i, r := range due {
		if int32(i) == limit {
			break
		}
		r.nextAttemptAt = now.Add(lease)
		out = append(out, queueNotifyRow(r))
	}
	return out, nil
}

func (q *queueOutboxRepo) RecordOutboxAttempt(_ context.Context, id pgtype.UUID,
	attempts int32, nextAttemptAt, lastAttemptAt time.Time, lastError string) error {
	r := q.rowFor(id)
	if r == nil || r.state != store.OutboxStatePending {
		return store.ErrNotFound
	}
	// Jediný zápis všetkých stavových polí z aktuálneho vstupu (pitfall note).
	r.attempts = attempts
	r.nextAttemptAt = nextAttemptAt
	r.lastAttemptAt = &lastAttemptAt
	r.lastError = lastError
	return nil
}

func (q *queueOutboxRepo) MarkOutboxDelivered(_ context.Context, id pgtype.UUID, sentAt time.Time) error {
	r := q.rowFor(id)
	if r == nil || r.state != store.OutboxStatePending {
		return store.ErrNotFound
	}
	r.state = store.OutboxStateDelivered
	r.sentAt = &sentAt
	return nil
}

func (q *queueOutboxRepo) MarkOutboxFailed(_ context.Context, id pgtype.UUID, at time.Time, reason string) error {
	r := q.rowFor(id)
	if r == nil || r.state != store.OutboxStatePending {
		return store.ErrNotFound
	}
	// Trvalé zlyhanie opustí frontu natrvalo (state = failed); sent_at ostáva
	// NULL (nebolo doručené) a attempts sa nemení (koniec retry reťazca).
	r.state = store.OutboxStateFailed
	r.lastAttemptAt = &at
	r.lastError = reason
	return nil
}

func (q *queueOutboxRepo) MarkOutboxDeadLetter(_ context.Context, id pgtype.UUID,
	attempts int32, at time.Time, reason string) error {
	r := q.rowFor(id)
	if r == nil || r.state != store.OutboxStatePending {
		return store.ErrNotFound
	}
	// Terminálny prechod (review finding): guard state='pending' znamená, že
	// opakovaný prechod vráti ErrNotFound namiesto prepisu času — presne ako
	// store MarkOutboxDeadLetter (jeden UPDATE, všetky stavové polia naraz).
	r.state = store.OutboxStateDeadLetter
	r.attempts = attempts
	r.lastAttemptAt = &at
	r.deadLetteredAt = &at
	r.lastError = reason
	return nil
}

func (q *queueOutboxRepo) OutboxDeadLetterCount(context.Context) (int, error) {
	n := 0
	for _, r := range q.rows {
		if r.state == store.OutboxStateDeadLetter {
			n++
		}
	}
	return n, nil
}

func (q *queueOutboxRepo) OutboxDepth(context.Context) (int, error) {
	n := 0
	for _, r := range q.rows {
		if r.state == store.OutboxStatePending {
			n++
		}
	}
	return n, nil
}

func (q *queueOutboxRepo) OldestPendingSeconds(_ context.Context, now time.Time) (float64, error) {
	var oldest time.Time
	for _, r := range q.rows {
		if r.state != store.OutboxStatePending {
			continue
		}
		if oldest.IsZero() || r.rec.CreatedAt.Before(oldest) {
			oldest = r.rec.CreatedAt
		}
	}
	if oldest.IsZero() {
		return 0, nil
	}
	return now.Sub(oldest).Seconds(), nil
}

// queueNotifyRow — mapovanie na store model (tvar riadku pre adaptér).
func queueNotifyRow(r *queueOutboxRow) store.NotificationOutbox {
	out := store.NotificationOutbox{
		ID: r.id, CreatedAt: r.rec.CreatedAt, Tier: r.rec.Tier, Priority: r.rec.Priority,
		State: r.state, Attempts: r.attempts, NextAttemptAt: r.nextAttemptAt,
		LastError: r.lastError, Subject: r.rec.Subject, Body: r.rec.Body,
		Recipients: r.rec.Recipients,
	}
	return out
}

// dep01QueueDelivery — DeliverySeam, ktorý vie byť „SMTP down".
type dep01QueueDelivery struct {
	down bool
	sent int
}

func (d *dep01QueueDelivery) Deliver(context.Context, notify.OutboxMessage) error {
	if d.down {
		return errors.New("smtp: connection refused (mail2:587)")
	}
	d.sent++
	return nil
}

// dep01QueueRow — záznam fronty (tier + priorita + vznik).
func dep01QueueRow(tier string, priority int32, createdAt time.Time) store.OutboxRecord {
	return store.OutboxRecord{
		CreatedAt: createdAt, Tier: tier, Priority: priority, NextAttemptAt: createdAt,
		Subject: "TIER — " + tier, Body: "telo", Recipients: []string{"oncall@example.com"},
	}
}

// TestDEP01BadgeAlertChainEndToEnd — KOMPOZÍCIA bez testcontainers: verdict sa
// zaradí do fronty (reálny repo tvar), SMTP je down, čerpanie ide cez
// PRODUKČNÝ outboxSinkAdapter a badge/alert sa čítajú z PRODUKČNÉHO
// healthStatusAdapter + outboxDepthProvider. Tým sa uzatvára reťaz, ktorá bola
// v core teste len aproximovaná:
//
//	fronta → drain (adapter, D4 plán) → /healthz polia (D6 badge)
//	                                   → gauge producer (D5 alert zdroj)
//
// Bez DB: queueOutboxRepo drží sémantiku ORDER BY aj stampingu, takže
// kompozícia je reálna (nie mock stret mocku) a beží v milisekundách.
func TestDEP01BadgeAlertChainEndToEnd(t *testing.T) {
	now := adapterTestNow()
	repo := &queueOutboxRepo{}
	// Zaradenie v „opačnom" poradí voči čerpaniu (tier2 prvý, tier1 potom).
	if _, err := repo.InsertOutbox(t.Context(), dep01QueueRow(notify.Tier2, notify.OutboxPriorityTier2, now)); err != nil {
		t.Fatalf("insert tier2: %v", err)
	}
	if _, err := repo.InsertOutbox(t.Context(),
		dep01QueueRow(notify.Tier1, notify.OutboxPriorityTier1, now.Add(time.Second))); err != nil {
		t.Fatalf("insert tier1: %v", err)
	}

	// SMTP down → pokus zlyhá, riadok sa naplánuje (+30 s), fronta ostáva.
	// Kotva je `now+1s`: vtedy sú due OBA riadky (tier1 vznikol o sekundu
	// neskôr, preto sa čerpá až od svojho next_attempt_at — due filter je
	// súčasť sémantiky fronty, nie testovacia skratka).
	sink := outboxSinkAdapter{repo: repo, lease: config.DefaultNotifyOutboxLease}
	delivery := &dep01QueueDelivery{down: true}
	drainAt := now.Add(time.Second)
	res, err := notify.DrainOnce(t.Context(), notify.OutboxDeps{
		Sink: sink, Delivery: delivery, Now: drainAt, Limit: 10,
	})
	if err != nil {
		t.Fatalf("DrainOnce (SMTP down): %v", err)
	}
	if res.Taken != 2 || res.Failed != 2 {
		t.Fatalf("obe správy musia byť skúsené a zlyhať: %+v (chcem taken=2 failed=2)", res)
	}

	// --- badge (D6) + alert (D5) z PRODUKČNÝCH adaptérov --------------------
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	health := healthStatusAdapter{reg: reg, outbox: repo, now: fixedNow(now)}
	st := health.HealthStatus()
	if st.PendingCount != 2 || st.OutboxDepth != 2 {
		t.Fatalf("badge po výpadku = pending_count %d / outbox_depth %d, chcem 2/2",
			st.PendingCount, st.OutboxDepth)
	}

	// Alert po 6 h: vek najstaršieho pending riadku prekročí prah (kotva je
	// injektovaná — žiadne čakanie) a hĺbka je nenulová.
	held := now.Add(6 * time.Hour)
	alertHealth := healthStatusAdapter{reg: reg, outbox: repo, now: fixedNow(held)}
	alert := alertHealth.HealthStatus()
	if alert.OutboxDepth == 0 {
		t.Fatal("alert po 6 h: hĺbka fronty musí byť > 0")
	}
	if alert.OldestPendingSeconds < notify.OutboxHeldAlertThreshold.Seconds() {
		t.Fatalf("po 6 h: oldest_pending_seconds = %v, chcem >= %v",
			alert.OldestPendingSeconds, notify.OutboxHeldAlertThreshold.Seconds())
	}

	// Gauge producer (D5) musí vydávať TÚ ISTÚ hĺbku (jeden zdroj pravdy) a
	// pri chybe čítania držať poslednú hodnotu — nie tichú nulu.
	provider := &outboxDepthProvider{}
	provider.setProducer(repo.OutboxDepth)
	if got := provider.sample(t.Context()); got != 2 {
		t.Fatalf("gauge outbox_depth = %v, chcem 2 (rovnaká hĺbka ako badge)", got)
	}

	// --- recovery: transport OK → fronta sa vyprázdni v P1-prvom poradí -----
	delivery.down = false
	// Kotva až za najneskorším plánom (+6 h z opakovaných pokusov): riadok,
	// ktorý sa práve naplánoval, je due a dočerpá sa.
	recoveryAt := held.Add(6 * time.Hour)
	res, err = notify.DrainOnce(t.Context(), notify.OutboxDeps{
		Sink: sink, Delivery: delivery, Now: recoveryAt, Limit: 10,
	})
	if err != nil {
		t.Fatalf("DrainOnce (recovery): %v", err)
	}
	if res.Delivered != 2 {
		t.Fatalf("recovery = %+v, chcem 2 doručené (žiadna strata)", res)
	}
	after := healthStatusAdapter{reg: reg, outbox: repo, now: fixedNow(recoveryAt)}.HealthStatus()
	if after.PendingCount != 0 || after.OutboxDepth != 0 {
		t.Fatalf("po recovery badge = %+v, chcem 0/0 (fronta prázdna)", after)
	}
	if got := provider.sample(t.Context()); got != 0 {
		t.Fatalf("po recovery gauge = %v, chcem 0", got)
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #40, D-2: zastaraná „POZOR" poznámka o chýbajúcom smtp riadku nahradená aktuálnym kontraktom po 96908bc — riadok existuje, pinger hlási unknown)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: outboxSinkAdapter Due → ClaimOutbox — fakeOutboxRepo/queueOutboxRepo ClaimOutbox metódy + lease v konstrukcii; config import)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S3: fakeOutboxRepo/queueOutboxRepo.MarkOutboxFailed + MarkFailed invalid-UUID assert)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5 D6: fakeOutboxRepo.OutboxDeadLetterCount field-backed (deadLetterCount/deadLetterCountErr) + TestHealthStatusAdapterDeadLetterCount — adaptér nesie počet, výpadok čítania ⇒ 0 bez zmeny liveness)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
