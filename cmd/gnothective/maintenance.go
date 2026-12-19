// Maintenance gate (requirement frozen-spec S6, scope item 8, D5).
// JEDINÝ účel: thread-safe prepínač „maintenance pauza", ktorú čítajú per-
// iteration body workerov (ingest LoadSource, funnel recompute, investigate
// trigger) a ktorú prepína admin POST /api/v1/admin/maintenance. Nie je to
// nová store tabuľka ani perzistencia (D5: pauza je stav v pamäti, po reštarte
// sa resetuje na false — zámerne, aby reštart nezanechal systém uviaznutý v
// pauze). Rovnaký vzor ako slotBusyProvider/outboxDepthProvider (atomic
// čítaný stav, producent v workeri).
package main

import "sync"

// maintenanceGate — thread-safe maintenance pauza (D5). Enabled() čítajú workeri
// v hot path (RLock, bez blokovania), Set() prepína admin seam (Lock). Stav nie
// je perzistentný: po reštarte procesu je false (frozen-spec D5 — reštart
// nezanecháva uviaznutú pauzu, „po reštarte nabehne nanovo").
type maintenanceGate struct {
	mu      sync.RWMutex
	enabled bool
}

// newMaintenanceGate — začiatočný stav = false (žiadna pauza, bežný chod).
func newMaintenanceGate() *maintenanceGate { return &maintenanceGate{} }

// Enabled — true keď je maintenance pauza aktívna (ingest + agenti zastavení).
// Čítané z per-iteration bodov workerov, preto RLock (hot path, bez blokovania).
func (g *maintenanceGate) Enabled() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.enabled
}

// Set — prepni maintenance pauzu. Volané admin seamom (SetMaintenance).
func (g *maintenanceGate) Set(enabled bool) {
	g.mu.Lock()
	g.enabled = enabled
	g.mu.Unlock()
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
