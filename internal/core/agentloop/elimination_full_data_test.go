// Testy P3 kontroly plných dát pri final_report (review finding S4, AK-4)
// cap-1 opravná inštrukcia pre eliminácie citované neplne podloženým dôkazom,
// druhý final_report prijatý bez podmienok (verdikt nezmenený), no-repair cesta
// (všetko plne podložené / store chyba / nil writer) a doRefetch full_loaded_at
// audit. Čisto in-memory (fake LLM/writer/sink), žiadne I/O.
package agentloop

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// eliminationFullDataResp — final_report s jednou eliminovanou hypotézou, ktorá
// cituje daný evidence id v eliminated_by.
func eliminationFullDataResp(evidenceID string) LLMResponse {
	return resp(`{"action":"final_report","final_report":{"root_cause":{"status":"UNRESOLVED","statement":"cache stale","confidence":0.5,"evidence_ids":["ev-1"]},"hypotheses":[{"id":"h1","text":"cache TTL expiroval","status":"eliminated","evidence_ids":["ev-1"],"eliminated_by":["`+evidenceID+`"]}]}}`, 5, 5)
}

// TestEliminationFullDataRepair_AK4 — prvý final_report cituje neplne podložený
// dôkaz → JEDNA inštrukcia do transkriptu (menuje id aj refetch_evidence);
// druhý final_report (rovnaké eliminácie) je prijatý, sink dostane report BEZ
// zmeny verdiktu a cap-1 drží (inštrukcia práve raz).
func TestEliminationFullDataRepair_AK4(t *testing.T) {
	writer := &fakeMemoryWriter{fullBacked: map[string]bool{}}
	llm := &fakeLLM{responses: []LLMResponse{
		eliminationFullDataResp("ev-9"),
		eliminationFullDataResp("ev-9"), // model odpovie tou istou elimináciou
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, InvestigationMemory: writer})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakám nil (druhý final_report prijatý)", out.Err)
	}
	if llm.calls != 2 {
		t.Fatalf("LLM calls=%d, čakám 2 (final_report #1 + #2)", llm.calls)
	}
	if sink.calls != 1 {
		t.Fatalf("Save calls=%d, čakám 1", sink.calls)
	}
	conts := allContents(llm.reqs)
	if got := countContent(conts, eliminationFullDataInstructionLead); got != 1 {
		t.Fatalf("opravná inštrukcia %d×, čakám práve 1 (cap-1/beh)", got)
	}
	if !hasContent(conts, "ev-9") || !hasContent(conts, "refetch_evidence") {
		t.Fatalf("inštrukcia musí menovať id aj refetch_evidence: %v", conts)
	}
	if len(writer.fullBackedCalls) != 1 {
		t.Fatalf("EvidenceFullBacked volaný %d×, čakám 1", len(writer.fullBackedCalls))
	}
	if got := writer.fullBackedCalls[0]; len(got) != 1 || got[0] != "ev-9" {
		t.Fatalf("dotaz ids=%v, čakám [ev-9]", got)
	}
	// AK-4: verdikt a eliminácia sa NEMENIA (žiadna demigrácia z P3 cesty).
	rep := sink.reports[0]
	if rep.RootCause.Status != "UNRESOLVED" {
		t.Fatalf("root_cause.status=%q, čakám UNRESOLVED (nezmenené)", rep.RootCause.Status)
	}
	if len(rep.Hypotheses) != 1 || len(rep.Hypotheses[0].EliminatedBy) != 1 || rep.Hypotheses[0].EliminatedBy[0] != "ev-9" {
		t.Fatalf("hypotheses[0].eliminated_by=%v, čakám [ev-9] (bez zmeny)", rep.Hypotheses)
	}
}

// TestEliminationFullDataRepair_AllBackedNoop — všetky eliminated_by dôkazy sú
// plne podložené → žiadna inštrukcia, žiadny extra turn, správy requestov
// zhodné s nil-writer behom (no-op regresia).
func TestEliminationFullDataRepair_AllBackedNoop(t *testing.T) {
	runWith := func(w *fakeMemoryWriter) (*fakeLLM, *fakeSink) {
		t.Helper()
		llm := &fakeLLM{responses: []LLMResponse{eliminationFullDataResp("ev-9")}}
		sink := &fakeSink{}
		cfg := Config{LLMClient: llm, ReportSink: sink}
		if w != nil {
			cfg.InvestigationMemory = w
		}
		out := NewAgentLoop(cfg).Run(context.Background(), baseInput())
		if out.Err != nil {
			t.Fatalf("Err=%v, čakám nil", out.Err)
		}
		return llm, sink
	}
	full := &fakeMemoryWriter{fullBacked: map[string]bool{"ev-9": true}}
	llmFull, sinkFull := runWith(full)
	if llmFull.calls != 1 || sinkFull.calls != 1 {
		t.Fatalf("all-backed: LLM/ Save calls=%d/%d, čakám 1/1", llmFull.calls, sinkFull.calls)
	}
	if hasContent(allContents(llmFull.reqs), eliminationFullDataInstructionLead) {
		t.Fatal("all-backed nesmie emitovať opravnú inštrukciu")
	}

	llmNil, sinkNil := runWith(nil)
	if llmNil.calls != 1 || sinkNil.calls != 1 {
		t.Fatalf("nil writer: LLM/Save calls=%d/%d, čakám 1/1", llmNil.calls, sinkNil.calls)
	}
	// Správy requestov sú rovnaké: writer bez faktov neinjektuje
	// pamäťový blok, takže P3 cesta nesmie pridať ani riadok.
	if len(llmFull.reqs) != len(llmNil.reqs) {
		t.Fatalf("počet requestov sa líši: %d vs %d", len(llmFull.reqs), len(llmNil.reqs))
	}
	for i := range llmFull.reqs {
		if len(llmFull.reqs[i].Messages) != len(llmNil.reqs[i].Messages) {
			t.Fatalf("request[%d] počet správ sa líši", i)
		}
		for j := range llmFull.reqs[i].Messages {
			if llmFull.reqs[i].Messages[j].Content != llmNil.reqs[i].Messages[j].Content {
				t.Fatalf("request[%d].Messages[%d] sa líši (P3 nesmie meniť správy)", i, j)
			}
		}
	}
}

// TestEliminationFullDataRepair_StoreErrorKeepsBehavior — chyba portu nesmie
// vygenerovať inštrukciu ani zablokovať report (dnešné správanie).
func TestEliminationFullDataRepair_StoreErrorKeepsBehavior(t *testing.T) {
	writer := &fakeMemoryWriter{fullBackedErr: errors.New("store down")}
	llm := &fakeLLM{responses: []LLMResponse{eliminationFullDataResp("ev-9")}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, InvestigationMemory: writer})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil || sink.calls != 1 || llm.calls != 1 {
		t.Fatalf("Err/Save/LLM=%v/%d/%d, čakám nil/1/1", out.Err, sink.calls, llm.calls)
	}
	if hasContent(allContents(llm.reqs), eliminationFullDataInstructionLead) {
		t.Fatal("store chyba nesmie emitovať inštrukciu")
	}
}

// TestEliminationFullDataRepair_NoEliminations — report bez eliminated_by
// (prázdne hypotézy alebo eliminácie) → port sa vôbec nevolá.
func TestEliminationFullDataRepair_NoEliminations(t *testing.T) {
	writer := &fakeMemoryWriter{fullBacked: map[string]bool{}}
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"status":"UNRESOLVED","statement":"r"}}}`, 5, 5),
	}}
	sink := &fakeSink{}
	loop := NewAgentLoop(Config{LLMClient: llm, ReportSink: sink, InvestigationMemory: writer})

	if out := loop.Run(context.Background(), baseInput()); out.Err != nil {
		t.Fatalf("Err=%v, čakám nil", out.Err)
	}
	if len(writer.fullBackedCalls) != 0 {
		t.Fatalf("EvidenceFullBacked volaný %d×, čakám 0", len(writer.fullBackedCalls))
	}
}

// TestDoRefetchMarksFullLoaded_S4 — úspešný refetch zapíše full_loaded_at audit
// cez port; render transkriptu zostáva nezmenený (príznak + key-line view).
func TestDoRefetchMarksFullLoaded_S4(t *testing.T) {
	writer := &fakeMemoryWriter{}
	l := &AgentLoop{
		fetch:     &fakeFetcher{raw: []byte("one\ntwo"), query: "q"},
		mem:       writer,
		log:       nopLogger{},
		lineTrunc: 50,
	}
	msgs := &[]message{}
	var evidenceIDs []string
	l.doRefetch(context.Background(), &ModelResponse{Args: map[string]any{"evidence_id": "ev-7"}}, msgs, &evidenceIDs)
	if len(writer.marked) != 1 || writer.marked[0] != "ev-7" {
		t.Fatalf("MarkEvidenceFullLoaded=%v, čakám [ev-7]", writer.marked)
	}
	if len(*msgs) != 1 || !strings.Contains((*msgs)[0].content, "one\ntwo") {
		t.Fatalf("render refetchu sa nesmie zmeniť: %v", *msgs)
	}
	// nil writer: žiadna panika, žiadny zápis (no-op feature off).
	lNil := &AgentLoop{fetch: &fakeFetcher{raw: []byte("x")}, log: nopLogger{}, lineTrunc: 50}
	lNil.doRefetch(context.Background(), &ModelResponse{Args: map[string]any{"evidence_id": "ev-8"}}, &[]message{}, &evidenceIDs)
}

// Generated/modified by AI Kilo, used model deepseek-v4.1-flash
