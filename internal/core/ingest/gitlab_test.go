// Testy GitLab REST klienta (requirement S4b): read-only GET /projects
// (+ search), GET /projects/{id}/search?scope=blobs a GET
// /projects/{id}/repository/files/{path} s PRIVATE-TOKEN auth (nastavený PAT →
// header; prázdny → anonymný prístup bez headeru), 401 → honest error s hintom
// na GITLAB_PAT, prázdne výsledky = "" (normálny stav), kompaktné bounded
// riadky, base64 dekódovanie obsahu súboru; write rozšírenie (requirement
// S3): POST /issues s client-side bounds a 201 parsovaním. HTTP ide cez
// httptest stub — žiadna sieť, žiadny reálny GitLab.
package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// gitLabStub — GitLab stub: capture poslednej metódy/cesty/escaped cesty/query/
// PRIVATE-TOKEN/Accept/Content-Type/tela + počet requestov a nastaviteľná
// odpoveď (kód + telo). Všetky prístupy cez mutex (race-clean).
type gitLabStub struct {
	srv *httptest.Server

	mu          sync.Mutex
	lastPath    string
	lastEsc     string
	lastQ       url.Values
	lastRawQ    string
	lastTok     string
	lastAcc     string
	lastCT      string
	lastMethod  string
	lastReqBody string
	hits        int
	code        int
	body        string
}

func newGitLabStub(t *testing.T) *gitLabStub {
	t.Helper()
	s := &gitLabStub{code: http.StatusOK}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastPath = r.URL.Path
		s.lastEsc = r.URL.EscapedPath()
		s.lastQ = r.URL.Query()
		s.lastRawQ = r.URL.RawQuery
		s.lastTok = r.Header.Get("PRIVATE-TOKEN")
		s.lastAcc = r.Header.Get("Accept")
		s.lastCT = r.Header.Get("Content-Type")
		s.lastMethod = r.Method
		rb, _ := io.ReadAll(io.LimitReader(r.Body, obsMaxBody))
		s.lastReqBody = string(rb)
		s.hits++
		code, body := s.code, s.body
		s.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *gitLabStub) respond(code int, body string) {
	s.mu.Lock()
	s.code, s.body = code, body
	s.mu.Unlock()
}

func (s *gitLabStub) path() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPath
}

func (s *gitLabStub) esc() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastEsc
}

func (s *gitLabStub) query() url.Values {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQ
}

// rawQuery — raw (encodovaná) query string posledného requestu; wire testy
// kódovania (napr. %3A dvojbodky v labels markere) potrebujú raw tvar, nie
// len dekódovaný url.Values.
func (s *gitLabStub) rawQuery() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastRawQ
}

func (s *gitLabStub) token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTok
}

func (s *gitLabStub) accept() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAcc
}

func (s *gitLabStub) contentType() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastCT
}

func (s *gitLabStub) method() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastMethod
}

func (s *gitLabStub) reqBody() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastReqBody
}

func (s *gitLabStub) hitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

// TestGitLabSearchClientProjects — GET /projects?search=&per_page= s
// PRIVATE-TOKEN headerom; kompaktné riadky "id | path_with_namespace".
func TestGitLabSearchClientProjects(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[
	  {"id": 42, "name": "gnothective", "path_with_namespace": "ashlin/gnothective"},
	  {"id": 7, "name": "roo-common", "path_with_namespace": "ashlin/roo-common"}
	]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.Projects(context.Background(), "gnothective", 50)
	if err != nil {
		t.Fatalf("Projects error: %v", err)
	}
	if s.path() != "/api/v4/projects" {
		t.Fatalf("path = %q, očakávam /api/v4/projects", s.path())
	}
	if got := s.query().Get("search"); got != "gnothective" {
		t.Fatalf("search = %q, očakávam gnothective", got)
	}
	if got := s.query().Get("per_page"); got != "50" {
		t.Fatalf("per_page = %q, očakávam 50", got)
	}
	if got := s.token(); got != "pat-dummy" {
		t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
	}
	if s.accept() != "application/json" {
		t.Fatalf("Accept = %q, očakávam application/json", s.accept())
	}
	for _, want := range []string{"42 | ashlin/gnothective", "7 | ashlin/roo-common"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestGitLabSearchClientProjectsNoSearchParam — prázdny search → parameter sa
// neposiela (GitLab /projects bez search = zoznam dostupných projektov).
func TestGitLabSearchClientProjectsNoSearchParam(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	if _, err := c.Projects(context.Background(), "", 10); err != nil {
		t.Fatalf("Projects error: %v", err)
	}
	if _, present := s.query()["search"]; present {
		t.Fatalf("search parameter poslaný pri prázdnom search: %v", s.query())
	}
}

// TestGitLabSearchClientAnonymousNoToken — prázdny PAT → žiadny PRIVATE-TOKEN
// header (anonymný prístup; verejné projekty fungujú, pozn.).
func TestGitLabSearchClientAnonymousNoToken(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewGitLabSearchClient(s.srv.URL, "", nil)

	if _, err := c.Projects(context.Background(), "", 10); err != nil {
		t.Fatalf("Projects error: %v", err)
	}
	if got := s.token(); got != "" {
		t.Fatalf("anonymný klient poslal PRIVATE-TOKEN %q (PAT je nepovinný)", got)
	}
}

// TestGitLabSearchClientBaseURLAddsAPIPrefix — base bez /api/v4 (hodnota
// z README — root inštancie) → konštruktor prefix doplní (requirement)
// normalizovaný baseURL nesie /api/v4 a prvý request mieri na
// /api/v4/projects (predtým wire bug: /projects = web UI route → 302 →
// HTML → decode error).
func TestGitLabSearchClientBaseURLAddsAPIPrefix(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	if want := s.srv.URL + "/api/v4"; c.baseURL != want {
		t.Fatalf("baseURL = %q, očakávam %q (doplnený /api/v4 prefix)", c.baseURL, want)
	}
	if _, err := c.Projects(context.Background(), "", 10); err != nil {
		t.Fatalf("Projects error: %v", err)
	}
	if got := s.path(); got != "/api/v4/projects" {
		t.Fatalf("path = %q, očakávam /api/v4/projects", got)
	}
}

// TestGitLabSearchClientBaseURLIdempotentPrefix — base už s /api/v4 (aktuálny
// workaround deploy; aj s trailing "/") → žiadne zdvojenie prefixu (issue
// requirement, AK-i2): baseURL zostáva bez zmeny a stub vidí presne jednu
// /api/v4 úroveň.
func TestGitLabSearchClientBaseURLIdempotentPrefix(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	want := s.srv.URL + "/api/v4"
	for _, base := range []string{want, want + "/"} {
		c := NewGitLabSearchClient(base, "pat-dummy", nil)
		if c.baseURL != want {
			t.Fatalf("baseURL(%q) = %q, očakávam %q (idempotencia)", base, c.baseURL, want)
		}
		if _, err := c.Projects(context.Background(), "", 10); err != nil {
			t.Fatalf("Projects error: %v", err)
		}
		if got := s.path(); got != "/api/v4/projects" {
			t.Fatalf("path(%q) = %q, očakávam jednu /api/v4 úroveň", base, got)
		}
	}
}

// TestGitLabSearchClientBlobSearch — GET /projects/{esc}/search?scope=blobs
// (id s "/" sa escapuje na %2F); kompaktné riadky "path:startline | data".
func TestGitLabSearchClientBlobSearch(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[
	  {"path": "internal/core/loop.go", "data": "func Run() {", "startline": 42, "ref": "main"},
	  {"path": "docs/01.md", "data": "needle", "startline": 3}
	]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.BlobSearch(context.Background(), "ashlin/gnothective", "needle", 100)
	if err != nil {
		t.Fatalf("BlobSearch error: %v", err)
	}
	if got := s.esc(); got != "/api/v4/projects/ashlin%2Fgnothective/search" {
		t.Fatalf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/search", got)
	}
	q := s.query()
	if q.Get("scope") != "blobs" || q.Get("search") != "needle" || q.Get("per_page") != "100" {
		t.Fatalf("query = %v, očakávam scope=blobs search=needle per_page=100", q)
	}
	for _, want := range []string{"internal/core/loop.go:42 | func Run() {", "docs/01.md:3 | needle"} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestGitLabSearchClientFile — GET /projects/{id}/repository/files/{esc-path}:
// cesta s "/" escapovaná, ref default HEAD, base64 obsah dekódovaný do
// kompaktného výstupu (file_path | size + obsah).
func TestGitLabSearchClientFile(t *testing.T) {
	raw := "apiVersion: v1\nkind: ConfigMap\n"
	b64 := base64.StdEncoding.EncodeToString([]byte(raw))
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `{
	  "file_path": "deploy/base/main.yaml",
	  "size": `+strconv.Itoa(len(raw))+`, 
	  "encoding": "base64",
	  "content": "`+b64+`"
	}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.File(context.Background(), "42", "deploy/base/main.yaml", "")
	if err != nil {
		t.Fatalf("File error: %v", err)
	}
	if got := s.esc(); got != "/api/v4/projects/42/repository/files/deploy%2Fbase%2Fmain.yaml" {
		t.Fatalf("escaped path = %q, očakávam /api/v4/projects/42/repository/files/deploy%%2Fbase%%2Fmain.yaml", got)
	}
	if got := s.query().Get("ref"); got != "HEAD" {
		t.Fatalf("ref = %q, očakávam HEAD (default vetva)", got)
	}
	if !strings.Contains(out, "deploy/base/main.yaml | size=") {
		t.Fatalf("výstup neobsahuje hlavičku súboru:\n%s", out)
	}
	if !strings.Contains(out, "kind: ConfigMap") {
		t.Fatalf("výstup neobsahuje dekódovaný obsah:\n%s", out)
	}
}

// TestGitLabSearchClientFileRefArg — explicitný ref sa posiela v query
// (korelácia na konkrétny branch/tag/commit).
func TestGitLabSearchClientFileRefArg(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `{"file_path":"x.txt","size":1,"encoding":"base64","content":"eA=="}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	if _, err := c.File(context.Background(), "ashlin/gnothective", "x.txt", "abc123"); err != nil {
		t.Fatalf("File error: %v", err)
	}
	if got := s.query().Get("ref"); got != "abc123" {
		t.Fatalf("ref = %q, očakávam abc123", got)
	}
	if got := s.esc(); got != "/api/v4/projects/ashlin%2Fgnothective/repository/files/x.txt" {
		t.Fatalf("escaped path = %q", got)
	}
}

// TestGitLabSearchClientUnauthorizedHint — 401 → honest error s hintom na
// GITLAB_PAT (S4b: PAT chýba/neplatný; anonymný prístup vracia
// prázdny zoznam, ale súkromné projekty vyžadujú PAT).
func TestGitLabSearchClientUnauthorizedHint(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusUnauthorized, `{"message":"401 Unauthorized"}`)
	c := NewGitLabSearchClient(s.srv.URL, "", nil)

	_, err := c.Projects(context.Background(), "x", 10)
	if err == nil {
		t.Fatal("401 → očakávam honest error")
	}
	for _, want := range []string{"401", "GITLAB_PAT"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestGitLabSearchClientEmptyProjects — prázdne pole (žiadne výsledky) =
// normálny prázdny výsledok (""), nie chyba.
func TestGitLabSearchClientEmptyProjects(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.Projects(context.Background(), "nic", 10)
	if err != nil {
		t.Fatalf("prázdny výsledok musí byť \"\", nie chyba: %v", err)
	}
	if out != "" {
		t.Fatalf("out = %q, očakávam prázdny", out)
	}
}

// TestGitLabSearchClientStatusErrorGenericTruncation — ne-401 status (502)
// s telom nad 512 B: generic honest error vetva + bounded výrez tela (S6
// doplnenie — nový kód ≥80 % per funkcia).
func TestGitLabSearchClientStatusErrorGenericTruncation(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusBadGateway, strings.Repeat("y", 600))
	c := NewGitLabSearchClient(s.srv.URL, "", nil)

	_, err := c.Projects(context.Background(), "", 10)
	if err == nil {
		t.Fatal("502 → očakávam honest error")
	}
	for _, want := range []string{"502", "gitlab projects"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
	if !strings.Contains(err.Error(), strings.Repeat("y", 512)) || strings.Contains(err.Error(), strings.Repeat("y", 513)) {
		t.Fatalf("error excerpt nebol orezaný presne na 512 B: %q", err.Error())
	}
}

// TestGitLabSearchClientFileFallbackAndEmptyContent — file_path prázdny v
// odpovedi → fallback na požadovanú path (gitLabOrDash empty vetva) a prázdny
// base64 content → len hlavička "path | size=N" bez obsahových riadkov.
func TestGitLabSearchClientFileFallbackAndEmptyContent(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `{"file_path":"","size":7,"encoding":"base64","content":""}`)
	c := NewGitLabSearchClient(s.srv.URL, "glpat-dummy", nil)

	out, err := c.File(context.Background(), "group/proj", "internal/app.go", "")
	if err != nil {
		t.Fatalf("File error: %v", err)
	}
	if out != "internal/app.go | size=7" {
		t.Fatalf("out = %q, očakávam fallback hlavičku bez obsahu", out)
	}
}

// TestGitLabPageSizeClampBranches — limit ≤0 → default (obsQueryDefaultLimit);
// limit > maximum → 100 (GitLab per_page maximum; S6 coverage vetiev).
func TestGitLabPageSizeClampBranches(t *testing.T) {
	if got := gitLabPageSize(0); got != obsQueryDefaultLimit {
		t.Fatalf("gitLabPageSize(0) = %d, čakám default %d", got, obsQueryDefaultLimit)
	}
	if got := gitLabPageSize(gitLabMaxPageSize + 50); got != gitLabMaxPageSize {
		t.Fatalf("gitLabPageSize(%d) = %d, čakám maximum %d", gitLabMaxPageSize+50, got, gitLabMaxPageSize)
	}
}

// TestGitLabSearchClientSearchIssues — GET /projects/{esc}/issues?search=&per_page=
// s PRIVATE-TOKEN headerom; kompaktné riadky "#iid | state | title | web_url |
// labels" (labels join ",", prázdne hodnoty → "-", title na jeden riadok).
func TestGitLabSearchClientSearchIssues(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[
	  {"iid": 180, "title": "GitLab nástroje (T-933)", "state": "opened",
	   "web_url": "https://github.com/InnovAIte-Slovakia/wp6-gnothective/-/issues/180",
	   "labels": ["phase::4", "domain::ingest"]},
	  {"iid": 7, "title": "  multi\n  line  ", "state": "closed",
	   "web_url": "https://github.com/InnovAIte-Slovakia/wp6-gnothective/-/issues/7", "labels": []}
	]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.SearchIssues(context.Background(), "ashlin/gnothective", "nastroje", 50)
	if err != nil {
		t.Fatalf("SearchIssues error: %v", err)
	}
	if got := s.esc(); got != "/api/v4/projects/ashlin%2Fgnothective/issues" {
		t.Fatalf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/issues", got)
	}
	q := s.query()
	if q.Get("search") != "nastroje" || q.Get("per_page") != "50" {
		t.Fatalf("query = %v, očakávam search=nastroje per_page=50", q)
	}
	if got := s.token(); got != "pat-dummy" {
		t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
	}
	for _, want := range []string{
		"#180 | opened | GitLab nástroje (T-933) | https://github.com/InnovAIte-Slovakia/wp6-gnothective/-/issues/180 | phase::4,domain::ingest",
		"#7 | closed | multi line | https://github.com/InnovAIte-Slovakia/wp6-gnothective/-/issues/7 | -",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
}

// TestGitLabSearchClientSearchIssuesEmpty — prázdne pole = normálny prázdny
// výsledok ("", nie chyba).
func TestGitLabSearchClientSearchIssuesEmpty(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.SearchIssues(context.Background(), "42", "nic", 10)
	if err != nil || out != "" {
		t.Fatalf("prázdny výsledok = (%q, %v), očakávam prázdny reťazec bez chyby", out, err)
	}
}

// TestGitLabSearchClientSearchIssuesError — 404 → honest error menujúci
// operáciu (gitlab issues) a status (issues search neexistujúceho projektu).
func TestGitLabSearchClientSearchIssuesError(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusNotFound, `{"message":"404 Project Not Found"}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.SearchIssues(context.Background(), "42", "x", 10)
	if err == nil {
		t.Fatal("404 → očakávam honest error")
	}
	for _, want := range []string{"404", "gitlab issues"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestGitLabSearchClientJobTrace — GET /projects/{esc}/jobs/{id}/trace (plain
// text telo; trailing newline orezaný; PRIVATE-TOKEN header). requirement
// pred telo pribudol štruktúrovaný failure_summary header (exit kód + terminálna
// chyba z reálneho formátu runnera).
func TestGitLabSearchClientJobTrace(t *testing.T) {
	s := newGitLabStub(t)
	const body = "Running with gitlab-runner 18.5.1\nERROR: Job failed: exit code 1"
	s.respond(http.StatusOK, body+"\n")
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.JobTrace(context.Background(), "ashlin/gnothective", "12345")
	if err != nil {
		t.Fatalf("JobTrace error: %v", err)
	}
	if got := s.esc(); got != "/api/v4/projects/ashlin%2Fgnothective/jobs/12345/trace" {
		t.Fatalf("escaped path = %q", got)
	}
	if got := s.token(); got != "pat-dummy" {
		t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
	}
	wantHeader := `[failure_summary exit_code=1 last_error_block="ERROR: Job failed: exit code 1" trace_bytes=` +
		strconv.Itoa(len(body)) + `]`
	if !strings.HasPrefix(out, wantHeader+"\n") {
		t.Fatalf("failure_summary header = %q, očakávam %q", strings.SplitN(out, "\n", 2)[0], wantHeader)
	}
	if got := strings.SplitN(out, "\n", 2)[1]; got != body {
		t.Fatalf("trace výstup = %q (trailing newline orezaný, telo bez orezania)", got)
	}
}

// TestGitLabSearchClientJobTraceTruncated — telo nad gitLabJobTraceMaxRunes sa
// tail-keep oreže (hlavička pomenúva smer; CI pád je na konci logu). Issue
// requirement: tail-keep budget 8192 ostáva, header pribudol PRED excerpt hlavičku.
func TestGitLabSearchClientJobTraceTruncated(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, strings.Repeat("x", gitLabJobTraceMaxRunes+100))
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	out, err := c.JobTrace(context.Background(), "42", "7")
	if err != nil {
		t.Fatalf("JobTrace error: %v", err)
	}
	if got := strings.SplitN(out, "\n", 2)[0]; got != "[failure_summary trace_bytes="+strconv.Itoa(gitLabJobTraceMaxRunes+100)+"]" {
		t.Fatalf("failure_summary (bez terminálnej chyby) = %q", got)
	}
	wantHeader := "[excerpt truncated: shown last " + strconv.Itoa(gitLabJobTraceMaxRunes) +
		" of " + strconv.Itoa(gitLabJobTraceMaxRunes+100) + " runes, first 100 trimmed]"
	if !strings.Contains(out, "\n"+wantHeader+"\n") {
		t.Fatalf("chýba hlavička tail-keep orezania:\n%s", out[:200])
	}
	body := out[strings.Index(out, wantHeader)+len(wantHeader)+1:]
	if strings.Count(body, "x") != gitLabJobTraceMaxRunes {
		t.Fatalf("počet držaných znakov = %d, očakávam %d", strings.Count(body, "x"), gitLabJobTraceMaxRunes)
	}
}

// TestGitLabSearchClientJobTraceError — 404 (neexistujúci job) → honest error
// menujúci operáciu (gitlab job trace) a status.
func TestGitLabSearchClientJobTraceError(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusNotFound, `{"message":"404 Not Found"}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.JobTrace(context.Background(), "42", "999")
	if err == nil {
		t.Fatal("404 → očakávam honest error")
	}
	for _, want := range []string{"404", "gitlab job trace"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestGitLabSearchClientCreateIssue — POST /projects/{esc}/issues s
// PRIVATE-TOKEN headerom, Content-Type application/json a JSON telom
// {title, description, labels (comma-joined)}; 201 odpoveď parsovaná do
// gitLabIssue (requirement S3).
func TestGitLabSearchClientCreateIssue(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusCreated, `{
	  "iid": 181, "title": "Nová issue", "state": "opened",
	  "web_url": "https://github.com/InnovAIte-Slovakia/wp6-gnothective/-/issues/181",
	  "labels": ["phase::4", "domain::ingest"]
	}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	iss, err := c.CreateIssue(context.Background(), "ashlin/gnothective", "Nová issue",
		"Popis issue", []string{"phase::4", "domain::ingest"})
	if err != nil {
		t.Fatalf("CreateIssue error: %v", err)
	}
	if got := s.method(); got != http.MethodPost {
		t.Fatalf("method = %q, očakávam POST", got)
	}
	if got := s.esc(); got != "/api/v4/projects/ashlin%2Fgnothective/issues" {
		t.Fatalf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/issues", got)
	}
	if got := s.token(); got != "pat-dummy" {
		t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
	}
	if got := s.contentType(); got != "application/json" {
		t.Fatalf("Content-Type = %q, očakávam application/json", got)
	}
	var sent struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Labels      string `json:"labels"`
	}
	if uerr := json.Unmarshal([]byte(s.reqBody()), &sent); uerr != nil {
		t.Fatalf("telo požiadavky nie je JSON: %v\n%s", uerr, s.reqBody())
	}
	if sent.Title != "Nová issue" || sent.Description != "Popis issue" ||
		sent.Labels != "phase::4,domain::ingest" {
		t.Fatalf("telo = %+v, očakávam title/description/labels comma-joined", sent)
	}
	if iss.IID != 181 || iss.State != "opened" || len(iss.Labels) != 2 {
		t.Fatalf("parsovaná odpoveď = %+v, očakávam iid=181 state=opened 2 labely", iss)
	}
	if !strings.Contains(iss.WebURL, "/issues/181") {
		t.Fatalf("web_url = %q, očakávam .../issues/181", iss.WebURL)
	}
	if got := s.hitCount(); got != 1 {
		t.Fatalf("počet requestov = %d, očakávam 1", got)
	}
}

// TestGitLabSearchClientCreateIssueTitleTooLong — title 256 B → honest error
// (ErrGitLabIssueBounds) a ŽIADNY HTTP request: bounds sa kontrolujú
// client-side pred odoslaním (requirement S3, AK-4).
func TestGitLabSearchClientCreateIssueTitleTooLong(t *testing.T) {
	s := newGitLabStub(t)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.CreateIssue(context.Background(), "42",
		strings.Repeat("t", gitLabIssueTitleMaxBytes+1), "popis", nil)
	if !errors.Is(err, ErrGitLabIssueBounds) {
		t.Fatalf("err = %v, očakávam ErrGitLabIssueBounds", err)
	}
	if got := s.hitCount(); got != 0 {
		t.Fatalf("počet requestov = %d, očakávam 0 (bounds pred odoslaním)", got)
	}
}

// TestGitLabSearchClientCreateIssueTitleBoundary — title presne 255 B prejde
// na server (hranica je ≤).
func TestGitLabSearchClientCreateIssueTitleBoundary(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusCreated, `{"iid":181,"title":"x","state":"opened","web_url":"https://x/issues/181","labels":[]}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	if _, err := c.CreateIssue(context.Background(), "42",
		strings.Repeat("t", gitLabIssueTitleMaxBytes), "popis", nil); err != nil {
		t.Fatalf("title presne %d B musí prejsť: %v", gitLabIssueTitleMaxBytes, err)
	}
	if got := s.hitCount(); got != 1 {
		t.Fatalf("počet requestov = %d, očakávam 1 (presná hranica prejde)", got)
	}
}

// TestGitLabSearchClientCreateIssueDescriptionTooLong — description 16385 B →
// honest error (ErrGitLabIssueBounds) a žiadny HTTP request.
func TestGitLabSearchClientCreateIssueDescriptionTooLong(t *testing.T) {
	s := newGitLabStub(t)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.CreateIssue(context.Background(), "42", "title",
		strings.Repeat("d", gitLabIssueDescMaxBytes+1), nil)
	if !errors.Is(err, ErrGitLabIssueBounds) {
		t.Fatalf("err = %v, očakávam ErrGitLabIssueBounds", err)
	}
	if got := s.hitCount(); got != 0 {
		t.Fatalf("počet requestov = %d, očakávam 0 (bounds pred odoslaním)", got)
	}
}

// TestGitLabSearchClientCreateIssueDescriptionBoundary — description presne
// 16384 B (16 KB) prejde na server (hranica je ≤).
func TestGitLabSearchClientCreateIssueDescriptionBoundary(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusCreated, `{"iid":181,"title":"x","state":"opened","web_url":"https://x/issues/181","labels":[]}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	if _, err := c.CreateIssue(context.Background(), "42", "title",
		strings.Repeat("d", gitLabIssueDescMaxBytes), nil); err != nil {
		t.Fatalf("description presne %d B musí prejsť: %v", gitLabIssueDescMaxBytes, err)
	}
	if got := s.hitCount(); got != 1 {
		t.Fatalf("počet requestov = %d, očakávam 1 (presná hranica prejde)", got)
	}
}

// TestGitLabSearchClientCreateIssueBadRequest — 400 (GitLab validácia) →
// generic gitLabStatusError mapping (status + operácia + výrez tela).
func TestGitLabSearchClientCreateIssueBadRequest(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusBadRequest, `{"message":{"title":["is too long"]}}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.CreateIssue(context.Background(), "42", "t", "d", nil)
	if err == nil {
		t.Fatal("400 → očakávam honest error")
	}
	for _, want := range []string{"400", "gitlab create issue"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestGitLabSearchClientCreateIssueForbidden — 403 (PAT bez write scope) →
// honest error so statusom a operáciou.
func TestGitLabSearchClientCreateIssueForbidden(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusForbidden, `{"message":"403 Forbidden"}`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.CreateIssue(context.Background(), "42", "t", "d", nil)
	if err == nil {
		t.Fatal("403 → očakávam honest error")
	}
	for _, want := range []string{"403", "gitlab create issue"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestGitLabSearchClientCreateIssueDecodeError — 201 s ne-JSON telom → honest
// decode error (odpoveď sa nesmie ticho zahodiť).
func TestGitLabSearchClientCreateIssueDecodeError(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusCreated, `nie-json`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	_, err := c.CreateIssue(context.Background(), "42", "t", "d", nil)
	if err == nil {
		t.Fatal("nevalidný JSON v 201 → očakávam decode error")
	}
	for _, want := range []string{"gitlab create issue", "decode"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// TestGitLabSearchClientIssuesByLabel — GET /projects/{esc}/issues?labels=
// (requirement S3, idempotency guard): labels query param je URL-encoded
// (dvojbodka markera gnothective-investigation:<id> prežije encoding — raw
// query nesie %3A a dekódovaná hodnota je presná), search param sa NEposiela;
// PRIVATE-TOKEN na drôte; odpoveď → []GitLabIssueRef (iid + web_url).
func TestGitLabSearchClientIssuesByLabel(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[{"iid":42,"title":"existing","state":"opened","web_url":"https://gitlab.example/i/42","labels":["gnothective-investigation:inv-1"]}]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	const label = "gnothective-investigation:inv-1"
	refs, err := c.IssuesByLabel(context.Background(), "ashlin/gnothective", label, 1)
	if err != nil {
		t.Fatalf("IssuesByLabel error: %v", err)
	}
	if got := s.esc(); got != "/api/v4/projects/ashlin%2Fgnothective/issues" {
		t.Fatalf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/issues", got)
	}
	if got := s.query().Get("labels"); got != label {
		t.Fatalf("labels = %q, očakávam %q (dvojbodka musí prežiť dekódovanie)", got, label)
	}
	if raw := s.rawQuery(); !strings.Contains(raw, "labels=gnothective-investigation%3A") {
		t.Fatalf("raw query = %q, očakávam URL-encoded labels s %%3A (dvojbodka encodovaná)", raw)
	}
	if got := s.query().Get("search"); got != "" {
		t.Fatalf("search = %q, očakávam prázdny (guard filtruje len labelom)", got)
	}
	if got := s.token(); got != "pat-dummy" {
		t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
	}
	if len(refs) != 1 || refs[0].IID != 42 || refs[0].WebURL != "https://gitlab.example/i/42" {
		t.Fatalf("refs = %+v, očakávam [{42 https://gitlab.example/i/42}]", refs)
	}
}

// TestGitLabSearchClientIssuesByLabelEmptyAndError — prázdny zoznam → prázdne
// refs (normálny stav guardu: žiadna existujúca issue → create cesta); 500 →
// honest error so statusom a operáciou (guard NESMIE ticho obísť — žiadny
// create bez overenia).
func TestGitLabSearchClientIssuesByLabelEmptyAndError(t *testing.T) {
	s := newGitLabStub(t)
	s.respond(http.StatusOK, `[]`)
	c := NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil)

	refs, err := c.IssuesByLabel(context.Background(), "42", "gnothective-investigation:x", 1)
	if err != nil {
		t.Fatalf("prázdny zoznam → err = %v, očakávam nil", err)
	}
	if len(refs) != 0 {
		t.Fatalf("refs = %v, očakávam prázdne", refs)
	}

	s.respond(http.StatusInternalServerError, `{"message":"500"}`)
	_, err = c.IssuesByLabel(context.Background(), "42", "gnothective-investigation:x", 1)
	if err == nil {
		t.Fatal("500 → očakávam honest error")
	}
	for _, want := range []string{"500", "gitlab issues by label"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, očakávam obsahovať %q", err.Error(), want)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
