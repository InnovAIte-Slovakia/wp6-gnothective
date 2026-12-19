// Migrácie: idempotentnosť a reverzielnosť (AK requirement, —
// "make migrate-up/down idempotentné" + "18/18 migrácií sa aplikujú aj zrušia" —
// s 000019 je AK 19/19, s 000020 (orbit_env_snapshot, requirement) je AK 20/20).
//
// Testy bežia na vlastnej databáze (migrationTestDatabase), pretože migrate
// down schému zničí — CRUD testy by inak záviseli od ich poradia.
package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// expectedMigrations — počet migračných párov v embed FS (E-01..E-17 + E-03b
// + 000019 additive ALTER pre problem_instance, requirements + 000020
// orbit_env_snapshot — nová tabuľa requirement F-104, preto expectedTables rastie
// na 19 + 000021 additive ALTER pre orbit_event (dedup_hash, truncated —
// requirements, #10; žiadna nová tabuľa, tabúľ ostáva 19) + 000022
// notification_tier_state — nová tabuľa requirement decision record D2
// research-born mimo E-xx; tabúľ je 20) + 000023 notification_outbox — nová
// tabuľa requirement (research-born mimo E-xx; tabúľ je 21) + 000024
// mute_rule — nová tabuľa requirement (research-born mimo E-xx
// decision record; tabúľ je 22) + 000025 audit_log_email — stĺpec email do
// existujúcej tabuľky audit_log (requirement, F-607; žiadna nová tabuľa
// tabúľ ostáva 22) + 000027 notification_outbox_thread — 2 stĺpce do
// notification_outbox (requirement, threading: cluster_id + members
// žiadna nová tabuľa, tabúľ ostáva 22) + 000028 fastpath_source_gate — CHECK
// known_pattern_activation_source_gate na known_pattern (S-07/requirement S2
// žiadna nová tabuľa, tabúľ ostáva 22) + 000029 correction_memory —
// nová tabuľa requirement (research-born, E-08 derivát; tabúľ je 23)
// + 000030 investigation_priority — stĺpec priority do existujúcej tabuľky
// investigation (requirement, R1b/D3: perzistencia priority pre claim
// poradie; žiadna nová tabuľa, tabúľ ostáva 23) + 000031 report_data_limited —
// stĺpce data_limited + data_limited_sources do existujúcej tabuľky report
// (requirement I3: honest verdict anotácia pre dashboard; žiadna nová
// tabuľa, tabúľ ostáva 23) + 000032 hypothesis_quoted_evidence — stĺpec
// quoted_evidence do existujúcej tabuľky hypothesis (requirement S-7
// forenzná stopa „prečo claim zlyhal" po ApplyDowngrade; additive JSONB
// NOT NULL DEFAULT '[]', žiadna nová tabuľa, tabúľ ostáva 23) + 000033
// stall_reason_report_missing — CHECK investigation_stall_reason_check
// rozšírený o 'report_missing' (requirement S-M3: report po closed
// neexistuje → failed namiesto ticho closed; žiadna nová tabuľa, tabúľ
// ostáva 23) + 000034 hypothesis_status_set — CHECK hypothesis_status_check
// rozšírený o 'ACTIVE' a 'REJECTED_CLAIM' (review finding D2+D3: survivor
// status pre Q7 #204 + rejected claim mimo survivors; žiadna nová tabuľa,
// tabúľ ostáva 23) + 000035 root_cause_status_check — NOVÝ CHECK
// report_root_cause_status_check na report.root_cause_status (review finding
// Q8 C10: stav UNPROVEN v DB doméne; stĺpec bol od 000008 plain text bez
// CHECK; žiadna nová tabuľa, tabúľ ostáva 23) + 000036 review_queue — NOVÁ
// tabuľa review_queue (review finding S-R2/S-R3: review stopa sporných PROVEN
// a cenných nálezov UNPROVEN, EU AI Act Art. 14 audit; research-born mimo
// E-xx, F-404; tabúľ je 24) + 000037 arbitration — NOVÁ tabuľa
// arbitration (review finding S-M2 item 4: DB stopa behu slepej arbitráže
// aggregate {m1a,m1b,m8,false_proven_ids,missed_proven_ids} + provenance;
// research-born mimo E-xx, requirement; tabúľ je 25) + 000038
// hypothesis_eliminated_by — stĺpec eliminated_by uuid[] NOT NULL DEFAULT '{}'
// do existujúcej tabuľky hypothesis (review finding R1 Q7/B7: gate-verified
// evidence IDs podopierajúce elimináciu sa perzistujú; žiadna nová tabuľa,
// tabúľ ostáva 25) + 000039 stall_reason_step_limit — CHECK
// investigation_stall_reason_check rozšírený o 'step_limit' (review finding
// D1: per-agent step limit oddelený od shared budget_calls; žiadna nová
// tabuľa, tabúľ ostáva 25) + 000040 hypothesis_abandoned — CHECK
// hypothesis_status_check rozšírený o 'ABANDONED' (review finding nález 7
// hypotéza opustená pri uzavretí investigácie; žiadna nová tabuľa, tabúľ
// ostáva 25) + 000041 notification_outbox_dead_letter — CHECK
// notification_outbox_state_check rozšírený o 'dead_letter' + stĺpec
// dead_lettered_at (review finding D2: terminálny dead-letter po vyčerpaní
// stropu pokusov; STATE-FLAG design, žiadna nová tabuľa, tabúľ ostáva 25)
// + 000042 arbitration_entries — stĺpec entries JSONB NOT NULL DEFAULT '[]'
// do existujúcej tabuľky arbitration (review finding S1: entries pre výpočet
// M2/M6/M7 z DB; additive, žiadna nová tabuľa, tabúľ ostáva 25) + 000043
// evidence_raw_result_limit_16mib — CHECK evidence_raw_result_limit
// 262144→16777216 na existujúcej tabuľke evidence (review finding S1, D1
// plný dôkaz sa ukladá, orezanie patrí renderu; žiadna nová tabuľa, tabúľ
// ostáva 25) + 000044 investigation_memory — NOVÁ tabuľa investigation_memory
// + additive stĺpce evidence.complete/full_loaded_at (review finding S1
// modelom riadená pamäť behu + P3 stavy dôkazu; research-born mimo E-xx,
// tabúľ je 27) + 000045 report_potential_candidate_status — CHECK
// report_root_cause_status_check rozšírený o 'POTENTIAL_CANDIDATE'
// (review finding: rozpoznaný kandidát s nevyvráteným rivalom; žiadna nová
// tabuľa, tabúľ ostáva 27).
const expectedMigrations = 45

// expectedTables — tabuľky, ktoré migrácie vytvoria (§2).
var expectedTables = []string{
	"orbit_event",             // E-01
	"problem_instance",        // E-02
	"problem_cluster",         // E-03
	"problem_cluster_member",  // E-03b
	"investigation",           // E-04
	"evidence",                // E-05
	"hypothesis",              // E-06
	"report",                  // E-07
	"investigation_feedback",  // E-08
	"known_pattern",           // E-09
	"acknowledgement",         // E-10
	"ingest_source",           // E-11
	"notification_rule",       // E-12
	"notification_sent",       // E-13
	"audit_log",               // E-14
	"idempotency_key",         // E-15
	"investigation_event",     // E-16
	"dead_letter",             // E-17
	"orbit_env_snapshot",      // 000020 (F-104/requirement, nie E-entita)
	"notification_tier_state", // 000022 (requirement decision record D2, nie E-entita)
	"notification_outbox",     // 000023 (requirement #40 — fronta doručenia, nie E-entita)
	"mute_rule",               // 000024 (requirement #21 — mute rules, nie E-entita)
	"service_config",          // 000026 (requirement #47 — config-layer overlay sekcií, nie E-entita)
	"correction_memory",       // 000029 (requirement #37 — korekčná pamäť z incorrect feedbacku, nie E-entita)
	"review_queue",            // 000036 (review finding — review stopa sporných PROVEN a cenných nálezov, nie E-entita)
	"arbitration",             // 000037 (review finding — DB stopa behu slepej arbitráže, nie E-entita)
	"investigation_memory",    // 000044 (review finding — modelom riadená pamäť behu, nie E-entita a NIE correction_memory)
}

// TestLatestMigration — najvyššia verzia zo zdroja bez DB (embed FS).
// Chytá posun počtu migrácií voči AK (19/19) skôr, než to skúsi CI.
func TestLatestMigration(t *testing.T) {
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	if latest != expectedMigrations {
		t.Fatalf("najvyššia migrácia = %d, očakávaná %d (pridali alebo zmizli páry?)", latest, expectedMigrations)
	}
}

// TestMigrateUpIsIdempotent — "up" dvakrát za sebou: druhý je no-op,
// verzia sa nepohne, schéma nie je dirty. Druhé up cez tú istú inštanciu
// (Migrátor) aj cez novú (MigrateUp helper = nový Migrator, ako to robí
// `make migrate-up` pri každom volaní znova).
func TestMigrateUpIsIdempotent(t *testing.T) {
	dsn := requireMigrationDSN(t)
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}

	first, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("prvý migrate up: %v", err)
	}
	if first != latest {
		t.Fatalf("verzia po prvom up = %d, očakávaná %d", first, latest)
	}

	// druhé up na tej istej inštancii — musí byť ErrNoChange → nil
	mg, err := store.NewMigrator(dsn)
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer func() { _ = mg.Close() }()
	if err := mg.Up(); err != nil {
		t.Fatalf("druhé up na rovnakej inštancii: %v", err)
	}
	if err := mg.Up(); err != nil {
		t.Fatalf("tretie up na rovnakej inštancii: %v", err)
	}
	version, dirty, err := mg.Version()
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	if dirty {
		t.Fatalf("schéma je dirty na verzii %d po opakovanom up", version)
	}
	if version != latest {
		t.Fatalf("verzia po opakovanom up = %d, očakávaná %d", version, latest)
	}

	// štvrte up z nového migrátora = cesta `make migrate-up`
	again, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("up z nového migrátora: %v", err)
	}
	if again != first {
		t.Fatalf("verzia sa zmenila medzi up: %d → %d", first, again)
	}
}

// TestMigrateDownToZeroThenReUp — kompletný revert na verziu 0, opakovaný
// down na nule (idempotentný), potom znovu-nahranie schémy na latest.
// To je celý cyklus, ktorý vyžaduje AK (`make migrate-down` + `migrate-up`).
func TestMigrateDownToZeroThenReUp(t *testing.T) {
	dsn := requireMigrationDSN(t)
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}

	// poistka: predchádzajúci test mohol nechať schému na latest — up je no-op
	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up (poistka): %v", err)
	}

	version, err := store.MigrateDown(dsn)
	if err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if version != 0 {
		t.Fatalf("verzia po down = %d, očakávaná 0 (nie všetky páry sa dali zrušiť)", version)
	}

	// down na nule = no-op, nie chyba
	again, err := store.MigrateDown(dsn)
	if err != nil {
		t.Fatalf("druhý migrate down na nule: %v", err)
	}
	if again != 0 {
		t.Fatalf("verzia po druhom down = %d, očakávaná 0", again)
	}

	reUp, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up po reverzii: %v", err)
	}
	if reUp != latest {
		t.Fatalf("verzia po znovu-nahratí = %d, očakávaná %d", reUp, latest)
	}
}

// TestMigrateCreatesAllTables — 19 tabuliek E-01..E-17 + E-03b +
// orbit_env_snapshot skutočne existuje a verzie sú vo vlastnej tabuľke
// (nie default schema_migrations — v klastrí je gnothective len jedna z DB,
// §4.2).
func TestMigrateCreatesAllTables(t *testing.T) {
	dsn := requireMigrationDSN(t)
	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	got := listBaseTables(t, dsn)

	found := make(map[string]bool, len(got))
	for _, name := range got {
		found[name] = true
	}
	for _, want := range expectedTables {
		if !found[want] {
			t.Errorf("tabuľka %s chýba (vytvorené: %s)", want, strings.Join(got, ", "))
		}
	}
	if !found[store.MigrationsTable] {
		t.Errorf("verzie nie sú v %s (vytvorené: %s)", store.MigrationsTable, strings.Join(got, ", "))
	}
	if found["schema_migrations"] {
		t.Errorf("vznikla default tabuľa schema_migrations — MigrationsTable nie je nastavená")
	}
	// +1 = tabuľka verzií; akákoľvek tabuľa navyše je nečakaný objekt.
	if len(got) != len(expectedTables)+1 {
		t.Errorf("počet tabuliek = %d, očakávaných %d (+1 verzie): %s",
			len(got), len(expectedTables), strings.Join(got, ", "))
	}
}

// TestSchemaAtLatestOnCRUDDatabase — DB, na ktorej bežia CRUD testy, je
// migrovaná tou istou cestou (store.MigrateUp) ako produkcia.
func TestSchemaAtLatestOnCRUDDatabase(t *testing.T) {
	if dbUnavailable != "" {
		t.Skipf("Docker/Postgres nedostupný: %s", dbUnavailable)
	}
	version, err := store.MigrateUp(testDSN)
	if err != nil {
		t.Fatalf("migrate up %s: %v", testDatabase, err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	if version != latest {
		t.Fatalf("verzia CRUD DB = %d, najvyššia dostupná %d", version, latest)
	}
}

// TestMigrationDSNFromEnvPriorities — rebríček DSN: migračné > runtime > chyba
// (§11 pozn.: migračné DSN je implementačné rozhodnutie decision record).
func TestMigrationDSNFromEnvPriorities(t *testing.T) {
	t.Setenv(store.EnvMigrationDatabaseURL, "")
	t.Setenv(store.EnvDatabaseURL, "")

	if _, err := store.MigrationDSNFromEnv(); err == nil {
		t.Fatal("bez oboch premenných sa očakáva chyba")
	} else if !strings.Contains(err.Error(), store.EnvMigrationDatabaseURL) {
		t.Fatalf("chyba nespomína %s: %v", store.EnvMigrationDatabaseURL, err)
	}

	t.Setenv(store.EnvDatabaseURL, "postgres://example/db-runtime")
	got, err := store.MigrationDSNFromEnv()
	if err != nil {
		t.Fatalf("fallback na runtime DSN: %v", err)
	}
	if got != "postgres://example/db-runtime" {
		t.Fatalf("fallback vrátil %q", got)
	}

	t.Setenv(store.EnvMigrationDatabaseURL, "postgres://example/db-migration")
	got, err = store.MigrationDSNFromEnv()
	if err != nil {
		t.Fatalf("migračné DSN: %v", err)
	}
	if got != "postgres://example/db-migration" {
		t.Fatalf("migračné DSN má prednosť pred runtime, vrátené %q", got)
	}
}

// listBaseTables — mená BASE TABLE v schéme public (zoznam, nie počet).
func listBaseTables(t *testing.T, dsn string) []string {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), testTxTimeout)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect (list tabuliek): %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	rows, err := conn.Query(ctx, `
		SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE'
		ORDER BY table_name`)
	if err != nil {
		t.Fatalf("list tabuliek: %v", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan tabuľky: %v", err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("iter tabuliek: %v", err)
	}
	return out
}

// Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
