// Testy F2 ladder-a normalizácie history.timeline. Čisto in-memory
// deterministické: fallback model vráti timeline ako JSON objekt ({"0":..,"1":..})
// alebo jeden reťazec namiesto []string → deterministická normalizácia na []string
// BEZ repair turnu (ušetrený LLM request, žiadny lazy UNRESOLVED claims=0). Garbage
// (syntax) sa NEmaskuje — ostáva fail → repair turn nezmenený. Žiadny reálny model
// (pitfall note: raw assertions na wire tvar).
package agentloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// normLogger — Logger seam pre testy: zaznamená všetky Warn(msg) volania, aby test
// overil protocol_shape_normalized WARN (AK4 separácia signálov) a jeho absenciu.
type normLogger struct {
	warns []string
}

func (l *normLogger) Info(string, map[string]any)  {}
func (l *normLogger) Error(string, map[string]any) {}
func (l *normLogger) Warn(msg string, _ map[string]any) {
	l.warns = append(l.warns, msg)
}

func hasWarn(l *normLogger, sub string) bool {
	for _, m := range l.warns {
		if m == sub {
			return true
		}
	}
	return false
}

// timelineObjNumeric — fallback-tvar: timeline ako objekt číselne-keyed reťazcov
// (presne ako ho vracia fallback model namiesto []string). Samostatne nevalidný.
func timelineObjNumeric() string {
	return `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},` +
		`"history":{"timeline":{"0":"t0","2":"t2","1":"t1"}}}}`
}

// timelineObjMixed — objekt s nečíselnými kľúčmi (overenie: nečíselné posledné).
func timelineObjMixed() string {
	return `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},` +
		`"history":{"timeline":{"z":"last","0":"t0","1":"t1"}}}}`
}

// TestAgentLoop_TimelineObjectNormalizedNoRepair — AK109: timeline objekt
// číselne-keyed reťazcov sa deterministicky normalizuje na []string (numerický
// vzostup) a payload po normalizácii zoparse → ŽIADEN repair turn (llm.calls==1),
// report uložený s normalizovaným timeline, WARN protocol_shape_normalized emitnutý.
func TestAgentLoop_TimelineObjectNormalizedNoRepair(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{resp(timelineObjNumeric(), 7, 3)}}
	sink := &fakeSink{}
	log := &normLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("timeline-objekt normalizácia: Err=%v, čakám nil (payload po normalizácii validný)", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("Complete calls=%d, čakám 1 (normalizácia = žiadny repair turn)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	if got := sink.reports[0].History.Timeline; len(got) != 3 || got[0] != "t0" || got[1] != "t1" || got[2] != "t2" {
		t.Fatalf("timeline=%v, čakám [t0 t1 t2] (numerický vzostup)", got)
	}
	if !hasWarn(log, "protocol_shape_normalized") {
		t.Fatalf("WARN protocol_shape_normalized neemitnutý (AK4 separácia signálov)")
	}
	if hasWarn(log, "protocol_repair_enriched") {
		t.Fatalf("repair turn sa spustil hoci normalizácia payload zoparsovala")
	}
}

// TestAgentLoop_TimelineSingleStringNormalized — jeden reťazec na timeline →
// 1-prvkové []string, tiež bez repair turnu.
func TestAgentLoop_TimelineSingleStringNormalized(t *testing.T) {
	content := `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},` +
		`"history":{"timeline":"solo"}}}`
	llm := &fakeLLM{responses: []LLMResponse{resp(content, 6, 3)}}
	sink := &fakeSink{}
	log := &normLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("timeline-string normalizácia: Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("Complete calls=%d, čakám 1 (normalizácia = žiadny repair turn)", llm.calls)
	}
	if got := sink.reports[0].History.Timeline; len(got) != 1 || got[0] != "solo" {
		t.Fatalf("timeline=%v, čakám [solo] (single string → 1-prvkové pole)", got)
	}
	if !hasWarn(log, "protocol_shape_normalized") {
		t.Fatalf("WARN protocol_shape_normalized neemitnutý")
	}
}

// TestAgentLoop_TimelineGarbageStillRepairs — garbage (syntax error, nie tvar) sa
// NEnormalizuje (json.Unmarshal zlyhá → (content,false)) → padne na existujúci
// repair turn (nezmenený): druhá (simulovaná LLM) validná odpoveď akceptovaná,
// llm.calls==2. Overenie že normalizácia NEmaskuje garbage triedu.
func TestAgentLoop_TimelineGarbageStillRepairs(t *testing.T) {
	garbage := `{"action": "tool tools": null`
	good := `{"action":"final_report","final_report":{"root_cause":{"statement":"fixed"},` +
		`"history":{"timeline":["t1","t2"]}}}`
	llm := &fakeLLM{responses: []LLMResponse{resp(garbage, 5, 5), resp(good, 11, 4)}}
	sink := &fakeSink{}
	log := &normLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("garbage repair: Err=%v, čakám nil (2. odpoveď validná)", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("Complete calls=%d, čakám 2 (garbage → repair turn nezmenený)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	if got := sink.reports[0].History.Timeline; len(got) != 2 || got[0] != "t1" || got[1] != "t2" {
		t.Fatalf("timeline=%v, čakám [t1 t2]", got)
	}
	if hasWarn(log, "protocol_shape_normalized") {
		t.Fatalf("garbage (syntax) sa nesmie normalizovať — protocol_shape_normalized by bol false-positive")
	}
}

// TestAgentLoop_TimelineArrayUnchanged — korektné []string ostáva nezmenené: žiadna
// normalizácia, žiadny repair, priama akceptácia (behavior-preserving cesta).
func TestAgentLoop_TimelineArrayUnchanged(t *testing.T) {
	content := `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},` +
		`"history":{"timeline":["a","b"]}}}`
	llm := &fakeLLM{responses: []LLMResponse{resp(content, 6, 3)}}
	sink := &fakeSink{}
	log := &normLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("timeline-array: Err=%v, čakám nil", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("Complete calls=%d, čakám 1", llm.calls)
	}
	if got := sink.reports[0].History.Timeline; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("timeline=%v, čakám [a b] (pole nezmenené)", got)
	}
	if hasWarn(log, "protocol_shape_normalized") {
		t.Fatalf("korektné []string nesmie trigger-núť protocol_shape_normalized")
	}
}

// TestNormalizeTimelineShape_Ordering — pure: objekt číselne-keyed → numerický
// vzostup, nečíselné kľúče posledné stabilne; single string → 1-prvkové pole;
// pole/iný-typ → (content,false).
func TestNormalizeTimelineShape_Ordering(t *testing.T) {
	got, ok := normalizeTimelineShape(timelineObjNumeric())
	if !ok {
		t.Fatalf("normalizeTimelineShape(numeric-obj): ok=false, čakám true")
	}
	var m map[string]any
	mustUnmarshal(t, got, &m)
	tl, ok := m["final_report"].(map[string]any)["history"].(map[string]any)["timeline"].([]any)
	if !ok {
		t.Fatalf("timeline po normalizácii nie je []any v %v", m)
	}
	if len(tl) != 3 || tl[0] != "t0" || tl[1] != "t1" || tl[2] != "t2" {
		t.Fatalf("timeline=%v, čakám [t0 t1 t2] (numerický vzostup)", tl)
	}

	// nečíselné kľúče posledné, stabilne (z → za číselnými).
	gotM, okM := normalizeTimelineShape(timelineObjMixed())
	if !okM {
		t.Fatalf("normalizeTimelineShape(mixed): ok=false")
	}
	mustUnmarshal(t, gotM, &m)
	tlM := m["final_report"].(map[string]any)["history"].(map[string]any)["timeline"].([]any)
	if len(tlM) != 3 || tlM[0] != "t0" || tlM[1] != "t1" || tlM[2] != "last" {
		t.Fatalf("timeline=%v, čakám [t0 t1 last] (nečíselné posledné stabilne)", tlM)
	}

	// pole ostáva pole → (content,false).
	if _, ok := normalizeTimelineShape(`{"history":{"timeline":["a"]}}`); ok {
		t.Fatalf("korektné []string pole sa nesmie označiť ako zmena")
	}
	// garbage (syntax) → (content,false).
	if _, ok := normalizeTimelineShape(`{not json`); ok {
		t.Fatalf("nevalidný JSON sa nesmie normalizovať")
	}
}

// TestNormalizeTimelineField_SingleString — pure: jednotlivý reťazec → [string].
func TestNormalizeTimelineField_SingleString(t *testing.T) {
	out, ok := normalizeTimelineField("solo")
	if !ok || len(out) != 1 || out[0] != "solo" {
		t.Fatalf("normalizeTimelineField(\"solo\")=%v,%v, čakám [solo],true", out, ok)
	}
	// []string vstup → false (pole ostáva pole).
	if _, ok := normalizeTimelineField([]string{"a"}); ok {
		t.Fatalf("[]string vstup sa nesmie meniť")
	}
}

// timelineArrayOfObjects — fallback-tvar pozorovaný v joboch 32317/36255/36824
// (pipeline 3388/3667/3715): timeline ako pole objektov namiesto
// []string. Kľúče timestamp/event = presne tvar z trace raw_prefix.
func timelineArrayOfObjects() string {
	return `{"action":"final_report","final_report":{"root_cause":{"statement":"s"},` +
		`"history":{"timeline":[{"timestamp":"2026-09-10T02:14:07Z","event":"health probe failed"},` +
		`{"timestamp":"2026-09-10T02:31:44Z","event":"storage restart"}]}}}`
}

// TestAgentLoop_TimelineArrayOfObjectsNormalized — AK221: pole objektov sa
// deterministicky normalizuje na []string (kompaktné JSON, kľúče lexikograficky
// zoradené) → payload sa po normalizácii zoparse → ŽIADEN repair turn
// (llm.calls==1), WARN protocol_shape_normalized emitnutý, report uložený s
// normalizovaným timeline.
func TestAgentLoop_TimelineArrayOfObjectsNormalized(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{resp(timelineArrayOfObjects(), 7, 3)}}
	sink := &fakeSink{}
	log := &normLogger{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, Logger: log})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("timeline-pole-objektov: Err=%v, čakám nil (payload po normalizácii validný)", out.Err)
	}
	if llm.calls != 1 {
		t.Fatalf("Complete calls=%d, čakám 1 (normalizácia = žiadny repair turn)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	want := []string{
		`{"event":"health probe failed","timestamp":"2026-09-10T02:14:07Z"}`,
		`{"event":"storage restart","timestamp":"2026-09-10T02:31:44Z"}`,
	}
	got := sink.reports[0].History.Timeline
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("timeline=%v, čakám %v (kompaktný deterministický JSON)", got, want)
	}
	if !hasWarn(log, "protocol_shape_normalized") {
		t.Fatalf("WARN protocol_shape_normalized neemitnutý (AK4 separácia signálov)")
	}
	if hasWarn(log, "protocol_repair_enriched") {
		t.Fatalf("repair turn sa spustil hoci normalizácia payload zoparsovala")
	}
}

// TestNormalizeTimelineField_ArrayForms — pure: pole objektov → []string
// kompaktných JSON (deterministické poradie kľúčov — opakovaný beh rovnaký
// výstup); pole čistých stringov = kanonický []string tvar → bez zmeny (false);
// skalárny prvok → JSON skalár.
func TestNormalizeTimelineField_ArrayForms(t *testing.T) {
	obj := []any{map[string]any{"event": "probe failed", "timestamp": "2026-09-10T02:14:07Z"}}
	first, ok := normalizeTimelineField(obj)
	if !ok || len(first) != 1 {
		t.Fatalf("normalizeTimelineField(pole objektov)=%v,%v, čakám 1 prvok,true", first, ok)
	}
	want := `{"event":"probe failed","timestamp":"2026-09-10T02:14:07Z"}`
	if first[0] != want {
		t.Fatalf("objekt=%q, čakám %q (kľúče lexikograficky)", first[0], want)
	}
	// determinizmus: opakovaný beh nad tou istou mapou = rovnaký výstup.
	for i := 0; i < 20; i++ {
		again, _ := normalizeTimelineField(obj)
		if again[0] != first[0] {
			t.Fatalf("iterácia %d: %q != %q (nedeterministické poradie kľúčov)", i, again[0], first[0])
		}
	}
	// pole čistých stringov (JSON []any) = kanonický []string tvar → nemeniť.
	if out, ok := normalizeTimelineField([]any{"a", "b"}); ok || out != nil {
		t.Fatalf("normalizeTimelineField([]any stringov)=%v,%v, čakám nil,false (validný vstup netknutý)", out, ok)
	}
	// skalárny prvok → JSON skalár, pole označené ako zmenené.
	if out, ok := normalizeTimelineField([]any{42}); !ok || len(out) != 1 || out[0] != "42" {
		t.Fatalf("normalizeTimelineField([]any{42})=%v,%v, čakám [42],true", out, ok)
	}
}

// TestNormalizeTimelineShape_ArrayOfObjects — pure: celý payload s poľom objektov
// sa po normalizácii re-parsuje a timeline je []any stringov (nie objektov);
// druhá normalizácia už normalizovaného payloadu hlási false (idempotencia).
func TestNormalizeTimelineShape_ArrayOfObjects(t *testing.T) {
	got, ok := normalizeTimelineShape(timelineArrayOfObjects())
	if !ok {
		t.Fatalf("normalizeTimelineShape(pole objektov): ok=false, čakám true")
	}
	var m map[string]any
	mustUnmarshal(t, got, &m)
	tl, ok := m["final_report"].(map[string]any)["history"].(map[string]any)["timeline"].([]any)
	if !ok || len(tl) != 2 {
		t.Fatalf("timeline po normalizácii=%v, čakám 2 string prvky", m["final_report"])
	}
	if s, isStr := tl[0].(string); !isStr || !strings.Contains(s, `"timestamp":"2026-09-10T02:14:07Z"`) {
		t.Fatalf("timeline[0]=%v, čakám JSON string s timestamp", tl[0])
	}
	if _, ok := normalizeTimelineShape(got); ok {
		t.Fatalf("druhá normalizácia už normalizovaného payloadu nesmie hlásiť zmenu")
	}
}

func mustUnmarshal(t *testing.T, data string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(data), v); err != nil {
		t.Fatalf("unmarshal %q: %v", data, err)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
