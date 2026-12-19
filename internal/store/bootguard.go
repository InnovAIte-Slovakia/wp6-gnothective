package store

import (
	"fmt"
	"os"
	"strings"
)

// errBootGuardPrefix — spoločný prefix chýb boot guardu (Sonar S1192:
// literál sa opakoval na viacerých miestach; formát hlášok sa nemení).
const errBootGuardPrefix = "store: boot guard"

// wrapBootGuardErr — jediné miesto, kde sa skladá formátovací reťazec chyby
// (Sonar S1192: literál sa inak opakuje na každom wrap site). Zachováva
// errors.Is/As reťaz aj bajtovo rovnakú hlášku ako pôvodné fmt.Errorf volania.
func wrapBootGuardErr(err error) error { return fmt.Errorf("%s: %w", errBootGuardPrefix, err) }

// BootMigrateGuard — S-M1 (review finding): kontrola, že schéma DB zodpovedá
// binárke, ešte pred štartom služby. Incident 92e1d556 (2026-10-19): DB
// zostala na v31, binárka už mala migráciu 000032 → reportSinkAdapter.Save
// padal na SQLSTATE 42703 a dva behy (≈1,1M tokenov) sa stratili bez signálu.
//
// Zmluva volajúceho: chyba = štart MUSÍ byť zrušený (fail-fast, kultúra
// requirement), nikdy iba WARN — ticho je presne to, čo incident spôsobil.
//
// Rozhodnutia:
//   - verzia sa čítajú cez migrátor (Version()) na migračnom DSN, teda vždy
//     na primary: čítanie verzovacej tabuľky aj DDL patria mimo poolera
//     (§4.2, internal/store/README.md).
//   - GNOT_MIGRATE_ON_BOOT=true (default false) dovolí chýbajúce migrácie
//     doplniť priamo pri štarte; inak guard iba zlyhá s návodom.
func BootMigrateGuard() error {
	latest, err := LatestMigration()
	if err != nil {
		return err
	}
	dsn, err := MigrationDSNFromEnv()
	if err != nil {
		return wrapBootGuardErr(err)
	}
	mg, err := NewMigrator(dsn)
	if err != nil {
		return wrapBootGuardErr(err)
	}
	defer func() { _ = mg.Close() }()

	version, dirty, err := mg.Version()
	if err != nil {
		return wrapBootGuardErr(err)
	}
	return guardSchemaVersion(mg, version, latest, dirty)
}

// guardSchemaVersion — rozhodovacia tabuľka guardu; vyčlenené z
// BootMigrateGuard kvôli čitateľnosti a Sonar S3776 (kognitívna ≤15).
func guardSchemaVersion(mg *Migrator, version, latest uint, dirty bool) error {
	switch {
	case dirty:
		return fmt.Errorf(errBootGuardPrefix+": schéma je dirty na verzii %d (neukončená migrácia) — "+
			"over stav (`go run ./cmd/migrate version`), oprav ju ručne (golang-migrate force) "+
			"a spusti `cmd/migrate up`", version)
	case version > latest:
		return fmt.Errorf(errBootGuardPrefix+": schema version %d > binary supports %d — "+
			"nasaď build, ktorý zodpovedá verzii schémy (beží staršia binárka než schéma)",
			version, latest)
	case version < latest:
		if !migrateOnBootEnabled() {
			return fmt.Errorf(errBootGuardPrefix+": schema version %d < binary requires %d — "+
				"spusti `go run ./cmd/migrate up` (alebo make migrate-up) pred štartom, "+
				"alebo nastav %s=true pre automatickú migráciu pri boote",
				version, latest, EnvMigrateOnBoot)
		}
		return autoMigrateToLatest(mg, latest)
	default:
		return nil
	}
}

// autoMigrateToLatest — doplní chýbajúce migrácie a overí výsledok.
//
// Concurrency: vlastný pg advisory lock NIE je potrebný. golang-migrate
// v4.19.1 (pgx/v5 driver) berie pri každom Up() blokujúci advisory lock
// odvodený z (database, schema, migrations table):
// Migrate.Up → Migrate.lock → database/pgx/v5.(*Postgres).Lock →
// `SELECT pg_advisory_lock(crc32(schema\x00table\x00database))`.
// Dve repliky štartujúce naraz sa preto serializujú: druhá čaká na zámok a
// jej Up() skončí ako migrate.ErrNoChange (verzia už je latest → nil).
// Rovnaký mechanizmus chráni súbeh s `cmd/migrate`. Zámok sa uvoľní pri
// Unlock/Close migrátora (defer v BootMigrateGuard).
func autoMigrateToLatest(mg *Migrator, latest uint) error {
	if err := mg.Up(); err != nil {
		return fmt.Errorf(errBootGuardPrefix+": automatická migrácia zlyhala: %w", err)
	}
	version, dirty, err := mg.Version()
	if err != nil {
		return wrapBootGuardErr(err)
	}
	if dirty || version != latest {
		return fmt.Errorf(errBootGuardPrefix+": po automatickej migrácii verzia %d (dirty=%t), očakávaná %d",
			version, dirty, latest)
	}
	return nil
}

// migrateOnBootEnabled — GNOT_MIGRATE_ON_BOOT (default false); rovnaká
// konvencia čítania booleanu ako ensureDirectDSN (GNOT_MIGRATE_ALLOW_POOLER).
func migrateOnBootEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(EnvMigrateOnBoot)), "true")
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (review finding remediation cyklus 2: wrapBootGuardErr — jediný wrap helper pre chybový formát, sonar go:S1192)
