package citation

// review finding — fail-closed default pre NEREGISTROVANÉ rodiny nástrojov.
//
// PREČO: IsAbsenceLike/IsCitableEmpty rozpoznávajú prázdnotu ako ALLOW-LIST
// textových tvarov. Prázdnotový text, ktorý používa nekanonickú formuláciu
// (probe P8h: {tool: "zabbix_problems", raw: "no data found for host
// payments-api in the requested window"}), preto prešiel ako BEŽNÝ OBSAH:
// PayloadRoleOf vrátil POSITIVE, survivor s jediným takýmto dôkazom dosiahol
// PROVEN (fail-open). Tieto testy pinujú opačný smer: negácia/prázdnota BEZ
// kanonického tvaru a BEZ merateľného obsahu → slabá absencia (partial), ktorá
// nikdy nepodloží elimináciu ani PROVEN.
//
// AK-2 kontrola prestrelu: reálny obsah z tej istej rodiny (aj s negáciou, ak
// nesie merateľný obsah = číslo) MUSÍ zostať pozitívnym dôkazom.

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// er60ProbeText — presný text z (probe P8h).
const er60ProbeText = "no data found for host payments-api in the requested window"

// er60ReasonUnclassified — stabilný reason marker (verejný kontrakt
// report.absence_kinds[].reason); literál zámerne v teste, aby RED beh
// zlyhal behaviorálne, nie na chýbajúcej konštante.
const er60ReasonUnclassified = "unclassified_absence_text"

// er60UnclassifiedShapes — všetky tri uložiteľné textové podoby skutočného
// uloženého raw_result (plain string / JSON string / single-key obálka bez
// flagu empty) nesú ten istý verdict.
func er60UnclassifiedShapes(text string) map[string][]byte {
	return map[string][]byte{
		"plain text":        []byte(text),
		"JSON string":       []byte(jsonQuote(text)),
		"single-key obálka": []byte(`{"text":` + jsonQuote(text) + `}`),
	}
}

// TestPayloadRoleOfUnclassifiedAbsenceFailClosed — AK-1: neregistrovaná
// rodina + prázdnotový text bez kanonického tvaru a bez merateľného obsahu →
// slabá absencia (partial) s reason markerom; NIKDY pozitívny dôkaz a NIKDY
// konkluzívna trieda (partial nepodloží elimináciu).
func TestPayloadRoleOfUnclassifiedAbsenceFailClosed(t *testing.T) {
	texts := map[string]string{
		"probe P8h":        er60ProbeText,
		"no data":          "no data for host payments-api",
		"not found":        "host payments-api not found in inventory",
		"unavailable":      "zabbix api unavailable",
		"no results":       "no results in the requested window",
		"empty":            "result body is empty",
		"nothing":          "nothing was returned by the endpoint",
		"uppercase marker": "No Data found for host payments-api",
	}
	for name, text := range texts {
		for shape, raw := range er60UnclassifiedShapes(text) {
			role, kind, reason := PayloadRoleOf(raw, "zabbix_problems", "problem.get host payments-api", nil, "")
			if role != agentloop.RoleAbsenceWeak {
				t.Errorf("%s/%s: role=%q, čakám %q (fail-closed default)", name, shape, role, agentloop.RoleAbsenceWeak)
			}
			if kind != AbsencePartial {
				t.Errorf("%s/%s: kind=%q, čakám %q", name, shape, kind, AbsencePartial)
			}
			if reason != er60ReasonUnclassified {
				t.Errorf("%s/%s: reason=%q, čakám %q", name, shape, reason, er60ReasonUnclassified)
			}
			if IsConclusiveAbsenceKind(kind) {
				t.Errorf("%s/%s: kind=%q je konkluzívna — partial nikdy nepodloží elimináciu", name, shape, kind)
			}
		}
	}
}

// TestPayloadRoleOfUnclassifiedAbsenceKeepsMeasurableContentPositive — AK-2:
// kontrola prestrelu. Merateľný obsah (číslo) alebo štruktúrovaný payload
// ostáva pozitívnym dôkazom — heuristika NIE je „keyword presence".
func TestPayloadRoleOfUnclassifiedAbsenceKeepsMeasurableContentPositive(t *testing.T) {
	positives := map[string][]byte{
		"reálny obsah tej istej rodiny": []byte("host payments-api reports 3 open problems"),
		"obálka s reálnym obsahom":      []byte(`{"text":"host payments-api reports 3 open problems"}`),
		"negácia + merateľný obsah":     []byte("no data for host payments-api, 3 problems are open"),
		"not found + číslo":             []byte("host payments-api not found in 12 retries"),
		"štruktúrovaný JSON":            []byte(`{"host":"payments-api","problems":3}`),
		"bez markeru":                   []byte("problem.get returned two triggers for host payments-api"),
	}
	for name, raw := range positives {
		role, kind, reason := PayloadRoleOf(raw, "zabbix_problems", "problem.get host payments-api", nil, "")
		if role != agentloop.RolePositive {
			t.Errorf("%s: role=%q, čakám %q (žiadne demovanie reálneho obsahu)", name, role, agentloop.RolePositive)
		}
		if kind != AbsenceNone || reason != "" {
			t.Errorf("%s: kind=%q reason=%q, čakám prázdne (nie je absencia)", name, kind, reason)
		}
	}
}

// TestPayloadRoleOfCanonicalAbsenceUnchanged — kanonický absence text (bez
// flagu) NESMIE získať nový reason: ide starou cestou ClassifyAbsence (tu bez
// kontextu → partial + vlastný reason klasifikátora). Fail-closed vetva sa ho
// nesmie dotknúť (žiadny druhý výklad tvaru).
func TestPayloadRoleOfCanonicalAbsenceUnchanged(t *testing.T) {
	raw := []byte(`{"text":"0 entries for {app=\"payments-api\"} in from 1h"}`)
	role, kind, reason := PayloadRoleOf(raw, "loki_query", `{app="payments-api"}`, nil, "")
	if role != agentloop.RoleAbsenceWeak {
		t.Fatalf("role=%q, čakám %q (kanonická cesta)", role, agentloop.RoleAbsenceWeak)
	}
	if kind != AbsencePartial {
		t.Fatalf("kind=%q, čakám %q", kind, AbsencePartial)
	}
	if reason == er60ReasonUnclassified {
		t.Fatalf("reason=%q — kanonický tvar nesmie dostať unclassified marker (vlastná cesta ClassifyAbsence)", reason)
	}
}

// TestAbsenceUnclassifiedMarkerTable — jediná tabuľka markerov (žiadne druhé
// zrkadlo v cmd adaptéri): presne 6 bounded markerov, každý samostatne
// spôsobí fail-closed klasifikáciu.
func TestAbsenceUnclassifiedMarkerTable(t *testing.T) {
	want := []string{"no data", "not found", "unavailable", "no results", "empty", "nothing"}
	if len(absenceUnclassifiedMarkers) != len(want) {
		t.Fatalf("markerov=%d, čakám %d (bounded tabuľka)", len(absenceUnclassifiedMarkers), len(want))
	}
	for i, marker := range want {
		if absenceUnclassifiedMarkers[i] != marker {
			t.Fatalf("marker[%d]=%q, čakám %q", i, absenceUnclassifiedMarkers[i], marker)
		}
		role, _, reason := PayloadRoleOf([]byte("probe: "+marker+" for host api"), "unknown_tool", "q", nil, "")
		if role != agentloop.RoleAbsenceWeak || reason != er60ReasonUnclassified {
			t.Errorf("marker %q: role=%q reason=%q, čakám fail-closed klasifikáciu", marker, role, reason)
		}
	}
}

// TestIsUnclassifiedAbsenceTextDeterminism — pure funkcia: 100× rovnaký vstup
// → rovnaký výstup (žiadny stav, žiadne I/O).
func TestIsUnclassifiedAbsenceTextDeterminism(t *testing.T) {
	raw := []byte(er60ProbeText)
	first := IsUnclassifiedAbsenceText(raw)
	if !first {
		t.Fatal("probe P8h: IsUnclassifiedAbsenceText=false, čakám true")
	}
	for range 100 {
		if got := IsUnclassifiedAbsenceText(raw); got != first {
			t.Fatalf("determinizmus porušený: %v != %v", got, first)
		}
	}
	if IsUnclassifiedAbsenceText([]byte("")) {
		t.Fatal("prázdny text nesmie byť unclassified absence (empty stamp má vlastnú vetvu)")
	}
}

// TestAbsenceReasonUnclassifiedConstant — verejný kontrakt report.absence_kinds
// [].reason: konštanta musí mať presne marker z (cmd adaptér podľa
// neho počíta counter gnothective_absence_unclassified_total{tool}).
func TestAbsenceReasonUnclassifiedConstant(t *testing.T) {
	if AbsenceReasonUnclassifiedAbsenceText != er60ReasonUnclassified {
		t.Fatalf("AbsenceReasonUnclassifiedAbsenceText=%q, čakám %q", AbsenceReasonUnclassifiedAbsenceText, er60ReasonUnclassified)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
