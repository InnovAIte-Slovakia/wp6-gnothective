// POST /api/v1/problems/{id}/acknowledge + DELETE /api/v1/acknowledgements/{id} —
// operátorské utlmenie problému (E-10 FlowAcknowledgement, TTL serverom) a jeho
// predčasné zrušenie (re-arm) (requirement frozen-spec S3
// §4.5 — vrstva 2, rola editor+).
//
// Vrstenie (§4.5): api NESMIE importovať store ani core. Mutovací seam
// ProblemAckControl je preto deklarovaný TU (konzument) s vlastnou, api-lokálnou
// chybovou slovnej zásobou (AckError) — implementáciu aj mapovanie doménových
// chýb nasadí kompozičný koreň cmd/gnothective adaptérom (S7). Rovnaký režim ako
// FlowAckControl/MuteRuleControl/InvestigationActions: api drží kontraktnú mapu
// HTTP statusov, jazyk chýb core jazyka ostáva mimo balíka.
//
// Kontrakt (frozen-spec D2, openapi.go:767-825):
//   - acknowledge: 200 {id, kind, target, ttl_hours, note?, expires_at};
//     problem-not-found 404; malformed body 400; TTL > 168 aj TTL < 1 → 422
//     (well-formed hodnota mimo rozsah, openapi.go:1287); muted-problem 409;
//     internal 500. Opakovanie acku na aktívnom probléme NIE je 409 — je to
//     legitímne predĺženie TTL (flow-ack precedent, openapi.go:545) → 200.
//   - delete (re-arm): 200 (openapi deklaruje 200 s telom, nie 204 — GET na
//     jednotlivý ack neexistuje); ack-not-found 404; ack už
//     neaktívny/expirovaný 409; internal 500. Zmluva NEmá Idempotency-Key
//     parameter (openapi.go:808-810) — route ide cez protectMutating rovnako
//     ako mute-rule DELETE (server.go:305), idempotency middleware ostáva inertný
//     (klient kľúč neposiela, frozen-spec: NO idempotency wrap).
//
// TTL je SERVEROM VYNÚTENÁ hodnota (UC-11): klient nemôže utíšiť problém
// navždy. kind je VOLITEĽNÝ (FlowAcknowledgement schema, openapi.go:1545-1553,
// nemá `required`) — prázdny kind sa normuje na "problem". ttl_hours *int: rozdiel
// „neprítomné" a „0" je rozdiel medzi defaultou (24) a validačnou chybou (422).
//
// D2 poznámka (overené v S3): FlowAcknowledgement `kind` je voľný reťazec BEZ
// enumu (openapi.go:1549) — enum nie je na flow-only hodnoty zamknutý, preto
// problem-ack kind = "problem" nekonfliktuje so schémou (nie je BLOCKED).
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// ackErrorAs — zosúladí core `error` (ProblemAckControl signature vracia error,
// nie *AckError) na api-lokálnu *AckError. Nezhoda = internal (500, detail
// skrytý, fail-closed): adapter S7 môže vrátiť zabalenú chybu, ale handler musí
// dostať kontraktnú mapu statusov. errors.As, nie porovnanie textu (flowack.go:255).
func ackErrorAs(err error) *AckError {
	var ae *AckError
	if errors.As(err, &ae) {
		return ae
	}
	return NewAckInternal()
}

// ackKindProblem — kanonická hodnota `kind` pre problem-ack (FlowAcknowledgement
// schema nemá enum, openapi.go:1549; frozen-spec D2). Prázdny kind z tela sa
// normuje na túto hodnotu.
const ackKindProblem = "problem"

// invalidAckID — trieda chyby pre prázdne {id} na DELETE /acknowledgements/{id}
// (chi {id} segment). Rovnaký štýl ako invalidProblemID (actions.go:158) a
// „invalid id" (muterules.go:235) — identita chybovej triedy je kontrakt.
const invalidAckID = "invalid acknowledgement id"

// ProblemAckControl — mutovací seam pre POST acknowledge + DELETE re-arm
// (requirement S3, frozen-spec). Deklarovaný konzumentom (api); adaptér v cmd/gnothective
// do neho obalí core ack službu + E-10 perzistenciu + mapovanie doménových chýb
// (S7). Návratové chyby sú api-lokálne (AckError), nie core sentinely — api tým
// nepozná jazyk chýb balíka (§4.5, rovnaký režim ako InvestigationActions).
type ProblemAckControl interface {
	// Acknowledge — utlmi problém na TTL. Úspech = (AckOutcome, nil): vzniknutý
	// ack (200). Chyba = *AckError: problém neexistuje (404), TTL mimo rozsah
	// (422), problém je trvalo utlmený mute-pravidlom (409), chyba perzistencie
	// (500). Opakovanie na aktívnom probléme NIE je chyba — predlžuje TTL (200).
	Acknowledge(ctx context.Context, problemID, kind, note string, ttlHours int) (AckOutcome, error)
	// Unacknowledge — predčasne zruš ack (re-arm). Úspech = (AckOutcome, nil)
	// (200). Chyba = *AckError: ack neexistuje (404), ack už je neaktívny/
	// expirovaný (409), chyba perzistencie (500).
	Unacknowledge(ctx context.Context, ackID string) (AckOutcome, error)
	// DefaultTTLHours / MaxTTLHours — TTL hranice, ktoré server musí poznať, aby
	// klientovi napísal správny hint (rovnaká úloha ako FlowAckControl, flowack.go:66).
	DefaultTTLHours() int
	MaxTTLHours() int
}

// WithProblemAckControl — nasadí ProblemAckControl seam a ZAREGISTRUJE
// POST /api/v1/problems/{id}/acknowledge + DELETE /api/v1/acknowledgements/{id}
// (requirement S3). Bez nasadenia sa mutačné route NEREGISTRUJÚ (404, seam-kultúra
// server.go:259 — rovnaká ako idem/metrics/flows): endpoint, ktorý by len
// predierkoval neprítomnú schopnosť, by klamal operátora.
func WithProblemAckControl(ctl ProblemAckControl) ServerOption {
	return func(s *Server) { s.problemAckCtl = ctl }
}

// problemAckRequest — telo POST …/acknowledge. Presne polia FlowAcknowledgement
// schémy (openapi.go:1545-1553: kind, ttl_hours, note) — žiadne ďalšie, lebo
// decodeOptionalJSON odmieta neznáme polia (DisallowUnknownFields). ttl_hours
// je *int: rozdiel „neprítomné" a „0" je rozdiel medzi defaultou (24) a
// validačnou chybou (422, frozen-spec S3).
type problemAckRequest struct {
	Kind     string `json:"kind"`
	TTLHours *int   `json:"ttl_hours"`
	Note     string `json:"note"`
}

// AckOutcome — kanonický výsledok úspešného ack/re-arm (handler ho mapuje na
// 200 telo). Tvarovo zrkadlí ackDTO (readapi.go:818) a doménový FlowAckRecord:
// AckID vlastného acku, Kind ("problem"), Target = ID utlmeného problému.
type AckOutcome struct {
	AckID     string
	Kind      string
	Target    string
	TTLHours  int
	Note      string
	ExpiresAt time.Time
	AckedAt   time.Time
}

// AckErrorKind — druh zlyhania ProblemAckControl (discriminator, S2 štýl ako
// TriggerErrorKind/CancelErrorKind).
type AckErrorKind int

const (
	// AckErrProblemNotFound — problém so zadaným ID neexistuje (→ 404).
	AckErrProblemNotFound AckErrorKind = iota
	// AckErrValidation — neplatné telo (malformed JSON, → 400). Iné validácie
	// (TTL, kind) sem nepatria: TTL riešia AckErrTTL* (422), kind je voliteľný.
	AckErrValidation
	// AckErrTTLTooLong — TTL nad serverom vynútené maximum (→ 422, openapi.go:1287).
	AckErrTTLTooLong
	// AckErrTTLNonPositive — TTL < 1 (→ 422, frozen-spec S3: well-formed hodnota
	// mimo rozsah; rozdiel oproti flowack.go, kde ≤0 = 400 — problem-ack drží 422).
	AckErrTTLNonPositive
	// AckErrConflict — konflikt so stavom: problém je trvalo utlmený mute-pravidlom
	// (→ 409, openapi Conflict „Konflikt so stavom prostriedku"). Opakovanie acku
	// na aktívnom probléme sem NEPATRÍ — to je 200 s predĺžením TTL (flow-ack precedent).
	AckErrConflict
	// AckErrInternal — chyba perzistencie/seamu, detail sa neodhaľuje (→ 500).
	AckErrInternal
	// AckErrAckNotFound — ack so zadaným ID neexistuje (DELETE, → 404).
	AckErrAckNotFound
	// AckErrAckInactive — DELETE na už-neaktívny/expirovaný ack (→ 409).
	AckErrAckInactive
)

// AckError — api-lokálny nosič zlyhania ProblemAckControl (jedna slovná zásoba
// pre handler aj cmd adaptér). Detail/TTL/MaxTTL platia len pre príslušné Kind.
type AckError struct {
	Kind   AckErrorKind
	Detail string // AckErrValidation: detail malformed tela
	TTL    int    // AckErrTTL*: supplied ttl_hours
	MaxTTL int    // AckErrTTLTooLong: serverové maximum pre hint
}

// NewAckProblemNotFound — constructor pre 404 (problém neexistuje).
func NewAckProblemNotFound(problemID string) *AckError {
	return &AckError{Kind: AckErrProblemNotFound, Detail: problemID}
}

// NewAckValidation — constructor pre 400 (malformed body).
func NewAckValidation(detail string) *AckError {
	return &AckError{Kind: AckErrValidation, Detail: detail}
}

// NewAckTTLTooLong — constructor pre 422 (TTL nad maximum).
func NewAckTTLTooLong(ttl, maxTTL int) *AckError {
	return &AckError{Kind: AckErrTTLTooLong, TTL: ttl, MaxTTL: maxTTL}
}

// NewAckTTLNonPositive — constructor pre 422 (TTL < 1).
func NewAckTTLNonPositive(ttl int) *AckError { return &AckError{Kind: AckErrTTLNonPositive, TTL: ttl} }

// NewAckConflict — constructor pre 409 (problém trvalo utlmený mute-pravidlom).
func NewAckConflict() *AckError { return &AckError{Kind: AckErrConflict} }

// NewAckInternal — constructor pre 500 (chyba perzistencie, detail skrytý).
func NewAckInternal() *AckError { return &AckError{Kind: AckErrInternal} }

// NewAckNotFound — constructor pre 404 (ack neexistuje, DELETE).
func NewAckNotFound(ackID string) *AckError { return &AckError{Kind: AckErrAckNotFound, Detail: ackID} }

// NewAckInactive — constructor pre 409 (ack už neaktívny, DELETE).
func NewAckInactive(ackID string) *AckError { return &AckError{Kind: AckErrAckInactive, Detail: ackID} }

// Error — *AckError implementuje error (ProblemAckControl vracia error, nie
// *AckError; handler mapuje podľa Kind cez errors.As, nie podľa textu). Rečový
// text je len pre logging priamej chyby, nie pre HTTP mapping.
func (e *AckError) Error() string {
	return fmt.Sprintf("problem-ack %d: %s", e.Kind, e.Detail)
}

// problemAckDTO — ack stav vo formáte API (odpoveď POST acknowledge aj DELETE
// re-arm). Bez _links: GET na jednotlivý ack neexistuje (DELETE je vrstva 2,
// openapi.go:802); odkazovať na neregistrovanú cestu by bol klam (ackDTO
// precedent, readapi.go:816). created_by sa nevyžaruje: seam ho nepozná
// (requirement auth, nie je v ProblemAckControl signature ani FlowAcknowledgement schéme).
type problemAckDTO struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Target    string `json:"target"`
	TTLHours  int    `json:"ttl_hours"`
	Note      string `json:"note,omitempty"`
	ExpiresAt string `json:"expires_at"`
}

// toProblemAckDTO — doménový výsledok → DTO. Čas RFC 3339 UTC (flows.go:209);
// nulový ExpiresAt (re-arm) = pole vynechané (omitempty), „ack už neplatí".
func toProblemAckDTO(o AckOutcome) problemAckDTO {
	return problemAckDTO{
		ID: o.AckID, Kind: o.Kind, Target: o.Target, TTLHours: o.TTLHours,
		Note: o.Note, ExpiresAt: rfc3339UTC(o.ExpiresAt),
	}
}

// handleProblemAcknowledge — POST /api/v1/problems/{id}/acknowledge (editor+,
// idempotency-wrapped cez protectMutating, frozen-spec S3).
//
// 200 a NIE 201: mutuje sa stav existujúceho problému (utlmenie), nevytvára sa
// podriadený prostriedok s vlastným id (rovnaký dôvod ako flow acknowledge → 200,
// flowack.go:137). Opakovanie je legitímne predĺženie TTL (idempotentné podľa
// cieľového stavu), nie 409 (flow-ack precedent, openapi.go:545).
func (s *Server) handleProblemAcknowledge(w http.ResponseWriter, r *http.Request) {
	problemID := strings.TrimSpace(chi.URLParam(r, "id"))
	if problemID == "" {
		writeProblem(w, http.StatusBadRequest, invalidProblemID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "problem UUIDv7"}})
		return
	}
	req, ok := decodeProblemAckBody(w, r)
	if !ok {
		return
	}
	ctl := s.problemAckCtl
	ttlHours := req.TTLHours
	if ttlHours == nil {
		// Klient si nevyžiadal konkrétny TTL → normovaná defaulta (UC-11)
		// explicitná nula ostáva validačná chyba (422), nie defaulta.
		def := ctl.DefaultTTLHours()
		ttlHours = &def
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = ackKindProblem // FlowAcknowledgement nemá required (openapi.go:1545)
	}

	out, aerr := ctl.Acknowledge(r.Context(), problemID, kind, strings.TrimSpace(req.Note), *ttlHours)
	if aerr != nil {
		writeProblemAckError(w, ackErrorAs(aerr))
		return
	}
	writeJSON(w, http.StatusOK, toProblemAckDTO(out))
}

// handleAcknowledgeDelete — DELETE /api/v1/acknowledgements/{id} (editor+,
// frozen-spec S3). Prerušenie acku = re-arm (paralela k flow rearm)
// 200 s telom (openapi deklaruje 200, nie 204 — GET na jednotlivý ack neexistuje,
// vyžarovanie _links by bol klam). 404 ak ack neexistuje, 409 ak už je neaktívny.
func (s *Server) handleAcknowledgeDelete(w http.ResponseWriter, r *http.Request) {
	ackID := strings.TrimSpace(chi.URLParam(r, "id"))
	if ackID == "" {
		writeProblem(w, http.StatusBadRequest, invalidAckID, "id must not be empty",
			[]fieldError{{Field: "id", Hint: "acknowledgement UUIDv7"}})
		return
	}
	ctl := s.problemAckCtl
	out, aerr := ctl.Unacknowledge(r.Context(), ackID)
	if aerr != nil {
		writeAckDeleteError(w, ackErrorAs(aerr), ackID)
		return
	}
	writeJSON(w, http.StatusOK, toProblemAckDTO(out))
}

// decodeProblemAckBody — telo + syntaktická validácia pred volaním core. Telo je
// VOLITEĽNÉ (prázdne = defaulty: ttl 24, kind "problem"). Neznáme polia sa
// ODMIETAJU (decodeOptionalJSON: DisallowUnknownFields) — tiché prehliadnutie
// preklepu by znamenalo, že klient verí, že nastavil hodnotu, ktorá sa ignoruje.
// Rozsah TTL overí AŽ core (422, je to jeho kontrakt, nie dôvera voči vrstve) —
// tu padáme skôr len na nePARSOVATEĽNÝ tvar (400, rovnaký režim ako flowack.go:205).
func decodeProblemAckBody(w http.ResponseWriter, r *http.Request) (problemAckRequest, bool) {
	var req problemAckRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: `empty body or {"kind": "problem", "ttl_hours": 24, "note": "..."}`}})
		return req, false
	}
	return req, true
}

// writeProblemAckError — mapovanie AckError na HTTP pre POST acknowledge
// (frozen-spec S3, openapi.go:785-799). errors.Is disciplína tu nie je potrebná:
// identita sedí v Kind (api-lokálny typ, nie core sentinel), nie v texte.
func writeProblemAckError(w http.ResponseWriter, aerr *AckError) {
	switch aerr.Kind {
	case AckErrProblemNotFound:
		writeProblem(w, http.StatusNotFound, "problem not found",
			fmt.Sprintf("no problem with id %q to acknowledge", aerr.Detail), nil)
	case AckErrValidation:
		writeProblem(w, http.StatusBadRequest, "invalid body", aerr.Detail,
			[]fieldError{{Field: "body", Hint: `{"kind": "problem", "ttl_hours": 24, "note": "..."}`}})
	case AckErrTTLTooLong:
		writeProblem(w, http.StatusUnprocessableEntity, "ttl too long",
			fmt.Sprintf("ttl_hours %d exceeds the server-enforced maximum", aerr.TTL),
			[]fieldError{{Field: "ttl_hours", Hint: fmt.Sprintf("max %d h (GNOT_ACK_TTL_MAX)", aerr.MaxTTL)}})
	case AckErrTTLNonPositive:
		writeProblem(w, http.StatusUnprocessableEntity, "ttl invalid",
			fmt.Sprintf("ttl_hours %d must be at least 1 hour", aerr.TTL),
			[]fieldError{{Field: "ttl_hours", Hint: "integer hours in 1..max (omit the field for the server default 24 h)"}})
	case AckErrConflict:
		writeProblem(w, http.StatusConflict, "problem muted",
			"problem is permanently muted by a mute-rule; unmute it or wait for the mute window to expire before acknowledging",
			[]fieldError{{Field: "problem", Hint: "problem is muted — acknowledge conflicts with the active mute-rule"}})
	case AckErrInternal:
		writeInternalError(w, "problem acknowledge")
	}
}

// writeAckDeleteError — mapovanie AckError na HTTP pre DELETE re-arm
// (frozen-spec S3, openapi.go:811-823).
func writeAckDeleteError(w http.ResponseWriter, aerr *AckError, ackID string) {
	switch aerr.Kind {
	case AckErrAckNotFound:
		writeProblem(w, http.StatusNotFound, "acknowledgement not found",
			fmt.Sprintf("no acknowledgement with id %q", aerr.Detail),
			[]fieldError{{Field: "id", Hint: "existing acknowledgement UUIDv7"}})
	case AckErrAckInactive:
		writeProblem(w, http.StatusConflict, "acknowledgement inactive",
			fmt.Sprintf("acknowledgement %q is already inactive or expired; nothing to re-arm", ackID),
			[]fieldError{{Field: "id", Hint: "acknowledgement already inactive"}})
	case AckErrInternal:
		writeInternalError(w, "acknowledgement delete")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
