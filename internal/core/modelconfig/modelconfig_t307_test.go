// requirement (#29) per-model generation config unit testy (frozen-spec v1.1
// F-307, §2.3b:166–172). Čisto in-memory (žiadny živý model): overujú
// BINDING palette maticu GenerationConfigFor (presné max_tokens + reasoning_effort
// pre glm-5.3/mimo-2.6-flash/deepseek-v4.1-flash) a zero-value/false pre neznámy +
// prázdny model (behavior-preserving req passthrough). Žiadny enable_thinking
// nikde (U6).
package modelconfig

import "testing"

// TestGenerationConfigFor_Palette — BINDING per-model generačná matica (v1.1;
// glm-5.3 max_tokens 16384 od S1): presné max_tokens + reasoning_effort
// pre každý palette model + ok=true.
func TestGenerationConfigFor_Palette(t *testing.T) {
	cases := []struct {
		model         string
		wantMaxTokens int
		wantEffort    string
	}{
		{"glm-5.3", 16384, "medium"}, // S1 AK-85-1: 8192→16384 (reasoning tokeny v completion, #1972 knife-edge)
		{"mimo-2.6-flash", 4096, "medium"},
		{"deepseek-v4.1-flash", 4096, "low"}, // #193: effort medium→low — backend redeploy 10-17 zmenil enum reasoning_effort (medium → 400); low backend-overené, parita s probe maticou.
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			cfg, ok := GenerationConfigFor(tc.model)
			if !ok {
				t.Fatalf("GenerationConfigFor(%s): ok=false, čakám true (palette)", tc.model)
			}
			if cfg.MaxTokens != tc.wantMaxTokens {
				t.Fatalf("%s: MaxTokens=%d, čakám %d", tc.model, cfg.MaxTokens, tc.wantMaxTokens)
			}
			if cfg.ReasoningEffort != tc.wantEffort {
				t.Fatalf("%s: ReasoningEffort=%q, čakám %q", tc.model, cfg.ReasoningEffort, tc.wantEffort)
			}
		})
	}
}

// TestGenerationConfigFor_Unknown — neznámy + prázdny model → zero-value + false
// (žiaden wire override, caller drží req passthrough, behavior-preserving).
func TestGenerationConfigFor_Unknown(t *testing.T) {
	for _, model := range []string{"", "neznámy-model", "glm-5.3-extra", "GPT-4"} {
		cfg, ok := GenerationConfigFor(model)
		if ok {
			t.Fatalf("GenerationConfigFor(%q): ok=true, čakám false (neznámy)", model)
		}
		if cfg != (GenerationConfig{}) {
			t.Fatalf("GenerationConfigFor(%q): cfg=%+v, čakám zero-value", model, cfg)
		}
	}
}

// Generated/modified by AI Ornith Agent v1.0, used model gti-litellm/ornith-1.0
