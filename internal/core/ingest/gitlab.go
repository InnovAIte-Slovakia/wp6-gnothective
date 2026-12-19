// GitLab REST API klient (requirement S4b) — thin klient pre
// gitlab_code_search tool handler (read) + gitlab_create_issue write
// (requirement S3), modelovaný na house konštruktor-pattern
// (baseURL + PAT + *http.Client, nil klient ⇒ default s 30 s timeoutom):
//
// Base URL kontrakt (requirement): GITLAB_API_BASE je root inštancie
// (napr. "https://gitlab.example.com") ALEBO plný API root už s
// "/api/v4" — konštruktor gitLabAPIPathPrefix dopĺňa idempotentne (base
// s prefixom zostáva bez zmeny; trailing "/" sa trimuje). {base} v cestách
// nižšie = takto normalizovaný base URL.
//
//   - Projects: GET {base}/projects?search=&per_page= (bounded kompaktné riadky
//     "id | path_with_namespace"); search prázdny → parameter sa neposiela.
//   - BlobSearch: GET {base}/projects/{id}/search?scope=blobs&search=&per_page=
//     (kompaktné riadky "path:startline | data" — data whitespace-normalizovaná
//     na jeden riadok).
//   - File: GET {base}/projects/{id}/repository/files/{path}?ref= — base64
//     obsah dekódovaný a bounded (4096 B + "…[skrátené]").
//   - SearchIssues (requirement S4): GET {base}/projects/{id}/issues
//     s query search+per_page (kompaktné riadky "#iid | state | title | web_url
//     | labels"; title na jeden riadok, labels join ",").
//   - IssuesByLabel (requirement S3): GET {base}/projects/{id}/issues
//     s query labels+per_page — filtrovaný zoznam pre idempotency guard
//     gitlab_create_issue; vracia štruktúrované GitLabIssueRef (iid + web_url).
//   - JobTrace (requirement S4): GET {base}/projects/{id}/jobs/{job_id}
//     /trace — plain-text CI log, tail-keep bounded na gitLabJobTraceMaxRunes
//     s hlavičkou o smere orezania. requirement: pred telo pribudol
//     štruktúrovaný header — failure_summary (exit_code, last_error_block,
//     trace_bytes) + phase markery (step_script/teardown); tail-keep budget
//     zostáva 8192 (D3 — plný trace sa NEdodáva).
//   - CreateIssue (requirement S3): POST {base}/projects/{id}/issues —
//     JSON body {title, description, labels (join ",")}, 201 → gitLabIssue;
//     client-side bounds title 255 B / description 16 KB pred odoslaním (AK-4).
//
// Auth (issue body WINS): PRIVATE-TOKEN header z GITLAB_PAT; prázdny PAT →
// žiadny header (anonymný prístup — verejné repá fungujú, live sonda vracia
// prázdne pole). 401 → honest error s hintom na GITLAB_PAT. PAT sa nikdy
// neloguje ani nevypisuje.
//
// Cesty: {id} aj {path} idú cez url.PathEscape — projekt id môže byť
// "group/project" a file path obsahuje "/", GitLab vyžaduje percent-encoding
// (%2F). {ref} default "HEAD" (GitLab docs: "Use HEAD to automatically use the
// default branch"; staršie verzie API mali ref povinný, preto ho posielame
// vždy). Výstup je kompaktný text (bounded riadky, per-riadok ~512 bajtov,
// " | " oddeľovač); chyby wrapped "ingest: gitlab <op>: %w" (house štýl).
package ingest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/textutil"
)

// GitLabSearchClient — GitLab REST HTTP klient (read + create issue write).
type GitLabSearchClient struct {
	baseURL string
	// pat — GitLab personal access token (GITLAB_PAT). Prázdny = anonymný
	// prístup (žiadny PRIVATE-TOKEN header). Nikdy sa neloguje.
	pat    string
	client *http.Client
}

// NewGitLabSearchClient — konštruktor (house pattern: baseURL + PAT +
// *http.Client, nil klient ⇒ default s 30 s timeoutom). baseURL sa trimuje
// a normalizuje — chýbajúci gitLabAPIPathPrefix sa doplní idempotentne
// (base už s prefixom zostáva bez zmeny; requirement). PAT sa trimuje
// prázdny/blank = bez PRIVATE-TOKEN headeru.
func NewGitLabSearchClient(baseURL, pat string, client *http.Client) *GitLabSearchClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	baseURL = strings.TrimSuffix(baseURL, "/")
	if !strings.HasSuffix(baseURL, gitLabAPIPathPrefix) {
		baseURL += gitLabAPIPathPrefix
	}
	return &GitLabSearchClient{
		baseURL: baseURL,
		pat:     strings.TrimSpace(pat),
		client:  client,
	}
}

const (
	// gitLabMaxPageSize — GitLab per_page maximum (API default 20, maximum 100).
	gitLabMaxPageSize = 100
	// gitLabFileMaxBytes — strop dekódovaného obsahu súboru v kompaktnom
	// výstupe (file fetch môže vrátiť veľký blob; bounded povinný).
	gitLabFileMaxBytes = 4096
	// gitLabFileDefaultRef — default ref pri file fetchi (GitLab docs: HEAD =
	// default branch; posielame vždy — staršie verzie mali ref povinný).
	gitLabFileDefaultRef = "HEAD"
	// gitLabJobTraceMaxRunes — strop tail-keep výrezu CI trace jobu (runy;
	// parita s budgetom evidence excerptu fetchEvidenceExcerpt 8192). Pád behu
	// je na konci logu, preto tail-keep (textutil.TailKeepChars).
	gitLabJobTraceMaxRunes = 8192
	// gitLabIssueTitleMaxBytes — client-side strop titulu issue v bajtoch
	// (porušenie → ErrGitLabIssueBounds bez HTTP requestu; AK-4).
	gitLabIssueTitleMaxBytes = 255
	// gitLabIssueDescMaxBytes — client-side strop popisu issue v bajtoch
	// (16 KB; porušenie → ErrGitLabIssueBounds bez HTTP requestu; AK-4).
	gitLabIssueDescMaxBytes = 16384
	// gitLabCreateIssueErrFmt — wrap formát chýb CreateIssue (house štýl
	// "ingest: gitlab create issue"; opakovaný prefix ako const — bez dupov).
	gitLabCreateIssueErrFmt = "ingest: gitlab create issue: %w"
	// gitLabProjectsPath — path prefix všetkých GitLab API ciest ("/projects/"),
	// opakovaný naprieč metódami; const namiesto duplikátov (sonar S1192).
	gitLabProjectsPath = "/projects/"
	// gitLabAPIPathPrefix — API path prefix GitLab REST ciest ("/api/v4");
	// konštruktor ho dopĺňa k base URL idempotentne (requirement; parita
	// s Harbor "/api/v2.0" a ArgoCD "/api/v1") — jedna definícia namiesto
	// literálu v ctor logike (sonar S1192).
	gitLabAPIPathPrefix = "/api/v4"
	// gitLabContentTypeJSON — Accept/Content-Type hodnota ("application/json"),
	// zdieľaná get aj post helperom (sonar S1192).
	gitLabContentTypeJSON = "application/json"
	// gitLabQueryPerPage — GitLab API query kľúč veľkosti stránky ("per_page").
	gitLabQueryPerPage = "per_page"
	// gitLabQuerySearch — GitLab API query kľúč fulltext hľadania ("search").
	gitLabQuerySearch = "search"
)

// gitLabProject — projekt podmnožina (id + path_with_namespace stačí pre
// orientáciu agenta; plný projekt objekt má desiatky polí).
type gitLabProject struct {
	ID                int    `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
}

// gitLabBlob — blob search výsledok podmnožina (path/data/startline sú nosné;
// filename/ref/id sa neparsujú — path je kanonický identifikátor).
type gitLabBlob struct {
	Path      string `json:"path"`
	Data      string `json:"data"`
	Startline int    `json:"startline"`
}

// gitLabFile — repository file odpoveď podmnožina (file_path/size/encoding/
// content; content_sha256/blob_id/commit_id sa neparsujú — obsah je nosný).
type gitLabFile struct {
	FilePath string `json:"file_path"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
}

// gitLabIssue — issue podmnožina pre issues search aj create (iid/state/title/
// web_url/labels sú nosné; description/author/milestone sa neparsujú —
// kompaktný riadok stačí; requirement S4+S3).
type gitLabIssue struct {
	IID    int      `json:"iid"`
	Title  string   `json:"title"`
	State  string   `json:"state"`
	WebURL string   `json:"web_url"`
	Labels []string `json:"labels"`
}

// gitLabIssueCreateRequest — POST /issues request body (GitLab API contract:
// labels je comma-joined string, nie pole).
type gitLabIssueCreateRequest struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Labels      string `json:"labels"`
}

// Projects — GET /projects (search voliteľný; per_page ≤ 100); kompaktné
// bounded riadky "id | path_with_namespace".
func (c *GitLabSearchClient) Projects(ctx context.Context, search string, limit int) (string, error) {
	q := url.Values{}
	q.Set(gitLabQueryPerPage, strconv.Itoa(gitLabPageSize(limit)))
	if s := strings.TrimSpace(search); s != "" {
		q.Set(gitLabQuerySearch, s)
	}
	raw, status, err := c.get(ctx, c.baseURL+"/projects?"+q.Encode())
	if err != nil {
		return "", fmt.Errorf("ingest: gitlab projects: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: gitlab projects: %w", gitLabStatusError("gitlab projects", status, raw))
	}
	var list []gitLabProject
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("ingest: gitlab projects: decode: %w", err)
	}
	lines := make([]string, 0, len(list))
	for _, p := range list {
		row := strconv.Itoa(p.ID) + obsSep + gitLabOrDash(p.PathWithNamespace)
		lines = append(lines, obsTruncateLine(row, obsQueryMaxLineBytes))
	}
	return obsRenderBounded(lines, limit), nil
}

// BlobSearch — GET /projects/{id}/search?scope=blobs (id escape cez
// url.PathEscape — "group/project" → %2F); kompaktné riadky
// "path:startline | data" (data na jeden riadok).
func (c *GitLabSearchClient) BlobSearch(ctx context.Context, project, search string, limit int) (string, error) {
	q := url.Values{}
	q.Set("scope", "blobs")
	q.Set(gitLabQuerySearch, strings.TrimSpace(search))
	q.Set(gitLabQueryPerPage, strconv.Itoa(gitLabPageSize(limit)))
	u := c.baseURL + gitLabProjectsPath + url.PathEscape(project) + "/search?" + q.Encode()
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: gitlab blob search: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: gitlab blob search: %w", gitLabStatusError("gitlab blob search", status, raw))
	}
	var list []gitLabBlob
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("ingest: gitlab blob search: decode: %w", err)
	}
	lines := make([]string, 0, len(list))
	for _, b := range list {
		lines = append(lines, gitLabBlobRow(b))
	}
	return obsRenderBounded(lines, limit), nil
}

// File — GET /projects/{id}/repository/files/{path}?ref= (path escape cez
// url.PathEscape — "/" → %2F); ref prázdny → "HEAD". Base64 content sa
// dekóduje (encoding=base64), bounded na gitLabFileMaxBytes. Výstup: hlavička
// "file_path | size=N" + voliteľný dekódovaný obsah na ďalších riadkoch.
func (c *GitLabSearchClient) File(ctx context.Context, project, path, ref string) (string, error) {
	if ref = strings.TrimSpace(ref); ref == "" {
		ref = gitLabFileDefaultRef
	}
	q := url.Values{}
	q.Set("ref", ref)
	u := c.baseURL + gitLabProjectsPath + url.PathEscape(project) + "/repository/files/" + url.PathEscape(path) + "?" + q.Encode()
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: gitlab file: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: gitlab file: %w", gitLabStatusError("gitlab file", status, raw))
	}
	var f gitLabFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return "", fmt.Errorf("ingest: gitlab file: decode: %w", err)
	}
	fp := gitLabOrDash(f.FilePath)
	if fp == "-" {
		fp = gitLabOrDash(path)
	}
	head := obsTruncateLine(fp+obsSep+"size="+strconv.Itoa(f.Size), obsQueryMaxLineBytes)
	if content := gitLabFileContent(f); content != "" {
		return head + "\n" + content, nil
	}
	return head, nil
}

// SearchIssues — GET /projects/{id}/issues?search=&per_page= (id escape cez
// url.PathEscape); kompaktné riadky "#iid | state | title | web_url | labels"
// (labels join ",", prázdne hodnoty → "-", title na jeden riadok). Issue
// requirement S4: read rozšírenie pre cross-verifikáciu existujúcich issues.
func (c *GitLabSearchClient) SearchIssues(ctx context.Context, project, search string, limit int) (string, error) {
	q := url.Values{}
	q.Set(gitLabQuerySearch, strings.TrimSpace(search))
	q.Set(gitLabQueryPerPage, strconv.Itoa(gitLabPageSize(limit)))
	u := c.baseURL + gitLabProjectsPath + url.PathEscape(project) + "/issues?" + q.Encode()
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: gitlab issues: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: gitlab issues: %w", gitLabStatusError("gitlab issues", status, raw))
	}
	var list []gitLabIssue
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("ingest: gitlab issues: decode: %w", err)
	}
	lines := make([]string, 0, len(list))
	for _, iss := range list {
		lines = append(lines, gitLabIssueRow(iss))
	}
	return obsRenderBounded(lines, limit), nil
}

// GitLabIssueRef — minimálny tvar issue pre idempotency guard gitlab_create_
// issue (requirement S3): iid + web_url stačia na rozhodnutie "existuje
// → vráť existujúcu" aj na audit/povrch; plný gitLabIssue ostáva interný.
type GitLabIssueRef struct {
	IID    int
	WebURL string
}

// IssuesByLabel — GET /projects/{id}/issues?labels=&per_page= (id escape cez
// url.PathEscape); filtrovaný zoznam issues podľa labelu (query param labels;
// dvojbodka v markere gnothective-investigation:<id> je URL-encoded, na drôte
// %3A). Search param sa neposiela — guard rieši výhradne label marker.
// requirement S3 (idempotency guard: max 1 issue per investigácia).
func (c *GitLabSearchClient) IssuesByLabel(ctx context.Context, project, label string, limit int) ([]GitLabIssueRef, error) {
	q := url.Values{}
	q.Set("labels", strings.TrimSpace(label))
	q.Set(gitLabQueryPerPage, strconv.Itoa(gitLabPageSize(limit)))
	u := c.baseURL + gitLabProjectsPath + url.PathEscape(project) + "/issues?" + q.Encode()
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("ingest: gitlab issues by label: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("ingest: gitlab issues by label: %w", gitLabStatusError("gitlab issues by label", status, raw))
	}
	var list []gitLabIssue
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("ingest: gitlab issues by label: decode: %w", err)
	}
	refs := make([]GitLabIssueRef, 0, len(list))
	for _, iss := range list {
		refs = append(refs, GitLabIssueRef{IID: iss.IID, WebURL: iss.WebURL})
	}
	return refs, nil
}

// JobTrace — GET /projects/{id}/jobs/{job_id}/trace (id aj job_id escape cez
// url.PathEscape); telo je plain-text CI log (nie JSON). requirement: výstup
// = štruktúrovaný header (failure_summary + phase markery) + tail-keep bounded
// telo na gitLabJobTraceMaxRunes s hlavičkou o smere orezania (pád behu je na
// konci logu); trailing newline orezaný. requirement S4.
func (c *GitLabSearchClient) JobTrace(ctx context.Context, project, jobID string) (string, error) {
	u := c.baseURL + gitLabProjectsPath + url.PathEscape(project) + "/jobs/" + url.PathEscape(jobID) + "/trace"
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: gitlab job trace: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: gitlab job trace: %w", gitLabStatusError("gitlab job trace", status, raw))
	}
	return gitLabJobTraceRender(strings.TrimRight(string(raw), "\n")), nil
}

// --- requirement: failure_summary + phase markery -------------------------
//
// Formát sekcií job trace je overený na tvaroch runnera 18.5.x (kubernetes
// executor) a zachovaný v syntetickom fixture:
//   - marker "section_start:<unix>:<meno>" / "section_end:<unix>:<meno>",
//     voliteľne za ANSI prefixom "\x1b[0K" (trace obsahuje aj "\r\n" konce).
//   - reálne mená sekcií: prepare_executor, prepare_script, get_sources,
//     restore_cache, download_artifacts, step_script, archive_cache,
//     cleanup_file_variables — sekcia "teardown" v trace NEexistuje.
//   - terminálna chyba: "\x1b[31;1mERROR: Job failed: command terminated with
//     exit code 1" resp. "ERROR: Job failed: exit code 1".
//
// Fixture: testdata/gitlab_job_trace_22kb.txt je syntetický trace
// — rovnaké markery, veľkostná aritmetika aj formáty identifikátorov, ale
// všetky hodnoty sú vymyslené; pôvodný reálny log súkromnej inštancie sa do
// exportu nedodáva.
const (
	// gitLabJobTraceSectionKindStart / KindEnd — druhá časť markera
	// "section_<kind>:<unix>:<meno>" (konštanty namiesto opakovaných literálov).
	gitLabJobTraceSectionKindStart = "start"
	gitLabJobTraceSectionKindEnd   = "end"
	// gitLabJobTracePhaseStepScript — fáza behu skriptu jobu (reálna sekcia
	// runnera; môže byť kdekoľvek v trace).
	gitLabJobTracePhaseStepScript = "step_script"
	// gitLabJobTracePhaseTeardown — fáza po skončení skriptu. Runner sekciu s
	// týmto menom NEEMITUJE (viď zoznam vyššie), preto je "teardown"
	// SÉMANTICKÝ rozsah: všetko po section_end step_script (after_script /
	// archive_cache / cleanup_file_variables + terminálna chyba).
	gitLabJobTracePhaseTeardown = "teardown"
	// gitLabJobTraceTerminalErrorMarker — prefix terminálnej chyby jobu v trace
	// (oba reálne tvary začínajú rovnako; exit kód je za fragmentom nižšie).
	gitLabJobTraceTerminalErrorMarker = "ERROR: Job failed"
	// gitLabJobTraceExitCodeMarker — fragment s exit kódom terminálnej chyby.
	gitLabJobTraceExitCodeMarker = "exit code "
	// gitLabJobTraceErrorBlockMaxBytes — strop last_error_block v bajtoch
	// (parita s house stropom kompaktného riadku obsQueryMaxLineBytes).
	gitLabJobTraceErrorBlockMaxBytes = obsQueryMaxLineBytes
)

// gitLabJobTraceRender — kompozícia výstupu job_trace (requirement)
// štruktúrovaný header (failure_summary + phase markery) + bounded tail-keep
// telo. Header sa emituje VŽDY (aj bez orezania) — exit kód a terminálna chyba
// sú rozhodujúce dáta, ktoré satisficing tail výrez ticho zahadzoval; telo drží
// nezmenený tail-keep kontrakt (gitLabJobTraceMaxRunes, D3).
// Prázdny trace → prázdny výstup (house konvencia prázdneho výsledku).
func gitLabJobTraceRender(full string) string {
	if full == "" {
		return ""
	}
	lines := make([]string, 0, 3)
	lines = append(lines, gitLabJobTraceFailureSummaryLine(full))
	lines = append(lines, gitLabJobTracePhaseLines(full)...)
	return strings.Join(lines, "\n") + "\n" + textutil.TailKeepChars(full, gitLabJobTraceMaxRunes)
}

// gitLabJobTraceFailureSummaryLine — jeden marker riadok so štruktúrovaným
// failure_summary: "exit_code=N" LEN ak sa exit kód reálne parsoval z terminálnej
// chyby (žiadna falošná nula), "last_error_block=<quoted>" (terminálna chyba,
// ANSI-stripped, whitespace-normalizovaná, strop 512 B), "trace_bytes=N" =
// veľkosť CELÉHO trace pred tail-keepom (koľko sa oreže).
func gitLabJobTraceFailureSummaryLine(full string) string {
	segs := []string{"failure_summary"}
	block, exitCode, ok := gitLabJobTraceTerminalError(full)
	if ok {
		if exitCode >= 0 {
			segs = append(segs, "exit_code="+strconv.Itoa(exitCode))
		}
		segs = append(segs, "last_error_block="+strconv.Quote(block))
	}
	segs = append(segs, "trace_bytes="+strconv.Itoa(len(full)))
	return "[" + strings.Join(segs, " ") + "]"
}

// gitLabJobTraceTerminalError — terminálna chyba jobu z CELÉHO trace: riadok od
// posledného výskytu markeru po koniec riadku, ANSI-stripped, whitespace-
// normalizovaný, strop gitLabJobTraceErrorBlockMaxBytes. Zámerne LEN riadok
// chyby — riadky za ním sú už len stream/ANSI zvyšky runnera (reálny trace:
// za "…exit code 1" nasleduje "\x1b[0;m" s timestamp prefixom = šum, nie dáta).
// exitCode = -1, ak ho chyba neuvádza (volajúci segment vynechá — "exit status
// 1" zo skriptu NIE je terminálna chyba jobu a neparsuje sa).
func gitLabJobTraceTerminalError(full string) (block string, exitCode int, ok bool) {
	i := strings.LastIndex(full, gitLabJobTraceTerminalErrorMarker)
	if i < 0 {
		return "", -1, false
	}
	line := full[i:]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	line = strings.Join(strings.Fields(gitLabStripANSI(line)), " ")
	return obsTruncateLine(line, gitLabJobTraceErrorBlockMaxBytes), gitLabJobTraceExitCode(line), true
}

// gitLabJobTraceExitCode — exit kód z terminálnej chyby ("… exit code 42");
// -1 ak chýba (žiadna falošná nula). Parsuje sa z NEORIENTÉHO bloku, aby strop
// 512 B nemohol odrezať kód na konci riadku.
func gitLabJobTraceExitCode(block string) int {
	i := strings.LastIndex(block, gitLabJobTraceExitCodeMarker)
	if i < 0 {
		return -1
	}
	rest := block[i+len(gitLabJobTraceExitCodeMarker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return -1
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return -1
	}
	return n
}

// gitLabStripANSI — odstráni CSI escape sekvencie (ESC '[' parametre finálny
// bajt 0x40-0x7E), ktorými runner obaľuje farebné riadky; reálny terminálny
// riadok je "\x1b[31;1mERROR: Job failed: …\x1b[0;m". Osamotený ESC (nie CSI)
// sa zahodí tiež — v kompaktnom riadku nemá význam.
func gitLabStripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			continue
		}
		j := i + 1
		if j < len(s) && s[j] == '[' {
			j++ // za '['; parametre CSI idú po finálny bajt 0x40-0x7E
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
		}
		i = j // preskoč ESC (a pri CSI aj finálny bajt)
	}
	return b.String()
}

// gitLabJobTraceSectionIndex — byte offset markera "section_<kind>:<unix>:<meno>"
// v trace (-1 ak chýba); timestamp sa overuje ako cifry, aby sa prefix nezamenil
// s iným textom.
func gitLabJobTraceSectionIndex(text, kind, name string) int {
	prefix := "section_" + kind + ":"
	from := 0
	for {
		i := strings.Index(text[from:], prefix)
		if i < 0 {
			return -1
		}
		i += from
		if gitLabJobTraceMarkerName(text[i+len(prefix):]) == name {
			return i
		}
		from = i + len(prefix)
	}
}

// gitLabJobTraceMarkerName — meno sekcie zo zvyšku markera "<unix>:<meno>" (""
// ak tvar nesedí: nečíselný/prázdny timestamp alebo prázdne meno).
func gitLabJobTraceMarkerName(rest string) string {
	colon := strings.IndexByte(rest, ':')
	if colon <= 0 {
		return ""
	}
	for i := 0; i < colon; i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return ""
		}
	}
	name := rest[colon+1:]
	end := 0
	for end < len(name) && gitLabJobTraceIdentByte(name[end]) {
		end++
	}
	return name[:end]
}

// gitLabJobTraceIdentByte — znak mena sekcie ([A-Za-z0-9_]; reálne mená
// step_script, cleanup_file_variables, archive_cache_on_failure).
func gitLabJobTraceIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// gitLabJobTracePhaseLines — phase markery výstupu (requirement)
// "[phase=<meno> runes=<start>..<end> kept=<bool>]" pre každú fázu, ktorá
// v trace existuje; offsety sú v RUNOCH plného trace (pred tail-keepom), kept =
// fáza zasahuje do držaného výrezu (vidno ju v tom, čo model dostane). Trace
// bez step_script markera → žiadne markery (nič sa nedomýšľa).
func gitLabJobTracePhaseLines(full string) []string {
	total := utf8.RuneCountInString(full)
	keepFrom := total - gitLabJobTraceMaxRunes
	if keepFrom < 0 {
		keepFrom = 0
	}
	startByte := gitLabJobTraceSectionIndex(full, gitLabJobTraceSectionKindStart, gitLabJobTracePhaseStepScript)
	if startByte < 0 {
		return nil
	}
	start := utf8.RuneCountInString(full[:startByte])
	end := total
	if endByte := gitLabJobTraceSectionIndex(full, gitLabJobTraceSectionKindEnd, gitLabJobTracePhaseStepScript); endByte > startByte {
		end = utf8.RuneCountInString(full[:endByte])
	}
	lines := make([]string, 0, 2)
	if line := gitLabJobTracePhaseLine(gitLabJobTracePhaseStepScript, start, end, keepFrom); line != "" {
		lines = append(lines, line)
	}
	if line := gitLabJobTracePhaseLine(gitLabJobTracePhaseTeardown, end, total, keepFrom); line != "" {
		lines = append(lines, line)
	}
	return lines
}

// gitLabJobTracePhaseLine — jeden "[phase=… runes=a..b kept=true|false]" riadok;
// prázdny rozsah (start >= end) → "" (fáza v trace nie je).
func gitLabJobTracePhaseLine(name string, start, end, keepFrom int) string {
	if start >= end {
		return ""
	}
	return fmt.Sprintf("[phase=%s runes=%d..%d kept=%t]", name, start, end, end > keepFrom)
}

// ErrGitLabIssueBounds — title/description prekročil client-side strop
// (gitLabIssueTitleMaxBytes / gitLabIssueDescMaxBytes); žiadny HTTP request sa
// neposiela (requirement S3, AK-4). errors.Is odlíši porušenie bounds od
// transport/status/decode chýb.
var ErrGitLabIssueBounds = errors.New("ingest: gitlab create issue: bounds")

// CreateIssue — POST /projects/{id}/issues (id escape cez url.PathEscape) s
// JSON telom {title, description, labels (join ",")}; očakáva 201 Created a
// vracia parsovanú gitLabIssue. Bounds title ≤ 255 B / description ≤ 16 KB sa
// kontrolujú client-side PRED odoslaním (AK-4) — porušenie →
// ErrGitLabIssueBounds bez HTTP requestu. requirement S3.
func (c *GitLabSearchClient) CreateIssue(ctx context.Context, projectPath, title, description string, labels []string) (gitLabIssue, error) {
	if len(title) > gitLabIssueTitleMaxBytes {
		return gitLabIssue{}, fmt.Errorf("ingest: gitlab create issue: title %d B > strop %d B: %w",
			len(title), gitLabIssueTitleMaxBytes, ErrGitLabIssueBounds)
	}
	if len(description) > gitLabIssueDescMaxBytes {
		return gitLabIssue{}, fmt.Errorf("ingest: gitlab create issue: description %d B > strop %d B: %w",
			len(description), gitLabIssueDescMaxBytes, ErrGitLabIssueBounds)
	}
	payload, err := json.Marshal(gitLabIssueCreateRequest{
		Title:       title,
		Description: description,
		Labels:      strings.Join(labels, ","),
	})
	if err != nil {
		return gitLabIssue{}, fmt.Errorf("ingest: gitlab create issue: encode: %w", err)
	}
	u := c.baseURL + gitLabProjectsPath + url.PathEscape(projectPath) + "/issues"
	raw, status, err := c.post(ctx, u, payload)
	if err != nil {
		return gitLabIssue{}, fmt.Errorf(gitLabCreateIssueErrFmt, err)
	}
	if status != http.StatusCreated {
		return gitLabIssue{}, fmt.Errorf(gitLabCreateIssueErrFmt, gitLabStatusError("gitlab create issue", status, raw))
	}
	var iss gitLabIssue
	if err := json.Unmarshal(raw, &iss); err != nil {
		return gitLabIssue{}, fmt.Errorf("ingest: gitlab create issue: decode: %w", err)
	}
	return iss, nil
}

// do — spoločný request core get/post helperov (jedna definícia namiesto
// dvoch zrkadlových tiel; requirement remediation 2 — pre-existujúca
// štrukturálna duplikácia bezila sonar new_duplicated_lines_density). Drží
// request konštrukciu, hlavičky, PRIVATE-TOKEN auth (PAT nenastavený → žiadny
// header — anonymný prístup) a obranný strop tela obsMaxBody. Hlavičky
// per-metóda presne ako predtým: Accept vždy, Content-Type iba keď sa posiela
// telo (pôvodne len post). Vracia telo + status; chyba len pre transport/
// čítanie (status kontroluje volajúci); transportná chyba nesie rovnaký prefix
// ako pôvodné helpery ("GET"/"POST" podľa metódy).
func (c *GitLabSearchClient) do(ctx context.Context, method, u string, body []byte) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", gitLabContentTypeJSON)
	if body != nil {
		req.Header.Set("Content-Type", gitLabContentTypeJSON)
	}
	if c.pat != "" {
		req.Header.Set("PRIVATE-TOKEN", c.pat)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, rerr := httpfetch.ReadBounded(resp.Body, obsMaxBody)
	if rerr != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", rerr)
	}
	return raw, resp.StatusCode, nil
}

// get — GET wrapper request core (bez tela; Content-Type sa neposiela).
func (c *GitLabSearchClient) get(ctx context.Context, u string) ([]byte, int, error) {
	return c.do(ctx, http.MethodGet, u, nil)
}

// post — POST wrapper request core (JSON telo ⇒ Accept + Content-Type:
// application/json).
func (c *GitLabSearchClient) post(ctx context.Context, u string, payload []byte) ([]byte, int, error) {
	return c.do(ctx, http.MethodPost, u, payload)
}

// gitLabStatusError — ne-200 status → honest error s krátkym výrezom tela;
// 401 (chýbajúci/neplatný PAT) dostáva explicitný hint na GITLAB_PAT
// (S4b: AK-4 401 surface).
func gitLabStatusError(op string, status int, body []byte) error {
	if len(body) > 512 {
		body = body[:512]
	}
	excerpt := strings.TrimSpace(string(body))
	if status == http.StatusUnauthorized {
		return fmt.Errorf("%s: HTTP %d: %s (chýbajúci/neplatný GitLab PAT — nastav GITLAB_PAT, hlavička PRIVATE-TOKEN)", op, status, excerpt)
	}
	return fmt.Errorf("%s: HTTP %d: %s", op, status, excerpt)
}

// gitLabBlobRow — "path:startline | data" (startline 0/prázdny sa vynechá;
// data whitespace-normalizovaná na jeden riadok; per-riadok strop 512 B).
func gitLabBlobRow(b gitLabBlob) string {
	loc := strings.TrimSpace(b.Path)
	if b.Startline > 0 {
		loc += ":" + strconv.Itoa(b.Startline)
	}
	segs := []string{gitLabOrDash(loc)}
	if data := gitLabSingleLine(b.Data); data != "" {
		segs = append(segs, data)
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// gitLabIssueRow — "#iid | state | title | web_url | labels" (title
// whitespace-normalizovaná na jeden riadok, labels join ",", prázdne hodnoty
// → "-"; per-riadok strop 512 B).
func gitLabIssueRow(iss gitLabIssue) string {
	segs := []string{
		"#" + strconv.Itoa(iss.IID),
		gitLabOrDash(iss.State),
		gitLabOrDash(gitLabSingleLine(iss.Title)),
		gitLabOrDash(iss.WebURL),
		gitLabOrDash(strings.Join(iss.Labels, ",")),
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// gitLabSingleLine — whitespace-normalizácia viacriadkovej blob data na jeden
// riadok (rovnaká kultúra ako orbitPromptExcerpt; bez nej by jedna blob data
// rozbila "jeden výsledok = jeden riadok" bounded kontrakt).
func gitLabSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// gitLabFileContent — obsah súboru: encoding "base64" → dekód; inak raw.
// Base64 telo môže obsahovať zalomenia (GitLab ich vkladá), preto whitespace
// pred dekódovaním odstránený. Dekód zlyhá → raw obsah (honest fallback, nič
// sa nestratí). Výsledok bounded cez obsTruncateLine (rune-safe, "…[skrátené]").
func gitLabFileContent(f gitLabFile) string {
	content := f.Content
	if strings.EqualFold(strings.TrimSpace(f.Encoding), "base64") {
		if dec, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(content), "")); err == nil {
			content = string(dec)
		}
	}
	return obsTruncateLine(strings.TrimRight(content, "\n"), gitLabFileMaxBytes)
}

// gitLabPageSize — limit → platná per_page (1..gitLabMaxPageSize; ≤0 →
// obsQueryDefaultLimit, >100 → 100 — GitLab maximum).
func gitLabPageSize(limit int) int {
	if limit <= 0 {
		limit = obsQueryDefaultLimit
	}
	if limit > gitLabMaxPageSize {
		return gitLabMaxPageSize
	}
	return limit
}

// gitLabOrDash — prázdna hodnota → "-" (stabilné stĺpce v kompaktnom riadku).
func gitLabOrDash(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return "-"
	}
	return s
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
