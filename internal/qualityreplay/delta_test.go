package qualityreplay

import (
	"context"
	"testing"
)

func fp(v float64) *float64 { return &v }

// TestCompareDelta — zmena hodnôt, null na oboch stranách ostáva null
// (neporovnateľné), diff = new - old.
func TestCompareDelta(t *testing.T) {
	cur := MetricsFile{
		SchemaVersion: MetricsSchemaVersion,
		CorpusDigest:  "digest-new",
		Metrics: Metrics{
			M1a: Metric{Name: "citation_integrity", Value: fp(0.9), Numerator: 9, Denominator: 10, Status: StatusOK},
			M2:  Metric{Name: "recall_provable", Value: nil, Status: StatusAwaitingArbitration},
			M5:  Metric{Name: "degraded_share", Value: fp(0.25), Numerator: 1, Denominator: 4, Status: StatusOK},
		},
	}
	base := MetricsFile{
		SchemaVersion: MetricsSchemaVersion,
		CorpusDigest:  "digest-old",
		Metrics: Metrics{
			M1a: Metric{Name: "citation_integrity", Value: fp(1.0), Numerator: 10, Denominator: 10, Status: StatusOK},
			M2:  Metric{Name: "recall_provable", Value: nil, Status: StatusAwaitingArbitration},
			M5:  Metric{Name: "degraded_share", Value: fp(0.25), Numerator: 1, Denominator: 4, Status: StatusOK},
		},
	}
	d := Compare(cur, base)
	if d.CorpusDigestMatches {
		t.Fatalf("digesty sa líšia, CorpusDigestMatches musí byť false")
	}
	if len(d.Entries) != 11 {
		t.Fatalf("entries = %d, chcem 11 (celý set m1a..m10)", len(d.Entries))
	}
	byName := make(map[string]DeltaEntry, len(d.Entries))
	for _, e := range d.Entries {
		byName[e.Name] = e
	}
	if e := byName["citation_integrity"]; e.Diff == nil || *e.Diff > -0.0999 || *e.Diff < -0.1001 {
		t.Fatalf("M1a diff = %v, chcem -0.1", e.Diff)
	}
	if e := byName["recall_provable"]; e.Old != nil || e.New != nil || e.Diff != nil {
		t.Fatalf("null musí ostať null: %+v", e)
	}
	if e := byName["degraded_share"]; e.Diff == nil || *e.Diff != 0 {
		t.Fatalf("nezmenená metrika má diff 0, dostal %v", e.Diff)
	}
	// neprítomná metrika v baseline → old null
	if e := byName["multi_survivor_share"]; e.New != nil || e.Old != nil {
		t.Fatalf("metrika bez hodnôt musí byť null/null: %+v", e)
	}
}

// TestDeltaMarkdownDeterministic — dva behy dávajú identický markdown; pri
// nezhode digestov nesie varovanie.
func TestDeltaMarkdownDeterministic(t *testing.T) {
	cur := MetricsFile{CorpusDigest: "a", Metrics: Metrics{M1a: Metric{Name: "citation_integrity", Value: fp(0.5)}}}
	base := MetricsFile{CorpusDigest: "b", Metrics: Metrics{M1a: Metric{Name: "citation_integrity", Value: fp(1.0)}}}
	first := Compare(cur, base).Markdown()
	second := Compare(cur, base).Markdown()
	if first != second {
		t.Fatalf("markdown nie je deterministický")
	}
	if !contains(first, "MISMATCH") {
		t.Fatalf("markdown musí varovať pri nezhode digestu:\n%s", first)
	}
	same := Compare(cur, cur)
	if !contains(same.Markdown(), "(match)") {
		t.Fatalf("zhoda digestov musí byť označená")
	}
}

// TestMetricsFileTableStable — konzolová tabuľka obsahuje všetky metriky v
// kanonickom poradí a je stabilná.
func TestMetricsFileTableStable(t *testing.T) {
	c, err := LoadCorpus("testdata/mini")
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	res, err := c.Replay(context.Background())
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	f := c.MetricsFile(res)
	first, second := f.Table(), f.Table()
	if first != second {
		t.Fatalf("tabuľka nie je stabilná")
	}
	for _, name := range []string{"citation_integrity", "proven_validity", "completion", "verifier_citation_compliance"} {
		if !contains(first, name) {
			t.Fatalf("tabuľka neobsahuje %s:\n%s", name, first)
		}
	}
	// deterministický JSON: dva marshaly tej istej štruktúry sú identické
	a, err := MarshalMetricsFile(f)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	b, err := MarshalMetricsFile(f)
	if err != nil {
		t.Fatalf("marshal #2: %v", err)
	}
	if string(a) != string(b) {
		t.Fatalf("metrics.json nie je stabilný")
	}
	if a[len(a)-1] != '\n' {
		t.Fatalf("metrics.json musí končiť newline")
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
