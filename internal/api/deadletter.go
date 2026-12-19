// deadletter.go — DLQ prehľad pre admina (requirement
// §14 GAP-7, §2 E-17, §2.10 bod 8).
//
// Čo to rieši: dead_letter (E-17) bol do #176 write-only čierna diera —
// zahodené investigations (po vyčerpanom auto-retry alebo netranzientnom
// budgete) videl operátor len cez psql. GET /api/v1/admin/dead-letters je
// admin (vrstva 3) ČÍTACÍ pohľad nad ListRecent (ORDER BY failed_at DESC, id):
// bez kurzora (repo metóda kurzor nemá — vedomé, žiadna nová store metóda),
// limit 1..100 default 20 (issue kontrakt; zámerne INÉ než read-api default
// 50/200 — DLQ je operátorské „posledných N zlyhaní", nie kursorovaný feed).
//
// Vrstvenie (§4.5): seam deklaruje konzument (api — nesmie importovať
// store); implementáciu (store.DeadLetterRepository.ListRecent) nasadzuje
// kompozičný koreň cmd/gnothective adaptérom. nil seam ⇒ route sa
// NEREGISTRUJE ⇒ 404 (rovnaká seam-kultúra ako admin/audit a admin/usage).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// deadLettersDefaultLimit / deadLettersMaxLimit — kontraktné hranice ?limit=
// GET /api/v1/admin/dead-letters (S1: „limit 1..100, default 20").
// Hranice sú záväzné z issue, nie prevzaté z read-api (defaultReadLimit 50 /
// maxReadLimit 200, readapi.go) — explicitná hodnota mimo rozsahu je validačná
// chyba, nie tichá defaulta (fail-fast requirement, rovnaké pravidlo ako
// parseReadLimit).
const (
	deadLettersDefaultLimit = 20
	deadLettersMaxLimit     = 100
)

// deadLettersLimitHint — jediný zdroj hintu pre 400 (go:S1192: text na dvoch
// miestach — parsery aj hint konštanta).
const deadLettersLimitHint = "integer 1..100, default 20"

// DeadLetterEntry — api pohľad jedného DLQ riadku (E-17). Payload je JSON
// snapshot investigácie (investigation_id, cluster_id, stall_reason, attempt,
// started_at — investigate.deadLetterPayload) ako surové JSON bajty: api ho
// neinterpretuje, len forwarduje (jsonb NOT NULL ⇒ vždy validné JSON; obrana
// v toDeadLetterItem drží serializáciu aj pre testovacie faky).
type DeadLetterEntry struct {
	ID         string
	EntityType string
	EntityID   string
	Reason     string
	Attempts   int32
	FailedAt   time.Time
	Payload    []byte
}

// DeadLetterReader — úzky čítací seam DLQ (deklarovaný konzumentom
// §4.5). Implementáciu dodá kompozičný koreň adaptérom nad
// store.DeadLetterRepository.ListRecent (E-17). Port je zámerne bez kurzora:
// repo metóda kurzor nepodporuje (kurzor nevyžaduje) — predstierať
// keyset by bolo klamstvo o stránkovaní, ktoré neexistuje.
type DeadLetterReader interface {
	ListRecent(ctx context.Context, limit int32) ([]DeadLetterEntry, error)
}

// WithDeadLetterReader — nasadí čítací DLQ seam a ZAREGISTRUJE GET
// api/v1/admin/dead-letters (requirement S1). Bez nasadenia sa route NEREGISTRUJE
// (404, rovnaká seam-kultúra ako WithAuditStore/WithUsageReader).
func WithDeadLetterReader(r DeadLetterReader) ServerOption {
	return func(s *Server) { s.deadLetters = r }
}

// DeadLetterRequeuer — mutačný seam DLQ requeue (requirement S2)
// výhradne manuálne rozhodnutie operátora (GUI admin akcia; requeue NIE je
// agent tool). Implementáciu (RequeueDeadLetter nad store bridge) nasadzuje
// kompozičný koreň; nil seam ⇒ requeue route sa NEREGISTRUJE ⇒ 404 (rovnaká
// seam-kultúra ako deadLetters). DLQ riadok po requeue OSTÁVA (forenzný
// záznam — resetuje sa len attempts; žiadny auto-Delete, žiadna auto-requeue
// slučka, žiadny SMTP — NON-goals).
type DeadLetterRequeuer interface {
	RequeueDeadLetter(ctx context.Context, id string) error
}

// ErrDeadLetterNotRequeueable — seam hlási, že DLQ id neexistuje ALEBO
// investigation nie je v stave failed („409 non-existent").
// Klient dostane jednu nerozlíšenú 409 (bez interných detailov); iné chyby
// seamu ⇒ 500 (mapping v handleroch).
var ErrDeadLetterNotRequeueable = errors.New("dead letter cannot be requeued")

// WithDeadLetterRequeuer — nasadí mutačný DLQ seam a ZAREGISTRUJE GUI requeue
// route POST /admin/dead-letters/{id}/requeue (requirement S2; API POST na ten istý
// seam pridáva S3). Bez nasadenia sa route NEREGISTRUJE (404).
func WithDeadLetterRequeuer(r DeadLetterRequeuer) ServerOption {
	return func(s *Server) { s.deadLetterRequeuer = r }
}

// endpointAdminDeadLetterRequeue — idempotency endpoint-identifikátor mutácie
// (PK (key, subject, endpoint)) pre POST requeue route (requirement S3
// AK-3). Vlastný const blok: identifikátor patrí obsahovo k DLQ feature;
// spoločný blok idempotency.go by pridanie preformátovalo (gofmt alignment).
const endpointAdminDeadLetterRequeue = "POST /api/v1/admin/dead-letters/{id}/requeue"

// ---- GET /api/v1/admin/dead-letters (requirement S1, AK-1) ------------------------

// deadLetterItem — JSON pohľad DLQ riadku v obálke {items[], next_cursor,
// total_estimate, _links} (rovnaká obálka ako admin/audit, readapi.go).
// FailedAt je RFC 3339 UTC (kanonický tvar času naprieč kontraktom); Payload
// je vložený ako JSON objekt (nie escapovaný reťazec) — konzument vidí
// forenzný snapshot priamo.
type deadLetterItem struct {
	ID         string          `json:"id"`
	EntityType string          `json:"entity_type"`
	EntityID   string          `json:"entity_id"`
	Reason     string          `json:"reason"`
	Attempts   int32           `json:"attempts"`
	FailedAt   string          `json:"failed_at"`
	Payload    json.RawMessage `json:"payload"`
}

// toDeadLetterItem — DeadLetterEntry → deadLetterItem (čistá funkcia, rovnaký
// režim ako toAuditItem). Prázdny/nevalidný payload (mimo jsonb NOT NULL
// reality, obrana pre faky) → {} — serializácia obálky sa nesmie zľomiť na
// jednom poškodenom riadku (úprimná degradácia jedného poľa, nie 500 celého
// zoznamu).
func toDeadLetterItem(e DeadLetterEntry) deadLetterItem {
	payload := json.RawMessage(e.Payload)
	if len(payload) == 0 || !json.Valid(payload) {
		payload = json.RawMessage(`{}`)
	}
	return deadLetterItem{
		ID:         e.ID,
		EntityType: e.EntityType,
		EntityID:   e.EntityID,
		Reason:     e.Reason,
		Attempts:   e.Attempts,
		FailedAt:   rfc3339UTC(e.FailedAt),
		Payload:    payload,
	}
}

// parseDeadLettersLimit — ?limit= GET dead-letters (1..100, default 20; issue
// #176 S1). Prázdny parameter = defaulta (rovnaké pravidlo ako parseReadLimit,
// readapi.go); explicitná hodnota mimo rozsahu alebo nečíselná = chyba (400,
// nie tichý clamp — fail-fast requirement).
func parseDeadLettersLimit(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return deadLettersDefaultLimit, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("limit must be an integer, got %q", raw)
	}
	if n < 1 || n > deadLettersMaxLimit {
		return 0, fmt.Errorf("limit must be 1..%d, got %d", deadLettersMaxLimit, n)
	}
	return n, nil
}

// handleAdminDeadLetters — GET /api/v1/admin/dead-letters (requirement S1, AK-1).
// RBAC rieši protectRead(…, LevelAdmin) v routesAdmin (server.go): viewer aj
// editor → 403, admin → 200 (RBAC matica). Tu je len čítací pohľad:
// (1) ?limit= 1..100 default 20 (mimo → 400 RFC 9457 s hintom);
// (2) seam ListRecent(limit+1 sentinel) → pravdivý total_estimate;
// (3) obálka items[] (always non-nil) + next_cursor null (kurzor neexistuje —
// repo ho nepodporuje; obálka to hovorí pravdivo, rovnaká doktrína ako
// readhandlers.go:174 „pravdivý koniec = bez next_cursor").
func (s *Server) handleAdminDeadLetters(w http.ResponseWriter, r *http.Request) {
	limit, err := parseDeadLettersLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), deadLettersLimitHint)
		return
	}
	rows, err := s.deadLetters.ListRecent(r.Context(), int32(limit+1)) // #nosec G115 -- limit ∈ <1,101> ⊂ int32 (parseDeadLettersLimit clamp 1..100); konverzia nemôže pretiecť, potlačenie zdokumentované (kultúra 97826f1, mirror audit.go:214).
	if err != nil {
		writeInternalError(w, "dead letters list")
		return
	}
	page, hasMore := pageFromSentinel(rows, limit)
	items := make([]deadLetterItem, 0, len(page))
	for _, e := range page {
		items = append(items, toDeadLetterItem(e))
	}
	writeJSON(w, http.StatusOK, newListEnvelope(items, listTotalEstimate(len(page), hasMore),
		nil, "/api/v1/admin/dead-letters"+selfQuery(r)))
}

// ---- POST /api/v1/admin/dead-letters/{id}/requeue (requirement S3, AK-3) ----------

// deadLetterRequeueResponse — telo 200 POST requeue (requirement S3): id = DLQ
// riadok, ktorý OSTÁVA (forenzný záznam); requeued = potvrdenie
// prebehnutej mutácie (investigation je queued, attempt resetovaný na 1).
type deadLetterRequeueResponse struct {
	ID       string `json:"id"`
	Requeued bool   `json:"requeued"`
}

// handleAdminDeadLetterRequeue — POST /api/v1/admin/dead-letters/{id}/requeue
// (requirement S3, AK-3): manuálne rozhodnutie operátora vrátiť zahodenú
// investigáciu do fronty (NIE agent tool —). RBAC + audit_log +
// Idempotency-Key rieši reťazec protectMutating(…, LevelAdmin) v routesAdmin
// (auth → ratelimit → idem → audit → handler): 2× ten istý kľúč ⇒ druhá
// požiadavka padá v idem (409, claim-before-mutation) ⇒ vykonaný je práve
// JEDEN requeue (AK-3). id = DLQ riadok (pathCanonicalID ⇒ 400 mimo UUID).
// Úspech ⇒ 200 {id, requeued: true}; ErrDeadLetterNotRequeueable (neznáme id
// alebo investigation not failed) ⇒ 409 RFC 9457; iná chyba ⇒ 500.
func (s *Server) handleAdminDeadLetterRequeue(w http.ResponseWriter, r *http.Request) {
	id, canonOK := pathCanonicalID(w, r)
	if !canonOK {
		return // 400 už zapísané (nekanonický UUID)
	}
	if s.deadLetterRequeuer == nil {
		// Seam nenasadený: route by sa ani neregistrovala (routesAdmin gating),
		// defensively — úprimná absencia schopnosti, nie tichá 404.
		writeInternalError(w, "dead letter requeue")
		return
	}
	if err := s.deadLetterRequeuer.RequeueDeadLetter(r.Context(), id); err != nil {
		if errors.Is(err, ErrDeadLetterNotRequeueable) {
			writeProblem(w, http.StatusConflict, "dead letter cannot be requeued",
				"unknown dead letter id or investigation not failed", nil)
			return
		}
		writeInternalError(w, "dead letter requeue")
		return
	}
	writeJSON(w, http.StatusOK, deadLetterRequeueResponse{ID: id, Requeued: true})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S2: DeadLetterRequeuer mutačný seam + ErrDeadLetterNotRequeueable (409: neznáme id ALEBO investigation not failed, nerozlíšené) + WithDeadLetterRequeuer — requeue je manuálne rozhodnutie operátora, DLQ riadok ostáva)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: endpointAdminDeadLetterRequeue + handleAdminDeadLetterRequeue (200 {id,requeued:true}, 409 ErrDeadLetterNotRequeueable, 400 pathCanonicalID) + deadLetterRequeueResponse DTO)
