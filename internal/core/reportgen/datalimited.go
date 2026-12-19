// review finding — data_limited politika + prahy patria do reportgen.
//
// PREČO: prahy (≥7 zlyhaných tool callov, >40 % prázdnych výsledkov) a poradie
// štyroch legov sú rozhodnutie o význame reportu, nie adaptérska drobnosť.
// Kým žili v cmd/gnothective, core ich netestoval — každá zmena prahu alebo
// poradia (attempt dedup precedencia, monotónny OR flagu) sa dala pokaziť bez
// jediného červeného core testu. Funkcie sú čisté: adaptér dodá dáta
// (tool errory, empty rate, markdown, slovník), core rozhodne.
package reportgen

import (
	"math"
	"regexp"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// AK-1 literály (jedno miesto): 7 zlyhaných tool callov alebo > 40 %
// prázdnych reálnych výsledkov = beh mal obmedzené dáta. Hodnoty sú zhodné
// s (nález 1) — nemeniť bez arbitráže. Hranice sú zámerne
// asymetrické: tool errory >= MinToolErrors (7 je už obmedzený beh),
// empty rate STRICT > EmptyRateThreshold (presne 0.40 ešte neflaguje).
const (
	// MinToolErrors — inkluzívny prah zlyhaných tool callov.
	MinToolErrors = 7
	// EmptyRateThreshold — exkluzívny prah podielu prázdnych výsledkov.
	EmptyRateThreshold = 0.40
)

// DataRow — jeden reálny tool evidence riadok vstupujúci do štatistiky
// (adaptér dodáva status z existujúcej klasifikácie evidenceCoverageStatus;
// seed riadky cluster_context_seed sa NEposielajú — nie sú tool výsledky).
type DataRow struct {
	Tool   string // kanonické meno nástroja (auditovateľnosť; štatistika ho nepotrebuje)
	Status string // agentloop.CoverageStatusOK / CoverageStatusEmpty / CoverageStatusError
}

// RowStats — počty reálnych tool evidence riadkov podľa statusu.
type RowStats struct {
	// ToolErrors — riadky s tool_error obálkou (call zlyhal).
	ToolErrors int
	// Empty — syntakticky prázdne výsledky (requirement).
	Empty int
	// OK — použiteľné výsledky.
	OK int
}

// RowStatistics — klasifikuj dáta na triedy použité data_limited legmi.
func RowStatistics(rows []DataRow) RowStats {
	var st RowStats
	for i := range rows {
		switch rows[i].Status {
		case agentloop.CoverageStatusError:
			st.ToolErrors++
		case agentloop.CoverageStatusEmpty:
			st.Empty++
		case agentloop.CoverageStatusOK:
			st.OK++
		}
	}
	return st
}

// EmptyRate — podiel prázdnych reálnych tool výsledkov. Menovateľ = úspešné
// cally (ok+empty); error riadky do menovateľa NEpatria — tie nesú vlastný leg
// tool_errors a ich započítanie by ten istý jav trestalo dvakrát. Žiadny
// úspešný call → (0, false) — podiel nie je definovaný.
func (s RowStats) EmptyRate() (float64, bool) {
	denom := s.OK + s.Empty
	if denom == 0 {
		return 0, false
	}
	return float64(s.Empty) / float64(denom), true
}

// DataLimitedInput — dáta, ktoré dodáva adaptér; core z nich odvodí
// data_limited flag a zoznam zdrojov.
type DataLimitedInput struct {
	// UnavailableTools — nástroje nedostupné v tomto behu (unavailable set
	// z deploymentu) — vstup heuristického skenu markdownu.
	UnavailableTools []string
	// UnavailableAttempts — nástroje, ktoré model naozaj volal a runner vrátil
	// unavailable honest error (provenance attempt); nil = žiadne pokusy.
	UnavailableAttempts []string
	// RenderedMarkdown — vyrenderovaný report (reportgen.GenerateMarkdown);
	// heuristický leg v ňom hľadá mená unavailable nástrojov. Adaptér ho
	// dodáva VŽDY, core ho číta len keď má UnavailableTools.
	RenderedMarkdown string
	// Rows — reálne tool evidence riadky (bez seed riadkov).
	Rows []DataRow
	// DatasourceVocabulary — ohraničený slovník datasource mien (registrované
	// nástroje; jediný zdroj pravdy pre elimination leg).
	DatasourceVocabulary []string
}

// ApplyDataLimited — requirement (I2; v1.1 semantic amendment I9) +
// review finding (nález 1) widening. Štyri legy v PRESNOM poradí (poradie
// rozhoduje dedup precedenciu):
//   - (a) attempt: mená nástrojov, ktoré model volal a runner vrátil unavailable
//     honest error (provenance attempt) — prvý leg drží dedup precedenciu,
//   - (b) heuristic: unavailable nástroje citované v renderovanom markdowne
//     (provenance heuristic, word-boundary sken),
//   - (c) tool_errors >= MinToolErrors a empty_rate > EmptyRateThreshold
//     (provenance tool_errors / empty_rate, rate zaokrúhlený na 4 desatinné
//     miesta — report je diagnostika, nie meranie),
//   - (d) elimination_datasource: eliminačný dôvod (root cause + hypotézy)
//     menuje datasource z ohraničeného slovníka (provenance
//     elimination_datasource).
//
// Flag je MONOTÓNNY (review finding R-AK-1): report.DataLimited sa OR-uje
// nikdy nevymaže — stall cesta (synthesizeReport) nastaví DataLimited=true a
// tento krok ho nesmie zhodiť na false, keď na stalled behu nesplní žiadny leg
// (0 zdrojov → overwrite false bol tichý downgrade). Keď flag ostane false,
// DataLimitedSources sa NEdotýka (zero-diff pre reporty bez involvementu).
func ApplyDataLimited(report *agentloop.FinalReport, in DataLimitedInput) {
	if report == nil {
		return
	}
	sources := make([]agentloop.DataLimitedSource, 0, len(in.UnavailableTools)+2)
	seen := make(map[string]bool, len(in.UnavailableTools)+2)
	sources = appendUnavailableAttemptSources(sources, seen, in.UnavailableAttempts)
	sources = appendHeuristicCitationSources(sources, seen, in.UnavailableTools, in.RenderedMarkdown)
	sources = appendEvidenceDataLimitedSources(sources, seen, in.Rows)
	sources = appendEliminationDataLimitedSources(report, sources, seen, in.DatasourceVocabulary)
	report.DataLimited = report.DataLimited || len(sources) > 0
	if !report.DataLimited {
		return // žiadna involvement → polia unset (zero-diff)
	}
	report.DataLimitedSources = sources
}

// appendUnavailableAttemptSources — leg (a): mená nástrojov, ktoré model naozaj
// volal a runner vrátil unavailable honest error (provenance "attempt").
func appendUnavailableAttemptSources(sources []agentloop.DataLimitedSource, seen map[string]bool, attempts []string) []agentloop.DataLimitedSource {
	for _, name := range attempts {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		sources = append(sources, agentloop.DataLimitedSource{Name: name, Provenance: agentloop.ProvenanceAttempt})
	}
	return sources
}

// appendHeuristicCitationSources — leg (b): mená unavailable nástrojov
// citované v renderovanom markdown texte (provenance "heuristic",
// word-boundary sken).
func appendHeuristicCitationSources(sources []agentloop.DataLimitedSource, seen map[string]bool, unavailableTools []string, rendered string) []agentloop.DataLimitedSource {
	if len(unavailableTools) == 0 {
		return sources
	}
	for _, name := range unavailableTools {
		if name == "" || seen[name] || !ContainsToolNameWordBoundary(rendered, name) {
			continue
		}
		seen[name] = true
		sources = append(sources, agentloop.DataLimitedSource{Name: name, Provenance: agentloop.ProvenanceHeuristic})
	}
	return sources
}

// appendEvidenceDataLimitedSources — legy (c1) a (c2): tool errory po E14
// obálkach (>= MinToolErrors) a empty-rate nad prahom (> EmptyRateThreshold).
func appendEvidenceDataLimitedSources(sources []agentloop.DataLimitedSource, seen map[string]bool, rows []DataRow) []agentloop.DataLimitedSource {
	st := RowStatistics(rows)
	if st.ToolErrors >= MinToolErrors && !seen[agentloop.ProvenanceToolErrors] {
		seen[agentloop.ProvenanceToolErrors] = true
		sources = append(sources, agentloop.DataLimitedSource{
			Name: agentloop.ProvenanceToolErrors, Provenance: agentloop.ProvenanceToolErrors, Count: st.ToolErrors,
		})
	}
	if rate, defined := st.EmptyRate(); defined && rate > EmptyRateThreshold && !seen[agentloop.ProvenanceEmptyRate] {
		seen[agentloop.ProvenanceEmptyRate] = true
		sources = append(sources, agentloop.DataLimitedSource{
			Name: agentloop.ProvenanceEmptyRate, Provenance: agentloop.ProvenanceEmptyRate,
			Rate: math.Round(rate*10000) / 10000,
		})
	}
	return sources
}

// appendEliminationDataLimitedSources — leg (d): eliminačný dôvod (root cause +
// hypotézy) menuje datasource z OHRANIČENÉHO slovníka. Slovník dodáva adaptér
// (deployment source registry — registrované nástroje, jediný zdroj pravdy).
// Mená z unavailable setu tam skôr zachytí heuristický leg, preto tento leg
// pridáva mená MIMO unavailable set (napr. dostupný tool, ktorý eliminácia
// označila za chýbajúci zdroj). Matching = substring s hranicami slov, žiadny
// NLP; voľný text mimo slovníka neflaguje.
func appendEliminationDataLimitedSources(report *agentloop.FinalReport, sources []agentloop.DataLimitedSource, seen map[string]bool, vocabulary []string) []agentloop.DataLimitedSource {
	if report == nil || len(vocabulary) == 0 {
		return sources
	}
	texts := eliminationReasonTexts(report)
	if len(texts) == 0 {
		return sources
	}
	for _, name := range vocabulary {
		if name == "" || seen[name] || !anyTextMentions(texts, name) {
			continue
		}
		seen[name] = true
		sources = append(sources, agentloop.DataLimitedSource{Name: name, Provenance: agentloop.ProvenanceEliminationDatasource})
	}
	return sources
}

// eliminationReasonTexts — free-text eliminačné dôvody reportu: root cause +
// hypotézy (nález 1 presne tie polia). Prázdne dôvody sa vynechajú.
func eliminationReasonTexts(report *agentloop.FinalReport) []string {
	texts := make([]string, 0, len(report.Hypotheses)+1)
	if r := strings.TrimSpace(report.RootCause.EliminationReason); r != "" {
		texts = append(texts, r)
	}
	for i := range report.Hypotheses {
		if r := strings.TrimSpace(report.Hypotheses[i].EliminationReason); r != "" {
			texts = append(texts, r)
		}
	}
	return texts
}

// anyTextMentions — true, ak ktorýkoľvek text menuje meno s hranicami slov.
func anyTextMentions(texts []string, name string) bool {
	for _, t := range texts {
		if ContainsToolNameWordBoundary(t, name) {
			return true
		}
	}
	return false
}

// ContainsToolNameWordBoundary — requirement: výskyt mena nástroja v
// texte s hranicami slova (RE2 \b, ASCII word chars; "k8s_read" v "ak8s_read"
// ani "k8s_readx" nepochodí). QuoteMeta chráni mená pred regex metaznakmi;
// prázdny text/meno → false. Exportované, lebo hranice slov sú súčasťou
// kontraktu politiky (cmd test ich pinuje priamo — jedna pravda, žiadna kópia).
func ContainsToolNameWordBoundary(text, name string) bool {
	if text == "" || name == "" {
		return false
	}
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(text)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
