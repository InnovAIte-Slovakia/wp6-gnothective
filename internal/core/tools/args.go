package tools

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Argument kontrakt nástrojov (review finding D1). Dovtedy Manifest inzeroval
// len "args: JSON object" — agent nemal signál, ktoré kľúče nástroj prijíma,
// posielal hádané mená a handler ich ticho ignoroval (false evidence: prázdny
// výsledok vyzeral ako absencia javu). ArgSpec je single source of truth pre
// (a) kompaktný args riadok v Manifest-e, (b) OpenAI-style JSON schému pre
// programové/testové použitie a (c) hard error pri neznámom argumente.
//
// Validácia neznámych argumentov je ZÁMERNE mimo handlerov: handler sa nikdy
// nevolá, takže chyba nemôže skončiť v data_limited_sources (bad request ≠
// unavailable zdroj). Required/enum kontroly ostávajú v handleroch (existujúce
// error texty sú súčasťou kontraktu).

// Typy argumentov (hodnoty v ArgSpec.Type). JSON schéma ich mapuje na
// "integer"/"boolean" (OpenAI function-calling slovník).
const (
	ArgString = "string"
	ArgInt    = "int"
	ArgBool   = "bool"
	ArgObject = "object"
)

// ArgSpec — jeden argument nástroja. Enum/Min/Max/Desc sú voliteľné; Min/Max
// sa renderujú ako rozsah ("int 1..500") a v JSON schéme ako minimum/maximum.
type ArgSpec struct {
	// Name — kľúč argumentu v tool_call args objekte.
	Name string
	// Type — ArgString/ArgInt/ArgBool/ArgObject.
	Type string
	// Required — true = handler vyžaduje hodnotu (required v JSON schéme).
	Required bool
	// Enum — povolené hodnoty (napr. action); prázdne = bez enum.
	Enum []string
	// Desc — voliteľná krátka poznámka (JSON schema description).
	Desc string
	// Min/Max — voliteľný číselný rozsah (0 = nešpecifikovaný).
	Min int
	Max int
}

// ArgNames — deklarované mená argumentov v poradí deklarácie (deterministické
// error texty aj required pole schémy).
func (s Spec) ArgNames() []string {
	names := make([]string, len(s.Args))
	for i, a := range s.Args {
		names[i] = a.Name
	}
	return names
}

// InputSchema — OpenAI function-calling style JSON schéma argumentov nástroja:
// {"type":"object","properties":{...},"required":[...]}. Required sa vynechá,
// keď nástroj žiadny povinný argument nemá. Určené pre testy a programových
// callers; prompt používa kompaktný Manifest render (manifestArgs).
func (s Spec) InputSchema() map[string]any {
	props := make(map[string]any, len(s.Args))
	required := make([]string, 0, len(s.Args))
	for _, a := range s.Args {
		p := map[string]any{"type": jsonSchemaType(a.Type)}
		if len(a.Enum) > 0 {
			p["enum"] = a.Enum
		}
		if a.Desc != "" {
			p["description"] = a.Desc
		}
		if a.Max > 0 {
			p["minimum"] = a.Min
			p["maximum"] = a.Max
		}
		props[a.Name] = p
		if a.Required {
			required = append(required, a.Name)
		}
	}
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// jsonSchemaType — ArgSpec.Type → JSON Schema typ ("int" → "integer",
// "bool" → "boolean"); neznámy typ sa vráti nezmenený (viditeľný v testoch).
func jsonSchemaType(t string) string {
	switch t {
	case ArgInt:
		return "integer"
	case ArgBool:
		return "boolean"
	default:
		return t
	}
}

// manifestArgs — kompaktný token-lean args text Manifest riadku (E7 precedens):
// "query(string,req), limit(int 1..500)", enum ako "action(enum: a|b)", žiadne
// argumenty ako "none".
func (s Spec) manifestArgs() string {
	if len(s.Args) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(s.Args))
	for _, a := range s.Args {
		parts = append(parts, a.Name+"("+a.manifestType()+")")
	}
	return strings.Join(parts, ", ")
}

// manifestType — vnútro zátvorky jedného argumentu: type, prípadne
// "enum: a|b", ",req" pri povinnom a rozsah/desc na konci.
func (a ArgSpec) manifestType() string {
	t := a.Type
	if len(a.Enum) > 0 {
		t = "enum: " + strings.Join(a.Enum, "|")
	}
	if a.Required {
		t += ",req"
	}
	if a.Max > 0 {
		t += " " + strconv.Itoa(a.Min) + ".." + strconv.Itoa(a.Max)
	}
	if a.Desc != "" {
		t += " " + a.Desc
	}
	return t
}

// ValidateArgs — hard error pre argument, ktorý nástroj nepozná (D1).
// Neznáme kľúče sa triedia (deterministický text) a error menuje nástroj aj
// podporované argumenty. Prázdny/nil args (alebo žiadny neznámy kľúč) → nil.
// Required/enum validácia zostáva v handleroch (existujúce error texty).
func ValidateArgs(s Spec, args map[string]any) error {
	if len(args) == 0 {
		return nil
	}
	declared := make(map[string]struct{}, len(s.Args))
	for _, a := range s.Args {
		declared[a.Name] = struct{}{}
	}
	unknown := make([]string, 0, len(args))
	for k := range args {
		if _, ok := declared[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("unknown argument %q for %s; supported: %s",
		unknown[0], s.Name, supportedArgList(s))
}

// supportedArgList — čitateľný zoznam podporovaných argumentov pre error text;
// nástroj bez argumentov → "none".
func supportedArgList(s Spec) string {
	if len(s.Args) == 0 {
		return "none"
	}
	return strings.Join(s.ArgNames(), ", ")
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
