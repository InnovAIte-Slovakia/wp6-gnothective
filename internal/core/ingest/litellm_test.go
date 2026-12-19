// Testy LiteLLM proxy klienta (requirement S4b): read-only GET /v1/models
// (zoznam modelov), /health (stav endpointov — counts + PLNÉ healthy/unhealthy
// zoznamy + membership) a /health/liveliness (liveness sonda)
// Bearer auth z GNOT_LITELLM_KEY, 401 → honest error s hintom na
// GNOT_LITELLM_KEY. HTTP ide cez httptest stub — žiadna sieť, žiadny reálny
// LiteLLM.
package ingest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// liteLLMStub — LiteLLM stub: capture poslednej cesty/Authorization/Accept a
// nastaviteľná odpoveď (kód + telo). Všetky prístupy cez mutex (race-clean).
type liteLLMStub struct {
	srv *httptest.Server

	mu        sync.Mutex
	lastPath  string
	lastQuery string
	lastAuth  string
	lastAcc   string
	code      int
	body      string
}

func newLiteLLMStub(t *testing.T) *liteLLMStub {
	t.Helper()
	s := &liteLLMStub{code: http.StatusOK}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastPath = r.URL.Path
		s.lastQuery = r.URL.RawQuery
		s.lastAuth = r.Header.Get("Authorization")
		s.lastAcc = r.Header.Get("Accept")
		code, body := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *liteLLMStub) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *liteLLMStub) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPath
}

func (s *liteLLMStub) query() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQuery
}

func (s *liteLLMStub) auth() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAuth
}

func (s *liteLLMStub) accept() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAcc
}

// TestLiteLLMClientModels — GET /v1/models s Bearer kľúčom; kompaktné bounded
// riadky "id | owned_by=<owner>" (owned_by sa vynechá, keď chýba).
func TestLiteLLMClientModels(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"object":"list","data":[
	  {"id":"glm-5.3-flash","object":"model","owned_by":"litellm"},
	  {"id":"deepseek-v4.1-flash","object":"model","owned_by":"litellm"},
	  {"id":"gpt-4o-mini","object":"model"}
	]}`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Models(context.Background(), 100)
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if s.path() != "/v1/models" {
		t.Fatalf("path = %q, očakávam /v1/models", s.path())
	}
	if got := s.auth(); got != "Bearer sk-dummy" {
		t.Fatalf("Authorization = %q, očakávam Bearer sk-dummy", got)
	}
	if s.accept() != "application/json" {
		t.Fatalf("Accept = %q, očakávam application/json", s.accept())
	}
	for _, want := range []string{
		"glm-5.3-flash | owned_by=litellm",
		"deepseek-v4.1-flash | owned_by=litellm",
		"gpt-4o-mini",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "gpt-4o-mini | owned_by=-") {
		t.Fatalf("chýbajúci owned_by nesmie vygenerovať prázdny segment:\n%s", out)
	}
}

// TestLiteLLMClientModelsBounded — viac modelov než limit → tail-keep s
// hlavičkou (bounded výstupný kontrakt, house textutil).
func TestLiteLLMClientModelsBounded(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"data":[{"id":"m1"},{"id":"m2"},{"id":"m3"}]}`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Models(context.Background(), 2)
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if !strings.Contains(out, "posledných 2 z 3") {
		t.Fatalf("chýba hlavička orezania:\n%s", out)
	}
	if strings.Contains(out, "m1") || !strings.Contains(out, "m2") || !strings.Contains(out, "m3") {
		t.Fatalf("tail-keep nechal nesprávne riadky:\n%s", out)
	}
}

// TestLiteLLMClientHealth — GET /health: counts + PLNÉ zoznamy healthy aj
// unhealthy endpointov (live shape litellm proxy); bez pomenovaného modelu sa
// membership riadok neemituje (D4 backward compat).
func TestLiteLLMClientHealth(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{
	  "healthy_endpoints": [{"model": "glm-5.3-flash", "api_base": "https://x"}],
	  "unhealthy_endpoints": [{"model": "qwen3-235b", "error": "timeout"}],
	  "healthy_count": 1,
	  "unhealthy_count": 1
	}`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Health(context.Background(), "")
	if err != nil {
		t.Fatalf("Health error: %v", err)
	}
	if s.path() != "/health" {
		t.Fatalf("path = %q, očakávam /health", s.path())
	}
	for _, want := range []string{"healthy=1 unhealthy=1", "healthy_endpoints: glm-5.3-flash", "unhealthy_endpoints: qwen3-235b"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "membership:") {
		t.Fatalf("bez modelu sa membership riadok nesmie emitovať:\n%s", out)
	}
}

// TestLiteLLMClientLiveliness — GET /health/liveliness → 200 s telom
// "I'm alive!" (live shape litellm health endpointu).
func TestLiteLLMClientLiveliness(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `"I'm alive!"`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Liveliness(context.Background())
	if err != nil {
		t.Fatalf("Liveliness error: %v", err)
	}
	if s.path() != "/health/liveliness" {
		t.Fatalf("path = %q, očakávam /health/liveliness", s.path())
	}
	for _, want := range []string{"200", "I'm alive!"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestLiteLLMClientUnauthorizedHint — 401 → honest error s hintom na
// GNOT_LITELLM_KEY (S4b: AK-4 401 surface).
func TestLiteLLMClientUnauthorizedHint(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusUnauthorized, `{"error":{"message":"Authentication Error, Invalid proxy server token passed."}}`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	_, err := c.Models(context.Background(), 10)
	if err == nil {
		t.Fatal("401 → očakávam honest error")
	}
	for _, want := range []string{"401", "GNOT_LITELLM_KEY"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestLiteLLMClientAnonymousNoHeader — prázdny kľúč → žiadny Authorization
// header (transport ho neposiela; server odpovie 401).
func TestLiteLLMClientAnonymousNoHeader(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"data":[]}`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	if _, err := c.Models(context.Background(), 10); err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if got := s.auth(); got != "" {
		t.Fatalf("anonymný klient poslal Authorization %q (kľúč je nepovinný na transporte)", got)
	}
}

// TestLiteLLMClientEmptyModels — prázdny zoznam modelov = normálny prázdny
// výsledok (""), nie chyba.
func TestLiteLLMClientEmptyModels(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"object":"list","data":[]}`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Models(context.Background(), 10)
	if err != nil {
		t.Fatalf("prázdny zoznam musí byť \"\", nie chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// TestLiteLLMClientHealthServerError — 500 s ne-JSON telom → honest error
// (status + excerpt), žiadne tiché prázdno.
func TestLiteLLMClientHealthServerError(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusInternalServerError, `upstream exploded`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	_, err := c.Health(context.Background(), "")
	if err == nil {
		t.Fatal("500 → očakávam honest error")
	}
	for _, want := range []string{"500", "upstream exploded"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestLiteLLMClientLivelinessShutdownError — 503 (graceful shutdown) → honest
// error, nie tichý výstup (S6 doplnenie — nový kód ≥80 % per
// funkcia).
func TestLiteLLMClientLivelinessShutdownError(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusServiceUnavailable, `Service Unavailable`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	_, err := c.Liveliness(context.Background())
	if err == nil {
		t.Fatal("503 → očakávam honest error")
	}
	for _, want := range []string{"503", "litellm liveliness"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// liteLLMHealthFixture78 — AK-1 fixture: inv-01a1a344 shape —
// 67 healthy + 11 unhealthy = 78 endpointov, mistral-small ∈ healthy.
func liteLLMHealthFixture78(t *testing.T) string {
	t.Helper()
	raw, ferr := os.ReadFile("testdata/litellm_health_78.json")
	if ferr != nil {
		t.Fatalf("fixture testdata/litellm_health_78.json: %v", ferr)
	}
	return string(raw)
}

// TestLiteLLMHealthFullLists78FromFixture — AK-1: uložený health
// dôkaz obsahuje VŠETKÝCH 78 mien endpointov; žiadny "…(+N)" ani "…[skrátené]"
// sa negeneruje (AK-2 pin nad health renderom); riadky ostávajú pod per-line
// stropom, lebo zoznam sa zalamuje na hranici mena — nie orezaním.
func TestLiteLLMHealthFullLists78FromFixture(t *testing.T) {
	raw := liteLLMHealthFixture78(t)
	var shape liteLLMHealth
	if err := json.Unmarshal([]byte(raw), &shape); err != nil {
		t.Fatalf("fixture decode: %v", err)
	}
	if len(shape.HealthyEndpoints) != 67 || len(shape.UnhealthyEndpoints) != 11 {
		t.Fatalf("fixture shape = %d healthy + %d unhealthy, očakávam 67+11",
			len(shape.HealthyEndpoints), len(shape.UnhealthyEndpoints))
	}
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, raw)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Health(context.Background(), "mistral-small")
	if err != nil {
		t.Fatalf("Health error: %v", err)
	}
	for _, ep := range shape.HealthyEndpoints {
		if !strings.Contains(out, ep.Model) {
			t.Fatalf("render stratil healthy endpoint %q:\n%s", ep.Model, out)
		}
	}
	for _, ep := range shape.UnhealthyEndpoints {
		if !strings.Contains(out, ep.Model) {
			t.Fatalf("render stratil unhealthy endpoint %q:\n%s", ep.Model, out)
		}
	}
	if !strings.Contains(out, "healthy=67 unhealthy=11") {
		t.Fatalf("counts riadok chýba:\n%s", out)
	}
	for _, forbidden := range []string{"…(+", "…[skrátené]"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("render obsahuje zakázaný marker %q (dôkaz nesmie stratiť záznam):\n%s", forbidden, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) > obsQueryMaxLineBytes {
			t.Fatalf("riadok %d B > obsQueryMaxLineBytes %d: %q", len(line), obsQueryMaxLineBytes, line)
		}
	}
	if !strings.Contains(out, "membership: mistral-small = healthy") {
		t.Fatalf("membership riadok chýba:\n%s", out)
	}
}

// TestLiteLLMHealthMembership — AK-3 (D4): pomenovaný model dostane
// membership riadok s správnym verdiktom (healthy | unhealthy | not listed);
// bez modelu sa riadok neemituje a render je plný (backward compat).
func TestLiteLLMHealthMembership(t *testing.T) {
	const body = `{
	  "healthy_endpoints": [{"model": "mistral-small"}, {"model": "glm-5.3-flash"}],
	  "unhealthy_endpoints": [{"model": "qwen3-235b"}],
	  "healthy_count": 2,
	  "unhealthy_count": 1
	}`
	for _, tc := range []struct {
		name  string
		model string
		want  string
	}{
		{"healthy", "mistral-small", "membership: mistral-small = healthy"},
		{"unhealthy", "qwen3-235b", "membership: qwen3-235b = unhealthy"},
		{"not listed", "unknown-model", "membership: unknown-model = not listed"},
		{"whitespace trimmed", "  mistral-small  ", "membership: mistral-small = healthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLiteLLMStub(t)
			s.respond(http.StatusOK, body)
			c := NewLiteLLMClient(s.srv.URL, "", nil)
			out, err := c.Health(context.Background(), tc.model)
			if err != nil {
				t.Fatalf("Health error: %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("výstup neobsahuje %q:\n%s", tc.want, out)
			}
		})
	}
}

// TestLiteLLMClientModelsEmptyIDDash — model bez id a ownera → "-" placeholder
// (liteLLMOrDash empty vetva; S6 coverage). Bounded render (D3) nesie
// JSON príznak ako prvý riadok (kompletný render → truncated=false).
func TestLiteLLMClientModelsEmptyIDDash(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"data":[{"id":"","owned_by":""}]}`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.Models(context.Background(), 10)
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], textutil.TruncationFlagLinePrefix) || lines[1] != "-" {
		t.Fatalf("out = %q, očakávam príznak + placeholder \"-\"", out)
	}
}

// TestLiteLLMClientMetricsPassthrough — GET /metrics: text/plain Prometheus
// expozícia sa vracia RAW (žiadny JSON decode), Bearer na drôte.
func TestLiteLLMClientMetricsPassthrough(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, "# HELP litellm_requests_total total\nlitellm_requests_total 42\n")
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Metrics(context.Background())
	if err != nil {
		t.Fatalf("Metrics error: %v", err)
	}
	if s.path() != "/metrics" {
		t.Fatalf("path = %q, očakávam /metrics", s.path())
	}
	if got := s.auth(); got != "Bearer sk-dummy" {
		t.Fatalf("Authorization = %q, očekávam Bearer sk-dummy", got)
	}
	for _, want := range []string{"litellm_requests_total 42", "# HELP litellm_requests_total"} {
		if !strings.Contains(out, want) {
			t.Fatalf("RAW metrics text neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestLiteLLMClientMetricsAuthErrors — 401/403 → typed honest error text
// (endpoint disabled or auth changed), nie house status error.
func TestLiteLLMClientMetricsAuthErrors(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		s := newLiteLLMStub(t)
		s.respond(code, "denied")
		c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)
		_, err := c.Metrics(context.Background())
		if err == nil {
			t.Fatalf("HTTP %d → očakávam honest error", code)
		}
		for _, want := range []string{"litellm metrics unavailable (HTTP " + strconv.Itoa(code), "endpoint disabled or auth changed"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("HTTP %d err = %q, očakávam %q", code, err.Error(), want)
			}
		}
	}
}

// TestLiteLLMClientLogsRows — GET /spend/logs/v2 s RFC3339 UTC oknom; riadky
// → compact text (request_id | model | spend | tokens | start).
func TestLiteLLMClientLogsRows(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `[{"request_id":"req-1","model":"glm-5.3-flash","spend":0.001234,"total_tokens":321,"startTime":"2026-10-19T04:00:00Z"}]`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.Logs(context.Background(), 100)
	if err != nil {
		t.Fatalf("Logs error: %v", err)
	}
	if s.path() != "/spend/logs/v2" {
		t.Fatalf("path = %q, očakávam /spend/logs/v2", s.path())
	}
	q, perr := url.ParseQuery(s.query())
	if perr != nil {
		t.Fatalf("query parse: %v", perr)
	}
	for _, key := range []string{"start_date", "end_date"} {
		v := q.Get(key)
		if v == "" {
			t.Fatalf("query nemá %s: %q", key, s.query())
		}
		if _, terr := time.Parse(time.RFC3339, v); terr != nil {
			t.Fatalf("%s = %q nie je RFC3339: %v", key, v, terr)
		}
	}
	for _, want := range []string{"req-1", "glm-5.3-flash", "spend=0.001234", "tokens=321", "start=2026-10-19T04:00:00Z"} {
		if !strings.Contains(out, want) {
			t.Fatalf("logs výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestLiteLLMClientLogsFullRenderOnZeroLimit — D2: limit <= 0 =
// PLNÝ render dôkazu pri zbere (žiadna tail-keep hlavička, žiadny stratený
// riadok). Kladný limit ostáva bounded (parita s pôvodným kontraktom).
func TestLiteLLMClientLogsFullRenderOnZeroLimit(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `[{"request_id":"req-1","model":"a"},{"request_id":"req-2","model":"b"},{"request_id":"req-3","model":"c"}]`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.Logs(context.Background(), 0)
	if err != nil {
		t.Fatalf("Logs error: %v", err)
	}
	for _, want := range []string{"req-1", "req-2", "req-3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plný render stratil %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("plný render nesmie niesť tail-keep hlavičku:\n%s", out)
	}
}

// TestLiteLLMClientModelInfoFullRenderOnZeroLimit — D2: limit <= 0
// = plný render model_info dôkazu (bez stropu, bez hlavičky).
func TestLiteLLMClientModelInfoFullRenderOnZeroLimit(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"data":[{"model_name":"m-1"},{"model_name":"m-2"},{"model_name":"m-3"}]}`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.ModelInfo(context.Background(), 0)
	if err != nil {
		t.Fatalf("ModelInfo error: %v", err)
	}
	for _, want := range []string{"m-1", "m-2", "m-3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plný render stratil %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("plný render nesmie niesť tail-keep hlavičku:\n%s", out)
	}
}

// TestLiteLLMClientLogsEmptyNotice — prázdne pole = deterministické "no data"
// hlásenie (NIE chyba, NIE prázdny reťazec).
func TestLiteLLMClientLogsEmptyNotice(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.Logs(context.Background(), 100)
	if err != nil {
		t.Fatalf("prázdne logs nesmú byť chyba: %v", err)
	}
	if out != liteLLMLogsEmptyNotice {
		t.Fatalf("out = %q, očakávam %q", out, liteLLMLogsEmptyNotice)
	}
}

// TestLiteLLMClientLogsServerError — non-2xx → honest error menujúci resource.
func TestLiteLLMClientLogsServerError(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusInternalServerError, `db down`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	_, err := c.Logs(context.Background(), 100)
	if err == nil {
		t.Fatal("500 → očakávam honest error")
	}
	for _, want := range []string{"litellm logs", "500", "db down"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam %q", err.Error(), want)
		}
	}
}

// TestLiteLLMClientModelInfo — GET /model/info: model_name + bezpečná
// metadata podmnožina (id/mode/db_model/base_model).
func TestLiteLLMClientModelInfo(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"data":[{"model_name":"glm-5.3-flash","model_info":{"id":"glm-5.3-flash","mode":"chat","db_model":true,"base_model":"zai/glm"}}]}`)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.ModelInfo(context.Background(), 100)
	if err != nil {
		t.Fatalf("ModelInfo error: %v", err)
	}
	if s.path() != "/model/info" {
		t.Fatalf("path = %q, očakávam /model/info", s.path())
	}
	for _, want := range []string{"glm-5.3-flash", "mode=chat", "base_model=zai/glm"} {
		if !strings.Contains(out, want) {
			t.Fatalf("model_info výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestLiteLLMClientModelInfoEmpty — prázdne data → "" (normálny prázdny stav).
func TestLiteLLMClientModelInfoEmpty(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `{"data":[]}`)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.ModelInfo(context.Background(), 10)
	if err != nil {
		t.Fatalf("prázdne model_info nesmie byť chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
