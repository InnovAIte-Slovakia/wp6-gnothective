// Unit testy evaluačnej logiky invariants checkera (review finding)
// ratchet trip bez waiveru, platný waiver, expirovaný waiver, cap neprebitý
// waiverom, validácia baseline súboru a meranie na reálnom strome.
package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// testBaseline — syntetický baseline (všetky metriky prítomné, bez capov).
func testBaseline() baselineFile {
	return baselineFile{
		Schema: 1,
		Metrics: map[string]metricBaseline{
			metricPromptBytes:    {Value: 1000, Cap: 2000},
			metricManifestBytes:  {Value: 500, Cap: 600},
			metricReasonMarkers:  {Value: 40},
			metricDecisionPoints: {Value: 300},
			metricStatusMutators: {Value: 3},
		},
	}
}

// testMeasurements — namerané hodnoty presne na baseline.
func testMeasurements() []measurement {
	return []measurement{
		{Metric: metricPromptBytes, Value: 1000},
		{Metric: metricManifestBytes, Value: 500},
		{Metric: metricReasonMarkers, Value: 40},
		{Metric: metricDecisionPoints, Value: 300},
		{Metric: metricStatusMutators, Value: 3},
	}
}

// testToday — fixný evaluačný deň (determinizmus waiver testov).
func testToday() time.Time {
	return time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
}

// TestEvaluate_RatchetTripWithoutWaiver — rast metriky bez waiveru = porušenie.
func TestEvaluate_RatchetTripWithoutWaiver(t *testing.T) {
	ms := testMeasurements()
	ms[2].Value = 41 // reason_markers +1
	_, violations, err := evaluate(ms, testBaseline(), testToday())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(violations) != 1 || !strings.Contains(violations[0], metricReasonMarkers) {
		t.Fatalf("čakám 1 porušenie reason_markers, dostal %v", violations)
	}
	if !strings.Contains(violations[0], "ratchet") {
		t.Fatalf("porušenie nemá ratchet kontext: %q", violations[0])
	}
}

// TestEvaluate_ValidWaiver — platný waiver (issue > 0, neexpirovaný) = pass.
func TestEvaluate_ValidWaiver(t *testing.T) {
	base := testBaseline()
	base.Waivers = []waiver{{Metric: metricReasonMarkers, Issue: 268, Expires: "2026-12-31", Reason: "test"}}
	ms := testMeasurements()
	ms[2].Value = 41
	applied, violations, err := evaluate(ms, base, testToday())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(violations) != 0 {
		t.Fatalf("platný waiver nesmie produkovať porušenie, dostal %v", violations)
	}
	if len(applied) != 1 || !strings.Contains(applied[0], "#268") {
		t.Fatalf("waiver sa nemá zaznamenať v applied: %v", applied)
	}
}

// TestEvaluate_ExpiredWaiver — expirovaný waiver = porušenie.
func TestEvaluate_ExpiredWaiver(t *testing.T) {
	base := testBaseline()
	base.Waivers = []waiver{{Metric: metricDecisionPoints, Issue: 268, Expires: "2026-11-01"}}
	ms := testMeasurements()
	ms[3].Value = 301
	_, violations, err := evaluate(ms, base, testToday())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(violations) != 1 || !strings.Contains(violations[0], "expiroval") {
		t.Fatalf("čakám expirovaný waiver, dostal %v", violations)
	}
}

// TestEvaluate_CapBeatsWaiver — hard cap neprebíja ani platný waiver.
func TestEvaluate_CapBeatsWaiver(t *testing.T) {
	base := testBaseline()
	base.Waivers = []waiver{{Metric: metricPromptBytes, Issue: 268, Expires: "2026-12-31"}}
	ms := testMeasurements()
	ms[0].Value = 2001 // > cap 2000
	_, violations, err := evaluate(ms, base, testToday())
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(violations) != 1 || !strings.Contains(violations[0], "hard cap") {
		t.Fatalf("čakám hard cap porušenie, dostal %v", violations)
	}
}

// TestValidateBaseline_RejectsBrokenConfig — fail-loud na typo a zlé waivery.
func TestValidateBaseline_RejectsBrokenConfig(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*baselineFile)
	}{
		{"unknown metric", func(b *baselineFile) { b.Metrics["typo_metric"] = metricBaseline{Value: 1} }},
		{"missing metric", func(b *baselineFile) { delete(b.Metrics, metricStatusMutators) }},
		{"waiver issue zero", func(b *baselineFile) { b.Waivers = []waiver{{Metric: metricPromptBytes, Expires: "2026-12-31"}} }},
		{"waiver bad date", func(b *baselineFile) {
			b.Waivers = []waiver{{Metric: metricPromptBytes, Issue: 1, Expires: "31.12.2026"}}
		}},
		{"baseline above cap", func(b *baselineFile) { b.Metrics[metricPromptBytes] = metricBaseline{Value: 2001, Cap: 2000} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := testBaseline()
			tc.mod(&base)
			if err := validateBaseline(base); err == nil {
				t.Fatalf("validateBaseline prešla, čakám chybu (%s)", tc.name)
			}
		})
	}
}

// TestMeasureAll_RealTree — meranie na reálnom strome (parse + importy) dáva
// deterministické kladné hodnoty; dva behy musia byť identické.
func TestMeasureAll_RealTree(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatalf("runtime.Caller zlyhal")
	}
	root := filepath.Join(filepath.Dir(thisFile), "..", "..")
	first, err := measureAll(root)
	if err != nil {
		t.Fatalf("measureAll: %v", err)
	}
	second, err := measureAll(root)
	if err != nil {
		t.Fatalf("measureAll (druhý beh): %v", err)
	}
	if len(first) != len(metricOrder) {
		t.Fatalf("merania = %d, čakám %d", len(first), len(metricOrder))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("nedeterministické meranie %q: %d != %d", first[i].Metric, first[i].Value, second[i].Value)
		}
		if first[i].Value <= 0 {
			t.Fatalf("metrika %q má nekladnú hodnotu %d", first[i].Metric, first[i].Value)
		}
	}
}

// repoRoot — koreň repozitára odvodený z cesty testovacieho súboru.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatalf("runtime.Caller zlyhal")
	}
	return filepath.Join(filepath.Dir(thisFile), "..", "..")
}

// TestRun_CommittedBaselineGreen — reálny strom + commitnutý baseline = exit 0.
func TestRun_CommittedBaselineGreen(t *testing.T) {
	var buf strings.Builder
	if code := run(&buf, repoRoot(t), filepath.Join("ci", "invariants", "baseline.json"), false, "2026-11-08"); code != 0 {
		t.Fatalf("checker na commitnutom baseline exit=%d, čakám 0 (out=%s)", code, buf.String())
	}
	if !strings.Contains(buf.String(), "OK:") {
		t.Fatalf("výstup nemá OK riadok: %s", buf.String())
	}
}

// TestRun_PrintMode — -print vypíše merania bez baseline a skončí 0.
func TestRun_PrintMode(t *testing.T) {
	var buf strings.Builder
	if code := run(&buf, repoRoot(t), filepath.Join("ci", "invariants", "baseline.json"), true, "2026-11-08"); code != 0 {
		t.Fatalf("print mode exit=%d, čakám 0 (out=%s)", code, buf.String())
	}
	if !strings.Contains(buf.String(), metricPromptBytes) {
		t.Fatalf("print mode nevypísal metriky: %s", buf.String())
	}
}

// TestRun_RatchetTrippedExitCode — znížená baseline (absolútna cesta) = exit 1.
func TestRun_RatchetTrippedExitCode(t *testing.T) {
	base := testBaseline()
	base.Metrics[metricDecisionPoints] = metricBaseline{Value: 1}
	data, err := json.Marshal(base)
	if err != nil {
		t.Fatalf("marshal baseline: %v", err)
	}
	path := filepath.Join(t.TempDir(), "baseline.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write baseline: %v", err)
	}
	var buf strings.Builder
	if code := run(&buf, repoRoot(t), path, false, "2026-11-08"); code != 1 {
		t.Fatalf("ratchet trip exit=%d, čakám 1 (out=%s)", code, buf.String())
	}
	if !strings.Contains(buf.String(), "FAIL:") {
		t.Fatalf("výstup nemá FAIL riadok: %s", buf.String())
	}
}

// TestRun_BadBaselineExitCode — nečitateľná baseline = exit 2.
func TestRun_BadBaselineExitCode(t *testing.T) {
	var buf strings.Builder
	if code := run(&buf, repoRoot(t), filepath.Join(t.TempDir(), "missing.json"), false, "2026-11-08"); code != 2 {
		t.Fatalf("chýbajúca baseline exit=%d, čakám 2 (out=%s)", code, buf.String())
	}
}

// TestResolveToday — default = dnešná UTC polnoc; flag sa parsuje; zlý formát = chyba.
func TestResolveToday(t *testing.T) {
	got, err := resolveToday("2026-11-08")
	if err != nil || !got.Equal(testToday()) {
		t.Fatalf("resolveToday(2026-11-08) = %v, %v", got, err)
	}
	if _, err := resolveToday("08.11.2026"); err == nil {
		t.Fatalf("resolveToday prijalo neplatný formát")
	}
	now, err := resolveToday("")
	if err != nil || now.Hour() != 0 || now.Minute() != 0 || now.Second() != 0 {
		t.Fatalf("default resolveToday nie je polnoc UTC: %v, %v", now, err)
	}
}

// TestLoadBaseline_RejectsUnknownField — typo pole v JSON = chyba (fail-loud).
func TestLoadBaseline_RejectsUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	body := `{"schema":1,"metrics":{},"typo_field":true}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := loadBaseline(path); err == nil {
		t.Fatalf("loadBaseline prijala neznáme pole")
	}
}

// TestResolvePath — relatívna cesta sa viaže na root, absolútna ostáva.
func TestResolvePath(t *testing.T) {
	if got := resolvePath("/repo", "ci/invariants/baseline.json"); got != filepath.Join("/repo", "ci", "invariants", "baseline.json") {
		t.Fatalf("resolvePath relatívna = %q", got)
	}
	if got := resolvePath("/repo", "/tmp/x.json"); got != "/tmp/x.json" {
		t.Fatalf("resolvePath absolútna = %q", got)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
