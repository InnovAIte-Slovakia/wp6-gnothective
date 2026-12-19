package main

// replay-quality — deterministický replay zmrazeného korpusu a výpočet metrík
// kvality M1a–M10 (review finding, S-M1).
//
// PREČO: zmena gate/prompt správania sa musí dať zmerať PRED merge na tom
// istom korpuse, na akom bola meraná baseline (AK-2). Replay nepotrebuje DB
// ani sieť — vstupom je verzovaný korpus s SHA-256 manifestом; výstup je
// bajtovo stabilný (žiadny čas behu, žiadne mapy).
//
// Použitie:
//
//	gnothective replay-quality [--corpus DIR] [--baseline FILE] [--prev-cycle FILE] [--out DIR]
//
// Exit kódy: 0 ok / 1 chyba (korpus, IO) / 2 zlý argument.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// subcmdReplayQuality — argv[1] prepínač (vzor retention-run/backfill-hypotheses).
	subcmdReplayQuality = "replay-quality"
	// replayDefaultCorpus — expedovaný syntetický replay set (relatívne k CWD);
	// predvolená hodnota --corpus. Interný tools/claim-audit/golden sa do escrow
	// exportu nikdy nedostane, takže nesmie byť default (work package).
	replayDefaultCorpus = "testdata/replay_synthetic"
	// replayMetricsFile — názov výstupu v --out priecinku.
	replayMetricsFile = "metrics.json"
	// replayDeltaJSONFile / replayDeltaMDFile — delta výstupy pri --baseline.
	replayDeltaJSONFile = "metrics_delta.json"
	replayDeltaMDFile   = "metrics_delta.md"
	// replayCycleReportFile — cyklový report M1a–M10 pri --prev-cycle.
	replayCycleReportFile = "cycle_report.md"
	// replayLabelBaseline / replayLabelPrevCycle — menovky chybových hlášok
	// vstupných metrics.json súborov (S1192: literál raz).
	replayLabelBaseline  = "baseline"
	replayLabelPrevCycle = "prev-cycle"
	// replayErrFmt — jednotný prefix chybových hlášok subcommanda (S1192:
	// rovnaký literál na viacerých miestach = konštanta).
	replayErrFmt = "replay-quality: %v\n"
	// replayHydrateNotFoundNote — žiadny perzistovaný beh pre digest korpusu
	// (review finding): awaiting_arbitration je platný stav, nie chyba.
	replayHydrateNotFoundNote = "no arbitration for digest"
	// replayHydrateMismatchNote — perzistovaný beh patrí inému korpusu; korpus
	// sa nesmel zmeniť (cudzie entries by vyrobili číslo, ktoré mu nepatrí).
	replayHydrateMismatchNote = "arbitration belongs to a different corpus"
	// replayHydrateErrFmt — prefix chýb hydratácie (fail-loud, S1192).
	replayHydrateErrFmt = "replay-quality: hydration: %v\n"
)

// runReplayQualityCmd — telo subcommanda; args = argv[2:]. Návrat = exit kód.
func runReplayQualityCmd(ctx context.Context, args []string) int {
	return runReplayQualityCmdIO(ctx, args, os.Stdout, os.Stderr)
}

// replayFlags — rozparsované prepínače subcommanda.
type replayFlags struct {
	corpusDir     string
	baselinePath  string
	prevCyclePath string
	outDir        string
}

// runReplayQualityCmdIO — testovateľná podoba (explicitné IO toky).
func runReplayQualityCmdIO(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags, code := parseReplayFlags(args, stderr)
	if code != 0 {
		return code
	}
	corpus, err := qualityreplay.LoadCorpus(flags.corpusDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, replayErrFmt, err)
		return 1
	}
	// Hydratácia arbitrážnych entries (review finding) musí byť PRED
	// MetricsFile: M2/M6/M7 čítajú c.Arbitration, nie výsledok replayu.
	if code := hydrateReplayArbitration(ctx, corpus, stdout, stderr); code != 0 {
		return code
	}
	replay, err := corpus.Replay(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "replay-quality: replay: %v\n", err)
		return 1
	}
	current := corpus.MetricsFile(replay)
	_, _ = fmt.Fprint(stdout, current.Table())
	_, _ = fmt.Fprintf(stdout, "\nreplay: %d investigations, %d claims (%d PASS, %d FAIL), gate errors %d, threshold %.2f\n",
		len(replay.Investigations), replay.ClaimsTotal, replay.ClaimsPass, replay.ClaimsFailed,
		replay.GateErrorCount, replay.Threshold)
	if flags.outDir == "" {
		return replayStdoutOnly(flags, current, stdout, stderr)
	}
	return writeReplayOutputs(flags, current, stdout, stderr)
}

// arbitrationHydrationReader — seam pre testy: produkcia číta arbitration
// riadok zo store, testy dosadia fake (žiadna live DB v CLI testoch) —
// rovnaký vzor ako arbitrationDBWriter v arbitrate_db.go.
var arbitrationHydrationReader = getLatestArbitrationForReplay

// hydrateReplayArbitration — voliteľná DB hydratácia arbitrážnych entries pred
// výpočtom metrík (review finding, AK-3: M2/M6/M7 nemajú ostať navždy
// awaiting_arbitration po behu, ktorý reálne prebehol).
//
// DSN: iba GNOT_DATABASE_URL — rovnaká env-only konvencia ako arbitrate
// (DSN na argv by sa dostal do histórie shellu aj zoznamu procesov).
// NENASTAVENÁ DSN = ŽIADNA zmena správania: replay-quality ostáva hermetický
// a bez DB (CI cesta).
//
// Chýbajúci beh pre digest NIE JE chyba: M2/M6/M7 ostávajú awaiting_arbitration
// (honest stav „čaká sa na arbitráž"), exit 0. Chyba čítania alebo neplatné
// entries = fail-loud (exit 1): operátor musí vedieť, že metriky nemajú
// arbitrážnu stopu, namiesto tichého awaiting.
func hydrateReplayArbitration(ctx context.Context, corpus *qualityreplay.Corpus, stdout, stderr io.Writer) int {
	dsn := strings.TrimSpace(os.Getenv(store.EnvDatabaseURL))
	if dsn == "" {
		return 0
	}
	digest := corpus.Digest()
	row, err := arbitrationHydrationReader(ctx, dsn, digest)
	if errors.Is(err, store.ErrNotFound) {
		_, _ = fmt.Fprintf(stdout, "replay-quality: %s %s — M2/M6/M7 remain awaiting_arbitration\n",
			replayHydrateNotFoundNote, digest)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, replayHydrateErrFmt, err)
		return 1
	}
	hydrated, err := corpus.HydrateArbitrationFromRun(row.CorpusDigest, row.Entries)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, replayHydrateErrFmt, err)
		return 1
	}
	if !hydrated.Matched {
		_, _ = fmt.Fprintf(stdout, "replay-quality: %s (digest %s ≠ %s) — M2/M6/M7 remain awaiting_arbitration\n",
			replayHydrateMismatchNote, row.CorpusDigest, digest)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "replay-quality: hydrated arbitration entries: %d (model=%s, actor=%s)\n",
		hydrated.Entries, row.Model, row.Actor)
	return 0
}

// getLatestArbitrationForReplay — najnovší perzistovaný beh pre corpus_digest.
// Pool sa otvára presne ako v arbitrate (store.ConfigFromEnv + DSN override +
// arbitrateDBPoolTimeout): DSN vyhráva nad defaultom z ConfigFromEnv, inak by
// lokálny dev default prekryl skutočný cieľ.
func getLatestArbitrationForReplay(ctx context.Context, dsn, corpusDigest string) (store.ArbitrationRow, error) {
	cfg, err := store.ConfigFromEnv()
	if err != nil {
		return store.ArbitrationRow{}, fmt.Errorf("replay-quality DB: configuration: %w", err)
	}
	cfg.DatabaseURL = dsn
	poolCtx, cancel := context.WithTimeout(ctx, arbitrateDBPoolTimeout)
	defer cancel()
	pool, err := store.NewPool(poolCtx, cfg)
	if err != nil {
		return store.ArbitrationRow{}, fmt.Errorf("replay-quality DB: pool: %w", err)
	}
	defer pool.Close()
	return store.NewRepos(pool).Arbitration.GetLatestArbitration(ctx, corpusDigest)
}

// replayStdoutOnly — bez --out sa nič nezapisuje; --prev-cycle je jediná
// výnimka: report sa vypíše na stdout (analógia "prazdne --out = len stdout").
func replayStdoutOnly(flags replayFlags, current qualityreplay.MetricsFile, stdout, stderr io.Writer) int {
	if flags.prevCyclePath == "" {
		return 0
	}
	baseline, code := loadReplayMetrics(flags.baselinePath, replayLabelBaseline, stderr)
	if code != 0 {
		return code
	}
	prev, code := loadReplayMetrics(flags.prevCyclePath, replayLabelPrevCycle, stderr)
	if code != 0 {
		return code
	}
	_, _ = fmt.Fprint(stdout, "\n"+qualityreplay.CycleReport{
		Current:  current,
		Baseline: baseline,
		Previous: prev,
	}.Markdown())
	return 0
}

// parseReplayFlags — flag parsing; 0 = ok, 2 = zlý argument (vzor iných subcommandov).
func parseReplayFlags(args []string, stderr io.Writer) (replayFlags, int) {
	var flags replayFlags
	fs := flag.NewFlagSet(subcmdReplayQuality, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&flags.corpusDir, "corpus", replayDefaultCorpus, "frozen corpus directory (manifest.json + corpus/; defaults to the shipped synthetic replay set)")
	fs.StringVar(&flags.baselinePath, "baseline", "", "baseline metrics.json for the delta (optional)")
	fs.StringVar(&flags.prevCyclePath, "prev-cycle", "", "metrics.json of the previous cycle for cycle_report.md (optional)")
	fs.StringVar(&flags.outDir, "out", "", "directory for metrics.json (+ delta with --baseline, + cycle_report.md with --prev-cycle); empty = stdout only")
	if err := fs.Parse(args); err != nil {
		return flags, 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "replay-quality: unknown argument %q\n", fs.Arg(0))
		return flags, 2
	}
	return flags, 0
}

// writeReplayOutputs — metrics.json + (pri --baseline) delta json/md +
// (pri --prev-cycle) cycle_report.md do --out.
// 0 = ok, 1 = IO/marshal chyba (fail-loud).
func writeReplayOutputs(flags replayFlags, current qualityreplay.MetricsFile, stdout, stderr io.Writer) int {
	metricsJSON, err := qualityreplay.MarshalMetricsFile(current)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "replay-quality: marshal metrics: %v\n", err)
		return 1
	}
	metricsPath := filepath.Join(flags.outDir, replayMetricsFile)
	if err := writeReplayFile(metricsPath, metricsJSON); err != nil {
		_, _ = fmt.Fprintf(stderr, replayErrFmt, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "\nwritten: %s\n", metricsPath)
	baseline, code := loadReplayMetrics(flags.baselinePath, replayLabelBaseline, stderr)
	if code != 0 {
		return code
	}
	prev, code := loadReplayMetrics(flags.prevCyclePath, replayLabelPrevCycle, stderr)
	if code != 0 {
		return code
	}
	if baseline != nil {
		delta := qualityreplay.Compare(current, *baseline)
		if code := writeDeltaOutputs(flags.outDir, delta, stderr); code != 0 {
			return code
		}
		_, _ = fmt.Fprint(stdout, "\n"+delta.Markdown())
	}
	return writeCycleReportOutput(flags.outDir, current, baseline, prev, stdout, stderr)
}

// writeCycleReportOutput — cycle_report.md do --out pri --prev-cycle (inak
// no-op). Report je čistá funkcia (current, baseline, prev-cycle), takže
// prepis existujúceho súboru = rovnaké bajty.
func writeCycleReportOutput(outDir string, current qualityreplay.MetricsFile, baseline, prev *qualityreplay.MetricsFile, stdout, stderr io.Writer) int {
	if prev == nil {
		return 0
	}
	md := qualityreplay.CycleReport{Current: current, Baseline: baseline, Previous: prev}.Markdown()
	reportPath := filepath.Join(outDir, replayCycleReportFile)
	if err := writeReplayFile(reportPath, []byte(md)); err != nil {
		_, _ = fmt.Fprintf(stderr, replayErrFmt, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "\nwritten: %s\n\n%s", reportPath, md)
	return 0
}

// loadReplayMetrics — voliteľný metrics.json vstup pre porovnanie; prázdna
// cesta = nil bez chyby (porovnanie sa nerobí).
func loadReplayMetrics(path, label string, stderr io.Writer) (*qualityreplay.MetricsFile, int) {
	if path == "" {
		return nil, 0
	}
	mf, err := readReplayBaseline(path)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "replay-quality: %s: %v\n", label, err)
		return nil, 1
	}
	return &mf, 0
}

// writeDeltaOutputs — metrics_delta.json + metrics_delta.md.
func writeDeltaOutputs(outDir string, delta qualityreplay.Delta, stderr io.Writer) int {
	deltaJSON, err := qualityreplay.MarshalDelta(delta)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "replay-quality: marshal delta: %v\n", err)
		return 1
	}
	if err := writeReplayFile(filepath.Join(outDir, replayDeltaJSONFile), deltaJSON); err != nil {
		_, _ = fmt.Fprintf(stderr, replayErrFmt, err)
		return 1
	}
	if err := writeReplayFile(filepath.Join(outDir, replayDeltaMDFile), []byte(delta.Markdown())); err != nil {
		_, _ = fmt.Fprintf(stderr, replayErrFmt, err)
		return 1
	}
	return 0
}

// readReplayBaseline — baseline metrics.json (rovnaký formát ako výstup).
func readReplayBaseline(path string) (qualityreplay.MetricsFile, error) {
	var mf qualityreplay.MetricsFile
	// #nosec G304 -- baseline cesta je explicitny CLI argument (--baseline),
	// lokalny nastroj bez serveroveho taintu.
	data, err := os.ReadFile(path)
	if err != nil {
		return mf, err
	}
	if err := json.Unmarshal(data, &mf); err != nil {
		return mf, fmt.Errorf("parse %s: %w", path, err)
	}
	return mf, nil
}

// writeReplayFile — zápis výstupu (vytvorí priecinok; existujúci obsah s inými
// bajtmi prepíše — výstup je deterministický, takže prepis = rovnaký obsah).
func writeReplayFile(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
