// Issue #85/S1 (AK-85-4b/4c): wire determinizmus testy pre temperature/seed
// (LLMRequest.Temperature/Seed → chatCompletionRequest, omitempty + zero-value
// passthrough), config-wins precedence temperature z GenerationConfig matice a
// DeriveSeed determinizmus (per investigácia, NU-3). httptest servery (žiadne
// živé LLM); fakeLLM z loop_test.go pre seed injection na loop level.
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

// capturedBodies — server, ktorý captureuje KAŽDÉ wire telo (string) a vrača
// sane completion. Vracia aj pointer na slice, aby test mohol čítať po behu.
func capturedBodies() (*httptest.Server, *[]string) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		_, _ = io.WriteString(w, escGoodStop)
	}))
	return srv, &bodies
}

// TestMarshalCompletionRequest_TemperatureSeedOmittedWhenNil (AK-85-4b): nil
// Temperature/Seed → na wire kľúče ABSENTUJÚ (omitempty; žiadne "temperature":
// null ani "seed":0).
func TestMarshalCompletionRequest_TemperatureSeedOmittedWhenNil(t *testing.T) {
	raw, err := marshalCompletionRequest("m", LLMRequest{
		Messages: []ChatMessage{{Role: "user", Content: "q"}},
	})
	if err != nil {
		t.Fatalf("marshalCompletionRequest = %v", err)
	}
	body := string(raw)
	if strings.Contains(body, "temperature") {
		t.Fatalf("nil temperature sa nemá serializovať: %s", body)
	}
	if strings.Contains(body, "seed") {
		t.Fatalf("nil seed sa nemá serializovať: %s", body)
	}
}

// TestMarshalCompletionRequest_TemperatureSeedPresent (AK-85-4b): nastavené
// hodnoty → kľúče PRÍTOMNÉ s korektnými číslami.
func TestMarshalCompletionRequest_TemperatureSeedPresent(t *testing.T) {
	temp := 0.1
	seed := int64(42)
	raw, err := marshalCompletionRequest("m", LLMRequest{
		Messages:    []ChatMessage{{Role: "user", Content: "q"}},
		Temperature: &temp,
		Seed:        &seed,
	})
	if err != nil {
		t.Fatalf("marshalCompletionRequest = %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, `"temperature":0.1`) {
		t.Fatalf("wire nemá temperature=0.1: %s", body)
	}
	if !strings.Contains(body, `"seed":42`) {
		t.Fatalf("wire nemá seed=42: %s", body)
	}
}

// TestMarshalCompletionRequest_ZeroValuePassthrough (AK-85-4b): explicitná
// pointer-hodnota 0/0.0 sa posiela (zero-value passthrough) — pointer odlišuje
// „neposielať" (nil) od „poslať 0". toto je regresný kontrakt pre omitempty
// rozhodnutie: bez pointera by 0 zmizla z wire.
func TestMarshalCompletionRequest_ZeroValuePassthrough(t *testing.T) {
	zeroTemp := 0.0
	zeroSeed := int64(0)
	raw, err := marshalCompletionRequest("m", LLMRequest{
		Messages:    []ChatMessage{{Role: "user", Content: "q"}},
		Temperature: &zeroTemp,
		Seed:        &zeroSeed,
	})
	if err != nil {
		t.Fatalf("marshalCompletionRequest = %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, `"temperature":0`) {
		t.Fatalf("explicitná 0.0 sa má serializovať (passthrough): %s", body)
	}
	if !strings.Contains(body, `"seed":0`) {
		t.Fatalf("explicitná 0 sa má serializovať (passthrough): %s", body)
	}
}

// TestComplete_TemperatureSeedPassthroughOnWire: cez LiteLLMClient.Complete
// (bez config cesty) req Temperature/Seed sa dostanú na wire; nil → absentné.
func TestComplete_TemperatureSeedPassthroughOnWire(t *testing.T) {
	srv, bodies := capturedBodies()
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "m", testKey)

	temp := 0.1
	seed := int64(7)
	if _, err := c.Complete(context.Background(), LLMRequest{
		Messages:    []ChatMessage{{Role: "user", Content: "q"}},
		Temperature: &temp,
		Seed:        &seed,
	}); err != nil {
		t.Fatalf("Complete = %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("captured bodies=%d, čakám 1", len(*bodies))
	}
	body := (*bodies)[0]
	if !strings.Contains(body, `"temperature":0.1`) || !strings.Contains(body, `"seed":7`) {
		t.Fatalf("wire nemá temperature/seed: %s", body)
	}

	// Nil verzia → absentné kľúče.
	if _, err := c.Complete(context.Background(), LLMRequest{
		Messages: []ChatMessage{{Role: "user", Content: "q"}},
	}); err != nil {
		t.Fatalf("Complete (nil) = %v", err)
	}
	nilBody := (*bodies)[1]
	if strings.Contains(nilBody, "temperature") || strings.Contains(nilBody, "seed") {
		t.Fatalf("nil temperature/seed sa nemajú objaviť: %s", nilBody)
	}
}

// TestCompleteWithFallback_TemperatureFromConfigWhenRequestUnset (AK-85-3):
// req bez temperature + známy model (glm-5.3) → config temperature=0.1 vyhráva
// (wire nesie 0.1); request temperature má prednosť keď je nastavená.
func TestCompleteWithFallback_TemperatureFromConfigWhenRequestUnset(t *testing.T) {
	srv, bodies := capturedBodies()
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	// (1) req bez temperature → config 0.1.
	if _, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm-5.3"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}},
		nil); err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if b := (*bodies)[0]; !strings.Contains(b, `"temperature":0.1`) {
		t.Fatalf("config temperature=0.1 sa nemá aplikovať: %s", b)
	}

	// (2) req s temperature 0.7 → request vyhráva (per-request override).
	override := 0.7
	if _, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm-5.3"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Temperature: &override},
		nil); err != nil {
		t.Fatalf("CompleteWithFallback (override) = %v", err)
	}
	if b := (*bodies)[1]; !strings.Contains(b, `"temperature":0.7`) {
		t.Fatalf("request temperature override sa nemá aplikovať: %s", b)
	}
}

// TestCompleteWithFallback_SeedPreservedAcrossEscalation (AK-85-3): seed z req
// sa nesie na KAŽDÝ pokus (prvý + eskalácie) — determinizmus retried behu.
func TestCompleteWithFallback_SeedPreservedAcrossEscalation(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		// prvý pokus: length+garbage (eskalácia) → 2. pokus sane.
		if len(bodies) == 1 {
			_, _ = io.WriteString(w, escLenGarbage)
			return
		}
		_, _ = io.WriteString(w, escGoodStop)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)

	seed := int64(123456)
	if _, _, err := c.CompleteWithFallback(context.Background(),
		[]string{"glm-5.3"},
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}, Seed: &seed},
		nil); err != nil {
		t.Fatalf("CompleteWithFallback = %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies=%d, čakám 2 (prvý + eskalácia)", len(bodies))
	}
	for i, b := range bodies {
		if !strings.Contains(b, `"seed":123456`) {
			t.Fatalf("pokus %d nemá seed na wire: %s", i+1, b)
		}
	}
}

// TestDeriveSeed_DeterministicAndPositive (AK-85-3 NU-3): rovnaké ID → rovnaký
// seed (replikovateľnosť retried behu); rôzne ID → rôzne seedy (statisticky);
// hodnota je vždy kladná (wire seed musí byť ≥ 1).
func TestDeriveSeed_DeterministicAndPositive(t *testing.T) {
	const id = "0192f0aa-1b2c-7def-8000-abcdef012345"
	first := DeriveSeed(id)
	if second := DeriveSeed(id); second != first {
		t.Fatalf("seed nie je deterministický: %d vs %d", first, second)
	}
	if first < 1 {
		t.Fatalf("seed=%d, čakám ≥ 1 (kladný)", first)
	}

	// Rôzne ID → rôzne seedy (nie garancia pre 2 vzorky, ale kolízia je
	// pravdepodobnostne zanedbateľná; overíme aspoň 8 rôznych ID).
	seen := map[int64]bool{first: true}
	ids := []string{"inv-1", "inv-2", "inv-3", "inv-4", "inv-5", "inv-6", "inv-7", "inv-8"}
	distinct := 1
	for _, s := range ids {
		v := DeriveSeed(s)
		if v < 1 {
			t.Fatalf("DeriveSeed(%q)=%d, čakám ≥ 1", s, v)
		}
		if !seen[v] {
			seen[v] = true
			distinct++
		}
	}
	if distinct < 8 {
		t.Fatalf("distinct seedy=%d z 9 vstupov, čakám ≥ 8 (kolízie sú pravdepodobnostne zanedbateľné)", distinct)
	}
}

// TestChatWithSlot_InjectsSeedFromInvestigationID (AK-85-3): každý LLM request
// v slučke nesie seed odvodený z InvestigationID (determinizmus per
// investigácia) — overené na fakeLLM reqs golden behu (lead + sub-agent zdielajú
// seed jednej investigácie).
func TestChatWithSlot_InjectsSeedFromInvestigationID(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"plan"}`, 5, 5),
		resp(`{"action":"tool_call","tool":"call_agent","args":{"type":"verify","task":"Verify X"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"R","confidence":0.9}}}`, 5, 5), // sub-agent
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"lead done","confidence":0.9,"evidence_ids":[]}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, ToolRunner: &fakeToolRunner{}, EvidenceRecorder: &fakeRecorder{}, ReportSink: &fakeSink{}})

	in := baseInput() // InvestigationID "inv-1"
	out := loop.Run(context.Background(), in)
	if out.Err != nil {
		t.Fatalf("Run = %v", out.Err)
	}
	if len(llm.reqs) < 3 {
		t.Fatalf("reqs=%d, čakám lead + sub-agent requesty", len(llm.reqs))
	}
	want := DeriveSeed(in.InvestigationID)
	for i, r := range llm.reqs {
		if r.Seed == nil {
			t.Fatalf("req[%d] nemá seed (chatWithSlot má injektovať z InvestigationID)", i)
		}
		if *r.Seed != want {
			t.Fatalf("req[%d] seed=%d, čakám %d (per investigácia)", i, *r.Seed, want)
		}
	}

	// Sanity: wire marshal nesie ten seed (nie len struct field).
	raw, err := marshalCompletionRequest("m", llm.reqs[0])
	if err != nil {
		t.Fatalf("marshal = %v", err)
	}
	var wire chatCompletionRequest
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal = %v", err)
	}
	if wire.Seed == nil || *wire.Seed != want {
		t.Fatalf("wire seed=%v, čakám %d", wire.Seed, want)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3
