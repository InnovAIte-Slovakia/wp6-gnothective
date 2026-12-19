//go:build e2e

// HTTP sondy, poll helper, čítač Prometheus expozície a graciálne ukončenie.
//
// Expoziícia sa parsuje minimálným vlastným čítačom (rovnaké rozhodnutie
// ako metrics_scrape_contract_test.go — žiadna závislosť na expfmt):
// mená sérií drží kontrakt §2.8 presne (otelprom s UnderscoreEscapingWith
// Suffixes, metrics.go:72), takže zhoda reťazca mena je kanonická.
// Log kontrak (fáza g): kľúče po premenovaní (telemetry/slog.go:107-115)
// — "level" ostáva, msg→"message"; ERROR riadok = podslov reťazca
// "level":"ERROR"; gráciálna sekvencia = "shutting down" + "stopped"
// (main.go:577,591).
package functest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

var e2eHTTP = &http.Client{Timeout: 8 * time.Second}

// -- poll helper ---------------------------------------------------------------

// pollUntil — deterministicky NIE spanie: krátky pokus, strop, zdvojený
// interval len medzi pokusmi. OK okamžite vráti poslednú platnú hodnotu;
// na stropne Fatalf z poslednou chybou (žiadny silent timeout).
func pollUntil[T any](
	t *testing.T,
	ctx context.Context,
	timeout, every time.Duration,
	desc string,
	attempt func(context.Context) (T, bool, error),
) T {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error

	for {
		actx, cancel := context.WithTimeout(ctx, e2eAttemptWindow)
		val, ok, err := attempt(actx)
		cancel()
		if err != nil {
			lastErr = err
		}
		if ok {
			return val
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				t.Fatalf("%s: strop %v dozvuku nedosiahnutý (posledná chyba: %v)", desc, timeout, lastErr)
			}
			t.Fatalf("%s: strop %v nedosiahnutý", desc, timeout)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: kontext testu zrušený: %v", desc, ctx.Err())
		case <-time.After(every):
		}
	}
}

// -- HTTP sondy ----------------------------------------------------------------

func httpGet(ctx context.Context, url, authz string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", 0, err
	}
	if authz != "" {
		req.Header.Set("Authorization", "Bearer "+authz) // MONTOVANÁ auth: Bearer access token
	}
	resp, err := e2eHTTP.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", resp.StatusCode, err
	}
	return string(body), resp.StatusCode, nil
}

// attemptHealthz — 200 na /healthz; skorá smrť procesu je chyba pokusu
// s tail logom (rýchla červená s diagnostikou, nie 60-s hluché pollanie).
func attemptHealthz(ctx context.Context, svc *service) (bool, bool, error) {
	if err := svc.checkDead(); err != nil {
		return false, false, err
	}
	_, status, err := httpGet(ctx, e2eListenBase+"/healthz", "")
	return status == http.StatusOK, status == http.StatusOK, err
}

// attemptFlowsNonEmpty — inventár po prvom CONDITION evente (fáza c). GET
// /api/v1/flows je layer-1 read (protectRead LevelViewer, server.go:192), preto
// posiela Bearer viewer-token (e2eViewerToken) — cvičí tak MONTOVANÚ OIDC auth
// binárky (bez tokenu by nasadený authenticator vrátil 401, nie inventár).
func attemptFlowsNonEmpty(ctx context.Context) (bool, bool, error) {
	body, status, err := httpGet(ctx, e2eListenBase+"/api/v1/flows", e2eViewerToken)
	if err != nil {
		return false, false, fmt.Errorf("GET /api/v1/flows: %w", err)
	}
	if status != http.StatusOK {
		return false, false, fmt.Errorf("GET /api/v1/flows: HTTP %d", status)
	}
	var doc struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return false, false, fmt.Errorf("flows decode: %w", err)
	}
	return len(doc.Items) > 0, len(doc.Items) > 0, nil
}

// -- Prometheus expozícia --------------------------------------------------------

type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

var labelRE = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="([^"]*)"`)

// parseSamples — '<name>{k="v",…} <value>' + bezlabelová forma; HELP/TYPE
// a neznáme riadky preskočí (expozícia produkčného servíruje aj cudzie
// metadata — testu patria len vzorky).
func parseSamples(body string) []promSample {
	var out []promSample
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		s, ok := parseSample(line)
		if ok {
			out = append(out, s)
		}
	}
	return out
}

func parseSample(line string) (promSample, bool) {
	s := promSample{labels: map[string]string{}}
	rest := line
	if i := strings.IndexByte(line, '{'); i >= 0 {
		end := strings.LastIndexByte(line, '}')
		if end < i {
			return promSample{}, false
		}
		s.name = line[:i]
		for _, m := range labelRE.FindAllStringSubmatch(line[i+1:end], -1) {
			s.labels[m[1]] = m[2]
		}
		rest = line[end+1:]
	} else {
		f := strings.IndexAny(line, " \t")
		if f < 0 {
			return promSample{}, false
		}
		s.name = line[:f]
		rest = line[f:]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return promSample{}, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return promSample{}, false
	}
	s.value = v
	return s, true
}

func scrapeSamples(ctx context.Context) ([]promSample, error) {
	body, status, err := httpGet(ctx, e2eListenBase+"/metrics", "")
	if err != nil {
		return nil, fmt.Errorf("GET /metrics: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("GET /metrics: HTTP %d", status)
	}
	return parseSamples(body), nil
}

func counterSum(samples []promSample, name string) float64 {
	var sum float64
	for _, s := range samples {
		if s.name == name {
			sum += s.value
		}
	}
	return sum
}

// -- fázy d/e: sondy nad počítadlami ---------------------------------------------

type funnelCounters struct {
	routed      float64
	blacklisted float64
}

// attemptFunnelCounters — routed > 0 = funnel skutočne prijal eventy
// z priechodu dát (nie z fixtúry — negatívna kontrola v e2e_test.go).
func attemptFunnelCounters(ctx context.Context) (funnelCounters, bool, error) {
	samples, err := scrapeSamples(ctx)
	if err != nil {
		return funnelCounters{}, false, err
	}
	c := funnelCounters{
		routed:      counterSum(samples, telemetry.MetricFunnelL1RoutedTotal),
		blacklisted: counterSum(samples, telemetry.MetricFunnelL1BlacklistTotal),
	}
	return c, c.routed > 0, nil
}

type bandEvidence struct {
	scored int64
	total  float64
	byBand map[string]float64
}

var standardBands = map[string]bool{"P1": true, "P2": true, "P3": true, "P4": true}

func (b bandEvidence) hasStandardBand() bool {
	for band, v := range b.byBand {
		if standardBands[band] && v > 0 {
			return true
		}
	}
	return false
}

// attemptBandScrape — sum gnothective_funnel_l4_bands_total podľa labelu
// band (jediný povolený label, decision record).
func attemptBandScrape(ctx context.Context) (bandEvidence, error) {
	samples, err := scrapeSamples(ctx)
	if err != nil {
		return bandEvidence{}, err
	}
	b := bandEvidence{byBand: map[string]float64{}}
	for _, s := range samples {
		if s.name != telemetry.MetricFunnelL4BandsTotal {
			continue
		}
		b.byBand[s.labels["band"]] += s.value
		b.total += s.value
	}
	return b, nil
}

// -- fáza g: SIGTERM → exit 0 + log kontrakt -------------------------------------

// allowedErrorLines — podreťazce ERROR riadkov, ktoré scenár ZÁMERNE
// očakáva (napr. requirement hermetic DLQ e2e bez /v1/models → designed requirement
// fail-fast, investigate.go:641). Prázdne (nil) = pôvodný kontrakt nula
// ERROR; povolí sa vždy len riadok obsahujúci niektorý z podreťazcov.
func assertGracefulShutdown(t *testing.T, svc *service, allowedErrorLines ...string) {
	t.Helper()

	pid := svc.cmd.Process.Pid
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM pid %d: %v", pid, err)
	}

	var waitErr error
	select {
	case waitErr = <-svc.done:
		svc.reaped.Store(true)
	case <-time.After(e2eShutdownTimeout):
		_ = svc.cmd.Process.Kill()
		<-svc.done
		svc.reaped.Store(true)
		t.Fatalf("proces neukončil do %s po SIGTERM; tail logu:\n%s",
			e2eShutdownTimeout, svc.tail(30))
	}
	if waitErr != nil {
		t.Fatalf("exit kód %d (očakávam 0); tail logu:\n%s", exitCodeOf(waitErr), svc.tail(30))
	}
	assertLogContract(t, svc.readLogBytes(), allowedErrorLines...)
}

// assertLogContract — nula ERROR riadkov + o obe uzatváracie správy.
// Retrácia: boot logger (stderr) píše ERROR len pri fatálnej config
// chybě — tá by bola smrťou procesu skôr, takže nula je skutočný kontrakt
// prevádzky, nie dohoda nad potlačeným výstupom.
// allowedErrorLines — úzka výnimka pre scenáre s jedným známym designed
// ERROR riadkom (requirement S5): riadok obsahujúci niektorý z podreťazcov sa do
// počtu nezarátava; ostatné ERROR riadky padajú ďalej. Prázdne = bez výnimky.
func assertLogContract(t *testing.T, logs string, allowedErrorLines ...string) {
	t.Helper()

	errorLines := 0
	var samples []string
	var sawShutdown, sawStopped bool

	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, `"level":"ERROR"`) {
			if lineMatchesAny(line, allowedErrorLines) {
				continue // zámerný známy ERROR riadok scenára (requirement S5)
			}
			errorLines++
			if len(samples) < 5 {
				samples = append(samples, line)
			}
		}
		if strings.Contains(line, `"message":"shutting down"`) {
			sawShutdown = true
		}
		if strings.Contains(line, `"message":"stopped"`) {
			sawStopped = true
		}
	}

	if errorLines != 0 {
		t.Errorf("%d ERROR riadkov v logu (kontrakt: 0), ukážka:\n%s",
			errorLines, strings.Join(samples, "\n"))
	}
	if !sawShutdown {
		t.Errorf(`log neobsahuje "message":"shutting down" — graciálny rebríček nebehal`)
	}
	if !sawStopped {
		t.Errorf(`log neobsahuje "message":"stopped" — útlak nedokončil (workeri/flush)`)
	}
}

// lineMatchesAny — či riadok obsahuje niektorý z podreťazcov; prázdne
// položky sa ignorujú (nil → nikdy).
func lineMatchesAny(line string, subs []string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(line, sub) {
			return true
		}
	}
	return false
}

func exitCodeOf(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #45 rem-c1 D-1: httpGet + Authorization Bearer (e2eViewerToken) pre MONTOVANÚ auth; attemptFlowsNonEmpty posiela viewer token, healthz/metrics bez neho)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S5: assertGracefulShutdown/assertLogContract +allowedErrorLines podreťazce zámerných ERROR riadkov scenára; nil = pôvodný kontrakt nula ERROR, ostatní volajúci bez zmeny)
// Generated/modified by AI Kilo, used model litellm/glm-5.3
