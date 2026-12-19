// Testy raw observability query klientov (requirement S1): Loki + Prom
// query_range clients. HTTP ide cez httptest — žiadna sieť, žiadny reálny
// Loki/Prometheus. Klient používa len httptest servery (žiadne live endpointy).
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
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// obsLokiServer — Loki stub: capture poslednej query (params + path) a
// nastaviteľná odpoveď (kód + telo). Všetky prístupy cez mutex (race-clean).
type obsLokiServer struct {
	srv *httptest.Server

	mu      sync.Mutex
	lastQ   url.Values
	lastPtr string
	// lastEsc — r.URL.EscapedPath() (na overenie PathEscape mena labelu).
	lastEsc string
	code    int
	body    string
}

func newObsLokiServer(t *testing.T) *obsLokiServer {
	t.Helper()
	s := &obsLokiServer{code: http.StatusOK}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastQ = r.URL.Query()
		s.lastPtr = r.URL.Path
		s.lastEsc = r.URL.EscapedPath()
		code, body := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *obsLokiServer) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *obsLokiServer) query() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ
}

func (s *obsLokiServer) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPtr
}

func (s *obsLokiServer) escapedPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEsc
}

// promMatrix — Prom /api/v1/query_range matrix odpoveď: jedna séria s N
// vzorkami (krok 60 s od 1725290478), label set {__name__, job}.
func promMatrix(n int) string {
	vals := make([]string, 0, n)
	const base = int64(1725290478)
	for i := 0; i < n; i++ {
		ts := base + int64(i)*60
		vals = append(vals, fmt.Sprintf(`[%d,"%d.%d"]`, ts, i, i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"http_requests_total","job":"api"},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

// --- Loki -----------------------------------------------------------------

func TestLokiQueryRangeURLShape(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, lokiEnvelopeWith(1, ""))
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	if _, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 100); err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	q := srv.query()
	if q.Get("query") != LokiQuery() {
		t.Errorf("query = %q, chcelo sa %q", q.Get("query"), LokiQuery())
	}
	if got := q.Get("start"); got != fmt.Sprintf("%d", from.UnixNano()) {
		t.Errorf("start = %q, chcelo sa %d", got, from.UnixNano())
	}
	if got := q.Get("end"); got != fmt.Sprintf("%d", to.UnixNano()) {
		t.Errorf("end = %q, chcelo sa %d", got, to.UnixNano())
	}
	if got := q.Get("limit"); got != "100" {
		t.Errorf("limit = %q, chcelo sa 100", got)
	}
	if srv.path() != "/loki/api/v1/query_range" {
		t.Errorf("path = %q, chcelo sa /loki/api/v1/query_range", srv.path())
	}
}

func TestLokiQueryRangeDefaultLimit(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, lokiEnvelopeWith(0, ""))
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	if _, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 0); err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if got := srv.query().Get("limit"); got != fmt.Sprintf("%d", obsQueryDefaultLimit) {
		t.Errorf("limit = %q, chcelo sa default %d", got, obsQueryDefaultLimit)
	}
}

func TestLokiQueryRangeOutputBounding(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, lokiEnvelopeWith(5, "")) // 5 riadkov
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 2)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	// 1 hlavička o orezaní + 1 JSON príznak (D3) + 2 dátové riadky.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("riadkov = %d, chcelo sa 4 (hlavička + príznak + 2 dáta):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "zobrazených posledných 2 z 5 riadkov, 3 najstarších orezaných") {
		t.Errorf("hlavička o orezaní musí niesť \"zobrazených posledných 2 z 5 riadkov, 3 najstarších orezaných\":\n%s", out)
	}
	if !strings.HasPrefix(lines[1], textutil.TruncationFlagLinePrefix) {
		t.Errorf("bounded vetva musí mať JSON príznak orezania:\n%s", out)
	}
	if !strings.Contains(lines[2], obsSep) {
		t.Errorf("dátový riadok musí byť \"ts %s line\": %q", obsSep, lines[2])
	}
}

func TestLokiQueryRangeNoTruncationNoteUnderLimit(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, lokiEnvelopeWith(2, "")) // 2 riadky
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 10)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if strings.Contains(out, "zobrazených") {
		t.Errorf("pod limitom žiadna poznámka o orezaní:\n%s", out)
	}
	// Bounded vetva emituje JSON príznak VŽDY (D3/R2) — pri
	// kompletnom renderi truncated=false; hlavička sa neemituje.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Errorf("riadkov = %d, chcelo sa 3 (príznak + 2 dáta)", len(lines))
	}
	if !strings.Contains(lines[0], `"truncated": false`) {
		t.Errorf("kompletný bounded render musí niesť truncated=false:\n%s", out)
	}
}

// TestLokiQueryRangeLineTruncation — per-riadkový "…[skrátené]" marker patrí
// LEN bounded vetve (kladný limit); dôkaz pri zbere (limit 0) riadok neorezáva
// (D2) — kontrast pinuje TestLokiQueryRangeStoredRenderKeepsLongLine.
func TestLokiQueryRangeLineTruncation(t *testing.T) {
	longLine := `{"timestamp":"2026-09-02T16:01:18Z","message":"` + strings.Repeat("x", 2000) + `"}`
	body := fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{},"values":[["1725290478900000000",%q]]}]}}`, longLine)
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, body)
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 10)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if !strings.Contains(out, "…[skrátené]") {
		t.Errorf("bounded vetva musí orezaný riadok označiť príznakom:\n%s", out)
	}
	// Žiadny dátový riadok nesmie presiahnuť ~512 + dĺžka príznaku.
	for _, ln := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.Contains(ln, obsSep) && len([]rune(ln)) > obsQueryMaxLineBytes+32 {
			t.Errorf("riadok príliš dlhý (%d rune): %q", len([]rune(ln)), ln)
		}
	}
}

// TestLokiQueryRangeStoredRenderFull — D2: ukladaný dôkaz (limit 0
// handler posiela 0) nesie VŠETKY riadky, ktoré fetch vrátil — aj tie nad
// bývalým stropom (default 100) — a žiadny marker orezania (hlavička, JSON
// príznak, "…[skrátené]").
func TestLokiQueryRangeStoredRenderFull(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, lokiEnvelopeTail(150))
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 0)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 150 {
		t.Fatalf("riadkov = %d, chcelo sa 150 (plný dôkaz):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "L00") || !strings.Contains(lines[149], "L149") {
		t.Errorf("plný dôkaz musí obsahovať prvý aj posledný riadok: %q .. %q", lines[0], lines[149])
	}
	assertNoStoredTruncationMarkers(t, out)
}

// TestLokiQueryRangeStoredRenderKeepsLongLine — D2: 512 B strop
// riadku platí len v bounded vetve; dôkaz pri zbere nesie plný riadok (žiadny
// "…[skrátené]").
func TestLokiQueryRangeStoredRenderKeepsLongLine(t *testing.T) {
	longBody := strings.Repeat("x", 2000)
	longLine := `{"timestamp":"2026-09-02T16:01:18Z","message":"` + longBody + `"}`
	body := fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{},"values":[["1725290478900000000",%q]]}]}}`, longLine)
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, body)
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 0)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if !strings.Contains(out, longBody) {
		t.Fatalf("plný riadok sa v dôkaze nestratil? (chýba 2000-znakové telo):\n%s", out)
	}
	assertNoStoredTruncationMarkers(t, out)
}

// assertNoStoredTruncationMarkers — uložený dôkaz (D2) nesie žiadny
// marker orezania: žiadna review finding tail-keep hlavička, žiadny JSON príznak a
// žiadny "…[skrátené]" per-riadkový marker.
func assertNoStoredTruncationMarkers(t *testing.T, out string) {
	t.Helper()
	for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix, "…[skrátené]"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("uložený dôkaz obsahuje marker orezania %q:\n%s", forbidden, out)
		}
	}
}

func TestLokiQueryRangeHTTPError(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusServiceUnavailable, "loki down")
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	_, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 100)
	if err == nil {
		t.Fatal("503 musí byť chyba (žiaden silent failure)")
	}
	if !strings.Contains(err.Error(), "ingest: loki query") {
		t.Errorf("chyba musí byť wrapped \"ingest: loki query\": %v", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("chyba musí niesť HTTP stav: %v", err)
	}
}

func TestLokiQueryRangeSuccessFalse(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"failed","data":{}}`)
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	_, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 100)
	if err == nil {
		t.Fatal("status != success musí byť chyba")
	}
	if !strings.Contains(err.Error(), "status") {
		t.Errorf("chyba musí niesť status: %v", err)
	}
}

// --- Loki labels discovery (requirement) ------------------------------

// TestLokiLabelsSuccessPayload — Labels číta /loki/api/v1/labels a vracia
// názvy labelov (discovery vstup pre datasource prompt context, AK-1).
func TestLokiLabelsSuccessPayload(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":["job","namespace","service_name"]}`)
	c := NewLokiQueryClient(srv.srv.URL, nil)

	got, err := c.Labels(context.Background())
	if err != nil {
		t.Fatalf("Labels: %v", err)
	}
	if srv.path() != "/loki/api/v1/labels" {
		t.Errorf("path = %q, chcelo sa /loki/api/v1/labels", srv.path())
	}
	if strings.Join(got, ",") != "job,namespace,service_name" {
		t.Errorf("Labels = %v, chcelo sa [job namespace service_name]", got)
	}
}

// TestLokiLabelsNullAndAbsentTolerance — pitfall note na DTO hranici: null
// data, absent data aj null/ne-reťazcové/prázdne prvky nesmú zhodiť decode;
// prázdna množina = prázdny výsledok (degradáciu rieši volajúci, nie chyba).
func TestLokiLabelsNullAndAbsentTolerance(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // očakávaný join výsledku
	}{
		{"null data", `{"status":"success","data":null}`, ""},
		{"absent data", `{"status":"success"}`, ""},
		{"empty array", `{"status":"success","data":[]}`, ""},
		{"null element", `{"status":"success","data":["a",null,"b"]}`, "a,b"},
		{"non-string element", `{"status":"success","data":["a",123,"b"]}`, "a,b"},
		{"empty element", `{"status":"success","data":["a","","b"]}`, "a,b"},
	}
	for _, tc := range cases {
		srv := newObsLokiServer(t)
		srv.respond(http.StatusOK, tc.body)
		c := NewLokiQueryClient(srv.srv.URL, nil)

		got, err := c.Labels(context.Background())
		if err != nil {
			t.Fatalf("%s: musí byť tolerantné, nie chyba: %v", tc.name, err)
		}
		if strings.Join(got, ",") != tc.want {
			t.Errorf("%s: Labels = %v, chcelo sa %q", tc.name, got, tc.want)
		}
	}
}

// TestLokiLabelsHTTPError — 5xx je prenosová chyba (volajúci ju mapuje na
// soft-fail ""), wrapped "ingest: loki labels".
func TestLokiLabelsHTTPError(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusServiceUnavailable, "loki down")
	c := NewLokiQueryClient(srv.srv.URL, nil)

	_, err := c.Labels(context.Background())
	if err == nil {
		t.Fatal("503 musí byť chyba (žiaden silent failure)")
	}
	if !strings.Contains(err.Error(), "ingest: loki labels") {
		t.Errorf("chyba musí byť wrapped \"ingest: loki labels\": %v", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("chyba musí niesť HTTP stav: %v", err)
	}
}

// TestLokiLabelsMalformedJSON — urezané/nevalidné JSON telo = decode chyba.
func TestLokiLabelsMalformedJSON(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":`)
	c := NewLokiQueryClient(srv.srv.URL, nil)

	_, err := c.Labels(context.Background())
	if err == nil {
		t.Fatal("nevalidné JSON musí byť chyba")
	}
	if !strings.Contains(err.Error(), "decode") {
		t.Errorf("chyba musí niesť decode: %v", err)
	}
}

// TestLokiLabelsStatusFalse — status != success musí byť chyba (rovnaká
// obálková kultúra ako query_range).
func TestLokiLabelsStatusFalse(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"failed","data":[]}`)
	c := NewLokiQueryClient(srv.srv.URL, nil)

	_, err := c.Labels(context.Background())
	if err == nil {
		t.Fatal("status != success musí byť chyba")
	}
	if !strings.Contains(err.Error(), "status") {
		t.Errorf("chyba musí niesť status: %v", err)
	}
}

// TestLokiLabelValuesSuccessPayload — LabelValues číta
// loki/api/v1/label/<name>/values (requirement inventár service_name/namespace).
func TestLokiLabelValuesSuccessPayload(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":["argocd-server","fluentd","gitaly"]}`)
	c := NewLokiQueryClient(srv.srv.URL, nil)

	got, err := c.LabelValues(context.Background(), "service_name", "", 0)
	if err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if srv.path() != "/loki/api/v1/label/service_name/values" {
		t.Errorf("path = %q, chcelo sa /loki/api/v1/label/service_name/values", srv.path())
	}
	if strings.Join(got, ",") != "argocd-server,fluentd,gitaly" {
		t.Errorf("LabelValues = %v", got)
	}
}

// TestLokiLabelValuesNameEscapedInPath — meno s "/" MUSÍ ísť do cesty escaped
// (PathEscape), inak by rozdelilo segmenty cesty a Loki by dostal iný endpoint.
func TestLokiLabelValuesNameEscapedInPath(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":[]}`)
	c := NewLokiQueryClient(srv.srv.URL, nil)

	if _, err := c.LabelValues(context.Background(), "weird/name", "", 0); err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if got := srv.escapedPath(); got != "/loki/api/v1/label/weird%2Fname/values" {
		t.Errorf("escaped path = %q, chcelo sa .../weird%%2Fname/values", got)
	}
}

// TestLokiLabelValuesLimitParam — P-1: bounded `limit` support.
// limit > 0 → `?limit=N` (server-side strop počtu hodnôt, invariant "no large
// value sets without limit"); limit <= 0 → parameter sa NEposiela (pôvodné
// správanie volajúcich bez zmeny).
func TestLokiLabelValuesLimitParam(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		want  string
	}{
		{"limit 3 → ?limit=3", 3, "3"},
		{"limit 0 → bez parametra", 0, ""},
		{"záporný limit → bez parametra", -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newObsLokiServer(t)
			srv.respond(http.StatusOK, `{"status":"success","data":["info"]}`)
			c := NewLokiQueryClient(srv.srv.URL, nil)

			if _, err := c.LabelValues(context.Background(), "level", "", tc.limit); err != nil {
				t.Fatalf("LabelValues: %v", err)
			}
			if got := srv.query().Get("limit"); got != tc.want {
				t.Fatalf("limit = %q, chcelo sa %q", got, tc.want)
			}
			if srv.path() != "/loki/api/v1/label/level/values" {
				t.Fatalf("path = %q", srv.path())
			}
		})
	}
}

// --- Prom -----------------------------------------------------------------

func TestPromQueryRangeURLShape(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, promMatrix(1))
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	if _, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 100); err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	q := srv.query()
	if q.Get("query") != `http_requests_total` {
		t.Errorf("query = %q", q.Get("query"))
	}
	if got := q.Get("start"); got != fmt.Sprintf("%d", from.Unix()) {
		t.Errorf("start = %q, chcelo sa %d (unix sekundy)", got, from.Unix())
	}
	if got := q.Get("end"); got != fmt.Sprintf("%d", to.Unix()) {
		t.Errorf("end = %q, chcelo sa %d (unix sekundy)", got, to.Unix())
	}
	if got := q.Get("step"); got != "60s" {
		t.Errorf("step = %q, chcelo sa 60s (pevný krok)", got)
	}
	// Prom query_range nemá limit parameter → orezáva sa client-side.
	if q.Has("limit") {
		t.Errorf("Prom query_range nesmie mať limit parameter: %v", q)
	}
	if srv.path() != "/api/v1/query_range" {
		t.Errorf("path = %q, chcelo sa /api/v1/query_range", srv.path())
	}
}

func TestPromQueryRangeOutput(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, promMatrix(2))
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 100)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if !strings.Contains(out, "0.0") || !strings.Contains(out, "1.1") {
		t.Errorf("hodnoty sa musia objaviť: %s", out)
	}
	if !strings.Contains(out, "__name__=http_requests_total") || !strings.Contains(out, "job=api") {
		t.Errorf("labely sa musia objaviť: %s", out)
	}
	// tvar "ts | hodnota | labely"
	if !strings.Contains(out, obsSep) {
		t.Errorf("výstup musí byť stĺpcový (ts %s hodnota %s labely): %s", obsSep, obsSep, out)
	}
}

func TestPromQueryRangeOutputBounding(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, promMatrix(5))
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 2)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("riadkov = %d, chcelo sa 4 (hlavička + príznak + 2 dáta):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "zobrazených posledných 2 z 5 riadkov, 3 najstarších orezaných") {
		t.Errorf("hlavička o orezaní musí niesť \"zobrazených posledných 2 z 5 riadkov, 3 najstarších orezaných\":\n%s", out)
	}
	if !strings.HasPrefix(lines[1], textutil.TruncationFlagLinePrefix) {
		t.Errorf("bounded vetva musí mať JSON príznak orezania:\n%s", out)
	}
}

// TestPromQueryRangeStoredRenderFull — D2: ukladaný dôkaz (limit 0
// handler posiela 0) nesie VŠETKY vzorky, ktoré fetch vrátil — aj tie nad
// bývalým stropom (default 100) — a žiadny marker orezania.
func TestPromQueryRangeStoredRenderFull(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, promMatrix(150))
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 0)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 150 {
		t.Fatalf("riadkov = %d, chcelo sa 150 (plný dôkaz):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], " | 0.0 | ") || !strings.Contains(lines[149], " | 149.149 | ") {
		t.Errorf("plný dôkaz musí obsahovať prvú aj poslednú vzorku: %q .. %q", lines[0], lines[149])
	}
	assertNoStoredTruncationMarkers(t, out)
}

// TestPromQueryRangeStoredRenderKeepsLongLabels — D2: 512 B strop
// riadku platí len v bounded vetve; uložený dôkaz nesie plný label set.
func TestPromQueryRangeStoredRenderKeepsLongLabels(t *testing.T) {
	longLabel := strings.Repeat("v", 2000)
	body := fmt.Sprintf(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"http_requests_total","job":%q},"values":[[1725290478,"1"]]}]}}`, longLabel)
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, body)
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 0)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if !strings.Contains(out, "job="+longLabel) {
		t.Fatalf("plný label set sa v dôkaze nestratil? (chýba 2000-znaková hodnota):\n%s", out)
	}
	assertNoStoredTruncationMarkers(t, out)
}

func TestPromQueryRangeDefaultLimitNoTruncation(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, promMatrix(3))
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 0)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if strings.Contains(out, "zobrazených") {
		t.Errorf("3 < default(100) → žiadna poznámka o orezaní:\n%s", out)
	}
	if len(strings.Split(strings.TrimRight(out, "\n"), "\n")) != 3 {
		t.Errorf("musia sa zobraziť všetky 3 riadky:\n%s", out)
	}
}

func TestPromQueryRangeHTTPError(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusBadGateway, "prom down")
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	_, err := c.QueryRange(context.Background(), `up`, from, to, 100)
	if err == nil {
		t.Fatal("502 musí byť chyba")
	}
	if !strings.Contains(err.Error(), "ingest: prom query") {
		t.Errorf("chyba musí byť wrapped \"ingest: prom query\": %v", err)
	}
	if !strings.Contains(err.Error(), "502") {
		t.Errorf("chyba musí niesť HTTP stav: %v", err)
	}
}

func TestPromQueryRangeSuccessFalse(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, `{"status":"error","errorType":"bad_data","error":"x"}`)
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	_, err := c.QueryRange(context.Background(), `up`, from, to, 100)
	if err == nil {
		t.Fatal("status != success musí byť chyba")
	}
	if !strings.Contains(err.Error(), "status") {
		t.Errorf("chyba musí niesť status: %v", err)
	}
}

// --- shared helpers -------------------------------------------------------

// obsPromServer — Prom stub (rovnaký princíp ako obsLokiServer).
type obsPromServer struct {
	srv *httptest.Server

	mu      sync.Mutex
	lastQ   url.Values
	lastPtr string
	code    int
	body    string
}

func newObsPromServer(t *testing.T) *obsPromServer {
	t.Helper()
	s := &obsPromServer{code: http.StatusOK}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastQ = r.URL.Query()
		s.lastPtr = r.URL.Path
		code, body := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *obsPromServer) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *obsPromServer) query() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ
}

func (s *obsPromServer) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPtr
}

// --- unit: formátovacie pomôcky ------------------------------------------

func TestObsTruncateLineRuneBoundary(t *testing.T) {
	// 4-byte emoji na hranici rezu → nesmie rozseknúť UTF-8, musí ustúpiť.
	twoEmoji := "😀😀" // 8 bajtov
	got := obsTruncateLine(twoEmoji, 5)
	if !strings.HasSuffix(got, "…[skrátené]") {
		t.Errorf("orezanie musí pridať príznak: %q", got)
	}
	if !utf8.ValidString(got) {
		t.Errorf("orezaný riadok musí byť validný UTF-8: %q", got)
	}
	// Prvý emoji (4 bajty) sa zmestí do 5, druhý nie → rez pred druhý znak.
	if got != "😀…[skrátené]" {
		t.Errorf("rez na rune hranici = %q, chcelo sa \"😀…[skrátené]\"", got)
	}
	// Kratší vstup → bez zmeny.
	if s := "krátky"; obsTruncateLine(s, 512) != s {
		t.Errorf("kratší vstup sa nesmie meniť: %q", obsTruncateLine(s, 512))
	}
}

func TestObsRenderBoundedEmpty(t *testing.T) {
	if got := obsRenderBounded(nil, 10); got != "" {
		t.Errorf("prázdny zoznam → \"\", dostali sme %q", got)
	}
}

// --- tail-keep  ----------------------------------------------
//
// Forenzný nález bd93633d: time-series evidencia je chronologická, najčerstejšie
// vzorky sú na konci; head-keep ich ticho zahadzoval. Tieto testy pripínajú
// tail-keep smer pre OBE render cesty (Loki aj Prom) + hlavičku.

// lokiEnvelopeTail — diferenciovaná Loki obálka: n riadkov "L%02d" (na rozdiel
// od lokiEnvelopeWith, ktorý používa stále rovnaký lokiLine). Umožňuje overiť,
// KTORÉ indexy prežili orezanie.
func lokiEnvelopeTail(n int) string {
	vals := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ts := int64(1725290478900000000) + int64(i)
		vals = append(vals, fmt.Sprintf(`["%d","L%02d"]`, ts, i))
	}
	return fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{},"values":[%s]}]}}`,
		strings.Join(vals, ","))
}

func TestObsRenderBoundedKeepsLastLines(t *testing.T) {
	// 93 riadkov / limit 30 → POSLEDNÝCH 30 (L63..L92), hlavička pomenúva smer,
	// za ňou JSON príznak orezania (D3).
	lines := make([]string, 0, 93)
	for i := 0; i < 93; i++ {
		lines = append(lines, fmt.Sprintf("L%02d", i))
	}
	out := obsRenderBounded(lines, 30)
	got := strings.Split(out, "\n")
	if len(got) != 32 { // hlavička + príznak + 30 dátových
		t.Fatalf("riadkov = %d, chcelo sa 32 (hlavička + príznak + 30):\n%s", len(got), out)
	}
	if !strings.Contains(got[0], "zobrazených posledných 30 z 93 riadkov, 63 najstarších orezaných") {
		t.Errorf("hlavička = %q, chcelo sa smer \"posledných 30 z 93 … 63 najstarších orezaných\"", got[0])
	}
	if !strings.HasPrefix(got[1], textutil.TruncationFlagLinePrefix) {
		t.Errorf("príznak orezania chýba hneď za hlavičkou: %q", got[1])
	}
	if got[2] != "L63" || got[31] != "L92" {
		t.Errorf("musia prežiť POSLEDNÉ riadky L63..L92, dostali sme %q..%q", got[2], got[31])
	}
	for _, ln := range got[2:] {
		if ln == "L00" || ln == "L29" {
			t.Errorf("najstaršie riadky (L00..L29) sa nesmú objaviť: %q", ln)
		}
	}
}

// TestObsRenderBoundedBoundedBranchExactBytes — AK-2 (D3): bounded
// vetva má PRESNÉ bajty — zmrazená review finding hlavička prvý riadok (detekcia
// TailKeepTruncated), JSON príznak druhý (truncated/total/shown/omitted_hint),
// potom POSLEDNÝCH limit riadkov. Pin je verbatim (žiadny "…(+N)").
func TestObsRenderBoundedBoundedBranchExactBytes(t *testing.T) {
	out := obsRenderBounded([]string{"L00", "L01", "L02"}, 1)
	want := "[limit: zobrazených posledných 1 z 3 riadkov, 2 najstarších orezaných]\n" +
		`{"truncated": true, "total": 3, "shown": 1, "omitted_hint": "2 lines not shown; refine the query or fetch full payload"}` + "\n" +
		"L02"
	if out != want {
		t.Fatalf("bounded bajty = %q\nchcelo sa %q", out, want)
	}
	if !textutil.TailKeepTruncated(out) {
		t.Fatal("hlavička musí byť prvý riadok (TailKeepTruncated)")
	}
}

func TestObsRenderBoundedUnderLimitNoNote(t *testing.T) {
	lines := []string{"a", "b", "c"}
	out := obsRenderBounded(lines, 10)
	if strings.Contains(out, "[limit:") {
		t.Errorf("pod limitom žiadna hlavička:\n%s", out)
	}
	got := strings.Split(out, "\n")
	// Kompletný bounded render: príznak truncated=false + všetky riadky v poradí.
	if len(got) != 4 || got[1] != "a" || got[3] != "c" {
		t.Errorf("príznak + všetky riadky v poradí, dostali sme %q", got)
	}
	if !strings.Contains(got[0], `"truncated": false`) {
		t.Errorf("kompletný render musí niesť truncated=false: %q", got[0])
	}
}

func TestLokiQueryRangeTailKeepLastN(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, lokiEnvelopeTail(93))
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 30)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 32 {
		t.Fatalf("riadkov = %d, chcelo sa 32 (hlavička + príznak + 30):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "zobrazených posledných 30 z 93 riadkov, 63 najstarších orezaných") {
		t.Errorf("hlavička Loki cesty = %q", lines[0])
	}
	if !strings.Contains(lines[1], `"total": 93`) || !strings.Contains(lines[1], `"shown": 30`) {
		t.Errorf("JSON príznak Loki cesty = %q", lines[1])
	}
	if !strings.Contains(lines[2], "L63") || !strings.Contains(lines[len(lines)-1], "L92") {
		t.Errorf("Loki cesta musí držať posledných L63..L92:\n%s", out)
	}
}

func TestPromQueryRangeTailKeepLastN(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, promMatrix(93))
	c := NewPromQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), `http_requests_total`, from, to, 30)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 32 {
		t.Fatalf("riadkov = %d, chcelo sa 32 (hlavička + príznak + 30):\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "zobrazených posledných 30 z 93 riadkov, 63 najstarších orezaných") {
		t.Errorf("hlavička Prom cesty = %q", lines[0])
	}
	if !strings.Contains(lines[1], `"total": 93`) || !strings.Contains(lines[1], `"shown": 30`) {
		t.Errorf("JSON príznak Prom cesty = %q", lines[1])
	}
	// promMatrix(i) → hodnota "i.i"; posledná vzorka = 92.92, najstaršie (0.0) nesmie prejsť.
	if !strings.Contains(lines[2], "63.63") || !strings.Contains(lines[len(lines)-1], "92.92") {
		t.Errorf("Prom cesta musí držať posledných vzoriek 63.63..92.92:\n%s", out)
	}
	if strings.Contains(lines[2], " | 0.0 |") {
		t.Errorf("najstaršia vzorka 0.0 sa nesmie objaviť:\n%s", out)
	}
}

func TestObsRenderBoundedTailKeepLineTruncationApplied(t *testing.T) {
	// Per-riadkový "…[skrátené]" marker patrí LEN bounded vetve (D2)
	// obsTruncateLines sa aplikuje na riadky pred tail-keep selekciou, takže
	// najstarší (krátky) riadok sa stratí selekciou a držaný dlhý riadok nesie
	// explicitný marker. Cez REÁLNU Loki cestu (limit > 0) overíme oboje.
	short := `{"message":"starý krátky"}`
	long := `{"message":"` + strings.Repeat("x", 2000) + `"}`
	body := fmt.Sprintf(`{"status":"success","data":{"result":[{"stream":{},"values":[["1725290478900000000",%q],["1725290478900000001",%q]]}]}}`, short, long)
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, body)
	c := NewLokiQueryClient(srv.srv.URL, nil)
	from, to := lokiWindowTimes(t)

	out, err := c.QueryRange(context.Background(), LokiQuery(), from, to, 1)
	if err != nil {
		t.Fatalf("QueryRange: %v", err)
	}
	if strings.Contains(out, "starý") {
		t.Errorf("najstarší (krátky) riadok sa nesmie objaviť:\n%s", out)
	}
	if !strings.Contains(out, "…[skrátené]") {
		t.Errorf("per-riadkové orezanie musí ostať aplikované na vybraný riadok:\n%s", out)
	}
	if !strings.Contains(out, "zobrazených posledných 1 z 2 riadkov, 1 najstarších orezaných") {
		t.Errorf("hlavička = %q", out)
	}
	if !strings.Contains(out, textutil.TruncationFlagLinePrefix) {
		t.Errorf("bounded vetva musí niesť JSON príznak orezania:\n%s", out)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
