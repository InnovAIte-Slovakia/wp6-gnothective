// Config adaptéry (requirement frozen-spec S5, F-601 scope item 5
// §4.5 — vrstva 2, rola editor+). JEDINÉ miesto, kde api stretne
// store.ConfigRepository (000026): tento súbor mapuje store section string na
// api.ConfigSection a plní api.ConfigControl seam deklarovaný konzumentom
// (rovnaký režim ako readapi.go read adaptéry a muteRuleControl — jediný
// kontrolný bod je kompilácia + mapovanie doménových chýb na api-lokálnu
// ConfigError, žiadna rozhodovacia logika).
package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// compile-time kontrakt: adaptér plní práve api.ConfigControl seam.
var _ api.ConfigControl = configControlAdapter{}

// configControlAdapter — api.ConfigControl nad store.ConfigRepository (000026
// Get/Put). Get/Put sú UPSERT overlay dokumentov sekcie; adaptér prepája
// api.ConfigSection (reťazec) na store section string a mapuje store chyby
// (ErrConfigNotFound → 200 s {}, iná perzistenčná chyba → 500). Rozhodovaciu
// logiku (tvar tela, veľkosť, whitelist sekcie) rieši handler (config.go), nie
// adaptér — rovnaký deliaci bod ako muteRuleControl.
type configControlAdapter struct {
	repo store.ConfigRepository
}

// Get — prečítaj overlay dokument sekcie. Chýbajúci riadok NIE je chyba:
// store.ErrConfigNotFound (wrap ErrNotFound) → nil doc, ktorú handler zobrazí
// ako 200 s {} (v1 GET never 404s, config nie je zdrojový route). Iná chyba →
// internal (500, detail skrytý, fail-closed — rovnaký dôvod ako configErrorAs).
func (a configControlAdapter) Get(ctx context.Context, section api.ConfigSection) (json.RawMessage, api.ConfigMeta, error) {
	r, err := a.repo.Get(ctx, string(section))
	if err != nil {
		// store.Get balí not-found do *ErrConfigNotFound, ktorej Is cielí na
		// jednotný sentinel ErrNotFound (repo_config.go:25-33) — testujeme
		// sentinelom, nie typom (ErrConfigNotFound JE typ, nie hodnota).
		if errors.Is(err, store.ErrNotFound) {
			return nil, api.ConfigMeta{}, nil // handler → 200 {} (configDocOrEmpty)
		}
		return nil, api.ConfigMeta{}, api.NewConfigInternal()
	}
	return json.RawMessage(r.Config), api.ConfigMeta{
		UpdatedBy: r.UpdatedBy,
		UpdatedAt: r.UpdatedAt,
	}, nil
}

// Put — prepíš overlay dokument sekcie (UPSERT, auto-create). store.Put vracia
// uložený dokument + metu; akákoľvek perzistenčná chyba → internal (500).
// Validáciu tela (neprázdny objekt, ≤4 KiB) a whitelist sekcie rieši handler,
// nie adaptér (rovnaký deliaci bod ako config PUT handler + configSectionParam).
func (a configControlAdapter) Put(ctx context.Context, section api.ConfigSection, doc json.RawMessage, updatedBy string) (json.RawMessage, api.ConfigMeta, error) {
	r, err := a.repo.Put(ctx, string(section), []byte(doc), updatedBy)
	if err != nil {
		return nil, api.ConfigMeta{}, api.NewConfigInternal()
	}
	return json.RawMessage(r.Config), api.ConfigMeta{
		UpdatedBy: r.UpdatedBy,
		UpdatedAt: r.UpdatedAt,
	}, nil
}

// configOptions — montáž ConfigControl seamu pre api.Server (requirement S5).
// store.Config je vždy prítomný (NewRepos, repos.go) a config sekciu garantuje
// migrácia 000026, preto sa seam nasadzuje bezpodmienečne (rovnaký režim ako
// muteRuleOptions, nie ako readAPIOptions s typovým assertom).
func configOptions(repos store.Repos) []api.ServerOption {
	return []api.ServerOption{
		api.WithConfigControl(configControlAdapter{repo: repos.Config}),
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
