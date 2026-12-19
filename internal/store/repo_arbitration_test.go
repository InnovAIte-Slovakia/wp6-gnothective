// arbitration — testy repozitára (review finding S-M2 item 4, migrácia 000037).
//
// Pokrývajú: round-trip behu, idempotenciu UPSERT na (corpus_digest, scope,
// model) — re-run NESMIE vyrobiť druhý riadok (AK-critical), latest lookup s
// filtrom korpusu bez riadku (ErrNotFound), doplnenie spot-check verdiktov
// a CHECK doménu metrík (posledná záchranná sieť, nie primárna validácia).
// S 000042 (review finding) navyše: entries round-trip, DEFAULT '[]' pre beh
// bez entries a prepis entries pri re-rune (upsert ostáva jeden riadok).
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// arbitrationRow — beh arbitráže nad mini korpusom (hodnoty = aggregate tvar).
func arbitrationRow(digest string, m1b float64) store.ArbitrationRow {
	return store.ArbitrationRow{
		CorpusDigest:    digest,
		Scope:           "all",
		Model:           "fake-strong-model",
		SchemaVersion:   1,
		M1a:             1,
		M1b:             m1b,
		M8:              0.5,
		FalseProvenIDs:  []string{"inv-a", "inv-b"},
		MissedProvenIDs: []string{"inv-c"},
		Counts:          []byte(`{"entries":6,"true_proven":3}`),
		ParseErrors:     1,
		BlindnessNote:   "corpus schema v1 does not record the report-producing model",
		SpotCheck:       []byte(`["inv-a"]`),
		Actor:           "oper@example",
		Note:            "run 1",
	}
}

// assertJSONEqual — jsonb je kanonický (biely priestor sa normalizuje), preto
// sa entries porovnávajú sémanticky, nie po bajtoch (rovnaká úvaha ako
// spot_check test nižšie).
func assertJSONEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	var gotV, wantV any
	if err := json.Unmarshal(got, &gotV); err != nil {
		t.Fatalf("%s: uložená hodnota nie je JSON: %v (%s)", label, err, got)
	}
	if err := json.Unmarshal(want, &wantV); err != nil {
		t.Fatalf("%s: očakávaná hodnota nie je JSON: %v (%s)", label, err, want)
	}
	if !reflect.DeepEqual(gotV, wantV) {
		t.Fatalf("%s = %s, chceme %s", label, got, want)
	}
}

// TestArbitrationEntriesRoundTrip — entries (jsonb pole objektov, 000042) sa
// uložia a vrátia bez straty. Store ich neinterpretuje: pole ostáva
// surové bajty, takže internal/store nesmie importovať qualityreplay
// (review finding FS-3: M2/M6/M7 potrebujú entries z DB).
func TestArbitrationEntriesRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxArbitrationRepository(db)

		entries := []byte(`[{"investigation_id":"inv-a","true_proven":true,` +
			`"answers":{"q1":true,"q2":true,"q3":true}},` +
			`{"investigation_id":"inv-c","true_proven":false,` +
			`"answers":{"q1":true,"q2":false,"q3":true}}]`)
		row := arbitrationRow("digest-entries", 0.5)
		row.Entries = entries
		if _, err := repo.SaveArbitration(ctx, row); err != nil {
			return err
		}

		got, err := repo.GetLatestArbitration(ctx, "digest-entries")
		if err != nil {
			return err
		}
		assertJSONEqual(t, "entries", got.Entries, entries)
		return nil
	})
}

// TestArbitrationEntriesDefaultEmpty — beh bez entries nesie '[]', nie NULL:
// DEFAULT stĺpca (INSERT, ktorý entries vôbec nespomenie) aj repo cesta s nil
// entries musia vrátiť prázdne pole (historické behy z 000037 a beh bez
// arbitrovaných prípadov sú „beh bez entries", nie chýbajúca hodnota).
func TestArbitrationEntriesDefaultEmpty(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		// DEFAULT cesta: stĺpec sa v INSERTe nespomína, doplní ho schéma.
		if _, err := db.Exec(ctx, `INSERT INTO arbitration
				(corpus_digest, scope, model, schema_version, m1a, m1b, m8, actor)
			VALUES ('digest-default', 'all', 'fake-strong-model', 1, 1, 0, 0.5, 'oper@example')`); err != nil {
			return err
		}

		repo := store.NewPgxArbitrationRepository(db)
		fromDefault, err := repo.GetLatestArbitration(ctx, "digest-default")
		if err != nil {
			return err
		}
		if string(fromDefault.Entries) != "[]" {
			t.Fatalf("DEFAULT entries = %q, chceme []", fromDefault.Entries)
		}

		// repo cesta: nil Entries sa posiela ako '[]' (jsonbArrayParam), nikdy NULL.
		row := arbitrationRow("digest-nil", 0.25)
		row.Entries = nil
		if _, err := repo.SaveArbitration(ctx, row); err != nil {
			return err
		}
		fromNil, err := repo.GetLatestArbitration(ctx, "digest-nil")
		if err != nil {
			return err
		}
		if string(fromNil.Entries) != "[]" {
			t.Fatalf("nil entries = %q, chceme []", fromNil.Entries)
		}
		return nil
	})
}

// TestArbitrationEntriesUpsertOverwrites — re-run nad tým istým korpusom
// prepíše entries toho istého riadku (id sa nemení). Bez toho by „najnovší
// beh" vydával entries starého merania.
func TestArbitrationEntriesUpsertOverwrites(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxArbitrationRepository(db)

		first := arbitrationRow("digest-rerun", 0.25)
		first.Entries = []byte(`[{"investigation_id":"inv-a","true_proven":true}]`)
		id, err := repo.SaveArbitration(ctx, first)
		if err != nil {
			return err
		}

		second := arbitrationRow("digest-rerun", 0.75)
		second.Entries = []byte(`[{"investigation_id":"inv-a","true_proven":false},` +
			`{"investigation_id":"inv-b","true_proven":true}]`)
		secondID, err := repo.SaveArbitration(ctx, second)
		if err != nil {
			return err
		}
		if secondID != id {
			t.Fatalf("re-run vyrobil nový riadok: id %d → %d", id, secondID)
		}

		got, err := repo.GetLatestArbitration(ctx, "digest-rerun")
		if err != nil {
			return err
		}
		assertJSONEqual(t, "entries po re-rune", got.Entries, second.Entries)
		return nil
	})
}

// TestArbitrationSaveUpsertRoundTrip — round-trip + idempotencia: druhý zápis
// rovnakého behu prepíše metriky, ale vráti TEN ISTÝ id (jeden beh = jeden
// riadok; inak by „najnovší beh" závisel od poradia insertov).
func TestArbitrationSaveUpsertRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxArbitrationRepository(db)

		id, err := repo.SaveArbitration(ctx, arbitrationRow("digest-v1", 0.25))
		if err != nil {
			return err
		}
		if id == 0 {
			t.Fatalf("SaveArbitration vrátil id=0")
		}

		got, err := repo.GetLatestArbitration(ctx, "digest-v1")
		if err != nil {
			return err
		}
		if got.ID != id || got.CorpusDigest != "digest-v1" || got.Scope != "all" {
			t.Fatalf("id/digest/scope = %d/%q/%q", got.ID, got.CorpusDigest, got.Scope)
		}
		if got.M1b != 0.25 || got.M1a != 1 || got.M8 != 0.5 {
			t.Fatalf("metriky = %v/%v/%v", got.M1a, got.M1b, got.M8)
		}
		if len(got.FalseProvenIDs) != 2 || len(got.MissedProvenIDs) != 1 {
			t.Fatalf("id polia = %d/%d", len(got.FalseProvenIDs), len(got.MissedProvenIDs))
		}
		if string(got.Counts) == "" || string(got.SpotCheck) == "" {
			t.Fatalf("jsonb stĺpce sú prázdne: counts=%q spot_check=%q", got.Counts, got.SpotCheck)
		}
		if got.ParseErrors != 1 || got.Actor != "oper@example" || got.Note != "run 1" {
			t.Fatalf("audit polia = %d/%q/%q", got.ParseErrors, got.Actor, got.Note)
		}
		if got.CreatedAt.IsZero() {
			t.Fatalf("created_at sa nedoplnil defaultom")
		}
		firstStamp := got.CreatedAt

		rerun := arbitrationRow("digest-v1", 0.4)
		rerun.Note = "run 2"
		secondID, err := repo.SaveArbitration(ctx, rerun)
		if err != nil {
			return err
		}
		if secondID != id {
			t.Fatalf("re-run vyrobil nový riadok: id %d → %d (chceme jeden beh = jeden riadok)", id, secondID)
		}
		again, err := repo.GetLatestArbitration(ctx, "digest-v1")
		if err != nil {
			return err
		}
		if again.M1b != 0.4 || again.Note != "run 2" {
			t.Fatalf("re-run neprepísal metriky: m1b=%v note=%q", again.M1b, again.Note)
		}
		if !again.CreatedAt.Equal(firstStamp) {
			t.Fatalf("created_at sa posunul pri re-rune: %v → %v (pečiatka patrí prvému zápisu)",
				firstStamp, again.CreatedAt)
		}
		return nil
	})
}

// TestArbitrationGetLatestByDigest — filter korpusu: dva rôzne korpusy, každý
// má vlastný beh; neznámy korpus a prázdna tabuľka = ErrNotFound.
func TestArbitrationGetLatestByDigest(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxArbitrationRepository(db)

		if _, err := repo.GetLatestArbitration(ctx, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("prázdna tabuľka = %v, chceme ErrNotFound", err)
		}
		if _, err := repo.SaveArbitration(ctx, arbitrationRow("digest-v1", 0.25)); err != nil {
			return err
		}
		if _, err := repo.SaveArbitration(ctx, arbitrationRow("digest-v2", 0.75)); err != nil {
			return err
		}

		v1, err := repo.GetLatestArbitration(ctx, "digest-v1")
		if err != nil {
			return err
		}
		if v1.CorpusDigest != "digest-v1" || v1.M1b != 0.25 {
			t.Fatalf("filter digest-v1 vrátil %q m1b=%v", v1.CorpusDigest, v1.M1b)
		}
		unfiltered, err := repo.GetLatestArbitration(ctx, "")
		if err != nil {
			return err
		}
		if unfiltered.CorpusDigest != "digest-v2" {
			t.Fatalf("bez filtra = %q, chceme najnovší (digest-v2)", unfiltered.CorpusDigest)
		}
		if _, err := repo.GetLatestArbitration(ctx, "digest-unknown"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("neznámy korpus = %v, chceme ErrNotFound", err)
		}
		return nil
	})
}

// TestArbitrationRecordSpotCheckVerdicts — ľudské verdikty sa dopĺňajú k
// existujúcemu behu (markdown je efemérny, DB stopa ostáva); neexistujúce id
// = ErrNotFound (nie tichý no-op).
func TestArbitrationRecordSpotCheckVerdicts(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxArbitrationRepository(db)

		id, err := repo.SaveArbitration(ctx, arbitrationRow("digest-v1", 0.25))
		if err != nil {
			return err
		}
		verdicts := []byte(`["inv-a","inv-a: pass","inv-b","inv-b: fail"]`)
		if err := repo.RecordSpotCheckVerdicts(ctx, id, verdicts); err != nil {
			return err
		}
		got, err := repo.GetLatestArbitration(ctx, "digest-v1")
		if err != nil {
			return err
		}
		// jsonb je kanonický: biely priestor sa normalizuje, preto sa porovnáva
		// sémanticky (rovnaké prvky v rovnakom poradí), nie po bajtoch.
		var gotVerdicts, wantVerdicts []string
		if err := json.Unmarshal(got.SpotCheck, &gotVerdicts); err != nil {
			t.Fatalf("spot_check nie je pole: %v (%s)", err, got.SpotCheck)
		}
		if err := json.Unmarshal(verdicts, &wantVerdicts); err != nil {
			t.Fatalf("want verdicts: %v", err)
		}
		if !slices.Equal(gotVerdicts, wantVerdicts) {
			t.Fatalf("spot_check = %v, chceme %v", gotVerdicts, wantVerdicts)
		}
		if err := repo.RecordSpotCheckVerdicts(ctx, id+1000, verdicts); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("neexistujúce id = %v, chceme ErrNotFound", err)
		}
		return nil
	})
}

// TestArbitrationMetricsCheck — metriky sú podiely: hodnota mimo <0,1> padá na
// CHECK (posledná záchranná sieť schémy, rovnaká úvaha ako 000034/000036).
func TestArbitrationMetricsCheck(t *testing.T) {
	withTxWantErr(t, "arbitration_metrics_check", func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxArbitrationRepository(db)
		broken := arbitrationRow("digest-broken", 1.5)
		_, err := repo.SaveArbitration(ctx, broken)
		return err
	})
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
