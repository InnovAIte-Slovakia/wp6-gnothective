package qualityreplay

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// DeltaSchemaVersion — verzia formátu metrics_delta.json.
const DeltaSchemaVersion = 1

// DeltaEntry — zmena jednej metriky voči baseline. Old/New/Diff sú *float64,
// aby null (N/A) ostal null a neporovnával sa ako 0.
type DeltaEntry struct {
	Name string   `json:"name"`
	Old  *float64 `json:"old"`
	New  *float64 `json:"new"`
	Diff *float64 `json:"diff"`
}

// Delta — porovnanie aktuálneho merania voči baseline (AK-2: CI delta pred
// merge na gate/prompt MR). Determinizmus: entries v kanonickom poradí.
type Delta struct {
	SchemaVersion        int          `json:"schema_version"`
	CorpusDigest         string       `json:"corpus_digest"`
	BaselineCorpusDigest string       `json:"baseline_corpus_digest"`
	CorpusDigestMatches  bool         `json:"corpus_digest_matches"`
	Entries              []DeltaEntry `json:"entries"`
}

// Compare — porovná aktuálne metrics.json s baseline. Metriky, ktoré baseline
// neobsahuje (staršia verzia), sa berú ako null old. Poradie = current.
func Compare(current, baseline MetricsFile) Delta {
	d := Delta{
		SchemaVersion:        DeltaSchemaVersion,
		CorpusDigest:         current.CorpusDigest,
		BaselineCorpusDigest: baseline.CorpusDigest,
		CorpusDigestMatches:  current.CorpusDigest == baseline.CorpusDigest,
		Entries:              make([]DeltaEntry, 0, 11),
	}
	baseByName := make(map[string]Metric, 11)
	for _, m := range baseline.Metrics.Ordered() {
		baseByName[m.Name] = m
	}
	for _, m := range current.Metrics.Ordered() {
		old := baseByName[m.Name].Value
		d.Entries = append(d.Entries, DeltaEntry{
			Name: m.Name,
			Old:  old,
			New:  m.Value,
			Diff: diffPtr(m.Value, old),
		})
	}
	return d
}

// diffPtr — new - old; null na ktorejkoľvek strane = null (neporovnateľné).
func diffPtr(newV, oldV *float64) *float64 {
	if newV == nil || oldV == nil {
		return nil
	}
	v := *newV - *oldV
	return &v
}

// Markdown — ľudská delta tabuľka (deterministická; žiadny čas behu).
// Zmeny sú zoradené podľa |diff| klesajúco, potom podľa mena — najväčšia
// regresia/ zlepšenie prvé, ale stabilne.
func (d Delta) Markdown() string {
	var b strings.Builder
	b.WriteString("# Citation quality delta (ER-28, issue #207)\n\n")
	fmt.Fprintf(&b, "corpus_digest: `%s`\n", d.CorpusDigest)
	fmt.Fprintf(&b, "baseline_digest: `%s`", d.BaselineCorpusDigest)
	if d.CorpusDigestMatches {
		b.WriteString(" (match)\n\n")
	} else {
		b.WriteString(" (MISMATCH — baseline je z inej verzie korpusu)\n\n")
	}
	b.WriteString("| metric | old | new | diff |\n|---|---|---|---|\n")
	entries := append([]DeltaEntry(nil), d.Entries...)
	sort.SliceStable(entries, func(i, j int) bool {
		return absDiff(entries[i].Diff) > absDiff(entries[j].Diff)
	})
	for _, e := range entries {
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", e.Name, fmtMetricValue(e.Old), fmtMetricValue(e.New), fmtDiff(e.Diff))
	}
	return b.String()
}

func absDiff(v *float64) float64 {
	if v == nil {
		return -1
	}
	if *v < 0 {
		return -*v
	}
	return *v
}

func fmtMetricValue(v *float64) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.4f", *v)
}

func fmtDiff(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%+.4f", *v)
}

// Table — konzolová tabuľka metrík (stdout subcommanda).
func (f MetricsFile) Table() string {
	var b strings.Builder
	fmt.Fprintf(&b, "corpus_digest %s\n", f.CorpusDigest)
	fmt.Fprintf(&b, "freeze_ts     %s\n\n", f.FreezeTS)
	b.WriteString("metric                          value    num/den     status                note\n")
	for _, m := range f.Metrics.Ordered() {
		fmt.Fprintf(&b, "%-30s %7s %6d/%-5d %-21s %s\n",
			m.Name, fmtMetricValue(m.Value), m.Numerator, m.Denominator, m.Status, m.Note)
	}
	return b.String()
}

// MarshalMetricsFile — bajtovo stabilný JSON metrics.json (2-space indent +
// trailing newline), aby sa dal verzovať ako baseline bez šumu.
func MarshalMetricsFile(f MetricsFile) ([]byte, error) {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// MarshalDelta — bajtovo stabilný JSON delty.
func MarshalDelta(d Delta) ([]byte, error) {
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
