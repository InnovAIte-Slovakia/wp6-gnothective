// GUI P2 (D2) — problems list filter/pagination render testy.
//
// Doplnok k gui_e2e_test.go UC-09: overuje SPRAVATEĽNOSŤ novej filter UI po
// redesignu §5.2/A8 (frozen-spec D2, MR-2 stacked branch feat/128-gui-p2-screens):
//   - state/priority/sort = <select> s doménovými hodnotami (nie voľný text),
//   - since = datetime-local (nie textový RFC-3339 input),
//   - ZERO voľných textových syntax filtrov pre state/priority/sort,
//   - aktívne filtre = odstrániteľné chips (× → GET /problems bez daného parametra),
//   - stránkovanie = Next → zachovávajúci filtre + signed next-cursor, page-1
//     default bez Next.
//
// plus unit test na GUI-path helperY guiProblemFilterQuery + guiNormalizeSinceParam.
//
// Štýl: screenshot-free strings.Contains render assertions (mirror existing
// gui_e2e_test.go), -count=1 (pitfall note: template cache false-green).
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// UC-09 (P2): state/priority/sort sa renderujú ako <select> s doménovými
// hodnotami (active/stale/muted/resolved; P1..P4; -first_seen_at/first_seen_at).
func TestGUIE2E_UC09_P2_FiltersRenderAsSelectsWithDomainOptions(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<select name="state">`, `<select name="priority">`, `<select name="sort">`,
		`value="active"`, `value="stale"`, `value="muted"`, `value="resolved"`, // state doména
		`value="P1"`, `value="P2"`, `value="P3"`, `value="P4"`, // priority doména
		`value="-first_seen_at"`, `value="first_seen_at"`, // sort doména
	} {
		if !strings.Contains(body, want) {
			t.Errorf("problems filter <select>: telu chýba %q (doménové option)", want)
		}
	}
}

// UC-09 (P2): since sa renderuje ako datetime-local (nie textový RFC-3339 input).
func TestGUIE2E_UC09_P2_SinceRendersAsDatetimeLocal(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `<input type="datetime-local" name="since"`) {
		t.Errorf("problems filter: since nie je datetime-local (očakávame <input type=\"datetime-local\" name=\"since\">), telo=%s", rec.Body.String())
	}
}

// UC-09 (P2): ZERO voľných textových syntax filtrov — žiadny text input pre
// state/priority/sort (A8: pôvodných 8 text inputov vrátane sort syntaxe).
func TestGUIE2E_UC09_P2_NoFreeTextSyntaxFilterForStatePrioritySort(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	body := rec.Body.String()
	for _, forbidden := range []string{
		`<input type="text" name="state"`,
		`<input type="text" name="priority"`,
		`<input type="text" name="sort"`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("problems filter: nájdený voľný textový syntax filter %q (A8: má byť <select>)", forbidden)
		}
	}
}

// UC-09 (P2): aktívne filtre sa vykreslia ako odstrániteľné chips; odstránenie
// jedného parametra = GET /problems so zvyšnými filtrami (cursor reset).
func TestGUIE2E_UC09_P2_ActiveFilterChipsRenderAndRemoveOneParam(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems?state=active&priority=P1", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems?state=active&priority=P1 = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// chip pre každý aktívny filter
	if !strings.Contains(body, "state: active") {
		t.Errorf("filter chips: chýba chip pre active filter state (očakávame 'state: active'), telo=%s", body)
	}
	if !strings.Contains(body, "priority: P1") {
		t.Errorf("filter chips: chýba chip pre active filter priority (očakávame 'priority: P1'), telo=%s", body)
	}
	// chip s filter-chip triedou + removal href
	if !strings.Contains(body, `class="chip filter-chip"`) {
		t.Errorf("filter chips: chýba filter-chip komponent (P0 chip), telo=%s", body)
	}
	// odstránenie state → URL bez state, s priority; odstránenie priority → URL bez priority, so state
	if !strings.Contains(body, `/problems?priority=P1"`) {
		t.Errorf("filter chip removal: odstránenie state nezachovalo priority (očakávame href /problems?priority=P1), telo=%s", body)
	}
	if !strings.Contains(body, `/problems?state=active"`) {
		t.Errorf("filter chip removal: odstránenie priority nezachovalo state (očakávame href /problems?state=active), telo=%s", body)
	}
}

// UC-09 (P2): stránkovanie — page-1 default (limit=50 > 4 fixture riadky) NEMÁ
// Next; strana s next-cursorom (limit=2) vykreslí Next → zachovávajúci filtre.
func TestGUIE2E_UC09_P2_PaginationRendersNextPreservingFilters(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	// page-1 default: žiadny next-cursor → žiadna pagination-next
	rec0 := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec0.Code != http.StatusOK {
		t.Fatalf("GET /problems = %d, očakávame 200, telo=%s", rec0.Code, rec0.Body.String())
	}
	if strings.Contains(rec0.Body.String(), "pagination-next") {
		t.Errorf("pagination page-1 default: neočakávane vykreslená pagination-next (limit=50 > 4 riadky = posledná strana), telo=%s", rec0.Body.String())
	}
	// disabled Prev komponent prítomný len keď je Next (page nie je posledná)
	if strings.Contains(rec0.Body.String(), "pagination-prev") {
		t.Errorf("pagination page-1 default: neočakávaný pagination-prev bez next-cursor, telo=%s", rec0.Body.String())
	}

	// strana s next-cursorom: limit=2 → sentinel 3 → 4 riadky → hasMore.
	// sort=first_seen_at je aktívny filter ktorý NEmnoží riadky (len triedi),
	// takže overíme aj zachovanie filtra v Next href (state=active by riadky
	// zredukoval na 1 a stránkovanie by odpadlo — preto sort, nie state).
	rec1 := guiReq(t, s, http.MethodGet, "/problems?sort=first_seen_at&limit=2", viewer)
	if rec1.Code != http.StatusOK {
		t.Fatalf("problems strana s next-cursor = %d, očakávame 200, telo=%s", rec1.Code, rec1.Body.String())
	}
	b1 := rec1.Body.String()
	if !strings.Contains(b1, "pagination-next") || !strings.Contains(b1, "Next →") {
		t.Fatalf("pagination: chýba Next → odkaz (hasMore=true), telo=%s", b1)
	}
	// Next zachováva aktívne filtre (sort) aj limit + signed cursor
	if !strings.Contains(b1, "sort=first_seen_at") || !strings.Contains(b1, "limit=2") {
		t.Errorf("pagination Next: nezachováva aktívne filtre (sort=first_seen_at, limit=2), telo=%s", b1)
	}
	if !strings.Contains(b1, "cursor=") {
		t.Errorf("pagination Next: chýba signed next-cursor, telo=%s", b1)
	}
	// cursor sa dekoduje späť do seamu na strane 2 (After != nil)
	cursor := guiE2ECursor(t, b1)
	rec2 := guiReq(t, s, http.MethodGet, "/problems?sort=first_seen_at&limit=2&cursor="+cursor, viewer)
	if rec2.Code != http.StatusOK {
		t.Fatalf("problems strana 2 = %d, očakávame 200, telo=%s", rec2.Code, rec2.Body.String())
	}
	if guiE2ELastProblemQuery(t, f).After == nil {
		t.Errorf("pagination strana 2: seam dostal After = nil, očakávame dekódovaný kurzor, cursor=%s", cursor)
	}
}

// UC-09 (P2): datetime-local since hodnota (bez časovej zóny) sa prijme (200,
// nie 400) vďaka guiNormalizeSinceParam a viaže sa do ProblemListQuery.Since.
func TestGUIE2E_UC09_P2_DatetimeLocalSinceAcceptedNot400(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	// browser datetime-local pošle lokálny čas bez zóny (naivný tvar)
	rec := guiReq(t, s, http.MethodGet, "/problems?since=2026-09-28T08:00", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems?since=2026-09-28T08:00 = %d, očakávame 200 (datetime-local akceptovaný), telo=%s", rec.Code, rec.Body.String())
	}
	if q := guiE2ELastProblemQuery(t, f); q.Since.IsZero() {
		t.Errorf("datetime-local since: seam dostal Since = zero (filter sa neviazal), telo=%s", rec.Body.String())
	}
}

// Unit: guiProblemFilterQuery vynechá omit parameter a prázdne hodnoty; cursor
// (mimo structu) sa do query nedostane (reset stránkovania pri odstránení filtra).
func TestGUIProblemsFilterQuery_OmitAndEmptyHandling(t *testing.T) {
	f := guiProblemFilters{State: "active", Band: "P1", Limit: 25}
	// všetky aktívne, nič nevynechané (url.Values.Encode triedi kľúče abecedne);
	// helper vracia template.URL (href kontext), unit test porovnáva reťazec.
	if got, want := string(guiProblemFilterQuery(f, "")), "limit=25&priority=P1&state=active"; got != want {
		t.Errorf("guiProblemFilterQuery(f, \"\") = %q, očakávame %q", got, want)
	}
	// vynechanie priority
	if got := string(guiProblemFilterQuery(f, "priority")); got != "limit=25&state=active" {
		t.Errorf("guiProblemFilterQuery(f, \"priority\") = %q, očakávame \"limit=25&state=active\"", got)
	}
	// vynechanie state → zostane limit+priority
	if got := string(guiProblemFilterQuery(f, "state")); got != "limit=25&priority=P1" {
		t.Errorf("guiProblemFilterQuery(f, \"state\") = %q, očakávame \"limit=25&priority=P1\"", got)
	}
	// prázdny filter → prázdna query
	if got := string(guiProblemFilterQuery(guiProblemFilters{}, "")); got != "" {
		t.Errorf("guiProblemFilterQuery(prázdny) = %q, očakávame \"\"", got)
	}
}

// Unit: guiProblemsPollURL — hx-get wrappera #problems-list je
// kanonický query + cursor ZOBRAZENEJ strany; prázdny cursor (prvá strana /
// 400 branch) sa neposiela. Cursor sa do filter query nezapočítava, takže ho
// chip URL nikdy nepreberá (reset stránkovania, guiSegmentURL konvencia).
func TestGUIProblemsPollURL(t *testing.T) {
	f := guiProblemFilters{State: "active", Band: "P1", Limit: 2}
	if got, want := string(guiProblemsPollURL(f)), "/partials/problems?limit=2&priority=P1&state=active"; got != want {
		t.Errorf("guiProblemsPollURL(bez cursora) = %q, očakávame %q", got, want)
	}
	if got := string(guiProblemFilterQuery(f, "")); strings.Contains(got, "cursor") {
		t.Errorf("guiProblemFilterQuery obsahuje cursor %q — cursor patrí výlučne poll URL wrappera", got)
	}

	f.Cursor = "tok-_aZ09"
	if got, want := string(guiProblemsPollURL(f)), "/partials/problems?limit=2&priority=P1&state=active&cursor=tok-_aZ09"; got != want {
		t.Errorf("guiProblemsPollURL(cursor strany) = %q, očakávame %q", got, want)
	}

	if got := string(guiProblemsPollURL(guiProblemFilters{})); got != "/partials/problems" {
		t.Errorf("guiProblemsPollURL(prázdny) = %q, očakávame \"/partials/problems\"", got)
	}
	if got := string(guiProblemsPollURL(guiProblemFilters{Cursor: "tok"})); got != "/partials/problems?cursor=tok" {
		t.Errorf("guiProblemsPollURL(len cursor) = %q, očakávame \"/partials/problems?cursor=tok\"", got)
	}
}

// Unit: guiNormalizeSinceParam — naivný datetime-local → RFC 3339 (UTC);
// už-platné a nie-datetime-local hodnoty ostávajú nezmenené.
func TestGUINormalizeSinceParam(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"2026-09-28T08:00", "2026-09-28T08:00:00Z"},               // HH:MM → doplnené sekundy + Z
		{"2026-09-28T08:00:00", "2026-09-28T08:00:00Z"},            // sekundy → doplnené Z
		{"2026-09-28T08:00:00Z", "2026-09-28T08:00:00Z"},           // už platné → nezmenené
		{"2026-09-28T08:00:00+02:00", "2026-09-28T08:00:00+02:00"}, // offset → nezmenené
		{"2026-01-02 03:04", "2026-01-02 03:04"},                   // bez "T" → nezmenené (nie datetime-local)
		{"", ""},                                                   // prázdne → nezmenené
		{"not-a-date", "not-a-date"},                               // neplatné → nezmenené (400 ostane)
	}
	for _, c := range cases {
		if got := guiNormalizeSinceParam(c.in); got != c.want {
			t.Errorf("guiNormalizeSinceParam(%q) = %q, očakávame %q", c.in, got, c.want)
		}
	}
}

// ----  (UI-7): verdict-first riadok problému ------------------------
//
// Tabuľka problémov je verdict-first (nález B): pruh | Verdict | Inv |
// Zdroj/anchors | Výskytov | Trend | Posledný; fingerprint + score idú do
// tooltipu riadku. Anchors sa priraďujú podľa problem_instance.id (K-12 —
// prototyp ich pároval cez prefix fingerprintu, čo pri dvoch fingerprintoch
// s rovnakým prefixom vyrobí cudzie ukotvenia).

// ui7CountingProblemProvider — dekorátor nad ProblemReadProvider, ktorý počíta
// volania. Anti-N+1 dôkaz (Riziká/pasce): verdict aj trend prichádzajú
// v TOM ISTOM riadku zoznamu (jeden LATERAL join v SQL), takže render N riadkov
// = práve 1× ListProblems a žiadne per-riadok volanie seamu.
type ui7CountingProblemProvider struct {
	inner      ProblemReadProvider
	listCalls  int
	otherCalls int
	// chipCalls — volania chip count seamu; vedie sa oddelene od
	// otherCalls, aby anti-N+1 test („iné volania seamu = 0") ostal platný.
	chipCalls int
}

func (c *ui7CountingProblemProvider) ListProblems(ctx context.Context, q ProblemListQuery) ([]ProblemRow, error) {
	c.listCalls++
	return c.inner.ListProblems(ctx, q)
}

func (c *ui7CountingProblemProvider) BandCounts(ctx context.Context, now time.Time) (BandCounts, error) {
	c.otherCalls++
	return c.inner.BandCounts(ctx, now)
}

// ChipCounts — počítadlo chip seamu vedie SAMOSTATNE, aby zostal
// význam anti-N+1 dôkazu: otherCalls musí ostať 0 (žiadne per-riadok volanie
// seamu pri renderi), kým chipCalls smie byť 1 (jeden grupovaný count dotaz na
// stránku — to je práve návrh, nie N+1).
func (c *ui7CountingProblemProvider) ChipCounts(ctx context.Context, now time.Time,
	timeWindow string, reviewOnly bool) (ProblemChipCounts, error) {
	c.chipCalls++
	return c.inner.ChipCounts(ctx, now, timeWindow, reviewOnly)
}

func (c *ui7CountingProblemProvider) GetProblem(ctx context.Context, id string) (ProblemRow, bool, error) {
	c.otherCalls++
	return c.inner.GetProblem(ctx, id)
}

func (c *ui7CountingProblemProvider) GetProblemByFingerprint(ctx context.Context, fp string) (ProblemRow, bool, error) {
	c.otherCalls++
	return c.inner.GetProblemByFingerprint(ctx, fp)
}

func (c *ui7CountingProblemProvider) ClustersForProblem(ctx context.Context, id string, limit int) ([]ClusterRow, error) {
	c.otherCalls++
	return c.inner.ClustersForProblem(ctx, id, limit)
}

func (c *ui7CountingProblemProvider) ClusterMemberCount(ctx context.Context, clusterID string) (int64, error) {
	c.otherCalls++
	return c.inner.ClusterMemberCount(ctx, clusterID)
}

func (c *ui7CountingProblemProvider) ClusterProblemIDs(ctx context.Context, clusterID string) ([]string, error) {
	c.otherCalls++
	return c.inner.ClusterProblemIDs(ctx, clusterID)
}

// ui7RowHTML — HTML výsek jedného riadka (od data-id="<id>" po najbližší </tr>),
// aby sa anchors/flag/trend dali overiť PER RIADOK (K-12: ukotvenie nesmie
// presiaknuť na susedný riadok s rovnakým prefixom fingerprintu).
func ui7RowHTML(t *testing.T, body, id string) string {
	t.Helper()
	i := strings.Index(body, `data-id="`+id+`"`)
	if i < 0 {
		t.Fatalf("problems tabuľka: riadok data-id=%q sa nenašiel, telo=%s", id, body)
	}
	rest := body[i:]
	j := strings.Index(rest, "</tr>")
	if j < 0 {
		t.Fatalf("problems tabuľka: riadok %q nemá uzavretie </tr>, telo=%s", id, body)
	}
	return rest[:j]
}

// ui7FixTime — pevná pečiatka (žiadny time.Now v asertoch, pitfall note).
var ui7FixTime = time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)

// ui7Server — server s dvoma problémami, ktorých fingerprinty ZDIEĽAJÚ prefix
// 15 znakov ("0123456789abcde" + f/e): práve ten prefix je prototypová chyba
// K-12. Riadok A má verdict + uzavretú investigáciu + pending review + trend
// nahor, riadok B nemá investigáciu a trend 0/0.
func ui7Server(t *testing.T) (*Server, *ui7CountingProblemProvider, string) {
	t.Helper()
	s, store, _, _, _ := guiE2EServer(t, nil)
	score := 0.91
	rows := []ProblemRow{
		{
			ID: "ui7-row-a", Fingerprint: "0123456789abcdef", State: "active", Severity: "critical",
			FirstSeen: ui7FixTime.Add(-48 * time.Hour), LastSeen: ui7FixTime,
			RecurrenceCount: 5, PriorityScore: &score,
			Anchors: json.RawMessage(`[{"type":"ip","value":"10.9.9.9"},{"type":"svc","value":"gnothecia-api"}]`),
			Band:    "P1", Verdict: "PROVEN", InvestigationState: "closed",
			HasPendingReview: true, Occ24h: 3, OccPrev24h: 1,
		},
		{
			ID: "ui7-row-b", Fingerprint: "0123456789abcdee", State: "active", Severity: "high",
			FirstSeen: ui7FixTime.Add(-24 * time.Hour), LastSeen: ui7FixTime.Add(-2 * time.Hour),
			RecurrenceCount: 1,
			Anchors:         json.RawMessage(`[{"type":"host","value":"web-77"}]`),
			Band:            "P3", Occ24h: 0, OccPrev24h: 0,
		},
	}
	counter := &ui7CountingProblemProvider{
		inner: &fakeProblemRead{rows: rows, byID: map[string]ProblemRow{}, byFP: map[string]ProblemRow{}},
	}
	s.problems = counter
	viewer := guiMint(t, store, LevelViewer, "v")
	return s, counter, viewer
}

// TestProblemsRowJoinsAnchorsById — TDD jadro: anchors patria
// konkrétnej inštancii (join cez problem_instance.id), nie prefixu fingerprintu;
// riadok nesie verdict + inv stav + ⚑ pending review + trend; fingerprint je len
// v tooltipe (žiadna viditeľná bunka), stĺpec State neexistuje.
func TestProblemsRowJoinsAnchorsById(t *testing.T) {
	s, counter, viewer := ui7Server(t)

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// (a) Anti-N+1: jediné volanie zoznamu, žiadne per-riadok volanie seamu.
	if counter.listCalls != 1 {
		t.Errorf("ListProblems volaný %d×, očakávame 1 (verdict/trend musia prísť v tom istom dotaze)", counter.listCalls)
	}
	if counter.otherCalls != 0 {
		t.Errorf("per-riadok volania seamu = %d, očakávame 0 (N+1 na verdict je zakázané)", counter.otherCalls)
	}

	// (b) K-12: každý riadok nesie VLASTNÉ ukotvenia.
	rowA := ui7RowHTML(t, body, "ui7-row-a")
	rowB := ui7RowHTML(t, body, "ui7-row-b")
	if !strings.Contains(rowA, `data-testid="problem-row-anchors"`) {
		t.Errorf("riadok A: chýba bunka anchors (data-testid=problem-row-anchors), riadok=%s", rowA)
	}
	if got, want := ui7AnchorsText(rowA), "@10.9.9.9 · gnothecia-api"; !strings.Contains(got, want) {
		t.Errorf("riadok A anchors = %q, očakávame %q (join cez problem_instance.id, K-12)", got, want)
	}
	if strings.Contains(rowA, "web-77") {
		t.Errorf("riadok A nesie cudzie ukotvenie web-77 (prefixová chyba K-12), riadok=%s", rowA)
	}
	if strings.Contains(rowB, "10.9.9.9") {
		t.Errorf("riadok B nesie cudzie ukotvenie 10.9.9.9 (prefixová chyba K-12), riadok=%s", rowB)
	}

	// (c) ⚑ pending review len na riadku A; riadok bez investigácie má „— inv".
	if !strings.Contains(rowA, "⚑") {
		t.Errorf("riadok A: chýba ⚑ pending review, riadok=%s", rowA)
	}
	if strings.Contains(rowB, "⚑") {
		t.Errorf("riadok B: neočakávaný ⚑ (nemá pending review), riadok=%s", rowB)
	}
	if !strings.Contains(rowB, "— inv") {
		t.Errorf("riadok B: chýba „— inv\" (no investigation), riadok=%s", rowB)
	}

	// (d) Verdict badge na riadku A (root_cause_status poslednej investigácie).
	if !strings.Contains(rowA, "PROVEN") {
		t.Errorf("riadok A: chýba verdict PROVEN, riadok=%s", rowA)
	}

	// (e) Trend: farba + glyf + tooltip s číslami; 0/0 ⇒ ·0.
	if !strings.Contains(rowA, `class="tr tr-bad"`) || !strings.Contains(rowA, "↑") {
		t.Errorf("riadok A trend: chýba ↑ s triedou tr-bad, riadok=%s", rowA)
	}
	if !strings.Contains(rowA, "24h: 3 · prev. 24h: 1") {
		t.Errorf("riadok A trend: chýba tooltip „24h: 3 · prev. 24h: 1\", riadok=%s", rowA)
	}
	if !strings.Contains(rowB, "·0") || !strings.Contains(rowB, "24h: 0 · prev. 24h: 0") {
		t.Errorf("riadok B trend: očakávame glyf ·0 + tooltip 0/0, riadok=%s", rowB)
	}

	// (f) Nález B: fingerprint + score len v tooltipe riadku, žiadny viditeľný
	// stĺpec State ani viditeľná fingerprint bunka.
	if !strings.Contains(rowA, "fingerprint 0123456789abcdef") {
		t.Errorf("riadok A: fingerprint nie je v title riadku, riadok=%s", rowA)
	}
	if strings.Contains(rowA, "<code") {
		t.Errorf("riadok A: fingerprint stále viditeľná bunka (<code>), riadok=%s", rowA)
	}
	if strings.Contains(body, "State</th>") {
		t.Errorf("tabuľka stále obsahuje hlavičku State (stĺpec sa odstraňuje), telo=%s", body)
	}
	if !strings.Contains(body, "Verdict</th>") || !strings.Contains(body, "Inv</th>") {
		t.Errorf("hlavičky Verdict/Inv chýbajú (verdict-first tabuľka), telo=%s", body)
	}
}

// ui7AnchorsText — text bunky anchors z HTML riadka (bez tagov, zalomení a
// sekundárnych textov bunky ako ⚑) — dosť na asert „@X · Y".
func ui7AnchorsText(row string) string {
	cell := ui7Cell(row, `data-testid="problem-row-anchors"`)
	cell = strings.ReplaceAll(cell, "<span", " <span")
	var b strings.Builder
	depth := 0
	for _, r := range cell {
		switch r {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// ui7Cell — vnútro bunky <td ...marker...>…</td> (prvý výskyt markera).
func ui7Cell(row, marker string) string {
	i := strings.Index(row, marker)
	if i < 0 {
		return ""
	}
	rest := row[i:]
	start := strings.Index(rest, ">")
	if start < 0 {
		return ""
	}
	rest = rest[start+1:]
	end := strings.Index(rest, "</td>")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

// TestProblemsRowQueryCountSingleListStatement — anti-N+1 aj na úrovni dotazov:
// ListProblems nesmie počas jedného renderu volať seam viackrát (jediný dotaz
// s LATERAL joinom pre verdict; store-level dôkaz je
// TestProblemsListVerdictAnchorsByInstanceId v internal/store).
func TestProblemsRowQueryCountSingleListStatement(t *testing.T) {
	s, counter, viewer := ui7Server(t)

	for _, path := range []string{"/problems", "/partials/problems"} {
		counter.listCalls, counter.otherCalls = 0, 0
		rec := guiReq(t, s, http.MethodGet, path, viewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, očakávame 200, telo=%s", path, rec.Code, rec.Body.String())
		}
		if counter.listCalls != 1 {
			t.Errorf("GET %s: ListProblems volaný %d×, očakávame 1", path, counter.listCalls)
		}
		if counter.otherCalls != 0 {
			t.Errorf("GET %s: per-riadok volania seamu = %d, očakávame 0 (N+1)", path, counter.otherCalls)
		}
	}
}

// ----  (UI-8): segment chipy + D2 časové presety --------------------
//
// D2 (jediný zdroj pravdy): DNES = [00:00 Europe/Bratislava, now), 24H =
// last_seen >= now()-24h (REÁLNE posuvné okno, nie kalendárny deň), 7D =
// now()-7d (default), BEZ LIMITU = bez časového filtra. Okná sa počítajú
// server-side v SQL (Bratislava je v SQL, nie v Go — hranica dňa je vec
// databázového času, pitfall note drží len „teraz" ako parameter).
//
// D3 (pravdivý počet): číslo v chipe je COUNT(*) nad tým istým predikátom ako
// zoznam — nikdy len(rows) (zakázaný vzor K-8: počty = počet riadkov ukážky).

// ui8ChipProvider — fake ProblemReadProvider, ktorý sám aplikuje D2 okno na
// last_seen (takže render test vidí rovnakú množinu riadkov, akú by vrátil
// store) a vracia PRIAVRDIVÉ chip počty ako ČÍSLA z count dotazu (D3).
type ui8ChipProvider struct {
	rows       []ProblemRow
	chips      ProblemChipCounts
	lastList   ProblemListQuery
	lastWindow string
	countCalls int
}

func (p *ui8ChipProvider) ListProblems(_ context.Context, q ProblemListQuery) ([]ProblemRow, error) {
	p.lastList = q
	start := ui8WindowStart(q.Now, q.TimeWindow)
	out := make([]ProblemRow, 0, len(p.rows))
	for _, r := range p.rows {
		if q.Band != "" && r.Band != q.Band {
			continue
		}
		if q.ReviewOnly && !r.HasPendingReview {
			continue
		}
		if !start.IsZero() && r.LastSeen.Before(start) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (p *ui8ChipProvider) ChipCounts(_ context.Context, _ time.Time, timeWindow string, _ bool) (ProblemChipCounts, error) {
	p.countCalls++
	p.lastWindow = timeWindow
	return p.chips, nil
}

func (p *ui8ChipProvider) BandCounts(_ context.Context, _ time.Time) (BandCounts, error) {
	return BandCounts{}, nil
}

func (p *ui8ChipProvider) GetProblem(_ context.Context, _ string) (ProblemRow, bool, error) {
	return ProblemRow{}, false, nil
}

func (p *ui8ChipProvider) GetProblemByFingerprint(_ context.Context, _ string) (ProblemRow, bool, error) {
	return ProblemRow{}, false, nil
}

func (p *ui8ChipProvider) ClustersForProblem(_ context.Context, _ string, _ int) ([]ClusterRow, error) {
	return nil, nil
}

func (p *ui8ChipProvider) ClusterMemberCount(_ context.Context, _ string) (int64, error) {
	return 0, nil
}

func (p *ui8ChipProvider) ClusterProblemIDs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

// ui8Bratislava — zóna kalendárneho dňa pre DNES (fallback na pevný offset
// +02:00, keď v obraze chýba tzdata — september je v Europe/Bratislava CEST).
func ui8Bratislava() *time.Location {
	if loc, err := time.LoadLocation("Europe/Bratislava"); err == nil {
		return loc
	}
	return time.FixedZone("CEST", 2*60*60)
}

// ui8WindowStart — Go replika D2 okien pre fake seam (SQL drží tú istú
// definíciu v pTimeWindowSQL; test to porovná nižšie).
func ui8WindowStart(now time.Time, window string) time.Time {
	if now.IsZero() {
		return time.Time{}
	}
	switch window {
	case problemWindow24h:
		return now.Add(-24 * time.Hour)
	case problemWindow7d:
		return now.Add(-7 * 24 * time.Hour)
	case problemWindowToday:
		local := now.In(ui8Bratislava())
		day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, ui8Bratislava())
		return day
	default: // ""/all = bez časového filtra
		return time.Time{}
	}
}

// ui8ChipHTML — HTML výsek jedného chipu (od data-testid po najbližší </a>).
func ui8ChipHTML(t *testing.T, body, testID string) string {
	t.Helper()
	i := strings.Index(body, `data-testid="`+testID+`"`)
	if i < 0 {
		t.Fatalf("chip %q sa v tele nenašiel, telo=%s", testID, body)
	}
	rest := body[i:]
	j := strings.Index(rest, "</a>")
	if j < 0 {
		t.Fatalf("chip %q nemá uzavretie </a>, telo=%s", testID, body)
	}
	return rest[:j]
}

// ui8Server — tri problémy, ktorých last_seen leží na rôznych stranách okien
// (now-23h = včera 10:00 lokálne, now-2h = dnes, now-25h = včera 08:00).
// Chip počty sú zámerne VYŠŠIE než počet riadkov — práve to je dôkaz, že číslo
// nepochádza z len(rows) (K-8).
func ui8Server(t *testing.T) (*Server, *ui8ChipProvider, string) {
	t.Helper()
	s, store, _, _, _ := guiE2EServer(t, nil)
	rows := []ProblemRow{
		{
			ID: "ui8-row-23h", Fingerprint: "ui8/fp/23h", State: "active", Severity: "critical",
			FirstSeen: testT0.Add(-72 * time.Hour), LastSeen: testT0.Add(-23 * time.Hour),
			RecurrenceCount: 3, Band: "P1", Anchors: json.RawMessage(`[{"type":"svc","value":"api"}]`),
		},
		{
			ID: "ui8-row-25h", Fingerprint: "ui8/fp/25h", State: "active", Severity: "critical",
			FirstSeen: testT0.Add(-72 * time.Hour), LastSeen: testT0.Add(-25 * time.Hour),
			RecurrenceCount: 2, Band: "P1", Anchors: json.RawMessage(`[{"type":"svc","value":"api"}]`),
		},
		{
			ID: "ui8-row-2h", Fingerprint: "ui8/fp/2h", State: "active", Severity: "medium",
			FirstSeen: testT0.Add(-72 * time.Hour), LastSeen: testT0.Add(-2 * time.Hour),
			RecurrenceCount: 1, Band: "P3", Anchors: json.RawMessage(`[{"type":"host","value":"web-01"}]`),
		},
	}
	p := &ui8ChipProvider{
		rows:  rows,
		chips: ProblemChipCounts{P1: 42, P2: 7, P3: 3, P4: 1, Total: 53, Review: 5},
	}
	s.problems = p
	viewer := guiMint(t, store, LevelViewer, "v")
	return s, p, viewer
}

// TestProblemsTime24hIsRollingWindow — D2 jadro (TDD)
//   - default okno je 7d a seam ho dostane ako "7d",
//   - 24H je POSUVNÉ okno: rad now-23h je viditeľný, now-25h NIE,
//   - DNES je kalendárny deň Europe/Bratislava, teda NIE to isté ako 24H
//     (now-23h = včera 10:00 lokálne → v DNES nevidno, v 24H vidno),
//   - BEZ LIMITU nemá časový filter,
//   - neznáme okno = 400 (nie tichá defaulta).
func TestProblemsTime24hIsRollingWindow(t *testing.T) {
	s, p, viewer := ui8Server(t)

	t.Run("default je 7d", func(t *testing.T) {
		rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /problems = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if p.lastList.TimeWindow != problemWindow7d {
			t.Errorf("seam TimeWindow = %q, očakávame %q (default D2)", p.lastList.TimeWindow, problemWindow7d)
		}
		if p.lastWindow != problemWindow7d {
			t.Errorf("chip counts okno = %q, očakávame %q", p.lastWindow, problemWindow7d)
		}
		body := rec.Body.String()
		for _, id := range []string{"ui8-row-23h", "ui8-row-25h", "ui8-row-2h"} {
			if !strings.Contains(body, `data-id="`+id+`"`) {
				t.Errorf("7d okno: riadok %q chýba, telo=%s", id, body)
			}
		}
	})

	t.Run("24h je posuvne okno", func(t *testing.T) {
		rec := guiReq(t, s, http.MethodGet, "/problems?time=24h", viewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /problems?time=24h = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if p.lastList.TimeWindow != problemWindow24h {
			t.Errorf("seam TimeWindow = %q, očakávame %q", p.lastList.TimeWindow, problemWindow24h)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `data-id="ui8-row-23h"`) {
			t.Errorf("24h okno: rad s last_seen=now-23h musí byť VIDITEĽNÝ, telo=%s", body)
		}
		if strings.Contains(body, `data-id="ui8-row-25h"`) {
			t.Errorf("24h okno: rad s last_seen=now-25h musí byť SKRYTÝ (posuvné okno), telo=%s", body)
		}
	})

	t.Run("DNES nie je 24h", func(t *testing.T) {
		rec := guiReq(t, s, http.MethodGet, "/problems?time=dnes", viewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /problems?time=dnes = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if p.lastList.TimeWindow != problemWindowToday {
			t.Errorf("seam TimeWindow = %q, očakávame %q", p.lastList.TimeWindow, problemWindowToday)
		}
		body := rec.Body.String()
		// now-23h = 08:00Z = 10:00 lokálne VČERA ⇒ v kalendárnom dni DNES nie je,
		// hoci do 24h okna patrí. Práve tento rozdiel definuje D2.
		if strings.Contains(body, `data-id="ui8-row-23h"`) {
			t.Errorf("DNES: rad z včerajška je v kalendárnom dni zobrazený (DNES≠24h), telo=%s", body)
		}
		if !strings.Contains(body, `data-id="ui8-row-2h"`) {
			t.Errorf("DNES: dnešný rad chýba, telo=%s", body)
		}
		// Hranica dňa je v SQL (AT TIME ZONE 'Europe/Bratislava'), nie v Go —
		// dôkaz na úrovni databázy: TestProblemsListD2TimeWindows (internal/store).
	})

	t.Run("bez limitu nema casovy filter", func(t *testing.T) {
		rec := guiReq(t, s, http.MethodGet, "/problems?time=all", viewer)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /problems?time=all = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		if p.lastList.TimeWindow != problemWindowAll {
			t.Errorf("seam TimeWindow = %q, očakávame %q", p.lastList.TimeWindow, problemWindowAll)
		}
		if !strings.Contains(rec.Body.String(), "No limit") {
			t.Errorf("time=all: chýba label „BEZ LIMITU\", telo=%s", rec.Body.String())
		}
	})

	t.Run("nezname okno je 400", func(t *testing.T) {
		rec := guiReq(t, s, http.MethodGet, "/problems?time=8h", viewer)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET /problems?time=8h = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "time:") {
			t.Errorf("400 telo nemá validáciu „time:\", telo=%s", rec.Body.String())
		}
	})
}

// TestProblemsChipsTruthfulCounts — D3: číslo v band chipe je
// COUNT(*) z count dotazu (nie počet riadkov ukážky — K-8), ⚑ chip nesie počet
// pending review, „VŠETKO" počet v okne; texty „VŠETKO" a „BEZ LIMITU" sú na
// stránke práve raz (K-4: dva chipy s rovnakým menom sú chyba prototypu).
func TestProblemsChipsTruthfulCounts(t *testing.T) {
	s, p, viewer := ui8Server(t)

	rec := guiReq(t, s, http.MethodGet, "/problems?band=P1&time=24h", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems?band=P1&time=24h = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	if p.lastList.Band != "P1" {
		t.Errorf("seam Band = %q, očakávame P1 (z band=P1)", p.lastList.Band)
	}
	if p.countCalls != 1 {
		t.Errorf("ChipCounts volaný %d×, očakávame 1 (jeden grupovaný count dotaz)", p.countCalls)
	}

	// D3: číslo chipu = count dotaz, aj keď je na stránke menej riadkov.
	p1 := ui8ChipHTML(t, body, "chip-band-P1")
	if !strings.Contains(p1, "42") {
		t.Errorf("chip-band-P1 = %s, očakávame počet 42 z COUNT(*), nie počet riadkov (K-8)", p1)
	}
	for _, c := range []struct{ testID, want string }{
		{"chip-band-P2", "7"}, {"chip-band-P3", "3"}, {"chip-band-P4", "1"},
		{"chip-review", "5"}, {"chip-all", "53"},
	} {
		if got := ui8ChipHTML(t, body, c.testID); !strings.Contains(got, c.want) {
			t.Errorf("%s = %s, očakávame počet %s", c.testID, got, c.want)
		}
	}

	// Aktívne segmenty: band=P1 + time=24h sú zvýraznené, ostatné nie.
	if !strings.Contains(ui8ChipHTML(t, body, "chip-band-P1"), "seg-chip--active") {
		t.Errorf("chip-band-P1 nie je aktívny: %s", ui8ChipHTML(t, body, "chip-band-P1"))
	}
	if strings.Contains(ui8ChipHTML(t, body, "chip-band-P2"), "seg-chip--active") {
		t.Errorf("chip-band-P2 je aktívny, hoci band=P1")
	}
	if !strings.Contains(ui8ChipHTML(t, body, "chip-time-24h"), "seg-chip--active") {
		t.Errorf("chip-time-24h nie je aktívny pri time=24h")
	}

	// Chip je hx-get + hx-push-url (HTMX konvencia; F5 zachová filtre cez URL).
	p1 = ui8ChipHTML(t, body, "chip-band-P1")
	if !strings.Contains(p1, "hx-get=") || !strings.Contains(p1, "hx-push-url=") {
		t.Errorf("chip-band-P1 nemá hx-get/hx-push-url: %s", p1)
	}
	if !strings.Contains(p1, "href=") {
		t.Errorf("chip-band-P1 nemá href (no-JS fallback + F5 readback): %s", p1)
	}

	// K-4: „VŠETKO" práve raz, časový „all" sa volá „BEZ LIMITU" (nie VŠETKO).
	if got := strings.Count(body, "ALL"); got != 1 {
		t.Errorf("text „ALL\" na stránke = %d×, žiadané 1× (K-4)", got)
	}
	if got := strings.Count(body, "No limit"); got != 1 {
		t.Errorf("text „BEZ LIMITU\" na stránke = %d×, žiadané 1× (K-4)", got)
	}

	// „zobrazených X z N\" (X = riadky strany, N = počet aktuálneho segmentu).
	if !strings.Contains(body, "showing") {
		t.Errorf("chýba text „showing X z N\", telo=%s", body)
	}
}

// TestProblemsSegmentChipsPreserveFiltersAndReview — segmentové chipy
// zachovávajú ostatné filtre (URL readback), ⚑ chip nastaví review=1 a počty
// rešpektujú časové okno (jeden count dotaz na render).
func TestProblemsSegmentChipsPreserveFiltersAndReview(t *testing.T) {
	s, p, viewer := ui8Server(t)

	rec := guiReq(t, s, http.MethodGet, "/problems?state=active&time=24h", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems?state=active&time=24h = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	chip := ui8ChipHTML(t, rec.Body.String(), "chip-band-P2")
	if !strings.Contains(chip, "state=active") || !strings.Contains(chip, "time=24h") {
		t.Errorf("chip-band-P2 nezachováva ostatné filtre: %s", chip)
	}
	if !strings.Contains(chip, "band=P2") {
		t.Errorf("chip-band-P2 nemá band=P2 v URL (query kontrakt issue #293): %s", chip)
	}

	rec2 := guiReq(t, s, http.MethodGet, "/problems?review=1", viewer)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /problems?review=1 = %d, očakávame 200, telo=%s", rec2.Code, rec2.Body.String())
	}
	if !p.lastList.ReviewOnly {
		t.Errorf("seam ReviewOnly = false pre review=1 (⚑ chip)")
	}
	if !strings.Contains(ui8ChipHTML(t, rec2.Body.String(), "chip-review"), "seg-chip--active") {
		t.Errorf("chip-review nie je aktívny pre review=1")
	}
}

// TestProblemsSegmentChipsResetCursor —: klik na segment chip pri
// existujúcom next-cursore je PRVÁ strana nového výberu. guiSegmentURL cursor
// nepreberá (f.Cursor sa do filter query nezapočítava), takže hx-get ani
// hx-push-url/href chipu nemajú cursor — starý cursor podpísaný pre predošlý
// filter by inak vrátil 400 errCursorScope. Wrapper poll si cursor zobrazenej
// strany naopak DRŽÍ (15 s refresh = tá istá strana).
func TestProblemsSegmentChipsResetCursor(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	first := guiReq(t, s, http.MethodGet, "/problems?limit=2", v)
	if first.Code != http.StatusOK {
		t.Fatalf("strana 1 = %d, očakávame 200, telo=%s", first.Code, first.Body.String())
	}
	cursor := guiE2ECursor(t, first.Body.String())

	page2 := guiReq(t, s, http.MethodGet, "/problems?limit=2&cursor="+cursor, v)
	if page2.Code != http.StatusOK {
		t.Fatalf("strana 2 = %d, očakávame 200, telo=%s", page2.Code, page2.Body.String())
	}
	body := page2.Body.String()

	for _, testID := range []string{"chip-band-P2", "chip-review", "chip-time-24h"} {
		chip := ui8ChipHTML(t, body, testID)
		if strings.Contains(chip, "cursor") {
			t.Errorf("%s preberá cursor stranky — chip klik musí resetovať stránkovanie (prvá strana nového výberu): %s", testID, chip)
		}
	}
	if chip := ui8ChipHTML(t, body, "chip-band-P2"); !strings.Contains(chip, "band=P2") {
		t.Errorf("chip-band-P2 nemá band=P2 v URL: %s", chip)
	}
	// kontrola protikladu: wrapper poll cursora strany sa drží
	if got := guiProblemsHXGet(t, guiProblemsWrapperTag(t, body)); !strings.Contains(got, "cursor="+cursor) {
		t.Errorf("wrapper hx-get = %q, očakávame cursor zobrazenej strany %q", got, cursor)
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
