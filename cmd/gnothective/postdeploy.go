package main

// post-deploy-check — verifikácia NASADENÉHO image (review finding, D-2).
//
// PREČO: demo beh 2026-10-21 bežal image ccedec0f, kým fix #209 bol zmergovaný
// 2026-10-22. Regresia (hypothesis.status 100 % UNRESOLVED v DB vs
// eliminated/active v report.json) ostala bez signálu — /healthz bolo zelené,
// nikto sa nepozrel, ktorý commit beží. D-1 dal do /healthz build_sha +
// schema_version; tento subcommand z nich robí BRÁNU a dopĺňa behaviorálny test
// perzistovaných statusov, ktorý jediný odhalí mŕtvu normalizáciu #209.
//
// Štyri checky (všetky musia prejsť, inak exit 1):
//  1. build_sha: /healthz build_sha == očakávaný SHA (default = SHA tejto
//     binárky z ldflags; --expected-sha ho prepíše). Neznámy očakávaný SHA =
//     FAIL, nikdy tiché PASS.
//  2. schema_version: /healthz schema_version == najvyššia migrácia v TEJTO
//     binárke (store.LatestMigration — ten istý zdroj, ktorý boot guard #199
//     porovnáva s live DB).
//  3. behaviour: dve najnovšie investigácie s perzistovanými hypotézami nesmú
//     mať 100 % statusov UNRESOLVED (dôkaz, že #209 normalizácia je živá).
//     --wait N = najprv až N čakať na dve NOVÉ investigácie (report.created_at
//     po štarte checku); default 0 = vyhodnoť dve najnovšie existujúce.
//  4. report_persistence: dep v /healthz agregáte (#199) musí byť ok.
//
// Prečo OBSERVE a nie trigger: POST /api/v1/problems/{id}/investigate je
// mutačná route s OIDC bearerom (JWKS) a rolou editor+, navyše
// anti-redundancy vracia 429 pri druhom spustení nad tým istým problémom —
// dvojité black-box spustenie by záviselo od výberu problému a cudzieho
// tokenu. Spec D-2 žiada overiť „dve po sebe idúce investigácie", nie meniť
// server; preto check 3 číta reálne perzistované behy (poll-and-wait je
// súčasť freeze). Žiadna nová server-side route nevzniká.
//
// DSN: iba env GNOT_DATABASE_URL (store.ConfigFromEnv), hodnota sa nikdy
// nevypisuje — do hlášky ide store.RedactDSN. Exit kódy: 0 všetky checky PASS,
// 1 niektorý FAIL / chyba čítania, 2 zlý argument.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const (
	// subcmdPostDeployCheck — argv[1] prepínač (vzor retention-run / backfill).
	subcmdPostDeployCheck = "post-deploy-check"
	// postDeployDefaultBaseURL — lokálny default; v klastri sa dodáva
	// Service URL operátorom (flag, žiadne nové env).
	postDeployDefaultBaseURL = "http://localhost:8080"
	// postDeployHealthPath — /healthz nesie build identitu (D-1) aj deps (#199).
	postDeployHealthPath = "/healthz"
	// postDeployDefaultTimeout — strop jedného HTTP čítania /healthz.
	postDeployDefaultTimeout = 10 * time.Second
	// postDeployDefaultPoll — interval čakania na nové behy pri --wait.
	postDeployDefaultPoll = 15 * time.Second
	// postDeployPoolTimeout — bootstrap timeout DB poolu (vzor backfill).
	postDeployPoolTimeout = 10 * time.Second
	// postDeployMaxBodyBytes — strop tela /healthz (odpoveď je malý JSON).
	postDeployMaxBodyBytes = 1 << 20
	// postDeployRunsRequired — koľko po sebe idúcich behov check 3 vyžaduje.
	postDeployRunsRequired = 2
	// postDeployShortSHAMinLen — najkratší akceptovaný prefix SHA (git --short
	// má 7+ znakov; kratší prefix by mohol kolidovať a tvrdiť falošnú zhodu).
	postDeployShortSHAMinLen = 7
	// postDeployDepStateOK — kanonická hodnota zdravého depu (api.HealthDep).
	postDeployDepStateOK = "ok"
	// postDeployPassLabel / postDeployFailLabel — výstupné markery checkov.
	postDeployPassLabel = "PASS"
	postDeployFailLabel = "FAIL"
	// postDeployHealthFetchFailedFmt — jednotný prefix chyby čítania /healthz
	// (S1192: tri checky 1/2/4 padajú na tej istej chybe).
	postDeployHealthFetchFailedFmt = "GET /healthz failed: %v"
	// postDeployRunsReadErrFmt — jednotný prefix chyby DB čítania hypotéz.
	postDeployRunsReadErrFmt = "behaviour: reading hypotheses: %w"
	// postDeployRunsWaitTimeoutFmt — hláška vypršaného --wait okna.
	postDeployRunsWaitTimeoutFmt = "within %s no %d new investigations with persisted hypotheses appeared"
)

// postDeployCheck build_sha / schema_version / report_persistence / behaviour —
// mená riadkov výstupu (stabilné pre grep v CI logu).
const (
	postDeployCheckBuildSHA   = "build_sha"
	postDeployCheckSchema     = "schema_version"
	postDeployCheckReport     = "report_persistence"
	postDeployCheckBehaviour  = "behaviour"
	postDeployRecentRunsQuery = `WITH recent AS (
		SELECT h.investigation_id, r.created_at
		FROM hypothesis h
		JOIN report r ON r.investigation_id = h.investigation_id
		WHERE $1::timestamptz IS NULL OR r.created_at > $1::timestamptz
		GROUP BY h.investigation_id, r.created_at
		ORDER BY r.created_at DESC, h.investigation_id DESC
		LIMIT $2
	)
	SELECT h.investigation_id::text, h.status
	FROM hypothesis h
	JOIN recent ON recent.investigation_id = h.investigation_id
	ORDER BY recent.created_at DESC, h.investigation_id, h.ord`
)

// postDeployHealth — podmnožina tela /healthz, ktorú checker vyhodnocuje
// (D-1 identita buildu + #199 deps agregát). Neznáme polia sa ignorujú.
type postDeployHealth struct {
	BuildSHA      string            `json:"build_sha"`
	SchemaVersion string            `json:"schema_version"`
	Deps          map[string]string `json:"deps"`
}

// postDeployCheckResult — výsledok jedného checku (name = stabilný label,
// detail = konkrétne hodnoty beží vs očakávané).
type postDeployCheckResult struct {
	name   string
	ok     bool
	detail string
}

// postDeployOptions — rozparsované prepínače subcommanda.
type postDeployOptions struct {
	baseURL     string
	expectedSHA string
	timeout     time.Duration
	wait        time.Duration
	poll        time.Duration
}

// postDeployRun — jedna investigácia s perzistovanými hypotézami (E-06).
type postDeployRun struct {
	investigationID string
	statuses        []string
}

// postDeployRunSource — čítací seam behaviorálneho checku. Implementáciu nad
// Postgres dodáva kompozičný koreň (postDeployPoolRuns); testy používajú
// fake — žiadny pgx.Rows mock netreba, logika hodnotenia je čistá funkcia.
type postDeployRunSource interface {
	recentRuns(ctx context.Context, since time.Time, limit int) ([]postDeployRun, error)
}

// postDeployPoolRuns — produkčný zdroj: dva najnovšie perzistované behy.
type postDeployPoolRuns struct{ pool *pgxpool.Pool }

// postDeployErrSource — zdroj, ktorý vždy zlyhá (DB pool sa nepodarilo
// otvoriť). Check 3 tak vráti FAIL s dôvodom a HTTP checky dobehnú — žiadne
// ticho preskočenie.
type postDeployErrSource struct{ err error }

// postDeployVerifier — zlepené závislosti jedného behu (testovateľné bez
// siete aj bez DB). Beží: 3 HTTP checky + behaviorálny check, výstup
// PASS/FAIL riadky, exit kód 0 len keď prešli VŠETKY.
type postDeployVerifier struct {
	health         func(ctx context.Context) (postDeployHealth, error)
	runs           postDeployRunSource
	opts           postDeployOptions
	expectedSchema string
}

// runPostDeployCheckCmd — CLI vstup (main.go: argv[1] == subcmd).
func runPostDeployCheckCmd(ctx context.Context, args []string) int {
	return runPostDeployCheckCmdIO(ctx, args, os.Stdout, os.Stderr)
}

// runPostDeployCheckCmdIO — telo subcommanda s injektovateľnými výstupmi.
func runPostDeployCheckCmdIO(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, code := parsePostDeployFlags(args, stderr)
	if code != 0 {
		return code
	}
	client := &http.Client{Timeout: opts.timeout}
	healthURL := strings.TrimRight(opts.baseURL, "/") + postDeployHealthPath
	runs, closeRuns := openPostDeployRuns(ctx, stderr)
	defer closeRuns()
	verifier := postDeployVerifier{
		health: func(ctx context.Context) (postDeployHealth, error) {
			return fetchPostDeployHealth(ctx, client, healthURL)
		},
		runs:           runs,
		opts:           opts,
		expectedSchema: (schemaVersionAdapter{}).SchemaVersion(),
	}
	return verifier.run(ctx, stdout)
}

// parsePostDeployFlags — flag parsing; 0 = ok, 2 = zlý argument.
func parsePostDeployFlags(args []string, stderr io.Writer) (postDeployOptions, int) {
	var opts postDeployOptions
	fs := flag.NewFlagSet(subcmdPostDeployCheck, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.baseURL, "base-url", postDeployDefaultBaseURL, "base URL of the running service (default http://localhost:8080)")
	fs.StringVar(&opts.expectedSHA, "expected-sha", "", "expected build SHA (default = this binary's SHA from ldflags; a short prefix of 7+ characters is accepted)")
	fs.DurationVar(&opts.timeout, "timeout", postDeployDefaultTimeout, "cap for a single /healthz HTTP read")
	fs.DurationVar(&opts.wait, "wait", 0, "0 = evaluate the two latest investigations now; >0 = wait up to N for two NEW investigations (report.created_at after start)")
	fs.DurationVar(&opts.poll, "poll", postDeployDefaultPoll, "poll interval while --wait")
	fs.Usage = func() { writePostDeployUsage(fs.Output()) }
	if err := fs.Parse(args); err != nil {
		return opts, 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "post-deploy-check: unknown argument %q\n", fs.Arg(0))
		return opts, 2
	}
	if strings.TrimSpace(opts.baseURL) == "" {
		_, _ = fmt.Fprintln(stderr, "post-deploy-check: --base-url must not be empty")
		return opts, 2
	}
	if opts.timeout <= 0 {
		_, _ = fmt.Fprintln(stderr, "post-deploy-check: --timeout must be > 0")
		return opts, 2
	}
	if opts.wait < 0 {
		_, _ = fmt.Fprintln(stderr, "post-deploy-check: --wait must not be negative")
		return opts, 2
	}
	if opts.poll <= 0 {
		_, _ = fmt.Fprintln(stderr, "post-deploy-check: --poll must be > 0")
		return opts, 2
	}
	opts.expectedSHA = strings.TrimSpace(opts.expectedSHA)
	if opts.expectedSHA == "" {
		// Locked decision: bez --expected-sha je baseline VLASTNY build SHA.
		opts.expectedSHA = domain.ServiceBuildSHA
	}
	return opts, 0
}

// writePostDeployUsage — nápoveda (flags + 4 checky + exit kódy + príklady).
func writePostDeployUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `Usage:
  gnothective post-deploy-check [--base-url URL] [--expected-sha SHA] [--timeout D] [--wait D] [--poll D]

Verifies the DEPLOYED image (ER-32, issue #212 D-2). Exit 0 = all four checks passed.

Checks:
  1. build_sha:          /healthz build_sha == --expected-sha (default = this binary's
                         SHA from ldflags). Without an expected SHA (local build without
                         ldflags and without the flag) = FAIL — never a silent PASS. An old
                         image without the D-1 field = FAIL with the message "image is STALE".
  2. schema_version:     /healthz schema_version == the highest migration in THIS
                         binary (store.LatestMigration, the same source as the boot
                         guard #199).
  3. behaviour:          the two latest investigations with persisted hypotheses must
                         not be 100 % UNRESOLVED statuses (proof that #209
                         normalization is live). --wait N = first wait at most N
                         for two NEW investigations (report.created_at after start).
  4. report_persistence: dep report_persistence in the /healthz aggregate (#199) == ok.

Examples:
  # after a cluster deploy (expected SHA = SHA of the deployed image)
  gnothective post-deploy-check --base-url http://gnothective:8080 --expected-sha "$CI_COMMIT_SHA"

  # locally: expected SHA = own build (ldflags), DB from GNOT_DATABASE_URL
  gnothective post-deploy-check --base-url http://localhost:8080

  # wait 10 min for two new investigations, then evaluate
  gnothective post-deploy-check --base-url http://gnothective:8080 --wait 10m

DB: GNOT_DATABASE_URL (env-only, the value is never printed; check 3 without a DB = FAIL).
Exit codes: 0 everything passed / 1 some check FAILed or a read error / 2 bad argument.
`)
}

// openPostDeployRuns — DB zdroj hypotéz pre check 3. Zlyhanie konfigurácie
// alebo poolu NERUŠÍ beh: vráti sa zdroj, ktorý check 3 označí za FAIL
// s dôvodom (DSN redagované) — HTTP checky 1/2/4 musia dobehnúť.
func openPostDeployRuns(ctx context.Context, stderr io.Writer) (postDeployRunSource, func()) {
	noop := func() {
		// Zámerne prázdne: v degradovanom zdroji (chybná konfigurácia alebo
		// nedostupný pool) žiadny pool nevznikol, takže niet čo zavrieť —
		// closeRuns() musí byť vždy volateľný, lebo runPostDeployCheckCmd ho
		// odkladá cez defer.
	}
	storeCfg, err := store.ConfigFromEnv()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "post-deploy-check: store configuration: %v\n", err)
		return postDeployErrSource{err: err}, noop
	}
	poolCtx, cancel := context.WithTimeout(ctx, postDeployPoolTimeout)
	defer cancel()
	pool, err := store.NewPool(poolCtx, storeCfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "post-deploy-check: pool unavailable: %v (dsn=%s)\n", err, store.RedactDSN(storeCfg.DatabaseURL))
		return postDeployErrSource{err: fmt.Errorf("DB pool unavailable: %w", err)}, noop
	}
	return postDeployPoolRuns{pool: pool}, pool.Close
}

// run — vykoná všetky checky a vypíše PASS/FAIL riadky. Exit 0 len ak prešli
// všetky; inak 1 (brána musí byť loud, nie best-effort).
func (v postDeployVerifier) run(ctx context.Context, out io.Writer) int {
	start := time.Now()
	results := v.httpResults(ctx)
	results = append(results, v.behaviourResult(ctx, start))
	passed := printPostDeployResults(out, results)
	if passed == len(results) {
		_, _ = fmt.Fprintf(out, "\npost-deploy-check: PASS (%d/%d) — the deployed image meets the ER-32 contract\n", passed, len(results))
		return 0
	}
	_, _ = fmt.Fprintf(out, "\npost-deploy-check: FAIL (%d/%d) — the deployed image does NOT meet the ER-32 contract (see the FAIL lines above)\n", passed, len(results))
	return 1
}

// httpResults — checky 1, 2 a 4 nad jedným čítaním /healthz. Chyba čítania
// zhodí všetky tri (FAIL s tou istou príčinou), aby operátor videl úplný stav.
func (v postDeployVerifier) httpResults(ctx context.Context) []postDeployCheckResult {
	hz, err := v.health(ctx)
	if err != nil {
		detail := fmt.Sprintf(postDeployHealthFetchFailedFmt, err)
		return []postDeployCheckResult{
			failPostDeployCheck(postDeployCheckBuildSHA, detail),
			failPostDeployCheck(postDeployCheckSchema, detail),
			failPostDeployCheck(postDeployCheckReport, detail),
		}
	}
	return []postDeployCheckResult{
		checkPostDeployBuildSHA(hz, v.opts.expectedSHA),
		checkPostDeploySchemaVersion(hz, v.expectedSchema),
		checkPostDeployReportPersistence(hz),
	}
}

// behaviourResult — check 3: načítaj behy (s voliteľným čakaním) a vyhodnoť.
func (v postDeployVerifier) behaviourResult(ctx context.Context, start time.Time) postDeployCheckResult {
	if v.runs == nil {
		return failPostDeployCheck(postDeployCheckBehaviour, "the DB source is not deployed — the behavioural test cannot be evaluated")
	}
	runs, err := collectPostDeployRuns(ctx, v.runs, v.opts, start)
	if err != nil {
		return failPostDeployCheck(postDeployCheckBehaviour, err.Error())
	}
	return evaluatePostDeployBehaviour(runs)
}

// checkPostDeployBuildSHA — check 1: bežiaci build_sha vs očakávaný. Zastaraný
// image musí byť pomenovaný AJ s očakávaným SHA (AC "jasná hláška"); neznámy
// očakávaný SHA je FAIL, nikdy tiché PASS.
func checkPostDeployBuildSHA(hz postDeployHealth, expected string) postDeployCheckResult {
	running := strings.TrimSpace(hz.BuildSHA)
	expected = strings.TrimSpace(expected)
	if expected == "" || expected == domain.UnknownBuildValue {
		return failPostDeployCheck(postDeployCheckBuildSHA,
			"cannot verify without an expected SHA — the binary has no injected build_sha (ldflags) and --expected-sha was not given")
	}
	if running == "" || running == domain.UnknownBuildValue {
		return failPostDeployCheck(postDeployCheckBuildSHA, fmt.Sprintf(
			"running image is STALE: /healthz does not return build_sha (image without D-1) — expected %s; deploy an image with this commit", expected))
	}
	if !postDeploySHAMatches(running, expected) {
		return failPostDeployCheck(postDeployCheckBuildSHA, fmt.Sprintf(
			"running image is STALE: running %s, expected %s — deploy an image with the expected commit", running, expected))
	}
	return passPostDeployCheck(postDeployCheckBuildSHA,
		fmt.Sprintf("running image matches the expected commit (%s)", running))
}

// postDeploySHAMatches — zhoda SHA: presná alebo prefix (git --short) s
// minimálnou dĺžkou 7 znakov; kratší prefix by mohol tvrdiť falošnú zhodu.
func postDeploySHAMatches(running, expected string) bool {
	short := strings.ToLower(running)
	long := strings.ToLower(expected)
	if short == long {
		return true
	}
	if len(short) > len(long) {
		short, long = long, short
	}
	return len(short) >= postDeployShortSHAMinLen && strings.HasPrefix(long, short)
}

// checkPostDeploySchemaVersion — check 2: /healthz schema_version vs najvyššia
// migrácia v TEJTO binárke (embed FS; boot guard #199 používa ten istý zdroj).
func checkPostDeploySchemaVersion(hz postDeployHealth, expected string) postDeployCheckResult {
	running := strings.TrimSpace(hz.SchemaVersion)
	expected = strings.TrimSpace(expected)
	if expected == "" || expected == domain.UnknownBuildValue {
		return failPostDeployCheck(postDeployCheckSchema,
			"the expected schema version cannot be determined from this binary's embed FS (store.LatestMigration)")
	}
	if running == "" || running == domain.UnknownBuildValue {
		return failPostDeployCheck(postDeployCheckSchema, fmt.Sprintf(
			"running image does not return schema_version (image without D-1) — expected %s", expected))
	}
	if running != expected {
		return failPostDeployCheck(postDeployCheckSchema, fmt.Sprintf(
			"running image schema_version = %s, expected %s (image and binary are on different migrations)", running, expected))
	}
	return passPostDeployCheck(postDeployCheckSchema,
		fmt.Sprintf("schema version matches the binary (%s)", running))
}

// checkPostDeployReportPersistence — check 4: dep report_persistence (#199)
// musí byť ok; chýbajúci dep = starý image / nenasadenný signál = FAIL.
func checkPostDeployReportPersistence(hz postDeployHealth) postDeployCheckResult {
	state, found := hz.Deps[reportPersistenceDepName]
	if !found {
		return failPostDeployCheck(postDeployCheckReport, fmt.Sprintf(
			"dep %s is missing from /healthz (old image or unshipped #199 signal)", reportPersistenceDepName))
	}
	if state != postDeployDepStateOK {
		return failPostDeployCheck(postDeployCheckReport, fmt.Sprintf(
			"%s=%s, expected %s (#199 report persistence is failing)", reportPersistenceDepName, state, postDeployDepStateOK))
	}
	return passPostDeployCheck(postDeployCheckReport,
		fmt.Sprintf("%s=%s", reportPersistenceDepName, state))
}

// fetchPostDeployHealth — jedno čítanie /healthz (JSON). Non-200 aj
// neparsovateľné telo sú chyba — brána nesmie hodnotiť nič, čo nevie prečítať.
func fetchPostDeployHealth(ctx context.Context, client *http.Client, url string) (postDeployHealth, error) {
	var hz postDeployHealth
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return hz, fmt.Errorf("building request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return hz, postDeployHTTPError(url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return hz, postDeployHTTPError(url, fmt.Errorf("HTTP %d (expected 200)", resp.StatusCode))
	}
	if dErr := json.NewDecoder(io.LimitReader(resp.Body, postDeployMaxBodyBytes)).Decode(&hz); dErr != nil {
		return hz, postDeployHTTPError(url, fmt.Errorf("response is not valid JSON: %w", dErr))
	}
	return hz, nil
}

// postDeployHTTPError — jednotný prefix chyby HTTP čítania (S1192).
func postDeployHTTPError(url string, cause error) error {
	return fmt.Errorf("GET %s: %w", url, cause)
}

// collectPostDeployRuns — načítanie behov pre check 3. wait <= 0 = okamžité
// vyhodnotenie dvoch najnovších; wait > 0 = poll-and-wait na dve NOVÉ
// investigácie (created_at po starte) s tvrdým stropom wait.
func collectPostDeployRuns(ctx context.Context, src postDeployRunSource, opts postDeployOptions, start time.Time) ([]postDeployRun, error) {
	if opts.wait <= 0 {
		return src.recentRuns(ctx, time.Time{}, postDeployRunsRequired)
	}
	deadline := time.Now().Add(opts.wait)
	for {
		runs, err := src.recentRuns(ctx, start, postDeployRunsRequired)
		if err != nil {
			return nil, err
		}
		if len(runs) >= postDeployRunsRequired {
			return runs, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf(postDeployRunsWaitTimeoutFmt, opts.wait, postDeployRunsRequired)
		}
		if wErr := postDeploySleep(ctx, opts.poll); wErr != nil {
			return nil, wErr
		}
	}
}

// postDeploySleep — jeden polling interval s rešpektom na ctx (zrušenie =
// okamžitý koniec čakania, žiadne tiché pokračovanie).
func postDeploySleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// evaluatePostDeployBehaviour — čisté vyhodnotenie checku 3: dve po sebe
// idúce investigácie nesmú mať 100 % statusov UNRESOLVED (#209 normalizácia).
func evaluatePostDeployBehaviour(runs []postDeployRun) postDeployCheckResult {
	if len(runs) < postDeployRunsRequired {
		return failPostDeployCheck(postDeployCheckBehaviour, fmt.Sprintf(
			"evaluating requires %d investigations with persisted hypotheses, found %d", postDeployRunsRequired, len(runs)))
	}
	total, nonUnresolved := 0, 0
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		if len(run.statuses) == 0 {
			return failPostDeployCheck(postDeployCheckBehaviour, fmt.Sprintf(
				"investigation %s has no persisted hypotheses", run.investigationID))
		}
		ids = append(ids, run.investigationID)
		for _, status := range run.statuses {
			total++
			if !strings.EqualFold(strings.TrimSpace(status), agentloop.StatusUnresolved) {
				nonUnresolved++
			}
		}
	}
	checked := strings.Join(ids, ", ")
	if nonUnresolved == 0 {
		return failPostDeployCheck(postDeployCheckBehaviour, fmt.Sprintf(
			"all %d hypotheses across the last %d investigations are %s — #209 status normalization is not live (old image running?) [%s]",
			total, len(runs), agentloop.StatusUnresolved, checked))
	}
	return passPostDeployCheck(postDeployCheckBehaviour, fmt.Sprintf(
		"%d of %d hypotheses across the last %d investigations are non-%s — #209 status normalization is live [%s]",
		nonUnresolved, total, len(runs), agentloop.StatusUnresolved, checked))
}

// recentRuns — dva najnovšie perzistované behy (report.created_at = čas
// perzistencie; since nulový = bez okna). Riadky prichádzajú zoradené, takže
// grupovanie je jednoprechodové.
func (s postDeployPoolRuns) recentRuns(ctx context.Context, since time.Time, limit int) ([]postDeployRun, error) {
	rows, err := s.pool.Query(ctx, postDeployRecentRunsQuery, postDeploySinceParam(since), limit)
	if err != nil {
		return nil, fmt.Errorf(postDeployRunsReadErrFmt, err)
	}
	defer rows.Close()
	var runs []postDeployRun
	for rows.Next() {
		var id, status string
		if sErr := rows.Scan(&id, &status); sErr != nil {
			return nil, fmt.Errorf("behaviour: scanning hypotheses: %w", sErr)
		}
		runs = appendPostDeployStatus(runs, id, status)
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf(postDeployRunsReadErrFmt, rErr)
	}
	return runs, nil
}

// recentRuns — chybový zdroj: vždy vráti príčinu (check 3 ju vypíše).
func (s postDeployErrSource) recentRuns(context.Context, time.Time, int) ([]postDeployRun, error) {
	return nil, s.err
}

// appendPostDeployStatus — doplní status do behu (poradie z SQL drží behy
// pokope; nový riadok = nový beh).
func appendPostDeployStatus(runs []postDeployRun, id, status string) []postDeployRun {
	if n := len(runs); n > 0 && runs[n-1].investigationID == id {
		runs[n-1].statuses = append(runs[n-1].statuses, status)
		return runs
	}
	return append(runs, postDeployRun{investigationID: id, statuses: []string{status}})
}

// postDeploySinceParam — zero time = NULL (bez okna), inak spodná hranica.
func postDeploySinceParam(since time.Time) any {
	if since.IsZero() {
		return nil
	}
	return since
}

// printPostDeployResults — vypíše PASS/FAIL riadky a vráti počet PASS.
func printPostDeployResults(out io.Writer, results []postDeployCheckResult) int {
	passed := 0
	for _, res := range results {
		label := postDeployFailLabel
		if res.ok {
			label = postDeployPassLabel
			passed++
		}
		_, _ = fmt.Fprintf(out, "%s  %-18s %s\n", label, res.name, res.detail)
	}
	return passed
}

// passPostDeployCheck / failPostDeployCheck — konštruktory výsledku.
func passPostDeployCheck(name, detail string) postDeployCheckResult {
	return postDeployCheckResult{name: name, ok: true, detail: detail}
}

func failPostDeployCheck(name, detail string) postDeployCheckResult {
	return postDeployCheckResult{name: name, ok: false, detail: detail}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation DEF-3: používateľské usage/help/error texty preložené do angličtiny — všetko, čo subcommand vypisuje na stdout/stderr; slog/telemetry správy a input-matcher frázy zostávajú v pôvodnom jazyku podľa zaznamenanej výnimky).
