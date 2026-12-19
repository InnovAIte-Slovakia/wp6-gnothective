// repo_dispute_expiry.go — S-R3 TTL downgrade reportu (review finding S3).
//
// Jediný automatický downgrade PROVEN → UNRESOLVED v systéme: keď sporný
// review bod vyprší (7 dní, ReviewDisputeTTL), verdikt sa NESMIE ticho stratiť
// ani ticho ostať PROVEN — report dostane UNRESOLVED + deterministický reason
// segment s "dispute_expired" (EU AI Act Art. 14 stopa: prečo sa downgradovalo).
//
// Metóda je na PgxReportRepository, ale NIE je súčasťou ReportRepository
// rozhrania (D1 precedent review_queue): volá ju výhradne TTL sweep, bežní
// čitatelia reportov downgrade nepotrebujú. Live spory rozhoduje človek;
// tento op sa smie volať len pre investigation_id z ExpireDue výsledku.
package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

// DisputeExpiredReasonSegment — deterministický segment verdict_reasonu
// (konvencia agentloop.appendVerdictReason: anglický segment, join "; ").
// Nenesie čas ani ID — opakovaný beh musí dať ten istý text (idempotencia).
const DisputeExpiredReasonSegment = "dispute_expired: review TTL expired without decision, PROVEN downgraded to UNRESOLVED (ER-29 S-R3)"

// disputeVerdictReasonMax — strop dĺžky verdict_reasonu (bounded, znaky).
// Existujúci prefix sa skracuje, aby sa nový segment nikdy neuťal (dôvod
// downgradu musí ostať čitateľný); starý text je audit Engine-u, nie verdikt.
const disputeVerdictReasonMax = 512

// DowngradeDisputeExpiredReport — report danej investigácie: root_cause_status
// → UNRESOLVED + verdict_reason append segmentu DisputeExpiredReasonSegment
// (+ root_cause.status v report.json, aby tabuľka a JSON nezostali v rozpore).
//
// Atomicita: jeden UPDATE = jedna implicitná tx (store DB seam nemá Begin,
// pozri store.DB); queue riadok expiruje ExpireDue VOLAJÚCEHO — same-tx cez
// dve tabuľky tu nie je možná bez nového seam-u, preto TTL sweep volá tento op
// per riadok (per-row statement tx, dokumentované v cmd/review_sweep.go).
//
// Idempotencia: WHERE root_cause_status <> 'UNRESOLVED' — druhý beh nezmení
// nič a vráti nil (USPECH, žiadna chyba); chýbajúci report = tiež nil (0 riadkov,
// sweep nemá čo downgradovať). Nikdy neaktualizuje iný report než zadaný
// investigation_id.
func (r *PgxReportRepository) DowngradeDisputeExpiredReport(ctx context.Context, investigationID pgtype.UUID) error {
	return r.DowngradeReportToUnresolved(ctx, investigationID, DisputeExpiredReasonSegment)
}

// DowngradeReportToUnresolved — zovšeobecnený downgrade PROVEN → UNRESOLVED
// s volaným reason segmentom (review finding S4): TTL sweep posiela
// DisputeExpiredReasonSegment (S3 cesta, byte-identical správanie), review
// downgrade akcia posiela segment s poznámkou reviewera. Rovnaký UPDATE, rovnaký
// bounded prefix a rovnaká idempotencia (WHERE root_cause_status <> 'UNRESOLVED')
// ako pôvodná metóda — segment je jediný rozdiel. Prázdny segment je chyba
// volajúceho (downgrade bez dôvodu by nebol audit stopa) → 500, nie tichý zápis.
func (r *PgxReportRepository) DowngradeReportToUnresolved(ctx context.Context,
	investigationID pgtype.UUID, segment string,
) error {
	if segment == "" {
		return fmt.Errorf("store: report downgrade: prázdny reason segment")
	}
	// Rezerva pre "; " — prefix sa skracuje tak, aby celok ostal <= strop.
	prefixCap := disputeVerdictReasonMax - len(segment) - len("; ")
	if prefixCap < 0 {
		prefixCap = 0
	}

	const q = `UPDATE report
		SET root_cause_status = 'UNRESOLVED',
		    "json" = jsonb_set(
		        jsonb_set(COALESCE("json", '{}'::jsonb), '{root_cause,status}', '"UNRESOLVED"'::jsonb),
		        '{verdict_reason}',
		        to_jsonb(
		            CASE
		                WHEN COALESCE("json"->>'verdict_reason', '') = '' THEN $2::text
		                ELSE left("json"->>'verdict_reason', $3) || '; ' || $2::text
		            END
		        )
		    )
		WHERE investigation_id = $1 AND root_cause_status <> 'UNRESOLVED'`
	if _, err := r.db.Exec(ctx, q, investigationID, segment, prefixCap); err != nil {
		return fmt.Errorf("store: report dispute downgrade: %w", err)
	}
	return nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
