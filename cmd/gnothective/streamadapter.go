// SSE stream zdroj-adaptér (requirement S5, implementation_plan.md).
//
// Jediné miesto, kde store.InvestigationEventRepository stretne api.StreamEventSource
// seam (§4.5): api nepozná store, preto si seam deklaruje vlastný pohľad
// (StreamEventRecord: Seq/Type/Payload) a tento adaptér ho plní z pgx repository —
// rovnaký režim ako investigationReadAdapter (readapi.go) a InvestigationBridge
// (store/investigate_bridge.go). Žiadna business logika: čistý mapping riadok↔record
// + nevyhnutný limit-argument.
package main

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// streamEventListLimit — strop jednému replay ťahu (ListAfter číta celú históriu
// investigácie naraz, frozen spec: replay od afterSeq je jednorazový snapshot, nie
// prúdová paginácia). Rovnaký „dosť veľký" precedens ako store.maxBridgeList
// (investigate_bridge.go:23, ListByState/ListAfter core mosta): jedna investigácia
// má rádovo jednotky až stovky eventov, takže pevný vysoký strop (1 Mi položiek)
// pokryje celý životný cyklus bez toho, aby limit reálne orezával replay — ak by
// niekedy presiahol, chunking by bolo treba doplniť (dnes forward-compat ochrana,
// nie funkcia).
const streamEventListLimit int32 = 1 << 20

// compile-time kontrakt: adaptér plní práve api.StreamEventSource seam, nič viac.
var _ api.StreamEventSource = (*streamEventSourceAdapter)(nil)

// streamEventSourceAdapter — čítací seam StreamEventSource nad pgx
// InvestigationEventRepository. Handler ho používa iba na replay (ListAfter) a
// zistenie najnovšej pozície (LastSeq) — „declaring only what the handler uses"
// (§4.5). 404-kontrolu existencie investigácie rieši samostatný
// InvestigationReadProvider (už zavesený v readAPIOptions), takže adaptér
// investigáciu NEmusí Get-ovať (dvojitý seam by bol zbytočný I/O).
type streamEventSourceAdapter struct {
	ev store.InvestigationEventRepository
}

// newStreamEventSourceAdapter — zostaví adaptér nad repositoris eventov.
func newStreamEventSourceAdapter(repos store.Repos) streamEventSourceAdapter {
	return streamEventSourceAdapter{ev: repos.InvEvents}
}

// LastSeq — najvyššia seq investigácie (-1 = žiadne eventy), priamo z repository.
func (a streamEventSourceAdapter) LastSeq(ctx context.Context, investigationID string) (int64, error) {
	id, err := store.ParseUUID(investigationID)
	if err != nil {
		return 0, err
	}
	return a.ev.LastSeq(ctx, id)
}

// ListAfter — replay eventov so seq > afterSeq (ORDER BY seq), celé na jeden ťah
// (streamEventListLimit). store riadky sa mapujú na api.StreamEventRecord
// (Seq/Type/Payload) — žiadna transformácia typu ani payloadu (to robí až
// StreamEventMapper, S3); api berie payload ako surové bajty.
func (a streamEventSourceAdapter) ListAfter(ctx context.Context, investigationID string, afterSeq int64) ([]api.StreamEventRecord, error) {
	id, err := store.ParseUUID(investigationID)
	if err != nil {
		return nil, err
	}
	rows, err := a.ev.ListAfter(ctx, id, afterSeq, streamEventListLimit)
	if err != nil {
		return nil, err
	}
	out := make([]api.StreamEventRecord, 0, len(rows))
	for i := range rows {
		out = append(out, api.StreamEventRecord{
			Seq:     rows[i].Seq,
			Type:    rows[i].Type,
			Payload: rows[i].Payload,
		})
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
