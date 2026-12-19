// GUI zrušenie bežiaceho behu — unit testy (M7-fix P1).
//
// Issue #311 dáva existujúcemu cancel seamu GUI povrch. Overuje sa:
//
//	(1) seam-gating: server BEZ WithInvestigationActions route NEREGISTRUJE
//	    (404, rovnaká seam-kultúra ako investigate/acknowledge — pitfall note
//	    testovať aj nenamontovanú vetvu, inak default cesta utečie do produkcie);
//	(2) guard matica: editor priechod, viewer 403 required_role, guest 302
//	    /login (guiProtectAction chain sa NEMENÍ — zrkadlo gui_actions_test.go);
//	(3) handler posunie ID až do seamu a úspech vráti htmx toast
//	    "Investigation canceled" + refreshInvestigation event (blok #inv-actions
//	    sa po canceli prekreslí na disabled stav);
//	(4) terminál → 409 sémantika: htmx = error toast, ne-htmx = 409 stránka
//	    s bannerom (mapovanie guiCancelBanner zrkadlí writeCancelError).
//
// Doménová logika (stavový stroj, idempotencia, 404) je v core (manager.Cancel)
// a v seam adaptéri — tu sa meria IBA kontrakt handlera (api nesmie importovať
// core/store, §4.5).
package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// guiCancelPath — GUI cesta cancelu (MIMO /api/v1, F16).
func guiCancelPath() string {
	return "/investigations/" + guiTestInvestigationID + "/cancel"
}

// TestGUIInvestigationCancel_NotRegisteredWithoutSeam — bez seamu 404.
func TestGUIInvestigationCancel_NotRegisteredWithoutSeam(t *testing.T) {
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(NewSessionStore(fixedClock()), &loginFlow{
			store: NewSessionStore(fixedClock()),
			cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
		}, newViewRenderer()))
	rec := guiActionReq(t, s, http.MethodPost, guiCancelPath(), "", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cancel bez seamu = %d, očakávame 404 (route sa nesmie registrovať)", rec.Code)
	}
}

// TestGUIInvestigationCancel_RoleGuardMatrix — editor priechod, viewer 403,
// guest 302 /login.
func TestGUIInvestigationCancel_RoleGuardMatrix(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	fa.cancelOutcome = CancelOutcome{InvestigationID: guiTestInvestigationID, State: "canceled"}
	path := guiCancelPath()
	editor := guiMint(t, store, LevelEditor, "e")
	viewer := guiMint(t, store, LevelViewer, "v")

	recE := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost"+path, "localhost")
	if recE.Code != http.StatusSeeOther {
		t.Fatalf("editor cancel = %d, očakávame 303 (priechod+redirect), telo=%s",
			recE.Code, recE.Body.String())
	}
	if len(fa.cancelCalls) != 1 || fa.cancelCalls[0] != guiTestInvestigationID {
		t.Fatalf("seam cancelCalls = %v, očakávame práve [%s]", fa.cancelCalls, guiTestInvestigationID)
	}

	recV := guiActionReq(t, s, http.MethodPost, path, viewer, "", "")
	if recV.Code != http.StatusForbidden {
		t.Fatalf("viewer cancel = %d, očakávame 403 (below-role), telo=%s",
			recV.Code, recV.Body.String())
	}
	if got := decodeProblemMap(t, recV)["required_role"]; got != "editor" {
		t.Errorf("viewer 403 required_role = %v, očakávame \"editor\"", got)
	}
	if len(fa.cancelCalls) != 1 {
		t.Errorf("viewer dosiahol seam (cancelCalls=%v) — guard musí zastaviť pred seamom", fa.cancelCalls)
	}

	recG := guiActionReq(t, s, http.MethodPost, path, "", "", "")
	if recG.Code != http.StatusFound {
		t.Fatalf("guest cancel = %d, očakávame 302 /login (unauth)", recG.Code)
	}
	if loc := recG.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest 302 Location = %q, očakávame /login", loc)
	}
}

// guiCancelHTMXReq — POST cancel s HX-Request: true (htmx vetva) + editor session.
func guiCancelHTMXReq(t *testing.T, s *Server, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, guiCancelPath(), nil)
	req.Host = "localhost"
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// TestGUIInvestigationCancel_HTMXSuccessToast — 200 toast + refresh event.
func TestGUIInvestigationCancel_HTMXSuccessToast(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	fa.cancelOutcome = CancelOutcome{InvestigationID: guiTestInvestigationID, State: "canceled"}
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiCancelHTMXReq(t, s, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("htmx cancel = %d, očakávame 200 toast, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Investigation canceled") {
		t.Errorf("toast nemá EN text \"Investigation canceled\": %s", rec.Body.String())
	}
	if got := rec.Header().Get(headerHXTrigger); !strings.Contains(got, "refreshInvestigation") {
		t.Errorf("HX-Trigger = %q, očakávame refreshInvestigation (blok #inv-actions sa má prekresliť)", got)
	}
	if len(fa.cancelCalls) != 1 || fa.cancelCalls[0] != guiTestInvestigationID {
		t.Errorf("seam cancelCalls = %v, očakávame [%s]", fa.cancelCalls, guiTestInvestigationID)
	}
}

// TestGUIInvestigationCancel_HTMXTerminalConflict — už terminál → error toast.
func TestGUIInvestigationCancel_HTMXTerminalConflict(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	fa.cancelErr = NewCancelTerminal("reported")
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiCancelHTMXReq(t, s, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("htmx terminál cancel = %d, očakávame 200 error toast, telo=%s",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Investigation already finished") {
		t.Errorf("error toast nemá EN text \"Investigation already finished\": %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "toast-error") {
		t.Errorf("terminál cancel nemá sticky error toast (toast-error): %s", rec.Body.String())
	}
}

// TestGUIInvestigationCancel_NonHTMXConflict409 — no-JS fallback = 409 stránka.
func TestGUIInvestigationCancel_NonHTMXConflict409(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	fa.cancelErr = NewCancelTerminal("reported")
	editor := guiMint(t, store, LevelEditor, "e")
	path := guiCancelPath()

	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost"+path, "localhost")
	if rec.Code != http.StatusConflict {
		t.Fatalf("ne-htmx terminál cancel = %d, očakávame 409 (writeCancelError parita)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Investigation already finished") {
		t.Errorf("409 stránka nemá banner s dôvodom: %s", rec.Body.String())
	}
}

// TestGUIInvestigationCancel_NotFound404Toast — seam NotFound → htmx error toast.
func TestGUIInvestigationCancel_NotFound404Toast(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	fa.cancelErr = NewCancelNotFound()
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiCancelHTMXReq(t, s, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("htmx NotFound cancel = %d, očakávame 200 error toast, telo=%s",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Investigation not found") {
		t.Errorf("NotFound toast nemá EN text \"Investigation not found\": %s", rec.Body.String())
	}
}

// TestGUIInvestigationCancel_Internal500Page — seam interná chyba → no-JS 500.
func TestGUIInvestigationCancel_Internal500Page(t *testing.T) {
	s, store, fa, _ := newGUIActionsServer(t)
	fa.cancelErr = NewCancelInternal()
	editor := guiMint(t, store, LevelEditor, "e")
	path := guiCancelPath()

	rec := guiActionReq(t, s, http.MethodPost, path, editor, "http://localhost"+path, "localhost")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("ne-htmx internal cancel = %d, očakávame 500 (writeCancelError parita)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Investigation could not be canceled") {
		t.Errorf("500 stránka nemá banner s dôvodom: %s", rec.Body.String())
	}
}

// TestGUIInvestigationCancel_SeamNilDefensiveToast — defenzívna vetva bez seamu
// (route sa reálne neregistruje → 404, preto handler voláme cez test-only route
// s tou istou session middleware; pokrýva úprimnú absenciu schopnosti).
func TestGUIInvestigationCancel_SeamNilDefensiveToast(t *testing.T) {
	store := NewSessionStore(fixedClock())
	s := NewServer(domain.Config{Version: "test"},
		WithWebGUI(store, &loginFlow{
			store: store,
			cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
		}, newViewRenderer()))
	s.router.Method(http.MethodPost, "/investigations/{id}/cancel",
		store.SessionMiddleware(http.HandlerFunc(s.handleGUIInvestigationCancel)))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiCancelHTMXReq(t, s, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("nil-seam htmx cancel = %d, očakávame 200 error toast, telo=%s",
			rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "investigation unavailable") {
		t.Errorf("nil-seam toast nemá úprimnú vetu \"investigation unavailable\": %s", rec.Body.String())
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
