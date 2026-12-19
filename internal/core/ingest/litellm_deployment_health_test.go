// Testy deployment_health resource klienta LiteLLM (requirement)
// GET /metrics/ exposition text → agregát per deployment (api_base +
// litellm_model_name): success/failure/cooled_down countery + state gauge.
// Pokrýva pid="compacted" vs worker série (bez double-count), prázdne
// model_id, chýbajúce rodiny (explicitná nula), filtre a escape-aware labely.
// HTTP ide cez httptest stub — žiadna sieť, žiadny reálny LiteLLM.
package ingest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// liteLLMDeploymentFixture — realistická exposícia: dva deploymenty, worker
// pid série + compacted agregát (success), worker-only rodina (failure),
// cooled_down len pre jeden deployment, state gauge bez pid labelu.
const liteLLMDeploymentFixture = `# HELP litellm_deployment_success_responses_total Total successful responses
# TYPE litellm_deployment_success_responses_total counter
litellm_deployment_success_responses_total{api_base="https://a.example/v1",api_provider="openai",exception_class="",exception_status="",litellm_model_name="glm-5.3-flash",model_id="",pid="111"} 3
litellm_deployment_success_responses_total{api_base="https://a.example/v1",api_provider="openai",exception_class="",exception_status="",litellm_model_name="glm-5.3-flash",model_id="",pid="222"} 4
litellm_deployment_success_responses_total{api_base="https://a.example/v1",api_provider="openai",exception_class="",exception_status="",litellm_model_name="glm-5.3-flash",model_id="",pid="compacted"} 7
litellm_deployment_success_responses_total{api_base="https://b.example/v1",api_provider="openai",exception_class="",exception_status="",litellm_model_name="deepseek-v4.1-flash",model_id="",pid="111"} 5
# HELP litellm_deployment_failure_responses_total Total failed responses
# TYPE litellm_deployment_failure_responses_total counter
litellm_deployment_failure_responses_total{api_base="https://b.example/v1",api_provider="openai",exception_class="BadRequestError",exception_status="400",litellm_model_name="deepseek-v4.1-flash",model_id="",pid="111"} 2
# HELP litellm_deployment_cooled_down_total Times deployment cooled down
# TYPE litellm_deployment_cooled_down_total counter
litellm_deployment_cooled_down_total{api_base="https://b.example/v1",api_provider="openai",exception_status="400",litellm_model_name="deepseek-v4.1-flash",model_id="",pid="compacted"} 1
# HELP litellm_deployment_state Deployment state (0 healthy, 1 partial, 2 down)
# TYPE litellm_deployment_state gauge
litellm_deployment_state{api_base="https://a.example/v1",api_provider="openai",litellm_model_name="glm-5.3-flash",model_id=""} 0
litellm_deployment_state{api_base="https://b.example/v1",api_provider="openai",litellm_model_name="deepseek-v4.1-flash",model_id=""} 2
`

// TestLiteLLMClientDeploymentHealth — /metrics/ cesta (trailing slash) s Bearer
// kľúčom; compacted séria vyhráva nad worker súčtom, worker-only rodina sa
// sčíta, chýbajúca rodina je explicitná nula, state gauge sa číta.
func TestLiteLLMClientDeploymentHealth(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, liteLLMDeploymentFixture)
	c := NewLiteLLMClient(s.srv.URL, "sk-dummy", nil)

	out, err := c.DeploymentHealth(context.Background(), "", "", 0)
	if err != nil {
		t.Fatalf("DeploymentHealth error: %v", err)
	}
	if got := s.path(); got != "/metrics/" {
		t.Fatalf("path = %q, čakám /metrics/ (trailing slash)", got)
	}
	if got := s.auth(); got != "Bearer sk-dummy" {
		t.Fatalf("Authorization = %q, čakám Bearer sk-dummy", got)
	}
	for _, want := range []string{
		"glm-5.3-flash | api_base=https://a.example/v1 | state=0 | success=7 | failure=0 | cooled_down=0",
		"deepseek-v4.1-flash | api_base=https://b.example/v1 | state=2 | success=5 | failure=2 | cooled_down=1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "success=14") {
		t.Fatalf("worker série sa sčítali s compacted (double-count):\n%s", out)
	}
}

// TestLiteLLMClientDeploymentHealthFilters — api_base/model filter je exact
// match; zhoda → jediný riadok, žiadna zhoda → explicitný no-match text (NIE
// chyba).
func TestLiteLLMClientDeploymentHealthFilters(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, liteLLMDeploymentFixture)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.DeploymentHealth(context.Background(), "https://b.example/v1", "deepseek-v4.1-flash", 0)
	if err != nil {
		t.Fatalf("DeploymentHealth error: %v", err)
	}
	if strings.Contains(out, "glm-5.3-flash") || !strings.Contains(out, "deepseek-v4.1-flash") {
		t.Fatalf("filter neobmedzil výstup:\n%s", out)
	}

	none, err := c.DeploymentHealth(context.Background(), "https://nope.example/v1", "", 0)
	if err != nil {
		t.Fatalf("no-match: očakávam text, nie chybu: %v", err)
	}
	if !strings.Contains(none, liteLLMDeploymentNoMatch) || !strings.Contains(none, "api_base=https://nope.example/v1") {
		t.Fatalf("no-match text = %q, čakám %q + filter", none, liteLLMDeploymentNoMatch)
	}
}

// TestLiteLLMClientDeploymentHealthMissingFamilies — deklarované ale prázdne
// rodiny (len # HELP/# TYPE riadky) → explicitný cold notice, NIE chyba; keď
// existuje aspoň jeden deployment, chýbajúce countery sú explicitné nuly.
func TestLiteLLMClientDeploymentHealthMissingFamilies(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, "# HELP litellm_deployment_state Deployment state\n# TYPE litellm_deployment_state gauge\n"+
		"litellm_deployment_state{api_base=\"https://c.example/v1\",litellm_model_name=\"x\",model_id=\"\"} 1\n")
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.DeploymentHealth(context.Background(), "", "", 0)
	if err != nil {
		t.Fatalf("DeploymentHealth error: %v", err)
	}
	if want := "x | api_base=https://c.example/v1 | state=1 | success=0 | failure=0 | cooled_down=0"; out != want {
		t.Fatalf("výstup = %q, čakám %q", out, want)
	}

	s.respond(http.StatusOK, "# HELP litellm_deployment_state Deployment state\n# TYPE litellm_deployment_state gauge\n")
	cold, err := c.DeploymentHealth(context.Background(), "", "", 0)
	if err != nil {
		t.Fatalf("cold counters: očakávam text, nie chybu: %v", err)
	}
	if cold != liteLLMDeploymentColdNotice {
		t.Fatalf("cold výstup = %q, čakám %q", cold, liteLLMDeploymentColdNotice)
	}
}

// TestLiteLLMClientDeploymentHealthEscapedLabels — label hodnoty s čiarkou
// a escapovanou úvodzovkou sa parsujú korektne (escape-aware delenie).
func TestLiteLLMClientDeploymentHealthEscapedLabels(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, `litellm_deployment_success_responses_total{api_base="https://c.example/v1,a=1",litellm_model_name="weird\"m\"x",model_id="",pid="compacted"} 9`+"\n")
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.DeploymentHealth(context.Background(), "", "", 0)
	if err != nil {
		t.Fatalf("DeploymentHealth error: %v", err)
	}
	want := "weird\"m\"x | api_base=https://c.example/v1,a=1 | state=- | success=9 | failure=0 | cooled_down=0"
	if out != want {
		t.Fatalf("výstup = %q, čakám %q", out, want)
	}
}

// TestLiteLLMDeploymentHealthFullStoredRender — D2: dôkaz pri
// zbere (limit 0 = plný render) nesie VŠETKY deploymenty — 120 riadkov > starý
// default strop 100 nie je orezaných, výstup nemá tail-keep hlavičku, JSON
// príznak ani "…(+N)".
func TestLiteLLMDeploymentHealthFullStoredRender(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 120; i++ {
		fmt.Fprintf(&sb, "litellm_deployment_success_responses_total{api_base=\"https://dep-%03d.example/v1\",litellm_model_name=\"model-%03d\",model_id=\"\",pid=\"compacted\"} %d\n", i, i, i+1)
	}
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, sb.String())
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.DeploymentHealth(context.Background(), "", "", 0)
	if err != nil {
		t.Fatalf("DeploymentHealth error: %v", err)
	}
	if got := len(strings.Split(out, "\n")); got != 120 {
		t.Fatalf("stored render má %d riadkov, očakávam 120 (žiadny strop):\n%s", got, out)
	}
	for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix, "…(+"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("plný render obsahuje %q (dôkaz nesmie orezávať):\n%s", forbidden, out)
		}
	}
	for _, want := range []string{"model-000", "model-119"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plný render stratil %q", want)
		}
	}
}

// TestLiteLLMDeploymentHealthBoundedBranchFlagJSON — kladný limit = bounded
// vetva pre prompt/volajúceho s vlastným stropom: zmrazená review finding tail-keep
// hlavička + JSON príznak orezania (truncated/total/shown/omitted_hint),
// NIKDY "…(+N)". Tail-keep drží posledný kľúč (b.example / deepseek).
func TestLiteLLMDeploymentHealthBoundedBranchFlagJSON(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusOK, liteLLMDeploymentFixture)
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	out, err := c.DeploymentHealth(context.Background(), "", "", 1)
	if err != nil {
		t.Fatalf("DeploymentHealth error: %v", err)
	}
	if !strings.HasPrefix(out, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("bounded vetva nemá tail-keep hlavičku:\n%s", out)
	}
	lines := strings.Split(out, "\n")
	if len(lines) < 2 {
		t.Fatalf("bounded vetva = %d riadkov, očakávam hlavičku + príznak + riadok", len(lines))
	}
	const wantFlag = `{"truncated": true, "total": 2, "shown": 1, "omitted_hint": "1 lines not shown; refine the query or fetch full payload"}`
	if lines[1] != wantFlag {
		t.Fatalf("príznak = %q, očakávam %q", lines[1], wantFlag)
	}
	if strings.Contains(out, "…(+") {
		t.Fatalf("bounded vetva používa marker …(+N) namiesto JSON príznaku:\n%s", out)
	}
	if !strings.Contains(out, "deepseek-v4.1-flash") || strings.Contains(out, "glm-5.3-flash") {
		t.Fatalf("tail-keep limit=1 nemá očakávaný efekt:\n%s", out)
	}
}

// TestLiteLLMClientDeploymentHealthAuthError — 401/403 → typed honest error
// (endpoint vypnutý/zmenená auth), nie prázdny výstup.
func TestLiteLLMClientDeploymentHealthAuthError(t *testing.T) {
	s := newLiteLLMStub(t)
	s.respond(http.StatusUnauthorized, "unauthorized")
	c := NewLiteLLMClient(s.srv.URL, "", nil)

	_, err := c.DeploymentHealth(context.Background(), "", "", 100)
	if err == nil {
		t.Fatal("401 → očakávam honest error")
	}
	if !strings.Contains(err.Error(), "deployment_health unavailable (HTTP 401") {
		t.Fatalf("err = %q, čakám typed unavailable text", err.Error())
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
