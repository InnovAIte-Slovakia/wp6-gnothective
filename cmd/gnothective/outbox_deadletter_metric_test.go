package main

// gnothective_notification_dead_letter_total (D3, review finding, AK-3) —
// kontrakt metriky a producenta: inkrement PRÁVE RAZ za úspešný prechod
// riadku do terminálneho dead-letteru, žiadny inkrement pri chybe zápisu ani
// pri neplatnom identifikátore (inak by metrika klamala o počte nedoručených
// notifikácií). Meranie ide cez reálny OTel ManualReader, nie cez mock.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// deadLetterRepoStub — len jediná metóda, ktorú adaptér v tejto ceste volá;
// zvyšok rozhrania je nil (zavolanie inej metódy by panickovalo — test by
// odhalil nečakanú závislosť).
type deadLetterRepoStub struct {
	store.OutboxRepository
	calls int
	err   error
}

func (s *deadLetterRepoStub) MarkOutboxDeadLetter(_ context.Context, _ pgtype.UUID,
	_ int32, _ time.Time, _ string) error {
	s.calls++
	return s.err
}

// TestNotifyDeadLetterMetricName — meno je súčasťou kontraktu §2.8 (prefix
// gnothective_, counter _total), aby ho dashboard/alert hľadal presne.
func TestNotifyDeadLetterMetricName(t *testing.T) {
	if telemetry.MetricNotifyDeadLetterTotal != "gnothective_notification_dead_letter_total" {
		t.Fatalf("MetricNotifyDeadLetterTotal = %q, chcem gnothective_notification_dead_letter_total",
			telemetry.MetricNotifyDeadLetterTotal)
	}
}

// TestOutboxSinkMarkDeadLetterIncrementsMetric — úspešný prechod = presne +1;
// dva prechody = +2; chyba zápisu = bez prírastku (metrika meria skutočné
// dead-lettery, nie pokusy o ne); neplatné UUID = bez prírastku.
func TestOutboxSinkMarkDeadLetterIncrementsMetric(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	metrics, err := telemetry.NewMetrics(meter)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	repo := &deadLetterRepoStub{}
	adapter := outboxSinkAdapter{
		repo:              repo,
		deadLetterCounter: deadLetterCounter{counter: metrics.NotifyDeadLetterTotal},
	}
	ctx := context.Background()
	const validID = "00000000-0000-0000-0000-000000000001"

	if err := adapter.MarkDeadLetter(ctx, validID, 5, testNow(), "smtp: i/o timeout"); err != nil {
		t.Fatalf("MarkDeadLetter: %v", err)
	}
	if got := counterSum(t, reader, telemetry.MetricNotifyDeadLetterTotal); got != 1 {
		t.Fatalf("po jednom prechode counter = %d, chcem 1", got)
	}
	if err := adapter.MarkDeadLetter(ctx, validID, 5, testNow(), "smtp: i/o timeout"); err != nil {
		t.Fatalf("druhý MarkDeadLetter: %v", err)
	}
	if got := counterSum(t, reader, telemetry.MetricNotifyDeadLetterTotal); got != 2 {
		t.Fatalf("po dvoch prechodoch counter = %d, chcem 2", got)
	}
	if repo.calls != 2 {
		t.Fatalf("repo.MarkOutboxDeadLetter volaný %d×, chcem 2×", repo.calls)
	}

	// Chyba zápisu: prechod sa nestal → metrika sa nesmie pohnúť.
	repo.err = errors.New("db: write failed")
	if err := adapter.MarkDeadLetter(ctx, validID, 5, testNow(), "smtp: i/o timeout"); err == nil {
		t.Fatal("chyba repo sa musí propagovať")
	}
	if got := counterSum(t, reader, telemetry.MetricNotifyDeadLetterTotal); got != 2 {
		t.Fatalf("po chybe zápisu counter = %d, chcem 2 (žiadny falošný prírastok)", got)
	}

	// Neplatné UUID: žiadny zápis, žiadny prírastok.
	if err := adapter.MarkDeadLetter(ctx, "nie-uuid", 5, testNow(), "x"); err == nil {
		t.Fatal("neplatné UUID sa musí vrátiť ako chyba")
	}
	if got := counterSum(t, reader, telemetry.MetricNotifyDeadLetterTotal); got != 2 {
		t.Fatalf("po neplatnom UUID counter = %d, chcem 2", got)
	}
}

// TestOutboxSinkMarkDeadLetterNilCounter — nemontovaná telemetria (nil
// counter) je no-op meranie, nie pád (nil-seam parita, pattern).
func TestOutboxSinkMarkDeadLetterNilCounter(t *testing.T) {
	repo := &deadLetterRepoStub{}
	adapter := outboxSinkAdapter{repo: repo}
	if err := adapter.MarkDeadLetter(context.Background(),
		"00000000-0000-0000-0000-000000000002", 5, testNow(), "smtp: down"); err != nil {
		t.Fatalf("nil counter nesmie zlyhať: %v", err)
	}
	if repo.calls != 1 {
		t.Fatalf("repo volaný %d×, chcem 1× (zápis dead-letteru nesmie závisieť od metriky)", repo.calls)
	}
}

// testNow — kotva času testu (žiadny systémový čas v assertoch).
func testNow() time.Time { return time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC) }

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
