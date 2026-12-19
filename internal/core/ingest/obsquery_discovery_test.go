// Testy discovery API Prom/Loki klientov (D1/D2): Prom
// /api/v1/labels + /api/v1/label/<name>/values?match[]=…&limit=… a Loki
// label-values match[] scoping. HTTP ide cez httptest — žiadna sieť; fake
// servery sú zdieľané s obsquery_test.go (obsPromServer/obsLokiServer).
package ingest

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestPromLabelsSuccessPayload — Labels číta mená labelov z /api/v1/labels;
// tolerantný decode (null/prázdne prvky sa preskakujú) ako Loki cesta.
func TestPromLabelsSuccessPayload(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":["__name__","job","instance",null,""]}`)
	c := NewPromQueryClient(srv.srv.URL, nil)

	got, err := c.Labels(context.Background())
	if err != nil {
		t.Fatalf("Labels: %v", err)
	}
	if srv.path() != "/api/v1/labels" {
		t.Errorf("path = %q, chcelo sa /api/v1/labels", srv.path())
	}
	if strings.Join(got, ",") != "__name__,job,instance" {
		t.Errorf("Labels = %v", got)
	}
}

// TestPromLabelsHTTPError — 503 = prenosová chyba, wrapped "ingest: prom
// labels" (soft-fail mapuje volajúci, nie klient).
func TestPromLabelsHTTPError(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusServiceUnavailable, "prom down")
	c := NewPromQueryClient(srv.srv.URL, nil)

	_, err := c.Labels(context.Background())
	if err == nil {
		t.Fatal("503 musí byť chyba")
	}
	if !strings.Contains(err.Error(), "ingest: prom labels") {
		t.Errorf("chyba musí byť wrapped \"ingest: prom labels\": %v", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("chyba musí niesť HTTP stav: %v", err)
	}
}

// TestPromLabelsStatusFalse — status != success = typovaná chyba (rovnaká
// obálková kultúra ako query_range).
func TestPromLabelsStatusFalse(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, `{"status":"error","data":[]}`)
	c := NewPromQueryClient(srv.srv.URL, nil)

	_, err := c.Labels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "status") {
		t.Fatalf("status != success musí byť chyba so statusom: %v", err)
	}
}

// TestPromLabelValuesScopedMatch — D1: match[] z VLASTNÉHO selectora letí do
// URL (server-side scoping) spolu s bounded ?limit; meno labelu je v ceste.
func TestPromLabelValuesScopedMatch(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":["api","web"]}`)
	c := NewPromQueryClient(srv.srv.URL, nil)

	got, err := c.LabelValues(context.Background(), "job", `http_requests_total{job="api"}`, 50)
	if err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if srv.path() != "/api/v1/label/job/values" {
		t.Errorf("path = %q, chcelo sa /api/v1/label/job/values", srv.path())
	}
	if gotMatch := srv.query().Get("match[]"); gotMatch != `http_requests_total{job="api"}` {
		t.Errorf("match[] = %q, chcelo sa vlastný selektor", gotMatch)
	}
	if gotLimit := srv.query().Get("limit"); gotLimit != "50" {
		t.Errorf("limit = %q, chcelo sa 50", gotLimit)
	}
	if strings.Join(got, ",") != "api,web" {
		t.Errorf("LabelValues = %v", got)
	}
}

// TestPromLabelValuesMatchURLEncoding — špeciálne znaky v match[] (úvodzovky,
// lomítko, medzera, UTF-8) musia byť percent-encoded; server ich dekóduje
// späť na presný výraz.
func TestPromLabelValuesMatchURLEncoding(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":[]}`)
	c := NewPromQueryClient(srv.srv.URL, nil)

	matchExpr := `up{job="api/ü x",env=~"a|b"}`
	if _, err := c.LabelValues(context.Background(), "job", matchExpr, 0); err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if got := srv.query().Get("match[]"); got != matchExpr {
		t.Errorf("match[] decode = %q, chcelo sa %q", got, matchExpr)
	}
	if enc := srv.query().Encode(); !strings.Contains(enc, "match%5B%5D=") {
		t.Errorf("raw query nemá percent-encoded match[]: %q", enc)
	}
}

// TestPromLabelValuesNoMatchClusterWide — prázdny matchExpr = cluster-wide
// hodnoty (parameter sa neposiela); limit <= 0 sa tiež neposiela.
func TestPromLabelValuesNoMatchClusterWide(t *testing.T) {
	srv := newObsPromServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":["api"]}`)
	c := NewPromQueryClient(srv.srv.URL, nil)

	if _, err := c.LabelValues(context.Background(), "job", "", 0); err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	q := srv.query()
	if _, ok := q["match[]"]; ok {
		t.Errorf("prázdny matchExpr nesmie poslať match[]: %v", q)
	}
	if _, ok := q["limit"]; ok {
		t.Errorf("limit <= 0 nesmie poslať limit: %v", q)
	}
}

// TestPromLabelValuesLimitParam — rovnaká limit sémantika ako Loki: limit > 0
// → ?limit=N, inak parameter chýba.
func TestPromLabelValuesLimitParam(t *testing.T) {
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
			srv := newObsPromServer(t)
			srv.respond(http.StatusOK, `{"status":"success","data":["api"]}`)
			c := NewPromQueryClient(srv.srv.URL, nil)

			if _, err := c.LabelValues(context.Background(), "job", `{job="api"}`, tc.limit); err != nil {
				t.Fatalf("LabelValues: %v", err)
			}
			if got := srv.query().Get("limit"); got != tc.want {
				t.Fatalf("limit = %q, chcelo sa %q", got, tc.want)
			}
			if got := srv.query().Get("match[]"); got != `{job="api"}` {
				t.Fatalf("match[] = %q, chcelo sa {job=\"api\"}", got)
			}
		})
	}
}

// TestLokiLabelValuesMatchParam — D2: Loki LabelValues posiela match[] z
// vlastného LogQL selectora (scoped hodnoty) a bounded ?limit.
func TestLokiLabelValuesMatchParam(t *testing.T) {
	srv := newObsLokiServer(t)
	srv.respond(http.StatusOK, `{"status":"success","data":["lite-typo"]}`)
	c := NewLokiQueryClient(srv.srv.URL, nil)

	matchExpr := `{service_name="lite-typo"}`
	if _, err := c.LabelValues(context.Background(), "service_name", matchExpr, 50); err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if srv.path() != "/loki/api/v1/label/service_name/values" {
		t.Errorf("path = %q", srv.path())
	}
	if got := srv.query().Get("match[]"); got != matchExpr {
		t.Errorf("match[] = %q, chcelo sa %q", got, matchExpr)
	}
	if got := srv.query().Get("limit"); got != "50" {
		t.Errorf("limit = %q, chcelo sa 50", got)
	}
	if enc := srv.query().Encode(); !strings.Contains(enc, "match%5B%5D=") {
		t.Errorf("raw query nemá percent-encoded match[]: %q", enc)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
