// ArgoCD REST API klient (requirement S4a) — read-only, thin klient pre
// argocd_api tool handler, modelovaný na house konštruktor-pattern (baseURL +
// voliteľný token + *http.Client, nil klient ⇒ default s 30 s timeoutom):
//
//   - Applications: GET /api/v1/applications (list; odpoveď {"items":[…]},
//     bounded kompaktné riadky).
//   - Application: GET /api/v1/applications/{name} (single objekt).
//
// Auth (frozen-spec v2 #6, LOCKED): direct `Authorization: Bearer
// <ARGOCD_AUTH_TOKEN>` na GEToch — ŽIADNY session POST (token je v demu
// pre-generovaný). Prázdny token → žiadny header (transport ho neposiela;
// anonymná cesta skončí 401 od servera). 401 live shape
// {"error":"no session information","code":16} → honest error s hintom na
// ARGOCD_AUTH_TOKEN. Token sa nikdy neloguje ani nevypisuje.
//
// Výstup je kompaktný text (bounded riadky, per-riadok ~512 bajtov, " | "
// oddeľovač): name | sync=<status> | health=<status> | rev=<revision>
// (rev segment sa vynechá, keď revision chýba). Chyby wrapped
// "ingest: argocd applications|application: %w" (house štýl). Všetky polia
// (metadata.name, status.sync.status/revision, status.health.status) overené
// proti application.proto (api-docs; camelCase JSON mená).
package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ArgoCDClient — read-only ArgoCD REST HTTP klient.
type ArgoCDClient struct {
	baseURL string
	// token — ArgoCD bearer token (pre-generovaný v demu; frozen-spec v2 #6).
	// Prázdny = žiadny header. Nikdy sa neloguje.
	token  string
	client *http.Client
}

// NewArgoCDClient — konštruktor (house pattern: baseURL + token + *http.Client,
// nil klient ⇒ default s 30 s timeoutom, rovnako ako NewHarborClient). Token
// sa trimuje; prázdny/blank = bez Authorization headeru.
func NewArgoCDClient(baseURL, token string, client *http.Client) *ArgoCDClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &ArgoCDClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		token:   strings.TrimSpace(token),
		client:  client,
	}
}

// argoCDMetadata — ObjectMeta podmnožina (json "name").
type argoCDMetadata struct {
	Name string `json:"name"`
}

// argoCDSyncStatus — status.sync podmnožina (status + revision; revision =
// proto pole, JSON "revision").
type argoCDSyncStatus struct {
	Status   string `json:"status"`
	Revision string `json:"revision"`
}

// argoCDHealthStatus — status.health podmnožina (status).
type argoCDHealthStatus struct {
	Status string `json:"status"`
}

// argoCDAppStatus — status podmnožina (sync + health).
type argoCDAppStatus struct {
	Sync   argoCDSyncStatus   `json:"sync"`
	Health argoCDHealthStatus `json:"health"`
}

// argoCDApp — Application podmnožina (metadata + status; spec/operation sa
// neparsujú — čítame len sync/health stav).
type argoCDApp struct {
	Metadata argoCDMetadata  `json:"metadata"`
	Status   argoCDAppStatus `json:"status"`
}

// argoCDAppList — ApplicationList odpoveď ({"items":[…]}; metadata obálka sa
// neparsuje).
type argoCDAppList struct {
	Items []argoCDApp `json:"items"`
}

// Applications — GET /api/v1/applications; kompaktné bounded riadky
// (name | sync=… | health=… | rev=…).
func (c *ArgoCDClient) Applications(ctx context.Context, limit int) (string, error) {
	raw, status, err := c.get(ctx, c.baseURL+"/api/v1/applications")
	if err != nil {
		return "", fmt.Errorf("ingest: argocd applications: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: argocd applications: %w", argoCDStatusError("argocd applications", status, raw))
	}
	var list argoCDAppList
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("ingest: argocd applications: decode: %w", err)
	}
	lines := make([]string, 0, len(list.Items))
	for _, a := range list.Items {
		lines = append(lines, argoCDAppRow(a))
	}
	return obsRenderBounded(lines, limit), nil
}

// Application — GET /api/v1/applications/{name} (meno single-escape); rovnaký
// kompaktný riadok ako list (detail je jeden objekt, nie items obálka).
func (c *ArgoCDClient) Application(ctx context.Context, name string) (string, error) {
	u := c.baseURL + "/api/v1/applications/" + url.PathEscape(name)
	raw, status, err := c.get(ctx, u)
	if err != nil {
		return "", fmt.Errorf("ingest: argocd application: %w", err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("ingest: argocd application: %w", argoCDStatusError("argocd application", status, raw))
	}
	var app argoCDApp
	if err := json.Unmarshal(raw, &app); err != nil {
		return "", fmt.Errorf("ingest: argocd application: decode: %w", err)
	}
	return argoCDAppRow(app), nil
}

// get — GET s Accept: application/json + voliteľným Bearer auth (token
// nenastavený → žiadny Authorization header). Vracia telo + status; chyba len
// pre transport/čítanie (status kontroluje volajúci) — zdieľaná implementácia
// obsHTTPGetBearer (requirement S7: dupl fix, spoločná s litellm).
func (c *ArgoCDClient) get(ctx context.Context, u string) ([]byte, int, error) {
	return obsHTTPGetBearer(ctx, c.client, u, c.token)
}

// argoCDStatusError — ne-200 status → honest error s krátkym výrezom tela;
// 401 (no session information — chýbajúci/neplatný token) dostáva explicitný
// hint na ARGOCD_AUTH_TOKEN (frozen-spec v2 #6: AK-4 401 surface).
func argoCDStatusError(op string, status int, body []byte) error {
	if len(body) > 512 {
		body = body[:512]
	}
	excerpt := strings.TrimSpace(string(body))
	if status == http.StatusUnauthorized {
		return fmt.Errorf("%s: HTTP %d: %s (chýbajúca/neplatná ArgoCD session — nastav ARGOCD_AUTH_TOKEN, GETy nesú Authorization: Bearer <token>)", op, status, excerpt)
	}
	return fmt.Errorf("%s: HTTP %d: %s", op, status, excerpt)
}

// argoCDAppRow — "name | sync=<status> | health=<status> | rev=<revision>"
// (sync/health bez hodnoty → "-"; rev segment sa vynechá, keď revision chýba;
// per-riadok strop 512 B).
func argoCDAppRow(a argoCDApp) string {
	segs := []string{
		argoCDOrDash(a.Metadata.Name),
		"sync=" + argoCDOrDash(a.Status.Sync.Status),
		"health=" + argoCDOrDash(a.Status.Health.Status),
	}
	if rev := strings.TrimSpace(a.Status.Sync.Revision); rev != "" {
		segs = append(segs, "rev="+rev)
	}
	return obsTruncateLine(strings.Join(segs, obsSep), obsQueryMaxLineBytes)
}

// argoCDOrDash — prázdna hodnota → "-" (stabilné stĺpce v kompaktnom riadku).
func argoCDOrDash(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return "-"
	}
	return s
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
