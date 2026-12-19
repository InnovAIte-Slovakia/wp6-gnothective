// Kontraktové testy ľudského feedbacku na uzavretú investigáciu (requirement, GitLab
// frozen-spec D2, §4.5/§2.7.2).
//
// Rovnaký režim ako actions_test.go: api nesmie importovať core/store
// §4.5), preto testy pracujú s fake InvestigationFeedbackStore seamom (api-lokálna
// chybová slovčná zásoba FeedbackError), nie so skutočným store.FeedbackRepository.
// Rozhodovacia logika (existencia + terminál) patrí pod handler cez čítací seam
// s.investigations; tu meriame IBA mapovanie seam-výsledok + stav → HTTP.
//
// DVE VETVY MONTÁŽE (pitfall note): server bez WithInvestigationFeedbackStore
// (mutačná route sa NEREGISTRUJE → 404) aj server s nasadeným seamom (plný
// kontrakt). Testovať len injectovanú vetvu by nechalo defaultnú cestu ujsť do
// produkcie.
package api

import (
	"context"
	"net/http"
	"testing"
)

// Lit konštanty (sonar go:S1192 — duplicitné literály): mechanické URL/JSON
// reťazce recyklované vo viacerých testoch, nie domainové hodnoty (tie ostávajú
// čitateľné inline). feedbackAPIPath skladá kanonickú POST …/feedback URL.
const (
	feedbackAPIBase       = "/api/v1/investigations/" // ×12 pred úpravou
	feedbackAPISuffix     = "/feedback"               // ×12 pred úpravou
	feedbackReportedState = "reported"                // kanonický terminálny stav happy-path (×9)
	feedbackConfirmedJSON = `{"rating":"confirmed"}`  // najčastejšie testovacie telo (×5)
)

// feedbackAPIPath — full POST …/feedback URL pre matrixInvestigationID (requirement #50).
func feedbackAPIPath() string { return feedbackAPIBase + matrixInvestigationID + feedbackAPISuffix }

// fakeInvestigationFeedbackStore — InvestigationFeedbackStore nad pamäťou. Vracia
// vopred nastavenú chybu (forcedErr; nil = úspech) a zaznamenáva volania (overenie
// že handler posunul investigation ID + subject + rating až do seamu). Rozhodnutie
// podľa ID NEmodeluje — existenciu + terminál overuje handler cez s.investigations;
// stub len doručí kontraktný výsledok.
type fakeInvestigationFeedbackStore struct {
	recordCalls []feedbackCall
	forcedErr   *FeedbackError
}

// feedbackCall — zaznamenané argumenty jedného Record volania (overenie že handler
// posunul ID/subject/rating až do seamu, nie len volal naslepo).
type feedbackCall struct {
	investigationID    string
	subject            string
	rating             string
	correctedRootCause string
	note               string
	evidence           []byte
}

func (f *fakeInvestigationFeedbackStore) Record(_ context.Context, req FeedbackRequest) *FeedbackError {
	f.recordCalls = append(f.recordCalls, feedbackCall{
		investigationID: req.InvestigationID, subject: req.Subject, rating: req.Rating,
		correctedRootCause: req.CorrectedRootCause, note: req.Note, evidence: req.Evidence,
	})
	return f.forcedErr
}

// newFeedbackServer — montáž pre feedback testy: čítací seam (overenie terminálu)
// + feedback seam. Bez authenticatoru/idem/audit (protectMutating nil-parita,
// route prejde bezo zmeny — rovnaký dôvod ako actions_test NewServer bez nich).
func newFeedbackServer(t *testing.T, inv *fakeInvestigationRead, fb *fakeInvestigationFeedbackStore) *Server {
	t.Helper()
	return NewServer(domainConfigTest(), WithInvestigationReader(inv), WithInvestigationFeedbackStore(fb))
}

// feedbackInv — čítací seam s jednou investigáciou daného stavu (handler overí
// terminál cez GetInvestigation; stateTerminal = {reported, failed, canceled}).
func feedbackInv(state string) *fakeInvestigationRead {
	return &fakeInvestigationRead{byID: map[string]InvestigationRow{
		matrixInvestigationID: {ID: matrixInvestigationID, State: state},
	}}
}

// ---- happy path ------------------------------------------------------------

// 200 happy path: terminálna investigácia + feedback seam úspech. Plain {} telo
// (openapi 200 schema {}, žiadny podriadený prostriedok s id). Handler posunul
// ID + subject (anonymous, nil-auth parita) + rating až do seamu.
func TestHandleInvestigationFeedback_HappyPath(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(),
		`{"rating":"confirmed","corrected_root_cause":"H2","note":"sedí s INC-42","evidence":[{"k":"v"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	// plain {} telo (Feedback zaznamenaný)
	if got := rec.Body.String(); got != "{}\n" && got != "{}" {
		t.Errorf("telo = %q, očakávam prázdne JSON {}", got)
	}
	// handler posunul argumenty do seamu
	if len(fb.recordCalls) != 1 {
		t.Fatalf("recordCalls = %d, očakávam 1 (handler zavolal seam)", len(fb.recordCalls))
	}
	c := fb.recordCalls[0]
	if c.investigationID != matrixInvestigationID {
		t.Errorf("investigationID = %q, očakávam %q", c.investigationID, matrixInvestigationID)
	}
	if c.rating != "confirmed" {
		t.Errorf("rating = %q, očakávam confirmed", c.rating)
	}
	if c.correctedRootCause != "H2" {
		t.Errorf("correctedRootCause = %q, očakávam H2", c.correctedRootCause)
	}
	if c.note != "sedí s INC-42" {
		t.Errorf("note = %q, očakávam sedí s INC-42", c.note)
	}
	if c.subject != anonymousSubject {
		t.Errorf("subject = %q, očakávam %q (nil-auth fallback)", c.subject, anonymousSubject)
	}
	if string(c.evidence) != `[{"k":"v"}]` {
		t.Errorf("evidence = %q, očakávam surové JSON bajty tela", string(c.evidence))
	}
}

// Iné terminály (failed, canceled) tiež priechodzie (stateTerminal množina).
func TestHandleInvestigationFeedback_AllTerminalStatesPass(t *testing.T) {
	for _, state := range []string{"reported", "failed", "canceled"} {
		fb := &fakeInvestigationFeedbackStore{}
		srv := newFeedbackServer(t, feedbackInv(state), fb)
		rec := postBody(t, srv, feedbackAPIPath(), `{"rating":"partial"}`)
		if rec.Code != http.StatusOK {
			t.Errorf("state %q: status %d, očakávam 200 (terminál)", state, rec.Code)
		}
	}
}

// ---- 404: neznáma investigácia (handler rozhodne cez GetInvestigation) -------

// Investígia neexistuje → 404 (čítací seam vráti ok=false), feedback seam sa
// ani nevolá.
func TestHandleInvestigationFeedback_NotFound(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	// prázdny byID → GetInvestigation vráti ok=false (investigácia neznáma),
	// nie štát "" (to by bol nete rminál → 409, nie 404).
	srv := newFeedbackServer(t, &fakeInvestigationRead{}, fb)

	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávam 404 (investigácia neexistuje)", rec.Code)
	}
	if len(fb.recordCalls) != 0 {
		t.Errorf("recordCalls = %d, očakávam 0 (feedback seam sa nevolá pri neznámej investigácii)", len(fb.recordCalls))
	}
}

// ---- 409: nie je terminálna -------------------------------------------------

// Investígia v nete rminálnom stave (investigating) → 409, feedback seam sa
// ani nevolá (handler rozhodne terminál pred zápisom).
func TestHandleInvestigationFeedback_NotTerminal(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv("investigating"), fb)

	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409 (nie je terminálna)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "investigation not terminal" {
		t.Errorf("titulok = %q, očakávam investigation not terminal", doc.Title)
	}
	wantFieldError(t, doc, "state")
	if len(fb.recordCalls) != 0 {
		t.Errorf("recordCalls = %d, očakávam 0 (feedback seam sa nevolá pred terminálom)", len(fb.recordCalls))
	}
}

// ---- 422: rating -------------------------------------------------------------

// Neplatný rating (mimo enumu) → 422 + fieldError na rating.
func TestHandleInvestigationFeedback_RatingInvalid(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), `{"rating":"awesome"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (rating mimo enumu)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "rating invalid" {
		t.Errorf("titulok = %q, očakávam rating invalid", doc.Title)
	}
	wantFieldError(t, doc, "rating")
	if len(fb.recordCalls) != 0 {
		t.Errorf("recordCalls = %d, očakávam 0 (neplatný rating sa neodovzdá seamu)", len(fb.recordCalls))
	}
}

// Chýbajúci rating (prázdne telo) → 422 (rating required). decodeOptionalJSON
// prázdne telo = žiadna chyba, takže padá na validáciu ratingu, nie na 400.
func TestHandleInvestigationFeedback_RatingMissingEmptyBody(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (rating required, prázdne telo)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "rating invalid" {
		t.Errorf("titulok = %q, očakávam rating invalid", doc.Title)
	}
	wantFieldError(t, doc, "rating")
}

// Chýbajúci rating (JSON bez poľa rating) → 422.
func TestHandleInvestigationFeedback_RatingMissingJSON(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), `{"note":"prázdne rating pole"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (rating chýba v JSON)", rec.Code)
	}
}

// ---- 400: malformed telo -----------------------------------------------------

// Malformed JSON → 400 (decodeOptionalJSON odmietne, nie 422).
func TestHandleInvestigationFeedback_MalformedBody(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), `{not json`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (malformed JSON)", rec.Code)
	}
}

// Neznáme pole v tele → 400 (decodeOptionalJSON: DisallowUnknownFields, tiché
// ignorovanie preklepu by klamalo klienta).
func TestHandleInvestigationFeedback_UnknownFieldRejected(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), `{"rating":"confirmed","surprise":"x"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (neznáme pole)", rec.Code)
	}
}

// ---- 500: internal (seam chyba perzistencie) ---------------------------------

// Feedback seam vráti Internal → 500 bez detailu (writeInternalError).
func TestHandleInvestigationFeedback_Internal(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{forcedErr: NewFeedbackInternal()}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500 (internal seam chyba)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// ---- route prítomnosť (seam kultúra: nil ⇒ route sa NEREGISTRUJE ⇒ 404) ------

// So seamom: route odpovedá (nie 404) — handler sa vykonal.
func TestInvestigationFeedbackRoutes_PresentWhenSeamMounted(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)

	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code == http.StatusNotFound {
		t.Fatalf("feedback route = 404, očakávam registrovanú route (seam nasadený); telo=%s", rec.Body.String())
	}
}

// Bez seamu: route vracia chi 404 (nezaregistrovaná) pre každého rovnako —
// žiadna auth evaluácia (rovnaký invariant ako planned cesty v rbac_matrix_test).
func TestInvestigationFeedbackRoutes_AbsentWithoutSeam(t *testing.T) {
	srv := NewServer(domainConfigTest()) // bez WithInvestigationFeedbackStore

	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("feedback route = %d, očakávam 404 (route nezaregistrovaná bez seamu)", rec.Code)
	}
}

// feedbackEvidence — prázdne evidence = nil pre zápis (jsonb default '{}').
func TestFeedbackEvidence_EmptyIsNil(t *testing.T) {
	if got := feedbackEvidence(nil); got != nil {
		t.Errorf("feedbackEvidence(nil) = %v, očakávam nil", got)
	}
	if got := feedbackEvidence([]byte(`[]`)); string(got) != `[]` {
		t.Errorf("feedbackEvidence([]) = %q, očakávam []", string(got))
	}
}

// compile-time guard: fake plní api-lokálny seam.
var _ InvestigationFeedbackStore = (*fakeInvestigationFeedbackStore)(nil)

// ---- coverage: handler vetvy, ktoré happy-path nekryje (requirement #50) ----------

// errInvestigationRead — čítací seam, ktorého GetInvestigation VRÁTI chybu (nie
// neznalosť, nie terminál). fakeInvestigationRead (readapi_test) chybu vrátiť
// nevie; potrebný na overenie GetInvestigation err → 500 vetvy handlera.
type errInvestigationRead struct{}

func (errInvestigationRead) ListInvestigations(context.Context, InvestigationListQuery) ([]InvestigationRow, error) {
	return nil, nil
}
func (errInvestigationRead) GetInvestigation(context.Context, string) (InvestigationRow, bool, error) {
	return InvestigationRow{}, false, errTestRead
}
func (errInvestigationRead) ListHypotheses(context.Context, string) ([]HypothesisRow, error) {
	return nil, nil
}
func (errInvestigationRead) ListEvidence(context.Context, string) ([]EvidenceRow, error) {
	return nil, nil
}
func (errInvestigationRead) ListInvestigationMemory(context.Context, string) ([]MemoryRow, error) {
	return nil, nil
}
func (errInvestigationRead) GetReport(context.Context, string) (ReportRow, bool, error) {
	return ReportRow{}, false, nil
}

var _ InvestigationReadProvider = errInvestigationRead{}

// Prázdne {id} (chi {id} segment prázdny) → 400 (invalid investigation id),
// ešte pred decode tela. Dvoj-lomka v ceste = prázdny id segment.
func TestHandleInvestigationFeedback_EmptyID400(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)
	rec := postBody(t, srv, feedbackAPIBase+feedbackAPISuffix, feedbackConfirmedJSON)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (prázdne id), telo=%s", rec.Code, rec.Body.String())
	}
	doc := decodeProblem(t, rec)
	if doc.Title != invalidInvestigationFeedbackID {
		t.Errorf("titulok = %q, očakávam %q", doc.Title, invalidInvestigationFeedbackID)
	}
	wantFieldError(t, doc, "id")
	if len(fb.recordCalls) != 0 {
		t.Errorf("recordCalls = %d, očakávam 0 (seam sa nevolá pri prázdnom id)", len(fb.recordCalls))
	}
}

// nil čítací seam (s.investigations) → 500 (writeInternalError feedbackInternalContext),
// ešte pred GetInvestigation. Server zostavený BEZ WithInvestigationReader.
func TestHandleInvestigationFeedback_NilReadSeam500(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := NewServer(domainConfigTest(), WithInvestigationFeedbackStore(fb)) // bez čítacieho seamu
	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500 (nil čítací seam), telo=%s", rec.Code, rec.Body.String())
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// GetInvestigation vráti chybu (nie neznalosť, nie terminál) → 500 jadra, nie 404;
// feedback seam sa nevolá (handler padne skôr).
func TestHandleInvestigationFeedback_GetInvestigationErr500(t *testing.T) {
	fb := &fakeInvestigationFeedbackStore{}
	srv := NewServer(domainConfigTest(),
		WithInvestigationReader(errInvestigationRead{}),
		WithInvestigationFeedbackStore(fb))
	rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500 (GetInvestigation err), telo=%s", rec.Code, rec.Body.String())
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
	if len(fb.recordCalls) != 0 {
		t.Errorf("recordCalls = %d, očakávam 0 (seam sa nevolá pri chybe GetInvestigation)", len(fb.recordCalls))
	}
}

// writeFeedbackError — FeedbackError druh → HTTP status. Overené cez seam-chybu
// PO prechode terminál-checkom (reported inv + forcedErr), teda priamo vetvenie
// mapovania, nie handler-rozhodovanie. Internal arm už kryje TestHandleInvestigationFeedback_Internal.
func TestHandleInvestigationFeedback_SeamErrorMapping(t *testing.T) {
	cases := []struct {
		name    string
		forced  *FeedbackError
		want    int
		wantTit string
	}{
		{"notfound", NewFeedbackNotFound(), http.StatusNotFound, "investigation not found"},
		{"notclosed", NewFeedbackNotClosed("investigating"), http.StatusConflict, "investigation not terminal"},
		{"validation-field", NewFeedbackValidation("rating", "enum: confirmed|incorrect|partial"), http.StatusUnprocessableEntity, "rating invalid"},
		{"validation-nofield", NewFeedbackValidation("", "malformed telo"), http.StatusBadRequest, "invalid body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := &fakeInvestigationFeedbackStore{forcedErr: tc.forced}
			srv := newFeedbackServer(t, feedbackInv(feedbackReportedState), fb)
			rec := postBody(t, srv, feedbackAPIPath(), feedbackConfirmedJSON)
			if rec.Code != tc.want {
				t.Fatalf("[%s] status = %d, očakávam %d, telo=%s", tc.name, rec.Code, tc.want, rec.Body.String())
			}
			doc := decodeProblem(t, rec)
			if doc.Title != tc.wantTit {
				t.Errorf("[%s] titulok = %q, očakávam %q", tc.name, doc.Title, tc.wantTit)
			}
			// NotClosed/NotFound: terminál už overený, ale seam padol → 0 zápisov
			// neznamená chybu (handler posunul args do seamu, seam ich zahodil chybou).
		})
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4/4 sonar-fixpack: coverage feedback.go — empty id→400, nil čítací seam→500, GetInvestigation err→500 (errInvestigationRead fake), writeFeedbackError arms NotClosed/Validation±field VIA seam-error path po terminál-checku; Internal arm už krytý)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
