package main

// investigate_adapters_correction_test.go — čisté (bez DB) testy pre
// investigationExecutor.correctionMemoryFor + renderCorrectionMemoryBlock
// (requirement S5): rezolúcia cluster → category/fingerprinty →
// repos.CorrectionMemory (signature membership + category fallback) → EN
// render bloku do prvej user správy. Mäkké fakes store repo rozhraní
// (embed-the-interface stuby, rovnaký precedens ako ct10Clusters,
// notify_adapters_pure_test.go). best-effort semantika: repo chyba / neplatný
// clusterID / nil CorrectionMemory repo → "" (no-op).

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

const cmClusterID = "11111111-1111-4111-8111-111111111111"

// --- mäkké fakes store repo rozhraní (len použité metódy; zvyšok = embed-nil)

// cmFakeClusters — ClusterRepository: Get (category) + ListMembers (členovia).
type cmFakeClusters struct {
	store.ClusterRepository
	category string
	members  []pgtype.UUID
	getErr   error
	listErr  error
}

func (f *cmFakeClusters) Get(_ context.Context, id pgtype.UUID) (store.ProblemCluster, error) {
	if f.getErr != nil {
		return store.ProblemCluster{}, f.getErr
	}
	return store.ProblemCluster{ID: id, Category: f.category}, nil
}

func (f *cmFakeClusters) ListMembers(_ context.Context, clusterID pgtype.UUID) ([]store.ClusterMember, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]store.ClusterMember, 0, len(f.members))
	for _, id := range f.members {
		out = append(out, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: id})
	}
	return out, nil
}

// cmFakeProblems — ProblemRepository: Get (fingerprint per member id).
type cmFakeProblems struct {
	store.ProblemRepository
	fps    map[string]string // problem-instance-id (String) → fingerprint
	getErr error
}

func (f *cmFakeProblems) Get(_ context.Context, id pgtype.UUID) (store.ProblemInstance, error) {
	if f.getErr != nil {
		return store.ProblemInstance{}, f.getErr
	}
	return store.ProblemInstance{ID: id, Fingerprint: f.fps[id.String()]}, nil
}

// cmFakeCorrectionMemory — CorrectionMemoryRepository: ListForSignatures +
// ListForCategory (vracajú pripravené riadky recent-first).
type cmFakeCorrectionMemory struct {
	store.CorrectionMemoryRepository
	sigRows  []store.CorrectionMemory
	catRows  []store.CorrectionMemory
	sigErr   error
	catErr   error
	sigGot   []string // pre aserciu: ktoré signatúry sa poslali do ANY($1)
	catCalls int
}

func (f *cmFakeCorrectionMemory) ListForSignatures(_ context.Context, sigs []string) ([]store.CorrectionMemory, error) {
	f.sigGot = append([]string(nil), sigs...)
	if f.sigErr != nil {
		return nil, f.sigErr
	}
	return f.sigRows, nil
}

func (f *cmFakeCorrectionMemory) ListForCategory(_ context.Context, category string) ([]store.CorrectionMemory, error) {
	f.catCalls++
	if f.catErr != nil {
		return nil, f.catErr
	}
	return f.catRows, nil
}

// cmRow — helper na stavbu correction_memory riadku (recent-first poradie).
func cmRow(t *testing.T, invID, sig, category, orig, corrected, text, createdBy string, createdAt time.Time) store.CorrectionMemory {
	t.Helper()
	u, err := store.ParseUUID(invID)
	if err != nil {
		t.Fatalf("cmRow: neplatný inv id %q: %v", invID, err)
	}
	return store.CorrectionMemory{
		ID:               store.NewID(),
		InvestigationID:  u,
		PatternSignature: cmText(sig),
		Category:         cmText(category),
		OriginalVerdict:  cmText(orig),
		CorrectedVerdict: cmText(corrected),
		CorrectionText:   cmText(text),
		CreatedBy:        createdBy,
		CreatedAt:        createdAt,
	}
}

// cmText — neprázdny reťazec → store.Text, inak NULL (nullable stĺpce
// correction_memory; rovnaká semantika ako optTextStr, feedbackadapter.go).
func cmText(s string) pgtype.Text {
	if strings.TrimSpace(s) != "" {
		return store.Text(s)
	}
	return store.NullText()
}

func memberID(n int) pgtype.UUID {
	u, _ := store.ParseUUID("22222222-2222-4222-8222-" + "00000000000" + string(rune('0'+n)))
	return u
}

// TestCorrectionMemoryFor_SignatureMatch — signature membership: členovia s
// fingerprintmi [fpA, fpB]; CorrectionMemory má riadok pre fpA → render bloku
// (investigation ref + verdicts + correction + by/date). Category fallback sa
// NEvolá (signature niečo dal).
func TestCorrectionMemoryFor_SignatureMatch(t *testing.T) {
	const (
		fpA = "aaaa1111"
		fpB = "bbbb2222"
	)
	members := []pgtype.UUID{memberID(0), memberID(1)}
	problems := &cmFakeProblems{fps: map[string]string{
		memberID(0).String(): fpA,
		memberID(1).String(): fpB,
	}}
	cmRepo := &cmFakeCorrectionMemory{sigRows: []store.CorrectionMemory{
		cmRow(t, cmClusterID, fpA, "dns", "misdiagnosed", "dependency root cause",
			"config was fine; real cause in dependency", "jane@x.com", time.Date(2026, 9, 26, 14, 0, 0, 0, time.UTC)),
	}}
	e := &investigationExecutor{repos: store.Repos{
		Clusters:         &cmFakeClusters{category: "dns", members: members},
		Problems:         problems,
		CorrectionMemory: cmRepo,
	}}

	got := e.correctionMemoryFor(context.Background(), cmClusterID)
	for _, want := range []string{
		"CORRECTION MEMORY (past investigations of this type)",
		"investigation: " + cmClusterID,
		"original verdict: misdiagnosed",
		"corrected verdict: dependency root cause",
		"config was fine; real cause in dependency",
		"jane@x.com",
		"2026-09-26T14:00:00Z",
	} {
		if got == "" || !strings.Contains(got, want) {
			t.Fatalf("render neobsahuje %q:\n%s", want, got)
		}
	}
	// Signature membership dostala fingerprinty členov (exact match ANY).
	if len(cmRepo.sigGot) != 2 || cmRepo.sigGot[0] != fpA || cmRepo.sigGot[1] != fpB {
		t.Fatalf("ListForSignatures sigs = %v, očakávam [%s %s]", cmRepo.sigGot, fpA, fpB)
	}
	// Category fallback sa nepoužil (signature niečo vrátila).
	if cmRepo.catCalls != 0 {
		t.Fatalf("catCalls = %d, očakávam 0 (signature match stačil)", cmRepo.catCalls)
	}
}

// TestCorrectionMemoryFor_CategoryFallback — žiadny signature riadok + známa
// category → fallback ListForCategory; render kategóriového riadku.
func TestCorrectionMemoryFor_CategoryFallback(t *testing.T) {
	members := []pgtype.UUID{memberID(0)}
	problems := &cmFakeProblems{fps: map[string]string{memberID(0).String(): ""}} // member bez fingerprintu
	cmRepo := &cmFakeCorrectionMemory{
		sigRows: nil, // signature matching nič → fallback
		catRows: []store.CorrectionMemory{
			cmRow(t, cmClusterID, "", "dns", "unknown", "network timeout tuning",
				"increase client timeout before blaming service", "ops@x.com", time.Date(2026, 9, 25, 9, 0, 0, 0, time.UTC)),
		},
	}
	e := &investigationExecutor{repos: store.Repos{
		Clusters:         &cmFakeClusters{category: "dns", members: members},
		Problems:         problems,
		CorrectionMemory: cmRepo,
	}}

	got := e.correctionMemoryFor(context.Background(), cmClusterID)
	if !strings.Contains(got, "corrected verdict: network timeout tuning") {
		t.Fatalf("category fallback render zlyhal:\n%s", got)
	}
	if cmRepo.catCalls != 1 {
		t.Fatalf("catCalls = %d, očakávam 1 (category fallback)", cmRepo.catCalls)
	}
}

// TestCorrectionMemoryFor_NoSignatureNoCategory — member bez fingerprintu,
// category prázdna → "" (nothing to match, no fallback).
func TestCorrectionMemoryFor_NoSignatureNoCategory(t *testing.T) {
	members := []pgtype.UUID{memberID(0)}
	problems := &cmFakeProblems{fps: map[string]string{memberID(0).String(): ""}}
	cmRepo := &cmFakeCorrectionMemory{sigRows: nil, catRows: nil}
	e := &investigationExecutor{repos: store.Repos{
		Clusters:         &cmFakeClusters{category: "", members: members},
		Problems:         problems,
		CorrectionMemory: cmRepo,
	}}
	if got := e.correctionMemoryFor(context.Background(), cmClusterID); got != "" {
		t.Fatalf("očakávam prázdny render (žiadna signature ani category), dostal:\n%s", got)
	}
}

// TestCorrectionMemoryFor_BestEffortErrors — ktorákoľvek repo chyba → "" (soft
// no-op, beh investigácie neprekáža).
func TestCorrectionMemoryFor_BestEffortErrors(t *testing.T) {
	base := func() *investigationExecutor {
		return &investigationExecutor{repos: store.Repos{
			Clusters:         &cmFakeClusters{category: "dns", members: []pgtype.UUID{memberID(0)}, listErr: errors.New("db down")},
			Problems:         &cmFakeProblems{fps: map[string]string{}},
			CorrectionMemory: &cmFakeCorrectionMemory{},
		}}
	}
	if got := base().correctionMemoryFor(context.Background(), cmClusterID); got != "" {
		t.Fatalf("ListMembers chyba → očakávam \"\", dostal %q", got)
	}

	// neplatný clusterID → "" (ParseUUID zlyhá).
	e := &investigationExecutor{repos: store.Repos{CorrectionMemory: &cmFakeCorrectionMemory{sigRows: []store.CorrectionMemory{}}}}
	if got := e.correctionMemoryFor(context.Background(), "not-a-uuid"); got != "" {
		t.Fatalf("neplatný clusterID → očakávam \"\", dostal %q", got)
	}

	// nil CorrectionMemory repo → "" (guard).
	e2 := &investigationExecutor{repos: store.Repos{Clusters: &cmFakeClusters{}, Problems: &cmFakeProblems{}}}
	if got := e2.correctionMemoryFor(context.Background(), cmClusterID); got != "" {
		t.Fatalf("nil CorrectionMemory repo → očakávam \"\", dostal %q", got)
	}
}

// TestRenderCorrectionMemoryBlock_DedupAndBound — dedup podľa correction textu +
// bounded na maxCorrectionMemoryRows; prázdne correction texty → "".
func TestRenderCorrectionMemoryBlock_DedupAndBound(t *testing.T) {
	mk := func(text, by string, min int) store.CorrectionMemory {
		return cmRow(t, cmClusterID, "sig", "dns", "o", "c", text, by, time.Date(2026, 9, 20, min, 0, 0, 0, time.UTC))
	}
	rows := []store.CorrectionMemory{
		mk("unique one", "a", 9),
		mk("dup text", "b", 8),
		mk("dup text", "c", 7), // duplikát → dedup
		mk("unique two", "d", 6),
		mk("", "e", 5), // prázdny correction text → skip
		mk("unique three", "f", 4),
		mk("unique four", "g", 3),
		mk("unique five", "h", 2),
		mk("unique six", "i", 1),   // za N=5 hranicou
		mk("unique seven", "j", 0), // za N=5 hranicou
	}
	got := renderCorrectionMemoryBlock(rows, maxCorrectionMemoryRows)
	// 5 unique neprázdnych po dedupe: one, dup text(1×), two, three, four.
	for _, want := range []string{"unique one", "dup text", "unique two", "unique three", "unique four"} {
		if !strings.Contains(got, want) {
			t.Fatalf("render neobsahuje dedup/bound očakávaný riadok %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "unique six") || strings.Contains(got, "unique seven") {
		t.Fatalf("bounded N=5 porušený (six/seven sa objavili):\n%s", got)
	}
	// maxRows variabilná hodnota (unparam): hranica 2 → len prvé 2 unique
	// riadky (recent-first: unique one, dup text).
	got2 := renderCorrectionMemoryBlock(rows, 2)
	if !strings.Contains(got2, "unique one") || !strings.Contains(got2, "dup text") {
		t.Fatalf("maxRows=2 mal renderovať prvé 2 unique riadky:\n%s", got2)
	}
	for _, unwanted := range []string{"unique two", "unique three", "unique four", "unique six", "unique seven"} {
		if strings.Contains(got2, unwanted) {
			t.Fatalf("maxRows=2 porušený (%q sa objavil):\n%s", unwanted, got2)
		}
	}
	// "dup text" sa objaví práve raz.
	if n := countOccurrences(got, "correction: dup text"); n != 1 {
		t.Fatalf("\"dup text\" sa objavil %d×, očakávam 1 (dedup)", n)
	}

	// Všetky prázdne → "".
	empty := []store.CorrectionMemory{mk("", "z", 1), mk("", "y", 0)}
	if g := renderCorrectionMemoryBlock(empty, maxCorrectionMemoryRows); g != "" {
		t.Fatalf("všetky prázdne correction texty → očakávam \"\", dostal %q", g)
	}
	// Žiadne riadky → "".
	if g := renderCorrectionMemoryBlock(nil, maxCorrectionMemoryRows); g != "" {
		t.Fatalf("nil rows → očakávam \"\", dostal %q", g)
	}
}

// TestCorrectionMemoryFor_NullVerdictsFallback — NULL original/corrected verdict
// → "unknown" fallback v rendere (pgtype.Text null handling).
func TestCorrectionMemoryFor_NullVerdictsFallback(t *testing.T) {
	members := []pgtype.UUID{memberID(0)}
	problems := &cmFakeProblems{fps: map[string]string{memberID(0).String(): "sig"}}
	cmRepo := &cmFakeCorrectionMemory{sigRows: []store.CorrectionMemory{
		{
			ID:               store.NewID(),
			InvestigationID:  cmMustUUID(t, cmClusterID),
			PatternSignature: store.Text("sig"),
			Category:         store.NullText(),
			OriginalVerdict:  store.NullText(),
			CorrectedVerdict: store.NullText(),
			CorrectionText:   store.Text("no verdicts recorded"),
			CreatedBy:        "anon@x.com",
			CreatedAt:        time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC),
		},
	}}
	e := &investigationExecutor{repos: store.Repos{
		Clusters:         &cmFakeClusters{category: "dns", members: members},
		Problems:         problems,
		CorrectionMemory: cmRepo,
	}}
	got := e.correctionMemoryFor(context.Background(), cmClusterID)
	if !strings.Contains(got, "original verdict: unknown") || !strings.Contains(got, "corrected verdict: unknown") {
		t.Fatalf("NULL verdicty sa nepreložili na fallback:\n%s", got)
	}
}

func cmMustUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	u, err := store.ParseUUID(s)
	if err != nil {
		t.Fatalf("cmMustUUID %q: %v", s, err)
	}
	return u
}

func countOccurrences(s, sub string) int {
	n := 0
	for {
		i := strings.Index(s, sub)
		if i < 0 {
			return n
		}
		n++
		s = s[i+len(sub):]
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
