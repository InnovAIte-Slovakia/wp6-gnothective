package tools

import (
	"testing"
	"time"
)

// TestCatalog_CellsMatchAna04Table — table-driven cell-by-cell oververenie
// KAZDEHO F-309 nástroja (18 verbatim + write #180 + supplement #187) + 3 core
// proti normatívnej tabuľke.
// Toto je S7 D5 "per-tool AK coverage": ak catalog.go driftne od tabuľky, tento
// test padne na konkrétnom riadku + stĺpci (Timeout/RatePerMin/Auth/Target/
// Degraded/ReadOnly). Žiadny live zdroj — čisté porovnanie kód-vs-normatívna
// tabuľka (implementor encodes = single source; test = guard proti driftu).
func TestCatalog_CellsMatchAna04Table(t *testing.T) {
	// Očakávané hodnoty = verbatim (F-309 normatívna tabuľka).
	want := []struct {
		name       string
		timeout    time.Duration
		ratePerMin int
		auth       string
		target     string
		degraded   string
		readOnly   bool
	}{
		{"loki_query", t60s, 10, AuthInCluster, "Loki query_range", DegCircuitBreaker, true},
		// requirement S3: F-311 supplement — discovery hodnôt labelov
		// (tabuľkový riadok doplní S5 write-back).
		{"loki_label_values", t60s, 10, AuthInCluster, "Loki label values", DegCircuitBreaker, true},
		{"loki_label_names", t60s, 10, AuthInCluster, "Loki label names", DegCircuitBreaker, true},
		{"prom_query", t60s, 10, AuthInCluster, "Prometheus", DegCircuitBreaker, true},
		{"tempo_trace", t30s, 10, AuthInCluster, "Tempo /api/traces", DegCircuitBreaker, true},
		{"tempo_search", t60s, 10, AuthInCluster, "Tempo /api/search", DegCircuitBreaker, true},
		{"orbit_executions", t30s, 5, AuthPublicAPI, "Orbit REST", DegCircuitBreaker, true},
		{"orbit_env_summary", t30s, 5, AuthPublicAPI, "Orbit REST", DegCircuitBreaker, true},
		{"k8s_read", t30s, 10, AuthSAToken, "K8s API", DegCircuitBreaker, true},
		{"db_select", t30s, 5, AuthPSQLRole, "orbit_logs (SELECT-only)", DegCircuitBreaker, true},
		{"zabbix_api", t30s, 5, AuthReadOnly, "Zabbix API v6", DegInt09, true},
		{"web_search", t45s, 5, AuthMCP, "exa/jina", DegMCPFallback, true},
		{"web_fetch", t45s, 5, AuthMCP, "jina", DegMCPFallback, true},
		{"call_agent", t30s, 0, AuthInterne, "sub-agent dispatch", DegNA, false},
		// requirement S4 (#180): Target nesie aj read rozšírenie nástroja
		// (issues search, CI job trace) — vedomý drift od cell.
		{"gitlab_code_search", t30s, 5, AuthPAT, "GitLab API (issues search, CI job trace)", DegCircuitBreaker, true},
		// requirement S3 (#180): PRVÝ write nástroj (ReadOnly=false) — nie je v
		// F-309 tabuľke (vedomý prírastok); write politika: analyze-only
		// env-gated GITLAB_API_BASE+GITLAB_PAT, idempotency guard + audit.
		{"gitlab_create_issue", t30s, 5, AuthPAT, "GitLab API (create issue, idempotent)", DegCircuitBreaker, false},
		{"dns_resolve", t30s, 20, AuthNone, "CoreDNS", DegCircuitBreaker, true},
		{"argocd_api", t30s, 5, AuthToken, "ArgoCD", DegCircuitBreaker, true},
		{"harbor_api", t30s, 5, AuthRobot, "Harbor", DegCircuitBreaker, true},
		{"litellm_api", t30s, 5, AuthVirtualKey, "LiteLLM", DegFallbackModel, true},
		{"docs_query", t30s, 10, AuthMCP, "context7 via MCP (bridge T-309)", DegMCPFallback, true},
		// requirement: SonarQube quality gate (Bearer token, env-gated
		// SONAR_HOST_URL; projectKey gnothective je CONST v klientovi → args
		// none). Nie je v F-309 tabuľke — vedomý prírastok.
		{"sonarqube_api", t30s, 5, AuthToken, "SonarQube quality gate", DegCircuitBreaker, true},
		// core evidence nástroje (nie F-309 externý povrch; lokálne ready).
		{"get_evidence", t5s, 0, AuthNone, "evidence store", DegNA, true},
		{"list_problems", t5s, 0, AuthNone, "problem store", DegNA, true},
		{"refetch_evidence", t5s, 0, AuthNone, "evidence store", DegNA, true},
		// review finding: core memory_write — interný zápis faktu (ReadOnly
		// false), loop-internal intercept; nie je F-309 externý povrch.
		{"memory_write", t5s, 0, AuthNone, "investigation memory", DegNA, false},
	}
	r := NewCatalog()
	if r.F309Count() != 22 {
		t.Fatalf("F309Count=%d, čakám 22 (18 F-309 + write gitlab_create_issue #180 + loki_label_values #187 + loki_label_names #196 + sonarqube_api #206)", r.F309Count())
	}
	if r.CoreCount() != 4 {
		t.Fatalf("CoreCount=%d, čakám 4 (get_evidence/list_problems/refetch_evidence/memory_write)", r.CoreCount())
	}
	seen := make(map[string]bool)
	for _, w := range want {
		s, ok := r.Lookup(w.name)
		if !ok {
			t.Fatalf("nástroj %q nie je registrovaný (chýba v DefaultCatalog)", w.name)
		}
		seen[w.name] = true
		if s.Timeout != w.timeout {
			t.Errorf("%s: Timeout=%v, čakám %v (ana/04 cell)", w.name, s.Timeout, w.timeout)
		}
		if s.RatePerMin != w.ratePerMin {
			t.Errorf("%s: RatePerMin=%d/min, čakám %d/min (ana/04 cell)", w.name, s.RatePerMin, w.ratePerMin)
		}
		if s.Auth != w.auth {
			t.Errorf("%s: Auth=%q, čakám %q (ana/04 cell)", w.name, s.Auth, w.auth)
		}
		if s.Target != w.target {
			t.Errorf("%s: Target=%q, čakám %q (ana/04 cell)", w.name, s.Target, w.target)
		}
		if s.Degraded != w.degraded {
			t.Errorf("%s: Degraded=%q, čakám %q (ana/04 cell)", w.name, s.Degraded, w.degraded)
		}
		if s.ReadOnly != w.readOnly {
			t.Errorf("%s: ReadOnly=%v, čakám %v (ana/04 cell)", w.name, s.ReadOnly, w.readOnly)
		}
	}
	// catalog neobsahuje NICO navyše oproti očakávaným 23 menám.
	if r.Len() != len(want) {
		t.Fatalf("Len=%d, čakám %d (registrované = očakávané mená)", r.Len(), len(want))
	}
	for _, name := range r.NameList() {
		if !seen[name] {
			t.Errorf("registrovaný nástroj %q nie je v očakávanej tabuľke (neznámy/nadbytočný)", name)
		}
	}
}

// TestCatalog_TimeoutFamilies — timeout rodiny podľa F-309 (S7 (b)): 60s
// (loki/prom/tempo_search), 45s (web), 30s (zvyšok F-309), 5s (core).
func TestCatalog_TimeoutFamilies(t *testing.T) {
	r := NewCatalog()
	families := []struct {
		d     time.Duration
		names []string
	}{
		{60 * time.Second, []string{"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_search"}},
		{45 * time.Second, []string{"web_search", "web_fetch"}},
		{5 * time.Second, []string{"get_evidence", "list_problems", "refetch_evidence", "memory_write"}},
		{30 * time.Second, []string{"tempo_trace", "orbit_executions", "orbit_env_summary",
			"k8s_read", "db_select", "zabbix_api", "call_agent", "gitlab_code_search",
			"gitlab_create_issue", "dns_resolve", "argocd_api", "harbor_api", "litellm_api", "docs_query",
			"sonarqube_api"}},
	}
	for _, fam := range families {
		for _, name := range fam.names {
			s, ok := r.Lookup(name)
			if !ok {
				t.Fatalf("%s: neexistuje v registri", name)
			}
			if s.Timeout != fam.d {
				t.Errorf("%s: Timeout=%v, čakám %v (timeout rodina)", name, s.Timeout, fam.d)
			}
		}
	}
}

// Generated/modified by AI Kilo, used model ornith-1.5
