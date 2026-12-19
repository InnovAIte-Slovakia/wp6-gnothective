// GET/PUT /api/v1/admin/runtime + POST /api/v1/admin/{reprocess,maintenance} +
// GET /api/v1/admin/usage — administratívna runtime/maintenance/reprocess/usage
// vrstva 3 (requirement frozen-spec S6, scope items 6–9 + D5/D6
// §2.7.4/§4.5).
//
// Čo to rieši: admin (rola admin, x-required-role admin) za behu mení konkurenciu
// slider (runtime), zapína maintenance pauzu, re-ingestuje Loki okná a číta
// spotrebu tokenov. Každá z týchto schopností je deklarovaná ako ÚZKY api-seam
// (§4.5): api NESMIE importovať store ani core, preto konzument (api)
// deklaruje seam-y tu a implementáciu aj mapovanie doménových chýb nasadí
// kompozičný koreň cmd/gnothective adaptérom (S7) — rovnaký režim ako
// ConfigControl/MuteRuleControl/InvestigationActions: api drží kontraktnú mapu
// HTTP statusov, jazyk chýb core/store ostáva mimo balíka.
//
// Vrstenie + RBAC (frozen-spec scope item 6–9): všetky štyri
// route sú admin (protectRead/protectMutating s LevelAdmin = 401 bez tokenu /
// 403 pod úrovňou / 200 pre admin, RBAC matica). Mutácie (runtime PUT, reprocess
// POST, maintenance POST) idú cez protectMutating = auth → ratelimit → idem →
// audit → handler (server.go protectMutating), teda idempotency (Idempotency-Key
// voliteľný) aj audit sú VNÚTRI reťazca; GET route (runtime, usage) idú cez
// protectRead. Každá route je gateovaná vlastným seamom: bez nasadenia sa
// NEREGISTRUJE (404, rovnaká seam-kultúra ako /metrics, flows.go, config.go).
//
// Kontrakt (frozen-spec S6, openapi.go:1041-1171):
//   - GET  /api/v1/admin/runtime  → 200 {max_concurrent, ingest_interval_seconds,
//     rate_limit_per_minute, maintenance}; 500.
//   - PUT  /api/v1/admin/runtime  → 200 ten istý profil; telo {max_concurrent}
//     (POVINNÉ, iba max_concurrent je v1 settable), neznáme kľúče → 400,
//     max_concurrent mimo 1..bound → 422; 400/409/422/500.
//   - POST /api/v1/admin/reprocess → 200 {status:"accepted", window:{from,to}};
//     telo POVINNÉ {from,to} date-time, from<to inak 400, okno > 24 h → 422;
//     400/409/422/500.
//   - POST /api/v1/admin/maintenance → 200 {maintenance:{enabled}}; telo
//     VOLITEĽNÉ (absent ⇒ enabled=true, D6), {enabled?:bool}, neznáme kľúče →
//     400; 400/409/500.
//   - GET  /api/v1/admin/usage  → 200 {days:[], by_model:[], recent:[...]};
//     ?days= optional 1..90 default 30, out-of-range → 422; 500.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ---- seam-y (konzument,  §4.5) --------------------------------------

// RuntimeControl — čítací+mutačný seam pre admin/runtime slider (requirement S6
// frozen-spec scope item 6, Layer 3). Deklarovaný konzumentom (api)
// adaptér v cmd/gnothective do neho obalí core config.RuntimeConfig
// (SetMaxConcurrent live + persist) + mapovanie doménových chýb. Návratové
// chyby sú api-lokálne: api nepozná jazyk chýb balíka core/config (§4.5)
// preto seam vracia holé `error` a handler ho mapuje na 500 (writeInternalError).
type RuntimeControl interface {
	// Runtime — GET projekcia aktuálneho runtime profilu (max_concurrent,
	// ingest_interval_seconds, rate_limit_per_minute, maintenance).
	Runtime() (RuntimeProfile, error)
	// SetRuntime — prepíš max_concurrent za behu (live + persist, S7 adaptér) a
	// vráť nový profil. maxConcurrent už je overený handlerom (1..bound).
	SetRuntime(ctx context.Context, maxConcurrent int) (RuntimeProfile, error)
}

// RuntimeProfile — runtime profil služby (GET aj PUT návratová hodnota). Štyri
// polia sú exaktne kontrakt scope item 6 (openapi GET/PUT admin/runtime):
// max_concurrent, ingest_interval_seconds, rate_limit_per_minute, maintenance.
// Ingest interval je nemenný (core config IngestInterval immutability, §4.3) a
// rate limit je fixná konštanta (rateLimitCapacity) — profil ich len zrkadlí;
// mení sa výlučne max_concurrent (PUT) a maintenance (maintenance seam).
type RuntimeProfile struct {
	MaxConcurrent         int
	IngestIntervalSeconds int
	RateLimitPerMinute    int
	Maintenance           bool
}

// MaintenanceControl — mutovací seam pre maintenance režim (requirement S6
// frozen-spec scope item 8, D5). SetMaintenance zapne/vypne pauzu ingestu aj
// agentov (thread-safe gate, cmd wiring, nie nová store tabuľka — D5).
type MaintenanceControl interface {
	SetMaintenance(ctx context.Context, enabled bool) (MaintenanceState, error)
}

// MaintenanceState — aktuálny maintenance stav (response envelope always carries
// current state, D6).
type MaintenanceState struct {
	Enabled bool
}

// ReprocessControl — mutovací seam pre re-ingest Loki okna (requirement S6
// frozen-spec scope item 7, „re-ingest Loki okna {from, to}").
// Reprocess prijíma overené {from,to} (handler už overil from<to aj cap 24 h) a
// async prijíma okno na pre-ingest; vráti Status = "accepted".
type ReprocessControl interface {
	Reprocess(ctx context.Context, from, to time.Time) (ReprocessOutcome, error)
}

// ReprocessOutcome — výsledok prijatia re-ingest okna. Status je kanonické
// „accepted" (async prijaté, frozen-spec: 200 {status:"accepted", window}).
type ReprocessOutcome struct {
	Status string
}

// ReprocessErrorKind — druh zlyhania ReprocessControl (api-lokálny discriminator,
// rovnaký vzor ako TriggerErrorKind actions.go:73 / CancelErrorKind). Seam vracia
// holé `error`, handler rozpozná konkrétny typ cez errors.As a zmapuje ho na
// kontraktovaný HTTP status — api tým nepozná jazyk chýb cmd adaptéra.
type ReprocessErrorKind int

const (
	// ReprocessErrInternal — chyba perzistencie/seamu, detail sa neodhaľuje (→ 500).
	ReprocessErrInternal ReprocessErrorKind = iota
	// ReprocessErrMaintenanceActive — re-ingest zamietnutý, lebo maintenance pauza
	// je aktívna (frozen-spec D3-rem1; „pauza ingestu aj agentov").
	// cmd adaptér (reprocessAdapter) ho vráti keď gate.Enabled(); handler mapuje
	// na 409 — openapi POST /admin/reprocess deklaruje 409 (:1121-1122).
	ReprocessErrMaintenanceActive
)

// adminErrInvalidBody — unit title pre všetky "neplatné telo" odpovede
// (S1192: reťazec ×10, extrahovaný do konštanty).
const adminErrInvalidBody = "invalid body"

// ReprocessError — api-lokálny nosič zlyhania re-ingestu (rovnaký režim ako
// TriggerError/CancelError: api drží kontraktnú mapu statusov, jazyk chýb core
// cmd adaptéra ostáva mimo balíka). Kind = ReprocessErrMaintenanceActive → handler
// 409, inak → writeInternalError (500).
type ReprocessError struct {
	Kind ReprocessErrorKind
}

func (e *ReprocessError) Error() string {
	return "reprocess refused: maintenance mode active — re-ingest denied"
}

// NewReprocessMaintenanceActive — constructor pre 409 (maintenance aktívny).
func NewReprocessMaintenanceActive() *ReprocessError {
	return &ReprocessError{Kind: ReprocessErrMaintenanceActive}
}

// UsageReader — čítací seam pre admin/usage (requirement S6, frozen-spec scope item 9
// E-04). Agregácia spotreby tokenov nad investigation (token_cost jsonb,
// agent_model, verifier_model, finished_at — repo_investigation.go stĺpce),
// zrkadlo StatsReader (readapi.go) agregátového read seamu. Usage berie days
// (už overené handlerom, 1..90) a vracia report tromi granularitami.
type UsageReader interface {
	Usage(ctx context.Context, days int) (UsageReport, error)
}

// ---- With* options (každý nasadí seam + v server.go routes() registruje route)

// WithRuntimeControl — nasadí RuntimeControl seam a ZAREGISTRUJE GET + PUT
// api/v1/admin/runtime (requirement S6). Bez nasadenia sa route NEREGISTRUJÚ (404
// seam-kultúra server.go:259 — rovnaká ako config.go a ostatné seam-y).
func WithRuntimeControl(c RuntimeControl) ServerOption {
	return func(s *Server) { s.runtimeControl = c }
}

// WithMaintenanceControl — nasadí MaintenanceControl seam a ZAREGISTRUJE POST
// api/v1/admin/maintenance (requirement S6). Bez nasadenia sa route NEREGISTRUJE.
func WithMaintenanceControl(c MaintenanceControl) ServerOption {
	return func(s *Server) { s.maintenanceControl = c }
}

// WithReprocessControl — nasadí ReprocessControl seam a ZAREGISTRUJE POST
// api/v1/admin/reprocess (requirement S6). Bez nasadenia sa route NEREGISTRUJE.
func WithReprocessControl(c ReprocessControl) ServerOption {
	return func(s *Server) { s.reprocessControl = c }
}

// WithUsageReader — nasadí UsageReader seam a ZAREGISTRUJE GET /api/v1/admin/usage
// (requirement S6). Bez nasadenia sa route NEREGISTRUJE (404, seam-kultúra).
func WithUsageReader(r UsageReader) ServerOption {
	return func(s *Server) { s.usageReader = r }
}

// ---- konštanty --------------------------------------------------------------

const (
	// adminBodyLimit — strop tela admin mutácií (runtime PUT, reprocess POST,
	// maintenance POST). Rovnaký ako ackBodyLimit/configBodyLimit (4 KiB,
	// audit.go:83 — najväčší existujúci strop mutujúceho tela v balíku); admin
	// telá sú malé (slider/dátum/bool), väčší strop by bol memory-amplifikácia
	// bez dôvodu (ten istý ISS-1 dôvod ako auditEntry pre-read, audit.go:98).
	adminBodyLimit = 4 << 10 // 4 KiB

	// runtimeConcurrencyMin — dolná hranica max_concurrent (1). Zrkadlo core
	// config.MinMaxConcurrent (GNOT_MAX_CONCURRENT must be >= 1, config.go:700):
	// PUT pod túto hodnotu = 422 (rovnaká spodná hranica ako štartová validácia
	// slidera — api ju drží skôr, než value dorazí do core SetMaxConcurrent).
	runtimeConcurrencyMin = 1
	// runtimeConcurrencyMax — horná hranica max_concurrent slidera (admin/runtime
	// Layer 3). Norma nemá číselnú hornú hranicu (E6:905 odkladá
	// per-caller throttle na v2), horný strop je preto default konštanta v kóde,
	// nie env (rovnaký dôvod ako rateLimitCapacity, ratelimit.go). Prekročenie =
	// 422 (nezmyselný slider by inak viazal neobmedzené zdroje).
	runtimeConcurrencyMax = 1000

	// reprocessWindowCap — maximálna dĺžka jedného re-ingest okna
	// „re-ingest Loki okna {from, to}"; frozen-spec reprocess cap 24 h). Okno
	// širšie než 24 h = 422: väčší Loki query rozsah by bola neúmerná záťaž
	// (rovnaký dôvod ako štatistické okno max 30 dní, readapi statsWindowMaxDays).
	reprocessWindowCap = 24 * time.Hour

	// usageDaysDefault / usageDaysMax — defaultné a maximálne okno admin/usage
	// agregácie (E-04 token_cost per deň). Default 30 d, strop 90 d — širšie okno
	// by ťahalo neúmerný aggregation rozsah (rovnaký dôvod ako usage cap).
	usageDaysDefault = 30
	usageDaysMax     = 90
)

// ---- GET/PUT /api/v1/admin/runtime -----------------------------------------

// runtimePutRequest — telo PUT /api/v1/admin/runtime. Iba max_concurrent je v1
// settable (frozen-spec scope item 6, openapi PUT {type:object}); DisallowUnknown
// Fields (decodeRuntimePutBody) preto neznáme kľúče odmietajú → 400 (tiché
// ignorovanie preklepu by klamalo, že sa hodnota nastavila — rovnaký dôvod ako
// flowack decodeOptionalJSON). max_concurrent je pointer: nil = neprítomné → 400
// (PUT bez hodnoty na nastavenie nemá čo robiť).
type runtimePutRequest struct {
	MaxConcurrent *int `json:"max_concurrent"`
}

// runtimeProfileDTO — 200 telo GET aj PUT admin/runtime (snake_case kľúče,
// exaktne štyri polia scope item 6 — viac DTO NEmá, kontraktná presnosť).
type runtimeProfileDTO struct {
	MaxConcurrent         int  `json:"max_concurrent"`
	IngestIntervalSeconds int  `json:"ingest_interval_seconds"`
	RateLimitPerMinute    int  `json:"rate_limit_per_minute"`
	Maintenance           bool `json:"maintenance"`
}

// handleAdminRuntimeGet — GET /api/v1/admin/runtime (admin, frozen-spec S6).
// protectRead(LevelAdmin) rieši RBAC v routes() (server.go); tu je len čítací
// pohľad: seam Runtime() → profil → DTO. Chyba seamu = 500 (writeInternalError,
// detail sa neodhaľuje — OpenAPI InternalError).
func (s *Server) handleAdminRuntimeGet(w http.ResponseWriter, r *http.Request) {
	profile, err := s.runtimeControl.Runtime()
	if err != nil {
		writeInternalError(w, "runtime get")
		return
	}
	writeJSON(w, http.StatusOK, toRuntimeProfileDTO(profile))
}

// handleAdminRuntimePut — PUT /api/v1/admin/runtime (admin, frozen-spec S6).
// Rozhodovací rebríček je poradie, ktoré musí ostať: (1) telo POVINNÉ + objekt
// + iba settable kľúče (400); (2) max_concurrent prítomné (400 ak nil);
// (3) rozsah 1..bound (422 ak mimo — openapi PUT deklaruje 422, nie 400, lebo
// tvar je správny a zlyháva až hodnotová hranica, rovnaký dôvod ako ack TTL →
// 422 problemack.go:306); (4) seam SetRuntime (500). Persist rieši S7 adaptér.
func (s *Server) handleAdminRuntimePut(w http.ResponseWriter, r *http.Request) {
	var req runtimePutRequest
	if !decodeRuntimePutBody(w, r, &req) {
		return
	}
	if req.MaxConcurrent == nil {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"max_concurrent is required",
			[]fieldError{{Field: "max_concurrent", Hint: runtimeConcurrencyHint()}})
		return
	}
	mc := *req.MaxConcurrent
	if mc < runtimeConcurrencyMin || mc > runtimeConcurrencyMax {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid max_concurrent",
			fmt.Sprintf("max_concurrent must be an integer %d..%d, got %d",
				runtimeConcurrencyMin, runtimeConcurrencyMax, mc),
			[]fieldError{{Field: "max_concurrent", Hint: runtimeConcurrencyHint()}})
		return
	}
	profile, err := s.runtimeControl.SetRuntime(r.Context(), mc)
	if err != nil {
		writeInternalError(w, "runtime put")
		return
	}
	writeJSON(w, http.StatusOK, toRuntimeProfileDTO(profile))
}

// runtimeConcurrencyHint — hint pre max_concurrent (sonar S1192: jeden zdroj
// textu pre 400 aj 422 cestu PUT runtime).
func runtimeConcurrencyHint() string {
	return fmt.Sprintf("integer %d..%d", runtimeConcurrencyMin, runtimeConcurrencyMax)
}

// toRuntimeProfileDTO — RuntimeProfile → runtimeProfileDTO (čistá funkcia; pole
// za poľom, exaktne štyri kľúče scope item 6).
func toRuntimeProfileDTO(p RuntimeProfile) runtimeProfileDTO {
	return runtimeProfileDTO(p) // polia 1:1 (jediný rozdiel DTO = json tagy), S1016
}

// decodeRuntimePutBody — POVINNÉ telo PUT runtime + syntaktická validácia pred
// volaním seamu. Na rozdiel od decodeConfigBody (config PUT, neznáme kľúče
// akceptované — overlay verbatim) tu neznáme kľúče ODMIETAME (DisallowUnknown
// Fields): runtime PUT je presný kontrakt, iba max_concurrent je settable (scope
// item 6), takže preklep kľúča = 400 nie tichá ignorovaná hodnota.
func decodeRuntimePutBody(w http.ResponseWriter, r *http.Request, req *runtimePutRequest) bool {
	limited := http.MaxBytesReader(w, r.Body, adminBodyLimit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			fmt.Sprintf("body could not be read (max %d bytes): %s", adminBodyLimit, err),
			[]fieldError{{Field: "body", Hint: `{"max_concurrent": 4}`}})
		return false
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"body is required: {max_concurrent}",
			[]fieldError{{Field: "body", Hint: `{"max_concurrent": 4}`}})
		return false
	}
	if text[0] != '{' {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"body must be a JSON object",
			[]fieldError{{Field: "body", Hint: `{"max_concurrent": 4}`}})
		return false
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(req); err != nil {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"body must be a valid JSON object with only settable fields: "+err.Error(),
			[]fieldError{{Field: "body", Hint: `{"max_concurrent": 4}`}})
		return false
	}
	return true
}

// ---- POST /api/v1/admin/reprocess ------------------------------------------

// reprocessRequest — telo POST /api/v1/admin/reprocess (frozen-spec scope item 7,
// openapi {from,to} required date-time). from/to sú RFC 3339 reťazce (parse až
// handler — čistý 400 na nePARSOVATEĽNý tvar, rovnaký dôvod ako readapi časové
// parametre). Neznáme kľúče sa NEODMIETAJU (openapi schema nemá additionalProperties
// false; scope item 7 menuje len from/to validáciu, nie strictnosť kľúčov).
type reprocessRequest struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// reprocessDTO — 200 telo POST reprocess ({status:"accepted", window:{from,to}}).
type reprocessDTO struct {
	Status string             `json:"status"`
	Window reprocessWindowDTO `json:"window"`
}

type reprocessWindowDTO struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// handleAdminReprocess — POST /api/v1/admin/reprocess (admin, frozen-spec S6).
// protectMutating(endpointAdminReprocess, LevelAdmin) rieši auth → ratelimit →
// idem → audit (idempotency-wrapped auto). Tu je validácia okna + seam: (1) telo
// POVINNÉ {from,to} (400); (2) from/to RFC 3339 + from<to (400 „bad from/to");
// (3) okno > 24 h cap → 422; (4) seam Reprocess → 200 {status, window}.
func (s *Server) handleAdminReprocess(w http.ResponseWriter, r *http.Request) {
	var req reprocessRequest
	if !decodeReprocessBody(w, r, &req) {
		return
	}
	from, to, ok := parseReprocessWindow(w, req.From, req.To)
	if !ok {
		return
	}
	if to.Sub(from) > reprocessWindowCap {
		writeProblem(w, http.StatusUnprocessableEntity, "window too large",
			fmt.Sprintf("re-ingest window must be ≤ %s (re-ingest window cap)", reprocessWindowCap),
			[]fieldError{{Field: "window", Hint: "from..to span must be ≤ 24 h"}})
		return
	}
	outcome, err := s.reprocessControl.Reprocess(r.Context(), from, to)
	if err != nil {
		// requirement #47 D3-rem1: maintenance aktívny → re-ingest zamietnutý (409
		// openapi deklaruje 409 :1121-1122). Ostatné chyby seamu = 500 (detail
		// skrytý, writeInternalError).
		var re *ReprocessError
		if errors.As(err, &re) && re.Kind == ReprocessErrMaintenanceActive {
			writeProblem(w, http.StatusConflict, "maintenance active",
				"maintenance mode active — re-ingest denied",
				[]fieldError{{Field: "window", Hint: "re-ingest is paused while maintenance mode is active"}})
			return
		}
		writeInternalError(w, "reprocess")
		return
	}
	writeJSON(w, http.StatusOK, reprocessDTO{
		Status: outcome.Status,
		Window: reprocessWindowDTO{From: rfc3339UTC(from), To: rfc3339UTC(to)},
	})
}

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-2: servirvaná hláška re-ingest okna zbavená internej referencie — patrí medzi runtime texty; 24 h cap a DTO ostali nezmenené).

// decodeReprocessBody — POVINNÉ telo reprocess + syntaktická validácia pred
// volaním seamu (rovnaký režim ako decodeConfigBody: required + objekt; from/to
// semantiku overí AŽ parseReprocessWindow, nie dôvera voči vrstve).
func decodeReprocessBody(w http.ResponseWriter, r *http.Request, req *reprocessRequest) bool {
	limited := http.MaxBytesReader(w, r.Body, adminBodyLimit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			fmt.Sprintf("body could not be read (max %d bytes): %s", adminBodyLimit, err),
			[]fieldError{{Field: "body", Hint: `{"from": "...", "to": "..."}`}})
		return false
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"body is required: {from, to} RFC 3339 timestamps",
			[]fieldError{{Field: "body", Hint: `{"from": "...", "to": "..."}`}})
		return false
	}
	if text[0] != '{' {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"body must be a JSON object",
			[]fieldError{{Field: "body", Hint: `{"from": "...", "to": "..."}`}})
		return false
	}
	dec := json.NewDecoder(strings.NewReader(text))
	if err := dec.Decode(req); err != nil {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody,
			"body must be a valid JSON object: "+err.Error(),
			[]fieldError{{Field: "body", Hint: `{"from": "...", "to": "..."}`}})
		return false
	}
	return true
}

// parseReprocessWindow — from/to → (time.Time, time.Time). Rozhodovací rebríček:
// (1) prázdny from/to = 400 (required); (2) nePARSOVATEĽNý RFC 3339 = 400
// „bad from/to"; (3) from >= to = 400 (from<to porušené, frozen-spec scope item 7
// „validates from<to"). from<to a parsateľnosť = 400, lebo vstup je chybný; až
// cap 24 h (handleAdminReprocess) = 422, lebo tvar je správny a zlyháva hranica.
func parseReprocessWindow(w http.ResponseWriter, fromStr, toStr string) (time.Time, time.Time, bool) {
	fromStr = strings.TrimSpace(fromStr)
	toStr = strings.TrimSpace(toStr)
	if fromStr == "" || toStr == "" {
		writeProblem(w, http.StatusBadRequest, "invalid window",
			"from and to are required RFC 3339 timestamps",
			[]fieldError{{Field: "from", Hint: hintRFC3339UTC}, {Field: "to", Hint: hintRFC3339UTC}})
		return time.Time{}, time.Time{}, false
	}
	from, err := time.Parse(time.RFC3339, fromStr)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid from",
			fmt.Sprintf("from must be RFC 3339 UTC, got %q", fromStr),
			[]fieldError{{Field: "from", Hint: hintRFC3339UTC}})
		return time.Time{}, time.Time{}, false
	}
	to, err := time.Parse(time.RFC3339, toStr)
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid to",
			fmt.Sprintf("to must be RFC 3339 UTC, got %q", toStr),
			[]fieldError{{Field: "to", Hint: hintRFC3339UTC}})
		return time.Time{}, time.Time{}, false
	}
	if !from.Before(to) {
		writeProblem(w, http.StatusBadRequest, "invalid window",
			"from must be strictly before to",
			[]fieldError{{Field: "from", Hint: "must be earlier than to"}, {Field: "to", Hint: "must be later than from"}})
		return time.Time{}, time.Time{}, false
	}
	return from, to, true
}

// ---- POST /api/v1/admin/maintenance ----------------------------------------

// maintenanceRequest — telo POST /api/v1/admin/maintenance (frozen-spec D6,
// openapi bez requestBody). VOLITEĽNÉ: {enabled?:bool}. enabled je pointer:
// nil = neprítomné ⇒ default true (D6: absent body ⇒ enabled=true). Disallow
// Unknown Fields (decodeOptionalJSON) neznáme kľúče odmietajú → 400 (rovnaký
// dôvod ako flowack decodeOptionalJSON — tiché ignorovanie by klamlo operátora).
type maintenanceRequest struct {
	Enabled *bool `json:"enabled"`
}

// maintenanceDTO — 200 telo POST maintenance (response envelope always carries
// current state, D6: {maintenance:{enabled}}).
type maintenanceDTO struct {
	Maintenance maintenanceStateDTO `json:"maintenance"`
}

type maintenanceStateDTO struct {
	Enabled bool `json:"enabled"`
}

// handleAdminMaintenance — POST /api/v1/admin/maintenance (admin, frozen-spec
// S6, D6). protectMutating(endpointAdminMaintenance, LevelAdmin) rieši auth →
// ratelimit → idem → audit (idempotency-wrapped auto, Idempotency-Key voliteľný).
// Tu: (1) telo VOLITEĽNÉ (decodeOptionalJSON: absent ⇒ Enabled nil ⇒ true, D6);
// (2) present {enabled} ⇒ tá hodnota; (3) seam SetMaintenance → 200 {maintenance}.
func (s *Server) handleAdminMaintenance(w http.ResponseWriter, r *http.Request) {
	// D6: absent/empty body ⇒ enabled true (summary semantics „maintenance on");
	// present {"enabled": bool} ⇒ tá hodnota. decodeOptionalJSON (DisallowUnknown
	// Fields) zároveň odmieťa neznáme kľúče → 400 a prázdne telo → nil error.
	var req maintenanceRequest
	if !decodeMaintenanceBody(w, r, &req) {
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	state, err := s.maintenanceControl.SetMaintenance(r.Context(), enabled)
	if err != nil {
		writeInternalError(w, "maintenance")
		return
	}
	writeJSON(w, http.StatusOK, maintenanceDTO{Maintenance: maintenanceStateDTO(state)})
}

// decodeMaintenanceBody — VOLITEĽNÉ telo maintenance + syntaktická validácia
// (decodeOptionalJSON: absent ⇒ ok, present ⇒ DisallowUnknownFields ⇒ neznáme
// kľúče 400). Rovnaký režim ako flowack decodeOptionalJSON, iný hint.
func decodeMaintenanceBody(w http.ResponseWriter, r *http.Request, req *maintenanceRequest) bool {
	if err := decodeOptionalJSON(w, r, req); err != nil {
		writeProblem(w, http.StatusBadRequest, adminErrInvalidBody, err.Error(),
			[]fieldError{{Field: "body", Hint: `empty body or {"enabled": true}`}})
		return false
	}
	return true
}

// ---- GET /api/v1/admin/usage -------------------------------------------------

// UsageReport — agregát spotreby tokenov (E-04, frozen-spec scope item 9). Tri
// granularity zrkadlia statsResponse (readapi.go): per deň (Days), per model
// (ByModel), posledné finished investigácie (Recent). Pole za poľom, snake_case
// v DTO; token_cost int64, finished_at *time (null = ešte nedokončené).
type UsageReport struct {
	Days    []UsageDay
	ByModel []UsageModel
	Recent  []UsageRecent
}

// UsageDay — spotreba tokenov za jeden kalendárny deň (deň = finished_at, UTC).
type UsageDay struct {
	Date   string
	Tokens int64
}

// UsageModel — spotreba tokenov za jeden model (agent+verifier dohromady,
// model = meno modelu).
type UsageModel struct {
	Model  string
	Tokens int64
}

// UsageRecent — posledná dokončená investigácia (E-04 riadok: investigation id,
// agent_model, verifier_model, token_cost, finished_at). FinishedAt nil = ešte
// nedokončená (finished_at SQL NULL).
type UsageRecent struct {
	InvestigationID string
	AgentModel      string
	VerifierModel   string
	Tokens          int64
	FinishedAt      *time.Time
}

// usageReportDTO — 200 telo GET admin/usage ({days[], by_model[], recent[]}).
type usageReportDTO struct {
	Days    []usageDayDTO    `json:"days"`
	ByModel []usageModelDTO  `json:"by_model"`
	Recent  []usageRecentDTO `json:"recent"`
}

type usageDayDTO struct {
	Date   string `json:"date"` // YYYY-MM-DD (UTC), rovnaká dlaždica ako statsDayLayout
	Tokens int64  `json:"tokens"`
}

type usageModelDTO struct {
	Model  string `json:"model"`
	Tokens int64  `json:"tokens"`
}

type usageRecentDTO struct {
	InvestigationID string `json:"investigation_id"`
	AgentModel      string `json:"agent_model"`
	VerifierModel   string `json:"verifier_model"`
	Tokens          int64  `json:"tokens"`
	FinishedAt      string `json:"finished_at,omitempty"` // RFC 3339 UTC; nil ⇒ omitempty
}

// handleAdminUsage — GET /api/v1/admin/usage (admin, frozen-spec S6).
// protectRead(LevelAdmin) rieši RBAC v routes() (server.go); tu: (1) ?days=
// optional positive int 1..90 default 30 (out-of-range → 422, ne-integer → 400);
// (2) seam Usage(days) → report → DTO. Chyba seamu = 500 (writeInternalError).
func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	days, derr := parseUsageDays(r.URL.Query().Get("days"))
	if derr != nil {
		writeUsageDaysError(w, derr)
		return
	}
	report, err := s.usageReader.Usage(r.Context(), days)
	if err != nil {
		writeInternalError(w, "usage")
		return
	}
	writeJSON(w, http.StatusOK, toUsageReportDTO(report))
}

// usageDaysHint — hint pre ?days= (sonar S1192: jeden zdroj textu).
const usageDaysHint = "positive integer 1..90, default 30"

// usageDaysError — ?days= validácia: malformed (nie celé číslo) = 400,
// out-of-range (celé číslo mimo 1..90) = 422 (frozen-spec usage kontrakt:
// rozsah → 422 nie 400, rovnaký dôvod ako runtime max_concurrent → 422 — tvar
// správny, zlyháva až hranica; ne-integer → 400, lebo vstup sa nedá čítať).
type usageDaysError struct {
	status int
	detail string
}

// parseUsageDays — ?days= → počet dní (default 30 keď absent; rovnaké pravidlo
// prázdneho parametra ako parseReadLimit, readapi.go:188). *usageDaysError nesie
// HTTP status (400 malformed / 422 out-of-range) priamo, aby handler vedel rozlíšiť
// bez porovnávania textu chyby.
func parseUsageDays(raw string) (int, *usageDaysError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return usageDaysDefault, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, &usageDaysError{status: http.StatusBadRequest,
			detail: fmt.Sprintf("days must be an integer, got %q", raw)}
	}
	if n < 1 || n > usageDaysMax {
		return 0, &usageDaysError{status: http.StatusUnprocessableEntity,
			detail: fmt.Sprintf("days must be an integer 1..%d, got %d", usageDaysMax, n)}
	}
	return n, nil
}

// writeUsageDaysError — mapovanie usageDaysError na HTTP (400 malformed / 422
// out-of-range, frozen-spec usage kontrakt).
func writeUsageDaysError(w http.ResponseWriter, e *usageDaysError) {
	writeProblem(w, e.status, "invalid days", e.detail,
		[]fieldError{{Field: "days", Hint: usageDaysHint}})
}

// toUsageReportDTO — UsageReport → usageReportDTO. make(...) garantuje always
// non-nil slice (LLM-friendly konvencia §2.7.2, konzument iteruje bez null
// kontroly — rovnaký dôvod ako newListEnvelope, readapi.go:167),FinishedAt nil ⇒
// omitempty (nedokončená investigácia).
func toUsageReportDTO(r UsageReport) usageReportDTO {
	days := make([]usageDayDTO, 0, len(r.Days))
	for _, d := range r.Days {
		days = append(days, usageDayDTO(d))
	}
	byModel := make([]usageModelDTO, 0, len(r.ByModel))
	for _, m := range r.ByModel {
		byModel = append(byModel, usageModelDTO(m))
	}
	recent := make([]usageRecentDTO, 0, len(r.Recent))
	for _, e := range r.Recent {
		item := usageRecentDTO{
			InvestigationID: e.InvestigationID,
			AgentModel:      e.AgentModel,
			VerifierModel:   e.VerifierModel,
			Tokens:          e.Tokens,
		}
		if e.FinishedAt != nil {
			item.FinishedAt = rfc3339UTC(*e.FinishedAt)
		}
		recent = append(recent, item)
	}
	return usageReportDTO{Days: days, ByModel: byModel, Recent: recent}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
