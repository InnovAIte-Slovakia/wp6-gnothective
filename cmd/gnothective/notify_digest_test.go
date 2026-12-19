// requirement S6 — denný digest: klasifikácia agregátu a plánovanie 06:00 timeru
// (decision record D5/body 5; AK-502-3/5/6). Testy pokrývajú
//   - nextDigestFire: presne 06:00 → ZAJTRA (interval [fire, fire+24 h), beh na
//     hranici sa nesmie spustiť dvakrát), 05:59 → dnes 06:00,
//   - DST hranice Europe/Bratislava (posledná nedeľa marca/októbra): kotva sa
//     počíta z kalendárnych polí v zóne, preto sa wall-clock 06:00 nemení,
//   - runDigest: emitted → deň-mark (globálny riadok), prázdny agregát → BEZ
//     marku, chyba zdroja → surfaced (no silent skip),
//   - adaptér: `resolved` sa do agregátu nedostane (E3).
//
// Testy NIKDY nespia ani nečítajú systémový čas (injektovaný `now`), takže
// beh je deterministický aj na DST dňoch.
package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestRequireTZOrSkipBranches — D-4 guard: chýbajúca zóna (UTC sentinel) sa
// preskočí LEN bez CI/GNOT_TEST_REQUIRE_TZ; v CI je to FAIL. Testuje sa
// priamo helper (nie OS manipuláciou) — obe vetvy musia byť dokázateľné
// deterministicky.
func TestRequireTZOrSkipBranches(t *testing.T) {
	// Zóna k dispozícii → guard je no-op (žiadny skip, žiadny fail).
	t.Run("zóna dostupná = no-op", func(t *testing.T) {
		requireTZOrSkip(t, time.FixedZone("Europe/Bratislava", 3600))
	})

	// Chýbajúca zóna + CI → FAIL (regresia sa nesmie schovať za skip).
	t.Run("chýbajúca zóna v CI = FAIL", func(t *testing.T) {
		t.Setenv("CI", "true")
		// Helper sa volá na samostatnom *testing.T (fatalf by zhodil tento
		// test), preto sa overuje PREDIKÁT, ktorý je jedinou podmienkou
		// vetvy fail-vs-skip v requireTZOrSkip.
		if !tzRequired() {
			t.Fatal("CI=true musí vyžadovať tzdata (fail namiesto skipu)")
		}
	})

	// Chýbajúca zóna bez CI → skip je povolený (lokálny dev bez tzdb).
	t.Run("chýbajúca zóna bez CI = skip povolený", func(t *testing.T) {
		t.Setenv("GNOT_TEST_REQUIRE_TZ", "")
		_ = os.Unsetenv("GNOT_TEST_REQUIRE_TZ")
		_ = os.Unsetenv("CI")
		if tzRequired() {
			t.Fatal("bez CI a bez GNOT_TEST_REQUIRE_TZ sa nesmie vyžadovať tzdata (lokálny skip)")
		}
	})

	// Chýbajúca zóna + explicitný GNOT_TEST_REQUIRE_TZ → FAIL.
	t.Run("explicitný GNOT_TEST_REQUIRE_TZ = FAIL", func(t *testing.T) {
		_ = os.Unsetenv("CI")
		t.Setenv("GNOT_TEST_REQUIRE_TZ", "1")
		if !tzRequired() {
			t.Fatal("GNOT_TEST_REQUIRE_TZ musí vyžadovať tzdata")
		}
	})
}

// ------------------------------------------------------------------ timer --

// requireTZOrSkip — D-4: chýbajúca tzdb NESMIE byť ticho preskočená v CI.
// V prostredí, kde je tzdata POVINNÉ (CI alebo explicitné GNOT_TEST_REQUIRE_TZ=1),
// chýbajúca zóna znamená FAIL — inak by DST regresia prešla zelená všade tam,
// kde na nej najviac záleží. Lokálne (bez tzdb, bez CI) sa preskočí s jasným
// dôvodom, aby bol skip viditeľný v `go test -v`.
func requireTZOrSkip(t *testing.T, loc *time.Location) {
	t.Helper()
	if loc != time.UTC {
		return
	}
	if tzRequired() {
		t.Fatalf("tzdata Europe/Bratislava nedostupné, ale prostredie vyžaduje korektnú zónu " +
			"(GNOT_TEST_REQUIRE_TZ/CI nastavené) — image MUSÍ niesť tzdata (ana/13 T-502, D-4)")
	}
	t.Skipf("Europe/Bratislava tzdata nedostupné (GNOT_TEST_REQUIRE_TZ ani CI nie je nastavené) — DST test preskočený")
}

// tzRequired — je tzdata v tomto prostredí POVINNÉ? (D-4: CI alebo explicitný
// GNOT_TEST_REQUIRE_TZ=1). Vytiahnuté ako predikát, aby bolo možné obe vetvy
// guardu testovať deterministicky bez OS manipulácie.
func tzRequired() bool {
	if _, ok := os.LookupEnv("GNOT_TEST_REQUIRE_TZ"); ok {
		return true
	}
	_, ok := os.LookupEnv("CI")
	return ok
}

// TestNextDigestFireBoundaries — kotva 06:00 Europe/Bratislava: pred hranicou
// dnes, na hranici a po nej zajtra. Presne 06:00 = UŽ NASTALO (vráti zajtra).
func TestNextDigestFireBoundaries(t *testing.T) {
	t.Parallel()
	loc := bratislavaLoc()
	requireTZOrSkip(t, loc)
	cases := []struct {
		name string
		from time.Time
		want time.Time
	}{
		{
			name: "05:59 dnes → dnes 06:00",
			from: time.Date(2026, 9, 13, 5, 59, 0, 0, loc),
			want: time.Date(2026, 9, 13, 6, 0, 0, 0, loc),
		},
		{
			name: "00:00 dnes → dnes 06:00",
			from: time.Date(2026, 9, 13, 0, 0, 0, 0, loc),
			want: time.Date(2026, 9, 13, 6, 0, 0, 0, loc),
		},
		{
			name: "presne 06:00 → ZAJTRA 06:00 (hranica už nastala)",
			from: time.Date(2026, 9, 13, 6, 0, 0, 0, loc),
			want: time.Date(2026, 9, 14, 6, 0, 0, 0, loc),
		},
		{
			name: "06:00:01 → zajtra 06:00",
			from: time.Date(2026, 9, 13, 6, 0, 1, 0, loc),
			want: time.Date(2026, 9, 14, 6, 0, 0, 0, loc),
		},
		{
			name: "23:59 → zajtra 06:00",
			from: time.Date(2026, 9, 13, 23, 59, 0, 0, loc),
			want: time.Date(2026, 9, 14, 6, 0, 0, 0, loc),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := nextDigestFire(tc.from, loc)
			if !got.Equal(tc.want) {
				t.Fatalf("nextDigestFire(%s) = %s, chcem %s", tc.from, got, tc.want)
			}
			if !got.After(tc.from) {
				t.Fatalf("nextDigestFire musí byť VŽDY v budúcnosti, got %s <= %s", got, tc.from)
			}
		})
	}
}

// TestNextDigestFireDSTSpring — posledná nedeľa marca 2026 (CET→CEST, 02:00 →
// 03:00; deň má 23 h). Kotva 06:00 je po prechode, preto je to 06:00 CEST —
// testuje sa, že sa počíta z KALENDÁRNYCH polí v zóne a nie sčítaním 24 h.
func TestNextDigestFireDSTSpring(t *testing.T) {
	t.Parallel()
	loc := bratislavaLoc()
	requireTZOrSkip(t, loc)
	// Posledná nedeľa marca 2026 = 29. 3. 2026 (prechod 02:00 → 03:00).
	from := time.Date(2026, 3, 29, 4, 0, 0, 0, loc) // 04:00 CEST (po prechode)
	got := nextDigestFire(from, loc)
	want := time.Date(2026, 3, 29, 6, 0, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("DST jar: nextDigestFire(%s) = %s, chcem %s", from, got, want)
	}
	if h, m := got.Hour(), got.Minute(); h != 6 || m != 0 {
		t.Fatalf("kotva sa musí držať na wall-clock 06:00, got %02d:%02d", h, m)
	}
	// Deň prechodu má 23 h: 06:00 nasledujúceho dňa je 23 h po 06:00 tohto dňa.
	next := nextDigestFire(want, loc)
	if d := next.Sub(got); d != 24*time.Hour {
		// 29.→30. 3. je už bez prechodu (normálny 24 h deň) — overuje sa len
		// to, že ďalšia kotva je o 24 h a stále na 06:00.
		t.Fatalf("nasledujúca kotva má byť +24 h, got %s", d)
	}
}

// TestNextDigestFireDSTAutumn — posledná nedeľa októbra 2026 (CEST→CET, 03:00
// → 02:00; deň má 25 h). Kotva 06:00 sa NESMIE posunúť na 05:00/07:00.
func TestNextDigestFireDSTAutumn(t *testing.T) {
	t.Parallel()
	loc := bratislavaLoc()
	requireTZOrSkip(t, loc)
	// Posledná nedeľa októbra 2026 = 25. 10. 2026 (prechod 03:00 → 02:00).
	from := time.Date(2026, 10, 25, 1, 0, 0, 0, loc)
	got := nextDigestFire(from, loc)
	want := time.Date(2026, 10, 25, 6, 0, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("DST jeseň: nextDigestFire(%s) = %s, chcem %s", from, got, want)
	}
	if h, m := got.Hour(), got.Minute(); h != 6 || m != 0 {
		t.Fatalf("kotva sa musí držať na wall-clock 06:00, got %02d:%02d", h, m)
	}
}

// TestNextDigestFireNilLocation — nil zóna = UTC (nikdy panic v timer ceste).
func TestNextDigestFireNilLocation(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 9, 13, 5, 0, 0, 0, time.UTC)
	got := nextDigestFire(from, nil)
	want := time.Date(2026, 9, 13, 6, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("nil zóna = UTC 06:00, got %s", got)
	}
}

// ----------------------------------------------------------------- adapter --

// fakeDigestProblems — ProblemRepository s ListByStates/Get pre digest adaptér
// (ostatné metódy nie sú v ceste; panika = chytí nečakané volanie).
type fakeDigestProblems struct {
	store.ProblemRepository
	byState map[string][]store.ProblemInstance
	byID    map[string]store.ProblemInstance
	listErr error
}

func (f *fakeDigestProblems) ListByStates(_ context.Context, states []string, _ int32) ([]store.ProblemInstance, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []store.ProblemInstance
	for _, s := range states {
		out = append(out, f.byState[s]...)
	}
	return out, nil
}

func (f *fakeDigestProblems) Get(_ context.Context, id pgtype.UUID) (store.ProblemInstance, error) {
	p, ok := f.byID[id.String()]
	if !ok {
		return store.ProblemInstance{}, store.ErrNotFound
	}
	return p, nil
}

// TestDigestSourceExcludesResolved — adaptér číta LEN otvorené stavy; `resolved`
// sa do agregátu nedostane (E3: vylúčený z digestu).
func TestDigestSourceExcludesResolved(t *testing.T) {
	t.Parallel()
	openID := store.NewID()
	resolvedID := store.NewID()
	problems := &fakeDigestProblems{
		byState: map[string][]store.ProblemInstance{
			"active": {{
				ID: openID, Fingerprint: "fp-open", State: "active",
				SeverityMedian: store.Text("low"), RecurrenceCount: 2,
				LastSeen: time.Date(2026, 9, 13, 5, 0, 0, 0, time.UTC),
			}},
			"resolved": {{
				ID: resolvedID, Fingerprint: "fp-resolved", State: "resolved",
				SeverityMedian: store.Text("low"), RecurrenceCount: 5,
			}},
		},
	}
	src := notifyDigestSource{problems: problems}
	got, err := src.DigestEntries(context.Background(), domain.SeverityHigh)
	if err != nil {
		t.Fatalf("DigestEntries: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("agregát = %d záznamov, chcem 1 (resolved vylúčené)", len(got))
	}
	if got[0].ClusterID != openID.String() {
		t.Fatalf("v agregáte je kopa %q, chcem %q", got[0].ClusterID, openID.String())
	}
	if got[0].RecurrenceCount != 2 {
		t.Fatalf("recurrence = %d, chcem 2", got[0].RecurrenceCount)
	}
	if got[0].ProblemSummary == "" {
		t.Fatal("popis záznamu nesmie byť prázdny")
	}
}

// TestDigestSourceSeverityThreshold — digest je default pre severity < high
// high/critical kopy sa vynechajú, medium/low prejdú, neznáma
// severity sa NEVYRAĎUJE (neznámy údaj nie je dôkaz nízkej severity).
func TestDigestSourceSeverityThreshold(t *testing.T) {
	t.Parallel()
	mk := func(sev string) store.ProblemInstance {
		return store.ProblemInstance{
			ID: store.NewID(), Fingerprint: "fp-" + sev, State: "active",
			SeverityMedian: store.Text(sev), LastSeen: time.Date(2026, 9, 13, 5, 0, 0, 0, time.UTC),
		}
	}
	unknown := mk("")
	unknown.SeverityMedian = pgtype.Text{}
	problems := &fakeDigestProblems{
		byState: map[string][]store.ProblemInstance{
			"active": {mk("high"), mk("critical"), mk("medium"), mk("low"), unknown},
		},
	}
	src := notifyDigestSource{problems: problems}
	got, err := src.DigestEntries(context.Background(), domain.SeverityHigh)
	if err != nil {
		t.Fatalf("DigestEntries: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("agregát = %d, chcem 3 (medium+low+neznáma)", len(got))
	}
}

// TestDigestSourceNilSafe — nil problem repository = prázdny agregát (bez pádu).
func TestDigestSourceNilSafe(t *testing.T) {
	t.Parallel()
	got, err := notifyDigestSource{}.DigestEntries(context.Background(), domain.SeverityHigh)
	if err != nil {
		t.Fatalf("nil repo nesmie byť chyba: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("nil repo = prázdny agregát, got %d", len(got))
	}
}

// ------------------------------------------------------------------ runDigest --

// fakeDigestSource — notify.DigestSource pre cmd testy (in-process seam, bez
// store). Pozor: testy balíka notify majú VLASTNÝ fake toho istého mena —
// balíky sú oddelené (main vs notify), preto tu žije lokálna kópia.
type fakeDigestSource struct {
	entries   []notify.DigestEntry
	err       error
	gotThresh domain.Severity
	calls     int
}

func (f *fakeDigestSource) DigestEntries(_ context.Context, threshold domain.Severity) ([]notify.DigestEntry, error) {
	f.calls++
	f.gotThresh = threshold
	if f.err != nil {
		return nil, f.err
	}
	return f.entries, nil
}

// digestTestWiring — wiring pre testy runDigest s injektovaným časom a zónou.
func digestTestWiring(src notify.DigestSource, state notify.TierStateProvider, now time.Time) notifyDigestWiring {
	return notifyDigestWiring{
		src:       src,
		state:     state,
		now:       func() time.Time { return now },
		loc:       bratislavaLoc(),
		threshold: domain.SeverityHigh,
		log:       invLogger{log: nilLoggerSlog()},
	}
}

// TestRunDigestEmitsAndMarksDay — neprázdny agregát → log + deň-mark na
// GLOBÁLNOM riadku (cluster_id = "", ADR D2/D10).
func TestRunDigestEmitsAndMarksDay(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, bratislavaLoc())
	src := &fakeDigestSource{entries: []notify.DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow, ProblemSummary: "api — severity low, recidívy: 0"},
	}}
	w := digestTestWiring(src, tierStateAdapter{repo: repo}, now)
	w.runDigest(context.Background())

	global, ok := repo.rows[""]
	if !ok {
		t.Fatal("emitted digest musí zapísať globálny riadok")
	}
	if global.LastDigestDay != w.todayKey(now) {
		t.Fatalf("day_key = %q, chcem %q", global.LastDigestDay, w.todayKey(now))
	}
	if global.Tier != notify.TierDigest {
		t.Fatalf("tier = %q, chcem digest", global.Tier)
	}
	if _, exists := repo.rows["c1"]; exists {
		t.Fatal("digest nesmie zapísať riadok kopy")
	}
}

// TestRunDigestEmptyDoesNotMark — prázdny agregát sa zaloguje, ale deň sa
// NEMARKUJE: prázdny beh ráno nesmie zablokovať reálny digest, ktorý vznikne
// neskôr v ten deň.
func TestRunDigestEmptyDoesNotMark(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, bratislavaLoc())
	w := digestTestWiring(&fakeDigestSource{}, tierStateAdapter{repo: repo}, now)
	w.runDigest(context.Background())
	if repo.upserts != 0 {
		t.Fatalf("prázdny digest nesmie markovať deň, upserts=%d", repo.upserts)
	}
}

// TestRunDigestSourceErrorIsSurfaced — chyba zdroja sa NESMIE ticho zahodiť
// (no silent skip): deň sa nemarkuje, takže ďalší beh v ten deň má šancu.
func TestRunDigestSourceErrorIsSurfaced(t *testing.T) {
	repo := newFakeTierStateRepo()
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, bratislavaLoc())
	w := digestTestWiring(&fakeDigestSource{err: errors.New("store down")}, tierStateAdapter{repo: repo}, now)
	w.runDigest(context.Background())
	if repo.upserts != 0 {
		t.Fatalf("chyba zdroja nesmie markovať deň, upserts=%d", repo.upserts)
	}
}

// TestRunDigestNilStateIsSafe — nil state provider = agregát prebehne, len sa
// neuloží deň (dokumentovaná medzera, vzor SentProvider).
func TestRunDigestNilStateIsSafe(t *testing.T) {
	now := time.Date(2026, 9, 13, 6, 0, 0, 0, bratislavaLoc())
	w := digestTestWiring(&fakeDigestSource{entries: []notify.DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow},
	}}, nil, now)
	w.runDigest(context.Background()) // nesmie panikovať
}

// TestRunDigestMarkerFromDegradedQuorum — marker sa dostane do rozhodnutia,
// keď niektorý záznam nesie degradovanú verifikáciu (357).
func TestRunDigestMarkerFromDegradedQuorum(t *testing.T) {
	dayKey := "2026-09-13"
	decision, err := notify.BuildDigest(context.Background(), &fakeDigestSource{entries: []notify.DigestEntry{
		{ClusterID: "c1", Severity: domain.SeverityLow, QuorumDegraded: true},
	}}, domain.SeverityHigh, dayKey)
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if decision.Marker != notify.DigestDegradedMarker {
		t.Fatalf("marker = %q, chcem %q", decision.Marker, notify.DigestDegradedMarker)
	}
}

// --- D-3: quorum degradácia z REÁLNEHO zdroja (E-07 report) ------------------

// fakeDigestClusters — ClusterRepository s členmi kopy (ListMembers je jediná
// metóda v ceste; zvyšok dedí nil-interface z embedded store.ClusterRepository).
type fakeDigestClusters struct {
	store.ClusterRepository
	members map[string][]pgtype.UUID
}

func (f *fakeDigestClusters) ListMembers(_ context.Context, clusterID pgtype.UUID) ([]store.ClusterMember, error) {
	out := make([]store.ClusterMember, 0, len(f.members[clusterID.String()]))
	for _, id := range f.members[clusterID.String()] {
		out = append(out, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: id})
	}
	return out, nil
}

// fakeDigestInvestigations — InvestigationRepository s ListByCluster (cesta
// pre FP a quorum; zvyšok nie je volaný).
type fakeDigestInvestigations struct {
	store.InvestigationRepository
	byCluster map[string][]store.Investigation
}

func (f *fakeDigestInvestigations) ListByCluster(_ context.Context, clusterID pgtype.UUID, _ int32) ([]store.Investigation, error) {
	return f.byCluster[clusterID.String()], nil
}

// TestDigestSourceQuorumDegradedFromReport (D-3) — ADAPTER-level test bez fake
// cesty: kopa → členovia → investigations → E-07 report s quorum_degraded=true
// MUSÍ dať entry.QuorumDegraded=true, a teda DigestDecision.Marker. Pred
// opravou bol signál mŕtvy (lokálna premenná vždy false), takže marker bol v
// produkcii nedosiahnuteľný.
func TestDigestSourceQuorumDegradedFromReport(t *testing.T) {
	t.Parallel()
	clusterID := store.NewID()
	memberID := store.NewID()
	invID := store.NewID()
	problems := &fakeDigestProblems{
		byState: map[string][]store.ProblemInstance{
			"active": {{
				ID: clusterID, Fingerprint: "fp-deg", State: "active",
				SeverityMedian: store.Text("low"),
				LastSeen:       time.Date(2026, 9, 13, 5, 0, 0, 0, time.UTC),
			}},
		},
		byID: map[string]store.ProblemInstance{
			memberID.String(): {ID: memberID, SeverityMedian: store.Text("low")},
		},
	}
	src := notifyDigestSource{
		problems: problems,
		clusters: &fakeDigestClusters{members: map[string][]pgtype.UUID{
			clusterID.String(): {memberID},
		}},
		investigations: &fakeDigestInvestigations{byCluster: map[string][]store.Investigation{
			clusterID.String(): {{ID: invID, ProblemClusterID: clusterID, State: "closed"}},
		}},
		reports: &degradedReportRepo{investigationID: invID, degraded: true},
	}
	entries, err := src.DigestEntries(context.Background(), domain.SeverityHigh)
	if err != nil {
		t.Fatalf("DigestEntries: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("agregát = %d, chcem 1", len(entries))
	}
	if !entries[0].QuorumDegraded {
		t.Fatalf("quorum_degraded z E-07 reportu sa NEDOSTAL do entry (D-3): %+v", entries[0])
	}

	// A marker sa musí prejaviť v rozhodnutí (357).
	decision, err := notify.BuildDigest(context.Background(), src, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if decision.Marker != notify.DigestDegradedMarker {
		t.Fatalf("marker = %q, chcem %q", decision.Marker, notify.DigestDegradedMarker)
	}
}

// TestDigestSourceQuorumFullWhenReportNotDegraded (D-3) — kontrola opačného
// smeru: report s quorum_degraded=false (alebo chýbajúci) NESMIE vyrobiť
// marker (žiadna fake klasifikácia).
func TestDigestSourceQuorumFullWhenReportNotDegraded(t *testing.T) {
	t.Parallel()
	clusterID := store.NewID()
	memberID := store.NewID()
	invID := store.NewID()
	problems := &fakeDigestProblems{
		byState: map[string][]store.ProblemInstance{
			"active": {{
				ID: clusterID, State: "active", SeverityMedian: store.Text("low"),
				LastSeen: time.Date(2026, 9, 13, 5, 0, 0, 0, time.UTC),
			}},
		},
		byID: map[string]store.ProblemInstance{memberID.String(): {ID: memberID}},
	}
	src := notifyDigestSource{
		problems: problems,
		clusters: &fakeDigestClusters{members: map[string][]pgtype.UUID{
			clusterID.String(): {memberID},
		}},
		investigations: &fakeDigestInvestigations{byCluster: map[string][]store.Investigation{
			clusterID.String(): {{ID: invID, ProblemClusterID: clusterID}},
		}},
		reports: &degradedReportRepo{investigationID: invID, degraded: false},
	}
	decision, err := notify.BuildDigest(context.Background(), src, domain.SeverityHigh, "2026-09-13")
	if err != nil {
		t.Fatalf("BuildDigest: %v", err)
	}
	if decision.Marker != "" {
		t.Fatalf("plné kvórum nesmie dať marker, got %q", decision.Marker)
	}
}

// TestDigestSourceQuorumNilReportsSafe (D-3) — chýbajúci report repo = bez
// signálu, nikdy pád (best-effort, rovnaká disciplína ako fpFor).
func TestDigestSourceQuorumNilReportsSafe(t *testing.T) {
	t.Parallel()
	clusterID := store.NewID()
	memberID := store.NewID()
	problems := &fakeDigestProblems{
		byState: map[string][]store.ProblemInstance{
			"active": {{ID: clusterID, State: "active", SeverityMedian: store.Text("low")}},
		},
		byID: map[string]store.ProblemInstance{memberID.String(): {ID: memberID}},
	}
	src := notifyDigestSource{
		problems: problems,
		clusters: &fakeDigestClusters{members: map[string][]pgtype.UUID{
			clusterID.String(): {memberID},
		}},
		investigations: &fakeDigestInvestigations{byCluster: map[string][]store.Investigation{
			clusterID.String(): {{ID: store.NewID()}},
		}},
		// reports je nil zámerne.
	}
	entries, err := src.DigestEntries(context.Background(), domain.SeverityHigh)
	if err != nil {
		t.Fatalf("nil reports nesmie byť chyba: %v", err)
	}
	if len(entries) != 1 || entries[0].QuorumDegraded {
		t.Fatalf("nil reports = bez signálu, got %+v", entries)
	}
}

// degradedReportRepo — ReportRepository, ktorý pre danú investigáciu vracia
// report s nastaveným quorum_degraded (reálne mapovanie E-07, nie fake-only
// cesta: hodnota ide z repo cez adaptér do DigestEntry).
type degradedReportRepo struct {
	store.ReportRepository
	investigationID pgtype.UUID
	degraded        bool
}

func (r *degradedReportRepo) GetByInvestigation(_ context.Context, investigationID pgtype.UUID) (store.Report, error) {
	if investigationID != r.investigationID {
		return store.Report{}, store.ErrNotFound
	}
	return store.Report{
		ID: store.NewID(), InvestigationID: r.investigationID,
		RootCauseStatus: domain.RootCauseProven, QuorumDegraded: r.degraded,
	}, nil
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-1: D-3 quorum z E-07 reportu cez reálny adaptér, D-4 tzdata guard — requireTZOrSkip/tzRequired + branch testy)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-2: lint regresie — errcheck os.Unsetenv → _ = os.Unsetenv x3)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
