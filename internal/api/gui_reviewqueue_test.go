// GUI review queue end-to-end akceptačné testy (review finding S5, S-R2/S-R3/
// S-R4; UI-10 /decide /undo /claim; §2.7.5).
//
// Overujeme spustiteľnú akceptanciu frozen-spec cez CELÝ server (full ServeHTTP
// router + session middleware + fake ReviewQueueControl), nie priamo na
// Server-metóde: render s položkami (labely, chipy, klikateľné evidence odkazy,
// akčné formuláre), nil-seam „—" (200, nie 500), prázdny stav (žiadne visiace
// „: ."), filter query + 400 banner, rozhodnutie 303 + stav fronty cez seam,
// typované chyby → 409/422/404/400 banner, undo/claim guardy, HX fragment ďalšej
// položky s OOB počítadlami, guard (viewer POST ⇒ 403, guest GET ⇒ 302 /login).
// Sieť: session store in-memory (fake clock), žiadny live Keycloak/DB.
//
// UI-10 (LD3) konsolidoval 4 pôvodné akčné cesty (/confirm /downgrade
// /reinvestigate /close) do jednej /decide s akciou v tele — každý pôvodný
// scenár má tu svojho /decide nasledovníka, plus nové scenáre undo/claim/HX.
//
// Recyklované: guiCfgAdminServer (full montáž, gui_config_admin_test.go),
// guiMint/guiReq (gui_views_test.go), guiFeedbackReq (gui_feedback_gui_test.go),
// fakeReviewQueueControl (reviewqueue_test.go).
package api

import (
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// guiReviewQueueSample — dva pending body (disputed + unproven) + kalibrácia:
// pokrýva obe vetvy voliteľných polí (objection/expires vs survivors/bez TTL).
// Expirácia = now+48h ⇒ deterministicé „expiruje 2 d" (server clock sa počas
// requestu posunie len o zlomok sekundy, strop dní ostáva 2).
func guiReviewQueueSample() ReviewQueueList {
	expires := time.Now().UTC().Add(48 * time.Hour)
	objection := "claim bez podloženej citácie"
	return ReviewQueueList{
		Items: []ReviewQueueItem{
			{
				ID: reviewQueueIDForTest, InvestigationID: matrixInvestigationID,
				Kind: reviewKindDisputedProven, Statement: "sporný PROVEN statement",
				VerifierObjection:        &objection,
				ContradictingEvidenceIDs: []string{"ev-1", "ev-2"},
				Status:                   reviewStatusPending,
				CreatedAt:                time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC),
				ExpiresAt:                &expires,
			},
			{
				ID: reviewQueueSecondIDForTest, InvestigationID: matrixInvestigationID,
				Kind: reviewKindUnprovenFinding, Statement: "cenný nález statement",
				Survivors: json.RawMessage(`[{"id":"H2","evidence_ids":["ev-9"]}]`),
				Status:    reviewStatusPending,
				CreatedAt: time.Date(2026, 10, 23, 13, 0, 0, 0, time.UTC),
			},
		},
		Calibration: ReviewQueueCalibration{Confirmed: 3, Downgraded: 7, Reinvestigated: 1, Ratio: 0.3},
	}
}

// guiReviewDecisionForm — telo rozhodnutia z GUI: KRÁTKE meno akcie (mapovanie na
// doménovú hodnotu patrí adaptéru) + poznámka; confirm_step len keď ho test
// potrebuje (chýbajúce = jednokrokové rozhodnutie).
func guiReviewDecisionForm(action, note string, extra map[string]string) string {
	fields := map[string]string{guiReviewDecideField: action, guiReviewDecideNoteField: note}
	for k, v := range extra {
		fields[k] = v
	}
	return guiCfgAdminForm(fields)
}

// guiReviewHXReq — POST s HX-Request: true (htmx flow rozhodnutia; odpoveď je
// fragment ďalšej položky, nie 303). Session cookie + same-host Referer ako
// guiFeedbackReq, aby sa nemenil guard ani sanitizácia refereru.
func guiReviewHXReq(t *testing.T, s *Server, path, form, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.Header.Set("Referer", "http://localhost/review-queue")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// TestGUIReviewQueue_EditorRendersItems — editor GET /review-queue: triage inbox
// (UI-12) — sticky hlavička s pravými počtami + kalibráciou, fronta
// vľavo (qrow: band, druh, TTL), focus karta vpravo (druh/band/#id/created,
// „prečo" veta, statement, námietka, dôkazy cez UI-11 endpoint, zviazaná
// investigácia, primár druhu = Downgrade) a akcie /decide s hx-post.
func TestGUIReviewQueue_EditorRendersItems(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample(), pending: 2, decided: 3}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/review-queue", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /review-queue editor = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Review queue",
		`data-testid="review-queue-header"`,
		`data-testid="review-decided-total"`, "decided 3",
		`<span data-testid="review-pending-total">2</span> pending`,
		`data-testid="review-pending-disputed"`, `data-testid="review-pending-unproven"`,
		"confirmed 3", "downgrade 7", "re-investigated 1", "confirmation share 30.0 %", "M5 target",
		`data-testid="review-queue-column"`, `data-testid="review-focus-card"`,
		`data-testid="review-queue-row"`, `data-testid="review-queue-row-band"`,
		`data-testid="review-queue-row-text"`, `data-testid="review-queue-row-ttl"`,
		"DISPUTED PROVEN", "VALUABLE FINDING",
		"sporný PROVEN statement", "cenný nález statement", "claim bez podloženej citácie",
		// „prečo" veta je server-side konštanta (šablóna neskladá vysvetlenie).
		`data-testid="review-focus-why"`,
		`data-testid="review-focus-objection"`,
		// vlastný dôkaz karty ide cez UI-11 excerpt endpoint (item-bound 404).
		`hx-get="/review-queue/` + reviewQueueIDForTest + `/evidence/ev-1"`,
		`data-evidence-id="ev-1"`,
		// zviazaná investigácia: stav · verdikt · modely → odkaz na detail.
		"/investigations/" + matrixInvestigationID,
		`data-testid="review-focus-investigation-link"`,
		`data-testid="review-focus-ttl"`,
		// TTL: unproven bez expires_at ⇒ „bez expirácie", nikdy „0d 0h" (AK #1).
		"no expiry",
		// primár druhu (D4): disputed → Downgrade zvýraznený.
		`data-testid="review-action-downgrade-button"`, "review-primary",
		`action="/review-queue/` + reviewQueueIDForTest + `/decide"`,
		`hx-post="/review-queue/` + reviewQueueIDForTest + `/decide"`,
		`name="action" value="downgrade"`, `name="action" value="confirm"`,
		`name="action" value="reinvestigate"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("review queue: telu chýba %q", want)
		}
	}
	// riadok fronty počúva vlastnú udalosť "openReviewCard"; podmienkový
	// hx-trigger (click + event filter) by sa kompiloval cez Function()/eval a pod CSP
	// bez 'unsafe-eval' by zhodil guard (EvalError → klik na odkaz/tlačidlo vyberá bod).
	if !strings.Contains(body, `hx-trigger="openReviewCard"`) {
		t.Error("review queue: riadok nemá hx-trigger=\"openReviewCard\" (issue #340 CSP-safe výber)")
	}
	if strings.Contains(body, `hx-trigger="click[`) {
		t.Error("review queue: riadok obsahuje podmienkový event filter triggera (issue #340: eval pod CSP → EvalError, guard padá)")
	}
	// Fronta prvého bodu kreslí disputed kartu: close patrí cennému nálezu, takže
	// ho karta sporného PROVEN nesmie ponúkať (rovnaké pravidlo ako adaptér 409).
	if strings.Contains(body, `name="action" value="close"`) {
		t.Error("disputed karta ponúka close (patrí len unproven_finding)")
	}
	// AK #1/#3/#4: žiadne „0d 0h", žiadny preklep „SPÓRNÝ", žiadne dvojité VŠETKO chipy.
	for _, banned := range []string{"0d 0h", "SPÓRNÝ", "ALL", "nové critical"} {
		if strings.Contains(body, banned) {
			t.Errorf("review queue: telo obsahuje zakázaný text %q (regresná trieda)", banned)
		}
	}
	// Žiadna stará akčná cesta nesmie ostať v HTML (LD3: dve cesty k rozhodnutiu).
	for _, gone := range []string{"/confirm\"", "/downgrade\"", "/reinvestigate\"", "/close\""} {
		if strings.Contains(body, gone) {
			t.Errorf("review queue: v tele ostala stará akčná cesta %q", gone)
		}
	}
}

// TestGUIReviewQueue_ViewerSeesReadOnly — viewer vidí frontu (link aj dáta), ale
// žiadne akčné formuláre; POST route je aj tak server-side guard (test nižšie).
func TestGUIReviewQueue_ViewerSeesReadOnly(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	viewer := guiMint(t, store, LevelViewer, "v")

	rec := guiReq(t, s, http.MethodGet, "/review-queue", viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /review-queue viewer = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "DISPUTED PROVEN") {
		t.Errorf("viewer nevidí frontu (chýba DISPUTED PROVEN), telo=%s", body)
	}
	if strings.Contains(body, "/decide") || strings.Contains(body, "Confirm PROVEN") {
		t.Errorf("viewer vidí akčné formuláre (majú byť len editor+), telo=%s", body)
	}
}

// TestGUIReviewQueue_UnauthRedirectsToLogin — guest GET → 302 /login (GUI nemá
// Bearer 401, mirror guiGuard).
func TestGUIReviewQueue_UnauthRedirectsToLogin(t *testing.T) {
	s, _ := guiCfgAdminServer(t, WithReviewQueueControl(&fakeReviewQueueControl{}))
	rec := guiReq(t, s, http.MethodGet, "/review-queue", "")
	if rec.Code != http.StatusFound {
		t.Fatalf("GET /review-queue guest = %d, očakávame 302, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("guest Location = %q, očakávame /login", loc)
	}
}

// TestGUIReviewQueue_NilSeamHonest — bez seamu: 200 + úprimná absencia, žiadna
// kalibrácia ani tabuľka (D3; nikdy 500 za chýbajúce dáta).
func TestGUIReviewQueue_NilSeamHonest(t *testing.T) {
	s, store := guiCfgAdminServer(t) // žiadny reviewQueue
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/review-queue", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /review-queue (nil seam) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Review queue data unavailable (-).") {
		t.Errorf("nil seam: chýba úprimná absencia, telo=%s", body)
	}
	if strings.Contains(body, "Calibration") {
		t.Errorf("nil seam: kalibrácia sa nemá renderovať, telo=%s", body)
	}
}

// TestGUIReviewQueue_EmptyState — seam vráti prázdnu frontu: explicitný empty-state
// text (pitfall note, žiadne visiace „:.").
func TestGUIReviewQueue_EmptyState(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(&fakeReviewQueueControl{}))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/review-queue", editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /review-queue (empty) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Queue is empty — no items to review.") {
		t.Errorf("empty state: chýba explicitný text, telo=%s", body)
	}
	if strings.Contains(body, "Fronta je prázdna — .") {
		t.Errorf("empty state: visiaci „: .\" (PIT-2026-1006-002), telo=%s", body)
	}
}

// TestGUIReviewQueue_OffsetAndItemParams — inbox query kontrakt (UI-12)
// `offset` = koľko riadkov je už zobrazených (full page kreslí offset+stránku),
// `item` = ktorý bod má otvorenú focus kartu; neplatný offset sa nesmie dostať
// do dotazu (fronta od začiatku), príliš veľký sa stropuje.
func TestGUIReviewQueue_OffsetAndItemParams(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample(), pending: 55}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReq(t, s, http.MethodGet, "/review-queue?offset=25&item="+reviewQueueSecondIDForTest, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /review-queue?offset=25 = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if len(fake.inboxReqs) != 1 {
		t.Fatalf("seam Inbox volaný %d×, očakávame 1", len(fake.inboxReqs))
	}
	if req := fake.inboxReqs[0]; req.Offset != 0 || req.Limit != 2*guiReviewQueuePageSize || req.ItemID != reviewQueueSecondIDForTest {
		t.Errorf("full page inbox request = %+v, očakávame offset 0, limit %d, item %q",
			req, 2*guiReviewQueuePageSize, reviewQueueSecondIDForTest)
	}
	body := rec.Body.String()
	// Focus karta = vybraný bod z URL (deep-link z UI-9 panelu), nie prvý riadok.
	if !strings.Contains(body, `data-testid="review-focus-card" data-id="`+reviewQueueSecondIDForTest+`"`) {
		t.Errorf("focus karta nie je bod z ?item=, telo=%s", body)
	}
	// „+ X ďalších" = pending − zobrazené (55 − 2), nikdy vymyslené číslo.
	if !strings.Contains(body, "+ 53 more") {
		t.Errorf("pätička nemá správny zvyšok (pending − zobrazené), telo=%s", body)
	}

	fake.inboxReqs = nil
	bad := guiReq(t, s, http.MethodGet, "/review-queue?offset=xyz", editor)
	if bad.Code != http.StatusOK {
		t.Fatalf("neplatný offset = %d, očakávame 200 (fronta od začiatku), telo=%s", bad.Code, bad.Body.String())
	}
	if len(fake.inboxReqs) != 1 || fake.inboxReqs[0].Limit != guiReviewQueuePageSize {
		t.Errorf("neplatný offset sa dostal do dotazu: %+v", fake.inboxReqs)
	}

	fake.inboxReqs = nil
	huge := guiReq(t, s, http.MethodGet, "/review-queue?offset=999999", editor)
	if huge.Code != http.StatusOK {
		t.Fatalf("príliš veľký offset = %d, očakávame 200", huge.Code)
	}
	if len(fake.inboxReqs) != 1 || fake.inboxReqs[0].Limit != guiReviewQueueMaxOffset+guiReviewQueuePageSize {
		t.Errorf("offset sa nestropoval: %+v", fake.inboxReqs)
	}
}

// TestGUIReviewQueue_Decide303 — editor POST /decide (confirm): 303 späť na
// sanitizovaný referer a seam dostal id/actor/note + KRÁTKE meno akcie (mapovanie
// na doménové meno je vec adaptéru, nie handlera).
func TestGUIReviewQueue_Decide303(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "  citácia chýba  ", nil), editor, "http://localhost/review-queue")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("editor decide(confirm) = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/review-queue" {
		t.Errorf("Location = %q, očakávame /review-queue", loc)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("seam akcie = %d, očakávame 1", len(fake.calls))
	}
	c := fake.calls[0]
	if c.action != reviewDecideConfirm || c.id != reviewQueueIDForTest {
		t.Errorf("seam call = %+v, očakávame confirm/%s", c, reviewQueueIDForTest)
	}
	if c.actor != "e" {
		t.Errorf("actor = %q, očakávame session subject \"e\"", c.actor)
	}
	if c.note != "citácia chýba" {
		t.Errorf("note = %q, očakávame orezanú poznámku \"citácia chýba\"", c.note)
	}
}

// TestGUIReviewQueue_DecideAllActions — každé krátke meno z tela prejde do seamu
// ako KRÁTKE meno (doménové meno dopĺňa adaptér) a každé dá 303: LD3 konsolidácia
// nesmie stratiť ani jednu z pôvodných štyroch akcií.
func TestGUIReviewQueue_DecideAllActions(t *testing.T) {
	for _, action := range []string{reviewDecideConfirm, reviewDecideDowngrade, reviewDecideReinvestigate, reviewDecideClose} {
		t.Run(action, func(t *testing.T) {
			fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
			s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
			editor := guiMint(t, store, LevelEditor, "e")

			rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
				guiReviewDecisionForm(action, "dôvod", nil), editor, "http://localhost/review-queue")
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("decide(%s) = %d, očakávame 303, telo=%s", action, rec.Code, rec.Body.String())
			}
			if len(fake.calls) != 1 || fake.calls[0].action != action {
				t.Errorf("seam calls = %+v, očakávame práve %q", fake.calls, action)
			}
		})
	}
}

// TestGUIReviewQueue_DecideUnknownAction400 — neznáme/absentné pole action:
// 400 a žiadne volanie seamu (žiadne tiché domyslenie rozhodnutia).
func TestGUIReviewQueue_DecideUnknownAction400(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	for name, form := range map[string]string{
		"missing": guiCfgAdminForm(map[string]string{guiReviewDecideNoteField: "x"}),
		"unknown": guiReviewDecisionForm("promote", "x", nil),
	} {
		rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest), form, editor, "http://localhost/review-queue")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s action = %d, očakávame 400, telo=%s", name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "action is required") {
			t.Errorf("%s action: banner nemá dôvod, telo=%s", name, rec.Body.String())
		}
	}
	if len(fake.calls) != 0 {
		t.Errorf("neplatná akcia prešla do seamu (calls=%d)", len(fake.calls))
	}
}

// TestGUIReviewQueue_DecideRepeat409 — opakované rozhodnutie toho istého bodu:
// 409 s AKTUÁLNYM stavom v banneri (krok 1: rozhodnutie je
// jednorazové a operátor má vidieť, čo s bodom medzitým urobil niekto iný).
func TestGUIReviewQueue_DecideRepeat409(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr:  map[string]*ReviewQueueError{reviewDecideConfirm: NewReviewQueueAlreadyResolvedState(reviewStatusResolved)},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "x", nil), editor, "http://localhost/review-queue")
	if rec.Code != http.StatusConflict {
		t.Fatalf("repeated decide = %d, očakávame 409, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "already resolved") {
		t.Errorf("409 banner nemá aktuálny stav bodu, telo=%s", body)
	}
}

// TestGUIReviewQueue_TwoStep422 — confirm cenného nálezu bez confirm_step=2:
// 422 (server-side obrana 2-krokového PROVEN; GUI tento formulár neponúka, ale
// crafted request nesmie prejsť).
func TestGUIReviewQueue_TwoStep422(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr: map[string]*ReviewQueueError{reviewDecideConfirm: NewReviewQueueTwoStepRequired(
			"confirming an unproven finding as PROVEN needs a second explicit confirmation (confirm_step=2)")},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueSecondIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "x", nil), editor, "http://localhost/review-queue")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("confirm unproven bez kroku 2 = %d, očakávame 422, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "second confirmation") {
		t.Errorf("422 banner nemá dôvod druhého potvrdenia, telo=%s", rec.Body.String())
	}
}

// TestGUIReviewQueue_WrongKind409 — akcia nepatrí druhu: 409 + banner.
func TestGUIReviewQueue_WrongKind409(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr: map[string]*ReviewQueueError{
			reviewDecideClose: NewReviewQueueWrongKind("close applies only to unproven_finding"),
		},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideClose, "x", nil), editor, "http://localhost/review-queue")
	if rec.Code != http.StatusConflict {
		t.Fatalf("wrong kind = %d, očakávame 409, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "does not apply to this review kind") {
		t.Errorf("409 banner nemá dôvod, telo=%s", rec.Body.String())
	}
}

// TestGUIReviewQueue_UnknownID404 — neznámy bod: 404 stránka s bannerom.
func TestGUIReviewQueue_UnknownID404(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr:  map[string]*ReviewQueueError{reviewDecideDowngrade: NewReviewQueueNotFound()},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideDowngrade, "x", nil), editor, "http://localhost/review-queue")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id = %d, očakávame 404, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "No review queue item with that id.") {
		t.Errorf("404 banner nemá dôvod, telo=%s", rec.Body.String())
	}
}

// TestGUIReviewQueue_NoteTooLong400 — note > 1024 znakov: 400 banner, seam sa
// nevolá (bound zrkadlí API, reviewQueueNoteMax).
func TestGUIReviewQueue_NoteTooLong400(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, strings.Repeat("x", reviewQueueNoteMax+1), nil),
		editor, "http://localhost/review-queue")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("note > max = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "note is 1025 characters") {
		t.Errorf("400 banner nemá bound text, telo=%s", rec.Body.String())
	}
	if len(fake.calls) != 0 {
		t.Errorf("seam sa volal pri neplatnej poznámke (calls=%d)", len(fake.calls))
	}
}

// TestGUIReviewQueue_ConfirmStepInvalid400 — confirm_step mimo 1/2: 400 a žiadne
// volanie seamu (druhé potvrdenie musí byť explicitné číslo, nie „pravda").
func TestGUIReviewQueue_ConfirmStepInvalid400(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "x", map[string]string{guiReviewDecideStepField: "3"}),
		editor, "http://localhost/review-queue")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("confirm_step=3 = %d, očakávame 400, telo=%s", rec.Code, rec.Body.String())
	}
	if len(fake.calls) != 0 {
		t.Errorf("neplatný confirm_step prešiel do seamu (calls=%d)", len(fake.calls))
	}
}

// TestGUIReviewQueue_UndoOK303 — undo v okne (seam vráti nil): 303 a seam dostal
// id + actora (okno a „ten istý actor" vynucuje adaptér/store, nie handler).
func TestGUIReviewQueue_UndoOK303(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewUndoPath(reviewQueueIDForTest), "", editor, "http://localhost/review-queue")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("undo = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if len(fake.calls) != 1 || fake.calls[0].action != reviewUndoCall || fake.calls[0].id != reviewQueueIDForTest {
		t.Fatalf("undo seam calls = %+v, očakávame undo/%s", fake.calls, reviewQueueIDForTest)
	}
	if fake.calls[0].actor != "e" {
		t.Errorf("undo actor = %q, očakávame session subject \"e\"", fake.calls[0].actor)
	}
}

// TestGUIReviewQueue_UndoWindow409 — undo mimo 5 s okna (alebo cudzím actorom):
// 409 s vysvetlením okna; banner nesie obe podmienky, aby operátor vedel, prečo.
func TestGUIReviewQueue_UndoWindow409(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr: map[string]*ReviewQueueError{reviewUndoCall: NewReviewQueueUndoWindow(
			"the decision is older than the undo window or was made by another actor")},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewUndoPath(reviewQueueIDForTest), "", editor, "http://localhost/review-queue")
	if rec.Code != http.StatusConflict {
		t.Fatalf("undo mimo okna = %d, očakávame 409, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Undo is not possible") || !strings.Contains(body, "within 5 s") {
		t.Errorf("409 banner nemá dôvod okna, telo=%s", body)
	}
}

// TestGUIReviewQueue_ClaimOK303 — claim zapíše actora (seam dostane id + subject)
// a vráti 303: prevzatie je viazanosť na prácu, nie rozhodnutie.
func TestGUIReviewQueue_ClaimOK303(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewClaimPath(reviewQueueIDForTest), "", editor, "http://localhost/review-queue")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("claim = %d, očakávame 303, telo=%s", rec.Code, rec.Body.String())
	}
	if len(fake.calls) != 1 || fake.calls[0].action != reviewClaimCall {
		t.Fatalf("claim seam calls = %+v, očakávame claim", fake.calls)
	}
	if fake.calls[0].id != reviewQueueIDForTest || fake.calls[0].actor != "e" {
		t.Errorf("claim dostal id=%q actor=%q, očakávame %q/\"e\"",
			fake.calls[0].id, fake.calls[0].actor, reviewQueueIDForTest)
	}
}

// TestGUIReviewQueue_ClaimForeign409 — bod si prevzal iný editor: 409 a banner
// nesie MENO držiteľa (operátor vie, koho sa má opýtať, nie len „obsadené").
func TestGUIReviewQueue_ClaimForeign409(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr:  map[string]*ReviewQueueError{reviewClaimCall: NewReviewQueueClaimed("other-editor")},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiFeedbackReq(t, s, reviewClaimPath(reviewQueueIDForTest), "", editor, "http://localhost/review-queue")
	if rec.Code != http.StatusConflict {
		t.Fatalf("cudzí claim = %d, očakávame 409, telo=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "already claimed by") || !strings.Contains(rec.Body.String(), "other-editor") {
		t.Errorf("409 banner nemá meno držiteľa, telo=%s", rec.Body.String())
	}
}

// TestGUIReviewQueue_ViewerPostForbidden — viewer POST na decide/undo/claim: 403
// required_role editor, seam sa nevolá (server-side guard; GUI nie je
// bezpečnostná hranica).
func TestGUIReviewQueue_ViewerPostForbidden(t *testing.T) {
	paths := map[string]string{
		"decide": reviewDecidePath(reviewQueueIDForTest),
		"undo":   reviewUndoPath(reviewQueueIDForTest),
		"claim":  reviewClaimPath(reviewQueueIDForTest),
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
			s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
			viewer := guiMint(t, store, LevelViewer, "v")

			rec := guiFeedbackReq(t, s, path, guiReviewDecisionForm(reviewDecideConfirm, "x", nil),
				viewer, "http://localhost/review-queue")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("viewer %s = %d, očakávame 403, telo=%s", name, rec.Code, rec.Body.String())
			}
			if got := decodeProblemMap(t, rec)["required_role"]; got != "editor" {
				t.Errorf("%s 403 required_role = %v, očakávame \"editor\"", name, got)
			}
			if len(fake.calls) != 0 {
				t.Errorf("viewer %s prešiel do seamu (calls=%d)", name, len(fake.calls))
			}
		})
	}
}

// TestGUIReviewQueue_HXFragmentNext — HX rozhodnutie: 200 fragment ďalšej pending
// položky (rozhodnuté id vylúčené) + OOB swap hlavičky s PRAVÝMI počtami
// (krok 7 v tvare inboxu UI-12; D3: počet je COUNT(*), nie dĺžka zoznamu).
func TestGUIReviewQueue_HXFragmentNext(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample(), pending: 4}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReviewHXReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "hotovo", nil), editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX decide = %d, očakávame 200 fragment, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`hx-swap-oob="true"`, `data-testid="review-queue-header"`,
		`<span data-testid="review-pending-total">4</span> pending`,
		// Ďalšia položka = druhý pending bod (prvé id je vylúčené server-side).
		`data-testid="review-focus-card" data-id="` + reviewQueueSecondIDForTest + `"`,
		"cenný nález statement",
		"confirmed 3", "confirmation share 30.0 %",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("HX fragment: chýba %q", want)
		}
	}
	if strings.Contains(body, "sporný PROVEN statement") {
		t.Errorf("HX fragment vrátil PRÁVE rozhodnutú položku (má byť vylúčená), telo=%s", body)
	}
	if len(fake.nextExclude) != 1 || len(fake.nextExclude[0]) == 0 || fake.nextExclude[0][0] != reviewQueueIDForTest {
		t.Errorf("NextPending exclude = %v, očakávame prvé rozhodnuté id", fake.nextExclude)
	}
}

// TestGUIReviewQueue_HXFragmentEmpty — HX rozhodnutie posledného bodu: explicitný
// prázdny stav karty (pitfall note: žiadne visiace „:.") a hlavička s
// pravdivou nulou (počet sa nevykresľuje z dĺžky zoznamu).
func TestGUIReviewQueue_HXFragmentEmpty(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: ReviewQueueList{
			Items:       []ReviewQueueItem{guiReviewQueueSample().Items[0]},
			Calibration: guiReviewQueueSample().Calibration,
		},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReviewHXReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "", nil), editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX decide (posledný bod) = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-testid="review-focus-empty"`) {
		t.Errorf("HX fragment nemá prázdny stav, telo=%s", body)
	}
	if !strings.Contains(body, `<span data-testid="review-pending-total">0</span> pending`) {
		t.Errorf("HX fragment nemá pravdivý počet 0, telo=%s", body)
	}
}

// TestGUIReviewQueue_HXError409 — HX chyba rozhodnutia: fragment chyby s REÁLNYM
// statusom (409), aby UI-12 toast vedel rozlíšiť „už rozhodnuté" od inej chyby.
func TestGUIReviewQueue_HXError409(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		actionErr:  map[string]*ReviewQueueError{reviewDecideConfirm: NewReviewQueueAlreadyResolved()},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReviewHXReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "x", nil), editor)
	if rec.Code != http.StatusConflict {
		t.Fatalf("HX decide chyba = %d, očakávame 409, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-testid="review-action-error"`) || !strings.Contains(body, "already decided") {
		t.Errorf("HX chybový fragment nemá dôvod, telo=%s", body)
	}
}

// TestGUIReviewQueue_LegacyPathsRetired — staré akčné cesty (/confirm
// /downgrade /reinvestigate /close) sa ZÁMERNE neregistrujú (LD3): 404, nie tichý
// súbeh dvoch ciest k jednému rozhodnutiu.
func TestGUIReviewQueue_LegacyPathsRetired(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	for _, legacy := range []string{"confirm", "downgrade", "reinvestigate", "close"} {
		path := "/review-queue/" + reviewQueueIDForTest + "/" + legacy
		rec := guiFeedbackReq(t, s, path, guiCfgAdminForm(map[string]string{"note": "x"}), editor, "http://localhost/review-queue")
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("legacy %s = %d, očakávame 404/405 (cesta zrušená)", legacy, rec.Code)
		}
	}
	if len(fake.calls) != 0 {
		t.Errorf("legacy cesty prešli do seamu (calls=%d)", len(fake.calls))
	}
}

// guiReviewDirectReq — POST s vloženou identitou editora (mirror config_test.go
// identityKey zápis): pre vetvy handlerov, ktoré sa cez plný router nedajú
// trafiť (prázdne {id}, nil seam, nečitateľné telo) — guard musí prejsť, aby test
// meral vetvu ZA guardom, nie samotný guard.
func guiReviewDirectReq(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", "http://localhost/review-queue")
	return req.WithContext(context.WithValue(req.Context(), identityKey{},
		identity{Subject: "editor-direct", Level: LevelEditor}))
}

// TestGUIReviewQueue_FragmentRendererGuards — renderer fragmentu zlyháva HLASNO
// (krok 7): chýbajúca template-množina aj chyba ExecuteTemplate
// skončia telom 500. Status sa po WriteHeader(200) meniť nedá (rovnaký tvar ako
// renderToast/renderNavHealthPartial), preto test meria telo odpovede.
func TestGUIReviewQueue_FragmentRendererGuards(t *testing.T) {
	rec := httptest.NewRecorder()
	(&viewRenderer{}).renderReviewQueueNext(rec, guiReviewQueueFragmentData{})
	if !strings.Contains(rec.Body.String(), "review queue fragment not loaded") {
		t.Errorf("nil reviewNext (next) = %q, očakávame hlášku o chýbajúcej množine", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	(&viewRenderer{}).renderReviewQueueActionError(rec, http.StatusConflict, "boom")
	if !strings.Contains(rec.Body.String(), "review queue fragment not loaded") {
		t.Errorf("nil reviewNext (action error) = %q, očakávame hlášku o chýbajúcej množine", rec.Body.String())
	}

	broken := template.Must(template.New("broken").Parse(
		`{{define "reviewQueueNext"}}{{template "no-such-block"}}{{end}}` +
			`{{define "reviewQueueActionError"}}{{template "no-such-block"}}{{end}}`))
	renderer := &viewRenderer{reviewNext: broken}
	rec = httptest.NewRecorder()
	renderer.renderReviewQueueNext(rec, guiReviewQueueFragmentData{})
	if !strings.Contains(rec.Body.String(), "review queue fragment render error") {
		t.Errorf("broken reviewNext (next) = %q, očakávame render error", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	renderer.renderReviewQueueActionError(rec, http.StatusConflict, "boom")
	if !strings.Contains(rec.Body.String(), "review queue fragment render error") {
		t.Errorf("broken reviewNext (action error) = %q, očakávame render error", rec.Body.String())
	}
}

// TestGUIReviewQueue_DecideProtectiveBranches — tri defenzívne vetvy decide
// handlera, ktoré plný router nemôže vyvolať: prázdne {id} (400), nil seam
// (500 namiesto paniky) a nečitateľné telo (400 parse hláška, nie tichý
// default). Každá musí skončiť bannerom, nie rozhodnutím.
func TestGUIReviewQueue_DecideProtectiveBranches(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, _ := guiCfgAdminServer(t, WithReviewQueueControl(fake))

	// (1) prázdne {id}: chi.URLParam vráti "" — handler voláme priamo.
	rec := httptest.NewRecorder()
	s.handleGUIReviewQueueDecide(rec, guiReviewDirectReq(http.MethodPost, "/review-queue//decide", "action=confirm"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), guiReviewQueueIDRequiredMsg) {
		t.Fatalf("decide bez id = %d telo=%s, očakávame 400 + hlášku o id", rec.Code, rec.Body.String())
	}

	// (2) nil seam: route sa s nil seamom neregistruje, preto lokálny router
	// (aby {id} existovalo a guard prešiel) a defenzívna vetva musí dať 500.
	nilServer, _ := guiCfgAdminServer(t)
	router := chi.NewRouter()
	router.Post("/review-queue/{id}/decide", nilServer.handleGUIReviewQueueDecide)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, guiReviewDirectReq(http.MethodPost,
		"/review-queue/"+reviewQueueIDForTest+"/decide", "action=confirm"))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), guiReviewQueueUnavailableMsg) {
		t.Fatalf("decide bez seamu = %d telo=%s, očakávame 500 + unavailable", rec.Code, rec.Body.String())
	}

	// (3) nečitateľné telo: ParseForm zlyhá na neplatnom percent-encoding.
	router = chi.NewRouter()
	router.Post("/review-queue/{id}/decide", s.handleGUIReviewQueueDecide)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, guiReviewDirectReq(http.MethodPost,
		"/review-queue/"+reviewQueueIDForTest+"/decide", "action=%zz"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), guiFormParseErrMsg) {
		t.Fatalf("decide s nečitateľným telom = %d telo=%s, očakávame 400 + parse hlášku", rec.Code, rec.Body.String())
	}
	if len(fake.calls) != 0 {
		t.Errorf("defenzívne vetvy prešli do seamu (calls=%d)", len(fake.calls))
	}
}

// TestGUIReviewQueue_IDOnlyProtectiveBranches — kostra undo/claim má rovnaké
// defenzívne vetvy: prázdne {id} (400), nil seam (500) a neznáma operácia (500
// — switch default nesmie ticho uspieť).
func TestGUIReviewQueue_IDOnlyProtectiveBranches(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, _ := guiCfgAdminServer(t, WithReviewQueueControl(fake))

	rec := httptest.NewRecorder()
	s.handleGUIReviewQueueUndo(rec, guiReviewDirectReq(http.MethodPost, "/review-queue//undo", ""))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), guiReviewQueueIDRequiredMsg) {
		t.Fatalf("undo bez id = %d telo=%s, očakávame 400 + hlášku o id", rec.Code, rec.Body.String())
	}

	nilServer, _ := guiCfgAdminServer(t)
	router := chi.NewRouter()
	router.Post("/review-queue/{id}/claim", nilServer.handleGUIReviewQueueClaim)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, guiReviewDirectReq(http.MethodPost, "/review-queue/"+reviewQueueIDForTest+"/claim", ""))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), guiReviewQueueUnavailableMsg) {
		t.Fatalf("claim bez seamu = %d telo=%s, očakávame 500 + unavailable", rec.Code, rec.Body.String())
	}

	router = chi.NewRouter()
	router.Post("/review-queue/{id}/op", func(w http.ResponseWriter, r *http.Request) {
		s.handleGUIReviewQueueIDOnly(w, r, "bogus")
	})
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, guiReviewDirectReq(http.MethodPost, "/review-queue/"+reviewQueueIDForTest+"/op", ""))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), guiReviewQueueUnavailableMsg) {
		t.Fatalf("neznáma operácia = %d telo=%s, očakávame 500 + unavailable", rec.Code, rec.Body.String())
	}
	if len(fake.calls) != 0 {
		t.Errorf("defenzívne vetvy prešli do seamu (calls=%d)", len(fake.calls))
	}
}

// TestGUIReviewQueue_FragmentPayloadNilSeam — fragment builder bez seamu vracia
// len rozhodnuté id (úprimná absencia, žiadny panický prístup k nil) — presne
// to, čo HX cesta vykreslí po rozhodnutí na serveri bez fronty.
func TestGUIReviewQueue_FragmentPayloadNilSeam(t *testing.T) {
	s, _ := guiCfgAdminServer(t)
	frag := s.guiReviewQueueFragmentPayload(context.Background(),
		[]string{reviewQueueIDForTest, reviewQueueSecondIDForTest})
	if frag.DecidedID != reviewQueueIDForTest {
		t.Errorf("DecidedID = %q, očakávame prvé vylúčené id", frag.DecidedID)
	}
	if frag.Focus != nil || frag.Counts.Known {
		t.Errorf("nil seam nesie dáta (focus=%v countsKnown=%v)", frag.Focus, frag.Counts.Known)
	}
}

// TestGUIReviewDecideConfirmStepMapping — confirm_step je 1|2: chýbajúce/prázdne
// = jednokrokové, "2" = druhé potvrdenie, všetko iné neplatné (nikdy default 2 —
// druhé potvrdenie musí byť explicitné, krok 2).
func TestGUIReviewDecideConfirmStepMapping(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
		ok   bool
	}{
		{"", 1, true},
		{" 1 ", 1, true},
		{"2", reviewDecideConfirmStepSecond, true},
		{"3", 0, false},
		{"two", 0, false},
	} {
		got, ok := guiReviewDecideConfirmStep(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("confirm_step(%q) = (%d,%v), očakávame (%d,%v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

// TestGUIReviewQueueExcludeIDs — zoznam vylúčených id pre fragment: rozhodnuté
// id je vždy prvý, prázdne/duplicitné položky sa zahadzujú a zoznam z tela má
// strop (neohraničený vstup by bol len zaťaženie dotazu).
func TestGUIReviewQueueExcludeIDs(t *testing.T) {
	decided := "rq-1"
	req := httptest.NewRequest(http.MethodPost, "/review-queue/"+decided+"/decide", nil)
	req.Form = url.Values{}
	if got := guiReviewQueueExcludeIDs(req, decided); len(got) != 1 || got[0] != decided {
		t.Errorf("bez decided = %v, očakávame [%s]", got, decided)
	}

	// Duplikáty sa nezlučujú (helper rieši prázdne položky a práve rozhodnuté
	// id; opakované cudzie id je legitímne — fronta ho vylúči dvakrát rovnako).
	req.Form = url.Values{guiReviewDecideDecidedField: {"a, b, ,a," + decided + ",c"}}
	got := guiReviewQueueExcludeIDs(req, decided)
	want := []string{decided, "a", "b", "a", "c"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("decided zoznam = %v, očakávame %v", got, want)
	}

	var many []string
	for i := 0; i < guiReviewDecideMaxExcluded+50; i++ {
		many = append(many, "x"+strconv.Itoa(i))
	}
	req.Form = url.Values{guiReviewDecideDecidedField: {strings.Join(many, ",")}}
	if got := guiReviewQueueExcludeIDs(req, decided); len(got) != guiReviewDecideMaxExcluded {
		t.Errorf("strop zoznamu = %d, očakávame %d", len(got), guiReviewDecideMaxExcluded)
	}
}

// ---- UI-11: item-bound excerpt dôkazu (404 na cudzí) ----------
//
// ID sú ZO SEEDU (testdata/gui_m7_seed.sql, deterministická rodina), aby test
// hovoril o tých istých riadkoch ako produkčný dataset: review bod 1501 patrí
// investigácii 1201, dôkaz 1301 patrí tej istej investigácii (vlastný) a dôkaz
// 1302 patrí investigácii 1202 (seed ho zámerne drží ako „cudzí" v
// contradicting_evidence_ids). Test beží nad fake seamom (api nesmie importovať
// store) — SQL väzbu `evidence.investigation_id` overuje store test
// (repo_evidence_excerpt_test.go, K-11 normalizácia je vec SQL).
const (
	guiSeedReviewID             = "00000000-0000-7000-8000-000000001501"
	guiSeedReviewInvestigation  = "00000000-0000-7000-8000-000000001201"
	guiSeedOwnEvidenceID        = "00000000-0000-7000-8000-000000001301"
	guiSeedForeignEvidenceID    = "00000000-0000-7000-8000-000000001302"
	guiSeedForeignInvestigation = "00000000-0000-7000-8000-000000001202"
	guiSeedUnknownEvidenceID    = "00000000-0000-7000-8000-000000009999"
	guiSeedMissingReviewID      = "00000000-0000-7000-8000-000000001599"
	guiSeedOwnExcerptText       = "gui-m7-seed synthetic evidence"
	guiSeedForeignExcerptText   = "excerpt cudzej investigácie"
)

// fakeEvidenceExcerptProvider — EvidenceExcerptProvider nad pamäťou: mapy
// review bod → investigácia, existencia investigácie a dôkaz → (investigácia,
// tool, text) aplikujú PRESNE tú väzbu, ktorú v produkcii vynucuje SQL
// (`evidence.investigation_id` = investigácia položky). Vďaka tomu test
// rozlišuje všetky štyri stavy: vlastný, cudzí, neznámy dôkaz, neznáma položka.
type fakeEvidenceExcerptProvider struct {
	reviewItems    map[string]string
	investigations map[string]bool
	evidence       map[string]fakeEvidenceRow
}

type fakeEvidenceRow struct {
	investigationID string
	tool            string
	text            string
}

func (f *fakeEvidenceExcerptProvider) ReviewItemEvidenceExcerpt(_ context.Context,
	reviewID, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error) {
	invID, ok := f.reviewItems[reviewID]
	if !ok {
		return EvidenceExcerpt{}, EvidenceExcerptItemNotFound, nil
	}
	return f.bound(invID, evidenceID), f.boundStatus(invID, evidenceID), nil
}

func (f *fakeEvidenceExcerptProvider) InvestigationEvidenceExcerpt(_ context.Context,
	investigationID, evidenceID string) (EvidenceExcerpt, EvidenceExcerptStatus, error) {
	if !f.investigations[investigationID] {
		return EvidenceExcerpt{}, EvidenceExcerptItemNotFound, nil
	}
	return f.bound(investigationID, evidenceID), f.boundStatus(investigationID, evidenceID), nil
}

func (f *fakeEvidenceExcerptProvider) boundStatus(investigationID, evidenceID string) EvidenceExcerptStatus {
	row, ok := f.evidence[evidenceID]
	switch {
	case !ok:
		return EvidenceExcerptMissing
	case row.investigationID != investigationID:
		return EvidenceExcerptForeign
	default:
		return EvidenceExcerptFound
	}
}

func (f *fakeEvidenceExcerptProvider) bound(investigationID, evidenceID string) EvidenceExcerpt {
	return EvidenceExcerpt{
		EvidenceID:      evidenceID,
		InvestigationID: investigationID,
		Tool:            f.evidence[evidenceID].tool,
		Ts:              time.Date(2026, 11, 15, 22, 0, 0, 0, time.UTC),
		Text:            f.evidence[evidenceID].text,
	}
}

// guiSeedEvidenceProvider — provider nad seed id (viď konštanty vyššie).
func guiSeedEvidenceProvider() *fakeEvidenceExcerptProvider {
	return &fakeEvidenceExcerptProvider{
		reviewItems:    map[string]string{guiSeedReviewID: guiSeedReviewInvestigation},
		investigations: map[string]bool{guiSeedReviewInvestigation: true, guiSeedForeignInvestigation: true},
		evidence: map[string]fakeEvidenceRow{
			guiSeedOwnEvidenceID:     {investigationID: guiSeedReviewInvestigation, tool: "orbit_query", text: guiSeedOwnExcerptText},
			guiSeedForeignEvidenceID: {investigationID: guiSeedForeignInvestigation, tool: "orbit_query", text: guiSeedForeignExcerptText},
		},
	}
}

// TestEvidenceForeignReturns404 — TDD kotva (AK verbatim): cudzí
// evidence_id zo seedu ⇒ 404 a NIKDY iný excerpt; vlastný ⇒ 200 so seed textom;
// neexistujúce item id ⇒ 404. Neznámy dôkaz (retention) pod existujúcou
// položkou ⇒ 200 s „dôkaz nedostupný" a prázdnym excerptom (issue krok: „no
// evidence → 200 + empty excerpt"; 404 je VÝHRADNE pre cudzí dôkaz a neznámu
// položku). Rovnaká matica pre investigačnú vetvu.
func TestEvidenceForeignReturns404(t *testing.T) {
	s, store := guiCfgAdminServer(t, WithEvidenceExcerptReader(guiSeedEvidenceProvider()))
	viewer := guiMint(t, store, LevelViewer, "v")

	for _, tc := range []struct {
		name       string
		path       string
		wantStatus int
		wantText   string
		notText    string
	}{
		{
			name:       "review: cudzí dôkaz (1302 patrí 1202) ⇒ 404",
			path:       "/review-queue/" + guiSeedReviewID + "/evidence/" + guiSeedForeignEvidenceID,
			wantStatus: http.StatusNotFound,
			notText:    guiSeedForeignExcerptText,
		},
		{
			name:       "review: vlastný dôkaz ⇒ 200 so seed textom",
			path:       "/review-queue/" + guiSeedReviewID + "/evidence/" + guiSeedOwnEvidenceID,
			wantStatus: http.StatusOK,
			wantText:   guiSeedOwnExcerptText,
			notText:    guiSeedForeignExcerptText,
		},
		{
			name:       "review: neexistujúce review id ⇒ 404",
			path:       "/review-queue/" + guiSeedMissingReviewID + "/evidence/" + guiSeedOwnEvidenceID,
			wantStatus: http.StatusNotFound,
			notText:    guiSeedOwnExcerptText,
		},
		{
			name:       "review: neznámy dôkaz pod existujúcou položkou ⇒ 200 prázdny",
			path:       "/review-queue/" + guiSeedReviewID + "/evidence/" + guiSeedUnknownEvidenceID,
			wantStatus: http.StatusOK,
			wantText:   "evidence unavailable",
			notText:    guiSeedOwnExcerptText,
		},
		{
			name:       "investigation: cudzí dôkaz ⇒ 404",
			path:       "/investigations/" + guiSeedReviewInvestigation + "/evidence/" + guiSeedForeignEvidenceID,
			wantStatus: http.StatusNotFound,
			notText:    guiSeedForeignExcerptText,
		},
		{
			name:       "investigation: vlastný dôkaz ⇒ 200",
			path:       "/investigations/" + guiSeedReviewInvestigation + "/evidence/" + guiSeedOwnEvidenceID,
			wantStatus: http.StatusOK,
			wantText:   guiSeedOwnExcerptText,
			notText:    guiSeedForeignExcerptText,
		},
		{
			name:       "investigation: neexistujúca investigácia ⇒ 404",
			path:       "/investigations/" + guiSeedMissingReviewID + "/evidence/" + guiSeedOwnEvidenceID,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "investigation: neznámy dôkaz ⇒ 200 prázdny",
			path:       "/investigations/" + guiSeedReviewInvestigation + "/evidence/" + guiSeedUnknownEvidenceID,
			wantStatus: http.StatusOK,
			wantText:   "evidence unavailable",
			notText:    guiSeedOwnExcerptText,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := guiReq(t, s, http.MethodGet, tc.path, viewer)
			if rec.Code != tc.wantStatus {
				t.Fatalf("GET %s = %d, očakávame %d, telo=%s", tc.path, rec.Code, tc.wantStatus, rec.Body.String())
			}
			body := rec.Body.String()
			if tc.wantText != "" && !strings.Contains(body, tc.wantText) {
				t.Errorf("GET %s: telu chýba %q, telo=%s", tc.path, tc.wantText, body)
			}
			if tc.notText != "" && strings.Contains(body, tc.notText) {
				t.Errorf("GET %s: telo NESMIE obsahovať %q (náhrada cudzieho excerptu), telo=%s",
					tc.path, tc.notText, body)
			}
		})
	}

	// Fragment nesie identitu dôkazu (tool/ts/id) + data-investigation väzbu
	// pre UI-12 popover; cudzí dôkaz nikdy nemá vlastný excerpt.
	own := guiReq(t, s, http.MethodGet,
		"/review-queue/"+guiSeedReviewID+"/evidence/"+guiSeedOwnEvidenceID, viewer)
	ownBody := own.Body.String()
	for _, want := range []string{
		`data-testid="m7-evidence-pop"`,
		`data-investigation="` + guiSeedReviewInvestigation + `"`,
		`data-evidence-id="` + guiSeedOwnEvidenceID + `"`,
		"orbit_query", guiSeedOwnEvidenceID,
	} {
		if !strings.Contains(ownBody, want) {
			t.Errorf("fragment vlastného dôkazu: chýba %q, telo=%s", want, ownBody)
		}
	}

	// Guard: guest ⇒ 302 /login (GET čítanie je viewer+, session-wrapped).
	if rec := guiReq(t, s, http.MethodGet,
		"/review-queue/"+guiSeedReviewID+"/evidence/"+guiSeedOwnEvidenceID, ""); rec.Code != http.StatusFound {
		t.Errorf("guest GET dôkazu = %d, očakávame 302 /login, telo=%s", rec.Code, rec.Body.String())
	}
}

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-10 sonar remediation: fragment renderer guards — nil template množina aj ExecuteTemplate chyba skončia hláskou namiesto ticha; decide/undo/claim protective branches (prázdne {id} 400, nil seam 500, nečitateľné telo 400, neznáma operácia 500) nikdy neprejdú do seamu; fragment payload nil seam; confirm_step 1|2 mapovanie; exclude-ids normalizácia so stropom)

// guiReviewHXGet — GET s HX-Request hlavičkou (htmx výber bodu fronty alebo
// „načítaj ďalších"; UI-12 dualita plná stránka vs fragment).
func guiReviewHXGet(t *testing.T, s *Server, path, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("HX-Request", "true")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// TestGUIReviewQueue_HXFocusFragment — výber bodu (HX GET ?item=): odpoveď je
// LEN focus karta vybraného bodu (fronta ostáva v DOM, hx-target na kartu), nie
// plná stránka a nie riadky fronty.
func TestGUIReviewQueue_HXFocusFragment(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample(), pending: 4}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReviewHXGet(t, s, "/review-queue?item="+reviewQueueSecondIDForTest, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX GET ?item= = %d, očakávame 200 fragment, telo=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-testid="review-focus-card" data-id="`+reviewQueueSecondIDForTest+`"`) {
		t.Errorf("HX focus fragment nemá kartu vybraného bodu, telo=%s", body)
	}
	if strings.Contains(body, `data-testid="review-queue-row"`) {
		t.Errorf("HX focus fragment kreslí aj riadky fronty (má len kartu), telo=%s", body)
	}
	if len(fake.inboxReqs) != 1 || fake.inboxReqs[0].ItemID != reviewQueueSecondIDForTest {
		t.Errorf("focus čítanie = %+v, očakávame item %q", fake.inboxReqs, reviewQueueSecondIDForTest)
	}
}

// TestGUIReviewQueue_ItemParamTooLong — obranný strop dĺžky ?item=: príliš dlhé
// id sa zahodí (fronta od začiatku), NIKDY nejde do dotazu — dĺžka z URL nesmie
// byť spôsob, ako zaťažiť čítanie.
func TestGUIReviewQueue_ItemParamTooLong(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample(), pending: 2}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	long := strings.Repeat("a", guiReviewQueueMaxItemID+1)
	rec := guiReq(t, s, http.MethodGet, "/review-queue?item="+long, editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET s príliš dlhým ?item= = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	if len(fake.inboxReqs) != 1 || fake.inboxReqs[0].ItemID != "" {
		t.Errorf("príliš dlhé ?item= sa dostalo do dotazu: %+v", fake.inboxReqs)
	}
}

// TestGUIReviewQueue_ReadErrorBanner — zlyhanie čítania fronty: 200 s úprimným
// bannerom (čítací pohľad nikdy 500), text rozlišuje validáciu od interne chyby.
func TestGUIReviewQueue_ReadErrorBanner(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *ReviewQueueError
		want string
	}{
		{"internal", &ReviewQueueError{Kind: ReviewQueueErrInternal}, "Review queue could not be read"},
		{"validation", NewReviewQueueValidation("offset"), "Invalid filter: offset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample(), inboxErr: tc.err}
			s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
			editor := guiMint(t, store, LevelEditor, "e")

			rec := guiReq(t, s, http.MethodGet, "/review-queue", editor)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET so zlyhaním čítania = %d, očakávame 200 s bannerom, telo=%s",
					rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("banner nemá text %q, telo=%s", tc.want, rec.Body.String())
			}
		})
	}
}

// TestGUIReviewQueue_HXFragmentInboxErrorHonest — po úspešnom rozhodnutí zlyhá
// čítanie fragmentu: fragment sa NESKLADÁ (DecidedID ostáva, karta ukáže úprimný
// prázdny stav) — rozhodnutie už prebehlo, chýbajúca časť sa nepredstiera.
func TestGUIReviewQueue_HXFragmentInboxErrorHonest(t *testing.T) {
	fake := &fakeReviewQueueControl{
		listResult: guiReviewQueueSample(),
		pending:    4,
		inboxErr:   &ReviewQueueError{Kind: ReviewQueueErrInternal},
	}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	rec := guiReviewHXReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiReviewDecisionForm(reviewDecideConfirm, "", nil), editor)
	if rec.Code != http.StatusOK {
		t.Fatalf("HX decide so zlyhaním čítania fragmentu = %d, očakávame 200, telo=%s",
			rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-testid="review-focus-empty"`) {
		t.Errorf("HX fragment po zlyhaní čítania nemá úprimný prázdny stav, telo=%s", body)
	}
	if strings.Contains(body, "cenný nález statement") {
		t.Errorf("HX fragment predstiera ďalšiu položku napriek zlyhanému čítaniu, telo=%s", body)
	}
}

// TestGUIReviewQueueItemEdges — okrajové vetvy skladania riadku: neznámy druh
// nemá „prečo" vetu (úprimná absencia, nie vymyslený text) a zoznam dôkazov
// zahadzuje prázdne id a deduplikuje (karta nesmie mať dôkaz dvakrát).
func TestGUIReviewQueueItemEdges(t *testing.T) {
	unknown := guiReviewQueueItemFrom(ReviewQueueInboxItem{ReviewQueueItem: ReviewQueueItem{
		Kind:   "weird_kind",
		Status: reviewStatusPending,
	}})
	if unknown.Why != "" {
		t.Errorf("neznámy druh nesie Why vetu: %q", unknown.Why)
	}

	row := guiReviewQueueItem{
		ContradictingEvidenceIDs: []string{"", "ev-1", "ev-1"},
		Survivors:                []guiReviewSurvivor{{ID: "H1", EvidenceIDs: []string{"ev-2", "", "ev-1"}}},
	}
	got := guiReviewQueueEvidenceIDs(row)
	want := []string{"ev-1", "ev-2"}
	if len(got) != len(want) {
		t.Fatalf("dôkazy = %v, očakávame %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dôkazy[%d] = %q, očakávame %q (poradie stabilné, bez duplicít)", i, got[i], want[i])
		}
	}
	if ids := guiReviewQueueEvidenceIDs(guiReviewQueueItem{}); ids != nil {
		t.Errorf("prázdny riadok nesie dôkazy: %v", ids)
	}
}

// TestGUIReviewQueue_BlockRendererGuards — renderer blokov fronty (load-more /
// focus) zlyháva HLASNO rovnako ako reviewQueueNext: chýbajúca množina aj chyba
// ExecuteTemplate skončia hláškou v tele (status sa po WriteHeader(200) meniť nedá).
func TestGUIReviewQueue_BlockRendererGuards(t *testing.T) {
	rec := httptest.NewRecorder()
	(&viewRenderer{}).renderReviewQueueBlock(rec, guiReviewQueueRowsBlock, guiReviewQueueData{})
	if !strings.Contains(rec.Body.String(), "review queue fragment not loaded") {
		t.Errorf("nil reviewNext (block) = %q, očakávame hlášku o chýbajúcej množine", rec.Body.String())
	}

	broken := template.Must(template.New("broken").Parse(
		`{{define "reviewQueueRowsFragment"}}{{template "no-such-block"}}{{end}}`))
	rec = httptest.NewRecorder()
	(&viewRenderer{reviewNext: broken}).renderReviewQueueBlock(rec, guiReviewQueueRowsBlock, guiReviewQueueData{})
	if !strings.Contains(rec.Body.String(), "review queue fragment render error") {
		t.Errorf("broken reviewNext (block) = %q, očakávame render error", rec.Body.String())
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-12 delivery remediation: pokrytie nových ciest inboxu — HX focus fragment, strop dĺžky ?item=, read-error banner (internal+validation), fragment po zlyhaní čítania, okraje skladania riadku (neznámy druh, prázdne/duplicitné dôkazy), block renderer guards)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (EN assertion flip per záväzný glossár — SK label asercie → EN očakávania; RED pred sweepom)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (render assertion riadku fronty — hx-trigger="openReviewCard" prítomný, podmienkový event filter triggera neprítomný; guard a,button teraz aplikuje delegácia v app.js, žiadny Function/eval pod CSP)
