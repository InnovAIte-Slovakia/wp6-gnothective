// SO envelope metrický seam (requirement, AK-3b): nil-seam no-op +
// plumbing test. Beh bez metriky (nil recorder) nesmie panikovať ani meniť
// správanie slučky; s recorderom sa každé potlačenie obálky zaznamená práve
// raz (mirror fakeVerdictRecorder, requirement #53).
package agentloop

import (
	"context"
	"testing"
)

// fakeSOEnvelopeRecorder — capture RecordSOEnvelopeDisabled volaní (requirement
// metrický seam potlačenia response_format obálky).
type fakeSOEnvelopeRecorder struct{ calls int }

func (f *fakeSOEnvelopeRecorder) RecordSOEnvelopeDisabled(context.Context) { f.calls++ }

// TestRecordSOEnvelopeDisabledPlumbing — seam je prepojená z Config do loop
// (cfg → pole → helper) a volaná práve raz na jedno potlačenie obálky.
func TestRecordSOEnvelopeDisabledPlumbing(t *testing.T) {
	rec := &fakeSOEnvelopeRecorder{}
	loop := NewAgentLoop(Config{SOEnvelopeDisabledRecorder: rec})
	loop.recordSOEnvelopeDisabled(t.Context())
	if rec.calls != 1 {
		t.Fatalf("RecordSOEnvelopeDisabled volaní = %d, chcem práve 1", rec.calls)
	}
}

// TestRecordSOEnvelopeDisabledNilSeam — nil recorder = no-op (nil-seam
// kultúra): potlačenie obálky sa nepočíta, beh nesmie panikovať (rovnaká
// kultúra ako recordVerifierVerdict/recordTokenUsage).
func TestRecordSOEnvelopeDisabledNilSeam(t *testing.T) {
	loop := NewAgentLoop(Config{})
	loop.recordSOEnvelopeDisabled(context.Background())
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
