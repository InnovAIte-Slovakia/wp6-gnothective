package citation

// Metrický seam pre absence-like text BEZ empty flagu (review finding, AK-4).
//
// citation je čistá core vrstva a nesmie importovať telemetry (vrstvenie
// §4.5) — cmd adaptér napojí rozhranie na kontraktový counter
// gnothective_absence_unflagged_total (rovnaká kultúra ako
// agentloop.ToolEmptyResultRecorder / so_envelope_recorder: pure one-way seam,
// žiadna spätná väzba do klasifikácie). nil seam = no-op: verdikty a repair sa
// nemenia, keď metrika nie je zainštalovaná.

import "context"

// AbsenceUnflaggedRecorder — zaznamená JEDNU detekciu kanonického absence
// textu bez príznaku empty=true (review finding, AK-4). Observácia vzniká na
// čítacej/klasifikačnej ceste (D12 eliminated_by gate), teda presne tam, kde
// obídenie kanonického write choke pointu (jsonbSafeEvidence) mení verdikt.
type AbsenceUnflaggedRecorder interface {
	// RecordAbsenceUnflagged — jedna observácia absence-like textu bez flagu.
	RecordAbsenceUnflagged(ctx context.Context)
}

// recordAbsenceUnflagged — nil-safe zápis observácie. Volá sa LEN keď
// klasifikácia odpovedala „absence bez flagu" (IsAbsenceLike; tvary s
// empty:true sú pre IsAbsenceLike vylúčené konštrukciou, takže counter nemeria
// kanonickú cestu). nil zoznam / nil prvok = no-op.
func recordAbsenceUnflagged(ctx context.Context, recs []AbsenceUnflaggedRecorder) {
	for _, rec := range recs {
		if rec == nil {
			continue
		}
		rec.RecordAbsenceUnflagged(ctx)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
