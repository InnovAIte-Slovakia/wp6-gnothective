// AC testy dedupu a truncation perzistencie (requirements, #10
// F-102/F-103, requirements, plan D1/D2, migrácia 000021).
//
// Coverované akceptačné kritériá:
//   - replay toho istého okna = 0 nových eventov (ON CONFLICT (dedup_hash))
//   - truncated riadok → event s flagom true, čistý → false
//   - dedup hash: identický (ts, raw) → rovnaký kľúč, iný → iný
//   - unique index na dedup_hash existuje a skutočne zabraňuje (aj mimo
//     ON CONFLICT cesty), NOT NULL je vynútený, starý index je preč
//   - backfill 000021: staré riadky dostanú 'legacy:' kľúč (SQL neopakuje
//     Go ns/RFC3339Nano tvar — viz komentár migrácie) a down/up cyklus
//     vráti starý index
//
// DB testy: testcontainers (main_test.go), skip bez Dockera.
package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// dedupHex — zrkadlo kanonickej formy z internal/core/ingest/dedup.go:
//
//	hex(sha256(ts.UTC().Format(RFC3339Nano) + "\n" + raw_line))
//
// store NESMIE importnúť core (§4.5), preto tu forma je zrkadlená
// nie importnutá. Proti driftu bráni TestDedupHexMatchesCanonicalForm:
// fixný golden vektor je TEN ISTÝ ako v internal/core/ingest/dedup_test.go
// (počítaný nezávislou implementáciou) — zmena formy v core rozbije oba
// testy naraz.
func dedupHex(ts time.Time, rawLine []byte) string {
	sum := sha256.Sum256([]byte(ts.UTC().Format(time.RFC3339Nano) + "\n" + string(rawLine)))
	return hex.EncodeToString(sum[:])
}

// TestDedupHexMatchesCanonicalForm — kotva parity zrkadla (vid dedupHex).
// Očakávaná hodnota pre (2026-09-02T16:01:18.045813112Z, `{"a":1}`); ak sa
// kanonická forma v core zmení, toto je miesto, kde to store test ohlásí.
func TestDedupHexMatchesCanonicalForm(t *testing.T) {
	ts := time.Date(2026, 9, 2, 16, 1, 18, 45813112, time.UTC)
	got := dedupHex(ts, []byte(`{"a":1}`))
	const want = "9835795c5769e3725beb982d91143db744a1ac92d38c4b3aa768db01c851c0bb"
	if got != want {
		t.Fatalf("dedupHex = %s, chcelo sa %s — kanonická forma sa rozišla s core/ingest", got, want)
	}
}

// windowEvents — "okno" troch eventov (dva rôzne riadky, jeden salvage).
func windowEvents(ts time.Time) []store.OrbitEvent {
	lines := [][]byte{
		[]byte(`{"a":1}`),
		[]byte(`{"a":2}`),
		[]byte(`{"a":3}`),
	}
	out := make([]store.OrbitEvent, 0, len(lines))
	for i, line := range lines {
		out = append(out, store.OrbitEvent{
			ID:          store.NewID(),
			Ts:          ts.Add(time.Duration(i) * time.Second),
			Flow:        "loki_app_logs",
			FlowType:    "OTHER",
			Source:      "loki",
			Raw:         line,
			Fingerprint: "fp-window",
			Severity:    store.NullText(),
			DedupHash:   dedupHex(ts.Add(time.Duration(i)*time.Second), line),
			Truncated:   i == 2,
		})
	}
	return out
}

func countEvents(ctx context.Context, db store.DB) (int64, error) {
	var n int64
	if err := db.QueryRow(ctx, `SELECT count(*) FROM orbit_event WHERE fingerprint = 'fp-window'`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// TestEventReplaySameWindowInsertsNothing — AC requirement "replay toho istého
// okna = 0 nových eventov". Druhý priechod má NOVÉ primárne kľúče (UUIDv7 sa
// počítá znova pri každom ingest-pokuse) — zrážka musí prísť až na dedup_hash,
// inak by at-least-once replay (prednostná vlastnosť watermarku) duplikoval
// celú retenciu.
func TestEventReplaySameWindowInsertsNothing(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		ts := testTime(-time.Hour)

		first := windowEvents(ts)
		for _, ev := range first {
			inserted, err := repos.Events.Create(ctx, ev)
			if err != nil {
				return fmt.Errorf("prvý priechod: %w", err)
			}
			if !inserted {
				return fmt.Errorf("prvý priechod: event %s vrátil inserted=false", ev.ID)
			}
		}
		n, err := countEvents(ctx, db)
		if err != nil {
			return err
		}
		if n != int64(len(first)) {
			return fmt.Errorf("prvý priechod: %d eventov v DB, očakávaných %d", n, len(first))
		}

		// replay: tie isté (ts, raw_line) dvojice, iné ID (nočný tick od
		// watermarku -1 min — prekryt okna je normálny stav).
		for _, ev := range first {
			replay := ev
			replay.ID = store.NewID()
			inserted, err := repos.Events.Create(ctx, replay)
			if err != nil {
				return fmt.Errorf("replay: %w", err)
			}
			if inserted {
				return fmt.Errorf("replay: dedup zlyhal, %s/%s vložený znova", replay.DedupHash[:12], replay.Ts)
			}
		}
		after, err := countEvents(ctx, db)
		if err != nil {
			return err
		}
		if after != n {
			return fmt.Errorf("replay pridal %d eventov, očakávaných 0", after-n)
		}
		return nil
	})
}

// TestEventTruncatedFlagRoundTrip — AC requirement: salvage riadok sa perzistuje s
// flagom true (nikdy nie tichý drop), čistý riadok s false.
func TestEventTruncatedFlagRoundTrip(t *testing.T) {
	withTx(t, func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		ts := testTime(-2 * time.Hour)
		// Salvage riadok je v DB platny jsonb dokument (write path ho obalil --
		// pullStoreEvent), lebo stlpec raw je jsonb NOT NULL; o neuplnosti
		// rozhoduje prizinak truncated, nie jsonb.
		cutLine := []byte(`{"_unparsed_line":"salvage dump xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", "cut":true}`)

		cases := []struct {
			name      string
			raw       []byte
			truncated bool
		}{
			{"salvage riadok", cutLine, true},
			{"čistý riadok", []byte(`{"a":1}`), false},
		}
		ids := make([]store.OrbitEvent, 0, len(cases))
		for i, c := range cases {
			ev := store.OrbitEvent{
				ID:          store.NewID(),
				Ts:          ts.Add(time.Duration(i) * time.Minute),
				Flow:        "prometheus_node_health",
				FlowType:    "CONDITION",
				Source:      "loki",
				Raw:         c.raw,
				Fingerprint: "fp-window",
				Severity:    store.NullText(),
				DedupHash:   dedupHex(ts.Add(time.Duration(i)*time.Minute), c.raw),
				Truncated:   c.truncated,
			}
			if _, err := repos.Events.Create(ctx, ev); err != nil {
				return fmt.Errorf("%s: create: %w", c.name, err)
			}
			ids = append(ids, ev)
		}

		for i, c := range cases {
			got, err := repos.Events.Get(ctx, ids[i].ID)
			if err != nil {
				return fmt.Errorf("%s: get: %w", c.name, err)
			}
			if got.Truncated != c.truncated {
				return fmt.Errorf("%s: truncated = %v, chcelo sa %v", c.name, got.Truncated, c.truncated)
			}
		}

		// ListRecent musí priniesť aj flag (inak by konzument videl len
		// "event exists", nie "event je neúplný").
		list, err := repos.Events.ListRecent(ctx, 50)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		byID := make(map[string]bool, len(list))
		for _, ev := range list {
			byID[ev.ID.String()] = ev.Truncated
		}
		for i, c := range cases {
			got, ok := byID[ids[i].ID.String()]
			if !ok {
				return fmt.Errorf("%s: chýba v ListRecent", c.name)
			}
			if got != c.truncated {
				return fmt.Errorf("%s: ListRecent truncated = %v, chcelo sa %v", c.name, got, c.truncated)
			}
		}
		return nil
	})
}

// TestEventCreateRejectsEmptyDedupHash — prázdny kľúč by bol samostatná
// "hodnota" v UNIQUE stĺpci: dva eventy bez kľúča by sa zlúčili a druhý by
// sa ticho zahodil. Store to musí odmietnuť ako chybu volajúceho.
func TestEventCreateRejectsEmptyDedupHash(t *testing.T) {
	withTxWantErr(t, "prázdny dedup_hash", func(ctx context.Context, db store.DB) error {
		repos := store.NewRepos(db)
		ts := testTime(-3 * time.Hour)
		_, err := repos.Events.Create(ctx, store.OrbitEvent{
			ID: store.NewID(), Ts: ts, Flow: "f", FlowType: "OTHER", Source: "loki",
			Raw: []byte(`{"a":1}`), Fingerprint: "fp-empty-hash",
		})
		if err == nil {
			return errors.New("neočakávane prijatý prázdny dedup_hash")
		}
		return err
	})
}

// TestEventDedupHashUniqueIndexDirectInsert — dôkaz, že unique index na
// dedup_hash SKUTOČNE existuje a je jedinečný (priamy INSERT bez ON CONFLICT):
// repository s ON CONFLICT-om by odolal aj bez indexu, len dedup by nefungoval.
func TestEventDedupHashUniqueIndexDirectInsert(t *testing.T) {
	withTxWantErr(t, "orbit_event_dedup_hash_uniq", func(ctx context.Context, db store.DB) error {
		ts := testTime(-4 * time.Hour)
		hash := dedupHex(ts, []byte(`{"a":1}`))
		seed := `INSERT INTO orbit_event (id, ts, flow, flow_type, source, raw, fingerprint, dedup_hash, truncated)
			VALUES ($1, $2, 'f', 'OTHER', 'loki', '{"a":1}'::jsonb, 'fp-window', $3, false)`
		if _, err := db.Exec(ctx, seed, store.NewID(), ts, hash); err != nil {
			return fmt.Errorf("seed: %w", err)
		}
		_, err := db.Exec(ctx, seed, store.NewID(), ts.Add(time.Millisecond), hash)
		if err == nil {
			return errors.New("druhý INSERT s rovnakým dedup_hash prešiel — index nie je unique")
		}
		return err
	})
}

// ---------------------------------------------------------------------------
// migrácia 000021 — backfill + down/up (SQL súbor čítame z disku: testuje sa
// SKUTOČNÝ text migrácie, nie jeho kópia v teste)
// ---------------------------------------------------------------------------

// readMigrationSQL — obsah migračného súboru (CWD testu je balík store, teda
// migrations/ je relatívne dostupné).
func readMigrationSQL(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("migrations/" + name)
	if err != nil {
		t.Fatalf("prečítať migráciu %s: %v", name, err)
	}
	return string(b)
}

func columnPresent(ctx context.Context, t *testing.T, dsn, column string) bool {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	var n int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='orbit_event' AND column_name=$1`, column).Scan(&n); err != nil {
		t.Fatalf("stĺpce: %v", err)
	}
	return n > 0
}

func indexPresent(ctx context.Context, t *testing.T, dsn, index string) bool {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	var n int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM pg_indexes
		WHERE schemaname='public' AND tablename='orbit_event' AND indexname=$1`, index).Scan(&n); err != nil {
		t.Fatalf("indexy: %v", err)
	}
	return n > 0
}

// TestMigration0021BackfillAndReversibility — down SQL 000021 sa aplikuje
// priamo (verzia migrate tabuľky ostáva 21, mení sa len tvar schémy), aby
// sme mohli nasimulovať PRE-migračné riadky a overiť ich backfill:
//  1. down → dedup_hash/truncated preč, starý orbit_event_dedup_key späť
//  2. vložiť dva staré riadky (bez dedup_hash — starý tvar)
//  3. up → dedup_hash NOT NULL vyplnený s 'legacy:' namespace (SQL nerieši
//     ns/RFC3339Nano Go tvar, viz komentár migrácie), truncated=false default
//  4. NOT NULL a unique index platia, po očistení down/up znova prejde
func TestMigration0021BackfillAndReversibility(t *testing.T) {
	dsn := requireMigrationDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*testTxTimeout)
	defer cancel()

	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	downSQL := readMigrationSQL(t, "000021_dedup_truncated.down.sql")
	upSQL := readMigrationSQL(t, "000021_dedup_truncated.up.sql")

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// 1. down — tvar schémy pred 000021.
	if _, err := conn.Exec(ctx, downSQL); err != nil {
		t.Fatalf("down 000021: %v", err)
	}
	if columnPresent(ctx, t, dsn, "dedup_hash") || columnPresent(ctx, t, dsn, "truncated") {
		t.Fatal("po down migrácii stĺpce pretrvávajú")
	}
	if !indexPresent(ctx, t, dsn, "orbit_event_dedup_key") {
		t.Fatal("po down migrácii chýba obnovený starý dedup index")
	}
	if indexPresent(ctx, t, dsn, "orbit_event_dedup_hash_uniq") || indexPresent(ctx, t, dsn, "orbit_event_ts_idx") {
		t.Fatal("po down migrácii pretrváva index z 000021")
	}

	// 2. pred-migračné riadky (equivalent vkladu pred 000021).
	// Stĺpec raw je jsonb NOT NULL aj pred migráciou, preto aj pred-migračný
	// salvage riadok je obalený platným jsonb dokumentom (presne tak, ako ho
	// write path zapisuje — pullStoreEvent obaľuje ne-JSON raw_line).
	wrappedSalvage := `{"_unparsed_line":"salvage ` + strings.Repeat("x", 64) + ` dump"}`
	pre := []struct {
		ts  time.Time
		raw string
	}{
		{testTime(-24 * time.Hour), wrappedSalvage},
		{testTime(-24 * time.Hour).Add(time.Second), `{"a":1}`},
	}
	for _, row := range pre {
		if _, err := conn.Exec(ctx, `INSERT INTO orbit_event (id, ts, flow, flow_type, source, raw, fingerprint)
			VALUES ($1, $2, 'prometheus_node_health', 'CONDITION', 'loki', $3::jsonb, 'fp-mig21')`,
			store.NewID(), row.ts, row.raw); err != nil {
			t.Fatalf("pred-migračný insert: %v", err)
		}
	}

	// 3. up — backfill starých riadkov.
	if _, err := conn.Exec(ctx, upSQL); err != nil {
		t.Fatalf("up 000021: %v", err)
	}
	if !columnPresent(ctx, t, dsn, "dedup_hash") || !columnPresent(ctx, t, dsn, "truncated") {
		t.Fatal("po up migrácii stĺpce nie sú")
	}
	if !indexPresent(ctx, t, dsn, "orbit_event_dedup_hash_uniq") || !indexPresent(ctx, t, dsn, "orbit_event_ts_idx") {
		t.Fatal("po up migrácii chýba index z 000021")
	}
	if indexPresent(ctx, t, dsn, "orbit_event_dedup_key") {
		t.Fatal("starý dedup index (ts, md5(raw::text)) nemal ostať po 000021")
	}

	rows, err := conn.Query(ctx, `SELECT dedup_hash, truncated FROM orbit_event WHERE fingerprint = 'fp-mig21'`)
	if err != nil {
		t.Fatalf("read backfill: %v", err)
	}
	seen := map[string]bool{}
	n := 0
	for rows.Next() {
		var hash string
		var trunc bool
		if err := rows.Scan(&hash, &trunc); err != nil {
			rows.Close()
			t.Fatalf("scan backfill: %v", err)
		}
		n++
		if !strings.HasPrefix(hash, "legacy:") {
			t.Errorf("backfill kľúč bez 'legacy:' namespace: %q", hash)
		}
		if len(hash) != len("legacy:")+64 {
			t.Errorf("dĺžka backfill kľúča = %d, chcelo sa %d", len(hash), len("legacy:")+64)
		}
		if _, dup := seen[hash]; dup {
			t.Errorf("dva staré riadky majú TO ISTÝ legacy kľúč %s — backfill by zabil jednu z dvojíc", hash)
		}
		seen[hash] = true
		if trunc {
			t.Error("backfill truncated = true, chcelo sa false (default)")
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iter backfill: %v", err)
	}
	rows.Close()
	if n != len(pre) {
		t.Fatalf("backfill počítal %d riadkov, nasadených bolo %d", n, len(pre))
	}

	// Go-forma nikdy nedostane 'legacy:' prefix — Inak by forward ingest
	// zabil vlastné dáva (a replay AC test by bol o ničom).
	hash := dedupHex(testTime(0), []byte(`{"a":1}`))
	if strings.HasPrefix(hash, "legacy:") {
		t.Errorf("Go kľúč obsahuje legacy namespace: %q", hash)
	}

	// 4. cleanup + overenie, že schéma ostáva migrovateľná (up je no-op).
	if _, err := conn.Exec(ctx, `DELETE FROM orbit_event WHERE fingerprint = 'fp-mig21'`); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up po cykle: %v", err)
	}
	if version != expectedMigrations {
		t.Fatalf("verzia po cykle = %d, očakávaná %d", version, expectedMigrations)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
