package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

// --- DefaultCatalog: counts + exact metadata (F-309:127-148 verbatim) -------

// TestDefaultCatalog_Counts: 21 externých (18 F-309 + write gitlab_create_issue
// #180 + loki_label_values #187 + loki_label_names #196) + sonarqube_api
// (requirement) + 4 core (review finding: +memory_write) = 26 registrovaných.
func TestDefaultCatalog_Counts(t *testing.T) {
	r := NewCatalog()
	if got := r.Len(); got != 26 {
		t.Fatalf("Len=%d, čakám 26 (22 externých + 4 core)", got)
	}
	if got := r.F309Count(); got != 22 {
		t.Fatalf("F309Count=%d, čakám 22 (18 F-309 + write #180 + supplement #187 + label names #196 + sonarqube #206)", got)
	}
	if got := r.CoreCount(); got != 4 {
		t.Fatalf("CoreCount=%d, čakám 4", got)
	}
}

// TestDefaultCatalog_ExactMetadata: kľúčové tool-y majú EXAKTNÉ metadata z
// normatívnej tabuľky (timeout + rate + auth + degraded).
func TestDefaultCatalog_ExactMetadata(t *testing.T) {
	r := NewCatalog()
	cases := []struct {
		name                   string
		wantTimeout            time.Duration
		wantRate               int
		wantAuth, wantDegraded string
		wantReadOnly           bool
	}{
		{"loki_query", t60s, 10, AuthInCluster, DegCircuitBreaker, true},
		{"prom_query", t60s, 10, AuthInCluster, DegCircuitBreaker, true},
		{"tempo_trace", t30s, 10, AuthInCluster, DegCircuitBreaker, true},
		{"tempo_search", t60s, 10, AuthInCluster, DegCircuitBreaker, true},
		{"db_select", t30s, 5, AuthPSQLRole, DegCircuitBreaker, true}, // statement timeout 30 s
		{"zabbix_api", t30s, 5, AuthReadOnly, DegInt09, true},
		{"web_search", t45s, 5, AuthMCP, DegMCPFallback, true},
		{"web_fetch", t45s, 5, AuthMCP, DegMCPFallback, true},
		{"dns_resolve", t30s, 20, AuthNone, DegCircuitBreaker, true},
		{"gitlab_code_search", t30s, 5, AuthPAT, DegCircuitBreaker, true},
		{"gitlab_create_issue", t30s, 5, AuthPAT, DegCircuitBreaker, false}, // prvý write (#180 S3)
		{"argocd_api", t30s, 5, AuthToken, DegCircuitBreaker, true},
		{"harbor_api", t30s, 5, AuthRobot, DegCircuitBreaker, true},
		{"litellm_api", t30s, 5, AuthVirtualKey, DegFallbackModel, true},
		{"docs_query", t30s, 10, AuthMCP, DegMCPFallback, true},
		{"k8s_read", t30s, 10, AuthSAToken, DegCircuitBreaker, true},
		{"call_agent", t30s, 0, AuthInterne, DegNA, false}, // orchestrácia, nie RO
		// requirement: sonarqube_api — read-only quality gate (Bearer token
		// env-gated SONAR_HOST_URL; kľúč projectKey je CONST v klientovi).
		{"sonarqube_api", t30s, 5, AuthToken, DegCircuitBreaker, true},
	}
	for _, tc := range cases {
		s, ok := r.Lookup(tc.name)
		if !ok {
			t.Fatalf("%s: nie je registrovaný (F-309/18)", tc.name)
		}
		if s.Timeout != tc.wantTimeout {
			t.Fatalf("%s: Timeout=%v, čakám %v", tc.name, s.Timeout, tc.wantTimeout)
		}
		if s.RatePerMin != tc.wantRate {
			t.Fatalf("%s: RatePerMin=%d, čakám %d", tc.name, s.RatePerMin, tc.wantRate)
		}
		if s.Auth != tc.wantAuth {
			t.Fatalf("%s: Auth=%q, čakám %q", tc.name, s.Auth, tc.wantAuth)
		}
		if s.Degraded != tc.wantDegraded {
			t.Fatalf("%s: Degraded=%q, čakám %q", tc.name, s.Degraded, tc.wantDegraded)
		}
		if s.ReadOnly != tc.wantReadOnly {
			t.Fatalf("%s: ReadOnly=%v, čakám %v", tc.name, s.ReadOnly, tc.wantReadOnly)
		}
	}
}

// TestDefaultCatalog_CoreEvidence: 3 core nástroje sú lokálne ready (core=true,
// bez rate limitu, 5 s timeout, read-only).
func TestDefaultCatalog_CoreEvidence(t *testing.T) {
	r := NewCatalog()
	for _, name := range []string{"get_evidence", "list_problems", "refetch_evidence"} {
		s, ok := r.Lookup(name)
		if !ok {
			t.Fatalf("%s: chýba v registri (core evidence)", name)
		}
		if !s.Core {
			t.Fatalf("%s: Core=false, čakám true", name)
		}
		if s.RatePerMin != 0 {
			t.Fatalf("%s: RatePerMin=%d, čakám 0 (lokálny, bez limitu)", name, s.RatePerMin)
		}
		if s.Timeout != t5s {
			t.Fatalf("%s: Timeout=%v, čakám 5s", name, s.Timeout)
		}
		if !s.ReadOnly {
			t.Fatalf("%s: ReadOnly=false, čakám true", name)
		}
	}
}

// TestAllF309NamesPresent: všetkých 18 F-309 mien + write gitlab_create_issue
// (#180) + supplement loki_label_values (#187) + loki_label_names (#196) +
// sonarqube_api (requirement) registrovaných (22 externých).
func TestAllF309NamesPresent(t *testing.T) {
	r := NewCatalog()
	want := []string{
		"loki_query", "loki_label_values", "loki_label_names", "prom_query", "tempo_trace", "tempo_search",
		"orbit_executions", "orbit_env_summary", "k8s_read", "db_select",
		"zabbix_api", "web_search", "web_fetch", "call_agent",
		"gitlab_code_search", "gitlab_create_issue", "dns_resolve", "argocd_api",
		"harbor_api", "litellm_api", "docs_query", "sonarqube_api",
	}
	for _, name := range want {
		if _, ok := r.Lookup(name); !ok {
			t.Fatalf("externý nástroj %q nie je registrovaný (21/21)", name)
		}
	}
	if r.F309Count() != len(want) {
		t.Fatalf("F309Count=%d, čakám %d", r.F309Count(), len(want))
	}
}

// TestNoWriteToolsRegistered — aktualizovaná write politika (requirement S3)
// pôvodná read-only zásada "žiadny write tool" je ZRUŠENÁ pre prvý write
// nástroj gitlab_create_issue (ReadOnly=false, vedome) — dostupný LEN analyze
// sub-agentovi (SubAgentToolWhitelist[analyze]), env-gated (GITLAB_API_BASE+
// GITLAB_PAT), s idempotency guardom a audit_log záznamom. call_agent ostáva
// výnimka typu orchestrácia (nie dátový zápis). review finding: memory_write
// je výnimka interného zápisu (investigation_memory), NIE write do
// monitorovaného systému. Všetky ostatné registrované nástroje ostávajú
// read-only.
func TestNoWriteToolsRegistered(t *testing.T) {
	r := NewCatalog()
	for _, name := range r.NameList() {
		s, _ := r.Lookup(name)
		if name == "call_agent" || name == "gitlab_create_issue" || name == "memory_write" {
			continue // tri dokumentované výnimky (pozri komentár vyššie)
		}
		if !s.ReadOnly {
			t.Fatalf("%s: ReadOnly=false — write tool registrovaný (porušenie read-only princípu)", name)
		}
	}
	// Pin novej politiky: prvý write nástroj MUSÍ byť ReadOnly=false.
	if s, ok := r.Lookup("gitlab_create_issue"); !ok || s.ReadOnly {
		t.Fatalf("gitlab_create_issue: ReadOnly musí byť false (prvý write nástroj #180)")
	}
}

// --- Register: chybové režimy ----------------------------------------------

// TestRegister_DuplicateName: duplikátny názov → chyba (single source of truth).
func TestRegister_DuplicateName(t *testing.T) {
	r := New()
	if err := r.Register(Spec{Name: "x", Timeout: t30s}); err != nil {
		t.Fatalf("prvý Register: %v", err)
	}
	if err := r.Register(Spec{Name: "x", Timeout: t30s}); err == nil {
		t.Fatalf("duplikátny Register nevrátil chybu")
	}
}

// TestRegister_EmptyName: prázdny názov → chyba.
func TestRegister_EmptyName(t *testing.T) {
	if err := New().Register(Spec{Timeout: t30s}); err == nil {
		t.Fatalf("Register s prázdnym názvom nevrátil chybu")
	}
}

// TestLookup_Unknown: neznámy nástroj → false.
func TestLookup_Unknown(t *testing.T) {
	r := NewCatalog()
	if _, ok := r.Lookup("nonexistent_tool"); ok {
		t.Fatalf("Lookup(neznámy) = true, čakám false")
	}
}

// --- ValidateWhitelist ------------------------------------------------------

// TestValidateWhitelist_OK: whitelist z registrovaných mien → nil.
func TestValidateWhitelist_OK(t *testing.T) {
	r := NewCatalog()
	if err := r.ValidateWhitelist("search", []string{"loki_query", "prom_query", "get_evidence"}); err != nil {
		t.Fatalf("ValidateWhitelist OK = %v, čakám nil", err)
	}
}

// TestValidateWhitelist_UnknownTool: whitelist s neregistrovaným menom → chyba
// menujúca nástroj + rolu (requirement enforcement nad registrom).
func TestValidateWhitelist_UnknownTool(t *testing.T) {
	r := NewCatalog()
	err := r.ValidateWhitelist("analyze", []string{"get_evidence", "backdoor_tool"})
	if err == nil {
		t.Fatalf("ValidateWhitelist(unknown) = nil, čakám chybu")
	}
	if !strings.Contains(err.Error(), "analyze") || !strings.Contains(err.Error(), "backdoor_tool") {
		t.Fatalf("chyba nemenuje rolu + nástroj: %v", err)
	}
}

// --- WBTimeout --------------------------------------------------------------

// TestWBTimeout_Known: známy tool s Timeout>0 → ok=true + ctx deadline nastavená.
func TestWBTimeout_Known(t *testing.T) {
	r := NewCatalog()
	tctx, cancel, ok := r.WBTimeout(context.Background(), "db_select")
	defer cancel()
	if !ok {
		t.Fatalf("WBTimeout(db_select) ok=false, čakám true")
	}
	dl, has := tctx.Deadline()
	if !has {
		t.Fatalf("db_select ctx nemá deadline (statement timeout 30 s)")
	}
	if got := time.Until(dl); got > 31*time.Second || got < 29*time.Second {
		t.Fatalf("db_select deadline=%s od teraz, čakám ~30 s", got)
	}
}

// TestWBTimeout_Unknown: neznámy tool → ok=false, ctx nezmenený.
func TestWBTimeout_Unknown(t *testing.T) {
	r := NewCatalog()
	base := context.Background()
	tctx, cancel, ok := r.WBTimeout(base, "nope")
	defer cancel()
	if ok {
		t.Fatalf("WBTimeout(unknown) ok=true, čakám false")
	}
	if _, has := tctx.Deadline(); has {
		t.Fatalf("unknown tool ctx má deadline, čakám nezmenený")
	}
}

// Generated/modified by AI Kilo, used model ornith-1.5
