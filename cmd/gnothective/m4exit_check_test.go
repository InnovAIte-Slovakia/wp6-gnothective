//go:build m4exit

// M4 exit brána (M4a, GPT S-14): jeden test, päť sub-gátov
// v poradí routing-decision → degraded → anti-fatigue → transport-on →
// dead-letter-chain. CI job `m4-exit-check`
// (stage test, blocking) volá LEN tento súbor cez build tag `m4exit` — rovnaká
// kultúra ako `-tags m2exit` / `-tags m3exit`, takže defaultné `go test ./...`
// ostáva nedotknuté a brána sa nedá obskočiť zabudnutým tagom.
//
// PREČO M4a nemá krok CA-bundle ani GNOT_SEARCH_MODEL (na rozdiel od m3): táto
// brána NIKDY nevolá živý LiteLLM. Golden flow je plne skriptovaný (m3
// scripted-LLM vzor) a neprechádza do LTM/search vetvy — žiadny reálny HTTPS
// endpoint, teda žiadny certifikát a žiadny model env netreba.
//
// ZÁBER A routing-decision (AC2): reálna investigácia prejde golden flow
// new→…→closed (investigate.Manager + reálny store bridge + skriptovaný LLM,
// rovnaký vzor ako m3). Rozhodnutie tier enginu sa NEukladá ako samostatný
// stĺpec (RoutingDecision je len in-memory view — research contract): jeho
// VÝSLEDOK sa perzistuje ako riadok fronty doručenia `notification_outbox`.
// Asert je preto na ROW: state='pending' (ready-to-deliver = M4a, transport
// nil), tier z ohraničenej množiny, subject/body neprázdne, recipients obsahujú
// očakávaného príjemcu z authority matrix, attempts=0, next_attempt_at plán.
// To je presne kontrakt „routing decision persisted" — stav riadku JE rozhodnutie.
//
// ZÁBER B degraded (AC3, GPT S-14 + AK-1, review finding): M4a produkčný
// design je transport NIL. Od review finding (D1) nil Delivery NIE JE no-op: pokus sa
// počíta ako ZLYHANÝ (notify.ErrOutboxNoTransport), takže fronta bez transportu
// prejde po strope pokusov do TERMINÁLNEHO dead-letteru namiesto tichého
// „donekonečna pending" (presne defect, ktorý issue reportuje). Kódovaný
// kontrakt tohto záberu: taken>0, attempts rastie o 1 za kolo, pod stropom
// riadok ostáva pending + dead_lettered_at NULL, na strope (N=5) state =
// dead_letter + dead_lettered_at nastavené; žiadny riadok sa NESTRATÍ (total
// sa nemení) a žiadny neostane pending (hĺbka 0). Beh je ZELENÝ — degradovaný
// stav je plnohodnotný stav, nie výnimka.
//
// ZÁBER C anti-fatigue (AC4): rozhodovacia vrstva je ČISTÁ (žiadny time.Now v
// core) — čas aj história sú VSTUPY (TierInput.Now / TierState). Test preto
// injektuje FIXNÝ čas a stav riadku; NIKDY nespí a nečaká na reálny úsek
// hodiny. Kontroluje tri hranice: Tier 1 cooldown (30 min → suppressed_cooldown,
// 61 min → emitted), Tier 2 raz-per-verdict (rovnaký NEprázdny verdict bez
// reopen → suppressed_once_per_verdict) a digest okno (TodayKey ==
// LastDigestDay → suppressed_digest).
//
// ZÁBER D transport-on (AC2 doručenie): produkčný design M4b =
// SMTP transport ZAPNUTÝ (main.go:305, keď je GNOT_SMTP_* konfigurácia). Reálny
// notify.SmtpTransport (NewSmtpTransport, host 127.0.0.1, port z in-process
// listenera, from gnothective.alert@example.com) doručí seednutý tier1 riadok
// (@example.com príjemca) cez skutočný SMTP dialóg (EHLO/MAIL/RCPT/DATA). Asert:
// DrainOnce.Delivered>=1, fronta prázdna (OutboxDepth==0), doručený riadok je
// v stave delivered a listener zachytil EHLO+RCPT s príjemcom + DATA so
// subjectom. Na rozdiel od ZÁBER A (transport nil → pending pred čerpaním)
// a ZÁBER B (nil → dead-letter po strope) tu transport-on ukončí životný cyklus
// riadku doručením — plnohodnotný stav, nie výnimka. In-process stub
// (m4SMTPStub) hrá minimálny dialóg, príkazy
// loguje pod mutexom (sync-bezpečné), t.Cleanup close+join (-race čistý).
//
// ZÁBER E dead-letter-chain (AK-1+AK-2+AK-3, review finding): celý reťazec
// jedného riadku — reálny store + reálny outboxSinkAdapter s reálnou metrikou
// (ManualReader, žiadny mock počítadla) + otrávený transport. Po N pokusoch
// musí byť v DB state='dead_letter' s dead_lettered_at, metrika
// gnothective_notification_dead_letter_total = +1 (práve raz za prechod),
// a api.HealthStatus z reálneho healthStatusAdapter musí niesť DeadLetterCount>0
// + Reason (trvajúci výpadok). Prezentačná väzba tých istých polí na banner
// „notifikácie nedoručované" je pokrytá v internal/api (gui_notify_banner_test.go)
// nad IDENTICKÝM HealthStatus — tu sa dokazuje dátová rovina od DB po api seam,
// bez duplikovania GUI harnessu v cmd balíku.
//
// DB (pitfall note): GNOT_M4_DB_DSN nastavený → externá DB (CI = postgres
// service kontajner, k8s runner NEMÁ docker). Nenastavený + CI → FATÁLNE, nikdy
// skip. Nenastavený + lokál + docker → testcontainers. Bez dockera + lokál →
// SKIP s dôvodom. DSN sa nikde nevypisuje (AGENTS.md) — do logu idú len štítky
// a čísla.
//
// Počítateľný rozsah je ZÁVÄZNÝ: pod zmrazenú hranicu = ZLYHANIE (nie „pass s
// menej") a prázdna množina riadkov nikdy nesmie prejsť ako tichý úspech
// (fail-loud, pitfall note).
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/investigate"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/modelconfig"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

const (
	// m4DSNEnv — DSN externej DB (línia s GNOT_M2_DB_DSN / GNOT_M3_DB_DSN).
	m4DSNEnv = "GNOT_M4_DB_DSN"

	// m4MigrationsDir — migrácie na disku (CWD je cmd/gnothective).
	m4MigrationsDir = "../../internal/store/migrations"

	// m4WantMigrations — zmrazený počítateľný rozsah requirement (#90). NIE m3
	// hodnota 21 (tá je stale): po 000023_notification_outbox je na disku 23
	// párov a brána to drží na ≥ 23; presnú zhodu s LatestMigration() rieši
	// parity asert v m4EnsureMigrated.
	m4WantMigrations = 23

	// m4ClusterID — pevné kanonické UUID kopy (reálny bridge vyžaduje UUID,
	// nie voľný reťazec ako in-package faky). Rovnaký klaster ako m3 precedens.
	m4ClusterID = "22222222-2222-4222-8222-222222222222"

	// m4ProblemID — pevné UUID E-02 inštancie golden kopy.
	m4ProblemID = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	// m4EvidenceID — pevné UUID E-05 evidencie, ktorú golden claim cituje.
	m4EvidenceID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"

	// m4Recipient — príjemca z authority matrix (ZÁBER A). Je to kanonický
	// kontakt AI cesty z konfigurácie, nie vymyslený host — asert drží, že
	// riadok fronty nesie PRÁVE tento kontakt z configu.
	m4Recipient = "operator-a"

	// m4Service — služba golden kopy (anchor `svc`); cez authority mapu určuje
	// príjemcu a v obsahu sa objaví v poli „dopad (služby)".
	m4Service = "gnothective-api"

	// m4DigestDay — kalendárny deň pre digest okno (Europe/Bratislava,
	// YYYY-MM-DD). Pevný reťazec — brána neprekladá zónu, len prenáša kľúč
	// (translácia je zodpovednosť cmd adaptéra, ADR rev. 1 D10).
	m4DigestDay = "2026-09-13"

	// --- golden claim + evidencia (ZÁBER A) ---
	// Citation gate (requirement trojzložková validácia) prejde cez
	// quoted_evidence snippet (m4QuoteGrounded — doslovný 3-tokenový fragment
	// bázy) s oknovým ratiom 1.0 ≥ prah 0.95 a verdikt PROVEN sa zachová —
	// presne to potrebuje tier klasifikácia (PROVEN + critical → Tier 1).
	m4EvidenceRaw = "connection pool exhausted, max connections = 100"
	// m4ClaimGrounded — near-verbatim citácia evidencie (normalizácia = kaze).
	m4ClaimGrounded = "Connection pool exhausted, max connections = 100"
	// m4QuoteGrounded — quoted_evidence snippet claimu: 3-tokenový doslovný
	// fragment head view bázy `"connection pool exhausted, max connections = 100"`
	// → oknové ratio 1.0 ≥ 0.95 → PASS zložky 2 (requirement).
	m4QuoteGrounded = "connection pool exhausted"

	// m4SeedTs — deterministické timestampy golden riadkov (UTC). Žiadny
	// time.Now(): seed musí byť reprodukovateľný medzi behmi.
	m4SeedTs = "2026-09-13T09:00:00Z"
)

// m4T0 — deterministická kotva času subtestov. Pevná (nie time.Now()), aby
// cooldown/digest hranice boli presné a opakovateľné.
var m4T0 = time.Date(2026, 9, 13, 9, 0, 0, 0, time.UTC)

// m4FixedNow — zdroj času s PEVNOU hodnotou (žiadny pohyb počas behu). Kotva
// rozhodnutia tier enginu musí byť deterministická, inak by cooldown kotva
// závisela od reálnych hodín stroja.
func m4FixedNow(ts time.Time) func() time.Time { return func() time.Time { return ts } }

// TestM4ExitCheck — M4 exit brána (M4a). PÄŤ subtestov, poradie viazané:
// migrácia beží SPOLOČNE (jeden up-cyklus), potom každý subtest overuje jednu
// vetvu exit kontraktu nad tým istým migrovaným zásobníkom. Prvé tri shared
// zásobník po migrácii (ZÁBER A/B/C), ZÁBER D (transport-on) si zostaví vlastný
// zásobník nad tým istým DSN a doručí vlastný seednutý riadok; ZÁBER E
// (dead-letter-chain) seeduje vlastný otrávený riadok a prejde s ním celý
// pokusový strop až do dead-letteru.
func TestM4ExitCheck(t *testing.T) {
	dsn := m4DBGate(t)
	m4EnsureMigrated(t, dsn)

	env := &m4Env{root: t, dsn: dsn}

	t.Run("routing-decision", env.subRoutingDecision)
	t.Run("degraded", env.subDegraded)
	t.Run("anti-fatigue", env.subAntiFatigue)
	t.Run("transport-on", env.subTransportOn)
	t.Run("dead-letter-chain", env.subDeadLetterChain)
}

// -------------------------------------------------------------------- brána --

// m4DBGate — DSN zásobne. Vetvy: GNOT_M4_DB_DSN → externá DB (CI); docker
// dostupný → testcontainers (lokál); bez dockera + CI → t.Fatalf
// (pitfall note — brána sa nesmie tváriť zelená); bez dockera + lokál → SKIP.
// Docker sonda = goldenDBSkipReason (ten istý probe ako m2/m3/perf testy).
func m4DBGate(t *testing.T) string {
	t.Helper()

	if dsn := strings.TrimSpace(os.Getenv(m4DSNEnv)); dsn != "" {
		t.Logf("%s nastavený — externá DB, testcontainers vynechané", m4DSNEnv)
		return dsn
	}

	reason := goldenDBSkipReason(context.Background())
	if reason == "" {
		t.Log("docker daemon dostupný — lokálna cesta: testcontainers Postgres")
		return m4StartPostgres(t)
	}
	if os.Getenv("CI") != "" {
		t.Fatalf("%s nie je nastavený a docker nie je dostupný — M4 exit brána sa nesmie skipnúť (PIT-2026-0076): %s. "+
			"V CI to nastavuje postgres service kontajner (job m4-exit-check v .gitlab-ci.yml).",
			m4DSNEnv, reason)
	}
	t.Skipf("lokálny dev bez DB aj bez Dockera — M4 exit brána nemá čo merať: %s", reason)
	return "" // Fatalf/Skipf ukončujú test (runtime.Goexit); kompilátor to nevie
}

// m4StartPostgres — testcontainers vetva (kópia m2/m3, iné meno DB). Bez
// WithUsername/WithPassword → žiadny kredenčný literal v repozitári.
func m4StartPostgres(t *testing.T) string {
	t.Helper()

	image := strings.TrimSpace(os.Getenv("GNOT_TEST_POSTGRES_IMAGE"))
	if image == "" {
		image = "postgres:17.10-alpine"
	}

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	ctr, err := postgres.Run(setupCtx, image,
		postgres.WithDatabase("gnothective_m4exit_test"),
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

// m4EnsureMigrated — aplikuj migrácie na DSN (test, nie externý správca DB) a
// over DVA nezávislé pohľady na rozsah: počet up-párov na DISKU a maximum
// embed FS (store.LatestMigration). Zhoda verzie s počtom súborov je parity
// kritérium (m2:484-491 vzor) — tichý drift schémy by inak prešel neviditeľne.
//
// Páry musia sedieť (bez down_by by down→up idempotencia neplatila) a schéma
// musí dosiahnuť aspoň zmrazený rozsah requirement (m4WantMigrations).
func m4EnsureMigrated(t *testing.T, dsn string) {
	t.Helper()

	upFiles, downFiles, cerr := m4CountMigrationFiles()
	if cerr != nil {
		t.Fatalf("počet migračných súborov: %v", cerr)
	}
	if upFiles < m4WantMigrations {
		t.Errorf("up.sql súborov = %d, zmrazený rozsah vyžaduje aspoň %d (000001..000023)",
			upFiles, m4WantMigrations)
	}
	if downFiles != upFiles {
		t.Errorf("down.sql súborov = %d, up.sql = %d — migrácie musia byť v pároch", downFiles, upFiles)
	}

	applied, err := store.MigrateUp(dsn)
	if err != nil {
		t.Fatalf("store.MigrateUp: %v", err)
	}
	latest, err := store.LatestMigration()
	if err != nil {
		t.Fatalf("store.LatestMigration: %v", err)
	}
	if applied != latest {
		t.Errorf("verzia po up = %d, LatestMigration() = %d — DB nedosiahla maximum embed FS", applied, latest)
	}
	if uint(upFiles) != applied {
		t.Errorf("verzia po up = %d, up.sql súborov na disku = %d — embed FS a disk sa nezhodujú", applied, upFiles)
	}
	t.Logf("migrácie aplikované testom, schéma v%d (up.sql=%d down.sql=%d latest=%d)", applied, upFiles, downFiles, latest)
}

// m4CountMigrationFiles — spočíta up/down SQL na disku (CWD cmd/gnothective).
func m4CountMigrationFiles() (up, down int, err error) {
	entries, rerr := os.ReadDir(m4MigrationsDir)
	if rerr != nil {
		return 0, 0, rerr
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		switch {
		case strings.HasSuffix(ent.Name(), ".up.sql"):
			up++
		case strings.HasSuffix(ent.Name(), ".down.sql"):
			down++
		}
	}
	return up, down, nil
}

// ------------------------------------------------------------------ zásobník --

// m4Env — zdieľaný stav brány. root slúži na registráciu údržby zdrojov: pool
// musí prežiť všetky tri subtesty (LIFO cleanup na rodičovi).
type m4Env struct {
	root  *testing.T
	dsn   string
	stack m4Stack // shared zásobník (set v m4Assemble)
}

// m4Stack — reálny zásobník nad jedným poolom (shared všetkými subtestmi).
type m4Stack struct {
	pool  *pgxpool.Pool
	repos store.Repos
}

// waitForInvM4 — poll DB kým investigácia nedosiahne predikát alebo timeout.
// Namiesto spánku na pevný čas: manažér tiká po 10 ms, takže stačí krátke okno.
//
// Observer move: keď slučka vidí commitnutý `stalled` riadok
// s čakajúcim retry, posunie syntetický clock za NextRetryAt (Invariant #138,
// manager.go:627-630) — inak je pri zmrazenom clocku retry navždy „not due"
// a riadok ostane stuck stalled do deadline-u. Clock == nil → čistý poll
// (non-race beh sem nikdy nevojde: bez -race žiadny stall nenastane).
func waitForInvM4(t *testing.T, st m4Stack, clock *m4Clock, invID string, timeout time.Duration, pred func(state string) bool) store.Investigation {
	t.Helper()
	id, perr := store.ParseUUID(invID)
	if perr != nil {
		t.Fatalf("ParseUUID(%s): %v", invID, perr)
	}
	// Events bridge = ten istý verejný most, aký používa manažér: posledný
	// retry_scheduled nesie NextRetryAt, ktorý musí clock prekročiť.
	events := store.NewInvestigationBridge(st.pool)
	deadline := time.Now().Add(timeout)
	var last store.Investigation
	for time.Now().Before(deadline) {
		inv, gerr := st.repos.Investigations.Get(context.Background(), id)
		if gerr == nil {
			last = inv
			if pred(inv.State) {
				return inv
			}
			if clock != nil && inv.State == string(investigate.StateStalled) {
				m4AdvancePastRetry(t, events, clock, invID)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("stav investigácie %s sa nedostal do cieľa do %s (last state=%q stall_reason=%q attempt=%d)", invID, timeout, last.State, last.StallReason.String, last.Attempt)
	return store.Investigation{}
}

// m4AdvancePastRetry — observer krok nad commitnutým `stalled` riadkom
// (Invariant #138, manager.go:627-630): prečítaj POSLEDNÝ retry_scheduled event
// a posuň syntetický clock tesne za jeho NextRetryAt; ďalší 10 ms tick potom
// riadok requeueuje (retry) a nový pokus dobehne do closed.
//
// Chýbajúci event (doStall commituje prechod skôr než append) alebo už-due
// NextRetryAt = žiadny posun — slučka to zopakuje o 10 ms. Posun je vždy len
// (NextRetryAt − teraz) + jedna tick perióda, takže wall-clock budget pokusu
// sa nafúkne minimálne a non-race cesta (bez stallu) sa vôbec nemení.
func m4AdvancePastRetry(t *testing.T, events *store.InvestigationBridge, clock *m4Clock, invID string) {
	t.Helper()
	evs, lerr := events.ListAfter(context.Background(), invID, 0)
	if lerr != nil {
		return // best-effort: ďalšia iterácia skúsi znova
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].EventType != investigate.EventTypeRetryScheduled {
			continue
		}
		rp, derr := investigate.UnmarshalRetryPayload(evs[i].Payload)
		if derr != nil {
			return
		}
		delta := rp.NextRetryAt.Sub(clock.Now()) + 10*time.Millisecond
		if delta <= 0 {
			return // už due — netreba posunúť nič
		}
		clock.advance(delta)
		t.Logf("observer move (Invariant #138): stalled %s — clock posunutý o %s za NextRetryAt (next attempt=%d reason=%q)",
			invID, delta, rp.Attempt, rp.Reason)
		return
	}
}

// m4Assemble — pool → repos (montáž = main.serve vzor). Pool žije na rodičovi
// (LIFO), aby prežil všetky subtesty.
func (e *m4Env) m4Assemble(t *testing.T) m4Stack {
	t.Helper()

	setupCtx, cancel := context.WithTimeout(context.Background(), goldenEnvSetupTimeout)
	defer cancel()

	pool, err := store.NewPool(setupCtx, store.Config{
		DatabaseURL:     e.dsn,
		MaxConns:        4,
		MinConns:        1,
		ConnectTimeout:  15 * time.Second,
		ApplicationName: "gnothective-m4exit-tests",
	})
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	e.root.Cleanup(pool.Close) // LIFO na rodičovi — pool nesmie žiť kratšie ako subtesty

	st := m4Stack{pool: pool, repos: store.NewRepos(pool)}
	e.stack = st
	t.Logf("zásobník zostavený (repos nad poolom, application_name gnothective-m4exit-tests)")
	return st
}

// ------------------------------------------------------------------- sadanie --

// m4SeedCluster — investigácia má FK na problem_cluster, takže pred Triggerom
// seedneme klastrový riadok s pevným UUID. Idempotentné (Get-before-Create):
// klaster je shared FK rodič naprieč subtestmi (ten istý DSN), takže druhé
// volanie by inak spadlo na duplicate pkey.
func m4SeedCluster(t *testing.T, repos store.Repos) {
	t.Helper()
	id, err := store.ParseUUID(m4ClusterID)
	if err != nil {
		t.Fatalf("pevné cluster UUID: %v", err)
	}
	if _, gerr := repos.Clusters.Get(context.Background(), id); gerr == nil {
		return
	}
	now := time.Now().UTC()
	if cerr := repos.Clusters.Create(context.Background(), store.ProblemCluster{
		ID:        id,
		Category:  "m4-exit-check",
		CreatedAt: now,
		UpdatedAt: now,
	}); cerr != nil {
		t.Fatalf("seed cluster: %v", cerr)
	}
}

// m4SeedProblem — jedna E-02 inštancia v kope: služba m4Service (cez anchor
// `svc`), severity critical (aby tier klasifikácia siahla na Tier 1 vetvu).
// Anchors sú JSONB → musí to byť korektný JSON (store vyžaduje jsonb literal).
// Idempotentné (Get-before-Create) — shared DSN naprieč subtestmi.
func m4SeedProblem(t *testing.T, repos store.Repos, severity domain.Severity) {
	t.Helper()
	id, err := store.ParseUUID(m4ProblemID)
	if err != nil {
		t.Fatalf("pevné problem UUID: %v", err)
	}
	clusterID, err := store.ParseUUID(m4ClusterID)
	if err != nil {
		t.Fatalf("cluster UUID: %v", err)
	}
	if _, gerr := repos.Problems.Get(context.Background(), id); gerr == nil {
		return
	}
	ts := m4MustTS(t, m4SeedTs)
	anchors := fmt.Sprintf(`[{"type":"svc","value":%s}]`, strconv.Quote(m4Service))
	if cerr := repos.Problems.Create(context.Background(), store.ProblemInstance{
		ID:              id,
		Fingerprint:     "m4-exit-fp-golden",
		FirstSeen:       ts,
		LastSeen:        ts,
		RecurrenceCount: 0,
		SeverityMedian:  store.Text(string(severity)),
		State:           "active",
		Anchors:         []byte(anchors),
		LastChange:      ts,
	}); cerr != nil {
		t.Fatalf("seed problem: %v", cerr)
	}
	if cerr := repos.Clusters.AddMember(context.Background(), store.ClusterMember{
		ClusterID:         clusterID,
		ProblemInstanceID: id,
		MergedAt:          ts,
	}); cerr != nil {
		t.Fatalf("seed cluster member: %v", cerr)
	}
}

// m4SeedEvidence — E-05 riadok, ktorý golden claim cituje. raw_result je JSONB
// stĺpec: surový text (nie JSON) by padol na „invalid input syntax for type
// json" → strconv.Quote ho normalizuje na korektný JSON string literal.
// Idempotentné (pevné UUID je zároveň citeľná identita).
func m4SeedEvidence(t *testing.T, repos store.Repos, invID string) {
	t.Helper()
	evID, err := store.ParseUUID(m4EvidenceID)
	if err != nil {
		t.Fatalf("pevné evidence UUID: %v", err)
	}
	inv, err := store.ParseUUID(invID)
	if err != nil {
		t.Fatalf("investigation UUID: %v", err)
	}
	if _, gerr := repos.Evidence.Get(context.Background(), evID); gerr == nil {
		return
	}
	if cerr := repos.Evidence.Create(context.Background(), store.Evidence{
		ID:              evID,
		InvestigationID: inv,
		Tool:            "m4_exit_probe",
		Query:           "db_pool",
		Ts:              m4MustTS(t, m4SeedTs),
		RawResult:       []byte(strconv.Quote(m4EvidenceRaw)),
		ResultHash:      "m4-exit-golden-seed",
	}); cerr != nil {
		t.Fatalf("seed evidence: %v", cerr)
	}
}

// m4MustTS — parse RFC3339 timestampu golden riadku (deterministický).
func m4MustTS(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("golden seed timestamp %q: %v", s, err)
	}
	return ts
}

// m4OutboxRows — prečíta VŠETKY riadky fronty doručenia cez store API.
//
// Prečo cez DueOutbox s veľmi ďalekým oknom a nie priamym `state` dotazom:
// store nevystavuje „list all" metódu nad OutboxRepository (len DueOutbox podľa
// `next_attempt_at <= now`), a brána NESMIE obchádzať verejné API repository
// surovým SQL na čítanie toho, čo má čítať adaptér. Kotva `now` je preto
// posunutá výrazne do budúcnosti, aby okno pokrylo každý riadok bez ohľadu na
// jeho plán (vrátane riadkov plánovaných na pevnú kotvu m4T0). Zoradenie je
// dané store ORDER BY (priority ASC, created_at ASC — D2).
func m4OutboxRows(t *testing.T, st m4Stack) []store.NotificationOutbox {
	t.Helper()
	// Kotva ďaleko v budúcnosti: cieľom je VIDIEŤ každý riadok fronty, nie
	// simulovať due okno (to robí ZÁBER B vlastným čerpaním).
	rows, err := st.repos.Outbox.DueOutbox(context.Background(), time.Now().UTC().Add(365*24*time.Hour), 1000)
	if err != nil {
		t.Fatalf("outbox DueOutbox: %v", err)
	}
	return rows
}

// m4WaitForOutbox — poll DB kým fronta nedosiahne očakávaný počet riadkov alebo
// timeout. OnClosed hook beží PO commite prechodu do `closed` (manager.go:510)
// a outbox insert je SAMOSTATNÝ neskorší zápis, takže čítanie hneď po `closed`
// je race. Rovnaký poll-and-retry vzor ako waitForInvM4 — žiadny spánok na
// pevný čas, len krátke okno na dokončenie hooku.
func m4WaitForOutbox(t *testing.T, st m4Stack, want int, timeout time.Duration) []store.NotificationOutbox {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last []store.NotificationOutbox
	for time.Now().Before(deadline) {
		last = m4OutboxRows(t, st)
		if len(last) >= want {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fronta doručenia nedosiahla %d riadkov do %s (má %d) — OnClosed hook "+
		"rozhodnutie neperzistoval (AC2)", want, timeout, len(last))
	return nil
}

// m4OutboxSnapshot — rozpad fronty podľa `state` (priamy dotaz, aby snapshot
// videl aj riadky mimo due okna; zámerne NIE je odvodený z DueOutbox).
// `deadLetter` (review finding) je terminal stav po strope pokusov — bez
// neho by ZÁBER B nevidel, kam sa riadky bez transportu prepadli.
type m4OutboxSnapshot struct {
	pending    int
	delivered  int
	failed     int
	deadLetter int
	total      int
}

func m4SnapshotOutbox(t *testing.T, st m4Stack) m4OutboxSnapshot {
	t.Helper()
	const q = `SELECT state, count(*) FROM notification_outbox GROUP BY state`
	rows, err := st.pool.Query(context.Background(), q)
	if err != nil {
		t.Fatalf("outbox snapshot: %v", err)
	}
	defer rows.Close()

	var snap m4OutboxSnapshot
	for rows.Next() {
		var state string
		var n int
		if serr := rows.Scan(&state, &n); serr != nil {
			t.Fatalf("outbox snapshot scan: %v", serr)
		}
		switch state {
		case store.OutboxStatePending:
			snap.pending = n
		case store.OutboxStateDelivered:
			snap.delivered = n
		case store.OutboxStateFailed:
			snap.failed = n
		case store.OutboxStateDeadLetter:
			snap.deadLetter = n
		}
		snap.total += n
	}
	if rerr := rows.Err(); rerr != nil {
		t.Fatalf("outbox snapshot iter: %v", rerr)
	}
	return snap
}

// m4OutboxRowView — priamy pohľad na JEDEN riadok fronty: stav, počet pokusov
// a terminálne polia (review finding). Súčty zo snapshotu nevidia, ČI a KEDY
// konkrétny riadok prepadol — AK-1 potrebuje oboje.
type m4OutboxRowView struct {
	state          string
	attempts       int32
	deadLetteredAt pgtype.Timestamptz
	lastError      string
}

// m4OutboxRowByRecipient — posledný riadok fronty, ktorého recipients nesú
// podreťazec (rovnaký priamy SQL pohľad ako m4SnapshotOutbox/m4CountOutboxRowsState).
func m4OutboxRowByRecipient(t *testing.T, st m4Stack, recipientSub string) m4OutboxRowView {
	t.Helper()
	const q = `SELECT state, attempts, dead_lettered_at, last_error
	             FROM notification_outbox
	            WHERE recipients::text LIKE $1
	            ORDER BY created_at DESC
	            LIMIT 1`
	var v m4OutboxRowView
	if err := st.pool.QueryRow(context.Background(), q, "%"+recipientSub+"%").Scan(
		&v.state, &v.attempts, &v.deadLetteredAt, &v.lastError); err != nil {
		t.Fatalf("outbox riadok pre príjemcu %q: %v", recipientSub, err)
	}
	return v
}

// m4Contains — členstvo v zozname príjemcov (case-sensitive: e-mail kontakty).
func m4Contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------ skriptovaný LLM --

// m4ScriptedLLM — falošný agentloop.LLMClient: vracia predpripravené odpovede
// v poradí (deterministický skript leadovej slučky). JEDINÁ fake komponenta
// spolu s m4StubTool — offline nevyhnutná náhrada živého LiteLLM (apko image
// nemá gcc a živý model v CI bráne nedostupný).
//
// Per-attempt replay: auto-retry po stalle je NOVÝ beh tej istej
// investigácie, ktorý začína od začiatku skriptu — bez replayu by druhé kolo
// narazilo na vyčerpaný index a vyrobilo llm_unavailable (sebenaplňujúca
// slučka retry → exhaustion → stall → retry). Strážca „neočakávaný call"
// ostáva platný V RÁMCI pokusu: replay resetuje index len pri ZMENE Attempt,
// takže nadbytočný call v tom istom pokuse stále zlyhá (na rozdiel od
// cyklického modulo, ktoré by tichý nadbytok skrylo).
type m4ScriptedLLM struct {
	mu   sync.Mutex
	i    int
	resp []m4Resp
	// attempt — pokus, pre ktorý je index i platný (0 = ešte nič nebežalo).
	attempt int
}

// beginAttempt — reset skriptu na začiatok pri NOVOM pokuse.
// Volá ho m4Executor.Run z ExecutionInput.Attempt. Prvý pokus (1) je pre
// čerstvú inštanciu no-op (i = 0), takže happy-path sekvenovanie sa nemení.
func (l *m4ScriptedLLM) beginAttempt(attempt int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if attempt == l.attempt {
		return
	}
	l.attempt = attempt
	l.i = 0
}

type m4Resp struct {
	content string
	err     error
}

func (l *m4ScriptedLLM) Complete(_ context.Context, _ agentloop.LLMRequest) (agentloop.LLMResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.i >= len(l.resp) {
		return agentloop.LLMResponse{}, fmt.Errorf("m4 scripted LLM: neočakávaný call %d (script vyčerpaný)", l.i)
	}
	r := l.resp[l.i]
	l.i++
	if r.err != nil {
		return agentloop.LLMResponse{}, r.err
	}
	return agentloop.LLMResponse{Content: r.content}, nil
}

func (l *m4ScriptedLLM) CompleteWithFallback(ctx context.Context, _ []string, req agentloop.LLMRequest, _ func(string, string, string)) (agentloop.LLMResponse, string, error) {
	resp, err := l.Complete(ctx, req) // ctx sa predáva ďalej: scripted klient nemá I/O, ale kontext sa nesmie zahodiť
	return resp, "", err
}

// m4StubTool — falošný agentloop.ToolRunner: vráti pevný textový výsledok
// (leadova slučka ho uloží ako reálnu evidenciu cez EvidenceRecorder adaptér).
type m4StubTool struct{ result string }

func (t m4StubTool) Run(_ context.Context, _ string, _ map[string]any) (string, error) {
	return t.result, nil
}

// m4Executor — investigate.Executor, ktorý zloží REÁLNY agentloop.AgentLoop nad
// reálnymi store adaptérmi (EvidenceRecorder/ReportSink), ale s injektovaným
// falošným LLM + falošným ToolRunner (offline seam, rovnaký vzor ako m3).
// ReportSink (Save) beží skutočný → citation gate sa vykoná nad reálnou
// evidenciou a verdikt PROVEN sa zachová (grounded claim).
type m4Executor struct {
	repos       store.Repos
	llm         agentloop.LLMClient
	tools       agentloop.ToolRunner
	log         investigate.Logger
	now         func() time.Time
	verifyChain modelconfig.Chain // prázdna → quorum verifier skip (behavior)
}

func (e *m4Executor) Run(ctx context.Context, in investigate.ExecutionInput) investigate.ExecutionOutcome {
	// Per-attempt replay skriptu: nový pokus (retry po stalle) je
	// nový beh tej istej investigácie — skript sa prehrá od začiatku. Je to
	// voliteľný seam: iný LLMClient (bez beginAttempt) sa nedotkne.
	if s, ok := e.llm.(interface{ beginAttempt(int) }); ok {
		s.beginAttempt(in.Attempt)
	}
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

var _ investigate.Executor = (*m4Executor)(nil)

// m4FinalReportJSON — finálny report ako JSON pre leadov skript (action=
// final_report): root_cause PROVEN + jeden claim citujúci pevnú evidenciu.
// quoted_evidence (requirement): claim nesie doslovný fragment citovanej
// evidencie — neznesie ho vynechať, inak gate claim odmietne (excerpt_mismatch).
func m4FinalReportJSON() string {
	claim := fmt.Sprintf(`{"text":%s,"evidence_ids":[%s],"quoted_evidence":[%s]}`,
		strconv.Quote(m4ClaimGrounded), strconv.Quote(m4EvidenceID), strconv.Quote(m4QuoteGrounded))
	report := `{"status":"PROVEN","statement":"connection pool exhausted","confidence":0.9}`
	return `{"action":"final_report","final_report":{"root_cause":` + report +
		`,"claims":[` + claim + `]}}`
}

// m4Manager — zloží investigate.Manager nad reálny store bridge + daný
// Executor. StallClassifier = DefaultStallClassifier, DLQSink = reálny store
// adaptér, Jitter = 0 (deterministické due bez spánkov), Logger = discard.
func (e *m4Env) m4Manager(clock *m4Clock, exec investigate.Executor) *investigate.Manager {
	return investigate.NewManager(investigate.Options{
		Investigations:  store.NewInvestigationBridge(e.stack.pool),
		Events:          store.NewInvestigationBridge(e.stack.pool),
		Executor:        exec,
		StallClassifier: investigate.DefaultStallClassifier{},
		Now:             clock.Now,
		Jitter:          func() float64 { return 0 },
		Logger:          invLogger{log: discardLogger()},
		DLQSink:         &dlqSinkAdapter{repo: e.stack.repos.DeadLetters},
		TickerInterval:  10 * time.Millisecond,
	})
}

// m4Clock — deterministické now() pre stavový stroj (retry backoff bez spánku).
// Štart = reálny „teraz" (nie pevný historický čas): agentloop.Run odvodzuje
// tool-call wall deadline ako context.WithDeadline proti SKUTOČNÉMU času, takže
// pevný minulý štart by dal už-expirovaný toolCtx.
type m4Clock struct {
	mu sync.Mutex
	t  time.Time
}

func newM4Clock() *m4Clock { return &m4Clock{t: time.Now().UTC()} }

func (c *m4Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// advance — posun syntetického času vpred (observer move; Invariant #138,
// manager.go:627-630). Test je EXTERNÝ pozorovateľ: vidí commitnutý `stalled`
// riadok a smie posunúť clock za NextRetryAt, aby ďalší 10 ms tick requeueol.
// Bez posunu je pri zmrazenom clocku retry navždy „not due" (stalledReadiness)
// a riadok ostane stuck stalled — presne pád race-tags.
func (c *m4Clock) advance(d time.Duration) {
	if d <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// noopExecutorM4 — Executor pre fázu Trigger (new→queued); exekúcia až v subteste.
type noopExecutorM4 struct{}

func (noopExecutorM4) Run(context.Context, investigate.ExecutionInput) investigate.ExecutionOutcome {
	return investigate.ExecutionOutcome{}
}

var _ investigate.Executor = (*noopExecutorM4)(nil)

// ------------------------------------------------------------------- ZÁBER A --

// subRoutingDecision — AC2: uzavretá investigácia → rules match → tier
// rozhodnutie EMITUJE → riadok fronty doručenia je perzistovaný v stave
// ready-to-deliver. Toto je kontrakt „routing decision persisted": výsledok
// rozhodnutia NIE JE samostatný stĺpec (RoutingDecision je in-memory view),
// jeho OUTCOME je riadok fronty so svojím tierom, príjemcami a obsahom.
//
// Cesta je PRODUKTNÁ: investigate.Manager (golden flow new→…→closed so
// skriptovaným LLM) → notifyOnClosed (hook) → notifyPayloadLoader (reálny
// store) → notify.Gate (core, čistá) → applyTierDecision → insertOutbox →
// store.InsertOutbox (000023). Jediné fake komponenty sú LLM a ToolRunner
// (offline nevyhnutné); všetko ostatné je reálne.
func (e *m4Env) subRoutingDecision(t *testing.T) {
	st := e.m4Assemble(t)

	m4SeedCluster(t, st.repos)
	m4SeedProblem(t, st.repos, domain.SeverityCritical)

	clock := newM4Clock()
	mgr := e.m4Manager(clock, &noopExecutorM4{})
	created, terr := mgr.Trigger(context.Background(), m4ClusterID)
	if terr != nil {
		t.Fatalf("Trigger: %v", terr)
	}
	m4SeedEvidence(t, st.repos, created.ID)

	// Lead skript: plan → tool_call (reálna evidencia) → finding → finálny
	// report s grounded claimom (citation gate PASS → PROVEN zachovaný).
	llm := &m4ScriptedLLM{resp: []m4Resp{
		{content: `{"action":"plan"}`},
		{content: `{"action":"tool_call","tool":"m4_exit_probe","args":{"query":"db_pool"}}`},
		{content: `{"action":"finding","finding":"db connection pool exhausted"}`},
		{content: m4FinalReportJSON()},
	}}
	exec := &m4Executor{
		repos: st.repos,
		llm:   llm,
		tools: m4StubTool{result: m4EvidenceRaw},
		log:   invLogger{log: discardLogger()},
		now:   clock.Now,
	}
	// Manager s REÁLNYM executorom + OnClosed hook = produkčná notifikačná cesta.
	runMgr := investigate.NewManager(investigate.Options{
		Investigations:  store.NewInvestigationBridge(st.pool),
		Events:          store.NewInvestigationBridge(st.pool),
		Executor:        exec,
		StallClassifier: investigate.DefaultStallClassifier{},
		Now:             clock.Now,
		Jitter:          func() float64 { return 0 },
		Logger:          invLogger{log: discardLogger()},
		DLQSink:         &dlqSinkAdapter{repo: st.repos.DeadLetters},
		TickerInterval:  10 * time.Millisecond,
		OnClosed: notifyOnClosed(notifyLoader(st.repos), nilDispatcherWithRules(),
			buildM4TierWiring(st.repos, m4Recipient, m4Service, m4FixedNow(m4T0)),
			invLogger{log: discardLogger()}),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runMgr.Run(ctx) }()
	defer func() { cancel(); <-done }()

	// Deadline škálovaný pre -race: 5 s → 30 s pod detektorom
	// non-race ostáva 5 s (m4DeadlineScale = 1). Pipeline 3542 / job 34440
	// padol na 5 s okne pod race + contention runnera, nie na logike.
	// Clock ide do čakania: pri tranzientnom stalle pod -race ho
	// observer posunie za NextRetryAt — deadline scaling sám o sebe nestihol
	// (pipeline 3553 padol aj s 30 s), lebo frozen clock držal retry navždy not-due.
	waitForInvM4(t, st, clock, created.ID, 5*time.Second*m4DeadlineScale, func(state string) bool {
		return state == string(investigate.StateClosed)
	})

	// OnClosed hook (a s ním rozhodnutie tieru + outbox insert) beží PO commite
	// prechodu do `closed`, preto sa na riadok čaká — čítanie hneď po `closed`
	// by bolo race medzi dvoma nezávislými commitmi (rovnaká úvaha ako
	// m3WaitForDLQ).
	// Rovnaká škála ako waitForInvM4 vyššie — hook beží pod tým
	// istým race + contention režimom.
	rows := m4WaitForOutbox(t, st, 1, 5*time.Second*m4DeadlineScale)
	if len(rows) == 0 {
		t.Fatalf("po closed prechode NEEXISTUJE žiaden riadok fronty doručenia — " +
			"rozhodnutie tieru sa neperzistovalo (AC2: routing decision must be persisted)")
	}
	row := rows[0]

	// Tier musí byť z ohraničenej množiny (CHECK v 000023) a pri PROVEN +
	// critical musí ísť o Tier 1 (F-502:195) — ak by bola klasifikácia iná,
	// brána by tvrdila niečo, čo kontrakt nehovorí.
	if row.Tier != notify.Tier1 {
		t.Errorf("tier riadku = %q, očakávame %q (PROVEN + severity critical → Tier 1)", row.Tier, notify.Tier1)
	}
	if row.Priority != notify.OutboxPriorityTier1 {
		t.Errorf("priority = %d, očakávame %d (OutboxPriority(tier1) — P1 prvé)", row.Priority, notify.OutboxPriorityTier1)
	}

	// Ready-to-deliver (M4a): riadok čaká, nič neodišlo, žiadny pokus.
	if row.State != store.OutboxStatePending {
		t.Errorf("state = %q, očakávame %q (ready-to-deliver, M4a transport nil)", row.State, store.OutboxStatePending)
	}
	if row.Attempts != 0 {
		t.Errorf("attempts = %d, očakávame 0 (prvý pokus ešte neprebehol)", row.Attempts)
	}

	// Obsah musí byť naplnený (BuildContent): predmet aj telo nesú verdict.
	if strings.TrimSpace(row.Subject) == "" {
		t.Errorf("subject je prázdny — obsah notifikácie sa neposkladal (D7)")
	}
	if strings.TrimSpace(row.Body) == "" {
		t.Errorf("body je prázdne — obsah notifikácie sa neposkladal (D7)")
	}

	// Príjemcovia: authority matrix dáva AI recipienta (m4Recipient) — riadok
	// musí niesť práve tento kontakt. Prázdni príjemcovia = notifikácia bez
	// príjemcu, čo je pri matchnutom emit chyba konfigurácie, nie detail.
	if !m4Contains(row.Recipients, m4Recipient) {
		t.Errorf("recipients = %v, očakávame medzi nimi %q (authority matrix)", row.Recipients, m4Recipient)
	}

	// Plán ďalšieho pokusu: prvý pokus je okamžitý (NextAttemptAt = CreatedAt),
	// takže nesmie byť nulový.
	if row.NextAttemptAt.IsZero() {
		t.Errorf("next_attempt_at je nulové — riadok nemá plán pokusu (D3)")
	}

	// Hĺbka fronty (gnothective_outbox_depth producer) musí sedieť s pending
	// stavom — priamy dôkaz, že riadok je viditeľný pre drain aj pre healthz.
	depth, derr := st.repos.Outbox.OutboxDepth(context.Background())
	if derr != nil {
		t.Fatalf("OutboxDepth: %v", derr)
	}
	if depth != 1 {
		t.Errorf("OutboxDepth = %d, očakávame 1 (jeden pending riadok)", depth)
	}

	t.Logf("ZÁBER A routing-decision: closed → tier=%s priority=%d state=%s attempts=%d "+
		"recipients=%v subject=%q depth=%d (rozhodnutie perzistované ako riadok fronty)",
		row.Tier, row.Priority, row.State, row.Attempts, row.Recipients, row.Subject, depth)
}

// buildM4TierWiring — zloží notifyTierWiring nad reálnym store s injektovaným
// časom (kotva rozhodnutia). Montuje tie isté seamy ako produkčný
// buildTierWiring (state/feedback/median/reports/outbox/authority), takže
// rozhodnutie sa počíta nad reálnou históriou a riadok fronty zapisuje reálny
// adaptér — žiadny fake v rozhodovacej ceste.
//
// `now` je `func() time.Time` (rovnaký tvar ako produkčná montáž), aby sa
// injektovaný čas nastavil aj pre zápis stavu kopy (freshState kotva).
func buildM4TierWiring(repos store.Repos, recipient, service string, now func() time.Time) notifyTierWiring {
	authority := notify.AuthorityConfig{
		AIRecipients:  []string{recipient},
		AIServices:    []string{service},
		ServiceOwners: map[string]string{service: recipient},
	}
	return notifyTierWiring{
		state:     tierStateAdapter{repo: repos.TierState},
		feedback:  feedbackAdapter{repo: repos.Feedback},
		median:    systemSeverityMedian(repos.Clusters, repos.Problems),
		reports:   repos.Reports,
		fastPath:  false,
		outbox:    outboxInsertAdapter{repo: repos.Outbox},
		authority: authority,
		now:       now,
	}
}

// ------------------------------------------------------------------- ZÁBER B --

// subDegraded — AC3 (GPT S-14) + AK-1 (review finding): M4a produkčný design
// = transport NIL. Od review finding (D1) je nil Delivery ZLYHANÝ POKUS, nie no-op
//   - taken>0 (riadok sa naozaj čítal — tichý no-op je defect, nie stav),
//   - attempts rastie o 1 za kolo a pod stropom riadok ostáva pending
//     s last_error = ErrOutboxNoTransport (nález pre operátora, nie strata),
//   - na strope N=5 → state=dead_letter + dead_lettered_at (TERMINÁLNY stav,
//     nikdy „donekonečna pending" — presne defect, ktorý issue reportuje),
//   - total sa NEMENÍ (žiadna strata riadku), pending = 0 a dead_letter počet
//     sedí s repo čítaním (OutboxDeadLetterCount) aj s hĺbkou fronty.
//
// Beh je ZELENÝ — degradovaný stav je plnohodnotný stav, nie výnimka.
func (e *m4Env) subDegraded(t *testing.T) {
	st := e.m4Assemble(t)

	before := m4SnapshotOutbox(t, st)
	if before.pending == 0 {
		t.Fatalf("pred degradovaným čerpaním nie je žiaden pending riadok — " +
			"ZÁBER A sa nedokončil, degradovanú vetvu nie je čo merať")
	}

	// Produkčná montáž: transport = NIL (M4a). Sink je REÁLNY store adaptér,
	// takže zlyhaný pokus prichádza z dokumentovanej core vetvy, nie z faku.
	const maxAttempts = notify.OutboxMaxAttemptsDefault
	sink := outboxSinkAdapter{repo: st.repos.Outbox, lease: config.DefaultNotifyOutboxLease}

	now := m4T0
	deadLettered := 0
	var row m4OutboxRowView
	for round := int32(1); round <= maxAttempts; round++ {
		res, err := notify.DrainOnce(context.Background(), notify.OutboxDeps{
			Sink:     sink,
			Delivery: nil, // M4a: transport nie je namontovaný → pokus sa počíta ako zlyhaný
			Now:      now,
			Limit:    50,
			// Explicitný strop: brána drží N=5 ako kontrakt (issue „napr. 5"),
			// nie ako náhodu defaultu.
			MaxAttempts: maxAttempts,
		})
		if err != nil {
			t.Fatalf("kolo %d: degradované čerpanie s nil transportom vrátilo chybu: %v "+
				"(D1: nil Delivery je zlyhaný pokus, nie error)", round, err)
		}
		if res.Taken != 1 {
			t.Fatalf("kolo %d: taken=%d, očakávame 1 (jediný pending riadok fronty) — "+
				"nil transport sa nesmie prejaviť ako no-op", round, res.Taken)
		}
		if res.Delivered != 0 {
			t.Fatalf("kolo %d: delivered=%d, očakávame 0 (nil transport NEMÔŽE doručiť)", round, res.Delivered)
		}

		row = m4OutboxRowByRecipient(t, st, m4Recipient)
		if got := row.lastError; got != notify.ErrOutboxNoTransport.Error() {
			t.Errorf("kolo %d: last_error = %q, očakávame %q (transport nie je namontovaný)",
				round, got, notify.ErrOutboxNoTransport.Error())
		}
		if got := row.attempts; got != round {
			t.Errorf("kolo %d: attempts = %d, očakávame %d (každé kolo = jeden zlyhaný pokus)",
				round, got, round)
		}

		if round < maxAttempts {
			if res.Failed != 1 || res.DeadLettered != 0 {
				t.Errorf("kolo %d: výsledok = %+v, očakávame 1 failed / 0 dead-lettered (pod stropom)",
					round, res)
			}
			if row.state != store.OutboxStatePending {
				t.Fatalf("kolo %d: state = %q, očakávame %q (pod stropom riadok ostáva vo fronte)",
					round, row.state, store.OutboxStatePending)
			}
			if row.deadLetteredAt.Valid {
				t.Errorf("kolo %d: dead_lettered_at je nastavené pred stropom pokusov", round)
			}
			// Backoff sa reálne uplatňuje: ďalšie kolo ide až po ňom.
			now = now.Add(notify.NextAttemptDelay(int(round)))
			continue
		}

		// Strop dosiahnutý: terminálny dead-letter (AK-1).
		if res.DeadLettered != 1 || res.Failed != 0 {
			t.Fatalf("strop: výsledok = %+v, očakávame 1 dead-lettered / 0 failed", res)
		}
		if row.state != store.OutboxStateDeadLetter {
			t.Fatalf("strop: state = %q, očakávame %q (AK-1: po N pokusoch dead-letter, nie donekonečna pending)",
				row.state, store.OutboxStateDeadLetter)
		}
		if !row.deadLetteredAt.Valid {
			t.Error("strop: dead_lettered_at nie je nastavené — operátor nevie, kedy riadok prepadol")
		}
		deadLettered++
	}

	after := m4SnapshotOutbox(t, st)
	if after.total != before.total {
		t.Errorf("počet riadkov fronty sa zmenil (%d → %d) — degradovaný beh nesmie stratiť frontu",
			before.total, after.total)
	}
	if after.deadLetter != before.pending || deadLettered != 1 {
		t.Errorf("dead_letter riadkov = %d (prechodov = %d), očakávame %d (celá pôvodná fronta)",
			after.deadLetter, deadLettered, before.pending)
	}
	if after.pending != 0 {
		t.Errorf("pending riadkov = %d, očakávame 0 — nič nesmie ostať pending donekonečna (AK-1)",
			after.pending)
	}
	if after.delivered != 0 || after.failed != 0 {
		t.Errorf("delivered=%d failed=%d, očakávame 0/0 (nil transport nemôže doručiť ani trvalo zlyhať)",
			after.delivered, after.failed)
	}

	// Hĺbka fronty a fyzický počet pending riadkov sa musia zhodovať — inak by
	// healthz/gauge hlásil niečo iné, než je v tabuľke.
	depth, derr := st.repos.Outbox.OutboxDepth(context.Background())
	if derr != nil {
		t.Fatalf("OutboxDepth: %v", derr)
	}
	if depth != after.pending {
		t.Errorf("OutboxDepth = %d, pending riadkov v tabuľke = %d — gauge a realita sa rozchádzajú",
			depth, after.pending)
	}
	// Dead-letter počet je čitateľný aj repo cestou, ktorou ho číta /healthz
	// (D6, AK-2) — inak by admin karta aj banner mali iné číslo než tabuľka.
	dl, dlerr := st.repos.Outbox.OutboxDeadLetterCount(context.Background())
	if dlerr != nil {
		t.Fatalf("OutboxDeadLetterCount: %v", dlerr)
	}
	if dl != after.deadLetter {
		t.Errorf("OutboxDeadLetterCount = %d, dead_letter riadkov v tabuľke = %d", dl, after.deadLetter)
	}

	t.Logf("ZÁBER B degraded: nil transport → %d zlyhaných pokusov na riadok, strop N=%d ⇒ "+
		"state=%s dead_lettered_at=%v, fronta pending %d → %d, dead_letter=%d, "+
		"delivered=%d failed=%d depth=%d — pipeline GREEN (degradovaný stav = plnohodnotný stav)",
		maxAttempts, maxAttempts, row.state, row.deadLetteredAt.Time, before.pending, after.pending,
		after.deadLetter, after.delivered, after.failed, depth)
}

// ------------------------------------------------------------------- ZÁBER C --

// subAntiFatigue — AC4: tri hranice anti-fatigue vrstvy s FIXNÝM časom.
// Rozhodovacia vrstva je čistá (žiadny time.Now v core) — história aj čas sú
// vstupy, preto sa okno 1 h overuje injektovaným `Now`, nie čakaním.
//
// Opakuje presnú hranicu z tier_test.go (30 min → suppressed, 61 min →
// emitted) a dopĺňa raz-per-verdict + digest okno, aby brána pokryla VŠETKY
// tri rodiny Result* hodnôt, ktoré anti-fatigue produkuje.
func (e *m4Env) subAntiFatigue(t *testing.T) {
	lastSent := m4T0

	// (1) Tier 1 cooldown: 30 min po poslednom sende → suppressed_cooldown.
	cool := notify.TierInput{
		Ctx:            m4TierContext(),
		State:          notify.TierState{LastSentAt: lastSent, LastSeverityMedian: string(domain.SeverityCritical)},
		SeverityMedian: string(domain.SeverityCritical),
		Now:            lastSent.Add(30 * time.Minute),
		TodayKey:       m4DigestDay,
	}
	got := notify.Gate(cool)
	if got.Tier != notify.Tier1 {
		t.Errorf("cooldown vstup: tier = %q, očakávame %q (klasifikácia pred gate)", got.Tier, notify.Tier1)
	}
	if got.Result != notify.ResultSuppressedCooldown {
		t.Errorf("30 min po LastSentAt: result = %q, očakávame %q (Tier1Cooldown=%s)",
			got.Result, notify.ResultSuppressedCooldown, notify.Tier1Cooldown)
	}

	// (2) Tier 1 cooldown: 61 min po poslednom sende → emitted (okno vypršalo).
	open := cool
	open.Now = lastSent.Add(61 * time.Minute)
	gotOpen := notify.Gate(open)
	if gotOpen.Result != notify.ResultEmitted {
		t.Errorf("61 min po LastSentAt: result = %q, očakávame %q (okno [fire, fire+1h) vypršalo)",
			gotOpen.Result, notify.ResultEmitted)
	}

	// (3) Tier 2 raz-per-verdict: rovnaký NEprázdny verdict bez reopen → suppressed.
	once := notify.TierInput{
		Ctx:      m4TierContextUnresolved(),
		State:    notify.TierState{LastVerdict: domain.RootCauseUnresolved},
		Now:      lastSent.Add(time.Hour),
		TodayKey: m4DigestDay,
	}
	gotOnce := notify.Gate(once)
	if gotOnce.Tier != notify.Tier2 {
		t.Errorf("raz-per-verdict vstup: tier = %q, očakávame %q", gotOnce.Tier, notify.Tier2)
	}
	if gotOnce.Result != notify.ResultSuppressedOncePerVerdict {
		t.Errorf("rovnaký verdict bez reopen: result = %q, očakávame %q",
			gotOnce.Result, notify.ResultSuppressedOncePerVerdict)
	}

	// (4) Digest okno: TodayKey == LastDigestDay → suppressed_digest. Diskriminátor
	// je kalendárny deň v Europe/Bratislava (kľúč dodáva cmd, core ho len porovná).
	dig := notify.TierInput{
		Ctx:      m4TierContextLow(),
		Now:      lastSent.Add(time.Hour),
		TodayKey: m4DigestDay,
		State:    notify.TierState{LastDigestDay: m4DigestDay},
	}
	gotDig := notify.Gate(dig)
	if gotDig.Tier != notify.TierDigest {
		t.Errorf("digest vstup: tier = %q, očakávame %q (severity < high → digest)", gotDig.Tier, notify.TierDigest)
	}
	if gotDig.Result != notify.ResultSuppressedDigest {
		t.Errorf("duplicitný digest v ten deň: result = %q, očakávame %q",
			gotDig.Result, notify.ResultSuppressedDigest)
	}

	t.Logf("ZÁBER C anti-fatigue: cooldown 30min=%s / 61min=%s, once-per-verdict=%s, digest=%s "+
		"(fixný čas, žiadny spánok)",
		got.Result, gotOpen.Result, gotOnce.Result, gotDig.Result)
}

// ------------------------------------------------------------------- ZÁBER D --

// m4SMTPStub — minimálny in-process SMTP relay pre ZÁBER D (transport-on).
// net.Listen 127.0.0.1:0 + accept goroutine; každé spojenie hrá fixný dialóg
// (220 greeting → EHLO 250 → MAIL 250 → RCPT 250 → DATA 354…payload…250 →
// QUIT 221). Prijaté príkazy loguje pod mutexom pre asercie („EHLO+RCPT+DATA
// doručené so správnym príjemcom/subjectom"). -race čistý: spojenia zatvorené
// v Cleanup, accept goroutine ukončený cez acceptDone.
type m4SMTPStub struct {
	ln         net.Listener
	addr       string
	acceptDone chan struct{}

	mu       sync.Mutex
	commands []string
	conns    []net.Conn
	accepts  int
}

func newM4SMTPStub(t *testing.T) *m4SMTPStub {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("SMTP listen: %v", err)
	}
	s := &m4SMTPStub{ln: ln, addr: ln.Addr().String(), acceptDone: make(chan struct{})}
	go s.acceptLoop()
	t.Cleanup(s.close)
	return s
}

func (s *m4SMTPStub) acceptLoop() {
	defer close(s.acceptDone)
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return // listener closed (Cleanup)
		}
		s.mu.Lock()
		s.accepts++
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		go s.serve(conn)
	}
}

func (s *m4SMTPStub) serve(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	_, _ = io.WriteString(conn, "220 mailer.example.com ESMTP gnothective\r\n")
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		s.record(line)
		upper := strings.ToUpper(strings.TrimRight(line, "\r\n"))
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			_, _ = io.WriteString(conn, "250-mailer.example.com\r\n250 OK\r\n")
		case strings.HasPrefix(upper, "HELO"):
			_, _ = io.WriteString(conn, "250 mailer.example.com\r\n")
		case strings.HasPrefix(upper, "MAIL"):
			_, _ = io.WriteString(conn, "250 Sender ok\r\n")
		case strings.HasPrefix(upper, "RCPT"):
			_, _ = io.WriteString(conn, "250 Recipient ok\r\n")
		case strings.HasPrefix(upper, "DATA"):
			_, _ = io.WriteString(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
			s.readData(br, conn)
		case strings.HasPrefix(upper, "QUIT"):
			_, _ = io.WriteString(conn, "221 Bye\r\n")
			return
		case strings.HasPrefix(upper, "RSET"):
			_, _ = io.WriteString(conn, "250 OK\r\n")
		default:
			_, _ = io.WriteString(conn, "500 unrecognized\r\n")
		}
	}
}

func (s *m4SMTPStub) readData(br *bufio.Reader, conn net.Conn) {
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		s.record("DATA " + line)
		if strings.TrimRight(line, "\r\n") == "." {
			_, _ = io.WriteString(conn, "250 Message accepted\r\n")
			return
		}
	}
}

func (s *m4SMTPStub) record(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, strings.TrimRight(line, "\r\n"))
}

func (s *m4SMTPStub) close() {
	_ = s.ln.Close()
	<-s.acceptDone
	s.mu.Lock()
	conns := s.conns
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close() // vynúti exit serve goroutine (žiadny leak)
	}
}

func (s *m4SMTPStub) hasCommand(prefix string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	up := strings.ToUpper(prefix)
	for _, c := range s.commands {
		if strings.HasPrefix(strings.ToUpper(c), up) {
			return true
		}
	}
	return false
}

func (s *m4SMTPStub) containsCommand(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	up := strings.ToUpper(sub)
	for _, c := range s.commands {
		if strings.Contains(strings.ToUpper(c), up) {
			return true
		}
	}
	return false
}

// m4SMTPPort — extrahuj port z listener adresy (127.0.0.1:port → port).
func m4SMTPPort(t *testing.T, addr string) int {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", portStr, err)
	}
	return port
}

// m4CountOutboxRowsState — spočíta riadky fronty v danom stave, ktorých
// recipients pole obsahuje podreťazec (priamy SQL pohľad, m4SnapshotOutbox
// vzor nad st.pool). Overuje konkrétny doručený riadok, nie len súčet stavu.
func m4CountOutboxRowsState(t *testing.T, st m4Stack, state, recipientSub string) int {
	t.Helper()
	const q = `SELECT count(*) FROM notification_outbox WHERE state = $1 AND recipients::text LIKE $2`
	var n int
	if err := st.pool.QueryRow(context.Background(), q, state, "%"+recipientSub+"%").Scan(&n); err != nil {
		t.Fatalf("count outbox state %q: %v", state, err)
	}
	return n
}

// subTransportOn — AC2 doručenie: transport ZAPNUTÝ → seednutý
// tier1 riadok (@example.com príjemca) sa doručí cez reálny SMTP dialóg a fronta
// sa vyprázdni. Na rozdiel od ZÁBER A/B (transport nil) tu DrainOnce s reálnym
// DeliverySeamom riadok označí delivered.
//
// Seed: rovnaká perzistenčná cesta ako ZÁBER A (store.InsertOutbox cez
// outboxInsertAdapter) — len s @example.com príjemcom, aby reálny transport
// doručil (nie aby spadol na validácii príjemcu ako „operator-a" z authority
// matice). ZÁBER A riadok je po ZÁBER B už TERMINÁLNY dead_letter (nil transport
// → strop pokusov, review finding), takže ho claim nevyberie a v tomto
// čerpaní sa doručuje len seednutý @example.com riadok — fronta ostáva prázdna.
func (e *m4Env) subTransportOn(t *testing.T) {
	st := e.m4Assemble(t)

	// In-process SMTP listener — reálny transport posiela SEM (nie na env/relay).
	srv := newM4SMTPStub(t)

	// Reálny transport (nie env/config): NewSmtpTransport priamo na listener.
	// Allowlist musí byť uvedený (D1: prázdny = fail-closed) —
	// seednutý príjemca je z example.com (RFC 2606 testovacia hodnota).
	tr, err := notify.NewSmtpTransport(notify.SmtpConfig{
		Host:           "127.0.0.1",
		Port:           m4SMTPPort(t, srv.addr),
		From:           "gnothective.alert@example.com",
		StartTLS:       "auto",
		AllowedDomains: []string{"example.com"},
	})
	if err != nil {
		t.Fatalf("NewSmtpTransport: %v", err)
	}

	// Seed jedného tier1 pending riadku — tá istá store.InsertOutbox cesta,
	// ktorú používa ZÁBER A (outboxInsertAdapter → InsertOutbox), len s
	// @example.com príjemcom, subjectom a telom pre overenie v listeneri.
	const (
		toRecipient = "operator-a@example.com"
		toSubject   = "T-503b transport-on: pool exhausted"
		toBody      = "Golden transport-on telo: connection pool exhausted, max connections = 100"
	)
	seedAt := m4T0
	if _, ierr := st.repos.Outbox.InsertOutbox(context.Background(), store.OutboxRecord{
		CreatedAt:     seedAt,
		Tier:          notify.Tier1,
		Priority:      notify.OutboxPriorityTier1,
		NextAttemptAt: seedAt,
		Subject:       toSubject,
		Body:          toBody,
		Recipients:    []string{toRecipient},
	}); ierr != nil {
		t.Fatalf("seed tier1 outbox riadok: %v", ierr)
	}

	// Reálne čerpanie: outboxSinkAdapter nad shared repos + DefaultNotifyOutboxLease,
	// Delivery = reálny SMTP transport, Now = m4T0 (outboxDrainWiring-style OutboxDeps).
	res, err := notify.DrainOnce(context.Background(), notify.OutboxDeps{
		Sink:     outboxSinkAdapter{repo: st.repos.Outbox, lease: config.DefaultNotifyOutboxLease},
		Delivery: tr,
		Now:      m4T0,
		Limit:    50,
	})
	if err != nil {
		t.Fatalf("transport-on čerpanie vrátilo chybu: %v", err)
	}

	// (1) aspoň jedna správa doručená.
	if res.Delivered < 1 {
		t.Errorf("transport-on: delivered = %d, očakávame >= 1 (správa sa musí doručiť, nie pending/failed)", res.Delivered)
	}

	// (2) fronta prázdna — nič nezostalo pending (queue empty po doručení).
	depth, derr := st.repos.Outbox.OutboxDepth(context.Background())
	if derr != nil {
		t.Fatalf("OutboxDepth: %v", derr)
	}
	if depth != 0 {
		t.Errorf("OutboxDepth = %d, očakávame 0 (transport-on vyprázdnil frontu doručením)", depth)
	}

	// (3) konkrétny seednutý riadok je v stave delivered (nie len súčet — priamy
	// pohľad na riadok s očakávaným príjemcom).
	if got := m4CountOutboxRowsState(t, st, store.OutboxStateDelivered, toRecipient); got < 1 {
		t.Errorf("doručené riadky s príjemcom %q = %d, očakávame >= 1 (riadok musí skončiť delivered)", toRecipient, got)
	}

	// (4) listener zachytil EHLO (handshake) + RCPT s očakávaným príjemcom +
	// DATA payload so subjectom — priamy dôkaz, že správa odišla po drôte.
	if !srv.hasCommand("EHLO") {
		t.Errorf("SMTP listener nezachytil EHLO — transport neprešiel handshake fázou")
	}
	if !srv.containsCommand(toRecipient) {
		t.Errorf("SMTP listener nezachytil RCPT s príjemcom %q (zachytené príkazy: %v)", toRecipient, srv.commands)
	}
	if !srv.containsCommand("Subject: " + toSubject) {
		t.Errorf("SMTP DATA payload nezachytila subject %q (zachytené príkazy: %v)", toSubject, srv.commands)
	}

	// (5) žiadny retry neostáva naplánovaný — doručený riadok už nie je pending,
	// teda next_attempt_at semantika sa neuplatní (doručené != čakajúce na pokus).
	if got := m4CountOutboxRowsState(t, st, store.OutboxStatePending, toRecipient); got != 0 {
		t.Errorf("pending riadky s príjemcom %q = %d, očakávame 0 (doručený riadok nemá ďalší pokus)", toRecipient, got)
	}

	t.Logf("ZÁBER D transport-on: delivered=%d failed=%d skipped=%d, OutboxDepth=%d, "+
		"delivered[recipient=%s]=%d, listener EHLO=%v RCPT=%v DATA-subject=%v — transport doručil (queue empty)",
		res.Delivered, res.Failed, res.Skipped, depth, toRecipient,
		m4CountOutboxRowsState(t, st, store.OutboxStateDelivered, toRecipient),
		srv.hasCommand("EHLO"), srv.containsCommand(toRecipient), srv.containsCommand("Subject: "+toSubject))
}

// ------------------------------------------------------------------- ZÁBER E --

// m4PoisonErr — trvalo zlyhávajúci transport ZÁBER E: DOČASNÁ chyba (nie
// *SmtpPermanentError), takže pokusy sa počítajú a po strope riadok končí
// v dead-letteri (AK-1), nie vo `failed` (to je vyhradené trvalým chybám).
var m4PoisonErr = errors.New("smtp: connection refused (otrávený transport ZÁBER E)")

// m4PoisonDelivery — DeliverySeam, ktorý vždy zlyhá tou istou dočasnou chybou
// (deterministický text → last_error je porovnateľný presne).
type m4PoisonDelivery struct{}

func (m4PoisonDelivery) Deliver(context.Context, notify.OutboxMessage) error {
	return m4PoisonErr
}

// subDeadLetterChain — ZÁBER E (AK-1+AK-2+AK-3, review finding): celý reťazec
// jedného riadku od fronty po health agregát. Reálne komponenty, žiadne mocky
// rozhodnutia:
//  1. reálny store (migrácie 000023 + 000041) a reálny outboxSinkAdapter,
//  2. reálna metrika gnothective_notification_dead_letter_total cez OTel
//     ManualReader (počítadlo montované do adaptéra, nie obídené),
//  3. otrávený transport → N pokusov → TERMINÁLNY dead_letter (AK-1),
//  4. metrika = +1 PRÁVE RAZ za prechod (AK-3),
//  5. api.HealthStatus z reálneho healthStatusAdapter: DeadLetterCount>0 +
//     Reason trvajúceho výpadku (AK-2, dáta pre /healthz aj banner).
//
// Prezentačnú väzbu tých istých polí na banner „notifikácie nedoručované" drží
// internal/api (gui_notify_banner_test.go) nad IDENTICKÝM HealthStatus, takže
// AK-2 je pokrytá bez duplikovania GUI harnessu v cmd balíku.
func (e *m4Env) subDeadLetterChain(t *testing.T) {
	st := e.m4Assemble(t)

	// Reálna metria: ManualReader meria to, čo adaptér naozaj inkrementuje.
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		if serr := mp.Shutdown(context.Background()); serr != nil {
			t.Errorf("meter provider shutdown: %v", serr)
		}
	})
	metrics, merr := telemetry.NewMetrics(mp.Meter("m4exit-deadletter"))
	if merr != nil {
		t.Fatalf("telemetry.NewMetrics: %v", merr)
	}

	const (
		// Vlastný príjemca (odlíšený od ZÁBER A/D), aby pohľad na riadok
		// nezávisel od poradia created_at pri rovnakom m4T0.
		chainRecipient = "deadletter-chain@example.com"
		chainSubject   = "ER-40 dead-letter chain: otrávený transport"
	)
	seedAt := m4T0
	if _, ierr := st.repos.Outbox.InsertOutbox(context.Background(), store.OutboxRecord{
		CreatedAt:     seedAt,
		Tier:          notify.Tier1,
		Priority:      notify.OutboxPriorityTier1,
		NextAttemptAt: seedAt,
		Subject:       chainSubject,
		Body:          "Golden ZÁBER E telo: poison transport → dead-letter po N pokusoch",
		Recipients:    []string{chainRecipient},
	}); ierr != nil {
		t.Fatalf("seed dead-letter-chain riadok: %v", ierr)
	}

	sink := outboxSinkAdapter{
		repo:              st.repos.Outbox,
		lease:             config.DefaultNotifyOutboxLease,
		deadLetterCounter: deadLetterCounter{counter: metrics.NotifyDeadLetterTotal},
	}
	ctx := context.Background()

	depthBefore, derr := st.repos.Outbox.OutboxDepth(ctx)
	if derr != nil {
		t.Fatalf("OutboxDepth pred čerpaním: %v", derr)
	}
	if depthBefore != 1 {
		t.Fatalf("pending riadkov pred ZÁBER E = %d, chcem 1 (predošlé zábery svoje riadky "+
			"ukončili delivered/dead_letter)", depthBefore)
	}

	const maxAttempts = notify.OutboxMaxAttemptsDefault
	now := m4T0
	for round := int32(1); round <= maxAttempts; round++ {
		res, err := notify.DrainOnce(ctx, notify.OutboxDeps{
			Sink:        sink,
			Delivery:    m4PoisonDelivery{},
			Now:         now,
			Limit:       50,
			MaxAttempts: maxAttempts,
		})
		if err != nil {
			t.Fatalf("kolo %d: čerpanie s otráveným transportom: %v", round, err)
		}
		if res.Taken != 1 || res.Delivered != 0 {
			t.Fatalf("kolo %d: výsledok = %+v, chcem taken=1/delivered=0", round, res)
		}
		// AK-3: metrika sa nesmie pohnúť pred prechodom do dead-letteru.
		if round < maxAttempts {
			if res.Failed != 1 || res.DeadLettered != 0 {
				t.Fatalf("kolo %d: výsledok = %+v, chcem 1 failed / 0 dead-lettered", round, res)
			}
			if got := counterSum(t, reader, telemetry.MetricNotifyDeadLetterTotal); got != 0 {
				t.Fatalf("kolo %d: metrika = %d, chcem 0 (žiadny prechod do dead-letteru ešte nenastal)",
					round, got)
			}
			now = now.Add(notify.NextAttemptDelay(int(round)))
			continue
		}
		if res.DeadLettered != 1 {
			t.Fatalf("strop: výsledok = %+v, chcem 1 dead-lettered (AK-1)", res)
		}
	}

	// AK-1: riadok je TERMINÁLNY dead_letter s časom prechodu a diagnostikou.
	row := m4OutboxRowByRecipient(t, st, chainRecipient)
	if row.state != store.OutboxStateDeadLetter {
		t.Fatalf("state = %q, chcem %q (po N pokusoch dead-letter, nie pending)", row.state, store.OutboxStateDeadLetter)
	}
	if row.attempts != maxAttempts {
		t.Errorf("attempts = %d, chcem %d (= strop pokusov)", row.attempts, maxAttempts)
	}
	if !row.deadLetteredAt.Valid {
		t.Error("dead_lettered_at nie je nastavené — AK-1 vyžaduje dohľadateľný čas prechodu")
	}
	if row.lastError != m4PoisonErr.Error() {
		t.Errorf("last_error = %q, chcem %q", row.lastError, m4PoisonErr.Error())
	}

	// AK-3: presne jeden prírastok za jeden prechod.
	if got := counterSum(t, reader, telemetry.MetricNotifyDeadLetterTotal); got != 1 {
		t.Fatalf("%s = %d, chcem 1 (jeden prechod do dead-letteru)",
			telemetry.MetricNotifyDeadLetterTotal, got)
	}

	// AK-2: dáta pre /healthz aj banner z reálneho adaptéra nad tým istým store.
	// Počet sa porovnáva s ŽIVÝM stavom tabuľky (nie s literálom): zásobník je
	// shared a ZÁBER B doň legitímne pridal vlastný dead-letter riadok.
	wantDead, cerr := st.repos.Outbox.OutboxDeadLetterCount(ctx)
	if cerr != nil {
		t.Fatalf("OutboxDeadLetterCount (referencia): %v", cerr)
	}
	reg := smtpFailingRegistry(t, time.Minute)
	hs := healthStatusAdapter{
		reg:    reg,
		outbox: st.repos.Outbox,
		// now posunuté za prah: dôvod eskalácie vznikne bez čakania v reálnom čase.
		now: func() time.Time { return time.Now().Add(time.Hour) },
	}.HealthStatus()

	if wantDead < 1 {
		t.Fatalf("v tabuľke nie je žiaden dead_letter riadok (%d) — reťaz sa nedokončil", wantDead)
	}
	if hs.DeadLetterCount != wantDead {
		t.Errorf("HealthStatus.DeadLetterCount = %d, chcem %d (živý stav tabuľky)", hs.DeadLetterCount, wantDead)
	}
	if hs.OutboxDepth != 0 {
		t.Errorf("HealthStatus.OutboxDepth = %d, chcem 0 (dead-letter nie je pending)", hs.OutboxDepth)
	}
	const wantReasonPrefix = "smtp unreachable >1m (since "
	if !strings.HasPrefix(hs.Reason, wantReasonPrefix) {
		t.Errorf("HealthStatus.Reason = %q, chcem prefix %q (trvajúci výpadok doručovania)",
			hs.Reason, wantReasonPrefix)
	}

	t.Logf("ZÁBER E dead-letter-chain: poison transport → %d pokusov ⇒ state=%s, "+
		"dead_lettered_at=%v, last_error=%q, %s=%d, HealthStatus{dead_letter_count=%d depth=%d reason=%q} "+
		"— AK-1+AK-2+AK-3 reťaz zelený",
		maxAttempts, row.state, row.deadLetteredAt.Time, row.lastError,
		telemetry.MetricNotifyDeadLetterTotal, wantDead, hs.DeadLetterCount, hs.OutboxDepth, hs.Reason)
}

// m4TierContext — kontext kopy pre Tier-1 vetvu: vysoká severity + PROVEN
// verdict (F-502:195). Služba m4Service, aby obsah odpovedal golden kope.
func m4TierContext() domain.NotificationContext {
	return domain.NotificationContext{
		ClusterID:       m4ClusterID,
		Services:        []string{m4Service},
		MaxSeverity:     domain.SeverityCritical,
		RootCauseStatus: domain.RootCauseProven,
	}
}

// m4TierContextUnresolved — Tier-2 vetva (UNRESOLVED verdict).
func m4TierContextUnresolved() domain.NotificationContext {
	return domain.NotificationContext{
		ClusterID:       m4ClusterID,
		Services:        []string{m4Service},
		MaxSeverity:     domain.SeverityHigh,
		RootCauseStatus: domain.RootCauseUnresolved,
	}
}

// m4TierContextLow — digest vetva (severity < high, bez verdictu → digest trigger).
func m4TierContextLow() domain.NotificationContext {
	return domain.NotificationContext{
		ClusterID:   m4ClusterID,
		Services:    []string{m4Service},
		MaxSeverity: domain.SeverityLow,
	}
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: outboxSinkAdapter Due → ClaimOutbox — lease pripojený v konštrukcii adaptéra + config import pre m4exit ZÁBER B degraded čerpanie)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S6: m4-exit ZÁBER D transport-on subtest — 4th ordered subtest, in-process SMTP stub listener (m4SMTPStub) + reálny notify.SmtpTransport doručí seednutý tier1 @example.com riadok → delivered, OutboxDepth==0, listener EHLO/RCPT/DATA-subject aserty)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (S2: m4Executor ReportSink — hypotheses repo zapojený, pool nil → fallback (report + E-06 hypotézy netransakčne))

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: m4-exit kódovaný kontrakt — ZÁBER B degraded prekódovaný z „nil transport = no-op, pending donekonečna" na „nil transport = zlyhaný pokus → attempts+1 za kolo → po N=5 dead_letter + dead_lettered_at", nový ZÁBER E dead-letter-chain (reálny store + reálny outboxSinkAdapter s reálnou metrikou gnothective_notification_dead_letter_total → state=dead_letter/dead_lettered_at/metrika+1/HealthStatus.DeadLetterCount+Reason); snapshot rozšírený o dead_letter stav)
// Generated/modified by AI Kilo, used model ornith-1.5
