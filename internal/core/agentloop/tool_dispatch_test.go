package agentloop

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// requirement dispatch enforcement (S6): registry lookup (neznámy → tool_error)
// per-tool rate limit (prekročenie → honest tool error, nie crash), redaction
// tool outputov (secrets nikdy v output). Všetky tri cez full Run loop s
// injektovaným ToolRegistry + fakeToolRunner/fakeRecorder.

// finalReportResp — finálny PROVEN report (terminuje loop, out.Err=nil).
func finalReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"r","confidence":0.9,"evidence_ids":[]}}}`, 5, 5)
}

// TestRunTool_UnknownToolViaRegistry — neznámy nástroj (mimo registra) →
// tool_error do agent kontextu (loop pokračuje, nekrachne); handler NEvolaný.
func TestRunTool_UnknownToolViaRegistry(t *testing.T) {
	reg := tools.NewCatalog()
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"backdoor_tool","args":{"query":"x"}}`, 5, 5),
		finalReportResp(),
	}}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (neznámy tool → tool_error, nie crash investigácie)", out.Err)
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, "tool_error") || !hasContent(conts, "backdoor_tool") {
		t.Fatalf("transcript neobsahuje tool_error pre backdoor_tool: %v", conts)
	}
	for _, tl := range tr.tools {
		if tl == "backdoor_tool" {
			t.Fatalf("backdoor_tool vykonaný napriek neznámemu názvu (registry lookup zlyhal)")
		}
	}
}

// TestRunTool_RateLimitExceeded — per-tool rate limit prekročený → honest tool
// error do kontextu (F-309: nie crash); druhý tool_call nezaznamenaný do evidence.
func TestRunTool_RateLimitExceeded(t *testing.T) {
	reg := tools.New()
	if err := reg.Register(tools.Spec{Name: "loki_query", Timeout: 60 * time.Second, RatePerMin: 1, ReadOnly: true, Args: syntheticQueryArg()}); err != nil {
		t.Fatal(err)
	}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q1"}}`, 5, 5),
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q2"}}`, 5, 5),
		finalReportResp(),
	}}
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (rate limit → tool_error, nie crash)", out.Err)
	}
	conts := allContents(llm.reqs)
	if !hasContent(conts, "rate limit") {
		t.Fatalf("transcript neobsahuje 'rate limit' error: %v", conts)
	}
	// prvý loki_query úspešný (zaznamenaný), druhý rate-limitovaný → E14:
	// zlyhaný call má tiež záznam (tool_error obálka, item 14).
	if rec.calls != 2 {
		t.Fatalf("evidence records=%d, čakám 2 (úspech + tool_error obálka pre rate-limitovaný call)", rec.calls)
	}
	env := decodeToolErrorEnvelope(t, rec.raw[1])
	if env.Type != ToolErrorEnvelopeType || env.Class != ToolErrorClassError {
		t.Fatalf("obálka type/class=%q/%q, čakám %q/%q", env.Type, env.Class, ToolErrorEnvelopeType, ToolErrorClassError)
	}
	if !strings.Contains(env.Error, "rate limit exceeded") {
		t.Fatalf("error=%q, čakám verbatim rate-limit text", env.Error)
	}
}

// TestRunTool_RedactsSecretsFromEvidence — tool output s credential-shaped
// substrings → scrubnuté (tools.RedactOutput) PRED evidence store aj modelom
// ("secrets nikdy v output", AK requirement).
func TestRunTool_RedactsSecretsFromEvidence(t *testing.T) {
	reg := tools.NewCatalog()
	// glpat fixture: built at runtime — same shape/length for the redaction
	// assertions, zero hard-coded credential literal in source (S6690, #350).
	glToken := "glpat-" + strings.Repeat("AbCdEf0123456789XyZw", 1)
	secret := "auth " + glToken + " dsn pg://u:s3cr3tP@h/db Authorization: Bearer abcdef0123456789XyZwQ end"
	tr := &fakeToolRunner{resultFn: func(string, map[string]any) (string, error) {
		return secret, nil
	}}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki_query","args":{"query":"q1"}}`, 5, 5),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: sink, Tools: reg})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v", out.Err)
	}
	if len(rec.raw) != 1 {
		t.Fatalf("raw records=%d, čakám 1", len(rec.raw))
	}
	raw := string(rec.raw[0])
	if strings.Contains(raw, glToken) ||
		strings.Contains(raw, "s3cr3tP") ||
		strings.Contains(raw, "abcdef0123456789XyZwQ") {
		t.Fatalf("evidence obsahuje raw secret: %q", raw)
	}
	if !strings.Contains(raw, "REDACTED") {
		t.Fatalf("evidence neobsahuje REDACTED marker: %q", raw)
	}
	// model tiež dostane redaktovaný output (nie raw secret).
	if hasContent(allContents(llm.reqs), "s3cr3tP") {
		t.Fatalf("model dostal raw secret do kontextu (redaction zlyhala)")
	}
}

// TestRunTool_RegistryNilBehaviorPreserving — bez ToolRegistry (requirement
// nekonfigurovaný) → tool_call prejde na handler (behavior-preserving; doterajšie
// golden testy bez Tools field).
func TestRunTool_RegistryNilBehaviorPreserving(t *testing.T) {
	tr := &fakeToolRunner{}
	rec := &fakeRecorder{}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q1"}}`, 5, 5),
		finalReportResp(),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: tr, EvidenceRecorder: rec, ReportSink: &fakeSink{}})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if tr.calls != 1 || rec.calls != 1 {
		t.Fatalf("tool calls=%d rec=%d, čakám 1/1 (nil registry = staré správanie)", tr.calls, rec.calls)
	}
}

// TestSubAgentWhitelistCrossCheckedAgainstRegistry — všetky mená v
// SubAgentToolWhitelist musia byť registrované v DefaultCatalog (test-time
// validácia, requirement single source of truth). Sub-agent whitelist enforcement
// zostáva v agentloop (SubAgentAllows), ale mená sú viazané na register.
func TestSubAgentWhitelistCrossCheckedAgainstRegistry(t *testing.T) {
	reg := tools.NewCatalog()
	for st, wls := range SubAgentToolWhitelist {
		if err := reg.ValidateWhitelist(string(st), wls); err != nil {
			t.Fatalf("SubAgentToolWhitelist[%s] odkazuje na neregistrovaný nástroj: %v", st, err)
		}
	}
	// sanity: search whitelist má 14 nástrojov (§2.3b).
	if got := len(SubAgentToolWhitelist[SubAgentSearch]); got != 14 {
		t.Fatalf("search whitelist=%d, čakám 14", got)
	}
}

// --- S7 (a): whitelist coverage + (d): per-tool timeout family -------------

// ctxSlowToolRunner — fake handler, ktorý rešpektuje ctx: ak handler trvá
// dlhšie než statement timeout (ctx deadline), vráti ctx.Err (DeadlineExceeded).
// Simuluje pomalý externý tool (loki/prom/...) ktorý nedodrží per-tool timeout.
type ctxSlowToolRunner struct{ d time.Duration }

func (s *ctxSlowToolRunner) Run(ctx context.Context, _ string, _ map[string]any) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(s.d):
		return "done", nil
	}
}

// TestRegisteredTools_WhitelistCoverage — S7 (a): každý registrovaný nástroj je
// buď v niektorej SubAgentToolWhitelist (search/analyze/verify), ALEBO patrí do
// review-ed "lead-only / core / orchestrátor" množiny. Nástroj mimo oboch →
// pad (vynúti deliberate rozhodnutie: pridať do whitelists, alebo zdokumentovať
// ako lead-only). Code whitelists zámerne NEmajú argocd_api/harbor_api (F-309
// search tools) ani docs_query (F-309 verify tool) — všetky prístupné leadovi
// (lead nemá whitelist), nie sub-agentom.
func TestRegisteredTools_WhitelistCoverage(t *testing.T) {
	reg := tools.NewCatalog()
	leadOnlyCore := map[string]bool{
		"call_agent":       true, // orchestrátor: lead spawnuje sub-agentov
		"get_evidence":     true, // core evidence (lead + analyze)
		"list_problems":    true, // core evidence (lead)
		"refetch_evidence": true, // core evidence (lead refetch)
		"argocd_api":       true, // F-309 search tool, lead-only (nie v search whiteliste kódu)
		"harbor_api":       true, // F-309 search tool, lead-only (nie v search whiteliste kódu)
		"docs_query":       true, // F-309 verify tool, lead-only (code verify whitelist = get_evidence+loki+prom)
		// requirement S3: F-311 supplement (discovery hodnôt Loki
		// labelov) — runner-served lead tool, zámerne mimo všetkých
		// SubAgentToolWhitelist (14-pin search ostáva; enforcement pokrýva
		// TestLeadOnlyTools_RejectedForAllSubAgentTypes nižšie).
		"loki_label_values": true,
		// review finding D3: label key introspection — runner-served lead
		// tool, zámerne mimo všetkých SubAgentToolWhitelist.
		"loki_label_names": true,
		// requirement: env-gated quality gate (SONAR_HOST_URL+SONAR_TOKEN)
		// — runner-served lead tool, zámerne mimo všetkých
		// SubAgentToolWhitelist (whitelisty bez zmeny).
		"sonarqube_api": true,
		// review finding: core zápis pamäte (loop-internal intercept) —
		// lead-only, zámerne mimo všetkých SubAgentToolWhitelist.
		"memory_write": true,
	}
	whitelisted := make(map[string]bool)
	for _, wls := range SubAgentToolWhitelist {
		for _, tl := range wls {
			whitelisted[tl] = true
		}
	}
	for _, name := range reg.NameList() {
		if whitelisted[name] || leadOnlyCore[name] {
			continue
		}
		t.Errorf("registrovaný nástroj %q nie je v sub-agent whiteliste ani lead-only/core (S7 (a))", name)
	}
}

// TestLeadOnlyTools_RejectedForAllSubAgentTypes — requirement S3
// lead-only nástroj (loki_label_values) je mimo všetkých
// SubAgentToolWhitelist → SubAgentAllows ho odmietne pre každý sub-agent typ
// (jediný enforcement bod sub-agent volaní, loop.go dispatchToolCall).
// Chráni 14-pin search whitelistu aj write politiku (mimo analyze).
func TestLeadOnlyTools_RejectedForAllSubAgentTypes(t *testing.T) {
	const tool = "loki_label_values"
	for _, st := range []SubAgentType{SubAgentSearch, SubAgentAnalyze, SubAgentVerify} {
		for _, w := range SubAgentToolWhitelist[st] {
			if w == tool {
				t.Fatalf("lead-only nástroj %q je vo whiteliste %s (14-pin/write politika)", tool, st)
			}
		}
		if SubAgentAllows(st, tool) {
			t.Fatalf("SubAgentAllows(%s, %q) = true — lead-only enforcement zlyhal", st, tool)
		}
	}
}

// TestRunTool_PerToolTimeoutFamily_SlowHandler — dispatch aplikuje per-tool
// statement timeout (WBTimeout): pomalý ctx-aware handler (spí dlhšie než
// timeout) → runTool vráti tool_error (ctx deadline), NIE panic. Overené pre
// každú timeout rodinu (F-309: 30s rest / 60s / 45s / core 5s) cez custom
// registry s krátkym timeoutom + handlerom ktorý ho prekročí.
func TestRunTool_PerToolTimeoutFamily_SlowHandler(t *testing.T) {
	families := []struct {
		name    string
		tool    string
		timeout time.Duration
	}{
		{"30s-rest", "k8s_read", 10 * time.Millisecond},
		{"60s", "loki_query", 10 * time.Millisecond},
		{"45s", "web_search", 10 * time.Millisecond},
		{"core-5s", "get_evidence", 10 * time.Millisecond},
	}
	for _, fam := range families {
		t.Run(fam.name, func(t *testing.T) {
			reg := tools.New()
			if err := reg.Register(tools.Spec{Name: fam.tool, Timeout: fam.timeout, ReadOnly: true, Args: syntheticQueryArg()}); err != nil {
				t.Fatal(err)
			}
			slow := &ctxSlowToolRunner{d: 150 * time.Millisecond}
			llm := &fakeLLM{responses: []LLMResponse{
				resp(`{"action":"tool_call","tool":"`+fam.tool+`","args":{"query":"q"}}`, 5, 5),
				finalReportResp(),
			}}
			rec := &fakeRecorder{}
			loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: slow, EvidenceRecorder: rec, ReportSink: &fakeSink{}, Tools: reg})
			out := loop.Run(context.Background(), baseInput())
			if out.Err != nil {
				t.Fatalf("%s: Err=%v, čakám nil (slow handler → tool_error do kontextu, nie crash)", fam.name, out.Err)
			}
			if !hasContent(allContents(llm.reqs), "tool_error") {
				t.Fatalf("%s: slow handler nevrátil tool_error (per-tool statement timeout): %v", fam.name, allContents(llm.reqs))
			}
			// E14: timeout je zlyhaný call → tool_error obálka sa
			// zaznamená (AK-1: model môže citovať zlyhanie), trieda "timeout".
			if rec.calls != 1 {
				t.Fatalf("%s: evidence records=%d, čakám 1 (timeout → tool_error obálka)", fam.name, rec.calls)
			}
			if env := decodeToolErrorEnvelope(t, rec.raw[0]); env.Class != ToolErrorClassTimeout {
				t.Fatalf("%s: obálka class=%q, čakám %q (ctx deadline)", fam.name, env.Class, ToolErrorClassTimeout)
			}
		})
	}
}

// TestRunTool_PerToolTimeout_UnknownHandlerNilRegistry — behavior-preserving:
// bez ToolRegistry (requirement nekonfigurovaný) slow handler NEdostane statement
// timeout (žiadny WBTimeout), timeout nemá kto aplikovať — overenie že timeout
// gate je viazaný na registry (nie na samotný loop).
func TestRunTool_PerToolTimeout_NilRegistryNoGate(t *testing.T) {
	slow := &ctxSlowToolRunner{d: 30 * time.Millisecond}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"loki","args":{"query":"q"}}`, 5, 5),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: slow, EvidenceRecorder: rec, ReportSink: &fakeSink{}})
	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (nil registry: žiadny per-tool timeout gate)", out.Err)
	}
	if rec.calls != 1 {
		t.Fatalf("evidence records=%d, čakám 1 (nil registry: slow handler prejde bez gate)", rec.calls)
	}
}

// Generated/modified by AI Kilo, used model ornith-1.5
