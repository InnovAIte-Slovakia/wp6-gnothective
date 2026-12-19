// Issue #85/S2 (AK-85-2 + AK-85-4a) — single-model truncation eskalácia PARITA.
// Overuje, že single-model cesta (chatWithSlot empty-chain → CompleteWithFallback
// s prázdnym reťazom → CompleteWithEscalation) a reťazová cesta
// (CompleteWithFallback s [model] → completeWithEscalation) aplikujú IDENTICKÚ
// truncation eskaláciu: rovnaký počet eskalácií, rovnaké escalované max_tokens
// hodnoty na wire, rovnaké classifier rozhodnutia (length+garbage / truncated
// JSON / length+valid-JSON = NIE eskalácia) a rovnaký exhaustion error text.
// httptest servery (žiadne živé LLM) + reálny LiteLLMClient.
package agentloop

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// escalationCaptureServer — captureuje KAŽDÉ wire telo (list) a vracia skript
// odpovedí v poradí callov (posledná sa opakuje). Slúži na porovnanie
// max_tokens sekvencie oboch ciest.
func escalationCaptureServer(script []string) (*httptest.Server, *[]string) {
	bodies := &[]string{}
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*bodies = append(*bodies, string(raw))
		resp := script[len(script)-1]
		if i < len(script) {
			resp = script[i]
		}
		i++
		_, _ = io.WriteString(w, resp)
	}))
	return srv, bodies
}

// wireMaxTokens — vytiahne max_tokens z každého capturovaného tela (poradie
// callov).
func wireMaxTokens(t *testing.T, bodies []string) []int {
	t.Helper()
	out := make([]int, 0, len(bodies))
	for _, b := range bodies {
		var req chatCompletionRequest
		if err := json.Unmarshal([]byte(b), &req); err != nil {
			t.Fatalf("wire telo nie je JSON: %v", err)
		}
		out = append(out, req.MaxTokens)
	}
	return out
}

// singleModelCall — Cesta A: presne to, čo robí chatWithSlot empty-chain vetva
// (l.llm.CompleteWithFallback(ctx, nil, req, onFallback)). Používa ju, keď
// chainFor(role) == nil (ModelChains nekonfigurované).
func singleModelCall(t *testing.T, c *LiteLLMClient, req LLMRequest) (LLMResponse, string, error) {
	t.Helper()
	return c.CompleteWithFallback(context.Background(), nil, req, nil)
}

// chainCall — Cesta B: presne to, čo robí chatWithSlot chain vetva
// (l.llm.CompleteWithFallback(ctx, [model], req, onFallback)).
func chainCall(t *testing.T, c *LiteLLMClient, model string, req LLMRequest) (LLMResponse, string, error) {
	t.Helper()
	return c.CompleteWithFallback(context.Background(), []string{model}, req, nil)
}

// TestEscalationParity_LengthGarbageMaxTokensSequence (AK-85-4a): glm-5.3
// (matica MaxTokens=16384) + 3× length+garbage → obe cesty MUSIA poslať tie isté
// escalované max_tokens [16384, 18432, 20480] a vrátiť rovnaký honest exhaust
// error (rovnaký počet pokusov = 3).
func TestEscalationParity_LengthGarbageMaxTokensSequence(t *testing.T) {
	const model = "glm-5.3"
	script := []string{escLenGarbage, escLenGarbage, escLenGarbage}
	wantTokens := []int{16384, 16384 + 2048, 16384 + 2*2048}

	srvA, bodiesA := escalationCaptureServer(script)
	defer srvA.Close()
	cA := NewLiteLLMClient(srvA.URL, model, testKey)
	_, _, errA := singleModelCall(t, cA, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	srvB, bodiesB := escalationCaptureServer(script)
	defer srvB.Close()
	cB := NewLiteLLMClient(srvB.URL, model, testKey)
	_, _, errB := chainCall(t, cB, model, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	gotA := wireMaxTokens(t, *bodiesA)
	gotB := wireMaxTokens(t, *bodiesB)
	if len(gotA) != len(wantTokens) {
		t.Fatalf("single-model pokusy=%v, čakám %v (1 pokus + 2 eskalácie)", gotA, wantTokens)
	}
	for i := range wantTokens {
		if gotA[i] != wantTokens[i] {
			t.Fatalf("single-model max_tokens[%d]=%d, čakám %d", i, gotA[i], wantTokens[i])
		}
	}
	if len(gotB) != len(gotA) {
		t.Fatalf("chain pokusy=%v vs single %v (počet eskalácií sa líši)", gotB, gotA)
	}
	for i := range gotA {
		if gotB[i] != gotA[i] {
			t.Fatalf("max_tokens sekvencia sa LÍŠI na pokuse %d: single=%d chain=%d", i, gotA[i], gotB[i])
		}
	}
	// Rovnaký honest exhaust error text (length reason) na oboch cestách.
	if errA == nil || errB == nil {
		t.Fatalf("čakám exhaustion chybu na oboch cestách: single=%v chain=%v", errA, errB)
	}
	if errA.Error() != errB.Error() {
		t.Fatalf("exhaust error sa LÍŠI:\n single=%q\n chain =%q", errA.Error(), errB.Error())
	}
	if !strings.Contains(errA.Error(), "finish_reason=length") {
		t.Fatalf("error=%q, čakám length honest reason", errA.Error())
	}
}

// TestEscalationParity_TruncatedJSONEscalatesIdentically (AK-85-4a): odrezaný
// JSON (stop) → 1. eskalácia vráti platný JSON → obe cesty uspejú na TOM istom
// escalovanom max_tokens (16384 → 18432) a vrátia ten istý content. Overuje
// truncated-JSON classifier paritu (nie len length+garbage).
func TestEscalationParity_TruncatedJSONEscalatesIdentically(t *testing.T) {
	const model = "glm-5.3"
	good := `{"action":"final_report","final_report":{"root_cause":{"statement":"s"}}}`
	script := []string{escResp(truncJSON, "stop", 10, 5), escResp(good, "stop", 20, 10)}

	srvA, bodiesA := escalationCaptureServer(script)
	defer srvA.Close()
	cA := NewLiteLLMClient(srvA.URL, model, testKey)
	respA, _, errA := singleModelCall(t, cA, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	srvB, bodiesB := escalationCaptureServer(script)
	defer srvB.Close()
	cB := NewLiteLLMClient(srvB.URL, model, testKey)
	respB, _, errB := chainCall(t, cB, model, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	if errA != nil || errB != nil {
		t.Fatalf("obe cesty mali uspieť: single=%v chain=%v", errA, errB)
	}
	if respA.Content != respB.Content || respA.Content != good {
		t.Fatalf("content sa LÍŠI: single=%q chain=%q", respA.Content, respB.Content)
	}
	if respA.TokensIn != respB.TokensIn || respA.TokensOut != respB.TokensOut {
		t.Fatalf("kumulované tokeny sa LÍŠIA: single=%d/%d chain=%d/%d",
			respA.TokensIn, respA.TokensOut, respB.TokensIn, respB.TokensOut)
	}
	if respA.TokensIn != 30 || respA.TokensOut != 15 {
		t.Fatalf("tokeny=%d/%d, čakám 30/15", respA.TokensIn, respA.TokensOut)
	}
	gotA, gotB := wireMaxTokens(t, *bodiesA), wireMaxTokens(t, *bodiesB)
	if len(gotA) != 2 || len(gotB) != 2 {
		t.Fatalf("pokusy=%d/%d, čakám 2/2 (pokus + 1 eskalácia)", len(gotA), len(gotB))
	}
	if gotA[1] != 16384+2048 || gotB[1] != gotA[1] {
		t.Fatalf("eskalovaná max_tokens sa LÍŠI: single=%v chain=%v", gotA, gotB)
	}
}

// TestEscalationParity_LengthWithValidJSONNotEscalated (AK-85-4a, bod 3):
// finish_reason=length + VALIDNÝ JSON → NIE eskalácia (length+garbage pravidlo:
// eskalácia len keď isGarbage; length s zmysluplným outputom = úspech, repair
// downstream). Obe cesty: presne 1 pokus, max_tokens=16384 (matrica), žiadny
// +2048, content = pôvodný validný JSON.
func TestEscalationParity_LengthWithValidJSONNotEscalated(t *testing.T) {
	const model = "glm-5.3"
	valid := `{"action":"plan"}`
	script := []string{escResp(valid, "length", 10, 5), escGoodStop} // 2. odpoveď NEMÁ nastať

	srvA, bodiesA := escalationCaptureServer(script)
	defer srvA.Close()
	cA := NewLiteLLMClient(srvA.URL, model, testKey)
	respA, _, errA := singleModelCall(t, cA, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	srvB, bodiesB := escalationCaptureServer(script)
	defer srvB.Close()
	cB := NewLiteLLMClient(srvB.URL, model, testKey)
	respB, _, errB := chainCall(t, cB, model, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	if errA != nil || errB != nil {
		t.Fatalf("valid JSON (aj length) = úspech: single=%v chain=%v", errA, errB)
	}
	if respA.Content != valid || respB.Content != valid {
		t.Fatalf("content zmenený: single=%q chain=%q (čakám pôvodný valid)", respA.Content, respB.Content)
	}
	gotA, gotB := wireMaxTokens(t, *bodiesA), wireMaxTokens(t, *bodiesB)
	if len(gotA) != 1 || len(gotB) != 1 {
		t.Fatalf("length+valid JSON sa NESMIE eskalovať: single=%d chain=%d pokusov", len(gotA), len(gotB))
	}
	if gotA[0] != 16384 || gotB[0] != 16384 {
		t.Fatalf("max_tokens=%v/%v, čakám 16384 (matrica, bez eskalácie)", gotA, gotB)
	}
}

// TestEscalationParity_ValidFirstResponseNoOverhead (AK-85-4a, bod 2): validná
// prvá odpoveď → žiadny escalation overhead na ANI jednej ceste: presne 1 pokus,
// max_tokens=16384, content nezmenený, bez +2048.
func TestEscalationParity_ValidFirstResponseNoOverhead(t *testing.T) {
	const model = "glm-5.3"
	good := `{"action":"plan"}`
	script := []string{escResp(good, "stop", 10, 5)}

	srvA, bodiesA := escalationCaptureServer(script)
	defer srvA.Close()
	cA := NewLiteLLMClient(srvA.URL, model, testKey)
	respA, _, errA := singleModelCall(t, cA, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	srvB, bodiesB := escalationCaptureServer(script)
	defer srvB.Close()
	cB := NewLiteLLMClient(srvB.URL, model, testKey)
	respB, _, errB := chainCall(t, cB, model, LLMRequest{Messages: []ChatMessage{{Content: "q"}}})

	if errA != nil || errB != nil {
		t.Fatalf("valid first response: single=%v chain=%v", errA, errB)
	}
	if respA.Content != good || respB.Content != good {
		t.Fatalf("content=%q/%q, čakám %q", respA.Content, respB.Content, good)
	}
	gotA, gotB := wireMaxTokens(t, *bodiesA), wireMaxTokens(t, *bodiesB)
	if len(gotA) != 1 || len(gotB) != 1 {
		t.Fatalf("žiadny overhead: single=%d chain=%d pokusov (čakám 1/1)", len(gotA), len(gotB))
	}
	if gotA[0] != 16384 || gotB[0] != 16384 {
		t.Fatalf("max_tokens=%v/%v, čakám 16384", gotA, gotB)
	}
}

// TestEscalationParity_UnknownModelPassthrough (AK-85-4a): neznámy model (nie
// v matici) → req passthrough max_tokens (4096) + eskalácia +2048 (6144), rovnaké
// na oboch cestách. Overuje, že parita drží aj mimo matice (config-wins nie je
// jediná vetva).
func TestEscalationParity_UnknownModelPassthrough(t *testing.T) {
	const model = "neznamy-model"
	script := []string{escLenGarbage, escLenGarbage, escLenGarbage}

	srvA, bodiesA := escalationCaptureServer(script)
	defer srvA.Close()
	cA := NewLiteLLMClient(srvA.URL, model, testKey)
	_, _, _ = singleModelCall(t, cA, LLMRequest{Messages: []ChatMessage{{Content: "q"}}, MaxTokens: 4096})

	srvB, bodiesB := escalationCaptureServer(script)
	defer srvB.Close()
	cB := NewLiteLLMClient(srvB.URL, model, testKey)
	_, _, _ = chainCall(t, cB, model, LLMRequest{Messages: []ChatMessage{{Content: "q"}}, MaxTokens: 4096})

	gotA, gotB := wireMaxTokens(t, *bodiesA), wireMaxTokens(t, *bodiesB)
	want := []int{4096, 6144, 8192}
	if len(gotA) != len(want) || len(gotB) != len(want) {
		t.Fatalf("pokusy single=%v chain=%v, čakám %v", gotA, gotB, want)
	}
	for i, v := range want {
		if gotA[i] != v || gotB[i] != v {
			t.Fatalf("passthrough max_tokens[%d]=%d/%d, čakám %d", i, gotA[i], gotB[i], v)
		}
	}
}

// TestEscalationParity_LoopEntryEmptyChainEscalatesLikeChain (DE-1a)
// dynamický dôkaz, že PARITA je dosiahnutá cez REÁLNY loop entry — nie len na
// zdieľanej bráne CompleteWithFallback (ako testy vyššie). Dve nezávislé
// inštancie reálneho LiteLLMClient proti dvom httptest skriptom (length+garbage
// ×3 → honest exhaustion):
//
//	Cesta L (loop entry): AgentLoop.chatWithSlot(ctx, in, req, nil) s PRÁZDNYM
//	  reťazom (ModelChains nekonfigurované) na LiteLLMClient → escalatingCompleter
//	  type-assert → CompleteWithEscalation. Toto je presne produkčná single-model
//	  vetva (loop.go:527) — pred #85 volala bare Complete BEZ eskalácie.
//	Cesta C (chain vetva): AgentLoop.chatWithSlot(ctx, in, req, [model]) na tom
//	  istom type klienta → CompleteWithFallback([model]) → completeWithEscalation.
//
// Obe MUSIA poslať na wire tie isté escalované max_tokens [16384, 18432, 20480]
// (glm-5.3 matica + 2048 krok) a vrátiť used=glm-5.3. Tým je vyvrátené tvrdenie,
// že empty-chain vetva je bez eskalácie.
func TestEscalationParity_LoopEntryEmptyChainEscalatesLikeChain(t *testing.T) {
	const model = "glm-5.3"
	script := []string{escLenGarbage, escLenGarbage, escLenGarbage}
	want := []int{16384, 16384 + 2048, 16384 + 2*2048}

	// Cesta L — loop entry, prázdny reťazec (single-model vetva).
	srvL, bodiesL := escalationCaptureServer(script)
	defer srvL.Close()
	cL := NewLiteLLMClient(srvL.URL, model, testKey)
	loopL := NewAgentLoop(Config{LLMClient: cL}) // bez ModelChains → chainFor(role)=nil
	_, usedL, errL := loopL.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil)

	// Cesta C — loop entry, reťazová vetva s tým istým modelom.
	srvC, bodiesC := escalationCaptureServer(script)
	defer srvC.Close()
	cC := NewLiteLLMClient(srvC.URL, model, testKey)
	loopC := NewAgentLoop(Config{LLMClient: cC})
	_, _, errC := loopC.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, []string{model})

	gotL := wireMaxTokens(t, *bodiesL)
	gotC := wireMaxTokens(t, *bodiesC)
	if len(gotL) != len(want) {
		t.Fatalf("empty-chain loop entry pokusy=%v, čakám %v (1 pokus + 2 eskalácie cez chatWithSlot)", gotL, want)
	}
	for i := range want {
		if gotL[i] != want[i] {
			t.Fatalf("empty-chain loop entry max_tokens[%d]=%d, čakám %d (eskalácia sa NEaplikuje)", i, gotL[i], want[i])
		}
	}
	if len(gotC) != len(gotL) {
		t.Fatalf("chain pokusy=%v vs empty-chain %v (počet eskalácií sa líši cez loop entry)", gotC, gotL)
	}
	for i := range gotL {
		if gotC[i] != gotL[i] {
			t.Fatalf("max_tokens sekvencia sa LÍŠI cez loop entry na pokuse %d: empty=%d chain=%d", i, gotL[i], gotC[i])
		}
	}
	// Obe cesty eskalovali ten istý model a vrátili honest exhaustion chybu;
	// usedModel sa v chybovej vetve ZÁMERNE líši: chain exhaustion vracia ""
	// (CompleteWithFallback nemá úspešného člena), empty-chain vracia model
	// identity (chatWithSlot l.530 vracia escalatingModel aj pri chybe). Toto
	// nie je predmetom parity — parita je wire max_tokens sekvencia (vyššie).
	if usedL != model {
		t.Fatalf("empty-chain usedModel=%q, čakám %q (escalatingModel identity)", usedL, model)
	}
	// Exhaustion je honest protocol error (rovnaká trieda chyby na oboch cestách).
	if errL == nil || errC == nil {
		t.Fatalf("čakám exhaustion chybu na oboch cestách: empty=%v chain=%v", errL, errC)
	}
	if !strings.Contains(errL.Error(), "finish_reason=length") {
		t.Fatalf("empty-chain loop entry error=%q, čakám length honest reason", errL.Error())
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
