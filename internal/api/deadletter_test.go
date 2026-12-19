// Testy DLQ admin read endpointu GET /api/v1/admin/dead-letters (requirement S1
// AK-1: limit 1..100 default 20, RBAC matrix viewer/editor
// 403 / admin 200, RFC 9457 chyby, nil-seam 404). RBAC riadok matice žije
// v rbac_matrix_test.go (role × endpoint); tu sú handlerové kontrakty:
// parsovanie limitu, obálka so sentinelom, DTO mapping, chybové cesty.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// fakeDeadLetterRead — in-memory DeadLetterReader. rawLimit si pamätá hodnotu,
// ktorú handler poslal seamu (limit+1 sentinel — doklad pravdivého
// total_estimate), called dokladá, že 400 vetva seam NEVOLÁ.
type fakeDeadLetterRead struct {
	entries  []DeadLetterEntry
	err      error
	called   bool
	rawLimit int32
}

func (f *fakeDeadLetterRead) ListRecent(_ context.Context, limit int32) ([]DeadLetterEntry, error) {
	f.called = true
	f.rawLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	if int(limit) < len(f.entries) {
		return f.entries[:limit], nil
	}
	return f.entries, nil
}

// deadLetterTestEntry — kanonický DLQ riadok testov (payload = E-17 snapshot).
func deadLetterTestEntry(id, entityID string) DeadLetterEntry {
	return DeadLetterEntry{
		ID:         id,
		EntityType: "investigation",
		EntityID:   entityID,
		Reason:     "protocol_error",
		Attempts:   3,
		FailedAt:   time.Date(2026, 10, 13, 21, 5, 0, 0, time.UTC),
		Payload:    []byte(`{"investigation_id":"` + entityID + `","cluster_id":"c-1","stall_reason":"protocol_error","attempt":3}`),
	}
}

func newDeadLetterServer(r DeadLetterReader) *Server {
	return NewServer(domainConfigTest(), WithDeadLetterReader(r))
}

// TestHandleAdminDeadLetters_LimitValidation — ?limit= matica (S1
// 1..100 default 20). Prázdne ⇒ default; explicitné hranice 1/100 ⇒ 200; mimo
// rozsahu / nečíselné ⇒ 400 RFC 9457 s hintom a seam sa NEVOLÁ (fail-fast).
func TestHandleAdminDeadLetters_LimitValidation(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantStatus int
		wantLimit  int // hodnota, ktorú má handler poslať do seamu (limit+1 sentinel)
	}{
		{"default", "", http.StatusOK, deadLettersDefaultLimit + 1},
		{"lower boundary 1", "1", http.StatusOK, 2},
		{"upper boundary 100", "100", http.StatusOK, 101},
		{"zero", "0", http.StatusBadRequest, 0},
		{"over max", "101", http.StatusBadRequest, 0},
		{"negative", "-1", http.StatusBadRequest, 0},
		{"not integer", "abc", http.StatusBadRequest, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &fakeDeadLetterRead{}
			s := newDeadLetterServer(fake)
			target := "/api/v1/admin/dead-letters"
			if c.raw != "" {
				target += "?limit=" + c.raw
			}
			rec := do(t, s, http.MethodGet, target)
			if rec.Code != c.wantStatus {
				t.Fatalf("limit=%q: status %d, chceme %d; telo=%s", c.raw, rec.Code, c.wantStatus, rec.Body.String())
			}
			if c.wantStatus == http.StatusBadRequest {
				if fake.called {
					t.Errorf("limit=%q: seam sa nesmie volať pri 400", c.raw)
				}
				doc := decodeProblem(t, rec)
				if doc.Status != http.StatusBadRequest || len(doc.Errors) == 0 || doc.Errors[0].Field != "limit" {
					t.Errorf("limit=%q: 400 musí niesť errors[0].field=limit (RFC 9457); doc=%+v", c.raw, doc)
				}
				return
			}
			if int(fake.rawLimit) != c.wantLimit {
				t.Errorf("limit=%q: seam dostal %d, chceme %d (limit+1 sentinel)", c.raw, fake.rawLimit, c.wantLimit)
			}
		})
	}
}

// TestHandleAdminDeadLetters_NilSeam404 — bez nasadeného seamu sa route
// NEREGISTRUJE: 404 pre všetkých (rovnaká seam-kultúra ako /metrics,
// server.go routesAdmin; AK-1 nil-seam).
func TestHandleAdminDeadLetters_NilSeam404(t *testing.T) {
	s := NewServer(domainConfigTest())
	rec := do(t, s, http.MethodGet, "/api/v1/admin/dead-letters")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nil seam: status %d, chceme 404 (route sa neregistruje); telo=%s", rec.Code, rec.Body.String())
	}
}

// TestHandleAdminDeadLetters_EmptyList — prázdny DLQ je 200 s items[] (nikdy
// null/500 — úprimná prázdna množina, LLM-friendly konvencia §2.7.2) a
// pravdivou obálkou bez kurzora.
func TestHandleAdminDeadLetters_EmptyList(t *testing.T) {
	s := newDeadLetterServer(&fakeDeadLetterRead{})
	rec := do(t, s, http.MethodGet, "/api/v1/admin/dead-letters")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, chceme 200; telo=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	items, ok := env["items"].([]any)
	if !ok || len(items) != 0 {
		t.Errorf("items = %#v, chceme prázdne pole (nie null)", env["items"])
	}
	if env["next_cursor"] != nil {
		t.Errorf("next_cursor = %v, chceme null (repo kurzor nepodporuje)", env["next_cursor"])
	}
	if te, ok := env["total_estimate"].(float64); !ok || te != 0 {
		t.Errorf("total_estimate = %v, chceme 0", env["total_estimate"])
	}
}

// TestHandleAdminDeadLetters_DTOMapping — riadok → DTO: id/entity_type/
// entity_id/reason/attempts/failed_at (RFC 3339 UTC) + payload ako JSON objekt
// (nie escapovaný reťazec); prázdna množina konečná ⇒ total_estimate presný.
func TestHandleAdminDeadLetters_DTOMapping(t *testing.T) {
	fake := &fakeDeadLetterRead{entries: []DeadLetterEntry{
		deadLetterTestEntry("dl-1", "inv-1"),
		deadLetterTestEntry("dl-2", "inv-2"),
	}}
	s := newDeadLetterServer(fake)
	rec := do(t, s, http.MethodGet, "/api/v1/admin/dead-letters")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, chceme 200; telo=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	items := env["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d, chceme 2", len(items))
	}
	first := items[0].(map[string]any)
	if first["id"] != "dl-1" || first["entity_type"] != "investigation" ||
		first["entity_id"] != "inv-1" || first["reason"] != "protocol_error" {
		t.Errorf("DTO polia = %#v, nesedia s fake riadkom", first)
	}
	if got := first["attempts"].(float64); got != 3 {
		t.Errorf("attempts = %v, chceme 3", got)
	}
	if first["failed_at"] != "2026-10-13T21:05:00Z" {
		t.Errorf("failed_at = %v, chceme RFC 3339 UTC", first["failed_at"])
	}
	payload, ok := first["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload = %#v, chceme JSON objekt (nie escapovaný reťazec)", first["payload"])
	}
	if payload["investigation_id"] != "inv-1" {
		t.Errorf("payload.investigation_id = %v, chceme inv-1", payload["investigation_id"])
	}
	if te := env["total_estimate"].(float64); te != 2 {
		t.Errorf("total_estimate = %v, chceme 2 (konečná strana = presný počet)", te)
	}
}

// TestHandleAdminDeadLetters_SentinelTruncation — viac riadkov než limit:
// vráti sa presne limit a total_estimate je dolný odhad (limit+1 sentinel —
// to isté pravidlo ako admin/audit, readhandlers.go:174).
func TestHandleAdminDeadLetters_SentinelTruncation(t *testing.T) {
	fake := &fakeDeadLetterRead{entries: []DeadLetterEntry{
		deadLetterTestEntry("dl-1", "inv-1"),
		deadLetterTestEntry("dl-2", "inv-2"),
		deadLetterTestEntry("dl-3", "inv-3"),
	}}
	s := newDeadLetterServer(fake)
	rec := do(t, s, http.MethodGet, "/api/v1/admin/dead-letters?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, chceme 200; telo=%s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, rec)
	items := env["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d, chceme 2 (limit)", len(items))
	}
	if te := env["total_estimate"].(float64); te != 3 {
		t.Errorf("total_estimate = %v, chceme 3 (dolný odhad sentinelom)", te)
	}
}

// TestHandleAdminDeadLetters_SeamError500 — chyba seamu = 500 RFC 9457
// (detail sa neodhaľuje — writeInternalError kontrakt).
func TestHandleAdminDeadLetters_SeamError500(t *testing.T) {
	s := newDeadLetterServer(&fakeDeadLetterRead{err: errors.New("db down")})
	rec := do(t, s, http.MethodGet, "/api/v1/admin/dead-letters")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, chceme 500; telo=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, chceme application/problem+json", ct)
	}
}

// TestHandleAdminDeadLetters_PayloadFallback — poškodený payload jedného
// riadku nesmie zhodiť serializáciu celej obálky: degradácia na {} (úprimná
// absencia poľa, nie 500 celého zoznamu).
func TestHandleAdminDeadLetters_PayloadFallback(t *testing.T) {
	broken := deadLetterTestEntry("dl-1", "inv-1")
	broken.Payload = []byte(`{"broken`)
	s := newDeadLetterServer(&fakeDeadLetterRead{entries: []DeadLetterEntry{broken}})
	rec := do(t, s, http.MethodGet, "/api/v1/admin/dead-letters")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, chceme 200; telo=%s", rec.Code, rec.Body.String())
	}
	var probe map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &probe); err != nil {
		t.Fatalf("obálka nie je platné JSON: %v", err)
	}
	first := probe["items"].([]any)[0].(map[string]any)
	if got, ok := first["payload"].(map[string]any); !ok || len(got) != 0 {
		t.Errorf("payload = %#v, chceme {} (degradácia poškodeného riadku)", first["payload"])
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
