package main

// requirement Gap B — L4 singleton klaster pre P1/P2 inštancie bez klastre
// (Frozen Spec bod 4, plán I3). Dôkazové ciele:
//
//   - AK-3: P1/P2 inštancia bez klastre → singleton kopa vznikne (Create +
//     AddMember tou istou cestou ako L3 merge) a investigate trigger sa
//     spustí s ID novej kopy (hranica triggeru; plný agent runner je mimo —
//     pokrytý investigate_runner_test.go).
//   - AK-4: F-208 cooldown platí aj na singleton kope — druhý trigger <12 h
//     je InProgress carrier (429) alebo Suppress (INFO + counter); po okne
//     nová investigácia vznikne. Gate je cluster-keyed (žiadna vetva podľa
//     druhu kotvy neexistuje), preto singleton dedí správanie bežnej kopy.
//   - Negatívny: P3/P4 inštancia bez klastre → žiadna kopa (skip zachovaný).
//   - Idempotencia: druhý beh tej istej inštancie nevytvorí druhú kopu.
//   - Nil-safe: stará montáž bez Problems repa nespadne (skip guard).
//
// Fakes: fakeProblems/fakeClusters (funnel_test.go — in-memory E-02/E-03 s
// idempotentným AddMember), recordingInvestigations (embedded fakeInvestigations
// + záznam Create), stubEvents (investigate_test.go), reálna
// antiRedundancyPolicy + fixný čas. Žiadny Docker, žiadne DB.
import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// recordingClusters — fakeClusters + záznam AddMember volaní (merged_at/
// merged_by sa v fakeClusters.members nedržia — test potrebuje celý ClusterMember).
type recordingClusters struct {
	*fakeClusters
	added []store.ClusterMember
}

func (c *recordingClusters) AddMember(ctx context.Context, m store.ClusterMember) error {
	c.added = append(c.added, m)
	return c.fakeClusters.AddMember(ctx, m)
}

// recordingInvestigations — fakeInvestigations + Create riadok zapíše do
// histórie (in-memory evidencia pre AK-4: druhý trigger musí históriu VIDIEŤ;
// pôvodný fake má Create no-op, lebo anti-redundančné testy ho nepotrebovali).
type recordingInvestigations struct {
	*fakeInvestigations
}

func (r *recordingInvestigations) Create(_ context.Context, inv *investigate.Investigation) error {
	r.byCluster[inv.ClusterID] = append(r.byCluster[inv.ClusterID], inv)
	return nil
}

// seedSingletonInstance — E-02 inštancia archetypu Gap B (procesná kotva:
// rovnaký proc = rovnaký flow = tá istá inštancia → nikdy nemá L3 kopu).
func seedSingletonInstance(t *testing.T, problems *fakeProblems, now time.Time, anchors []domain.Anchor) store.ProblemInstance {
	t.Helper()
	ab, err := json.Marshal(anchors)
	if err != nil {
		t.Fatalf("marshal anchors: %v", err)
	}
	inst := store.ProblemInstance{
		ID:          store.NewID(),
		Fingerprint: "fp-singleton-gap-b",
		State:       string(domain.ProblemActive),
		Anchors:     ab,
		FirstSeen:   now,
		LastSeen:    now,
	}
	if err := problems.Create(context.Background(), inst); err != nil {
		t.Fatalf("seed inštancie: %v", err)
	}
	return inst
}

// soleCluster — jediná kopa vo fakeClusters (inak Fatal).
func soleCluster(t *testing.T, fc *fakeClusters) store.ProblemCluster {
	t.Helper()
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.clusters) != 1 {
		t.Fatalf("počet kôp = %d, očakávam 1 (singleton)", len(fc.clusters))
	}
	for _, cl := range fc.clusters {
		return cl
	}
	return store.ProblemCluster{}
}

// TestRunInvestigateStageSingletonClusterAK3 — AK-3: P1 inštancia bez klastre
// → singleton kopa (Create + AddMember cestou L3 merge) a trigger s jej ID.
func TestRunInvestigateStageSingletonClusterAK3(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	problems := newFakeProblems()
	procAnchors := []domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}}
	inst := seedSingletonInstance(t, problems, now, procAnchors)
	clusters := &recordingClusters{fakeClusters: newFakeClusters()}

	var calls []string
	f := &funnel{
		repos: store.Repos{Problems: problems, Clusters: clusters},
		log:   discardLogger(),
		investigateTrigger: func(_ context.Context, clusterID string, _ investigate.Priority) error {
			calls = append(calls, clusterID)
			return nil
		},
	}

	f.runInvestigateStage(context.Background(), []l4Decision{
		{ID: inst.ID, Fingerprint: inst.Fingerprint, Band: triage.BandP1},
	}, now)

	nClusters, nMembers := clusters.counts()
	if nClusters != 1 || nMembers != 1 {
		t.Fatalf("clusters/members = %d/%d, očakávam 1/1 (singleton kopa pre P1 bez klastre)", nClusters, nMembers)
	}
	if len(calls) != 1 {
		t.Fatalf("trigger volania = %v, očakávam práve 1", calls)
	}
	cl := soleCluster(t, clusters.fakeClusters)
	if cl.ID.String() != calls[0] {
		t.Fatalf("trigger cluster = %s, očakávam ID singleton kopy %s", calls[0], cl.ID.String())
	}

	// shared_anchors = vlastné kotvy inštancie; kategória z tých istých kotiev.
	var shared []domain.Anchor
	if err := json.Unmarshal(cl.SharedAnchors, &shared); err != nil {
		t.Fatalf("shared_anchors nie je []Anchor: %v", err)
	}
	if len(shared) != 1 || shared[0] != procAnchors[0] {
		t.Fatalf("shared_anchors = %+v, očakávam %+v", shared, procAnchors)
	}
	if want := triage.Category(shared); cl.Category != want {
		t.Fatalf("category = %q, očakávam %q (derivácia z kotiev inštancie)", cl.Category, want)
	}
	if !cl.CreatedAt.Equal(now) {
		t.Fatalf("CreatedAt = %v, očakávam tick timestamp %v (determinizmus)", cl.CreatedAt, now)
	}

	// členstvo: AddMember touch istou cestou + audit stamp l4-singleton
	// (kopu nevytvorila L3 korelácia, preto nesmie niesť "l3-correlation").
	if len(clusters.added) != 1 {
		t.Fatalf("AddMember volania = %d, očakávam 1", len(clusters.added))
	}
	added := clusters.added[0]
	if added.ClusterID != cl.ID || added.ProblemInstanceID != inst.ID {
		t.Fatalf("členstvo = %+v, očakávam cluster %s instancia %s", added, cl.ID, inst.ID)
	}
	if !added.MergedBy.Valid || added.MergedBy.String != l4SingletonMergedBy {
		t.Fatalf("merged_by = %+v, očakávam %q", added.MergedBy, l4SingletonMergedBy)
	}
	if !added.MergedAt.Equal(now) {
		t.Fatalf("merged_at = %v, očakávam %v", added.MergedAt, now)
	}
}

// TestRunInvestigateStageSingletonIdempotent — druhý beh tej istej inštancie
// kopu NEnásobí (resolve ju nájde; AddMember sa už nevolá vôbec).
func TestRunInvestigateStageSingletonIdempotent(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	problems := newFakeProblems()
	inst := seedSingletonInstance(t, problems, now, []domain.Anchor{{Type: "model", Value: "qwen3-32b"}})
	clusters := &recordingClusters{fakeClusters: newFakeClusters()}

	var calls []string
	f := &funnel{
		repos: store.Repos{Problems: problems, Clusters: clusters},
		log:   discardLogger(),
		investigateTrigger: func(_ context.Context, clusterID string, _ investigate.Priority) error {
			calls = append(calls, clusterID)
			return nil
		},
	}
	dec := []l4Decision{{ID: inst.ID, Fingerprint: inst.Fingerprint, Band: triage.BandP2}}

	f.runInvestigateStage(context.Background(), dec, now)
	f.runInvestigateStage(context.Background(), dec, now)

	if n, m := clusters.counts(); n != 1 || m != 1 {
		t.Fatalf("clusters/members = %d/%d po dvoch behoch, očakávam 1/1 (žiadny duplicitný klaster)", n, m)
	}
	if len(clusters.added) != 1 {
		t.Fatalf("AddMember volania = %d, očakávam 1 (druhý beh kopu len nájde)", len(clusters.added))
	}
	if len(calls) != 2 || calls[0] != calls[1] {
		t.Fatalf("trigger volania = %v, očakávam 2× to isté cluster ID", calls)
	}
}

// TestRunInvestigateStageSingletonNegativeP3P4 — negatívny: P3/P4 inštancia
// bez klastre NEDOSTANE singleton kopu (band filter ostáva pred resolve-om).
func TestRunInvestigateStageSingletonNegativeP3P4(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	problems := newFakeProblems()
	inst := seedSingletonInstance(t, problems, now, []domain.Anchor{{Type: "proc", Value: "demo-pp-guardrails"}})
	clusters := newFakeClusters()

	var calls int
	f := &funnel{
		repos: store.Repos{Problems: problems, Clusters: clusters},
		log:   discardLogger(),
		investigateTrigger: func(context.Context, string, investigate.Priority) error {
			calls++
			return nil
		},
	}

	f.runInvestigateStage(context.Background(), []l4Decision{
		{ID: inst.ID, Fingerprint: inst.Fingerprint, Band: triage.BandP3},
		{ID: inst.ID, Fingerprint: inst.Fingerprint, Band: triage.BandP4},
	}, now)

	if calls != 0 {
		t.Fatalf("trigger volania = %d, očakávam 0 (P3/P4 neescalujú)", calls)
	}
	if n, m := clusters.counts(); n != 0 || m != 0 {
		t.Fatalf("clusters/members = %d/%d, očakávam 0/0 (P3/P4 nedostávajú singleton)", n, m)
	}
}

// TestRunInvestigateStageSingletonNilProblemsSafe — stará test montáž bez
// Problems repa (Clusters non-nil, P1 bez klastre) → fallback sa preskočí bez
// paniky; žiadna kopa, žiadny trigger (regresná poistka guardu).
func TestRunInvestigateStageSingletonNilProblemsSafe(t *testing.T) {
	clusters := newFakeClusters()
	var calls int
	f := &funnel{
		repos: store.Repos{Clusters: clusters}, // Problems nil zámerne
		log:   discardLogger(),
		investigateTrigger: func(context.Context, string, investigate.Priority) error {
			calls++
			return nil
		},
	}

	f.runInvestigateStage(context.Background(), []l4Decision{
		{ID: store.NewID(), Band: triage.BandP1},
	}, time.Now().UTC())

	if calls != 0 {
		t.Fatalf("trigger volania = %d, očakávam 0 (Problems nenamontovaný)", calls)
	}
	if n, m := clusters.counts(); n != 0 || m != 0 {
		t.Fatalf("clusters/members = %d/%d, očakávam 0/0", n, m)
	}
}

// TestRunInvestigateStageSingletonF208CooldownAK4 — AK-4 na reálnej ceste
// funnel → Manager.Trigger → preflightTrigger → antiRedundancyPolicy:
// singleton kopa dedí F-208 (história je cluster-keyed):
//
//  1. prvý trigger → queued investigácia,
//  2. druhý trigger <12 h s bežiacou (queued) prácou → InProgress carrier
//     ErrInvestigationInProgress (429-semantika; counter sa NEinkrementuje),
//  3. prvá investigácia dobehla 1 h späť → Suppress (IsTriggerDenied) →
//     INFO + trigger_suppressed_total=1; žiadna nová investigácia,
//  4. po ≥12 h okne → nová investigácia vznikne (cooldown vypršal).
func TestRunInvestigateStageSingletonF208CooldownAK4(t *testing.T) {
	now := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	problems := newFakeProblems()
	inst := seedSingletonInstance(t, problems, now, []domain.Anchor{{Type: "proc", Value: "demo-pp-injection"}})
	clusters := newFakeClusters()

	invs := &recordingInvestigations{fakeInvestigations: &fakeInvestigations{
		byCluster: map[string][]*investigate.Investigation{},
	}}
	pol := newAntiRedundancyPolicy(invs, func() time.Time { return now })
	mgr := investigate.NewManager(investigate.Options{
		Investigations: invs,
		Events:         &stubEvents{},
		TriggerPolicy:  pol,
	})

	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t170-ak4-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	var triggerErrs []error
	f := &funnel{
		repos:   store.Repos{Problems: problems, Clusters: clusters},
		metrics: m,
		log:     discardLogger(),
		investigateTrigger: func(ctx context.Context, clusterID string, priority investigate.Priority) error {
			_, err := mgr.Trigger(ctx, clusterID, investigate.WithPriority(priority))
			triggerErrs = append(triggerErrs, err)
			return err
		},
	}
	dec := []l4Decision{{ID: inst.ID, Fingerprint: inst.Fingerprint, Band: triage.BandP1}}
	ctx := context.Background()

	// 1) čerstvá singleton kopa + prázdna história → trigger prejde.
	f.runInvestigateStage(ctx, dec, now)
	if len(triggerErrs) != 1 || triggerErrs[0] != nil {
		t.Fatalf("trigger #1 = %v, očakávam nil (čerstvá kopa, prázdna história)", triggerErrs)
	}
	cid := soleCluster(t, clusters).ID.String()
	hist := invs.byCluster[cid]
	if len(hist) != 1 || hist[0].State != investigate.StateQueued {
		t.Fatalf("história po #1 = %+v, očakávam 1× queued", hist)
	}

	// 2) <12 h s bežiacou prácou → InProgress carrier (429); counter ostáva 0.
	f.runInvestigateStage(ctx, dec, now)
	if len(triggerErrs) != 2 {
		t.Fatalf("triggerErrs = %v, očakávam 2 záznamy", triggerErrs)
	}
	var carrier *investigate.ErrInvestigationInProgress
	if !errors.As(triggerErrs[1], &carrier) {
		t.Fatalf("trigger #2 = %v, očakávam ErrInvestigationInProgress (429 carrier)", triggerErrs[1])
	}
	if got := counterSum(t, reader, telemetry.MetricTriggerSuppressedTotal); got != 0 {
		t.Fatalf("trigger_suppressed_total = %v po InProgress, očakávam 0", got)
	}

	// 3) prvá investigácia dobehla 1 h späť → Suppress (F-208 12 h okno).
	inv := invs.byCluster[cid][0]
	inv.State = investigate.StateReported
	inv.StartedAt = now.Add(-20 * time.Hour)
	inv.FinishedAt = now.Add(-time.Hour)
	f.runInvestigateStage(ctx, dec, now)
	if len(triggerErrs) != 3 || !investigate.IsTriggerDenied(triggerErrs[2]) {
		t.Fatalf("trigger #3 = %v, očakávam IsTriggerDenied (F-208 Suppress na singleton kope)", triggerErrs)
	}
	if got := counterSum(t, reader, telemetry.MetricTriggerSuppressedTotal); got != 1 {
		t.Fatalf("trigger_suppressed_total = %v po Suppress, očakávam 1", got)
	}
	if n := len(invs.byCluster[cid]); n != 1 {
		t.Fatalf("história po Suppress = %d, očakávam 1 (žiadna nová investigácia)", n)
	}
	if n, m := clusters.counts(); n != 1 || m != 1 {
		t.Fatalf("clusters/members = %d/%d, očakávam 1/1 (stále tá istá singleton kopa)", n, m)
	}

	// 4) ≥12 h po ukončení → cooldown vypršal, nová investigácia vznikne.
	inv.StartedAt = now.Add(-40 * time.Hour)
	inv.FinishedAt = now.Add(-13 * time.Hour)
	f.runInvestigateStage(ctx, dec, now)
	if len(triggerErrs) != 4 || triggerErrs[3] != nil {
		t.Fatalf("trigger #4 = %v, očakávam nil (okno vypršalo → AllowNew)", triggerErrs)
	}
	if n := len(invs.byCluster[cid]); n != 2 {
		t.Fatalf("história po #4 = %d, očakávam 2 (nová investigácia po okne)", n)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
