// Atomický admin requeue DLQ (requirement S3) nad REÁLNYM
// Postgresom: InvestigationBridge.RequeueFailed = guardovaný UPDATE
// failed→queued + state_transition event v jednej pgx tx (vzor Claim #108).
// Overuje sa to, čo vidí len DB: guard na state='failed' (0 riadkov = čistý
// konflikt bez chyby), attempt reset na 1, finished_at NULL, event s
// admin_requeue payloadom a sekvenčná celistvosť.
package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

func TestInvestigationBridgeRequeueFailed(t *testing.T) {
	db := requirePool(t)
	cluster := makeCluster(t, db)
	ctx := context.Background()
	created := seedQueuedInv(t, db, cluster) // queued (Trigger: Create + new→queued)

	br := store.NewInvestigationBridge(db)
	// preklop queued → failed (simulácia riadku po exhauste; bridge je čistý
	// mapping — stavové prechody nehrajú rolu, test je o vedľajšom efekte
	// admin requeue na perzistenciu)
	failed := cloneCoreInv(created)
	failed.State = investigate.StateFailed
	failed.Attempt = 3
	failed.FinishedAt = time.Now().UTC()
	if err := br.Update(ctx, failed); err != nil {
		t.Fatalf("seed failed riadok: %v", err)
	}
	eventsBefore := len(listEvents(t, db, cluster))

	changed, err := br.RequeueFailed(ctx, failed.ID, 1, "admin_requeue")
	if err != nil {
		t.Fatalf("RequeueFailed: %v", err)
	}
	if !changed {
		t.Fatalf("changed = false, chceme true (guard WHERE state='failed' musí zabrať)")
	}

	rows := probeInv(t, db, cluster)
	if len(rows) != 1 {
		t.Fatalf("investigácií = %d, chceme 1", len(rows))
	}
	row := rows[0]
	if row.State != "queued" || row.Attempt != 1 {
		t.Errorf("po requeue: state=%s attempt=%d, chceme queued/1 (attempt reset)", row.State, row.Attempt)
	}
	if row.FinishedAt.Valid {
		t.Errorf("finished_at = %v, chceme NULL (queued nie je terminálny)", row.FinishedAt)
	}

	events := listEvents(t, db, cluster)
	if len(events) != eventsBefore+1 {
		t.Fatalf("eventy = %d, chceme %d (+1 admin_requeue)", len(events), eventsBefore+1)
	}
	last := events[len(events)-1]
	if last.Type != "inv.state_transition" {
		t.Errorf("typ eventu = %q, chceme inv.state_transition", last.Type)
	}
	var tp investigate.TransitionPayload
	if err := json.Unmarshal(last.Payload, &tp); err != nil {
		t.Fatalf("payload neparsovateľný: %v (%s)", err, last.Payload)
	}
	if tp.From != investigate.StateFailed || tp.To != investigate.StateQueued || tp.Attempt != 1 || tp.Reason != "admin_requeue" {
		t.Errorf("payload = %+v, chceme failed→queued attempt=1 reason=admin_requeue", tp)
	}

	// druhý RequeueFailed: riadok už NIE je failed ⇒ changed=false, bez chyby
	changed2, err := br.RequeueFailed(ctx, failed.ID, 1, "admin_requeue")
	if err != nil {
		t.Fatalf("druhý RequeueFailed: %v", err)
	}
	if changed2 {
		t.Errorf("druhý requeue changed=true, chceme false (guard 0 riadkov)")
	}

	// neexistujúce id ⇒ changed=false, žiadna chyba (čistý konflikt)
	changed3, err := br.RequeueFailed(ctx, store.NewID().String(), 1, "admin_requeue")
	if err != nil || changed3 {
		t.Errorf("neexistujúce id: changed=%v err=%v, chceme false/nil", changed3, err)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
