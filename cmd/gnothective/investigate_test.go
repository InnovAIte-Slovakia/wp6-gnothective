package main

// investigate.go — unit testy vetvy B wiring requirement (Step 5)
//   - antiRedundancyPolicy (TriggerPolicy nad triage.AntiRedundancyGate):
//     fakeInvestigations + fake clock; (a)/(b) sú false → gate = pure hist.
//   - funnel hook nil-safety: runInvestigateStage s nil triggerom/funnelom
//     /repos.Clusters NEpanikne; P1/P2 filter + dedup clusterov.
//   - flag-off: startInvestigateWorker s GNOT_INVESTIGATE_ENABLED=false
//     worker nespustí (hook neinjektovaný, gorutina nepridaná).

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// --- antiRedundancyPolicy --------------------------------------------------

// fakeInvestigations — fake investigate.Investigations; ListByCluster vracia
// predosadené riadky (alebo chybu). Zvyšok portu je no-op (policy ho nepoužíva).
type fakeInvestigations struct {
	byCluster map[string][]*investigate.Investigation
	err       error
}

func (f *fakeInvestigations) Create(context.Context, *investigate.Investigation) error {
	return nil
}
func (f *fakeInvestigations) Get(context.Context, string) (*investigate.Investigation, error) {
	return nil, nil
}
func (f *fakeInvestigations) Update(context.Context, *investigate.Investigation) error {
	return nil
}
func (f *fakeInvestigations) ListByStates(context.Context, ...investigate.State) ([]*investigate.Investigation, error) {
	return nil, nil
}
func (f *fakeInvestigations) ListByCluster(_ context.Context, clusterID string) ([]*investigate.Investigation, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byCluster[clusterID], nil
}

// TestAntiRedundancyPolicyInProgress — ne-terminálna bežiaca práca → InProgress
// (Allow=false, non-nil carrier s ID bežiacej investigácie).
func TestAntiRedundancyPolicyInProgress(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	invs := &fakeInvestigations{byCluster: map[string][]*investigate.Investigation{
		"c1": {{ID: "inv-1", ClusterID: "c1", State: investigate.StateInvestigating, StartedAt: now.Add(-time.Hour)}},
	}}
	p := newAntiRedundancyPolicy(invs, func() time.Time { return now })

	dec := p.Allow(context.Background(), "c1")
	if dec.Allow {
		t.Fatalf("Allow = true, očakávam false (beží ekvivalentná práca)")
	}
	if dec.InProgress == nil || dec.InProgress.InvestigationID != "inv-1" {
		t.Fatalf("InProgress carrier = %+v, očakávam carrier s ID inv-1", dec.InProgress)
	}
}

// TestAntiRedundancyPolicySuppress — posledná terminálna <12 h späť, BEZ
// eskalácie (cur prázdny → (a)/(b) false) → Suppress (Allow=false, carrier nil).
func TestAntiRedundancyPolicySuppress(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	invs := &fakeInvestigations{byCluster: map[string][]*investigate.Investigation{
		"c1": {{ID: "inv-2", ClusterID: "c1", State: investigate.StateClosed,
			StartedAt: now.Add(-20 * time.Hour), FinishedAt: now.Add(-time.Hour)}},
	}}
	p := newAntiRedundancyPolicy(invs, func() time.Time { return now })

	dec := p.Allow(context.Background(), "c1")
	if dec.Allow {
		t.Fatalf("Allow = true, očakávam false (recidíva <12 h bez eskalácie)")
	}
	if dec.InProgress != nil {
		t.Fatalf("InProgress carrier = %+v, Suppress nemá niesť in-progress", dec.InProgress)
	}
}

// TestAntiRedundancyPolicyAllowNewOld — terminálna ukončená ≥12 h späť →
// AllowNew (+ prázdna hist → AllowNew).
func TestAntiRedundancyPolicyAllowNewOld(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	invs := &fakeInvestigations{byCluster: map[string][]*investigate.Investigation{
		"c1": {{ID: "inv-3", ClusterID: "c1", State: investigate.StateReported,
			StartedAt: now.Add(-40 * time.Hour), FinishedAt: now.Add(-13 * time.Hour)}},
	}}
	p := newAntiRedundancyPolicy(invs, func() time.Time { return now })

	if dec := p.Allow(context.Background(), "c1"); !dec.Allow {
		t.Fatalf("Allow = false pre terminálnu ukončenú ≥12 h späť, očakávam AllowNew")
	}
	if dec := p.Allow(context.Background(), "prázdna"); !dec.Allow {
		t.Fatalf("Allow = false pre prázdnu hist, očakávam AllowNew")
	}
}

// stubEvents — minimálny investigate.Events fake pre Manager.Trigger
// success-path (AK-6): Append no-op, prázdna história (LastSeq = 0 → seq=1).
type stubEvents struct{ appended int }

func (s *stubEvents) Append(context.Context, string, int64, string, []byte) error {
	s.appended++
	return nil
}
func (s *stubEvents) LastSeq(context.Context, string) (int64, error) { return 0, nil }
func (s *stubEvents) ListAfter(context.Context, string, int64) ([]investigate.EventRecord, error) {
	return nil, nil
}

// TestAntiRedundancyPolicyProcessCluster12hCooldown — AK-6 (requirement S3)
// F-208 12 h cooldown JE viazaný na KLASTER (hist = ListByCluster(clusterID)
// v antiRedundancyPolicy.Allow, investigate.go:186-198) — žiadna vetva podľa
// druhu kotvy neexistuje, takže procesné (proc-kotvené) klastre dostávajú
// 12 h okno AUTOMATICKY. Produkčná zmena NEBOLA potrebná (verdict: auto-applies).
// Test dokazuje na reálnej ceste Manager.Trigger → preflightTrigger →
// policy.Allow: druhý trigger toho istého procesného klastra <12 h po ukončení
// prvej investigácie = Suppress (IsTriggerDenied, F-208); po okne (≥12 h) nová
// investigácia vznikne; druhý procesný klaster históriu prvého NEDEDÍ (kľúč
// je clusterID, nie druh kotvy).
func TestAntiRedundancyPolicyProcessCluster12hCooldown(t *testing.T) {
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	const (
		procCluster = "cl-proc:demo-pp-injection"       // klaster flow demo_pp_injection
		otherProc   = "cl-proc:demo-pp-sbvr-guardrails" // druhý procesný klaster
	)
	closed := func(finished time.Time) *investigate.Investigation {
		return &investigate.Investigation{
			ID: "inv-proc-1", ClusterID: procCluster, State: investigate.StateReported,
			StartedAt: finished.Add(-time.Hour), FinishedAt: finished,
		}
	}
	invs := &fakeInvestigations{byCluster: map[string][]*investigate.Investigation{
		procCluster: {closed(now.Add(-2 * time.Hour))}, // prvá investigácia ukončená 2 h späť
	}}
	pol := newAntiRedundancyPolicy(invs, func() time.Time { return now })
	mgr := investigate.NewManager(investigate.Options{
		Investigations: invs,
		Events:         &stubEvents{},
		TriggerPolicy:  pol,
	})

	// 1) druhý trigger <12 h → Suppress (cooldown beží aj pre procesný klaster)
	if _, err := mgr.Trigger(context.Background(), procCluster); err == nil {
		t.Fatal("Trigger <12 h vrátil nil, očakávam Suppress (IsTriggerDenied)")
	} else if !investigate.IsTriggerDenied(err) {
		t.Fatalf("Trigger error = %v, očakávam IsTriggerDenied=true (F-208 Suppress)", err)
	}

	// 2) po okne (≥12 h) → nová investigácia vznikne (AllowNew)
	invs.byCluster[procCluster] = []*investigate.Investigation{closed(now.Add(-13 * time.Hour))}
	inv, err := mgr.Trigger(context.Background(), procCluster)
	if err != nil {
		t.Fatalf("Trigger ≥12 h zlyhal: %v (okno má vypršať → AllowNew)", err)
	}
	if inv == nil || inv.State != investigate.StateQueued {
		t.Fatalf("investigácia = %+v, očakávam queued (nová práca po okne)", inv)
	}

	// 3) izolácia kľúča: druhý procesný klaster bez histórie → allow
	if dec := pol.Allow(context.Background(), otherProc); !dec.Allow {
		t.Fatal("Allow = false pre druhý procesný klaster — cooldown nesmie presakovať medzi klastre")
	}
}

// TestAntiRedundancyPolicyReadErrorAllowNew — chyba ListByCluster → AllowNew
// (duplicate guard v Manageri je authoritatívny, nie tiché blokovanie).
func TestAntiRedundancyPolicyReadErrorAllowNew(t *testing.T) {
	invs := &fakeInvestigations{err: errors.New("db: connection lost")}
	p := newAntiRedundancyPolicy(invs, time.Now)
	if dec := p.Allow(context.Background(), "c1"); !dec.Allow {
		t.Fatalf("Allow = false pri chybe čítania, očakávam AllowNew")
	}
}

// --- funnel hook nil-safety + P1/P2 filter ---------------------------------

// stubClusters — fake store.ClusterRepository; ListClustersForInstance vracia
// predosadené klastre k problem ID (zvyšok no-op).
type stubClusters struct {
	cl map[string][]store.ProblemCluster
}

func (s *stubClusters) Create(context.Context, store.ProblemCluster) error { return nil }
func (s *stubClusters) Get(context.Context, pgtype.UUID) (store.ProblemCluster, error) {
	return store.ProblemCluster{}, nil
}
func (s *stubClusters) Update(context.Context, store.ProblemCluster) error { return nil }
func (s *stubClusters) Delete(context.Context, pgtype.UUID) error          { return nil }
func (s *stubClusters) List(context.Context, int32) ([]store.ProblemCluster, error) {
	return nil, nil
}
func (s *stubClusters) AddMember(context.Context, store.ClusterMember) error         { return nil }
func (s *stubClusters) RemoveMember(context.Context, pgtype.UUID, pgtype.UUID) error { return nil }
func (s *stubClusters) ListMembers(context.Context, pgtype.UUID) ([]store.ClusterMember, error) {
	return nil, nil
}
func (s *stubClusters) ListClustersForInstance(_ context.Context, id pgtype.UUID, _ int32) ([]store.ProblemCluster, error) {
	return s.cl[id.String()], nil
}
func (s *stubClusters) MemberCount(context.Context, pgtype.UUID) (int64, error) { return 0, nil }

// TestRunInvestigateStageP1P2Filter — hook sa volá pre P1/P2 problémy mapnuté
// na klaster; P3/P4 sú preskočené; ten istý klaster dedupovaný.
func TestRunInvestigateStageP1P2Filter(t *testing.T) {
	p1 := store.NewID()
	p3 := store.NewID()
	cluster := store.NewID()
	cl := &stubClusters{cl: map[string][]store.ProblemCluster{
		p1.String(): {{ID: cluster}},
		// p3 nemá klaster → aj keby prešiel filtrom, resolveClusterID vráti false
	}}
	var called []string
	f := &funnel{
		repos: store.Repos{Clusters: cl},
		investigateTrigger: func(_ context.Context, clusterID string, _ investigate.Priority) error {
			called = append(called, clusterID)
			return nil
		},
		log: slog.Default(),
	}
	f.runInvestigateStage(context.Background(), []l4Decision{
		{ID: p1, Band: triage.BandP1},
		{ID: p3, Band: triage.BandP3}, // preskočený (band filter)
	}, time.Now().UTC())
	if len(called) != 1 || called[0] != cluster.String() {
		t.Fatalf("trigger volania = %v, očakávam [ %s ] (iba P1 → klaster)", called, cluster.String())
	}
}

// TestRunInvestigateStageSuppressNotError — AntiRedundancy Suppress
// (errTriggerDenied cez investigate.IsTriggerDenied, F-208: recidíva <12 h
// bez eskalácie) je by-design zamietnutie: inkrementuje
// gnothective_trigger_suppressed_total (#136 CR-136-2), NEspadne a reálna
// chyba (iný error) sa do počítadla nedostane. Info log na Discard (stručnosť
// — log-level overuje call-site kód, nie test výstup).
func TestRunInvestigateStageSuppressNotError(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t136-cr2-test")
	m, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	cluster := store.NewID()
	p1 := store.NewID()
	cl := &stubClusters{cl: map[string][]store.ProblemCluster{
		p1.String(): {{ID: cluster}},
	}}

	// 1) Suppress (denied by policy) → counter +1, žiadny panický stav.
	fs := &funnel{
		repos:   store.Repos{Clusters: cl},
		metrics: m,
		log:     discardLogger(),
		investigateTrigger: func(context.Context, string, investigate.Priority) error {
			return errTriggerDeniedForTest(t)
		},
	}
	fs.runInvestigateStage(context.Background(), []l4Decision{{ID: p1, Band: triage.BandP1}}, time.Now().UTC())
	if got := counterSum(t, reader, telemetry.MetricTriggerSuppressedTotal); got != 1 {
		t.Fatalf("trigger_suppressed_total = %v, očakávam 1 (Suppress branch)", got)
	}

	// 2) Reálna chyba triggeru → counter sa NEinkrementuje (ERRO path).
	reader2 := sdkmetric.NewManualReader()
	meter2 := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader2)).Meter("t136-cr2-test2")
	m2, err := telemetry.NewMetrics(meter2)
	if err != nil {
		t.Fatalf("NewMetrics(2): %v", err)
	}
	fe := &funnel{
		repos:   store.Repos{Clusters: cl},
		metrics: m2,
		log:     discardLogger(),
		investigateTrigger: func(context.Context, string, investigate.Priority) error {
			return errors.New("boom: db down")
		},
	}
	fe.runInvestigateStage(context.Background(), []l4Decision{{ID: p1, Band: triage.BandP1}}, time.Now().UTC())
	if got := counterSum(t, reader2, telemetry.MetricTriggerSuppressedTotal); got != 0 {
		t.Fatalf("trigger_suppressed_total = %v pri reálnej chybe, očakávam 0 (ERRO path)", got)
	}
}

// TestRunInvestigateStageInProgressNotError — ErrInvestigationInProgress
// (duplicate guard / policy carrier) je benigna kolícia (review finding AK-3)
// INFO vetva bez goroutine stacku (žiadny telemetry.LogError) s
// investigation_id + deklarovaným retry_after; reálna chyba ostáva ERRO.
func TestRunInvestigateStageInProgressNotError(t *testing.T) {
	cluster := store.NewID()
	p1 := store.NewID()
	cl := &stubClusters{cl: map[string][]store.ProblemCluster{
		p1.String(): {{ID: cluster}},
	}}

	t.Run("in-progress carrier → INFO bez stacku", func(t *testing.T) {
		buf := &bytes.Buffer{}
		f := &funnel{
			repos: store.Repos{Clusters: cl},
			log:   slog.New(slog.NewJSONHandler(buf, nil)),
			investigateTrigger: func(context.Context, string, investigate.Priority) error {
				return &investigate.ErrInvestigationInProgress{
					InvestigationID: "inv-dup", RetryAfter: 45 * time.Minute,
				}
			},
		}
		f.runInvestigateStage(context.Background(), []l4Decision{{ID: p1, Band: triage.BandP1}}, time.Now().UTC())

		out := buf.String()
		if strings.Contains(out, "ERROR") || strings.Contains(out, "vyšetrovací trigger zlyhal") {
			t.Fatalf("benigna kolícia nesmie ísť do ERRO so stackom: %s", out)
		}
		for _, want := range []string{"INFO", "trigger blokovaný bežiacou/stalled investigáciou", "inv-dup", "45m0s"} {
			if !strings.Contains(out, want) {
				t.Fatalf("log = %s, chcem %q (INFO vetva: investigation_id + retry_after)", out, want)
			}
		}
	})

	t.Run("reálna chyba ostáva ERRO", func(t *testing.T) {
		buf := &bytes.Buffer{}
		f := &funnel{
			repos: store.Repos{Clusters: cl},
			log:   slog.New(slog.NewJSONHandler(buf, nil)),
			investigateTrigger: func(context.Context, string, investigate.Priority) error {
				return errors.New("boom: db down")
			},
		}
		f.runInvestigateStage(context.Background(), []l4Decision{{ID: p1, Band: triage.BandP1}}, time.Now().UTC())

		out := buf.String()
		if !strings.Contains(out, "ERROR") || !strings.Contains(out, "vyšetrovací trigger zlyhal") {
			t.Fatalf("reálna chyba musí ostať ERRO so stackom: %s", out)
		}
	})
}

// errTriggerDeniedForTest — reálna výroba sentinelu: Manager s policy, ktorá
// vráti Suppress (TriggerDecision{Allow:false} bez carrier) → preflightTrigger
// vracia errTriggerDenied. Výroba cez newAntiRedundancyPolicy + fakeInvestigations
// (recidíva <12 h bez eskalácie — presne scenár z produkcie #136).
func errTriggerDeniedForTest(t *testing.T) error {
	t.Helper()
	now := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	invs := &fakeInvestigations{byCluster: map[string][]*investigate.Investigation{
		"c1": {{ID: "inv-s", ClusterID: "c1", State: investigate.StateClosed,
			StartedAt: now.Add(-20 * time.Hour), FinishedAt: now.Add(-time.Hour)}},
	}}
	pol := newAntiRedundancyPolicy(invs, func() time.Time { return now })
	mgr := investigate.NewManager(investigate.Options{
		Investigations: invs,
		TriggerPolicy:  pol,
	})
	_, err := mgr.Trigger(context.Background(), "c1")
	if err == nil {
		t.Fatal("Trigger mal vrátiť error (Suppress)")
	}
	if !investigate.IsTriggerDenied(err) {
		t.Fatalf("Trigger error = %v, očakávam IsTriggerDenied=true (Suppress)", err)
	}
	return err
}

// counterSum — súčet dátových bodov Int64Counter metríky z ManualReaderu
// (vzor fastPathTTFASeconds, fastpath_s4_test.go:207).
func counterSum(t *testing.T, reader *sdkmetric.ManualReader, name string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			if met.Name != name {
				continue
			}
			h, ok := met.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s dátový typ %T, očakávam Sum[int64]", name, met.Data)
			}
			if len(h.DataPoints) == 0 {
				return 0
			}
			return h.DataPoints[0].Value
		}
	}
	return 0
}

// TestRunInvestigateStageNilSafe — runInvestigateStage NEpanikne pre:
// nil receiver; non-nil funnel s nil triggerom; trigger-set s nil repos.Clusters.
func TestRunInvestigateStageNilSafe(t *testing.T) {
	// nil receiver (odolný prepis receivera)
	var f *funnel
	f.runInvestigateStage(context.Background(), []l4Decision{{ID: store.NewID(), Band: triage.BandP1}}, time.Now().UTC())

	// non-nil funnel, nil investigateTrigger → no-op, žiadny krach
	g := &funnel{repos: store.Repos{Clusters: &stubClusters{}}, log: slog.Default()}
	g.runInvestigateStage(context.Background(), []l4Decision{{ID: store.NewID(), Band: triage.BandP1}}, time.Now().UTC())

	// trigger set, ale repos.Clusters == nil → resolveClusterID false → 0 volaní
	var calls int
	h := &funnel{
		investigateTrigger: func(context.Context, string, investigate.Priority) error { calls++; return nil },
		log:                slog.Default(),
	}
	h.runInvestigateStage(context.Background(), []l4Decision{{ID: store.NewID(), Band: triage.BandP1}}, time.Now().UTC())
	if calls != 0 {
		t.Fatalf("trigger volaný %d-krát napriek nil repos.Clusters", calls)
	}
}

// --- flag-off worker never started -----------------------------------------

// TestStartInvestigateWorkerFlagOffNoHook — GNOT_INVESTIGATE_ENABLED=false
// (config default): worker sa nespustí (hook neinjektovaný) a gorutina sa
// nepridá (nil db/meter nespôsobia panic — vetva sa pred ne vráti).
func TestStartInvestigateWorkerFlagOffNoHook(t *testing.T) {
	cfg := config.Config{} // InvestigateEnabled = false (default)
	appendBefore := 0
	_ = appendBefore
	f := &funnel{log: slog.Default()}
	var wg sync.WaitGroup

	startInvestigateWorker(investigateWorkerDeps{
		ctx: context.Background(), appCfg: cfg, log: slog.Default(), fn: f, wg: &wg,
	})

	if f.investigateTrigger != nil {
		t.Fatalf("investigateTrigger injektovaný napriek flag-off (worker OFF)")
	}
	// wg.Wait() na prázdnom WaitGroupe je no-op a nesmie blokovať: ak by
	// gorutina nabehla, tento test by ostal visieť →_CANCEL_ strop.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wg.Wait() zablokoval → worker gorutina nabehla napriek flag-off")
	}
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (requirement S3: F-208 cooldown procesných klastrov — Manager.Trigger 12h okno test, stubEvents)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement Gap B: 6 existujúcich call sites runInvestigateStage doplnené o now parameter — mechanické, žiadne assertion zmeny)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
