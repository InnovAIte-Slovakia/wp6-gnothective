// Kontraktové testy audit middleware (S2, requirement
// §2.7.4/§4.4, F-607).
//
// Fake seam nie je odpovedový automat, ale malá E-14 úschovňa: drží vložené
// AuditEntry riadky a rozhoduje podľa nich (createErr = 503 vetva). Dôvod: testy
// merajú SÉMANTIKU fail-closed (žiadna mutácia bez auditu) a nie len to, že fake
// vrátil predprijatú odpoveď — rovnaká filozofia ako fakeIdemStore.
//
// Dôležité merané veličiny sú dve (rovnaká konvencia ako idempotency_test):
// HTTP odpoveď a POČET audit insertov (audit.count) + POČET core volaní
// (ctl.calls). Práve ten pohľad dokazuje pre-write + fail-closed: 503, 401 a 409
// musia mat nula handler volaní, úspech presne jeden insert.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// errAuditStore — vynútená chyba seamu (dostupnosť perzistencie, nie logika).
var errAuditStore = errors.New("audit store down")

// fakeAuditStore — AuditStore nad pamäťou (E-14 append-only úschovňa).
type fakeAuditStore struct {
	mu            sync.Mutex
	entries       []AuditEntry // úspešné inserty
	creates       int          // počet volaní Create (pokusy)
	createErr     error        // chybná vetva: Create zlyhá (→ 503)
	lastListLimit int32        // aký limit dostala ListRecent (S3 semantika)
}

func newFakeAuditStore() *fakeAuditStore { return &fakeAuditStore{} }

func (f *fakeAuditStore) Create(_ context.Context, e AuditEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.createErr != nil {
		return f.createErr
	}
	f.entries = append(f.entries, e)
	return nil
}

func (f *fakeAuditStore) ListRecent(_ context.Context, limit int32, after *ReadCursor) ([]AuditEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastListLimit = limit
	// Kópia + zoradenie ts DESC, id — mirror store ORDER BY ts DESC, id (S3).
	entries := make([]AuditEntry, len(f.entries))
	copy(entries, f.entries)
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].Ts.Equal(entries[j].Ts) {
			return entries[i].Ts.After(entries[j].Ts)
		}
		return entries[i].ID > entries[j].ID
	})
	// after keyset: vrátiť len riadky s (ts, id) < kurzor (row-value porovnanie),
	// už zoradené ts DESC, id — tá istá semantika ako store
	// WHERE (ts,id) < ($2,$3) ORDER BY ts DESC, id (repo_ops.go). Ts nulový =
	// prvá strana (žiadny filter).
	if after != nil && !after.Ts.IsZero() {
		older := make([]AuditEntry, 0, len(entries))
		for _, e := range entries {
			if e.Ts.Before(after.Ts) || (e.Ts.Equal(after.Ts) && e.ID < after.ID) {
				older = append(older, e)
			}
		}
		entries = older
	}
	n := int(limit)
	if n < 0 || n > len(entries) {
		n = len(entries)
	}
	out := make([]AuditEntry, n)
	copy(out, entries[:n])
	return out, nil
}

// count — počet pokusov Create (nezávisí od createErr: počíta sa aj 503 vetva).
func (f *fakeAuditStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

func (f *fakeAuditStore) last() AuditEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entries[len(f.entries)-1]
}

// auditServer — montáž so všetkými štyrmi mutujúcimi routami (ack + mute-rule),
// inventárom, kurzorovým kľúčom A audit seamom; idem/auth = voliteľné (nil =
// nemontované). ack route (ackTarget) aj mute-rule DELETE sú mutujúce a gateuje
// ich control seam, preto cez ne meriame audit správanie.
func auditServer(t *testing.T, audit AuditStore, idem IdempotencyStore, auth *Authenticator) (*Server, *ackCtlStub) {
	t.Helper()
	reader := &ackReaderStub{}
	ctl := newAckCtlStub(reader)
	opts := []ServerOption{
		WithFlowInventory(sampleInventory()),
		WithCursorHMACKey(testCursorKey),
		WithFlowAcks(reader, ctl),
		WithMuteRules(&muteReaderStub{}, &muteCtlStub{}),
	}
	if audit != nil {
		opts = append(opts, WithAuditStore(audit))
	}
	if idem != nil {
		opts = append(opts, WithIdempotencyStore(idem))
	}
	if auth != nil {
		opts = append(opts, WithAuthenticator(auth))
	}
	return NewServer(domain.Config{Version: "test"}, opts...), ctl
}

// auditReq — request s metódou + telom + hlavičkami.
func auditReq(t *testing.T, h http.Handler, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// AC1: mutujúca požiadavka → presne jeden audit insert so správnymi hodnotami
// (subject/email/rola/endpoint/mutation/hash) a handler stále dostane PLNÉ telo.
func TestAuditMiddleware_InsertsOnceAndHandlerGetsBody(t *testing.T) {
	audit := newFakeAuditStore()
	srv, ctl := auditServer(t, audit, nil, nil)
	body := `{"ttl_hours":24,"note":"full-body","created_by":"op"}`

	rec := auditReq(t, srv, http.MethodPost, ackTarget, body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if audit.count() != 1 {
		t.Fatalf("audit insertov = %d, očakávam 1 (pre-write pred handlerom)", audit.count())
	}
	if len(ctl.calls) != 1 {
		t.Fatalf("core volaní = %d, očakávam 1", len(ctl.calls))
	}

	e := audit.last()
	// D5: žiadna identita (authenticator nemontovaný) ⇒ anonymous + prázdne email
	// + rola guest (Level.String z nulovej identity).
	if e.Subject != anonymousSubject {
		t.Errorf("subject = %q, očakávam %q (nemontovaný authenticator)", e.Subject, anonymousSubject)
	}
	if e.Email != "" {
		t.Errorf("email = %q, očakávam prázdne (anonymný fallback, D5)", e.Email)
	}
	if e.Role != "guest" {
		t.Errorf("rola = %q, očakávam guest (žiadna identita)", e.Role)
	}
	if e.Endpoint != endpointFlowAcknowledge {
		t.Errorf("endpoint = %q, očakávam %q", e.Endpoint, endpointFlowAcknowledge)
	}
	if e.Mutation != http.MethodPost {
		t.Errorf("mutation = %q, očakávam POST", e.Mutation)
	}
	// D3: hash = sha256 odoslaného tela vo formáte sha256:<hex>.
	if want := "sha256:" + sha256hex(body); e.PayloadHash != want {
		t.Errorf("payload_hash = %q, očakávam %q", e.PayloadHash, want)
	}
	// AC: handler dostal PLNÉ telo (rewind funguje) — decoded note/created_by,
	// nie defaulty z prázdneho tela.
	if ctl.calls[0].note != "full-body" || ctl.calls[0].createdBy != "op" {
		t.Errorf("handler telo = (note=%q createdBy=%q), očakávam (full-body, op) — rewind nedodal telo",
			ctl.calls[0].note, ctl.calls[0].createdBy)
	}
}

// AC2: audit INSERT zlyhá → 503 problem+json a handler sa NEVYKONÁ (fail-closed,
// žiadna mutácia bez auditu — requirement AK).
func TestAuditMiddleware_InsertErrorIs503AndNoHandler(t *testing.T) {
	audit := newFakeAuditStore()
	audit.createErr = errAuditStore
	srv, ctl := auditServer(t, audit, nil, nil)

	rec := auditReq(t, srv, http.MethodPost, ackTarget, `{"ttl_hours":24}`, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, očakávam 503 (fail-closed na chybe auditu)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "audit store unavailable" {
		t.Errorf("titulok = %q, očakávam audit store unavailable (kultúra idempotency.go:130)", doc.Title)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, očakávam application/problem+json", ct)
	}
	// AC2: žiadny handler (mutácia sa nevykonala).
	if len(ctl.calls) != 0 {
		t.Errorf("core volaní = %d, očakávam 0 (bez auditu sa nemutuje)", len(ctl.calls))
	}
	// Create sa pokúsil (503 vetva): creates == 1, ale žiadny úspešný insert.
	if audit.count() != 1 {
		t.Errorf("Create pokusov = %d, očakávam 1 (503 vetva sa musela pokúsiť)", audit.count())
	}
	if len(audit.entries) != 0 {
		t.Errorf("úspešné inserty = %d, očakávam 0 (Create zlyhal)", len(audit.entries))
	}
}

// AC4: 401 (žiadna identita) ⇒ audit sa nedostane k slovu ⇒ nula insertov.
// Auth je outermost v protectMutating, teda 401 padá SKÔR než audit.
func TestAuditMiddleware_NoIdentityNoInsert(t *testing.T) {
	audit := newFakeAuditStore()
	k1 := newTestRSAKey(t, "kid-1")
	v := NewJWTVerifier(newWarmedJWKS(t, fixedClock(), k1), testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	srv, ctl := auditServer(t, audit, nil, a)

	rec := auditReq(t, srv, http.MethodPost, ackTarget, `{"ttl_hours":24}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, očakávam 401 (no identity)", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("401 musí niesť WWW-Authenticate výzvu")
	}
	if audit.count() != 0 {
		t.Errorf("audit insertov = %d, očakávam 0 (401 = žiadna vykonaná mutácia)", audit.count())
	}
	if len(ctl.calls) != 0 {
		t.Errorf("core volaní = %d, očakávam 0", len(ctl.calls))
	}
}

// AC4: replay (idempotency 409) ⇒ žiadny druhý audit insert. Audit je VNÚTRI
// idem (frozen-spec D6), teda 409 padá v idem SKÔR než audit — replayovaná
// požiadavka nevyprodukuje audit záznam.
func TestAuditMiddleware_ReplayIs409NoSecondInsert(t *testing.T) {
	audit := newFakeAuditStore()
	idem := newFakeIdemStore()
	srv, ctl := auditServer(t, audit, idem, nil)

	// Prvý pokus s kľúčom: claim → audit → handler (1 insert, 1 core).
	rec1 := auditReq(t, srv, http.MethodPost, ackTarget, `{"ttl_hours":24}`,
		map[string]string{"Idempotency-Key": "k-1"})
	if rec1.Code != http.StatusOK {
		t.Fatalf("prvý pokus = %d, body = %s", rec1.Code, rec1.Body.String())
	}
	// Replayed pokus (in-flight, bez Complete): 409 v idem SKÔR než audit.
	rec2 := auditReq(t, srv, http.MethodPost, ackTarget, `{"ttl_hours":24}`,
		map[string]string{"Idempotency-Key": "k-1"})
	if rec2.Code != http.StatusConflict {
		t.Fatalf("replay = %d, očakávam 409", rec2.Code)
	}
	doc := decodeProblem(t, rec2)
	wantFieldError(t, doc, idempotencyKeyHeader)

	// AC4: presne jeden insert (len prvý pokus), replay 0 insertov navyše.
	if audit.count() != 1 {
		t.Errorf("audit insertov = %d, očakávam 1 (replay 409 = 0 insertov navyše)", audit.count())
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (replay nemutuje)", len(ctl.calls))
	}
}

// D3 + anonymous fallback: DELETE-style mutácia s prázdnym telom ⇒ hash prázdnych
// bajtov, mutation = DELETE, subject anonymous + prázdne email.
func TestAuditMiddleware_EmptyBodyDeleteHashesEmpty(t *testing.T) {
	audit := newFakeAuditStore()
	srv, _ := auditServer(t, audit, nil, nil)

	// DELETE /api/v1/config/mute-rules/{id} — typická mutácia bez tela
	// (endpointMuteRuleDelete, D7). muteCtlStub (forceNotFound=false) vráti 204.
	rec := auditReq(t, srv, http.MethodDelete, "/api/v1/config/mute-rules/00000000-0000-0000-0000-000000000001", "", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, očakávam 204, body = %s", rec.Code, rec.Body.String())
	}
	if audit.count() != 1 {
		t.Fatalf("audit insertov = %d, očakávam 1", audit.count())
	}
	// 204 pochádza z handleMuteRuleDelete (nie z auditu), teda handler sa vykonal
	// až PO audit inserte — dôkaz, že pre-write + rewind nezlomil handler (DELETE
	// nemá telo; jeho core volanie je v muteCtlStub, nie v ackCtlStub).

	e := audit.last()
	if e.Mutation != http.MethodDelete {
		t.Errorf("mutation = %q, očakávam DELETE", e.Mutation)
	}
	if e.Endpoint != endpointMuteRuleDelete {
		t.Errorf("endpoint = %q, očakávam %q", e.Endpoint, endpointMuteRuleDelete)
	}
	if e.Subject != anonymousSubject || e.Email != "" {
		t.Errorf("anonymný DELETE = (subject=%q email=%q), očakávam (%q, prázdne)",
			e.Subject, e.Email, anonymousSubject)
	}
	// D3: prázdne telo ⇒ sha256 prázdnych bajtov (nie prázdny reťazec).
	if want := "sha256:" + sha256hex(""); e.PayloadHash != want {
		t.Errorf("payload_hash = %q, očakávam sha256 prázdneho tela %q", e.PayloadHash, want)
	}
}

// nil-seam parita: bez WithAuditStore sa audit middleware neaplikuje — mutácia
// prejde bez insertu (open správanie, rovnaká kultúra ako WithIdempotencyStore).
func TestAuditMiddleware_NilSeamIsPassThrough(t *testing.T) {
	srv, ctl := auditServer(t, nil, nil, nil)

	rec := auditReq(t, srv, http.MethodPost, ackTarget, `{"ttl_hours":24}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (bez audit seamu sa nemutácia nesmie blokovať)", len(ctl.calls))
	}
}

// ISS-1/L1: oversize telo (> ackBodyLimit) ⇒ MaxBytesReader prečítanie zlyhá ⇒
// audit sa NEvloží (fail-closed, žiadna mutácia), handler sa NEspustí a odpoveď
// je 413 problem+json. Audit je vonkajší backstop pred handler-side limitom, takže
// handler-side 413/400 semantika ostáva autoritatívna pre telá ≤ cap.
func TestAuditMiddleware_OversizeBodyIs413NoInsertNoHandler(t *testing.T) {
	audit := newFakeAuditStore()
	srv, ctl := auditServer(t, audit, nil, nil)
	oversize := strings.Repeat("x", int(ackBodyLimit)+1)

	rec := auditReq(t, srv, http.MethodPost, ackTarget, oversize, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, očakávam 413 (oversize telo > ackBodyLimit)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "request body too large" {
		t.Errorf("titulok = %q, očakávam request body too large", doc.Title)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, očakávam application/problem+json", ct)
	}
	// fail-closed: žiadny audit insert (mutácia sa nevykonala) ani handler volanie
	if audit.count() != 0 {
		t.Errorf("audit insertov = %d, očakávam 0 (oversize = žiadna mutácia bez auditu)", audit.count())
	}
	if len(ctl.calls) != 0 {
		t.Errorf("core volaní = %d, očakávam 0 (handler sa nespustil)", len(ctl.calls))
	}
}

// ISS-1/L1 hranica: telo presne na cap (== ackBodyLimit) stále prejde — audit
// insert + handler sa vykonajú (MaxBytesReader povoľuje presne `cap` bajtov).
// Telo je validný JSON (inak by handler vrátil vlastné 400, nie audit), veľkosť
// je exaktne ackBodyLimit (overené v teste), takže ide o hraničný prípad, nie off-by-one.
func TestAuditMiddleware_BodyAtCapPasses(t *testing.T) {
	audit := newFakeAuditStore()
	srv, ctl := auditServer(t, audit, nil, nil)
	prefix, suffix := `{"note":"`, `"}`
	pad := int(ackBodyLimit) - len(prefix) - len(suffix)
	atCap := prefix + strings.Repeat("y", pad) + suffix
	if len(atCap) != int(ackBodyLimit) {
		t.Fatalf("dĺžka tela = %d, očakávam presne ackBodyLimit=%d (hraničný test)", len(atCap), ackBodyLimit)
	}

	rec := auditReq(t, srv, http.MethodPost, ackTarget, atCap, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s, očakávam 200 (teleso presne na cap prejde)", rec.Code, rec.Body.String())
	}
	if audit.count() != 1 {
		t.Errorf("audit insertov = %d, očakávam 1 (cap-sized telo = bežná mutácia)", audit.count())
	}
	if len(ctl.calls) != 1 {
		t.Errorf("core volaní = %d, očakávam 1 (handler sa vykonal)", len(ctl.calls))
	}
	// hash pokrýva celý cap-sized obsah (nie orezaný)
	if want := "sha256:" + sha256hex(atCap); audit.last().PayloadHash != want {
		t.Errorf("payload_hash = %q, očakávam hash celého cap-sized tela %q", audit.last().PayloadHash, want)
	}
}

// ---- GET /api/v1/admin/audit handler kontraktné testy (S3, D4) --------------

// seedAuditEntries — vloží n audit záznamov do fake store (ts rastúce po minúte,
// kanonické UUID-like ID). Vkladanie appenduje; fake ListRecent ich zoradí
// ts DESC, id (mirror store ORDER BY), teda najnovší seed je na prvej pozícii.
func seedAuditEntries(f *fakeAuditStore, n int) {
	for i := 0; i < n; i++ {
		ts := testT0.Add(time.Duration(i) * time.Minute)
		_ = f.Create(context.Background(), AuditEntry{
			ID:          fmt.Sprintf("019a5f47-1d2e-7000-8000-%012d", i+1),
			Ts:          ts,
			Subject:     "op",
			Email:       "operator-a@example.com",
			Role:        "admin",
			Endpoint:    endpointFlowAcknowledge,
			Mutation:    http.MethodPost,
			PayloadHash: "sha256:" + sha256hex("{}"),
		})
	}
}

// adminAuditServer — montáž s authenticatorom (admin RBAC sa vynucuje) + token
// úrovne admin pre GET /api/v1/admin/audit (D4 happy path).
func adminAuditServer(t *testing.T, f *fakeAuditStore) (*Server, string) {
	t.Helper()
	key := newTestRSAKey(t, "kid-1")
	v := NewJWTVerifier(newWarmedJWKS(t, fixedClock(), key), testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)
	srv, _ := auditServer(t, f, nil, a)
	claims := baseClaims()
	claims.Subject = "subj-admin"
	claims.RealmAccess.Roles = []string{"gnothective:admin"}
	return srv, signRS256(t, key, claims)
}

// decodeAuditEnv — 200 telo GET /admin/audit do typovanej obálky (D4).
func decodeAuditEnv(t *testing.T, rec *httptest.ResponseRecorder) listEnvelope[auditItem] {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	var env listEnvelope[auditItem]
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("obálka nie je JSON: %v (telo = %s)", err, rec.Body.String())
	}
	return env
}

// D4: limit parameter — default 50, platný rozsah 1..200, mimo neho 400 s hintom
// na poli "limit" (rovnaká kultúra ako parseReadLimit vo všetkých read endpointoch).
func TestHandleAdminAudit_LimitDefaultAndRange(t *testing.T) {
	f := newFakeAuditStore()
	seedAuditEntries(f, 3)
	srv, _ := auditServer(t, f, nil, nil) // bez authenticatora: protectRead je priechod
	// countItems overí, že limit OREŽE stranu (handler berie limit+1 sentinel,
	// preto seam dostane limit+1 — testujeme pozorovateľný výsledok, nie seam).
	countItems := func(q string) int {
		t.Helper()
		rec := auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit"+q, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("limit %q: %d, %s", q, rec.Code, rec.Body.String())
		}
		var env listEnvelope[auditItem]
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("obálka nie je JSON: %v", err)
		}
		return len(env.Items)
	}

	if n := countItems(""); n != 3 {
		t.Errorf("bez limitu (default 50): items = %d, očakávame 3 (3 ≤ 50, žiadna orezácia)", n)
	}
	if n := countItems("?limit=2"); n != 2 {
		t.Errorf("limit=2: items = %d, očakávame 2 (orezanie na limit)", n)
	}
	if n := countItems("?limit=1"); n != 1 {
		t.Errorf("limit=1: items = %d, očakávame 1", n)
	}
	// nad stropom / pod spodkom / nečíselné = 400 s field hintom "limit"
	for _, q := range []string{"?limit=201", "?limit=0", "?limit=abc"} {
		rec := auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit"+q, "", nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, očakávame 400 validačnú chybu", q, rec.Code)
			continue
		}
		wantFieldError(t, decodeProblem(t, rec), "limit")
	}
}

// D4 happy path: admin (overená rola) dostane 200, seednuté záznamy v obálke
// {items[], next_cursor, total_estimate, _links}, najnovší prvý (ts DESC, id).
func TestHandleAdminAudit_AdminHappyPathEnvelope(t *testing.T) {
	f := newFakeAuditStore()
	seedAuditEntries(f, 3)
	srv, tok := adminAuditServer(t, f)

	rec := auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit", "",
		map[string]string{"Authorization": bearerPrefix + tok})
	env := decodeAuditEnv(t, rec)

	if env.Items == nil {
		t.Errorf("items = nil, očakávame [] (LLM-friendly: nikdy null)")
	}
	if len(env.Items) != 3 {
		t.Fatalf("items = %d, očakávame 3 seednuté záznamy", len(env.Items))
	}
	// ts DESC: najnovší seed (i=2) je prvý; serializácia id/ts/rola/email
	if first := env.Items[0]; first.ID != "019a5f47-1d2e-7000-8000-000000000003" ||
		first.Role != "admin" || first.Email != "operator-a@example.com" ||
		first.Ts != testT0.Add(2*time.Minute).UTC().Format(time.RFC3339Nano) {
		t.Errorf("items[0] = %+v, očakávame najnovší admin záznam (ts DESC, RFC3339 ts)", first)
	}
	// payload_hash formát sha256:<hex> (D3)
	if want := "sha256:" + sha256hex("{}"); env.Items[0].PayloadHash != want {
		t.Errorf("items[0].payload_hash = %q, očakávam %q", env.Items[0].PayloadHash, want)
	}
	// 3 ≤ limit(50): celá strana ⇒ pravdivý koniec ⇒ next_cursor nil
	if env.NextCursor != nil {
		t.Errorf("next_cursor = %q, očakávame nil (konečná strana, žiadna ďalšia strana)", *env.NextCursor)
	}
	if env.TotalEstimate != 3 {
		t.Errorf("total_estimate = %d, očakávame 3 (presný počet konečnej strany)", env.TotalEstimate)
	}
	if env.Links.Self != "/api/v1/admin/audit" {
		t.Errorf("_links.self = %q, očakávame /api/v1/admin/audit", env.Links.Self)
	}
}

// Kurzor RECYKLUJE platformu: prvá strana (seed > limit) vráti next_cursor nad
// (ts, id) pozíciou + odtlačkom; jeho použitie posunie na ďalšiu stranu (fake
// store seek) a posledná strana už next_cursor nemá.
func TestHandleAdminAudit_CursorPagination(t *testing.T) {
	f := newFakeAuditStore()
	seedAuditEntries(f, 3)
	srv, tok := adminAuditServer(t, f)

	// strana 1: limit=2 ⇒ 2 riadky + hasMore ⇒ next_cursor
	rec1 := auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit?limit=2", "",
		map[string]string{"Authorization": bearerPrefix + tok})
	env1 := decodeAuditEnv(t, rec1)
	if len(env1.Items) != 2 {
		t.Fatalf("strana 1: items = %d, očakávame 2 (limit=2)", len(env1.Items))
	}
	if env1.NextCursor == nil {
		t.Fatal("strana 1: next_cursor = nil, očakávame ďalšiu stranu (hasMore)")
	}
	if env1.TotalEstimate != 3 {
		t.Errorf("strana 1: total_estimate = %d, očakávame 3 (dolný odhad skrátenej strany)", env1.TotalEstimate)
	}

	// strana 2: nasleduj next_cursor ⇒ posledný (najstarší) záznam, už bez next
	rec2 := auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit?limit=2&cursor="+*env1.NextCursor, "",
		map[string]string{"Authorization": bearerPrefix + tok})
	env2 := decodeAuditEnv(t, rec2)
	if len(env2.Items) != 1 {
		t.Fatalf("strana 2: items = %d, očakávame 1 (zvyšok po prvej strane)", len(env2.Items))
	}
	// najstarší seed (i=0) je na strane 2 (ts DESC)
	if env2.Items[0].ID != "019a5f47-1d2e-7000-8000-000000000001" {
		t.Errorf("strana 2: items[0].id = %q, očakávame najstarší záznam", env2.Items[0].ID)
	}
	// strany sa NEPREKRÝVAJÚ (keyset seek, žiadne duplikáty)
	if env1.Items[0].ID == env2.Items[0].ID {
		t.Errorf("prekryv strán: strana1[0]=%s == strana2[0]=%s (keyset seek zlyhal)",
			env1.Items[0].ID, env2.Items[0].ID)
	}
	if env2.NextCursor != nil {
		t.Errorf("strana 2: next_cursor = %q, očakávame nil (posledná strana)", *env2.NextCursor)
	}
}

// Kurzorová bezpečnosť: cudzí podpis (iný kľúč) alebo cudzí odtlačok (iný fp)
// padne na 400 (writeCursorError) — konzument si kurzor nesmie skladať sám.
func TestHandleAdminAudit_BadCursorIs400(t *testing.T) {
	f := newFakeAuditStore()
	seedAuditEntries(f, 1)
	srv, tok := adminAuditServer(t, f)
	hdr := map[string]string{"Authorization": bearerPrefix + tok}

	// (1) nespodpísaný / sfalšovaný token (raw base64 bez platného HMAC tagu).
	rec := auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit?cursor=Zm9vYmFyLWJhZA", "", hdr)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("nespodpísaný kurzor: %d, očakávame 400 (neplatný podpísaný kurzor)", rec.Code)
	}

	// (2) platne podpísaný kurzor, ale CUDZÍ odtlačok (scope mismatch): konzument
	// si kurzor nesmie skladať sám ani ho použiť pre iný filter/sort. encodeCursor
	// je tá istá platforma (cursormac.go), len s iným fp než auditCursorFP().
	tok2, err := srv.encodeCursor("2026-09-09T07:00:00Z|019a5f47-1d2e-7000-8000-000000000001", "sort=-id")
	if err != nil {
		t.Fatalf("encodeCursor: %v", err)
	}
	rec = auditReq(t, srv, http.MethodGet, "/api/v1/admin/audit?cursor="+tok2, "", hdr)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("scope-mismatch kurzor: %d, očakávame 400 (cudzí odtlačok)", rec.Code)
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#46 requirement remediation-1 L1 ISS-1: TestAuditMiddleware_OversizeBodyIs413NoInsertNoHandler (>ackBodyLimit → 413, 0 insert, 0 handler) + TestAuditMiddleware_BodyAtCapPasses (==cap valid JSON → 200, hash covers full capped body))
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
