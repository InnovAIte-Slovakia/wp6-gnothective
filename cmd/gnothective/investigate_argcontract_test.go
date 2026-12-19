package main

// (review finding D1): unknown tool argument je BAD REQUEST, nie unavailable
// zdroj. Validácia beží v agentloop.runTool PRED ToolRunner.Run, takže
// recordUnavailableAttempt sa nesmie zavolať — inak by preklep v argumente
// znečistil data_limited_sources (false evidence o výpadku zdroja).
//
// Test ide cez celý loop (scripted LLM → tool_call → runTool → mcpToolsRunner),
// nie priamym volaním runnera: práve poradie validácie pred handlerom je
// predmetom testu.

import (
	"context"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/tools"
)

const argContractFinalReport = `{"action":"final_report","final_report":{"root_cause":{"status":"PROVEN","statement":"r","confidence":0.9,"evidence_ids":[]}}}`

// runArgContractLoop — spustí loop s daným runnerom a skriptom odpovedí;
// vracia outcome (Err nil = loop pokračoval do final_report).
func runArgContractLoop(t *testing.T, runner *mcpToolsRunner, script []ct8Resp) investigate.ExecutionOutcome {
	t.Helper()
	loop := agentloop.NewAgentLoop(agentloop.Config{
		LLMClient:  &ct8ScriptedLLM{resp: script},
		ToolRunner: runner,
		Tools:      tools.NewCatalog(),
	})
	return loop.Run(context.Background(), investigate.ExecutionInput{
		InvestigationID: "inv-arg-contract", ClusterID: "cluster-arg", Attempt: 1,
	})
}

// TestUnknownArgDoesNotPolluteDataLimited — dve volania k8s_read s neznámymi
// kľúčmi → hard error do agent kontextu, ale unavailableAttemptSet zostáva
// PRÁZDNY (bad request ≠ unavailable attempt). Kontrola: valid prázdne args
// tú istú vetvu unavailable zdroja zapíšu (set = [k8s_read]).
func TestUnknownArgDoesNotPolluteDataLimited(t *testing.T) {
	t.Run("neznámy argument nezapíše unavailable pokus", func(t *testing.T) {
		runner := dataLimitedRunner("inv-arg-bad")
		out := runArgContractLoop(t, runner, []ct8Resp{
			{content: `{"action":"tool_call","tool":"k8s_read","args":{"bogus":1}}`},
			{content: `{"action":"tool_call","tool":"k8s_read","args":{"nonsense":true}}`},
			{content: argContractFinalReport},
		})
		if out.Err != nil {
			t.Fatalf("Err=%v, čakám nil (bad request → tool_error, loop pokračuje)", out.Err)
		}
		if got := runner.unavailableAttemptSet(); len(got) != 0 {
			t.Fatalf("unavailableAttemptSet = %v, čakám prázdny (unknown arg nesmie byť unavailable pokus)", got)
		}
	})

	t.Run("valid args unavailable vetvu zapíšu", func(t *testing.T) {
		runner := dataLimitedRunner("inv-arg-ok")
		out := runArgContractLoop(t, runner, []ct8Resp{
			{content: `{"action":"tool_call","tool":"k8s_read","args":{}}`},
			{content: argContractFinalReport},
		})
		if out.Err != nil {
			t.Fatalf("Err=%v, čakám nil", out.Err)
		}
		got := runner.unavailableAttemptSet()
		if len(got) != 1 || got[0] != "k8s_read" {
			t.Fatalf("unavailableAttemptSet = %v, čakám [k8s_read] (kontrola: unavailable vetva zapisuje)", got)
		}
	})
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
