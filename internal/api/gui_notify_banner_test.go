// GUI notifikačný banner + admin dead-letter počet — akceptačné unit testy
// (review finding, D5/D6, AK-2).
//
// Overenie spustiteľnej akceptancie frozen-spec: (1) pri zdravom stave banner
// „notifikácie nedoručované" v layoute NIE JE (žiadny šum); (2) eskalovaný
// výpadok doručovania (HealthStatus.Reason) banner zobrazí aj s dôvodom;
// (3) dead-letter riadky (HealthStatus.DeadLetterCount > 0) banner zobrazia
// bez dôvodu; (4) /admin outbox karta nesie dead-letter počet z toho istého
// health seamu. Príznak banneru odvodzuje guiHealthChipFrom (jediný choke
// point) — testy idú cez plný router (layout render), nie cez šablónu priamo.
//
// Template tests z embed FS ⇒ -count=1 MANDATORY (pitfall note).
package api

import (
	"html"
	"net/http"
	"strings"
	"testing"
)

// guiNotifyBannerFakeHealth — HealthStatusProvider s ovládateľným dôvodom a
// dead-letter počtom (deps sú zdravé, aby banner nemohol vzniknúť z inej príčiny).
type guiNotifyBannerFakeHealth struct {
	reason          string
	deadLetterCount int
}

func (h guiNotifyBannerFakeHealth) HealthStatus() HealthStatus {
	return HealthStatus{
		Deps:            []HealthDep{{Name: "db", State: "ok"}, {Name: "smtp", State: "ok"}},
		Reason:          h.reason,
		DeadLetterCount: h.deadLetterCount,
	}
}

const guiNotifyBannerText = "notifications not delivered"

// TestGUINotifyBanner_HiddenWhenHealthy — zdravý stav (žiadny dôvod, žiadne
// dead-letter riadky) ⇒ layout banner nevykreslí (text ani trieda).
func TestGUINotifyBanner_HiddenWhenHealthy(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithHealthStatus(guiNotifyBannerFakeHealth{}))
	cookie := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); strings.Contains(body, guiNotifyBannerText) {
		t.Errorf("zdravý stav NESMIE vykresliť banner %q", guiNotifyBannerText)
	}
}

// TestGUINotifyBanner_VisibleOnEscalatedOutage — Reason (trvajúci výpadok
// doručovania) ⇒ banner s triedou .warn-banner, doslovným textom a dôvodom.
func TestGUINotifyBanner_VisibleOnEscalatedOutage(t *testing.T) {
	const reason = "smtp unreachable >5m (since 2026-10-27T20:00:00Z)"
	s, store := guiCfgAdminServer(t, WithHealthStatus(guiNotifyBannerFakeHealth{reason: reason}))
	cookie := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `class="warn-banner"`) {
		t.Errorf("banner pri eskalovanom výpadku chýba (.warn-banner), telo=%s", body)
	}
	if !strings.Contains(body, guiNotifyBannerText) {
		t.Errorf("banneru chýba doslovný text %q", guiNotifyBannerText)
	}
	if !strings.Contains(body, html.EscapeString(reason)) {
		t.Errorf("banneru chýba dôvod %q (operátor má vidieť od kedy; html/template escapuje > na &gt;)", reason)
	}
}

// TestGUINotifyBanner_VisibleOnDeadLetters — dead-letter riadky bez dôvodu
// (smtp sa už zotavil, ale správy ostali terminal) ⇒ banner sa zobrazí aj tak:
// nedoručené notifikácie sú fakt, nie dôsledok práve bežiaceho výpadku.
func TestGUINotifyBanner_VisibleOnDeadLetters(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithHealthStatus(guiNotifyBannerFakeHealth{deadLetterCount: 2}))
	cookie := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `class="warn-banner"`) || !strings.Contains(body, guiNotifyBannerText) {
		t.Errorf("dead-letter riadky musia zobraziť banner %q, telo=%s", guiNotifyBannerText, body)
	}
	// Bez dôvodu sa za text nelepí pomlčka s prázdnym zvyškom.
	if strings.Contains(body, guiNotifyBannerText+" — ") {
		t.Errorf("banner bez dôvodu nesmie mať prázdny dodatok za pomlčkou")
	}
}

// TestGUIAdminOutbox_DeadLetterCount — /admin outbox karta nesie dead-letter
// počet z health seamu (D6); nula je explicitná hodnota, nie prázdno.
func TestGUIAdminOutbox_DeadLetterCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		want  string
	}{
		{name: "dead letters present", count: 4, want: `data-outbox-dead-letter="4"`},
		{name: "no dead letters", count: 0, want: `data-outbox-dead-letter="0"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store := guiCfgAdminServer(t, WithHealthStatus(guiNotifyBannerFakeHealth{deadLetterCount: tc.count}))
			cookie := guiMint(t, store, LevelAdmin, "a")

			// UI-18: /admin je 302 /sprava#admin — karta outbox žije
			// v sekcii #outbox konsolidovanej Správy, asserty nezmenené.
			rec := guiSpravaFollow(t, s, "/admin", cookie)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /admin (→ /sprava#admin) admin = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, tc.want) {
				t.Errorf("/admin outbox karta: chýba %q (dead-letter počet, D6)", tc.want)
			}
			if !strings.Contains(body, "dead-lettered · notifications that exhausted their attempts") {
				t.Errorf("/admin outbox karta: chýba label dead-letter počtu")
			}
		})
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
