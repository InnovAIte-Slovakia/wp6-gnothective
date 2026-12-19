// Triage funnel — unit testy montáže (requirement).
//
// Dôkazová úloha tohto súboru: KOMPOZÍCIA, nie triage logika. Triage čisté
// funkcie (L1Route, FingerprintFinding, OnRecurrence, ShouldMerge, Score,
// AssignBands) majú vlastné testy v internal/core/triage; tu sa overuje, že
// montážny koreň volá správne seam-y v správnom poradí, perzistent správne
// pole a žiadne počítadlo ani dedup sa neriadi ticho.
//
// Všetko beží nad FAKAMI store (žiadny Docker): pravidlá fixujú aj bez DB.
// Golden replay nad reálnym Postgresom je funnel_golden_db_test.go (AC1/AC2/AC3).
// l4_golden_test.go sa nedotýka — kotví kalibráciu L4 váh.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// compile-proof: fake repository musia plniť TO ISTÉ rozhrania ako produkcia,
// inak by test testoval inú montáž než akou beží produkt.
var (
	_ store.ProblemRepository = (*fakeProblems)(nil)
	_ store.ClusterRepository = (*fakeClusters)(nil)
	_ triage.AckStore         = (*fakeAcks)(nil)
)

// ------------------------------------------------------------------ fakes --

// fakeProblems — in-memory E-02. Uchováva počty creates/updates, aby test
// rozlíšil Create od Update a odhalil, že sa dedup neopakuje ticho.
type fakeProblems struct {
	mu      sync.Mutex
	byFP    map[string]store.ProblemInstance
	byID    map[pgtype.UUID]string
	creates int
	updates int
	// sweepCandidates — kandidáti pre ListLifecycleSweepCandidates
	// CR-135-1). Produkcia ich vyberá podľa okna (store dotaz); fake ich vracia
	// priamo (test kontroluje window logiku v triage.NextStateWithin, nie v fake).
	sweepCandidates []store.ProblemInstance
}

func newFakeProblems() *fakeProblems {
	return &fakeProblems{
		byFP: map[string]store.ProblemInstance{},
		byID: map[pgtype.UUID]string{},
	}
}

func (f *fakeProblems) Create(_ context.Context, p store.ProblemInstance) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.byFP[p.Fingerprint]; dup {
		return errors.New("fake: duplicitný fingerprint")
	}
	f.byFP[p.Fingerprint] = p
	f.byID[p.ID] = p.Fingerprint
	f.creates++
	return nil
}

func (f *fakeProblems) Get(_ context.Context, id pgtype.UUID) (store.ProblemInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, ok := f.byID[id]
	if !ok {
		return store.ProblemInstance{}, store.ErrNotFound
	}
	return f.byFP[fp], nil
}

func (f *fakeProblems) GetByFingerprint(_ context.Context, fingerprint string) (store.ProblemInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byFP[fingerprint]
	if !ok {
		return store.ProblemInstance{}, store.ErrNotFound
	}
	return p, nil
}

func (f *fakeProblems) Update(_ context.Context, p store.ProblemInstance) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.byFP[p.Fingerprint]; !ok {
		return store.ErrNotFound
	}
	f.byFP[p.Fingerprint] = p
	f.updates++
	return nil
}

func (f *fakeProblems) Delete(_ context.Context, id pgtype.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, ok := f.byID[id]
	if !ok {
		return store.ErrNotFound
	}
	delete(f.byFP, fp)
	delete(f.byID, id)
	return nil
}

func (f *fakeProblems) ListByState(_ context.Context, state string, limit int32) ([]store.ProblemInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ProblemInstance
	for _, p := range f.byFP {
		if p.State == state {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Fingerprint < out[j].Fingerprint })
	return capList(out, limit), nil
}

// ListByStates — viacstavový výber (requirement S6): zrkadlí produkčnú semantiku
// (store repo_problem.go) — vracia kopy v niektorom z uvedených stavov.
func (f *fakeProblems) ListByStates(_ context.Context, states []string, limit int32) ([]store.ProblemInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	want := make(map[string]struct{}, len(states))
	for _, s := range states {
		want[s] = struct{}{}
	}
	var out []store.ProblemInstance
	for _, p := range f.byFP {
		if _, ok := want[p.State]; ok {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Fingerprint < out[j].Fingerprint })
	return capList(out, limit), nil
}

func (f *fakeProblems) UpdateState(_ context.Context, id pgtype.UUID, state string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, ok := f.byID[id]
	if !ok {
		return store.ErrNotFound
	}
	p := f.byFP[fp]
	p.State = state
	f.byFP[fp] = p
	return nil
}

// UpdateStateGuarded — zrkadlí produkčnú semantiku (#139): zápis prebehne
// len ak je stav v store stále expected (CAS); neznáme ID aj state-mismatch
// → (false, nil) — "prechod sa nekonal", volajúci (sweep) skipuje bez auditu.
func (f *fakeProblems) UpdateStateGuarded(_ context.Context, id pgtype.UUID, expected, state string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, ok := f.byID[id]
	if !ok {
		return false, nil
	}
	p := f.byFP[fp]
	if p.State != expected {
		return false, nil
	}
	p.State = state
	f.byFP[fp] = p
	return true, nil
}

func (f *fakeProblems) ListLifecycleSweepCandidates(context.Context, time.Time, time.Duration) ([]store.ProblemInstance, error) {
	return f.sweepCandidates, nil
}

// ListPercentileBase — tá istá semantika ako produkcia: resolved mimo,
// last_seen starší ako okno mimo (repo_problem.go percentilový dotaz).
func (f *fakeProblems) ListPercentileBase(_ context.Context, since time.Time) ([]store.ProblemInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ProblemInstance
	for _, p := range f.byFP {
		if p.State == string(domain.ProblemResolved) || p.LastSeen.Before(since) {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Fingerprint < out[j].Fingerprint })
	return out, nil
}

func (f *fakeProblems) UpdatePriorityScore(_ context.Context, id pgtype.UUID, score float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	fp, ok := f.byID[id]
	if !ok {
		return store.ErrNotFound
	}
	p := f.byFP[fp]
	v := score
	p.PriorityScore = &v
	f.byFP[fp] = p
	return nil
}

func (f *fakeProblems) CountQueue(context.Context) (int64, error) { return 0, nil }
func (f *fakeProblems) CountQueueSplit(context.Context) (store.QueueSplit, error) {
	return store.QueueSplit{}, nil
}

func (f *fakeProblems) ListQueueOldest(context.Context, int32) ([]store.ProblemInstance, error) {
	return nil, nil
}

func (f *fakeProblems) CountCreatedBetween(context.Context, time.Time, time.Time) (int64, error) {
	return 0, nil
}

// snapshot — utriedená kópia obsahu (testy naň siahajú po skončení volania
// funnela, zámok v fake je poistka proti race detectoru).
func (f *fakeProblems) snapshot() []store.ProblemInstance {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.ProblemInstance, 0, len(f.byFP))
	for _, p := range f.byFP {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Fingerprint < out[j].Fingerprint })
	return out
}

func (f *fakeProblems) callCounts() (creates, updates int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.updates
}

// fakeClusters — in-memory E-03/E-03b. AddMember drží idempotentnú sémantiku
// ON CONFLICT DO NOTHING (repo_problem.go:500); bez toho by opakovaný tick
// vyzeral ako nové merge a AC3 sa nedal dokázať.
type fakeClusters struct {
	mu       sync.Mutex
	clusters map[pgtype.UUID]store.ProblemCluster
	members  map[pgtype.UUID][]pgtype.UUID
	adds     int
}

func newFakeClusters() *fakeClusters {
	return &fakeClusters{
		clusters: map[pgtype.UUID]store.ProblemCluster{},
		members:  map[pgtype.UUID][]pgtype.UUID{},
	}
}

func (c *fakeClusters) Create(_ context.Context, cl store.ProblemCluster) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clusters[cl.ID] = cl
	return nil
}

func (c *fakeClusters) Get(_ context.Context, id pgtype.UUID) (store.ProblemCluster, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cl, ok := c.clusters[id]
	if !ok {
		return store.ProblemCluster{}, store.ErrNotFound
	}
	return cl, nil
}

func (c *fakeClusters) Update(_ context.Context, cl store.ProblemCluster) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.clusters[cl.ID]; !ok {
		return store.ErrNotFound
	}
	c.clusters[cl.ID] = cl
	return nil
}

func (c *fakeClusters) Delete(_ context.Context, id pgtype.UUID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.clusters, id)
	delete(c.members, id)
	return nil
}

func (c *fakeClusters) List(_ context.Context, limit int32) ([]store.ProblemCluster, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.ProblemCluster, 0, len(c.clusters))
	for _, cl := range c.clusters {
		out = append(out, cl)
	}
	return capList(out, limit), nil
}

func (c *fakeClusters) AddMember(_ context.Context, m store.ClusterMember) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.adds++
	for _, id := range c.members[m.ClusterID] {
		if id == m.ProblemInstanceID {
			return nil // idempotentné: nový člen pridaný NEbol
		}
	}
	c.members[m.ClusterID] = append(c.members[m.ClusterID], m.ProblemInstanceID)
	return nil
}

func (c *fakeClusters) RemoveMember(_ context.Context, clusterID, problemInstanceID pgtype.UUID) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var keep []pgtype.UUID
	for _, id := range c.members[clusterID] {
		if id != problemInstanceID {
			keep = append(keep, id)
		}
	}
	c.members[clusterID] = keep
	return nil
}

func (c *fakeClusters) ListMembers(_ context.Context, clusterID pgtype.UUID) ([]store.ClusterMember, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]store.ClusterMember, 0, len(c.members[clusterID]))
	for _, id := range c.members[clusterID] {
		out = append(out, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: id})
	}
	return out, nil
}

func (c *fakeClusters) ListClustersForInstance(_ context.Context, problemInstanceID pgtype.UUID, limit int32) ([]store.ProblemCluster, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []store.ProblemCluster
	for cid, ids := range c.members {
		for _, id := range ids {
			if id == problemInstanceID {
				out = append(out, c.clusters[cid])
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Category < out[j].Category })
	return capList(out, limit), nil
}

func (c *fakeClusters) MemberCount(_ context.Context, clusterID pgtype.UUID) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(len(c.members[clusterID])), nil
}

// counts — počet kôp a počet členov v nich (deterministický podklad pre
// porovnania v testoch).
func (c *fakeClusters) counts() (nClusters, nMembers int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, ids := range c.members {
		n += len(ids)
	}
	return len(c.clusters), n
}

// addCalls — počet volaní AddMember vrátane idempotentných. Líši sa od
// MembersCount práve tým, že počítá aj zápis, ktorý úložište zahodilo
// (ON CONFLICT DO NOTHING) — preto dokazuje, odkiaľ idempotencia pochádza.
func (c *fakeClusters) addCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adds
}

// fakeAcks — triage.AckStore s jedným živým ack (test mut vetvy). Stats/
// Notifier/Counter ostávajú nil: baseline aj revalidácia sú nil-safe
// (flowack.go baselineFor), mute rozhodnutie to nemení.
type fakeAcks struct {
	mu  sync.Mutex
	rec triage.AckRecord
}

func (a *fakeAcks) Create(_ context.Context, rec triage.AckRecord) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rec = rec
	return "ack-1", nil
}

func (a *fakeAcks) ListActive(_ context.Context, now time.Time) ([]triage.AckRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rec.ID == "" || !a.rec.ExpiresAt.After(now) {
		return nil, nil
	}
	return []triage.AckRecord{a.rec}, nil
}

func (a *fakeAcks) Delete(_ context.Context, _ string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rec = triage.AckRecord{}
	return nil
}

func capList[T any](in []T, limit int32) []T {
	if limit > 0 && int(limit) < len(in) {
		return in[:limit]
	}
	return in
}

// ------------------------------------------------------------- fixtúry -----

// nowFixture — pevný "teraz" testov (determinizmus bez spánkov, precedens
// pitfall note: Now ako vstup, nie globálny stav).
var nowFixture = time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)

func evAt(flow string, ft domain.FlowType, ts time.Time, findings ...domain.Finding) domain.OrbitEvent {
	return domain.OrbitEvent{
		Timestamp:   ts,
		Flow:        flow,
		FlowType:    ft,
		Source:      "LOKI",
		Status:      "anomalies_found",
		MaxSeverity: domain.SeverityHigh,
		Summary:     "summary of " + flow,
		Findings:    findings,
	}
}

func findingTextFixture(sev domain.Severity, desc string) domain.Finding {
	return domain.Finding{Severity: sev, Description: desc, Evidence: "evidence"}
}

// funnelConfigFixture — config s TRIEDEMI kanálov z config defaultov (CSV
// reťazce, nie DefaultL1Channels — test tak nezávisle viaže obe strany,
// rovnako ako TestL1RouteDefaults v triage).
func funnelConfigFixture() config.Config {
	cfg := depsTestConfig()
	cfg.TriageTestFlows = splitCSV(config.DefaultTriageTestFlows)
	cfg.TriageConditionFlows = splitCSV(config.DefaultTriageConditionFlows)
	cfg.TriageNoisyFlows = splitCSV(config.DefaultTriageNoisyFlows)
	cfg.TriageNoisePenalty = config.DefaultTriageNoisePenalty
	return cfg
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// funnelEnv — zložená montáž: fake repository + zdieľaný StateTracker +
// (voliteľne) živá telemeteria s scrape endpointom z tej istej montáže
// (newBareTarget — rovnaký transport ako main.serve).
type funnelEnv struct {
	problems *fakeProblems
	clusters *fakeClusters
	tracker  *triage.StateTracker
	target   *scrapeTarget
	metrics  *telemetry.Metrics
	funnel   *funnel
}

type funnelOpts struct {
	// metrics — namonit živú telemetriu a napojiť funnel na NewMetrics; testy
	// počítadiel musia true (inak by nil metrics ticho skryl chýbajúci Add).
	metrics bool
	// ack — živý *triage.FlowAck (mut vetva); nil = bez mute rozhodovania.
	ack *triage.FlowAck
	// channels — nil → DefaultL1Channels (kotva configu).
	channels *triage.L1Channels
}

func newFunnelEnv(t *testing.T, o funnelOpts) *funnelEnv {
	t.Helper()
	ch := triage.DefaultL1Channels()
	if o.channels != nil {
		ch = *o.channels
	}
	env := &funnelEnv{
		problems: newFakeProblems(),
		clusters: newFakeClusters(),
		tracker: triage.NewStateTracker(triage.StateTrackerConfig{
			SilenceAfter: 5 * time.Minute,
			Now:          func() time.Time { return nowFixture },
		}),
	}
	if o.metrics {
		env.target = newBareTarget(t)
		m, err := telemetry.NewMetrics(env.target.tel.Meter())
		if err != nil {
			t.Fatalf("telemetry.NewMetrics: %v", err)
		}
		env.metrics = m
	}
	env.funnel = newFunnel(ch, env.tracker, o.ack,
		store.Repos{Problems: env.problems, Clusters: env.clusters},
		env.metrics, discardLogger())
	return env
}

// newMutedAck — FlowAck s obnoveným ackom pre flow (Restore cesta, nie
// Acknowledge: funnel kontrakt viaže "montáž volá Restore pred štartom").
func newMutedAck(t *testing.T, flow string) *triage.FlowAck {
	t.Helper()
	acks := &fakeAcks{rec: triage.AckRecord{
		ID: "ack-1", Flow: flow, TTLHours: 24,
		CreatedBy: "ops", ExpiresAt: nowFixture.Add(24 * time.Hour),
	}}
	ack := triage.NewFlowAck(
		triage.FlowAckConfig{TTLMaxHours: 168, Now: func() time.Time { return nowFixture }},
		triage.FlowAckDeps{Acks: acks, Logger: discardLogger()},
	)
	if err := ack.Restore(t.Context()); err != nil {
		t.Fatalf("flowack Restore: %v", err)
	}
	return ack
}

// counters — scrape reálnej expozície (nie SDK dát pred exportom) + parsování.
func (e *funnelEnv) counters(t *testing.T) exposition {
	t.Helper()
	if e.target == nil {
		t.Fatal("counters: fixtúra bez telemetrie — nastav funnelOpts{metrics: true}")
	}
	return parseExposition(t, e.target.scrape(t))
}

// counterTotal — súčet všetkých sérií family (L1/L3 počítadlá majú nulový
// business label, L4 bands má bounded band → sčítanie je správne).
func counterTotal(t *testing.T, ex exposition, name string) float64 {
	t.Helper()
	var sum float64
	for _, s := range ex.samplesNamed(name) {
		sum += s.value
	}
	return sum
}

// counterWithBand — hodnota jednej band série (bounded label, nie kardia).
func counterWithBand(t *testing.T, ex exposition, name, band string) float64 {
	t.Helper()
	var sum float64
	for _, s := range ex.samplesNamed(name) {
		if s.labels["band"] == band {
			sum += s.value
		}
	}
	return sum
}

// --------------------------------------------------------------- testy -----

// TestFunnelL1Branches — tri vetvy L1: TEST → blacklist (žiadny problém),
// CONDITION → zdieľaný StateTracker + counter, LLM s 2 findings → 2 inštancie
// (per-finding granularita, fingerprint.go:149).
func TestFunnelL1Branches(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{metrics: true})

	env.funnel.processEvent(ctx, evAt("tempo_sydafa_generator_test_js", domain.FlowTypeJS, nowFixture,
		findingTextFixture(domain.SeverityMedium, "host db-1.example.com ECONNREFUSED")))
	env.funnel.processEvent(ctx, evAt("prometheus_node_health", domain.FlowTypeCondition, nowFixture))
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "litellm ECONNREFUSED host api.example.com"),
		findingTextFixture(domain.SeverityLow, "redis timeout 10.0.0.7")))

	if got := len(env.problems.snapshot()); got != 2 {
		t.Errorf("problem_instance = %d, očakávam 2 (per-finding, jeden event)", got)
	}
	if n, _ := env.clusters.counts(); n > 0 {
		t.Error("L1 nesmie zakladať kopy — to je výhradne L3 tick")
	}
	flows := env.tracker.ListFlows()
	if len(flows) != 1 || flows[0].Name != "prometheus_node_health" {
		t.Errorf("StateTracker inventár = %v, očakávam jeden CONDITION flow (zdroj AC2)", flows)
	}

	ex := env.counters(t)
	want := map[string]float64{
		telemetry.MetricFunnelL1RoutedTotal:    1,
		telemetry.MetricFunnelL1ConditionTotal: 1,
		telemetry.MetricFunnelL1BlacklistTotal: 1,
	}
	for name, w := range want {
		if got := counterTotal(t, ex, name); got != w {
			t.Errorf("%s = %v, očakávam %v", name, got, w)
		}
	}
	// L1 nesmie siaľať po L3/L4 počítadlách (kompozičné pravidlo poradia).
	if got := counterTotal(t, ex, telemetry.MetricFunnelL3MergedTotal); got != 0 {
		t.Errorf("%s = %v po L1, očakávam 0", telemetry.MetricFunnelL3MergedTotal, got)
	}
}

// TestFunnelMutedFlowCreatesNoProblem — acknutý flow: eventy sa počítajú,
// problem instances NIE (F-203 "mute nič nestráca").
func TestFunnelMutedFlowCreatesNoProblem(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{metrics: true, ack: newMutedAck(t, "loki_app_logs")})

	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "litellm ECONNREFUSED host api.example.com")))

	if !env.funnel.flowAck.Muted("loki_app_logs") {
		t.Fatal("flow nemá byť utlmený — test by nič nedokazoval")
	}
	if got := len(env.problems.snapshot()); got != 0 {
		t.Errorf("utlmený flow vytvoril %d problémov, očakávam 0", got)
	}
	if got := counterTotal(t, env.counters(t), telemetry.MetricFunnelL1RoutedTotal); got != 1 {
		t.Errorf("%s = %v pri mute, očakávam 1 (routed sa počíta aj utlmený)",
			telemetry.MetricFunnelL1RoutedTotal, got)
	}
}

// TestFunnelRecurrenceUpdatesNotDuplicates — ten istý finding dvakrát =
// JEDNA inštancia s recurrence_count 1 (identita = fingerprint).
func TestFunnelRecurrenceUpdatesNotDuplicates(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "litellm ECONNREFUSED host api.example.com"))
	env.funnel.processEvent(ctx, ev)
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM,
		nowFixture.Add(time.Minute), ev.Findings...))

	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1 (dedup podľa fingerprintu)", len(rows))
	}
	if rows[0].RecurrenceCount != 1 {
		t.Errorf("recurrence_count = %d, očakávam 1 (OnRecurrence increment)", rows[0].RecurrenceCount)
	}
	if rows[0].State != funnelStateActive {
		t.Errorf("state = %q, očakávam %q", rows[0].State, funnelStateActive)
	}
	if creates, updates := env.problems.callCounts(); creates != 1 || updates != 1 {
		t.Errorf("creates/updates = %d/%d, očakávam 1/1", creates, updates)
	}
	if rows[0].LastSeen.Before(rows[0].FirstSeen) {
		t.Error("last_seen pred first_seen — recidíva nesmie posunúť čas pozadu")
	}
}

// TestFunnelRecurrenceOverflowFailsFast — G115 guard (gosec v2.29.0, CWE-190):
// rec_count na MaxInt32 je jediné miesto, kde int32(out.Recurrence) môže
// pretiecť — OnRecurrence pripočíta jednotku bez kontroly. Funnel MUSÍ zlyhať
// hlásene a MUSÍ nechať perzistenciu nedotknutú: tichá záporná hodnota by
// klamlivo rozhodovala L4 skóre aj stale hranicu (§4.1, F-206).
func TestFunnelRecurrenceOverflowFailsFast(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "litellm ECONNREFUSED host api.example.com"))
	env.funnel.processEvent(ctx, ev)
	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1", len(rows))
	}
	row := rows[0]
	row.RecurrenceCount = math.MaxInt32
	if err := env.problems.Update(ctx, row); err != nil {
		t.Fatalf("seed rec_count = MaxInt32 zlyhal: %v", err)
	}
	_, updatesBefore := env.problems.callCounts()

	err := env.funnel.upsertOne(ctx, ev, row.Fingerprint,
		decodeAnchors(row.Anchors), row.SeverityMedian)
	if err == nil {
		t.Fatal("upsertOne prešla pri rec_count = MaxInt32, očakávam chybu G115 guardu")
	}
	if !strings.Contains(err.Error(), "mimo rozsahu int32") {
		t.Errorf("chyba = %v, očakávam „mimo rozsahu int32“ (zlyhanie musí byť identifikovateľné)", err)
	}
	if _, updates := env.problems.callCounts(); updates != updatesBefore {
		t.Errorf("updates = %d, očakávam %d — guard musí zlyhať SKÔR, ako niečo perzistuje",
			updates, updatesBefore)
	}
	if got := env.problems.snapshot()[0].RecurrenceCount; got != math.MaxInt32 {
		t.Errorf("recurrence_count = %d, očakávam %d (perzistencia nesmie byť dotknutá)",
			got, int32(math.MaxInt32))
	}
}

// TestFunnelSeverityEscalationKeepsHeavier — recidíva s ľahšou severitou nesmie
// stiahnuť severity_median dole (eskálácia nesmie zmiznúť).
func TestFunnelSeverityEscalationKeepsHeavier(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityCritical, "litellm ECONNREFUSED host api.example.com")))
	// ten istý finding text, ľahšia severita → tá istá identita, iná severita
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM,
		nowFixture.Add(time.Minute),
		findingTextFixture(domain.SeverityLow, "litellm ECONNREFUSED host api.example.com")))

	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1", len(rows))
	}
	if got := rows[0].SeverityMedian.String; got != string(domain.SeverityCritical) {
		t.Errorf("severity_median = %q, očakávam %q (maxSeverity)",
			got, domain.SeverityCritical)
	}
	// zmena severity posúva kotvu last_change (F-206 staleness komponent)
	if rows[0].LastChange.IsZero() {
		t.Error("last_change nulová pri zmene severity — kotva sa neposunula")
	}
}

// TestFunnelAnchorsNeverLiteralNull — anchors perzistujeme prázdne ako [],
// nie SQL null: L3/L4 decodery a digest query počítajú s poľom. Fixtúra je
// zámerne BEZ flow: od by anchorless finding s flow dostal `proc`
// kotvu (anchors by neboli prázdne) — prázdne pole sa týka len zdrojov bez
// flow identity.
func TestFunnelAnchorsNeverLiteralNull(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	env.funnel.processEvent(ctx, evAt("", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityMedium, "žiadne entity v tomto texte")))

	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1", len(rows))
	}
	if string(rows[0].Anchors) != "[]" {
		t.Errorf("anchors = %q, očakávam [] (prázdne pole, nie literal null)", string(rows[0].Anchors))
	}
}

// TestFunnelAnchorsWithProcNeverLiteralNull — druhá polovica pôvodného
// null-guardu (rozdelenie v S2.5 #165): finding s flow nesie `proc` kotvu —
// perzistovaná hodnota musí byť PLATNÉ JSON pole s proc, nikdy literal null
// (podklad pre S3 `anchors @> proc`; F-105 identita ghost inštancií).
func TestFunnelAnchorsWithProcNeverLiteralNull(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityMedium, "žiadne entity v tomto texte")))

	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1", len(rows))
	}
	if string(rows[0].Anchors) == "null" {
		t.Fatalf("anchors = literal null — null-guard porušený (#165)")
	}
	var got []domain.Anchor
	if err := json.Unmarshal(rows[0].Anchors, &got); err != nil {
		t.Fatalf("anchors %q nie je platné JSON pole: %v", string(rows[0].Anchors), err)
	}
	if len(got) != 1 || got[0].Type != "proc" || got[0].Value != "loki-app-logs" {
		t.Errorf("anchors = %v, očakávam [proc:loki-app-logs] (flow + entity-less ⇒ proc kotva)", got)
	}
}

// TestFunnelAnchorlessUsesEventFingerprint — anchorless finding (finding-text
// anchors=∅) sa podľa decision record-001 kľúčuje na event-level
// fingerprint (ten istý, čo ide do orbit_event.fingerprint), NIE na per-finding
// fallback. Bez toho by sa v reálnych dátach rozpadol na ghost inštancie.
func TestFunnelAnchorlessUsesEventFingerprint(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "žiadne entity v tomto texte"))
	if a := triage.ExtractAnchors(domain.OrbitEvent{Findings: ev.Findings}); len(a) != 0 {
		t.Fatalf("fixtúra má anchor %v — test by nedokazoval anchorless vetvu", a)
	}

	env.funnel.processEvent(ctx, ev)
	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1", len(rows))
	}
	if want := triage.Fingerprint(ev); rows[0].Fingerprint != want {
		t.Errorf("fingerprint = %s, očakávam event-level %s (anchorless → event-fp)", rows[0].Fingerprint, want)
	}
}

// TestFunnelTwoAnchorlessFindingsMerge — dva anchorless nálezy toho istého
// eventu majú JEDEN event-level fingerprint → dedup ich zlúči do jednej
// inštancie (granularity coarsening, žiadané správanie z ADR).
func TestFunnelTwoAnchorlessFindingsMerge(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "prvý finding bez entity"),
		findingTextFixture(domain.SeverityLow, "druhý finding bez entity"))
	for _, fi := range ev.Findings {
		if a := triage.ExtractAnchors(domain.OrbitEvent{Findings: []domain.Finding{fi}}); len(a) != 0 {
			t.Fatalf("finding má anchor %v — test by nedokazoval anchorless merge", a)
		}
	}

	env.funnel.processEvent(ctx, ev)
	if creates, _ := env.problems.callCounts(); creates != 1 {
		t.Errorf("creates = %d, očakávam 1 (oba anchorless → jeden event-fp, dedup)", creates)
	}
	if got := len(env.problems.snapshot()); got != 1 {
		t.Errorf("inštancií = %d, očakávam 1 (dedup dvoch anchorless nálezov)", got)
	}
}

// TestFunnelAnchorlessReingestNoDuplicate — opakovaný ingest toho istého
// anchorless eventu nepridá inštanciu: ten istý event-fp → GetByFingerprint
// nájde existujúcu → OnRecurrence (Update), nie Create.
func TestFunnelAnchorlessReingestNoDuplicate(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "žiadne entity v tomto texte"))
	env.funnel.processEvent(ctx, ev)

	again := ev
	again.Timestamp = nowFixture.Add(time.Minute) // neskorší čas = recidíva
	env.funnel.processEvent(ctx, again)

	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1 (re-ingest toho istého anchorless eventu)", len(rows))
	}
	if creates, updates := env.problems.callCounts(); creates != 1 || updates != 1 {
		t.Errorf("creates/updates = %d/%d, očakávam 1/1 (dedup + recidíva)", creates, updates)
	}
	if rows[0].RecurrenceCount != 1 {
		t.Errorf("recurrence_count = %d, očakávam 1", rows[0].RecurrenceCount)
	}
}

// TestFunnelGhostWithFlowUsesProcAnchorPath — AK-1 (#165): ghost finding
// s flow sa kľúčuje na F-105 anchor path s `proc` kotvou (nie event-fallback
// digest) a `proc` kotva sa perzistuje do E-02 (podklad pre S3
// hasTypedAnchor+proc a AK-7 `anchors @> proc`).
func TestFunnelGhostWithFlowUsesProcAnchorPath(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("demo_pp_injection", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "žiadne entity v tomto texte"))
	if a := triage.ExtractAnchors(domain.OrbitEvent{Findings: ev.Findings}); len(a) != 0 {
		t.Fatalf("fixtúra má textový anchor %v — test by nedokazoval ghost vetvu", a)
	}

	env.funnel.processEvent(ctx, ev)
	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1", len(rows))
	}
	want := triage.FingerprintFinding(ev.Flow, ev.Summary, findingText(ev.Findings[0]))
	if rows[0].Fingerprint != want {
		t.Errorf("fingerprint = %s, očakávam proc anchor path %s", rows[0].Fingerprint, want)
	}
	var got []domain.Anchor
	if err := json.Unmarshal(rows[0].Anchors, &got); err != nil {
		t.Fatalf("anchors jsonb: %v", err)
	}
	if len(got) != 1 || got[0].Type != "proc" || got[0].Value != "demo-pp-injection" {
		t.Errorf("anchors = %v, očakávam [proc:demo-pp-injection] (proc kotva perzistovaná)", got)
	}
}

// TestFunnelAnchoredKeepsPerFindingFingerprint — anchored finding si zachováva
// per-finding fingerprint (v3 granularita); funnelová zmena sa dotýka IBA
// anchorless vetvy. Fixtúra má v summary host entitu, ktorú finding nemá, takže
// event-fp sa líši od per-finding fp a test rozlíši obe vetvy.
func TestFunnelAnchoredKeepsPerFindingFingerprint(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "redis timeout"))
	ev.Summary = "api.example.com down" // summary nesie host, ktorý finding nemá

	if a := triage.ExtractAnchors(domain.OrbitEvent{Findings: ev.Findings}); len(a) == 0 {
		t.Fatal("finding musí mať aspoň jeden anchor (svc redis), inak test nedokazuje anchored vetvu")
	}

	env.funnel.processEvent(ctx, ev)
	rows := env.problems.snapshot()
	if len(rows) != 1 {
		t.Fatalf("inštancií = %d, očakávam 1 (anchored finding)", len(rows))
	}
	perFinding := triage.FingerprintFinding(ev.Flow, ev.Summary, findingText(ev.Findings[0]))
	if rows[0].Fingerprint != perFinding {
		t.Errorf("fingerprint = %s, očakávam per-finding %s (anchored vetva ostáva v3)", rows[0].Fingerprint, perFinding)
	}
	if perFinding == triage.Fingerprint(ev) {
		t.Fatal("per-finding fp sa rovná event-fp — fixtúra nerozlíši vetvy (slabý test)")
	}
}

// TestFunnelRecomputeTickL3L4 — L3 spojí korelujúce problémy do kopy
// (idempotentne) a L4 zapíše priority_score + band počítadlo.
func TestFunnelRecomputeTickL3L4(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{metrics: true})

	// dva problémy na TOISTE host entite v 30-min okne (L3 typovaný pár
	// host↔host, correlation.go:184) + tretí na inom hoste (nekoreluje)
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-5*time.Minute),
		findingTextFixture(domain.SeverityCritical, "litellm ECONNREFUSED host node-7.example.com")))
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-2*time.Minute),
		findingTextFixture(domain.SeverityHigh, "vllm timeout ECONNREFUSED host node-7.example.com")))
	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-3*time.Minute),
		findingTextFixture(domain.SeverityLow, "redis ECONNREFUSED host node-9.example.com")))

	env.funnel.recomputeTick(ctx, nowFixture)

	nClusters, nMembers := env.clusters.counts()
	if nClusters != 1 {
		t.Errorf("kôp = %d, očakávam 1 (dvaja korelujúci + jeden singleton)", nClusters)
	}
	if nMembers != 2 {
		t.Errorf("členov kôp = %d, očakávam 2", nMembers)
	}

	rows := env.problems.snapshot()
	if len(rows) != 3 {
		t.Fatalf("inštancií = %d, očakávam 3", len(rows))
	}
	for _, p := range rows {
		if p.PriorityScore == nil {
			t.Errorf("%s: priority_score NULL po L4 ticku", p.Fingerprint[:8])
			continue
		}
		if *p.PriorityScore < 0 || *p.PriorityScore > 1 {
			t.Errorf("%s: priority_score = %v mimo <0,1>", p.Fingerprint[:8], *p.PriorityScore)
		}
	}

	ex := env.counters(t)
	if got := counterTotal(t, ex, telemetry.MetricFunnelL3MergedTotal); got != 2 {
		t.Errorf("%s = %v, očakávam 2 (dve NOVÉ zlučovacie hrany)",
			telemetry.MetricFunnelL3MergedTotal, got)
	}
	if got := counterTotal(t, ex, telemetry.MetricFunnelL4BandsTotal); got != 3 {
		t.Errorf("%s = %v, očakávam 3 (tri inštancie skórované)",
			telemetry.MetricFunnelL4BandsTotal, got)
	}

	// idempotencia: druhý tick nepridá členov ani zlučovacie hrany (AC3);
	// band počítadlo naproti tomu RASTIE (skóre sa prepočítava každý tick).
	// addCalls meria, ŽE funnel zápis skutočne zopakoval — idempotencia je
	// vlastnosť úložišťa (ON CONFLICT DO NOTHING), nie toho, že by funnel
	// zápis vynechal. Keby sme to netvrdili tu, test by nezachytil
	// „opravu“, ktorá zápis len potichu preskočí.
	addsBefore := env.clusters.addCalls()
	env.funnel.recomputeTick(ctx, nowFixture)
	if _, n2 := env.clusters.counts(); n2 != nMembers {
		t.Errorf("členovia po druhom ticku = %d, očakávam %d (idempotentné AddMember)", n2, nMembers)
	}
	if after := env.clusters.addCalls(); after <= addsBefore {
		t.Errorf("AddMember volania = %d po druhom ticku (predtým %d), očakávam viac — "+
			"idempotencia má prísť z úložišťa, nie z vynechaného zápisu", after, addsBefore)
	}
	ex2 := env.counters(t)
	if got := counterTotal(t, ex2, telemetry.MetricFunnelL3MergedTotal); got != 2 {
		t.Errorf("%s = %v po druhom ticku, očakávam 2 (idempotencia AC3)",
			telemetry.MetricFunnelL3MergedTotal, got)
	}
	if got := counterTotal(t, ex2, telemetry.MetricFunnelL4BandsTotal); got != 6 {
		t.Errorf("%s = %v po druhom ticku, očakávam 6 (3 inštancie × 2 ticky)",
			telemetry.MetricFunnelL4BandsTotal, got)
	}
	// label band je bounded: žiadny flow/UUID label sa nesmie objaviť
	for _, s := range ex2.samplesNamed(telemetry.MetricFunnelL4BandsTotal) {
		if _, bad := s.labels["flow"]; bad {
			t.Errorf("séria %s má flow label (kardinalita), očakávam len band", telemetry.MetricFunnelL4BandsTotal)
		}
		if b := s.labels["band"]; b != "P1" && b != "P2" && b != "P3" && b != "P4" {
			t.Errorf("band label = %q, očakávam P1..P4", b)
		}
	}
	// bandy sú rozdelenie, nie duplicated counting: súčet po bandoch = total
	var byBand float64
	for _, b := range []string{"P1", "P2", "P3", "P4"} {
		byBand += counterWithBand(t, ex2, telemetry.MetricFunnelL4BandsTotal, b)
	}
	if got := counterTotal(t, ex2, telemetry.MetricFunnelL4BandsTotal); byBand != got {
		t.Errorf("súčet po bandoch = %v != total %v (časť observácií bez band labelu)", byBand, got)
	}
}

// TestFunnelMegaClusterGuardProcDedup — AK-5 (requirement S3): mega-cluster
// guard procesnej identity. 30 findings JEDNEJ flow (rôzne opisy — realita
// LLM parafráz / rôznych producentských modelov) sa dedupne zlúči na JEDINÚ
// inštanciu: identita je flow-level (`proc` kotva z flow, text do kľúča
// nevstupuje). Findings druhej flow tvoria vlastnú inštanciu a L3 korelácia
// ich NIKDY nezlúči (rôzne `proc` hodnoty = 0 cross-flow mergeov; počet kôp
// pre celý scenár ostáva ≤ 3 — v skutočnosti 0 merge-kôp, žiadny mega-klaster).
// Multi-inštančný variant hrany (30 kóp v jednej kope) pokrýva triage
// TestProcMegaClusterGuard (correlation_test.go).
func TestFunnelMegaClusterGuardProcDedup(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	const (
		n = 30
		// maxClusters — strop guardu AK-5: počet kôp nesmie s N rásť.
		maxClusters = 3
	)
	// flow A: 30 parafráz (rôzne modely/opisy) — všetky ghost findings
	// (žiadna textová entita), identita = proc:demo-pp-injection
	for i := range n {
		env.funnel.processEvent(ctx, evAt("demo_pp_injection", domain.FlowTypeLLM,
			nowFixture.Add(-time.Duration(n-i)*time.Minute),
			findingTextFixture(domain.SeverityHigh,
				fmt.Sprintf("parafráza %d: proces zlyhal bez entít (variant modelu %d)", i, i%5))))
	}
	if got := len(env.problems.snapshot()); got != 1 {
		t.Fatalf("inštancií flow A = %d po %d findings, očakávam 1 (dedup: identita je flow-level)", got, n)
	}
	// flow B: druhá procesná flow — cross-flow sa nesmie zlúčiť
	for i := range n {
		env.funnel.processEvent(ctx, evAt("demo_pp_sbvr_guardrails", domain.FlowTypeLLM,
			nowFixture.Add(-time.Duration(n-i)*time.Minute),
			findingTextFixture(domain.SeverityHigh,
				fmt.Sprintf("parafráza %d: guardrails proces zlyhal bez entít", i))))
	}
	rows := env.problems.snapshot()
	if len(rows) != 2 {
		t.Fatalf("inštancií = %d po 2×%d findings, očakávam 2 (jedna na flow)", len(rows), n)
	}
	for i, r := range rows {
		an := decodeAnchors(r.Anchors)
		if len(an) != 1 || an[0].Type != "proc" {
			t.Errorf("inštancia %d: anchors = %v, očakávam [proc:*] (ghost s flow)", i, an)
		}
	}

	// cross-flow: skutočný L3 predikát nad perzistentnými inštanciami
	if triage.ShouldMerge(l3Problem(rows[0]), l3Problem(rows[1])) {
		t.Error("cross-flow merge: dve procesné flow sa zlúčili (0 očakávaných)")
	}

	env.funnel.recomputeTick(ctx, nowFixture)
	nClusters, nMembers := env.clusters.counts()
	if nClusters > maxClusters {
		t.Errorf("kôp = %d, guard AK-5 očakáva ≤ %d (mega-cluster)", nClusters, maxClusters)
	}
	if nClusters != 0 || nMembers != 0 {
		t.Errorf("kôp/členov = %d/%d, očakávam 0/0 (rôzne proc hodnoty sa nesmú zlúčiť)",
			nClusters, nMembers)
	}
}

// TestRescoreL4PercentileBaseExcludesGhosts — percentilová populácia
// (B-135-2) je filtrovaná na inštancie s kotvou S L3 HRANOU
// (host/ip/k8s/proc — correlation.go:182-205). Po AK-4 (requirement
// B-135-2 AMENDMENT) populáciu tvoria [proc-ghost, host, k8s] = 3 inštancie:
// PROC-ANCHORED ghost (S1: finding s flow bez textových entít → `proc` kotva)
// je LEGITÍMNA populácia, nie skew (rozhodnutie majiteľa 10-11). Pravý ghost
// = zdroj BEZ flow identity (anchors=∅, digest fallback) — ten je z populácie
// VYCHÁDZA (žiadne priority_score, nerátaný do bandov).
//
// KPI PRED/AK-4 → PO/AK-4: skórované clusterovateľné inštancie 2 → 3 a
// gnothective_funnel_l4_bands_total 2 → 3 na tej istej fixtúre (proc vstúpil
// do bázy; staré čísla zodpovedali populácii [host, k8s] bez proc kotvy).
func TestRescoreL4PercentileBaseExcludesGhosts(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{metrics: true})

	// pravý ghost: zdroj bez flow identity (anchors=∅)
	ghost := evAt("", domain.FlowTypeLLM, nowFixture.Add(-5*time.Minute),
		findingTextFixture(domain.SeverityCritical, "žiadne entity v tomto texte"))
	if a := triage.ExtractAnchors(domain.OrbitEvent{Flow: ghost.Flow, Findings: ghost.Findings}); len(a) != 0 {
		t.Fatalf("fixtúra ghostu má kotvu %v — nedokazuje ghost vetvu", a)
	}
	// proc-anchored ghost (AK-4): ghost s flow → `proc` kotva → V populácii
	procGhost := evAt("demo_pp_injection", domain.FlowTypeLLM, nowFixture.Add(-4*time.Minute),
		findingTextFixture(domain.SeverityHigh, "žiadne entity v tomto texte"))
	procAnchors := triage.ExtractAnchors(domain.OrbitEvent{Flow: procGhost.Flow, Findings: procGhost.Findings})
	if len(procAnchors) != 1 || procAnchors[0].Type != "proc" {
		t.Fatalf("proc-ghost fixtúra anchors = %v, očakávam [proc:demo-pp-injection]", procAnchors)
	}
	if !hasTypedAnchor(procAnchors) {
		t.Fatal("proc kotva nie je clusterovateľná — AK-4 (hasTypedAnchor+proc) chýba")
	}
	// clusterovateľné: host a k8s kotva
	hostEv := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-3*time.Minute),
		findingTextFixture(domain.SeverityLow, "ECONNREFUSED host node-9.example.com"))
	k8sEv := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(-2*time.Minute),
		findingTextFixture(domain.SeverityMedium, `k8s deployment="checkout/web-7d4f8b9c6-x2k1p" restart`))
	anchorsOf := func(e domain.OrbitEvent) []domain.Anchor {
		return triage.ExtractAnchors(domain.OrbitEvent{Flow: e.Flow, Findings: e.Findings})
	}
	for _, e := range []domain.OrbitEvent{hostEv, k8sEv} {
		if !hasTypedAnchor(anchorsOf(e)) {
			t.Fatalf("fixtúra nemá typed kotvu: %v — nedokazuje inklúziu", anchorsOf(e))
		}
	}
	var hasK8s bool
	for _, a := range anchorsOf(k8sEv) {
		if a.Type == "k8s" {
			hasK8s = true
		}
	}
	if !hasK8s {
		t.Fatalf("k8s fixtúra nemá k8s kotvu — nedokazuje inklúziu k8s")
	}

	env.funnel.processEvent(ctx, ghost)
	env.funnel.processEvent(ctx, procGhost)
	env.funnel.processEvent(ctx, hostEv)
	env.funnel.processEvent(ctx, k8sEv)
	env.funnel.recomputeTick(ctx, nowFixture)

	rows := env.problems.snapshot()
	if len(rows) != 4 {
		t.Fatalf("inštancií = %d, očakávam 4 (ghost + proc-ghost + host + k8s)", len(rows))
	}
	ghostFP := triage.Fingerprint(ghost)
	var clusterableScored, procScored int
	for _, r := range rows {
		if r.Fingerprint == ghostFP {
			if r.PriorityScore != nil {
				t.Errorf("pravý ghost (bez flow identity) má priority_score — bola zarátaný do percentilovej populácie (issue #135 B-135-2)")
			}
			continue
		}
		if r.PriorityScore == nil {
			t.Errorf("clusterovateľná inštancia %s nemá priority_score — filter ju vyradil omylom", r.Fingerprint[:8])
			continue
		}
		// NaN/zero guard (pitfall note): skóre ostáva v <0,1> aj po filtri.
		if *r.PriorityScore < 0 || *r.PriorityScore > 1 {
			t.Errorf("%s: priority_score = %v mimo <0,1> (clamp01 guard rozbitý)", r.Fingerprint[:8], *r.PriorityScore)
		}
		for _, a := range decodeAnchors(r.Anchors) {
			if a.Type == "proc" {
				procScored++
			}
		}
		clusterableScored++
	}
	if procScored != 1 {
		t.Errorf("skórované proc-anchored inštancie = %d, očakávam 1 (AK-4: proc v percentilovej populácii)", procScored)
	}
	if clusterableScored != 3 {
		t.Errorf("skórované clusterovateľné inštancie = %d, očakávam 3 (proc + host + k8s)", clusterableScored)
	}

	// P1/P2 počítadlo rastie len o clusterovateľné (pravé ghosty sa nerátajú).
	if got := counterTotal(t, env.counters(t), telemetry.MetricFunnelL4BandsTotal); got != 3 {
		t.Errorf("%s = %v, očakávam 3 (proc + host + k8s skórované; ghost bez flow vyradený)",
			telemetry.MetricFunnelL4BandsTotal, got)
	}
}

// TestRescoreL4EmptyBaseAfterGhostFilterSafe — keď fronta obsahuje samé
// ghost inštancie, filter zreže percentilovú populáciu na prázdnu množinu. rescoreL4
// musí ostať čistý no-op: žiadny zápis skóre, žiadny band, žiadny panic/NaN z
// delenia nulou (guard pre prázdnu populáciu po filtri, pitfall note).
// Fixtúra: ghosty BEZ flow identity (anchors=∅) — ghost s flow nesie `proc`
// kotvu a po AK-4 (#165) PATRÍ do populácie, takže all-ghost stav dokazujú
// len zdroje bez flow (S2.5 precedens: null-guard rozdelený podľa flow).
func TestRescoreL4EmptyBaseAfterGhostFilterSafe(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{metrics: true})

	// dva nezávislé pravé ghosty (bez flow identity → rôzne digest fp, dedup
	// ich nezlúči)
	for i, txt := range []string{"žiadne entity v tomto texte", "ani tu niet entity"} {
		env.funnel.processEvent(ctx, evAt("", domain.FlowTypeLLM,
			nowFixture.Add(-time.Duration(i)*time.Minute), findingTextFixture(domain.SeverityLow, txt)))
	}
	if got := len(env.problems.snapshot()); got != 2 {
		t.Fatalf("inštancií = %d, očakávam 2 ghosty", got)
	}
	// poistka: obe inštancie sú naozaj ghosty (žiadna typovaná kotva)
	for _, r := range env.problems.snapshot() {
		if hasTypedAnchor(decodeAnchors(r.Anchors)) {
			t.Fatalf("inštancia %s má typed kotvu — fixtúra nedokazuje all-ghost scenár", r.Fingerprint[:8])
		}
	}

	env.funnel.recomputeTick(ctx, nowFixture)

	for _, r := range env.problems.snapshot() {
		if r.PriorityScore != nil {
			t.Errorf("ghost %s dostal priority_score — prázdna populácia po filtri ho skórovala", r.Fingerprint[:8])
		}
	}
	if got := counterTotal(t, env.counters(t), telemetry.MetricFunnelL4BandsTotal); got != 0 {
		t.Errorf("%s = %v, očakávam 0 (samé ghosty → prázdna populácia po filtri, žiadne skórovanie)",
			telemetry.MetricFunnelL4BandsTotal, got)
	}
}

// TestFunnelRecurrenceKeepsPriorityScore — Update prepisuje aj priority_score;
// recidíva po L4 ticku NESMIE skóre vynulovať (inak by digest stratil prioritu).
func TestFunnelRecurrenceKeepsPriorityScore(t *testing.T) {
	ctx := t.Context()
	env := newFunnelEnv(t, funnelOpts{})

	ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "litellm ECONNREFUSED host api.example.com"))
	env.funnel.processEvent(ctx, ev)
	env.funnel.recomputeTick(ctx, nowFixture)

	before := env.problems.snapshot()[0]
	if before.PriorityScore == nil {
		t.Fatal("pred recidívou musí byť skóre zapísané")
	}

	env.funnel.processEvent(ctx, evAt("loki_app_logs", domain.FlowTypeLLM,
		nowFixture.Add(time.Minute), ev.Findings...))

	after := env.problems.snapshot()[0]
	if after.PriorityScore == nil {
		t.Fatal("recidíva zmazala priority_score (Update prepísal stĺpec na NULL)")
	}
	if *after.PriorityScore != *before.PriorityScore {
		t.Errorf("skóre = %v, očakávam %v (recidíva skóre neprepočítava)",
			*after.PriorityScore, *before.PriorityScore)
	}
	if after.RecurrenceCount != 1 {
		t.Errorf("recurrence_count = %d, očakávam 1", after.RecurrenceCount)
	}
}

// TestFunnelNoisePenaltyReachesL4 — noisy flow (regex_error_scanner) musí
// dostať penalty v L4, inak je "L1 tagne, L4 aplikuje" (rozhodnutie U1) len
// tvrdenie. Porovnávame dva TICKY: s kanálmi bez noisy flowa a s ním.
func TestFunnelNoisePenaltyReachesL4(t *testing.T) {
	ctx := t.Context()
	scoreFor := func(t *testing.T, noisy []string) float64 {
		t.Helper()
		ch := triage.DefaultL1Channels()
		ch.NoisyFlows = noisy
		env := newFunnelEnv(t, funnelOpts{channels: &ch})
		env.funnel.processEvent(ctx, evAt("regex_error_scanner", domain.FlowTypeOther, nowFixture,
			findingTextFixture(domain.SeverityHigh, "postgres ECONNREFUSED host api.example.com")))
		env.funnel.recomputeTick(ctx, nowFixture)
		rows := env.problems.snapshot()
		if len(rows) != 1 || rows[0].PriorityScore == nil {
			t.Fatalf("fixtúra sa nenaskladala: %+v", rows)
		}
		return *rows[0].PriorityScore
	}

	withPenalty := scoreFor(t, []string{"regex_error_scanner"})
	withoutPenalty := scoreFor(t, nil)

	if withPenalty >= withoutPenalty {
		t.Errorf("penalty neaplikovala: so %v, bez %v (očakávam so < bez)",
			withPenalty, withoutPenalty)
	}
	if delta := withoutPenalty - withPenalty; delta < 0.25 || delta > 0.35 {
		t.Errorf("rozdiel = %v, očakávam ~0.3 (NoisePenalty priamu odčítanie)", delta)
	}
}

// TestFunnelRunProcessesAndDrains — worker spracuje aj eventy odoslané pred
// zrušením ctx (drain), žiadny perzistentný event neostane v kanáli
// (graceful shutdown, scope item 6).
func TestFunnelRunProcessesAndDrains(t *testing.T) {
	env := newFunnelEnv(t, funnelOpts{})
	f := env.funnel

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.Run(ctx)
	}()

	const n = 12
	for i := range n {
		ev := evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture.Add(time.Duration(i)*time.Minute),
			findingTextFixture(domain.SeverityHigh,
				fmt.Sprintf("litellm ECONNREFUSED host api-%02d.example.com", i)))
		if err := f.Submit(ctx, []domain.OrbitEvent{ev}); err != nil {
			t.Fatalf("Submit %d: %v", i, err)
		}
	}
	cancel() // eventy v buffere musia prežiť cez drain
	wg.Wait()

	if creates, _ := env.problems.callCounts(); creates != n {
		t.Errorf("creates = %d, očakávam %d (drain musí dočítať buffer)", creates, n)
	}
	if got := len(env.problems.snapshot()); got != n {
		t.Errorf("inštancií = %d, očakávam %d (dedup po distinct fingerprintoch)", got, n)
	}
}

// TestFunnelSubmitFailsAfterCancel — Submit po zrušení ctx vráti chybu
// (ingest ju loguje ako pod-count funnela, nie stratu dát).
func TestFunnelSubmitFailsAfterCancel(t *testing.T) {
	env := newFunnelEnv(t, funnelOpts{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := env.funnel.Submit(ctx, []domain.OrbitEvent{evAt("loki_app_logs", domain.FlowTypeLLM, nowFixture,
		findingTextFixture(domain.SeverityHigh, "litellm ECONNREFUSED host api.example.com"))})
	if err == nil {
		t.Fatal("Submit po cancel musel vrátiť chybu (inak by ingest nevedel o pod-count)")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("chyba = %v, očakávam context.Canceled", err)
	}
}

// TestFunnelFlowRegistryTTL — registry fingerprint→flow je bounded a prune
// funguje (L4 pamäť nesmie rásť ani po 7 dňoch).
func TestFunnelFlowRegistryTTL(t *testing.T) {
	r := newFlowRegistry(4, time.Hour)
	r.note("fp1", "regex_error_scanner", nowFixture)
	if got := r.flowOf("fp1"); got != "regex_error_scanner" {
		t.Errorf("flowOf = %q, očakávam regex_error_scanner", got)
	}
	r.prune(nowFixture.Add(2 * time.Hour))
	if got := r.flowOf("fp1"); got != "" {
		t.Errorf("po prune flowOf = %q, očakávam prázdne (TTL vypršal)", got)
	}
	for i := range 10 {
		r.note(string(rune('a'+i)), "regex_error_scanner", nowFixture)
	}
	if r.len() > 4 {
		t.Errorf("položiek = %d, očakávam <= 4 (tvrdý strop)", r.len())
	}
}

// TestL1ChannelsFromConfig — mapping config → L1Channels (produkčná verzia
// mapy z l1_test.go; triage nesmie importovať config, §4.5).
func TestL1ChannelsFromConfig(t *testing.T) {
	ch := l1ChannelsFromConfig(funnelConfigFixture())
	if len(ch.TestFlows) == 0 || len(ch.ConditionFlows) == 0 || len(ch.NoisyFlows) == 0 {
		t.Fatalf("mapping vrátil prázdne kanály: %+v", ch)
	}
	if ch.NoisePenalty != config.DefaultTriageNoisePenalty {
		t.Errorf("NoisePenalty = %v, očakávam %v (docs/03 §4.1)", ch.NoisePenalty, config.DefaultTriageNoisePenalty)
	}
	if got := ch.PenaltyFor("regex_error_scanner"); got != config.DefaultTriageNoisePenalty {
		t.Errorf("PenaltyFor(noisy) = %v, očakávam %v", got, config.DefaultTriageNoisePenalty)
	}
	if got := ch.PenaltyFor("loki_app_logs"); got != 0 {
		t.Errorf("PenaltyFor(ne-noisy) = %v, očakávam 0", got)
	}
	// obe strany viazané: mapping z configu sa musí rovnať triage kotve
	if got, want := ch, triage.DefaultL1Channels(); !sameChannels(got, want) {
		t.Errorf("config mapping %+v != triage defaulta %+v", got, want)
	}
}

func sameChannels(a, b triage.L1Channels) bool {
	same := func(x, y []string) bool {
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if x[i] != y[i] {
				return false
			}
		}
		return true
	}
	return same(a.TestFlows, b.TestFlows) && same(a.ConditionFlows, b.ConditionFlows) &&
		same(a.NoisyFlows, b.NoisyFlows) && a.NoisePenalty == b.NoisePenalty
}

// TestAnchorsChangedIgnoresJSONBNormalisation — porovnanie štruktúrou, nie
// bajtmi: jsonb normalizuje medzery, byte-compare by hlásil zmenu vždy.
func TestAnchorsChangedIgnoresJSONBNormalisation(t *testing.T) {
	an := []domain.Anchor{{Type: "host", Value: "a.example.com"}, {Type: "err", Value: "ECONNREFUSED"}}
	spaced, err := json.Marshal(an)
	if err != nil {
		t.Fatal(err)
	}
	normalized := []byte(`[ {  "Type":"host" , "Value":"a.example.com" } , {"Type":"err","Value":"ECONNREFUSED"} ]`)
	if anchorsChanged(store.ProblemInstance{Anchors: normalized}, an) {
		t.Error("anchorsChanged = true na normalizovanom jsonb, očakávam false")
	}
	if anchorsChanged(store.ProblemInstance{Anchors: spaced}, an) {
		t.Error("anchorsChanged = true na identických anchoroch")
	}
	if !anchorsChanged(store.ProblemInstance{Anchors: spaced}, []domain.Anchor{{Type: "host", Value: "b.example.com"}}) {
		t.Error("anchorsChanged = false pri zmenenom anchori")
	}
	if !anchorsChanged(store.ProblemInstance{Anchors: []byte("not json")}, an) {
		t.Error("nečitateľný jsonb musí byť považovaný za zmenu (nie ticho)")
	}
}

// TestDistinctEntitiesCountsPhysicalOnly — L4 impact počíta host/ip, nie
// err/svc/k8s (F-206 "počet afektovaných entít").
func TestDistinctEntitiesCountsPhysicalOnly(t *testing.T) {
	an := []domain.Anchor{
		{Type: "host", Value: "a.example.com"}, {Type: "ip", Value: "10.0.0.1"},
		{Type: "ip", Value: "10.0.0.1"}, {Type: "err", Value: "ECONNREFUSED"},
		{Type: "svc", Value: "litellm"},
	}
	if got := distinctEntities(an); got != 2 {
		t.Errorf("distinctEntities = %d, očakávam 2 (dedup + len host/ip)", got)
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S6: fakeProblems.ListByStates — doplnenie novej read-only metódy ProblemRepository)
// Modified by AI Kilo, used model litellm/ornith-1.5 (B-135-1: anchorless→event-fp unit testy — TestFunnelAnchorlessUsesEventFingerprint / TestFunnelTwoAnchorlessFindingsMerge / TestFunnelAnchorlessReingestNoDuplicate / TestFunnelAnchoredKeepsPerFindingFingerprint)
// Modified by AI Kilo, used model litellm/ornith-1.5 (B-135-2: L4 percentilová báza filtrovaná na clusterovateľné inštancie — TestRescoreL4PercentileBaseExcludesGhosts / TestRescoreL4EmptyBaseAfterGhostFilterSafe; ct7SeedProblems seed host kotvu namiesto svc aby bola v percentilovej populácii)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: fakeProblems.ListLifecycleSweepCandidates signature + sweepCandidates pole — podpora pre lifecycle sweep testy v lifecycle_sweep_test.go)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-2: fakeProblems.CountQueueSplit — zrkadlenie novej metódy ProblemRepository pre queue depth split)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (requirement S3: L4 proc populácia (percentilová báza testy) + mega-cluster dedup guard)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
