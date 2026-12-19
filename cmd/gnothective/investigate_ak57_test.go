// Testy AK-5/AK-7 (requirement S6, rozšírené requirement S3 a issue
// requirement S3) —
// formálna parita deklarácií tohto behu: handledToolsForRun (AVAILABLE TOOLS
// filter) × unavailableToolsNote (UNAVAILABLE note) × envGatedToolClients
// Configured (executor nil-ness → advertisement). AK-5: so VŠETKÝMI
// nakonfigurovanými klientmi je surface 20 nástrojov (6 pôvodných + 10 nových
// requirement + gitlab_create_issue write S3 + loki_label_values #187 +
// loki_label_names #196 + sonarqube_api requirement; call_agent
// pripája agentloop sám — loop-internal handler, handledToolsForRun ho zámerne
// vyraďuje, #152).
// AK-7: nil-env stav (env premenné nevyplnené) → env-gated 6 (vrátane write
// gitlab_create_issue a sonarqube_api) ostávajú v note a NEinzerujú sa;
// default-backed 6
// (tempo×2, orbit×2, dns, litellm) inzerované — presne pre-change semantika
// pre nevyplnené env (prompt parita nil-seam stavu).
//
// Čisto in-memory (registry + dummyBridge + executor literál), žiadna DB/LLM
// ani env manipulácia.
package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// TestAK5_HandledToolsAllClients18 — plná konfigurácia (executor so všetkými
// klientmi non-nil + PAT write-ready = „all env set"): envGatedToolClients
// Configured → handledToolsForRun vráti presne 19 runner-served mien v
// registračnom poradí catalogu; AK-5 surface je 20 mien (6 pôvodných + 10
// nových + gitlab_create_issue + loki_label_values + loki_label_names +
// sonarqube_api) s call_agent, ktorého do AVAILABLE TOOLS pripája agentloop
// sám. Statická mapa handled už NEuvádza žiadny z 10 nových nástrojov ako
// unavailable; create_issue drží envGatedToolNames (write gate
// GITLAB_API_BASE+GITLAB_PAT) a sonarqube_api tiež (SONAR_HOST_URL+SONAR_TOKEN).
func TestAK5_HandledToolsAllClients18(t *testing.T) {
	ex := &investigationExecutor{
		lokiObs:    &ingest.LokiQueryClient{},
		promObs:    &ingest.PromQueryClient{},
		tempoObs:   &ingest.TempoClient{},
		orbitObs:   &ingest.OrbitClient{},
		litellmObs: &ingest.LiteLLMClient{},
		harborObs:  &ingest.HarborClient{},
		argocdObs:  &ingest.ArgoCDClient{},
		gitlabObs:  &ingest.GitLabSearchClient{},
		zabbixObs:  &ingest.ZabbixClient{},
		// requirement (#206): SonarQube quality gate klient nakonfigurovaný.
		sonarObs: &ingest.SonarClient{},
		// S3 (#180): PAT nakonfigurovaný → write nástroj create_issue sa inzeruje.
		gitlabWriteReady: true,
	}
	configured := ex.envGatedToolClientsConfigured()
	if len(configured) != 6 {
		t.Fatalf("envGatedToolClientsConfigured=%v, čakám 6 mien (all env set)", configured)
	}
	for _, name := range []string{"harbor_api", "argocd_api", "gitlab_code_search", "gitlab_create_issue", "zabbix_api", "sonarqube_api"} {
		if !configured[name] {
			t.Fatalf("envGatedToolClientsConfigured neobsahuje %q: %v", name, configured)
		}
	}

	// Runner-served mená (bridge + všetci klienti) v registračnom poradí catalogu.
	got := handledToolsForRun(tools.NewCatalog(), dummyBridge(), configured)
	want := []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "zabbix_api", "web_search", "web_fetch", "gitlab_code_search", "gitlab_create_issue", "dns_resolve", "argocd_api", "harbor_api", "litellm_api", "docs_query", "sonarqube_api"}
	if !slices.Equal(got, want) {
		t.Fatalf("handledToolsForRun (all env)=%v, čakám %v", got, want)
	}

	// AK-5 surface 20 = 19 runner-served + call_agent (loop-internal).
	surface := append(slices.Clone(got), agentloop.CallAgentToolName)
	slices.Sort(surface)
	want19 := []string{"argocd_api", "call_agent", "dns_resolve", "docs_query", "gitlab_code_search", "gitlab_create_issue", "harbor_api", "litellm_api", "loki_label_names", "loki_label_values", "loki_query", "orbit_env_summary", "orbit_executions", "prom_query", "sonarqube_api", "tempo_search", "tempo_trace", "web_fetch", "web_search", "zabbix_api"}
	if !slices.Equal(surface, want19) {
		t.Fatalf("AK-5 surface=%v, čakám 20 mien %v", surface, want19)
	}

	// Statická mapa handled (SOT pre availability): všetkých ne-env-gated
	// mien zo surface je true; env-gated (harbor/argocd/gitlab×2/zabbix)
	// drží výhradne envGatedToolNames (disjoint guard test inde).
	for _, name := range want19 {
		if envGatedToolNames[name] {
			continue
		}
		if !unavailableToolsHandledThisRun[name] {
			t.Fatalf("statická mapa handled neobsahuje %q (AK-5)", name)
		}
	}

	// Fixture ↔ runtime konzistencia (frozen-spec v2 #11): toolE2EExpectations
	// je presne tá istá 18-menná množina (žiadne meno navyše/absent).
	names := make([]string, 0, len(toolE2EExpectations))
	for _, exp := range toolE2EExpectations {
		names = append(names, exp.name)
	}
	slices.Sort(names)
	if !slices.Equal(names, want19) {
		t.Fatalf("toolE2EExpectations=%v, čakám zhodu s AK-5 surface %v", names, want19)
	}
}

// TestAK7_NilEnvNoteHandledParity — nil-env stav (env premenné nevyplnené →
// žiadny env-gated klient): kompletná parita deklarácií.
//   - note byte-exact: presne 8 unavailable mien v registračnom poradí
//     (k8s_read, db_select + env-gated 6) — env-gated 6 sa NEinzerujú
//     (pre-change semantika pre nevyplnené env);
//   - handled presne 13 (7 pôvodných non-env-gated + default-backed 6:
//     tempo×2, orbit×2, dns_resolve, litellm_api — tie majú handler aj bez
//     env; loki_label_values je in-cluster default, #187);
//   - env-gated 6 ani v handled, ani mimo note; default-backed 6 v handled;
//   - non-core 22 = handled 13 + note 8 + call_agent 1 (loop-internal) —
//     žiadne meno nesmie chýbať v oboch ani byť v oboch súčasne.
func TestAK7_NilEnvNoteHandledParity(t *testing.T) {
	// Executor BEZ env-gated klientov = produkčná realita s nevyplneným env.
	ex := &investigationExecutor{}
	if got := ex.envGatedToolClientsConfigured(); got != nil {
		t.Fatalf("nil-env executor → envGatedToolClientsConfigured=%v, čakám nil", got)
	}
	configured := ex.envGatedToolClientsConfigured()
	reg := tools.NewCatalog()

	handled := handledToolsForRun(reg, dummyBridge(), configured)
	wantHandled := []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "web_search", "web_fetch", "dns_resolve", "litellm_api", "docs_query"}
	if !slices.Equal(handled, wantHandled) {
		t.Fatalf("nil-env handled=%v, čakám %v", handled, wantHandled)
	}

	const wantNote = "UNAVAILABLE TOOLS (registered but no handler this run — do NOT call, calling wastes budget): k8s_read, db_select, zabbix_api, gitlab_code_search, gitlab_create_issue, argocd_api, harbor_api, sonarqube_api\n" +
		"If you previously used these, pick an available tool or reason from existing evidence instead.\n"
	note := unavailableToolsNote(reg, configured)
	if note != wantNote {
		t.Fatalf("nil-env note:\ngot:  %q\nwant: %q", note, wantNote)
	}

	// env-gated 6: NEinzerované + v note (pre-change semantika).
	for _, name := range []string{"harbor_api", "argocd_api", "gitlab_code_search", "gitlab_create_issue", "zabbix_api", "sonarqube_api"} {
		if slices.Contains(handled, name) {
			t.Fatalf("env-gated %q inzerovaný v handled bez klienta: %v", name, handled)
		}
		if !strings.Contains(note, name) {
			t.Fatalf("env-gated %q chýba v note: %q", name, note)
		}
	}
	// default-backed 6: inzerované aj bez env (in-cluster defaulty / systémový
	// resolver) — parita s loki/prom precedentom.
	for _, name := range []string{"tempo_trace", "tempo_search", "orbit_executions", "orbit_env_summary", "dns_resolve", "litellm_api"} {
		if !slices.Contains(handled, name) {
			t.Fatalf("default-backed %q musí byť inzerovaný: %v", name, handled)
		}
	}

	// Kompletný stav: každé non-core meno je handled XOR note XOR call_agent.
	nonCore := 0
	inNote := func(name string) bool { return strings.Contains(note, name) }
	for _, name := range reg.NameList() {
		spec, ok := reg.Lookup(name)
		if !ok || spec.Core {
			continue
		}
		nonCore++
		switch {
		case name == agentloop.CallAgentToolName:
			if slices.Contains(handled, name) || inNote(name) {
				t.Fatalf("call_agent musí ostať mimo oboch zoznamov (loop-internal): %v / %q", handled, note)
			}
		case slices.Contains(handled, name):
			if inNote(name) {
				t.Fatalf("%q súčasne handled aj unavailable (drift #134/#152):\n%s", name, note)
			}
		default:
			if !inNote(name) {
				t.Fatalf("%q ani handled ani unavailable — nezdokumentovaný v prompte (regresia #152)", name)
			}
		}
	}
	if nonCore != 22 {
		t.Fatalf("non-core nástrojov=%d, čakám 22 (F-309 povrch + write #180 + supplement #187 + label names #196 + sonarqube #206)", nonCore)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
