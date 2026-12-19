// Kontraktové testy mutačného API problem-ack (requirement
// frozen-spec S3, §4.5/§2.7.2).
//
// Rovnaký režim ako actions_test.go + flowack_test.go: api nesmie importovať
// core/store (§4.5), preto testy pracujú s fake ProblemAckControl
// seamom (api-lokálna chybová slovčná zásoba AckError), nie so skutočnou ack
// službou. Rozhodovacia logika (TTL hranice, repeat-extension, E-10 stav) patrí
// pod core/store testy; tu meriame IBA mapovanie seam-výsledok → HTTP (handler
// kontrakt) a prítomnosť route (seam kultúra).
//
// DVE VETVY MONTÁŽE (pitfall note): server bez WithProblemAckControl (mutačné
// route sa NEREGISTRUJÚ → 404) aj server s nasadeným seamom (plný kontrakt).
// Testovať len injectovanú vetvu by nechalo defaultnú cestu ujsť do produkcie.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// probAckID / ackDeleteID — kanonické UUIDv7 testovacie ID (vlastné, aby sa
// nekryli s matrixProblemID z actions_test.go; inak ten istý účel).
const (
	probAckID   = "00000000-0000-0000-0000-000000000047"
	ackDeleteID = "00000000-0000-0000-0000-000000000060"
)

// fakeProblemAckControl — ProblemAckControl v pamäti. Vracia vopred nastavený
// outcome/chybu, validuje TTL (server-enforced, frozen-spec S3) a modeluje
// repeat-ack ako predĺženie TTL (flow-ack precedent). Rozhodnutie podľa ID
// NEmodeluje core logiku — tú kryjú unit testy core balíka; stub len doručí
// kontraktný výsledok a zaznamenáva volania (overenie že handler posunul ID).
type fakeProblemAckControl struct {
	defaultTTL int
	maxTTL     int
	// forcedAckErr / forcedUnackErr — vynútená chyba pre ďalšie volanie
	// (rovnaký účel ako muteCtlStub.forceNotFound, muterules_test.go:48).
	forcedAckErr   *AckError
	forcedUnackErr *AckError
	acks           map[string]AckOutcome // problemID -> aktuálny ack
	byID           map[string]AckOutcome // ackID -> ack
	lastAck        AckOutcome
	nextID         int
	ackCalls       []string
	unackCalls     []string
}

func newFakeProblemAckControl() *fakeProblemAckControl {
	return &fakeProblemAckControl{defaultTTL: 24, maxTTL: 168}
}

func (f *fakeProblemAckControl) DefaultTTLHours() int { return f.defaultTTL }
func (f *fakeProblemAckControl) MaxTTLHours() int     { return f.maxTTL }

func (f *fakeProblemAckControl) Acknowledge(_ context.Context, problemID, kind, note string, ttlHours int) (AckOutcome, error) {
	f.ackCalls = append(f.ackCalls, problemID)
	if f.forcedAckErr != nil {
		return AckOutcome{}, f.forcedAckErr
	}
	if strings.TrimSpace(problemID) == "" {
		return AckOutcome{}, NewAckProblemNotFound(problemID)
	}
	// Server-enforced TTL (frozen-spec S3: >max aj <1 → 422, well-formed mimo rozsah).
	if ttlHours > f.maxTTL {
		return AckOutcome{}, NewAckTTLTooLong(ttlHours, f.maxTTL)
	}
	if ttlHours < 1 {
		return AckOutcome{}, NewAckTTLNonPositive(ttlHours)
	}
	if f.acks == nil {
		f.acks = map[string]AckOutcome{}
		f.byID = map[string]AckOutcome{}
	}
	now := time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC)
	// repeat-ack: aktívny ack na probléme → predĺženie TTL (200, flow-ack precedent,
	// NIE 409 — cieľový stav je splnený, rovnaký dôvod ako rearm, flowack.go:440).
	if existing, ok := f.acks[problemID]; ok {
		existing.TTLHours = ttlHours
		existing.Note = note
		existing.Kind = kind
		existing.ExpiresAt = now.Add(time.Duration(ttlHours) * time.Hour)
		f.acks[problemID] = existing
		f.byID[existing.AckID] = existing
		f.lastAck = existing
		return existing, nil
	}
	f.nextID++
	id := fmt.Sprintf("00000000-0000-0000-0000-%012d", f.nextID)
	out := AckOutcome{
		AckID: id, Kind: kind, Target: problemID, TTLHours: ttlHours,
		Note: note, ExpiresAt: now.Add(time.Duration(ttlHours) * time.Hour), AckedAt: now,
	}
	f.acks[problemID] = out
	f.byID[id] = out
	f.lastAck = out
	return out, nil
}

func (f *fakeProblemAckControl) Unacknowledge(_ context.Context, ackID string) (AckOutcome, error) {
	f.unackCalls = append(f.unackCalls, ackID)
	if f.forcedUnackErr != nil {
		return AckOutcome{}, f.forcedUnackErr
	}
	if strings.TrimSpace(ackID) == "" {
		return AckOutcome{}, NewAckNotFound(ackID)
	}
	out, ok := f.byID[ackID]
	if !ok {
		return AckOutcome{}, NewAckNotFound(ackID)
	}
	f.lastAck = out
	return out, nil
}

// newProblemAckServer — montáž podľa toho, či je seam nasadený (nil = nenasadené,
// route sa NEREGISTRUJÚ → 404, rovnaká seam-kultúra ako newAckServer).
func newProblemAckServer(ctl ProblemAckControl) *Server {
	var opts []ServerOption
	if ctl != nil {
		opts = append(opts, WithProblemAckControl(ctl))
	}
	return NewServer(domainConfigTest(), opts...)
}

// ---- POST /api/v1/problems/{id}/acknowledge --------------------------------

// 200 happy path: {id, kind, target, ttl_hours, note?, expires_at} s kanonickými
// hodnotami (kind "problem", target = ID problému, expires_at RFC 3339 UTC).
func TestHandleProblemAcknowledge_HappyPath(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge",
		`{"kind":"problem","ttl_hours":12,"note":"známy false-positive"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	var dto problemAckDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	if dto.ID == "" || dto.Kind != "problem" || dto.Target != probAckID {
		t.Errorf("DTO = %+v, očakávam id + kind=problem + target=problém", dto)
	}
	if dto.TTLHours != 12 {
		t.Errorf("ttl_hours = %d, očakávam 12", dto.TTLHours)
	}
	if dto.Note != "známy false-positive" {
		t.Errorf("note = %q, očakávam známý false-positive", dto.Note)
	}
	// Čas RFC 3339 UTC (§2.7.2): koncové Z AND parse-ovateľnosť.
	if !strings.HasSuffix(dto.ExpiresAt, "Z") {
		t.Errorf("expires_at = %q, očakávam UTC (Z)", dto.ExpiresAt)
	}
	if _, err := time.Parse(time.RFC3339, dto.ExpiresAt); err != nil {
		t.Errorf("expires_at = %q nie je RFC 3339: %v", dto.ExpiresAt, err)
	}
	// handler posunul problémové ID do seamu
	if len(ctl.ackCalls) != 1 || ctl.ackCalls[0] != probAckID {
		t.Errorf("ackCalls = %v, očakávam [%q] (handler posunul id do seamu)", ctl.ackCalls, probAckID)
	}
}

// Prázdne telo = defaulta (ttl 24) + normovaný kind "problem" (auth je requirement
// kind sa netvári ako overený, prázdna note sa nevyžaruje, omitempty).
func TestHandleProblemAcknowledge_Defaults(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	dto := decodeDTO(t, postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", ""))
	if int(dto["ttl_hours"].(float64)) != 24 {
		t.Errorf("ttl_hours = %v, očakávam serverovú defaultu 24 (ana/05 UC-11)", dto["ttl_hours"])
	}
	if dto["kind"] != "problem" {
		t.Errorf("kind = %v, očakávam normovanú defaultu 'problem'", dto["kind"])
	}
	if _, ok := dto["note"]; ok {
		t.Errorf("note = %v, prázdna nota sa nemá vyžarovať", dto["note"])
	}
}

// ProblemNotFound → 404 problem+json.
func TestHandleProblemAcknowledge_ProblemNotFound(t *testing.T) {
	ctl := newFakeProblemAckControl()
	ctl.forcedAckErr = NewAckProblemNotFound(probAckID)
	srv := newProblemAckServer(ctl)

	rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":24}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávam 404", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "problem not found" {
		t.Errorf("titulok = %q, očakávam problem not found", doc.Title)
	}
}

// Conflict (problém trvalo utlmený mute-pravidlom) → 409 (openapi Conflict).
// Opakovanie acku na aktívnom probléme sem NEPATRÍ — to je 200 (TestHandleProblemAcknowledge_RepeatExtendsTTL).
func TestHandleProblemAcknowledge_ConflictIs409(t *testing.T) {
	ctl := newFakeProblemAckControl()
	ctl.forcedAckErr = NewAckConflict()
	srv := newProblemAckServer(ctl)

	rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":24}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "problem muted" {
		t.Errorf("titulok = %q, očakávam problem muted", doc.Title)
	}
	wantFieldError(t, doc, "problem")
}

// TTL > 168 → 422 s menovanou hranicou (well-formed hodnota mimo rozsah,
// openapi.go:1287). Hranicu vynútil SEAM (nie predbežná kontrola API): core
// zavolaný bol (rovnaký princíp ako TestFlowAcknowledgeTTLTooLongIs422).
func TestHandleProblemAcknowledge_TTLTooLongIs422(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	before := len(ctl.ackCalls)
	doc := decodeProblem(t, postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours": 200}`))
	if doc.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (well-formed hodnota mimo rozsah)", doc.Status)
	}
	wantFieldError(t, doc, "ttl_hours")
	hint := doc.Errors[0].Hint
	if !strings.Contains(hint, "168") || !strings.Contains(hint, "GNOT_ACK_TTL_MAX") {
		t.Errorf("hint = %q, očakávam menovanú hranicu 168 + GNOT_ACK_TTL_MAX", hint)
	}
	if len(ctl.ackCalls) != before+1 {
		t.Errorf("seam volaní = %d, očakávam %d (422 pochádza zo seamu, nie z predbežnej kontroly)", len(ctl.ackCalls)-before, 1)
	}
	// Presne na strope je platné (horná hranica inkluzívna).
	if rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours": 168}`); rec.Code != http.StatusOK {
		t.Errorf("ttl_hours 168 = %d, očakávam 200 (max je platná hodnota)", rec.Code)
	}
}

// TTL <= 0 → 422 (frozen-spec S3: problem-ack drží 422, rozdiel oproti flowack.go
// kde ≤0 = 400). Explicitná nula nie je tichá defaulta.
func TestHandleProblemAcknowledge_TTLNonPositiveIs422(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	for _, body := range []string{`{"ttl_hours": 0}`, `{"ttl_hours": -5}`} {
		doc := decodeProblem(t, postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", body))
		if doc.Status != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, očakávam 422 (frozen-spec S3: ttl<=0 → 422); telo=%s", doc.Status, doc.Detail)
		}
		wantFieldError(t, doc, "ttl_hours")
	}
}

// Malformed body → 400 (syntaktická chyba, odmietnutá PRED volaním seamu).
func TestHandleProblemAcknowledge_MalformedBodyIs400(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"malformed JSON", `{`, "body"},
		{"neplatná hodnota", `{"ttl_hours": "dvesto"}`, "body"},
		{"preklep v kľúči sa nesmie ticho prejsť", `{"ttl_hour": 2}`, "body"},
		{"dva dokumenty v jednom tele", `{}{}`, "body"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := len(ctl.ackCalls)
			doc := decodeProblem(t, postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", c.body))
			if doc.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, očakávam 400", doc.Status)
			}
			wantFieldError(t, doc, c.field)
			if len(ctl.ackCalls) != before {
				t.Error("chybné telo sa musí odmietnuť PRED volaním core")
			}
		})
	}
}

// Internal (chyba perzistencie) → 500 bez detailu (writeInternalError).
func TestHandleProblemAcknowledge_Internal(t *testing.T) {
	ctl := newFakeProblemAckControl()
	ctl.forcedAckErr = NewAckInternal()
	srv := newProblemAckServer(ctl)

	rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":24}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// repeat-ack → 200 s predĺžením TTL (flow-ack precedent openapi.go:545): druhý
// ack na tom istom probléme nie je 409, predĺži TTL a vráti ten istý ack ID.
func TestHandleProblemAcknowledge_RepeatExtendsTTL(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	dto1 := decodeDTO(t, postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":6}`))
	if int(dto1["ttl_hours"].(float64)) != 6 {
		t.Errorf("prvý ttl_hours = %v, očakávam 6", dto1["ttl_hours"])
	}
	rec2 := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":48}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("repeat-ack = %d, očakávam 200 (predĺženie TTL, nie 409)", rec2.Code)
	}
	var dto2 problemAckDTO
	if err := json.Unmarshal(rec2.Body.Bytes(), &dto2); err != nil {
		t.Fatalf("teleso nie je JSON: %v", err)
	}
	if dto2.TTLHours != 48 {
		t.Errorf("repeat ttl_hours = %d, očakávam 48 (predĺžené)", dto2.TTLHours)
	}
	if dto1["id"] != dto2.ID {
		t.Errorf("repeat vytvoril nový ack %v != %v (očakávam predĺženie toho istého)", dto1["id"], dto2.ID)
	}
	if len(ctl.ackCalls) != 2 {
		t.Errorf("ackCalls = %d, očakávam 2 (oba zásahy doručené do seamu)", len(ctl.ackCalls))
	}
}

// ---- DELETE /api/v1/acknowledgements/{id} ----------------------------------

// 200 (openapi deklaruje 200 s telom, nie 204 — GET na jednotlivý ack neexistuje).
func TestHandleAcknowledgeDelete_SuccessIs200(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	// vytvor ack (aby byID obsahoval záznam), potom ho zruš
	postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":24}`)

	rec := do(t, srv, http.MethodDelete, "/api/v1/acknowledgements/"+ctl.lastAck.AckID)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, očakávam 200 (openapi deklaruje 200 s telom)", rec.Code)
	}
	var dto problemAckDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	if dto.ID != ctl.lastAck.AckID {
		t.Errorf("DTO.id = %q, očakávam %q", dto.ID, ctl.lastAck.AckID)
	}
	if len(ctl.unackCalls) != 1 || ctl.unackCalls[0] != ctl.lastAck.AckID {
		t.Errorf("unackCalls = %v, očakávam jedno volanie s daným id", ctl.unackCalls)
	}
}

// AckNotFound → 404 problem+json (repo konvencia: ErrNotFound, muterules.go:238).
func TestHandleAcknowledgeDelete_NotFoundIs404(t *testing.T) {
	ctl := newFakeProblemAckControl()
	ctl.forcedUnackErr = NewAckNotFound(ackDeleteID)
	srv := newProblemAckServer(ctl)

	rec := do(t, srv, http.MethodDelete, "/api/v1/acknowledgements/"+ackDeleteID)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, očakávam 404", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "acknowledgement not found" {
		t.Errorf("titulok = %q, očakávam acknowledgement not found", doc.Title)
	}
	wantFieldError(t, doc, "id")
}

// AckInactive (už expirovaný/neaktívny) → 409 (DELETE nemá čo re-armovať).
func TestHandleAcknowledgeDelete_InactiveIs409(t *testing.T) {
	ctl := newFakeProblemAckControl()
	ctl.forcedUnackErr = NewAckInactive(ackDeleteID)
	srv := newProblemAckServer(ctl)

	rec := do(t, srv, http.MethodDelete, "/api/v1/acknowledgements/"+ackDeleteID)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "acknowledgement inactive" {
		t.Errorf("titulok = %q, očakávam acknowledgement inactive", doc.Title)
	}
}

// Internal → 500 bez detailu.
func TestHandleAcknowledgeDelete_Internal(t *testing.T) {
	ctl := newFakeProblemAckControl()
	ctl.forcedUnackErr = NewAckInternal()
	srv := newProblemAckServer(ctl)

	rec := do(t, srv, http.MethodDelete, "/api/v1/acknowledgements/"+ackDeleteID)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// ---- route prítomnosť (seam kultúra: nil ⇒ route sa NEREGISTRUJE ⇒ 404) -----

// So seamom: obe route odpovedajú (nie 404) — handler sa vykonal.
func TestProblemAckRoutes_PresentWhenSeamMounted(t *testing.T) {
	ctl := newFakeProblemAckControl()
	srv := newProblemAckServer(ctl)

	rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":24}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("acknowledge = %d, očakávam 200 (seam nasadený, route registrovaná); telo=%s", rec.Code, rec.Body.String())
	}
	// DELETE route tiež registrovaná: zrušenie existujúceho acku = 200 (nie 404 —
	// 404 by znamenalo buď nezaregistrovanú route, alebo handler-chybu, nie chi-default).
	rec2 := do(t, srv, http.MethodDelete, "/api/v1/acknowledgements/"+ctl.lastAck.AckID)
	if rec2.Code != http.StatusOK {
		t.Fatalf("delete = %d, očakávam 200 (seam nasadený, route registrovaná); telo=%s", rec2.Code, rec2.Body.String())
	}
}

// Bez seamu: obe route vracajú chi 404 (nezaregistrované) pre každého rovnako —
// žiadna auth evaluácia (rovnaký invariant ako planned cesty v rbac_matrix_test).
func TestProblemAckRoutes_AbsentWithoutSeam(t *testing.T) {
	srv := newProblemAckServer(nil) // bez WithProblemAckControl

	rec := postBody(t, srv, "/api/v1/problems/"+probAckID+"/acknowledge", `{"ttl_hours":24}`)
	if rec.Code != http.StatusNotFound {
		t.Errorf("acknowledge = %d, očakávam 404 (route nezaregistrovaná bez seamu)", rec.Code)
	}
	rec2 := do(t, srv, http.MethodDelete, "/api/v1/acknowledgements/"+ackDeleteID)
	if rec2.Code != http.StatusNotFound {
		t.Errorf("delete = %d, očakávam 404 (route nezaregistrovaná bez seamu)", rec2.Code)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
