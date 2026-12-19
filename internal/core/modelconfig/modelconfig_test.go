// modelconfig unit testy (requirement #28, deliverable 1). Čisto in-memory: fake
// lookup (žiadny živý env), httptest server pre /v1/models. Overujú: §2.3b
// defaulty, env override, missing env → default, verify dedí search, Validate
// menuje env+rolu, a FetchAvailableModels parser.
package modelconfig

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeLookup — lookup seam z mapy (chybajúci kľúč → absent).
func fakeLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// TestLoad_Defaults: prázdny lookup → všetky reťaze = §2.3b:153 defaulty.
func TestLoad_Defaults(t *testing.T) {
	c := Load(nil)
	if got := c.Chain(RoleLead); strings.Join(got, ",") != "deepseek-v4.1-flash,mimo-2.6-flash" {
		t.Fatalf("lead=%v", got)
	}
	if got := c.Chain(RoleSearch); strings.Join(got, ",") != "mimo-2.6-flash,glm-5.3" {
		t.Fatalf("search=%v", got)
	}
	if got := c.Chain(RoleAnalyze); strings.Join(got, ",") != "deepseek-v4.1-flash,mimo-2.6-flash" {
		t.Fatalf("analyze=%v", got)
	}
	// verify má vlastný default (NIE kópia search): lead primár nesmie byť členom
	// verify reťaze (inak default garantuje kolíziu, #204 note 8341 item 3).
	if got := c.Chain(RoleVerify); strings.Join(got, ",") != "mimo-2.6-flash,glm-5.3-flash" {
		t.Fatalf("verify=%v (čakám deployment-aligned default bez lead primára)", got)
	}
}

// TestLoad_Override: nastavené env prepíše default; nenastavené ostáva default.
func TestLoad_Override(t *testing.T) {
	c := Load(fakeLookup(map[string]string{
		EnvLeadPrimary:    "custom-lead",
		EnvSearchFallback: "custom-search-fb",
	}))
	if got := c.Chain(RoleLead).Primary(); got != "custom-lead" {
		t.Fatalf("lead primary=%q, čakám custom-lead", got)
	}
	// lead fallback nenastavený → default.
	if got := c.Chain(RoleLead)[1]; got != "mimo-2.6-flash" {
		t.Fatalf("lead fallback=%q, čakám default mimo-2.6-flash", got)
	}
	if got := c.Chain(RoleSearch); strings.Join(got, ",") != "mimo-2.6-flash,custom-search-fb" {
		t.Fatalf("search=%v", got)
	}
	// analyze úplne nenastavený → celý default.
	if got := c.Chain(RoleAnalyze); strings.Join(got, ",") != "deepseek-v4.1-flash,mimo-2.6-flash" {
		t.Fatalf("analyze=%v", got)
	}
}

// TestLoad_EmptyEnvFallsBackToDefault: present-but-empty → default (lenivé,
// fail-fast validáciu robí config.Load).
func TestLoad_EmptyEnvFallsBackToDefault(t *testing.T) {
	c := Load(fakeLookup(map[string]string{EnvLeadPrimary: "  "}))
	if got := c.Chain(RoleLead).Primary(); got != "deepseek-v4.1-flash" {
		t.Fatalf("lead primary=%q, čakám deepseek-v4.1-flash (empty → default)", got)
	}
}

// TestValidate_MissingNamesEnvAndRole: člen reťaze mimo /v1/models → chyba
// menuje env premennú + rolu (requirement fail-fast, collect-all).
func TestValidate_MissingNamesEnvAndRole(t *testing.T) {
	c := Load(fakeLookup(map[string]string{
		EnvAnalyzePrimary:  "deepseek-v4.1-flash",
		EnvAnalyzeFallback: "ghost-model", // nie je v available
	}))
	err := c.Validate([]string{"glm-5.3", "mimo-2.6-flash", "deepseek-v4.1-flash"})
	if err == nil {
		t.Fatalf("čakám chybu pre ghost-model")
	}
	if !strings.Contains(err.Error(), EnvAnalyzeFallback) {
		t.Fatalf("chyba nemá menuiť env %s: %v", EnvAnalyzeFallback, err)
	}
	if !strings.Contains(err.Error(), string(RoleAnalyze)) {
		t.Fatalf("chyba nemá menuiť rolu analyze: %v", err)
	}
	if !strings.Contains(err.Error(), "ghost-model") {
		t.Fatalf("chyba nemá menuiť model ghost-model: %v", err)
	}
}

// TestValidate_OK: všetky členy prítomné → nil.
func TestValidate_OK(t *testing.T) {
	c := Load(nil) // defaulty
	if err := c.Validate([]string{"glm-5.3", "glm-5.3-flash", "mimo-2.6-flash", "deepseek-v4.1-flash"}); err != nil {
		t.Fatalf("default reťaze majú prejsť: %v", err)
	}
}

// TestDefaultChain: priamy prístup k defaultu (subagent.go ho používa).
func TestDefaultChain(t *testing.T) {
	if got := DefaultChain(RoleAnalyze).Primary(); got != "deepseek-v4.1-flash" {
		t.Fatalf("analyze default primary=%q", got)
	}
	if got := DefaultChain(RoleVerify); strings.Join(got, ",") != "mimo-2.6-flash,glm-5.3-flash" {
		t.Fatalf("verify default=%v (čakám deployment-aligned reťaz bez lead primára)", got)
	}
}

// TestQuorumCollisionGuaranteed_Default: nový §2.3b default (verify
// mimo-2.6-flash → glm-5.3-flash) NEOBSAHUJE lead primár (glm-5.3) na žiadnej
// pozícii → kolízia NIE je garantovaná a verifikátor beží (#204 note 8341
// item 3; predtým test kotvil collides=true).
func TestQuorumCollisionGuaranteed_Default(t *testing.T) {
	c := Load(nil) // defaulty: lead glm-5.3→mimo, verify mimo→glm-5.3-flash
	collides, model := c.QuorumCollisionGuaranteed()
	if collides {
		t.Fatalf("collides=%v model=%q, čakám false (default neobsahuje lead primár)", collides, model)
	}
	leadPrimary := c.Chain(RoleLead).Primary()
	for _, m := range c.Chain(RoleVerify) {
		if m == leadPrimary {
			t.Fatalf("verify reťaz obsahuje lead primár %q → default by garantoval kolíziu", m)
		}
	}
}

// TestQuorumCollisionGuaranteed_NoCollision: ak verify reťaz NEmá lead primár
// ako fallback člen → kolízia nie je garantovaná (čistý quorum na inom modeli).
func TestQuorumCollisionGuaranteed_NoCollision(t *testing.T) {
	c := Load(fakeLookup(map[string]string{
		EnvLeadPrimary:    "lead-model",
		EnvSearchPrimary:  "verify-model",
		EnvSearchFallback: "verify-fallback", // žiadny z nich != lead-model
	}))
	collides, _ := c.QuorumCollisionGuaranteed()
	if collides {
		t.Fatalf("collides=%v, čakám false (verify reťaz neobsahuje lead primár)", collides)
	}
}

// TestQuorumCollisionGuaranteed_AllMembersCollide: GNOT_VERIFY_MODEL == lead
// primár (a dedený/rovnaký fallback) → KAŽDÝ člen verify reťaze == producent →
// kolízia garantovaná (startup warning + runtime skip). Reálny scenár: operátor
// nastaví verify na lead primár.
func TestQuorumCollisionGuaranteed_AllMembersCollide(t *testing.T) {
	c := Load(fakeLookup(map[string]string{
		EnvLeadPrimary:    "glm-5.3",
		EnvVerifyPrimary:  "glm-5.3",
		EnvVerifyFallback: "glm-5.3",
	}))
	collides, model := c.QuorumCollisionGuaranteed()
	if !collides || model != "glm-5.3" {
		t.Fatalf("collides=%v model=%q, čakám true/glm-5.3 (všetci členovia == producent)", collides, model)
	}
}

// TestFetchAvailableModels: /v1/models httptest → parse id, ignoruj non-2xx.
func TestFetchAvailableModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"glm-5.3"},{"id":"mimo-2.6-flash"},{"id":"ornith-1.5"}]}`))
	}))
	defer srv.Close()
	ids, err := FetchAvailableModels(context.Background(), srv.URL, "test-key")
	if err != nil {
		t.Fatalf("FetchAvailableModels = %v", err)
	}
	if strings.Join(ids, ",") != "glm-5.3,mimo-2.6-flash,ornith-1.5" {
		t.Fatalf("ids=%v", ids)
	}
}

// TestFetchAvailableModels_Non2xx: non-2xx → chyba (nie panic).
func TestFetchAvailableModels_Non2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	if _, err := FetchAvailableModels(context.Background(), srv.URL, "bad"); err == nil {
		t.Fatalf("čakám chybu pre non-2xx")
	}
}

// --- S1: generation config matica (AK-85-1/3, AK-85-4c) ---

// TestGenerationConfigFor_GLM5_3_MaxTokens16384 (AK-85-4c, AK-85-1): glm-5.3
// max_tokens 8192→16384 (reasoning tokeny sa počítajú do completion — #1972
// knife-edge), ReasoningEffort ostáva medium a temperature je 0.1.
func TestGenerationConfigFor_GLM5_3_MaxTokens16384(t *testing.T) {
	cfg, ok := GenerationConfigFor("glm-5.3")
	if !ok {
		t.Fatal("glm-5.3 musí byť v matici")
	}
	if cfg.MaxTokens != 16384 {
		t.Fatalf("glm-5.3 MaxTokens=%d, čakám 16384", cfg.MaxTokens)
	}
	if cfg.ReasoningEffort != "medium" {
		t.Fatalf("glm-5.3 ReasoningEffort=%q, čakám medium (nezmenené)", cfg.ReasoningEffort)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.1 {
		t.Fatalf("glm-5.3 Temperature=%v, čakám 0.1", cfg.Temperature)
	}
	if cfg.Seed != nil {
		t.Fatalf("glm-5.3 Seed=%v, čakám nil (seed je per investigácia, nie per-model)", cfg.Seed)
	}
}

// TestGenerationConfigs_TemperatureAllPaletteModels: všetky tri palette modely
// majú temperature 0.1 + nil seed (S1).
func TestGenerationConfigs_TemperatureAllPaletteModels(t *testing.T) {
	for _, model := range []string{"glm-5.3", "mimo-2.6-flash", "deepseek-v4.1-flash"} {
		cfg, ok := GenerationConfigFor(model)
		if !ok {
			t.Fatalf("%s musí byť v matici", model)
		}
		if cfg.Temperature == nil || *cfg.Temperature != 0.1 {
			t.Fatalf("%s Temperature=%v, čakám 0.1", model, cfg.Temperature)
		}
		if cfg.Seed != nil {
			t.Fatalf("%s Seed=%v, čakám nil", model, cfg.Seed)
		}
	}
}

// TestGenerationConfigFor_UnknownZeroValue: neznámy model → zero-value (nil
// temperature/seed = žiadny wire override, req passthrough, behavior-preserving).
func TestGenerationConfigFor_UnknownZeroValue(t *testing.T) {
	cfg, ok := GenerationConfigFor("neznamy-model")
	if ok {
		t.Fatal("neznámy model nemá byť v matici")
	}
	if cfg.Temperature != nil || cfg.Seed != nil || cfg.MaxTokens != 0 || cfg.ReasoningEffort != "" {
		t.Fatalf("neznámy model cfg=%+v, čakám zero-value", cfg)
	}
}

// TestValidateGenerationConfigs_MatrixOK: BINDING matica je validná (0.1 ∈
// (0,1], žiadna 0.0) → nil.
func TestValidateGenerationConfigs_MatrixOK(t *testing.T) {
	if err := ValidateGenerationConfigs(); err != nil {
		t.Fatalf("matica má byť validná: %v", err)
	}
}

// TestValidateGenerationConfigs_TemperatureRules (AK-85-3): table-driven
// validácia temperature cez dočasnú mutáciu matice — nil OK, 0.1 OK, 1.0 OK,
// 1.1 reject (out of range), -0.1 reject (out of range), 0.0 reject (FORBIDDEN
// greedy degenerácia — aj keď je v rozsahu). Globálna matica sa po každom
// podteste obnoví (žiadny leak medzi testami).
func TestValidateGenerationConfigs_TemperatureRules(t *testing.T) {
	const model = "glm-5.3"
	orig, hadOrig := generationConfigs[model]
	origTemp := orig.Temperature
	defer func() {
		if hadOrig {
			orig.Temperature = origTemp
			generationConfigs[model] = orig
		} else {
			delete(generationConfigs, model)
		}
	}()

	ptr := func(v float64) *float64 { return &v }
	cases := []struct {
		name       string
		temp       *float64
		shouldFail bool
		contains   string
	}{
		{"nil ok", nil, false, ""},
		{"0.1 ok", ptr(0.1), false, ""},
		{"1.0 ok (upper bound)", ptr(1.0), false, ""},
		{"tiniest positive ok", ptr(0.001), false, ""},
		{"1.1 rejected (range)", ptr(1.1), true, "out of range"},
		{"-0.1 rejected (range)", ptr(-0.1), true, "out of range"},
		{"0.0 rejected (forbidden greedy)", ptr(0.0), true, "forbidden"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := generationConfigs[model]
			cfg.Temperature = tc.temp
			generationConfigs[model] = cfg

			err := ValidateGenerationConfigs()
			if tc.shouldFail {
				if err == nil {
					t.Fatalf("temperature=%v: čakám chybu", tc.temp)
				}
				if !strings.Contains(err.Error(), tc.contains) {
					t.Fatalf("err=%v, čakám text %q", err, tc.contains)
				}
				return
			}
			if err != nil {
				t.Fatalf("temperature=%v: neočakávaná chyba: %v", tc.temp, err)
			}
		})
	}
}

// TestValidate_IncludesGenerationConfigErrors: Chains.Validate (chain-membership)
// nesie aj chyby generačnej matice a NEZLOBÍ existujúce správanie (missing model
// error text + generation config error spolu, collect-all).
func TestValidate_IncludesGenerationConfigErrors(t *testing.T) {
	const model = "glm-5.3"
	orig := generationConfigs[model]
	defer func() { generationConfigs[model] = orig }()
	bad := generationConfigs[model]
	bad.Temperature = ptrFloat(0.0) // FORBIDDEN
	generationConfigs[model] = bad

	c := Load(fakeLookup(map[string]string{EnvAnalyzeFallback: "ghost-model"}))
	err := c.Validate([]string{"glm-5.3", "mimo-2.6-flash", "ornith-1.5"})
	if err == nil {
		t.Fatal("čakám chybu (missing ghost-model + forbidden temperature)")
	}
	if !strings.Contains(err.Error(), "ghost-model") {
		t.Fatalf("err=%v, čakám zachovaný chain-membership error pre ghost-model", err)
	}
	if !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("err=%v, čakám generation config error (temperature forbidden)", err)
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: default verify fixture bez lead primára; TestQuorumCollisionGuaranteed_Default pinuje collides=false + all-members env prípad)
