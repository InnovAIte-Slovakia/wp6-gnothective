// Kontraktové testy Idempotency-Key middleware (S8, requirement
// §2 E-15).
//
// Fake seam nie je odpovedový automat, ale malá E-15 úschovňa: drží riadky
// (claim, response_hash, expires_at) a rozhoduje podľa nich. Dôvod: testy then
// merajú SÉMANTIKU okna (expirácia, in-flight, dokončený claim) a nie len to,
// že fake vrátil predprijatú odpoveď.
//
// Dôležité merané veličiny sú dve: HTTP odpoveď a POČET volaní core
// (ctl.calls). Práve ten druhý pohľad dokazuje claim-before-process — 409
// odpovede musia mat nula mutácií.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// errIdemStore — vynútená chyba seamu (dostupnosť perzistencie, nie logika).
var errIdemStore = errors.New("idempotency store down")

// idemRow — riadok E-15 v pamäti: claim + voliteľný hash + expirácia.
type idemRow struct {
	endpoint     string
	subject      string
	responseHash string
	hasHash      bool
	expiresAt    time.Time
}

// fakeIdemStore — IdempotencyStore nad mapou, mutexom chránené (test beží
// s -race a wrapper píše z tej istej goríny, ale chránime aj budúce paralelne).
type fakeIdemStore struct {
	mu        sync.Mutex
	rows      map[string]idemRow
	now       func() time.Time
	claims    []string // kľúče claimov v poradí (audit volaní)
	ttls      []time.Duration
	completes []struct{ key, subject, hash string }

	claimErr    error // chybná vetva: claim zlyhá (→ 503)
	completeErr error // chybná vetva: Complete zlyhá (→ claim ostáva in-flight)
}

func newFakeIdemStore() *fakeIdemStore {
	return &fakeIdemStore{
		rows: map[string]idemRow{},
		now:  func() time.Time { return time.Date(2026, 9, 8, 10, 0, 0, 0, time.UTC) },
	}
}

// seed — vloží existujúci riadok (test expirácie aj in-flight stavu).
func (f *fakeIdemStore) seed(key, subject, endpoint string, hash string, expiresAt time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[key+"|"+subject] = idemRow{
		endpoint: endpoint, subject: subject, responseHash: hash,
		hasHash: hash != "", expiresAt: expiresAt,
	}
}

func (f *fakeIdemStore) Claim(_ context.Context, key, subject, endpoint string,
	ttl time.Duration) (ClaimResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.claims = append(f.claims, key)
	f.ttls = append(f.ttls, ttl)
	if f.claimErr != nil {
		return ClaimResult{}, f.claimErr
	}

	id := key + "|" + subject
	row, exists := f.rows[id]
	// Aktívny claim = existuje, neexpiroval a ešte nemá hash → in-flight;
	// hash nastavený → completed. Expirovaný riadok sa prepíše (upsert).
	if exists && f.now().Before(row.expiresAt) {
		if row.hasHash {
			return ClaimResult{Status: ClaimCompleted, ResponseHash: row.responseHash}, nil
		}
		return ClaimResult{Status: ClaimPending}, nil
	}
	f.rows[id] = idemRow{endpoint: endpoint, subject: subject, expiresAt: f.now().Add(ttl)}
	return ClaimResult{Status: ClaimClaimed}, nil
}

func (f *fakeIdemStore) Complete(_ context.Context, key, subject, responseHash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.completes = append(f.completes, struct{ key, subject, hash string }{key, subject, responseHash})
	if f.completeErr != nil {
		return f.completeErr
	}
	id := key + "|" + subject
	row, ok := f.rows[id]
	if !ok {
		return storeLikeNotFound()
	}
	row.hasHash, row.responseHash = true, responseHash
	f.rows[id] = row
	return nil
}

// storeLikeNotFound — napodobňuje ErrNotFound po purgu (riadok zmizol).
func storeLikeNotFound() error { return errors.New("store: record not found") }

// dropHash — zo riadku odstráni response_hash, teda dokončený claim sa vráti do
// stavu in-flight (claim existuje, odpoveď ešte nezahashovaná). Map value je
// negatebný priamo, preto metóda s čítaj-zápíš.
func (f *fakeIdemStore) dropHash(key, subject string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	id := key + "|" + subject
	row, ok := f.rows[id]
	if !ok {
		return
	}
	row.hasHash, row.responseHash = false, ""
	f.rows[id] = row
}

func (f *fakeIdemStore) claimCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.claims)
}

func (f *fakeIdemStore) completeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.completes)
}

func (f *fakeIdemStore) lastComplete() (string, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.completes) == 0 {
		return "", "", ""
	}
	last := f.completes[len(f.completes)-1]
	return last.key, last.subject, last.hash
}

// idemServer — montáž s inventárom, ack seam-om AJ dedup oknom; store = nil
// slúži na defaultnú vetvu (bez seamu sa middleware neaplikuje).
func idemServer(t *testing.T, store IdempotencyStore) (*Server, *ackCtlStub) {
	t.Helper()
	reader := &ackReaderStub{}
	ctl := newAckCtlStub(reader)
	opts := []ServerOption{
		WithFlowInventory(sampleInventory()),
		WithCursorHMACKey(testCursorKey),
		WithFlowAcks(reader, ctl),
	}
	if store != nil {
		opts = append(opts, WithIdempotencyStore(store))
	}
	return NewServer(domain.Config{Version: "test"}, opts...), ctl
}

// postKey — POST s voliteľnou hlavičkou Idempotency-Key.
func postKey(t *testing.T, h http.Handler, target, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// postKeyAuthz — POST s voliteľnou Idempotency-Key A Authorization (Bearer)
// hlavičkou. Umožňuje merať subject, ktorý identityFromRequest prečíta z
// montovaného authenticatora (requirement): s tokenom ⇒ reálny subject, bez neho ⇒
// anonymousSubject.
func postKeyAuthz(t *testing.T, h http.Handler, target, body, key, authz string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if authz != "" {
		req.Header.Set("Authorization", authz)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const ackTarget = "/api/v1/flows/prometheus_node_health/acknowledge"

// ---- defaultná vetva (pitfall note) --------------------------------------

// Bez hlavičky je to bežná mutácia: žiadny claim, žiadne Complete.
// — hlavička je VOLITEĽNÁ, dedup sa nediktuje klientovi.
func TestIdempotencyWithoutHeaderIsPassThrough(t *testing.T) {
	store := newFakeIdemStore()
	srv, ctl := idemServer(t, store)

	rec := postKey(t, srv, ackTarget, `{"ttl_hours": 24}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if store.claimCount() != 0 || store.completeCount() != 0 {
		t.Errorf("bez hlavičky prebehol claim/Complete (%d/%d), očakávam 0/0",
			store.claimCount(), store.completeCount())
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1", len(ctl.calls))
	}
}

// Bez seamu sa middleware neaplikuje ani pri hlavičke: endpoint je registrovaný
// (hlavička je voliteľná), dedup okno proste neexistuje (decision record).
func TestIdempotencyWithoutStoreIsPassThrough(t *testing.T) {
	srv, ctl := idemServer(t, nil)

	rec := postKey(t, srv, ackTarget, "", "k-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (bez seamu sa nesmie odmietnuť)", len(ctl.calls))
	}
}

// ---- claim-first a hash odpovede ------------------------------------------

// Prvý požiadavok s kľúčom: claim → mutácia → Complete s hashom tela. TTL aj
// endpoint aj subjekt sú časť kontraktu (PK E-15 je (key, subject)).
func TestIdempotencyFirstRequestClaimsAndRecordsHash(t *testing.T) {
	store := newFakeIdemStore()
	srv, ctl := idemServer(t, store)

	rec := postKey(t, srv, ackTarget, `{"ttl_hours": 48}`, "key-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(ctl.calls) != 1 {
		t.Fatalf("core volaní = %d, očakávam 1", len(ctl.calls))
	}
	if store.claimCount() != 1 {
		t.Fatalf("claimov = %d, očakávam 1", store.claimCount())
	}
	if store.ttls[0] != idempotencyWindow {
		t.Errorf("TTL = %v, očakávam %v (dedup okno 24 h, docs/02:429)", store.ttls[0], idempotencyWindow)
	}

	key, subject, hash := store.lastComplete()
	if key != "key-1" || subject != anonymousSubject {
		t.Errorf("Complete = (%q, %q), očakávam (key-1, %q)", key, subject, anonymousSubject)
	}
	want := sha256hex(rec.Body.String())
	if hash != want {
		t.Errorf("response_hash = %q, očakávam sha256(tela) %q", hash, want)
	}
	if len(hash) != hex.EncodedLen(sha256.Size) {
		t.Errorf("hash má %d znakov, očakávam %d (hex SHA-256)", len(hash), hex.EncodedLen(sha256.Size))
	}
}

// Endpoint je súčasť claimu: rovnaký kľúč na DVOCH mutáciách je jeden kľúč,
// teda druhá cesta padne na 409 (E-15 PK je (key, subject) — schéma nemenná).
func TestIdempotencySameKeyOnOtherEndpointIsConflict(t *testing.T) {
	store := newFakeIdemStore()
	srv, ctl := idemServer(t, store)

	if rec := postKey(t, srv, ackTarget, "", "shared-key"); rec.Code != http.StatusOK {
		t.Fatalf("acknowledge = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec := postKey(t, srv, "/api/v1/flows/prometheus_node_health/rearm", "", "shared-key")
	if rec.Code != http.StatusConflict {
		t.Fatalf("rearm s tým istým kľúčom = %d, očakávam 409", rec.Code)
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (druhá mutácia sa nesmie vykonať)", len(ctl.calls))
	}
}

// ---- duplikáty ------------------------------------------------------------

// In-flight duplikát: 409 s hintom „in progress" A ŽIADNA mutácia. To je
// celý zmysel claim-before-process.
func TestIdempotencyDuplicateWhileInFlightIs409(t *testing.T) {
	store := newFakeIdemStore()
	srv, ctl := idemServer(t, store)

	if rec := postKey(t, srv, ackTarget, "", "key-1"); rec.Code != http.StatusOK {
		t.Fatalf("prvý pokus = %d", rec.Code)
	}
	// Úmyselne bez Complete: riadok bez hasha = in-flight (Claim vráti Pending).
	store.dropHash("key-1", anonymousSubject)

	rec := postKey(t, srv, ackTarget, "", "key-1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplikát in-flight = %d, očakávam 409", rec.Code)
	}
	doc := decodeProblem(t, rec)
	wantFieldError(t, doc, "Idempotency-Key")
	if !strings.Contains(doc.Errors[0].Hint, "already in progress") {
		t.Errorf("hint = %q, očakávam „already in progress“", doc.Errors[0].Hint)
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (409 nesmie mutovať)", len(ctl.calls))
	}
}

// Dokončený claim v okne: 409 s iným hintom — replay tela vyžaduje rozšírenie
// E-15 (decision record: ukladanie tiel nad rámec response_hash; task ešte
// nepridelený — pôvodný hint odkazoval na requirement, ten bol read-only). Falošný
// replay by bol klamstvo (pravidlo žiadnej ilúzie).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertion realigned to the shipped hint — E-15 stays, while the ADR/task identifiers are now forbidden in served text and pinned as absent instead of required).
func TestIdempotencyDuplicateAfterCompletedIs409(t *testing.T) {
	store := newFakeIdemStore()
	srv, ctl := idemServer(t, store)

	if rec := postKey(t, srv, ackTarget, "", "key-1"); rec.Code != http.StatusOK {
		t.Fatalf("prvý pokus = %d", rec.Code)
	}
	rec := postKey(t, srv, ackTarget, "", "key-1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplikát po dokončení = %d, očakávam 409", rec.Code)
	}
	doc := decodeProblem(t, rec)
	wantFieldError(t, doc, "Idempotency-Key")
	if !strings.Contains(doc.Errors[0].Hint, "E-15") {
		t.Errorf("hint = %q, očakávam odkaz na E-15 rozšírenie", doc.Errors[0].Hint)
	}
	if strings.Contains(doc.Errors[0].Hint, "ADR-") || strings.Contains(doc.Errors[0].Hint, "T-6") {
		t.Errorf("hint = %q, servirvaný hint nesie internú referenciu (issue #386)", doc.Errors[0].Hint)
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1", len(ctl.calls))
	}
}

// Expirovaný claim (24 h okno vypršalo) sa MUSÍ dať prevziať: inak by dedup
// okno bolo trvalá zámka a klienci by po hodine nedokázali nič opakovať.
func TestIdempotencyExpiredClaimIsReclaimed(t *testing.T) {
	store := newFakeIdemStore()
	srv, ctl := idemServer(t, store)

	// Riadok expirovaný pred „teraz": in-flight davno nedokončil a okno vypršalo.
	store.seed("key-1", anonymousSubject, endpointFlowAcknowledge, "", store.now().Add(-time.Hour))

	rec := postKey(t, srv, ackTarget, "", "key-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expirovaný claim = %d, očakávam 200 (prevzatie), body = %s", rec.Code, rec.Body.String())
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (mutácia sa musí vykonať)", len(ctl.calls))
	}
	if store.completeCount() != 1 {
		t.Errorf("Complete = %d, očakávam 1", store.completeCount())
	}
}

// ---- chyby seamu ----------------------------------------------------------

// Nedostupná perzistencia dedup okna = 503 (kultúra flowack.go:261 — 503 nie
// 500, príčina je služba a klient má skúsiť znova) a ŽIADNA mutácia: bez
// claimu nemôžeme sľúbiť dedup, s kľúčom v hre by tiché pokračovanie
// umožnilo práve tú druhú mutáciu, pred ktorou kľúč chráni.
func TestIdempotencyStoreErrorIs503AndNoMutation(t *testing.T) {
	store := newFakeIdemStore()
	store.claimErr = errIdemStore
	srv, ctl := idemServer(t, store)

	rec := postKey(t, srv, ackTarget, "", "key-1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, očakávam 503", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "idempotency store unavailable" {
		t.Errorf("titulok = %q, očakávam idempotency store unavailable", doc.Title)
	}
	if len(ctl.calls) != 0 {
		t.Errorf("core volaní = %d, očakávam 0 (bez claimu sa nemutuje)", len(ctl.calls))
	}
}

// Complete zlyhá po odoslanej odpovedi: klient už má výsledok, teda status sa
// meniť nedá (200 ostáva). Dôsledok je zdokumentovaný a tu otestovaný —
// claim ostáva in-flight, duplikát dostane 409 a NIE druhú mutáciu.
func TestIdempotencyCompleteFailureKeepsClaimInFlight(t *testing.T) {
	store := newFakeIdemStore()
	store.completeErr = errIdemStore
	srv, ctl := idemServer(t, store)

	rec := postKey(t, srv, ackTarget, "", "key-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (odpoveď je na drôte, Complete zlyhanie ju nesmie meniť)", rec.Code)
	}
	rec = postKey(t, srv, ackTarget, "", "key-1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplikát po zlyhanom Complete = %d, očakávam 409 in-flight", rec.Code)
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1", len(ctl.calls))
	}
}

// Chyba 4xx sa tiež zaznamenáva (status < 500): duplikát zlého tela je
// deterministicky ten istý verdikt, teda kľúč je spotrebovaný — agent po
// oprave tela používa nový kľúč.
func TestIdempotencyRecordsRejectedRequestToo(t *testing.T) {
	store := newFakeIdemStore()
	srv, _ := idemServer(t, store)

	rec := postKey(t, srv, ackTarget, `{"ttl_hours": 0}`, "key-bad")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400", rec.Code)
	}
	if store.completeCount() != 1 {
		t.Errorf("Complete = %d, očakávam 1 (4xx sa registruje tiež)", store.completeCount())
	}
	_, _, hash := store.lastComplete()
	if hash == "" || hash != sha256hex(rec.Body.String()) {
		t.Errorf("hash 4xx = %q, očakávam sha256(tela problému)", hash)
	}
}

// ---- identityFromRequest (requirement): reálny subject z montovanej identity ------

// identityFromRequest reálna cesta (idempotency.go:194): request s montovaným
// authenticatorom + platný token ⇒ subject z IdentityFrom (skutočný subject z
// tokenu, NIE anonymousSubject); request bez overenej identity (authenticator
// nemontovaný, žiadny token) ⇒ fallback anonymousSubject. E-15 PK je (key,
// subject), preto je rozlíšenie „reálny subject vs anonymous" podstatné: dva
// operátory s tým istým kľúčom musia byť dve operácie.
func TestIdentityFromRequest_MountedAuth(t *testing.T) {
	k1 := newTestRSAKey(t, "kid-1")
	claims := baseClaims() // sub=user-123; ack route vyžaduje editor úroveň
	claims.RealmAccess.Roles = []string{"gnothective:editor"}
	jwks := newWarmedJWKS(t, fixedClock(), k1)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	store := newFakeIdemStore()
	// ack route sa registruje len s flowAck seamom (routes: s.flowAckCtl != nil),
	// preto tie isté optzie čo idemServer + authenticator + idempotency store.
	reader := &ackReaderStub{}
	ctl := newAckCtlStub(reader)
	srv := NewServer(domain.Config{Version: "test"},
		WithFlowInventory(sampleInventory()),
		WithCursorHMACKey(testCursorKey),
		WithFlowAcks(reader, ctl),
		WithAuthenticator(a),
		WithIdempotencyStore(store))
	editorToken := signRS256(t, k1, claims)

	rec := postKeyAuthz(t, srv, ackTarget, `{"ttl_hours":24}`, "key-1", "Bearer "+editorToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("ack s editor tokenom = %d, body = %s", rec.Code, rec.Body.String())
	}
	key, subject, _ := store.lastComplete()
	if key != "key-1" {
		t.Errorf("claimovaný kľúč = %q, očakávam key-1", key)
	}
	if subject == anonymousSubject {
		t.Fatalf("subject = anonymousSubject — montovaný authenticator nepreložil token na identitu")
	}
	if subject != "user-123" {
		t.Errorf("subject = %q, očakávam user-123 (skutočný subject z tokenu)", subject)
	}

	// Bez overenej identity (authenticator nemontovaný = nil-auth parita, žiadny
	// token) ⇒ identityFromRequest fallback na anonymousSubject.
	store2 := newFakeIdemStore()
	srv2, _ := idemServer(t, store2) // bez WithAuthenticator
	rec2 := postKeyAuthz(t, srv2, ackTarget, "", "key-2", "")
	if rec2.Code != http.StatusOK {
		t.Fatalf("ack bez authenticatora = %d", rec2.Code)
	}
	_, subject2, _ := store2.lastComplete()
	if subject2 != anonymousSubject {
		t.Errorf("subject bez identity = %q, očakávam %q (anonymousSubject fallback)", subject2, anonymousSubject)
	}
}

// Pomôcka: hex SHA-256 z reťazca (kanonické poradie bajtov tela).
func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 rem-c1 D-2/AC4: identityFromRequest unit test — montovaný authenticator + editor token ⇒ reálny subject z tokenu (nie anonymousSubject); bez identity ⇒ anonymousSubject fallback; postKeyAuthz helper)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
