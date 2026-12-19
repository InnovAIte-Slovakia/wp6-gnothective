package agentloop

// closure_repair_loop_test.go — behavior testy closing checklistu na úrovni
// SLUČKY (S2, AC1–AC4): repair turn pri final_report s nerozhodnutými
// rivalmi, cap vyčerpanie (poctivý downgrade), regresia pre všetky rozhodnuté
// statusy a neprekročiteľná citačná/grounding brána pri eliminácii z repairu.
//
// Harness = loop_test.go (fakeLLM/fakeSink/fakeRecorder, resp, allContents,
// baseInput). Verdikt sa assertuje tou istou survivor aritmetikou, ktorú
// produkcia aplikuje v cmd adaptéri (DeriveSurvivorVerdict nad prijatým
// reportom — in-loop okno bolo zrušené v review finding). Čisto in-memory, žiadne I/O.
//

import (
	"context"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
)

// closureToolCallResp — jeden reálny tool call: beh získa dôkaz ev-1 z fakeRecorder
// (evidence_ids, ktoré repair turn smie citovať ako protidôkaz).
func closureToolCallResp() LLMResponse {
	return resp(`{"action":"tool_call","tool":"loki","args":{"query":"q1"}}`, 5, 5)
}

// closureUndecidedReportResp — final_report s 1 PROVEN hypotézou a 2
// nerozhodnutými rivalmi: status "candidate" (off-vocab → UNRESOLVED) a prázdny
// status. Presne kohorta #334: dôkaz o príčine existuje, rivali nemajú uzavretie.
func closureUndecidedReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"dns failure on node-3","status":"candidate","evidence_ids":[]},`+
		`{"id":"h3","text":"cert expiry in ingress","status":"","evidence_ids":[]}]}}`, 5, 5)
}

// closureRepairedReportResp — final_report po repair turnu: rivali eliminovaní
// protidôkazom, ktorý beh REÁLNE videl (ev-1 z tool callu) → podložené eliminácie.
func closureRepairedReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"dns failure on node-3","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"cache hit observed, dns resolution fine"},`+
		`{"id":"h3","text":"cert expiry in ingress","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"cert valid in stored output"}]}}`, 5, 5)
}

// closureDeclaredOnlyReportResp — AC4: rivali eliminovaní protidôkazom, ktorý beh
// NIKDY nevidel (ev-999 nie je v run evidence ani v root_cause citáciách) —
// declared-only protidôkaz nesmie prejsť citačnou bránou.
func closureDeclaredOnlyReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"dns failure on node-3","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-999"],"elimination_reason":"declared only"},`+
		`{"id":"h3","text":"cert expiry in ingress","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-999"],"elimination_reason":"declared only"}]}}`, 5, 5)
}

// closureAllDecidedReportResp — AC3: všetky statusy ∈ {PROVEN, ELIMINATED}
// (rozhodnuté) a jediný efektívny survivor → checklist nemá čo opravovať a
// verdikt ostáva PROVEN.
func closureAllDecidedReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"dns failure on node-3","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"resolved"},`+
		`{"id":"h3","text":"cert expiry in ingress","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"resolved"}]}}`, 5, 5)
}

// closureActiveReportResp — payload [PROVEN, ACTIVE]: ACTIVE rival už nie je
// rozhodnutý (#335) — fixture pre TestClosureRepairAC1ActiveRival_RepairTurn,
// ktorý vyžaduje repair turn menujúci ACTIVE rivala.
func closureActiveReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"cert expiry in ingress","status":"active","evidence_ids":["ev-1"]}]}}`, 5, 5)
}

// closureRun — spustí beh so skriptovanými odpoveďami; tweak doladí Config
// (recorder, seam). Vracia sink + outcome (llm nesie requesty).
func closureRun(t *testing.T, llm *fakeLLM, tweak func(*Config)) (*fakeSink, investigate.ExecutionOutcome) {
	t.Helper()
	sink := &fakeSink{}
	cfg := Config{
		LLMClient: llm, ToolRunner: &fakeToolRunner{},
		EvidenceRecorder: &fakeRecorder{}, ReportSink: sink,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	return sink, NewAgentLoop(cfg).Run(context.Background(), baseInput())
}

// closureRepairMessage — správa transkriptu, ktorá nesie repair inštrukciu.
func closureRepairMessage(reqs []LLMRequest) (ChatMessage, bool) {
	for _, r := range reqs {
		for _, m := range r.Messages {
			if strings.Contains(m.Content, closureRepairInstructionLead) {
				return m, true
			}
		}
	}
	return ChatMessage{}, false
}

// closureDerivedVerdict — survivor aritmetika nad PRIJATÝM reportom (jeden
// overený dôkaz ev-1; žiadne citácie-failure, absencie, seedy ani tool errory).
func closureDerivedVerdict(rep FinalReport) SurvivorVerdict {
	return DeriveSurvivorVerdict(rep.Hypotheses, map[string]bool{"ev-1": true}, nil, nil, nil, nil, nil)
}

// stubClosureRepairMax — prepíše env seam closureRepairMaxEnvLookup (produkcia =
// os.LookupEnv) na jedno behové kolo; cleanup vráti pôvodný seam.
func stubClosureRepairMax(t *testing.T, raw string) {
	t.Helper()
	orig := closureRepairMaxEnvLookup
	t.Cleanup(func() { closureRepairMaxEnvLookup = orig })
	closureRepairMaxEnvLookup = func(k string) (string, bool) {
		if k == EnvClosureRepairMax {
			return raw, true
		}
		return "", false
	}
}

// sequenceClosureRecorder — stub recordera zachytávajúci PORADIE volaní (round
// vs success vs undecided-at-final) — metrika musí ukázať, že kolo zabralo.
type sequenceClosureRecorder struct {
	events      []string
	rounds      []int
	finalCounts []int
}

func (r *sequenceClosureRecorder) RecordClosureRepairRound(_ context.Context, undecidedCount int) {
	r.events = append(r.events, "round")
	r.rounds = append(r.rounds, undecidedCount)
}

func (r *sequenceClosureRecorder) RecordClosureRepairSuccess(context.Context) {
	r.events = append(r.events, "success")
}

func (r *sequenceClosureRecorder) RecordHypothesesUndecidedAtFinal(_ context.Context, count int) {
	r.events = append(r.events, "final")
	r.finalCounts = append(r.finalCounts, count)
}

// assertClosureInstruction — didaktika ide do TURN správy (user), menuje oboch
// rivalov s PÔVODNÝMI indexmi reportu, ich RAW statusy a legálne pohyby.
func assertClosureInstruction(t *testing.T, msg ChatMessage) {
	t.Helper()
	if msg.Role != roleUser {
		t.Fatalf("repair inštrukcia role=%q, čakám user turn", msg.Role)
	}
	for _, want := range []string{
		closureRepairInstructionLead,
		"dns failure on node-3",
		"cert expiry in ingress",
		`hypotheses[1]`,
		`hypotheses[2]`,
		`status: "candidate"`,
		"status: <none>",
		"legal moves (pick one per hypothesis)",
		`eliminated_by`,
		"resubmit final_report",
	} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("repair inštrukcia neobsahuje %q\n---\n%s", want, msg.Content)
		}
	}
}

// AC1 — repair turn: 1 PROVEN + 2 nerozhodnutí rivali → práve JEDEN turn, model
// rivalov eliminuje s podloženým protidôkazom → report prijatý a survivor
// aritmetika vráti PROVEN (efektívny survivor 1, žiadna nepodložená eliminácia).
func TestClosureRepairAC1_RepairTurnThenProven(t *testing.T) {
	rec := &sequenceClosureRecorder{}
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureUndecidedReportResp(), closureRepairedReportResp(),
	}}
	sink, out := closureRun(t, llm, func(c *Config) { c.ClosureRepairRecorder = rec })
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (report po repair turnu prijatý)", out.Err)
	}
	if llm.calls != 3 || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám 3/1 (tool + final v1 + final v2)", llm.calls, sink.calls)
	}
	msg, ok := closureRepairMessage(llm.reqs)
	if !ok {
		t.Fatal("v transkripte nie je repair inštrukcia (repair turn sa neodoslal)")
	}
	assertClosureInstruction(t, msg)
	if got := countContent(allContents(llm.reqs), closureRepairInstructionLead); got != 1 {
		t.Fatalf("repair inštrukcia %d×, čakám práve 1", got)
	}
	if verdict := closureDerivedVerdict(sink.reports[0]); verdict.Status != StatusProven {
		t.Fatalf("verdikt=%q (reason=%q), čakám PROVEN (všetci rivali podložene eliminovaní)", verdict.Status, verdict.Reason)
	}
	assertClosureRecorderSequence(t, rec)
}

// assertClosureRecorderSequence — metrika: undecided(2) → round(2) → success.
func assertClosureRecorderSequence(t *testing.T, rec *sequenceClosureRecorder) {
	t.Helper()
	want := []string{"final", "round", "success"}
	if len(rec.events) != len(want) {
		t.Fatalf("recorder events=%v, čakám %v", rec.events, want)
	}
	for i := range want {
		if rec.events[i] != want[i] {
			t.Fatalf("recorder events=%v, čakám %v", rec.events, want)
		}
	}
	if len(rec.rounds) != 1 || rec.rounds[0] != 2 {
		t.Fatalf("round counts=%v, čakám [2] (2 nerozhodnutí rivali)", rec.rounds)
	}
	if len(rec.finalCounts) != 1 || rec.finalCounts[0] != 2 {
		t.Fatalf("undecided-at-final=%v, čakám [2]", rec.finalCounts)
	}
}

// AC2 — vyčerpanie kôl: knob=1, model posiela ten istý nerozhodnutý report →
// práve 1 repair turn, druhý report PRIJATÝ (žiadny druhý turn) a verdikt ostáva
// poctivo downgradovaný (off-vocab status → non-lifecycle override UNRESOLVED).
// Nil recorder: repair aj metrika prejdú bez recordera (no-op, bez paniky).
func TestClosureRepairAC2_ExhaustedStaysHonestDowngrade(t *testing.T) {
	stubClosureRepairMax(t, "1")
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureUndecidedReportResp(), closureUndecidedReportResp(),
	}}
	sink, out := closureRun(t, llm, nil)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (druhý final_report prijatý po vyčerpaní kôl)", out.Err)
	}
	if llm.calls != 3 || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám 3/1 (1 kolo + akceptácia)", llm.calls, sink.calls)
	}
	if got := countContent(allContents(llm.reqs), closureRepairInstructionLead); got != 1 {
		t.Fatalf("repair inštrukcia %d×, čakám práve 1 (cap=1)", got)
	}
	verdict := closureDerivedVerdict(sink.reports[0])
	if verdict.Status == StatusProven {
		t.Fatal("verdikt PROVEN po vyčerpaní kôl — repair nesmie byť gumička")
	}
	if verdict.Status != StatusUnresolved || verdict.Reason != ReasonUnknownHypothesisStatus {
		t.Fatalf("verdikt=%q (reason=%q), čakám UNRESOLVED + %s (non-lifecycle override)",
			verdict.Status, verdict.Reason, ReasonUnknownHypothesisStatus)
	}
	if sink.reports[0].RootCause.Status != StatusProven {
		t.Fatalf("prijatý report root_cause=%q, čakám PROVEN (prijatie as-is, žiadna mutácia)",
			sink.reports[0].RootCause.Status)
	}
}

// AC3 — regresia: všetky statusy rozhodnuté (PROVEN/ELIMINATED) → žiadny
// repair turn; tvar transkriptu je presne predzmennový (2 requesty, 1 + 3 správy).
// Nil recorder = nil-seam beh bez paniky.
func TestClosureRepairAC3_AllDecidedNoTurn(t *testing.T) {
	for _, tc := range closureNoTurnCases() {
		t.Run(tc.name, func(t *testing.T) {
			llm := &fakeLLM{responses: []LLMResponse{closureToolCallResp(), tc.resp}}
			assertNoClosureRepairTurn(t, llm, tc.wantStatus)
		})
	}
}

// closureNoTurnCase — fixture, v ktorej má checklist mlčať.
type closureNoTurnCase struct {
	name       string
	resp       LLMResponse
	wantStatus string // "" = verdikt sa neassertuje (pokrýva ho survivor testy)
}

// closureNoTurnCases — rozhodnuté statusy: samé eliminácie (PROVEN prežije).
// ACTIVE rival tu už nepatrí (#335 AC1: pri PROVEN v payloade musí vygenerovať
// repair turn — pokrýva TestClosureRepairAC1ActiveRival_RepairTurn).
func closureNoTurnCases() []closureNoTurnCase {
	return []closureNoTurnCase{
		{"proven + 2 eliminácie", closureAllDecidedReportResp(), StatusProven},
	}
}

// assertNoClosureRepairTurn — beh bez repair turnu: presne 2 requesty (1 a 3
// správy = predzmenný tvar), žiadna closure inštrukcia a žiadny non-lifecycle
// override (všetky statusy sú rozpoznané ako rozhodnuté).
func assertNoClosureRepairTurn(t *testing.T, llm *fakeLLM, wantStatus string) {
	t.Helper()
	sink, out := closureRun(t, llm, nil)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 2 || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám 2/1 (bez repair turnu)", llm.calls, sink.calls)
	}
	if _, ok := closureRepairMessage(llm.reqs); ok {
		t.Fatal("rozhodnuté statusy nesmú vygenerovať repair inštrukciu")
	}
	if len(llm.reqs) != 2 || len(llm.reqs[0].Messages) != 1 || len(llm.reqs[1].Messages) != 3 {
		t.Fatalf("tvar transkriptu=%d requestov (%d/%d správ), čakám 2 (1/3) — predzmennový tvar",
			len(llm.reqs), len(llm.reqs[0].Messages), len(llm.reqs[1].Messages))
	}
	verdict := closureDerivedVerdict(sink.reports[0])
	if verdict.Reason == ReasonUnknownHypothesisStatus || verdict.Reason == ReasonNonSurvivorHypothesisStatus {
		t.Fatalf("verdikt reason=%q, čakám rozhodnuté statusy (žiadny non-lifecycle override)", verdict.Reason)
	}
	if wantStatus != "" && verdict.Status != wantStatus {
		t.Fatalf("verdikt=%q, čakám %q", verdict.Status, wantStatus)
	}
}

// AC4 — repair nesmie obísť citačnú/grounding bránu: eliminácia z repair turnu s
// DECLARED-ONLY protidôkazom (ev-999 mimo run evidence) je nepodložená → počíta
// sa ako repairovaný survivor, takže verdikt ostáva NOT PROVEN.
func TestClosureRepairAC4_DeclaredOnlyCounterEvidenceStaysUnproven(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureUndecidedReportResp(), closureDeclaredOnlyReportResp(),
	}}
	sink, out := closureRun(t, llm, nil)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if got := countContent(allContents(llm.reqs), closureRepairInstructionLead); got != 1 {
		t.Fatalf("repair inštrukcia %d×, čakám práve 1", got)
	}
	rep := sink.reports[0]
	if len(rep.Hypotheses) != 3 {
		t.Fatalf("hypotheses=%d, čakám 3", len(rep.Hypotheses))
	}
	verified := map[string]bool{"ev-1": true}
	if IsEliminationBacked(rep.Hypotheses[1], verified, nil, nil, nil) {
		t.Fatal("declared-only protidôkaz (ev-999) nesmie byť podložená eliminácia")
	}
	verdict := closureDerivedVerdict(rep)
	if verdict.Status == StatusProven {
		t.Fatal("verdikt PROVEN — repair obišiel grounding bránu")
	}
	if verdict.EffectiveSurvivors < 2 {
		t.Fatalf("effective survivors=%d, čakám ≥2 (nepodložené eliminácie sa repairovali)",
			verdict.EffectiveSurvivors)
	}
	// R4 (adjudikátor): kandidát s nevyvráteným rivalom — declared-only protidôkaz
	// rivala nevyvracia, takže verdikt nesie POTENTIAL_CANDIDATE a rivala menuje.
	if verdict.Status != StatusPotentialCandidate || verdict.Reason != ReasonPotentialCandidate {
		t.Fatalf("verdikt=%q (reason=%q), čakám %q + %q (R4 nevyvrátený rival)",
			verdict.Status, verdict.Reason, StatusPotentialCandidate, ReasonPotentialCandidate)
	}
	if len(verdict.Rivals) == 0 {
		t.Fatal("R4 verdikt nemá nevyvrátených rivalov — declared-only eliminácia sa nesmie počítať ako protidôkaz")
	}
}

// --- S1: RED-first bateria novej semantiky (PROVEN + nerozhodnutý
// rival; explicitný non-survivor status nikdy nespustí kolo; run-state nález
// mimo payloadu je rival) ---

// closureRunStateFinding — nález deklarovaný počas behu (ActionFinding), ktorý
// model vo final_report vynechá; nová semantika ho musí menovať ako rivala.
const closureRunStateFinding = "tls handshake reset observed on ingress"

// closureProvenOnlyReportResp — payload s jedinou PROVEN hypotézou (run-state
// nález zostáva mimo payloadu).
func closureProvenOnlyReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]}]}}`, 5, 5)
}

// closureFindingClosedReportResp — report po repair turnu: run-state nález je
// prevzatý do hypotheses[] a uzavretý podloženým protidôkazom (ev-1) — rival
// prestal byť "absent from your final report".
func closureFindingClosedReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"`+closureRunStateFinding+`","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"reset was transient, no sustained failure"}]}}`, 5, 5)
}

// closureActiveRepairedReportResp — report po repair turnu pre AC1: ACTIVE rival
// eliminovaný protidôkazom, ktorý beh reálne videl (ev-1).
func closureActiveRepairedReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"cert expiry in ingress","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"cert valid in stored output"}]}}`, 5, 5)
}

// closureRejectedClaimReportResp — AC2: rival má explicitný non-survivor status
// REJECTED_CLAIM (rozhodnuté, nie nerozhodnuté) → žiadny repair turn.
func closureRejectedClaimReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"PROVEN","statement":"stale cache entry","confidence":0.8,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"PROVEN","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"cert expiry in ingress","status":"REJECTED_CLAIM","evidence_ids":[]}]}}`, 5, 5)
}

// closureActiveOnlyReportResp — AC4: samé ACTIVE hypotézy bez PROVEN = poctivé
// UNPROVEN (legitímny stav podľa #334 AC), nie dôvod na repair kolo.
func closureActiveOnlyReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"UNRESOLVED","statement":"two live rivals, no proven cause","confidence":0.4,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"dns failure on node-3","status":"active","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"cert expiry in ingress","status":"active","evidence_ids":["ev-1"]}]}}`, 5, 5)
}

// closureNoProvenDecidedReportResp — po repair kole model report prepíše na
// rozhodnuté statusy bez PROVEN (ACTIVE survivor + podložená eliminácia) →
// success-rec sa musí zapísať, hoci verdikt ostáva UNPROVEN.
func closureNoProvenDecidedReportResp() LLMResponse {
	return resp(`{"action":"final_report","final_report":{`+
		`"root_cause":{"status":"UNRESOLVED","statement":"live rival remains","confidence":0.4,"evidence_ids":["ev-1"]},`+
		`"hypotheses":[`+
		`{"id":"h1","text":"stale cache entry","status":"active","evidence_ids":["ev-1"]},`+
		`{"id":"h2","text":"cert expiry in ingress","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["ev-1"],"elimination_reason":"cert valid in stored output"}]}}`, 5, 5)
}

// assertClosureNoRepairTurn — beh bez repair kola: presne wantCalls LLM volaní,
// žiadna closure inštrukcia v transkripte; verdikt sa neassertuje (patrí
// survivor gate, nie hooku).
func assertClosureNoRepairTurn(t *testing.T, llm *fakeLLM, sink *fakeSink, wantCalls int) {
	t.Helper()
	if _, ok := closureRepairMessage(llm.reqs); ok {
		t.Fatal("closure repair inštrukcia v transkripte, hoci ju nová semantika nesmie vygenerovať")
	}
	if llm.calls != wantCalls || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám %d/1 (bez repair kola)", llm.calls, sink.calls, wantCalls)
	}
}

// TestClosureRepairAC1ActiveRival_RepairTurn — #335 AC1 (RED-first): payload
// [PROVEN, ACTIVE] musí vygenerovať repair turn, ktorý ACTIVE rivala menuje.
// Dnešný kód ACTIVE považuje za rozhodnutý → žiadny turn (2 volania, nie 3).
func TestClosureRepairAC1ActiveRival_RepairTurn(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureActiveReportResp(), closureActiveRepairedReportResp(),
	}}
	sink, out := closureRun(t, llm, nil)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (report po repair turnu prijatý)", out.Err)
	}
	if llm.calls != 3 || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám 3/1 (tool + final s ACTIVE rivalom + opravený final)", llm.calls, sink.calls)
	}
	msg, ok := closureRepairMessage(llm.reqs)
	if !ok {
		t.Fatal("ACTIVE rival pri PROVEN hypotéze nevygeneroval repair turn (#335 AC1)")
	}
	assertClosureActiveRivalNamed(t, msg)
	if got := countContent(allContents(llm.reqs), closureRepairInstructionLead); got != 1 {
		t.Fatalf("repair inštrukcia %d×, čakám práve 1", got)
	}
}

// assertClosureActiveRivalNamed — inštrukcia menuje ACTIVE rivala jeho textom,
// PÔVODNÝM indexom hypotézy a RAW statusom.
func assertClosureActiveRivalNamed(t *testing.T, msg ChatMessage) {
	t.Helper()
	for _, want := range []string{
		closureRepairInstructionLead,
		"cert expiry in ingress",
		`hypotheses[1]`,
		`status: "active"`,
	} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("repair inštrukcia nemenuje ACTIVE rivala: chýba %q\n---\n%s", want, msg.Content)
		}
	}
}

// TestClosureRepairAC2RejectedClaim_NoTurn — #335 AC2 (RED-first): rival s
// explicitným statusom REJECTED_CLAIM je ROZHODNUTÝ non-survivor → žiadny
// repair turn. Dnešný kód ho počíta ako nerozhodnutý → kolo navyše (RED).
func TestClosureRepairAC2RejectedClaim_NoTurn(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureRejectedClaimReportResp(),
	}}
	sink, out := closureRun(t, llm, nil)
	assertClosureNoRepairTurn(t, llm, sink, 2)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (REJECTED_CLAIM = rozhodnuté, report prijatý)", out.Err)
	}
}

// TestClosureRepairAC3RunStateFinding_NamedInTurn — #335 AC3 (RED-first):
// payload [PROVEN] + nález deklarovaný počas behu, ktorý v payloade chýba →
// repair turn sa musí spustiť a nález menovať ako rivala deklarovaného počas
// behu. Dnešný kód číta IBA payload → žiadny turn (RED).
func TestClosureRepairAC3RunStateFinding_NamedInTurn(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(),
		resp(`{"action":"finding","finding":"`+closureRunStateFinding+`"}`, 5, 5),
		closureProvenOnlyReportResp(),
		closureFindingClosedReportResp(),
	}}
	sink, out := closureRun(t, llm, nil)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (report po repair turnu prijatý)", out.Err)
	}
	if llm.calls != 4 || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám 4/1 (tool + finding + final + opravený final)", llm.calls, sink.calls)
	}
	msg, ok := closureRepairMessage(llm.reqs)
	if !ok {
		t.Fatal("run-state nález mimo payloadu nevygeneroval repair turn (#335 AC3)")
	}
	assertClosureRunStateRivalNamed(t, msg)
}

// assertClosureRunStateRivalNamed — inštrukcia menuje run-state rivala jeho
// textom a pomenuje ho ako deklarovaného počas behu, ale chýbajúceho v reporte.
func assertClosureRunStateRivalNamed(t *testing.T, msg ChatMessage) {
	t.Helper()
	for _, want := range []string{
		closureRepairInstructionLead,
		closureRunStateFinding,
		"absent from your final report",
	} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("repair inštrukcia nemenuje run-state rivala: chýba %q\n---\n%s", want, msg.Content)
		}
	}
}

// TestClosureRepairAC4ActiveOnly_NoTurn — #335 AC4 (GREEN guard): payload
// [ACTIVE, ACTIVE] bez PROVEN = poctivé UNPROVEN, žiadny repair turn. Musí
// prejsť pred aj po zmene.
func TestClosureRepairAC4ActiveOnly_NoTurn(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureActiveOnlyReportResp(),
	}}
	sink, out := closureRun(t, llm, nil)
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (ACTIVE-only report prijatý)", out.Err)
	}
	assertClosureNoRepairTurn(t, llm, sink, 2)
}

// closureGateDowngrade — mutácia draftu simulujúca citation gate downgrade
// (ApplyDowngrade): zamietnutý claim ide do RejectedClaims MIMO hypotheses[]
// — presne to robí produkčný adaptér po closureRepairCheck.
func closureGateDowngrade(rep FinalReport) FinalReport {
	rep.RejectedClaims = append(rep.RejectedClaims, Hypothesis{
		ID: "h-claim-1", Text: "claim rejected by citation gate", Status: StatusRejectedClaim,
	})
	return rep
}

// TestClosureRepairAC5GateDowngrade_NoRetroactiveTurn — #335 AC5 (GREEN guard):
// REJECTED_CLAIM vzniká v citation gate AŽ PO closureRepairCheck (gateDraftReport
// pred saveReport) → nemôže spustiť retroaktívne repair kolo; gate nesmie
// kontaminovať hypotheses[]. Musí prejsť pred aj po zmene.
func TestClosureRepairAC5GateDowngrade_NoRetroactiveTurn(t *testing.T) {
	gate := &fakeDraftGate{passed: false, mutate: closureGateDowngrade}
	llm := &fakeLLM{responses: []LLMResponse{closureToolCallResp(), closureAllDecidedReportResp()}}
	sink, out := closureRun(t, llm, func(c *Config) { c.ReportGate = gate })
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if gate.calls != 1 {
		t.Fatalf("gate calls=%d, čakám 1 (gate beží raz nad draftom)", gate.calls)
	}
	assertClosureNoRepairTurn(t, llm, sink, 2)
	assertGateRejectedClaimSaved(t, sink.reports[0])
}

// assertGateRejectedClaimSaved — downgrade je v uloženom reporte, ale
// hypotheses[] zostávajú nedotknuté (gate píše len do RejectedClaims).
func assertGateRejectedClaimSaved(t *testing.T, rep FinalReport) {
	t.Helper()
	if len(rep.RejectedClaims) == 0 {
		t.Fatal("uložený report nemá RejectedClaims (gate downgrade sa neprejavil)")
	}
	if rep.RejectedClaims[0].Status != StatusRejectedClaim {
		t.Fatalf("RejectedClaims[0].Status=%q, čakám %q", rep.RejectedClaims[0].Status, StatusRejectedClaim)
	}
	if len(rep.Hypotheses) != 3 {
		t.Fatalf("hypotheses=%d, čakám 3 (gate nesmie kontaminovať hypotheses[] — AC5)", len(rep.Hypotheses))
	}
}

// TestClosureRepairSuccessRec_HonestDowngrade — #335 sémantická stráž (GREEN):
// po spustenom kole (rounds>0) report bez nerozhodnutých rivalov zapíše success
// aj bez PROVEN → poctivý downgrade ostáva úspechom checklistu (D3: rovnaký
// štrukturálny tvar ako pred zmenou).
func TestClosureRepairSuccessRec_HonestDowngrade(t *testing.T) {
	rec := &sequenceClosureRecorder{}
	llm := &fakeLLM{responses: []LLMResponse{
		closureToolCallResp(), closureUndecidedReportResp(), closureNoProvenDecidedReportResp(),
	}}
	sink, out := closureRun(t, llm, func(c *Config) { c.ClosureRepairRecorder = rec })
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (druhý final_report prijatý)", out.Err)
	}
	if llm.calls != 3 || sink.calls != 1 {
		t.Fatalf("LLM/Save calls=%d/%d, čakám 3/1 (tool + kolo + poctivý downgrade)", llm.calls, sink.calls)
	}
	assertClosureRecorderSequence(t, rec)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
