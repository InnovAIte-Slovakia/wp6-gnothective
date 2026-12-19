package main

// requirement S4b: gitlab_code_search handler mcpToolsRunnera — routing na
// ingest.GitLabSearchClient (reálne cesty /projects[?search=],
// /projects/{id}/search?scope=blobs, /projects/{id}/repository/files/{path};
// PRIVATE-TOKEN header z GITLAB_PAT), nil-seam honest error ("gitlab source not
// configured (nil client)"), arg kontrakt (action projects|search|file),
// env-gated advertisement (nil klient → nástroj sa NEinzeruje, AK-7) a
// tool_call event {tool, ok, investigation_id}. Offline (httptest fake GitLab,
// žiadna sieť).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
)

// TestMCPToolsRunnerGitLabProjectsRoutes — gitlab_code_search action=projects
// → GET /projects?search= s PRIVATE-TOKEN headerom, kompaktný výstup +
// tool_call event.
func TestMCPToolsRunnerGitLabProjectsRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/projects" {
			t.Fatalf("gitlab path = %q, očakávam /api/v4/projects", r.URL.Path)
		}
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "pat-dummy" {
			t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
		}
		if got := r.URL.Query().Get("search"); got != "gnothective" {
			t.Fatalf("search = %q, očakávam gnothective", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":42,"path_with_namespace":"ashlin/gnothective"}]`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-gitlab",
		gitlabObs: ingest.NewGitLabSearchClient(srv.URL, "pat-dummy", nil)}

	result, err := r.Run(context.Background(), toolGitLabCodeSearch, map[string]any{"action": "projects", "search": "gnothective"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "42 | ashlin/gnothective") {
		t.Fatalf("result neobsahuje očakávaný riadok:\n%s", result)
	}
	e, ok := findInfo(cl, "tool_call")
	if !ok {
		t.Fatal("tool_call event nezalogovaný pre gitlab_code_search")
	}
	if e.kv["tool"] != toolGitLabCodeSearch || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-gitlab" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-gitlab", e.kv, toolGitLabCodeSearch)
	}
}

// TestMCPToolsRunnerGitLabBlobSearchRoutes — action=search → blob search
// (scope=blobs) na /projects/{esc}/search.
func TestMCPToolsRunnerGitLabBlobSearchRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/api/v4/projects/ashlin%2Fgnothective/search" {
			t.Fatalf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/search", got)
		}
		if r.URL.Query().Get("scope") != "blobs" {
			t.Fatalf("scope = %q, očakávam blobs", r.URL.Query().Get("scope"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"path":"internal/core/loop.go","data":"func Run() {","startline":42}]`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-gitlabs",
		gitlabObs: ingest.NewGitLabSearchClient(srv.URL, "pat-dummy", nil)}

	result, err := r.Run(context.Background(), toolGitLabCodeSearch,
		map[string]any{"action": "search", "project": "ashlin/gnothective", "search": "needle"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "internal/core/loop.go:42 | func Run() {") {
		t.Fatalf("result neobsahuje očakávaný blob riadok:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerGitLabFileRoutes — action=file → fetch konkrétneho súboru
// (base64 dekódovaný obsah vo výstupe).
func TestMCPToolsRunnerGitLabFileRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/api/v4/projects/42/repository/files/deploy%2Fbase%2Fmain.yaml" {
			t.Fatalf("escaped path = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"file_path":"deploy/base/main.yaml","size":11,"encoding":"base64","content":"a2luZDogQ29uZmlnTWFw"}`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-gitlabf",
		gitlabObs: ingest.NewGitLabSearchClient(srv.URL, "pat-dummy", nil)}

	result, err := r.Run(context.Background(), toolGitLabCodeSearch,
		map[string]any{"action": "file", "project": "42", "path": "deploy/base/main.yaml"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "kind: ConfigMap") {
		t.Fatalf("result neobsahuje dekódovaný obsah súboru:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerGitLabIssuesRoutes — action=issues (requirement S4) → GET
// /projects/{esc}/issues?search= s PRIVATE-TOKEN, kompaktný zoznam issues.
func TestMCPToolsRunnerGitLabIssuesRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/api/v4/projects/ashlin%2Fgnothective/issues" {
			t.Fatalf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/issues", got)
		}
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "pat-dummy" {
			t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
		}
		if got := r.URL.Query().Get("search"); got != "PAT" {
			t.Fatalf("search = %q, očakávam PAT", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"iid":180,"title":"GitLab nástroje","state":"opened","web_url":"https://gitlab.example/i/180","labels":["phase::4"]}]`))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-gitlabi",
		gitlabObs: ingest.NewGitLabSearchClient(srv.URL, "pat-dummy", nil)}

	result, err := r.Run(context.Background(), toolGitLabCodeSearch,
		map[string]any{"action": "issues", "project": "ashlin/gnothective", "search": "PAT"})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "#180 | opened | GitLab nástroje | https://gitlab.example/i/180 | phase::4") {
		t.Fatalf("result neobsahuje očakávaný issues riadok:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerGitLabJobTraceRoutes — action=job_trace (requirement S4) → GET
// /projects/{id}/jobs/{job_id}/trace; job_id číslo (JSON decode → float64) sa
// na drôte objaví v ceste.
func TestMCPToolsRunnerGitLabJobTraceRoutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/api/v4/projects/42/jobs/777/trace" {
			t.Fatalf("escaped path = %q, očakávam /api/v4/projects/42/jobs/777/trace", got)
		}
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "pat-dummy" {
			t.Fatalf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
		}
		_, _ = w.Write([]byte("step_script\nERROR: job failed: exit code 1\n"))
	}))
	defer srv.Close()

	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-gitlabt",
		gitlabObs: ingest.NewGitLabSearchClient(srv.URL, "pat-dummy", nil)}

	result, err := r.Run(context.Background(), toolGitLabCodeSearch,
		map[string]any{"action": "job_trace", "project": "42", "job_id": float64(777)})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if !strings.Contains(result, "ERROR: job failed: exit code 1") {
		t.Fatalf("result neobsahuje trace riadok:\n%s", result)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerGitLabArgs — arg kontrakt pred akýmkoľvek HTTP callom:
// chýbajúci action menuje "action"; neznámy action menuje hodnotu; blob search
// bez search menuje "search".
func TestMCPToolsRunnerGitLabArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-gitlaba",
		gitlabObs: ingest.NewGitLabSearchClient("http://127.0.0.1:1", "", nil)}
	ctx := context.Background()

	if _, err := r.Run(ctx, toolGitLabCodeSearch, map[string]any{}); err == nil || !strings.Contains(err.Error(), "action") {
		t.Fatalf("chýbajúci action → err = %v, očakávam zmienku o action", err)
	}
	if _, err := r.Run(ctx, toolGitLabCodeSearch, map[string]any{"action": "nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("neznámy action → err = %v, očakávam zmienku o nope", err)
	}
	if _, err := r.Run(ctx, toolGitLabCodeSearch, map[string]any{"action": "search", "project": "x"}); err == nil || !strings.Contains(err.Error(), "search") {
		t.Fatalf("blob search bez search → err = %v, očakávam zmienku o search", err)
	}
	if _, err := r.Run(ctx, toolGitLabCodeSearch, map[string]any{"action": "issues", "project": "x"}); err == nil || !strings.Contains(err.Error(), "search") {
		t.Fatalf("issues bez search → err = %v, očakávam zmienku o search", err)
	}
	if _, err := r.Run(ctx, toolGitLabCodeSearch, map[string]any{"action": "job_trace", "project": "x", "job_id": "abc"}); err == nil || !strings.Contains(err.Error(), "job_id") {
		t.Fatalf("job_trace s nečíselným job_id → err = %v, očakávam zmienku o job_id", err)
	}
	if _, err := r.Run(ctx, toolGitLabCodeSearch, map[string]any{"action": "job_trace", "project": "x"}); err == nil || !strings.Contains(err.Error(), "job_id") {
		t.Fatalf("job_trace bez job_id → err = %v, očakávam zmienku o job_id", err)
	}
}

// TestMCPToolsRunnerGitLabNilClientHonestError — nil gitlab klient → honest
// nil-seam error per-tool pinned tvarom ("gitlab source not configured"), NIE
// panic (parita s loki/prom/tempo/orbit/harbor/argocd; samostatný text).
func TestMCPToolsRunnerGitLabNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-gitlabnil"}
	const want = "gitlab source not configured (nil client); gitlab_code_search"
	for _, action := range []string{"projects", "issues", "job_trace"} {
		_, err := r.Run(context.Background(), toolGitLabCodeSearch, map[string]any{"action": action})
		if err == nil {
			t.Fatalf("nil klient (action=%s) → očakávam honest error", action)
		}
		if err.Error() != want {
			t.Fatalf("nil err (action=%s) = %q, očakávam %q", action, err.Error(), want)
		}
	}
}

// TestGitLabForEmptyNil — prázdna/blank GITLAB_API_BASE → nil klient
// (nil-seam + env-gated advertisement); neprázdna → klient (PAT je nepovinný
// na transporte — anonymný read verejných projektov).
func TestGitLabForEmptyNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		if got := gitlabFor(blank, "pat"); got != nil {
			t.Fatalf("gitlabFor(%q) = %v, očakávam nil", blank, got)
		}
	}
	if got := gitlabFor("https://gitlab.example.com/api/v4", "pat-dummy"); got == nil {
		t.Fatal("neprázdna baseURL → očakávam klienta")
	}
}

// TestEnvGatedToolClientsConfigured_GitLab — AK-7 wiring: gitlab-only → presne
// {gitlab_code_search}; harbor+argocd+gitlab → všetky tri mená (množina je
// build-all-present, nie single-entry).
func TestEnvGatedToolClientsConfigured_GitLab(t *testing.T) {
	e := &investigationExecutor{}
	e.gitlabObs = ingest.NewGitLabSearchClient("http://gitlab.test", "", nil)
	got := e.envGatedToolClientsConfigured()
	if len(got) != 1 || !got[toolGitLabCodeSearch] {
		t.Fatalf("s gitlab klientom = %v, čakám presne {%s:true}", got, toolGitLabCodeSearch)
	}
	e.harborObs = ingest.NewHarborClient("http://harbor.test", "", nil)
	e.argocdObs = ingest.NewArgoCDClient("http://argocd.test", "", nil)
	got = e.envGatedToolClientsConfigured()
	if len(got) != 3 || !got[toolGitLabCodeSearch] || !got[toolHarborApi] || !got[toolArgoCDApi] {
		t.Fatalf("s harbor+argocd+gitlab klientmi = %v, čakám presne 3 mená", got)
	}
}

// findWarn — nájde prvý Warn event daného msg (mirror findInfo; captureLogger
// warns).
func findWarn(c *captureLogger, msg string) (kvEntry, bool) {
	for _, e := range c.warns {
		if e.msg == msg {
			return e, true
		}
	}
	return kvEntry{}, false
}

// gitLabCreateIssueStub — stub pre create-issue tok: GET (guard) vracia
// guardBody (default prázdny zoznam), POST zachytí telo a vráti 201 s iid 42;
// počítadlá guards/creates sú atomické (handler beží v server goroutine).
type gitLabCreateIssueStub struct {
	srv      *httptest.Server
	guards   atomic.Int32
	creates  atomic.Int32
	postBody atomic.Value // string
}

func newGitLabCreateIssueStub(t *testing.T, guardBody, createdBody string) *gitLabCreateIssueStub {
	t.Helper()
	s := &gitLabCreateIssueStub{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != "/api/v4/projects/ashlin%2Fgnothective/issues" {
			t.Errorf("escaped path = %q, očakávam /api/v4/projects/ashlin%%2Fgnothective/issues", got)
		}
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "pat-dummy" {
			t.Errorf("PRIVATE-TOKEN = %q, očakávam pat-dummy", got)
		}
		switch r.Method {
		case http.MethodGet:
			s.guards.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(guardBody))
		case http.MethodPost:
			s.creates.Add(1)
			raw, _ := io.ReadAll(r.Body)
			s.postBody.Store(string(raw))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(createdBody))
		default:
			t.Errorf("nečakaná metóda %s", r.Method)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// TestMCPToolsRunnerGitLabCreateIssueRoutes — gitlab_create_issue (requirement S3)
// happy path: guard GET /issues?labels=<marker> (žiadna existujúca) → POST
// /issues s titulom "[gnothective] …", merged labelmi (marker label!) a
// footerom investigation_id; 201 → output "created issue #iid: url"; audit_log
// riadok per create (subject=investigation, role=analyze, endpoint=web_url,
// mutation=create_issue, sha256 hash); tool_call event ok=true; presne 1
// guard + 1 create request.
func TestMCPToolsRunnerGitLabCreateIssueRoutes(t *testing.T) {
	s := newGitLabCreateIssueStub(t, `[]`,
		`{"iid":42,"state":"opened","web_url":"https://gitlab.example/ashlin/gnothective/-/issues/42","labels":[]}`)

	audit := &fakeAuditRepository{}
	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-create",
		gitlabObs: ingest.NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil), audit: audit}

	result, err := r.Run(context.Background(), toolGitLabCreateIssue, map[string]any{
		"project": "ashlin/gnothective", "title": "Disk tlak na n1", "description": "root cause popis", "labels": "ops",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	const wantResult = "created issue #42: https://gitlab.example/ashlin/gnothective/-/issues/42"
	if result != wantResult {
		t.Fatalf("result = %q, očakávam %q", result, wantResult)
	}
	if s.guards.Load() != 1 || s.creates.Load() != 1 {
		t.Fatalf("guards=%d creates=%d, očakávam 1/1", s.guards.Load(), s.creates.Load())
	}

	var sent struct{ Title, Description, Labels string }
	if err := json.Unmarshal([]byte(s.postBody.Load().(string)), &sent); err != nil {
		t.Fatalf("POST telo nie je JSON: %v (%s)", err, s.postBody.Load())
	}
	if sent.Title != "[gnothective] Disk tlak na n1" {
		t.Fatalf("title = %q, očakávam [gnothective] prefix", sent.Title)
	}
	if sent.Description != "root cause popis\n\n---\ninvestigation_id: inv-create\n" {
		t.Fatalf("description = %q, očakávam footer s investigation_id", sent.Description)
	}
	if sent.Labels != "gnothective,investigation,ops,gnothective-investigation:inv-create" {
		t.Fatalf("labels = %q, očakávam defaulty + agent + marker", sent.Labels)
	}

	if audit.createCalls != 1 {
		t.Fatalf("audit create calls=%d, očakávam 1", audit.createCalls)
	}
	row := audit.createArg
	if row.Subject != "inv-create" || row.Role != "analyze" || row.Mutation != "create_issue" ||
		row.Endpoint != "https://gitlab.example/ashlin/gnothective/-/issues/42" || row.Email != "" {
		t.Fatalf("audit row = %+v, očakávam subject/role/endpoint/mutation podľa S3", row)
	}
	if !strings.HasPrefix(row.PayloadHash, "sha256:") || len(row.PayloadHash) != len("sha256:")+64 {
		t.Fatalf("payload_hash = %q, očakávam sha256:<64 hex>", row.PayloadHash)
	}
	if row.Ts.IsZero() {
		t.Fatal("audit row bez ts")
	}

	e, ok := findInfo(cl, "tool_call")
	if !ok || e.kv["tool"] != toolGitLabCreateIssue || e.kv["ok"] != true || e.kv["investigation_id"] != "inv-create" {
		t.Fatalf("tool_call kv = %v, očakávam tool=%s ok=true inv=inv-create", e.kv, toolGitLabCreateIssue)
	}
}

// TestMCPToolsRunnerGitLabCreateIssueIdempotencyGuard — existujúca issue s
// marker labelom → vráti existing iid+URL, POST sa NEVYKONÁ (create counter 0)
// a audit row sa NEpíše (audit_log len per successful create; žiadna mutácia).
func TestMCPToolsRunnerGitLabCreateIssueIdempotencyGuard(t *testing.T) {
	s := newGitLabCreateIssueStub(t,
		`[{"iid":7,"state":"opened","web_url":"https://gitlab.example/i/7","labels":["gnothective-investigation:inv-dup"]}]`,
		`{"iid":999,"state":"opened","web_url":"https://gitlab.example/i/999","labels":[]}`)

	audit := &fakeAuditRepository{}
	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-dup",
		gitlabObs: ingest.NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil), audit: audit}

	result, err := r.Run(context.Background(), toolGitLabCreateIssue, map[string]any{
		"project": "ashlin/gnothective", "title": "Duplicitná investigácia",
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	const wantResult = "existing issue #7: https://gitlab.example/i/7 (idempotency guard — no new issue created)"
	if result != wantResult {
		t.Fatalf("result = %q, očakávam %q", result, wantResult)
	}
	if s.creates.Load() != 0 {
		t.Fatalf("creates=%d, očakávam 0 (idempotency guard zabránil create)", s.creates.Load())
	}
	if audit.createCalls != 0 {
		t.Fatalf("audit create calls=%d, očakávam 0 (žiadna mutácia)", audit.createCalls)
	}
	if e, ok := findInfo(cl, "tool_call"); !ok || e.kv["ok"] != true {
		t.Fatalf("tool_call kv = %v (ok), očakávam ok=true", e.kv)
	}
}

// TestMCPToolsRunnerGitLabCreateIssueGuards — titul už s [gnothective]
// prefixom sa NEzdvojí; labely: JSON pole + dedup (defaulty sa neopakujú);
// prázdny description → footer-only telo.
func TestMCPToolsRunnerGitLabCreateIssueGuards(t *testing.T) {
	s := newGitLabCreateIssueStub(t, `[]`,
		`{"iid":43,"state":"opened","web_url":"https://gitlab.example/i/43","labels":[]}`)
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-guards",
		gitlabObs: ingest.NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil), audit: &fakeAuditRepository{}}

	if _, err := r.Run(context.Background(), toolGitLabCreateIssue, map[string]any{
		"project": "ashlin/gnothective", "title": "[gnothective] Už prefixed",
		"labels": []any{"gnothective", "ops"}, "description": "",
	}); err != nil {
		t.Fatalf("Run error: %v", err)
	}

	var sent struct{ Title, Description, Labels string }
	if err := json.Unmarshal([]byte(s.postBody.Load().(string)), &sent); err != nil {
		t.Fatalf("POST telo nie je JSON: %v", err)
	}
	if sent.Title != "[gnothective] Už prefixed" {
		t.Fatalf("title = %q, očakávam bez zdvojenia prefixu", sent.Title)
	}
	if sent.Labels != "gnothective,investigation,ops,gnothective-investigation:inv-guards" {
		t.Fatalf("labels = %q, očakávam dedup (gnothective sa neopakuje)", sent.Labels)
	}
	if sent.Description != "---\ninvestigation_id: inv-guards\n" {
		t.Fatalf("description = %q, očakávam footer-only", sent.Description)
	}
}

// TestMCPToolsRunnerGitLabCreateIssueArgs — arg kontrakt pred akýmkoľvek HTTP
// callom: chýbajúci project/title menuje key; nevalidný typ labels menuje key.
func TestMCPToolsRunnerGitLabCreateIssueArgs(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-args",
		gitlabObs: ingest.NewGitLabSearchClient("http://127.0.0.1:1", "", nil)}
	ctx := context.Background()

	if _, err := r.Run(ctx, toolGitLabCreateIssue, map[string]any{"title": "t"}); err == nil || !strings.Contains(err.Error(), "project") {
		t.Fatalf("chýbajúci project → err = %v, očakávam zmienku o project", err)
	}
	if _, err := r.Run(ctx, toolGitLabCreateIssue, map[string]any{"project": "p"}); err == nil || !strings.Contains(err.Error(), "title") {
		t.Fatalf("chýbajúci title → err = %v, očakávam zmienku o title", err)
	}
	if _, err := r.Run(ctx, toolGitLabCreateIssue, map[string]any{"project": "p", "title": "t", "labels": 42}); err == nil || !strings.Contains(err.Error(), "labels") {
		t.Fatalf("nevalidný labels typ → err = %v, očakávam zmienku o labels", err)
	}
}

// TestMCPToolsRunnerGitLabCreateIssueNilClientHonestError — nil gitlab klient
// (nevyplnené GITLAB_API_BASE) → honest nil-seam error per-tool pinned tvarom
// ("gitlab source not configured"), NIE panic.
func TestMCPToolsRunnerGitLabCreateIssueNilClientHonestError(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil, investigationID: "inv-nil"}
	_, err := r.Run(context.Background(), toolGitLabCreateIssue, map[string]any{"project": "p", "title": "t"})
	if err == nil {
		t.Fatal("nil klient → očakávam honest error")
	}
	const want = "gitlab source not configured (nil client); gitlab_create_issue"
	if err.Error() != want {
		t.Fatalf("nil err = %q, očakávam %q", err.Error(), want)
	}
}

// TestMCPToolsRunnerGitLabCreateIssueUnboundInvestigation — prázdny
// investigation_id (per-run väzba chýba) → honest error skôr než akýkoľvek
// HTTP (guard marker sa nedá postaviť; žiadny create bez idempotency väzby).
func TestMCPToolsRunnerGitLabCreateIssueUnboundInvestigation(t *testing.T) {
	r := &mcpToolsRunner{bridge: nilBridge(), log: nil,
		gitlabObs: ingest.NewGitLabSearchClient("http://127.0.0.1:1", "", nil)}
	_, err := r.Run(context.Background(), toolGitLabCreateIssue, map[string]any{"project": "p", "title": "t"})
	if err == nil || !strings.Contains(err.Error(), "investigation_id") {
		t.Fatalf("unbound investigation → err = %v, očakávam zmienku o investigation_id", err)
	}
}

// TestMCPToolsRunnerGitLabCreateIssueAuditFailureBestEffort — audit zápis
// zlyhá (repo error) → issue je UŽ vytvorená; handler vráti úspech + WARN
// (mirror lifecycle_sweep: post-mutation audit je best-effort doplnok, nie
// fail-closed — revert nie je možný), žiadne tiché zlyhanie.
func TestMCPToolsRunnerGitLabCreateIssueAuditFailureBestEffort(t *testing.T) {
	s := newGitLabCreateIssueStub(t, `[]`,
		`{"iid":44,"state":"opened","web_url":"https://gitlab.example/i/44","labels":[]}`)
	audit := &fakeAuditRepository{createErr: errors.New("db down")}
	cl := &captureLogger{}
	r := &mcpToolsRunner{bridge: nilBridge(), log: cl, investigationID: "inv-auditfail",
		gitlabObs: ingest.NewGitLabSearchClient(s.srv.URL, "pat-dummy", nil), audit: audit}

	result, err := r.Run(context.Background(), toolGitLabCreateIssue, map[string]any{
		"project": "ashlin/gnothective", "title": "Audit fail",
	})
	if err != nil {
		t.Fatalf("audit fail nesmie zhodiť create (issue už existuje): %v", err)
	}
	if result != "created issue #44: https://gitlab.example/i/44" {
		t.Fatalf("result = %q", result)
	}
	if s.creates.Load() != 1 {
		t.Fatalf("creates=%d, očakávam 1", s.creates.Load())
	}
	if _, ok := findWarn(cl, "gitlab_create_issue: audit záznam zlyhal (issue už vytvorená)"); !ok {
		t.Fatalf("chýba WARN o zlyhanom audit zápise: %+v", cl.warns)
	}
}

// TestEnvGatedToolClientsConfigured_GitLabWrite — S3 (#180): gitlab_create_issue
// sa inzeruje LEN keď je nakonfigurovaný PAT (write-ready) — read code_search
// stačí so samotným klientom (gitlabObs); write-ready bez klienta (BASE
// nevyplnený) → create_issue sa NEinzeruje.
func TestEnvGatedToolClientsConfigured_GitLabWrite(t *testing.T) {
	e := &investigationExecutor{}
	e.gitlabObs = ingest.NewGitLabSearchClient("http://gitlab.test", "", nil)
	got := e.envGatedToolClientsConfigured()
	if len(got) != 1 || !got[toolGitLabCodeSearch] || got[toolGitLabCreateIssue] {
		t.Fatalf("bez PAT = %v, čakám presne {gitlab_code_search:true}", got)
	}
	e.gitlabWriteReady = true
	got = e.envGatedToolClientsConfigured()
	if len(got) != 2 || !got[toolGitLabCodeSearch] || !got[toolGitLabCreateIssue] {
		t.Fatalf("s PAT = %v, čakám {gitlab_code_search, gitlab_create_issue}", got)
	}
	if got := (&investigationExecutor{gitlabWriteReady: true}).envGatedToolClientsConfigured(); got != nil {
		t.Fatalf("write-ready bez klienta = %v, čakám nil (BASE gate)", got)
	}
}

// TestSubAgentOnlyToolsForRun — write nástroje vyhradené analyze sub-agentovi
// (write politika §2.3): s nakonfigurovaným gitlab_create_issue →
// presne ["gitlab_create_issue"]; bez → nil (no-op: prompt aj správanie
// byte-identické pred zmenou, I7 kultúra).
func TestSubAgentOnlyToolsForRun(t *testing.T) {
	if got := subAgentOnlyToolsForRun(nil); got != nil {
		t.Fatalf("nil konfigurácia = %v, čakám nil", got)
	}
	if got := subAgentOnlyToolsForRun(map[string]bool{toolGitLabCodeSearch: true}); got != nil {
		t.Fatalf("len read code_search = %v, čakám nil (create_issue nie je nakonfigurovaný)", got)
	}
	got := subAgentOnlyToolsForRun(map[string]bool{toolGitLabCreateIssue: true})
	if len(got) != 1 || got[0] != toolGitLabCreateIssue {
		t.Fatalf("create_issue nakonfigurovaný = %v, čakám [gitlab_create_issue]", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
