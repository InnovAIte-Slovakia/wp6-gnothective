// S-M3 (review finding, AK-3): onClosedMaterialize bez reportového riadku
// nesmie ostať tichý INFO log — investigácia sa reklasifikuje na failed so
// stall_reason=report_missing a zapíše sa inv.state_transition event
// (rovnaká row→event dvojica ako Manager.applyTransition). Happy path
// (report existuje) ostáva closed bez stall_reason (regresná poistka).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// ct9InvRepo — InvestigationRepository fake: Get vraca riadok, Update
// zaznamenáva volania (embed interface = nepotrebné metódy netreba písať).
type ct9InvRepo struct {
	store.InvestigationRepository

	inv     store.Investigation
	getErr  error
	updErr  error
	updates []store.Investigation
}

func (r *ct9InvRepo) Get(_ context.Context, _ pgtype.UUID) (store.Investigation, error) {
	if r.getErr != nil {
		return store.Investigation{}, r.getErr
	}
	return r.inv, nil
}

func (r *ct9InvRepo) Update(_ context.Context, inv store.Investigation) error {
	if r.updErr != nil {
		return r.updErr
	}
	r.updates = append(r.updates, inv)
	return nil
}

// ct9EventRepo — InvestigationEventRepository fake (LastSeq/Append).
type ct9EventRepo struct {
	store.InvestigationEventRepository

	lastSeq  int64
	lastErr  error
	appErr   error
	appended []store.InvestigationEvent
}

func (r *ct9EventRepo) LastSeq(_ context.Context, _ pgtype.UUID) (int64, error) {
	if r.lastErr != nil {
		return -1, r.lastErr
	}
	return r.lastSeq, nil
}

func (r *ct9EventRepo) Append(_ context.Context, ev store.InvestigationEvent) error {
	if r.appErr != nil {
		return r.appErr
	}
	r.appended = append(r.appended, ev)
	return nil
}

// ct9Hook — zostaví hook nad fake repomi a vráti buffer logov.
func ct9Hook(t *testing.T, ev store.EvidenceRepository, inv store.InvestigationRepository,
	events store.InvestigationEventRepository, logs *bytes.Buffer) func(context.Context, string) {
	t.Helper()
	return onClosedMaterialize(store.Repos{
		Evidence:       ev,
		Investigations: inv,
		InvEvents:      events,
	}, invLogger{log: slog.New(slog.NewJSONHandler(logs, nil))})
}

// TestOnClosedReportMissingMarksFailed — AK-3: chýbajúci report riadok →
// failed + report_missing + state_transition event (from closed, to failed,
// attempt z riadku, reason report_missing), viditeľný WARN log.
func TestOnClosedReportMissingMarksFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()
	invRepo := &ct9InvRepo{inv: store.Investigation{ID: invID, State: "closed", Attempt: 2}}
	evRepo := &ct9EventRepo{lastSeq: 6}
	logs := &bytes.Buffer{}

	ct9Hook(t, &ct5EvidenceRepo{matFound: false}, invRepo, evRepo, logs)(ctx, invID.String())

	if len(invRepo.updates) != 1 {
		t.Fatalf("Update volaní = %d, chcem 1 (failed zápis)", len(invRepo.updates))
	}
	got := invRepo.updates[0]
	if got.State != string(investigate.StateFailed) {
		t.Errorf("state = %q, chcem failed", got.State)
	}
	if !got.StallReason.Valid || got.StallReason.String != string(investigate.StallReasonReportMissing) {
		t.Errorf("stall_reason = %+v, chcem report_missing", got.StallReason)
	}

	if len(evRepo.appended) != 1 {
		t.Fatalf("eventov = %d, chcem 1 (inv.state_transition)", len(evRepo.appended))
	}
	ev := evRepo.appended[0]
	if ev.Seq != 7 {
		t.Errorf("seq = %d, chcem 7 (LastSeq+1)", ev.Seq)
	}
	if ev.InvestigationID != invID {
		t.Errorf("event investigation_id = %v, chcem %v", ev.InvestigationID, invID)
	}
	if ev.Type != investigate.EventTypeStateTransition {
		t.Errorf("typ = %q, chcem %q", ev.Type, investigate.EventTypeStateTransition)
	}
	var payload investigate.TransitionPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		t.Fatalf("payload nie je TransitionPayload: %v (%s)", err, ev.Payload)
	}
	if payload.From != investigate.StateClosed || payload.To != investigate.StateFailed ||
		payload.Attempt != 2 || payload.Reason != string(investigate.StallReasonReportMissing) {
		t.Errorf("payload = %+v, chcem closed→failed attempt=2 reason=report_missing", payload)
	}

	out := logs.String()
	if !strings.Contains(out, "WARN") || !strings.Contains(out, "investigácia → failed") ||
		!strings.Contains(out, "report_missing") || !strings.Contains(out, "investigation_id") {
		t.Errorf("log = %s, chcem WARN s report_missing a investigation_id", out)
	}
}

// TestOnClosedReportFoundLeavesClosed — regresná poistka: keď report riadok
// existuje, hook nemení stav, nezapisuje event a nič neloguje.
func TestOnClosedReportFoundLeavesClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()
	invRepo := &ct9InvRepo{inv: store.Investigation{ID: invID, State: "closed", Attempt: 1}}
	evRepo := &ct9EventRepo{lastSeq: 3}
	logs := &bytes.Buffer{}

	ct9Hook(t, &ct5EvidenceRepo{matFound: true}, invRepo, evRepo, logs)(ctx, invID.String())

	if len(invRepo.updates) != 0 || len(evRepo.appended) != 0 {
		t.Fatalf("happy path nesmie meniť stav ani písať event (updates=%d, events=%d)",
			len(invRepo.updates), len(evRepo.appended))
	}
	if logs.Len() != 0 {
		t.Fatalf("happy path nesmie logovať: %s", logs)
	}
}

// TestOnClosedReportMissingErrorBranches — best-effort kontrakt: každá chyba
// je ERROR log, hook nespadne a nič ďalšie sa nezapíše.
func TestOnClosedReportMissingErrorBranches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name    string
		invRepo *ct9InvRepo
		evRepo  *ct9EventRepo
		want    string
	}{
		{
			name:    "get_zlyhal",
			invRepo: &ct9InvRepo{getErr: errors.New("db down")},
			evRepo:  &ct9EventRepo{lastSeq: 1},
			want:    "načítanie investigácie zlyhalo",
		},
		{
			name:    "update_zlyhal",
			invRepo: &ct9InvRepo{inv: store.Investigation{State: "closed"}, updErr: errors.New("db down")},
			evRepo:  &ct9EventRepo{lastSeq: 1},
			want:    "zápis failed zlyhal",
		},
		{
			name:    "lastseq_zlyhal",
			invRepo: &ct9InvRepo{inv: store.Investigation{State: "closed"}},
			evRepo:  &ct9EventRepo{lastErr: errors.New("db down")},
			want:    "posledná event seq zlyhala",
		},
		{
			name:    "append_zlyhal",
			invRepo: &ct9InvRepo{inv: store.Investigation{State: "closed"}},
			evRepo:  &ct9EventRepo{lastSeq: 1, appErr: errors.New("db down")},
			want:    "event prechodu sa nepodarilo zapísať",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			invID := store.NewID()
			tc.invRepo.inv.ID = invID
			if tc.invRepo.inv.Attempt == 0 {
				tc.invRepo.inv.Attempt = 1
			}
			logs := &bytes.Buffer{}
			ct9Hook(t, &ct5EvidenceRepo{matFound: false}, tc.invRepo, tc.evRepo, logs)(ctx, invID.String())
			if out := logs.String(); !strings.Contains(out, "ERROR") || !strings.Contains(out, tc.want) {
				t.Fatalf("log = %s, chcem ERROR s %q", out, tc.want)
			}
		})
	}
}

// TestOnClosedReportMissingNonClosedStateUntouched — idempotencia: riadok,
// ktorý už nie je closed (napr. opakovaný hook), sa neprepisuje.
func TestOnClosedReportMissingNonClosedStateUntouched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	invID := store.NewID()
	invRepo := &ct9InvRepo{inv: store.Investigation{ID: invID, State: "failed", Attempt: 1}}
	evRepo := &ct9EventRepo{lastSeq: 9}
	logs := &bytes.Buffer{}

	ct9Hook(t, &ct5EvidenceRepo{matFound: false}, invRepo, evRepo, logs)(ctx, invID.String())

	if len(invRepo.updates) != 0 || len(evRepo.appended) != 0 {
		t.Fatalf("non-closed stav sa nesmie prepisovať (updates=%d, events=%d)",
			len(invRepo.updates), len(evRepo.appended))
	}
	if out := logs.String(); !strings.Contains(out, "stav nie je closed") {
		t.Errorf("log = %s, chcem WARN 'stav nie je closed'", out)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
