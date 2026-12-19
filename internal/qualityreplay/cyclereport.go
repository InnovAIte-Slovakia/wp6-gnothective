package qualityreplay

import (
	"fmt"
	"strings"
)

// Cyklový report (review finding S-M3): markdown report VŠETKÝCH metrík
// M1a–M10 za jeden replay cyklus s porovnaním voči baseline a voči
// predchádzajúcemu cyklu. Deterministický: čistá funkcia troch MetricsFile
// vstupov — žiadny čas behu, žiadna iterácia mapy do výstupu, bajtovo stabilný
// pre identické vstupy (rovnaký kontrakt ako metrics.json / metrics_delta.md).
//
// Staršia schéma metrics.json (bez IMPL-1 detail polí) nesmie spadnúť: chýbajúce
// polia sa renderujú ako "—", nikdy sa nedopočítavajú.

// cycleAbsent — jednotné označenie chýbajúcej hodnoty (staršia schéma alebo
// neprítomný baseline / prev-cycle).
const cycleAbsent = "—"

// cycleNoteMaxRunes — strop note-summary v tabuľke (plná nota ostáva v
// metrics.json; tabuľka musí zostať čitateľná).
const cycleNoteMaxRunes = 72

// Značky pásma v delta bunkách (kalibrácia = thresholds.go); samé sú príliš
// kryptické, preto ich vysvetľuje cycleBandLegend pod tabuľkou.
const (
	// cycleReviewMarker — |Δ| mimo 2σ pásma (review: materiálna zmena).
	cycleReviewMarker = "⚠"
	// cycleLowNMarker — Δ pri n < bandMinDenominator (pásmo bezvýznamné).
	cycleLowNMarker = "~"
)

// cycleBandLegend — legenda značiek pásma; prahy sú odvodené z dát, nie
// zvolené (viď thresholds.go).
var cycleBandLegend = fmt.Sprintf(
	"Δ band: 2σ binomické pásmo z AKTUÁLNEHO cyklu (Agrestiho korekcia, viď thresholds.go); "+
		"%s = |Δ| > pásmo (review — signál pre človeka, nie CI hard-fail), "+
		"%s = n < %d (pásmo bezvýznamné); bez značky = v rámci pásma alebo bez pásma.",
	cycleReviewMarker, cycleLowNMarker, bandMinDenominator)

// cycleMetricKeys — kanonické kľúče M1a–M10 v poradí Metrics.Ordered();
// fallback mena metriky, keď staršia/neúplná schéma name nenesie (riadok
// nesmie ostať bez mena).
var cycleMetricKeys = []string{"m1a", "m1b", "m2", "m3", "m4", "m5", "m6", "m7", "m8", "m9", "m10"}

// CycleReport — vstup reportu: aktuálne metriky + voliteľný baseline a
// predchádzajúci cyklus. Baseline/prev-cycle = nil znamená "neporovnávame".
type CycleReport struct {
	Current  MetricsFile
	Baseline *MetricsFile
	Previous *MetricsFile
}

// Markdown — celý report: hlavička (digesty + počty), tabuľka M1a–M10,
// detailové sekcie M8 (INV-02 violations), M9 (verdict distribúcia) a M10
// (kind distribúcia). Poradie metrík = Metrics.Ordered() (kanonické).
func (r CycleReport) Markdown() string {
	var b strings.Builder
	b.WriteString("# Citation quality cycle report (ER-28, issue #207)\n\n")
	r.writeHeader(&b)
	r.writeTable(&b)
	r.writeDetail(&b)
	return b.String()
}

// writeHeader — identita korpusu, počty a digest-match flagy voči baseline /
// prev-cycle. freeze_ts je z manifestu korpusu (deterministický vstup), nie čas
// behu.
func (r CycleReport) writeHeader(b *strings.Builder) {
	fmt.Fprintf(b, "corpus_digest: `%s`\n", r.Current.CorpusDigest)
	fmt.Fprintf(b, "freeze_ts: `%s`\n", r.Current.FreezeTS)
	fmt.Fprintf(b, "schema_version: %d\n", r.Current.SchemaVersion)
	fmt.Fprintf(b, "counts: metrics=%d, claims=%d, reports=%d\n\n",
		len(r.Current.Metrics.Ordered()), r.Current.Metrics.M1a.Denominator, r.Current.Metrics.M3.Numerator)
	b.WriteString(cycleDigestLine("baseline_digest", r.Current.CorpusDigest, r.Baseline))
	b.WriteString(cycleDigestLine("prev_cycle_digest", r.Current.CorpusDigest, r.Previous))
	b.WriteString("\n")
}

// cycleDigestLine — jeden riadok digest porovnania; nil = porovnanie sa
// nerobilo, iná hodnota = MISMATCH (baseline z inej verzie korpusu).
func cycleDigestLine(label, currentDigest string, f *MetricsFile) string {
	if f == nil {
		return fmt.Sprintf("%s: %s (absent)\n", label, cycleAbsent)
	}
	if f.CorpusDigest == currentDigest {
		return fmt.Sprintf("%s: `%s` (match)\n", label, f.CorpusDigest)
	}
	return fmt.Sprintf("%s: `%s` (MISMATCH — different corpus version)\n", label, f.CorpusDigest)
}

// writeTable — tabuľka M1a–M10: hodnota, num/den, status, delta voči baseline,
// delta voči prev-cycle, note-summary. Delta bunky nesú značku pásma
// (⚠ review / ~ low-n), ktorú vysvetľuje legenda pod tabuľkou.
func (r CycleReport) writeTable(b *strings.Builder) {
	baseByName := cycleMetricsByName(r.Baseline)
	prevByName := cycleMetricsByName(r.Previous)
	b.WriteString("## Metrics M1a–M10\n\n")
	b.WriteString("| metric | value | num/den | status | Δ baseline | Δ prev-cycle | note |\n")
	b.WriteString("|---|---|---|---|---|---|---|\n")
	for i, m := range r.Current.Metrics.Ordered() {
		name := cycleMetricName(i, m)
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			name, cycleValue(m.Value), cycleNumDen(m), cycleStatus(m),
			cycleDelta(name, m, baseByName), cycleDelta(name, m, prevByName), cycleNote(m.Note))
	}
	b.WriteString("\n")
	b.WriteString(cycleBandLegend)
	b.WriteString("\n\n")
}

// cycleMetricName — name metriky; prázdny (staršia schéma) = kanonický kľúč
// podľa pozície.
func cycleMetricName(i int, m Metric) string {
	if m.Name != "" {
		return m.Name
	}
	if i < len(cycleMetricKeys) {
		return cycleMetricKeys[i]
	}
	return cycleAbsent
}

// cycleMetricsByName — lookup mapa pre porovnanie (kľúč = cycleMetricName);
// nil MetricsFile = nil mapa ("—" pre každú metriku). Mapa sa nikdy neiteruje
// do výstupu.
func cycleMetricsByName(f *MetricsFile) map[string]Metric {
	if f == nil {
		return nil
	}
	ordered := f.Metrics.Ordered()
	byName := make(map[string]Metric, len(ordered))
	for i, m := range ordered {
		byName[cycleMetricName(i, m)] = m
	}
	return byName
}

// cycleDelta — rozdiel aktuálnej hodnoty voči hodnote z iného súboru; chýbajúci
// súbor, chýbajúca metrika alebo null hodnota = "—" (neporovnateľné).
func cycleDelta(name string, m Metric, byName map[string]Metric) string {
	if byName == nil {
		return cycleAbsent
	}
	old, ok := byName[name]
	if !ok {
		return cycleAbsent
	}
	return cycleDeltaCell(m, diffPtr(m.Value, old.Value))
}

// cycleDeltaCell — formát delty + značka klasifikácie pásma (⚠ review,
// ~ low-n); ok/manual/neklasifikované ostávajú bez značky (legenda pod
// tabuľkou).
func cycleDeltaCell(m Metric, diff *float64) string {
	if diff == nil {
		return cycleAbsent
	}
	switch ClassifyDelta(m, diff) {
	case BandReview:
		return fmtDiff(diff) + " " + cycleReviewMarker
	case BandLowN:
		return fmtDiff(diff) + " " + cycleLowNMarker
	default:
		return fmtDiff(diff)
	}
}

// cycleValue — hodnota metriky; null = "—" (nikdy falošná nula).
func cycleValue(v *float64) string {
	if v == nil {
		return cycleAbsent
	}
	return fmt.Sprintf("%.4f", *v)
}

// cycleNumDen — surové počty; prázdny menovateľ = "—" (podiel nie je definovaný).
func cycleNumDen(m Metric) string {
	if m.Denominator <= 0 {
		return cycleAbsent
	}
	return fmt.Sprintf("%d/%d", m.Numerator, m.Denominator)
}

// cycleStatus — stav metriky; prázdny (staršia/neúplná schéma) = "—".
func cycleStatus(m Metric) string {
	if m.Status == "" {
		return cycleAbsent
	}
	return m.Status
}

// cycleNote — krátky summary noty do tabuľky: prvá segmentová časť (do ';'),
// pipe escapnutý pre markdown, whitespace normalizovaný, strop 72 runov.
func cycleNote(note string) string {
	if note == "" {
		return cycleAbsent
	}
	summary := note
	if i := strings.IndexByte(summary, ';'); i >= 0 {
		summary = summary[:i]
	}
	summary = strings.Join(strings.Fields(strings.ReplaceAll(summary, "|", `\|`)), " ")
	if runes := []rune(summary); len(runes) > cycleNoteMaxRunes {
		summary = string(runes[:cycleNoteMaxRunes]) + "…"
	}
	return summary
}

// writeDetail — detailové sekcie pridelené IMPL-1 (M8/M9/M10); pri staršej
// schéme alebo prázdnych dátach renderujú "—".
func (r CycleReport) writeDetail(b *strings.Builder) {
	r.writeViolations(b)
	r.writeStatusCounts(b)
	r.writeKindCounts(b)
}

// writeViolations — M8: konkrétne porušenia INV-02 (ID investigácie/hypotézy),
// už zoradené v metrics.go (bajtová stabilita).
func (r CycleReport) writeViolations(b *strings.Builder) {
	m := r.Current.Metrics.M8
	fmt.Fprintf(b, "## M8 — %s: INV-02 violations\n\n", cycleMetricName(8, m))
	if len(m.Violations) == 0 {
		fmt.Fprintf(b, "%s\n\n", cycleAbsent)
		return
	}
	b.WriteString("| investigation_id | hypothesis_id |\n|---|---|\n")
	for _, v := range m.Violations {
		fmt.Fprintf(b, "| %s | %s |\n", v.InvestigationID, v.HypothesisID)
	}
	b.WriteString("\n")
}

// writeStatusCounts — M9: distribúcia root_cause_status (E-07 verdicty) z
// IMPL-1 pola root_cause_status_counts.
func (r CycleReport) writeStatusCounts(b *strings.Builder) {
	m := r.Current.Metrics.M9
	fmt.Fprintf(b, "## M9 — %s: root_cause_status distribution\n\n", cycleMetricName(9, m))
	writeCountTable(b, "root_cause_status", m.RootCauseStatusCounts)
}

// writeKindCounts — M10: distribúcia citation_failures kindov (5-kind superset)
// z IMPL-1 pola kind_counts.
func (r CycleReport) writeKindCounts(b *strings.Builder) {
	m := r.Current.Metrics.M10
	fmt.Fprintf(b, "## M10 — %s: citation_failures kind distribution\n\n", cycleMetricName(10, m))
	writeCountTable(b, "kind", m.KindCounts)
}

// writeCountTable — deterministická name→count tabuľka; prázdne dáta = "—".
func writeCountTable(b *strings.Builder, keyHeader string, counts []CountEntry) {
	if len(counts) == 0 {
		fmt.Fprintf(b, "%s\n\n", cycleAbsent)
		return
	}
	fmt.Fprintf(b, "| %s | count |\n|---|---|\n", keyHeader)
	for _, c := range counts {
		fmt.Fprintf(b, "| %s | %d |\n", c.Name, c.Count)
	}
	b.WriteString("\n")
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
