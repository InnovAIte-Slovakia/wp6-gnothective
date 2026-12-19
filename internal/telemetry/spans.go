package telemetry

// Span kontrakt (§2.8 Traces, F-701): mená s nízkou
// kardinalitou + atribúty, ktoré nesmú obsahovať raw dotazy/PII.

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ScopeName — instrumentation scope: identifikuje túto knižnicu ako zdroj
// spanov (nie službu, tá je v atribútoch resource).
const ScopeName = "gnothective-telemetry"

// Span mená s nízkou kardinalitou — KONŠTANTY, nie šablóny (§2.8:
// "Span names low-cardinality (bez IDs, query stringov, raw URLs, PII)").
// Identifikátory investigácie/patžia do ATTRIBUTE, nikdy do mena spanu.
const (
	// SpanInvestigationRun — koreňový span jednej investigácie (F-701).
	SpanInvestigationRun = "investigation.run"
	// SpanLLMCall — jeden LLM call (token count ide do atribútov, F-701).
	SpanLLMCall = "llm.call"
	// SpanToolLokiQuery — volanie toolu loki_query.
	SpanToolLokiQuery = "tool.loki_query"
)

// Prefixy pre odvodené mená (tool registry je bounded zoznam).
const (
	SpanToolPrefix = "tool."
	SpanLLMPrefix  = "llm."
)

// Atribútové kľúče spanov. gen_ai.* sú mená OTEL GenAI semconv (dokumentované
// v §2.8 ako gen_ai_client_token_usage_total pre metriky — pre span
// atribúty používame ustálené gen_ai.* kľúče, v balíku nie sú inde).
const (
	// AttrDBQuerySummary — ZREDIGOVANÝ súhrn dotazu (§2.8: "Query hodnoty
	// v spanoch len zredigované/nízkokardinalitné (db.query.summary,
	// nie raw SQL/LogQL)").
	AttrDBQuerySummary = attribute.Key("db.query.summary")
	// AttrToolName — bounded menu toolu z registry.
	AttrToolName = attribute.Key("gnothective.tool")
	// AttrInvestigationID — ID investigácie (na spane povolené, v mene nie).
	AttrInvestigationID = attribute.Key("gnothective.investigation.id")
	// AttrLLMModel / AttrLLMInputTokens / AttrLLMOutputTokens — F-701
	// "span per LLM call s token count".
	AttrLLMModel        = attribute.Key("gen_ai.request.model")
	AttrLLMInputTokens  = attribute.Key("gen_ai.usage.input_tokens")
	AttrLLMOutputTokens = attribute.Key("gen_ai.usage.output_tokens")
)

// internalSpanName — povolený tvar interného mena: malé písmená, čísla,
// podtržník a bodka (domain.action). Bez IDs, bez diakritiky.
var internalSpanName = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9_]+)*$`)

// httpSpanName — HTTP span podľa route template (§2.8: "HTTP span podľa route
// template (POST /api/v1/investigations)"). {param} je súčasť template,
// konkrétne hodnoty v ňom byť nesmú.
var httpSpanName = regexp.MustCompile(`^[A-Z]+ /[A-Za-z0-9/_.:{}-]*$`)

// maxSpanNameLen — strop dĺžky; dlhé mená sú zvyčajne príznak, že sa do mena
// dostala data (query, URL, ID).
const maxSpanNameLen = 64

// ToolSpanName — span name pre tool volanie: tool.<registry-name>.
// Registry je bounded, preto je výsledná kardinalita bounded.
// Nepovolené znakove mená (napr. z externally-kontrolovanej MCP menovky)
// vracajú chybu namiesto toho, aby vytvorili vysoko-kardinalitné span name.
func ToolSpanName(tool string) (string, error) {
	name := strings.TrimSpace(tool)
	if name == "" {
		return "", errors.New("telemetry: prázdny názov toolu")
	}
	full := SpanToolPrefix + name
	if err := ValidateSpanName(full); err != nil {
		return "", fmt.Errorf("telemetry: tool %q má nepovolené menu pre span: %w", tool, err)
	}
	return full, nil
}

// ValidateSpanName — stráž nízkej kardinality. Dva povolené tvary:
// interný "domain.action" a HTTP "METHOD /route/template".
// Vracia chybu pre mená, ktoré vyzerajú na dáta (IDs, query string, URL).
func ValidateSpanName(name string) error {
	if name == "" {
		return errors.New("telemetry: prázdne meno spanu")
	}
	if len(name) > maxSpanNameLen {
		return fmt.Errorf("telemetry: meno spanu %q je dlhšie ako %d znakov", name, maxSpanNameLen)
	}
	if httpSpanName.MatchString(name) {
		// Route template s {param} je OK; concrete hodnoty (/users/42) nie sú
		// zakázateľné regexom, preto kontrola: žiadny segment, ktorý vyzerá
		// ako ID (dlhý hex/číslo ≥ 8 znakov).
		if looksLikeConcreteID(name) {
			return fmt.Errorf("telemetry: HTTP span name %q obsahuje concrete ID (použi route template)", name)
		}
		return nil
	}
	if internalSpanName.MatchString(name) {
		return nil
	}
	return fmt.Errorf("telemetry: nepovolené meno spanu %q (povolené: domain.action alebo METHOD /route/template)", name)
}

// hexIDLike — segment, ktorý vyzerá ako uuid/hex digest/dlhé číslo.
var hexIDLike = regexp.MustCompile(`/[0-9a-f]{8,}(/|$)|/[0-9]{6,}(/|$)`)

func looksLikeConcreteID(name string) bool { return hexIDLike.MatchString(name) }

// HTTPSpanName — meno pre HTTP server span z route templateu. Prázdny
// template NIKDY nepadne na raw path (to je presne tá vysoká kardinalita,
// ktorú §2.8 zakazuje) — v tom prípade zostáva len METHOD.
func HTTPSpanName(method, routeTemplate string) string {
	method = strings.ToUpper(strings.TrimSpace(method))
	routeTemplate = strings.TrimSpace(routeTemplate)
	if routeTemplate == "" || !strings.HasPrefix(routeTemplate, "/") {
		return method
	}
	name := method + " " + routeTemplate
	if err := ValidateSpanName(name); err != nil {
		return method
	}
	return name
}

// SetDBQuerySummary — zapíše zredigovaný súhrn dotazu na span. Raw dotaz sa
// nikdy nezapisuje (§2.8); funkcia je no-op pre net recording span.
func SetDBQuerySummary(span trace.Span, summary string) {
	if span == nil || !span.IsRecording() {
		return
	}
	span.SetAttributes(AttrDBQuerySummary.String(summary))
}

// SetInvestigationID — identifikátor investigácie na span (attribute, nie name).
func SetInvestigationID(span trace.Span, id string) {
	if span == nil || !span.IsRecording() || id == "" {
		return
	}
	span.SetAttributes(AttrInvestigationID.String(id))
}

// TokenAttrs — atribúty pre llm.call span (F-701 token count).
func TokenAttrs(model string, inputTokens, outputTokens int64) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, 3)
	if model != "" {
		attrs = append(attrs, AttrLLMModel.String(model))
	}
	if inputTokens >= 0 {
		attrs = append(attrs, AttrLLMInputTokens.Int64(inputTokens))
	}
	if outputTokens >= 0 {
		attrs = append(attrs, AttrLLMOutputTokens.Int64(outputTokens))
	}
	return attrs
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
