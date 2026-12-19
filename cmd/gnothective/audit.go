// audit.go — kompozičný koreň: store implementácia seamu api.AuditStore
// (S2, requirement §2.7.4/§4.4, F-607).
//
// api NESMIE importovať store a store nepozná api (§4.5) — stretávajú
// sa TU. Jediná práca adaptéra je preložiť store.AuditLog na api.AuditEntry
// (Create) a späť (ListRecent) a obaliť chybu o kontext. Politiku (pre-write,
// fail-closed, hash formát, RBAC) rozhoduje api vrstva; tu je len preklad.
//
// ID (UUIDv7, store.NewID) a ts (čas auditu) generuje adaptér: audit_log.id nemá
// DB default (migrácia 000015) a store.Create ich berie ako parameter, preto ich
// musí dodať volajúci — rovnaký režim ako flowAckStore (flowack.go:55).
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// Compile-time kontrola: adaptér plní seam (chýbajúca metóda = chyba kompilácie,
// nie prekvapenie v behu — rovnaká kultúra ako repo kontrol v store/repos.go).
var _ api.AuditStore = auditStore{}

// auditStore — api.AuditStore nad store.AuditRepository (E-14). Hodnotový
// adaptér bez stavu: celý stav drží tabuľa audit_log (append-only).
type auditStore struct {
	repo store.AuditRepository
}

// Create — pre-write audit záznamu mutácie (D2). api.AuditEntry → store.AuditLog
// preklad 1:1, žiadna interpretácia navyše; ID (UUIDv7) a ts (audit čas) dopĺňa
// adaptér, lebo schéma ich nemá ako DB default. Chyba repa sa obalí o kontext.
func (s auditStore) Create(ctx context.Context, entry api.AuditEntry) error {
	if err := s.repo.Create(ctx, store.AuditLog{
		ID:          store.NewID(),
		Ts:          time.Now(),
		Subject:     entry.Subject,
		Email:       entry.Email,
		Role:        entry.Role,
		Endpoint:    entry.Endpoint,
		PayloadHash: entry.PayloadHash,
		Mutation:    entry.Mutation,
	}); err != nil {
		return fmt.Errorf("cmd: audit create: %w", err)
	}
	return nil
}

// ListRecent — čítací pohľad pre GET /api/v1/admin/audit (requirement S3). store vracia
// E-14 riadky (ORDER BY ts DESC, id, LIMIT — research U3) a berie keyset kurzor
// (store.KeysetCursor, ts+id — tá istá dvojica ako anomalies). Preklad na
// api.AuditEntry: ID z pgtype.UUID na kanonický lowercase UUID text (id.String,
// store.ParseUUID roundtrip) a Ts priamo. after je api ReadCursor (z HMAC
// kurzora, decodeReadCursor); prázdny after.ID = prvá strana (nil kurzor).
func (s auditStore) ListRecent(ctx context.Context, limit int32, after *api.ReadCursor) ([]api.AuditEntry, error) {
	var cur *store.KeysetCursor
	if after != nil && after.ID != "" {
		id, err := store.ParseUUID(after.ID)
		if err != nil {
			return nil, fmt.Errorf("cmd: audit cursor id %q: %w", after.ID, err)
		}
		cur = &store.KeysetCursor{Ts: after.Ts, ID: id}
	}
	rows, err := s.repo.ListRecent(ctx, limit, cur)
	if err != nil {
		return nil, fmt.Errorf("cmd: audit list recent: %w", err)
	}
	out := make([]api.AuditEntry, len(rows))
	for i, r := range rows {
		out[i] = api.AuditEntry{
			ID:          r.ID.String(),
			Ts:          r.Ts,
			Subject:     r.Subject,
			Email:       r.Email,
			Role:        r.Role,
			Endpoint:    r.Endpoint,
			PayloadHash: r.PayloadHash,
			Mutation:    r.Mutation,
		}
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
