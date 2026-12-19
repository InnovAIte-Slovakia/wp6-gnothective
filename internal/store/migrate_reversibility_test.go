// Reversibilita down migrácií 000039/000040/000041 (review finding F5, AK-5).
//
// Down súbor musí byť SEBAOBSAŽNÝ: vlastný UPDATE pred zúžením CHECK, aby
// rollback nezostal zaseknutý na 23514 pri riadkoch, ktoré zaviedla práve up
// migrácia. Predtým musel operátor spustiť ručný UPDATE mimo migrácie — inak
// down padol na CHECK a rollback sa nedal dokončiť.
//
// Test aplikuje SKUTOČNÉ SQL súbory z disku (rovnaký prístup ako
// TestMigration0021BackfillAndReversibility), simuluje riadky v nových
// hodnotách, spustí down/up cyklus v poradí rollbacku a overí dátový prevod.
package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// columnExistsIn — stĺpec v konkrétnej tabuľke (columnPresent je viazaný na
// orbit_event; tu potrebujeme notification_outbox).
func columnExistsIn(ctx context.Context, t *testing.T, conn *pgx.Conn, table, column string) bool {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name=$1 AND column_name=$2`, table, column).Scan(&n); err != nil {
		t.Fatalf("stĺpce %s.%s: %v", table, column, err)
	}
	return n > 0
}

// execMigrationFile — spustí migračný súbor z disku.
func execMigrationFile(ctx context.Context, t *testing.T, conn *pgx.Conn, name string) {
	t.Helper()
	if _, err := conn.Exec(ctx, readMigrationSQL(t, name)); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// wantConstraintViolation — príkaz musí padnúť na pomenovaný CHECK (fail-loud,
// nie tiché zahodenie hodnoty).
func wantConstraintViolation(ctx context.Context, t *testing.T, conn *pgx.Conn, constraint, what, stmt string, args ...any) {
	t.Helper()
	_, err := conn.Exec(ctx, stmt, args...)
	if err == nil {
		t.Fatalf("%s prešlo — CHECK %s neplatí", what, constraint)
	}
	if !strings.Contains(err.Error(), constraint) {
		t.Fatalf("%s padlo na inom obmedzení než %s: %v", what, constraint, err)
	}
}

// TestMigrationReversibility000039to000041 — down/up cyklus 000041 → 000040 →
// 000039 (poradie rollbacku) a späť 000039 → 000040 → 000041.
func TestMigrationReversibility000039to000041(t *testing.T) {
	dsn := requireMigrationDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*testTxTimeout)
	defer cancel()

	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// 1. riadky v hodnotách, ktoré zaviedli 000039/000040/000041.
	clusterID := store.NewID()
	if _, err := conn.Exec(ctx,
		"INSERT INTO problem_cluster (id, category) VALUES ($1, 'network')", clusterID); err != nil {
		t.Fatalf("seed problem_cluster: %v", err)
	}
	invID := store.NewID()
	if _, err := conn.Exec(ctx,
		"INSERT INTO investigation (id, problem_cluster_id, state, stall_reason) VALUES ($1, $2, 'new', 'step_limit')",
		invID, clusterID); err != nil {
		t.Fatalf("seed investigation (step_limit): %v", err)
	}
	hypID := store.NewID()
	if _, err := conn.Exec(ctx,
		`INSERT INTO hypothesis (id, investigation_id, ord, "text", status) VALUES ($1, $2, 1, 'H1', 'ABANDONED')`,
		hypID, invID); err != nil {
		t.Fatalf("seed hypothesis (ABANDONED): %v", err)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO notification_outbox (tier, priority, next_attempt_at, state, dead_lettered_at, last_error)
		 VALUES ('tier1', 0, now(), 'dead_letter', now(), 'mig230')`); err != nil {
		t.Fatalf("seed notification_outbox (dead_letter): %v", err)
	}

	// 2. down v poradí rollbacku: 000041 → 000040 → 000039.
	execMigrationFile(ctx, t, conn, "000041_notification_outbox_dead_letter.down.sql")
	var outboxState string
	if err := conn.QueryRow(ctx,
		"SELECT state FROM notification_outbox WHERE last_error = 'mig230'").Scan(&outboxState); err != nil {
		t.Fatalf("čítať outbox po down 000041: %v", err)
	}
	if outboxState != "failed" {
		t.Fatalf("down 000041 nepremapoval dead_letter → failed (stav %q)", outboxState)
	}
	if columnExistsIn(ctx, t, conn, "notification_outbox", "dead_lettered_at") {
		t.Fatal("po down 000041 stĺpec dead_lettered_at pretrváva")
	}
	wantConstraintViolation(ctx, t, conn, "notification_outbox_state_check", "UPDATE na dead_letter po down",
		"UPDATE notification_outbox SET state = 'dead_letter' WHERE last_error = 'mig230'")

	execMigrationFile(ctx, t, conn, "000040_hypothesis_abandoned.down.sql")
	var hypStatus string
	if err := conn.QueryRow(ctx, "SELECT status FROM hypothesis WHERE id = $1", hypID).Scan(&hypStatus); err != nil {
		t.Fatalf("čítať hypothesis po down 000040: %v", err)
	}
	if hypStatus != "ACTIVE" {
		t.Fatalf("down 000040 nepremapoval ABANDONED → ACTIVE (stav %q)", hypStatus)
	}
	wantConstraintViolation(ctx, t, conn, "hypothesis_status_check", "UPDATE na ABANDONED po down",
		"UPDATE hypothesis SET status = 'ABANDONED' WHERE id = $1", hypID)

	execMigrationFile(ctx, t, conn, "000039_stall_reason_step_limit.down.sql")
	var stall string
	if err := conn.QueryRow(ctx, "SELECT stall_reason FROM investigation WHERE id = $1", invID).Scan(&stall); err != nil {
		t.Fatalf("čítať investigation po down 000039: %v", err)
	}
	if stall != "budget_calls" {
		t.Fatalf("down 000039 nepremapoval step_limit → budget_calls (stav %q)", stall)
	}
	wantConstraintViolation(ctx, t, conn, "investigation_stall_reason_check", "UPDATE na step_limit po down",
		"UPDATE investigation SET stall_reason = 'step_limit' WHERE id = $1", invID)

	// 3. up späť v doprednom poradí: 000039 → 000040 → 000041.
	execMigrationFile(ctx, t, conn, "000039_stall_reason_step_limit.up.sql")
	if _, err := conn.Exec(ctx, "UPDATE investigation SET stall_reason = 'step_limit' WHERE id = $1", invID); err != nil {
		t.Fatalf("po up 000039 step_limit neprešlo CHECK: %v", err)
	}

	execMigrationFile(ctx, t, conn, "000040_hypothesis_abandoned.up.sql")
	if _, err := conn.Exec(ctx, "UPDATE hypothesis SET status = 'ABANDONED' WHERE id = $1", hypID); err != nil {
		t.Fatalf("po up 000040 ABANDONED neprešlo CHECK: %v", err)
	}

	execMigrationFile(ctx, t, conn, "000041_notification_outbox_dead_letter.up.sql")
	if !columnExistsIn(ctx, t, conn, "notification_outbox", "dead_lettered_at") {
		t.Fatal("po up 000041 chýba stĺpec dead_lettered_at")
	}
	if _, err := conn.Exec(ctx, "UPDATE notification_outbox SET state = 'dead_letter' WHERE last_error = 'mig230'"); err != nil {
		t.Fatalf("po up 000041 dead_letter neprešlo CHECK: %v", err)
	}

	// 4. cleanup + schéma ostáva migrovateľná (up je no-op).
	if _, err := conn.Exec(ctx, "DELETE FROM notification_outbox WHERE last_error = 'mig230'"); err != nil {
		t.Fatalf("cleanup outbox: %v", err)
	}
	if _, err := conn.Exec(ctx, "DELETE FROM hypothesis WHERE id = $1", hypID); err != nil {
		t.Fatalf("cleanup hypothesis: %v", err)
	}
	if _, err := conn.Exec(ctx, "DELETE FROM investigation WHERE id = $1", invID); err != nil {
		t.Fatalf("cleanup investigation: %v", err)
	}
	if _, err := conn.Exec(ctx, "DELETE FROM problem_cluster WHERE id = $1", clusterID); err != nil {
		t.Fatalf("cleanup problem_cluster: %v", err)
	}
	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up po cykle: %v", err)
	}
	if version != expectedMigrations {
		t.Fatalf("verzia po cykle = %d, očakávaná %d", version, expectedMigrations)
	}
}

// tableExistsIn — BASE TABLE v schéme public (000044 down ju zhadzuje;
// columnExistsIn kontroluje stĺpce, tu treba samotnú tabuľku).
func tableExistsIn(ctx context.Context, t *testing.T, conn *pgx.Conn, table string) bool {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema='public' AND table_name=$1 AND table_type='BASE TABLE'`, table).Scan(&n); err != nil {
		t.Fatalf("tabuľka %s: %v", table, err)
	}
	return n > 0
}

// TestMigrationReversibility000044 — down/up cyklus 000044 (review finding S1).
//
// Reversibilita je SCHEMA-LEVEL (rovnaká disciplína ako 000043 down):
// investigation_memory riadky a príznak complete=false nemajú v schéme pred
// 000044 kam zapísať význam, preto down tabuľku zhodí a stĺpce zruší — dátová
// strata je dokumentovaná v down súbore, nie tichá. Test overí: (1) schéma po
// up, (2) CHECK ≥1 evidence id, (3) down zhodí len objekty 000044 (evidence
// riadky prežívajú), (4) up schému obnoví a tabuľka je použiteľná.
func TestMigrationReversibility000044(t *testing.T) {
	dsn := requireMigrationDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*testTxTimeout)
	defer cancel()

	if _, err := store.MigrateUp(dsn); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// 1. schéma po up: tabuľka pamäte + oba evidence stavy.
	if !tableExistsIn(ctx, t, conn, "investigation_memory") {
		t.Fatal("po up 000044 chýba tabuľka investigation_memory")
	}
	if !columnExistsIn(ctx, t, conn, "evidence", "complete") {
		t.Fatal("po up 000044 chýba stĺpec evidence.complete")
	}
	if !columnExistsIn(ctx, t, conn, "evidence", "full_loaded_at") {
		t.Fatal("po up 000044 chýba stĺpec evidence.full_loaded_at")
	}

	// 2. seed: investigácia + plný dôkaz (complete=true default od 000044) + fakt.
	clusterID := store.NewID()
	if _, err := conn.Exec(ctx,
		"INSERT INTO problem_cluster (id, category) VALUES ($1, 'network')", clusterID); err != nil {
		t.Fatalf("seed problem_cluster: %v", err)
	}
	invID := store.NewID()
	if _, err := conn.Exec(ctx,
		"INSERT INTO investigation (id, problem_cluster_id, state) VALUES ($1, $2, 'new')", invID, clusterID); err != nil {
		t.Fatalf("seed investigation: %v", err)
	}
	evID := store.NewID()
	if _, err := conn.Exec(ctx,
		`INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
		 VALUES ($1, $2, 'loki_query', 'q', now(), '{"data":"plny"}', 'sha256:mig254')`, evID, invID); err != nil {
		t.Fatalf("seed evidence: %v", err)
	}
	var complete bool
	if err := conn.QueryRow(ctx, "SELECT complete FROM evidence WHERE id = $1", evID).Scan(&complete); err != nil {
		t.Fatalf("čítať evidence.complete: %v", err)
	}
	if !complete {
		t.Fatal("evidence.complete default nie je true (000044 DEFAULT)")
	}

	memID := store.NewID()
	if _, err := conn.Exec(ctx,
		`INSERT INTO investigation_memory (id, investigation_id, turn, fact, evidence_ids)
		 VALUES ($1, $2, 3, 'fakt z tretieho kroku', ARRAY[$3::uuid])`, memID, invID, evID); err != nil {
		t.Fatalf("seed investigation_memory: %v", err)
	}

	// P3 kontrakt: prázdne evidence_ids padne na CHECK (nie tichý zápis).
	wantConstraintViolation(ctx, t, conn, "investigation_memory_evidence_ids_nonempty",
		"memory_insert bez evidence",
		"INSERT INTO investigation_memory (id, investigation_id, turn, fact, evidence_ids) VALUES ($1, $2, 4, 'bez', '{}'::uuid[])",
		store.NewID(), invID)

	// 3. down: 000044 objekty preč, evidence RIADKY prežívajú (down nemaže dáta).
	execMigrationFile(ctx, t, conn, "000044_investigation_memory.down.sql")
	if tableExistsIn(ctx, t, conn, "investigation_memory") {
		t.Fatal("po down 000044 tabuľka investigation_memory pretrváva")
	}
	if columnExistsIn(ctx, t, conn, "evidence", "complete") {
		t.Fatal("po down 000044 stĺpec evidence.complete pretrváva")
	}
	if columnExistsIn(ctx, t, conn, "evidence", "full_loaded_at") {
		t.Fatal("po down 000044 stĺpec evidence.full_loaded_at pretrváva")
	}
	var evCount int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM evidence WHERE id = $1", evID).Scan(&evCount); err != nil {
		t.Fatalf("čítať evidence po down: %v", err)
	}
	if evCount != 1 {
		t.Fatalf("down 000044 zmazal evidence riadok (count %d) — nemá", evCount)
	}

	// 4. up: schéma obnovená, tabuľka prázdna (dátová strata je dokumentovaná),
	//    evidence riadok stále existuje a nový stĺpec sa doplní defaultom true.
	execMigrationFile(ctx, t, conn, "000044_investigation_memory.up.sql")
	if !tableExistsIn(ctx, t, conn, "investigation_memory") {
		t.Fatal("po up 000044 chýba tabuľka investigation_memory")
	}
	if !columnExistsIn(ctx, t, conn, "evidence", "complete") {
		t.Fatal("po up 000044 chýba stĺpec evidence.complete")
	}
	var memCount int
	if err := conn.QueryRow(ctx,
		"SELECT count(*) FROM investigation_memory WHERE investigation_id = $1", invID).Scan(&memCount); err != nil {
		t.Fatalf("čítať investigation_memory po up: %v", err)
	}
	if memCount != 0 {
		t.Fatalf("po down+up 000044 ostalo %d memory riadkov, čakané 0 (down je schema-level)", memCount)
	}
	if _, err := conn.Exec(ctx,
		`INSERT INTO investigation_memory (id, investigation_id, turn, fact, evidence_ids)
		 VALUES ($1, $2, 1, 'po re-upe', ARRAY[$3::uuid])`, store.NewID(), invID, evID); err != nil {
		t.Fatalf("po up 000044 memory insert zlyhal: %v", err)
	}

	// 5. cleanup + schéma ostáva migrovateľná (up je no-op na latest).
	if _, err := conn.Exec(ctx, "DELETE FROM investigation_memory WHERE investigation_id = $1", invID); err != nil {
		t.Fatalf("cleanup investigation_memory: %v", err)
	}
	if _, err := conn.Exec(ctx, "DELETE FROM evidence WHERE id = $1", evID); err != nil {
		t.Fatalf("cleanup evidence: %v", err)
	}
	if _, err := conn.Exec(ctx, "DELETE FROM investigation WHERE id = $1", invID); err != nil {
		t.Fatalf("cleanup investigation: %v", err)
	}
	if _, err := conn.Exec(ctx, "DELETE FROM problem_cluster WHERE id = $1", clusterID); err != nil {
		t.Fatalf("cleanup problem_cluster: %v", err)
	}
	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("migrate up po cykle: %v", err)
	}
	if version != expectedMigrations {
		t.Fatalf("verzia po cykle = %d, očakávaná %d", version, expectedMigrations)
	}
}

// Generated/modified by AI Kilo, used model ornith-1.5
