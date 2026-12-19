// Kontraktové testy mutačného API FlowAcknowledgementu (requirement, GitLab issue
// #14; „Manuálne ovládanie cez REST API", UC-11) a
// ZLÚČENÉHO čítacieho pohľadu (GET /api/v1/flows).
//
// DVE VETVY MONTÁŽE (pitfall note): server bez WithFlowAcks (mutačné route
// sa NEREGISTRUJÚ → 404) aj server s nasadenými seam-y (plný kontrakt).
// Testovať len injectovanú vetvu by nechalo defaultnú cestu ujsť do produkcie.
//
// Vrstva api nesmie importovať triage (§4.5) — preto aj testy pracujú
// so stubmi seamov (FlowAckReader / FlowAckControl), nie so skutočným
// strojom. Rozhodovacia logika patrí pod triage/flowack_test.go.
//
// Helpery do/decodeEnvelope/envelopeItems/sampleInventory/fakeInventory sú
// z flows_test.go (ten istý balík) — žiadna duplicitná definícia.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ---- stuby seam-ov ---------------------------------------------------------

// ackReaderStub — FlowAckReader (čítací pohľad, zlučuje sa do GET /api/v1/flows).
type ackReaderStub struct {
	recs []domain.FlowAckRecord
}

func (r *ackReaderStub) ListFlowAcks() []domain.FlowAckRecord {
	out := make([]domain.FlowAckRecord, len(r.recs))
	copy(out, r.recs)
	sort.Slice(out, func(i, j int) bool { return out[i].Flow < out[j].Flow })
	return out
}

func (r *ackReaderStub) FlowAckByName(name string) (domain.FlowAckRecord, bool) {
	want := strings.ToLower(strings.TrimSpace(name))
	for _, rec := range r.recs {
		if strings.ToLower(rec.Flow) == want {
			return rec, true
		}
	}
	return domain.FlowAckRecord{}, false
}

// upsert — zavolá stub Acknowledge/Rearm a zrkadlí to do čítacieho pohľadu
// (POST → GET integrácia v jednom teste).
func (r *ackReaderStub) upsert(rec domain.FlowAckRecord) {
	key := strings.ToLower(rec.Flow)
	for i, have := range r.recs {
		if strings.ToLower(have.Flow) == key {
			r.recs[i] = rec
			return
		}
	}
	r.recs = append(r.recs, rec)
}

// ctlCall — čo core efektívne dostalo (rozsah TTL sa overuje v CORE, nie tu:
// 422 je teda dôkaz, že hranicu vynútil core a nie náhoda v API).
type ctlCall struct {
	method    string
	flow      string
	ttlHours  int
	note      string
	createdBy string
}

// ackCtlStub — FlowAckControl s rovnakou rozsahovou logikou ako core
// (≤ 0 → ErrAckTTLNonPositive, > max → ErrAckTTLTooLong) a voliteľnou
// vynútenou chybou perzistencie (→ 503).
type ackCtlStub struct {
	reader     *ackReaderStub
	maxTTL     int
	defaultTTL int
	forcedErr  error
	calls      []ctlCall
	now        func() time.Time
}

func newAckCtlStub(reader *ackReaderStub) *ackCtlStub {
	if reader == nil {
		reader = &ackReaderStub{}
	}
	return &ackCtlStub{reader: reader, maxTTL: 168, defaultTTL: 24, now: func() time.Time {
		return time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)
	}}
}

func (c *ackCtlStub) DefaultTTLHours() int { return c.defaultTTL }
func (c *ackCtlStub) TTLMaxHours() int     { return c.maxTTL }

func (c *ackCtlStub) Acknowledge(_ context.Context, flow string, ttlHours int, note, createdBy string) (domain.FlowAckRecord, error) {
	return c.acknowledge(flow, ttlHours, note, createdBy)
}

func (c *ackCtlStub) acknowledge(flow string, ttlHours int, note, createdBy string) (domain.FlowAckRecord, error) {
	c.calls = append(c.calls, ctlCall{method: "ack", flow: flow, ttlHours: ttlHours, note: note, createdBy: createdBy})
	if c.forcedErr != nil {
		return domain.FlowAckRecord{}, c.forcedErr
	}
	key := strings.ToLower(strings.TrimSpace(flow))
	if key == "" {
		return domain.FlowAckRecord{}, domain.ErrAckFlowName
	}
	if ttlHours <= 0 {
		return domain.FlowAckRecord{}, fmt.Errorf("%w: %d", domain.ErrAckTTLNonPositive, ttlHours)
	}
	if ttlHours > c.maxTTL {
		return domain.FlowAckRecord{}, fmt.Errorf("%w: %d h, max %d h", domain.ErrAckTTLTooLong, ttlHours, c.maxTTL)
	}
	now := c.now()
	rec := domain.FlowAckRecord{
		Flow: key, State: domain.FlowAckNoise, TTLHours: ttlHours,
		ExpiresAt: now.Add(time.Duration(ttlHours) * time.Hour), AckedAt: now,
		Note: note, CreatedBy: createdBy, LastReason: "acknowledged",
	}
	c.reader.upsert(rec)
	return rec, nil
}

func (c *ackCtlStub) rearm(flow, createdBy string) (domain.FlowAckRecord, error) {
	c.calls = append(c.calls, ctlCall{method: "rearm", flow: flow, createdBy: createdBy})
	if c.forcedErr != nil {
		return domain.FlowAckRecord{}, c.forcedErr
	}
	key := strings.ToLower(strings.TrimSpace(flow))
	if key == "" {
		return domain.FlowAckRecord{}, domain.ErrAckFlowName
	}
	now := c.now()
	rec := domain.FlowAckRecord{
		Flow: key, State: domain.FlowAckActive, LastReason: "manual_rearm",
		CreatedBy: createdBy, AckedAt: now,
	}
	c.reader.upsert(rec)
	return rec, nil
}

func (c *ackCtlStub) Rearm(_ context.Context, flow, createdBy string) (domain.FlowAckRecord, error) {
	return c.rearm(flow, createdBy)
}

// newAckServer — montáž podľa toho, ktoré seam-y sú nasadené (nil = nenasadené).
//
// Signing key kurzora sa posiela spolu s inventárom: GET /api/v1/flows je
// kurzorový endpoint a bez kľúča by odpovedal 500 (cursorGuard). Kľúč teda
// NIE JE voľba testu — je to podmienka, za ktorej tá montáž existuje aj
// v produkcii; defaultnú vetvu (bez seamu) testujú iné prípady.
func newAckServer(inv FlowInventory, reader FlowAckReader, ctl FlowAckControl) *Server {
	var opts []ServerOption
	if inv != nil {
		opts = append(opts, WithFlowInventory(inv), WithCursorHMACKey(testCursorKey))
	}
	if reader != nil || ctl != nil {
		opts = append(opts, WithFlowAcks(reader, ctl))
	}
	return NewServer(domain.Config{Version: "test"}, opts...)
}

// postBody — POST s telom (prázdny reťazec = „curl bez --data").
func postBody(t *testing.T, h http.Handler, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decodeProblem — RFC 9457 dokument chyby (štruktúra, nie podreťazec).
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) problemDoc {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, očakávam application/problem+json (docs/02 §2.7.2); telo = %s", ct, rec.Body.String())
	}
	var doc problemDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("problem+json sa nedá čítať: %v (%s)", err, rec.Body.String())
	}
	if doc.Status != rec.Code {
		t.Errorf("problem.status = %d, HTTP = %d (nesmú sa rozísť)", doc.Status, rec.Code)
	}
	if doc.Title == "" {
		t.Errorf("problem bez titulku: %+v", doc)
	}
	return doc
}

// wantFieldError — validačná chyba konkrétneho poľa s hintom (agent sa má
// opraviť sám bez ľudského zásahu).
func wantFieldError(t *testing.T, doc problemDoc, field string) {
	t.Helper()
	if len(doc.Errors) == 0 {
		t.Fatalf("errors prázdne, očakávam pola %q s hintom: %+v", field, doc)
	}
	for _, fe := range doc.Errors {
		if fe.Field == field {
			if fe.Hint == "" {
				t.Errorf("hint poľa %q je prázdny: %+v", field, fe)
			}
			return
		}
	}
	t.Errorf("errors = %+v, očakávam pola %q", doc.Errors, field)
}

// decodeDTO — odpoveď mutačného endpointu do mapy (overuje VYŽAROVANÝ tvar).
func decodeDTO(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, očakávam application/json", ct)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("neplatný JSON: %v (%s)", err, rec.Body.String())
	}
	return out
}

// ---- POST …/acknowledge ----------------------------------------------------

func TestFlowAcknowledgeValid(t *testing.T) {
	reader := &ackReaderStub{}
	ctl := newAckCtlStub(reader)
	srv := newAckServer(nil, reader, ctl)

	rec := postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge",
		`{"ttl_hours":12,"note":"známy false-positive","created_by":"op"}`)
	dto := decodeDTO(t, rec)

	if dto["state"] != "acknowledged_noise" || dto["muted"] != true {
		t.Errorf("DTO = %v, očakávam acknowledged_noise + muted=true", dto)
	}
	if dto["flow"] != "prometheus_node_health" {
		t.Errorf("flow = %v, očakávam normalizované meno", dto["flow"])
	}
	if int(dto["ttl_hours"].(float64)) != 12 {
		t.Errorf("ttl_hours = %v, očakávam 12", dto["ttl_hours"])
	}
	if dto["note"] != "známy false-positive" || dto["created_by"] != "op" {
		t.Errorf("audit polia = %v/%v (docs/03:266 kedy-kým-prečo)", dto["note"], dto["created_by"])
	}
	if dto["last_reason"] != "acknowledged" {
		t.Errorf("last_reason = %v, očakávam acknowledged", dto["last_reason"])
	}
	// Časy RFC 3339 UTC (§2.7.2): koncové Z AND parse-ovateľnosť.
	for _, k := range []string{"expires_at", "acked_at"} {
		v, ok := dto[k].(string)
		if !ok {
			t.Fatalf("%s chýba: %v", k, dto)
		}
		if !strings.HasSuffix(v, "Z") {
			t.Errorf("%s = %q, očakávam UTC (Z)", k, v)
		}
		if _, err := time.Parse(time.RFC3339, v); err != nil {
			t.Errorf("%s = %q nie je RFC 3339: %v", k, v, err)
		}
	}
	// last_recheck: nulový čas sa nevynechá ticho ako platný — pole chýba
	// (mut ešte nebol re-validovaný), rok 1 by klamal.
	if _, ok := dto["last_recheck"]; ok {
		t.Errorf("last_recheck = %v, čerstvý mut ho ešte nemá", dto["last_recheck"])
	}
	if links, ok := dto["_links"].(map[string]any); !ok || links["self"] != "/api/v1/flows/prometheus_node_health" {
		t.Errorf("_links = %v, očakávam self na profila flowu", dto["_links"])
	}
	if ev, ok := dto["events_while_muted"]; !ok {
		t.Error("events_while_muted musí byť vždy prítomné (dokaz počítania, nie voliteľné)")
	} else if int(ev.(float64)) != 0 {
		t.Errorf("events_while_muted = %v, očakávam 0", ev)
	}

	if len(ctl.calls) != 1 {
		t.Fatalf("core volaní = %d, očakávam 1", len(ctl.calls))
	}
	if got := ctl.calls[0]; got.method != "ack" || got.ttlHours != 12 || got.createdBy != "op" {
		t.Errorf("call = %+v, očakávam ack/12/op", got)
	}
}

func TestFlowAcknowledgeDefaultsAndNormalization(t *testing.T) {
	reader := &ackReaderStub{}
	ctl := newAckCtlStub(reader)
	srv := newAckServer(nil, reader, ctl)

	// Prázdne telo = defaulta + menená identita (auth je requirement: klientské
	// meno sa netvári ako overené).
	dto := decodeDTO(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge", ""))
	if int(dto["ttl_hours"].(float64)) != 24 {
		t.Errorf("ttl_hours = %v, očakávam serverovú defaultu 24 (ana/05 UC-11)", dto["ttl_hours"])
	}
	if dto["created_by"] != "unauthenticated-api" {
		t.Errorf("created_by = %v, očakávam unauthenticated-api", dto["created_by"])
	}
	// Prázdne note sa nevyžaruje (omitempty) — „bez poznámky" ≠ „prázdna poznámka".
	if _, ok := dto["note"]; ok {
		t.Errorf("note = %v, prázdna nota sa nemá vyžarovať", dto["note"])
	}

	// Meno sa normalizuje rovnako ako v L1 a NEoveruje proti inventáru
	// (404 by zabránil ovládať mut, ktorý práve platí po reštarte procesu).
	dto = decodeDTO(t, postBody(t, srv, "/api/v1/flows/PROMETHEUS_NODE_HEALTH/acknowledge", `{"ttl_hours":1}`))
	if dto["flow"] != "prometheus_node_health" {
		t.Errorf("flow = %v, očakávam normalizovaný tvar", dto["flow"])
	}
	// API trimne, ale nespadá na lowercase — normalizácia je kontrakt core
	// (l1.go normalizeFlowName), API ju neduplikuje.
	if got := ctl.calls[len(ctl.calls)-1]; got.flow != "PROMETHEUS_NODE_HEALTH" {
		t.Errorf("core dostal %q, očakávam trimnuté a verbatim veľké písmená", got.flow)
	}

	// TTL absent ≠ 0: „neprítomné" ide na defaultu, explicitná nula je chyba.
	if n := len(ctl.calls); ctl.calls[n-1].ttlHours != 1 {
		t.Errorf("ttlHours = %d, očakávam 1", ctl.calls[n-1].ttlHours)
	}
}

func TestFlowAcknowledgeValidation400(t *testing.T) {
	ctl := newAckCtlStub(nil)
	srv := newAckServer(nil, &ackReaderStub{}, ctl)

	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"malformed JSON", `{`, "body"},
		{"neplatná hodnota", `{"ttl_hours": "dvesto"}`, "body"},
		{"preklep v kľúči sa nesmie ticho prejsť", `{"ttl_hour": 2}`, "body"},
		{"dva dokumenty v jednom tele", `{}{}`, "body"},
		{"explicitná nula nie je defaulta", `{"ttl_hours": 0}`, "ttl_hours"},
		{"záporné TTL", `{"ttl_hours": -3}`, "ttl_hours"},
		{"telo nad limitom", `{"note": "` + strings.Repeat("x", 5<<10) + `"}`, "body"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := len(ctl.calls)
			doc := decodeProblem(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge", c.body))
			if doc.Status != http.StatusBadRequest {
				t.Fatalf("status = %d, očakávam 400", doc.Status)
			}
			wantFieldError(t, doc, c.field)
			if len(ctl.calls) != before {
				t.Error("chybné telo sa musí odmietnuť PRED volaním core")
			}
		})
	}
}

func TestFlowAcknowledgeTTLTooLongIs422(t *testing.T) {
	ctl := newAckCtlStub(nil)
	srv := newAckServer(nil, &ackReaderStub{}, ctl)

	before := len(ctl.calls)
	doc := decodeProblem(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge", `{"ttl_hours": 200}`))
	if doc.Status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (well-formed hodnota mimo rozsahu)", doc.Status)
	}
	wantFieldError(t, doc, "ttl_hours")
	hint := doc.Errors[0].Hint
	if !strings.Contains(hint, "168") || !strings.Contains(hint, "GNOT_ACK_TTL_MAX") {
		t.Errorf("hint = %q, očakávam menovanú hranicu 168 + prepínač (agent sa má opravil sám)", hint)
	}
	// Hranicu vynútil CORE (nie predbežná kontrola API): core zavolaný bol.
	if len(ctl.calls) != before+1 {
		t.Errorf("core volaní = %d, očakávam %d (422 pochádza z core)", len(ctl.calls)-before, 1)
	}
	// Presne na stropom je platné (horná hranica inkluzívna).
	if rec := postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge", `{"ttl_hours": 168}`); rec.Code != http.StatusOK {
		t.Errorf("ttl_hours 168 = %d, očakávam 200 (max je platná hodnota)", rec.Code)
	}
}

func TestFlowAckStoreUnavailableIs503(t *testing.T) {
	// „Control seam absent" v praktickom zmysle: route je registrovaná, ale
	// perzistencia za ním nie je — mutáciu nemožno sľúbiť.
	// Core to hlási ErrAckNoStore a to je 503, nie 500: príčina je
	// konfigurácia služby, klient má skúsiť znova.
	ctl := newAckCtlStub(nil)
	ctl.forcedErr = domain.ErrAckNoStore
	srv := newAckServer(nil, &ackReaderStub{}, ctl)

	doc := decodeProblem(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge", `{"ttl_hours": 24}`))
	if doc.Status != http.StatusServiceUnavailable {
		t.Errorf("acknowledge = %d, očakávam 503 (bez perzistencie nemožno mutáciu sľúbiť)", doc.Status)
	}
	doc = decodeProblem(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/rearm", ``))
	if doc.Status != http.StatusServiceUnavailable {
		t.Errorf("rearm = %d, očakávam 503", doc.Status)
	}
}

func TestFlowAcknowledgeUnknownIs500NotLeak(t *testing.T) {
	ctl := newAckCtlStub(nil)
	ctl.forcedErr = fmt.Errorf("store: orbit insert: %w", fmt.Errorf("deadlock detected"))
	srv := newAckServer(nil, &ackReaderStub{}, ctl)

	doc := decodeProblem(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/acknowledge", `{}`))
	if doc.Status != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500 (neznáma chyba core)", doc.Status)
	}
	if strings.Contains(doc.Detail+doc.Title, "deadlock") {
		t.Errorf("interná hláška presočuje na drôt: %+v", doc)
	}
}

// ---- POST …/rearm ----------------------------------------------------------

func TestFlowRearm(t *testing.T) {
	reader := &ackReaderStub{recs: []domain.FlowAckRecord{{
		Flow: "prometheus_node_health", State: domain.FlowAckNoise, TTLHours: 24,
		ExpiresAt: time.Date(2026, 9, 6, 22, 0, 0, 0, time.UTC),
	}}}
	ctl := newAckCtlStub(reader)
	srv := newAckServer(nil, reader, ctl)

	dto := decodeDTO(t, postBody(t, srv, "/api/v1/flows/prometheus_node_health/rearm", `{"created_by":"op"}`))
	if dto["state"] != "active" || dto["muted"] != false {
		t.Errorf("DTO = %v, očakávam active + muted=false", dto)
	}
	if dto["last_reason"] != "manual_rearm" {
		t.Errorf("last_reason = %v, očakávam manual_rearm", dto["last_reason"])
	}
	if dto["created_by"] != "op" {
		t.Errorf("created_by = %v, očakávam op", dto["created_by"])
	}

	// Idempotencia: opakovaný re-arm nie je 409 — cieľový stav je splnený.
	again := postBody(t, srv, "/api/v1/flows/prometheus_node_health/rearm", `{"created_by":"op"}`)
	if again.Code != http.StatusOK {
		t.Errorf("druhý rearm = %d, očakávam 200 (nie 409)", again.Code)
	}

	// Prázdne telo je korektný zásah (curl bez --data).
	if rec := postBody(t, srv, "/api/v1/flows/iny_flow/rearm", ""); rec.Code != http.StatusOK {
		t.Errorf("rearm bez tela = %d, očakávam 200", rec.Code)
	}
	doc := decodeProblem(t, postBody(t, srv, "/api/v1/flows/iny_flow/rearm", `{"created_by":`))
	if doc.Status != http.StatusBadRequest {
		t.Errorf("malformed telo = %d, očakávam 400", doc.Status)
	}
}

// ---- default cesta montáže (pitfall note) ---------------------------------

// TestFlowAckRoutesNotRegisteredByDefault — server BEZ WithFlowAcks: mutačné
// route sa neregistrujú (404), GET inventár ale beží ďalej a vrací pravdu
// („muted false, žiadny ack stav"). healthz 200 = 404 je len o these routes.
func TestFlowAckRoutesNotRegisteredByDefault(t *testing.T) {
	srv := newAckServer(sampleInventory(), nil, nil)

	for _, target := range []string{
		"/api/v1/flows/prometheus_node_health/acknowledge",
		"/api/v1/flows/prometheus_node_health/rearm",
	} {
		rec := postBody(t, srv, target, `{}`)
		if rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, očakávam 404 (ack seam nenasadený)", target, rec.Code)
		}
	}
	if got := postBody(t, srv, "/healthz", ""); got.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /healthz = %d, očakávam 405 (server žije, route existuje)", got.Code)
	}
	if got := do(t, srv, http.MethodGet, "/healthz"); got.Code != http.StatusOK {
		t.Errorf("GET /healthz = %d, očakávam 200", got.Code)
	}

	// GET veta je nezávislá od mutacieho seamu: inventár je nasadený, ack
	// stav nie → pole muted false a žiadne ack polia (nie null, nie false
	// stav „nikto nevie").
	env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows"))
	for _, raw := range envelopeItems(t, env) {
		item := raw.(map[string]any)
		if item["muted"] != false {
			t.Errorf("%v: muted = %v, očakávam false", item["name"], item["muted"])
		}
		for _, k := range []string{"ack_state", "ack_expires_at", "last_recheck", "ack_reason", "ack_events_while_muted"} {
			if _, ok := item[k]; ok {
				t.Errorf("%v: kľúč %q sa nemá vyžarovať bez ack seamu", item["name"], k)
			}
		}
	}
	// Bez ack stavu filter `muted=true` vrací prázdny zoznam (neklame).
	empty := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?muted=true"))
	if len(envelopeItems(t, empty)) != 0 {
		t.Errorf("muted=true bez ack seamu = %v, očakávam prázdny výsledok", empty["items"])
	}
}

// ---- GET merge (inventár ∪ ack stavy) --------------------------------------

// mergedFixture — inventár (3 flowy) + ack stavy: jeden na inventárnom flowi,
// jeden ACK-ONLY (inventár ho nevidí — čerstvý proces, E-10 ale ack má),
// jeden vypršaný (reason ttl_expired → ACTIVE).
func mergedFixture() (*fakeInventory, *ackReaderStub) {
	inv := sampleInventory()
	t0 := time.Date(2026, 9, 6, 10, 0, 0, 0, time.UTC)
	return inv, &ackReaderStub{recs: []domain.FlowAckRecord{
		{
			Flow: "prometheus_node_health", State: domain.FlowAckNoise, TTLHours: 24,
			ExpiresAt: t0.Add(24 * time.Hour), AckedAt: t0,
			Note: "známy šum", CreatedBy: "op",
			LastRecheck: t0.Add(2 * time.Hour), LastReason: "recheck_ok",
			EventsWhileMuted: 42,
		},
		{
			Flow: "ack_only_flow", State: domain.FlowAckNoise, TTLHours: 24,
			ExpiresAt: t0.Add(24 * time.Hour), AckedAt: t0,
			LastReason: "acknowledged", EventsWhileMuted: 7,
		},
		{
			Flow: "prometheus_litellm_failed_requests", State: domain.FlowAckActive,
			TTLHours: 24, ExpiresAt: t0.Add(-time.Hour), AckedAt: t0.Add(-25 * time.Hour),
			LastReason: "ttl_expired",
		},
	}}
}

func TestFlowsMergeAckState(t *testing.T) {
	inv, reader := mergedFixture()
	srv := newAckServer(inv, reader, nil)

	env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows"))
	items := envelopeItems(t, env)
	if len(items) != 4 || int(env["total_estimate"].(float64)) != 4 {
		t.Fatalf("položiek = %d / total %v, očakávam 4/4 (ZJEDNOTENÝ zoznam: inventár ∪ ack)",
			len(items), env["total_estimate"])
	}
	want := []string{"ack_only_flow", "alpha_silent_flow", "prometheus_litellm_failed_requests", "prometheus_node_health"}
	for i, w := range want {
		if got := items[i].(map[string]any)["name"]; got != w {
			t.Errorf("poradie %d = %v, očakávam %q", i, got, w)
		}
	}

	// Inventárny flow s ack stavom: muted=true + ack polia naplnené.
	node := items[3].(map[string]any)
	if node["muted"] != true {
		t.Errorf("muted = %v, očakávam true (ack stav patrí flowu)", node["muted"])
	}
	if node["ack_state"] != "acknowledged_noise" {
		t.Errorf("ack_state = %v, očakávam acknowledged_noise", node["ack_state"])
	}
	if node["ack_reason"] != "recheck_ok" || node["ack_note"] != "známy šum" {
		t.Errorf("ack_reason/ack_note = %v/%v, očakávam recheck_ok/známy šum", node["ack_reason"], node["ack_note"])
	}
	if ev := int(node["ack_events_while_muted"].(float64)); ev != 42 {
		t.Errorf("ack_events_while_muted = %d, očakávam 42 (mute počítá, docs/03:258)", ev)
	}
	for _, k := range []string{"ack_expires_at", "last_recheck"} {
		v, ok := node[k].(string)
		if !ok || !strings.HasSuffix(v, "Z") {
			t.Errorf("%s = %v, očakávam RFC 3339 UTC", k, node[k])
		} else if _, err := time.Parse(time.RFC3339, v); err != nil {
			t.Errorf("%s = %q nie je RFC 3339: %v", k, v, err)
		}
	}
	// Utlmený flow si inventárne polia necháva (last_seen ≠ mute).
	if node["last_seen"] == nil || node["events"] == nil {
		t.Errorf("inventárne polia zmizli pri ack zlúčení: %v", node)
	}

	// ACK-ONLY flow: inventár ho nevidí, MUŠÍ ostať viditeľný (inak by
	// reštart stratil mut z pohľadu operátora —).
	ackOnly := items[0].(map[string]any)
	if ackOnly["name"] != "ack_only_flow" || ackOnly["muted"] != true {
		t.Fatalf("ack-only položka = %v, očakávam ack_only_flow + muted", ackOnly)
	}
	if ackOnly["state"] != "off" {
		t.Errorf("ack-only state = %v, očakávam off (žiadne pozorovanie → OFF, statetracker)", ackOnly["state"])
	}
	if ackOnly["ack_state"] != "acknowledged_noise" || int(ackOnly["ack_events_while_muted"].(float64)) != 7 {
		t.Errorf("ack-only ack polia = %v/%v", ackOnly["ack_state"], ackOnly["ack_events_while_muted"])
	}
	if _, ok := ackOnly["last_recheck"]; ok {
		t.Errorf("last_recheck = %v, nulový čas sa nemá vyžarovať", ackOnly["last_recheck"])
	}

	// Vypršaný ack: INVENTÁRNY verdikt platí (flow je ON), ack_state active
	// + reason ttl_expired (prečo už nie je utlmený).
	litellm := items[2].(map[string]any)
	if litellm["muted"] != false {
		t.Errorf("vypršaný ack: muted = %v, očakávam false", litellm["muted"])
	}
	if litellm["ack_state"] != "active" || litellm["ack_reason"] != "ttl_expired" {
		t.Errorf("vypršaný ack = %v/%v, očakávam active/ttl_expired", litellm["ack_state"], litellm["ack_reason"])
	}

	// Flow bez ack stavu: ack polia sa nevyžarujú (nie null).
	alpha := items[1].(map[string]any)
	if _, ok := alpha["ack_state"]; ok {
		t.Errorf("flow bez ack má ack_state = %v, nemá sa vyžarovať", alpha["ack_state"])
	}
}

func TestFlowsMutedFilterEffective(t *testing.T) {
	inv, reader := mergedFixture()
	srv := newAckServer(inv, reader, nil)

	names := func(query string) []string {
		t.Helper()
		env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows"+query))
		out := make([]string, 0, 4)
		for _, raw := range envelopeItems(t, env) {
			out = append(out, raw.(map[string]any)["name"].(string))
		}
		if tot := int(env["total_estimate"].(float64)); tot != len(out) {
			t.Errorf("%s: total_estimate = %d, vrátených %d (filter musí súhlasiť)", query, tot, len(out))
		}
		return out
	}

	muted := names("?muted=true")
	if len(muted) != 2 || muted[0] != "ack_only_flow" || muted[1] != "prometheus_node_health" {
		t.Errorf("muted=true = %v, očakávam [ack_only_flow prometheus_node_health]", muted)
	}
	unmuted := names("?muted=false")
	if len(unmuted) != 2 || unmuted[0] != "alpha_silent_flow" || unmuted[1] != "prometheus_litellm_failed_requests" {
		t.Errorf("muted=false = %v, očakávam zvyšné 2 flowy", unmuted)
	}
	// Kombinácia s category: filter sa skladajú (muted nie je exclusivity).
	if got := names("?category=prometheus&muted=true"); len(got) != 1 || got[0] != "prometheus_node_health" {
		t.Errorf("category+muted = %v, očakávam [prometheus_node_health]", got)
	}
}

func TestFlowDetailMergedWithAck(t *testing.T) {
	inv, reader := mergedFixture()
	srv := newAckServer(inv, reader, nil)

	// Inventárny + ack: 200 s ack stavom.
	rec := do(t, srv, http.MethodGet, "/api/v1/flows/prometheus_node_health")
	dto := decodeDTO(t, rec)
	if dto["muted"] != true || dto["ack_state"] != "acknowledged_noise" {
		t.Errorf("profil = %v, očakávam muted + acknowledged_noise", dto)
	}

	// Ack-only flow: 200 (NIE 404) — mut je faktum v E-10 a operátor si ho
	// má vypýtať aj bez inventárneho záznamu.
	if got := do(t, srv, http.MethodGet, "/api/v1/flows/ack_only_flow"); got.Code != http.StatusOK {
		t.Errorf("ack-only profil = %d, očakávam 200", got.Code)
	} else if decodeDTO(t, got)["ack_state"] != "acknowledged_noise" {
		t.Errorf("ack-only profil neobsahuje ack stav: %s", got.Body.String())
	}

	// 404 len pre flow, o ktorom NEVIETIC NIČ.
	prob := decodeProblem(t, do(t, srv, http.MethodGet, "/api/v1/flows/neexistujuci_flow"))
	if prob.Status != http.StatusNotFound {
		t.Errorf("neznámy flow = %d, očakávam 404", prob.Status)
	}

	// Normalizované hľadanie (veľké písmená) trafia ack stav tiež.
	if got := do(t, srv, http.MethodGet, "/api/v1/flows/PROMETHEUS_NODE_HEALTH"); got.Code != http.StatusOK {
		t.Errorf("profil veľkými písmenami = %d, očakávam 200", got.Code)
	}
}

// POST → GET integrácia: jedny seam-y, jeden čítací pohľad (ack stav sa
// MUSÍ objaviť v inventári okamžite — inak by operátor nevidel vlastný zásah).
func TestFlowAcknowledgeThenListShowsMuted(t *testing.T) {
	reader := &ackReaderStub{}
	ctl := newAckCtlStub(reader)
	srv := newAckServer(sampleInventory(), reader, ctl)

	if rec := postBody(t, srv, "/api/v1/flows/prometheus_litellm_failed_requests/acknowledge",
		`{"ttl_hours":24,"note":"šum"} `); rec.Code != http.StatusOK {
		t.Fatalf("acknowledge = %d, telo = %s", rec.Code, rec.Body.String())
	}
	env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?muted=true"))
	items := envelopeItems(t, env)
	if len(items) != 1 {
		t.Fatalf("muted=true = %v, očakávam 1 položku", env["items"])
	}
	item := items[0].(map[string]any)
	if item["name"] != "prometheus_litellm_failed_requests" || item["muted"] != true {
		t.Errorf("položka = %v, očakávam acknutý flow utlmený", item)
	}
	if item["ack_note"] != "šum" {
		t.Errorf("ack_note = %v, očakávam šum", item["ack_note"])
	}

	// Re-arm sa v zozname prejaví okamžite (muted false, ack_state active).
	if rec := postBody(t, srv, "/api/v1/flows/prometheus_litellm_failed_requests/rearm", ""); rec.Code != http.StatusOK {
		t.Fatalf("rearm = %d", rec.Code)
	}
	if env := decodeEnvelope(t, do(t, srv, http.MethodGet, "/api/v1/flows?muted=true")); len(envelopeItems(t, env)) != 0 {
		t.Errorf("po re-arme je stále niečo utlmené: %v", env["items"])
	}
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
