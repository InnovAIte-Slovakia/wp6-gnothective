// gui_recently_finished_test.go — Recently finished zobrazuje closed
// investigácie (S3a / AK3).
//
// Regression: po pridaní `closed` do guiTerminalInvestigationStates sa v sekcii
// „Recently finished" na dashborade objaví closed investigácia so zapísaným
// reportom (verdikt chip + detail odkaz /investigations/{ID}). Vlastná server
// montáž zrkadlí guiE2EServer (gui_e2e_test.go:76) s vlastnou fixturou —
// ctFixtureDefault ostáva NEZMENENÁ (gui_screens_s4_test.go:38-41 overuje presne
// 3 /investigations/ linky na /problems/{ctProblemID(0)}). Negatívny sanity check:
// investigácia so StartedAt >14 dní späť sa NEukáže (Since ⇒ StartedAt okno,
// readcontract_test.go:280). Template test z embed FS ⇒ -count=1 MANDATORY
// (pitfall note).
package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// guiRFClosedFixture — ctFixtureDefault + dve closed investigácie: jedna v 14-dňovom
// okne (ctInvID(4), StartedAt/FinishedAt blízko testT0, zapísaný report ctReportID(1)
// s verdiktom) a jedna mimo okna (ctInvID(5), StartedAt 15 dní späť). Pôvodný
// fixture sa nemutuje — len sa doňho pridávajú nové riadky (append/map).
func guiRFClosedFixture(t *testing.T) *ctFixture {
	t.Helper()
	f := ctFixtureDefault()
	inWindow := InvestigationRow{
		ID:               ctInvID(4),
		ProblemClusterID: ctClusterID(2),
		State:            "closed",
		Attempt:          1,
		StartedAt:        at(-40),
		FinishedAt:       at(-30),
		TokenCost:        500,
		RootCauseStatus:  "PROVEN",
		VerifierVerdict:  "confirmed",
	}
	f.inv.rows = append(f.inv.rows, inWindow)
	f.inv.byID[inWindow.ID] = inWindow
	f.inv.reps[ctReportID(1)] = ReportRow{
		ID:              ctReportID(1),
		InvestigationID: inWindow.ID,
		RootCauseStatus: "PROVEN",
		Confidence:      ptr(0.9),
		Markdown:        "# záver\n\npríčina: preťaženie",
		Document:        json.RawMessage(`{"claims":3}`),
		VerifierVerdict: "confirmed",
		CreatedAt:       at(-30),
	}
	// Mimo okna: StartedAt 15 dní pred testT0 ⇒ fake ListInvestigations (Since ⇒
	// StartedAt) ho odmietne, takže sa v Recently finished NEukáže.
	old := InvestigationRow{
		ID:               ctInvID(5),
		ProblemClusterID: ctClusterID(3),
		State:            "closed",
		Attempt:          1,
		StartedAt:        testT0.AddDate(0, 0, -15),
		FinishedAt:       testT0.AddDate(0, 0, -14),
		TokenCost:        600,
		RootCauseStatus:  "REFUTED",
	}
	f.inv.rows = append(f.inv.rows, old)
	f.inv.byID[old.ID] = old
	return f
}

// guiRecentlyFinishedClosedServer — montáž pre test Recently finished: full GUI +
// všetkých 5 čítacích seamov (guiRFClosedFixture) + akčné seamy (registrácia POST
// rout) + zapojený cursor signing key. Injektované hodiny = testT0.
func guiRecentlyFinishedClosedServer(t *testing.T) (*Server, *SessionStore, string) {
	t.Helper()
	store := NewSessionStore(fixedClock())
	renderer := newViewRenderer()
	flow := &loginFlow{
		store: store,
		cfg:   GUIConfig{Issuer: "https://issuer.example/realms/ashlin", ClientID: guiTestAudience},
	}
	f := guiRFClosedFixture(t)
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
	s := NewServer(domain.Config{Version: "test"}, opts...)
	s.now = func() time.Time { return testT0 }
	return s, store, ctInvID(4)
}

// TestGUIRecentlyFinished_ShowsClosedInvestigationWithReport — AK3: closed
// investigácia so zapísaným reportom sa zobrazí v sekcii Recently finished
// (verdikt chip state-closed + text PROVEN, detail odkaz /investigations/{ID}).
func TestGUIRecentlyFinished_ShowsClosedInvestigationWithReport(t *testing.T) {
	s, store, closedID := guiRecentlyFinishedClosedServer(t)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// Sekcia „Recently finished" sa vykrslila (payload neprázdny).
	if !strings.Contains(body, "Recently finished") {
		t.Errorf("Recently finished: chýba hlavička sekcie, telo=%s", body)
	}
	// Detail odkaz na closed investigáciu (closedID = ctInvID(4), v okne).
	if !strings.Contains(body, "/investigations/"+closedID) {
		t.Errorf("Recently finished: chýba detail odkaz /investigations/%s (closed v okne), telo=%s", closedID, body)
	}
	// Verdikt chip: farba podľa stavu (state-closed) + text RootCauseStatus (PROVEN).
	if !strings.Contains(body, "state-closed") {
		t.Errorf("Recently finished: chýba verdikt chip state-closed, telo=%s", body)
	}
	if !strings.Contains(body, "PROVEN") {
		t.Errorf("Recently finished: chýba verdikt text PROVEN, telo=%s", body)
	}
}

// TestGUIRecentlyFinished_OmitsOutOfWindow — negatívny sanity: closed investigácia
// so StartedAt >14 dní späť sa v Recently finished NEukáže (Since ⇒ StartedAt okno).
func TestGUIRecentlyFinished_OmitsOutOfWindow(t *testing.T) {
	s, store, _ := guiRecentlyFinishedClosedServer(t)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// ctInvID(5) = mimo 14-dňového okna ⇒ jeho detail odkaz sa nesmie objaviť.
	if strings.Contains(body, "/investigations/"+ctInvID(5)) {
		t.Errorf("Recently finished: odkaz na closed mimo okna (%s) sa objavil, hoci StartedAt >14d späť", ctInvID(5))
	}
}

// ---- coverage: data-limited marker (requirement, AK-3) -----------------

// guiRFDataLimitedRows — ctFixtureDefault + dve closed investigácie v okne s
// verdiktom UNRESOLVED: jedna s DataLimited=true (marker) a jedna bez (plain) —
// overuje, že marker sa NEinferuje z verdiktu, nesie ho len flagovaný riadok.
func guiRFDataLimitedRows(f *ctFixture) (limited, plain InvestigationRow) {
	limited = InvestigationRow{
		ID: ctInvID(8), ProblemClusterID: ctClusterID(0), State: "closed", Attempt: 1,
		StartedAt: at(-40), FinishedAt: at(-30), TokenCost: 500,
		RootCauseStatus: "UNRESOLVED", VerifierVerdict: "confirmed", DataLimited: true,
	}
	plain = InvestigationRow{
		ID: ctInvID(9), ProblemClusterID: ctClusterID(1), State: "closed", Attempt: 1,
		StartedAt: at(-41), FinishedAt: at(-31), TokenCost: 600,
		RootCauseStatus: "UNRESOLVED", VerifierVerdict: "confirmed",
	}
	f.inv.rows = append(f.inv.rows, limited, plain)
	f.inv.byID[limited.ID] = limited
	f.inv.byID[plain.ID] = plain
	return limited, plain
}

// TestGUIRecentlyFinished_DataLimitedMarker — AK-3: UNRESOLVED riadok s
// DataLimited=true nesie rozlíšený chip text "UNRESOLVED (data-limited)"
// (marker len na riadku s flagom, presne raz); plain UNRESOLVED riadok ostáva
// nezmenený (holý chip text UNRESOLVED). Marker = čisto text, žiadny JS.
func TestGUIRecentlyFinished_DataLimitedMarker(t *testing.T) {
	s, store, f, _, _ := guiE2EServer(t, nil)
	limited, plain := guiRFDataLimitedRows(f)
	v := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/", v)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / dashboard = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// Rozlíšený riadok: chip nesie "UNRESOLVED (data-limited)".
	if !strings.Contains(body, "UNRESOLVED (data-limited)") {
		t.Errorf("Recently finished: chýba marker 'UNRESOLVED (data-limited)' pre DataLimited riadok, telo=%s", body)
	}
	// Marker presne raz (len flagovaný riadok; plain riadok bez prípony).
	if got := strings.Count(body, "(data-limited)"); got != 1 {
		t.Errorf("Recently finished: '(data-limited)' × %d, očakávame presne 1 (len flagovaný riadok)", got)
	}
	// Plain UNRESOLVED riadok ostáva nezmenený (holý chip text).
	if !strings.Contains(body, ">UNRESOLVED</span>") {
		t.Errorf("Recently finished: plain UNRESOLVED chip sa zmenil, telo=%s", body)
	}
	// Obe investigácie sa renderujú (detail odkazy prítomné).
	for _, id := range []string{limited.ID, plain.ID} {
		if !strings.Contains(body, "/investigations/"+id) {
			t.Errorf("Recently finished: chýba detail odkaz /investigations/%s", id)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
