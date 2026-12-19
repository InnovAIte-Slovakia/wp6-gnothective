// manager_istriggerdenied_test.go — IsTriggerDenied predicate
// CR-136-2): sentinel errTriggerDenied sa v cmd adaptere prenáša wrapnutý
// (%w) — predicate je jediný verejný spôsob, ako funnel rozozná by-design
// Suppress (F-208) od reálnej chyby triggeru. Whitebox (interný sentinel —
// externe sa exportuje len predicate + behavior cez Manager.Trigger).
package investigate

import (
	"errors"
	"testing"
)

// TestIsTriggerDenied — triedy vstupov: sentinel sam osebe, wrapnutý sentinel
// (reálna prevádzka cez cmd adapter errors.Join/%w), cudzia chyba (false
// positive by znovu zaplavil log ERRO — test chyti), nil.
func TestIsTriggerDenied(t *testing.T) {
	if !IsTriggerDenied(errTriggerDenied) {
		t.Fatal("IsTriggerDenied(errTriggerDenied) = false, expected true")
	}
	wrapped := errors.Join(errors.New("trigger: cluster-abc"), errTriggerDenied)
	if !IsTriggerDenied(wrapped) {
		t.Fatal("IsTriggerDenied(errors.Join(..., errTriggerDenied)) = false, expected true")
	}
	if IsTriggerDenied(errors.New("pgx: connection refused")) {
		t.Fatal("IsTriggerDenied(cudzaja chyba) = true, expected false (false positive)")
	}
	if IsTriggerDenied(nil) {
		t.Fatal("IsTriggerDenied(nil) = true, expected false")
	}
}

// Generated/modified by AI Hermes Agent v0.18.2, used model gti-litellm/glm-5.3
