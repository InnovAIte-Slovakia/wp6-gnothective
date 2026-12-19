package tools

import (
	"strings"
	"testing"
)

// --- Manifest: runtime render z registry (single source of truth, K3)

// TestManifest_RendersAllRegisteredTools — syntetická registry (3 nástroje
// registrované cez Register) → Manifest() obsahuje každý názov, v registračnom
// poradí, s args kontraktom (deklarované kľúče alebo "none").
func TestManifest_RendersAllRegisteredTools(t *testing.T) {
	r := New()
	want := []Spec{
		{Name: "alpha_tool", Timeout: t30s, RatePerMin: 5, Auth: AuthInCluster, Target: "Alpha API", ReadOnly: true,
			Args: []ArgSpec{{Name: "query", Type: ArgString, Required: true}, {Name: "limit", Type: ArgInt, Min: 1, Max: 500}}},
		{Name: "beta_tool", Timeout: t5s, Target: "Beta store", ReadOnly: true, Core: true},
		{Name: "gamma_tool", Timeout: t45s, RatePerMin: 0, Auth: AuthMCP, Target: "Gamma", ReadOnly: false},
	}
	for _, s := range want {
		if err := r.Register(s); err != nil {
			t.Fatalf("Register(%q): %v", s.Name, err)
		}
	}

	m := r.Manifest()
	for _, s := range want {
		// "- <name>:" je unikátny prefix riadku (ochrana proti substring matchu).
		if !strings.Contains(m, "- "+s.Name+":") {
			t.Fatalf("Manifest neobsahuje registrovaný nástroj %q:\n%s", s.Name, m)
		}
	}
	// args kontrakt: deklarované kľúče + rozsah; bez argov "none".
	if !strings.Contains(m, "- alpha_tool: Alpha API | args: query(string,req), limit(int 1..500) |") {
		t.Fatalf("Manifest neobsahuje args kontrakt alpha_tool:\n%s", m)
	}
	if strings.Contains(m, "args: JSON object") {
		t.Fatalf("Manifest stále obsahuje holý args marker:\n%s", m)
	}
	// core marker len pre core nástroj (bez argumentov → args: none).
	if strings.Contains(m, "beta_tool: Beta store") && !strings.Contains(m, "beta_tool: Beta store | args: none | auth: none | timeout: 5s | rate: unlimited | read-only | core") {
		t.Fatalf("beta_tool (core) riadok nemá očakávaný tvar:\n%s", m)
	}
	// Deterministické poradie: alpha < beta < gamma (registračné poradie z `order`).
	ia, ib, ig := strings.Index(m, "- alpha_tool:"), strings.Index(m, "- beta_tool:"), strings.Index(m, "- gamma_tool:")
	if ia >= ib || ib >= ig {
		t.Fatalf("Manifest poradie nie je registračné (ia=%d ib=%d ig=%d):\n%s", ia, ib, ig, m)
	}
}

// TestManifest_EmptyRegistryIsNoOp — prázdna registry → prázdny reťazec
// (behavior-preserving: caller pridaním manifestu do promptu nemení výstup,
// rovnaký no-op princíp ako EvidenceHint).
func TestManifest_EmptyRegistryIsNoOp(t *testing.T) {
	if got := New().Manifest(); got != "" {
		t.Fatalf("Manifest prázdnej registry = %q, čakám prázdny reťazec", got)
	}
}

// TestManifest_DeterministicRepeat — dve volania nad tou istou NewCatalog()
// registry dajú byte-identický výstup (žiadne time.Now; stabilné poradie =
// NameList). Overuje replikovateľnosť medzi retried behmi (NU-3).
func TestManifest_DeterministicRepeat(t *testing.T) {
	r := NewCatalog()
	a, b := r.Manifest(), r.Manifest()
	if a != b {
		t.Fatalf("Manifest nie je deterministický medzi volaniami:\n%q\n!=\n%q", a, b)
	}
	// Poradie v Manifest() == poradie v NameList() (registračné poradie).
	m := r.Manifest()
	last := -1
	for _, n := range r.NameList() {
		i := strings.Index(m, "- "+n+":")
		if i < 0 {
			t.Fatalf("Manifest neobsahuje nástroj z NewCatalog %q", n)
		}
		if i < last {
			t.Fatalf("Manifest poradie != NameList poradie pri %q", n)
		}
		last = i
	}
}

// cookbookTools — nástroje s cookbookom (review finding).
var cookbookTools = []string{"loki_query", "prom_query", "zabbix_api", "tempo_search", "litellm_api", "orbit_executions"}

// toolLine — celý Manifest riadok nástroja ("- <name>: ..." do konca riadku).
func toolLine(t *testing.T, manifest, name string) string {
	t.Helper()
	prefix := "- " + name + ":"
	for _, line := range strings.Split(manifest, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("Manifest neobsahuje riadok nástroja %q:\n%s", name, manifest)
	return ""
}

// TestManifestWithCookbook_Budget (review finding): cookbook render všetkých
// 26 nástrojov ≤ 5200 B; každý z 6 cookbook nástrojov nesie use + avoid na
// svojom tool-riadku; Manifest() (enforcement/no-op cesta) cookbook NEobsahuje.
func TestManifestWithCookbook_Budget(t *testing.T) {
	r := NewCatalog()
	m := r.ManifestWithCookbook()
	if len(m) > 5200 {
		t.Fatalf("ManifestWithCookbook %d B > 5200 B (rozpočet cookbooku)", len(m))
	}
	for _, name := range cookbookTools {
		spec, ok := r.Lookup(name)
		if !ok {
			t.Fatalf("cookbook nástroj %q nie je registrovaný", name)
		}
		if len(spec.Use) != 2 {
			t.Fatalf("%q: Use má %d položiek, čakám presne 2 (use + avoid)", name, len(spec.Use))
		}
		line := toolLine(t, m, name)
		for _, want := range []string{" | use ", " | avoid "} {
			if !strings.Contains(line, want) {
				t.Fatalf("%q riadok nemá cookbook marker %q:\n%s", name, want, line)
			}
		}
	}
	// Enforcement/no-op render cookbook neobsahuje (cookbook je prompt-vrstva).
	if strings.Contains(r.Manifest(), " | use ") {
		t.Fatalf("Manifest() nesie cookbook — enforcement render musí zostať bez neho")
	}
	// note 10866: use riadok s baseline=6h na oboch obs nástrojoch
	// (primitive discoverability; arg baseline ostáva v args kontrakte).
	for _, name := range []string{"loki_query", "prom_query"} {
		if line := toolLine(t, m, name); !strings.Contains(line, "baseline=6h") {
			t.Fatalf("%q cookbook nemá baseline=6h use príklad:\n%s", name, line)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
