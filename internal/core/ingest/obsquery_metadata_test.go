// Testy Prom /api/v1/metadata klienta (P-1): tvar requestu
// (path + metric regexp + limit_per_metric=1 + limit), parse prod-shaped
// obálky s viac záznamami per menina (prvý vyhráva) a typované chyby
// (non-200/decode/status). Offline httptest — žiadna sieť, žiadny live Prom.
package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// metadataServer — Prom stub pre /api/v1/metadata: capture posledných
// query parametrov + nastaviteľná odpoveď (kód + telo).
type metadataServer struct {
	srv *httptest.Server

	mu    sync.Mutex
	lastQ url.Values
	path  string
	code  int
	body  string
}

func newMetadataServer(t *testing.T, body string) *metadataServer {
	t.Helper()
	s := &metadataServer{code: http.StatusOK, body: body}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastQ = r.URL.Query()
		s.path = r.URL.Path
		code, resp := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *metadataServer) params() (url.Values, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ, s.path
}

// promMetadataBody — prod-shaped odpoveď: litellm_deployment_state (1 záznam,
// reálny prod help text) + http_requests_total (2 rozdielne záznamy naprieč
// targetmi — limit_per_metric nedoručí viac, ale parse musí vziať PRVÝ).
const promMetadataBody = `{"status":"success","data":{` +
	`"litellm_deployment_state":[{"type":"gauge","unit":"","help":"LLM Deployment Analytics - The state of the deployment: 0 = healthy, 1 = partial outage, 2 = complete outage"}],` +
	`"http_requests_total":[{"type":"counter","unit":"","help":"prvý help"},{"type":"counter","unit":"","help":"druhý help"}]}}`

func TestPromMetadataURLShapeAndParse(t *testing.T) {
	srv := newMetadataServer(t, promMetadataBody)
	c := NewPromQueryClient(srv.srv.URL, nil)

	got, err := c.Metadata(context.Background(), "^(litellm_deployment_state|http_requests_total)$", 2)
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	q, path := srv.params()
	if path != "/api/v1/metadata" {
		t.Errorf("path = %q, chcelo sa /api/v1/metadata", path)
	}
	if want := "^(litellm_deployment_state|http_requests_total)$"; q.Get("metric") != want {
		t.Errorf("metric = %q, chcelo sa %q", q.Get("metric"), want)
	}
	if got := q.Get("limit_per_metric"); got != "1" {
		t.Errorf("limit_per_metric = %q, chcelo sa 1", got)
	}
	if got := q.Get("limit"); got != "2" {
		t.Errorf("limit = %q, chcelo sa 2", got)
	}
	dep, ok := got["litellm_deployment_state"]
	if !ok {
		t.Fatalf("chýba litellm_deployment_state v %v", got)
	}
	if dep.Type != "gauge" || !strings.Contains(dep.Help, "0 = healthy") {
		t.Errorf("entry = %+v, očakávam gauge + prod help text", dep)
	}
	if httpReq, ok := got["http_requests_total"]; !ok || httpReq.Help != "prvý help" {
		t.Errorf("http_requests_total = %+v (ok=%v), očakávam PRVÝ záznam", httpReq, ok)
	}
}

func TestPromMetadataUnknownMetricEmptyData(t *testing.T) {
	srv := newMetadataServer(t, `{"status":"success","data":{}}`)
	c := NewPromQueryClient(srv.srv.URL, nil)

	got, err := c.Metadata(context.Background(), "^nope$", 1)
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("map = %v, očakávam prázdnu (neznáma menina nie je chyba)", got)
	}
}

func TestPromMetadataErrors(t *testing.T) {
	t.Run("HTTP 500", func(t *testing.T) {
		srv := newMetadataServer(t, "boom")
		srv.code = http.StatusInternalServerError
		c := NewPromQueryClient(srv.srv.URL, nil)
		_, err := c.Metadata(context.Background(), "^up$", 1)
		if err == nil || !strings.Contains(err.Error(), "ingest: prom metadata") {
			t.Fatalf("err = %v, očakávam typovanú chybu ingest: prom metadata", err)
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		srv := newMetadataServer(t, `{not-json`)
		c := NewPromQueryClient(srv.srv.URL, nil)
		_, err := c.Metadata(context.Background(), "^up$", 1)
		if err == nil || !strings.Contains(err.Error(), "decode") {
			t.Fatalf("err = %v, očakávam decode chybu", err)
		}
	})

	t.Run("status error", func(t *testing.T) {
		srv := newMetadataServer(t, `{"status":"error","error":"bad metric"}`)
		c := NewPromQueryClient(srv.srv.URL, nil)
		_, err := c.Metadata(context.Background(), "^up$", 1)
		if err == nil || !strings.Contains(err.Error(), "status") {
			t.Fatalf("err = %v, očakávam status chybu", err)
		}
	})

	t.Run("network", func(t *testing.T) {
		srv := newMetadataServer(t, `{"status":"success","data":{}}`)
		base := srv.srv.URL
		srv.srv.Close()
		c := NewPromQueryClient(base, nil)
		_, err := c.Metadata(context.Background(), "^up$", 1)
		if err == nil || !strings.Contains(err.Error(), "ingest: prom metadata") {
			t.Fatalf("err = %v, očakávam typovanú chybu prenosu", err)
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
