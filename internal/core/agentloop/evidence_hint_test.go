// Testy — agentloop.Config.EvidenceHint seam: render kontextového
// bloku v PRVEJ user správe (buildUserContext) + refetch loop cesta s
// pre-loaded evidence. Čisto in-memory (fake LLM/fetcher) — žiadna DB ani LLM.
// Kľúčová garancia: prázdny EvidenceHint → byte-identický prompt (no-op).
package agentloop

import (
	"context"
	"strings"
	"testing"
)

const (
	hintEV1ID  = "33333333-3333-4333-8333-333333333333"
	hintEV1Raw = "gitaly health probe failed on gitaly-worker-3 at 2026-09-10T02:14:07Z"
)

// hintBlock — testovací hint blok (produkcia ho dostáva verbatim; templating
// robí volajúci, nie agentloop).
func hintBlock() string {
	return "NOTE: evidence for this problem is pre-loaded in the evidence store.\n" +
		"Use tool refetch_evidence with args {\"evidence_id\": \"<id>\"} to read each stored item.\n" +
		"Available evidence_ids:\n" +
		"- " + hintEV1ID + " (loki_query: gitaly health probe)\n"
}

// firstUserContent — content prvej user správy prvého requestu.
func firstUserContent(t *testing.T, llm *fakeLLM) string {
	t.Helper()
	if len(llm.reqs) == 0 {
		t.Fatal("LLM nedostal žiaden request")
	}
	for _, m := range llm.reqs[0].Messages {
		if m.Role == roleUser {
			return m.Content
		}
	}
	t.Fatal("prvý request nemá user správu")
	return ""
}

// TestEvidenceHint_RendersInFirstUserMessage (AK2): neprázdny hint →
// prvá user správa obsahuje blok + ID riadok; hint sa renderuje PO PROBLEM
// CONTEXT odseku (za jeho koncovým "\n").
func TestEvidenceHint_RendersInFirstUserMessage(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	loop := NewAgentLoop(Config{LLMClient: llm, EvidenceHint: hintBlock()})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}

	first := firstUserContent(t, llm)
	for _, want := range []string{
		"NOTE: evidence for this problem is pre-loaded in the evidence store.",
		`refetch_evidence with args {"evidence_id": "<id>"}`,
		hintEV1ID,
		"loki_query: gitaly health probe",
		"PROBLEM CONTEXT:",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
	// Poradie: hint až ZA PROBLEM CONTEXT odsekom (nie pred ním).
	if strings.Index(first, hintEV1ID) < strings.Index(first, "PROBLEM CONTEXT:") {
		t.Fatalf("hint renderovaný pred PROBLEM CONTEXT (regresia poradia):\n%s", first)
	}
}

// TestEvidenceHint_RefetchCarriesFetchedRaw (AK2, doRefetch): agent
// zavolá refetch_evidence s golden ID → tool-result user správa nesie fetched
// raw text (pre-loaded evidence je čitateľná jedinou garantovanou cestou).
func TestEvidenceHint_RefetchCarriesFetchedRaw(t *testing.T) {
	llm := &fakeLLM{responses: []LLMResponse{
		resp(`{"action":"tool_call","tool":"refetch_evidence","args":{"evidence_id":"`+hintEV1ID+`"}}`, 5, 5),
		resp(`{"action":"final_report","final_report":{"root_cause":{"statement":"done"}}}`, 5, 5),
	}}
	fetch := &fakeFetcher{raw: []byte(hintEV1Raw)}
	loop := NewAgentLoop(Config{LLMClient: llm, EvidenceFetcher: fetch, EvidenceHint: hintBlock()})

	out := loop.Run(context.Background(), baseInput())
	if out.Err != nil {
		t.Fatalf("Err=%v, čakal nil", out.Err)
	}
	if fetch.calls != 1 || fetch.ids[0] != hintEV1ID {
		t.Fatalf("fetcher calls=%d ids=%v, čakám 1× %s", fetch.calls, fetch.ids, hintEV1ID)
	}
	// Druhý request už obsahuje tool-result správu s fetched raw textom.
	conts := allContents(llm.reqs[1:])
	if !hasContent(conts, hintEV1Raw) {
		t.Fatalf("tool-result správa neniesla fetched raw %q: %v", hintEV1Raw, conts)
	}
	if !hasContent(conts, "gitaly-health-probe-marker") && !hasContent(conts, "gitaly health probe failed") {
		t.Fatalf("fetched raw sa neobjavil v kontexte agenta: %v", conts)
	}
}

// TestEvidenceHint_EmptyIsNoOp (AK1/no-op guard): prázdny hint →
// prvá user správa byte-identická s výstupom bez hinta (referenčný agentloop).
func TestEvidenceHint_EmptyIsNoOp(t *testing.T) {
	withField := NewAgentLoop(Config{LLMClient: &fakeLLM{}, EvidenceHint: ""})
	reference := NewAgentLoop(Config{LLMClient: &fakeLLM{}})

	got := withField.buildUserContext(baseInput())
	want := reference.buildUserContext(baseInput())

	if got != want {
		t.Fatalf("prázdny EvidenceHint zmenil prompt:\ngot:  %q\nwant: %q", got, want)
	}
	// Referenčný tvar (žiadny hint text sa nesmie objaviť).
	if strings.Contains(got, "refetch_evidence") || strings.Contains(got, "pre-loaded") {
		t.Fatalf("prázdny hint predsa renderuje hint obsah:\n%s", got)
	}
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
