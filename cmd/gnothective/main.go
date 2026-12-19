// Gnothective entrypoint — wiring + graceful shutdown (§4.5 štruktúra).
//
// Montáž (requirements, §4.3 + §2.8): env → config.Load (validácia
// §4.3, fail-fast) → telemetry.Init → slog logger s identitou a trace
// koreláciou → HTTP middleware (W3C inbound propagácia) → api server →
// store pool + orbit sync worker (requirement, 5-min ticker) →
// Shutdown telemetrie na KAŽDEJ exit pointe.
//
// Stav montáže (requirement): workeri bežia — ingest Loki pull (F-101) +
// orbit sync (F-104) + triage funnel L1→L4 (requirement: tee z ingestu do funnela
// per-finding dedup do problem_instance, L3 korelácia, L4 priorizácia, zdieľaný
// StateTracker pre GET /api/v1/flows) + L5 kapacitný dohľad (F-209) + deps ping
// (F-801) + FlowAck re-validácia (F-203). API server slúži healthz/version/
// /metrics (s funnel počítadlami) + /api/v1/flows + ack endpointy + read API
// vrstvy 1 (requirement, anomalies/problems/investigations/acknowledgements/
// stats s ETag/304 — adaptéry v readapi.go).
// Montáž pokračuje nad rámec vrstvy 1: investigate worker (requirement) frontu
// funnela reálne vyšetruje, notify digest + outbox drain so SMTP transportom
// (requirements) doručujú notifikácie a GUI (requirement..requirements) je
// mountované cez WithWebGUI (/login PKCE, dashboard/problems/investigations
// + SSE, /config, /admin, /review-queue, /quality, /static embed assety).
// Subkomandy: retention-run, backfill-hypotheses, replay-quality, arbitrate,
// arbitrate-spot-check-record, post-deploy-check; bez argumentu = API server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/config"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/deps"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/ingest"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/notify"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/telemetry"
)

// shutdownTimeout — spoločný strop pre flush batchera aj dočítanie in-flight
// requestov. Krátky, lebo K8s terminationGracePeriodSeconds je 30 s (§4.4).
const shutdownTimeout = 10 * time.Second

// listenAddr — Phase 0 bez env flagu (port mení len Helm values, §4.3).
const listenAddr = ":8080"

// lokiPullSourceName — meno loggera loki-pull workera (tel.Logger). Tri
// adaptéry tohto workera (PullStore, DegradationListener, Logger) musia
// logovať pod tým istým menom zdroja, inak by sa degradácie a truncácie
// hľadali v logu pod dvoma menami (sonar S1192, #89).
const lokiPullSourceName = "loki-pull"

func main() {
	// Exit kód vracia run() (API server), runRetention() (CronJob
	// gnot-retention, requirement #88) alebo runBackfillHypothesesCmd (review finding #209 D4)
	// `gnothective retention-run` prepne na retention job,
	// `gnothective backfill-hypotheses [--dry-run]` na jednorazový backfill E-06
	// statusov, `gnothective post-deploy-check` na verifikáciu nasadeného image
	// (review finding #212 D-2), bez argumentu beží API server. Neznámy argument → stderr usage +
	// exit 2 (fail-fast). main() nemá defers → jediné os.Exit, žiadny defer tým
	// nemôže byť preskočený (gocritic exitAfterDefer).
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "retention-run":
			os.Exit(runRetention())
		case subcmdBackfillHypotheses:
			// review finding D4: jednorazový backfill E-06 statusov z
			// report.json (--dry-run = plán bez mutácie). Exit: 0 ok / 1 chyba
			// (vrátane rollbacku) / 2 zlý argument.
			os.Exit(runBackfillHypothesesCmd(context.Background(), os.Args[2:]))
		case subcmdReplayQuality:
			// review finding S-M1: deterministický replay zmrazeného korpusu
			// a metriky kvality M1a–M10 (--corpus/--baseline/--out). Bez DB a
			// siete; výstup bajtovo stabilný. Exit: 0 ok / 1 chyba / 2 argument.
			os.Exit(runReplayQualityCmd(context.Background(), os.Args[2:]))
		case subcmdArbitrate:
			// review finding S-M2: jednopríkazová slepá arbitráž (3 oddelené
			// otázky, plný feed bez statusov) — offline ops nástroj s LLM, NIE
			// CI. Exit: 0 ok / 1 chyba / 2 argument.
			os.Exit(runArbitrateCmd(context.Background(), os.Args[2:]))
		case subcmdArbitrateSpotCheckRecord:
			// review finding S-M2 item 4 residual: záznam vyplnených
			// ľudských spot-check verdiktov do arbitration.spot_check (DB
			// stopa namiesto efemérneho markdownu). Exit: 0 ok / 1 chyba / 2 argument.
			os.Exit(runArbitrateSpotCheckRecordCmd(context.Background(), os.Args[2:]))
		case subcmdPostDeployCheck:
			// review finding D-2: verifikácia NASADENÉHO image — build_sha
			// vs očakávaný, schema_version vs embed FS, behaviorálny test dvoch
			// investigácií (nesmie byť 100 % UNRESOLVED) a dep report_persistence.
			// Exit: 0 všetky checky PASS / 1 FAIL alebo chyba čítania / 2 argument.
			os.Exit(runPostDeployCheckCmd(context.Background(), os.Args[2:]))
		default:
			fmt.Fprintf(os.Stderr, "gnothective: unknown argument %q (allowed: retention-run, backfill-hypotheses [--dry-run], replay-quality [--corpus DIR] [--baseline FILE] [--out DIR], arbitrate --corpus DIR --out FILE [--scope proven|all] [--spot-check F] [--limit N], arbitrate-spot-check-record --arbitration-id ID --spot-check-dir DIR, post-deploy-check [--base-url URL] [--expected-sha SHA] [--wait D], no argument = API server)\n", os.Args[1])
			os.Exit(2)
		}
	}
	os.Exit(run())
}

// run — Bootstrap + beh + úklid. Návratová hodnota je exit kód procesu.
//
// Flush telemetrie je `defer`, nie duplikovaný výraz na každej vetve: run()
// nikdy nevolá os.Exit, takže defer beží na KAŽDEJ exit pointe (štartová
// chyba, zlyhanie servera, signál, zlyhanie graceful shutdown).
func run() (code int) {
	// Boot logger — jediné logovanie PRED telemetry.Init. Identita ešte
	// neexistuje (logger musí byť čitateľný aj bez identity), preto stderr
	// a vlastný JSON handler bez identity atribútov §2.8.
	boot := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	// Konfigurácia §4.3 sa validuje ako PRVÁ, pred telemetriou: neplatné
	// nastavenie je fatálne (fail-fast AC, requirement) a musí byť počuteľné aj bez
	// identity. Chyba nesie MENO premennej, nikdy jej hodnotu (secret §4.4).
	appCfg, err := config.Load()
	if err != nil {
		telemetry.LogError(context.Background(), boot, "config: validácia zlyhala — štart rušený", err)
		return 1
	}
	// Runtime slider (GNOT_MAX_CONCURRENT) — jediná hodnota meniteľná za behu
	// („reload bez restartu“, requirement + AK requirement). Podáva sa konzumentom
	// ako reference; admin API PUT /api/v1/admin/runtime ju prepíše v requirement.
	rt := appCfg.Runtime()

	// Metrický transport (requirement): Prometheus reader a /metrics
	// handler z TEJ ISTEJ registry. Chyba je fatálna v rovnakej kultúre ako
	// pri telemetrii — bez readera by MeterProvider zbieral do prázdna a
	// kontrakt §2.8 (zlaté signály na /metrics) by bol nedostupný.
	transport, err := newMetricTransport()
	if err != nil {
		telemetry.LogError(context.Background(), boot, "telemetry: metric transport zlyhal — štart rušený", err)
		return 1
	}

	tel, err := initTelemetry(transport.reader)
	if err != nil {
		// Fatálne: štart bez identity/okolia by znamenal telemetriu, ktorú
		// nikto nedokáže dohľadať (§2.8 Identita, AK requirement).
		telemetry.LogError(context.Background(), boot, "telemetry: init zlyhal — štart rušený", err)
		return 1
	}
	defer func() {
		if sErr := flushTelemetry(tel); sErr != nil {
			// Batcher bez flushu zahodí nezapsané spany → exit kód 1, aby
			// strata dát nebola tichá (R1: žiadny silent failure).
			telemetry.LogError(context.Background(), tel.Logger("main"),
				"telemetry: shutdown zlyhal (nezapsané spany)", sErr)
			code = 1
		}
	}()

	return serve(tel, appCfg, rt, transport.handler)
}

// initTelemetry — env → Config → Init (§4.3).
//
// ServiceVersion SEM nedostávame z env: jediný zdroj je ldflags build-info
// (var internal/core/domain.ServiceVersion, .gitlab-ci.yml build stage
// -X ...domain.ServiceVersion=${CI_COMMIT_SHORT_SHA}). Bez nej by identita
// nevedela dohľadať verziu binárky (§2.8 service.version = povinné pole).
//
// Init dostáva vlastný context, NIE signal ctx: zrušenie počas štartu by
// spôsobilo zlyhanie exportéra namiesto korektného štartu.
//
// reader je Prometheus exporter z newMetricTransport (requirement) — jediná cesta
// akou sa business metriky dostanú na /metrics; bez neho by MeterProvider
// zbieral do prázdna (seam WithMetricReader je preto súčasť kontraktu §2.8).
func initTelemetry(reader sdkmetric.Reader) (*telemetry.Telemetry, error) {
	cfg := telemetry.ConfigFromEnv()
	cfg.ServiceVersion = domain.ServiceVersion
	return telemetry.Init(context.Background(), cfg, telemetry.WithMetricReader(reader))
}

// startPeriodicStoreSweeps — periodické DB sweep workery, ktoré nezdieľajú
// stav s metrikami ani s funnelom: lifecycle auto-resolve a review-queue TTL.
// Oba idú do syncWG (rovnaká kadencia shutdown odpočtu) a oba sú inertné bez
// DB (tick chybu zaloguje a pokračuje).
//
// startLifecycleSweep (CR-135-1): active→stale@72h
// stale→resolved@GNOT_TRIAGE_RESOLVE_AFTER; vlastný store.NewRepos(pool) nad
// zdieľaným poolom, ten istý vzor ako startCapacitySupervisor problemQueue.
//
// startDisputeExpirySweep (review finding S3, S-R3/AK-4): TTL sweep sporných
// PROVEN — ExpireDue (7 dní) + downgrade reportu na UNRESOLVED s reason
// dispute_expired. Vlastný ticker (konštanta 1 min, rule 1: žiadny nový
// env); žiadny existujúci ticker nemá tento doménový rozsah (lifecycle sweep
// rieši problem_instance, outbox doručenie notifikácií). Downgrade seam je
// konkrétny *store.PgxReportRepository (metóda mimo ReportRepository rozhrania
// — volá ju len tento sweep).
// stage namiesto štyroch samostatných parametrov: ctx/pool/tel/
// gate/inv už stage nesie, a sonar go:S107 nepustí viac než 7 parametrov
// (pôvodný tvar s inv by mal 8). Volá sa až po zostavení stage v serve().
func startPeriodicStoreSweeps(wg *sync.WaitGroup, appCfg config.Config, repos store.Repos, stage serveStage) {
	startLifecycleSweep(stage.ctx, wg, appCfg, repos, stage.tel, stage.gate)
	// inv (UI-10 LD2): oneskorený reinvestigate dispatch potrebuje
	// trigger investigate workera, ktorý sa naplní AŽ po štarte sweepu — sweep
	// ho preto číta pri ticku z mutex-guarded holdera (reviewTriggerFromHolder).
	startDisputeExpirySweep(stage.ctx, wg, repos, store.NewPgxReportRepository(stage.pool), stage.tel,
		reviewTriggerFromHolder(stage.inv, repos))
}

// serve — HTTP montáž + čakanie na signál. Vrací exit kód procesu.
//
// Metrický transport (requirement) je napojený: reader putuje do telemetry.Init a
// metricsHandler je promhttp nad tou istou registry — /metrics teda slúži
// presne to, čo MeterProvider zbiera (identity labele pripája exportér
// z resource, nie volajúci).
//
// appCfg je overená §4.3 konfigurácia, rt je runtime slider: domain.Config
// dostáva jeho POČIATOČNÚ hodnotu (domena je immutable snapshot), budúcí
// dynamickí konzumenti (requirement semafor) čítajú rt.MaxConcurrent priamo.
func serve(tel *telemetry.Telemetry, appCfg config.Config, rt *config.RuntimeConfig, metricsHandler http.Handler) int {
	logger := tel.Logger("api")
	cfg := serveDomainConfig(appCfg, rt)
	// Inventár ZDIEĽANÝ read-model (requirement) — stavia sa raz a montuje sa do
	// HTTP servera nižšie. FlowAck (requirement) sa stavia až po DB + metriách
	// preto aj server staviame až tam: sľubujeme, že /flows ukazuje ack stav
	// len vtedy, keď už bol obnovený z E-10 (Restore), nie z prázdnej pamäte.
	flows := newFlowInventory(appCfg)
	pool, code, ok := bootStore(logger)
	if !ok {
		return code
	}
	defer pool.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop() // uvoľní signal handlerov pred návratom do main (bez os.Exit tu)
	var syncWG, pullWG, capWG, depsWG, flowAckWG, funnelWG, funnelTickWG, investigateWG, digestWG, outboxWG sync.WaitGroup
	// maintenanceGate (requirement #47) — zdieľaný maintenance prepínač pre všetky
	// workergorutíny (ingest/funnel/investigate/loki + lifecycle sweep). Alokujeme
	// SKÔR než nabehne prvý worker (write-before-goroutine: inak by write v ticku
	// pretekal s readom, data race). threaded do každého workera ako tá istá
	// pointer inštancia (rovnaký vzor ako serveStage.gate → funnel_l4.go:184).
	gate := newMaintenanceGate()
	startOrbitSync(ctx, &syncWG, appCfg, pool, tel)
	// startLifecycleSweep (CR-135-1): lifecycle auto-resolve sweep
	// (active→stale@72h, stale→resolved@GNOT_TRIAGE_RESOLVE_AFTER). Rovnaký typ
	// DB workera ako orbit-sync (pool + appCfg + tel, žiadne metriky/tee), preto
	// ide hneď za neho do syncWG — rovnaká kadencia shutdown odpočtu. Vlastný
	// store.NewRepos(pool) nad zdieľaným poolom (ten istý vzor ako
	// startCapacitySupervisor problemQueue). Sweep je inertný bez DB (crash-nesmie:
	// tick chyby zaloguje a pokračuje).
	repos := store.NewRepos(pool)
	metrics, mOk := newBusinessMetrics(ctx, logger, tel)
	if !mOk {
		return 1
	}
	// startLokiPull sa tu nezačína: presunul sa za montáž funnela (requirement), lebo
	// tee hook musí existovať SKÔR, ako prvý pull tick nabehne — inak by prvé
	// okno preteklo okolo funnela (tichá strata routingu, nie dát). Rebríček
	// shutdownWorkers nižšie vedome ostáva bez zmien: wg.Wait() na nenabehnutom
	// WaitGroupe je no-op, takže bezpečnosť odpočtu je identická a diff minimálny.

	stage, slotBusy, outboxDepth := buildServeStage(serveStageBoot{ctx: ctx, logger: logger, appCfg: appCfg, pool: pool, tel: tel, stop: stop, gate: gate, metrics: metrics})
	// Sweepy štartujú až po stage (UI-10 LD2): oneskorený
	// reinvestigate dispatch potrebuje investigateHolder, ktorý stage nesie.
	startPeriodicStoreSweeps(&syncWG, appCfg, repos, stage)
	// Deps + FlowAck + funnel/investigate montáž (funlen split): poradie
	// workerov, zdroje hodnôt aj správy o chybe ostávajú identické s pôvodným
	// inline blokom — helper len zoskupuje montážne kroky do jedného celku.
	flowAck, depsReg, mountCode, mountOK := runServeMounts(mountArgs{
		stage: stage, appCfg: appCfg, flows: flows, metrics: metrics,
		tel: tel, rt: rt, slotBusy: slotBusy,
		outboxDepth: outboxDepth,
		syncWG:      &syncWG, pullWG: &pullWG, capWG: &capWG, depsWG: &depsWG,
		flowAckWG: &flowAckWG, funnelWG: &funnelWG, funnelTickWG: &funnelTickWG,
		investigateWG: &investigateWG, digestWG: &digestWG, outboxWG: &outboxWG,
	})
	if !mountOK {
		return mountCode
	}
	// Server-boot segment (advisory funlen split z serve — #47 requirement S10): montáž
	// HTTP servera + čakanie na signál presunuté do serveHTTPAndWait; poradie,
	// zdroje hodnôt aj správy o chybe identické s pôvodným inline blokom serve.
	return serveHTTPAndWait(readServerArgs{
		s: stage, cfg: cfg, metricsHandler: metricsHandler, rt: rt,
		flows: flows, flowAck: flowAck, depsReg: depsReg,
	}, &syncWG, &pullWG, &capWG, &depsWG, &flowAckWG, &funnelWG, &funnelTickWG,
		&investigateWG, &digestWG, &outboxWG)
}

// serveStageBoot - bootstrap values buildServeStage turns into the shared stage
// (sonar S107: the stage literal needs eight independent values).
type serveStageBoot struct {
	ctx     context.Context
	logger  *slog.Logger
	appCfg  config.Config
	pool    *pgxpool.Pool
	tel     *telemetry.Telemetry
	stop    func()
	gate    *maintenanceGate
	metrics *telemetry.Metrics
}

// buildServeStage - allocates the gauge providers and the shared serveStage.
// Pure allocations plus the same holders as the former inline block; the
// caller keeps every defer and the worker start order.
func buildServeStage(b serveStageBoot) (serveStage, *slotBusyProvider, *outboxDepthProvider) {
	// gauge + supervisor zdieľajú hĺbku cez DepthGauge (atomic) — detail v
	// startCapacityGuard. ingestLagCache (Q-101) vzniká v
	// startCapacityGuard a vracia sa odtiaľ: jej producent (Loki pull)
	// nabehne až po montáži funnela, gauge ju ale sleduje od tej istej
	// inštancie — preto ju serve musí preniesť do startFunnelWorkers.
	// slotBusyProvider: producent agent_slots_busy gauge (requirement SlotAllocator)
	// vzniká až v investigate workeri (až po tejto registrácii), preto gauge
	// číta provider, do ktorého worker vloží alloc.BusySlots (worker vypnutý
	// → 0, fáza-1 kontrakt).
	slotBusy := &slotBusyProvider{}
	// outboxDepth: producent gnothective_outbox_depth (requirement D5) —
	// gauge sa registruje tu (fail-fast), producent (outbox worker) ho plní
	// neskôr; kým nebeží → 0 (fáza-1 kontrakt). Výpadok čítania drží poslednú
	// hodnotu (nikdy tichá nula počas výpadku DB).
	outboxDepth := &outboxDepthProvider{}
	// Bootová etapa (sonar S107): jediná konštrukcia pre montážne funkcie nižšie
	// — tie isté hodnoty, tie isté zdroje (žiadny nový env read, žiadne nové
	// poradie vedľajších efektov).
	// investigateHolder — zdieľaný nosič investigate.Manager (naplní
	// startInvestigateWorker, číta newReadAPIServer pre InvestigationActions
	// seam). maintenanceGate je už alokovaná vyššie (shared prepínač threaded do
	// všetkých workerov, lifecycle_sweep.go + funnel_l4.go:184). Obe sú kompozičný
	// koreň (requirement #47): API seam ich prepína, workeri čítajú.
	// report — review finding S-M2 (AK-2): jedna inštancia signálu pre worker
	// (recorder) aj healthz (dep report_persistence); metrika už existuje
	// (newBusinessMetrics vyššie), nil Metrics by znamenal len no-op meranie.
	stage := serveStage{ctx: b.ctx, logger: b.logger, appCfg: b.appCfg, pool: b.pool, tel: b.tel, stop: b.stop,
		gate: b.gate, inv: newInvestigateHolder(), report: newReportPersistenceSignal(b.metrics)}
	return stage, slotBusy, outboxDepth
}

// runServeMounts - capacity guard plus worker mount. Behavior-identical tail of
// serve: a capacity registration failure stops before any worker mount, and
// the lag cache returned by the guard is threaded into mountWorkers via
// mountArgs (same instance the gauge watches).
func runServeMounts(a mountArgs) (*triage.FlowAck, *deps.Registry, int, bool) {
	lagCache, capCode := startCapacityGuard(a.stage, a.rt, a.syncWG, a.pullWG, a.capWG, a.slotBusy, a.outboxDepth)
	if capCode != 0 {
		return nil, nil, capCode, false
	}
	a.lagCache = lagCache
	return mountWorkers(a)
}

// readServerArgs — zoskupenie montážnych hodnôt pre newReadAPIServer a
// serveHTTPAndWait (sonar S107: >7 parametrov). Čisto signatúrová konsolidácia
// (rovnaký precedent ako serveStage/mountArgs): hodnoty aj zdroje ostávajú tie
// isté, čítajú sa na tých istých miestach, poradie vedľajších efektov nezmenené.
type readServerArgs struct {
	s              serveStage
	cfg            domain.Config
	metricsHandler http.Handler
	rt             *config.RuntimeConfig
	flows          *triage.StateTracker
	flowAck        *triage.FlowAck
	depsReg        *deps.Registry
}

// serveHTTPAndWait — HTTP server montáž (newReadAPIServer) + čakanie na signál
// (advisory funlen split z serve, #47 requirement S10). Poradie krokov, zdroje hodnôt
// aj správy o chybe identické s pôvodným inline blokom serve: server sa montuje
// až po DB + metrikách (lebo /flows musí vidieť obnovený ack stav), potom sa
// čaká na signál alebo zlyhanie servera a odpočítajú sa workery v poradí štartu
// pred pool.Close() (defer v serve).
//
// wgs sú WaitGroupany workerov v poradí štartu (serve: sync→pull→cap→deps→
// flowAck→funnel→funnelTick→investigate→digest→outbox) — čaká sa na ne pred
// pool.Close(), rovnako ako pôvodný inline kód (žiaden behavior rozdiel: variadic
// forwarding do waitForShutdown).
func serveHTTPAndWait(args readServerArgs, wgs ...*sync.WaitGroup) int {
	// Server montujeme až tu: /flows musí vidieť obnovený ack stav (flows je
	// inventár, flowAck plní čítací aj mutovací seam — bez adaptéra).
	//
	// serverExtras prináša voliteľné montáže requirement: signing key kurzorov (S6)
	// a idempotency store nad E-15 (S8). Repo sa stavia aj bez kľúča — je to
	// bezstavová konštrukcia, žiadny I/O; dba sa len na to, aby seam existoval
	// práve vtedy, keď existuje aj chránená mutačná route.
	//
	// Server a read seam-y (montáž opísaná v newReadAPIServer).
	// requirement (S4): RBAC + per-subject rate-limit seamy montuje kompozičný
	// koreň (serve) — nie newReadAPIServer priamo, aby zostali voliteľné (testy
	// skladajú server bez authenticatoru, open parita). Binárka ich dostane vždy,
	// keď je nakonfigurovaný OIDC issuer (DefaultOIDCIssuer non-empty, §4.3)
	// = „API vždy za auth".
	//
	// requirement (S4): k tomu istému newReadAPIServer extraOpts pridáva
	// guiServerOptions (HTML GUI seamy). Obe zdieľajú JEDEN JWKS klient
	// (newSharedOIDCJWKSClient): ten istý realm = tie isté verejné kľúče, takže
	// žiadny dvojitý warm/refresh cyklus. GUI route idú CELÉ mimo /api/v1 (F16),
	// takže montáž GUI nemení bearer /api/v1 správanie — extraOpts sú obe možnosti
	// nil, keď issuer chýba (open parita, testy neposielajú nič).
	jwks := newSharedOIDCJWKSClient(args.s.appCfg, args.s.logger, args.s.ctx)
	extraOpts := append(authServerOptions(args.s.appCfg, jwks), guiServerOptions(args.s.appCfg, jwks)...)
	srv, srvCode, srvOK := newReadAPIServer(args, extraOpts...)
	if !srvOK {
		return srvCode
	}
	return waitForShutdown(args.s, srv, args.cfg, wgs...)
}

// mountArgs — vstup mountWorkers: bootová etapa, montážne hodnoty a WGy
// workerov. Zoskupenie je signatúrová konsolidácia (funlen split + sonar S107
// precedent serveStage): hodnoty, zdroje aj poradie vedľajších efektov ostávajú
// tie isté ako v pôvodnom inline bloku serve.
type mountArgs struct {
	stage         serveStage
	appCfg        config.Config
	rt            *config.RuntimeConfig
	flows         *triage.StateTracker
	metrics       *telemetry.Metrics
	tel           *telemetry.Telemetry
	lagCache      *ingestLagCache
	slotBusy      *slotBusyProvider
	outboxDepth   *outboxDepthProvider
	syncWG        *sync.WaitGroup
	pullWG        *sync.WaitGroup
	capWG         *sync.WaitGroup
	depsWG        *sync.WaitGroup
	flowAckWG     *sync.WaitGroup
	funnelWG      *sync.WaitGroup
	funnelTickWG  *sync.WaitGroup
	investigateWG *sync.WaitGroup
	digestWG      *sync.WaitGroup
	outboxWG      *sync.WaitGroup
}

// mountWorkers — deps registry, FlowAck a funnel/investigate worker montáž
// (funlen split z serve). Poradie krokov a správy o chybe sú identické
// s pôvodným inline blokom: deps fail-fast (requirements) → FlowAck
// (requirement, Restore fatálny) → triage funnel + ingest tee (requirement) + investigate
// worker (requirement, poradie viazané invarianciou tee→hook) → denný digest timer
// (requirement S6, nezávislý na ostatných workerov: len DB čítanie + log + deň-mark).
func mountWorkers(a mountArgs) (*triage.FlowAck, *deps.Registry, int, bool) {
	depsReg, depsCode := mountDeps(a.stage, a.syncWG, a.pullWG, a.capWG, a.depsWG)
	if depsCode != 0 {
		return nil, nil, depsCode, false
	}

	flowAck, faCode := mountFlowAck(a.stage, a.metrics,
		a.syncWG, a.pullWG, a.capWG, a.depsWG, a.flowAckWG)
	if faCode != 0 {
		return nil, nil, faCode, false
	}

	mountFunnelInvestigate(funnelStage{
		ctx: a.stage.ctx, appCfg: a.appCfg, flows: a.flows, flowAck: flowAck, pool: a.stage.pool,
		metrics: a.metrics, tel: a.tel, lagCache: a.lagCache,
		gate: a.stage.gate, inv: a.stage.inv, report: a.stage.report,
	}, a.rt, a.slotBusy, a.pullWG, a.funnelWG, a.funnelTickWG, a.investigateWG)

	// requirement S6: denný digest (06:00 v konfigurovanej zóne) — klasifikácia +
	// deň-mark, žiadny transport (ten je requirement). Worker je inertný bez problem
	// repository (WARN vo startNotifyDigestWorker, žiadna gorutina naprázdno).
	// S7: meter nesie histogram počtu záznamov digestu
	// (gnothective_notify_digest_entries).
	// POZOR: day-key sa počíta v GNOT_TIMEZONE (D2: default UTC
	// interný deployment pinuje Europe/Bratislava) — image musí mať tzdata
	// (chýbajúce tzdb = fail-fast pri config.Load, žiadny tichý posun okna).
	startNotifyDigestWorker(a.stage.ctx, a.digestWG,
		store.NewRepos(a.stage.pool, store.WithDayZone(a.appCfg.Timezone)),
		a.metrics, time.Now, a.appCfg.Location(), invLogger{a.stage.logger})

	// requirement: outbox drain worker + reálny SMTP transport (M4b
	// doručenie). Transport sa zmontuje z §4.3 configu (host mailer.example.com,
	// port, from, starttls — config loader ich už overil) a vloží sa do delivery
	// seamu workera. Konštrukcia NIE JE tichá: chybu nesmie prehliadnuť, inak by
	// odosielač klamal, že doručuje — fail-fast ako každá iná montáž (requirements)
	// odpočíta už nabehnutých workerov (posledný krok montáže).
	// D1/D2/D5: allowlist príjemcov a TLS meno idú do transportu
	// z configu — doména už nie je zapečená v kóde a STARTTLS sa overuje proti
	// menu, ktoré relay naozaj predstavuje (staging EXCH). Prázdne hodnoty držia
	// pôvodné správanie (fail-closed allowlist / overenie voči Hostu).
	smtpTransport, smtpErr := notify.NewSmtpTransport(notify.SmtpConfig{
		Host:           a.appCfg.SmtpHost,
		Port:           a.appCfg.SmtpPort,
		From:           a.appCfg.SmtpFrom,
		StartTLS:       a.appCfg.SmtpStartTLS,
		AllowedDomains: a.appCfg.SmtpAllowedDomains,
		TLSServerName:  a.appCfg.SmtpTLSServerName,
	})
	if smtpErr != nil {
		telemetry.LogError(a.stage.ctx, a.stage.logger,
			"notify: SMTP transport montáž zlyhala — štart rušený", smtpErr)
		shutdownWorkers(a.stage.stop, a.syncWG, a.pullWG, a.capWG, a.depsWG,
			a.flowAckWG, a.funnelWG, a.funnelTickWG, a.investigateWG, a.digestWG)
		return nil, nil, 1, false
	}
	startOutboxDrainWorker(outboxDrainWiring{
		ctx: a.stage.ctx, wg: a.outboxWG, repos: store.NewRepos(a.stage.pool),
		depth: a.outboxDepth, appCfg: a.appCfg, transport: smtpTransport,
		now: time.Now, logger: invLogger{a.stage.logger},
		// review finding D3: producent gnothective_notification_dead_letter_total
		// — ten istý Metrics inštrument ako zvyšok kontraktu §2.8 (nil = no-op).
		deadLetter: deadLetterCounter{counter: a.metrics.NotifyDeadLetterTotal},
	})

	return flowAck, depsReg, 0, true
}

// serveStage — bootová etapa kompozičného koreňa: serve ju raz postaví (po
// bootStore + signálovom ctx) a odovzdá tým montážnym funkciám, ktoré ju
// potrebujú celú — logger, overená §4.3 konfigurácia, DB pool, telemetria a
// stop (zrušenie signal ctx). Zoskupenie je čisto signatúrová konsolidácia
// (sonar S107: >7 parametrov): hodnoty aj ich zdroje ostávajú tie isté, čítajú
// sa na tých istých miestach a poradie vedľajších efektov sa nemení.
type serveStage struct {
	ctx    context.Context
	logger *slog.Logger
	appCfg config.Config
	pool   *pgxpool.Pool
	tel    *telemetry.Telemetry
	stop   func()
	// gate — maintenance prepínač (requirement #47): zdieľaný medzi admin seamom
	// (SetMaintenance) a workermi (ingest/funnel/investigate pauza).
	gate *maintenanceGate
	// inv — zdieľaný nosič investigate.Manager (naplní startInvestigateWorker,
	// číta newReadAPIServer pre InvestigationActions seam).
	inv *investigateHolder
	// report — review finding S-M2 (AK-2): ZDIEĽANÝ signál perzistencie
	// reportov. Worker doň zapisuje zlyhania Save (recorder seam), healthz
	// adapter z neho číta dep report_persistence — jedna inštancia, inak by
	// healthz zlyhania nikdy nevidel.
	report *reportPersistenceSignal
}

// mountFunnelInvestigate — triage funnel + ingest tee (requirement) a investigate
// worker (requirement) v jednom kroku. Poradie je viazané invarianciou blízko tee
// mount (startFunnelWorkers:371-375): startLokiPull (tee, beží VNÚTRI
// startFunnelWorkers) kŕmi funnel, a investigate hook sa do neho vkladá
// späťne — worker by inak nestihol prepojiť už bežiaci ingest. Investigate
// je flag-gated: default (false) worker nespustí. Extrakcia pre advisory
// funlen limit (hodnoty a odpočet workerov identické s pôvodným inline mount).
//
// enviro zoskupuje zdieľaný stav funnela + investigate workera (sonar S107);
// WGs ostávajú vlastné pole, lebo sa líšia per worker.
func mountFunnelInvestigate(env funnelStage, rt *config.RuntimeConfig, busy *slotBusyProvider,
	pullWG, funnelWG, funnelTickWG, investigateWG *sync.WaitGroup) {
	triageFunnel := startFunnelWorkers(env, pullWG, funnelWG, funnelTickWG)
	// maintenanceGate už nastavená v startFunnelWorkers pred štartom gorutín
	// (funnel_l4.go:184 read; inak data race write-po-štarte).
	startInvestigateWorker(investigateWorkerDeps{
		ctx: env.ctx, appCfg: env.appCfg, rt: rt, db: env.pool,
		meter: env.tel.Meter(), metrics: env.metrics, log: env.tel.Logger("investigate"),
		fn: triageFunnel, wg: investigateWG, busy: busy,
		gate: env.gate, inv: env.inv, report: env.report,
	})
}

// funnelStage — zdieľaný stav funnela (requirement) a investigate workera (requirement)
// kompozičný koreň ho raz postaví a odovzdá obom montážnym funkciám. Zoskupenie
// je čisto signatúrová konsolidácia (sonar S107) — tie isté hodnoty, tie isté
// zdroje (flows je ZDIEĽANÝ inventár, lagCache tá istá inštancia z
// startCapacityGuard), poradie vedľajších efektov nezmenené.
type funnelStage struct {
	ctx      context.Context
	appCfg   config.Config
	flows    *triage.StateTracker
	flowAck  *triage.FlowAck
	pool     *pgxpool.Pool
	metrics  *telemetry.Metrics
	tel      *telemetry.Telemetry
	lagCache *ingestLagCache
	// gate/inv — zdieľaný maintenance prepínač + investigate nosič (requirement #47)
	// prenesené z serveStage do funnel/investigate/loki workerov.
	gate *maintenanceGate
	inv  *investigateHolder
	// report — review finding S-M2 (AK-2): signál perzistencie reportov
	// prenesený z serveStage do investigate workera (recorder seam).
	report *reportPersistenceSignal
}

// serveDomainConfig — immutable snapshot identity a slidera pre doménu
// (pôvodný literal v serve; extrakcia pre advisory funlen, hodnoty a ich
// zdroj sú identické: verzia z ldflags build-info, interval z configu,
// počiatočná hodnota runtime slidra).
func serveDomainConfig(appCfg config.Config, rt *config.RuntimeConfig) domain.Config {
	return domain.Config{
		Version:        domain.ServiceVersion,
		IngestInterval: appCfg.IngestInterval,
		MaxConcurrent:  rt.MaxConcurrent(),
	}
}

// newReadAPIServer — montáž HTTP servera vrátane read seam-ov (advisory
// funlen extrakcia z serve: montážne poradie, chybový log aj exit kód
// identické s predextrakčnou verziou).
//
// Server montujeme až tu: /flows musí vidieť obnovený ack stav (flows je
// inventár, flowAck plní čítací aj mutovací seam — bez adaptéra).
//
// serverExtras prináša voliteľné montáže requirement: signing key kurzorov (S6)
// a idempotency store nad E-15 (S8). Repo sa stavia aj bez kľúča — je to
// bezstavová konštrukcia, žiadny I/O; dba sa len na to, aby seam existoval
// práve vtedy, keď existuje aj chránená mutačná route.
//
// requirement: read seam-y sú bezstaveové adaptery nad ten istý pool
// (readapi.go); ich montáž je fatálna pri vnútornom rozpore (typový assert
// na read rozhraniach) — ticho bez read rout by bol klamlivý úspech.
// cursorRoutes je teraz aj pri read listoch: všetky kurzorové route
// (flows ∪ read API) odpovedia 500 bez GNOT_CURSOR_HMAC_KEY (cursorGuard).
// Bootová etapa (ctx/logger/appCfg/pool/tel) putuje v serveStage (sonar S107).
// extraOpts sú voliteľné montážne optiony nad read seam-y (requirement, S4)
// kompozičný koreň (serve) sem posiela RBAC + rate-limit seamy (authServerOptions),
// testy ich neposielajú ⇒ authenticator zostáva nemontovaný ⇒ chránené route sa
// registrujú BEZ middleware (open správanie pred requirement, nil-seam parita — tá je
// pokrytá v api balíku, nie tu). Rovnaká kultúra ako readAPIOptions: montáž je
// voliteľná a kompozičný koreň rozhoduje, čo nasadí.
func newReadAPIServer(args readServerArgs, extraOpts ...api.ServerOption) (*http.Server, int, bool) {
	repos := store.NewRepos(args.s.pool, store.WithDayZone(args.s.appCfg.Timezone))
	readOpts, code, ok := readAPIOptionsForServer(args, repos)
	if !ok {
		return nil, code, false
	}
	healthOpts := healthReadinessOptions(args, repos)
	srv := newHTTPServer(args.s.tel, args.cfg, args.metricsHandler, args.flows, args.flowAck, args.flowAck,
		append(append(append(serverExtras(args.s.appCfg, args.s.logger, args.flows != nil || len(readOpts) > 0,
			repos.Idempotency, repos.Audit), readOpts...), extraOpts...), healthOpts...)...)
	return srv, 0, true
}

// readAPIOptionsForServer - read/observability/datasource seam options of
// newReadAPIServer. Same appends in the same order as the former inline block;
// a read seam build failure still fails startup with code 1.
func readAPIOptionsForServer(args readServerArgs, repos store.Repos) ([]api.ServerOption, int, bool) {
	readOpts, readErr := readAPIOptions(repos, args.rt, args.s.appCfg.TriageAvgInvestigationHours)
	if readErr != nil {
		telemetry.LogError(args.s.ctx, args.s.logger, "api: read seam montáž zlyhala — štart rušený", readErr)
		return nil, 1, false
	}
	// Mute pravidlá (requirement, — config vrstva 2): GET/POST/DELETE
	// /api/v1/config/mute-rules. store.MuteRules je vždy prítomný (NewRepos),
	// mute_rule tabuľu garantuje migrácia 000024, preto sa seam nasadzuje
	// bezpodmienečne (rovnako ako healthz agregát nižšie).
	readOpts = append(readOpts, muteRuleOptions(repos)...)
	// requirement read seam-y nad store
	//   - configOptions: GET/PUT /api/v1/config/{triage,models,notifications}
	//     (service_config 000026, editor+).
	//   - adminOptions: runtime (GNOT_MAX_CONCURRENT live slider + maintenance
	//     gate zrkadlo), maintenance/reprocess (Loki backfill) a usage
	//     (token_cost agregáty) — admin rola. Reprocess potrebuje Loki URL +
	//     whitelist zdrojov z §4.3 configu.
	readOpts = append(readOpts, configOptions(repos)...)
	readOpts = append(readOpts, adminOptions(adminOptionsInput{
		pool: args.s.pool, rt: args.rt, ingestInterval: args.s.appCfg.IngestInterval,
		gate: args.s.gate, lokiURL: args.s.appCfg.LokiBaseURL,
		sources: args.s.appCfg.IngestSources, repos: repos, log: args.s.logger,
		// #342: reprocess (admin backfill) číta ten istý efektívny filter ako
		// pull loop — inak by re-ingest vrátil findings z každého prostredia.
		sourceFilters: args.s.appCfg.IngestSourceFilters,
	})...)
	// Operátorské spustenie/zrušenie investigácie (POST …/investigate +
	// POST …/cancel, editor+). Manager zostaví až startInvestigateWorker, preto
	// seam montujeme IBA keď holder nesie bežiaceho Managera (worker vypnutý
	// envom ⇒ inv.manager()==nil ⇒ seam nil ⇒ route neregistrované, 404).
	// Žiadny polozostavený Manager (frozen-spec: half-built seam = klamlivý).
	var investigationActions api.InvestigationActions
	if args.s.inv != nil {
		if mgr := args.s.inv.manager(); mgr != nil {
			investigationActions = newInvestigationActions(mgr, args.s.inv.investigations(), repos, time.Now)
			readOpts = append(readOpts, api.WithInvestigationActions(investigationActions))
		}
	}
	// DLQ seam-y (requirement): čítací reader pre GET
	// /api/v1/admin/dead-letters + /admin kartu a mutačný requeuer pre POST
	// …/{id}/requeue. Reader je bezstavový nad pool (montuje sa vždy keď pool
	// existuje — mirror ClusterSplitControl nil-pool gate nižšie); requeuer
	// len s bežiacim Managerom (worker vypnutý ⇒ seam nil ⇒ route 404,
	// seam-kultúra — deadLetterOptions to rieši cez holder).
	if args.s.pool != nil {
		readOpts = append(readOpts, deadLetterOptions(repos, args.s.inv)...)
	}
	// Utíšenie problému (POST /api/v1/problems/{id}/acknowledge) + predčasné
	// zrušenie (DELETE /api/v1/acknowledgements/{id}) — editor+.
	readOpts = append(readOpts, api.WithProblemAckControl(
		newProblemAckAdapter(repos, config.DefaultAckTTLMaxHours, config.MaxAckTTLMaxHours, time.Now)))
	// Rozdelenie klastra (POST /api/v1/clusters/{id}/split, requirement) —
	// editor+. Adaptér potrebuje pool (Begin tx) aj store.Repos, preto sa montuje
	// bezpodmienečne keď DB pool existuje (rovnaká kultúra ako ProblemAckControl):
	// cluster tabuľu garantuje migrácia 000003/000004, takže seam je vždy funkčný.
	// Nil pool (bootStore zlyhal) ⇒ seam nil ⇒ route neregistrovaná (404, seam-kultúra).
	if args.s.pool != nil {
		readOpts = append(readOpts, api.WithClusterSplitControl(
			newClusterSplitAdapter(args.s.pool, repos, time.Now)))
	}
	// Fronta revízie sporných verdiktov (review finding S4, S-R2/S-R3/S-R4)
	// GET /api/v1/review-queue (viewer+) + 4 akcie confirm/downgrade/
	// reinvestigate/close (editor+). Adaptér potrebuje pool pre downgrade tx
	// (queue + report v jednej tx) a zdieľa TEN ISTÝ trigger seam ako
	// POST …/investigate (investigationActions vyššie; nil keď worker nebeží ⇒
	// reinvestigate vráti 409 Conflict, čítanie/rozhodnutie fronty funguje).
	if args.s.pool != nil {
		// Jeden adaptér pre dva seamy (UI-18): frontu revízie
		// (ReviewQueueControl) a kalibračné COUNT-y sekcie #kalibracia na
		// /sprava (FeedbackCalibrationProvider = investigation_feedback podľa
		// akcie, R3 PRIMARY). Ten istý repository ako Decide ⇒ rozhodnutie
		// z GUI je v kalibrácii vždy vidieť.
		rqAdapter := newReviewQueueAdapter(args.s.pool, repos, investigationActions)
		readOpts = append(readOpts,
			api.WithReviewQueueControl(rqAdapter),
			api.WithFeedbackCalibration(rqAdapter))
	}
	// Slepa arbitracia (review finding S5, AK-1 cítanie + AK-2 trigger) —
	// montáž v qualityArbitrationOptions (advisory funlen: newReadAPIServer).
	readOpts = append(readOpts, qualityArbitrationOptions(args.s, repos)...)
	return readOpts, 0, true
}

// healthReadinessOptions - healthz, schema version and readyz options of
// newReadAPIServer. The nil-pool outbox handling (and its WARN) is preserved
// verbatim; the returned slice keeps the health -> ready -> schema order.
func healthReadinessOptions(args readServerArgs, repos store.Repos) []api.ServerOption {
	// F-803 healthz agregát (requirement S3, D5/D6): deps registry + outbox repo.
	// Adaptér drží api bez závislosti na core/deps a store (§4.5).
	// Nil DB pool (bootStore zlyhal): store.NewRepos vracia ne-nil Outbox wrapper
	// nad nil db (repos.go:90), takže adapterov `a.outbox == nil` guard by
	// nespustil a scrape by panicol na nil poole. Kľúč je preto `s.pool == nil`
	// — vtedy sa montuje s nil outbox rozhraním, adapterov guard vynechá outbox
	// polia a /healthz ostáva 200 (kube liveness).
	outbox := repos.Outbox
	if args.s.pool == nil {
		args.s.logger.Warn("api: healthz outbox polia vynechané — chýba DB pool (000023)")
		outbox = nil
	}
	// review finding S-M2 (AK-2): report — zdieľaný signál perzistencie
	// reportov (tá istá inštancia, do ktorej zapisuje investigate worker);
	// nil = signál sa nemontuje → agregát bez report_persistence riadku.
	healthOpt := api.WithHealthStatus(healthStatusAdapter{reg: args.depsReg, outbox: outbox, report: args.s.report})
	// review finding D-1: schema_version v /healthz + /version — najvyššia
	// migrácia, ktorú binárka pozná z embed FS (ten istý zdroj ako boot guard
	// #199, ktorý ju pri štarte porovná s live DB). Sonda sa DB nedotýka.
	schemaOpt := api.WithSchemaVersion(schemaVersionAdapter{})
	// F-803/DEP-06 readyz agregát (requirement S1): readiness gate nad
	// deps.Registry.Ready. Montuje sa BEZPODMIENEČNE (vrstva 0, guest-exempt)
	// ako healthz — helm /readyz:8080 probe (requirement) potrebuje cestu vždy prítomnú.
	// Adaptér drží api bez závislosti na core/deps (§4.5), nil registry =
	// pripravený (minimal binary / testy bez závislostí nemajú čo kontrolovať).
	readyOpt := api.WithReadinessProvider(readinessAdapter{reg: args.depsReg})
	return []api.ServerOption{healthOpt, readyOpt, schemaOpt}
}

// authServerOptions — montáž RBAC + per-subject rate-limit seamov pre binárku
// (requirement, S4; §2.7.4). Montuje sa VŽDY keď je
// nakonfigurovaný OIDC issuer (DefaultOIDCIssuer = oidc.example.com realm,
// §4.3) — binárka teda ide „API vždy za auth". Keď issuer
// chýba, seamy sa NEmontujú (rovnaká kultúra ako WithMetricsHandler: nil =
// nemontované ⇒ chránené route open, parita requirement).
//
// JWKS klient je spoločný s guiServerOptions (newSharedOIDCJWKSClient): ten istý
// realm = tie isté verejné kľúče, takže jedna cache + jeden async warm + jeden
// background refresh cyklus stačí pre obe verifiers (žiadny dvojitý fetch
// jwks_uri). Zahrievanie je ASYNCHRÓNNE a NEBLOKUJE štart (gorutína, nie blocking
// Warm): binárka musí nabehnúť aj keď realm nie je dosiahnuteľný — kube
// liveness /healthz + vrstva-0 /openapi.json nemajú auth a musia ísť (ci/
// openapi-validate + e2e-smoke bežia hermeticky, bez prístupu ku keycloaku).
// Chyba zahrievania je preto WARN, nie fatálna. Background refresh (StartRefreshLoop,
// cacheTTL) dopĺňa sadu merge-by-kid so stale-keep (jwks.go: výpadok refreshu
// neláme platné tokeny). Kým sa kľúče nenačítajú, chránené route vracajú 401 —
// token sa nedá overiť bez verejného kľúča (fail-closed na volajúcom, nie tichá
// illúzia funkčnej auth). ŽIADNA nová env (rule 1): cacheTTL =
// cfg.JWKSCacheTTL (default 5 min), rate-limit kapacita je konštanta
// v api balíku; audience = cfg.OIDCAudience (API), GUI audience rieši guiServerOptions.
func authServerOptions(cfg config.Config, jwks *api.JWKSClient) []api.ServerOption {
	issuer := strings.TrimSpace(cfg.OIDCIssuer)
	if issuer == "" {
		return nil // OIDC issuer nenastavený ⇒ auth seam nemontovaný
	}
	audience := strings.TrimSpace(cfg.OIDCAudience)
	if audience == "" {
		audience = config.DefaultOIDCAudience
	}

	verifier := api.NewJWTVerifier(jwks, issuer, audience, nil)
	authenticator := api.NewAuthenticator(verifier, audience) // realm = cfg.OIDCAudience (ADR D2)
	rl := api.NewRateLimiter(nil)
	return []api.ServerOption{
		api.WithAuthenticator(authenticator),
		api.WithRateLimiter(rl),
	}
}

// startCapacityGuard — gauge hĺbky fronty + L5 supervisor (requirements)
// gnothective_queue_depth je async gauge nad triage.DepthGauge (atomic) a
// supervisor je jeho jediný pisovateľ (hodnota z DB CountQueue). Montáž je
// samostatná funkcia z rovného dôvodu ako mountDeps — slúžiť serve pod funlen
// limitom bez zmeny správania. Chyba registrácie je fatálna (fail-fast requirement)
// bez gauge by saturácia bola tichá. Odpočet workerov je zámerne sync+pull
// (supervisor ešte nenabehol) — presne ako v pôvodnej vetve.
//
// Montuje sa tu aj ingest lag gauge (Q-101): je to ďalšia async
// gauge nad hodnotou, ktorú produkuje worker, takže patrí do tej istej
// fail-fast etapy. Vracia ingestLagCache — jej producent (Loki pull) startuje
// až po montáži funnela (startFunnelWorkers), preto sa cache musí vrátiť
// volajúcemu a preniesť ďalej; gauge a worker potom zdieľajú tú istú inštanciu
// (ingestlag.go). Vracia (cache, 0) pri úspechu, (nil, 1) pri zlyhaní.
// Bootová etapa (ctx/logger/appCfg/pool/tel/stop) putuje v serveStage
// (sonar S107).
func startCapacityGuard(s serveStage, rt *config.RuntimeConfig,
	syncWG, pullWG, capWG *sync.WaitGroup, busy *slotBusyProvider,
	outbox *outboxDepthProvider) (*ingestLagCache, int) {
	depthGauge := &triage.DepthGauge{}
	if msg, gErr := registerCapacityGauges(s.tel.Meter(), depthGauge, busy, outbox); gErr != nil {
		telemetry.LogError(s.ctx, s.logger, msg, gErr)
		shutdownWorkers(s.stop, syncWG, pullWG)
		return nil, 1
	}
	lagCache := newIngestLagCache()
	if gErr := registerIngestLagGauge(s.tel.Meter(), lagCache); gErr != nil {
		telemetry.LogError(s.ctx, s.logger, "telemetry: gauge ingest_lag zlyhal — štart rušený", gErr)
		shutdownWorkers(s.stop, syncWG, pullWG)
		return nil, 1
	}
	startCapacitySupervisor(s.ctx, capWG, s.appCfg, rt, depthGauge, s.pool, s.tel)
	return lagCache, 0
}

// mountFlowAck — FlowAck stroj a revalidačný engine (requirement).
// Stavia sa až po DB a metriách (potrebuje pool pre E-10/E-01 a counter pre
// gnothective_flow_ack_events_total). Restore (obnova muty z E-10) je fatálny:
// bez neho by prvé okno po reštarte tieklo neutlmené
// „perzistentný v DB“), čo je presne ten klamlivý stav, čo fail-fast kultúra
// (requirement) zakazuje — mut MUSÍ prežiť reštart procesu. Vracia (ak, 0) pri
// úspechu, (nil, 1) pri zlyhaní; pri zlyhaní odpočítava equalnú množinu
// workerov ako pôvodná vetva.
// Bootová etapa (ctx/logger/appCfg/pool/tel/stop) putuje v serveStage
// (sonar S107); metrics nesie caller zvlášť (nie je súčasťou etapy).
func mountFlowAck(s serveStage, metrics *telemetry.Metrics,
	syncWG, pullWG, capWG, depsWG, flowAckWG *sync.WaitGroup) (*triage.FlowAck, int) {
	flowAck, faErr := newFlowAck(s.ctx, s.appCfg, s.pool, metrics, s.tel.Logger("flowack"))
	if faErr != nil {
		telemetry.LogError(s.ctx, s.logger, "flowack: obnova ack stavu z E-10 zlyhala — štart rušený", faErr)
		shutdownWorkers(s.stop, syncWG, pullWG, capWG, depsWG)
		return nil, 1
	}
	startFlowAck(s.ctx, flowAckWG, s.appCfg, flowAck)
	return flowAck, 0
}

// mountDeps — montáž deps registry + gauge a jej supervisor (requirement): registry
// sa stavia, gauge sa registruje, bežecký cyklus sa naštartuje. Fatálne pri
// akejkoľvek chybe (fail-fast kultúra requirements): monitor s chybnou montážou
// by klamal, že degradácia sa sleduje. Obe chybové vetvy odpočítajú rovnakú
// množinu workerov (sync/pull/cap), preto sa exit kód vracia naraz. Vracia 0
// pri úspechu, 1 pri zlyhaní — volajúci then MUSÍ ukončiť serve týmto kódom.
// Bootová etapa (ctx/logger/appCfg/pool/tel/stop) putuje v serveStage
// (sonar S107).
func mountDeps(s serveStage, syncWG, pullWG, capWG, depsWG *sync.WaitGroup) (*deps.Registry, int) {
	depsReg, depsErr := newDepsRegistry(s.appCfg, s.pool, s.tel.Logger("deps"))
	if depsErr != nil {
		telemetry.LogError(s.ctx, s.logger, "deps: montáž registry zlyhala — štart rušený", depsErr)
		shutdownWorkers(s.stop, syncWG, pullWG, capWG)
		return nil, 1
	}
	if gErr := registerDepsStateGauge(s.tel.Meter(), depsReg); gErr != nil {
		telemetry.LogError(s.ctx, s.logger, "telemetry: gauge deps_state zlyhal — štart rušený", gErr)
		shutdownWorkers(s.stop, syncWG, pullWG, capWG)
		return nil, 1
	}
	startDepsRun(s.ctx, depsWG, depsReg, s.tel)
	return depsReg, 0
}

// startFunnelWorkers — montáž triage funnela (requirement) a jeho dvoch
// workerov, plus naštartovanie ingestu. Poradie je viazané a je jediný dôvod,
// prečo je to samostatná funkcia:
//
//  1. funnel potrebuje (a) DB pool, (b) business metriky, (c) FlowAck stroj PO
//     Restore — bez obnoveného muty by funnel vytváral problem instances pre
//     utlmený flow (internal/core/triage/flowack.go:409);
//  2. startLokiPull MUSÍ bežať až po montáži tee hooku, inak by prvé okno
//     preteklo okolo routingu (tichá strata routingu, nie dát);
//  3. StateTracker je ZDIEĽANÝ s inventárom HTTP čítacieho modelu (AC2),
//     preto prichádza ako parameter — funnel si nestaví vlastný inventár.
//
// Volá sa raz na štarte; workeri sú registrovaní do WaitGroupov, ktoré
// waitForShutdown odpočítava (drain pred pool.Close()).
//
// lagCache je inštancia z startCapacityGuard (Q-101): tá istá cache
// už je napojená na gauge gnothective_ingest_lag_seconds, tu sa podáva
// producentovi (startLokiPull → PullDeps.Lag). Nemontuje sa tu, lebo gauge má
// svoj fail-fast spolu s ostatnými gauge.
//
// Zdieľaný stav funnela putuje vo funnelStage (sonar S107); WGs ostávajú vlastné.
func startFunnelWorkers(env funnelStage, pullWG, funnelWG, funnelTickWG *sync.WaitGroup) *funnel {
	triageFunnel := newFunnel(l1ChannelsFromConfig(env.appCfg), env.flows, env.flowAck,
		store.NewRepos(env.pool), env.metrics, env.tel.Logger("funnel"))
	// maintenanceGate (requirement #47): nastavená SKÔR než nabehnú workergorutíny
	// (recompute tick ju číta, funnel_l4.go:184) — inak by write po štarte
	// gorutíny pretekal s readom (data race). env.gate je tá istá zdieľaná
	// inštancia, ktorú čítajú aj ingest + investigate workeri.
	triageFunnel.maintenanceGate = env.gate
	// requirement S3: fast-path flag z configu (GNOT_NOTIFY_FASTPATH_TIER1, default
	// OFF) — nastavené SKÔR než nabehne recompute tick (rovnaký dôvod ako
	// maintenanceGate: write-before-goroutine, aby tick čítal už nastavený
	// flag, nie race). Flag OFF = fastPathLookup je v produkcii inertný.
	triageFunnel.fastPathEnabled = env.appCfg.NotifyFastPathTier1
	startFunnel(env.ctx, funnelWG, triageFunnel)
	startFunnelRecompute(env.ctx, funnelTickWG, triageFunnel, env.appCfg.IngestInterval)
	startLokiPull(env, pullWG, triageFunnel)
	// Vrátime zmontovaného funnela: startInvestigateWorker do neho spätne
	// vkladá investigateTrigger hook (requirement); bez návratu by sme museli
	// funnel stavať dvakrát.
	return triageFunnel
}

// newBusinessMetrics — business metriky (kontrakt §2.8) — s Prometheus
// readerom z newMetricTransport už počítadlá skutočne putujú na /metrics
// (requirement), ingest tak truncáciu hlási počítadlom a nie len logom (žiadna
// silent degradácia).
//
// Fatálne v kultúre fail-fast (requirements): metrický kontrakt je časť
// identifikovateľnosti prevádzky — bez počítadla by degradácia ingestu bola
// tichá, čo F-101/D S-04 zakazuje. Útlak workerov tu vedome NIE je: pôvodné
// správanie necháva orbit sync dobehnúť na defer stop() (lint refaktorizácia
// nesmie meniť správanie).
func newBusinessMetrics(ctx context.Context, logger *slog.Logger, tel *telemetry.Telemetry) (*telemetry.Metrics, bool) {
	metrics, err := telemetry.NewMetrics(tel.Meter())
	if err != nil {
		telemetry.LogError(ctx, logger, "telemetry: business metriky zlyhali — štart rušený", err)
		return nil, false
	}
	return metrics, true
}

// registerCapacityGauges — L5 queue_depth gauge a saturation gauges
// (requirement): gnothective_agent_slots_busy a
// gnothective_outbox_depth existujú už teraz, producers (requirementx semafor
// requirementx outbox drain) prídu neskôr — kontrakt §2.8 viaže existenciu série
// nie hodnotu. Detail a nulový default v saturation.go.
//
// Fatálne v kultúre fail-fast (requirements): metrický kontrakt je časť
// identifikovateľnosti prevádzky (§2.8) — ticho bez gauge by klamal
// kapacitné dashbordy, na ktorých stojí L5 alert.
//
// Vracia (msg, err): msg je text pôvodného fatálneho logu (presné znenie
// predrefaktorizačnej verzie — logovanie je súčasť správania), err =
// pôvodná chyba. err nil = obe gauges registrované.
func registerCapacityGauges(meter metric.Meter, depthGauge *triage.DepthGauge, busy *slotBusyProvider,
	outbox *outboxDepthProvider) (string, error) {
	if err := registerQueueDepthGauge(meter, depthGauge); err != nil {
		return "telemetry: gauge queue_depth zlyhal — štart rušený", err
	}
	if err := registerSaturationGauges(meter, busy, outbox); err != nil {
		return "telemetry: saturation gauges zlyhal — štart rušený", err
	}
	return "", nil
}

// newFlowInventory — pasívny inventár CONDITION flowov pre GET /api/v1/flows
// (requirement F-202). Tichý prah = ingest tick (5 min
// F-104/requirement): CONDITION flowy majú kadenciu raz za minútu
// celý tick bez eventu teda nie je meškanie dát ale ticho zdroja.
//
// Inštancia je ZDIEĽANÁ: L1 funnel (ingest → L1Route → L1StateTrack) do nej
// zapisuje (cmd/gnothective/funnel.go, processEvent vetva L1StateTrack), HTTP
// ju číta — preto sa stavia raz a montuje sa do oboch strán. Od requirement do nej
// produkčne píše: GET /api/v1/flows vracia reálny inventár (AC2). Inventár je
// in-memory (statetracker.go:22-23), takže po reštarte je prázdny, kým
// nepríď prvé eventy — to je dokumentované správanie read-modelu (v1), nie
// chyba (research report R5).
func newFlowInventory(appCfg config.Config) *triage.StateTracker {
	return triage.NewStateTracker(triage.StateTrackerConfig{SilenceAfter: appCfg.IngestInterval})
}

// newHTTPServer — HTTP montáž: adresa, ReadHeaderTimeout, inbound middleware.
//
// HTTPMiddleware — inbound: server span, extrakcia W3C kontextu, baggage
// allowlist na trust boundary (§2.8 Traces). Globalný middleware nezná route
// template → meno spanu padá na METHOD.
//
// flowAckReader/flowAckCtl nasadia ack stav (requirement): GET /api/v1/flows ho
// zlučuje do profilu a POST acknowledge/rearm sa REGISTRUJE. triage.FlowAck
// plní obe seam-y bez adaptéra (api nesmie importovať triage, §4.5 —
// preto seam-y deklarované konzumentom).
func newHTTPServer(tel *telemetry.Telemetry, cfg domain.Config, metricsHandler http.Handler,
	flows api.FlowInventory, flowAckReader api.FlowAckReader, flowAckCtl api.FlowAckControl,
	extras ...api.ServerOption) *http.Server {
	// prealloc (advisory lint): kapacita presne 3 + len(extras) — presne toľko
	// prvkov sem naskladáme, žiadna réžia ani realloc pri append.
	opts := make([]api.ServerOption, 0, 3+len(extras))
	opts = append(opts,
		api.WithMetricsHandler(metricsHandler),
		api.WithFlowInventory(flows),
		api.WithFlowAcks(flowAckReader, flowAckCtl),
	)
	opts = append(opts, extras...)
	return &http.Server{
		Addr:              listenAddr,
		Handler:           tel.HTTPMiddleware(api.NewServer(cfg, opts...)),
		ReadHeaderTimeout: 5 * time.Second,
	}
}

// serverExtras — voliteľné montáže api servera nad základ (requirement).
//
// HMAC signing key kurzorov (S6): GNOT_CURSOR_HMAC_KEY je
// VOLITEĽNÁ premenná, lebo minimálna binárka bez kurzorových endpointov (brána
// ci/openapi-validate bootuje tou istou binárkou a sonda len /healthz +
// /openapi.json) kľúč nepotrebuje. Povinnosť preto NEMÔŽE byť viazaná na boot
// — viazaná je na ROUTU: kurzorový handler odpovie 500 (api.cursorGuard).
// Aby zabudnutie nebolo tiché, kompozičný koreň to oznámi WARN-om presne vtedy,
// keď kurzorovú route registruje bez kľúča (kultúra fail-fast requirement: chyba sa
// nesmie udiať potichu; WARN — nie ERROR, lebo ERROR je v kontraktu logu
// vyhradený fatálnym stavom — functest probes_test.go:299).
//
// Idempotency store (S8) sa pripája rovnakým miestom: len keď existuje
// implementovaná mutačná route, ktorú má chrániť.
func serverExtras(appCfg config.Config, logger *slog.Logger, cursorRoutes bool,
	idem store.IdempotencyRepository, audit store.AuditRepository) []api.ServerOption {
	var opts []api.ServerOption

	switch {
	case len(appCfg.CursorHMACKey) > 0:
		opts = append(opts, api.WithCursorHMACKey(appCfg.CursorHMACKey))
	case cursorRoutes:
		logger.Warn("api: stránkované endpointy sú registrované bez GNOT_CURSOR_HMAC_KEY — odpovedia 500",
			"routes", "/api/v1/flows, /api/v1/anomalies, /api/v1/problems, /api/v1/investigations, /api/v1/acknowledgements")
	}

	if idem != nil {
		opts = append(opts, api.WithIdempotencyStore(idempotencyStore{repo: idem}))
	}
	// Audit (S2, requirement): každá mutácia sa zapíše do audit_log. repo je
	// vždy prítomný (NewRepos), audit_log tabuľu garantuje migrácia 000015+000025,
	// preto sa seam nasadzuje bezpodmienečne — binárka teda „žiadna mutácia bez
	// auditu" (requirement AK, fail-closed D2). Rovnaký režim ako idempotencyStore
	// api nepozná store (§4.5), adaptér (audit.go) plní api.AuditStore.
	if audit != nil {
		opts = append(opts, api.WithAuditStore(auditStore{repo: audit}))
	}
	return opts
}

// bootStore — DB montáž (wiring requirement, budúci requirement zdieľa ten istý pool).
// DSN berie store.ConfigFromEnv = GNOT_DATABASE_URL (§11), vedome NIE
// ORBIT_DB_DSN: to je read-only DSN Orbit DB (— orbit_user
// SELECT-only, db orbit_logs); snapshot tabuľa 000020 migruje do gnothective
// DB, takže aj write patrí tam. Fail-fast kultúra requirement: nedostupná DB =
// štart rušený (sync bez DB nemá zmysel, nie je čo ticho odpúšťať).
// Vracia (pool, exitCode, ok); chyby sú už logované, DSN redagovaný.
func bootStore(logger *slog.Logger) (*pgxpool.Pool, int, bool) {
	storeCfg, err := store.ConfigFromEnv()
	if err != nil {
		telemetry.LogError(context.Background(), logger, "store: konfigurácia DB zlyhala — štart rušený", err)
		return nil, 1, false
	}
	pool, err := bootStorePool(storeCfg)
	if err != nil {
		// Do logu ide REDAGOVANÉ DSN (store.RedactDSN) — nikdy plné (§4.4).
		telemetry.LogError(context.Background(), logger, "store: pool nedostupný — štart rušený",
			fmt.Errorf("%w (dsn=%s)", err, store.RedactDSN(storeCfg.DatabaseURL)))
		return nil, 1, false
	}
	// S-M1 (review finding): schéma DB musí zodpovedať binárke — inak štart
	// rušíme. Incident 92e1d556: DB v31 vs migrácia 000032 = tichá strata
	// reportov; fail-fast kultúra requirement, nikdy iba WARN (to je pointa).
	if err := store.BootMigrateGuard(); err != nil {
		pool.Close()
		telemetry.LogError(context.Background(), logger, "store: schéma DB nezodpovedá binárke — štart rušený", err)
		return nil, 1, false
	}
	return pool, 0, true
}

// startOrbitSync — orbit sync worker (requirement F-104): 5-min
// environment-summary snapshot do DB (interval z S1 configu). Chyby ticku
// loguje a pokračuje — crash-nesmie. Kompozícia core↔store je výhradne tu
// (§4.5): ingest EnvSnapshotStore seam plní orbitEnvStore adaptér
// v orbit.go.
func startOrbitSync(ctx context.Context, wg *sync.WaitGroup, appCfg config.Config, pool *pgxpool.Pool, tel *telemetry.Telemetry) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ingest.RunOrbitSync(ctx,
			ingest.NewOrbitClient(appCfg.OrbitAPIBase, nil),
			orbitEnvStore{repos: store.NewRepos(pool)},
			appCfg.IngestInterval, tel.Logger("orbit-sync"))
	}()
}

// startLokiPull — Loki pull worker (requirement F-101): 30 s poll
// per-source watermark z E-11, okno watermark-1min..now, chunking ≤8 h s
// rebríčkom sub-chunkov, backfill po reštarte OD watermarku. Interval je
// viazaná NORMA (ingest.DefaultPullInterval = 30 s) — config.IngestInterval
// (5 min) patrí F-104 environment-sync, nie tomuto workeru. Kompozícia
// core↔store↔telemetry je opäť len v kompozičnom koreni (§4.5)
// seam-y PullStore, TruncationRecorder a DegradationListener plnia adaptéry
// v lokipull.go.
//
// Degraded (requirement): odber degradácií je zapojený — bez neho by bol
// seam nainštalovaný ale nepočúvaný. F-101 DS-04 zakazuje tichú degradáciu,
// preto WARN putuje aj sem (nielen z loopu + počítadla). Stav závislostí
// (gnothective_deps_state) tu VEDOME nesiahame: ten patrí do health pingu
// requirement, ingest degradácia nie je výpadok DB/Loki.
//
// Lag (Q-101): core má napojeného odberateľa vekosti
// watermarku — gnothective_ingest_lag_seconds (§2.8). Tick píše do
// ingestLagCache, scrape callback ju číta (ingestlag.go); koreň teda exponuje,
// core iba meria (§4.5 — core nesmie importovať telemetry). Cache sa
// montuje povinne, nie voliteľne: seam je síce nil-safe, ale bez neho by bol
// Q-101 alert hluchý, a to je presne ten tichý stav, čo fail-fast kultúra
// (requirement) odmieta.
func startLokiPull(env funnelStage, wg *sync.WaitGroup, tee *funnel) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		ingest.RunLokiPull(env.ctx, ingest.PullDeps{
			Fetcher: ingest.NewLokiSource(env.appCfg.LokiBaseURL, nil),
			Store:   lokiPullStore{pool: env.pool, log: env.tel.Logger(lokiPullSourceName), tee: tee, gate: env.gate, dedup: dedupMetric{m: env.metrics}, filters: env.appCfg.IngestSourceFilters},
			Sources: env.appCfg.IngestSources,
			// #342: config filter prostredia na zdroj + výnimka local-dev —
			// bez filtra v inom prostredí sa pull NESPUSTÍ (fail loud).
			SourceFilters:  env.appCfg.IngestSourceFilters,
			DeployLocalDev: env.appCfg.DeployEnv == config.DeployLocalDev,
			Interval:       ingest.DefaultPullInterval,
			Recorder:       truncationMetric{m: env.metrics},
			Degraded:       lokiDegradationLog{log: env.tel.Logger(lokiPullSourceName)},
			Lag:            env.lagCache,
			Logger:         env.tel.Logger(lokiPullSourceName),
		})
	}()
}

// startCapacitySupervisor — L5 kapacitný dohľad (requirement F-209)
// EWMA príchodov do fronty (τ=1 h) proti throughput (GNOT_MAX_CONCURRENT ÷
// avg dĺžka investigácie), admin alert po 30 min súvislého preťaženia,
// re-alert len pri +30 % hĺbky A ZÁROVEŇ >= 30 min odstup. Parametre viazané
// normou, nie ladením: tick = IngestInterval (5-min worker perióda, L5 nemá
// vlastnú), avg dĺžka = GNOT_TRIAGE_AVG_INVESTIGATION_HOURS (default 20 min,
// F-209 dimenzionálna kontrola B-5). Hĺbku zdieľa s gauge
// gnothective_queue_depth cez triage.DepthGauge (atomic): scrape neudrie do
// DB a vidí tú istú hodnotu, o akej dohľad rozhodoval. Kompozícia core↔store
// je opäť len v kompozičnom koreni (§4.5).
func startCapacitySupervisor(ctx context.Context, wg *sync.WaitGroup, appCfg config.Config, rt *config.RuntimeConfig, depthGauge *triage.DepthGauge, pool *pgxpool.Pool, tel *telemetry.Telemetry) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		triage.RunCapacitySupervisor(ctx, triage.SupervisorDeps{
			Queue:                 problemQueue{repos: store.NewRepos(pool)},
			Concurrency:           rt,
			AvgInvestigationHours: appCfg.TriageAvgInvestigationHours,
			Depth:                 depthGauge,
			Interval:              appCfg.IngestInterval,
			Logger:                tel.Logger("l5-supervisor"),
		})
	}()
}

// startDepsRun — dependency health ping (requirement F-801
// §2.10): registry má VLASTNÉ periódy na závislosť (DB 30 s, Loki 60 s,
// LLM 60 s, Keycloak 120 s) a je konfiguračný útvar — F-801 neukladá
// perzistenciu, žiadna DB tabuľa (migrácia 000021 ostáva voľná). Výstupy:
// metrika gnothective_deps_state (§2.8) a stavový model (Registry.Ready/
// Snapshot), ktorý spotrebuje budúcí /healthz agregát (F-803: readiness
// padá LEN pri DB down) a GUI badge (requirementx, web/ ešte nie je). DB ping REUSE
// ten istý pool (dbPoolPinger) — žiadne druhé spojenie, žiadne DSN v
// registry. Kompozícia core↔store↔telemetry je opäť len v kompozičnom
// koreni (§4.5).
func startDepsRun(ctx context.Context, wg *sync.WaitGroup, reg *deps.Registry, tel *telemetry.Telemetry) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		deps.Run(ctx, reg, tel.Logger("deps"))
	}()
}

// startFlowAck — re-validačný engine FlowAcku (requirement F-203)
// ticker s okamžitým prvým tickom, perióda z GNOT_TRIAGE_ACK_REVALIDATE
// (default 24 h). Okamžitá revalidácia pri zmene flow config-hashu
// NIE je súčasť ticku — volá ju triage.FlowAck.ConfigHashChanged hook
// preto meškanie tickeru nie je meškaním kontraktu. RunFlowAck
// sa vracia po zrušení ctx, rovnako ako ostatní workeri (crash-nesmie).
func startFlowAck(ctx context.Context, wg *sync.WaitGroup, appCfg config.Config,
	flowAck *triage.FlowAck) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		triage.RunFlowAck(ctx, flowAck, appCfg.TriageAckRevalidate)
	}()
}

// startFunnel — L1→L2 worker funnela (requirement): buffered channel +
// blocking send (žiadne tiché zahodenie), po zrušení ctx dočíta buffer a
// vráti sa. Tvar = startOrbitSync: wg.Add/go/defer Done, telo končí na ctx.
// Kompozícia core↔store je opäť len v kompozičnom koreni (§4.5).
func startFunnel(ctx context.Context, wg *sync.WaitGroup, f *funnel) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.Run(ctx)
	}()
}

// startFunnelRecompute — L3 korelácia + L4 priorizácia (requirement): tick worker
// nad DB frontou (active|stale → kópy → percentilová populácia → priority_score).
// Interval = IngestInterval (5-min worker perióda, rovnaká kadencia ako
// orbit-sync a L5 dohľad — §4 nemá vlastnú normu pre L3/L4 tick).
// Workery sú DVA, nie jeden: L1 cesta je event-driven a nesmie čakať na tick,
// tick zasa nesmie blokovať ingest (izolácia podľa decision record rozhodnutie 3).
func startFunnelRecompute(ctx context.Context, wg *sync.WaitGroup, f *funnel, interval time.Duration) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.RunRecompute(ctx, interval)
	}()
}

// waitAll — odpočíta workerov v poradí, v akom nabehli (volá sa až po zrušení
// ich ctx). VŠETKY workery MUSIA byť odpočítané pred returnom, inak defer
// pool.Close() zavrie pool pod aktívnym dopytom (pull tx, queue count alebo
// db health ping).
func waitAll(wgs []*sync.WaitGroup) {
	for _, wg := range wgs {
		wg.Wait()
	}
}

// shutdownWorkers — útlak pri fatálnej štartovej chybe: zruší signal ctx a
// odpočíta LEN workerov, ktorí už nabehli (rebríček zodpovedá poradu štartu
// v serve — rovnaké vetvy ako pred refaktorizáciou).
func shutdownWorkers(stop func(), wgs ...*sync.WaitGroup) {
	stop()
	waitAll(wgs)
}

// waitForShutdown — ListenAndServe + výber medzi pádom servera a signálom.
// Ukončovacia sekvencia (stop → waits → return) je identická s pôvodnou
// verziou; ctx je pri signáli už zrušený, preto chodbe workery stačí select.
// Bootová etapa (ctx/stop/logger/tel/appCfg) putuje v serveStage (sonar S107).
func waitForShutdown(s serveStage, srv *http.Server, cfg domain.Config, wgs ...*sync.WaitGroup) int {
	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("listening", "addr", srv.Addr, "log_profile", string(s.tel.Config().Profile()),
			"deploy_env", s.appCfg.DeployEnv, "max_concurrent", cfg.MaxConcurrent)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		telemetry.LogError(s.ctx, s.logger, "server failed", err)
		// Worker žil len na signál ctx — pri páde servera ho zrušíme
		// explicitne a počkáme, kým uvoľní pool (defer Close nesmie prebehnúť
		// pred aktívnym workerom).
		s.stop()
		waitAll(wgs)
		return 1
	case <-s.ctx.Done():
		s.logger.Info("shutting down")
		shutErr := gracefulShutdown(srv)
		// ctx je zrušený → RunOrbitSync, RunLokiPull, RunCapacitySupervisor,
		// deps.Run aj RunFlowAck končia vo svojich selectoch; in-flight HTTP je
		// viazaný client timeoutom (≤10 s), Wait je tým stropovaný (pingy majú
		// vlastný 10 s deadline, §2.10 pravidlo 2). VŠETKY workery MUSIA byť
		// odpočítané pred returnom, inak defer pool.Close() zavrie pool pod
		// aktívnym dopytom (pull tx, queue count alebo db health ping).
		waitAll(wgs)
		if shutErr != nil {
			// ctx už je zrušený — log cez Background, inak by sa záznam stratil.
			telemetry.LogError(context.Background(), s.logger, "graceful shutdown failed", shutErr)
			return 1
		}
		s.logger.Info("stopped")
		return 0
	}
}

// flushTelemetry — vyprázdni batcher a zavrie providery s časovým stropom.
func flushTelemetry(tel *telemetry.Telemetry) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return tel.Shutdown(ctx)
}

// storeBootTimeout — strop štartu poolu (create + ping). Voliteľne kratší
// ako ConnectTimeout v cfg: ping má skončiť skôr, než K8s probe vyprší.
const storeBootTimeout = 15 * time.Second

// bootStorePool — pgxpool s VLASTNÝM kontextom, nie signal ctx: rovnaká
// úvaha ako initTelemetry — zrušenie počas štartu by spôsobilo falošné
// zlyhanie namiesto korektného štartu. store.NewPool obsahuje ping,
// teda nedostupná DB je odhalená tu (fail-fast), nie až pri prvom ticku.
func bootStorePool(cfg store.Config) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), storeBootTimeout)
	defer cancel()
	return store.NewPool(ctx, cfg)
}

// gracefulShutdown — čaká max shutdownTimeout na ukončenie in-flight requestov.
func gracefulShutdown(srv *http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return srv.Shutdown(ctx)
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S6: digestWG — montáž denného digest workera v mountWorkers + odpočet v shutdown ladder)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: digest worker dostáva meter — gnothective_notify_digest_entries)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#39/remediation-1 D-5: startNotifyDigestWorker bez nepoužitého appCfg parametra)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#98: healthz nil-pool guard + WARN 000023)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #97 S5: montáž reálneho SMTP transportu z configu do outboxDrainWiring.transport — fail-fast + shutdown ladder)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 S4: api.WithMuteRules montáž mute-rule seam-ov v newReadAPIServer)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #46 S2: audit seam wiring — serverExtras rozšírený o store.AuditRepository parameter + WithAuditStore(auditStore{repo: repos.Audit}) montáž; audit nasadený vždy keď DB (repos.Audit non-nil), fail-closed žiadna mutácia bez auditu)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S3: cmd wiring — newReadAPIServer montuje api.WithClusterSplitControl(newClusterSplitAdapter(s.pool, repos, time.Now)) bezpodmienečne keď s.pool != nil, mute-rule/ProblemAck precedent)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #48 S4: GUI cmd wiring — serveHTTPAndWait posiela do newReadAPIServer extraOpts authServerOptions + guiServerOptions (gui.go) zdieľajúce JEDEN newSharedOIDCJWKSClient (async warm + background refresh presunutý z authServerOptions do spoločného builderu); authServerOptions signature zmenená z (cfg,logger,ctx) na (cfg,jwks); guiServerOptions: OIDCIssuer empty ⇒ nil seam-parita, inak GUI id_token verifier (audience=GUIOIDCClient) + SessionStore + PKCE loginFlow + viewRenderer ⇒ api.WithWebGUI)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #53: ingest dedup counters emission — lokiPullStore.dedup: dedupMetric{m: env.metrics} threaded z env.metrics, RecordCommit(inserted) → gnothective_ingest_events_total / gnothective_ingest_duplicates_total{source})
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: funnel fast-path wiring — startFunnelWorkers nastavuje triageFunnel.fastPathEnabled = env.appCfg.NotifyFastPathTier1 pred štartom gorutín (write-before-goroutine, flag OFF = inertný))
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: startLifecycleSweep worker — lifecycle auto-resolve sweep (active→stale@72h, stale→resolved@GNOT_TRIAGE_RESOLVE_AFTER) + UpdateState + audit_log.mutation; syncWG po startOrbitSync, interval=IngestInterval)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: newReadAPIServer — deadLetterOptions(repos, args.s.inv) montáž DLQ seam-ov (reader vždy s poolom, requeuer len s bežiacim Managerom; nil-pool gate mirror ClusterSplitControl))
// Modified by AI Kilo, used model litellm/ornith-1.5 (review finding S-M1: bootStore volá store.BootMigrateGuard po inicializácii poola — nezodpovedajúca schéma = fail-fast štartu s exit kódom 1, pool sa zatvára; žiadne Dockerfile/CI zmeny)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D-1: api.WithSchemaVersion(schemaVersionAdapter{}) — schema_version v /healthz + /version z embed FS migrácií, bez DB dotazu v liveness ceste)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5: newReadAPIServer — montáž api.WithQualityArbitrationRead + api.WithQualityArbitrationRunner nad zdieľaným trackerom a repos.Arbitration, pool-conditional (nil pool = úprimná 404); adaptéry v cmd/gnothective/quality_arbitration.go)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (UI-10 sonar remediation: startPeriodicStoreSweeps berie serveStage namiesto ctx/pool/tel/gate/inv — 8→5 parametrov, sonar go:S107 na main.go:208; stage nesie tie isté hodnoty, žiadna zmena správania)
// Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: wiring SourceFilters + DeployLocalDev do PullDeps a sourceFilters do admin reprocess adaptéra)
