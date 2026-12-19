//go:build ak1repro

// review finding AK-7 — MANUAL A/B harness: „A/B 15+ investigácií/rameno
// podiel llm_unavailable < 5 % (dnes ~15 %), pri nezmenenom počte tool callov".
//
// WHAT IT MEASURES: two arms × N investigations (default 15, env AK7_ARM_N):
//   - fix      = CURRENT build (E-stop recovery / promotion ACTIVE),
//   - baseline = SAME build with promotion DISABLED via the test-only client
//     option agentloop.WithEStopPromotionDisabled (behaviour BEFORE the D4-fix:
//     empty stop → honest error → fallback walk). The option is the ONLY
//     production footprint of A/B; production default stays promotion ON and
//     internal/core/agentloop/llm_estop_promotion_toggle_test.go locks it.
//
// Each investigation runs the REAL agent loop (agentloop.NewAgentLoop — the same
// loop investigationExecutor.Run uses) against the REAL LiteLLM client with
// PRODUCTION modelconfig chains (lead = modelconfig.DefaultChain(RoleLead).
// Primary(), all four roles wired). The ToolRunner is a deterministic stub for
// BOTH arms so tool-call parity measures the loop, not Loki/Prom flake; no
// external datasource or DB is required. Per-investigation outcome is classified
// with the PRODUCTION investigate.DefaultStallClassifier — llm_unavailable is
// therefore exactly the manager's classification (chain exhaustion wraps into
// ErrLLMUnavailable at the client boundary).
//
// RECORD (JSONL, one line per investigation, printed via t.Logf):
//
//	arm, index, investigation_id, ok, stall_reason, tool_calls, tokens,
//	empty_stop/empty_length/empty_transport (counting LLMEmptyOutputRecorder),
//	promotions (counting logger: llm_empty_output_promoted), duration_ms, error.
//
// SUMMARY (per arm) + COMPARISON + verdict (copy into)
//
//	AK7_SUMMARY {...}
//	AK7_SUMMARY {...}
//	AK7_COMPARISON {...}
//	AK-7 PASS|FAIL: fix llm_unavailable=...% baseline=...% ... tool_calls ...
//	AK7_DATA_COMPLETE
//
// Pass criteria: fix-arm llm_unavailable share STRICTLY < 5 % AND |Δ mean tool
// calls| ≤ 10 % of the fix mean. Baseline share is reported for context, not a
// pass criterion (it is the pre-fix reference).
//
// RUNBOOK (OWNER/MANUAL ONLY — build tag ak1repro; no CI job carries this tag,
// and the test name matches neither m3exit `-run` filter):
//
//	GNOT_LITELLM_KEY=<staged-in-session> go test -tags ak1repro -count=1 -v \
//	  ./cmd/gnothective/ -run 'TestAK7ABLive'
//
//	GNOT_LITELLM_KEY=<staged-in-session> AK7_ARM_N=20 GNOT_LITELLM_BASE_URL=<proxy> \
//	  go test -tags ak1repro -count=1 -v ./cmd/gnothective/ -run 'TestAK7ABLive'
//
// Without GNOT_LITELLM_KEY the test SKIPS cleanly (manual-only, same culture as
// er39_ak1_repro_test.go). The key is never printed: it only travels in the
// Authorization header of agentloop.LiteLLMClient; every log line below is
// built from bounded numeric/label fields.
//
// SAFETY / BOUNDS (follow AK-1 repro bounds): N is clamped to [1, 40]; each
// investigation gets an 8-minute context deadline; the loop is bounded by
// TurnCap=8 and TokenBudget=150000 (well under production wall budget); a
// 401/403 from LiteLLM aborts the run immediately (bad key = harness error,
// not data — no retry storm); 3 consecutive investigation timeouts abort too
// (runaway endpoint). No retries are added: one investigation = one data point.
//
// OFFLINE EVIDENCE: er39_ak7_ab_offline_test.go (untagged) runs the same record/
// aggregation/parity functions against fake-LLM httptest servers, so the
// verifier has runtime proof of the harness math and of promotion-arm behaviour
// WITHOUT a live key. This file adds ONLY the live arm driver.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
)

const (
	// ak7ArmNEnv — počet investigácií na rameno (default 15 = AK-7 minimum).
	ak7ArmNEnv = "AK7_ARM_N"

	// ak7DefaultArmN / ak7MinArmN / ak7MaxArmN — default, warning threshold a
	// hard clamp (runaway protection pre manuálny beh).
	ak7DefaultArmN = 15
	ak7MinArmN     = 15
	ak7MaxArmN     = 40

	// ak7LiveTurnCap / ak7LiveTokenBudget — per-investigation strop slučky
	// (bezpečnosť manuálneho behu; produkčný wall budget 20 min netreba, ctx
	// deadline nižšie ho aj tak oreže).
	ak7LiveTurnCap     = 8
	ak7LiveTokenBudget = 150000

	// ak7PerInvestigationTimeout — horná hranica jednej investigácie.
	ak7PerInvestigationTimeout = 8 * time.Minute

	// ak7AbortConsecutiveTimeouts — po N timeoutoch v rade harness abortuje
	// (runaway endpoint), namiesto tichého dopísania N nezmyselných bodov.
	ak7AbortConsecutiveTimeouts = 3

	// ak7StatusUnauthorized/Forbidden — neplatný kľúč = harness error, okamžitý
	// abort (žiadny retry storm; rovnaká kultúra ako AK-1 repro).
	ak7StatusUnauthorized = http.StatusUnauthorized
	ak7StatusForbidden    = http.StatusForbidden
)

// ak7ArmN — env AK7_ARM_N (default 15). Nevalidná hodnota → default + warning;
// > ak7MaxArmN → clamp; < ak7MinArmN → warning (AK-7 vyžaduje 15+).
func ak7ArmN(t *testing.T) int {
	t.Helper()

	raw := strings.TrimSpace(os.Getenv(ak7ArmNEnv))
	n := ak7DefaultArmN
	if raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			t.Logf("AK7_WARN %s=%q nie je kladné celé číslo — používam default %d", ak7ArmNEnv, raw, ak7DefaultArmN)
		} else {
			n = parsed
		}
	}
	if n > ak7MaxArmN {
		t.Logf("AK7_WARN %s=%d prekračuje strop %d — klampujem (runaway protection)", ak7ArmNEnv, n, ak7MaxArmN)
		n = ak7MaxArmN
	}
	if n < ak7MinArmN {
		t.Logf("AK7_WARN %s=%d < %d — AK-7 žiada 15+ investigácií/rameno; výsledok ber ako predbežný", ak7ArmNEnv, n, ak7MinArmN)
	}
	return n
}

// ak7LiveChains — produkčné reťaze všetkých rolí z modelconfig (zdroj pravdy:
// DefaultChain; lead = aktuálny default). Rovnaké pre obe ramená.
func ak7LiveChains() map[modelconfig.Role]modelconfig.Chain {
	return map[modelconfig.Role]modelconfig.Chain{
		modelconfig.RoleLead:    modelconfig.DefaultChain(modelconfig.RoleLead),
		modelconfig.RoleSearch:  modelconfig.DefaultChain(modelconfig.RoleSearch),
		modelconfig.RoleAnalyze: modelconfig.DefaultChain(modelconfig.RoleAnalyze),
		modelconfig.RoleVerify:  modelconfig.DefaultChain(modelconfig.RoleVerify),
	}
}

// ak7StatusRecorder — transport wrapper, ktorý si pamätá posledný HTTP status
// (401/403 = harness error → okamžitý abort, rovnaká kultúra ako AK-1 repro).
// Žije v tagged súbore (nie v offline polovici), lebo ho používa LEN živý
// harness — v netagovanom builde by bol unused (golangci unused).
type ak7StatusRecorder struct {
	base   http.RoundTripper
	mu     sync.Mutex
	status int
}

// RoundTrip implementuje http.RoundTripper.
func (r *ak7StatusRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.status = 0
		return nil, err
	}
	r.status = resp.StatusCode
	return resp, nil
}

// last — posledný videný HTTP status (0 = transportná chyba).
func (r *ak7StatusRecorder) last() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// ak7RunLiveInvestigation — jedna reálna investigácia (agent loop) proti živému
// LiteLLM. Vracia záznam + posledný HTTP status (401/403 abort signál) +
// timedOut (per-investigation deadline vypršal → runaway detection).
// promotionDisabled=true = baseline rameno.
func ak7RunLiveInvestigation(t *testing.T, arm string, index int, baseURL, key string, promotionDisabled bool) (ak7InvestigationRecord, int, bool) {
	t.Helper()

	rec := &ak7CountingEmptyRecorder{}
	log := &ak7CountingLogger{}
	status := &ak7StatusRecorder{base: http.DefaultTransport}

	opts := []agentloop.LLMClientOption{
		agentloop.WithLogger(log),
		agentloop.WithHTTPClient(&http.Client{Transport: status}),
	}
	if promotionDisabled {
		opts = append(opts, agentloop.WithEStopPromotionDisabled())
	}

	lead := modelconfig.DefaultChain(modelconfig.RoleLead).Primary()
	client := agentloop.NewLiteLLMClient(baseURL, lead, key, opts...)
	loop := agentloop.NewAgentLoop(agentloop.Config{
		LLMClient:              client,
		ToolRunner:             ak7FakeToolRunner{},
		ModelChains:            ak7LiveChains(),
		TurnCap:                ak7LiveTurnCap,
		TokenBudget:            ak7LiveTokenBudget,
		LLMEmptyOutputRecorder: rec,
		Logger:                 log,
	})

	investigationID := fmt.Sprintf("er39-ak7-%s-%02d", arm, index)
	ctx, cancel := context.WithTimeout(context.Background(), ak7PerInvestigationTimeout)
	defer cancel()

	started := time.Now()
	out := loop.Run(ctx, investigate.ExecutionInput{
		InvestigationID: investigationID,
		ClusterID:       "er39-ak7-ab",
		Attempt:         1,
	})
	record := ak7RecordFromOutcome(arm, index, investigationID, out, rec, log)
	record.DurationMS = time.Since(started).Milliseconds()
	return record, status.last(), errors.Is(out.Err, context.DeadlineExceeded)
}

// ak7RunLiveArm — N investigácií jedného ramena; JSONL riadok per investigácia.
// Abort: 401/403 (harness error) alebo 3 timeouts v rade (runaway).
func ak7RunLiveArm(t *testing.T, arm string, n int, baseURL, key string, promotionDisabled bool) []ak7InvestigationRecord {
	t.Helper()

	records := make([]ak7InvestigationRecord, 0, n)
	consecutiveTimeouts := 0
	for i := 1; i <= n; i++ {
		record, status, timedOut := ak7RunLiveInvestigation(t, arm, i, baseURL, key, promotionDisabled)

		line, err := json.Marshal(record)
		if err != nil {
			t.Fatalf("%s #%02d: marshal JSONL záznamu: %v", arm, i, err)
		}
		t.Logf("%s", line)
		records = append(records, record)

		if status == ak7StatusUnauthorized || status == ak7StatusForbidden {
			t.Fatalf("%s #%02d: HTTP %d — staged %s nie je použiteľný pre %s; abort (harness error, žiadny retry storm)",
				arm, i, status, config.EnvLiteLLMKey, baseURL)
		}

		if timedOut {
			consecutiveTimeouts++
			if consecutiveTimeouts >= ak7AbortConsecutiveTimeouts {
				t.Fatalf("%s #%02d: %d timeoutov v rade — endpoint zjavne nedobehne; abort (runaway protection)",
					arm, i, consecutiveTimeouts)
			}
		} else {
			consecutiveTimeouts = 0
		}
	}
	return records
}

// ak7LogSummary — jeden strojovo čitateľný riadok agregátu ramena.
func ak7LogSummary(t *testing.T, summary ak7ArmSummary) {
	t.Helper()
	line, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary %s: %v", summary.Arm, err)
	}
	t.Logf("AK7_SUMMARY %s", line)
}

// TestAK7ABLive — živý A/B beh podľa runbooku v hlavičke súboru. Bez
// GNOT_LITELLM_KEY skipuje čisto (manuálny nástroj, žiadny CI job).
func TestAK7ABLive(t *testing.T) {
	key := strings.TrimSpace(os.Getenv(config.EnvLiteLLMKey))
	if key == "" {
		t.Skipf("%s is not set — AK-7 A/B je manual-only (build tag ak1repro, žiadny CI job ho nespúšťa); nastav kľúč podľa runbooku v hlavičke er39_ak7_ab_test.go", config.EnvLiteLLMKey)
	}

	baseURL := strings.TrimSpace(os.Getenv(config.EnvLiteLLMBaseURL))
	if baseURL == "" {
		baseURL = config.DefaultLiteLLMBaseURL
	}
	lead := modelconfig.DefaultChain(modelconfig.RoleLead).Primary()
	if lead == "" {
		t.Fatalf("modelconfig lead chain nemá primary model — skontroluj GNOT_AGENT_MODEL/modelconfig (harness nemá čo merať)")
	}

	n := ak7ArmN(t)
	t.Logf("AK7_CONFIG arm_n=%d lead_model=%s base_url=%s chains=modelconfig.DefaultChain(all-roles) promotion=fix:on,baseline:off toolrunner=deterministic-stub",
		n, lead, baseURL)

	fixRecords := ak7RunLiveArm(t, "fix", n, baseURL, key, false)
	baselineRecords := ak7RunLiveArm(t, "baseline", n, baseURL, key, true)

	fixSummary := ak7SummarizeArm("fix", fixRecords)
	baselineSummary := ak7SummarizeArm("baseline", baselineRecords)
	ak7LogSummary(t, fixSummary)
	ak7LogSummary(t, baselineSummary)

	cmp := ak7CompareArms(fixSummary, baselineSummary)
	line, err := json.Marshal(cmp)
	if err != nil {
		t.Fatalf("marshal comparison: %v", err)
	}
	t.Logf("AK7_COMPARISON %s", line)
	t.Logf("%s", cmp.Verdict)
	t.Logf("AK7_DATA_COMPLETE")
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
