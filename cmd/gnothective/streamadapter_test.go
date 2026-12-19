// SSE stream zdroj-adaptér wiring test (requirement S5). Fake-based ako
// investigate_adapters_wiring_test.go: žiadna DB, žiadny testcontainers —
// overujeme, že adaptér (a) plní api.StreamEventSource seam, (b) deleguje
// LastSeq/ListAfter na repository a (c) mapuje store riadky na api recordy
// (Seq/Type/Payload) bez transformácie payloadu. Neplatné UUID = chyba EŠTE pred
// repository (store.ParseUUID guard), teda repository sa vtedy nevolá.
package main

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ctStreamEvRepo — fake nad InvestigationEventRepository s riaditeľnými vetvami.
// Vložené rozhranie (store.InvestigationEventRepository) znamená, že neoverrides
// metódy vracajú defaultnú nil implementáciu — prepisujeme len LastSeq/ListAfter.
type ctStreamEvRepo struct {
	store.InvestigationEventRepository

	lastSeq    int64
	lastSeqErr error
	list       []store.InvestigationEvent
	listErr    error

	gotID     pgtype.UUID
	lastCalls int
	listCalls int
}

func (r *ctStreamEvRepo) LastSeq(_ context.Context, id pgtype.UUID) (int64, error) {
	r.gotID = id
	r.lastCalls++
	return r.lastSeq, r.lastSeqErr
}

func (r *ctStreamEvRepo) ListAfter(_ context.Context, id pgtype.UUID, afterSeq int64, limit int32) ([]store.InvestigationEvent, error) {
	r.gotID = id
	r.listCalls++
	if limit != streamEventListLimit {
		return nil, fmt.Errorf("ListAfter limit = %d, čakám streamEventListLimit=%d (replay celý na jeden ťah)", limit, streamEventListLimit)
	}
	return r.list, r.listErr
}

// TestStreamEventSourceAdapterLastSeq — LastSeq deleguje na repository (jedno
// volanie, správne UUID) a vracia jej hodnotu vrátane -1 (žiadne eventy).
func TestStreamEventSourceAdapterLastSeq(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := store.NewID()
	repo := &ctStreamEvRepo{lastSeq: 7}

	a := newStreamEventSourceAdapter(store.Repos{InvEvents: repo})
	got, err := a.LastSeq(ctx, id.String())
	if err != nil {
		t.Fatalf("LastSeq: %v", err)
	}
	if got != 7 {
		t.Errorf("LastSeq = %d, čakám 7", got)
	}
	if repo.lastCalls != 1 {
		t.Errorf("volaní LastSeq = %d, čakám 1", repo.lastCalls)
	}
	if repo.gotID != id {
		t.Errorf("LastSeq id = %v, čakám %v", repo.gotID, id)
	}

	// -1 = žiadne eventy (rovnaká konvencia ako store/investigate_bridge.LastSeq).
	repo.lastSeq = -1
	repo.lastCalls = 0
	got, err = a.LastSeq(ctx, id.String())
	if err != nil || got != -1 {
		t.Errorf("LastSeq prázdnej investigácie = %d/%v, čakám -1/nil", got, err)
	}
}

// TestStreamEventSourceAdapterListAfterMaps — ListAfter mapuje store riadky na
// api.StreamEventRecord (Seq/Type/Payload verbatim, žiadna transformácia) a
// posiela pevný replay-limit (streamEventListLimit). Prázdna história = prázdny
// slice (nie nil-chyba).
func TestStreamEventSourceAdapterListAfterMaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := store.NewID()
	payload := []byte(`{"phase":"agent"}`)
	repo := &ctStreamEvRepo{list: []store.InvestigationEvent{
		{Seq: 1, Type: "inv.state_transition", Payload: payload},
		{Seq: 2, Type: "inv.retry_scheduled", Payload: []byte(`{"reason":"x"}`)},
	}}

	a := newStreamEventSourceAdapter(store.Repos{InvEvents: repo})
	got, err := a.ListAfter(ctx, id.String(), -1)
	if err != nil {
		t.Fatalf("ListAfter: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("ListAfter vrátil %d recordov, čakám 2", len(got))
	}
	if got[0].Seq != 1 || got[0].Type != "inv.state_transition" {
		t.Errorf("record[0] = seq %d type %q, čakám 1/inv.state_transition", got[0].Seq, got[0].Type)
	}
	if !bytes.Equal(got[0].Payload, payload) {
		t.Errorf("record[0].Payload = %q, čakám %q (payload verbatim, transformácia je až mapper)", got[0].Payload, payload)
	}
	if got[1].Seq != 2 || got[1].Type != "inv.retry_scheduled" {
		t.Errorf("record[1] = seq %d type %q, čakám 2/inv.retry_scheduled", got[1].Seq, got[1].Type)
	}
	if repo.listCalls != 1 {
		t.Errorf("volaní ListAfter = %d, čakám 1", repo.listCalls)
	}

	// Chyba repository sa propaguje (nie tichý prázdny replay — inak by handler
	// commitol 200 nad zlyhaným zdrojom).
	repo.listErr = store.ErrNotFound
	if _, err := a.ListAfter(ctx, id.String(), 0); err == nil {
		t.Error("chyba ListAfter sa musí propagovať do volajúceho")
	}
}

// TestStreamEventSourceAdapterBadID — neplatné UUID = chyba EŠTE pred repository
// (store.ParseUUID guard): repository sa nevolá, výsledok je chyba.
func TestStreamEventSourceAdapterBadID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := &ctStreamEvRepo{lastSeq: 3}

	a := newStreamEventSourceAdapter(store.Repos{InvEvents: repo})
	if _, err := a.LastSeq(ctx, "nie-uuid"); err == nil {
		t.Error("LastSeq s neplatným ID musí byť chyba pred volaním repository")
	}
	if _, err := a.ListAfter(ctx, "nie-uuid", -1); err == nil {
		t.Error("ListAfter s neplatným ID musí byť chyba pred volaním repository")
	}
	if repo.lastCalls != 0 || repo.listCalls != 0 {
		t.Errorf("repository volané pri neplatnom ID (last=%d list=%d) — guard nefunguje", repo.lastCalls, repo.listCalls)
	}
}

// TestStreamAdapterPlníSeam — compile-time + runtime: adaptér je api.StreamEventSource
// (ten istý seam, na ktorý sa viaže server.go handler a WithStreamEventSource).
func TestStreamAdapterPlníSeam(t *testing.T) {
	t.Parallel()
	var _ api.StreamEventSource = newStreamEventSourceAdapter(store.Repos{InvEvents: &ctStreamEvRepo{}})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
