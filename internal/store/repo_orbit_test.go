// requirement orbit_env_snapshot DB testy — nad migráciou 000020
// snapshot-overwrite semantika upsertu, NULL hranice (last_finding,
// max_severity_recent), filter Listu podľa stavov a validácia stavu pred SQL.
//
// Čistá časť (client parsing, loop správanie) je testovaná v
// internal/core/ingest — tu len to, čo vie Postgres: ON CONFLICT DO UPDATE,
// NOT NULL default '[]'::jsonb, JSON verbatim round-trip. Vrstvenie
// (§4.5): store_test neimportuje core.
package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// oeSnap — fixture snapshotu s voliteľnou NULL cestou (maxSev "" = NULL).
func oeSnap(source, state, trend, lastFinding, maxSev string, synced time.Time) store.OrbitEnvSnapshot {
	snap := store.OrbitEnvSnapshot{
		Source: source, State: state, SyncedAt: synced,
	}
	if trend != "" {
		snap.Trend = []byte(trend)
	}
	if lastFinding != "" {
		snap.LastFinding = []byte(lastFinding)
	}
	if maxSev != "" {
		snap.MaxSeverityRecent = store.Text(maxSev)
	} else {
		snap.MaxSeverityRecent = store.NullText()
	}
	return snap
}

// TestOrbitEnvUpsertOverwrite — INSERT a ten istý PK = PREPIS (nie duplicita,
// nie DO NOTHING): posledný tick vyhráva, jeden riadok na zdroj.
func TestOrbitEnvUpsertOverwrite(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		env := store.NewRepos(db).OrbitEnv
		t0 := testTime(0)
		t1 := testTime(5 * time.Minute)

		if err := env.UpsertEnvSnapshot(ctx, oeSnap(
			"loki-src", "TROUBLED", `[{"count":2}]`, `{"severity":"high"}`, "high", t0)); err != nil {
			return fmt.Errorf("prvý upsert: %w", err)
		}
		if err := env.UpsertEnvSnapshot(ctx, oeSnap(
			"loki-src", "SILENT", `[]`, `{"severity":"low"}`, "low", t1)); err != nil {
			return fmt.Errorf("druhý upsert (prepis): %w", err)
		}

		got, err := env.ListEnvSnapshots(ctx)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		if len(got) != 1 {
			return fmt.Errorf("riadkov = %d, snapshot overwrite má nechať práve 1", len(got))
		}
		row := got[0]
		if row.State != "SILENT" {
			return fmt.Errorf("state = %q, prepis neprebehol", row.State)
		}
		timeEq(t, "orbit_env.synced_at (prepis)", row.SyncedAt, t1)
		if row.MaxSeverityRecent.String != "low" {
			return fmt.Errorf("max_severity = %q", row.MaxSeverityRecent.String)
		}
		var trend []any
		if err := json.Unmarshal(row.Trend, &trend); err != nil {
			return fmt.Errorf("trend round-trip: %w (bolo %s)", err, row.Trend)
		}
		if len(trend) != 0 {
			return fmt.Errorf("trend po prepise = %s, chcelo sa []", row.Trend)
		}

		// PK izolácia: iný zdroj je nový riadok, nie prepis.
		if err := env.UpsertEnvSnapshot(ctx, oeSnap(
			"prom-src", "NOISY", `[]`, "", "", t0)); err != nil {
			return fmt.Errorf("upsert druhého zdroja: %w", err)
		}
		all, err := env.ListEnvSnapshots(ctx)
		if err != nil {
			return err
		}
		if len(all) != 2 {
			return fmt.Errorf("riadkov = %d, chcelo sa 2 (PK = source)", len(all))
		}
		return nil
	})
}

// TestOrbitEnvNullSemantics — NULL-able stĺpce: last_finding NULL (nil
// []byte), max_severity_recent NULL (NullText); trend NOT NULL s defaultom
// '[]' (nil vstupu → '[]' cez trendParam).
func TestOrbitEnvNullSemantics(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		env := store.NewRepos(db).OrbitEnv
		if err := env.UpsertEnvSnapshot(ctx, oeSnap("tempo-src", "SILENT", "", "", "", testTime(0))); err != nil {
			return fmt.Errorf("upsert NULL riadka: %w", err)
		}
		got, err := env.ListEnvSnapshots(ctx)
		if err != nil {
			return err
		}
		if len(got) != 1 {
			return fmt.Errorf("riadkov = %d", len(got))
		}
		row := got[0]
		if row.LastFinding != nil {
			return fmt.Errorf("last_finding = %s, chcelo sa NULL", row.LastFinding)
		}
		if row.MaxSeverityRecent.Valid {
			return fmt.Errorf("max_severity_recent = %q, chcelo sa NULL", row.MaxSeverityRecent.String)
		}
		if string(row.Trend) != "[]" {
			return fmt.Errorf("trend = %s, NOT NULL default mal byť []", row.Trend)
		}
		return nil
	})
}

// TestOrbitEnvListStateFilter — AC requirement (TROUBLED čitateľní z DB): filter
// jedným aj viacerými stavmi, bez argumentov všetky, poradie podľa PK.
func TestOrbitEnvListStateFilter(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		env := store.NewRepos(db).OrbitEnv
		fixtures := []struct{ src, state string }{
			{"zdroj-a", "TROUBLED"}, {"zdroj-b", "NOISY"}, {"zdroj-c", "SILENT"},
		}
		for i, f := range fixtures {
			if err := env.UpsertEnvSnapshot(ctx, oeSnap(f.src, f.state, "[]", "", "", testTime(time.Duration(i)*time.Minute))); err != nil {
				return fmt.Errorf("fixture %s: %w", f.src, err)
			}
		}

		all, err := env.ListEnvSnapshots(ctx)
		if err != nil {
			return err
		}
		if len(all) != 3 || all[0].Source != "zdroj-a" || all[2].Source != "zdroj-c" {
			return fmt.Errorf("všetky: %+v — očakávané 3 riadky podľa source", all)
		}

		troubled, err := env.ListEnvSnapshots(ctx, "TROUBLED")
		if err != nil {
			return err
		}
		if len(troubled) != 1 || troubled[0].Source != "zdroj-a" {
			return fmt.Errorf("filter TROUBLED: %+v", troubled)
		}

		two, err := env.ListEnvSnapshots(ctx, "TROUBLED", "NOISY")
		if err != nil {
			return err
		}
		if len(two) != 2 {
			return fmt.Errorf("filter 2 stavov: %+v", two)
		}

		// neznámy stav = chyba PRED SQL (vrátane tx), nie prázdny výsledok.
		if _, err := env.ListEnvSnapshots(ctx, "BOGUS"); err == nil {
			return fmt.Errorf("neplatný stav v List musel byť chyba")
		}
		// tx po nej stále platná (validácia prebehla pred SQL):
		if _, err := env.ListEnvSnapshots(ctx); err != nil {
			return fmt.Errorf("list po validáčnej chybe: %w", err)
		}
		return nil
	})
}

// TestOrbitEnvUpsertStateValidation — doména pred SQL: neplatný stav =
// zrozumiteľná chyba s množinou, tx zostáva použiteľná (rovnaký kontrakt
// ako UpdateState v requirement).
func TestOrbitEnvUpsertStateValidation(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		env := store.NewRepos(db).OrbitEnv
		err := env.UpsertEnvSnapshot(ctx, oeSnap("x", "WEIRD", "[]", "", "", testTime(0)))
		if err == nil {
			return fmt.Errorf("neplatný stav musel byť chyba")
		}
		want := "NOISY|TROUBLED|SILENT"
		if !strings.Contains(err.Error(), want) {
			return fmt.Errorf("chyba neobsahuje %q: %v", want, err)
		}
		if err := env.UpsertEnvSnapshot(ctx, oeSnap("x", "NOISY", "[]", "", "", testTime(0))); err != nil {
			return fmt.Errorf("tx po validáčnej chybe musela ostať platná: %w", err)
		}
		return nil
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
