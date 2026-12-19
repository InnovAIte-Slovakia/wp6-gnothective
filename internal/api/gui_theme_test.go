// gui_theme_test.go — GUI téma toggle (D3, §2.1) akceptačné
// testy.
//
// Overenie spustiteľnej akceptancie frozen-spec D3: (1) POST /theme theme=light
// ⇒ 303 + Set-Cookie theme=light a následný GET / (light cookie) server-renderuje
// <html data-theme="light"> (žiadny FOUC — atribút z cookie, nie JS); (2) neznáma
// hodnota témy ⇒ fallback "dark" (cookie aj render); (3) default bez cookie ⇒ dark;
// (4) session-auth enforcement: guest⇒302 /login, below-role⇒403 (M7: téma nemení
// oprávnenia, guard = LevelViewer = najnižšia session úroveň). Sieť/netreba:
// session store = fake clock, čisté httptest. Template tests z embed FS ⇒
// -count=1 MANDATORY (pitfall note).
package api

import (
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/web"
)

// guiThemePostReq — POST /theme s form telom theme=<value> + voliteľnou session
// cookie (guiReq/guiActionReq berú session ako parameter, ale POST /theme číta
// tému z form pola `theme`, nie z cookie; cookie je VSTUPNÝ stav témy pre re-render).
func guiThemePostReq(t *testing.T, s *Server, themeValue, session string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/theme", strings.NewReader("theme="+themeValue))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if session != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// guiThemeCookie — nájde Set-Cookie hodnotu cookie `theme` v odpovedi (D3: server
// zapisuje tému do cookie, nie do session store). ResponseRecorder nemá Cookies();
// berieme result-response (handler už dobehol) a jej Cookies().
func guiThemeCookie(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	res := rec.Result() // handler už dobehol; Result volať raz
	for _, c := range res.Cookies() {
		if c.Name == themeCookieName {
			return c.Value
		}
	}
	t.Fatalf("odpoveď neobsahuje Set-Cookie %q (cookies=%v)", themeCookieName, res.Cookies())
	return ""
}

// TestGUIThemeToggle_DarkToLightFlipsCookieAndRerender — POST /theme theme=light
// (vstup bez theme cookie = default dark) ⇒ 303 + cookie theme=light; následný
// GET / s light cookie ⇒ layout <html data-theme="light"> (server-render, 0 FOUC).
func TestGUIThemeToggle_DarkToLightFlipsCookieAndRerender(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	// POST /theme theme=light (vstupná téma = dark default, žiadna theme cookie)
	rec := guiThemePostReq(t, s, "light", v)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /theme light = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if got := guiThemeCookie(t, rec); got != "light" {
		t.Errorf("Set-Cookie theme = %q, očakávame \"light\" (prepínanie dark→light)", got)
	}

	// GET / s light cookie ⇒ server-render data-theme="light" (nie JS, žiadny FOUC)
	render := guiThemeRender(t, s, v, "light")
	if !strings.Contains(render, `data-theme="light"`) {
		t.Errorf("GET / light: telu chýba data-theme=\"light\" (server-render témy z cookie), telo=%s", render)
	}
}

// TestGUIThemeToggle_InvalidValueStaysDark — neznáma hodnota témy (theme=banana)
// ⇒ cookie theme=dark (fallback) a GET / s banana cookie ⇒ data-theme="dark"
// (guiThemeFromRequest: akceptuje iba dark/light, inak ⇒ dark, decision record D-A).
func TestGUIThemeToggle_InvalidValueStaysDark(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiThemePostReq(t, s, "banana", v)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /theme banana = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if got := guiThemeCookie(t, rec); got != "dark" {
		t.Errorf("Set-Cookie theme = %q, očakávame \"dark\" (neznáma hodnota ⇒ fallback dark)", got)
	}

	render := guiThemeRender(t, s, v, "banana")
	if !strings.Contains(render, `data-theme="dark"`) {
		t.Errorf("GET / banana: telu chýba data-theme=\"dark\" (neznáma cookie ⇒ dark), telo=%s", render)
	}
}

// TestGUIThemeToggle_DefaultDarkWithoutCookie — žiadna theme cookie ⇒ GET /
// server-renderuje data-theme="dark" (A3: absence ⇒ dark).
func TestGUIThemeToggle_DefaultDarkWithoutCookie(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)
	v := guiMint(t, store, LevelViewer, "v")

	render := guiThemeRender(t, s, v, "")
	if !strings.Contains(render, `data-theme="dark"`) {
		t.Errorf("GET / bez cookie: telu chýba data-theme=\"dark\" (default téma), telo=%s", render)
	}
	if strings.Contains(render, `data-theme="light"`) {
		t.Errorf("GET / bez cookie: neočakávame data-theme=\"light\" (default = dark)")
	}
}

// TestGUIThemeToggle_UnauthAndBelowRole — POST /theme je session-auth (D3, M7):
// guest (žiadna session) ⇒ 302 /login; guest session (LevelGuest < viewer) ⇒ 403.
func TestGUIThemeToggle_UnauthAndBelowRole(t *testing.T) {
	s, store, _, _, _ := guiE2EServer(t, nil)

	// žiadna session ⇒ 302 /login (GUI nemá Bearer 401)
	recGuest := guiThemePostReq(t, s, "light", "")
	if recGuest.Code != http.StatusFound {
		t.Fatalf("POST /theme guest = %d, očakávame 302 /login, telo=%s", recGuest.Code, recGuest.Body.String())
	}
	if loc := recGuest.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest 302 Location = %q, očakávame /login", loc)
	}

	// guest session (LevelGuest) ⇒ below viewer+ ⇒ 403
	guest := guiMint(t, store, LevelGuest, "g")
	recGuestSession := guiThemePostReq(t, s, "light", guest)
	if recGuestSession.Code != http.StatusForbidden {
		t.Fatalf("POST /theme guest-session = %d, očakávame 403 (below viewer+), telo=%s", recGuestSession.Code, recGuestSession.Body.String())
	}
}

// guiThemeRender — GET / (dashboard) s danou theme cookie; vráti renderované HTML
// (layout nesie data-theme z guiThemeFromRequest).
func guiThemeRender(t *testing.T, s *Server, session, theme string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if session != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	}
	if theme != "" {
		req.AddCookie(&http.Cookie{Name: themeCookieName, Value: theme})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / theme-render = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// ===========================================================================
// Token layer rev. 2 (vlna F1 M7) — overuje sa app.css z web.Assets
// teda PRESNE tie bajty, ktoré server servíruje na /static/app.css
// (internal/api/server.go: http.FileServerFS(web.Assets)). Kontrast sa počíta
// programaticky podľa WCAG 2.1 (relative luminance), nie ručnou tabuľkou.
// ===========================================================================

// guiThemeRev2ColorTokens — farebné tokeny PRÍLOHY C (prototyp v1.2 `:root`);
// musia byť v `:root` AJ v light override (inak light ticho zdedí dark hodnoty
// a stratí kontrast — riziko vytiahnuté v). `--inset` je jediný
// doplnok mimo PRÍLOHU C: potrebný pre legacy alias `--bg-inset`.
var guiThemeRev2ColorTokens = []string{
	"bg", "surface", "elev", "border", "border-strong", "inset",
	"tx", "tx2", "tx3", "teal",
	"p1", "p2", "p3", "p4",
	"proven", "unproven", "unresolved",
	"dep-ok", "dep-part", "dep-down",
}

// guiThemeLegacyAliases — prechodná alias vrstva (F1, assumption A6): staré mená
// tokenov ostávajú ako var() indirekcie na rev. 2, aby sa v #286 nemuselo
// migrovať ~900 riadkov komponentov. Hodnota NESMIE byť hex — inak by light
// override alias neprepol a kontrast by ticho padol.
var guiThemeLegacyAliases = []string{
	"bg-app", "bg-surface", "bg-elevated", "bg-inset",
	"border-subtle", "border-default",
	"text-primary", "text-secondary", "text-disabled", "text-inverse",
	"accent", "accent-hover", "accent-subtle",
	"sev-critical", "sev-high", "sev-medium", "sev-low",
	"state-active", "state-stale", "state-muted",
	"state-resolved", "state-failed", "state-stalled",
	"health-ok", "health-degraded", "health-down", "health-unknown",
	"font-sans", "font-mono",
}

// guiThemeCSS — servírovaný app.css (jeden mount point: web.Assets → /static).
func guiThemeCSS(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(web.Assets, "app.css")
	if err != nil {
		t.Fatalf("web.Assets neobsahuje app.css: %v", err)
	}
	return string(b)
}

// guiCSSStripComments — odstráni /* … */ (issue referencie typu "#126"
// by inak kolidovali s hex regexom; komentár nikdy nenese farbu).
func guiCSSStripComments(css string) string {
	return regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(css, "")
}

// guiCSSBlockBody — telo bloku `selector { … }`; bloky v app.css nie sú
// vnorené, takže prvý "}" blok uzatvára.
func guiCSSBlockBody(t *testing.T, css, selector string) string {
	t.Helper()
	clean := guiCSSStripComments(css)
	idx := strings.Index(clean, selector)
	if idx < 0 {
		t.Fatalf("app.css neobsahuje blok %q (token layer rev. 2 chýba)", selector)
	}
	open := strings.Index(clean[idx:], "{")
	if open < 0 {
		t.Fatalf("blok %q nemá otváraciu zátvorku", selector)
	}
	rest := clean[idx+open+1:]
	end := strings.Index(rest, "}")
	if end < 0 {
		t.Fatalf("blok %q nemá uzatváraciu zátvorku", selector)
	}
	return rest[:end]
}

// guiCSSTokenBlock — map[token bez "--"]hodnota pre daný blok.
func guiCSSTokenBlock(t *testing.T, css, selector string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, decl := range strings.Split(guiCSSBlockBody(t, css, selector), ";") {
		name, value, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if !strings.HasPrefix(name, "--") {
			continue
		}
		out[strings.TrimPrefix(name, "--")] = strings.TrimSpace(value)
	}
	return out
}

// guiCSSStripBlock — odstráni blok `selector { … }` z CSS (pre "0 hex mimo
// token blokov" sken).
func guiCSSStripBlock(t *testing.T, css, selector string) string {
	t.Helper()
	clean := guiCSSStripComments(css)
	idx := strings.Index(clean, selector)
	if idx < 0 {
		t.Fatalf("app.css neobsahuje blok %q", selector)
	}
	open := strings.Index(clean[idx:], "{")
	end := strings.Index(clean[idx+open+1:], "}")
	if open < 0 || end < 0 {
		t.Fatalf("blok %q nemá uzavreté zátvorky", selector)
	}
	return clean[:idx] + clean[idx+open+1+end+1:]
}

// guiWCAGChannel — linearizácia sRGB kanála (WCAG 2.1, relative luminance).
func guiWCAGChannel(c float64) float64 {
	c /= 255
	if c <= 0.04045 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

// guiWCAGLuminance — relatívna luminancia farby; akceptuje výhradne 6-ciferný
// "#rrggbb" (iný zápis v token layeri = chyba, nie tichý fallback).
func guiWCAGLuminance(hex string) (float64, bool) {
	if len(hex) != 7 || hex[0] != '#' {
		return 0, false
	}
	v, err := strconv.ParseUint(hex[1:], 16, 32)
	if err != nil {
		return 0, false
	}
	r := float64((v >> 16) & 0xFF)
	g := float64((v >> 8) & 0xFF)
	b := float64(v & 0xFF)
	return 0.2126*guiWCAGChannel(r) + 0.7152*guiWCAGChannel(g) + 0.0722*guiWCAGChannel(b), true
}

// guiWCAGContrast — kontrastný pomer (Lmax+0,05)/(Lmin+0,05), WCAG 2.1.
func guiWCAGContrast(fgHex, bgHex string) (float64, bool) {
	fg, ok := guiWCAGLuminance(fgHex)
	if !ok {
		return 0, false
	}
	bg, ok := guiWCAGLuminance(bgHex)
	if !ok {
		return 0, false
	}
	hi, lo := fg, bg
	if lo > hi {
		hi, lo = lo, hi
	}
	return (hi + 0.05) / (lo + 0.05), true
}

// TestThemeTokensRev2Present — všetky tokeny rev. 2 (PRÍLOHA C = prototyp v1.2)
// musia byť v servovanom app.css, light override musí redefinovať každý farebný
// token a legacy alias vrstva musí zostať var() indirekciou.
func TestThemeTokensRev2Present(t *testing.T) {
	css := guiThemeCSS(t)
	dark := guiCSSTokenBlock(t, css, ":root")
	light := guiCSSTokenBlock(t, css, `[data-theme="light"]`)

	for _, name := range guiThemeRev2ColorTokens {
		if _, ok := dark[name]; !ok {
			t.Errorf(":root nemá token rev. 2 --%s (PRÍLOHA C)", name)
		}
		if _, ok := light[name]; !ok {
			t.Errorf("[data-theme=\"light\"] nereedefinuje --%s (light by zdedil dark hodnotu a stratil kontrast)", name)
		}
	}
	if _, ok := dark["mono"]; !ok {
		t.Errorf(":root nemá --mono (PRÍLOHA C)")
	}
	if _, ok := dark["sans"]; !ok {
		t.Errorf(":root nemá --sans (PRÍLOHA C)")
	}

	for _, name := range guiThemeLegacyAliases {
		value, ok := dark[name]
		if !ok {
			t.Errorf(":root nemá legacy alias --%s (komponenty z #286 sa nemigrujú)", name)
			continue
		}
		if strings.Contains(value, "#") {
			t.Errorf("legacy alias --%s = %q je hex, očakávame var()/color-mix indirekciu (light override by ho neprepol)", name, value)
		}
	}
}

// TestThemeTokensRev2ContrastAA — WCAG 2.1 AA (4,5:1) pre textové tokeny voči
// --bg aj --surface, v DARK aj LIGHT. Light režim = riziko (svetlé
// hodnoty z dark palety na svetlom povrchu padajú), preto sa počíta oboma
// smermi v jednom teste. --tx3 voči --surface je zámerne na hrane (4,50:1).
func TestThemeTokensRev2ContrastAA(t *testing.T) {
	css := guiThemeCSS(t)
	themes := []struct {
		name   string
		tokens map[string]string
	}{
		{"dark", guiCSSTokenBlock(t, css, ":root")},
		{"light", guiCSSTokenBlock(t, css, `[data-theme="light"]`)},
	}
	textTokens := []string{"tx", "tx2", "tx3", "teal", "proven", "unproven", "p1"}
	backgrounds := []string{"bg", "surface"}
	const minRatio = 4.5

	for _, theme := range themes {
		for _, bg := range backgrounds {
			bgHex, ok := theme.tokens[bg]
			if !ok {
				t.Errorf("%s: chýba --%s", theme.name, bg)
				continue
			}
			if _, ok := guiWCAGLuminance(bgHex); !ok {
				t.Errorf("%s: --%s = %q nie je 6-ciferný hex", theme.name, bg, bgHex)
				continue
			}
			for _, tok := range textTokens {
				fgHex, ok := theme.tokens[tok]
				if !ok {
					t.Errorf("%s: chýba --%s", theme.name, tok)
					continue
				}
				ratio, ok := guiWCAGContrast(fgHex, bgHex)
				if !ok {
					t.Errorf("%s: --%s = %q nie je 6-ciferný hex", theme.name, tok, fgHex)
					continue
				}
				if ratio < minRatio {
					t.Errorf("%s: --%s %s na --%s %s = %.3f:1 < %.1f:1 (WCAG 2.1 AA text)",
						theme.name, tok, fgHex, bg, bgHex, ratio, minRatio)
					continue
				}
				t.Logf("%s: --%s %s na --%s %s = %.3f:1", theme.name, tok, fgHex, bg, bgHex, ratio)
			}
		}
	}
}

// TestThemeNoHexOutsideTokenBlocks — 0 hex literálov mimo `:root` a light
// override bloku (AK #286: token layer je jediné miesto s farbou; komponenty
// konzumujú len var(--…)). Komentáre sa pred skenom odstraňujú (issue #N).
func TestThemeNoHexOutsideTokenBlocks(t *testing.T) {
	css := guiThemeCSS(t)
	rest := guiCSSStripBlock(t, css, ":root")
	rest = guiCSSStripBlock(t, rest, `[data-theme="light"]`)
	hexRe := regexp.MustCompile(`#[0-9A-Fa-f]{3,8}\b`)
	for _, m := range hexRe.FindAllStringIndex(rest, -1) {
		line := 1 + strings.Count(rest[:m[0]], "\n")
		t.Errorf("hex literál %q mimo token blokov (riadok %d) — musí byť token v :root/light override",
			rest[m[0]:m[1]], line)
	}
}

// TestThemeSelectorUniqueness — prototyp v1.2 duplikoval pravidlá (chyba K-2);
// v app.css musí byť každý z týchto selektorov práve raz (AK #286).
func TestThemeSelectorUniqueness(t *testing.T) {
	css := guiCSSStripComments(guiThemeCSS(t))
	for _, sel := range []string{".wrap-split.nosplit", "nav.tabs button:focus-visible", ".btn.armed"} {
		if got := strings.Count(css, sel); got != 1 {
			t.Errorf("selektor %q je v app.css %dx, očakávame práve 1x (K-2 duplicita)", sel, got)
		}
	}
}

// TestThemeRev2PrimitiveClassesPresent — triedy z kroku 4: severity
// pruh (.sev-bar-P1..P4, 3 px ľavý pruh) a verdikt badge (.badge.b-*) musia byť
// v servovanom app.css práve raz (K-2: prototyp triedy duplikoval).
func TestThemeRev2PrimitiveClassesPresent(t *testing.T) {
	css := guiCSSStripComments(guiThemeCSS(t))
	classes := []string{
		".sev-bar-P1", ".sev-bar-P2", ".sev-bar-P3", ".sev-bar-P4",
		".badge.b-proven", ".badge.b-unproven", ".badge.b-unresolved",
		".badge.b-cand", ".badge.b-elim", ".badge.b-disputed",
	}
	for _, class := range classes {
		if got := strings.Count(css, class); got != 1 {
			t.Errorf("trieda %q je v app.css %dx, očakávame práve 1x", class, got)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
