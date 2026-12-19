// Testy requirement S4 (P2) — investigationExecutor.guidanceNoteFor +
// clusterCategoryFor + Run wiring: dynamický INVESTIGATION GUIDANCE blok
// (generická empty-result retry politika + category-gated argocd hint) pre
// prvú user správu. Čisto in-memory (fake Clusters/LLM, vzor
// investigate_datasource_test.go) — žiadna DB ani env manipulácia.
//
// Kľúčové kontrakty:
//   - generická časť sa renderuje vždy (blok nikdy nie je prázdny, keď ho Run
//     skladá);
//   - argocd časť LEN kategória k8s (+ nakonfigurovaný argocd klient) — inak
//     by hint odporúčal nástroj, ktorý unavailable note zakazuje;
//   - žiadny menovaný nástroj nesmie byť z "bez handlera" množiny
//     (k8s_read/db_select) — rozpor s unavailable note by pálil budget;
//   - soft-fail čítania kategórie → generic-only (bez chyby).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// guideExecWithCluster — dsExecutor + fake Clusters s jedným klastrom danej
// kategórie; vráti executora + string id klastra (per-run gate vstup).
func guideExecWithCluster(t *testing.T, category string) (*investigationExecutor, string) {
	t.Helper()
	clusters := newFakeClusters()
	clusterID := store.NewID()
	if err := clusters.Create(t.Context(), store.ProblemCluster{ID: clusterID, Category: category}); err != nil {
		t.Fatalf("fake clusters Create: %v", err)
	}
	exec := dsExecutor(t, &dsCaptureLLM{})
	exec.repos.Clusters = clusters
	return exec, clusterID.String()
}

// TestGuidanceNoteFor_GenericAlwaysRendered (S4, acceptance e)
// blok je neprázdny vždy, nesie EN header + generickú empty-result retry
// politiku s run-dostupnými nástrojmi; argocd hint sa pri nek8s kategórii
// NErenderuje (aj s nakonfigurovaným argocd klientom).
func TestGuidanceNoteFor_GenericAlwaysRendered(t *testing.T) {
	for _, category := range []string{"net", "dns", "generic", ""} {
		exec, clusterID := guideExecWithCluster(t, category)
		exec.argocdObs = &ingest.ArgoCDClient{} // nakonfigurovaný klient nesmie sám o sebe zapnúť hint
		got := exec.guidanceNoteFor(t.Context(), clusterID)
		if got == "" {
			t.Fatalf("kategória %q: guidance blok je prázdny, čakám generickú časť", category)
		}
		for _, want := range []string{
			"INVESTIGATION GUIDANCE (avoid false UNRESOLVED on empty results)",
			"do NOT conclude UNRESOLVED immediately",
			"loki_label_values",
			"orbit_executions",
			"refetch_evidence",
			guidanceNoteDNSAndCRD, // D7: DNS evidenčná váha + CRD zdroj (vždy)
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("kategória %q: blok neobsahuje %q:\n%s", category, want, got)
			}
		}
		if strings.Contains(got, "argocd_api") {
			t.Fatalf("kategória %q: argocd hint sa nesmie renderovať:\n%s", category, got)
		}
	}
}

// TestGuidanceNoteFor_ArgoCDHintGatedByCategoryAndClient (S4)
// argocd hint sa renderuje LEN pri kategórii k8s (po normalizácii) A
// nakonfigurovanom argocd klientovi (env-gated — bez klienta je argocd_api v
// unavailable note, hint by ho zakazoval a odporúčal zároveň).
func TestGuidanceNoteFor_ArgoCDHintGatedByCategoryAndClient(t *testing.T) {
	t.Run("k8s + klient → hint", func(t *testing.T) {
		exec, clusterID := guideExecWithCluster(t, "k8s")
		exec.argocdObs = &ingest.ArgoCDClient{}
		got := exec.guidanceNoteFor(t.Context(), clusterID)
		if !strings.Contains(got, guidanceNoteArgoCD) {
			t.Fatalf("k8s + klient: argocd hint chýba:\n%s", got)
		}
		if !strings.Contains(got, "argocd_api") {
			t.Fatalf("k8s + klient: hint neuvádza argocd_api:\n%s", got)
		}
	})

	t.Run("kategória po normalizácii (case/space) → hint", func(t *testing.T) {
		exec, clusterID := guideExecWithCluster(t, " K8s ")
		exec.argocdObs = &ingest.ArgoCDClient{}
		if got := exec.guidanceNoteFor(t.Context(), clusterID); !strings.Contains(got, "argocd_api") {
			t.Fatalf("normalizovaná kategória ' K8s ' musí spustiť hint:\n%s", got)
		}
	})

	t.Run("k8s bez klienta → bez hintu", func(t *testing.T) {
		exec, clusterID := guideExecWithCluster(t, "k8s")
		got := exec.guidanceNoteFor(t.Context(), clusterID)
		if strings.Contains(got, "argocd_api") {
			t.Fatalf("k8s bez nakonfigurovaného klienta: hint nesmie ukazovať na unavailable nástroj:\n%s", got)
		}
	})
}

// TestGuidanceNoteFor_SoftFailGenericOnly (S4): níl repo /
// neplatný clusterID / neznámy klaster → generic-only (žiadna chyba, žiadny
// argocd hint), rovnaká soft-fail kultúra ako correctionMemoryFor.
func TestGuidanceNoteFor_SoftFailGenericOnly(t *testing.T) {
	t.Run("nil Clusters repo", func(t *testing.T) {
		exec := dsExecutor(t, &dsCaptureLLM{})
		exec.argocdObs = &ingest.ArgoCDClient{}
		got := exec.guidanceNoteFor(t.Context(), store.NewID().String())
		if !strings.Contains(got, "INVESTIGATION GUIDANCE") || strings.Contains(got, "argocd_api") {
			t.Fatalf("nil repo → generic-only, dostal:\n%s", got)
		}
	})

	t.Run("neplatný clusterID", func(t *testing.T) {
		exec, _ := guideExecWithCluster(t, "k8s")
		exec.argocdObs = &ingest.ArgoCDClient{}
		got := exec.guidanceNoteFor(t.Context(), "not-a-uuid")
		if !strings.Contains(got, "INVESTIGATION GUIDANCE") || strings.Contains(got, "argocd_api") {
			t.Fatalf("neplatný clusterID → generic-only, dostal:\n%s", got)
		}
	})

	t.Run("neznámy klaster (Get miss)", func(t *testing.T) {
		exec, _ := guideExecWithCluster(t, "k8s")
		exec.argocdObs = &ingest.ArgoCDClient{}
		got := exec.guidanceNoteFor(t.Context(), store.NewID().String())
		if !strings.Contains(got, "INVESTIGATION GUIDANCE") || strings.Contains(got, "argocd_api") {
			t.Fatalf("Get miss → generic-only, dostal:\n%s", got)
		}
	})
}

// TestGuidanceNoteFor_NoUnavailableToolsMentioned (S4 prompt
// parita): guidance text nesmie menovať registrované nástroje BEZ handlera —
// k8s_read/db_select sú v unavailable note ("do NOT call"); odporúčanie v
// guidance by bolo v priamom rozpore (self-debugging kultúra).
// Ak raz dostanú handler, tento test padne a text sa aktualizuje spolu s nimi.
func TestGuidanceNoteFor_NoUnavailableToolsMentioned(t *testing.T) {
	exec, clusterID := guideExecWithCluster(t, "k8s")
	exec.argocdObs = &ingest.ArgoCDClient{}
	got := exec.guidanceNoteFor(t.Context(), clusterID)
	for _, banned := range []string{"k8s_read", "db_select", "harbor_api", "zabbix_api"} {
		if strings.Contains(got, banned) {
			t.Fatalf("guidance blok menuje unavailable nástroj %q:\n%s", banned, got)
		}
	}
}

// TestGuidanceNoteFor_DNSAndCRDPolicy (D7): presné bajty DNS/CRD
// pravidla + jeho prítomnosť v bloku pre nek8s kategóriu. dns_resolve je
// dostupný — pravidlo len znižuje evidenčnú váhu jeho výsledku (nemôže
// odporovať dostupnosti); CRD registration nie je tool, jediný zdroj je
// cluster_context_seed. Unavailable mená (k8s_read/db_select) sa v D7 vete
// ZÁMERNE neuvádzajú — ich vymedzenie nesie D6 error.
func TestGuidanceNoteFor_DNSAndCRDPolicy(t *testing.T) {
	const want = "- dns_resolve is available, but its result is existence evidence only, not decisive proof of service state (a DNS record may exist while the service is down). " +
		"CRD registration is NOT available as a tool — the only source is the pre-loaded cluster_context_seed; do not reference tools that do not exist.\n"
	if guidanceNoteDNSAndCRD != want {
		t.Fatalf("guidanceNoteDNSAndCRD = %q\nwant %q", guidanceNoteDNSAndCRD, want)
	}
	exec, clusterID := guideExecWithCluster(t, "generic")
	got := exec.guidanceNoteFor(t.Context(), clusterID)
	if !strings.Contains(got, guidanceNoteDNSAndCRD) {
		t.Fatalf("blok neobsahuje DNS/CRD pravidlo:\n%s", got)
	}
	if !strings.Contains(got, "dns_resolve is available") {
		t.Fatalf("pravidlo nesmie zakazovať dostupný dns_resolve:\n%s", got)
	}
	for _, banned := range []string{"k8s_read", "db_select"} {
		if strings.Contains(got, banned) {
			t.Fatalf("D7 pravidlo nesmie menovať unavailable nástroj %q:\n%s", banned, got)
		}
	}
}

// TestInvestigationExecutorRunGuidanceWiring (S4 wiring seam)
// offline scripted Run (vzor TestDataSourceContextFor_RendersLokiInventoryInPrompt)
// → prvá user správa nesie INVESTIGATION GUIDANCE blok s argocd hintom (k8s
// klaster + nakonfigurovaný klient) — dokazuje, že Run plní Config.GuidanceNote
// a render prechádza cez agentloop do promptu.
func TestInvestigationExecutorRunGuidanceWiring(t *testing.T) {
	llm := &dsCaptureLLM{resp: []string{dsFinalReport}}
	exec := dsExecutor(t, llm)
	clusters := newFakeClusters()
	clusterID := store.NewID()
	if err := clusters.Create(t.Context(), store.ProblemCluster{ID: clusterID, Category: "k8s"}); err != nil {
		t.Fatalf("fake clusters Create: %v", err)
	}
	exec.repos.Clusters = clusters
	exec.argocdObs = &ingest.ArgoCDClient{}

	out := exec.Run(t.Context(), investigate.ExecutionInput{
		InvestigationID: store.NewID().String(),
		ClusterID:       clusterID.String(),
		Attempt:         1,
	})
	if out.Err != nil {
		t.Fatalf("Run Err=%v, čakal nil (guidance blok nesmie zhodiť beh)", out.Err)
	}

	first := dsFirstUser(t, llm)
	for _, want := range []string{
		"INVESTIGATION GUIDANCE (avoid false UNRESOLVED on empty results)",
		"loki_label_values",
		"argocd_api",
	} {
		if !strings.Contains(first, want) {
			t.Fatalf("prvá user správa neobsahuje %q:\n%s", want, first)
		}
	}
}

// guideExecWithAnchors — guideExecWithCluster variant s explicitnými
// SharedAnchors klastra (review finding P-7): proc-anchor gate číta
// výhradne SharedAnchors (models.go:55), nie členské kotvy.
func guideExecWithAnchors(t *testing.T, anchors []domain.Anchor) (*investigationExecutor, string) {
	t.Helper()
	raw, err := json.Marshal(anchors)
	if err != nil {
		t.Fatalf("marshal anchors: %v", err)
	}
	clusters := newFakeClusters()
	clusterID := store.NewID()
	if err := clusters.Create(t.Context(), store.ProblemCluster{
		ID: clusterID, Category: "generic", SharedAnchors: raw,
	}); err != nil {
		t.Fatalf("fake clusters Create: %v", err)
	}
	exec := dsExecutor(t, &dsCaptureLLM{})
	exec.repos.Clusters = clusters
	return exec, clusterID.String()
}

// errGetClusters — fakeClusters s Get chybou (soft-fail čítací test P-7).
type errGetClusters struct {
	*fakeClusters
	err error
}

func (c *errGetClusters) Get(context.Context, pgtype.UUID) (store.ProblemCluster, error) {
	return store.ProblemCluster{}, c.err
}

// ak6OrbitFlows — stub Orbit s reálnym flow-list endpointom (GET
// /agents/flows; Orbit AgentFlowController.getFlows, SecurityConfig permitAll)
// vracajúcim dané mená ako JSON pole. Iné cesty → 404: zámena cesty sa
// prejaví chýbajúcim bulletom (test nedrží stav v handler goroutine).
func ak6OrbitFlows(t *testing.T, flows []string) *ingest.OrbitClient {
	t.Helper()
	body, err := json.Marshal(flows)
	if err != nil {
		t.Fatalf("marshal flows: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents/flows" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return ingest.NewOrbitClient(srv.URL+"/api", nil)
}

// TestAK6_ProcAnchorOrbitGuidance (P-7 rezíduum note 7344 bod 2)
// orbit bullet sa renderuje LEN keď hodnota `proc` kotvy zodpovedá reálnemu
// Orbit flow menu — samotná prítomnosť typu už nestačí (dnes over-triggeruje).
// Bez proc kotvy (host-only / prázdne kotvy) sa NErenderuje a generická časť
// ostáva.
func TestAK6_ProcAnchorOrbitGuidance(t *testing.T) {
	t.Run("anchor value = reálny flow → orbit bullet", func(t *testing.T) {
		exec, clusterID := guideExecWithAnchors(t, []domain.Anchor{
			{Type: anchorextract.ProcAnchorType, Value: "demo-pp-injection"},
		})
		// Orbit flow name nesie `_` — zhoda musí prejsť dash-normalizáciou
		// (anchorextract.ProcAnchor), nie porovnaním surových reťazcov.
		exec.orbitObs = ak6OrbitFlows(t, []string{"demo_pp_injection", "regex-error-scanner"})
		got := exec.guidanceNoteFor(t.Context(), clusterID)
		if !strings.Contains(got, guidanceNoteProcAnchor) {
			t.Fatalf("zhoda kotvy s flow: orbit bullet chýba:\n%s", got)
		}
		for _, want := range []string{"orbit_executions first", "execution history", "dash-normalized"} {
			if !strings.Contains(got, want) {
				t.Fatalf("orbit bullet neobsahuje %q:\n%s", want, got)
			}
		}
		if !strings.Contains(got, "INVESTIGATION GUIDANCE") {
			t.Fatalf("generická časť musí ostať:\n%s", got)
		}
	})

	t.Run("anchor value nie je žiadny flow → bez bulletu", func(t *testing.T) {
		exec, clusterID := guideExecWithAnchors(t, []domain.Anchor{
			{Type: anchorextract.ProcAnchorType, Value: "neexistujuci-flow"},
		})
		exec.orbitObs = ak6OrbitFlows(t, []string{"demo_pp_injection", "regex-error-scanner"})
		got := exec.guidanceNoteFor(t.Context(), clusterID)
		if strings.Contains(got, "Proc anchor") {
			t.Fatalf("mismatch kotva↔flow: orbit bullet sa nesmie renderovať:\n%s", got)
		}
		if !strings.Contains(got, "INVESTIGATION GUIDANCE") {
			t.Fatalf("generická časť musí ostať:\n%s", got)
		}
	})

	t.Run("bez proc kotvy → bez bulletu", func(t *testing.T) {
		for _, anchors := range [][]domain.Anchor{
			{{Type: "host", Value: "gw-1"}},
			{},
		} {
			exec, clusterID := guideExecWithAnchors(t, anchors)
			// flow zdroj je dostupný — bullet nesmie vzniknúť z prítomnosti flowov.
			exec.orbitObs = ak6OrbitFlows(t, []string{"demo_pp_injection"})
			got := exec.guidanceNoteFor(t.Context(), clusterID)
			if strings.Contains(got, guidanceNoteProcAnchor) || strings.Contains(got, "Proc anchor") {
				t.Fatalf("anchors=%v: orbit bullet sa nesmie renderovať:\n%s", anchors, got)
			}
			if !strings.Contains(got, "INVESTIGATION GUIDANCE") {
				t.Fatalf("anchors=%v: generická časť chýba:\n%s", anchors, got)
			}
		}
	})
}

// TestAK6_ProcAnchorMatchesFlowTable — čistá zhoda kotva↔flow: obe strany
// normalizuje tá istá funkcia (anchorextract.ProcAnchor: lowercase + `_`→`-`),
// prázdny vstup na ktorejkoľvek strane = žiadna zhoda (bullet sa nespustí).
func TestAK6_ProcAnchorMatchesFlowTable(t *testing.T) {
	cases := []struct {
		name    string
		anchors []string
		flows   []string
		want    bool
	}{
		{"underscore flow vs dash kotva", []string{"demo-pp-injection"}, []string{"demo_pp_injection"}, true},
		{"dash flow vs dash kotva", []string{"regex-error-scanner"}, []string{"regex-error-scanner"}, true},
		{"case a medzery", []string{"Regex-Error-Scanner "}, []string{" regex_error_scanner"}, true},
		{"mismatch", []string{"demo-pp-injection"}, []string{"regex-error-scanner"}, false},
		{"žiadne kotvy", nil, []string{"demo_pp_injection"}, false},
		{"žiadne flowy", []string{"demo-pp-injection"}, nil, false},
		{"prázdne hodnoty preskočené", []string{"  "}, []string{""}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := procAnchorMatchesFlow(tc.anchors, tc.flows); got != tc.want {
				t.Fatalf("procAnchorMatchesFlow(%v, %v) = %v, chcelo sa %v", tc.anchors, tc.flows, got, tc.want)
			}
		})
	}
}

// TestAK6_ProcAnchorSoftFail (P-7 rezíduum): chybové cesty NIE sú
// tiché — chyba čítania klastra aj chyba čítania Orbit flowov sa zaloguje
// (WARN, captureLogger) a bullet sa skipne; žiadna chyba ani panika von.
func TestAK6_ProcAnchorSoftFail(t *testing.T) {
	t.Run("nil Clusters repo", func(t *testing.T) {
		exec := dsExecutor(t, &dsCaptureLLM{})
		got := exec.guidanceNoteFor(t.Context(), store.NewID().String())
		if strings.Contains(got, "Proc anchor") || !strings.Contains(got, "INVESTIGATION GUIDANCE") {
			t.Fatalf("nil repo → generic-only, dostal:\n%s", got)
		}
	})

	t.Run("neplatný clusterID", func(t *testing.T) {
		exec, _ := guideExecWithAnchors(t, []domain.Anchor{
			{Type: anchorextract.ProcAnchorType, Value: "demo-pp-injection"},
		})
		got := exec.guidanceNoteFor(t.Context(), "not-a-uuid")
		if strings.Contains(got, "Proc anchor") || !strings.Contains(got, "INVESTIGATION GUIDANCE") {
			t.Fatalf("neplatný clusterID → generic-only, dostal:\n%s", got)
		}
	})

	t.Run("Get chyba → bez bulletu + WARN", func(t *testing.T) {
		cl := &captureLogger{}
		exec := dsExecutor(t, &dsCaptureLLM{})
		exec.log = cl
		exec.repos.Clusters = &errGetClusters{fakeClusters: newFakeClusters(), err: errors.New("db down")}
		got := exec.guidanceNoteFor(t.Context(), store.NewID().String())
		if strings.Contains(got, "Proc anchor") || !strings.Contains(got, "INVESTIGATION GUIDANCE") {
			t.Fatalf("Get chyba → generic-only, dostal:\n%s", got)
		}
		if countWarns(cl, "guidance proc anchor: cluster čítanie zlyhalo") != 1 {
			t.Fatalf("Get chyba musí byť zalogovaná (nie tichý skip): %+v", cl.warns)
		}
	})

	t.Run("Orbit read error → bez bulletu + WARN", func(t *testing.T) {
		cl := &captureLogger{}
		exec, clusterID := guideExecWithAnchors(t, []domain.Anchor{
			{Type: anchorextract.ProcAnchorType, Value: "demo-pp-injection"},
		})
		exec.log = cl
		exec.orbitObs = ingest.NewOrbitClient("http://127.0.0.1:1", nil) // nič nepočúva
		got := exec.guidanceNoteFor(t.Context(), clusterID)
		if strings.Contains(got, "Proc anchor") || !strings.Contains(got, "INVESTIGATION GUIDANCE") {
			t.Fatalf("Orbit chyba → generic-only, dostal:\n%s", got)
		}
		if countWarns(cl, "guidance proc anchor: orbit flows čítanie zlyhalo") != 1 {
			t.Fatalf("Orbit chyba musí byť zalogovaná (nie tichý skip): %+v", cl.warns)
		}
	})
}

// TestGuidanceNoteFor_DiscoveryFirstPolicy (review finding): discovery-first
// politika je v bloku VŽDY (aj generic-only cesta bez klastra) — presne 3
// riadky VERBATIM z issue, každý práve raz.
func TestGuidanceNoteFor_DiscoveryFirstPolicy(t *testing.T) {
	exec := dsExecutor(t, &dsCaptureLLM{})
	got := exec.guidanceNoteFor(t.Context(), store.NewID().String())
	for _, line := range []string{
		"discovery first: before filtering, confirm the label/metric/host exists for THIS entity",
		"never invent domains: instance is host:port, not an IP range; metric names carry _total/_responses suffix",
		"zero series is a failure of the selector, not absence of the thing — fix the selector or say so",
	} {
		if n := strings.Count(got, line); n != 1 {
			t.Fatalf("discovery-first riadok %q má výskytov %d, čakám 1:\n%s", line, n, got)
		}
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
