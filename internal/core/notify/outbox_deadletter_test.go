package notify

// Dead-letter po strope pokusov (D1, review finding) — unit testy čistej
// core vetvy: dočasná chyba, ktorá neprestane, NESMIE ostať pending
// donekonečna. Sedem scénarov:
//   - pokusy pod stropom → retry plán (správanie D4 ostáva),
//   - pokus na strope → MarkDeadLetter (terminálny stav + diagnostika),
//   - nil transport (SMTP nezapojený) sa POČÍTA ako zlyhaný pokus,
//   - trvalá chyba NIKDY nekončí v dead-letteri (má vlastný `failed`),
//   - chyba zápisu dead-letteru sa propaguje (fail-loud, žiadna tichá strata),
//   - strop <= 0 padá na default a default je 5 (issue „napr. 5").

import (
	"context"
	"errors"
	"testing"
	"time"
)

// deadLetterDeps — deps jedného čerpania s explicitným stropom pokusov.
func deadLetterDeps(sink OutboxSink, delivery DeliverySeam, now time.Time, maxAttempts int32) OutboxDeps {
	return OutboxDeps{Sink: sink, Delivery: delivery, Now: now, MaxAttempts: maxAttempts}
}

// TestOutboxMaxAttemptsDefault — default stropu je 5 („napr. 5")
// a deps.maxAttempts() ho použije pri nezadanom/neplatnom vstupe.
func TestOutboxMaxAttemptsDefault(t *testing.T) {
	if OutboxMaxAttemptsDefault != 5 {
		t.Fatalf("OutboxMaxAttemptsDefault = %d, chcem 5 (issue #220)", OutboxMaxAttemptsDefault)
	}
	for _, got := range []int32{
		OutboxDeps{}.maxAttempts(),
		OutboxDeps{MaxAttempts: -1}.maxAttempts(),
	} {
		if got != OutboxMaxAttemptsDefault {
			t.Fatalf("maxAttempts() = %d pri nezadanom/neplatnom vstupe, chcem %d",
				got, OutboxMaxAttemptsDefault)
		}
	}
	if got := (OutboxDeps{MaxAttempts: 7}).maxAttempts(); got != 7 {
		t.Fatalf("maxAttempts() = %d, chcem 7 (explicitný strop)", got)
	}
}

// TestDrainOnceBelowCapSchedulesRetry — pod stropom sa správa NEMENÍ: dočasná
// chyba naplánuje ďalší pokus (RecordAttempt) a riadok ostáva pending.
func TestDrainOnceBelowCapSchedulesRetry(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	delivery := &fakeDelivery{err: errors.New("smtp: i/o timeout")}
	delivery.queue = &sink.deliverCalls

	res, err := DrainOnce(context.Background(), deadLetterDeps(sink, delivery, now, 5))
	if err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if res.Failed != 1 || res.DeadLettered != 0 {
		t.Fatalf("výsledok = %+v, chcem 1 failed / 0 dead-lettered", res)
	}
	row := sink.rowFor(t, "r1")
	if row.deadLettered {
		t.Fatal("riadok pod stropom nesmie ísť do dead-letteru")
	}
	if row.lastUpdate == nil || row.lastUpdate.Attempts != 1 {
		t.Fatalf("RecordAttempt nebol zavolaný s attempts=1 (lastUpdate=%+v)", row.lastUpdate)
	}
}

// TestDrainOnceDeadLetterAtAttemptCap — AK-1: po N neúspechoch je záznam
// v dead-letteri. N=3: dva pokusy plánujú retry, tretí prejde MarkDeadLetter
// s PRESNÝMI hodnotami (attempts = N, at = now, reason = chyba pokusu).
func TestDrainOnceDeadLetterAtAttemptCap(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	tempErr := newSmtpTemporary(421, "", "relay nedostupný")
	delivery := &fakeDelivery{err: tempErr}
	delivery.queue = &sink.deliverCalls

	for round := int32(1); round < 3; round++ {
		res, err := DrainOnce(context.Background(), deadLetterDeps(sink, delivery, now, 3))
		if err != nil {
			t.Fatalf("kolo %d: %v", round, err)
		}
		if res.Failed != 1 || res.DeadLettered != 0 {
			t.Fatalf("kolo %d: výsledok = %+v, chcem retry (1 failed / 0 dead-lettered)", round, res)
		}
	}
	// Tretí pokus = strop → dead-letter.
	res, err := DrainOnce(context.Background(), deadLetterDeps(sink, delivery, now, 3))
	if err != nil {
		t.Fatalf("strop: %v", err)
	}
	if res.Failed != 0 || res.DeadLettered != 1 || res.Delivered != 0 {
		t.Fatalf("strop: výsledok = %+v, chcem 0 failed / 1 dead-lettered", res)
	}
	row := sink.rowFor(t, "r1")
	if !row.deadLettered {
		t.Fatal("riadok po strope pokusov nie je v dead-letteri (AK-1)")
	}
	if row.deadLetterAttempts != 3 {
		t.Fatalf("dead-letter attempts = %d, chcem 3 (= strop)", row.deadLetterAttempts)
	}
	if !row.deadLetterAt.Equal(now) {
		t.Fatalf("dead_lettered_at = %v, chcem %v", row.deadLetterAt, now)
	}
	if row.deadLetterReason != tempErr.Error() {
		t.Fatalf("dead-letter reason = %q, chcem %q", row.deadLetterReason, tempErr.Error())
	}
	// Dead-letterovaný riadok už nie je due — fronta ho nečíta znova.
	res2, err := DrainOnce(context.Background(), deadLetterDeps(sink, delivery, now, 3))
	if err != nil {
		t.Fatalf("po dead-letteri: %v", err)
	}
	if res2.Taken != 0 {
		t.Fatalf("dead-letterovaný riadok sa čítal znova: %+v", res2)
	}
}

// TestDrainOnceNilTransportCountsAsFailedAttempt — nil transport (SMTP nie je
// namontovaný) JE zlyhaný pokus: attempts rastie a po strope riadok končí
// v dead-letteri s chybou ErrOutboxNoTransport. Presne to je kontrakt, ktorý
// mení (predtým tichý no-op a donekonečna pending).
func TestDrainOnceNilTransportCountsAsFailedAttempt(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}

	res, err := DrainOnce(context.Background(), deadLetterDeps(sink, nil, now, 2))
	if err != nil {
		t.Fatalf("prvý pokus bez transportu: %v", err)
	}
	if res.Failed != 1 || res.DeadLettered != 0 {
		t.Fatalf("prvý pokus = %+v, chcem 1 failed / 0 dead-lettered", res)
	}
	if got := sink.rowFor(t, "r1").lastUpdate; got == nil || got.Attempts != 1 {
		t.Fatalf("RecordAttempt nebol zavolaný (lastUpdate=%+v)", got)
	}
	if got := sink.rowFor(t, "r1").lastUpdate.LastError; got != ErrOutboxNoTransport.Error() {
		t.Fatalf("last_error = %q, chcem %q", got, ErrOutboxNoTransport.Error())
	}

	res, err = DrainOnce(context.Background(), deadLetterDeps(sink, nil, now, 2))
	if err != nil {
		t.Fatalf("druhý pokus bez transportu: %v", err)
	}
	if res.DeadLettered != 1 {
		t.Fatalf("druhý pokus = %+v, chcem 1 dead-lettered (AK-1)", res)
	}
	row := sink.rowFor(t, "r1")
	if !row.deadLettered {
		t.Fatal("riadok bez transportu nie je po strope v dead-letteri")
	}
	if row.deadLetterReason != ErrOutboxNoTransport.Error() {
		t.Fatalf("dead-letter reason = %q, chcem %q", row.deadLetterReason, ErrOutboxNoTransport.Error())
	}
}

// TestDrainOncePermanentErrorNeverDeadLetters — trvalá chyba má vlastný
// termín `failed` (D4) a do dead-letteru NIKDY neprejde, ani po mnohých
// pokusoch — dead-letter je určený pre dočasné chyby, ktoré neprestali.
func TestDrainOncePermanentErrorNeverDeadLetters(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{rows: []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)}}
	perm := newSmtpPermanent(550, "op@example.com", "mailbox unavailable")
	delivery := &fakeDelivery{err: perm}
	delivery.queue = &sink.deliverCalls

	res, err := DrainOnce(context.Background(), deadLetterDeps(sink, delivery, now, 1))
	if err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if res.Failed != 1 || res.DeadLettered != 0 {
		t.Fatalf("výsledok = %+v, chcem 1 failed / 0 dead-lettered", res)
	}
	row := sink.rowFor(t, "r1")
	if !row.failed || row.deadLettered {
		t.Fatalf("trvalá chyba: failed=%v deadLettered=%v, chcem failed=true/deadLettered=false",
			row.failed, row.deadLettered)
	}
}

// TestDrainOnceDeadLetterWriteErrorPropagates — chyba zápisu dead-letteru sa
// vracia volajúcemu (fail-loud, rovnaká kultúra ako pri RecordAttempt/
// MarkFailed): riadok ostáva pending v DB a ďalšie čerpanie ho skúsi znova —
// žiadna tichá strata, žiadny predstieraný terminálny stav.
func TestDrainOnceDeadLetterWriteErrorPropagates(t *testing.T) {
	now := outboxNow()
	sink := &fakeSink{
		rows:              []*fakeSinkRow{outboxRow("r1", Tier1, 0, 0)},
		markDeadLetterErr: errors.New("write failed"),
	}
	delivery := &fakeDelivery{err: errors.New("smtp: i/o timeout")}
	delivery.queue = &sink.deliverCalls

	res, err := DrainOnce(context.Background(), deadLetterDeps(sink, delivery, now, 1))
	if err == nil {
		t.Fatal("chyba MarkDeadLetter sa musí propagovať (fail-loud)")
	}
	if res.DeadLettered != 0 {
		t.Fatalf("neúspešný zápis sa nesmie počítať ako dead-letter: %+v", res)
	}
	if sink.rowFor(t, "r1").deadLettered {
		t.Fatal("riadok nesmie byť dead-letterovaný, keď zápis zlyhal")
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D1: unit testy čistej core vetvy dead-letteru)
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
