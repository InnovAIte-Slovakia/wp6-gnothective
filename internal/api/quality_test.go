// Testy povrchu kvality arbitráže (review finding S4): GET
// /api/v1/quality/arbitration (viewer+) a POST /api/v1/quality/arbitration/run
// (editor+).
//
// Všetky seam-y sú FAKE (žiadna DB, žiadny LLM, žiadna sieť) — test overuje
// HTTP kontrakt api vrstvy: decoded jsonb polia (counts objekt, entries pole,
// spot_check pole), entries_count, run blok, RFC 9457 mapovanie 400/404/409/
// 500/503, nil-seam 404 s hintom a RBAC úrovne proti OpenAPI dokumentu.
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

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// fakeQualityArbitrationRead — čítací seam stub: vracia nastavený beh/chybu
// a pamätá si, s akým digestom ho handler volal.
type fakeQualityArbitrationRead struct {
	info   QualityArbitrationInfo
	status QualityArbitrationRunStatus
	err    error

	calls     int
	gotDigest string
}

func (f *fakeQualityArbitrationRead) Latest(_ context.Context, corpusDigest string) (QualityArbitrationInfo, error) {
	f.calls++
	f.gotDigest = corpusDigest
	if f.err != nil {
		return QualityArbitrationInfo{}, f.err
	}
	return f.info, nil
}

func (f *fakeQualityArbitrationRead) RunStatus() QualityArbitrationRunStatus { return f.status }

// fakeQualityArbitrationRun — mutačný seam stub: vracia nastavený výsledok
// (alebo chybu) a pamätá si vstup triggera.
type fakeQualityArbitrationRun struct {
	accepted QualityArbitrationAccepted
	err      error

	calls int
	got   QualityArbitrationRunInput
}

func (f *fakeQualityArbitrationRun) StartRun(_ context.Context, in QualityArbitrationRunInput) (QualityArbitrationAccepted, error) {
	f.calls++
	f.got = in
	if f.err != nil {
		return QualityArbitrationAccepted{}, f.err
	}
	return f.accepted, nil
}

// qualityTestDigest — 64-znakový SHA-256 hex (tvar Corpus.Digest).
func qualityTestDigest() string { return strings.Repeat("ab", 32) }

// problemHintContains — true, ak niektorý z errors[].hint problem dokumentu
// obsahuje hľadaný text (testuje, že 404/409/503 nesú akcieschopný hint).
func problemHintContains(t *testing.T, body map[string]any, want string) bool {
	t.Helper()
	errs, ok := body["errors"].([]any)
	if !ok {
		return false
	}
	for _, e := range errs {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if hint, ok := entry["hint"].(string); ok && strings.Contains(hint, want) {
			return true
		}
	}
	return false
}

// sampleQualityArbitrationInfo — beh s dvoma entries: prvé true_proven s
// odpoveďami, druhé false_proven. Counts/SpotCheck/Entries sú jsonb bajty
// (presne to, čo drží store) — test overuje, že ich api emituje DECODED.
func sampleQualityArbitrationInfo() QualityArbitrationInfo {
	return QualityArbitrationInfo{
		ID:              7,
		CreatedAt:       testT0,
		CorpusDigest:    qualityTestDigest(),
		Scope:           qualityArbitrationScopeAll,
		Model:           "arbiter-x",
		SchemaVersion:   1,
		M1a:             0.5,
		M1b:             0.25,
		M8:              0.75,
		FalseProvenIDs:  []string{"019a5f47-1d2e-7000-8000-000000000001"},
		MissedProvenIDs: []string{"019a5f47-1d2e-7000-8000-000000000002"},
		Counts:          json.RawMessage(`{"entries":2,"proven_entries":1,"non_proven_entries":1,"true_proven":1,"false_proven":1,"missed_proven":1,"citation_integrity_pass":2,"elimination_counter_evidence_pass":1}`),
		ParseErrors:     1,
		BlindnessNote:   "corpus schema v1 does not record the report-producing model",
		SpotCheck:       json.RawMessage(`["019a5f47-1d2e-7000-8000-000000000001"]`),
		Entries: json.RawMessage(`[` +
			`{"investigation_id":"019a5f47-1d2e-7000-8000-000000000001","true_proven":true,"answers":{"citation_integrity":{"pass":true,"note":""},"single_survivor":{"pass":true,"note":""},"elimination_counter_evidence":{"pass":true,"note":""}}},` +
			`{"investigation_id":"019a5f47-1d2e-7000-8000-000000000002","true_proven":false}` +
			`]`),
		Actor: "subj-editor",
		Note:  "manual run",
	}
}

// newQualityServer — server s nasadenými fake seamami (nil argument = seam sa
// nenasadí, aby sa overila 404 vetva).
func newQualityServer(read QualityArbitrationReadProvider, run QualityArbitrationRunProvider) *Server {
	opts := make([]ServerOption, 0, 2)
	if read != nil {
		opts = append(opts, WithQualityArbitrationRead(read))
	}
	if run != nil {
		opts = append(opts, WithQualityArbitrationRunner(run))
	}
	return NewServer(domain.Config{Version: "test"}, opts...)
}

// qualityDoPost — POST s telom (prázdny reťazec = bez tela).
func qualityDoPost(t *testing.T, h http.Handler, target, body, authz string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(http.MethodPost, target, nil)
	} else {
		req = httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	}
	if authz != "" {
		req.Header.Set(authorizationHeader, authz)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestQualityArbitrationGetOK — 200 so všetkými poliami: decoded jsonb
// (counts objekt, entries pole s dvoma objektmi, spot_check pole),
// entries_count, provenance (AK-4) a vložený run blok (AK-2).
func TestQualityArbitrationGetOK(t *testing.T) {
	startedAt := testT0.Add(time.Minute)
	read := &fakeQualityArbitrationRead{
		info: sampleQualityArbitrationInfo(),
		status: QualityArbitrationRunStatus{
			Running: false, StartedAt: &startedAt, StartedBy: "subj-admin", LastError: "",
		},
	}
	s := newQualityServer(read, nil)

	rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, chceme application/json", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("telo nie je JSON: %v", err)
	}
	if got := body["id"]; got != float64(7) {
		t.Errorf("id = %v, chceme 7", got)
	}
	if got := body["created_at"]; got != rfc3339UTC(testT0) {
		t.Errorf("created_at = %v, chceme %q", got, rfc3339UTC(testT0))
	}
	if got := body["corpus_digest"]; got != qualityTestDigest() {
		t.Errorf("corpus_digest = %v, chceme %q", got, qualityTestDigest())
	}
	if got := body["model"]; got != "arbiter-x" {
		t.Errorf("model = %v, chceme arbiter-x", got)
	}
	if got := body["actor"]; got != "subj-editor" {
		t.Errorf("actor = %v, chceme subj-editor (AK-4 provenance)", got)
	}
	// jsonb DECODED: counts musí byť objekt, nie escapovaný reťazec.
	counts, ok := body["counts"].(map[string]any)
	if !ok {
		t.Fatalf("counts = %T, chceme objekt (decoded jsonb)", body["counts"])
	}
	if got := counts["entries"]; got != float64(2) {
		t.Errorf("counts.entries = %v, chceme 2", got)
	}
	entries, ok := body["entries"].([]any)
	if !ok {
		t.Fatalf("entries = %T, chceme pole (decoded jsonb)", body["entries"])
	}
	if len(entries) != 2 {
		t.Fatalf("entries má %d položiek, chceme 2", len(entries))
	}
	first, ok := entries[0].(map[string]any)
	if !ok {
		t.Fatalf("entries[0] = %T, chceme objekt", entries[0])
	}
	if got := first["investigation_id"]; got != "019a5f47-1d2e-7000-8000-000000000001" {
		t.Errorf("entries[0].investigation_id = %v", got)
	}
	if got := first["true_proven"]; got != true {
		t.Errorf("entries[0].true_proven = %v, chceme true", got)
	}
	if got := body["entries_count"]; got != float64(2) {
		t.Errorf("entries_count = %v, chceme 2", got)
	}
	spotCheck, ok := body["spot_check"].([]any)
	if !ok {
		t.Fatalf("spot_check = %T, chceme pole (decoded jsonb)", body["spot_check"])
	}
	if len(spotCheck) != 1 {
		t.Errorf("spot_check má %d položiek, chceme 1", len(spotCheck))
	}
	// false_proven_ids/missed_proven_ids sú vždy pole.
	for _, field := range []string{"false_proven_ids", "missed_proven_ids"} {
		if _, ok := body[field].([]any); !ok {
			t.Errorf("%s = %T, chceme pole", field, body[field])
		}
	}
	run, ok := body["run"].(map[string]any)
	if !ok {
		t.Fatalf("run = %T, chceme objekt", body["run"])
	}
	if got := run["running"]; got != false {
		t.Errorf("run.running = %v, chceme false", got)
	}
	if got := run["started_at"]; got != rfc3339UTC(startedAt) {
		t.Errorf("run.started_at = %v, chceme %q", got, rfc3339UTC(startedAt))
	}
	if got := run["started_by"]; got != "subj-admin" {
		t.Errorf("run.started_by = %v, chceme subj-admin", got)
	}
	if got := run["last_error"]; got != "" {
		t.Errorf("run.last_error = %v, chceme prázdne", got)
	}
	if read.calls != 1 || read.gotDigest != "" {
		t.Errorf("seam volaný %d× s digestom %q, chceme 1× s prázdnym", read.calls, read.gotDigest)
	}
}

// TestQualityArbitrationGetDigestFilter — filter corpus_digest sa normalizuje
// na malé písmená (Corpus.Digest generuje malé) a odovzdá seamu verbatim.
func TestQualityArbitrationGetDigestFilter(t *testing.T) {
	read := &fakeQualityArbitrationRead{info: sampleQualityArbitrationInfo()}
	s := newQualityServer(read, nil)

	rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration?corpus_digest="+strings.ToUpper(qualityTestDigest()))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
	}
	if read.gotDigest != qualityTestDigest() {
		t.Errorf("seam dostal digest %q, chceme %q (normalizované na malé)", read.gotDigest, qualityTestDigest())
	}
}

// TestQualityArbitrationGetNotFound — dve 404 vetvy: nenamontovaný seam
// (úprimná neprítomnosť schopnosti + hint) a prázdna tabuľka/neznámy korpus
// (ErrQualityArbitrationNotFound zo seamu).
func TestQualityArbitrationGetNotFound(t *testing.T) {
	t.Run("nil seam", func(t *testing.T) {
		s := newQualityServer(nil, nil)
		rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, chceme 404", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
			t.Errorf("Content-Type = %q, chceme application/problem+json", ct)
		}
		body := decodeProblemMap(t, rec)
		if got := body["title"]; got != "quality arbitration unavailable" {
			t.Errorf("title = %v, chceme quality arbitration unavailable", got)
		}
		if !problemHintContains(t, body, "WithQualityArbitrationRead") {
			t.Errorf("errors[] hint nemení ako seam zapnúť: %v", body["errors"])
		}
	})

	t.Run("ErrNotFound zo seamu", func(t *testing.T) {
		read := &fakeQualityArbitrationRead{err: ErrQualityArbitrationNotFound}
		s := newQualityServer(read, nil)
		rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, chceme 404 (telo=%s)", rec.Code, rec.Body.String())
		}
		if got := decodeProblemMap(t, rec)["title"]; got != "arbitration run not found" {
			t.Errorf("title = %v, chceme arbitration run not found", got)
		}
	})
}

// TestQualityArbitrationGetBadDigest — neplatný tvar filtra je 400 s hintom
// (preklep by inak vyzeral ako prázdna tabuľka).
func TestQualityArbitrationGetBadDigest(t *testing.T) {
	for _, digest := range []string{"abc", strings.Repeat("zz", 32)} {
		t.Run(digest, func(t *testing.T) {
			read := &fakeQualityArbitrationRead{info: sampleQualityArbitrationInfo()}
			s := newQualityServer(read, nil)
			rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration?corpus_digest="+digest)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, chceme 400 (telo=%s)", rec.Code, rec.Body.String())
			}
			if got := decodeProblemMap(t, rec)["title"]; got != "invalid corpus_digest" {
				t.Errorf("title = %v, chceme invalid corpus_digest", got)
			}
			if read.calls != 0 {
				t.Errorf("seam sa nesmie volať pri neplatnom filtri (calls=%d)", read.calls)
			}
		})
	}
}

// TestQualityArbitrationGetInternalError — iná chyba seamu = 500 bez detailu;
// neplatný jsonb tvar = tiež 500 (porušená DB konvencia, žiadny tichý null).
func TestQualityArbitrationGetInternalError(t *testing.T) {
	t.Run("seam error", func(t *testing.T) {
		read := &fakeQualityArbitrationRead{err: errors.New("db down")}
		s := newQualityServer(read, nil)
		rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, chceme 500", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "db down") {
			t.Errorf("500 nesmie odhaliť detail seamu: %s", rec.Body.String())
		}
	})

	t.Run("invalid jsonb", func(t *testing.T) {
		info := sampleQualityArbitrationInfo()
		info.Entries = json.RawMessage(`{"not":"an array"}`)
		s := newQualityServer(&fakeQualityArbitrationRead{info: info}, nil)
		rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, chceme 500 (entries musí byť pole)", rec.Code)
		}
	})
}

// TestQualityArbitrationGetEmptyJSONB — prázdne/nil jsonb bajty = honest
// default tvaru: counts {}, entries [], spot_check [], entries_count 0,
// id zoznamy [] (nikdy null).
func TestQualityArbitrationGetEmptyJSONB(t *testing.T) {
	s := newQualityServer(&fakeQualityArbitrationRead{info: QualityArbitrationInfo{ID: 1, CreatedAt: testT0}}, nil)
	rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("telo nie je JSON: %v", err)
	}
	if counts, ok := body["counts"].(map[string]any); !ok || len(counts) != 0 {
		t.Errorf("counts = %v, chceme prázdny objekt", body["counts"])
	}
	if entries, ok := body["entries"].([]any); !ok || len(entries) != 0 {
		t.Errorf("entries = %v, chceme prázdne pole", body["entries"])
	}
	if spot, ok := body["spot_check"].([]any); !ok || len(spot) != 0 {
		t.Errorf("spot_check = %v, chceme prázdne pole", body["spot_check"])
	}
	if got := body["entries_count"]; got != float64(0) {
		t.Errorf("entries_count = %v, chceme 0", got)
	}
	for _, field := range []string{"false_proven_ids", "missed_proven_ids"} {
		if _, ok := body[field].([]any); !ok {
			t.Errorf("%s = %v, chceme prázdne pole (nikdy null)", field, body[field])
		}
	}
	if run, ok := body["run"].(map[string]any); !ok {
		t.Errorf("run = %v, chceme objekt", body["run"])
	} else if run["started_at"] != nil {
		t.Errorf("run.started_at = %v, chceme null (beh nikdy nespustený)", run["started_at"])
	}
}

// TestQualityArbitrationRunAccepted — 200 accepted, prázdne telo = defaulty
// adaptéra (model/scope prázdne, actor z identity = anonymous bez auth).
func TestQualityArbitrationRunAccepted(t *testing.T) {
	run := &fakeQualityArbitrationRun{accepted: QualityArbitrationAccepted{
		Status: "accepted", Model: "arbiter-x", CorpusDigest: qualityTestDigest(),
	}}
	s := newQualityServer(nil, run)

	rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("telo nie je JSON: %v", err)
	}
	if got := body["status"]; got != "accepted" {
		t.Errorf("status = %v, chceme accepted", got)
	}
	if got := body["model"]; got != "arbiter-x" {
		t.Errorf("model = %v, chceme arbiter-x", got)
	}
	if got := body["corpus_digest"]; got != qualityTestDigest() {
		t.Errorf("corpus_digest = %v, chceme %q", got, qualityTestDigest())
	}
	if run.got.Actor != anonymousSubject {
		t.Errorf("actor = %q, chceme %q (žiadna identita ⇒ anonymous, nie prázdne)", run.got.Actor, anonymousSubject)
	}
	if run.got.Model != "" || run.got.Scope != "" {
		t.Errorf("model/scope = %q/%q, chceme prázdne (defaulty adaptéra)", run.got.Model, run.got.Scope)
	}
}

// TestQualityArbitrationRunBody — explicitné telo {model, scope} prejde do
// seamu; neznáme pole, neplatný scope a príliš dlhý model sú 400 (seam sa
// nevolá — žiadny beh s iným rozsahom, než operátor zamýšľal).
func TestQualityArbitrationRunBody(t *testing.T) {
	t.Run("explicit body", func(t *testing.T) {
		run := &fakeQualityArbitrationRun{accepted: QualityArbitrationAccepted{Status: "accepted"}}
		s := newQualityServer(nil, run)
		rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", `{"model":" arbiter-y ","scope":"all"}`, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
		}
		if run.got.Model != "arbiter-y" || run.got.Scope != qualityArbitrationScopeAll {
			t.Errorf("seam dostal %q/%q, chceme arbiter-y/all", run.got.Model, run.got.Scope)
		}
	})

	cases := []struct {
		name string
		body string
		want string
	}{
		{"unknown field", `{"model":"m","bogus":1}`, "invalid body"},
		{"bad scope", `{"scope":"everything"}`, "invalid scope"},
		{"long model", `{"model":"` + strings.Repeat("m", qualityArbitrationModelMax+1) + `"}`, "invalid model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeQualityArbitrationRun{accepted: QualityArbitrationAccepted{Status: "accepted"}}
			s := newQualityServer(nil, run)
			rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", tc.body, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, chceme 400 (telo=%s)", rec.Code, rec.Body.String())
			}
			if got := decodeProblemMap(t, rec)["title"]; got != tc.want {
				t.Errorf("title = %v, chceme %q", got, tc.want)
			}
			if run.calls != 0 {
				t.Errorf("seam sa nesmie volať pri neplatnom tele (calls=%d)", run.calls)
			}
		})
	}
}

// TestQualityArbitrationRunConflicts — 409 keď beh beží (jednorazovosť) a 503
// keď korpus nie je dostupný (hint na GNOT_QUALITY_CORPUS_DIR).
func TestQualityArbitrationRunConflicts(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		s := newQualityServer(nil, &fakeQualityArbitrationRun{err: ErrQualityArbitrationRunning})
		rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", "")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, chceme 409 (telo=%s)", rec.Code, rec.Body.String())
		}
		body := decodeProblemMap(t, rec)
		if got := body["title"]; got != "arbitration already running" {
			t.Errorf("title = %v, chceme arbitration already running", got)
		}
		if !problemHintContains(t, body, "run.running") {
			t.Errorf("errors[] hint nemení polling stavu: %v", body["errors"])
		}
	})

	t.Run("corpus unavailable", func(t *testing.T) {
		s := newQualityServer(nil, &fakeQualityArbitrationRun{err: ErrQualityArbitrationCorpusUnavailable})
		rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, chceme 503 (telo=%s)", rec.Code, rec.Body.String())
		}
		body := decodeProblemMap(t, rec)
		if got := body["title"]; got != "quality corpus unavailable" {
			t.Errorf("title = %v, chceme quality corpus unavailable", got)
		}
		if !problemHintContains(t, body, "GNOT_QUALITY_CORPUS_DIR") {
			t.Errorf("errors[] hint nemení GNOT_QUALITY_CORPUS_DIR: %v", body["errors"])
		}
	})
}

// TestQualityArbitrationRunAbsentSeam — POST bez nasadeného seamu = 404
// problem+json s hintom (rovnaká úprimná neprítomnosť ako GET).
func TestQualityArbitrationRunAbsentSeam(t *testing.T) {
	s := newQualityServer(nil, nil)
	rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, chceme 404 (telo=%s)", rec.Code, rec.Body.String())
	}
	body := decodeProblemMap(t, rec)
	if got := body["title"]; got != "quality arbitration unavailable" {
		t.Errorf("title = %v, chceme quality arbitration unavailable", got)
	}
	if !problemHintContains(t, body, "WithQualityArbitrationRunner") {
		t.Errorf("errors[] hint nemení runner seam: %v", body["errors"])
	}
}

// TestQualityArbitrationRunInternalError — iná chyba triggera = 500 bez
// detailu (InternalError kontrakt).
func TestQualityArbitrationRunInternalError(t *testing.T) {
	s := newQualityServer(nil, &fakeQualityArbitrationRun{err: errors.New("llm exploded")})
	rec := qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, chceme 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "llm exploded") {
		t.Errorf("500 nesmie odhaliť detail seamu: %s", rec.Body.String())
	}
}

// TestQualityArbitrationAuthLevels — RBAC úrovne: GET viewer+, POST editor+.
// Montáž s authenticatorom (JWKS z jwt_test.go helperov), bez siete.
func TestQualityArbitrationAuthLevels(t *testing.T) {
	key := newTestRSAKey(t, "kid-quality")
	jwks := newWarmedJWKS(t, fixedClock(), key)
	v := NewJWTVerifier(jwks, testIssuer, testAudience, fixedClock())
	a := NewAuthenticator(v, testAudience)

	read := &fakeQualityArbitrationRead{info: sampleQualityArbitrationInfo()}
	run := &fakeQualityArbitrationRun{accepted: QualityArbitrationAccepted{Status: "accepted"}}
	s := NewServer(domain.Config{Version: "test"},
		WithAuthenticator(a),
		WithQualityArbitrationRead(read),
		WithQualityArbitrationRunner(run),
	)
	tokens := matrixTokens(t, key)

	// GET bez tokenu → 401 + RFC 6750 výzva.
	rec := do(t, s, http.MethodGet, "/api/v1/quality/arbitration")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET bez tokenu: status = %d, chceme 401", rec.Code)
	}
	if rec.Header().Get(wwwAuthenticateHeader) == "" {
		t.Errorf("GET 401 musí niesť WWW-Authenticate")
	}
	// GET viewer → 200.
	rec = doAuth(t, s, http.MethodGet, "/api/v1/quality/arbitration", bearerPrefix+tokens[LevelViewer])
	if rec.Code != http.StatusOK {
		t.Fatalf("GET viewer: status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
	}
	// POST viewer → 403 s required_role=editor (route-level need).
	rec = qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", bearerPrefix+tokens[LevelViewer])
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST viewer: status = %d, chceme 403 (telo=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeProblemMap(t, rec)["required_role"]; got != LevelEditor.String() {
		t.Errorf("POST viewer: required_role = %v, chceme %q", got, LevelEditor.String())
	}
	// POST editor → 200 a actor = overený subject (AK-4 stopa).
	rec = qualityDoPost(t, s, "/api/v1/quality/arbitration/run", "", bearerPrefix+tokens[LevelEditor])
	if rec.Code != http.StatusOK {
		t.Fatalf("POST editor: status = %d, chceme 200 (telo=%s)", rec.Code, rec.Body.String())
	}
	if run.got.Actor != "subj-editor" {
		t.Errorf("actor = %q, chceme overený subject subj-editor (AK-4)", run.got.Actor)
	}
}

// TestQualityArbitrationOpenAPIContract — dokument musí deklarovať obe cesty
// s tou istou rolou, akú vynucuje router (viewer/editor), x-status
// implemented, filter corpus_digest, Idempotency-Key a 409/503 odpovede.
// Kontrakt číta CI brána openapi-validate z live /openapi.json.
func TestQualityArbitrationOpenAPIContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData([]byte(openapiSpec))
	if err != nil {
		t.Fatalf("LoadFromData: %v", err)
	}
	if err := doc.Validate(t.Context(), openapi3.EnableMultiError()); err != nil {
		t.Fatalf("doc.Validate: %v", err)
	}

	get := doc.Paths.Value("/api/v1/quality/arbitration")
	if get == nil || get.Get == nil {
		t.Fatal("chýba GET /api/v1/quality/arbitration v openapi.json")
	}
	if got, want := get.Get.Extensions["x-required-role"], LevelViewer.String(); got != want {
		t.Errorf("GET x-required-role = %v, chceme %q (router: protectRead LevelViewer)", got, want)
	}
	if got := get.Get.Extensions["x-status"]; got != "implemented" {
		t.Errorf("GET x-status = %v, chceme implemented", got)
	}
	digestParam := false
	for _, p := range get.Get.Parameters {
		if p.Value != nil && p.Value.Name == "corpus_digest" && p.Value.In == "query" {
			digestParam = true
		}
	}
	if !digestParam {
		t.Error("GET musí deklarovať query parameter corpus_digest")
	}
	if get.Get.Responses.Status(http.StatusNotFound) == nil {
		t.Error("GET musí deklarovať 404 (nil seam / žiadny beh)")
	}

	post := doc.Paths.Value("/api/v1/quality/arbitration/run")
	if post == nil || post.Post == nil {
		t.Fatal("chýba POST /api/v1/quality/arbitration/run v openapi.json")
	}
	if got, want := post.Post.Extensions["x-required-role"], LevelEditor.String(); got != want {
		t.Errorf("POST x-required-role = %v, chceme %q (router: protectMutating LevelEditor)", got, want)
	}
	if got := post.Post.Extensions["x-status"]; got != "implemented" {
		t.Errorf("POST x-status = %v, chceme implemented", got)
	}
	if post.Post.Responses.Status(http.StatusConflict) == nil {
		t.Error("POST musí deklarovať 409 (beh už beží)")
	}
	if post.Post.Responses.Status(http.StatusServiceUnavailable) == nil {
		t.Error("POST musí deklarovať 503 (korpus nedostupný)")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
