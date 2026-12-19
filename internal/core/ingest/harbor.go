// Harbor API v2.0 klient (requirement S4a) — read-only, thin klient pre
// harbor_api tool handler, modelovaný na house konštruktor-pattern (baseURL +
// voliteľný token + *http.Client, nil klient ⇒ default s 30 s timeoutom):
//
//   - Projects: GET /api/v2.0/projects (read-only zoznam; anonymný read
//     funguje na verejné projekty — live overené 200).
//   - Repositories: GET /api/v2.0/projects/{name}/repositories.
//   - Artifacts: GET /api/v2.0/repositories/{repo}/artifacts?with_scan_overview=true
//     — repository_name sa v ceste DVOJITO URL-enkóduje (swagger: "If it
//     contains slash, encode it twice over with URL encoding. e.g. a/b ->
//     a%2Fb -> a%252Fb"; Harbor router dekóduje raz, API vrstva druhýkrát).
//
// Auth (issue body formát nepinnuje → overené v oficiálnych zdrojoch
// goharbor/harbor): Harbor robot účty = HTTP Basic (robot middleware číta
// req.BasicAuth(), username "robot$<meno>", secret = password; swagger
// securityDefinitions.basic) — NIE Bearer. HARBOR_TOKEN preto nesie celý
// Basic credentials pár "robot$<meno>:<secret>"; prázdny token = anonymný
// read (verejné projekty). 401 (private zdroj bez tokenu) → honest error
// s hintom na HARBOR_TOKEN. Token sa nikdy neloguje ani nevypisuje.
//
// page_size ≤ 100 (swagger maximum); výstup je kompaktný text (bounded
// riadky, per-riadok ~512 bajtov, " | " oddeľovač, tail-keep strop), nie JSON
// blob. Chyby wrapped "ingest: harbor projects|repositories|artifacts: %w"
// (house štýl).
package ingest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

// harborMaxPageSize — swagger maximum page_size (nad → HTTP 400 od Harbor).
const harborMaxPageSize = 100

// HarborClient — read-only Harbor API v2.0 HTTP klient.
type HarborClient struct {
	baseURL string
	// token — Basic credentials pár "robot$<meno>:<secret>" (alebo iný
	// user:pass); prázdny = anonymný read. Nikdy sa neloguje.
	token  string
	client *http.Client
}

// NewHarborClient — konštruktor (house pattern: baseURL + token + *http.Client,
// nil klient ⇒ default s 30 s timeoutom, rovnako ako NewTempoClient). Token sa
// trimuje; prázdny/blank = anonymný read.
func NewHarborClient(baseURL, token string, client *http.Client) *HarborClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &HarborClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		token:   strings.TrimSpace(token),
		client:  client,
	}
}

// harborProject — prvok GET /api/v2.0/projects (live shape: name/project_id/
// repo_count/creation_time/metadata.public).
type harborProject struct {
	Name         string `json:"name"`
	ProjectID    int64  `json:"project_id"`
	RepoCount    int    `json:"repo_count"`
	CreationTime string `json:"creation_time"`
	Metadata     struct {
		Public string `json:"public"`
	} `json:"metadata"`
}

// harborRepository — prvok GET /api/v2.0/projects/{name}/repositories.
type harborRepository struct {
	Name          string `json:"name"`
	ArtifactCount int    `json:"artifact_count"`
	PullCount     int64  `json:"pull_count"`
	UpdateTime    string `json:"update_time"`
}

// harborTag — tag artefaktu (meno; s with_tag=true je tags v odpovedi).
type harborTag struct {
	Name string `json:"name"`
}

// harborScanOverview — prvok scan_overview mapy (kľúč = mime reportu).
type harborScanOverview struct {
	ScanStatus string `json:"scan_status"`
	Severity   string `json:"severity"`
}

// harborArtifact — prvok GET /api/v2.0/repositories/{repo}/artifacts.
type harborArtifact struct {
	Digest       string                        `json:"digest"`
	Size         int64                         `json:"size"`
	PushTime     string                        `json:"push_time"`
	Tags         []harborTag                   `json:"tags"`
	ScanOverview map[string]harborScanOverview `json:"scan_overview"`
}

// Projects — GET /api/v2.0/projects; kompaktné bounded riadky
// (name | id=N | repos=N | public=bool | created=ts).
func (c *HarborClient) Projects(ctx context.Context, limit int) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/api/v2.0/projects?"+harborPageQuery(limit, false))
	if err != nil {
		return "", fmt.Errorf("ingest: harbor projects: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: harbor projects: %w", harborStatusError("harbor projects", status, raw))
	}
	var projects []harborProject
	if err := json.Unmarshal(raw, &projects); err != nil {
		return "", fmt.Errorf("ingest: harbor projects: decode: %w", err)
	}
	lines := make([]string, 0, len(projects))
	for _, p := range projects {
		lines = append(lines, harborProjectRow(p))
	}
	return obsRenderBounded(lines, limit), nil
}

// Repositories — GET /api/v2.0/projects/{name}/repositories (project meno
// single-escape — Harbor project mená nemajú "/"); bounded riadky
// (name | artifacts=N | pulls=N | updated=ts).
func (c *HarborClient) Repositories(ctx context.Context, project string, limit int) (string, error) {
	u := c.baseURL + "/api/v2.0/projects/" + url.PathEscape(project) + "/repositories?" + harborPageQuery(limit, false)
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: harbor repositories: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: harbor repositories: %w", harborStatusError("harbor repositories", status, raw))
	}
	var repos []harborRepository
	if err := json.Unmarshal(raw, &repos); err != nil {
		return "", fmt.Errorf("ingest: harbor repositories: decode: %w", err)
	}
	lines := make([]string, 0, len(repos))
	for _, r := range repos {
		lines = append(lines, harborRepositoryRow(r))
	}
	return obsRenderBounded(lines, limit), nil
}

// Artifacts — GET /api/v2.0/repositories/{repo}/artifacts?with_scan_overview=true
// (cesta; repo meno dvojito enkódované); bounded riadky
// (digest | tags=a,b | size=N | pushed=ts | scan=severity).
func (c *HarborClient) Artifacts(ctx context.Context, repo string, limit int) (string, error) {
	u := c.baseURL + "/api/v2.0/repositories/" + harborRepoPath(repo) + "/artifacts?" + harborPageQuery(limit, true)
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: harbor artifacts: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: harbor artifacts: %w", harborStatusError("harbor artifacts", status, raw))
	}
	var artifacts []harborArtifact
	if err := json.Unmarshal(raw, &artifacts); err != nil {
		return "", fmt.Errorf("ingest: harbor artifacts: decode: %w", err)
	}
	lines := make([]string, 0, len(artifacts))
	for _, a := range artifacts {
		lines = append(lines, harborArtifactRow(a))
	}
	return obsRenderBounded(lines, limit), nil
}

// get — GET s Accept: application/json + voliteľným Basic auth (token
// nenastavený → žiadny Authorization header; anonymný read). Vracia telo +
// status; chyba len pre transport/čítanie (status kontroluje volajúci). Telo
// je vždy čítané s obranným stropom obsMaxBody.
func (c *HarborClient) get(ctx context.Context, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.token)))
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("GET: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, rerr := httpfetch.ReadBounded(resp.Body, obsMaxBody)
	if rerr != nil {
		return nil, resp.StatusCode, fmt.Errorf("read body: %w", rerr)
	}
	return body, resp.StatusCode, nil
}

// harborStatusError — ne-200 status → honest error s krátkym výrezom tela;
// 401 (private projekt/repo bez/nesprávny token) dostáva explicitný hint na
// HARBOR_TOKEN (S4a: private 401 = "configure HARBOR_TOKEN").
func harborStatusError(op string, status int, body []byte) error {
	if len(body) > 512 {
		body = body[:512]
	}
	excerpt := strings.TrimSpace(string(body))
	if status == http.StatusUnauthorized {
		return fmt.Errorf("%s: HTTP %d: %s (private zdroj vyžaduje autentifikáciu — nastav HARBOR_TOKEN, Basic credentials robot$<meno>:<secret>)", op, status, excerpt)
	}
	return fmt.Errorf("%s: HTTP %d: %s", op, status, excerpt)
}

// harborPageQuery — page_size (swagger maximum 100; limit ≤ 0 → default 100)
// + voliteľný with_scan_overview=true.
func harborPageQuery(limit int, withScanOverview bool) string {
	q := url.Values{}
	q.Set("page_size", strconv.Itoa(harborPageSize(limit)))
	if withScanOverview {
		q.Set("with_scan_overview", "true")
	}
	return q.Encode()
}

// harborPageSize — limit → platná page_size (1..harborMaxPageSize; ≤0 →
// default 100). Issue #174: read-only výstup je bounded, viac než 100 riadkov
// na stránku Harbor ani nevie vrátiť.
func harborPageSize(limit int) int {
	if limit <= 0 {
		return obsQueryDefaultLimit
	}
	if limit > harborMaxPageSize {
		return harborMaxPageSize
	}
	return limit
}

// harborRepoPath — repository_name do cesty: DVOJITO URL-enkódovaný
// (swagger: a/b -> a%2Fb -> a%252Fb; bez "/" je výsledok nezmenený).
func harborRepoPath(repo string) string {
	return url.PathEscape(url.PathEscape(repo))
}

// harborProjectRow — "name | id=N | repos=N | public=bool | created=ts"
// (prázdne segmenty sa vynechajú; per-riadok strop 512 B).
func harborProjectRow(p harborProject) string {
	segs := appendNonEmpty(nil, p.Name,
		"id="+strconv.FormatInt(p.ProjectID, 10),
		"repos="+strconv.Itoa(p.RepoCount))
	if p.Metadata.Public != "" {
		segs = append(segs, "public="+p.Metadata.Public)
	}
	segs = appendNonEmpty(segs, "created="+p.CreationTime)
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// harborRepositoryRow — "name | artifacts=N | pulls=N | updated=ts".
func harborRepositoryRow(r harborRepository) string {
	segs := appendNonEmpty(nil, r.Name,
		"artifacts="+strconv.Itoa(r.ArtifactCount),
		"pulls="+strconv.FormatInt(r.PullCount, 10),
		"updated="+r.UpdateTime)
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// harborArtifactRow — "digest | tags=a,b | size=N | pushed=ts | scan=severity"
// (tags bez záznamov → "-"; scan bez scan_overview → "-").
func harborArtifactRow(a harborArtifact) string {
	segs := appendNonEmpty(nil, a.Digest, "tags="+harborTagNames(a.Tags))
	segs = append(segs, "size="+strconv.FormatInt(a.Size, 10))
	segs = appendNonEmpty(segs, "pushed="+a.PushTime)
	segs = append(segs, "scan="+harborScanLabel(a.ScanOverview))
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// harborTagNames — čitateľský zoznam tag mien ("latest,v1"); žiadne tagy
// (untagged artefakt) → "-".
func harborTagNames(tags []harborTag) string {
	names := make([]string, 0, len(tags))
	for _, tag := range tags {
		if name := strings.TrimSpace(tag.Name); name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ",")
}

// harborScanLabel — scan_overview (mapa mime → report) → jedna hodnota:
// prednosť má severity (prvý kľúč abecedne — deterministické), fallback
// scan_status; prázdna mapa → "-".
func harborScanLabel(overview map[string]harborScanOverview) string {
	if len(overview) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(overview))
	for k := range overview {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if sev := strings.TrimSpace(overview[k].Severity); sev != "" {
			return sev
		}
	}
	for _, k := range keys {
		if st := strings.TrimSpace(overview[k].ScanStatus); st != "" {
			return st
		}
	}
	return "-"
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
