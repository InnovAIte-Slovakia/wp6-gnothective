package main

// replay-quality hydratácia arbitrážnych entries — testy (review finding).
//
// Pokrývajú rozhodnutia z plánu: bez DSN sa nič nemení (hermetická CI cesta);
// chýbajúci beh pre digest = note + awaiting_arbitration (exit 0, čakanie je
// platný stav); zhodný digest = entries v korpuse a M2/M6 prestanú byť
// awaiting_arbitration; cudzí digest = no-op; chyba čítania aj neplatné
// entries = fail-loud (exit 1, korpus nedotknutý). Live DB sa v testoch nikdy
// neotvára — seam arbitrationHydrationReader dosadí fake (rovnaký vzor ako
// arbitrationDBWriter).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// stubArbitrationHydrationReader — nahradí produkčné čítanie store fake-om;
// vráti pointer na požadované digesty (0 volaní = skip cesta bez DSN).
func stubArbitrationHydrationReader(t *testing.T, row store.ArbitrationRow, err error) *[]string {
	t.Helper()
	digests := &[]string{}
	original := arbitrationHydrationReader
	arbitrationHydrationReader = func(_ context.Context, dsn, digest string) (store.ArbitrationRow, error) {
		if dsn == "" {
			t.Errorf("reader dostal prázdnu DSN — bez DSN sa store čítať nesmie")
		}
		*digests = append(*digests, digest)
		return row, err
	}
	t.Cleanup(func() { arbitrationHydrationReader = original })
	return digests
}

// loadMiniReplayCorpus — syntetický mini korpus (nikdy golden).
func loadMiniReplayCorpus(t *testing.T) *qualityreplay.Corpus {
	t.Helper()
	corpus, err := qualityreplay.LoadCorpus(miniArbitrateCorpusPath())
	if err != nil {
		t.Fatalf("mini korpus: %v", err)
	}
	return corpus
}

// hydrationEntries — entries pokrývajúce mini korpus (2 PROVEN + 2 non-PROVEN;
// rovnaký tvar ako testy hydratácie v internal/qualityreplay).
func hydrationEntries() []qualityreplay.ArbitrationEntry {
	return []qualityreplay.ArbitrationEntry{
		{InvestigationID: "mini-proven-clean", TrueProven: true},
		{InvestigationID: "mini-proven-multisurvivor", TrueProven: false},
		{InvestigationID: "mini-unresolved-multi", TrueProven: true},
		{InvestigationID: "mini-unresolved-budget", TrueProven: false},
	}
}

// hydrationRow — perzistovaný beh pre digest s entries (tvar, ktorý cmd
// marshaluje do arbitration.entries).
func hydrationRow(t *testing.T, digest string, entries []qualityreplay.ArbitrationEntry) store.ArbitrationRow {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	return store.ArbitrationRow{
		ID:           7,
		CorpusDigest: digest,
		Model:        "arbiter-model-x",
		Actor:        "oper@example",
		Entries:      raw,
	}
}

// TestReplayQualityNoDSNSkipsHydration — bez GNOT_DATABASE_URL sa store NEČÍTA
// a subcommand nemá žiadnu hydratačnú hlášku (hermetická CI cesta bez zmeny).
func TestReplayQualityNoDSNSkipsHydration(t *testing.T) {
	t.Setenv(store.EnvDatabaseURL, "")
	digests := stubArbitrationHydrationReader(t, store.ArbitrationRow{}, errors.New("bez DSN sa nesmie čítať"))
	var stdout, stderr bytes.Buffer
	code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", miniArbitrateCorpusPath()}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
	}
	if len(*digests) != 0 {
		t.Fatalf("bez DSN sa DB nesmie čítať, volaní = %d", len(*digests))
	}
	for _, unexpected := range []string{replayHydrateNotFoundNote, replayHydrateMismatchNote, "hydratované"} {
		if strings.Contains(stdout.String(), unexpected) {
			t.Fatalf("stdout bez DSN nesmie niesť %q:\n%s", unexpected, stdout.String())
		}
	}
}

// TestReplayQualityHydrationNotFoundKeepsAwaiting — žiadny perzistovaný beh pre
// digest = note + awaiting_arbitration, exit 0 (čakanie nie je chyba).
func TestReplayQualityHydrationNotFoundKeepsAwaiting(t *testing.T) {
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	digests := stubArbitrationHydrationReader(t, store.ArbitrationRow{},
		fmt.Errorf("store: arbitration latest: %w", store.ErrNotFound))
	var stdout, stderr bytes.Buffer
	code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", miniArbitrateCorpusPath()}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0 (awaiting je platný stav); stderr:\n%s", code, stderr.String())
	}
	if len(*digests) != 1 {
		t.Fatalf("volaní readera = %d, chcem 1", len(*digests))
	}
	if !strings.Contains(stdout.String(), replayHydrateNotFoundNote) {
		t.Fatalf("stdout musí niesť %q:\n%s", replayHydrateNotFoundNote, stdout.String())
	}
	if !strings.Contains(stdout.String(), qualityreplay.StatusAwaitingArbitration) {
		t.Fatalf("metriky bez arbitráže musia hlásiť %s:\n%s", qualityreplay.StatusAwaitingArbitration, stdout.String())
	}
}

// TestReplayQualityHydrationMatchingDigest — zhodný digest = entries v korpuse,
// note s počtom/modelom/actorom a M2/M6 prestanú byť awaiting_arbitration (AK-3).
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (remediation: assertion realigned to the English "hydrated" CLI note emitted by replay_quality.go).
func TestReplayQualityHydrationMatchingDigest(t *testing.T) {
	corpus := loadMiniReplayCorpus(t)
	entries := hydrationEntries()
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	digests := stubArbitrationHydrationReader(t, hydrationRow(t, corpus.Digest(), entries), nil)
	var stdout, stderr bytes.Buffer
	code := runReplayQualityCmdIO(context.Background(),
		[]string{"--corpus", miniArbitrateCorpusPath()}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr.String())
	}
	if len(*digests) != 1 || (*digests)[0] != corpus.Digest() {
		t.Fatalf("reader dostal digesty %v, chcem [%s]", *digests, corpus.Digest())
	}
	for _, want := range []string{"hydrated", "4", "arbiter-model-x", "oper@example"} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("stdout musí niesť %q:\n%s", want, stdout.String())
		}
	}

	// Metriky musia vidieť hydratované entries: M2/M6 nesmú ostať awaiting.
	if code := hydrateReplayArbitration(context.Background(), corpus, new(bytes.Buffer), new(bytes.Buffer)); code != 0 {
		t.Fatalf("hydrateReplayArbitration = %d, chcem 0", code)
	}
	replay, err := corpus.Replay(context.Background())
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	metrics := corpus.MetricsFile(replay).Metrics
	if metrics.M2.Status != qualityreplay.StatusOK || metrics.M2.Value == nil {
		t.Fatalf("M2 = %+v, chcem ok s hodnotou (AK-3)", metrics.M2)
	}
	if metrics.M6.Status != qualityreplay.StatusOK || metrics.M6.Value == nil {
		t.Fatalf("M6 = %+v, chcem ok s hodnotou (AK-3)", metrics.M6)
	}
}

// TestReplayQualityHydrationDigestMismatchKeepsAwaiting — beh cudzieho korpusu
// sa NESMIE preniesť: note, korpus bez zmeny, exit 0.
func TestReplayQualityHydrationDigestMismatchKeepsAwaiting(t *testing.T) {
	corpus := loadMiniReplayCorpus(t)
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	stubArbitrationHydrationReader(t, hydrationRow(t, "cudzi-korpus-digest", hydrationEntries()), nil)
	var stdout, stderr bytes.Buffer
	if code := hydrateReplayArbitration(context.Background(), corpus, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, chcem 0 (mismatch nie je chyba); stderr:\n%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), replayHydrateMismatchNote) {
		t.Fatalf("stdout musí niesť %q:\n%s", replayHydrateMismatchNote, stdout.String())
	}
	if len(corpus.Arbitration.Entries) != 0 {
		t.Fatalf("korpus sa nesmel zmeniť: entries = %+v", corpus.Arbitration.Entries)
	}
}

// TestReplayQualityHydrationStoreErrorFailsLoud — chyba čítania (iná než
// ErrNotFound) = exit 1: metriky nesmú ticho skončiť v awaiting.
func TestReplayQualityHydrationStoreErrorFailsLoud(t *testing.T) {
	corpus := loadMiniReplayCorpus(t)
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	stubArbitrationHydrationReader(t, store.ArbitrationRow{}, errors.New("pool nedostupný"))
	var stdout, stderr bytes.Buffer
	if code := hydrateReplayArbitration(context.Background(), corpus, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, chcem 1", code)
	}
	if !strings.Contains(stderr.String(), "pool nedostupný") {
		t.Fatalf("stderr musí niesť príčinu:\n%s", stderr.String())
	}
}

// TestReplayQualityHydrationInvalidEntriesFailsLoud — neplatné entries pri
// zhodnom digeste = exit 1 a korpus ostáva nedotknutý (zmluva S2).
func TestReplayQualityHydrationInvalidEntriesFailsLoud(t *testing.T) {
	corpus := loadMiniReplayCorpus(t)
	t.Setenv(store.EnvDatabaseURL, "postgres://example/db")
	stubArbitrationHydrationReader(t, store.ArbitrationRow{
		CorpusDigest: corpus.Digest(),
		Entries:      []byte("{nie je json"),
	}, nil)
	var stdout, stderr bytes.Buffer
	if code := hydrateReplayArbitration(context.Background(), corpus, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, chcem 1 (fail-loud)", code)
	}
	if !strings.Contains(stderr.String(), "arbitration entries parse") {
		t.Fatalf("stderr musí niesť príčinu:\n%s", stderr.String())
	}
	if len(corpus.Arbitration.Entries) != 0 {
		t.Fatalf("korpus sa nesmel zmeniť: entries = %+v", corpus.Arbitration.Entries)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
