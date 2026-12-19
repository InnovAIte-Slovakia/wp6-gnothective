// POST/GET/DELETE /api/v1/config/mute-rules — config-layer pravidlá utíšenia
// triedy alertov (requirement, decision record, —
// vrstva 2, rola editor+). NIE je to E-12 notification_rule (D1: schéma
// notification_rule je zamrznutá) — mute rule je separátny
// config objekt s vlastnými match dimenziami service/flow/severity + window +
// TTL v hodinách + permanent flag.
//
// Vzorka je handleFlowAcknowledge (flowack.go): ten istý režim vrstvenia
// (api nesmie importovať store, §4.5 — seam-y deklarované konzumentom
// implementáciu + mapovanie store typov nasadí kompozičný koreň, jediný
// kontrolný bod je kompilácia), ten istý tvar chýb (RFC 9457 problem+json s
// errors[] + hintmi) a tá istá úprimnosť okolo auth (requirement).
//
// Kontrakt (F-211, §2.7.1:415/135, AK-1/AK-3/AK-4)
//   - ttl_hours: 1..168 (normatívny strop MaxMuteTTLHours = 168, nie env
//     default 24 — D2, pitfall note); hodnota nad strop = 422 (AK-1)
//     neplatný tvar = 400; vynechané pole = default 24 h (DefaultMuteTTLHours)
//   - permanent: trvalé utíšenie len admin rola (F-211); od
//     ne-admina = 403 (AK-3, required_role=admin). callerIsAdmin je wire od
//     requirement-doplnku na OIDC identitu: nemontovaný authenticator
//     ⇒ nulová identita (guest) ⇒ 403 pre permanent (fail-closed zachovaný).
//   - window: starts_at/ends_at vlastný UTC interval (D3, plánované
//     maintenance), nie CRON; ends_at musí byť neskôr ako starts_at.
//   - GET vracia JEDNODUCHÉ pole (nie kurzorovú pagináciu): config objekt má
//     ohraničený malý objem a kurzorový HMAC (GNOT_CURSOR_HMAC_KEY) by tu bol
//     bez dôvodu — navyše by route bez kľúča vrátila 500 (cursorGuard), čo by
//     config endpoint poškodzovalo. Strop čítania je viazaný (store.List).
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// muteRuleListLimit — strop GET zoznamu (config objekt: stovky riadkov max,
// nie vysoká frekvencia). Viaže store.List limit — pamäť ohraničená aj bez
// kurzorového stránkovania.
const muteRuleListLimit = int32(500)

// ErrMuteRuleNotFound — DELETE na neexistujúce mute pravidlo → 404. Adaptér
// v cmd (package main) na túto hodnotu mapuje store.ErrNotFound: api tým drží
// kontraktnú mapu 404 bez importu store (§4.5).
var ErrMuteRuleNotFound = errors.New("mute rule not found")

// MuteRuleReader — čítací seam na mute pravidlá (GET /api/v1/config/mute-rules).
// Implementuje ho cmd adaptér nad store.MuteRuleRepository; nil = route sa
// neregistruje (404, rovnaká kultúra ako /metrics a FlowInventory).
type MuteRuleReader interface {
	ListMuteRules(ctx context.Context, limit int32) ([]domain.MuteRule, error)
}

// MuteRuleControl — mutovací seam (POST create / DELETE). isAdmin rieši
// permanent gate (AK-3) na oboch stranách: guarduje handler (ValidateMuteRule)
// aj persistencia (adaptér), čo je obrana do hĺbky proti tichému trvalému
// utíšeniu bez auditu.
type MuteRuleControl interface {
	CreateMuteRule(ctx context.Context, rule domain.MuteRule, isAdmin bool) (domain.MuteRule, error)
	DeleteMuteRule(ctx context.Context, id string) error
}

// WithMuteRules — nasadí mute-rule seam-y a ZAREGISTRUJE GET/POST/DELETE
// api/v1/config/mute-rules (requirement). Bez control seamu sa mutačné route
// NEREGISTRUJÚ; bez reader seamu GET odpovie 404 (seam kultúra, flows.go).
func WithMuteRules(reader MuteRuleReader, control MuteRuleControl) ServerOption {
	return func(s *Server) {
		s.muteRules = reader
		s.muteRuleCtl = control
	}
}

// muteRuleRequest — telo POST /api/v1/config/mute-rules.
//
// Service/Flow/Severity sú *string: rozdiel nil a "" je rozdiel wildcard
// (D6: nil = platí pre ľubovoľnú hodnotu) a prázdny reťazec; v API praxi
// prázdny reťazec stierame na wildcard (TrimSpace + nil). TTLHours je *int:
// rozdiel „neprítomné" a „0" je rozdiel medzi defaultou (24) a validačnou
// chybou (rovnaký režim ako acknowledgeRequest, flowack.go:84).
type muteRuleRequest struct {
	Service   *string `json:"service"`
	Flow      *string `json:"flow"`
	Severity  *string `json:"severity"`
	StartsAt  string  `json:"starts_at"`
	EndsAt    string  `json:"ends_at"`
	TTLHours  *int    `json:"ttl_hours"`
	Permanent bool    `json:"permanent"`
}

// muteRuleDTO — mute pravidlo vo formáte API (odpoveď GET list aj POST create).
// Časy RFC 3339 UTC; nulový čas sa vynechá (omitempty), wildcard dimenzia
// zostane null (JSON null, nie "").
type muteRuleDTO struct {
	ID        string  `json:"id"`
	Service   *string `json:"service"`
	Flow      *string `json:"flow"`
	Severity  *string `json:"severity"`
	StartsAt  string  `json:"starts_at,omitempty"`
	EndsAt    string  `json:"ends_at,omitempty"`
	TTLHours  int     `json:"ttl_hours"`
	Permanent bool    `json:"permanent"`
	CreatedBy string  `json:"created_by,omitempty"`
	CreatedAt string  `json:"created_at"`
	ExpiresAt string  `json:"expires_at,omitempty"`
}

// toMuteRuleDTO — doménové pravidlo → DTO. Časy s nulovou hodnotou sa vynechajú
// (omitempty): vynechané starts_at/ends_at = „okno od vytorenia po TTL" (D3),
// vynechané expires_at = permanent pravidlo (platí do DELETE).
func toMuteRuleDTO(r domain.MuteRule) muteRuleDTO {
	return muteRuleDTO{
		ID:        r.ID,
		Service:   r.Service,
		Flow:      r.Flow,
		Severity:  r.Severity,
		StartsAt:  optRFC3339(r.StartsAt),
		EndsAt:    optRFC3339(r.EndsAt),
		TTLHours:  r.TTLHours,
		Permanent: r.Permanent,
		CreatedBy: r.CreatedBy,
		CreatedAt: rfc3339UTC(r.CreatedAt),
		ExpiresAt: rfc3339UTC(r.ExpiresAt),
	}
}

// optRFC3339 — voliteľný čas → RFC 3339 UTC reťazec; nil = "" (pole sa
// vynechá cez omitempty). StartsAt/EndsAt domény sú *time.Time (wildcard
// okno, D3): chýbajúca hranica = otvorený interval, preto sa vynechá.
func optRFC3339(t *time.Time) string {
	if t == nil {
		return ""
	}
	return rfc3339UTC(*t)
}

func toMuteRuleDTOs(rules []domain.MuteRule) []muteRuleDTO {
	out := make([]muteRuleDTO, 0, len(rules))
	for _, r := range rules {
		out = append(out, toMuteRuleDTO(r))
	}
	return out
}

// handleMuteRuleList — GET /api/v1/config/mute-rules. Vracia celé pole
// pravidiel ako JSON array (vždy pole, nikdy null — always-array konvencia:
// prázdny zoznam = „žiadne mute pravidlo", nie „neznáme").
func (s *Server) handleMuteRuleList(w http.ResponseWriter, r *http.Request) {
	rules, err := s.muteRules.ListMuteRules(r.Context(), muteRuleListLimit)
	if err != nil {
		writeInternalError(w, "mute rules list")
		return
	}
	if rules == nil {
		rules = []domain.MuteRule{}
	}
	writeJSON(w, http.StatusOK, toMuteRuleDTOs(rules))
}

// handleMuteRuleCreate — POST /api/v1/config/mute-rules.
//
// 201 Created a nie 200: vzniká NOVÝ config prostriedok s vlastným id (na
// rozdiel od acknowledge/rearm, ktoré menia stav existujúceho flowu → 200,
// flowack.go:137). Odpoveď nesie rozparsované + validované pravidlo (s id,
// created_at, expires_at doplnenými persistenciou).
func (s *Server) handleMuteRuleCreate(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeMuteRuleBody(w, r)
	if !ok {
		return
	}
	startsAt, ferr := parseOptTime(req.StartsAt, "starts_at")
	if ferr != nil {
		writeProblem(w, http.StatusBadRequest, "invalid starts_at", ferr.Error(),
			[]fieldError{{Field: "starts_at", Hint: "RFC 3339 UTC, e.g. 2026-09-16T00:00:00Z"}})
		return
	}
	endsAt, ferr := parseOptTime(req.EndsAt, "ends_at")
	if ferr != nil {
		writeProblem(w, http.StatusBadRequest, "invalid ends_at", ferr.Error(),
			[]fieldError{{Field: "ends_at", Hint: "RFC 3339 UTC, e.g. 2026-09-16T00:00:00Z"}})
		return
	}
	rule := domain.MuteRule{
		Service:   optString(req.Service),
		Flow:      optString(req.Flow),
		Severity:  optString(req.Severity),
		StartsAt:  startsAt,
		EndsAt:    endsAt,
		Permanent: req.Permanent,
	}
	// Default 24 h pri vynechanom ttl_hours (E6, F-211): rozdiel nil/0 —
	// explicitná nula ostáva validačná chyba (ValidateMuteRule: < Min), nie
	// defaulta (rovnaký režim ako ack, flowack.go:148).
	if req.TTLHours == nil {
		rule.TTLHours = domain.DefaultMuteTTLHours
	} else {
		rule.TTLHours = *req.TTLHours
	}
	// RBAC guard (D4, AK-3): permanent mute vyžaduje admin rolu.
	// Guard je handler-level INSIDE editor-protected route (mute-rules POST je
	// protectMutating LevelEditor, server.go) — callerIsAdmin číta identitu z
	// kontextu (IdentityFrom), ktorú threadne RequireLevel z OIDC tokenu;
	// nemontovaný authenticator ⇒ guest ⇒ false ⇒ 403 (fail-closed, AK-3).
	// Deterministické required_role=admin pole cez writeAuthProblem; domain
	// validácia ostáva defense-in-depth backstop.
	isAdmin := callerIsAdmin(r)
	if rule.Permanent && !isAdmin {
		writeAuthProblem(w, http.StatusForbidden, "forbidden",
			"permanent mute requires admin role (audited)", LevelAdmin.String(), "")
		return
	}
	if err := domain.ValidateMuteRule(rule, isAdmin); err != nil {
		writeMuteRuleValidationError(w, err)
		return
	}
	created, err := s.muteRuleCtl.CreateMuteRule(r.Context(), rule, isAdmin)
	if err != nil {
		writeInternalError(w, "mute rule create")
		return
	}
	writeJSON(w, http.StatusCreated, toMuteRuleDTO(created))
}

// handleMuteRuleDelete — DELETE /api/v1/config/mute-rules/{id}.
//
// Prerušenie mute = DELETE (paralela k re-arm): trvalé aj
// dočasné pravidlo sa zruší rovnakou cestou. 404 ak pravidlo neexistuje
// (repo konvencia: store.ErrNotFound), inak 204 No Content (žiadne telo —
// GET na jednotlivé pravidlo neexistuje, odkazovať naň by bol klam).
func (s *Server) handleMuteRuleDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeProblem(w, http.StatusBadRequest, "invalid id", "id must not be empty",
			[]fieldError{{Field: "id", Hint: "mute rule UUID"}})
		return
	}
	if err := s.muteRuleCtl.DeleteMuteRule(r.Context(), id); err != nil {
		if errors.Is(err, ErrMuteRuleNotFound) {
			writeProblem(w, http.StatusNotFound, "mute rule not found",
				fmt.Sprintf("no mute rule with id %q", id),
				[]fieldError{{Field: "id", Hint: "existing mute rule UUID"}})
			return
		}
		writeInternalError(w, "mute rule delete")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeMuteRuleBody — telo + syntaktická validácia pred volaním core. Telo je
// VOLITEĽNÉ (prázdne = defaulty: ttl 24, žiadne dimenzie = wildcard). Neznáme
// polia sa ODMIETAJU (decodeOptionalJSON: DisallowUnknownFields) — tiché
// prehliadnutie preklepu by znamenalo, že klient verí, že nastavil hodnotu,
// ktorá sa ignoruje (klamlivá spokojnosť).
func decodeMuteRuleBody(w http.ResponseWriter, r *http.Request) (muteRuleRequest, bool) {
	var req muteRuleRequest
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid body", err.Error(),
			[]fieldError{{Field: "body", Hint: `{"service": "...", "severity": "...", "ttl_hours": 24, "permanent": false}`}})
		return req, false
	}
	return req, true
}

// parseOptTime — voliteľný RFC 3339 čas → *time.Time (UTC). Prázdny reťazec =
// nil (hranica otvorená, D3). Neplatný tvar = chyba poľa (400, hint RFC 3339).
func parseOptTime(raw, field string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	utc := t.UTC()
	return &utc, nil
}

// optString — *string → wildcard-cleaná hodnota: nil alebo prázdny reťazec =
// nil (wildcard dimenzia, D6). Nenulová hodnota = TrimSpace (porovnáva sa
// kanonickým tvarom, rovnako ako meno flowu všade, l1.go normalizeFlowName).
func optString(p *string) *string {
	if p == nil {
		return nil
	}
	s := strings.TrimSpace(*p)
	if s == "" {
		return nil
	}
	return &s
}

// callerIsAdmin — RBAC guard pre permanent mute (AK-3, D4). Wire od requirement-
// doplnku: číta identitu z request kontextu (IdentityFrom), ktorú
// threadne RequireLevel z OIDC tokenu, a porovnáva roľu proti LevelAdmin
// (RoleAdmin → LevelAdmin, jwt.go hierarchia). Nemontovaný authenticator ⇒
// nulová identita (guest) ⇒ false ⇒ 403 pre permanent (fail-closed zachovaný,
// AK-3).
func callerIsAdmin(r *http.Request) bool {
	return IdentityFrom(r.Context()).Level >= LevelAdmin
}

// writeMuteRuleValidationError — mapovanie ValidateMuteRule chýb na HTTP
// (AK-1/AK-3/AK-4). Chyby prichádzajú výlučne z validácie (nie z persistencie),
// preto sú všetky 4xx:
//   - ErrMuteTTLTooLong → 422 (well-formed hodnota nad normatívny strop 168)
//   - ErrMutePermanentNotAllowed → 403 (permanent od ne-admina)
//   - zvyšok (ttl < 1, neplatné window) → 400 (neplatný tvar/rozsah)
//
// errors.Is, nie porovnanie textu: text hlášky sa môže zmeniť, identita
// sentinelu nie (rovnaká disciplína ako writeAckError, flowack.go:255).
func writeMuteRuleValidationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrMuteTTLTooLong):
		writeProblem(w, http.StatusUnprocessableEntity, "ttl too long",
			fmt.Sprintf("ttl_hours exceeds the normative cap of %d h (max 7 days)", domain.MaxMuteTTLHours),
			[]fieldError{{Field: "ttl_hours", Hint: fmt.Sprintf("max %d h", domain.MaxMuteTTLHours)}})
	case errors.Is(err, domain.ErrMutePermanentNotAllowed):
		writeProblem(w, http.StatusForbidden, "permanent mute requires admin",
			"permanent mute requires the admin role (audited)",
			[]fieldError{{Field: "permanent", Hint: "permanent mute requires admin role"}})
	default:
		writeProblem(w, http.StatusBadRequest, "invalid mute rule", err.Error(), nil)
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L1: muteRuleBodyLimit reálne použitý — decodeOptionalJSON POST telo s byte limitom)

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
