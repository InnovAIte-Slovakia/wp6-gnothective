package main

// Observability tool handlers (loki/prom/tempo/sonarqube), their arg parsing and
// the citable-empty forms that keep zero-result queries citable.

// Wiretové adaptéry agent loop zásobníka (requirements
// dispatch F Step 8; #25/#26/#32/#33). Jediné miesto, kde core
// porty (investigate.Executor/DeadLetterSink, agentloop.Evidence*/ReportSink)
// stretnú store repository — vrstvenie §4.5: adaptéry žijú v cmd
// core nesmie importovať store (D5).
//
// Disciplina: wiring-only. Žiadna business logika v adaptéroch — len mapovanie
// polí + nevyhnutná ochrana zápisu (jsonb-safe obálka, DS-08 truncácia je
// volanie agentloop pomôcky, nie lokálna logika).
//
// Per-investigation väzba: agentloop.EvidenceRecorder port NENESIE
// investigation_id (loop.go:81). Recorder sa preto viaže per-run —
// investigationExecutor stavia AgentLoop na každú investigáciu zvlášť
// (čistá konštrukcia, žiadny I/O) a recorder dostane ID do closure.
// Zdieľané zostávajú len stateless závislosti (LLM klient, fetcher, report
// sink, slot allocator).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// obsQueryArgDefaultLimit/obsQueryArgMinLimit/obsQueryArgMaxLimit — limit
// kontrak pre loki_query/prom_query (rozhodnutie 2: default 100, clamp 1..500).
const (
	obsQueryArgDefaultLimit = 100
	obsQueryArgMinLimit     = 1
	obsQueryArgMaxLimit     = 500
)

// errObsNilClient — formát honest nil-seam erroru pre loki_query/prom_query
// ("observability source not configured (nil client); <tool>", konštanta kvôli
// Sonar S1192 — literal duplikovaný na 3 call sites, parita s MCP nil-bridge
// seamom, symetrické pre Loki aj Prom).
const errObsNilClient = "observability source not configured (nil client); %s"

// errSonarQubeNilClient — formát honest nil-seam erroru pre sonarqube_api
// (requirement: "sonar source not configured (nil client); <tool>"
// samostatný text — sonar nie je observability vrstva ani orbit; env-gated
// nástroj, token je povinný).
const errSonarQubeNilClient = "sonar source not configured (nil client); %s"

// dispatchObsTool — observability/orbit raw-query handlery (loki/prom/tempo/
// orbit): vracia (výstup, err, true), keď tool patrí sem; inak ("", nil, false)
// a pokračuje dispatchIntegrationTool. Nil-seam: kontrola na konkrétnom pointri
// (nie v obsQuerier interfaci — ten by typed nil pointer „zneviditeľnil" na
// non-nil interface). S7 (requirement S7, gocognit): extrakcia z Run —
// telo vetiev bez zmeny správania.
func (r *mcpToolsRunner) dispatchObsTool(ctx context.Context, tool string, args map[string]any) (string, error, bool) {
	switch tool {
	case toolLokiQuery, toolLokiLabelValues, toolLokiLabelNames:
		return r.dispatchLokiTool(ctx, tool, args)
	case toolPromQuery:
		if r.promObs == nil {
			return "", fmt.Errorf(errObsNilClient, tool), true
		}
		out, err := r.runObsQuery(ctx, r.promObs, tool, args)
		return out, err, true
	case toolTempoTrace:
		// S2: tempo raw-query handlery (tempoObs klient, rovnaký
		// nil-seam princíp ako loki/prom — kontrola na konkrétnom pointri).
		if r.tempoObs == nil {
			return "", fmt.Errorf(errObsNilClient, tool), true
		}
		out, err := r.runTempoTrace(ctx, r.tempoObs, args)
		return out, err, true
	case toolTempoSearch:
		if r.tempoObs == nil {
			return "", fmt.Errorf(errObsNilClient, tool), true
		}
		out, err := r.runTempoSearch(ctx, r.tempoObs, args)
		return out, err, true
	case toolOrbitExecutions:
		// S3: orbit handlery (orbitObs klient — NO auth per
		// §3.5; samostatný nil-seam text — orbit nie je observability
		// vrstva).
		if r.orbitObs == nil {
			return "", fmt.Errorf(errOrbitNilClient, tool), true
		}
		out, err := r.runOrbitExecutions(ctx, r.orbitObs, args)
		return out, err, true
	case toolOrbitEnvSummary:
		if r.orbitObs == nil {
			return "", fmt.Errorf(errOrbitNilClient, tool), true
		}
		out, err := r.runOrbitEnvSummary(ctx, r.orbitObs)
		return out, err, true
	}
	return "", nil, false
}

// dispatchLokiTool — loki_query / loki_label_values / loki_label_names vetvy
// (zdieľaný in-cluster klient; nil-seam kontrola na konkrétnom pointri).
// Extrakcia z dispatchObsTool (S7 lint: gocyclo > 15) — správanie vetiev bez
// zmeny: loki_query (raw LogQL), label_values (#187 discovery hodnôt),
// label_names (#196 D3 introspekcia kľúčov).
func (r *mcpToolsRunner) dispatchLokiTool(ctx context.Context, tool string, args map[string]any) (string, error, bool) {
	if r.lokiObs == nil {
		return "", fmt.Errorf(errObsNilClient, tool), true
	}
	switch tool {
	case toolLokiQuery:
		out, err := r.runObsQuery(ctx, r.lokiObs, tool, args)
		return out, err, true
	case toolLokiLabelValues:
		out, err := r.runLokiLabelValues(ctx, r.lokiObs, args)
		return out, err, true
	case toolLokiLabelNames:
		out, err := r.runLokiLabelNames(ctx, r.lokiObs)
		return out, err, true
	}
	return "", nil, false
}

// runObsQuery — spoločná cesta pre loki_query/prom_query (rozhodnutie 2:
// arg-parse + QueryRange + tool_call log). nil klient → honest nil-seam error
// (symetrický pre oba nástroje, parita s MCP nil-bridge seamom). ok = úspech
// QueryRange (logovaný do tool_call eventu). Výstup QueryRange je compact text.
// review finding D2: ukladaný dôkaz je PLNÝ — render ide s limitom 0
// (všetky riadky, plné riadky), takže `limit` arg ostáva len VALIDOVANÝ
// kontrakt (parseObsQueryArgs), nie strop dôkazu; fetch strop Loki `?limit`
// sa nemení (QueryRange(0) → doterajší default). Orezanie patrí prompt-side
// renderu. Rediguje ho až tools.RedactOutput (loop.go:923), nie tu.
func (r *mcpToolsRunner) runObsQuery(ctx context.Context, client obsQuerier, tool string, args map[string]any) (string, error) {
	if client == nil {
		return "", fmt.Errorf(errObsNilClient, tool)
	}
	query, from, to, _, perr := parseObsQueryArgs(args, time.Now())
	if perr != nil {
		return "", perr // rozhodnutie 2: invalid arg → honest error (menuje key)
	}
	// D5: filter je deklarovaný len pre prom_query (ValidateArgs ho
	// pre ostatné nástroje odmietne ešte pred handlerom) — prítomný filter
	// ide filtrovanou cestou s citovateľnou absence formou pri nule zhôd.
	filter, ferr := optionalStringArg(args, "filter")
	if ferr != nil {
		return "", ferr
	}
	if filter != "" {
		return r.runObsQueryFiltered(ctx, promFilterQuery{
			client: client, tool: tool, query: query, from: from, to: to, filter: filter, args: args,
		})
	}
	out, qerr := client.QueryRange(ctx, query, from, to, 0)
	if r.log != nil {
		r.log.Info("tool_call", map[string]any{
			"tool":             tool,
			"ok":               qerr == nil,
			"investigation_id": r.investigationID,
		})
	}
	if qerr != nil {
		return "", qerr
	}
	// P-1: TAIL help blok výsledku — jeden kontrakt, tri zdroje
	// (prom metadata / Loki labely / Tempo tagy). Pri prázdnom výsledku ide
	// help do TEXT poľa citovateľnej obálky — counter-proof (0 series) tak
	// nesie polaritu metriky aj sémantiku labelov. E5 (addendum)
	// prázdny loki výsledok uprednostní selector-scoped label help.
	help := r.obsQueryHelp(ctx, tool, query, client, out == "")
	raw := out
	// STAGE C: baseline porovnanie je DEFAULT-ON — prázdny alebo
	// jednobodový výsledok bez `baseline` argumentu spustí meraný baseline ťah
	// (investigate_baseline.go, default okno 6h). Nudge `hint: compare:` sa
	// preto NEskladá: payload nesie meraný `baseline:` riadok (alebo
	// `hint: baseline …` pri nekonkluzívnom porovnaní). Explicitný `baseline`
	// argument nudge nikdy nedostal (#269 machinery).
	baselineNudge := args["baseline"] == nil && !obsBaselineAutoEligible(raw)
	if out == "" {
		// requirement (S2b) + requirement (S-C): nulový výsledok
		// sa NEserializuje ako holé prázdno — jsonbSafeEvidence by z neho
		// zapísal kanonický stamp bez porovnávacej bázy a gate by absenciu
		// claimu nemal proti čomu overiť. Seam = ADAPTER (nie ingest):
		// LokiQueryClient/PromQueryClient QueryRange ostávajú bez zmeny a
		// práve tu sú v scope RAW args → from/to echo verbatim (spec bod B).
		// Od S-C dostáva citovateľnú formu každý obs nástroj (trieda V,
		// ≈2/27 zamietnutých claims), nielen loki_query.
		// D4: TAIL hint blok (discovery metadata) ide PRED help
		// blok — `label help:` ostáva posledný riadok (existujúce TAIL piny)
		// a hint sa skladá LEN z už vyrenderovaného help bloku (žiadny druhý
		// fetch; E5 keyed cache hit-count Δ=0).
		out = obsEmptyCitableFormWithHelp(tool, query, args, obsEmptyHintSuffix(tool, query, help, baselineNudge)+help)
	} else {
		out += obsBaselineNudgeSuffix(baselineNudge, raw) + help
	}
	// review finding: baseline/compare kompozícia (bez baseline argumentu
	// vracia `out` verbatim; druhý ťah + štatistika sú v investigate_baseline.go
	// a internal/core/ingest/obsbaseline.go — mimo decision_points meraných súborov).
	return r.obsBaselineApply(ctx, obsBaselineRequest{
		client: client, tool: tool, query: query, from: from, to: to, args: args,
	}, raw, out)
}

// promSeriesFilterQuerier — filtračná nadstavba Prom klienta (D5)
// drží sa mimo obsQuerier, aby loki cesta ostala bez filtračnej metódy.
type promSeriesFilterQuerier interface {
	QueryRangeFilter(ctx context.Context, promql string, from, to time.Time, limit int, filter *regexp.Regexp) (ingest.PromFilterResult, error)
}

// promFilterQuery — parametre filtrovaného prom_query behu (D5
// zoskupené do structu v S7 remediation: sonar go:S107 — funkcia mala 8
// parametrov). Nenesie správanie: polia sú 1:1 pôvodné argumenty. Issue #253
// D2: limit tu nie je — ukladaný dôkaz je plný (render limit 0).
type promFilterQuery struct {
	client obsQuerier
	tool   string
	query  string
	from   time.Time
	to     time.Time
	filter string
	// args — RAW argumenty volania (review finding: baseline kompozícia ich
	// potrebuje aj na filtrovanej ceste; inak sa nemení správanie).
	args map[string]any
}

// runObsQueryFiltered — prom_query s filtrom (D5). Invalid regexp
// = honest error menujúci filter (nikdy tiché prázdno). Nula zhôd → citovateľná
// absence forma s N = počet sérií PRED filtrom; zhody so vzorkami → PLNÝ
// render (D2: limit 0 = všetky vzorky dôkazu, bez stropu). Filter
// je prom-only (iné nástroje ho nemajú v katalógu).
func (r *mcpToolsRunner) runObsQueryFiltered(ctx context.Context, q promFilterQuery) (string, error) {
	if q.tool != toolPromQuery {
		return "", fmt.Errorf("tool arg invalid: filter: nástroj %s filter nepodporuje (iba prom_query)", q.tool)
	}
	re, rerr := regexp.Compile(q.filter)
	if rerr != nil {
		return "", fmt.Errorf("tool arg invalid: filter %q: %v", q.filter, rerr)
	}
	fq, ok := q.client.(promSeriesFilterQuerier)
	if !ok {
		return "", errors.New("prom_query: klient nepodporuje filter (interná chyba)")
	}
	res, qerr := fq.QueryRangeFilter(ctx, q.query, q.from, q.to, 0, re)
	r.logToolCall(q.tool, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	// P-1: help riadky na TAIL (aj pre absence formy — filter bez
	// zhôd je counter-proof a musí niesť polaritu metriky). Jeden kontrakt
	// (toolHelpSuffix) — filter je prom-only, zdroj je prom metadata.
	help := r.toolHelpSuffix(ctx, q.tool, q.query, q.client)
	raw := res.Text
	baselineReq := obsBaselineRequest{
		client: q.client, tool: q.tool, query: q.query, from: q.from, to: q.to, args: q.args, filterRe: re,
	}
	// STAGE C: default-on porovnanie platí aj na filtrovanej ceste —
	// prázdny/jednobodový výsledok bez `baseline` argumentu spustí meraný ťah
	// (filter sa zachováva) a nudge sa preto NEskladá.
	baselineNudge := q.args["baseline"] == nil && !obsBaselineAutoEligible(raw)
	if res.Text != "" {
		return r.obsBaselineApply(ctx, baselineReq, raw, res.Text+obsBaselineNudgeSuffix(baselineNudge, raw)+help)
	}
	if res.MatchedSeries == 0 {
		return r.obsBaselineApply(ctx, baselineReq, raw, promAbsenceCitableFormWithHelp(q.query, res.TotalSeries, q.filter, obsEmptyBaselineNudge(baselineNudge)+help))
	}
	// Zhoda sérií bez vyrenderovateľných vzoriek — existujúca nula-sérií forma
	// (veta o filtri by klamala: "none matched" neplatí).
	// D4: hint blok aj tu (prázdny help → hint sa neskladá).
	return r.obsBaselineApply(ctx, baselineReq, raw, citableEmptyEnvelope(
		citation.AbsencePromZeroSeriesPrefix+q.query+obsEmptyHintSuffix(q.tool, q.query, help, baselineNudge)+help))
}

// obsQuerier — spoločný podpis QueryRange pre Loki aj Prom klienta (unit-test
// môže podať fake; nil-seam via obsQuerier(nil)).
type obsQuerier interface {
	QueryRange(ctx context.Context, query string, from, to time.Time, limit int) (string, error)
}

// runLokiLabelValues — handler nástroja loki_label_values (requirement
// S3): required arg label (non-empty po TrimSpace — requiredStringArg, house
// idiom) → reálne hodnoty labelu z GET /loki/api/v1/label/<name>/values
// (LokiQueryClient.LabelValues; nahrádza slepé hádanie hodnôt v LogQL
// selectoroch, wildcard zákaz ostáva). Výstup = bounded text (riadok na
// hodnotu, cap obsQueryArgDefaultLimit — rovnaká discovery disciplína ako
// tempo TagValues); prázdna množina → od S-C (requirement, trieda V)
// citovateľná prázdna forma "label <L> has no values", nie holé prázdno.
// Chyby LabelValues sa vracajú nezmenené (honest error do kontextu, tvar
// runObsQuery); tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runLokiLabelValues(ctx context.Context, client *ingest.LokiQueryClient, args map[string]any) (string, error) {
	if client == nil {
		return "", fmt.Errorf(errObsNilClient, toolLokiLabelValues)
	}
	label, perr := requiredStringArg(args, "label")
	if perr != nil {
		return "", perr // invalid arg → honest error (menuje key)
	}
	values, lerr := client.LabelValues(ctx, label, "", 0) // match[] "" = cluster-wide; 0 = bez server-side limitu (bounded render nižšie, #205 P-1)
	if r.log != nil {
		r.log.Info("tool_call", map[string]any{
			"tool":             toolLokiLabelValues,
			"ok":               lerr == nil,
			"investigation_id": r.investigationID,
		})
	}
	if lerr != nil {
		return "", lerr
	}
	out := textutil.RenderBoundedTail(values, obsQueryArgDefaultLimit)
	if out == "" {
		return citableEmptyEnvelope(fmt.Sprintf(citation.AbsenceLokiLabelNoValuesFmt, label)), nil
	}
	return out, nil
}

// runLokiLabelNames — handler nástroja loki_label_names (review finding
// D3): bez argumentov → existujúce MENÁ label kľúčov z GET /loki/api/v1/labels
// (LokiQueryClient.Labels — žiadny nový klientský kód). Mená sa triedia
// (deterministický render), prázdna množina → citovateľná prázdna obálka
// {"text":"0 label names","empty":true} (nie holé prázdno). tool_call log
// {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runLokiLabelNames(ctx context.Context, client *ingest.LokiQueryClient) (string, error) {
	if client == nil {
		return "", fmt.Errorf(errObsNilClient, toolLokiLabelNames)
	}
	raw, lerr := client.Labels(ctx)
	r.logToolCall(toolLokiLabelNames, lerr == nil)
	if lerr != nil {
		return "", lerr
	}
	names := make([]string, 0, len(raw))
	for _, n := range raw {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return citableEmptyEnvelope(citation.AbsenceLokiLabelNamesEmpty), nil
	}
	sort.Strings(names)
	return textutil.RenderBoundedTail(names, obsQueryArgDefaultLimit), nil
}

// predpísaný template textu absence reportu loki_query (requirement)
// "0 entries for <query>[ in <window>]" — review finding ho vlastní
// citation (AbsenceLokiZeroRowsPrefix), producent iba konzumuje.

// Texty citovateľných prázdnych foriem ostatných toolov (requirement
// S-C, trieda V) — od review finding NIE sú lokálne konštanty: jediný
// zdroj tvarov je internal/core/citation/absence_forms.go (template konštanty
// + regexy odvodené z nich). Producent aj klasifikátor preto čítajú TEN ISTÝ
// tvar — druhý zápis (zrkadlo) neexistuje; query/label/flow sa echo-ujú
// verbatim tak, ako ich agent poslal.

// citableEmptyPayload — presný JSON tvar citovateľnej prázdnej formy (kľúče
// "text"+"empty" a ich poradie podľa issue; IsCitableEmpty vyžaduje oba).
// Generalizované z lokiEmptyPayload (requirement, S-C) — tvar bajtovo
// totožný, loki výstup nezmenený.
type citableEmptyPayload struct {
	Text  string `json:"text"`
	Empty bool   `json:"empty"`
}

// citableEmptyEnvelope — zdieľaný deterministický builder citovateľnej
// prázdnej obálky {"text":<text>,"empty":true} pre VŠETKY tooly (requirement
// S-C; extrahované z lokiEmptyCitableForm — loki výstup je
// bajtovo identický). Storage (jsonbSafeEvidence) obálku uloží verbatim
// (IsCitableEmpty passthrough, requirement) MIESTO kanonického stampu
// a citation gate tak dostane porovnávaciu bázu aj pre absence claims nad
// nástrojmi mimo loki_query.
func citableEmptyEnvelope(text string) string {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	// SetEscapeHTML(false): <>& ostávajú bajtovo blízko zdroju (echo disciplína
	// podľa bodu B) — escapuje sa len to, čo JSON musí (napr. úvodzovky v LogQL).
	enc.SetEscapeHTML(false)
	if err := enc.Encode(citableEmptyPayload{Text: text, Empty: true}); err != nil {
		// Nereálne (string+bool do buffera); obrana: NIKDY nevrátiť prázdne
		// bajty — tie by v storage spustili kanonický stamp a strata
		// porovnávacej bázy by sa vrátila.
		return text
	}
	return strings.TrimSuffix(sb.String(), "\n") // Encoder pridáva "\n"
}

// stripHintPayload — hash-only projekcia payloadu (D4 bod 8)
// hint: riadky sú discovery metadata, NIE dôkaz — result_hash sa preto počíta
// z textu citovateľnej prázdnej obálky BEZ hint bloku. Ten istý prázdny
// výsledok s hintom aj bez neho má identický odtlačok (thrash/echo guardy
// nevidia hint ako nový dôkaz). Payload bez hintov, neprázdna obálka aj
// neparsovateľný JSON sa vracajú VERBATIM — existujúce hashe ostávajú
// bajtovo stabilné (Δ=0 na testoch bez hintov). Re-encode ide tým istým
// builderom (citableEmptyEnvelope), takže projekcia je bajtovo totožná s
// formou, ktorú by producent vygeneroval bez hint bloku.
func stripHintPayload(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(citation.HintLinePrefix)) {
		return raw
	}
	var env citableEmptyPayload
	if err := json.Unmarshal(raw, &env); err != nil {
		return []byte(citation.StripHintLines(string(raw)))
	}
	if !env.Empty {
		return raw
	}
	stripped := citation.StripHintLines(env.Text)
	if stripped == env.Text {
		return raw
	}
	return []byte(citableEmptyEnvelope(stripped))
}

// lokiEmptyText — text citovateľnej prázdnej formy loki_query s nulovým počtom
// výsledkových riadkov (requirement) bez obálky: "0 entries for
// <query>[ in <window>]". query aj window sa echo-ujú VERBATIM tak, ako ich
// agent poslal (žiadne preformátovanie relatívnych dĺžok na absolútne časy);
// keď agent from/to neposlal, tvar je bez okna — fallback podľa spec bodu B.
func lokiEmptyText(query string, args map[string]any) string {
	text := citation.AbsenceLokiZeroRowsPrefix + query
	if window := obsWindowEcho(args); window != "" {
		text += " in " + window
	}
	return text
}

// citovateľná absence forma prom_query filtra (D5): query aj filter
// sa echo-ujú VERBATIM (SetEscapeHTML(false) disciplína citableEmptyEnvelope),
// N = počet sérií PRED filtrom. Template vlastní citation
// (AbsencePromNoMatchFmt, review finding) — producent ho iba konzumuje.

// promAbsenceCitableForm — deterministická citovateľná forma pri filtri bez
// zhôd; rovnaký envelope tvar ako ostatné absence formy (IsCitableEmpty ho
// prijme — text má ≥1 token — takže absenceOverride ho môže použiť ako bázu).
func promAbsenceCitableForm(query string, totalSeries int, filter string) string {
	return promAbsenceCitableFormWithHelp(query, totalSeries, filter, "")
}

// promAbsenceCitableFormWithHelp — ako promAbsenceCitableForm + TAIL help blok
// v TEXT poľa (P-1: filter bez zhôd je counter-proof a musí niesť
// polaritu metriky; help="" → bajtovo pôvodná forma).
func promAbsenceCitableFormWithHelp(query string, totalSeries int, filter, help string) string {
	return citableEmptyEnvelope(fmt.Sprintf(citation.AbsencePromNoMatchFmt, query, totalSeries, filter) + help)
}

// obsEmptyCitableFormWithHelp — citovateľná prázdna forma pre obs query
// nástroje (runObsQuery obsluhuje presne loki_query/prom_query): loki echo-uje
// query aj okno verbatim ("0 entries for <query>[ in <window>]"), prom série
// bez okna ("0 series for <query>"). Neznámy tool sem nepatrí — volajúci je
// výhradne runObsQuery. Voliteľný TAIL help blok ide do TEXT poľa
// P-1; help="" → pôvodné tvary) — od residual item 4 (note 7980) ho dostáva
// AJ loki vetva (`label help:` blok; P-1 P-1 core ho loki ceste
// nedával).
func obsEmptyCitableFormWithHelp(tool, query string, args map[string]any, help string) string {
	if tool == toolLokiQuery {
		return citableEmptyEnvelope(lokiEmptyText(query, args) + help)
	}
	return citableEmptyEnvelope(citation.AbsencePromZeroSeriesPrefix + query + help)
}

// obsWindowEcho — verbatim echo okna z RAW args agenta ("from <f>" / "to
// <t>", v poradí from, to; zahrnuté len to, čo agent skutočne poslal). Bez
// relevantných kľúčov → "" (volajúci prepne na fallback tvar bez okna).
// Žiadne preformátovanie hodnôt — len orezanie okrajových bielych znakov.
func obsWindowEcho(args map[string]any) string {
	parts := make([]string, 0, 2)
	for _, key := range []string{"from", "to"} {
		s, ok := args[key].(string)
		if !ok {
			continue
		}
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		parts = append(parts, key+" "+s)
	}
	return strings.Join(parts, " ")
}

// runTempoTrace — tempo_trace handler (S2): arg traceID (required
// non-empty) + limit (default 100, clamp 1..500) → TempoClient.TraceByID.
// 404 (neexistujúci trace) je normálny prázdny výsledok klienta (ok=true);
// od S-C (requirement, trieda V) sa nulový výstup serializuje ako
// citovateľná prázdna forma "0 spans for <traceID>", nie holé prázdno.
// tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runTempoTrace(ctx context.Context, client *ingest.TempoClient, args map[string]any) (string, error) {
	traceID, perr := requiredStringArg(args, "traceID")
	if perr != nil {
		return "", perr
	}
	limit, lerr := parseLimitArg(args)
	if lerr != nil {
		return "", lerr
	}
	out, qerr := client.TraceByID(ctx, traceID, limit)
	r.logToolCall(toolTempoTrace, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	if out == "" {
		out = citableEmptyEnvelope(citation.AbsenceTempoZeroSpansPrefix + traceID)
	}
	return out, nil
}

// runTempoSearch — tempo_search handler (S2): mód podľa argumentov
// (issue operácie): `tag` → tag values, `tags`=true → tag names, inak `query`
// (TraceQL, required non-empty) → search. limit (default 100, clamp 1..500)
// platí pre všetky tri módy. tool_call log. Od P-1 residual item 4
// (note 7980) nesie výsledok na TAIL `tag help:` blok; pri prázdnom výsledku
// ide help VNÚTRI textu citovateľnej obálky (rovnaká disciplína ako prom
// metric help — obálka ostáva validný JSON aj citovateľná).
func (r *mcpToolsRunner) runTempoSearch(ctx context.Context, client *ingest.TempoClient, args map[string]any) (string, error) {
	limit, lerr := parseLimitArg(args)
	if lerr != nil {
		return "", lerr
	}
	out, emptyText, qerr := r.dispatchTempoSearch(ctx, client, args, limit)
	r.logToolCall(toolTempoSearch, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	help := r.toolHelpSuffix(ctx, toolTempoSearch, "", nil)
	if out == "" {
		return citableEmptyEnvelope(emptyText + help), nil
	}
	return out + help, nil
}

// dispatchTempoSearch — mód dispatch tempo_search (operácie, issue
// body WINS): tag (values pre jeden tag) > tags=true (zoznam mien tagov) >
// query (TraceQL search). Neznámy typ `tags` → honest error menujúci key.
// Prázdny výsledok ktoréhokoľvek módu vráti TEXT deterministickej citovateľnej
// prázdnej formy (requirement, S-C, trieda V) — obálku s `tag help:`
// blokom skladá runTempoSearch (P-1 residual item 4).
func (r *mcpToolsRunner) dispatchTempoSearch(ctx context.Context, client *ingest.TempoClient, args map[string]any, limit int) (string, string, error) {
	if tag, ok := args["tag"].(string); ok {
		if tag = strings.TrimSpace(tag); tag != "" {
			out, terr := client.TagValues(ctx, tag, limit)
			return tempoSearchModeResult(out, terr, fmt.Sprintf(citation.AbsenceTempoTagNoValuesFmt, tag))
		}
	}
	if tv, present := args["tags"]; present && tv != nil {
		b, ok := tv.(bool)
		if !ok {
			return "", "", fmt.Errorf("tool arg invalid: tags (boolean, got %T)", tv)
		}
		if b {
			// tags mód (zoznam MEN tagov) nemá žiadne L na echo — template
			// "tag <L> has no values" bez mena, deterministicky.
			out, terr := client.Tags(ctx, limit)
			return tempoSearchModeResult(out, terr, "tag has no values")
		}
	}
	query, perr := requiredStringArg(args, "query")
	if perr != nil {
		return "", "", perr
	}
	out, serr := client.Search(ctx, query, limit)
	return tempoSearchModeResult(out, serr, citation.AbsenceTempoZeroSpansPrefix+query)
}

// tempoSearchModeResult — výsledok jedného tempo_search módu: chyba klienta →
// honest error nezmenene; inak vráti render + TEXT prázdnej formy (requirement
// S-C) — citovateľnú obálku skladá až volajúci (runTempoSearch)
// spolu s `tag help:` blokom, aby help skončil VNÚTRI textu obálky (issue
// #205 P-1 residual item 4). Drží gocognit dispatchTempoSearch na mieste.
func tempoSearchModeResult(out string, err error, emptyText string) (string, string, error) {
	if err != nil {
		return "", "", err
	}
	return out, emptyText, nil
}

// requiredStringArg — required string arg (non-empty po TrimSpace); chyba
// menuje key (rovnaký text ako parseObsQueryArgs, house konvencia).
func requiredStringArg(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", fmt.Errorf("tool arg missing: %s (string, required non-empty)", key)
	}
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("tool arg invalid: %s (string, required non-empty)", key)
	}
	return strings.TrimSpace(s), nil
}

// optionalStringArg — voliteľný string arg (chýbajúci/nil → ""); ne-string
// typ = chyba menujúca key (house konvencia error textov).
func optionalStringArg(args map[string]any, key string) (string, error) {
	v, present := args[key]
	if !present || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("tool arg invalid: %s (string)", key)
	}
	return strings.TrimSpace(s), nil
}

// parseLimitArg — limit arg (default 100, clamp 1..500; zrkadlí limit vetvu
// parseObsQueryArgs — rovnaké konvencie a error texty).
func parseLimitArg(args map[string]any) (int, error) {
	limit := obsQueryArgDefaultLimit
	if lv, present := args["limit"]; present && lv != nil {
		n, lerr := obsArgInt(lv)
		if lerr != nil {
			return 0, fmt.Errorf("tool arg invalid: limit: %v", lerr)
		}
		limit = n
	}
	return clampRange(limit, obsQueryArgMinLimit, obsQueryArgMaxLimit), nil
}

// runSonarQube — sonarqube_api handler (requirement): jediný fixný endpoint
// quality gate (projectKey CONST v klientovi) → žiadne argumenty (args: none v
// katalógu; neznámy kľúč odmietne tools.ValidateArgs ešte pred handlerom).
// Výstup = kompaktný bounded text: stav gate, zlyhávajúce podmienky (alebo
// explicitné "no failing conditions" — AK-4: nikdy ticho prázdny výstup),
// perióda. tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runSonarQube(ctx context.Context, client *ingest.SonarClient) (string, error) {
	out, qerr := client.QualityGateStatus(ctx)
	r.logToolCall(toolSonarQubeApi, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	return out, nil
}

// parseObsQueryArgs — argumenty pre loki_query/prom_query (rozhodnutie 2):
//   - query: string, required non-empty (inak chyba "query").
//   - from/to: optional; RFC3339 (absolútny) ALEBO relatívna dĺžka ("30m",
//     "2h", "-90m"); relatívna = smer "ago" (now-d). Chýbajúce → default
//     (from = now-30m, to = now). Chyba menuje offending key ("from"/"to").
//   - limit: optional int (JSON→float64/int/int64/string), default 100,
//     clamp 1..500. Nečíselný → chyba "limit".
//
// now injektovaný (testy) → deterministický. Malý + unit-testovateľný.
func parseObsQueryArgs(args map[string]any, now time.Time) (query string, from, to time.Time, limit int, err error) {
	qv, ok := args["query"]
	if !ok {
		return "", time.Time{}, time.Time{}, 0, errors.New("tool arg missing: query (string, required non-empty)")
	}
	query, ok = qv.(string)
	if !ok || strings.TrimSpace(query) == "" {
		return "", time.Time{}, time.Time{}, 0, errors.New("tool arg invalid: query (string, required non-empty)")
	}
	from = now.Add(-30 * time.Minute) // default from = now-30m
	to = now                          // default to = now
	if fv, present := args["from"]; present {
		t, aerr := parseObsTime(fv, now)
		if aerr != nil {
			return "", time.Time{}, time.Time{}, 0, fmt.Errorf("tool arg invalid: from: %v", aerr)
		}
		from = t
	}
	if tv, present := args["to"]; present {
		t, aerr := parseObsTime(tv, now)
		if aerr != nil {
			return "", time.Time{}, time.Time{}, 0, fmt.Errorf("tool arg invalid: to: %v", aerr)
		}
		to = t
	}
	limit = obsQueryArgDefaultLimit
	if lv, present := args["limit"]; present && lv != nil {
		n, lerr := obsArgInt(lv)
		if lerr != nil {
			return "", time.Time{}, time.Time{}, 0, fmt.Errorf("tool arg invalid: limit: %v", lerr)
		}
		limit = n
	}
	limit = clampRange(limit, obsQueryArgMinLimit, obsQueryArgMaxLimit)
	return query, from, to, limit, nil
}

// parseObsTime — from/to hodnota: RFC3339Nano/RFC3339 (absolútny) alebo
// relatívna dĺžka cez time.ParseDuration ("30m" atď.; záporná = budúcnosť,
// kladná = ago). Prázdny reťazec/neznamý typ → chyba (caller ju zabalí pod key).
func parseObsTime(v any, now time.Time) (time.Time, error) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("must be RFC3339 string or relative duration, got %T", v)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, errors.New("empty time")
	}
	if t, e := time.Parse(time.RFC3339Nano, s); e == nil {
		return t, nil
	}
	if t, e := time.Parse(time.RFC3339, s); e == nil {
		return t, nil
	}
	if d, e := time.ParseDuration(s); e == nil {
		return now.Add(-d), nil // relatívna dĺžka = ago (kladná → do minulosti)
	}
	return time.Time{}, fmt.Errorf("neplatný čas %q (očakáva sa RFC3339 alebo relatívna dĺžka)", s)
}

// obsArgInt — limit argument na int (JSON čísla decode → float64; prijíma aj
// int/int64/číselný reťazec, zrkadlí agentloop.argInt). Nečíselný → chyba.
func obsArgInt(v any) (int, error) {
	switch n := v.(type) {
	case float64:
		return int(n), nil
	case float32:
		return int(n), nil
	case int:
		return n, nil
	case int64:
		return int(n), nil
	case json.Number:
		if i, e := n.Int64(); e == nil {
			return int(i), nil
		}
		if f, e := n.Float64(); e == nil {
			return int(f), nil
		}
		return 0, fmt.Errorf("nečíselný limit %q", string(n))
	case string:
		i, e := strconv.Atoi(strings.TrimSpace(n))
		if e != nil {
			return 0, e
		}
		return i, nil
	default:
		return 0, fmt.Errorf("must be an integer, got %T", v)
	}
}

// clampRange — n do [lo, hi] (limit clamp 1..500; hi<lo ochrana).
func clampRange(n, lo, hi int) int {
	if n < lo {
		return lo
	}
	if hi < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
