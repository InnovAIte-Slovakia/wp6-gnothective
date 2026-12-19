// Testy Loki klienta (requirement, krok 1.1): kanonická LogQL podľa
// §2.1 + F-101, strop riadkov (≤4 000), DTO hranica null →
// NULL (pitfall note) a Truncated príznak, ktorý spúšťa chunking.
// HTTP ide cez httptest — žiadna sieť, žiadny reálny Loki.
package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// lokiLine — minimálny platný orbit-agent riadok (parser ho zvládne bez salvage).
const lokiLine = `{"timestamp":"2026-09-02T16:01:18Z","level":"error","logger":"orbit.flows.loki_app_logs","context":{"flow":"loki_app_logs","status":"anomalies_found","findings":[]}}`

// lokiWindowTimes — absolútne časy testu (pitfall note: žiadny helper, ktorý
// by násobil minúty — volania nosia hotové time.Time).
func lokiWindowTimes(t *testing.T) (time.Time, time.Time) {
	t.Helper()
	from, err := time.Parse(time.RFC3339, "2026-09-02T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	to, err := time.Parse(time.RFC3339, "2026-09-02T01:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	return from, to
}

// lokiStub — Loki stub vráti presne tú-ktorú odpoveď a pod mutexom drží kvótiu
// posledného query_range dotazu (overenie LogQL + limitu na drôte).
type lokiStub struct {
	src *LokiSource

	mu     sync.Mutex
	lastQ  url.Values
	callsN int
}

func (s *lokiStub) query() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ
}

func (s *lokiStub) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callsN
}

func newLokiStub(t *testing.T, body string) *lokiStub {
	t.Helper()
	stub := &lokiStub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.lastQ = r.URL.Query()
		stub.callsN++
		stub.mu.Unlock()
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	stub.src = NewLokiSource(srv.URL, nil)
	return stub
}

// lokiEnvelopeWith — Loki odpoveď: jeden stream s N riadkami; stream labely
// sa dajú podať surovým JSON-om (null tolerancia).
func lokiEnvelopeWith(n int, streamLabels string) string {
	vals := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ts := int64(1725290478900000000) + int64(i)
		vals = append(vals, fmt.Sprintf(`["%d",%q]`, ts, lokiLine))
	}
	if streamLabels == "" {
		streamLabels = `{"service_name":"orbit-agent","logger":"orbit.flows.loki_app_logs"}`
	}
	return fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":%s,"values":[%s]}]}}`,
		streamLabels, strings.Join(vals, ","))
}

func TestLokiQueryCanonicalShape(t *testing.T) {
	// Presná norma §2.1 / F-101, Loki 3.x kompatibilný tvar
	// (#141): `| json` flattuje context.status → context_status label
	// (dotted za rúrkou = Loki 3.7.1 syntax error), logger sa filtruje
	// v pipeline (nie je stream label).
	want := `{service_name="orbit-agent"} | json | context_status="anomalies_found" | logger=~"orbit\\.flows\\..+"`
	if got := LokiQuery(); got != want {
		t.Errorf("LokiQuery() =\n%s\nchcelo sa\n%s", got, want)
	}
}

func TestLokiQueryWithLabelFilter(t *testing.T) {
	cases := []struct {
		name, filter, want string
	}{
		{"prazdny", "", `{service_name="orbit-agent"`},
		{"trim", "  ", `{service_name="orbit-agent"`},
		{
			"environment",
			`version="orbit-dev"`,
			`{service_name="orbit-agent", version="orbit-dev"`,
		},
		{
			// #342: filter prostredia v selektore — local-dev streamy sa do
			// dotazu vôbec nedostanú (nie post-filter v kóde).
			"environment filter",
			`deployment_environment_name="dev"`,
			`{service_name="orbit-agent", deployment_environment_name="dev"`,
		},
	}
	for _, c := range cases {
		got := LokiQueryWith(c.filter)
		if !strings.HasPrefix(got, c.want+"}") {
			t.Errorf("%s: LokiQueryWith(%q) = %q, očakávam prefix %q}", c.name, c.filter, got, c.want)
		}
		if !strings.HasSuffix(got, lokiPipeline) {
			t.Errorf("%s: rúrka + status filter musí ostať nedotknutý: %q", c.name, got)
		}
	}
}

// TestFetchWindowCanonicalQueryOnWire — kanonická LogQL ide na drôt ako
// parameter `query` a limit je LokiMaxRows (F-101 ≤4 000).
func TestFetchWindowCanonicalQueryOnWire(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(1, ""))
	from, to := lokiWindowTimes(t)

	if _, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to}); err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	q := stub.query()
	if q.Get("query") != LokiQuery() {
		t.Errorf("query na drôty = %q, chcelo sa %q", q.Get("query"), LokiQuery())
	}
	if got := q.Get("limit"); got != fmt.Sprintf("%d", LokiMaxRows) {
		t.Errorf("limit = %q, chcelo sa %d", got, LokiMaxRows)
	}
	if got := q.Get("start"); got != fmt.Sprintf("%d", from.UnixNano()) {
		t.Errorf("start = %q, chcelo sa %d", got, from.UnixNano())
	}
	if got := q.Get("end"); got != fmt.Sprintf("%d", to.UnixNano()) {
		t.Errorf("end = %q, chcelo sa %d", got, to.UnixNano())
	}
}

// TestFetchWindowCarriesEnvironmentFilterOnWire — #342: filter prostredia
// z configu ide na drôt ako súčasť LogQL selektora (WindowQuery.LabelFilter →
// LokiQueryWith → FormatQueryRange), takže Loki local-dev riadky nevyberie.
func TestFetchWindowCarriesEnvironmentFilterOnWire(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(1, ""))
	from, to := lokiWindowTimes(t)
	filter := `deployment_environment_name="dev"`

	if _, err := stub.src.FetchWindow(context.Background(),
		WindowQuery{From: from, To: to, LabelFilter: filter}); err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	got := stub.query().Get("query")
	if want := LokiQueryWith(filter); got != want {
		t.Errorf("query na drôte = %q, chcelo sa %q", got, want)
	}
	if !strings.Contains(got, filter) {
		t.Errorf("selektor neobsahuje environment filter %q: %q", filter, got)
	}
	if strings.Contains(got, "local-dev") {
		t.Errorf("selektor nesmie obsahovať local-dev: %q", got)
	}
}

// TestFetchWindowLimitClamped — limit nad strop sa MUSÍ zrátať na LokiMaxRows
// (F-101 kardinalita/queueTime), nie prejsť na Loki ako šesťmiestne číslo.
func TestFetchWindowLimitClamped(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(0, ""))
	from, to := lokiWindowTimes(t)

	if _, err := stub.src.FetchWindow(context.Background(),
		WindowQuery{From: from, To: to, Limit: 999_999}); err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if got := stub.query().Get("limit"); got != fmt.Sprintf("%d", LokiMaxRows) {
		t.Errorf("limit = %q, chcelo sa %d (strop F-101)", got, LokiMaxRows)
	}
}

// TestFetchWindowNullLabelTolerance — pitfall note na DTO hranici: JSON null
// v stream labeli nesmie zhodiť celý tick a nesmie sa šíriť ako reťazec "null".
func TestFetchWindowNullLabelTolerance(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(2, `{"service_name":"orbit-agent","logger":null,"version":null}`))
	from, to := lokiWindowTimes(t)

	res, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("null v labeli musí byť tolerantný, nie chyba: %v", err)
	}
	if res.StreamHint != "" {
		t.Errorf("StreamHint = %q, null label musí dať prázdny reťazec (nie \"null\")", res.StreamHint)
	}
	if res.Streams != 1 || res.Rows != 2 {
		t.Errorf("Streams/Rows = %d/%d, chcelo sa 1/2", res.Streams, res.Rows)
	}
}

func TestFetchWindowStreamHintFromLabel(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(1, ""))
	from, to := lokiWindowTimes(t)

	res, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if res.StreamHint != "orbit.flows.loki_app_logs" {
		t.Errorf("StreamHint = %q, chcelo sa logger label", res.StreamHint)
	}
}

// TestFetchWindowTruncatedFlag — Rows == Limit => Truncated: pull loop musí
// krájať okno (F-101), nikdy ticho pokračovať s orezanou odpoveďou.
func TestFetchWindowTruncatedFlag(t *testing.T) {
	from, to := lokiWindowTimes(t)
	cases := []struct {
		name string
		rows int
		want bool
	}{
		{"pod stropom", 1, false},
		{"presne na strop", 2, true},
	}
	for _, c := range cases {
		stub := newLokiStub(t, lokiEnvelopeWith(c.rows, ""))
		res, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to, Limit: 2})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if res.Truncated != c.want {
			t.Errorf("%s: Truncated = %v, chcelo sa %v (rows=%d limit=2)",
				c.name, res.Truncated, c.want, res.Rows)
		}
		if res.Rows != c.rows {
			t.Errorf("%s: Rows = %d, chcelo sa %d", c.name, res.Rows, c.rows)
		}
	}
}

// TestFetchWindowTimestampOverride — Loki pečiatka (ns string) má prednosť pred
// embedded timestampom: dedup kľúč je sha256(loki_ts + raw_line) (F-102).
func TestFetchWindowTimestampOverride(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(1, ""))
	from, to := lokiWindowTimes(t)

	res, err := stub.src.FetchWindow(context.Background(), WindowQuery{From: from, To: to})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if len(res.Events) != 1 {
		t.Fatalf("Events = %d, chcelo sa 1", len(res.Events))
	}
	want := time.Unix(0, 1725290478900000000).UTC()
	if !res.Events[0].Timestamp.Equal(want) {
		t.Errorf("Timestamp = %s, chcelo sa Loki %s", res.Events[0].Timestamp, want)
	}
}

// TestFetchWindowHTTPError — 5xx je prenosová chyba (loop zloguje WARN a
// pokračuje), nie panika; žiadne falošné eventy, žiadne telo v chybe.
func TestFetchWindowHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "loki down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	src := NewLokiSource(srv.URL, nil)
	from, to := lokiWindowTimes(t)

	res, err := src.FetchWindow(context.Background(), WindowQuery{From: from, To: to})
	if err == nil {
		t.Fatal("5xx musí byť chyba (žiaden silent failure)")
	}
	if res.Rows != 0 || len(res.Events) != 0 {
		t.Errorf("pri chybe žiadne eventy, dostali sme %d", res.Rows)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("chyba musí niesť HTTP stav: %v", err)
	}
}

// TestFetchDelegatesToFetchWindow — AnomalySource rozhranie ostáva funkčné
// (žiadna regresia existujúceho konzumenta).
func TestFetchDelegatesToFetchWindow(t *testing.T) {
	stub := newLokiStub(t, lokiEnvelopeWith(3, ""))
	from, to := lokiWindowTimes(t)

	events, err := stub.src.Fetch(context.Background(), from, to)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(events) != 3 {
		t.Errorf("events = %d, chcelo sa 3", len(events))
	}
	if stub.calls() != 1 {
		t.Errorf("Fetch musí poslať práve 1 dotaz, bolo %d", stub.calls())
	}
	var src AnomalySource = stub.src
	if src.Name() != "loki" {
		t.Errorf("AnomalySource.Name() = %q", src.Name())
	}
}

func TestLokiStreamLabelNullLiteral(t *testing.T) {
	// Priamy test DTO hranice: "null" bajty (nie nil) sa správajú ako NULL.
	var stream map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"a":null,"b":"hodnota","c":123}`), &stream); err != nil {
		t.Fatal(err)
	}

	if v, ok := lokiStreamLabel(stream, "a"); ok || v != "" {
		t.Errorf(`null label = (%q,%v), chcelo sa ("",false)`, v, ok)
	}
	if v, ok := lokiStreamLabel(stream, "b"); !ok || v != "hodnota" {
		t.Errorf(`reťazcový label = (%q,%v), chcelo sa ("hodnota",true)`, v, ok)
	}
	if v, ok := lokiStreamLabel(stream, "c"); ok || v != "" {
		t.Errorf(`číslo nie je reťazec → (%q,%v), chcelo sa ("",false)`, v, ok)
	}
	if v, ok := lokiStreamLabel(stream, "absentny"); ok || v != "" {
		t.Errorf(`absentný label = (%q,%v), chcelo sa ("",false)`, v, ok)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: testy LogQL selektora s environment filtrom — filter ide na drôt)
