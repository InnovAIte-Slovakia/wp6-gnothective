// White-box testy wrapBootGuardErr (review finding sonar new_coverage): chybová
// cesta autoMigrateToLatest po úspešnom Up(), kde zlyhá až následný Version().
// Reálna DB túto postupnosť deterministicky nevyrobí (Up() volá Version()
// vnútri), preto test injektuje database.Driver s riadeným počtom volaní.
package store

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// errFakeVersion — porucha, ktorú má wrapBootGuardErr zabaliť.
var errFakeVersion = errors.New("simulovaná chyba Version()")

// wrapVersionFailDriver — database.Driver, ktorý prvý Version() (volaný z
// Up()) vráti latest (Up() teda nemá čo aplikovať → ErrNoChange → nil)
// a každý ďalší Version() zlyhá; Run/SetVersion sú no-op, takže test
// nepotrebuje DB ani buffering migrácií.
type wrapVersionFailDriver struct {
	latest       int
	versionCalls int
}

func (d *wrapVersionFailDriver) Open(string) (database.Driver, error) { return d, nil }
func (d *wrapVersionFailDriver) Close() error                         { return nil }
func (d *wrapVersionFailDriver) Lock() error                          { return nil }
func (d *wrapVersionFailDriver) Unlock() error                        { return nil }
func (d *wrapVersionFailDriver) Run(io.Reader) error                  { return nil }
func (d *wrapVersionFailDriver) SetVersion(int, bool) error           { return nil }
func (d *wrapVersionFailDriver) Drop() error                          { return nil }

func (d *wrapVersionFailDriver) Version() (int, bool, error) {
	d.versionCalls++
	if d.versionCalls == 1 {
		return d.latest, false, nil
	}
	return 0, false, errFakeVersion
}

// TestBootMigrateGuardAutoUpWrapsVersionError — auto-up prejde (Up() == nil),
// následný Version() zlyhá → chyba musí mať prefix wrapBootGuardErr a
// zachovať errors.Is reťaz.
func TestBootMigrateGuardAutoUpWrapsVersionError(t *testing.T) {
	latest, err := LatestMigration()
	if err != nil {
		t.Fatalf("LatestMigration: %v", err)
	}
	src, err := iofs.New(migrationFS, MigrationsDir)
	if err != nil {
		t.Fatalf("iofs.New: %v", err)
	}
	driver := &wrapVersionFailDriver{latest: int(latest)}
	m, err := migrate.NewWithInstance(sourceName, src, "version-fail", driver)
	if err != nil {
		t.Fatalf("migrate.NewWithInstance: %v", err)
	}
	mg := &Migrator{m: m}

	guardErr := autoMigrateToLatest(mg, latest)
	if guardErr == nil {
		t.Fatal("auto-up musí zlyhať pri chybe Version()")
	}
	msg := guardErr.Error()
	if !strings.HasPrefix(msg, errBootGuardPrefix+": ") {
		t.Errorf("chyba nemá prefix %q: %v", errBootGuardPrefix, msg)
	}
	if !errors.Is(guardErr, errFakeVersion) {
		t.Errorf("chyba nezachováva errors.Is reťaz: %v", guardErr)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
