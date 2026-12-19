// SonarQube quality gate klient (requirement) — read-only, thin klient pre
// sonarqube_api tool handler, modelovaný na house konštruktor-pattern (baseURL +
// token + *http.Client, nil klient ⇒ default s 30 s timeoutom):
//
//   - QualityGateStatus: GET {host}/api/qualitygates/project_status?
//     projectKey=gnothective (presná cesta `qualitygates` bez podčiarknika,
//     parameter `projectKey`, NIE `project`; live sonda 2026-10-24 vrátila 200
//     s týmto tvarom — FCT-2026-1023-004 o odstránení QG endpointov sa na tomto
//     endpointe NEpotvrdila, live evidence vyhráva).
//
// Auth: BEARER ONLY — `Authorization: Bearer <SONAR_TOKEN>`; basic auth vracia
// 403. Prázdny token → klient sa nevyrobí (nil-seam v cmd vrstve). Token sa
// nikdy neloguje ani nevypisuje (menuje sa len meno premennej).
//
// Výstup je kompaktný text (bounded riadky): riadok stavu gate, riadky
// zlyhávajúcich podmienok, riadok periódy. Žiadna zlyhávajúca podmienka →
// explicitné "no failing conditions" (AK-4: nikdy ticho prázdny výstup).
// Chyby wrapped "ingest: sonar quality_gate: %w" (house štýl).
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

// SonarProjectKey — projektový kľúč gnothective. CONST, nie argument: zrkadlí
// CI zapojenie (.gitlab-ci.yml: sonar-scanner -Dsonar.projectKey="gnothective");
// pozor na componentKeys=gnothective, NIE gnothective:gnothective
// (FCT-2026-1006-004).
const SonarProjectKey = "gnothective"

// sonarQualityGatePath — presná cesta quality gate endpointu (množné číslo
// "qualitygates", bez podčiarknika).
const sonarQualityGatePath = "/api/qualitygates/project_status"

// Konštanty renderu odpovede.
const (
	// sonarNoFailingConditions — explicitný text pre stav bez zlyhávajúcich
	// podmienok (AK-4: NIE prázdny výstup).
	sonarNoFailingConditions = "no failing conditions"
	// sonarConditionStatusError — status hodnota zlyhávajúcej podmienky.
	sonarConditionStatusError = "ERROR"
	// sonarDash — hodnota pre prázdne pole v kompaktnom riadku.
	sonarDash = "-"
)

// SonarClient — read-only SonarQube quality gate HTTP klient.
type SonarClient struct {
	baseURL string
	// token — SonarQube user token (Bearer-only; basic auth = 403).
	// Nikdy sa neloguje.
	token  string
	client *http.Client
}

// NewSonarClient — konštruktor (house pattern: baseURL + token + *http.Client,
// nil klient ⇒ default s 30 s timeoutom, rovnako ako NewArgoCDClient/
// NewLiteLLMClient). Token sa trimuje; prázdny/blank = bez Authorization
// headeru (server odpovie 401 — cmd vrstva nil-seam klienta už vtedy nevyrába).
func NewSonarClient(baseURL, token string, client *http.Client) *SonarClient {
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &SonarClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		token:   strings.TrimSpace(token),
		client:  client,
	}
}

// sonarCondition — jedna quality gate podmienka (polia podľa live odpovede).
type sonarCondition struct {
	Status         string `json:"status"`
	MetricKey      string `json:"metricKey"`
	Comparator     string `json:"comparator"`
	ErrorThreshold string `json:"errorThreshold"`
	ActualValue    string `json:"actualValue"`
}

// sonarPeriod — perióda porovnania (mode + parameter = sha verzie).
type sonarPeriod struct {
	Mode      string `json:"mode"`
	Parameter string `json:"parameter"`
}

// sonarProjectStatus — projectStatus blok odpovede.
type sonarProjectStatus struct {
	Status            string           `json:"status"`
	Conditions        []sonarCondition `json:"conditions"`
	IgnoredConditions bool             `json:"ignoredConditions"`
	Period            sonarPeriod      `json:"period"`
}

// sonarQualityGateResponse — celá odpoveď (projectStatus + caycStatus; cayc
// sa nerenderuje — gate stav nesie projectStatus).
type sonarQualityGateResponse struct {
	ProjectStatus sonarProjectStatus `json:"projectStatus"`
}

// QualityGateStatus — GET /api/qualitygates/project_status?projectKey=
// <SonarProjectKey>: stav gate + zlyhávajúce podmienky + perióda v kompaktnom
// bounded texte. Žiadna zlyhávajúca podmienka → explicitné "no failing
// conditions". 401/403 → honest error s hintom na SONAR_TOKEN (Bearer-only).
func (c *SonarClient) QualityGateStatus(ctx context.Context) (string, error) {
	const op = "ingest: sonar quality_gate"
	raw, status, err := c.get(ctx, c.qualityGateURL())
	if err != nil {
		return "", fmt.Errorf("%s: %w", op, err)
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("%s: %w", op, sonarStatusError(op, status, raw))
	}
	var resp sonarQualityGateResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return "", fmt.Errorf("%s: decode: %w", op, err)
	}
	return sonarQualityGateText(resp.ProjectStatus), nil
}

// qualityGateURL — endpoint s pevným projektovým kľúčom (parameter projectKey).
func (c *SonarClient) qualityGateURL() string {
	q := url.Values{}
	q.Set("projectKey", SonarProjectKey)
	return c.baseURL + sonarQualityGatePath + "?" + q.Encode()
}

// get — GET s Accept: application/json + Bearer auth (token nenastavený →
// žiadny header). Zdieľaná implementácia obsHTTPGetBearer (requirement S7).
func (c *SonarClient) get(ctx context.Context, u string) ([]byte, int, error) {
	return obsHTTPGetBearer(ctx, c.client, u, c.token)
}

// sonarStatusError — ne-200 status → honest error s krátkym výrezom tela;
// 401/403 (chýbajúci/neplatný token, basic auth) dostávajú explicitný hint na
// SONAR_TOKEN + Bearer-only (AK-4 surface). Token sa nikdy nevypisuje.
func sonarStatusError(op string, status int, body []byte) error {
	if len(body) > 512 {
		body = body[:512]
	}
	excerpt := strings.TrimSpace(string(body))
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%s: HTTP %d: %s (chýbajúci/neplatný SonarQube token — nastav SONAR_TOKEN; autentifikácia je Bearer-only, Authorization: Bearer <token>)", op, status, excerpt)
	}
	return fmt.Errorf("%s: HTTP %d: %s", op, status, excerpt)
}

// sonarQualityGateText — projectStatus → deterministické kompaktné riadky:
// stav gate, zlyhávajúce podmienky (alebo explicitné "no failing conditions"),
// perióda. Per-riadok strop 512 B (house bounded render).
func sonarQualityGateText(ps sonarProjectStatus) string {
	lines := []string{sonarTruncateLine("gate=" + sonarOrDash(ps.Status))}
	failing := sonarFailingConditions(ps.Conditions)
	if len(failing) == 0 {
		lines = append(lines, sonarNoFailingConditions)
	}
	for _, cond := range failing {
		lines = append(lines, sonarTruncateLine(sonarConditionLine(cond)))
	}
	lines = append(lines, sonarTruncateLine(sonarPeriodLine(ps.Period)))
	return strings.Join(lines, "\n")
}

// sonarFailingConditions — podmienky so statusom ERROR (poradie odpovede
// zachované).
func sonarFailingConditions(conds []sonarCondition) []sonarCondition {
	failing := make([]sonarCondition, 0, len(conds))
	for _, cond := range conds {
		if cond.Status == sonarConditionStatusError {
			failing = append(failing, cond)
		}
	}
	return failing
}

// sonarConditionLine — jeden riadok zlyhávajúcej podmienky (metricKey |
// comparator | errorThreshold | actualValue; prázdne hodnoty → "-").
func sonarConditionLine(cond sonarCondition) string {
	segs := []string{
		"condition: metricKey=" + sonarOrDash(cond.MetricKey),
		"comparator=" + sonarOrDash(cond.Comparator),
		"errorThreshold=" + sonarOrDash(cond.ErrorThreshold),
		"actualValue=" + sonarOrDash(cond.ActualValue),
	}
	return strings.Join(segs, obsSep)
}

// sonarPeriodLine — riadok periódy porovnania (mode + parameter).
func sonarPeriodLine(p sonarPeriod) string {
	segs := []string{
		"period: mode=" + sonarOrDash(p.Mode),
		"parameter=" + sonarOrDash(p.Parameter),
	}
	return strings.Join(segs, obsSep)
}

// sonarOrDash — prázdna hodnota → "-" (stabilné stĺpce v kompaktnom riadku).
func sonarOrDash(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return sonarDash
	}
	return s
}

// sonarTruncateLine — per-riadok bounded render (rovnaký strop ako ostatné
// ingest kompaktné riadky).
func sonarTruncateLine(s string) string {
	return obsTruncateLine(s, obsQueryMaxLineBytes)
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
