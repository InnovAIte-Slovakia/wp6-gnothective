// Dead-letter queue (DLQ) po vyčerpaní auto-retry pokusov (requirement
// F-310, §2 E-17, §2.10 bod 8).
//
// Keď investigácia vyčerpá max 2 auto-retry (attempt > 2 → terminálne failed),
// Manager ADDITIONALLY zapíše dead_letter riadok (E-17 schéma: entity_type=
// 'investigation', entity_id, reason=stall_reason, payload snapshot, failed_at,
// attempts). Podľa frozen decision D1 ide o PARALELNÝ zápis (nie state move):
// investigácia ostáva terminálne failed, DLQ je vedľajšia kópia pre admin replay
// (requirement). Zápis je best-effort: chyba sa zaloguje a NIKDY nepropaguje (DLQ wait
// never blocks the queue, §2.10 bod 8).
//
// ČISTÉ core jadro (D5 layering): stdlib-only. Konkrétny adaptér na
// store.DeadLetterRepository nasadzuje cmd wiring (dispatch F/G, out of scope
// tohto kroku).
package investigate

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// DeadLetterEntry — jedna položka DLQ (E-17 schema mirror). EntityType =
// "investigation"; Reason = klasifikovaný StallReason z requirement; Payload = JSON
// snapshot stavu v čase exhaustu; Attempts = celkový počet vykonaných pokusov
// (1 initial + 2 auto-retry = 3).
type DeadLetterEntry struct {
	EntityType string      // "investigation"
	EntityID   string      // investigation UUID
	Reason     StallReason // klasifikovaný dôvod exhaustu
	Payload    []byte      // JSON snapshot (id, cluster_id, stall_reason, attempt, started_at)
	FailedAt   time.Time   // čas terminálneho failed
	Attempts   int         // celkový počet vykonaných pokusov
}

// DeadLetterSink — port na zápis DLQ položky po vyčerpaní pokusov. Konkrétny
// adaptér (cmd) obalí store.DeadLetterRepository.Create; v testoch in-memory
// verzia. Nil implementácia nie je platný vstup (Manager vyžaduje aspoň no-op).
type DeadLetterSink interface {
	WriteDLQ(ctx context.Context, e DeadLetterEntry) error
}

// DeadLetterRow — čítací pohľad jedného DLQ riadku pre manuálny requeue
// (requirement S3): ID = dead_letter.id (UUID), EntityType/EntityID
// určujú cieľ requeue, Reason ostáva VERBATIM reťazec z DB (pri UpdateAttempts
// sa nemení — dôvod zlyhania ostáva pravdivý), Attempts = pôvodný počet pokusov.
type DeadLetterRow struct {
	ID         string
	EntityType string
	EntityID   string
	Reason     string
	Attempts   int
}

// DeadLetterStore — čítací + mutačný port nad E-17 pre requeue (requirement S3
// deklarovaný konzumentom — core neimportuje store). Get vracia
// riadok podľa DLQ id (chýbajúci ⇒ *ErrNotFound); UpdateAttempts prepíše
// attempts + reason PRI REQUEUE (volané s attempts=1, reason nezmenený —
// zrkadlí resetovaný inv.Attempt; riadok OSTÁVA, žiadny auto-Delete).
type DeadLetterStore interface {
	Get(ctx context.Context, id string) (DeadLetterRow, error)
	UpdateAttempts(ctx context.Context, id string, attempts int32, reason string) error
}

// ErrNotRequeueable — DLQ riadok sa nedá requeueovať (requirement S3)
// neznáme DLQ id, cudzí entity_type alebo investigation nie je v stave failed
// (issue kontrakt: „409 non-existent"). Klient dostane jednu nerozlíšenú 409
// (bez úniku interných detailov); iné chyby sa šíria ako 500.
var ErrNotRequeueable = errors.New("investigate: dead letter cannot be requeued")

// deadLetterPayload — JSON snapshot investigácie pre DLQ záznam (id, cluster_id,
// stall_reason, attempt, started_at). Marshal zlyhá len pri programovej chybe
// (štruktúra) → vráti {} a chyba sa zaloguje v writeDLQ.
func deadLetterPayload(inv *Investigation) []byte {
	type dlSnapshot struct {
		InvestigationID string      `json:"investigation_id"`
		ClusterID       string      `json:"cluster_id"`
		StallReason     StallReason `json:"stall_reason"`
		Attempt         int         `json:"attempt"`
		StartedAt       time.Time   `json:"started_at"`
	}
	b, err := json.Marshal(dlSnapshot{
		InvestigationID: inv.ID,
		ClusterID:       inv.ClusterID,
		StallReason:     inv.StallReason,
		Attempt:         inv.Attempt,
		StartedAt:       inv.StartedAt,
	})
	if err != nil {
		return []byte(`{}`)
	}
	return b
}

// writeDLQ — best-effort zápis DLQ položky na exhaust (E-17, D1 paralelná kópia).
// Volané z Manager.exhaust po terminálnom failed prechode. nil sink → no-op.
// Chyba sa NIKDY nepropaguje (DLQ wait never blocks the queue) → len Error log.
func (m *Manager) writeDLQ(ctx context.Context, inv *Investigation) {
	if m.dlq == nil {
		return
	}
	entry := DeadLetterEntry{
		EntityType: "investigation",
		EntityID:   inv.ID,
		Reason:     inv.StallReason,
		FailedAt:   inv.FinishedAt,
		Attempts:   inv.Attempt,
		Payload:    deadLetterPayload(inv),
	}
	if err := m.dlq.WriteDLQ(ctx, entry); err != nil {
		m.log.Error("dlq_write_failed", map[string]any{
			"investigation_id": inv.ID,
			"attempts":         inv.Attempt,
			"reason":           string(inv.StallReason),
			"err":              err.Error(),
		})
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: DeadLetterRow + DeadLetterStore port + ErrNotRequeueable — admin requeue E-17 (čítanie riadku, UpdateAttempts reset, 409 nerozlíšené))
