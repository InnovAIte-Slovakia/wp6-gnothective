// gui_deadletters.go — GUI DLQ sekcia na /admin (requirement S2
// §14 GAP-7): karta „Dead letters" (badge + tabuľka reason/entity_id/
// failed_at/attempts, payload ako title tooltip) + per-row Requeue akcia.
// Requeue je výhradne manuálne rozhodnutie operátora: žiadny auto-Delete,
// žiadna auto-requeue slučka, žiadny SMTP (NON-goals) — preto GUI
// akcia pre admina, NIE agent tool.
//
// Vrstvenie (§4.5): čítanie cez ten istý DeadLetterReader seam ako
// GET /api/v1/admin/dead-letters (S1); mutácia cez DeadLetterRequeuer seam
// (deklarovaný v deadletter.go, implementáciu nasadzuje kompozičný koreň).
// Reťaz mutujúcej GUI route: session → guiProtectAction (audit vnútri) →
// guiActionGuardLevel (LevelAdmin, D5) → handler; dual-mode toast per
// P3 S3 (htmx ⇒ 200 toast, ne-htmx ⇒ 303 / banner).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// guiDeadLetterRow — view riadok DLQ karty (guiAdminData.DeadLetters).
// PayloadTitle = surový JSON snapshot (E-17) ako text pre title tooltip;
// guiDeadLettersFrom ho prevedie raz na serveri (template nedostáva []byte —
// žiadny nový FuncMap záznam, [128] rozhodnutie drží text/template jednoduchý).
type guiDeadLetterRow struct {
	ID           string
	Reason       string
	EntityID     string
	Attempts     int32
	FailedAt     time.Time
	PayloadTitle string
}

// guiDeadLettersFrom — DeadLetterEntry → view riadky. Payload degradácia na
// „{}" zrkadlí toDeadLetterItem (poškodený payload nesmie zhodiť celú kartu).
func guiDeadLettersFrom(entries []DeadLetterEntry) []guiDeadLetterRow {
	rows := make([]guiDeadLetterRow, 0, len(entries))
	for _, e := range entries {
		title := string(e.Payload)
		if len(e.Payload) == 0 || !json.Valid(e.Payload) {
			title = "{}"
		}
		rows = append(rows, guiDeadLetterRow{
			ID:           e.ID,
			Reason:       e.Reason,
			EntityID:     e.EntityID,
			Attempts:     e.Attempts,
			FailedAt:     e.FailedAt,
			PayloadTitle: title,
		})
	}
	return rows
}

// guiAdminDeadLetterRows — DLQ dáta pre kartu /admin (requirement S2). nil seam ⇒
// (nil, false) → karta ukáže úprimný placeholder (nikdy 500 za chýbajúci
// zdroj, D2 precedens); chyba seamu ⇒ (nil, false) — dáta skutočne nie sú
// k dispozícii, placeholder je úprimnejší než prázdna tabuľka; úspech ⇒
// (riadky, true) — prázdny DLQ je pravdivý stav („No dead-lettered…"), nie
// chýbajúci zdroj. Limit = deadLettersDefaultLimit (20, zrkadlí API S1).
func (s *Server) guiAdminDeadLetterRows(ctx context.Context) ([]guiDeadLetterRow, bool) {
	if s.deadLetters == nil {
		return nil, false
	}
	entries, err := s.deadLetters.ListRecent(ctx, deadLettersDefaultLimit)
	if err != nil {
		return nil, false
	}
	return guiDeadLettersFrom(entries), true
}

// guiDeadLetterRequeueError — DeadLetterRequeuer chyba → (HTTP status, banner
// text) pre GUI (rovnaký text pre toast aj full-page vetvu, mirror
// guiReprocessError). ErrDeadLetterNotRequeueable ⇒ 409
// „409 non-existent": neznáme id alebo investigation nie je failed), inak ⇒ 500.
func guiDeadLetterRequeueError(err error) (int, string) {
	if errors.Is(err, ErrDeadLetterNotRequeueable) {
		return http.StatusConflict, "dead letter cannot be requeued — unknown id or investigation not failed"
	}
	return http.StatusInternalServerError, "dead letter could not be requeued"
}

// handleGUIDeadLetterRequeue — POST /admin/dead-letters/{id}/requeue (admin,
// requirement S2). Reťaz session→guiProtectAction→guiActionGuardLevel(LevelAdmin)
// id = kanonický UUID (pathCanonicalID ⇒ 400 mimo tvar). Deleguje
// s.deadLetterRequeuer.RequeueDeadLetter; DLQ riadok OSTÁVA.
// Úspech ⇒ dual-mode (#129 P3 S3): htmx ⇒ 200 success toast, ne-htmx ⇒ 303
// späť; zlyhanie ⇒ guiActionError (toast/full-page + zrkadlený status).
func (s *Server) handleGUIDeadLetterRequeue(w http.ResponseWriter, r *http.Request) {
	data, ok := guiActionGuardLevel(w, r, LevelAdmin)
	if !ok {
		return
	}
	id, canonOK := pathCanonicalID(w, r)
	if !canonOK {
		return // 400 už zapísané (nekanonický UUID)
	}
	if s.deadLetterRequeuer == nil {
		// Seam nenasadený: route by sa ani neregistrovala (routesGUIConfigAdmin
		// gating), ale defensively — úprimná absencia schopnosti, nie 500.
		s.guiActionError(w, r, "dead letter requeue unavailable", func() {
			s.guiRenderAdminActionFailure(w, r, data, http.StatusInternalServerError, "dead letter requeue unavailable")
		})
		return
	}
	if err := s.deadLetterRequeuer.RequeueDeadLetter(r.Context(), id); err != nil {
		status, msg := guiDeadLetterRequeueError(err)
		s.guiActionError(w, r, msg, func() {
			s.guiRenderAdminActionFailure(w, r, data, status, msg)
		})
		return
	}
	// Úspech → duálny režim (P3 S3): htmx → 200 success toast
	// ne-htmx → 303. Bez HX-Trigger: DLQ karta je statický render (žiadny
	// /partials refresh endpoint pre DLQ — G1 partial mimo rozsahu #176).
	if guiIsHTMXRequest(r) {
		s.guiViewRenderer.renderToast(w, guiToast{Type: "success", Message: "Dead letter requeued"})
		return
	}
	http.Redirect(w, r, guiAdminReturnPath(r), http.StatusSeeOther) // #nosec G710 -- guiAdminReturnPath→guiSanitizeReferer garantuje same-origin vždy; taint false positive (kultúra 97826f1)
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
