package main

// backfill-hypotheses — jednorazový backfill E-06 statusov z report.json
// (review finding, D4; §4.3 E-06 + N5/N8).
//
// PREČO: historické reporty vznikli s case-sensitive normalizeHypothesisStatus
// (pred S1), takže E-06 má 75/75 UNRESOLVED; claimy zamietnuté citation gate
// a phantómovou demóciou navyše sedia v hypotheses[]/E-06 ako UNRESOLVED.
// Backfill číta reálne statusy z report."json", aplikuje PRODUKČNÚ
// normalizáciu (normalizeHypothesisStatus — žiadna duplicita logiky) a doplní
// statusy do E-06, aby Q7 (#204) a M8 (#207) mali historické dáta.
//
// Vlastnosti (AK-4): idempotentný (UPDATE len pri rozdiele statusu + text
// guard na (investigation_id, ord)), jedna transakcia pre všetky reporty
// (chyba → rollback, žiadny čiastočný stav), --dry-run vypíše plán a nič
// nemutuje (transakcia sa na konci rollbackne), exit kód non-zero pri
// neparsovateľnom reporte (chyba nesie investigation_id).
//
// ord sa NEMENÍ — backfill je status-only; ord-law (hypotézy 1..H, rejected
// H+1..H+R) drží produkčný UpsertAll pri ďalšom Save.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// subcmdBackfillHypotheses — argv[1] prepínač (vzor retention-run).
	subcmdBackfillHypotheses = "backfill-hypotheses"
	// backfillDryRunFlag — jediný povolený argument subcommandu.
	backfillDryRunFlag = "--dry-run"
	// backfillPoolTimeout — bootstrap timeout poolu (vzor retPoolTimeout).
	backfillPoolTimeout = 10 * time.Second
	// backfillCitationGatePrefix — marker claimu zamietnutého citation gate:
	// E-06 reason = citation.Verdict.Detail(), ktorého každá FAIL vetva začína
	// týmto prefixom (citation.go Detail).
	backfillCitationGatePrefix = "citation gate:"
	// backfillReportQuery — všetky reporty (jsonb dokument) v stabilnom poradí.
	backfillReportQuery = `SELECT investigation_id::text, "json" FROM report ORDER BY created_at, investigation_id`
	// backfillHypothesisQuery — existujúce E-06 riadky jednej investigácie.
	backfillHypothesisQuery = `SELECT ord, "text", status FROM hypothesis WHERE investigation_id = $1::uuid ORDER BY ord`
	// backfillStatusUpdate — status-only UPDATE s text guardom; text mismatch
	// (alebo chýbajúci riadok) = 0 rowov → skip, nikdy slepý update.
	backfillStatusUpdate = `UPDATE hypothesis SET status = $1 WHERE investigation_id = $2::uuid AND ord = $3 AND "text" = $4`
)

// backfillQuerier — minimum pre beh (pgx.Tx aj pgxpool.Pool ho spĺňajú).
type backfillQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// backfillStats — súhrn jedného behu (apply aj dry-run).
type backfillStats struct {
	Investigations  int
	Updated         int            // aplikované UPDATE (apply mód)
	Planned         int            // dry-run: koľko UPDATE by sa vykonalo
	Skipped         int            // chýbajúci riadok alebo text mismatch
	AlreadyCorrect  int            // status už zodpovedá report.json
	UpdatedByStatus map[string]int // apply mód: počet zmien podľa nového statusu
	Before          map[string]int // stav pred behom (všetky E-06 riadky)
	After           map[string]int // stav po behu (dry-run = vypočítaný)
}

// newBackfillStats — inicializácia máp (nil map by panika pri zápise).
func newBackfillStats() backfillStats {
	return backfillStats{
		UpdatedByStatus: map[string]int{},
		Before:          map[string]int{},
		After:           map[string]int{},
	}
}

// backfillReport — jeden report riadok (investigation id + jsonb dokument).
type backfillReport struct {
	invID string
	raw   []byte
}

// backfillRow — existujúci E-06 riadok (text = mismatch guard, status = pred).
type backfillRow struct {
	text   string
	status string
}

// backfillTarget — plánovaný stav jedného E-06 riadku.
type backfillTarget struct {
	ord    int32
	text   string
	status string
}

// runBackfillHypotheses — jadro backfillu nad jedným querierom (transakcia
// volajúceho). Prečíta VŠETKY reporty, pre každý zistí plánované statusy,
// porovná s E-06 a aplikuje rozdiely. dryRun=true → iba vypíše plán (volajúci
// transakciu rollbackne). Parse chyba → návrat s investigation_id (volajúci
// rollbackne celok — žiadny čiastočný stav).
func runBackfillHypotheses(ctx context.Context, q backfillQuerier, dryRun bool, out io.Writer, log investigate.Logger) (backfillStats, error) {
	stats := newBackfillStats()
	reports, err := loadBackfillReports(ctx, q)
	if err != nil {
		return stats, err
	}
	runner := &backfillRunner{ctx: ctx, q: q, out: out, log: log, dryRun: dryRun}
	for i := range reports {
		rep := reports[i]
		stats.Investigations++
		var parsed agentloop.FinalReport
		if uErr := json.Unmarshal(rep.raw, &parsed); uErr != nil {
			return stats, fmt.Errorf("backfill: report investigation_id=%s is not a valid FinalReport JSON: %w", rep.invID, uErr)
		}
		if bErr := runner.report(rep.invID, parsed, &stats); bErr != nil {
			return stats, bErr
		}
	}
	return stats, nil
}

// loadBackfillReports — všetky reporty do pamäte (pgx nedovolí súbežný dotaz
// na tom istom spojení počas otvorených rows; 23–tisíce reportov je malý set).
func loadBackfillReports(ctx context.Context, q backfillQuerier) ([]backfillReport, error) {
	rows, err := q.Query(ctx, backfillReportQuery)
	if err != nil {
		return nil, fmt.Errorf("backfill: reading reports: %w", err)
	}
	defer rows.Close()
	var reports []backfillReport
	for rows.Next() {
		var rep backfillReport
		if sErr := rows.Scan(&rep.invID, &rep.raw); sErr != nil {
			return nil, fmt.Errorf("backfill: scanning report: %w", sErr)
		}
		reports = append(reports, rep)
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("backfill: reading reports: %w", rErr)
	}
	return reports, nil
}

// backfillRunner — nemenný kontext jedného behu (ctx/querier/výstup/logger/
// dry-run). Drží počet parametrov pod S107 limitom — pôvodná voľná funkcia
// mala 8 parametrov (Sonar go:S107) a cc 16 (go:S3776).
type backfillRunner struct {
	ctx    context.Context
	q      backfillQuerier
	out    io.Writer
	log    investigate.Logger
	dryRun bool
}

// backfillOutcome — výsledok porovnania jedného cieľa s existujúcim E-06 riadkom.
type backfillOutcome int

const (
	backfillSkipped backfillOutcome = iota // riadok chýba alebo text mismatch
	backfillAlready                        // status už zodpovedá report.json
	backfillApplied                        // UPDATE prebehol
	backfillPlanned                        // dry-run: UPDATE by prebehol
)

// report — jeden report: načítaj E-06 riadky, porovnaj s cieľmi
// (hypotheses[] 1..H + rejected_claims[] H+1..H+R), aplikuj/vypíš rozdiely.
func (r *backfillRunner) report(invID string, parsed agentloop.FinalReport, stats *backfillStats) error {
	existing, err := loadBackfillRows(r.ctx, r.q, invID)
	if err != nil {
		return err
	}
	// Before = stav pred behom; After začína ako kópia Before a mení sa o
	// plánované/aplikované prechody (dry-run aj apply dávajú rovnaký After).
	for _, row := range existing {
		stats.Before[row.status]++
		stats.After[row.status]++
	}
	changed := 0
	for _, t := range backfillTargets(parsed, r.log) {
		row, found := existing[t.ord]
		outcome, tErr := r.handleTarget(invID, t, row, found)
		if tErr != nil {
			return tErr
		}
		if outcome == backfillAlready {
			stats.AlreadyCorrect++
			continue
		}
		if outcome == backfillSkipped {
			stats.Skipped++
			continue
		}
		stats.After[row.status]--
		stats.After[t.status]++
		changed++
		if outcome == backfillPlanned {
			stats.Planned++
			continue
		}
		stats.Updated++
		stats.UpdatedByStatus[t.status]++
	}
	if changed == 0 {
		backfillOut(r.out, "OK    %s: E-06 already matches report.json\n", invID)
	}
	return nil
}

// handleTarget — rozhodnutie pre jeden cieľ: chýbajúci riadok / text mismatch
// (skip — nikdy slepý update) / už správny status / dry-run plán / apply UPDATE.
func (r *backfillRunner) handleTarget(invID string, t backfillTarget, row backfillRow, found bool) (backfillOutcome, error) {
	if !found {
		// Riadok v E-06 neexistuje — backfill INSERTY nerobí (status-only;
		// chýbajúce hypotézy doplní až produkčný Save).
		return backfillSkipped, nil
	}
	if row.text != t.text {
		backfillOut(r.out, "SKIP  %s ord=%d: text mismatch (report=%q, db=%q)\n", invID, t.ord, t.text, row.text)
		return backfillSkipped, nil
	}
	if row.status == t.status {
		return backfillAlready, nil
	}
	if r.dryRun {
		backfillOut(r.out, "PLAN  %s ord=%d: %s → %s\n", invID, t.ord, row.status, t.status)
		return backfillPlanned, nil
	}
	if err := applyBackfillUpdate(r.ctx, r.q, invID, t); err != nil {
		return backfillSkipped, err
	}
	backfillOut(r.out, "APPLY %s ord=%d: %s → %s\n", invID, t.ord, row.status, t.status)
	return backfillApplied, nil
}

// backfillOut — výpis jedného riadku plánu do out. Chyba zápisu (stdout
// zatvorený/pipe) nesmie zhodiť beh — reporting nie je dátová cesta; explicitné
// ignorovanie je zámer (errcheck v .golangci.advisory.yml).
func backfillOut(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, format, args...)
}

// applyBackfillUpdate — jeden UPDATE s text guardom; 0 rowov znamená, že sa
// riadok medzitým zmenil = skip (žiadny slepý update).
func applyBackfillUpdate(ctx context.Context, q backfillQuerier, invID string, t backfillTarget) error {
	tag, err := q.Exec(ctx, backfillStatusUpdate, t.status, invID, t.ord, t.text)
	if err != nil {
		return fmt.Errorf("backfill: UPDATE %s ord=%d: %w", invID, t.ord, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("backfill: UPDATE %s ord=%d did not update the row (text changed in the meantime)", invID, t.ord)
	}
	return nil
}

// loadBackfillRows — E-06 riadky investigácie kľúčované ord.
func loadBackfillRows(ctx context.Context, q backfillQuerier, invID string) (map[int32]backfillRow, error) {
	rows, err := q.Query(ctx, backfillHypothesisQuery, invID)
	if err != nil {
		return nil, fmt.Errorf("backfill: reading E-06 (%s): %w", invID, err)
	}
	defer rows.Close()
	out := make(map[int32]backfillRow)
	for rows.Next() {
		var ord int32
		var row backfillRow
		if sErr := rows.Scan(&ord, &row.text, &row.status); sErr != nil {
			return nil, fmt.Errorf("backfill: scanning E-06 (%s): %w", invID, sErr)
		}
		out[ord] = row
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("backfill: reading E-06 (%s): %w", invID, rErr)
	}
	return out, nil
}

// backfillTargets — deterministické ciele: hypotheses[] (ord 1..H) + prípadné
// rejected_claims[] nového formátu (ord H+1..H+R — ord-law z S2). Staré reporty
// pole nemajú → rejected claimy sú v hypotheses[] s markerom elimination_reason.
func backfillTargets(parsed agentloop.FinalReport, log investigate.Logger) []backfillTarget {
	targets := make([]backfillTarget, 0, len(parsed.Hypotheses)+len(parsed.RejectedClaims))
	for i := range parsed.Hypotheses {
		h := parsed.Hypotheses[i]
		targets = append(targets, backfillTarget{
			ord:    int32(i + 1),
			text:   h.Text,
			status: backfillDesiredStatus(h, log),
		})
	}
	for i := range parsed.RejectedClaims {
		// gosec G115 (CWE-190): kontrola rozsahu pred konverziou int → int32
		// (lokálna premenná — gosec range analysis páruje hodnotu guardu s
		// castom; house vzor store/repo_findings.go:238-244).
		n := len(parsed.Hypotheses) + i + 1
		if n > math.MaxInt32 {
			break
		}
		targets = append(targets, backfillTarget{
			ord:    int32(n),
			text:   parsed.RejectedClaims[i].Text,
			status: agentloop.StatusRejectedClaim,
		})
	}
	return targets
}

// backfillDesiredStatus — marker rejection → REJECTED_CLAIM (claim NIE je
// hypotéza, N8; q7 survivors ho nesmie počítať); inak PRODUKČNÁ
// normalizácia statusu (case-insensitive, rovnaký WARN ako live cesta).
func backfillDesiredStatus(h agentloop.Hypothesis, log investigate.Logger) string {
	if isRejectedClaimReason(h.EliminationReason) {
		return agentloop.StatusRejectedClaim
	}
	return agentloop.NormalizeHypothesisStatus(h.Status, log)
}

// isRejectedClaimReason — markery rejection z S2 readiness: citation gate
// (reason = Verdict.Detail(), prefix "citation gate:") alebo phantómová
// demócia (reason = phantom_evidence_ids).
func isRejectedClaimReason(reason string) bool {
	return strings.HasPrefix(reason, backfillCitationGatePrefix) || reason == agentloop.ReasonPhantomEvidenceIDs
}

// backfillModeName — názov módu do súhrnu (PLAN = dry-run, APPLY = zápis).
func backfillModeName(dryRun bool) string {
	if dryRun {
		return "PLAN "
	}
	return "APPLY"
}

// printBackfillSummary — súhrn behu (scanned/updated/planned/skipped/already +
// before/after počty statusov).
func printBackfillSummary(out io.Writer, stats backfillStats, dryRun bool) {
	backfillOut(out, "\nbackfill-hypotheses (%s): investigations=%d updated=%d planned=%d skipped=%d already_correct=%d\n",
		backfillModeName(dryRun), stats.Investigations, stats.Updated, stats.Planned, stats.Skipped, stats.AlreadyCorrect)
	backfillOut(out, "  updated by status: %s\n", formatStatusCounts(stats.UpdatedByStatus))
	backfillOut(out, "  before: %s\n", formatStatusCounts(stats.Before))
	backfillOut(out, "  after:  %s\n", formatStatusCounts(stats.After))
}

// formatStatusCounts — deterministický výpis mapy status → počet.
func formatStatusCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		if m[k] == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	if len(parts) == 0 {
		return "(none)"
	}
	return strings.Join(parts, " ")
}

// runBackfillHypothesesCmd — CLI vstup (main.go: argv[1] == subcmd). Vracia
// exit kód: 0 = úspech, 1 = chyba (parse/DB — vrátane rollbacku), 2 = zlý
// argument.
func runBackfillHypothesesCmd(ctx context.Context, args []string) int {
	dryRun := false
	for _, arg := range args {
		if arg != backfillDryRunFlag {
			fmt.Fprintf(os.Stderr, "gnothective %s: unknown argument %q (allowed: %s)\n", subcmdBackfillHypotheses, arg, backfillDryRunFlag)
			return 2
		}
		dryRun = true
	}
	boot := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	storeCfg, err := store.ConfigFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "backfill-hypotheses: store configuration: %v\n", err)
		return 1
	}
	poolCtx, cancel := context.WithTimeout(context.Background(), backfillPoolTimeout)
	defer cancel()
	pool, err := store.NewPool(poolCtx, storeCfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backfill-hypotheses: pool unavailable: %v (dsn=%s)\n", err, store.RedactDSN(storeCfg.DatabaseURL))
		return 1
	}
	defer pool.Close()

	tx, err := pool.Begin(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "backfill-hypotheses: begin: %v\n", err)
		return 1
	}
	stats, rErr := runBackfillHypotheses(ctx, tx, dryRun, os.Stdout, invLogger{log: boot})
	if rErr != nil {
		_ = tx.Rollback(ctx)
		fmt.Fprintf(os.Stderr, "backfill-hypotheses: %v (rollback — no partial state)\n", rErr)
		return 1
	}
	if dryRun {
		if err := tx.Rollback(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "backfill-hypotheses: rollback (dry-run): %v\n", err)
			return 1
		}
	} else if err := tx.Commit(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "backfill-hypotheses: commit: %v (rollback — no partial state)\n", err)
		return 1
	}
	printBackfillSummary(os.Stdout, stats, dryRun)
	return 0
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
