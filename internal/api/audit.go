// Audit middleware (requirement §2.7.4/§4.4, F-607).
//
// Čo to rieši: každá mutácia (POST/PUT/DELETE) sa musí zapísať do audit_log
// (subject + email + rola + endpoint + hash payloadu + mutácia) SKÔR, než sa
// mutácia vykoná (pre-write, D2). Chyba perzistencie auditu = 503 a mutácia sa
// NEVYKONÁ (fail-closed: žiadna mutácia bez auditu, requirement AK).
//
// Vrstenie (frozen-spec D6): audit je VNÚTRI protectMutating reťazca, najbližšie
// handleru (auth → ratelimit → idem → AUDIT → handler). Replayed (409) požiadavky
// teda padajú v idempotency vrstve SKÔR než audit, takže nevyprodukujú audit záznam
// (AC4). Audit preto obalí handler PRVÝ (beží ako posledný pred handlerom) a idem
// ho obalí až potom — poradie wrapping je opačné ako poradie behu.
//
// Seam (§4.5): api NESMIE importovať store. AuditStore je definovaný TU
// (konzumentom) a implementáciu nasadí kompozičný koreň (cmd/gnothective) adaptérom
// nad store.AuditRepository — rovnaký režim ako IdempotencyStore/FlowInventory.
//
// nil-seam parita: rovnako ako idem — nenasadený seam (WithAuditStore nezvolaný,
// s.audit == nil) = middleware sa neaplikuje, mutačné route prejdú bez auditu
// (open správanie; unit testy v balíku prechádzajú nezmenené). Fail-closed (AC2)
// platí pre NAMONTOVANÝ seam, ktorého Create zlyhá = 503 (nie pre nil seam).
// Binárka nasadzuje audit vždy, keď má DB (main.go wire nad poolom), teda v
// produkcii je každá mutácia auditovaná; nil = len test/minimálna montáž.
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AuditEntry — jeden audit záznam mutácie (E-14 audit_log riadok). PayloadHash
// je sha256 tela vo formáte "sha256:<hex>" (D3); Mutation je HTTP metóda
// (POST/PUT/DELETE). Subject/Email/Role niesť overenú identitu (D5): žiadna
// identita ⇒ subject "anonymous", email prázdny, rola "guest". ID (UUIDv7
// kanonický text) a Ts (čas auditu) generuje kompozičný koreň (cmd adaptér) a
// nesie ich čítací pohľad GET /api/v1/admin/audit (S3).
type AuditEntry struct {
	ID          string
	Ts          time.Time
	Subject     string
	Email       string
	Role        string
	Endpoint    string
	Mutation    string
	PayloadHash string
}

// AuditStore — úzky seam audit_log, deklarovaný konzumentom (api). Implementáciu
// dodáva kompozičný koreň nad store.AuditRepository (E-14). Create je mutačný
// zásah (pre-write pred handlerom, D2); ListRecent je čítací pohľad pre GET
// api/v1/admin/audit (requirement S3).
//
// ListRecent berie limit (S3) a after-kurzor (*ReadCursor, ts DESC, id keyset —
// rovnaká dvojica ako readapi ReadCursor). Kurzorovú pagináciu NEnavrhujeme
// znova: handler aj adaptér RECYKLUJÚ existujúcu platformu (cursormac.go
// encode/decode + readapi.go decodeReadCursor/encodeKeysetPosition/
// nextCursorPtr/newListEnvelope) a store KeysetCursor (repo_readapi.go:37).
// Prázdny after = prvá strana.
type AuditStore interface {
	Create(ctx context.Context, entry AuditEntry) error
	ListRecent(ctx context.Context, limit int32, after *ReadCursor) ([]AuditEntry, error)
}

// WithAuditStore — nasadí audit seam na mutačné route (requirement S2). Bez nasadenia
// sa middleware neaplikuje: mutačné route prejdú bez auditu (nil = nemontované,
// rovnaká seam-kultúra ako WithIdempotencyStore/WithAuthenticator — open parita,
// preto unit testy v balíku prechádzajú nezmenené).
func WithAuditStore(audit AuditStore) ServerOption {
	return func(s *Server) { s.audit = audit }
}

// auditEntry — obal mutujúceho handlera: prečítaj (orezané) telo → zahashuj →
// vlož audit záznam SKÔR než handler (pre-write, D2).
//
// Poradie, ktoré musí ostať: (1) prečítaj telo REZANÉ http.MaxBytesReader
// (vonkajší backstop = ackBodyLimit, 4 KiB — najväčší existujúci strop mutujúceho
// endpointu, muteRuleBodyLimit je rovnaký; handler-side limit ostáva autoritatívny,
// audit ho len dopĺňa, nie obchádza) a rewindni ho; (2) sha256 tela; (3) Create =
// chyba seamu = 503 (kultúra idempotency.go:130 / flowack.go:261 — nedostupná
// perzistencia nie je 500) a handler sa NEVYKONÁ (fail-closed, AC2); (4) Create
// OK → handler (over-audit pri neskoršom handler-4xx je zdokumentovaný tradeoff,
// D2). Prekročenie stropu tela = ReadAll zlyhá → audit sa NEvloží (žiadna mutácia,
// fail-closed) a vráti sa 413 (ISS-1/L1: bez rezu by validný-token klient mohol
// streamovať neviazané telo a celé by sa nabufferovalo do pamäti).
func (s *Server) auditEntry(next http.Handler, endpoint string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Pre-read REZANÝ MaxBytesReader: telo potrebujeme dvakrát (hash + handler),
		// preto ho bufferujeme (na rozdiel od statusHashingWriter), ale nerezaný
		// ReadAll by bola memory-amplifikácia (ISS-1). http.MaxBytesReader(w, …)
		// posiela w, aby server po prekročení stropu uzavrel spojenie (flowack.go:231).
		// Iba prekročenie stropu (*http.MaxBytesError) tu mapujeme na 413 bez auditu
		// aj handlera; ostatné chyby čítania (prerušené spojenie) nechávame na handleri
		// ako predtým (L2 nerozširujeme) — rewindneme čo sme stihli prečítať.
		buf, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ackBodyLimit))
		if mbe, ok := err.(*http.MaxBytesError); ok {
			writeProblem(w, http.StatusRequestEntityTooLarge, "request body too large",
				fmt.Sprintf("request body exceeds the %d byte limit", mbe.Limit), nil)
			return
		}
		// Rewind pre handler: io.NopCloser(bytes.NewReader(buf)). Handlerov vlastný
		// http.MaxBytesReader(w, r.Body, ackBodyLimit) funguje nad bytes.Reader, teda
		// limit sa vynúti aj na druhý prechod (kompozícia, nie obídenie — flowack.go:231);
		// keďže oba stropy sú rovnaké (4 KiB), pre telá ≤ cap ostáva handler-side limit
		// autoritatívny a audit-rewind do neho nezasahuje.
		r.Body = io.NopCloser(bytes.NewReader(buf))

		// sha256 tela vo formáte sha256:<hex> (D3; prázdne telo ⇒ hash prázdnych
		// bajtov). hash.Write chybu nevracia, ale errcheck vyžaduje explicitné
		// zahodenie návratu (_, _ =, pitfall note) — rovnaká kultúra ako
		// statusHashingWriter.Write (idempotency.go:182).
		h := sha256.New()
		_, _ = h.Write(buf)

		// subject/email/rola z overenej identity (D5, IdentityFrom, U5); žiadna
		// identita ⇒ subject fallback anonymousSubject (D5 — ten istý fallback ako
		// identityFromRequest, idempotency.go:194) a prázdne email, rola =
		// Level.String() ("guest").
		id := IdentityFrom(r.Context())
		subject := strings.TrimSpace(id.Subject)
		if subject == "" {
			subject = anonymousSubject
		}
		entry := AuditEntry{
			Subject:     subject,
			Email:       id.Email,
			Role:        id.Level.String(),
			Endpoint:    endpoint,
			Mutation:    r.Method,
			PayloadHash: "sha256:" + hex.EncodeToString(h.Sum(nil)),
		}

		// INSERT SKÔR než handler (pre-write, D2): chyba seamu = nedostupná
		// perzistencia = 503 nie 500 a handler sa NEVYKONÁ (fail-closed, AC2 —
		// žiadna mutácia bez auditu). Handler-4xx po úspešnom inserte je over-audit
		// (entry ostáva pre nevykonanú mutáciu) — zdokumentovaný tradeoff (D2).
		if err := s.audit.Create(r.Context(), entry); err != nil {
			writeProblem(w, http.StatusServiceUnavailable, "audit store unavailable", err.Error(), nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- GET /api/v1/admin/audit (requirement S3, D4) --------------------------------

// auditCursorFP — fixný odtlačok GET /api/v1/admin/audit: endpoint nemá filtre
// (OpenAPI kontrakt: Limit+Cursor only, frozen-spec MUST NOT subject/from/to),
// poradie je fixné ts DESC, id (store ORDER BY, research U3). Odtlačok viaže túto
// konkrétnu množinu, takže cudzí alebo sfalšovaný kurzor inej cesty padne na
// scope-chybu (writeCursorError 400) — rovnaká kultúra ako investigationsCursorFP.
func auditCursorFP() string {
	return "sort=-ts,id"
}

// auditItem — JSON pohľad audit záznamu v obálke GET /api/v1/admin/audit
// (D4: id, ts, subject, email, rola, endpoint, mutation, payload_hash). Ts je
// RFC 3339 UTC (nano) — kanonický tvar času naprieč celým kontraktom.
type auditItem struct {
	ID          string `json:"id"`
	Ts          string `json:"ts"`
	Subject     string `json:"subject"`
	Email       string `json:"email"`
	Role        string `json:"role"`
	Endpoint    string `json:"endpoint"`
	Mutation    string `json:"mutation"`
	PayloadHash string `json:"payload_hash"`
}

// toAuditItem — AuditEntry → auditItem. Čistá funkcia bez chyby (rovnaký dôvod
// ako pageItems convertory): ID je kanonický UUID text, Ts RFC 3339 UTC.
func toAuditItem(e AuditEntry) auditItem {
	return auditItem{
		ID:          e.ID,
		Ts:          e.Ts.UTC().Format(time.RFC3339Nano),
		Subject:     e.Subject,
		Email:       e.Email,
		Role:        e.Role,
		Endpoint:    e.Endpoint,
		Mutation:    e.Mutation,
		PayloadHash: e.PayloadHash,
	}
}

// handleAdminAudit — GET /api/v1/admin/audit (requirement S3, D4). RBAC rieši
// protectRead(…, LevelAdmin) v routes() (server.go); tu je len čítací pohľad:
// guard → limit (1..200, default 50) → kurzor (overenie podpisu + odtlačku) →
// seam ListRecent(limit+1 sentinel) → obálka {items[], next_cursor,
// total_estimate, _links}. Kurzorová paginácia je celá RECYKLOVANÁ platforma
// (cursormac/readapi), store seek cez KeysetCursor — žiadna nová schéma.
func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	if !s.cursorGuard(w) {
		return
	}
	limit, err := parseReadLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeValidationProblem(w, "limit", err.Error(), hintLimitRange)
		return
	}
	fp := auditCursorFP()
	after, err := s.decodeReadCursor(r.URL.Query().Get("cursor"), fp)
	if err != nil {
		writeCursorError(w, err)
		return
	}
	// limit+1 sentinel: seam vráti o riadok viac, než je strana ⇒ ďalšia strana
	// existuje (pravdivý koniec = bez next_cursor, readhandlers.go:174 doktrína).
	rows, err := s.audit.ListRecent(r.Context(), int32(limit+1), after) // #nosec G115 -- limit+1 ∈ <2,201> ⊂ int32 (parseReadLimit clamp 1..200, readapi.go:188-204); konverzia nemôže pretiecť, potlačenie zdokumentované (kultúra 97826f1)
	if err != nil {
		writeInternalError(w, "audit list")
		return
	}
	page, hasMore := pageFromSentinel(rows, limit)
	items := pageItems(page, toAuditItem)
	lastPos := lastRowKeysetPosition(hasMore, page, func(e AuditEntry) string {
		return encodeKeysetPosition(e.Ts, e.ID)
	})
	next, ok := s.nextCursorPtr(hasMore, lastPos, fp)
	if !ok {
		writeInternalError(w, "audit next cursor encode")
		return
	}
	writeJSON(w, http.StatusOK, newListEnvelope(items, listTotalEstimate(len(page), hasMore), next,
		"/api/v1/admin/audit"+selfQuery(r)))
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo, used model litellm/ornith-1.5 (#46 requirement remediation-1 L1 ISS-1: auditEntry pre-read bounded — io.ReadAll(http.MaxBytesReader(w, r.Body, ackBodyLimit)); cap-exceedance *http.MaxBytesError → 413 problem+json, no audit insert/handler; non-cap read errors preserved; comment audit.go:79-111 corrected)
