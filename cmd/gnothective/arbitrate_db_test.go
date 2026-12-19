// arbitrate DB stopa — testy (review finding S-M2 item 4).
//
// Pokrývajú obe rozhodnutia z plánu: DSN NENASTAVENÁ = fixture ostáva, beh
// skončí 0 + note na stderr; DSN NASTAVENÁ = aggregate do DB, zlyhanie zápisu
// je HARD error (exit 1). DB sa v testoch nikdy neotvára — seam
// arbitrationDBWriter dosadí fake, takže CLI testy nepotrebujú Postgres.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/qualityreplay"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// stubArbitrationDBWriter — nahradí produkčný zápis fake-om; vráti pointer na
// zachytené volania (0 volaní = skip cesta).
func stubArbitrationDBWriter(t *testing.T, id int64, err error) *[]qualityreplay.ArbitrateResult {
	t.Helper()
	calls := &[]qualityreplay.ArbitrateResult{}
	original := arbitrationDBWriter
	arbitrationDBWriter = func(_ context.Context, _ string, result qualityreplay.ArbitrateResult) (int64, error) {
		*calls = append(*calls, result)
		return id, err
	}
	t.Cleanup(func() { arbitrationDBWriter = original })
	return calls
}

// runArbitrateForDB — plný beh subcommanda nad mini korpusom (fake model).
func runArbitrateForDB(t *testing.T, envDSN string) (int, string, string) {
	t.Helper()
	t.Setenv(envArbiterModel, "fake-strong-model")
	t.Setenv(store.EnvDatabaseURL, envDSN)
	stubArbiterFactory(t, fakeMainArbiter{})

	var stdout, stderr bytes.Buffer
	code := runArbitrateCmdIO(context.Background(), []string{
		"--corpus", miniArbitrateCorpusPath(),
		"--out", filepath.Join(t.TempDir(), "arbitration.json"),
		"--scope", "all",
	}, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// TestArbitrateDBSkippedWithoutDSN — bez DSN beh pokračuje (fixture je jediný
// výstup), exit 0 a note presne menuje skip.
func TestArbitrateDBSkippedWithoutDSN(t *testing.T) {
	calls := stubArbitrationDBWriter(t, 0, nil)
	code, stdout, stderr := runArbitrateForDB(t, "")
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0 (chýbajúca DB nesmie pokaziť arbitráž); stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, arbitrateDBSkipNote) {
		t.Fatalf("stderr musí obsahovať %q:\n%s", arbitrateDBSkipNote, stderr)
	}
	if len(*calls) != 0 {
		t.Fatalf("bez DSN sa DB zapisovať nesmie, volaní = %d", len(*calls))
	}
	if strings.Contains(stdout, "zapisana do DB") {
		t.Fatalf("stdout nesmie hlásiť DB zápis:\n%s", stdout)
	}
}

// TestArbitrateDBWriterErrorIsHardFailure — DSN nastavená a zápis zlyhá =
// exit 1 (operátor musí vedieť, že meranie nemá DB stopu).
func TestArbitrateDBWriterErrorIsHardFailure(t *testing.T) {
	stubArbitrationDBWriter(t, 0, errors.New("pool nedostupný"))
	code, _, stderr := runArbitrateForDB(t, "postgres://example/db")
	if code != 1 {
		t.Fatalf("exit code = %d, chcem 1; stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "pool nedostupný") {
		t.Fatalf("stderr musí niesť príčinu:\n%s", stderr)
	}
}

// TestArbitrateDBPersistsAggregate — DSN nastavená = aggregate sa odovzdá
// zapisovateľovi a beh hlási id riadku.
func TestArbitrateDBPersistsAggregate(t *testing.T) {
	calls := stubArbitrationDBWriter(t, 42, nil)
	code, stdout, stderr := runArbitrateForDB(t, "postgres://example/db")
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr)
	}
	if len(*calls) != 1 {
		t.Fatalf("volaní zapisovateľa = %d, chcem 1", len(*calls))
	}
	agg := (*calls)[0].Aggregate
	if agg.Scope != "all" || agg.Model != "fake-strong-model" {
		t.Fatalf("odovzdaný aggregate scope/model = %q/%q", agg.Scope, agg.Model)
	}
	if agg.CorpusDigest == "" {
		t.Fatalf("odovzdaný aggregate nemá corpus_digest")
	}
	if !strings.Contains(stdout, "id=42") {
		t.Fatalf("stdout musí hlásiť id riadku:\n%s", stdout)
	}
}

// TestArbitrationRowFromResult — mapovanie aggregate → riadok: metriky, ID
// polia, jsonb polia (counts objekt, spot_check pole) a audit stopa.
func TestArbitrationRowFromResult(t *testing.T) {
	t.Setenv(arbitrateDBActorEnv, "oper@example")
	result := qualityreplay.ArbitrateResult{
		Aggregate: qualityreplay.ArbitrationAggregate{
			M1a:             1,
			M1b:             0.5,
			M8:              0.25,
			FalseProvenIDs:  []string{"inv-a"},
			MissedProvenIDs: []string{"inv-b", "inv-c"},
			Counts:          qualityreplay.ArbitrationCounts{Entries: 6, TrueProven: 3},
			ParseErrors:     2,
			Scope:           "all",
			Model:           "fake-strong-model",
			CorpusDigest:    "digest-v1",
			BlindnessNote:   "blindness",
		},
		SpotCheckIDs: []string{"inv-a"},
	}
	row, err := arbitrationRowFromResult(result)
	if err != nil {
		t.Fatalf("arbitrationRowFromResult: %v", err)
	}
	if row.CorpusDigest != "digest-v1" || row.Scope != "all" || row.Model != "fake-strong-model" {
		t.Fatalf("identita riadku = %q/%q/%q", row.CorpusDigest, row.Scope, row.Model)
	}
	if row.SchemaVersion != qualityreplay.ArbitrationSchemaVersion {
		t.Fatalf("schema_version = %d", row.SchemaVersion)
	}
	if row.M1a != 1 || row.M1b != 0.5 || row.M8 != 0.25 || row.ParseErrors != 2 {
		t.Fatalf("metriky = %v/%v/%v parse=%d", row.M1a, row.M1b, row.M8, row.ParseErrors)
	}
	if !slices.Equal(row.FalseProvenIDs, []string{"inv-a"}) || len(row.MissedProvenIDs) != 2 {
		t.Fatalf("ID polia = %v/%v", row.FalseProvenIDs, row.MissedProvenIDs)
	}
	var counts map[string]int
	if err := json.Unmarshal(row.Counts, &counts); err != nil {
		t.Fatalf("counts nie je objekt: %v (%s)", err, row.Counts)
	}
	if counts["entries"] != 6 || counts["true_proven"] != 3 {
		t.Fatalf("counts = %v", counts)
	}
	var spot []string
	if err := json.Unmarshal(row.SpotCheck, &spot); err != nil {
		t.Fatalf("spot_check nie je pole: %v (%s)", err, row.SpotCheck)
	}
	if !slices.Equal(spot, []string{"inv-a"}) {
		t.Fatalf("spot_check = %v", spot)
	}
	if row.Actor != "oper@example" || row.Note == "" || row.BlindnessNote != "blindness" {
		t.Fatalf("audit polia = %q/%q/%q", row.Actor, row.Note, row.BlindnessNote)
	}
}

// TestArbitrationRowFromResultEmptySpotCheck — prázdna vzorka = jsonb pole
// (null by v stĺpci spot_check tvrdil „bez hodnoty").
func TestArbitrationRowFromResultEmptySpotCheck(t *testing.T) {
	row, err := arbitrationRowFromResult(qualityreplay.ArbitrateResult{})
	if err != nil {
		t.Fatalf("arbitrationRowFromResult: %v", err)
	}
	if string(row.SpotCheck) != arbitrateDBEmptySpotCheck {
		t.Fatalf("spot_check = %s, chcem %s", row.SpotCheck, arbitrateDBEmptySpotCheck)
	}
	if row.Actor == "" {
		t.Fatalf("actor nesmie byť prázdny (audit stopa)")
	}
}

// TestArbitrationRowFromResultEntries — entries behu idú do jsonb stĺpca
// ArbitrationRow.Entries (review finding): bez nich by replay-quality nemal
// čo hydratovať a M2/M6/M7 by ostali awaiting_arbitration navždy. Tvar musí
// prejsť round-tripom na []qualityreplay.ArbitrationEntry vrátane answers.
func TestArbitrationRowFromResultEntries(t *testing.T) {
	want := []qualityreplay.ArbitrationEntry{
		{InvestigationID: "inv-a", TrueProven: true, Answers: json.RawMessage(`{"q1":true}`)},
		{InvestigationID: "inv-b", TrueProven: false},
	}
	row, err := arbitrationRowFromResult(qualityreplay.ArbitrateResult{Entries: want})
	if err != nil {
		t.Fatalf("arbitrationRowFromResult: %v", err)
	}
	var got []qualityreplay.ArbitrationEntry
	if err := json.Unmarshal(row.Entries, &got); err != nil {
		t.Fatalf("entries nie je pole arbitration entries: %v (%s)", err, row.Entries)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries = %+v, chcem %+v (round-trip vrátane answers)", got, want)
	}
}

// TestArbitrationRowFromResultEmptyEntries — prázdne entries = jsonb pole
// '[]', nikdy null (stĺpec 000042 je NOT NULL s defaultom '[]').
func TestArbitrationRowFromResultEmptyEntries(t *testing.T) {
	row, err := arbitrationRowFromResult(qualityreplay.ArbitrateResult{})
	if err != nil {
		t.Fatalf("arbitrationRowFromResult: %v", err)
	}
	if string(row.Entries) != arbitrateDBEmptyEntries {
		t.Fatalf("entries = %s, chcem %s", row.Entries, arbitrateDBEmptyEntries)
	}
}

// TestArbitrateDBRunProducesRowEntries — reťaz beh → riadok: plný beh (fake
// model, fake writer) odovzdá entries a mapping vyrobí neprázdny jsonb, z
// ktorého replay-quality hydruje (review finding).
func TestArbitrateDBRunProducesRowEntries(t *testing.T) {
	calls := stubArbitrationDBWriter(t, 9, nil)
	code, _, stderr := runArbitrateForDB(t, "postgres://example/db")
	if code != 0 {
		t.Fatalf("exit code = %d, chcem 0; stderr:\n%s", code, stderr)
	}
	if len(*calls) != 1 {
		t.Fatalf("volaní zapisovateľa = %d, chcem 1", len(*calls))
	}
	row, err := arbitrationRowFromResult((*calls)[0])
	if err != nil {
		t.Fatalf("arbitrationRowFromResult: %v", err)
	}
	var entries []qualityreplay.ArbitrationEntry
	if err := json.Unmarshal(row.Entries, &entries); err != nil {
		t.Fatalf("entries nie je pole arbitration entries: %v (%s)", err, row.Entries)
	}
	if len(entries) == 0 {
		t.Fatalf("beh nad mini korpusom (--scope all) musí vyrobiť entries; row.Entries=%s", row.Entries)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
