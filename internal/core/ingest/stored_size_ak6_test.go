package ingest

// (review finding) AK-6 — meranie rastu ULOŽENÉHO dôkazu pred/po (before/after).
//
// Meria sa dĺžka výsledného textu (bajty) = proxy na `octet_length(raw_result::text)`
// v Postgrese (jsonb::text; obalové úvodzovky/escaping by škálovali OBE strany,
// pomer ostáva rovnaký). Syntetické fixtures, zdrojovo kvalifikované:
//
//   - litellm health: reálna 78-endpoint odpoveď testdata/litellm_health_78.json
//     (67 healthy + 11 unhealthy, AK-1 fixture). BEFORE = stará bounded podoba
//     z 9e7ec20 (counts riadok + prvých 10 unhealthy mien + " …(+N)", rez na
//     obsQueryMaxLineBytes); AFTER = plný render (counts + všetkých 78 mien).
//   - loki: obálka + počet riadkov z existujúcich obsquery test fixtures
//     (lokiEnvelopeTail, obsQueryDefaultLimit = 100) a telo riadku = syntetický
//     app-log JSON riadok testdata/synthetic_loki_app_logs.json (1357 B — nad
//     bývalým per-row capom 512 B). BEFORE = stará bounded vetva (per-riadový
//     rez 512 B + tail-keep na obsQueryDefaultLimit, bez JSON príznaku — príznak
//     je súčasť tejto zmeny, S5); AFTER = plný join všetkých riadkov.
//
// Čísla sú informatívne (t.Log) — test PINuje sémantiku (before stráca mená/body,
// after nič nestráca), nie pomer; pomer sa mení s fixtures a nesmie byť bránou.

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

const (
	ak6HealthFixturePath = "testdata/litellm_health_78.json"
	ak6RealLogFixture    = "../../../testdata/synthetic_loki_app_logs.json"
	// ak6OldUnhealthyCap — historický strop (liteLLMUnhealthyNamesMax = 10
	// v 9e7ec20); ho zrušil.
	ak6OldUnhealthyCap = 10
	// ak6LokiRows — počet riadkov = fetch cap (obsQueryDefaultLimit); stará
	// bounded vetva aj nový plný render vidia rovnaký počet riadkov, rozdiel je
	// len v per-riadovom 512 B capе.
	ak6LokiRows = 100
	// ak6ShortLokiRows — druhý (krátky) variant: dĺžky riadkov z existujúceho
	// test fixture (L00..L92) — ukazuje, že pri krátkych riadkoch je rast ~1×.
	ak6ShortLokiRows = 93
)

// ak6OldHealthRender — verbatim stará bounded podoba /health z 9e7ec20
// (pred zmenou): counts riadok + prvých 10 unhealthy mien + " …(+N)".
func ak6OldHealthRender(h liteLLMHealth) string {
	line := "healthy=" + strconv.Itoa(h.HealthyCount) + " unhealthy=" + strconv.Itoa(h.UnhealthyCount)
	names := make([]string, 0, len(h.UnhealthyEndpoints))
	for _, ep := range h.UnhealthyEndpoints {
		if m := strings.TrimSpace(ep.Model); m != "" {
			names = append(names, m)
		}
	}
	if len(names) > 0 {
		shown, suffix := names, ""
		if len(names) > ak6OldUnhealthyCap {
			shown = names[:ak6OldUnhealthyCap]
			suffix = fmt.Sprintf(" …(+%d)", len(names)-ak6OldUnhealthyCap)
		}
		line += obsSep + "unhealthy=" + strings.Join(shown, ", ") + suffix
	}
	return obsTruncateLine(line, obsQueryMaxLineBytes)
}

// ak6LokiEnvelope — obálka s n riadkami (ts, body) v tvare skutočnej Loki
// odpovede (rovnaký DTO ako parser.go; stavba cez JSON = presne to, čo decode
// cesta vidí).
func ak6LokiEnvelope(t *testing.T, body func(i int) string, n int) lokiEnvelope {
	t.Helper()
	values := make([][2]string, 0, n)
	for i := 0; i < n; i++ {
		values = append(values, [2]string{strconv.FormatInt(1725290478900000000+int64(i), 10), body(i)})
	}
	raw, err := json.Marshal(map[string]any{
		"status": "success",
		"data": map[string]any{
			"result": []any{map[string]any{"stream": map[string]any{}, "values": values}},
		},
	})
	if err != nil {
		t.Fatalf("loki obálka: %v", err)
	}
	var env lokiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("loki obálka decode: %v", err)
	}
	return env
}

// ak6RealAppLogLine — syntetický JSON app-log riadok (Orbit loki-app-logs flow,
// testdata/synthetic_loki_app_logs.json) ako telo Loki riadku.
func ak6RealAppLogLine(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(ak6RealLogFixture)
	if err != nil {
		t.Fatalf("fixture %s: %v", ak6RealLogFixture, err)
	}
	return strings.TrimRight(string(raw), "\n")
}

// ak6LokiLines — plné riadky v uloženom tvare ("ts | body") cez produkčný
// formatter; BEFORE aplikuje starú bounded vetvu (per-row 512 B rez + tail-keep
// na default limit, bez JSON príznaku = presne 9e7ec20 správanie).
func ak6LokiLines(env lokiEnvelope) (full []string, before string) {
	for _, r := range env.Data.Result {
		for _, pair := range r.Values {
			full = append(full, obsFormatLokiPair(pair))
		}
	}
	return full, textutil.RenderBoundedTail(obsTruncateLines(full), obsQueryDefaultLimit)
}

// TestAK6StoredEvidenceSizeGrowth_BeforeAfter — AK-6 meranie + sémantické piny.
func TestAK6StoredEvidenceSizeGrowth_BeforeAfter(t *testing.T) {
	// --- litellm health -------------------------------------------------
	rawHealth, err := os.ReadFile(ak6HealthFixturePath)
	if err != nil {
		t.Fatalf("fixture %s: %v", ak6HealthFixturePath, err)
	}
	var h liteLLMHealth
	if err := json.Unmarshal(rawHealth, &h); err != nil {
		t.Fatalf("health decode: %v", err)
	}
	oldHealth := ak6OldHealthRender(h)
	newHealth := strings.Join(liteLLMHealthLines(h, ""), "\n")

	if !strings.Contains(oldHealth, "…(+1)") {
		t.Fatalf("before podoba musí mať bounded suffix …(+1): %q", oldHealth)
	}
	for _, ep := range h.HealthyEndpoints {
		if !strings.Contains(newHealth, strings.TrimSpace(ep.Model)) {
			t.Fatalf("after podoba stratila healthy endpoint %q", ep.Model)
		}
	}
	for _, ep := range h.UnhealthyEndpoints {
		if !strings.Contains(newHealth, strings.TrimSpace(ep.Model)) {
			t.Fatalf("after podoba stratila unhealthy endpoint %q", ep.Model)
		}
	}
	healthRatio := float64(len(newHealth)) / float64(len(oldHealth))

	// --- loki: reálny app-log riadok (nad 512 B capom) ------------------
	appLine := ak6RealAppLogLine(t)
	if len(appLine) <= obsQueryMaxLineBytes {
		t.Fatalf("real app-log riadok má %d B, očakávam > %d B cap", len(appLine), obsQueryMaxLineBytes)
	}
	env := ak6LokiEnvelope(t, func(int) string { return appLine }, ak6LokiRows)
	full, oldLoki := ak6LokiLines(env)
	newLoki := strings.Join(full, "\n")

	if !strings.Contains(oldLoki, "…[skrátené]") {
		t.Fatal("before loki podoba musí niesť per-riadový marker …[skrátené]")
	}
	if strings.Contains(newLoki, "…[skrátené]") {
		t.Fatal("after loki podoba nesmie niesť per-riadový marker")
	}
	if !strings.Contains(newLoki, appLine) {
		t.Fatal("after loki podoba musí niesť plné telo riadku")
	}
	lokiRatio := float64(len(newLoki)) / float64(len(oldLoki))

	// --- loki: krátke riadky (existujúci fixture tvar L00..L92) ---------
	shortEnv := ak6LokiEnvelope(t, func(i int) string { return fmt.Sprintf("L%02d", i) }, ak6ShortLokiRows)
	shortFull, oldShort := ak6LokiLines(shortEnv)
	newShort := strings.Join(shortFull, "\n")
	shortRatio := float64(len(newShort)) / float64(len(oldShort))

	// --- blended (pooled bytes; reprezentatívny = dlhý app-log) --------
	blended := float64(len(newHealth)+len(newLoki)) / float64(len(oldHealth)+len(oldLoki))

	t.Logf("AK-6 health: before=%d B after=%d B ratio=%.2fx", len(oldHealth), len(newHealth), healthRatio)
	t.Logf("AK-6 loki(real %dB line x %d rows): before=%d B after=%d B ratio=%.2fx",
		len(appLine), ak6LokiRows, len(oldLoki), len(newLoki), lokiRatio)
	t.Logf("AK-6 loki(short %d rows): before=%d B after=%d B ratio=%.2fx",
		ak6ShortLokiRows, len(oldShort), len(newShort), shortRatio)
	t.Logf("AK-6 blended (health+loki-real, pooled bytes): before=%d B after=%d B ratio=%.2fx",
		len(oldHealth)+len(oldLoki), len(newHealth)+len(newLoki), blended)

	if healthRatio <= 1 || lokiRatio <= 1 {
		t.Fatalf("rast musí byť kladný: health=%.2f loki=%.2f", healthRatio, lokiRatio)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
