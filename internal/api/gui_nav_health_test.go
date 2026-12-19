// GUI nav-health partial — akceptačné unit testy (D2 / F-803).
//
// Overenie spustiteľnej akceptancie frozen-spec S3: (1) session-auth route
// GET /partials/nav-health vráti health-chip HTML (deps bodky + outbox badge);
// (2) unauth ⇒ 302 /login (rovnaký režim ako GET views, session-auth enforcement);
// (3) layout server-renderuje chip na KAŽDEJ requeste cez štandardný dashboard
// GET (embed nevyžaduje volanie partial route); (4) nil seam ⇒ úprimná neprítomnosť
// (health-unknown fallback, žiadny badge, pitfall note, ADR D-B). Dáta z TEJ
// ISTEJ HealthStatus() čo /admin (gui_config_admin.go:446) — 0 nových query (M2).
// Sieť/netreba: session store = fake clock (guiCfgAdminServer), čisté httptest.
// Template tests z embed FS ⇒ -count=1 MANDATORY (pitfall note).
package api

import (
	"net/http"
	"strings"
	"testing"
)

// guiNavHealthFakeHealth — HealthStatusProvider nosič pre nav-health chip test
// (D2, F-803). Kanonických 5 deps (db/loki/llm/keycloak/smtp, mount-závislý
// rozsah — iterované dynamicky, NIE hardcoded), jeden down (llm) + outbox pending.
// Zrkadlo guiCfgAdminFakeHealth (gui_config_admin_test.go) ale s full deps setom.
type guiNavHealthFakeHealth struct{ pending int }

func (h guiNavHealthFakeHealth) HealthStatus() HealthStatus {
	return HealthStatus{
		Deps: []HealthDep{
			{Name: "db", State: "ok"},
			{Name: "loki", State: "ok"},
			{Name: "llm", State: "down"},
			{Name: "keycloak", State: "ok"},
			{Name: "smtp", State: "ok"},
		},
		OutboxDepth:          h.pending,
		OldestPendingSeconds: 42.5,
		PendingCount:         h.pending,
	}
}

// guiNavHealthServer — montáž s GUI + voliteľným health seamom (WithHealthStatus).
// Reuse guiCfgAdminServer (ten istý store/flow/renderer), health doplnený option.
func guiNavHealthServer(t *testing.T, opts ...ServerOption) (*Server, *SessionStore) {
	t.Helper()
	return guiCfgAdminServer(t, opts...)
}

// --- (1) partial route: deps + down state + outbox badge, session-auth ---

// TestGUINavHealth_PartialRendersDepsDownAndOutbox — viewer GET /partials/nav-health
// ⇒ 200 HTML: každý dep name (db/loki/llm/keycloak/smtp), .health-down pre down
// stav (llm), outbox badge count (3). Dôkaz D2 (dynamická iterácia + F-803 badge).
func TestGUINavHealth_PartialRendersDepsDownAndOutbox(t *testing.T) {
	s, store := guiNavHealthServer(t, WithHealthStatus(guiNavHealthFakeHealth{pending: 3}))
	cookie := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/partials/nav-health", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/nav-health viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q, očakávame text/html", ct)
	}
	body := rec.Body.String()
	// každý dep name prítomný (dynamická iterácia Deps, D2)
	for _, dep := range []string{"db", "loki", "llm", "keycloak", "smtp"} {
		if !strings.Contains(body, `data-health-dep="`+dep+`"`) {
			t.Errorf("nav-health partial: chýba dep %q (data-health-dep)", dep)
		}
	}
	// down stav ⇒ .health-down (llm)
	if !strings.Contains(body, "health-down") {
		t.Errorf("nav-health partial: chýba .health-down pre down stav (llm)")
	}
	// outbox badge: count text + title F-803 sémantika (pending)
	if !strings.Contains(body, ">3<") {
		t.Errorf("nav-health partial: chýba outbox badge count '3' (F-803 pending)")
	}
	if !strings.Contains(body, "awaiting delivery") {
		t.Errorf("nav-health partial: chýba F-803 title 'awaiting delivery'")
	}
}

// TestGUINavHealth_UnauthRedirectsToLogin — žiadna session ⇒ 302 /login
// (session-auth enforcement, rovnaký režim ako GET views; GUI nemá Bearer 401).
func TestGUINavHealth_UnauthRedirectsToLogin(t *testing.T) {
	s, _ := guiNavHealthServer(t, WithHealthStatus(guiNavHealthFakeHealth{pending: 3}))

	rec := guiReq(t, s, http.MethodGet, "/partials/nav-health", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /partials/nav-health unauth = %d, očakávame 302 /login, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("unauth 302 Location = %q, očakávame /login", loc)
	}
}

// TestGUINavHealth_BelowRoleRedirects — guest session (LevelGuest, zero subject?
// no — guest má subject) ⇒ viewer+ guard: guest < viewer ⇒ 302 /login (GUI 302,
// nie 403, lebo guiGuard: Subject prítomný ale LevelGuest < LevelViewer... overíme).
// Poznámka: guiGuard vracia 302 pre prázdny Subject, 403 pre below-role. Guest má
// Subject → below viewer ⇒ 403. Overenie že partial je session-auth guardovaný.
func TestGUINavHealth_GuestBelowViewerForbidden(t *testing.T) {
	s, store := guiNavHealthServer(t, WithHealthStatus(guiNavHealthFakeHealth{pending: 3}))
	guest := guiMint(t, store, LevelGuest, "g")

	rec := guiReq(t, s, http.MethodGet, "/partials/nav-health", guest)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("GET /partials/nav-health guest = %d, očakávame 403 (below viewer+), telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("403 Content-Type = %q, očakávame application/problem+json", ct)
	}
}

// --- (3) layout embed: chip na každej requeste cez dashboard GET (nie partial) ---

// TestGUINavHealth_LayoutEmbedsChipOnDashboard — viewer GET / (dashboard) ⇒ 200
// HTML obsahuje health chip (deps + health-down + outbox badge). Dôkaz že layout
// server-renderuje chip server-side na každej view bez potreby volať partial route
// (D2: embed + route = ten istý chip z guiGuard choke pointu).
func TestGUINavHealth_LayoutEmbedsChipOnDashboard(t *testing.T) {
	s, store := guiNavHealthServer(t, WithHealthStatus(guiNavHealthFakeHealth{pending: 3}))
	cookie := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// chip prítomný v navigácii (layout embed, nie partial route)
	for _, want := range []string{`data-health-dep="llm"`, "health-down", ">3<"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard layout: chýba health chip obsah %q (embed nezafungoval?)", want)
		}
	}
}

// --- (4) nil seam ⇒ úprimná neprítomnosť (health-unknown fallback, žiadny badge) ---

// TestGUINavHealth_NilSeamUnknownFallbackNoBadge — server BEZ WithHealthStatus
// (s.health == nil) ⇒ guiGuard populate HealthChip = guiHealthChipFrom(nil) =
// prázdny HealthStatus ⇒ chip vykreslí health-unknown fallback (0 deps) a ŽIADNY
// outbox badge (PendingCount 0). Dôkaz nil-guard (ADR D-B, pitfall note).
func TestGUINavHealth_NilSeamUnknownFallbackNoBadge(t *testing.T) {
	// žiadne WithHealthStatus ⇒ s.health nil
	s, store := guiNavHealthServer(t)
	cookie := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/partials/nav-health", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/nav-health nil-seam = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "health-unknown") {
		t.Errorf("nav-health nil-seam: chýba health-unknown fallback (úprimná neprítomnosť)")
	}
	if strings.Contains(body, "outbox-badge") || strings.Contains(body, ">0<") {
		t.Errorf("nav-health nil-seam: NEMÁ byť outbox badge pri prázdnej fronte")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5

// ---: outbox badge = odkaz len pre admin+, inak neodkazový indikátor ---

// TestGUINavHealth_OutboxBadgeNonLinkBelowAdmin — (F-803): pre roly
// pod admin (viewer, editor) badge ostáva VIDITEĽNÝ (count, title, trieda
// .outbox-badge, data-outbox-pending) — prevádzková transparentnosť — ale NIE je
// odkaz: /admin je admin-only, klik by pre tieto roly skončil 403 (mŕtvy klik).
// Šablóna preto renderuje <span class="chip outbox-badge"> bez href.
func TestGUINavHealth_OutboxBadgeNonLinkBelowAdmin(t *testing.T) {
	for _, lvl := range []RoleLevel{LevelViewer, LevelEditor} {
		t.Run(lvl.String(), func(t *testing.T) {
			s, store := guiNavHealthServer(t, WithHealthStatus(guiNavHealthFakeHealth{pending: 3}))
			cookie := guiMint(t, store, lvl, lvl.String())

			rec := guiReq(t, s, http.MethodGet, "/partials/nav-health", cookie)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /partials/nav-health %s = %d, očakávame 200, telo=%s", lvl, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			// badge viditeľný: trieda + count + title sémantika + data atribút
			if !strings.Contains(body, `class="chip outbox-badge"`) {
				t.Errorf("%s: chýba outbox badge (class chip outbox-badge) — badge musí ostať viditeľný", lvl)
			}
			if !strings.Contains(body, `data-outbox-pending="3"`) {
				t.Errorf("%s: chýba data-outbox-pending=3 (zachovaný atribút pre wall/JS čítanie)", lvl)
			}
			if !strings.Contains(body, "awaiting delivery") {
				t.Errorf("%s: chýba F-803 title 'awaiting delivery' (title sémantika zachovaná)", lvl)
			}
			// neodkazový indikátor: žiadny href na /admin ani <a> element badge
			if strings.Contains(body, `href="/admin"`) {
				t.Errorf("%s: badge nesie href=\"/admin\" — /admin je admin-only, klik by skončil 403", lvl)
			}
			if strings.Contains(body, `<a class="chip outbox-badge"`) {
				t.Errorf("%s: badge je vykreslený ako <a> — roly pod admin majú dostať neodkazový indikátor", lvl)
			}
		})
	}
}

// TestGUINavHealth_OutboxBadgeLinkForAdmin — admin+ si drží pôvodný drill-down:
// badge je odkaz na /admin (rovnaké správanie ako pred #337).
func TestGUINavHealth_OutboxBadgeLinkForAdmin(t *testing.T) {
	s, store := guiNavHealthServer(t, WithHealthStatus(guiNavHealthFakeHealth{pending: 3}))
	cookie := guiMint(t, store, LevelAdmin, "a")

	rec := guiReq(t, s, http.MethodGet, "/partials/nav-health", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /partials/nav-health admin = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<a class="chip outbox-badge" href="/admin"`) {
		t.Errorf("admin: badge nemá byť <a href=\"/admin\">, telo=%s", body)
	}
	if !strings.Contains(body, `data-outbox-pending="3"`) {
		t.Errorf("admin: chýba data-outbox-pending=3")
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (TestGUINavHealth_OutboxBadgeNonLinkBelowAdmin (viewer+editor ⇒ badge viditeľný bez href/<a>) + TestGUINavHealth_OutboxBadgeLinkForAdmin (admin+ ⇒ <a href="/admin"> zachovaný); pokrýva.OutboxBadgeAdminLink z guiHealthChipFrom)
