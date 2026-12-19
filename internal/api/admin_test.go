// Kontraktové testy admin runtime/maintenance/reprocess/usage (requirement, GitLab
// frozen-spec S6, §4.5/§2.7.2).
//
// Rovnaký režim ako config_test.go/actions_test.go: api nesmie importovať
// core/store (§4.5), preto testy pracujú s fake seam-mi (api-lokálna
// slovná zásoba RuntimeProfile/ReprocessOutcome/…), nie so skutočným core
// config.RuntimeConfig ani store. Rozhodovacia logika (SetMaxConcurrent bounds,
// Loki re-ingest, token_cost agregácia) patrí pod core/store testy; tu meriame
// IBA mapovanie seam-výsledok → HTTP (handler kontrakt) + validáciu tela + route
// prítomnosť.
//
// ŠTVRTÉ VETVY MONTÁŽE (pitfall note): server bez WithX (route sa NEREGISTRUJÚ
// → 404) aj server s nasadeným seamom (plný kontrakt). Testovať len injectovanú
// vetvu by nechalo defaultnú cestu ujsť do produkcie.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---- fake seam-y (api-lokálna slovná zásoba, žiadna core/store logika) --------

type fakeRuntimeControl struct {
	profile  RuntimeProfile
	getErr   error
	setErr   error
	setCalls []int
}

func newFakeRuntimeControl() *fakeRuntimeControl {
	return &fakeRuntimeControl{profile: RuntimeProfile{
		MaxConcurrent:         4,
		IngestIntervalSeconds: 300,
		RateLimitPerMinute:    30,
		Maintenance:           false,
	}}
}

func (f *fakeRuntimeControl) Runtime() (RuntimeProfile, error) {
	return f.profile, f.getErr
}

func (f *fakeRuntimeControl) SetRuntime(_ context.Context, maxConcurrent int) (RuntimeProfile, error) {
	f.setCalls = append(f.setCalls, maxConcurrent)
	if f.setErr != nil {
		return RuntimeProfile{}, f.setErr
	}
	p := f.profile
	p.MaxConcurrent = maxConcurrent
	return p, nil
}

type fakeMaintenanceControl struct {
	err   error
	calls []bool
}

func (f *fakeMaintenanceControl) SetMaintenance(_ context.Context, enabled bool) (MaintenanceState, error) {
	f.calls = append(f.calls, enabled)
	if f.err != nil {
		return MaintenanceState{}, f.err
	}
	return MaintenanceState{Enabled: enabled}, nil
}

type reprocessCall struct {
	from time.Time
	to   time.Time
}

type fakeReprocessControl struct {
	outcome ReprocessOutcome
	err     error
	calls   []reprocessCall
}

func newFakeReprocessControl() *fakeReprocessControl {
	return &fakeReprocessControl{outcome: ReprocessOutcome{Status: "accepted"}}
}

func (f *fakeReprocessControl) Reprocess(_ context.Context, from, to time.Time) (ReprocessOutcome, error) {
	f.calls = append(f.calls, reprocessCall{from: from, to: to})
	if f.err != nil {
		return ReprocessOutcome{}, f.err
	}
	return f.outcome, nil
}

type fakeUsageReader struct {
	report UsageReport
	err    error
	calls  []int
}

func newFakeUsageReader() *fakeUsageReader {
	return &fakeUsageReader{report: UsageReport{
		Days:    []UsageDay{{Date: "2026-09-01", Tokens: 100}},
		ByModel: []UsageModel{{Model: "glm-5.3", Tokens: 100}},
		Recent:  []UsageRecent{{InvestigationID: "inv-1", AgentModel: "glm-5.3", VerifierModel: "glm-5.3", Tokens: 50}},
	}}
}

func (f *fakeUsageReader) Usage(_ context.Context, days int) (UsageReport, error) {
	f.calls = append(f.calls, days)
	if f.err != nil {
		return UsageReport{}, f.err
	}
	return f.report, nil
}

// ---- helpers ----------------------------------------------------------------

func getAdmin(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// putAdmin — PUT s telom (pre PUT /api/v1/admin/runtime).
func putAdmin(t *testing.T, h http.Handler, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeRuntimeDTO(t *testing.T, rec *httptest.ResponseRecorder) runtimeProfileDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s (očakávam 200)", rec.Code, rec.Body.String())
	}
	var dto runtimeProfileDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	return dto
}

func decodeReprocessDTO(t *testing.T, rec *httptest.ResponseRecorder) reprocessDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s (očakávam 200)", rec.Code, rec.Body.String())
	}
	var dto reprocessDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	return dto
}

func decodeMaintenanceDTO(t *testing.T, rec *httptest.ResponseRecorder) maintenanceDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s (očakávam 200)", rec.Code, rec.Body.String())
	}
	var dto maintenanceDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	return dto
}

func decodeUsageDTO(t *testing.T, rec *httptest.ResponseRecorder) usageReportDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s (očakávam 200)", rec.Code, rec.Body.String())
	}
	var dto usageReportDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	return dto
}

// ---- GET /api/v1/admin/runtime ----------------------------------------------

// 200 shape: vyžarované snake_case kľúče exaktne štyri (scope item 6).
func TestHandleAdminRuntimeGet_Shape(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	dto := decodeRuntimeDTO(t, getAdmin(t, srv, "/api/v1/admin/runtime"))
	if dto.MaxConcurrent != 4 {
		t.Errorf("max_concurrent = %d, očakávam 4", dto.MaxConcurrent)
	}
	if dto.IngestIntervalSeconds != 300 {
		t.Errorf("ingest_interval_seconds = %d, očakávam 300", dto.IngestIntervalSeconds)
	}
	if dto.RateLimitPerMinute != 30 {
		t.Errorf("rate_limit_per_minute = %d, očakávam 30", dto.RateLimitPerMinute)
	}
	if dto.Maintenance {
		t.Errorf("maintenance = true, očakávam false")
	}
	// JSON kľúče sú exaktne štyri snake_case (rovnaká množina ako scope item 6).
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(getAdmin(t, srv, "/api/v1/admin/runtime").Body.Bytes(), &raw); err != nil {
		t.Fatalf("teleso nie je JSON: %v", err)
	}
	want := []string{"max_concurrent", "ingest_interval_seconds", "rate_limit_per_minute", "maintenance"}
	if len(raw) != len(want) {
		t.Errorf("počet JSON kľúčov = %d, očakávam %d (kľúče=%v)", len(raw), len(want), rawKeys(raw))
	}
	for _, k := range want {
		if _, ok := raw[k]; !ok {
			t.Errorf("chybajúci JSON kľúč %q (kľúče=%v)", k, rawKeys(raw))
		}
	}
}

// GET 500: seam chyba → internal error bez detailu.
func TestHandleAdminRuntimeGet_InternalError(t *testing.T) {
	f := &fakeRuntimeControl{getErr: errFakeRuntime}
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))
	rec := getAdmin(t, srv, "/api/v1/admin/runtime")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
	if doc := decodeProblem(t, rec); doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

var errFakeRuntime = errors.New("fake seam down") // ľubovoľná ne-nil chyba seamu

// ---- PUT /api/v1/admin/runtime ----------------------------------------------

// 200 happy: {"max_concurrent":7} → SetRuntime(7) → echo profilu; seam volaný s 7.
func TestHandleAdminRuntimePut_Happy(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	dto := decodeRuntimeDTO(t, putAdmin(t, srv, "/api/v1/admin/runtime", `{"max_concurrent":7}`))
	if dto.MaxConcurrent != 7 {
		t.Errorf("max_concurrent = %d, očakávam 7 (echo po SetRuntime)", dto.MaxConcurrent)
	}
	if len(f.setCalls) != 1 || f.setCalls[0] != 7 {
		t.Errorf("setCalls = %v, očakávam [7] (handler posunul max_concurrent do seamu)", f.setCalls)
	}
}

// PUT 400: neznáme kľúče odmietnuté (DisallowUnknownFields; iba max_concurrent
// je v1 settable, scope item 6). Seam NEvolaný.
func TestHandleAdminRuntimePut_UnknownKeysRejected(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", `{"max_concurrent":7,"bogus":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (neznáme kľúče)", rec.Code)
	}
	if doc := decodeProblem(t, rec); doc.Title != "invalid body" {
		t.Errorf("titulok = %q, očakávam invalid body", doc.Title)
	}
	if len(f.setCalls) != 0 {
		t.Errorf("setCalls = %v, očakávam prázdne (neznáme kľúče sa nedostanú do seamu)", f.setCalls)
	}
}

// PUT 422: max_concurrent pod spodnú hranicu (0 < 1). Seam NEvolaný.
func TestHandleAdminRuntimePut_BelowMin422(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", `{"max_concurrent":0}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (pod min)", rec.Code)
	}
	if doc := decodeProblem(t, rec); doc.Title != "invalid max_concurrent" {
		t.Errorf("titulok = %q, očakávam invalid max_concurrent", doc.Title)
	}
	wantFieldError(t, decodeProblem(t, rec), "max_concurrent")
	if len(f.setCalls) != 0 {
		t.Errorf("setCalls = %v, očakávam prázdne (out-of-range sa nedostane do seamu)", f.setCalls)
	}
}

// PUT 422: max_concurrent nad hornú hranicu (100001 > 1000). Seam NEvolaný.
func TestHandleAdminRuntimePut_AboveMax422(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", `{"max_concurrent":100001}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (nad max)", rec.Code)
	}
	if len(f.setCalls) != 0 {
		t.Errorf("setCalls = %v, očakávam prázdne (out-of-range sa nedostane do seamu)", f.setCalls)
	}
}

// PUT 400: max_concurrent chýba (prázdny objekt) — PUT bez hodnoty na nastavenie.
func TestHandleAdminRuntimePut_MaxConcurrentRequired(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", `{}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (max_concurrent required)", rec.Code)
	}
	if len(f.setCalls) != 0 {
		t.Errorf("setCalls = %v, očakávam prázdne", f.setCalls)
	}
}

// PUT 400: prázdne telo (PUT runtime vyžaduje povinné telo).
func TestHandleAdminRuntimePut_EmptyBody(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (povinné telo)", rec.Code)
	}
}

// PUT 400: hraničný max_concurrent == max (1000) prejde (nie off-by-one).
func TestHandleAdminRuntimePut_AtMaxPasses(t *testing.T) {
	f := newFakeRuntimeControl()
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", `{"max_concurrent":1000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávam 200 (max_concurrent == max je platné); telo=%s", rec.Code, rec.Body.String())
	}
	if len(f.setCalls) != 1 || f.setCalls[0] != 1000 {
		t.Errorf("setCalls = %v, očakávam [1000]", f.setCalls)
	}
}

// PUT 500: seam chyba → internal error.
func TestHandleAdminRuntimePut_InternalError(t *testing.T) {
	f := &fakeRuntimeControl{setErr: errFakeRuntime}
	srv := NewServer(domainConfigTest(), WithRuntimeControl(f))

	rec := putAdmin(t, srv, "/api/v1/admin/runtime", `{"max_concurrent":4}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
}

// ---- POST /api/v1/admin/reprocess -------------------------------------------

// 200 accepted: {from,to} ∈ okno ≤ 24 h → Reprocess(from,to) → {status:"accepted",
// window:{from,to}}; seam volaný s parso-vanými časmi.
func TestHandleAdminReprocess_Accepted(t *testing.T) {
	f := newFakeReprocessControl()
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	const from, to = "2026-09-01T00:00:00Z", "2026-09-01T12:00:00Z"
	dto := decodeReprocessDTO(t, postBody(t, srv, "/api/v1/admin/reprocess", `{"from":"`+from+`","to":"`+to+`"}`))
	if dto.Status != "accepted" {
		t.Errorf("status = %q, očakávam accepted", dto.Status)
	}
	if dto.Window.From != "2026-09-01T00:00:00Z" || dto.Window.To != "2026-09-01T12:00:00Z" {
		t.Errorf("window = {%q,%q}, očakávam echo from/to", dto.Window.From, dto.Window.To)
	}
	if len(f.calls) != 1 {
		t.Fatalf("reprocessCalls = %d, očakávam 1", len(f.calls))
	}
	// seam dostal parseparsed from<to (12 h rozdiel)
	if got := f.calls[0].to.Sub(f.calls[0].from); got != 12*time.Hour {
		t.Errorf("seam window = %s, očakávam 12h", got)
	}
}

// 400: nePARSOVATEĽNý from (malformed). Seam NEvolaný.
func TestHandleAdminReprocess_BadFrom400(t *testing.T) {
	f := newFakeReprocessControl()
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	rec := postBody(t, srv, "/api/v1/admin/reprocess", `{"from":"nope","to":"2026-09-01T12:00:00Z"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (malformed from)", rec.Code)
	}
	if len(f.calls) != 0 {
		t.Errorf("reprocessCalls = %v, očakávam prázdne (malformed sa nedostane do seamu)", f.calls)
	}
}

// 400: from >= to (parsateľné, ale zlé poradie). Seam NEvolaný.
func TestHandleAdminReprocess_FromNotBeforeTo400(t *testing.T) {
	f := newFakeReprocessControl()
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	rec := postBody(t, srv, "/api/v1/admin/reprocess", `{"from":"2026-09-01T12:00:00Z","to":"2026-09-01T00:00:00Z"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (from >= to)", rec.Code)
	}
	if len(f.calls) != 0 {
		t.Errorf("reprocessCalls = %v, očakávam prázdne", f.calls)
	}
}

// 422: okno > 24 h (reprocessWindowCap). Seam NEvolaný.
func TestHandleAdminReprocess_WindowTooLarge422(t *testing.T) {
	f := newFakeReprocessControl()
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	// 25 h okno > 24 h cap
	rec := postBody(t, srv, "/api/v1/admin/reprocess", `{"from":"2026-09-01T00:00:00Z","to":"2026-09-02T01:00:00Z"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (okno > 24 h)", rec.Code)
	}
	if doc := decodeProblem(t, rec); doc.Title != "window too large" {
		t.Errorf("titulok = %q, očakávam window too large", doc.Title)
	}
	if len(f.calls) != 0 {
		t.Errorf("reprocessCalls = %v, očakávam prázdne (okno > cap sa nedostane do seamu)", f.calls)
	}
}

// 400: chýbajúce from (required {from,to}). Seam NEvolaný.
func TestHandleAdminReprocess_MissingFrom400(t *testing.T) {
	f := newFakeReprocessControl()
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	rec := postBody(t, srv, "/api/v1/admin/reprocess", `{"to":"2026-09-01T12:00:00Z"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (from required)", rec.Code)
	}
}

// 400: prázdne telo (reprocess vyžaduje povinné {from,to}).
func TestHandleAdminReprocess_EmptyBody400(t *testing.T) {
	f := newFakeReprocessControl()
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	rec := postBody(t, srv, "/api/v1/admin/reprocess", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (povinné telo)", rec.Code)
	}
}

// 500: seam chyba → internal error.
func TestHandleAdminReprocess_InternalError(t *testing.T) {
	f := &fakeReprocessControl{err: errFakeRuntime}
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	rec := postBody(t, srv, "/api/v1/admin/reprocess", `{"from":"2026-09-01T00:00:00Z","to":"2026-09-01T01:00:00Z"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
}

// 409: maintenance aktívny → re-ingest zamietnutý (requirement #47 D3-rem1). Seam vráti
// api-lokálny ReprocessErrMaintenanceActive; handler ho zmapuje na 409 (openapi
// POST /admin/reprocess deklaruje 409, :1121-1122).
func TestHandleAdminReprocess_MaintenanceActive409(t *testing.T) {
	f := &fakeReprocessControl{err: NewReprocessMaintenanceActive()}
	srv := NewServer(domainConfigTest(), WithReprocessControl(f))

	rec := postBody(t, srv, "/api/v1/admin/reprocess", `{"from":"2026-09-01T00:00:00Z","to":"2026-09-01T01:00:00Z"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409 (maintenance active)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "maintenance active" || doc.Status != http.StatusConflict {
		t.Errorf("problem = {%q,%d}, očakávam {maintenance active, 409}", doc.Title, doc.Status)
	}
}

// ---- POST /api/v1/admin/maintenance -----------------------------------------

// no-body → enabled true (D6: absent ⇒ true); seam volaný s true.
func TestHandleAdminMaintenance_NoBodyDefaultsTrue(t *testing.T) {
	f := &fakeMaintenanceControl{}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	dto := decodeMaintenanceDTO(t, postBody(t, srv, "/api/v1/admin/maintenance", ""))
	if !dto.Maintenance.Enabled {
		t.Errorf("maintenance.enabled = false, očakávam true (D6: absent body ⇒ true)")
	}
	if len(f.calls) != 1 || !f.calls[0] {
		t.Errorf("calls = %v, očakávam [true] (D6: absent ⇒ enabled=true)", f.calls)
	}
}

// {"enabled":false} → false; seam volaný s false.
func TestHandleAdminMaintenance_EnabledFalse(t *testing.T) {
	f := &fakeMaintenanceControl{}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	dto := decodeMaintenanceDTO(t, postBody(t, srv, "/api/v1/admin/maintenance", `{"enabled":false}`))
	if dto.Maintenance.Enabled {
		t.Errorf("maintenance.enabled = true, očakávam false")
	}
	if len(f.calls) != 1 || f.calls[0] {
		t.Errorf("calls = %v, očakávam [false]", f.calls)
	}
}

// {} (present, enabled neprítomné) → true (D6: len explicitný enabled mení).
func TestHandleAdminMaintenance_EmptyObjectDefaultsTrue(t *testing.T) {
	f := &fakeMaintenanceControl{}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	dto := decodeMaintenanceDTO(t, postBody(t, srv, "/api/v1/admin/maintenance", `{}`))
	if !dto.Maintenance.Enabled {
		t.Errorf("maintenance.enabled = false, očakávam true (empty object ⇒ default true)")
	}
}

// 400: malformed telo (nie JSON). Seam NEvolaný.
func TestHandleAdminMaintenance_MalformedBody400(t *testing.T) {
	f := &fakeMaintenanceControl{}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	rec := postBody(t, srv, "/api/v1/admin/maintenance", "{")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (malformed)", rec.Code)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, očakávam prázdne (malformed sa nedostane do seamu)", f.calls)
	}
}

// 400: neznáme kľúče odmietnuté (DisallowUnknownFields). Seam NEvolaný.
func TestHandleAdminMaintenance_UnknownKeysRejected400(t *testing.T) {
	f := &fakeMaintenanceControl{}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	rec := postBody(t, srv, "/api/v1/admin/maintenance", `{"bogus":true}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (neznáme kľúče)", rec.Code)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, očakávam prázdne (neznáme kľúče sa nedostanú do seamu)", f.calls)
	}
}

// 400: enabled nie bool (číslo). Seam NEvolaný.
func TestHandleAdminMaintenance_EnabledNonBool400(t *testing.T) {
	f := &fakeMaintenanceControl{}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	rec := postBody(t, srv, "/api/v1/admin/maintenance", `{"enabled":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (enabled musí byť bool)", rec.Code)
	}
}

// 500: seam chyba → internal error.
func TestHandleAdminMaintenance_InternalError(t *testing.T) {
	f := &fakeMaintenanceControl{err: errFakeRuntime}
	srv := NewServer(domainConfigTest(), WithMaintenanceControl(f))

	rec := postBody(t, srv, "/api/v1/admin/maintenance", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
}

// ---- GET /api/v1/admin/usage -------------------------------------------------

// 200 default: ?days= absent ⇒ seam Usage(30); report tri granularity.
func TestHandleAdminUsage_Default30(t *testing.T) {
	f := newFakeUsageReader()
	srv := NewServer(domainConfigTest(), WithUsageReader(f))

	dto := decodeUsageDTO(t, getAdmin(t, srv, "/api/v1/admin/usage"))
	if len(dto.Days) != 1 || dto.Days[0].Date != "2026-09-01" || dto.Days[0].Tokens != 100 {
		t.Errorf("days = %+v, očakávam [{2026-09-01,100}]", dto.Days)
	}
	if len(dto.ByModel) != 1 || dto.ByModel[0].Model != "glm-5.3" || dto.ByModel[0].Tokens != 100 {
		t.Errorf("by_model = %+v, očakávam [{glm-5.3,100}]", dto.ByModel)
	}
	if len(dto.Recent) != 1 || dto.Recent[0].InvestigationID != "inv-1" || dto.Recent[0].Tokens != 50 {
		t.Errorf("recent = %+v, očakávam [{inv-1,…,50}]", dto.Recent)
	}
	if len(f.calls) != 1 || f.calls[0] != usageDaysDefault {
		t.Errorf("calls = %v, očakávam [%d] (default 30)", f.calls, usageDaysDefault)
	}
}

// 200 days=7: seam Usage(7).
func TestHandleAdminUsage_Days7(t *testing.T) {
	f := newFakeUsageReader()
	srv := NewServer(domainConfigTest(), WithUsageReader(f))

	_ = decodeUsageDTO(t, getAdmin(t, srv, "/api/v1/admin/usage?days=7"))
	if len(f.calls) != 1 || f.calls[0] != 7 {
		t.Errorf("calls = %v, očakávam [7]", f.calls)
	}
}

// 422 days>90: out-of-range (nie 400 — tvar správny, zlyháva hranica). Seam NEvolaný.
func TestHandleAdminUsage_DaysAboveMax422(t *testing.T) {
	f := newFakeUsageReader()
	srv := NewServer(domainConfigTest(), WithUsageReader(f))

	rec := getAdmin(t, srv, "/api/v1/admin/usage?days=91")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (days > 90)", rec.Code)
	}
	if doc := decodeProblem(t, rec); doc.Title != "invalid days" {
		t.Errorf("titulok = %q, očakávam invalid days", doc.Title)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, očakávam prázdne (out-of-range sa nedostane do seamu)", f.calls)
	}
}

// 422 days<=0: out-of-range. Seam NEvolaný.
func TestHandleAdminUsage_DaysNonPositive422(t *testing.T) {
	f := newFakeUsageReader()
	srv := NewServer(domainConfigTest(), WithUsageReader(f))

	rec := getAdmin(t, srv, "/api/v1/admin/usage?days=0")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (days <= 0)", rec.Code)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, očakávam prázdne", f.calls)
	}
}

// 400 days ne-integer: malformed query parameter.
func TestHandleAdminUsage_DaysNonInteger400(t *testing.T) {
	f := newFakeUsageReader()
	srv := NewServer(domainConfigTest(), WithUsageReader(f))

	rec := getAdmin(t, srv, "/api/v1/admin/usage?days=abc")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (ne-integer days)", rec.Code)
	}
}

// 500: seam chyba → internal error.
func TestHandleAdminUsage_InternalError(t *testing.T) {
	f := &fakeUsageReader{err: errFakeRuntime}
	srv := NewServer(domainConfigTest(), WithUsageReader(f))

	rec := getAdmin(t, srv, "/api/v1/admin/usage")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
}

// ---- route prítomnosť (seam kultúra: nil ⇒ route sa NEREGISTRUJÚ ⇒ 404) ------

// So seamom: každá z 4 admin route odpovedá (nie 404) — každý seam gateuje
// svoju vlastnú route.
func TestAdminRoutes_PresentWhenSeamMounted(t *testing.T) {
	srv := NewServer(domainConfigTest(),
		WithRuntimeControl(newFakeRuntimeControl()),
		WithReprocessControl(newFakeReprocessControl()),
		WithMaintenanceControl(&fakeMaintenanceControl{}),
		WithUsageReader(newFakeUsageReader()))

	present := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/admin/runtime"},
		{http.MethodPut, "/api/v1/admin/runtime"},
		{http.MethodPost, "/api/v1/admin/reprocess"},
		{http.MethodPost, "/api/v1/admin/maintenance"},
		{http.MethodGet, "/api/v1/admin/usage"},
	}
	for _, c := range present {
		rec := doReq(t, srv, c.method, c.path, "")
		if rec.Code == http.StatusNotFound {
			t.Fatalf("%s %s = 404, očakávam registrovanú route (seam nasadený); telo=%s", c.method, c.path, rec.Body.String())
		}
	}
}

// Bez seamu: všetky 4 admin route vracajú chi 404 (nezaregistrované) — žiadna
// auth evaluácia (rovnaký invariant ako TestConfigRoutes_AbsentWithoutSeam).
func TestAdminRoutes_AbsentWithoutSeam(t *testing.T) {
	srv := NewServer(domainConfigTest()) // bez With* admin seamov

	absent := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/admin/runtime"},
		{http.MethodPut, "/api/v1/admin/runtime"},
		{http.MethodPost, "/api/v1/admin/reprocess"},
		{http.MethodPost, "/api/v1/admin/maintenance"},
		{http.MethodGet, "/api/v1/admin/usage"},
	}
	for _, c := range absent {
		if rec := doReq(t, srv, c.method, c.path, ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: očakávam 404 (route nezaregistrovaná bez seamu); telo=%s", c.method, c.path, rec.Body.String())
		}
	}
}

// rawKeys — JSON objekt kľúče (pomocná pre TestHandleAdminRuntimeGet_Shape;
// vlastná, lebo readcontract_test.keysOf berie map[string]any).
func rawKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// doReq — request ľubovoľnou metódou (pre route prítomnosť testy).
func doReq(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
