//go:build openapi

// validate_test.go — AK2: validátor MUSÍ odmietnuť poškodenú fixture
// a MUSÍ pustiť platnú (inak by brána bola falošne zelená, pitfall note).
package openapivalidate

import (
	"strings"
	"testing"
)

// TestValidateSpecValidFixture — kladná vetva AK2. Bez nej by "chyba"
// mohla byť len nekorektný validátor, ktorý zahodí všetko.
func TestValidateSpecValidFixture(t *testing.T) {
	if err := validateSpec(t.Context(), []byte(fixtureValid)); err != nil {
		t.Fatalf("platna 3.1 fixtura musi projst, nedostala sa: %v", err)
	}
}

// TestValidateSpecBrokenFixture — záporná vetva AK2, vrstva loaderu
// (dangling $ref). Chyba musí o sebe niečo povedať (detail v trace je to,
// čo z červeného jobu robí diagnostiku).
func TestValidateSpecBrokenFixture(t *testing.T) {
	err := validateSpec(t.Context(), []byte(fixtureBrokenRef))
	if err == nil {
		t.Fatal("poskodena fixtura (dangling $ref) presla — AK2 splneny NIE je")
	}
	if !strings.Contains(err.Error(), "OpenAPI") {
		t.Fatalf("chyba bez vecneho detailu: %q", err.Error())
	}
	t.Logf("validator spravne odmietol fixturu: %v", err)
}

// TestValidateSpecBrokenContract — záporná vetva AK2, vrstva VALIDÁTORA.
// Dokument sa načíta, takže zlyhanie musí pochádzať z doc.Validate;
// error musí niesť prefix validačnej vetvy, inak by test klamal o tom,
// ktorá vrstva bránu spustila.
func TestValidateSpecBrokenContract(t *testing.T) {
	err := validateSpec(t.Context(), []byte(fixtureBrokenDuplicateOpID))
	if err == nil {
		t.Fatal("duplicitne operationId preslo — doc.Validate nebezi alebo nechyta kontrakt")
	}
	if !strings.HasPrefix(err.Error(), "validácia OpenAPI dokumentu zlyhala:") {
		t.Fatalf("ocakavam chybu z validacnej vetvy, dostala sa: %q", err.Error())
	}
	t.Logf("validacna vrstva spravne odmietla kontrakt: %v", err)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
