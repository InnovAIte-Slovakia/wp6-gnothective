package main

// readyz montáž (requirement S6): readinessAdapter deleguje na
// deps.Registry.Ready (DEP-06) a newReadAPIServer registruje cestu (guest-exempt).
// Test bez DB (parity healthz_wiring_test.go):
//   - nil registry = pripravený (minimal binary guard — závislosti nie sú v binárke),
//   - nasadený stub registry (všetky deps unknown = štart → Ready()==true) →
//     GET /readyz 200 (cesta zaregistrovaná, nie 404 = wiring úspech).

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestReadinessAdapterNilRegistry — minimal binary guard: adaptér s nil
// registrou hlási pripravený (nemá čo kontrolovať, žiadna falošne červená).
func TestReadinessAdapterNilRegistry(t *testing.T) {
	if !(readinessAdapter{reg: nil}).Ready() {
		t.Fatal("readinessAdapter{nil}.Ready() = false; očakávam true (minimal binary = pripravený)")
	}
}

// TestReadyzWiringInReadAPIServer — end-to-end montáž: newReadAPIServer s
// nasadeným stub registry (nil pool, žiadna DB) zaregistruje /readyz a adapter
// deleguje na registry. stub registry má všetky deps v unknown (štart,
// deps.go:274) → Ready()==true → 200. 404 by znamenal nezaregistrovanú cestu
// (wiring defect), 500 panic na nil poole (healthz guard precedent).
func TestReadyzWiringInReadAPIServer(t *testing.T) {
	tgt := newBareTarget(t)
	reg, _ := stubRegistry(t, depsTestConfig(), nil)
	cfg := ct7AppCfg()
	cfg.TriageAvgInvestigationHours = 0.33

	s := serveStage{
		ctx: t.Context(), logger: discardLogger(), appCfg: cfg, pool: nil, tel: tgt.tel,
		stop: func() {},
	}
	srv, code, ok := newReadAPIServer(readServerArgs{
		s: s, cfg: serveDomainConfig(cfg, cfg.Runtime()), metricsHandler: nil,
		rt: cfg.Runtime(), flows: newFlowInventory(cfg), flowAck: nil, depsReg: reg,
	})
	if !ok || code != 0 || srv == nil {
		t.Fatalf("newReadAPIServer(nil pool) = srv %v code %d ok %v, chcem montáž úspech", srv, code, ok)
	}

	front := httptest.NewServer(srv.Handler)
	t.Cleanup(front.Close)

	resp, err := front.Client().Get(front.URL + "/readyz")
	if err != nil {
		t.Fatalf("/readyz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/readyz = %d, chceme 200 (readyz wiring: cesta zaregistrovaná + adapter deleguje na registry = pripravený)", resp.StatusCode)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
