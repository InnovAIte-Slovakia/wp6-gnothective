// Testy Harbor API v2.0 klienta (requirement S4a): projects/repositories/
// artifacts (read-only), anonymný read (bez HARBOR_TOKEN — live overené 200)
// aj robot Basic auth (Harbor robot middleware = HTTP Basic; overené v
// oficiálnych zdrojoch goharbor/harbor, issue formát nepinnuje), dvojité
// URL-enkódovanie repository_name (swagger: a/b -> a%2Fb -> a%252Fb),
// with_scan_overview=true (cesta), page_size ≤100 (swagger maximum)
// bounded kompaktné riadky a 401 s hintom na HARBOR_TOKEN. HTTP ide cez
// httptest stub — žiadna sieť, žiadny reálny Harbor.
package ingest

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// harborStub — Harbor stub: capture poslednej cesty/escaped cesty/query/
// Authorization/Accept a nastaviteľná odpoveď (kód + telo). Všetky prístupy
// cez mutex (race-clean).
type harborStub struct {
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

func newHarborStub(t *testing.T) *harborStub {
	t.Helper()
	s := &harborStub{code: http.StatusOK}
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

func (s *harborStub) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *harborStub) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPath
}

func (s *harborStub) escapedPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEsc
}

func (s *harborStub) query() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ
}

func (s *harborStub) auth() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAuth
}

func (s *harborStub) accept() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAcc
}

// harborProjectsBody — live-shape projekty (probe 2026-10-13: name/project_id/
// repo_count/creation_time/metadata.public).
const harborProjectsBody = `[
  {"name":"ashlin","project_id":3,"repo_count":29,"creation_time":"2025-10-29T12:35:06.732Z","metadata":{"public":"true"}},
  {"name":"library","project_id":1,"repo_count":2,"creation_time":"2025-10-28T10:00:00Z","metadata":{"public":"false"}}
]`

// TestHarborClientProjects — GET /api/v2.0/projects, anonymne (žiadny
// Authorization), page_size=100, Accept JSON; kompaktné riadky s live poľami.
func TestHarborClientProjects(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusOK, harborProjectsBody)
	c := NewHarborClient(s.srv.URL, "", nil)

	out, err := c.Projects(context.Background(), 100)
	if err != nil {
		t.Fatalf("Projects error: %v", err)
	}
	if s.path() != "/api/v2.0/projects" {
		t.Fatalf("path = %q, očakávam /api/v2.0/projects", s.path())
	}
	if s.auth() != "" {
		t.Fatalf("anonymný klient poslal Authorization %q (token je nepovinný)", s.auth())
	}
	if got := s.query().Get("page_size"); got != "100" {
		t.Fatalf("page_size = %q, očakávam 100", got)
	}
	if s.accept() != "application/json" {
		t.Fatalf("Accept = %q, očakávam application/json", s.accept())
	}
	for _, want := range []string{
		"ashlin | id=3 | repos=29 | public=true | created=2025-10-29T12:35:06.732Z",
		"library | id=1 | repos=2 | public=false | created=2025-10-28T10:00:00Z",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	assertHarborLinesBounded(t, out)
}

// TestHarborClientRepositories — GET /api/v2.0/projects/{name}/repositories
// (project name single-escape), kompaktné riadky.
func TestHarborClientRepositories(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusOK, `[
	  {"name":"ashlin/portal","artifact_count":5,"pull_count":12,"update_time":"2025-10-30T08:00:00.000Z"},
	  {"name":"ashlin/jobs","artifact_count":0,"pull_count":0,"update_time":"2025-10-30T09:30:00.000Z"}
	]`)
	c := NewHarborClient(s.srv.URL, "", nil)

	out, err := c.Repositories(context.Background(), "ashlin", 100)
	if err != nil {
		t.Fatalf("Repositories error: %v", err)
	}
	if s.path() != "/api/v2.0/projects/ashlin/repositories" {
		t.Fatalf("path = %q, očakávam /api/v2.0/projects/ashlin/repositories", s.path())
	}
	for _, want := range []string{
		"ashlin/portal | artifacts=5 | pulls=12 | updated=2025-10-30T08:00:00.000Z",
		"ashlin/jobs | artifacts=0 | pulls=0 | updated=2025-10-30T09:30:00.000Z",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	assertHarborLinesBounded(t, out)
}

// TestHarborClientArtifactsDoubleEncoded — repository_name s "/" ide do cesty
// DVOJITO URL-enkódovaný (swagger: a/b -> a%2Fb -> a%252Fb; server vidí
// dekódované raz: %2F), with_scan_overview=true + page_size; riadok nesie
// digest/tags/size/pushed/scan (severity zo scan_overview).
func TestHarborClientArtifactsDoubleEncoded(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusOK, `[
	  {"digest":"sha256:aaaa1111","size":1234,"push_time":"2025-10-30T09:00:00.000Z",
	   "tags":[{"name":"latest"},{"name":"v1"}],
	   "scan_overview":{"application/vnd.security.vulnerability.report; version=1.1":{"scan_status":"Success","severity":"High"}}},
	  {"digest":"sha256:bbbb2222","size":99,"push_time":"2025-10-30T09:05:00.000Z","tags":null}
	]`)
	c := NewHarborClient(s.srv.URL, "", nil)

	out, err := c.Artifacts(context.Background(), "ashlin/demo/app", 50)
	if err != nil {
		t.Fatalf("Artifacts error: %v", err)
	}
	if s.escapedPath() != "/api/v2.0/repositories/ashlin%252Fdemo%252Fapp/artifacts" {
		t.Fatalf("escaped path = %q, očakávam dvojité enkódovanie ashlin%%252Fdemo%%252Fapp", s.escapedPath())
	}
	if s.path() != "/api/v2.0/repositories/ashlin%2Fdemo%2Fapp/artifacts" {
		t.Fatalf("path = %q (server dekóduje raz), očakávam ashlin%%2Fdemo%%2Fapp", s.path())
	}
	if got := s.query().Get("with_scan_overview"); got != "true" {
		t.Fatalf("with_scan_overview = %q, očakávam true", got)
	}
	if got := s.query().Get("page_size"); got != "50" {
		t.Fatalf("page_size = %q, očakávam 50", got)
	}
	for _, want := range []string{
		"sha256:aaaa1111 | tags=latest,v1 | size=1234 | pushed=2025-10-30T09:00:00.000Z | scan=High",
		"sha256:bbbb2222 | tags=- | size=99 | pushed=2025-10-30T09:05:00.000Z | scan=-",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	assertHarborLinesBounded(t, out)
}

// TestHarborClientBasicAuth — token nastavený → Authorization: Basic
// base64(token) (Harbor robot auth = HTTP Basic; NIE Bearer — overené v
// oficiálnom robot middleware), anonymný klient → žiadny header.
func TestHarborClientBasicAuth(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusOK, `[]`)
	const token = "robot$tester:sekret-dummy"
	c := NewHarborClient(s.srv.URL, token, nil)
	if _, err := c.Projects(context.Background(), 10); err != nil {
		t.Fatalf("Projects error: %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(token))
	if got := s.auth(); got != want {
		t.Fatalf("Authorization = %q, očakávam %q", got, want)
	}
}

// TestHarborClientUnauthorizedHint — 401 (private projekt/repo) → honest error
// s hintom na HARBOR_TOKEN (S4a).
func TestHarborClientUnauthorizedHint(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusUnauthorized, `{"errors":[{"code":"UNAUTHORIZED","message":"unauthorized"}]}`)
	c := NewHarborClient(s.srv.URL, "", nil)

	_, err := c.Projects(context.Background(), 10)
	if err == nil {
		t.Fatal("401 → očakávam honest error")
	}
	for _, want := range []string{"401", "HARBOR_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestHarborClientPageSizeClamp — page_size sa drží na swagger maxime 100
// (limit 500 → 100; limit 0 → default 100; malý limit sa prenáša).
func TestHarborClientPageSizeClamp(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewHarborClient(s.srv.URL, "", nil)

	for _, tc := range []struct {
		limit int
		want  string
	}{{500, "100"}, {0, "100"}, {25, "25"}} {
		if _, err := c.Projects(context.Background(), tc.limit); err != nil {
			t.Fatalf("Projects(%d) error: %v", tc.limit, err)
		}
		if got := s.query().Get("page_size"); got != tc.want {
			t.Fatalf("Projects(%d): page_size = %q, očakávam %q", tc.limit, got, tc.want)
		}
	}
}

// TestHarborClientEmptyList — prázdny zoznam ([]) = normálny prázdny výsledok
// (""), nie chyba (parita s orbit/tempo prázdnym stavom).
func TestHarborClientEmptyList(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewHarborClient(s.srv.URL, "", nil)
	out, err := c.Projects(context.Background(), 10)
	if err != nil {
		t.Fatalf("prázdny zoznam musí byť prázdny výsledok, nie chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// assertHarborLinesBounded — každý riadok výstupu ≤ house strop 512 B + marker
// (bounded výstupný kontrakt).
func assertHarborLinesBounded(t *testing.T, out string) {
	t.Helper()
	for _, ln := range strings.Split(out, "\n") {
		if len(ln) > 512+len("…[skrátené]") {
			t.Fatalf("riadok %d B > strop (bounded kontrakt zlyhal): %q", len(ln), ln)
		}
	}
}

// TestHarborStatusErrorGenericTruncation — ne-401 status (500) s telom nad
// 512 B: generic honest error vetva + bounded výrez tela (S6
// doplnenie — nový kód ≥80 % per funkcia).
func TestHarborStatusErrorGenericTruncation(t *testing.T) {
	s := newHarborStub(t)
	s.respond(http.StatusInternalServerError, strings.Repeat("z", 600))
	c := NewHarborClient(s.srv.URL, "", nil)

	_, err := c.Projects(context.Background(), 10)
	if err == nil {
		t.Fatal("500 → očakávam honest error")
	}
	for _, want := range []string{"500", "harbor projects"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
	if !strings.Contains(err.Error(), strings.Repeat("z", 512)) || strings.Contains(err.Error(), strings.Repeat("z", 513)) {
		t.Fatalf("error excerpt nebol orezaný presne na 512 B: %q", err.Error())
	}
}

// TestHarborScanLabelFallbacks — severity prázdna → fallback scan_status;
// všetky polia prázdne → "-" (deterministické poradie kľúčov; S6 coverage).
func TestHarborScanLabelFallbacks(t *testing.T) {
	if got := harborScanLabel(map[string]harborScanOverview{"mime": {ScanStatus: "Success"}}); got != "Success" {
		t.Fatalf("harborScanLabel status fallback = %q, čakám Success", got)
	}
	if got := harborScanLabel(map[string]harborScanOverview{"mime": {}}); got != "-" {
		t.Fatalf("harborScanLabel prázdne polia = %q, čakám -", got)
	}
}

// TestHarborRepositoriesArtifactsErrorPaths — repos/artifacts vetvy mimo
// šťastnej cesty: ne-200 → honest error s op menom; nevalidný JSON → decode
// error (S6 coverage, parita s Projects).
func TestHarborRepositoriesArtifactsErrorPaths(t *testing.T) {
	s := newHarborStub(t)
	c := NewHarborClient(s.srv.URL, "", nil)
	ctx := context.Background()

	s.respond(http.StatusNotFound, `{"errors":[]}`)
	if _, err := c.Repositories(ctx, "library", 10); err == nil || !strings.Contains(err.Error(), "harbor repositories") {
		t.Fatalf("repos 404 → očakávam honest error, dostal %v", err)
	}

	s.respond(http.StatusOK, "not-json")
	if _, err := c.Artifacts(ctx, "library/nginx", 10); err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("artifacts decode → očakávam decode error, dostal %v", err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
