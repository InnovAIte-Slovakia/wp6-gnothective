// review finding, S-M2 (AK-2): saveReport error path musí POPRI WARN logu
// odovzdať signál do ReportSaveFailureRecorder seamu (cmd adaptér z neho robí
// metriku + healthz dep + audit). Incident 92e1d556: WARN sám nestačil —
// report sa stratil ticho a /healthz hlásil ok.
package agentloop

import (
	"context"
	"errors"
	"testing"
)

// failingSink — ReportSink, ktorý vždy zlyhá (simulácia SQLSTATE chyby Save).
type failingSink struct{ err error }

func (f failingSink) Save(context.Context, string, FinalReport) error { return f.err }

// recordingSaveFailureRecorder — zachytá každý signál z core seamu.
type recordingSaveFailureRecorder struct{ errs []error }

func (r *recordingSaveFailureRecorder) OnReportSaveFailure(_ context.Context, err error) {
	r.errs = append(r.errs, err)
}

// TestSaveReportEmitsFailureSignal — zlyhanie Save → presne jeden signál
// s PÔVODNOU chybou (adapter z nej odvodí bounded reason; core ju nesmie
// prebaliť ani zahodiť).
func TestSaveReportEmitsFailureSignal(t *testing.T) {
	t.Parallel()
	want := errors.New("store: report insert: SQLSTATE 42703")
	rec := &recordingSaveFailureRecorder{}
	loop := NewAgentLoop(Config{
		ReportSink:                failingSink{err: want},
		Logger:                    nopLogger{},
		ReportSaveFailureRecorder: rec,
	})

	loop.saveReport(context.Background(), "inv-1", FinalReport{})

	if len(rec.errs) != 1 {
		t.Fatalf("signálov = %d, chcem 1 (Save zlyhal raz)", len(rec.errs))
	}
	if !errors.Is(rec.errs[0], want) {
		t.Fatalf("signál nesie %v, chcem pôvodnú chybu %v (bez prebalenia)", rec.errs[0], want)
	}
}

// TestSaveReportNilRecorderKeepsLegacyBehavior — nil recorder = dnešné
// správanie (len WARN): Save zlyhá, nič nepanikuje, žiadny signál.
func TestSaveReportNilRecorderKeepsLegacyBehavior(t *testing.T) {
	t.Parallel()
	loop := NewAgentLoop(Config{
		ReportSink: failingSink{err: errors.New("boom")},
		Logger:     nopLogger{},
	})
	loop.saveReport(context.Background(), "inv-1", FinalReport{}) // nesmie panicnúť
}

// TestSaveReportSuccessDoesNotSignal — úspešný Save signál NEVYTVÁRA
// (metrika/healthz dep by inak hlásili falošné zlyhanie).
func TestSaveReportSuccessDoesNotSignal(t *testing.T) {
	t.Parallel()
	rec := &recordingSaveFailureRecorder{}
	loop := NewAgentLoop(Config{
		ReportSink:                &fakeSink{},
		Logger:                    nopLogger{},
		ReportSaveFailureRecorder: rec,
	})
	loop.saveReport(context.Background(), "inv-1", FinalReport{})
	if len(rec.errs) != 0 {
		t.Fatalf("signálov = %d, chcem 0 pri úspešnom Save", len(rec.errs))
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
