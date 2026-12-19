// Orbit REST client — environment summary + flow executions (F-104
// §2.1, requirement). Vedomostná disciplína (pravidlo #1)
//
//   - Auth: klient vedome neposiela Authorization ani žiadny credential header
//     (autentizáciu prípadne rieši sieťová vrstva / reverse proxy).
//   - executions/{flow}: max 50 executionov bez paginácie, obsahuje
//     findings[] + prompt (§3.2 — API limit overený naživo).
//   - env-summary shape: sources so state NOISY|TROUBLED|SILENT, trend[],
//     lastFinding, maxSeverityRecent. Prvky trendu majú
//     nedefinovaný tvar (pole len menuje) → držia sa ako
//     json.RawMessage: tolerantný parse, nič sa nestratí pri perzistencii.
//
// Pravidlo spájania URL: ORBIT_API_BASE (config, default
// https://orbit.example.com/api podľa §4.3) ukazuje na koreň
// API VRÁTANE /api prefixu. Klient ořízne koncové "/" a prilozí
// "/agents/environment-summary", resp. "/agents/executions/{flow}" — výsledok
// je presne normatívna cesta §2.1 `/api/agents/environment-summary`.
// píše variant /api/environment-summary (bez /agents): normatívny
// je; ak nasadený Orbit podá 404, klient vráti ErrEndpointNotFound a
// sync loop to zloguje ako WARNING a pokračuje — 404 nie je dôvod na pád.
//
// Časové stropy: GetEnvironmentSummary dedí strop vloženej *http.Client
// (default 10 s — "zdravý timeout" zadania); GetExecutions navyše viaže
// per-volanie context.WithTimeout s rozpočtom OrbitExecutionBudget = 2 s,
// čím priamo plní AC requirement "executions fetch < 2 s" (AC sa viaže na
// tento callable seam). Effectívny rozpočet = min(client timeout, budget).
//
// S3: RenderEnvironmentSummary/RenderExecutions — textové
// varianty pre tool handlery orbit_env_summary/orbit_executions (tolerantný
// parse LIVE tvaru env-summary; RenderExecutions bez 2 s clampu — deadline
// určuje výhradne ctx volajúceho). Ingest sync (requirement) používa pôvodné metódy
// — ich správanie je nedotknuté.
//
// (review finding D2): render pre ULOŽENÝ dôkaz je PLNÝ — žiadny strop
// počtu zdrojov/execúcií, žiadny 512 B strop riadku, žiadne rune excerpty a
// žiadne "…(+N)"; orezanie patrí až renderu do promptu. D6 audit: live
// executions nesú findings[] s viacerými položkami (fixture regex-error-
// scanner má 2) — uložený dôkaz preto renderuje VŠETKY nálezy, nielen prvý.
//
// Vrstvenie (§4.5): core balík, importuje len stdlib + domain
// perzistenciu volajúceho snapshottov rieši seam EnvSnapshotStore
// (implementáciu nasadí wiring v cmd, rovnako ako lifecycle S2).
package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/httpfetch"
)

const (
	// orbitDefaultClientTimeout — strop pre env-summary pri default klientovi.
	// Voliteľne prepísateľný vloženej *http.Client (testy, budúci tuning).
	orbitDefaultClientTimeout = 10 * time.Second

	// OrbitExecutionBudget — tvrdý rozpočet jedného GetExecutions volania.
	// AC requirement: "on-demand fetch < 2 s". Enforcement je context
	// deadline na kaustom volaní, nie len timeout klienta.
	OrbitExecutionBudget = 2 * time.Second

	// orbitMaxBody — obranný strop tela odpovede. executions má max 50
	// záznamov a text promptu môže byť veľký; bez stropu by neracionálna
	// odpoveď zjedla pamäť (limit overený, strop je poistka).
	orbitMaxBody = 8 << 20 // 8 MiB

	// orbitWindowRangeSep — oddeľovač hrán incident window v renderi
	// ("window=<from>..<to>"; ISO pečiatky z live API windowFrom/windowTo).
	orbitWindowRangeSep = ".."

	// orbitFindingIdentSep / orbitFindingEvidenceSep — oddeľovače segmentu
	// identity nálezu ("finding=high: <desc> @<evidence excerpt>").
	orbitFindingIdentSep    = ": "
	orbitFindingEvidenceSep = " @"
)

// orbitEnvDecodeErr — jednotná chybová obálka decodeu environment-summary
// (S1192: literál sa v súbore opakuje 3× → jedna funkcia; jej telo je
// pokryté decode-error testami, takže nové riadky v Sonar new-code okne
// ostávajú pokryté — requirement S7).
func orbitEnvDecodeErr(err error) error {
	return fmt.Errorf("ingest: orbit environment-summary decode: %w", err)
}

// ErrEndpointNotFound — Orbit odpovedal HTTP 404. Typizovaná chyba pre
// rozlíšenie dezinformačného stavu "endpoint neexistuje" (napr. posun cesty
// vs) od prechodných výpadkov: sync loop s ňou loguje
// WARNING a pokračuje ďalej, klient pri nej nereaguje inak ako inou
// chybou a volajúci nekraší. errors.Is(err, ErrEndpointNotFound).
var ErrEndpointNotFound = errors.New("ingest: orbit endpoint nenájdený (HTTP 404)")

// OrbitClient — REST klient Orbit API. Stavebný kameň wiringu (requirement)
// base URL + http.Client sa vkladajú konštruktora, žiadny globálny stav.
// Klient je bez stavu pre jedno volanie → bezpečný pre súbeg (sync loop aj
// on-demand konzument requirement ho môžu zdieľať).
type OrbitClient struct {
	baseURL string
	http    *http.Client
	// execBudget — po konštrukcii = OrbitExecutionBudget; pole pre
	// deterministický test timeoutu (in-package test, verejné API ostáva 2 s).
	execBudget time.Duration
}

// NewOrbitClient — klient nad baseURL (config.Config.OrbitAPIBase, už
// validovaný loaderom na absolútnu URL). client=nil ⇒ default s timeoutom
// orbitDefaultClientTimeout; vložený klient si volajúci spravuje sám
// (transport, future OTel instrumentácia).
func NewOrbitClient(baseURL string, client *http.Client) *OrbitClient {
	if client == nil {
		client = &http.Client{Timeout: orbitDefaultClientTimeout}
	}
	return &OrbitClient{
		baseURL:    strings.TrimSuffix(baseURL, "/"),
		http:       client,
		execBudget: OrbitExecutionBudget,
	}
}

// EnvironmentSummary — odpovede GET /api/agents/environment-summary
// stav prostredia per zdroj.
type EnvironmentSummary struct {
	Sources []EnvSource `json:"sources"`
}

// EnvSource — jeden zdroj prostredia (loki/prometheus/tempo/…) so stavom.
type EnvSource struct {
	Source string `json:"source"`
	// State — NOISY|TROUBLED|SILENT. Klient stav nervaliduje
	// tolerantný parse nečakaných hodnôt, obmedzuje až perzistenciu (CHECK).
	State string `json:"state"`
	// Trend — prvky majú nedefinovaný tvar (Unknown U1) → RawMessage bez
	// dekódovania; perzistencia ich uloží verbatim, nič nezmizne.
	Trend []json.RawMessage `json:"trend"`
	// LastFinding — dokument posledného nálezu; tvar nezaujíma (snapshot).
	LastFinding json.RawMessage `json:"lastFinding"`
	// MaxSeverityRecent — najvyššia severity nedávnych nálezov, prázdne =
	// zdroj žiadny nedávny nález (NULL v DB).
	MaxSeverityRecent string `json:"maxSeverityRecent"`
}

// OrbitExecution — jedna executia flow z /api/agents/executions/{flow}
// findings[] + prompt (raw vstup LLM, rekonštrukcia pre
// investigáciu — spotrebitel requirement, Fáza 2). LIVE tvar (probe 2026-10-21
// requirement): executedAt, flowName, windowFrom, windowTo — pôvodné tagy
// timestamp/flow sa v odpovedi NEVYSKYTUJÚ, polia ostávali prázdne (render
// nemal čas ani flow, incident window sa nedal spojiť s problem_instance).
// Prompt ostáva vlastné pole — live summary sa doň ZÁMERNE nemapuje (D2).
// Časové polia ostávajú reťazce: tvar pečiatky nie je normovaný (U1),
// volajúci parsuje parseTS-om ako parser.go — klient nehadá formát.
type OrbitExecution struct {
	Flow       string           `json:"flowName"`
	Status     string           `json:"status"`
	Timestamp  string           `json:"executedAt"`
	Prompt     string           `json:"prompt"`
	WindowFrom string           `json:"windowFrom"`
	WindowTo   string           `json:"windowTo"`
	Findings   []domain.Finding `json:"findings"`
}

// GetEnvironmentSummary — GET {base}/agents/environment-summary.
// Chyby: prenosové/timeout → wrapped error; 404 → ErrEndpointNotFound
// (WARNING-vetva sync loopu); neplatný JSON → chyba s kontextom cesty.
// Neznáme polia odpovede sa tolerantne ignorujú (encoding/json default).
func (c *OrbitClient) GetEnvironmentSummary(ctx context.Context) (EnvironmentSummary, error) {
	var out EnvironmentSummary
	raw, err := c.getJSON(ctx, c.baseURL+"/agents/environment-summary")
	if err != nil {
		return out, err
	}
	// obálka {"sources":[…]} aj vrchná pole tolerantne.
	items, err := unwrapArray(raw, "sources")
	if err == nil && len(items) > 0 {
		if err := json.Unmarshal(items, &out.Sources); err != nil {
			return out, orbitEnvDecodeErr(err)
		}
	} else if err := json.Unmarshal(raw, &out); err != nil {
		return out, orbitEnvDecodeErr(err)
	}
	return out, nil
}

// GetFlowNames — GET {base}/agents/flows (orbit AgentFlowController.getFlows,
// SecurityConfig permitAll — čítanie je verejné, rovnaká "no auth" disciplína
// ako zvyšok klienta): zoznam nakonfigurovaných enabled flow mien (JSON pole
// stringov). Slúži ako JEDEN summary-style zdroj identities flowov pre
// flow-match (P-7 rezíduum) — bez neho by overenie "kotva zodpovedá
// reálnemu flow" vyžadovalo per-anchor volania. Prázdne pole = platný výsledok
// (žiadne flowy), nie chyba. Chyby: prenos/timeout → wrapped error; 404 →
// ErrEndpointNotFound; neplatný JSON → chyba s kontextom.
func (c *OrbitClient) GetFlowNames(ctx context.Context) ([]string, error) {
	raw, err := c.getJSON(ctx, c.baseURL+"/agents/flows")
	if err != nil {
		return nil, err
	}
	// tolerantne: holé pole aj obálka {"flows":[…]} (unwrapArray).
	items, aerr := unwrapArray(raw, "flows")
	if aerr != nil {
		return nil, fmt.Errorf("ingest: orbit flows decode: %w", aerr)
	}
	var out []string
	if uerr := json.Unmarshal(items, &out); uerr != nil {
		return nil, fmt.Errorf("ingest: orbit flows decode: %w", uerr)
	}
	return out, nil
}

// GetExecutions — GET {base}/agents/executions/{flow}, on-demand (F-104).
// Per-volanie deadline OrbitExecutionBudget = 2 s (AC requirement): rodičovský ctx
// dedí, kratší deadline rodiča má prednosť (context.WithTimeout je min).
// flow je url.PathEscape-ovaný (cestový segment, nie dotaz).
func (c *OrbitClient) GetExecutions(ctx context.Context, flow string) ([]OrbitExecution, error) {
	ctx, cancel := context.WithTimeout(ctx, c.execBudget)
	defer cancel()
	return c.fetchExecutions(ctx, flow)
}

// fetchExecutions — spoločné jadro GetExecutions/RenderExecutions: validácia
// flow + stavba cesty (PathEscape) + tolerantný decode (vrchné pole, obálka
// {"executions":[…]} aj samotný objekt). Časový strop rieši volajúci
// (GetExecutions viaže 2 s budget; RenderExecutions ctí výhradne ctx volajúceho
// — tool katalóg t30s).
func (c *OrbitClient) fetchExecutions(ctx context.Context, flow string) ([]OrbitExecution, error) {
	if strings.TrimSpace(flow) == "" {
		return nil, errors.New("ingest: orbit executions: prázdne meno flow")
	}
	u := c.baseURL + "/agents/executions/" + url.PathEscape(flow)
	raw, err := c.getJSON(ctx, u)
	if err != nil {
		return nil, err
	}
	// Tolerantne: vrchná pole, obálka {"executions":[…]} aj samotný objekt.
	items, err := unwrapArray(raw, "executions")
	if err == nil && len(items) > 0 {
		var out []OrbitExecution
		if err := json.Unmarshal(items, &out); err != nil {
			return nil, fmt.Errorf("ingest: orbit executions decode: %w", err)
		}
		return out, nil
	}
	var single OrbitExecution
	if err := json.Unmarshal(raw, &single); err != nil {
		return nil, fmt.Errorf("ingest: orbit executions decode: %w", err)
	}
	return []OrbitExecution{single}, nil
}

// --- requirement S3: Render* varianty pre orbit tool handlery ----------

// orbitLiveEnvSource — LIVE tvar jedného zdroja env-summary (probe 2026-10-13):
// sourceName/sourceContext/vitality/state/errorRate/anomalyRate. ZÁMERNE
// odlišný od ingest DTO EnvironmentSummary/EnvSource (requirement sync) — to ostáva
// nedotknuté; extra polia live odpovede (lastFinding, topPattern, labels, …)
// sa tolerantne ignorujú a NIKDY sa nerenderujú (bounded výstup).
type orbitLiveEnvSource struct {
	SourceName    string  `json:"sourceName"`
	SourceContext string  `json:"sourceContext"`
	Vitality      int     `json:"vitality"`
	State         string  `json:"state"`
	ErrorRate     float64 `json:"errorRate"`
	AnomalyRate   float64 `json:"anomalyRate"`
}

// RenderEnvironmentSummary — env-snapshot pre orbit_env_summary tool handler
// (S3): GET {base}/agents/environment-summary (žiadny auth
// §3.5), tolerantný parse LIVE tvaru (obálka {"sources":[…]} aj vrchné pole
// cez unwrapArray) → kompaktné riadky per zdroj (sourceName | sourceContext |
// state | vitality=N | errorRate=R | anomalyRate=R). Issue #253 D2: dôkaz pri
// zbere je PLNÝ — všetky zdroje, bez stropu a bez "…(+N)" (live odpoveď má 79
// zdrojov / 94 KB; bounded render patrí promptu). Prázdne sources → ""
// (normálny prázdny výsledok, nie chyba).
func (c *OrbitClient) RenderEnvironmentSummary(ctx context.Context) (string, error) {
	raw, err := c.getJSON(ctx, c.baseURL+"/agents/environment-summary")
	if err != nil {
		return "", err
	}
	sources, derr := orbitDecodeLiveSources(raw)
	if derr != nil {
		return "", orbitEnvDecodeErr(derr)
	}
	lines := make([]string, 0, len(sources))
	for _, s := range sources {
		lines = append(lines, orbitFormatLiveSource(s))
	}
	return strings.Join(lines, "\n"), nil
}

// orbitDecodeLiveSources — tolerantný decode sources z live tvaru: obálka
// {"sources":[…]} aj vrchné pole (unwrapArray, rovnaká tolerancia ako
// GetEnvironmentSummary); chýbajúce/prázdne sources → prázdny zoznam.
func orbitDecodeLiveSources(raw []byte) ([]orbitLiveEnvSource, error) {
	items, err := unwrapArray(raw, "sources")
	if err == nil && len(items) > 0 {
		var out []orbitLiveEnvSource
		if uerr := json.Unmarshal(items, &out); uerr != nil {
			return nil, uerr
		}
		return out, nil
	}
	var env struct {
		Sources []orbitLiveEnvSource `json:"sources"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	return env.Sources, nil
}

// orbitFormatLiveSource — jeden zdroj: "sourceName | sourceContext | state |
// vitality=N | errorRate=R | anomalyRate=R" (prázdne textové segmenty sa
// vynechajú; D2 — žiadny 512 B strop, dôkaz sa neorezáva).
func orbitFormatLiveSource(s orbitLiveEnvSource) string {
	segs := appendNonEmpty(nil, s.SourceName, s.SourceContext, s.State)
	segs = append(segs,
		"vitality="+strconv.Itoa(s.Vitality),
		"errorRate="+orbitFormatRate(s.ErrorRate),
		"anomalyRate="+orbitFormatRate(s.AnomalyRate))
	return strings.Join(segs, obsSep)
}

// orbitFormatRate — faktor na compact tvar: 3 desatinné miesta, trailing nuly
// orezané (0.8857142857142857 → "0.886"; 0.5 → "0.5"; 0 → "0").
func orbitFormatRate(x float64) string {
	return strconv.FormatFloat(math.Round(x*1000)/1000, 'f', -1, 64)
}

// RenderExecutions — executions pre orbit_executions tool handler
// S3): rovnaká cesta a tolerantný decode ako GetExecutions (fetchExecutions),
// ale ŽIADNY 2 s budget — časový strop určuje výhradne ctx volajúceho (tool
// katalóg t30s; enforcement drží registry/agentloop). Výstup: jeden riadok
// per executia (timestamp | flow | status | window=<from>..<to> | findings=N |
// všetky finding=<severity>: <description> @<evidence> | prompt=<plný prompt>).
// Issue #253 D2/D6: dôkaz pri zbere je PLNÝ — žiadny strop počtu execúcií,
// 512 B stropu ani rune excerptov; findings[] sa renderujú VŠETKY (poradie
// API, primárny nález prvý). Prázdny zoznam → "" (normálny prázdny výsledok).
func (c *OrbitClient) RenderExecutions(ctx context.Context, flow string) (string, error) {
	execs, err := c.fetchExecutions(ctx, flow)
	if err != nil {
		return "", err
	}
	lines := make([]string, 0, len(execs))
	for _, e := range execs {
		lines = append(lines, orbitFormatExecution(e))
	}
	return strings.Join(lines, "\n"), nil
}

// orbitFormatExecution — jedna executia: "timestamp | flow | status |
// window=<from>..<to> | findings=N | finding=<severity>: <description>
// @<evidence>; … | prompt=<prompt>" (prázdne segmenty sa vynechajú). Issue
// requirement: identita nálezov = description + evidence (name@host v zmysle
// issue); D6: renderujú sa VŠETKY findings v poradí API, nielen
// prvý (uložený dôkaz nesmie stratiť nález). Text je whitespace-normalizovaný
// na jeden riadok, ale bez dĺžkového stropu.
func orbitFormatExecution(e OrbitExecution) string {
	segs := appendNonEmpty(nil, e.Timestamp, e.Flow, e.Status)
	if w := orbitWindowSegment(e.WindowFrom, e.WindowTo); w != "" {
		segs = append(segs, w)
	}
	segs = append(segs, "findings="+strconv.Itoa(len(e.Findings)))
	if f := orbitFindingsSegment(e.Findings); f != "" {
		segs = append(segs, f)
	}
	if p := orbitSingleLine(e.Prompt); p != "" {
		segs = append(segs, "prompt="+p)
	}
	return strings.Join(segs, obsSep)
}

// orbitWindowSegment — incident window execúcie z live windowFrom/windowTo.
// Prázdne hrany = absencia (samotné ".." by bol šum); render drží ISO tvar
// dodaný API (klient formát nehadá).
func orbitWindowSegment(from, to string) string {
	if from == "" && to == "" {
		return ""
	}
	return "window=" + from + orbitWindowRangeSep + to
}

// orbitFindingsSegment — identita VŠETKÝCH nálezov (requirement AK-2
// D6). Live findings[] nesú len severity/description/evidence
// (probe 2026-10-21) a môžu mať VIAC položiek (live fixture regex-error-
// scanner: 2 findings) — pôvodný render kreslil len findings[0] a ostatné iba
// počtom, čo je data loss v uloženom dôkaze. Teraz: "finding=<sev>: <desc>
// @<evidence>" pre každý nález v poradí API (primárny nález je prvý),
// oddelené "; ". Bez rune/bajtového stropu — dôkaz sa neorezáva.
func orbitFindingsSegment(findings []domain.Finding) string {
	if len(findings) == 0 {
		return ""
	}
	segs := make([]string, 0, len(findings))
	for _, f := range findings {
		ident := appendNonEmpty(nil, string(f.Severity), orbitSingleLine(f.Description))
		seg := "finding=" + strings.Join(ident, orbitFindingIdentSep)
		if ev := orbitSingleLine(f.Evidence); ev != "" {
			seg += orbitFindingEvidenceSep + ev
		}
		segs = append(segs, seg)
	}
	return strings.Join(segs, "; ")
}

// orbitSingleLine — whitespace normalizácia textu na JEDEN riadok (render drží
// timestamp-first invariant každého riadku), BEZ dĺžkového stropu: dôkaz
// D2 sa nesmie orezať, normalizuje sa len šum bielych znakov.
func orbitSingleLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// getJSON — GET + kontrola stavu + obmedzené prečítanie tela. Bez auth
// headerov (vedomé, §3.5); Accept len naznačuje formát.
func (c *OrbitClient) getJSON(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("ingest: orbit request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ingest: orbit GET %s: %w", u, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("ingest: orbit GET %s: %w", u, ErrEndpointNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := httpfetch.ReadBounded(resp.Body, 512)
		return nil, fmt.Errorf("ingest: orbit GET %s: HTTP %d: %s", u, resp.StatusCode, string(body))
	}
	raw, err := httpfetch.ReadBounded(resp.Body, orbitMaxBody)
	if err != nil {
		return nil, fmt.Errorf("ingest: orbit GET %s: čítanie tela: %w", u, err)
	}
	return raw, nil
}

// isNullLiteral — JSON null sa do RawMessage dostane ako bajty "null"
// (nie nil). Pre perzistenciu je null totisté s absentom → NULL v DB.
func isNullLiteral(raw []byte) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// unwrapArray — vráti JSON pole z raw tela: pole necháva byť, objektu
// vyberie kľúč envelopeKey. Žiadny kľúč ⇒ nil, [] ⇒ volajúci skúsi inú
// formu (tolerancia voči nepoznanému obalu odpovede, U1).
func unwrapArray(raw []byte, envelopeKey string) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("ingest: orbit prázdne telo")
	}
	if trimmed[0] == '[' {
		return trimmed, nil
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("ingest: orbit neočakávaný JSON začiatok %q", trimmed[0])
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	return obj[envelopeKey], nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
