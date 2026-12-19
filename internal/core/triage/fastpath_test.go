// requirement fast-path known-pattern matcher — pure match logic (core/triage, no store import).
// Validácia: subset anchor matching + fast-path activation gate (S-07: human_confirmed only,
// confidence >= 0.95, activated) + signature + anchor-subset confirmation.
package triage

import (
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

func anchors(pairs ...[2]string) []domain.Anchor {
	if len(pairs) == 0 {
		return nil
	}
	out := make([]domain.Anchor, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, domain.Anchor{Type: p[0], Value: p[1]})
	}
	return out
}

func TestSubsetAnchors(t *testing.T) {
	cases := []struct {
		name string
		sub  []domain.Anchor
		sup  []domain.Anchor
		want bool
	}{
		{"positive-single", anchors([2]string{"host", "a.example.com"}), anchors([2]string{"host", "a.example.com"}, [2]string{"svc", "litellm"}), true},
		{"positive-multi", anchors([2]string{"host", "a.example.com"}, [2]string{"err", "ECONNREFUSED"}), anchors([2]string{"err", "ECONNREFUSED"}, [2]string{"host", "a.example.com"}, [2]string{"svc", "litellm"}), true},
		{"positive-equal", anchors([2]string{"svc", "litellm"}), anchors([2]string{"svc", "litellm"}), true},
		{"empty-sub-nonempty-sup", nil, anchors([2]string{"host", "a.example.com"}), false},
		{"empty-sub-empty-sup", nil, nil, false},
		{"nonempty-sub-empty-sup", anchors([2]string{"host", "a.example.com"}), nil, false},
		{"negative-value-mismatch", anchors([2]string{"host", "b.example.com"}), anchors([2]string{"host", "a.example.com"}), false},
		{"negative-type-mismatch", anchors([2]string{"err", "ECONNREFUSED"}), anchors([2]string{"host", "a.example.com"}), false},
		{"negative-extra-in-sub", anchors([2]string{"host", "a.example.com"}, [2]string{"k8s", "x/y"}), anchors([2]string{"host", "a.example.com"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SubsetAnchors(tc.sub, tc.sup); got != tc.want {
				t.Errorf("SubsetAnchors(%v, %v) = %v, want %v", tc.sub, tc.sup, got, tc.want)
			}
		})
	}
}

func TestMatchKnownPattern(t *testing.T) {
	clusterAnchors := anchors(
		[2]string{"host", "insight.hq.example.com"},
		[2]string{"ip", "198.51.100.195:5004"},
		[2]string{"err", "ECONNREFUSED"},
		[2]string{"svc", "litellm"},
	)
	sigOK := []string{"fp-aaa1111"}
	sigMiss := []string{"fp-other"}

	base := func(sig string, conf float64, src string, act bool, an []domain.Anchor) PatternCandidate {
		return PatternCandidate{Signature: sig, Confidence: conf, Source: src, Activated: act, Anchors: an}
	}

	cases := []struct {
		name      string
		in        FastPathInput
		patterns  []PatternCandidate
		wantMatch bool
		wantSig   string
	}{
		{
			"happy-path-signature-only-empty-footprint",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 0.99, SourceHumanConfirmed, true, nil)},
			true, "fp-aaa1111",
		},
		{
			"confidence-boundary-exactly-0.95",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 0.95, SourceHumanConfirmed, true, nil)},
			true, "fp-aaa1111",
		},
		{
			"confidence-below-0.95-rejected",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 0.949, SourceHumanConfirmed, true, nil)},
			false, "",
		},
		{
			"llm-candidate-rejected-even-activated",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 1.0, "llm_candidate", true, nil)},
			false, "",
		},
		{
			"not-activated-rejected",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 1.0, SourceHumanConfirmed, false, nil)},
			false, "",
		},
		{
			"signature-miss-rejected",
			FastPathInput{CandidateSignatures: sigMiss, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 1.0, SourceHumanConfirmed, true, nil)},
			false, "",
		},
		{
			"anchor-footprint-not-subset-rejected",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 1.0, SourceHumanConfirmed, true, anchors([2]string{"host", "other.example.com"}))},
			false, "",
		},
		{
			"anchor-footprint-subset-accepted",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{base("fp-aaa1111", 0.97, SourceHumanConfirmed, true, anchors([2]string{"err", "ECONNREFUSED"}, [2]string{"svc", "litellm"}))},
			true, "fp-aaa1111",
		},
		{
			"multiple-patterns-highest-confidence-wins",
			FastPathInput{CandidateSignatures: []string{"fp-low", "fp-high", "fp-mid"}, ClusterAnchors: clusterAnchors},
			[]PatternCandidate{
				base("fp-low", 0.96, SourceHumanConfirmed, true, nil),
				base("fp-high", 0.99, SourceHumanConfirmed, true, nil),
				base("fp-mid", 0.97, SourceHumanConfirmed, true, nil),
			},
			true, "fp-high",
		},
		{
			"no-patterns",
			FastPathInput{CandidateSignatures: sigOK, ClusterAnchors: clusterAnchors},
			nil,
			false, "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := MatchKnownPattern(tc.in, tc.patterns)
			if ok != tc.wantMatch {
				t.Fatalf("MatchKnownPattern matched = %v, want %v", ok, tc.wantMatch)
			}
			if tc.wantMatch && got.Signature != tc.wantSig {
				t.Errorf("matched signature = %q, want %q (confidence %v)", got.Signature, tc.wantSig, got.Confidence)
			}
		})
	}
}

// Modified by AI Kilo, used model litellm/glm-5.3 (requirement S6: odstránený unused helper — golangci unused remediation)

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
