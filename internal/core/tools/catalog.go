package tools

import "time"

// Časové konštanty per-tool timeoutov (F-309: loki/prom 60 s, tempo_search 60 s,
// web 45 s, ostatné 30 s; core evidence 5 s). Pomenuvané aby sa predišlo magic
// numbers a aby timeouty boli menovateľne auditovateľné.
const (
	t60s = 60 * time.Second
	t30s = 30 * time.Second
	t45s = 45 * time.Second
	t5s  = 5 * time.Second
)

// DefaultCatalog — naplní registry EXAKTNE metadátami z F-309:127-148
// (normatívna tabuľka, 18 riadkov) + 3 core evidence nástroje (get_evidence/
// list_problems/refetch_evidence — lokálne store ready, core=true, bez rate
// limitu, 5 s timeout) + gitlab_create_issue (requirement S3 — PRVÝ write
// nástroj) + loki_label_values (requirement S3 — F-311 supplement
// discovery reálnych hodnôt Loki labelov pre presné LogQL selectory; lead-only,
// riadok v S5 write-back) + loki_label_names (review finding D3).
// Celkom 26 registrovaných; externý povrch = 18 F-309 + 2 supplement + 1 write
// + sonarqube_api (requirement) = 22; core = 4 (review finding: memory_write).
//
// Write politika (aktualizovaná requirement S3; pôvodná frozen-spec zásada
// "žiadny write tool nie je registrovaný" je tým ZRUŠENÁ pre jeden nástroj):
// write nástroje SÚ registrované, ale len za súčasného splnenia všetkých
// podmienok — (a) env-gated: inzerujú sa výhradne s nakonfigurovaným klientom
// (gitlab_create_issue: GITLAB_API_BASE+GITLAB_PAT, envGatedToolNames), (b)
// analyze fáza ONLY: dostupné len analyze sub-agentovi (SubAgentToolWhitelist)
// — lead ich neinzeruje ani nevykoná (SubAgentOnlyTools; §2.3 write
// politika "write len v analyze fáze, nie v explorácii"), (c) guardované:
// idempotency guard (max 1 issue per investigácia cez marker label) a (d)
// auditované: audit_log záznam per úspešný create. call_agent ostáva
// ReadOnly=false z iného dôvodu (orchestrácia sub-agentov, nie dátový zápis).
// Ostatných 23 registrovaných nástrojov ostáva read-only (memory_write je
// interný zápis do investigation_memory, nie write do monitorovaného systému).
//
// Handler-y (skutočné volania Loki/Prom/MCP/...) sú requirement (out of scope) —
// registry drží iba metadata + enforcement seam-y.
func DefaultCatalog(r *Registry) error {
	for _, s := range f309Specs() {
		if err := r.Register(s); err != nil {
			return err
		}
	}
	for _, s := range coreSpecs() {
		if err := r.Register(s); err != nil {
			return err
		}
	}
	return nil
}

// f309Specs — externý F-309 povrch + supplemeny + write nástroj (registračné
// poradie Manifestu). (review finding D1): Args pre KAŽDÝ nástroj — kľúče
// extrahované z reálnych handlerov (cmd/gnothective/investigate_adapters.go),
// MCP kľúče z binding matice (internal/core/mcp/bridge.go:157-161,
// live-verified), core evidence kľúč z agentloop promptu/doRefetch.
// Required/enum enforcement ostáva v handleroch; tu je deklarácia +
// unknown-key hard error. Extrakcia (S7 lint: funlen) — poradie riadkov
// bajtovo nezmenené.
func f309Specs() []Spec {
	specs := lokiPromTempoOrbitSpecs()
	specs = append(specs, infraReadSpecs()...)
	return append(specs, integrationSpecs()...)
}

// lokiPromTempoOrbitSpecs — prvých 7 externých riadkov (Loki/Prom/Tempo/
// Orbit). Extrakcia (S7 lint: funlen ≤ 50 na helper) — poradie riadkov
// bajtovo nezmenené.
func lokiPromTempoOrbitSpecs() []Spec {
	return []Spec{
		{Name: "loki_query", Timeout: t60s, RatePerMin: 10, Auth: AuthInCluster, Target: "Loki query_range", Degraded: DegCircuitBreaker, ReadOnly: true,
			// review finding: baseline(string) — posunuté kontrolné okno
			// [from-d, to-d]; druhý query_range + `baseline:` hlavička.
			Args: []ArgSpec{argReq("query"), argOpt("from", ArgString), argOpt("to", ArgString), argLimit(), argOpt("baseline", ArgString)},
			// review finding cookbook — merané pitfally #260: service_name label
			// existuje, app= nie (22 hodnôt bez litellm); log text je lowercase.
			Use: []string{
				`use {service_name="litellm"} |= "error" (service_name label exists); baseline=6h compares a shifted control window`,
				`avoid {app="litellm"} (no such stream) and case-sensitive |= "DEADLINE EXCEEDED" (logs are lowercase)`,
			}},
		// requirement S3: discovery hodnôt Loki labelov (GET /loki/api/v1/
		// label/<name>/values; F-311 supplement, write-back S5) —
		// lead-only (mimo sub-agent whitelistov; SubAgentAllows ho odmietne).
		{Name: "loki_label_values", Timeout: t60s, RatePerMin: 10, Auth: AuthInCluster, Target: "Loki label values", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{argReq("label")}},
		// (review finding D3): introspekcia MEN label kľúčov (GET
		// /loki/api/v1/labels) — agent objaví existujúce kľúče namiesto
		// hádania (JSON introspekcia, F-311 supplement); lead-only (mimo
		// sub-agent whitelistov), args: none.
		{Name: "loki_label_names", Timeout: t60s, RatePerMin: 10, Auth: AuthInCluster, Target: "Loki label names", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{}},
		// D5: filter — voliteľný regexp nad textovou reprezentáciou
		// série (k=v); nematchujúce série sa nevyrenderujú a pri nule zhôd
		// vzniká citovateľná absence forma (promAbsenceCitableForm).
		{Name: "prom_query", Timeout: t60s, RatePerMin: 10, Auth: AuthInCluster, Target: "Prometheus", Degraded: DegCircuitBreaker, ReadOnly: true,
			// review finding: baseline(string) — rovnaký kontrakt ako loki_query
			// (posunuté okno, druhý ťah, `baseline:` hlavička).
			Args: []ArgSpec{argReq("query"), argOpt("from", ArgString), argOpt("to", ArgString), argLimit(), argOpt("filter", ArgString), argOpt("baseline", ArgString)},
			// review finding cookbook — merané pitfally #260: suffix-shortened
			// mená vracajú 0 sérií; instance je host:port (203.0.113.*/198.51.100.*).
			Use: []string{
				`use litellm_deployment_failure_responses_total scoped by label values seen in a prior result; baseline=6h compares a shifted control window`,
				`avoid litellm_deployment_failure_total (suffix shortened, 0 series) and up{instance=~"192.0.2.*"} (instances are host:port)`,
			}},
		{Name: "tempo_trace", Timeout: t30s, RatePerMin: 10, Auth: AuthInCluster, Target: "Tempo /api/traces", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{argReq("traceID"), argLimit()}},
		{Name: "tempo_search", Timeout: t60s, RatePerMin: 10, Auth: AuthInCluster, Target: "Tempo /api/search", Degraded: DegCircuitBreaker, ReadOnly: true,
			// Mód podľa kľúča: tag (values) > tags=true (mená tagov) > query
			// (TraceQL). query je required len v query móde — handler vynucuje.
			Args: []ArgSpec{argOpt("tag", ArgString), argOpt("tags", ArgBool), argOpt("query", ArgString), argLimit()},
			// review finding cookbook — mód dispatch (tag/tags/query) je
			// ground truth handlera (dispatchTempoSearch).
			Use: []string{
				`use {"tags":true} first to learn real tag keys, then tag or TraceQL query`,
				`avoid query without TraceQL braces (service.name=X) and calls with no tag/tags/query`,
			}},
		{Name: "orbit_executions", Timeout: t30s, RatePerMin: 5, Auth: AuthPublicAPI, Target: "Orbit REST", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{argReq("flow")},
			// review finding cookbook — flow je required a musí byť reálne
			// dash-normalizované meno (anchorextract.ProcAnchor).
			Use: []string{
				`use {"flow":"<dash-normalized flow name>"} (lowercase, _ replaced by -)`,
				`avoid raw label with uppercase/spaces ("Regex Error Scanner") - flow must match real name`,
			}},
		{Name: "orbit_env_summary", Timeout: t30s, RatePerMin: 5, Auth: AuthPublicAPI, Target: "Orbit REST", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{}},
	}
}

// infraReadSpecs — infra a read/MCP nástroje (k8s/db/zabbix/web/call_agent/
// gitlab read+write/dns). Extrakcia (S7 lint: funlen) — poradie nezmenené.
func infraReadSpecs() []Spec {
	return []Spec{
		{Name: "k8s_read", Timeout: t30s, RatePerMin: 10, Auth: AuthSAToken, Target: "K8s API", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{}},
		{Name: "db_select", Timeout: t30s, RatePerMin: 5, Auth: AuthPSQLRole, Target: "orbit_logs (SELECT-only)", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{}},
		{Name: "zabbix_api", Timeout: t30s, RatePerMin: 5, Auth: AuthReadOnly, Target: "Zabbix API v6", Degraded: DegInt09, ReadOnly: true,
			Args: []ArgSpec{argOpt("method", ArgString), argOpt("params", ArgObject), argLimit()},
			// review finding cookbook — problem.get vracia len UNRESOLVED
			// historické/resolved problémy vyžadujú recent=true (merané #260).
			Use: []string{
				`use problem.get with params {"recent":true} when historical problems are needed`,
				`avoid plain problem.get expecting resolved problems (returns only UNRESOLVED)`,
			}},
		{Name: "web_search", Timeout: t45s, RatePerMin: 5, Auth: AuthMCP, Target: "exa/jina", Degraded: DegMCPFallback, ReadOnly: true,
			// MCP binding matica: bridge.go:158 (query + numResults).
			Args: []ArgSpec{argReq("query"), argOpt("numResults", ArgInt)}},
		{Name: "web_fetch", Timeout: t45s, RatePerMin: 5, Auth: AuthMCP, Target: "jina", Degraded: DegMCPFallback, ReadOnly: true,
			// MCP binding matica: bridge.go:159 (url).
			Args: []ArgSpec{argReq("url")}},
		{Name: "call_agent", Timeout: t30s, RatePerMin: 0, Auth: AuthInterne, Target: "sub-agent dispatch", Degraded: DegNA, ReadOnly: false,
			Args: []ArgSpec{
				{Name: "type", Type: ArgString, Required: true, Enum: []string{"search", "analyze", "verify"}},
				argOpt("task", ArgString), argOpt("max_tokens", ArgInt)}},
		{Name: "gitlab_code_search", Timeout: t30s, RatePerMin: 5, Auth: AuthPAT, Target: "GitLab API (issues search, CI job trace)", Degraded: DegCircuitBreaker, ReadOnly: true,
			// Akcie: projects|search|file|issues|job_trace; project/path/search/
			// job_id sú required len v príslušnej akcii (handler vynucuje).
			Args: []ArgSpec{
				{Name: "action", Type: ArgString, Required: true,
					Enum: []string{"projects", "search", "file", "issues", "job_trace"}},
				argOpt("project", ArgString), argOpt("path", ArgString), argOpt("search", ArgString),
				argOpt("ref", ArgString), argOpt("job_id", ArgInt), argLimit()}},
		// requirement S3: prvý write nástroj — write politika vyššie
		// (env-gated GITLAB_API_BASE+GITLAB_PAT, analyze-only, idempotent,
		// auditovaný); Target text je jediný agent-visible popis (Manifest).
		{Name: "gitlab_create_issue", Timeout: t30s, RatePerMin: 5, Auth: AuthPAT, Target: "GitLab API (create issue, idempotent)", Degraded: DegCircuitBreaker, ReadOnly: false,
			Args: []ArgSpec{argReq("project"), argReq("title"),
				argOpt("description", ArgString),
				{Name: "labels", Type: ArgString, Desc: "comma-separated or JSON array"}}},
		{Name: "dns_resolve", Timeout: t30s, RatePerMin: 20, Auth: AuthNone, Target: "CoreDNS", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{argReq("hostname")}},
	}
}

// integrationSpecs — env-gated integračné nástroje (argocd/harbor/litellm/
// docs/sonarqube). Extrakcia (S7 lint: funlen) — poradie nezmenené.
func integrationSpecs() []Spec {
	return []Spec{
		{Name: "argocd_api", Timeout: t30s, RatePerMin: 5, Auth: AuthToken, Target: "ArgoCD", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{argOpt("application", ArgString), argLimit()}},
		{Name: "harbor_api", Timeout: t30s, RatePerMin: 5, Auth: AuthRobot, Target: "Harbor", Degraded: DegCircuitBreaker, ReadOnly: true,
			// Akcie: projects|repositories|artifacts; project/repo required len
			// v príslušnej akcii (handler vynucuje).
			Args: []ArgSpec{
				{Name: "action", Type: ArgString, Required: true, Enum: []string{"projects", "repositories", "artifacts"}},
				argOpt("project", ArgString), argOpt("repo", ArgString), argLimit()}},
		{Name: "litellm_api", Timeout: t30s, RatePerMin: 5, Auth: AuthVirtualKey, Target: "LiteLLM", Degraded: DegFallbackModel, ReadOnly: true,
			// (review finding D2): resource enum {metrics,logs,model_info
			// health} (issue enum WINS; liveliness/action zrušené — action je
			// unknown arg → hard error). (review finding D2): limit caps už
			// len deployment_health riadky — dôkaz logs/model_info/metrics sa
			// ukladá PLNÝ (orezáva sa až pri renderi do promptu).
			// (requirement): +deployment_health (per-deployment /metrics/ agregát) s
			// voliteľnými filtrami api_base/model; D4: model je
			// zároveň membership vstup pre resource=health.
			Args: []ArgSpec{
				{Name: "resource", Type: ArgString, Required: true,
					Enum: []string{"metrics", "logs", "model_info", "health", "deployment_health"}},
				argOpt("api_base", ArgString), argOpt("model", ArgString),
				argLimit()},
			// review finding cookbook — resource enum je required; legacy
			// action je od #196 unknown arg → hard error (handler dispatch).
			Use: []string{
				`use {"resource":"health"} or {"resource":"deployment_health","model":"<name>"}`,
				`avoid legacy {"action":"models"} (unknown arg, hard error) and omitting resource`,
			}},
		{Name: "docs_query", Timeout: t30s, RatePerMin: 10, Auth: AuthMCP, Target: "context7 via MCP (bridge T-309)", Degraded: DegMCPFallback, ReadOnly: true,
			// MCP binding matica: bridge.go:160.
			Args: []ArgSpec{argReq("context7CompatibleLibraryID"), argReq("query")}},
		// requirement: stav quality gate SonarQube —
		// GET /api/qualitygates/project_status?projectKey=gnothective (kľúč je
		// CONST v klientovi, zrkadlí CI wiring; žiadny vstup od agenta → args
		// none, rovnako ako orbit_env_summary/k8s_read). Bearer SONAR_TOKEN,
		// env-gated SONAR_HOST_URL (bez klienta sa NEinzeruje).
		{Name: "sonarqube_api", Timeout: t30s, RatePerMin: 5, Auth: AuthToken, Target: "SonarQube quality gate", Degraded: DegCircuitBreaker, ReadOnly: true,
			Args: []ArgSpec{}},
	}
}

// coreSpecs — core nástroje (get_evidence/list_problems/refetch_evidence +
// memory_write, review finding): lokálne ready, bez rate limitu, 5 s timeout.
func coreSpecs() []Spec {
	return []Spec{
		{Name: "get_evidence", Timeout: t5s, RatePerMin: 0, Auth: AuthNone, Target: "evidence store", Degraded: DegNA, ReadOnly: true, Core: true,
			Args: []ArgSpec{argReq("evidence_id")}},
		{Name: "list_problems", Timeout: t5s, RatePerMin: 0, Auth: AuthNone, Target: "problem store", Degraded: DegNA, ReadOnly: true, Core: true,
			Args: []ArgSpec{}},
		{Name: "refetch_evidence", Timeout: t5s, RatePerMin: 0, Auth: AuthNone, Target: "evidence store", Degraded: DegNA, ReadOnly: true, Core: true,
			Args: []ArgSpec{argReq("evidence_id")}},
		// review finding (P2): modelom riadený zápis faktu do investigation_memory
		// počas slučky. ReadOnly=false = zápis do INTERNÉHO store (nie do
		// monitorovaného systému); handluje ho loop-internal intercept
		// (dispatchToolCall), preto nie je v cmd handled mape. evidence_ids ako
		// comma-separated string — ArgSpec nemá pole/list typ a registry
		// validácia neznámeho kľúča je hard error (args.go:140), takže zoznam
		// musí byť skalárny argument.
		{Name: "memory_write", Timeout: t5s, RatePerMin: 0, Auth: AuthNone, Target: "investigation memory", Degraded: DegNA, ReadOnly: false, Core: true,
			Args: []ArgSpec{
				{Name: "fact", Type: ArgString, Required: true, Desc: "max 500 znakov"},
				{Name: "evidence_ids", Type: ArgString, Required: true, Desc: "comma-separated evidence ids (min 1)"},
			}},
	}
}

// argReq — required string argument (katalógová deklarácia; typ je vždy
// ArgString — unparam S7).
func argReq(name string) ArgSpec {
	return ArgSpec{Name: name, Type: ArgString, Required: true}
}

// argOpt — voliteľný argument (katalógová deklarácia).
func argOpt(name, typ string) ArgSpec {
	return ArgSpec{Name: name, Type: typ}
}

// argLimit — spoločný limit argument handlerov (default 100, clamp 1..500 —
// cmd/gnothective/investigate_adapters.go:1727-1729).
func argLimit() ArgSpec {
	return ArgSpec{Name: "limit", Type: ArgInt, Min: 1, Max: 500}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
