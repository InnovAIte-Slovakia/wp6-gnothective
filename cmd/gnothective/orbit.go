// Orbit sync adaptér (requirement) — kompozičný koreň.
//
// Vrstvenie §4.5: core/ingest nepozná store, store nepozná core.
// RunOrbitSync volá seam ingest.EnvSnapshotStore; implementáciou je tento
// tenký adaptér na store.OrbitEnvRepository (rovnaké pravidlo kompozície
// ako lifecycle S2: "rozhodnutie pracuje nad vlastným typom, perzistenciu
// mapuje volajúci"). Field mapping je 1:1 — adaptér zámerne neobsahuje
// žiadnu logiku (jediny kontrolný bod mappingu je kompilácia).
package main

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// orbitEnvStore — ingest.EnvSnapshotStore nad store.Repos.OrbitEnv.
type orbitEnvStore struct{ repos store.Repos }

func (s orbitEnvStore) UpsertEnvSnapshot(ctx context.Context, snap ingest.EnvSnapshot) error {
	// Prázdny reťazec z API = "žiadny nedávny nález" → NULL (NULL-able
	// stĺpec 000020), nie empty string: agregácie majú NULL ako "neznáme".
	sev := store.NullText()
	if snap.MaxSeverityRecent != "" {
		sev = store.Text(snap.MaxSeverityRecent)
	}
	return s.repos.OrbitEnv.UpsertEnvSnapshot(ctx, store.OrbitEnvSnapshot{
		Source:            snap.Source,
		State:             snap.State,
		Trend:             snap.Trend,
		LastFinding:       snap.LastFinding,
		MaxSeverityRecent: sev,
		SyncedAt:          snap.SyncedAt,
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
