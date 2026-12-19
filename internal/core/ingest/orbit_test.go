// Orbit client testy (requirement) — nad httptest, bez siete ani DB.
// Krytie: tvary odpovedí per (state NOISY/TROUBLED/SILENT
// trend[], lastFinding, maxSeverityRecent; executions s findings[] + prompt),
// normatívna cesta /api/agents/… (§2.1), 404 → ErrEndpointNotFound
// 2 s rozpočet GetExecutions (AC), žiadny auth header (§3.5)
// malformed JSON, tolerancia voči neznámemu obalu a neznámym poliam.
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// stubServer — odpovie body s statusom; zaznamená cesty a hlavičky posledného
// volania (testy auth + URL join).
type stubServer struct {
	t          *testing.T
	status     int
	body       string
	delay      time.Duration
	path       string
	requestURI string // wire-form (escaped) — r.URL.Path prichádza už dekódovaný
	authHead   string
	calls      int
}

func newStub(t *testing.T, status int, body string, delay time.Duration) (*OrbitClient, *stubServer) {
	t.Helper()
	st := &stubServer{t: t, status: status, body: body, delay: delay}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.calls++
		st.path = r.URL.Path
		st.requestURI = r.RequestURI
		st.authHead = r.Header.Get("Authorization")
		if st.delay > 0 {
			select {
			case <-time.After(st.delay):
			case <-r.Context().Done():
				return
			}
		}
		if st.status != http.StatusOK {
			http.Error(w, st.body, st.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(st.body))
	}))
	t.Cleanup(srv.Close)
	// base s /api prefixom + koncovým "/" — overí oříznutie aj priloženie
	// (pravidlo spájania z hlavičky orbit.go).
	return NewOrbitClient(srv.URL+"/api/", nil), st
}

const envSummaryBody = `{
	"sources": [
		{"source": "loki", "state": "TROUBLED",
		 "trend": [{"ts": "2026-09-05T10:00:00Z", "count": 3}, "skok"],
		 "lastFinding": {"severity": "high", "flow": "loki_app_logs", "extra": 1},
		 "maxSeverityRecent": "high"},
		{"source": "prometheus", "state": "NOISY",
		 "trend": [], "lastFinding": null, "maxSeverityRecent": "",
		 "neznamePole": "tolerovat"},
		{"source": "tempo", "state": "SILENT"},
		{"source": "buducnost", "state": "WEIRD-STAV"}
	],
	"generatedAt": "2026-09-05T12:00:00Z"
}`

func TestOrbitEnvironmentSummaryParse(t *testing.T) {
	client, st := newStub(t, http.StatusOK, envSummaryBody, 0)

	got, err := client.GetEnvironmentSummary(context.Background())
	if err != nil {
		t.Fatalf("GetEnvironmentSummary: %v", err)
	}
	if st.path != "/api/agents/environment-summary" {
		t.Errorf("cesta = %q, normatívna docs/02 §2.1 = /api/agents/environment-summary", st.path)
	}
	if st.authHead != "" {
		t.Errorf("Authorization header poslán (%q) — Orbit API je bez auth (docs/01 §3.5)", st.authHead)
	}
	if len(got.Sources) != 4 {
		t.Fatalf("sources = %d, chcelo sa 4", len(got.Sources))
	}

	loki := got.Sources[0]
	if loki.Source != "loki" || loki.State != "TROUBLED" {
		t.Errorf("zdroj0 = %s/%s", loki.Source, loki.State)
	}
	if len(loki.Trend) != 2 {
		t.Errorf("trend prvkov = %d, chcelo sa 2 (heterogénne prvky musia prežiť)", len(loki.Trend))
	}
	if len(loki.LastFinding) == 0 || !json.Valid(loki.LastFinding) {
		t.Errorf("lastFinding = %s, mal byť surovy JSON verbatim", loki.LastFinding)
	}
	if loki.MaxSeverityRecent != "high" {
		t.Errorf("maxSeverityRecent = %q", loki.MaxSeverityRecent)
	}
	// neznámy stav sa NEzhadzuje — obmedzuje až DB CHECK, klient je tolerantný.
	if got.Sources[3].State != "WEIRD-STAV" {
		t.Errorf("neznámy stav zahodený: %q", got.Sources[3].State)
	}
}

func TestOrbitExecutionsParseShapes(t *testing.T) {
	const prompt = "analyzuj okno 10:00-10:05"
	const findings = `[{"severity":"critical","description":"disk full","evidence":"host:h1"}]`
	// LIVE kľúče (probe 2026-10-21, requirement): executedAt/flowName/
	// windowFrom/windowTo — vymyslené timestamp/flow by mapovanie neoverili.
	const exec = `{"flowName":"loki_app_logs","status":"anomalies_found","executedAt":"2026-10-21T14:05:31Z","windowFrom":"2026-10-21T14:00:20Z","windowTo":"2026-10-21T14:05:20Z","prompt":"` + prompt + `","findings":` + findings + `}`
	cases := []struct {
		name string
		body string
	}{
		{"envelope", `{"executions": [` + exec + `]}`},
		{"top-level array", `[` + exec + `]`},
		{"single object", exec},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, st := newStub(t, http.StatusOK, tc.body, 0)
			execs, err := client.GetExecutions(context.Background(), "loki_app_logs")
			if err != nil {
				t.Fatalf("GetExecutions: %v", err)
			}
			if st.path != "/api/agents/executions/loki_app_logs" {
				t.Errorf("cesta = %q", st.path)
			}
			if st.authHead != "" {
				t.Errorf("auth header poslán: %q", st.authHead)
			}
			if len(execs) != 1 {
				t.Fatalf("executions = %d, chcelo sa 1", len(execs))
			}
			e := execs[0]
			if e.Flow != "loki_app_logs" {
				t.Errorf("flow = %q, chcelo sa %q (live kľúč flowName)", e.Flow, "loki_app_logs")
			}
			if e.Timestamp != "2026-10-21T14:05:31Z" {
				t.Errorf("timestamp = %q, chcelo sa %q (live kľúč executedAt)", e.Timestamp, "2026-10-21T14:05:31Z")
			}
			if e.WindowFrom != "2026-10-21T14:00:20Z" || e.WindowTo != "2026-10-21T14:05:20Z" {
				t.Errorf("window = %q..%q", e.WindowFrom, e.WindowTo)
			}
			if e.Prompt != prompt {
				t.Errorf("prompt = %q, chcelo sa %q (F-104: prompt musí prežiť)", e.Prompt, prompt)
			}
			if len(e.Findings) != 1 || e.Findings[0].Severity != "critical" ||
				e.Findings[0].Description != "disk full" || e.Findings[0].Evidence != "host:h1" {
				t.Errorf("findings = %+v", e.Findings)
			}
		})
	}
}

func TestOrbitExecutionsPathEscape(t *testing.T) {
	client, st := newStub(t, http.StatusOK, `[]`, 0)
	if _, err := client.GetExecutions(context.Background(), "a/b c"); err != nil {
		t.Fatalf("GetExecutions: %v", err)
	}
	// flow je jeden cestový segment: / aj medzera musia ísť escaped po drôtte.
	if !strings.HasPrefix(st.requestURI, "/api/agents/executions/") ||
		!strings.Contains(st.requestURI, "a%2Fb%20c") {
		t.Errorf("flow nie je escaped ako cestový segment: %q", st.requestURI)
	}
}

func TestOrbitExecutionsEmptyFlow(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `[]`, 0)
	if _, err := client.GetExecutions(context.Background(), "  "); err == nil {
		t.Fatal("prázdne flow malo vrátiť chybu (inak by volal koreň executions/)")
	}
}

func TestOrbit404IsTypedNotFound(t *testing.T) {
	client, _ := newStub(t, http.StatusNotFound, `{"error":"no route"}`, 0)
	_, err := client.GetEnvironmentSummary(context.Background())
	if !errors.Is(err, ErrEndpointNotFound) {
		t.Fatalf("404 nevrátila ErrEndpointNotFound: %v", err)
	}
	if !strings.Contains(err.Error(), "environment-summary") {
		t.Errorf("chyba neobsahuje cestu (laditeľnosť WARNING-u v loopu): %v", err)
	}
}

func TestOrbit500IsNotTypedNotFound(t *testing.T) {
	client, _ := newStub(t, http.StatusInternalServerError, `boom`, 0)
	_, err := client.GetEnvironmentSummary(context.Background())
	if err == nil {
		t.Fatal("500 mala byť chyba")
	}
	if errors.Is(err, ErrEndpointNotFound) {
		t.Error("500 nesmie byť ErrEndpointNotFound (iný dôvod, iný log, iný postup)")
	}
}

// AC requirement: executions fetch < 2 s. Deadline viaže GetExecutions
// sama (context.WithTimeout), preto test injektuje client s dlhým timeoutom
// — ak by niekto vyhodil budget z funkcie, test padne (client timeout ho
// nezachráni).
func TestOrbitExecutionsBudgetEnforced(t *testing.T) {
	if NewOrbitClient("http://x", nil).execBudget != 2*time.Second {
		t.Fatal("default execBudget musí byť 2 s (AC T-105)")
	}
	client, _ := newStub(t, http.StatusOK, `[]`, 300*time.Millisecond)
	client.http = &http.Client{Timeout: 30 * time.Second} // zámerne nad budgetom
	client.execBudget = 50 * time.Millisecond

	start := time.Now()
	_, err := client.GetExecutions(context.Background(), "flow")
	if err == nil {
		t.Fatal("pomaly server mal skončiť deadline chybou")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("chyba nie je DeadlineExceeded: %v", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("budget neúčinný: trvanie %v >> 50 ms", d)
	}
}

// env-summary dedí timeout vloženej *http.Client (druhý stupeň ochrany).
func TestOrbitEnvSummaryClientTimeout(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, envSummaryBody, 300*time.Millisecond)
	client.http = &http.Client{Timeout: 50 * time.Millisecond}
	if _, err := client.GetEnvironmentSummary(context.Background()); err == nil {
		t.Fatal("timeout klienta mal byť chyba")
	}
}

func TestOrbitMalformedJSON(t *testing.T) {
	t.Run("summary", func(t *testing.T) {
		client, _ := newStub(t, http.StatusOK, `toto nie je json`, 0)
		if _, err := client.GetEnvironmentSummary(context.Background()); err == nil {
			t.Fatal("malformed JSON mal byť chyba (žiadny tichý empty success)")
		}
	})
	t.Run("executions", func(t *testing.T) {
		client, _ := newStub(t, http.StatusOK, `{broken`, 0)
		if _, err := client.GetExecutions(context.Background(), "flow"); err == nil {
			t.Fatal("malformed JSON mal byť chyba")
		}
	})
}

func TestSnapshotsConversion(t *testing.T) {
	now := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	client, _ := newStub(t, http.StatusOK, envSummaryBody, 0)
	sum, err := client.GetEnvironmentSummary(context.Background())
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	snaps := sum.Snapshots(now)
	if len(snaps) != 4 {
		t.Fatalf("snapshots = %d, chcelo sa 4", len(snaps))
	}

	loki := snaps[0]
	if loki.Source != "loki" || loki.State != "TROUBLED" || !loki.SyncedAt.Equal(now) {
		t.Errorf("snapshot0 = %+v", loki)
	}
	if !json.Valid(loki.Trend) || loki.Trend[0] != '[' {
		t.Errorf("trend nie je JSON pole: %s", loki.Trend)
	}
	if loki.LastFinding == nil || loki.MaxSeverityRecent != "high" {
		t.Errorf("lastFinding/maxSeverity stratene: %+v", loki)
	}

	prom := snaps[1]
	// prázdny trend ostáva nil DTO; NOT NULL jsonb stĺpec rieši repo
	// (trendParam nil → '[]'), DTO nemusí klamať o obsahu.
	if prom.Trend != nil && prom.Trend[0] != '[' {
		t.Errorf("trend ak nie je nil, musí byť JSON pole: %s", prom.Trend)
	}
	if prom.LastFinding != nil {
		t.Errorf("lastFinding null → nil (NULL v DB), dostal som %s", prom.LastFinding)
	}
	if prom.MaxSeverityRecent != "" {
		t.Errorf("maxSeverityRecent prázdny reťazec → NULL cesty, dostal %q", prom.MaxSeverityRecent)
	}
}

func TestSnapshotsSkipsEmptySourceName(t *testing.T) {
	sum := EnvironmentSummary{Sources: []EnvSource{{Source: ""}, {Source: "ok", State: "SILENT"}}}
	snaps := sum.Snapshots(time.Now())
	if len(snaps) != 1 || snaps[0].Source != "ok" {
		t.Fatalf("prázdne meno zdroja nemalo mať riadok: %+v", snaps)
	}
}

// --- requirement S3: Render* varianty pre orbit tool handlery ----------

// TestOrbitRenderEnvironmentSummaryFallbackShape — tolerantná cesta: vrchné
// pole (bez obálky "sources") aj objekt bez sources → bez chyby (prázdny
// zoznam → prázdny výstup).
func TestOrbitRenderEnvironmentSummaryFallbackShape(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `[{"sourceName":"tempo","state":"SILENT"}]`, 0)
	out, err := client.RenderEnvironmentSummary(context.Background())
	if err != nil {
		t.Fatalf("vrchné pole: %v", err)
	}
	if !strings.Contains(out, "tempo | SILENT | vitality=0 | errorRate=0 | anomalyRate=0") {
		t.Fatalf("vrchné pole render = %q", out)
	}

	client2, _ := newStub(t, http.StatusOK, `{"generatedAt":"2026-10-13T00:00:00Z"}`, 0)
	out2, err := client2.RenderEnvironmentSummary(context.Background())
	if err != nil {
		t.Fatalf("objekt bez sources: %v", err)
	}
	if out2 != "" {
		t.Fatalf("objekt bez sources → %q, očakávam prázdny výstup", out2)
	}
}

// TestOrbitRenderEnvironmentSummaryDecodeError — nevalidný tvar sources
// (string namiesto poľa/objektu) → honest decode error s kontextom cesty;
// pokrýva derr vetvu orbitEnvDecodeErr (S1192 + new-code
// coverage fix, requirement S7).
func TestOrbitRenderEnvironmentSummaryDecodeError(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `{"sources":"nope"}`, 0)
	_, err := client.RenderEnvironmentSummary(context.Background())
	if err == nil {
		t.Fatal("nevalidné sources: očakávam decode error")
	}
	if !strings.Contains(err.Error(), "environment-summary decode") {
		t.Fatalf("chyba = %v, očakávam kontext environment-summary decode", err)
	}
}

// TestOrbitGetEnvironmentSummaryDecodeError — obálka sources s nevalidným
// obsahom (string namiesto poľa) → honest decode error aj v GetEnvironmentSummary
// (unmarshal-items vetva); pokrýva orbitEnvDecodeErr v tejto ceste
// (new-code coverage, requirement S7).
func TestOrbitGetEnvironmentSummaryDecodeError(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `{"sources":"nope"}`, 0)
	_, err := client.GetEnvironmentSummary(context.Background())
	if err == nil {
		t.Fatal("nevalidné sources: očakávam decode error")
	}
	if !strings.Contains(err.Error(), "environment-summary decode") {
		t.Fatalf("chyba = %v, očakávam kontext environment-summary decode", err)
	}
}

// liveEnvSummaryBody — LIVE tvar env-summary (probe 2026-10-13): sourceName/
// sourceContext/vitality/state/errorRate/anomalyRate + extra polia (musia sa
// tolerantne ignorovať — nikdy sa nerenderujú).
const liveEnvSummaryBody = `{"sources":[
	{"sourceName":"tempo","sourceContext":"observability","vitality":0,"state":"SILENT",
	 "errorRate":0.8857142857142857,"anomalyRate":0.7058823529411765,
	 "lastFinding":"x","trend":["noisy"],"labels":{"a":"b"},"neznamePole":"tolerovat"},
	{"sourceName":"kube-apiserver","state":"NOISY","vitality":2,"errorRate":1,"anomalyRate":0.5}
]}`

// TestOrbitRenderEnvironmentSummaryLive — tolerantný parse live tvaru
// (neznáme polia ignorované, chýbajúce voliteľné polia OK), kompaktné riadky
// (zaokrúhlené rates), normatívna cesta a žiadny auth header.
func TestOrbitRenderEnvironmentSummaryLive(t *testing.T) {
	client, st := newStub(t, http.StatusOK, liveEnvSummaryBody, 0)

	out, err := client.RenderEnvironmentSummary(context.Background())
	if err != nil {
		t.Fatalf("RenderEnvironmentSummary: %v", err)
	}
	if st.path != "/api/agents/environment-summary" {
		t.Errorf("cesta = %q, očakávam /api/agents/environment-summary", st.path)
	}
	if st.authHead != "" {
		t.Errorf("Authorization header poslaný (%q) — Orbit API je bez auth (docs/01 §3.5)", st.authHead)
	}
	for _, want := range []string{
		"tempo | observability | SILENT | vitality=0 | errorRate=0.886 | anomalyRate=0.706",
		"kube-apiserver | NOISY | vitality=2 | errorRate=1 | anomalyRate=0.5",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	// extra polia sa NERENDERUJÚ (bounded compact riadok).
	for _, forbidden := range []string{"lastFinding", "neznamePole", "tolerovat", "trend"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("extra pole %q preteká do výstupu:\n%s", forbidden, out)
		}
	}
	// Issue #253 D2: uložený render je plný — oba zdroje, žiadny strop riadku
	// ani tail-keep hlavička/príznak.
	if got := len(strings.Split(out, "\n")); got != 2 {
		t.Fatalf("riadkov = %d, očakávam 2 (všetky zdroje):\n%s", got, out)
	}
	for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix, "…(+"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("plný render obsahuje %q:\n%s", forbidden, out)
		}
	}
}

// TestOrbitRenderExecutionsContextHonoring — Render* variant NEVÄŽE 2 s budget
// (ten ostáva len v GetExecutions pre requirement ingest cestu): pomalá odpoveď
// (2.1 s) pod deadline-om volajúceho (3 s — tool katalóg t30s scenár) MUSÍ
// uspieť; so starým budgetom by skončila DeadlineExceeded.
func TestOrbitRenderExecutionsContextHonoring(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `[{"flowName":"f1","status":"ok","findings":[]}]`, 2100*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	out, err := client.RenderExecutions(ctx, "f1")
	if err != nil {
		t.Fatalf("RenderExecutions po 2.1 s zlyhal (2 s clamp ostal?): %v", err)
	}
	if d := time.Since(start); d < 2*time.Second {
		t.Fatalf("odpoveď prišla za %v (< 2 s) — fixture nepreveril clamp", d)
	}
	if out != "f1 | ok | findings=0" {
		t.Fatalf("výstup = %q, očakávam presne %q", out, "f1 | ok | findings=0")
	}
}

// TestOrbitRenderExecutionsCallerDeadlineHonored — kratší deadline volajúceho
// sa ctí (ctx-honoring variant + transport): 50 ms ctx, 300 ms server →
// DeadlineExceeded.
func TestOrbitRenderExecutionsCallerDeadlineHonored(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `[]`, 300*time.Millisecond)
	client.http = &http.Client{Timeout: 30 * time.Second} // zámerne nad ctx stropom

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.RenderExecutions(ctx, "flow")
	if err == nil {
		t.Fatal("pomalý server mal skončiť deadline chybou")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("chyba nie je DeadlineExceeded: %v", err)
	}
}

// TestOrbitRenderExecutionsEmpty — prázdne flow → chyba (zdieľaná validácia);
// `[]` (live tvar) → prázdny výstup bez chyby.
func TestOrbitRenderExecutionsEmpty(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, `[]`, 0)
	if _, err := client.RenderExecutions(context.Background(), "  "); err == nil {
		t.Fatal("prázdne flow malo vrátiť chybu")
	}
	out, err := client.RenderExecutions(context.Background(), "flow")
	if err != nil {
		t.Fatalf("RenderExecutions: %v", err)
	}
	if out != "" {
		t.Fatalf("prázdny zoznam → %q, očakávam prázdny výstup", out)
	}
}

// liveExecutionJSON — výrez LIVE odpovede Orbit API (probe 2026-10-21,
// /tmp/gnot-audit/adv_review/orbit_exec.json, flow regex-error-scanner):
// kľúče executedAt/flowName/windowFrom/windowTo + findings s kľúčmi
// severity/description/evidence. Fixture drží REÁLNY tvar odpovede — kľúče
// timestamp/flow z pôvodného DTO by regresiu nezachytili (requirement).
const liveExecutionJSON = `{
  "id": "6b1f7c1e-0f1a-4a0e-9f0e-2b7c1e0f1a4a",
  "flowName": "regex-error-scanner",
  "flowType": "JS",
  "source": "loki",
  "windowFrom": "2026-10-21T14:00:20Z",
  "windowTo": "2026-10-21T14:05:20Z",
  "executedAt": "2026-10-21T14:05:31Z",
  "executedAtMillis": 1761055531000,
  "status": "ANOMALIES_FOUND",
  "summary": "3 pattern(s) matched in 498 log lines",
  "findings": [
    {"severity": "high", "description": "Log line contains ERROR keyword (37 match(es))",
     "evidence": "[2026-10-21T14:05:11Z] component=gitlab-shell subcomponent=gitlab-shell msg=\"Internal API error\" status=404"},
    {"severity": "medium", "description": "Timeout or deadline exceeded detected (3 match(es))"}
  ]
}`

// TestOrbitExecutionsLiveShapeDecode — AK-1 (requirement) na úrovni DTO
// live odpoveď musí naplniť Timestamp (executedAt), Flow (flowName), obe hrany
// incident window aj findings (severity/description/evidence). Pred fixom boli
// Timestamp/Flow prázdne a findings identita sa nedala citovať.
func TestOrbitExecutionsLiveShapeDecode(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, "["+liveExecutionJSON+"]", 0)
	execs, err := client.GetExecutions(context.Background(), "regex-error-scanner")
	if err != nil {
		t.Fatalf("GetExecutions: %v", err)
	}
	if len(execs) != 1 {
		t.Fatalf("executions = %d, chcelo sa 1", len(execs))
	}
	e := execs[0]
	if e.Timestamp != "2026-10-21T14:05:31Z" {
		t.Errorf("timestamp = %q, chcelo sa 2026-10-21T14:05:31Z (executedAt)", e.Timestamp)
	}
	if e.Flow != "regex-error-scanner" {
		t.Errorf("flow = %q, chcelo sa regex-error-scanner (flowName)", e.Flow)
	}
	if e.WindowFrom != "2026-10-21T14:00:20Z" || e.WindowTo != "2026-10-21T14:05:20Z" {
		t.Errorf("window = %q..%q", e.WindowFrom, e.WindowTo)
	}
	if e.Prompt != "" {
		t.Errorf("prompt = %q, live odpoveď prompt nemá (summary sa NEmapuje — D2)", e.Prompt)
	}
	if len(e.Findings) != 2 {
		t.Fatalf("findings = %d, chcelo sa 2", len(e.Findings))
	}
	if string(e.Findings[0].Severity) != "high" ||
		e.Findings[0].Description != "Log line contains ERROR keyword (37 match(es))" ||
		!strings.Contains(e.Findings[0].Evidence, "component=gitlab-shell") {
		t.Errorf("findings[0] = %+v", e.Findings[0])
	}
}

// TestOrbitRenderExecutionsLiveShape — AK-2 (requirement) + D6 (issue
// #253): každý riadok renderu začína reálnym timestampom, nesie flow/status,
// incident window a identitu VŠETKÝCH nálezov (live fixture má 2 — pôvodný
// render kreslil len prvý, čo bol data loss). Riadok už nemá 512 B strop:
// uložený dôkaz sa neorezáva.
func TestOrbitRenderExecutionsLiveShape(t *testing.T) {
	client, _ := newStub(t, http.StatusOK, "["+liveExecutionJSON+"]", 0)
	out, err := client.RenderExecutions(context.Background(), "regex-error-scanner")
	if err != nil {
		t.Fatalf("RenderExecutions: %v", err)
	}
	for _, want := range []string{
		"2026-10-21T14:05:31Z | regex-error-scanner | ANOMALIES_FOUND",
		"window=2026-10-21T14:00:20Z..2026-10-21T14:05:20Z",
		"findings=2",
		"finding=high: Log line contains ERROR keyword (37 match(es)) @[2026-10-21T14:05:11Z] component=gitlab-shell",
		"finding=medium: Timeout or deadline exceeded detected (3 match(es))",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("výstup neobsahuje %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "…[skrátené]") || strings.Contains(out, textutil.TruncationFlagLinePrefix) {
		t.Fatalf("uložený dôkaz nesie marker orezania:\n%s", out)
	}
}

// TestOrbitStoredRenderFull — D2: uložený orbit_* render je PLNÝ —
// 150 zdrojov (nad bývalý strop 100) → 150 riadkov; executions s viacerými
// findings a dlhým promptom/description/evidence → nič sa nestratí (žiadny
// 512 B ani rune strop, žiadne "…(+N)").
func TestOrbitStoredRenderFull(t *testing.T) {
	t.Run("env summary 150 sources", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`{"sources":[`)
		for i := 0; i < 150; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{"sourceName":"src-%03d","state":"NOISY"}`, i)
		}
		sb.WriteString(`]}`)
		client, _ := newStub(t, http.StatusOK, sb.String(), 0)
		out, err := client.RenderEnvironmentSummary(context.Background())
		if err != nil {
			t.Fatalf("RenderEnvironmentSummary: %v", err)
		}
		if got := len(strings.Split(out, "\n")); got != 150 {
			t.Fatalf("zdrojov v uloženom renderi = %d, očakávam 150:\n%s", got, out)
		}
		for _, forbidden := range []string{textutil.TailKeepMarkerPrefix, textutil.TruncationFlagLinePrefix, "…(+"} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("plný render obsahuje %q", forbidden)
			}
		}
		if !strings.Contains(out, "src-000") || !strings.Contains(out, "src-149") {
			t.Fatalf("plný render stratil prvý/posledný zdroj")
		}
	})

	t.Run("executions all findings + full prompt", func(t *testing.T) {
		longDesc := strings.Repeat("d", 300)
		longEvidence := strings.Repeat("e", 400)
		longPrompt := strings.Repeat("p", 1000)
		body := fmt.Sprintf(`[{"flowName":"f","status":"ok","executedAt":"2026-10-21T14:05:31Z",`+
			`"findings":[{"severity":"high","description":%q,"evidence":%q},`+
			`{"severity":"medium","description":"druhy nalez"}],"prompt":%q}]`, longDesc, longEvidence, longPrompt)
		client, _ := newStub(t, http.StatusOK, body, 0)
		out, err := client.RenderExecutions(context.Background(), "f")
		if err != nil {
			t.Fatalf("RenderExecutions: %v", err)
		}
		for _, want := range []string{longDesc, longEvidence, "finding=medium: druhy nalez", longPrompt, "findings=2"} {
			if !strings.Contains(out, want) {
				t.Fatalf("uložený render stratil segment (dĺžka %d):\n%s", len(want), out)
			}
		}
		if strings.Contains(out, "…[skrátené]") || strings.Contains(out, textutil.TruncationFlagLinePrefix) || strings.Contains(out, "…") {
			t.Fatalf("uložený render obsahuje marker orezania:\n%s", out)
		}
	})
}

// TestOrbitFlowNames — P-7 rezíduum: GET /agents/flows je jediný
// summary-style zdroj reálnych flow mien (Orbit AgentFlowController.getFlows,
// permitAll). Tolerantný decode holého poľa aj obálky {"flows":[…]}; prázdne
// pole je platný výsledok (žiadne flowy), nie chyba — inak by guidance gate
// nerozlíšil "Orbit nemá flowy" od "Orbit zlyhal".
func TestOrbitFlowNames(t *testing.T) {
	cases := []struct {
		name string
		body string
		want []string
	}{
		{"holé pole (live tvar)", `["demo_pp_injection","regex-error-scanner"]`, []string{"demo_pp_injection", "regex-error-scanner"}},
		{"obálka", `{"flows":["demo_pp_injection"]}`, []string{"demo_pp_injection"}},
		{"prázdne pole", `[]`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, st := newStub(t, http.StatusOK, tc.body, 0)
			got, err := client.GetFlowNames(context.Background())
			if err != nil {
				t.Fatalf("GetFlowNames: %v", err)
			}
			if st.path != "/api/agents/flows" {
				t.Errorf("cesta = %q, chcelo sa /api/agents/flows", st.path)
			}
			if st.authHead != "" {
				t.Errorf("Authorization poslaný (%q) — Orbit API je bez auth (docs/01 §3.5)", st.authHead)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("flowy = %v, chcelo sa %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("flowy[%d] = %q, chcelo sa %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestOrbitFlowNamesErrors — chybové cesty musia byť chyba (guidance gate ich
// loguje a bullet skipne): 404 typizovane, neplatný JSON s kontextom cesty.
func TestOrbitFlowNamesErrors(t *testing.T) {
	t.Run("404", func(t *testing.T) {
		client, _ := newStub(t, http.StatusNotFound, `{"error":"no route"}`, 0)
		if _, err := client.GetFlowNames(context.Background()); !errors.Is(err, ErrEndpointNotFound) {
			t.Fatalf("404 nevrátila ErrEndpointNotFound: %v", err)
		}
	})
	t.Run("neplatný JSON", func(t *testing.T) {
		client, _ := newStub(t, http.StatusOK, `{"flows":"nie-pole"}`, 0)
		_, err := client.GetFlowNames(context.Background())
		if err == nil || !strings.Contains(err.Error(), "flows decode") {
			t.Fatalf("decode chyba bez kontextu (flows decode): %v", err)
		}
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
