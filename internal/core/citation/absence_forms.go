package citation

// Kanonické absence tvary — JEDINÝ zdroj tvarov (review finding).
//
// PREČO: do #237 existovali DVE zrkadlá tvarov — anchored regexy v tomto
// balíku a textové literály producentov v cmd/gnothective/investigate_adapters.go
// (+ tri prázdne hlášky litellm klienta v internal/core/ingest). Zrkadlá
// driftli: litellm hlášky („no data (no DB backend or empty window)",
// „no deployments match …", „no per-deployment samples …") neboli v registri,
// takže IsAbsenceLike ich neklasifikoval — neflagovaný záznam mohol podložiť
// elimináciu a gnothective_absence_unflagged_total ich nevidel.
//
// RIEŠENIE (AK-3): balík citation vlastní TEMPLATE textov (exporované
// konštanty nižšie) AJ anchored regexy ODVODENÉ z nich; producenti
// (cmd/gnothective, internal/core/ingest) konzumujú konštanty — druhý zápis
// tvaru už neexistuje. Nový producentský tvar sa nedá pridať bez konštanty
// tu, a test TestAbsenceFormRegistryCoversAllTemplateConsts (absence_like_test.go)
// stráži, že KAŽDÁ konštanta Absence* má práve jeden registrovaný form —
// tvar preto nemôže ticho vypadnúť z registra.
//
// ODVODENIE patternu z template (mechanické, žiadny ručný regex):
//   - prefixForm: premenná časť za prefixom do konca riadku ([^\n]+),
//   - exactForm: presný text,
//   - fmtForm: %s → [^\n]+, %d → [0-9]+,
//   - optionalSuffixForm: exact text + voliteľný " (…)" suffix (litellm
//     filter echo — producent ho pripája len pri filtri).
// Každý form nesie Sample (reprezentatívny render) — test kontrakt, že
// template a pattern si navzájom zodpovedajú.

import (
	"regexp"
	"strings"
)

// Template textov absence foriem — jediný zdroj tvarov (review finding).
// Producenti ich konzumujú priamo; tento balík z nich odvodzuje regexy.
const (
	// AbsenceLokiZeroRowsPrefix — loki_query: "0 entries for <query>[ in <window>]".
	AbsenceLokiZeroRowsPrefix = "0 entries for "
	// AbsencePromZeroSeriesPrefix — prom_query: "0 series for <query>".
	AbsencePromZeroSeriesPrefix = "0 series for "
	// AbsenceTempoZeroSpansPrefix — tempo_trace aj tempo_search query mód:
	// "0 spans for <query>".
	AbsenceTempoZeroSpansPrefix = "0 spans for "
	// AbsenceTempoTagNoValuesFmt — tempo_search tag mód: "tag <L> has no values".
	AbsenceTempoTagNoValuesFmt = "tag %s has no values"
	// AbsenceTempoTagBare — historický holý tvar "tag has no values" (meno tagu
	// prázdne); producent ho dnes nevysiela (required arg), ale uložené záznamy
	// ho môžu niesť — registry ho drží kvôli kompatibilite klasifikácie.
	AbsenceTempoTagBare = "tag has no values"
	// AbsenceOrbitEmptyRunHistoryPrefix — orbit_executions:
	// "empty run history for <flow>".
	AbsenceOrbitEmptyRunHistoryPrefix = "empty run history for "
	// AbsenceLokiLabelNoValuesFmt — loki_label_values: "label <L> has no values".
	AbsenceLokiLabelNoValuesFmt = "label %s has no values"
	// AbsenceLokiLabelNamesEmpty — loki_label_names: "0 label names".
	AbsenceLokiLabelNamesEmpty = "0 label names"
	// AbsencePromNoMatchFmt — prom_query filter bez zhody: query aj filter sa
	// echo-ujú VERBATIM, N = počet sérií PRED filtrom.
	AbsencePromNoMatchFmt = "query %s returned %d series, none matched filter %s"
	// AbsenceLiteLLMLogsEmpty — litellm_api resource=logs: prázdne pole logs
	// (proxy bez DB backendu alebo prázdne okno) — NIE chyba.
	AbsenceLiteLLMLogsEmpty = "no data (no DB backend or empty window)"
	// AbsenceLiteLLMDeploymentNoMatch — litellm_api resource=deployment_health
	// s filtrom bez zhody; producent pripája " (api_base=…, model=…)" suffix.
	AbsenceLiteLLMDeploymentNoMatch = "no deployments match"
	// AbsenceLiteLLMDeploymentCold — deployment_health bez filtra a bez vzoriek
	// (studené countery alebo vypnuté per-deployment metriky) — explicitná nula.
	AbsenceLiteLLMDeploymentCold = "no per-deployment samples (cold counters or per-deployment metrics disabled)"
)

// absenceForm — jeden kanonický absence tvar: template producenta, anchored
// pattern odvodený z neho a reprezentatívny render (test kontrakt).
type absenceForm struct {
	template string
	sample   string
	pattern  *regexp.Regexp
}

// absencePrefixForm — forma "prefix + premenná časť do konca riadku".
func absencePrefixForm(prefix string) absenceForm {
	return absenceForm{
		template: prefix,
		sample:   prefix + "sample",
		pattern:  regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `[^\n]+$`),
	}
}

// absenceExactForm — forma bez premennej časti (presný text).
func absenceExactForm(text string) absenceForm {
	return absenceForm{
		template: text,
		sample:   text,
		pattern:  regexp.MustCompile(`^` + regexp.QuoteMeta(text) + `$`),
	}
}

// absenceFmtForm — forma s %s/%d; QuoteMeta beží PRVÝ (na % sa nemení), potom
// sa verbá nahradia triedami znakov — poradie je deterministické.
func absenceFmtForm(tmpl, sample string) absenceForm {
	p := strings.ReplaceAll(regexp.QuoteMeta(tmpl), "%s", `[^\n]+`)
	p = strings.ReplaceAll(p, "%d", `[0-9]+`)
	return absenceForm{
		template: tmpl,
		sample:   sample,
		pattern:  regexp.MustCompile(`^` + p + `$`),
	}
}

// absenceOptionalSuffixForm — exact text s voliteľným " (…)" suffixom
// (litellm no-match + filter echo); holý text je tiež kanonický.
func absenceOptionalSuffixForm(text, sampleSuffix string) absenceForm {
	return absenceForm{
		template: text,
		sample:   text + sampleSuffix,
		pattern:  regexp.MustCompile(`^` + regexp.QuoteMeta(text) + `(?: \([^\n]*\))?$`),
	}
}

// absenceFormSpecs — úplný register kanonických absence tvarov (jediný zdroj;
// tvary zoradené podľa pôvodného poradia registra + litellm trojica na konci).
var absenceFormSpecs = []absenceForm{
	absencePrefixForm(AbsenceLokiZeroRowsPrefix),
	absencePrefixForm(AbsencePromZeroSeriesPrefix),
	absencePrefixForm(AbsenceTempoZeroSpansPrefix),
	absenceExactForm(AbsenceTempoTagBare),
	absenceFmtForm(AbsenceTempoTagNoValuesFmt, "tag service.name has no values"),
	absenceFmtForm(AbsenceLokiLabelNoValuesFmt, "label cluster has no values"),
	absenceExactForm(AbsenceLokiLabelNamesEmpty),
	absencePrefixForm(AbsenceOrbitEmptyRunHistoryPrefix),
	absenceFmtForm(AbsencePromNoMatchFmt, `query up returned 12 series, none matched filter up{job="a"}`),
	absenceExactForm(AbsenceLiteLLMLogsEmpty),
	absenceOptionalSuffixForm(AbsenceLiteLLMDeploymentNoMatch, " (api_base=https://a.example/v1, model=glm-5.3-flash)"),
	absenceExactForm(AbsenceLiteLLMDeploymentCold),
}

// absenceLikeForms — anchored regexy odvodené zo specs; jediný konzument je
// isCanonicalAbsenceText (absence_like.go).
var absenceLikeForms = absenceFormPatterns(absenceFormSpecs)

// absenceFormPatterns — extrakcia patternov zo specs (poradie zachované).
func absenceFormPatterns(specs []absenceForm) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(specs))
	for _, spec := range specs {
		out = append(out, spec.pattern)
	}
	return out
}

// absencePromFilterNoMatch — true pre text kanonického prom filter-echo tvaru
// (AbsencePromNoMatchFmt). Pattern sa berie z registra (jediný zdroj tvarov);
// predikát používa klasifikátor na P4 tightening (filter echo nie je
// konkluzívna absencia — séria sa vrátila, filter reťazec nesedel).
func absencePromFilterNoMatch(text string) bool {
	for _, spec := range absenceFormSpecs {
		if spec.template == AbsencePromNoMatchFmt {
			return spec.pattern.MatchString(text)
		}
	}
	return false
}

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding P4: absencePromFilterNoMatch — predikát prom filter-echo tvaru odvodený z registra absenceFormSpecs (jediný zdroj tvarov); klasifikátor ním degraduje filter echo na partial)

// absenceHedgeNoticeTemplates — šablóny, ktorých text SÁM deklaruje, že doména
// je NEPOZOROVATEĽNÁ: litellm proxy bez DB backendu / prázdne okno, filter bez
// zhody deploymentov, studené countery alebo vypnuté per-deployment metriky
// (review finding). Poznámka o nepozorovateľnosti nie je vyvrátenie.
var absenceHedgeNoticeTemplates = map[string]struct{}{
	AbsenceLiteLLMLogsEmpty:         {},
	AbsenceLiteLLMDeploymentNoMatch: {},
	AbsenceLiteLLMDeploymentCold:    {},
}

// absenceHedgeNotice — true pre kanonický absence text, ktorý je hedge notice
// (text deklaruje nepozorovateľnosť domény). Pattern sa berie z registra
// absenceFormSpecs — jediný zdroj tvarov, žiadny druhý zápis fráz.
func absenceHedgeNotice(text string) bool {
	for _, spec := range absenceFormSpecs {
		if _, ok := absenceHedgeNoticeTemplates[spec.template]; !ok {
			continue
		}
		if spec.pattern.MatchString(text) {
			return true
		}
	}
	return false
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
