package main

// editor_actions_test.go — čisté (bez DB) testy requirement S7a cmd adaptérov
// wiring-only adaptéry (actions/problemack/config/admin)
// mapovanie typov + nevyhnutná ochrana zápisu + mapovanie doménových chýb do
// api-lokálnej slovnej zásoby. Overujeme IBA mapovanie + invarianty, nie store
// integráciu (tá je v repo_* testoch, docker-gated) — rovnaký režim ako
// investigate_adapters_test.go (fake store, len metódy ktoré adaptér volá).

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakty: faky musia niesť práve metódy ktoré adaptér volá,
// zvyšok rozhrania dedí z embedded rozhrania (nil — adaptér ho nevolá).
var (
	_ store.ProblemRepository         = (*fakeEditorProblems)(nil)
	_ store.AcknowledgementRepository = (*fakeEditorAcks)(nil)
	_ store.ClusterRepository         = (*fakeEditorClusters)(nil)
	_ investigate.Investigations      = (*fakeEditorInvs)(nil)
	_ store.ConfigRepository          = (*fakeEditorConfig)(nil)
	_ store.UsageReader               = (*fakeEditorUsage)(nil)
)

// ---- fake store repository (len S7a-cesty) ---------------------------------

// fakeEditorProblems — store.ProblemRepository; Get vracia nakonfigurovaný
// riadok/chybu (Trigger/Ack overenie existencie + mute-over-state).
type fakeEditorProblems struct {
	store.ProblemRepository // embedded: ostatné metódy adaptér nevolá
	get                     store.ProblemInstance
	getErr                  error
}

func (r *fakeEditorProblems) Get(_ context.Context, _ pgtype.UUID) (store.ProblemInstance, error) {
	if r.getErr != nil {
		return store.ProblemInstance{}, r.getErr
	}
	return r.get, nil
}

// fakeEditorAcks — store.AcknowledgementRepository; ListActive (mute inventár),
// Get (Unack), Create/Delete (Acknowledge create-or-replace).
type fakeEditorAcks struct {
	store.AcknowledgementRepository
	active     []store.Acknowledgement
	activeErr  error
	get        store.Acknowledgement
	getErr     error
	createErr  error
	deleteErr  error
	lastCreate *store.Acknowledgement
	deleted    []pgtype.UUID
}

func (r *fakeEditorAcks) ListActive(_ context.Context, _ time.Time, _ int32) ([]store.Acknowledgement, error) {
	return r.active, r.activeErr
}
func (r *fakeEditorAcks) Get(_ context.Context, _ pgtype.UUID) (store.Acknowledgement, error) {
	return r.get, r.getErr
}
func (r *fakeEditorAcks) Create(_ context.Context, ack store.Acknowledgement) error {
	r.lastCreate = &ack
	return r.createErr
}
func (r *fakeEditorAcks) Delete(_ context.Context, id pgtype.UUID) error {
	r.deleted = append(r.deleted, id)
	return r.deleteErr
}

// fakeEditorClusters — store.ClusterRepository; ListClustersForInstance
// (reverzný index problem→cluster pre Trigger).
type fakeEditorClusters struct {
	store.ClusterRepository
	rows []store.ProblemCluster
	err  error
}

func (r *fakeEditorClusters) ListClustersForInstance(_ context.Context, _ pgtype.UUID, _ int32) ([]store.ProblemCluster, error) {
	return r.rows, r.err
}

// fakeEditorInvs — investigate.Investigations; ListByCluster (gate história).
type fakeEditorInvs struct {
	investigate.Investigations // embedded
	rows                       []*investigate.Investigation
	err                        error
}

func (r *fakeEditorInvs) ListByCluster(_ context.Context, _ string) ([]*investigate.Investigation, error) {
	return r.rows, r.err
}

// fakeEditorMgr — investigateActionsCore (Trigger/Cancel) pre actions adaptér.
type fakeEditorMgr struct {
	inv       *investigate.Investigation
	trigger   error
	cancel    investigate.Investigation
	cancelErr error
	triggerN  int
	cancelN   int
}

func (m *fakeEditorMgr) Trigger(_ context.Context, _ string, _ ...investigate.TriggerOption) (*investigate.Investigation, error) {
	m.triggerN++
	return m.inv, m.trigger
}
func (m *fakeEditorMgr) Cancel(_ context.Context, _ string) (investigate.Investigation, error) {
	m.cancelN++
	return m.cancel, m.cancelErr
}

// fakeEditorConfig — store.ConfigRepository; Get/Put (config Control adaptér).
type fakeEditorConfig struct {
	store.ConfigRepository
	get       store.ConfigSection
	getErr    error
	put       store.ConfigSection
	putErr    error
	lastCfg   []byte
	lastBy    string
	lastSect  string
	putCalled bool
}

func (r *fakeEditorConfig) Get(_ context.Context, section string) (store.ConfigSection, error) {
	if r.getErr != nil {
		return store.ConfigSection{}, r.getErr
	}
	return r.get, nil
}
func (r *fakeEditorConfig) Put(_ context.Context, section string, cfg []byte, by string) (store.ConfigSection, error) {
	r.putCalled = true
	r.lastSect, r.lastCfg, r.lastBy = section, cfg, by
	return r.put, r.putErr
}

// fakeEditorUsage — store.UsageReader; tri granularity (usage adaptér).
type fakeEditorUsage struct {
	days    []store.UsageDayRow
	models  []store.UsageModelRow
	recent  []store.UsageRecentRow
	err     error
	byDayN  int
	byModN  int
	recentN int
}

func (r *fakeEditorUsage) UsageByDay(_ context.Context, _, _ time.Time) ([]store.UsageDayRow, error) {
	r.byDayN++
	return r.days, r.err
}
func (r *fakeEditorUsage) UsageByModel(_ context.Context, _, _ time.Time) ([]store.UsageModelRow, error) {
	r.byModN++
	return r.models, r.err
}
func (r *fakeEditorUsage) UsageRecent(_ context.Context, _, _ time.Time, _ int32) ([]store.UsageRecentRow, error) {
	r.recentN++
	return r.recent, r.err
}

// ---- pomocníci --------------------------------------------------------------

func editorNow() func() time.Time {
	return func() time.Time { return time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC) }
}

func editorRepos(problems store.ProblemRepository, acks store.AcknowledgementRepository,
	clusters store.ClusterRepository) store.Repos {
	return store.Repos{Problems: problems, Acks: acks, Clusters: clusters}
}

// ---- actions adaptér: TriggerInvestigation mapping -------------------------

// TestInvestigationActionsTriggerMappings — frozen-spec S7a Trigger cesta:
// problém-neexistuje→404, muted→409, bez-klastra→404 (dokumentované),
// AllowNew→manager.Trigger (Started=true). Mute-over-active-ack tiež 409.
func TestInvestigationActionsTriggerMappings(t *testing.T) {
	invID := store.NewID().String()
	clusterID := store.NewID().String()

	t.Run("problém neexistuje → ProblemNotFound", func(t *testing.T) {
		p := &fakeEditorProblems{getErr: store.ErrNotFound}
		a := newInvestigationActions(&fakeEditorMgr{}, &fakeEditorInvs{},
			editorRepos(p, &fakeEditorAcks{}, &fakeEditorClusters{}), editorNow())
		_, terr := a.TriggerInvestigation(context.Background(), invID)
		if terr == nil || terr.Kind != api.TriggerErrProblemNotFound {
			t.Fatalf("Kind = %v, očakávam ProblemNotFound", terr)
		}
	})

	t.Run("muted-over-state → ProblemMuted", func(t *testing.T) {
		p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "muted"}}
		a := newInvestigationActions(&fakeEditorMgr{}, &fakeEditorInvs{},
			editorRepos(p, &fakeEditorAcks{}, &fakeEditorClusters{}), editorNow())
		_, terr := a.TriggerInvestigation(context.Background(), invID)
		if terr == nil || terr.Kind != api.TriggerErrProblemMuted {
			t.Fatalf("Kind = %v, očakávam ProblemMuted", terr)
		}
	})

	t.Run("muted-over-active-ack → ProblemMuted", func(t *testing.T) {
		p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
		acks := &fakeEditorAcks{active: []store.Acknowledgement{
			{Kind: "problem", Target: invID, ExpiresAt: editorNow()().Add(time.Hour)},
		}}
		a := newInvestigationActions(&fakeEditorMgr{}, &fakeEditorInvs{},
			editorRepos(p, acks, &fakeEditorClusters{}), editorNow())
		_, terr := a.TriggerInvestigation(context.Background(), invID)
		if terr == nil || terr.Kind != api.TriggerErrProblemMuted {
			t.Fatalf("Kind = %v, očakávam ProblemMuted (aktívny problem-ack = mute inventár)", terr)
		}
	})

	t.Run("bez klastra → ProblemNotFound (dokumentované)", func(t *testing.T) {
		p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
		cl := &fakeEditorClusters{rows: nil} // žiadny cluster
		a := newInvestigationActions(&fakeEditorMgr{}, &fakeEditorInvs{},
			editorRepos(p, &fakeEditorAcks{}, cl), editorNow())
		_, terr := a.TriggerInvestigation(context.Background(), invID)
		if terr == nil || terr.Kind != api.TriggerErrProblemNotFound {
			t.Fatalf("Kind = %v, očakávam ProblemNotFound (problém bez klastra)", terr)
		}
	})

	t.Run("AllowNew → manager.Trigger (Started=true)", func(t *testing.T) {
		p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
		cl := &fakeEditorClusters{rows: []store.ProblemCluster{{ID: mustUUID(t, clusterID)}}}
		mgr := &fakeEditorMgr{inv: &investigate.Investigation{ID: invID, State: investigate.StateQueued}}
		a := newInvestigationActions(mgr, &fakeEditorInvs{}, editorRepos(p, &fakeEditorAcks{}, cl), editorNow())
		out, terr := a.TriggerInvestigation(context.Background(), invID)
		if terr != nil {
			t.Fatalf("Trigger: neočakávaná chyba %v", terr)
		}
		if out.InvestigationID != invID || !out.Started || out.State != string(investigate.StateQueued) {
			t.Fatalf("outcome = %+v, očakávam Started=true id=%s state=queued", out, invID)
		}
		if mgr.triggerN != 1 {
			t.Fatalf("manager.Trigger volaný %d×, očakávam 1 (AllowNew)", mgr.triggerN)
		}
	})
}

// TestInvestigationActionsTriggerGateInProgress — anti-redundancy gate
// InProgress → 429 AntiRedundancy s link-to-running ID + RetryAfter.
func TestInvestigationActionsTriggerGateInProgress(t *testing.T) {
	invID := store.NewID().String()
	p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
	cl := &fakeEditorClusters{rows: []store.ProblemCluster{{ID: store.NewID()}}}
	mgr := &fakeEditorMgr{}
	a := newInvestigationActions(mgr, &fakeEditorInvs{}, editorRepos(p, &fakeEditorAcks{}, cl), editorNow())
	// inject gate: beží ekvivalent (InProgress) s konkrétnym ID + RetryAfter.
	a.anti = antiRedundancyGate{fn: func(_ time.Time, _ triage.CurrentSeverityState, _ []triage.InvestigationRef) triage.Decision {
		return triage.Decision{Kind: triage.InProgress,
			Err: &triage.ErrInvestigationInProgress{InvestigationID: "run-1", RetryAfter: 7 * time.Minute}}
	}}
	_, terr := a.TriggerInvestigation(context.Background(), invID)
	if terr == nil || terr.Kind != api.TriggerErrAntiRedundancy {
		t.Fatalf("Kind = %v, očakávam AntiRedundancy", terr)
	}
	if terr.InvestigationID != "run-1" {
		t.Fatalf("InvestigationID = %q, očakávam run-1 (link-to-running)", terr.InvestigationID)
	}
	if terr.RetryAfter != 7*time.Minute {
		t.Fatalf("RetryAfter = %v, očakávam 7m", terr.RetryAfter)
	}
	if mgr.triggerN != 0 {
		t.Fatalf("manager.Trigger má byť preskočený pri InProgress (volaný %d×)", mgr.triggerN)
	}
}

// TestInvestigationActionsTriggerGateSuppress — anti-redundancy gate Suppress
// (recidíva <12 h bez eskalácie) → 429 AntiRedundancy s ID poslednej
// terminálnej investigácie + RetryAfter (zvyšok 12 h okna).
func TestInvestigationActionsTriggerGateSuppress(t *testing.T) {
	invID := store.NewID().String()
	p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
	cl := &fakeEditorClusters{rows: []store.ProblemCluster{{ID: store.NewID()}}}
	// história: jedna nedávno ukončená investigácia (terminálna, <12 h).
	finished := editorNow()().Add(-2 * time.Hour)
	invs := &fakeEditorInvs{rows: []*investigate.Investigation{
		{ID: "term-1", State: investigate.StateReported, StartedAt: finished.Add(-time.Hour), FinishedAt: finished},
	}}
	mgr := &fakeEditorMgr{}
	a := newInvestigationActions(mgr, invs, editorRepos(p, &fakeEditorAcks{}, cl), editorNow())
	// inject gate: Suppress (recidíva bez eskalácie).
	a.anti = antiRedundancyGate{fn: func(_ time.Time, _ triage.CurrentSeverityState, _ []triage.InvestigationRef) triage.Decision {
		return triage.Decision{Kind: triage.Suppress}
	}}
	_, terr := a.TriggerInvestigation(context.Background(), invID)
	if terr == nil || terr.Kind != api.TriggerErrAntiRedundancy {
		t.Fatalf("Kind = %v, očakávam AntiRedundancy (Suppress)", terr)
	}
	if terr.InvestigationID != "term-1" {
		t.Fatalf("InvestigationID = %q, očakávam term-1 (link na poslednú terminálnu)", terr.InvestigationID)
	}
	// RetryAfter = zostatok 12 h okna od ukončenia (2 h späť) = ~10 h > 0.
	if terr.RetryAfter <= 0 || terr.RetryAfter > 12*time.Hour {
		t.Fatalf("RetryAfter = %v, očakávam (0, 12h] — zostatok 12 h okna", terr.RetryAfter)
	}
	if mgr.triggerN != 0 {
		t.Fatalf("manager.Trigger má byť preskočený pri Suppress (volaný %d×)", mgr.triggerN)
	}
}

// TestInvestigationActionsTriggerDuplicateGuard — manager.Trigger vráti
// ErrInvestigationInProgress (duplicate guard) → mapTriggerError → AntiRedundancy
// (429) s ID + RetryAfter z core chyby.
func TestInvestigationActionsTriggerDuplicateGuard(t *testing.T) {
	invID := store.NewID().String()
	p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
	cl := &fakeEditorClusters{rows: []store.ProblemCluster{{ID: store.NewID()}}}
	mgr := &fakeEditorMgr{trigger: &investigate.ErrInvestigationInProgress{InvestigationID: "dup-1", RetryAfter: 3 * time.Minute}}
	a := newInvestigationActions(mgr, &fakeEditorInvs{}, editorRepos(p, &fakeEditorAcks{}, cl), editorNow())
	_, terr := a.TriggerInvestigation(context.Background(), invID)
	if terr == nil || terr.Kind != api.TriggerErrAntiRedundancy {
		t.Fatalf("Kind = %v, očakávam AntiRedundancy (duplicate guard)", terr)
	}
	if terr.InvestigationID != "dup-1" || terr.RetryAfter != 3*time.Minute {
		t.Fatalf("AntiRedundancy = id=%q retry=%v, očakávam dup-1 / 3m", terr.InvestigationID, terr.RetryAfter)
	}
}

// TestInvestigationActionsCancelMappings — frozen-spec D1 Cancel cesta:
// ErrNotFound→404, ErrTerminalState→409 {state}, úspech→outcome s FinishedAt.
func TestInvestigationActionsCancelMappings(t *testing.T) {
	t.Run("neexistuje → CancelNotFound", func(t *testing.T) {
		mgr := &fakeEditorMgr{cancelErr: &investigate.ErrNotFound{ID: "x"}}
		a := newInvestigationActions(mgr, &fakeEditorInvs{}, editorRepos(
			&fakeEditorProblems{}, &fakeEditorAcks{}, &fakeEditorClusters{}), editorNow())
		_, cerr := a.CancelInvestigation(context.Background(), "x")
		if cerr == nil || cerr.Kind != api.CancelErrNotFound {
			t.Fatalf("Kind = %v, očakávam CancelNotFound", cerr)
		}
	})

	t.Run("iný terminál → CancelTerminal{reported}", func(t *testing.T) {
		mgr := &fakeEditorMgr{cancelErr: &investigate.ErrTerminalState{ID: "x", State: investigate.StateReported}}
		a := newInvestigationActions(mgr, &fakeEditorInvs{}, editorRepos(
			&fakeEditorProblems{}, &fakeEditorAcks{}, &fakeEditorClusters{}), editorNow())
		_, cerr := a.CancelInvestigation(context.Background(), "x")
		if cerr == nil || cerr.Kind != api.CancelErrTerminal {
			t.Fatalf("Kind = %v, očakávam CancelTerminal", cerr)
		}
		if cerr.State != "reported" {
			t.Fatalf("State = %q, očakávam reported", cerr.State)
		}
	})

	t.Run("úspech → outcome s FinishedAt", func(t *testing.T) {
		fin := editorNow()().Add(-time.Hour)
		mgr := &fakeEditorMgr{cancel: investigate.Investigation{
			ID: "inv-1", State: investigate.StateCanceled, FinishedAt: fin}}
		a := newInvestigationActions(mgr, &fakeEditorInvs{}, editorRepos(
			&fakeEditorProblems{}, &fakeEditorAcks{}, &fakeEditorClusters{}), editorNow())
		out, cerr := a.CancelInvestigation(context.Background(), "inv-1")
		if cerr != nil {
			t.Fatalf("Cancel: %v", cerr)
		}
		if out.InvestigationID != "inv-1" || out.State != "canceled" || out.FinishedAt == nil {
			t.Fatalf("outcome = %+v, očakávam canceled s FinishedAt", out)
		}
	})
}

// ---- problemack adaptér -----------------------------------------------------

// TestProblemAckAdapterDefaults — serverom vynútené TTL hranice: default 24 h,
// max 168 h (config.DefaultAckTTLMaxHours / MaxAckTTLMaxHours), handler ich
// používa pre hint.
func TestProblemAckAdapterDefaults(t *testing.T) {
	a := newProblemAckAdapter(store.Repos{}, config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())
	if a.DefaultTTLHours() != 24 {
		t.Fatalf("DefaultTTLHours = %d, očakávam 24", a.DefaultTTLHours())
	}
	if a.MaxTTLHours() != 168 {
		t.Fatalf("MaxTTLHours = %d, očakávam 168", a.MaxTTLHours())
	}
}

// TestProblemAckAdapterMutedConflict — Acknowledge na trvalo muted probléme →
// 409 Conflict (konflikt s aktívnym mute-pravidlom). Aktívny problem-ack sem
// NEPATRÍ (to je legitímne predĺženie → 200).
func TestProblemAckAdapterMutedConflict(t *testing.T) {
	invID := store.NewID().String()
	p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "muted"}}
	a := newProblemAckAdapter(editorRepos(p, &fakeEditorAcks{}, &fakeEditorClusters{}),
		config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())
	_, aerr := a.Acknowledge(context.Background(), invID, "problem", "", 24)
	if ackKindOf(aerr) != api.AckErrConflict {
		t.Fatalf("Kind = %v, očakávam Conflict (muted problém)", ackKindOf(aerr))
	}
}

// TestProblemAckAdapterInactiveDelete — Unacknowledge na expirovanom acku →
// 409 AckInactive (nie je čo re-armovať).
func TestProblemAckAdapterInactiveDelete(t *testing.T) {
	ackID := store.NewID().String()
	expired := store.Acknowledgement{ID: mustUUID(t, ackID), Kind: "problem",
		Target: "t", ExpiresAt: editorNow()().Add(-time.Minute)} // už neaktívny
	acks := &fakeEditorAcks{get: expired}
	a := newProblemAckAdapter(editorRepos(&fakeEditorProblems{}, acks, &fakeEditorClusters{}),
		config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())
	_, aerr := a.Unacknowledge(context.Background(), ackID)
	if ackKindOf(aerr) != api.AckErrAckInactive {
		t.Fatalf("Kind = %v, očakávam AckInactive (expirovaný ack)", ackKindOf(aerr))
	}
}

// TestProblemAckAdapterAckNotFound — Unacknowledge na chýbajúcom acku → 404
// AckNotFound.
func TestProblemAckAdapterAckNotFound(t *testing.T) {
	ackID := store.NewID().String()
	acks := &fakeEditorAcks{getErr: store.ErrNotFound}
	a := newProblemAckAdapter(editorRepos(&fakeEditorProblems{}, acks, &fakeEditorClusters{}),
		config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())
	_, aerr := a.Unacknowledge(context.Background(), ackID)
	if ackKindOf(aerr) != api.AckErrAckNotFound {
		t.Fatalf("Kind = %v, očakávam AckNotFound", ackKindOf(aerr))
	}
}

// TestProblemAckAdapterAcknowledgeCreateOrReplace — create-or-replace semantika
// (E-10 nemá Update): existujúci aktívny problem-ack → DELETE + CREATE (reset
// expires_at od teraz); inak čistý CREATE.
func TestProblemAckAdapterAcknowledgeCreateOrReplace(t *testing.T) {
	invID := store.NewID().String()
	p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}

	t.Run("čistý CREATE (žiadny aktívny ack)", func(t *testing.T) {
		acks := &fakeEditorAcks{}
		a := newProblemAckAdapter(editorRepos(p, acks, &fakeEditorClusters{}),
			config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())
		out, aerr := a.Acknowledge(context.Background(), invID, "", "prečo", 12)
		if aerr != nil {
			t.Fatalf("Acknowledge: %v", aerr)
		}
		if acks.lastCreate == nil {
			t.Fatal("Create nebol volaný")
		}
		if acks.lastCreate.Kind != "problem" { // prázdny kind → normovaný na "problem"
			t.Fatalf("kind = %q, očakávam problem", acks.lastCreate.Kind)
		}
		if acks.lastCreate.TTLHours != 12 || acks.lastCreate.Note.String != "prečo" {
			t.Fatalf("ttl/note = %d/%q, očakávam 12/prečo", acks.lastCreate.TTLHours, acks.lastCreate.Note.String)
		}
		if len(acks.deleted) != 0 {
			t.Fatalf("deleted = %d, očakávam 0 (žiadny existujúci ack)", len(acks.deleted))
		}
		if out.AckID == "" || out.Target != invID {
			t.Fatalf("outcome = %+v, očakávam ackID + target=%s", out, invID)
		}
	})

	t.Run("existujúci aktívny ack → DELETE + CREATE", func(t *testing.T) {
		existing := store.Acknowledgement{ID: store.NewID(), Kind: "problem",
			Target: invID, ExpiresAt: editorNow()().Add(time.Hour)}
		acks := &fakeEditorAcks{active: []store.Acknowledgement{existing}}
		a := newProblemAckAdapter(editorRepos(p, acks, &fakeEditorClusters{}),
			config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())
		if _, aerr := a.Acknowledge(context.Background(), invID, "problem", "", 24); aerr != nil {
			t.Fatalf("Acknowledge: %v", aerr)
		}
		if len(acks.deleted) != 1 || acks.deleted[0] != existing.ID {
			t.Fatalf("deleted = %v, očakávam DELETE existujúceho acku %s", acks.deleted, existing.ID)
		}
	})
}

// TestProblemAckAdapterTTLValidation — TTL < 1 → 422 NonPositive, TTL > max →
// 422 TooLong (obrana adaptéra; handler validuje skôr).
func TestProblemAckAdapterTTLValidation(t *testing.T) {
	invID := store.NewID().String()
	p := &fakeEditorProblems{get: store.ProblemInstance{ID: mustUUID(t, invID), State: "active"}}
	a := newProblemAckAdapter(editorRepos(p, &fakeEditorAcks{}, &fakeEditorClusters{}),
		config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, editorNow())

	if _, aerr := a.Acknowledge(context.Background(), invID, "problem", "", 0); ackKindOf(aerr) != api.AckErrTTLNonPositive {
		t.Fatalf("ttl=0 → Kind = %v, očakávam TTLNonPositive", ackKindOf(aerr))
	}
	if _, aerr := a.Acknowledge(context.Background(), invID, "problem", "", config.MaxAckTTLMaxHours+1); ackKindOf(aerr) != api.AckErrTTLTooLong {
		t.Fatalf("ttl>max → Kind = %v, očakávam TTLTooLong", ackKindOf(aerr))
	}
}

// ackKindOf — extrahuj Kind z adaptérovej chyby (adapter vracia error, nie
// *AckError; api ackErrorAs je neexportované, preto errors.As nad *api.AckError).
func ackKindOf(aerr error) api.AckErrorKind {
	var ae *api.AckError
	if !errors.As(aerr, &ae) {
		return api.AckErrInternal
	}
	return ae.Kind
}

// ---- config adaptér ---------------------------------------------------------

// TestConfigControlAdapterNotFoundEmpty — GET na chýbajúci riadok NIE je chyba:
// store.ErrNotFound → nil doc + nil error (handler → 200 {}).
func TestConfigControlAdapterNotFoundEmpty(t *testing.T) {
	repo := &fakeEditorConfig{getErr: &store.ErrConfigNotFound{Section: "triage"}}
	a := configControlAdapter{repo: repo}
	doc, meta, err := a.Get(context.Background(), api.ConfigSectionTriage)
	if err != nil {
		t.Fatalf("Get: neočakávaná chyba %v (not-found nie je chyba)", err)
	}
	if len(doc) != 0 || (meta != api.ConfigMeta{}) {
		t.Fatalf("doc/meta = %q/%+v, očakávam prázdne", doc, meta)
	}
}

// TestConfigControlAdapterPutPassthrough — Put prepíše overlay dokument
// (UPSERT): section + cfg + updatedBy idú 1:1 do store, vráti uložený doc + metu.
func TestConfigControlAdapterPutPassthrough(t *testing.T) {
	want := store.ConfigSection{Section: "models", Config: []byte(`{"x":1}`), UpdatedBy: "u1"}
	repo := &fakeEditorConfig{put: want}
	a := configControlAdapter{repo: repo}
	doc, meta, err := a.Put(context.Background(), api.ConfigSectionModels,
		jsonRaw(`{"x":1}`), "u1")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !repo.putCalled || repo.lastSect != "models" || repo.lastBy != "u1" {
		t.Fatalf("store.Put parametre = sect=%q by=%q called=%v", repo.lastSect, repo.lastBy, repo.putCalled)
	}
	if string(doc) != `{"x":1}` || meta.UpdatedBy != "u1" {
		t.Fatalf("vrátený doc/meta = %q/%+v", doc, meta)
	}
}

// TestConfigControlAdapterGetPassthrough — GET úspech → RawMessage(config) + meta.
func TestConfigControlAdapterGetPassthrough(t *testing.T) {
	ts := time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC)
	repo := &fakeEditorConfig{get: store.ConfigSection{Section: "triage", Config: []byte(`{"k":"v"}`), UpdatedBy: "op", UpdatedAt: ts}}
	a := configControlAdapter{repo: repo}
	doc, meta, err := a.Get(context.Background(), api.ConfigSectionTriage)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(doc) != `{"k":"v"}` || meta.UpdatedBy != "op" || !meta.UpdatedAt.Equal(ts) {
		t.Fatalf("doc/meta = %q/%+v, očakávam config + meta", doc, meta)
	}
}

// ---- maintenanceGate --------------------------------------------------------

// TestMaintenanceGate — thread-safe prepínač: default false, Set(true)→enabled,
// Set(false)→disabled (D5, žiadna perzistencia).
func TestMaintenanceGate(t *testing.T) {
	g := newMaintenanceGate()
	if g.Enabled() {
		t.Fatal("nová gate má byť disabled (false)")
	}
	g.Set(true)
	if !g.Enabled() {
		t.Fatal("Set(true) → gate má byť enabled")
	}
	g.Set(false)
	if g.Enabled() {
		t.Fatal("Set(false) → gate má byť disabled")
	}
}

// ---- runtime adaptér --------------------------------------------------------

// TestRuntimeAdapterSetRuntime — live slider: SetMaxConcurrent aplikuje +
// Runtime() ho zrkadlí; hodnota < MinMaxConcurrent (1) → chyba (slider sa nemení).
func TestRuntimeAdapterSetRuntime(t *testing.T) {
	rt := config.Config{MaxConcurrent: 4}.Runtime()
	gate := newMaintenanceGate()
	a := runtimeAdapter{rt: rt, ingestIntervalSec: 300, rateLimitPerMinute: 30, gate: gate}

	prof, err := a.Runtime()
	if err != nil {
		t.Fatalf("Runtime: %v", err)
	}
	if prof.MaxConcurrent != 4 || prof.IngestIntervalSeconds != 300 || prof.RateLimitPerMinute != 30 || prof.Maintenance {
		t.Fatalf("profil = %+v", prof)
	}

	// slide: 4 → 8 (aplikuje sa live + perzistentný v rt).
	if _, err := a.SetRuntime(context.Background(), 8); err != nil {
		t.Fatalf("SetRuntime(8): %v", err)
	}
	if rt.MaxConcurrent() != 8 {
		t.Fatalf("rt.MaxConcurrent() = %d, očakávam 8 (slide aplikovaný)", rt.MaxConcurrent())
	}

	// pod minimum → chyba, hodnota sa NEmení.
	if _, err := a.SetRuntime(context.Background(), 0); err == nil {
		t.Fatal("SetRuntime(0) = nil, očakávam chybu (>= MinMaxConcurrent)")
	}
	if rt.MaxConcurrent() != 8 {
		t.Fatalf("rt.MaxConcurrent() = %d po neplatnom sete, očakávam nezmenených 8", rt.MaxConcurrent())
	}
}

// TestRuntimeAdapterMaintenanceReflectsGate — Runtime() Maintenance = gate stav.
func TestRuntimeAdapterMaintenanceReflectsGate(t *testing.T) {
	gate := newMaintenanceGate()
	a := runtimeAdapter{rt: config.Config{MaxConcurrent: 1}.Runtime(), gate: gate}
	if m, _ := a.Runtime(); m.Maintenance {
		t.Fatal("Maintenance = true pri disabled gate")
	}
	gate.Set(true)
	if m, _ := a.Runtime(); !m.Maintenance {
		t.Fatal("Maintenance = false po Set(true)")
	}
}

// ---- usage adaptér ----------------------------------------------------------

// TestUsageReaderAdapterMapping — usage report tri granularity mapuje 1:1:
// Days (date+tokens), ByModel (model+tokens), Recent (id+modely+tokens+finished_at).
func TestUsageReaderAdapterMapping(t *testing.T) {
	fin := time.Date(2026, 9, 16, 20, 0, 0, 0, time.UTC)
	invID := store.NewID().String()
	reader := &fakeEditorUsage{
		days:   []store.UsageDayRow{{Day: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Tokens: 100}},
		models: []store.UsageModelRow{{Model: "glm-5.3", Tokens: 250}},
		recent: []store.UsageRecentRow{{
			InvestigationID: mustUUID(t, invID), AgentModel: pgtype.Text{String: "glm-5.3", Valid: true},
			VerifierModel: pgtype.Text{String: "ornith-1.5", Valid: true}, TokenCost: 300,
			FinishedAt: pgtype.Timestamptz{Time: fin, Valid: true},
		}},
	}
	a := usageReaderAdapter{reader: reader, now: editorNow()}
	report, err := a.Usage(context.Background(), 30)
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if len(report.Days) != 1 || report.Days[0].Date != "2026-09-16" || report.Days[0].Tokens != 100 {
		t.Fatalf("Days = %+v", report.Days)
	}
	if len(report.ByModel) != 1 || report.ByModel[0].Model != "glm-5.3" || report.ByModel[0].Tokens != 250 {
		t.Fatalf("ByModel = %+v", report.ByModel)
	}
	if len(report.Recent) != 1 {
		t.Fatalf("Recent count = %d, očakávam 1", len(report.Recent))
	}
	r := report.Recent[0]
	if r.InvestigationID != invID || r.AgentModel != "glm-5.3" || r.VerifierModel != "ornith-1.5" || r.Tokens != 300 {
		t.Fatalf("Recent[0] = %+v", r)
	}
	if r.FinishedAt == nil || !r.FinishedAt.Equal(fin) {
		t.Fatalf("Recent[0].FinishedAt = %v, očakávam %v", r.FinishedAt, fin)
	}
	if reader.byDayN != 1 || reader.byModN != 1 || reader.recentN != 1 {
		t.Fatalf("reader metódy volané byDay=%d byModel=%d recent=%d, očakávam 1/1/1",
			reader.byDayN, reader.byModN, reader.recentN)
	}
}

// TestUsageReaderAdapterErrorPropagates — chyba store čítania sa šíri (nie
// ticho zahodená).
func TestUsageReaderAdapterErrorPropagates(t *testing.T) {
	wantErr := errors.New("db: usage query failed")
	reader := &fakeEditorUsage{err: wantErr}
	a := usageReaderAdapter{reader: reader, now: editorNow()}
	if _, err := a.Usage(context.Background(), 7); !errors.Is(err, wantErr) {
		t.Fatalf("Usage err = %v, očakávam propagáciu %v", err, wantErr)
	}
}

// ---- reprocess adaptér ------------------------------------------------------

// TestReprocessAdapterMaintenanceRefuses — requirement #47 D3-rem1: keď maintenance
// gate Enabled(), Reprocess zamietne api.ReprocessErrMaintenanceActive (handler
// → 409) a NEspustí backfill (re-ingest je pauznutý spolu s ingestom aj agentmi).
func TestReprocessAdapterMaintenanceRefuses(t *testing.T) {
	gate := newMaintenanceGate()
	gate.Set(true) // maintenance ON
	a := reprocessAdapter{gate: gate}

	_, err := a.Reprocess(context.Background(), time.Now().UTC(), time.Now().UTC().Add(time.Hour))
	var re *api.ReprocessError
	if !errors.As(err, &re) || re.Kind != api.ReprocessErrMaintenanceActive {
		t.Fatalf("Reprocess počas maintenance: err=%v, očakávam api.ReprocessErrMaintenanceActive", err)
	}
}

// ---- helpers ----------------------------------------------------------------

func jsonRaw(s string) json.RawMessage { return json.RawMessage(s) }

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
