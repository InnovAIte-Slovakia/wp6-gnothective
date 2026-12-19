package main

// D1/D2: prázdny prom_query výsledok nesie selector-scoped
// `label help:` blok (rovnaký kontrakt ako E5 pre Loki) a Loki selector help
// ťahá hodnoty SCOPED cez `match[]` (entity-relevantné, nie 50 cluster-wide
// hodnôt). Faky sú lokálne pre tento súbor — zdieľaný obsHelpServer zámerne
// ignoruje match[] (E5 testy pinujú pôvodné správanie), tu ideme scoping
// dokázať.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// promDiscoveryServer — Prom stub pre D1: prázdny query_range, metadata pre
// známe meniny a label-values, ktoré sa správajú SCOPED podľa match[] (bez
// match[] = cluster-wide zoznam). Zaznamenáva match[] a počet zásahov per label.
type promDiscoveryServer struct {
	srv *httptest.Server

	mu         sync.Mutex
	matches    map[string]string
	valueHits  map[string]int
	failValues bool
}

func newPromDiscoveryServer(t *testing.T) *promDiscoveryServer {
	t.Helper()
	s := &promDiscoveryServer{matches: make(map[string]string), valueHits: make(map[string]int)}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
		case r.URL.Path == "/api/v1/metadata":
			_, _ = w.Write([]byte(`{"status":"success","data":{` +
				`"up":[{"type":"gauge","help":"1 if the target is up","unit":""}],` +
				`"http_requests_total":[{"type":"counter","help":"total HTTP requests","unit":""}]}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/label/") && strings.HasSuffix(r.URL.Path, "/values"):
			s.serveLabelValues(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// serveLabelValues — scoped odpoveď: match[] prítomné = entity-relevantné
// hodnoty, bez match[] = cluster-wide zoznam (rozlišiteľné v testoch).
func (s *promDiscoveryServer) serveLabelValues(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/label/"), "/values")
	match := r.URL.Query().Get("match[]")
	s.mu.Lock()
	s.matches[name] = match
	s.valueHits[name]++
	fail := s.failValues
	s.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"error","error":"label values unavailable"}`))
		return
	}
	values := map[string][]string{"job": {"api"}, "instance": {"api-1:9100"}}[name]
	if match == "" {
		values = map[string][]string{"job": {"api", "web", "db"}, "instance": {"api-1:9100", "web-1:9100"}}[name]
	}
	body, _ := json.Marshal(values)
	_, _ = w.Write([]byte(`{"status":"success","data":` + string(body) + `}`))
}

func (s *promDiscoveryServer) setFailValues(v bool) {
	s.mu.Lock()
	s.failValues = v
	s.mu.Unlock()
}

func (s *promDiscoveryServer) match(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.matches[name]
}

func (s *promDiscoveryServer) hits(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.valueHits[name]
}

// d1Runner — runner s prom klientom nad fake serverom (fresh cache).
func d1Runner(s *promDiscoveryServer) *mcpToolsRunner {
	return &mcpToolsRunner{
		bridge: nilBridge(), investigationID: "inv-d1-prom",
		promObs: ingest.NewPromQueryClient(s.srv.URL, nil),
	}
}

// TestPromEmptyQueryCarriesSelectorLabelHelp — D1: prázdny prom_query so
// selektorom nesie `label help:` s hodnotami REÁLNE scoped cez match[] (vlastný
// selektor + meno metriky); metric help sa v tomto prípade neťahá (scoped blok
// ho zastupuje) a obálka ostáva citovateľná.
func TestPromEmptyQueryCarriesSelectorLabelHelp(t *testing.T) {
	s := newPromDiscoveryServer(t)
	r := d1Runner(s)
	query := `http_requests_total{job="api"}`

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	env := e5ParseEnvelope(t, out)
	if !strings.Contains(env.Text, citation.AbsencePromZeroSeriesPrefix+query) {
		t.Fatalf("obálka nemá absence vetu s echo query:\n%s", env.Text)
	}
	if !strings.Contains(env.Text, labelHelpLinePrefix+"job: 1 values, e.g. api") {
		t.Fatalf("chýba scoped label help pre job:\n%s", env.Text)
	}
	if !strings.Contains(env.Text, "metric help: http_requests_total: total HTTP requests") {
		t.Fatalf("metric help (polarita) sa nesmie zahodiť:\n%s", env.Text)
	}
	if got := s.match("job"); got != query {
		t.Fatalf("match[] = %q, chcelo sa %q", got, query)
	}
}

// TestPromSelectorHelpDeterministic — dva rovnaké behy (fresh cache) dajú
// bajtovo identický blok; pri rovnakom počte hodnôt poradie meno asc
// (instance pred job).
func TestPromSelectorHelpDeterministic(t *testing.T) {
	s := newPromDiscoveryServer(t)
	query := `up{job="api",instance="api-1:9100"}`

	first, err := d1Runner(s).Run(context.Background(), toolPromQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("prom_query (1): %v", err)
	}
	second, err := d1Runner(s).Run(context.Background(), toolPromQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("prom_query (2): %v", err)
	}
	if first != second {
		t.Fatalf("scoped help nie je deterministický:\n1: %s\n2: %s", first, second)
	}
	instanceAt := strings.Index(first, labelHelpLinePrefix+"instance: ")
	jobAt := strings.Index(first, labelHelpLinePrefix+"job: ")
	if instanceAt < 0 || jobAt < 0 {
		t.Fatalf("chýba scoped help pre instance/job:\n%s", first)
	}
	if instanceAt > jobAt {
		t.Fatalf("pri rovnakom počte hodnôt má byť poradie meno asc (instance pred job):\n%s", first)
	}
}

// TestPromSelectorHelpCachedPerSelector — keyed cache: druhý beh toho istého
// selectora nesmie refetchovať label values; iný selector = nový fetch.
func TestPromSelectorHelpCachedPerSelector(t *testing.T) {
	s := newPromDiscoveryServer(t)
	r := d1Runner(s)

	d1Run(t, r, `up{job="api"}`)
	afterFirst := s.hits("job")
	if afterFirst != 1 {
		t.Fatalf("prvý beh: job hits=%d, čakám 1", afterFirst)
	}
	d1Run(t, r, `up{job="api"}`)
	if got := s.hits("job"); got != afterFirst {
		t.Fatalf("druhý beh refetchoval label values (hits %d → %d)", afterFirst, got)
	}
	d1Run(t, r, `up{job="web"}`)
	if got := s.hits("job"); got != afterFirst+1 {
		t.Fatalf("nový selector nemal presne jeden fetch (hits %d → %d)", afterFirst, got)
	}
}

// TestPromSelectorHelpSourceDownSoftFails — down label-values zdroj: scoped
// blok sa vynechá, beh pokračuje a padá na pôvodný metric help.
func TestPromSelectorHelpSourceDownSoftFails(t *testing.T) {
	s := newPromDiscoveryServer(t)
	s.setFailValues(true)
	r := d1Runner(s)

	out, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": `up{job="api"}`})
	if err != nil {
		t.Fatalf("prom_query: %v", err)
	}
	if !citation.IsCitableEmpty([]byte(out)) {
		t.Fatalf("soft-fail nesmie rozbiť citovateľnú obálku:\n%s", out)
	}
	if strings.Contains(out, labelHelpLinePrefix) {
		t.Fatalf("down zdroj nesmie vyprodukovať label help:\n%s", out)
	}
	if !strings.Contains(out, "metric help: up: 1 if the target is up") {
		t.Fatalf("soft-fail má padnúť na pôvodný metric help:\n%s", out)
	}
}

// d1Run — jeden prom_query beh (pomocník pre cache testy).
func d1Run(t *testing.T, r *mcpToolsRunner, query string) {
	t.Helper()
	if _, err := r.Run(context.Background(), toolPromQuery, map[string]any{"query": query}); err != nil {
		t.Fatalf("prom_query(%q): %v", query, err)
	}
}

// lokiScopedServer — Loki stub pre D2: prázdny query_range; label-values vracia
// cluster-wide zoznam bez match[] a entity-relevantný subset s match[].
type lokiScopedServer struct {
	srv *httptest.Server

	mu     sync.Mutex
	match  string
	hits   int
	failed bool
}

func newLokiScopedServer(t *testing.T) *lokiScopedServer {
	t.Helper()
	s := &lokiScopedServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/loki/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
		case "/loki/api/v1/label/service_name/values":
			s.mu.Lock()
			s.match = r.URL.Query().Get("match[]")
			s.hits++
			match, failed := s.match, s.failed
			s.mu.Unlock()
			if failed {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if match == "" {
				_, _ = w.Write([]byte(`{"status":"success","data":["cluster-a","cluster-b"]}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"success","data":["lite-typo"]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *lokiScopedServer) lastMatch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.match
}

// TestLokiSelectorHelpScopedByMatch — D2: prázdny loki_query pošle vlastný
// LogQL selektor ako match[]; help nesie entity-relevantné hodnoty, nie
// cluster-wide zoznam.
func TestLokiSelectorHelpScopedByMatch(t *testing.T) {
	s := newLokiScopedServer(t)
	r := &mcpToolsRunner{
		bridge: nilBridge(), investigationID: "inv-d2-loki",
		lokiObs: ingest.NewLokiQueryClient(s.srv.URL, nil),
	}
	query := `{service_name="lite-typo"}`

	out, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": query})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	if !strings.Contains(out, labelHelpLinePrefix+"service_name: 1 values, e.g. lite-typo") {
		t.Fatalf("scoped help nemá entity-relevantnú hodnotu:\n%s", out)
	}
	if strings.Contains(out, "cluster-a") || strings.Contains(out, "cluster-b") {
		t.Fatalf("scoped help nesmie niesť cluster-wide hodnoty:\n%s", out)
	}
	if got := s.lastMatch(); got != query {
		t.Fatalf("match[] = %q, chcelo sa %q", got, query)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
