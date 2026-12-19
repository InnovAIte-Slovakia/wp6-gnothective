// Param `?sort=` — platforma zoradenia (S7, requirement
// „?sort=-field, prefix - znamená zostupne").
//
// Prečo whitelist polí (a nie ľubovoľné meno): zoradenie nie je dekorácia —
// mení KĽÚČOVÚ pozíciu, nad ktorou sa stránkuje. Handler, ktorý by pripustil
// ľubovoľné pole, by buď zoradil podľa niečoho, čo neindexuje (tlak na DB),
// alebo by ticho vrátil inú interpretáciu, než klient čakal. Whitelist je
// deklarácia konzumenta: handler povie, čo SKUTOČNE vie zoradiť, a zvyšok je
// validačná chyba.
//
// Neznáme pole = 400 s errors[] hintom, ktorý MENUJE povolené hodnoty
// (konvencia §2.7.2 „agent sa opraví sám bez ľudského zásahu").
// Tichá defaulta by bola klamlivá spokojnosť: klient by dostal zoradenie, o
// ktoré nestál, a nevedel by o tom.
//
// Veľkosť písmen NIE JE tolerovaná (?sort=NAME je neznáme pole): allowed
// množina je kanonická množina mien a friendly prepis by zdvojnásobil počet
// tvarov tej istej hodnoty v kontrakte. Chybu rieši hint, nie tolerantnosť.
package api

import (
	"errors"
	"fmt"
	"strings"
)

// sortDescPrefix — prefix zostupného smerovania.
const sortDescPrefix = "-"

// ErrSortNoFields — handler si nedeklaroval žiadne zoraditeľné pole. Nie je to
// vstup od klienta: je to programová chyba montáže, preto samostatný sentinel
// (nie „unknown field", ktoré by malo hint s prázdnym zoznamom).
var ErrSortNoFields = errors.New("sort: handler declares no sortable fields")

// ErrSortUnknownField — pole mimo whitelistu handlera. Volajúci mapuje na 400
// cez errors.Is a hint skladá z allowed množiny; text chyby sa nepoužíva ako
// porovnávací znak.
var ErrSortUnknownField = errors.New("sort: unknown sort field")

// SortParam — vyžiadané zoradenie. Desc je vlastnosť parametra, nie domény:
// handler sám rozhodne, čo znamená obrátenie (napríklad obrátenú kľúčovú
// komparáciu pri stránkovaní).
type SortParam struct {
	Field string
	Desc  bool
}

// Canonical — kanonický reťazec zoradenia (name / -name). Práve táto podoba
// patrí do odtlačku kurzora: dve rôzne formulácie tej istej interpretácie
// (bez parametra a s explicitnou defaultou) musia dať TEN ISTÝ odtlačok, inak
// by kurzor padal na požiadavkách, ktoré sa nesprávali inak.
func (sp SortParam) Canonical() string {
	if sp.Desc {
		return sortDescPrefix + sp.Field
	}
	return sp.Field
}

// ParseSort — raw → SortParam. Prázdny raw = defaulta = PRVÉ allowed pole,
// VZOSTUPNE (definuje len - prefix, takže prirodzený rastúci kľúč
// je defaulta; zostupná defaulta by bola prekvapenie). Orezanie okolia (bielych
// znakov) je konzistentné s ostatnými parametrami (limit, category, muted).
func ParseSort(raw string, allowed []string) (SortParam, error) {
	if len(allowed) == 0 {
		return SortParam{}, ErrSortNoFields
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return SortParam{Field: allowed[0]}, nil
	}

	field, desc := raw, false
	if strings.HasPrefix(raw, sortDescPrefix) {
		field, desc = strings.TrimSpace(raw[len(sortDescPrefix):]), true
	}
	if field == "" || !sortAllowed(field, allowed) {
		return SortParam{}, fmt.Errorf("%w: %q", ErrSortUnknownField, raw)
	}
	return SortParam{Field: field, Desc: desc}, nil
}

// SortHint — text pre errors[].hint: povolené hodnoty vrátane zostupných
// tvarov. Skladá ho VOLAJÚCI (handler pozná allowed), nie ParseSort — ParseSort
// vie len to, ktoré pole neprešlo, nie aký text má poradiť agentovi.
func SortHint(allowed []string) string {
	out := make([]string, 0, 2*len(allowed))
	for _, f := range allowed {
		out = append(out, f, sortDescPrefix+f)
	}
	return "one of " + strings.Join(out, ", ") + " (prefix - sorts descending)"
}

// sortAllowed — presné porovnanie s kanonickou množinou mien allowed.
func sortAllowed(field string, allowed []string) bool {
	for _, a := range allowed {
		if a == field {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
