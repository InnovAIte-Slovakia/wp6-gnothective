// GUI P2 S3 (D3+D4) render testy — row-menu ⋯ (Investigate/
// Acknowledge/Mute) na problems liste (§5.2) + problem detail hlavička so
// sticky action barom + severity/state chips (§5.3) + occurrences/correlations
// tabuľky + anchor chipy. Overené cez full ServeHTTP router s fake seamami
// (rovnaká montáž ako guiE2EServer), editor+ akcie sú level-gated (ge .Level 2).
// Žiadne nové seamy — recyklované čítacie/aczné seamy z gui_e2e_test.go.
package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// S3 (§5.2): problems list (editor) — každý riadok nesie CSS-only row-menu ⋯
// dropdown s tromi akciami: Investigate (1-klik POST), Acknowledge (compact
// TTL+note POST), Mute… (navigácia na /config/mute-rules, guiProblemMuteURL).
func TestGUIE2E_S3_RowMenuThreeActionsPerRow(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/problems", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// aspoň 2 riadky (fixture má fp-alpha/fp-beta) ⇒ row-menu sa opakuje per row
	n := strings.Count(body, `<details class="row-menu">`)
	if n < 2 {
		t.Errorf("row-menu: očakávame ≥2 (per row), dostali sme %d", n)
	}
	// tri akcie z riadku: Investigate POST + Acknowledge POST + Mute… link
	for _, want := range []string{
		`action="/problems/`,
		`/investigate"`,
		`/acknowledge"`,
		`name="kind" value="problem"`,
		`name="ttl_hours"`,
		`/config/mute-rules`, // Mute navigácia (DEC-3, MIMO /api/v1)
		`Mute…`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("row-menu: telu chýba %q (D3 row akcie)", want)
		}
	}
	// Investigate + Acknowledge sú vnútri row-menu (nie samostatný stĺpec inline)
	if strings.Contains(body, `class="row-actions"`) {
		t.Errorf("row-menu: pôvodný inline row-actions stĺpec ostal (regresia — mal by byť nahradený ⋯ menu)")
	}
}

// S3 (§5.2): row-menu je editor+ (viewer ho nevidí — guard ge .Level 2).
func TestGUIE2E_S3_RowMenuEditorOnly(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems viewer = %d, očakávame 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `class="row-menu"`) {
		t.Errorf("row-menu: renderuje sa viewerovi (má byť editor+ ge .Level 2)")
	}
}

// S3 (§5.3): problem detail (editor) — sticky action bar nad foldom s Investigate
// (primary) + Acknowledge + Mute, prítomná v markup BEFORE sekciou Last
// occurrences (nad foldom).
func TestGUIE2E_S3_DetailActionBarAboveFold(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	editor := guiMint(t, store, LevelEditor, "e")
	id := ctProblemID(0)

	rec := guiReq(t, s, http.MethodGet, "/problems/"+id, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems/{id} editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `class="action-bar"`) {
		t.Errorf("detail: chýba sticky action bar (class=\"action-bar\", §5.3 nad foldom)")
	}
	for _, want := range []string{
		`/problems/` + id + `/investigate"`,
		`/problems/` + id + `/acknowledge"`,
		`/config/mute-rules`,
		`>Investigate<`,
		`Acknowledge`,
		`Mute…`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("action-bar: telu chýba %q", want)
		}
	}
	// action-bar musí byť nad foldom = pred sekciou Last occurrences (order v markup)
	barIdx := strings.Index(body, `class="action-bar"`)
	occIdx := strings.Index(body, "Last occurrences")
	if barIdx < 0 || occIdx < 0 || barIdx > occIdx {
		t.Errorf("action-bar nie je nad foldom (barIdx=%d, occIdx=%d; má byť barIdx < occIdx)", barIdx, occIdx)
	}
	// pôvodná samostatná <section class="actions"> už nie je (§5.3: bar IN header)
	if strings.Contains(body, `<section class="actions">`) {
		t.Errorf("detail: pôvodná samostatná Actions sekcia ostala (regresia)")
	}
}

// S3 (§5.3): detail hlavička = titulok (fingerprint, mono, copy) + state/sev
// chips v riadku; kv redukové na ID/score/first_seen/last_seen/recurrence/
// last_change (state+severity presunuté do titulkových chipov).
func TestGUIE2E_S3_DetailHeaderChips(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	editor := guiMint(t, store, LevelEditor, "e")
	id := ctProblemID(0)

	rec := guiReq(t, s, http.MethodGet, "/problems/"+id, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems/{id} editor = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	// severity/state chipy v hlavičke (P0 token triedy sev-*/state-*)
	if !strings.Contains(body, `chip sev-`) || !strings.Contains(body, `chip state-`) {
		t.Errorf("detail: chýbajú severity/state chipy v hlavičke (chip sev-*/state-*, §5.3)")
	}
	// fingerprint ako titulok (mono <code> s title tooltipom)
	if !strings.Contains(body, `class="problem-title"`) {
		t.Errorf("detail: chýba titulok problému (class=\"problem-title\", §5.3 titulok = fingerprint)")
	}
}

// S3 (§4.5/§5.2): Limit = <select> 25/50/100/200, nie voľný textový/number input.
func TestGUIE2E_S3_LimitSelect(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/problems", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /problems viewer = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<select name="limit">`) {
		t.Errorf("problems: Limit nie je <select name=\"limit\"> (§4.5/§5.2, 25/50/100/200)")
	}
	for _, opt := range []string{`value="25"`, `value="50"`, `value="100"`, `value="200"`} {
		if !strings.Contains(body, opt) {
			t.Errorf("problems: Limit <select> chýba option %q", opt)
		}
	}
	// už nie number input (A8 — žiadny voľný numerický filter limitu)
	if strings.Contains(body, `<input type="number" name="limit"`) {
		t.Errorf("problems: Limit ostal ako number input (regresia voči §4.5 select)")
	}
}

// S3 (DEC-3): row-menu + detail Mute… odkaz predvyplní service/flow nového
// mute-pravidla z ukotvení problému (anchor type svc/service/flow) cez query
// parametre GET /config/mute-rules. Overené na probléme s flow+svc ukotvením.
func TestGUIE2E_S3_MuteURLPrefillFromAnchors(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	editor := guiMint(t, store, LevelEditor, "e")
	// problém ukotvený na service+flow (nie default host), aby prefill fungoval
	f.prob.rows[0].Anchors = json.RawMessage(`[{"type":"svc","value":"web-01"},{"type":"flow","value":"checkout"}]`)
	f.prob.byID[f.prob.rows[0].ID] = f.prob.rows[0]
	f.prob.byFP[f.prob.rows[0].Fingerprint] = f.prob.rows[0]
	id := ctProblemID(0)

	// row-menu Mute… odkaz
	rec := guiReq(t, s, http.MethodGet, "/problems", editor)
	body := rec.Body.String()
	if !strings.Contains(body, "/config/mute-rules?") ||
		!strings.Contains(body, "service=web-01") ||
		!strings.Contains(body, "flow=checkout") {
		t.Errorf("row-menu Mute: odkaz neprefilluje service/flow z ukotvení (DEC-3); telo=%s", body)
	}

	// detail Mute… odkaz (rovnaký prefill)
	drec := guiReq(t, s, http.MethodGet, "/problems/"+id, editor)
	dbody := drec.Body.String()
	for _, want := range []string{"/config/mute-rules?", "service=web-01", "flow=checkout"} {
		if !strings.Contains(dbody, want) {
			t.Errorf("detail Mute: odkaz neprefilluje %q z ukotvení (DEC-3); telo=%s", want, dbody)
		}
	}
}

// ---- UI-4: shell v1.2 — 4-tab nav, health header, pravdivý review počet ----

// guiShellFakeHealth — health seam pre shell testy: tri stavy, aby glyf mapovanie
// bolo overiteľné pre KAŽDÚ triedu (ok ● · degraded ◐ · down ○). Farbe sa
// neverí: AK vyžaduje title + viditeľný text (WCAG — farba nie je jediný
// nositeľ informácie).
type guiShellFakeHealth struct{}

func (guiShellFakeHealth) HealthStatus() HealthStatus {
	return HealthStatus{Deps: []HealthDep{
		{Name: "db", State: "ok"},
		{Name: "loki", State: "degraded"},
		{Name: "smtp", State: "down"},
	}}
}

// guiShellServer — montáž pre shell testy: GUI + health seam (deps glyfy) +
// fake ReviewQueueControl (pravdivý pending počet). Čítacie seamy obrazoviek
// netreba — layout sa vykresľuje aj s nil čítacími seamami (nil-safe, rovnaká
// montáž ako gui_nav_health_test.go).
func guiShellServer(t *testing.T, hp HealthStatusProvider, pending int64) (*Server, *SessionStore) {
	t.Helper()
	return guiCfgAdminServer(t,
		WithHealthStatus(hp),
		WithReviewQueueControl(&fakeReviewQueueControl{pending: pending}),
	)
}

// guiTestIDText — viditeľný text elementu s daným data-testid (prvý výskyt).
// Shell prvky nesú text priamo (žiadne vnorené prvky v testovanom uzle),
// preto [^<]* stačí — rovnaká úvaha ako guiE2ECursor regex.
func guiTestIDText(t *testing.T, body, id string) string {
	t.Helper()
	re := regexp.MustCompile(`data-testid="` + regexp.QuoteMeta(id) + `"[^>]*>([^<]*)<`)
	m := re.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatalf("shell markup: data-testid=%q sa v tele nenašiel", id)
	}
	return strings.TrimSpace(m[1])
}

// TestNavReviewCountIsTrueCount — review badge v navigácii nesie PRAVDIVÝ pending
// počet z čítacieho seamu (COUNT(*) WHERE status='pending'), nie dĺžku bounded
// zoznamu ani konštantu. Dva fixture varianty (30 a 10) dokazujú, že hodnota je
// dátová: 30 > guiDashboardListLimit (10) by capnutá cesta zmenila na 10.
func TestNavReviewCountIsTrueCount(t *testing.T) {
	for _, want := range []int64{30, 10} {
		t.Run(strconv.FormatInt(want, 10), func(t *testing.T) {
			s, store := guiShellServer(t, guiShellFakeHealth{}, want)
			editor := guiMint(t, store, LevelEditor, "e")

			rec := guiReq(t, s, http.MethodGet, "/", editor)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET / editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
			}
			got := guiTestIDText(t, rec.Body.String(), "nav-review-count")
			if got != strconv.FormatInt(want, 10) {
				t.Errorf("nav-review-count = %q, očakávame %d (pravdivý COUNT(*), žiadna capka)",
					got, want)
			}
		})
	}
}

// guiNavTabRe — odkaz taby v navigácii (testid nav-<slug>). Kotva je <a>, aby
// badge vnútri taby (span) nebol započítaný ako ďalšia položka.
var guiNavTabRe = regexp.MustCompile(`<a[^>]*data-testid="(nav-[a-z]+)"[^>]*>`)

// guiHrefRe — href z otváracej značky.
var guiHrefRe = regexp.MustCompile(`href="([^"]*)"`)

// TestNavFourTabsOnly — navigácia má PRÁVE 4 taby (Prehľad · Problémy · Review ·
// Správa) s kanonickými cieľmi; staré odkazy Kvalita/Admin z nav zmizli. Tab
// „Správa" mieri od UI-18 na konsolidovanú obrazovku /sprava (staré
// GET /config /admin /quality sú 302 na /sprava#<sekcia>).
func TestNavFourTabsOnly(t *testing.T) {
	s, store := guiShellServer(t, guiShellFakeHealth{}, 30)
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / editor = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()

	want := map[string]string{
		"nav-prehlad":  "/",
		"nav-problemy": "/problems",
		"nav-review":   "/review-queue",
		"nav-sprava":   "/sprava",
	}
	tabs := guiNavTabRe.FindAllStringSubmatch(body, -1)
	if len(tabs) != len(want) {
		t.Errorf("nav tabov = %d, očakávame práve %d (Prehľad · Problémy · Review · Správa); taby=%v",
			len(tabs), len(want), tabs)
	}
	for _, m := range tabs {
		id := m[1]
		href := ""
		if h := guiHrefRe.FindStringSubmatch(m[0]); len(h) == 2 {
			href = h[1]
		}
		exp, ok := want[id]
		if !ok {
			t.Errorf("nav: nečakaný tab data-testid=%q (nav má mať len 4 kanonické taby)", id)
			continue
		}
		if href != exp {
			t.Errorf("nav: tab %q href = %q, očakávame %q", id, href, exp)
		}
	}
	// staré nav odkazy (mimo 4 tabov) nesmú existovať ako tab
	for _, banned := range []string{"nav-kvalita", "nav-admin", "nav-config", "nav-dashboard"} {
		if strings.Contains(body, `data-testid="`+banned+`"`) {
			t.Errorf("nav: zakázaný tab data-testid=%q (staré odkazy patria do UI-18 presmerovania)", banned)
		}
	}
}

// TestNavDepsGlyphText — každý dep chip v health headeri nesie (a) glyf podľa
// stavu (ok ● · degraded ◐ · down/unknown ○), (b) title "<dep>: <stav>" a (c)
// viditeľný textový názov. Bez textu by stav niesla iba farba (WCAG 1.4.1 fail).
func TestNavDepsGlyphText(t *testing.T) {
	s, store := guiShellServer(t, guiShellFakeHealth{}, 30)
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / viewer = %d, očakávame 200", rec.Code)
	}
	body := rec.Body.String()

	cases := []struct{ dep, state, glyph string }{
		{"db", "ok", "●"},
		{"loki", "degraded", "◐"},
		{"smtp", "down", "○"},
	}
	for _, c := range cases {
		re := regexp.MustCompile(`title="` + c.dep + `: ` + c.state + `"[^>]*data-health-dep="` + c.dep +
			`"><span class="health-dot" aria-hidden="true">([●◐○])</span>` + c.dep + `</span>`)
		m := re.FindStringSubmatch(body)
		if len(m) != 2 {
			t.Errorf("dep chip %q: chýba title %q + viditeľný text názvu + glyf (markup nesedí)",
				c.dep, c.dep+": "+c.state)
			continue
		}
		if m[1] != c.glyph {
			t.Errorf("dep chip %q: glyf = %q pre stav %q, očakávame %q", c.dep, m[1], c.state, c.glyph)
		}
	}
}

// TestNavBodyDataScreen — <body> nesie data-screen="<view>" pre každú
// renderovanú obrazovku (UI-5, krok 1: kontext obrazovky pre
// klávesový register čítaný z document.body.dataset.screen). Hodnoty MUSIA
// sedieť s guiViewFromPath / .View, inak by screens[] filter v app.js ticho
// vypínal skratky na danej obrazovke. Server nastavuje atribút, JS ho len číta.
// Issue #303/UI-18: legacy obrazovky /config /admin /quality už nie sú
// samostatné view — 302 na /sprava, takže všetky tri musia skončiť na
// data-screen="sprava" (inak by skratky na novej obrazovke ticho zmizli).
func TestNavBodyDataScreen(t *testing.T) {
	shell, shellStore := guiShellServer(t, guiShellFakeHealth{}, 30)
	editor := guiMint(t, shellStore, LevelEditor, "e")
	cfgSrv, cfgStore := guiCfgAdminServer(t, WithConfigControl(newFakeConfigControl()))
	admin := guiMint(t, cfgStore, LevelAdmin, "a")
	qSrv, qStore := guiQualityServer(t,
		&fakeQualityArbitrationRead{info: sampleQualityArbitrationInfo()},
		&fakeQualityArbitrationRun{})
	viewer := guiMint(t, qStore, LevelViewer, "v")

	cases := []struct {
		srv    *Server
		cookie string
		path   string
		screen string
		legacy bool // stará obrazovka ⇒ 302 /sprava#<sekcia>
	}{
		{shell, editor, "/", "dashboard", false},
		{shell, editor, "/problems", "problems", false},
		{shell, editor, "/review-queue", "reviewqueue", false},
		{cfgSrv, admin, "/config", "sprava", true},
		{cfgSrv, admin, "/admin", "sprava", true},
		{qSrv, viewer, "/quality", "sprava", true},
	}
	for _, c := range cases {
		rec := guiReq(t, c.srv, http.MethodGet, c.path, c.cookie)
		if c.legacy {
			rec = guiSpravaFollow(t, c.srv, c.path, c.cookie)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, očakávame 200, telo=%s", c.path, rec.Code, rec.Body.String())
		}
		want := `data-screen="` + c.screen + `"`
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s: <body> nemá %s (app.js číta kontext z body.dataset.screen)",
				c.path, want)
		}
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash
// (UI-4: shell v1.2 render testy — TestNavReviewCountIsTrueCount
// (pravdivý pending počet z COUNT(*), 30 aj 10, žiadna capka), TestNavFourTabsOnly
// (práve 4 taby nav-prehlad/problemy/review/sprava, staré Kvalita/Admin odkazy
// z nav preč), TestNavDepsGlyphText (glyf podľa stavu ok ● / degraded ◐ / down ○
// + title + viditeľný text — WCAG); guiShellServer/guiShellFakeHealth/guiTestIDText
// pomocníci, fake ReviewQueueControl pending seam)

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
