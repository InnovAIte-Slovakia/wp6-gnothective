// Funnel fast-path known-pattern lookup — montážne testy requirement S3.
//
// Dôkazová úloha: overiť, že NOVÝ klaster po L3 merge matchne aktivovaný
// human_confirmed vzor (registry mark + paralelný agent s vysokou prioritou),
// a že KnownCriticalPattern sa prenesie z funnel stavu do notify tierInputFor.
// Komp ozícia, nie triage logika — match je čistý triage.MatchKnownPattern
// (vlastné testy v internal/core/triage), tu sa overuje montážny koreň:
// funnel volá lookup, gate-ovaný flagom, a wiring číta result.
//
// POZOR na izoláciu: v recompileTick beží fastPathLookup (L3, correlate) AJ
// runInvestigateStage (po L4) — oba volajú ten istý investigateTrigger. Produkcia
// duplicitu odstrihne (Manager.Trigger duplicate guard), ale testovací fake
// trigger guard nemá. Preto match/no-match/flag testy volajú fastPathLookup
// PRÁMO (izolované), a tick test overuje len wiring ("lookup beží pri vzniku
// novej kopy") cez registry mark, nie cez počet triggerov.
package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-proof: fake musí plniť TO ISTÉ rozhranie ako produkcia.
var _ store.KnownPatternRepository = (*fakeKnownPatterns)(nil)

// fakeKnownPatterns — in-memory E-09 known_pattern. Produkcia v fast-path
// číta len List(activatedOnly, limit); ostatné metódy sú nevyhnutné pre
// rozhranie, v týchto testoch nevolané (no-op).
type fakeKnownPatterns struct {
	mu        sync.Mutex
	patterns  []store.KnownPattern
	listCalls int
}

func (f *fakeKnownPatterns) List(_ context.Context, activatedOnly bool, limit int32) ([]store.KnownPattern, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	out := make([]store.KnownPattern, 0, len(f.patterns))
	for _, p := range f.patterns {
		if activatedOnly && !p.Activated {
			continue
		}
		out = append(out, p)
	}
	if int32(len(out)) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeKnownPatterns) Create(context.Context, store.KnownPattern) error { return nil }
func (f *fakeKnownPatterns) Get(context.Context, pgtype.UUID) (store.KnownPattern, error) {
	return store.KnownPattern{}, store.ErrNotFound
}
func (f *fakeKnownPatterns) GetBySignature(context.Context, string) (store.KnownPattern, error) {
	return store.KnownPattern{}, store.ErrNotFound
}
func (f *fakeKnownPatterns) Update(context.Context, store.KnownPattern) error    { return nil }
func (f *fakeKnownPatterns) Activate(context.Context, pgtype.UUID, string) error { return nil }
func (f *fakeKnownPatterns) Deactivate(context.Context, pgtype.UUID) error       { return nil }
func (f *fakeKnownPatterns) Delete(context.Context, pgtype.UUID) error           { return nil }

// listCount — koľkokrát funnel čítal aktivované vzory (regresia nula: flag off
// = 0 volaní, žiadne DB zaťaženie).
func (f *fakeKnownPatterns) listCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

// setSignature — prepíš signatúru prvého seednutého vzoru (thread-safe).
func (f *fakeKnownPatterns) setSignature(sig string) {
	f.mu.Lock()
	if len(f.patterns) > 0 {
		f.patterns[0].PatternSignature = sig
	}
	f.mu.Unlock()
}

// triggerCall + recordingTrigger — zaznamená vyšetrovacie trigger-y (cluster +
// priorita). Mutex = race-safe pre race detector.
type triggerCall struct {
	clusterID string
	priority  investigate.Priority
}

type recordingTrigger struct {
	mu    sync.Mutex
	calls []triggerCall
}

func (r *recordingTrigger) fn() investigate.TriggerFunc {
	return func(_ context.Context, clusterID string, priority investigate.Priority) error {
		r.mu.Lock()
		r.calls = append(r.calls, triggerCall{clusterID: clusterID, priority: priority})
		r.mu.Unlock()
		return nil
	}
}

func (r *recordingTrigger) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// fastPathEnv — montáž pre fast-path testy: fake repository + flag + recording
// trigger. newFunnel signature unchanged (rovnaký vzor ako investigateTrigger);
// fastPathEnabled + investigateTrigger sa nastavia po konštrukcii.
type fastPathEnv struct {
	problems *fakeProblems
	clusters *fakeClusters
	patterns *fakeKnownPatterns
	trigger  *recordingTrigger
	funnel   *funnel
}

func newFastPathEnv(t *testing.T, enabled bool, patterns ...store.KnownPattern) *fastPathEnv {
	t.Helper()
	kp := &fakeKnownPatterns{patterns: patterns}
	env := &fastPathEnv{
		problems: newFakeProblems(),
		clusters: newFakeClusters(),
		patterns: kp,
		trigger:  &recordingTrigger{},
	}
	tracker := triage.NewStateTracker(triage.StateTrackerConfig{
		SilenceAfter: 5 * time.Minute,
		Now:          func() time.Time { return nowFixture },
	})
	env.funnel = newFunnel(triage.DefaultL1Channels(), tracker, nil,
		store.Repos{Problems: env.problems, Clusters: env.clusters, KnownPatterns: kp},
		nil, discardLogger())
	env.funnel.fastPathEnabled = enabled
	env.funnel.investigateTrigger = env.trigger.fn()
	return env
}

// fastPathRows — dve instance tej istej kopy (zdieľaný host anchor) pre priamy
// call fastPathLookup. fingerprinty = kandidátske signatúry; "fp-known" je
// signatúra, ktorú testovací vzor matchuje.
func fastPathRows() ([]store.ProblemInstance, []int) {
	rows := []store.ProblemInstance{
		{ID: store.NewID(), Fingerprint: "fp-known", Anchors: []byte(`[{"type":"host","value":"n1"}]`)},
		{ID: store.NewID(), Fingerprint: "fp-other", Anchors: []byte(`[{"type":"host","value":"n1"}]`)},
	}
	return rows, []int{0, 1}
}

// twoCorrelatingEvents — dva problémy na TOISTE host entite (L3 host↔host pár,
// correlation.go:184) → po ticku jedna NOVÁ kopa (2 členovia).
func (env *fastPathEnv) twoCorrelatingEvents(ctx context.Context) {
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-5*time.Minute),
		findingTextFixture(domain.SeverityCritical, "litellm ECONNREFUSED host node-7.example.com")))
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-2*time.Minute),
		findingTextFixture(domain.SeverityHigh, "vllm timeout ECONNREFUSED host node-7.example.com")))
}

// memberSignature — prvý fingerprint člena kopy (kandidátska signatúra).
func (env *fastPathEnv) memberSignature(t *testing.T) string {
	t.Helper()
	rows := env.problems.snapshot()
	if len(rows) == 0 {
		t.Fatal("žiadny problém po processEvent — testová montáž zlyhala")
	}
	return rows[0].Fingerprint
}

// humanPattern — aktivovaný human_confirmed vzor s danou signatúrou a dôverou
// (pgtype.Float8 → valid). Pomocník pre testové prípady.
func humanPattern(signature string, confidence float64) store.KnownPattern {
	return store.KnownPattern{
		ID:               store.NewID(),
		PatternSignature: signature,
		Category:         "generic",
		Source:           triage.SourceHumanConfirmed,
		Confidence:       pgtype.Float8{Float64: confidence, Valid: true},
		Activated:        true,
		ConfirmedBy:      store.Text("ops"),
	}
}

// -- priame volanie fastPathLookup (izolované od runInvestigateStage) --------

// TestFastPathLookupMatchMarksAndTriggers — jadro S3: nová kopa s matchom
// aktivovaného human_confirmed vzoru → registry mark + agent spustený s
// NAJVYŠŠOU prioritou (PrioP1), neblokujúco.
func TestFastPathLookupMatchMarksAndTriggers(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, true, humanPattern("fp-known", 0.99))
	rows, group := fastPathRows()
	clusterID := store.NewID()

	env.funnel.fastPathLookup(ctx, rows, group, clusterID)

	if !env.funnel.fastPath.isKnown(clusterID.String()) {
		t.Fatal("match: kopa musí byť označená ako known-critical")
	}
	if got := env.trigger.count(); got != 1 {
		t.Fatalf("match: trigger = %d, očakávam 1 (paralelný agent pri matchi)", got)
	}
	if got := env.trigger.calls[0].priority; got != investigate.PrioP1 {
		t.Fatalf("match: priorita = %v, očakávam najvyššiu PrioP1", got)
	}
	if env.trigger.calls[0].clusterID != clusterID.String() {
		t.Fatalf("match: trigger cluster = %s, očakávam %s", env.trigger.calls[0].clusterID, clusterID.String())
	}
}

// TestFastPathLookupNoPatterns — flag ON ale žiadne aktivované vzory → žiadny
// match, žiadny mark (klastre rieši štandardný runInvestigateStage, nie fast-path).
func TestFastPathLookupNoPatterns(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, true /* flag on, žiadne patterny */)
	rows, group := fastPathRows()

	env.funnel.fastPathLookup(ctx, rows, group, store.NewID())

	if env.patterns.listCount() != 1 {
		t.Fatalf("flag on: List(patterns) = %d, očakávam 1 (lookup bežal)", env.patterns.listCount())
	}
	if env.funnel.fastPath.len() != 0 {
		t.Fatalf("bez patternov: known-critical = %d, očakávam 0", env.funnel.fastPath.len())
	}
	if got := env.trigger.count(); got != 0 {
		t.Fatalf("bez patternov: fast-path trigger = %d, očakávam 0", got)
	}
}

// TestFastPathLookupRejectsLLMCandidate — source=llm_candidate NIKDY (S-07:
// žiadna self-confirmation slučka), ani aktivovaný s vysokou dôverou.
func TestFastPathLookupRejectsLLMCandidate(t *testing.T) {
	ctx := t.Context()
	p := humanPattern("fp-known", 0.99)
	p.Source = triage.SourceLLMCandidate
	env := newFastPathEnv(t, true, p)
	rows, group := fastPathRows()

	env.funnel.fastPathLookup(ctx, rows, group, store.NewID())

	if env.funnel.fastPath.len() != 0 {
		t.Fatalf("llm_candidate: known-critical = %d, očakávam 0 (S-07 zákaz)", env.funnel.fastPath.len())
	}
	if got := env.trigger.count(); got != 0 {
		t.Fatalf("llm_candidate: trigger = %d, očakávam 0", got)
	}
}

// TestFastPathLookupRejectsLowConfidence — dôvera < MinFastPathConfidence (0.95)
// → žiadny match (S-07 gate, boundary inclusive >= 0.95).
func TestFastPathLookupRejectsLowConfidence(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, true, humanPattern("fp-known", 0.90))
	rows, group := fastPathRows()

	env.funnel.fastPathLookup(ctx, rows, group, store.NewID())

	if env.funnel.fastPath.len() != 0 {
		t.Fatalf("nízka dôvera 0.90: known-critical = %d, očakávam 0", env.funnel.fastPath.len())
	}
	if got := env.trigger.count(); got != 0 {
		t.Fatalf("nízka dôvera: trigger = %d, očakávam 0", got)
	}
}

// TestFastPathLookupFlagOffNoDBRead — regresia nula: flag OFF (default) →
// žiadne čítanie DB (listCalls=0), žiadny mark, žiadny trigger ani s matchom.
// Správanie byte-identické so súčasným stavom.
func TestFastPathLookupFlagOffNoDBRead(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, false /* flag off */, humanPattern("fp-known", 0.99))
	rows, group := fastPathRows()

	env.funnel.fastPathLookup(ctx, rows, group, store.NewID())

	if env.patterns.listCount() != 0 {
		t.Fatalf("flag off: List(patterns) = %d, očakávam 0 (žiadne DB čítanie, regresia nula)", env.patterns.listCount())
	}
	if env.funnel.fastPath.len() != 0 {
		t.Fatalf("flag off: known-critical = %d, očakávam 0", env.funnel.fastPath.len())
	}
	if got := env.trigger.count(); got != 0 {
		t.Fatalf("flag off: trigger = %d, očakávam 0", got)
	}
}

// TestFastPathLookupNilSeamsSafe — nil-safe: nil investigateTrigger (worker OFF)
// → match sa markne ale agent nespustí; nil KnownPatterns repo → žiadny match,
// žiadny pád (crash-nesmie).
func TestFastPathLookupNilSeamsSafe(t *testing.T) {
	ctx := t.Context()

	// nil investigateTrigger (worker OFF) → match sa markne, agent sa nespustí,
	// žiadny pád.
	env := newFastPathEnv(t, true, humanPattern("fp-known", 0.99))
	env.funnel.investigateTrigger = nil
	rows, group := fastPathRows()
	cid := store.NewID()
	env.funnel.fastPathLookup(ctx, rows, group, cid)
	if !env.funnel.fastPath.isKnown(cid.String()) {
		t.Fatal("match musí marknúť kopu aj keď je agent vypnutý (worker OFF)")
	}
	if env.trigger.count() != 0 {
		t.Fatal("nil investigateTrigger = žiadny trigger (worker OFF)")
	}

	// nil KnownPatterns repo → bez pádu, bez matchu
	env3 := newFastPathEnv(t, true, humanPattern("fp-known", 0.99))
	env3.funnel.repos.KnownPatterns = nil
	rows3, group3 := fastPathRows()
	env3.funnel.fastPathLookup(ctx, rows3, group3, store.NewID())
	if env3.funnel.fastPath.len() != 0 {
		t.Fatal("nil KnownPatterns = žiadny match")
	}
}

// TestFastPathLookupNoSignatures — členovia bez fingerprintov → žiadne
// kandidátske signatúry → early return bez čítania DB (lenivé zlyhanie).
func TestFastPathLookupNoSignatures(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, true, humanPattern("fp-known", 0.99))
	rows := []store.ProblemInstance{
		{ID: store.NewID(), Anchors: []byte(`[{"type":"host","value":"n1"}]`)},
		{ID: store.NewID(), Anchors: []byte(`[{"type":"host","value":"n1"}]`)},
	}
	env.funnel.fastPathLookup(ctx, rows, []int{0, 1}, store.NewID())
	if env.patterns.listCount() != 0 {
		t.Fatalf("prázdne signatúry: List = %d, očakávam 0 (early return bez DB čítania)", env.patterns.listCount())
	}
	if env.funnel.fastPath.len() != 0 {
		t.Fatal("prázdne signatúry: žiadny known-critical mark")
	}
	if got := env.trigger.count(); got != 0 {
		t.Fatalf("prázdne signatúry: trigger = %d, očakávam 0", got)
	}
}

// -- wiring: lookup beží pri vzniku NOVEJ kopy (cez recomputeTick) ------------

// TestFastPathLookupRunsAtNewClusterBirth — integrácia: po L3 ticku, kde vznikne
// NOVÁ kopa a člen niesol fingerprint matchujúci aktivovaný vzor → fast-path
// lookup sa spustil (registry mark). Overuje wiring mergeGroup→fastPathLookup,
// nie počet triggerov (runInvestigateStage triggeruje ten istý cluster tiež).
func TestFastPathLookupRunsAtNewClusterBirth(t *testing.T) {
	ctx := t.Context()
	env := newFastPathEnv(t, true, humanPattern("placeholder", 0.99))
	env.twoCorrelatingEvents(ctx)
	// signature = skutočný per-finding fingerprint člena (kanonická jednotka)
	env.patterns.setSignature(env.memberSignature(t))

	env.funnel.recomputeTick(ctx, nowFixture)

	if _, nMembers := env.clusters.counts(); nMembers != 2 {
		t.Fatalf("členovia kôp = %d, očakávam 2 (nová kopa z 2 korelujúcich)", nMembers)
	}
	if env.funnel.fastPath.len() != 1 {
		t.Fatalf("nová kopa + match: known-critical = %d, očakávam 1 (lookup pri vzniku novej kopy)", env.funnel.fastPath.len())
	}
}

// -- notify wiring: KnownCriticalPattern z funnel stavu do tierInputFor ------

// TestTierInputForKnownCriticalPatternFromFastPath — known-critical klastre z
// fast-path registra (funnel stav) sa prenesie do tierInputFor.KnownCriticalPattern
// (nahrádza hardcoded false). A Gate → Tier1 emitted keď je flag ON (fast-path
// vetva, precedencia 7, bez čakania na PROVEN verdikt = okamžitá Tier 1).
func TestTierInputForKnownCriticalPatternFromFastPath(t *testing.T) {
	reg := newFastPathRegistry()
	reg.mark("c1")
	w := notifyTierWiring{
		knownPattern: func(_ context.Context, clusterID string) bool { return reg.isKnown(clusterID) },
		fastPath:     true,
		now:          fixedNow(time.Date(2026, 9, 13, 10, 0, 0, 0, time.UTC)),
	}
	in := w.tierInputFor(context.Background(), "inv-1", domain.NotificationContext{
		ClusterID: "c1", MaxSeverity: domain.SeverityCritical,
	})
	if !in.KnownCriticalPattern {
		t.Fatal("known-critical klastre z fast-path musí dať KnownCriticalPattern=true")
	}
	if !in.FastPathEnabled {
		t.Fatal("fast-path flag sa musí preniesť (inak by vetva bola inertná)")
	}
	d := notify.Gate(in)
	if d.Tier != notify.Tier1 || d.Result != notify.ResultEmitted {
		t.Fatalf("fast-path match + flag on = tier1 emitted, got %+v", d)
	}
}

// TestTierInputForKnownCriticalPatternEmptyRegistry — prázdny fast-path
// registrátor (žiadny match) → KnownCriticalPattern=false → byte-identické so
// súčasným hardcoded false (regresia nula).
func TestTierInputForKnownCriticalPatternEmptyRegistry(t *testing.T) {
	reg := newFastPathRegistry()
	w := notifyTierWiring{
		knownPattern: func(_ context.Context, clusterID string) bool { return reg.isKnown(clusterID) },
		fastPath:     true,
		now:          fixedNow(time.Now()),
	}
	in := w.tierInputFor(context.Background(), "inv-1", domain.NotificationContext{ClusterID: "c1"})
	if in.KnownCriticalPattern {
		t.Fatal("prázdny fast-path registrátor = KnownCriticalPattern=false (regresia nula)")
	}
	if notify.Gate(in).Tier == notify.Tier1 {
		t.Fatal("bez matchu nesmie byť tier1")
	}
}

// TestFastPathFlagOffNoTier1EvenWithMatch — double-gate: aj keď registry nesie
// known-critical mark, flag OFF (FastPathEnabled=false) v Decide vetve = žiadny
// Tier 1 (AK-502-1: fast-path nesmie byť zapnutý implicitne).
func TestFastPathFlagOffNoTier1EvenWithMatch(t *testing.T) {
	reg := newFastPathRegistry()
	reg.mark("c1")
	w := notifyTierWiring{
		knownPattern: func(_ context.Context, clusterID string) bool { return reg.isKnown(clusterID) },
		fastPath:     false, // flag OFF
		now:          fixedNow(time.Now()),
	}
	in := w.tierInputFor(context.Background(), "inv-1", domain.NotificationContext{
		ClusterID: "c1", MaxSeverity: domain.SeverityCritical,
	})
	if !in.KnownCriticalPattern {
		t.Fatal("registry mark je prítomný → KnownCriticalPattern=true (wiring číta stav)")
	}
	if notify.Gate(in).Tier == notify.Tier1 {
		t.Fatal("flag OFF nesmie dať tier1 ani pri known-critical matchi (double-gate, AK-502-1)")
	}
}

// TestBuildTierWiringNilKnownPatternSafe — buildTierWiring (bez fn) → knownPattern
// nil → tierInputFor = false, žiadny pád (staršia montáž / test).
func TestBuildTierWiringNilKnownPatternSafe(t *testing.T) {
	// now = time.Now (nie nil) — nil by oslabil unparam kontrakt (now "always
	// receives nil" → golangci issue); test semantics na clocku nezávisí.
	w := buildTierWiring(config.Config{NotifyFastPathTier1: true}, store.Repos{}, nil, time.Now, invLogger{})
	if w.knownPattern != nil {
		t.Fatal("buildTierWiring bez fn → knownPattern nil (regresia nula)")
	}
	in := w.tierInputFor(context.Background(), "inv-1", domain.NotificationContext{ClusterID: "c1"})
	if in.KnownCriticalPattern {
		t.Fatal("nil knownPattern = KnownCriticalPattern=false")
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3 (requirement S6: buildTierWiring test caller now= time.Now — unparam remediation)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
