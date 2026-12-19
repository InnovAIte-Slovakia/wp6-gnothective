package main

// arbitrate spot-check-record — trvalý záznam ľudských verdiktov (review finding, GitLab
// S-M2 item 4 residual: „ľudský spot-check proces"). `arbitrate`
// vygeneruje spot_check.md s prázdnymi poľami; človek ich vyplní; tento
// subcommand prečíta vyplnený markdown a zapíše verdikty do
// arbitration.spot_check (jsonb) cez ArbitrationRepository.RecordSpotCheckVerdicts
// — markdown je efemérny, DB je stopa pre ďalší cyklus (EU AI Act Art. 14).
//
// Parse je deterministický nad NAŠÍM vlastným fixným template-om
// (internal/qualityreplay/arbitrate.go writeSpotCheckSection):
//
//	## <investigation_id>
//	...
//	Human verdict (pass/fail): ___ / Comment: ___
//
// Vyplnené = verdict nie je "___"; verdict musí byť pass alebo fail (case
// nezáleží, ukladá sa lowercase). Prázdne sekcie sa preskakujú — nevyplnená
// vzorka nie je chyba, ale keď sa nenašiel ANI JEDEN vyplnený verdikt, beh
// zlyhá (nič by nezapísal a tváril by sa, že prešiel).
//
// DSN: iba GNOT_DATABASE_URL (env-only, rovnaké pravidlo ako arbitrate DB
// stopa — DSN na argv by sa dostal do histórie shellu aj zoznamu procesov).
// Bez DSN je to HARD error: zmyslom príkazu je zápis do DB, niet čo preskočiť.
//
// Použitie:
//
//	gnothective arbitrate-spot-check-record --arbitration-id ID --spot-check-dir DIR
//
// Exit kódy: 0 ok / 1 chyba (parse, DB, neexistujúci záznam) / 2 zlý argument.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// subcmdArbitrateSpotCheckRecord — argv[1] prepínač (vzor ostatných
	// subcommandov; plochý register, žiadne vnorené pozície).
	subcmdArbitrateSpotCheckRecord = "arbitrate-spot-check-record"
	// spotCheckErrFmt — jednotný prefix chýb subcommanda (S1192).
	spotCheckErrFmt = "arbitrate spot-check-record: %v\n"
	// spotCheckSectionPrefix — hlavička sekcie per investigácia v template.
	spotCheckSectionPrefix = "## "
	// spotCheckVerdictPrefix — prefix ľudského riadku verdictu v template.
	spotCheckVerdictPrefix = "Human verdict (pass/fail): "
	// spotCheckCommentSep — oddeľovač verdictu a komentára v tom istom riadku.
	spotCheckCommentSep = " / Comment: "
	// spotCheckBlank — nevyplnený field v template.
	spotCheckBlank = "___"
	// spotCheckGlob — súbory skenované v --spot-check-dir.
	spotCheckGlob = "spot_check*.md"
	// spotCheckVerdictPass / Fail — jediné prípustné hodnoty verdictu.
	spotCheckVerdictPass = "pass"
	spotCheckVerdictFail = "fail"
	// spotCheckTemplateHint — nápoveda pri neočakávanom formáte riadku.
	spotCheckTemplateHint = "expected form: 'Human verdict (pass/fail): pass / Comment: ...'"
)

// spotCheckVerdict — jeden ľudský verdikt; presne tvar, ktorý sa ukladá do
// arbitration.spot_check (celý zoznam posiela volajúci, store neinterpretuje).
type spotCheckVerdict struct {
	InvestigationID string `json:"investigation_id"`
	Verdict         string `json:"verdict"`
	Comment         string `json:"comment"`
	CheckedBy       string `json:"checked_by"`
	CheckedAt       string `json:"checked_at"`
}

// spotCheckVerdictsWriter — seam pre testy: produkcia zapisuje cez store,
// testy dosadia fake (žiadna live DB v CLI testoch) — rovnaký vzor ako
// arbitrationDBWriter v arbitrate_db.go.
var spotCheckVerdictsWriter = saveSpotCheckVerdicts

// spotCheckRecordFlags — rozparsované prepínače subcommanda.
type spotCheckRecordFlags struct {
	arbitrationID int64
	dir           string
}

// runArbitrateSpotCheckRecordCmd — telo subcommanda; args = argv[2:].
func runArbitrateSpotCheckRecordCmd(ctx context.Context, args []string) int {
	return runArbitrateSpotCheckRecordIO(ctx, args, os.Stdout, os.Stderr)
}

// runArbitrateSpotCheckRecordIO — testovateľná podoba (explicitné IO toky).
func runArbitrateSpotCheckRecordIO(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags, code := parseSpotCheckRecordFlags(args, stderr)
	if code != 0 {
		return code
	}
	dsn := strings.TrimSpace(os.Getenv(store.EnvDatabaseURL))
	if dsn == "" {
		_, _ = fmt.Fprintf(stderr, spotCheckErrFmt,
			fmt.Errorf("%s is not set — recording verdicts requires a DB (env-only, no --db-dsn)", store.EnvDatabaseURL))
		return 1
	}
	if code := validateSpotCheckDir(flags.dir, stderr); code != 0 {
		return code
	}
	verdicts, err := collectSpotCheckVerdicts(flags.dir, arbitrateActor(), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, spotCheckErrFmt, err)
		return 1
	}
	payload, err := json.Marshal(verdicts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, spotCheckErrFmt, fmt.Errorf("verdicts: %w", err))
		return 1
	}
	if err := spotCheckVerdictsWriter(ctx, dsn, flags.arbitrationID, payload); err != nil {
		_, _ = fmt.Fprintf(stderr, spotCheckErrFmt, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "spot-check: %d verdicts written to arbitration id=%d (checked_by=%s)\n",
		len(verdicts), flags.arbitrationID, verdicts[0].CheckedBy)
	return 0
}

// parseSpotCheckRecordFlags — flag parsing; 0 = ok, 2 = zlý argument.
func parseSpotCheckRecordFlags(args []string, stderr io.Writer) (spotCheckRecordFlags, int) {
	var flags spotCheckRecordFlags
	fs := flag.NewFlagSet(subcmdArbitrateSpotCheckRecord, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Int64Var(&flags.arbitrationID, "arbitration-id", 0, "arbitration row ID the verdicts belong to (REQUIRED)")
	fs.StringVar(&flags.dir, "spot-check-dir", "", "directory with the filled-in spot_check*.md files (REQUIRED)")
	fs.Usage = func() { writeSpotCheckRecordUsage(fs.Output()) }
	if err := fs.Parse(args); err != nil {
		return flags, 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "arbitrate spot-check-record: unknown argument %q\n", fs.Arg(0))
		return flags, 2
	}
	if flags.arbitrationID <= 0 {
		_, _ = fmt.Fprint(stderr, "arbitrate spot-check-record: --arbitration-id is required (row ID from the arbitrate DB write)\n")
		return flags, 2
	}
	if strings.TrimSpace(flags.dir) == "" {
		_, _ = fmt.Fprint(stderr, "arbitrate spot-check-record: --spot-check-dir is required (directory with the filled-in markdown)\n")
		return flags, 2
	}
	return flags, 0
}

// writeSpotCheckRecordUsage — nápoveda (env mená, nikdy hodnoty).
func writeSpotCheckRecordUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  gnothective arbitrate-spot-check-record --arbitration-id ID --spot-check-dir DIR

Reads the filled-in spot_check*.md files (fixed template from 'arbitrate --spot-check'),
verifies the verdicts (pass|fail) and writes them into the arbitration row ID.

DSN: only the GNOT_DATABASE_URL env (no --db-dsn; the value is never printed).
Identity: GNOT_ACTOR -> USER -> "unknown" (audit trail, EU AI Act Art. 14).

Exit: 0 ok / 1 error (parse, DB, missing record) / 2 argument.
`)
}

// validateSpotCheckDir — priečinok musí existovať a byť priečinok; inak by
// prázdny glob vyzeral ako „žiadne nevyplnené verdikty" (mätúca diagnóza).
func validateSpotCheckDir(dir string, stderr io.Writer) int {
	info, err := os.Stat(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, spotCheckErrFmt, fmt.Errorf("%s: %w", dir, err))
		return 1
	}
	if !info.IsDir() {
		_, _ = fmt.Fprintf(stderr, spotCheckErrFmt, fmt.Errorf("%s is not a directory", dir))
		return 1
	}
	return 0
}

// collectSpotCheckVerdicts — prejde všetky spot_check*.md (sorted), spojí
// vyplnené verdikty a overí, že tá istá investigácia nemá verdikt dvakrát
// (dva behy v jednom priečinku = nejednoznačný záznam).
func collectSpotCheckVerdicts(dir, checkedBy, checkedAt string) ([]spotCheckVerdict, error) {
	matches, err := filepath.Glob(filepath.Join(dir, spotCheckGlob))
	if err != nil {
		return nil, fmt.Errorf("pattern %s: %w", spotCheckGlob, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no %s file in %s", spotCheckGlob, dir)
	}
	sort.Strings(matches)
	verdicts := make([]spotCheckVerdict, 0, len(matches))
	origin := make(map[string]string, len(matches))
	for _, path := range matches {
		fileVerdicts, err := parseSpotCheckFile(path, checkedBy, checkedAt)
		if err != nil {
			return nil, err
		}
		for _, v := range fileVerdicts {
			if prev, dup := origin[v.InvestigationID]; dup {
				return nil, fmt.Errorf("%s: investigation %s already has a verdict in %s", path, v.InvestigationID, prev)
			}
			origin[v.InvestigationID] = path
			verdicts = append(verdicts, v)
		}
	}
	if len(verdicts) == 0 {
		return nil, fmt.Errorf("no filled-in verdict in %s (%s)", dir, spotCheckTemplateHint)
	}
	sort.Slice(verdicts, func(i, j int) bool { return verdicts[i].InvestigationID < verdicts[j].InvestigationID })
	return verdicts, nil
}

// parseSpotCheckFile — deterministický parse jedného markdownu: sekcie
// "## <investigation_id>" + riadok "Human verdict (pass/fail): X / Comment: Y".
// Chyby nesú file:line (operátor musí vidieť, ktorý riadok opraviť).
func parseSpotCheckFile(path, checkedBy, checkedAt string) ([]spotCheckVerdict, error) {
	// #nosec G304 -- path je vysledok filepath.Glob v spot-check priecinku
	// (explicitny CLI operand operatora), lokalny nastroj bez serveroveho
	// taintu; precedens replay_quality.go:216 (readReplayBaseline).
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var verdicts []spotCheckVerdict
	seen := make(map[string]bool)
	current := ""
	for i, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if id, ok := spotCheckSectionID(trimmed); ok {
			current = id
			continue
		}
		if !strings.HasPrefix(trimmed, spotCheckVerdictPrefix) {
			continue
		}
		if current == "" {
			return nil, fmt.Errorf("%s:%d: verdict line outside section '%s<investigation_id>'", path, i+1, spotCheckSectionPrefix)
		}
		verdict, comment, filled, err := spotCheckVerdictFields(strings.TrimPrefix(trimmed, spotCheckVerdictPrefix))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		if !filled {
			continue
		}
		if seen[current] {
			return nil, fmt.Errorf("%s:%d: investigation %s has the verdict more than once in this file", path, i+1, current)
		}
		seen[current] = true
		verdicts = append(verdicts, spotCheckVerdict{
			InvestigationID: current,
			Verdict:         verdict,
			Comment:         comment,
			CheckedBy:       checkedBy,
			CheckedAt:       checkedAt,
		})
	}
	return verdicts, nil
}

// spotCheckSectionID — ID zo sekcie "## <id>"; iné riadky = false.
func spotCheckSectionID(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, spotCheckSectionPrefix) {
		return "", false
	}
	id := strings.TrimSpace(strings.TrimPrefix(trimmed, spotCheckSectionPrefix))
	return id, id != ""
}

// spotCheckVerdictFields — rozparsuje zvyšok riadku za prefixom na verdict a
// komentár. Nevyplnené ("___") = filled=false, nie chyba (vzorka čaká na
// človeka); neznámy verdict alebo chýbajúci oddeľovač = chyba.
func spotCheckVerdictFields(fields string) (string, string, bool, error) {
	idx := strings.Index(fields, spotCheckCommentSep)
	if idx < 0 {
		return "", "", false, fmt.Errorf("malformed verdict line: missing '%s' separator (%s)", strings.TrimSpace(spotCheckCommentSep), spotCheckTemplateHint)
	}
	rawVerdict := strings.TrimSpace(fields[:idx])
	comment := strings.TrimSpace(fields[idx+len(spotCheckCommentSep):])
	if rawVerdict == "" || rawVerdict == spotCheckBlank {
		return "", "", false, nil
	}
	verdict := strings.ToLower(rawVerdict)
	if verdict != spotCheckVerdictPass && verdict != spotCheckVerdictFail {
		return "", "", false, fmt.Errorf("unknown verdict %q (allowed: %s, %s)", rawVerdict, spotCheckVerdictPass, spotCheckVerdictFail)
	}
	if comment == spotCheckBlank {
		comment = ""
	}
	return verdict, comment, true, nil
}

// saveSpotCheckVerdicts — produkčný zápis: pool → RecordSpotCheckVerdicts.
// DSN vyhráva nad defaultom z ConfigFromEnv (default by prekryl skutočný cieľ)
// — rovnaké pravidlo ako saveArbitrationRun. Neexistujúce id = store.ErrNotFound
// (volajúci ho neprehltne: stderr + exit 1).
func saveSpotCheckVerdicts(ctx context.Context, dsn string, id int64, verdicts []byte) error {
	cfg, err := store.ConfigFromEnv()
	if err != nil {
		return fmt.Errorf("spot-check DB: configuration: %w", err)
	}
	cfg.DatabaseURL = dsn
	poolCtx, cancel := context.WithTimeout(ctx, arbitrateDBPoolTimeout)
	defer cancel()
	pool, err := store.NewPool(poolCtx, cfg)
	if err != nil {
		return fmt.Errorf("spot-check DB: pool: %w", err)
	}
	defer pool.Close()
	if err := store.NewRepos(pool).Arbitration.RecordSpotCheckVerdicts(ctx, id, verdicts); err != nil {
		return fmt.Errorf("spot-check DB: arbitration id=%d: %w", id, err)
	}
	return nil
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (CI fix: gosec G304 CWE-22 na parseSpotCheckFile — dokumentovaný #nosec, path je CLI operand operátora (filepath.Glob v spot-check priečinku), precedens replay_quality.go:216; pipeline 3373 job 32029)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
