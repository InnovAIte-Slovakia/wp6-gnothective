//go:build ak1repro

// review finding AK-1 — BOUNDED, ENV-GATED live reproduction of the
// empty-output (empty-stop) phenomenon on the ANALYZE role model.
//
// WHY THIS FILE EXISTS (audit note 7944, route (b)): the zero-trust audit
// required either (a) H1/H3 confirmed from the first production run's
// reasoning_len and written into a TRACKED file (docs/quality/), or (b) the
// evidence material moved from ai_docs/ into the tracked part of the repo PLUS
// a reproduction. This test is the reproduction half of route (b); the verdict
// document is the other half. Per s5-deferral ("Creating an env-gated live
// test now would be the only allowed repo artifact") this is the only permitted
// repo artifact of the AK-1 evidence work — no production code changes.
//
// WHAT IT MEASURES: per live call it records content len, reasoning len,
// finish_reason and the sampled params. The verdict is DATA, not a test
// outcome — empties are findings, never failures. The decision rule (frozen,
// spec v1.0 / s5-deferral) applied to each empty-stop:
//
//	reasoning_len > 0 + content="" + finish_reason=stop → H1 (reasoning-budget starvation)
//	reasoning_len = 0 + content="" + finish_reason=stop → H3 (provider quirk)
//	0 empty outputs across all calls                    → NO-REPRO
//
// PROMPT PROVENANCE (stated limitation): the system prompt is the APPLICATION'S
// OWN analyze-role prompt — agentloop.BuildSubAgentPrompt(SubAgentAnalyze,
// agentloop.SubAgentToolWhitelist[SubAgentAnalyze], nil) — i.e. exactly what
// runSubAgentLoop renders in production (nil "handled" set keeps the pre-#152
// byte-identical render; the analyze whitelist is passed unfiltered). The user
// message mirrors the production task brief a lead passes to a spawned analyze
// sub-agent: scenario header + verbatim evidence bundle excerpts + the required
// JSON response protocol. The EVIDENCE TEXT is SYNTHETIC (20 deterministic,
// distinct 2–6 KB observability bundles) because the original cycle-6 log
// prompts are UNREACHABLE (no logs anywhere in the repo — Phase 2 finding N3);
// this is the documented limitation of the reproduction, not a hidden one.
//
// PARAMS come from the binding modelconfig matrix read AT RUNTIME
// (modelconfig.GenerationConfigFor), never duplicated literals passed blindly:
// the test ASSERTS MaxTokens 4096 / ReasoningEffort "low" / Temperature 0.1 /
// Seed nil (seed is derived per investigation in production, not per model) /
// structured-output support false, and FAILS with the diff if the live config
// drifts — a drift would itself be a finding.
//
// SEED: production derives the sampling seed from the investigation id
// (agentloop.DeriveSeed, NU-3). The repro uses the same mechanism with a fixed
// synthetic id per prompt ("er39-ak1-repro-NN"), so every run repeats the same
// seeds; the seed is recorded per call.
//
// BOUNDS (M7): at most 20 live calls, one attempt per prompt (a retry would
// corrupt the empty-rate signal), early abort once ≥5 empty-stop results are
// observed, and fail-loud abort on 401/403 (bad key = harness error, not data —
// no retry storm). Other HTTP failures (429/5xx/timeout) are recorded, counted
// against the 20, and NOT retried.
//
// MANUAL ONLY (M8): build tag `ak1repro` — this file is excluded from every
// default and tagged CI suite, and its name deliberately does not match either
// live `-run` filter in .gitlab-ci.yml ('TestM3ExitCheck/e2e-reallm' and
// 'TestM3ExitCheck/(citation-gate|quorum-green|llm-down)', both under tag
// `m3exit`). Run it by hand:
//
//	GNOT_LITELLM_KEY=<staged-in-session> go test -tags ak1repro -count=1 -v \
//	  ./cmd/gnothective/ -run 'TestER39EmptyOutputBoundedRepro'
//
// The key is never printed: it only travels in the Authorization header of the
// real client (agentloop.LiteLLMClient), and every log line below is built from
// bounded numeric fields, never from request headers.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

const (
	// ak1ReproModel — analyze role primary model under audit (review finding).
	// Pinned as a literal so a modelconfig drift is a visible test failure, not
	// a silent re-target of the repro.
	ak1ReproModel = "deepseek-v4.1-flash"

	// ak1ReproPrompts — hard cap on live calls (M7): one attempt per prompt.
	ak1ReproPrompts = 20

	// ak1ReproAbortEmpties — early abort threshold once enough empty-stop
	// evidence exists to apply the frozen decision rule (M7).
	ak1ReproAbortEmpties = 5

	// Evidence bundle sizing (bytes): every synthetic bundle must land inside
	// [ak1ReproEvidenceMin, ak1ReproEvidenceMax]; the builder grows step-wise
	// toward a per-prompt target so the 20 bundles differ in size and content.
	ak1ReproEvidenceMin   = 2048
	ak1ReproEvidenceMax   = 6144
	ak1ReproEvidenceFloor = 2400
	ak1ReproEvidenceStep  = 150
	ak1ReproEvidenceCap   = 4800
	ak1ReproMinEvidence   = 20

	// ak1ReproStatusUnauthorized/Forbidden — HTTP statuses that mean "the
	// staged credential is not usable here" → harness error, abort immediately
	// (no retry storm). Every other status (429/5xx/timeout) is data.
	ak1ReproStatusUnauthorized = 401
	ak1ReproStatusForbidden    = 403
)

// ak1ReproRecord — one JSONL line per live call (frozen field set, spec F5).
// Field semantics worth stating: content_len/reasoning_content_len are -1 for
// calls that never produced a response body (transport/HTTP error), so a zero
// length always means "the model really returned nothing" and never "we failed
// to call". reasoning_content_len is the BYTE length surfaced by the #219 F4a
// diagnostic accessor (LLMResponse.ReasoningBytes, len() on the wire string).
type ak1ReproRecord struct {
	PromptID            string  `json:"prompt_id"`
	ContentLen          int     `json:"content_len"`
	ReasoningContentLen int     `json:"reasoning_content_len"`
	FinishReason        string  `json:"finish_reason"`
	Model               string  `json:"model"`
	MaxTokens           int     `json:"max_tokens"`
	ReasoningEffort     string  `json:"reasoning_effort"`
	Temperature         float64 `json:"temperature"`
	Seed                int64   `json:"seed"`
	DurationMS          int64   `json:"duration_ms"`
	Empty               bool    `json:"empty"`
	HTTPError           int     `json:"http_error"`
}

// ak1StatusRecorder — transport wrapper that remembers the last HTTP status so
// a failed call can be classified (401/403 abort vs 429/5xx continue) without
// parsing production error strings and without touching production code.
// Calls are strictly sequential in this test, so a single field is enough.
type ak1StatusRecorder struct {
	base   http.RoundTripper
	status int
}

// RoundTrip implements http.RoundTripper.
func (r *ak1StatusRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err != nil {
		r.status = 0 // transport error: no status to report
		return nil, err
	}
	r.status = resp.StatusCode
	return resp, nil
}

// ak1Scenario — one synthetic investigation scenario; the 20 entries give the
// prompt set genuine content variance instead of one template repeated.
type ak1Scenario struct {
	Service string
	Signal  string
}

// ak1ReproScenarios — 20 distinct observability scenarios (analyze-role shape:
// a service, a degrading signal, and a burst of correlated evidence lines).
var ak1ReproScenarios = [ak1ReproPrompts]ak1Scenario{
	{Service: "api-gateway", Signal: "http_5xx_ratio"},
	{Service: "auth-service", Signal: "login_p99_ms"},
	{Service: "billing-worker", Signal: "queue_depth"},
	{Service: "postgres-primary", Signal: "active_connections"},
	{Service: "redis-cache", Signal: "evictions"},
	{Service: "kafka-broker", Signal: "consumer_lag"},
	{Service: "search-indexer", Signal: "indexing_errors"},
	{Service: "notification-sms", Signal: "delivery_failures"},
	{Service: "payment-gateway", Signal: "timeout_rate"},
	{Service: "report-generator", Signal: "heap_used_mb"},
	{Service: "dns-resolver", Signal: "nxdomain_rate"},
	{Service: "cert-manager", Signal: "expiry_days"},
	{Service: "node-7", Signal: "disk_used_pct"},
	{Service: "istio-ingress", Signal: "upstream_reset"},
	{Service: "batch-etl", Signal: "step_duration_s"},
	{Service: "feature-proxy", Signal: "flag_eval_errors"},
	{Service: "audit-log", Signal: "write_latency_ms"},
	{Service: "scheduler", Signal: "missed_cron_runs"},
	{Service: "vector-db", Signal: "query_timeouts"},
	{Service: "object-store", Signal: "get_5xx"},
}

// ak1ReproMessages — rotating evidence line bodies (varied prose keeps the
// bundle realistic; the values around them are derived deterministically).
var ak1ReproMessages = []string{
	"upstream connect error or disconnect/reset before headers",
	"connection pool exhausted while acquiring slot",
	"retrying request after transient timeout",
	"dependency call exceeded configured deadline",
	"circuit breaker opened for downstream dependency",
	"serving from degraded fallback path",
	"garbage collection pause above budget",
	"replication lag above alert threshold",
	"certificate chain validated against custom CA bundle",
	"backlog drained after consumer scale-up",
	"request rejected by rate limiter",
	"health probe reported ready",
}

// ak1ReproEvidence — deterministic synthetic evidence bundle for prompt idx
// (1-based). Contains a correlation window, a table header and enough lines to
// land inside the documented size band; the test asserts the band so a future
// edit cannot silently shrink the bundle below the "heavy evidence" premise.
func ak1ReproEvidence(idx int) string {
	sc := ak1ReproScenarios[idx-1]
	target := ak1ReproEvidenceFloor + (idx-1)*ak1ReproEvidenceStep
	if target > ak1ReproEvidenceCap {
		target = ak1ReproEvidenceCap
	}
	base := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC).Add(time.Duration(idx) * time.Hour)

	var b strings.Builder
	b.WriteString("ts service pod level message signal signal_value latency_ms errors\n")
	for i := 0; i < ak1ReproMinEvidence || b.Len() < target; i++ {
		ts := base.Add(time.Duration(i*7) * time.Second).Format(time.RFC3339)
		level := []string{"INFO", "WARN", "ERROR", "INFO", "INFO", "WARN"}[i%6]
		msg := ak1ReproMessages[(i+idx)%len(ak1ReproMessages)]
		fmt.Fprintf(&b, "%s %s %s-%02d %s msg=%q %s=%d latency_ms=%d errors=%d\n",
			ts, sc.Service, sc.Service, i%4+1, level, msg, sc.Signal,
			10+i*idx, 40+(idx*37+i*13)%900, (i*idx)%5)
	}
	return b.String()
}

// ak1AnalyzeSystemPrompt — the application's own analyze-role system prompt
// (single source of truth: agentloop.BuildSubAgentPrompt). nil handled-set =
// unfiltered render, byte-identical to the pre-#152 production render.
func ak1AnalyzeSystemPrompt() string {
	return agentloop.BuildSubAgentPrompt(
		agentloop.SubAgentAnalyze,
		agentloop.SubAgentToolWhitelist[agentloop.SubAgentAnalyze],
		nil,
	)
}

// ak1ReproTask — production-shaped analyze task brief: scenario + window +
// verbatim evidence + the JSON response protocol the analyze sub-agent must
// answer with (mirrors the sub-agent loop's system prompt contract).
func ak1ReproTask(idx int, evidence string) string {
	sc := ak1ReproScenarios[idx-1]
	base := time.Date(2026, 10, 28, 3, 0, 0, 0, time.UTC).Add(time.Duration(idx) * time.Hour)
	window := fmt.Sprintf("%s .. %s (UTC)", base.Format(time.RFC3339), base.Add(15*time.Minute).Format(time.RFC3339))

	return fmt.Sprintf(`Analyze the evidence bundle below and produce a root-cause conclusion.

SCENARIO: %s is degrading on signal %s
WINDOW: %s
EVIDENCE_ID: ev-er39-%02d

EVIDENCE (verbatim excerpts, bounded table)
%s
CONSTRAINTS
- Every claim must be supported by the excerpts above; do not invent evidence_ids.
- If the excerpts contradict each other, say which signal wins and why.
- Answer with EXACTLY ONE JSON object:
  {"action":"final_report","final_report":{"root_cause":{"statement":"<one paragraph>","confidence":"high|medium|low"},"evidence_ids":["ev-er39-%02d"]}}
`, sc.Service, sc.Signal, window, idx, evidence, idx)
}

// ak1AssertParams — read the binding generation matrix at runtime and assert
// the frozen #219 baseline. Any drift fails the test with the observed values:
// the repro must measure the configuration under audit, not a nearby one.
func ak1AssertParams(t *testing.T) modelconfig.GenerationConfig {
	t.Helper()

	if got := modelconfig.DefaultChain(modelconfig.RoleAnalyze).Primary(); got != ak1ReproModel {
		t.Fatalf("analyze role primary = %q, want %q (modelconfig drift)", got, ak1ReproModel)
	}
	cfg, ok := modelconfig.GenerationConfigFor(ak1ReproModel)
	if !ok {
		t.Fatalf("modelconfig has no generation entry for %q", ak1ReproModel)
	}
	if cfg.MaxTokens != 4096 {
		t.Fatalf("max_tokens = %d, want 4096 (spec F5 baseline)", cfg.MaxTokens)
	}
	if cfg.ReasoningEffort != "low" {
		t.Fatalf("reasoning_effort = %q, want %q (spec F5 baseline)", cfg.ReasoningEffort, "low")
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.1 {
		t.Fatalf("temperature = %v, want 0.1 (spec F5 baseline)", cfg.Temperature)
	}
	if cfg.Seed != nil {
		t.Fatalf("matrix seed = %d, want nil (seed is derived per investigation, NU-3)", *cfg.Seed)
	}
	if modelconfig.SupportsStructuredOutputs(ak1ReproModel) {
		t.Fatalf("structured-output support for %q = true, want false (envelope must stay OFF)", ak1ReproModel)
	}
	return cfg
}

// TestER39EmptyOutputBoundedRepro — the bounded live repro described in the
// file header. Passes whenever the harness completes: an empty rate of 0/20 or
// 20/20 are both DATA. It fails only on harness errors — missing/invalid
// credential, modelconfig drift, or a response that cannot be marshalled.
func TestER39EmptyOutputBoundedRepro(t *testing.T) {
	key := strings.TrimSpace(os.Getenv(config.EnvLiteLLMKey))
	if key == "" {
		t.Skipf("%s is not set — bounded AK-1 live repro is manual-only (build tag ak1repro, no CI job runs it)", config.EnvLiteLLMKey)
	}

	baseURL := strings.TrimSpace(os.Getenv(config.EnvLiteLLMBaseURL))
	if baseURL == "" {
		baseURL = config.DefaultLiteLLMBaseURL
	}

	cfg := ak1AssertParams(t)
	temperature := *cfg.Temperature
	rec := &ak1StatusRecorder{base: http.DefaultTransport}
	client := agentloop.NewLiteLLMClient(baseURL, ak1ReproModel, key,
		agentloop.WithHTTPClient(&http.Client{Transport: rec}))

	system := ak1AnalyzeSystemPrompt()
	t.Logf("AK1_REPRO_CONFIG model=%s base_url=%s max_tokens=%d reasoning_effort=%s temperature=%v structured_outputs=false prompt_source=agentloop.BuildSubAgentPrompt",
		ak1ReproModel, baseURL, cfg.MaxTokens, cfg.ReasoningEffort, temperature)

	var (
		calls, empties, emptiesReasoning, emptiesZeroReasoning int
		nonEmpty, httpErrors                                   int
		aborted                                                string
	)

	for idx := 1; idx <= ak1ReproPrompts; idx++ {
		evidence := ak1ReproEvidence(idx)
		if len(evidence) < ak1ReproEvidenceMin || len(evidence) > ak1ReproEvidenceMax {
			t.Fatalf("evidence bundle %02d length %d outside [%d,%d] — bundle builder regression",
				idx, len(evidence), ak1ReproEvidenceMin, ak1ReproEvidenceMax)
		}
		seed := agentloop.DeriveSeed(fmt.Sprintf("er39-ak1-repro-%02d", idx))

		req := agentloop.LLMRequest{
			System:          system,
			Messages:        []agentloop.ChatMessage{{Role: "user", Content: ak1ReproTask(idx, evidence)}},
			MaxTokens:       cfg.MaxTokens,
			ReasoningEffort: cfg.ReasoningEffort,
			Model:           ak1ReproModel,
			Temperature:     &temperature,
			Seed:            &seed,
			Role:            string(modelconfig.RoleAnalyze),
		}

		calls++
		started := time.Now()
		resp, err := client.Complete(context.Background(), req)
		durationMS := time.Since(started).Milliseconds()

		record := ak1ReproRecord{
			PromptID:            fmt.Sprintf("prompt-%02d", idx),
			Model:               ak1ReproModel,
			MaxTokens:           cfg.MaxTokens,
			ReasoningEffort:     cfg.ReasoningEffort,
			Temperature:         temperature,
			Seed:                seed,
			DurationMS:          durationMS,
			ContentLen:          -1,
			ReasoningContentLen: -1,
		}

		if err != nil {
			record.HTTPError = rec.status
			httpErrors++
			if rec.status == ak1ReproStatusUnauthorized || rec.status == ak1ReproStatusForbidden {
				t.Fatalf("prompt-%02d: HTTP %d — staged %s is not usable for %s; aborting (harness error, no retry storm): %v",
					idx, rec.status, config.EnvLiteLLMKey, baseURL, err)
			}
			t.Logf("prompt-%02d: HTTP status %d, error recorded (counts toward the 20, not retried)", idx, rec.status)
		} else {
			record.ContentLen = len(resp.Content)
			record.ReasoningContentLen = resp.ReasoningBytes
			record.FinishReason = resp.FinishReason
			record.Empty = resp.Content == "" && resp.FinishReason == "stop"
			if record.Empty {
				empties++
				if resp.ReasoningBytes > 0 {
					emptiesReasoning++
				} else {
					emptiesZeroReasoning++
				}
			} else {
				nonEmpty++
			}
		}

		line, merr := json.Marshal(record)
		if merr != nil {
			t.Fatalf("prompt-%02d: marshal record: %v", idx, merr)
		}
		t.Logf("%s", line)

		if empties >= ak1ReproAbortEmpties {
			aborted = fmt.Sprintf("early abort: %d empty-stop results reached the frozen threshold", empties)
			t.Logf("AK1_REPRO_ABORT %s", aborted)
			break
		}
	}

	t.Logf("AK1_REPRO_SUMMARY total_calls=%d empties=%d empties_with_reasoning_positive=%d empties_with_reasoning_zero=%d non_empty=%d http_errors=%d aborted=%q",
		calls, empties, emptiesReasoning, emptiesZeroReasoning, nonEmpty, httpErrors, aborted)
	t.Logf("AK1_REPRO_DATA_COMPLETE")
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
