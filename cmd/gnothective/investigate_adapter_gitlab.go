package main

// GitLab tool handlers: code search, issues, CI job trace and the create-issue write
// path with its E-14 audit row.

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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// --- investigationExecutor: investigate.Executor nad agentloop -------------

// errGitLabNilClient — formát honest nil-seam erroru pre gitlab_code_search
// (S4b: "gitlab source not configured (nil client); <tool>"
// samostatný text — gitlab nie je observability vrstva ani orbit; env-gated
// nástroj).
const errGitLabNilClient = "gitlab source not configured (nil client); %s"

// runGitLab — gitlab_code_search handler (S4b; read rozšírenie
// requirement S4 — issues search + CI job trace): action (required —
// projects|search|file|issues|job_trace) + search (projects voliteľný; blob
// search aj issues required) + project (search/file/issues/job_trace required)
// + path (file required) + ref (file voliteľný; default HEAD v klientovi) +
// job_id (job_trace required; číslo alebo číselný reťazec); limit (default
// 100, clamp 1..500) → GitLabSearchClient (bounded kompaktný výstup,
// per_page ≤100). tool_call log {tool, ok, investigation_id}.
func (r *mcpToolsRunner) runGitLab(ctx context.Context, client *ingest.GitLabSearchClient, args map[string]any) (string, error) {
	limit, lerr := parseLimitArg(args)
	if lerr != nil {
		return "", lerr
	}
	out, gerr := r.dispatchGitLab(ctx, client, args, limit)
	r.logToolCall(toolGitLabCodeSearch, gerr == nil)
	if gerr != nil {
		return "", gerr
	}
	return out, nil
}

// dispatchGitLab — action dispatch gitlab_code_search (operácie
// issue body WINS; read rozšírenie requirement S4): projects (search
// voliteľný) > search (blob code search, scope=blobs; project aj search
// required) > file (project/path required, ref voliteľný) > issues (issues
// search; project aj search required) > job_trace (project + job_id required;
// plain-text CI log). Chýbajúci/neznámy action = honest error menujúci key.
func (r *mcpToolsRunner) dispatchGitLab(ctx context.Context, client *ingest.GitLabSearchClient, args map[string]any, limit int) (string, error) {
	action, perr := requiredStringArg(args, "action")
	if perr != nil {
		return "", perr
	}
	switch action {
	case "projects":
		search, aerr := optionalStringArg(args, "search")
		if aerr != nil {
			return "", aerr
		}
		return client.Projects(ctx, search, limit)
	case "search":
		project, aerr := requiredStringArg(args, "project")
		if aerr != nil {
			return "", aerr
		}
		search, aerr := requiredStringArg(args, "search")
		if aerr != nil {
			return "", aerr
		}
		return client.BlobSearch(ctx, project, search, limit)
	case "file":
		project, aerr := requiredStringArg(args, "project")
		if aerr != nil {
			return "", aerr
		}
		path, aerr := requiredStringArg(args, "path")
		if aerr != nil {
			return "", aerr
		}
		ref, aerr := optionalStringArg(args, "ref")
		if aerr != nil {
			return "", aerr
		}
		return client.File(ctx, project, path, ref)
	case "issues":
		// requirement S4: issues search — read rozšírenie pre
		// cross-verifikáciu existujúcich issues pred založením nového.
		return r.runGitLabIssues(ctx, client, args, limit)
	case "job_trace":
		// requirement S4: CI job trace — plain-text log behu jobu.
		return r.runGitLabJobTrace(ctx, client, args)
	default:
		return "", fmt.Errorf("tool arg invalid: action %q (expected projects|search|file|issues|job_trace)", action)
	}
}

// runGitLabIssues — issues search akcia gitlab_code_search (requirement
// S4): project + search (required) → SearchIssues (cross-verifikácia
// existujúcich issues). Vlastná funkcia drží dispatchGitLab plochý (kognitívna
// zložitosť — parita s S7 gocognit extrakciou).
func (r *mcpToolsRunner) runGitLabIssues(ctx context.Context, client *ingest.GitLabSearchClient, args map[string]any, limit int) (string, error) {
	project, aerr := requiredStringArg(args, "project")
	if aerr != nil {
		return "", aerr
	}
	search, aerr := requiredStringArg(args, "search")
	if aerr != nil {
		return "", aerr
	}
	return client.SearchIssues(ctx, project, search, limit)
}

// runGitLabJobTrace — CI job trace akcia gitlab_code_search (requirement
// S4): project (required) + job_id (required; JSON číslo → float64 alebo
// číselný reťazec — obsArgInt tolerantnosť) → JobTrace (plain-text CI log,
// bounded tail-keep v klientovi).
func (r *mcpToolsRunner) runGitLabJobTrace(ctx context.Context, client *ingest.GitLabSearchClient, args map[string]any) (string, error) {
	project, aerr := requiredStringArg(args, "project")
	if aerr != nil {
		return "", aerr
	}
	v, present := args["job_id"]
	if !present || v == nil {
		return "", fmt.Errorf("tool arg missing: job_id (integer, required)")
	}
	jobID, jerr := obsArgInt(v)
	if jerr != nil {
		return "", fmt.Errorf("tool arg invalid: job_id: %v", jerr)
	}
	return client.JobTrace(ctx, project, strconv.Itoa(jobID))
}

// --- gitlab_create_issue (requirement S3 — prvý write nástroj) ---------

// Konštanty create-issue handlera (S3): marker label nesie investigation_id
// (idempotency guard — max 1 issue per investigácia; hľadá sa PRED create),
// title prefix bráni kolízii s cudzími issue v projekte, footer description je
// deterministický (testy pinujú presný tvar; investigation_id v tele issue).
const (
	// gitLabInvestigationLabelPrefix — marker label
	// "gnothective-investigation:<investigationID>" (idempotency guard hľadá
	// presne tento label v cieľovom projekte PRED create).
	gitLabInvestigationLabelPrefix = "gnothective-investigation:"
	// gitLabCreateIssueTitlePrefix — povinný prefix titulu issue; ak ho agent
	// už dodal, NEzdvojuje sa (HasPrefix guard).
	gitLabCreateIssueTitlePrefix = "[gnothective]"
	// gitLabCreateIssueGuardLimit — per_page guard dotazu (marker label je
	// unikátny per investigácia → stačí 1; minimálny payload).
	gitLabCreateIssueGuardLimit = 1
	// gitLabCreateIssueMutation — audit_log.mutation hodnota create záznamu
	// (reason-carrier štýl lifecycle sweepu: sémantický label, nie HTTP metóda
	// — tool nie je HTTP mutácia).
	gitLabCreateIssueMutation = "create_issue"
	// gitLabCreateIssueAuditRole — audit_log.role: write smie vykonať LEN
	// analyze fáza (write politika §2.3); rola to zrkadlí.
	gitLabCreateIssueAuditRole = "analyze"
)

// gitLabCreateIssueArgs — parsované argumenty create callu.
type gitLabCreateIssueArgs struct {
	project     string
	title       string
	description string
	labels      []string
}

// runGitLabCreateIssue — gitlab_create_issue handler (requirement S3)
// tenký wrapper drží logToolCall na jednom mieste (jadro je createGitLabIssue;
// go:S3776 — wrappery run*/dispatch* vzor celého súboru).
func (r *mcpToolsRunner) runGitLabCreateIssue(ctx context.Context, client *ingest.GitLabSearchClient, args map[string]any) (string, error) {
	out, cerr := r.createGitLabIssue(ctx, client, args)
	r.logToolCall(toolGitLabCreateIssue, cerr == nil)
	if cerr != nil {
		return "", cerr
	}
	return out, nil
}

// createGitLabIssue — jadro create cesty: args (project/title required;
// description/labels voliteľné) → idempotency guard (existujúca issue
// s marker labelom → vráť ju, ŽIADNY create) → create (title prefix, label
// merge s markerom, description footer s investigation_id; client-side bounds
// title 255 B / description 16 KB surface-uje honest ErrGitLabIssueBounds —
// AK-4) → audit_log riadok per úspešný create. Guard zlyhanie = honest error
// (create sa NEvykoná — idempotencia sa nesmie obísť tichým pokračovaním).
func (r *mcpToolsRunner) createGitLabIssue(ctx context.Context, client *ingest.GitLabSearchClient, args map[string]any) (string, error) {
	req, perr := parseGitLabCreateIssueArgs(args)
	if perr != nil {
		return "", perr
	}
	investigationID := strings.TrimSpace(r.investigationID)
	if investigationID == "" {
		// Bez investigation_id sa nedá postaviť marker label → guard by bol
		// falošný (max 1 issue per investigácia je viazané na ID).
		return "", errors.New("gitlab_create_issue: investigation_id not bound for this run")
	}
	marker := gitLabInvestigationLabelPrefix + investigationID
	existing, gerr := client.IssuesByLabel(ctx, req.project, marker, gitLabCreateIssueGuardLimit)
	if gerr != nil {
		return "", gerr // guard zlyhal → žiadny create (bez overenia nezakladáme)
	}
	if len(existing) > 0 {
		return gitLabCreateIssueExistingText(existing[0]), nil // idempotencia: existuje → vráť ju
	}
	title := gitLabCreateIssueTitle(req.title)
	labels := gitLabCreateIssueLabels(req.labels, marker)
	description := gitLabCreateIssueDescription(req.description, investigationID)
	iss, cerr := client.CreateIssue(ctx, req.project, title, description, labels)
	if cerr != nil {
		return "", cerr // bounds/transport/status chyby surface-uje klient (AK-4)
	}
	r.auditGitLabCreateIssue(ctx, gitLabCreateIssueAudit{
		project: req.project, iid: iss.IID, webURL: iss.WebURL,
		title: title, description: description, labels: labels,
	})
	return "created issue #" + strconv.Itoa(iss.IID) + ": " + iss.WebURL, nil
}

// parseGitLabCreateIssueArgs — arg kontrakt create callu: project + title
// required (non-empty); description voliteľný (footer sa stampuje vždy);
// labels voliteľné — JSON pole stringov ALEBO comma-separated string.
func parseGitLabCreateIssueArgs(args map[string]any) (gitLabCreateIssueArgs, error) {
	project, aerr := requiredStringArg(args, "project")
	if aerr != nil {
		return gitLabCreateIssueArgs{}, aerr
	}
	title, aerr := requiredStringArg(args, "title")
	if aerr != nil {
		return gitLabCreateIssueArgs{}, aerr
	}
	description, aerr := optionalStringArg(args, "description")
	if aerr != nil {
		return gitLabCreateIssueArgs{}, aerr
	}
	labels, aerr := stringListArg(args, "labels")
	if aerr != nil {
		return gitLabCreateIssueArgs{}, aerr
	}
	return gitLabCreateIssueArgs{project: project, title: title, description: description, labels: labels}, nil
}

// gitLabCreateIssueTitle — title prefix guard: agentom dodaný prefix sa
// nezdvojuje (HasPrefix), inak sa prefix pridá s medzerou.
func gitLabCreateIssueTitle(title string) string {
	title = strings.TrimSpace(title)
	if strings.HasPrefix(title, gitLabCreateIssueTitlePrefix) {
		return title
	}
	return gitLabCreateIssueTitlePrefix + " " + title
}

// gitLabCreateIssueLabels — finálne labely: defaulty gnothective,investigation
// + agent labely + marker label (idempotency guard pre ďalšie behy). Dedup
// (prvý výskyt vyhráva — deterministické poradie), prázdne položky sa
// vynechajú.
func gitLabCreateIssueLabels(agentLabels []string, marker string) []string {
	src := make([]string, 0, len(agentLabels)+3)
	src = append(src, "gnothective", "investigation") // default labely (S3)
	src = append(src, agentLabels...)
	src = append(src, marker)
	out := make([]string, 0, len(src))
	seen := make(map[string]bool, len(src))
	for _, l := range src {
		if l == "" || seen[l] {
			continue
		}
		seen[l] = true
		out = append(out, l)
	}
	return out
}

// gitLabCreateIssueDescription — agent markdown + deterministický footer
// s investigation_id (marker aj v tele issue; testy pinujú presný tvar):
// prázdny description → footer-only.
func gitLabCreateIssueDescription(description, investigationID string) string {
	desc := strings.TrimRight(description, "\n")
	if desc != "" {
		desc += "\n\n"
	}
	return desc + "---\ninvestigation_id: " + investigationID + "\n"
}

// gitLabCreateIssueExistingText — odpoveď idempotency guardu (existujúca
// issue): deterministický text pre model (testy pinujú presný tvar).
func gitLabCreateIssueExistingText(ref ingest.GitLabIssueRef) string {
	return "existing issue #" + strconv.Itoa(ref.IID) + ": " + ref.WebURL + " (idempotency guard — no new issue created)"
}

// gitLabCreateIssueAudit — vstup audit zápisu create-issue (issue už
// vytvorená v GitLabe: audit je záznam mutácie, nie jej precondition).
type gitLabCreateIssueAudit struct {
	project     string
	iid         int
	webURL      string
	title       string
	description string
	labels      []string
}

// auditGitLabCreateIssue — E-14 audit_log riadok per úspešný create (issue
// requirement S3; mapovanie polí mirror lifecycle_sweep.go — tool/background
// mutácia, nie HTTP middleware): subject = investigation_id, role = "analyze"
// (write politika — jediná rola, ktorá smie create), endpoint = web_url issue
// (URL nesie aj projekt a iid #N), mutation = "create_issue", email = ""
// (žiadny autentikátor — agent tool), payload_hash = sha256 obsahu create
// requestu (title/description/labels; formát "sha256:<hex>" per D3).
// Zlyhanie zápisu = WARN (mutácia už prebehla — fail-closed by vyžadoval
// revert; mirror lifecycleSweep.once). nil repo (test/minimálne wiringy) →
// skip (mirror auditSweepStore nil-guard).
func (r *mcpToolsRunner) auditGitLabCreateIssue(ctx context.Context, a gitLabCreateIssueAudit) {
	if r.audit == nil {
		return
	}
	h := sha256.New()
	_, _ = h.Write([]byte(a.title + "\x00" + a.description + "\x00" + strings.Join(a.labels, ",")))
	err := r.audit.Create(ctx, store.AuditLog{
		ID:          store.NewID(),
		Ts:          time.Now().UTC(),
		Subject:     strings.TrimSpace(r.investigationID),
		Email:       "",
		Role:        gitLabCreateIssueAuditRole,
		Endpoint:    a.webURL,
		PayloadHash: "sha256:" + hex.EncodeToString(h.Sum(nil)),
		Mutation:    gitLabCreateIssueMutation,
	})
	if err != nil && r.log != nil {
		r.log.Warn("gitlab_create_issue: audit záznam zlyhal (issue už vytvorená)", map[string]any{
			"investigation_id": r.investigationID, "project": a.project, "iid": a.iid, "err": err.Error(),
		})
	}
}

// stringListArg — voliteľný zoznam stringov (JSON pole stringov alebo
// comma-separated string); chýbajúci/nil → nil; iný typ → chyba menujúca key;
// prázdne položky sa vynechávajú (labels kontrakt create-issue).
func stringListArg(args map[string]any, key string) ([]string, error) {
	v, present := args[key]
	if !present || v == nil {
		return nil, nil
	}
	switch val := v.(type) {
	case string:
		return splitCommaList(val), nil
	case []any:
		out := make([]string, 0, len(val))
		for _, item := range val {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("tool arg invalid: %s (string or list of strings, got %T in list)", key, item)
			}
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("tool arg invalid: %s (string or list of strings, got %T)", key, v)
	}
}

// splitCommaList — comma-separated string → neprázdne trimnuté položky.
func splitCommaList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
