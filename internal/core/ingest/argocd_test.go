// Testy ArgoCD REST klienta (requirement S4a): read-only GET
// /api/v1/applications (+ /{name}) s direct Bearer auth (frozen-spec v2 #6:
// token je v demu pre-generovaný, ŽIADNY session POST), anonymný klient bez
// hlavičky, 401 shape {"error":"no session information","code":16} → honest
// error s hintom na ARGOCD_AUTH_TOKEN, kompaktné bounded riadky
// (name | sync | health | rev). HTTP ide cez httptest stub — žiadna sieť,
// žiadny reálny ArgoCD.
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

// argoCDStub — ArgoCD stub: capture poslednej cesty/escaped cesty/query/
// Authorization/Accept a nastaviteľná odpoveď (kód + telo). Všetky prístupy
// cez mutex (race-clean).
type argoCDStub struct {
	srv *httptest.Server

	mu       sync.Mutex
	lastPath string
	lastEsc  string
	lastQ    url.Values
	lastAuth string
	lastAcc  string
	code     int
	body     string
}

func newArgoCDStub(t *testing.T) *argoCDStub {
	t.Helper()
	s := &argoCDStub{code: http.StatusOK}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastPath = r.URL.Path
		s.lastEsc = r.URL.EscapedPath()
		s.lastQ = r.URL.Query()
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

func (s *argoCDStub) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *argoCDStub) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPath
}

func (s *argoCDStub) auth() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAuth
}

func (s *argoCDStub) accept() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAcc
}

// argoCDApplicationsBody — live-shape list odpoveď (api-docs application.proto:
// items[].metadata.name, status.sync.status/revision, status.health.status).
// Druhá aplikácia bez revision → riadok bez "rev=" segmentu.
const argoCDApplicationsBody = `{
  "metadata": {"resourceVersion": "12345"},
  "items": [
    {
      "metadata": {"name": "ashlin-gnothective", "namespace": "argocd"},
      "spec": {"project": "default"},
      "status": {
        "sync": {"status": "Synced", "revision": "abc1234def5678"},
        "health": {"status": "Healthy"}
      }
    },
    {
      "metadata": {"name": "zabbix-monitoring"},
      "status": {
        "sync": {"status": "OutOfSync"},
        "health": {"status": "Degraded"}
      }
    }
  ]
}`

// TestArgoCDClientApplicationsList — GET /api/v1/applications s direct Bearer
// tokenom (frozen-spec v2 #6), Accept JSON; kompaktné bounded riadky s live
// poľami (name | sync | health | rev; bez revision sa "rev" vynechá).
func TestArgoCDClientApplicationsList(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusOK, argoCDApplicationsBody)
	c := NewArgoCDClient(s.srv.URL, "tok-dummy", nil)

	out, err := c.Applications(context.Background(), 50)
	if err != nil {
		t.Fatalf("Applications error: %v", err)
	}
	if s.path() != "/api/v1/applications" {
		t.Fatalf("path = %q, očakávam /api/v1/applications", s.path())
	}
	if got := s.auth(); got != "Bearer tok-dummy" {
		t.Fatalf("Authorization = %q, očakávam Bearer tok-dummy (direct token, žiadny session POST)", got)
	}
	if s.accept() != "application/json" {
		t.Fatalf("Accept = %q, očakávam application/json", s.accept())
	}
	for _, want := range []string{
		"ashlin-gnothective | sync=Synced | health=Healthy | rev=abc1234def5678",
		"zabbix-monitoring | sync=OutOfSync | health=Degraded",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "zabbix-monitoring | sync=OutOfSync | health=Degraded | rev=") {
		t.Fatalf("chýbajúca revision nesmie vygenerovať prázdny rev segment:\n%s", out)
	}
	assertArgoCDLinesBounded(t, out)
}

// TestArgoCDClientApplicationDetail — GET /api/v1/applications/{name}
// (single aplikácia priamo, nie v items obálke); rovnaký kompaktný riadok.
func TestArgoCDClientApplicationDetail(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusOK, `{
	  "metadata": {"name": "ashlin-gnothective"},
	  "status": {
	    "sync": {"status": "Synced", "revision": "abc1234def5678"},
	    "health": {"status": "Healthy"}
	  }
	}`)
	c := NewArgoCDClient(s.srv.URL, "tok-dummy", nil)

	out, err := c.Application(context.Background(), "ashlin-gnothective")
	if err != nil {
		t.Fatalf("Application error: %v", err)
	}
	if s.path() != "/api/v1/applications/ashlin-gnothective" {
		t.Fatalf("path = %q, očakávam /api/v1/applications/ashlin-gnothective", s.path())
	}
	want := "ashlin-gnothective | sync=Synced | health=Healthy | rev=abc1234def5678"
	if !strings.Contains(out, want) {
		t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
	}
	assertArgoCDLinesBounded(t, out)
}

// TestArgoCDClientAnonymousNoHeader — prázdny token → žiadny Authorization
// header (parita s harbor anonymným readom; server odpovie 401, ak route
// vyžaduje session).
func TestArgoCDClientAnonymousNoHeader(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusOK, argoCDApplicationsBody)
	c := NewArgoCDClient(s.srv.URL, "", nil)

	if _, err := c.Applications(context.Background(), 10); err != nil {
		t.Fatalf("Applications error: %v", err)
	}
	if got := s.auth(); got != "" {
		t.Fatalf("anonymný klient poslal Authorization %q (token je nepovinný na transporte)", got)
	}
}

// TestArgoCDClientNoSessionUnauthorizedHint — 401 s live shape
// {"error":"no session information","code":16} → honest error s hintom na
// ARGOCD_AUTH_TOKEN (S4a / frozen-spec v2 #6: AK-4 401 surface).
func TestArgoCDClientNoSessionUnauthorizedHint(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusUnauthorized, `{"error":"no session information","code":16,"message":"no session information"}`)
	c := NewArgoCDClient(s.srv.URL, "", nil)

	_, err := c.Applications(context.Background(), 10)
	if err == nil {
		t.Fatal("401 → očakávam honest error")
	}
	for _, want := range []string{"401", "no session information", "ARGOCD_AUTH_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestArgoCDClientEmptyList — prázdny items (žiadne aplikácie) = normálny
// prázdny výsledok (""), nie chyba (parita s harbor/tempo prázdnym stavom).
func TestArgoCDClientEmptyList(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusOK, `{"metadata":{"resourceVersion":"1"},"items":[]}`)
	c := NewArgoCDClient(s.srv.URL, "tok-dummy", nil)

	out, err := c.Applications(context.Background(), 10)
	if err != nil {
		t.Fatalf("prázdny zoznam musí byť prázdny výsledok, nie chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// assertArgoCDLinesBounded — každý riadok výstupu ≤ house strop 512 B + marker
// (bounded výstupný kontrakt).
func assertArgoCDLinesBounded(t *testing.T, out string) {
	t.Helper()
	for _, ln := range strings.Split(out, "\n") {
		if len(ln) > 512+len("…[skrátené]") {
			t.Fatalf("riadok %d B > strop (bounded kontrakt zlyhal): %q", len(ln), ln)
		}
	}
}

// TestArgoCDClientStatusErrorGenericTruncation — ne-401 status (500) s telom
// nad 512 B: generic honest error vetva + bounded výrez tela (S6
// doplnenie — nový kód ≥80 % per funkcia).
func TestArgoCDClientStatusErrorGenericTruncation(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusInternalServerError, strings.Repeat("x", 600))
	c := NewArgoCDClient(s.srv.URL, "tok-dummy", nil)

	_, err := c.Applications(context.Background(), 10)
	if err == nil {
		t.Fatal("500 → očakávam honest error")
	}
	for _, want := range []string{"500", "argocd applications"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
	if !strings.Contains(err.Error(), strings.Repeat("x", 512)) || strings.Contains(err.Error(), strings.Repeat("x", 513)) {
		t.Fatalf("error excerpt nebol orezaný presne na 512 B: %q", err.Error())
	}
}

// TestArgoCDClientApplicationDetailNon200 — detail cesta: ne-401 ne-200 (403)
// → honest error s op menom "argocd application" (parita s list vetvou).
func TestArgoCDClientApplicationDetailNon200(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusForbidden, `{"error":"permission denied"}`)
	c := NewArgoCDClient(s.srv.URL, "tok-dummy", nil)

	_, err := c.Application(context.Background(), "ashlin-gnothective")
	if err == nil {
		t.Fatal("403 → očakávam honest error")
	}
	for _, want := range []string{"403", "permission denied", "argocd application"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestArgoCDAppRowEmptyFieldsDash — prázdne polia aplikácie → "-" placeholdery
// (stabilné stĺpce; argoCDOrDash empty vetva).
func TestArgoCDAppRowEmptyFieldsDash(t *testing.T) {
	s := newArgoCDStub(t)
	s.respond(http.StatusOK, `{"items":[{"metadata":{"name":""},"status":{"sync":{},"health":{}}}]}`)
	c := NewArgoCDClient(s.srv.URL, "tok-dummy", nil)

	out, err := c.Applications(context.Background(), 10)
	if err != nil {
		t.Fatalf("Applications error: %v", err)
	}
	if !strings.Contains(out, "- | sync=- | health=-") {
		t.Fatalf("výstup neobsahuje placeholder riadok (prázdne polia → \"-\"):\n%s", out)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
