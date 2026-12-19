// requirement (#53) DELIVERABLE 4 — gen_ai token usage emission seam. agentloop
// forwardne tokenovú spotrebu KAŽDÉHO úspešného LLM callu do seamu
// TokenUsageRecorder (model + input + output); cmd adaptér tokenUsageMetric ju
// emitne do gen_ai_client_token_usage_total{model,token_type}. Tento test je
// unit-only (rovnaký vzor ako TestFallbackRecorder_RecordsSwitchReason):
// fakeLLM + fakeTokenRec, žiadna telemetry ani DB.
package agentloop

import (
	"context"
	"testing"
)

// tokenCall — jeden zaznamenaný RecordTokens (model + input + output).
type tokenCall struct {
	model  string
	input  int64
	output int64
}

// fakeTokenRec — capture RecordTokens volania (model/input/output).
type fakeTokenRec struct{ calls []tokenCall }

func (f *fakeTokenRec) RecordTokens(_ context.Context, model string, input, output int64) {
	f.calls = append(f.calls, tokenCall{model: model, input: input, output: output})
}

// TestChatWithSlot_RecordsTokenUsageOnSuccess — D4: úspešný LLM call → presne
// jeden RecordTokens s identifikovaným modelom (single Complete cesta: req.Model
// cez llmModel) a správnymi tokenmi (input/output, reasoning už vo TokensOut,
// llm_client.go:138). usedModel musí sedieť s modelom požiadavky.
func TestChatWithSlot_RecordsTokenUsageOnSuccess(t *testing.T) {
	t.Parallel()
	llm := &fakeLLM{responses: []LLMResponse{{Content: "ok", TokensIn: 11, TokensOut: 7}}}
	rec := &fakeTokenRec{}
	loop := NewAgentLoop(Config{
		LLMClient:          llm,
		TokenUsageRecorder: rec,
	})
	_, used, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Model: "glm-test"}, nil)
	if err != nil {
		t.Fatalf("chatWithSlot = %v", err)
	}
	if used != "glm-test" {
		t.Fatalf("used = %q, čakám glm-test (single Complete: req.Model)", used)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("RecordTokens volaný %d×, čakám presne 1 (jeden LLM call): %+v", len(rec.calls), rec.calls)
	}
	if rec.calls[0].model != "glm-test" || rec.calls[0].input != 11 || rec.calls[0].output != 7 {
		t.Errorf("RecordTokens = %+v, čakám model=glm-test, input=11, output=7", rec.calls[0])
	}
}

// TestChatWithSlot_NoTokenUsageOnLLMError — record ONLY on successful parse:
// neúspešný LLM call (transport/garbage/escalation-exhaustion, err != nil) sa
// NEmôže spoľahlivo priradiť → žiadny RecordTokens (inak by sa minulé tokeny
// započítali dvakrát alebo fiktívne).
func TestChatWithSlot_NoTokenUsageOnLLMError(t *testing.T) {
	t.Parallel()
	// fakeLLM bez scripted odpovede → Complete vráti chybu (no more responses).
	llm := &fakeLLM{responses: nil}
	rec := &fakeTokenRec{}
	loop := NewAgentLoop(Config{
		LLMClient:          llm,
		TokenUsageRecorder: rec,
	})
	if _, _, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil); err == nil {
		t.Fatal("čakám chybu LLM callu (fakeLLM bez odpovede)")
	}
	if len(rec.calls) != 0 {
		t.Fatalf("RecordTokens volaný %d× pri chybe, čakám 0 (record only on success): %+v", len(rec.calls), rec.calls)
	}
}

// TestChatWithSlot_NilTokenRecorderIsNoOp — nil seam (requirement #53 nekonfigurovaný)
// = no-op bez panicu; LLM volanie aj budget accounting ostávajú byte-identické
// (nil-seam kultúra, rovnaká guard ako recordVerifierVerdict).
func TestChatWithSlot_NilTokenRecorderIsNoOp(t *testing.T) {
	t.Parallel()
	llm := &fakeLLM{responses: []LLMResponse{{Content: "ok", TokensIn: 3, TokensOut: 4}}}
	loop := NewAgentLoop(Config{LLMClient: llm}) // TokenUsageRecorder = nil
	if _, _, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil); err != nil {
		t.Fatalf("chatWithSlot = %v (nil seam nesmie meniť správanie)", err)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
