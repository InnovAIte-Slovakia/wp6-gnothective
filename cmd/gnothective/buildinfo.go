// schema_version adaptér (review finding D-1) — kompozičný koreň.
//
// api balík deklaruje úzky seam api.SchemaVersionProvider (api/buildinfo.go);
// tento adaptér ho plní zdrojom, ktorý boot guard (#199) už pozná:
// store.LatestMigration číta najvyššiu migráciu z EMBED FS, teda verziu, ktorú
// TÁTO binárka podporuje. Live verzia DB sa tu NEČÍTA — /healthz je kube
// liveness a nesmie závisieť od DB (F-803); zhodu s live DB vynucuje
// BootMigrateGuard pri štarte (fail-fast, incident 92e1d556).
package main

import (
	"strconv"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// schemaVersionAdapter — embed FS migrácií → schema_version v /healthz
// a /version (D-1). Bezzstavový: hodnota sa čítava pri každej sonde (embed FS
// je v pamäti, žiadny I/O na disk ani DB).
type schemaVersionAdapter struct{}

// SchemaVersion — najvyššia migrácia, ktorú binárka pozná, ako reťazec.
// Chyba čítania = "unknown": liveness sonda NIKDY nepadá pre build identitu
// (rovnaká disciplína ako healthStatusAdapter — chýbajúci zdroj sa reportuje
// ako neznámy stav, nie ako zlyhanie procesu).
func (schemaVersionAdapter) SchemaVersion() string {
	latest, err := store.LatestMigration()
	if err != nil {
		return domain.UnknownBuildValue
	}
	return strconv.FormatUint(uint64(latest), 10)
}

// compile-time dôkaz: adaptér splňuje api seam (api nesmie importovať store,
// cmd smie — most je overený tu, rovnaká kultúra ako healthStatusAdapter).
var _ api.SchemaVersionProvider = schemaVersionAdapter{}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
