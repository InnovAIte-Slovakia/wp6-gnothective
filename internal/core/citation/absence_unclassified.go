package citation

// review finding — fail-closed default pre texty „vyzerajúce ako absencia"
// z NEREGISTROVANÝCH rodín nástrojov.
//
// PREČO: kanonické absence tvary (absence_forms.go) sú ALLOW-LIST. Každý
// neregistrovaný tool/klient, ktorý prázdnotu formuluje po svojom, je diera:
// jeho text sa vyhodnotil ako BEŽNÝ OBSAH → PayloadRoleOf vrátil POSITIVE a
// survivor s jediným takýmto dôkazom dosiahol PROVEN (probe P8h: zabbix
// „no data found for host payments-api in the requested window"). #237 liečil
// tri konkrétne litellm hlášky — to je liečenie príznaku, nie triedy.
//
// RIEŠENIE (fail-closed default): text, ktorý nesie negáciu/prázdnotu
// (bounded tabuľka nižšie) a NEMÁ kanonický tvar a NEMÁ merateľný obsah, je
// SLABÁ ABSENCIA (AbsencePartial, reason unclassified_absence_text). Partial
// nikdy nepodloží elimináciu (IsConclusiveAbsenceKind), takže chyba v tomto
// smere je bezpečná (konzervatívny smer), na rozdiel od fail-open PROVEN.
//
// HEURISTIKA JE ÚZKA ZÁMERNE (AK-2, pasca auditu): samotná prítomnosť markeru
// NEDEMUJE. Merateľný obsah (číslica = počet/okno/hodnota) alebo štruktúrovaný
// payload (viac-kľúčový JSON) znamená reálny obsah → zostáva pozitívny dôkaz.
// Kanonické tvary sú vylúčené (majú vlastnú cestu ClassifyAbsence, ktorá nesie
// presnejší reason — žiadny druhý výklad tvaru).
//
// JEDNA TABUĽKA, JEDEN TEST: markery žijú LEN tu; cmd adaptér (counter
// gnothective_absence_unclassified_total{tool}) konzumuje klasifikáciu, nie
// druhý zoznam fráz (rovnaká kultúra ako absence_forms.go po #237).

import (
	"regexp"
	"strings"
)

// absenceUnclassifiedMarkers — bounded tabuľka negácia/prázdnota markerov
// (Zadanie 1: no data, not found, unavailable, no results, empty
// nothing). Poradie je súčasťou kontraktu (test pinuje presnú tabuľku); nový
// marker sa pridáva LEN sem — žiadne druhé zrkadlo v producentoch.
var absenceUnclassifiedMarkers = []string{
	"no data",
	"not found",
	"unavailable",
	"no results",
	"empty",
	"nothing",
}

// absenceMeasurableContent — merateľný obsah textu: číslica (počet záznamov,
// veľkosť okna, hodnota metriky). Prítomnosť číslice vypína fail-closed vetvu
// (AK-2): „no data for host X, 3 problems are open" je reálny obsah, nie
// prázdnota — heuristika nesmie demovať na základe samotného kľúčového slova.
var absenceMeasurableContent = regexp.MustCompile(`[0-9]`)

// IsUnclassifiedAbsenceText — fail-closed predikát pre text z neregistrovanej
// rodiny: negácia/prázdnota bez kanonického tvaru a bez merateľného obsahu.
// Vstup je uložený raw_result (JSON obálka/JSON string/plain text) — extrakcia
// textu je ZDIEĽANÁ s IsAbsenceLike (absenceLikeText), takže tu nevzniká
// druhý výklad uloženého tvaru. Čistá deterministická funkcia: žiadny stav,
// žiadne I/O, rovnaký vstup → rovnaký výstup.
func IsUnclassifiedAbsenceText(raw []byte) bool {
	text, ok := absenceLikeText(string(raw))
	if !ok || text == "" {
		return false
	}
	if isCanonicalAbsenceText(text) {
		// Kanonický tvar má vlastnú, presnejšiu klasifikáciu (ClassifyAbsence).
		return false
	}
	lower := strings.ToLower(text)
	marked := false
	for _, marker := range absenceUnclassifiedMarkers {
		if strings.Contains(lower, marker) {
			marked = true
			break
		}
	}
	if !marked {
		return false
	}
	return !absenceMeasurableContent.MatchString(text)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
