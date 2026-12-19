//go:build openapi

// validate.go — validácia OpenAPI dokumentu pre CI bránu requirement-prep.
//
// Dva stavy, dve hlášky (to je celý dôvod, prečo je brána v dvoch vrstvách):
//   - dokument NEEXISTUJE (404 na /openapi.json) → sentinel z gate.go, AK3,
//   - dokument EXISTUJE ale JE POŠKODENÝ → chyba od validátora s detailom, AK2.
//
// Zmes sa nedá zastrieť: sonda (gate.go) nevolá validátor pri ne-200, takže
// AK3 hláška ostáva čitateľná aj keď je binary bez OpenAPI route kompletná.
//
// Validátor = kin-openapi, verzia pinned v go.mod (D4 — žiadne @latest).
// Research-report.md R3 overil priamo v zdroji pinned verzie, že OpenAPI 3.1
// je plne podporovaná (JSON Schema 2020-12, 3.1-špecifické chybové typy),
// teda AK2 testuje skutočnú 3.1 validáciu a nie len 3.0.
//
// EnableMultiError = plný report chýb pri poškodenej fixture (AK2 chce vidieť
// všetky defekty naraz, nie len prvý zástavku).
package openapivalidate

import (
	"context"
	"fmt"

	"github.com/getkin/kin-openapi/openapi3"
)

// validateSpec — load + validácia jedného dokumentu z bežca.
// Dvojtriedna chyba podľa miesta zlyhania (load verzus validácia), aby
// trace jobu rozlíšil nečitateľný dokument od neplatného kontraktu.
func validateSpec(ctx context.Context, data []byte) error {
	loader := openapi3.NewLoader()

	doc, err := loader.LoadFromData(data)
	if err != nil {
		return fmt.Errorf("load OpenAPI dokumentu zlyhal: %w", err)
	}

	if err := doc.Validate(ctx, openapi3.EnableMultiError()); err != nil {
		return fmt.Errorf("validácia OpenAPI dokumentu zlyhala: %w", err)
	}

	return nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
