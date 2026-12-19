// GUI polling partials — akceptačné unit testy (P3 S4, §6.1/§6.2).
//
// Overenie spustiteľnej akceptancie frozen-spec S4: (1) GET /partials/dashboard-kpi
// (viewer+) vráti KPI strip HTML z blocku "dashboardKPI" (single source of truth s
// dashboard.html, D5); (2) GET /partials/problems (viewer+) reuse EXACT tú istú
// parse+build cestu ako handleGUIProblems (parseGUIProblemQuery + payload builder +
// Err→400 branch + nil guards + cursor), block "problemsList"; (3) guard matica
// (unauth⇒302 /login, guest below⇒403 required_role, mirror GET views / /partials/
// nav-health); (4) nil-seam ⇒ úprimná absencia («—»/prázdne, nie 500); (5) partials.html
// blocky parse-ujú standalone (čisté fragmenty, žiadny <html> wrapper). Cesty VŽDY
// (nie seam-gated), mimo /api/v1 (F16). Sieť/netreba: session store = fake clock,
// čítacie seamy = fake (guiE2EServer) alebo nil (guiNavHealthServer). Template tests
// z embed FS ⇒ -count=1 MANDATORY (pitfall note).
package api

import (
	"html"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/web"
)

// ---- /partials/dashboard-kpi ------------------------------------------------

// TestGUIPartialDashboardKPI_ViewerRendersKPICards — viewer GET /partials/dashboard-kpi
// ⇒ 200 text/html: rad #301 (P1 · P2 · Review · Bežiace · Verdicty dnes) +
// kpi-strip/kpi-card markup (full seams, rows[0] active P1 ⇒ kpi-card--alert) AJ
// statusband (ten istý block). ŽIADNY layout wrapper (fragment, nie celá view).
// Dôkaz D5 (single source of truth block "dashboardKPI").
func TestGUIPartialDashboardKPI_ViewerRendersKPICards(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/partials/dashboard-kpi", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/dashboard-kpi viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q, očakávame text/html", ct)
	}
	body := rec.Body.String()
	for _, label := range []string{"P1 active", "P2 active", "Review pending", "Running investigations", "Verdicts today"} {
		if !strings.Contains(body, label) {
			t.Errorf("KPI partial: chýba label %q (rad #301: 5 kariet), telo=%s", label, body)
		}
	}
	// Statusband je súčasť toho istého blocku (#301: polling obnovuje aj pás).
	if !strings.Contains(body, `data-testid="statusband"`) {
		t.Errorf("KPI partial: chýba statusband (single source of truth s dashboardom), telo=%s", body)
	}
	if !strings.Contains(body, "kpi-strip") || !strings.Contains(body, "kpi-card") {
		t.Errorf("KPI partial: chýba kpi-strip/kpi-card markup, telo=%s", body)
	}
	// #172 (CR-13/B): Running investigations karta nesie tooltip state=investigating
	if !strings.Contains(body, `title="state=investigating"`) {
		t.Errorf("KPI partial: chýba title=\"state=investigating\" (#172 Running investigations), telo=%s", body)
	}
	if !strings.Contains(body, "kpi-card--alert") {
		t.Errorf("KPI partial: chýba kpi-card--alert (P1 active > 0 ⇒ červený border, §5.1)")
	}
	// fragment = žiadny layout wrapper (nie celá view so layoutom)
	if strings.Contains(body, "<h1>Dashboard</h1>") || strings.Contains(body, "/static/app.js") {
		t.Errorf("KPI partial NEMÁ obsahovať layout (je to fragment, nie celá view), telo=%s", body)
	}
}

// TestGUIPartialDashboardKPI_UnauthRedirectsToLogin — žiadna session ⇒ 302 /login
// (session-auth enforcement, rovnaký režim ako GET views; GUI nemá Bearer 401).
func TestGUIPartialDashboardKPI_UnauthRedirectsToLogin(t *testing.T) {
	s, _, _, _, _ := guiE2EServer(t, nil)

	rec := guiReq(t, s, http.MethodGet, "/partials/dashboard-kpi", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /partials/dashboard-kpi unauth = %d, očakávame 302 /login, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("unauth 302 Location = %q, očakávame /login", loc)
	}
}

// TestGUIPartialDashboardKPI_GuestBelowViewerForbidden — guest session (subject
// prítomný, LevelGuest < LevelViewer) ⇒ 403 required_role (problem+json), mirror
// /partials/nav-health. Overenie že partial je session-auth guardovaný.
func TestGUIPartialDashboardKPI_GuestBelowViewerForbidden(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	guest := guiMint(t, store, LevelGuest, "g")

	rec := guiReq(t, s, http.MethodGet, "/partials/dashboard-kpi", guest)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /partials/dashboard-kpi guest = %d, očakávame 403 (below viewer+), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("403 Content-Type = %q, očakávame application/problem+json", ct)
	}
}

// TestGUIPartialDashboardKPI_NilSeamsHonestAbsence — server BEZ čítacích seamov
// (guiNavHealthServer: žiadne stats/problems/investigations) ⇒ KPI karty úprimné:
// P1/P2 "—" (nil Bands), Review "—" (neznámy pending), Running "0" (prázdny rez).
// Žiadny 500, žiadna falošná hodnota, žiadny kpi-card--alert (P1 count 0). Dôkaz
// nil-safe (D3 «—» pattern, ADR D-B).
func TestGUIPartialDashboardKPI_NilSeamsHonestAbsence(t *testing.T) {
	s, store := guiNavHealthServer(t) // žiadne read seamy, žiadny health seam
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/partials/dashboard-kpi", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/dashboard-kpi nil-seam = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, label := range []string{"P1 active", "P2 active", "Review pending", "Running investigations", "Verdicts today"} {
		if !strings.Contains(body, label) {
			t.Errorf("KPI nil-seam: chýba label %q (karta sa musí vykresliť vždy, 5 kariet)", label)
		}
	}
	if !strings.Contains(body, ">—<") {
		t.Errorf("KPI nil-seam: karta nemá úprimné \"—\" (nil Bands / neznámy pending), telo=%s", body)
	}
	if strings.Contains(body, "kpi-card--alert") {
		t.Errorf("KPI nil-seam: NEMÁ byť kpi-card--alert keď P1 active = 0")
	}
}

// TestGUIPartialDashboardKPI_MatchesFullDashboardRender — GET /partials/dashboard-kpi
// (standalone block "dashboardKPI") a GET / (dashboard, ten istý block cez
// {{ template "dashboardKPI" . }}) renderia IDENTICKÝ KPI strip pre tie isté seams:
// výstup partialu je podreťazec outputu dashboardu (dôkaz single source of truth —
// nie duplikovaná kópia markupu). handleGUIDashboard aj handleGUIPartialDashboardKPI
// skladajú payload.KPI = guiDashboardKPI(payload) nad tým istým statusband payloadom.
func TestGUIPartialDashboardKPI_MatchesFullDashboardRender(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	full := guiReq(t, s, http.MethodGet, "/", v).Body.String()
	part := guiReq(t, s, http.MethodGet, "/partials/dashboard-kpi", v).Body.String()
	if !strings.Contains(full, part) {
		t.Errorf("KPI strip z partialu nie je podreťazcom dashboard renderu (nie je to ten istý block)\n--- partial ---\n%s\n--- dashboard kpi okolie ---\n%s", part, full)
	}
}

// ---- /partials/problems -----------------------------------------------------

// TestGUIPartialProblems_ViewerFilterPassthrough — viewer GET /partials/problems?
// priority=P1&state=active ⇒ 200 text/html fragment: prefiltrovaný riadok z fake
// seamu (fp-alpha) + tabuľka markup + filter-echo chips, a seam dostal EXACT ten
// istý viazaný query (Band/State). Dôkaz že partial reuse tú istú parse+build cestu
// ako handleGUIProblems (single source of truth block "problemsList").
func TestGUIPartialProblems_ViewerFilterPassthrough(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/partials/problems?priority=P1&state=active", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/problems (filtre) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q, očakávame text/html", ct)
	}
	// seam dostal prefiltrovaný query (mirror UC-09)
	q := guiE2ELastProblemQuery(t, f)
	if q.Band != "P1" {
		t.Errorf("seam Band = %q, očakávame \"P1\" (z priority=P1)", q.Band)
	}
	if q.State != "active" {
		t.Errorf("seam State = %q, očakávame \"active\" (zo state=active)", q.State)
	}
	body := rec.Body.String()
	// vyfiltrovaný riadok prítomný (pravdivý výsledok z fakes: jediný problém anchor
	// host=web-01 + active P1 = fp-alpha)
	if !strings.Contains(body, "fp-alpha") {
		t.Errorf("problems partial entity_host/state filter: telu chýba vyfiltrovaný riadok fp-alpha, telo=%s", body)
	}
	// tabuľka markup + filter-echo (active chips); UI-7 pridala
	// problems-table triedu (riadok 32 px, p-band pruh, trend) — .table ostáva.
	if !strings.Contains(body, "class=\"table problems-table\"") {
		t.Errorf("problems partial: chýba tabuľka markup (class=\"table problems-table\")")
	}
	if !strings.Contains(body, "filter-chip") {
		t.Errorf("problems partial: chýba filter-echo (active filter chips), telo=%s", body)
	}
	// fragment = žiadny layout wrapper ani filter FORM (form je v problems.html,
	// mimo blocku; hx-include cieľ)
	if strings.Contains(body, "<h1>Problems</h1>") || strings.Contains(body, "id=\"problem-filters\"") {
		t.Errorf("problems partial NEMÁ obsahovať layout/form (fragment), telo=%s", body)
	}
}

// TestGUIPartialProblems_UnauthRedirectsToLogin — žiadna session ⇒ 302 /login.
func TestGUIPartialProblems_UnauthRedirectsToLogin(t *testing.T) {
	s, _, _, _, _ := guiE2EServer(t, nil)

	rec := guiReq(t, s, http.MethodGet, "/partials/problems", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /partials/problems unauth = %d, očakávame 302 /login, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("unauth 302 Location = %q, očakávame /login", loc)
	}
}

// TestGUIPartialProblems_GuestBelowViewerForbidden — /problems = viewer+, guest ⇒ 403.
func TestGUIPartialProblems_GuestBelowViewerForbidden(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	guest := guiMint(t, store, LevelGuest, "g")

	rec := guiReq(t, s, http.MethodGet, "/partials/problems", guest)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /partials/problems guest = %d, očakávame 403 (below viewer+), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("403 Content-Type = %q, očakávame application/problem+json", ct)
	}
}

// TestGUIPartialProblems_InvalidFilters400BranchParity — neplatný band (priority=P9)
// ⇒ 400 fragment s Err bannerom + dôvodom + P1..P4 hintom. Rovnaká 400 branch parita
// ako full /problems view (GUI HTML-first, nie problem+json): fragment musí niesť
// rovnaké Err rendering.
func TestGUIPartialProblems_InvalidFilters400BranchParity(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/partials/problems?priority=P9", v)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /partials/problems?priority=P9 = %d, očakávame 400 (neznámy band), telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Invalid query") {
		t.Errorf("400 fragment: chýba Err banner 'Invalid query' (branch parita s full view), telo=%s", body)
	}
	if !strings.Contains(body, "unknown priority") {
		t.Errorf("400 fragment: chýba dôvod neznámeho bandu (unknown priority %q)", "P9")
	}
	// neplatný filter sa echo-back do chips (rovnaký guiProblemFilters echo ako full view)
	if !strings.Contains(body, "priority: P9") {
		t.Errorf("400 fragment: chýba echo-back neplatného filtra (filter-chip priority: P9), telo=%s", body)
	}
}

// TestGUIPartialProblems_CursorPassthrough — paginácia: strana 1 s limit=2 vráti
// next-cursor + "Next" odkaz; strana 2 s cursor= dekóduje after a pošle seamu
// (fake dostane After != nil) — rovnaká keyset paginácia ako full /problems.
func TestGUIPartialProblems_CursorPassthrough(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	rec1 := guiReq(t, s, http.MethodGet, "/partials/problems?limit=2", v)
	if rec1.Code != http.StatusOK {
		t.Fatalf("problems partial strana 1 = %d, očakávame 200, telo=%s", rec1.Code, rec1.Body.String())
	}
	if !strings.Contains(rec1.Body.String(), "Next") {
		t.Fatalf("strana 1: telu chýba Next pagination odkaz (hasMore=true), telo=%s", rec1.Body.String())
	}
	cursor := guiE2ECursor(t, rec1.Body.String())

	rec2 := guiReq(t, s, http.MethodGet, "/partials/problems?limit=2&cursor="+cursor, v)
	if rec2.Code != http.StatusOK {
		t.Fatalf("problems partial strana 2 = %d, očakávame 200 (platný dekódovaný cursor), telo=%s", rec2.Code, rec2.Body.String())
	}
	q := guiE2ELastProblemQuery(t, f)
	if q.After == nil {
		t.Errorf("strana 2: seam dostal After = nil, očakávame dekódovaný kurzor (!= nil) z cursor=%s", cursor)
	}
}

// ---- wrapper #problems-list: polling query  ---------------------

// guiProblemsWrapperTag — výsek otváracej značky <div id="problems-list" …>
// (vrátane atribútov, bez tela). Kontrakt wrappera sa overuje nad tagom, nie
// nad celým fragmentom — hx-get/hx-include/hx-vals patria LEN wrapperu.
func guiProblemsWrapperTag(t *testing.T, body string) string {
	t.Helper()
	const marker = `<div id="problems-list"`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("telo nemá wrapper %s, telo=%s", marker, body)
	}
	rest := body[i:]
	j := strings.Index(rest, ">")
	if j < 0 {
		t.Fatalf("wrapper nemá uzavretie značky, telo=%s", body)
	}
	return rest[:j+1]
}

// guiProblemsHXGet — hodnota hx-get atribútu wrappera, HTML-unescaped
// (html/template escapuje „&“ v attribute na „&amp;“, porovnávame query).
func guiProblemsHXGet(t *testing.T, tag string) string {
	t.Helper()
	const attr = `hx-get="`
	i := strings.Index(tag, attr)
	if i < 0 {
		t.Fatalf("wrapper nemá hx-get, tag=%s", tag)
	}
	rest := tag[i+len(attr):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		t.Fatalf("hx-get nemá uzavretú hodnotu, tag=%s", tag)
	}
	return html.UnescapeString(rest[:j])
}

// guiAssertWrapperNoInheritance — AC: wrapper NESIE hx-include ani
// hx-vals (htmx 2 by ich dedilo do chip klikov; poll by posúval stranu).
func guiAssertWrapperNoInheritance(t *testing.T, tag string) {
	t.Helper()
	for _, bad := range []string{"hx-include", "hx-vals"} {
		if strings.Contains(tag, bad) {
			t.Errorf("wrapper #problems-list nesie %s (issue #339: dedenie do chip klikov = cursor starého filtra), tag=%s", bad, tag)
		}
	}
}

// TestGUIProblemsList_WrapperPollContract — AC: wrapper z renderu
// /problems AJ /partials/problems nemá hx-include/hx-vals; jeho vlastný hx-get
// nesie aktuálny query vrátane cursora ZOBRAZENEJ strany. Poll preto vráti
// presne tú istú stranu (žiadny auto-advance na NextCursor každých 15 s) a
// fragment po swape nesie ten istý hx-get (listener prežije swap).
func TestGUIProblemsList_WrapperPollContract(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	t.Run("strana 1 bez cursora", func(t *testing.T) {
		rec := guiReq(t, s, http.MethodGet, "/problems?limit=2", v)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /problems?limit=2 = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		tag := guiProblemsWrapperTag(t, rec.Body.String())
		guiAssertWrapperNoInheritance(t, tag)
		if got, want := guiProblemsHXGet(t, tag), "/partials/problems?limit=2"; got != want {
			t.Errorf("strana 1 hx-get = %q, očakávame %q (kanonický query bez cursora)", got, want)
		}
	})

	t.Run("strana 2 drží cursor zobrazenej strany", func(t *testing.T) {
		first := guiReq(t, s, http.MethodGet, "/problems?limit=2", v)
		if first.Code != http.StatusOK {
			t.Fatalf("strana 1 = %d, očakávame 200, telo=%s", first.Code, first.Body.String())
		}
		cursor := guiE2ECursor(t, first.Body.String())

		rec := guiReq(t, s, http.MethodGet, "/problems?limit=2&cursor="+cursor, v)
		if rec.Code != http.StatusOK {
			t.Fatalf("strana 2 = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		tag := guiProblemsWrapperTag(t, rec.Body.String())
		guiAssertWrapperNoInheritance(t, tag)
		want := "/partials/problems?limit=2&cursor=" + cursor
		got := guiProblemsHXGet(t, tag)
		if got != want {
			t.Errorf("strana 2 hx-get = %q, očakávame %q (cursor STRANY, nie NextCursor)", got, want)
		}

		// Poll URL je presne zobrazená strana: 200 + seam dostane After != nil
		// (strana 2), nie ďalšiu stranu. Fragment wrappera nesie ten istý query.
		poll := guiReq(t, s, http.MethodGet, got, v)
		if poll.Code != http.StatusOK {
			t.Fatalf("poll %q = %d, očakávame 200, telo=%s", got, poll.Code, poll.Body.String())
		}
		if q := guiE2ELastProblemQuery(t, f); q.After == nil {
			t.Errorf("poll %q: seam dostal After = nil — poll sa posunul na prvú stranu namiesto zobrazenej", got)
		}
		if again := guiProblemsHXGet(t, guiProblemsWrapperTag(t, poll.Body.String())); again != got {
			t.Errorf("poll fragment hx-get = %q, očakávame %q (listener prežije swap)", again, got)
		}
	})

	t.Run("partial route má ten istý kontrakt", func(t *testing.T) {
		first := guiReq(t, s, http.MethodGet, "/problems?limit=2", v)
		if first.Code != http.StatusOK {
			t.Fatalf("strana 1 = %d, očakávame 200, telo=%s", first.Code, first.Body.String())
		}
		cursor := guiE2ECursor(t, first.Body.String())

		rec := guiReq(t, s, http.MethodGet, "/partials/problems?limit=2&cursor="+cursor, v)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /partials/problems?limit=2&cursor=… = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		tag := guiProblemsWrapperTag(t, rec.Body.String())
		guiAssertWrapperNoInheritance(t, tag)
		if got, want := guiProblemsHXGet(t, tag), "/partials/problems?limit=2&cursor="+cursor; got != want {
			t.Errorf("partial hx-get = %q, očakávame %q", got, want)
		}
	})
}

// TestGUIProblemsList_StaleCursorPollSelfHeals — 400 branch cursor nenesie:
// cursor podpísaný pre INÝ filter (fp band=|window=7d vs band=P1) ⇒ 400
// errCursorScope, ale wrapperov hx-get ho NEOBSAHUJE — poll žiada prvú stranu
// nového filtra (200), takže z neplatného cursora sa sám vylieči.
func TestGUIProblemsList_StaleCursorPollSelfHeals(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	stale := guiReq(t, s, http.MethodGet, "/problems?limit=2", v)
	if stale.Code != http.StatusOK {
		t.Fatalf("strana 1 = %d, očakávame 200, telo=%s", stale.Code, stale.Body.String())
	}
	staleCursor := guiE2ECursor(t, stale.Body.String())

	for _, path := range []string{"/problems", "/partials/problems"} {
		rec := guiReq(t, s, http.MethodGet, path+"?band=P1&limit=2&cursor="+staleCursor, v)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s (stale cursor) = %d, očakávame 400 errCursorScope, telo=%s", path, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Invalid query") {
			t.Errorf("%s 400: chýba Err banner (branch parita), telo=%s", path, body)
		}
		tag := guiProblemsWrapperTag(t, body)
		guiAssertWrapperNoInheritance(t, tag)
		got := guiProblemsHXGet(t, tag)
		if strings.Contains(got, "cursor=") {
			t.Errorf("%s 400: poll hx-get nesie cursor %q — poll by 400-koval donekonečna (self-heal zlyhal)", path, got)
		}
		if want := "/partials/problems?limit=2&priority=P1"; got != want {
			t.Errorf("%s 400: poll hx-get = %q, očakávame %q (query bez cursora)", path, got, want)
		}
	}
}

// ---- template: partials.html blocky parse standalone ------------------------

// TestGUIPartialsTemplate_BlocksParseStandalone — partials.html blocky "dashboardKPI"
// + "problemsList" sa dajú vykonať priamo zo standalone množiny (r.partials) bez
// layoutu (ExecuteTemplate priamo block). Dôkaz že partial templates sú čisté
// fragmenty (žiadny <html> wrapper) a parse-ujú sa s guiFuncMap helpermi (guiDash/
// guiScore/guiTime/guiTrunc/guiProblemMuteURL/guiProblemFilterQuery).
func TestGUIPartialsTemplate_BlocksParseStandalone(t *testing.T) {
	r := newViewRenderer()
	if r.partials == nil {
		t.Fatal("r.partials == nil (partials.html sa neparsoval do standalone množiny)")
	}

	// dashboardKPI block: guiDashboardData s KPI → vykreslí kpi-card + label
	rec := httptest.NewRecorder()
	d := guiDashboardData{KPI: guiDashboardKPI(guiDashboardData{ActiveP1: []ProblemRow{{}}})}
	r.renderDashboardKPIPartial(rec, guiViewData{Level: int(LevelViewer), Payload: d})
	if rec.Code != http.StatusOK {
		t.Fatalf("dashboardKPI render status = %d, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "kpi-card") || !strings.Contains(rec.Body.String(), "P1 active") {
		t.Errorf("dashboardKPI block: chýba kpi-card / P1 active label, telo=%s", rec.Body.String())
	}

	// dashboardKPI block so sublabelom (#301 P2 „P3 · P4 · z N"): karta nesie
	// Subtitle → vykreslí sa sekundárny riadok .kpi-subtitle + title tooltip.
	// Dôkaz že {{ .Subtitle }}/{{ .Tooltip }} sa vykonajú ako atribút/text, NIE
	// v HTML komentári (pitfall note) — render prebehne a title nesie text.
	recSplit := httptest.NewRecorder()
	ds := guiDashboardData{KPI: []guiKPICard{{
		Value: "7", Label: "P2 active", Href: "/problems?state=active&priority=P2",
		Subtitle: "P3 4 · P4 3 · of 27", Tooltip: "queue composition explanation",
	}}}
	r.renderDashboardKPIPartial(recSplit, guiViewData{Level: int(LevelViewer), Payload: ds})
	if recSplit.Code != http.StatusOK {
		t.Fatalf("dashboardKPI split render status = %d, telo=%s", recSplit.Code, recSplit.Body.String())
	}
	bs := recSplit.Body.String()
	if !strings.Contains(bs, "kpi-subtitle") || !strings.Contains(bs, "P3 4 · P4 3 · of 27") {
		t.Errorf("dashboardKPI split: chýba kpi-subtitle / split text, telo=%s", bs)
	}
	if !strings.Contains(bs, "title=") || !strings.Contains(bs, "queue composition explanation") {
		t.Errorf("dashboardKPI split: chýba title tooltip, telo=%s", bs)
	}

	// problemsList block: guiProblemsData s Rows → vykreslí tabuľku; fingerprint
	// je od UI-7 LEN v title riadku (nález B — žiadna viditeľná bunka)
	// editor level ⇒ row-menu (ge $.Level 2); viewer level ⇒ row-menu NECHÝBA (skrytý)
	score := 0.91
	pd := guiProblemsData{Rows: []ProblemRow{{ID: guiTestInvestigationID, Fingerprint: "fp-test", State: "active", Severity: "high", PriorityScore: &score}}}
	rec2 := httptest.NewRecorder()
	r.renderProblemsListPartial(rec2, http.StatusOK, guiViewData{Level: int(LevelViewer), Payload: pd})
	if rec2.Code != http.StatusOK {
		t.Fatalf("problemsList render status = %d, telo=%s", rec2.Code, rec2.Body.String())
	}
	body2 := rec2.Body.String()
	if !strings.Contains(body2, "class=\"table problems-table\"") || !strings.Contains(body2, "fingerprint fp-test") {
		t.Errorf("problemsList block: chýba tabuľka / fingerprint v title riadku (viewer), telo=%s", body2)
	}
	if strings.Contains(body2, "<code") {
		t.Errorf("problemsList block: fingerprint nesmie byť viditeľná bunka (<code>) — len title riadku, telo=%s", body2)
	}
	if strings.Contains(body2, "row-menu") {
		t.Errorf("problemsList: viewer NEMÁ row-menu (ge $.Level 2 = editor+), telo=%s", body2)
	}

	// editor level ⇒ row-menu prítomný (Investigate POST hx-post wiring) + AC-5 "i"
	// shortcut selector contract: app.js activateFocused("investigate") cieli
	// [data-row-action="investigate"] v riadku (partials.html row-menu button)
	rec3 := httptest.NewRecorder()
	r.renderProblemsListPartial(rec3, http.StatusOK, guiViewData{Level: int(LevelEditor), Payload: pd})
	if !strings.Contains(rec3.Body.String(), "row-menu") || !strings.Contains(rec3.Body.String(), "hx-post") || !strings.Contains(rec3.Body.String(), "data-row-action=\"investigate\"") {
		t.Errorf("problemsList: editor chýba row-menu + S3 hx-post wiring + data-row-action=\"investigate\" (AC-5 \"i\" shortcut selector contract), telo=%s", rec3.Body.String())
	}
	// AC-5 "a" shortcut contract: app.js openFocusedMenu() cieli details.row-menu
	// (nie data-row-action) — confirm markup carries the class the shortcut depends on
	if !strings.Contains(rec3.Body.String(), "details class=\"row-menu\"") {
		t.Errorf("problemsList: editor chýba details.row-menu (AC-5 \"a\" shortcut: openFocusedMenu cieli details.row-menu), telo=%s", rec3.Body.String())
	}
	// riadok počúva vlastnú udalosť "openDetail" — podmienkový hx-trigger
	// (click + event filter) sa v htmx 2.0.11 kompiluje cez Function()/eval a pod
	// platformovou CSP bez 'unsafe-eval' padne EvalError + trigger ostane bez strážcu.
	if !strings.Contains(rec3.Body.String(), `hx-trigger="openDetail"`) {
		t.Errorf("problemsList: riadok nemá hx-trigger=\"openDetail\" (issue #340 CSP-safe otvorenie panelu), telo=%s", rec3.Body.String())
	}
	if strings.Contains(rec3.Body.String(), `hx-trigger="click[`) {
		t.Errorf("problemsList: riadok obsahuje podmienkový event filter triggera (issue #340: eval pod CSP → EvalError, guard padá), telo=%s", rec3.Body.String())
	}

	// fragment: žiadny layout wrapper (ExecuteTemplate priamo block, nie view)
	if strings.Contains(rec3.Body.String(), "template \"layout\"") {
		t.Errorf("problemsList block NEMÁ layout wrapper (je to fragment), telo=%s", rec3.Body.String())
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement S1: KPI label assert „Running inv" → „Running investigations" v TestGUIPartialDashboardKPI_RendersStrip (viewer) AJ TestGUIPartialDashboardKPI_NilSeamsHonestAbsence (nil-seam, 5 kariet vždy); + tooltip assert title="state=investigating" (#172 karta Running investigations))

// ---- M7 partials: verdict badge, P-band tag, TTL, inv stav  ----

// guiRenderPartialBlockM7 — vykreslí M7 partial block zo standalone množiny
// r.partials (ten istý renderer, aký používajú produkčné handlery) a vráti telo.
// Dôkaz že partial existuje v partials.html a parse-uje sa s guiFuncMap.
func guiRenderPartialBlockM7(t *testing.T, block string, data any) string {
	t.Helper()
	r := newViewRenderer()
	if r.partials == nil {
		t.Fatalf("r.partials == nil (partials.html sa neparsoval do standalone množiny)")
	}
	rec := httptest.NewRecorder()
	if err := r.partials.ExecuteTemplate(rec, block, data); err != nil {
		t.Fatalf("ExecuteTemplate %q zlyhalo: %v", block, err)
	}
	return rec.Body.String()
}

// TestTTLFmtNilIsDash — TDD kotva (AK: ttlFmt(nil)=="—"). Chýbajúca
// expirácia NIE je chyba: bez TTL sa vypíše pomlčka (mirror guiDash/guiTime).
func TestTTLFmtNilIsDash(t *testing.T) {
	if got := string(ttlFmt(nil)); got != "—" {
		t.Fatalf("ttlFmt(nil) = %q, očakávame „—“", got)
	}
}

// TestPartialsTTLP1Class — prahy ttlClass (krok 2): <4 h ⇒ ttl-p1
// <24 h ⇒ ttl-unproven, inak ttl-tx2 (AK: ttlFmt(3h) má triedu ttl-p1).
// Overené aj cez partial m7-ttl = produkčná render cesta.
func TestPartialsTTLP1Class(t *testing.T) {
	cases := []struct {
		name string
		in   time.Duration
		want string
	}{
		{"under4h_is_p1", 3 * time.Hour, "ttl-p1"},
		{"under24h_is_unproven", 12 * time.Hour, "ttl-unproven"},
		{"over24h_is_tx2", 30 * time.Hour, "ttl-tx2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exp := time.Now().Add(tc.in)
			if got := string(ttlFmt(&exp)); !strings.Contains(got, tc.want) {
				t.Errorf("ttlFmt(+%s) = %q, očakávame triedu %q", tc.in, got, tc.want)
			}
			body := guiRenderPartialBlockM7(t, "m7-ttl", guiTTLData{ExpiresAt: &exp, Kind: "ack"})
			if !strings.Contains(body, tc.want) {
				t.Errorf("m7-ttl(+%s) = %q, očakávame triedu %q", tc.in, body, tc.want)
			}
		})
	}
}

// TestPartialsTTLOverdue — pretečená expirácia ⇒ „PRETEČENÉ — eskalácia 2-tier"
// (AK: ttlFmt(-1h) obsahuje „PRETEČENÉ") + trieda ttl-p1 (eskalácia = najvyšší prah).
func TestPartialsTTLOverdue(t *testing.T) {
	exp := time.Now().Add(-time.Hour)
	got := string(ttlFmt(&exp))
	if !strings.Contains(got, "OVERDUE") {
		t.Fatalf("ttlFmt(-1h) = %q, očakávame „OVERDUE“", got)
	}
	if !strings.Contains(got, "2-tier") {
		t.Errorf("ttlFmt(-1h) = %q, očakávame „eskalácia 2-tier“", got)
	}
	if !strings.Contains(got, "ttl-p1") {
		t.Errorf("ttlFmt(-1h) = %q, očakávame triedu ttl-p1", got)
	}
	if body := guiRenderPartialBlockM7(t, "m7-ttl", guiTTLData{ExpiresAt: &exp, Kind: "ack"}); !strings.Contains(body, "OVERDUE") {
		t.Errorf("m7-ttl(-1h) = %q, očakávame „OVERDUE“", body)
	}
}

// TestPartialsTTLUnprovenNoExpiry — unproven_finding nemá expiráciu
// krok 2): namiesto pomlčky sa vypíše „bez expirácie"; iný druh s nil ostáva „—".
func TestPartialsTTLUnprovenNoExpiry(t *testing.T) {
	body := guiRenderPartialBlockM7(t, "m7-ttl", guiTTLData{ExpiresAt: nil, Kind: reviewKindUnprovenFinding})
	if !strings.Contains(body, "no expiry") {
		t.Errorf("m7-ttl(nil, unproven_finding) = %q, očakávame „no expiry“", body)
	}
	other := guiRenderPartialBlockM7(t, "m7-ttl", guiTTLData{ExpiresAt: nil, Kind: reviewKindDisputedProven})
	if got := strings.TrimSpace(other); got != "—" {
		t.Errorf("m7-ttl(nil, disputed_proven) = %q, očakávame „—“", got)
	}
}

// TestPartialsReviewKindBadge — reviewKindBadge: „⚠ SPORNÝ PROVEN" (disputed_proven)
// a „▲ CENNÝ NÁLEZ" (unproven_finding); text MUSÍ byť „SPORNÝ" — preklep „SPÓRNÝ"
// z prototypu sa nesmie vrátiť.
func TestPartialsReviewKindBadge(t *testing.T) {
	disputed := string(reviewKindBadge(reviewKindDisputedProven))
	if !strings.Contains(disputed, "DISPUTED PROVEN") {
		t.Errorf("reviewKindBadge(disputed_proven) = %q, očakávame „SPORNÝ“", disputed)
	}
	if strings.Contains(disputed, "SPÓRNÝ") {
		t.Errorf("reviewKindBadge(disputed_proven) = %q obsahuje preklep „SPÓRNÝ“", disputed)
	}
	if !strings.Contains(disputed, "⚠") || !strings.Contains(disputed, "b-disputed") {
		t.Errorf("reviewKindBadge(disputed_proven) = %q, očakávame glyf ⚠ + triedu b-disputed", disputed)
	}
	valuable := string(reviewKindBadge(reviewKindUnprovenFinding))
	if !strings.Contains(valuable, "VALUABLE FINDING") || !strings.Contains(valuable, "▲") || !strings.Contains(valuable, "b-cand") {
		t.Errorf("reviewKindBadge(unproven_finding) = %q, očakávame ▲ VALUABLE FINDING + triedu b-cand", valuable)
	}
	for _, kind := range []string{reviewKindDisputedProven, reviewKindUnprovenFinding} {
		if body := guiRenderPartialBlockM7(t, "m7-review-kind-badge", kind); !strings.Contains(body, "badge") {
			t.Errorf("m7-review-kind-badge(%s) = %q, očakávame badge markup", kind, body)
		}
	}
}

// TestPartialsNoSpornyTypo — AK #288: v celom web/templates/ je 0 výskytov
// preklepu „SPÓRNÝ" (prototypová chyba; kanonicky „SPORNÝ"). Stráži aj budúce
// šablóny, nielen reviewKindBadge výstup.
func TestPartialsNoSpornyTypo(t *testing.T) {
	err := fs.WalkDir(web.Templates, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, rerr := fs.ReadFile(web.Templates, p)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(b), "SPÓRNÝ") {
			t.Errorf("%s obsahuje preklep „SPÓRNÝ“ (kanonicky „SPORNÝ“)", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk web/templates: %v", err)
	}
}

// TestPartialsVerdictBadgeGlyphAndText — každý verdictBadge výstup nesie glyf AJ
// text (AK #288 krok 4: farba nikdy nie je jediný nositeľ významu). Neznáma
// hodnota ⇒ NONE (defenzívne mapovanie, žiadny prázdny badge).
func TestPartialsVerdictBadgeGlyphAndText(t *testing.T) {
	cases := []struct{ verdict, glyph, text string }{
		{"PROVEN", "✓", "PROVEN"},
		{"UNPROVEN", "⚠", "UNPROVEN"},
		{"UNRESOLVED", "?", "UNRESOLVED"},
		{"POTENTIAL_CANDIDATE", "△", "POTENTIAL_CANDIDATE"},
		{"ELIMINATED_ALL", "✕", "ELIMINATED_ALL"},
		{"NONE", "—", "NONE"},
		{"nonsense", "—", "NONE"},
	}
	for _, tc := range cases {
		t.Run(tc.verdict, func(t *testing.T) {
			got := string(verdictBadge(tc.verdict))
			if !strings.Contains(got, tc.glyph) {
				t.Errorf("verdictBadge(%q) = %q, chýba glyf %q", tc.verdict, got, tc.glyph)
			}
			if !strings.Contains(got, tc.text) {
				t.Errorf("verdictBadge(%q) = %q, chýba text %q", tc.verdict, got, tc.text)
			}
			if !strings.Contains(got, "badge") {
				t.Errorf("verdictBadge(%q) = %q, chýba badge trieda", tc.verdict, got)
			}
			if body := guiRenderPartialBlockM7(t, "m7-verdict-badge", tc.verdict); !strings.Contains(body, tc.text) {
				t.Errorf("m7-verdict-badge(%q) = %q, chýba text %q", tc.verdict, body, tc.text)
			}
		})
	}
}

// TestPartialsInvBadge — invBadge kategórie closed/failed/running/none; closed
// nesie tooltip „uzavretá ≠ vyriešená" (uzavretie investigácie nie je dôkaz
// vyriešenia problému). Každá kategória = glyf + text (farba nie je jediný nosič).
func TestPartialsInvBadge(t *testing.T) {
	closed := string(invBadge("closed"))
	if !strings.Contains(closed, "closed ≠ resolved") {
		t.Errorf("invBadge(closed) = %q, chýba tooltip „closed ≠ resolved“", closed)
	}
	if !strings.Contains(closed, "closed") || !strings.Contains(closed, "▪") {
		t.Errorf("invBadge(closed) = %q, očakávame glyf ▪ + text closed", closed)
	}
	for _, st := range []string{"new", "queued", "investigating", "verifying", "stalled"} {
		got := string(invBadge(st))
		if !strings.Contains(got, "running") || !strings.Contains(got, "◐") {
			t.Errorf("invBadge(%q) = %q, očakávame glyf ◐ + text „beží“", st, got)
		}
	}
	for _, st := range []string{"failed", "canceled"} {
		got := string(invBadge(st))
		if !strings.Contains(got, "failed") || !strings.Contains(got, "✕") {
			t.Errorf("invBadge(%q) = %q, očakávame glyf ✕ + text „failed“", st, got)
		}
	}
	for _, st := range []string{"", "unknown"} {
		got := string(invBadge(st))
		if !strings.Contains(got, "none") {
			t.Errorf("invBadge(%q) = %q, očakávame text „žiadna“", st, got)
		}
	}
	// reported = prechodový pred-closed stav (housekeeping <1,5 s, #140) ⇒ closed kategória
	if got := string(invBadge("reported")); !strings.Contains(got, "closed") {
		t.Errorf("invBadge(reported) = %q, očakávame closed kategóriu (prechodový pred-closed stav)", got)
	}
	for _, st := range []string{"closed", "failed", "investigating", ""} {
		if body := guiRenderPartialBlockM7(t, "m7-inv-badge", st); !strings.Contains(body, "badge") {
			t.Errorf("m7-inv-badge(%q) = %q, očakávame badge markup", st, body)
		}
	}
}

// TestPartialsBandTag — bandTag: P1..P4 ⇒ text P1..P4 + trieda band-Pn (D1: UI
// zobrazuje len P1–P4, žiadne "critical"); neznámy band ⇒ „—" (bez badge).
func TestPartialsBandTag(t *testing.T) {
	for _, band := range []string{"P1", "P2", "P3", "P4"} {
		got := string(bandTag(band))
		if !strings.Contains(got, "band-tag") || !strings.Contains(got, "band-"+band) || !strings.Contains(got, ">"+band+"<") {
			t.Errorf("bandTag(%q) = %q, očakávame band-tag + band-%s + text %s", band, got, band, band)
		}
		if body := guiRenderPartialBlockM7(t, "m7-band-tag", band); !strings.Contains(body, band) {
			t.Errorf("m7-band-tag(%q) = %q, chýba text %s", band, body, band)
		}
	}
	if got := string(bandTag("critical")); strings.Contains(got, "band-tag") {
		t.Errorf("bandTag(critical) = %q, očakávame bez badge (neznámy band ⇒ „—“)", got)
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (render assertion riadku problému — hx-trigger="openDetail" prítomný, podmienkový event filter triggera (click + [..]) neprítomný; dôvod: htmx 2.0.11 kompiluje filter cez Function/eval, CSP bez 'unsafe-eval' ho zhodí a guard padá)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
