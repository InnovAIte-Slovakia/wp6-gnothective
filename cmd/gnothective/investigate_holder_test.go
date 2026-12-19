package main

// CT-1 follow-up — investigateHolder nosič test (investigate.go).
// Post-!44 cmd wiring: set/manager/investigations boli pod -short 0 %. Test-only
// doplnenie bez zásahu do produkcie (AC3): mutex-guardovaný nosič Manager +
// Investigations portu (single-writer set, nil keď worker/env nenabehne).

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// TestInvestigateHolder — pred set() je Manager aj Investigations nil (worker
// nenabehol / env vypnutý); po set() vracia tá isté inštancie (single-writer,
// mutex-guardované čítanie).
func TestInvestigateHolder(t *testing.T) {
	h := newInvestigateHolder()
	if h.manager() != nil {
		t.Error("manager() musí byť nil pred set (worker nenabehol)")
	}
	if h.investigations() != nil {
		t.Error("investigations() musí byť nil pred set")
	}

	mgr := &investigate.Manager{}
	var invs investigate.Investigations // nil port
	h.set(mgr, invs)

	if h.manager() != mgr {
		t.Error("manager() po set vracia inštantiu než bola nastavená")
	}
	if h.investigations() != invs {
		t.Error("investigations() po set vracia inštantiu než bola nastavená")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
