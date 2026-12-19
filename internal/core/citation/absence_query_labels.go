package citation

// E5 (review finding addendum, 2026-11-06): selector-scoped label help pri
// prázdnom loki_query výsledku.
//
// PREČO: prázdny výsledok pri preklopenom selektore (label hodnota neexistuje
// — typicky preklep v hodnote) je najčastejší falošný „dôkaz absencie":
// agent nemá ako zistiť, aké hodnoty label v klastri reálne má, takže nulový
// výsledok vyzerá ako mŕtvy stream a končí ako conclusive/partial bez
// možnosti prepisu. Producent prázdneho výsledku preto dostane z query
// VLASTNÉ label kľúče selectora a do citovateľnej prázdnej formy pripojí ich
// existujúce hodnoty (`label help:` blok — rovnaký kontrakt ako #205 P-1).
//
// Tento súbor vlastní LEN parsovanie kľúčov zo selectora — žiadne I/O a žiadny
// druhý register absence tvarov (tvary ostávajú v absence_forms.go; formát
// TAIL bloku v cmd producente). Parser zdieľa rovnaký tvar matcheru ako
// absenceLabelValues (absence_context.go) — kľúč + operátor + hodnota
// v úvodzovkách —, ale zbiera KĽÚČE pre všetky operátory (`=`, `=~`, `!=`,
// `!~`) a aj pre prázdnu/divokú hodnotu: práve pri neexistujúcej hodnote je
// lookup existujúcich hodnôt užitočný.

import (
	"regexp"
	"sort"
	"strings"
)

// absenceSelectorBlock — `{...}` blok LogQL selectora (bez vnorených
// zátvoriek; metric-query wrapper okolo selectora sa ignoruje, line filtre
// (`|= "text"`) sú mimo blokov).
var absenceSelectorBlock = regexp.MustCompile(`\{([^{}]*)\}`)

// absenceSelectorLabelKey — label matcher vnútri selectora: kľúč + operátor
// (`=`, `=~`, `!=`, `!~`) + hodnota v úvodzovkách (aj prázdna). Skupiny:
// m[1] = kľúč, m[2] = operátor, m[3] = hodnota. Parser kľúčov (m[1]) aj
// AbsenceQuerySelectors ostávajú bez zmeny správania.
var absenceSelectorLabelKey = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*(=~|!~|!=|=)\s*"([^"]*)"`)

// AbsenceQueryLabelKeys — deterministický zoznam label kľúčov z VŠETKÝCH
// `{...}` selector blokov query (lowercase, bez duplikátov): najprv prioritné
// labely v poradí absenceAnchorPriorityLabels (rovnaké poradie ako kotvy —
// najšpecifickejší prvý), zvyšok abecedne. Query bez selector bloku alebo bez
// matcherov → nil (volajúci padá na pôvodný cluster-wide help; žiadna zmena
// správania pre dopyty bez labelov).
func AbsenceQueryLabelKeys(query string) []string {
	seen := make(map[string]struct{})
	for _, block := range absenceSelectorBlock.FindAllStringSubmatch(query, -1) {
		for _, m := range absenceSelectorLabelKey.FindAllStringSubmatch(block[1], -1) {
			if key := strings.ToLower(strings.TrimSpace(m[1])); key != "" {
				seen[key] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	used := make(map[string]struct{}, len(seen))
	for _, key := range absenceAnchorPriorityLabels {
		if _, ok := seen[key]; ok {
			out = append(out, key)
			used[key] = struct{}{}
		}
	}
	rest := make([]string, 0, len(seen))
	for key := range seen {
		if _, ok := used[key]; !ok {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// AbsenceQuerySelectors — deterministický zoznam `{...}` selector blokov s
// aspoň jedným label matcherom (poradie výskytu, bez duplikátov). Slúži ako
// `match[]` výraz pre scoped discovery label hodnôt (D1/D2: Loki aj
// Prom label-values API) — ŽIADNY druhý parser, ten istý regexp ako
// AbsenceQueryLabelKeys. Blok bez matchera (napr. `{.x}` z line_format
// templatu) sa preskakuje, aby sa do match[] nedostal nevalidný selektor.
func AbsenceQuerySelectors(query string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, block := range absenceSelectorBlock.FindAllStringSubmatch(query, -1) {
		if !absenceSelectorLabelKey.MatchString(block[1]) {
			continue
		}
		sel := "{" + strings.TrimSpace(block[1]) + "}"
		if _, dup := seen[sel]; dup {
			continue
		}
		seen[sel] = struct{}{}
		out = append(out, sel)
	}
	return out
}

// AbsenceQueryLabelValues — PRVÁ POZITÍVNA hodnota per label kľúč zo všetkých
// `{...}` selector blokov query (rovnaký regexp ako AbsenceQueryLabelKeys —
// žiadny druhý parser; D4: deterministická klasifikácia cause
// bad_label_value/no_label_match porovnáva hodnotu z query s objavenými
// hodnotami). Negované matchery (`!=`, `!~`) a prázdne hodnoty sa preskakujú —
// negácia nemá pozitívnu hodnotu na porovnanie. Query bez pozitívnych
// matcherov → prázdna mapa (nie nil, volajúci tak nemusí nil-checkovať).
func AbsenceQueryLabelValues(query string) map[string]string {
	out := make(map[string]string)
	for _, block := range absenceSelectorBlock.FindAllStringSubmatch(query, -1) {
		for _, m := range absenceSelectorLabelKey.FindAllStringSubmatch(block[1], -1) {
			key := strings.ToLower(strings.TrimSpace(m[1]))
			if key == "" || m[3] == "" || m[2] == "!=" || m[2] == "!~" {
				continue
			}
			if _, seen := out[key]; !seen {
				out[key] = m[3]
			}
		}
	}
	return out
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
