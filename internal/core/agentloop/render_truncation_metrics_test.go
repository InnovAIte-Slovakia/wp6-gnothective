// Testy metrického seamu orezaných renderov dôkazu do model kontextu
// (review finding S6, owner addendum merateľnosť). Pinujú tri veci
//
//  1. orezaný render (part-A príznak truncated=true) zapíše PRÁVE JEDNU
//     observáciu a surface sa odovzdá PRESNE tak, ako ho call-site poslal
//     (lead / subagent / refetch);
//  2. kompletný render (truncated=false) counter NEZVÝŠI — rovnaká sémantika
//     ako HasTruncationFlag pri P3 detekcii S4;
//  3. nil seam (Config bez recordera) = tichý no-op, žiadna panika.
//
// Fixtúry vyrába reálny emitent príznaku (textutil.RenderBoundedHeadFlag), nie
// ručne skladaný JSON — test tak drží kontrakt s jediným zdrojom pravdy tvaru
// príznaku.
package agentloop

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// fakeRenderTruncRecorder — capture surface hodnôt z recordEvidenceRenderTruncated.
type fakeRenderTruncRecorder struct{ surfaces []string }

func (f *fakeRenderTruncRecorder) RecordEvidenceRenderTruncated(_ context.Context, surface string) {
	f.surfaces = append(f.surfaces, surface)
}

// TestEvidenceRenderTruncationMetric — AK: tri surfaces × orezaný render = tri
// observácie s presnými hodnotami; kompletné rendery nepridajú nič; nil seam
// je no-op.
func TestEvidenceRenderTruncationMetric(t *testing.T) {
	flagged := textutil.RenderBoundedHeadFlag(strings.Repeat("line\n", 8)+"tail", 3)
	if !textutil.HasTruncationFlag([]byte(flagged)) {
		t.Fatalf("fixture: orezaný payload nemá part-A príznak (truncated=true)")
	}
	complete := textutil.RenderBoundedHeadFlag("line1\nline2", 3)
	if textutil.HasTruncationFlag([]byte(complete)) {
		t.Fatalf("fixture: kompletný payload nesie truncated=true")
	}

	rec := &fakeRenderTruncRecorder{}
	loop := NewAgentLoop(Config{EvidenceRenderTruncatedRecorder: rec})

	wantSurfaces := []string{
		EvidenceRenderSurfaceLead,
		EvidenceRenderSurfaceSubagent,
		EvidenceRenderSurfaceRefetch,
	}
	for _, surface := range wantSurfaces {
		loop.recordEvidenceRenderTruncated(context.Background(), surface, flagged)
	}
	if len(rec.surfaces) != len(wantSurfaces) {
		t.Fatalf("observácie = %v, čakám %v (jeden záznam na orezaný render)", rec.surfaces, wantSurfaces)
	}
	for i, want := range wantSurfaces {
		if rec.surfaces[i] != want {
			t.Fatalf("surface[%d] = %q, čakám %q (surface sa musí odovzdať bez zmeny)", i, rec.surfaces[i], want)
		}
	}

	// Kompletný render nezvyšuje counter (žiadna ďalšia observácia).
	for _, surface := range wantSurfaces {
		loop.recordEvidenceRenderTruncated(context.Background(), surface, complete)
	}
	if len(rec.surfaces) != len(wantSurfaces) {
		t.Fatalf("kompletný render pridal observácie: %v", rec.surfaces)
	}

	// nil seam = tichý no-op (behavior-preserving wiring bez metriky).
	nilSeam := NewAgentLoop(Config{})
	nilSeam.recordEvidenceRenderTruncated(context.Background(), EvidenceRenderSurfaceLead, flagged)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
