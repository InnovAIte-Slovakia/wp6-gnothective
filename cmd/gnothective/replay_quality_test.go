package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestReplayQualityCmdMini — smoke test subcommanda nad syntetickým mini
// korpusom: exit 0, tabuľka metrík na stdout, metrics.json zapísaný a pri
// dvoch behoch bajtovo identický (determinizmus výstupu).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertions realigned to the English replay summary "replay: N investigations, M claims" and the "written:" path marker emitted by replay_quality.go).
func TestReplayQualityCmdMini(t *testing.T) {
	corpus := filepath.Join("..", "..", "internal", "qualityreplay", "testdata", "mini")
	if _, err := os.Stat(filepath.Join(corpus, "manifest.json")); err != nil {
		t.Fatalf("mini korpus chyba: %v", err)
	}
	first := runCmd(t, corpus, "", "")
	if !strings.Contains(first, "citation_integrity") || !strings.Contains(first, "proven_validity") {
		t.Fatalf("stdout neobsahuje metriky:\n%s", first)
	}
	if !strings.Contains(first, "replay: 6 investigations, 4 claims") {
		t.Fatalf("stdout neobsahuje replay suhrn:\n%s", first)
	}
	second := runCmd(t, corpus, "", "")
	if first != second {
		t.Fatalf("stdout subcommanda nie je stabilny")
	}
}

// TestReplayQualityCmdOutAndDelta — --out zapíše metrics.json; druhé spustenie
// s --baseline vypíše deltu a zapíše metrics_delta.json + .md.
func TestReplayQualityCmdOutAndDelta(t *testing.T) {
	corpus := filepath.Join("..", "..", "internal", "qualityreplay", "testdata", "mini")
	outA := t.TempDir()
	if code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", corpus, "--out", outA}, new(bytes.Buffer), new(bytes.Buffer)); code != 0 {
		t.Fatalf("exit code = %d, chcem 0", code)
	}
	metricsA, err := os.ReadFile(filepath.Join(outA, "metrics.json"))
	if err != nil {
		t.Fatalf("metrics.json: %v", err)
	}
	if len(metricsA) == 0 || metricsA[len(metricsA)-1] != '\n' {
		t.Fatalf("metrics.json musí končiť newline")
	}

	outB := t.TempDir()
	stdout := new(bytes.Buffer)
	code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", corpus, "--out", outB, "--baseline", filepath.Join(outA, "metrics.json")},
		stdout, new(bytes.Buffer))
	if code != 0 {
		t.Fatalf("exit code s baseline = %d", code)
	}
	metricsB, err := os.ReadFile(filepath.Join(outB, "metrics.json"))
	if err != nil {
		t.Fatalf("metrics.json B: %v", err)
	}
	if !bytes.Equal(metricsA, metricsB) {
		t.Fatalf("metrics.json nie je stabilný medzi behmi")
	}
	if _, err := os.Stat(filepath.Join(outB, "metrics_delta.json")); err != nil {
		t.Fatalf("metrics_delta.json chyba: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(outB, "metrics_delta.md"))
	if err != nil {
		t.Fatalf("metrics_delta.md chyba: %v", err)
	}
	if !strings.Contains(string(md), "citation_integrity") {
		t.Fatalf("delta markdown neobsahuje metriku:\n%s", md)
	}
	if !strings.Contains(stdout.String(), "(match)") {
		t.Fatalf("delta voči sebe musí hlásiť zhodu digestu")
	}
}

// TestReplayQualityCmdBadArgs — neznámy argument = exit 2, chýbajúci korpus = 1.
func TestReplayQualityCmdBadArgs(t *testing.T) {
	if code := runReplayQualityCmdIO(context.Background(), []string{"--nonsense"}, new(bytes.Buffer), new(bytes.Buffer)); code != 2 {
		t.Fatalf("neznámy flag: exit = %d, chcem 2", code)
	}
	if code := runReplayQualityCmdIO(context.Background(), []string{"extra"}, new(bytes.Buffer), new(bytes.Buffer)); code != 2 {
		t.Fatalf("pozičný argument: exit = %d, chcem 2", code)
	}
	if code := runReplayQualityCmdIO(context.Background(), []string{"--corpus", t.TempDir()}, new(bytes.Buffer), new(bytes.Buffer)); code != 1 {
		t.Fatalf("chýbajúci korpus: exit = %d, chcem 1", code)
	}
}

// TestReplayQualityCmdCycleReport — --prev-cycle zapíše cycle_report.md do
// --out (vrátane baseline delty pri --baseline), dva behy sú bajtovo identické,
// staršia schéma prev-cycle nespadne a baseline-only beh report NEEMITUJE
// (back-compat metrics_delta.md).
func TestReplayQualityCmdCycleReport(t *testing.T) {
	corpus := filepath.Join("..", "..", "internal", "qualityreplay", "testdata", "mini")
	baseDir := t.TempDir()
	if code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", corpus, "--out", baseDir}, new(bytes.Buffer), new(bytes.Buffer)); code != 0 {
		t.Fatalf("priprava metrics.json: exit = %d", code)
	}
	prevPath := filepath.Join(baseDir, "metrics.json")

	args := []string{"--corpus", corpus, "--baseline", prevPath, "--prev-cycle", prevPath, "--out", t.TempDir()}
	first := runCycleReport(t, args)
	reportPath := filepath.Join(args[len(args)-1], "cycle_report.md")
	reportA, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("cycle_report.md chyba: %v", err)
	}
	for _, want := range []string{
		"# Citation quality cycle report (ER-28, issue #207)",
		"baseline_digest:", "prev_cycle_digest:",
		"| metric | value | num/den | status | Δ baseline | Δ prev-cycle | note |",
		"## M8 — elimination_integrity: INV-02 violations",
		"## M9 — multi_survivor_share: root_cause_status distribution",
		"## M10 — verifier_citation_compliance: citation_failures kind distribution",
	} {
		if !strings.Contains(string(reportA), want) {
			t.Fatalf("cycle_report.md neobsahuje %q:\n%s", want, reportA)
		}
	}
	if !strings.Contains(first, "written: "+reportPath) {
		t.Fatalf("stdout nehlási zapísaný report:\n%s", first)
	}

	second := runCycleReport(t, args)
	reportB, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("cycle_report.md po druhom behu: %v", err)
	}
	if !bytes.Equal(reportA, reportB) {
		t.Fatalf("cycle_report.md nie je medzi behmi bajtovo identický")
	}
	if first != second {
		t.Fatalf("stdout reportu nie je stabilný medzi behmi")
	}
}

// TestReplayQualityCmdCycleReportOlderSchema — prev-cycle metrics.json bez
// IMPL-1 detail polí (staršia schéma) = exit 0, detail sekcie "—"; bez
// --baseline sa delta súbory NEEMITUJÚ (správanie --baseline ostáva nezmenené).
func TestReplayQualityCmdCycleReportOlderSchema(t *testing.T) {
	corpus := filepath.Join("..", "..", "internal", "qualityreplay", "testdata", "mini")
	oldPath := filepath.Join(t.TempDir(), "old-metrics.json")
	oldJSON := `{"schema_version":1,"corpus_digest":"old-digest","freeze_ts":"2026-01-01T00:00:00Z",` +
		`"metrics":{"m1a":{"name":"citation_integrity","value":0.5,"numerator":1,"denominator":2,"status":"ok","note":"legacy"}}}`
	if err := os.WriteFile(oldPath, []byte(oldJSON), 0o600); err != nil {
		t.Fatalf("zapis stary metrics.json: %v", err)
	}
	outDir := t.TempDir()
	stdout := runCycleReport(t, []string{"--corpus", corpus, "--prev-cycle", oldPath, "--out", outDir})
	report, err := os.ReadFile(filepath.Join(outDir, "cycle_report.md"))
	if err != nil {
		t.Fatalf("cycle_report.md chyba: %v", err)
	}
	for _, want := range []string{
		"baseline_digest: — (absent)",
		"prev_cycle_digest: `old-digest` (MISMATCH",
		"| mini-proven-multisurvivor | h-ms3 |",
	} {
		if !strings.Contains(string(report), want) {
			t.Fatalf("report starej schémy neobsahuje %q:\n%s", want, report)
		}
	}
	if _, err := os.Stat(filepath.Join(outDir, "metrics_delta.md")); !os.IsNotExist(err) {
		t.Fatalf("bez --baseline sa metrics_delta.md nesmie vytvoriť (err=%v)", err)
	}
	if !strings.Contains(stdout, "## Metrics M1a–M10") {
		t.Fatalf("report sa nevypísal na stdout:\n%s", stdout)
	}

	// --prev-cycle bez --out = report len na stdout (žiadny zápis).
	stdoutOnly := runCycleReport(t, []string{"--corpus", corpus, "--prev-cycle", oldPath})
	if !strings.Contains(stdoutOnly, "## Metrics M1a–M10") {
		t.Fatalf("stdout-only report chýba:\n%s", stdoutOnly)
	}

	// Neexistujúci prev-cycle = exit 1 (fail-loud).
	if code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", corpus, "--prev-cycle", filepath.Join(t.TempDir(), "missing.json"), "--out", t.TempDir()},
		new(bytes.Buffer), new(bytes.Buffer)); code != 1 {
		t.Fatalf("chýbajúci prev-cycle: exit = %d, chcem 1", code)
	}
}

// TestReplayQualityCmdNoCycleReportWithoutPrev — --baseline bez --prev-cycle
// nesmie vytvoriť cycle_report.md (S-M1/S-M2 výstup ostáva bez nových súborov).
func TestReplayQualityCmdNoCycleReportWithoutPrev(t *testing.T) {
	corpus := filepath.Join("..", "..", "internal", "qualityreplay", "testdata", "mini")
	baseDir := t.TempDir()
	if code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", corpus, "--out", baseDir}, new(bytes.Buffer), new(bytes.Buffer)); code != 0 {
		t.Fatalf("priprava metrics.json: exit = %d", code)
	}
	outDir := t.TempDir()
	if code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", corpus, "--baseline", filepath.Join(baseDir, "metrics.json"), "--out", outDir},
		new(bytes.Buffer), new(bytes.Buffer)); code != 0 {
		t.Fatalf("exit = %d, chcem 0", code)
	}
	if _, err := os.Stat(filepath.Join(outDir, "cycle_report.md")); !os.IsNotExist(err) {
		t.Fatalf("cycle_report.md sa nesmie vytvoriť bez --prev-cycle (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "metrics_delta.md")); err != nil {
		t.Fatalf("metrics_delta.md chýba: %v", err)
	}
}

// runCycleReport — spustí subcommand s danými args a vráti stdout (exit 0).
// DSN sa pinuje na prázdno: testy zostávajú hermetické aj keď má shell
// nastavenú GNOT_DATABASE_URL (hydratácia je opt-in, review finding).
func runCycleReport(t *testing.T, args []string) string {
	t.Helper()
	t.Setenv(store.EnvDatabaseURL, "")
	stdout := new(bytes.Buffer)
	if code := runReplayQualityCmdIO(context.Background(), args, stdout, new(bytes.Buffer)); code != 0 {
		t.Fatalf("exit code = %d, chcem 0 (args %v)", code, args)
	}
	return stdout.String()
}

// runCmd — spustí subcommand a vráti stdout (DSN pinutá na prázdno, viď vyššie).
func runCmd(t *testing.T, corpus, baseline, out string) string {
	t.Helper()
	t.Setenv(store.EnvDatabaseURL, "")
	args := []string{"--corpus", corpus}
	if baseline != "" {
		args = append(args, "--baseline", baseline)
	}
	if out != "" {
		args = append(args, "--out", out)
	}
	stdout := new(bytes.Buffer)
	if code := runReplayQualityCmdIO(context.Background(), args, stdout, new(bytes.Buffer)); code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	return stdout.String()
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
