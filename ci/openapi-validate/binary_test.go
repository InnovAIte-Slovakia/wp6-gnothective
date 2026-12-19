//go:build openapi

// binary_test.go — životný cyklus SKUTOČNEJ binárky pre integračnú časť brány.
//
// Zrkadlí cmd/gnothective/functest (support_test.go, probes_test.go): ten istý
// biely zoznam env, ten istý readiness vzorec (checkDead-first, deadline
// poll — NIE spanie), ten istý rebríček SIGTERM → wait. Dôvod kópie, nie
// importu: functest je tag e2e a jeho helpery viazané na replay/testcontainers;
// brána potrebuje len boot + jednu sondu.
//
// Listen ":8080" je konštantný (cmd/gnothective/main.go:50) → test je
// SERIÁLOVÝ a obsadený port znamená červenú (nie skip), zámerne.
package openapivalidate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const (
	// Cesty z CWD testu (ci/openapi-validate) — DVE úrovne pod koreň.
	openapiRepoRoot = "../.."
	// Listen konštantný ":8080" (main.go:50), nie náhodná porta.
	openapiListenBase = "http://127.0.0.1:8080"

	openapiBuildTimeout    = 5 * time.Minute
	openapiAttemptWindow   = 15 * time.Second
	openapiHealthTimeout   = 60 * time.Second
	openapiPollEvery       = 2 * time.Second
	openapiShutdownTimeout = 15 * time.Second
)

// gateHTTP — sonda s vlastným timeoutom (absencia by dedila default
// http.Client bez limitu → v CI by mŕtva binárka znamenala 10-min timeout).
var gateHTTP = &http.Client{Timeout: 8 * time.Second}

// binaryProcess — spawnutá binárka so spojeným stdout+stderr logom
// (rovnaké rozhodnutie ako functest: jeden prúd pre čitateľný tail).
type binaryProcess struct {
	cmd     *exec.Cmd
	done    chan error
	logPath string
	reaped  atomic.Bool
}

// buildBinary — go build ./cmd/gnothective; vystupuje do t.TempDir(), aby
// pracovný strom ostal čistý. Build DEDÍ plné prostredie (GOPATH/GOCACHE);
// sanitizuje sa až spustený proces (binaryEnv), nie kompilátor.
func buildBinary(t *testing.T) string {
	t.Helper()

	root, err := filepath.Abs(openapiRepoRoot)
	if err != nil {
		t.Fatalf("abs path repo root: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "gnothective-openapi-gate")

	buildCtx, cancel := context.WithTimeout(t.Context(), openapiBuildTimeout)
	defer cancel()

	cmd := exec.CommandContext(buildCtx, "go", "build", "-o", bin, "./cmd/gnothective")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/gnothective: %v\n%s", err, out)
	}
	return bin
}

// startDepsStub — httptest server pre voliteľné HTTP závislosti (Loki/Orbit/
// LiteLLM/OIDC). Brána ich nevyužíva, ale bez stubu by binárka kŕkala na
// reálne interné URL z defaultov → hermetický test = žiadny egress z CI.
func startDepsStub(t *testing.T) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// binaryEnv — biely zoznam (functest support_test.go:391-408): štyri povinné
// premenné bez defaulty (R4) + replay URL + minimum dedičského prostredia.
// GNOT_LITELLM_KEY/ORBIT_DB_DSN sú povinné secrets — hodnota "dummy" nie je
// tajomstvo; DSN sa do logu nedostáva nikdy (AGENTS.md).
// OTEL_EXPORTER_OTLP_ENDPOINT je ZÁMERNE absent → trace export vypnutý.
func binaryEnv(dsn, depsBase string) []string {
	env := []string{
		"GNOT_DATABASE_URL=" + dsn,
		"LOKI_BASE_URL=" + depsBase,
		"ORBIT_API_BASE=" + depsBase + "/api",
		"LITELLM_BASE_URL=" + depsBase,
		"GNOT_OIDC_ISSUER=" + depsBase + "/realms/ashlin",
		"GNOT_LITELLM_KEY=dummy",
		"ORBIT_DB_DSN=dummy",
		"GNOT_DEPLOY_ENV=local-dev",
	}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// startBinary — spawn + cleanup. Kill pri cleanup iba ak proces nedobehol
// (inak by test volal SIGKILL na dobegušeného potomka).
func startBinary(t *testing.T, bin, dsn, depsBase string) *binaryProcess {
	t.Helper()

	logPath := filepath.Join(t.TempDir(), "openapi-gate.log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create log file: %v", err)
	}

	proc := &binaryProcess{
		cmd:     exec.Command(bin),
		done:    make(chan error, 1),
		logPath: logPath,
	}
	proc.cmd.Env = binaryEnv(dsn, depsBase)
	proc.cmd.Stdout = f
	proc.cmd.Stderr = f

	if err := proc.cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("spawn binárky: %v", err)
	}
	go func() { proc.done <- proc.cmd.Wait() }()

	t.Cleanup(func() {
		if !proc.reaped.Load() {
			_ = proc.cmd.Process.Kill()
			<-proc.done
		}
		_ = f.Close()
	})
	return proc
}

// checkDead — ranna smrť = okamžitá červená s tailom logu (nie 60-s hluché
// pollanie); zároveň uchováva reaped, aby cleanup nekillnul potomka.
func (b *binaryProcess) checkDead() error {
	if b.reaped.Load() {
		return fmt.Errorf("proces už ukončený; tail logu:\n%s", b.tail(30))
	}
	select {
	case err := <-b.done:
		b.reaped.Store(true)
		return fmt.Errorf("proces zomrel predčasne (%v); tail logu:\n%s", err, b.tail(30))
	default:
		return nil
	}
}

// tail — posledných N riadkov logu pre diagnostiku (DSN sa v logu nenachádza —
// store.RedactDSN platí aj v produkcii).
func (b *binaryProcess) tail(lines int) string {
	body, err := os.ReadFile(b.logPath)
	if err != nil {
		return fmt.Sprintf("(log nečitateľný: %v)", err)
	}
	all := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(all) <= lines {
		return strings.Join(all, "\n")
	}
	return strings.Join(all[len(all)-lines:], "\n")
}

// attemptHealthz — jeden pokus GET /healthz; mŕtvy proces je chyba pokusu.
func attemptHealthz(ctx context.Context, b *binaryProcess) (bool, error) {
	if err := b.checkDead(); err != nil {
		return false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, openapiListenBase+"/healthz", nil)
	if err != nil {
		return false, err
	}
	resp, err := gateHTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))

	return resp.StatusCode == http.StatusOK, nil
}

// awaitHealthy — readiness s deadline a per-attempt oknom (functest pollUntil).
func awaitHealthy(t *testing.T, ctx context.Context, b *binaryProcess) {
	t.Helper()

	deadline := time.Now().Add(openapiHealthTimeout)
	var lastErr error

	for {
		actx, cancel := context.WithTimeout(ctx, openapiAttemptWindow)
		ok, err := attemptHealthz(actx, b)
		cancel()

		if err != nil {
			lastErr = err
			if b.reaped.Load() {
				t.Fatalf("binarka zomrela pred readiness: %v", err)
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /healthz = 200 nedosiahnuteľné do %v (posledná chyba: %v)",
				openapiHealthTimeout, lastErr)
		}

		select {
		case <-ctx.Done():
			t.Fatalf("kontext testu zrušený pred readiness: %v", ctx.Err())
		case <-time.After(openapiPollEvery):
		}
	}
}

// stopGracefully — SIGTERM → wait (exit 0) → inak SIGKILL. Assert exit kódu
// je súčasťou brány: binárka, ktorá sa nedá korektne zastaviť, nie je
// pripravená na nové route (a brána to musí ukázať, nie zamaskovať).
func (b *binaryProcess) stopGracefully(t *testing.T) {
	t.Helper()

	if err := b.checkDead(); err != nil {
		t.Fatalf("binarka zomrela pred ukončením: %v", err)
	}

	if err := syscall.Kill(b.cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM pid %d: %v", b.cmd.Process.Pid, err)
	}

	select {
	case err := <-b.done:
		b.reaped.Store(true)
		if err != nil {
			t.Fatalf("exit s chybou (%v); tail logu:\n%s", err, b.tail(30))
		}
	case <-time.After(openapiShutdownTimeout):
		_ = b.cmd.Process.Kill()
		<-b.done
		b.reaped.Store(true)
		t.Fatalf("proces neukončil do %s po SIGTERM; tail logu:\n%s",
			openapiShutdownTimeout, b.tail(30))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
