// GUI views — viewRenderer (per-view template set cache, LoadTemplates fail-fast,
// render/renderStatus) + role-gate tabuľka guiViewMinRole; čítacie pohľady
// (dashboard/problems/detail) AJ config/admin views sú Server-metódy (gui_data.go,
// gui_config_admin.go, requirements, #51; §2.7.5 + §2.7.4
// „RBAC dvojitá kontrola"). Pôvodné placeholdre viewRenderer.handleConfig/
// handleAdmin odstránené (requirement, pitfall note) — guard presunutý do
// guiActionGuardLevel (gui_config_admin.go), guiActionGuard ostal tenká delegácia.
//
// Prečo per-view template set (nie jedna spoločná množina): každá view
// šablóna (dashboard/problems/.../admin) definuje vlastné {{ define "title" }}
// a {{ define "body" }} a volá {{ template "layout" . }}. Keby sa všetky parse-li
// do JEDNEJ template.Template, posledná definícia „title"/„body" by prepísala
// predchádzajúce (last-wins kolízia) — preto viewRenderer parse-uje layout +
// jednu view do vlastnej množiny (cache), čím je každá view samostatná a zdieľa
// layout (overené empiricky v S3; single shared set = redná bunka matice).
//
// DVOJITÁ RBAC KONTROLA: handler-level guard je BEZPEČNOSTNÁ
// vrstva (unauthenticated ⇒ redirect /login; authenticated-but-below ⇒ 403
// required_role, mirror auth.go forbidden). Render-gating navigácie v layout.html
// je UX vrstva (server renderuje len rolu-oprávnené prvky). Podkladové dátové
// seams (/api/v1) prekontrolujú rolu znovu; čítacie seamy zapája GUI read-view
// requirement (gui_data.go: handleGUIDashboard/handleGUIProblems/handleGUIProblemDetail).
//
// VRSTVENIE (§4.5): viewRenderer nepozná store ani config — templates
// FS mu dodá kompozičný koreň cez web.Templates (S4 wiring, WithWebGUI). Handery
// vracajú buď html (200), RFC 9457 problem+json (403, server.go writeAuthProblem),
// alebo 302 redirect (401-ekvivalent pre GUI = /login).
package api

import (
	"html/template"
	"io/fs"
	"net/http"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/web"
)

// guiViewMinRole — minimálna rola pre každú GUI view (§2.7.5)
// / = viewer+, /problems = viewer+, /investigations/{id} = viewer+,
// /review-queue = viewer+ (akcie gated server-side na editor+),
// sprava = viewer+ (UI-18: konsolidovaná Správa; sekcie sa
// renderujú per rola — #kalibracia/#kvalita viewer+, #config editor+,
// #outbox/#admin admin, pozri guiSpravaPayload), /config = editor+,
// /admin = admin. Kanonická tabuľka pre handler-level guard aj pre testovaciu
// maticu.
//
// POZOR: kľúče "config"/"admin"/guiQualityView už NIE sú
// renderované view (staré obrazovky sú partial-only, ich GET routy 302 na
// /sprava#<sekcia>, gui_sprava.go), ale tabuľka ich drží ako GUARD LEVEL
// legacy redirectov a standalone /partials rout (mute-rules-table,
// config-sections, admin-runtime, admin-maintenance) — presun obrazovky
// nesmie zmeniť práva.
var guiViewMinRole = map[string]RoleLevel{
	"dashboard":        LevelViewer,
	"problems":         LevelViewer,
	"investigation":    LevelViewer,
	guiReviewQueueView: LevelViewer,
	guiQualityView:     LevelViewer,
	guiSpravaView:      LevelViewer,
	// apiaccess — variant 1: návod na token pre VŠETKY prihlásené roly
	// (viewer+); UI token nevydáva, auth issuer rozhoduje o viditeľnosti.
	guiAPIAccessView: LevelViewer,
	"config":         LevelEditor,
	"admin":          LevelAdmin,
}

// guiViewData — dáta spoločné pre každú view (layout ich číta: nav gating +
// role-gutter). Level je číselný (int) aby text/template {{ if ge .Level N }}
// fungoval bez typových konverzií; Role je kanonické meno úrovne do guttera.
// Payload je pohľad-špecifický struct (guiDashboardData/guiProblemsData/...),
// ktorý requirement handlere skladajú zo seamov; layout ho nečíta, číta ho až
// konkrétna view šablóna cez {{ .Payload.<pole> }} (D1, viewRenderer dátovo
// agnostický — drží len Level/Email/Role/InvestigationID).
type guiViewData struct {
	Level      int
	Email      string
	Role       string
	Theme      string       // vizuálna téma z cookie (dark/light), default "dark" (D3, decision record D-A)
	View       string       // identita aktuálnej view pre aria-current (D1, guiViewFromPath); layout zvýrazní aktívny odkaz
	HealthChip HealthStatus // health chip v navigácii (D2, F-803): Deps + outbox z HealthStatusProvider.HealthStatus(); guiGuard choke point; layout renderí chip server-side (0 JS, M3). Layout číta cez {{ template "navHealthChip" .HealthChip }}
	NavCounts  guiNavCounts // počty v navigácii (UI-4): pravdivý pending počet fronty revízie; guiGuard choke point (COUNT(*) z ReviewQueueControl.PendingCount)
	// APIAccess —: true len keď je auth namontovaný (issuer neprázdny).
	// Layout podľa neho renderuje nav odkaz /api-access; bez auth je odkaz AJ
	// sekcia skrytá (úprimná absencia). guiGuard choke point.
	APIAccess       bool
	InvestigationID string // len investigation view: {id} path parameter
	Payload         any    // pohľad-špecifické dáta (requirement), layout nečíta
	// Panel — bočný panel detailu problému (UI-9). Žije na úrovni
	// view (nie v Payload), lebo ho renderuje ZDIEĽANÝ block "detailPanel"
	// (partials.html) pre obe cesty: /problems (mount v problems.html) aj
	// /problems/{id} (deep-link). Detail.Problem nil ⇒ panel zatvorený (hidden).
	Panel guiProblemPanelData
}

// guiProblemPanelData — dáta bočného panela detailu problému (UI-9
// P-2 fallback §7.3). Level = render-gating akcií (Investigate/Acknowledge/Mute
// sú editor+, mirror detail stránky), Detail = jadro detailu (Problem, Anchors,
// Investigations + LastInvestigation/ReviewID pre inline verdikt a ⚑ odkaz).
// Panel je zámerne BEZ SSE — live dáta až po re-selekte (fallback §7.3).
type guiProblemPanelData struct {
	Level  int
	Detail guiProblemDetailData
}

// themeCookieName — kanonické meno cookie pre vizuálnu tému (D3). Iba GUI,
// NIE HttpOnly: číta ju server pri skladaní guiViewData (guiGuard/guiActionGuardLevel),
// zapisuje ju handleGUIThemeToggle. Hodnoty "dark"/"light", inak/absent ⇒ "dark".
const themeCookieName = "theme"

// GUI partial HTTP hlavičky (S1192: "Content-Type" + "text/html; charset=utf-8"
// ×7 kód, extrahované do konštánt).
const (
	headerContentType  = "Content-Type"
	guiHTMLContentType = "text/html; charset=utf-8"

	// Fronta revízie fragment hlášky (UI-12): rovnaký text kreslia
	// tri fragment rendery (reviewQueueNext, reviewQueueRows/Focus, load-more
	// rozhodnutie) — konštanta drží sonar go:S1192 pokojné (3× literal).
	guiReviewQueueFragNotLoaded = "review queue fragment not loaded"
	guiReviewQueueFragRenderErr = "review queue fragment render error"
	// headerHXTrigger — htmx response hlavička (G1): spúšťa client-side
	// eventy po swape (https://htmx.org/reference/#response_headers). guiHXTrigger
	// ju nastavuje na JSON objekte {"<event>": true} (hodnota ignorovaná, dôležité
	// meno eventu).
	headerHXTrigger = "HX-Trigger"
)

// GUI inline-refresh event mená (G1, D1): fixné ASCII konštanty, ktoré
// handler nastaví cez guiHXTrigger (HX-Trigger hlavička) a section listener počúva
// cez hx-trigger="<meno> from:body". Single source of truth miera: grep-om overené
// že každý event v šablóne (partials.html/config.html/admin.html) má zodpovedajúcu
// konštantu a call-site (pitfall note unique anchors).
const (
	guiEventRefreshProblems         = "refreshProblems"
	guiEventRefreshMuteRules        = "refreshMuteRules"
	guiEventRefreshConfigSection    = "refreshConfigSection"
	guiEventRefreshAdminRuntime     = "refreshAdminRuntime"
	guiEventRefreshAdminMaintenance = "refreshAdminMaintenance"
)

// guiHXTrigger — nastaví HX-Trigger response hlavičku pre htmx inline refresh
// (G1, D1): JSON objekt {"<event>": true} (htmx 2.0.11 akceptuje JSON
// hodnota ignorovaná, podstatné je meno eventu). Volané v SUCCESS HTMX vetvách
// mutujúcich handlerov PRED renderToast — hlavička MUSÍ byť nastavená skôr než
// WriteHeader (inak sa stratí, content-type parita). Po swape toestu do #toast-stack
// htmx odpáli <event> na swap-target (#toast-stack, bubbluje na body); section
// listener (hx-trigger="<event> from:body" + hx-get=partial + hx-swap=outerHTML)
// chyti bubblujúci event, znovu načíta partial a nahradí mutovanú sekciu čerstvými
// dátami (inline refresh bez reloadu, pattern dual-response zachovaný
// ne-htmx vetva ostáva 303 a hlavičku nedostane). event = fixná konštanta per
// call-site (ASCII alnum, žiadny user-vstup → žiadna injekcia do JSON kľúča).
func guiHXTrigger(w http.ResponseWriter, event string) {
	w.Header().Set(headerHXTrigger, `{"`+event+`":true}`)
}

// guiThemeFromRequest — téma z request cookie; akceptuje iba "dark"/"light",
// všetko ostatné (nezáujem, neznáma hodnota, chybná cookie) ⇒ "dark" default
// (D3, decision record D-A: absence ⇒ dark; FOUC-voľba server-render). Volané v
// oboch choke pointoch čo skladajú guiViewData (guiGuard tu, guiActionGuardLevel
// v gui_config_admin.go), aby layout mal data-theme na oboch cestách (view aj
// mutačný POST re-render).
func guiThemeFromRequest(r *http.Request) string {
	if c, err := r.Cookie(themeCookieName); err == nil && c != nil {
		switch c.Value {
		case "light", "dark":
			return c.Value
		}
	}
	return "dark"
}

// viewRenderer — cache parse-ovaných GUI šablón (layout + jedna view per set).
// Parse prebieha raz pri konštrukcii (LoadTemplates), render opätovne používa
// tú istú *template.Template (žiadny per-request re-parse). Fail-fast: parse
// chyba ⇒ panic pri konštrukcii (option-construction time, mirror docs.go
// mustDocsuiRoot) — ticho renderovať rozbitú šablónu by bola illúzia funkčnej
// view (kultúra requirement).
type viewRenderer struct {
	// cache — kľúč = view meno (dashboard/problems/investigation/config/admin),
	// hodnota = template set (layout + daná view + nav_health.html block).
	cache map[string]*template.Template
	// file — view meno ⇒ názov šablóny na ExecuteTemplate (base name súboru).
	file map[string]string
	// navHealth — samostatná template-množina pre health chip partial
	// (nav_health.html, block "navHealthChip"). Nie je v cache mape (per-view
	// sety), aby `len(r.cache)` ostal = počet view; partial route GET
	// /partials/nav-health ju volá priamo (ExecuteTemplate "navHealthChip",
	// bez layoutu).
	navHealth *template.Template
	// toasts — samostatná template-množina pre toast fragment (toasts.html,
	// block "toastItem", P3 S3). Mimo cache mapy (per-view sety)
	// aby `len(r.cache)` ostal = počet view (mirror navHealth). Volá ju
	// renderToast (POST akcie → 200 toast pre HX-Request) aj OOB wrap v
	// feedback success ceste; standalone partial, bez layoutu.
	toasts *template.Template
	// partials — samostatná template-množina pre polling partials (partials.html,
	// blocky "dashboardKPI"/"problemsList", P3 S4). Mimo cache mapy
	// (per-view sety), aby `len(r.cache)` ostal = počet view (mirror navHealth/
	// toasts). Single source of truth: dashboard.html/problems.html volajú
	// {{ template "dashboardKPI" . }}/{{ template "problemsList" . }} (layout-embed)
	// AJ standalone route GET /partials/dashboard-kpi + GET /partials/problems
	// (renderDashboardKPIPartial/renderProblemsListPartial) zdieľajú ten istý block.
	// Funcs(guiFuncMap()) pre T-PARSE parity (blocky volajú guiTime/guiDash/
	// guiProblemFilterQuery/guiProblemMuteURL).
	partials *template.Template
	// reviewNext — samostatná template-množina pre HX fragment fronty revízie
	// (review_queue.html, blocky "reviewQueueNext"/"reviewQueueActionError";
	// UI-10 krok 7). Mimo cache mapy (per-view sety), aby
	// `len(r.cache)` ostal = počet view (mirror navHealth/toasts/partials).
	// Single source of truth: ten istý súbor ako view, takže fragment a stránka
	// nemôžu mať dva rôzne tvary položky; ExecuteTemplate beží priamo block, bez
	// layoutu (layout volá len define "body").
	reviewNext *template.Template
	// health — F-803 čítací seam (HealthStatusProvider) pre health chip. Nil ⇒
	// úprimná absencia (guiHealthChipFrom vráti prázdny HealthStatus). Nasadzuje
	// Server po options (s.health = s.guiViewRenderer.health); guiGuard ho číta
	// v choke pointe všetkých GET view (rovnaký seam ako /admin gui_config_admin.go:446).
	health HealthStatusProvider
	// reviewQueue — seam fronty revízie pre pravdivý nav badge (UI-4).
	// Nil ⇒ žiadny badge (úprimná neprítomnosť, D3 — nie falošná nula). Nasadzuje
	// Server po options (s.guiViewRenderer.reviewQueue = s.reviewQueue); guiGuard
	// ho číta v tom istom choke pointe ako health chip (jeden COUNT(*) na request).
	reviewQueue ReviewQueueControl
	// apiAccessIssuer/apiAccessAudience — variant 1 podklad pre sekciu
	// /api-access: token endpoint sa skladá zo SKUTOČNÉHO mounted issuera (žiadne
	// hardcoded environment URL), audience z OIDC konfigurácie. Nasadzuje
	// WithAPIAccessInfo (gui_apiaccess.go) po WithWebGUI; prázdny issuer ⇒
	// sekcia aj nav odkaz skryté (APIAccess=false, handler 404).
	apiAccessIssuer   string
	apiAccessAudience string
}

// guiToast — jeden toast pre #toast-stack (P3 S3, §6.1).
// Template-friendly: Type = success|error|info (CSS variant toast-{Type}),
// Message = text správy, DurationMs = auto-dismiss oneskorenie; 0 (alebo error
// variant) ⇒ sticky — app.js scheduleToast (app.js:153) berie data-toast-type=
// "error" ako sticky a data-toast-duration ako oneskorenie; error preto nemá
// data-toast-duration (S2 semantika: success/info = 2600 ms — anti-spam; error = sticky).
type guiToast struct {
	Type       string
	Message    string
	DurationMs int
}

// newViewRenderer — zostaví renderer a hneď načíta šablóny (fail-fast). Kompozičný
// koreň (S4 WithWebGUI) podáva web.Templates; testy vkladajú vlastný fs.FS.
func newViewRenderer() *viewRenderer {
	r := &viewRenderer{
		cache: make(map[string]*template.Template),
		file:  make(map[string]string),
	}
	r.LoadTemplates(web.Templates)
	return r
}

// NewGUIViewRenderer — exportovaný vstup pre kompozičný koreň (cmd/gnothective,
// S4): zostaví viewRenderer nad web.Templates (per-view template set cache,
// fail-fast parse v LoadTemplates). Návratový typ *viewRenderer je neexportovaný,
// ale volajúci ho môže podať do WithWebGUI bez menovania typu. Testy v balíku
// používajú priamo newViewRenderer (vlastný fs.FS).
func NewGUIViewRenderer() *viewRenderer {
	return newViewRenderer()
}

// LoadTemplates — parse layout + každú view do vlastnej template set (cache).
// Panic na parse chybe (template.Must správanie, fail-fast). Dôvod per-view setov
// = vyhnúť sa kolízii „title"/„body" medzi view (single shared set = last-wins).
func (r *viewRenderer) LoadTemplates(fsys fs.FS) {
	views := map[string]string{
		"dashboard":     "dashboard.html",
		"problems":      "problems.html",
		"investigation": "investigation_detail.html",
		// sprava — UI-18: konsolidovaná obrazovka Správa so sekciami
		// #outbox · #kalibracia · #kvalita · #config · #admin. Staré obrazovky
		// (config/admin/quality) sa stali partial-only súbormi (bloky sekcií,
		// guiSpravaSectionFiles) — ich GET routy 302 na /sprava#<sekcia>.
		guiSpravaView: "sprava.html",
		// problem_detail — requirement detail problému (GET /problems/{id}); nová view
		// (S1), registrovaná do tej istej per-view cache (layout + táto view).
		"problem_detail": "problem_detail.html",
		// reviewqueue — review finding S5 fronta ľudskej revízie
		// (GET /review-queue); vlastná per-view množina (layout + review_queue.html).
		guiReviewQueueView: guiReviewQueueFile,
		// wall — UI-19 NOC wall-display `GET /?wall=1`: samostatný
		// minimálny dokument (wall.html má vlastné <html>/<body> a NEvolá
		// "layout", takže na stene nie je search/sign-out formulár ani footer);
		// per-view množina nesie partials.html, lebo KPI pás + statusband
		// renderuje zdieľaný blok "dashboardKPI" (single source čísel).
		guiWallView: "wall.html",
		// apiaccess — variant 1: GET /api-access (viewer+) so
		// server-side návodom na Keycloak token a copy-to-clipboard curlmi.
		guiAPIAccessView: "api_access.html",
	}
	for name, file := range views {
		r.file[name] = file
		// layout.html + jedna view + nav_health.html + partials.html = samostatná
		// množina; ExecuteTemplate(bez mena) = súborová šablóna (base name), ktorá
		// definuje title/body a volá layout. FuncMap (guiFuncMap, gui_data.go) sa
		// nastavuje PRED ParseFS — inak by šablóna nepoznala helperY (guiTime/
		// guiDash/…). + nav_health.html: definuje block "navHealthChip" (health
		// chip), ktorý layout.html volá {{ template "navHealthChip" .HealthChip }}
		// — musí byť definovaný v KAŽDEJ view množine, inak ExecuteTemplate panicne
		// "undefined". + partials.html: definuje blocky "dashboardKPI"/"problemsList"
		// (polling partials) + zdieľané sekčné bloky (configSections/muteRulesTable/
		// adminRuntime/adminMaintenance) — musia byť v každej množine
		// (navHealthChip precedent). + guiSpravaSectionFiles (admin.html/
		// config.html/quality.html = partial-only súbory s blokmi sekcií) — sekcie
		// Správy sa skladajú z tých istých blokov ako standalone /partials routy.
		files := make([]string, 0, 4+len(guiSpravaSectionFiles))
		files = append(files, "layout.html", file, "nav_health.html", "partials.html")
		files = append(files, guiSpravaSectionFiles...)
		r.cache[name] = template.Must(template.New("gui").Funcs(guiFuncMap()).ParseFS(fsys, files...))
	}
	// partial route GET /partials/nav-health renderí iba health-chip block (nie
	// layout); samostatná množina z nav_health.html mimo cache mapy → `len(r.cache)`
	// zostáva = počet view (unit test na cache veľkosť nezmenený).
	r.navHealth = template.Must(template.New("gui").Funcs(guiFuncMap()).ParseFS(fsys, "nav_health.html"))
	// toast fragment (P3 S3): samostatná množina z toasts.html mimo
	// cache mapy → `len(r.cache)` zostáva = počet view; block "toastItem" volá
	// renderToast pre POST akcie (200 toast pod HX-Request) aj OOB feedback wrap.
	// Funcs(guiFuncMap()) pre T-PARSE parity s per-view setmi (hoci toastItem
	// helperY nepoužíva — rovnaký mechanizmus ako navHealth).
	r.toasts = template.Must(template.New("gui").Funcs(guiFuncMap()).ParseFS(fsys, "toasts.html"))
	// polling partials (P3 S4): samostatná množina z partials.html mimo
	// cache mapy → `len(r.cache)` zostáva = počet view; blocky "dashboardKPI"/
	// "problemsList" volajú renderDashboardKPIPartial/renderProblemsListPartial pre
	// GET /partials/dashboard-kpi + GET /partials/problems (standalone, bez layoutu).
	// Funcs(guiFuncMap()) pre T-PARSE parity (blocky volajú guiTime/guiDash/guiTrunc/
	// guiProblemFilterQuery/guiProblemMuteURL — rovnaký mechanizmus ako navHealth).
	r.partials = template.Must(template.New("gui").Funcs(guiFuncMap()).ParseFS(fsys, "partials.html"))
	// HX fragment fronty revízie (UI-10): samostatná množina z
	// review_queue.html mimo cache mapy → `len(r.cache)` zostáva = počet view;
	// blocky "reviewQueueNext" (ďalšia pending položka + OOB počítadlá) a
	// "reviewQueueActionError" (chyba akcie) renderujú renderReviewQueueNext/
	// renderReviewQueueActionError. ParseFS samotného súboru je bezpečné: jeho
	// {{ template "layout" . }} je vnútri define "body", takže sa pri renderi
	// bloku nikdy nevyhodnotí (layout sa nedopĺňa).
	r.reviewNext = template.Must(template.New("gui").Funcs(guiFuncMap()).ParseFS(fsys, guiReviewQueueFile))
}

// renderNavHealthPartial — vykreslí health-chip partial (block "navHealthChip")
// pre session-auth route GET /partials/nav-health. Chip dáta = HealthStatus
// (Deps + outbox), už nil-strážené volajúcim (guiHealthChipFrom). ExecuteTemplate
// priamo block, nie celú view (žiadny layout). Content-Type html nastavený skôr
// než WriteHeader (rovnaký režim ako renderStatus).
func (r *viewRenderer) renderNavHealthPartial(w http.ResponseWriter, chip HealthStatus) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.navHealth == nil {
		http.Error(w, "nav health partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.navHealth.ExecuteTemplate(w, "navHealthChip", chip); err != nil {
		http.Error(w, "nav health render error", http.StatusInternalServerError)
		return
	}
}

// renderDashboardKPIPartial — vykreslí KPI strip partial (block "dashboardKPI",
// partials.html) pre session-auth route GET /partials/dashboard-kpi
// P3 S4, viewer+). Dáta = guiViewData s Payload=guiDashboardData (KPI zostavené
// volajúcim z guiDashboardPayload + guiDashboardKPI, pendingCount z HealthChip
// seamu — ten istý zdroj ako layout-embed, D5: route aj embed = ten istý KPI strip).
// ExecuteTemplate priamo block (žiadny layout). Content-Type html nastavený skôr
// než WriteHeader (rovnaký režim ako renderNavHealthPartial). Nil-safe: guiDashboardKPI
// vracia vždy 5 kariet (nil seam ⇒ karta „—"), prázdny KPI ⇒ block {{ if }} vykreslí
// nič (úprimná absencia).
func (r *viewRenderer) renderDashboardKPIPartial(w http.ResponseWriter, data guiViewData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.partials == nil {
		http.Error(w, "dashboardKPI partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.partials.ExecuteTemplate(w, "dashboardKPI", data); err != nil {
		http.Error(w, "dashboardKPI render error", http.StatusInternalServerError)
		return
	}
}

// renderProblemsListPartial — vykreslí problems list partial (block "problemsList",
// partials.html) pre session-auth route GET /partials/problems (P3 S4
// viewer+). Dáta = guiViewData s Payload=guiProblemsData (Rows/Filters/NextCursor/
// Err/ActionErr) — single source of truth s problems.html (ten istý block, D5).
// status = HTTP status (200 zoznam, 400 neplatný filter — rovnaká 400 branch parita
// ako handleGUIProblems). ExecuteTemplate priamo block (žiadny layout). Content-Type
// html nastavený skôr než WriteHeader (rovnaký režim ako renderNavHealthPartial).
func (r *viewRenderer) renderProblemsListPartial(w http.ResponseWriter, status int, data guiViewData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(status)
	if r.partials == nil {
		http.Error(w, "problemsList partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.partials.ExecuteTemplate(w, "problemsList", data); err != nil {
		http.Error(w, "problemsList render error", http.StatusInternalServerError)
		return
	}
}

// renderMuteRulesPartial — vykreslí mute-rules table partial (block "muteRulesTable",
// partials.html) pre session-auth route GET /partials/mute-rules-table
// G1, editor+). Single source of truth s config.html: config.html aj táto route
// volajú ten istý block. Dáta = guiViewData s Payload=guiConfigData (MuteRules).
// ExecuteTemplate priamo block (žiadny layout). Content-Type html nastavený skôr
// než WriteHeader(200) (rovnaký režim ako renderProblemsListPartial). Nil-safe:
// guiConfigPayload vracia prázdne pole pri nil seame (úprimná absencia). Vrstený
// section wrapper nesie id + hx-get + hx-trigger="refreshMuteRules from:body" +
// hx-swap=outerHTML, takže po swape listener prežije (fragment re-kreuje wrapper,
// problemsList precedent).
func (r *viewRenderer) renderMuteRulesPartial(w http.ResponseWriter, data guiViewData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.partials == nil {
		http.Error(w, "muteRulesTable partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.partials.ExecuteTemplate(w, "muteRulesTable", data); err != nil {
		http.Error(w, "muteRulesTable render error", http.StatusInternalServerError)
		return
	}
}

// renderConfigSectionsPartial — vykreslí config sections card-grid partial (block
// "configSections", partials.html) pre session-auth route GET /partials/config-
// sections (G1, editor+). Single source of truth s config.html. Dáta =
// guiViewData s Payload=guiConfigData (Sections). Rovnaký režim ako
// renderMuteRulesPartial (Content-Type→200→block, nil-safe guiConfigPayload,
// wrapper id + hx-trigger="refreshConfigSection from:body" + hx-swap=outerHTML).
func (r *viewRenderer) renderConfigSectionsPartial(w http.ResponseWriter, data guiViewData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.partials == nil {
		http.Error(w, "configSections partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.partials.ExecuteTemplate(w, "configSections", data); err != nil {
		http.Error(w, "configSections render error", http.StatusInternalServerError)
		return
	}
}

// renderAdminRuntimePartial — vykreslí admin runtime card partial (block
// "adminRuntime", partials.html) pre session-auth route GET /partials/admin-runtime
// (G1, admin). Single source of truth s admin.html. Dáta = guiViewData
// s Payload=guiAdminData (Runtime). Rovnaký režim ako renderMuteRulesPartial
// (Content-Type→200→block, nil-safe guiAdminPayload, wrapper id + hx-trigger=
// "refreshAdminRuntime from:body" + hx-swap=outerHTML).
func (r *viewRenderer) renderAdminRuntimePartial(w http.ResponseWriter, data guiViewData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.partials == nil {
		http.Error(w, "adminRuntime partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.partials.ExecuteTemplate(w, "adminRuntime", data); err != nil {
		http.Error(w, "adminRuntime render error", http.StatusInternalServerError)
		return
	}
}

// renderAdminMaintenancePartial — vykreslí admin maintenance card partial (block
// "adminMaintenance", partials.html) pre session-auth route GET /partials/admin-
// maintenance (G1, admin). Single source of truth s admin.html. Dáta =
// guiViewData s Payload=guiAdminData (Runtime.Maintenance). Rovnaký režim ako
// renderMuteRulesPartial (Content-Type→200→block, nil-safe guiAdminPayload, wrapper
// id + hx-trigger="refreshAdminMaintenance from:body" + hx-swap=outerHTML).
func (r *viewRenderer) renderAdminMaintenancePartial(w http.ResponseWriter, data guiViewData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.partials == nil {
		http.Error(w, "adminMaintenance partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.partials.ExecuteTemplate(w, "adminMaintenance", data); err != nil {
		http.Error(w, "adminMaintenance render error", http.StatusInternalServerError)
		return
	}
}

// renderDetailPanelFragment — fragment bočného panela (block "detailPanel",
// partials.html) pre GET /problems/{id} pod HX-Request (UI-9
// pattern dual-response). ExecuteTemplate priamo block ⇒ žiadny layout
// htmx ho swapne do #detail-panel (outerHTML, fragment wrapper re-kreuje —
// problemsList precedent). Status sa NEzamaskujeva: 404 neznámy problém ostáva
// 404 (htmx swap pri non-2xx nespraví, panel ostane zatvorený — úprimné).
// Content-Type html nastavený skôr než WriteHeader (mirror renderToast).
func (r *viewRenderer) renderDetailPanelFragment(w http.ResponseWriter, status int, panel guiProblemPanelData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	tmpl, ok := r.cache["problem_detail"]
	if !ok {
		http.Error(w, "gui view missing: problem_detail", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
	if err := tmpl.ExecuteTemplate(w, "detailPanel", panel); err != nil {
		http.Error(w, "detail panel render error", http.StatusInternalServerError)
	}
}

// renderToast — vykreslí jeden toast fragment pre htmx mutačné akcie
// P3 S3, §6.1): Content-Type html nastavený skôr než WriteHeader(200)
// ExecuteTemplate block "toastItem" z toasts.html. Mirror renderNavHealthPartial.
// Úspech ⇒ Type=success (data-toast-duration=2600, auto-dismiss); zlyhanie ⇒
// Type=error (data-toast-type="error", sticky). Volané z handlerov cez
// s.guiViewRenderer; guard (guiActionGuardLevel, package func, bez rendereru)
// používa guiRenderActionToastError (raw HTML, zhodný s block "toastItem").
func (r *viewRenderer) renderToast(w http.ResponseWriter, toast guiToast) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.toasts == nil {
		http.Error(w, "toasts partial not loaded", http.StatusInternalServerError)
		return
	}
	if err := r.toasts.ExecuteTemplate(w, "toastItem", toast); err != nil {
		http.Error(w, "toast render error", http.StatusInternalServerError)
		return
	}
}

// renderReviewQueueNext — vykreslí HX fragment po úspešnom rozhodnutí fronty
// (UI-10 krok 7): block "reviewQueueNext" z review_queue.html =
// ĎALŠIA pending položka v D4 poradí (rozhodnuté id vylúčené) + OOB swap
// počítadiel (hx-swap-oob). Content-Type html pred WriteHeader(200), bez layoutu
// (mirror renderToast/renderNavHealthPartial). Fragment množina sa parsuje
// samostatne (viewRenderer.reviewNext), takže `len(r.cache)` ostáva počet view.
func (r *viewRenderer) renderReviewQueueNext(w http.ResponseWriter, frag guiReviewQueueFragmentData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.reviewNext == nil {
		http.Error(w, guiReviewQueueFragNotLoaded, http.StatusInternalServerError)
		return
	}
	if err := r.reviewNext.ExecuteTemplate(w, "reviewQueueNext", frag); err != nil {
		http.Error(w, guiReviewQueueFragRenderErr, http.StatusInternalServerError)
		return
	}
}

// renderReviewQueueBlock — HX fragment inboxu fronty (UI-12)
// pomenovaný block z review_queue.html („reviewQueueRows" pre load-more,
// „reviewQueueFocus" pre výber bodu) do TEJ ISTEJ samostatnej množiny ako
// fragment po rozhodnutí (r.reviewNext), takže stránka aj fragmenty kreslia
// položku z jedného zdroja (žiadny druhý tvar karty). Content-Type html pred
// WriteHeader(200), bez layoutu; `len(r.cache)` ostáva počet view.
func (r *viewRenderer) renderReviewQueueBlock(w http.ResponseWriter, block string, payload guiReviewQueueData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.reviewNext == nil {
		http.Error(w, guiReviewQueueFragNotLoaded, http.StatusInternalServerError)
		return
	}
	if err := r.reviewNext.ExecuteTemplate(w, block, payload); err != nil {
		http.Error(w, guiReviewQueueFragRenderErr, http.StatusInternalServerError)
		return
	}
}

// renderEvidencePop — fragment popovera dôkazu (UI-11): block
// "m7-evidence-pop" z partials.html do samostatnej množine (r.partials, mimo
// per-view cache — `len(r.cache)` ostáva počet view; mirror renderToast/
// renderNavHealthPartial). Status je VŽDY reálny (200 vlastný/neznámy dôkaz,
// 404 cudzí dôkaz/neznáma položka, 500 zlyhanie čítania) — fragment nesie
// identitu dôkazu (tool/ts/id) + data-investigation väzbu.
func (r *viewRenderer) renderEvidencePop(w http.ResponseWriter, status int, pop guiEvidencePopData) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	if r.partials == nil {
		http.Error(w, "evidence pop partial not loaded", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
	if err := r.partials.ExecuteTemplate(w, "m7-evidence-pop", pop); err != nil {
		http.Error(w, "evidence pop render error", http.StatusInternalServerError)
	}
}

// renderReviewQueueActionError — chybový fragment rozhodnutia (krok 7)
// block "reviewQueueActionError" s REÁLNYM statusom (409/422/404/400), aby UI-12
// mohla podľa kódu rozhodnúť toast „už rozhodnuté (actor)" a aby sa HTTP
// semantika nezamlčala. htmx default 4xx neswapuje — chybová vetva je pre
// htmx:responseError listener (UI-12), telo je pripravené, nie stratené.
func (r *viewRenderer) renderReviewQueueActionError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(status)
	if r.reviewNext == nil {
		http.Error(w, guiReviewQueueFragNotLoaded, http.StatusInternalServerError)
		return
	}
	if err := r.reviewNext.ExecuteTemplate(w, "reviewQueueActionError", guiReviewQueueFragmentData{ActionErr: msg}); err != nil {
		http.Error(w, guiReviewQueueFragRenderErr, http.StatusInternalServerError)
		return
	}
}

// guiRenderActionToastError — guard-level error toast pre HX-Request
// P3 S3): unauth/below-role guard pod htmx vráti 200 error toast namiesto
// 302 /login / 403 problem+json (inak by htmx swapol login/JSON do #toast-stack,
// DEC-1). Keďže guiActionGuardLevel je package func bez prístupu k viewRenderer
// template, píše raw HTML zhodný s toasts.html block "toastItem" pre Type=error
// (data-toast-type="error" ⇒ sticky, app.js scheduleToast). Správa = rovnaký text
// ako ne-htmx guard vetva. Ne-htmx cesta ostáva 302/403 (nezmenené).
func guiRenderActionToastError(w http.ResponseWriter, msg string) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<div class="toast toast-error" role="status" data-toast-type="error"><span class="toast-message">`))
	_, _ = w.Write([]byte(template.HTMLEscapeString(msg)))
	_, _ = w.Write([]byte(`</span><button type="button" class="toast-dismiss" aria-label="Dismiss">×</button></div>`))
}

// renderFeedbackThankYouWithToast — feedback úspech pre htmx (P3 S3)
// zachovaný inline „Ďakujeme" fragment (#feedback-form outerHTML, S7) ROZŠÍRENÝ
// o OOB toast pridaný do #toast-stack (hx-swap-oob="beforeend:#toast-stack",
// htmx 2.0.11 OOB). Toast sa vykreslí cez toasts.html block "toastItem"
// (Type=success). Content-Type html nastavený skôr než WriteHeader(200). Mirror
// guiRenderFeedbackThankYou + renderNavHealthPartial. Ne-htmx cesta (303) sa
// tohto renderu nedotýka.
func (r *viewRenderer) renderFeedbackThankYouWithToast(w http.ResponseWriter, toast guiToast) {
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(http.StatusOK)
	if r.toasts == nil {
		http.Error(w, "toasts partial not loaded", http.StatusInternalServerError)
		return
	}
	// inline poďakovanie (zachovaný fragment, S7, #feedback-form outerHTML)
	_, _ = w.Write([]byte(`<div id="feedback-form" role="status" class="feedback-thanks" aria-live="polite">Thank you for the feedback.</div>`))
	// OOB toast → htmx ho pridá do #toast-stack (beforeend), app.js ho auto-scanuje
	_, _ = w.Write([]byte(`<div hx-swap-oob="beforeend:#toast-stack">`))
	if err := r.toasts.ExecuteTemplate(w, "toastItem", toast); err != nil {
		http.Error(w, "toast render error", http.StatusInternalServerError)
		return
	}
	_, _ = w.Write([]byte(`</div>`))
}

// guiHealthChipFrom — HealthStatusProvider → health-chip dáta pre navigáciu
// (D2, F-803). Nil seam ⇒ prázdny HealthStatus (úprimná absencia: 0 deps ⇒
// layout vykreslí "health-unknown" fallback, žiadny outbox badge; pitfall note).
// Volané v guiGuard (choke point GET view) aj v action-failure re-renderoch
// (gui_config_admin.go), vždy ten istý seam čo /admin (M2, 0 nových query).
// `level` = úroveň session volajúceho: rozhoduje, či outbox badge odkazuje na
// admin (— nižšia rola by na /admin dostala 403, badge preto ostáva
// viditeľný indikátor bez odkazu).
func guiHealthChipFrom(hp HealthStatusProvider, level RoleLevel) HealthStatus {
	if hp == nil {
		return HealthStatus{}
	}
	st := hp.HealthStatus()
	// D5 (review finding AK-2): príznak globálneho banneru „notifikácie
	// nedoručované" sa odvodzuje TU — jediný choke point, ktorý vidia všetky
	// views (guiGuard aj action-failure re-rendery). Signál = eskalovaný
	// výpadok doručovania (Reason) alebo dead-letter riadky (DeadLetterCount);
	// šablóna tak len vykresľuje rozhodnutie, neskúma biznis stav.
	st.NotificationsUndelivered = st.Reason != "" || st.DeadLetterCount > 0
	// #337 (F-803): odkaz na /admin len pre admin+ — badge ostáva viditeľný pre
	// všetky roly (prevádzková transparentnosť), mení sa len click target.
	st.OutboxBadgeAdminLink = level >= LevelAdmin
	return st
}

// render — vykoná view šablónu (cached set) s dátami, HTTP 200. Signature
// nezmenená (requirement): deleguje na renderStatus so statusom 200.
func (r *viewRenderer) render(w http.ResponseWriter, name string, data guiViewData) {
	r.renderStatus(w, name, http.StatusOK, data)
}

// renderStatus — render so explicitným HTTP statusom (GUI error pages: 400
// neplatný filter, 404 neznámy problém). Content-Type html nastavený skôr než
// WriteHeader; neznámy view kľúč ⇒ 500 (konštrukčná chyba, nie prevádzka —
// cache je pevná). Volané Server-handlami z gui_data.go.
func (r *viewRenderer) renderStatus(w http.ResponseWriter, name string, status int, data guiViewData) {
	tmpl, ok := r.cache[name]
	if !ok {
		http.Error(w, "gui view missing: "+name, http.StatusInternalServerError)
		return
	}
	w.Header().Set(headerContentType, guiHTMLContentType)
	w.WriteHeader(status)
	if err := tmpl.ExecuteTemplate(w, r.file[name], data); err != nil {
		http.Error(w, "gui render error", http.StatusInternalServerError)
		return
	}
}

// guiGuard — RBAC guard pre GUI view (§2.7.5 + dvojitá kontrola).
// Identita pochádza zo session middleware (IdentityFrom, auth.go identityKey{}).
// Rozhodnutie podľa prítomnosti session:
//   - žiadna session (Subject prázdny = zero identity) ⇒ 302 redirect /login
//     (GUI nemá Bearer 401 — divák sa posiela na PKCE login, nie problem+json);
//   - session prítomná ale úroveň < požadovaná ⇒ 403 problem+json required_role
//     (mirror auth.go forbidden, verbatim).
//
// Inak vráti viewData (pripevnený Level/Email/Role) a true (priechod render).
func (r *viewRenderer) guiGuard(w http.ResponseWriter, req *http.Request, want RoleLevel) (guiViewData, bool) {
	id := IdentityFrom(req.Context())
	if id.Subject == "" {
		// unauthenticated: GUI 302 na login (nie 401 — browser nemá token).
		http.Redirect(w, req, "/login", http.StatusFound)
		return guiViewData{}, false
	}
	if id.Level < want {
		// authenticated but below: 403 required_role (security gate, mirror auth.go).
		writeAuthProblem(w, http.StatusForbidden, "forbidden",
			"caller lacks the required role", want.String(), "")
		return guiViewData{}, false
	}
	return guiViewData{Level: int(id.Level), Email: id.Email, Role: id.Level.String(), Theme: guiThemeFromRequest(req), View: guiViewFromPath(req.URL.Path), HealthChip: guiHealthChipFrom(r.health, id.Level), NavCounts: guiNavCountsFrom(req.Context(), r.reviewQueue), APIAccess: r.apiAccessIssuer != ""}, true
}

// guiActionGuard — RBAC guard pre GUI MUTUJÚCE akcie (POST investigate/
// acknowledge, §2.7.5 + dvojitá kontrola). Od requirement je to tenká delegácia
// na guiActionGuardLevel(w, req, LevelEditor) (gui_config_admin.go, D5): zámerne
// samostatný wrapper, aby call-sites requirements (investigate/acknowledge/feedback)
// ostali nezmenené, zatiaľ čo admin POST akcie (runtime/maintenance/reprocess)
// volajú guiActionGuardLevel priamo s LevelAdmin. Pôvodná expanzia guard-logiky
// žila v tomto súbore (pitfall note: placeholdre handleConfig/handleAdmin
// odstránené, guard presunutý do gui_config_admin.go). Semantika:
//   - žiadna session (Subject prázdny) ⇒ 302 redirect /login (GUI nemá Bearer 401);
//   - úroveň < LevelEditor ⇒ 403 problem+json required_role (mirror auth.go forbidden);
//   - inak ⇒ guiViewData (Level/Email/Role) + priechod. Volané priamo z handlerov
//     (rovnaký režim ako guiGuard v handleGUIDashboard), nie ako middleware —
//     reťaz session→audit→guard je dosiahnutý wrappingom v routesGUI (gui_data.go).
func guiActionGuard(w http.ResponseWriter, req *http.Request) (guiViewData, bool) {
	return guiActionGuardLevel(w, req, LevelEditor)
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #49 S2/4: guiActionGuard — samostatný guard pre GUI mutujúce akcie (POST investigate/acknowledge, editor+), unauth→302 /login, below-LevelEditor→403 required_role, vracia (guiViewData, bool) ako guiGuard ale zámerne oddelený pre akčný/mutačný kontext))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #50 S5/5: dead-code cleanup — odstránený osirotelý placeholder viewRenderer.handleInvestigationDetail (GET /investigations/{id}, requirement kostra; S2 nahradil Server-metódou handleGUIInvestigationDetail v gui_investigation.go a zostal bez volača → golangci-lint unused blokoval full-gate) + nepotrebný import github.com/go-chi/chi/v5; header komentár count 3→2 skeleton handlere (config/admin))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #51: config/admin GUI views — S1–S6: guiActionGuard → tenká delegácia na guiActionGuardLevel(w,req,LevelEditor) (D5, call-sites requirements nezmenené); odstránené placeholdre viewRenderer.handleConfig/handleAdmin (pitfall note), guard presunutý do guiActionGuardLevel v gui_config_admin.go)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S1: GUI téma (D3) — guiViewData.Theme pole + themeCookieName konštanta + guiThemeFromRequest helper (cookie "theme", "dark"/"light" inak "dark", nil-safe switch) + guiGuard populate Theme (choke point, layout data-theme server-render bez FOUC))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2: nav aktívny stav (D1) — guiViewData.View pole (identita view pre aria-current="page") + guiGuard populate View z guiViewFromPath(req.URL.Path) (choke point všetkých GET view, layout zvýrazní aktívny odkaz, zachované texty Dashboard/Problems/Config/Admin + rola gating))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S3: health chip (D2, F-803) — guiViewData.HealthChip pole (HealthStatus: Deps+outbox) + viewRenderer.health seam + navHealth template-množina (block "navHealthChip") + renderNavHealthPartial + guiHealthChipFrom nil-stráž (s.health==nil ⇒ prázdny HealthStatus, úprimná absencia); guiGuard populate HealthChip z TEJ ISTEJ HealthStatus čo /admin gui_config_admin.go:446 (M2, 0 nových query); LoadTemplates parse-uje nav_health.html do každej view množiny (block definovaný pre layout {{ template "navHealthChip".HealthChip }}) aj standalone partial)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5 D5/AK-2: guiHealthChipFrom odvodzuje NotificationsUndelivered = Reason != "" || DeadLetterCount > 0 — jediný GUI choke point pre globálny banner „notifikácie nedoručované"; nil seam ostáva prázdny HealthStatus bez banneru)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: view „quality" — guiQualityView → LevelViewer v guiViewMinRole (GET /quality viewer+, trigger gated server-side) + quality.html v LoadTemplates per-view množine)

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-10 M1a: viewRenderer.reviewNext — samostatná template-množina z review_queue.html pre HX fragment fronty (mimo cache mapy, aby len(r.cache) ostal = počet view) + renderReviewQueueNext (block reviewQueueNext: ďalšia pending položka + OOB počítadlá) a renderReviewQueueActionError (chybový fragment s reálnym statusom 400/404/409/422))

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// (UI-12: renderReviewQueueBlock — pomenovaný template blok z review_queue.html
// (reviewQueueRowsFragment pre load-more, reviewQueueFocus pre výber bodu) do tej istej
// samostatnej množiny ako fragment po rozhodnutí; stránka aj fragmenty tak kreslia
// položku z jedného zdroja)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN sweep — display konštanty preložené podľa záväzného glossára; komentáre, interné non-UI errory, routy a #311 EN konštanty nedotknuté)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (guiHealthChipFrom dostáva úroveň session a odvodzuje HealthStatus.OutboxBadgeAdminLink (admin+ ⇒ badge odkaz na /admin, nižšie roly ⇒ neodkazový indikátor); action-failure re-rendery volajú s RoleLevel(data.Level))

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (variant 1: view "apiaccess" — guiViewMinRole viewer+, guiViewData.APIAccess (auth mounted ⇒ nav odkaz), viewRenderer.apiAccessIssuer/apiAccessAudience (WithAPIAccessInfo), LoadTemplates api_access.html, guiGuard APIAccess choke point; cache 7→8 view)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
