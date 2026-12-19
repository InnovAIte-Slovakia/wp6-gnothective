package ingest

// Baseline/compare primitívum pre loki_query/prom_query (review finding).
//
// PREČO: rival-target dotaz, ktorý v aktuálnom okne vráti kanonickú absenciu,
// nemôže podložiť elimináciu (absence-not-proof). Posunuté okno
// [from-d, to-d] dá meranú veličinu z kontrolného obdobia — dôkaz, že jav je
// NOVÝ (|z| >= 3 → COUNTER hint) alebo že tu bol už predtým (SUPPORT hint).
//
// Tento súbor je PURE vrstva: parsovanie argumentu, výpočet okna, štatistika
// nad RENDEROVANÝM textom oboch query_range odpovedí a formát jedného
// `baseline:` riadku. Žiadne I/O, žiadny klient — druhý HTTP ťah drží cmd
// vrstva (investigate_baseline.go). Vstupný text je presne to, čo vidí model:
// prom riadok "ts | hodnota | labels", loki riadok "ts | line".
//
// ŠTATISTIKA: prom counter (meno z `__name__` končí _total/_count/_sum/_bucket)
// → per-krok normalizovaná rýchlosť (rate); gauge → hodnota. Welch z nad
// pozorovaniami; minimum support n_cur >= 2 && n_base >= 2. Loki render nemá
// stream identitu (flat "ts | line"), preto je štatistika agregátny počet
// riadkov a Poisson z = (n_cur - n_base) / sqrt(n_cur + n_base); minimum
// support n_cur + n_base >= 6.
//
// DETERMINIZMUS: série sa triedia lexikograficky, výber = max |z| s prvým
// lexikografickým víťazom pri zhode; žiadny čas, žiadna náhoda.

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// ObsBaselineMaxLookback — horný strop posunu baseline okna (7 dní).
	ObsBaselineMaxLookback = 168 * time.Hour
	// obsBaselineZThreshold — hranica významnosti pre verdict_hint COUNTER.
	obsBaselineZThreshold = 3.0
	// obsBaselineSeriesMax — strop dĺžky série v hlavičke (v znakoch).
	obsBaselineSeriesMax = 120
	// obsBaselinePromMinSupport — minimum pozorovaní per okno (prom).
	obsBaselinePromMinSupport = 2
	// obsBaselineLokiMinSupport — minimum súčtu riadkov oboch okien (loki).
	obsBaselineLokiMinSupport = 6

	// ObsBaselineVerdictCounter — meraný stav sa od kontrolného okna LÍŠI.
	ObsBaselineVerdictCounter = "COUNTER"
	// ObsBaselineVerdictSupport — meraný stav je s kontrolným oknom konzistentný.
	ObsBaselineVerdictSupport = "SUPPORT"
	// ObsBaselineVerdictNone — žiadna porovnateľná séria.
	ObsBaselineVerdictNone = "none"
)

// obsCounterSuffixes — prípony counter metrík (kumulatívne hodnoty → rate).
var obsCounterSuffixes = []string{"_total", "_count", "_sum", "_bucket"}

// ObsBaselineStat — namerané porovnanie aktuálneho a kontrolného okna.
// Comparable=false znamená, že minimum support nebolo splnené (delta/z sa
// needitujú); N nesie počet pozorovaní použitých pre rozhodnutie.
type ObsBaselineStat struct {
	From        time.Time
	To          time.Time
	Series      string
	Comparable  bool
	Delta       float64
	Z           float64
	N           int
	Verdict     string
	BaseSamples int
	CurSamples  int
}

// Window — ľudsky čitateľný rozsah kontrolného okna "from..to" (UTC RFC3339).
func (s ObsBaselineStat) Window() string {
	return s.From.UTC().Format(time.RFC3339) + ".." + s.To.UTC().Format(time.RFC3339)
}

// Line — jediný `baseline:` riadok odpovede (hlavička, prežíva HEAD-N render
// truncation). delta/z sú n/a, keď porovnanie nemá minimum support.
func (s ObsBaselineStat) Line() string {
	series := truncateObsBaselineSeries(s.Series)
	if !s.Comparable {
		return fmt.Sprintf("baseline: %s series=%q delta=n/a z=n/a n=%d verdict_hint=%s",
			s.Window(), series, s.N, ObsBaselineVerdictNone)
	}
	return fmt.Sprintf("baseline: %s series=%q delta=%+.3f z=%+.2f n=%d verdict_hint=%s",
		s.Window(), series, s.Delta, s.Z, s.N, s.Verdict)
}

// truncateObsBaselineSeries — strop 120 znakov (rune-safe), elipsa pri reze.
func truncateObsBaselineSeries(series string) string {
	runes := []rune(series)
	if len(runes) <= obsBaselineSeriesMax {
		return series
	}
	return string(runes[:obsBaselineSeriesMax-1]) + "…"
}

// ParseObsBaseline — args["baseline"] → kladná duration ≤ 168h. ok=false pre
// chýbajúci kľúč aj explicitný null (rovnaká "neposlané" sémantika ako limit).
// Chyby menujú kľúč a sú triedy "tool arg invalid" (honest, bez tichého fallbacku).
func ParseObsBaseline(args map[string]any) (time.Duration, bool, error) {
	v, present := args["baseline"]
	if !present || v == nil {
		return 0, false, nil
	}
	s, ok := v.(string)
	if !ok {
		return 0, false, fmt.Errorf("tool arg invalid: baseline: must be duration string, got %T", v)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false, fmt.Errorf("tool arg invalid: baseline: empty duration")
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, false, fmt.Errorf("tool arg invalid: baseline: invalid duration %q (očakáva sa napr. \"30m\", \"24h\"; RFC3339 sa nepodporuje)", s)
	}
	if d <= 0 {
		return 0, false, fmt.Errorf("tool arg invalid: baseline: must be positive duration")
	}
	if d > ObsBaselineMaxLookback {
		return 0, false, fmt.Errorf("tool arg invalid: baseline: max lookback 168h")
	}
	return d, true, nil
}

// ObsBaselineWindow — kontrolné okno [from-d, to-d] (rovnaká dĺžka ako bežné
// okno; LogQL offset neexistuje, preto sa posúvajú absolútne časy).
func ObsBaselineWindow(from, to time.Time, d time.Duration) (time.Time, time.Time) {
	return from.Add(-d), to.Add(-d)
}

// CompareObsBaseline — deterministická štatistika z renderovaných textov.
// seriesFallback = query (zobrazí sa pre Loki, kde render nemá label set).
func CompareObsBaseline(tool, curText, baseText, seriesFallback string) ObsBaselineStat {
	if tool == "loki_query" {
		return compareObsBaselineLoki(curText, baseText, seriesFallback)
	}
	return compareObsBaselineProm(curText, baseText, seriesFallback)
}

// obsPromSample — jedna prom vzorka (ts + parsovaná hodnota).
type obsPromSample struct {
	ts    time.Time
	value float64
}

// obsSummary — agregácia pozorovaní jednej série v jednom okne.
type obsSummary struct {
	mean     float64
	variance float64
	n        int
}

// compareObsBaselineProm — prom vetva: per-séria agregácia, výber max |z|.
func compareObsBaselineProm(curText, baseText, seriesFallback string) ObsBaselineStat {
	cur := parsePromObsSeries(curText)
	base := parsePromObsSeries(baseText)
	stat := ObsBaselineStat{
		Verdict:     ObsBaselineVerdictNone,
		BaseSamples: countPromSamples(base),
		CurSamples:  countPromSamples(cur),
	}
	labels := unionObsSeries(cur, base)
	var best obsSeriesCandidate
	bestSet := false
	for _, label := range labels {
		counter := obsCounterMetric(label)
		cs := summarizeObsSeries(cur[label], counter)
		bs := summarizeObsSeries(base[label], counter)
		if cs.n < obsBaselinePromMinSupport || bs.n < obsBaselinePromMinSupport {
			continue
		}
		z := obsWelchZ(cs, bs)
		if !bestSet || math.Abs(z) > math.Abs(best.z) {
			best = obsSeriesCandidate{label: label, z: z, delta: cs.mean - bs.mean, n: min(cs.n, bs.n)}
			bestSet = true
		}
	}
	if bestSet {
		stat.Series = best.label
		stat.Comparable = true
		stat.Delta = best.delta
		stat.Z = best.z
		stat.N = best.n
		stat.Verdict = obsVerdictForZ(best.z)
		return stat
	}
	// Žiadna porovnateľná séria: vyber najpočetnejšiu baseline sériu (tie
	// lexikograficky) len ako nositeľa meranej informácie (n > 0).
	stat.Series = fallbackObsSeries(base, cur, seriesFallback)
	stat.N = stat.BaseSamples
	if stat.N == 0 {
		stat.N = stat.CurSamples
	}
	return stat
}

// obsSeriesCandidate — vnútorný kandidát výberu (label + štatistiky).
type obsSeriesCandidate struct {
	label string
	z     float64
	delta float64
	n     int
}

// compareObsBaselineLoki — loki vetva: agregátny počet riadkov (render nemá
// stream identitu), Poisson z nad rovnakými dĺžkami okien.
func compareObsBaselineLoki(curText, baseText, seriesFallback string) ObsBaselineStat {
	nCur := countObsLines(curText)
	nBase := countObsLines(baseText)
	stat := ObsBaselineStat{
		Series:      seriesFallback,
		Verdict:     ObsBaselineVerdictNone,
		BaseSamples: nBase,
		CurSamples:  nCur,
		N:           nCur + nBase,
	}
	if nCur+nBase < obsBaselineLokiMinSupport {
		return stat
	}
	z := float64(nCur-nBase) / math.Sqrt(float64(nCur+nBase))
	stat.Comparable = true
	stat.Delta = float64(nCur - nBase)
	stat.Z = z
	stat.Verdict = obsVerdictForZ(z)
	return stat
}

// obsVerdictForZ — jediné mapovanie |z| na hint (hypothesis-agnostic):
// |z| >= 3 = meraný stav sa líši od kontrolného okna (COUNTER), inak SUPPORT.
func obsVerdictForZ(z float64) string {
	if math.Abs(z) >= obsBaselineZThreshold {
		return ObsBaselineVerdictCounter
	}
	return ObsBaselineVerdictSupport
}

// obsWelchZ — Welch z dvoch nezávislých agregácií; nulová smerodajná chyba
// nemá definovaný podiel → 0 (deterministicky, bez delenia nulou).
func obsWelchZ(cur, base obsSummary) float64 {
	denom := math.Sqrt(cur.variance/float64(cur.n) + base.variance/float64(base.n))
	if denom == 0 || math.IsNaN(denom) || math.IsInf(denom, 0) {
		return 0
	}
	return (cur.mean - base.mean) / denom
}

// summarizeObsSeries — pozorovania série → mean + výberový rozptyl (n-1) + n.
// Counter: per-krok normalizované prírastky (rate); reset countera (pokles) sa
// preskočí. Gauge: samotné hodnoty.
func summarizeObsSeries(samples []obsPromSample, counter bool) obsSummary {
	return obsSummarizeValues(obsSeriesValues(samples, counter))
}

// obsSeriesValues — pozorovania série: gauge = hodnoty, counter = rate medzi
// susednými vzorkami (nekladný dt alebo pokles = reset → krok sa preskočí).
func obsSeriesValues(samples []obsPromSample, counter bool) []float64 {
	if !counter {
		vals := make([]float64, 0, len(samples))
		for _, s := range samples {
			vals = append(vals, s.value)
		}
		return vals
	}
	vals := make([]float64, 0, len(samples))
	for i := 1; i < len(samples); i++ {
		dt := samples[i].ts.Sub(samples[i-1].ts).Seconds()
		dv := samples[i].value - samples[i-1].value
		if dt <= 0 || dv < 0 {
			continue
		}
		vals = append(vals, dv/dt)
	}
	return vals
}

// obsSummarizeValues — mean + výberový rozptyl (n-1); prázdny vstup → n=0.
func obsSummarizeValues(vals []float64) obsSummary {
	out := obsSummary{n: len(vals)}
	if out.n == 0 {
		return out
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	out.mean = sum / float64(out.n)
	if out.n < 2 {
		return out
	}
	ss := 0.0
	for _, v := range vals {
		ss += (v - out.mean) * (v - out.mean)
	}
	out.variance = ss / float64(out.n-1)
	return out
}

// parsePromObsSeries — renderované prom riadky "ts | hodnota | labels" na mapu
// label set → vzorky (zoradené podľa času). Neplatné riadky/vzorky sa
// preskakujú (rovnaká tolerancia ako parser renderu).
func parsePromObsSeries(text string) map[string][]obsPromSample {
	out := make(map[string][]obsPromSample)
	for _, line := range strings.Split(text, "\n") {
		parts := strings.SplitN(strings.TrimSuffix(line, "\r"), obsSep, 3)
		if len(parts) < 2 {
			continue
		}
		ts, terr := time.Parse(time.RFC3339Nano, parts[0])
		if terr != nil {
			continue
		}
		value, verr := strconv.ParseFloat(parts[1], 64)
		if verr != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		labels := ""
		if len(parts) == 3 {
			labels = parts[2]
		}
		out[labels] = append(out[labels], obsPromSample{ts: ts, value: value})
	}
	for label := range out {
		sort.Slice(out[label], func(i, j int) bool { return out[label][i].ts.Before(out[label][j].ts) })
	}
	return out
}

// countPromSamples — súčet vzoriek všetkých sérií.
func countPromSamples(series map[string][]obsPromSample) int {
	total := 0
	for _, samples := range series {
		total += len(samples)
	}
	return total
}

// countObsLines — počet neprázdnych renderovaných riadkov (loki agregát).
func countObsLines(text string) int {
	total := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			total++
		}
	}
	return total
}

// unionObsSeries — zjednotenie label setov oboch okien, lexikograficky.
func unionObsSeries(cur, base map[string][]obsPromSample) []string {
	seen := make(map[string]struct{}, len(cur)+len(base))
	for label := range cur {
		seen[label] = struct{}{}
	}
	for label := range base {
		seen[label] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for label := range seen {
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

// obsCounterMetric — counter detekcia z label setu: `__name__` je pri
// deterministickom renderi (abecedné kľúče) vždy prvý kľúč.
func obsCounterMetric(labels string) bool {
	name, ok := strings.CutPrefix(labels, "__name__=")
	if !ok {
		return false
	}
	if i := strings.IndexByte(name, ','); i >= 0 {
		name = name[:i]
	}
	for _, suffix := range obsCounterSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// fallbackObsSeries — najpočetnejšia baseline séria (tie lexikograficky), inak
// najpočetnejšia aktuálna; bez sérií → seriesFallback (query).
func fallbackObsSeries(base, cur map[string][]obsPromSample, seriesFallback string) string {
	if label, ok := mostPopulousObsSeries(base); ok {
		return label
	}
	if label, ok := mostPopulousObsSeries(cur); ok {
		return label
	}
	return seriesFallback
}

// mostPopulousObsSeries — max počet vzoriek, tie lexikograficky prvý label.
func mostPopulousObsSeries(series map[string][]obsPromSample) (string, bool) {
	labels := make([]string, 0, len(series))
	for label := range series {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	best, bestN := "", 0
	for _, label := range labels {
		if len(series[label]) > bestN {
			best, bestN = label, len(series[label])
		}
	}
	return best, bestN > 0
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
