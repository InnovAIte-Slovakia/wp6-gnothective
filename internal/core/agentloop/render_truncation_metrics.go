package agentloop

// Meranie orezaných renderov dôkazu do model kontextu (review finding S6
// owner addendum merateľnosť). Tri miesta v loop.go posielajú modelovi bounded
// render uloženého dôkazu: lead tool result (dispatchToolCall → truncateLines),
// sub-agent tool result (dispatchSubAgentAction → truncateLines) a doRefetch
// key-line view (textutil.KeyLineAgentTextFlagged). Každé z nich nesie part-A
// JSON príznak orezania (review finding), takže orezanie je detegovateľné
// presne a bez duplicitnej geometrie — textutil.HasTruncationFlag je jediný
// zdroj pravdy pre tvar príznaku.
//
// Prečo seam a nie priamy telemetry import: agentloop (core) nesmie importovať
// telemetry (vrstvenie §4.5). Rovnaká one-way kultúra ako
// VerifierFeedTruncatedRecorder/VerifierVerdictRecorder — cmd adaptér mapuje
// surface na bounded label a inkrementuje counter. nil seam = no-op
// (behavior-preserving pre behy aj testy bez metriky).

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// EvidenceRenderSurface* — bounded hodnoty labelu surface pre
// gnothective_evidence_truncated_renders_total{surface}. Zrkadlo
// telemetry.EvidenceRenderSurface* (agentloop nesmie importovať telemetry;
// parita pin v cmd teste). Kardinalita je viazaná na túto trojicu, nikdy na
// investigation/evidence ID (§2.8).
const (
	// EvidenceRenderSurfaceLead — lead tool result render (truncateLines).
	EvidenceRenderSurfaceLead = "lead"
	// EvidenceRenderSurfaceSubagent — sub-agent tool result render (truncateLines).
	EvidenceRenderSurfaceSubagent = "subagent"
	// EvidenceRenderSurfaceRefetch — doRefetch key-line render.
	EvidenceRenderSurfaceRefetch = "refetch"
)

// EvidenceRenderTruncatedRecorder — jeden záznam o orezanom rendere dôkazu do
// model kontextu (review finding S6). surface ∈ {lead,subagent,refetch}
// (bounded). nil seam = no-op.
type EvidenceRenderTruncatedRecorder interface {
	RecordEvidenceRenderTruncated(ctx context.Context, surface string)
}

// recordEvidenceRenderTruncated — jedna metrická observácia orezu renderu.
// Volané RAZ za render, ktorý modelovi odovzdal orezaný view (príznak
// truncated=true); kompletný render sa NEPočíta (príznak nesie truncated=false,
// rovnaká sémantika ako HasTruncationFlag pri complete flag detekcii S4).
// Detekcia beží nad už bounded výstupom (≤ lineTrunc riadkov / key-line view),
// takže prefix check je konštantne lacný. nil seam = no-op.
func (l *AgentLoop) recordEvidenceRenderTruncated(ctx context.Context, surface, rendered string) {
	if l.renderTruncRec == nil {
		return
	}
	if !textutil.HasTruncationFlag([]byte(rendered)) {
		return
	}
	l.renderTruncRec.RecordEvidenceRenderTruncated(ctx, surface)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
