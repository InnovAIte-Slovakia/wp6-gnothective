// Test schema_version adaptéra (review finding D-1): hodnota v /healthz
// a /version musí byť PRESNE tá verzia schémy, ktorú pozná binárka — teda ten
// istý zdroj, ktorý pri boote porovnáva store.BootMigrateGuard s live DB
// (#199). Test viaže adaptér na tento zdroj, aby sa v budúcnosti nemohla
// schema_version ticho odpojiť od migrácií (napr. natvrdo zadané číslo).
package main

import (
	"strconv"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// TestSchemaVersionAdapterMatchesBootGuardSource — adaptér vracia najvyššiu
// migráciu z embed FS (store.LatestMigration) ako reťazec; nikdy "unknown",
// keď embed FS migrácie obsahuje (čo vždy obsahuje — sú súčasťou binárky).
func TestSchemaVersionAdapterMatchesBootGuardSource(t *testing.T) {
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("store.LatestMigration: %v", err)
	}
	if latest == 0 {
		t.Fatal("LatestMigration = 0 — embed FS migrácií je prázdny, adaptér by hlásil nezmysel")
	}
	want := strconv.FormatUint(uint64(latest), 10)
	if got := (schemaVersionAdapter{}).SchemaVersion(); got != want {
		t.Errorf("schema_version = %q, chceme %q (zdroj boot guardu #199)", got, want)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
