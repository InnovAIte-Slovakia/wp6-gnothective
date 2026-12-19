// modelconfig_er49_test.go — review finding: deployment default = code default.
// Helm chart (helm/gnothective/values.yaml configMap.data) musí pinovať verify
// reťaz zhodne s code defaultom po #204 — prázdne GNOT_VERIFY_* dedí search env
// (roleEnvInherit verify→search) a lead primár glm-5.3 zostane vo verify reťazi
// ako fallback; kolízia sa potom deteguje až neskoro cez QuorumDegraded().
//
// Dva uhly: (1) env-sim presne v tvare helm configMap (t.Setenv seam ako cmd),
// (2) priamy reading values.yaml (precedent TestHelmProbesMatchReadyzContract v
// internal/api/readyz_test.go), aby test zlyhal aj keby chart driftol bez zmeny
// env-simu. Čisto in-memory: žiadny živý LLM (Validate dostane paletu priamo).
package modelconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// helmValuesRel — chart values voči tomuto balíku (internal/core/modelconfig).
const helmValuesRel = "../../../helm/gnothective/values.yaml"

// helmVerifyEnv — presné env hodnoty, ktoré helm configMap vyrenderuje po #233.
// Mapovanie values.yaml configMap.data key → env premenná je 1:1 (templates/
// configmap.yaml range + deployment.yaml envFrom configMapRef). Search fallback
// ostáva glm-5.3 (lead primár) zámerne — kolízna poistka sa týka LEN verify.
var helmVerifyEnv = map[string]string{
	EnvLeadPrimary:    "glm-5.3",
	EnvSearchPrimary:  "mimo-2.6-flash",
	EnvSearchFallback: "glm-5.3",
	EnvVerifyPrimary:  "mimo-2.6-flash",
	EnvVerifyFallback: "glm-5.3-flash",
}

// helmAvailableModels — paleta, ktorú /v1/models vracia pre gnothective key
// (§2.3b:153); Validate nad helm reťazami musí prejsť bez zvyšku.
var helmAvailableModels = []string{"glm-5.3", "glm-5.3-flash", "mimo-2.6-flash", "deepseek-v4.1-flash"}

// assertHelmParity — spoločné asserty oboch uhlov: verify reťaz = code default,
// Validate OK, kolícia NIE je garantovaná (AK-1) a glm-5.3-flash má probe aj
// generation config (AK-3).
func assertHelmParity(t *testing.T, c Chains) {
	t.Helper()
	if got := strings.Join(c.Chain(RoleVerify), ","); got != "mimo-2.6-flash,glm-5.3-flash" {
		t.Fatalf("verify=%q, čakám code default {mimo-2.6-flash, glm-5.3-flash} (parita s #204)", got)
	}
	if err := c.Validate(helmAvailableModels); err != nil {
		t.Fatalf("Validate(helm values): %v (helm reťaze musia prejsť proti /v1/models)", err)
	}
	if collides, model := c.QuorumCollisionGuaranteed(); collides {
		t.Fatalf("QuorumCollisionGuaranteed=%v model=%q, čakám false (lead primár nesmie byť vo verify reťazi)", collides, model)
	}
	wantProbe := ProbeOverride{MaxTokens: 32, ReasoningEffort: "low"}
	if got := ProbeOverrideFor(modelGLM53Flash); got != wantProbe {
		t.Fatalf("ProbeOverrideFor(glm-5.3-flash)=%+v, čakám %+v", got, wantProbe)
	}
	cfg, ok := GenerationConfigFor(modelGLM53Flash)
	if !ok {
		t.Fatalf("GenerationConfigFor(glm-5.3-flash): ok=false, čakám per-model config")
	}
	if cfg.MaxTokens != 4096 || cfg.ReasoningEffort != "medium" || cfg.Temperature == nil || *cfg.Temperature != 0.1 {
		t.Fatalf("glm-5.3-flash generation config=%+v, čakám 4096/medium/0.1", cfg)
	}
}

// TestLoad_HelmValuesParity — env-sim helm configMap (t.Setenv seam ako cmd
// wiring): verify reťaz = code default, Validate OK, kolízia false, kalibrácia
// glm-5.3-flash prítomná (#233 AK-1/AK-3).
func TestLoad_HelmValuesParity(t *testing.T) {
	clearModelEnv(t)
	for k, v := range helmVerifyEnv {
		t.Setenv(k, v)
	}
	assertHelmParity(t, loadEnv())
}

// TestHelmValuesFile_VerifyChainParity — číta helm/gnothective/values.yaml
// priamo (verify-only, žiadna editácia chartu) a stavia Load nad jeho
// configMap.data. Stráži chart pin, nielen env-sim: keby values.yaml vrátil
// prázdne GNOT_VERIFY_* (pred-#233 stav), verify by dedil search a test padne.
func TestHelmValuesFile_VerifyChainParity(t *testing.T) {
	values, err := os.ReadFile(filepath.Clean(helmValuesRel))
	if err != nil {
		t.Fatalf("čítanie %s: %v (helm chart musí existovať pre deployment parity)", helmValuesRel, err)
	}
	m := parseHelmConfigMap(t, string(values))

	if got := m[EnvVerifyPrimary]; got != "mimo-2.6-flash" {
		t.Fatalf("values.yaml %s=%q, čakám mimo-2.6-flash (AK-1)", EnvVerifyPrimary, got)
	}
	if got := m[EnvVerifyFallback]; got != "glm-5.3-flash" {
		t.Fatalf("values.yaml %s=%q, čakám glm-5.3-flash (AK-1)", EnvVerifyFallback, got)
	}
	assertHelmParity(t, Load(func(name string) (string, bool) {
		v, ok := m[name]
		return v, ok
	}))
}

// parseHelmConfigMap — plytký parser configMap.data riadkov values.yaml
// (`GNOT_KEY: "value"`); komentáre sa ignorujú. Guard: modelové key-e MUSIA byť
// prítomné, inak test zlyhá namiesto tichého prázdneho lookupu (false-pass).
func parseHelmConfigMap(t *testing.T, values string) map[string]string {
	t.Helper()
	m := make(map[string]string)
	for _, line := range strings.Split(values, "\n") {
		trimmed := strings.TrimSpace(line)
		key, raw, ok := strings.Cut(trimmed, ":")
		if !ok || !strings.HasPrefix(key, "GNOT_") {
			continue
		}
		m[key] = strings.Trim(strings.TrimSpace(raw), `"`)
	}
	for _, key := range []string{
		EnvLeadPrimary, EnvSearchPrimary, EnvSearchFallback,
		EnvVerifyPrimary, EnvVerifyFallback, EnvAnalyzePrimary,
	} {
		if _, ok := m[key]; !ok {
			t.Fatalf("values.yaml neobsahuje configMap key %s (chart drift? parser guard)", key)
		}
	}
	return m
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
