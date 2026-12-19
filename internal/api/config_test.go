// Kontraktové testy konfiguračných sekcií GET/PUT (requirement
// frozen-spec S5, §4.5/§2.7.2).
//
// Rovnaký režim ako actions_test.go/problemack_test.go: api nesmie importovať
// core/store (§4.5), preto testy pracujú s fake ConfigControl seamom
// (api-lokálna chybová slovčná zásoba ConfigError), nie so skutočným
// store.ConfigRepository. Rozhodovacia logika (upsert, CHECK enumerácia) patrí
// pod core/store testy (repo_config_test.go); tu meriame IBA mapovanie
// seam-výsledok → HTTP (handler kontrakt) + validáciu tela + route prítomnosť.
//
// DVE VETVY MONTÁŽE (pitfall note): server bez WithConfigControl (route sa
// NEREGISTRUJÚ → 404) aj server s nasadeným seamom (plný kontrakt). Testovať len
// injectovanú vetvu by nechalo defaultnú cestu ujsť do produkcie.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeConfigControl — ConfigControl nad pamäťou. Vracia vopred nastavený
// dokument/chybu a zaznamenáva volania (overenie že handler posunul section/doc/
// updatedBy až do seamu). Rozhodnutie podľa section NEmodeluje domácu logiku —
// tú kryjú unit testy store balíka; stub len doručí kontraktný výsledok.
type fakeConfigControl struct {
	docs     map[ConfigSection]json.RawMessage
	metas    map[ConfigSection]ConfigMeta
	getErr   *ConfigError
	putErr   *ConfigError
	getCalls []ConfigSection
	putCalls []configPutCall
}

type configPutCall struct {
	section   ConfigSection
	doc       json.RawMessage
	updatedBy string
}

func newFakeConfigControl() *fakeConfigControl {
	return &fakeConfigControl{
		docs:  map[ConfigSection]json.RawMessage{},
		metas: map[ConfigSection]ConfigMeta{},
	}
}

func (f *fakeConfigControl) Get(_ context.Context, section ConfigSection) (json.RawMessage, ConfigMeta, error) {
	f.getCalls = append(f.getCalls, section)
	if f.getErr != nil {
		return nil, ConfigMeta{}, f.getErr
	}
	doc, ok := f.docs[section]
	if !ok {
		// absent → ConfigErrNotFound (handler mapuje na 200 s {}, nie 404)
		return nil, ConfigMeta{}, NewConfigNotFound()
	}
	return doc, f.metas[section], nil
}

func (f *fakeConfigControl) Put(_ context.Context, section ConfigSection, doc json.RawMessage, updatedBy string) (json.RawMessage, ConfigMeta, error) {
	f.putCalls = append(f.putCalls, configPutCall{section: section, doc: doc, updatedBy: updatedBy})
	if f.putErr != nil {
		return nil, ConfigMeta{}, f.putErr
	}
	meta := ConfigMeta{UpdatedBy: updatedBy, UpdatedAt: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	f.docs[section] = doc
	f.metas[section] = meta
	return doc, meta, nil
}

// getCfg — GET request (rovnaký režim ako postBody, GET metóda).
func getCfg(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// putCfg — PUT s telom (rovnaký režim ako postBody, PUT metóda).
func putCfg(t *testing.T, h http.Handler, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// putCfgSubject — PUT s overenou identitou v contexte (subject z IdentityFrom →
// updatedBy). Simuluje montovaný authenticator bez skutočného JWT (rovnaký trik
// ako identityKey zápis v iných testoch balíka).
func putCfgSubject(t *testing.T, h http.Handler, target, body, subject string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, target, strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), identityKey{}, identity{Subject: subject, Level: LevelEditor}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// decodeConfigDTO — 200 config odpoveď do štruktúry (overuje VYŽAROVANÝ tvar
// {section, config:{...}, updated_by, updated_at}).
func decodeConfigDTO(t *testing.T, rec *httptest.ResponseRecorder) configDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, telo = %s (očakávam 200)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, očakávam application/json", ct)
	}
	var dto configDTO
	if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
		t.Fatalf("teleso nie je JSON: %v (%s)", err, rec.Body.String())
	}
	return dto
}

// ---- GET /api/v1/config/{section} ------------------------------------------

// 200 uložený dokument: {section, config:{...}, updated_by, updated_at} s
// kanonickými hodnotami (config vložené verbatim ako JSON, nie string).
func TestHandleConfigGet_HappyPathStored(t *testing.T) {
	f := newFakeConfigControl()
	f.docs[ConfigSectionTriage] = json.RawMessage(`{"l1":"a","penalty":0.3}`)
	f.metas[ConfigSectionTriage] = ConfigMeta{UpdatedBy: "editor-1",
		UpdatedAt: time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)}
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	dto := decodeConfigDTO(t, getCfg(t, srv, "/api/v1/config/triage"))
	if dto.Section != "triage" {
		t.Errorf("section = %q, očakávam triage", dto.Section)
	}
	if string(dto.Config) != `{"l1":"a","penalty":0.3}` {
		t.Errorf("config = %s, očakávam uložený dokument verbatim", dto.Config)
	}
	if dto.UpdatedBy != "editor-1" {
		t.Errorf("updated_by = %q, očakávam editor-1", dto.UpdatedBy)
	}
	if dto.UpdatedAt != "2026-09-17T12:00:00Z" {
		t.Errorf("updated_at = %q, očakávam 2026-09-17T12:00:00Z", dto.UpdatedAt)
	}
	// handler posunul section do seamu
	if len(f.getCalls) != 1 || f.getCalls[0] != ConfigSectionTriage {
		t.Errorf("getCalls = %v, očakávam [triage] (handler posunul section do seamu)", f.getCalls)
	}
}

// GET každej z 3 registrovaných sekcií = 200 (shared handler, chi URL parameter).
func TestHandleConfigGet_AllThreeSections(t *testing.T) {
	f := newFakeConfigControl()
	f.docs[ConfigSectionModels] = json.RawMessage(`{"palette":["glm-5.3"]}`)
	f.docs[ConfigSectionNotifications] = json.RawMessage(`{"recipients":["operator-a"]}`)
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	for _, sec := range []ConfigSection{ConfigSectionTriage, ConfigSectionModels, ConfigSectionNotifications} {
		rec := getCfg(t, srv, "/api/v1/config/"+string(sec))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status %d, očakávam 200; telo=%s", sec, rec.Code, rec.Body.String())
		}
	}
}

// GET-absent (ConfigErrNotFound zo seamu) → 200 s prázdnym {} (v1 GET never
// 404s: config nie je zdrojový route, 404 primitív len pre zdroje).
func TestHandleConfigGet_AbsentReturnsEmptyObject(t *testing.T) {
	f := newFakeConfigControl() // žiadny uložený dokument → Get vráti NotFound
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := getCfg(t, srv, "/api/v1/config/triage")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávam 200 (GET-absent = {} nie 404)", rec.Code)
	}
	dto := decodeConfigDTO(t, rec)
	if string(dto.Config) != "{}" {
		t.Errorf("config = %s, očakávam prázdny objekt {}", dto.Config)
	}
	if dto.UpdatedAt != "" {
		t.Errorf("updated_at = %q, očakávam \"\" (meta zero pre absent)", dto.UpdatedAt)
	}
}

// GET 500: seam ConfigErrInternal → internal error bez detailu (writeInternalError).
func TestHandleConfigGet_InternalError(t *testing.T) {
	f := &fakeConfigControl{getErr: NewConfigInternal()}
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := getCfg(t, srv, "/api/v1/config/triage")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// ---- PUT /api/v1/config/{section} ------------------------------------------

// 200 happy path: echo uloženého dokumentu + meta (updated_by z identity,
// updated_at z mety). PUT auto-create vracia ten istý dokument, čo klient poslal.
func TestHandleConfigPut_HappyPath(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfgSubject(t, srv, "/api/v1/config/models", `{"palette":["glm-5.3"]}`, "editor-42")
	dto := decodeConfigDTO(t, rec)
	if dto.Section != "models" {
		t.Errorf("section = %q, očakávam models", dto.Section)
	}
	if string(dto.Config) != `{"palette":["glm-5.3"]}` {
		t.Errorf("config = %s, očakávam echo poslaného dokumentu", dto.Config)
	}
	if dto.UpdatedBy != "editor-42" {
		t.Errorf("updated_by = %q, očakávam editor-42 (subject z identity)", dto.UpdatedBy)
	}
	if dto.UpdatedAt != "2026-09-17T12:00:00Z" {
		t.Errorf("updated_at = %q, očakávam 2026-09-17T12:00:00Z", dto.UpdatedAt)
	}
	// handler posunul section + doc + updatedBy do seamu
	if len(f.putCalls) != 1 {
		t.Fatalf("putCalls = %d, očakávam 1", len(f.putCalls))
	}
	c := f.putCalls[0]
	if c.section != ConfigSectionModels || string(c.doc) != `{"palette":["glm-5.3"]}` || c.updatedBy != "editor-42" {
		t.Errorf("putCall = %+v, očakávam section=models doc echo updatedBy=editor-42", c)
	}
}

// PUT 400: malformed JSON telo (nie je to validný JSON objekt).
func TestHandleConfigPut_MalformedBody(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfg(t, srv, "/api/v1/config/triage", `{"l1": `)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (malformed JSON)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "invalid body" {
		t.Errorf("titulok = %q, očakávam invalid body", doc.Title)
	}
	wantFieldError(t, doc, "body")
	// malformed telo sa NEdostane do seamu (validácia pred volaním core)
	if len(f.putCalls) != 0 {
		t.Errorf("putCalls = %d, očakávam 0 (malformed telo sa nedostane do seamu)", len(f.putCalls))
	}
}

// PUT 400: prázdne telo (PUT vyžaduje povinné telo, na rozdiel od flow-ack
// optional tela).
func TestHandleConfigPut_EmptyBody(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfg(t, srv, "/api/v1/config/triage", "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (prázdne telo = povinné)", rec.Code)
	}
	if len(f.putCalls) != 0 {
		t.Errorf("putCalls = %d, očakávam 0 (prázdne telo sa nedostane do seamu)", len(f.putCalls))
	}
}

// PUT 400: JSON pole, nie objekt (config je objekt, nie pole).
func TestHandleConfigPut_NonObjectBody(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfg(t, srv, "/api/v1/config/triage", `["a","b"]`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, očakávam 400 (JSON pole, nie objekt)", rec.Code)
	}
}

// PUT 422: oversize telo > configBodyLimit (mirror ackBodyLimit 4 KiB, audit.go
// MaxBytesReader precedent). 422 nie 413: openapi config PUT deklaruje 422.
func TestHandleConfigPut_OversizeBody(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	oversize := `{"padding":"` + strings.Repeat("x", int(configBodyLimit)+1) + `"}`
	rec := putCfg(t, srv, "/api/v1/config/triage", oversize)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, očakávam 422 (oversize > configBodyLimit=%d)", rec.Code, configBodyLimit)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "body too large" {
		t.Errorf("titulok = %q, očakávam body too large", doc.Title)
	}
	if len(f.putCalls) != 0 {
		t.Errorf("putCalls = %d, očakávam 0 (oversize sa nedostane do seamu)", len(f.putCalls))
	}
}

// PUT oversize HRANIČNÝ prípad: telo presne na cap (== configBodyLimit) stále
// prejde (nie off-by-one) — rovnaká disciplína ako audit.go BodyAtCapPasses.
func TestHandleConfigPut_BodyAtCapPasses(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	// {"k":"<presne cap-5>"} : celková dĺžka == configBodyLimit
	inner := int(configBodyLimit) - len(`{"k":""}`)
	if inner < 0 {
		t.Skipf("configBodyLimit=%d príliš malý na obal", configBodyLimit)
	}
	body := `{"k":"` + strings.Repeat("x", inner) + `"}`
	if len([]byte(body)) != int(configBodyLimit) {
		t.Fatalf("dĺžka tela = %d, očakávam presne configBodyLimit=%d", len([]byte(body)), configBodyLimit)
	}
	rec := putCfg(t, srv, "/api/v1/config/triage", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, očakávam 200 (telo presne na cap); telo=%s", rec.Code, rec.Body.String())
	}
	if len(f.putCalls) != 1 {
		t.Fatalf("putCalls = %d, očakávam 1 (telo na cap prejde do seamu)", len(f.putCalls))
	}
}

// PUT 409: seam ConfigErrConflict → conflict (kind ostáva pre budúce concurrency
// guardy; dnes PUT auto-create, ale mapa statusov je už kontraktná).
func TestHandleConfigPut_Conflict(t *testing.T) {
	f := &fakeConfigControl{putErr: NewConfigConflict()}
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfg(t, srv, "/api/v1/config/triage", `{"l1":"a"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, očakávam 409 (seam conflict)", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "config conflict" {
		t.Errorf("titulok = %q, očakávam config conflict", doc.Title)
	}
}

// PUT 500: seam ConfigErrInternal → internal error bez detailu.
func TestHandleConfigPut_InternalError(t *testing.T) {
	f := &fakeConfigControl{putErr: NewConfigInternal()}
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfg(t, srv, "/api/v1/config/triage", `{"l1":"a"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, očakávam 500", rec.Code)
	}
	doc := decodeProblem(t, rec)
	if doc.Title != "internal error" {
		t.Errorf("titulok = %q, očakávam internal error", doc.Title)
	}
}

// Neznáme top-level kľúče sa NEODMIETAJU (v1 ukladá overlay verbatim): PUT s
// cudzími kľúčmi → 200 (dokument uložený vrátane cudzích kľúčov).
func TestHandleConfigPut_UnknownKeysAccepted(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	rec := putCfg(t, srv, "/api/v1/config/triage", `{"l1":"a","__future__":true}`)
	dto := decodeConfigDTO(t, rec)
	if !strings.Contains(string(dto.Config), "__future__") {
		t.Errorf("config = %s, očakávam zachovanie neznámeho kľúča (overlay verbatim)", dto.Config)
	}
}

// ---- neznáma sekcia → 404 ---------------------------------------------------

// Neznáma sekcia v chi URL parametri → 404 (handler overí whitelist; config
// nemá 404 primitív pre zdroje, ale neznámy názov sekcie je routing-level chyba).
func TestHandleConfig_UnknownSectionNotFound(t *testing.T) {
	f := newFakeConfigControl()
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		var rec *httptest.ResponseRecorder
		if method == http.MethodGet {
			rec = getCfg(t, srv, "/api/v1/config/bogus")
		} else {
			rec = putCfg(t, srv, "/api/v1/config/bogus", `{"x":1}`)
		}
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s /api/v1/config/bogus: status %d, očakávam 404 (neznáma sekcia); telo=%s", method, rec.Code, rec.Body.String())
		}
	}
	// neznáma sekcia sa NEdostane do seamu (whitelist padá skôr)
	if len(f.getCalls) != 0 || len(f.putCalls) != 0 {
		t.Errorf("seam volaný pre neznámu sekciu: getCalls=%v putCalls=%v (očakávam prázdne)", f.getCalls, f.putCalls)
	}
}

// ---- route prítomnosť (seam kultúra: nil ⇒ route sa NEREGISTRUJÚ ⇒ 404) ------

// So seamom: GET aj PUT config route odpovedajú (nie 404) pre všetky 3 sekcie.
func TestConfigRoutes_PresentWhenSeamMounted(t *testing.T) {
	f := newFakeConfigControl()
	f.docs[ConfigSectionTriage] = json.RawMessage(`{}`)
	srv := NewServer(domainConfigTest(), WithConfigControl(f))

	for _, sec := range []ConfigSection{ConfigSectionTriage, ConfigSectionModels, ConfigSectionNotifications} {
		if getCfg(t, srv, "/api/v1/config/"+string(sec)).Code == http.StatusNotFound {
			t.Fatalf("GET %s = 404, očakávam registrovanú route (seam nasadený)", sec)
		}
		if putCfg(t, srv, "/api/v1/config/"+string(sec), `{}`).Code == http.StatusNotFound {
			t.Fatalf("PUT %s = 404, očakávam registrovanú route (seam nasadený)", sec)
		}
	}
}

// Bez seamu: všetky config route vracajú chi 404 (nezaregistrované) pre každého
// rovnako — žiadna auth evaluácia (rovnaký invariant ako planned cesty v
// rbac_matrix_test a TestInvestigationActionsRoutes_AbsentWithoutSeam).
func TestConfigRoutes_AbsentWithoutSeam(t *testing.T) {
	srv := NewServer(domainConfigTest()) // bez WithConfigControl

	for _, sec := range []ConfigSection{ConfigSectionTriage, ConfigSectionModels, ConfigSectionNotifications} {
		target := "/api/v1/config/" + string(sec)
		if getCfg(t, srv, target).Code != http.StatusNotFound {
			t.Errorf("GET %s: očakávam 404 (route nezaregistrovaná bez seamu)", target)
		}
		if putCfg(t, srv, target, `{}`).Code != http.StatusNotFound {
			t.Errorf("PUT %s: očakávam 404 (route nezaregistrovaná bez seamu)", target)
		}
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
