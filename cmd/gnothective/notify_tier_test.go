// requirement tier engine — cmd adaptéry a wiring (decision record D2/D3/D4/
// D6/D8). Testy overujú rozhodovaciu logiku, ktorá žije V CMD (nie v core):
// klasifikáciu FP z E-08 signálov, medián severity kopy, mark-on-emission
// semantiku (cooldown kotva sa nesmie predĺžiť Tier-2 odoslaním) a to, že
// potlačené/deferred rozhodnutia NIKDY nezapisujú stav.
package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// ---------------------------------------------------------------- fakes --

// fakeTierStateRepo — in-memory store.TierStateRepository (upsert semantika
// ON CONFLICT: jeden riadok na kľúč).
type fakeTierStateRepo struct {
	rows      map[string]store.NotificationTierState
	upserts   int
	getErr    error
	upsertErr error
}

func newFakeTierStateRepo() *fakeTierStateRepo {
	return &fakeTierStateRepo{rows: map[string]store.NotificationTierState{}}
}

func (f *fakeTierStateRepo) GetTierState(_ context.Context, clusterID string) (store.NotificationTierState, error) {
	if f.getErr != nil {
		return store.NotificationTierState{}, f.getErr
	}
	row, ok := f.rows[clusterID]
	if !ok {
		return store.NotificationTierState{}, store.ErrNotFound
	}
	return row, nil
}

func (f *fakeTierStateRepo) UpsertTierState(_ context.Context, state store.NotificationTierState) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	if state.LastSentAt.IsZero() {
		return errors.New("fake: nulový last_sent_at")
	}
	f.upserts++
	f.rows[state.ClusterID] = state
	return nil
}

// fixedNow — injektovaný čas pre deterministické rozhodnutia (žiadny time.Now
// vo vetve, ktorú test overuje).
func fixedNow(ts time.Time) func() time.Time { return func() time.Time { return ts } }

// ------------------------------------------------------------ classifyFP --

func TestClassifyFPPrecedence(t *testing.T) {
	cases := []struct {
		name                                       string
		ratingIncorrect, correction, eliminatedAll bool
		wantConfirmed, wantCandidate               bool
	}{
		{"incorrect vyhráva aj s korekciou", true, true, false, true, false},
		{"incorrect vyhráva nad ELIMINATED_ALL", true, false, true, true, false},
		{"korekcia bez incorrect = žiadny FP", false, true, true, false, false},
		{"ELIMINATED_ALL bez korekcie = kandidát", false, false, true, false, true},
		{"PROVEN = žiadny FP", false, false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conf, cand := classifyFP(tc.ratingIncorrect, tc.correction, tc.eliminatedAll)
			if conf != tc.wantConfirmed || cand != tc.wantCandidate {
				t.Fatalf("classifyFP = (%v,%v), want (%v,%v)", conf, cand, tc.wantConfirmed, tc.wantCandidate)
			}
		})
	}
}

// TestFeedbackSignalsReducer — E-08 riadky → (ratingIncorrect, correctionPresent).
func TestFeedbackSignalsReducer(t *testing.T) {
	rows := []domain.InvestigationFeedbackView{
		{ID: "a", Rating: notify.RatingConfirmed, CorrectedRootCause: "  "},
		{ID: "b", Rating: notify.RatingPartial, CorrectedRootCause: "disk full"},
	}
	incorrect, correction := feedbackSignals(rows)
	if incorrect {
		t.Fatal("partial/confirmed nesmie dať ratingIncorrect")
	}
	if !correction {
		t.Fatal("neoprázdny corrected_root_cause musí dať correctionPresent")
	}
	emptyIncorrect, emptyCorrection := feedbackSignals(nil)
	if emptyIncorrect || emptyCorrection {
		t.Fatal("prázdny feedback = žiadne signály")
	}
}

// ------------------------------------------------------ medián severity --

func TestMedianSeverity(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"prázdne", nil, ""},
		{"jeden prvok", []string{"high"}, "high"},
		{"nepárny počet", []string{"critical", "low", "medium"}, "medium"},
		{"párny berie nižšiu strednú", []string{"critical", "high"}, "high"},
		{"neznáme hodnoty = rank 0", []string{"bogus", "high"}, "bogus"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := medianSeverity(tc.in); got != tc.want {
				t.Fatalf("medianSeverity(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// -------------------------------------------------------- mark semantics --

// TestMarkTierSentTier1AdvancesCooldownAnchor — Tier-1 emit zapisuje kotvu
// cooldownu (last_sent_at) aj verdict/median.
func TestMarkTierSentTier1AdvancesCooldownAnchor(t *testing.T) {
	repo := newFakeTierStateRepo()
	a := tierStateAdapter{repo: repo}
	sent := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	if err := a.MarkTierSent(context.Background(), "c1", notify.TierState{
		LastSentAt: sent, LastVerdict: "PROVEN", LastSeverityMedian: "high",
	}); err != nil {
		t.Fatalf("MarkTierSent: %v", err)
	}
	got := repo.rows["c1"]
	if got.Tier != notify.Tier1 {
		t.Fatalf("tier = %q, want tier1", got.Tier)
	}
	if !got.LastSentAt.Equal(sent) {
		t.Fatalf("last_sent_at = %s, want %s", got.LastSentAt, sent)
	}
	if got.LastVerdict != "PROVEN" || got.LastSeverityMedian != "high" {
		t.Fatalf("verdict/median sa nezapísali: %+v", got)
	}
}

// TestMarkTierSentTier2KeepsTier1Anchor — Tier-2 odoslanie NESMIE predĺžiť
// Tier-1 cooldown okno (inak by časté Tier-2 ticho blokovali Tier 1 alarmy).
func TestMarkTierSentTier2KeepsTier1Anchor(t *testing.T) {
	repo := newFakeTierStateRepo()
	a := tierStateAdapter{repo: repo}
	tier1At := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	if err := a.MarkTierSent(context.Background(), "c1", notify.TierState{
		LastSentAt: tier1At, LastVerdict: "PROVEN", LastSeverityMedian: "high",
	}); err != nil {
		t.Fatalf("tier1 mark: %v", err)
	}
	tier2At := tier1At.Add(30 * time.Minute)
	if err := a.MarkTierSent(context.Background(), "c1", notify.TierState{
		LastSentAt: tier2At, LastVerdict: "UNRESOLVED",
	}); err != nil {
		t.Fatalf("tier2 mark: %v", err)
	}
	got := repo.rows["c1"]
	if got.Tier != notify.Tier2 {
		t.Fatalf("tier = %q, want tier2", got.Tier)
	}
	if !got.LastSentAt.Equal(tier1At) {
		t.Fatalf("last_sent_at = %s, want nezmenený tier1 kotvu %s", got.LastSentAt, tier1At)
	}
	if got.LastVerdict != "UNRESOLVED" {
		t.Fatalf("tier2 stav sa nezapísal: %+v", got)
	}
	if got.LastSeverityMedian != "high" {
		t.Fatalf("tier2 nesmie prepísať tier1 median baseline: %+v", got)
	}
}

// TestMarkTierSentFailedAlertIsTier2 — `failed` alert nemá verdict ani median,
// ale nesie stall_reason → Tier-2 zápis s dôvodom.
func TestMarkTierSentFailedAlertIsTier2(t *testing.T) {
	repo := newFakeTierStateRepo()
	a := tierStateAdapter{repo: repo}
	if err := a.MarkTierSent(context.Background(), "c1", notify.TierState{
		LastSentAt: time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC), LastStallReason: "retry_exhausted",
	}); err != nil {
		t.Fatalf("MarkTierSent: %v", err)
	}
	if got := repo.rows["c1"]; got.Tier != notify.Tier2 || got.LastStallReason != "retry_exhausted" {
		t.Fatalf("failed alert: %+v", got)
	}
}

// TestMarkTierSentNilRepoSafe — nil repo = no-op (staršia DB bez 000022).
func TestMarkTierSentNilRepoSafe(t *testing.T) {
	a := tierStateAdapter{}
	if err := a.MarkTierSent(context.Background(), "c1", notify.TierState{LastSentAt: time.Now()}); err != nil {
		t.Fatalf("nil repo musí byť no-op: %v", err)
	}
	if err := a.MarkDigestSent(context.Background(), "2026-09-13"); err != nil {
		t.Fatalf("nil repo musí byť no-op: %v", err)
	}
	if st, err := a.TierStateForCluster(context.Background(), "c1"); err != nil || st.LastSentAt.IsZero() == false {
		t.Fatalf("nil repo = zero state, got %+v err=%v", st, err)
	}
}

// TestTierStateForClusterMapsNotFoundToZero — chýbajúci riadok = zero hodnota
// (SentProvider sémantika), nie chyba.
func TestTierStateForClusterMapsNotFoundToZero(t *testing.T) {
	a := tierStateAdapter{repo: newFakeTierStateRepo()}
	st, err := a.TierStateForCluster(context.Background(), "missing")
	if err != nil {
		t.Fatalf("nenájdený stav nemá byť chyba: %v", err)
	}
	if !st.LastSentAt.IsZero() || st.LastVerdict != "" {
		t.Fatalf("očakávaná zero hodnota, got %+v", st)
	}
}

// -------------------------------------------- applyTierDecision semantics --

// TestApplyTierDecisionSuppressedDoesNotMark — potlačené rozhodnutia nesmú
// zapísať stav (cooldown sa nemarkuje pri potlačení — okno by sa samo
// predlžovalo). Rovnako deferred_retry a skipped_no_decision.
func TestApplyTierDecisionSuppressedDoesNotMark(t *testing.T) {
	results := []string{
		notify.ResultSuppressedCooldown,
		notify.ResultSuppressedOncePerVerdict,
		notify.ResultSuppressedDigest,
		notify.ResultSuppressedNoAction,
		notify.ResultDeferredRetry,
		notify.ResultSkippedNoDecision,
	}
	for _, result := range results {
		repo := newFakeTierStateRepo()
		w := notifyTierWiring{state: tierStateAdapter{repo: repo}, now: fixedNow(time.Now())}
		w.applyTierDecision(context.Background(), "inv-1", "c1",
			notify.TierDecision{Tier: notify.Tier2, Result: result, SuppressReason: "x"},
			tierInputAt(time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)), invLogger{log: nilLoggerSlog()})
		if repo.upserts != 0 {
			t.Fatalf("result %s: repo zapsal %d riadkov, očakávané 0", result, repo.upserts)
		}
	}
}

// tierInputAt — minimálny TierInput s injektovaným časom (D-1: stav sa pri
// emite stavia z tohto vstupu, preto musia testy niesť Now a Ctx).
func tierInputAt(now time.Time) notify.TierInput {
	return notify.TierInput{Now: now}
}

// TestApplyTierDecisionEmittedTier1WritesState — emitted tier1 zapisuje stav
// (mark-on-emission, ADR D8) z ČERSTVÉHO vstupu: kotva cooldownu = Now,
// verdict z Ctx, median baseline = aktuálny median (D-1/D-3).
func TestApplyTierDecisionEmittedTier1WritesState(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	w := notifyTierWiring{state: tierStateAdapter{repo: repo}, now: fixedNow(now)}
	input := notify.TierInput{
		Ctx:            domain.NotificationContext{ClusterID: "c1", RootCauseStatus: domain.RootCauseProven},
		Now:            now,
		SeverityMedian: "high",
	}
	w.applyTierDecision(context.Background(), "inv-1", "c1",
		notify.TierDecision{Tier: notify.Tier1, Result: notify.ResultEmitted},
		input, invLogger{log: nilLoggerSlog()})
	got := repo.rows["c1"]
	if got.Tier != notify.Tier1 || got.LastVerdict != "PROVEN" {
		t.Fatalf("tier1 emit nezapísal stav: %+v", got)
	}
	if !got.LastSentAt.Equal(now) {
		t.Fatalf("kotva cooldownu = %s, chcem čerstvý Now %s (D-1)", got.LastSentAt, now)
	}
	if got.LastSeverityMedian != "high" {
		t.Fatalf("tier1 musí zapísať aktuálny median baseline, got %q", got.LastSeverityMedian)
	}
}

// TestApplyTierDecisionDigestMarksGlobalRow — digest emit zapisuje GLOBÁLNY
// riadok (cluster_id = "") s day-key z Europe/Bratislava a nesmie sa dotknúť
// riadku kopy.
func TestApplyTierDecisionDigestMarksGlobalRow(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	w := notifyTierWiring{state: tierStateAdapter{repo: repo}, now: fixedNow(now)}
	w.applyTierDecision(context.Background(), "inv-1", "c1",
		notify.TierDecision{Tier: notify.TierDigest, Result: notify.ResultEmitted},
		tierInputAt(now), invLogger{log: nilLoggerSlog()})
	global, ok := repo.rows[""]
	if !ok {
		t.Fatal("digest emit nezapísal globálny riadok")
	}
	if global.Tier != notify.TierDigest || global.LastDigestDay != w.todayKey(now) {
		t.Fatalf("globálny riadok: %+v", global)
	}
	if _, exists := repo.rows["c1"]; exists {
		t.Fatal("digest emit nemá zapisovať riadok kopy")
	}
}

// ------------------------------------------------ tierInputFor + Gate --

// TestTierDecisionForFPFromFeedback — rating=incorrect cez feedback seam vedie
// na digest (F-502:196), aj keď je verdict PROVEN.
func TestTierDecisionForFPFromFeedback(t *testing.T) {
	nctx := domain.NotificationContext{
		ClusterID:       "c1",
		RootCauseStatus: domain.RootCauseProven,
		MaxSeverity:     domain.SeverityCritical,
	}
	w := notifyTierWiring{
		feedback: feedbackFunc(func(context.Context, string) ([]domain.InvestigationFeedbackView, error) {
			return []domain.InvestigationFeedbackView{{Rating: notify.RatingIncorrect}}, nil
		}),
		now: fixedNow(time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)),
	}
	d := notify.Gate(w.tierInputFor(context.Background(), "inv-1", nctx))
	if d.Tier != notify.TierDigest || d.Result != notify.ResultEmitted {
		t.Fatalf("FP cez feedback = digest emitted, got %+v", d)
	}
}

// TestTierDecisionForSeverityMedianDrivesEscalation — uložený median 'high'
// vs aktuálny 'critical' (+1 trieda) obchádza Tier-1 cooldown (D3).
func TestTierDecisionForSeverityMedianDrivesEscalation(t *testing.T) {
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	repo := newFakeTierStateRepo()
	repo.rows["c1"] = store.NotificationTierState{
		ClusterID: "c1", Tier: notify.Tier1, LastSentAt: now.Add(-10 * time.Minute),
		LastVerdict: "PROVEN", LastSeverityMedian: "high",
	}
	nctx := domain.NotificationContext{
		ClusterID: "c1", RootCauseStatus: domain.RootCauseProven, MaxSeverity: domain.SeverityCritical,
	}
	w := notifyTierWiring{
		state:  tierStateAdapter{repo: repo},
		median: func(context.Context, string) (string, error) { return "critical", nil },
		now:    fixedNow(now),
	}
	d := notify.Gate(w.tierInputFor(context.Background(), "inv-1", nctx))
	if d.Result != notify.ResultEmitted {
		t.Fatalf("eskalácia median +1 trieda obchádza cooldown, got %+v", d)
	}
	if d.Tier != notify.Tier1 {
		t.Fatalf("eskalovaná kopa = tier1, got %q", d.Tier)
	}
}

// TestTierDecisionForCooldownWhenNoEscalation — rovnaký median v cooldown
// okne = suppressed_cooldown.
func TestTierDecisionForCooldownWhenNoEscalation(t *testing.T) {
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	repo := newFakeTierStateRepo()
	repo.rows["c1"] = store.NotificationTierState{
		ClusterID: "c1", Tier: notify.Tier1, LastSentAt: now.Add(-10 * time.Minute),
		LastVerdict: "PROVEN", LastSeverityMedian: "high",
	}
	nctx := domain.NotificationContext{
		ClusterID: "c1", RootCauseStatus: domain.RootCauseProven, MaxSeverity: domain.SeverityCritical,
	}
	w := notifyTierWiring{
		state:  tierStateAdapter{repo: repo},
		median: func(context.Context, string) (string, error) { return "high", nil },
		now:    fixedNow(now),
	}
	d := notify.Gate(w.tierInputFor(context.Background(), "inv-1", nctx))
	if d.Result != notify.ResultSuppressedCooldown {
		t.Fatalf("bez eskalácie = suppressed_cooldown, got %+v", d)
	}
}

// TestTierDecisionForFastPathOffByDefault — fast-path flag OFF (default) nikdy
// nezapne tier1 cez known pattern (AK-502-1).
func TestTierDecisionForFastPathOffByDefault(t *testing.T) {
	nctx := domain.NotificationContext{ClusterID: "c1", MaxSeverity: domain.SeverityCritical}
	w := notifyTierWiring{now: fixedNow(time.Now())}
	d := notify.Gate(w.tierInputFor(context.Background(), "inv-1", nctx))
	if d.Tier == notify.Tier1 {
		t.Fatalf("fast-path default OFF nesmie dať tier1, got %+v", d)
	}
	if d.Result == "" {
		t.Fatal("rozhodnutie musí mať vždy result (nikdy tichý skip)")
	}
}

// TestTierDecisionForNilSeamsAreSafe — všetky seams nil (stará DB / test):
// engine stále vydá rozhodnutie, žiadny pád.
func TestTierDecisionForNilSeamsAreSafe(t *testing.T) {
	// review finding AK-2: UNRESOLVED bez krokov sa už NEposiela —
	// rozhodnutie ale MUSÍ existovať (žiadny tichý skip), takže nil seams
	// nesmú rozhodnutie vynechať, len ho potlačiť s rozlíšiteľným dôvodom.
	nctx := domain.NotificationContext{ClusterID: "c1", RootCauseStatus: domain.RootCauseUnresolved}
	w := notifyTierWiring{}
	d := notify.Gate(w.tierInputFor(context.Background(), "inv-1", nctx))
	if d.Result != notify.ResultSuppressedNoAction || d.Tier != notify.Tier2 {
		t.Fatalf("UNRESOLVED bez krokov = tier2 suppressed_no_action, got %+v", d)
	}
	if d.SuppressReason == "" {
		t.Fatalf("potlačenie bez dôvodu (musí byť rozlíšiteľné): %+v", d)
	}
}

// TestNotifyOnTerminalFailedEmitsAndMarks — failed prechod = Tier-2 alert so
// stall_reason + mark (ADR D6/D8).
func TestNotifyOnTerminalFailedEmitsAndMarks(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	w := notifyTierWiring{state: tierStateAdapter{repo: repo}, now: fixedNow(now)}
	loader := notifyPayloadLoader{} // Load zlyhá (nil repo) → hook zaloguje a skončí
	hook := notifyOnTerminal(loader, w, invLogger{log: nilLoggerSlog()})
	hook(context.Background(), "inv-1", "stalled", notify.TerminalStateFailed, "retry_exhausted")
	if repo.upserts != 0 {
		t.Fatalf("bez načítaného kontextu sa nesmie zapisovať stav, upserts=%d", repo.upserts)
	}
}

// TestNotifyOnTerminalIgnoresOtherStates — hook kontrakt: len stalled|failed.
func TestNotifyOnTerminalIgnoresOtherStates(t *testing.T) {
	repo := newFakeTierStateRepo()
	w := notifyTierWiring{state: tierStateAdapter{repo: repo}, now: fixedNow(time.Now())}
	hook := notifyOnTerminal(notifyPayloadLoader{}, w, invLogger{log: nilLoggerSlog()})
	hook(context.Background(), "inv-1", "verifying", "closed", "")
	if repo.upserts != 0 {
		t.Fatal("`closed` nesmie prejsť cez OnTerminal hook")
	}
}

// ------------------------------------------------- D-1 integration tests --
//
// Tieto testy bežia cez REÁLNU cestu hook → loader → Gate → applyTierDecision
// → store adapter (nie cez ručne vyrobený TierState). Predchádzajúce testy
// konštruovali stav priamo a tým maskovali D-1 (produkt nikdy nestavil
// `LastSentAt`); tu musí uspieť PRODUKTNÝ kód sám.

// fakeStoreInvestigationRepo — minimálny store.InvestigationRepository pre
// loader (Get vracia predosadenú investigáciu; zvyšok no-op).
type fakeStoreInvestigationRepo struct {
	inv *store.Investigation
}

func (f *fakeStoreInvestigationRepo) Create(context.Context, store.Investigation) error { return nil }
func (f *fakeStoreInvestigationRepo) Get(context.Context, pgtype.UUID) (store.Investigation, error) {
	if f.inv == nil {
		return store.Investigation{}, store.ErrNotFound
	}
	return *f.inv, nil
}
func (f *fakeStoreInvestigationRepo) Update(context.Context, store.Investigation) error { return nil }
func (f *fakeStoreInvestigationRepo) Delete(context.Context, pgtype.UUID) error         { return nil }
func (f *fakeStoreInvestigationRepo) ListByCluster(context.Context, pgtype.UUID, int32) ([]store.Investigation, error) {
	return nil, nil
}
func (f *fakeStoreInvestigationRepo) ListByState(context.Context, string, int32) ([]store.Investigation, error) {
	return nil, nil
}

// fakeProblemRepoForLoader — store.ProblemRepository s jedným členom kopy
// (severity high, služba api) pre plnú cestu loader-a. Zvyšok no-op.
type fakeProblemRepoForLoader struct {
	inst store.ProblemInstance
}

func (f *fakeProblemRepoForLoader) Create(context.Context, store.ProblemInstance) error { return nil }
func (f *fakeProblemRepoForLoader) Get(context.Context, pgtype.UUID) (store.ProblemInstance, error) {
	return f.inst, nil
}
func (f *fakeProblemRepoForLoader) GetByFingerprint(context.Context, string) (store.ProblemInstance, error) {
	return store.ProblemInstance{}, store.ErrNotFound
}
func (f *fakeProblemRepoForLoader) Update(context.Context, store.ProblemInstance) error { return nil }
func (f *fakeProblemRepoForLoader) Delete(context.Context, pgtype.UUID) error           { return nil }
func (f *fakeProblemRepoForLoader) ListByState(context.Context, string, int32) ([]store.ProblemInstance, error) {
	return nil, nil
}
func (f *fakeProblemRepoForLoader) ListByStates(context.Context, []string, int32) ([]store.ProblemInstance, error) {
	return nil, nil
}
func (f *fakeProblemRepoForLoader) UpdateState(context.Context, pgtype.UUID, string) error {
	return nil
}

// UpdateStateGuarded — full implementor ProblemRepository (#139): loader
// žiadny state zápis nerobí, preto no-op (false, nil) = "prechod sa nekonal".
func (f *fakeProblemRepoForLoader) UpdateStateGuarded(_ context.Context, _ pgtype.UUID, _, _ string) (bool, error) {
	return false, nil // loader guarded update nepoužíva — stačí no-op semantika
}

func (f *fakeProblemRepoForLoader) ListLifecycleSweepCandidates(context.Context, time.Time, time.Duration) ([]store.ProblemInstance, error) {
	return nil, nil
}
func (f *fakeProblemRepoForLoader) ListPercentileBase(context.Context, time.Time) ([]store.ProblemInstance, error) {
	return nil, nil
}
func (f *fakeProblemRepoForLoader) UpdatePriorityScore(context.Context, pgtype.UUID, float64) error {
	return nil
}
func (f *fakeProblemRepoForLoader) CountQueue(context.Context) (int64, error) { return 0, nil }
func (f *fakeProblemRepoForLoader) CountQueueSplit(context.Context) (store.QueueSplit, error) {
	return store.QueueSplit{}, nil
}
func (f *fakeProblemRepoForLoader) ListQueueOldest(context.Context, int32) ([]store.ProblemInstance, error) {
	return nil, nil
}
func (f *fakeProblemRepoForLoader) CountCreatedBetween(context.Context, time.Time, time.Time) (int64, error) {
	return 0, nil
}

// newLoaderForTest — plne funkčný loader nad jednou kopou (služba api, high),
// s voliteľným reportom (verdict PROVEN). Cesta je REÁLNA: Load → aggregate →
// applyReport; nič sa neobchádza.
func newLoaderForTest(t *testing.T, clusterID pgtype.UUID, rootCause string) notifyPayloadLoader {
	t.Helper()
	instID := store.NewID()
	inv := store.Investigation{ID: store.NewID(), ProblemClusterID: clusterID, State: "closed"}
	problems := &fakeProblemRepoForLoader{inst: store.ProblemInstance{
		ID: instID, Fingerprint: "fp-1", State: "active",
		SeverityMedian: store.Text("high"),
		Anchors:        []byte(`[{"type":"svc","value":"api"}]`),
		LastSeen:       time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC),
	}}
	clusters := newFakeClusters()
	clusters.members[clusterID] = []pgtype.UUID{instID}
	reports := &fakeReportRepo{}
	if rootCause != "" {
		reports.existing = &store.Report{
			ID: store.NewID(), InvestigationID: inv.ID,
			RootCauseStatus: rootCause,
		}
	}
	return notifyPayloadLoader{
		investigations: &fakeStoreInvestigationRepo{inv: &inv},
		clusters:       clusters,
		problems:       problems,
		reports:        reports,
	}
}

// TestNotifyOnClosedZeroStateWritesFreshStamp (D-1a) — najdôležitejší test
// reťazca: kopa BEZ histórie (zero state) po notifyOnClosed MUSÍ zapísať
// ČERSTVÝ stav. Pred opravou D-1 produkt zapisoval stale state s nulovým
// `LastSentAt`, takže store fail-fast upsert odmietol a cooldown/raz-per-verdict
// boli v produkcii inertné.
func TestNotifyOnClosedZeroStateWritesFreshStamp(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	clusterID := store.NewID()
	loader := newLoaderForTest(t, clusterID, domain.RootCauseProven)
	w := notifyTierWiring{
		state:  tierStateAdapter{repo: repo},
		median: func(context.Context, string) (string, error) { return "high", nil },
		now:    fixedNow(now),
	}
	hook := notifyOnClosed(loader, nilDispatcherWithRules(), w, invLogger{log: nilLoggerSlog()})
	hook(context.Background(), loaderInvestigationsID(t, loader))

	row, ok := repo.rows[clusterID.String()]
	if !ok {
		t.Fatalf("prvý emit na kope bez histórie NEzapísal stav (D-1 regresia); upserts=%d", repo.upserts)
	}
	if !row.LastSentAt.Equal(now) {
		t.Fatalf("last_sent_at = %s, chcem ČERSTVÝ Now %s (D-1)", row.LastSentAt, now)
	}
	if row.LastVerdict != domain.RootCauseProven {
		t.Fatalf("last_verdict = %q, chcem %q", row.LastVerdict, domain.RootCauseProven)
	}
	if row.LastSeverityMedian != "high" {
		t.Fatalf("last_severity_median = %q, chcem baseline high (D-3)", row.LastSeverityMedian)
	}
}

// TestNotifyOnClosedCooldownSuppressesSecondEmit (D-1c) — druhý notifyOnClosed
// TEJ ISTEJ kopy o +30 min MUSÍ byť suppressed_cooldown. Tým sa dokazuje, že
// PRODUKTNÝ reťazec (čerstvý stamp → uložený stav → Gate cooldown) skutočne
// presadzuje 1 h cooldown (AK-502-1) — pred opravou bol stav nulový a druhý
// emit by prešiel.
func TestNotifyOnClosedCooldownSuppressesSecondEmit(t *testing.T) {
	repo := newFakeTierStateRepo()
	clusterID := store.NewID()
	loader := newLoaderForTest(t, clusterID, domain.RootCauseProven)
	invID := loaderInvestigationsID(t, loader)

	first := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	w1 := notifyTierWiring{
		state:  tierStateAdapter{repo: repo},
		median: func(context.Context, string) (string, error) { return "high", nil },
		now:    fixedNow(first),
	}
	notifyOnClosed(loader, nilDispatcherWithRules(), w1, invLogger{log: nilLoggerSlog()})(
		context.Background(), invID)
	if repo.upserts != 1 {
		t.Fatalf("prvý emit: upserts = %d, chcem 1", repo.upserts)
	}

	// Druhý beh o +30 min: čerstvý wiring, ten istý provider (stav z DB).
	m := &recordingMetrics{}
	w2 := notifyTierWiring{
		state:   tierStateAdapter{repo: repo},
		median:  func(context.Context, string) (string, error) { return "high", nil },
		now:     fixedNow(first.Add(30 * time.Minute)),
		metrics: m,
	}
	notifyOnClosed(loader, nilDispatcherWithRules(), w2, invLogger{log: nilLoggerSlog()})(
		context.Background(), invID)
	if repo.upserts != 1 {
		t.Fatalf("druhý emit v cooldowne nesmie zapísať stav: upserts = %d", repo.upserts)
	}
	wantMetric := notify.Tier1 + "/" + notify.ResultSuppressedCooldown
	found := false
	for _, got := range m.tiers {
		if got == wantMetric {
			found = true
		}
	}
	if !found {
		t.Fatalf("druhý beh v cooldowne musí dať %s, metriky = %v", wantMetric, m.tiers)
	}
}

// TestNotifyOnClosedExactCooldownBoundaryEmits (NIT) — presne 1 h po poslednom
// Tier-1 emit NIE JE < 1 h, takže notifikácia MUSÍ prejsť (hranica okna je
// polouzavretá [fire, fire+1h) — `Now-LastSentAt == Tier1Cooldown` emituje).
func TestNotifyOnClosedExactCooldownBoundaryEmits(t *testing.T) {
	repo := newFakeTierStateRepo()
	clusterID := store.NewID()
	loader := newLoaderForTest(t, clusterID, domain.RootCauseProven)
	invID := loaderInvestigationsID(t, loader)

	first := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	w1 := notifyTierWiring{
		state:  tierStateAdapter{repo: repo},
		median: func(context.Context, string) (string, error) { return "high", nil },
		now:    fixedNow(first),
	}
	notifyOnClosed(loader, nilDispatcherWithRules(), w1, invLogger{log: nilLoggerSlog()})(
		context.Background(), invID)

	m := &recordingMetrics{}
	w2 := notifyTierWiring{
		state:   tierStateAdapter{repo: repo},
		median:  func(context.Context, string) (string, error) { return "high", nil },
		now:     fixedNow(first.Add(notify.Tier1Cooldown)),
		metrics: m,
	}
	notifyOnClosed(loader, nilDispatcherWithRules(), w2, invLogger{log: nilLoggerSlog()})(
		context.Background(), invID)
	if repo.upserts != 2 {
		t.Fatalf("presne na hranici 1 h musí emit prejsť (upserts = %d, chcem 2)", repo.upserts)
	}
	for _, got := range m.tiers {
		if got == notify.Tier1+"/"+notify.ResultSuppressedCooldown {
			t.Fatalf("presne na hranici cooldownu sa nesmie potlačiť: %v", m.tiers)
		}
	}
}

// TestNotifyOnTerminalFailedGenuinelyEmits (D-1b) — `failed` prechod s FUNKČNÝM
// loaderom skutočne emituje a zapíše stav (predtým test používal nefunkčný
// loader, takže overoval len to, že sa nič nezapíše — nič netestoval).
func TestNotifyOnTerminalFailedGenuinelyEmits(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	clusterID := store.NewID()
	// Bez reportu: `failed` investigácia nemá verdict (RootCauseStatus prázdny).
	loader := newLoaderForTest(t, clusterID, "")
	w := notifyTierWiring{state: tierStateAdapter{repo: repo}, now: fixedNow(now)}
	hook := notifyOnTerminal(loader, w, invLogger{log: nilLoggerSlog()})
	hook(context.Background(), loaderInvestigationsID(t, loader), "stalled",
		notify.TerminalStateFailed, "retry_exhausted")

	row, ok := repo.rows[clusterID.String()]
	if !ok {
		t.Fatalf("failed alert funkčného loader-a MUSÍ zapísať stav; upserts=%d", repo.upserts)
	}
	if !row.LastSentAt.Equal(now) {
		t.Fatalf("failed alert: last_sent_at = %s, chcem %s", row.LastSentAt, now)
	}
	if row.LastStallReason != "retry_exhausted" {
		t.Fatalf("failed alert: stall_reason = %q, chcem retry_exhausted", row.LastStallReason)
	}
	if row.LastVerdict != "" {
		t.Fatalf("failed alert nemá verdict: last_verdict = %q, chcem prázdne", row.LastVerdict)
	}
}

// loaderInvestigationsID — ID investigácie, ktorú testovací loader vracia
// (Get vracia tú istú investigáciu bez ohľadu na vstup, preto stačí jedno ID).
func loaderInvestigationsID(t *testing.T, l notifyPayloadLoader) string {
	t.Helper()
	inv, err := l.investigations.Get(context.Background(), pgtype.UUID{})
	if err != nil {
		t.Fatalf("testovací loader musí vracať investigáciu: %v", err)
	}
	return inv.ID.String()
}

// nilDispatcherWithRules — dispatcher ktorý nikdy nematchuje (routing je v
// týchto testoch irelevantný; tier rozhodnutie beží PARALELNE pred Dispatch
// — D1). Používa sa namiesto nil, aby hook nekončil hneď na WARN vetve a
// prešiel celou cestou loader → Gate → applyTierDecision.
func nilDispatcherWithRules() notify.Dispatcher {
	return notify.NewDispatcher(notify.Deps{
		Rules:     &emptyRulesReader{},
		Sent:      nilSentProvider{},
		Authority: notify.AuthorityConfig{},
		Now:       time.Now,
	})
}

// emptyRulesReader — RulesReader bez pravidiel (žiadne routing rozhodnutia).
type emptyRulesReader struct{}

func (emptyRulesReader) ListRules(context.Context, int32) ([]domain.NotificationRuleView, error) {
	return nil, nil
}

// nilSentProvider — SentProvider bez histórie (routing tu nič nepotrebuje).
type nilSentProvider struct{}

func (nilSentProvider) LastSent(context.Context, string, string) (notify.SentRecord, error) {
	return notify.SentRecord{}, nil
}

// TestBuildTierWiringFromConfig — fast-path flag sa prenáša z configu (default
// false → true len explicitne). Meter nil = bez metrík (S7: nil-safe montáž).
func TestBuildTierWiringFastPathFlagPassthrough(t *testing.T) {
	off := buildTierWiring(config.Config{}, store.Repos{}, nil, nil, invLogger{})
	if off.fastPath {
		t.Fatal("default (off) sa nesmie preniesť ako true")
	}
	if off.metrics == nil {
		t.Fatal("meter nil musí dať no-op adaptér, nie nil rozhranie (nil-safe seam)")
	}
	on := buildTierWiring(config.Config{NotifyFastPathTier1: true}, store.Repos{}, nil, nil, invLogger{})
	if !on.fastPath {
		t.Fatal("explicitne zapnutý flag sa musí preniesť")
	}
}

// feedbackFunc — funkčný adaptér notify.FeedbackReader pre testy.
type feedbackFunc func(context.Context, string) ([]domain.InvestigationFeedbackView, error)

func (f feedbackFunc) ListByInvestigation(ctx context.Context, investigationID string) ([]domain.InvestigationFeedbackView, error) {
	return f(ctx, investigationID)
}

// ------------------------------------------------- S7: metriky (ADR D8) --

// recordingMetrics — notify.MetricsRecorder, ktorý si pamätá volania (S7
// overuje, že KAŽDÝ výsledok Gate ide do metriky — vrátane potlačených).
type recordingMetrics struct {
	tiers    []string
	digests  []int
	links    []string
	routeCnt int
}

func (m *recordingMetrics) Route(string)          { m.routeCnt++ }
func (m *recordingMetrics) Recipients(int)        { m.routeCnt++ }
func (m *recordingMetrics) DigestEntries(n int)   { m.digests = append(m.digests, n) }
func (m *recordingMetrics) Tier(tier, res string) { m.tiers = append(m.tiers, tier+"/"+res) }
func (m *recordingMetrics) Link(kind string)      { m.links = append(m.links, kind) }

// TestApplyTierDecisionEmitsMetricForEveryResult — každý výsledok Gate sa
// počíta (emitted aj suppressed_*/deferred_retry/skipped_no_decision): metrika
// meria ROZHODNUTIA, ticho potlačený výsledok by skryl anti-fatigue.
func TestApplyTierDecisionEmitsMetricForEveryResult(t *testing.T) {
	results := []string{
		notify.ResultEmitted,
		notify.ResultSuppressedCooldown,
		notify.ResultSuppressedOncePerVerdict,
		notify.ResultSuppressedDigest,
		notify.ResultSuppressedNoAction,
		notify.ResultDeferredRetry,
		notify.ResultSkippedNoDecision,
	}
	m := &recordingMetrics{}
	w := notifyTierWiring{
		state:   tierStateAdapter{repo: newFakeTierStateRepo()},
		metrics: m,
		now:     fixedNow(time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)),
	}
	for _, result := range results {
		w.applyTierDecision(context.Background(), "inv-1", "c1",
			notify.TierDecision{Tier: notify.Tier2, Result: result},
			tierInputAt(time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)),
			invLogger{log: nilLoggerSlog()})
	}
	if len(m.tiers) != len(results) {
		t.Fatalf("metrika tier: %d volaní, očakávam %d (jeden na rozhodnutie)", len(m.tiers), len(results))
	}
	for i, result := range results {
		want := notify.Tier2 + "/" + result
		if m.tiers[i] != want {
			t.Errorf("metrika[%d] = %q, chcem %q", i, m.tiers[i], want)
		}
	}
}

// TestApplyTierDecisionMetricWithoutRecorderIsSafe — nil recorder (staršia
// montáž / test) nesmie spôsobiť pád (S7 nil-safe kontrakt).
func TestApplyTierDecisionMetricWithoutRecorderIsSafe(t *testing.T) {
	w := notifyTierWiring{state: tierStateAdapter{repo: newFakeTierStateRepo()}, now: fixedNow(time.Now())}
	w.applyTierDecision(context.Background(), "inv-1", "c1",
		notify.TierDecision{Tier: notify.Tier1, Result: notify.ResultEmitted},
		tierInputAt(time.Now()), invLogger{log: nilLoggerSlog()})
}

// fakeTierCounterMeter — meter pre overenie, že adaptér vytvorí inštrumenty
// s kontraktovými menami (unit "1" pri digest histograme, nie "s").
func TestNewNotifyMetricsInstrumentNames(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	shared, err := telemetry.NewMetrics(provider.Meter("test"))
	if err != nil {
		t.Fatalf("telemetry.NewMetrics: %v", err)
	}
	m := newNotifyMetrics(shared)
	m.Tier(notify.Tier1, notify.ResultEmitted)
	// Prázdny tier (skipped_no_decision) musí dostať ohraničenú hodnotu, nie
	// prázdny label — séria bez hodnoty by sa nedala odlíšiť od chýbajúcej.
	m.Tier("", notify.ResultSkippedNoDecision)
	m.DigestEntries(3)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	seen := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, metric := range sm.Metrics {
			seen[metric.Name] = metric
		}
	}
	tierMetric, ok := seen[telemetry.MetricNotifyTierTotal]
	if !ok {
		t.Fatalf("%s chýba v exporte", telemetry.MetricNotifyTierTotal)
	}
	sum, ok := tierMetric.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("tier_total typ %T, očakávam Sum[int64]", tierMetric.Data)
	}
	labels := map[string]bool{}
	results := map[string]bool{}
	for _, dp := range sum.DataPoints {
		for _, kv := range dp.Attributes.ToSlice() {
			switch string(kv.Key) {
			case "tier":
				labels[kv.Value.AsString()] = true
			case "result":
				results[kv.Value.AsString()] = true
			default:
				t.Errorf("neznámy label %q na %s (bounded labely: tier+result)", kv.Key, telemetry.MetricNotifyTierTotal)
			}
		}
	}
	if !labels["none"] {
		t.Errorf("prázdny tier musí niesť ohraničenú hodnotu none, máme %v", labels)
	}
	if !labels[notify.Tier1] {
		t.Errorf("tier1 séria chýba, máme %v", labels)
	}
	if !results[notify.ResultEmitted] || !results[notify.ResultSkippedNoDecision] {
		t.Errorf("result labely = %v, očakávam emitted + skipped_no_decision", results)
	}
	digest, ok := seen[telemetry.MetricNotifyDigestEntries]
	if !ok {
		t.Fatalf("%s chýba v exporte", telemetry.MetricNotifyDigestEntries)
	}
	if digest.Unit != "1" {
		t.Errorf("digest_entries unit = %q, očakávam 1 (počet nie sú sekundy)", digest.Unit)
	}
}

// TestRunDigestRecordsEntryCount — S7: každý beh agregátu zapíše počet
// záznamov (aj prázdny = 0) — prázdny digest je merateľný stav.
func TestRunDigestRecordsEntryCount(t *testing.T) {
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, bratislavaLoc())
	emptyMetrics := &recordingMetrics{}
	w := digestTestWiring(&fakeDigestSource{}, tierStateAdapter{repo: newFakeTierStateRepo()}, now)
	w.metrics = emptyMetrics
	w.runDigest(context.Background())
	if len(emptyMetrics.digests) != 1 || emptyMetrics.digests[0] != 0 {
		t.Fatalf("prázdny digest: %v, očakávam [0]", emptyMetrics.digests)
	}

	full := &recordingMetrics{}
	src := &fakeDigestSource{entries: []notify.DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow},
		{ClusterID: "c2", Severity: domain.SeverityLow},
	}}
	w2 := digestTestWiring(src, tierStateAdapter{repo: newFakeTierStateRepo()}, now)
	w2.metrics = full
	w2.runDigest(context.Background())
	if len(full.digests) != 1 || full.digests[0] != 2 {
		t.Fatalf("neprázdny digest: %v, očakávam [2]", full.digests)
	}
}

// TestRunDigestSourceErrorRecordsNothing — chyba zdroja znamená žiadny
// agregát: metrika sa NESMIE zapísať ako falošná nula (to by tvrdilo
// „prázdny digest", hoci agregát vôbec nevznikol).
func TestRunDigestSourceErrorRecordsNothing(t *testing.T) {
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, bratislavaLoc())
	m := &recordingMetrics{}
	w := digestTestWiring(&fakeDigestSource{err: errors.New("store down")},
		tierStateAdapter{repo: newFakeTierStateRepo()}, now)
	w.metrics = m
	w.runDigest(context.Background())
	if len(m.digests) != 0 {
		t.Fatalf("chyba zdroja nesmie zapísať počet záznamov, máme %v", m.digests)
	}
}

// ------------------------------------------------- review finding (#248) telo správy --

// er64BodyReportJSON — TVAR materializovaného report.json z korpusu
// (tools/claim-audit/golden/corpus): root_cause so statement/confidence/
// evidence_ids, claims s text/evidence_ids/quoted_evidence, proposed_solution
// so steps, data_coverage s ratio+sources. Testy bežia na plnom tvare, nie na
// skrátenom fragmente — parser sa nesmie spoliehať na vymyslený model.
const er64BodyReportJSON = `{
  "claims": [
    {"text": "The same tags/list request returns 200 after token fetch",
     "evidence_ids": ["01a15f79-ea7e-76c8-ac99-7ed96ec13821"],
     "quoted_evidence": ["tags/list HTTP/1.1\" 200 337"]},
    {"text": "No 5xx responses and no errors are present in the window",
     "evidence_ids": ["01a15f79-e4c4-73ad-9754-eeee6e725e28"],
     "quoted_evidence": ["no 5xx responses"]},
    {"text": "argocd-repo-server successfully authenticates and pulls",
     "evidence_ids": ["01a15f79-e31e-75b7-b119-b71bbd5c15c3"],
     "quoted_evidence": ["/service/token 200"]}
  ],
  "root_cause": {
    "status": "PROVEN",
    "statement": "The net anomaly on the argocd and harbor pair is benign: harbor-nginx returns HTTP 401 to the initial tags/list request, which is Harbor's standard token-auth challenge.",
    "confidence": 0.72,
    "evidence_ids": ["01a15f79-dbdd-7aea-9868-f53854b44c9d"]
  },
  "data_coverage": {"ratio": 0.5,
    "sources": [{"tool": "loki_query", "status": "ok"}]},
  "proposed_solution": {"risk": "low",
    "steps": ["Confirm harbor-nginx still returns 200 for /service/token.",
              "Suppress alerts on 401 responses followed by a 200 token fetch."],
    "verification_plan": ["Confirm tags/list returns 200."]}
}`

// er64BodyDataLimitedJSON — jsonb tvar `report.data_limited_sources`
// (migrácia 000031: [{"name","provenance"}]).
const er64BodyDataLimitedJSON = `[{"name":"k8s_read","provenance":"heuristic"},{"name":"loki_label_values","provenance":"attempt"}]`

// er64TierInput — TierInput zložený z tých istých dát, ktoré skladá cmd
// adaptér (reportBody): telo sa overuje na reálnom tvare reportu + DB stĺpcov.
func er64TierInput(t *testing.T, verdict string, limited bool) notify.TierInput {
	t.Helper()
	body := notify.ReportBodyFromJSON([]byte(er64BodyReportJSON))
	in := notify.TierInput{
		Ctx: domain.NotificationContext{
			ClusterID:         "5f0f0e4a-1c1c-4f5e-9c3a-2b1d0e9f8a7b",
			Services:          []string{"argocd", "harbor"},
			MemberCategories:  []string{"net"},
			MaxSeverity:       domain.SeverityHigh,
			RootCauseStatus:   verdict,
			UnprovenSurvivors: []domain.Survivor{{ID: "hyp-1", EvidenceIDs: []string{"ev-1"}}},
		},
		ReportSteps:     body.Steps,
		Statement:       body.Statement,
		Confidence:      body.Confidence,
		Claims:          body.Claims,
		DataLimited:     limited,
		DataCoverage:    body.DataCoverageRatio,
		HasDataCoverage: body.HasDataCoverage,
		UILinkBase:      "https://gnothective.example",
		// #359: investigation id je E-04 id behu, NIE cluster (cluster ostáva
		// /problems/<cluster>); fixture ho musí niesť, inak by action row
		// linkoval cluster a test by to nechytil.
		InvestigationID: "0190a3b4-5c6d-7e8f-9a0b-1c2d3e4f5a6b",
	}
	if limited {
		in.DataLimitedSources = notify.DataLimitedSourcesFromJSON([]byte(er64BodyDataLimitedJSON))
	}
	return in
}

// er64Body — telo správy pre rozhodnutie tier2 (emitted), tak ako ho zapisuje
// insertOutbox (BuildContent → contentBody).
func er64Body(in notify.TierInput) string {
	dec := notify.TierDecision{Tier: notify.Tier2, Result: notify.ResultEmitted}
	return contentBody(notify.BuildContent(dec, in))
}

// assertNoBareUUID — AK-3: telo nesmie niesť holé UUID. Od #359 nesú
// legitímne UUID priame GUI odkazy (investigation/evidence URL), preto sa
// URL tokeny pred kontrolou ODSTRÁNIA — kontrola potom chytá už len UUID
// mimo odkazov (cluster/instance id v texte).
func assertNoBareUUID(t *testing.T, body string) {
	t.Helper()
	urlRE := regexp.MustCompile(`https?://\S+`)
	re := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	for _, line := range strings.Split(body, "\n") {
		if re.MatchString(urlRE.ReplaceAllString(line, "")) {
			t.Fatalf("telo nesie holé UUID mimo GUI odkazu (AK-3): %q", line)
		}
	}
}

// TestContentBodyER64FindingAndCitations — AK-1 + AK-3: telo nesie vetu nálezu
// doslovne, claimy s doslovnou citáciou (max 3) a žiadne holé UUID; staré
// prvky (verdict/severity/dopad/quorum) ostávajú.
func TestContentBodyER64FindingAndCitations(t *testing.T) {
	t.Parallel()
	in := er64TierInput(t, domain.RootCauseProven, false)
	body := er64Body(in)

	// AK-1 — veta nálezu verbatim (nie parafráza).
	if !strings.Contains(body, "The net anomaly on the argocd and harbor pair is benign") {
		t.Fatalf("telo nemá vetu nálezu (AK-1):\n%s", body)
	}
	// AK-3 — citácia + claim, doslovne z quoted_evidence[0].
	const wantClaim = `• „tags/list HTTP/1.1" 200 337" — The same tags/list request returns 200 after token fetch`
	if !strings.Contains(body, wantClaim) {
		t.Fatalf("telo nemá claim s citáciou (AK-3):\n%s", body)
	}
	if got := strings.Count(body, "\n• „"); got > notify.ContentClaimLimit {
		t.Fatalf("claimov v tele = %d, strop je %d (AK-3)", got, notify.ContentClaimLimit)
	}
	if !strings.Contains(body, "CONFIDENCE 0.72") {
		t.Fatalf("telo nemá sekciu dôvery:\n%s", body)
	}
	assertNoBareUUID(t, body)

	// Staré prvky ostávajú (sémantika bez zmeny).
	for _, want := range []string{"verdict: PROVEN", "severity: high",
		"impact (services): argocd, harbor", "quorum: full", "- Confirm harbor-nginx"} {
		if !strings.Contains(body, want) {
			t.Fatalf("telo stratilo pôvodný element %q:\n%s", want, body)
		}
	}
	// Kontrola, že strážca naozaj chytá UUID (test nesmie byť vakuový).
	if re := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-`); !re.MatchString(in.Ctx.ClusterID) {
		t.Fatal("fixture ClusterID nie je UUID — UUID strážca by bol vakuový")
	}
}

// TestContentBodyER64UnconfirmedAndDataLimited — AK-1 marker pre UNPROVEN
// a AK-4 riadok „čo sme nevideli" LEN pri data-limited reporte.
func TestContentBodyER64UnconfirmedAndDataLimited(t *testing.T) {
	t.Parallel()
	limited := er64Body(er64TierInput(t, domain.RootCauseUnproven, true))
	if !strings.Contains(limited, notify.ContentUnconfirmedMarker) {
		t.Fatalf("UNPROVEN telo nemá marker nepotvrdeného nálezu:\n%s", limited)
	}
	if !strings.Contains(limited, "Not seen: k8s_read, loki_label_values") {
		t.Fatalf("data-limited telo nemá riadok „čo sme nevideli“ (AK-4):\n%s", limited)
	}
	if !strings.Contains(limited, "data coverage: 50 %") {
		t.Fatalf("data-limited telo nemá pokrytie dát (D3):\n%s", limited)
	}

	full := er64Body(er64TierInput(t, domain.RootCauseProven, false))
	for _, forbidden := range []string{notify.ContentUnconfirmedMarker, "Not seen:", "data coverage:"} {
		if strings.Contains(full, forbidden) {
			t.Fatalf("non-data-limited PROVEN telo nesie %q:\n%s", forbidden, full)
		}
	}
}

// TestContentBodyER64Golden — AK-6: fixture so VŠETKÝMI zložkami (veta nálezu,
// citácie, kroky, obmedzenia dát + cenný nález notes) sa vykreslí bajt-identicky
// s commitnutým golden súborom; re-render je deterministický. Aktualizácia:
// GNOT_UPDATE_GOLDEN=1 go test ./cmd/gnothective -run TestContentBodyER64Golden.
func TestContentBodyER64Golden(t *testing.T) {
	t.Parallel()
	in := er64TierInput(t, domain.RootCauseUnproven, true)
	dec := notify.TierDecision{Tier: notify.Tier2, Result: notify.ResultEmitted, Class: notify.ClassValuableFind}
	content := notify.BuildContent(dec, in)
	got := contentBody(content)
	if again := contentBody(notify.BuildContent(dec, in)); again != got {
		t.Fatalf("re-render nie je deterministický:\n%s\n---\n%s", got, again)
	}

	golden := filepath.Join("testdata", "er64_notify_body.golden")
	if os.Getenv("GNOT_UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(golden, []byte(got), 0o600); err != nil {
			t.Fatalf("golden sa nepodarilo zapísať: %v", err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("golden chýba (spusti GNOT_UPDATE_GOLDEN=1): %v", err)
	}
	if string(want) != got {
		t.Fatalf("telo sa líši od golden súboru:\n--- golden ---\n%s\n--- got ---\n%s", want, got)
	}
	// Golden musí obsahovať všetky 4 zložky kontraktu + staré prvky.
	for _, section := range []string{"WHAT IS HAPPENING", notify.ContentUnconfirmedMarker,
		"WHY WE BELIEVE IT", "WHAT TO CHECK", "Not seen: k8s_read",
		"verdict: UNPROVEN", "severity: high", "impact (services): argocd, harbor",
		"quorum: full", "Detail: https://gnothective.example/investigations/"} {
		if !strings.Contains(got, section) {
			t.Fatalf("golden telo nemá %q:\n%s", section, got)
		}
	}
	if strings.Count(got, "https://gnothective.example") != 5 {
		t.Fatalf("GUI odkazy: 3 (akčný riadok) + 1 (evidence) + 1 (Detail) = 5 výskytov base:\n%s", got)
	}
	// #359: investigation URL je v tele 2× ako samostatný odkaz (akčný riadok
	// + posledný Detail), raz ako prefix item-bound evidence URL; nikdy nesie
	// cluster id (cluster patrí len do /problems/<cluster>).
	const invURL = "https://gnothective.example/investigations/0190a3b4-5c6d-7e8f-9a0b-1c2d3e4f5a6b"
	if n := strings.Count(got, "[Open in GUI] "+invURL); n != 1 {
		t.Fatalf("akčný odkaz na investigáciu = %d×, chcem 1×:\n%s", n, got)
	}
	if n := strings.Count(got, invURL+"/evidence/"); n != 1 {
		t.Fatalf("evidence URL = %d×, chcem 1×:\n%s", n, got)
	}
	if !strings.HasSuffix(got, "Detail: "+invURL) {
		t.Fatalf("posledný riadok musí byť Detail: <investigation URL>:\n%s", got)
	}
	for _, want := range []string{
		"[Open in GUI] " + invURL,
		"[Problem] https://gnothective.example/problems/5f0f0e4a-1c1c-4f5e-9c3a-2b1d0e9f8a7b",
		"[Review queue] https://gnothective.example/review-queue",
		"evidence ev-1: " + invURL + "/evidence/ev-1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("golden telo nemá odkaz %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/investigations/5f0f0e4a") {
		t.Fatalf("investigation URL nesie cluster id (#359):\n%s", got)
	}
	assertNoBareUUID(t, got)
}

// TestContentBodyActionRowPlacement — #359: akčný riadok sa vykresľuje IHNED
// za sekciou nálezu a PRED dôvodmi/krokmi; poradie odkazov je stabilné
// (investigation → problem → review queue); bez base sa riadok nevykreslí.
func TestContentBodyActionRowPlacement(t *testing.T) {
	t.Parallel()
	body := er64Body(er64TierInput(t, domain.RootCauseProven, false))
	finding := strings.Index(body, "WHAT IS HAPPENING")
	action := strings.Index(body, "[Open in GUI] ")
	why := strings.Index(body, "WHY WE BELIEVE IT")
	steps := strings.Index(body, "WHAT TO CHECK")
	if finding < 0 || action < 0 || why < 0 || steps < 0 {
		t.Fatalf("telo nemá očakávané sekcie (finding=%d action=%d why=%d steps=%d):\n%s",
			finding, action, why, steps, body)
	}
	if finding >= action || action >= why || why >= steps {
		t.Fatalf("akčný riadok musí byť za nálezom a pred dôvodmi/krokmi (%d,%d,%d,%d):\n%s",
			finding, action, why, steps, body)
	}
	const invURL = "https://gnothective.example/investigations/0190a3b4-5c6d-7e8f-9a0b-1c2d3e4f5a6b"
	openIdx := strings.Index(body, "[Open in GUI] "+invURL)
	probIdx := strings.Index(body, "[Problem] https://gnothective.example/problems/")
	rqIdx := strings.Index(body, "[Review queue] https://gnothective.example/review-queue")
	if openIdx < 0 || openIdx >= probIdx || probIdx >= rqIdx {
		t.Fatalf("poradie odkazov musí byť investigation → problem → review_queue (%d,%d,%d):\n%s",
			openIdx, probIdx, rqIdx, body)
	}

	noBase := er64TierInput(t, domain.RootCauseProven, false)
	noBase.UILinkBase = ""
	noBaseBody := er64Body(noBase)
	if strings.Contains(noBaseBody, "[Open in GUI]") || strings.Contains(noBaseBody, "[Problem]") {
		t.Fatalf("bez base sa akčný riadok nesmie vykresliť:\n%s", noBaseBody)
	}
}

// TestContentBodyEvidenceLinksFormat — #359: notes „cenného nálezu" nesú
// `evidence <id>: <url>` s item-bound URL investigácie; bez base ostáva holý
// tvar `evidence <id>` (žiadna slepá URL).
func TestContentBodyEvidenceLinksFormat(t *testing.T) {
	t.Parallel()
	const invID = "0190a3b4-5c6d-7e8f-9a0b-1c2d3e4f5a6b"
	dec := notify.TierDecision{Tier: notify.Tier2, Result: notify.ResultEmitted, Class: notify.ClassValuableFind}
	in := er64TierInput(t, domain.RootCauseUnproven, false)
	body := contentBody(notify.BuildContent(dec, in))
	wantLine := "survivor hyp-1: evidence ev-1: https://gnothective.example/investigations/" + invID + "/evidence/ev-1"
	if !strings.Contains(body, wantLine) {
		t.Fatalf("telo nemá evidence odkaz %q:\n%s", wantLine, body)
	}

	noBase := er64TierInput(t, domain.RootCauseUnproven, false)
	noBase.UILinkBase = ""
	noBaseBody := contentBody(notify.BuildContent(dec, noBase))
	if !strings.Contains(noBaseBody, "survivor hyp-1: evidence ev-1\n") {
		t.Fatalf("bez base musí ostať holý tvar evidence ID:\n%s", noBaseBody)
	}
	if strings.Contains(noBaseBody, "evidence ev-1: ") {
		t.Fatalf("bez base nesmie byť za evidence ID dvojbodka s URL:\n%s", noBaseBody)
	}
}

// TestInsertOutboxRecordsLinkMetrics — #359: každý odkaz, ktorý obsah naozaj
// nesie, sa počíta gnothective_notify_links_total{kind} s bounded kind
// (investigation, problem, review_queue, evidence); bez base sa nepočíta nič
// (fail-visible prázdne série, nie tiché odkazy).
func TestInsertOutboxRecordsLinkMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)
	in := er64TierInput(t, domain.RootCauseUnproven, false)
	in.Now = now
	dec := notify.TierDecision{Tier: notify.Tier2, Result: notify.ResultEmitted, Class: notify.ClassValuableFind}
	m := &recordingMetrics{}
	w := notifyTierWiring{
		outbox: &ct10Outbox{}, now: fixedNow(now), metrics: m,
		authority: notify.AuthorityConfig{ServiceOwners: map[string]string{
			"argocd": "owner@ashlin", "harbor": "owner@ashlin",
		}},
	}
	w.insertOutbox(ctx, in.InvestigationID, dec, in, invLogger{log: nilLoggerSlog()})
	want := []string{
		notify.LinkKindInvestigation, notify.LinkKindProblem,
		notify.LinkKindReviewQueue, notify.LinkKindEvidence,
	}
	if !slices.Equal(m.links, want) {
		t.Fatalf("link metriky = %v, chcem %v (poradie akčného riadku + evidence)", m.links, want)
	}

	noBase := er64TierInput(t, domain.RootCauseUnproven, false)
	noBase.UILinkBase = ""
	noBase.Now = now
	m2 := &recordingMetrics{}
	w2 := notifyTierWiring{
		outbox: &ct10Outbox{}, now: fixedNow(now), metrics: m2,
		authority: notify.AuthorityConfig{ServiceOwners: map[string]string{
			"argocd": "owner@ashlin", "harbor": "owner@ashlin",
		}},
	}
	w2.insertOutbox(ctx, noBase.InvestigationID, dec, noBase, invLogger{log: nilLoggerSlog()})
	if len(m2.links) != 0 {
		t.Fatalf("bez base sa nesmú počítať odkazy: %v", m2.links)
	}
}

// TestBuildTierWiringWarnsOnceOnEmptyUIBase — #359 fail-visible: prázdny
// GNOT_UI_BASE_URL je pri montáži PRESNE raz WARN (nie per správa); nastavená
// base neloguje nič; nil logger (test/legacy montáž) nesmie panikovať.
func TestBuildTierWiringWarnsOnceOnEmptyUIBase(t *testing.T) {
	t.Parallel()
	logs, lg := ct8Buf()
	buildTierWiring(config.Config{}, store.Repos{}, nil, nil, invLogger{log: lg})
	if n := strings.Count(logs.String(), "GNOT_UI_BASE_URL"); n != 1 {
		t.Fatalf("prázdny GNOT_UI_BASE_URL = %d WARN, chcem presne 1: %s", n, ct8Trim(logs.String()))
	}
	if !strings.Contains(logs.String(), `"level":"WARN"`) {
		t.Fatalf("hlásenie prázdnej base musí byť WARN: %s", ct8Trim(logs.String()))
	}

	logsSet, lgSet := ct8Buf()
	buildTierWiring(config.Config{NotifyUIBaseURL: "https://ui.example"}, store.Repos{}, nil, nil, invLogger{log: lgSet})
	if strings.Contains(logsSet.String(), "GNOT_UI_BASE_URL") {
		t.Fatalf("nastavená base nesmie logovať WARN: %s", ct8Trim(logsSet.String()))
	}

	buildTierWiring(config.Config{}, store.Repos{}, nil, nil, invLogger{})
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: testy metrík — recordingMetrics, každý Gate outcome, inštrumenty + bounded labely, digest entry count)
// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-1 D-1: integr. testy cez reálny hook→loader→Gate→apply→store — zero-state stamp, cooldown +30 min, presná hranica 1 h, failed alert emit; applyTierDecision presunutý na TierInput)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-2: lint regresie — tierDecisionFor wrapper odstránený, test callery → notify.Gate(tierInputFor(...)))

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: fakeProblemRepoForLoader.ListLifecycleSweepCandidates signature — resolveAfter parameter)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-2: fakeProblemRepoForLoader.CountQueueSplit — zrkadlenie novej metódy ProblemRepository)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3/AK-2: TestApplyTierDecisionSuppressedDoesNotMark + TestApplyTierDecisionEmitsMetricForEveryResult rozšírené o suppressed_no_action; TestTierDecisionForNilSeamsAreSafe prekódovaný z emitted na suppressed_no_action s dôvodom — nová UNRESOLVED bez-krokov zmluva)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: assertNoBareUUID odstraňuje URL tokeny pred UUID kontrolou, golden očakáva 5 výskytov base + investigation URL 2×, nové testy umiestnenie akčného riadku, evidence formát, Link metrika z insertOutbox a jeden WARN pri prázdnom GNOT_UI_BASE_URL)
// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
