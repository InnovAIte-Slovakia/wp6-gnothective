// Package tools — registry metadát read-only nástrojov vyšetrovania (requirement #30
// F-309:127–148, §2.3b). Single source of truth pre názov
// per-tool timeout, rate limit, auth triedu, cieľ a degraded správanie. Enforced
// in code, not prompt (frozen spec requirement #1).
//
// NULOVÉ interné závislosti (pitfall note): balík neimportuje agentloop ani
// investigate ani store ani config. agentloop smie importovať tools (jedno-smerný
// import, dispatch enforcement v loop.go). Handler-y nástrojov (loki/prom/MCP
// bridge) sú requirement (out of scope) — registry drží iba METADATÁ + enforcement
// seam-y (Lookup/Allow/Wait/WBTimeout/ValidateWhitelist), nie implementáciu.
//
// Zodpovednosti:
//   - Spec: metadata jedného nástroja (Name/Timeout/RatePerMin/Auth/Target/
//     Degraded/ReadOnly/Core/Args).
//   - ArgSpec + ValidateArgs: argument kontrakt — Manifest args
//     render, JSON schéma, hard error pre neznáme kľúče na runTool boundary.
//   - Registry: name→Spec (Register/Lookup/NameList/Len) + per-tool rate limiter
//     (token bucket, hand-rolled — x/time/rate nie je v go.mod) + per-tool
//     statement timeout (WBTimeout) + per-call circuit breaker (BreakerAllow/
//     BreakerReport, F-802) + ValidateWhitelist.
//   - Catalog: 18 F-309 nástrojov (verbatim z) + 3 core evidence
//     nástroje (get_evidence/list_problems/refetch_evidence — lokálne, core=true).
//   - RedactOutput: centrálny sanitiser tool outputov (scrub glpat-/sk- tokeny,
//     DSN password segmenty, Bearer hodnoty) — "secrets nikdy v output" (AK requirement).
package tools

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Spec — metadata jedného read-only nástroja v registri (requirement, F-309). Handler
// (skutočná implementácia volania) NIE je súčasťou — tá je requirement (MCP bridge).
type Spec struct {
	// Name — kanonický názov nástroja (tool_call meno, e.g. "loki_query").
	Name string
	// Timeout — per-tool statement/exec timeout (F-309: loki/prom 60 s, web 45 s,
	// ostatné 30 s; core evidence 5 s). db_select statement timeout = 30 s.
	Timeout time.Duration
	// RatePerMin — rate limit (tokeny/min); 0 = bez limitu (core evidence nástroje).
	RatePerMin int
	// Auth — autorizačná trieda (AuthInCluster/AuthPAT/...), NIE hodnota (žiadny
	// token/secret tu; len klasifikácia triedy pre audit).
	Auth string
	// Target — cieľový endpoint/systém (e.g. "Loki query_range", "K8s API").
	Target string
	// Degraded — degraded správanie pri výpadku (circuit breaker/INT-09/...).
	Degraded string
	// ReadOnly — true = nástroj NIKDY nepíše do monitorovaného systému (read-only
	// observácia, architektonický princíp frozen spec). call_agent = false
	// (orchestrácia sub-agentov, nie dátový zápis).
	ReadOnly bool
	// Core — true = core evidence nástroj (lokálny store read, nie F-309 externý).
	Core bool
	// Args — deklarovaný argument kontrakt nástroja (review finding D1)
	// Manifest render + hard error pre neznáme kľúče. Prázdny/nil = nástroj
	// neprijíma žiadne argumenty ("args: none") — katalóg deklaruje Args pre
	// KAŽDÝ nástroj (DefaultCatalog komplet test), aby enforcement nezišiel
	// z driftu.
	Args []ArgSpec
	// Use — tool cookbook (review finding): ČISTÉ DÁTA, nie logika. Presne
	// dva verbatim riadky: [0] kanonický dotaz (prefix "use ") a [1]
	// anti-pattern (prefix "avoid "). Render ich pripája k tool-riadku
	// ManifestWithCookbook; nil = bez cookbooku (nástroje mimo review finding množiny).
	// Single-line tvar je zámerný: handled/env-gated filter odoberá cookbook
	// SPOLU s tool-riadkom, takže cookbook nikdy neodporučí nedostupný nástroj.
	Use []string
}

// Autorizačné triedy (klasifikácia, nie hodnoty — žiadne tokeny v kóde).
const (
	AuthInCluster  = "in-cluster"  // in-cluster (loki/prom/tempo/k8s)
	AuthPublicAPI  = "public API"  // verejná REST API (orbit)
	AuthSAToken    = "SA token"    // Kubernetes ServiceAccount token (k8s_read)
	AuthPSQLRole   = "PSQL role"   // DB rola (db_select, SELECT-only)
	AuthReadOnly   = "read-only"   // read-only API key (zabbix_api)
	AuthMCP        = "MCP"         // MCP gateway (web_search/web_fetch)
	AuthPAT        = "PAT"         // GitLab personal access token (gitlab_code_search)
	AuthToken      = "token"       // API token (argocd_api)
	AuthRobot      = "robot"       // Harbor robot account (harbor_api)
	AuthVirtualKey = "virtual key" // LiteLLM virtual key (litellm_api)
	AuthInterne    = "interné"     // interný dispatch (call_agent)
	AuthNone       = ""            // žiadna auth (dns_resolve/docs_query)
)

// Degraded správanie pri výpadku zdroja (F-309 stĺpec "Degraded správanie").
const (
	DegCircuitBreaker = "circuit breaker"
	DegInt09          = "INT-09 degradácia"
	DegMCPFallback    = "MCP fallback"
	DegFallbackModel  = "fallback model"
	DegNA             = "n/a"
)

// Registry — single source of truth metadát nástrojov. Thread-safe (RWMutex).
// Nesie per-tool rate limiter (token bucket) + per-tool timeout helpery +
// per-call circuit breaker (F-802).
type Registry struct {
	mu      sync.RWMutex
	specs   map[string]Spec
	order   []string // registračný poradie (NameList stabilné)
	limiter *RateLimiter
	// Breaker — per-call circuit breaker (F-802, §2.10 pravidlo 2).
	// Exportované pre injektovaný clock v testoch (NewBreaker(fakeClock));
	// New()-only inicializácia + nil-guard v BreakerAllow/BreakerReport (literál
	// &Registry{} → nil, gate je no-op = behavior-preserving).
	Breaker *Breaker
}

// New — prázdna registry (bez nástrojov). Rate limiter hand-rolled token bucket
// (x/time/rate nie je v go.mod — žiadna nová dependencia, frozen spec constraint).
// Breaker hand-rolled (breaker.go), žiadna nová dependencia (pitfall note).
func New() *Registry {
	return &Registry{
		specs:   make(map[string]Spec),
		limiter: NewRateLimiter(time.Now),
		Breaker: NewBreaker(time.Now),
	}
}

// NewCatalog — registry hneď naplnená DefaultCatalog() (18 F-309 + 3 core).
func NewCatalog() *Registry {
	r := New()
	if err := DefaultCatalog(r); err != nil {
		// DefaultCatalog je deterministický kód — duplikát názov nepočká; panic
		// by bol programová chyba. V reálnom použití New()+DefaultCatalog v
		// cmd wiring; chyba = misconfig (caller rieši pri štarte).
		panic("tools: DefaultCatalog: " + err.Error())
	}
	return r
}

// Register — pridaj Spec (podľa Name). Duplikátny názov → chyba (single source
// of truth: každý nástroj práve raz). Prázdny Name → chyba.
func (r *Registry) Register(s Spec) error {
	if s.Name == "" {
		return fmt.Errorf("tools: Register: prázdny názov nástroja")
	}
	r.limiter.SetRate(s.Name, s.RatePerMin)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.specs[s.Name]; exists {
		return fmt.Errorf("tools: duplikátny nástroj %q", s.Name)
	}
	r.specs[s.Name] = s
	r.order = append(r.order, s.Name)
	return nil
}

// Lookup — metadata nástroja podľa názvu (neznámy → false).
func (r *Registry) Lookup(name string) (Spec, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.specs[name]
	return s, ok
}

// NameList — všetky registrované názvy vregistračnom poradí (stabilné).
func (r *Registry) NameList() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.order...)
}

// Len — počet registrovaných nástrojov (F-309 externé + core).
func (r *Registry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.specs)
}

// F309Count — počet F-309 externých nástrojov (Core=false).
func (r *Registry) F309Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, s := range r.specs {
		if !s.Core {
			n++
		}
	}
	return n
}

// CoreCount — počet core evidence nástrojov (Core=true).
func (r *Registry) CoreCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, s := range r.specs {
		if s.Core {
			n++
		}
	}
	return n
}

// ValidateWhitelist — overí že všetky nástroje v whiteliste roly sú registrované
// (single source of truth: whitelisty sú podmnožina registrovaných mien). Chyba
// menuje neznámy nástroj + rolu (requirement whitelist enforcement nad registrom).
func (r *Registry) ValidateWhitelist(role string, tools []string) error {
	var errs []error
	for _, t := range tools {
		if _, ok := r.Lookup(t); !ok {
			errs = append(errs, fmt.Errorf("rola %q: neregistrovaný nástroj %q", role, t))
		}
	}
	return errors.Join(errs...)
}

// --- rate-limit gate (dispatch enforcement, requirement) -------------------------

// Allow — povoľovací token pre nástroj (per-tool rate limit z RatePerMin).
// rate<=0 alebo neregistrovaný → allow (rate gate neplatný; unknown tool rieši
// Lookup samostatne). Nie je thread-safe samostatne — volať cez Registry (RWMutex
// guarduje Register; limiter má vlastný mutex).
func (r *Registry) Allow(tool string) bool {
	return r.limiter.Allow(tool)
}

// Wait — blokuj kým je dostupný rate-limit token, alebo ctx zrušenie. Použitie:
// dispatch pred tool execution (requirement: rate-limit prekročenie → honest tool
// error do agent kontextu, nie crash).
func (r *Registry) Wait(ctx context.Context, tool string) error {
	return r.limiter.Wait(ctx, tool)
}

// RetryAfter — čas kým bude ďalší token pre nástroj dostupný (0 = dostupný hneď
// alebo unlimited). Použitie: honest tool error "skús o Ns" do agent kontextu.
func (r *Registry) RetryAfter(tool string) time.Duration {
	return r.limiter.RetryAfter(tool)
}

// --- circuit breaker gate (dispatch enforcement, F-802) ---------------------

// isBreakerEligible — či nástroj podlieha circuit breakeru. Core evidence
// nástroje (lokálny store, Core=true) a call_agent (interný sub-agent dispatch,
// DegNA) breakeru NEpodliehajú — breaker je ochrana PER EXTERNÝ CALL (F-802,
// §2.10 pravidlo 2 + matrica Orbit/Zabbix riadok). Neznámy nástroj →
// false (rieši Lookup samostatne; breaker by ho aj tak považoval za
// closed-by-default). Katalogová Degraded label (napr. zabbix_api = DegInt09)
// ostáva nedotknutá — opisuje degraded DÁTOVÚ adjacenciu (INT-09), nie call
// protection; breaker je ortogonálna call-level ochrana.
func (r *Registry) isBreakerEligible(tool string) bool {
	s, ok := r.Lookup(tool)
	if !ok || s.Core {
		return false
	}
	if s.Name == "call_agent" {
		return false
	}
	return true
}

// BreakerAllow — povoľovací gate circuit breakera pre nástroj. nil Breaker
// (literál &Registry{}, requirement nekonfigurovaný) → (true, 0): behavior-preserving.
// Neeligible nástroj (Core + call_agent) → (true, 0): breaker sa neaplikuje.
// Inak deleguje na Breaker.Allow (closed→true; open&&<60s→false+retry;
// ≥60s→half-open sonda).
func (r *Registry) BreakerAllow(tool string) (bool, time.Duration) {
	if r.Breaker == nil || !r.isBreakerEligible(tool) {
		return true, 0
	}
	return r.Breaker.Allow(tool)
}

// BreakerReport — započítaj výsledok tool callu do circuit breakera. nil Breaker
// alebo neeligible nástroj (Core + call_agent) → no-op. Inak deleguje na
// Breaker.Report (poločítanie error-rate, open/half-open/closed prechody). Volané
// po Run (ok = rerr == nil), ešte PRED skorý return na chybe — single report point.
func (r *Registry) BreakerReport(tool string, ok bool) {
	if r.Breaker == nil || !r.isBreakerEligible(tool) {
		return
	}
	r.Breaker.Report(tool, ok)
}

// WBTimeout — per-tool statement timeout: vráti ctx s deadline = Timeout nástroja
// (pgx/db honori ctx deadline → statement timeout, F-309 db_select 30 s). ok=false
// keď nástroj neznámy alebo Timeout<=0 (ctx nezmenený). CancelFunc vždy vrátený
// (caller defer).
func (r *Registry) WBTimeout(ctx context.Context, tool string) (context.Context, context.CancelFunc, bool) {
	s, ok := r.Lookup(tool)
	if !ok || s.Timeout <= 0 {
		return ctx, func() {
			// intentionally empty: no-op CancelFunc — ctx sa nemení (sonar S1186, #89).
		}, false
	}
	tctx, cancel := context.WithTimeout(ctx, s.Timeout)
	return tctx, cancel, true
}

// SortedNameList — registrované názvy abecedne (test/unit porovnanie).
func (r *Registry) SortedNameList() []string {
	list := r.NameList()
	sort.Strings(list)
	return list
}

// Manifest — štruktúrovaný zoznam VŠETKÝCH registrovaných nástrojov vykreslený
// z METADÁT registry za behu (single source of truth: žiadny hard-coded zoznam,
// drift hint↔registry nemožný). Určený do systémového promptu agenta (agentloop
// ho vkladá ako sekciu „available tools"), aby model vedel, ktoré nástroje smie
// volať pod kanonickým menom a aký majú args tvar. Deterministický — stabilné
// registračné poradie z `order`, žiadne time.Now. Prázdna registry alebo žiadne
// nástroje → prázdny reťazec (behavior-preserving: caller pridaním Manifest() do
// promptu nemení výstup, rovnaký no-op princíp ako EvidenceHint).
func (r *Registry) Manifest() string {
	return r.manifest(false)
}

// ManifestWithCookbook — Manifest + cookbook suffixy (review finding)
// riadky Spec.Use sa pripájajú k tool-riadku (" | use … | avoid …"). Renderuje
// sa VÝHRADNE z agentloop.availableToolsManifest s handled-setom — teda až po
// handledToolsForRun + env-gated filtri (cmd), a filterManifestToHandled ho
// odoberá spolu s tool-riadkom. Bez handled-setu (legacy no-op cesta) sa
// cookbook NErenderuje — Manifest() ostáva byte-identický.
func (r *Registry) ManifestWithCookbook() string {
	return r.manifest(true)
}

// manifest — spoločný render Manifest/ManifestWithCookbook (withCookbook riadi
// IBA pripnutie Spec.Use dát; enforcement ani poradie sa nemení).
func (r *Registry) manifest(withCookbook bool) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.order) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available tools (generated from ToolRegistry — single source of truth). ")
	b.WriteString("Call each tool by its exact name with a JSON object of arguments.\n")
	for _, name := range r.order {
		s := r.specs[name]
		rate := "unlimited"
		if s.RatePerMin > 0 {
			rate = fmt.Sprintf("%d/min", s.RatePerMin)
		}
		ro := "read-only"
		if !s.ReadOnly {
			ro = "not read-only"
		}
		auth := s.Auth
		if auth == "" {
			auth = "none"
		}
		// (review finding D1): kompaktný args kontrakt namiesto holého
		// "JSON object" — agent vidí presné kľúče (query/from/to/limit...),
		// enumy a rozsahy ešte pred volaním; neznámy kľúč = hard error
		// (ValidateArgs v runTool boundary).
		line := fmt.Sprintf("- %s: %s | args: %s | auth: %s | timeout: %s | rate: %s | %s",
			name, s.Target, s.manifestArgs(), auth, s.Timeout, rate, ro)
		if s.Core {
			line += " | core"
		}
		// review finding: cookbook = dáta zo Spec.Use (use + avoid), pripnuté
		// k TOMU ISTÉMU riadku — filter handled množiny ho odoberie s ním.
		if withCookbook && len(s.Use) > 0 {
			line += " | " + strings.Join(s.Use, " | ")
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
