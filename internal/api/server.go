// Package api — PREZENTÁCIA + API vrstva (REST, health/metrics).
//
// Router je chi v5 (requirement §2.7 „stdlib net/http + chi
// router"). Zvyšok vrstiev 1 a 2 (anomalies, problems, investigations,
// config) rieši requirement, SSE prúd requirement; OpenAPI 3.1 dokument zo binárky a
// self-description vrstvy 0 (GET /api/v1/meta) patria do tejto kostry (requirement).
package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/web"
)

// Server — HTTP server (stdlib net/http + chi v5 router; requirement).
type Server struct {
	cfg     domain.Config
	router  chi.Router
	metrics http.Handler
	// flows — čítací seam na pasívny inventár flowov (requirement); nil = route
	// sa neregistruje (rovnaká kultúra ako pri metrics handleri).
	flows FlowInventory
	// flowAcks — čítací pohľad na ack stav (requirement); zlučuje sa do
	// GET /api/v1/flows (pole muted + ack stav + last_recheck).
	flowAcks FlowAckReader
	// flowAckCtl — mutovací seam pre POST acknowledge/rearm (requirement); nil =
	// mutačné route sa neregistrujú.
	flowAckCtl FlowAckControl
	// muteRules — čítací seam pre GET /api/v1/config/mute-rules (requirement)
	// muteRuleCtl — mutovací seam pre POST/DELETE (requirement). nil = route sa
	// neregistrujú (seam kultúra, flows.go).
	muteRules   MuteRuleReader
	muteRuleCtl MuteRuleControl
	// cursorKey — HMAC kľúč na podpisovanie kľúčových kurzorov (S6, requirement
	// Prázdny = žiadny podpisový režim: kurzorový handler odpovie
	// 500 (cursorGuard v cursormac.go), lebo ticho nepodpísať by bolo presne
	// tá illúzia, ktorú kultúra /metrics a fail-fast requirement zakazuje.
	cursorKey []byte
	// idem — seam dedup okna Idempotency-Key (S8, requirement); nil = mutačné route
	// sa registrujú BEZ middleware-u (hlavička je voliteľná —
	// rozhodnutie zdokumentované v decision record).
	idem IdempotencyStore
	// audit — seam audit_log mutácií (S2, requirement §2.7.4)
	// každá mutácia sa zapíše do audit_log SKÔR než sa vykoná (pre-write, fail-closed,
	// D2). nil = nemontované (WithAuditStore), rovnaká seam-kultúra ako idem: mutačné
	// route sa registrujú BEZ audit middleware (open parita, unit testy prechádzajú).
	audit AuditStore
	// deadLetters — čítací seam DLQ (requirement E-17): admin prehľad
	// zahodených investigations (GET /api/v1/admin/dead-letters, ListRecent).
	// nil = route sa NEREGISTRUJE (404, rovnaká seam-kultúra ako audit/usage).
	// Implementácia v cmd adaptéri nad store.DeadLetterRepository — api
	// neimportuje store (§4.5).
	deadLetters DeadLetterReader
	// deadLetterRequeuer — mutačný seam DLQ requeue (requirement)
	// manuálne rozhodnutie operátora vynútiť nový pokus (GUI admin akcia;
	// requeue NIE je agent tool). nil = GUI requeue route sa NEREGISTRUJE
	// (404, rovnaká seam-kultúra ako deadLetters).
	deadLetterRequeuer DeadLetterRequeuer
	// authenticator — RBAC seam (S2, requirement §2.7.4): overuje
	// Bearer JWT + požadovanú rolu. nil = nemontované (WithAuthenticator),
	// rovnaká seam-kultúra ako idem/metrics: chránené route sa registrujú BEZ
	// auth middleware (open správanie pred requirement, parita requirement).
	authenticator *Authenticator
	// rateLimiter — per-subject token bucket na mutujúce route (S2, requirement, ADR
	// D3). nil = nemontované (WithRateLimiter); montuje sa IBA keď je nasadený
	// authenticator, lebo subject berie z overenej identity (coupling
	// zdokumentovaný v protectMutating).
	rateLimiter *RateLimiter
	// investigationActions — mutovací seam pre operátorské spustenie a zrušenie
	// investigácie (S2, requirement frozen-spec D1/D3). nil =
	// nemontované (WithInvestigationActions), rovnaká seam-kultúra ako idem/mute:
	// mutačné route POST …/investigate + POST …/cancel sa NEREGISTRUJÚ.
	investigationActions InvestigationActions
	// feedback — mutovací seam pre POST /api/v1/investigations/{id}/feedback
	// (requirement frozen-spec D2, §2.4d — rozšírenie pamäti
	// služby, vrstva 2, rola editor+). nil = nemontované (WithInvestigationFeedbackStore),
	// rovnaká seam-kultúra ako investigationActions: mutačná route sa
	// NEREGISTRUJE (404). Handler na overenie terminálu používa s.investigations
	// (InvestigationReadProvider), nie tento seam.
	feedback InvestigationFeedbackStore
	// problemAckCtl — mutovací seam pre POST /api/v1/problems/{id}/acknowledge +
	// DELETE /api/v1/acknowledgements/{id} (requirement S3 frozen-spec D2).
	// nil = mutačné route sa neregistrujú (seam-kultúra, flows.go).
	problemAckCtl ProblemAckControl
	// clusterSplitCtl — mutovací seam pre POST /api/v1/clusters/{id}/split
	// (requirement frozen-spec S1, — vrstva 2, rola editor+).
	// nil = mutačná route sa neregistruje (seam-kultúra, flows.go): rozdelenie
	// klastra by bez nasadenia odpovedalo 404.
	clusterSplitCtl ClusterSplitControl
	// reviewQueue — čítací+mutačný seam fronty revízie sporných verdiktov
	// (review finding S4, S-R2/S-R3/S-R4; §2.7.1 vrstva 1 viewer /
	// vrstva 2 editor). GET /api/v1/review-queue (viewer+) + 4 akčné POSTy
	// confirm/downgrade/reinvestigate/close (editor+). nil = route sa
	// NEREGISTRUJÚ (404, seam-kultúra, rovnaká ako clusterSplit/feedback).
	reviewQueue ReviewQueueControl
	// qualityArbitration / qualityArbitrationRunner — čítací a mutačný seam
	// arbitráže kvality (review finding S4; AK-1 read surface, AK-2 API
	// trigger, AK-4 audit stopa). GET /api/v1/quality/arbitration (viewer+) a
	// POST /api/v1/quality/arbitration/run (editor+). Nil seam ⇒ handler vráti
	// 404 problem+json s hintom (route ostáva namontovaná — čítanie aj trigger
	// sú jedna schopnosť, klientsa má z 404 dozvedieť ako ju zapnúť; viď
	// quality.go hlavička). Store/qualityreplay implementáciu nasadí kompozičný
	// koreň cmd/gnothective adaptérom (S5), api ich nesmie importovať
	// (§4.5).
	qualityArbitration       QualityArbitrationReadProvider
	qualityArbitrationRunner QualityArbitrationRunProvider
	// configControl — čítací+mutačný seam pre GET/PUT /api/v1/config/{triage,
	// models,notifications} (requirement S5 frozen-spec scope item 5).
	// nil = route sa neregistrujú (seam-kultúra, flows.go): GET aj PUT sú editor+
	// (x-required-role editor, openapi.go:830), bez nasadenia 404.
	configControl ConfigControl
	// runtimeControl — čítací+mutačný seam pre GET/PUT /api/v1/admin/runtime
	// (requirement S6 frozen-spec scope item 6, Layer 3).
	// nil = route sa neregistrujú (seam-kultúra): GET aj PUT sú admin
	// (x-required-role admin, openapi.go:1045), bez nasadenia 404.
	runtimeControl RuntimeControl
	// maintenanceControl — mutačný seam pre POST /api/v1/admin/maintenance
	// (requirement S6, frozen-spec scope item 8). nil = route sa neregistruje.
	maintenanceControl MaintenanceControl
	// reprocessControl — mutačný seam pre POST /api/v1/admin/reprocess
	// (requirement S6, frozen-spec scope item 7). nil = route sa neregistruje.
	reprocessControl ReprocessControl
	// usageReader — čítací seam pre GET /api/v1/admin/usage (requirement S6
	// frozen-spec scope item 9; E-04 token_cost agregácia, readapi StatsReader
	// precedent). nil = route sa neregistruje (404, seam-kultúra).
	usageReader UsageReader
	// Read API seams (requirement, D1–D8/D11/D12): kazdý seam gateuje svoju skupinu
	// rout — nil ⇒ route NEREGISTRUJE ⇒ 404 (rovnaká kultúra ako /metrics
	// a /flows). Store-implementácie nasadí kompozičný koreň cmd/gnothective
	// (api nesmie importovať store, §4.5).
	anomalies      AnomalyReadProvider
	problems       ProblemReadProvider
	investigations InvestigationReadProvider
	// evidenceExcerpt — item-bound excerpt dôkazu (UI-11): gateuje
	// GET /review-queue/{id}/evidence/{evidence_id} +
	// GET /investigations/{id}/evidence/{evidence_id} (nil ⇒ route sa
	// NEREGISTRUJÚ, 404 — seam-kultúra).
	evidenceExcerpt EvidenceExcerptProvider
	acks            AcknowledgementReadProvider
	stats           StatsReadProvider
	// signals — dashboardové signály statusbandu (UI-16): čerstvosť
	// dát, najbližšia expirácia fronty, P1 bez investigácie, top služba P1+P2,
	// verdikty dnes + stavy investigácií v jednom R6 snapshote. nil ⇒ statusband
	// stav NEZNÁMY (nedostatok dát ≠ OK, D3) — route sa NEREGISTRUJE nikdy,
	// seam je voliteľný doplnok dashboardu.
	signals DashboardSignalsProvider
	// verdictBands — voliteľný seam bandov verdiktných riadkov prehľadu (issue
	// #301/UI-16 bod 4): D1 band klastra problému pre dané investigácie. nil ⇒
	// riadky nesú „—" (úprimná absencia, D3); route sa NEREGISTRUJE nikdy.
	verdictBands VerdictBandProvider
	// now — vkladateľné hodiny (pitfall note): percentilové okno problémov
	// (ProblemListQuery.Now) a kotva okna štatistík. Default time.Now;
	// testy v balíku siahajú priamo.
	now func() time.Time
	// health — F-803 čítací seam pre GET /healthz (requirement S3): agregát
	// závislostí + outbox polia (D5/D6). nil = starý tvar odpovede
	// (status+service) — liveness nekontroluje závislosti.
	health HealthStatusProvider
	// readyz — F-803/DEP-06 čítací seam pre GET /readyz (requirement)
	// readiness gate (padá LEN pri DB down, Q-202). nil = pripravenosť
	// sa nedá určiť → handler 503 (žiadna falošne zelená, CHANGELOG:138).
	readyz ReadinessProvider
	// schemaVersion — čítací seam verzie schémy, ktorú binárka pozná
	// (review finding D-1): rovnaký zdroj ako store.BootMigrateGuard z #199
	// ktorý ju pri boote porovnáva s live DB. nil = "unknown" v /healthz
	// aj /version (liveness sa DB nikdy nedotýka).
	schemaVersion SchemaVersionProvider
	// Stream (requirement): SSE prúd investigácie. Každý seam gateuje svoju
	// route (nil ⇒ route sa NEREGISTRUJE ⇒ 404, rovnaká kultúra ako read seams):
	//   - stream — zdroj eventov (StreamEventSource); nil ⇒ /stream sa
	//     neregistruje. Implementáciu nasadí cmd/gnothective adaptérom nad
	//     investigate_bridge.go (S5); api nepozná store (§4.5).
	//   - streamMapper — E-16→SSE transformácia (S3); nil ⇒ identity mapper.
	//   - tickets — úložisko jednorázových lístkov (S1); bez neho handler nevie
	//     overiť stream_ticket → 500 (hlasné, nie tichá illúzia funkčného prúdu).
	//   - streamPollInterval / streamHeartbeatInterval / streamMaxDuration —
	//     časové parametre live-tail pollingu, heartbeatu a stropu trvania;
	//     default z konštánt (stream.go), testy v balíku ich stláčajú.
	stream                  StreamEventSource
	streamMapper            StreamEventMapper
	tickets                 *StreamTicketStore
	streamPollInterval      time.Duration
	streamHeartbeatInterval time.Duration
	streamMaxDuration       time.Duration
	// gui — GUI skeleton (requirement, §2.7.5): session store
	// (cookie-based identity), login flow (PKCE), view renderer (role-gated
	// skeleton views). Rovnaká seam-kultúra ako metrics: nil ⇒ HTML route sa
	// NEREGISTRUJÚ (404 parita). GUI route sú CELÉ mimo /api/v1 (F16 invarianta:
	// browser nikdy nevolá /api/v1). Všetky tri nasadí WithWebGUI (S4 wiring).
	guiSessionStore *SessionStore
	guiLoginFlow    *loginFlow
	guiViewRenderer *viewRenderer
	// guiQuorumWarningParts — štruktúrované riadky varovania pred kolíziou kvóra
	// pre /config view (requirement, D6; P7): 3 časti príčina/dôsledok/akcia
	// ktoré config.html vykreslí ako zoznam s ⚠ ikonou. Nil/prázdny = žiadne
	// varovanie (úprimná absencia); hodnotu computuje cmd kompozičný koreň raz pri
	// štarte z modelconfig.Load(...).QuorumCollisionGuaranteed() a nasadzuje cez
	// WithQuorumCollisionWarning (S3 wiring). api NEimportuje core/modelconfig
	// (§4.5) — reťazec je hotový z kompozičného koreňa.
	guiQuorumWarningParts []string
	// calibration — čítací seam kalibračných COUNTov pre sekciu #kalibracia
	// (UI-18, R3 PRIMARY = investigation_feedback). Nil ⇒ úprimná
	// absencia (sekcia vykreslí placeholder, žiadne falošné nuly, D3). Nasadzuje
	// ho kompozičný koreň cez WithFeedbackCalibration (gui_sprava.go).
	calibration FeedbackCalibrationProvider
}

// ServerOption — voliteľná súčasť montáže HTTP servera.
type ServerOption func(*Server)

// WithMetricsHandler — export metrík na GET /metrics (requirement).
//
// Balík api nepozná Prometheus registry ani OTel: kompozičný koreň
// (cmd/gnothective/metrics.go) postaví reader aj handler z TEJ ISTEJ registry
// a sem podáva hotový http.Handler — vrstva prezentácie len montuje.
//
// Pôvodná Phase-0 vlastná implementácia /metrics (gnothective_build_info +
// gnothective_uptime_seconds) je ZRUŠENÁ, žiadnu zo svojich sérií
// neprenášame do novej registry:
//   - build_info je redundantné — tá istá identita (service.version,
//     namespace, name, deployment environment) je v target_info a identity
//     labele sú na každej sérii (§2.8)
//   - uptime nie je súčasťou metrického kontraktu §2.8 a stárie terča vidí
//     Prometheus z vlastných metrík, išlo by o nekontraktovú sériu navyše.
func WithMetricsHandler(h http.Handler) ServerOption {
	return func(s *Server) { s.metrics = h }
}

func NewServer(cfg domain.Config, opts ...ServerOption) *Server {
	s := &Server{cfg: cfg, router: chi.NewRouter(), now: time.Now,
		streamPollInterval:      streamPollInterval,
		streamHeartbeatInterval: StreamHeartbeatInterval,
		streamMaxDuration:       StreamMaxDuration}
	for _, o := range opts {
		o(s)
	}
	// health chip seam (D2, F-803): guiGuard (choke point všetkých GET view) číta
	// health chip z viewRenderer.health — nasadíme ho z s.health (ten istý seam čo
	// /admin gui_config_admin.go:446, 0 nových query, M2). Nil seam ⇒ guiGuard
	// vykreslí úprimnú neprítomnosť (guiHealthChipFrom, health-unknown fallback).
	// Väzba až PO aplikácii options (WithHealthStatus aj WithWebGUI môžu ísť v
	// ľubovoľnom poradí), pred routes() — rovnaká seam-kultúra ako metrics/web GUI.
	if s.guiViewRenderer != nil {
		s.guiViewRenderer.health = s.health
		// nav badge seam (UI-4): guiGuard (ten istý choke point) číta
		// pravdivý pending počet fronty revízie priamo zo seamu; nil ⇒ žiadny
		// badge (úprimná neprítomnosť). Väzba po options z rovnakého dôvodu ako
		// health (WithReviewQueueControl/WithWebGUI môžu ísť v ľubovoľnom poradí).
		s.guiViewRenderer.reviewQueue = s.reviewQueue
	}
	s.routes()
	return s
}

// WithAnomalyReader — nasadi E-01 read seam na GET /api/v1/anomalies,
// api/v1/anomalies/{id} a GET /api/v1/problems/{id}/occurrences (requirement
// D1/D2/D5). Bez nasadenia sa route NEREGISTRUJU (seam kultúra, flows.go).
func WithAnomalyReader(p AnomalyReadProvider) ServerOption {
	return func(s *Server) { s.anomalies = p }
}

// WithProblemReader — nasadi E-02/E-03 read seam na GET /api/v1/problems,
// /api/v1/problems/{id}, /api/v1/problems/{id}/occurrences a odvodeny link
// z detailu anomaly (requirement D2/D3/D4).
func WithProblemReader(p ProblemReadProvider) ServerOption {
	return func(s *Server) { s.problems = p }
}

// WithInvestigationReader — nasadi E-04..E-07 read seam na GET
// api/v1/investigations, /{id} a /{id}/report (requirement D6/D7/D8; report
// content negotiation Accept json|markdown).
func WithInvestigationReader(p InvestigationReadProvider) ServerOption {
	return func(s *Server) { s.investigations = p }
}

// WithEvidenceExcerptReader — nasadi item-bound excerpt dôkazu
// UI-11): GET /review-queue/{id}/evidence/{evidence_id} a
// GET /investigations/{id}/evidence/{evidence_id} (viewer+, MIMO /api/v1).
// Cudzí dôkaz ⇒ 404; väzbu vynucuje adaptér v SQL (evidence.investigation_id).
func WithEvidenceExcerptReader(p EvidenceExcerptProvider) ServerOption {
	return func(s *Server) { s.evidenceExcerpt = p }
}

// WithAcknowledgementReader — nasadi E-10 read seam na GET
// api/v1/acknowledgements (requirement D11, CANONICAL name — frozen-spec).
func WithAcknowledgementReader(p AcknowledgementReadProvider) ServerOption {
	return func(s *Server) { s.acks = p }
}

// WithStatsReader — nasadi agregatovy read seam na GET /api/v1/stats
// (requirement D12, + C1).
func WithStatsReader(p StatsReadProvider) ServerOption {
	return func(s *Server) { s.stats = p }
}

// WithDashboardSignals — nasadí signálový seam statusbandu (UI-16)
// dashboard payload z neho skladá stav systému, čerstvosť, expiráciu, top
// službu a verdikty dnes. Bez neho je stav NEZNÁMY (úprimná absencia, D3).
func WithDashboardSignals(p DashboardSignalsProvider) ServerOption {
	return func(s *Server) { s.signals = p }
}

// WithVerdictBands — nasadí seam bandov verdiktných riadkov (UI-16
// bod 4): riadok prehľadu dostane D1 band klastra svojho problému namiesto „—".
// Bez neho (alebo pri chybe čítania) riadky ostávajú pri úprimnom „—" (D3).
func WithVerdictBands(p VerdictBandProvider) ServerOption {
	return func(s *Server) { s.verdictBands = p }
}

// WithWebGUI — nasadí GUI skeleton (requirement, §2.7.5)
// session store (cookie-based identity, SessionMiddleware), login flow (PKCE
// redirect na Keycloak, gui_login.go) a view renderer (5 role-gated skeleton
// views). Rovnaká seam-kultúra ako WithMetricsHandler: bez nasadenia ⇒ HTML
// route sa NEREGISTRUJÚ (404 parita, routesGUI). GUI route idú CELÉ mimo
// /api/v1 (F16: browser nikdy nevolá /api/v1). Kompozičný koreň (S4) skladá
// store + flow + renderer z cfg.GUIOIDCClient + web.Templates; api týmto
// balíkom neimportuje config ani store.
func WithWebGUI(store *SessionStore, flow *loginFlow, renderer *viewRenderer) ServerOption {
	return func(s *Server) {
		s.guiSessionStore = store
		s.guiLoginFlow = flow
		s.guiViewRenderer = renderer
	}
}

// routes — montáž endpointov. Metóda sa píše osobitne pre každú cestu
// (chi Get/Post), nie v patterne ako pri stdlib ServeMux („GET /cesta");
// iná metóda na zaregistrovanej ceste vracia 405 (nie 404) — rovnaký
// kontrakt ako pred migráciou.
func (s *Server) routes() {
	s.router.Get("/healthz", s.handleHealth)
	// GET /readyz — kube readiness gate (F-803/DEP-06, requirement).
	// Registrovaný BEZPODMIENEČNE (vrstva 0, guest-exempt) ako
	// healthz: helm /readyz:8080 probe (requirement) potrebuje cestu vždy prítomnú
	// odozva (200/503) je rozhodnutie seamu (nil = 503 honest, žiadna falošne
	// zelená). Iná metóda na ceste = 405 (chi, parita /healthz).
	s.router.Get("/readyz", s.handleReadyz)
	s.router.Get("/version", s.handleVersion)
	// Vrstva 0 bez seamov (requirement, §2.7.1): kontrakt služby nesmie
	// závisieť od nasadených čítacích/mutovacích rozhraní — binárka musí
	// vedieť aspoň povedať, čo v nej je. OpenAPI dokument je zároveň
	// jediným vstupom CI brány (ci/openapi-validate), meta je strojový
	// katalóg pre LLM agentov.
	s.router.Get("/openapi.json", s.handleOpenapi)
	s.router.Get("/api/v1/meta", s.handleMeta)
	// Swagger UI (S5) — Mount a nie Get: pod jednou cestou leží
	// statický FS so šiestimi assetmi, nie jedna odpoveď. Registruje sa
	// BEZPODMIENEČNE ako zvyšok vrstvy 0 — assety sú súčasťou binárky,
	// teda nie je čo nenasadiť (na rozdiel od flows/metrics).
	s.router.Mount(docsMountPath, docsAssetHandler())
	// /metrics bez nasadeného handlera NEREGISTRUJEME: 404 je poctivejšie
	// než placeholder, ktorý vyzerá ako funkčný export (žiadna tichá illúzia,
	// kultúra fail-fast requirement). Kompozičný koreň handler dodáva vždy.
	// Method(GET, …) a nie Handle(…): Handle by prijal aj inú metódu a
	// stratil tým 405, ktoré malo stdlib „GET /metrics".
	if s.metrics != nil {
		s.router.Method(http.MethodGet, "/metrics", s.metrics)
	}
	// Inventár flowov + flow acknowledge/rearm (requirements) — vyčlenené do
	// routesFlows (advisory gocyclo split z routes, #47 requirement S10); poradie
	// registrácií (flows GET → flowAck POST → flowRearm POST) aj middleware
	// attach order (protectRead pre GET, protectMutating pre POST) identické
	// s pôvodným inline blokom routes().
	s.routesFlows()
	// mute pravidlá (requirement) — registrácia presunutá do routesMuteRules; poradie volaní zachované.
	s.routesMuteRules()
	// Fronta revízie sporných verdiktov (review finding S4, §2.7.1
	// vrstva 1 viewer+ / vrstva 2 editor+) — vlastná registrácia, rovnaká
	// seam-kultúra (nil ⇒ 404) ako mute-rules/read API.
	s.routesReviewQueue()
	// Operátorské mutácie (investigate/cancel, utlmenie problému + re-arm,
	// config sekcie; requirement, vrstva 2, rola editor+) — vyčlenené
	// do routesMutations (advisory gocyclo split z routes, #47 requirement S10)
	// poradie registrácií (investigate → cancel → problemAck → rearm → config)
	// aj protectMutating reťazec (auth → ratelimit → idem → audit → handler,
	// frozen-spec S2/D6) identické s pôvodným inline blokom routes(). Obe
	// mutačné route každej skupiny gateuje shared seam (nil ⇒ NEREGISTRUJE ⇒ 404).
	s.routesMutations()
	// Read API skupiny rout (requirement, §2.7.1 vrstva 1)
	// anomalies → problems (+ occurrences) → investigations (+ report) →
	// acknowledgements → stats. Vyčlenené do routesRead (advisory gocyclo split
	// z routes, #47 requirement S10); poradie registrácií aj protectRead(LevelViewer)
	// identické s pôvodným inline blokom routes(). Kazdú skupinu gateuje jej
	// seam (nil ⇒ route sa NEREGISTRUJEME ⇒ 404, kultúra /metrics a /flows);
	// iná metóda na registrovanej ceste = 405 (chi, decision record A1).
	s.routesRead()
	// Kvalita arbitráže (review finding S4; §2.7.1 vrstva 1 viewer /
	// vrstva 2 editor) — vlastná registrácia, ale NIE seam-gated: obe cesty sú
	// namontované vždy a nil seam je 404 problem+json s hintom (viď quality.go).
	s.routesQuality()
	// Admin route (requirements S6, Layer 3, rola
	// admin): audit log → runtime (GET+PUT) → reprocess → maintenance → usage.
	// Vyčlenené do routesAdmin (advisory gocyclo split z routes, #47 requirement S10)
	// poradie registrácií aj RBAC matica (protectRead LevelAdmin pre GET,
	// protectMutating LevelAdmin pre mutácie) identické s pôvodným inline
	// blokom routes(). Každý endpoint gateovaný vlastným seamom (nil ⇒ route sa
	// NEREGISTRUJEME ⇒ 404, rovnaká kultúra ako admin/audit); mutácie idú celým
	// reťazcom auth → ratelimit → idem → audit → handler (protectMutating).
	s.routesAdmin()
	// SSE stream investigácie (requirement) — vyčlenené do routesStream
	// (advisory gocyclo split z routes, #47 requirement S10); poradie aj
	// protectRead(LevelViewer) identické s pôvodným inline blokom routes().
	s.routesStream()
	// HTML GUI (requirement, §2.7.5) — vyčlenené do routesGUI
	// (advisory funlen split z routes; inak by routes() presiahol limit). nil
	// GUI (bez WithWebGUI) ⇒ HTML route sa NEREGISTRUJÚ (404 parita, rovnaká
	// kultúra ako /metrics); GUI je CELÉ mimo /api/v1 (F16 invarianta). Poradie
	// registrácií: login/callback/logout (bez session) → 5 session-gated views →
	// /static asset mount.
	s.routesGUI()
}

// routesMuteRules — registrácia mute-pravidiel (requirement): GET pre
// čítací seam a POST/DELETE pre mutovací seam, každý gateovaný vlastným seamom;
// vyčlenené z routes() kvôli advisory funlen limitu (#21).
func (s *Server) routesMuteRules() {
	// Mute pravidlá (requirement, — config vrstva 2, rola editor+).
	// Rovnaká kultúra ako ack/rearm: GET (reader) a mutačné route (control)
	// sa registrujú nezávisle podľa svojho seamu; chi {id} parameter je
	// kanonické UUID (store.ParseUUID overí až adaptér — handler posiela
	// TrimSpace reťazec, prázdny = 400).
	if s.muteRules != nil {
		// GET = editor (U4 matica: mute-rules GET vyžaduje editor, nie viewer —
		// config vrstva 2). protectRead: nil authenticator = open.
		s.router.Get("/api/v1/config/mute-rules", s.protectRead(s.handleMuteRuleList, LevelEditor))
	}
	if s.muteRuleCtl != nil {
		// Mutujúce route: auth → ratelimit → idem → handler (frozen-spec S2).
		create := s.protectMutating(http.HandlerFunc(s.handleMuteRuleCreate), endpointMuteRuleCreate, LevelEditor)
		s.router.Method(http.MethodPost, "/api/v1/config/mute-rules", create)
		s.router.Method(http.MethodDelete, "/api/v1/config/mute-rules/{id}",
			s.protectMutating(http.HandlerFunc(s.handleMuteRuleDelete), endpointMuteRuleDelete, LevelEditor))
	}
}

// routesReviewQueue — registrácia fronty revízie (review finding S4
// §2.7.1): GET (viewer+) pre čítací seam a 4 akčné POSTy (editor+) pre
// mutovací seam, každý gateovaný vlastným seamom; vyčlenené z routes() kvôli
// advisory funlen limitu.
//
// Reťazec akcií je totožný so zvyškom mutácií: protectMutating = auth →
// ratelimit → idem → audit → handler. Audit je VNÚTRI reťazca (frozen-spec D6),
// takže každé rozhodnutie reviewera má audit_log stopu kto/kedy/endpoint
// (EU AI Act Art. 14, AK-5); „prečo" nesie bounded note v tele + fronta.
// Idempotency-Key je voliteľný (endpoint konštanty v idempotency.go rozlišujú
// akcie v PK (key, subject, endpoint)).
func (s *Server) routesReviewQueue() {
	if s.reviewQueue == nil {
		return
	}
	s.router.Get("/api/v1/review-queue", s.protectRead(s.handleReviewQueueList, LevelViewer))
	confirm := s.protectMutating(http.HandlerFunc(s.handleReviewQueueConfirm), endpointReviewQueueConfirm, LevelEditor)
	s.router.Method(http.MethodPost, "/api/v1/review-queue/{id}/confirm", confirm)
	downgrade := s.protectMutating(http.HandlerFunc(s.handleReviewQueueDowngrade), endpointReviewQueueDowngrade, LevelEditor)
	s.router.Method(http.MethodPost, "/api/v1/review-queue/{id}/downgrade", downgrade)
	reinvestigate := s.protectMutating(http.HandlerFunc(s.handleReviewQueueReinvestigate), endpointReviewQueueReinvestigate, LevelEditor)
	s.router.Method(http.MethodPost, "/api/v1/review-queue/{id}/reinvestigate", reinvestigate)
	closeAsFinding := s.protectMutating(http.HandlerFunc(s.handleReviewQueueClose), endpointReviewQueueClose, LevelEditor)
	s.router.Method(http.MethodPost, "/api/v1/review-queue/{id}/close", closeAsFinding)
}

// routesQuality — registrácia povrchu kvality arbitráže (review finding S4
// §2.7.1 vrstva 1 viewer / vrstva 2 editor): GET najnovšieho behu
// (viewer+) a POST manuálneho triggera (editor+, protectMutating = auth →
// ratelimit → idem → audit → handler, takže každý trigger má audit stopu
// kto/kedy — AK-4).
//
// Na rozdiel od routesReviewQueue tu NIE je early-return pri nil seam:
// čítanie aj trigger sú jedna schopnosť a handler vráti 404 problem+json
// s hintom, ako ju zapnúť (úprimná neprítomnosť; route ostáva namontovaná,
// aby 404 niesla RFC 9457 telo, nie chi plain text). Viď quality.go hlavička.
func (s *Server) routesQuality() {
	s.router.Get("/api/v1/quality/arbitration", s.protectRead(s.handleQualityArbitrationLatest, LevelViewer))
	run := s.protectMutating(http.HandlerFunc(s.handleQualityArbitrationRun), endpointQualityArbitrationRun, LevelEditor)
	s.router.Method(http.MethodPost, "/api/v1/quality/arbitration/run", run)
}

// routesFlows — registrácia inventáru flowov + flow acknowledge/rearm
// (requirements): GET pre čítací seam, POST acknowledge/rearm
// pre mutovací seam, každý gateovaný vlastným seamom; vyčlenené z routes()
// kvôli advisory gocyclo limitu (#47 requirement S10).
func (s *Server) routesFlows() {
	// Inventár flowov (requirement) — rovnaká kultúra ako /metrics
	// bez seamu NEREGISTRUJEME, 404 je poctivejšia neprítomnosť než prázdny
	// zoznam tváriaci funkčný inventár.
	if s.flows != nil {
		// Čítanie inventáru flowov = viewer (vrstva 1); chránené až po nasadení
		// authenticatoru (protectRead: nil = nemontované, open parita).
		s.router.Get("/api/v1/flows", s.protectRead(s.handleFlowsList, LevelViewer))
		s.router.Get("/api/v1/flows/{name}", s.protectRead(s.handleFlowDetail, LevelViewer))
	}
	// Manuálne ovládatie mute (requirement) — registruje sa len s
	// mutovacím seamom; GET merge potrebuje len čítací seam (sú to dve
	// rôzne schopnosti, preto aj dve vetvy).
	if s.flowAckCtl != nil {
		var ack, rearm http.Handler = http.HandlerFunc(s.handleFlowAcknowledge),
			http.HandlerFunc(s.handleFlowRearm)
		// Reťazec mutujúcej route: auth → ratelimit → idem → handler (frozen-spec
		// S2). protectMutating zachováva idempotency wrapping (S8) aj keď nie je
		// nasadený authenticator; auth + rate limit sa pripoja až po ňom.
		ack = s.protectMutating(ack, endpointFlowAcknowledge, LevelEditor)
		rearm = s.protectMutating(rearm, endpointFlowRearm, LevelEditor)
		// Method(HTTP MethodPost, …) a nie Post(...): obal (auth+ratelimit+idem)
		// je http.Handler (stdlib typ, nie chi.HandlerFunc) a Method berie
		// http.Handler bez pretypovania. Správanie je totožné — chi Post je len
		// Method("POST", …) — a 405 pre inú metódu ostáva.
		s.router.Method(http.MethodPost, "/api/v1/flows/{name}/acknowledge", ack)
		s.router.Method(http.MethodPost, "/api/v1/flows/{name}/rearm", rearm)
	}
}

// routesMutations — registrácia operátorských mutácií (requirement
// vrstva 2, rola editor+): investigate/cancel, utlmenie
// problému + re-arm a konfiguračné sekcie {section} GET+PUT; vyčlenené z
// routes kvôli advisory gocyclo limitu (#47 requirement S10).
func (s *Server) routesMutations() {
	// Operátorské akcie investigácie (requirement, — vrstva 2
	// rola editor+). Rovnaká kultúra ako ack/rearm/mute-rule: obe mutačné route
	// gateuje shared investigationActions seam; bez nasadenia sa NEREGISTRUJÚ
	// (404). Reťazec je totožný so zvyškom mutácií: protectMutating = auth →
	// ratelimit → idem → audit → handler (frozen-spec S2), teda idempotency
	// (Idempotency-Key voliteľný) aj audit sú VNÚTRI protectMutating (server.go:
	// 318-321) — externý s.idempotent by reťazec zdvojil a rozbil poradie
	// audit-inside-idem (frozen-spec D6), preto len samotný protectMutating,
	// presne ako mute-rule create (server.go:283).
	if s.investigationActions != nil {
		investigate := s.protectMutating(http.HandlerFunc(s.handleProblemInvestigate), endpointProblemInvestigate, LevelEditor)
		s.router.Method(http.MethodPost, "/api/v1/problems/{id}/investigate", investigate)
		cancel := s.protectMutating(http.HandlerFunc(s.handleInvestigationCancel), endpointInvestigationCancel, LevelEditor)
		s.router.Method(http.MethodPost, "/api/v1/investigations/{id}/cancel", cancel)
	}
	// Ľudský feedback na uzavretú investigáciu (requirement, §2.4d —
	// vrstva 2, rola editor+). Rovnaká kultúra ako investigate/cancel: mutačná
	// route gateuje shared feedback seam; bez nasadenia sa NEREGISTRUJE (404).
	// Reťazec je totožný so zvyškom mutácií: protectMutating = auth → ratelimit →
	// idem → audit → handler (frozen-spec S2), teda idempotency (Idempotency-Key
	// voliteľný, openapi.go:710) aj audit sú VNÚTRI protectMutating. Handler
	// overí terminál cez s.investigations (stateTerminal) ešte pred zápisom.
	if s.feedback != nil {
		feedback := s.protectMutating(http.HandlerFunc(s.handleInvestigationFeedback), endpointInvestigationFeedback, LevelEditor)
		s.router.Method(http.MethodPost, "/api/v1/investigations/{id}/feedback", feedback)
	}
	// Operátorské rozdelenie klastra (requirement, —
	// vrstva 2, rola editor+). Rovnaká kultúra ako investigate/ack/mute-rule:
	// mutačná route gateuje shared clusterSplitCtl seam; bez nasadenia sa
	// NEREGISTRUJE (404). Reťazec je totožný so zvyškom mutácií: protectMutating
	// = auth → ratelimit → idem → audit → handler (frozen-spec S2), teda
	// idempotency (Idempotency-Key voliteľný) aj audit sú VNÚTRI protectMutating —
	// endpointClusterSplit ako PK (key, subject, endpoint) rozlíši claim
	// rovnaký dôvod ako mute-rule DELETE.
	if s.clusterSplitCtl != nil {
		s.router.Method(http.MethodPost, "/api/v1/clusters/{id}/split",
			s.protectMutating(http.HandlerFunc(s.handleClusterSplit), endpointClusterSplit, LevelEditor))
	}
	// Operátorské utlmenie problému + re-arm (requirement S3, —
	// vrstva 2, rola editor+). Rovnaká kultúra ako ack/rearm/mute-rule/investigate:
	// obe mutačné route gateuje shared problemAckCtl seam; bez nasadenia sa
	// NEREGISTRUJÚ (404). POST acknowledge je idempotency-wrapped (openapi.go:775
	// má Idempotency-Key); DELETE ack ide cez protectMutating rovnako ako mute-rule
	// DELETE (server.go:305) — zmluva Idempotency-Key nemá (openapi.go:808), takže
	// idempotency middleware ostáva inertný (frozen-spec: NO idempotency wrap).
	if s.problemAckCtl != nil {
		acknowledge := s.protectMutating(http.HandlerFunc(s.handleProblemAcknowledge), endpointProblemAcknowledge, LevelEditor)
		s.router.Method(http.MethodPost, "/api/v1/problems/{id}/acknowledge", acknowledge)
		s.router.Method(http.MethodDelete, "/api/v1/acknowledgements/{id}",
			s.protectMutating(http.HandlerFunc(s.handleAcknowledgeDelete), endpointAcknowledgeDelete, LevelEditor))
	}
	// Konfiguračné sekcie (requirement S5, — vrstva 2, rola
	// editor+). Rovnaká kultúra ako mute-rules/config: GET (čítací) aj PUT
	// (mutačný) gateuje shared configControl seam; bez nasadenia sa
	// NEREGISTRUJÚ (404). GET = editor (U4 matica: config GET vyžaduje editor,
	// nie viewer — config vrstva 2, server.go:316 mirror pre mute-rules GET):
	// protectRead(s.handleConfigGet, LevelEditor). PUT = editor cez protectMutating
	// (audit + ratelimit + idem reťazec automaticky zdedený; Idempotency-Key v
	// zmluve NEmá → idempotency middleware ostáva inertný, rovnako ako ack DELETE).
	// Jedna cesta {section} = chi URL parameter (shared handler pre všetky 3
	// sekcie); handler overí whitelist {triage,models,notifications}, neznáma →
	// 404 (configSectionParam).
	if s.configControl != nil {
		s.router.Get("/api/v1/config/{section}", s.protectRead(s.handleConfigGet, LevelEditor))
		s.router.Method(http.MethodPut, "/api/v1/config/{section}",
			s.protectMutating(http.HandlerFunc(s.handleConfigPut), endpointConfigPut, LevelEditor))
	}
}

// routesRead — registrácia Read API skupín rout (requirement
// §2.7.1 vrstva 1): anomalies → problems (+ occurrences) → investigations
// (+ report) → acknowledgements → stats, každú skupinu gateuje jej seam;
// vyčlenené z routes kvôli advisory gocyclo limitu (#47 requirement S10).
func (s *Server) routesRead() {
	// Read API (requirement, §2.7.1 vrstva 1) — kazdú skupinu
	// rout gateuje jej seam: bez nasadenia sa NEREGISTRUJE (404 je poctivejšia
	// neprítomnosť než prázdny zoznam tváriaci dáta — kultúra /metrics a
	// flows). Iná metóda na zaregistrovanej ceste = 405 (chi, decision record A1).
	// Occurrences route má CESTU pri probléme, no RIADKY číta anomaly seam
	// (E-01); chýbajúci anomaly seam pri registrovanej route je wiring chyba
	// → handler odpovie 500 (hlasné, nie tichá 404 — kultúra cursorGuard).
	if s.anomalies != nil {
		s.router.Get("/api/v1/anomalies", s.protectRead(s.handleAnomaliesList, LevelViewer))
		s.router.Get("/api/v1/anomalies/{id}", s.protectRead(s.handleAnomalyDetail, LevelViewer))
	}
	if s.problems != nil {
		s.router.Get("/api/v1/problems", s.protectRead(s.handleProblemsList, LevelViewer))
		s.router.Get("/api/v1/problems/{id}", s.protectRead(s.handleProblemDetail, LevelViewer))
		s.router.Get("/api/v1/problems/{id}/occurrences", s.protectRead(s.handleProblemOccurrences, LevelViewer))
	}
	if s.investigations != nil {
		s.router.Get("/api/v1/investigations", s.protectRead(s.handleInvestigationsList, LevelViewer))
		s.router.Get("/api/v1/investigations/{id}", s.protectRead(s.handleInvestigationDetail, LevelViewer))
		s.router.Get("/api/v1/investigations/{id}/report", s.protectRead(s.handleInvestigationReport, LevelViewer))
	}
	if s.acks != nil {
		s.router.Get("/api/v1/acknowledgements", s.protectRead(s.handleAcknowledgementsList, LevelViewer))
	}
	if s.stats != nil {
		s.router.Get("/api/v1/stats", s.protectRead(s.handleStats, LevelViewer))
	}
}

// routesAdmin — registrácia admin rout (requirements S6
// Layer 3, rola admin): audit log → runtime GET+PUT →
// reprocess → maintenance → usage; vyčlenené z routes() kvôli advisory
// gocyclo limitu (#47 requirement S10).
func (s *Server) routesAdmin() {
	// Audit log mutácií (requirement) — admin-only read
	// (x-required-role admin, D4). Gateovaný audit seamom: bez nasadenia sa
	// route NEREGISTRUJE (404, rovnaká kultúra ako read seam-y). protectRead s
	// LevelAdmin = 401 bez tokenu / 403 pod úrovňou / 200 pre admin (RBAC matica).
	if s.audit != nil {
		s.router.Get("/api/v1/admin/audit", s.protectRead(s.handleAdminAudit, LevelAdmin))
	}
	// DLQ prehľad (requirement, S1; E-17, §14 GAP-7): admin-only
	// read nad store.DeadLetterRepository.ListRecent (issue kontrakt: limit
	// 1..100 default 20). Gateovaný seamom — bez nasadenia sa route
	// NEREGISTRUJE (404, rovnaká kultúra ako audit/usage). protectRead
	// s LevelAdmin = 401 bez tokenu / 403 pod úrovňou / 200 pre admin (RBAC
	// matica: viewer 403, editor 403, admin 200 — AK-1).
	if s.deadLetters != nil {
		s.router.Get("/api/v1/admin/dead-letters", s.protectRead(s.handleAdminDeadLetters, LevelAdmin))
	}
	// DLQ requeue (requirement, S3; AK-3): admin-only mutácia nad tou
	// istou E-17. Gateovaný mutačným seamom — bez nasadenia sa NEREGISTRUJE
	// (404, seam-kultúra). protectMutating(…, LevelAdmin) = reťaz
	// auth → ratelimit → idem → audit → handler: Idempotency-Key druhý raz
	// padá v idem (409) PRED mutáciou ⇒ jediný vykonaný requeue; audit_log
	// záznam nesie skutočný endpoint (auditEntry). Requeue je manuálne
	// rozhodnutie operátora, NIE agent tool.
	if s.deadLetterRequeuer != nil {
		requeue := s.protectMutating(http.HandlerFunc(s.handleAdminDeadLetterRequeue), endpointAdminDeadLetterRequeue, LevelAdmin)
		s.router.Method(http.MethodPost, "/api/v1/admin/dead-letters/{id}/requeue", requeue)
	}
	// Admin runtime slider + maintenance + reprocess + usage (requirement S6, issue
	// #47, Layer 3) — každý endpoint gateovaný vlastným seamom
	// (nil ⇒ route sa NEREGISTRUJE ⇒ 404, rovnaká kultúra ako admin/audit).
	// protectRead(…, LevelAdmin) pre GET (runtime, usage) a protectMutating(…,
	// LevelAdmin) pre mutácie (runtime PUT, reprocess POST, maintenance POST) =
	// RBAC matica (admin rola). Mutácie idú celým reťazcom auth → ratelimit →
	// idem → audit → handler (protectMutating); runtime GET+PUT zdieľajú cestu
	// (chi Get + Method PUT, rovnaký režim ako config GET+PUT).
	if s.runtimeControl != nil {
		s.router.Get("/api/v1/admin/runtime", s.protectRead(s.handleAdminRuntimeGet, LevelAdmin))
		s.router.Method(http.MethodPut, "/api/v1/admin/runtime",
			s.protectMutating(http.HandlerFunc(s.handleAdminRuntimePut), endpointAdminRuntimePut, LevelAdmin))
	}
	if s.reprocessControl != nil {
		reprocess := s.protectMutating(http.HandlerFunc(s.handleAdminReprocess), endpointAdminReprocess, LevelAdmin)
		s.router.Method(http.MethodPost, "/api/v1/admin/reprocess", reprocess)
	}
	if s.maintenanceControl != nil {
		maintenance := s.protectMutating(http.HandlerFunc(s.handleAdminMaintenance), endpointAdminMaintenance, LevelAdmin)
		s.router.Method(http.MethodPost, "/api/v1/admin/maintenance", maintenance)
	}
	if s.usageReader != nil {
		s.router.Get("/api/v1/admin/usage", s.protectRead(s.handleAdminUsage, LevelAdmin))
	}
}

// routesStream — registrácia SSE prúdu investigácie (requirement)
// vyčlenené z routes kvôli advisory gocyclo limitu (#47 requirement S10).
func (s *Server) routesStream() {
	// SSE stream (requirement) — gateuje ho zdroj eventov (s.stream): bez
	// nasadenia sa route NEREGISTRUJE (404, rovnaká kultúra ako /metrics a read
	// seams). Viewer+ routing, ale pre-requirement bez auth middleware —
	// autentifikáciu diváka (stream_ticket = pre-auth kontrakt, S1) rieši sám
	// handler, nie middleware.
	if s.stream != nil {
		// Stream = viewer (S3 swaps skutočný subject do identity; tento step
		// ponecháva anonymousSubject handling nedotknutú, iba sprístupňuje
		// kontextový kľúč cez IdentityFrom).
		s.router.Get("/api/v1/investigations/{id}/stream", s.protectRead(s.handleStream, LevelViewer))
	}
}

// routesGUI — registrácia HTML GUI rout (requirement, §2.7.5)
// vyčlenené z routes() kvôli advisory funlen limitu. Guard: montuje sa IBA keď
// sú nasadené VŠETKY tri GUI komponenty (store + flow + renderer); inak sa HTML
// route NEREGISTRUJÚ (404 parita, rovnaká seam-kultúra ako /metrics).
//
// Poradie registrácií (identické s pôvodným zámerom, invarianta F16 — GUI mimo
// /api/v1):
//   - /login, /gui/callback, /logout — login flow (PKCE), BEZ session middleware
//     (ešte niet identity; session sa mintne až v callback);
//   - 5 view rout — session middleware (SessionMiddleware injectne overenú
//     identitu do identityKey{}, auth.go) + per-view role guard (guiGuard);
//   - /static/* — embedded assety (web.Assets: htmx/app.css, NO CDN; Alpine.js
//     odstránený v M7 P3, decision record)
//     StripPrefix + http.FileServerFS nad fs.Sub = path-traversal-safe
//     (FileServerFS neakceptuje „..", §2.7.5).
func (s *Server) routesGUI() {
	if s.guiSessionStore == nil || s.guiLoginFlow == nil || s.guiViewRenderer == nil {
		return
	}
	// Session middleware: z cookie (httpOnly) vytiahne sedenie a injectne
	// overenú identitu do identityKey{} — IdentityFrom/role tak fungujú pre HTML
	// views rovnako ako pre Bearer (session = iný zdroj identity, nie nová).
	session := s.guiSessionStore.SessionMiddleware
	s.routesGUILoginFlow()
	s.routesGUIReadViews(session)
	s.routesGUIActions(session)
	s.routesGUIInvestigationViews(session)
	s.routesGUIConfigAdmin(session)
	s.routesGUIReviewQueue(session)
	s.routesGUIQuality(session)
	// Statické assety: /static/* z web.Assets (embedded, NO CDN). StripPrefix
	// + http.FileServerFS nad fs.Sub (web package už ostrihol assets/static) =
	// path-traversal-safe; neznámy asset obslúži FileServerFS (404), nie
	// writeProblem (statický zdroj nie je REST operácia, mirror docs.go).
	s.router.Mount("/static", http.StripPrefix("/static", http.FileServerFS(web.Assets)))
}

// routesGUILoginFlow - login/logout registrations of routesGUI: PKCE login
// redirect, callback and GET/POST logout. Session middleware stays off this
// chain: identity does not exist yet - the session is minted in the callback.
func (s *Server) routesGUILoginFlow() {
	// Login flow (PKCE redirect na Keycloak) — bez session, lebo identita ešte
	// neexistuje (mintne sa až v callback po výmene kódu, gui_login.go).
	s.router.Get("/login", s.guiLoginFlow.handleLogin)
	s.router.Get("/gui/callback", s.guiLoginFlow.handleCallback)
	s.router.Get("/logout", s.guiLoginFlow.handleLogout)
	// POST /logout (D1, §3.1 "Sign out (POST /logout)"): tá istá
	// handleLogout logika ako GET /logout (Destroy + expire cookie + redirect /),
	// len iná metóda — dropdownové "Sign out" je formulár (method="post"), nie
	// GET odkaz, aby logout bol mutácia (nie cache-able GET, žiadny CSRF GET).
	// Reťaz BEZ session middleware (mirror GET /logout: identita sa číta priamo
	// z cookie, Destroy je idempotentný). Cesta mimo /api/v1 (F16).
	s.router.Post("/logout", s.guiLoginFlow.handleLogout)
}

// routesGUIReadViews - always-on authenticated GET views of routesGUI
// (dashboard, problems, nav-health chip, API access guide) plus the polling
// partials helper; every route keeps the session->guiGuard chain it had inline.
func (s *Server) routesGUIReadViews(session func(http.Handler) http.Handler) {
	// 5 role-gated views: session middleware (identity) + handler-level guard
	// (security gate). Poradie guardov: session skôr než view handler. chi.Get
	// berie http.HandlerFunc; session(...) vracia http.Handler, preto .ServeHTTP
	// (method value = func(w, r), assignable na http.HandlerFunc, rovnako ako
	// nemontovaná vetva protectRead vracia pôvodný HandlerFunc).
	// GET / (dashboard) a GET /problems sú od requirement Server-metódy (gui_data.go)
	// majú prístup k čítacím seamom (s.stats/s.problems/s.investigations), ktoré
	// viewRenderer nepozná (D1). session middleware identické ako predtým.
	// GET /problems (statické) + GET /problems/{id} (parametrické): chi dáva
	// prioritu statickému segmentu, takže /problems trafí list a /problems/{id}
	// detail — žiadny konflikt (overené v gui_data_integration_test S3).
	s.router.Get("/", session(http.HandlerFunc(s.handleGUIDashboard)).ServeHTTP)
	s.router.Get("/problems", session(http.HandlerFunc(s.handleGUIProblems)).ServeHTTP)
	s.router.Get("/problems/{id}", session(http.HandlerFunc(s.handleGUIProblemDetail)).ServeHTTP)
	// GET /partials/nav-health (D2, session-auth viewer+): vráti health
	// chip partial (block "navHealthChip", nav_health.html) — identické HTML ako
	// layout-embed. Reťaz session→guiGuard(LevelViewer): unauth⇒302 /login (rovnaký
	// režim ako GET views), below⇒403. Handler guiHealthChipFrom(s.health) = ten
	// istý HealthStatus() seam čo /admin (M2, 0 nových query); nil seam ⇒ úprimná
	// neprítomnosť (health-unknown fallback, žiadny outbox badge). Cesta existuje
	// pre GUI test seam + budúci HTMX polling (bez JS fetch, M3). Registrovaná VŽDY
	// (nie seam-gated, health nezávisí od dátového zdroja — rovnaká always-on parita
	// ako GET views). chi {id} precedencia: /partials/nav-health je statický dvoj-
	// segmentový path, nekoliduje s /problems/{id} ani /investigations/{id}.
	s.router.Get("/partials/nav-health", session(http.HandlerFunc(s.handleGINavHealthPartial)).ServeHTTP)
	// GET /api-access — variant 1: „z nuly na funkčný curl" návod
	// (Keycloak client_credentials, copy-to-clipboard). Viewer+ (každá prihlásená
	// rola); MIMO /api/v1 (F16). Issuer prázdny ⇒ handler vráti 404 a layout
	// odkaz nevykreslí (sekcia AJ link skryté bez namontovaného auth). Register
	// je VŽDY keď je GUI namontované (dáta sú statické, žiadny seam) — rovnaká
	// always-on parita ako GET views; chi statický jedno-segmentový path
	// nekoliduje s /problems/{id} ani /investigations/{id}.
	s.router.Get("/api-access", session(http.HandlerFunc(s.handleGUIAPIAccess)).ServeHTTP)
	// Polling partials (P3 S4): GET /partials/dashboard-kpi + GET
	// /partials/problems vyčlenené do routesGUIPartial, aby routesGUI ne prekročil
	// funlen (statements) — rovnaký dôvod ako routesGUIConfigAdmin (:666). Reťaz
	// session→guiGuard(LevelViewer) (rovnaký režim ako /partials/nav-health), cesty
	// VŽDY (nie seam-gated). chi {id} precedencia: /partials/dashboard-kpi +
	// /partials/problems sú statické dvoj-segmentové pathy (/partials/{static}),
	// nekolidujú s /problems/{id} ani /investigations/{id} (rovnaký dôvod ako
	// /partials/nav-health vyššie).
	s.routesGUIPartial(session)
}

// routesGUIActions - editor+ GUI mutation registrations of routesGUI
// (investigate, cancel, acknowledge); shared seams still gate each route and
// the session->guiProtectAction->handler chain is identical to the inline form.
func (s *Server) routesGUIActions(session func(http.Handler) http.Handler) {
	// Editor+ mutujúce akcie (S4, requirement): POST /problems/{id}/investigate +
	// POST /problems/{id}/acknowledge. Reťaz session→audit→guard→handler
	// (frozen-spec D2): session (vonkajšia, injectne identitu) → guiProtectAction
	// (audit vnútri, nil audit = bez auditu) → handler, kde guiActionGuard beží
	// vnútri (gui_data.go). authenticator/ratelimit/idempotency sa NEaplikujú
	// (browser formuláre, session identita; D2 dokumentné, anti-redundancia ostáva
	// na seam 429). Obe route gateuje shared seam (nil ⇒ NEREGISTRUJÚ ⇒ 404,
	// rovnaká seam-kultúra ako api mutácie server.go:378/403): investigationActions
	// / problemAckCtl. Cesty sú MIMO /api/v1 (F16 invarianta). chi {id} precedencia:
	// /problems/{id}/investigate sa neprebije so statickým /problems (overené S1).
	if s.investigationActions != nil {
		investigate := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIProblemInvestigate), endpointGUIProblemInvestigate))
		s.router.Method(http.MethodPost, "/problems/{id}/investigate", investigate)
		// zrušenie bežiaceho behu (editor+) — ten istý seam a ten
		// istý reťaz ako investigate (session→guiProtectAction→handler, kde
		// guiActionGuard beží vnútri). MIMO /api/v1 (F16).
		cancel := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIInvestigationCancel), endpointGUIInvestigationCancel))
		s.router.Method(http.MethodPost, "/investigations/{id}/cancel", cancel)
	}
	if s.problemAckCtl != nil {
		acknowledge := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIProblemAcknowledge), endpointGUIProblemAcknowledge))
		s.router.Method(http.MethodPost, "/problems/{id}/acknowledge", acknowledge)
	}
}

// routesGUIInvestigationViews - investigation detail surfaces of routesGUI
// (detail, evidence excerpt, theme toggle, SSE stream, feedback); registration
// order is preserved verbatim - the theme toggle sits between evidence and
// stream in the original sequence.
func (s *Server) routesGUIInvestigationViews(session func(http.Handler) http.Handler) {
	// GET /investigations/{id} je od requirement Server-metóda (gui_investigation.go
	// D4): má prístup k čítaciemu seamu s.investigations (GetInvestigation +
	// GetReport/ListHypotheses/ListEvidence), ktorý viewRenderer nepozná (D1) —
	// rovnaký dôvod ako presun /problems na Server-metódy v requirement. session
	// middleware identické ako predtým (injectne identitu pre guiGuard).
	s.router.Get("/investigations/{id}", session(http.HandlerFunc(s.handleGUIInvestigationDetail)).ServeHTTP)
	// GET /investigations/{id}/evidence/{evidence_id} — item-bound excerpt
	// dôkazu (UI-11, MIMO /api/v1 — F16): dôkaz sa vydá len keď
	// patrí tejto investigácii, cudzí ⇒ 404 (nikdy iný excerpt). Gateuje
	// evidenceExcerpt seam (nil ⇒ NEREGISTRUJE ⇒ 404, seam-kultúra). Čítanie
	// (viewer+) — session middleware + guiGuard vnútri handlera.
	if s.evidenceExcerpt != nil {
		s.router.Get("/investigations/{id}/evidence/{evidence_id}",
			session(http.HandlerFunc(s.handleGUIInvestigationEvidence)).ServeHTTP)
	}
	// Editor+/viewer+ prezentačná mutácia (D3): POST /theme — prepne
	// vizuálnu tému (cookie `theme`, 303 späť na referer). Reťaz session→guard:
	// session (vonkajšia, injectne identitu) → handleGUIThemeToggle, kde
	// guiGuard(LevelViewer) rieši unauth⇒302 /login (rovnaký režim ako GET views,
	// nie guiActionGuard: téma je prezentačný stav, viewer+ stačí, M7). Cesta MIMO
	// /api/v1 (F16); route registrovaná VŽDY (nie seam-gated, téma nezávisí od
	// dátového zdroja — rovnaká always-on parita ako GET views). chi {id} precedencia:
	// /theme je statický jedno-segmentový path, nekoliduje s /investigations/{id}.
	s.router.Post("/theme", session(http.HandlerFunc(s.handleGUIThemeToggle)).ServeHTTP)
	// GET /investigations/{id}/stream — živý SSE log pre GUI (requirement S3, UC-04)
	// mimo /api/v1 (F16). Gateovaný s.stream != nil (seam parita, mirror routesStream):
	// bez nasadeného zdroja eventov sa route NEREGISTRUJE (404). Session middleware
	// (identity) + handler-level guiGuard (viewer+); handler overuje session identitou
	// namiesto jednorazového lístka (handleGUIInvestigationStream, gui_investigation.go).
	if s.stream != nil {
		s.router.Get("/investigations/{id}/stream",
			session(http.HandlerFunc(s.handleGUIInvestigationStream)).ServeHTTP)
	}
	// Editor+ mutujúca akcia (requirement S4): POST /investigations/{id}/feedback.
	// Reťaz session→audit→guard→handler (frozen-spec D2): session (vonkajšia,
	// injectne identitu) → guiProtectAction (audit vnútri, nil audit = bez auditu)
	// → handler, kde guiActionGuard beží vnútri (gui_data.go). authenticator/
	// ratelimit/idempotency sa NEaplikujú (browser formuláre, session identita;
	// D2 dokumentné, anti-redundancia ostáva na seam 429). Route gateuje shared
	// feedback seam (nil ⇒ NEREGISTRUJE ⇒ 404, rovnaká seam-kultúra ako api mutácie
	// server.go:397 a GUI investigate/ack server.go:584). Cesta MIMO /api/v1 (F16).
	if s.feedback != nil {
		feedback := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIInvestigationFeedback), endpointGUIInvestigationFeedback))
		s.router.Method(http.MethodPost, "/investigations/{id}/feedback", feedback)
	}
}

// routesGUIConfigAdmin — requirement (GitLab #51, UC-13/14/15) GET + POST route-group
// pre /config (editor+) a /admin (admin), MIMO /api/v1 (invarianta F16). GET
// views registrované VŽDY (D2: nil seam ⇒ sekcia „—", HTTP 200, nikdy 500 za
// chýbajúce dáta); 7 mutačných POST route (requirement pridáva DLQ requeue) gateuje
// vlastný seam (nil ⇒ NEREGISTRUJÚ ⇒ 404, seam-kultúra server.go). Reťaz session→audit→guard→handler:
// config PUT + mute CRUD cez guiProtectAction + guiActionGuard (editor+), admin
// runtime/maintenance/reprocess cez guiProtectAction + guiActionGuardLevel
// (LevelAdmin, D5). chi {id} precedencia: /config/mute-rules/{id}/delete sa
// neprebije so statickým /config/mute-rules (overené S1, rovnaký dôvod ako
// /problems vs /problems/{id}); GET /admin je statická cesta, POST {id} iná.
func (s *Server) routesGUIConfigAdmin(session func(http.Handler) http.Handler) {
	// UI-18 (krok 1+2): konsolidovaná obrazovka Správa + 302 z
	// legacy GET obrazoviek. /sprava = viewer+ (sekcie sa renderujú per rola —
	// #config editor+, #outbox/#admin admin); legacy GET routy si ponechávajú
	// PÔVODNÝ guard (/config editor+, /admin admin) a presmerujú na
	// /sprava#<sekcia> s prenosom query (?days, ?service/?flow). POST akcie
	// nižšie sú NEZMENENÉ (žiadny redirect, žiadna zmena guardu).
	s.router.Get("/sprava", session(http.HandlerFunc(s.handleGUISprava)).ServeHTTP)
	s.router.Get("/config", session(http.HandlerFunc(s.handleGUIConfigRedirect)).ServeHTTP)
	s.router.Get("/admin", session(http.HandlerFunc(s.handleGUIAdminRedirect)).ServeHTTP)
	// G1 inline-refresh partially: GET /partials/mute-rules-table +
	// /partials/config-sections (editor+, single source of truth s config.html) a
	// /partials/admin-runtime + /partials/admin-maintenance (admin, single source
	// of truth s admin.html). Reťaz session→guiGuard(want) (rovnaký režim ako
	// GET /config / GET /admin, nie guiActionGuard); payload = guiConfigPayload /
	// guiAdminPayload (nil-safe, úprimná absencia). Cesty registrované VŽDY (nie
	// seam-gated, mirror /partials/problems), chi statický 2-segment
	// (/partials/{static}) nekoliduje s /config/{section} ani /problems/{id}.
	// Section listener (hx-trigger="<event> from:body" + hx-get + hx-swap=outerHTML)
	// spustený HX-Trigger hlavičkou z mutujúceho handlera (guiHXTrigger).
	s.router.Get("/partials/mute-rules-table", session(http.HandlerFunc(s.handleGUIPartialMuteRules)).ServeHTTP)
	s.router.Get("/partials/config-sections", session(http.HandlerFunc(s.handleGUIPartialConfigSections)).ServeHTTP)
	s.router.Get("/partials/admin-runtime", session(http.HandlerFunc(s.handleGUIPartialAdminRuntime)).ServeHTTP)
	s.router.Get("/partials/admin-maintenance", session(http.HandlerFunc(s.handleGUIPartialAdminMaintenance)).ServeHTTP)
	if s.configControl != nil {
		configPut := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIConfigPut), endpointGUIConfigPut))
		s.router.Method(http.MethodPost, "/config/{section}", configPut)
	}
	if s.muteRuleCtl != nil {
		muteCreate := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIConfigMuteCreate), endpointGUIConfigMuteCreate))
		s.router.Method(http.MethodPost, "/config/mute-rules", muteCreate)
		muteDelete := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIConfigMuteDelete), endpointGUIConfigMuteDelete))
		s.router.Method(http.MethodPost, "/config/mute-rules/{id}/delete", muteDelete)
	}
	if s.runtimeControl != nil {
		runtimeSet := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIAdminRuntime), endpointGUIAdminRuntime))
		s.router.Method(http.MethodPost, "/admin/runtime", runtimeSet)
	}
	if s.maintenanceControl != nil {
		maintenanceSet := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIAdminMaintenance), endpointGUIAdminMaintenance))
		s.router.Method(http.MethodPost, "/admin/maintenance", maintenanceSet)
	}
	if s.reprocessControl != nil {
		reprocess := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIAdminReprocess), endpointGUIAdminReprocess))
		s.router.Method(http.MethodPost, "/admin/reprocess", reprocess)
	}
	// requirement DLQ requeue (admin+): manuálne rozhodnutie operátora
	// vrátiť zahodenú investigáciu do fronty (mimo /api/v1, F16); gate =
	// deadLetterRequeuer seam (nil ⇒ route sa NEREGISTRUJE ⇒ 404).
	if s.deadLetterRequeuer != nil {
		dlqRequeue := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIDeadLetterRequeue), endpointGUIDeadLetterRequeue))
		s.router.Method(http.MethodPost, "/admin/dead-letters/{id}/requeue", dlqRequeue)
	}
}

// routesGUIReviewQueue — review finding S5 review queue GUI (S-R2/S-R3)
// MIMO /api/v1 (invarianta F16). GET /review-queue registrovaná VŽDY (D2: nil
// seam ⇒ 200 s úprimnou absenciou); akčné POST route gateuje reviewQueue seam
// (nil ⇒ NEREGISTRUJÚ ⇒ 404, seam-kultúra server.go). Reťaz session→audit→
// guard→handler: session (vonkajšia, injectne identitu) → guiProtectAction
// (audit vnútri, nil audit = bez auditu; AK-5 stopa kto/kedy) → handler, kde
// guiActionGuard (editor+) beží vnútri. chi {id} precedencia: statické
// /review-queue nekoliduje s /review-queue/{id}/{action} (rôzny počet segmentov).
//
// UI-10 (LD3): 4 pôvodné akčné cesty (confirm /downgrade
// /reinvestigate /close) sú NAHRADENÉ jednou /decide (akcia v tele) + pribudli
// /undo (5 s okno, ten istý actor) a /claim (prevzatie bodu). Staré cesty sa
// ZÁMERNE neregistrujú — dve cesty k tomu istému rozhodnutiu by znamenali dve
// miesta, kde môže vzniknúť rozhodnutie bez 2-krokového PROVEN guardu.
func (s *Server) routesGUIReviewQueue(session func(http.Handler) http.Handler) {
	s.router.Get("/review-queue", session(http.HandlerFunc(s.handleGUIReviewQueue)).ServeHTTP)
	// GET /review-queue/{id}/evidence/{evidence_id} — item-bound excerpt dôkazu
	// (UI-11): dôkaz patrí investigácii review bodu
	// (review_queue.investigation_id) alebo sa nevydá vôbec (cudzí ⇒ 404).
	// Gateuje evidenceExcerpt seam (nil ⇒ NEREGISTRUJE ⇒ 404); čítanie je
	// viewer+ a route NEpotrebuje reviewQueue seam — adaptér číta review bod
	// priamo zo store (nič nemutuje). MIMO /api/v1 (F16).
	if s.evidenceExcerpt != nil {
		s.router.Get("/review-queue/{id}/evidence/{evidence_id}",
			session(http.HandlerFunc(s.handleGUIReviewQueueEvidence)).ServeHTTP)
	}
	if s.reviewQueue == nil {
		return
	}
	decide := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIReviewQueueDecide), endpointGUIReviewQueueDecide))
	s.router.Method(http.MethodPost, "/review-queue/{id}/decide", decide)
	undo := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIReviewQueueUndo), endpointGUIReviewQueueUndo))
	s.router.Method(http.MethodPost, "/review-queue/{id}/undo", undo)
	claim := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIReviewQueueClaim), endpointGUIReviewQueueClaim))
	s.router.Method(http.MethodPost, "/review-queue/{id}/claim", claim)
}

// routesGUIQuality — review finding S6 GUI kvality (AK-2 trigger z UI
// FS-4 posledná arbitráž + trigger), MIMO /api/v1 (invarianta F16). GET
// quality je od UI-18 legacy presmerovanie → 302 /sprava#kvalita
// (guard zostáva viewer+, sekcia #kvalita je viewer+); trigger POST
// /quality/arbitration/run gateuje qualityArbitrationRunner seam
// (nil ⇒ NEREGISTRUJE ⇒ 404, seam-kultúra server.go) a je NEZMENENÝ. Reťaz
// session→audit→guard→handler: session (vonkajšia, injectne identitu) →
// guiProtectAction (audit vnútri, nil audit = bez auditu; AK-4 stopa kto/kedy)
// → handler, kde guiActionGuard (editor+) beží vnútri. chi precedencia:
// statické /quality nekoliduje s /quality/arbitration/run (rôzny počet segmentov).
func (s *Server) routesGUIQuality(session func(http.Handler) http.Handler) {
	s.router.Get("/quality", session(http.HandlerFunc(s.handleGUIQualityRedirect)).ServeHTTP)
	if s.qualityArbitrationRunner == nil {
		return
	}
	run := session(s.guiProtectAction(http.HandlerFunc(s.handleGUIQualityArbitrationRun), endpointGUIQualityArbitrationRun))
	s.router.Method(http.MethodPost, "/quality/arbitration/run", run)
}

// routesGUIPartial — P3 S4: GET polling partials (partials/dashboard-kpi
// + /partials/problems), MIMO /api/v1 (invarianta F16). Registrované VŽDY (nie
// seam-gated, mirror /partials/nav-health: guiDashboardKPI aj guiProblemsData sú
// fully nil-safe, D5/D3 «—» pattern). Reťaz session→guiGuard(LevelViewer): unauth⇒302
// /login, below⇒403 (rovnaký režim ako GET views). Vyčlenené z routesGUI do helperu,
// aby routesGUI ne prekročil funlen (statements) — rovnaký dôvod ako routesGUIConfigAdmin.
// chi {id} precedencia: obe cesty sú statické dvoj-segmentové pathy (/partials/{static}),
// nekolidujú s /problems/{id} ani /investigations/{id} (overené S1, rovnaký dôvod ako
// /partials/nav-health).
func (s *Server) routesGUIPartial(session func(http.Handler) http.Handler) {
	s.router.Get("/partials/dashboard-kpi", session(http.HandlerFunc(s.handleGUIPartialDashboardKPI)).ServeHTTP)
	s.router.Get("/partials/problems", session(http.HandlerFunc(s.handleGUIPartialProblems)).ServeHTTP)
}

// protectRead — reťazec pre čítacie route vrstvy 1 (viewer/editor): ak je
// nasadený authenticator (WithAuthenticator), obalí handler RequireLevel
// middleware; inak handler prejde bezo zmeny (nil = nemontované, open parita
// s requirement — preto unit testy bez authenticatoru prechádzajú nezmenené).
// Vracia http.HandlerFunc, aby zostal použiteľný v chi Get (ten HandlerFunc,
// nie Handler — rovnako ako nemontovaná vetva vracia pôvodný handler).
func (s *Server) protectRead(h http.HandlerFunc, want RoleLevel) http.HandlerFunc {
	if s.authenticator == nil {
		return h
	}
	return http.HandlerFunc(s.authenticator.RequireLevel(want)(h).ServeHTTP)
}

// protectMutating — reťazec pre mutujúce route (POST/PUT/DELETE) v poradí
// auth → ratelimit → idem → handler (frozen-spec S2). Idempotency (S8) ostáva
// najbližšie handleru; per-subject rate limit (subject z identity) a RBAC
// (401/403) sa pripoja až po ňom a IBA keď je nasadený authenticator — inak by
// rate limit nemal z čoho brať subject (coupling, ADR D3). Rovnaká nil =
// nemontované kultúra ako protectRead.
func (s *Server) protectMutating(h http.Handler, endpoint string, want RoleLevel) http.Handler { //nolint:unparam // dnes všetky mutujúce route = editor (U4 matica), want preto vždy LevelEditor; parameter ostáva pre budúce admin mutácie (Layer 3), rovnako ako writeJSON zostáva generický.
	// Audit je VNÚTRI reťazca, najbližšie handleru (frozen-spec D6): obalíme
	// handler PRVÝ (auditEntry beží ako posledný pred handlerom), až potom idem
	// a auth/ratelimit — request teda tečie auth → ratelimit → idem → AUDIT →
	// handler. Replayed (409) požiadavky padajú v idem SKÔR než audit ⇒ žiadny
	// audit záznam (AC4). nil audit = middleware sa neaplikuje (open parita).
	if s.audit != nil {
		h = s.auditEntry(h, endpoint)
	}
	if s.idem != nil {
		h = s.idempotent(h, endpoint)
	}
	if s.authenticator != nil {
		if s.rateLimiter != nil {
			h = s.rateLimiter.limit(h)
		}
		h = s.authenticator.RequireLevel(want)(h)
	}
	return h
}

// ServeHTTP — implementuje http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

type healthResponse struct {
	Status  string `json:"status"`
	Service string `json:"service"`
	// build_sha / build_time / schema_version — identita bežiaceho buildu
	// (review finding D-1). Liveness musí vedieť povedať, KTORÝ image beží
	// demo 2026-10-21 bežal ccedec0f, fix #209 bol zmergovaný 2026-10-22 a
	// regresia ostala bez signálu. Vždy prítomné (žiadny omitempty) —
	// neinjektovaný build nesie "unknown", čo je merateľný stav.
	BuildSHA      string `json:"build_sha"`
	BuildTime     string `json:"build_time"`
	SchemaVersion string `json:"schema_version"`
	// deps — F-803 agregát (db|loki|llm|keycloak|smtp → stav); nil = seam
	// nenasadenný (starý tvar odpovede, `omitempty` polia vynechá).
	Deps map[string]string `json:"deps,omitempty"`
	// OutboxDepth / OldestPendingSeconds / PendingCount — D5/D6 outbox
	// povrch. `omitempty` drží starý tvar pri nil seame (0 by inak tvrdilo
	// prázdnu frontu, hoci outbox sa nesleduje) — pointery rozlišujú
	// „nesledované" od „nula pending".
	OutboxDepth          *int     `json:"outbox_depth,omitempty"`
	OldestPendingSeconds *float64 `json:"oldest_pending_seconds,omitempty"`
	PendingCount         *int     `json:"pending_count,omitempty"`
	// Reason — dôvod eskalovaného výpadku (D4, review finding AK-2).
	// `omitempty`: bez trvajúceho výpadku pole v tele NIE JE (starý tvar
	// odpovede aj čistý stav ostávajú bez šumu); prítomné = operátor má
	// k dispozícii „od kedy" bez parsovania logov.
	Reason *string `json:"reason,omitempty"`
	// DeadLetterCount — počet notifikačných správ po N pokusoch v dead-letteri
	// (D6, review finding AK-1/AK-2). Rovnaký režim ako outbox polia
	// pointer s `omitempty` drží starý tvar pri nil seame a rozlišuje
	// „nesledované" od „nula dead-letterov" (explicitná 0 je merateľný stav).
	DeadLetterCount *int `json:"dead_letter_count,omitempty"`
}

// handleHealth — kube liveness sonda (F-803: /healthz NIKDY nepadá na
// externých závislostiach — to je /readyz; §2.10 „výpadok degraduje kvalitu,
// nikdy nezastaví službu"). So seamom (requirement S3, D5/D6) telo nesie agregát
// závislostí + outbox polia; bez seamu ostáva starý tvar. HTTP kód je VŽDY
// 200 (liveness) — stav závislostí sa reportuje v telá, nezastavuje proces.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	resp := healthResponse{Status: "ok", Service: domain.ServiceName}
	if s.health != nil {
		resp = healthResponseFrom(s.health.HealthStatus())
	}
	resp.applyBuildInfo(s.buildInfo())
	writeJSON(w, http.StatusOK, resp)
}

// applyBuildInfo — doplní identitu buildu do tela /healthz (review finding
// D-1). Jediné miesto pre obe vetvy odpovede (so seamom aj starý tvar), aby sa
// build_sha/build_time/schema_version nemohli rozísť medzi cestami.
func (r *healthResponse) applyBuildInfo(bi BuildInfo) {
	r.BuildSHA, r.BuildTime, r.SchemaVersion = bi.SHA, bi.Time, bi.SchemaVersion
}

// healthResponseFrom — HealthStatus → JSON telo. Deps map sa skladá z riadkov
// v poradí montáže (mapa v Go nemá poradie, ale JSON serializácia kjó v inej
// podobe; poradie sem nepatrí — kontrakt je MNOŽINA dep → state, rovnako ako
// F-803 reťazec).
func healthResponseFrom(st HealthStatus) healthResponse {
	resp := healthResponse{Status: "ok", Service: domain.ServiceName}
	if len(st.Deps) > 0 {
		resp.Deps = make(map[string]string, len(st.Deps))
		for _, d := range st.Deps {
			resp.Deps[d.Name] = d.State
		}
	}
	depth := st.OutboxDepth
	pending := st.PendingCount
	oldest := st.OldestPendingSeconds
	resp.OutboxDepth = &depth
	resp.PendingCount = &pending
	resp.OldestPendingSeconds = &oldest
	// D4 (review finding): prázdny dôvod sa NEposiela — `reason` v tele
	// znamená „toto je trvajúci výpadok", nie „nič sa nedeje".
	if st.Reason != "" {
		reason := st.Reason
		resp.Reason = &reason
	}
	// D6 (review finding): dead-letter počet je súčasťou agregátu, keď je
	// seam nasadený — admin karta aj operátorov prehľad čítajú to isté pole.
	deadLettered := st.DeadLetterCount
	resp.DeadLetterCount = &deadLettered
	return resp
}

type versionResponse struct {
	Service string `json:"service"`
	Version string `json:"version"`
	Go      string `json:"go"`
	// build_sha / build_time / schema_version — identita bežiaceho image
	// (review finding D-1), rovnaký kontrakt ako /healthz: hodnota
	// build_sha sa porovnáva s docker labelom image a `git rev-parse HEAD`.
	BuildSHA      string `json:"build_sha"`
	BuildTime     string `json:"build_time"`
	SchemaVersion string `json:"schema_version"`
}

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	bi := s.buildInfo()
	writeJSON(w, http.StatusOK, versionResponse{
		Service: domain.ServiceName, Version: domain.ServiceVersion, Go: goVersion(),
		BuildSHA: bi.SHA, BuildTime: bi.Time, SchemaVersion: bi.SchemaVersion})
}

// writeJSON zapíše JSON telo s HTTP kódom. `code` momentálne dostáva len
// StatusOK, ale helper zostáva zámerné generický — error cesty idú vlastným
// mechanizmom (writeProblem), nie týmto helperom.
func writeJSON(w http.ResponseWriter, code int, v any) { //nolint:unparam // helper zostáva generický pre budúce REST cesty; error cesty idú cez writeProblem.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fieldError — validačná chyba jedného poľa (§2.7.2: chyby vracajú
// errors[] s hintami poľa, aby sa agent opravil sám bez ľudského zásahu).
type fieldError struct {
	Field string `json:"field"`
	Hint  string `json:"hint"`
}

// problemDoc — RFC 9457 application/problem+json (§2.7.2 "Chyby").
// `errors[]` je rozšírenie nad RFC — dokument ho vyžaduje, RFC 9457 ďalšie
// členy dovoľuje. `RequiredRole` je ďalšie rozšírenie pre 403 (requirement, #45 S2)
// kanonické meno požadovanej úrovne ako reťazec, ktoré norma manduje verbatim
// („403 vráti required_role"; identicky) — property sa
// volá `required_role` presne podľa normy, nie `required` (research U5).
type problemDoc struct {
	Type   string       `json:"type"`
	Title  string       `json:"title"`
	Status int          `json:"status"`
	Detail string       `json:"detail,omitempty"`
	Errors []fieldError `json:"errors,omitempty"`
	// RequiredRole — požadovaná rola pre 403 (viewer/editor/admin); omitempty,
	// lebo 401/429 a bežné chyby ju nenosia.
	RequiredRole string `json:"required_role,omitempty"`
}

// writeProblem — chyba vo formáte RFC 9457. `type` je stabilný identifikátor
// triedy chyby (nie URL dokumentu — OpenAPI je requirement, tu držíme krátky
// typový reťazec, ktorý konzument stabilne rozlíši).
func writeProblem(w http.ResponseWriter, status int, title, detail string, errs []fieldError) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problemDoc{
		Type:   "about:blank",
		Title:  title,
		Status: status,
		Detail: detail,
		Errors: errs,
	})
}

// goVersion — runtime verzia (linker injection -X pri release buildoch).
var goVer = "dev"

func goVersion() string {
	return goVer
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 S4: mute rules GET/POST/DELETE /api/v1/config/mute-rules + MuteRuleReader/MuteRuleControl seam-y + WithMuteRules + route montáž)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #21 remediation-1 L2: POST /api/v1/config/mute-rules obalený s.idempotent keď s.idem != nil, mirror ack/rearm)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #46 S2: audit seam — AuditStore/AuditEntry + WithAuditStore + auditEntry middleware; protectMutating audit wrap innermost (idem→audit→handler), fail-closed 503 na Create chybe)

// Modified by AI Kilo, used model litellm/ornith-1.5 (#46 requirement S3: GET /api/v1/admin/audit route — protectRead(s.handleAdminAudit, LevelAdmin), gateované s.audit != nil)

// Modified by AI Kilo, used model litellm/glm-5.3-flash (#47 requirement S10: advisory lint refactor — internal/api/server.go routes split: routesFlows/routesMutations/routesRead/routesAdmin/routesStream graduates z routes, poradie registrácií + middleware attach + nil-seam gating identické)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #48 S3: GUI skeleton — guiSessionStore/guiLoginFlow/guiViewRenderer polia + WithWebGUI option + routesGUI (GET /login, /gui/callback, /logout, 5 session-gated role views, /static asset mount z web.Assets mimo /api/v1); viewRenderer per-view template set cache, guiGuard: unauth→302 /login, below-role→403 required_role)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #49 S1/4: routesGUI — GET / a GET /problems presmerované z viewRenderer-metód na Server-metódy (handleGUIDashboard/handleGUIProblems, gui_data.go) + pridaná GET /problems/{id} → handleGUIProblemDetail; session middleware identické, chi statická/parametrická precedencia)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #50 S3/5: routesGUI — nová GET /investigations/{id}/stream (SSE live log, UC-04, mimo /api/v1 F16), gate s.stream != nil (seam parita mirror routesStream) + session middleware, handler handleGUIInvestigationStream (gui_investigation.go); session identita = UC-04 "viewer+ token" arm namiesto jednorazového lístka)
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement #51: config/admin GUI views — S1–S6: routesGUI doplnené GET /config + GET /admin (Server-metódy handleGUIConfig/handleGUIAdmin, gui_config_admin.go) + gateované POST route pre config PUT/mute CRUD/admin runtime/maintenance/reprocess (session→guiProtectAction→guard→handler, mimo /api/v1 F16))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S1: GUI téma (D3) — routesGUI registruje POST /theme (session middleware + handleGUIThemeToggle, session-auth viewer+, mimo /api/v1 F16, always-on nie seam-gated; chi /theme statický 1-segment nekoliduje s /investigations/{id}))

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2: nav aktívny stav + user dropdown (D1) + dokončenie D3 toggle ovládania — routesGUI registruje POST /logout (tá istá handleLogout logika ako GET /logout, dropdown Sign out je method="post" formulár, §3.1 "Sign out (POST /logout)"), mimo /api/v1 F16)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S3: health chip (D2, F-803) — routesGUI registruje GET /partials/nav-health (session middleware + handleGINavHealthPartial, session-auth viewer+, mimo /api/v1 F16, always-on nie seam-gated; chi statický 2-segment nekoliduje s /problems/{id}); NewServer viaže s.guiViewRenderer.health = s.health po options (ten istý HealthStatus seam čo /admin, 0 nových query M2))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S2 P7: Server.guiQuorumWarning string → guiQuorumWarningParts []string (3 časti quorum warningu pre /config, P7))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirementx S4 G1: routesGUIConfigAdmin rozšírená o 4 GET inline-refresh partial route (GET /partials/mute-rules-table + /partials/config-sections editor+, GET /partials/admin-runtime + /partials/admin-maintenance admin, session→guiGuard(want), always-on nie seam-gated, chi statický 2-segment nekoliduje s /config/{section} ani /problems/{id}))

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S1: Server.deadLetters čítací DLQ seam (DeadLetterReader) + routesAdmin registruje GET /api/v1/admin/dead-letters (protectRead LevelAdmin, gate s.deadLetters != nil — nil ⇒ 404 seam-kultúra))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S2: Server.deadLetterRequeuer mutačný DLQ seam (DeadLetterRequeuer) + routesGUIConfigAdmin registruje POST /admin/dead-letters/{id}/requeue (session→guiProtectAction→guiActionGuardLevel(LevelAdmin), gate s.deadLetterRequeuer != nil — nil ⇒ 404))
// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3: routesAdmin — POST /api/v1/admin/dead-letters/{id}/requeue cez protectMutating(LevelAdmin): auth→ratelimit→idem→audit→handler; gate s.deadLetterRequeuer (nil ⇒ 404))
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D-1: /healthz + /version nesú build_sha/build_time/schema_version — identita bežiaceho image; Server.schemaVersion čítací seam)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5 D6/AK-2: healthResponse.DeadLetterCount (*int, dead_letter_count,omitempty) + healthResponseFrom mapovanie z HealthStatus.DeadLetterCount — /healthz telo nesie dead-letter počet pre admin kartu aj operátora; NotificationsUndelivered sa zámerne neprenáša)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S6: routesGUIQuality — GET /quality registrovaná vždy (nil seam ⇒ 200 úprimná absencia), POST /quality/arbitration/run gateovaný qualityArbitrationRunner seamom (nil ⇒ 404) a reťazou session→audit→guard→handler MIMO /api/v1)

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (UI-10 M1a: routesGUIReviewQueue registruje /review-queue/{id}/{decide,undo,claim} namiesto 4 pôvodných akčných ciest (LD3); JSON routesReviewQueue (api/v1/review-queue/{id}/{confirm,downgrade,reinvestigate,close}) ostáva bez zmeny kvôli AK-5 kontraktu)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/ornith-1.5 (POST /investigations/{id}/cancel route v `if s.investigationActions != nil` bloku — session→guiProtectAction(endpointGUIInvestigationCancel)→handleGUIInvestigationCancel, mirror investigate)

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (variant 1: GET /api-access route — session→handleGUIAPIAccess (viewer+, MIMO /api/v1 F16); register VŽDY keď GUI mounted, issuer prázdny ⇒ 404 + nav odkaz skrytý)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
