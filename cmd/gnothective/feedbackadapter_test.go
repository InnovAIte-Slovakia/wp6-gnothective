// CT-1 follow-up — feedback store-adaptér wiring testy
// (feedbackadapter.go). Post-!44 cmd wiring bol pod -short 0 % (Record), preto
// test-only doplnenie bez zásahu do produkcie (AC3). store.FeedbackRepository je
// rozhranie a adaptér má injektovateľný časový zdroj `now` (m4T0 seam) → faky
// + pevný čas bez DB. Overujeme: neplatné ID → 404 (fail-loud, nie 500),
// store.ErrNotFound → 404, iná chyba → 500, úspech → nil + mapovanie polí
// (CorrectedRootCause/Note prázdne = NULL, neprázdne = Text, Evidence surové,
// CreatedBy = subject, CreatedAt z injektovateľného now).
//
// S3/S4 (requirement) linkage — feedback → trváca pamäť po zápise E-08
// confirmed → known_pattern kandidát (source=human_confirmed, activated=false,
// confidence=NULL, NIKDY Activate; jeden kandidát na distinktný fingerprint,
// GetBySignature dedup → idempotentný no-op), incorrect → correction_memory zápis
// (signature/category/original_verdict best-effort NULL), partial → čistý no-op.
// Zlyhanie hard-reťazca (confirmed) = E-08 ostáva + 500; incorrect VŽDY zapisuje.
// OBE cesty (API feedback.go:203 aj GUI gui_investigation.go:242) volajú
// s.feedback.Record → tento adaptér, takže linkage tu pokryje obe na úrovni seamu.
package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// fakeFeedbackRepository — fakovací store.FeedbackRepository.
type fakeFeedbackRepository struct {
	createArg store.InvestigationFeedback
	createErr error
}

func (f *fakeFeedbackRepository) Create(_ context.Context, fb store.InvestigationFeedback) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.createArg = fb
	return nil
}

func (f *fakeFeedbackRepository) Get(context.Context, pgtype.UUID) (store.InvestigationFeedback, error) {
	return store.InvestigationFeedback{}, nil
}

func (f *fakeFeedbackRepository) Update(context.Context, store.InvestigationFeedback) error {
	return nil
}

func (f *fakeFeedbackRepository) Delete(context.Context, pgtype.UUID) error {
	return nil
}

func (f *fakeFeedbackRepository) ListByInvestigation(context.Context, pgtype.UUID) ([]store.InvestigationFeedback, error) {
	return nil, nil
}

// recordingKnownPatterns — fakovací KnownPatternRepository: zaznamenáva Create
// volania a GetBySignature vracia „existujúci" vzor pre vopred zadané signature
// (inak ErrNotFound), čím simuluje idempotentný dedup.
type recordingKnownPatterns struct {
	mu       sync.Mutex
	creates  []store.KnownPattern
	existing map[string]bool
}

func newRecordingKnownPatterns(existing ...string) *recordingKnownPatterns {
	m := map[string]bool{}
	for _, s := range existing {
		m[s] = true
	}
	return &recordingKnownPatterns{existing: m}
}

func (r *recordingKnownPatterns) Create(_ context.Context, p store.KnownPattern) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creates = append(r.creates, p)
	return nil
}

func (r *recordingKnownPatterns) GetBySignature(_ context.Context, sig string) (store.KnownPattern, error) {
	if r.existing[sig] {
		return store.KnownPattern{PatternSignature: sig, Activated: true, Source: triage.SourceHumanConfirmed}, nil
	}
	return store.KnownPattern{}, store.ErrNotFound
}

func (r *recordingKnownPatterns) Get(context.Context, pgtype.UUID) (store.KnownPattern, error) {
	return store.KnownPattern{}, store.ErrNotFound
}
func (r *recordingKnownPatterns) Update(context.Context, store.KnownPattern) error    { return nil }
func (r *recordingKnownPatterns) Activate(context.Context, pgtype.UUID, string) error { return nil }
func (r *recordingKnownPatterns) Deactivate(context.Context, pgtype.UUID) error       { return nil }
func (r *recordingKnownPatterns) Delete(context.Context, pgtype.UUID) error           { return nil }
func (r *recordingKnownPatterns) List(context.Context, bool, int32) ([]store.KnownPattern, error) {
	return nil, nil
}

// created — zaznamenané Create volania (thread-safe snapshot pre asercie).
func (r *recordingKnownPatterns) created() []store.KnownPattern {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]store.KnownPattern(nil), r.creates...)
}

// recordingCorrectionMemory — fakovací CorrectionMemoryRepository; zaznamenáva Create.
type recordingCorrectionMemory struct {
	mu      sync.Mutex
	creates []store.CorrectionMemory
}

func (r *recordingCorrectionMemory) Create(_ context.Context, c store.CorrectionMemory) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creates = append(r.creates, c)
	return nil
}

// created — zaznamenané Create volania (thread-safe snapshot pre asercie).
func (r *recordingCorrectionMemory) created() []store.CorrectionMemory {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]store.CorrectionMemory(nil), r.creates...)
}
func (r *recordingCorrectionMemory) Get(context.Context, pgtype.UUID) (store.CorrectionMemory, error) {
	return store.CorrectionMemory{}, store.ErrNotFound
}
func (r *recordingCorrectionMemory) ListForSignatures(context.Context, []string) ([]store.CorrectionMemory, error) {
	return nil, nil
}
func (r *recordingCorrectionMemory) ListForCategory(context.Context, string) ([]store.CorrectionMemory, error) {
	return nil, nil
}
func (r *recordingCorrectionMemory) ListByInvestigation(context.Context, pgtype.UUID) ([]store.CorrectionMemory, error) {
	return nil, nil
}

// stubInvestigations — InvestigationRepository s vopred daným Get výsledkom.
type stubInvestigations struct {
	inv store.Investigation
	err error
}

func (s *stubInvestigations) Get(_ context.Context, _ pgtype.UUID) (store.Investigation, error) {
	if s.err != nil {
		return store.Investigation{}, s.err
	}
	return s.inv, nil
}
func (s *stubInvestigations) Create(context.Context, store.Investigation) error { return nil }
func (s *stubInvestigations) Update(context.Context, store.Investigation) error { return nil }
func (s *stubInvestigations) Delete(context.Context, pgtype.UUID) error         { return nil }
func (s *stubInvestigations) ListByCluster(context.Context, pgtype.UUID, int32) ([]store.Investigation, error) {
	return nil, nil
}
func (s *stubInvestigations) ListByState(context.Context, string, int32) ([]store.Investigation, error) {
	return nil, nil
}

// stubReports — ReportRepository s vopred daným GetByInvestigation výsledkom.
type stubReports struct {
	rep store.Report
	err error
}

func (s *stubReports) GetByInvestigation(_ context.Context, _ pgtype.UUID) (store.Report, error) {
	if s.err != nil {
		return store.Report{}, s.err
	}
	return s.rep, nil
}
func (s *stubReports) Create(context.Context, store.Report) error { return nil }
func (s *stubReports) Get(context.Context, pgtype.UUID) (store.Report, error) {
	return store.Report{}, store.ErrNotFound
}
func (s *stubReports) Update(context.Context, store.Report) error          { return nil }
func (s *stubReports) Delete(context.Context, pgtype.UUID) error           { return nil }
func (s *stubReports) List(context.Context, int32) ([]store.Report, error) { return nil, nil }

// newFeedbackAdapter — adaptér nad daným store.Repos s injektovateľným pevným časom.
func newFeedbackAdapter(repos store.Repos) (*investigationFeedbackStoreAdapter, time.Time) {
	fixed := time.Date(2026, 9, 24, 8, 0, 0, 0, time.UTC)
	return &investigationFeedbackStoreAdapter{fb: repos.Feedback, repos: repos, now: func() time.Time { return fixed }}, fixed
}

// seedConfirmedChain — pomôcka: zostaví repos s funkčným reťazcom investigation →
// cluster → member → fingerprint pre confirmed/incorrect happy cestu. Vráti repos
// + vygenerované ID (investigation/cluster/member) aby test mohol cieliť.
func seedConfirmedChain(category, fingerprint string, rootStatus string) (store.Repos, pgtype.UUID, pgtype.UUID, pgtype.UUID) {
	invID, clusterID, memberID := store.NewID(), store.NewID(), store.NewID()
	fp := newFakeProblems()
	if err := fp.Create(context.Background(), store.ProblemInstance{ID: memberID, Fingerprint: fingerprint, State: "active"}); err != nil {
		panic(err)
	}
	cl := newFakeClusters()
	if err := cl.Create(context.Background(), store.ProblemCluster{ID: clusterID, Category: category}); err != nil {
		panic(err)
	}
	if err := cl.AddMember(context.Background(), store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: memberID}); err != nil {
		panic(err)
	}
	repos := store.Repos{
		Feedback:         &fakeFeedbackRepository{},
		KnownPatterns:    newRecordingKnownPatterns(),
		CorrectionMemory: &recordingCorrectionMemory{},
		Investigations:   &stubInvestigations{inv: store.Investigation{ID: invID, ProblemClusterID: clusterID}},
		Reports:          &stubReports{rep: store.Report{InvestigationID: invID, RootCauseStatus: rootStatus}},
		Problems:         fp,
		Clusters:         cl,
	}
	return repos, invID, clusterID, memberID
}

// ---- E-08 mapovanie (rating partial → linkage sa nedotkne, čistý zápis E-08) ---

// TestFeedbackRecordSuccess — platné ID + Create OK → nil; asert mapovania:
// InvestigationID (z ParseUUID), Rating, Evidence, CreatedBy=subject, CreatedAt
// z injektovateľného now, CorrectedRootCause/Note default NULL. partial rating
// = linkage no-op, takže test izolovane overuje čistý E-08 zápis.
func TestFeedbackRecordSuccess(t *testing.T) {
	ctx := context.Background()
	fb := &fakeFeedbackRepository{}
	adapter, fixed := newFeedbackAdapter(store.Repos{Feedback: fb})
	req := api.FeedbackRequest{
		InvestigationID: store.NewID().String(), Subject: "oper@x", Rating: "partial",
		Evidence: []byte(`{"k":"v"}`),
	}
	if err := adapter.Record(ctx, req); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := fb.createArg
	if got.InvestigationID.String() != req.InvestigationID {
		t.Errorf("InvestigationID = %s, chcem %s (ParseUUID roundtrip)", got.InvestigationID.String(), req.InvestigationID)
	}
	if got.Rating != req.Rating || got.CreatedBy != req.Subject || string(got.Evidence) != string(req.Evidence) {
		t.Errorf("polia = rating %q by %q ev %s", got.Rating, got.CreatedBy, got.Evidence)
	}
	if !got.CreatedAt.Equal(fixed) {
		t.Errorf("CreatedAt = %v, chcem injektovateľné now %v", got.CreatedAt, fixed)
	}
	if got.CorrectedRootCause.Valid || got.Note.Valid {
		t.Errorf("prázdne CorrectedRootCause/Note musia byť NULL, dostali sme %+v/%+v", got.CorrectedRootCause, got.Note)
	}
	if got.ID == (pgtype.UUID{}) {
		t.Error("ID musí byť vygenerované adaptérom")
	}
}

// TestFeedbackRecordCorrectedAndNote — neprázdne CorrectedRootCause/Note → Text
// (nie NULL), aby core rozlišoval „s korekciou" od „bez korekcie".
func TestFeedbackRecordCorrectedAndNote(t *testing.T) {
	fb := &fakeFeedbackRepository{}
	adapter, _ := newFeedbackAdapter(store.Repos{Feedback: fb})
	req := api.FeedbackRequest{
		InvestigationID: store.NewID().String(), Rating: "partial",
		CorrectedRootCause: "iný root cause", Note: "poznámka",
	}
	if err := adapter.Record(context.Background(), req); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if !fb.createArg.CorrectedRootCause.Valid || fb.createArg.CorrectedRootCause.String != "iný root cause" {
		t.Errorf("CorrectedRootCause = %+v, chcem 'iný root cause'", fb.createArg.CorrectedRootCause)
	}
	if !fb.createArg.Note.Valid || fb.createArg.Note.String != "poznámka" {
		t.Errorf("Note = %+v, chcem 'poznámka'", fb.createArg.Note)
	}
}

// TestFeedbackRecordInvalidUUID — nekanonické investigation ID → 404 (fail-loud,
// nie 500): neplatné ID = neexistujúca investigácia, nie internal.
func TestFeedbackRecordInvalidUUID(t *testing.T) {
	adapter, _ := newFeedbackAdapter(store.Repos{Feedback: &fakeFeedbackRepository{}})
	err := adapter.Record(context.Background(), api.FeedbackRequest{InvestigationID: "nie-uuid", Rating: "confirmed"})
	if err == nil || err.Kind != api.FeedbackErrNotFound {
		t.Errorf("neplatné ID = %+v, chcem FeedbackErrNotFound", err)
	}
}

// TestFeedbackRecordStoreErrors — store.ErrNotFound → 404 (investigácia medzitým
// zmizla, race), iná chyba → 500 (detail skrytý, fail-closed).
func TestFeedbackRecordStoreErrors(t *testing.T) {
	// ErrNotFound → 404
	adapter, _ := newFeedbackAdapter(store.Repos{Feedback: &fakeFeedbackRepository{createErr: store.ErrNotFound}})
	if err := adapter.Record(context.Background(), api.FeedbackRequest{InvestigationID: store.NewID().String(), Rating: "confirmed"}); err == nil || err.Kind != api.FeedbackErrNotFound {
		t.Errorf("store.ErrNotFound = %+v, chcem FeedbackErrNotFound", err)
	}
	// iná chyba → 500
	adapterInt, _ := newFeedbackAdapter(store.Repos{Feedback: &fakeFeedbackRepository{createErr: errors.New("db boom")}})
	if err := adapterInt.Record(context.Background(), api.FeedbackRequest{InvestigationID: store.NewID().String(), Rating: "confirmed"}); err == nil || err.Kind != api.FeedbackErrInternal {
		t.Errorf("iná chyba = %+v, chcem FeedbackErrInternal", err)
	}
}

// TestNewInvestigationFeedbackStoreAdapter — montáž nad repos.Feedback (vždy
// nenulový) s now = time.Now (nie nil) a repos drží celý store.Repos.
func TestNewInvestigationFeedbackStoreAdapter(t *testing.T) {
	fb := &fakeFeedbackRepository{}
	a := newInvestigationFeedbackStoreAdapter(store.Repos{Feedback: fb})
	if a.fb != fb {
		t.Error("adaptér musí držať repos.Feedback")
	}
	if a.now == nil {
		t.Error("now musí byť nastavené (time.Now)")
	}
	if got := a.now(); got.IsZero() {
		t.Error("now = time.Now nesmie byť nulový čas")
	}
}

// ---- S3/S4 linkage: confirmed → known_pattern kandidát -------------------------

// TestFeedbackRecordConfirmedCreatesCandidate — confirmed → práve jeden known_pattern
// kandidát na distinktný fingerprint člena: source=human_confirmed, activated=false
// (S-07, NIKDY Activate z feedbacku), confidence=NULL (človek rozhodne pri aktivácii),
// category z klastra, resolution z report.root_cause_status, confirmed_by=subject;
// E-08 riadok tiež zapísaný.
func TestFeedbackRecordConfirmedCreatesCandidate(t *testing.T) {
	ctx := context.Background()
	repos, invID, _, _ := seedConfirmedChain("http5xx", "fp-abc123", "config error")
	kp := repos.KnownPatterns.(*recordingKnownPatterns)
	adapter, _ := newFeedbackAdapter(repos)
	req := api.FeedbackRequest{InvestigationID: invID.String(), Subject: "oper@x", Rating: "confirmed"}
	if err := adapter.Record(ctx, req); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if got := kp.created(); len(got) != 1 {
		t.Fatalf("počet vytvorených kandidátov = %d, chcem 1", len(got))
	}
	p := got0(kp.created())
	if p.PatternSignature != "fp-abc123" {
		t.Errorf("signature = %q, chcem fingerprint člena 'fp-abc123'", p.PatternSignature)
	}
	if p.Category != "http5xx" {
		t.Errorf("category = %q, chcem category klastra", p.Category)
	}
	if p.Resolution != "config error" {
		t.Errorf("resolution = %q, chcem report.root_cause_status", p.Resolution)
	}
	if p.Source != triage.SourceHumanConfirmed {
		t.Errorf("source = %q, chcem human_confirmed", p.Source)
	}
	if p.Activated {
		t.Error("S-07: kandidát z feedbacku NIKDY nie je aktivovaný (activated musí byť false)")
	}
	if p.Confidence.Valid {
		t.Error("confidence musí byť NULL (človek rozhodne až pri aktivácii)")
	}
	if !p.ConfirmedBy.Valid || p.ConfirmedBy.String != "oper@x" {
		t.Errorf("confirmed_by = %+v, chcem 'oper@x'", p.ConfirmedBy)
	}
	if repos.Feedback.(*fakeFeedbackRepository).createArg.Rating != "confirmed" {
		t.Error("E-08 riadok musí byť zapísaný pred linkage")
	}
}

// TestFeedbackRecordConfirmedIdempotent — confirmed, fingerprint už existuje ako
// vzor → GetBySignature nájde → ŽIADNY Create (idempotentný no-op, ani duplikát,
// ani update).
func TestFeedbackRecordConfirmedIdempotent(t *testing.T) {
	ctx := context.Background()
	repos, invID, _, _ := seedConfirmedChain("auth", "fp-existing", "resolved")
	repos.KnownPatterns.(*recordingKnownPatterns).existing["fp-existing"] = true
	adapter, _ := newFeedbackAdapter(repos)
	if err := adapter.Record(ctx, api.FeedbackRequest{InvestigationID: invID.String(), Subject: "oper@x", Rating: "confirmed"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if n := len(repos.KnownPatterns.(*recordingKnownPatterns).created()); n != 0 {
		t.Errorf("existujúci vzor → Create count = %d, chcem 0 (idempotentný no-op)", n)
	}
}

// TestFeedbackRecordConfirmedMultipleMembers — viac členov → jeden kandidát na každý
// distinktný fingerprint; členovia s rovnakým fingerprintom → dedup (jeden kandidát).
func TestFeedbackRecordConfirmedMultipleMembers(t *testing.T) {
	ctx := context.Background()
	invID, clusterID := store.NewID(), store.NewID()
	m1, m2, m3 := store.NewID(), store.NewID(), store.NewID()
	fp := newFakeProblems()
	_ = fp.Create(ctx, store.ProblemInstance{ID: m1, Fingerprint: "fp-A", State: "active"})
	_ = fp.Create(ctx, store.ProblemInstance{ID: m2, Fingerprint: "fp-B", State: "active"})
	_ = fp.Create(ctx, store.ProblemInstance{ID: m3, Fingerprint: "fp-A", State: "active"}) // duplicitný fingerprint
	cl := newFakeClusters()
	_ = cl.Create(ctx, store.ProblemCluster{ID: clusterID, Category: "dns"})
	_ = cl.AddMember(ctx, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: m1})
	_ = cl.AddMember(ctx, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: m2})
	_ = cl.AddMember(ctx, store.ClusterMember{ClusterID: clusterID, ProblemInstanceID: m3})
	repos := store.Repos{
		Feedback:         &fakeFeedbackRepository{},
		KnownPatterns:    newRecordingKnownPatterns(),
		CorrectionMemory: &recordingCorrectionMemory{},
		Investigations:   &stubInvestigations{inv: store.Investigation{ID: invID, ProblemClusterID: clusterID}},
		Reports:          &stubReports{},
		Problems:         fp,
		Clusters:         cl,
	}
	adapter, _ := newFeedbackAdapter(repos)
	if err := adapter.Record(ctx, api.FeedbackRequest{InvestigationID: invID.String(), Subject: "oper@x", Rating: "confirmed"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := repos.KnownPatterns.(*recordingKnownPatterns).created()
	if len(got) != 2 {
		t.Fatalf("počet kandidátov = %d, chcem 2 (fp-A + fp-B, duplicitný fp-A dedup)", len(got))
	}
	sigs := map[string]bool{}
	for _, p := range got {
		sigs[p.PatternSignature] = true
		if p.Category != "dns" {
			t.Errorf("category = %q, chcem 'dns'", p.Category)
		}
	}
	if !sigs["fp-A"] || !sigs["fp-B"] {
		t.Errorf("signatures = %v, chcem {fp-A, fp-B}", sigs)
	}
}

// TestFeedbackRecordConfirmedChainFailInternal — confirmed, hard-reťazec (cluster
// neprístupný) → E-08 riadok OSTANE zapísaný a chyba sa surfí ako 500 (fail-closed).
func TestFeedbackRecordConfirmedChainFailInternal(t *testing.T) {
	ctx := context.Background()
	invID := store.NewID()
	fb := &fakeFeedbackRepository{}
	// cluster Get vráti ErrNotFound (newFakeClusters bez seednutého klastra):
	repos := store.Repos{
		Feedback:         fb,
		KnownPatterns:    newRecordingKnownPatterns(),
		CorrectionMemory: &recordingCorrectionMemory{},
		Investigations:   &stubInvestigations{inv: store.Investigation{ID: invID, ProblemClusterID: store.NewID()}},
		Reports:          &stubReports{},
		Problems:         newFakeProblems(),
		Clusters:         newFakeClusters(), // prázdne → cluster Get = ErrNotFound
	}
	adapter, _ := newFeedbackAdapter(repos)
	err := adapter.Record(ctx, api.FeedbackRequest{InvestigationID: invID.String(), Subject: "oper@x", Rating: "confirmed"})
	if err == nil || err.Kind != api.FeedbackErrInternal {
		t.Errorf("chain-fail confirmed = %+v, chcem FeedbackErrInternal (500, E-08 ostáva)", err)
	}
	if fb.createArg.Rating != "confirmed" {
		t.Error("E-08 riadok musí ostať zapísaný aj pri zlyhaní linkage reťazca")
	}
	if n := len(repos.KnownPatterns.(*recordingKnownPatterns).created()); n != 0 {
		t.Errorf("pri chain-fail nesmie vzniknúť kandidát, dostali sme %d", n)
	}
}

// ---- S3/S4 linkage: incorrect → correction_memory ------------------------------

// TestFeedbackRecordIncorrectCreatesCorrection — incorrect → práve jeden
// correction_memory riadok: investigation_id, pattern_signature=fingerprint,
// category, original_verdict=root_cause_status, corrected_verdict=CorrectedRootCause,
// correction_text=Note, evidence surové, created_by=subject.
func TestFeedbackRecordIncorrectCreatesCorrection(t *testing.T) {
	ctx := context.Background()
	repos, invID, _, _ := seedConfirmedChain("auth", "fp-x99", "was misdiagnosed")
	cm := repos.CorrectionMemory.(*recordingCorrectionMemory)
	adapter, _ := newFeedbackAdapter(repos)
	req := api.FeedbackRequest{
		InvestigationID: invID.String(), Subject: "oper@x", Rating: "incorrect",
		CorrectedRootCause: "real root cause", Note: "preklep v logu", Evidence: []byte(`{"a":1}`),
	}
	if err := adapter.Record(ctx, req); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := cm.created()
	if len(got) != 1 {
		t.Fatalf("počet correction riadkov = %d, chcem 1", len(got))
	}
	c := got0c(got)
	if c.InvestigationID != invID {
		t.Errorf("investigation_id = %s, chcem %s", c.InvestigationID, invID)
	}
	if !c.PatternSignature.Valid || c.PatternSignature.String != "fp-x99" {
		t.Errorf("pattern_signature = %+v, chcem 'fp-x99'", c.PatternSignature)
	}
	if !c.Category.Valid || c.Category.String != "auth" {
		t.Errorf("category = %+v, chcem 'auth'", c.Category)
	}
	if !c.OriginalVerdict.Valid || c.OriginalVerdict.String != "was misdiagnosed" {
		t.Errorf("original_verdict = %+v, chcem 'was misdiagnosed'", c.OriginalVerdict)
	}
	if !c.CorrectedVerdict.Valid || c.CorrectedVerdict.String != "real root cause" {
		t.Errorf("corrected_verdict = %+v, chcem 'real root cause'", c.CorrectedVerdict)
	}
	if !c.CorrectionText.Valid || c.CorrectionText.String != "preklep v logu" {
		t.Errorf("correction_text = %+v, chcem 'preklep v logu'", c.CorrectionText)
	}
	if c.CreatedBy != "oper@x" {
		t.Errorf("created_by = %q, chcem 'oper@x'", c.CreatedBy)
	}
	if string(c.Evidence) != `{"a":1}` {
		t.Errorf("evidence = %s, chcem surové bajty", c.Evidence)
	}
}

// TestFeedbackRecordIncorrectChainFailNullSignature — incorrect, reťazec neprístupný
// (investigácia/cluster) → correction riadok sa VŽDY zapisuje (signál sa nestratí)
// s pattern_signature=NULL a category=NULL; návrat nil (200, nie 500).
func TestFeedbackRecordIncorrectChainFailNullSignature(t *testing.T) {
	ctx := context.Background()
	invID := store.NewID()
	fb := &fakeFeedbackRepository{}
	cm := &recordingCorrectionMemory{}
	repos := store.Repos{
		Feedback:         fb,
		KnownPatterns:    newRecordingKnownPatterns(),
		CorrectionMemory: cm,
		Investigations:   &stubInvestigations{err: store.ErrNotFound}, // chain nedostupný
		Reports:          &stubReports{err: store.ErrNotFound},
		Problems:         newFakeProblems(),
		Clusters:         newFakeClusters(),
	}
	adapter, _ := newFeedbackAdapter(repos)
	req := api.FeedbackRequest{
		InvestigationID: invID.String(), Subject: "oper@x", Rating: "incorrect",
		CorrectedRootCause: "oprava", Note: "poznámka",
	}
	if err := adapter.Record(ctx, req); err != nil {
		t.Fatalf("incorrect s chain-fail sa NEMÁ surfíť ako 500 (correction sa vždy zapisuje): %+v", err)
	}
	got := cm.created()
	if len(got) != 1 {
		t.Fatalf("correction sa musí zapísať vždy, count = %d, chcem 1", len(got))
	}
	c := got0c(got)
	if c.InvestigationID != invID {
		t.Errorf("investigation_id = %s, chcem %s (E-08 identita)", c.InvestigationID, invID)
	}
	if c.PatternSignature.Valid {
		t.Errorf("chain-fail → pattern_signature musí byť NULL, dostali sme %+v", c.PatternSignature)
	}
	if c.Category.Valid {
		t.Errorf("chain-fail → category musí byť NULL, dostali sme %+v", c.Category)
	}
	if c.OriginalVerdict.Valid {
		t.Errorf("chain-fail → original_verdict musí byť NULL, dostali sme %+v", c.OriginalVerdict)
	}
}

// ---- S3/S4 linkage: partial → čistý no-op --------------------------------------

// TestFeedbackRecordPartialNoOp — partial → ani known_pattern, ani correction zápis
// (dokumentovaný čistý skip, frozen_spec: „partial → clean, documented skip").
func TestFeedbackRecordPartialNoOp(t *testing.T) {
	ctx := context.Background()
	repos, invID, _, _ := seedConfirmedChain("net", "fp-z", "ok")
	adapter, _ := newFeedbackAdapter(repos)
	if err := adapter.Record(ctx, api.FeedbackRequest{InvestigationID: invID.String(), Subject: "oper@x", Rating: "partial"}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if n := len(repos.KnownPatterns.(*recordingKnownPatterns).created()); n != 0 {
		t.Errorf("partial → known_pattern Create = %d, chcem 0", n)
	}
	if n := len(repos.CorrectionMemory.(*recordingCorrectionMemory).created()); n != 0 {
		t.Errorf("partial → correction_memory Create = %d, chcem 0", n)
	}
}

func got0(ps []store.KnownPattern) store.KnownPattern { return ps[0] }
func got0c(cs []store.CorrectionMemory) store.CorrectionMemory {
	return cs[0]
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
