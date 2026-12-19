//go:build m3exit

// M3 exit brána (requirement-citation-gate, #78): jeden test, tri
// sub-gáty v poradia citation-gate → quorum-green → llm-down. CI job `m3-exit-
// check` (stage test, blocking) volá LEN tento súbor cez build tag `m3exit` —
// rovnaká kultúra ako `-tags m2exit` (m2-exit-check) a `-tags e2e`, takže
// defaultné `go test ./...` ostáva nedotknuté a brána sa nedá obskočiť zabud-
// nutým tagom (D2).
//
// PORADIE SUBTESTOV NIE JE náhodné (D2): migrácia beží VŠETKY subtesty spoločne
// v m3EnsureMigrated (JEDEN up-cyklus), potom každý subtest pracuje na VLASTNEJ
// investigácii nad tým istým zásobníkom — žiadne opätovné seedovanie schémy.
// Zdroje (pool) sú registrované na RODIČOVSKOM teste (LIFO cleanup), inak by
// cleanup subtestu zatvoril pool, z ktorého meria ďalší subtest.
//
// ZÁBER A citation-gate (F-403, AK #35/#78-3): reálna investigácia new→closed
// nad reálnym Postgres, kde lead (falošný LLM, deterministický skript) vráti
// finálny report s PLANTNUTÝM syntetickým claimom (bez quoted_evidence —
// neoveriteľný claim, requirement strict kontrakt). reportSinkAdapter.Save
// spustí citation.Gate EŠTE pred renderom →
// FAIL claim → ROOT CAUSE→HYPOTHESIS downgrade (ApplyDowngrade). Asert: stav
// closed, report existuje, root_cause_status == UNRESOLVED, claims[] prázdne,
// downgradovaný claim v hypotheses[] s elimination_reason ~ excerpt_mismatch.
//
// ZÁBER B quorum-green (F-404, AK #78-4): tá istá dráha, claim je grounding
// (quoted_evidence snippet je doslovný fragment evidencie → ratio ≥ 0.95 →
// PASS, requirement) a
// nakonfigurovaná verify reťaz spustí skutočný 2-model quorum verifier →
// "approved" → PROVEN zachovaný, degraded == false. Asert: closed, PROVEN,
// verifier_verdict == approved, quorum_degraded == false.
//
// ZÁBER C llm-down (AK #78-5, pitfall note negatívna vetva): falošný LLM vracia
// ErrLLMUnavailable → executor vracia typed chybu → DefaultStallClassifier ju
// rozozná (llm_unavailable) → investigácia STALL (nie crash, nie tichý úspech),
// po maxAutoRetries=2 vyčerpaní → terminálne failed + dead_letter zápis (DLQ).
// Deterministické posunom hodín (5 min backoff), nie spánok.
//
// DETERMINIZÁCIA (#138): clock.Advance pred každým ďalším stallom je gate-ovaný
// na retry_scheduled event pre CURRENT attempt (m3WaitForRetryScheduled), nie
// len na stalled riadok (waitForInv). doStall persistuje stalled riadok (Update
// L484 + state_transition event L495) skôr, než ukotví NextRetryAt (nowFunc po
// commite); waitForInv observer + clock.Advance v tom okne by otrávil NextRetryAt
// (race #138, opravené v manager.go). Kým retry_scheduled event s wantAttempt
// neexistuje, doStall tohto stallu nedokončil posledný commit → advance by ho
// otrávil. Gate na posledný commit doStall = jediná korektná synchronizácia.
//
// Falošný LLM + falošný ToolRunner sú JEDINÉ fake komponenty (offline nevyhnutné,
// FCT-2026-0048 — apko/DHI image nemá gcc, živý LLM v CI nedostupný). Všetky
// ostatné komponenty sú REÁLNE: investigate.Manager (core), store bridge,
// EvidenceRecorder/ReportSink/DeadLetterSink adaptéry (cmd), citation.Gate
// (core) bežia nad skutočným Postgres — brána teda overuje SKUTOČNÉ zapojenie,
// nie fiktívny priebeh (pitfall note: green bez brány je zakázaný).
//
// DB (D1/D4, zdieľané s m2): GNOT_M3_DB_DSN nastavený → externá DB (CI =
// postgres service kontajner, k8s runner NEMÁ docker). Nenastavený + CI →
// FATÁLNE, nikdy skip. Nenastavený + lokál + docker → testcontainers. Bez
// dockera + lokál → SKIP s dôvodom. DSN sa nikde nevypisuje (AGENTS.md).
//
// Evidence pre citation-gate/quorum-green: po Trigger seedneme JEDNU determi-
// nickú evidenciu s PEVNÝM UUID (store-existencia; #146 claimy citujú
// run-zapísané UUID, o verdikte gate rozhodne ich quoted_evidence snippet —
// requirement). Lead zámerne NEcituje túto evidenciu sám (loop ju nevidí v
// message obsahu) — deterministické, bez závislosti od náhodného ID, ktoré by
// inak vygeneroval evidence recorder.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// m3DSNEnv — DSN externej DB (línia s GNOT_M2_DB_DSN / GNOT_E2E_DB_DSN).
	m3DSNEnv = "GNOT_M3_DB_DSN"

	// m3MigrationsDir — migrácie na disku (CWD je cmd/gnothective).
	m3MigrationsDir = "../../internal/store/migrations"

	// m3WantMigrations — zmrazený počítateľný rozsah (000001..000021).
	m3WantMigrations = 21

	// m3ClusterSalt — fixná soľ pre deterministickú deriváciu per-subtest cluster
	// UUID (SHA-256). Rovnaká soľ + meno subtestu = rovnaké UUID naprieč behmi,
	// iná soľ by rozbila determinizmus, preto je nemenná konštanta (nie time.Now).
	m3ClusterSalt = "gnothective-m3-per-subtest-cluster-salt"

	// m3EvidenceID — pevné kanonické UUID seednutej evidence (store-existencia
	// pre gate; #146 claimy citujú run-zapísané UUID). O verdikte gate rozhodne
	// quoted_evidence snippet vs použiteľná báza (requirement).
	m3EvidenceID = "11111111-1111-4111-8111-111111111111"

	// m3EvidenceGrounded — raw_result seednutej evidence (citované citation_
	// testom TestGateMismatchedExcerpt/TestGateEquivalentExcerpt → deterministický
	// pass/fail pomer voči claim textom nižšie). Run-zapísaná kópia (stub tool
	// result) je jsonbSafeEvidence obalená → head view bázy pre gate je
	// `{"text":"database connection pool exhausted, max connections = 100"}`;
	// m3QuoteGrounded je doslovný fragment tejto bázy (requirement).
	m3EvidenceGrounded = "database connection pool exhausted, max connections = 100"

	// m3ClaimGrounded — grounded claim; gate ho púšťa cez quoted_evidence
	// snippet m3QuoteGrounded (doslovný fragment bázy → ratio 1.0 ≥ 0.95)
	// (quorum-green; requirement trojzložková validácia).
	m3ClaimGrounded = "Database connection pool exhausted, max connections = 100"

	// m3QuoteGrounded — quoted_evidence snippet grounded claimu: 4-tokenový
	// doslovný fragment head view bázy (m3EvidenceGrounded) → oknové ratio 1.0
	// ≥ DefaultThreshold 0.95 → PASS zložky 2 (requirement).
	m3QuoteGrounded = "database connection pool exhausted"

	// m3ClaimSynthetic — syntetický claim: fakt nie je v citovanej evidencii
	// (disk/latency vs db_pool) → claim zámerne NENESIE quoted_evidence
	// (strict kontrakt requirement: prázdne quoted_evidence = neoveriteľný
	// claim) → FAIL excerpt_mismatch (citation-gate).
	m3ClaimSynthetic = "disk write latency spiked to 500 milliseconds on the volume"

	// --- golden seed (e2e-reallm): 3 deterministické E-05 riadky ---
	// Pevné UUID (distinct od m3EvidenceID 1111…), deterministické raw_result
	// (≤13 normalizovaných tokenov — krátka báza pre oknové ratio)
	// a pevné Ts (žiadny time.Now()). Prompt hint ich agentovi sprístupní cez
	// refetch_evidence s evidence_id → citation gate quoted_evidence match (PASS).
	m3SeedLokiProbeID     = "33333333-3333-4333-8333-333333333333"
	m3SeedLokiProbeRaw    = "gitaly health probe failed on gitaly-worker-3 at 2026-09-10T02:14:07Z"
	m3SeedLokiGRPCID      = "44444444-4444-4444-8444-444444444444"
	m3SeedLokiGRPCRaw     = "grpc status UNAVAILABLE code 14 reported on port 8095 after 5000ms deadline"
	m3SeedTempoRestartID  = "55555555-5555-4555-8555-555555555555"
	m3SeedTempoRestartRaw = "gitaly-storage restart on gitaly-worker-3 at 2026-09-10T02:31:44Z cleared DEAD state"

	// m3SeedTs — deterministické timestampy golden riadkov (UTC).
	m3SeedTsProbe   = "2026-09-10T02:14:07Z"
	m3SeedTsGRPC    = "2026-09-10T02:14:17Z"
	m3SeedTsRestart = "2026-09-10T02:31:44Z"

	// m3GoldenSeeds — počet deterministických E-05 riadkov, ktoré seedne
	// m3SeedEvidenceGolden (3: loki probe, loki grpc, tempo restart). Horná
	// hranica pre K5 soft refetch gate: UNRESOLVED report vyžaduje aspoň toľko
	// refetch pokusov (fenotyp D — lazy UNRESOLVED).
	m3GoldenSeeds = 3
)

// m3ClusterIDFor — deterministické UUID odvodené z mena subtestu. SHA-256 reťazca
// „soľ+meno" formátuje ako UUID v tvare 8-4-4-4-12 s verziovým a variant bitom
// podla RFC 4122. Rovnaké meno = rovnaké UUID naprieč behmi (replikovateľnosť),
// rôzne mená = rôzne UUID (žiadna kontaminácia investigácií medzi subtestmi).
// Rieši fenotyp C: shared fixný m3ClusterID viedol k tomu, že stalled investigácia
// v llm-down blokovala Trigger ďalšieho subtestu cez AntiRedundancyGate.
func m3ClusterIDFor(subName string) string {
	sum := sha256.Sum256([]byte(m3ClusterSalt + subName))
	sum[6] = (sum[6] & 0x0f) | 0x50 // version nibble (tvar UUID, digest je SHA-256)
	sum[8] = (sum[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// m3LazyUnresolved — čistá rozhodovacia funkcia K5 soft refetch gate (issue
// #102, TEST ONLY — žiadny produkčný downgrade). UNRESOLVED report je „lazy"
// práve vtedy, keď root_cause == UNRESOLVED A model neurobil aspoň toľko refetch
// pokusov koľko bolo seednutých evidence IDs (fenotyp D). Anti-hallucination
// zachovaná: meriame SNHU (refetchAttempts), nie výsledok (nezvyšujeme nárok na
// claims ani nedowngradujeme report). Testovateľná bez LLM (TestM3LazyUnresolved).
func m3LazyUnresolved(reportRootCause string, refetchAttempts, seeds int) bool {
	return reportRootCause == string(agentloop.StatusUnresolved) && refetchAttempts < seeds
}

// m3SurvivorVerdictAcceptable — AK#2 reformulácia (AC4) ako čistá
// funkcia (bez LLM/DB, testovateľná v TestM3SurvivorVerdictAcceptable). Pod
// survivor sémantikou (review finding adjudikátor nad rolami; #328) je UNPROVEN legitímny
// výsledok reportu — multiple_supported (R5), no_positive_survivor_support,
// unverified_rival_counter — nie zlyhanie brány. PROVEN ostáva prijímaný
// (pôvodné AK#2). UNRESOLVED (gate downgrade / neverifikovaný jediný claim),
// ELIMINATED_ALL, POTENTIAL_CANDIDATE a prázdny status ostávajú FAIL —
// fail-closed: protokolové a grounding zlyhania sa nemaskujú.
func m3SurvivorVerdictAcceptable(status string) bool {
	switch status {
	case string(agentloop.StatusProven), string(agentloop.StatusUnproven):
		return true
	default:
		return false
	}
}

// m3QuorumVerdictAcceptable — AK#4 reformulácia (AC4) ako čistá
// funkcia. Nárok na kvórum sa odvodzuje od survivor verdiktu:
//   - PROVEN: plný nárok nezmenený — quorum_degraded=false ∧ verdict "approved"
//     (kolízia/degraded kvórum je regresia, #306).
//   - UNPROVEN: degraded je legitímny dôsledok survivor sémantiky (#328
//     unverified_rival_counter, #205 P-2 unsupported objection) → prijíma sa
//     verdict "approved" alebo "degraded"; prázdny verdict (verifier neodbehol /
//     parse-fail, quorum.go bunka 6) a "rejected" (hard reject) ostávajú FAIL.
func m3QuorumVerdictAcceptable(rootCauseStatus, verifierVerdict string, degraded bool) bool {
	if rootCauseStatus == string(agentloop.StatusUnproven) {
		return verifierVerdict == "approved" || verifierVerdict == agentloop.VerifierVerdictDegraded
	}
	return !degraded && verifierVerdict == "approved"
}

// TestM3ClusterIDFor — dôkaz determinizmu per-subtest cluster UUID (tagged-only,
// žiadna DB/LLM). Rovnaké meno = rovnaké UUID naprieč volaniami; štyri rôzne mená
// = štyri rôzne UUID (žiadna kontaminácia medzi subtestmi). Overuje aj platný
// RFC 4122 tvar (store.ParseUUID). Mená = base podmená štyroch subtestov brány.
func TestM3ClusterIDFor(t *testing.T) {
	names := []string{"citation-gate", "quorum-green", "llm-down", "e2e-reallm"}
	seen := make(map[string]bool)
	for _, n := range names {
		a := m3ClusterIDFor(n)
		if b := m3ClusterIDFor(n); a != b {
			t.Errorf("m3ClusterIDFor(%q) nie je deterministické: %s != %s", n, a, b)
		}
		if _, perr := store.ParseUUID(a); perr != nil {
			t.Errorf("m3ClusterIDFor(%q) = %s nie je platné UUID: %v", n, a, perr)
		}
		if seen[a] {
			t.Errorf("m3ClusterIDFor kolízia medzi rôznymi menami: %s", a)
		}
		seen[a] = true
	}
}

// TestM3LazyUnresolved — K5 soft refetch gate ako čistá funkcia (bez LLM/DB):
// UNRESOLVED + refetch_attempts < seeds → lazy (true); PROVEN, alebo dosť
// refetch pokusov → nie lazy (false). Overuje hranice aj že meriame snahu, nie
// výsledok (UNRESOLVED s dostatkom refetchov NIE je lazy).
func TestM3LazyUnresolved(t *testing.T) {
	cases := []struct {
		name           string
		rootCause      string
		refetch, seeds int
		want           bool
	}{
		{"unresolved bez refetchu", string(agentloop.StatusUnresolved), 0, 3, true},
		{"unresolved málo refetchov", string(agentloop.StatusUnresolved), 2, 3, true},
		{"unresolved presne seeds", string(agentloop.StatusUnresolved), 3, 3, false},
		{"unresolved dosť refetchov", string(agentloop.StatusUnresolved), 5, 3, false},
		{"proven bez refetchu", string(agentloop.StatusProven), 0, 3, false},
		{"eliminated bez refetchu", string(agentloop.StatusEliminatedAll), 0, 3, false},
	}
	for _, tc := range cases {
		if got := m3LazyUnresolved(tc.rootCause, tc.refetch, tc.seeds); got != tc.want {
			t.Errorf("%s: m3LazyUnresolved(%q, %d, %d) = %v, čakám %v", tc.name, tc.rootCause, tc.refetch, tc.seeds, got, tc.want)
		}
	}
}

// TestM3SurvivorVerdictAcceptable — AK#2 reformulácia (AC4) ako čistá
// funkcia (bez LLM/DB): PROVEN aj UNPROVEN sú legitímne survivor verdikty;
// UNRESOLVED/ELIMINATED_ALL/POTENTIAL_CANDIDATE a prázdny status ostávajú FAIL
// (fail-closed — protokolové a grounding zlyhania sa nemaskujú).
func TestM3SurvivorVerdictAcceptable(t *testing.T) {
	cases := []struct {
		status string
		want   bool
	}{
		{string(agentloop.StatusProven), true},
		{string(agentloop.StatusUnproven), true},
		{string(agentloop.StatusUnresolved), false},
		{string(agentloop.StatusEliminatedAll), false},
		{string(agentloop.StatusPotentialCandidate), false},
		{"", false},
	}
	for _, tc := range cases {
		if got := m3SurvivorVerdictAcceptable(tc.status); got != tc.want {
			t.Errorf("m3SurvivorVerdictAcceptable(%q) = %v, čakám %v", tc.status, got, tc.want)
		}
	}
}

// TestM3QuorumVerdictAcceptable — AK#4 reformulácia (AC4) ako čistá
// funkcia: PROVEN drží plný nárok (approved ∧ !degraded), UNPROVEN prijíma
// approved|degraded (survivor sémantika #328/#205 P-2), prázdny verdict
// (verifier neodbehol/parse-fail) a rejected (hard reject) ostávajú FAIL.
func TestM3QuorumVerdictAcceptable(t *testing.T) {
	cases := []struct {
		name     string
		status   string
		verdict  string
		degraded bool
		want     bool
	}{
		{"proven approved full", string(agentloop.StatusProven), "approved", false, true},
		{"proven approved ale degraded", string(agentloop.StatusProven), "approved", true, false},
		{"proven degraded", string(agentloop.StatusProven), agentloop.VerifierVerdictDegraded, false, false},
		{"proven prázdny verdict", string(agentloop.StatusProven), "", false, false},
		{"proven rejected", string(agentloop.StatusProven), "rejected", false, false},
		{"unproven approved", string(agentloop.StatusUnproven), "approved", false, true},
		{"unproven approved s degraded flagom", string(agentloop.StatusUnproven), "approved", true, true},
		{"unproven degraded", string(agentloop.StatusUnproven), agentloop.VerifierVerdictDegraded, true, true},
		{"unproven prázdny verdict", string(agentloop.StatusUnproven), "", false, false},
		{"unproven rejected", string(agentloop.StatusUnproven), "rejected", false, false},
	}
	for _, tc := range cases {
		if got := m3QuorumVerdictAcceptable(tc.status, tc.verdict, tc.degraded); got != tc.want {
			t.Errorf("%s: m3QuorumVerdictAcceptable(%q, %q, %v) = %v, čakám %v",
				tc.name, tc.status, tc.verdict, tc.degraded, got, tc.want)
		}
	}
}

// TestM3WaitWindow — m3WaitWindow fail-safe parser (TEST ONLY
// žiadna produkčná zmena). unset/empty/invalid/nonpositive → m3DefaultWaitWindow
// (5 s); kladné celé sekundy → n·time.Second. Zrkadlo defensive style
// ResolveToolCallTotal (budget.go:179).
func TestM3WaitWindow(t *testing.T) {
	cases := []struct {
		name  string
		value string
		unset bool
		want  time.Duration
	}{
		{"unset", "", true, m3DefaultWaitWindow},
		{"empty", "", false, m3DefaultWaitWindow},
		{"nečíselné", "abc", false, m3DefaultWaitWindow},
		{"nula", "0", false, m3DefaultWaitWindow},
		{"záporné", "-7", false, m3DefaultWaitWindow},
		{"platné 15", "15", false, 15 * time.Second},
		{"platné 1", "1", false, time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(m3WaitWindowEnv, tc.value) // cleanup: obnoví pôvodnú hodnotu
			if tc.unset {
				os.Unsetenv(m3WaitWindowEnv)
			}
			if got := m3WaitWindow(); got != tc.want {
				t.Errorf("%s: m3WaitWindow() = %s, čakám %s", tc.name, got, tc.want)
			}
		})
	}
}

// m3EvidenceHint — kontextový blok prvej user správy pre e2e-reallm
// pre-loaded evidence store + jediná garantovaná access cesta (refetch_evidence).
// Interpoluje IDs golden riadkov (produkčný kód hint netemplatuje — dostáva ho
// verbatim; test si ho skladá sám). Near-verbatim quoting instrukcia +
// quoted_evidence snippet (requirement strict kontrakt: gate matchuje
// doslovný 3-8 tokenový fragment 2. zložkou; chýbajúci snippet = excerpt_mismatch
// downgrade) sú load-bearing pre citation gate. Explicitná claims[] shape je
// rovnako load-bearing: kvórum excerpt feed čerpá len z claims[].evidence_ids +
// root_cause.evidence_ids (quorum.go verifierEvidenceIDs) a assembleFinalReport
// prepíše root_cause.evidence_ids run accumulatorom, do ktorého doRefetch nikdy
// nevkladá — bez explicitných claims[] by verifier nemal čo citovať
// (CI evidence 2026-09-12: claims=0 → excerpts empty → rejected). Je to zámerné
// hládanie modelu: schéma nevyžaduje claims (MAY), takto ju v tomto behu vynútime.
func m3EvidenceHint() string {
	return "NOTE: evidence for this problem is pre-loaded in the evidence store.\n" +
		"Use tool refetch_evidence with args {\"evidence_id\": \"<id>\"} to read each stored item.\n" +
		"Available evidence_ids:\n" +
		"- " + m3SeedLokiProbeID + " (loki_query: gitaly health probe)\n" +
		"- " + m3SeedLokiGRPCID + " (loki_query: gitaly grpc status)\n" +
		"- " + m3SeedTempoRestartID + " (tempo_search: gitaly-storage restart)\n" +
		"MANDATORY: in your final_report, every supporting fact you state must also appear in the \"claims\" array as\n" +
		"  {\"text\": \"<near-verbatim quote of the fetched evidence text>\", \"evidence_ids\": [\"<one or more of the IDs listed above>\"], \"quoted_evidence\": [\"<exact 3-8 token literal quote copied verbatim from the cited evidence text>\"]}\n" +
		"Each claim MUST carry at least one quoted_evidence snippet: an exact literal fragment of 3-8 tokens copied from the cited evidence — a claim without it is rejected by the citation gate as unverifiable. Produce at least one claim citing an evidence_id listed above for each decisive fact — quote the fetched evidence text as close to verbatim as possible (preserve hostnames, error codes, timestamps). A final_report whose decisive facts are recorded only in hypotheses without a cited claim will be treated as unsupported.\n"
}

// m3SeedEvidenceGolden — seedne 3 deterministické E-05 riadky pre e2e-reallm
// Volá sa AŽ PO Trigger (FK investigation_cascade). Rovnaká
// write cesta ako m3SeedEvidence (idempotentné, strconv.Quote). Pevné Ts
// (parameterizované — golden riadok nesmie závisieť od time.Now()).
func m3SeedEvidenceGolden(t *testing.T, repos store.Repos, invID string) {
	t.Helper()
	m3SeedEvidenceRow(t, repos, invID, m3SeedLokiProbeID, "loki_query", "gitaly health probe",
		mustM3TS(t, m3SeedTsProbe), m3SeedLokiProbeRaw)
	m3SeedEvidenceRow(t, repos, invID, m3SeedLokiGRPCID, "loki_query", "gitaly grpc status",
		mustM3TS(t, m3SeedTsGRPC), m3SeedLokiGRPCRaw)
	m3SeedEvidenceRow(t, repos, invID, m3SeedTempoRestartID, "tempo_search", "gitaly-storage restart",
		mustM3TS(t, m3SeedTsRestart), m3SeedTempoRestartRaw)
}

// mustM3TS — parse RFC3339 timestamp golden riadku (deterministický).
func mustM3TS(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("golden seed timestamp %q: %v", s, err)
	}
	return ts
}

// TestM3ExitCheck — M3 exit brána. TRI subtesty, poradie viazané (D2): najprv
// migrácia (spoločná), potom citation-gate → quorum-green → llm-down.
func TestM3ExitCheck(t *testing.T) {
	dsn := m3DBGate(t)
	m3EnsureMigrated(t, dsn)

	env := &m3Env{root: t, dsn: dsn}

	t.Run("citation-gate", env.subCitationGate)
	t.Run("quorum-green", env.subQuorumGreen)
	t.Run("llm-down", env.subLLMDown)
	t.Run("e2e-reallm", env.subRealLLM)
	t.Run("forced-fallback", env.subForcedFallback)
}

// -------------------------------------------------------------------- brána --

// m3DBGate — DSN zásobne (D4). Vetvy: GNOT_M3_DB_DSN → externá DB (CI);
// docker dostupný → testcontainers (lokál); bez dockera + CI → t.Fatalf
// (pitfall note — brána sa nesmie tváriť zelená); bez dockera + lokál → SKIP.
// Docker sonda = goldenDBSkipReason (ten istý probe ako m2/perf/golden testy).
func m3DBGate(t *testing.T) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv(m3DSNEnv)); dsn != "" {
		t.Logf("%s nastavený — externá DB, testcontainers vynechané", m3DSNEnv)
		return dsn
	}

	reason := goldenDBSkipReason(context.Background())
	if reason == "" {
		t.Log("docker daemon dostupný — lokálna cesta: testcontainers Postgres")
		return m3StartPostgres(t)
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("%s nie je nastavený a docker nie je dostupný — M3 exit brána sa nesmie skipnúť (PIT-2026-0076): %s. "+
			"V CI to nastavuje postgres service kontajner (job m3-exit-check v .gitlab-ci.yml).",
			m3DSNEnv, reason)
	}
	t.Skipf("lokálny dev bez DB aj bez Dockera — M3 exit brána nemá čo merať: %s", reason)
	return "" // Fatalf/Skipf ukončujú test (runtime.Goexit); kompilátor to nevie
}

// m3StartPostgres — testcontainers vetva (kópia m2StartPostgres, iné meno DB).
// Bez WithUsername/WithPassword → žiadny kredenčný literal v repozitári.
func m3StartPostgres(t *testing.T) string {
	t.Helper()

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_m3exit_test"),
		postgres.BasicWaitStrategies(),
	)
	if ctr != nil {
		t.Cleanup(func() {
			termCtx, termCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer termCancel()
			if terr := ctr.Terminate(termCtx); terr != nil {
				t.Errorf("terminate container: %v", terr)
			}
		})
	}
	if err != nil {
		t.Fatalf("postgres container (obraz %s): %v", image, err)
	}

	dsn, err := ctr.ConnectionString(setupCtx, "sslmode=disable", "timezone=UTC")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	t.Logf("postgres %s pripravený (testcontainers)", image)
	return dsn
}

// m3EnsureMigrated — aplikuj migrácie na DSN (test, nie externý správca DB).
// Subtesty potom pracujú na migrovanej schéme (E-04/E-05/E-07/E-17 tabuľky).
func m3EnsureMigrated(t *testing.T, dsn string) {
	t.Helper()

	version, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp: %v", err)
	}
	// Počítateľný rozsah: POD m3WantMigrations = ZLYHANIE (nie „pass s menej").
	upFiles, _, cerr := m3CountMigrationFiles()
	if cerr != nil {
		t.Fatalf("počet migračných súborov: %v", cerr)
	}
	if upFiles < m3WantMigrations {
		t.Errorf("up.sql súborov = %d, zmrazený rozsah vyžaduje aspoň %d (000001..000021)", upFiles, m3WantMigrations)
	}
	t.Logf("migrácie aplikované testom, schéma v%d (up.sql=%d)", version, upFiles)
}

func m3CountMigrationFiles() (up, down int, err error) {
	entries, rerr := os.ReadDir(m3MigrationsDir)
	if rerr != nil {
		return 0, 0, rerr
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if strings.HasSuffix(ent.Name(), ".up.sql") {
			up++
		}
		if strings.HasSuffix(ent.Name(), ".down.sql") {
			down++
		}
	}
	return up, down, nil
}

// ------------------------------------------------------------------ zásobník --

// m3Env — zdieľaný stav brány. root slúži na registráciu údržby zdrojov:
// pool musí prežiť všetky tri subtesty (LIFO cleanup na rodičovi).
type m3Env struct {
	root  *testing.T
	dsn   string
	stack m3Stack // shared zásobník všetkých subtestov (set v m3Assemble)
}

// m3Stack — reálny zásobník nad jedným poolom (shared všetkými subtestmi).
type m3Stack struct {
	pool  *pgxpool.Pool
	repos store.Repos
}

// m3Assemble — pool → repos (montáž = main.serve/perf test vzor). Pool žije na
// rodičovi (LIFO), aby prežil všetky subtesty.
func (e *m3Env) m3Assemble(t *testing.T) m3Stack {
	t.Helper()

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     e.dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-m3exit-tests",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	e.root.Cleanup(pool.Close) // LIFO na rodičovi — pool nesmie žiť kratšie ako subtesty

	st := m3Stack{pool: pool, repos: store.NewRepos(pool)}
	t.Logf("zásobník zostavený (repos nad poolom, application_name gnothective-m3exit-tests)")
	return st
}

// m3Manager — zloží investigate.Manager nad reálny store bridge + daný Executor.
// StallClassifier = DefaultStallClassifier (rozozná agentloop ErrLLMUnavailable),
// DLQSink = reálny store adaptér (E-17 dead_letter), Jitter = 0 (deterministické
// due bez spánkov). Logger = discardLogger (job log ide cez t.Logf, nie slog) —
// PRETOŽE len deterministické subtesty; voliteľný logger param prepíše len
// llm-down (#138/#131: stderr Warn+ aby requeue_failed/process_failed/claim_failed
// padli do job logu, nie do discard). ticker = per-test perióda Run slučky
// (success stačí okamžitý prvý tick; llm-down potrebuje krátku periódu medzi
// clock-advance a requeue).
func (e *m3Env) m3Manager(clock *m3Clock, exec investigate.Executor, ticker time.Duration, logger ...investigate.Logger) *investigate.Manager {
	lg := investigate.Logger(invLogger{log: discardLogger()}) // default discard
	if len(logger) > 0 && logger[0] != nil {
		lg = logger[0]
	}
	return investigate.NewManager(investigate.Options{
		Investigations:  store.NewInvestigationBridge(e.stack.pool),
		Events:          store.NewInvestigationBridge(e.stack.pool),
		Executor:        exec,
		StallClassifier: investigate.DefaultStallClassifier{},
		Now:             clock.Now,
		Jitter:          func() float64 { return 0 }, // 0.8·base backoff, deterministicky due
		Logger:          lg,
		DLQSink:         &dlqSinkAdapter{repo: e.stack.repos.DeadLetters}, // E-17
		TickerInterval:  ticker,
	})
}

// m3RunManager — spustí Manager.Run v gorutine (reálny produkčný driver),
// vráti cancel + done kanál. Volajúci poháňa stav clock.Advance + waitForInv,
// potom cancel (Run beží donekonečna kým ctx).
func (e *m3Env) m3RunManager(t *testing.T, mgr *investigate.Manager) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mgr.Run(ctx)
	}()
	return cancel, done
}

// m3WaitWindowEnv — env prepis čakacieho okna pre waitForInv/m3WaitForDLQ
// (TEST ONLY — žiadna produkčná zmena, AK-2). Hodnota v sekundách
// CI (job m3-exit-check) nastavuje 15 s proti E flake na pomalých k8s runneroch.
const m3WaitWindowEnv = "GNOT_M3_WAIT"

// m3DefaultWaitWindow — predvolené čakacie okno waitForInv okien (5 s).
const m3DefaultWaitWindow = 5 * time.Second

// m3WaitWindow — dĺžka čakacieho okna pre waitForInv/m3WaitForDLQ z env
// GNOT_M3_WAIT (sekundy). Fail-safe parser (zrkadlo ResolveToolCallTotal,
// budget.go:179): unset/empty/invalid/nonpositive → m3DefaultWaitWindow (5 s).
// TEST ONLY helper — produkčný kód ostáva nedotknutý (AK-2: test-local scale).
func m3WaitWindow() time.Duration {
	raw, ok := os.LookupEnv(m3WaitWindowEnv)
	if !ok {
		return m3DefaultWaitWindow
	}
	raw = strings.TrimSpace(raw)
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return m3DefaultWaitWindow
}

// m3ForceFallbackEnv — test-only env prepis (F2b): keď je nastavený
// (akákoľvek neprázdna hodnota), subForcedFallback obalí REÁLNY LiteLLM klient
// dekorátorom, ktorý primárny model reťaze [primary, fallback...] vždy vyhodí
// ErrLLMUnavailable → fallback reťaz (mimo-2.6-flash) obslúži request
// deterministicky. TEST ONLY — žiadna produkčná zmena (AK-2: ten istý klient,
// inak identický, len obalený testovým wrapperom). CI variant job ho nastavuje.
const m3ForceFallbackEnv = "GNOT_M3_FORCE_FALLBACK"

// m3ForceExhaustEnv — test-only env prepis: keď je nastavený
// (spolu s GNOT_M3_FORCE_FALLBACK), subForcedFallback nasadí do fallback reťaze
// REÁLNY LiteLLM klient s empty-stop transportom (m3EmptyStopRT) → fallback
// deterministicky vyčerpaný (escStopEmpty → maxEscalations=2 → walk) → reálny
// llm_fallback_exhausted WARN → caplog → AK4 stalled/llm_unavailable vetva
// overiteľná deterministicky (bez závislosti na reálnom fallback modeli).
// TEST ONLY — žiadna produkčná zmena (AK-2). CI variant job ho nastavuje.
const m3ForceExhaustEnv = "GNOT_M3_FORCE_FALLBACK_EXHAUST"

// m3ForceFallback — true keď je GNOT_M3_FORCE_FALLBACK prítomný (nezávisí od
// hodnoty, stačí prítomnosť kľúča). TEST ONLY helper (zrkadlo m3WaitWindow
// LookupEnv kultúry).
func m3ForceFallback() bool {
	_, ok := os.LookupEnv(m3ForceFallbackEnv)
	return ok
}

// m3ForceExhaust — true keď je GNOT_M3_FORCE_FALLBACK_EXHAUST prítomný (nezávisí
// od hodnoty, stačí prítomnosť kľúča). TEST ONLY helper (zrkadlo m3ForceFallback).
// subForcedFallback už predtým gate-uje m3ForceFallback(), takže dosiahnutie sem
// = OBE kľúče nastavené („spolu s GNOT_M3_FORCE_FALLBACK").
func m3ForceExhaust() bool {
	_, ok := os.LookupEnv(m3ForceExhaustEnv)
	return ok
}

// waitForInv — poll DB kým investigácia nespĺňa predikát (state+attempt) alebo
// timeout. Namiesto spánku: Run tiká po 10 ms, stačí krátke okno. Vracia
// posledný prečítaný riadok (store.Investigation, nie core — čítame priamo repo).
func waitForInv(t *testing.T, st m3Stack, invID string, timeout time.Duration, pred func(state string, attempt int) bool) store.Investigation {
	t.Helper()
	id, perr := store.ParseUUID(invID)
	if perr != nil {
		t.Fatalf("ParseUUID(%s): %v", invID, perr)
	}
	deadline := time.Now().Add(timeout)
	var last store.Investigation
	for time.Now().Before(deadline) {
		inv, gerr := st.repos.Investigations.Get(context.Background(), id)
		if gerr == nil {
			last = inv
			if pred(inv.State, int(inv.Attempt)) {
				return inv
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("stav investigácie %s sa nedostal do cieľa do %s (last state=%q attempt=%d)", invID, timeout, last.State, int(last.Attempt))
	return store.Investigation{}
}

// m3WaitForDLQ — poll DB kým sa neobjaví dead_letter položka pre danú entitu
// (E-17). writeDLQ je best-effort paralelná kópia bežiaca až po commit-e
// terminálneho stavu (D1 poradie), takže zápis je eventuálne-konzistentný:
// rovnaký poll-and-retry vzor ako waitForInv, nie jednorazový read (odstránený
// by race medzi failed-commitom a DLQ insertom).
func m3WaitForDLQ(t *testing.T, st m3Stack, entityID, entityType string, timeout time.Duration) store.DeadLetter {
	t.Helper()
	// entity_id je text stĺpec polymorfný (E-17); produkt doň píše investigation
	// UUID. pgx vracia kanonický tvar s pomlčkami, kým created.ID je hex forma
	// toho istého UUIDv7 (store.NewID) — porovnávame preto normalizovane cez
	// ParseUUID, nie reťazcovo (inak by rovnaké UUID s iným formátom neprešlo).
	want, perr := store.ParseUUID(entityID)
	if perr != nil {
		t.Fatalf("DLQ entity UUID(%s): %v", entityID, perr)
	}
	deadline := time.Now().Add(timeout)
	var last []store.DeadLetter
	for time.Now().Before(deadline) {
		dlqs, err := st.repos.DeadLetters.ListRecent(context.Background(), 100)
		if err == nil {
			last = dlqs
			for _, dl := range dlqs {
				got, gerr := store.ParseUUID(dl.EntityID)
				if gerr == nil && got == want && dl.EntityType == entityType {
					return dl
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	ids := make([]string, 0, len(last))
	for _, d := range last {
		ids = append(ids, d.EntityID)
	}
	t.Fatalf("dead_letter položka pre %s (%s) sa nenašla do %s (rows=%d, entity_ids=%v)", entityID, entityType, timeout, len(last), ids)
	return store.DeadLetter{}
}

// m3WaitForRetryScheduled — poll event store (#138 determinizácia) kým sa pre
// danú investigáciu neobjaví retry_scheduled event s RetryPayload.Attempt ==
// wantAttempt. m3Clock je mutexovaný, ale doStall zachytáva nowFunc PO persiste
// stalled riadku (Update + state_transition event); testový clock.Advance
// (waitForInv observer) padnutý do toho okna by otrávil NextRetryAt (race #138,
// fix: now-capture PRED persist v manager.go). Preto advance gate-ujeme na
// POSLEDNÝ commit doStall (retry_scheduled event pre current attempt =
// payload.NextRetryAt už ukotvený k pre-advance now), nie len na riadok: kým sa
// event s wantAttempt neobjaví, doStall tohto stallu ešte nedokončil zápis a
// advance by ho otrávil. wantAttempt = inv.Attempt+1 (payload Attempt = next).
// TEST ONLY — produkcia nedotknutá (AK-2); rovnaký poll-and-retry vzor ako
// waitForInv/m3WaitForDLQ, žiadny zdieľaný buffer (pitfall note).
func m3WaitForRetryScheduled(t *testing.T, st m3Stack, invID string, wantAttempt int, timeout time.Duration) {
	t.Helper()
	bridge := store.NewInvestigationBridge(st.pool)
	deadline := time.Now().Add(timeout)
	var lastAttempt *int
	for time.Now().Before(deadline) {
		evs, err := bridge.ListAfter(context.Background(), invID, 0)
		if err == nil {
			for i := range evs {
				if evs[i].EventType != investigate.EventTypeRetryScheduled {
					continue
				}
				rp, dErr := investigate.UnmarshalRetryPayload(evs[i].Payload)
				if dErr != nil {
					continue
				}
				a := rp.Attempt
				lastAttempt = &a
				if rp.Attempt == wantAttempt {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("retry_scheduled event attempt=%d pre %s sa nenašiel do %s (last retry attempt=%v) — #138 determinizačný gate (advance pred posledným commitom doStall)", wantAttempt, invID, timeout, lastAttempt)
}

// m3WaitForTransitionEvent — poll event store (#278 determinizácia ZÁBER C):
// čaká na durable inv.state_transition event s To==wantTo a Attempt==wantAttempt.
// Event log je AUTORITA prechodu (riadok investigation je len jeho projekcia —
// applyTransition komentár), takže tento gate je imuný voči CPU contention: aj
// keď 10 ms poll live riadku medzistav minie (job trace 49597: prvý M3POLL už
// videl failed(3) a medzistav stalled(2) sa nikdy neobjavil v poll okne), event
// ostáva v logu natrvalo. TEST ONLY — produkcia nedotknutá (AK-2); rovnaký
// poll-and-retry vzor ako m3WaitForRetryScheduled (žiadny zdieľaný buffer —
// pitfall note).
func m3WaitForTransitionEvent(t *testing.T, st m3Stack, invID string, wantTo investigate.State, wantAttempt int, timeout time.Duration) {
	t.Helper()
	bridge := store.NewInvestigationBridge(st.pool)
	deadline := time.Now().Add(timeout)
	var lastTo *investigate.State
	lastAttempt := -1
	for time.Now().Before(deadline) {
		evs, err := bridge.ListAfter(context.Background(), invID, 0)
		if err == nil {
			for i := range evs {
				if evs[i].EventType != investigate.EventTypeStateTransition {
					continue
				}
				tp, dErr := investigate.UnmarshalTransitionPayload(evs[i].Payload)
				if dErr != nil {
					continue
				}
				to := tp.To
				lastTo = &to
				lastAttempt = tp.Attempt
				if tp.To == wantTo && tp.Attempt == wantAttempt {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := "<žiadny>"
	if lastTo != nil {
		got = string(*lastTo)
	}
	t.Fatalf("state_transition event to=%s attempt=%d pre %s sa nenašiel do %s (last to=%s attempt=%d) — #278 durable gate (live medzistav pod contention mizne)", wantTo, wantAttempt, invID, timeout, got, lastAttempt)
}

// m3WaitForInvProg — ako waitForInv (10 ms poll), ALE s progress logom každých
// ~5 s (ZÁBER dôkaz #138/#131: počas llm-down čakania vidieť state/attempt
// progres v job logu; ak window timeout, dôvod je čitateľný — stuck stalled,
// attempt, stall_reason). 5 s interval → max ~9 riadkov/45 s okno (GNOT_M3_WAIT=
// 45). TEST ONLY; t.Logf volaný IBA z test gorutiny (pitfall note: žiadny
// zdieľaný buffer, manager beží v separate gorutine cez m3RunManager).
func m3WaitForInvProg(t *testing.T, st m3Stack, invID string, timeout time.Duration, pred func(state string, attempt int) bool) store.Investigation {
	t.Helper()
	id, perr := store.ParseUUID(invID)
	if perr != nil {
		t.Fatalf("ParseUUID(%s): %v", invID, perr)
	}
	deadline := time.Now().Add(timeout)
	var last store.Investigation
	const progEvery = 5 * time.Second
	lastProg := time.Now()
	for time.Now().Before(deadline) {
		inv, gerr := st.repos.Investigations.Get(context.Background(), id)
		if gerr == nil {
			last = inv
			if pred(inv.State, int(inv.Attempt)) {
				return inv
			}
		}
		if time.Since(lastProg) >= progEvery {
			t.Logf("M3POLL %s: state=%q attempt=%d stall_reason=%s (%.0fs/%s) — llm-down čakanie (#138)",
				invID[:8], last.State, int(last.Attempt), last.StallReason.String, time.Since(deadline.Add(-timeout)).Seconds(), timeout)
			lastProg = time.Now()
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("stav investigácie %s sa nedostal do cieľa do %s (last state=%q attempt=%d) — #138 llm-down", invID, timeout, last.State, int(last.Attempt))
	return store.Investigation{}
}

// --------------------------------------------------------------- falošný LLM --

// m3ScriptedLLM — falošný agentloop.LLMClient: vracia predpripravené modelové
// odpovede v poradí (deterministický skript leadovej slučky). JEDINÁ fake
// komponenta spolu s m3StubTool — offline nevyhnutná náhrada živého LiteLLM.
type m3ScriptedLLM struct {
	mu   sync.Mutex
	i    int
	resp []m3Resp
}

type m3Resp struct {
	content string
	err     error
	// fn — lazy odpoveď (#146 harness adaptácia): keď nastavená, Complete ju
	// vypočíta AŽ v čase volania (nie pri zostavení skriptu). Potrebné tam, kde
	// obsah odpovede závisí od stavu vzniknutého POČAS behu — napr. dynamické
	// evidence UUID zapísané run accumulátorom (claim-ID kontrakt #146: claimy
	// musia citovať ID z run accumulátora, nie vopred seednuté pevné UUID).
	// fn má prednosť pred content/err. Pri chybe fn vráti error → slučka viditeľne
	// zlyhá (nezamaskuje sa tichým prázdnym contentom). Volaná pod l.mu — zápis do
	// t z nej je zakázaný (test gorutina má asercie; fn nech vracia error).
	fn func() (string, error)
}

func (l *m3ScriptedLLM) Complete(_ context.Context, _ agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.i >= len(l.resp) {
		return agentloop.LLMResponse{}, fmt.Errorf("m3 scripted LLM: neočakávaný call %d (script vyčerpaný)", l.i)
	}
	r := l.resp[l.i]
	l.i++
	if r.fn != nil {
		content, ferr := r.fn()
		if ferr != nil {
			return agentloop.LLMResponse{}, ferr
		}
		return agentloop.LLMResponse{Content: content}, nil
	}
	if r.err != nil {
		return agentloop.LLMResponse{}, r.err
	}
	return agentloop.LLMResponse{Content: r.content}, nil
}

func (l *m3ScriptedLLM) CompleteWithFallback(_ context.Context, _ []string, req agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	resp, err := l.Complete(nil, req) // ctx nil: scripted, žiadny I/O
	return resp, "", err
}

// m3FailingLLM — falošný LLM, ktorý vždy zlyhá na ErrLLMUnavailable (llm-down
// negatívna vetva). chatErr → wrapLLM → ErrLLMUnavailable → DefaultStallClassi-
// fier rozozná llm_unavailable (retryable stall).
type m3FailingLLM struct{ err error }

func (l *m3FailingLLM) Complete(_ context.Context, _ agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	return agentloop.LLMResponse{}, l.err
}

func (l *m3FailingLLM) CompleteWithFallback(_ context.Context, _ []string, _ agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	return agentloop.LLMResponse{}, "", l.err
}

// m3FallbackServingLLM — test-only REÁLNY-klient-stojaci fake pre dekorátorový
// unit test: CompleteWithFallback obslúži POSLEDNÝ člen reťaze (fallback) a
// vráti pevný content + usedModel = fallback. Primár nevolá (dekorátor ho už
// vyhodil). Bez I/O (ctx nil, ako m3ScriptedLLM).
type m3FallbackServingLLM struct{ content string }

func (l *m3FallbackServingLLM) Complete(_ context.Context, _ agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	return agentloop.LLMResponse{Content: l.content}, nil
}

func (l *m3FallbackServingLLM) CompleteWithFallback(_ context.Context, models []string, req agentloop.LLMRequest, onSwitch func(string, string, string)) (agentloop.LLMResponse, string, error) {
	// Reálny klient volá onSwitch IBA pri prepíne z padnutého člena na ďalší;
	// posledný/ediný člen reťaz už prepín NEmá → onSwitch sa NEvolá (zrkadlo
	// LiteLLMClient.CompleteWithFallback member-loop: recordFallback len medzi
	// členmi, nie pre prvý/posledný samostatne).
	_ = onSwitch
	return agentloop.LLMResponse{Content: l.content}, models[len(models)-1], nil
}

// m3EmptyStopRT — test-only http.RoundTripper: pre každú požiadavku
// (POST /v1/chat/completions) vráti HTTP 200 s OpenAI-kompatibilnou odpoveďou
// content="" + finish_reason="stop". REÁLNY LiteLLMClient to klasifikuje ako
// escStopEmpty (llm_fallback.go:524-530) → po maxEscalations=2 eskaláciách
// vyčerpaný budget → walk (llm_fallback.go:478-481) → c.log.Warn
// ("llm_fallback_exhausted") + ErrLLMUnavailable. Deterministicky tak cvičí
// vyčerpanie fallback reťaze pri REÁLNOM walk kóde (AK-2: len transport, žiadna
// produkčná logika). content="" + finish_reason="stop" = jediná zdravá cesta
// ako donútiť LiteLLMClient Complete vrátiť escStopEmpty bez HTTP swapu. TEST
// ONLY; žiadny reálny network (RoundTripper neprepúšťa — odpoveď syntetická).
type m3EmptyStopRT struct{}

func (m3EmptyStopRT) RoundTrip(req *http.Request) (*http.Response, error) {
	// OpenAI/LiteLLM shape: choices[0].message.content="" + finish_reason="stop",
	// usage nulový (tokeny nepodstatné — reťazrovnako vyčerpá po eskaláciách).
	body := `{"id":"cmpl-exhaust","object":"chat.completion","created":0,` +
		`"model":"stale","choices":[{"index":0,"message":{"role":"assistant",` +
		`"content":"","refusal":null},"logprobs":null,"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// m3ForceFallbackClient — test-only dekorátor nad agentloop.LLMClient (issue
// #109 F2b, GNOT_M3_FORCE_FALLBACK): CompleteWithFallback pre reťaz
// [primary, fallback...] vynúti pád primáru (bez HTTP, deterministicky) +
// emitne prirodzený llm_fallback WARN (from=primary→to=fallback) + onSwitch,
// potom REÁLNY klient obslúži request na fallback reťazi. Jednočlenná reťaz
// (verify dedí search) sa obslúži priamo — nie je čo forcovať. Produkcia
// nedotknutá (AK-2: len testový wrapper nad inak identickým klientom).
type m3ForceFallbackClient struct {
	real agentloop.LLMClient
	log  investigate.Logger
	// exhaust — test-only (GNOT_M3_FORCE_FALLBACK_EXHAUST): keď set
	// fallback reťaz NEobslúži bežný real klient ale tento REÁLNY LiteLLM klient
	// s empty-stop transportom → deterministické vyčerpanie (escStopEmpty →
	// maxEscalations=2 → walk → llm_fallback_exhausted WARN do log→caplog +
	// ErrLLMUnavailable). Inak zostáva nil a fallback obslúži d.real (deepseek-
	// v4-flash, terminál závisí na reálnom modeli). TEST ONLY (AK-2).
	exhaust agentloop.LLMClient
}

func (d *m3ForceFallbackClient) Complete(_ context.Context, _ agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	// Single-Complete caller (zriedkavý): primár forced-fail, žiadny fallback.
	return agentloop.LLMResponse{}, agentloop.ErrLLMUnavailable
}

func (d *m3ForceFallbackClient) CompleteWithFallback(ctx context.Context, models []string, req agentloop.LLMRequest, onSwitch func(string, string, string)) (agentloop.LLMResponse, string, error) {
	// exhaust server (knob): fallback reťaz obslúži REÁLNY klient s
	// empty-stop transportom → deterministické vyčerpanie (llm_fallback_exhausted
	// + ErrLLMUnavailable). Inak bežný real fallback reťaz.
	served := d.real
	if d.exhaust != nil {
		served = d.exhaust
	}
	if len(models) >= 2 {
		primary := strings.TrimSpace(models[0])
		next := strings.TrimSpace(models[1])
		// Prirodzený llm_fallback WARN (from→to) + onSwitch — ten istý signál ako
		// reálny prepín pri garbage/timeout primári (AK4 separácia signálov).
		d.log.Warn("llm_fallback", map[string]any{
			"from": primary, "to": next,
			"reason": "forced primary failure (GNOT_M3_FORCE_FALLBACK)",
		})
		if onSwitch != nil {
			onSwitch(primary, next, "forced primary failure")
		}
		// Fallback reťaz obslúži served (real, alebo exhaust keď je knob aktívny).
		return served.CompleteWithFallback(ctx, models[1:], req, onSwitch)
	}
	// Jednočlenná reťaz: obslúži ju served priamo (fallback model).
	return served.CompleteWithFallback(ctx, models, req, onSwitch)
}

// m3CaptureLogger — investigate.Logger seam pre unit testy: zachytí Warn(msg)
// mená, aby test overil llm_fallback WARN rodinu (AK4 separácia signálov).
// Issue #335 S3: navyše INFO mená (closure_repair_hint) — hasInfo() drží
// ODDELENÚ sadu, has() ostáva WARN-only (žiadna zmena existujúcich asercií).
type m3CaptureLogger struct {
	mu    sync.Mutex
	warn  []string
	infos []string
}

func (l *m3CaptureLogger) Info(msg string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.infos = append(l.infos, msg)
}

func (l *m3CaptureLogger) Error(string, map[string]any) {}
func (l *m3CaptureLogger) Warn(msg string, _ map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warn = append(l.warn, msg)
}

func (l *m3CaptureLogger) has(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.warn {
		if m == sub {
			return true
		}
	}
	return false
}

// hasInfo — INFO-sada (S3): closure_repair_hint je INFO event
// closing checklistu, WARN-sada ho zámerne neobsahuje.
func (l *m3CaptureLogger) hasInfo(sub string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.infos {
		if m == sub {
			return true
		}
	}
	return false
}

// m3TeeLogger — investigate.Logger, ktorý WARN/INFO/ERROR zároveň zachytí (pre
// in-test asercie AK4) AJ prepíše na *slog.Logger (job log dôkaz, AK#78-7).
type m3TeeLogger struct {
	cap  *m3CaptureLogger
	slog *slog.Logger
}

func attrsToArgs(attrs map[string]any) []any {
	args := make([]any, 0, len(attrs))
	for k, v := range attrs {
		args = append(args, slog.Any(k, v))
	}
	return args
}

func (l *m3TeeLogger) Info(msg string, attrs map[string]any) {
	l.cap.Info(msg, attrs)
	l.slog.Info(msg, attrsToArgs(attrs)...)
}
func (l *m3TeeLogger) Warn(msg string, attrs map[string]any) {
	l.cap.Warn(msg, attrs)
	l.slog.Warn(msg, attrsToArgs(attrs)...)
}
func (l *m3TeeLogger) Error(msg string, attrs map[string]any) {
	l.cap.Error(msg, attrs)
	l.slog.Error(msg, attrsToArgs(attrs)...)
}

// TestM3ForceFallbackClient_ForcesPrimaryFail — deterministický unit test
// dekorátora (F2b #109, bez LLM/DB): primár [glm-5.3, mimo-2.6-flash] je
// vynútene vyhodený (bez HTTP), fallback reťaz request obslúži, llm_fallback
// WARN + onSwitch(from=glm-5.3→to=mimo-2.6-flash) sa emitnú prirodzene
// (AK4 separácia signálov). usedModel = fallback člen.
func TestM3ForceFallbackClient_ForcesPrimaryFail(t *testing.T) {
	real := &m3FallbackServingLLM{content: "fallback-content"}
	log := &m3CaptureLogger{}
	d := &m3ForceFallbackClient{real: real, log: log}

	var from, to, reason string
	resp, used, err := d.CompleteWithFallback(
		context.Background(),
		[]string{"glm-5.3", "mimo-2.6-flash"},
		agentloop.LLMRequest{},
		func(f, tt, r string) { from, to, reason = f, tt, r },
	)
	if err != nil {
		t.Fatalf("CompleteWithFallback forced-fallback: err=%v, čakám nil (fallback obslúžil)", err)
	}
	if used != "mimo-2.6-flash" {
		t.Fatalf("usedModel=%q, čakám mimo-2.6-flash (fallback člen obslúžil request)", used)
	}
	if resp.Content != "fallback-content" {
		t.Fatalf("resp.Content=%q, čakám fallback-content (fallback reťaz servírovala)", resp.Content)
	}
	if from != "glm-5.3" || to != "mimo-2.6-flash" {
		t.Fatalf("onSwitch(from=%q,to=%q), čakám glm-5.3→mimo-2.6-flash (primár→fallback prepín)", from, to)
	}
	if reason != "forced primary failure" {
		t.Fatalf("onSwitch reason=%q, čakám forced primary failure", reason)
	}
	if !log.has("llm_fallback") {
		t.Fatalf("llm_fallback WARN sa neemitol (AK4: fallback signál musí byť vidno v logu)")
	}
}

// TestM3ForceFallbackClient_SingleChainServedDirectly — jednočlenná reťaz
// (verify dedí search = [mimo-2.6-flash]): dekorátor nemá čo forcovať,
// obslúži ju REÁLNY klient priamo, žiadny llm_fallback WARN (nie je prepín).
func TestM3ForceFallbackClient_SingleChainServedDirectly(t *testing.T) {
	real := &m3FallbackServingLLM{content: "verify-content"}
	log := &m3CaptureLogger{}
	d := &m3ForceFallbackClient{real: real, log: log}

	resp, used, err := d.CompleteWithFallback(
		context.Background(),
		[]string{"mimo-2.6-flash"},
		agentloop.LLMRequest{},
		func(string, string, string) { t.Fatal("onSwitch sa nemá pustiť pre jednočlennú reťaz") },
	)
	if err != nil {
		t.Fatalf("single-chain: err=%v, čakám nil", err)
	}
	if used != "mimo-2.6-flash" {
		t.Fatalf("usedModel=%q, čakám mimo-2.6-flash", used)
	}
	if resp.Content != "verify-content" {
		t.Fatalf("resp.Content=%q, čakám verify-content", resp.Content)
	}
	if log.has("llm_fallback") {
		t.Fatalf("jednočlenná reťaz nemá llm_fallback WARN (žiadny primár→fallback prepín)")
	}
}

// -------------------------------------------------------------- falošný tool --

// m3StubTool — falošný agentloop.ToolRunner: vráti pevný textový výsledok
// (leadova slučka ho uloží ako reálnu evidenciu cez EvidenceRecorder adaptér).
type m3StubTool struct{ result string }

func (t m3StubTool) Run(_ context.Context, _ string, _ map[string]any) (string, error) {
	return t.result, nil
}

// ------------------------------------------------------------------- executor --

// m3Executor — investigate.Executor, ktorý zloží REÁLNY agentloop.AgentLoop nad
// reálne store adaptéry (EvidenceRecorder/ReportSink), ale s injektovaným
// falošným LLM + falošným ToolRunner (offline seam, rovnaký vzor ako
// investigationExecutor.Run, len LLM/tools sú fake). ReportSink (Save) beží
// skutočný → citation gate sa vykoná nad reálnou evidenciou.
type m3Executor struct {
	repos       store.Repos
	llm         agentloop.LLMClient
	tools       agentloop.ToolRunner
	log         investigate.Logger
	now         func() time.Time
	verifyChain modelconfig.Chain // prázdna → quorum verifier skip (behavior)
}

func (e *m3Executor) Run(ctx context.Context, in investigate.ExecutionInput) investigate.ExecutionOutcome {
	cfg := agentloop.Config{
		LLMClient:        e.llm,
		ToolRunner:       e.tools,
		EvidenceRecorder: newEvidenceRecorder(e.repos.Evidence, e.repos.EvidenceStatus, in.InvestigationID, e.log),
		EvidenceFetcher:  newEvidenceFetcher(e.repos.Evidence),
		ReportSink:       newReportSink(e.repos.Reports, e.repos.Evidence, e.repos.Hypotheses, nil, e.log),
		Logger:           e.log,
		Now:              e.now,
	}
	if len(e.verifyChain) > 0 {
		cfg.ModelChains = map[modelconfig.Role]modelconfig.Chain{modelconfig.RoleVerify: e.verifyChain}
	}
	return agentloop.NewAgentLoop(cfg).Run(ctx, in)
}

var _ investigate.Executor = (*m3Executor)(nil)

// --------------------------------------------------------------- test hodiny --

// m3Clock — deterministické now() pre stavový stroj (retry backoff bez spánku).
// Štart = reálny "teraz" (nie pevný historický čas): agentloop.Run odvodzuje
// tool-call wall deadline ako context.WithDeadline(ctx, start+WallClock) proti
// SKUTOČNÉMU času, takže pevný minulý štart by dal už-expirovaný toolCtx
// (report_save_failed: context deadline exceeded). Stavový stroj (retry backoff)
// je voči tomuto štartu konzistentný — determinizmus zostáva cez pevné Advance
// kroky, nie cez absolútny čas.
type m3Clock struct {
	mu sync.Mutex
	t  time.Time
}

func newM3Clock() *m3Clock { return &m3Clock{t: time.Now().UTC()} }

func (c *m3Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *m3Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// ------------------------------------------------------------------ pomôcky --

// m3SeedCluster — investigácia má FK na problem_cluster (investigation_cluster_
// fkey), takže pred Triggerom seedneme klastrový riadok s per-subtest UUID
// (derivované z mena subtestu, nie shared fixný literal).
func m3SeedCluster(t *testing.T, repos store.Repos, clusterID string) {
	t.Helper()
	id, err := store.ParseUUID(clusterID)
	if err != nil {
		t.Fatalf("pevné cluster UUID: %v", err)
	}
	now := time.Now().UTC()
	// Idempotentné: cluster je shared FK rodič naprieč všetkými subtestmi
	// (ten istý DSN), takže druhý subtest by inak spadol na duplicate pkey.
	if _, gerr := repos.Clusters.Get(context.Background(), id); gerr == nil {
		return
	}
	if err := repos.Clusters.Create(context.Background(), store.ProblemCluster{
		ID:        id,
		Category:  "m3-exit-check",
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed cluster: %v", err)
	}
}

// m3SeedEvidence — deterministická evidencia s PEVNÝM UUID viazaná na
// investigáciu (claim ju cituje). Existencia garantuje citation existence PASS.
func m3SeedEvidence(t *testing.T, repos store.Repos, invID string, raw string) {
	t.Helper()
	m3SeedEvidenceRow(t, repos, invID, m3EvidenceID, "m3_synthetic_probe", "db_pool", time.Now().UTC(), raw)
}

// m3SeedEvidenceRow — parametrizovaný zápis E-05 riadku (golden seed)
// rovnaká write cesta ako m3SeedEvidence (idempotentné Get-before-Create,
// strconv.Quote pre jsonb, ResultHash "m3-test-seed"), ale s explicitným
// id/tool/query/ts. Deterministický Ts (nie time.Now()) — golden riadky musia
// byť reprodukovateľné; volajúci ho dodáva.
func m3SeedEvidenceRow(t *testing.T, repos store.Repos, invID, evID, tool, query string, ts time.Time, raw string) {
	t.Helper()
	id, err := store.ParseUUID(evID)
	if err != nil {
		t.Fatalf("pevné evidence UUID: %v", err)
	}
	inv, err := store.ParseUUID(invID)
	if err != nil {
		t.Fatalf("investigation UUID: %v", err)
	}
	// Idempotentné: evidencia má PEVNÉ UUID (claim ju cituje) = shared pkey naprieč
	// subtestmi (ten istý DSN), takže druhý subtest by inak spadol na duplicate
	// pkey. Citation gate overuje existenciu GLOBÁLNE (Get by ID, nie per-
	// investigácia), takže stačí seednúť raz; investigácia-väzba je irelevantná.
	if _, gerr := repos.Evidence.Get(context.Background(), id); gerr == nil {
		return
	}
	// raw_result je JSONB stĺpec: surový text (nie JSON) by padol na
	// "invalid input syntax for type json". strconv.Quote normalizuje reťazec
	// na korektný JSON string literal (dvojité úvodzovky, úniky) — green ratio
	// 1.0, nie strata bodov za formátovanie.
	if err := repos.Evidence.Create(context.Background(), store.Evidence{
		ID:              id,
		InvestigationID: inv,
		Tool:            tool,
		Query:           query,
		Ts:              ts,
		RawResult:       []byte(strconv.Quote(raw)),
		ResultHash:      "m3-test-seed",
	}); err != nil {
		t.Fatalf("seed evidence: %v", err)
	}
}

// m3FinalReportJSON — finálny report ako JSON reťazec pre leadov skript
// (action=final_report). root_cause status + jeden claim citujúci evidenceID.
// evidenceID je PARAMETER (#146 harness adaptácia): claimy musia citovať ID
// z run accumulátora (claim-ID kontrakt #146), takže citation-gate/quorum-green
// dodajú run-zapísané UUID (nie vopred seednuté pevné m3EvidenceID).
// quoted (requirement): quoted_evidence snippety claimu — PASS cesta
// musí niesť aspoň jeden doslovný 3-8 tokenový fragment citovanej evidencie;
// syntetický claim posiela nil (gate ho odmietne ako neoveriteľný).
func m3FinalReportJSON(status, claimText, evidenceID string, quoted []string) string {
	parts := make([]string, 0, len(quoted))
	for _, q := range quoted {
		parts = append(parts, strconv.Quote(q))
	}
	claim := fmt.Sprintf(`{"text":%q,"evidence_ids":[%q],"quoted_evidence":[%s]}`, claimText, evidenceID, strings.Join(parts, ","))
	report := fmt.Sprintf(`{"status":%q,"statement":"database connection pool exhausted","confidence":0.9}`, status)
	return `{"action":"final_report","final_report":{"root_cause":` + report +
		`,"claims":[` + claim + `]}}`
}

// m3ReportDoc — parsee report.json z store.Report.JSON pre asercie.
type m3ReportDoc struct {
	RootCause struct {
		Status string `json:"status"`
	} `json:"root_cause"`
	Claims []struct {
		Text        string   `json:"text"`
		EvidenceIDs []string `json:"evidence_ids"`
	} `json:"claims"`
	Hypotheses []struct {
		Text              string `json:"text"`
		Status            string `json:"status"`
		EliminationReason string `json:"elimination_reason"`
	} `json:"hypotheses"`
	// RejectedClaims — review finding #209 D3: claimy zamietnuté citation gate žijú
	// MIMO hypotheses[] (status REJECTED_CLAIM, elimination_reason = Detail).
	RejectedClaims []struct {
		Text              string `json:"text"`
		Status            string `json:"status"`
		EliminationReason string `json:"elimination_reason"`
	} `json:"rejected_claims"`
	VerifierVerdict string `json:"verifier_verdict"`
	Degraded        bool   `json:"degraded"`
	// VerdictReason (S2): zrkadlo FinalReport.VerdictReason —
	// human-readable dôvod downgrade ciest citation gate. Staré reporty bez
	// kľúča sa parsovaním dajú na "" (omitempty je pri unmarshal inertné).
	VerdictReason string `json:"verdict_reason,omitempty"`
	// Tool-discovery counters (K5): refetch_attempts + unknown_tool_
	// attempts z FinalReport (report.json). Nulové keď report counters nenesie
	// (behavior-preserving pre staré reporty bez merania).
	RefetchAttempts     int `json:"refetch_attempts"`
	UnknownToolAttempts int `json:"unknown_tool_attempts"`
	// BudgetUsed — E-04 rozpočt zaevidovaný v reporte (§2.4). JSON kľúče
	// zodpovedajú investigate.BudgetUsed BEZ json tagov (default field names).
	BudgetUsed struct {
		ToolCalls  int `json:"ToolCalls"`
		Tokens     int `json:"Tokens"`
		WallClockS int `json:"WallClockS"`
	} `json:"budget_used"`
	// BudgetCalls (requirement, #103): tool-cally použité z call rozpočtu (used) voči
	// limite behu (max). used = budget_used.ToolCalls (AgentLoop counting),
	// max = ToolCallTotal limit behu (50 default; GNOT_BUDGET_CALLS override).
	// Nulové keď report polia nenesie (behavior-preserving pre staré reporty).
	BudgetCallsUsed int `json:"budget_calls_used"`
	BudgetCallsMax  int `json:"budget_calls_max"`
}

func m3GetReport(t *testing.T, repos store.Repos, invID string) store.Report {
	t.Helper()
	id, err := store.ParseUUID(invID)
	if err != nil {
		t.Fatalf("report investigation id: %v", err)
	}
	rep, err := repos.Reports.GetByInvestigation(context.Background(), id)
	if err != nil {
		t.Fatalf("report GetByInvestigation: %v", err)
	}
	return rep
}

func m3ParseReport(t *testing.T, rep store.Report) m3ReportDoc {
	t.Helper()
	var doc m3ReportDoc
	if err := json.Unmarshal(rep.JSON, &doc); err != nil {
		t.Fatalf("report.json nie je JSON (%v): %.400s", err, rep.JSON)
	}
	return doc
}

func m3FindRejectedClaim(doc m3ReportDoc, wantText string) (string, bool) {
	for _, h := range doc.RejectedClaims {
		if h.Text == wantText {
			return h.EliminationReason, true
		}
	}
	return "", false
}

// m3RuntimeEvidenceReportFn — lazy finálny-report odpoveď pre m3ScriptedLLM:
// vyhľadá RUN-zapísaný evidence riadok investigácie (ten, ktorý počas behu
// zapísal EvidenceRecorder cez tool_call → run accumulátor) a citovaný claim
// postaví s JEHO ID. Rieši #146 claim-ID kontrakt: claimy musia byť ⊆ run
// accumulator, inak ich loop demuje in-loop (phantom_evidence_ids) skôr než
// citation gate uvidí claimy. Pevné seednuté m3EvidenceID je z množiny VYLÚČENÉ
// (je to práve ten row, ktorý kontrakt demuje) — discriminator: ID != m3EvidenceID
// (priamočiary: vylučujeme presne ten pevný row, robustný voči zmene seed
// ResultHash); ResultHash != "m3-test-seed" by bol ekvivalentný (run row nesie
// "sha256:<hex>" z HashEvidence), ID je však kanonický a nezávisí od seed hashu.
// quoted (requirement) sa prepáža do claim JSONu — PASS claimy nesú
// doslovný snippet, syntetické claimy nil.
// Beží na slučkovej gorutine → NESMIE volať t.Fatalf (test gorutina vlastní
// asercie); pri chybe vracia error → Complete ho vráti → slučka viditeľne zlyhá.
func m3RuntimeEvidenceReportFn(st m3Stack, invID, status, claimText string, quoted []string) func() (string, error) {
	return func() (string, error) {
		evs, err := st.repos.Evidence.ListByInvestigation(context.Background(), mustInvUUIDNoT(invID))
		if err != nil {
			return "", fmt.Errorf("m3RuntimeEvidenceReportFn: ListByInvestigation(%s): %w", invID, err)
		}
		for _, ev := range evs {
			if ev.ID.Valid && ev.ID.String() != m3EvidenceID {
				return m3FinalReportJSON(status, claimText, ev.ID.String(), quoted), nil
			}
		}
		return "", fmt.Errorf("m3RuntimeEvidenceReportFn: žiadny run-zapísaný evidence riadok (len seed %s) v %s", m3EvidenceID, invID)
	}
}

// mustInvUUIDNoT — varianta mustInvUUID bez *testing.T (volateľná zo slučkovej
// gorutiny vo m3Resp.fn, kde sa t.Fatalf nesmie použiť). ParseUUID zlyhanie =
// programming error harnessu → panika je akceptovateľná (UUID je literal v teste).
func mustInvUUIDNoT(id string) pgtype.UUID {
	u, err := store.ParseUUID(id)
	if err != nil {
		panic(fmt.Sprintf("mustInvUUIDNoT(%s): %v", id, err))
	}
	return u
}

// ------------------------------------------------------------- ZÁBER A -------

// subCitationGate — F-403: syntetický claim (bez quoted_evidence —
// neoveriteľný claim, requirement) je
// zachytený citation gate → ROOT CAUSE PROVEN→UNRESOLVED + claim→HYPOTHESIS.
// Dráha: new→queued→investigating→(plan,tool_call,finding,final_report)→
// verifying→reported→closed; Save spustí Gate pred renderom.
//
// #146 harness adaptácia (kontrakt-neutrálna): claim cituje ID zapísané RUN
// accumulátorom (claim-ID kontrakt #146 — claims ⊆ run accumulator; pevné
// seednuté UUID by loop demoval in-loop ako phantom_evidence_ids ešte PRED
// citation gate, ktorý by early-returnol na claims==[] a excerpt-mismatch
// downgrade by sa nikdy nespustil). Seednutý m3EvidenceID riadok OSTÁVA: slúži
// len na store-existenciu (citation gate overuje existenciu GLOBÁLNE) a na
// asertiu „evidence ≥ 2" (seed + lead tool_call). Verdikt rozhodne excerpt
// run-accumulated evidencie (rovnaký m3EvidenceGrounded text ako predtým).
func (e *m3Env) subCitationGate(t *testing.T) {
	st := e.m3Assemble(t)
	e.stack = st
	clock := newM3Clock()

	created := e.trigger(t, st, clock)
	m3SeedEvidence(t, st.repos, created.ID, m3EvidenceGrounded)

	// lead skript: plan → tool_call (reálna evidencia) → finding → finálny
	// report so syntetickým claimom (excerpt nepodobný run-accumulated evidencii).
	llm := &m3ScriptedLLM{resp: []m3Resp{
		{content: `{"action":"plan"}`},
		{content: `{"action":"tool_call","tool":"m3_synthetic_probe","args":{"query":"db_pool"}}`},
		{content: `{"action":"finding","finding":"db connection pool exhausted"}`},
		{fn: m3RuntimeEvidenceReportFn(st, created.ID, "PROVEN", m3ClaimSynthetic, nil)},
	}}
	exec := e.newExecutor(llm, m3StubTool{result: m3EvidenceGrounded}, clock.Now, nil)
	mgr := e.m3Manager(clock, exec, 10*time.Millisecond)
	cancel, done := e.m3RunManager(t, mgr)
	defer func() { cancel(); <-done }()

	final := waitForInv(t, st, created.ID, m3WaitWindow(), func(state string, _ int) bool {
		return state == string(investigate.StateClosed)
	})
	rep := m3GetReport(t, st.repos, created.ID)
	doc := m3ParseReport(t, rep)

	// AK #78-3: syntetický claim zachytený → downgrade.
	if doc.RootCause.Status != agentloop.StatusUnresolved {
		t.Errorf("root_cause_status = %q, očakávame UNRESOLVED (syntetický claim → downgrade)", doc.RootCause.Status)
	}
	if len(doc.Claims) != 0 {
		t.Errorf("claims[] = %d, očakávame 0 (FAIL claim odstránený z claims[])", len(doc.Claims))
	}
	reason, ok := m3FindRejectedClaim(doc, m3ClaimSynthetic)
	if !ok {
		t.Errorf("syntetický claim sa nenašiel v rejected_claims[] po downgrade: %+v", doc.RejectedClaims)
	} else if !strings.Contains(reason, "below threshold") {
		t.Errorf("elimination_reason = %q, očakávame ~ excerpt mismatch (prázdne quoted_evidence → below threshold; citation gate Detail)", reason)
	}
	// review finding #209 D3: rejected claim NESMIE byť v hypotheses[] (mimo survivors).
	for _, h := range doc.Hypotheses {
		if h.Text == m3ClaimSynthetic {
			t.Errorf("syntetický claim je v hypotheses[] po downgrade (patrí do rejected_claims[]): %+v", h)
		}
	}

	// Evidence reálne uložená (seed + lead tool_call).
	evs, _ := st.repos.Evidence.ListByInvestigation(context.Background(), mustInvUUID(t, created.ID))
	if len(evs) < 2 {
		t.Errorf("evidence riadkov = %d, očakávame ≥ 2 (seed + lead tool_call)", len(evs))
	}

	t.Logf("ZÁBER A citation-gate: closed (attempt %d), root_cause=%s, claims=%d, syntetický claim→hypothesis (reason=%q), evidence=%d",
		final.Attempt, doc.RootCause.Status, len(doc.Claims), reason, len(evs))
}

// ------------------------------------------------------------- ZÁBER B -------

// subQuorumGreen — F-404: grounded claim (quoted_evidence snippet doslovný
// fragment bázy → PASS)
// + nakonfigurovaná verify reťaz → 2-model quorum verifier schváli → PROVEN
// zachovaný, degraded == false.
//
// #146 harness adaptácia (kontrakt-neutrálna): claim cituje RUN-accumulated ID
// (rovnaký dôvod ako subCitationGate — pevné seednuté UUID by bolo in-loop
// demované a subtest by prechádzal VAKUÓZNE). ZÁBER B je navyše posilnený o
// asertiu len(doc.Claims)==1: grounded claim musí prežiť claim-ID kontrakt AJ
// quorum a zostať v reporte — pokrýva presne regresnú triedu, keď grounded claim
// ticho zmizol (claims=0) a subtest to nezachytil.
func (e *m3Env) subQuorumGreen(t *testing.T) {
	st := e.m3Assemble(t)
	e.stack = st
	clock := newM3Clock()

	created := e.trigger(t, st, clock)
	m3SeedEvidence(t, st.repos, created.ID, m3EvidenceGrounded)

	// lead skript: plan → tool_call → finding → finálny report s grounded
	// claimom → quorum verifier (verify reťaz) schváli.
	llm := &m3ScriptedLLM{resp: []m3Resp{
		{content: `{"action":"plan"}`},
		{content: `{"action":"tool_call","tool":"m3_synthetic_probe","args":{"query":"db_pool"}}`},
		{content: `{"action":"finding","finding":"db connection pool exhausted"}`},
		{fn: m3RuntimeEvidenceReportFn(st, created.ID, "PROVEN", m3ClaimGrounded, []string{m3QuoteGrounded})},
		{content: `{"verdict":"approved","reason":"evidence supports the conclusion"}`}, // verifier
	}}
	// verify reťaz neprázdna → runQuorumVerifier spustí verifier call (F-404).
	exec := e.newExecutor(llm, m3StubTool{result: m3EvidenceGrounded}, clock.Now, modelconfig.Chain{"verify-model"})
	mgr := e.m3Manager(clock, exec, 10*time.Millisecond)
	cancel, done := e.m3RunManager(t, mgr)
	defer func() { cancel(); <-done }()

	waitForInv(t, st, created.ID, m3WaitWindow(), func(state string, _ int) bool {
		return state == string(investigate.StateClosed)
	})
	rep := m3GetReport(t, st.repos, created.ID)
	doc := m3ParseReport(t, rep)

	// AK #78-4: quorum full in green — PROVEN zachovaný, nie degraded.
	if doc.RootCause.Status != agentloop.StatusProven {
		t.Errorf("root_cause_status = %q, očakávame PROVEN (grounded claim + quorum approved)", doc.RootCause.Status)
	}
	if doc.Degraded {
		t.Errorf("quorum_degraded = true, očakávame false (quorum full in green)")
	}
	if doc.VerifierVerdict != "approved" {
		t.Errorf("verifier_verdict = %q, očakávame approved (quorum verifier schválil)", doc.VerifierVerdict)
	}
	// #146 posilnenie: grounded claim musí prežiť claim-ID kontrakt AJ quorum
	// (run-accumulated ID je v known sete → neodstrihnutý). claims==0 by znamenal
	// tichý phantom downgrade = presne regresná trieda tohto defektu.
	if len(doc.Claims) != 1 {
		t.Errorf("claims[] = %d, očakávame 1 (grounded claim prežil claim-ID kontrakt aj quorum)", len(doc.Claims))
	}

	t.Logf("ZÁBER B quorum-green: closed, root_cause=%s, degraded=%v, verdict=%s, claims=%d",
		doc.RootCause.Status, doc.Degraded, doc.VerifierVerdict, len(doc.Claims))
}

// ------------------------------------------------------------- ZÁBER C -------

// subLLMDown — negatívna vetva: LLM nedostupný → typed ErrLLMUnavailable →
// DefaultStallClassifier rozozná llm_unavailable → STALL (nie crash/silent),
// po maxAutoRetries=2 vyčerpaní → terminálne failed + dead_letter (DLQ).
func (e *m3Env) subLLMDown(t *testing.T) {
	st := e.m3Assemble(t)
	e.stack = st
	clock := newM3Clock()

	created := e.trigger(t, st, clock)

	// LLM vždy zlyhá (ErrLLMUnavailable); tool ani seed netreba.
	llm := &m3FailingLLM{err: agentloop.ErrLLMUnavailable}
	exec := e.newExecutor(llm, m3StubTool{result: "unused"}, clock.Now, nil)
	// llm-down nesie stderr Warn+ logger (#131/#138 forensics): requeue_failed/
	// process_failed/claim_failed padnú do job logu, nie do discard. citation-
	// gate/quorum-green ostávajú discard (deterministické, žiadna diagnostika).
	mgr := e.m3Manager(clock, exec, 10*time.Millisecond, invLogger{log: newM3StderrSlogger()})
	cancel, done := e.m3RunManager(t, mgr)
	defer func() { cancel(); <-done }()

	// tick A: claim→investigating→stalled (attempt 1, retry_scheduled, 5 min backoff).
	// Progress log (#138/#131): počas čakania vidieť state/attempt v job logu.
	m3WaitForInvProg(t, st, created.ID, m3WaitWindow(), func(state string, attempt int) bool {
		return state == string(investigate.StateStalled) && attempt == 1
	})

	// tick B: due (5 min backoff) → requeue (attempt 2) → claim → stalled.
	// Gate advance na retry_scheduled event (Attempt==2 = payload pre ďalší
	// pokus): kým doStall tohto stallu neukončí posledný commit (event), advance
	// by spadol do now-capture okna a otrávil NextRetryAt (race #138).
	m3WaitForRetryScheduled(t, st, created.ID, 2, m3WaitWindow())
	clock.Advance(time.Hour)
	// #278 M1: dôkaz stalled(2) sa číta z DURABLE event logu, nie z live riadku.
	// Predtým tu bol 10 ms poll live stavu — pod CPU contention manager stihol
	// prejsť stalled(2) skôr, než ho poller uvidel, a test padol na timeoute,
	// hoci prechod prebehol (trace 49597: prvý M3POLL už videl failed(3)).
	// Event log je autorita prechodu, takže semantika ostáva nezmenená: pokus 2
	// skončil stalled(2) a až potom test posúva clock ďalej (gate na
	// retry_scheduled(3) nižšie to ešte potvrdzuje).
	m3WaitForTransitionEvent(t, st, created.ID, investigate.StateStalled, 2, m3WaitWindow())

	// tick C: due → requeue (attempt 3) → claim → stalled(3) → [ďalší tick]
	// exhaust (attempt 3 > maxAutoRetries=2) → terminálne failed. stalled(3)
	// NIE je stabilný stav: stalledReadiness exhaustne hneď (attempt > max, bez
	// čakania na NextRetryAt), takže by medzi ním a failed bol race. Čakáme preto
	// priamo na stabilný terminálny failed(attempt 3) — attempt==3 stále dokladá
	// 3 pokusy (1 initial + 2 auto-retry).
	// Gate advance na retry_scheduled event (Attempt==3): rovnaký dôvod ako
	// tick B — posledný commit doStall (event) pred advance, inak otrávenie
	// NextRetryAt (race #138).
	m3WaitForRetryScheduled(t, st, created.ID, 3, m3WaitWindow())
	clock.Advance(time.Hour)
	fin := m3WaitForInvProg(t, st, created.ID, m3WaitWindow(), func(state string, attempt int) bool {
		return state == string(investigate.StateFailed) && attempt == 3
	})
	if !fin.FinishedAt.Valid {
		t.Errorf("failed investigácia nemá FinishedAt (terminálny prechod)")
	}

	// DLQ zápis (E-17): dead_letter položka viazaná na investigáciu. writeDLQ je
	// best-effort PARALELNÁ kópia (D1) bežiaca AŽ PO terminálnom failed prechode
	// (poradie: applyTransition(failed) commit → writeDLQ insert), takže hneď
	// ListRecent by mohol stratiť race (dva nezávislé DB commity). Pollujeme preto
	// rovnako ako waitForInv (eventuálne-konzistentný zápis, nie state move).
	dl := m3WaitForDLQ(t, st, created.ID, "investigation", m3WaitWindow())
	if dl.Reason != string(investigate.StallReasonLLMUnavailable) {
		t.Errorf("dead_letter reason = %q, očakávame llm_unavailable (E-17 DLQ po exhaustion)", dl.Reason)
	}

	t.Logf("ZÁBER C llm-down: new→stalled×3→failed (attempt 3), DLQ reason=%q (žiadny crash, nie tichý úspech)", dl.Reason)
}

// newM3StderrSlogger — slog.Logger do stderr pre m3-exit-check manager logger
// (ZÁBER dôkaz do job logu). Úroveň Warn+: info hlášky bežného behu by
// zablížili job log (progres číta m3POLL). DESIGN NOTE (#131/#138 forensics):
// llm-down subtest ju teraz NASADZUJE ako Logger Managera (m3Manager(...,
// invLogger{log: newM3StderrSlogger()})), takže requeue_failed/process_failed/
// claim_failed padajú do job logu — doteraz išli do discardLogger a pri flaku
// (#131 stuck stalled, #138 now-capture race) nebola v job logu žiadna stopa.
// citation-gate/quorum-green ostávajú discard (deterministické, žiadna
// diagnostika potrebná). Nepoužíva sa v iných deterministických subtestoch
// (podľa m2 vzoru — žiadna diagnostická produkcia).
func newM3StderrSlogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// m3CaplogHandler — test-only *slog.Handler (S1 wiring): zrkadlí
// každý record (WARN/INFO/ERROR) do m3CaptureLogger (in-test AK4 asercie) AJ na
// stderr *slog.Logger (job-log forenzný dôkaz, aby sa nestratil ZÁBER ani pre
// REÁLNY klient). Rieši koreňovú príčinu #116: tee logger bol zapojený IBA do
// dekorátora (m3TeeLogger), zatiaľ čo REÁLNY LiteLLMClient (buildInvestigate-
// Executor → WithLogger(invLogger{slog}), investigate.go:592-593, log =
// newM3StderrSlogger()) emitoval llm_fallback_exhausted na holý stderr → nikdy
// nie do caplog → AK4 stalled/llm_unavailable asercia (m3exit_check_test.go)
// bola structúrne nesplniteľná. Handler triedia recordy do dvoch sád
// (m3CaptureLogger.warn pre WARN+infos pre INFO —), AK4
// separácia signálov ostáva.
// TEST ONLY — produkcia nedotknutá (AK-2); WithAttrs/WithGroup vracajú ten istý
// handler (reálny klient volá log.Warn priamo, bez group/attrs pred-aplikácie).
type m3CaplogHandler struct {
	cap  *m3CaptureLogger
	slog *slog.Logger
}

func (h *m3CaplogHandler) Enabled(_ context.Context, level slog.Level) bool {
	// Issue #335 S3: hranica Info+ (closure_repair_hint je INFO event closing
	// checklistu). Stderr tee ostáva WARN+ — vlastný handler si level kontroluje
	// sám, takže INFO sa do job logu nedostane (žiadny šum).
	return level >= slog.LevelInfo
}

func (h *m3CaplogHandler) Handle(_ context.Context, record slog.Record) error {
	// cap delí recordy podľa úrovne: WARN-sada (has) a INFO-sada (hasInfo,
	// — séria signálov ostáva oddelená (AK4).
	switch {
	case record.Level >= slog.LevelError:
		h.cap.Error(record.Message, nil)
	case record.Level >= slog.LevelWarn:
		h.cap.Warn(record.Message, nil)
	default:
		h.cap.Info(record.Message, nil)
	}
	// Tee na stderr job-log LEN WARN+ (rovnaká hranica ako
	// newM3StderrSlogger): INFO sa zachytáva pre in-test asercie
	// nie pre job log — bežný beh by inak zablížil ZÁBER dôkaz.
	if record.Level < slog.LevelWarn {
		return nil
	}
	return h.slog.Handler().Handle(context.Background(), record)
}

func (h *m3CaplogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *m3CaplogHandler) WithGroup(_ string) slog.Handler      { return h }

// m3CaplogSlogger — test-only *slog.Logger nad m3CaplogHandler (S1)
// cap (AK4 in-test asercie) + stderr tee (job-log dôkaz). Podáva sa ako *slog.
// Logger do buildInvestigateExecutor namiesto newM3StderrSlogger(), čím REÁLNY
// LiteLLMClient (invLogger{log}, investigate.go:592-593) emitoval llm_fallback_
// exhausted PRIAMO do caplog. TEST ONLY (AK-2).
func m3CaplogSlogger(cap *m3CaptureLogger) *slog.Logger {
	return slog.New(&m3CaplogHandler{cap: cap, slog: newM3StderrSlogger()})
}

// m3ExhaustFakeClient — test-only fake REÁLNEHO LiteLLM klienta pre wiring unit
// test (S3): nesie investigate.Logger rovnakého tvaru ako produkčný
// buildInvestigateExecutor (invLogger{slog.New(m3CaplogHandler)}, investigate.
// go:592-593). Jeho CompleteWithFallback pri vyčerpanej reťazi emitne llm_fallback_
// exhausted WARN (llm_fallback.go:246 walk-exhaust site) cez svoj log;
// exhaust=false → reťaz obslúži bez vyčerpania (žiadny WARN). TEST ONLY (AK-2).
type m3ExhaustFakeClient struct {
	log     investigate.Logger
	exhaust bool
}

func (c *m3ExhaustFakeClient) CompleteWithFallback(_ context.Context, models []string, _ agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	if c.exhaust {
		// REÁLNY walk-exhaust (llm_fallback.go:246): vyčerpanie → llm_fallback_
		// exhausted WARN (log) + ErrLLMUnavailable.
		c.log.Warn("llm_fallback_exhausted", map[string]any{
			"models_tried": len(models), "last_model": models[len(models)-1],
		})
		return agentloop.LLMResponse{}, "", agentloop.ErrLLMUnavailable
	}
	return agentloop.LLMResponse{Content: "served"}, models[len(models)-1], nil
}

// TestM3ExitCheck_WiringExhaustToCaplog — S3: regresná ochrana wiringu
// — overí, že test-only m3CaplogHandler doručí llm_fallback_exhausted z REÁLNEHO
// klienta (invLogger{slog} → buildInvestigateExecutor, investigate.go:592-593) do
// caplog po handler round-trip (Handle→cap.Warn). Bez tohto wiringu by exhausted
// WARN išiel na holý stderr → caplog.has==false → AK4 stalled/llm_unavailable
// asercia structúrne nesplniteľná (root cause #116). Tabuľka: exhausted emitnutý
// → has()==true; neemitnutý → has()==false. TEST ONLY (AK-2).
func TestM3ExitCheck_WiringExhaustToCaplog(t *testing.T) {
	cases := []struct {
		name    string
		exhaust bool
		wantOK  bool
	}{
		{"exhausted-emit", true, true},
		{"no-exhaust", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Čerstvý caplog per subtest (m3CaptureLogger akumulje — inak by
			// exhausted-emit kontaminoval no-exhaust).
			caplog := &m3CaptureLogger{}
			// Rovnaký logger-tvar ako produkčný buildInvestigateExecutor: REÁLNY
			// klient dostane invLogger{slog.New(m3CaplogHandler)} (investigate.
			// go:592-593).
			fake := &m3ExhaustFakeClient{log: invLogger{log: m3CaplogSlogger(caplog)}, exhaust: tc.exhaust}
			_, _, err := fake.CompleteWithFallback(context.Background(),
				[]string{"mimo-2.6-flash"}, agentloop.LLMRequest{}, nil)
			if err != nil && tc.exhaust == false {
				t.Fatalf("no-exhaust vetva vrátila chybu=%v, čakám obslúžené bez vyčerpania", err)
			}
			if got := caplog.has("llm_fallback_exhausted"); got != tc.wantOK {
				t.Fatalf("caplog.has(llm_fallback_exhausted)=%v, čakám %v (handler round-trip wiring, issue #116)", got, tc.wantOK)
			}
		})
	}
}

// TestM3ExitCheck_WiringClosureHintToCaplog — S3: deterministický
// pin logovej strany AC6 asercie. closure_repair_hint je INFO event agentloopu
// (closure_repair.go), takže musí prejsť m3CaplogHandler → cap.hasInfo; sada
// WARN (has) ostáva oddelená. Bez tohto wiringu by e2e asercia rounds ⟺ hint
// nikdy nevidela a padala by falošne — rovnaká trieda chyby ako #116
// (tee logger mimo reálneho klienta).
func TestM3ExitCheck_WiringClosureHintToCaplog(t *testing.T) {
	caplog := &m3CaptureLogger{}
	log := m3CaplogSlogger(caplog)
	log.Info(m3ClosureHintEvent)
	log.Warn("llm_fallback")
	if !caplog.hasInfo(m3ClosureHintEvent) {
		t.Fatalf("caplog.hasInfo(%s)=false — INFO event closing checklistu sa nedostal do capture (m3CaplogHandler.Enabled musí prijať Info+, issue #335 AC6)", m3ClosureHintEvent)
	}
	if caplog.has(m3ClosureHintEvent) {
		t.Fatalf("INFO event %s sa zapísal do WARN sady — sady signálov sa nesmú miešať (issue #335 AC6)", m3ClosureHintEvent)
	}
	if !caplog.has("llm_fallback") {
		t.Fatalf("WARN llm_fallback sa nezachytil — zmena hranice handlera nesmie rozbiť WARN sadu (#116)")
	}
}

// Issue #335 S3 (AC6) — kontraktné literály closing checklistu, ktoré e2e
// asercia viaže: lead repair turnu (agentloop closureRepairInstructionLead),
// marker declared-only rivala (agentloop closureRepairDeclaredOnlyMarker) a
// meno INFO eventu (agentloop closure_repair.go). Literály (nie export) držia
// bránu nezávisle od interného API agentloopu — zmena textu = RED brána.
const (
	m3ClosureLead         = "CLOSURE CHECK"
	m3ClosureDeclaredOnly = "declared during the run but absent from your final report"
	m3ClosureHintEvent    = "closure_repair_hint"
)

// m3ClosureTranscriptTap — test-only agentloop.LLMClient dekorátor
// S3, AC6): zachytí CLOSURE CHECK turny z REÁLNYCH požiadaviek produkčného
// klienta, takže e2e asercia vidí transkript, ktorý model naozaj dostal.
// Zachytáva LEN user správy s lead prefixom (nie celý transkript — tool
// výsledky by držali desiatky MB). Inštaluje sa typovou aserciou na
// *investigationExecutor PRED štartom manažéra (Run stavia agentloop.Config
// z e.llm), rovnaký seam vzor ako evidenceHint. TEST ONLY (AK-2
// produkcia nedotknutá).
type m3ClosureTranscriptTap struct {
	inner agentloop.LLMClient
	mu    sync.Mutex
	turns []string
}

func (c *m3ClosureTranscriptTap) Complete(ctx context.Context, req agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	c.capture(req)
	return c.inner.Complete(ctx, req)
}

func (c *m3ClosureTranscriptTap) CompleteWithFallback(ctx context.Context, models []string, req agentloop.LLMRequest, onSwitch func(string, string, string)) (agentloop.LLMResponse, string, error) {
	c.capture(req)
	return c.inner.CompleteWithFallback(ctx, models, req, onSwitch)
}

// capture — zapíše nové CLOSURE CHECK správy requestu (mutex: píše executor
// gorutina, číta test až po close; ten istý turn sa posiela v každom ďalšom
// requeste, preto dedup na posledný záznam).
func (c *m3ClosureTranscriptTap) capture(req agentloop.LLMRequest) {
	for _, m := range req.Messages {
		if !strings.HasPrefix(m.Content, m3ClosureLead) {
			continue
		}
		c.mu.Lock()
		if len(c.turns) == 0 || c.turns[len(c.turns)-1] != m.Content {
			c.turns = append(c.turns, m.Content)
		}
		c.mu.Unlock()
	}
}

// closureTurns — snapshot zachytených repair turnov (kópia pod mutexom).
func (c *m3ClosureTranscriptTap) closureTurns() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.turns...)
}

// m3InstallClosureTap — vráti transkript tap a vloží ho do produkčného
// executoru PRED štartom manažéra (Run stavia agentloop.Config z e.llm, takže
// dekorátor vidí každý request behu). Vlastná funkcia drží vetvenie mimo
// subRealLLM (gocognit test-funkcie, advisory).
func m3InstallClosureTap(t *testing.T, exec investigate.Executor) *m3ClosureTranscriptTap {
	t.Helper()
	ie, ok := exec.(*investigationExecutor)
	if !ok {
		t.Fatalf("buildInvestigateExecutor vrátil %T, očakávam *investigationExecutor (issue #335 transkript tap)", exec)
	}
	tap := &m3ClosureTranscriptTap{inner: ie.llm}
	ie.llm = tap
	return tap
}

// m3ClosureTurnNamesRival — čistá funkcia (testovateľná bez LLM/DB): repair
// turn menuje rivala buď riadkom payload hypotézy (hypotheses[i] "text"
// (status: …)) alebo declared-only riadkom (text + marker chýbajúceho
// uzavretia). Issue #335 AC6: turn bez rivala = tichý turn, brána ho nepustí.
func m3ClosureTurnNamesRival(turn string) bool {
	if !strings.HasPrefix(turn, m3ClosureLead) {
		return false
	}
	if strings.Contains(turn, m3ClosureDeclaredOnly) {
		return true
	}
	for _, line := range strings.Split(turn, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "hypotheses[") && strings.Contains(line, "(status: ") {
			return true
		}
	}
	return false
}

// m3AssertClosureRepairWiring — deterministická wiring invariant closing
// checklistu (AC6): closure_repair_rounds_total ≥ 1 ⟺
// closure_repair_hint v logu — oba vznikajú v tom istom check-u toho istého
// behu, takže musia súhlasiť (rounds == 0 ⇒ žiadny hint). Keď kolo
// prebehlo, repair turn musí byť v transkripte a menovať rivala. Zámerne ŽIADNY
// "repair musí nastať" assert — správanie modelu na golden seede nie je
// deterministické a hard must-fire by bol flaky blocking gate (CR-1 #84-87
// kultúra); empirické "≥1 beh s hintom" je vec nočného m3-exit-check-reallm.
func m3AssertClosureRepairWiring(t *testing.T, rounds int64, hinted bool, turns []string) {
	t.Helper()
	if (rounds >= 1) != hinted {
		t.Errorf("closure repair wiring sa rozchádza: %s=%d vs hint v logu=%v — metrika a hint sú dva priame observably toho istého check-u (issue #335 AC6)",
			telemetry.MetricClosureRepairRoundsTotal, rounds, hinted)
		return
	}
	if rounds == 0 {
		return
	}
	if len(turns) == 0 {
		t.Errorf("%s=%d, ale v transkripte (LLM requesty) chýba %s turn — repair kolo sa modelu neposlalo (issue #335 AC6)",
			telemetry.MetricClosureRepairRoundsTotal, rounds, m3ClosureLead)
		return
	}
	if last := turns[len(turns)-1]; !m3ClosureTurnNamesRival(last) {
		t.Errorf("%s turn nemenuje žiadneho rivala (payload status riadok ani declared-only riadok) — inštrukcia by bola tichý turn (issue #335 AC6); turn=%.400q",
			m3ClosureLead, last)
	}
}

// TestM3ClosureTurnNamesRival — pin čistej funkcie bez LLM/DB (rovnaká kultúra
// ako TestM3SurvivorVerdictAcceptable): e2e asercia #335 AC6 beží až v živom
// behu (lokál bez kľúča skipuje), takže kontrakt "turn menuje rivala" musí mať
// vlastný deterministický pin. Payload riadok = renderer tvar
// `hypotheses[1] "…" (status: "ACTIVE", id: H2)`; declared-only riadok = text +
// marker chýbajúceho uzavretia (C2).
func TestM3ClosureTurnNamesRival(t *testing.T) {
	cases := []struct {
		name   string
		turn   string
		wantOK bool
	}{
		{
			name:   "payload-status-line",
			turn:   m3ClosureLead + " — one correction turn.\nundecided hypotheses:\nhypotheses[1] \"disk write latency spiked\" (status: \"ACTIVE\", id: H2)\n",
			wantOK: true,
		},
		{
			name:   "declared-only-line",
			turn:   m3ClosureLead + " — one correction turn.\nrun-state findings:\n\"gitaly health probe failed\" — " + m3ClosureDeclaredOnly + "\n",
			wantOK: true,
		},
		{
			name:   "no-rival-line",
			turn:   m3ClosureLead + " — one correction turn.\nlegal moves (pick one per hypothesis):\n",
			wantOK: false,
		},
		{
			name:   "not-a-closure-turn",
			turn:   "hypotheses[0] \"x\" (status: \"ACTIVE\")",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := m3ClosureTurnNamesRival(tc.turn); got != tc.wantOK {
				t.Fatalf("m3ClosureTurnNamesRival(%q)=%v, čakám %v", tc.turn, got, tc.wantOK)
			}
		})
	}
}

// ------------------------------------------------------------- ZÁBER D -------

// subRealLLM — AK #78-2/#4: REÁLNY LLM beh (živý LiteLLM, masked GNOT_LITELLM_
// KEY): investigácia prejde new→…→closed v rozpočte 20 min (requirement p95 cesta)
// report v E-07 (markdown+json) s claims[] nesúcimi evidence_ids, verdict je
// legitímny survivor výsledok, budget_used zaevidované (E-04, §2.4 →
// budget_used v reporte).
//
// Survivor sémantika (AC4 — reformulácia AK#2/AK#4): od review finding #328
// je UNPROVEN legitímny verdikt reportu (multiple_supported R5,
// no_positive_survivor_support, unverified_rival_counter); brána ho už
// nepočíta ako zlyhanie (3× po sebe red na main pipelines 5868/5942). Pri
// UNPROVEN je legitímne aj degraded kvórum (#328 neverifikovaný protidôkaz,
// #205 P-2 unsupported objection). FAIL-CLOSED zostáva: protokolové zlyhania
// (nevalidná obálka / parse → stalled protocol_error → failed), crashed/
// errored/incomplete beh, UNRESOLVED (gate downgrade / neverifikovaný jediný
// claim), prázdny verifier verdict, hard reject, chýbajúce claims/evidence_ids
// a nulový budget_used stále FAILujú — sémantická reformulácia NERELAXUJE
// tieto kontroly (S1-S4 konverzie DSML/aliasov/didaktického repairu znižujú
// protokolové zlyhania, nie ich maskujú).
//
// Guard (AK #78-6, pitfall note): v CI bez GNOT_LITELLM_KEY → t.Fatalf s
// jasnou hláškou (job musí zlyhať, NIE skip). Lokál bez kľúča → t.Skipf
// (rovnaká kultúra ako m2 docker-path). Kľúč/hodnota sa nikdy nevypisuje
// (AGENTS.md — len mená premenných).
//
// Executor = plnohodnotný produkčný buildInvestigateExecutor (requirement reťaze
// v1/models validácia, requirement tool registry, requirement MCP bridge z env whitelistu)
// — jediný skriptovaný komponent je tu NIE AKTÍVNY; celá slučka beží na živom
// LiteLLM. Nástroje: v CI bez GNOT_MCP_SERVERS whitelistu vracia MCP bridge
// honest ErrServerNotAllowed (loop pokračuje) — žiadny fake ToolRunner.
func (e *m3Env) subRealLLM(t *testing.T) {
	st := e.m3Assemble(t)
	e.stack = st // m3GetReport číta cez e/*.repos — nastaviť PRED LLM konfiguráciou

	key := strings.TrimSpace(os.Getenv(config.EnvLiteLLMKey))
	if key == "" {
		if os.Getenv("GITLAB_CI") == "true" {
			t.Fatalf("AK#78-6: GNOT_LITELLM_KEY chýba v CI — m3-exit-check musí zlyhať s jasnou hláškou, NIE skip (PIT-2026-0076). Nastav masked CI/CD premennú GNOT_LITELLM_KEY v projektoch GitLab settings.")
		}
		t.Skipf("%s nie je nastavená (lokál) — reálna LLM e2e investigácia beží len v CI (automatika jobu m3-exit-check)", config.EnvLiteLLMKey)
	}

	baseURL := strings.TrimSpace(os.Getenv(config.EnvLiteLLMBaseURL))
	if baseURL == "" {
		baseURL = config.DefaultLiteLLMBaseURL
	}
	model := strings.TrimSpace(os.Getenv(config.EnvAgentModel))
	if model == "" {
		model = config.DefaultAgentModel
	}
	// Reálny Executor (produkčná cesta): modelconfig reťaze z env defaultov,
	// /v1/models validácia, tool registry + MCP bridge z appCfg. Kľúč sa do
	// Configu dostáva z env — do logu sa nikdy nevypisuje.
	//
	// Issue #335 S3 (AC6): deterministické observably closing checklistu.
	// caplog = recording slogger (m3CaplogSlogger, INFO+ → closure_repair_hint
	// bez zmeny stderr tee hranice), metrics = reálny OTel ManualReader stack
	// (products executor ho dostane ako e.metrics → ClosureRepairRecorder), tap =
	// test-only LLMClient dekorátor na transkript. Bez metrics by rounds counter
	// bol nil-seam no-op a asercia by nemerala nič.
	caplog := &m3CaptureLogger{}
	metrics, metricsReader := newMetricsWithReader(t)
	exec, llmUp := buildInvestigateExecutor(config.Config{
		LiteLLMKey:     key,
		LiteLLMBaseURL: baseURL,
		AgentModel:     model,
		BudgetTokens:   0, // default rozpočet (F-303; necháme bez env prepisu)
		// executor vnútro (agentloop) dostane TIEŽ stderr logger — protocol_error
		// detail (nevalidný action JSON) inak padá do discardu, brána by bola
		// RED bez dôkazu prečo (AK#78-7 evidencia).
	}, st.repos, nil, m3CaplogSlogger(caplog), metrics, st.pool, nil)
	if exec == nil {
		t.Fatalf("reálny Executor = nil napriek nastavenému %s — fail-fast vetva buildInvestigateExecutor (neplatný model v /v1/models? pozri job log)", config.EnvLiteLLMKey)
	}
	// Transkript tap sa inštaluje PRED štartom manažéra: Run stavia
	// agentloop.Config z e.llm, takže dekorátor vidí každý request behu (seam
	// vzor evidenceHint TEST ONLY, produkcia nedotknutá).
	tap := m3InstallClosureTap(t, exec)

	// REÁLNY čas — žiadny fake clock (LLM latencia je reálna). Jitter 0 kvôli
	// deterministickému due; ticker 5 s = primeraný rytmus 20-min pollu.
	clock := newM3Clock()
	if !llmUp() {
		// Health probe all-fail = LLM nedostupný: investigácia by stallla —
		// v CI je to gate FAILURE (reálny beh sa nedokáže), nie tichý skip.
		cancel, done := e.m3RunManager(t, e.m3Manager(clock, exec, 5*time.Second))
		defer func() { cancel(); <-done }()
		invCreated := e.trigger(t, st, clock)
		_ = invCreated
		t.Fatalf("LLM health probe all-fail (%s @ %s) — reálna e2e investigácia nemôže prebehnúť; job FAIL (PIT-2026-0076, nie skip)", model, baseURL)
	}

	// REÁLNY čas aj pre stalled→retry backoff: fake clock (newM3Clock) NIKDY
	// nepostupuje — stalled investigácia by nikdy nebola due a poll by visel
	// naveky (pozorované 2026-09-11: stalled(protocol_error) bez requeue).
	// time.Now → NextRetryAt due prirodzene v reálnom čase.
	realNow := func() time.Time { return time.Now().UTC() }

	// Trigger SKÔR než štart managera: investigácia je vytvorená
	// celá (S2 atomický Trigger = row + new→queued event v jednej tx) skôr, než
	// manažér prvým tickom začne claimovať — test tak NEmeria na súbežný claim,
	// ktorý #108 práve zavrel (E008: subRealLLM štartoval manager pred triggerom
	// → tick čítal LastSeq=-1 medzi trigger Update(→queued) commitom a jeho
	// Append(seq=1) → 23505 na (investigation, seq=1)).
	created := e.trigger(t, st, clock)

	mgr := investigate.NewManager(investigate.Options{
		Investigations:  store.NewInvestigationBridge(st.pool),
		Events:          store.NewInvestigationBridge(st.pool),
		Executor:        exec,
		LLMHealthProbe:  llmUp,
		StallClassifier: investigate.DefaultStallClassifier{},
		Now:             realNow,
		Jitter:          func() float64 { return 0 },
		// Logger na STDERR (nie discard): ZÁBER dôkaz do job log — stall/claim/
		// protocol_error detaily sú časť AK#78-7 evidencie (m2 kultúra).
		Logger:         invLogger{log: newM3StderrSlogger()},
		DLQSink:        &dlqSinkAdapter{repo: st.repos.DeadLetters},
		TickerInterval: 5 * time.Second,
	})
	cancel, done := e.m3RunManager(t, mgr)
	defer func() { cancel(); <-done }()

	// golden seed (AK1): 3 deterministické E-05 riadky PRE-loaded do
	// evidence store (AŽ TERAZ — FK investigation_cascade vyžaduje existujúcu
	// investigáciu) + hint inštrukcia do prvej user správy Agenta. Bez hinta by
	// agent nemal garantovanú evidence-access cestu (MCP datasourcy = M6+) a
	// reálny beh by nemal z čoho citovať (chýbajúci quoted_evidence → FAIL).
	m3SeedEvidenceGolden(t, st.repos, created.ID)
	// Executor je *investigationExecutor (package main — typová asercia legálna);
	// hint sa nastaví PRED manažérskym claimom (exec sa použije v mgr.Run nižšie).
	if ie, ok := exec.(*investigationExecutor); ok {
		ie.evidenceHint = m3EvidenceHint()
	} else {
		t.Fatalf("buildInvestigateExecutor vrátil %T, očakávam *investigationExecutor (issue #80 hint wiring)", exec)
	}

	// Poll s reálne dlhým intervalom (2 s): 20-min rozpočet = ~600 iterácií neutrálnych DB dopytov,
	// nie 6 000 qps hot loop (of waitForInv 10 ms je vhodný len pre sekundové skripty).
	inv := m3PollInvestigation(t, st, created.ID, 20*time.Minute, 2*time.Second,
		func(state string, _ int) bool { return state == string(investigate.StateClosed) })

	if !inv.FinishedAt.Valid {
		t.Errorf("closed investigácia nemá FinishedAt")
	}

	// AK #78-2: report v E-07 (markdown+json), každý claim nesie evidence_ids.
	rep := m3GetReport(t, st.repos, created.ID)
	doc := m3ParseReport(t, rep)
	// Dôvody downgradov do job logu (ZÁBER dôkaz, m2 kultúra): nesie detail
	// pre_AUDIT ak AK#2/#4 zlyhá (evidence_not_found vs excerpt_mismatch).
	for i, h := range doc.Hypotheses {
		if i >= 5 {
			break
		}
		t.Logf("ZÁBER D hypothesis[%d] status=%s reason=%.220s", i, h.Status, h.EliminationReason)
	}
	if len(doc.Claims) == 0 {
		t.Errorf("report nemá žiaden claim — p95 cesta má produkovať claims[] s evidence_ids (F-304)")
	}
	for i, c := range doc.Claims {
		if len(c.EvidenceIDs) == 0 {
			t.Errorf("claim[%d] nemá evidence_ids (F-304: každý claim nesie citácie)", i)
		}
	}

	// AK #78-3 + #332/AC4: citation gate PASS v reálnom behu — survivor verdikt
	// musí byť legitímny výsledok survivor sémantiky: PROVEN alebo UNPROVEN
	// (viac SUPPORT držiteľov / žiadny pozitívny survivor / neverifikovaný
	// protidôkaz rivala — review finding adjudikátor, #328). UNRESOLVED = gate downgrade
	// alebo neverifikovaný jediný claim, ELIMINATED_ALL/POTENTIAL_CANDIDATE =
	// mimo prijatej množiny → stále FAIL (fail-closed, žiadne maskovanie).
	if !m3SurvivorVerdictAcceptable(doc.RootCause.Status) {
		t.Errorf("root_cause_status = %q v reálnom behu — čakám PROVEN alebo UNPROVEN (survivor sémantika, AK#2/#332 AC4); UNRESOLVED = citation gate downgrade alebo LLM bez validných citácií", doc.RootCause.Status)
	}

	// K5 soft refetch gate (TEST ONLY, NIE produkčný downgrade)
	// UNRESOLVED report vyžaduje refetch_attempts ≥ počet seed IDs — inak
	// „lazy UNRESOLVED" (fenotyp D). Chyba, nie Fatalf (brána zostane GREEN aj
	// pri jednom lazy behu — meriame trend, nie okamžitý pád). Anti-hallucination
	// zachovaná: meriame snahu modelu, nie výsledok.
	if m3LazyUnresolved(doc.RootCause.Status, doc.RefetchAttempts, m3GoldenSeeds) {
		t.Errorf("lazy UNRESOLVED (fenotyp D): root_cause=%s ale refetch_attempts=%d < %d seed IDs (cluster %s) — model sa nepokúsil prečítať seedovanú evidenciu",
			doc.RootCause.Status, doc.RefetchAttempts, m3GoldenSeeds, m3ClusterIDFor(t.Name()))
	}

	// AK #78-4 + #332/AC4: nárok na kvórum sa odvodzuje od survivor verdiktu.
	// PROVEN drží plný nárok (degraded=false ∧ approved — kolízia/degraded kvórum
	// zostáva červená, #306); UNPROVEN prijíma approved|degraded (#328
	// unverified_rival_counter, #205 P-2 unsupported objection = legitímny
	// degraded pri survivor náleze); prázdny verdict (verifier neodbehol /
	// parse-fail) a rejected (hard reject) ostávajú FAIL pri oboch verdiktoch.
	if !m3QuorumVerdictAcceptable(doc.RootCause.Status, doc.VerifierVerdict, doc.Degraded) {
		t.Errorf("verifier_verdict = %q, quorum_degraded = %v pri root_cause = %q — AK#4/#332 AC4: PROVEN vyžaduje approved ∧ !degraded, UNPROVEN approved|degraded; prázdny/rejected verdict = FAIL",
			doc.VerifierVerdict, doc.Degraded, doc.RootCause.Status)
	}

	// AK #78-5: budget_used zaevidované: budget_used v reporte (§2.4).
	docBudget := doc.BudgetUsed
	if docBudget.Tokens <= 0 || docBudget.ToolCalls <= 0 {
		t.Errorf("budget_used nezaevidované v reporte (ToolCalls=%d Tokens=%d WallClockS=%d; AK#5: budget_used musí byť nenulové)", docBudget.ToolCalls, docBudget.Tokens, docBudget.WallClockS)
	}

	// AC6 (S3): deterministická wiring asercia closing checklistu —
	// rounds ⟺ hint, a keď kolo prebehlo, transkript musí niesť repair turn
	// menujúci rivala. Beží až za verdikt/budget asertmi (prvý FAIL má byť
	// sémantický, nie wiring). Žiadny "repair musí nastať" assert — model na
	// golden seede nie je deterministický (flaky gate = root-cause offense).
	closureRounds := counterSum(t, metricsReader, telemetry.MetricClosureRepairRoundsTotal)
	closureHinted := caplog.hasInfo(m3ClosureHintEvent)
	m3AssertClosureRepairWiring(t, closureRounds, closureHinted, tap.closureTurns())

	t.Logf("ZÁBER D e2e-reallm: closed za wall_clock=%ds, tool_calls=%d, tokens=%d, budget_calls=%d/%d, refetch_attempts=%d, unknown_tool_attempts=%d, root_cause=%s, quorum degraded=%v verdict=%s claims=%d, closure_repair_rounds=%d hint=%v repair_turns=%d",
		docBudget.WallClockS, docBudget.ToolCalls, docBudget.Tokens, doc.BudgetCallsUsed, doc.BudgetCallsMax, doc.RefetchAttempts, doc.UnknownToolAttempts, doc.RootCause.Status, doc.Degraded, doc.VerifierVerdict, len(doc.Claims), closureRounds, closureHinted, len(tap.closureTurns()))
}

// subForcedFallback — F2b #109 forced-fallback variant: REÁLNY LiteLLM klient je
// obalený dekorátorom (GNOT_M3_FORCE_FALLBACK), ktorý primárny model (glm-5.3)
// vždy vyhodí ErrLLMUnavailable → fallback reťaz (mimo-2.6-flash) servíruje
// deterministicky. Asert: (a) llm_fallback WARN rodina prítomná (AK4 separácia
// signálov — fallback cesta vidno v logu, nie ticho), (b) final_report validný
// (fallback servíroval → closed) ALEBO explicitne detegovaná degradácia (fallback
// reťaz vyčerpaná → stalled:llm_unavailable, NIE tichý garbage-success, AK2).
// Lokál bez GNOT_LITELLM_KEY → skip (reálny fallback beží len v CI); v CI je to
// gate FAILURE ak kľúč chýba (pitfall note). Produkcia nedotknutá (AK-2).
func (e *m3Env) subForcedFallback(t *testing.T) {
	if !m3ForceFallback() {
		t.Skipf("%s nie je nastavený — forced-fallback variant beží len keď ho CI variant job nastaví na 1 (deterministické cvičenie fallback cesty)", m3ForceFallbackEnv)
	}
	st := e.m3Assemble(t)
	e.stack = st

	key := strings.TrimSpace(os.Getenv(config.EnvLiteLLMKey))
	if key == "" {
		if os.Getenv("GITLAB_CI") == "true" {
			t.Fatalf("AK#78-6: GNOT_LITELLM_KEY chýba v CI — forced-fallback variant musí zlyhať s jasnou hláškou, NIE skip (PIT-2026-0076).")
		}
		t.Skipf("%s nie je nastavená (lokál) — forced-fallback variant s reálnym fallbackom beží len v CI", config.EnvLiteLLMKey)
	}
	baseURL := strings.TrimSpace(os.Getenv(config.EnvLiteLLMBaseURL))
	if baseURL == "" {
		baseURL = config.DefaultLiteLLMBaseURL
	}
	model := strings.TrimSpace(os.Getenv(config.EnvAgentModel))
	if model == "" {
		model = config.DefaultAgentModel
	}

	// S1 wiring: caplog + stderr tee (m3CaplogHandler) sa podá ako
	// *slog.Logger do buildInvestigateExecutor — REÁLNY LiteLLMClient (invLogger
	// {log}, investigate.go:592-593) tak emitoval llm_fallback_exhausted PRIAMO
	// do caplog (AK4), nie na holý stderr. Decorator tee (m3TeeLogger) zostáva
	// nad tým istým caplog (F2b #109, llm_fallback WARN).
	caplog := &m3CaptureLogger{}
	exec, llmUp := buildInvestigateExecutor(config.Config{
		LiteLLMKey: key, LiteLLMBaseURL: baseURL, AgentModel: model, BudgetTokens: 0,
	}, st.repos, nil, m3CaplogSlogger(caplog), nil, st.pool, nil)
	if exec == nil {
		t.Fatalf("reálny Executor = nil napriek nastavenému %s — fail-fast vetva buildInvestigateExecutor", config.EnvLiteLLMKey)
	}
	// F2b #109: obal REÁLNY klient dekorátorom → primár forced-fail, fallback
	// (mimo-2.6-flash) servíruje deterministicky. llm_fallback WARN zachytáva
	// caplog (AK4) + prepis do job logu (AK#78-7).
	ie, ok := exec.(*investigationExecutor)
	if !ok {
		t.Fatalf("buildInvestigateExecutor vrátil %T, očakávam *investigationExecutor", exec)
	}
	tee := &m3TeeLogger{cap: caplog, slog: newM3StderrSlogger()}
	ff := &m3ForceFallbackClient{real: ie.llm, log: tee}
	// S2 knob: keď GNOT_M3_FORCE_FALLBACK_EXHAUST, fallback reťaz
	// obslúži REÁLNY LiteLLM klient s empty-stop transportom (m3EmptyStopRT) →
	// deterministické vyčerpanie (escStopEmpty → maxEscalations=2 → walk) → reálny
	// llm_fallback_exhausted WARN do tee→caplog → AK4 stalled/llm_unavailable
	// overiteľné deterministicky (nezávislé od reálneho fallback modelu). TEST
	// ONLY (AK-2); log = ten istý tee, takže exhausted WARN ide do caplog.
	if m3ForceExhaust() {
		ff.exhaust = agentloop.NewLiteLLMClient(baseURL, model, key,
			agentloop.WithLogger(tee),
			agentloop.WithHTTPClient(&http.Client{Transport: m3EmptyStopRT{}}))
	}
	ie.llm = ff

	clock := newM3Clock()
	if !llmUp() {
		cancel, done := e.m3RunManager(t, e.m3Manager(clock, exec, 5*time.Second))
		defer func() { cancel(); <-done }()
		_ = e.trigger(t, st, clock)
		t.Fatalf("LLM health probe all-fail (%s @ %s) — forced-fallback variant nemôže prebehnúť; job FAIL (PIT-2026-0076)", model, baseURL)
	}
	realNow := func() time.Time { return time.Now().UTC() }
	created := e.trigger(t, st, clock)
	mgr := investigate.NewManager(investigate.Options{
		Investigations:  store.NewInvestigationBridge(st.pool),
		Events:          store.NewInvestigationBridge(st.pool),
		Executor:        exec,
		LLMHealthProbe:  llmUp,
		StallClassifier: investigate.DefaultStallClassifier{},
		Now:             realNow,
		Jitter:          func() float64 { return 0 },
		Logger:          invLogger{log: newM3StderrSlogger()},
		DLQSink:         &dlqSinkAdapter{repo: st.repos.DeadLetters},
		TickerInterval:  5 * time.Second,
	})
	cancel, done := e.m3RunManager(t, mgr)
	defer func() { cancel(); <-done }()

	m3SeedEvidenceGolden(t, st.repos, created.ID)
	if ie2, ok := exec.(*investigationExecutor); ok {
		ie2.evidenceHint = m3EvidenceHint()
	}

	// Forced-fallback terminál: fallback servíruje (closed) ALEBO fallback reťaz
	// vyčerpaná (stalled:llm_unavailable → DLQ). Čakáme na ktorýkoľvek.
	inv := m3PollInvestigation(t, st, created.ID, 20*time.Minute, 2*time.Second,
		func(state string, _ int) bool {
			return state == string(investigate.StateClosed) || state == string(investigate.StateStalled)
		})

	// AK4 (F2b): llm_fallback WARN prítomný — primár bol vynútene vyhodený a
	// fallback cesta sa prepła (signál vidno v logu, nie ticho).
	if !caplog.has("llm_fallback") {
		t.Errorf("llm_fallback WARN sa neemitol — forced-fallback dekorátor neprepol na fallback (AK4 separácia signálov)")
	}

	switch inv.State {
	case string(investigate.StateClosed):
		// Fallback servíroval → report validný (AK2): aspoň jeden claim. Report
		// existuje IBA na closing path (reportSinkAdapter.Save), preto fetch+parse
		// až TU — inak by stalled terminál (reportový riadok neexistuje) spustil
		// m3GetReport t.Fatalf "record not found" = falošný FAIL (job 12475,
		// trace-12475.log:84). Closed vetva si drží claims≥1 + report content
		// checky presne ako doteraz (žiadne oslabenie AK2).
		rep := m3GetReport(t, st.repos, created.ID)
		doc := m3ParseReport(t, rep)
		if len(doc.Claims) == 0 {
			t.Errorf("forced-fallback closed report nemá claim — fallback servíroval, ale bez claimov (AK2)")
		}
		t.Logf("ZÁBER forced-fallback: closed za wall_clock=%ds (fallback servíroval), root_cause=%s degraded=%v verdict=%s claims=%d llm_fallback=%v",
			doc.BudgetUsed.WallClockS, doc.RootCause.Status, doc.Degraded, doc.VerifierVerdict, len(doc.Claims), caplog.has("llm_fallback"))
	case string(investigate.StateStalled):
		// Terminál závisí na reálnom fallback modeli (F2b, §3) — dva
		// projektované dôvody stallu: (1) llm_unavailable = fallback reťaz
		// vyčerpaná na ErrLLMUnavailable (llm_fallback.go:237-242, DEP-04
		// auto-restart hold) → očakávame llm_fallback_exhausted WARN, nie tichý
		// garbage-success; (2) protocol_error = dvojnásobne nevalidný parse v
		// repair vrstve → holý ErrProtocolError (loop.go:1285, §3) →
		// DEP-07 DLQ (manager.go:561-597), deterministický WARN cesty je
		// protocol_repair_failed (loop.go:1274, za ním lead_run_failed:1282).
		// Iný dôvod = neočakávaný fenotyp → fail loud.
		t.Logf("ZÁBER forced-fallback: stalled, stall_reason=%s", inv.StallReason.String)
		switch inv.StallReason.String {
		case string(investigate.StallReasonLLMUnavailable):
			if !caplog.has("llm_fallback_exhausted") {
				t.Errorf("stalled forced-fallback bez llm_fallback_exhausted WARN — reťaz sa mala vyčerpať na ErrLLMUnavailable (AK4)")
			}
		case string(investigate.StallReasonProtocolError):
			if !caplog.has("protocol_repair_failed") {
				t.Errorf("stalled forced-fallback (protocol_error) bez protocol_repair_failed WARN — dvojnásobne nevalidný parse sa mal vidno v logu, nie ticho (AK4)")
			}
		default:
			t.Errorf("stalled forced-fallback: neočakávaný stall_reason=%q — terminálny fenotyp mimo llm_unavailable/protocol_error (AK4, issue #114)", inv.StallReason.String)
		}
	default:
		t.Fatalf("forced-fallback: investigácia v stave %s — čakám closed (fallback servíroval) alebo stalled (fallback vyčerpaný)", inv.State)
	}
}

// m3PollInvestigation — ako waitForInv, s DLOUHÝM intervalom (reálny LLM beh):
// RM poll kým predikát nesplatní alebo timeout → t.Fatalf. 2 s interval =
// 20-min rozpočet (~600 iterácií), žiadny hot loop na DB.
func m3PollInvestigation(t *testing.T, st m3Stack, invID string, timeout, interval time.Duration, pred func(state string, attempt int) bool) store.Investigation {
	t.Helper()
	id, perr := store.ParseUUID(invID)
	if perr != nil {
		t.Fatalf("ParseUUID(%s): %v", invID, perr)
	}
	deadline := time.Now().Add(timeout)
	var last store.Investigation
	ticks := 0
	for time.Now().Before(deadline) {
		inv, gerr := st.repos.Investigations.Get(context.Background(), id)
		if gerr == nil {
			last = inv
			if pred(inv.State, int(inv.Attempt)) {
				return inv
			}
			// Progres do job logu každých ~20 s (ZÁBER dôkaz, m2 kultúra):
			// ak poll timeout, dôvod je viditeľný (stalled? queued? attempt?).
			if ticks%10 == 0 {
				t.Logf("M3POLL %s: state=%q attempt=%d stall_reason=%s (%.0fs/%s)",
					invID[:8], inv.State, int(inv.Attempt), inv.StallReason.String, time.Since(deadline.Add(-timeout)).Seconds(), timeout)
			}
			ticks++
			// Terminálna vetva: failed = poll ihneď zastav (nie 20 min čakania),
			// ZÁBER dôvod do Fatalf (AK#2 vyžaduje new→closed; stall_reason
			// dôkaz zostáva v job logu).
			if inv.State == string(investigate.StateFailed) {
				t.Fatalf("investigácia %s terminálne FAILED: state=%q attempt=%d stall_reason=%s — AK#78-2 vyžaduje new→closed (detaily vyše v logu M3POLL + manager stderr)", invID, inv.State, int(inv.Attempt), inv.StallReason.String)
				return store.Investigation{}
			}
		}
		time.Sleep(interval)
	}
	t.Fatalf("investigácia %s nedorazila do cieľa do %s (last state=%q attempt=%d — poll interval %s)",
		invID, timeout, last.State, int(last.Attempt), interval)
	return store.Investigation{}
}

// trigger — Trigger novú investigáciu (new→queued) pre VLASTNÝ klaster subtestu.
// Cluster ID sa derivuje z t.Name() (plné meno subtestu = TestM3ExitCheck/<meno),
// takže každý zo štyroch subtestov pracuje na vlastnej investigácii; shared
// m3SeedCluster + mgr.Trigger dostanú to isté per-subtest ID (replikovateľné).
func (e *m3Env) trigger(t *testing.T, st m3Stack, clock *m3Clock) *investigate.Investigation {
	t.Helper()
	clusterID := m3ClusterIDFor(t.Name())
	m3SeedCluster(t, st.repos, clusterID)
	mgr := e.m3Manager(clock, &noopExecutor{}, time.Hour)
	created, err := mgr.Trigger(context.Background(), clusterID)
	if err != nil {
		var ip *investigate.ErrInvestigationInProgress
		if errors.As(err, &ip) {
			// ErrInvestigationInProgress nesie iba InvestigationID + RetryAfter,
			// nie aktuálny stav investigácie (core/investigate/manager_types.go:
			// 69-81). Stav preto neodvodzujeme (vyžadalo by ListByCluster zásah do
			// testu navyše) — diagnostika ukáže bežiace ID + retry_after + klaster
			// namiesto generického „in progress", aby bol dôvod Fatalfu čitateľný.
			t.Fatalf("Trigger: na kl %s už beží investigácia id=%s (retry_after=%s)", clusterID, ip.InvestigationID, ip.RetryAfter)
		}
		t.Fatalf("Trigger: %v", err)
	}
	return created
}

// newExecutor — helper na zloženie m3Executor (shared across subtests).
func (e *m3Env) newExecutor(llm agentloop.LLMClient, tool agentloop.ToolRunner, now func() time.Time, verifyChain modelconfig.Chain) *m3Executor {
	return &m3Executor{
		repos:       e.stack.repos,
		llm:         llm,
		tools:       tool,
		log:         invLogger{log: discardLogger()},
		now:         now,
		verifyChain: verifyChain,
	}
}

// noopExecutor — Executor pre fázu Trigger (new→queued), exekúcia až v subteste.
type noopExecutor struct{}

func (noopExecutor) Run(context.Context, investigate.ExecutionInput) investigate.ExecutionOutcome {
	return investigate.ExecutionOutcome{}
}

var _ investigate.Executor = (*noopExecutor)(nil)

func mustInvUUID(t *testing.T, id string) pgtype.UUID {
	t.Helper()
	u, err := store.ParseUUID(id)
	if err != nil {
		t.Fatalf("ParseUUID(%s): %v", id, err)
	}
	return u
}

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (S3: subRealLLM trigger-before-manager-start reorder — test už nezávisí na claim race, ktorú #108 zavrel; trigger vytvorí investigáciu celú skôr než manažér začne claimovať)

// Modified by AI Kilo, used model gti-litellm/glm-5.3 (F2b: GNOT_M3_FORCE_FALLBACK test-only knob + m3ForceFallbackClient dekorátor (primár forced-fail → fallback reťaz servíruje deterministicky) + m3FallbackServingLLM/m3CaptureLogger/m3TeeLogger helpery; subForcedFallback subtest (llm_fallback WARN rodina + valid/degraded terminál) + dispatch; dekorátor unit testy TestM3ForceFallbackClient_* — produkcia nedotknutá, AK-2)

// Modified by AI Kilo, used model litellm/ornith-1.5 (S2: subForcedFallback stalled branch AK4 assertion fix — switch on inv.StallReason.String (pgtype.Text.String field, store/models.go:79); llm_unavailable→llm_fallback_exhausted (nezmenené), protocol_error→protocol_repair_failed WARN overenie (loop.go:1274, dvojnásobne nevalidný parse→ErrProtocolError:1285, DEP-07 DLQ manager.go:561-597), default→fail-loud t.Errorf; contract comment llm_fallback.go:237-242/DEP-04 + loop.go:1285/ana10§3/F2b; test-only, produkcia nedotknutá)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (S2: m3Executor ReportSink — hypotheses repo zapojený, pool nil → fallback; subRealLLM/subForcedFallback buildInvestigateExecutor dostáva st.pool → report + E-06 hypotézy v jednej tx)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (S3b: doc comment nits — TestM3ExitCheck_WiringClosureHintToCaplog duplikované "hint ⟺ hint / hint nikdy" zjednotené, m3AssertClosureRepairWiring "dva priame observably" preformulované na "oba vznikajú v tom istom check-u"; comment-only, žiadna zmena kódu ani asercí)
// Generated/modified by AI Kilo, used model litellm/ornith-1.5
