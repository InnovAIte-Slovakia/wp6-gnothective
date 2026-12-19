package store

import (
	"context"
	"errors"
	"fmt"
)

// serviceConfigCols — poradie stĺpcov pre select aj scan (jediný zdroj pravdy;
// žiadne "SELECT *"). Poradie = DDL 000026 (section, config, updated_by,
// updated_at).
const serviceConfigCols = "section, config, updated_by, updated_at"

// ErrConfigNotFound — service_config sekcia neexistuje (000026, requirement). Balí
// jednotný sentinel store.ErrNotFound (store.go:35), takže errors.Is(err,
// store.ErrNotFound) ostáva pravda pre všetkých konzumentov naprieč
// repository, a navyše nesie konkrétnu sekciu ako doménový dôvod. Rovnaký
// jazyk ako ErrNotFound, ale s extra kontextom (section) pre volajúceho —
// zrkadlí to, že not-found je v balíku JEDINÝ sentinel (store.go:33-35).
type ErrConfigNotFound struct {
	Section string
}

// Error — doménová hláška s konkrétnou sekciou.
func (e *ErrConfigNotFound) Error() string {
	return fmt.Sprintf("store: service_config section %q not found", e.Section)
}

// Is — *ErrConfigNotFound JE store.ErrNotFound (errors.Is kompatibilita so
// všetkými ostatnými repository); cieľom je vždy holý sentinel ErrNotFound.
func (e *ErrConfigNotFound) Is(target error) bool {
	return target == ErrNotFound
}

// ConfigRepository — service_config (000026, requirement, F-601 scope
// item 5 + D4): GET/PUT (upsert) perzistencie konfiguračných sekcií. Žiadne
// DELETE (spec PUT/GET only) — sekcie sú fixná enumerácia (CHECK constraint
// 000026), takže "zmazať sekciu" nedáva zmysel. Samostatné rozhranie, NIE
// súčasť inej repository: service_config je research-born config objekt mimo
// E-xx číslovania (precedens 000020/000022/000024).
type ConfigRepository interface {
	// Get — konfigurácia sekcie; nenájdené → *ErrConfigNotFound (errors.Is(err,
	// store.ErrNotFound) platí, volajúci môže testovať oboma spôsobmi).
	Get(ctx context.Context, section string) (ConfigSection, error)
	// Put — UPSERT (INSERT … ON CONFLICT (section) DO UPDATE): druhý zápis tú
	// istú sekciu PREPÍŠE (jeden riadok na sekciu, nie história — na to je
	// audit_log). Vráti uložený riadok (vrátane updated_at).
	Put(ctx context.Context, section string, cfg []byte, updatedBy string) (ConfigSection, error)
}

// PgxConfigRepository — ConfigRepository na pgx.
type PgxConfigRepository struct{ db DB }

// NewPgxConfigRepository — DB = pool alebo tx.
func NewPgxConfigRepository(db DB) *PgxConfigRepository {
	return &PgxConfigRepository{db: db}
}

// scanConfigSection — jeden riadok → model. wrapNoRows mapuje pgx.ErrNoRows na
// jednotný ErrNotFound (store.go:171); Get túto hodnotu ďalej prebalí na
// *ErrConfigNotFound (viac kontextu pre volajúceho).
func scanConfigSection(s rowScanner) (ConfigSection, error) {
	var r ConfigSection
	err := s.Scan(&r.Section, &r.Config, &r.UpdatedBy, &r.UpdatedAt)
	if err != nil {
		return r, wrapNoRows(err)
	}
	return r, nil
}

func (r *PgxConfigRepository) Get(ctx context.Context, section string) (ConfigSection, error) {
	q := selectPrefix + serviceConfigCols + " FROM service_config WHERE section = $1"
	cfg, err := scanConfigSection(r.db.QueryRow(ctx, q, section))
	if errors.Is(err, ErrNotFound) {
		return ConfigSection{}, &ErrConfigNotFound{Section: section}
	}
	if err != nil {
		return ConfigSection{}, err
	}
	return cfg, nil
}

// Put — INSERT … ON CONFLICT (section) DO UPDATE s RETURNING, takže vracia
// uložený riadok (updated_at = now() po zápise). `config` ide ako $2::jsonb;
// jsonbParam mení prázdne []byte na '{}' (NOT NULL stĺpec, helpers.go:23).
// Neznáma section hodnota padne na CHECK constrainte (000026) — volajúci
// (api/cmd) validuje enum skôr, DB constraint je posledná obrana.
func (r *PgxConfigRepository) Put(ctx context.Context, section string, cfg []byte, updatedBy string) (ConfigSection, error) {
	const q = `INSERT INTO service_config (section, config, updated_by)
			VALUES ($1, $2::jsonb, $3)
		ON CONFLICT (section) DO UPDATE SET
			config     = EXCLUDED.config,
			updated_by = EXCLUDED.updated_by,
			updated_at = now()
		RETURNING section, config, updated_by, updated_at`
	var out ConfigSection
	err := r.db.QueryRow(ctx, q, section, jsonbParam(cfg), updatedBy).
		Scan(&out.Section, &out.Config, &out.UpdatedBy, &out.UpdatedAt)
	if err != nil {
		return ConfigSection{}, fmt.Errorf("store: service_config put: %w", err)
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
