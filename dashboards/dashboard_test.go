package dashboards

// dashboard_test.go — requirement kontraktný test nad Grafana dashboard JSON.
//
// Overuje, že dashboards/APP-GNOTHECTIVE.json je (T1) parsable classic model so
// záväznými hodnotami schemaVersion/title/timezone, (T2) má PRESNE očakávaný
// zoznam panelov s očakávanými titulmi (countable N/N — pri zmene počtu panelov
// aktualizuj zoznam), (T3) každá panel query referencuje výhradne mená z
// telemetry.BusinessMetricNames() ∪ FrameworkMetricNames() (guard proti
// názvovému driftu — žiadne nové mená, žiadna zmena v internal/telemetry) a že
// všetky kontraktové metriky (contractMetrics) SÚ referencované (guard proti
// query typo, ktorá by metriku ticho vyhodila z dashboarda), (T4) každý panel datasource je
// templated premenná DS_PROMETHEUS (žiadny hard-coded UID — D3) a templating
// obsahuje premenné DS_PROMETHEUS (datasource) aj env.
//
// Prečo tento balík (test-only): JSON je repo-artefakt na module root, dashboards/
// neobsahuje Go kód okrem tohto testu — import internal/telemetry je legálny
// (ten istý modul; internal je importovateľný z koreňa modulu). Single-dep
// kultúra: parsuje sa vlastnými structmi cez stdlib encoding/json, žiadna
// grafana/prometheus knižnica.
//
// Mirror konvencií z cmd/gnothective/metrics_scrape_contract_test.go: plain
// testing (žiadny testify), Slovak komentáre, t.Helper(), fail-fast bez
// placeholderov.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// dashboardJSONFile — JSON relatívne k priečinku testu (go test beží v package
// priečinku, teda relatívna cesta ukazuje na ten istý dir ako testovací súbor).
const dashboardJSONFile = "APP-GNOTHECTIVE.json"

// --- lokálne struct definície (APP-ORBIT classic shape, vlastné, bez knižnice) ---

// dashboardFile — vrchný wrapper classic dashboard modelu (meta + dashboard).
type dashboardFile struct {
	Meta      map[string]any `json:"meta"`
	Dashboard dashboardModel `json:"dashboard"`
}

// dashboardModel — vnútorný dashboard objekt (title, panely, templating, identita).
type dashboardModel struct {
	Title         string     `json:"title"`
	Timezone      string     `json:"timezone"`
	SchemaVersion int        `json:"schemaVersion"`
	UID           string     `json:"uid"`
	Panels        []panel    `json:"panels"`
	Templating    templating `json:"templating"`
}

// panel — jeden dashboard panel (timeseries). datasource je panel-level ref.
type panel struct {
	Title      string     `json:"title"`
	Type       string     `json:"type"`
	Datasource datasource `json:"datasource"`
	Targets    []target   `json:"targets"`
}

// target — jedna query v paneli; môže mať vlastný datasource ref.
type target struct {
	Expr         string     `json:"expr"`
	LegendFormat string     `json:"legendFormat"`
	RefID        string     `json:"refId"`
	Datasource   datasource `json:"datasource"`
}

// datasource — referancia na dátový zdroj; uid je buď templated výraz, alebo
// konkrétny UID (test odhalí hard-coded UID ako drift).
type datasource struct {
	Type string `json:"type"`
	UID  string `json:"uid"`
}

// templating — zoznam dashboard premenných (datasource var + env filter).
type templating struct {
	List []templatingVar `json:"list"`
}

// templatingVar — jedna templating premenná (name + type).
type templatingVar struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// loadDashboard — prečíta a vyparsuje JSON; fatal pri chybe (fail-fast, žiadny
// placeholder).
func loadDashboard(t *testing.T) dashboardModel {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(".", dashboardJSONFile))
	if err != nil {
		t.Fatalf("čítanie %s: %v", dashboardJSONFile, err)
	}
	var df dashboardFile
	if err := json.Unmarshal(raw, &df); err != nil {
		t.Fatalf("parse %s: %v", dashboardJSONFile, err)
	}
	return df.Dashboard
}

// T1 — JSON je parsable classic model so záväznými identitnými hodnotami.
func TestDashboardParses(t *testing.T) {
	d := loadDashboard(t)
	if d.SchemaVersion != 42 {
		t.Errorf("schemaVersion = %d, očakávam 42 (D2 — classic model v1, TERMES/APP-ORBIT export precedens)", d.SchemaVersion)
	}
	if d.Title != "APP / GNOTHECTIVE" {
		t.Errorf("title = %q, očakávam \"APP / GNOTHECTIVE\"", d.Title)
	}
	if d.Timezone != "utc" {
		t.Errorf("timezone = %q, očakávam utc (neutrálny default, issue #396)", d.Timezone)
	}
}

// T2 — panely s očakávanými titulmi (countable N/N). Pridanie/ubratie panela
// zmení count a test padne; chýbajúci titul sa reportuje. review finding F4c
// rozšíril dashboard o 2 panely (empty output, fallback share) → 4 → 6;
// (D3) pridal panel 7 (Protocol parse failed: parse_failed +
// xml_converted targety v jednom paneli) → 7.
func TestDashboardFourPanels(t *testing.T) {
	d := loadDashboard(t)
	want := []string{"Ingest lag", "Queue depth", "Token cost", "Verdict distribution",
		"LLM empty output", "Fallback share", "Protocol parse failed"}
	if len(d.Panels) != len(want) {
		t.Fatalf("počet panelov = %d, očakávam presne %d (D5; pri zmene počtu panelov aktualizuj zoznam)", len(d.Panels), len(want))
	}
	have := make([]string, 0, len(d.Panels))
	for _, p := range d.Panels {
		have = append(have, p.Title)
	}
	for _, w := range want {
		if !slices.Contains(have, w) {
			t.Errorf("panel %q chýba; tituly panelov = %v", w, have)
		}
	}
}

// promFuncs — PromQL funkcie/agregácie, ktoré nie sú metriky (SKIP-lista).
// Rozlišovanie funkcia-vs-metrika: funkcia stojí PRED `(`; identifikátor teda
// považujeme za meter-kandidáta len ak NIE JE v tejto množine.
var promFuncs = map[string]bool{
	"rate": true, "irate": true, "sum": true, "avg": true,
	"min": true, "max": true, "count": true, "by": true,
	"without": true, "increase": true, "histogram_quantile": true,
	"label_replace": true, "exp": true, "clamp": true,
}

// metricIdentRE — identifikátor bezprostredne pred `{` alebo `(` (PromQL meter
// alebo funkcia). Go RE2 nemá lookahead, preto capture skupina + nasledujúci
// znak `{`/`(`; `\s*` povoľuje whitespace medzi identifikátorom a zátvorkou
// (napr. `by (`).
var metricIdentRE = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*[{(]`)

// referencedMetrics — všetky identifikátory z expr, ktoré nie sú PromQL funkcia.
// Vráti holé mená metrík (funkcie sú odfiltrované).
func referencedMetrics(expr string) []string {
	matches := metricIdentRE.FindAllStringSubmatch(expr, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		name := m[1]
		if promFuncs[name] {
			continue
		}
		out = append(out, name)
	}
	return out
}

// T3 — KAŽDÝ identifikátor v každom panel target expr je buď business metrika,
// framework metrika, alebo PromQL funkcia. Neznáme meno = FAIL (odhalí názvový
// drift; žiadna zmena v internal/telemetry). NAVYŠE: všetky 4 kontraktové
// metriky MUSIA byť medzi referencovanými (guard proti query typo, ktorá by
// metriku ticho vyhodila z dashboarda).
func TestDashboardMetricWhitelist(t *testing.T) {
	d := loadDashboard(t)

	// whitelist = business ∪ framework mená z kontraktu.
	allowed := make(map[string]bool)
	for _, n := range telemetry.BusinessMetricNames() {
		allowed[n] = true
	}
	for _, n := range telemetry.FrameworkMetricNames() {
		allowed[n] = true
	}

	// kontraktové metriky podľa frozen spec (panel→metrika mapovanie); review finding
	// F4c pridáva empty-output counter a fallback share proxy (fallback counter
	// + investigations_total menovateľ); (D3) pridáva protokol
	// parse-failed counter + XML konverzií success counter (panel 7).
	contractMetrics := []string{
		telemetry.MetricIngestLagSeconds,           // gnothective_ingest_lag_seconds (panel 1)
		telemetry.MetricQueueDepth,                 // gnothective_queue_depth (panel 2)
		telemetry.MetricGenAITokenUsageTotal,       // gen_ai_client_token_usage_total (panel 3)
		telemetry.MetricVerifierVerdictsTotal,      // gnothective_verifier_verdicts_total (panel 4)
		telemetry.MetricLLMEmptyOutputTotal,        // gnothective_llm_empty_output_total (panel 5, #219 F4c)
		telemetry.MetricLLMFallbackTotal,           // gnothective_llm_fallback_total (panel 6, #219 F4c)
		telemetry.MetricInvestigationsTotal,        // gnothective_investigations_total (panel 6 menovateľ)
		telemetry.MetricProtocolParseFailedTotal,   // gnothective_protocol_parse_failed_total (panel 7, #330 D3)
		telemetry.MetricProtocolXMLConvertedTotal,  // gnothective_protocol_xml_converted_total (panel 7, #330 D3)
		telemetry.MetricProtocolDSMLConvertedTotal, // gnothective_protocol_dsml_converted_total (panel 7 target C, #332 AC2)
	}

	referenced := make(map[string]bool)
	for _, p := range d.Panels {
		for _, tgt := range p.Targets {
			for _, name := range referencedMetrics(tgt.Expr) {
				referenced[name] = true
				if !allowed[name] {
					t.Errorf("panel %q: expr %q referencuje meno %q mimo telemetry.BusinessMetricNames() ∪ FrameworkMetricNames() — zakázaný názvový drift (žiadna zmena v internal/telemetry)",
						p.Title, tgt.Expr, name)
				}
			}
		}
	}

	// coverage guarantee: všetky kontraktové metriky SÚ referencované.
	for _, want := range contractMetrics {
		if !referenced[want] {
			t.Errorf("kontraktová metrika %q nie je referencovaná v žiadnom panel target expr (guard proti query typo, ktorá by ticho vyhodila metriku z dashboarda)", want)
		}
	}
}

// T4 — každý panel datasource ref je templated premenná DS_PROMETHEUS (žiadny
// hard-coded UID — D3); templating list obsahuje DS_PROMETHEUS (datasource
// type) aj env.
func TestDashboardDatasourceTemplated(t *testing.T) {
	d := loadDashboard(t)
	const dsVar = "DS_PROMETHEUS"
	tmpl := "${" + dsVar + "}"

	for i, p := range d.Panels {
		// panel-level datasource: uid MUSÍ obsahovať templated premennú, nie
		// literálny UID.
		if p.Datasource.UID == "" {
			t.Errorf("panel %d (%q): datasource uid je prázdny", i+1, p.Title)
		}
		if !strings.Contains(p.Datasource.UID, dsVar) {
			t.Errorf("panel %d (%q): datasource uid = %q, očakávam templated premennú obsahujúcu %q (žiadny hard-coded UID — D3)",
				i+1, p.Title, p.Datasource.UID, tmpl)
		}
		// cieľové (target) datasource refy: striktne rovné templated výrazu.
		for j, tgt := range p.Targets {
			if tgt.Datasource.UID != tmpl {
				t.Errorf("panel %d (%q) target %d: datasource uid = %q, očakávam %q",
					i+1, p.Title, j+1, tgt.Datasource.UID, tmpl)
			}
		}
	}

	// templating list: DS_PROMETHEUS (datasource) + env (D4 identity filter).
	vars := make(map[string]string)
	for _, v := range d.Templating.List {
		vars[v.Name] = v.Type
	}
	if tt, ok := vars[dsVar]; !ok {
		t.Errorf("templating nemá premennú %s (datasource var — D3)", dsVar)
	} else if tt != "datasource" {
		t.Errorf("templating %s: type = %q, očakávam datasource", dsVar, tt)
	}
	if et, ok := vars["env"]; !ok {
		t.Errorf("templating nemá premennú env (D4 — deployment_environment_name filter)")
	} else if et != "custom" {
		t.Errorf("templating env: type = %q, očakávam custom (D4)", et)
	}
}

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4c: T2 panel count 4→6 + tituly "LLM empty output"/"Fallback podiel"; T3 coverage list rozšírený o llm_empty_output_total + llm_fallback_total + investigations_total menovateľ — whitelist logika nezmenená)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (IMP-3/D3: T2 panel count 6→7 + titul "Protocol parse failed"; T3 coverage list rozšírený o protocol_parse_failed_total + protocol_xml_converted_total)
// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (AC2: T3 coverage list rozšírený o protocol_dsml_converted_total — panel 7 target C, počet panelov ostáva 7)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
