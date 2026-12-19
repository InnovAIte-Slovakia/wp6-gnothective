// Kontraktové testy operátorských akcií investigácie (requirement
// frozen-spec S2, §4.5/§2.7.2).
//
// Rovnaký režim ako flowack_test.go: api nesmie importovať core/store
// §4.5), preto testy pracujú s fake InvestigationActions seamom (api-lokálna
// chybová slovčná zásoba TriggerError/CancelError), nie so skutočným Managerom.
// Rozhodovacia logika (anti-redundancy gate, stavový stroj) patrí pod core
// testy; tu meriame IBA mapovanie seam-výsledok → HTTP (handler kontrakt).
//
// DVE VETVY MONTÁŽE (pitfall note): server bez WithInvestigationActions (mutačné
// route sa NEREGISTRUJÚ → 404) aj server s nasadeným seamom (plný kontrakt).
// Testovať len injectovanú vetvu by nechalo defaultnú cestu ujsť do produkcie.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeInvestigationActions — InvestigationActions nad pamäťou. Vracia vopred
// nastavený outcome/chybu a zaznamenáva volania (overenie že handler posunul
// problémové/investigačné ID až do seamu). Rozhodnutie podľa ID NEmodeluje core
// logiku — tú kryjú unit testy core balíka; stub len doručí kontraktný výsledok.
type fakeInvestigationActions struct {
	triggerCalls   []string
	triggerOutcome TriggerOutcome
	triggerErr     *TriggerError
	cancelCalls    []string
	cancelOutcome  CancelOutcome
	cancelErr      *CancelError
}

func (f *fakeInvestigationActions) TriggerInvestigation(_ context.Context, problemID string) (TriggerOutcome, *TriggerError) {
	f.triggerCalls = append(f.triggerCalls, problemID)
	return f.triggerOutcome, f.triggerErr
}

func (f *fakeInvestigationActions) CancelInvestigation(_ context.Context, investigationID string) (CancelOutcome, *CancelError) {
	f.cancelCalls = append(f.cancelCalls, investigationID)
	return f.cancelOutcome, f.cancelErr
}

// ---- POST /api/v1/problems/{id}/investigate --------------------------------

// 200 happy path: objekt {id, state, _links:{self, stream}} s kanonickými
// cestami (self = GET detail, stream = SSE live-tail, obe registrované route).
func TestHandleProblemInvestigate_HappyPath(t *testing.T) {
	f := &fakeInvestigationActions{triggerOutcome: TriggerOutcome{
		InvestigationID: matrixInvestigationID, State: string(stateQueuedTest), Started: true}}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	var dto investigateOutcomeDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	if dto.ID != matrixInvestigationID {
		t.Errorf("id = %q, očakávam %q", dto.ID, matrixInvestigationID)
	}
	if dto.State != string(stateQueuedTest) {
		t.Errorf("state = %q, očakávam %q", dto.State, string(stateQueuedTest))
	}
	if want := "/api/v1/investigations/" + matrixInvestigationID; dto.Links.Self != want {
		t.Errorf("_links.self = %q, očakávam %q", dto.Links.Self, want)
	}
	if want := "/api/v1/investigations/" + matrixInvestigationID + "/stream"; dto.Links.Stream != want {
		t.Errorf("_links.stream = %q, očakávam %q", dto.Links.Stream, want)
	}
	// handler posunul problémové ID do seamu
	if len(f.triggerCalls) != 1 || f.triggerCalls[0] != matrixProblemID {
		t.Errorf("triggerCalls = %v, očakávam [%q] (handler posunul id do seamu)", f.triggerCalls, matrixProblemID)
	}
}

// ProblemNotFound → 404 problem+json.
func TestHandleProblemInvestigate_ProblemNotFound(t *testing.T) {
	f := &fakeInvestigationActions{triggerErr: NewTriggerProblemNotFound()}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávam 404", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "problem not found" {
		t.Errorf("titulok = %q, očakávam problem not found", doc.Title)
	}
}

// ProblemMuted → 409 problem+json s hintom (writeProblem, ten istý 409 writer
// ako idempotency 409).
func TestHandleProblemInvestigate_ProblemMuted(t *testing.T) {
	f := &fakeInvestigationActions{triggerErr: NewTriggerProblemMuted()}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "problem muted" {
		t.Errorf("titulok = %q, očakávam problem muted", doc.Title)
	}
	wantFieldError(t, doc, "problem")
}

// AntiRedundancy → 429 + Retry-After (> 0) + link na bežiacu investigáciu v tele.
func TestHandleProblemInvestigate_AntiRedundancy(t *testing.T) {
	f := &fakeInvestigationActions{triggerErr: NewTriggerAntiRedundancy(matrixInvestigationID, 30*time.Second)}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, očakávam 429", rec.Code)
	}
	// Retry-After musí byť kladné celé sekundy (frozen-spec D3).
	ra := rec.Header().Get(retryAfterHeader)
	if secs, err := strconv.Atoi(ra); err != nil || secs <= 0 {
		t.Errorf("Retry-After = %q, očakávam kladné celé sekundy (err=%v)", ra, err)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "investigation in progress" {
		t.Errorf("titulok = %q, očakávam investigation in progress", doc.Title)
	}
	// telo nesie link na bežiacu investigáciu (hint poľa)
	found := false
	for _, fe := range doc.Errors {
		if fe.Field == "investigation_id" && strings.Contains(fe.Hint, "/api/v1/investigations/"+matrixInvestigationID) {
			found = true
		}
	}
	if !found {
		t.Errorf("errors = %+v, očakávam hint s linkom na bežiacu investigáciu %q", doc.Errors, matrixInvestigationID)
	}
}

// AntiRedundancy s nekladným zostatkom → Retry-After normalizovaný na minimum 1s
// (frozen-spec D3: 0→fallback, nie falošná čakacia doba).
func TestHandleProblemInvestigate_AntiRedundancy_ZeroRetryAfterNormalizes(t *testing.T) {
	f := &fakeInvestigationActions{triggerErr: NewTriggerAntiRedundancy(matrixInvestigationID, 0)}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, očakávam 429", rec.Code)
	}
	ra := rec.Header().Get(retryAfterHeader)
	if secs, err := strconv.Atoi(ra); err != nil || secs < 1 {
		t.Errorf("Retry-After = %q, očakávam >= 1 (D3 normalizácia nekladného zostatku)", ra)
	}
}

// Internal (chyba perzistencie) → 500 bez detailu (writeInternalError).
func TestHandleProblemInvestigate_Internal(t *testing.T) {
	f := &fakeInvestigationActions{triggerErr: NewTriggerInternal()}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// ---- POST /api/v1/investigations/{id}/cancel -------------------------------

// 200 happy path: {id, state, finished_at} (canceled je terminálny → FinishedAt).
func TestHandleInvestigationCancel_HappyPath(t *testing.T) {
	fin := time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC)
	f := &fakeInvestigationActions{cancelOutcome: CancelOutcome{
		InvestigationID: matrixInvestigationID, State: string(stateCanceledTest), FinishedAt: &fin}}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/investigations/"+matrixInvestigationID+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	var dto investigateCancelDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	if dto.ID != matrixInvestigationID {
		t.Errorf("id = %q, očakávam %q", dto.ID, matrixInvestigationID)
	}
	if dto.State != string(stateCanceledTest) {
		t.Errorf("state = %q, očakávam %q", dto.State, string(stateCanceledTest))
	}
	if dto.FinishedAt != rfc3339UTC(fin) {
		t.Errorf("finished_at = %q, očakávam %q", dto.FinishedAt, rfc3339UTC(fin))
	}
	if len(f.cancelCalls) != 1 || f.cancelCalls[0] != matrixInvestigationID {
		t.Errorf("cancelCalls = %v, očakávam [%q]", f.cancelCalls, matrixInvestigationID)
	}
}

// Idempotentné už-zrušené: seam vracia stav canceled (nie chybu) → handler 200
// rovnako ako čerstvé zrušenie (frozen-spec D1).
func TestHandleInvestigationCancel_IdempotentAlreadyCanceled(t *testing.T) {
	fin := time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC)
	f := &fakeInvestigationActions{cancelOutcome: CancelOutcome{
		InvestigationID: matrixInvestigationID, State: string(stateCanceledTest), FinishedAt: &fin}}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/investigations/"+matrixInvestigationID+"/cancel", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávam 200 (idempotentné už-zrušené)", rec.Code)
	}
}

// NotFound → 404 problem+json.
func TestHandleInvestigationCancel_NotFound(t *testing.T) {
	f := &fakeInvestigationActions{cancelErr: NewCancelNotFound()}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/investigations/"+matrixInvestigationID+"/cancel", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávam 404", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "investigation not found" {
		t.Errorf("titulok = %q, očakávam investigation not found", doc.Title)
	}
}

// Iný terminál (reported) → 409 problem+json s hintom „already in terminal state".
func TestHandleInvestigationCancel_Terminal(t *testing.T) {
	f := &fakeInvestigationActions{cancelErr: NewCancelTerminal(string(stateReportedTest))}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/investigations/"+matrixInvestigationID+"/cancel", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "investigation terminal" {
		t.Errorf("titulok = %q, očakávam investigation terminal", doc.Title)
	}
	hint := stateHint(doc, string(stateReportedTest))
	if hint == "" {
		t.Errorf("errors = %+v, očakávam hint s terminálnym stavom %q", doc.Errors, string(stateReportedTest))
	}
}

// ---- route prítomnosť (seam kultúra: nil ⇒ route sa NEREGISTRUJE ⇒ 404) -----

// So seamom: route odpovedá (nie 404) — handler sa vykonal (seam doručil outcome).
func TestInvestigationActionsRoutes_PresentWhenSeamMounted(t *testing.T) {
	f := &fakeInvestigationActions{triggerOutcome: TriggerOutcome{
		InvestigationID: matrixInvestigationID, State: string(stateQueuedTest), Started: true}}
	srv := NewServer(domainConfigTest(), WithInvestigationActions(f))

	rec := postBody(t, srv, "/api/v1/problems/"+matrixProblemID+"/investigate", "")
	if rec.Code == http.StatusNotFound {
		t.Fatalf("investigate route = 404, očakávam registrovanú route (seam nasadený); telo=%s", rec.Body.String())
	}
	// cancel route tiež registrovaná (nie 404)
	rec2 := postBody(t, srv, "/api/v1/investigations/"+matrixInvestigationID+"/cancel", "")
	if rec2.Code == http.StatusNotFound {
		t.Fatalf("cancel route = 404, očakávam registrovanú route (seam nasadený); telo=%s", rec2.Body.String())
	}
}

// Bez seamu: obe route vracajú chi 404 (nezaregistrované) pre každého rovnako —
// žiadna auth evaluácia (rovnaký invariant ako planned cesty v rbac_matrix_test).
func TestInvestigationActionsRoutes_AbsentWithoutSeam(t *testing.T) {
	srv := NewServer(domainConfigTest()) // bez WithInvestigationActions

	for _, target := range []string{
		"/api/v1/problems/" + matrixProblemID + "/investigate",
		"/api/v1/investigations/" + matrixInvestigationID + "/cancel",
	} {
		rec := postBody(t, srv, target, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, očakávam 404 (route nezaregistrovaná bez seamu)", target, rec.Code)
		}
	}
}

// stateHint — nájde hint pre pole state (pomocník pre cancel-terminal test).
func stateHint(doc problemDoc, state string) string {
	for _, fe := range doc.Errors {
		if fe.Field == "state" && strings.Contains(fe.Hint, state) {
			return fe.Hint
		}
	}
	return ""
}

// stateQueuedTest / stateCanceledTest / stateReportedTest — kanonické stavy ako
// string (core investigate.State reťazce; api ich dostáva už ako string cez
// seam, preto v teste priame literály zhodné s DB CHECK 000005:23).
const (
	stateQueuedTest   = "queued"
	stateCanceledTest = "canceled"
	stateReportedTest = "reported"
)

// domainConfigTest — minimálna konfigurácia servera pre testy (rovnaká ako
// ostatné testy v balíku: domain.Config{Version: "test"}).
func domainConfigTest() domain.Config {
	return domain.Config{Version: "test"}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
