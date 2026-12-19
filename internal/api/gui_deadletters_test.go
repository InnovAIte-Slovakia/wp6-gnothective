// Testy GUI DLQ karty + requeue akcie na /admin (requirement S2
// UC-15). Render kontrakty (badge, tabuľka reason/entity_id/failed_at/attempts,
// payload title tooltip, per-row Requeue markup) + guard/dual-mode/error
// mapping cez CELÝ server (full ServeHTTP router + session middleware + fake
// seamy, mirror gui_config_admin_test.go/gui_hxrefresh_test.go). Sieť: session
// store in-memory (fake clock), fake DLQ seamy, čisté httptest.
package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// guiTestDLQID / guiTestDLQEntityID — kanonické UUID (pathCanonicalID vyžaduje
// 36-znakový lowercase tvar; entity = investigation id zo snapshotu).
const (
	guiTestDLQID       = "019a5f47-1d2e-7000-8000-00000000000a"
	guiTestDLQEntityID = "019a5f47-1d2e-7000-8000-00000000000b"
)

// fakeDeadLetterRequeue — in-memory DeadLetterRequeuer; ids dokumentuje volania
// (guard vetvy seam NEVOLAJÚ), err = simulovaná chyba seamu.
type fakeDeadLetterRequeue struct {
	err error
	ids []string
}

func (f *fakeDeadLetterRequeue) RequeueDeadLetter(_ context.Context, id string) error {
	f.ids = append(f.ids, id)
	return f.err
}

// TestGUIDeadLetters_CardRenderMarkup — karta „Dead letters" (requirement S2) priamo
// z guiAdminData: badge (len riadkov) + tabuľka (reason/entity/failed_at/
// attempts) + payload ako title tooltip (JSON snapshot na entity bunke) +
// per-row Requeue form (action/method no-JS fallback + hx-post → #toast-stack,
// P3 S3). Precedent: gui_views_test render smoke (requirements).
// Issue #303/UI-18: stará view admin.html je partial sprava.html ⇒ render ide
// cez sprava wrapper (sekcia #outbox), obsahové asserty nezmenené.
func TestGUIDeadLetters_CardRenderMarkup(t *testing.T) {
	entry := deadLetterTestEntry(guiTestDLQID, guiTestDLQEntityID)
	body := renderSpravaForTest(t, LevelAdmin, "a@example.com", guiSpravaData{Admin: &guiAdminData{
		DeadLetters:      guiDeadLettersFrom([]DeadLetterEntry{entry}),
		DeadLettersReady: true,
	}})
	if !strings.Contains(body, `<h2>Dead letters</h2>`) {
		t.Errorf("telu chýba DLQ karta (h2), telo=%s", body)
	}
	wants := []string{
		`title="dead-lettered investigations">1</span>`, // badge count = 1 riadok
		"protocol_error",                         // reason
		guiTestDLQEntityID,                       // entity id
		`data-copy="` + guiTestDLQEntityID + `"`, // copy delegácia
		"stall_reason",                           // payload title tooltip (JSON snapshot)
		`action="/admin/dead-letters/` + guiTestDLQID + `/requeue"`,
		`hx-post="/admin/dead-letters/` + guiTestDLQID + `/requeue"`,
		`hx-target="#toast-stack"`,
		">Requeue</button>",
	}
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("DLQ karta: telu chýba %q", want)
		}
	}
}

// TestGUIDeadLetters_AdminCardWiring — GET /admin (302 /sprava#admin, issue
// #303/UI-18) cez plný guiAdminPayload (S2 wiring): riadky / prázdny DLQ /
// chyba čítania / nil seam. Nil seam a chyba čítania ⇒ úprimný placeholder
// (D2: 200, nikdy 500 za chýbajúci zdroj); prázdny DLQ je pravdivý stav
// („No dead-lettered…"), nie placeholder.
func TestGUIDeadLetters_AdminCardWiring(t *testing.T) {
	renderAdmin := func(t *testing.T, opts ...ServerOption) string {
		t.Helper()
		s, store := guiCfgAdminServer(t, opts...)
		admin := guiMint(t, store, LevelAdmin, "a")
		rec := guiSpravaFollow(t, s, "/admin", admin)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /admin (→ /sprava#admin) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	t.Run("rows", func(t *testing.T) {
		fake := &fakeDeadLetterRead{entries: []DeadLetterEntry{deadLetterTestEntry(guiTestDLQID, guiTestDLQEntityID)}}
		body := renderAdmin(t, WithDeadLetterReader(fake))
		for _, want := range []string{guiTestDLQEntityID, "protocol_error", ">Requeue</button>"} {
			if !strings.Contains(body, want) {
				t.Errorf("karta nemá %q, telo=%s", want, body)
			}
		}
	})
	t.Run("empty", func(t *testing.T) {
		body := renderAdmin(t, WithDeadLetterReader(&fakeDeadLetterRead{}))
		if !strings.Contains(body, "No dead-lettered investigations.") {
			t.Errorf("prázdny DLQ: telu chýba honest empty stav, telo=%s", body)
		}
	})
	t.Run("reader_error", func(t *testing.T) {
		body := renderAdmin(t, WithDeadLetterReader(&fakeDeadLetterRead{err: errors.New("db down")}))
		if !strings.Contains(body, "Dead letters unavailable.") {
			t.Errorf("chyba čítania: telu chýba úprimný placeholder, telo=%s", body)
		}
		if strings.Contains(body, ">Requeue</button>") {
			t.Errorf("chyba čítania: requeue button nemá byť renderovaný")
		}
	})
	t.Run("nil_seam", func(t *testing.T) {
		body := renderAdmin(t)
		if !strings.Contains(body, "Dead letters unavailable.") {
			t.Errorf("nil seam: telu chýba úprimný placeholder, telo=%s", body)
		}
	})
}

// TestGUIDeadLetterRequeue_GuardMatrix — guard reťaz guiActionGuardLevel
// (LevelAdmin): unauth ⇒ 302 /login, viewer aj editor ⇒ 403; seam NEVOLANÝ
// (guard zlyhá skôr). Precedent: gui_config_admin_test UC-14 viewer vetvy.
func TestGUIDeadLetterRequeue_GuardMatrix(t *testing.T) {
	fake := &fakeDeadLetterRequeue{}
	s, store := guiCfgAdminServer(t, WithDeadLetterRequeuer(fake))
	path := "/admin/dead-letters/" + guiTestDLQID + "/requeue"

	recGuest := guiFeedbackReq(t, s, path, "", "", "http://localhost/admin")
	if recGuest.Code != http.StatusFound || recGuest.Header().Get("Location") != "/login" {
		t.Fatalf("unauth = %d Location=%q, očakávame 302 /login", recGuest.Code, recGuest.Header().Get("Location"))
	}
	for _, lvl := range []RoleLevel{LevelViewer, LevelEditor} {
		cookie := guiMint(t, store, lvl, "x")
		rec := guiFeedbackReq(t, s, path, "", cookie, "http://localhost/admin")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("level %d = %d, očakávame 403, telo=%s", lvl, rec.Code, rec.Body.String())
		}
	}
	if len(fake.ids) != 0 {
		t.Errorf("guard vetvy: seam NESMIE byť volaný, ids=%v", fake.ids)
	}
}

// TestGUIDeadLetterRequeue_DualModeSuccess — admin úspech: ne-htmx ⇒ 303 na
// sanitizovaný referer (/admin), htmx ⇒ 200 success toast „Dead letter
// requeued" (P3 S3); seam dostal kanonický UUID (2× volanie = 2×
// seam záznam, DLQ riadok ostáva — retencia je vec seamu, S3).
func TestGUIDeadLetterRequeue_DualModeSuccess(t *testing.T) {
	fake := &fakeDeadLetterRequeue{}
	s, store := guiCfgAdminServer(t, WithDeadLetterRequeuer(fake))
	admin := guiMint(t, store, LevelAdmin, "a")
	path := "/admin/dead-letters/" + guiTestDLQID + "/requeue"

	rec := guiFeedbackReq(t, s, path, "", admin, "http://localhost/admin")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("ne-htmx requeue = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/admin" {
		t.Errorf("303 Location = %q, očakávame /admin", loc)
	}

	recHX := guiHXPostReq(t, s, path, "", admin, "http://localhost/admin")
	if recHX.Code != http.StatusOK {
		t.Fatalf("HX requeue = %d, očakávame 200, telo=%s", recHX.Code, recHX.Body.String())
	}
	hxBody := recHX.Body.String()
	if !strings.Contains(hxBody, "Dead letter requeued") || !strings.Contains(hxBody, "toast-success") {
		t.Errorf("HX requeue: telu chýba success toast, telo=%s", hxBody)
	}
	if len(fake.ids) != 2 || fake.ids[0] != guiTestDLQID || fake.ids[1] != guiTestDLQID {
		t.Errorf("seam ids = %v, očakávame 2× %s", fake.ids, guiTestDLQID)
	}
}

// TestGUIDeadLetterRequeue_ErrorMapping — ErrDeadLetterNotRequeueable ⇒ 409
// (htmx toast / ne-htmx banner + status), iná chyba ⇒ 500, nekanonický UUID ⇒
// 400 a seam NEVOLANÝ (fail-fast).
func TestGUIDeadLetterRequeue_ErrorMapping(t *testing.T) {
	path := "/admin/dead-letters/" + guiTestDLQID + "/requeue"

	fake409 := &fakeDeadLetterRequeue{err: ErrDeadLetterNotRequeueable}
	s409, store409 := guiCfgAdminServer(t, WithDeadLetterRequeuer(fake409))
	admin409 := guiMint(t, store409, LevelAdmin, "a")
	recHX409 := guiHXPostReq(t, s409, path, "", admin409, "http://localhost/admin")
	if recHX409.Code != http.StatusOK || !strings.Contains(recHX409.Body.String(), "cannot be requeued") {
		t.Errorf("409 htmx = %d, očakávame 200 error toast s „cannot be requeued\", telo=%s", recHX409.Code, recHX409.Body.String())
	}
	rec409 := guiFeedbackReq(t, s409, path, "", admin409, "http://localhost/admin")
	if rec409.Code != http.StatusConflict || !strings.Contains(rec409.Body.String(), "cannot be requeued") {
		t.Errorf("409 ne-htmx = %d, očakávame 409 + banner, telo=%s", rec409.Code, rec409.Body.String())
	}

	fake500 := &fakeDeadLetterRequeue{err: errors.New("boom")}
	s500, store500 := guiCfgAdminServer(t, WithDeadLetterRequeuer(fake500))
	admin500 := guiMint(t, store500, LevelAdmin, "a")
	rec500 := guiFeedbackReq(t, s500, path, "", admin500, "http://localhost/admin")
	if rec500.Code != http.StatusInternalServerError || !strings.Contains(rec500.Body.String(), "dead letter could not be requeued") {
		t.Errorf("500 ne-htmx = %d + banner, telo=%s", rec500.Code, rec500.Body.String())
	}

	recBad := guiFeedbackReq(t, s500, "/admin/dead-letters/not-a-uuid/requeue", "", admin500, "http://localhost/admin")
	if recBad.Code != http.StatusBadRequest {
		t.Errorf("nekanonický UUID = %d, očakávame 400, telo=%s", recBad.Code, recBad.Body.String())
	}
	if len(fake500.ids) != 1 {
		t.Errorf("nekanonický UUID: seam NEMAL byť volaný (ids=%v, očakávame 1× iba z 500 cesty)", fake500.ids)
	}
}

// TestGUIDeadLetterRequeue_NilSeamRouteAbsent — bez deadLetterRequeuer seamu sa
// requeue route NEREGISTRUJE (404, seam-kultúra); čítací reader nestačí.
func TestGUIDeadLetterRequeue_NilSeamRouteAbsent(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithDeadLetterReader(&fakeDeadLetterRead{}))
	admin := guiMint(t, store, LevelAdmin, "a")
	rec := guiFeedbackReq(t, s, "/admin/dead-letters/"+guiTestDLQID+"/requeue", "", admin, "http://localhost/admin")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nil requeuer seam = %d, očakávame 404 (route sa neregistruje), telo=%s", rec.Code, rec.Body.String())
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
