package agentloop

// closure_repair_test.go — unit testy closing checklistu
// undecided detector (status ∉ {ACTIVE, PROVEN, ELIMINATED} po normalizácii),
// didaktický render (lead s počtom, bounded zoznam 20, truncate 160, tri legálne
// pohyby, resubmit, honesty klauzula) a closure repair state cap.
//

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// TestClosureUndecidedStatusTable — (status, payload má PROVEN?) → undecided?
// Matrica (D1): ACTIVE a off-vocab/prázdny status sú rivali len keď
// payload nesie PROVEN; explicitné non-survivor statusy (UNRESOLVED/ABANDONED/
// REJECTED_CLAIM) a PROVEN/ELIMINATED sú rozhodnuté vždy.
func TestClosureUndecidedStatusTable(t *testing.T) {
	for _, tc := range closureUndecidedCases() {
		t.Run(tc.name(), func(t *testing.T) {
			runUndecidedCase(t, tc)
		})
	}
}

// closureUndecidedCase — jeden riadok tabuľky detectoru: status + prítomnosť
// PROVEN hypotézy v payloade.
type closureUndecidedCase struct {
	status    string
	hasProven bool
	want      bool
}

// name — unikátny názov subtestu (ten istý status sa testuje s/bez PROVEN).
func (c closureUndecidedCase) name() string {
	return fmt.Sprintf("%s/proven=%t", c.status, c.hasProven)
}

// closureUndecidedCases — rozhodnuté statusy (s aj bez PROVEN) + rival triedy
// ACTIVE a off-vocab/prázdny status, obe gated na PROVEN v payloade.
func closureUndecidedCases() []closureUndecidedCase {
	return []closureUndecidedCase{
		{StatusActive, true, true},
		{StatusActive, false, false},
		{"survived", true, true}, // Q7 dialekt → ACTIVE
		{StatusProven, true, false},
		{"ELIMINATED", true, false},
		{"eliminated_all", true, false},
		{StatusUnresolved, true, false}, // explicitný non-survivor = rozhodnuté
		{StatusAbandoned, true, false},
		{StatusRejectedClaim, true, false},
		{"candidate", true, true},   // off-vocab → known=false = rival
		{"candidate", false, false}, // bez PROVEN = poctivé UNPROVEN
		{"", true, true},            // prázdny status = rival pri PROVEN
		{"", false, false},
	}
}

// runUndecidedCase — payload s PROVEN (+ rival so statusom z tabuľky) alebo bez
// neho; počet nerozhodnutých musí sedieť.
func runUndecidedCase(t *testing.T, tc closureUndecidedCase) {
	t.Helper()
	payload := []Hypothesis{
		{ID: "h-0", Text: "proven cause", Status: StatusProven},
		{ID: "h-1", Text: "rival", Status: tc.status},
	}
	if !tc.hasProven {
		payload = payload[1:]
	}
	got := undecidedHypotheses(payload)
	wantLen := 0
	if tc.want {
		wantLen = 1
	}
	if len(got) != wantLen {
		t.Fatalf("status %q (hasProven=%t): undecided = %d, chcem %d", tc.status, tc.hasProven, len(got), wantLen)
	}
}

// TestClosureUndecidedPreservesIdentity — detector nesie pôvodné polia
// (Text/ID/Status) bez mutácie; poradie zostáva poradie reportu. Payload nesie
// PROVEN, takže ACTIVE rival je pod #335 rival.
func TestClosureUndecidedPreservesIdentity(t *testing.T) {
	hyps := []Hypothesis{
		{ID: "h-1", Text: "proven cause", Status: StatusProven},
		{ID: "h-2", Text: "rival A", Status: "candidate", EliminatedBy: []string{"ev-9"}},
		{ID: "h-3", Text: "rival B", Status: StatusActive},
	}
	got := undecidedHypotheses(hyps)
	if len(got) != 2 {
		t.Fatalf("undecided = %d, chcem 2", len(got))
	}
	if got[0].ID != "h-2" || got[0].Text != "rival A" || got[0].Status != "candidate" {
		t.Fatalf("got[0] = %+v, chcem h-2/rival A/candidate", got[0])
	}
	if len(got[0].EliminatedBy) != 1 || got[0].EliminatedBy[0] != "ev-9" {
		t.Fatalf("got[0].EliminatedBy = %v, chcem [ev-9]", got[0].EliminatedBy)
	}
	if got[1].ID != "h-3" {
		t.Fatalf("got[1].ID = %q, chcem h-3", got[1].ID)
	}
}

// TestClosureRenderLeadAndItems — lead veta nesie počet, každý item menuje
// hypotheses[i], text a RAW status (model musí vidieť, čo doplnil).
func TestClosureRenderLeadAndItems(t *testing.T) {
	undecided := []Hypothesis{
		{ID: "h-2", Text: "DNS failure", Status: "candidate"},
		{ID: "h-4", Text: "cert expiry", Status: StatusUnresolved},
	}
	out := renderClosureRepairInstruction(undecided)
	for _, want := range []string{
		closureRepairInstructionLead,
		"2 hypothesis",
		`hypotheses[0] "DNS failure"`,
		`hypotheses[1] "cert expiry"`,
		`status: "candidate"`,
		`status: "UNRESOLVED"`, // RAW echo, nie normalizovaný slovník
		"id: h-2",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("render neobsahuje %q\n---\n%s", want, out)
		}
	}
}

// TestClosureRenderBoundsItems — >20 položiek: zvyšok sa zbalí do "... and N more".
func TestClosureRenderBoundsItems(t *testing.T) {
	undecided := closureManyUndecided(23)
	out := renderClosureRepairInstruction(undecided)
	if !strings.Contains(out, "... and 3 more") {
		t.Fatalf("render neobsahuje bounded zvyšok\n---\n%s", out)
	}
	if strings.Contains(out, "rival-22") {
		t.Fatalf("render menuje položku nad strop 20\n---\n%s", out)
	}
	if !strings.Contains(out, "rival-19") {
		t.Fatal("render nemá poslednú povolenú položku rival-19")
	}
}

// closureManyUndecided — n nerozhodnutých hypotéz (bounded render test).
func closureManyUndecided(n int) []Hypothesis {
	out := make([]Hypothesis, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Hypothesis{Text: "rival-" + strconv.Itoa(i), Status: "candidate"})
	}
	return out
}

// TestClosureRenderTruncatesLongText — text >160 znakov sa skráti (bounded prompt).
func TestClosureRenderTruncatesLongText(t *testing.T) {
	long := strings.Repeat("x", 200) + "TAIL-MARKER"
	out := renderClosureRepairInstruction([]Hypothesis{{Text: long, Status: "candidate"}})
	if strings.Contains(out, "TAIL-MARKER") {
		t.Fatalf("render neobsahuje truncate (tail marker ostal)\n---\n%s", out)
	}
	if !strings.Contains(out, "[excerpt truncated]") {
		t.Fatalf("render nemá truncate marker\n---\n%s", out)
	}
}

// TestClosureRenderLegalMovesAndHonesty — dva legálne pohyby (#335: eliminate
// s eliminated_by + verifiable counter-evidence, merge do dokázanej hypotézy),
// resubmit final_report a honesty klauzula (exhaustion → accepted as-is
// s poctivým downgrade, nie gumička).
func TestClosureRenderLegalMovesAndHonesty(t *testing.T) {
	out := renderClosureRepairInstruction([]Hypothesis{{Text: "rival", Status: "candidate"}})
	for _, want := range closureLegalMoveFragments() {
		if !strings.Contains(out, want) {
			t.Fatalf("render neobsahuje %q\n---\n%s", want, out)
		}
	}
}

// closureLegalMoveFragments — kontraktné fragmenty legal moves + honesty časti.
func closureLegalMoveFragments() []string {
	return []string{
		"legal moves (pick one per hypothesis)",
		`eliminate it`,
		`eliminated_by`,
		`evidence ids`,
		"verifiable counter-evidence",
		"merge into the proven hypothesis",
		`resubmit final_report`,
		"not a decision",
		"accepted as-is",
		"downgraded",
		"rubber-stamped",
	}
}

// TestClosureRenderEntriesUseReportIndexes — S2 wiring: entries nesú PÔVODNÝ
// index z reportu (hypotéza #2 nerozhodnutá pri #0 PROVEN musí byť označená
// hypotheses[2]), inak by didaktický turn mieril na nesprávnu hypotézu.
func TestClosureRenderEntriesUseReportIndexes(t *testing.T) {
	hyps := []Hypothesis{
		{ID: "h-0", Text: "proven", Status: StatusProven},
		{ID: "h-1", Text: "eliminated", Status: "ELIMINATED"},
		{ID: "h-2", Text: "open rival", Status: "candidate"},
	}
	out := renderClosureRepairEntries(undecidedHypothesisEntries(hyps))
	if !strings.Contains(out, `hypotheses[2] "open rival"`) {
		t.Fatalf("render nemá pôvodný index hypotheses[2]\n---\n%s", out)
	}
	if !strings.Contains(out, "1 hypothesis") {
		t.Fatalf("lead nemá počet 1\n---\n%s", out)
	}
}

// TestClosureRepairStateCap — rounds < max = repair povolený; po max kolách nie.
func TestClosureRepairStateCap(t *testing.T) {
	st := newClosureRepairState(2)
	if !st.canRepair() {
		t.Fatal("čerstvý state nemá canRepair")
	}
	st.recordRound()
	if !st.canRepair() {
		t.Fatal("po 1/2 kolách canRepair = false")
	}
	st.recordRound()
	if st.canRepair() {
		t.Fatal("po 2/2 kolách canRepair = true (cap porušený)")
	}
	zero := newClosureRepairState(0)
	if zero.canRepair() {
		t.Fatal("max=0 nesmie povoliť repair")
	}
}

// TestClosureRecorderNilSafe — nil seam = no-op (beh bez metriky byte-identický);
// nil-safe helpers držia všetky vetvy, S2 metódy na *AgentLoop len delegujú.
func TestClosureRecorderNilSafe(t *testing.T) {
	ctx := context.Background()
	recordClosureRepairRound(ctx, nil, 3)
	recordClosureRepairSuccess(ctx, nil)
	recordHypothesesUndecidedAtFinal(ctx, nil, 2)
	rec := &fakeClosureRepairRecorder{}
	recordClosureRepairRound(ctx, rec, 4)
	recordClosureRepairSuccess(ctx, rec)
	recordHypothesesUndecidedAtFinal(ctx, rec, 5)
	if rec.roundUndecided != 4 || rec.successes != 1 || rec.undecidedAtFinal != 5 {
		t.Fatalf("recorder = %+v, chcem round=4 success=1 final=5", rec)
	}
}

// fakeClosureRepairRecorder — testovací seam (bez telemetry importu).
type fakeClosureRepairRecorder struct {
	roundUndecided   int
	rounds           int
	successes        int
	undecidedAtFinal int
}

func (f *fakeClosureRepairRecorder) RecordClosureRepairRound(_ context.Context, undecidedCount int) {
	f.rounds++
	f.roundUndecided = undecidedCount
}

func (f *fakeClosureRepairRecorder) RecordClosureRepairSuccess(_ context.Context) { f.successes++ }

func (f *fakeClosureRepairRecorder) RecordHypothesesUndecidedAtFinal(_ context.Context, count int) {
	f.undecidedAtFinal = count
}

// TestClosureRenderTargetMoveWording — C3: legal moves nesmú ponúkať
// promote na ACTIVE (ACTIVE rival drží downgrade, keď v reporte chýba PROVEN);
// cieľové znenie = eliminate s overiteľným protidôkazom alebo merge do dokázanej
// hypotézy. Pinuje C3 fragmenty (render v S2 ich musí niesť verbatim) a zakazuje
// zrušený promote pohyb.
func TestClosureRenderTargetMoveWording(t *testing.T) {
	out := renderClosureRepairInstruction([]Hypothesis{{Text: "rival", Status: "candidate"}})
	assertClosureRenderContains(t, out, closureTargetLegalMoveFragments())
	assertClosureRenderOmits(t, out, closureDroppedMoveFragments())
}

// assertClosureRenderContains — každý cieľový fragment musí v renderi byť.
func assertClosureRenderContains(t *testing.T, out string, fragments []string) {
	t.Helper()
	for _, want := range fragments {
		if !strings.Contains(out, want) {
			t.Fatalf("render neobsahuje %q\n---\n%s", want, out)
		}
	}
}

// assertClosureRenderOmits — zrušený pohyb nesmie v renderi zostať.
func assertClosureRenderOmits(t *testing.T, out string, fragments []string) {
	t.Helper()
	for _, banned := range fragments {
		if strings.Contains(out, banned) {
			t.Fatalf("render stále obsahuje zrušený pohyb %q\n---\n%s", banned, out)
		}
	}
}

// closureTargetLegalMoveFragments — kontrakt #335 (C3): eliminate s overiteľným
// protidôkazom a merge do dokázanej hypotézy.
func closureTargetLegalMoveFragments() []string {
	return []string{
		"eliminate it",
		"verifiable counter-evidence",
		"merge into the proven hypothesis",
	}
}

// closureDroppedMoveFragments — zrušené znenie (#335): promote na ACTIVE už nie
// je legálny pohyb (ACTIVE nikdy neuzatvára rivala voči dokázanej príčine).
func closureDroppedMoveFragments() []string {
	return []string{
		"promote it to active",
		`status "active"`,
		"promote to active",
	}
}

// TestClosureRenderDeclaredOnlyEntry — run-state rival (nález deklarovaný počas
// behu, chýbajúci v reporte) sa renderuje odlišne: bounded text + marker, žiadny
// index hypotheses[i] a žiadny status (nemá ich).
func TestClosureRenderDeclaredOnlyEntry(t *testing.T) {
	entries := []closureRepairEntry{{
		Hypothesis:   Hypothesis{Text: "tls handshake reset observed"},
		DeclaredOnly: true,
	}}
	out := renderClosureRepairEntries(entries)
	if !strings.Contains(out, "tls handshake reset observed") {
		t.Fatalf("render nemenuje run-state rivala\n---\n%s", out)
	}
	if !strings.Contains(out, closureRepairDeclaredOnlyMarker) {
		t.Fatalf("render nemá marker %q\n---\n%s", closureRepairDeclaredOnlyMarker, out)
	}
	line := closureRepairEntryLine(entries[0])
	for _, banned := range []string{"hypotheses[", "status:"} {
		if strings.Contains(line, banned) {
			t.Fatalf("declaredOnly riadok nesie %q (nemá index ani status): %s", banned, line)
		}
	}
}

// TestClosureRepairRivalsUnion — payload ∪ run-state (D2): nález s textom
// zhodným s payloadom sa nezdvojí, nález mimo payloadu je declaredOnly, prázdny
// nález sa preskočí, bez PROVEN v payloade nie sú žiadni rivali (D3) a nil
// findings pointer je nil-safe.
func TestClosureRepairRivalsUnion(t *testing.T) {
	findings := []string{"TLS reset observed", "dns failure on node-3", "   "}
	hyps := []Hypothesis{
		{ID: "h1", Text: "stale cache entry", Status: StatusProven},
		{ID: "h2", Text: "dns failure on node-3", Status: "candidate"},
	}
	entries := closureRepairRivals(hyps, &findings)
	if len(entries) != 2 {
		t.Fatalf("entries=%d, chcem 2 (payload rival + 1 declaredOnly): %+v", len(entries), entries)
	}
	if entries[0].DeclaredOnly || entries[0].Index != 1 {
		t.Fatalf("entries[0]=%+v, chcem payload rival s indexom 1", entries[0])
	}
	if !entries[1].DeclaredOnly || entries[1].Hypothesis.Text != "TLS reset observed" {
		t.Fatalf("entries[1]=%+v, chcem declaredOnly nález z behu", entries[1])
	}
	noProven := []Hypothesis{{Text: "dns failure on node-3", Status: StatusActive}}
	if got := closureRepairRivals(noProven, &findings); len(got) != 0 {
		t.Fatalf("bez PROVEN entries=%d, chcem 0 (D3)", len(got))
	}
	if got := closureRepairRivals(hyps, nil); len(got) != 1 {
		t.Fatalf("nil findings entries=%d, chcem 1 (payload rival)", len(got))
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
