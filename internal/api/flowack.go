// POST /api/v1/flows/{name}/acknowledge + POST /api/v1/flows/{name}/rearm —
// manuálne ovládanie FlowAcknowledgementu (requirement
// F-203, „Manuálne ovládanie cez REST API", UC-11).
//
// Vrstvenie (§4.5): api NESMIE importovať triage. Mutovací aj čítací
// pohľad prichádzajú cez seam-y deklarované konzumentom (rovnaký režim ako
// FlowInventory v flows.go, ConcurrencySlider v triage/supervisor.go);
// implementáciu nasadí kompozičný koreň — triage.FlowAck plní obe bez
// adaptéra. Chyby sa mapujú podľa sentinelov v domain: api nesmie importovať
// triage, preto identita chýb sídli v domain, ktoré poznajú obe vrstvy.
//
// Kontrakt dokumentu (§2.7.2)
//   - časy RFC 3339 UTC, chyby RFC 9457 application/problem+json s errors[]
//     a hintami poľa (agent sa opraví sám bez ľudského zásahu)
//   - mutačné endpointy sú IDEMPOTENTNÉ: opakovaný acknowledge predĺži TTL,
//     rearm na aktívnom flowi nie je chyba (cieľový stav je splnený)
//
// TTL je SERVEROM VYNÚTENÁ hodnota (UC-11 „TTL server vynúti (default
// 24, max 168)"): klient nemôže utíšiť flow navždy. Hodnota mimo rozsahu =
// 422, neplatný tvar = 400. UC-11 si v tomto bode protirečí (hlavný tok
// píše „422 ak TTL > 168", alternatíva A1 „400 s hintom max TTL") — držíme
// 422, lebo 422 je správna odpoveď na well-formed hodnotu mimo rozsahu
// (400 je na ne PARSE-ovateľný vstup) a text hintu hranicu menuje explicitne.
//
// MENO FLOWU SA NEOVERUJE PROTI INVENTÁRU (žiadne 404 pre „neznámy flow"):
// inventár je živý read-model procesu a po reštarte je prázdny, zatiaľ čo
// ack stav prežíva v E-10 — 404 by zabránil ovládať mute, ktorý práve platí.
// Platí normalizovaný tvar mena (porovnáva sa tou istou cestou ako všude,
// l1.go normalizeFlowName).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ackBodyLimit — strop tela mutačnej požiadavky. Nota + TTL sú malé údaje;
// limit je ochrana pred tým, aby netrimnuté telo žralo pamäť procesu
// (rovnaká úloha ako orbitMaxBody v ingest/orbit.go).
const ackBodyLimit = 4 << 10 // 4 KiB

// invalidFlowName — názov triedy chyby v RFC 9457 problem odpovedi pre
// neplatné (prázdne/nečitateľné) meno flowu. Rovnaký text nesú tri handlers
// ack/rearm vetvy — identita chybovej triedy je pre klienta kontrakt, nie
// voľba formulácie (sonar S1192, #89).
const invalidFlowName = "invalid flow name"

// FlowAckReader — čítací seam na ack stav (zlučuje sa do GET /api/v1/flows).
// Implementuje ho triage.FlowAck (ListFlowAcks/FlowAckByName).
type FlowAckReader interface {
	ListFlowAcks() []domain.FlowAckRecord
	FlowAckByName(name string) (domain.FlowAckRecord, bool)
}

// FlowAckControl — mutovací seam (POST acknowledge/rearm) + TTL hranice,
// ktoré server musí poznať, aby klientovi napísal správny hint.
type FlowAckControl interface {
	Acknowledge(ctx context.Context, flow string, ttlHours int, note, createdBy string) (domain.FlowAckRecord, error)
	Rearm(ctx context.Context, flow, createdBy string) (domain.FlowAckRecord, error)
	DefaultTTLHours() int
	TTLMaxHours() int
}

// WithFlowAcks — nasadí ack stav do GET /api/v1/flows a ZAREGISTRUJE
// POST acknowledge/rearm (requirement). Bez nasadenia sa route NEREGISTRUJE
// (404, rovnaká kultúra ako /metrics a FlowInventory): endpoint, ktorý by
// len predierkoval prázdny stav, by klamal obsluhujúceho operátora.
func WithFlowAcks(reader FlowAckReader, control FlowAckControl) ServerOption {
	return func(s *Server) {
		s.flowAcks = reader
		s.flowAckCtl = control
	}
}

// acknowledgeRequest — telo POST …/acknowledge. ttl_hours je *int: rozdiel
// medzi „neprítomné" a „0" je rozdiel medzi defaultou a validačnou chybou.
type acknowledgeRequest struct {
	TTLHours  *int   `json:"ttl_hours"`
	Note      string `json:"note"`
	CreatedBy string `json:"created_by"`
}

// flowAckDTO — ack stav vo formáte API (časť profilu flowu aj odpoveď POST).
type flowAckDTO struct {
	Flow             string   `json:"flow"`
	State            string   `json:"state"`
	Muted            bool     `json:"muted"`
	TTLHours         int      `json:"ttl_hours"`
	ExpiresAt        string   `json:"expires_at,omitempty"`
	AckedAt          string   `json:"acked_at,omitempty"`
	Note             string   `json:"note,omitempty"`
	CreatedBy        string   `json:"created_by,omitempty"`
	LastRecheck      string   `json:"last_recheck,omitempty"`
	LastReason       string   `json:"last_reason,omitempty"`
	EventsWhileMuted int64    `json:"events_while_muted"`
	Links            selfLink `json:"_links"`
}

// toFlowAckDTO — doménový záznam → DTO. `_links.self` ukazuje na profil
// flowu: ten existuje a ack stav v ňom je; vlastná GET cesta na ack
// prostriedok tu nie je a odkazovať na neregnistrovanú routu by bol klam.
func toFlowAckDTO(r domain.FlowAckRecord) flowAckDTO {
	return flowAckDTO{
		Flow:      r.Flow,
		State:     string(r.State),
		Muted:     r.State == domain.FlowAckNoise,
		TTLHours:  r.TTLHours,
		ExpiresAt: rfc3339UTC(r.ExpiresAt),
		AckedAt:   rfc3339UTC(r.AckedAt),
		Note:      r.Note,
		CreatedBy: r.CreatedBy,
		// LastRecheck: nulový čas sa nevynechá ticho — "" => pole chýba,
		// čo znamená „mut ešte nebol re-validovaný" (nie „neplatný čas").
		LastRecheck:      rfc3339UTC(r.LastRecheck),
		LastReason:       r.LastReason,
		EventsWhileMuted: r.EventsWhileMuted,
		Links:            selfLink{Self: flowSelfLink(r.Flow)},
	}
}

// handleFlowAcknowledge — POST /api/v1/flows/{name}/acknowledge.
//
// 200 a NIE 201: mutuje sa stav existujúceho flowu, nevytvára sa podriadený
// prostriedok; opakovanie je legitímne predĺženie TTL (idempotentné podľa
// cieľového stavu).
func (s *Server) handleFlowAcknowledge(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if name == "" {
		writeProblem(w, http.StatusBadRequest, invalidFlowName, "name must not be empty",
			[]fieldError{{Field: "name", Hint: "canonical flow name, e.g. tempo_sydafa_generator_test"}})
		return
	}

	req, ok := decodeAcknowledgeBody(w, r)
	if !ok {
		return
	}
	ctl := s.flowAckCtl
	ttlHours := req.TTLHours
	if ttlHours == nil {
		// Klient si nevyžiadal konkrétny TTL → normovaná defaulta
		// UC-11); explicitná nula ostáva chyba, nie defaulta.
		def := ctl.DefaultTTLHours()
		ttlHours = &def
	}
	createdBy := strings.TrimSpace(req.CreatedBy)
	if createdBy == "" {
		// Auth je requirement: identitu nemožno overiť, preto sa netvári ako
		// overená — konštantný znak hovorí, že záznam prišiel z API bez
		// autentifikácie (audit E-14 to neskôr rozlíši).
		createdBy = "unauthenticated-api"
	}

	rec, err := ctl.Acknowledge(r.Context(), name, *ttlHours, strings.TrimSpace(req.Note), createdBy)
	if err != nil {
		writeAckError(w, err, name, *ttlHours, ctl.TTLMaxHours())
		return
	}
	writeJSON(w, http.StatusOK, toFlowAckDTO(rec))
}

// handleFlowRearm — POST /api/v1/flows/{name}/rearm.
// Idempotentné: aktívny flow vracia aktívny stav (nie 409 — cieľ je splnený,
// nie v konflikte).
func (s *Server) handleFlowRearm(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if name == "" {
		writeProblem(w, http.StatusBadRequest, invalidFlowName, "name must not be empty",
			[]fieldError{{Field: "name", Hint: "canonical flow name"}})
		return
	}
	var req struct {
		CreatedBy string `json:"created_by"`
	}
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: `empty body or {"created_by": "operator"}`}})
		return
	}
	createdBy := strings.TrimSpace(req.CreatedBy)
	if createdBy == "" {
		createdBy = "unauthenticated-api"
	}

	rec, err := s.flowAckCtl.Rearm(r.Context(), name, createdBy)
	if err != nil {
		writeAckError(w, err, name, 0, s.flowAckCtl.TTLMaxHours())
		return
	}
	writeJSON(w, http.StatusOK, toFlowAckDTO(rec))
}

// decodeAcknowledgeBody — telo + syntaktická validácia pred volaním core.
// Core rozsah overí ZNOVU (je to jeho kontrakt, nie dôvera voči vrstve) —
// tu padáme skôr a s krajším hintom.
func decodeAcknowledgeBody(w http.ResponseWriter, r *http.Request) (acknowledgeRequest, bool) {
	var req acknowledgeRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: `empty body or {"ttl_hours": 24, "note": "...", "created_by": "..."}`}})
		return req, false
	}
	if req.TTLHours != nil && *req.TTLHours <= 0 {
		writeProblem(w, http.StatusBadRequest, "invalid ttl_hours",
			fmt.Sprintf("ttl_hours must be a positive number of hours, got %d", *req.TTLHours),
			[]fieldError{{Field: "ttl_hours", Hint: "integer hours >= 1 (omit the field for the server default)"}})
		return req, false
	}
	return req, true
}

// decodeOptionalJSON — telo je VOLITEĽNÉ (prázdne = defaulty). Prázdne telo
// nie je chyba: `curl -X POST` bez --data je bežný korektný zásah.
//
// Neznáme polia sa ODMIETAJU (DisallowUnknownFields): tiché prehliadnutie
// preklepu („ttl_hour") by znamenalo, že klient dostal defaultu a verí, že
// nastavil inú hodnotu — to je klamlivá spokojnosť, nie tolerancia.
//
// Byte strop je pevný (ackBodyLimit, 4 KiB — spoločný strop všetkých
// mutujúcich endpointov, flowack.go:49): parameter maxBytes bol odstránený,
// lebo ho každý caller volal s tou istou hodnotou (unparam, requirement #47 S9).
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	// w sa posiela MaxBytesReaderovi, aby pri prečení limitu server vedel
	// spojiť chybu so spojením (nil by tiež nepanikárila, ale zbytočne
	// využíva detail stdlibu — tu je k dispozícii, tak sa použije).
	limited := http.MaxBytesReader(w, r.Body, ackBodyLimit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("body could not be read (max %d bytes): %w", ackBodyLimit, err)
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("body must be a JSON object: %w", err)
	}
	// Dva dokumenty v jednom tele = pravdepodobne chybný klient; ticho
	// ignorovať druhý by znamenalo rozhodnúť za neho.
	if dec.More() {
		return errors.New("body must contain exactly one JSON object")
	}
	return nil
}

// writeAckError — mapovanie core chýb na HTTP (UC-11). errors.Is, nie
// porovnanie textu: text hlášky sa môže zmeniť, identita sentinelu nie.
func writeAckError(w http.ResponseWriter, err error, name string, ttl, maxTTL int) {
	switch {
	case errors.Is(err, domain.ErrAckTTLTooLong):
		writeProblem(w, http.StatusUnprocessableEntity, "ttl too long",
			fmt.Sprintf("ttl_hours %d exceeds the server-enforced maximum for flow %q", ttl, name),
			[]fieldError{{Field: "ttl_hours", Hint: fmt.Sprintf("max %d h (GNOT_ACK_TTL_MAX)", maxTTL)}})
	case errors.Is(err, domain.ErrAckTTLNonPositive):
		writeProblem(w, http.StatusBadRequest, "invalid ttl_hours", err.Error(),
			[]fieldError{{Field: "ttl_hours", Hint: "integer hours in 1..max"}})
	case errors.Is(err, domain.ErrAckFlowName):
		writeProblem(w, http.StatusBadRequest, invalidFlowName, err.Error(),
			[]fieldError{{Field: "name", Hint: "non-empty canonical flow name"}})
	case errors.Is(err, domain.ErrAckNoStore):
		// Bez perzistencie nemožno mutáciu sľúbiť: 503 nie 500
		// — príčina je konfigurácia služby, klient má skúsiť znova.
		writeProblem(w, http.StatusServiceUnavailable, "acknowledgement store unavailable", err.Error(), nil)
	default:
		writeProblem(w, http.StatusInternalServerError, "acknowledgement failed",
			fmt.Sprintf("flow %q could not be mutated", name), nil)
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L1: decodeOptionalJSON parametrizovaný byte limitom — ackBodyLimit/muteRuleBodyLimit)

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
