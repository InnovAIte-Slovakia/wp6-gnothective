package config

// Testy requirement: kompletný §4.3 zoznam, defaulty, fail-fast validácia
// (AC: chyba obsahuje MENO premennej) a thread-safe slider RuntimeConfig.
// Bežia pod `-race` (AGENTS.md Testing). Secret hodnoty sa v testoch vyskytujú
// len ako sentinel na overenie, ŽE sa nikde neobjavili — nikdy sa neasertujú
// ako očakávaný výstup.

import (
	"bytes"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
)

const (
	// sentinelKey / sentinelDSN — falošné secret hodnoty. Ich jediné použitie:
	// overiť, že sa nedostali do chybového textu ani do logu.
	sentinelKey = "SENTINEL-LITELLM-KEY-MUST-NOT-LEAK"
	sentinelDSN = "postgres://user:SENTINEL-DSN-PASS@198.51.100.10:5432/orbit_logs"
)

// mapLookup — injectnuteľný env seam (rovnaký vzor ako telemetry.mapGetenv):
// žiadna manipulácia OS prostredia → testy sú paralelne-safe a deterministické.
func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

// requiredEnv — minimum bez defaulty (§4.3): kľúč, DSN, deployment env.
func requiredEnv() map[string]string {
	return map[string]string{
		EnvLiteLLMKey: sentinelKey,
		EnvOrbitDBDSN: sentinelDSN,
		EnvDeployEnv:  DeployDev,
	}
}

// envWith — required minimum + prepísané kľúče (prázdna hodnota = present-but-blank).
func envWith(overrides map[string]string) map[string]string {
	env := requiredEnv()
	for k, v := range overrides {
		env[k] = v
	}
	return env
}

func loadWith(t *testing.T, env map[string]string) (Config, error) {
	t.Helper()
	return LoadFromEnv(mapLookup(env))
}

// Defaulty = hodnoty napísané v §4.3; nesmú sa rozísť s dokumentom.
func TestLoadDefaultsFromDoc043(t *testing.T) {
	cfg, err := loadWith(t, requiredEnv())
	if err != nil {
		t.Fatalf("platná minimalistická env mala prejsť: %v", err)
	}

	urls := map[string]string{
		"LokiBaseURL":    cfg.LokiBaseURL,
		"TempoBaseURL":   cfg.TempoBaseURL,
		"PromBaseURL":    cfg.PromBaseURL,
		"OrbitAPIBase":   cfg.OrbitAPIBase,
		"LiteLLMBaseURL": cfg.LiteLLMBaseURL,
		"OIDCIssuer":     cfg.OIDCIssuer,
		"OTLPEndpoint":   cfg.OTLPEndpoint,
	}
	wantURLs := map[string]string{
		"LokiBaseURL":    DefaultLokiBaseURL,
		"TempoBaseURL":   DefaultTempoBaseURL,
		"PromBaseURL":    DefaultPromBaseURL,
		"OrbitAPIBase":   DefaultOrbitAPIBase,
		"LiteLLMBaseURL": DefaultLiteLLMBaseURL,
		"OIDCIssuer":     DefaultOIDCIssuer,
		"OTLPEndpoint":   DefaultOTLPEndpoint,
	}
	for k, got := range urls {
		if want := wantURLs[k]; got != want {
			t.Errorf("%s defaulta = %q, očakávam §4.3 %q", k, got, want)
		}
	}

	models := map[string]string{
		EnvAgentModel:      cfg.AgentModel,
		EnvSearchModel:     cfg.SearchModel,
		EnvAnalyzeModel:    cfg.AnalyzeModel,
		EnvAgentFallback:   cfg.AgentFallback,
		EnvSearchFallback:  cfg.SearchFallback,
		EnvAnalyzeFallback: cfg.AnalyzeFallback,
		EnvArbiterModel:    cfg.ArbiterModel,
	}
	wantModels := map[string]string{
		EnvAgentModel:      DefaultAgentModel,
		EnvSearchModel:     DefaultSearchModel,
		EnvAnalyzeModel:    DefaultAnalyzeModel,
		EnvAgentFallback:   DefaultAgentFallback,
		EnvSearchFallback:  DefaultSearchFallback,
		EnvAnalyzeFallback: DefaultAnalyzeFallback,
		EnvArbiterModel:    DefaultArbiterModel,
	}
	for env, got := range models {
		if want := wantModels[env]; got != want {
			t.Errorf("%s defaulta = %q, očakávam §4.3 %q", env, got, want)
		}
	}
	// review finding: korpusový priečinok je voliteľný — prázdne = konzumentov
	// default, nikdy tichá náhrada cesty.
	if cfg.QualityCorpusDir != "" {
		t.Errorf("QualityCorpusDir defaulta = %q, očakávam prázdne", cfg.QualityCorpusDir)
	}

	if cfg.MaxConcurrent != DefaultMaxConcurrent {
		t.Errorf("MaxConcurrent = %d, očakávam %d", cfg.MaxConcurrent, DefaultMaxConcurrent)
	}
	if cfg.BudgetTokens != DefaultBudgetTokens {
		t.Errorf("BudgetTokens = %d, očakávam %d", cfg.BudgetTokens, DefaultBudgetTokens)
	}
	// Rozhodnutie majiteľa 2026-11-12 (A/B modelov): lead deepseek-v4.1-flash,
	// budget 1000000 tokenov — pin proti tichej zmene defaultov.
	if DefaultBudgetTokens != 1000000 {
		t.Errorf("DefaultBudgetTokens = %d, očakávam 1000000", DefaultBudgetTokens)
	}
	if DefaultAgentModel != "deepseek-v4.1-flash" {
		t.Errorf("DefaultAgentModel = %q, očakávam deepseek-v4.1-flash", DefaultAgentModel)
	}
	if DefaultAgentFallback != "mimo-2.6-flash" {
		t.Errorf("DefaultAgentFallback = %q, očakávam mimo-2.6-flash", DefaultAgentFallback)
	}
	if cfg.AckTTLMaxHours != DefaultAckTTLMaxHours {
		t.Errorf("AckTTLMaxHours = %d, očakávam %d", cfg.AckTTLMaxHours, DefaultAckTTLMaxHours)
	}
	if cfg.JWKSCacheTTL != DefaultJWKSCacheTTL {
		t.Errorf("JWKSCacheTTL = %v, očakávam %v", cfg.JWKSCacheTTL, DefaultJWKSCacheTTL)
	}
	if cfg.IngestInterval != DefaultIngestInterval {
		t.Errorf("IngestInterval = %v, očakávam %v", cfg.IngestInterval, DefaultIngestInterval)
	}
	wantList := func(name string, got []string, want string) {
		t.Helper()
		if got := strings.Join(got, ","); got != want {
			t.Errorf("%s = %q, očakávam §4.3 %q", name, got, want)
		}
	}
	wantList("MCPServers", cfg.MCPServers, DefaultMCPServers)
	wantList("IngestSources", cfg.IngestSources, DefaultIngestSources)
	// L1 kanály (requirement): defaulty = mená flowov z golden setu
	// §1.2 + penalty 0.3 z §4.1 riadok 216; obe strany kotvy.
	wantList("TriageNoisyFlows", cfg.TriageNoisyFlows, DefaultTriageNoisyFlows)
	wantList("TriageTestFlows", cfg.TriageTestFlows, DefaultTriageTestFlows)
	wantList("TriageConditionFlows", cfg.TriageConditionFlows, DefaultTriageConditionFlows)
	if cfg.TriageNoisePenalty != DefaultTriageNoisePenalty {
		t.Errorf("TriageNoisePenalty = %v, očakávam §4.3 %v", cfg.TriageNoisePenalty, DefaultTriageNoisePenalty)
	}

	identity := map[string]string{
		EnvTelProject:          cfg.TelProject,
		EnvTelServiceNamespace: cfg.TelServiceNamespace,
		EnvTelServiceName:      cfg.TelServiceName,
		EnvOIDCAudience:        cfg.OIDCAudience,
		EnvGUIOIDCClient:       cfg.GUIOIDCClient,
	}
	wantIdentity := map[string]string{
		EnvTelProject:          DefaultTelProject,
		EnvTelServiceNamespace: DefaultTelServiceNS,
		EnvTelServiceName:      DefaultTelServiceName,
		EnvOIDCAudience:        DefaultOIDCAudience,
		EnvGUIOIDCClient:       DefaultGUIOIDCClient,
	}
	for env, got := range identity {
		if want := wantIdentity[env]; got != want {
			t.Errorf("%s defaulta = %q, očakávam §4.3 %q", env, got, want)
		}
	}

	if cfg.LiteLLMKey != sentinelKey || cfg.OrbitDBDSN != sentinelDSN {
		t.Error("povinné secret hodnoty sa muszą preniesť do Config (asertujeme iba prítomnosť)")
	}
}

// Happy path: každá premenná nastavená na platnú hodnotu sa parsuje správne.
func TestLoadExplicitValidValues(t *testing.T) {
	env := envWith(map[string]string{
		EnvLokiBaseURL:         "http://loki.local:3100",
		EnvTempoBaseURL:        "http://tempo.local:3200",
		EnvPromBaseURL:         "http://prom.local:80",
		EnvOrbitAPIBase:        "https://orbit.local/api",
		EnvLiteLLMBaseURL:      "https://litellm.local",
		EnvAgentModel:          "model-a",
		EnvSearchModel:         "model-b",
		EnvAnalyzeModel:        "model-c",
		EnvAgentFallback:       "model-d",
		EnvSearchFallback:      "model-e",
		EnvAnalyzeFallback:     "model-f",
		EnvArbiterModel:        "model-arbiter",
		EnvQualityCorpusDir:    " /tmp/quality-corpus ",
		EnvMCPServers:          " exa , context7 , jina ",
		EnvIngestSources:       "orbit-dev,orbit-prod",
		EnvMaxConcurrent:       "8",
		EnvBudgetTokens:        "123456",
		EnvAckTTLMax:           "168",
		EnvOIDCIssuer:          "https://kc.local/realms/ashlin",
		EnvOIDCAudience:        "custom-api",
		EnvGUIOIDCClient:       "custom-gui",
		EnvJWKSCacheTTL:        "90s",
		EnvOTLPEndpoint:        "https://tempo.local/v1/traces",
		EnvTelProject:          "ashlin",
		EnvTelServiceNamespace: "gnothective",
		EnvTelServiceName:      "gnothective-backend",
		EnvDeployEnv:           DeployLocalDev,
	})

	cfg, err := loadWith(t, env)
	if err != nil {
		t.Fatalf("platná konfigurácia zlyhala: %v", err)
	}
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"LokiBaseURL", cfg.LokiBaseURL, "http://loki.local:3100"},
		{"TempoBaseURL", cfg.TempoBaseURL, "http://tempo.local:3200"},
		{"PromBaseURL", cfg.PromBaseURL, "http://prom.local:80"},
		{"OrbitAPIBase", cfg.OrbitAPIBase, "https://orbit.local/api"},
		{"LiteLLMBaseURL", cfg.LiteLLMBaseURL, "https://litellm.local"},
		{"AgentModel", cfg.AgentModel, "model-a"},
		{"SearchModel", cfg.SearchModel, "model-b"},
		{"AnalyzeModel", cfg.AnalyzeModel, "model-c"},
		{"AgentFallback", cfg.AgentFallback, "model-d"},
		{"SearchFallback", cfg.SearchFallback, "model-e"},
		{"AnalyzeFallback", cfg.AnalyzeFallback, "model-f"},
		{"ArbiterModel", cfg.ArbiterModel, "model-arbiter"},
		{"QualityCorpusDir", cfg.QualityCorpusDir, "/tmp/quality-corpus"},
		{"MaxConcurrent", cfg.MaxConcurrent, 8},
		{"BudgetTokens", cfg.BudgetTokens, 123456},
		{"AckTTLMaxHours", cfg.AckTTLMaxHours, 168},
		{"OIDCIssuer", cfg.OIDCIssuer, "https://kc.local/realms/ashlin"},
		{"OIDCAudience", cfg.OIDCAudience, "custom-api"},
		{"GUIOIDCClient", cfg.GUIOIDCClient, "custom-gui"},
		{"JWKSCacheTTL", cfg.JWKSCacheTTL, 90 * time.Second},
		{"OTLPEndpoint", cfg.OTLPEndpoint, "https://tempo.local/v1/traces"},
		{"TelProject", cfg.TelProject, "ashlin"},
		{"TelServiceNamespace", cfg.TelServiceNamespace, "gnothective"},
		{"TelServiceName", cfg.TelServiceName, "gnothective-backend"},
		{"DeployEnv", cfg.DeployEnv, DeployLocalDev},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, očakávam %v", c.name, c.got, c.want)
		}
	}
	if got := strings.Join(cfg.MCPServers, ","); got != "exa,context7,jina" {
		t.Errorf("MCPServers = %q (trim/zoznam zlyhal)", got)
	}
	if got := strings.Join(cfg.IngestSources, ","); got != "orbit-dev,orbit-prod" {
		t.Errorf("IngestSources = %q", got)
	}
}

// TestLoadIngestSourceFilters — #342: whitelist ingest zdrojov nesie voliteľný
// label filter prostredia (`meno:filter`). Mená ostávajú menami (PullDeps ich
// používa na DB lookup), filter ide do paralelnej mapy.
func TestLoadIngestSourceFilters(t *testing.T) {
	envFilter := `deployment_environment_name="dev"`
	cases := []struct {
		name        string
		raw         string
		wantNames   []string
		wantFilters map[string]string
	}{
		{
			"legacy meno bez filtra",
			"orbit-dev",
			[]string{"orbit-dev"},
			nil,
		},
		{
			"filter prostredia",
			`orbit-dev:` + envFilter,
			[]string{"orbit-dev"},
			map[string]string{"orbit-dev": envFilter},
		},
		{
			"viac zdrojov, filter len na jednom",
			`orbit-dev:` + envFilter + ",orbit-prod",
			[]string{"orbit-dev", "orbit-prod"},
			map[string]string{"orbit-dev": envFilter},
		},
		{
			"medzery okolo mena aj filtra",
			` orbit-dev : ` + envFilter + " ",
			[]string{"orbit-dev"},
			map[string]string{"orbit-dev": envFilter},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadWith(t, envWith(map[string]string{EnvIngestSources: tc.raw}))
			if err != nil {
				t.Fatalf("%s: platná hodnota zlyhala: %v", tc.name, err)
			}
			if got := strings.Join(cfg.IngestSources, ","); got != strings.Join(tc.wantNames, ",") {
				t.Errorf("IngestSources = %q, chcelo sa %q", got, strings.Join(tc.wantNames, ","))
			}
			if len(cfg.IngestSourceFilters) != len(tc.wantFilters) {
				t.Fatalf("IngestSourceFilters = %v, chcelo sa %v", cfg.IngestSourceFilters, tc.wantFilters)
			}
			for src, want := range tc.wantFilters {
				if got := cfg.IngestSourceFilters[src]; got != want {
					t.Errorf("filter[%s] = %q, chcelo sa %q", src, got, want)
				}
			}
		})
	}
}

// TestLoadIngestSourceFilterErrors — #342 D8: JEDEN label matcher na zdroj
// (čiarka je oddeľovač zoznamu), filter bez `=` a prázdny filter sú chyby
// configu. Zoznam sa vráti na defaultu, aby konzument nezbriel.
func TestLoadIngestSourceFilterErrors(t *testing.T) {
	cases := []struct {
		name, raw string
	}{
		{"prázdny filter po dvojbodke", "orbit-dev:"},
		{"filter bez matchera", "orbit-dev:foo"},
		{"prázdne meno zdroja", `:deployment_environment_name="dev"`},
		{"druhý matcher v tej istej položke", `orbit-dev:deployment_environment_name="dev",environment="x"`},
		{"duplicitné meno", `orbit-dev:version="a",orbit-dev:version="b"`},
		{"prázdna položka", ","},
		{"prázdna hodnota premennej", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadWith(t, envWith(map[string]string{EnvIngestSources: tc.raw}))
			if err == nil {
				t.Fatalf("neplatná whitelist %q musí zlyhať", tc.raw)
			}
			if !strings.Contains(err.Error(), EnvIngestSources) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvIngestSources, err)
			}
			if got := strings.Join(cfg.IngestSources, ","); got != DefaultIngestSources {
				t.Errorf("fallback IngestSources = %q, chcelo sa defaulta %q", got, DefaultIngestSources)
			}
			if len(cfg.IngestSourceFilters) != 0 {
				t.Errorf("fallback filtre = %v, chcelo sa prázdne", cfg.IngestSourceFilters)
			}
		})
	}
}

// Fail-fast AC: chýbajúca povinná premenná → chyba s jej MENOM.
// requirement: GNOT_TRIAGE_AVG_INVESTIGATION_HOURS — menovateľ
// throughputu L5 kapacitného alertu (F-209). Defaulta je 20 min
// vyjadrené v hodinách (dimenzionálna kontrola B-5), povolené sú len
// kladné konečné hodnoty: nula by delila priepustnosť nulou, nekonečno by
// ju zneto na nulu ⇒ trvalý kapacitný alert bez významu.
func TestLoadTriageAvgInvestigationHours(t *testing.T) {
	t.Run("defaulta = 20 min v hodinách", func(t *testing.T) {
		cfg, err := loadWith(t, requiredEnv())
		if err != nil {
			t.Fatalf("minimalistická env mala prejsť: %v", err)
		}
		if cfg.TriageAvgInvestigationHours != DefaultTriageAvgInvestigationHours {
			t.Errorf("defaulta = %v, očakávam %v", cfg.TriageAvgInvestigationHours, DefaultTriageAvgInvestigationHours)
		}
		// kotva F-209 B-5: slider 2 ÷ defaulta ⇒ throughput ≈ 6 inv/h
		thr := float64(DefaultMaxConcurrent) / cfg.TriageAvgInvestigationHours
		if d := thr - 6.0; d > 1e-9 || d < -1e-9 {
			t.Errorf("throughput pri defaulte = %v, očakávam ~6 inv/h (F-209 B-5)", thr)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want float64
		}{
			{"1", 1},
			{"0.5", 0.5},
			{"2.5", 2.5},
			{" 0.25 ", 0.25},
			{"1e-2", 0.01},
		} {
			env := envWith(map[string]string{EnvTriageAvgInvestigationHours: tc.in})
			cfg, err := loadWith(t, env)
			if err != nil {
				t.Fatalf("hodnota %q mala prejsť: %v", tc.in, err)
			}
			if cfg.TriageAvgInvestigationHours != tc.want {
				t.Errorf("%q => %v, očakávam %v", tc.in, cfg.TriageAvgInvestigationHours, tc.want)
			}
		}
	})

	t.Run("neplatné hodnoty menia premennú", func(t *testing.T) {
		for _, in := range []string{"0", "-1", "abc", " ", "NaN", "+Inf", "-Inf"} {
			_, err := loadWith(t, envWith(map[string]string{EnvTriageAvgInvestigationHours: in}))
			if err == nil {
				t.Fatalf("hodnota %q musí zlyhať (kladné konečné číslo)", in)
			}
			if !strings.Contains(err.Error(), EnvTriageAvgInvestigationHours) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvTriageAvgInvestigationHours, err)
			}
		}
	})
}

func TestLoadRequiredMissingNamesVariable(t *testing.T) {
	cases := []struct {
		name string
		miss string
	}{
		{"chýba litellm kľúč", EnvLiteLLMKey},
		{"chýba orbit DSN", EnvOrbitDBDSN},
		{"chýba deployment env", EnvDeployEnv},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := requiredEnv()
			delete(env, tc.miss)
			_, err := loadWith(t, env)
			if err == nil {
				t.Fatalf("chýbajúca %s musí zlyhať (fail-fast §4.3)", tc.miss)
			}
			if !strings.Contains(err.Error(), tc.miss) {
				t.Errorf("chyba neobsahuje meno %s: %v", tc.miss, err)
			}
		})
	}
}

// Enum GNOT_DEPLOY_ENV: presne jedna hodnota (case-sensitive, §4.3/§2.8).
func TestLoadDeployEnvEnum(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"dev", DeployDev, false},
		{"staging", DeployStaging, false},
		{"prod", DeployProd, false},
		{"local-dev", DeployLocalDev, false},
		{"neznáma hodnota", "qa", true},
		{"veľkosť písmen neznamená rovnakú hodnotu", "DEV", true},
		{"prázdna hodnota", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadWith(t, envWith(map[string]string{EnvDeployEnv: tc.value}))
			if tc.wantErr && err == nil {
				t.Fatalf("GNOT_DEPLOY_ENV=%q musí zlyhať", tc.value)
			}
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("GNOT_DEPLOY_ENV=%q musí prejsť: %v", tc.value, err)
				}
				return
			}
			if !strings.Contains(err.Error(), EnvDeployEnv) {
				t.Errorf("chyba neobsahuje meno premennej: %v", err)
			}
			if !strings.Contains(err.Error(), "dev|staging|prod|local-dev") {
				t.Errorf("chyba neuvádza povolenú množinu: %v", err)
			}
		})
	}
}

// Fail-fast AC: každá neplatná hodnota → chyba, ktorej text obsahuje MENO
// premennej. Tabuľka pokrýva každý typ overovania (URL, int, csv, duration,
// text, blank-nastavené).
func TestLoadInvalidValuesNameVariable(t *testing.T) {
	cases := []struct {
		name    string
		set     map[string]string
		wantVar string
	}{
		{"loki URL bez hosta", map[string]string{EnvLokiBaseURL: "loki:3100"}, EnvLokiBaseURL},
		{"loki URL neplatná syntax", map[string]string{EnvLokiBaseURL: "http://%zz"}, EnvLokiBaseURL},
		{"tempo URL prázdna", map[string]string{EnvTempoBaseURL: "  "}, EnvTempoBaseURL},
		{"prom URL bez hosta", map[string]string{EnvPromBaseURL: "http://"}, EnvPromBaseURL},
		{"orbit API bez hosta", map[string]string{EnvOrbitAPIBase: "https://"}, EnvOrbitAPIBase},
		{"litellm URL bez hosta", map[string]string{EnvLiteLLMBaseURL: "litellm.example.com"}, EnvLiteLLMBaseURL},
		{"oidc issuer bez hosta", map[string]string{EnvOIDCIssuer: "oidc/realms"}, EnvOIDCIssuer},
		{"otlp endpoint bez hosta", map[string]string{EnvOTLPEndpoint: "tempo:4318"}, EnvOTLPEndpoint},
		{"agent model prázdny", map[string]string{EnvAgentModel: ""}, EnvAgentModel},
		{"search model medzera", map[string]string{EnvSearchModel: "   "}, EnvSearchModel},
		{"analyze model prázdny", map[string]string{EnvAnalyzeModel: ""}, EnvAnalyzeModel},
		{"agent fallback prázdny", map[string]string{EnvAgentFallback: ""}, EnvAgentFallback},
		{"search fallback prázdny", map[string]string{EnvSearchFallback: ""}, EnvSearchFallback},
		{"analyze fallback prázdny", map[string]string{EnvAnalyzeFallback: ""}, EnvAnalyzeFallback},
		{"arbiter model prázdny", map[string]string{EnvArbiterModel: ""}, EnvArbiterModel},
		{"mcp servers prázdne", map[string]string{EnvMCPServers: ""}, EnvMCPServers},
		{"mcp servers prázdna položka", map[string]string{EnvMCPServers: "exa,,jina"}, EnvMCPServers},
		{"ingest sources prázdne", map[string]string{EnvIngestSources: ","}, EnvIngestSources},
		{"max concurrent nuluje semafor", map[string]string{EnvMaxConcurrent: "0"}, EnvMaxConcurrent},
		{"max concurrent záporné", map[string]string{EnvMaxConcurrent: "-3"}, EnvMaxConcurrent},
		{"max concurrent nie je číslo", map[string]string{EnvMaxConcurrent: "dve"}, EnvMaxConcurrent},
		{"budget tokens nula", map[string]string{EnvBudgetTokens: "0"}, EnvBudgetTokens},
		{"budget tokens preradený text", map[string]string{EnvBudgetTokens: "400k"}, EnvBudgetTokens},
		{"ack ttl pod minimom", map[string]string{EnvAckTTLMax: "0"}, EnvAckTTLMax},
		{"ack ttl nad maximom (E6 168)", map[string]string{EnvAckTTLMax: "169"}, EnvAckTTLMax},
		{"oidc audience prázdny", map[string]string{EnvOIDCAudience: ""}, EnvOIDCAudience},
		{"gui client prázdny", map[string]string{EnvGUIOIDCClient: ""}, EnvGUIOIDCClient},
		{"jwks ttl nie je duration", map[string]string{EnvJWKSCacheTTL: "5"}, EnvJWKSCacheTTL},
		{"tel project prázdny", map[string]string{EnvTelProject: ""}, EnvTelProject},
		{"tel namespace prázdny", map[string]string{EnvTelServiceNamespace: ""}, EnvTelServiceNamespace},
		{"tel service name prázdny", map[string]string{EnvTelServiceName: ""}, EnvTelServiceName},
		{"litellm kľúč prázdny", map[string]string{EnvLiteLLMKey: ""}, EnvLiteLLMKey},
		{"orbit dsn prázdny", map[string]string{EnvOrbitDBDSN: "   "}, EnvOrbitDBDSN},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadWith(t, envWith(tc.set))
			if err == nil {
				t.Fatalf("neplatná hodnota %v musí zlyhať", tc.set)
			}
			if !strings.Contains(err.Error(), tc.wantVar) {
				t.Errorf("chyba neobsahuje meno %s: %v", tc.wantVar, err)
			}
		})
	}
}

// Collect-all: viac chýb naraz → všetky mená v jednom returni (nie prvá terbaik).
func TestLoadCollectsAllErrors(t *testing.T) {
	_, err := loadWith(t, envWith(map[string]string{
		EnvLokiBaseURL:   "loki:3100",
		EnvMaxConcurrent: "0",
		EnvAckTTLMax:     "200",
		EnvJWKSCacheTTL:  "5",
		EnvDeployEnv:     "qa",
	}))
	if err == nil {
		t.Fatal("5 neplatných hodnôt musí zlyhať")
	}
	msg := err.Error()
	for _, want := range []string{
		EnvLokiBaseURL, EnvMaxConcurrent, EnvAckTTLMax, EnvJWKSCacheTTL, EnvDeployEnv,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("collect-all chybuje na %s: %v", want, err)
		}
	}
}

// Secret safety: chybový text NIKDY neobsahuje hodnotu secretu, ani keď
// je secret platný a okolo neho ležia iné chyby (AGENTS.md §Git/Issues).
func TestSecretValuesNeverInErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"secret platný + iné chyby", envWith(map[string]string{EnvMaxConcurrent: "0", EnvDeployEnv: "qa"})},
		{"secret prázdny", envWith(map[string]string{EnvLiteLLMKey: "", EnvOrbitDBDSN: ""})},
		{"všetko naraz", envWith(map[string]string{
			EnvLiteLLMKey: " ", EnvAckTTLMax: "999", EnvOTLPEndpoint: "otlp:4318",
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadWith(t, tc.env)
			if err == nil {
				t.Fatal("očakával sa fail-fast")
			}
			msg := err.Error()
			if strings.Contains(msg, sentinelKey) || strings.Contains(msg, "SENTINEL-DSN-PASS") {
				t.Errorf("chyba prezradila secret hodnotu: %v", err)
			}
		})
	}
}

// Chybová hláška secretu obsahuje MENO, nie hodnotu (AC + redakcia).
func TestSecretErrorNamesVariableOnly(t *testing.T) {
	env := requiredEnv()
	delete(env, EnvLiteLLMKey)
	_, err := loadWith(t, env)
	if err == nil {
		t.Fatal("chýbajúci kľúč musí zlyhať")
	}
	if !strings.Contains(err.Error(), EnvLiteLLMKey) {
		t.Errorf("meno premenné chýba: %v", err)
	}
	if strings.Contains(err.Error(), "required") == false {
		t.Errorf("chyba neoznačuje, že ide o povinnú premennú: %v", err)
	}
}

// RuntimeConfig — reload bez restartu (requirement, AK requirement).
func TestRuntimeSliderGetSetValidate(t *testing.T) {
	cfg, err := loadWith(t, envWith(map[string]string{EnvMaxConcurrent: "3"}))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	rt := cfg.Runtime()
	if got := rt.MaxConcurrent(); got != 3 {
		t.Fatalf("počiatočná hodnota = %d, očakávam 3", got)
	}
	if err := rt.SetMaxConcurrent(7); err != nil {
		t.Fatalf("SetMaxConcurrent(7): %v", err)
	}
	if got := rt.MaxConcurrent(); got != 7 {
		t.Errorf("po sete = %d, očakávam 7", got)
	}

	for _, bad := range []int{0, -1} {
		err := rt.SetMaxConcurrent(bad)
		if err == nil {
			t.Fatalf("SetMaxConcurrent(%d) musí zlyhať (≥1)", bad)
		}
		if !strings.Contains(err.Error(), EnvMaxConcurrent) {
			t.Errorf("chyba neobsahuje meno premennej: %v", err)
		}
		if got := rt.MaxConcurrent(); got != 7 {
			t.Errorf("zamietnutá hodnota nesmie zmeniť slider: %d", got)
		}
	}

	if err := rt.SetMaxConcurrent(1); err != nil {
		t.Errorf("dolná hranica 1 musí byť platná: %v", err)
	}
}

// Race test: concurrent čítanie a zápis slidera (go test -race, CMD-2026-003).
func TestRuntimeSliderConcurrentAccess(t *testing.T) {
	rt := Config{MaxConcurrent: DefaultMaxConcurrent}.Runtime()

	var wg sync.WaitGroup
	const workers = 16
	const iterations = 200

	for w := 0; w < workers; w++ {
		wg.Add(2)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				n := 1 + ((i + w) % 8)
				if err := rt.SetMaxConcurrent(n); err != nil {
					t.Errorf("SetMaxConcurrent(%d): %v", n, err)
					return
				}
			}
		}(w)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				if got := rt.MaxConcurrent(); got < 1 || got > 8 {
					t.Errorf("či talý read vidí mimo-rozsahovú hodnotu %d", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// F-801 dependency ping (requirement): periódy + vypínač zoznamu.
// Defaulty sú NAPÍSANÉ v norme (F-801: DB 30 s, Loki 60 s, LLM 60 s
// KC 120 s) — test je kotva, aby sa rozchodili s dokumentom. Nulový alebo
// záporný interval sa odmieta: time.NewTicker by na takej hodnote panicol
// (runtime panic namiesto štartovej chyby = porušenie fail-fast AC).
// GNOT_DEPS_DISABLED je naopak pustý platný (= nič vypnuté).
func TestLoadDepsPingIntervals(t *testing.T) {
	t.Run("defaulty podľa F-801", func(t *testing.T) {
		cfg, err := loadWith(t, requiredEnv())
		if err != nil {
			t.Fatalf("minimalistická env mala prejsť: %v", err)
		}
		if cfg.DepsDBInterval != DefaultDepsDBInterval || DefaultDepsDBInterval != 30*time.Second {
			t.Errorf("DB interval = %v, očakávam 30s (F-801)", cfg.DepsDBInterval)
		}
		if cfg.DepsLokiInterval != DefaultDepsLokiInterval || DefaultDepsLokiInterval != time.Minute {
			t.Errorf("Loki interval = %v, očakávam 60s (F-801)", cfg.DepsLokiInterval)
		}
		if cfg.DepsLLMInterval != DefaultDepsLLMInterval || DefaultDepsLLMInterval != time.Minute {
			t.Errorf("LLM interval = %v, očakávam 60s (F-801)", cfg.DepsLLMInterval)
		}
		if cfg.DepsKeycloakInterval != DefaultDepsKeycloakInterval || DefaultDepsKeycloakInterval != 2*time.Minute {
			t.Errorf("Keycloak interval = %v, očakávam 120s (F-801)", cfg.DepsKeycloakInterval)
		}
		if len(cfg.DepsDisabled) != 0 {
			t.Errorf("DepsDisabled = %v, očakávam prázdny (všetko sledované)", cfg.DepsDisabled)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{
			EnvDepsDBInterval:       "15s",
			EnvDepsLokiInterval:     "2m",
			EnvDepsLLMInterval:      "45s",
			EnvDepsKeycloakInterval: "5m",
			EnvDepsDisabled:         " keycloak , llm ",
		}))
		if err != nil {
			t.Fatalf("platné hodnoty museli prejsť: %v", err)
		}
		if cfg.DepsDBInterval != 15*time.Second || cfg.DepsLokiInterval != 2*time.Minute ||
			cfg.DepsLLMInterval != 45*time.Second || cfg.DepsKeycloakInterval != 5*time.Minute {
			t.Errorf("intervaly sa neprepísali: %+v", cfg)
		}
		if got := strings.Join(cfg.DepsDisabled, ","); got != "keycloak,llm" {
			t.Errorf("DepsDisabled = %q, očakávam keycloak,llm (trim)", got)
		}
	})

	t.Run("pustá hodnota vypínača je platná", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{EnvDepsDisabled: ""}))
		if err != nil {
			t.Fatalf("GNOT_DEPS_DISABLED='' musí prejsť (nič vypnuté): %v", err)
		}
		if len(cfg.DepsDisabled) != 0 {
			t.Errorf("DepsDisabled = %v, očakávam prázdny", cfg.DepsDisabled)
		}
	})

	t.Run("neplatné hodnoty menia premennú", func(t *testing.T) {
		for _, tc := range []struct {
			varName string
			value   string
		}{
			{EnvDepsDBInterval, "0"},
			{EnvDepsDBInterval, "0s"},
			{EnvDepsDBInterval, "-5s"},
			{EnvDepsDBInterval, "abc"},
			{EnvDepsDBInterval, " "},
			{EnvDepsLokiInterval, "30"},
			{EnvDepsLLMInterval, "0s"},
			{EnvDepsKeycloakInterval, "-1m"},
			{EnvDepsKeycloakInterval, "5"},
		} {
			_, err := loadWith(t, envWith(map[string]string{tc.varName: tc.value}))
			if err == nil {
				t.Fatalf("%s=%q musí zlyhať (kladná perióda)", tc.varName, tc.value)
			}
			if !strings.Contains(err.Error(), tc.varName) {
				t.Errorf("chyba neobsahuje meno %s: %v", tc.varName, err)
			}
		}
	})

	t.Run("prázdna položka zoznamu je chyba", func(t *testing.T) {
		_, err := loadWith(t, envWith(map[string]string{EnvDepsDisabled: "loki,,llm"}))
		if err == nil {
			t.Fatal("GNOT_DEPS_DISABLED='loki,,llm' musí zlyhať")
		}
		if !strings.Contains(err.Error(), EnvDepsDisabled) {
			t.Errorf("chyba neobsahuje meno premennej: %v", err)
		}
	})
}

// Triage L1 kanály (requirement, F-201): tri flow-mená zoznamy
// sú optionalCSVVar — PRÁZDNA HODNOTA je platná (= kanál bez explicitných
// mien, routing padá na FlowType enum), prázdna POLOŽKA ostáva chyba.
// GNOT_TRIAGE_NOISE_PENALTY je boundedFloatVar <0,1>: 0 = penalty vypnutá
// (platná!), mimo rozsah/NaN/±Inf = chyba menujúca premennú. Chyba NESMIE
// obsahovať „hours" — jednotka patrí len AVG_INVESTIGATION_HOURS
// (pitfall note: jednotka v texte práve tam, kde skutočne je).
func TestLoadTriageL1Channels(t *testing.T) {
	t.Run("defaulty + platné prepísanie", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{
			EnvTriageNoisyFlows:     "regex_error_scanner, other_noisy",
			EnvTriageNoisePenalty:   "0.55",
			EnvTriageTestFlows:      "custom_test",
			EnvTriageConditionFlows: "cond_a,cond_b",
		}))
		if err != nil {
			t.Fatalf("platné hodnoty museli prejsť: %v", err)
		}
		if got := strings.Join(cfg.TriageNoisyFlows, ","); got != "regex_error_scanner,other_noisy" {
			t.Errorf("NoisyFlows = %q (trim zlyhal)", got)
		}
		if cfg.TriageNoisePenalty != 0.55 {
			t.Errorf("NoisePenalty = %v, očakávam 0.55", cfg.TriageNoisePenalty)
		}
		if got := strings.Join(cfg.TriageTestFlows, ","); got != "custom_test" {
			t.Errorf("TestFlows = %q", got)
		}
		if got := strings.Join(cfg.TriageConditionFlows, ","); got != "cond_a,cond_b" {
			t.Errorf("ConditionFlows = %q", got)
		}
	})

	t.Run("prázdna hodnota zoznamov je platná", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{
			EnvTriageNoisyFlows:     "",
			EnvTriageTestFlows:      "  ",
			EnvTriageConditionFlows: "",
		}))
		if err != nil {
			t.Fatalf("pusté zoznamy musia prejsť (optionalCSVVar): %v", err)
		}
		if len(cfg.TriageNoisyFlows) != 0 || len(cfg.TriageTestFlows) != 0 || len(cfg.TriageConditionFlows) != 0 {
			t.Errorf("pustá hodnota = žiadne položky, got %+v", cfg)
		}
	})

	t.Run("prázdna položka je chyba", func(t *testing.T) {
		for _, v := range []string{EnvTriageNoisyFlows, EnvTriageTestFlows, EnvTriageConditionFlows} {
			_, err := loadWith(t, envWith(map[string]string{v: "a,,b"}))
			if err == nil {
				t.Fatalf("%s='a,,b' musí zlyhať", v)
			}
			if !strings.Contains(err.Error(), v) {
				t.Errorf("chyba neobsahuje meno %s: %v", v, err)
			}
		}
	})

	t.Run("penalty hrany a platné hodnoty", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want float64
		}{
			{"0", 0},     // penalty vypnutá = platná prevádzková voľba
			{"1", 1},     // plné znehodnotenie = platná hrana
			{"0.3", 0.3}, // defaulta dokumentu
			{" 0.75 ", 0.75},
		} {
			cfg, err := loadWith(t, envWith(map[string]string{EnvTriageNoisePenalty: tc.in}))
			if err != nil {
				t.Fatalf("penalty %q musí prejsť: %v", tc.in, err)
			}
			if cfg.TriageNoisePenalty != tc.want {
				t.Errorf("penalty %q => %v, očakávam %v", tc.in, cfg.TriageNoisePenalty, tc.want)
			}
		}
	})

	t.Run("neplatná penalty menuje premennú bez jednotky", func(t *testing.T) {
		for _, in := range []string{"-0.1", "1.5", "-1", "abc", " ", "NaN", "+Inf", "-Inf"} {
			_, err := loadWith(t, envWith(map[string]string{EnvTriageNoisePenalty: in}))
			if err == nil {
				t.Fatalf("penalty %q musí zlyhať (konečné číslo <0,1>)", in)
			}
			if !strings.Contains(err.Error(), EnvTriageNoisePenalty) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvTriageNoisePenalty, err)
			}
			if strings.Contains(err.Error(), "hours") {
				t.Errorf("chyba penalty obsahuje cudziu jednotku hours: %v", err)
			}
		}
	})
}

// TriageAckRevalidate (requirement): GNOT_TRIAGE_ACK_REVALIDATE je
// perióda re-validácie utlmených flowov. Defaulta 24 h je NORMOU viazaná
// hodnota, nie ladenie; helper je posDurVar, teda nula aj
// záporná hodnota sú ŠTARTOVACIA CHYBA (hodnota ide do time.NewTicker —
// panic namiesto chyby by porušil fail-fast AC).
func TestLoadTriageAckRevalidate(t *testing.T) {
	t.Run("defaulta 24 h (docs/03:257)", func(t *testing.T) {
		cfg, err := loadWith(t, requiredEnv())
		if err != nil {
			t.Fatalf("minimalistická env mala prejsť: %v", err)
		}
		if cfg.TriageAckRevalidate != 24*time.Hour {
			t.Errorf("TriageAckRevalidate = %v, očakávam 24h (norma, nie ladenie)", cfg.TriageAckRevalidate)
		}
		if DefaultTriageAckRevalidate != 24*time.Hour {
			t.Errorf("DefaultTriageAckRevalidate = %v, očakávam 24h", DefaultTriageAckRevalidate)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		for _, tc := range []struct {
			value string
			want  time.Duration
		}{
			{"6h", 6 * time.Hour},
			{"48h", 48 * time.Hour},
			{"90m", 90 * time.Minute},
			{"45s", 45 * time.Second}, // testovacie hrubé zrnitosť povolená
		} {
			cfg, err := loadWith(t, envWith(map[string]string{EnvTriageAckRevalidate: tc.value}))
			if err != nil {
				t.Fatalf("%s=%q musí prejsť: %v", EnvTriageAckRevalidate, tc.value, err)
			}
			if cfg.TriageAckRevalidate != tc.want {
				t.Errorf("%s=%q → %v, očakávam %v (násobok práve raz — PIT-2026-0046)",
					EnvTriageAckRevalidate, tc.value, cfg.TriageAckRevalidate, tc.want)
			}
		}
	})

	t.Run("neplatné hodnoty menujú premennú", func(t *testing.T) {
		for _, v := range []string{"0", "0s", "-24h", "abc", " ", "24"} {
			_, err := loadWith(t, envWith(map[string]string{EnvTriageAckRevalidate: v}))
			if err == nil {
				t.Fatalf("%s=%q musí zlyhať (kladná perióda)", EnvTriageAckRevalidate, v)
			}
			if !strings.Contains(err.Error(), EnvTriageAckRevalidate) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvTriageAckRevalidate, err)
			}
		}
	})

	// Prázdna hodnota = CHYBA (nie tichá defaulta): explicitné nastavenie na
	// prázdno je operátorská chyba, rovnaká semantika ako ostatné §4.3 premenné.
	t.Run("prázdna hodnota je chyba", func(t *testing.T) {
		_, err := loadWith(t, envWith(map[string]string{EnvTriageAckRevalidate: ""}))
		if err == nil {
			t.Fatalf("%s='' musí zlyhať", EnvTriageAckRevalidate)
		}
		if !strings.Contains(err.Error(), EnvTriageAckRevalidate) {
			t.Errorf("chyba neobsahuje meno premennej: %v", err)
		}
	})
}

// TriageResolveAfter (CR-135-1): GNOT_TRIAGE_RESOLVE_AFTER je okno
// stale → resolved pre lifecycle auto-resolve sweep. Defaulta 168 h (7 dní) je
// zrkadlo triage.ResolveAfter (viazaná norma §2.4b), nie ladenie
// helper je posDurVar, teda nula/záporná = ŠTARTOVACIA CHYBA (resolveAfter ide
// do DB filtra aj triage.NextStateWithin; nula by resolvla všetky stale naraz —
// resolved je terminálny, nezvratný bez recidívy).
func TestLoadTriageResolveAfter(t *testing.T) {
	t.Run("defaulta 168 h (7 dní = triage.ResolveAfter)", func(t *testing.T) {
		cfg, err := loadWith(t, requiredEnv())
		if err != nil {
			t.Fatalf("minimalistická env mala prejsť: %v", err)
		}
		if cfg.TriageResolveAfter != 168*time.Hour {
			t.Errorf("TriageResolveAfter = %v, očakávam 168h (7 dní)", cfg.TriageResolveAfter)
		}
		if DefaultTriageResolveAfter != 168*time.Hour {
			t.Errorf("DefaultTriageResolveAfter = %v, očakávam 168h", DefaultTriageResolveAfter)
		}
	})

	t.Run("platné prepísanie (skracuje/ predlžuje okno)", func(t *testing.T) {
		for _, tc := range []struct {
			value string
			want  time.Duration
		}{
			{"1h", time.Hour},
			{"24h", 24 * time.Hour},
			{"336h", 336 * time.Hour},
		} {
			cfg, err := loadWith(t, envWith(map[string]string{EnvTriageResolveAfter: tc.value}))
			if err != nil {
				t.Fatalf("%s=%q musí prejsť: %v", EnvTriageResolveAfter, tc.value, err)
			}
			if cfg.TriageResolveAfter != tc.want {
				t.Errorf("%s=%q → %v, očakávam %v", EnvTriageResolveAfter, tc.value, cfg.TriageResolveAfter, tc.want)
			}
		}
	})

	t.Run("neplatné hodnoty menujú premennú", func(t *testing.T) {
		for _, v := range []string{"0", "0s", "-168h", "abc", " ", "168"} {
			_, err := loadWith(t, envWith(map[string]string{EnvTriageResolveAfter: v}))
			if err == nil {
				t.Fatalf("%s=%q musí zlyhať (kladná perióda)", EnvTriageResolveAfter, v)
			}
			if !strings.Contains(err.Error(), EnvTriageResolveAfter) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvTriageResolveAfter, err)
			}
		}
	})

	t.Run("prázdna hodnota je chyba", func(t *testing.T) {
		_, err := loadWith(t, envWith(map[string]string{EnvTriageResolveAfter: ""}))
		if err == nil {
			t.Fatalf("%s='' musí zlyhať", EnvTriageResolveAfter)
		}
	})
}

// TestTriageResolveAfterDefaultMatchesCoreNorm — cross-package kotva
// (CR-135-1). DefaultTriageResolveAfter zrkadlí triage.ResolveAfter
// (7 dní, §2.4b): config nesmie importovať triage (F-201 precedens
// kanonické konštanty ostávajú čistý údaj), preto sa hodnota opakuje v dvoch
// balíkoch a tento test drží obe strany na jednej hodnote (rovnaký režim kotvy
// ako TestTriageAckRevalidateDefaultMatchesCoreNorm).
func TestTriageResolveAfterDefaultMatchesCoreNorm(t *testing.T) {
	if DefaultTriageResolveAfter != triage.ResolveAfter {
		t.Errorf("DefaultTriageResolveAfter = %v, triage.ResolveAfter = %v — musia sedieť (docs/02 §2.4b, 7 dní)",
			DefaultTriageResolveAfter, triage.ResolveAfter)
	}
}

// TestTriageAckRevalidateDefaultMatchesCoreNorm — cross-package kotva
// (requirement). DefaultTriageAckRevalidate zrkadľuje
// triage.DefaultAckRevalidateEvery („Re-validácia default každých
// 24 h"). config NESMIE importovať triage (obe core, ale L1Channels/kanonické
// konštanty ostávajú čistý údaj bez väzby na loader — F-201 precedens)
// preto sa hodnota opakuje v dvoch balíkoch a tento test drží obe strany na
// jednej hodnote. Rovnaký režim kotvy ako triage/l1_test.go a
// statetracker_test.go (tam test kotví config defaultu z triage strany), len
// obráteným smerom: tu testuje config balík a importuje triage LEN v testoch
// (config non-test importuje len stdlib → cyklus nemôže vzniknúť).
func TestTriageAckRevalidateDefaultMatchesCoreNorm(t *testing.T) {
	if DefaultTriageAckRevalidate != triage.DefaultAckRevalidateEvery {
		t.Errorf("DefaultTriageAckRevalidate = %v, triage.DefaultAckRevalidateEvery = %v — musia sedieť (docs/03:257, 24 h)",
			DefaultTriageAckRevalidate, triage.DefaultAckRevalidateEvery)
	}
}

// cursorSentinel — falošná „tajná" hodnota kurzorového kľúča. Jediné použitie:
// dokázať, že ju chybový text nezverejní (rovnaký režim ako sentinelKey).
const cursorSentinel = "SENTINEL-CURSOR-KEY-MUST-NOT-LEAK"

// cursorHex — dekódovať hex na očakávané bajty (testuje proti tej istej
// knižnici, čo loader — zámerne: merá sa Forma a dĺžka, nie parser sám).
func cursorHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("kurzorový testový vstup nie je hex: %v", err)
	}
	return b
}

// TestLoadCursorHMACKey — GNOT_CURSOR_HMAC_KEY (S6, requirement)
// VOLITEĽNý hex kľúč presnej dĺžky, tri stavy.
//
// Prečo voliteľný a nie povinný: minimálna binárka bez kurzorových endpointov
// (CI brána ci/openapi-validate) kľúč nepotrebuje a brána je červená pri
// chýbajúcej povinnej premennéj. Povinnosť vynucuje až konzument (kurzorový
// handler → 500), loader len odmietne ZLE ZADANÝ kľúč.
func TestLoadCursorHMACKey(t *testing.T) {
	const validHex = "ab"
	valid := strings.Repeat(validHex, CursorHMACKeyBytes) // 64 hex znakov = 32 B
	validBytes := cursorHex(t, valid)

	cases := []struct {
		name    string
		set     map[string]string
		want    []byte
		wantErr bool
	}{
		{"neprítomný = nil, žiadna chyba", nil, nil, false},
		{"platných 32 B", map[string]string{EnvCursorHMACKey: valid}, validBytes, false},
		{"veľké hex cifry sú platné", map[string]string{EnvCursorHMACKey: strings.ToUpper(valid)}, validBytes, false},
		{"biely znak okolo sa trimuje", map[string]string{EnvCursorHMACKey: "  " + valid + "\t"}, validBytes, false},
		{"prázdna hodnota je chyba", map[string]string{EnvCursorHMACKey: ""}, nil, true},
		{"biely znak ako hodnota je chyba", map[string]string{EnvCursorHMACKey: "   "}, nil, true},
		{"lichý počet cifier", map[string]string{EnvCursorHMACKey: "abc"}, nil, true},
		{"nie je hex", map[string]string{EnvCursorHMACKey: strings.Repeat("g", 2*CursorHMACKeyBytes)}, nil, true},
		{"príliš krátky kľúč (31 B)", map[string]string{EnvCursorHMACKey: strings.Repeat(validHex, CursorHMACKeyBytes-1)}, nil, true},
		{"príliš dlhý kľúč (33 B)", map[string]string{EnvCursorHMACKey: strings.Repeat(validHex, CursorHMACKeyBytes+1)}, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := requiredEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			cfg, err := loadWith(t, env)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("neplatná hodnota %v musí zlyhať", tc.set)
				}
				if !strings.Contains(err.Error(), EnvCursorHMACKey) {
					t.Errorf("chyba neobsahuje meno %s: %v", EnvCursorHMACKey, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("platná konfigurácia zlyhala: %v", err)
			}
			if !bytes.Equal(cfg.CursorHMACKey, tc.want) {
				t.Errorf("CursorHMACKey = %d bajtov, chcelo sa %d bajtov", len(cfg.CursorHMACKey), len(tc.want))
			}
			if len(cfg.CursorHMACKey) != 0 && len(cfg.CursorHMACKey) != CursorHMACKeyBytes {
				t.Errorf("dĺžka kľúča = %d, konštanta CursorHMACKeyBytes = %d", len(cfg.CursorHMACKey), CursorHMACKeyBytes)
			}
		})
	}
}

// TestLoadCursorHMACKeyErrorRedactsValue — redakcia (AGENTS.md §Git/Issues:
// token nikdy do logu): chyba pri neplatnom kľúči menuje premennú a dĺžku,
// NIKDY obsah. Values sa preto testujú sentinelom, nie porovnaním textu.
func TestLoadCursorHMACKeyErrorRedactsValue(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"neplatný hex so sentinelom", envWith(map[string]string{
			EnvCursorHMACKey: cursorSentinel + strings.Repeat("0", 2*CursorHMACKeyBytes-len(cursorSentinel)),
		})},
		{"nesprávna dĺžka (33 B) so sentinelom", envWith(map[string]string{
			EnvCursorHMACKey: hex.EncodeToString([]byte(cursorSentinel)),
		})},
		{"platný kľúč + chyba iných premenných", envWith(map[string]string{
			EnvCursorHMACKey: strings.Repeat("ab", CursorHMACKeyBytes),
			EnvDeployEnv:     "qa",
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadWith(t, tc.env)
			if err == nil {
				t.Fatal("očakával sa fail-fast")
			}
			if strings.Contains(err.Error(), cursorSentinel) {
				t.Errorf("chyba prezradila hodnotu kurzorového kľúča: %v", err)
			}
			if strings.Contains(err.Error(), strings.Repeat("ab", CursorHMACKeyBytes)) {
				t.Errorf("chyba prezradila platný kurzorový kľúč: %v", err)
			}
		})
	}
}

// TestInvestigateWorkerConfig — GNOT_INVESTIGATE_ENABLED / _TICK / _Q203_TICK
// (requirement): defaulty = worker vypnutý, 30 s worker tick, 60 s Q-203
// dohľad; explicitné hodnoty sa prepíšu; neplatný bool/duration = chyba s menom
// premennej (fail-fast AC, rovnaká kultúra ako TestLoadInvalidValuesNameVariable).
func TestInvestigateWorkerConfig(t *testing.T) {
	// defaulty: žiadne GNOT_INVESTIGATE_* v env
	cfg, err := loadWith(t, envWith(nil))
	if err != nil {
		t.Fatalf("default config zlyhal: %v", err)
	}
	if cfg.InvestigateEnabled {
		t.Errorf("InvestigateEnabled default = true, očakávam false (worker vypnutý)")
	}
	if cfg.InvestigateTick != 30*time.Second {
		t.Errorf("InvestigateTick default = %v, očakávam 30s", cfg.InvestigateTick)
	}
	if cfg.Q203Tick != time.Minute {
		t.Errorf("Q203Tick default = %v, očakávam 60s", cfg.Q203Tick)
	}

	// explicitné platné hodnoty (TRUE je case-insensitive bool)
	cfg2, err := loadWith(t, envWith(map[string]string{
		EnvInvestigateEnabled: "TRUE",
		EnvInvestigateTick:    "15s",
		EnvQ203Tick:           "2m",
	}))
	if err != nil {
		t.Fatalf("explicit config zlyhal: %v", err)
	}
	if !cfg2.InvestigateEnabled {
		t.Error("InvestigateEnabled = false, očakávam true z env TRUE")
	}
	if cfg2.InvestigateTick != 15*time.Second {
		t.Errorf("InvestigateTick = %v, očakávam 15s", cfg2.InvestigateTick)
	}
	if cfg2.Q203Tick != 2*time.Minute {
		t.Errorf("Q203Tick = %v, očakávam 2m", cfg2.Q203Tick)
	}

	// neplatné hodnoty = chyba s menom premennej
	for _, tc := range []struct {
		name    string
		set     map[string]string
		wantVar string
	}{
		{"investigate enabled nie je bool", map[string]string{EnvInvestigateEnabled: "áno"}, EnvInvestigateEnabled},
		{"investigate enabled prázdny", map[string]string{EnvInvestigateEnabled: ""}, EnvInvestigateEnabled},
		{"investigate tick nie je duration", map[string]string{EnvInvestigateTick: "rýchlo"}, EnvInvestigateTick},
		{"investigate tick záporný", map[string]string{EnvInvestigateTick: "-5s"}, EnvInvestigateTick},
		{"q203 tick nie je duration", map[string]string{EnvQ203Tick: "pomaly"}, EnvQ203Tick},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e := loadWith(t, envWith(tc.set))
			if e == nil {
				t.Fatalf("neplatná hodnota %v musí zlyhať", tc.set)
			}
			if !strings.Contains(e.Error(), tc.wantVar) {
				t.Errorf("chyba neobsahuje meno %s: %v", tc.wantVar, e)
			}
		})
	}
}

// requirement (F-501:191, §2.6): authority matrix
// notifikácií. AI recipient má default „operator-a" (normatívny literal
// infra kategórie default „k8s,net"; vlastnícke vzťahy idú cez
// GNOT_NOTIFY_SERVICE_OWNERS ako SUROVÝ CSV (parsuje ho notify.
// ParseServiceOwners — config nesmie importovať notify). Prázdna hodnota
// CSV/menov je platná (žiadne mapovanie/mená); prázdna POLOŽKA je chyba
// (optionalCSVVar sémantika — rovnaká ako GNOT_TRIAGE_*_FLOWS).
func TestLoadNotifyVars(t *testing.T) {
	t.Run("defaulty", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("defaulty musia prejsť: %v", err)
		}
		if got := strings.Join(cfg.NotifyAIRecipients, ","); got != DefaultNotifyAIRecipient {
			t.Errorf("AIRecipients = %q, očakávam %q", got, DefaultNotifyAIRecipient)
		}
		if got := strings.Join(cfg.NotifyAIRecipients, ","); got != "operator-a" {
			t.Errorf("AIRecipients default musí byť normatívny literal „operator-a\" (ana/04:191, ESCROW-04), got %q", got)
		}
		if got := strings.Join(cfg.NotifyInfraCategories, ","); got != "k8s,net" {
			t.Errorf("InfraCategories = %q, očakávam k8s,net", got)
		}
		if len(cfg.NotifyInfraRecipients) != 0 {
			t.Errorf("InfraRecipients default má byť prázdny, got %v", cfg.NotifyInfraRecipients)
		}
		if cfg.NotifyServiceOwners != "" {
			t.Errorf("ServiceOwners default má byť prázdny, got %q", cfg.NotifyServiceOwners)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{
			EnvNotifyServiceOwners:   "orbit=orbit@example.com,litellm=operator-a@example.com",
			EnvNotifyAIRecipient:     "ai@example.com, ai2@example.com",
			EnvNotifyInfraRecipient:  "infra@example.com, infra2@example.com",
			EnvNotifyAIServices:      "litellm,agent",
			EnvNotifyInfraCategories: "k8s,net,conn",
		}))
		if err != nil {
			t.Fatalf("platné hodnoty museli prejsť: %v", err)
		}
		if cfg.NotifyServiceOwners != "orbit=orbit@example.com,litellm=operator-a@example.com" {
			t.Errorf("ServiceOwners sa nezachoval surový: %q", cfg.NotifyServiceOwners)
		}
		if got := strings.Join(cfg.NotifyAIRecipients, ","); got != "ai@example.com,ai2@example.com" {
			t.Errorf("AIRecipients = %q (CSV + trim)", got)
		}
		if got := strings.Join(cfg.NotifyInfraRecipients, ","); got != "infra@example.com,infra2@example.com" {
			t.Errorf("InfraRecipients = %q (CSV + trim)", got)
		}
		if got := strings.Join(cfg.NotifyAIServices, ","); got != "litellm,agent" {
			t.Errorf("AIServices = %q", got)
		}
		if got := strings.Join(cfg.NotifyInfraCategories, ","); got != "k8s,net,conn" {
			t.Errorf("InfraCategories = %q (trim zlyhal)", got)
		}
	})

	t.Run("prázdne zoznamy sú platné", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{
			EnvNotifyServiceOwners:   "",
			EnvNotifyAIServices:      "",
			EnvNotifyInfraCategories: "",
		}))
		if err != nil {
			t.Fatalf("pusté zoznamy musia prejsť (optionalCSVVar): %v", err)
		}
		if len(cfg.NotifyAIServices) != 0 || len(cfg.NotifyInfraCategories) != 0 || cfg.NotifyServiceOwners != "" {
			t.Errorf("pustá hodnota = žiadne položky, got %+v", cfg)
		}
	})

	t.Run("prázdna položka CSV je chyba", func(t *testing.T) {
		for _, v := range []string{EnvNotifyAIServices, EnvNotifyInfraCategories, EnvNotifyAIRecipient, EnvNotifyInfraRecipient} {
			_, err := loadWith(t, envWith(map[string]string{v: "a,,b"}))
			if err == nil {
				t.Fatalf("%s='a,,b' musí zlyhať (prázdna položka)", v)
			}
			if !strings.Contains(err.Error(), v) {
				t.Errorf("chyba neobsahuje meno %s: %v", v, err)
			}
		}
	})
}

// requirement (decision record dôsledky): fast-path tier vetvy je feature
// flag — default OFF (AK-502-1: nesmie sa zapnúť implicitne), explicitné
// "true"/"false" je operátorské rozhodnutie, neplatná hodnota je chyba
// (boolVar sémantika, rovnaká ako GNOT_INVESTIGATE_ENABLED).
func TestLoadNotifyFastPathTier1(t *testing.T) {
	t.Run("default off", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("defaulty musia prejsť: %v", err)
		}
		if cfg.NotifyFastPathTier1 {
			t.Error("fast-path default musí byť OFF (AK-502-1)")
		}
	})

	t.Run("explicitné hodnoty", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{EnvNotifyFastPathTier1: "true"}))
		if err != nil {
			t.Fatalf("true musí prejsť: %v", err)
		}
		if !cfg.NotifyFastPathTier1 {
			t.Error("true sa nezapísal")
		}
		cfg, err = loadWith(t, envWith(map[string]string{EnvNotifyFastPathTier1: "false"}))
		if err != nil {
			t.Fatalf("false musí prejsť: %v", err)
		}
		if cfg.NotifyFastPathTier1 {
			t.Error("false sa nezapísal")
		}
	})

	t.Run("neplatná hodnota je chyba", func(t *testing.T) {
		_, err := loadWith(t, envWith(map[string]string{EnvNotifyFastPathTier1: "yes"}))
		if err == nil {
			t.Fatal("'yes' musí zlyhať (boolVar)")
		}
		if !strings.Contains(err.Error(), EnvNotifyFastPathTier1) {
			t.Errorf("chyba neobsahuje meno premennej: %v", err)
		}
	})
}

// TestLoadNotifyUIBaseURL — D-2: základná URL GUI je VOLITEĽNÁ (optionalStrVar):
// neprítomná aj prázdna hodnota sú platné (obsah notifikácie potom nesie len
// text „detail v gnothective GUI" bez URL — žiadny vymyslený host), nastavená
// hodnota sa prenesie bez zmeny (trim).
func TestLoadNotifyUIBaseURL(t *testing.T) {
	t.Run("neprítomná = prázdna (platná)", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("neprítomná UI base URL musí byť platná: %v", err)
		}
		if cfg.NotifyUIBaseURL != DefaultNotifyUIBaseURL {
			t.Errorf("default = %q, chcem %q", cfg.NotifyUIBaseURL, DefaultNotifyUIBaseURL)
		}
		if cfg.NotifyUIBaseURL != "" {
			t.Errorf("default musí byť prázdny reťazec, got %q", cfg.NotifyUIBaseURL)
		}
	})

	t.Run("explicitne prázdna = platná", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{EnvNotifyUIBaseURL: ""}))
		if err != nil {
			t.Fatalf("prázdna hodnota musí byť platná (optionalStrVar): %v", err)
		}
		if cfg.NotifyUIBaseURL != "" {
			t.Errorf("prázdna hodnota = prázdny reťazec, got %q", cfg.NotifyUIBaseURL)
		}
	})

	t.Run("nastavená hodnota sa prenesie (trim)", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{EnvNotifyUIBaseURL: "  https://gnothective.example  "}))
		if err != nil {
			t.Fatalf("platná URL musí prejsť: %v", err)
		}
		if cfg.NotifyUIBaseURL != "https://gnothective.example" {
			t.Errorf("hodnota = %q, chcem trimnutú URL", cfg.NotifyUIBaseURL)
		}
	})
}

// TestLoadNotifyOutboxBatchLimit — G115 hranica (requirement #40, remediation S5b)
// pole je int32 (notify.OutboxDeps.Limit) a jeho prevod je NULOVÁ konverzia
// (boundedInt32Var porovnáva v šírke int a do int32 priraďuje iba z int32).
// Overuje sa KONTRAKT na hranici rozsahu — nie len „default prešiel":
//   - default = MinNotifyOutboxBatchLimit..cap, pole má typ int32;
//   - explicitná hodnota v rozsahu prejde bez zmeny;
//   - hodnota NAD cap je CHYBA (fail-fast, žiadny tichý orež — konzument by
//     inak dostal iný batch, než si vyžiadal);
//   - hodnota, ktorá by ako int32 pretiekla (math.MaxInt32+1), je tiež chyba
//     (keby hranica nebola, int32 prevod by ju otočil na záporné číslo).
func TestLoadNotifyOutboxBatchLimit(t *testing.T) {
	t.Run("default je v rozsahu a typ int32", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("defaulty musia prejsť: %v", err)
		}
		if cfg.NotifyOutboxBatchLimit != DefaultNotifyOutboxBatchLimit {
			t.Errorf("batch limit = %d, chcem %d", cfg.NotifyOutboxBatchLimit, DefaultNotifyOutboxBatchLimit)
		}
		if cfg.NotifyOutboxBatchLimit < MinNotifyOutboxBatchLimit ||
			cfg.NotifyOutboxBatchLimit > NotifyOutboxBatchLimitCap {
			t.Errorf("default %d mimo rozsahu %d..%d", cfg.NotifyOutboxBatchLimit,
				MinNotifyOutboxBatchLimit, NotifyOutboxBatchLimitCap)
		}
	})

	t.Run("explicitná hodnota v rozsahu prejde", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{EnvNotifyOutboxBatchLimit: "500"}))
		if err != nil {
			t.Fatalf("500 musí prejsť (≤ cap %d): %v", NotifyOutboxBatchLimitCap, err)
		}
		if cfg.NotifyOutboxBatchLimit != 500 {
			t.Errorf("batch limit = %d, chcem 500", cfg.NotifyOutboxBatchLimit)
		}
	})

	t.Run("nad cap je chyba (žiadny tichý orež)", func(t *testing.T) {
		_, err := loadWith(t, envWith(map[string]string{
			EnvNotifyOutboxBatchLimit: strconv.Itoa(int(NotifyOutboxBatchLimitCap) + 1),
		}))
		if err == nil {
			t.Fatalf("hodnota > cap (%d) musí zlyhať", NotifyOutboxBatchLimitCap)
		}
		if !strings.Contains(err.Error(), EnvNotifyOutboxBatchLimit) {
			t.Errorf("chyba neobsahuje meno premennej: %v", err)
		}
	})

	t.Run("hodnota nad int32 rozsah je chyba", func(t *testing.T) {
		_, err := loadWith(t, envWith(map[string]string{
			EnvNotifyOutboxBatchLimit: strconv.FormatInt(math.MaxInt32+1, 10),
		}))
		if err == nil {
			t.Fatal("MaxInt32+1 musí zlyhať — inak by int32 prevod pretiekol na záporné číslo")
		}
		if !strings.Contains(err.Error(), EnvNotifyOutboxBatchLimit) {
			t.Errorf("chyba neobsahuje meno premennej: %v", err)
		}
	})
}

// TestLoadNotifyOutboxLease —: lease = viditeľnostné okno claimu
// (ClaimOutbox pushne next_attempt_at na now+lease, ochrana proti
// double-delivery). Rovnaký mechanizmus ako NotifyOutboxPoll (posDurVar), preto
// zrkadlí jeho testovacie prípady:
//   - defaulta 90 s, keď env nie je nastavený;
//   - platná hodnota sa prepíše (parsee sa ako duration);
//   - neplatná/nulová/záporná hodnota je ŠTARTOVACIA CHYBA (hodnota ide do
//     jednorazového timera, busy-loop namiesto fail-fast by porušil AC), chyba
//     menuje premennú rovnakým štýlom ako ostatné posDurVar premenné.
func TestLoadNotifyOutboxLease(t *testing.T) {
	t.Run("defaulta 90 s", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("defaulty musia prejsť: %v", err)
		}
		if cfg.NotifyOutboxLease != DefaultNotifyOutboxLease {
			t.Errorf("lease = %v, očakávam %v", cfg.NotifyOutboxLease, DefaultNotifyOutboxLease)
		}
		if DefaultNotifyOutboxLease != 90*time.Second {
			t.Errorf("DefaultNotifyOutboxLease = %v, očakávam 90s (docs/02:606 rezerva nad 10s timeoutom)", DefaultNotifyOutboxLease)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		for _, tc := range []struct {
			value string
			want  time.Duration
		}{
			{"120s", 120 * time.Second},
			{"2m", 2 * time.Minute},
			{"15s", 15 * time.Second},
		} {
			cfg, err := loadWith(t, envWith(map[string]string{EnvNotifyOutboxLease: tc.value}))
			if err != nil {
				t.Fatalf("%s=%q musí prejsť: %v", EnvNotifyOutboxLease, tc.value, err)
			}
			if cfg.NotifyOutboxLease != tc.want {
				t.Errorf("%s=%q → %v, očakávam %v", EnvNotifyOutboxLease, tc.value, cfg.NotifyOutboxLease, tc.want)
			}
		}
	})

	t.Run("neplatná/nulová/záporná hodnota je chyba", func(t *testing.T) {
		for _, in := range []string{"0s", "-5s", "abc", " ", "10"} {
			_, err := loadWith(t, envWith(map[string]string{EnvNotifyOutboxLease: in}))
			if err == nil {
				t.Fatalf("lease %q musí zlyhať (posDurVar: > 0)", in)
			}
			if !strings.Contains(err.Error(), EnvNotifyOutboxLease) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvNotifyOutboxLease, err)
			}
		}
	})
}

// requirement (F-503, CR-3): SMTP transport config. Relay
// smtp.example.com:25 (plaintext, no AUTH, recipients @example.com). GNOT_SMTP_HOST
// = hostname (nie URL, rozdiel oproti urlVar — dialí sa priamo), GNOT_SMTP_PORT =
// 1..65535 (intVar), GNOT_SMTP_FROM = bare SMTP address (strVar, rovnaká validácia
// ako GNOT_NOTIFY_AI_RECIPIENT), GNOT_SMTP_STARTTLS = enum {"auto"} (enumVarWithDefault:
// absent ⇒ default, present-but-illegal ⇒ error; overenie sa NIKDY nevypína). Defaulty
// sú NAPÍSANÉ v norme/CR-3 — test je kotva, aby sa nerozchodili s frozen-spec.
func TestLoadSmtpVars(t *testing.T) {
	t.Run("defaulty keď env nie je nastavený", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("defaulty musia prejsť: %v", err)
		}
		if cfg.SmtpHost != DefaultSmtpHost {
			t.Errorf("SmtpHost = %q, očakávam %q", cfg.SmtpHost, DefaultSmtpHost)
		}
		if cfg.SmtpHost != "smtp.example.com" {
			t.Errorf("SmtpHost default musí byť smtp.example.com (CR-3), got %q", cfg.SmtpHost)
		}
		if cfg.SmtpPort != DefaultSmtpPort {
			t.Errorf("SmtpPort = %d, očakávam %d", cfg.SmtpPort, DefaultSmtpPort)
		}
		if cfg.SmtpPort != 25 {
			t.Errorf("SmtpPort default musí byť 25 (CR-3), got %d", cfg.SmtpPort)
		}
		if cfg.SmtpFrom != DefaultSmtpFrom {
			t.Errorf("SmtpFrom = %q, očakávam %q", cfg.SmtpFrom, DefaultSmtpFrom)
		}
		if cfg.SmtpFrom != "maintainers@example.com" {
			t.Errorf("SmtpFrom default musí byť maintainers@example.com, got %q", cfg.SmtpFrom)
		}
		if cfg.SmtpStartTLS != DefaultSmtpStartTLS {
			t.Errorf("SmtpStartTLS = %q, očakávam %q", cfg.SmtpStartTLS, DefaultSmtpStartTLS)
		}
		if cfg.SmtpStartTLS != "auto" {
			t.Errorf("SmtpStartTLS default musí byť \"auto\" (frozen-spec: iba auto), got %q", cfg.SmtpStartTLS)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{
			EnvSmtpHost:     "relay.example.com",
			EnvSmtpPort:     "587",
			EnvSmtpFrom:     "alerts@example.com",
			EnvSmtpStartTLS: "auto",
		}))
		if err != nil {
			t.Fatalf("platné hodnoty museli prejsť: %v", err)
		}
		if cfg.SmtpHost != "relay.example.com" {
			t.Errorf("SmtpHost sa neprepísal: %q", cfg.SmtpHost)
		}
		if cfg.SmtpPort != 587 {
			t.Errorf("SmtpPort = %d, očakávam 587", cfg.SmtpPort)
		}
		if cfg.SmtpFrom != "alerts@example.com" {
			t.Errorf("SmtpFrom = %q, očakávam alerts@example.com", cfg.SmtpFrom)
		}
		if cfg.SmtpStartTLS != "auto" {
			t.Errorf("SmtpStartTLS = %q, očakávam auto", cfg.SmtpStartTLS)
		}
	})

	t.Run("port mimo rozsah je chyba (1..65535)", func(t *testing.T) {
		for _, in := range []string{"0", "-1", "70000", "65536", "nie je číslo"} {
			_, err := loadWith(t, envWith(map[string]string{EnvSmtpPort: in}))
			if err == nil {
				t.Fatalf("SmtpPort=%q musí zlykať (rozsah 1..65535)", in)
			}
			if !strings.Contains(err.Error(), EnvSmtpPort) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvSmtpPort, err)
			}
		}
	})

	t.Run("STARTTLS nelegálna hodnota je chyba (iba \"auto\")", func(t *testing.T) {
		// off/force = pokus vypnúť/prinútiť overenie (frozen-spec MUST NOT),
		// prázdna/AUTO = neplatný tvar. Jediná povolená hodnota je "auto".
		for _, in := range []string{"off", "force", "true", "", "AUTO", "Auto"} {
			_, err := loadWith(t, envWith(map[string]string{EnvSmtpStartTLS: in}))
			if err == nil {
				t.Fatalf("SmtpStartTLS=%q musí zlykať (povolená iba \"auto\")", in)
			}
			if !strings.Contains(err.Error(), EnvSmtpStartTLS) {
				t.Errorf("chyba neobsahuje meno %s: %v", EnvSmtpStartTLS, err)
			}
			if !strings.Contains(err.Error(), "auto") {
				t.Errorf("chyba neuvádza povolenú množinu {auto}: %v", err)
			}
		}
	})

	t.Run("present-but-blank je chyba (house rule value() semantika)", func(t *testing.T) {
		// HOST a FROM sú strVar: PRÍTOMNÁ ale prázdna hodnota = CHYBA (nie tichá
		// defaulta, fail-fast AC). STARTTLS: present-but-blank padá na enum porovnanie.
		for _, v := range []string{EnvSmtpHost, EnvSmtpFrom} {
			_, err := loadWith(t, envWith(map[string]string{v: ""}))
			if err == nil {
				t.Fatalf("%s='' musí zlykať (present-but-blank)", v)
			}
			if !strings.Contains(err.Error(), v) {
				t.Errorf("chyba neobsahuje meno %s: %v", v, err)
			}
		}
		_, err := loadWith(t, envWith(map[string]string{EnvSmtpStartTLS: "  "}))
		if err == nil {
			t.Fatal("SmtpStartTLS='  ' (present-but-blank) musí zlykať")
		}
		if !strings.Contains(err.Error(), EnvSmtpStartTLS) {
			t.Errorf("chyba neobsahuje meno %s: %v", EnvSmtpStartTLS, err)
		}
	})
}

// TestLoadToolHandlerEnvVars — 12 env premenných pre klientov tool
// handlerov (requirement, frozen-spec v2 #5; requirement #179 pridáva
// ZABBIX_API_KEY, requirement pridáva SONAR_HOST_URL+SONAR_TOKEN)
// ZABBIX_*, HARBOR_*, ARGOCD_*, GITLAB_*, SONAR_*, všetky BEZ
// defaultov. Kontrakt:
//   - neprítomná premenná ⇒ prázdna hodnota a štart NESMIE zlyhať (nil-seam:
//     klient sa nevyrobí a handler vráti honest error až pri volaní; parita
//     promptu AK-7 — nekonfigurovaný env nesmie zmeniť správanie behu);
//   - nastavená hodnota sa prenesie trimnutá;
//   - secret polia (ZabbixPass, ZabbixAPIKey, HarborToken, ArgoCDAuthToken,
//     GitLabPAT, SonarToken) sa asertujú len ako sentinel prítomnosti, nikdy
//     nie ako reálna hodnota.
func TestLoadToolHandlerEnvVars(t *testing.T) {
	cases := []struct {
		env   string
		field func(Config) string
		value string
	}{
		{EnvZabbixBaseURL, func(c Config) string { return c.ZabbixBaseURL }, "https://zabbix.example.com"},
		{EnvZabbixUser, func(c Config) string { return c.ZabbixUser }, "zabbix-user-dummy"},
		{EnvZabbixPass, func(c Config) string { return c.ZabbixPass }, "zabbix-pass-dummy"},
		{EnvZabbixAPIKey, func(c Config) string { return c.ZabbixAPIKey }, "zabbix-api-key-dummy"},
		{EnvHarborBaseURL, func(c Config) string { return c.HarborBaseURL }, "https://harbor.example.com"},
		{EnvHarborToken, func(c Config) string { return c.HarborToken }, "harbor-token-dummy"},
		{EnvArgoCDBaseURL, func(c Config) string { return c.ArgoCDBaseURL }, "https://argocd.example.com"},
		{EnvArgoCDAuthToken, func(c Config) string { return c.ArgoCDAuthToken }, "argocd-token-dummy"},
		{EnvGitLabAPIBase, func(c Config) string { return c.GitLabAPIBase }, "https://gitlab.example.com/api/v4"},
		{EnvGitLabPAT, func(c Config) string { return c.GitLabPAT }, "gitlab-pat-dummy"},
		// requirement: SonarQube host+token (sonarqube_api handler) — 1:1
		// parita s CI premennými, bez defaultov (nil-seam).
		{EnvSonarHostURL, func(c Config) string { return c.SonarHostURL }, "https://sonarqube.example.com"},
		{EnvSonarToken, func(c Config) string { return c.SonarToken }, "sonar-token-dummy"},
	}

	t.Run("neprítomné = prázdne hodnoty, bez chyby (nil-seam)", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("neprítomné nové premenné nesmú zlyhať štart (nil-seam): %v", err)
		}
		for _, tc := range cases {
			if got := tc.field(cfg); got != "" {
				t.Errorf("%s = %q, neprítomná musí byť prázdna (premenná bez defaultu)", tc.env, got)
			}
		}
	})

	t.Run("nastavené hodnoty sa prenesú (trim)", func(t *testing.T) {
		overrides := make(map[string]string, len(cases))
		for _, tc := range cases {
			overrides[tc.env] = "  " + tc.value + "  "
		}
		cfg, err := loadWith(t, envWith(overrides))
		if err != nil {
			t.Fatalf("platné hodnoty musia prejsť: %v", err)
		}
		for _, tc := range cases {
			if got := tc.field(cfg); got != tc.value {
				t.Errorf("%s = %q, chcem trimnutú hodnotu %q", tc.env, got, tc.value)
			}
		}
	})
}

// D4 (review finding): GNOT_SMTP_DEGRADED_AFTER = prah trvania výpadku
// SMTP pre eskaláciu dôvodu. Kotva na locked parameter (default 5m) +
// fail-fast na nulu/záporné/neplatné trvanie: nula by eskalovalo pri prvom
// zlyhaní (blip by vyzeral ako výpadok), čo je chyba montáže, nie voľba.
func TestLoadSmtpDegradedAfter(t *testing.T) {
	t.Run("default 5m keď env nie je nastavený", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(nil))
		if err != nil {
			t.Fatalf("defaulty musia prejsť: %v", err)
		}
		if cfg.SmtpDegradedAfter != 5*time.Minute {
			t.Errorf("SmtpDegradedAfter = %v, chcem 5m (locked parameter impl-planu)", cfg.SmtpDegradedAfter)
		}
		if cfg.SmtpDegradedAfter != DefaultSmtpDegradedAfter {
			t.Errorf("SmtpDegradedAfter = %v, chcem konštantu %v", cfg.SmtpDegradedAfter, DefaultSmtpDegradedAfter)
		}
	})

	t.Run("platné prepísanie", func(t *testing.T) {
		cfg, err := loadWith(t, envWith(map[string]string{EnvSmtpDegradedAfter: "90s"}))
		if err != nil {
			t.Fatalf("platná hodnota musí prejsť: %v", err)
		}
		if cfg.SmtpDegradedAfter != 90*time.Second {
			t.Errorf("SmtpDegradedAfter = %v, chcem 90s", cfg.SmtpDegradedAfter)
		}
	})

	for _, tc := range []struct{ name, raw string }{
		{"nula je chyba (eskalácia pri prvom zlyhaní)", "0"},
		{"záporná hodnota je chyba", "-5m"},
		{"neplatný tvar je chyba", "päť minút"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadWith(t, envWith(map[string]string{EnvSmtpDegradedAfter: tc.raw})); err == nil {
				t.Fatalf("%s = %q musí byť chyba (posDurVar)", EnvSmtpDegradedAfter, tc.raw)
			}
		})
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (review finding D4: TestLoadSmtpDegradedAfter — default 5m, prepísanie, nula/záporné/neplatné = chyba)

// Modified by AI Kilo Agent, used model litellm/ornith-1.5 (#40 remediation-1 S5b: TestLoadNotifyOutboxBatchLimit — int32 hranica, G115 bez nolint)
// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: TestLoadNotifyOutboxLease — GNOT_NOTIFY_OUTBOX_LEASE parse/default/chyba)
// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #97: TestLoadSmtpVars — GNOT_SMTP_* defaulty/prepísanie/rozsah/enum/present-but-blank)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: TestLoadTriageResolveAfter — GNOT_TRIAGE_RESOLVE_AFTER default/prepísanie/neplatné/prázdne; TestTriageResolveAfterDefaultMatchesCoreNorm cross-package kotva na triage.ResolveAfter)
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (requirement: TestLoadToolHandlerEnvVars — 9 env premenných ZABBIX/HARBOR/ARGOCD/GITLAB, bez defaultov, nil-seam parita)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: testy parsera GNOT_INGEST_SOURCES vrátane chybových vetiev)
