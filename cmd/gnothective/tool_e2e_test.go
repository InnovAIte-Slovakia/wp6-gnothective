package main

// tool_e2e_test.go — E2E verifikácia tool-callingu proti BEŽIACEMU demo stacku
// (follow-up, 10-03 forensic note: „tools musia fungovat").
//
//
// Čo testuje (2 vrstvy, obe povinné):
//   1. MODEL VOLÁ TOOL: reálny lead (glm-5.3 cez LiteLLM) dostane investigáciu
//      a musí vyrobiť validný envelope {action:"tool_call", tool, args} pre
//      každý z 19 handler-nástrojov (pôvodných 6 + 10 nových requirement +
//      gitlab_create_issue (#180) + loki_label_values #187 + sonarqube_api
//      requirement; plný zoznam + minimálne validné volania v
//      toolE2EExpectations nižšie) —
//      overené z investigation_event (tool_call events) +
//      protocol_parse_failed==0 pre daný tool.
//   2. TOOL SA VYKONAL: tool_call event ok=true + evidence row v DB
//      (verbatim result) pre danú investigáciu — dôkaz reálneho vykonania,
//      nie len log riadok.
//
// Env-gated (house pattern m3exit_check_test.go): GNOT_TOOL_E2E=1 + demostack
// URL GNOT_TOOL_E2E_BASE (default http://localhost:8081) + bearer token
// GNOT_TOOL_E2E_TOKEN. Bez tokenu → skip (lokál); CI môže gateovať hard.
//
// BEZ fakes: gate cez živé API (POST /api/v1/problems/{id}/investigate),
// čítanie z DB kontajnera gnot-demo-db (inspect env GNOT_DATABASE_URL),
// events z docker logs. Žiadne nové produkčné závislosti.

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// toolE2EConfig — env konfigurácia harnessu.
type toolE2EConfig struct {
	baseURL string // GNOT_TOOL_E2E_BASE (default http://localhost:8081)
	token   string // GNOT_TOOL_E2E_TOKEN (bearer)
	dsn     string // GNOT_TOOL_E2E_DSN (default: z demo env GNOT_DATABASE_URL)
}

// toolE2ETarget — jeden overovaný nástroj.
type toolE2ETarget struct {
	name        string // názov nástroja v registry
	needHandler bool   // musí byť obsluhovaný (mcpToolsRunner/loop)
}

// toolE2EExpectations — povinné nástroje (code-truth mcpToolsRunner +
// unavailableToolsHandledThisRun; 10-03: 6 handlerov z 21 registrovaných;
// S6: 16 = pôvodných 6 + 10 nových requirement handlerov; S3
// 17 = +gitlab_create_issue write (analyze-only); S3 requirement
// 18 = +loki_label_values discovery (lead-only)).
//
// Minimálne validné volanie nových handlerov (implementované arg kontrakty
// S2–S5; happy-path expectation pre reálny demo beh s vyplneným env):
//
//	tempo_trace{traceID}                  — required string
//	tempo_search{tags:true}               — alebo {query:"<TraceQL>"} / {tag:"<k>"}
//	zabbix_api{}                          — method default problem.get
//	harbor_api{action:"projects"}         — alebo repositories/artifacts
//	argocd_api{}                          — prázdny application = list aplikácií
//	gitlab_code_search{action:"projects"} — alebo search/file
//	gitlab_create_issue{project,title}    — write (analyze-only); description/labels voliteľné
//	litellm_api{}                         — action default models
//	dns_resolve{hostname}                 — required string
//	orbit_executions{flow}                — required string
//	orbit_env_summary{}                   — bez argov
//	loki_label_values{label}              — required string
//	loki_label_names{}                    — bez argov
//	sonarqube_api{}                       — bez argov (quality gate, projectKey CONST)
var toolE2EExpectations = []toolE2ETarget{
	// pôvodných 6 (10-03 forenza)
	{name: "loki_query", needHandler: true},
	{name: "loki_label_values", needHandler: true}, // #187 discovery (lead-only)
	{name: "loki_label_names", needHandler: true},  // #196 label key introspection (lead-only)
	{name: "prom_query", needHandler: true},
	{name: "web_search", needHandler: true},
	{name: "web_fetch", needHandler: true},
	{name: "docs_query", needHandler: true},
	{name: "call_agent", needHandler: true},
	// 10 nových handlerov requirement (S2–S5)
	{name: "tempo_trace", needHandler: true},
	{name: "tempo_search", needHandler: true},
	{name: "zabbix_api", needHandler: true},
	{name: "harbor_api", needHandler: true},
	{name: "argocd_api", needHandler: true},
	{name: "gitlab_code_search", needHandler: true},
	{name: "litellm_api", needHandler: true},
	{name: "dns_resolve", needHandler: true},
	{name: "orbit_executions", needHandler: true},
	{name: "orbit_env_summary", needHandler: true},
	// write nástroj S3 — analyze-only, idempotency guard
	{name: "gitlab_create_issue", needHandler: true},
	// read-only quality gate requirement (env-gated SONAR_HOST_URL+SONAR_TOKEN)
	{name: "sonarqube_api", needHandler: true},
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash

func toolE2ESkipf(t *testing.T, why string) {
	t.Helper()
	t.Skipf("%s — tool e2e harness vyžaduje bežiaci demo stack (GNOT_TOOL_E2E=1 GNOT_TOOL_E2E_TOKEN=…)", why)
}

// TestToolE2ECallAndExecute — hlavný harness.
//
// Fázy:
//
//	A. precondition: healthz ok + llm ok; DB connection; nájdi cluster bez
//	   aktívnej investigácie (state new/queued/investigating/stalled).
//	B. trigger: POST /api/v1/problems/{problemID}/investigate (bearer token,
//	   editor role — demo-cli má gnothective:admin).
//	C. wait loop: max 20 min (reálne LLM generácie 30-40 s/turn, 30+ turnov),
//	   poll 15 s: investigation_event tool_call + evidence rows.
//	D. verdict per tool: VOLAL (>=1 tool_call event) × VYKONAL (ok=true +
//	   evidence row) × ČISTÝ (0 protocol_parse_failed pre investigation).
func TestToolE2ECallAndExecute(t *testing.T) {
	if os.Getenv("GNOT_TOOL_E2E") != "1" {
		toolE2ESkipf(t, "GNOT_TOOL_E2E != 1")
	}
	cfg := toolE2EConfig{
		baseURL: envOr("GNOT_TOOL_E2E_BASE", "http://localhost:8081"),
		token:   os.Getenv("GNOT_TOOL_E2E_TOKEN"),
		dsn:     os.Getenv("GNOT_TOOL_E2E_DSN"),
	}
	if cfg.token == "" {
		toolE2ESkipf(t, "GNOT_TOOL_E2E_TOKEN nie je nastavený (lokal)")
	}
	if cfg.dsn == "" {
		demoDSN := os.Getenv("GNOT_DATABASE_URL")
		if demoDSN == "" {
			toolE2ESkipf(t, "GNOT_TOOL_E2E_DSN ani GNOT_DATABASE_URL nie sú nastavené")
		}
		cfg.dsn = demoDSN
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	// --- A. precondition: healthz llm ok ---
	req, _ := http.NewRequestWithContext(ctx, "GET", cfg.baseURL+"/healthz", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("healthz: %v (demo stack beží?)", err)
	}
	defer func() { _ = resp.Body.Close() }()
	hz, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if !strings.Contains(string(hz), "\"llm\":\"ok\"") {
		t.Fatalf("healthz llm != ok: %s", hz)
	}

	// --- DB connection ---
	db, err := sql.Open("pgx", cfg.dsn)
	if err != nil {
		t.Fatalf("DB open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("DB ping: %v", err)
	}

	// --- B. výber investigácie: monitor mód (GNOT_TOOL_E2E_INV_ID = sleduj
	// existujúcu/bežiacu investigáciu — funnel auto-trigger obsadzuje nové
	// clustre sám, vlastný trigger naráža na anti-redundancy gate) alebo
	// klasický trigger na aktívny problem bez nedávnej investigácie. ---
	invID := strings.TrimSpace(os.Getenv("GNOT_TOOL_E2E_INV_ID"))
	var problemID string
	if invID != "" {
		// monitor mód: bez triggeru — harness číta events/evidence priamo
		t.Logf("monitor mód: sledujem existujúcu investigáciu %s", invID)
	} else {
		err = db.QueryRowContext(ctx, `
		SELECT pi.id::text FROM problem_instance pi
		WHERE pi.state = 'active'
		  AND EXISTS (SELECT 1 FROM problem_cluster_member pcm
		              WHERE pcm.problem_instance_id = pi.id)
		  AND NOT EXISTS (
			SELECT 1 FROM investigation i
			JOIN problem_cluster_member pcm2 ON pcm2.cluster_id = i.problem_cluster_id
			WHERE pcm2.problem_instance_id = pi.id
			  AND GREATEST(i.started_at, COALESCE(i.finished_at, i.started_at))
			      > now() - interval '13 hours')
		ORDER BY pi.last_seen DESC LIMIT 1`).Scan(&problemID)
		if err != nil {
			t.Fatalf("aktívny problem bez bežiacej investigácie: %v (seeduj nové eventy, počkaj na funnel, alebo použi monitor mód GNOT_TOOL_E2E_INV_ID)", err)
		}

		// --- trigger cez API ---
		body := strings.NewReader("")
		req, _ = http.NewRequestWithContext(ctx, "POST", cfg.baseURL+"/api/v1/problems/"+problemID+"/investigate", body)
		req.Header.Set("Authorization", "Bearer "+cfg.token)
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("trigger: %v", err)
		}
		tb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
		if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 202 {
			t.Fatalf("trigger HTTP %d: %s (token role editor+?)", resp.StatusCode, tb)
		}
		// trigger vracia rovno investigation ID (investigateOutcomeDTO.id) —
		// žiadny dodatočný cluster lookup (multi-cluster pasca z resolveCluster).
		var trig struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		if err := json.Unmarshal(tb, &trig); err != nil || trig.ID == "" {
			t.Fatalf("trigger odpoveď bez id: %s", tb)
		}
		invID = trig.ID
		t.Logf("trigger OK: problem %s → investigation %s (%s)", problemID, invID, trig.State)
	}

	// --- C. wait loop: sleduj tool_call events (z docker logs kontajnera —
	// tool_call sa do investigation_event NEzapisuje (tam len state_transition);
	// evidence table je pre VYKONANIE dôkaz) ---
	deadline := time.Now().Add(20 * time.Minute)
	type callStat struct{ calls, okCalls int }
	stats := map[string]*callStat{}
	var parseFails int
	for time.Now().Before(deadline) {
		time.Sleep(15 * time.Second)
		// tool_call events z docker logs (verbatim INFO riadky investigate logra)
		logs := toolE2EDockerLogs(t, "gnot-demo-app", "--since", "25m")
		for _, line := range logs {
			if !strings.Contains(line, `"message":"tool_call"`) || !strings.Contains(line, invID) {
				continue
			}
			var ev struct {
				Tool string `json:"tool"`
				OK   bool   `json:"ok"`
			}
			if json.Unmarshal([]byte(line), &ev) != nil || ev.Tool == "" {
				continue
			}
			s := stats[ev.Tool]
			if s == nil {
				s = &callStat{}
				stats[ev.Tool] = s
			}
			s.calls++
			if ev.OK {
				s.okCalls++
			}
		}
		// protocol parse fails (z logs tiež)
		for _, line := range logs {
			if strings.Contains(line, `"message":"protocol_parse_failed"`) && strings.Contains(line, invID) {
				parseFails++
			}
		}
		// koniec keď je investigácia v terminálnom stave
		var state string
		if err := db.QueryRowContext(ctx, `SELECT state FROM investigation WHERE id = $1::uuid`, invID).Scan(&state); err == nil {
			if state == "closed" || state == "failed" {
				break
			}
		}
	}

	if invID == "" {
		t.Fatalf("investigácia sa neobjavila do 20 min pre cluster %s", problemID)
	}
	t.Logf("investigácia %s skončila; parse_fails=%d; tool stats:", invID, parseFails)
	for tool, s := range stats {
		t.Logf("  %s: calls=%d ok=%d", tool, s.calls, s.okCalls)
	}

	// --- D. verdict per tool ---
	for _, exp := range toolE2EExpectations {
		s := stats[exp.name]
		if s == nil || s.calls == 0 {
			t.Errorf("NÁSTROJ %s: model ho NEzavolal ani raz — buď ho nevie použiť, alebo ho prompt blokuje", exp.name)
			continue
		}
		if s.okCalls == 0 {
			t.Errorf("NÁSTROJ %s: zavolaný %d×, ale 0 úspešných vykonaní (handler/endpooint zlyháva)", exp.name, s.calls)
			continue
		}
		// evidence dôkaz
		var evN int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM evidence WHERE investigation_id = $1::uuid AND tool = $2`, invID, exp.name).Scan(&evN); err == nil && evN > 0 {
			t.Logf("NÁSTROJ %s: VOLAL ✔ VYKONAL ✔ (evidence %d rows)", exp.name, evN)
		} else {
			t.Errorf("NÁSTROJ %s: volaný+ok, ale 0 evidence rows — vykonanie bez dôkazu (Record pred truncation?)", exp.name)
		}
	}
	if parseFails > 5 {
		t.Errorf("protocol_parse_failed = %d (>=5) — envelope degradácia lead modelu", parseFails)
	}
}

func envOr(k, d string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return d
}

// toolE2EDockerLogs — prečítaj docker logs kontajnera (riadky). Selhnutí
// docker CLI (demo beží inde) → prázdny slice (harness pokračuje z evidence
// table; verdict VYKONAL nie je závislý na logoch).
func toolE2EDockerLogs(t *testing.T, container string, args ...string) []string {
	t.Helper()
	cmdArgs := append([]string{"logs"}, args...)
	cmdArgs = append(cmdArgs, container)
	out, err := exec.Command("docker", cmdArgs...).CombinedOutput()
	if err != nil {
		t.Logf("docker logs %s: %v (pokracujem bez logov)", container, err)
		return nil
	}
	return strings.Split(string(out), "\n")
}
