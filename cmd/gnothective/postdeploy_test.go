// Testy post-deploy-check (review finding, D-2). Overujú presne to, čo AC
// žiada: starý image = FAIL s OBOMA SHA v hláške, nový image = PASS, neznámy
// očakávaný SHA = FAIL (nikdy tiché PASS), schema mismatch = FAIL, chýbajúci
// / nezdravý report_persistence = FAIL a behaviorálny test: 100 % UNRESOLVED =
// FAIL, aspoň jeden non-UNRESOLVED = PASS. HTTP cesta ide cez httptest (reálny
// JSON /healthz), DB cesta cez fake postDeployRunSource (logika hodnotenia je
// čistá funkcia — žiadny pgx.Rows mock netreba).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

const (
	// testPostDeployNewSHA — očakávaný SHA "nasadeného" image v testoch.
	testPostDeployNewSHA = "1111111111111111111111111111111111111111"
	// testPostDeployOldSHA — SHA starého image (incident ccedec0f doma).
	testPostDeployOldSHA = "ccedec0f00000000000000000000000000000000"
	// testPostDeploySchema — verzia schémy, ktorú "binárka" pozná.
	testPostDeploySchema = "36"
)

// testPostDeployRuns — fake zdroj behov (test DB mock).
type testPostDeployRuns struct {
	runs  []postDeployRun
	err   error
	calls int
	// perCall — voliteľné per-volanie odpovede (test --wait: prvý poll nič,
	// druhý poll dva nové behy). Ak je nil, použije sa runs.
	perCall [][]postDeployRun
}

func (f *testPostDeployRuns) recentRuns(context.Context, time.Time, int) ([]postDeployRun, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if len(f.perCall) > 0 {
		if f.calls <= len(f.perCall) {
			return f.perCall[f.calls-1], nil
		}
		return f.perCall[len(f.perCall)-1], nil
	}
	return f.runs, nil
}

// testCountPostDeployLines — počet CHECK riadkov s daným labelom (súhrn
// "PASS (4/4)" ani text hlášky sa nepočíta).
func testCountPostDeployLines(out, label string) int {
	count := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, label+"  ") {
			count++
		}
	}
	return count
}

// testPostDeployHealthServer — /healthz stub s konkrétnym telom.
func testPostDeployHealthServer(t *testing.T, body postDeployHealth) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// testPostDeployVerifier — verifier nad httptest serverom a fake zdrojom.
func testPostDeployVerifier(t *testing.T, body postDeployHealth, runs postDeployRunSource, opts postDeployOptions) postDeployVerifier {
	t.Helper()
	srv := testPostDeployHealthServer(t, body)
	client := srv.Client()
	url := srv.URL + postDeployHealthPath
	return postDeployVerifier{
		health:         func(ctx context.Context) (postDeployHealth, error) { return fetchPostDeployHealth(ctx, client, url) },
		runs:           runs,
		opts:           opts,
		expectedSchema: testPostDeploySchema,
	}
}

// TestCheckPostDeployBuildSHA — check 1 (stale/fresh/neznámy očakávaný SHA).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertions realigned to the English CLI text — "STALE" image marker, "cannot verify without an expected SHA" guard, "missing" dep detail and the --wait timeout wording emitted by postdeploy.go).
func TestCheckPostDeployBuildSHA(t *testing.T) {
	cases := []struct {
		name     string
		running  string
		expected string
		wantOK   bool
		wantSubs []string
	}{
		{
			name: "stale image — oba SHA v hlaske", running: testPostDeployOldSHA, expected: testPostDeployNewSHA,
			wantOK: false, wantSubs: []string{testPostDeployOldSHA, testPostDeployNewSHA, "STALE"},
		},
		{
			name: "fresh image", running: testPostDeployNewSHA, expected: testPostDeployNewSHA, wantOK: true,
		},
		{
			name: "kratky prefix ocakavaneho SHA", running: testPostDeployNewSHA, expected: testPostDeployNewSHA[:7], wantOK: true,
		},
		{
			name: "prilis kratky prefix nie je zhoda", running: testPostDeployNewSHA, expected: testPostDeployNewSHA[:6], wantOK: false,
		},
		{
			name: "neznámy očakávaný SHA = FAIL, nikdy tiche PASS", running: testPostDeployNewSHA, expected: "unknown",
			wantOK: false, wantSubs: []string{"cannot verify without an expected SHA"},
		},
		{
			name: "prazdny ocakavany SHA = FAIL", running: testPostDeployNewSHA, expected: "",
			wantOK: false, wantSubs: []string{"cannot verify without an expected SHA"},
		},
		{
			name: "stary image bez build_sha (pred D-1)", running: "", expected: testPostDeployNewSHA,
			wantOK: false, wantSubs: []string{"STALE", testPostDeployNewSHA},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkPostDeployBuildSHA(postDeployHealth{BuildSHA: tc.running}, tc.expected)
			if res.ok != tc.wantOK {
				t.Fatalf("ok = %v, chceme %v (detail=%q)", res.ok, tc.wantOK, res.detail)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.detail, sub) {
					t.Errorf("detail %q neobsahuje %q", res.detail, sub)
				}
			}
		})
	}
}

// TestCheckPostDeploySchemaVersion — check 2 (zhoda/nezhoda/starý image).
func TestCheckPostDeploySchemaVersion(t *testing.T) {
	cases := []struct {
		name     string
		running  string
		expected string
		wantOK   bool
		wantSubs []string
	}{
		{name: "zhoda", running: testPostDeploySchema, expected: testPostDeploySchema, wantOK: true},
		{
			name: "nezhoda — obe verzie v hlaske", running: "31", expected: testPostDeploySchema,
			wantOK: false, wantSubs: []string{"31", testPostDeploySchema},
		},
		{
			name: "stary image bez schema_version", running: "", expected: testPostDeploySchema,
			wantOK: false, wantSubs: []string{"schema_version", testPostDeploySchema},
		},
		{
			name: "neznama ocakavana verzia", running: testPostDeploySchema, expected: "unknown",
			wantOK: false, wantSubs: []string{"store.LatestMigration"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkPostDeploySchemaVersion(postDeployHealth{SchemaVersion: tc.running}, tc.expected)
			if res.ok != tc.wantOK {
				t.Fatalf("ok = %v, chceme %v (detail=%q)", res.ok, tc.wantOK, res.detail)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.detail, sub) {
					t.Errorf("detail %q neobsahuje %q", res.detail, sub)
				}
			}
		})
	}
}

// TestCheckPostDeployReportPersistence — check 4 (#199 dep v /healthz).
func TestCheckPostDeployReportPersistence(t *testing.T) {
	cases := []struct {
		name     string
		deps     map[string]string
		wantOK   bool
		wantSubs []string
	}{
		{name: "ok", deps: map[string]string{reportPersistenceDepName: "ok"}, wantOK: true},
		{
			name: "down", deps: map[string]string{reportPersistenceDepName: "down"},
			wantOK: false, wantSubs: []string{"down", "ok"},
		},
		{
			name: "chýbajúci dep (starý image)", deps: map[string]string{"db": "ok"},
			wantOK: false, wantSubs: []string{reportPersistenceDepName, "missing"},
		},
		{name: "ziadny deps agregat", deps: nil, wantOK: false, wantSubs: []string{"missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkPostDeployReportPersistence(postDeployHealth{Deps: tc.deps})
			if res.ok != tc.wantOK {
				t.Fatalf("ok = %v, chceme %v (detail=%q)", res.ok, tc.wantOK, res.detail)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.detail, sub) {
					t.Errorf("detail %q neobsahuje %q", res.detail, sub)
				}
			}
		})
	}
}

// TestEvaluatePostDeployBehaviour — check 3 (100 % UNRESOLVED = FAIL).
func TestEvaluatePostDeployBehaviour(t *testing.T) {
	t.Run("vsetko UNRESOLVED = FAIL (#209 nie je zivy)", func(t *testing.T) {
		res := evaluatePostDeployBehaviour([]postDeployRun{
			{investigationID: "inv-1", statuses: []string{agentloop.StatusUnresolved, agentloop.StatusUnresolved}},
			{investigationID: "inv-2", statuses: []string{agentloop.StatusUnresolved}},
		})
		if res.ok {
			t.Fatalf("ok = true, chceme FAIL; detail=%q", res.detail)
		}
		for _, sub := range []string{agentloop.StatusUnresolved, "#209", "3"} {
			if !strings.Contains(res.detail, sub) {
				t.Errorf("detail %q neobsahuje %q", res.detail, sub)
			}
		}
	})
	t.Run("aspon jeden non-UNRESOLVED = PASS", func(t *testing.T) {
		res := evaluatePostDeployBehaviour([]postDeployRun{
			{investigationID: "inv-1", statuses: []string{agentloop.StatusUnresolved, agentloop.StatusActive}},
			{investigationID: "inv-2", statuses: []string{agentloop.StatusUnresolved}},
		})
		if !res.ok {
			t.Fatalf("ok = false, chceme PASS; detail=%q", res.detail)
		}
		if !strings.Contains(res.detail, "inv-1") || !strings.Contains(res.detail, "inv-2") {
			t.Errorf("detail %q nemá ID overených investigácií", res.detail)
		}
	})
	t.Run("menej ako dve investigacie = FAIL", func(t *testing.T) {
		res := evaluatePostDeployBehaviour([]postDeployRun{{investigationID: "inv-1", statuses: []string{agentloop.StatusActive}}})
		if res.ok {
			t.Fatalf("ok = true, chceme FAIL; detail=%q", res.detail)
		}
		if !strings.Contains(res.detail, "2") {
			t.Errorf("detail %q nemá požadovaný počet behov", res.detail)
		}
	})
	t.Run("investigacia bez hypotez = FAIL", func(t *testing.T) {
		res := evaluatePostDeployBehaviour([]postDeployRun{
			{investigationID: "inv-1", statuses: []string{agentloop.StatusActive}},
			{investigationID: "inv-2"},
		})
		if res.ok {
			t.Fatalf("ok = true, chceme FAIL; detail=%q", res.detail)
		}
		if !strings.Contains(res.detail, "inv-2") {
			t.Errorf("detail %q nemá ID investigácie bez hypotéz", res.detail)
		}
	})
}

// TestFetchPostDeployHealth — JSON /healthz sa parsuje; non-200 aj nevalidný
// JSON sú chyba (brána nesmie hodnotiť, čo nevie prečítať).
func TestFetchPostDeployHealth(t *testing.T) {
	t.Run("platna odpoved", func(t *testing.T) {
		srv := testPostDeployHealthServer(t, postDeployHealth{
			BuildSHA: testPostDeployNewSHA, SchemaVersion: testPostDeploySchema,
			Deps: map[string]string{reportPersistenceDepName: "ok"},
		})
		hz, err := fetchPostDeployHealth(context.Background(), srv.Client(), srv.URL+postDeployHealthPath)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if hz.BuildSHA != testPostDeployNewSHA || hz.SchemaVersion != testPostDeploySchema {
			t.Errorf("parsovane hodnoty = %+v", hz)
		}
		if hz.Deps[reportPersistenceDepName] != "ok" {
			t.Errorf("deps[%s] = %q, chceme ok", reportPersistenceDepName, hz.Deps[reportPersistenceDepName])
		}
	})
	t.Run("non-200 = chyba", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		if _, err := fetchPostDeployHealth(context.Background(), srv.Client(), srv.URL); err == nil {
			t.Fatal("HTTP 503 musí byť chyba, nie ticho prázdne telo")
		}
	})
	t.Run("nevalidny JSON = chyba", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("not-json"))
		}))
		defer srv.Close()
		if _, err := fetchPostDeployHealth(context.Background(), srv.Client(), srv.URL); err == nil {
			t.Fatal("nevalidný JSON musí byť chyba")
		}
	})
}

// TestPostDeployVerifierStaleImageFails — AC dôkaz: starý image = exit 1
// a hláška menuje BEŽIACI aj OČAKÁVANÝ SHA.
func TestPostDeployVerifierStaleImageFails(t *testing.T) {
	runs := &testPostDeployRuns{runs: []postDeployRun{
		{investigationID: "inv-1", statuses: []string{agentloop.StatusActive, agentloop.StatusUnresolved}},
		{investigationID: "inv-2", statuses: []string{agentloop.StatusUnresolved}},
	}}
	v := testPostDeployVerifier(t, postDeployHealth{
		BuildSHA: testPostDeployOldSHA, SchemaVersion: testPostDeploySchema,
		Deps: map[string]string{reportPersistenceDepName: "ok"},
	}, runs, postDeployOptions{expectedSHA: testPostDeployNewSHA})
	var out bytes.Buffer
	if code := v.run(context.Background(), &out); code != 1 {
		t.Fatalf("exit = %d, chceme 1 (starý image); výstup:\n%s", code, out.String())
	}
	text := out.String()
	for _, sub := range []string{testPostDeployOldSHA, testPostDeployNewSHA, "STALE", postDeployFailLabel} {
		if !strings.Contains(text, sub) {
			t.Errorf("výstup neobsahuje %q:\n%s", sub, text)
		}
	}
}

// TestPostDeployVerifierFreshImagePasses — nový image + živá normalizácia +
// zdravé depy = exit 0, všetky štyri checky PASS.
func TestPostDeployVerifierFreshImagePasses(t *testing.T) {
	runs := &testPostDeployRuns{runs: []postDeployRun{
		{investigationID: "inv-1", statuses: []string{agentloop.StatusActive, agentloop.StatusUnresolved}},
		{investigationID: "inv-2", statuses: []string{agentloop.StatusEliminatedAll}},
	}}
	v := testPostDeployVerifier(t, postDeployHealth{
		BuildSHA: testPostDeployNewSHA, SchemaVersion: testPostDeploySchema,
		Deps: map[string]string{reportPersistenceDepName: "ok"},
	}, runs, postDeployOptions{expectedSHA: testPostDeployNewSHA})
	var out bytes.Buffer
	if code := v.run(context.Background(), &out); code != 0 {
		t.Fatalf("exit = %d, chceme 0 (čerstvý image); výstup:\n%s", code, out.String())
	}
	if got := testCountPostDeployLines(out.String(), postDeployPassLabel); got != 4 {
		t.Errorf("PASS riadkov = %d, chceme 4:\n%s", got, out.String())
	}
}

// TestPostDeployVerifierHealthFetchError — nedostupný /healthz nesmie skončiť
// tichým PASS: checky 1/2/4 FAILujú s tou istou príčinou, exit 1.
func TestPostDeployVerifierHealthFetchError(t *testing.T) {
	v := postDeployVerifier{
		health: func(context.Context) (postDeployHealth, error) {
			return postDeployHealth{}, errors.New("connection refused")
		},
		runs: &testPostDeployRuns{runs: []postDeployRun{
			{investigationID: "inv-1", statuses: []string{agentloop.StatusActive}},
			{investigationID: "inv-2", statuses: []string{agentloop.StatusUnresolved}},
		}},
		opts:           postDeployOptions{expectedSHA: testPostDeployNewSHA},
		expectedSchema: testPostDeploySchema,
	}
	var out bytes.Buffer
	if code := v.run(context.Background(), &out); code != 1 {
		t.Fatalf("exit = %d, chceme 1; výstup:\n%s", code, out.String())
	}
	if got := testCountPostDeployLines(out.String(), postDeployFailLabel); got != 3 {
		t.Errorf("FAIL riadkov = %d, chceme 3 (checky 1/2/4):\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "connection refused") {
		t.Errorf("výstup nemá príčinu:\n%s", out.String())
	}
}

// TestCollectPostDeployRunsWait — --wait: prvý poll nič, druhý dva nové behy
// = úspech; bez nových behov = timeout s jasnou hláškou (žiadne tiché PASS).
func TestCollectPostDeployRunsWait(t *testing.T) {
	t.Run("nove behy sa objavia", func(t *testing.T) {
		newRuns := []postDeployRun{
			{investigationID: "inv-1", statuses: []string{agentloop.StatusActive}},
			{investigationID: "inv-2", statuses: []string{agentloop.StatusUnresolved}},
		}
		src := &testPostDeployRuns{perCall: [][]postDeployRun{nil, newRuns}}
		runs, err := collectPostDeployRuns(context.Background(), src,
			postDeployOptions{wait: 2 * time.Second, poll: time.Millisecond}, time.Now())
		if err != nil {
			t.Fatalf("collect: %v", err)
		}
		if len(runs) != postDeployRunsRequired {
			t.Fatalf("behov = %d, chceme %d", len(runs), postDeployRunsRequired)
		}
		if src.calls < 2 {
			t.Errorf("volani zdroja = %d, chceme aspoň 2 (prvý poll prázdny)", src.calls)
		}
	})
	t.Run("timeout bez novych behov", func(t *testing.T) {
		src := &testPostDeployRuns{}
		_, err := collectPostDeployRuns(context.Background(), src,
			postDeployOptions{wait: 5 * time.Millisecond, poll: time.Millisecond}, time.Now())
		if err == nil {
			t.Fatal("timeout musí byť chyba (žiadne tiché PASS)")
		}
		if !strings.Contains(err.Error(), "new investigations") {
			t.Errorf("chyba %q neobsahuje hlášku o okne", err.Error())
		}
	})
	t.Run("bez wait = okamzite", func(t *testing.T) {
		src := &testPostDeployRuns{runs: []postDeployRun{
			{investigationID: "inv-1", statuses: []string{agentloop.StatusActive}},
			{investigationID: "inv-2", statuses: []string{agentloop.StatusUnresolved}},
		}}
		runs, err := collectPostDeployRuns(context.Background(), src, postDeployOptions{}, time.Now())
		if err != nil || len(runs) != postDeployRunsRequired {
			t.Fatalf("collect = %d behov, err=%v; chceme %d bez chyby", len(runs), err, postDeployRunsRequired)
		}
		if src.calls != 1 {
			t.Errorf("volani zdroja = %d, chceme 1 (žiadny polling)", src.calls)
		}
	})
}

// TestAppendPostDeployStatus — grupovanie riadkov SQL do behov.
func TestAppendPostDeployStatus(t *testing.T) {
	var runs []postDeployRun
	runs = appendPostDeployStatus(runs, "inv-1", agentloop.StatusActive)
	runs = appendPostDeployStatus(runs, "inv-1", agentloop.StatusUnresolved)
	runs = appendPostDeployStatus(runs, "inv-2", agentloop.StatusEliminatedAll)
	if len(runs) != 2 {
		t.Fatalf("behov = %d, chceme 2", len(runs))
	}
	if len(runs[0].statuses) != 2 || len(runs[1].statuses) != 1 {
		t.Fatalf("statusy = %+v", runs)
	}
}

// TestParsePostDeployFlags — default expected SHA = vlastný build, zlý
// argument = exit 2, --wait/--poll validácia.
func TestParsePostDeployFlags(t *testing.T) {
	t.Run("default expected SHA", func(t *testing.T) {
		opts, code := parsePostDeployFlags(nil, &bytes.Buffer{})
		if code != 0 {
			t.Fatalf("code = %d, chceme 0", code)
		}
		if opts.expectedSHA == "" {
			t.Fatal("expectedSHA nesmie byť prázdny (default = vlastný build SHA)")
		}
		if opts.baseURL != postDeployDefaultBaseURL || opts.timeout != postDeployDefaultTimeout {
			t.Errorf("defaulty = %+v", opts)
		}
	})
	t.Run("neznamy argument", func(t *testing.T) {
		if _, code := parsePostDeployFlags([]string{"--nope"}, &bytes.Buffer{}); code != 2 {
			t.Fatalf("code = %d, chceme 2", code)
		}
	})
	t.Run("zaporny wait", func(t *testing.T) {
		if _, code := parsePostDeployFlags([]string{"--wait", "-1s"}, &bytes.Buffer{}); code != 2 {
			t.Fatalf("code = %d, chceme 2", code)
		}
	})
	t.Run("nulovy poll", func(t *testing.T) {
		if _, code := parsePostDeployFlags([]string{"--poll", "0s"}, &bytes.Buffer{}); code != 2 {
			t.Fatalf("code = %d, chceme 2", code)
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
