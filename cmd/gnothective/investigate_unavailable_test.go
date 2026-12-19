package main

// S3 (D2): unavailableToolsNote — výpočet run-level deklarácie
// nástrojov bez handlera. Čisto in-memory (registry + fake), žiadna DB ani LLM.

import (
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

// unavailableExpected — 8 registrovaných NIE-core nástrojov bez handlera pre
// tento beh (stav po S3, S3 a requirement: 8
// predošlých 7 + sonarqube_api env-gated (SONAR_HOST_URL+SONAR_TOKEN);
// gitlab_create_issue write pribudol do env-gated množiny — bez GITLAB_* env
// je unavailable; gitlab_code_search má env-gated handler, litellm_api
// statický — LITELLM_BASE_URL default; orbit_executions/orbit_env_summary už
// handler MAJÚ — orbitObs klient, ORBIT_API_BASE default; tempo_trace/
// tempo_search/dns_resolve z S2). 22 F-309+supplement+write mínus 13 handled
// (loki_query/loki_label_values/loki_label_names/prom_query/tempo_trace/
// tempo_search/orbit_executions/orbit_env_summary/dns_resolve/litellm_api +
// web_search/web_fetch/docs_query cez MCP bridge) mínus call_agent. call_agent
// vypadáva, lebo ho obsluhuje lead v agentloop.handleCallAgent (loop.go:756)
// SKÔR než tool_call dôjde do mcpToolsRunner — handler má, takže deklarácia
// "unavailable" by bola nepravdivá (code-truth, nie blind-zoznam zo spec).
var unavailableExpected = []string{
	"k8s_read", "db_select", "zabbix_api",
	"gitlab_code_search", "gitlab_create_issue",
	"argocd_api", "harbor_api", "sonarqube_api",
}

// TestUnavailableToolsNote_Content (D2): plný catalog (tools.NewCatalog
// 25 nástrojov) → note obsahuje EXAKTNE 8 očakávaných mien, žiadne core
// (get_evidence/list_problems/refetch_evidence) ani handled (loki_query/loki_
// label_values/prom_query/tempo_*/orbit_*/dns_resolve/litellm_api/web_search/
// web_fetch/docs_query/call_agent).
func TestUnavailableToolsNote_Content(t *testing.T) {
	note := unavailableToolsNote(tools.NewCatalog(), nil)
	if note == "" {
		t.Fatalf("plný catalog → prázdny note, čakám 8 unavailable")
	}
	for _, name := range unavailableExpected {
		if !strings.Contains(note, name) {
			t.Fatalf("note neobsahuje očakávané unavailable %q:\n%s", name, note)
		}
	}
	// core + handled sa v zozname NENachádzajú.
	for _, mustNot := range []string{
		"get_evidence", "list_problems", "refetch_evidence", // core
		"loki_query", "loki_label_values", "prom_query", "tempo_trace", "tempo_search", "dns_resolve", // handled (S2, #187)
		"orbit_executions", "orbit_env_summary", // handled (S3)
		"litellm_api",                                         // handled (S4b, statický)
		"web_search", "web_fetch", "docs_query", "call_agent", // handled
	} {
		// "call_agent" by sa mohlo lexikálne objaviť len ako samostatný názov;
		// overíme že nie je vymenovaný medzi unavailable (záporný výskyt mena
		// ako samostatného tokenu v zozname mien).
		if strings.Contains(note, mustNot+",") || strings.Contains(note, ", "+mustNot) || strings.HasSuffix(strings.TrimSpace(note), mustNot) {
			t.Fatalf("note neprávom obsahuje handled/core %q ako unavailable:\n%s", mustNot, note)
		}
	}
	// Formát: 2 riadky (header + jedna veta), ≤ 3.
	if n := strings.Count(note, "\n"); n != 2 {
		t.Fatalf("note má %d \\n, čakám 2 (header + jedna veta, ≤3 riadky):\n%s", n, note)
	}
}

// TestUnavailableToolsNote_NilRegistryNoOp (nil-seam parita): nil registry →
// prázdny note → byte-identický prompt (agentloop no-op).
func TestUnavailableToolsNote_NilRegistryNoOp(t *testing.T) {
	if got := unavailableToolsNote(nil, nil); got != "" {
		t.Fatalf("nil registry → note=%q, čakám prázdny (no-op)", got)
	}
}

// TestUnavailableToolsNote_NoUnhandledNoOp (nil-seam parita): registry bez
// žiadneho neobslúženého externého nástroja → prázdny note (len core + handled
// registrované → nič nezostane).
func TestUnavailableToolsNote_NoUnhandledNoOp(t *testing.T) {
	reg := tools.New()
	for _, name := range []string{"get_evidence", "list_problems", "refetch_evidence"} {
		if err := reg.Register(tools.Spec{Name: name, Core: true}); err != nil {
			t.Fatalf("Register(%q): %v", name, err)
		}
	}
	for name := range unavailableToolsHandledThisRun {
		if err := reg.Register(tools.Spec{Name: name}); err != nil {
			t.Fatalf("Register(%q): %v", name, err)
		}
	}
	if got := unavailableToolsNote(reg, nil); got != "" {
		t.Fatalf("registry bez neobslúžených externých nástrojov → note=%q, čakám prázdny (no-op)", got)
	}
}

// TestUnavailableToolsNote_OrderStable: poradie mien v note = poradie v registry
// NameList (stabilné), nie abecedné.
func TestUnavailableToolsNote_OrderStable(t *testing.T) {
	reg := tools.NewCatalog()
	note := unavailableToolsNote(reg, nil)
	// k8s_read aj db_select sú po sebe v catalogu (riadky 32-33)
	// → v note musia byť "k8s_read, db_select" v tomto poradí (S3 kotva —
	// orbit dvojica je už handled a v note sa nenachádza).
	if !strings.Contains(note, "k8s_read, db_select") {
		t.Fatalf("note nezachováva registračné poradie (k8s_read pred db_select):\n%s", note)
	}
}

// TestUnavailableToolsNote_EnvGatedConfigured (AK-7, S4a/S4b
// rozšírené S3, requirement): nevyplnené env (nil klienti) →
// env-gated mená ostávajú v note (8 — vrátane write gitlab_create_issue a
// sonarqube_api) — pre-change stav mínus statické nové handlery;
// nakonfigurovaný env-gated klient → jeho meno z note vypadne (7) — parita
// s handledToolsForRun (nikto nesmie byť súčasne
// handled aj unavailable). Note text/poradie ostávajú pinnuté.
func TestUnavailableToolsNote_EnvGatedConfigured(t *testing.T) {
	const header = "UNAVAILABLE TOOLS (registered but no handler this run — do NOT call, calling wastes budget): "

	// nil klienti: pinovaný 8-menný stav (produkcia bez nových env).
	note := unavailableToolsNote(tools.NewCatalog(), nil)
	wantNil := header + "k8s_read, db_select, zabbix_api, gitlab_code_search, gitlab_create_issue, argocd_api, harbor_api, sonarqube_api\n"
	if !strings.HasPrefix(note, wantNil) {
		t.Fatalf("nil env-gated note:\ngot:  %q\nwant: %q", note, wantNil)
	}

	// harbor klient nakonfigurovaný: harbor_api vypadáva (7 mien), zvyšok ostáva.
	note = unavailableToolsNote(tools.NewCatalog(), map[string]bool{"harbor_api": true})
	wantHarbor := header + "k8s_read, db_select, zabbix_api, gitlab_code_search, gitlab_create_issue, argocd_api, sonarqube_api\n"
	if !strings.HasPrefix(note, wantHarbor) {
		t.Fatalf("harbor-configured note:\ngot:  %q\nwant: %q", note, wantHarbor)
	}
	if strings.Contains(note, "harbor_api") {
		t.Fatalf("harbor_api ostal v note s nakonfigurovaným klientom (drift handled×note):\n%s", note)
	}

	// argocd klient nakonfigurovaný: argocd_api vypadáva (7 mien), zvyšok
	// ostáva (S4a — parita s harbor-configured vetvou).
	note = unavailableToolsNote(tools.NewCatalog(), map[string]bool{"argocd_api": true})
	wantArgo := header + "k8s_read, db_select, zabbix_api, gitlab_code_search, gitlab_create_issue, harbor_api, sonarqube_api\n"
	if !strings.HasPrefix(note, wantArgo) {
		t.Fatalf("argocd-configured note:\ngot:  %q\nwant: %q", note, wantArgo)
	}
	if strings.Contains(note, "argocd_api") {
		t.Fatalf("argocd_api ostal v note s nakonfigurovaným klientom (drift handled×note):\n%s", note)
	}

	// gitlab klient nakonfigurovaný: gitlab_code_search vypadáva (7 mien),
	// zvyšok ostáva (S4b — parita s harbor/argocd-configured vetvami; S3:
	// gitlab_create_issue má vlastný write gate — zostáva v note).
	note = unavailableToolsNote(tools.NewCatalog(), map[string]bool{"gitlab_code_search": true})
	wantGitLab := header + "k8s_read, db_select, zabbix_api, gitlab_create_issue, argocd_api, harbor_api, sonarqube_api\n"
	if !strings.HasPrefix(note, wantGitLab) {
		t.Fatalf("gitlab-configured note:\ngot:  %q\nwant: %q", note, wantGitLab)
	}
	if strings.Contains(note, "gitlab_code_search") {
		t.Fatalf("gitlab_code_search ostal v note s nakonfigurovaným klientom (drift handled×note):\n%s", note)
	}

	// gitlab write-ready (S3, #180): gitlab_create_issue vypadáva (7 mien) aj
	// bez read code_search — write gate je nezávislý.
	note = unavailableToolsNote(tools.NewCatalog(), map[string]bool{"gitlab_create_issue": true})
	wantGitLabWrite := header + "k8s_read, db_select, zabbix_api, gitlab_code_search, argocd_api, harbor_api, sonarqube_api\n"
	if !strings.HasPrefix(note, wantGitLabWrite) {
		t.Fatalf("gitlab-write-configured note:\ngot:  %q\nwant: %q", note, wantGitLabWrite)
	}
	if strings.Contains(note, "gitlab_create_issue") {
		t.Fatalf("gitlab_create_issue ostal v note s write-ready gate (drift handled×note):\n%s", note)
	}

	// zabbix klient nakonfigurovaný: zabbix_api vypadáva (7 mien), zvyšok
	// ostáva (S5 — parita s harbor/argocd/gitlab-configured vetvami).
	note = unavailableToolsNote(tools.NewCatalog(), map[string]bool{"zabbix_api": true})
	wantZabbix := header + "k8s_read, db_select, gitlab_code_search, gitlab_create_issue, argocd_api, harbor_api, sonarqube_api\n"
	if !strings.HasPrefix(note, wantZabbix) {
		t.Fatalf("zabbix-configured note:\ngot:  %q\nwant: %q", note, wantZabbix)
	}
	if strings.Contains(note, "zabbix_api") {
		t.Fatalf("zabbix_api ostal v note s nakonfigurovaným klientom (drift handled×note):\n%s", note)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
