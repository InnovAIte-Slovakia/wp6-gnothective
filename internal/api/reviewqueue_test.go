// Kontraktové testy fronty revízie (review finding S4, S-R2/S-R3/S-R4
// §2.7.1 vrstva 1 viewer+ / vrstva 2 editor+).
//
// Rovnaký režim ako feedback_test/clustersplit_test: api nesmie importovať store
// (§4.5), preto testy pracujú s fake ReviewQueueControl seamom
// (api-lokálna chybová slovná zásoba ReviewQueueError). Rozhodnutia nad dátami
// (druh bodu, stav, downgrade reportu) patria adaptéru v cmd — tu meriame IBA
// mapovanie seam-výsledku/chyby → HTTP a RBAC reťazec.
//
// DVE VETVY MONTÁŽE (pitfall note): server bez WithReviewQueueControl (route
// sa NEREGISTRUJÚ → 404) aj server s nasadeným seamom (plný kontrakt).
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	reviewQueueAPIPath   = "/api/v1/review-queue"
	reviewQueueIDForTest = "019a5f47-1d2e-7000-8000-0000000000aa"
	// reviewQueueSecondIDForTest — druhé kanonické review id: AK #295 meria
	// id-väzbu DVOMA súbežnými rozhodnutiami nad DVOMA rôznymi id (id A sa
	// nesmie premietnuť do B), preto test potrebuje dva stabilné identifikátory.
	reviewQueueSecondIDForTest = "019a5f47-1d2e-7000-8000-0000000000bb"
)

// reviewQueueCall — zaznamenané argumenty jednej akcie (overenie, že handler
// posunul id/actor/note až do seamu, nie len volal naslepo).
type reviewQueueCall struct {
	action string
	id     string
	actor  string
	note   string
}

// fakeReviewQueueControl — ReviewQueueControl nad pamäťou. listResult/listErr
// a actionErr riadia odpoveď; calls overujú argumenty.
//
// mu chráni zapisované polia: id-väzba sa overuje DVOMA súbežnými requestmi
// (AK #295, TestReviewDecideIsIdBound), takže zápis calls/filters musí byť
// bezpečný pod -race. Sekvenčné testy čítajú polia priamo (request beží v tej
// istej gorutine, žiadny súbeh); súbežné testy používajú callsSnapshot.
type fakeReviewQueueControl struct {
	mu         sync.Mutex
	listResult ReviewQueueList
	listErr    *ReviewQueueError
	actionErr  map[string]*ReviewQueueError
	result     ReviewQueueActionResult
	calls      []reviewQueueCall
	filters    []ReviewQueueFilter
	// pending — deterministický pending počet pre nav badge (UI-4).
	// Zámerne NEZÁVISLÝ od listResult: shell testy overujú pravdivý COUNT(*)
	// nezávisle od toho, koľko riadkov by vrátil bounded List (D3 hazard).
	pending int64
	// pendingErr — simulované zlyhanie čítania počtu (nil seam/honest absence vetva).
	pendingErr *ReviewQueueError
	// nextExclude — argumenty NextPending (krok 7: rozhodnuté id sa
	// z fragmentu vylučujú) a nextErr = simulovaná chyba čítania ďalšej položky.
	nextExclude [][]string
	nextErr     *ReviewQueueError
	// inboxResult — priamy výsledok seam Inbox (UI-12); nil ⇒ fake
	// poskladá stránku z listResult + pending (staršie scenáre tak nemusia
	// poznať inbox, ale nové testy si nastavia presné počty a focus).
	inboxResult *ReviewQueueInboxPage
	inboxErr    *ReviewQueueError
	inboxReqs   []ReviewQueueInboxRequest
	// decided — počet rozhodnutých bodov pre hlavičku inboxu (UI-12)
	// fallback Inbox ho berie odtiaľto, aby testy nemuseli skladať celú stránku.
	decided int64
}

// Inbox — stránkovaná fronta + pravé počty (UI-12). Bez nastaveného
// inboxResult sa stránka poskladá z listResult (band P4, prázdny kontext
// investigácie) a pending počet, takže GET scenáre starých testov dostanú
// konzistentnú hlavičku bez ďalšieho nastavovania.
func (f *fakeReviewQueueControl) Inbox(_ context.Context, req ReviewQueueInboxRequest) (ReviewQueueInboxPage, *ReviewQueueError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inboxReqs = append(f.inboxReqs, req)
	if f.inboxErr != nil {
		return ReviewQueueInboxPage{}, f.inboxErr
	}
	if f.inboxResult != nil {
		return *f.inboxResult, nil
	}
	items := make([]ReviewQueueInboxItem, 0, len(f.listResult.Items))
	for _, item := range f.listResult.Items {
		items = append(items, ReviewQueueInboxItem{ReviewQueueItem: item, Band: "P4"})
	}
	page := ReviewQueueInboxPage{
		Items:       items,
		Counts:      ReviewQueueCounts{Pending: f.pending, Decided: f.decided},
		Calibration: f.listResult.Calibration,
	}
	page.Remaining = page.Counts.Pending - int64(req.Offset) - int64(len(items))
	if page.Remaining < 0 {
		page.Remaining = 0
	}
	for i := range items {
		if items[i].ID == req.ItemID {
			focus := items[i]
			page.Focus = &focus
			break
		}
	}
	if page.Focus == nil && len(items) > 0 {
		focus := items[0]
		page.Focus = &focus
	}
	return page, nil
}

// callsSnapshot — kópia zaznamenaných volaní pod zámkom (súbežné testy nesmú
// čítať slice, do ktorého iná gorutina práve appenduje).
func (f *fakeReviewQueueControl) callsSnapshot() []reviewQueueCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]reviewQueueCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeReviewQueueControl) List(_ context.Context, filter ReviewQueueFilter) (ReviewQueueList, *ReviewQueueError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filter)
	return f.listResult, f.listErr
}

// PendingCount — pravdivý počet pending review bodov (UI-4 nav badge).
func (f *fakeReviewQueueControl) PendingCount(context.Context) (int64, *ReviewQueueError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pending, f.pendingErr
}

// action — spoločná kostra fake akcií (record + nakonfigurovaná chyba).
func (f *fakeReviewQueueControl) action(name, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, reviewQueueCall{action: name, id: id, actor: actor, note: note})
	if err, ok := f.actionErr[name]; ok {
		return ReviewQueueActionResult{}, err
	}
	result := f.result
	if result.ID == "" {
		result = ReviewQueueActionResult{
			ID: id, Status: reviewStatusResolved, Action: name,
			InvestigationID: matrixInvestigationID,
		}
	}
	return result, nil
}

func (f *fakeReviewQueueControl) Confirm(_ context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError) {
	return f.action(reviewQueueActionConfirm, id, actor, note)
}

func (f *fakeReviewQueueControl) Downgrade(_ context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError) {
	return f.action(reviewQueueActionDowngrade, id, actor, note)
}

func (f *fakeReviewQueueControl) Reinvestigate(_ context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError) {
	return f.action(reviewQueueActionReinvestigate, id, actor, note)
}

func (f *fakeReviewQueueControl) Close(_ context.Context, id, actor, note string) (ReviewQueueActionResult, *ReviewQueueError) {
	return f.action(reviewQueueActionClose, id, actor, note)
}

// Decide — UI-10: seam dostane id z path + KRÁTKE meno akcie.
// Zaznamená sa pod krátkym menom, aby testy overili, že handler neposiela
// doménové meno (mapovanie patrí adaptéru, nie handleru).
func (f *fakeReviewQueueControl) Decide(_ context.Context, req ReviewDecideRequest) (ReviewQueueActionResult, *ReviewQueueError) {
	return f.action(req.Action, req.ID, req.Actor, req.Note)
}

// Undo — záznam id/actor + nakonfigurovaná chyba (actionErr[reviewUndoCall]).
func (f *fakeReviewQueueControl) Undo(_ context.Context, id, actor string) *ReviewQueueError {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, reviewQueueCall{action: reviewUndoCall, id: id, actor: actor})
	if err, ok := f.actionErr[reviewUndoCall]; ok {
		return err
	}
	return nil
}

// Claim — záznam id/actor + nakonfigurovaná chyba (actionErr[reviewClaimCall]).
func (f *fakeReviewQueueControl) Claim(_ context.Context, id, actor string) (ReviewQueueActionResult, *ReviewQueueError) {
	return f.action(reviewClaimCall, id, actor, "")
}

// NextPending — ďalší pending bod pre HX fragment (D4 poradie je vec store;
// fake vracia nakonfigurovanú položku alebo prázdno).
func (f *fakeReviewQueueControl) NextPending(_ context.Context, excludeIDs []string) (ReviewQueueItem, bool, *ReviewQueueError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextExclude = append(f.nextExclude, excludeIDs)
	for _, item := range f.listResult.Items {
		if item.Status != reviewStatusPending || f.nextErr != nil {
			continue
		}
		skip := false
		for _, id := range excludeIDs {
			if item.ID == id {
				skip = true
				break
			}
		}
		if !skip {
			return item, true, nil
		}
	}
	return ReviewQueueItem{}, false, f.nextErr
}

// newReviewQueueServer — montáž bez authenticatoru (nil-parita: route prejde
// bez RBAC, rovnaký režim ako feedback/clustersplit testy).
func newReviewQueueServer(seam ReviewQueueControl) *Server {
	return NewServer(domainConfigTest(), WithReviewQueueControl(seam))
}

// reviewQueueActionPath — POST URL akcie pre testovací bod. action je doménová
// hodnota (confirm_proven…), cesta nesie krátky segment (confirm…) — mapovanie
// drží jedna pomocná funkcia, aby test nekĺzal medzi dvoma menami.
func reviewQueueActionPath(action string) string {
	segment := map[string]string{
		reviewQueueActionConfirm:       "confirm",
		reviewQueueActionDowngrade:     "downgrade",
		reviewQueueActionReinvestigate: "reinvestigate",
		reviewQueueActionClose:         "close",
	}[action]
	return reviewQueueAPIPath + "/" + reviewQueueIDForTest + "/" + segment
}

// reviewQueueSampleList — dve položky (disputed + finding) + kalibrácia, aby
// test pokryl obe NULL vetvy voliteľných polí.
func reviewQueueSampleList() ReviewQueueList {
	created := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	expires := created.Add(7 * 24 * time.Hour)
	objection := "claim bez podloženej citácie"
	return ReviewQueueList{
		Items: []ReviewQueueItem{
			{
				ID: reviewQueueIDForTest, InvestigationID: matrixInvestigationID,
				Kind: reviewKindDisputedProven, Statement: "sporný PROVEN",
				VerifierObjection:        &objection,
				ContradictingEvidenceIDs: []string{"ev-1", "ev-2"},
				Status:                   reviewStatusPending, CreatedAt: created, ExpiresAt: &expires,
			},
			{
				ID: "019a5f47-1d2e-7000-8000-0000000000bb", InvestigationID: matrixInvestigationID,
				Kind: reviewKindUnprovenFinding, Statement: "cenný nález",
				Survivors: json.RawMessage(`[{"id":"h1","evidence_ids":["ev-1"]}]`),
				Status:    reviewStatusPending, CreatedAt: created,
			},
		},
		Calibration: ReviewQueueCalibration{Confirmed: 3, Downgraded: 7, Reinvestigated: 1, Ratio: 0.3},
	}
}

// ---- GET list --------------------------------------------------------------

// 200 happy path: items + kalibrácia v jednej odpovedi; voliteľné polia druhej
// položky sú null (objection sa netýka nálezu), survivors sú raw JSON.
func TestHandleReviewQueueList_HappyPath(t *testing.T) {
	seam := &fakeReviewQueueControl{listResult: reviewQueueSampleList()}
	rec := doAuth(t, newReviewQueueServer(seam), http.MethodGet, reviewQueueAPIPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Items []map[string]any `json:"items"`
		Cal   struct {
			Confirmed      int64   `json:"confirmed"`
			Downgraded     int64   `json:"downgraded"`
			Reinvestigated int64   `json:"reinvestigated"`
			ConfirmedRatio float64 `json:"confirmed_ratio"`
		} `json:"calibration"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("neplatný JSON: %v (%s)", err, rec.Body.String())
	}
	if len(body.Items) != 2 {
		t.Fatalf("items = %d, chceme 2", len(body.Items))
	}
	first := body.Items[0]
	if first["kind"] != reviewKindDisputedProven || first["status"] != reviewStatusPending {
		t.Errorf("prvý bod kind/status = %v/%v", first["kind"], first["status"])
	}
	if first["verifier_objection"] != "claim bez podloženej citácie" {
		t.Errorf("verifier_objection = %v", first["verifier_objection"])
	}
	if got := first["expires_at"]; got == nil {
		t.Errorf("disputed bod musí mať expires_at")
	}
	second := body.Items[1]
	if second["verifier_objection"] != nil {
		t.Errorf("nález nesmie mať verifier_objection, dostal %v", second["verifier_objection"])
	}
	if second["expires_at"] != nil {
		t.Errorf("nález nesmie mať expires_at, dostal %v", second["expires_at"])
	}
	if _, ok := second["survivors"].([]any); !ok {
		t.Errorf("survivors musia byť pole, dostal %T", second["survivors"])
	}
	if body.Cal.ConfirmedRatio != 0.3 || body.Cal.Confirmed != 3 || body.Cal.Downgraded != 7 || body.Cal.Reinvestigated != 1 {
		t.Errorf("kalibrácia = %+v", body.Cal)
	}
}

// Filtre status/kind + bounded limit sa posúvajú do seamu; neznáma hodnota
// filtra = 400 s hintom (nie tichá prázdna fronta).
func TestHandleReviewQueueList_Filters(t *testing.T) {
	seam := &fakeReviewQueueControl{listResult: ReviewQueueList{Items: []ReviewQueueItem{}}}
	srv := newReviewQueueServer(seam)

	rec := doAuth(t, srv, http.MethodGet,
		reviewQueueAPIPath+"?status=pending&kind=disputed_proven&limit=5", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	if len(seam.filters) != 1 {
		t.Fatalf("filtre = %d, chceme 1", len(seam.filters))
	}
	if got := seam.filters[0]; got.Status != reviewStatusPending || got.Kind != reviewKindDisputedProven || got.Limit != 5 {
		t.Errorf("filter = %+v, chceme pending/disputed_proven/5", got)
	}

	for _, target := range []string{
		reviewQueueAPIPath + "?status=pendig",
		reviewQueueAPIPath + "?kind=proven",
		reviewQueueAPIPath + "?limit=0",
		reviewQueueAPIPath + "?limit=201",
	} {
		bad := doAuth(t, srv, http.MethodGet, target, "")
		if bad.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, chceme 400", target, bad.Code)
			continue
		}
		body := decodeProblemMap(t, bad)
		if body["title"] == "" || body["status"] != float64(http.StatusBadRequest) {
			t.Errorf("%s: problem+json = %v", target, body)
		}
	}
}

// ---- akcie ----------------------------------------------------------------

// 200 happy path pre všetky 4 akcie: seam dostane id + anonymous actor
// (nil-auth fallback) + note; reinvestigate vracia nový beh, downgrade stav
// reportu.
func TestHandleReviewQueueActions_HappyPath(t *testing.T) {
	for _, action := range []string{
		reviewQueueActionConfirm, reviewQueueActionDowngrade,
		reviewQueueActionReinvestigate, reviewQueueActionClose,
	} {
		t.Run(action, func(t *testing.T) {
			seam := &fakeReviewQueueControl{result: ReviewQueueActionResult{
				ID: reviewQueueIDForTest, Status: reviewStatusResolved, Action: action,
				InvestigationID: matrixInvestigationID,
			}}
			if action == reviewQueueActionReinvestigate {
				seam.result.NewInvestigationID = matrixInvestigationID
			}
			if action == reviewQueueActionDowngrade {
				seam.result.ReportRootCauseStatus = "UNRESOLVED"
			}
			rec := postBody(t, newReviewQueueServer(seam), reviewQueueActionPath(action), `{"note":"prečo rozhodujem"}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
			}
			if len(seam.calls) != 1 {
				t.Fatalf("calls = %d, chceme 1", len(seam.calls))
			}
			call := seam.calls[0]
			if call.action != action || call.id != reviewQueueIDForTest || call.note != "prečo rozhodujem" {
				t.Errorf("call = %+v", call)
			}
			if call.actor != anonymousSubject {
				t.Errorf("actor = %q, chceme %q (nil-auth fallback)", call.actor, anonymousSubject)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("neplatný JSON: %v", err)
			}
			if body["action"] != action || body["status"] != reviewStatusResolved {
				t.Errorf("telo = %v", body)
			}
			if action == reviewQueueActionReinvestigate && body["new_investigation_id"] == nil {
				t.Errorf("reinvestigate musí vrátiť new_investigation_id")
			}
			if action == reviewQueueActionDowngrade && body["report_root_cause_status"] != "UNRESOLVED" {
				t.Errorf("downgrade musí vrátiť report_root_cause_status=UNRESOLVED, telo=%v", body)
			}
		})
	}
}

// Actor = overený OIDC subject, nie fallback: editor token → seam dostane
// subject z IdentityFrom (AK-5 „kto").
func TestHandleReviewQueueActions_ActorFromIdentity(t *testing.T) {
	seam := &fakeReviewQueueControl{}
	k1 := newTestRSAKey(t, "kid-rq")
	claims := baseClaims()
	claims.RealmAccess.Roles = []string{"gnothective:editor"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	srv := NewServer(domainConfigTest(),
		WithReviewQueueControl(seam), WithAuthenticator(NewAuthenticator(v, testAudience)))

	req := httptest.NewRequest(http.MethodPost, reviewQueueActionPath(reviewQueueActionConfirm), strings.NewReader(`{"note":"ok"}`))
	req.Header.Set(authorizationHeader, bearerPrefix+signRS256(t, k1, claims))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	if len(seam.calls) != 1 || seam.calls[0].actor != "user-123" {
		t.Fatalf("actor = %+v, chceme subject tokenu user-123", seam.calls)
	}
}

// Mapovanie seam chýb na HTTP (RFC 9457): 404 / 409 (3 druhy) / 400 / 500.
func TestHandleReviewQueueActions_Errors(t *testing.T) {
	cases := []struct {
		name   string
		rerr   *ReviewQueueError
		status int
	}{
		{"not-found", NewReviewQueueNotFound(), http.StatusNotFound},
		{"already-resolved", NewReviewQueueAlreadyResolved(), http.StatusConflict},
		{"wrong-kind", NewReviewQueueWrongKind("kind mismatch"), http.StatusConflict},
		{"validation", NewReviewQueueValidation("bad id"), http.StatusBadRequest},
		{"conflict", NewReviewQueueConflict("trigger blocked"), http.StatusConflict},
		{"internal", NewReviewQueueInternal(), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seam := &fakeReviewQueueControl{actionErr: map[string]*ReviewQueueError{
				reviewQueueActionConfirm: tc.rerr,
			}}
			rec := postBody(t, newReviewQueueServer(seam), reviewQueueActionPath(reviewQueueActionConfirm), `{"note":"x"}`)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, chceme %d (telo=%s)", rec.Code, tc.status, rec.Body.String())
			}
			body := decodeProblemMap(t, rec)
			if body["title"] == "" {
				t.Errorf("problem+json bez title: %v", body)
			}
			if body["status"] != float64(tc.status) {
				t.Errorf("problem status = %v, chceme %d", body["status"], tc.status)
			}
		})
	}
}

// Poznámka nad bound (1024 znakov) = 400 ešte PRED seamom (žiadne rozhodnutie
// s neviazaným „prečo"); neznáme pole v tele = 400 (DisallowUnknownFields).
func TestHandleReviewQueueActions_ValidationBeforeSeam(t *testing.T) {
	seam := &fakeReviewQueueControl{}
	srv := newReviewQueueServer(seam)

	long := strings.Repeat("x", reviewQueueNoteMax+1)
	rec := postBody(t, srv, reviewQueueActionPath(reviewQueueActionConfirm), `{"note":"`+long+`"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("dlhá poznámka: status = %d, chceme 400", rec.Code)
	}
	unknown := postBody(t, srv, reviewQueueActionPath(reviewQueueActionConfirm), `{"nope":"x"}`)
	if unknown.Code != http.StatusBadRequest {
		t.Fatalf("neznáme pole: status = %d, chceme 400", unknown.Code)
	}
	if len(seam.calls) != 0 {
		t.Fatalf("seam sa nesmel zavolať pri validačnej chybe, calls=%d", len(seam.calls))
	}
}

// ---- RBAC + seam absencia --------------------------------------------------

// 403 pre viewer na akciách (editor+), 200 pre viewer na GET; required_role
// menuje editor (route-level RBAC, rovnaká matica ako ostatné editor route).
func TestHandleReviewQueue_ViewerForbiddenOnActions(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-rq-viewer")
	claims := baseClaims()
	claims.RealmAccess.Roles = []string{"gnothective:viewer"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	srv := NewServer(domainConfigTest(),
		WithReviewQueueControl(&fakeReviewQueueControl{listResult: ReviewQueueList{Items: []ReviewQueueItem{}}}),
		WithAuthenticator(NewAuthenticator(v, testAudience)))
	authz := bearerPrefix + signRS256(t, k1, claims)

	if rec := doAuth(t, srv, http.MethodGet, reviewQueueAPIPath, authz); rec.Code != http.StatusOK {
		t.Fatalf("viewer GET: status = %d, chceme 200", rec.Code)
	}
	for _, action := range []string{
		reviewQueueActionConfirm, reviewQueueActionDowngrade,
		reviewQueueActionReinvestigate, reviewQueueActionClose,
	} {
		req := httptest.NewRequest(http.MethodPost, reviewQueueActionPath(action), strings.NewReader(`{}`))
		req.Header.Set(authorizationHeader, authz)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, chceme 403", action, rec.Code)
			continue
		}
		if got := decodeProblemMap(t, rec)["required_role"]; got != LevelEditor.String() {
			t.Errorf("%s: required_role = %v, chceme editor", action, got)
		}
	}
}

// Bez seamu sa route NEREGISTRUJÚ (404 pre všetkých) — house seam-kultúra.
func TestReviewQueue_AbsentWithoutSeam(t *testing.T) {
	srv := NewServer(domainConfigTest())
	if rec := doAuth(t, srv, http.MethodGet, reviewQueueAPIPath, ""); rec.Code != http.StatusNotFound {
		t.Errorf("GET bez seamu: status = %d, chceme 404", rec.Code)
	}
	for _, action := range []string{
		reviewQueueActionConfirm, reviewQueueActionDowngrade,
		reviewQueueActionReinvestigate, reviewQueueActionClose,
	} {
		rec := postBody(t, srv, reviewQueueActionPath(action), `{}`)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s bez seamu: status = %d, chceme 404", action, rec.Code)
		}
	}
}

// ---- UI-10 (#295): decide/undo/claim (GUI cesty, MIMO /api/v1) --------------

// reviewDecidePath / reviewUndoPath / reviewClaimPath — GUI cesty rozhodnutia
// Jedna pomocná funkcia, aby test nekĺzal medzi tvarmi URL a aby
// LD3 konsolidácia (4 legacy route → /decide) mala jediný zdroj ciest v testoch.
func reviewDecidePath(id string) string { return "/review-queue/" + id + "/decide" }
func reviewUndoPath(id string) string   { return "/review-queue/" + id + "/undo" }
func reviewClaimPath(id string) string  { return "/review-queue/" + id + "/claim" }

// TestReviewDecideIsIdBound — AK #295 (TDD kotva, Blok K FAIL-first):
// rozhodnutie je viazané VÝHRADNE na review_queue.id z path. Dve gorutiny
// rozhodujú dve RÔZNE id súbežne — ani jedno rozhodnutie nesmie zmeniť cieľ toho
// druhého (žiadny index/poradie stav), a poradové či indexové parametre v tele
// (prototyp-1.2 trieda chýb) nesmú prepísať cieľ: server ich odmietne, takže
// rozhodnutie sa nikdy nemôže vykonať „na susednom riadku".
func TestReviewDecideIsIdBound(t *testing.T) {
	fake := &fakeReviewQueueControl{listResult: guiReviewQueueSample()}
	s, store := guiCfgAdminServer(t, WithReviewQueueControl(fake))
	editor := guiMint(t, store, LevelEditor, "e")

	ids := []string{reviewQueueIDForTest, reviewQueueSecondIDForTest}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			rec := guiFeedbackReq(t, s, reviewDecidePath(id),
				guiCfgAdminForm(map[string]string{"action": "confirm", "note": "súbežné rozhodnutie"}),
				editor, "http://localhost/review-queue")
			if rec.Code != http.StatusSeeOther {
				t.Errorf("decide %s = %d, očakávame 303 (telo=%s)", id, rec.Code, rec.Body.String())
			}
		}(id)
	}
	wg.Wait()

	calls := fake.callsSnapshot()
	if len(calls) != len(ids) {
		t.Fatalf("seam Decide volaný %d×, očakávame %d (každé id práve raz)", len(calls), len(ids))
	}
	decided := make(map[string]int, len(calls))
	for _, c := range calls {
		if c.action != reviewDecideConfirm {
			t.Errorf("seam dostal action %q, očakávame %q (krátke meno z rozhodnutia)", c.action, reviewDecideConfirm)
		}
		if c.id != reviewQueueIDForTest && c.id != reviewQueueSecondIDForTest {
			t.Errorf("seam dostal id %q, ktoré nie je v žiadnej z ciest — rozhodnutie sa odtrhlo od path", c.id)
		}
		decided[c.id]++
	}
	for _, id := range ids {
		if decided[id] != 1 {
			t.Errorf("id %s rozhodnuté %d×, očakávame práve 1 (id-väzba pod súbehom)", id, decided[id])
		}
	}

	// Index/poradie v tele NIKDY nie je cieľ: 400 a žiadne volanie seamu.
	ordinal := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiCfgAdminForm(map[string]string{"action": "confirm", "index": "1"}),
		editor, "http://localhost/review-queue")
	if ordinal.Code != http.StatusBadRequest {
		t.Errorf("decide s index=1 = %d, očakávame 400 (id je výhradne z path)", ordinal.Code)
	}
	// Cudzie id v tele tiež nesmie prepísať cieľ cesty.
	smuggled := guiFeedbackReq(t, s, reviewDecidePath(reviewQueueIDForTest),
		guiCfgAdminForm(map[string]string{"action": "confirm", "id": reviewQueueSecondIDForTest}),
		editor, "http://localhost/review-queue")
	if smuggled.Code != http.StatusBadRequest {
		t.Errorf("decide s id v tele = %d, očakávame 400 (id je výhradne z path)", smuggled.Code)
	}
	if after := fake.callsSnapshot(); len(after) != len(calls) {
		t.Errorf("odmietnuté (index/id v tele) requesty prešli do seamu: %d → %d", len(calls), len(after))
	}
}

// ---- UI-10 (#295): JSON vetvy nových kindov + mapovanie akcie ----------------

// TestWriteReviewQueueError_UIDecideKinds — vetvy writeReviewQueueError, ktoré
// JSON /api/v1 akcie nemohli trafiť: already-resolved s AKTUÁLNYM
// stavom bodu, 422 dvojkrokové potvrdenie, 409 undo okno a 409 cudzí claim.
// Každá vetva nesie vlastné `field`, aby klient vedel, čo opraviť — preto sa
// overuje aj hint, nielen status a title.
func TestWriteReviewQueueError_UIDecideKinds(t *testing.T) {
	cases := []struct {
		name     string
		rerr     *ReviewQueueError
		status   int
		title    string
		detail   string
		field    string
		hintPart string
	}{
		{"already-resolved-state", NewReviewQueueAlreadyResolvedState(reviewStatusExpired),
			http.StatusConflict, "review already resolved",
			`already in state "expired"`, "status", "current state: expired"},
		{"two-step-required", NewReviewQueueTwoStepRequired("unproven finding needs the second confirmation"),
			http.StatusUnprocessableEntity, "two-step confirmation required",
			"unproven finding needs the second confirmation", "confirm_step", "confirm_step=2"},
		{"undo-window", NewReviewQueueUndoWindow("decision is older than the undo window"),
			http.StatusConflict, "undo not allowed",
			"decision is older than the undo window", "undo", "within 5 s of the decision"},
		{"claimed", NewReviewQueueClaimed("other@example"),
			http.StatusConflict, "review already claimed",
			`claimed by "other@example"`, "actor", "claimed by other@example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeReviewQueueError(rec, tc.rerr)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, chceme %d (telo=%s)", rec.Code, tc.status, rec.Body.String())
			}
			body := decodeProblemMap(t, rec)
			if body["title"] != tc.title || body["status"] != float64(tc.status) {
				t.Errorf("problem = %v, chceme title %q status %d", body, tc.title, tc.status)
			}
			if got, _ := body["detail"].(string); !strings.Contains(got, tc.detail) {
				t.Errorf("detail = %q, chceme obsah %q", got, tc.detail)
			}
			errs, _ := body["errors"].([]any)
			if len(errs) != 1 {
				t.Fatalf("errors = %v, chceme práve jeden záznam", body["errors"])
			}
			first, _ := errs[0].(map[string]any)
			if first["field"] != tc.field {
				t.Errorf("field = %v, chceme %q", first["field"], tc.field)
			}
			if got, _ := first["hint"].(string); !strings.Contains(got, tc.hintPart) {
				t.Errorf("hint = %q, chceme obsah %q", got, tc.hintPart)
			}
		})
	}
}

// TestReviewDecideDomainAction_Exported — exportovaná podoba mapovania krátkych
// mien (cmd adaptér ju musí volať, nie kopírovať): štyri GUI mená → doménové
// review_queue.action, všetko ostatné = ("", false) bez tichého defaultu.
func TestReviewDecideDomainAction_Exported(t *testing.T) {
	for _, tc := range []struct{ short, domain string }{
		{reviewDecideConfirm, reviewQueueActionConfirm},
		{reviewDecideDowngrade, reviewQueueActionDowngrade},
		{reviewDecideReinvestigate, reviewQueueActionReinvestigate},
		{reviewDecideClose, reviewQueueActionClose},
	} {
		got, ok := ReviewDecideDomainAction(tc.short)
		if !ok || got != tc.domain {
			t.Errorf("ReviewDecideDomainAction(%q) = (%q,%v), chceme (%q,true)", tc.short, got, ok, tc.domain)
		}
	}
	for _, bad := range []string{"", "Confirm", "confirm_proven", "downgrade_unresolved", "bogus"} {
		if got, ok := ReviewDecideDomainAction(bad); ok || got != "" {
			t.Errorf("ReviewDecideDomainAction(%q) = (%q,%v), chceme (\"\",false)", bad, got, ok)
		}
	}
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-10 sonar remediation: writeReviewQueueError vetvy nových kindov priamo — already-resolved s aktuálnym stavom bodu, 422 two-step, 409 undo okno, 409 claimed s držiteľom (title/detail/field/hint), plus exportované ReviewDecideDomainAction mapovanie krátkych mien vrátane neplatných vstupov)
