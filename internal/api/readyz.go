// Readyz F-803/DEP-06 surface (requirement, §2.10/§2.7.1 vrstva 0
// F-803, Q-202, DEP-06) — readiness gate na GET /readyz.
//
// Vrstvenie (§4.5): api NESMIE importovať core/deps ani store — deklaruje
// ÚZKY čítací seam api.ReadinessProvider a implementáciu nasadí kompozičný
// koreň cmd/gnothective adaptérom nad deps.Registry (rovnaký režim ako
// HealthStatusProvider v health.go a Read seams v readapi.go).
//
// SEMANTIKA READINESS (nemenná, F-803/DEP-06): /readyz je KUBE READINESS gate —
// padá LEN pri DB down (jediná fatal kritickosť, Q-202: Loki/JWKS
// nedosažiteľnosť readiness NEpadá, degradácia sa reportuje). Sonda odpovedá
// ROZHODNUTÍM (200/503), nie forenznou stopou (parity health.go:33-35): K8s
// odoberie pod z endpoints (NIE restart; pod sa vráti po DB heal, DEP-06).
//
// NIL SEAM = pripravenosť sa nedá určiť → 503 (žiadna falošne zelená; precedent
// CHANGELOG:138 + nil-seam parity so /healthz, kde nil = starý tvar).
package api

import (
	"net/http"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// ReadinessProvider — čítací seam F-803 pre /readyz. Implementáciu nasadí cmd
// (deps.Registry.Ready). Nil = seam nenasadený → handler 503 (honest).
type ReadinessProvider interface {
	// Ready — readiness rozhodnutie (DEP-06): false LEN pri fatal-down (DB),
	// true inak (unknown/degradácia = pripravený, Q-202). Chyba čítania sa
	// NEvracia ako boolean-fail: neoverenú závislosť rieši sám provider, tento
	// seam ju nevidí (parity HealthStatusProvider, health.go:55).
	Ready() bool
}

// WithReadinessProvider — nasadi F-803 readiness gate na GET /readyz (requirement
// Bez nasadenia ostáva odpoveď 503 (pripravenosť sa nedá určiť —
// žiadna falošne zelená, nil-seam parity health.go:65 + CHANGELOG:138).
func WithReadinessProvider(p ReadinessProvider) ServerOption {
	return func(s *Server) { s.readyz = p }
}

// handleReadyz — kube readiness sonda (F-803/DEP-06: gate zlyhá LEN pri DB down;
// Q-202). Telá na 200 nesie ten istý F-803 agregát ako /healthz (deps +
// outbox, operátorská viditeľnosť) — zdieľa health seam ak je nasadený; na 503
// pole `blocking` explicitne označuje DB ako gate-blokujúcu závislosť (only-DB
// semantika odvodená z Ready()=false). HTTP kód je rozhodnutie: 200 = gate
// otvorený (K8s zaradí pod do endpoints), 503 = gate zatvorený (K8s pod odoberie).
func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	// Nil seam = pripravenosť sa nedá určiť → 503, žiadna falošne zelená.
	if s.readyz == nil {
		writeJSON(w, http.StatusServiceUnavailable, readyzResponse{
			healthResponse: healthResponse{Status: "not-ready", Service: domain.ServiceName},
			Blocking:       "unknown",
		})
		return
	}
	// F-803 agregát do tela (deps + outbox) pre operátorskú viditeľnosť; zdieľame
	// health seam (ten istý deps.Registry zdroj), inak prázdny agregát (starý tvar).
	base := healthResponse{Status: "ready", Service: domain.ServiceName}
	if s.health != nil {
		base = healthResponseFrom(s.health.HealthStatus())
		base.Status = "ready" // healthResponseFrom nastavuje „ok"; pre readyz prepíšeme
	}
	if s.readyz.Ready() {
		// Pripravený: gate otvorený, K8s zaradí pod do endpoints (200).
		writeJSON(w, http.StatusOK, readyzResponse{healthResponse: base})
		return
	}
	// Ready=false = DB down (jediná fatal-down závislosť, DEP-06/
	// Q-202): gate padá → K8s odoberie pod z endpoints (NIE restart; pod sa
	// vráti po DB heal). `blocking` = „db" (only-DB semantika).
	base.Status = "not-ready"
	writeJSON(w, http.StatusServiceUnavailable, readyzResponse{
		healthResponse: base,
		Blocking:       "db",
	})
}

// readyzResponse — telo /readyz. Na 200 nesie ten istý F-803 agregát ako /healthz
// (deps + outbox, vložené z healthResponse); na 503 navyše `blocking` označuje
// gate-blokujúcu závislosť (only-DB semantika: „db", pri nil seame „unknown").
// Vložené polia sú `omitempty`/pointery — držia starý tvar ako healthz.
type readyzResponse struct {
	healthResponse
	// Blocking — závislosť blokujúca pripravenosť (503); „db" pri DB down,
	// „unknown" pri nenasadenom seame. Prázdne = pripravený (200).
	Blocking string `json:"blocking,omitempty"`
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
