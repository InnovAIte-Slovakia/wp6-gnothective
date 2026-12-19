package main

// S4 (P-1): litellm_api resource=metrics — help riadky z metadát
// Promethea pre mená parsované z RETAINED renderu (po bounded tail-keep).
// Offline: fake LiteLLM /metrics expozícia + fake Prom metadata (httptest).

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// litellmMetricsServer — fake LiteLLM /metrics (RAW exposition text).
type litellmMetricsServer struct {
	srv  *httptest.Server
	body string
}

func newLitellmMetricsServer(t *testing.T, body string) *litellmMetricsServer {
	t.Helper()
	s := &litellmMetricsServer{body: body}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			t.Errorf("litellm path = %q, očakávam /metrics", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(s.body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// litellmHelpRunner — runner s litellm klientom nad fake LiteLLM a prom
// klientom nad fake Prom metadátami (promObs je zdroj help textu).
func litellmHelpRunner(t *testing.T, litellmBody string) (*mcpToolsRunner, *promHelpServer) {
	t.Helper()
	lm := newLitellmMetricsServer(t, litellmBody)
	meta := newPromHelpServer(t)
	return &mcpToolsRunner{
		bridge: nilBridge(), investigationID: "inv-s4-litellm-help",
		litellmObs: ingest.NewLiteLLMClient(lm.srv.URL, "sk-dummy", nil),
		promObs:    ingest.NewPromQueryClient(meta.srv.URL, nil),
	}, meta
}

// deploymentStateBody — expozícia s litellm_deployment_state (HELP/TYPE +
// vzorky) a jednou ďalšou metrikou; prvých pár riadkov napĺňa expozíciu.
const deploymentStateBody = "# HELP litellm_deployment_state LLM Deployment Analytics\n" +
	"# TYPE litellm_deployment_state gauge\n" +
	`litellm_deployment_state{litellm_model_name="m1"} 0` + "\n" +
	`litellm_deployment_state{litellm_model_name="m2"} 0` + "\n" +
	"litellm_requests_total 42\n"

// TestLiteLLMMetricsHelpAtTail — mená z retained textu → help riadky na
// TAILI renderu; prod help text nesie polaritu 0 = healthy.
func TestLiteLLMMetricsHelpAtTail(t *testing.T) {
	r, meta := litellmHelpRunner(t, deploymentStateBody)

	out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics", "limit": 100})
	if err != nil {
		t.Fatalf("litellm_api metrics: %v", err)
	}
	if !strings.Contains(out, "litellm_deployment_state") {
		t.Fatalf("výstup nemá expozíciu:\n%s", out)
	}
	if !strings.Contains(out, "metric help: litellm_deployment_state: "+promHelpProdText) {
		t.Fatalf("chýba help s polaritou pre litellm_deployment_state:\n%s", out)
	}
	if !strings.Contains(out, "metric help: litellm_requests_total: (unavailable)") {
		t.Fatalf("neznáma metrika nemá (unavailable):\n%s", out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if !strings.HasPrefix(lines[len(lines)-1], "metric help: ") {
		t.Fatalf("help nie je na taili (posledný riadok = %q)", lines[len(lines)-1])
	}
	if got := meta.params().Get("metric"); !strings.Contains(got, "litellm_deployment_state") {
		t.Errorf("metadata pattern = %q, očakávam litellm_deployment_state", got)
	}
}

// TestLiteLLMMetricsHelpParsesFullStoredRender — D2: dôkaz pri
// zbere je PLNÝ (limit arg sa na metrics neuplatňuje), takže mená sa parsujú
// z celého exposure textu — early_metric z hlavičky expozície NIE je orezaný
// a má help riadok. Help cap mien zostáva bez zmeny.
func TestLiteLLMMetricsHelpParsesFullStoredRender(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("# HELP early_metric dropped by tail-keep\n")
	for i := 0; i < 2; i++ {
		fmt.Fprintf(&sb, "filler_metric_%d %d\n", i, i)
	}
	sb.WriteString("litellm_deployment_state 0\n")
	r, _ := litellmHelpRunner(t, sb.String())

	out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics", "limit": 2})
	if err != nil {
		t.Fatalf("litellm_api metrics: %v", err)
	}
	if strings.Contains(out, textutil.TailKeepMarkerPrefix) {
		t.Fatalf("stored render metrics nesie tail-keep hlavičku:\n%s", out)
	}
	if !strings.Contains(out, "# HELP early_metric dropped by tail-keep") {
		t.Fatalf("stored render stratil early_metric riadok:\n%s", out)
	}
	if !strings.Contains(out, "metric help: early_metric: (unavailable)") {
		t.Fatalf("plný retained text nemá help pre early_metric:\n%s", out)
	}
	if !strings.Contains(out, "metric help: litellm_deployment_state: ") {
		t.Fatalf("retained meno nemá help:\n%s", out)
	}
}

// TestLiteLLMMetricsHelpCapAndEmpty — cap 10 mien a žiadne riadky pri
// expozícii bez mien.
func TestLiteLLMMetricsHelpCapAndEmpty(t *testing.T) {
	t.Run("cap 10", func(t *testing.T) {
		var sb strings.Builder
		for i := 1; i <= 12; i++ {
			fmt.Fprintf(&sb, "metric_%02d %d\n", i, i)
		}
		r, _ := litellmHelpRunner(t, sb.String())
		out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics", "limit": 100})
		if err != nil {
			t.Fatalf("litellm_api metrics: %v", err)
		}
		helpLines := 0
		for _, ln := range strings.Split(out, "\n") {
			if strings.HasPrefix(ln, "metric help: ") {
				helpLines++
			}
		}
		if helpLines != litellmMetricHelpMaxNames {
			t.Fatalf("help riadkov = %d, očakávam cap %d", helpLines, litellmMetricHelpMaxNames)
		}
	})

	t.Run("žiadne mená → žiadne help riadky", func(t *testing.T) {
		r, _ := litellmHelpRunner(t, "# len komentár\n\n")
		out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics", "limit": 100})
		if err != nil {
			t.Fatalf("litellm_api metrics: %v", err)
		}
		if strings.Contains(out, "metric help: ") {
			t.Fatalf("bez mien nemajú vzniknúť help riadky:\n%s", out)
		}
	})
}

// TestLiteLLMMetricsHelpPromMissingOrFailing — nil promObs aj metadata chyba →
// "(unavailable)" riadky, metrics výstup ostáva platný.
func TestLiteLLMMetricsHelpPromMissingOrFailing(t *testing.T) {
	t.Run("nil promObs", func(t *testing.T) {
		lm := newLitellmMetricsServer(t, deploymentStateBody)
		r := &mcpToolsRunner{bridge: nilBridge(), investigationID: "inv-s4-nil-prom",
			litellmObs: ingest.NewLiteLLMClient(lm.srv.URL, "sk-dummy", nil)}
		out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics"})
		if err != nil {
			t.Fatalf("litellm_api metrics: %v", err)
		}
		if !strings.Contains(out, "metric help: litellm_deployment_state: (unavailable)") {
			t.Fatalf("chýba (unavailable):\n%s", out)
		}
	})

	t.Run("metadata 500", func(t *testing.T) {
		r, meta := litellmHelpRunner(t, deploymentStateBody)
		meta.setMetadata(http.StatusInternalServerError, "boom")
		out, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics"})
		if err != nil {
			t.Fatalf("litellm_api metrics: %v", err)
		}
		if !strings.Contains(out, "metric help: litellm_deployment_state: (unavailable)") {
			t.Fatalf("chýba (unavailable) pri 500:\n%s", out)
		}
	})
}

// TestLiteLLMMetricsHelpWarnsOnFetchFailure — zlyhaný metadata fetch je
// viditeľný v logu (house WARN), nie tichý.
func TestLiteLLMMetricsHelpWarnsOnFetchFailure(t *testing.T) {
	r, meta := litellmHelpRunner(t, deploymentStateBody)
	cl := &captureLogger{}
	r.log = cl
	meta.setMetadata(http.StatusInternalServerError, "boom")

	if _, err := r.Run(context.Background(), toolLiteLLMApi, map[string]any{"resource": "metrics"}); err != nil {
		t.Fatalf("litellm_api metrics: %v", err)
	}
	if len(cl.warns) == 0 {
		t.Fatal("očakávam WARN o zlyhanom metadata fetchi")
	}
	if cl.warns[0].msg != "metric help unavailable (metadata fetch failed)" {
		t.Fatalf("WARN msg = %q, očakávam 'metric help unavailable (metadata fetch failed)'", cl.warns[0].msg)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
