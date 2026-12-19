package domain

import (
	"errors"
	"testing"
	"time"
)

// ValidateMuteRule — validácia mute pravidla pred zápisom (requirement
// decision record D2). Test viaže AK-1 (422 pri TTL > 168 h), AK-3 (permanent len
// admin) a AK-4 (window ordering) z priamo na normatívne konštanty.
//
// pitfall note: normatívna horná hranica je MaxMuteTTLHours = 168 (nie env
// default 24) — horná hranica je inkluzívna (168 platí, 169 už nie).

func strptr(s string) *string { return &s }

func TestValidateMuteRule_TTLTooLong(t *testing.T) {
	// AK-1: ttl_hours nad normatívny strop 168 → ErrMuteTTLTooLong (422).
	err := ValidateMuteRule(MuteRule{TTLHours: 169}, false)
	if !errors.Is(err, ErrMuteTTLTooLong) {
		t.Fatalf("ttl 169 = %v, očakávam ErrMuteTTLTooLong", err)
	}
	err = ValidateMuteRule(MuteRule{TTLHours: 1000}, false)
	if !errors.Is(err, ErrMuteTTLTooLong) {
		t.Fatalf("ttl 1000 = %v, očakávam ErrMuteTTLTooLong", err)
	}
}

func TestValidateMuteRule_TTLBoundary(t *testing.T) {
	// Horná hranica inkluzívna: 168 platí, 169 nie (per pitfall note).
	if err := ValidateMuteRule(MuteRule{TTLHours: MaxMuteTTLHours}, false); err != nil {
		t.Errorf("ttl presne na strop %d = %v, očakávam OK (horná hranica inkluzívna)", MaxMuteTTLHours, err)
	}
	// Spodná hranica inkluzívna: 1 platí, 0 nie.
	if err := ValidateMuteRule(MuteRule{TTLHours: MinMuteTTLHours}, false); err != nil {
		t.Errorf("ttl %d = %v, očakávam OK (spodná hranica inkluzívna)", MinMuteTTLHours, err)
	}
	if err := ValidateMuteRule(MuteRule{TTLHours: 0}, false); err == nil {
		t.Error("ttl 0 musí byť chyba (pod spodnú hranicu)")
	}
	if err := ValidateMuteRule(MuteRule{TTLHours: -5}, false); err == nil {
		t.Error("záporné ttl musí byť chyba")
	}
}

func TestValidateMuteRule_DefaultTTLIsValid(t *testing.T) {
	// Default 24 h (DefaultMuteTTLHours) rieši API vrstva, ale sem pravidlo
	// prichádza s konkrétnou hodnotou — overíme, že defaulta prejde validáciou.
	if err := ValidateMuteRule(MuteRule{TTLHours: DefaultMuteTTLHours}, false); err != nil {
		t.Errorf("default TTL %d = %v, očakávam OK", DefaultMuteTTLHours, err)
	}
}

func TestValidateMuteRule_PermanentGate(t *testing.T) {
	// AK-3: permanent od ne-admina → ErrMutePermanentNotAllowed (403).
	err := ValidateMuteRule(MuteRule{TTLHours: DefaultMuteTTLHours, Permanent: true}, false)
	if !errors.Is(err, ErrMutePermanentNotAllowed) {
		t.Fatalf("permanent ne-admin = %v, očakávam ErrMutePermanentNotAllowed", err)
	}
	// Admin permanent prejde (permanent TTL ignoruje — platí do DELETE);
	// TTL zostáva v norme (1..168), permanent gate sa neuplatní.
	if err := ValidateMuteRule(MuteRule{TTLHours: DefaultMuteTTLHours, Permanent: true}, true); err != nil {
		t.Errorf("permanent admin = %v, očakávam OK", err)
	}
	// Dočasný mute od ne-admina prejde.
	if err := ValidateMuteRule(MuteRule{TTLHours: 48}, false); err != nil {
		t.Errorf("dočasný mute ne-admin = %v, očakávam OK", err)
	}
}

func TestValidateMuteRule_WindowOrdering(t *testing.T) {
	start := time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC)

	// ends_at > starts_at → OK (D3: kladný interval).
	ok := MuteRule{TTLHours: DefaultMuteTTLHours, StartsAt: &start, EndsAt: &end}
	if err := ValidateMuteRule(ok, false); err != nil {
		t.Errorf("ends_at > starts_at = %v, očakávam OK", err)
	}
	// ends_at == starts_at → chyba.
	same := MuteRule{TTLHours: DefaultMuteTTLHours, StartsAt: &start, EndsAt: &start}
	if err := ValidateMuteRule(same, false); err == nil {
		t.Error("ends_at == starts_at musí byť chyba (nulový interval)")
	}
	// ends_at < starts_at → chyba.
	reversed := MuteRule{TTLHours: DefaultMuteTTLHours, StartsAt: &end, EndsAt: &start}
	if err := ValidateMuteRule(reversed, false); err == nil {
		t.Error("ends_at < starts_at musí byť chyba")
	}
	// Jedna hranica nulová → okno otvorené, nie chyba.
	half := MuteRule{TTLHours: DefaultMuteTTLHours, StartsAt: &start}
	if err := ValidateMuteRule(half, false); err != nil {
		t.Errorf("len starts_at = %v, očakávam OK (otvorená horná hranica)", err)
	}
}

func TestValidateMuteRule_WildcardDimsValid(t *testing.T) {
	// Všetky match dimenzie nil = wildcard; prázdne pravidlo (wildcard, 24 h)
	// je platné.
	if err := ValidateMuteRule(MuteRule{TTLHours: DefaultMuteTTLHours}, false); err != nil {
		t.Errorf("wildcard pravidlo = %v, očakávam OK", err)
	}
	// Konkrétne dimenzie (service/flow/severity) nemenia validitu TTL.
	r := MuteRule{
		Service:  strptr("prometheus"),
		Flow:     strptr("node_health"),
		Severity: strptr(string(SeverityHigh)),
		TTLHours: 72,
	}
	if err := ValidateMuteRule(r, false); err != nil {
		t.Errorf("dimenzionované pravidlo = %v, očakávam OK", err)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
