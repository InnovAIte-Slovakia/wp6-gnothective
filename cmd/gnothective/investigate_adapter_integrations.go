package main

// Integration tool handlers: dns_resolve, orbit, harbor, argocd, litellm_api and
// zabbix_api, together with their nil-seam error texts.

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
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/citation"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// dnsLookup — minimálny resolver interface pre dns_resolve handler
// S2: "CustomResolver s timeoutom"; AK-2: mock resolver v testoch). *net.Resolver
// ho spĺňa (LookupHost/LookupCNAME/LookupAddr).
type dnsLookup interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
	LookupCNAME(ctx context.Context, host string) (string, error)
	LookupAddr(ctx context.Context, addr string) ([]string, error)
}

// dnsResolveTimeout — strop jedného dns_resolve behu ("CustomResolver
// s timeoutom"); resolver lookupy dedí ctx deadline, nad rámec tool katalógu
// (t30s) drží krátky explicitný strop (DNS lookup má byť rýchly, nie 30 s).
const dnsResolveTimeout = 10 * time.Second

// errOrbitNilClient — formát honest nil-seam erroru pre orbit_executions/
// orbit_env_summary ("orbit source not configured (nil client); <tool>",
// konštanta kvôli Sonar S1192 — literal na 2 call sites). Orbit NIE je
// observability vrstva (loki/prom/tempo), preto samostatný text; per-tool
// pinned tvar je testovaný na bajt (rovnaký princíp ako errObsNilClient).
const errOrbitNilClient = "orbit source not configured (nil client); %s"

// errHarborNilClient — formát honest nil-seam erroru pre harbor_api (issue
// #174 S4a: "harbor source not configured (nil client); <tool>", samostatný
// text — harbor nie je observability vrstva ani orbit; env-gated nástroj).
const errHarborNilClient = "harbor source not configured (nil client); %s"

// errArgoCDNilClient — formát honest nil-seam erroru pre argocd_api (issue
// #174 S4a: "argocd source not configured (nil client); <tool>", samostatný
// text — argocd nie je observability vrstva ani orbit; env-gated nástroj).
const errArgoCDNilClient = "argocd source not configured (nil client); %s"

// errLiteLLMNilClient — formát honest nil-seam erroru pre litellm_api (issue
// #174 S4b: "litellm source not configured (nil client); <tool>", samostatný
// text — litellm nie je observability vrstva ani orbit; staticky inzerovaný
// nástroj s default baseURL → nil len pri explicitne blanknutom env).
const errLiteLLMNilClient = "litellm source not configured (nil client); %s"

// errZabbixNilClient — formát honest nil-seam erroru pre zabbix_api (issue
// #174 S5: "zabbix source not configured (nil client); <tool>", samostatný
// text — zabbix nie je observability vrstva ani orbit; env-gated nástroj).
const errZabbixNilClient = "zabbix source not configured (nil client); %s"

// runDNSResolve — dns_resolve handler (S2): arg hostname (required
// non-empty) → dopredný A/AAAA (+CNAME) lookup, IP vstup → reverzný PTR.
// Vlastný ctx strop dnsResolveTimeout (issue: "CustomResolver s timeoutom");
// nil resolver → net.DefaultResolver (dns_resolve nemá env konfiguráciu → je
// vždy dostupný, žiadny nil-seam error). tool_call log {tool, ok,
// investigation_id}; prázdny výsledok je normálny stav (ok=true, "").
func (r *mcpToolsRunner) runDNSResolve(ctx context.Context, args map[string]any) (string, error) {
	host, perr := requiredStringArg(args, "hostname")
	if perr != nil {
		return "", perr
	}
	resolver := r.dns
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ctx, cancel := context.WithTimeout(ctx, dnsResolveTimeout)
	defer cancel()
	out, qerr := resolveDNS(ctx, resolver, host)
	r.logToolCall(toolDnsResolve, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	return out, nil
}

// resolveDNS — jadro dns_resolve: IP vstup → reverzný PTR (LookupAddr, žiadny
// dopredný lookup), inak dopredný LookupHost (A/AAAA) + best-effort
// LookupCNAME (CNAME chyba sa ignoruje — non-CNAME host odpovie najbližším
// canonical menom; CNAME == vstup po trimnutí bodky sa nevykresľuje).
// Prázdne výsledky → "" (normálny stav, nie chyba); resolver chyba → honest
// error s pôvodnou príčinou (NXDOMAIN/timeout zostávajú matchovateľné cez
// errors.Is / text).
func resolveDNS(ctx context.Context, resolver dnsLookup, host string) (string, error) {
	if net.ParseIP(host) != nil {
		return resolveDNSReverse(ctx, resolver, host)
	}
	addrs, err := resolver.LookupHost(ctx, host)
	if err != nil {
		return "", fmt.Errorf("dns_resolve %s: %w", host, err)
	}
	var cname string
	if cn, cerr := resolver.LookupCNAME(ctx, host); cerr == nil {
		cname = dnsTrimDot(cn)
		if strings.EqualFold(cname, host) {
			cname = "" // CNAME == vstup → nič zaujímavé (non-CNAME host)
		}
	}
	var lines []string
	if len(addrs) > 0 {
		lines = append(lines, "A/AAAA: "+dnsJoinRecords(addrs))
	}
	if cname != "" {
		lines = append(lines, "CNAME: "+cname)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return host + "\n" + strings.Join(lines, "\n"), nil
}

// resolveDNSReverse — reverzný PTR lookup pre IP vstup (LookupAddr); mená sa
// trimujú o koncovú bodku a joinujú PLNÉ (D2 — dôkaz bez stropu).
// Žiadny PTR záznam → "" (normálny stav, napr. neinventarizované IP).
func resolveDNSReverse(ctx context.Context, resolver dnsLookup, addr string) (string, error) {
	names, err := resolver.LookupAddr(ctx, addr)
	if err != nil {
		return "", fmt.Errorf("dns_resolve %s: %w", addr, err)
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n = dnsTrimDot(n); n != "" {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return "", nil
	}
	return addr + "\nPTR: " + dnsJoinRecords(out), nil
}

// dnsTrimDot — DNS mená z resolvera chodia s koncovou bodkou (FQDN tvar);
// výstup je pre agenta čitateľnejší bez nej.
func dnsTrimDot(name string) string {
	return strings.TrimSuffix(strings.TrimSpace(name), ".")
}

// dnsJoinRecords — kompaktný join záznamov ("a, b, c"). Issue #253 D2: dôkaz
// pri zbere je PLNÝ — žiadny strop, žiadny "…(+N)" marker (orezanie patrí až
// renderu do promptu, ktorý ide generickou truncation cestou).
func dnsJoinRecords(records []string) string {
	return strings.Join(records, ", ")
}

// runOrbitExecutions — orbit_executions handler (S3): arg flow
// (required non-empty; cestový segment) → ingest.OrbitClient.RenderExecutions
// (ctx strop drží tool katalóg t30s — ŽIADNY 2 s clamp, ten patrí len
// ingest GetExecutions ceste requirement). Výstup (D2/D6): PLNÉ riadky
// (timestamp | flow | status | window=<from>..<to> | findings=N | VŠETKY
// finding identity | plný prompt) — žiadny strop ani excerpt; od
// requirement render nesie reálny executedAt, incident window a identitu findings.
// Prázdny zoznam = normálny prázdny výsledok — od S-C (requirement
// trieda V) citovateľná prázdna forma "empty run history for <flow>", nie
// holé prázdno. tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runOrbitExecutions(ctx context.Context, client *ingest.OrbitClient, args map[string]any) (string, error) {
	flow, perr := requiredStringArg(args, "flow")
	if perr != nil {
		return "", perr
	}
	out, qerr := client.RenderExecutions(ctx, flow)
	r.logToolCall(toolOrbitExecutions, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	if out == "" {
		out = citableEmptyEnvelope(citation.AbsenceOrbitEmptyRunHistoryPrefix + flow)
	}
	return out, nil
}

// runOrbitEnvSummary — orbit_env_summary handler (S3): bez
// vstupných argumentov (issue body WINS: "Env snapshot pre fingerprint/časové
// okno"; žiadny required arg) → OrbitClient.RenderEnvironmentSummary (LIVE
// tvar: sourceName/sourceContext/state/vitality/errorRate/anomalyRate →
// kompaktné riadky; D2 — dôkaz pri zbere je PLNÝ, všetky zdroje
// bez stropu a bez "…(+N)"; bounded render patrí promptu). Prázdne sources =
// "" (normálny stav). tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runOrbitEnvSummary(ctx context.Context, client *ingest.OrbitClient) (string, error) {
	out, qerr := client.RenderEnvironmentSummary(ctx)
	r.logToolCall(toolOrbitEnvSummary, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	return out, nil
}

// runHarbor — harbor_api handler (S4a): action (required —
// projects|repositories|artifacts per issue operácie) + project (repositories;
// required) + repo (artifacts; required); limit (default 100, clamp 1..500)
// → HarborClient (bounded kompaktný výstup, client drží page_size ≤100).
// tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runHarbor(ctx context.Context, client *ingest.HarborClient, args map[string]any) (string, error) {
	limit, lerr := parseLimitArg(args)
	if lerr != nil {
		return "", lerr
	}
	out, herr := r.dispatchHarbor(ctx, client, args, limit)
	r.logToolCall(toolHarborApi, herr == nil)
	if herr != nil {
		return "", herr
	}
	return out, nil
}

// dispatchHarbor — action dispatch harbor_api (operácie, issue
// body WINS): projects (bez ďalších argov) > repositories (project required)
// > artifacts (repo required; repo meno s "/" klient dvojito enkóduje).
// Chýbajúci/neznámy action = honest error menujúci key.
func (r *mcpToolsRunner) dispatchHarbor(ctx context.Context, client *ingest.HarborClient, args map[string]any, limit int) (string, error) {
	action, perr := requiredStringArg(args, "action")
	if perr != nil {
		return "", perr
	}
	switch action {
	case "projects":
		return client.Projects(ctx, limit)
	case "repositories":
		project, aerr := requiredStringArg(args, "project")
		if aerr != nil {
			return "", aerr
		}
		return client.Repositories(ctx, project, limit)
	case "artifacts":
		repo, aerr := requiredStringArg(args, "repo")
		if aerr != nil {
			return "", aerr
		}
		return client.Artifacts(ctx, repo, limit)
	default:
		return "", fmt.Errorf("tool arg invalid: action %q (expected projects|repositories|artifacts)", action)
	}
}

// runArgoCD — argocd_api handler (S4a): voliteľný application arg
// (prázdny/neprítomný → list GET /api/v1/applications; prítomný → detail GET
// /api/v1/applications/{name}); limit (default 100, clamp 1..500) platí pre
// list. Direct Bearer token v klientovi (frozen-spec v2 #6 — žiadny session
// POST). tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runArgoCD(ctx context.Context, client *ingest.ArgoCDClient, args map[string]any) (string, error) {
	limit, lerr := parseLimitArg(args)
	if lerr != nil {
		return "", lerr
	}
	application, aerr := optionalStringArg(args, "application")
	if aerr != nil {
		return "", aerr
	}
	var out string
	var qerr error
	if application == "" {
		out, qerr = client.Applications(ctx, limit)
	} else {
		out, qerr = client.Application(ctx, application)
	}
	r.logToolCall(toolArgoCDApi, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	return out, nil
}

// litellmResourceDeploymentHealth — hodnota resource enumu litellm_api pre
// per-deployment health (requirement): agregát /metrics/ per deployment
// (api_base + litellm_model_name).
const litellmResourceDeploymentHealth = "deployment_health"

// runLiteLLM — litellm_api handler (review finding D2): REQUIRED resource
// enum {metrics|logs|model_info|health} + voliteľný limit (default 100, clamp
// 1..500; D2 — limit NESTOPKUJE ukladaný dôkaz: logs/model_info/
// metrics/deployment_health sa ukladajú PLNÉ a orezávajú sa až pri renderi do
// promptu; health je single-shot. Arg kontrakt ostáva validovaný, hodnota sa
// pri zbere neuplatňuje).
// (requirement): +deployment_health s voliteľnými filtrami api_base/model
// (pass-through do klienta).
// D4: model je zároveň membership vstup pre resource=health
// (membership riadok healthy|unhealthy|not listed).
// action/models/liveliness kontrakt je ZRUŠENÝ (issue enum WINS) — starý
// action arg je unknown key → hard error ešte pred handlerom (ValidateArgs).
// Neznáma resource HODNOTA → honest enum error menujúci 5 hodnôt. tool_call
// log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runLiteLLM(ctx context.Context, client *ingest.LiteLLMClient, args map[string]any) (string, error) {
	resource, rerr := requiredStringArg(args, "resource")
	if rerr != nil {
		return "", rerr
	}
	if _, lerr := parseLimitArg(args); lerr != nil {
		return "", lerr
	}
	apiBase, aerr := optionalStringArg(args, "api_base")
	if aerr != nil {
		return "", aerr
	}
	model, merr := optionalStringArg(args, "model")
	if merr != nil {
		return "", merr
	}
	out, qerr := dispatchLiteLLMResource(ctx, client, resource, apiBase, model)
	r.logToolCall(toolLiteLLMApi, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	// P-1: metrický help len pre resource=metrics (mená z RETAINED
	// textu; ostatné resource mená metrík nemajú).
	if resource == litellmResourceMetrics {
		out += r.litellmMetricsHelpSuffix(ctx, out)
	}
	return out, nil
}

// dispatchLiteLLMResource — resource dispatch litellm_api (D2): metrics =
// PLNÝ Prometheus text (RAW telo klienta; D2 — orezanie patrí
// renderu do promptu), logs/model_info/deployment_health = plný klientský
// render (limit 0 = bez stropu; S4 — deployment_health už tiež)
// health = plné zoznamy + membership pomenovaného modelu (D4). Neznáma
// hodnota → enum error (parita s pôvodným action error textom).
func dispatchLiteLLMResource(ctx context.Context, client *ingest.LiteLLMClient, resource string, apiBase, model string) (string, error) {
	switch resource {
	case litellmResourceMetrics:
		raw, merr := client.Metrics(ctx)
		if merr != nil {
			return "", merr
		}
		return renderLiteLLMMetrics(raw, 0), nil
	case "logs":
		out, lerr := client.Logs(ctx, 0)
		if lerr != nil {
			return "", lerr
		}
		return liteLLMAbsenceEnvelope(out), nil
	case "model_info":
		return client.ModelInfo(ctx, 0)
	case "health":
		return client.Health(ctx, model)
	case litellmResourceDeploymentHealth:
		out, derr := client.DeploymentHealth(ctx, apiBase, model, 0)
		if derr != nil {
			return "", derr
		}
		return liteLLMAbsenceEnvelope(out), nil
	default:
		return "", fmt.Errorf("tool arg invalid: resource %q (expected metrics|logs|model_info|health|deployment_health)", resource)
	}
}

// liteLLMAbsenceEnvelope — review finding: prázdne hlášky litellm klienta
// (logs „no data …", deployment_health „no deployments match …" /
// „no per-deployment samples …") sú ABSENCIA dôkazu, nie obsah — na ceste
// záznamu dôkazu ich balí do kanonickej citovateľnej prázdnej obálky
// {"text":…,"empty":true} (citableEmptyEnvelope), takže jsonbSafeEvidence ich
// zachová verbatim a citation gate ich klasifikuje ako absence_backing (AK-1).
// Klientske API render cesty ostávajú bez obálky (klient vracia plain text);
// reálny litellm obsah (health riadky, metrics dump, log riadky) sa neobalí
// (AK-2) — detekcia je presná podľa emit kódu klienta.
func liteLLMAbsenceEnvelope(out string) string {
	if !isLiteLLMEmptyNotice(out) {
		return out
	}
	return citableEmptyEnvelope(out)
}

// isLiteLLMEmptyNotice — presný tvar prázdnej hlášky litellm klienta: logs
// a cold notice sú exact; no-match nesie len voliteľný " (…)" filter suffix
// (liteLLMDeploymentFilterSuffix) — preto prefix " (".
func isLiteLLMEmptyNotice(out string) bool {
	switch out {
	case citation.AbsenceLiteLLMLogsEmpty,
		citation.AbsenceLiteLLMDeploymentNoMatch,
		citation.AbsenceLiteLLMDeploymentCold:
		return true
	}
	return strings.HasPrefix(out, citation.AbsenceLiteLLMDeploymentNoMatch+" (")
}

// renderLiteLLMMetrics — Prometheus text → riadky; limit <= 0 = PLNÝ render
// (dôkaz pri zbere nesmie stratiť riadky, D2), kladný limit =
// bounded tail-keep render (prompt-side/volajúci s vlastným stropom).
// Prázdne/blank telo → "". Text ostáva verbatim (žiadny JSON decode).
func renderLiteLLMMetrics(raw string, limit int) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if limit <= 0 {
		return strings.Join(lines, "\n")
	}
	return textutil.RenderBoundedTail(lines, limit)
}

// runZabbix — zabbix_api handler (S5): method voliteľný (default
// problem.get — primárny read op pre koreláciu problémov/hostov), params
// objekt passthrough bounded (JSON-RPC params; limit sa injektuje v klientovi,
// keď chýba), limit (default 100, clamp 1..500) pre bounded render. Read-only
// allowlist (6 metód) vynucuje klient — write metóda vráti honest error ešte
// pred HTTP. tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runZabbix(ctx context.Context, client *ingest.ZabbixClient, args map[string]any) (string, error) {
	method, aerr := optionalStringArg(args, "method")
	if aerr != nil {
		return "", aerr
	}
	if method == "" {
		method = zabbixMethodProblemGet // default podľa issue kontraktu (metódy read-only setu)
	}
	params, perr := zabbixParamsArg(args)
	if perr != nil {
		return "", perr
	}
	limit, lerr := parseLimitArg(args)
	if lerr != nil {
		return "", lerr
	}
	out, qerr := client.Call(ctx, method, params, limit)
	r.logToolCall(toolZabbixApi, qerr == nil)
	if qerr != nil {
		return "", qerr
	}
	// D3: úspešný prázdny výsledok NIE je holé prázdno — vracia sa
	// tá istá citovateľná prázdna obálka ako citableEmptyEnvelope s PRÁVE JEDNÝM
	// hint: riadkom (discovery metadata; verifier ho stripuje, hash ho ignoruje).
	if strings.TrimSpace(out) == "" {
		return citableEmptyEnvelope(zabbixEmptyHint(method)), nil
	}
	return out, nil
}

// zabbixParamsArg — voliteľný `params` objekt (JSON-RPC params passthrough);
// neprítomný/nil → nil (klient si injektuje limit); iný typ → chyba menujúca
// key (strop veľkosti drží klient — bounded passthrough).
func zabbixParamsArg(args map[string]any) (map[string]any, error) {
	v, present := args["params"]
	if !present || v == nil {
		return nil, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("tool arg invalid: params (object, JSON-RPC params, got %T)", v)
	}
	return m, nil
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
