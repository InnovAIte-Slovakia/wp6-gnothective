package main

// CT-1 follow-up — retention-run wiring testy (retention.go).
// Post-!44 cmd wiring bol pod -short 0 % (celý súbor: runRetentionOnce +
// per-investigation DS-02 loop + delete-events + config/tel), preto test-only
// doplnenie bez zásahu do produkcie (AC3).
//
// runRetentionOnce/retentionProcessInvestigation/retentionDeleteEvents/
// retentionErr volané priamo (in-process, m4 precedent) nad fakovacím
// store.Repos{Retention,Evidence,Events} (rozhrania → bez DB) + injektovaným
// `now` (pevná kotva pre deterministické cutoffy). retentionConfigFromEnv čisto
// nad os prostredím (t.Setenv). bootRetentionTel = env → telemetry.Init BEZ
// čítača (offline, dôkaz z deps_test/testTelConfig). Entry-pointy
// runRetention/retentionBootStore (reálny store.NewPool + signal ctx) nie sú
// pokryté — vyžadujú živú DB/OS montáž, zaznamenané ako limitácia; jadro DS-02
// poradia je plne testované fakovito.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// ---- faky store rozhraní (len retention-calleable metódy) -------------------

// fakeRetentionRepo — RetentionRepository s injektovateľnými návratmi. delSeq
// simuluje dávkovanie: po sebe idúce hodnoty (posledná < batch → dočítanie).
// completeIDs/completeErr patria backstopu downsizingu (review finding S5).
type fakeRetentionRepo struct {
	listIDs     []pgtype.UUID
	listErr     error
	delSeq      []int64
	delErr      error
	delCalls    int
	completeIDs []pgtype.UUID
	completeErr error
}

func (f *fakeRetentionRepo) ListClosedWithOldEvidence(context.Context, time.Time) ([]pgtype.UUID, error) {
	return f.listIDs, f.listErr
}

func (f *fakeRetentionRepo) ListClosedWithCompleteEvidence(context.Context, int) ([]pgtype.UUID, error) {
	return f.completeIDs, f.completeErr
}

func (f *fakeRetentionRepo) DeleteOlderThanForInvestigation(_ context.Context, _ pgtype.UUID, _ time.Time, _ int32) (int64, error) {
	i := f.delCalls
	f.delCalls++
	if i < len(f.delSeq) {
		return f.delSeq[i], f.delErr
	}
	return 0, nil
}

// retFakeEvidence — len MaterializeExcerpts je pre retention vetviaci; ostatné
// metódy sú stuby (retention ich nevolá).
type retFakeEvidence struct {
	found  bool
	matErr error
}

func (retFakeEvidence) Create(context.Context, store.Evidence) error { return nil }
func (retFakeEvidence) Get(context.Context, pgtype.UUID) (store.Evidence, error) {
	return store.Evidence{}, nil
}
func (retFakeEvidence) ListByInvestigation(context.Context, pgtype.UUID) ([]store.Evidence, error) {
	return nil, nil
}
func (retFakeEvidence) Delete(context.Context, pgtype.UUID) error { return nil }
func (retFakeEvidence) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return 0, nil
}
func (f retFakeEvidence) MaterializeExcerpts(context.Context, pgtype.UUID) (bool, error) {
	return f.found, f.matErr
}

// fakeEventsRepo — len DeleteOlderThan je pre retention relevantné; delN vracia
// jeden pevný výsledok (v testoch vždy < batch → jeden prechod).
type fakeEventsRepo struct {
	delN   int64
	delErr error
}

func (fakeEventsRepo) Create(context.Context, store.OrbitEvent) (bool, error) { return true, nil }
func (fakeEventsRepo) Get(context.Context, pgtype.UUID) (store.OrbitEvent, error) {
	return store.OrbitEvent{}, nil
}
func (fakeEventsRepo) ListRecent(context.Context, int32) ([]store.OrbitEvent, error) { return nil, nil }
func (f fakeEventsRepo) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return f.delN, f.delErr
}
func (fakeEventsRepo) Delete(context.Context, pgtype.UUID) error { return nil }

func (fakeEventsRepo) LatestByFingerprint(context.Context, string) (store.OrbitEvent, error) {
	return store.OrbitEvent{}, store.ErrNotFound
}

// ---- montáž deps nad fakovito ------------------------------------------------

// retDeps — zostaví retentionDeps nad fakovitým store + metrikami + loggerom.
// now je pevná kotva (deterministické cutoffy). cfg + logBuf dodáva volajúci.
// Metriky idú z offline telemetry (bez readera — asserty cez summary/ErrCount).
func retDeps(t *testing.T, repos store.Repos, cfg retentionConfig, logBuf *bytes.Buffer, now func() time.Time) retentionDeps {
	t.Helper()
	tel, err := telemetry.Init(context.Background(), testTelConfig(), telemetry.WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	metrics, mErr := telemetry.NewMetrics(tel.Meter())
	if mErr != nil {
		t.Fatalf("NewMetrics: %v", mErr)
	}
	var logger *slog.Logger
	if logBuf != nil {
		logger = slog.New(slog.NewTextHandler(logBuf, nil))
	} else {
		logger = discardLogger()
	}
	return retentionDeps{
		ctx:            context.Background(),
		repos:          repos,
		deleted:        metrics.RetentionDeletedTotal,
		errs:           metrics.RetentionErrorsTotal,
		duration:       metrics.RetentionDurationSeconds,
		downsizedBytes: metrics.EvidenceDownsizedBytesTotal,
		logger:         logger,
		cfg:            cfg,
	}
}

// retBootFixedNow — pevná kotva času (deterministické cutoffy).
func retBootFixedNow() func() time.Time {
	return func() time.Time { return time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC) }
}

// ---- retentionConfigFromEnv --------------------------------------------------

// TestRetentionConfigFromEnv — defaulty (žiadne env), platné override (všetky
// tri premenné), a collect-all errors (jedna/neplatná premenná → chyba menuje
// PREMENNÚ, nie hodnotu).
func TestRetentionConfigFromEnv(t *testing.T) {
	t.Run("defaulty bez env", func(t *testing.T) {
		// defaulty bez env — fail-loud, nie _ = (advisory errcheck na _test.go)
		if err := os.Unsetenv(retEnvDays); err != nil {
			t.Fatalf("unset %s: %v", retEnvDays, err)
		}
		if err := os.Unsetenv(retEnvEventDays); err != nil {
			t.Fatalf("unset %s: %v", retEnvEventDays, err)
		}
		if err := os.Unsetenv(retEnvBatch); err != nil {
			t.Fatalf("unset %s: %v", retEnvBatch, err)
		}
		cfg, err := retentionConfigFromEnv()
		if err != nil {
			t.Fatalf("defaulty = %v", err)
		}
		if cfg.RetentionDays != retDefaultDays || cfg.EventRetentionDays != retDefaultEventDays || cfg.Batch != retDefaultBatch {
			t.Errorf("defaulty = %+v, chcem %d/%d/%d", cfg, retDefaultDays, retDefaultEventDays, retDefaultBatch)
		}
	})

	t.Run("platné override", func(t *testing.T) {
		t.Setenv(retEnvDays, " 120 ")
		t.Setenv(retEnvEventDays, "45")
		t.Setenv(retEnvBatch, "1000")
		cfg, err := retentionConfigFromEnv()
		if err != nil {
			t.Fatalf("override = %v", err)
		}
		if cfg.RetentionDays != 120 || cfg.EventRetentionDays != 45 || cfg.Batch != 1000 {
			t.Errorf("override = %+v, chcem 120/45/1000", cfg)
		}
	})

	t.Run("neplatné všetky tri → collect-all", func(t *testing.T) {
		t.Setenv(retEnvDays, "abc")
		t.Setenv(retEnvEventDays, "-5")
		t.Setenv(retEnvBatch, "x")
		_, err := retentionConfigFromEnv()
		if err == nil {
			t.Fatal("neplatné hodnoty musia chybiť")
		}
		msg := err.Error()
		for _, want := range []string{retEnvDays, retEnvEventDays, retEnvBatch} {
			if !strings.Contains(msg, want) {
				t.Errorf("chyba ne menuje premennú %q: %s", want, msg)
			}
		}
		if strings.Contains(msg, "abc") || strings.Contains(msg, "x") {
			t.Errorf("chyba NESMIE obsahovať hodnotu (secret §4.4): %s", msg)
		}
	})
}

// ---- bootRetentionTel --------------------------------------------------------

// TestBootRetentionTel — env → telemetry.Init BEZ readera (one-shot CronJob nemá
// /metrics). Init funguje offline (testTelConfig identita, žiadne OS prostredie):
// tel != nil, err == nil.
func TestBootRetentionTel(t *testing.T) {
	// bootRetentionTel číta identitu z OS prostredia (telemetry.ConfigFromEnv),
	// nie z manuálnej konfigurácie: GNOT_DEPLOY_ENV je validáciou vyžadovaný
	// (§2.8 presne jedna hodnota z {dev,staging,prod,local-dev}).
	t.Setenv("GNOT_DEPLOY_ENV", "dev")
	tel, err := bootRetentionTel(context.Background(), discardLogger())
	if err != nil {
		t.Fatalf("bootRetentionTel = %v", err)
	}
	if tel == nil {
		t.Fatal("tel musí byť non-nil")
	}
	_ = tel.Shutdown(context.Background())
}

// ---- runRetentionOnce (jadro DS-02) -----------------------------------------

// TestRunRetentionOnceHappy — uzavretá investigácia so starou evidenciou:
// enumerate → materialize (found) → batch delete evidence (dávkovanie: batch
// potom <batch) → globálny delete events (<batch) → exit 0, summary počty.
func TestRunRetentionOnceHappy(t *testing.T) {
	inv := store.NewID()
	repos := store.Repos{
		Retention: &fakeRetentionRepo{listIDs: []pgtype.UUID{inv}, delSeq: []int64{500, 200}},
		Evidence:  retFakeEvidence{found: true},
		Events:    fakeEventsRepo{delN: 30},
	}
	cfg := retentionConfig{RetentionDays: 90, EventRetentionDays: 30, Batch: 500}
	s, code := runRetentionOnce(retDeps(t, repos, cfg, nil, retBootFixedNow()), retBootFixedNow())
	if code != 0 {
		t.Fatalf("exit = %d, ErrCount = %d", code, s.ErrCount)
	}
	if s.Investigations != 1 {
		t.Errorf("Investigations = %d, chcem 1", s.Investigations)
	}
	if s.DeletedEvidence != 700 {
		t.Errorf("DeletedEvidence = %d, chcem 700 (500+200 dávkovanie)", s.DeletedEvidence)
	}
	if s.DeletedEvents != 30 {
		t.Errorf("DeletedEvents = %d, chcem 30", s.DeletedEvents)
	}
	// cutoffy odvodené od now (retentionDays/eventDays).
	wantEv := retBootFixedNow()().AddDate(0, 0, -90).UTC()
	wantEvt := retBootFixedNow()().AddDate(0, 0, -30).UTC()
	if !s.EvidenceCutoff.Equal(wantEv) || !s.EventCutoff.Equal(wantEvt) {
		t.Errorf("cutoffy = %v/%v, chcem %v/%v", s.EvidenceCutoff, s.EventCutoff, wantEv, wantEvt)
	}
}

// TestRunRetentionOnceEnumerateError — ListClosedWithOldEvidence chyba →
// ERROR log + retentionErr(enumerate) + exit 1 (beh sa nedá pokračovať, DS-02).
func TestRunRetentionOnceEnumerateError(t *testing.T) {
	var buf bytes.Buffer
	repos := store.Repos{Retention: &fakeRetentionRepo{listErr: errors.New("db boom")}}
	_, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, &buf, retBootFixedNow()), retBootFixedNow())
	if code != 1 {
		t.Fatalf("exit = %d, chcem 1", code)
	}
	if !strings.Contains(buf.String(), "enumerate") {
		t.Errorf("log neobsahuje fázu enumerate: %s", buf.String())
	}
}

// TestRunRetentionOnceMaterializeError — MaterializeExcerpts chyba →
// retentionErr(materialize) + invest. sa NEmazá + exit 1.
func TestRunRetentionOnceMaterializeError(t *testing.T) {
	inv := store.NewID()
	repos := store.Repos{
		Retention: &fakeRetentionRepo{listIDs: []pgtype.UUID{inv}, delSeq: []int64{0}},
		Evidence:  retFakeEvidence{matErr: errors.New("materialize boom")},
		Events:    fakeEventsRepo{delN: 0},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow()), retBootFixedNow())
	if code != 1 || s.ErrCount != 1 {
		t.Fatalf("exit=%d ErrCount=%d, chcem 1/1", code, s.ErrCount)
	}
	if s.DeletedEvidence != 0 {
		t.Errorf("materialize chyba: evidence sa NEmazala (DeletedEvidence=%d)", s.DeletedEvidence)
	}
}

// TestRunRetentionOnceReportMissing — report absent (found=false) → WARN +
// evidence investigácie sa NEmazá (DS-02 self-contained garantia), exit 0.
func TestRunRetentionOnceReportMissing(t *testing.T) {
	inv := store.NewID()
	var buf bytes.Buffer
	repos := store.Repos{
		Retention: &fakeRetentionRepo{listIDs: []pgtype.UUID{inv}, delSeq: []int64{0}},
		Evidence:  retFakeEvidence{found: false},
		Events:    fakeEventsRepo{delN: 0},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, &buf, retBootFixedNow()), retBootFixedNow())
	if code != 0 {
		t.Fatalf("exit = %d, chcem 0 (chyba nie je, len chýbajúci report)", code)
	}
	if s.DeletedEvidence != 0 {
		t.Errorf("report missing: evidence sa NEmazala (DeletedEvidence=%d)", s.DeletedEvidence)
	}
	if !strings.Contains(buf.String(), "NEmazá") {
		t.Errorf("chýba WARN o nemazaní: %s", buf.String())
	}
}

// TestRunRetentionOnceDeleteEvidenceError — per-investigation batch delete chyba
// → retentionErr(delete_evidence) + exit 1 (loop best-effort, errors>0 → 1).
func TestRunRetentionOnceDeleteEvidenceError(t *testing.T) {
	inv := store.NewID()
	repos := store.Repos{
		Retention: &fakeRetentionRepo{listIDs: []pgtype.UUID{inv}, delSeq: []int64{0}, delErr: errors.New("delete boom")},
		Evidence:  retFakeEvidence{found: true},
		Events:    fakeEventsRepo{delN: 0},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow()), retBootFixedNow())
	if code != 1 || s.ErrCount != 1 {
		t.Fatalf("exit=%d ErrCount=%d, chcem 1/1", code, s.ErrCount)
	}
}

// TestRunRetentionOnceDeleteEventsError — globálny delete events chyba →
// retentionErr(delete_event) + exit 1.
func TestRunRetentionOnceDeleteEventsError(t *testing.T) {
	inv := store.NewID()
	repos := store.Repos{
		Retention: &fakeRetentionRepo{listIDs: []pgtype.UUID{inv}, delSeq: []int64{0}},
		Evidence:  retFakeEvidence{found: true},
		Events:    fakeEventsRepo{delErr: errors.New("events boom")},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow()), retBootFixedNow())
	if code != 1 || s.ErrCount != 1 {
		t.Fatalf("exit=%d ErrCount=%d, chcem 1/1", code, s.ErrCount)
	}
}

// TestRunRetentionOnceCancelled — ctx zrušený pred evidence loop → WARN + exit 1
// (čiastočný beh sa NEmôže tváriť ako čistý úspech, DS-02 integrita).
func TestRunRetentionOnceCancelled(t *testing.T) {
	inv := store.NewID()
	var buf bytes.Buffer
	repos := store.Repos{
		Retention: &fakeRetentionRepo{listIDs: []pgtype.UUID{inv}, delSeq: []int64{0}},
		Evidence:  retFakeEvidence{found: true},
		Events:    fakeEventsRepo{delN: 0},
	}
	d := retDeps(t, repos, retentionConfig{Batch: 500}, &buf, retBootFixedNow())
	ctx, cancel := context.WithCancel(d.ctx)
	cancel()
	d.ctx = ctx
	s, code := runRetentionOnce(d, retBootFixedNow())
	if code != 1 {
		t.Fatalf("exit = %d, chcem 1 (zrušený beh)", code)
	}
	if s.ErrCount != 0 {
		t.Errorf("zrušenie nie je chyba v ErrCount (ErrCount=%d)", s.ErrCount)
	}
	if !strings.Contains(buf.String(), "zrušené") {
		t.Errorf("chýba WARN o zrušení: %s", buf.String())
	}
}

// TestRunRetentionOnceMultiInvestigation — viac uzavretých investigácií →
// per-investigation loop beží pre každú (delCalls == počet investigácií).
func TestRunRetentionOnceMultiInvestigation(t *testing.T) {
	inv1, inv2, inv3 := store.NewID(), store.NewID(), store.NewID()
	fret := &fakeRetentionRepo{listIDs: []pgtype.UUID{inv1, inv2, inv3}, delSeq: []int64{0}}
	repos := store.Repos{
		Retention: fret,
		Evidence:  retFakeEvidence{found: true},
		Events:    fakeEventsRepo{delN: 0},
	}
	s, code := runRetentionOnce(retDeps(t, repos, retentionConfig{Batch: 500}, nil, retBootFixedNow()), retBootFixedNow())
	if code != 0 {
		t.Fatalf("exit = %d, chcem 0", code)
	}
	if s.Investigations != 3 {
		t.Errorf("Investigations = %d, chcem 3", s.Investigations)
	}
	if fret.delCalls != 3 {
		t.Errorf("per-investigation delete volaný %d×, chcem 3 (jedna invest. = jeden loop-prechod)", fret.delCalls)
	}
}

// ---- retentionBootStore (entrypoint montáž, fail-fast error vetvy bez DB) -----

// retBootTel — validná telemetria pre retentionBootStore (volá tel.Logger;
// offline identita cez testTelConfig, žiadny reader).
func retBootTel(t *testing.T) *telemetry.Telemetry {
	t.Helper()
	tel, err := telemetry.Init(context.Background(), testTelConfig(), telemetry.WithoutGlobalRegistration())
	if err != nil {
		t.Fatalf("telemetry.Init: %v", err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	return tel
}

// TestRetentionBootStoreConfigError — neplatný GNOT_DB_MAX_CONNS → store.ConfigFromEnv
// chyba → retentionBootStore logne chybu a vráti (nil, err) (fail-fast montáž,
// chyba menuje PREMENNÚ nie hodnotu — secret §4.4).
func TestRetentionBootStoreConfigError(t *testing.T) {
	t.Setenv("GNOT_DB_MAX_CONNS", "abc")
	t.Setenv("GNOT_DATABASE_URL", "")
	pool, err := retentionBootStore(context.Background(), retBootTel(t))
	if err == nil {
		t.Fatal("neplatný GNOT_DB_MAX_CONNS musí zlyhať")
	}
	if pool != nil {
		t.Error("pri chybe konfigurácie nesmie vzniknúť pool")
	}
	if !strings.Contains(err.Error(), "GNOT_DB_MAX_CONNS") {
		t.Errorf("chyba ne menuje premennú: %v", err)
	}
}

// TestRetentionBootStorePoolError — platná konfigurácia ale neplatný DSN →
// store.NewPool (pgxpool.ParseConfig) zlyhá → (nil, err). Montáž sa nespojí
// s neplatným DSN (fail-fast parse chyba, nie hang na timeout).
func TestRetentionBootStorePoolError(t *testing.T) {
	t.Setenv("GNOT_DATABASE_URL", "postgres://%neplatny-dsn")
	pool, err := retentionBootStore(context.Background(), retBootTel(t))
	if err == nil {
		t.Fatal("neplatný DSN musí zlyhať (store.NewPool parse)")
	}
	if pool != nil {
		t.Error("pri chybe poolu nesmie vzniknúť pool")
	}
}

// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S5: fakeRetentionRepo += ListClosedWithCompleteEvidence (completeIDs/completeErr seam pre backstop downsizingu))
// Modified by AI Kilo (CSA implementor), used model gti-litellm/deepseek-v4.1-flash (review finding S6: retDeps.downsizedBytes = metrics.EvidenceDownsizedBytesTotal — backstop downsizing zapisuje do rovnakej série ako close hook)
// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
