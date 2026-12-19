// POST /api/v1/investigations/{id}/feedback — operátorský feedback na uzavretú
// investigáciu (requirement frozen-spec D2, §2.4d — rozšírenie
// pamäti služby, vrstva 2, rola editor+).
//
// Vrstenie (§4.5): api NESMIE importovať store ani core. Mutovací seam
// InvestigationFeedbackStore je preto deklarovaný TU (konzument) s vlastnou,
// api-lokálnou chybovou slovnej zásobou (FeedbackError) — implementáciu aj
// mapovanie doménových chýb nasadí kompozičný koreň cmd/gnothective adaptérom
// nad store.FeedbackRepository (E-08, migration 000009). Rovnaký režim ako
// InvestigationActions/ProblemAckControl: api drží kontraktnú mapu HTTP statusov,
// jazyk chýb core jazyka ostáva mimo balíka.
//
// Kontrakt (frozen-spec D2, openapi.go:701-745):
//   - 200 { } „Feedback zaznamenaný." (plain, idempotentný podľa cieľového stavu);
//     rating povinný enum {confirmed, incorrect, partial}; corrected_root_cause,
//     note, evidence voliteľné;
//     investigácia neexistuje 404; nie je terminálna 409 (terminál =
//     {reported, failed, canceled}, closed je housekeeping po reported — NIE
//     terminál, stream_mapper.go:93-97); malformed telo 400; rating mimo enumu
//     alebo chýba 422; chyba perzistencie 500.
//
// Terminál rozhoduje HANDLER cez už nasadený čítací seam s.investigations
// (InvestigationReadProvider.GetInvestigation), nie feedback seam — rovnaký
// kanonický súbor terminálnych stavov (stateTerminal) ako SSE done-event a
// cancel-terminál (actions.go), teda jedna pravda o terminále v celom balíku.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// FeedbackRequest — vstupy Record (requirement) zoskupené do jedného celku: identita
// investigácie + operátora a obsah feedbacku (rating/korekcia/poznámka/dôkazy).
// Signatúrová konsolidácia podľa sonar go:S107 (>7 parametrov = Record niesol 7
// parametrov + receiver) — tie isté hodnoty, tie isté zdroje, len iný tvar
// signatúry (rovnaký režim ako investigateWorkerDeps, cmd/gnothective, #89).
// Exportovaný: typ фигуруje v signatúre seamu, ktorú plní aj cmd adaptér.
type FeedbackRequest struct {
	InvestigationID    string
	Subject            string
	Rating             string
	CorrectedRootCause string
	Note               string
	Evidence           []byte
}

// InvestigationFeedbackStore — mutovací seam pre ľudský feedback na uzavretú
// investigáciu (requirement, frozen-spec D2). Deklarovaný konzumentom (api); adaptér
// v cmd/gnothective do neho obalí store.FeedbackRepository.Create (E-08) +
// mapovanie doménových chýb. Návratová chyba je api-lokálna (*FeedbackError),
// nie core sentinel — api tým nepozná jazyk chýb balíka (§4.5, rovnaký
// režim ako InvestigationActions).
//
// Metóda nesie práve to, čo handler potrebuje vedieť: identitu investigácie a
// operátora + obsah feedbacku (rating/korekcia/poznámka/dôkazy) — celé ako jeden
// FeedbackRequest. Nič viac („declaring only what the handler uses", §4.5).
type InvestigationFeedbackStore interface {
	// Record — zaznamenaj feedback operátora k investigácii. Úspech = nil.
	// Chyba = *FeedbackError: investigácia neexistuje (404), chyba perzistencie
	// (500) — terminál overuje handler pred volaním (stateTerminal), takže
	// NotClosed je len obranná vrstva adaptéra. subject je OIDC subject editora
	// (created_by, E-08 NOT NULL); evidence sú surové JSON bajty (jsonb stĺpec),
	// celé ako FeedbackRequest.Evidence.
	Record(ctx context.Context, req FeedbackRequest) *FeedbackError
}

// WithInvestigationFeedbackStore — nasadí InvestigationFeedbackStore seam a
// ZAREGISTRUJE POST /api/v1/investigations/{id}/feedback (requirement D2). Bez
// nasadenia sa mutačná route NEREGISTRUJE (404, seam-kultúra server.go:377 —
// rovnaká ako investigate/cancel/ack): endpoint, ktorý by len predierkoval
// neprítomnú schopnosť, by klamal operátora.
func WithInvestigationFeedbackStore(store InvestigationFeedbackStore) ServerOption {
	return func(s *Server) { s.feedback = store }
}

// FeedbackErrorKind — druh zlyhania Record (discriminator, S2 štýl ako
// TriggerErrorKind/CancelErrorKind/AckErrorKind).
type FeedbackErrorKind int

const (
	// FeedbackErrNotFound — investigácia so zadaným ID neexistuje (→ 404).
	FeedbackErrNotFound FeedbackErrorKind = iota
	// FeedbackErrNotClosed — investigácia nie je v terminálnom stave (→ 409).
	// Obranná vrstva: terminál už overil handler cez GetInvestigation, takže
	// adaptér sem padne len pri race medzi checkom a zápisom. State nesie
	// aktuálny stav pre hint.
	FeedbackErrNotClosed
	// FeedbackErrValidation — neplatné telo (malformed JSON, → 400) alebo
	// rating mimo enumu (→ 422). Field/Hint nesú ktoré pole a čo opraviť.
	FeedbackErrValidation
	// FeedbackErrInternal — chyba perzistencie/seamu, detail sa neodhaľuje (→ 500).
	FeedbackErrInternal
)

// FeedbackError — api-lokálny nosič zlyhania feedbacku (jedna slovná zásoba pre
// handler aj cmd adaptér). Detail/Field/Hint/State platia len pre príslušné Kind
// (Kind je discriminator, nie textové porovnanie — rovnaký dôvod ako AckError).
type FeedbackError struct {
	Kind   FeedbackErrorKind
	Detail string // FeedbackErrValidation: detail malformed tela
	Field  string // FeedbackErrValidation: ktoré pole
	Hint   string // FeedbackErrValidation: čo opraviť
	State  string // FeedbackErrNotClosed: aktuálny stav investigácie
}

// NewFeedbackNotFound — constructor pre 404 (investigácia neexistuje).
func NewFeedbackNotFound() *FeedbackError { return &FeedbackError{Kind: FeedbackErrNotFound} }

// NewFeedbackNotClosed — constructor pre 409 (investigácia nie je terminálna).
func NewFeedbackNotClosed(state string) *FeedbackError {
	return &FeedbackError{Kind: FeedbackErrNotClosed, State: state}
}

// NewFeedbackValidation — constructor pre 422 (rating mimo enumu) alebo 400
// (malformed telo). Field nesie ktoré pole, Hint čo klient opraví.
func NewFeedbackValidation(field, hint string) *FeedbackError {
	return &FeedbackError{Kind: FeedbackErrValidation, Field: field, Hint: hint}
}

// NewFeedbackInternal — constructor pre 500 (chyba perzistencie, detail skrytý).
func NewFeedbackInternal() *FeedbackError { return &FeedbackError{Kind: FeedbackErrInternal} }

// feedbackRatings — kanonický enum ratingov (openapi.go:721, migration
// 000009:15 CHECK). Jedna pravda pre handler validáciu aj DB CHECK.
var feedbackRatings = map[string]bool{
	"confirmed": true,
	"incorrect": true,
	"partial":   true,
}

// feedbackRequest — telo POST …/feedback. Presne polia openapi schémy
// (openapi.go:719-726: rating required enum, corrected_root_cause/note voliteľné
// text, evidence voliteľné pole). rating je string (overa proti feedbackRatings),
// evidence json.RawMessage (pre prípadný zápis zachovaný ako surové bajty).
type feedbackRequest struct {
	Rating             string          `json:"rating"`
	CorrectedRootCause string          `json:"corrected_root_cause"`
	Note               string          `json:"note"`
	Evidence           json.RawMessage `json:"evidence"`
}

// invalidInvestigationID — trieda chyby pre prázdne {id} (chi {id} segment).
// Rovnaký štýl ako invalidProblemID/invalidInvestigationID (actions.go:158) —
// identita chybovej triedy je kontrakt.
const invalidInvestigationFeedbackID = "invalid investigation id"

// feedbackInternalContext — jednotný „what" kontext pre writeInternalError tohto
// balíka (sonar go:S1192: duplicitný literál "investigation feedback" ×3 na
// riadkoch 168/173/248). Rovnaký dôvod ako ostatné package konštanty — evita
// duplicitné literály, nie domainová hodnota.
const feedbackInternalContext = "investigation feedback"

// feedbackBodyHint — ukážkové správne telo pre fieldError.Hint (sonar go:S1192:
// backtick literál ×2 v decodeFeedbackBody:220 aj writeFeedbackError:241). Jedna
// pravda pre 400 (malformed telo) aj 422 (validation bez poľa) vetvu.
const feedbackBodyHint = `{"rating": "confirmed", "corrected_root_cause": "", "note": "", "evidence": []}`

// handleInvestigationFeedback — POST /api/v1/investigations/{id}/feedback
// (editor+, idempotency-wrapped cez protectMutating, frozen-spec D2).
//
// 200 a NIE 201: mutuje sa pamäť služby (E-08 feedback k už existujúcej
// investigácii), nevytvára sa podriadený prostriedok s vlastným id (rovnaký
// dôvod ako acknowledge → 200, flowack.go:137 a cancel → 200, actions.go:209).
// Opakovanie je legitímne predĺženie/aktualizácia feedbacku (idempotentné podľa
// cieľového stavu), nie nová entita.
func (s *Server) handleInvestigationFeedback(w http.ResponseWriter, r *http.Request) {
	investigationID := strings.TrimSpace(chi.URLParam(r, "id"))
	if investigationID == "" {
		writeProblem(w, http.StatusBadRequest, invalidInvestigationFeedbackID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "investigation UUIDv7"}})
		return
	}
	req, ok := decodeFeedbackBody(w, r)
	if !ok {
		return
	}
	// rating je povinný enum (openapi required + DB CHECK). Chýbajúci aj
	// neznámy = 422 (well-formed hodnota mimo domény, nie malformed → nie 400).
	rating := strings.TrimSpace(req.Rating)
	if !feedbackRatings[rating] {
		writeProblem(w, http.StatusUnprocessableEntity, "rating invalid",
			"rating is required and must be one of confirmed, incorrect, partial",
			[]fieldError{{Field: "rating", Hint: "enum: confirmed | incorrect | partial"}})
		return
	}
	// Terminál rozhoduje handler cez čítací seam (nie feedback seam): rovnaký
	// stateTerminal ako done-event a cancel, teda jedna pravda o terminále.
	// Samotný gate je vyčlenený do feedbackTerminalGate (funlen soft 50 riadkov
	// — handler po extrakcii obsahuje len validáciu + record, mirror extrakcie
	// NewMetrics v 43248d8).
	if _, ok := s.feedbackTerminalGate(w, r, investigationID); !ok {
		return
	}
	// Zápis feedbacku (E-08). subject z overenej identity (protectMutating už
	// overil rolu; identityFromRequest padne na anonymousSubject pri nil-auth,
	// rovnaká open parita ako idempotency store).
	ferr := s.feedback.Record(r.Context(), FeedbackRequest{
		InvestigationID:    investigationID,
		Subject:            identityFromRequest(r),
		Rating:             rating,
		CorrectedRootCause: strings.TrimSpace(req.CorrectedRootCause),
		Note:               strings.TrimSpace(req.Note),
		Evidence:           feedbackEvidence(req.Evidence),
	})
	if ferr != nil {
		writeFeedbackError(w, ferr)
		return
	}
	// 200 „Feedback zaznamenaný." — prázdne JSON {} (openapi 200 schema {},
	// žiadny podriadený prostriedok s id sa nevracia, _links by bol klam).
	writeJSON(w, http.StatusOK, struct{}{})
}

// feedbackTerminalGate — vyčlenený terminálny gate (funlen: handler len
// validácia + record). Semantika nezmenená oproti inlinu: nil čítací seam
// ⇒ 500, chyba seamu ⇒ 500, neznáma investigácia ⇒ 404 (súťaž-neparalelná
// objednávka zachovaná: 404 pred 409), neteeminálny stav ⇒ 409 (rovnaký
// stateTerminal ako done-event a cancel — jedna pravda o terminále).
// true = priechod, caller pokračuje s Record.
func (s *Server) feedbackTerminalGate(w http.ResponseWriter, r *http.Request, investigationID string) (InvestigationRow, bool) {
	if s.investigations == nil {
		writeInternalError(w, feedbackInternalContext)
		return InvestigationRow{}, false
	}
	row, ok, gerr := s.investigations.GetInvestigation(r.Context(), investigationID)
	if gerr != nil {
		writeInternalError(w, feedbackInternalContext)
		return InvestigationRow{}, false
	}
	if !ok {
		writeProblem(w, http.StatusNotFound, "investigation not found",
			fmt.Sprintf("no investigation with id %q to give feedback on", investigationID), nil)
		return InvestigationRow{}, false
	}
	if !stateTerminal[row.State] {
		writeProblem(w, http.StatusConflict, "investigation not terminal",
			fmt.Sprintf("investigation %q is in state %q; feedback is accepted only after a terminal state (reported, failed, canceled)",
				investigationID, row.State),
			[]fieldError{{Field: "state", Hint: "feedback requires terminal state reported|failed|canceled, current: " + row.State}})
		return InvestigationRow{}, false
	}
	return row, true
}

// feedbackEvidence — evidence pole na surové JSON bajty pre jsonb stĺpec. Prázdne
// (nezadané pole) = nil (DB default '{}'), inak ponechané bajty telá.
func feedbackEvidence(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// decodeFeedbackBody — telo + syntaktická validácia pred volaním core. Neznáme
// polia sa ODMIETAJU (decodeOptionalJSON: DisallowUnknownFields) — tiché
// prehliadnutie preklepu by znamenalo, že klient verí, že nastavil hodnotu, ktorá
// sa ignoruje. Rozsah ratingu overí až handler (422, je to jeho kontrakt); tu
// padáme skôr len na nePARSOVATEĽNÝ tvar (400, rovnaký režim ako problemack.go:284).
func decodeFeedbackBody(w http.ResponseWriter, r *http.Request) (feedbackRequest, bool) {
	var req feedbackRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: feedbackBodyHint}})
		return req, false
	}
	return req, true
}

// writeFeedbackError — mapovanie FeedbackError na HTTP (frozen-spec D2,
// openapi.go:729-743). Identita sedí v Kind (api-lokálny typ, nie core sentinel),
// nie v texte — rovnaký dôvod ako writeProblemAckError/writeCancelError.
func writeFeedbackError(w http.ResponseWriter, ferr *FeedbackError) {
	switch ferr.Kind {
	case FeedbackErrNotFound:
		writeProblem(w, http.StatusNotFound, "investigation not found",
			"no investigation to give feedback on; it may never have existed", nil)
	case FeedbackErrNotClosed:
		writeProblem(w, http.StatusConflict, "investigation not terminal",
			fmt.Sprintf("investigation is in state %q; feedback is accepted only in a terminal state", ferr.State),
			[]fieldError{{Field: "state", Hint: "feedback requires terminal state reported|failed|canceled, current: " + ferr.State}})
	case FeedbackErrValidation:
		if ferr.Field == "" {
			writeProblem(w, http.StatusBadRequest, "invalid body", ferr.Detail,
				[]fieldError{{Field: "body", Hint: feedbackBodyHint}})
			return
		}
		writeProblem(w, http.StatusUnprocessableEntity, "rating invalid",
			"rating is required and must be one of confirmed, incorrect, partial",
			[]fieldError{{Field: ferr.Field, Hint: ferr.Hint}})
	case FeedbackErrInternal:
		writeInternalError(w, feedbackInternalContext)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
