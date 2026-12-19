// modelconfig_q6_test.go — Q6: GNOT_VERIFY_MODEL env separácia
// verifiera (F-404, requirement, R-26). Overuje: (1) vlastné
// verify premenné vyhrajú nad search, (2) nenastavené verify premenné dedía
// search (back-compat = dnešné správanie), (3) obe nenastavené → §2.3b default,
// (4) Validate bez bypassu validuje verify reťaz a menuje skutočný zdroj
// hodnoty, (5) kolízna detekcia (runtime safety net) číta nové premenné.
// Env sa nastavuje cez t.Setenv + os.LookupEnv — rovnaký seam ako cmd wiring.
package modelconfig

import (
	"os"
	"strings"
	"testing"
)

// clearModelEnv — vyčistí všetky model env premenné (vrátane nových verify),
// aby test nezávisel od prostredia runnera; prázdna hodnota = default (Load
// blank toleruje, fail-fast robí config.Load).
func clearModelEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		EnvLeadPrimary, EnvLeadFallback,
		EnvSearchPrimary, EnvSearchFallback,
		EnvAnalyzePrimary, EnvAnalyzeFallback,
		EnvVerifyPrimary, EnvVerifyFallback,
	} {
		t.Setenv(k, "")
	}
}

// loadEnv — Load nad reálnym prostredím (rovnaký seam ako cmd: os.LookupEnv).
func loadEnv() Chains { return Load(os.LookupEnv) }

// TestLoad_VerifyEnvWinsOverSearch — nastavené verify premenné vyhrajú; search
// reťaz zostáva nedotknutá (oddelenie modelu verifiera od search/lead).
func TestLoad_VerifyEnvWinsOverSearch(t *testing.T) {
	clearModelEnv(t)
	t.Setenv(EnvSearchPrimary, "search-primary")
	t.Setenv(EnvSearchFallback, "search-fallback")
	t.Setenv(EnvVerifyPrimary, "verify-primary")
	t.Setenv(EnvVerifyFallback, "verify-fallback")

	c := loadEnv()
	if got := strings.Join(c.Chain(RoleVerify), ","); got != "verify-primary,verify-fallback" {
		t.Fatalf("verify=%q, čakám vlastné verify env", got)
	}
	if got := strings.Join(c.Chain(RoleSearch), ","); got != "search-primary,search-fallback" {
		t.Fatalf("search=%q, čakám nezmenené search env", got)
	}
}

// TestLoad_VerifyInheritsSearchWhenUnset — back-compat: keď GNOT_VERIFY_MODEL
// ani GNOT_VERIFY_FALLBACK nie sú nastavené, verify reťaz = search env (dnešné
// správanie, zero-diff pre existujúce konfigurácie).
func TestLoad_VerifyInheritsSearchWhenUnset(t *testing.T) {
	clearModelEnv(t)
	t.Setenv(EnvSearchPrimary, "search-primary")
	t.Setenv(EnvSearchFallback, "search-fallback")

	if got := strings.Join(loadEnv().Chain(RoleVerify), ","); got != "search-primary,search-fallback" {
		t.Fatalf("verify=%q, čakám dedené search env", got)
	}
}

// TestLoad_VerifyDefaultsWhenAllUnset — obe verify aj search premenné
// nenastavené → §2.3b default reťaz bez lead primára (deployment-aligned,
// #204 note 8341 item 3), bez zmeny oproti predefaultovaniu.
func TestLoad_VerifyDefaultsWhenAllUnset(t *testing.T) {
	clearModelEnv(t)

	if got := strings.Join(loadEnv().Chain(RoleVerify), ","); got != "mimo-2.6-flash,glm-5.3-flash" {
		t.Fatalf("verify=%q, čakám §2.3b default", got)
	}
}

// TestLoad_VerifyPartialOverride — dedenie je PER POZÍCIA: nastavený verify
// primár vyhrá, nenastavený verify fallback dedí search fallback (symmetric
// prípad: nastavený fallback + dedený primár).
func TestLoad_VerifyPartialOverride(t *testing.T) {
	t.Run("primary set, fallback inherits search", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(EnvSearchFallback, "search-fallback")
		t.Setenv(EnvVerifyPrimary, "verify-primary")

		if got := strings.Join(loadEnv().Chain(RoleVerify), ","); got != "verify-primary,search-fallback" {
			t.Fatalf("verify=%q, čakám verify-primary,search-fallback", got)
		}
	})
	t.Run("fallback set, primary inherits search", func(t *testing.T) {
		clearModelEnv(t)
		t.Setenv(EnvSearchPrimary, "search-primary")
		t.Setenv(EnvVerifyFallback, "verify-fallback")

		if got := strings.Join(loadEnv().Chain(RoleVerify), ","); got != "search-primary,verify-fallback" {
			t.Fatalf("verify=%q, čakám search-primary,verify-fallback", got)
		}
	})
}

// TestValidate_VerifyEnvModelRejected — verify reťaz ide cez Validate bez
// bypassu: model mimo /v1/models je odmietnutý a chyba menuje GNOT_VERIFY_MODEL
// + rolu verify (requirement fail-fast kontrakt).
func TestValidate_VerifyEnvModelRejected(t *testing.T) {
	clearModelEnv(t)
	t.Setenv(EnvVerifyPrimary, "ghost-verify")
	c := loadEnv()

	err := c.Validate([]string{"glm-5.3", "mimo-2.6-flash", "deepseek-v4.1-flash"})
	if err == nil {
		t.Fatal("čakám chybu pre ghost-verify (verify reťaz nesmie obísť Validate)")
	}
	if !strings.Contains(err.Error(), EnvVerifyPrimary) {
		t.Fatalf("chyba nemá menovať env %s: %v", EnvVerifyPrimary, err)
	}
	if !strings.Contains(err.Error(), string(RoleVerify)) {
		t.Fatalf("chyba nemá menovať rolu verify: %v", err)
	}
	if !strings.Contains(err.Error(), "ghost-verify") {
		t.Fatalf("chyba nemá menovať model ghost-verify: %v", err)
	}
}

// TestValidate_InheritedVerifyNamesSearchEnv — dedená verify hodnota: chybový
// text menuje premennú, ktorá hodnotu dodala (GNOT_SEARCH_FALLBACK), nie
// nenastavený GNOT_VERIFY_FALLBACK.
func TestValidate_InheritedVerifyNamesSearchEnv(t *testing.T) {
	clearModelEnv(t)
	t.Setenv(EnvSearchFallback, "ghost-search-fb")
	c := loadEnv()

	err := c.Validate([]string{"glm-5.3", "mimo-2.6-flash", "deepseek-v4.1-flash"})
	if err == nil {
		t.Fatal("čakám chybu pre ghost-search-fb")
	}
	want := EnvSearchFallback + " (role " + string(RoleVerify) + ")"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("chyba nemá menovať zdroj %q: %v", want, err)
	}
	if strings.Contains(err.Error(), EnvVerifyFallback) {
		t.Fatalf("chyba nemá menovať nenastavenú %s: %v", EnvVerifyFallback, err)
	}
}

// TestQuorumCollisionGuaranteed_ReadsVerifyEnv — kolízna detekcia (startup
// warning investigate.go/gui.go + runtime precheck quorum.go) číta nové
// premenné: default kolíziu NEgarantuje (verify default neobsahuje lead primár),
// prepis verify fallbacku ju nezmení a nastavenie verify == lead primár ju vráti
// (all-members semantika, #204 note 8341 item 3).
func TestQuorumCollisionGuaranteed_ReadsVerifyEnv(t *testing.T) {
	clearModelEnv(t)
	if collides, model := loadEnv().QuorumCollisionGuaranteed(); collides {
		t.Fatalf("default: collides=%v model=%q, čakám false", collides, model)
	}

	t.Setenv(EnvVerifyFallback, "deepseek-v4.1-flash")
	if collides, model := loadEnv().QuorumCollisionGuaranteed(); collides {
		t.Fatalf("po prepise verify fallback: collides=%v model=%q, čakám false", collides, model)
	}

	// verify primár aj fallback == lead primár → všetci členovia == producent →
	// garantovaná kolízia (all-members semantika).
	t.Setenv(EnvVerifyPrimary, "deepseek-v4.1-flash")
	t.Setenv(EnvVerifyFallback, "deepseek-v4.1-flash")
	if collides, model := loadEnv().QuorumCollisionGuaranteed(); !collides || model != "deepseek-v4.1-flash" {
		t.Fatalf("verify == lead primár: collides=%v model=%q, čakám true/deepseek-v4.1-flash", collides, model)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (note 8341 item 3/S4: default verify expectation bez lead primára; env verify == producent → all-members kolícia true)
