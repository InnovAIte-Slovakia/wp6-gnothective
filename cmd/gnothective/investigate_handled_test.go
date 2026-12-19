// Testy S2 — cmd handledToolsForRun: jedný výpočet runner-served
// mien s handlerom pre Config.HandledTools (AVAILABLE TOOLS run-reality filter).
// Čisto in-memory (registry + mcp.NewBridge s dummy baseURL — žiadne HTTP
// volanie, bridge sa len skúma na nil), žiadna DB ani LLM.
//
// Kompozícia AC: cmd test fixuje handled-set = 12 runner mien (identické mená s
// handledProdLike v internal/core/agentloop/handled_tools_prompt_test.go — obe
// deklarácie sa držia v synchronizácii) a core filter test fixuje render.
// S2: tempo_trace/tempo_search (tempoObs klient, in-cluster default)
// + dns_resolve (net.Resolver, vždy dostupný) pribudli do runner-setu — poradie
// = registračné poradie catalogu. S3: orbit_executions/
// orbit_env_summary (orbitObs klient, ORBIT_API_BASE default) — rovnaké pravidlo.
// S4b: litellm_api (LITELLM_BASE_URL default → klient vzniká
// defaultne; statická advertisement, NIE env-gated) — rovnaké pravidlo.
package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/mcp"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// dummyBridge — non-nil mcp.Bridge bez skutočnej siete (baseURL nepoužitý:
// handledToolsForRun skúma IBA nil/non-nil, Call sa tu nikdy nevolá).
func dummyBridge() *mcp.Bridge {
	return mcp.NewBridge("http://127.0.0.1:1", "test-only-not-a-secret", nil, nil, nil)
}

// TestHandledToolsForRun_BridgeActive: plný catalog (23) + aktívna bridge →
// EXAKTNE 12 runner-served mien v registračnom poradí (loki/prom + loki
// label-values discovery #187 + tempo dvojica + orbit dvojica + dns_resolve +
// litellm_api + 3 MCP); call_agent vyňatý (loop-internal, nie runner); zvyšok
// datasource + core trio mimo.
func TestHandledToolsForRun_BridgeActive(t *testing.T) {
	got := handledToolsForRun(tools.NewCatalog(), dummyBridge(), nil)
	want := []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "dns_resolve", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("handled=%v, čakám presne %v", got, want)
	}
}

// TestHandledToolsForRun_NilBridgeShrink: nil bridge → MCP nástroje
// (web_search/web_fetch/docs_query) vypadnú (nil runner = žiadny handler),
// loki/prom/tempo/orbit/dns ostávajú (parity s #134 mapou, nil-seam honest
// error).
func TestHandledToolsForRun_NilBridgeShrink(t *testing.T) {
	got := handledToolsForRun(tools.NewCatalog(), nil, nil)
	want := []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "dns_resolve", "litellm_api"}
	if !slices.Equal(got, want) {
		t.Fatalf("nil-bridge handled=%v, čakám %v (web tools musia vypadnúť)", got, want)
	}
}

// TestHandledToolsForRun_NilRegistryNoOp (nil-seam parita): nil registry → nil
// → prázdny Config.HandledTools → byte-identický prompt (I7).
func TestHandledToolsForRun_NilRegistryNoOp(t *testing.T) {
	if got := handledToolsForRun(nil, dummyBridge(), nil); got != nil {
		t.Fatalf("nil registry → %v, čakám nil (no-op)", got)
	}
}

// TestHandledToolsForRun_ComplementOfNote (proti driftu #134×#152): každý NIE-core
// registrovaný nástroj je BUĎ v handled-set (s bridge), ALEBO v unavailable
// note, ALEBO je to call_agent (v note nie je, runner ho neobsluhuje, filter si
// ho pripája loop sám). Nikto nesmie chýbať v oboch zoznamoch súčasne — presne
// to bol root cause #152 (get_evidence/list_problems viseli medzi deklaráciami).
func TestHandledToolsForRun_ComplementOfNote(t *testing.T) {
	reg := tools.NewCatalog()
	handled := handledToolsForRun(reg, dummyBridge(), nil)
	note := unavailableToolsNote(reg, nil)
	inNote := func(name string) bool {
		return strings.Contains(note, ", "+name) || strings.Contains(note, name+", ")
	}
	nonCore := 0
	for _, name := range reg.NameList() {
		spec, ok := reg.Lookup(name)
		if !ok || spec.Core {
			continue
		}
		nonCore++
		switch {
		case name == "call_agent":
			if slices.Contains(handled, name) || inNote(name) {
				t.Fatalf("call_agent musí ostať mimo oboch zoznamov (loop-internal): handled=%v note=%v", handled, note)
			}
		case slices.Contains(handled, name):
			if inNote(name) {
				t.Fatalf("nástroj %q súčasne handled AJ unavailable (drift #134/#152):\n%s", name, note)
			}
		default:
			if !inNote(name) {
				t.Fatalf("nástroj %q nie je ani handled ani unavailable — nezdokumentovaný v prompte (regresia #152)", name)
			}
		}
	}
	if nonCore != 22 {
		t.Fatalf("non-core nástrojov=%d, čakám 22 (F-309 povrch + write #180 + supplement #187 + label names #196 + sonarqube #206)", nonCore)
	}
}

// TestHandledToolsForRun_EnvGatedShrink (AK-7, S4a): env-gated
// nástroje (harbor_api/argocd_api/gitlab_code_search/zabbix_api) sa inzerujú
// LEN keď je ich klient nakonfigurovaný (env nastavené → klient vznikol;
// configuredEnvGated); nil/prázdna množina → absent (reálne bez handlera),
// klient present → present v registračnom poradí catalogu. Zrkadlí nil-bridge
// shrink pre MCP nástroje.
func TestHandledToolsForRun_EnvGatedShrink(t *testing.T) {
	// nil klienti (nevyplnené env): env-gated mená absent, zvyšok nezmenený.
	got := handledToolsForRun(tools.NewCatalog(), dummyBridge(), nil)
	want := []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "dns_resolve", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("nil env-gated handled=%v, čakám %v (env-gated musia vypadnúť)", got, want)
	}

	// plná množina klientov: env-gated mená present v registračnom poradí.
	configured := map[string]bool{
		"harbor_api": true, "argocd_api": true,
		"gitlab_code_search": true, "gitlab_create_issue": true, "zabbix_api": true,
	}
	got = handledToolsForRun(tools.NewCatalog(), dummyBridge(), configured)
	want = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "zabbix_api", "web_search", "web_fetch", "gitlab_code_search", "gitlab_create_issue", "dns_resolve", "argocd_api", "harbor_api", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("plné env-gated handled=%v, čakám %v (registračné poradie catalogu)", got, want)
	}

	// čiastočná množina: len harbor klient → pribudne len harbor_api.
	got = handledToolsForRun(tools.NewCatalog(), dummyBridge(), map[string]bool{"harbor_api": true})
	want = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "dns_resolve", "harbor_api", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("čiastočné env-gated handled=%v, čakám %v", got, want)
	}

	// čiastočná množina: len argocd klient → pribudne len argocd_api (S4a —
	// argocd sa inzeruje výhradne keď je nakonfigurovaný).
	got = handledToolsForRun(tools.NewCatalog(), dummyBridge(), map[string]bool{"argocd_api": true})
	want = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "dns_resolve", "argocd_api", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("argocd-only env-gated handled=%v, čakám %v", got, want)
	}

	// čiastočná množina: len gitlab klient → pribudne len gitlab_code_search
	// (S4b — gitlab sa inzeruje výhradne keď je nakonfigurovaný).
	got = handledToolsForRun(tools.NewCatalog(), dummyBridge(), map[string]bool{"gitlab_code_search": true})
	want = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "gitlab_code_search", "dns_resolve", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("gitlab-only env-gated handled=%v, čakám %v", got, want)
	}

	// čiastočná množina: len gitlab write-ready klient → pribudne len
	// gitlab_create_issue (S3 — write gate je NEZÁVISLÝ od read code_search:
	// create sa inzeruje výhradne s PAT; poradie za gitlab_code_search).
	got = handledToolsForRun(tools.NewCatalog(), dummyBridge(), map[string]bool{"gitlab_create_issue": true})
	want = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "gitlab_create_issue", "dns_resolve", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("create-issue-only env-gated handled=%v, čakám %v", got, want)
	}

	// čiastočná množina: len zabbix klient → pribudne len zabbix_api (S5 —
	// zabbix sa inzeruje výhradne keď je nakonfigurovaný; registračné poradie
	// catalogu: zabbix_api pred web_search).
	got = handledToolsForRun(tools.NewCatalog(), dummyBridge(), map[string]bool{"zabbix_api": true})
	want = []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "zabbix_api", "web_search", "web_fetch", "dns_resolve", "litellm_api", "docs_query"}
	if !slices.Equal(got, want) {
		t.Fatalf("zabbix-only env-gated handled=%v, čakám %v", got, want)
	}
}

// TestEnvGatedToolNamesDisjointFromStaticMap — anti-drift (AK-7): env-gated
// mená NESMÚ byť v statickej mape unavailableToolsHandledThisRun (statická mapa
// = vždy handled; env-gated = len s klientom). Prienik by ticho vypol
// podmieňovanie (nástroj by sa inzeroval aj s nevyplneným env).
func TestEnvGatedToolNamesDisjointFromStaticMap(t *testing.T) {
	wantNames := []string{"harbor_api", "argocd_api", "gitlab_code_search", "gitlab_create_issue", "zabbix_api", "sonarqube_api"}
	if len(envGatedToolNames) != len(wantNames) {
		t.Fatalf("envGatedToolNames má %d mien, čakám %d", len(envGatedToolNames), len(wantNames))
	}
	for _, name := range wantNames {
		if !envGatedToolNames[name] {
			t.Fatalf("envGatedToolNames neobsahuje %q", name)
		}
		if unavailableToolsHandledThisRun[name] {
			t.Fatalf("%q je aj v statickej mape handled — AK-7 podmieňovanie by bolo mŕtve", name)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
