// deadletters.go — kompozičný koreň pre E-17 DLQ (requirement
// §14 GAP-7). Jediné miesto, kde sa api seam-y (DeadLetterReader z S1
// DeadLetterRequeuer z S2/S3 — konzument) stretnú so store repository + core
// investigate.Manager; vrstvenie §4.5: api nepozná store ani core
// core nepozná store — mapovanie row↔DTO a row↔core robí tento súbor.
//
// Disciplína: wiring-only (rovnaký režim ako actions.go/investigate_adapters.go).
// Requeue je manuálne rozhodnutie operátora (NIE agent tool
// žiadna auto-requeue slučka, žiadny auto-Delete) — core logiku drží
// Manager.RequeueDeadLetter, tu je len preklad chýb do api slovnej zásoby.
package main

import (
	"context"
	"errors"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// deadLetterReaderAdapter — api.DeadLetterReader nad store.DeadLetterRepository
// (GET /api/v1/admin/dead-letters + /admin karta). Čisté mapovanie polí;
// chyba repo sa propaguje (handler ju mapuje na 500).
type deadLetterReaderAdapter struct{ repo store.DeadLetterRepository }

var _ api.DeadLetterReader = (*deadLetterReaderAdapter)(nil)

func (a *deadLetterReaderAdapter) ListRecent(ctx context.Context, limit int32) ([]api.DeadLetterEntry, error) {
	rows, err := a.repo.ListRecent(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]api.DeadLetterEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, api.DeadLetterEntry{
			ID:         r.ID.String(),
			EntityType: r.EntityType,
			EntityID:   r.EntityID,
			Reason:     r.Reason,
			Attempts:   r.Attempts,
			FailedAt:   r.FailedAt,
			Payload:    r.Payload,
		})
	}
	return out, nil
}

// deadLetterStoreAdapter — investigate.DeadLetterStore (core port) nad
// store.DeadLetterRepository: Get mapuje chýbajúci riadok na core
// *ErrNotFound (zrkadlo InvestigationBridge konvencie — Manager ho prekladá
// na ErrNotRequeueable); UpdateAttempts resetuje attempts po requeue.
type deadLetterStoreAdapter struct{ repo store.DeadLetterRepository }

var _ investigate.DeadLetterStore = (*deadLetterStoreAdapter)(nil)

func (a *deadLetterStoreAdapter) Get(ctx context.Context, id string) (investigate.DeadLetterRow, error) {
	gid, err := store.ParseUUID(id)
	if err != nil {
		return investigate.DeadLetterRow{}, err
	}
	row, err := a.repo.Get(ctx, gid)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return investigate.DeadLetterRow{}, &investigate.ErrNotFound{ID: id}
		}
		return investigate.DeadLetterRow{}, err
	}
	return investigate.DeadLetterRow{
		ID:         row.ID.String(),
		EntityType: row.EntityType,
		EntityID:   row.EntityID,
		Reason:     row.Reason,
		Attempts:   int(row.Attempts),
	}, nil
}

func (a *deadLetterStoreAdapter) UpdateAttempts(ctx context.Context, id string, attempts int32, reason string) error {
	gid, err := store.ParseUUID(id)
	if err != nil {
		return err
	}
	return a.repo.UpdateAttempts(ctx, gid, attempts, reason)
}

// deadLetterRequeuerAdapter — api.DeadLetterRequeuer nad investigate.Manager:
// mapovanie core ErrNotRequeueable → api.ErrDeadLetterNotRequeueable (409);
// iné chyby sa šíria (500). Requeue obchádza stavovú maticu per precedens
// resume() — core detail, kompozičný koreň ho len prekladá.
type deadLetterRequeuerAdapter struct{ mgr *investigate.Manager }

var _ api.DeadLetterRequeuer = (*deadLetterRequeuerAdapter)(nil)

func (a *deadLetterRequeuerAdapter) RequeueDeadLetter(ctx context.Context, id string) error {
	err := a.mgr.RequeueDeadLetter(ctx, id)
	if err == nil {
		return nil
	}
	if errors.Is(err, investigate.ErrNotRequeueable) {
		return api.ErrDeadLetterNotRequeueable
	}
	return err
}

// deadLetterOptions — montáž DLQ seam-ov pre API server (requirement): čítací reader
// VŽDY (repo je bezstavový nad pool; GET + /admin karta), mutačný requeuer LEN
// keď holder nesie bežiaceho Managera (worker vypnutý envom ⇒ route
// neregistrované ⇒ 404, seam-kultúra — rovnaký režim ako InvestigationActions,
// main.go). Nil holder (testy) ⇒ len reader.
func deadLetterOptions(repos store.Repos, inv *investigateHolder) []api.ServerOption {
	opts := []api.ServerOption{
		api.WithDeadLetterReader(&deadLetterReaderAdapter{repo: repos.DeadLetters}),
	}
	if inv == nil {
		return opts
	}
	if mgr := inv.manager(); mgr != nil {
		opts = append(opts, api.WithDeadLetterRequeuer(&deadLetterRequeuerAdapter{mgr: mgr}))
	}
	return opts
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
