// GUI end-to-end akceptačné testy (requirement S3 zo 4).
//
// Overujeme spustiteľnú akceptanciu frozen-spec S5 — viazané AC UC-08/09/11 —
// cez CELÝ server (full ServeHTTP router + session middleware + fake čítacie/
// akčné/audit seamy), nie priamo na viewRenderer/handler (na rozdiel od
// gui_views_test.go a gui_actions_test.go). requirement guiMint/guiReq/newGUITestServer
// vzor (session store in-memory, fake clock, žiadny live Keycloak/DB — frozen-spec
// MUST NOT); čítacie seamy recyklované z readcontract_test.go (ctProblemRead/
// ctStatsRead/ctInvestigationRead/ctAnomalyRead), akčné z actions_test.go/
// problemack_test.go (fakeInvestigationActions/fakeProblemAckControl).
//
// Delenie zodpovednosti (aby sa testy nekryli):
//   - gui_views_test.go — per-route RBAC guard matica + render cache (nil seamy);
//   - gui_actions_test.go — guard/error-mapping/redirect unit testy (akčné
//     seamy, čítacie NEmontované → detail po akcii degraduje);
//   - gui_integration_test.go — login→callback→session→dashboard reťazec (OIDC);
//   - TENTO súbor — binding AC UC-08/09/11 e2e: čítacie pohľady renderujú
//     HONESTNÉ dáta z fake seamov (UC-08), query binding sa overuje na fake
//     zaznamenanom ProblemListQuery (UC-09), editor+ mutácie sú auditované a
//     prebiehajú nad namontovanými čítacími seamami (UC-11). Nová pridaná hodnota
//     oproti unit testom: (a) fake-data rendering through the router, (b) query
//     recording assertions, (c) audit seam dispatch pre GUI akcie, (d) render-
//     gating overený cez ServeHTTP s reálnymi dátami (nie priamym render).
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ---- faky + montáž ----------------------------------------------------------

// guiE2EFakeAudit — fake AuditStore: zaznamenáva každú mutáciu SKÔR než handler
// (auditEntry beží pred guardom, pre-write). Overenie že GUI akcie (investigate/
// acknowledge) produkujú audit záznam s pravdivým GUI endpointom (mimo /api/v1,
// frozen-spec F16) a overenou session identitou.
type guiE2EFakeAudit struct {
	entries []AuditEntry
}

func (f *guiE2EFakeAudit) Create(_ context.Context, e AuditEntry) error {
	f.entries = append(f.entries, e)
	return nil
}

func (f *guiE2EFakeAudit) ListRecent(_ context.Context, _ int32, _ *ReadCursor) ([]AuditEntry, error) {
	return f.entries, nil
}

// guiE2EFixture — dátový fixture pre e2e. Berie bohatý ctFixtureDefault a upraví
// prvý problém na aktívny P1 ukotvený na hoste „web-01", aby UC-08 (dashboard
// P1 zoznam) AJ UC-09 (filter entity_host=web-01) ukazovali pravdivý dátový tok
// (konkrétny riadok sa nájde), nie prázdny výsledok.
func guiE2EFixture(t *testing.T) *ctFixture {
	t.Helper()
	f := ctFixtureDefault()
	f.prob.rows[0].State = "active" // explicitne (default už je active)
	f.prob.rows[0].Anchors = json.RawMessage(`[{"type":"host","value":"web-01"}]`)
	f.prob.byID[f.prob.rows[0].ID] = f.prob.rows[0]
	f.prob.byFP[f.prob.rows[0].Fingerprint] = f.prob.rows[0]
	return f
}

// guiE2EServer — full montáž pre e2e: GUI (store + flow + renderer) + všetkých
// 5 čítacích seamov (ctFixture) + akčné seamy (aby sa zaregistrovali POST route)
// + voliteľný audit seam. Injektované hodiny = testT0 (pitfall note: žiadny
// time.Now v asociáciách; dashboard okno aj stats dlaždice sa viažu na testT0).
// Cursor signing key nasadený (WithCursorHMACKey) aby next-cursor bol platný.
func guiE2EServer(t *testing.T, audit AuditStore) (*Server, *SessionStore, *ctFixture, *fakeInvestigationActions, *fakeProblemAckControl) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiE2EFixture(t)
	fa := &fakeInvestigationActions{}
	fac := newFakeProblemAckControl()
	opts := []ServerOption{
		WithWebGUI(store, flow, renderer),
		WithCursorHMACKey(testCursorKey),
		WithAnomalyReader(f.anom),
		WithProblemReader(f.prob),
		WithInvestigationReader(f.inv),
		WithStatsReader(f.st),
		WithInvestigationActions(fa),
		WithProblemAckControl(fac),
	}
	if audit != nil {
		opts = append(opts, WithAuditStore(audit))
	}
	s := NewServer(domain.Config{Version: "test"}, opts...)
	s.now = func() time.Time { return testT0 }
	return s, store, f, fa, fac
}

// guiE2ECursor — extrahuje podpísaný next-cursor z pagination odkazu v HTML
// (problems.html renderuje href="...&cursor=<tok>"; token je base64url, takže
// [A-Za-z0-9_-]+). percentage-safe: berie len hodnotu parametra, nie celé URL.
var guiE2ECursorRe = regexp.MustCompile(`[?&]cursor=([A-Za-z0-9_-]+)`)

func guiE2ECursor(t *testing.T, body string) string {
	t.Helper()
	m := guiE2ECursorRe.FindStringSubmatch(body)
	if len(m) != 2 || m[1] == "" {
		t.Fatalf("pagination: v tele sa nenašiel next-cursor (href s cursor=). telo=%s", body)
	}
	return m[1]
}

// lastCall — posledné zaznamenané ProblemListQuery vo fake seame (e2e overuje
// čo seam dostal z posledného requestu, nie injectovanú hodnotu — pitfall note
// defaulta cesta).
func guiE2ELastProblemQuery(t *testing.T, f *ctFixture) ProblemListQuery {
	t.Helper()
	if len(f.prob.calls) == 0 {
		t.Fatal("ProblemReadProvider.nevolaný: žiadne zaznamenané ProblemListQuery")
	}
	return f.prob.calls[len(f.prob.calls)-1]
}

// ---- UC-08: návšteva triage výstupu cez GUI ---------------------------------

// UC-08: viewer GET / → 200, telo nesie HONESTNÉ dáta z fake seamov (Queue depth
// 7, denná dlaždica 2026-09-09 s novými problémami, aktívny P1 riadok s fingerprint
// web-01) aj nadpisy pohľadu. Seamy data-true: žiadne falošné nuly.
func TestGUIE2E_UC08_ViewerDashboardRendersFakeData(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard = %d, očakávame 200 (viewer priechod), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("dashboard Content-Type = %q, očakávame text/html", ct)
	}
	body := rec.Body.String()
	// nadpis pohľadu + layout assety (UI-21: h1 nesie.sr-only —
	// text aj landmark zostávajú, vizuálny 58 px nadpis ide preč; asercia je
	// rovnako striktná, len s presným novým markupom)
	for _, want := range []string{`<h1 class="sr-only">Dashboard</h1>`, "gnothective", "htmx.min.js"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard: telu chýba %q", want)
		}
	}
	// honest stats z fake seamu: Queue depth 7, concurrency limit 4 (Capacity.MaxConcurrent)
	if !strings.Contains(body, "Queue depth") || !strings.Contains(body, ">7<") {
		t.Errorf("dashboard: chýba fake Queue depth = 7 (stats seam sa nepoužil), telo=%s", body)
	}
	// denná dlaždica v 7-dňovom okne (testT0 = 2026-09-09) s novými problémami
	if !strings.Contains(body, "2026-09-09") {
		t.Errorf("dashboard: chýba denná štatistická dlaždica 2026-09-09 (okno viazané na hodiny)")
	}
	// aktívny P1 riadok z ListProblems{Band:P1,State:active}: zobrazený fingerprint
	// (anchor web-01 je skrytý JSON, viditeľný až v detaile) — dôkaz že P1 sekcia
	// renderuje konkrétny nájdený riadok, nie placeholder.
	if !strings.Contains(body, "fp-alpha") {
		t.Errorf("dashboard: chýba aktívny P1 riadok s fingerprint fp-alpha (fake ProblemRead), telo=%s", body)
	}
	if !strings.Contains(body, "Active P1") {
		t.Errorf("dashboard: chýba nadpis sekcie Active P1")
	}
	// seam skutočne dostal P1/active dopyt (dáta sa neodkiaľ iniaľ); dashboard
	// volá ListProblems pre P1 aj P2, takže overujeme že aspoň jedna P1/active
	// výzva existuje (nie len posledná = P2).
	found := false
	for _, cq := range f.prob.calls {
		if cq.Band == "P1" && cq.State == "active" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("dashboard P1 sekcia: seam nedostal žiadny ProblemListQuery{Band:P1,State:active} (calls=%+v)", f.prob.calls)
	}
}

// UC-08: viewer GET /problems → 200, telo obsahuje fake riadky (fingerprinty).
func TestGUIE2E_UC08_ViewerProblemsRendersFakeRows(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// nadpis pohľadu (UI-22: h1 nesie.sr-only — text aj landmark
	// zostávajú, vizuálny 41 px nadpis ide preč; asercia je rovnako striktná,
	// len s presným novým markupom — rovnaký vzor ako UC-08 prehľadu v #316)
	if !strings.Contains(body, `<h1 class="sr-only">Problems</h1>`) {
		t.Errorf("problems: chýba nadpis Problems")
	}
	// fake riadky: aspoň dva fingerprinty z fixture (fp-alpha, fp-beta)
	for _, want := range []string{"fp-alpha", "fp-beta"} {
		if !strings.Contains(body, want) {
			t.Errorf("problems: telu chýba fake riadok %q (dáta z ProblemRead seamu)", want)
		}
	}
	// filter formulár echo-back (prázdny = čisté pole) — dôkaz že view viaže query
	if !strings.Contains(body, `name="priority"`) || !strings.Contains(body, `name="entity_host"`) {
		t.Errorf("problems: chýba filter formulár (state/flow/entity_host/priority/since/sort)")
	}
}

// UC-08: viewer GET /problems/{id} → 200 s ukotveniami + korelačnou kopou +
// výskytmi vykreslenými z fake seamov (anomalies.ListOccurrences DESC).
func TestGUIE2E_UC08_ViewerProblemDetailRendersFromFakes(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")
	id := ctProblemID(0)

	rec := guiReq(t, s, http.MethodGet, "/problems/"+id, viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems/{id} = %d, očakávame 200 (detail), telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Problem detail") {
		t.Errorf("detail: chýba nadpis Problem detail")
	}
	// jadro problému (GetProblem): id + fingerprint
	if !strings.Contains(body, id) {
		t.Errorf("detail: telu chýba kanonické id %s", id)
	}
	// ukotvenia z decodeAnchors(row.Anchors) — host web-01
	if !strings.Contains(body, "web-01") {
		t.Errorf("detail: chýba ukotvenie web-01 (anchors z ProblemRead seamu)")
	}
	// korelačná kopa z ClustersForProblem s member_count (ClusterMemberCount = 2
	// z fixture members) a kategóriou — pravdivý výstup sekundárnych detail-seamov.
	if !strings.Contains(body, "Correlation clusters") {
		t.Errorf("detail: chýba sekcia Correlation clusters (ClustersForProblem seam)")
	}
	// Normatívne <dl class="kv"> (manual §4.2, closes #125 nález 4): label je <dt>,
	// hodnota je priamy text <dd> (hodnota ostáva raw, už nie <span> obalená).
	if !strings.Contains(body, "Members</dt><dd>2</dd>") {
		t.Errorf("detail: chýba member_count = 2 (ClusterMemberCount, <dt>Members</dt><dd>2</dd>), telo=%s", body)
	}
	if !strings.Contains(body, "Category</dt><dd>network</dd>") {
		t.Errorf("detail: chýba kategória kopy \"network\" (Category <dt>, raw <dd> text), telo=%s", body)
	}
	// posledné výskyty z anomalies seamu (fp-alpha má 4 výskyty)
	if !strings.Contains(body, "Last occurrences") {
		t.Errorf("detail: chýba sekcia Last occurrences (anomalies.ListOccurrences seam)")
	}
}

// UC-08: neznámy problém (kanonický UUID mimo fixture) → 404 HTML stránka, nie
// crash ani 200 s prázdnym detailom.
func TestGUIE2E_UC08_UnknownProblemID404HTML(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")
	unknown := "019a5f47-1d2e-7a4c-9f60-0000000000ff"

	rec := guiReq(t, s, http.MethodGet, "/problems/"+unknown, viewer)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /problems/{unknown} = %d, očakávame 404 HTML stránka, telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("404 detail Content-Type = %q, očakávame text/html (GUI HTML-first, nie problem+json)", ct)
	}
	if !strings.Contains(rec.Body.String(), "problem not found") {
		t.Errorf("404 detail: telu chýba dôvod \"problem not found\" (Err banner)")
	}
}

// UC-08: guest (žiadna session cookie) → GET / aj GET /problems vracajú 302
// /login (GUI nemá Bearer 401 — divák sa posiela na PKCE login).
func TestGUIE2E_UC08_GuestRedirectsToLogin(t *testing.T) {
	s, _, _, _, _ := guiE2EServer(t, nil)

	for _, path := range []string{"/", "/problems"} {
		rec := guiReq(t, s, http.MethodGet, path, "")
		if rec.Code != http.StatusFound {
			t.Fatalf("GET %s guest = %d, očakávame 302 /login (unauth), telo=%s", path, rec.Code, rec.Body.String())
		}
		if loc := rec.Header().Get("Location"); loc != "/login" {
			t.Errorf("GET %s guest: Location = %q, očakávame /login", path, loc)
		}
	}
}

// UC-08: below-role regresia — viewer NEmôže na /config (editor+), 403
// required_role (guiGuard matica; pokryté aj v gui_views_test, tu e2e overenie
// cez full router s namontovanými seamami).
func TestGUIE2E_UC08_ViewerConfigForbidden403(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/config", viewer)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /config viewer = %d, očakávame 403 (below-role editor+), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("viewer /config 403 Content-Type = %q, očakávame application/problem+json", ct)
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("viewer /config 403: required_role = %v, očakávame \"editor\"", got)
	}
}

// ---- UC-09: filter / sort / paginácia viazaná do ProblemListQuery -----------

// UC-09: GET /problems?priority=P1&state=active&sort=first_seen_at&entity_host=
// web-01 → 200 A fake ProblemRead seam dostal ProblemListQuery{Band:"P1",
// State:"active", Ascending:true, EntityHost:"web-01"} (ascending = first_seen_at
// bez "-" prefixu, lebo ParseSort pozná len pole nie „asc"/"desc" kľúčové slovo).
// Assertion štýl mirror readcontract_problems_test.go:110-119 (na fake.calls).
func TestGUIE2E_UC09_FilterSortBindingOnFakeSeam(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet,
		"/problems?priority=P1&state=active&sort=first_seen_at&entity_host=web-01", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems (filtre) = %d, očakávame 200 (valid query), telo=%s", rec.Code, rec.Body.String())
	}
	q := guiE2ELastProblemQuery(t, f)
	if q.Band != "P1" {
		t.Errorf("seam Band = %q, očakávame \"P1\" (z priority=P1)", q.Band)
	}
	if q.State != "active" {
		t.Errorf("seam State = %q, očakávame \"active\" (zo state=active)", q.State)
	}
	if q.EntityHost != "web-01" {
		t.Errorf("seam EntityHost = %q, očakávame \"web-01\" (z entity_host=web-01)", q.EntityHost)
	}
	if !q.Ascending {
		t.Errorf("seam Ascending = %v, očakávame true (sort=first_seen_at bez prefixu = asc)", q.Ascending)
	}
	// web-01 filter skutočne nájde riadok (pravdivý výsledok, nie prázdno): jediný
	// problém s anchor host=web-01 (rows[0]) má fingerprint fp-alpha, ten sa v
	// liste zobrazí; ostatné riadky filter odmietne.
	if !strings.Contains(rec.Body.String(), "fp-alpha") {
		t.Errorf("problems filter entity_host=web-01: telu chýba vyfiltrovaný riadok fp-alpha, telo=%s", rec.Body.String())
	}
}

// UC-09: neplatný band priority=P9 → 400 HTML stránka s menovanými povolenými
// hodnotami (nie problem+json — GUI je HTML-first; Err banner).
func TestGUIE2E_UC09_InvalidPriorityBand400(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems?priority=P9", viewer)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /problems?priority=P9 = %d, očakávame 400 (neznámy band), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "P1") || !strings.Contains(rec.Body.String(), "P4") {
		t.Errorf("400 band: telu chýbajú povolené hodnoty P1..P4 (hint), telo=%s", rec.Body.String())
	}
	// 400 banner (Err), nie problem+json — GUI je HTML-first.
	if !strings.Contains(rec.Body.String(), "Invalid query") {
		t.Errorf("400 band: očakávame HTML Err banner (Invalid query), telo=%s", rec.Body.String())
	}
}

// UC-09: neplatný since (nie RFC 3339) → 400 HTML s dôvodom „since".
func TestGUIE2E_UC09_InvalidSince400(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems?since=not-a-date", viewer)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /problems?since=not-a-date = %d, očakávame 400 (zlý since), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "since") {
		t.Errorf("400 since: telu chýba dôvod viazaný na since, telo=%s", rec.Body.String())
	}
}

// UC-09: paginácia — strana s next-cursorom vykreslí „Next" odkaz s zakódovaným
// cursorom (percentage-safe extrakcia); druhá strana s „cursor=" dekóduje after
// a pošle ho seamu (fake dostane After != nil).
func TestGUIE2E_UC09_PaginationNextCursorAndAfterDecoded(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	// strana 1 s limit=2 (sentinel 3 → 4 riadky fixture → hasMore, next-cursor).
	rec1 := guiReq(t, s, http.MethodGet, "/problems?limit=2", viewer)
	if rec1.Code != http.StatusOK {
		t.Fatalf("problems strana 1 = %d, očakávame 200, telo=%s", rec1.Code, rec1.Body.String())
	}
	if !strings.Contains(rec1.Body.String(), "Next") {
		t.Fatalf("strana 1: telu chýba Next pagination odkaz (hasMore=true), telo=%s", rec1.Body.String())
	}
	cursor := guiE2ECursor(t, rec1.Body.String())

	// strana 2: cursor z URL späť do seamu → fake dostane After != nil.
	rec2 := guiReq(t, s, http.MethodGet, "/problems?limit=2&cursor="+cursor, viewer)
	if rec2.Code != http.StatusOK {
		t.Fatalf("problems strana 2 = %d, očakávame 200 (platný dekódovaný cursor), telo=%s", rec2.Code, rec2.Body.String())
	}
	q := guiE2ELastProblemQuery(t, f)
	if q.After == nil {
		t.Errorf("strana 2: seam dostal After = nil, očakávame dekodovaný kurzor (!= nil) z cursor=%s", cursor)
	}
}

// ---- UC-11: acknowledge / investigate (editor+), audit ----------------------

// UC-11: editor POST /problems/{id}/investigate (admin referer /problems) → 303
// späť na /problems A seam TriggerInvestigation volaný s correct ID A audit
// záznam s GUI endpointom (mimo /api/v1) + session identitou.
func TestGUIE2E_UC11_EditorInvestigate303WithAudit(t *testing.T) {
	audit := &guiE2EFakeAudit{}
	s, store, _, fa, _ := guiE2EServer(t, audit)
	editor := guiMint(t, store, LevelEditor, "e")
	id := ctProblemID(0)
	path := "/problems/" + id + "/investigate"

	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost/problems", "localhost")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("editor investigate = %d, očakávame 303 (úspech), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/problems" {
		t.Errorf("Location = %q, očakávame /problems (referer=list)", loc)
	}
	// seam dostal problémové ID (handler ho posunul až do seamu).
	if len(fa.triggerCalls) != 1 || fa.triggerCalls[0] != id {
		t.Errorf("triggerCalls = %v, očakávame [%q] (id pushnuté do InvestigationActions seamu)", fa.triggerCalls, id)
	}
	// audit: pre-write záznam s pravdivým GUI endpointom + overenou identitou.
	if len(audit.entries) != 1 {
		t.Fatalf("audit entries = %d, očakávame 1 (GUI investigate auditovaný)", len(audit.entries))
	}
	e := audit.entries[0]
	if e.Endpoint != endpointGUIProblemInvestigate {
		t.Errorf("audit Endpoint = %q, očakávame %q (GUI route mimo /api/v1)", e.Endpoint, endpointGUIProblemInvestigate)
	}
	if e.Mutation != http.MethodPost {
		t.Errorf("audit Mutation = %q, očakávame POST", e.Mutation)
	}
	if e.Subject != "e" || e.Role != "editor" {
		t.Errorf("audit identita = subject=%q role=%q, očakávame e/editor (session identita)", e.Subject, e.Role)
	}
}

// UC-11: editor POST /problems/{id}/acknowledge (ttl_hours=24, note=ops quiet)
// → 303 A seam Acknowledge volaný (kind "problem", ttl 24) A auditovaný.
func TestGUIE2E_UC11_EditorAcknowledge303TTL24WithAudit(t *testing.T) {
	audit := &guiE2EFakeAudit{}
	s, _, _, _, fac := guiE2EServer(t, audit)
	id := ctProblemID(0)
	path := "/problems/" + id + "/acknowledge"

	form := "ttl_hours=24&note=ops+quiet"
	rec := formAction(t, s, path, form, "http://localhost/problems/"+id)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("editor acknowledge = %d, očakávame 303 (úspech), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/problems/"+id {
		t.Errorf("Location = %q, očakávame /problems/%s (referer=detail)", loc, id)
	}
	// seam dostal kind "problem" + ttl 24.
	if fac.lastAck.Kind != ackKindProblem {
		t.Errorf("seam kind = %q, očakávame %q", fac.lastAck.Kind, ackKindProblem)
	}
	if fac.lastAck.TTLHours != 24 {
		t.Errorf("seam ttl = %d, očakávame 24", fac.lastAck.TTLHours)
	}
	if len(fac.ackCalls) != 1 || fac.ackCalls[0] != id {
		t.Errorf("ackCalls = %v, očakávame [%q] (id pushnuté do ProblemAckControl seamu)", fac.ackCalls, id)
	}
	// audit: GUI acknowledge záznam.
	if len(audit.entries) != 1 {
		t.Fatalf("audit entries = %d, očakávame 1 (GUI acknowledge auditovaný)", len(audit.entries))
	}
	if audit.entries[0].Endpoint != endpointGUIProblemAcknowledge {
		t.Errorf("audit Endpoint = %q, očakávame %q", audit.entries[0].Endpoint, endpointGUIProblemAcknowledge)
	}
}

// UC-11: editor POST ack ttl_hours=200 (> max 168) → 422 s hintom „168".
func TestGUIE2E_UC11_AckTTLTooLong422Hint(t *testing.T) {
	s, _, _, _, _ := guiE2EServer(t, nil)
	path := "/problems/" + ctProblemID(0) + "/acknowledge"

	rec := formAction(t, s, path, "ttl_hours=200", "http://localhost/problems/"+ctProblemID(0))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ack ttl=200 = %d, očakávame 422 (ttl too long), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "168") {
		t.Errorf("422 ack: telu chýba hint maximum 168, telo=%s", rec.Body.String())
	}
}

// UC-11: editor POST investigate na problém kde fake spustí anti-redundanciu →
// 429 renderovaná stránka (banner + Retry-After), nie 200.
func TestGUIE2E_UC11_InvestigateAntiRedundancy429Page(t *testing.T) {
	s, store, _, fa, _ := guiE2EServer(t, nil)
	editor := guiMint(t, store, LevelEditor, "e")
	id := ctProblemID(0)
	path := "/problems/" + id + "/investigate"
	fa.triggerErr = NewTriggerAntiRedundancy(id, 30*time.Second)

	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost/problems/"+id, "localhost")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("investigate anti-redundancy = %d, očakávame 429, telo=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("429 Retry-After = %q, očakávame \"30\"", got)
	}
	// detail stránka späť (referer=detail) s bannerom (problem detail title prítomný)
	body := rec.Body.String()
	if !strings.Contains(body, "already running") {
		t.Errorf("429 render: telu chýba banner \"already running\", telo=%s", body)
	}
	if !strings.Contains(body, "Problem detail") {
		t.Errorf("429 render: očakávame problem_detail stránku späť (referer=detail)")
	}
}

// UC-11: viewer POST investigate → 403 (below-role) A guard beží PO audite, takže
// pokus je napriek 403 auditovaný (pre-write, subject=viewer) — over-audit tradeoff.
func TestGUIE2E_UC11_ViewerInvestigate403StillAudited(t *testing.T) {
	audit := &guiE2EFakeAudit{}
	s, store, _, _, _ := guiE2EServer(t, audit)
	viewer := guiMint(t, store, LevelViewer, "v")
	path := "/problems/" + ctProblemID(0) + "/investigate"

	rec := guiActionReq(t, s, http.MethodPost, path, viewer, "", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer investigate = %d, očakávame 403 (below-role editor+), telo=%s", rec.Code, rec.Body.String())
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
		t.Errorf("viewer investigate 403: required_role = %v, očakávame \"editor\"", got)
	}
	// guard beží vnútri handlera (po audite) → pokus sa zapíše ako pre-write audit.
	if len(audit.entries) != 1 {
		t.Fatalf("audit entries = %d, očakávame 1 (audit pre-write pred guardom), entries=%+v", len(audit.entries), audit.entries)
	}
	if audit.entries[0].Subject != "v" || audit.entries[0].Role != "viewer" {
		t.Errorf("audit identita = subject=%q role=%q, očakávame v/viewer (audované pred 403 guardom)", audit.entries[0].Subject, audit.entries[0].Role)
	}
}

// UC-11: guest (žiadna session) POST investigate → 302 /login (GUI nemá Bearer
// 401).
func TestGUIE2E_UC11_GuestInvestigate302(t *testing.T) {
	s, _, _, _, _ := guiE2EServer(t, nil)
	path := "/problems/" + ctProblemID(0) + "/investigate"

	rec := guiActionReq(t, s, http.MethodPost, path, "", "", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("guest investigate = %d, očakávame 302 /login (unauth), telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest 302 Location = %q, očakávame /login", loc)
	}
}

// UC-11: render-gating overený cez full ServeHTTP s reálnymi dátami — viewer GET
// detail neobsahuje action formulár ({{ if ge .Level 2 }}), editor GET detail
// formulár obsahuje. C4: render-gating (UX) + server guard (security) nezávislé.
func TestGUIE2E_UC11_RenderGatingThroughRouterViewerVsEditor(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	id := ctProblemID(0)
	detailPath := "/problems/" + id

	viewer := guiMint(t, store, LevelViewer, "v")
	editor := guiMint(t, store, LevelEditor, "e")

	// viewer: stránka detailu NEmá action formulár (render-gating UX).
	recV := guiReq(t, s, http.MethodGet, detailPath, viewer)
	if recV.Code != http.StatusOK {
		t.Fatalf("viewer detail = %d, očakávame 200, telo=%s", recV.Code, recV.Body.String())
	}
	if strings.Contains(recV.Body.String(), detailPath+"/investigate") {
		t.Errorf("viewer detail: action formulár sa NEMÁ renderovať pod viewerom (render-gating {{ if ge .Level 2 }})")
	}

	// editor: stránka detailu MÁ action formulár (investigate POST cieľ prítomný).
	recE := guiReq(t, s, http.MethodGet, detailPath, editor)
	if recE.Code != http.StatusOK {
		t.Fatalf("editor detail = %d, očakávame 200, telo=%s", recE.Code, recE.Body.String())
	}
	if !strings.Contains(recE.Body.String(), detailPath+"/investigate") {
		t.Errorf("editor detail: chýba investigate action formulár (render-gating zlyhal)")
	}
	if !strings.Contains(recE.Body.String(), detailPath+"/acknowledge") {
		t.Errorf("editor detail: chýba acknowledge action formulár (render-gating zlyhal)")
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (UI-21: UC-08 asercia nadpisu prehľadu — h1 nesie.sr-only, text "Dashboard" zostáva; rovnaká striktnosť, len presný nový markup)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-22: UC-08 asercia nadpisu Problémov — h1 nesie.sr-only, text "Problems" zostáva; rovnaká striktnosť, len presný nový markup — vzor #316)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
