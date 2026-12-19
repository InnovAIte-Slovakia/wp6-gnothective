package main

// AK-P1a..f (P-1 residual item 4, owner decision note 7980)
// loki_query výsledok nesie `label help:` blok, tempo_search `tag help:` blok.
// Zdroj pravdy = API (fake Loki/Tempo httptest servery nižšie), NIE hardcoded
// zoznamy — testy preto mená/hodnoty čítajú z mocku a sémantické vety overujú
// len pre známe mená. Query stringy sú z frozen fixture 70f5bcb8 (READ-ONLY,
// SHA-pinned — pitfall note; používame výhradne stringy, súbor sa nemení)
// ev[10] `{app="demo-pp"}` (loki) a TraceQL ekvivalent pre tempo.
//
// AK-P1a label help s ≥1 reálnym labelom + hodnotou; AK-P1b tag help s ≥1
// reálnym tagom; AK-P1c help zdroj down → blok chýba, beh OK; AK-P1d
// determinizmus (2× identický výstup); AK-P1e prázdny výsledok ≠ chýbajúce
// dáta — citovateľná obálka nesie help (verifier vidí, čo labely znamenajú);
// AK-P1f bounded ≤600 B + cache TTL (druhý call nefetchuje) + žiadne secrets.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// akP1FixtureLokiQuery — loki query z fixture 70f5bcb8 (ev[10]).
const akP1FixtureLokiQuery = `{app="demo-pp"}`

// akP1FixtureTempoQuery — TraceQL ekvivalent tej istej investigácie (fixture
// tempo evidenciu nemá; tvar je live TraceQL resource selektor).
const akP1FixtureTempoQuery = `{ resource.service.name = "demo-pp" }`

// obsHelpLokiValues — hodnoty labelov, ktoré fake Loki vracia (zdroj pravdy
// pre AK-P1a: test ich NEhardcoduje do očakávaní bloku, len overuje výskyt).
var obsHelpLokiValues = map[string][]string{
	"level":        {"info", "warn", "error", "debug"},
	"namespace":    {"default", "kube-system", "observability"},
	"service_name": {"api-gateway", "checkout", "storefront"},
	"pod":          {"pod-1", "pod-2", "pod-3", "pod-4"},
	"app":          {"frontend", "backend"},
	"zz_no_values": {},
}

// obsHelpTempoValues — hodnoty tagov, ktoré fake Tempo vracia.
var obsHelpTempoValues = map[string][]string{
	"service.name":     {"go-worker", "api-gateway", "checkout"},
	"http.status_code": {"200", "500", "404"},
	"name":             {"GET /chat", "POST /v1/chat/completions"},
}

// akP1ManyValues — veľká množina hodnôt (bounded test: blok nesmie narásť nad
// strop ani pri kardinalite 200).
func akP1ManyValues() []string {
	out := make([]string, 0, 200)
	for i := 1; i <= 200; i++ {
		out = append(out, fmt.Sprintf("value-%04d", i))
	}
	return out
}

// obsHelpServer — jeden fake server pre Loki aj Tempo: query/search cesty
// (hlavný tool výsledok), help cesty (labels/tags/values) + počítadlo zásahov
// per cesta a vypínač help zdrojov (AK-P1c). Mutex: race-clean pod -race.
type obsHelpServer struct {
	srv *httptest.Server

	mu      sync.Mutex
	hits    map[string]int
	helpOff bool
	empty   bool
}

func newObsHelpServer(t *testing.T) *obsHelpServer {
	t.Helper()
	s := &obsHelpServer{hits: make(map[string]int)}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		helpOff, empty := s.helpOff, s.empty
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if helpOff && obsHelpSourcePath(r.URL.Path) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"error","error":"help source unavailable"}`))
			return
		}
		body, ok := obsHelpResponseBody(r.URL.Path, r.URL.Query().Get("limit"), empty)
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *obsHelpServer) setHelpOff(v bool) {
	s.mu.Lock()
	s.helpOff = v
	s.mu.Unlock()
}

func (s *obsHelpServer) setEmpty(v bool) {
	s.mu.Lock()
	s.empty = v
	s.mu.Unlock()
}

func (s *obsHelpServer) hitCount(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

// helpSourceHits — súčet zásahov help zdrojov (labels/tags/values) — AK-P1f
// cache test porovnáva tento súčet pred/po druhom calle.
func (s *obsHelpServer) helpSourceHits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for path, n := range s.hits {
		if obsHelpSourcePath(path) {
			total += n
		}
	}
	return total
}

// obsHelpSourcePath — cesty help zdrojov (labels/tags/values); query/search
// cesty nie sú "zdroj helpu".
func obsHelpSourcePath(path string) bool {
	switch {
	case path == "/loki/api/v1/labels":
		return true
	case strings.HasPrefix(path, "/loki/api/v1/label/"):
		return true
	case path == "/api/v2/search/tags", path == "/api/search/tags":
		return true
	case strings.HasPrefix(path, "/api/v2/search/tag/"), strings.HasPrefix(path, "/api/search/tag/"):
		return true
	}
	return false
}

// obsHelpResponseBody — telo odpovede fake servera podľa cesty.
func obsHelpResponseBody(path, limitQ string, empty bool) (string, bool) {
	switch {
	case path == "/loki/api/v1/query_range":
		if empty {
			return `{"status":"success","data":{"result":[]}}`, true
		}
		return `{"status":"success","data":{"result":[{"stream":{"app":"demo-pp"},"values":[["1791920654000000000","log line alpha"]]}]}}`, true
	case path == "/loki/api/v1/labels":
		return `{"status":"success","data":["app","level","namespace","pod","service_name","zz_no_values","many_values"]}`, true
	case strings.HasPrefix(path, "/loki/api/v1/label/"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/loki/api/v1/label/"), "/values")
		values, ok := obsHelpLokiValues[name]
		if !ok {
			if name == "many_values" {
				values = akP1ManyValues()
			} else {
				return "", false
			}
		}
		return `{"status":"success","data":` + obsHelpJSONList(obsHelpApplyLimit(values, limitQ)) + `}`, true
	case path == "/api/search":
		if empty {
			return `{"traces":[],"metrics":{}}`, true
		}
		return `{"traces":[{"traceID":"aaa","rootServiceName":"demo-pp","rootTraceName":"/chat","startTimeUnixNano":"1791920654000000000","durationMs":12}],"metrics":{}}`, true
	case path == "/api/v2/search/tags":
		return `{"scopes":[{"name":"resource","tags":["service.name","http.status_code"]},{"name":"span","tags":["custom.tag"]},{"name":"intrinsic","tags":["name"]}],"metrics":{}}`, true
	case strings.HasPrefix(path, "/api/v2/search/tag/"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/api/v2/search/tag/"), "/values")
		values, ok := obsHelpTempoValues[name]
		if !ok {
			if name == "custom.tag" {
				values = akP1ManyValues()
			} else {
				return "", false
			}
		}
		return obsHelpTempoValuesJSON(obsHelpApplyLimit(values, limitQ)), true
	}
	return "", false
}

// obsHelpJSONList — []string → JSON pole (Loki data tvar).
func obsHelpJSONList(values []string) string {
	b, err := json.Marshal(values)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// obsHelpTempoValuesJSON — []string → Tempo v2 typed tagValues tvar.
func obsHelpTempoValuesJSON(values []string) string {
	items := make([]map[string]string, 0, len(values))
	for _, v := range values {
		items = append(items, map[string]string{"type": "string", "value": v})
	}
	b, err := json.Marshal(map[string]any{"tagValues": items, "metrics": map[string]string{}})
	if err != nil {
		return `{"tagValues":[]}`
	}
	return string(b)
}

// obsHelpApplyLimit — fake server rešpektuje `?limit` (rovnaká sémantika ako
// Loki/Tempo: strop počtu vrátených hodnôt); bez limitu vracia všetko.
func obsHelpApplyLimit(values []string, limitQ string) []string {
	if limitQ == "" {
		return values
	}
	n, err := strconv.Atoi(limitQ)
	if err != nil || n <= 0 || n >= len(values) {
		return values
	}
	return values[:n]
}

// akP1Runner — runner s oboma klientmi nad fake serverom (fresh cache).
func akP1Runner(s *obsHelpServer) *mcpToolsRunner {
	return &mcpToolsRunner{
		bridge: nilBridge(), investigationID: "inv-akp1",
		lokiObs:  ingest.NewLokiQueryClient(s.srv.URL, nil),
		tempoObs: ingest.NewTempoClient(s.srv.URL, nil),
	}
}

// lastLine — posledný neprázdny riadok výstupu (TAIL pozícia bloku).
func lastLine(t *testing.T, out string) string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) == 0 {
		t.Fatal("výstup nemá žiadny riadok")
	}
	return lines[len(lines)-1]
}

// TestAKP1a_LokiQueryCarriesLabelHelp — AK-P1a: loki_query výsledok nesie
// `label help:` blok s ≥1 reálnym labelom a ≥1 hodnotou z API + sémantickou
// vetou známeho labelu; blok je na TAILI (prežíva obe orezania cesty).
func TestAKP1a_LokiQueryCarriesLabelHelp(t *testing.T) {
	s := newObsHelpServer(t)
	r := akP1Runner(s)

	out, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": akP1FixtureLokiQuery, "limit": 10})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	if !strings.Contains(out, "log line alpha") {
		t.Fatalf("chýba query výsledok:\n%s", out)
	}
	if !strings.Contains(out, "label help: level: ") {
		t.Fatalf("chýba label help pre reálny label level:\n%s", out)
	}
	if !strings.Contains(out, "debug") {
		t.Fatalf("label help nemá reálnu hodnotu z API:\n%s", out)
	}
	if !strings.Contains(out, "log severity") {
		t.Fatalf("známy label nemá sémantickú vetu:\n%s", out)
	}
	if last := lastLine(t, out); !strings.HasPrefix(last, "label help: ") {
		t.Fatalf("label help nie je na taili (posledný riadok = %q)", last)
	}
	if strings.Contains(out, "zz_no_values") {
		t.Fatalf("label bez hodnôt sa nesmie renderovať:\n%s", out)
	}
}

// TestAKP1b_TempoSearchCarriesTagHelp — AK-P1b: tempo_search výsledok nesie
// `tag help:` blok s ≥1 reálnym tagom z API + sémantickou vetou známeho tagu.
func TestAKP1b_TempoSearchCarriesTagHelp(t *testing.T) {
	s := newObsHelpServer(t)
	r := akP1Runner(s)

	out, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"query": akP1FixtureTempoQuery})
	if err != nil {
		t.Fatalf("tempo_search: %v", err)
	}
	if !strings.Contains(out, "aaa") {
		t.Fatalf("chýba trace výsledok:\n%s", out)
	}
	if !strings.Contains(out, "tag help: service.name: ") {
		t.Fatalf("chýba tag help pre reálny tag service.name:\n%s", out)
	}
	if !strings.Contains(out, "api-gateway") {
		t.Fatalf("tag help nemá reálnu hodnotu z API:\n%s", out)
	}
	if !strings.Contains(out, "service that emitted the span") {
		t.Fatalf("známy tag nemá sémantickú vetu:\n%s", out)
	}
	if last := lastLine(t, out); !strings.HasPrefix(last, "tag help: ") {
		t.Fatalf("tag help nie je na taili (posledný riadok = %q)", last)
	}
}

// TestAKP1c_HelpSourceDownOmitsBlock — AK-P1c: help zdroje (labels/tags/
// values) sú down (503) → blok sa VYNECHÁ úplne (žiadny prázdny blok, žiadna
// chyba), hlavný tool výsledok ostáva platný.
func TestAKP1c_HelpSourceDownOmitsBlock(t *testing.T) {
	s := newObsHelpServer(t)
	s.setHelpOff(true)
	r := akP1Runner(s)

	lokiOut, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": akP1FixtureLokiQuery})
	if err != nil {
		t.Fatalf("loki_query pri down help zdroji nesmie zlyhať: %v", err)
	}
	if !strings.Contains(lokiOut, "log line alpha") {
		t.Fatalf("loki výsledok chýba:\n%s", lokiOut)
	}
	if strings.Contains(lokiOut, "label help:") {
		t.Fatalf("down zdroj nesmie vyprodukovať label help blok:\n%s", lokiOut)
	}

	tempoOut, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"query": akP1FixtureTempoQuery})
	if err != nil {
		t.Fatalf("tempo_search pri down help zdroji nesmie zlyhať: %v", err)
	}
	if !strings.Contains(tempoOut, "aaa") {
		t.Fatalf("tempo výsledok chýba:\n%s", tempoOut)
	}
	if strings.Contains(tempoOut, "tag help:") {
		t.Fatalf("down zdroj nesmie vyprodukovať tag help blok:\n%s", tempoOut)
	}
}

// TestAKP1d_HelpBlockDeterministic — AK-P1d: dva nezávislé behy (fresh cache,
// rovnaké vstupy) → bajtovo identický výstup pre loki aj tempo.
func TestAKP1d_HelpBlockDeterministic(t *testing.T) {
	s := newObsHelpServer(t)
	args := map[string]any{"query": akP1FixtureLokiQuery, "limit": 10}

	first, err := akP1Runner(s).Run(context.Background(), toolLokiQuery, args)
	if err != nil {
		t.Fatalf("loki_query (1): %v", err)
	}
	second, err := akP1Runner(s).Run(context.Background(), toolLokiQuery, args)
	if err != nil {
		t.Fatalf("loki_query (2): %v", err)
	}
	if first != second {
		t.Fatalf("loki label help nie je deterministický:\n1: %q\n2: %q", first, second)
	}

	targs := map[string]any{"query": akP1FixtureTempoQuery}
	t1, err := akP1Runner(s).Run(context.Background(), toolTempoSearch, targs)
	if err != nil {
		t.Fatalf("tempo_search (1): %v", err)
	}
	t2, err := akP1Runner(s).Run(context.Background(), toolTempoSearch, targs)
	if err != nil {
		t.Fatalf("tempo_search (2): %v", err)
	}
	if t1 != t2 {
		t.Fatalf("tempo tag help nie je deterministický:\n1: %q\n2: %q", t1, t2)
	}
}

// TestAKP1e_EmptyResultCarriesHelpForVerifier — AK-P1e (vzor !202 AK-1 na
// loki/tempo): prázdny výsledok je citovateľná obálka, ktorá NESIE help blok
// v texte — verifier tak rozlíši "žiadne dáta" od "neviem, čo label znamená"
// (a od chýbajúceho zdroja, viď AK-P1c).
func TestAKP1e_EmptyResultCarriesHelpForVerifier(t *testing.T) {
	s := newObsHelpServer(t)
	s.setEmpty(true)
	r := akP1Runner(s)

	lokiOut, err := r.Run(context.Background(), toolLokiQuery, map[string]any{"query": akP1FixtureLokiQuery})
	if err != nil {
		t.Fatalf("loki_query: %v", err)
	}
	if !citation.IsCitableEmpty([]byte(lokiOut)) {
		t.Fatalf("prázdny loki výsledok nie je citovateľná obálka:\n%s", lokiOut)
	}
	if !strings.Contains(lokiOut, "0 entries for ") || !strings.Contains(lokiOut, "label help: ") {
		t.Fatalf("loki obálka nemá absence vetu aj label help:\n%s", lokiOut)
	}
	if !strings.Contains(lokiOut, `"empty":true`) {
		t.Fatalf("loki obálka nemá empty:true:\n%s", lokiOut)
	}

	tempoOut, err := r.Run(context.Background(), toolTempoSearch, map[string]any{"query": akP1FixtureTempoQuery})
	if err != nil {
		t.Fatalf("tempo_search: %v", err)
	}
	if !citation.IsCitableEmpty([]byte(tempoOut)) {
		t.Fatalf("prázdny tempo výsledok nie je citovateľná obálka:\n%s", tempoOut)
	}
	if !strings.Contains(tempoOut, "0 spans for ") || !strings.Contains(tempoOut, "tag help: ") {
		t.Fatalf("tempo obálka nemá absence vetu aj tag help:\n%s", tempoOut)
	}
	if !strings.Contains(tempoOut, `"empty":true`) {
		t.Fatalf("tempo obálka nemá empty:true:\n%s", tempoOut)
	}
}

// TestAKP1f_HelpBoundedAndCached — AK-P1f: blok ≤600 BAJTOV aj pri
// kardinalite 200 hodnôt; druhý call v TTL nesmie refetchovať help zdroje
// (počítadlo requestov); TTL expirácia cache; žiadne secrets v bloku.
func TestAKP1f_HelpBoundedAndCached(t *testing.T) {
	t.Run("loki blok ≤600 B pri 200 hodnotách", func(t *testing.T) {
		s := newObsHelpServer(t)
		r := akP1Runner(s)
		block := r.lokiLabelHelpSuffix(context.Background())
		if !strings.HasPrefix(block, "\nlabel help: ") {
			t.Fatalf("blok nemá label help prefix: %q", block)
		}
		if len(block) > obsHelpBlockMaxBytes {
			t.Fatalf("blok = %d B, strop %d B", len(block), obsHelpBlockMaxBytes)
		}
		if !strings.Contains(block, "50+ values") {
			t.Fatalf("vysoká kardinalita nemá lower-bound počet:\n%s", block)
		}
	})

	t.Run("tempo blok ≤600 B pri 200 hodnotách", func(t *testing.T) {
		s := newObsHelpServer(t)
		r := akP1Runner(s)
		block := r.tempoTagHelpSuffix(context.Background())
		if !strings.HasPrefix(block, "\ntag help: ") {
			t.Fatalf("blok nemá tag help prefix: %q", block)
		}
		if len(block) > obsHelpBlockMaxBytes {
			t.Fatalf("blok = %d B, strop %d B", len(block), obsHelpBlockMaxBytes)
		}
	})

	t.Run("druhý call v TTL nefetchuje help zdroje", func(t *testing.T) {
		s := newObsHelpServer(t)
		r := akP1Runner(s)
		args := map[string]any{"query": akP1FixtureLokiQuery, "limit": 10}

		if _, err := r.Run(context.Background(), toolLokiQuery, args); err != nil {
			t.Fatalf("loki_query (1): %v", err)
		}
		afterFirst := s.helpSourceHits()
		if afterFirst == 0 {
			t.Fatal("prvý beh nemal žiadny help fetch (test by nedokazoval cache)")
		}
		if _, err := r.Run(context.Background(), toolLokiQuery, args); err != nil {
			t.Fatalf("loki_query (2): %v", err)
		}
		if afterSecond := s.helpSourceHits(); afterSecond != afterFirst {
			t.Fatalf("druhý call v TTL refetchoval help zdroje: %d → %d", afterFirst, afterSecond)
		}
		if got := s.hitCount("/loki/api/v1/labels"); got != 1 {
			t.Fatalf("labels endpoint = %d zásahov, očakávam 1 (cache hit)", got)
		}
	})

	t.Run("TTL expirácia cache", func(t *testing.T) {
		var c obsHelpCache
		now := time.Unix(1_000_000, 0)
		c.put(now, "blok")
		if got, ok := c.get(now.Add(obsHelpCacheTTL - time.Second)); !ok || got != "blok" {
			t.Fatalf("v TTL musí byť hit: got=%q ok=%v", got, ok)
		}
		if _, ok := c.get(now.Add(obsHelpCacheTTL)); ok {
			t.Fatal("po TTL musí byť miss")
		}
	})

	t.Run("žiadne secrets v bloku", func(t *testing.T) {
		const secret = "s3cr3t-token-value-do-not-leak"
		t.Setenv("GNOT_LITELLM_KEY", secret)
		s := newObsHelpServer(t)
		r := akP1Runner(s)
		block := r.lokiLabelHelpSuffix(context.Background()) + r.tempoTagHelpSuffix(context.Background())
		for _, banned := range []string{secret, "glpat-", "Bearer", "Authorization", "password"} {
			if strings.Contains(block, banned) {
				t.Fatalf("blok obsahuje zakázaný reťazec %q:\n%s", banned, block)
			}
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
