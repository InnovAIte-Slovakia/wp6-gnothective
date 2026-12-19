// Testy cmd adaptérov slepej arbitrácie (review finding S5).
//
// Hermetické: žiadny live LLM, žiadna DB. Loader korpusu, arbiter aj
// perzistencia sú injektované seamy adaptéra; store repozitár je fake
// (testy pokrývajú mapovanie, nie SQL — to pokrýva store test s Postgresom).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// qualityArbitrationFakeRepo — ArbitrationRepository fake: testy čítania
// dostanú riadok/chybu, mutačné metódy sú zámerne nedostupné.
type qualityArbitrationFakeRepo struct {
	row       store.ArbitrationRow
	err       error
	gotDigest string
	calls     int
}

func (f *qualityArbitrationFakeRepo) SaveArbitration(context.Context, store.ArbitrationRow) (int64, error) {
	return 0, errors.New("SaveArbitration sa v tomto teste nevolá")
}

func (f *qualityArbitrationFakeRepo) GetLatestArbitration(_ context.Context, digest string) (store.ArbitrationRow, error) {
	f.calls++
	f.gotDigest = digest
	return f.row, f.err
}

func (f *qualityArbitrationFakeRepo) RecordSpotCheckVerdicts(context.Context, int64, []byte) error {
	return errors.New("RecordSpotCheckVerdicts sa v tomto teste nevolá")
}

// qualityArbitrationFakeArbiter — ArbiterModel fake (testy nikdy nevolajú LLM;
// protokol je nahradený aj tak, takže Ask sa nevykoná).
type qualityArbitrationFakeArbiter struct{}

func (qualityArbitrationFakeArbiter) Ask(context.Context, string) (string, error) {
	return "", nil
}

// newQualityArbitrationTestAdapter — run adaptér s hermetickými defaultmi:
// prázdny korpus, fake arbiter, protokol bez práce, perzistencia bez DB.
// Testy prepisujú jednotlivé seamy podľa scenára.
func newQualityArbitrationTestAdapter() (*qualityArbitrationRunAdapter, *qualityArbitrationTracker) {
	tracker := newQualityArbitrationTracker()
	return &qualityArbitrationRunAdapter{
		cfg:          config.Config{ArbiterModel: "cfg-arbiter", QualityCorpusDir: "/tmp/quality-corpus"},
		log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		lifecycleCtx: context.Background(),
		tracker:      tracker,
		loadCorpus: func(string) (*qualityreplay.Corpus, error) {
			return &qualityreplay.Corpus{}, nil
		},
		newArbiter: func(string, int, string) (qualityreplay.ArbiterModel, error) {
			return qualityArbitrationFakeArbiter{}, nil
		},
		run: func(context.Context, *qualityreplay.Corpus, qualityreplay.ArbiterModel,
			qualityreplay.ArbitrateOptions) (qualityreplay.ArbitrateResult, error) {
			return qualityreplay.ArbitrateResult{}, nil
		},
		persist: func(context.Context, qualityreplay.ArbitrateResult, string) error { return nil },
		now:     func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) },
	}, tracker
}

// waitQualityArbitrationFinished — čakanie na dokončenie detach gorutiny
// (tracker.running = false). Žiadny sleep-and-hope: pevný deadline + milisekundová
// slučka; zlyhanie = beh sa zasekol, nie flaky test.
func waitQualityArbitrationFinished(t *testing.T, tracker *qualityArbitrationTracker) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !tracker.status().Running {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("arbitration beh neskončil do 5 s")
}

// TestQualityArbitrationReadLatestMapsRow — priame mapovanie riadku: všetky
// polia (vrátane jsonb verbatim bajtov) a filter digest sa prenesú.
func TestQualityArbitrationReadLatestMapsRow(t *testing.T) {
	createdAt := time.Date(2026, 10, 29, 11, 0, 0, 0, time.UTC)
	repo := &qualityArbitrationFakeRepo{row: store.ArbitrationRow{
		ID:              7,
		CreatedAt:       createdAt,
		CorpusDigest:    "digest-1",
		Scope:           "all",
		Model:           "arbiter-x",
		SchemaVersion:   1,
		M1a:             0.9,
		M1b:             0.8,
		M8:              0.7,
		FalseProvenIDs:  []string{"inv-bad"},
		MissedProvenIDs: []string{"inv-missed"},
		Counts:          []byte(`{"entries":2}`),
		ParseErrors:     1,
		BlindnessNote:   "note",
		SpotCheck:       []byte(`["inv-a"]`),
		Entries:         []byte(`[{"investigation_id":"inv-a"}]`),
		Actor:           "subj-editor",
		Note:            "row note",
	}}
	adapter := newQualityArbitrationReadAdapter(repo, newQualityArbitrationTracker())

	got, err := adapter.Latest(context.Background(), "digest-1")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if repo.gotDigest != "digest-1" {
		t.Errorf("digest filtra = %q, chceme digest-1", repo.gotDigest)
	}
	if got.ID != 7 || !got.CreatedAt.Equal(createdAt) || got.CorpusDigest != "digest-1" ||
		got.Scope != "all" || got.Model != "arbiter-x" || got.SchemaVersion != 1 ||
		got.M1a != 0.9 || got.M1b != 0.8 || got.M8 != 0.7 {
		t.Fatalf("skalárne polia sa nemapovali: %+v", got)
	}
	if len(got.FalseProvenIDs) != 1 || got.FalseProvenIDs[0] != "inv-bad" ||
		len(got.MissedProvenIDs) != 1 || got.MissedProvenIDs[0] != "inv-missed" {
		t.Errorf("ID zoznamy sa nemapovali: %+v", got)
	}
	if string(got.Counts) != `{"entries":2}` || string(got.SpotCheck) != `["inv-a"]` ||
		string(got.Entries) != `[{"investigation_id":"inv-a"}]` {
		t.Errorf("jsonb polia musia ostať verbatim: counts=%s spot=%s entries=%s",
			got.Counts, got.SpotCheck, got.Entries)
	}
	if got.ParseErrors != 1 || got.BlindnessNote != "note" || got.Actor != "subj-editor" || got.Note != "row note" {
		t.Errorf("auditové polia sa nemapovali: %+v", got)
	}
}

// TestQualityArbitrationReadLatestNotFound — store.ErrNotFound → api sentinel
// (404), nie 500.
func TestQualityArbitrationReadLatestNotFound(t *testing.T) {
	repo := &qualityArbitrationFakeRepo{err: store.ErrNotFound}
	adapter := newQualityArbitrationReadAdapter(repo, newQualityArbitrationTracker())

	_, err := adapter.Latest(context.Background(), "")
	if !errors.Is(err, api.ErrQualityArbitrationNotFound) {
		t.Fatalf("chyba = %v, chceme api.ErrQualityArbitrationNotFound", err)
	}
}

// TestQualityArbitrationReadLatestErrorPassthrough — iná chyba ostáva
// nezamenená (handler ju mapuje na 500, žiadna falošná 404).
func TestQualityArbitrationReadLatestErrorPassthrough(t *testing.T) {
	boom := errors.New("db down")
	repo := &qualityArbitrationFakeRepo{err: boom}
	adapter := newQualityArbitrationReadAdapter(repo, newQualityArbitrationTracker())

	_, err := adapter.Latest(context.Background(), "")
	if !errors.Is(err, boom) {
		t.Fatalf("chyba = %v, chceme pôvodnú boom", err)
	}
	if errors.Is(err, api.ErrQualityArbitrationNotFound) {
		t.Fatalf("iná chyba sa nesmie maskovať ako NotFound: %v", err)
	}
}

// TestQualityArbitrationRunStatusSnapshot — tracker: čistý stav, beh, chyba.
func TestQualityArbitrationRunStatusSnapshot(t *testing.T) {
	tracker := newQualityArbitrationTracker()
	if status := tracker.status(); status.Running || status.StartedAt != nil || status.StartedBy != "" {
		t.Fatalf("počiatočný stav musí byť prázdny: %+v", status)
	}
	startedAt := time.Date(2026, 10, 29, 10, 30, 0, 0, time.UTC)
	if !tracker.begin("subj-editor", startedAt) {
		t.Fatal("begin musí uspieť na voľnom trackeri")
	}
	status := tracker.status()
	if !status.Running || status.StartedBy != "subj-editor" || status.StartedAt == nil ||
		!status.StartedAt.Equal(startedAt) {
		t.Fatalf("bežiaci stav = %+v, chceme running/started_at/started_by", status)
	}
	if tracker.begin("second", startedAt) {
		t.Fatal("druhý begin nesmie uspieť počas behu")
	}
	tracker.finish(errors.New("boom"))
	status = tracker.status()
	if status.Running || status.LastError != "boom" || status.StartedBy != "subj-editor" {
		t.Fatalf("po chybe = %+v, chceme !running + last_error", status)
	}
}

// TestQualityArbitrationRunCorpusUnavailable — prázdny QualityCorpusDir alebo
// zlyhanie loaderа = 503 sentinel; tracker ostáva voľný (nič sa nezačalo).
func TestQualityArbitrationRunCorpusUnavailable(t *testing.T) {
	t.Run("prázdny dir", func(t *testing.T) {
		adapter, tracker := newQualityArbitrationTestAdapter()
		adapter.cfg.QualityCorpusDir = " "
		loaded := false
		adapter.loadCorpus = func(string) (*qualityreplay.Corpus, error) {
			loaded = true
			return &qualityreplay.Corpus{}, nil
		}
		_, err := adapter.StartRun(context.Background(), api.QualityArbitrationRunInput{Actor: "a"})
		if !errors.Is(err, api.ErrQualityArbitrationCorpusUnavailable) {
			t.Fatalf("chyba = %v, chceme CorpusUnavailable", err)
		}
		if loaded {
			t.Fatal("prázdny dir nesmie volať loader")
		}
		if tracker.status().Running {
			t.Fatal("tracker nesmie ostať v stave running")
		}
	})
	t.Run("loader zlyhá", func(t *testing.T) {
		adapter, tracker := newQualityArbitrationTestAdapter()
		adapter.loadCorpus = func(string) (*qualityreplay.Corpus, error) {
			return nil, errors.New("manifest chýba")
		}
		_, err := adapter.StartRun(context.Background(), api.QualityArbitrationRunInput{Actor: "a"})
		if !errors.Is(err, api.ErrQualityArbitrationCorpusUnavailable) {
			t.Fatalf("chyba = %v, chceme CorpusUnavailable", err)
		}
		if tracker.status().Running {
			t.Fatal("tracker nesmie ostať v stave running")
		}
	})
}

// TestQualityArbitrationRunRejectsConcurrent — druhý beh počas behu = 409
// sentinel (druhý beh by prepísal meranie).
func TestQualityArbitrationRunRejectsConcurrent(t *testing.T) {
	adapter, tracker := newQualityArbitrationTestAdapter()
	tracker.begin("first", time.Now())

	_, err := adapter.StartRun(context.Background(), api.QualityArbitrationRunInput{Actor: "second"})
	if !errors.Is(err, api.ErrQualityArbitrationRunning) {
		t.Fatalf("chyba = %v, chceme ErrQualityArbitrationRunning", err)
	}
	if tracker.status().StartedBy != "first" {
		t.Fatalf("tracker sa nesmie prepísať: %+v", tracker.status())
	}
}

// TestQualityArbitrationRunAcceptedAndPersists — happy path: 200 accepted
// s digestom a default modelom, tracker running → finished, perzistencia
// dostane entries + actora z requestu.
func TestQualityArbitrationRunAcceptedAndPersists(t *testing.T) {
	adapter, tracker := newQualityArbitrationTestAdapter()
	corpus := &qualityreplay.Corpus{}
	adapter.loadCorpus = func(dir string) (*qualityreplay.Corpus, error) {
		if dir != "/tmp/quality-corpus" {
			t.Errorf("loader dir = %q, chceme /tmp/quality-corpus", dir)
		}
		return corpus, nil
	}
	release := make(chan struct{})
	var gotOpts qualityreplay.ArbitrateOptions
	adapter.run = func(_ context.Context, got *qualityreplay.Corpus, _ qualityreplay.ArbiterModel,
		opts qualityreplay.ArbitrateOptions) (qualityreplay.ArbitrateResult, error) {
		if got != corpus {
			t.Errorf("protokol dostal iný korpus")
		}
		gotOpts = opts
		<-release
		return qualityreplay.ArbitrateResult{
			Entries: []qualityreplay.ArbitrationEntry{{InvestigationID: "inv-1", TrueProven: true}},
			Aggregate: qualityreplay.ArbitrationAggregate{
				CorpusDigest: corpus.Digest(), Scope: "proven", Model: opts.Model,
			},
		}, nil
	}
	type persistedCall struct {
		actor   string
		entries int
	}
	persisted := make(chan persistedCall, 1)
	adapter.persist = func(_ context.Context, result qualityreplay.ArbitrateResult, actor string) error {
		persisted <- persistedCall{actor: actor, entries: len(result.Entries)}
		return nil
	}

	accepted, err := adapter.StartRun(context.Background(),
		api.QualityArbitrationRunInput{Actor: "subj-editor"})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if accepted.Status != qualityArbitrationStatusAccepted || accepted.Model != "cfg-arbiter" ||
		accepted.CorpusDigest != corpus.Digest() {
		t.Fatalf("accepted = %+v, chceme status/model/digest", accepted)
	}
	status := tracker.status()
	if !status.Running || status.StartedBy != "subj-editor" || status.StartedAt == nil {
		t.Fatalf("počas behu = %+v, chceme running + started_by", status)
	}

	close(release)
	call := <-persisted
	waitQualityArbitrationFinished(t, tracker)
	if call.actor != "subj-editor" || call.entries != 1 {
		t.Fatalf("perzistencia = %+v, chceme actora z requestu a 1 entry", call)
	}
	if gotOpts.Scope != qualityreplay.ArbitrateScopeProven || gotOpts.Model != "cfg-arbiter" ||
		gotOpts.SpotCheck != qualityArbitrationSpotCheck || gotOpts.ProducedAt != "2026-10-29T12:00:00Z" {
		t.Fatalf("opts protokolu = %+v, chceme defaulty adaptéra", gotOpts)
	}
	final := tracker.status()
	if final.Running || final.LastError != "" {
		t.Fatalf("po úspechu = %+v, chceme !running bez chyby", final)
	}
}

// TestQualityArbitrationRunExplicitModelScope — telo triggera prepíše default
// model a scope sa prekladá na doménový typ.
func TestQualityArbitrationRunExplicitModelScope(t *testing.T) {
	adapter, tracker := newQualityArbitrationTestAdapter()
	gotModel, gotScope := "", qualityreplay.ArbitrateScope("")
	adapter.run = func(_ context.Context, _ *qualityreplay.Corpus, _ qualityreplay.ArbiterModel,
		opts qualityreplay.ArbitrateOptions) (qualityreplay.ArbitrateResult, error) {
		gotModel, gotScope = opts.Model, opts.Scope
		return qualityreplay.ArbitrateResult{}, nil
	}
	adapter.persist = func(context.Context, qualityreplay.ArbitrateResult, string) error { return nil }

	accepted, err := adapter.StartRun(context.Background(), api.QualityArbitrationRunInput{
		Model: "stronger-model", Scope: "all", Actor: "subj-editor",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	if accepted.Model != "stronger-model" {
		t.Errorf("accepted model = %q, chceme stronger-model", accepted.Model)
	}
	waitQualityArbitrationFinished(t, tracker)
	if gotModel != "stronger-model" || gotScope != qualityreplay.ArbitrateScopeAll {
		t.Fatalf("opts = model %q scope %q, chceme stronger-model/all", gotModel, gotScope)
	}
}

// TestQualityArbitrationRunFailureRecordsLastError — zlyhanie protokolu:
// perzistencia sa nevolá, tracker nesie last_error a running=false.
func TestQualityArbitrationRunFailureRecordsLastError(t *testing.T) {
	adapter, tracker := newQualityArbitrationTestAdapter()
	adapter.run = func(context.Context, *qualityreplay.Corpus, qualityreplay.ArbiterModel,
		qualityreplay.ArbitrateOptions) (qualityreplay.ArbitrateResult, error) {
		return qualityreplay.ArbitrateResult{}, errors.New("llm timeout")
	}
	persistCalled := false
	adapter.persist = func(context.Context, qualityreplay.ArbitrateResult, string) error {
		persistCalled = true
		return nil
	}

	if _, err := adapter.StartRun(context.Background(),
		api.QualityArbitrationRunInput{Actor: "subj-editor"}); err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	waitQualityArbitrationFinished(t, tracker)
	status := tracker.status()
	if status.Running || status.LastError != "llm timeout" || status.StartedBy != "subj-editor" {
		t.Fatalf("po zlyhaní = %+v, chceme !running + last_error", status)
	}
	if persistCalled {
		t.Fatal("zlyhaný protokol sa nesmie perzistovať")
	}
}

// TestQualityArbitrationPersisterUsesRequestActor — produkčná perzistencia:
// riadok vzniká z arbitrationRowFromResult (entries marshal) a actor je
// identita requestu, nie CLI env (GNOT_ACTOR).
func TestQualityArbitrationPersisterUsesRequestActor(t *testing.T) {
	t.Setenv(arbitrateDBActorEnv, "cli-user")
	repo := &qualityArbitrationCaptureRepo{}
	persist := qualityArbitrationPersister(repo)
	result := qualityreplay.ArbitrateResult{
		Entries: []qualityreplay.ArbitrationEntry{{InvestigationID: "inv-1"}},
		Aggregate: qualityreplay.ArbitrationAggregate{
			CorpusDigest: "digest-1", Scope: "proven", Model: "arbiter-x",
		},
	}
	if err := persist(context.Background(), result, "subj-editor"); err != nil {
		t.Fatalf("persist: %v", err)
	}
	if repo.saved.Actor != "subj-editor" {
		t.Errorf("actor = %q, chceme subj-editor (nie CLI env)", repo.saved.Actor)
	}
	if string(repo.saved.Entries) != `[{"investigation_id":"inv-1","true_proven":false}]` {
		t.Errorf("entries = %s, chceme jsonb pole entries", repo.saved.Entries)
	}
	var counts map[string]any
	if err := json.Unmarshal(repo.saved.Counts, &counts); err != nil {
		t.Errorf("counts nie je JSON objekt: %v (%s)", err, repo.saved.Counts)
	}
}

// qualityArbitrationCaptureRepo — repo, ktorý zachytí uložený riadok.
type qualityArbitrationCaptureRepo struct {
	saved store.ArbitrationRow
}

func (f *qualityArbitrationCaptureRepo) SaveArbitration(_ context.Context, row store.ArbitrationRow) (int64, error) {
	f.saved = row
	return 1, nil
}

func (f *qualityArbitrationCaptureRepo) GetLatestArbitration(context.Context, string) (store.ArbitrationRow, error) {
	return store.ArbitrationRow{}, store.ErrNotFound
}

func (f *qualityArbitrationCaptureRepo) RecordSpotCheckVerdicts(context.Context, int64, []byte) error {
	return nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
