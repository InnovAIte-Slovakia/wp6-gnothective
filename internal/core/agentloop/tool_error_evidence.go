package agentloop

// E14 (review finding, item 14) — tool_error evidence obálka
// ZLYHANÝ tool call sa odteraz PERSISTUJE ako evidence záznam (E-05) namiesto
// púhej agent-kontextovej správy. Prečo: bez záznamu nemá model čo citovať pri
// negatívnom výsledku (NXDOMAIN, timeout, 404), takže buď vyfabrikuje
// absence-claim, alebo hypotézu eliminuje bez protidôkazu.
//
// Hranica (zámerne úzka, rozhodnutie orchestrátora):
//   - Record sa deje LEN na lead ceste (dispatchToolCall rerr vetva), teda pre
//     triedy: handler error, per-tool statement timeout, breaker OPEN,
//     rate-limit, unknown tool, bad args. Sub-agent cesta (runTool zdieľaný s
//     dispatchSubAgentAction) záznam NEROBÍ — jej evidence sa merguje inak.
//   - Skip vetvy (D3 tretia po sebe idúca chyba, sub-agent-only guard, requirement
//     identický prázdny výsledok) NErobia záznam: žiadny call sa nevykonal.
//
// Obálka je jediný zdroj pravdy pre diskriminátor v citation balíku
// (citation.IsToolErrorEnvelope číta ToolErrorEnvelopeType) — opačný smer
// importu by bol cyklus (citation už agentloop importuje, pattern
// žiadny druhý výklad slovníka).
//
// Tvar je zámerne DISJUNKTNÝ s prázdnymi obálkami requirements
// ({"text":...,"empty":true}): nemá kľúč "text" ani "empty", takže
// citation.IsEmptyEvidence aj IsCitableEmpty sú preň false — prázdno
// ("tool zbehol, nič nevrátil") a chyba ("tool zlyhal") ostávajú rozlíšiteľné.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	// ToolErrorEnvelopeType — hodnota poľa "type" tool_error obálky
	// (deterministický marker; zdieľaný s citation.IsToolErrorEnvelope).
	ToolErrorEnvelopeType = "tool_error"
	// ToolErrorClassTimeout — trieda chyby pre vypršaný čas (ctx deadline /
	// per-tool statement timeout / zrušený beh): tool sa nestihol ozvať.
	ToolErrorClassTimeout = "timeout"
	// ToolErrorClassError — všetky ostatné triedy (handler error, breaker
	// OPEN, rate-limit, unknown tool, bad args). Taxonómia je zámerne len
	// dvojčlenná — konkrétny dôvod nesie verbatim text chyby.
	ToolErrorClassError = "error"
)

// ToolErrorEnvelope — obsah evidence.raw_result pre zlyhaný tool call.
// Poradie polí = poradie v JSON (deterministické bajty pre HashEvidence).
type ToolErrorEnvelope struct {
	Type  string `json:"type"`  // vždy ToolErrorEnvelopeType
	Tool  string `json:"tool"`  // názov nástroja (trimnutý, ako v Record)
	Query string `json:"query"` // queryOf(tool, args) — rovnaká derivácia ako úspech
	Class string `json:"class"` // ToolErrorClassTimeout | ToolErrorClassError
	Ts    string `json:"ts"`    // RFC3339Nano UTC (l.now())
	Error string `json:"error"` // VERBATIM text chyby (to, čo dostal model)
}

// toolErrorTimestampLayout — pevný layout časovej pečiatky (deterministický
// reťazec; UTC, aby obálka nezávisela od lokálnej zóny runnera).
const toolErrorTimestampLayout = time.RFC3339Nano

// toolErrorClass — mapovanie chyby na dvojčlennú taxonómiu. Deadline aj
// zrušenie ctx patria do "timeout" (tool nedodal výsledok v časovom okne);
// všetko ostatné je "error" s konkrétnym textom v obálke.
func toolErrorClass(cause error) string {
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) {
		return ToolErrorClassTimeout
	}
	return ToolErrorClassError
}

// BuildToolErrorEnvelope — deterministické JSON bajty obálky (jsonb-safe,
// bez I/O). cause nil → prázdny "error" (obálka ostáva platná, ale volajúci
// ju nemá ako vytvoriť: rerr vetva má vždy non-nil chybu).
func BuildToolErrorEnvelope(tool, query string, cause error, ts time.Time) ([]byte, error) {
	env := ToolErrorEnvelope{
		Type:  ToolErrorEnvelopeType,
		Tool:  tool,
		Query: query,
		Class: toolErrorClass(cause),
		Ts:    ts.UTC().Format(toolErrorTimestampLayout),
	}
	if cause != nil {
		env.Error = cause.Error()
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// recordToolErrorEvidence — E14 zápis na lead dispatch chybe: zostaví obálku,
// uloží ju cez EvidenceRecorder port a pripojí vrátené evidence_id do run
// accumulátora (zrkadlí úspechovú cestu runTool, aby ID nebolo pre
// enforceClaimIDContract/pruneKnownEvidenceIDs fantóm — AK-1).
//
// Chyba zápisu sa ZÁMERNE nepropaguje: model už dostal honest tool_error a
// zlyhanie evidence storu nesmie túto správu prebiť ani zmeniť tok behu
// (E14 je best-effort persistencia; AK-2 guard sa aktivuje len vtedy, keď
// záznam naozaj existuje).
func (l *AgentLoop) recordToolErrorEvidence(ctx context.Context, parsed *ModelResponse, cause error, evidenceIDs *[]string) {
	if l.rec == nil || parsed == nil {
		return
	}
	tool := strings.TrimSpace(parsed.Tool)
	query := queryOf(tool, parsed.Args)
	ts := l.now()
	raw, err := BuildToolErrorEnvelope(tool, query, cause, ts)
	if err != nil {
		return
	}
	id, recErr := l.rec.Record(ctx, tool, query, ts, raw)
	if recErr != nil || id == "" {
		return
	}
	*evidenceIDs = append(*evidenceIDs, id)
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
