package main

// investigate_adapters_seed_test.go — testy pre RC-A fix
// investigationExecutor.seedClusterContext + Run wiring EvidenceHint
// first-non-empty. DVE vrstvy, rovnako ako zvyšok cmd balíka:
//
//   - ČISTÉ (bez DB) testy nad mäkkými fake repo (rovnaký precedens ako
//     investigate_adapters_correction_test.go / investigate_adapters_test.go):
//     guarding (nil repo / blank / neplatné UUID), no-op bez clusteru, seed
//     riadkov (Tool/UUID/hash/JSONB/hint/cap), dedup reuse, size-guard a
//     Run-wiring first-non-empty (offline scripted LLM, pozorovaný cez
//     side-effect na evidence fake). Bežia VŽDY — sú súčasťou default
//     `go test -race ./...`.
//   - DB-gated test nad reálnym Postgresom (testcontainers, rovnaký harness
//     ako feedback_e2e_test.go / funnel_golden_db_test.go: goldenDBSkipReason
//     + startGoldenSchema + store.NewRepos): dokazuje to, čo faky nemôžu —
//     reálny INSERT seed riadkov do E-05 (JSONB validný, DDL CHECK
//     ≤ 16777216 neporušený, result_hash perzistentný), idempotentnú reuse
//     cestu a size-guard riadok vložený bez CHECK violácie. Skip bez Dockera.
//
// DSN sa nikde nevypisuje (AGENTS.md). Run wiring sa overuje na najmenšom
// pozorovateľnom seame (side-effect exec.Run na evidence repo), lebo Run nie
// je rozsekateľný bez celého agentloopu — constraint zakazuje produkčný refactor.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- mäkké fakes store repo (len cesty, ktoré seedClusterContext/Run volá) --

// seedFakeEvidence — EvidenceRepository: Create zaznamená KAŽDÝ riadok
// (seed testy počítajú riadky a asertujú ich obsah); ListByInvestigation vráti
// listRows keď nastavené (dedup reuse scéna), inak doteraz vytvorené riadky.
// Get/MaterializeExcerpts/... implementované, aby agentloop v Run wiring teste
// nenarazil na embed-nil panic (EvidenceFetcher/ReportSink ich volajú).
type seedFakeEvidence struct {
	created   []store.Evidence
	listRows  []store.Evidence // predom napísané riadky (dedup reuse scéna)
	listErr   error
	createErr error
}

func (f *seedFakeEvidence) Create(_ context.Context, ev store.Evidence) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.created = append(f.created, ev)
	return nil
}

func (f *seedFakeEvidence) Get(_ context.Context, id pgtype.UUID) (store.Evidence, error) {
	all := f.rows()
	for _, ev := range all {
		if ev.ID == id {
			return ev, nil
		}
	}
	return store.Evidence{}, store.ErrNotFound
}

func (f *seedFakeEvidence) ListByInvestigation(_ context.Context, _ pgtype.UUID) ([]store.Evidence, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.rows(), nil
}

func (f *seedFakeEvidence) Delete(context.Context, pgtype.UUID) error { return nil }

func (f *seedFakeEvidence) DeleteOlderThan(context.Context, time.Time, int32) (int64, error) {
	return 0, nil
}

func (f *seedFakeEvidence) MaterializeExcerpts(context.Context, pgtype.UUID) (bool, error) {
	return true, nil
}

func (f *seedFakeEvidence) rows() []store.Evidence {
	if f.listRows != nil {
		return f.listRows
	}
	return f.created
}

// seededCreated — vytvorené riadky s Tool == cluster_context_seed (počet a
// obsah seednutých riadkov; ostatné Tooly ignorujeme).
func (f *seedFakeEvidence) seededCreated() []store.Evidence {
	var out []store.Evidence
	for _, ev := range f.created {
		if ev.Tool == clusterContextSeedTool {
			out = append(out, ev)
		}
	}
	return out
}

// seedFakeClusters — ClusterRepository: Get (cluster) + ListMembers (členovia).
type seedFakeClusters struct {
	store.ClusterRepository
	cluster store.ProblemCluster
	getErr  error
	members []store.ClusterMember
	listErr error
}

func (f *seedFakeClusters) Get(_ context.Context, _ pgtype.UUID) (store.ProblemCluster, error) {
	if f.getErr != nil {
		return store.ProblemCluster{}, f.getErr
	}
	return f.cluster, nil
}

func (f *seedFakeClusters) ListMembers(_ context.Context, _ pgtype.UUID) ([]store.ClusterMember, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.members, nil
}

// seedFakeProblems — ProblemRepository: Get (podľa member id). Neznáme id →
// ErrNotFound (soft-fail per member v produkcii).
type seedFakeProblems struct {
	store.ProblemRepository
	byID   map[string]store.ProblemInstance
	getErr error
}

func (f *seedFakeProblems) Get(_ context.Context, id pgtype.UUID) (store.ProblemInstance, error) {
	if f.getErr != nil {
		return store.ProblemInstance{}, f.getErr
	}
	if p, ok := f.byID[id.String()]; ok {
		return p, nil
	}
	return store.ProblemInstance{}, store.ErrNotFound
}

// seedFakeEvents — EventRepository: len LatestByFingerprint (finding text
// lookup, requirement). Embed store.EventRepository (nil) — seed cesta
// volá iba LatestByFingerprint; ostatné metódy by mali ostať nedotknuté.
// Semantika zrkadlí store dopyt: najnovší podľa ts (zhoda → väčšie UUID id;
// ORDER BY ts DESC, id DESC), neznámy fingerprint → ErrNotFound.
type seedFakeEvents struct {
	store.EventRepository
	byFingerprint map[string][]store.OrbitEvent
	queryErr      error
}

func (f *seedFakeEvents) LatestByFingerprint(_ context.Context, fingerprint string) (store.OrbitEvent, error) {
	if f.queryErr != nil {
		return store.OrbitEvent{}, f.queryErr
	}
	evs := f.byFingerprint[fingerprint]
	if len(evs) == 0 {
		return store.OrbitEvent{}, store.ErrNotFound
	}
	latest := evs[0]
	for _, ev := range evs[1:] {
		if ev.Ts.After(latest.Ts) ||
			(ev.Ts.Equal(latest.Ts) && ev.ID.String() > latest.ID.String()) {
			latest = ev
		}
	}
	return latest, nil
}

// --- helpery ---------------------------------------------------------------

func seedMustUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	u, err := store.ParseUUID(s)
	if err != nil {
		t.Fatalf("seedMustUUID %q: %v", s, err)
	}
	return u
}

// seedProblem — ProblemInstance fixtúra s krátkym fingerprintom (label = fp,
// pod 40 runeov → truncateSeedLabel je identita).
func seedProblem(fp string, anchors []byte) store.ProblemInstance {
	now := time.Date(2026, 10, 6, 0, 0, 0, 0, time.UTC)
	return store.ProblemInstance{
		ID: store.NewID(), Fingerprint: fp, State: "active",
		FirstSeen: now, LastSeen: now, RecurrenceCount: 3,
		SeverityMedian: store.Text("high"), Anchors: anchors,
	}
}

// seedExec — executor len s repo Needs pre seedClusterContext (log nil →
// warn cesta nepovinná).
func seedExec(ev *seedFakeEvidence, cl *seedFakeClusters, pr *seedFakeProblems) *investigationExecutor {
	return &investigationExecutor{repos: store.Repos{Evidence: ev, Clusters: cl, Problems: pr}}
}

func inputFor(invID, clusterID string) investigate.ExecutionInput {
	return investigate.ExecutionInput{InvestigationID: invID, ClusterID: clusterID, Attempt: 1}
}

// seedOrbitLine — minimálny orbit log riadok s findings (tvar parseCtx,
// parser.go:51-66: context.findings[]{severity,description,evidence}).
func seedOrbitLine(findings ...map[string]string) []byte {
	fs := make([]map[string]string, 0, len(findings))
	fs = append(fs, findings...)
	raw, err := json.Marshal(map[string]any{
		"timestamp": "2026-10-16T05:54:27Z",
		"level":     "error",
		"logger":    "orbit.flows.loki_app_logs",
		"context": map[string]any{
			"flow":     "loki_app_logs",
			"status":   "anomalies_found",
			"findings": fs,
		},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

// seedRowContent — RawResult → dekódovaná mapa (asserty na kľúče row JSON).
func seedRowContent(t *testing.T, ev store.Evidence) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.RawResult, &m); err != nil {
		t.Fatalf("RawResult nie je JSON objekt: %v\n%s", err, ev.RawResult)
	}
	return m
}

// assertSeedRow — kanonický tvar seed riadku (A2): Tool, nezerne UUID ID,
// viazanie na investigáciu, non-empty ResultHash so "sha256:" predponou,
// JSONB-validný RawResult ≤ strop, Query s prefixom.
//
// expectHashOfRaw: ResultHash == HashEvidence(RawResult) platí LEN pred
// JSONB round-tripom (čistý fake drží presne tie bajty, ktoré sa hashovali).
// Nad DB NIE — Postgres jsonb normalizuje text (medzery/poradie kľúčov),
// preto result_hash viaže kanonické pre-JSONB bajty a nedá sa spätne odvodiť
// z prečítaného raw_result. V DB teste preto len ne-prázdny + prefix.
func assertSeedRow(t *testing.T, ev store.Evidence, expectHashOfRaw bool) {
	t.Helper()
	if ev.Tool != clusterContextSeedTool {
		t.Errorf("Tool = %q, očakávam %q", ev.Tool, clusterContextSeedTool)
	}
	if ev.ID == (pgtype.UUID{}) {
		t.Error("ID je nulové UUID (store.NewID() nevygenerované)")
	}
	if ev.InvestigationID == (pgtype.UUID{}) {
		t.Error("InvestigationID je nulové (väzba na investigáciu chýba)")
	}
	if ev.ResultHash == "" {
		t.Error("ResultHash prázdny (A2: HashEvidence musí sedieť)")
	}
	if !strings.HasPrefix(ev.ResultHash, "sha256:") {
		t.Errorf("ResultHash %q nemá sha256: predponu (HashEvidence formát)", ev.ResultHash)
	}
	if expectHashOfRaw {
		if got, want := ev.ResultHash, agentloop.HashEvidence(ev.RawResult); got != want {
			t.Errorf("ResultHash = %s ≠ HashEvidence(RawResult) = %s (hash/obsah divergujú pred round-tripom)", got, want)
		}
	}
	if !json.Valid(ev.RawResult) {
		t.Errorf("RawResult nie je platné JSON (JSONB by zamietol INSERT): %q", ev.RawResult)
	}
	if len(ev.RawResult) > agentloop.MaxEvidenceRawBytes {
		t.Errorf("RawResult %d bajtov > strop %d (DDL CHECK by zamietol)",
			len(ev.RawResult), agentloop.MaxEvidenceRawBytes)
	}
	// finding_text (requirement) je OPTIONAL: keď je prítomný, musí byť
	// neprázdny string s ≤ maxSeedFindings riadkami, každý ≤ maxSeedFindingBytes
	// bajtov a platné UTF-8 (rune-safe rez — nikdy v strede znaku).
	if ft, ok := seedRowContent(t, ev)["finding_text"]; ok {
		s, isStr := ft.(string)
		if !isStr || s == "" {
			t.Errorf("finding_text = %#v, očakávam neprázdny string", ft)
		} else {
			lines := strings.Split(s, "\n")
			if len(lines) > maxSeedFindings {
				t.Errorf("finding_text riadkov = %d, strop %d", len(lines), maxSeedFindings)
			}
			for i, ln := range lines {
				if len(ln) > maxSeedFindingBytes {
					t.Errorf("finding_text riadok %d: %d bajtov > strop %d", i, len(ln), maxSeedFindingBytes)
				}
				if !utf8.ValidString(ln) {
					t.Errorf("finding_text riadok %d: neplatné UTF-8 (rez v strede runy)", i)
				}
			}
		}
	}
	if !strings.HasPrefix(ev.Query, clusterContextQueryPrefix) {
		t.Errorf("Query %q nezaína prefixom %q", ev.Query, clusterContextQueryPrefix)
	}
}

// --- (a) no-op bez clusterových dát ---------------------------------------

// TestSeedClusterContext_NoClusterData — validné UUID, ale Clusters.Get miss →
// hint "" a NULA evidence zápisov (no-op guarantee, byte-identický prompt).
func TestSeedClusterContext_NoClusterData(t *testing.T) {
	ev := &seedFakeEvidence{}
	cl := &seedFakeClusters{getErr: store.ErrNotFound} // klaster neexistuje
	pr := &seedFakeProblems{byID: map[string]store.ProblemInstance{}}
	e := seedExec(ev, cl, pr)

	got := e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))
	if got != "" {
		t.Fatalf("clusters.Get miss → hint = %q, očakávam \"\" (no-op)", got)
	}
	if n := len(ev.seededCreated()); n != 0 {
		t.Fatalf("seednutých riadkov = %d, očakávam 0 (no-op nesmie písať)", n)
	}
}

// TestSeedClusterContext_ClusterOnlyNoMembers — cluster existuje, ListMembers
// zlyhá → aspoň cluster row (soft-fail len members), hint neprázdny.
func TestSeedClusterContext_ClusterOnlyNoMembers(t *testing.T) {
	ev := &seedFakeEvidence{}
	cl := &seedFakeClusters{
		cluster: store.ProblemCluster{ID: store.NewID(), Category: "dns-fail"},
		listErr: errors.New("members read failed"),
	}
	e := seedExec(ev, cl, &seedFakeProblems{byID: map[string]store.ProblemInstance{}})

	got := e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))
	seeded := ev.seededCreated()
	if len(seeded) != 1 {
		t.Fatalf("riadkov = %d, očakávam 1 (cluster row aj bez members): hint=%q", len(seeded), got)
	}
	assertSeedRow(t, seeded[0], true)
	if !strings.Contains(got, "(cluster_context_seed: dns-fail)") {
		t.Errorf("hint neobsahuje cluster label:\n%s", got)
	}
}

// --- (b) cluster + members → riadky ---------------------------------------

// TestSeedClusterContext_SeedsClusterAndMembers — cluster + 2 členovia → 3
// riadky (1 cluster + 2 members): Tool, UUID, hash, JSONB, hint listuje všetky
// ID v kanonickom formáte `- <id> (cluster_context_seed: <label>)`.
func TestSeedClusterContext_SeedsClusterAndMembers(t *testing.T) {
	m0, m1 := store.NewID(), store.NewID()
	p0 := seedProblem("fp-alpha-0", []byte(`[{"type":"host","value":"node-0"}]`))
	p1 := seedProblem("fp-beta-1", []byte(`[{"type":"svc","value":"api"}]`))
	p0.ID, p1.ID = m0, m1

	ev := &seedFakeEvidence{}
	cl := &seedFakeClusters{
		cluster: store.ProblemCluster{ID: store.NewID(), Category: "dns-fail",
			SharedAnchors: []byte(`[{"type":"host","value":"node-0"}]`)},
		members: []store.ClusterMember{{ProblemInstanceID: m0}, {ProblemInstanceID: m1}},
	}
	pr := &seedFakeProblems{byID: map[string]store.ProblemInstance{m0.String(): p0, m1.String(): p1}}
	e := seedExec(ev, cl, pr)

	invIDStr := store.NewID().String()
	hint := e.seedClusterContext(context.Background(), inputFor(invIDStr, store.NewID().String()))

	seeded := ev.seededCreated()
	if len(seeded) != 3 {
		t.Fatalf("seednutých riadkov = %d, očakávam 3 (1 cluster + 2 members)", len(seeded))
	}
	invID := seedMustUUID(t, invIDStr)
	for _, row := range seeded {
		assertSeedRow(t, row, true)
		if row.InvestigationID != invID {
			t.Errorf("InvestigationID = %s, očakávam väzbu %s", row.InvestigationID, invID)
		}
	}
	// cluster row je prvá (source problem_cluster), members ďalej.
	if !strings.Contains(string(seeded[0].RawResult), "problem_cluster") {
		t.Errorf("prvý riadok nie je cluster row: %s", seeded[0].RawResult)
	}
	for _, row := range seeded[1:] {
		if !strings.Contains(string(row.RawResult), "problem_instance") {
			t.Errorf("member riadok neobsahuje problem_instance: %s", row.RawResult)
		}
	}

	// hint listuje KAŽDÉ seednuté ID v kanonickom formáte.
	if hint == "" {
		t.Fatal("hint prázdny, očakávam ne-prázdny s ID zoznamom")
	}
	for _, row := range seeded {
		label := strings.TrimPrefix(row.Query, clusterContextQueryPrefix)
		want := "- " + row.ID.String() + " (" + clusterContextSeedTool + ": " + label + ")"
		if !strings.Contains(hint, want) {
			t.Errorf("hint neobsahuje %q:\n%s", want, hint)
		}
	}
	// skeleton m3EvidenceHint: refetch inštrukcia + MANDATORY claims blok.
	for _, sk := range []string{"refetch_evidence", "Available evidence_ids:", "MANDATORY"} {
		if !strings.Contains(hint, sk) {
			t.Errorf("hint neobsahuje skeleton marker %q:\n%s", sk, hint)
		}
	}
}

// TestSeedClusterContext_MemberCap — 6 členov → max 4 member rows (celkovo
// 5 = 1 cluster + 4), strop maxClusterContextMembers drží.
func TestSeedClusterContext_MemberCap(t *testing.T) {
	var members []store.ClusterMember
	byID := map[string]store.ProblemInstance{}
	for i := 0; i < 6; i++ {
		id := store.NewID()
		p := seedProblem("fp"+string(rune('a'+i)), []byte(`[]`))
		p.ID = id
		members = append(members, store.ClusterMember{ProblemInstanceID: id})
		byID[id.String()] = p
	}
	ev := &seedFakeEvidence{}
	cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "cap"}, members: members}
	e := seedExec(ev, cl, &seedFakeProblems{byID: byID})

	e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))

	seeded := ev.seededCreated()
	want := 1 + maxClusterContextMembers // cluster + strop members
	if len(seeded) != want {
		t.Fatalf("riadkov = %d, očakávam %d (strop %d members + cluster)", len(seeded), want, maxClusterContextMembers)
	}
}

// --- (c) idempotencia / retry reuse ---------------------------------------

// TestSeedClusterContext_ReuseNoWrites — ListByInvestigation už obsahuje
// seednuté riadky (attempt>1) → druý beh: NULA nových zápisov, hint listuje
// tie isté ID.
func TestSeedClusterContext_ReuseNoWrites(t *testing.T) {
	idA, idB := store.NewID(), store.NewID()
	existing := []store.Evidence{
		{ID: idA, Tool: clusterContextSeedTool, Query: clusterContextQueryPrefix + "dns-fail"},
		{ID: idB, Tool: clusterContextSeedTool, Query: clusterContextQueryPrefix + "fp-alpha-0"},
		{ID: store.NewID(), Tool: "loki_query", Query: "unrelated"}, // nie seed → ignore
	}
	ev := &seedFakeEvidence{listRows: existing}
	// Clusters/Problems nastavené s dátami — REUSE ich nesmie čítať/seednúť.
	cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "dns-fail"},
		members: []store.ClusterMember{{ProblemInstanceID: store.NewID()}}}
	e := seedExec(ev, cl, &seedFakeProblems{byID: map[string]store.ProblemInstance{}})

	hint := e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))

	if n := len(ev.created); n != 0 {
		t.Fatalf("nových Create = %d, očakávam 0 (reuse cesta nesmie písať)", n)
	}
	if hint == "" {
		t.Fatal("hint prázdny, očakávam reuse hint z existujúcich ID")
	}
	if !strings.Contains(hint, idA.String()) || !strings.Contains(hint, idB.String()) {
		t.Errorf("hint neobsahuje reuse ID:\n%s", hint)
	}
	if strings.Contains(hint, "unrelated") {
		t.Errorf("hint chứa ne-seed riadok (filter Tool zlyhal):\n%s", hint)
	}
}

// TestSeedClusterContext_ListErrNoWrites — dedup čítanie zlyhá → no-op (neriskujeme
// duplicitné zápisy), žiadne Create.
func TestSeedClusterContext_ListErrNoWrites(t *testing.T) {
	ev := &seedFakeEvidence{listErr: errors.New("db down")}
	cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "x"}}
	e := seedExec(ev, cl, &seedFakeProblems{byID: map[string]store.ProblemInstance{}})

	if got := e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String())); got != "" {
		t.Fatalf("ListByInvestigation chyba → hint %q, očakávam \"\"", got)
	}
	if n := len(ev.created); n != 0 {
		t.Fatalf("nových Create = %d, očakávam 0 (read-fail → no-write)", n)
	}
}

// --- fast unit guardy (žiadne DB, žiadny LLM) ------------------------------

// TestSeedClusterContext_Guards — ktorákoľvek vstupná podmienka zlyhá → ""
// (nil Evidence/Clusters/Problems, blank/neplatné UUID).
func TestSeedClusterContext_Guards(t *testing.T) {
	valid := store.NewID().String()
	p := &seedFakeProblems{byID: map[string]store.ProblemInstance{}}
	c := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "x"}}

	cases := []struct {
		name string
		e    *investigationExecutor
		in   investigate.ExecutionInput
	}{
		{"nil Evidence", &investigationExecutor{repos: store.Repos{Clusters: c, Problems: p}}, inputFor(valid, valid)},
		{"nil Clusters", &investigationExecutor{repos: store.Repos{Evidence: &seedFakeEvidence{}, Problems: p}}, inputFor(valid, valid)},
		{"nil Problems", &investigationExecutor{repos: store.Repos{Evidence: &seedFakeEvidence{}, Clusters: c}}, inputFor(valid, valid)},
		{"blank investigation", seedExec(&seedFakeEvidence{}, c, p), inputFor("   ", valid)},
		{"blank cluster", seedExec(&seedFakeEvidence{}, c, p), inputFor(valid, "  ")},
		{"invalid investigation", seedExec(&seedFakeEvidence{}, c, p), inputFor("not-a-uuid", valid)},
		{"invalid cluster", seedExec(&seedFakeEvidence{}, c, p), inputFor(valid, "not-a-uuid")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.e.seedClusterContext(context.Background(), tc.in); got != "" {
				t.Fatalf("%s → hint %q, očakávam \"\" (guard)", tc.name, got)
			}
		})
	}
}

// --- (e) size-guard: obrovské anchors -------------------------------------

// hugeAnchorsJSON — platné JSON pole s hodnotou > 16 MiB (000043 guardrail);
// size-guard ho musí vyradiť, inak Create poruší DDL CHECK.
func hugeAnchorsJSON() []byte {
	pad := strings.Repeat("x", agentloop.MaxEvidenceRawBytes+4096)
	b, err := json.Marshal([]map[string]string{{"type": "raw", "value": pad}})
	if err != nil {
		panic(err)
	}
	return b
}

// TestSeedClusterContext_SizeGuardPure — člen s anchors > strop → riadok sa
// SEEDNE BEZ anchors poľa (size-guard ho vyradí), RawResult ≤ strop, JSONB
// validný; finding_text (≤ 801 B) po vyradení anchors OSTÁVA — size-guard
// poradie je „anchors prvý, row posledný" (requirement).
// (DB ekvivalent: TestSeedClusterContextRealDB size-guard vetva.)
func TestSeedClusterContext_SizeGuardPure(t *testing.T) {
	mid := store.NewID()
	p := seedProblem("fp-huge", hugeAnchorsJSON())
	p.ID = mid

	ev := &seedFakeEvidence{}
	cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "big"},
		members: []store.ClusterMember{{ProblemInstanceID: mid}}}
	pr := &seedFakeProblems{byID: map[string]store.ProblemInstance{mid.String(): p}}
	e := seedExec(ev, cl, pr)
	e.repos.Events = &seedFakeEvents{byFingerprint: map[string][]store.OrbitEvent{
		"fp-huge": {{ID: store.NewID(), Ts: time.Now().UTC(), Raw: seedOrbitLine(
			map[string]string{"severity": "critical", "description": "root cause survives anchors drop", "evidence": "host:h"})}},
	}}

	hint := e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))

	if len(hint) == 0 {
		t.Fatal("hint prázdny, očakávam seed aj s orezaným member row")
	}
	seeded := ev.seededCreated()
	if len(seeded) != 2 { // cluster + 1 member (bez anchors)
		t.Fatalf("riadkov = %d, očakávam 2 (cluster + member bez anchors)", len(seeded))
	}
	memberRow := seeded[1]
	assertSeedRow(t, memberRow, true)
	if strings.Contains(string(memberRow.RawResult), `"anchors"`) {
		t.Errorf("member row stále obsahuje oversized anchors kľúč (size-guard neúčinný): %d bajtov", len(memberRow.RawResult))
	}
	// fingerprint (plný) ostáva v content aj po orezaní anchors.
	if !strings.Contains(string(memberRow.RawResult), "fp-huge") {
		t.Errorf("member row stratil fingerprint: %s", memberRow.RawResult)
	}
	// finding_text (≠ anchors) size-guard NEVYHADZUJE — row ho nesie ďalej.
	if ft, ok := seedRowContent(t, memberRow)["finding_text"].(string); !ok || ft != "root cause survives anchors drop — host:h" {
		t.Errorf("finding_text po anchors-drop = %#v, očakávam zachovaný root-cause text", ft)
	}
}

// --- (f) finding text seed riadkov (requirement, CR-187-1 P0) --------

// TestSeedClusterContext_FindingTextFetched — member fingerprint má orbit
// event s findings → member row nesie finding_text (description — evidence);
// STARŠÍ event s iným textom sa ignoruje (najnovší podľa ts vyhráva — fake
// zrkadlí ORDER BY ts DESC). Cluster row finding_text NENESIE (patrí len
// member riadkom).
func TestSeedClusterContext_FindingTextFetched(t *testing.T) {
	mid := store.NewID()
	p := seedProblem("fp-found", []byte(`[]`))
	p.ID = mid
	oldTS := time.Date(2026, 10, 16, 5, 0, 0, 0, time.UTC)
	newTS := oldTS.Add(5 * time.Minute)

	seedEv := &seedFakeEvidence{}
	cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "crd"},
		members: []store.ClusterMember{{ProblemInstanceID: mid}}}
	e := seedExec(seedEv, cl, &seedFakeProblems{byID: map[string]store.ProblemInstance{mid.String(): p}})
	e.repos.Events = &seedFakeEvents{byFingerprint: map[string][]store.OrbitEvent{
		"fp-found": {
			{ID: store.NewID(), Ts: oldTS, Raw: seedOrbitLine(map[string]string{
				"severity": "high", "description": "OLD ROOT CAUSE", "evidence": "old-host"})},
			{ID: store.NewID(), Ts: newTS, Raw: seedOrbitLine(map[string]string{
				"severity": "critical", "description": "CRD VolumeSnapshotClass missing", "evidence": "host:node-1"})},
		},
	}}

	e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))

	seeded := seedEv.seededCreated()
	if len(seeded) != 2 { // cluster + 1 member
		t.Fatalf("riadkov = %d, očakávam 2 (cluster + member)", len(seeded))
	}
	clusterContent := seedRowContent(t, seeded[0])
	if _, ok := clusterContent["finding_text"]; ok {
		t.Error("cluster row nesie finding_text (patrí len member riadkom)")
	}
	assertSeedRow(t, seeded[1], true)
	ft, ok := seedRowContent(t, seeded[1])["finding_text"].(string)
	if !ok {
		t.Fatal("member row nemá finding_text (event s findings existuje)")
	}
	if want := "CRD VolumeSnapshotClass missing — host:node-1"; ft != want {
		t.Errorf("finding_text = %q, očakávam %q", ft, want)
	}
	if strings.Contains(ft, "OLD ROOT CAUSE") {
		t.Errorf("finding_text nesie STARŠÍ event (latest-wins zlyhal): %q", ft)
	}
}

// TestSeedClusterContext_FindingTextAbsent — žiadny event / _unparsed_line
// salvage / findings prázdne / query chyba → finding_text sa VYNECHÁ, seed
// riadok vznikne ďalej (query chyba nesmie zhodiť beh ani seed — degradácia,
// nie fatal) a tvar row ostáva kanonický (assertSeedRow).
func TestSeedClusterContext_FindingTextAbsent(t *testing.T) {
	cases := []struct {
		name string
		ev   *seedFakeEvents
	}{
		{"žiadny event", &seedFakeEvents{}},
		{"_unparsed_line salvage", &seedFakeEvents{byFingerprint: map[string][]store.OrbitEvent{
			"fp-none": {{ID: store.NewID(), Ts: time.Now().UTC(), Raw: []byte(`{"_unparsed_line":"truncated dump"}`)}},
		}}},
		{"findings prázdne", &seedFakeEvents{byFingerprint: map[string][]store.OrbitEvent{
			"fp-none": {{ID: store.NewID(), Ts: time.Now().UTC(), Raw: seedOrbitLine()}},
		}}},
		{"query chyba", &seedFakeEvents{queryErr: errors.New("db down")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mid := store.NewID()
			p := seedProblem("fp-none", []byte(`[]`))
			p.ID = mid
			seedEv := &seedFakeEvidence{}
			cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "x"},
				members: []store.ClusterMember{{ProblemInstanceID: mid}}}
			e := seedExec(seedEv, cl, &seedFakeProblems{byID: map[string]store.ProblemInstance{mid.String(): p}})
			e.repos.Events = tc.ev

			hint := e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))
			if hint == "" {
				t.Fatal("hint prázdny — seed napriek chýbajúcemu finding textu musí prebehnúť")
			}
			seeded := seedEv.seededCreated()
			if len(seeded) != 2 {
				t.Fatalf("riadkov = %d, očakávam 2 (cluster + member)", len(seeded))
			}
			if _, ok := seedRowContent(t, seeded[1])["finding_text"]; ok {
				t.Errorf("%s: finding_text prítomný, očakávam vynechanie (row ostáva v tvare pred #187)", tc.name)
			}
			assertSeedRow(t, seeded[1], true)
		})
	}
}

// TestSeedClusterContext_FindingTextTruncation — stropy: max 2 findings,
// každý riadok ≤ 400 bajtov so "…" suffixom pri orezaní, multibyte text sa
// reže LEN na rune hranici (nikdy v strede znaku → platné UTF-8).
func TestSeedClusterContext_FindingTextTruncation(t *testing.T) {
	mid := store.NewID()
	p := seedProblem("fp-long", []byte(`[]`))
	p.ID = mid
	longASCII := strings.Repeat("x", 500) // 500 B > 400 → musí sa orezať
	multibyte := strings.Repeat("ž", 300) // 600 B (2 B/runa) → rune-safe rez

	seedEv := &seedFakeEvidence{}
	cl := &seedFakeClusters{cluster: store.ProblemCluster{ID: store.NewID(), Category: "long"},
		members: []store.ClusterMember{{ProblemInstanceID: mid}}}
	e := seedExec(seedEv, cl, &seedFakeProblems{byID: map[string]store.ProblemInstance{mid.String(): p}})
	e.repos.Events = &seedFakeEvents{byFingerprint: map[string][]store.OrbitEvent{
		"fp-long": {{ID: store.NewID(), Ts: time.Now().UTC(), Raw: seedOrbitLine(
			map[string]string{"severity": "high", "description": longASCII, "evidence": "e1"},
			map[string]string{"severity": "high", "description": multibyte, "evidence": "e2"},
			map[string]string{"severity": "low", "description": "TRETÍ FINDING SA NEZMESTÍ", "evidence": "e3"},
		)}},
	}}

	e.seedClusterContext(context.Background(), inputFor(store.NewID().String(), store.NewID().String()))

	seeded := seedEv.seededCreated()
	if len(seeded) != 2 {
		t.Fatalf("riadkov = %d, očakávam 2 (cluster + member)", len(seeded))
	}
	assertSeedRow(t, seeded[1], true) // validuje aj stropy finding_text
	ft, ok := seedRowContent(t, seeded[1])["finding_text"].(string)
	if !ok {
		t.Fatal("finding_text chýba (2 findings s textom existujú)")
	}
	lines := strings.Split(ft, "\n")
	if len(lines) != 2 {
		t.Fatalf("finding_text riadkov = %d, očakávam 2 (strop maxSeedFindings)", len(lines))
	}
	if !strings.HasSuffix(lines[0], seedFindingEllipsis) || len(lines[0]) > maxSeedFindingBytes {
		t.Errorf("riadok 0: očakávam orezanie so suffixom ≤ %d B, got %d B (%q…)", maxSeedFindingBytes, len(lines[0]), lines[0][:20])
	}
	if !strings.HasSuffix(lines[1], seedFindingEllipsis) || len(lines[1]) > maxSeedFindingBytes {
		t.Errorf("riadok 1: očakávam orezanie so suffixom ≤ %d B, got %d B", maxSeedFindingBytes, len(lines[1]))
	}
	if !utf8.ValidString(ft) {
		t.Error("finding_text nie je platné UTF-8 (rez v strede runy)")
	}
	// Multibyte riadok: telo pred suffixom = celé runy "ž" (párny bajtový počet,
	// žiadny iný znak) — dôkaz rune-safe rezu, nie bajtového rozseknutia.
	body1 := strings.TrimSuffix(lines[1], seedFindingEllipsis)
	if len(body1)%2 != 0 || strings.Trim(body1, "ž") != "" {
		t.Errorf("multibyte rez nie je na rune hranici: len=%d", len(body1))
	}
	if strings.Contains(ft, "TRETÍ FINDING") {
		t.Error("tretí finding sa dostal do textu (strop 2 findings zlyhal)")
	}
}

// --- (d) Run wiring: EvidenceHint first-non-empty -------------------------

// TestInvestigationExecutorRunEvidenceHintWiring — najmenší pozorovateľný seam:
// Run side-effect na evidence repo (Run nie je rozsekateľný bez agentloopu,
// constraint zakazuje produkčný refactor). Offline scripted LLM (ct8ScriptedLLM)
// → skript sa vyčerpá, Run vráti Err, ALE seed prebehol/PREBEHOL-NEPREBEHOL
// pred agentloopom:
//   - evidenceHint NASTAVENÝ (override) → first-non-empty vyhráva → seed sa
//     NEVOLÁ → žiadny cluster_context_seed riadok (aj keď cluster s dátami).
//   - evidenceHint PRÁZDNY → seed sa VOLÁ → cluster_context_seed riadky vzniknú.
//
// Dôkaz obojsmerný: wiring robí first-non-empty, nie bezpodmienečné seedovanie.
func TestInvestigationExecutorRunEvidenceHintWiring(t *testing.T) {
	newRunWith := func(t *testing.T, hint string) *seedFakeEvidence {
		t.Helper()
		m := store.NewID()
		p := seedProblem("fp-run", []byte(`[]`))
		p.ID = m
		ev := &seedFakeEvidence{}
		cl := &seedFakeClusters{
			cluster: store.ProblemCluster{ID: store.NewID(), Category: "run-cluster"},
			members: []store.ClusterMember{{ProblemInstanceID: m}},
		}
		exec := &investigationExecutor{
			llm:          &ct8ScriptedLLM{resp: []ct8Resp{{content: `{"action":"plan"}`}}},
			repos:        store.Repos{Evidence: ev, Reports: &fakeReportRepo{}, Clusters: cl, Problems: &seedFakeProblems{byID: map[string]store.ProblemInstance{m.String(): p}}},
			alloc:        newInvestigateSlotAllocator(ct8Cfg(), nil),
			log:          invLogger{log: discardLogger()},
			tokenBudget:  100000,
			chains:       modelconfig.Load(os.LookupEnv).Map(),
			toolRegistry: tools.NewCatalog(),
			evidenceHint: hint,
		}
		// Run musí dostať validné UUID (seed guard); výsledok behu ignorujeme
		// (offline LLM sa vyčerpá → Err, ale seed side-effect už prebehol).
		_ = exec.Run(t.Context(), inputFor(store.NewID().String(), store.NewID().String()))
		return ev
	}

	t.Run("override víťazí, seed sa nevolá", func(t *testing.T) {
		ev := newRunWith(t, "EXPLICIT OVERRIDE HINT")
		if n := len(ev.seededCreated()); n != 0 {
			t.Fatalf("override nastavený → cluster_context_seed riadkov = %d, očakávam 0 (first-non-empty: override vyhráva, seed skip)", n)
		}
	})

	t.Run("prázdny hint → seed prebehne", func(t *testing.T) {
		ev := newRunWith(t, "")
		seeded := ev.seededCreated()
		if len(seeded) == 0 {
			t.Fatal("prázdny hint → cluster_context_seed riadkov = 0, očakávam ≥1 (seed wired do Run)")
		}
		assertSeedRow(t, seeded[0], true)
	})
}

// --- DB-gated: reálny INSERT do E-05 (JSONB/CHECK/hash/idempotencia) --------

// TestSeedClusterContextRealDB — nad reálnym Postgresom (testcontainers, skip
// bez Dockera) dokazuje to, čo faky nemôžu: seednuté riadky REÁLNE vstanú do
// E-05 (JSONB validný, DDL CHECK ≤ 262144 neporušený — riadok s obrovskými
// anchors je vložený bez chybe po orezaní), result_hash je perzistentný,
// dedup reuse nepridá riadky pri druhom behu.
func TestSeedClusterContextRealDB(t *testing.T) {
	if reason := goldenDBSkipReason(context.Background()); reason != "" {
		t.Skipf("reálny store e2e vyžaduje docker: %s", reason)
	}
	pool := startGoldenSchema(t)
	repos := store.NewRepos(pool)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	mkExecutor := func() *investigationExecutor {
		return &investigationExecutor{
			repos: store.Repos{
				Evidence: repos.Evidence, Clusters: repos.Clusters, Problems: repos.Problems,
				Events: repos.Events,
			},
			log: invLogger{log: discardLogger()},
		}
	}
	// seedClusterChain: cluster (category + shared anchors) → N problems → members
	// → investigation (FK). Vráti invID + clusterID reťazce.
	seedChain := func(t *testing.T, category string, anchorsFor func(i int) []byte) (string, string) {
		t.Helper()
		now := time.Now().UTC()
		clusterID, invID := store.NewID(), store.NewID()
		if err := repos.Clusters.Create(ctx, store.ProblemCluster{
			ID: clusterID, Category: category, CreatedAt: now, UpdatedAt: now,
			SharedAnchors: []byte(`[{"type":"host","value":"node-x"}]`),
		}); err != nil {
			t.Fatalf("seed cluster: %v", err)
		}
		n := 2
		for i := 0; i < n; i++ {
			pid := store.NewID()
			if err := repos.Problems.Create(ctx, store.ProblemInstance{
				ID: pid, Fingerprint: category + "-fp-" + string(rune('0'+i)), State: "active",
				FirstSeen: now, LastSeen: now, RecurrenceCount: 1,
				SeverityMedian: store.Text("high"), Anchors: anchorsFor(i),
			}); err != nil {
				t.Fatalf("seed problem: %v", err)
			}
			if err := repos.Clusters.AddMember(ctx, store.ClusterMember{
				ClusterID: clusterID, ProblemInstanceID: pid, MergedAt: now,
			}); err != nil {
				t.Fatalf("seed member: %v", err)
			}
		}
		if err := repos.Investigations.Create(ctx, store.Investigation{
			ID: invID, ProblemClusterID: clusterID, State: "reported", Attempt: 1,
		}); err != nil {
			t.Fatalf("seed investigation: %v", err)
		}
		return invID.String(), clusterID.String()
	}
	smallAnchors := func(int) []byte { return []byte(`[{"type":"host","value":"node-a"}]`) }

	t.Run("b+c: rows land in DB + reuse is idempotent", func(t *testing.T) {
		invIDStr, clusterIDStr := seedChain(t, "dns-fail", smallAnchors)
		invID := seedMustUUID(t, invIDStr)
		e := mkExecutor()

		hint := e.seedClusterContext(ctx, inputFor(invIDStr, clusterIDStr))
		if hint == "" {
			t.Fatal("hint prázdny, očakávam ne-prázdny (reálne dáta)")
		}

		seeded, err := seedRowsOf(ctx, t, repos, invID)
		if err != nil {
			t.Fatalf("ListByInvestigation: %v", err)
		}
		if len(seeded) != 3 { // 1 cluster + 2 members
			t.Fatalf("E-05 seed riadkov = %d, očakávam 3", len(seeded))
		}
		for _, row := range seeded {
			assertSeedRow(t, row, false) // nad DB: jsonb normalizuje text → hash len non-empty+prefix
			if !strings.Contains(hint, row.ID.String()) {
				t.Errorf("hint neobsahuje DB evidence_id %s:\n%s", row.ID.String(), hint)
			}
		}

		// (c) druhý beh (attempt>1) → žiadne nové riadky.
		_ = e.seedClusterContext(ctx, inputFor(invIDStr, clusterIDStr))
		again, err := seedRowsOf(ctx, t, repos, invID)
		if err != nil {
			t.Fatalf("ListByInvestigation 2: %v", err)
		}
		if len(again) != len(seeded) {
			t.Fatalf("po druhom behu riadkov = %d, očakávam %d (idempotencia)", len(again), len(seeded))
		}
	})

	t.Run("b: finding text lands in seeded member row", func(t *testing.T) {
		invIDStr, clusterIDStr := seedChain(t, "finding", smallAnchors)
		invID := seedMustUUID(t, invIDStr)

		// E-01 event pre fingerprint "finding-fp-0" (seedChain konvencia
		// category+"-fp-"+i): najnovší event fingerprintu → member row ponesie
		// jeho finding text (akceptačné kritérium (b) skutočného).
		raw := seedOrbitLine(map[string]string{
			"severity":    "critical",
			"description": "Failed to watch: failed to list *v1.VolumeSnapshotClass",
			"evidence":    "host:node-1",
		})
		if _, err := repos.Events.Create(ctx, store.OrbitEvent{
			ID: store.NewID(), Ts: time.Now().UTC(), Flow: "loki_app_logs", FlowType: "llm",
			Source: "loki", Raw: raw, Fingerprint: "finding-fp-0", Severity: store.Text("critical"),
			DedupHash: "seed-ft-" + store.NewID().String(),
		}); err != nil {
			t.Fatalf("seed orbit event: %v", err)
		}

		e := mkExecutor()
		hint := e.seedClusterContext(ctx, inputFor(invIDStr, clusterIDStr))
		if hint == "" {
			t.Fatal("hint prázdny, očakávam seed riadky")
		}
		seeded, err := seedRowsOf(ctx, t, repos, invID)
		if err != nil {
			t.Fatalf("ListByInvestigation: %v", err)
		}
		var member0, member1 map[string]any
		for _, row := range seeded {
			content := seedRowContent(t, row)
			switch content["fingerprint"] {
			case "finding-fp-0":
				member0 = content
			case "finding-fp-1":
				member1 = content
			}
		}
		if member0 == nil {
			t.Fatal("member row finding-fp-0 sa nenašiel")
		}
		ft, ok := member0["finding_text"].(string)
		if !ok {
			t.Fatal("finding-fp-0 row nemá finding_text (akceptačné kritérium (b) zlyhalo)")
		}
		if !strings.Contains(ft, "Failed to watch: failed to list *v1.VolumeSnapshotClass") {
			t.Errorf("finding_text neobsahuje root-cause vetu: %q", ft)
		}
		if member1 != nil {
			if _, ok := member1["finding_text"]; ok {
				t.Error("member bez eventu nesie finding_text (musí sa vynechať)")
			}
		}
	})

	t.Run("e: huge anchors row inserts without CHECK violation", func(t *testing.T) {
		invIDStr, clusterIDStr := seedChain(t, "huge", func(i int) []byte {
			if i == 0 {
				return hugeAnchorsJSON()
			}
			return []byte(`[]`)
		})
		invID := seedMustUUID(t, invIDStr)
		e := mkExecutor()

		hint := e.seedClusterContext(ctx, inputFor(invIDStr, clusterIDStr))
		if hint == "" {
			t.Fatal("hint prázdny, očakávam seed s orezaným member row")
		}
		seeded, err := seedRowsOf(ctx, t, repos, invID)
		if err != nil {
			t.Fatalf("ListByInvestigation: %v", err)
		}
		// INSERT prebehol (riadky sú v DB → CHECK 262144 NEPORUŠENÝ).
		if len(seeded) != 3 {
			t.Fatalf("riadkov = %d, očakávam 3 (size-guard orezal anchors, nie zahodil riadok)", len(seeded))
		}
		var hugeRow store.Evidence
		found := false
		for _, row := range seeded {
			if strings.Contains(string(row.RawResult), "huge-fp-0") {
				hugeRow, found = row, true
			}
		}
		if !found {
			t.Fatal("size-guard riadok (huge-fp-0) sa nenašiel v E-05")
		}
		if len(hugeRow.RawResult) > 262144 {
			t.Errorf("DB raw_result = %d bajtov > 262144 (CHECK mal zamietnuť — size-guard neúčinný nad DB)", len(hugeRow.RawResult))
		}
		if strings.Contains(string(hugeRow.RawResult), `"anchors"`) {
			t.Error("DB riadok obsahuje oversized anchors kľúč (mal byť orezaný pred INSERT)")
		}
	})
}

// seedRowsOf — E-05 riadky investigácie s Tool == cluster_context_seed.
func seedRowsOf(ctx context.Context, t *testing.T, repos store.Repos, invID pgtype.UUID) ([]store.Evidence, error) {
	t.Helper()
	all, err := repos.Evidence.ListByInvestigation(ctx, invID)
	if err != nil {
		return nil, err
	}
	var out []store.Evidence
	for _, ev := range all {
		if ev.Tool == clusterContextSeedTool {
			out = append(out, ev)
		}
	}
	return out, nil
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
