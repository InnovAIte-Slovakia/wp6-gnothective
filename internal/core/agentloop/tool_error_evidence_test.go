package agentloop

// E14 (review finding, item 14) — testy tool_error evidence obálky
// deterministický builder + dvojčlenná taxonómia tried + plná dispatch cesta
// (zlyhaný lead call → Record s obálkou → evidence_id v run accumulátore, aby
// ID nebolo pre claim-ID kontrakt fantóm — AK-1). Čisto in-memory (fakeLLM,
// fakeToolRunner, fakeRecorder), žiadne I/O.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// decodeToolErrorEnvelope — parse obálky z evidence raw_result (test helper).
func decodeToolErrorEnvelope(t *testing.T, raw []byte) ToolErrorEnvelope {
	t.Helper()
	if !json.Valid(raw) {
		t.Fatalf("obálka nie je platný JSON: %q", raw)
	}
	var env ToolErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("dekódovanie obálky: %v (raw=%q)", err, raw)
	}
	return env
}

// TestBuildToolErrorEnvelopeDeterministicAndComplete — builder je
// deterministický (rovnaký vstup → bajtovo rovnaká obálka), nesie všetky
// povinné polia (tool/query/class/ts/error) a triedi chyby na timeout vs error.
func TestBuildToolErrorEnvelopeDeterministicAndComplete(t *testing.T) {
	ts := time.Date(2026, 10, 25, 6, 30, 0, 123456789, time.UTC)
	timeoutCause := fmt.Errorf("loki_query: %w", context.DeadlineExceeded)

	first, err := BuildToolErrorEnvelope("loki_query", `{query="up"}`, timeoutCause, ts)
	if err != nil {
		t.Fatalf("BuildToolErrorEnvelope: %v", err)
	}
	second, err := BuildToolErrorEnvelope("loki_query", `{query="up"}`, timeoutCause, ts)
	if err != nil {
		t.Fatalf("BuildToolErrorEnvelope (2. pokus): %v", err)
	}
	if string(first) != string(second) {
		t.Fatalf("obálka nie je deterministická:\n1: %s\n2: %s", first, second)
	}

	env := decodeToolErrorEnvelope(t, first)
	if env.Type != ToolErrorEnvelopeType {
		t.Fatalf("type=%q, čakám %q", env.Type, ToolErrorEnvelopeType)
	}
	if env.Tool != "loki_query" {
		t.Fatalf("tool=%q, čakám loki_query", env.Tool)
	}
	if env.Query != `{query="up"}` {
		t.Fatalf("query=%q, čakám pôvodnú query", env.Query)
	}
	if env.Class != ToolErrorClassTimeout {
		t.Fatalf("class=%q, čakám %q (ctx deadline)", env.Class, ToolErrorClassTimeout)
	}
	if _, perr := time.Parse(time.RFC3339Nano, env.Ts); perr != nil {
		t.Fatalf("ts=%q nie je RFC3339Nano: %v", env.Ts, perr)
	}
	if !strings.Contains(env.Error, "context deadline exceeded") {
		t.Fatalf("error=%q, čakám verbatim text chyby", env.Error)
	}
	// Token floor claim cesty (citation.minUsableEvidenceTokens = 3) — text musí
	// byť citovateľný; konštanta je neexportovaná v citation balíku, preto 3.
	if got := len(strings.Fields(env.Error)); got < 3 {
		t.Fatalf("error nesie %d tokenov, čakám ≥3 (musí byť citovateľný)", got)
	}

	// Netimeout chyba (handler/breaker/rate-limit/unknown) → trieda "error".
	plain, err := BuildToolErrorEnvelope("zabbix_api", "q", errors.New("zabbix API unavailable"), ts)
	if err != nil {
		t.Fatalf("BuildToolErrorEnvelope (plain): %v", err)
	}
	if got := decodeToolErrorEnvelope(t, plain).Class; got != ToolErrorClassError {
		t.Fatalf("class=%q, čakám %q", got, ToolErrorClassError)
	}
}

// TestDispatchToolErrorEnvelopeRecorded — zlyhaný lead tool call (neznámy
// nástroj) sa PERSISTUJE: recorder dostane obálku so všetkými poľami a vrátené
// evidence_id sa objaví v run accumulátore (root_cause.evidence_ids reportu).
func TestDispatchToolErrorEnvelopeRecorded(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"backdoor_tool","args":{"query":"nxdomain probe"}}`, 5, 5),
		finalReportResp(),
	}}
	rec := &fakeRecorder{}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: rec,
		ReportSink: sink, Tools: tools.NewCatalog(),
	})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (tool_error → loop pokračuje)", out.Err)
	}
	if rec.calls != 1 {
		t.Fatalf("evidence records=%d, čakám 1 (zlyhaný call má záznam — E14)", rec.calls)
	}
	env := decodeToolErrorEnvelope(t, rec.raw[0])
	if env.Type != ToolErrorEnvelopeType || env.Tool != "backdoor_tool" {
		t.Fatalf("obálka type/tool=%q/%q, čakám %q/backdoor_tool", env.Type, env.Tool, ToolErrorEnvelopeType)
	}
	if env.Query != "nxdomain probe" {
		t.Fatalf("query=%q, čakám 'nxdomain probe'", env.Query)
	}
	if env.Class != ToolErrorClassError {
		t.Fatalf("class=%q, čakám %q (neznámy nástroj)", env.Class, ToolErrorClassError)
	}
	if !strings.Contains(env.Error, "unknown tool") {
		t.Fatalf("error=%q, čakám verbatim chybu neznámeho nástroja", env.Error)
	}
	if rec.tools[0] != "backdoor_tool" || rec.queries[0] != "nxdomain probe" {
		t.Fatalf("Record tool/query=%q/%q, čakám zhodu s obálkou", rec.tools[0], rec.queries[0])
	}

	// AK-1 (in-loop časť): ID záznamu musí byť v accumulátore, inak ho
	// enforceClaimIDContract/pruneKnownEvidenceIDs vyhodí ako fantóma.
	rep := sink.reports[0]
	found := false
	for _, id := range rep.RootCause.EvidenceIDs {
		if id == "ev-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("root_cause.evidence_ids=%v, čakám ev-1 (tool_error ID v accumulátore)", rep.RootCause.EvidenceIDs)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
