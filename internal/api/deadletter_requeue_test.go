// Testy POST /api/v1/admin/dead-letters/{id}/requeue (requirement S3, GitLab issue
// #176; AK-3 API časť): 200 + seam dostal kanonický UUID, 409 mapping
// (ErrDeadLetterNotRequeueable), 500 iná chyba, 400 nekanonický UUID (seam
// nevolaný), nil-seam 404 (route sa neregistruje), idempotencia 2× ten istý
// Idempotency-Key ⇒ práve 1 vykonaný requeue, audit_log záznam s endpoint
// identifikátorom mutácie. RBAC matica (viewer/editor 403, admin 200) žije
// v rbac_matrix_test.go (adminMutate riadok).
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

const (
	apiDLQID       = "019a5f47-1d2e-7000-8000-00000000000d"
	apiDLQPath     = "/api/v1/admin/dead-letters/" + apiDLQID + "/requeue"
	apiDLQEndpoint = "POST /api/v1/admin/dead-letters/{id}/requeue"
)

// dlqPost — POST requeue s voliteľnou Idempotency-Key hlavičkou (do() helper
// hlavičky nevie; mirror matrixDo bez tela — requeue telo nemá).
func dlqPost(t *testing.T, s *Server, path, idemKey string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	if idemKey != "" {
		req.Header.Set(idempotencyKeyHeader, idemKey)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// TestAdminDeadLetterRequeue_Success200 — úspech ⇒ 200 {id, requeued:true};
// seam dostal presne kanonický UUID z cesty.
func TestAdminDeadLetterRequeue_Success200(t *testing.T) {
	fake := &fakeDeadLetterRequeue{}
	s := NewServer(domainConfigTest(), WithDeadLetterRequeuer(fake))

	rec := dlqPost(t, s, apiDLQPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("requeue = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		ID       string `json:"id"`
		Requeued bool   `json:"requeued"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("telo nie je JSON: %v (%s)", err, rec.Body.String())
	}
	if body.ID != apiDLQID || !body.Requeued {
		t.Errorf("telo = %+v, chceme id=%s requeued=true", body, apiDLQID)
	}
	if len(fake.ids) != 1 || fake.ids[0] != apiDLQID {
		t.Errorf("seam ids = %v, chceme [%s]", fake.ids, apiDLQID)
	}
}

// TestAdminDeadLetterRequeue_Conflict409AndError500 — ErrDeadLetterNotRequeueable
// ⇒ 409 RFC 9457 (issue kontrakt „409 non-existent"); iná chyba ⇒ 500.
func TestAdminDeadLetterRequeue_Conflict409AndError500(t *testing.T) {
	s409 := NewServer(domainConfigTest(), WithDeadLetterRequeuer(&fakeDeadLetterRequeue{err: ErrDeadLetterNotRequeueable}))
	rec409 := dlqPost(t, s409, apiDLQPath, "")
	if rec409.Code != http.StatusConflict {
		t.Fatalf("requeue (not requeueable) = %d, očakávame 409, telo=%s", rec409.Code, rec409.Body.String())
	}
	doc := decodeProblem(t, rec409)
	if doc.Status != http.StatusConflict {
		t.Errorf("problem status = %d, chceme 409 (RFC 9457)", doc.Status)
	}

	sBoom := NewServer(domainConfigTest(), WithDeadLetterRequeuer(&fakeDeadLetterRequeue{err: errors.New("boom")}))
	recBoom := dlqPost(t, sBoom, apiDLQPath, "")
	if recBoom.Code != http.StatusInternalServerError {
		t.Fatalf("requeue (generic err) = %d, očakávame 500, telo=%s", recBoom.Code, recBoom.Body.String())
	}
}

// TestAdminDeadLetterRequeue_BadID400AndNilSeam404 — nekanonický UUID ⇒ 400 a
// seam sa NEVOLÁ (fail-fast); bez nasadeného requeuer seamu sa route
// NEREGISTRUJE ⇒ 404 (seam-kultúra, mirror S1 GET nil-seam).
func TestAdminDeadLetterRequeue_BadID400AndNilSeam404(t *testing.T) {
	fake := &fakeDeadLetterRequeue{}
	s := NewServer(domainConfigTest(), WithDeadLetterRequeuer(fake))

	recBad := dlqPost(t, s, "/api/v1/admin/dead-letters/not-a-uuid/requeue", "")
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("nekanonický UUID = %d, očakávame 400, telo=%s", recBad.Code, recBad.Body.String())
	}
	if len(fake.ids) != 0 {
		t.Errorf("nekanonický UUID: seam NESMIE byť volaný, ids=%v", fake.ids)
	}

	sNil := NewServer(domainConfigTest())
	recNil := dlqPost(t, sNil, apiDLQPath, "")
	if recNil.Code != http.StatusNotFound {
		t.Fatalf("nil seam = %d, očakávame 404 (route sa neregistruje), telo=%s", recNil.Code, recNil.Body.String())
	}
}

// TestAdminDeadLetterRequeue_IdempotencyTwoKeysOneExecution — AK-3: 2× ten
// istý Idempotency-Key ⇒ druhá požiadavka padá v idem middlewari (409,
// claim-before-mutation) a requeue prebehne PRÁVE RAZ (seam volaný 1×). Bez
// hlavičky je mutácia bežná (druhý test — obe požiadavky prejdú, seam 2×).
func TestAdminDeadLetterRequeue_IdempotencyTwoKeysOneExecution(t *testing.T) {
	fake := &fakeDeadLetterRequeue{}
	s := NewServer(domainConfigTest(), WithDeadLetterRequeuer(fake), WithIdempotencyStore(newFakeIdemStore()))

	first := dlqPost(t, s, apiDLQPath, "idem-key-176")
	if first.Code != http.StatusOK {
		t.Fatalf("prvý request = %d, očakávame 200, telo=%s", first.Code, first.Body.String())
	}
	second := dlqPost(t, s, apiDLQPath, "idem-key-176")
	if second.Code != http.StatusConflict {
		t.Fatalf("druhý request (ten istý kľúč) = %d, očakávame 409 (duplikát pred mutáciou), telo=%s", second.Code, second.Body.String())
	}
	if len(fake.ids) != 1 {
		t.Errorf("seam volaný %d×, musí byť PRÁVE RAZ (AK-3: 2× kľúč ⇒ 1 requeue)", len(fake.ids))
	}

	fakeNoKey := &fakeDeadLetterRequeue{}
	sNoKey := NewServer(domainConfigTest(), WithDeadLetterRequeuer(fakeNoKey), WithIdempotencyStore(newFakeIdemStore()))
	if rec := dlqPost(t, sNoKey, apiDLQPath, ""); rec.Code != http.StatusOK {
		t.Fatalf("bez hlavičky = %d, očakávame 200 (hlavička je voliteľná)", rec.Code)
	}
	if rec := dlqPost(t, sNoKey, apiDLQPath, ""); rec.Code != http.StatusOK {
		t.Fatalf("bez hlavičky druhý = %d, očakávame 200 (žiadny dedup)", rec.Code)
	}
	if len(fakeNoKey.ids) != 2 {
		t.Errorf("bez hlavičky: seam volaný %d×, chceme 2 (každý request je samostatná mutácia)", len(fakeNoKey.ids))
	}
}

// TestAdminDeadLetterRequeue_AuditRowWritten — úspešná mutácia zapíše audit_log
// riadok s endpoint identifikátorom API cesty (auditEntry middleware vnútri
// protectMutating; D6 — audit beží tesne pred handlerom).
func TestAdminDeadLetterRequeue_AuditRowWritten(t *testing.T) {
	fake := &fakeDeadLetterRequeue{}
	audit := newFakeAuditStore()
	s := NewServer(domainConfigTest(), WithDeadLetterRequeuer(fake), WithAuditStore(audit))

	rec := dlqPost(t, s, apiDLQPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("requeue = %d, očakávame 200, telo=%s", rec.Code, rec.Body.String())
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if len(audit.entries) != 1 {
		t.Fatalf("audit riadkov = %d, chceme 1", len(audit.entries))
	}
	e := audit.entries[0]
	if e.Endpoint != apiDLQEndpoint {
		t.Errorf("audit Endpoint = %q, chceme %q", e.Endpoint, apiDLQEndpoint)
	}
	if e.Mutation == "" {
		t.Errorf("audit Mutation je prázdna (mutation = HTTP metóda)")
	}
	if e.PayloadHash == "" {
		t.Errorf("audit PayloadHash je prázdny")
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
