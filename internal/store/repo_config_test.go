// service_config (000026, requirement, F-601 scope item 5 + D4) — round-trip
// testy repository nad reálnym Postgresom. Rovnaký vzor ako repo_tier_state_test.go
// a repo_crud_test.go: každý test beží vo vlastnej transakcii s rollbackom
// (withTx), preto sa testy navzájom nevidia, ich poradie je ľubovoľné a zdieľaný
// pool ostáva čistý — žiadny cross-run leakage (pitfall note: DB testy sú
// -count=1 bezpečné práve vďaka tejto per-test izolácii, nie shared-state).
//
// Overuje sa:
//   - Put→Get round-trip (section/config/updated_by/updated_at),
//   - UPSERT prepíše tú istú sekciu (ON CONFLICT DO UPDATE, jeden riadok, nie
//     história) a vracia uložený riadok (RETURNING),
//   - Get neexistujúcej sekcie → *store.ErrConfigNotFound, pričom
//     errors.Is(err, store.ErrNotFound) ostáva pravda (jednotný not-found jazyk),
//   - CHECK constraint service_config_section_check zamietne arbitrary sekciu
//     už v DB vrstve (withTxWantErr cesta),
//   - prázdne []byte sa normalizuje na jsonb '{}' (jsonbParam, NOT NULL stĺpec).
package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestConfigPutGetRoundTrip — Put vráti uložený riadok a Get ho číta späť
// vrátane všetkých stĺpcov (section, config verbatim, updated_by, updated_at).
func TestConfigPutGetRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxConfigRepository(db)
		stored, err := repo.Put(ctx, "triage", []byte(`{"maxConcurrent":2}`), "editor-x")
		if err != nil {
			return err
		}
		// Put vracia uložený riadok (RETURNING): updated_at je nenulový (now()).
		eq(t, "section (stored)", stored.Section, "triage")
		jsonEq(t, "config (stored)", stored.Config, `{"maxConcurrent":2}`)
		eq(t, "updated_by (stored)", stored.UpdatedBy, "editor-x")
		if stored.UpdatedAt.IsZero() {
			t.Fatalf("updated_at (stored): očakávaný nenulový čas z now()")
		}

		got, err := repo.Get(ctx, "triage")
		if err != nil {
			return err
		}
		eq(t, "section", got.Section, "triage")
		jsonEq(t, "config", got.Config, `{"maxConcurrent":2}`)
		eq(t, "updated_by", got.UpdatedBy, "editor-x")
		timeEq(t, "updated_at", got.UpdatedAt, stored.UpdatedAt)
		return nil
	})
}

// TestConfigPutUpsertOverwrites — druhý Put tú istú sekciu PREPÍŠE (ON CONFLICT
// DO UPDATE): config aj updated_by sa zmenia, updated_at postúpi, a NEvznikne
// druhý riadok (jeden riadok na sekciu — na históriu je audit_log).
func TestConfigPutUpsertOverwrites(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxConfigRepository(db)

		if _, err := repo.Put(ctx, "models", []byte(`{"palette":["a","b"]}`), "editor-1"); err != nil {
			return err
		}
		second, err := repo.Put(ctx, "models", []byte(`{"palette":["c"]}`), "editor-2")
		if err != nil {
			return err
		}
		eq(t, "section (prepis)", second.Section, "models")
		jsonEq(t, "config (prepis)", second.Config, `{"palette":["c"]}`)
		eq(t, "updated_by (prepis)", second.UpdatedBy, "editor-2")

		// Len JEDEN riadok pre section=models (žiadne hromadenie).
		var n int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM service_config WHERE section = 'models'").Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			t.Fatalf("upsert vytvoril %d riadkov pre section=models, očakávaných 1", n)
		}
		return nil
	})
}

// TestConfigGetMissingIsConfigNotFound — neexistujúca sekcia → *ErrConfigNotFound
// (nesie section) A zároveň errors.Is(err, store.ErrNotFound) (jednotný sentinel
// balíka, store.go:35). Obe formy not-found jazyka musia fungovať naraz.
func TestConfigGetMissingIsConfigNotFound(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxConfigRepository(db)
		_, err := repo.Get(ctx, "notifications")
		if err == nil {
			return errors.New("chýbajúca sekcia: očakávaná chyba, dostali sme nil")
		}
		// Jednotný not-found jazyk naprieč repository.
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("chýbajúca sekcia: got %v, want errors.Is(err, store.ErrNotFound)", err)
		}
		// Doménovo špecifickejší typ s konkrétnou sekciou.
		var cnf *store.ErrConfigNotFound
		if !errors.As(err, &cnf) {
			t.Fatalf("chýbajúca sekcia: got %T, want *store.ErrConfigNotFound", err)
		}
		if cnf.Section != "notifications" {
			t.Fatalf("ErrConfigNotFound.Section = %q, want %q", cnf.Section, "notifications")
		}
		return nil
	})
}

// TestConfigSectionCheckRejectsUnknown — CHECK constraint service_config_section_check
// (000026: section IN ('triage','models','notifications','runtime')) je vynútený
// v DB: arbitrary sekcia musí padnúť na vpise (fail-fast), nie sa ticho uložiť.
// withTxWantErr overuje, že chyba z PG obsahuje meno constraintu.
func TestConfigSectionCheckRejectsUnknown(t *testing.T) {
	withTxWantErr(t, "service_config_section_check", func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxConfigRepository(db)
		_, err := repo.Put(ctx, "bogus", []byte(`{}`), "editor-x")
		return err
	})
}

// TestConfigEmptyConfigNormalizesToEmptyObject — prázdne []byte by sa inak
// enkódovalo ako NULL a narazilo na NOT NULL stĺpec; jsonbParam (helpers.go:23)
// mení prázdne []byte na jsonb '{}', takže Put prejde a Get vráti '{}'.
func TestConfigEmptyConfigNormalizesToEmptyObject(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxConfigRepository(db)
		stored, err := repo.Put(ctx, "runtime", []byte{}, "system")
		if err != nil {
			return err
		}
		jsonEq(t, "config (empty→{})", stored.Config, "{}")
		got, err := repo.Get(ctx, "runtime")
		if err != nil {
			return err
		}
		jsonEq(t, "config (get)", got.Config, "{}")
		eq(t, "updated_by (empty)", got.UpdatedBy, "system")
		return nil
	})
}

// TestConfigUpdatedByTracked — mutátor sa prepisuje pri každom Pute
// (auditovateľnosť, parallela k updated_by/created_by konvencii 000024/000025).
func TestConfigUpdatedByTracked(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repo := store.NewPgxConfigRepository(db)
		if _, err := repo.Put(ctx, "triage", []byte(`{}`), "editor-a"); err != nil {
			return err
		}
		got, err := repo.Get(ctx, "triage")
		if err != nil {
			return err
		}
		eq(t, "updated_by (prvý)", got.UpdatedBy, "editor-a")

		if _, err := repo.Put(ctx, "triage", []byte(`{"x":1}`), "editor-b"); err != nil {
			return err
		}
		got, err = repo.Get(ctx, "triage")
		if err != nil {
			return err
		}
		eq(t, "updated_by (druhý)", got.UpdatedBy, "editor-b")
		jsonEq(t, "config (druhý)", got.Config, `{"x":1}`)
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
