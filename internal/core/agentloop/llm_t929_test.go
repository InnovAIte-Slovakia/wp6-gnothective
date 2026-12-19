// requirement AK-1/AK-3 wire testy: response_format json_schema obálka
// sa skladá na JEDNOM choke pointe (escalateWithConfig) podľa knoba
// GNOT_SO_ENVELOPE (default on) a per-model schopnosti
// (modelconfig.SupportsStructuredOutputs); modely bez SO podpory dostanú
// request BEZ kľúča + metrický záznam potlačenia (recorder z per-run Config
// cestuje s requestom). httptest servery (žiadne živé LLM); string asserty na
// marshalovanom tele (kľúč prítomný/absentný), nie len struct-field nil.
package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// withSOEnvelopeKnob — nastaví efektívnu hodnotu GNOT_SO_ENVELOPE na čas testu
// cez lookup seam (žiadna env mutácia; restore cez t.Cleanup — house idiom
// llm_max_tokens_env_test.go).
func withSOEnvelopeKnob(t *testing.T, value string, present bool) {
	t.Helper()
	orig := soEnvelopeEnvLookup
	soEnvelopeEnvLookup = func(string) (string, bool) { return value, present }
	t.Cleanup(func() { soEnvelopeEnvLookup = orig })
}

// soEnvelopeNameRE — menový charset json_schema podľa OpenAI (#87): name musí
// matchovať [a-zA-Z0-9_-]{1,64}.
var soEnvelopeNameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// soEnvelopePayloadWire — dekódovaný TVAR HODNOTY response_format.
type soEnvelopePayloadWire struct {
	Type       string `json:"type"`
	JSONSchema struct {
		Name   string          `json:"name"`
		Schema json.RawMessage `json:"schema"`
		Strict bool            `json:"strict"`
	} `json:"json_schema"`
}

// soEnvelopeWire — dekódovaný response_format z CELÉHO wire tela požiadavky.
type soEnvelopeWire struct {
	ResponseFormat soEnvelopePayloadWire `json:"response_format"`
}

// assertSOEnvelopePayload — spoločné asserty tvaru hodnoty response_format
// (type/name/strict/schema bajt-exaktnosť voči EnvelopeSchemaJSON()).
func assertSOEnvelopePayload(t *testing.T, p soEnvelopePayloadWire, ctxDesc string) {
	t.Helper()
	if p.Type != "json_schema" {
		t.Fatalf("%s: type=%q, čakám json_schema", ctxDesc, p.Type)
	}
	if !soEnvelopeNameRE.MatchString(p.JSONSchema.Name) {
		t.Fatalf("%s: name=%q mimo charsetu [a-zA-Z0-9_-]{1,64}", ctxDesc, p.JSONSchema.Name)
	}
	if !p.JSONSchema.Strict {
		t.Fatalf("%s: strict=false, čakám true (#87 GO verdict)", ctxDesc)
	}
	if !bytes.Equal(p.JSONSchema.Schema, EnvelopeSchemaJSON()) {
		t.Fatalf("%s: schema nie je bajt-exaktná EnvelopeSchemaJSON(): %s", ctxDesc, p.JSONSchema.Schema)
	}
}

// TestSOEnvelopeEnabled_KnobSemantics (AK-1): knob semantika — unset → true
// (default zapnuté), "false" → false, "true"/"TRUE" → true, nevalidná/prázdna
// hodnota → true (fail-safe: knob NIKDY ticho nevypne obálku). Riadené lookup
// seamom — žiadna env mutácia.
func TestSOEnvelopeEnabled_KnobSemantics(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		present bool
		want    bool
	}{
		{"unset_default_on", "", false, true},
		{"explicit_false_off", "false", true, false},
		{"explicit_true_on", "true", true, true},
		{"case_and_space_trim", "  TRUE  ", true, true},
		{"invalid_failsafe_on", "bogus", true, true},
		{"present_blank_failsafe_on", "", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withSOEnvelopeKnob(t, tc.value, tc.present)
			if got := SOEnvelopeEnabled(); got != tc.want {
				t.Fatalf("SOEnvelopeEnabled()=%v, čakám %v (value=%q present=%v)", got, tc.want, tc.value, tc.present)
			}
		})
	}
}

// TestSOEnvelopePayload_WireShape (AK-1): package-level payload je validný
// JSON: type=json_schema, name v OpenAI charsete, strict=true a schema
// BAJT-EXAKTNE EnvelopeSchemaJSON() (žiadny map round-trip).
func TestSOEnvelopePayload_WireShape(t *testing.T) {
	if !json.Valid(soEnvelopeWirePayload) {
		t.Fatalf("soEnvelopeWirePayload nie je validný JSON: %s", soEnvelopeWirePayload)
	}
	var p soEnvelopePayloadWire
	if err := json.Unmarshal(soEnvelopeWirePayload, &p); err != nil {
		t.Fatalf("unmarshal payload = %v", err)
	}
	assertSOEnvelopePayload(t, p, "payload")
}

// TestSOEnvelope_KnobOnSOModel_AttachOnWire (AK-1): knob ON (unset) + glm-5.3
// (SO-capable) → wire telo NESIE response_format s bajt-exaktnou schémou, a to
// na OBOCH cestách cez ten istý choke point (reťazová aj empty-chain
// single-model); recorder ostáva bez záznamu (úspech na SO modeli = žiadne
// potlačenie).
func TestSOEnvelope_KnobOnSOModel_AttachOnWire(t *testing.T) {
	withSOEnvelopeKnob(t, "", false) // unset → default ON
	srv, bodies := capturedBodies()
	defer srv.Close()
	// Default model klienta = glm-5.3 (empty-chain vetva ho použije cez
	// EscalatingModel).
	c := NewLiteLLMClient(srv.URL, "glm-5.3", testKey)
	rec := &fakeSOEnvelopeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: c, SOEnvelopeDisabledRecorder: rec})
	ctx := context.Background()

	// (1) Reťazová vetva [glm-5.3] → CompleteWithFallback → escalateWithConfig.
	if _, used, err := loop.chatWithSlot(ctx, baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, []string{"glm-5.3"}); err != nil || used != "glm-5.3" {
		t.Fatalf("chain glm: used=%q err=%v", used, err)
	}
	// (2) Empty-chain single-model vetva (CompleteWithEscalation) — ten istý
	// choke point.
	if _, _, err := loop.chatWithSlot(ctx, baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, nil); err != nil {
		t.Fatalf("empty chain glm: err=%v", err)
	}
	if len(*bodies) != 2 {
		t.Fatalf("bodies=%d, čakám 2", len(*bodies))
	}
	for i, body := range *bodies {
		if !strings.Contains(body, `"response_format"`) {
			t.Fatalf("telo %d nemá response_format pri SO modeli: %s", i, body)
		}
		wire := decodeSOEnvelopeWire(t, body)
		assertSOEnvelopePayload(t, wire.ResponseFormat, "wire telo "+itoa(i))
	}
	if rec.calls != 0 {
		t.Fatalf("potlačenia=%d, čakám 0 (SO model)", rec.calls)
	}
}

// TestSOEnvelope_KnobOnNonSOModel_SuppressAndCount (AK-3): knob ON + deepseek
// (bez SO podpory) → wire kľúč ABSENTNÝ a recorder +1 práve raz — plná cesta
// per-run Config → chatWithSlot (transport recorderu) → choke point.
func TestSOEnvelope_KnobOnNonSOModel_SuppressAndCount(t *testing.T) {
	withSOEnvelopeKnob(t, "", false) // default ON
	srv, bodies := capturedBodies()
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeSOEnvelopeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: c, SOEnvelopeDisabledRecorder: rec})

	_, used, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, []string{"mimo-2.6-flash"})
	if err != nil || used != "mimo-2.6-flash" {
		t.Fatalf("chatWithSlot used=%q err=%v", used, err)
	}
	if body := (*bodies)[0]; strings.Contains(body, "response_format") {
		t.Fatalf("non-SO model nesmie dostať response_format: %s", body)
	}
	if rec.calls != 1 {
		t.Fatalf("potlačenia=%d, čakám práve 1", rec.calls)
	}
}

// TestSOEnvelope_FallbackAttemptSuppressedExactlyOnce (AK-3, spec test 3):
// reťaz [glm-5.3, mimo-2.6-flash], primár 500 → fallback attempt beží BEZ
// response_format + recorder presne 1×; prvý pokus (glm) obálku MÁ.
func TestSOEnvelope_FallbackAttemptSuppressedExactlyOnce(t *testing.T) {
	withSOEnvelopeKnob(t, "", false) // default ON
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		var body chatCompletionRequest
		_ = json.Unmarshal(raw, &body)
		if body.Model == "glm-5.3" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, escGoodStop)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeSOEnvelopeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: c, SOEnvelopeDisabledRecorder: rec})

	_, used, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, []string{"glm-5.3", "mimo-2.6-flash"})
	if err != nil || used != "mimo-2.6-flash" {
		t.Fatalf("chatWithSlot used=%q err=%v (čakám fallback deepseek)", used, err)
	}
	if len(bodies) != 2 {
		t.Fatalf("bodies=%d, čakám 2 (glm pokus + deepseek fallback)", len(bodies))
	}
	if !strings.Contains(bodies[0], `"response_format"`) {
		t.Fatalf("glm pokus má mať obálku: %s", bodies[0])
	}
	if strings.Contains(bodies[1], "response_format") {
		t.Fatalf("deepseek fallback nesmie mať response_format: %s", bodies[1])
	}
	if rec.calls != 1 {
		t.Fatalf("potlačenia=%d, čakám práve 1", rec.calls)
	}
}

// TestSOEnvelope_KnobOff_NeverSentNoCounter (AK-1): knob OFF → response_format
// sa NIKDY neposiela (ani SO modeli) a potlačenia sa NEpočítajú (globálne
// vypnutý knob = rozhodnutie operátora, nie potlačenie modelu).
func TestSOEnvelope_KnobOff_NeverSentNoCounter(t *testing.T) {
	withSOEnvelopeKnob(t, "false", true) // explicit OFF
	srv, bodies := capturedBodies()
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	rec := &fakeSOEnvelopeRecorder{}
	loop := NewAgentLoop(Config{LLMClient: c, SOEnvelopeDisabledRecorder: rec})

	for _, model := range []string{"glm-5.3", "mimo-2.6-flash"} {
		if _, _, err := loop.chatWithSlot(context.Background(), baseInput(),
			LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, []string{model}); err != nil {
			t.Fatalf("chatWithSlot(%s) = %v", model, err)
		}
	}
	for i, body := range *bodies {
		if strings.Contains(body, "response_format") {
			t.Fatalf("knob OFF: telo %d nesie response_format: %s", i, body)
		}
	}
	if rec.calls != 0 {
		t.Fatalf("potlačenia=%d, čakám 0 (knob OFF sa NEpočíta)", rec.calls)
	}
}

// TestSOEnvelope_NilRecorderNoPanic (nil-seam): knob ON + non-SO model BEZ
// recordu (žiadny Config seam) → beh nesmie panikovať; wire kľúč absentný.
func TestSOEnvelope_NilRecorderNoPanic(t *testing.T) {
	withSOEnvelopeKnob(t, "", false) // default ON
	srv, bodies := capturedBodies()
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	loop := NewAgentLoop(Config{LLMClient: c}) // SOEnvelopeDisabledRecorder nil

	if _, _, err := loop.chatWithSlot(context.Background(), baseInput(),
		LLMRequest{Messages: []ChatMessage{{Content: "q"}}}, []string{"mimo-2.6-flash"}); err != nil {
		t.Fatalf("chatWithSlot = %v", err)
	}
	if strings.Contains((*bodies)[0], "response_format") {
		t.Fatalf("non-SO model nesmie dostať obálku: %s", (*bodies)[0])
	}
}

// TestSOEnvelope_ProbeStaysSOFree (regresia): health sonda (Probe) OBCHÁDZA
// choke point — so zapnutým knobom NESMIE niesť response_format (sonda je
// SO-free by construction: vlastné telo bez ResponseFormat).
func TestSOEnvelope_ProbeStaysSOFree(t *testing.T) {
	withSOEnvelopeKnob(t, "", false) // knob ON
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"4"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	c := NewLiteLLMClient(srv.URL, "lead", testKey)
	if err := c.Probe(context.Background(), "glm-5.3"); err != nil {
		t.Fatalf("Probe = %v", err)
	}
	if len(bodies) != 1 || strings.Contains(bodies[0], "response_format") {
		t.Fatalf("health sonda nesmie niesť response_format: %v", bodies)
	}
}

// decodeSOEnvelopeWire — dekóduj response_format z wire tela (Fatalf pri
// neplatnom JSON).
func decodeSOEnvelopeWire(t *testing.T, body string) soEnvelopeWire {
	t.Helper()
	var wire soEnvelopeWire
	if err := json.Unmarshal([]byte(body), &wire); err != nil {
		t.Fatalf("wire telo nie je validný JSON: %v\n%s", err, body)
	}
	return wire
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
