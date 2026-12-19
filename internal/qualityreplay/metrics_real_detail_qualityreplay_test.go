//go:build qualityreplay

// Dôkaz nad REÁLNYM zmrazeným korpusom v1 (requirement IMPL-1): M8
// reportuje presne 2 porušenia INV-02 (54−52) s konkrétnymi ID, M9 doplnková
// E-07 distribúcia sedí s manifestom a M10 ostáva awaiting_data (korpus v1 je
// pre-#204, bez štruktúrovaných citation_failures). Korpus sa NEMENÍ — test
// iba číta a počíta. Spustenie: go test -tags qualityreplay ./internal/qualityreplay/
package qualityreplay

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// skipWithoutRealCorpus — escrow export nemá tools/claim-audit/; testy nad
// reálnym korpusom sa preskočia (v normálnom repe bežia naplno).
func skipWithoutRealCorpus(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(realCorpusDir, "manifest.json")); err != nil {
		t.Skip("internal replay corpus absent in escrow export")
	}
}

// TestRealCorpusM8Violations — presne 2 ELIMINATED hypotézy bez evidence_id,
// presné ID a deterministické poradie.
func TestRealCorpusM8Violations(t *testing.T) {
	skipWithoutRealCorpus(t)
	c, err := LoadCorpus(realCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	m := metricM8(c)
	want := []EliminationViolation{
		{
			InvestigationID: "97d2592a-d71f-7f01-fa81-5d79b2ec0fd8",
			HypothesisID:    "01a15fac-b01a-74c1-96db-3138be2b6f9d",
		},
		{
			InvestigationID: "d5960a43-f350-bfd2-1ca8-af3e3606420a",
			HypothesisID:    "01a15e89-9bdf-74e3-90e1-9de368e9a3cc",
		},
	}
	if !reflect.DeepEqual(m.Violations, want) {
		t.Fatalf("M8 violations = %+v, chcem presne 2 offenders %+v", m.Violations, want)
	}
	if m.Numerator != 52 || m.Denominator != 54 {
		t.Fatalf("M8 ratio = %d/%d, korpus v1 má 52/54", m.Numerator, m.Denominator)
	}
}

// TestRealCorpusM9VerdictDistribution — E-07 distribúcia korpusu v1: 52 PROVEN,
// 26 UNRESOLVED, 2 ELIMINATED_ALL, 0 UNPROVEN (súčet 80 reportov).
func TestRealCorpusM9VerdictDistribution(t *testing.T) {
	skipWithoutRealCorpus(t)
	c, err := LoadCorpus(realCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	m := metricM9(c)
	want := []CountEntry{
		{Name: verdictEliminatedAll, Count: 2},
		{Name: verdictPotentialCandidate, Count: 0},
		{Name: verdictProven, Count: 52},
		{Name: verdictUnproven, Count: 0},
		{Name: verdictUnresolved, Count: 26},
	}
	if !reflect.DeepEqual(m.RootCauseStatusCounts, want) {
		t.Fatalf("M9 root_cause_status_counts = %+v, chcem %+v", m.RootCauseStatusCounts, want)
	}
	if m.Numerator != 4 || m.Denominator != 80 {
		t.Fatalf("M9 ratio = %d/%d, korpus v1 má 4/80 (pomer sa nesmie zmeniť)", m.Numerator, m.Denominator)
	}
}

// TestRealCorpusM10AwaitingData — korpus v1 nemá štruktúrované
// citation_failures[]: status awaiting_data, value null, žiadne kind_counts.
func TestRealCorpusM10AwaitingData(t *testing.T) {
	skipWithoutRealCorpus(t)
	c, err := LoadCorpus(realCorpusDir)
	if err != nil {
		t.Fatalf("LoadCorpus: %v", err)
	}
	m := metricM10(c)
	if m.Status != StatusAwaitingData || m.Value != nil {
		t.Fatalf("M10 = status %q value %v, chcem awaiting_data/null", m.Status, m.Value)
	}
	if len(m.KindCounts) != 0 {
		t.Fatalf("M10 kind_counts musí byť prázdne pri denominator=0, dostal %+v", m.KindCounts)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
