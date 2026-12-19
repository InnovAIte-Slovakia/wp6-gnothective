// GUI views — akceptačné unit testy (requirement §2.7.5).
//
// Overujeme spustiteľnú akceptanciu frozen-spec S3: (1) viewRenderer načíta a
// cache-uje parse-ované šablóny (layout + view) a renderuje HTML; (2) per-route
// RBAC guard matica rola × view (unauthenticated ⇒ 302 /login; authenticated
// but below ⇒ 403 required_role; dostatočná úroveň ⇒ 200) — rovnaký table-driven
// štýl ako rbac_matrix_test.go; (3) /static assety servírujú vendovaný htmx z
// web.Assets (200 + content-type, NO CDN); (4) /investigations/{id} parse-uje
// {id} path parameter; (5) GUI nemontované ⇒ všetky GUI cesty 404 (seam parita,
// mirror /metrics). Sieť/netreba: session store je in-memory (fake clock),
// žiadny live Keycloak, čisté httptest (frozen-spec MUST NOT).
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// newGUITestServer — montáž s nasadeným GUI (store + flow + renderer). Flow je
// minimálny (len cfg), lebo view testy nevolajú login handlere — stačí non-nil
// aby routesGUI zaregistrovala HTML cesty. Session store = fake clock.
func newGUITestServer(t *testing.T) (*Server, *SessionStore) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, flow, renderer),
		// variant 1: /api-access guide (issuer neprázdny ⇒ viditeľná
		// sekcia aj nav odkaz; produkcia to skladá v guiServerOptions).
		WithAPIAccessInfo("https://issuer.example/realms/ashlin", guiTestAudience))
	// GET /investigations/{id} je od requirement Server-metóda (gui_investigation.go
	// D4): potrebuje čítací seam, inak detail vráti 404 (úprimná absencia, rovnaké
	// správanie ako problem detail pri nil seame). Pre testy rolových matíc a
	// parse-overenie montujeme minimálny seam s guiTestInvestigationID (konkrétne
	// dátové overenia = gui_investigation_test.go s vlastným seamom).
	s.investigations = &fakeInvestigationRead{byID: map[string]InvestigationRow{
		guiTestInvestigationID: {ID: guiTestInvestigationID, State: "reported"},
	}}
	return s, store
}

// guiMint — mintne sedenie danej úrovne (subject prítomný = authenticated) a
// vráti opaque session ID (hodnota cookie). Tokeny server-side (frozen-spec).
func guiMint(t *testing.T, store *SessionStore, level RoleLevel, subject string) string {
	t.Helper()
	id, err := store.Mint(&identity{Subject: subject, Email: subject + "@example.com", Level: level},
		"id-token", "access-token", "refresh-token")
	if err != nil {
		t.Fatalf("session Mint (%s): %v", subject, err)
	}
	return id
}

// guiReq — request s voliteľnou session cookie (prázdna = žiadna session =
// unauthenticated).
func guiReq(t *testing.T, s *Server, method, path, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// guiSpravaFollow — GET starej obrazovky (302 /sprava#<sekcia>) a
// vráti recorder CIELA bez fragmentu (fragment sa na server neposiela).
// Používajú ho testy, ktoré pred konsolidáciou renderovali starú obrazovku
// priamo — obsahové asserty ostávajú tie isté, len sa čítajú na novom mieste
// (/sprava nie je oslabená kontrola, je to nový domov obsahu).
func guiSpravaFollow(t *testing.T, s *Server, path, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	rec := guiReq(t, s, http.MethodGet, path, cookie)
	if rec.Code != http.StatusFound {
		t.Fatalf("GET %s = %d, očakávame 302 (issue #303 legacy redirect /sprava), telo=%s",
			path, rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	target := strings.SplitN(loc, "#", 2)[0]
	if !strings.HasPrefix(target, "/sprava") {
		t.Fatalf("GET %s Location = %q, očakávame /sprava… (konsolidovaná Správa)", path, loc)
	}
	return guiReq(t, s, http.MethodGet, target, cookie)
}

// canonical UUIDv7 pre {id} cesty (pathCanonicalID vyžaduje lowercase UUID,
// inak by handler detailu vrátil 400 — tu je to len skeleton, {id} sa len
// zobrazí, ale kanonický tvar držíme pre budúcu dátovú fázu requirement).
const guiTestInvestigationID = "019a5f47-1d2e-7000-8000-000000000003"

// --- (1) renderer: cache parse OK + render + role-gated nav (UX gate) ---

func TestViewRenderer_LoadTemplatesAndRender(t *testing.T) {
	r := newViewRenderer()
	// 8 view šablón: dashboard/problems/problem_detail (requirement) + investigation
	// (requirement) + reviewqueue (S5) + sprava (UI-18 —
	// konsolidovaná Správa; staré view config/admin/quality sa stali
	// partial-only súbormi sekcií, ich GET routy 302 na /sprava#<sekcia>) +
	// wall (UI-19 — samostatný NOC wall-display dokument `/?wall=1`
	// tá istá per-view množina ako ostatné view, ale bez layout.html chrome) +
	// apiaccess (variant 1 — GET /api-access guide).
	if len(r.cache) != 8 {
		t.Fatalf("cache veľkosť = %d, očakávame 8 view šablón (dashboard/problems/problem_detail/investigation/reviewqueue/sprava/wall/apiaccess)", len(r.cache))
	}

	// dashboard (viewer+) BEZ Payloadu: render s LevelViewer → HTML s layoutom;
	// payload-agnostický render (guiViewData.Payload nil ⇒ sekcie „—", žiadny panic).
	rec := httptest.NewRecorder()
	r.render(rec, "dashboard", guiViewData{Level: int(LevelViewer), Email: "v@example.com", Role: "viewer"})
	if rec.Code != http.StatusOK {
		t.Fatalf("dashboard render status = %d, očakávame 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("dashboard Content-Type = %q, očakávame text/html", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{"Dashboard", "gnothective", "htmx.min.js", "/static/app.css", "/static/app.js"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard render: telu chýba %q (layout/title/assets sa nenačítali)", want)
		}
	}

	// dashboard S Payloadom (requirement data wiring): guiDashboardData so stats +
	// jedným aktívnym P1 riadkom → šablóna vykreslí dáta (nie „—"), times sa
	// formátujú server-side helpermi (guiTime), fingerprint link na detail.
	rec3 := httptest.NewRecorder()
	score := 0.91
	r.render(rec3, "dashboard", guiViewData{Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		Payload: guiDashboardData{
			Stats: &statsResponse{WindowFrom: "2026-09-17T00:00:00Z", WindowTo: "2026-09-24T00:00:00Z",
				Queue: statsQueueDTO{Depth: 3, ConcurrencyLimit: 5}},
			ActiveP1: []ProblemRow{{ID: guiTestInvestigationID, Fingerprint: "fp=prod.api.v1.users",
				State: "active", Severity: "critical", PriorityScore: &score,
				FirstSeen: time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC), RecurrenceCount: 7}},
		}})
	if rec3.Code != http.StatusOK {
		t.Fatalf("dashboard+payload render status = %d, očakávame 200, telo=%s", rec3.Code, rec3.Body.String())
	}
	dbody := rec3.Body.String()
	for _, want := range []string{"active", "critical", "0.91", "2026-09-09 12:00 UTC", "/problems/" + guiTestInvestigationID, "Queue depth"} {
		if !strings.Contains(dbody, want) {
			t.Errorf("dashboard+payload render: telu chýba %q (dáta sa nevykreslili)", want)
		}
	}
	// nil Stats + prázdne P2 → sekcie „—", nie prázdny crash.
	rec4 := httptest.NewRecorder()
	r.render(rec4, "dashboard", guiViewData{Level: int(LevelViewer), Email: "v@example.com", Role: "viewer",
		Payload: guiDashboardData{}})
	if rec4.Code != http.StatusOK {
		t.Fatalf("dashboard+empty render status = %d, očakávame 200", rec4.Code)
	}
	if !strings.Contains(rec4.Body.String(), "—") {
		t.Errorf("dashboard+empty render: chýba — placeholder pre nil seamy")
	}
	// viewer render: nav obsahuje Dashboard/Problems (viewer+), NIE Správu
	// (editor+) — UX gate (server renderuje len rolu-oprávnené prvky). Issue
	// #303/R7: tab Správa mieri na /sprava (nie /config).
	if !strings.Contains(body, `href="/problems"`) {
		t.Errorf("viewer render: chýba viewer+ nav odkaz /problems")
	}
	if strings.Contains(body, `href="/sprava"`) || strings.Contains(body, `href="/config"`) || strings.Contains(body, `href="/admin"`) {
		t.Errorf("viewer render: editor+/admin nav sa NEMÁ renderovať pod viewerom")
	}

	// admin render s LevelAdmin → nav nesie editor+ tab Správa (/sprava, R7);
	// odkaz /admin z nav ZMIZOL (shell v1.2, práve 4 taby) — routa
	// admin ostáva funkčná ako 302 na /sprava#admin. Konsolidovaná
	// obrazovka sa vykreslí (h1 Správa).
	rec2 := httptest.NewRecorder()
	r.render(rec2, "sprava", guiViewData{Level: int(LevelAdmin), Email: "a@example.com", Role: "admin",
		Payload: guiSpravaData{Admin: &guiAdminData{}}})
	body2 := rec2.Body.String()
	if rec2.Code != http.StatusOK {
		t.Fatalf("sprava render status = %d, očakávame 200", rec2.Code)
	}
	for _, want := range []string{`class="page-h1">Admin`, `href="/sprava"`, `data-testid="nav-sprava"`} {
		if !strings.Contains(body2, want) {
			t.Errorf("sprava render: telu chýba %q", want)
		}
	}
	if strings.Contains(body2, `data-testid="nav-admin"`) {
		t.Errorf("sprava render: nav nesie /admin tab (shell v1.2 má práve 4 taby, issue #289)")
	}
}

// --- (1b) template-render smoke: config.html + admin.html viazajú S4 šablónu na
// S1 payload structy (LoadTemplates len PARSE-uje; tento render overí, že mená
// polí .Payload.{Sections,MuteRules,QuorumWarningParts}/{Runtime,Usage,AuditRows,Health}
// existujú a šablóna vykreslí očakávaný obsah — inak by render panicol). ---

func TestViewRenderer_ConfigAdminRenderSmoke(t *testing.T) {
	r := newViewRenderer()
	strptr := func(s string) *string { return &s }

	// config render s populate payload (editor+ ⇒ create form sa vykreslí):
	// overenie že triage sekcia, quorum warning, mute-rule riadok + POST akcie
	// sa vyrenderia z guiConfigData (S1) — žiadny "—" placeholder namiesto dát.
	// Issue #303: stará config obrazovka je sekcia #config konsolidovanej Správy
	// (renderuje sa z guiSpravaData.Config, ten istý markup).
	cfgRec := httptest.NewRecorder()
	r.render(cfgRec, "sprava", guiViewData{
		Level: int(LevelEditor), Email: "e@example.com", Role: "editor",
		Payload: guiSpravaData{Config: &guiConfigData{
			QuorumWarningParts: []string{"quorum: kolízia deterministicky garantovaná"},
			Sections:           []guiConfigSection{{Name: "triage", Doc: `{"x":1}`, UpdatedBy: "e@example.com", UpdatedAt: "2026-09-24T00:00:00Z"}},
			MuteRules: []muteRuleDTO{{
				ID: guiTestInvestigationID, Service: strptr("api"), Flow: nil, Severity: strptr("critical"),
				TTLHours: 24, Permanent: false, CreatedBy: "seed", CreatedAt: "2026-09-24T00:00:00Z",
			}},
		}}})
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("config render status = %d, očakávame 200, telo=%s", cfgRec.Code, cfgRec.Body.String())
	}
	cfgBody := cfgRec.Body.String()
	for _, want := range []string{
		"quorum: kolízia deterministicky garantovaná",                      // QuorumWarning banner (D6)
		`action="/config/triage"`,                                          // section editor POST form
		`action="/config/mute-rules/` + guiTestInvestigationID + `/delete`, // per-row delete
		`action="/config/mute-rules"`,                                      // create form
		"critical", "24", "temporal",                                       // mute-rule row DTO fields
		"&#34;x&#34;", // overlay doc rendered (html-escaped inside textarea)
	} {
		if !strings.Contains(cfgBody, want) {
			t.Errorf("config render: telu chýba %q (S4 šablóna ≠ S1 payload struct?)", want)
		}
	}

	// admin render s populate payload (admin ⇒ všetky karty + create/apply formy):
	// overenie runtime slider, usage tabuľky, audit riadok, outbox badge viazané
	// na guiAdminData (S1). Issue #303: outbox aj admin časť sú sekcie /sprava.
	adminRec := httptest.NewRecorder()
	r.render(adminRec, "sprava", guiViewData{
		Level: int(LevelAdmin), Email: "a@example.com", Role: "admin",
		Payload: guiSpravaData{Admin: &guiAdminData{
			Runtime:   &runtimeProfileDTO{MaxConcurrent: 8, IngestIntervalSeconds: 30, RateLimitPerMinute: 60, Maintenance: false},
			UsageDays: 30,
			Usage: usageReportDTO{
				Days:    []usageDayDTO{{Date: "2026-09-24", Tokens: 1234}},
				ByModel: []usageModelDTO{{Model: "glm-5.3", Tokens: 900}},
				Recent:  []usageRecentDTO{{InvestigationID: guiTestInvestigationID, AgentModel: "glm-5.3", VerifierModel: "ornith-1.5", Tokens: 42, FinishedAt: "2026-09-24T00:00:00Z"}},
			},
			AuditRows: []AuditEntry{{Subject: "a@example.com", Role: "admin", Endpoint: "POST /admin/reprocess", Mutation: "POST"}},
			Health:    &healthResponse{Deps: map[string]string{"db": "up", "llm": "up"}, PendingCount: intPtr(3), OldestPendingSeconds: floatPtr(12.5)},
		}}})
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin render status = %d, očakávame 200, telo=%s", adminRec.Code, adminRec.Body.String())
	}
	adminBody := adminRec.Body.String()
	for _, want := range []string{
		`name="max_concurrent"`,               // runtime slider input
		`action="/admin/runtime"`,             // runtime POST form
		`action="/admin/maintenance"`,         // maintenance POST form
		`action="/admin/reprocess"`,           // reprocess POST form
		"2026-09-24", "glm-5.3", "ornith-1.5", // usage tables
		"POST /admin/reprocess", // audit row endpoint
		"db", "up",              // outbox deps states
	} {
		if !strings.Contains(adminBody, want) {
			t.Errorf("admin render: telu chýba %q (S4 šablóna ≠ S1 payload struct?)", want)
		}
	}
	// big-badge = PendingCount (outbox badge, F-803 D6).
	if !strings.Contains(adminBody, ">3<") {
		t.Errorf("admin render: chýba outbox PendingCount badge (3)")
	}
}

// intPtr / floatPtr — helper pre *int / *float64 literály v render smoke teste
// (healthResponse polia sú pointery, rozlišujú „nesledované" od „nula").
func intPtr(i int) *int           { return &i }
func floatPtr(f float64) *float64 { return &f }

// --- (2) per-route RBAC guard matica (security gate) ---

func TestGUIViews_RoleGateMatrix(t *testing.T) {
	s, store := newGUITestServer(t)
	cookies := map[RoleLevel]string{
		LevelGuest:  guiMint(t, store, LevelGuest, "g"),
		LevelViewer: guiMint(t, store, LevelViewer, "v"),
		LevelEditor: guiMint(t, store, LevelEditor, "e"),
		LevelAdmin:  guiMint(t, store, LevelAdmin, "a"),
	}

	// Riadky matice: cesta × minimálna rola (§2.7.5). Legacy obrazovky
	// nie sú renderované view — pri dostatočnej role vracajú 302
	// na /sprava#<sekcia> (guard LEVEL sa nemení, presun nerozširuje práva);
	// /sprava je nová konsolidovaná obrazovka (viewer+, sekcie sa renderujú per
	// rola vnútri stránky).
	cases := []struct {
		name     string
		path     string
		min      RoleLevel
		redirect string // "" = render 200, inak Location legacy redirectu
	}{
		{"dashboard", "/", LevelViewer, ""},
		{"problems", "/problems", LevelViewer, ""},
		{"investigation", "/investigations/" + guiTestInvestigationID, LevelViewer, ""},
		{"sprava", "/sprava", LevelViewer, ""},
		{"apiaccess", "/api-access", LevelViewer, ""},
		{"config", "/config", LevelEditor, "/sprava#config"},
		{"admin", "/admin", LevelAdmin, "/sprava#admin"},
		{"quality", "/quality", LevelViewer, "/sprava#kvalita"},
	}

	// Stĺpce: caller = {meno, úroveň, cookie ("", ak žiadna session)}.
	callers := []struct {
		name   string
		level  RoleLevel
		cookie string
	}{
		{"unauth", LevelGuest, ""}, // žiadna session
		{"guest", LevelGuest, cookies[LevelGuest]},
		{"viewer", LevelViewer, cookies[LevelViewer]},
		{"editor", LevelEditor, cookies[LevelEditor]},
		{"admin", LevelAdmin, cookies[LevelAdmin]},
	}

	for _, c := range cases {
		for _, cr := range callers {
			rec := guiReq(t, s, http.MethodGet, c.path, cr.cookie)

			if cr.cookie == "" {
				// unauthenticated ⇒ 302 redirect na /login (GUI nemá Bearer 401).
				if rec.Code != http.StatusFound {
					t.Errorf("[%s] caller=%s: status %d, očakávame 302 redirect na /login (unauth)",
						c.name, cr.name, rec.Code)
					continue
				}
				if loc := rec.Header().Get("Location"); loc != "/login" {
					t.Errorf("[%s] caller=%s: Location = %q, očakávame /login", c.name, cr.name, loc)
				}
				continue
			}

			// authenticated: dostatočná úroveň ⇒ 200 (view) alebo 302
			// (legacy redirect), inak 403 required_role.
			if cr.level >= c.min {
				if c.redirect != "" {
					if rec.Code != http.StatusFound {
						t.Errorf("[%s] caller=%s (level=%s): status %d, očakávame 302 (legacy redirect), telo=%s",
							c.name, cr.name, cr.level, rec.Code, rec.Body.String())
						continue
					}
					if loc := rec.Header().Get("Location"); loc != c.redirect {
						t.Errorf("[%s] caller=%s: Location = %q, očakávame %q",
							c.name, cr.name, loc, c.redirect)
					}
					continue
				}
				if rec.Code != http.StatusOK {
					t.Errorf("[%s] caller=%s (level=%s, min=%s): status %d, očakávame 200 (priechod), telo=%s",
						c.name, cr.name, cr.level, c.min, rec.Code, rec.Body.String())
					continue
				}
				if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
					t.Errorf("[%s] caller=%s: Content-Type = %q, očakávame text/html", c.name, cr.name, ct)
				}
				continue
			}
			// below-level ⇒ 403 problem+json required_role (mirror auth.go forbidden).
			if rec.Code != http.StatusForbidden {
				t.Errorf("[%s] caller=%s (level=%s, min=%s): status %d, očakávame 403 (below-role), telo=%s",
					c.name, cr.name, cr.level, c.min, rec.Code, rec.Body.String())
				continue
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Errorf("[%s] caller=%s: 403 Content-Type = %q, očakávame application/problem+json",
					c.name, cr.name, ct)
			}
			if got := decodeProblemMap(t, rec)["required_role"]; got != c.min.String() {
				t.Errorf("[%s] caller=%s: required_role = %v, očakávame %q (below-role)",
					c.name, cr.name, got, c.min.String())
			}
		}
	}
}

// --- (3) statické assety: /static/htmx.min.js 200 + content-type (NO CDN) ---

func TestGUIAssets_ServesHtmx(t *testing.T) {
	s, _ := newGUITestServer(t)
	rec := guiReq(t, s, http.MethodGet, "/static/htmx.min.js", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200 (/static/htmx.min.js), telo=%s", rec.Code, rec.Body.String())
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "javascript") {
		t.Errorf("Content-Type = %q, očakávame javascript (vendovaný htmx.min.js)", ct)
	}
	if len(rec.Body.Bytes()) == 0 {
		t.Error("/static/htmx.min.js má prázdny obsah (embed FS neobsahuje asset)")
	}
	// app.css too (text/css), still 200 — dôkaz že celý web.Assets je servírovaný.
	cssRec := guiReq(t, s, http.MethodGet, "/static/app.css", "")
	if cssRec.Code != http.StatusOK {
		t.Errorf("/static/app.css status = %d, očakávame 200", cssRec.Code)
	}
	if ct := cssRec.Header().Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Errorf("/static/app.css Content-Type = %q, očakávame text/css", ct)
	}
}

// --- (4) /investigations/{id} parse-uje {id} path parameter ---

func TestGUIInvestigation_ParsesID(t *testing.T) {
	s, store := newGUITestServer(t)
	cookie := guiMint(t, store, LevelViewer, "v")
	rec := guiReq(t, s, http.MethodGet, "/investigations/"+guiTestInvestigationID, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávame 200 (viewer priechod), telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), guiTestInvestigationID) {
		t.Errorf("investigation render: telu chýba parse-nutý {id} = %s", guiTestInvestigationID)
	}
}

// --- (5) GUI nemontované ⇒ všetky GUI cesty 404 (seam parita, mirror /metrics) ---

func TestGUI_Unmounted_AllPaths404(t *testing.T) {
	// NewServer BEZ WithWebGUI ⇒ routesGUI early-return ⇒ HTML cesty neregistrované.
	s := NewServer(domain.Config{Version: "test"})
	paths := []string{
		"/", "/problems", "/config", "/admin",
		"/investigations/" + guiTestInvestigationID,
		"/login", "/gui/callback", "/logout", "/static/htmx.min.js",
	}
	for _, p := range paths {
		rec := guiReq(t, s, http.MethodGet, p, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, očakávame 404 (GUI nemontované)", p, rec.Code)
		}
	}
}

// --- (6) requirement: chi precedencia /problems vs /problems/{id} + Server-metódy ---

// TestGUIProblemRoutes_ChiPrecedenceAndServerMethods — overenie (bez čítacích
// seamov, requirement kostra), že chi rozlíši statické /problems (list) od
// parametrického /problems/{id} (detail) — obe rieši Server-metóda (gui_data.go),
// nie 404 "neznáma cesta". s.problems=nil: list degraduje na prázdne Rows (200),
// detail na 404 HTML ("problem data unavailable"); nekanonický {id} → 400
// (pathCanonicalID v detail handleri); guest bez session → 302 (guard pred
// detailom). Dôkaz že presmerovanie viewRenderer-metód na Server-metódy a chi
// precedencia fungujú; plná e2e s fake seamami + UC-08/09/11 = S3.
func TestGUIProblemRoutes_ChiPrecedenceAndServerMethods(t *testing.T) {
	s, store := newGUITestServer(t)
	cookie := guiMint(t, store, LevelViewer, "v")

	// statické /problems → list Server-metóda: viewer → 200 HTML (prázdne Rows).
	recList := guiReq(t, s, http.MethodGet, "/problems", cookie)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /problems = %d, očakávame 200 (list Server-metóda), telo=%s", recList.Code, recList.Body.String())
	}
	if !strings.Contains(recList.Body.String(), "Problems") {
		t.Errorf("GET /problems: chýba problems view obsah")
	}

	// parametrické /problems/{id} → detail Server-metóda: kanonický UUID,
	// s.problems=nil → 404 HTML (route existuje, nie 404 neznáma cesta).
	recDetail := guiReq(t, s, http.MethodGet, "/problems/"+guiTestInvestigationID, cookie)
	if recDetail.Code != http.StatusNotFound {
		t.Fatalf("GET /problems/{id} = %d, očakávame 404 (detail, s.problems nil), telo=%s", recDetail.Code, recDetail.Body.String())
	}
	if !strings.Contains(recDetail.Body.String(), "Problem detail") {
		t.Errorf("GET /problems/{id}: chýba problem_detail view title")
	}

	// nekanonický {id} → 400 (pathCanonicalID v detail handleri, nie v liste).
	recBad := guiReq(t, s, http.MethodGet, "/problems/not-a-uuid", cookie)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("GET /problems/{nekanonické} = %d, očakávame 400 (detail handler), telo=%s", recBad.Code, recBad.Body.String())
	}

	// guest bez session na /problems/{id} → 302 (guard beží pred detailom).
	recGuest := guiReq(t, s, http.MethodGet, "/problems/"+guiTestInvestigationID, "")
	if recGuest.Code != http.StatusFound {
		t.Fatalf("GET /problems/{id} guest = %d, očakávame 302 /login (guard), telo=%s", recGuest.Code, recGuest.Body.String())
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #50 S2/5: newGUITestServer montuje defaultný čítací seam investigácií (fakeInvestigationRead s guiTestInvestigationID) — GET /investigations/{id} je od requirement Server-metóda (gui_investigation.go, D4), bez seamu by vracala 404; role-gate matrix + ParsesID test tak renderujú 200)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #51: config/admin GUI views — S1–S6: TestViewRenderer_ConfigAdminRenderSmoke — config.html/admin.html render z populate guiConfigData/guiAdminData payloadov (sections/mute rules/runtime/usage/audit/health badge), intPtr/floatPtr helperY; overenie že viewRenderer config/admin view set cache + render funguje)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2 P7: TestViewRenderer_ConfigAdminRenderSmoke guiConfigData.QuorumWarning string → QuorumWarningParts []string (kompilácia po reštrukturalizácii poľa; "quorum: kolízia…" assertion ostáva Contains v <li>))

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: cache count 7→8 — nová per-view množina quality.html)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-25: sprava render smoke — assert „<h1>Admin</h1>" → `class="page-h1">Admin` (issue krok 1 predpisuje kompaktný 15 px page-h1 namiesto 28 px h1); assert na Admin nadpis a jeho prítomnosť zostáva, ostatné assertions nezmenené)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
