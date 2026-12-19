// POST /api/v1/problems/{id}/investigate + POST /api/v1/investigations/{id}/cancel —
// operátorské spustenie a zrušenie investigácie (requirement
// frozen-spec S2, §4.5 — vrstva 2, rola editor+).
//
// Vrstenie (§4.5): api NESMIE importovať store ani core. Oba mutovacie
// seam-y (TriggerInvestigation / CancelInvestigation) sú preto deklarované TU
// (konzument) s vlastnou, api-lokálnou chybovou slovnej zásobou (TriggerError /
// CancelError) — implementáciu aj mapovanie core chýb (investigate.ErrNotFound,
// ErrTerminalState, triage anti-redundancy Decision) nasadí kompozičný koreň
// cmd/gnothective adaptérom (S7). Rovnaký režim ako FlowAckControl/MuteRuleControl:
// api drží kontraktnú mapu HTTP statusov, core jazyk chýb ostáva mimo balíka.
//
// Kontrakt (frozen-spec D1/D3, openapi.go:715-766):
//   - investigate: 200 {id, state, _links:{self, stream}}; problem-not-found 404;
//     muted 409 (hint); anti-redundancy 429 + Retry-After + link na bežiacu
//     investigáciu; iná chyba perzistencie 500 (writeInternalError).
//   - cancel: 200 {id, state, finished_at?}; not-found 404; iný terminál 409
//     (hint „already in terminal state"); chyba perzistencie 500.
//   - obe route sú mutujúce (editor+), idempotentné (Idempotency-Key voliteľný) a
//     gateované seamom: bez nasadenia InvestigationActions sa route NEREGISTRUJÚ
//     (404, rovnaká seam-kultúra ako /metrics, flows.go).
package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// InvestigationActions — mutovací seam pre operátorské spustenie a zrušenie
// investigácie (requirement, frozen-spec S2). Deklarovaný konzumentom (api); adaptér
// v cmd/gnothective do neho obalí core Manager.Trigger/Cancel + anti-redundancy
// gate (S7). Návratové chyby sú api-lokálne (TriggerError/CancelError), nie core
// sentinely — api tým nepozná jazyk chýb balíka investigate (§4.5).
type InvestigationActions interface {
	// TriggerInvestigation — spusti investigáciu problému. Úspech = (Outcome, nil):
	// InvestigationID + stav novovytvorenej investigácie. Chyba = (*TriggerError):
	// problém neexistuje (404), problém je utíšený (409), ekvivalent už beží
	// (429 + Retry-After + link), alebo chyba perzistencie (500).
	TriggerInvestigation(ctx context.Context, problemID string) (TriggerOutcome, *TriggerError)
	// CancelInvestigation — operátorsky zruš bežiacu investigáciu. Úspech =
	// (Outcome, nil) so stavom canceled + FinishedAt. Chyba = (*CancelError):
	// investigácia neexistuje (404), už je v inom terminálnom stave (409), alebo
	// chyba perzistencie (500). Už-zrušená nie je chyba (idempotentné, 200).
	CancelInvestigation(ctx context.Context, investigationID string) (CancelOutcome, *CancelError)
}

// WithInvestigationActions — nasadí InvestigationActions seam a ZAREGISTRUJE
// POST /api/v1/problems/{id}/investigate + POST /api/v1/investigations/{id}/cancel
// (requirement S2). Bez nasadenia sa mutačné route NEREGISTRUJÚ (404, seam-kultúra
// server.go:259 — rovnaká ako idem/metrics/flows): endpoint, ktorý by len
// predierkoval neprítomnú schopnosť, by klamal operátora.
func WithInvestigationActions(a InvestigationActions) ServerOption {
	return func(s *Server) { s.investigationActions = a }
}

// TriggerOutcome — kanonický výsledok úspešného spustenia (handler ho mapuje na
// 200 telo). State je kanonický lowercase stav (investigate.State reťazec, S7
// adaptér ho prepíše na string); Started = true keď politika investigáciu práve
// vytvorila (new→queued), nie keď len číta existujúcu.
type TriggerOutcome struct {
	InvestigationID string
	State           string
	Started         bool
}

// TriggerErrorKind — druh zlyhania TriggerInvestigation (discriminator).
type TriggerErrorKind int

const (
	// TriggerErrProblemNotFound — problém so zadaným ID neexistuje (→ 404).
	TriggerErrProblemNotFound TriggerErrorKind = iota
	// TriggerErrProblemMuted — problém je utíšený, investigácia sa neodôvodňuje (→ 409).
	TriggerErrProblemMuted
	// TriggerErrAntiRedundancy — ekvivalent už beží (alebo 12 h okno F-208 ešte
	// nevypršalo); InvestigationID + RetryAfter nesú link-to-running a čakaciu
	// dobu (→ 429 + Retry-After + link, frozen-spec D3).
	TriggerErrAntiRedundancy
	// TriggerErrInternal — chyba perzistencie/seamu, detail sa neodhaľuje (→ 500).
	TriggerErrInternal
)

// TriggerError — api-lokálny nosič zlyhania spustenia (jedna slovná zásoba pre
// handler aj cmd adaptér). InvestigationID a RetryAfter platia IBA pre
// Kind == TriggerErrAntiRedundancy; pre ostatné Kind zostávajú prázdne.
type TriggerError struct {
	Kind            TriggerErrorKind
	InvestigationID string
	RetryAfter      time.Duration
}

// NewTriggerProblemNotFound — constructor pre 404 (problém neexistuje).
func NewTriggerProblemNotFound() *TriggerError { return &TriggerError{Kind: TriggerErrProblemNotFound} }

// NewTriggerProblemMuted — constructor pre 409 (problém je utíšený).
func NewTriggerProblemMuted() *TriggerError { return &TriggerError{Kind: TriggerErrProblemMuted} }

// NewTriggerAntiRedundancy — constructor pre 429: nesie ID bežiacej investigácie
// (link-to-running) + RetryAfter (zvyšok 12 h okna z antiredundancy.go
// retryAfterFor, S7 adaptér).
func NewTriggerAntiRedundancy(investigationID string, retryAfter time.Duration) *TriggerError {
	return &TriggerError{Kind: TriggerErrAntiRedundancy, InvestigationID: investigationID, RetryAfter: retryAfter}
}

// NewTriggerInternal — constructor pre 500 (chyba perzistencie, detail skrytý).
func NewTriggerInternal() *TriggerError { return &TriggerError{Kind: TriggerErrInternal} }

// CancelOutcome — kanonický výsledok úspešného zrušenia (handler ho mapuje na
// 200 telo). State = canceled; FinishedAt nastavené (canceled je terminálny,
// S1 Manager.Cancel). Pre idempotentné už-zrušené vracia adaptér ten istý riadok
// (FinishedAt z pôvodného zrušenia).
type CancelOutcome struct {
	InvestigationID string
	State           string
	FinishedAt      *time.Time
}

// CancelErrorKind — druh zlyhania CancelInvestigation (discriminator).
type CancelErrorKind int

const (
	// CancelErrNotFound — investigácia so zadaným ID neexistuje (→ 404).
	CancelErrNotFound CancelErrorKind = iota
	// CancelErrTerminal — investigácia je už v inom terminálnom stave {reported,
	// failed} (→ 409); State nesie aktuálny terminálny stav pre hint.
	CancelErrTerminal
	// CancelErrorInternal — chyba perzistencie/seamu (→ 500).
	CancelErrorInternal
)

// CancelError — api-lokálny nosič zlyhania zrušenia. State platí IBA pre
// Kind == CancelErrTerminal (aktuálny terminálny stav).
type CancelError struct {
	Kind  CancelErrorKind
	State string
}

// NewCancelNotFound — constructor pre 404 (investigácia neexistuje).
func NewCancelNotFound() *CancelError { return &CancelError{Kind: CancelErrNotFound} }

// NewCancelTerminal — constructor pre 409 (už v terminálnom stave, napr. reported).
func NewCancelTerminal(state string) *CancelError {
	return &CancelError{Kind: CancelErrTerminal, State: state}
}

// NewCancelInternal — constructor pre 500 (chyba perzistencie, detail skrytý).
func NewCancelInternal() *CancelError { return &CancelError{Kind: CancelErrorInternal} }

// invalidProblemID / invalidInvestigationID — trieda chyby pre prázdne {id}
// (chi {id} segment; defenzíva proti prázdnej norme). Rovnaký štýl ako
// „invalid id" v muterules.go:235 — identita chybovej triedy je kontrakt.
const (
	invalidProblemID       = "invalid problem id"
	invalidInvestigationID = "invalid investigation id"
)

// antiredundancyRetryAfterMin — minimálna kladná hodnota Retry-After (sekundy),
// keď anti-redundancy gate vráti nekladný zostatok (frozen-spec D3: Retry-After
// musí byť > 0). Odkaz na retryAfterFor v antiredundancy.go: nula/záporný
// zostatok znamená, že 12 h okno je prázdne ale nedávno uzavreté — 1 sekunda je
// najmenšia platná kladná hodnota, nie falošná čakacia doba (60 s by klamalo).
const antiredundancyRetryAfterMin = 1

// investigateOutcomeDTO — 200 telo POST …/investigate (frozen-spec: {id, state,
// _links:{self, stream}}). _links.self = GET detail investigácie, _links.stream
// = SSE live-tail tej istej investigácie (server.go:264), obe registrované cesty.
type investigateOutcomeDTO struct {
	ID    string                  `json:"id"`
	State string                  `json:"state"`
	Links investigateOutcomeLinks `json:"_links"`
}

type investigateOutcomeLinks struct {
	Self   string `json:"self"`
	Stream string `json:"stream"`
}

// investigateCancelDTO — 200 telo POST …/cancel ({id, state, finished_at?}).
// finished_at sa vynechá keď FinishedAt nil (omitempty); pre canceled je vždy
// nastavené (terminálny stav, S1).
type investigateCancelDTO struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// handleProblemInvestigate — POST /api/v1/problems/{id}/investigate (editor+,
// idempotentné, frozen-spec S2). 200 a nie 201: cieľový stav je „investigácia
// beží" na už existujúcom probléme, nevzniká podriadený prostriedok s vlastným
// id (rovnaký dôvod ako acknowledge/rearm → 200, flowack.go:137).
func (s *Server) handleProblemInvestigate(w http.ResponseWriter, r *http.Request) {
	problemID := strings.TrimSpace(chi.URLParam(r, "id"))
	if problemID == "" {
		writeProblem(w, http.StatusBadRequest, invalidProblemID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "problem UUIDv7"}})
		return
	}
	outcome, terr := s.investigationActions.TriggerInvestigation(r.Context(), problemID)
	if terr != nil {
		if writeTriggerError(w, problemID, terr) {
			return
		}
	}
	writeJSON(w, http.StatusOK, investigateOutcomeDTO{
		ID:    outcome.InvestigationID,
		State: outcome.State,
		Links: investigateOutcomeLinks{
			Self:   investigationSelfLink(outcome.InvestigationID),
			Stream: investigationSelfLink(outcome.InvestigationID) + "/stream",
		},
	})
}

// writeTriggerError — mapovanie TriggerError na HTTP (frozen-spec D3). Vráti true,
// keď chybu spotrebovalo (odpoveď už napísaná); false pre TriggerErrInternal
// (padá na writeInternalError, detail sa neodhaľuje — OpenAPI InternalError).
func writeTriggerError(w http.ResponseWriter, problemID string, terr *TriggerError) bool {
	switch terr.Kind {
	case TriggerErrProblemNotFound:
		writeProblem(w, http.StatusNotFound, "problem not found",
			fmt.Sprintf("no problem with id %q to investigate", problemID), nil)
		return true
	case TriggerErrProblemMuted:
		writeProblem(w, http.StatusConflict, "problem muted",
			"problem is muted; unmute it or wait for the mute window to expire before investigating",
			[]fieldError{{Field: "problem", Hint: "problem is muted — investigate is redundant while muted"}})
		return true
	case TriggerErrAntiRedundancy:
		// D3: Retry-After musí byť kladné celé sekundy. Záporný/nulový zostatok
		// z gate = minimálna 1 s (antiredundancyRetryAfterMin), nie falošná hodnota.
		secs := int(terr.RetryAfter.Seconds())
		if secs < antiredundancyRetryAfterMin {
			secs = antiredundancyRetryAfterMin
		}
		w.Header().Set(retryAfterHeader, strconv.Itoa(secs))
		writeProblem(w, http.StatusTooManyRequests, "investigation in progress",
			fmt.Sprintf("equivalent investigation already running for problem %q; retry after %ds",
				problemID, secs),
			[]fieldError{{Field: "investigation_id",
				Hint: "equivalent investigation already running: " + investigationSelfLink(terr.InvestigationID)}})
		return true
	case TriggerErrInternal:
		writeInternalError(w, "investigation trigger")
		return true
	}
	return false
}

// handleInvestigationCancel — POST /api/v1/investigations/{id}/cancel (editor+,
// idempotentné, frozen-spec D1). 200 pre úspech aj idempotentné už-zrušené
// (seam vracia stav canceled, nie chybu); 404 missing; 409 iný terminál.
func (s *Server) handleInvestigationCancel(w http.ResponseWriter, r *http.Request) {
	investigationID := strings.TrimSpace(chi.URLParam(r, "id"))
	if investigationID == "" {
		writeProblem(w, http.StatusBadRequest, invalidInvestigationID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "investigation UUIDv7"}})
		return
	}
	outcome, cerr := s.investigationActions.CancelInvestigation(r.Context(), investigationID)
	if cerr != nil {
		if writeCancelError(w, investigationID, cerr) {
			return
		}
	}
	dto := investigateCancelDTO{ID: outcome.InvestigationID, State: outcome.State}
	if outcome.FinishedAt != nil {
		dto.FinishedAt = rfc3339UTC(*outcome.FinishedAt)
	}
	writeJSON(w, http.StatusOK, dto)
}

// writeCancelError — mapovanie CancelError na HTTP (frozen-spec D1). Vráti true,
// keď chybu spotrebovalo; false pre CancelErrorInternal (→ writeInternalError).
func writeCancelError(w http.ResponseWriter, investigationID string, cerr *CancelError) bool {
	switch cerr.Kind {
	case CancelErrNotFound:
		writeProblem(w, http.StatusNotFound, "investigation not found",
			fmt.Sprintf("no investigation with id %q to cancel", investigationID), nil)
		return true
	case CancelErrTerminal:
		writeProblem(w, http.StatusConflict, "investigation terminal",
			fmt.Sprintf("investigation %q is already in terminal state %q; nothing to cancel",
				investigationID, cerr.State),
			[]fieldError{{Field: "state", Hint: "investigation already in terminal state " + cerr.State}})
		return true
	case CancelErrorInternal:
		writeInternalError(w, "investigation cancel")
		return true
	}
	return false
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
