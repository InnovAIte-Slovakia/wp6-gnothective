// Manažer stavového stroja requirement (Step 4) poháňaný REÁLNYMI pgx
// repository cez most InvestigationBridge proti skutočnému Postgresu.
//
// Na rozdiel od repo_crud_test.go (CRUD round-tripy samotných repository)
// a core/investigate/manager_test.go (falošné in-memory úložisko) tento súbor
// overuje celú integráciu: Manager → most → Postgres. Testuje to, čo vedia
// overiť len dokopy (stavový stroj + perzistencia): 9-stavovú maticu v stĺpcoch
// investigation, monotónnosť seq v investigation_event, CHECK obmedzenia na
// neprípustných hodnotách, crash-safe resume po „reštarte" (Recover derivovalo
// pokračovanie len z eventov) a round-trip retry payloadu (jsonb + timestamptz
// presnosť).
//
// Inštancie sa nedajú poháňať synchronne (processDue je neexportovaný), preto
// beží cez Run() s okamžitým prvým tickom + polling, potom cancel (store_test
// nesmie importovať core fns). -race: každá bežiaca inštancia je pred ďalšou
// plne spojená (join), takže nad poolom nikdy nebežia dve naraz (výnimka —
// „mŕtvy" pracovník v TestInvestigateBridgeKillSafeResume beží realitu kill -9:
// gorutína zostane parkovať v select{}, žiadna DB aktivita, nesúperi o pool).
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- faky seam-ov (bežia nad skutočným Postgresom, nie nad in-memory) ---

// invClock — kontrolovateľné „now": mutex-guardované kvôli -race, keďže Manager
// číta now z bežiacej Run() gorutiny, zatiaľ čo test medzi session posúva hodiny.
type invClock struct {
	mu sync.Mutex
	at time.Time
}

func newInvClock() *invClock { return &invClock{at: testTime(0)} }

func (c *invClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *invClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// countingExecutor — Executor seam s chybami per „číslo behu" (run-count ==
// počet claimov == číslo retry, lebo requeue inkrementuje attempt).
type countingExecutor struct {
	mu   sync.Mutex
	n    int
	errs map[int]error // run číslo (1-based) → chyba; chýbajúce = úspech
}

func (e *countingExecutor) Run(_ context.Context, _ investigate.ExecutionInput) investigate.ExecutionOutcome {
	e.mu.Lock()
	e.n++
	err := e.errs[e.n]
	e.mu.Unlock()
	return investigate.ExecutionOutcome{Err: err}
}

func (e *countingExecutor) runs() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n
}

// blockedExecutor — Executor zaseknutý uprostred behu (realita kill -9 while
// running): stav už prešiel na investigating, beh už nikdy neskončí.
type blockedExecutor struct{ started chan struct{} }

func (e *blockedExecutor) Run(_ context.Context, _ investigate.ExecutionInput) investigate.ExecutionOutcome {
	close(e.started) // signalizuje, že beh začal (DB už = investigating)
	select {}        // zaseknutý navždy = mŕtvy proces
}

// errClassifier — StallClassifier: konkrétna chyba → reason, inak neuznaná.
type errClassifier struct {
	target error
	reason investigate.StallReason
}

func (c errClassifier) Classify(err error) (investigate.StallReason, bool) {
	if err != nil && errors.Is(err, c.target) {
		return c.reason, true
	}
	return "", false
}

// invTLog — Logger prepisujúci WARN/ERROR do t.Logf (ladenie padov).
type invTLog struct{ t *testing.T }

func (l invTLog) Info(string, map[string]any)         {}
func (l invTLog) Warn(msg string, kv map[string]any)  { l.t.Logf("[WARN] %s %v", msg, kv) }
func (l invTLog) Error(msg string, kv map[string]any) { l.t.Logf("[ERROR] %s %v", msg, kv) }

// --- montáž ---

// invManager — zloží Managera nad pool/tx s veľkým intervalom (iba okamžitý
// prvý tick; cancel ukončí) a t-loggingom.
func invManager(t *testing.T, db store.DB, clock *invClock, rng *rand.Rand, exec investigate.Executor, cls investigate.StallClassifier) *investigate.Manager {
	return invManagerOpts(t, db, clock, rng, exec, cls, time.Hour, nil)
}

// invManagerFast — Manager s krátkym tickom a sériovým defaultom
// (MaxConcurrent=1, review finding AK-2): jeden tick = najviac jeden claim, takže
// viacnásobný claim vyžaduje viac tickov. Používajú ho testy, ktoré potrebujú
// vyprázdniť frontu bez zmeny poradia (executor entry order = claim order).
func invManagerFast(t *testing.T, db store.DB, clock *invClock, rng *rand.Rand, exec investigate.Executor, cls investigate.StallClassifier) *investigate.Manager {
	return invManagerOpts(t, db, clock, rng, exec, cls, 5*time.Millisecond, nil)
}

// invManagerOpts — spoločná konštrukcia Managera pre integračné testy
// (ticker interval + voliteľný MaxConcurrent seam).
func invManagerOpts(t *testing.T, db store.DB, clock *invClock, rng *rand.Rand, exec investigate.Executor, cls investigate.StallClassifier, ticker time.Duration, maxConcurrent func() int) *investigate.Manager {
	return investigate.NewManager(investigate.Options{
		Investigations:  store.NewInvestigationBridge(db),
		Events:          store.NewInvestigationBridge(db),
		Executor:        exec,
		StallClassifier: cls,
		Now:             clock.now,
		Jitter:          rng.Float64,
		TickerInterval:  ticker,
		MaxConcurrent:   maxConcurrent,
		Logger:          invTLog{t: t},
	})
}

func makeCluster(t *testing.T, db store.DB) pgtype.UUID {
	t.Helper()
	cluster := store.NewID()
	if err := store.NewRepos(db).Clusters.Create(context.Background(), store.ProblemCluster{
		ID: cluster, Category: "network", CreatedAt: testTime(0), UpdatedAt: testTime(0),
		SharedAnchors: []byte(`[{"type":"host","value":"gw-1"}]`),
	}); err != nil {
		t.Fatalf("create cluster: %v", err)
	}
	t.Cleanup(func() {
		// autocommit pool → riadky sa NEVrAtia rollbackom, preto explicitne
		// vyčistiť investigáciu (cascade = eventy) AJ klaster; inak by uniknuté
		// problem_cluster riadky kontaminovali TestClustersAndMembersCRUD („got 5,
		// want 2": moja runa + jeho 2). problem_cluster má ON DELETE RESTRICT, tak
		// najprv deti, až potom rodiča.
		if _, err := db.Exec(context.Background(), "DELETE FROM investigation WHERE problem_cluster_id = $1", cluster); err != nil {
			t.Errorf("cleanup delete investigation: %v", err)
		}
		if _, err := db.Exec(context.Background(), "DELETE FROM problem_cluster WHERE id = $1", cluster); err != nil {
			t.Errorf("cleanup delete cluster: %v", err)
		}
	})
	return cluster
}

// probeInv — aktuálny stav investigácie klastra (pool, autocommit).
func probeInv(t *testing.T, db store.DB, cluster pgtype.UUID) []store.Investigation {
	t.Helper()
	rows, err := store.NewRepos(db).Investigations.ListByCluster(context.Background(), cluster, 10)
	if err != nil {
		t.Fatalf("probe list by cluster: %v", err)
	}
	return rows
}

// listEvents — všetky eventy investigácie klastra (seq ORDER BY zachovaný).
func listEvents(t *testing.T, db store.DB, cluster pgtype.UUID) []store.InvestigationEvent {
	t.Helper()
	rows := probeInv(t, db, cluster)
	if len(rows) != 1 {
		t.Fatalf("očakávaná 1 investigácia pre klaster, nájdených %d", len(rows))
	}
	evs, err := store.NewRepos(db).InvEvents.ListAfter(context.Background(), rows[0].ID, -1, 1<<20)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	return evs
}

// runAndAwait — spustí m.Run (okamžitý prvý tick) v gorutíne, čaká kým `pred`
// neplatí (alebo timeout), potom cancel a SPOJÍ gorutínu (žiadny únik).
func runAndAwait(t *testing.T, m *investigate.Manager, db store.DB, cluster pgtype.UUID, pred func(store.Investigation) bool, timeout time.Duration, reason string) store.Investigation {
	t.Helper()
	var last store.Investigation
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	// JEDEN defer: LIFO-ordering = cancel() najprv, až potom join na done
	// (inak by join čakal na gorutínu, ktorú cancel ešte neodblokoval).
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(timeout)
	for {
		rows := probeInv(t, db, cluster)
		if len(rows) > 0 {
			last = rows[0]
			if pred(rows[0]) {
				return rows[0]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: timeout; rows=%d lastState=%s", reason, len(rows), last.State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func seqs(evs []store.InvestigationEvent) []int64 {
	out := make([]int64, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

// assertContiguousSeq — monotónne rastúce o 1, bez dier a duplikátov (nebolo by
// možné prekročiť unique index (investigation_id,seq)). Začiatočná hodnota NIE
// je fixná: reálny store vracia LastSeq=-1 pre prázdnu investigáciu, takže
// manager appends seq=LastSeq+1 = 0,1,2,… (in-memory fake v core testoch vracia
// 0 → tam začína na 1). Overujeme preto rast, nie konkrétny začiatok.
func assertContiguousSeq(t *testing.T, evs []store.InvestigationEvent) {
	t.Helper()
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq != evs[i-1].Seq+1 {
			t.Fatalf("seq nie je rastúce o 1 (monotónne bez dier): %v", seqs(evs))
		}
	}
}

// countTransitions — počet state_transition eventov, ktorých payload má daný reason.
func countTransitions(evs []store.InvestigationEvent, reason string) int {
	n := 0
	for _, e := range evs {
		if e.Type != investigate.EventTypeStateTransition {
			continue
		}
		p, err := investigate.UnmarshalTransitionPayload(e.Payload)
		if err != nil {
			continue
		}
		if p.Reason == reason {
			n++
		}
	}
	return n
}

// jsonEqual — porovnanie dekódovaných JSON (jsonb môže zredukovať medzery).
func jsonEqual(a, b []byte) bool {
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &y); err != nil {
		return false
	}
	xs, _ := json.Marshal(x)
	ys, _ := json.Marshal(y)
	return string(xs) == string(ys)
}

// === 3a: happy path → closed: stĺpce, monotónnosť seq, žiadny retry ===

func TestInvestigateBridgeLifecycleSuccess(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	clock := newInvClock()
	ctx := context.Background()
	m := invManager(t, db, clock, rand.New(rand.NewSource(1)), &countingExecutor{}, errClassifier{})

	created, err := m.Trigger(ctx, cluster.String())
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	final := runAndAwait(t, m, db, cluster, func(r store.Investigation) bool {
		return r.State == "closed"
	}, 10*time.Second, "happy path closed")

	// ID je to isté UUID, iný formát reťazca (Trigger vracia 32-hex, read-back
	// dashed): porovnaj cez ParseUUID, nie stringovo.
	if wantID, pErr := store.ParseUUID(created.ID); pErr != nil || final.ID != wantID {
		t.Fatalf("fin ID %s, created ID %s (parse err=%v)", final.ID, created.ID, pErr)
	}
	if final.State != "closed" {
		t.Fatalf("stav=%s, chcelo sa closed", final.State)
	}
	if final.Attempt != 1 {
		t.Fatalf("attempt=%d, chcelo sa 1 (žiadny stall)", final.Attempt)
	}
	if final.StartedAt.Time.IsZero() || final.FinishedAt.Time.IsZero() {
		t.Fatalf("closed má mať started_at aj finished_at (terminal), got %v/%v", final.StartedAt, final.FinishedAt)
	}
	if final.StallReason.Valid {
		t.Fatalf("bez stallu má byť stall_reason NULL, got %q", final.StallReason.String)
	}
	evs := listEvents(t, db, cluster)
	if len(evs) == 0 {
		t.Fatalf("žiadne eventy (monitoring vyšetrovania)")
	}
	assertContiguousSeq(t, evs)
	for _, e := range evs {
		if e.Type != investigate.EventTypeStateTransition {
			t.Fatalf("event seq %d má typ %q, chcelo sa state_transition (žiadny retry)", e.Seq, e.Type)
		}
	}
	if got := countTransitions(evs, "recovery_resume"); got != 0 {
		t.Fatalf("happy path nemá recovery_resume, got %d", got)
	}
}

// === 3a: CHECK obmedzenia — neprípustný state aj stall_reason zamietne PG ===

func TestInvestigateBridgeStateCheckConstraint(t *testing.T) {
	withTxWantErr(t, "check constraint", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		c := newCluster(ctx, t, repos)
		return repos.Investigations.Create(ctx, store.Investigation{
			ID: store.NewID(), ProblemClusterID: c.ID, State: "bogus", // mimo CHECK 000005
			Attempt: 1, StartedAt: tstz(testTime(0)),
		})
	})
	withTxWantErr(t, "check constraint", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		c := newCluster(ctx, t, repos)
		return repos.Investigations.Create(ctx, store.Investigation{
			ID: store.NewID(), ProblemClusterID: c.ID, State: "queued",
			Attempt: 1, StartedAt: tstz(testTime(0)),
			StallReason: store.Text("not_a_reason"), // mimo CHECK 000005 stall_reason
		})
	})
}

// TestInvestigateBridgeReportMissingStallReasonAccepted — review finding S-M3
// migrácia 000033 rozšírila investigation_stall_reason_check o 'report_missing'.
// Riadok s týmto dôvodom MUSÍ prejsť — inak by S-M3 reklasifikácia padla na
// 23514 a investigácia by ostala ticho closed (presne incident AK-3).
// Negatívna kontrola (neplatná hodnota) ostáva v
// TestInvestigateBridgeStateCheckConstraint.
func TestInvestigateBridgeReportMissingStallReasonAccepted(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		c := newCluster(ctx, t, repos)
		id := store.NewID()
		if err := repos.Investigations.Create(ctx, store.Investigation{
			ID: id, ProblemClusterID: c.ID, State: "failed",
			Attempt: 1, StartedAt: tstz(testTime(0)),
			StallReason: store.Text(string(investigate.StallReasonReportMissing)),
		}); err != nil {
			return err
		}
		got, err := repos.Investigations.Get(ctx, id)
		if err != nil {
			return err
		}
		if !got.StallReason.Valid || got.StallReason.String != "report_missing" {
			t.Fatalf("stall_reason = %+v, chcem report_missing", got.StallReason)
		}
		return nil
	})
}

// === 3c: due-stalled requeue + retry payload jsonb round-trip (presnosť) ===

func TestInvestigateBridgeStallRequeueJsonbRoundTrip(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	clock := newInvClock()
	t0 := clock.now()
	errStall := errors.New("datasource down")
	exec := &countingExecutor{errs: map[int]error{1: errStall}} // 1. beh zlyhá → stall
	cls := errClassifier{target: errStall, reason: investigate.StallReasonDatasourceUnavailable}
	ctx := context.Background()
	m := invManager(t, db, clock, rand.New(rand.NewSource(1)), exec, cls)

	if _, err := m.Trigger(ctx, cluster.String()); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	stalled := runAndAwait(t, m, db, cluster, func(r store.Investigation) bool {
		return r.State == "stalled"
	}, 10*time.Second, "stall po chybe")
	if stalled.Attempt != 1 {
		t.Fatalf("attempt=%d, chcelo sa 1", stalled.Attempt)
	}
	if stalled.StallReason.String != string(investigate.StallReasonDatasourceUnavailable) {
		t.Fatalf("stall_reason=%q, chcelo sa datasource_unavailable", stalled.StallReason.String)
	}

	// retry payload jsonb: next_retry_at preserved EXAKTNE (jsonb reťazec, nie
	// timestamptz stĺpec — ten by orezal na mikrosekundy). Porovnaj dekódovaný
	// payload aj surový jsonb.
	evs := listEvents(t, db, cluster)
	var payload []byte
	for i := range evs {
		if evs[i].Type == investigate.EventTypeRetryScheduled {
			payload = evs[i].Payload
			break
		}
	}
	if payload == nil {
		out := make([]string, 0, len(evs))
		for _, e := range evs {
			out = append(out, e.Type)
		}
		t.Fatalf("chýba inv.retry_scheduled; typy=%v", out)
	}
	got, err := investigate.UnmarshalRetryPayload(payload)
	if err != nil {
		t.Fatalf("dekódovanie retry payloadu: %v", err)
	}
	if got.NextRetryAt.Before(t0) {
		t.Fatalf("next_retry_at=%v je pred t0=%v", got.NextRetryAt, t0)
	}
	// DelayFor(datasource_unavailable)=15min ±20%% jitter → (12min,18min).
	dur := got.NextRetryAt.Sub(t0)
	if dur < 12*time.Minute || dur > 18*time.Minute {
		t.Fatalf("next_retry_at - t0 = %v, má byť v (12min,18min) (15min±20%%)", dur)
	}
	// presný round-trip: pre-maršalovanie == uložený jsonb.
	re, err := got.Marshal()
	if err != nil {
		t.Fatalf("re-maršal retry payloadu: %v", err)
	}
	if !jsonEqual(re, payload) {
		t.Fatalf("jsonb round-trip payload sa líši:\n got=%s\nexp=%s", re, payload)
	}

	// pokročenie času za next_retry_at → requeue (attempt→2) a dotiahnutie
	clock.advance(20 * time.Minute) // > max jitter 18min
	closed := runAndAwait(t, m, db, cluster, func(r store.Investigation) bool {
		return r.State == "closed"
	}, 10*time.Second, "requeue→closed")
	if closed.Attempt != 2 {
		t.Fatalf("attempt=%d, chcelo sa 2 (requeue inkrementoval)", closed.Attempt)
	}
	if got := countTransitions(listEvents(t, db, cluster), "recovery_resume"); got != 0 {
		t.Fatalf("requeue nemá recovery_resume, got %d", got)
	}
	if exec.runs() < 2 {
		t.Fatalf("executor spustený %d×, chcelo sa ≥2 (stall + requeue)", exec.runs())
	}
	assertContiguousSeq(t, listEvents(t, db, cluster))
}

// === 3b: kill-safe resume — Recover derivuje pokračovanie len z eventov ===

func TestInvestigateBridgeKillSafeResume(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	clock := newInvClock()
	ctx := context.Background()

	// Manager #1: dotiahne po mid-investigation (state=investigating, attempt=1),
	// potom exekutor „zomrie" (kill -9). Gorutína ostane parkovať — tak sa
	// správa zastrelený proces; posledný commitnutý event (investigating) ostal.
	blocked := &blockedExecutor{started: make(chan struct{})}
	m1 := invManager(t, db, clock, rand.New(rand.NewSource(1)), blocked, errClassifier{})
	if _, err := m1.Trigger(ctx, cluster.String()); err != nil {
		t.Fatalf("m1 Trigger: %v", err)
	}
	mid := startUntil(t, m1, db, cluster, func(r store.Investigation) bool {
		return r.State == "investigating" && r.Attempt == 1
	}, 10*time.Second, "m1 mid-investigation (kill point)")
	if mid.StartedAt.Time.IsZero() {
		t.Fatalf("mid-investigation bez started_at: %+v", mid)
	}
	if len(probeInv(t, db, cluster)) != 1 {
		t.Fatalf("po m1: %d riadkov investígie, chcelo sa 1", len(probeInv(t, db, cluster)))
	}
	beforeSeq := len(listEvents(t, db, cluster)) // =2 (new→queued, queued→investigating)
	if beforeSeq != 2 {
		t.Fatalf("pred recover %d eventov, chcelo sa 2 (Trigger + claim)", beforeSeq)
	}

	// Manager #2: RESTART nad rovnakým poolom, BEZ in-memory stavu. Recover()
	// odvodi pokračovanie výlučne z eventov.
	m2 := invManager(t, db, clock, rand.New(rand.NewSource(2)), &countingExecutor{}, errClassifier{})
	if err := m2.Recover(ctx); err != nil {
		t.Fatalf("m2 Recover: %v", err)
	}
	// resume: investigating→queued + recovery_resume event.
	resumed := runAndAwait(t, m2, db, cluster, func(r store.Investigation) bool {
		return r.State == "queued"
	}, 10*time.Second, "recover resume→queued")
	if resumed.Attempt != 1 {
		t.Fatalf("resume: attempt=%d, chcelo sa 1", resumed.Attempt)
	}
	if countTransitions(listEvents(t, db, cluster), "recovery_resume") != 1 {
		t.Fatalf("Recover nepridal práve 1 recovery_resume, počet=%d", countTransitions(listEvents(t, db, cluster), "recovery_resume"))
	}

	// dotiahni do terminálu novým workerom (executor úspech).
	final := runAndAwait(t, m2, db, cluster, func(r store.Investigation) bool {
		return r.State == "closed"
	}, 10*time.Second, "recover→closed")
	if final.State != "closed" {
		t.Fatalf("po recover dotiahnuté do %s, chcelo sa closed", final.State)
	}
	if len(probeInv(t, db, cluster)) != 1 {
		t.Fatalf("po recover: %d riadok investígie, chcelo sa 1 (žiadny duplikát po reštarte)", len(probeInv(t, db, cluster)))
	}
	evs := listEvents(t, db, cluster)
	assertContiguousSeq(t, evs) // seq pokračuje 1..N cez „reštart"
	if len(evs) <= beforeSeq {
		t.Fatalf("seq po recover nepokračoval: %d ≤ %d", len(evs), beforeSeq)
	}
	if got := countTransitions(evs, "recovery_resume"); got != 1 {
		t.Fatalf("recovery_resume celkovo %d, chcelo sa 1", got)
	}
}

// --- helpers ---

// startUntil — spustí m.Run v gorutíne a vráti sa, keď `pred` platí. Gorutína
// sa NESPOJA (worker je „mŕtvy", blockedExecutor ju drží v select{} navždy
// parkovať); je inertná (žiadna ďalšia DB aktivita), takže s m2 nesúperi o pool.
func startUntil(t *testing.T, m *investigate.Manager, db store.DB, cluster pgtype.UUID, pred func(store.Investigation) bool, timeout time.Duration, reason string) store.Investigation {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = m.Run(ctx) }()
	deadline := time.Now().Add(timeout)
	for {
		rows := probeInv(t, db, cluster)
		if len(rows) > 0 && pred(rows[0]) {
			return rows[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: timeout; rows=%d", reason, len(rows))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// --- #108: atomický claim (pitfall note) ---

// cloneCoreInv — hodnotová kópia core investigácie (ako investigate.cloneInv),
// aby mutácie cez pointer (Claim nastavuje inv.State) nealiasovali medzi
// konkurentnými claimmi — race-safe pri -race.
func cloneCoreInv(inv *investigate.Investigation) *investigate.Investigation {
	if inv == nil {
		return nil
	}
	c := *inv
	return &c
}

// seedQueuedInv — vytvorí jednu queued investigáciu klastra (Trigger = Create +
// new→queued) a vráti ju. Manager beží bez Run (iba Trigger), executor inertný.
func seedQueuedInv(t *testing.T, db store.DB, cluster pgtype.UUID) *investigate.Investigation {
	t.Helper()
	m := invManager(t, db, newInvClock(), rand.New(rand.NewSource(1)), &countingExecutor{}, errClassifier{})
	created, err := m.Trigger(context.Background(), cluster.String())
	if err != nil {
		t.Fatalf("seed Trigger: %v", err)
	}
	return created
}

// faultClaimPool — pool wrapper pre append-conflict test: Begin vráti
// faultClaimTx, ktorého Exec úmyselne zlyhá na INSERT INTO investigation_event
// (simulovaná unique violation 23505 na (investigation_id, seq)); všetky ostatné
// príkazy deleguje na skutočný pgx tx. Overuje sa tým, že append-konflikt celú
// atomickú tx vráti späť (riadok neostane v investigating, AK108).
type faultClaimPool struct {
	*pgxpool.Pool
}

func (p *faultClaimPool) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &faultClaimTx{Tx: tx}, nil
}

type faultClaimTx struct {
	pgx.Tx
}

func (tx *faultClaimTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO investigation_event") {
		return pgconn.CommandTag{}, &pgconn.PgError{
			Code:           "23505",
			ConstraintName: "investigation_event_investigation_seq_key",
			Message:        "duplicate key value violates unique constraint investigation_event_investigation_seq_key",
		}
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

// TestInvestigateBridgeClaimConcurrentDoubleClaim — dva konkurentné claimy tej
// istej queued investigácie: guardovaný UPDATE ... WHERE state='queued' prepne
// práve JEDEN (persisted ownership), prehratý dostane čistý konflikt (won=false,
// nil err) — NIE 23505-hang ani zaseknutý riadok. Defense-of-depth proti
// trigger-vs-claim a multi-worker double-claim racu (job 12293).
func TestInvestigateBridgeClaimConcurrentDoubleClaim(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	ctx := context.Background()
	created := seedQueuedInv(t, db, cluster)

	bridge := store.NewInvestigationBridge(db)

	type claimResult struct {
		inv     *investigate.Investigation
		fromSeq int64
		claimed bool
		err     error
	}
	results := make(chan claimResult, 2)
	for range 2 {
		go func() {
			invCopy := cloneCoreInv(created) // Claim mutuje inv.State → klon pre gorutínu
			g, fs, won, err := bridge.Claim(ctx, invCopy, investigate.StateInvestigating, "claim")
			results <- claimResult{inv: g, fromSeq: fs, claimed: won, err: err}
		}()
	}
	r0, r1 := <-results, <-results

	// žiadna 23505 ani iná chyba: prehratý claim je čistý konflikt (clean skip).
	for i, r := range []claimResult{r0, r1} {
		if r.err != nil {
			t.Fatalf("claim[%d] error = %v, want clean conflict (nie 23505-hang)", i, r.err)
		}
	}
	// práve jeden claimus vyhrá; druhý dostane won=false (už nie je queued).
	winners := 0
	for _, r := range []claimResult{r0, r1} {
		if r.claimed {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("winners = %d, want práve 1 (guardovaný UPDATE WHERE state='queued')", winners)
	}

	// riadok končí investigating, práve jeden claim event (žiadny duplicitný seq).
	final := probeInv(t, db, cluster)
	if len(final) != 1 || final[0].State != "investigating" {
		t.Fatalf("po claim: %+v, want 1 investigating riadok", final)
	}
	evs := listEvents(t, db, cluster)
	if len(evs) != 2 {
		t.Fatalf("events = %d, want 2 (trigger new→queued + práve 1 winner claim)", len(evs))
	}
	assertContiguousSeq(t, evs)
	if got := countTransitions(evs, "claim"); got != 1 {
		t.Fatalf("claim transition count = %d, want 1 (len sa neprekrýva)", got)
	}
}

// TestInvestigateBridgeClaimAppendConflictRollsBack — injectnutý append-konflikt
// (unique violation 23505 na (investigation_id, seq)) musí vrátiť chybu a CELÚ
// atomickú tx vrátiť späť: riadok ostáva queued (NIE investigating) a claim event
// neexistuje. Priamy dôkaz AK108 — žiadna investigácia neuviazne v investigating
// po claim-failure (pôvodný bug: Update commit + Append 23505 → 20-min stuck).
func TestInvestigateBridgeClaimAppendConflictRollsBack(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	ctx := context.Background()
	created := seedQueuedInv(t, db, cluster)

	fbridge := store.NewInvestigationBridge(&faultClaimPool{Pool: db})
	_, _, _, err := fbridge.Claim(ctx, cloneCoreInv(created), investigate.StateInvestigating, "claim")
	if err == nil {
		t.Fatalf("claim mal zlyhať pri injectnutom append-konflikte (23505)")
	}
	if !strings.Contains(err.Error(), "23505") && !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("claim error = %v, want append unique-violation (23505)", err)
	}

	// riadok NIE je left in investigating — celá tx sa vrátila → stále queued.
	final := probeInv(t, db, cluster)
	if len(final) != 1 || final[0].State != "queued" {
		t.Fatalf("po failed claim: %+v, want riadok STÁLE queued (tx rolled back)", final)
	}
	// iba triggerov new→queued event (claim event sa rolloval spolu s tx).
	evs := listEvents(t, db, cluster)
	if len(evs) != 1 {
		t.Fatalf("events = %d, want 1 (claim event rolled back spolu s tx)", len(evs))
	}
}

// faultCreatePool — pool wrapper pre CreateWithEvent append-conflict test: Begin
// vráti faultCreateTx, ktorého Exec úmyselne zlyhá na INSERT INTO investigation_event
// (simulovaná append chyba 23505); INSERT investigation deleguje na skutočný pgx tx.
// Overuje sa tým, že create-with-event je CELÁ tx — pri append-chybe sa riadok
// NEvytvorí (row absent) ani event (producent-side twin #108, AK108).
type faultCreatePool struct {
	*pgxpool.Pool
}

func (p *faultCreatePool) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &faultCreateTx{Tx: tx}, nil
}

type faultCreateTx struct {
	pgx.Tx
}

func (tx *faultCreateTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO investigation_event") {
		return pgconn.CommandTag{}, &pgconn.PgError{
			Code:           "23505",
			ConstraintName: "investigation_event_investigation_seq_key",
			Message:        "duplicate key value violates unique constraint investigation_event_investigation_seq_key",
		}
	}
	return tx.Tx.Exec(ctx, sql, args...)
}

// TestInvestigateBridgeCreateWithEventAppendConflictRollsBack — injectnutý
// append-konflikt (unique violation 23505 na (investigation_id, seq)) musí vrátiť
// chybu a CELÚ atomickú tx vrátiť späť: investigácia NIE je vytvorená (row absent)
// a žiadny event neexistuje. Priamy dôkaz, že create+prvý-event padá spolu — inak
// by Create commitol riadok skôr než prvý Append a súbežný worker-tick by ho claimol
// bez udalosti (LastSeq=-1) → 23505 na (investigation, seq=1), job 12293.
func TestInvestigateBridgeCreateWithEventAppendConflictRollsBack(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	ctx := context.Background()

	bridge := store.NewInvestigationBridge(&faultCreatePool{Pool: db})
	inv := &investigate.Investigation{
		ID:        store.NewID().String(),
		ClusterID: cluster.String(),
		State:     investigate.StateQueued,
		Attempt:   1,
	}
	payload, err := investigate.TransitionPayload{From: investigate.StateNew, To: investigate.StateQueued, Attempt: 1, Reason: "trigger"}.Marshal()
	if err != nil {
		t.Fatalf("marshal transition payload: %v", err)
	}
	err = bridge.CreateWithEvent(ctx, inv, investigate.EventTypeStateTransition, payload)
	if err == nil {
		t.Fatalf("create-with-event mal zlyhať pri injectnutom append-konflikte (23505)")
	}
	if !strings.Contains(err.Error(), "23505") && !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("create-with-event error = %v, want append unique-violation (23505)", err)
	}

	// riadok NIE je vytvorený — celá tx sa vrátila (row absent, nie queued/investigating).
	var count int
	if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM investigation WHERE problem_cluster_id = $1", cluster).Scan(&count); err != nil {
		t.Fatalf("count investigations: %v", err)
	}
	if count != 0 {
		t.Fatalf("po failed create-with-event: count=%d, want 0 (celá tx rolled back)", count)
	}
	// ani prvý event neexistuje (investigation_id = inv.ID; FK by inak zlyhal).
	var evCount int
	if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM investigation_event WHERE investigation_id = $1", inv.ID).Scan(&evCount); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if evCount != 0 {
		t.Fatalf("po failed create-with-event: events=%d, want 0 (prvý event rolled back spolu s tx)", evCount)
	}
}

// --- #154/RC-D: perzistencia spotreby (models + token_cost + budget_used) ---

// usageExecutor — Executor fake s outcome per „číslo behu" (1-based, rovnaká
// semantika ako countingExecutor: run-count == claim-count). Outcome nesie
// Usage polia #154 (vrátane Err pre stall pokus).
type usageExecutor struct {
	mu    sync.Mutex
	n     int
	outcs map[int]investigate.ExecutionOutcome // chýbajúce = nulový outcome (úspech)
}

func (e *usageExecutor) Run(_ context.Context, _ investigate.ExecutionInput) investigate.ExecutionOutcome {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.n++
	return e.outcs[e.n]
}

// decodeBudgetUsed — budget_used jsonb → investigate.BudgetUsed (test asercia
// dekóduje, nezhodzuje surové bajty — jsonb môže preusporiadať kľúče).
func decodeBudgetUsed(t *testing.T, raw []byte) investigate.BudgetUsed {
	t.Helper()
	var b investigate.BudgetUsed
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatalf("budget_used jsonb %s: %v", raw, err)
	}
	return b
}

// TestInvestigateBridgeUsagePersistenceOnStallAndClose — Usage stamping end-to-end
// nad reálnym Postgresom: (1) 1. beh zlyhá s čiastkovou spotrebou → stalled
// riadok PERZISTUJE models+token_cost+budget_used (doStall vetva nesmie usage
// zahodiť); verifier_model NULL (verifikátor nebežal). (2) requeue→claim→2. beh
// s finálnou spotrebou → closed riadok = hodnoty 2. behu (prepísanie po
// dokončenom behu, posledný pokus vyhráva; Claim po ceste usage nemaže —
// toCoreRow/coreToStore round-trip).
func TestInvestigateBridgeUsagePersistenceOnStallAndClose(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	clock := newInvClock()
	errStall := errors.New("datasource down")
	exec := &usageExecutor{outcs: map[int]investigate.ExecutionOutcome{
		1: {Err: errStall, AgentModel: "glm-5.3", TokenCost: 100, BudgetUsed: investigate.BudgetUsed{ToolCalls: 1, Tokens: 100, WallClockS: 10}},
		2: {AgentModel: "glm-5.3", VerifierModel: "mimo-2.6-flash", TokenCost: 300, BudgetUsed: investigate.BudgetUsed{ToolCalls: 3, Tokens: 300, WallClockS: 30}},
	}}
	cls := errClassifier{target: errStall, reason: investigate.StallReasonDatasourceUnavailable}
	ctx := context.Background()
	m := invManager(t, db, clock, rand.New(rand.NewSource(1)), exec, cls)

	if _, err := m.Trigger(ctx, cluster.String()); err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	stalled := runAndAwait(t, m, db, cluster, func(r store.Investigation) bool {
		return r.State == "stalled"
	}, 10*time.Second, "stall s ciastkovou spotrebou")
	if !stalled.AgentModel.Valid || stalled.AgentModel.String != "glm-5.3" {
		t.Fatalf("stalled.agent_model = %q (valid=%v), want glm-5.3", stalled.AgentModel.String, stalled.AgentModel.Valid)
	}
	if stalled.VerifierModel.Valid {
		t.Fatalf("stalled.verifier_model = %q, want NULL (verifikátor nebežal)", stalled.VerifierModel.String)
	}
	if stalled.TokenCost != 100 {
		t.Fatalf("stalled.token_cost = %d, want 100 (čiastková spotreba pokusu 1)", stalled.TokenCost)
	}
	if want := (investigate.BudgetUsed{ToolCalls: 1, Tokens: 100, WallClockS: 10}); decodeBudgetUsed(t, stalled.BudgetUsed) != want {
		t.Fatalf("stalled.budget_used = %s, want %+v jsonb", stalled.BudgetUsed, want)
	}

	// requeue po backoff okne (datasource 15 min ±20 % → <18 min) + dotiahnutie.
	clock.advance(20 * time.Minute)
	closed := runAndAwait(t, m, db, cluster, func(r store.Investigation) bool {
		return r.State == "closed"
	}, 10*time.Second, "requeue→closed s finálnou spotrebou")
	if !closed.AgentModel.Valid || closed.AgentModel.String != "glm-5.3" {
		t.Fatalf("closed.agent_model = %q (valid=%v), want glm-5.3", closed.AgentModel.String, closed.AgentModel.Valid)
	}
	if !closed.VerifierModel.Valid || closed.VerifierModel.String != "mimo-2.6-flash" {
		t.Fatalf("closed.verifier_model = %q (valid=%v), want mimo-2.6-flash", closed.VerifierModel.String, closed.VerifierModel.Valid)
	}
	if closed.TokenCost <= 0 || closed.TokenCost != 300 {
		t.Fatalf("closed.token_cost = %d, want 300 (prepísanie 2. behom — posledný pokus vyhráva)", closed.TokenCost)
	}
	if want := (investigate.BudgetUsed{ToolCalls: 3, Tokens: 300, WallClockS: 30}); decodeBudgetUsed(t, closed.BudgetUsed) != want {
		t.Fatalf("closed.budget_used = %s, want %+v jsonb", closed.BudgetUsed, want)
	}
}

// TestInvestigateBridgeClaimPreservesPersistedUsage — RETRY-NO-WIPE (round-trip
// toCoreRow je POVINNÝ): riadok s perzistentovanou spotrebou v queued →
// bridge.Get (core riadok nesie usage) → bridge.Claim (UPDATE píše stĺpce z
// coreToStore nad týmto core riadkom) → stĺpce sa MUSIA rovnať pôvodným
// hodnotám. Bez round-tripu by Claim ticho prepísal models na NULL a
// token_cost/budget_used na nulu (mark-on-emission disciplina).
func TestInvestigateBridgeClaimPreservesPersistedUsage(t *testing.T) {
	db := requirePool(t)
	ctx := context.Background()
	cluster := makeCluster(t, db)
	repos := store.NewRepos(db)

	usageRaw := []byte(`{"ToolCalls":3,"Tokens":777,"WallClockS":9}`)
	id := store.NewID()
	if err := repos.Investigations.Create(ctx, store.Investigation{
		ID: id, ProblemClusterID: cluster, State: "queued", Attempt: 1,
		AgentModel: store.Text("glm-5.3"), VerifierModel: store.Text("mimo-2.6-flash"),
		TokenCost: 777, BudgetUsed: usageRaw,
	}); err != nil {
		t.Fatalf("seed investigation: %v", err)
	}

	bridge := store.NewInvestigationBridge(db)
	got, err := bridge.Get(ctx, id.String())
	if err != nil {
		t.Fatalf("bridge Get: %v", err)
	}
	if got.AgentModel != "glm-5.3" || got.VerifierModel != "mimo-2.6-flash" || got.TokenCost != 777 {
		t.Fatalf("toCoreRow nemapoval usage: model=%q/%q token=%d", got.AgentModel, got.VerifierModel, got.TokenCost)
	}
	if want := (investigate.BudgetUsed{ToolCalls: 3, Tokens: 777, WallClockS: 9}); got.BudgetUsed != want {
		t.Fatalf("toCoreRow budget_used = %+v, want %+v", got.BudgetUsed, want)
	}

	claimed, _, won, err := bridge.Claim(ctx, got, investigate.StateInvestigating, "claim")
	if err != nil || !won {
		t.Fatalf("Claim = (won=%v, err=%v), want clean claim", won, err)
	}
	if claimed.State != investigate.StateInvestigating {
		t.Fatalf("stav po claim = %s, want investigating", claimed.State)
	}

	row, err := repos.Investigations.Get(ctx, id)
	if err != nil {
		t.Fatalf("repo Get po claim: %v", err)
	}
	if row.AgentModel.String != "glm-5.3" || !row.AgentModel.Valid {
		t.Fatalf("claim vymazal agent_model: %q (valid=%v)", row.AgentModel.String, row.AgentModel.Valid)
	}
	if row.VerifierModel.String != "mimo-2.6-flash" || !row.VerifierModel.Valid {
		t.Fatalf("claim vymazal verifier_model: %q (valid=%v)", row.VerifierModel.String, row.VerifierModel.Valid)
	}
	if row.TokenCost != 777 {
		t.Fatalf("claim vymazal token_cost: %d, want 777", row.TokenCost)
	}
	if want := (investigate.BudgetUsed{ToolCalls: 3, Tokens: 777, WallClockS: 9}); decodeBudgetUsed(t, row.BudgetUsed) != want {
		t.Fatalf("claim vymazal budget_used: %s, want %+v", row.BudgetUsed, want)
	}
}

// --- requirement fáza 1: perzistencia priority + claim poradie ---

// orderExecutor — Executor seam zapisujúci PORADIE claimov: každý beh si
// poznamená ClusterID z ExecutionInput (claim poradie = volanie Run). Všetky
// behy úspešné — jeden tick sa tak dotiahne cez celú queued frontu do closed.
type orderExecutor struct {
	mu    sync.Mutex
	order []string
}

func (e *orderExecutor) Run(_ context.Context, in investigate.ExecutionInput) investigate.ExecutionOutcome {
	e.mu.Lock()
	e.order = append(e.order, in.ClusterID)
	e.mu.Unlock()
	return investigate.ExecutionOutcome{}
}

func (e *orderExecutor) claimed() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.order...)
}

// findCore — core investigácia z ListByStates podľa ID (readback ID je dashed,
// Trigger vracia 32-hex — porovnanie cez ParseUUID, nie stringovo).
func findCore(list []*investigate.Investigation, id pgtype.UUID) *investigate.Investigation {
	for _, inv := range list {
		if inv == nil {
			continue
		}
		if got, err := store.ParseUUID(inv.ID); err == nil && got == id {
			return inv
		}
	}
	return nil
}

// awaitAllClosed — spustí m.Run (okamžitý prvý tick) a čaká, kým VŠETKY klastry
// majú práve jeden riadok v stave closed (jeden tick processDue spracuje celú
// queued frontu sekvenčne); potom cancel + join gorutíny (žiadny únik).
func awaitAllClosed(t *testing.T, m *investigate.Manager, db store.DB, clusters []pgtype.UUID, timeout time.Duration) {
	t.Helper()
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(runCtx) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(timeout)
	for {
		pending := 0
		for _, c := range clusters {
			rows := probeInv(t, db, c)
			if len(rows) != 1 || rows[0].State != "closed" {
				pending++
			}
		}
		if pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %d klastrov neuzavretých do %v", pending, timeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestInvestigateBridgePriorityRoundTrip — AK-2 (#171): Trigger(WithPriority(
// PrioP1)) → DB → ListByStates (presne cesta processDue) → P1, NIE P4; bez
// WithPriority → perzistovaná 4/P4 (D3). Claim (queued→investigating, tx cesta)
// prioritu nesmie zhodiť — sticky.
func TestInvestigateBridgePriorityRoundTrip(t *testing.T) {
	db := requirePool(t)
	ctx := context.Background()
	bridge := store.NewInvestigationBridge(db)
	repos := store.NewRepos(db)
	m := invManager(t, db, newInvClock(), rand.New(rand.NewSource(1)), &countingExecutor{}, errClassifier{})

	// (1) P1: riadok musí prioritu prežiť v stĺpci aj v core readbacku.
	cP1 := makeCluster(t, db)
	p1, err := m.Trigger(ctx, cP1.String(), investigate.WithPriority(investigate.PrioP1))
	if err != nil {
		t.Fatalf("Trigger(P1): %v", err)
	}
	p1id, err := store.ParseUUID(p1.ID)
	if err != nil {
		t.Fatalf("ParseUUID(P1): %v", err)
	}
	row, err := repos.Investigations.Get(ctx, p1id)
	if err != nil {
		t.Fatalf("repo Get po Trigger(P1): %v", err)
	}
	if row.Priority != 1 {
		t.Fatalf("investigation.priority = %d, want 1 (P1 perzistovaná, nie default)", row.Priority)
	}
	queued, err := bridge.ListByStates(ctx, investigate.StateQueued)
	if err != nil {
		t.Fatalf("bridge ListByStates: %v", err)
	}
	got := findCore(queued, p1id)
	if got == nil {
		t.Fatalf("P1 investigácia %s chýba v ListByStates(queued)", p1.ID)
	}
	if got.Priority != investigate.PrioP1 {
		t.Fatalf("ListByStates priority = %v, want P1 (DB readback nesmie spadnúť na P4)", got.Priority)
	}

	// (2) bez WithPriority → zero-value core → DB 4 (D3 default), readback P4.
	cDef := makeCluster(t, db)
	def, err := m.Trigger(ctx, cDef.String())
	if err != nil {
		t.Fatalf("Trigger(default): %v", err)
	}
	defID, err := store.ParseUUID(def.ID)
	if err != nil {
		t.Fatalf("ParseUUID(default): %v", err)
	}
	row, err = repos.Investigations.Get(ctx, defID)
	if err != nil {
		t.Fatalf("repo Get po Trigger(default): %v", err)
	}
	if row.Priority != 4 {
		t.Fatalf("default investigation.priority = %d, want 4 (P4/D3)", row.Priority)
	}
	queued, err = bridge.ListByStates(ctx, investigate.StateQueued)
	if err != nil {
		t.Fatalf("bridge ListByStates (default): %v", err)
	}
	if defCore := findCore(queued, defID); defCore == nil || defCore.Priority != investigate.PrioP4 {
		t.Fatalf("default ListByStates = %v, want PrioP4", defCore)
	}

	// (3) claim (queued→investigating, tx cesta) priority nesmie zhodiť (sticky;
	// SET list ho zámerne vynecháva) — riadok aj vrátená core kópia držia P1.
	claimed, _, won, err := bridge.Claim(ctx, got, investigate.StateInvestigating, "claim")
	if err != nil || !won {
		t.Fatalf("bridge Claim = (won=%v, err=%v), want úspešný claim", won, err)
	}
	if claimed.Priority != investigate.PrioP1 {
		t.Fatalf("claimed.Priority = %v, want P1 (Claim nesmie zhodiť)", claimed.Priority)
	}
	rowAfter, err := repos.Investigations.Get(ctx, p1id)
	if err != nil {
		t.Fatalf("repo Get po Claim: %v", err)
	}
	if rowAfter.Priority != 1 || rowAfter.State != "investigating" {
		t.Fatalf("po Claim: priority=%d state=%s, want 1/investigating", rowAfter.Priority, rowAfter.State)
	}
}

// TestInvestigateBridgePriorityClaimOrdering — AK-3 (#171): P2 vytvorené PRED
// P1 → claim poradie P1, P2 (priority ASC, nie vek); FIFO tiebreak v rámci
// jednej priority drží (staršie prvé). Overené na dvoch úrovniach: (a) SQL
// kontrakt ListByStates(queued) — presne dotaz, ktorý processDue claimuje;
// (b) end-to-end beh Managera — executor vidí behy v tomto poradí.
func TestInvestigateBridgePriorityClaimOrdering(t *testing.T) {
	db := requirePool(t)
	ctx := context.Background()
	clock := newInvClock()
	rec := &orderExecutor{}
	// review finding: sériový default (MaxConcurrent=1) + krátky tick → fronta sa
	// vyprázdni po jednom claime na tick; entry order executoru = claim order.
	m := invManagerFast(t, db, clock, rand.New(rand.NewSource(1)), rec, errClassifier{})

	// Vek vytvorenia: P3-staršie (t0) → P2 (t+1s) → P1 (t+2s) → P3-novšie (t+3s).
	cP3old := makeCluster(t, db)
	p3old, err := m.Trigger(ctx, cP3old.String(), investigate.WithPriority(investigate.PrioP3))
	if err != nil {
		t.Fatalf("Trigger(P3 staršie): %v", err)
	}
	clock.advance(time.Second)
	cP2 := makeCluster(t, db)
	p2, err := m.Trigger(ctx, cP2.String(), investigate.WithPriority(investigate.PrioP2))
	if err != nil {
		t.Fatalf("Trigger(P2): %v", err)
	}
	clock.advance(time.Second)
	cP1 := makeCluster(t, db)
	p1, err := m.Trigger(ctx, cP1.String(), investigate.WithPriority(investigate.PrioP1))
	if err != nil {
		t.Fatalf("Trigger(P1): %v", err)
	}
	clock.advance(time.Second)
	cP3new := makeCluster(t, db)
	p3new, err := m.Trigger(ctx, cP3new.String(), investigate.WithPriority(investigate.PrioP3))
	if err != nil {
		t.Fatalf("Trigger(P3 novšie): %v", err)
	}

	// want = [P1, P2, P3-staršie, P3-novšie] (priority ASC; FIFO v rámci P3).
	wantIDs := make([]pgtype.UUID, 0, 4)
	for _, created := range []*investigate.Investigation{p1, p2, p3old, p3new} {
		id, err := store.ParseUUID(created.ID)
		if err != nil {
			t.Fatalf("ParseUUID(%s): %v", created.ID, err)
		}
		wantIDs = append(wantIDs, id)
	}

	// (a) SQL kontrakt: filtrované na naše 4 (zdieľaná test DB môže mať iné riadky).
	queued, err := store.NewInvestigationBridge(db).ListByStates(ctx, investigate.StateQueued)
	if err != nil {
		t.Fatalf("bridge ListByStates: %v", err)
	}
	var gotIDs []pgtype.UUID
	for _, inv := range queued {
		id, err := store.ParseUUID(inv.ID)
		if err != nil {
			continue
		}
		for _, want := range wantIDs {
			if id == want {
				gotIDs = append(gotIDs, id)
			}
		}
	}
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("ListByStates vrátil %d našich riadkov, want %d", len(gotIDs), len(wantIDs))
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("claim poradie[%d] = %s, want %s (celé: %v vs %v)", i, gotIDs[i], wantIDs[i], gotIDs, wantIDs)
		}
	}

	// (b) end-to-end: postupné ticky claimujú všetky 4 v poradí priority + FIFO
	// (MaxConcurrent=1 → jeden claim na tick; poradie executor entry = claim).
	awaitAllClosed(t, m, db, []pgtype.UUID{cP1, cP2, cP3old, cP3new}, 30*time.Second)
	wantClusters := []string{cP1.String(), cP2.String(), cP3old.String(), cP3new.String()}
	gotClusters := rec.claimed()
	if len(gotClusters) != len(wantClusters) {
		t.Fatalf("executor behov = %d, want %d (jeden tick, celá queued fronta)", len(gotClusters), len(wantClusters))
	}
	for i := range wantClusters {
		if gotClusters[i] != wantClusters[i] {
			t.Fatalf("claim poradie[%d] = %s, want %s", i, gotClusters[i], wantClusters[i])
		}
	}

	// perzistovaná priorita na uzavretých riadkoch (P1=1, P2=2, P3=3, P3=3).
	order := []pgtype.UUID{cP1, cP2, cP3old, cP3new}
	for i, wantPrio := range []int16{1, 2, 3, 3} {
		rows := probeInv(t, db, order[i])
		if len(rows) != 1 || rows[0].Priority != wantPrio {
			t.Fatalf("klaster[%d] priority = %+v, want %d", i, rows, wantPrio)
		}
	}
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S1: TestInvestigateBridgeClaimConcurrentDoubleClaim + TestInvestigateBridgeClaimAppendConflictRollsBack; cloneCoreInv/seedQueuedInv/faultClaimPool helpers)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S2: TestInvestigateBridgeCreateWithEventAppendConflictRollsBack; faultCreatePool/faultCreateTx helpers)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (requirement fáza 1: TestInvestigateBridgePriorityRoundTrip (AK-2 — Trigger(P1) → DB → ListByStates → P1 + Claim sticky) + TestInvestigateBridgePriorityClaimOrdering (AK-3 — P2 pred P1 → claim P1 prvý; FIFO tiebreak P3); orderExecutor/findCore/awaitAllClosed helpers)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3: invManagerOpts/invManagerFast — krátky tick so sériovým defaultom; TestInvestigateBridgePriorityClaimOrdering claimne postupne po tickoch, poradie priority ostáva)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
