//go:build e2e

// Pomôcky e2e smoke: dockera sonda, testcontainers Postgres, replay servery
// (Loki query_range + Orbit env-summary + deps pingy), build/exec binárky,
// poll helper a čítač Prometheus expozície.
//
// Replay Loki vedome IGNORUJE požadované okno start/end a vracia hodnoty
// s MEMOIZOVANÝMI časovými pečiatkami (prvý požiadavok → anchored na jeho
// "end", vždy do [end-45s, end-5s] ⊆ prvé tick okno [now-1min, now]).
// Dôvod: fixné (ts, raw) = stabilný dedup kľúč (ingest.DedupHash) → E-01
// zoberie riadky raz, funnel tee (pattern) ich vidí raz, ďalšie 30-s
// ticky idú ON CONFLICT DO NOTHING. Posúvané pečiatky by každým tickom
// pridávali nové eventy a nafúkali routed/recurrence — nedeterministické.
//
// DSN sa nikde nevypisuje; env rešta ovcá biely zoznam (žiadne dedičské
// OTEL_*/GNOT_* z dev shellu — najmä OTEL_EXPORTER_OTLP_ENDPOINT, ktorého
// absencia vypína trace export a drží test hermetický).
package functest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/testutil/golden"
)

// Cesty z Test CWD (cmd/gnothective/functest): adresár je TRI úrovne pod
// koreňom (pozor, nie dva — goldenEnvTestdataDir v cmd/gnothective má
// o jednu úroveň kratšiu cestu).
const (
	e2eRepoRoot   = "../../.."
	e2eTestdata   = "../../../testdata"
	e2eListenBase = "http://127.0.0.1:8080"
)

const (
	e2eSetupTimeout  = 8 * time.Minute // obraz + štart + migrácie (vzor golden)
	e2eQueryTimeout  = 30 * time.Second
	e2eAttemptWindow = 15 * time.Second // strop jedného pokusu pollUntil
)

// -- docker brána ------------------------------------------------------------

// e2eExternalDSN — externá Postgres DSN z GNOT_E2E_DB_DSN. Prázdna = lokálny
// dev (testcontainers). Nenáprázdna = režim "externálna DB": CI job nemá
// dockera, lebo dind na k8s executore vyžaduje runner-level privileged,
// ktoré NIE JE vyjadriteľné v .gitlab-ci.yml (trace pipeline 1814: dind
// healthcheck zomrel, exit 255). Hodnota SA NIKDY nevypisuje — DSN je
// tajomstvo (AGENTS.md), do logu ide len label.
func e2eExternalDSN() string {
	return strings.TrimSpace(os.Getenv("GNOT_E2E_DB_DSN"))
}

// dockerGate: bez dockera FATÁLNY v CI (skip by zľaval zelenú bez e2e,
// pitfall note), skip lokálny. Sonda CLI (nie sock) — čitateľný dôvod.
// Externá DB (GNOT_E2E_DB_DSN) dockera nepotrebuje → sonda mimo, inak by
// fatal zablokoval jediný režim, v ktorom CI e2e reálne beží.
func dockerGate(t *testing.T) {
	t.Helper()
	if e2eExternalDSN() != "" {
		t.Log("GNOT_E2E_DB_DSN nastavený — externálna DB, docker sonda vynechaná")
		return
	}
	reason := dockerSkipReason(context.Background())
	if reason == "" {
		return
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("e2e-smoke MUSÍ bežať nad dockerom (bez neho nie je e2e): %s", reason)
	}
	t.Skipf("lokálny dev bez Dockera — skip: %s", reason)
}

func dockerSkipReason(ctx context.Context) string {
	bin, err := exec.LookPath("docker")
	if err != nil {
		return "docker CLI nie je v PATH"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, bin, "version",
		"--format", "{{.Server.Version}}").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("docker daemon neodpovedal (%s): %v",
			strings.TrimSpace(string(out)), err)
	}
	return ""
}

// -- Postgres provisioning (testcontainers | externálna DSN) -------------------

// startReplayPostgres — Postgres pre e2e v jednom z dvoch provisioning režimov:
//   - GNOT_E2E_DB_DSN nastavený → externá DB (CI e2e-smoke: postgres service,
//     k8s runner bez dockera — dôvod v .gitlab-ci.yml + e2eExternalDSN),
//   - nenastavený → testcontainers (lokálny dev cesta, vyžaduje docker).
//
// Obe cesty končia v migrateAndPool: MIGRÁCIE APLIKUJE TEST, nikdy externý
// správca DB — inak by aserty jasel nad cudzou alebo prázdnu schémou.
// Vracia aj DSN (putuje dieťatu ako GNOT_DATABASE_URL, nikdy do logu).
func startReplayPostgres(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	if dsn := e2eExternalDSN(); dsn != "" {
		t.Log("externálna DB z GNOT_E2E_DB_DSN — testcontainers vynechané")
		return migrateAndPool(t, dsn, "externálna DB (GNOT_E2E_DB_DSN)")
	}

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), e2eSetupTimeout)
	defer cancel()

	// Bez WithUsername/WithPassword — žiadny kredenčný literal v repozitári.
	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_e2e_test"),
		postgres.BasicWaitStrategies(),
	)
	if ctr != nil {
		t.Cleanup(func() {
			termCtx, termCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer termCancel()
			if terr := ctr.Terminate(termCtx); terr != nil {
				t.Errorf("terminate container: %v", terr)
			}
		})
	}
	if err != nil {
		t.Fatalf("postgres container (obraz %s): %v", image, err)
	}

	dsn, err := ctr.ConnectionString(setupCtx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	return migrateAndPool(t, dsn, image)
}

// migrateAndPool — spoločná koncovka oboch provisioning režimov: nabehnú
// migrácie (návratová verzia = sanity check, že cieľová DB má našu schému)
// a otvorí sa pool s t.Cleanup. Do logu ide label (obraz/označenie režimu),
// NIE DSN — kredenciál v connection stringu (AGENTS.md).
func migrateAndPool(t *testing.T, dsn, label string) (*pgxpool.Pool, string) {
	t.Helper()

	setupCtx, cancel := context.WithTimeout(context.Background(), e2eSetupTimeout)
	defer cancel()

	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	t.Logf("postgres %s pripravený, schéma v%d", label, version)

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-e2e-tests",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, dsn
}

// countRows — jeden count dopyt so stropom; chyby prenosové na pollovateľa.
func countRows(ctx context.Context, pool *pgxpool.Pool, query string) (int64, error) {
	ctx2, cancel := context.WithTimeout(ctx, e2eQueryTimeout)
	defer cancel()
	var n int64
	if err := pool.QueryRow(ctx2, query).Scan(&n); err != nil {
		return 0, fmt.Errorf("count dopyt: %w", err)
	}
	return n, nil
}

// -- zlaté riadky --------------------------------------------------------------

// conditionRawLine — CONDITION orbit riadok (v testdata/ chýba; shape =
// real_*.json). Meno flow je kanonický conditionFlows kľúč (parser.go:134)
// → L1 vetva L1StateTrack → inventár pre GET /api/v1/flows.
const conditionRawLine = `{"timestamp":"2026-01-01T00:00:00Z","level":"error","logger":"orbit.flows.prometheus_node_health","message":"Anomalies found in CONDITION analysis","service":"orbit-agent","project":"ashlin","environment":"local-dev","context":{"flow":"prometheus_node_health","flow_type":"condition","source":"PROMETHEUS","status":"anomalies_found","window_from":"2026-01-01T00:00:00Z","window_to":"2026-01-01T00:05:00Z","log_lines_analyzed":10,"summary":"node memory pressure","max_finding_severity":"medium","findings":[{"severity":"medium","description":"memory pressure on node-3.example.com","evidence":"node-3.example.com"}]}}`

// goldenReplayLines — surové orbit riadky pre replay: všetky *.json zo
// zlatého datasetu (loader deleguje na produkčný ParseOrbitLine, žiadne
// vlastné parsovanie) + syntetizovaný CONDITION riadok. Salvage riadky
// (Truncated) a riadky bez flow sa vynechávajú — AC sa viaže na kanonickú
// cestu parsera (rovnaká politika ako funnel_golden_db_test.go).
func goldenReplayLines(t *testing.T) []string {
	t.Helper()

	events, counts, err := golden.LoadDir(e2eTestdata)
	if err != nil {
		t.Fatalf("golden.LoadDir(%s): %v", e2eTestdata, err)
	}
	if counts.Findings == 0 {
		t.Fatalf("zlatý dataset neobsahuje žiadne findings — AC nemá čo dokazovať")
	}

	var lines []string
	for _, ev := range events {
		if ev.Flow == "" || ev.Truncated || len(ev.Raw) == 0 {
			continue
		}
		lines = append(lines, string(ev.Raw))
	}
	if len(lines) == 0 {
		t.Fatalf("zlatý dataset neobsahuje žiadne kanonické riadky")
	}
	if err := validateConditionLine(); err != nil {
		t.Fatalf("syntetizovaný CONDITION riadok neplatný: %v", err)
	}
	t.Logf("golden dataset: %d L0 riadkov, %d anomaly records, %d findings",
		counts.Lines, counts.AnomalyRecords, counts.Findings)
	return append(lines, conditionRawLine)
}

// validateConditionLine — sebakontrola syntetiky produkčným parserom
// (nie re-parse fixtúry: kontrola vlastného vstupu testu).
func validateConditionLine() error {
	res, err := ingest.ParseOrbitLine(conditionRawLine)
	if err != nil {
		return err
	}
	if res.Truncated {
		return errors.New("riadok nie je validný JSON")
	}
	if res.Event.Flow != "prometheus_node_health" || res.Event.FlowType != domain.FlowTypeCondition {
		return fmt.Errorf("flow=%q flow_type=%q, očakávam prometheus_node_health/CONDITION",
			res.Event.Flow, res.Event.FlowType)
	}
	if len(res.Event.Findings) == 0 {
		return errors.New("žiadne findings")
	}
	return nil
}

// -- replay servery (Loki + Orbit + deps pingy) --------------------------------

// e2eViewerToken — RS256 access token signerý fixtúra-kľúčom (issuer=replay
// base/realms/ashlin, audience=gnothective-api, rola gnothective:viewer).
// Nastaví ho startReplay po štarte servera (issuer sa viaže na base URL);
// čítajú ho sondy nad chránenými route (attemptFlowsNonEmpty), aby e2e cvičil
// MONTOVANÚ auth (binárka montuje authenticator keď GNOT_OIDC_ISSUER nenulová).
// Viewer stačí: všetky e2e sondy sú layer 0/1 read (healthz=0, flows=viewer,
// metrics bez auth — overené v routes, server.go:192/164/178).
var e2eViewerToken string

// startReplay — JEDEN httptest server pre všetky HTTP závislosti binárky:
// Loki query_range, Orbit env-summary, deps ping cesty (/ready,
// /health/liveliness) A OIDC replay (.well-known/openid-configuration +
// jwks.json). Posledné hrá Keycloak pre MONTOVANÚ auth binárky: binárka si z
// replay stubu zahriaje JWKS cache (async Warm) a sondy posielajú Bearer token
// signerý fixtúra-kľúčom. Zvyšok CWD = 200 — deps pings ostávajú ok (ich
// zlyhanie by bol len WARN, ale hermeticita > šum).
func startReplay(t *testing.T, lines []string) string {
	t.Helper()

	lr := &lokiReplay{lines: lines}
	key := newFixtureRSAKey(t, "e2e-kid-1")
	mux := http.NewServeMux()
	mux.HandleFunc("/loki/api/v1/query_range", lr.handle)
	mux.HandleFunc("/api/agents/environment-summary", handleEnvSummary)
	mountOIDCReplay(mux, key) // OIDC discovery + jwks.json (pred catch-all)
	mux.HandleFunc("/", handlePlainOK)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	// Viewer token signerý tým istým kľúčom ako JWKS: issuer sa viaže na base URL
	// servera (support_test.go:397 semantika GNOT_OIDC_ISSUER = replayBase +
	// /realms/ashlin), audience = gnothective-api (DefaultOIDCAudience), rola
	// gnothective:viewer (reálny prefix, nie zoslabený).
	e2eViewerToken = signFixtureToken(t, key, fixtureOIDCIssuer(srv.URL),
		"gnothective-api", "e2e-viewer", []string{"gnothective:viewer"})
	return srv.URL
}

// handleEnvSummary — prázdny zoznam zdrojov: orbit tick prebehne, žiadne
// snapshoty, žiadny WARN (state CHECK v E-07 by cudzie hodnoty odmietol).
func handleEnvSummary(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"sources":[]}`))
}

func handlePlainOK(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// lokiReplay — lokiEnvelope odpoved' s memoizovanými pečiatkami (pozn.
// k hlavičke súboru: fixné ts = stabilný dedup, replay musí byť idempotentný).
type lokiReplay struct {
	mu     sync.Mutex
	lines  []string
	values [][2]string
}

type lokiStreamOut struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

type lokiEnvelopeOut struct {
	Status string `json:"status"`
	Data   struct {
		Result []lokiStreamOut `json:"result"`
	} `json:"data"`
}

func (r *lokiReplay) handle(w http.ResponseWriter, req *http.Request) {
	end := time.Now().UTC()
	if ns, err := strconv.ParseInt(req.URL.Query().Get("end"), 10, 64); err == nil && ns > 0 {
		end = time.Unix(0, ns).UTC()
	}

	r.mu.Lock()
	if r.values == nil {
		r.values = buildValues(r.lines, end)
	}
	values := r.values
	r.mu.Unlock()

	env := lokiEnvelopeOut{Status: "success"}
	env.Data.Result = []lokiStreamOut{{
		Stream: map[string]string{"service_name": "orbit-agent", "logger": "orbit.flows.e2e_replay"},
		Values: values,
	}}

	body, err := json.Marshal(env)
	if err != nil {
		http.Error(w, "replay marshal: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// buildValues — [end-45s .. end-5s] rovnomerne, deterministicky podľa
// poradia riadkov; pečiatka RFC3339Nano (windowLineEvent ju preferuje pred
// ns stringom, parser.go:395-399 — obe sú Loki-platné).
func buildValues(lines []string, end time.Time) [][2]string {
	n := len(lines)
	out := make([][2]string, 0, n)
	span := 40 * time.Second
	start := end.Add(-45 * time.Second)
	step := span / time.Duration(n)
	for i, line := range lines {
		ts := start.Add(time.Duration(i) * step).UTC().Format(time.RFC3339Nano)
		out = append(out, [2]string{ts, line})
	}
	return out
}

// -- build + exec binárky -------------------------------------------------------

// buildServiceBinary — go build ./cmd/gnothective do dočasného adresára.
// Krok sa počíta do -timeout testu (go test default 10 min); CI script by
// mal pustiť `go test -tags e2e -timeout 20m` (krok 2/4 to overí naživo).
func buildServiceBinary(t *testing.T) string {
	t.Helper()

	root, err := filepath.Abs(e2eRepoRoot)
	if err != nil {
		t.Fatalf("abs path repo root: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "gnothective-e2e")

	buildCtx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	// build dedí plné prostredie (GOPATH/GOCACHE), nie sanitizer — to platí
	// len pre build, NIE pre spustenú binárku (serviceEnv nižšie).
	cmd := exec.CommandContext(buildCtx, "go", "build", "-o", bin, "./cmd/gnothective")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/gnothective: %v\n%s", err, out)
	}
	return bin
}

// serviceEnv — biely zoznam: povinné §4.3 premenné + replay URL + minimum
// dedičského prostredia. GNOT_LITELLM_KEY/ORBIT_DB_DSN sú povinné secrets
// bez defaulty (config.go:473-482) — binárka bez nich exit 1; hodnoty
// "dummy" nie sú tajomstvá. OTEL_EXPORTER_OTLP_ENDPOINT ZÁMERNE absent
// → export španov vypnutý (telemetry/config.go:171).
func serviceEnv(dsn, replayBase string) []string {
	env := []string{
		"GNOT_DATABASE_URL=" + dsn,
		"LOKI_BASE_URL=" + replayBase,
		"ORBIT_API_BASE=" + replayBase + "/api",
		"LITELLM_BASE_URL=" + replayBase,
		"GNOT_OIDC_ISSUER=" + replayBase + "/realms/ashlin",
		"GNOT_LITELLM_KEY=dummy",
		"ORBIT_DB_DSN=dummy",
		// Cursor HMAC key (S6): cursor je podpísaný a bez kľúča server kurzorové
		// route odmietne (500 server misconfiguration). e2e aj probes čítajú
		// GET /api/v1/flows a očakávajú 200, preto aj tento test musí kľúč dodať.
		// Hodnota NIE JE secret: hermetický env je biely zoznam (žiadne dedičské
		// GNOT_* z dev shellu), takže fixný deterministický kľuč je jediná
		// správna forma — tajný kľúč tu nie je čo chrániť.
		"GNOT_CURSOR_HMAC_KEY=" + strings.Repeat("11", 32),
		"GNOT_DEPLOY_ENV=" + config.DeployLocalDev,
	}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// -- životný cyklus procesu ------------------------------------------------------

type service struct {
	cmd     *exec.Cmd
	done    chan error
	logPath string
	reaped  atomic.Bool
}

// startService — spawn s JSON logom (stdout) + stderr do toho istého súboru
// (boot logger píše stderr len pri fatálnej config chybe — spojený prúd
// robí "žiadny ERROR" assert prísnejším, nie voľnejším). extraEnv je
// additívny doplnok k serviceEnv biely zoznamu (requirement S4: DLQ e2e posiela
// GNOT_INVESTIGATE_ENABLED=true; existujúci volajúci bez extraEnv sa nemenia).
func startService(t *testing.T, bin, dsn, replayBase string, extraEnv ...string) *service {
	t.Helper()

	logPath := filepath.Join(t.TempDir(), "service.log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create log file: %v", err)
	}

	svc := &service{
		cmd:     exec.Command(bin),
		done:    make(chan error, 1),
		logPath: logPath,
	}
	svc.cmd.Env = append(serviceEnv(dsn, replayBase), extraEnv...)
	svc.cmd.Stdout = f
	svc.cmd.Stderr = f

	if err := svc.cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("spawn binárky: %v", err)
	}
	go func() { svc.done <- svc.cmd.Wait() }()

	t.Cleanup(func() {
		if !svc.reaped.Load() {
			_ = svc.cmd.Process.Kill()
			<-svc.done
		}
		_ = f.Close()
	})
	return svc
}

// tail — posledných riadkov logu pre diagnostiku (nikdy nie DSN — ten sa
// do logu nedostáva ani v produkcii, store.RedactDSN).
func (s *service) tail(lines int) string {
	body := s.readLogBytes()
	all := strings.Split(strings.TrimSpace(body), "\n")
	if len(all) <= lines {
		return strings.Join(all, "\n")
	}
	return strings.Join(all[len(all)-lines:], "\n")
}

func (s *service) readLogBytes() string {
	body, err := os.ReadFile(s.logPath)
	if err != nil {
		return fmt.Sprintf("(log nečitateľný: %v)", err)
	}
	return string(body)
}

func (s *service) checkDead() error {
	if s.reaped.Load() {
		return fmt.Errorf("proces už ukončený; tail logu:\n%s", s.tail(30))
	}
	select {
	case err := <-s.done:
		s.reaped.Store(true)
		return fmt.Errorf("proces zomrel predčasne (%v); tail logu:\n%s", err, s.tail(30))
	default:
		return nil
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 rem-c1 D-1: startReplay OIDC replay fixtúra —.well-known/openid-configuration + jwks.json, e2eViewerToken pre MONTOVANÚ auth)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4: startService extraEnv variadic — DLQ e2e posiela GNOT_INVESTIGATE_ENABLED=true; existujúci volajúci bez extraEnv nezmenení)
// Generated/modified by AI Kilo, used model litellm/glm-5.3
