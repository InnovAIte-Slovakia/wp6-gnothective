// CT-1 — wiring testy notifikačného kompozičného koreňa (default
// build, bez DB a bez dockeru). Pokrývajú metódy notify_adapters.go, ktoré
// pred #92 nemali žiadny test (inventúra 0 % krytia U1):
//   - store→core adaptéry: ListRules (projekcia byte-za-byte + prenos limitu),
//     LastSent (UUID sa paruje PRED volaním repo, NULL → nulový čas),
//     ListByInvestigation (nil repo bezpečný, NULL texty → prázdny reťazec),
//   - montážne funkcie: buildNotifyDigestWiring (overené BEHOM agregátu cez
//     zložené repo, nie inšpekciou polí), buildNotifyDispatcher (nil repo =
//     routing vypnutý bez chyby, zlý owners CSV = chyba), notifyLoader,
//   - životný cyklus digest workera: startNotifyDigest / startNotifyDigestWorker
//     (chýbajúci seam = žiadna gorutina, prítomný = wg odpočítaný po cancel),
//   - determinizmus dňa: untilNext a todayKey s injektovanou zónou (test
//     nezávisí od systémovej zóny buildu — apko image môže mať chýbajúce tzdata),
//   - reťazenie hookov chainOnClosed/chainOnTerminal (poradie, nil skip),
//   - contentBody (plain-text telo bez tichého vynechania krokov),
//   - collectClusterSeverities (ErrNotFound člen sa preskočí, iná chyba
//     propaguje, prázdna/NULL severity sa nepridáva),
//   - notifyMetrics.Route/Recipients exponované skutočnému /metrics scrapu.
//
// Na rozdiel od metrics_scrape_contract_test.go (ten tvorí inštrumenty priamo)
// tento súbor volá adaptérové metódy: testovací význam je, že adaptér kontraktovú
// sériu skutočne vytvorí a mapuje labely, nielen že kompiluje.
package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// ------------------------------------------------------------------ fakes ---

// wiringNotificationRepo — store.NotificationRepository s pravidlami v pamäti.
// ListRules a LastSentForRuleCluster sú jediné metódy v ceste testu; zvyšok
// dedí nil-interface z embedded rozhrania, takže nečakané volanie padne hlasno.
type wiringNotificationRepo struct {
	store.NotificationRepository

	rules   []store.NotificationRule
	listErr error
	gotLim  int32
	calls   int

	lastSent  pgtype.Timestamptz
	lastRetry pgtype.Timestamptz
	sentErr   error
	gotRule   pgtype.UUID
	gotClus   pgtype.UUID
	sentCalls int
}

func (f *wiringNotificationRepo) ListRules(_ context.Context, limit int32) ([]store.NotificationRule, error) {
	f.calls++
	f.gotLim = limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.rules, nil
}

func (f *wiringNotificationRepo) LastSentForRuleCluster(_ context.Context, ruleID, clusterID pgtype.UUID) (pgtype.Timestamptz, pgtype.Timestamptz, error) {
	f.sentCalls++
	f.gotRule = ruleID
	f.gotClus = clusterID
	if f.sentErr != nil {
		return pgtype.Timestamptz{}, pgtype.Timestamptz{}, f.sentErr
	}
	return f.lastSent, f.lastRetry, nil
}

// wiringFeedbackRepo — store.FeedbackRepository s riadkami E-08 v pamäti.
type wiringFeedbackRepo struct {
	store.FeedbackRepository

	rows  []store.InvestigationFeedback
	err   error
	gotID pgtype.UUID
	calls int
}

func (f *wiringFeedbackRepo) ListByInvestigation(_ context.Context, invID pgtype.UUID) ([]store.InvestigationFeedback, error) {
	f.calls++
	f.gotID = invID
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

// wiringSeverityProblemRepo — ProblemRepository s Get podľa ID, vrátane
// ErrNotFound vetvy a zameniteľnej inej chyby.
type wiringSeverityProblemRepo struct {
	store.ProblemRepository

	byID  map[string]store.ProblemInstance
	fatal error
	calls int
}

func (f *wiringSeverityProblemRepo) Get(_ context.Context, id pgtype.UUID) (store.ProblemInstance, error) {
	f.calls++
	if f.fatal != nil {
		return store.ProblemInstance{}, f.fatal
	}
	inst, ok := f.byID[id.String()]
	if !ok {
		return store.ProblemInstance{}, store.ErrNotFound
	}
	return inst, nil
}

// wiringCountingDigestSource — DigestSource s počítadlom volaní: dôkaz, že
// worker TIKA (nie len že nabehol). Zdieľaný medzi worker gorutinou a testom.
type wiringCountingDigestSource struct {
	entries []notify.DigestEntry

	mu    sync.Mutex
	calls int
}

func (f *wiringCountingDigestSource) DigestEntries(context.Context, domain.Severity) ([]notify.DigestEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.entries, nil
}

func (f *wiringCountingDigestSource) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// ------------------------------------------------------- ListRules adaptér --

// TestNotifyRulesReaderMapsRows — projekcia E-12 je byte-za-byte: jsonb match
// sa Neparsovan (parsuje rules engine, AK-501-1), UUID ide kanonickým textom a
// limit sa prenáša na store (inak by adapter ticho zmenil strop čítania).
func TestNotifyRulesReaderMapsRows(t *testing.T) {
	t.Parallel()
	ruleID := store.NewID()
	match := []byte(`{"severity":["high"],"service":["api"]}`)
	repo := &wiringNotificationRepo{rules: []store.NotificationRule{{
		ID: ruleID, Match: match, Channel: "email", Target: "owner@x",
		Template: "t1", MuteWindow: 3600, MinInterval: 60,
	}}}

	views, err := notifyRulesReader{repo: repo}.ListRules(t.Context(), 137)
	if err != nil {
		t.Fatalf("ListRules: %v", err)
	}
	if repo.calls != 1 || repo.gotLim != 137 {
		t.Errorf("store volaní=%d limit=%d, chcem 1/137", repo.calls, repo.gotLim)
	}
	if len(views) != 1 {
		t.Fatalf("pohľadov = %d, chcem 1", len(views))
	}
	got := views[0]
	if got.ID != ruleID.String() {
		t.Errorf("ID = %q, chcem %q", got.ID, ruleID.String())
	}
	if string(got.Match) != string(match) {
		t.Errorf("Match = %q, chcem nezmenený %q", got.Match, match)
	}
	if got.Channel != "email" || got.Target != "owner@x" || got.Template != "t1" {
		t.Errorf("kanál/cieľ/šablóna = %q/%q/%q", got.Channel, got.Target, got.Template)
	}
	if got.MuteWindow != 3600 || got.MinInterval != 60 {
		t.Errorf("mute/interval = %d/%d, chcem 3600/60", got.MuteWindow, got.MinInterval)
	}
}

// TestNotifyRulesReaderPropagatesError — chyba repo nie je tichý prázdny
// zoznam: rules engine by inak rozhodol „žiadne pravidlá" z výpadku DB.
func TestNotifyRulesReaderPropagatesError(t *testing.T) {
	t.Parallel()
	boom := errors.New("db down")
	views, err := notifyRulesReader{repo: &wiringNotificationRepo{listErr: boom}}.ListRules(t.Context(), 10)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, chcem %v", err, boom)
	}
	if views != nil {
		t.Errorf("pri chybe MUSÍ ísť nil rez, nie prázdny zoznam: %v", views)
	}
}

// -------------------------------------------------------- LastSent adaptér --

// TestNotifySentProviderParsesUUIDsBeforeRepo — neplatný UUID nesmie doklepať
// až do store (dostal by smeti a vrátil nezrozumiteľnú chybu); obe ID sa
// parujú PRED volaním a pri chybe zostáva zero záznam.
func TestNotifySentProviderParsesUUIDsBeforeRepo(t *testing.T) {
	t.Parallel()
	ruleID, clusterID := store.NewID(), store.NewID()
	cases := []struct {
		name     string
		rule     string
		cluster  string
		repo     *wiringNotificationRepo
		wantCall int
	}{
		{name: "neplatné rule id", rule: "nie-uuid", cluster: clusterID.String(), repo: &wiringNotificationRepo{}},
		{name: "prázdne cluster id", rule: ruleID.String(), cluster: "", repo: &wiringNotificationRepo{}},
		{name: "chyba repo", rule: ruleID.String(), cluster: clusterID.String(),
			repo: &wiringNotificationRepo{sentErr: errors.New("timeout")}, wantCall: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec, err := notifySentProvider{repo: tc.repo}.LastSent(t.Context(), tc.rule, tc.cluster)
			if err == nil {
				t.Fatal("očakávam chybu")
			}
			if tc.repo.sentCalls != tc.wantCall {
				t.Errorf("repo volaní = %d, chcem %d", tc.repo.sentCalls, tc.wantCall)
			}
			if rec != (notify.SentRecord{}) {
				t.Errorf("pri chybe musí zostať zero záznam, dostali sme %+v", rec)
			}
		})
	}
}

// TestNotifySentProviderMapsNullableColumns — platná história: oba časové
// stĺpce sa preložia do záznamu, E-13 identifikátory sa vracajú ako vstupné
// reťazce (core nesmie vidieť pgtype) a NULL = nulový čas, nie epocha.
func TestNotifySentProviderMapsNullableColumns(t *testing.T) {
	t.Parallel()
	ruleID, clusterID := store.NewID(), store.NewID()
	sentAt := time.Date(2026, 9, 12, 8, 30, 0, 0, time.UTC)
	retryAt := sentAt.Add(2 * time.Hour)
	repo := &wiringNotificationRepo{
		lastSent:  pgtype.Timestamptz{Time: sentAt, Valid: true},
		lastRetry: pgtype.Timestamptz{Time: retryAt, Valid: true},
	}

	rec, err := notifySentProvider{repo: repo}.LastSent(t.Context(), ruleID.String(), clusterID.String())
	if err != nil {
		t.Fatalf("LastSent: %v", err)
	}
	if repo.gotRule != ruleID || repo.gotClus != clusterID {
		t.Errorf("store dostal %+v/%+v, chcem %v/%v", repo.gotRule, repo.gotClus, ruleID, clusterID)
	}
	if rec.RuleID != ruleID.String() || rec.ClusterID != clusterID.String() {
		t.Errorf("identifikátory = %q/%q", rec.RuleID, rec.ClusterID)
	}
	if !rec.LastSentAt.Equal(sentAt) || !rec.LastRetryAt.Equal(retryAt) {
		t.Errorf("časy = %v/%v, chcem %v/%v", rec.LastSentAt, rec.LastRetryAt, sentAt, retryAt)
	}

	empty, err := notifySentProvider{repo: &wiringNotificationRepo{}}.
		LastSent(t.Context(), ruleID.String(), clusterID.String())
	if err != nil {
		t.Fatalf("LastSent bez histórie: %v", err)
	}
	if !empty.LastSentAt.IsZero() || !empty.LastRetryAt.IsZero() {
		t.Errorf("bez histórie = nulové časy, dostali sme %v/%v", empty.LastSentAt, empty.LastRetryAt)
	}
}

// --------------------------------------------- ListByInvestigation adaptér --

// TestFeedbackAdapterNilRepoAndBadID — nil repo = prázdny pohľad (nie pád):
// tier engine beží aj bez E-08 (dokumentovaná medzera); neplatné ID je chyba
// a repo sa pri nesmie volať.
func TestFeedbackAdapterNilRepoAndBadID(t *testing.T) {
	t.Parallel()
	rows, err := feedbackAdapter{}.ListByInvestigation(t.Context(), store.NewID().String())
	if err != nil || rows != nil {
		t.Fatalf("nil repo = nil, nil; dostali sme %v, %v", rows, err)
	}
	repo := &wiringFeedbackRepo{}
	adapter := feedbackAdapter{repo: repo}
	if _, err := adapter.ListByInvestigation(t.Context(), "zlé-id"); err == nil {
		t.Fatal("neplatné UUID musí byť chyba")
	}
	if repo.calls != 0 {
		t.Errorf("pri neplatnom ID sa store volať nesmie (volaní=%d)", repo.calls)
	}
}

// TestFeedbackAdapterMapsNullTexts — NULL korekcia/poznámka idú na prázdny
// reťazec (core rozlišuje „bez korekcie" prázdym textom); hodnoty a UUID sa
// preložia; chyba store propaguje.
func TestFeedbackAdapterMapsNullTexts(t *testing.T) {
	t.Parallel()
	invID, fbID := store.NewID(), store.NewID()
	repo := &wiringFeedbackRepo{rows: []store.InvestigationFeedback{
		{
			ID: fbID, InvestigationID: invID, Rating: "incorrect",
			CorrectedRootCause: store.Text("iný root cause"), CreatedBy: "oper",
		},
		{ID: store.NewID(), InvestigationID: invID, Rating: "confirmed", CreatedBy: "oper2"},
	}}

	views, err := feedbackAdapter{repo: repo}.ListByInvestigation(t.Context(), invID.String())
	if err != nil {
		t.Fatalf("ListByInvestigation: %v", err)
	}
	if repo.gotID != invID {
		t.Errorf("store dostal ID %v, chcem %v", repo.gotID, invID)
	}
	if len(views) != 2 {
		t.Fatalf("pohľadov = %d, chcem 2", len(views))
	}
	if views[0].ID != fbID.String() || views[0].InvestigationID != invID.String() {
		t.Errorf("UUID mapa = %q/%q", views[0].ID, views[0].InvestigationID)
	}
	if views[0].Rating != "incorrect" || views[0].CorrectedRootCause != "iný root cause" {
		t.Errorf("riadok 0 = %+v", views[0])
	}
	if views[1].CorrectedRootCause != "" || views[1].Note != "" {
		t.Errorf("NULL stĺpce sa mapujú na prázdny reťazec, dostali sme %+v", views[1])
	}

	bad := &wiringFeedbackRepo{err: errors.New("db down")}
	badAdapter := feedbackAdapter{repo: bad}
	if _, err := badAdapter.ListByInvestigation(t.Context(), invID.String()); err == nil {
		t.Fatal("chyba store musí propagovať")
	}
}

// ------------------------------------------------------------- contentBody --

// TestContentBodyLayout — telo je plain text v sekciách (review finding S2): „ČO SA
// DEJE" (pôvodné polia okrem linku), „ČO SKONTROLOVAŤ" (kroky s pomlčkou),
// posledný riadok „Detail: <url>" (link RAZ — pôvodné telo ho nieslo dvakrát).
// Prázdne pole sa vynechá, prázdny obsah = prázdne telo (SMTP M4b posiela telo
// ako text, žiadne HTML značky).
func TestContentBodyLayout(t *testing.T) {
	t.Parallel()
	c := &notify.Content{
		Fields: [notify.ContentFieldCount]string{
			"čo: výpadok api", "", "verdict: PROVEN", "", "", "link: detail",
		},
		Steps:  []string{"restart", "over"},
		UILink: "https://ui.example/investigations/c1",
	}
	want := "WHAT IS HAPPENING\nčo: výpadok api\nverdict: PROVEN\nWHAT TO CHECK\n- restart\n- over\nDetail: https://ui.example/investigations/c1"
	if got := contentBody(c); got != want {
		t.Errorf("telo sa nelíši:\ndostali sme: %q\nchcem:       %q", got, want)
	}
	if got := contentBody(&notify.Content{}); got != "" {
		t.Errorf("prázdny obsah = prázdne telo, dostali sme %q", got)
	}
}

// ----------------------------------------- collectClusterSeverities (E-02) --

// TestCollectClusterSeveritiesSkipsMissingMember — chýbajúci člen (kopa
// medzitým zmenšená) sa preskočí; poradia členov sa zachová a iná chyba
// propaguje (skúška v samostatnom teste).
func TestCollectClusterSeveritiesSkipsMissingMember(t *testing.T) {
	t.Parallel()
	found1, found2, missing := store.NewID(), store.NewID(), store.NewID()
	problems := &wiringSeverityProblemRepo{byID: map[string]store.ProblemInstance{
		found1.String(): {ID: found1, SeverityMedian: store.Text("high")},
		found2.String(): {ID: found2, SeverityMedian: store.Text("critical")},
	}}
	members := []store.ClusterMember{
		{ProblemInstanceID: found1}, {ProblemInstanceID: missing}, {ProblemInstanceID: found2},
	}

	got, err := collectClusterSeverities(t.Context(), problems, members)
	if err != nil {
		t.Fatalf("collectClusterSeverities: %v", err)
	}
	if len(got) != 2 || got[0] != "high" || got[1] != "critical" {
		t.Errorf("severity = %v, chcem [high critical] (chybajúci člen preskočený)", got)
	}
	if problems.calls != 3 {
		t.Errorf("Get volaní = %d, chcem 3", problems.calls)
	}
}

// TestCollectClusterSeveritiesEmptySeverityNotInvented — NULL ani prázdna
// SeverityMedian nesmie vstúpiť do mediánu ako hodnota (nikdy fake hodnota).
func TestCollectClusterSeveritiesEmptySeverityNotInvented(t *testing.T) {
	t.Parallel()
	nullID, blankID := store.NewID(), store.NewID()
	problems := &wiringSeverityProblemRepo{byID: map[string]store.ProblemInstance{
		nullID.String():  {ID: nullID, SeverityMedian: pgtype.Text{}},
		blankID.String(): {ID: blankID, SeverityMedian: store.Text("")},
	}}
	got, err := collectClusterSeverities(t.Context(), problems,
		[]store.ClusterMember{{ProblemInstanceID: nullID}, {ProblemInstanceID: blankID}})
	if err != nil {
		t.Fatalf("collectClusterSeverities: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("prázdna severity sa nepridáva, dostali sme %v", got)
	}
}

// TestCollectClusterSeveritiesPropagatesRealError — iná ako ErrNotFound chyba
// sa nesmie tváriť ako „člen chýba" (inak by medián ticho zriedil dáta).
func TestCollectClusterSeveritiesPropagatesRealError(t *testing.T) {
	t.Parallel()
	boom := errors.New("connection reset")
	problems := &wiringSeverityProblemRepo{fatal: boom}
	got, err := collectClusterSeverities(t.Context(), problems,
		[]store.ClusterMember{{ProblemInstanceID: store.NewID()}})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, chcem %v", err, boom)
	}
	if got != nil {
		t.Errorf("pri chybe = nil rez, dostali sme %v", got)
	}
}

// ------------------------------------------------------- reťazenie hookov ---

// TestChainOnClosedOrderAndNilSkip — poradie volaní je poradie argumentov
// (materializácia MUSÍ predchádzať routing — report.json má byť self-contained),
// nil hooky sa vynechajú, jeden hook sa vráti priamo bez obálky.
func TestChainOnClosedOrderAndNilSkip(t *testing.T) {
	t.Parallel()
	var order []string
	hook := func(tag string) func(context.Context, string) {
		return func(_ context.Context, id string) { order = append(order, tag+":"+id) }
	}

	if chainOnClosed() != nil {
		t.Error("bez hookov = nil (manager má vlastný nil-safe no-op)")
	}
	if chainOnClosed(nil, nil) != nil {
		t.Error("len nil hooky = nil")
	}

	chainOnClosed(nil, hook("a"), nil, hook("b"))(t.Context(), "inv-1")
	if got := strings.Join(order, ","); got != "a:inv-1,b:inv-1" {
		t.Errorf("poradie = %q, chcem a:inv-1,b:inv-1", got)
	}

	order = nil
	single := chainOnClosed(nil, hook("len"), nil)
	if single == nil {
		t.Fatal("jeden hook sa má vrátiť, nie nil")
	}
	single(t.Context(), "inv-2")
	if len(order) != 1 || order[0] != "len:inv-2" {
		t.Errorf("jeden hook = %v", order)
	}
}

// TestChainOnTerminalOrderAndNilSkip — rovnaká sémantika pre OnTerminal
// (štvorm parameterový hook: investigácia, from, to, dôvod).
func TestChainOnTerminalOrderAndNilSkip(t *testing.T) {
	t.Parallel()
	type call struct{ tag, id, to string }
	var calls []call
	hook := func(tag string) func(context.Context, string, string, string, string) {
		return func(_ context.Context, id, _, to, _ string) { calls = append(calls, call{tag, id, to}) }
	}

	if chainOnTerminal() != nil {
		t.Error("bez hookov = nil")
	}
	chainOnTerminal(nil, hook("notify"), hook("druhe"))(t.Context(),
		"inv-9", "investigating", "failed", "llm_unavailable")
	if len(calls) != 2 {
		t.Fatalf("volaní = %d, chcem 2", len(calls))
	}
	if calls[0].tag != "notify" || calls[1].tag != "druhe" {
		t.Errorf("poradie = %v", calls)
	}
	if calls[0].id != "inv-9" || calls[0].to != "failed" {
		t.Errorf("parametre sa stratili: %+v", calls[0])
	}
}

// -------------------------------------------------- montáž digest wiringu ---

// TestBuildNotifyDigestWiringAssemblesRealRepos — montáž sa overuje BEHOM:
// agregát zložený z repo MUSÍ prejsť cestou Problems→Clusters→Investigations
// a označiť deň na globálnom riadku. Kópia montáže by tento test nespustil.
func TestBuildNotifyDigestWiringAssemblesRealRepos(t *testing.T) {
	t.Parallel()
	clusterID := store.NewID()
	memberID := store.NewID()
	problems := &fakeDigestProblems{
		byState: map[string][]store.ProblemInstance{"active": {
			{ID: memberID, Fingerprint: "fp-low", State: "active", SeverityMedian: store.Text("low")},
		}},
		byID: map[string]store.ProblemInstance{
			memberID.String(): {ID: memberID, Fingerprint: "fp-low", State: "active", SeverityMedian: store.Text("low")},
		},
	}
	clusters := &fakeDigestClusters{members: map[string][]pgtype.UUID{clusterID.String(): {memberID}}}
	invs := &fakeDigestInvestigations{byCluster: map[string][]store.Investigation{
		clusterID.String(): {{ID: store.NewID(), ProblemClusterID: clusterID, State: "closed"}},
	}}
	tierRepo := newFakeTierStateRepo()
	repos := store.Repos{
		Problems: problems, Clusters: clusters, Investigations: invs,
		TierState: tierRepo, Reports: &fakeReportRepo{},
	}
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, time.UTC)

	w := buildNotifyDigestWiring(repos, nil, fixedNow(now), bratislavaLoc(), invLogger{log: nilLoggerSlog()})
	if w.src == nil || w.state == nil {
		t.Fatal("montáž musí zložiť zdroj agregátu aj tier stav z repo")
	}
	if w.threshold != domain.SeverityHigh {
		t.Errorf("threshold = %q, chcem high (viazaná norma docs/02:353)", w.threshold)
	}
	if w.loc == nil {
		t.Error("loc musí byť nastavená (deň digestu sa počíta v zóne)")
	}

	w.runDigest(t.Context())
	global, ok := tierRepo.rows[""]
	if !ok {
		t.Fatal("neprázdny agregát musí označiť deň na globálnom riadku")
	}
	if global.LastDigestDay != w.todayKey(now) {
		t.Errorf("day_key = %q, chcem %q", global.LastDigestDay, w.todayKey(now))
	}
	if global.Tier != notify.TierDigest {
		t.Errorf("tier = %q, chcem digest", global.Tier)
	}
}

// TestBuildNotifyDigestWiringNilMeterIsUsable — meter nil = metriky existujú
// len bez inštrumentov (best-effort: agregát je dôležitejší než jeho histogram,
// žiadny pád ani nil dereferencia).
func TestBuildNotifyDigestWiringNilMeterIsUsable(t *testing.T) {
	t.Parallel()
	w := buildNotifyDigestWiring(store.Repos{Problems: &fakeDigestProblems{}}, nil,
		fixedNow(time.Now()), nil, invLogger{log: nilLoggerSlog()})
	if w.metrics == nil {
		t.Fatal("wiring má metriky vždy (no-op inštrumenty), nie nil")
	}
	w.metrics.DigestEntries(3)
	w.metrics.Tier(notify.Tier1, notify.ResultEmitted)
}

// TestStartNotifyDigestWorkerNoProblemRepoNoGoroutine — chýbajúci E-02 =
// worker sa nespustí (žiadna gorutina naprázdno): wg je ihneď odpočítateľný.
// S E-02 gorutina existuje a po zrušení ctx sa odpočíta (Add/Done párovanie —
// inak by waitAll v serve blokoval navždy pred pool.Close()).
func TestStartNotifyDigestWorkerNoProblemRepoNoGoroutine(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	startNotifyDigestWorker(t.Context(), &wg, store.Repos{}, nil,
		fixedNow(time.Now()), nil, invLogger{log: nilLoggerSlog()})
	if !waitGroupWithin(&wg, 2*time.Second) {
		t.Fatal("bez Problem repository sa worker nesmie spustiť (wg visí)")
	}

	ctx, cancel := context.WithCancel(context.Background())
	startNotifyDigestWorker(ctx, &wg, store.Repos{Problems: &fakeDigestProblems{}}, nil,
		fixedNow(time.Now()), nil, invLogger{log: nilLoggerSlog()})
	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("digest worker sa musí odpočítať po zrušení ctx")
	}
}

// TestStartNotifyDigestNilSourceNoGoroutine — nil DigestSource = žiadna
// gorutina (rovnaká úvaha ako investigate worker: tichý beh zakázaný).
func TestStartNotifyDigestNilSourceNoGoroutine(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	startNotifyDigest(t.Context(), &wg, notifyDigestWiring{
		now: fixedNow(time.Now()), loc: time.UTC, log: invLogger{log: nilLoggerSlog()},
	})
	if !waitGroupWithin(&wg, 2*time.Second) {
		t.Fatal("nil src = žiadna gorutina")
	}
}

// TestStartNotifyDigestFiresAndStops — injektovaný čas tesne pred 06:00:
// timer padne po ~ms, agregát sa reálne spočíta (zdroj zavolaný, deň označený)
// a po zrušení ctx worker skončí. loc = UTC, takže test nezávisí od zóny buildu.
func TestStartNotifyDigestFiresAndStops(t *testing.T) {
	t.Parallel()
	fire := time.Date(2026, 9, 13, 5, 59, 59, 900_000_000, time.UTC)
	src := &wiringCountingDigestSource{entries: []notify.DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow, ProblemSummary: "api — low"},
	}}
	tierRepo := newFakeTierStateRepo()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	startNotifyDigest(ctx, &wg, notifyDigestWiring{
		src: src, state: tierStateAdapter{repo: tierRepo},
		now: fixedNow(fire), loc: time.UTC, threshold: domain.SeverityHigh,
		log: invLogger{log: nilLoggerSlog()},
	})

	if !eventuallyTrue(5*time.Second, func() bool { return src.count() > 0 }) {
		t.Fatal("digest sa nespustil (timer sa nepočítal z injektovaného času)")
	}
	cancel()
	if !waitGroupWithin(&wg, 5*time.Second) {
		t.Fatal("worker sa musí odpočítať po ctx cancel")
	}
	if _, ok := tierRepo.rows[""]; !ok {
		t.Error("neprázdny digest musí označiť deň")
	}
}

// ---------------------------------------------- untilNext / deň kľúč (UTC) --

// TestUntilNextNeverNonPositive — do najbližšej 06:00: kladný interval pre
// všetky hranice (nezáporný by Reset okamžite spustil busy-loop). Presne
// 06:00 už nastalo → počítame zajtrajšok (interval [fire, fire+24 h)).
func TestUntilNextNeverNonPositive(t *testing.T) {
	t.Parallel()
	w := notifyDigestWiring{}
	cases := []struct {
		name string
		now  time.Time
		want time.Duration
	}{
		{"tesne pred 06:00", time.Date(2026, 9, 13, 5, 59, 59, 0, time.UTC), time.Second},
		{"presne 06:00 = zajtra", time.Date(2026, 9, 13, 6, 0, 0, 0, time.UTC), 24 * time.Hour},
		{"hneď po 06:00", time.Date(2026, 9, 13, 6, 0, 1, 0, time.UTC), 24*time.Hour - time.Second},
		{"polnoc", time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC), 6 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := w.untilNext(tc.now, time.UTC)
			if got <= 0 {
				t.Fatalf("interval = %v, chcem kladné", got)
			}
			if got != tc.want {
				t.Errorf("interval = %v, chcem %v", got, tc.want)
			}
		})
	}
}

// TestDigestTodayKeyUsesInjectedZone — deň kľúč sa počíta z injektovanej zóny:
// 23:30 UTC je už 01:30 nasledujúceho dňa v Europe/Bratislava. Kľúč MUSÍ
// zodpovedať zóne wiringu, nie systémovej zóne buildu.
func TestDigestTodayKeyUsesInjectedZone(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 13, 23, 30, 0, 0, time.UTC)
	if got := (notifyDigestWiring{loc: time.UTC}).todayKey(now); got != "2026-09-13" {
		t.Errorf("UTC kľúč = %q, chcem 2026-09-13", got)
	}
	// Bratislava vetva sa overí len keď je tzdata k dispozícii (inak produkt
	// padá na UTC fallback s WARN — túto vetvu testuje requireTZOrSkip).
	if bratislavaLoc().String() != "UTC" {
		if got := (notifyDigestWiring{loc: bratislavaLoc()}).todayKey(now); got != "2026-09-14" {
			t.Errorf("Bratislava kľúč = %q, chcem 2026-09-14", got)
		}
	}
}

// ------------------------------------------------- buildNotifyDispatcher ---

// TestBuildNotifyDispatcherNilRepoDisablesRouting — bez E-12 repository nie je
// z čoho čítať pravidlá → nil dispatcher a žiadna chyba (služba beží ďalej,
// hook len WARN-uje); zlý owners CSV je naopak chyba (fail-fast konfigurácia).
func TestBuildNotifyDispatcherNilRepoDisablesRouting(t *testing.T) {
	t.Parallel()
	disp, err := buildNotifyDispatcher(config.Config{}, store.Repos{}, nil, invLogger{log: nilLoggerSlog()})
	if err != nil {
		t.Fatalf("nil repo = routing vypnutý bez chyby, dostali sme %v", err)
	}
	if disp != nil {
		t.Error("nil repo musí vrátiť nil dispatcher")
	}

	badCfg := config.Config{NotifyServiceOwners: "api"}
	if _, err := buildNotifyDispatcher(badCfg, store.Repos{Notifications: &wiringNotificationRepo{}},
		nil, invLogger{log: nilLoggerSlog()}); err == nil {
		t.Fatal("neplatný GNOT_NOTIFY_SERVICE_OWNERS musí byť chyba, nie tiché vypnutie")
	}
}

// TestBuildNotifyDispatcherDispatchesOverStoreRules — montáž je použiteľná:
// pravidlo z repository reálne spasuje routing a príjemcovia pochádzajú
// z authority matrix (v teste nie je hand-rolled dispatcher).
func TestBuildNotifyDispatcherDispatchesOverStoreRules(t *testing.T) {
	t.Parallel()
	ruleID := store.NewID()
	repo := &wiringNotificationRepo{rules: []store.NotificationRule{{
		ID: ruleID, Match: []byte(`{"severity":["high"]}`),
		Channel: "email", Target: "owner@x", Template: "t1",
	}}}
	appCfg := config.Config{NotifyServiceOwners: "api=api-owner@x"}

	disp, err := buildNotifyDispatcher(appCfg, store.Repos{Notifications: repo}, nil, invLogger{log: nilLoggerSlog()})
	if err != nil {
		t.Fatalf("buildNotifyDispatcher: %v", err)
	}
	if disp == nil {
		t.Fatal("s repo a platnou konfiguráciou MUSÍ dispatcher vzniknúť")
	}
	decs, err := disp.Dispatch(t.Context(), domain.NotificationContext{
		ClusterID: store.NewID().String(), Services: []string{"api"}, MaxSeverity: domain.SeverityHigh,
	})
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if len(decs) != 1 {
		t.Fatalf("rozhodnutí = %d, chcem 1", len(decs))
	}
	if decs[0].Result != notify.ResultMatched || decs[0].RuleID != ruleID.String() {
		t.Errorf("rozhodnutie = %+v, chcem matched pre %s", decs[0], ruleID)
	}
	if !strings.Contains(strings.Join(decs[0].Recipients, ","), "api-owner@x") {
		t.Errorf("príjemcovia = %v, chcem vlastníka api z authority matrix", decs[0].Recipients)
	}
}

// TestBuildNotifyDispatcherFailLoudUnknownEnum — neznáma hodnota enum dimenzie
// je chyba celého loadu pravidiel (fail-loud, AK-501-1), nie tichý skip
// pravidla (ktoré by prepustilo alert bez pravidla).
func TestBuildNotifyDispatcherFailLoudUnknownEnum(t *testing.T) {
	t.Parallel()
	repo := &wiringNotificationRepo{rules: []store.NotificationRule{{
		ID: store.NewID(), Match: []byte(`{"severity":["megasuper"]}`),
		Channel: "email", Target: "owner@x", Template: "t1",
	}}}
	disp, err := buildNotifyDispatcher(config.Config{}, store.Repos{Notifications: repo},
		nil, invLogger{log: nilLoggerSlog()})
	if err != nil {
		t.Fatalf("montáž sama zlyhať nesmie: %v", err)
	}
	_, err = disp.Dispatch(t.Context(), domain.NotificationContext{ClusterID: store.NewID().String()})
	if err == nil || !strings.Contains(err.Error(), "neznáma hodnota") {
		t.Fatalf("neznáma enum hodnota musí padnúť fail-loud, dostali sme %v", err)
	}
}

// ---------------------------------------------------------- notifyLoader ---

// TestNotifyLoaderWiresAllFourRepos — loader zložený z repo číta reálnu cestu
// (investigation → kopa → členovia → report) a vráti kontext kopy.
func TestNotifyLoaderWiresAllFourRepos(t *testing.T) {
	t.Parallel()
	clusterID := store.NewID()
	invID := store.NewID()
	memberID := store.NewID()
	clusters := newFakeClusters()
	clusters.members[clusterID] = []pgtype.UUID{memberID}
	repos := store.Repos{
		Investigations: &fakeStoreInvestigationRepo{inv: &store.Investigation{
			ID: invID, ProblemClusterID: clusterID, State: "closed",
		}},
		Clusters: clusters,
		Problems: &fakeProblemRepoForLoader{inst: store.ProblemInstance{
			ID: memberID, Fingerprint: "fp-1", State: "active",
			SeverityMedian: store.Text("high"), Anchors: []byte(`[{"type":"svc","value":"api"}]`),
		}},
		Reports: &fakeReportRepo{},
	}

	nctx, err := notifyLoader(repos).Load(t.Context(), invID.String())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if nctx.ClusterID != clusterID.String() {
		t.Errorf("cluster = %q, chcem %q", nctx.ClusterID, clusterID.String())
	}
	if len(nctx.Services) != 1 || nctx.Services[0] != "api" {
		t.Errorf("služby = %v, chcem [api]", nctx.Services)
	}
	if nctx.MaxSeverity != domain.SeverityHigh {
		t.Errorf("max severity = %q, chcem high", nctx.MaxSeverity)
	}
}

// -------------------------------------- notifyMetrics Route/Recipients -----

// TestNotifyMetricsRouteAndRecipientsExposeContract — adaptérové metódy MUSIA
// eksponovať rovnakú /metrics cestu ako main.serve: Route mapuje Result* na
// label result a sčítava per label, Recipients je histogram unit "1". Nil
// receiver aj nil inštrument nesmú spadať (best-effort montáž).
func TestNotifyMetricsRouteAndRecipientsExposeContract(t *testing.T) {
	t.Parallel()
	var nilMetrics *notifyMetrics
	nilMetrics.Route(notify.ResultMatched)
	nilMetrics.Recipients(2)

	zero := newNotifyMetrics(nil)
	zero.Route(notify.ResultMatched)
	zero.Recipients(1)

	tgt := newBareTarget(t)
	shared, err := telemetry.NewMetrics(tgt.tel.Meter())
	if err != nil {
		t.Fatalf("telemetry.NewMetrics: %v", err)
	}
	m := newNotifyMetrics(shared)
	m.Route(notify.ResultMatched)
	m.Route(notify.ResultMatched)
	m.Route(notify.ResultSkippedMute)
	m.Recipients(3)

	ex := parseExposition(t, tgt.scrape(t))
	matched := 0
	for _, s := range ex.samplesNamed(telemetry.MetricNotifyRouteTotal) {
		switch s.labels["result"] {
		case notify.ResultMatched:
			matched += int(s.value)
		case notify.ResultSkippedMute:
			if s.value != 1 {
				t.Errorf("skipped_mute = %v, chcem 1", s.value)
			}
		default:
			t.Errorf("neočakávaný label result=%q", s.labels["result"])
		}
	}
	if matched != 2 {
		t.Errorf("matched = %d, chcem 2 (sčítanie per label)", matched)
	}

	sum := float64(0)
	for _, s := range ex.samplesNamed(telemetry.MetricNotifyRecipients + "_sum") {
		sum += s.value
	}
	if sum != 3 {
		t.Errorf("notify_recipients sum = %v, chcem 3", sum)
	}
	if typ, ok := ex.familyType(telemetry.MetricNotifyRecipients); !ok || typ != "histogram" {
		t.Errorf("notify_recipients typ = %q/%v, chcem histogram", typ, ok)
	}
}

// ------------------------------------------------------------- pomôčky ------

// eventuallyTrue — obmedzené pollované čakanie (pitfall note: žiadny
// fixný sleep, podmienka sa overuje periodicky do deadline-u).
func eventuallyTrue(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// waitGroupWithin — wg odpočítaný do deadline-u: dôkaz Add/Done párovania,
// naopak dôkaz neprítomnosti gorutiny (negatívny test bez fixného spánku).
func waitGroupWithin(wg *sync.WaitGroup, timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
