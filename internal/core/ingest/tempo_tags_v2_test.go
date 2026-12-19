package ingest

// Testy v2-first tag discovery (P-1): GET /api/v2/search/tags
// ({"scopes":[…]}) a GET /api/v2/search/tag/<tag>/values s fallbackom na v1
// endpointy pri 404 alebo neznámom tvare tela (staršie Tempo v2 endpoint
// nemá). Na rozdiel od tempoStub (rovnaká odpoveď na všetky cesty) tu treba
// per-path stub + počítadlo zásahov — fallback vetva sa musí dať pozorovať.
// Offline httptest, žiadna sieť.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// tempoRouteResp — odpoveď jednej cesty stubu (kód + telo).
type tempoRouteResp struct {
	code int
	body string
}

// tempoRouteStub — Tempo stub s odpoveďami per cesta, počítadlom zásahov
// a capture query parametrov; neznáma cesta → 404 (ako Tempo bez endpointu).
type tempoRouteStub struct {
	srv *httptest.Server

	mu      sync.Mutex
	routes  map[string]tempoRouteResp
	hits    map[string]int
	queries map[string]url.Values
}

func newTempoRouteStub(t *testing.T, routes map[string]tempoRouteResp) *tempoRouteStub {
	t.Helper()
	s := &tempoRouteStub{
		routes:  routes,
		hits:    make(map[string]int),
		queries: make(map[string]url.Values),
	}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.queries[r.URL.Path] = r.URL.Query()
		resp, ok := s.routes[r.URL.Path]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(resp.code)
		_, _ = w.Write([]byte(resp.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *tempoRouteStub) hitCount(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *tempoRouteStub) query(path string) url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queries[path]
}

// TestTempoTagsPrefersV2 — v2 tvar {"scopes":[{"name","tags"}]}: mená sa
// flattenú v poradí scopeov, duplicity sa dedupnú a v1 endpoint sa NEvolá.
func TestTempoTagsPrefersV2(t *testing.T) {
	s := newTempoRouteStub(t, map[string]tempoRouteResp{
		tempoTagsPathV2: {code: http.StatusOK, body: `{"scopes":[{"name":"resource","tags":["service.name","k8s.namespace.name"]},{"name":"span","tags":["http.status_code","service.name"]}],"metrics":{}}`},
		tempoTagsPathV1: {code: http.StatusOK, body: `{"tagNames":["from-v1"]}`},
	})
	c := NewTempoClient(s.srv.URL, nil)

	out, err := c.Tags(context.Background(), 0)
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if got := s.hitCount(tempoTagsPathV1); got != 0 {
		t.Fatalf("v1 endpoint sa pri úspešnom v2 nesmie volať (hits=%d)", got)
	}
	for _, want := range []string{"service.name", "k8s.namespace.name", "http.status_code"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "service.name"); got != 1 {
		t.Fatalf("service.name má byť dedupnutý (výskyty=%d):\n%s", got, out)
	}
	if strings.Contains(out, "from-v1") {
		t.Fatalf("výstup nesmie obsahovať v1 dáta:\n%s", out)
	}
}

// TestTempoTagsFallsBackToV1On404 — staršie Tempo v2 endpoint nemá (404) →
// odpoveď sa berie z v1 {"tagNames":[…]}; obe cesty sa volajú práve raz.
func TestTempoTagsFallsBackToV1On404(t *testing.T) {
	s := newTempoRouteStub(t, map[string]tempoRouteResp{
		tempoTagsPathV1: {code: http.StatusOK, body: `{"tagNames":["service.name","db.system"],"metrics":{}}`},
	})
	c := NewTempoClient(s.srv.URL, nil)

	out, err := c.Tags(context.Background(), 0)
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	for _, want := range []string{"service.name", "db.system"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if got := s.hitCount(tempoTagsPathV2); got != 1 {
		t.Fatalf("v2 pokus = %d, chcelo sa 1", got)
	}
	if got := s.hitCount(tempoTagsPathV1); got != 1 {
		t.Fatalf("v1 fallback = %d, chcelo sa 1", got)
	}
}

// TestTempoTagsFallsBackToV1OnUnknownShape — 200 s neznámym tvarom (v1
// {"tagNames"} na v2 ceste) → fallback na v1 (error-shape vetva, nielen 404).
func TestTempoTagsFallsBackToV1OnUnknownShape(t *testing.T) {
	s := newTempoRouteStub(t, map[string]tempoRouteResp{
		tempoTagsPathV2: {code: http.StatusOK, body: `{"tagNames":["tvar-z-v1"]}`},
		tempoTagsPathV1: {code: http.StatusOK, body: `{"tagNames":["tvar-z-v1"]}`},
	})
	c := NewTempoClient(s.srv.URL, nil)

	out, err := c.Tags(context.Background(), 0)
	if err != nil {
		t.Fatalf("Tags: %v", err)
	}
	if !strings.Contains(out, "tvar-z-v1") {
		t.Fatalf("fallback výstup chýba:\n%s", out)
	}
	if got := s.hitCount(tempoTagsPathV1); got != 1 {
		t.Fatalf("v1 fallback = %d, chcelo sa 1", got)
	}
}

// TestTempoTagValuesFallsBackToV1On404 — v2 tag-values 404 → v1 hodnoty sa
// parsujú tolerantne (typed {"type","value"} obálka).
func TestTempoTagValuesFallsBackToV1On404(t *testing.T) {
	const v2Path = "/api/v2/search/tag/service.name/values"
	const v1Path = "/api/search/tag/service.name/values"
	s := newTempoRouteStub(t, map[string]tempoRouteResp{
		v1Path: {code: http.StatusOK, body: `{"tagValues":[{"type":"string","value":"cartservice"},{"type":"string","value":"litellm"}],"metrics":{}}`},
	})
	c := NewTempoClient(s.srv.URL, nil)

	values, err := c.TagValueList(context.Background(), "service.name", 0)
	if err != nil {
		t.Fatalf("TagValueList: %v", err)
	}
	if strings.Join(values, ",") != "cartservice,litellm" {
		t.Fatalf("values = %v", values)
	}
	if got := s.hitCount(v2Path); got != 1 {
		t.Fatalf("v2 pokus = %d, chcelo sa 1", got)
	}
	if got := s.hitCount(v1Path); got != 1 {
		t.Fatalf("v1 fallback = %d, chcelo sa 1", got)
	}
}

// TestTempoTagValueListLimitParam — P-1 invariant: limit > 0 →
// `?limit=N` (server-side strop hodnôt); limit <= 0 → parameter sa neposiela.
func TestTempoTagValueListLimitParam(t *testing.T) {
	const v2Path = "/api/v2/search/tag/service.name/values"
	for _, tc := range []struct {
		name  string
		limit int
		want  string
	}{
		{"limit 2 → ?limit=2", 2, "2"},
		{"limit 0 → bez parametra", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTempoRouteStub(t, map[string]tempoRouteResp{
				v2Path: {code: http.StatusOK, body: `{"tagValues":[{"type":"string","value":"api"}],"metrics":{}}`},
			})
			c := NewTempoClient(s.srv.URL, nil)

			if _, err := c.TagValueList(context.Background(), "service.name", tc.limit); err != nil {
				t.Fatalf("TagValueList: %v", err)
			}
			if got := s.query(v2Path).Get("limit"); got != tc.want {
				t.Fatalf("limit = %q, chcelo sa %q", got, tc.want)
			}
		})
	}
}

// TestTempoTagUnknownShapeBothVersions — ani v2 ani v1 telo nezodpovedá
// známemu tvaru → honest decode error (nie tiché prázdno).
func TestTempoTagUnknownShapeBothVersions(t *testing.T) {
	s := newTempoRouteStub(t, map[string]tempoRouteResp{
		tempoTagsPathV2: {code: http.StatusOK, body: `{"nonsense":true}`},
		tempoTagsPathV1: {code: http.StatusOK, body: `{"nonsense":true}`},
	})
	c := NewTempoClient(s.srv.URL, nil)

	_, err := c.Tags(context.Background(), 0)
	if err == nil {
		t.Fatal("neznámy tvar v oboch verziách → očakávam honest error")
	}
	for _, want := range []string{"tempo tags", "decode"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
