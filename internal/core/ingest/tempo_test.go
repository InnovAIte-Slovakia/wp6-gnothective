// Testy Tempo raw-query klienta (requirement S2): tempo_trace (404 =
// prázdny výsledok), tempo_search (TraceQL), tag discovery. HTTP ide cez
// httptest stub — žiadna sieť, žiadny reálny Tempo. JSON shape zrkadlí LIVE
// demo shape (read-only probe 2026-10-13, tempo.example.com):
//   - search: {"traces":[{traceID,rootServiceName,rootTraceName,
//     startTimeUnixNano(string),durationMs}],"metrics":{...}}
//   - trace:  {"batches":[{resource:{attributes:[...]},scopeSpans:[{spans:[...]}]}]}
//     (protojson; startTimeUnixNano/endTimeUnixNano sú string nanos)
//   - tags:   {"tagNames":[...],"metrics":{...}}
//   - values: {"tagValues":[...]} — tolerantne aj {"type","value"} obálka
package ingest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// tempoStub — Tempo stub: capture poslednej cesty/Accept/query a nastaviteľná
// odpoveď (kód + telo). Všetky prístupy cez mutex (race-clean).
type tempoStub struct {
	srv *httptest.Server

	mu      sync.Mutex
	lastPtr string
	lastEsc string
	lastQ   url.Values
	lastAcc string
	code    int
	body    string
}

func newTempoStub(t *testing.T) *tempoStub {
	t.Helper()
	s := &tempoStub{code: http.StatusOK}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastPtr = r.URL.Path
		s.lastEsc = r.URL.EscapedPath()
		s.lastQ = r.URL.Query()
		s.lastAcc = r.Header.Get("Accept")
		code, body := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *tempoStub) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *tempoStub) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPtr
}

func (s *tempoStub) escapedPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEsc
}

func (s *tempoStub) query() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ
}

func (s *tempoStub) accept() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAcc
}

// tempoTraceWithSpans — protojson trace (jeden batch, service.name=litellm),
// spanmi menovanými podľa `names` (durácia 1 ms, rastúci start).
func tempoTraceWithSpans(names ...string) string {
	spans := make([]string, 0, len(names))
	for i, n := range names {
		start := 1791920654860163072 + int64(i)*10000000
		spans = append(spans, fmt.Sprintf(
			`{"traceId":"tr","spanId":"sp%d","name":%q,"startTimeUnixNano":"%d","endTimeUnixNano":"%d","status":{"code":"STATUS_CODE_OK"}}`,
			i, n, start, start+1000000))
	}
	return `{"batches":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"litellm"}},{"key":"telemetry.sdk.name","value":{"stringValue":"opentelemetry"}}]},"scopeSpans":[{"scope":{"name":"litellm"},"spans":[` +
		strings.Join(spans, ",") + `]}]}]}`
}

// tempoSearchJSON — live shape: prvý trace plný, druhý bez rootTraceName a
// durationMs (tolerancia chýbajúcich polí).
const tempoSearchJSON = `{"traces":[{"traceID":"aaa","rootServiceName":"frontend","rootTraceName":"/cart","startTimeUnixNano":"1634727903545000000","durationMs":611},{"traceID":"bbb","rootServiceName":"frontend","startTimeUnixNano":"1634727775935000000"}],"metrics":{"inspectedTraces":3100}}`

func TestTempoTraceByIDShapeAndParse(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, tempoTraceWithSpans("postgres", "redis"))
	// Trailing slash v baseURL → TrimSuffix v ctor (house pattern).
	c := NewTempoClient(srv.srv.URL+"/", nil)

	out, err := c.TraceByID(context.Background(), "abc123", 0)
	if err != nil {
		t.Fatalf("TraceByID: %v", err)
	}
	if srv.path() != "/api/traces/abc123" {
		t.Errorf("path = %q, chcelo sa /api/traces/abc123", srv.path())
	}
	if srv.accept() != "application/json" {
		t.Errorf("Accept = %q, chcelo sa application/json", srv.accept())
	}
	for _, want := range []string{"litellm", "postgres", "redis", "sp0", "sp1", "1ms", "2026-10-"} {
		if !strings.Contains(out, want) {
			t.Errorf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

func TestTempoTraceByIDNotFoundIsEmpty(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusNotFound, "")
	c := NewTempoClient(srv.srv.URL, nil)

	out, err := c.TraceByID(context.Background(), "00000000000000000000000000000000", 0)
	if err != nil {
		t.Fatalf("404 musí byť normálny prázdny výsledok, dostal err: %v", err)
	}
	if out != "" {
		t.Fatalf("404 → out = %q, chcelo sa \"\"", out)
	}
}

func TestTempoTraceByIDServerError(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusInternalServerError, "boom")
	c := NewTempoClient(srv.srv.URL, nil)

	if _, err := c.TraceByID(context.Background(), "abc", 0); err == nil {
		t.Fatal("500 → očakávam honest error")
	} else if !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %q, chcelo sa obsahovať status 500 a telo", err.Error())
	}
}

func TestTempoTraceByIDDecodeError(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, "not-json")
	c := NewTempoClient(srv.srv.URL, nil)

	if _, err := c.TraceByID(context.Background(), "abc", 0); err == nil {
		t.Fatal("nevalidný JSON → očakávam honest error")
	} else if !strings.Contains(err.Error(), "decode") {
		t.Fatalf("err = %q, chcelo sa decode chybu", err.Error())
	}
}

func TestTempoTraceByIDLimitTailKeep(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, tempoTraceWithSpans("s0", "s1", "s2"))
	c := NewTempoClient(srv.srv.URL, nil)

	out, err := c.TraceByID(context.Background(), "abc", 1)
	if err != nil {
		t.Fatalf("TraceByID: %v", err)
	}
	if !strings.Contains(out, "[limit:") {
		t.Fatalf("limit 1 z 3 spanov → očakávam hlavičku orezania:\n%s", out)
	}
	if strings.Contains(out, "s0") || !strings.Contains(out, "s2") {
		t.Fatalf("tail-keep musí držať posledný span, nie prvý:\n%s", out)
	}
}

func TestTempoSearchURLShapeAndRender(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, tempoSearchJSON)
	c := NewTempoClient(srv.srv.URL, nil)

	out, err := c.Search(context.Background(), "service.name=frontend && duration>1s", 0)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if srv.path() != "/api/search" {
		t.Errorf("path = %q, chcelo sa /api/search", srv.path())
	}
	q := srv.query()
	if q.Get("query") != "service.name=frontend && duration>1s" {
		t.Errorf("query = %q", q.Get("query"))
	}
	if q.Get("limit") != "100" {
		t.Errorf("limit = %q, chcelo sa default 100", q.Get("limit"))
	}
	for _, want := range []string{"aaa", "frontend", "/cart", "611ms", "2021-10-20"} {
		if !strings.Contains(out, want) {
			t.Errorf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

func TestTempoSearchTolerantMissingFields(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, tempoSearchJSON)
	c := NewTempoClient(srv.srv.URL, nil)

	out, err := c.Search(context.Background(), "{}", 50)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if !strings.Contains(out, "bbb") || !strings.Contains(out, "frontend") {
		t.Fatalf("trace bez rootTraceName/durationMs sa musí vyrenderovať:\n%s", out)
	}
	if !strings.Contains(out, "aaa") {
		t.Fatalf("limit 50 ≥ 2 trace → čakám oba riadky:\n%s", out)
	}
}

func TestTempoSearchServerError(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusBadGateway, "upstream down")
	c := NewTempoClient(srv.srv.URL, nil)

	if _, err := c.Search(context.Background(), "{}", 0); err == nil {
		t.Fatal("502 → očakávam honest error")
	} else if !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %q, chcelo sa status 502", err.Error())
	}
}

func TestTempoTags(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, `{"tagNames":["service.name","db.system","http.method"],"metrics":{"inspectedBytes":"1"}}`)
	c := NewTempoClient(srv.srv.URL, nil)

	out, err := c.Tags(context.Background(), 0)
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if srv.path() != "/api/search/tags" {
		t.Errorf("path = %q, chcelo sa /api/search/tags", srv.path())
	}
	for _, want := range []string{"service.name", "db.system", "http.method"} {
		if !strings.Contains(out, want) {
			t.Errorf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

func TestTempoTagValuesPlainAndTyped(t *testing.T) {
	t.Run("plain strings (live shape)", func(t *testing.T) {
		srv := newTempoStub(t)
		srv.respond(http.StatusOK, `{"tagValues":["ethical-monitor","litellm"],"metrics":{"inspectedBytes":"266270"}}`)
		c := NewTempoClient(srv.srv.URL, nil)

		out, err := c.TagValues(context.Background(), "service.name", 0)
		if err != nil {
			t.Fatalf("TagValues: %v", err)
		}
		if srv.path() != "/api/v2/search/tag/service.name/values" {
			t.Errorf("path = %q", srv.path())
		}
		if !strings.Contains(out, "ethical-monitor") || !strings.Contains(out, "litellm") {
			t.Fatalf("výstup neobsahuje hodnoty:\n%s", out)
		}
	})

	t.Run("typed objects (newer Tempo)", func(t *testing.T) {
		srv := newTempoStub(t)
		srv.respond(http.StatusOK, `{"tagValues":[{"type":"string","value":"cartservice"},{"type":"number","value":200}],"metrics":{}}`)
		c := NewTempoClient(srv.srv.URL, nil)

		out, err := c.TagValues(context.Background(), "service.name", 0)
		if err != nil {
			t.Fatalf("TagValues: %v", err)
		}
		if !strings.Contains(out, "cartservice") || !strings.Contains(out, "200") {
			t.Fatalf("tolerantný parse {type,value} zlyhal:\n%s", out)
		}
	})
}

func TestTempoTagValuesPathEscape(t *testing.T) {
	srv := newTempoStub(t)
	srv.respond(http.StatusOK, `{"tagValues":[],"metrics":{}}`)
	c := NewTempoClient(srv.srv.URL, nil)

	if _, err := c.TagValues(context.Background(), "a/b", 0); err != nil {
		t.Fatalf("TagValues: %v", err)
	}
	if got := srv.escapedPath(); got != "/api/v2/search/tag/a%2Fb/values" {
		t.Fatalf("escaped path = %q, chcelo sa /api/v2/search/tag/a%%2Fb/values", got)
	}
}

// TestTempoClientBrokenBaseURL — neplatná base URL (nekonštruovateľný
// request) → honest error vo VŠETKÝCH verejných metódach (S6
// doplnenie — nový kód ≥80 % per funkcia; get-error vetvy).
func TestTempoClientBrokenBaseURL(t *testing.T) {
	c := NewTempoClient("http://bad host", nil)
	ctx := context.Background()

	if _, err := c.TraceByID(ctx, "abc", 5); err == nil {
		t.Fatal("TraceByID: očakávam honest error pri neplatnej base URL")
	}
	if _, err := c.Search(ctx, "q", 5); err == nil {
		t.Fatal("Search: očakávam honest error pri neplatnej base URL")
	}
	if _, err := c.Tags(ctx, 5); err == nil {
		t.Fatal("Tags: očakávam honest error pri neplatnej base URL")
	}
	if _, err := c.TagValues(ctx, "service.name", 5); err == nil {
		t.Fatal("TagValues: očakávam honest error pri neplatnej base URL")
	}
}

// TestTempoTagsStatusErrorTruncationAndDecode — tags: 500 s telom nad 512 B →
// status error s bounded výrezom; nevalidný JSON → decode honest error
// (S6 coverage).
func TestTempoTagsStatusErrorTruncationAndDecode(t *testing.T) {
	s := newTempoStub(t)
	c := NewTempoClient(s.srv.URL, nil)
	ctx := context.Background()

	s.respond(http.StatusInternalServerError, strings.Repeat("t", 600))
	_, err := c.Tags(ctx, 10)
	if err == nil {
		t.Fatal("500 → očakávam honest error")
	}
	for _, want := range []string{"500", "tempo tags"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
	if !strings.Contains(err.Error(), strings.Repeat("t", 512)) || strings.Contains(err.Error(), strings.Repeat("t", 513)) {
		t.Fatalf("error excerpt nebol orezaný presne na 512 B: %q", err.Error())
	}

	s.respond(http.StatusOK, "not-json")
	if _, err := c.Tags(ctx, 10); err == nil {
		t.Fatal("nevalidný JSON → očakávam decode honest error")
	}
}

// TestTempoTraceMissingServiceAndBadDuration — tolerantný render: atribút
// service.name chýba (tempoAttrValue "" vetva) a neparsovateľná durácia
// (end < start) sa vynechá — span riadok ostáva (S6 coverage).
func TestTempoTraceMissingServiceAndBadDuration(t *testing.T) {
	s := newTempoStub(t)
	s.respond(http.StatusOK, `{"batches":[{"resource":{"attributes":[{"key":"other","value":{"stringValue":"x"}}]},"scopeSpans":[{"spans":[{"name":"op","spanId":"s1","startTimeUnixNano":"1000000000","endTimeUnixNano":"500000000"}]}]}]}`)
	c := NewTempoClient(s.srv.URL, nil)

	out, err := c.TraceByID(context.Background(), "aabbcc", 10)
	if err != nil {
		t.Fatalf("TraceByID error: %v", err)
	}
	if !strings.Contains(out, "op") || !strings.Contains(out, "s1") {
		t.Fatalf("span riadok chýba (name/spanId):\n%s", out)
	}
	if strings.Contains(out, "µs") || strings.Contains(out, "ms") {
		t.Fatalf("nevalidná durácia sa objavila vo výstupe:\n%s", out)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
