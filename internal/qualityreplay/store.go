package qualityreplay

import (
	"context"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
)

// corpusEvidenceStore — citation.EvidenceStore nad korpusovými evidence
// riadkami. Produkčný adaptér (cmd evidenceStoreView) stavia Material tou
// istou cestou (citation.BuildMaterial s default head stropom), takže M1a sa
// meria v PRODUKČNEJ geometrii, nie v zjednodušenom "celý raw" režime.
type corpusEvidenceStore struct {
	index map[string]corpusEvidence
}

var _ citation.EvidenceStore = corpusEvidenceStore{}

// EvidenceStore — port pre citation.Gate nad týmto korpusom.
func (c *Corpus) EvidenceStore() citation.EvidenceStore {
	return corpusEvidenceStore{index: c.evidenceIndex}
}

// Get — (Material, true, nil) pre známe id; (Material{}, false, nil) pre
// neznáme id (Gate to vyhodnotí ako deterministický existence-FAIL
// ReasonEvidenceNotFound, rovnako ako produkčný adaptér pri ne-UUID id).
// Store je čisto in-memory — žiadna chyba IO, ctx sa nevyhodnocuje.
func (s corpusEvidenceStore) Get(_ context.Context, evidenceID string) (citation.Material, bool, error) {
	ev, ok := s.index[evidenceID]
	if !ok {
		return citation.Material{}, false, nil
	}
	return citation.BuildMaterial(ev.raw, ev.tool, ev.query, citation.DefaultLineTruncate), true, nil
}

// GetGroundingRaw — review finding: plné korpusové raw (to, z čoho Get
// postavil BuildMaterial view). storageTruncated = DS-08 obálka
// (citation.StoredRawTruncated) — v korpuse sa môže vyskytnúť presne tak ako
// v produkcii, takže replay meria AJ unverified vetvu. Neznáme id →
// found=false (rovnaká deterministická existencia ako Get).
func (s corpusEvidenceStore) GetGroundingRaw(_ context.Context, evidenceID string) ([]byte, bool, bool, error) {
	ev, ok := s.index[evidenceID]
	if !ok {
		return nil, false, false, nil
	}
	raw := []byte(ev.raw)
	return raw, citation.StoredRawTruncated(raw), true, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
