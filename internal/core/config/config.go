// Package config — konfigurácia služby z procesového prostredia
// (§4.3, requirement).
//
// Zodpovednosť balíka je úmyselne úzka (requirement, nič navyše)
//   - prečítať PLNÚ množinu premenných §4.3 a aplikovať jej defaulty
//   - validovať pri štarte (fail-fast): každá chýbajúca alebo neplatná hodnota
//     vráti chybu, ktorej text obsahuje MENO danej premennej (AC requirement
//     „nevalidná konfig = jasná chyba s názvom premennej“),
//   - exponovať seam pre „reload bez restartu“ concurreny slider
//     (RuntimeConfig, requirement + AK requirement).
//
// Vedomite MIMO rozsah: (1) správanie konzumentov jednotlivých premenných —
// requirement je loader + validácia + seam, nie features; (2) admin API
// PUT /api/v1/admin/runtime (§2.7.4 vrstva 3), ktoré
// slider obsluhuje, je requirement — tu je len thread-safe úschovňa hodnoty
// (3) telemetria si drží vlastný telemetry.ConfigFromEnv (requirement, §2.8)
// — nedotknutá. Mená identitných premenných sa v tomto balíku opakujú
// zámerne: zdieľa sa LEN názov premennej (§4.3), nie navzáom ich konfigurácie.
//
// Layering (§4.5): core balík — závisí iba na stdlib, nesmie importovať
// api ani store. domain.Config ostáva čistý (domain nezavisí od ničoho);
// mapping config.Config → domain.Config robí cmd wiring.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Premenné prostredia (§4.3). V chybových hláškach a logoch sa šíri
// LEN toto meno — nikdy hodnota (GNOT_LITELLM_KEY a ORBIT_DB_DSN are secrets).
const (
	// --- Dátové zdroje (§4.3, rev. 8: in-cluster FQDN) ---.
	EnvLokiBaseURL    = "LOKI_BASE_URL"
	EnvTempoBaseURL   = "TEMPO_BASE_URL"
	EnvPromBaseURL    = "PROM_BASE_URL"
	EnvOrbitAPIBase   = "ORBIT_API_BASE"
	EnvOrbitDBDSN     = "ORBIT_DB_DSN"
	EnvLiteLLMKey     = "GNOT_LITELLM_KEY"
	EnvLiteLLMBaseURL = "LITELLM_BASE_URL"

	// --- Klienti tool handlerov (#179 key auth) ---.
	// DVANÁSŤ premenných BEZ defaultov: neprítomná hodnota = prázdna ⇒ nil-seam
	// (klient sa nevyrobí, handler vráti honest error pri volaní; štart NESMIE
	// zlyhať — AK-3/AK-7, frozen-spec v2 #5). ZABBIX_PASS, ZABBIX_API_KEY,
	// HARBOR_TOKEN, ARGOCD_AUTH_TOKEN, GITLAB_PAT a SONAR_TOKEN sú SECRET —
	// menuje sa len meno premennej, nikdy hodnota (optionalStrVar nemá chybovú
	// cestu s hodnotou).
	EnvZabbixBaseURL   = "ZABBIX_BASE_URL"
	EnvZabbixUser      = "ZABBIX_USER"
	EnvZabbixPass      = "ZABBIX_PASS"
	EnvZabbixAPIKey    = "ZABBIX_API_KEY"
	EnvHarborBaseURL   = "HARBOR_BASE_URL"
	EnvHarborToken     = "HARBOR_TOKEN"
	EnvArgoCDBaseURL   = "ARGOCD_BASE_URL"
	EnvArgoCDAuthToken = "ARGOCD_AUTH_TOKEN"
	EnvGitLabAPIBase   = "GITLAB_API_BASE"
	EnvGitLabPAT       = "GITLAB_PAT"
	// requirement: SonarQube quality gate (sonarqube_api handler) — mená
	// premenných zrkadlia CI zapojenie (.gitlab-ci.yml job sonar:
	// SONAR_HOST_URL + SONAR_TOKEN), 1:1 parita. Bez defaultov → nil-seam;
	// SONAR_TOKEN je SECRET — menuje sa len meno premennej, nikdy hodnota.
	EnvSonarHostURL = "SONAR_HOST_URL"
	EnvSonarToken   = "SONAR_TOKEN"

	// --- Modely rolí + fallbacky (§4.3, §2.3b) ---.
	EnvAgentModel      = "GNOT_AGENT_MODEL"
	EnvSearchModel     = "GNOT_SEARCH_MODEL"
	EnvAnalyzeModel    = "GNOT_ANALYZE_MODEL"
	EnvAgentFallback   = "GNOT_AGENT_FALLBACK"
	EnvSearchFallback  = "GNOT_SEARCH_FALLBACK"
	EnvAnalyzeFallback = "GNOT_ANALYZE_FALLBACK"

	// --- Kvalita: slepá arbitráž + replay korpus (review finding) ---
	// ArbiterModel = model pre slepú arbitráž (ground truth pre M2/M6/M7);
	// protokol AK-3 žiada model iný a silnejší než producent reportu.
	// QualityCorpusDir = koreň verzovaného replay korpusu; prázdne = konzument
	// (replay-quality) používa svoj zabudovaný default, žiadna tichá zmena cesty.
	EnvArbiterModel     = "GNOT_ARBITER_MODEL"
	EnvQualityCorpusDir = "GNOT_QUALITY_CORPUS_DIR"

	// --- Whitelisty a limity (§4.3, E6/E7) ---.
	EnvMCPServers    = "GNOT_MCP_SERVERS"
	EnvIngestSources = "GNOT_INGEST_SOURCES"
	EnvMaxConcurrent = "GNOT_MAX_CONCURRENT"
	EnvBudgetTokens  = "GNOT_BUDGET_TOKENS"
	EnvAckTTLMax     = "GNOT_ACK_TTL_MAX"

	// --- Kalendárna zóna runtime okien (D2, owner decision
	// 2026-12-14): denný digest day-key, GUI okno "dnes" a SQL AT TIME ZONE
	// hranica dňa. Kód defaultuje UTC; interný deployment pinuje
	// Europe/Bratislava v helm overlayi (values-dev). IANA meno sa validuje
	// pri Load — preklep je štartová chyba, nie tichý UTC fallback.
	EnvTimezone = "GNOT_TIMEZONE"

	// --- L5 kapacitný dohľad (F-209, §2.2 L5/E9) ---
	// Priemerná dĺžka investigácie v HODINÁCH — menovateľ throughputu
	// (GNOT_MAX_CONCURRENT ÷ táto hodnota). Meno explicitne obsahuje
	// jednotku: F-209 počita throughput v [inv/h] a pitfall note zakazuje
	// pomýliť hodiny za minúty (každá jednotka práve raz).
	EnvTriageAvgInvestigationHours = "GNOT_TRIAGE_AVG_INVESTIGATION_HOURS"

	// --- FlowAck re-validácia (F-203, §4.3:257 "Re-validácia
	// (default každých 24 h)"; requirement) ---
	// Perióda re-validácie utlmených flowov. Druhý interval ("72 h" v
	// súhrne) normovaný nie je — pozná len 24 h periódu + okamžitú
	// revalidáciu pri zmene flow config-hashu (frozen-spec predpoklad 1).
	// Zmena tohto knobu NESPÚŠťa revalidáciu sama: okamžitú cestu má výhradne
	// config-hash hook (triage.FlowAck.ConfigHashChanged).
	EnvTriageAckRevalidate = "GNOT_TRIAGE_ACK_REVALIDATE"
	// --- Lifecycle auto-resolve okno (CR-135-1) ---
	// Okno stale → resolved (auto-resolve sweep, §2.4b). Default 7 dní
	// = dnešná viazaná hodnota (triage.ResolveAfter); posDurVar lebo sweep
	// perióda aj táto hodnota idú do porovnania, nula by znamenala okamžitý
	// resolve všetkých stale inštancií (regresia — resolved je terminálny,
	// nezvratný bez recidívy). Konzument je cmd lifecycle sweep wiring
	// (store.ListLifecycleSweepCandidates + triage.NextStateWithin).
	EnvTriageResolveAfter = "GNOT_TRIAGE_RESOLVE_AFTER"

	// --- L1 triage kanály (F-201, §1.2 + §4.1 riadok 216
	// "noisy-flow penalty 0.3 pre REGEX + známe noisy"
	// "TEST/rozsypané flowy (tempo_sydafa*, 1 005/deň)"; requirement).
	// Konfig menuje MENOVANÚ množinu flowoveach kanála a výšku penalty —
	// routing pravidlá (enum → kanál) menuje norma, nie operátor. Všetky štyri
	// zoznamy sú optionalCSVVar: prázdna HODNOTA je platná (= kanál bez
	// explicitných mien, routing padá na FlowType enum), prázdna POLOŽKA je
	// chyba (tichá medzera v mene flowu by bola klamstvo v whiteliste).
	EnvTriageNoisyFlows     = "GNOT_TRIAGE_NOISY_FLOWS"
	EnvTriageNoisePenalty   = "GNOT_TRIAGE_NOISE_PENALTY"
	EnvTriageTestFlows      = "GNOT_TRIAGE_TEST_FLOWS"
	EnvTriageConditionFlows = "GNOT_TRIAGE_CONDITION_FLOWS"

	// --- Notifikačná authority matrix (F-501:191, §2.6
	// riadok 350 „Routing recipientov — authority matrix"; requirement).
	// Konfig menuje VLASTNÍCKE vzťahy (kto je vlastník služby) a statické
	// príjemcov — normatívne je len AI → operator-a a že vlastníkov
	// určuje vlastníctvo, NIE tabuľka v kóde. Mapovanie preto ide cez env
	// (CSV `svc=addr,...`), rovnako ako L1 kanály: prázdna hodnota je platná
	// (žiadne mapovanie → fallback rule.Target), prázdna položka je chyba.
	EnvNotifyServiceOwners = "GNOT_NOTIFY_SERVICE_OWNERS"
	// EnvNotifyAIRecipient — komu patria AI problémy (v1 default „operator-a",
	// literal — work package neutrálny id). EnvNotNotifyInfraRecipient — infra tím.
	// CSV príjemci (2026-12-02): obe premenné nesú ZOZNAM
	// adries oddelených čiarkou — viac príjemcov = JEDEN e-mail s viacerými
	// RCPT (union v authority matrix), nie viac e-mailov. Prázdna hodnota je
	// platná (žiadni príjemcovia → fallback rule.Target); prázdna POLOŽKA
	// („a,,b") je chyba montáže (optionalCSVVar sémantika).
	EnvNotifyAIRecipient    = "GNOT_NOTIFY_AI_RECIPIENT"
	EnvNotifyInfraRecipient = "GNOT_NOTIFY_INFRA_RECIPIENT"
	// EnvNotifyAIServices — mená služieb považovaných za AI cestu (CSV).
	EnvNotifyAIServices = "GNOT_NOTIFY_AI_SERVICES"
	// EnvNotifyInfraCategories — kategórie (triage.Category) infra problému (CSV).
	EnvNotifyInfraCategories = "GNOT_NOTIFY_INFRA_CATEGORIES"
	// EnvNotifyFastPathTier1 — feature flag fast-path vetvy tier enginu
	// (requirement decision record D2 dôsledky: default OFF). Aktivácia príde s
	// requirement M9 (known_pattern knižnica je v1 prázdna, takže vetva je v
	// produkcii inertná). boolVar: neprítomná ⇒ false, explicitné "true"/
	// "false" je operátorské rozhodnutie, neplatná hodnota je chyba.
	EnvNotifyFastPathTier1 = "GNOT_NOTIFY_FASTPATH_TIER1"
	// EnvNotifyUIBaseURL — základná URL gnothective GUI pre link na detail
	// v obsahu Tier-1/2 notifikácie (requirement D-2, „link na detail
	// v gnothective UI"). VOLITEĽNÁ (optionalStrVar): prázdna hodnota je
	// platný prevádzkový stav — notifikácia potom nesie len text
	// „detail v gnothective GUI" bez absolútnej URL (core NESMIE vyrobiť
	// odkaz z vymysleného hosta). Vzor hodnoty: `https://gnothective.example.com`.
	EnvNotifyUIBaseURL = "GNOT_UI_BASE_URL"

	// --- Outbox drain (F-503, requirement: lease) ---
	// Perióda čerpania fronty doručenia, strop riadkov za jedno čerpanie a
	// lease = viditeľnostné okno claimu (ClaimOutbox odomkne+rezervuje riadok
	// pushom next_attempt_at na now+lease, aby ho iný worker opätovne nechytil).
	// Perióda aj lease idú do jednorazového timera (posDurVar: hodnota ≤ 0 by
	// znamenala busy-loop, teda štartovacia chyba, nie runtime panika). Strop je
	// ochrana „catch-up" cesty: jedno čerpanie nesmie blokovať worker neobmedzene.
	EnvNotifyOutboxPoll       = "GNOT_NOTIFY_OUTBOX_POLL"
	EnvNotifyOutboxBatchLimit = "GNOT_NOTIFY_OUTBOX_BATCH_LIMIT"
	EnvNotifyOutboxLease      = "GNOT_NOTIFY_OUTBOX_LEASE"
	// EnvNotifyOutboxMaxAttempts — strop pokusov o doručenie, po ktorom riadok
	// s dočasnou chybou prejde do terminálneho dead-letteru (D1
	// review finding). Konvencia GNOT_NOTIFY_OUTBOX_* (rovnaký rad ako POLL/BATCH_LIMIT/
	// LEASE); boundedInt32Var 1..NotifyOutboxMaxAttemptsCap (0 by znamenal
	// „dead-letter hneď po prvom zlyhaní", čo je tichý orež plánu retry).
	EnvNotifyOutboxMaxAttempts = "GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS"

	// --- SMTP transport (F-503, requirement, CR-3: smtp:25
	// plaintext, no AUTH, recipients @example.com) ---
	// Relay pre outbox drain worker (M4b delivery). HOST = hostname (nie URL,
	// rozdiel oproti urlVar: dialí sa priamo EHLO/MAIL/RCPT/DATA), PORT = 1..65535,
	// FROM = bare SMTP address. STARTTLS = "auto" (opportunistic strict-verify):
	// overenie sa NIKDY nevypína (frozen-spec MUST NOT). Žiadne user/pass/TLS-
	// force premenné.
	EnvSmtpHost     = "GNOT_SMTP_HOST"
	EnvSmtpPort     = "GNOT_SMTP_PORT"
	EnvSmtpFrom     = "GNOT_SMTP_FROM"
	EnvSmtpStartTLS = "GNOT_SMTP_STARTTLS"
	// EnvSmtpDegradedAfter — prah TRVANIA nedostupnosti SMTP, po ktorom sa
	// stav eskalátoru pomenuje dôvodom („smtp unreachable >5m (od …)") a GUI
	// zobrazí banner „notifikácie nedoručované" (D4/D5, review finding).
	// Rovnaká rodina GNOT_SMTP_* ako transportné polia; hodnota je trvanie
	// (§4.3 tvar „5m"), LEN kladná (posDurVar — nula by znamenala eskaláciu
	// pri prvom zlyhaní, čo nie je voľba, ale chyba montáže).
	EnvSmtpDegradedAfter = "GNOT_SMTP_DEGRADED_AFTER"
	// D1/D2 (staging #67): runtime allowlist príjemcov a meno pre
	// overenie STARTTLS certifikátu. ALLOWED_DOMAINS = CSV domén, na ktoré sa smie
	// doručiť (case-insensitive); PRÁZDNY zoznam = fail-closed — transport zamietne
	// každého príjemcu, NIKDY nie allow-all. TLS_SERVER_NAME = meno, proti ktorému
	// sa overuje cert relaye, keď sa relay predstaví menom, ktoré nesedí s jeho
	// SAN/CN (STARTTLS sa overuje ďalej, overenie sa NIKDY nevypína); prázdne ⇒
	// overuje sa HOST. Obe sú prevádzkové voľby prostredia, nie secrets.
	EnvSmtpAllowedDomains = "GNOT_SMTP_ALLOWED_DOMAINS"
	EnvSmtpTLSServerName  = "GNOT_SMTP_TLS_SERVER_NAME"

	// --- Dependency registry + health ping (F-801, requirement
	// §2.10 pravidlo 1: „konfigurovateľný zoznam … GNOT_DEPS_* env
	// per dependency"). Konfig menuje to, čo je operátorské rozhodnutie:
	// periody pingu a VYPNUTIE závislosti. endpoint NIE JE nová premenná —
	// zdroj je §4.3 (LOKI_BASE_URL, LITELLM_BASE_URL, GNOT_OIDC_ISSUER,
	// GNOT_DATABASE_URL); druhá premenná na tú istú hodnotu by bola zdroj
	// driftu. kritickosť też NIE je env: je prísľupom degradáčnej matice
	// (kto reaguje pri výpadku), mení ju len zmena dokumentu.
	EnvDepsDisabled         = "GNOT_DEPS_DISABLED"
	EnvDepsDBInterval       = "GNOT_DEPS_DB_INTERVAL"
	EnvDepsLokiInterval     = "GNOT_DEPS_LOKI_INTERVAL"
	EnvDepsLLMInterval      = "GNOT_DEPS_LLM_INTERVAL"
	EnvDepsKeycloakInterval = "GNOT_DEPS_KEYCLOAK_INTERVAL"

	// --- Auth / OIDC (§2.7.4) + outbound traces ---.
	EnvOIDCIssuer    = "GNOT_OIDC_ISSUER"
	EnvOIDCAudience  = "GNOT_OIDC_AUDIENCE"
	EnvGUIOIDCClient = "GNOT_GUI_OIDC_CLIENT"
	EnvJWKSCacheTTL  = "GNOT_JWKS_CACHE_TTL"
	EnvOTLPEndpoint  = "OTEL_EXPORTER_OTLP_ENDPOINT"

	// --- Telemetria identita (§2.8 + §4.3) ---.
	EnvTelProject          = "GNOT_TEL_PROJECT"
	EnvTelServiceNamespace = "GNOT_TEL_SERVICE_NAMESPACE"
	EnvTelServiceName      = "GNOT_TEL_SERVICE_NAME"
	EnvDeployEnv           = "GNOT_DEPLOY_ENV"

	// --- Kurzory REST kontraktu (requirement) ---.
	// HMAC signing key pre podpisované kľúčové kurzory. VOLITEĽNÁ premenná:
	// binárka bez kurzorových endpointov (CI brána ci/openapi-validate) ju
	// nepotrebuje — povinnosť nevynucuje loader, lebo ten nevie, ktoré
	// endpointy sa nasadia. Vynúti ju až kurzorový handler (500) a kompozičný
	// koreň to loguje (WARN), teda zabudnutie je počuteľné, nie tiché.
	EnvCursorHMACKey = "GNOT_CURSOR_HMAC_KEY"

	// --- Investigate worker (requirement): stavový stroj vyšetrovania.
	// Worker je VYPNUTÝ defaultom: nasadiť ho až keď agent loop (requirement) dodá
	// execution content; dovtedy beží len Recover + Q-203 + metriky (inertný
	// mód, execution claims gated OFF). Žiadne agent-side knob-y (budget/
	// concurrent) — tie sú requirements, nie táto premenná.
	EnvInvestigateEnabled = "GNOT_INVESTIGATE_ENABLED"
	// Perióda tickera stavového stroja (claim queued, requeue due stalled).
	EnvInvestigateTick = "GNOT_INVESTIGATE_TICK"
	// Perióda Q-203 dohľadu nad zaseknutými vyšetrovaniami (>24 h).
	EnvQ203Tick = "GNOT_Q203_TICK"
)

// CursorHMACKeyBytes — dĺžka signing kľúča v bajtoch (SHA-256 blok size,
// HMAC-RFC2104 odporúčaná dĺžka kľúca = veľkosť výstupu hash funkcie).
// Nie je to voľba „z hlavy": HMAC so SHA-256 nemá z kľúča dlhšieho ako 32 B
// úžitok, kratší kľúč znižuje bezpečnostnú silu pod 128 bits.
const CursorHMACKeyBytes = 32

// Mená LiteLLM modelov (§2.3b) — jednoslovné kanonické id, aké
// LiteLLM /v1/models vracia. Vyčlenené ako konštanty (sonar S1192, #89),
// lebo každé sa v defaultoch opakuje 2–3×; zrkadlí ich
// modelconfig.defaultChains (tam je domovom reťazová štruktúra, tu
// konfiguračný default — obe musia menovať ten istý reťazec).
const (
	modelGLM53            = "glm-5.3"
	modelMimo26Flash      = "mimo-2.6-flash"      // 2026-10-17 (#194): drop-in za sunsetnutý deepseek-v4-flash, zrkadlo modelconfig.
	modelDeepSeekV41Flash = "deepseek-v4.1-flash" // 2026-10-05 (#149): nástupca sunsetnuteho ornith-1.5, zrkadlo modelconfig.
)

// Defaulty = hodnoty napísané v §4.3 (nie voľné parametre).
const (
	DefaultLokiBaseURL     = "http://loki.observability.example.com:3100"
	DefaultTempoBaseURL    = "http://tempo.observability.example.com:3200"
	DefaultPromBaseURL     = "http://prometheus-server.observability.example.com:80"
	DefaultOrbitAPIBase    = "https://orbit.example.com/api"
	DefaultLiteLLMBaseURL  = "https://litellm.example.com"
	DefaultOIDCIssuer      = "https://oidc.example.com/realms/example"
	DefaultOIDCAudience    = "gnothective-api"
	DefaultGUIOIDCClient   = "gnothective-gui"
	DefaultOTLPEndpoint    = "http://tempo.observability.example.com:4318"
	DefaultJWKSCacheTTL    = 5 * time.Minute
	DefaultTelProject      = "ashlin"
	DefaultTelServiceNS    = "gnothective"
	DefaultTelServiceName  = "gnothective-backend"
	DefaultAgentModel      = modelDeepSeekV41Flash
	DefaultSearchModel     = modelMimo26Flash
	DefaultAnalyzeModel    = modelDeepSeekV41Flash
	DefaultAgentFallback   = modelMimo26Flash
	DefaultSearchFallback  = modelGLM53
	DefaultAnalyzeFallback = modelMimo26Flash
	DefaultMCPServers      = "exa,context7,jina"
	DefaultIngestSources   = "orbit-dev"
	DefaultMaxConcurrent   = 2
	DefaultBudgetTokens    = 1000000
	DefaultAckTTLMaxHours  = 24
	// DefaultTriageAvgInvestigationHours = 20 min vyjadrené v hodinách.
	// Nie je to ladenie: je to avg dĺžka, na ktorej F-209 robila
	// dimenzionálnu kontrolu kapacitného alertu (B-5: slider 2 ⇒ throughput
	// ≈ 6 inv/h ≈ 144 investigácií/deň). Vyjadrené cez Duration, nie
	// literálom 0.3333 — delenie je jediné miesto, kde hodiny vznikajú.
	DefaultTriageAvgInvestigationHours = float64(20*time.Minute) / float64(time.Hour)
	// DefaultTriageAckRevalidate = 24 h — perióda re-validácie utlmených
	// flowov („Re-validácia (default každých 24 h)"). Nie je to
	// ladenie: je to hodnota napísaná v norme (rovnaký status ako
	// DefaultDepsDBInterval). Zrkadlí triage.DefaultAckRevalidateEvery —
	// config nesmie importovať triage (F-201 precedens: L1Channels
	// ostáva čistý údaj bez väzby na loader), preto sa hodnota opakuje a
	// obe strany drží na rovnakej hodnote test
	// TestTriageAckRevalidateDefaultMatchesCoreNorm.
	DefaultTriageAckRevalidate = 24 * time.Hour
	// DefaultTriageResolveAfter = 168 h (7 dní) — okno stale → resolved pre
	// lifecycle auto-resolve sweep (CR-135-1, §2.4b). Nie
	// je to ladenie: 7 dní je hodnota napísaná v norme (rovnaký status ako
	// triage.ResolveAfter, ktorú default zrkadlí). triage.ResolveAfter je
	// viazaná konštanta (7*24h); config ju nesmie importovať (F-201
	// precedens: L1Channels ostáva čistý údaj), preto sa hodnota opakuje a
	// obe strany drží na rovnakej hodnote. Zmena knobom je zámerená — operátor
	// skracuje/predlžuje okno podľa akceptovateľnej životnosti ghostov.
	DefaultTriageResolveAfter = 168 * time.Hour
	// Defaulty L1 kanálov (requirement) = mená flowov namerané v golden
	// sete §1.2 (24h vzorka): TEST flowy tempo_sydafa*, CONDITION
	// prometheus_node_health + prometheus_litellm_failed_requests, REGEX
	// regex_error_scanner. Penalty 0.3 = hodnota §4.1 riadok 216
	// ("overené 425→3"): odlíši noisy bez zahodenia — trest, nie drop.
	DefaultTriageNoisyFlows     = "regex_error_scanner"
	DefaultTriageNoisePenalty   = 0.3
	DefaultTriageTestFlows      = "tempo_sydafa_generator_test,tempo_sydafa_generator_test_js"
	DefaultTriageConditionFlows = "prometheus_node_health,prometheus_litellm_failed_requests"
	// Notify authority matrix defaulty (requirement): AI recipient =
	// „operator-a" (F-501:191 literal, work package neutrálny id); ostatné prázdne — vlastnícke
	// vzťahy menuje admin, nie release.
	DefaultNotifyAIRecipient     = "operator-a"
	DefaultNotifyInfraRecipient  = ""
	DefaultNotifyServiceOwners   = ""
	DefaultNotifyAIServices      = ""
	DefaultNotifyInfraCategories = "k8s,net"
	// DefaultNotifyFastPathTier1 = false (decision record dôsledky): fast-path
	// sa NESMIE zapnúť implicitne (AK-502-1).
	DefaultNotifyFastPathTier1 = false
	// DefaultNotifyUIBaseURL = "" (requirement D-2): bez nakonfigurovanej základne
	// nesie obsah notifikácie len text „detail v gnothective GUI" — odkaz sa
	// NEVYMÝŠĽA (nikdy nie je tvrdené, že URL existuje).
	DefaultNotifyUIBaseURL = ""
	// DefaultNotifyOutboxPoll = 30 s (requirement impl-plan S3): perióda čerpania
	// fronty doručenia. NIE je to ladenie — 30 s je kadencia, ktorú impl-plan
	// normuje (rovnaký status ako DefaultIngestInterval); SMTP je „catch-up"
	// cesta (rule 3), takže 30 s je strop latencie, nie služba.
	DefaultNotifyOutboxPoll = 30 * time.Second
	// DefaultNotifyOutboxBatchLimit = 10 (requirement impl-plan S3): strop riadkov
	// jedného čerpania. Fronta je v1 malá (jednotky správ/deň), 10 drží jedno
	// čerpanie krátke a zvyšok doberie ďalší tik.
	DefaultNotifyOutboxBatchLimit = 10
	// MinNotifyOutboxBatchLimit = 1 (nula by znamenala „nečerpaj nikdy" —
	// tichý stav, ktorý by vyzeral ako prázdna fronta).
	MinNotifyOutboxBatchLimit = 1
	// NotifyOutboxBatchLimitCap = 1000 — horná hranica batch limitu, typ
	// `int32` (konzument notify.OutboxDeps.Limit je int32): interval
	// <MinNotifyOutboxBatchLimit, cap> je preto vždy v šírke int32 a prevod
	// medzi nimi je konverzia medzi int32 hodnotami, nie neoverené zúženie
	// (gosec G115). Rovnaký rád ako OutboxDrainDefaultLimit=50, ale o dva rády
	// vyšší — kapacita pre budúce ladenie. Nie je súčasťou §4.3 kontraktu:
	// nad stropom je hodnota chybou, nie tichým orežom.
	NotifyOutboxBatchLimitCap int32 = 1000
	// DefaultNotifyOutboxLease = 90 s (rule 2): lease je
	// viditeľnostné okno claimu (ClaimOutbox pushne next_attempt_at na now+lease).
	// MUSÍ prekročiť worst-case per-delivery timeout (10 s trieda — circuit
	// breaker na SMTP/Loki call) + drain slack na vypratanie dávky
	// inak by sa riadok uvoľnil skôr, než ho worker doručí, a druhý worker by ho
	// claimol znova (double-delivery). 90 s = 9× rezerva nad 10 s timeoutom.
	// Horný strop NIE je (veľkosť určuje operátor podľa kapacity fronty a latency
	// doručenia); posDurVar vyžaduje len > 0 (štartovacia chyba, nie panika).
	DefaultNotifyOutboxLease = 90 * time.Second
	// DefaultNotifyOutboxMaxAttempts = 5 (D1, review finding): issue zadáva
	// „napr. 5" a 5 je prvý pokus, ktorý presiahne trojkrokovú backoff tabuľku
	// (30 s → 1 h → 6 h) — do dead-letteru sa dostane až správa, ktorá prešla
	// celý plán. Zrkadlí notify.OutboxMaxAttemptsDefault (core default pre
	// nezmontovaný vstup); config ho nesmie importovať (vrstvenie §4.5), preto
	// sa hodnota opakuje a zhodu drží test.
	DefaultNotifyOutboxMaxAttempts int32 = 5
	// MinNotifyOutboxMaxAttempts = 1 — aspoň jeden pokus pred dead-letterom;
	// nula by znamenala dead-letter bez akéhokoľvek pokusu o doručenie.
	MinNotifyOutboxMaxAttempts int32 = 1
	// NotifyOutboxMaxAttemptsCap = 100 — horná hranica stropu pokusov (typ
	// int32, konzument notify.OutboxDeps.MaxAttempts je int32): hodnota nad
	// stropom je chybou, nie tichým orežom (rovnaká úvaha ako
	// NotifyOutboxBatchLimitCap).
	NotifyOutboxMaxAttemptsCap int32 = 100
	// DefaultSmtpHost/Port/From = relay smtp.example.com:25 (CR-3: plaintext,
	// no AUTH, recipients @example.com). DefaultSmtpStartTLS = "auto" = jediná
	// norma STARTTLS módov (frozen-spec: iba "auto", overenie nikdy vypnuté).
	// Nie je to ladenie: hodnoty napísané v norme/CR-3 (rovnaký status ako
	// DefaultNotifyOutboxPoll). Prevádzkové relay adresy pinuje staging overlay
	// (helm/gnothective/values-dev.yaml, #345).
	DefaultSmtpHost     = "smtp.example.com"
	DefaultSmtpPort     = 25
	DefaultSmtpFrom     = "maintainers@example.com"
	DefaultSmtpStartTLS = "auto"
	// DefaultSmtpDegradedAfter = 5 min (D4, review finding): locked parameter
	// impl-planu — pod prahom je výpadok blip (SMTP dial timeout počas
	// maintenance), nad prahom ide o trvajúce nedoručovanie, ktoré musí byť
	// pomenované v /healthz aj v GUI.
	DefaultSmtpDegradedAfter = 5 * time.Minute
	DefaultIngestInterval    = 5 * time.Minute
	// DefaultTimezone = "UTC" — owner decision 2026-12-14 (D2)
	// kalendárna zóna runtime okien je konfigurovateľná, kód defaultuje UTC.
	// Interný deployment si drží Europe/Bratislava cez GNOT_TIMEZONE v helm
	// overlayi, aby sa day-key a okno "dnes" nezmenili.
	DefaultTimezone = "UTC"
	// Investigate worker defaulty (requirement). Worker vypnutý: agent
	// loop content dodá requirement; dovtedy inertný režim (Recover + Q-203 + metriky).
	// Periódy sú viazané normou kadencie (30 s worker, 60 s Q-203 dohľad), nie
	// voľné ladenie — rovnaký status ako DefaultIngestInterval.
	DefaultInvestigateEnabled = false
	DefaultInvestigateTick    = 30 * time.Second
	DefaultQ203Tick           = 60 * time.Second
	// Periódy health pingu (F-801 / §2.10 matica: DB 30 s
	// Loki 60 s, LLM 60 s, KC 120 s). Nie sú to ladenia: sú to hodnoty
	// napísané v norme (rovnaká logika ako DefaultIngestInterval — norma
	// viazaná, prepísateľná env premennou je len preto, lebo GNOT_DEPS_*
	// explicitne ukladá).
	DefaultDepsDBInterval       = 30 * time.Second
	DefaultDepsLokiInterval     = 60 * time.Second
	DefaultDepsLLMInterval      = 60 * time.Second
	DefaultDepsKeycloakInterval = 120 * time.Second
	// DefaultDepsDisabled = nikto nevypnutý (F-801 default=zoznam všetkých
	// štyroch normalizovaných závislostí). prázdna hodnota je platná,
	// preto sa táto premenná NENAČÍTAVA csvVar-om (ten chce netriviálny
	// zoznam) — viz optionalCSVVar.
	DefaultDepsDisabled = ""
	MinMaxConcurrent    = 1
	MinBudgetTokens     = 1
	MinAckTTLMaxHours   = 1
	MaxAckTTLMaxHours   = 168 // E6: 7 dní
	// Hranice noise_penalty (requirement): penalty je podiel skóre, preto
	// uzavretý rozsah <0,1> — 0 = penalty vypnutá (kanál beztrestne platný),
	// 1 = plné znehodnotenie. Mimo rozsah nemá penalty význam (záporná by
	// noisy ↑zvýhodnila, >1 by skóre hál do záporných), preto boundedFloatVar.
	MinNoisePenalty = 0
	MaxNoisePenalty = 1
)

// DefaultArbiterModel — viable config FCT-2026-1024-005 pre slepú arbitráž
// (review finding). CLI arbitrate napriek tomu vyžaduje EXPLICITNÝ
// GNOT_ARBITER_MODEL: default nesmie ticho prejsť do merania kvality.
const DefaultArbiterModel = modelDeepSeekV41Flash

// DeployEnv — presne jedna hodnota deployment prostredia (§4.3, §2.8).
// Množina je case-sensitive (dev ≠ DEV).
const (
	DeployDev      = "dev"
	DeployStaging  = "staging"
	DeployProd     = "prod"
	DeployLocalDev = "local-dev"
)

// deployEnvs — množina + poradie pre chybový text „must be one of …“.
var deployEnvs = []string{DeployDev, DeployStaging, DeployProd, DeployLocalDev}

// maxInt — horná hranica „no horná hranica“ (intVar range description).
const maxInt = int(^uint(0) >> 1)

// Config — kompletá §4.3 konfigurácia po štartovacej validácii.
//
// HODNOTY SECRET premenných (OrbitDBDSN, LiteLLMKey) NIKDY nevypisovať,
// nelogovať ani nserializovať — chybové hlášky knowingly pracujú len s menami.
type Config struct {
	// --- Dátové zdroje (§4.3) ---
	LokiBaseURL    string
	TempoBaseURL   string
	PromBaseURL    string
	OrbitAPIBase   string
	OrbitDBDSN     string // SECRET: read-only orbit DSN — hodnotu nikdy nevypisuj.
	LiteLLMKey     string // SECRET: dedikovaný gnothective kľúč — nikdy nevypisuj.
	LiteLLMBaseURL string

	// Klienti tool handlerov (requirement) — všetky VOLITEĽNÉ bez
	// defaultov: prázdne = nil-seam (klient sa nevyrobí, handler vráti
	// honest error pri volaní; AK-3). ZabbixPass/ZabbixAPIKey/HarborToken/
	// ArgoCDAuthToken/GitLabPAT sú SECRET — hodnotu nikdy nevypisuj, neloguj,
	// neserializuj.
	ZabbixBaseURL   string
	ZabbixUser      string
	ZabbixPass      string // SECRET: Zabbix login heslo — nikdy nevypisuj.
	ZabbixAPIKey    string // SECRET: Zabbix API kľúč (Bearer) — nikdy nevypisuj.
	HarborBaseURL   string
	HarborToken     string // SECRET: Harbor robot token — nikdy nevypisuj.
	ArgoCDBaseURL   string
	ArgoCDAuthToken string // SECRET: ArgoCD bearer token — nikdy nevypisuj.
	GitLabAPIBase   string
	GitLabPAT       string // SECRET: GitLab PRIVATE-TOKEN — nikdy nevypisuj.
	// requirement: SonarQube quality gate klient (sonarqube_api) — host +
	// Bearer token (basic auth = 403). Prázdne = nil-seam (klient sa nevyrobí,
	// nástroj sa NEinzeruje; env-gated advertisement pattern).
	SonarHostURL string
	SonarToken   string // SECRET: SonarQube user token (Bearer-only) — nikdy nevypisuj.

	// CursorHMACKey — SECRET: signing key podpisovaných kurzorov (requirement
	// Prázdne = žiadny kľúč (nie nesprávna konfigurácia —
	// povinnosť nastáva až pri nasadení kurzorového endpointu, kde padne 500).
	// []byte, nie string: používajú ho crypto/hmac a reťazec by lákal
	// vypísať/serializovať. Hodnotu nikdy nevypisuj, neloguj, nserializuj.
	CursorHMACKey []byte

	// Timezone — IANA meno kalendárnej zóny runtime okien (D2)
	// denný digest day-key, GUI okno "dnes" a SQL hranica dňa. Default UTC;
	// interný deployment pinuje Europe/Bratislava (helm values-dev).
	Timezone string

	// --- Modely rolí + fallbacky (§4.3, §2.3b: každá rola [primary, fallback]) ---
	AgentModel      string
	SearchModel     string
	AnalyzeModel    string
	AgentFallback   string
	SearchFallback  string
	AnalyzeFallback string

	// ArbiterModel — model slepej arbitráže (review finding, viable config
	// FCT-2026-1024-005). Env meno je single source (EnvArbiterModel); CLI
	// arbitrate drží required-env gate, pole je kanál pre pipeline konzumentov
	// (trigger z API/UI), aby sa meno premennej neopakovalo na dvoch miestach.
	ArbiterModel string
	// QualityCorpusDir — koreň verzovaného replay korpusu (review finding).
	// Prázdne = replay-quality používa zabudovaný default
	// "testdata/replay_synthetic" (work package: shipped syntetický
	// replay set; interná cesta sa neexpeduje); prázdna hodnota nikdy
	// nenahrádza cestu.
	QualityCorpusDir string

	// --- Whitelisty a limity (§4.3, E6/E7) ---
	MCPServers    []string
	IngestSources []string
	// IngestSourceFilters — label filter prostredia na zdroj z whitelisty
	// (`GNOT_INGEST_SOURCES=meno:filter`, #342). Kľúč = meno zdroja, hodnota =
	// label matcher vkladaný do LogQL selektora. Chýbajúci kľúč = zdroj bez
	// config filtra; efektívny filter potom smie prísť len z DB override
	// (ingest_source.loki_label_filter) — inak ingest odmietne štart (§342 D1).
	IngestSourceFilters map[string]string
	MaxConcurrent       int // počiatočná hodnota slidera → RuntimeConfig (reload seam)
	BudgetTokens        int // E7: token budget per investigácia
	AckTTLMaxHours      int // E6: max TTL ack/mute v hodinách

	// TriageAvgInvestigationHours — priemerná dĺžka investigácie [hodiny],
	// menovateľ throughputu L5 kapacitného alertu (F-209: throughput =
	// slider ÷ avg dĺžka). Konzument je triage.RunCapacitySupervisor;
	// prečo ide o hodiny a nie Duration: F-209 definuje priepustnosť v
	// [investigácií/h], teda hodiny sú prirodzená jednotka menovateľa.
	TriageAvgInvestigationHours float64

	// TriageAckRevalidate — perióda re-validácie utlmených flowov (requirement
	// F-203). Konzument je triage.RunFlowAck +
	// FlowAckConfig.RevalidateEvery; GNOT_ACK_TTL_MAX (hore) patrí k tejto
	// funkcii tiež, ale menuje inú veličinu (dĺžku muty, nie periódu kontroly)
	// — preto sú dve premenné a nie jedna.
	TriageAckRevalidate time.Duration
	// TriageResolveAfter — okno stale → resolved pre lifecycle auto-resolve
	// sweep (CR-135-1). Konzument je cmd lifecycle sweep wiring
	// store.ListLifecycleSweepCandidates (resolve vetva) + triage.NextStateWithin
	// (resolveAfter). Default = DefaultTriageResolveAfter (168 h). Kladná
	// (>0) — posDurVar.
	TriageResolveAfter time.Duration

	// --- L1 triage kanály (F-201, requirement) ---
	// Konzument je triage.L1Channels: cmd wiring mapuje tieto polia na
	// L1Channels (triage nesmie importovať config — obe sú core, ale
	// L1Channels ostáva čistý údaj bez väzby na loader, rovnako ako
	// L4Weights). Zoznamy držia kanonické mená flowov (podtržníky,
	// parser flowFromLogger); L1Channels normalizuje veľkosť písmen sám.
	TriageNoisyFlows     []string // REGEX/noisy flowy → PenaltyFor(flow)
	TriageNoisePenalty   float64  // výška penalty pre NoisyFlows ∈ <0,1>, 0=vypnutá
	TriageTestFlows      []string // mená, čo majú ísť do blacklistu aj bez TEST enumu
	TriageConditionFlows []string // mená, čo majú ísť do StateTrackeru aj bez CONDITION enumu

	// --- Notifikačná authority matrix (F-501:191, §2.6
	// requirement). Konzument je notify.AuthorityConfig: cmd wiring
	// mapuje tieto polia (notify nesmie importovať config — obe sú core, ale
	// AuthorityConfig ostáva čistý údaj bez väzby na loader, rovnako ako
	// L1Channels). NotifyServiceOwners je RIADOK CSV (`svc=addr,...`) —
	// parsuje ho notify.ParseServiceOwners, aby config nemusel importovať
	// notify (a naopak).
	NotifyServiceOwners   string
	NotifyAIRecipients    []string
	NotifyInfraRecipients []string
	NotifyAIServices      []string
	NotifyInfraCategories []string
	// NotifyFastPathTier1 — feature flag fast-path vetvy tier enginu (requirement
	// AK-502-1, decision record dôsledky). Default false; konzument je cmd
	// wiring (notify.TierInput.FastPathEnabled).
	NotifyFastPathTier1 bool
	// NotifyUIBaseURL — základná URL GUI pre link na detail v obsahu
	// Tier-1/2 notifikácie (requirement D-2). Prázdne = obsah nesie len text
	// „detail v gnothective GUI" bez URL (žiadny vymyslený host).
	NotifyUIBaseURL string
	// NotifyOutboxPoll — perióda čerpania fronty doručenia (requirement
	// F-503). Konzument je cmd outbox drain worker (jednorazový timer, nie
	// ticker — pattern). Kladná (>0) — posDurVar.
	NotifyOutboxPoll time.Duration
	// NotifyOutboxBatchLimit — strop riadkov jedného čerpania (requirement S3).
	// Konzument je cmd worker (notify.OutboxDeps.Limit); 0 = default core
	// (OutboxDrainDefaultLimit) — tu je vždy ≥ 1 vďaka intVar.
	NotifyOutboxBatchLimit int32
	// NotifyOutboxLease — viditeľnostné okno claimu: ClaimOutbox
	// pushne next_attempt_at na now+lease, takže claimed riadok nie je znovu due
	// skôr ako o lease (ochrana proti double-delivery pri viacerých workerkoch).
	// Konzument je cmd worker + store claim; musí prekročiť worst-case
	// per-delivery timeout + drain slack. Kladná (>0) — posDurVar.
	NotifyOutboxLease time.Duration
	// NotifyOutboxMaxAttempts — strop pokusov o doručenie pre dočasnú chybu
	// (D1, review finding); po dosiahnutí stropu riadok prejde do
	// terminálneho dead-letteru. Konzument je cmd outbox worker
	// (notify.OutboxDeps.MaxAttempts); 1..NotifyOutboxMaxAttemptsCap.
	NotifyOutboxMaxAttempts int32

	// --- SMTP transport (F-503, requirement, M4b delivery) ---
	// SmtpHost — hostname relaye pre SMTP doručenie z outbox drain workera.
	// HOST = meno, nie URL (rozdiel oproti urlVar: relay sa dialí priamo, nie
	// cez HTTP). Konzument je cmd wiring → notify.SmtpTransport.
	SmtpHost string
	// SmtpPort — port relaye (1..65535, intVar). Konzument je notify.SmtpTransport.
	SmtpPort int
	// SmtpFrom — adresa odosielateľa (bare SMTP address, nie "Name <addr>").
	// Konzument je notify.SmtpTransport (MAIL FROM).
	SmtpFrom string
	// SmtpStartTLS — STARTTLS mód. Jediná povolená hodnota je "auto"
	// (opportunistic strict-verify: STARTTLS sa vyjedná, ak je inzerovaný,
	// overenie sa NIKDY nevypína). Konzument je notify.SmtpTransport.
	SmtpStartTLS string
	// SmtpDegradedAfter — prah trvania výpadku SMTP pre eskaláciu dôvodu
	// (D4, review finding). Konzument je cmd montáž deps.Spec smtp riadku
	// (DegradedAfter) → /healthz reason + GUI banner. LEN kladná hodnota.
	SmtpDegradedAfter time.Duration
	// SmtpAllowedDomains — allowlist domén príjemcov (D1): doručiť sa
	// smie len adresa, ktorej doména je v tomto zozname (case-insensitive).
	// PRÁZDNY zoznam = fail-closed (zamietnuť všetko) — fail-closed je platný
	// prevádzkový stav, preto ho drží optionalCSVVar: prostredie bez allowlistu
	// nesmie doručovať nič (pred #374 bola doména zapečená v kóde a staging ticho
	// zamietal reálnych príjemcov). Konzument je notify.SmtpTransport — montáž v
	// OBOCH miestach (main.go doručenie, deps.go health sonda).
	SmtpAllowedDomains []string
	// SmtpTLSServerName — meno pre overenie STARTTLS certifikátu (D2).
	// Prázdne ⇒ overuje sa SmtpHost (pôvodné správanie); vypĺňa sa vtedy, keď relay
	// inzeruje meno, ktoré nie je v jeho SAN/CN (staging: EXCH predstavuje krátke
	// alebo interné meno). Overenie certifikátu sa NIKDY nevypína.
	// Konzument je notify.SmtpTransport (rovnaké obe montážne miesta ako vyššie).
	SmtpTLSServerName string

	// --- Dependency registry + ping (F-801, requirement) ---
	// Konzument je internal/core/deps: cmd/gnothective mapuje tieto
	// hodnoty + endpointy §4.3 na deps.Spec (kritickosť nepochádza odtiaľto
	// — je normou matice §2.10). DepsDisabled menuje mená, ktoré sa do
	// registry NEdostanú (prevádzkový vypínač, napr. "keycloak" v prostredí
	// bez auth; meno mimo zoznamu je ticho ignorované, lebo menuje len
	// to, čo norma pozná).
	DepsDisabled         []string
	DepsDBInterval       time.Duration
	DepsLokiInterval     time.Duration
	DepsLLMInterval      time.Duration
	DepsKeycloakInterval time.Duration

	// --- Auth / OIDC (§2.7.4) a outbound traces endpoint ---
	OIDCIssuer    string
	OIDCAudience  string
	GUIOIDCClient string
	JWKSCacheTTL  time.Duration
	OTLPEndpoint  string

	// --- Telemetria identita (§2.8, ashlin TELEMETRY_STANDARDS) ---
	TelProject          string
	TelServiceNamespace string
	TelServiceName      string
	DeployEnv           string

	// IngestInterval — perióda ingest syncu. §4.3 NIE MÁ pre túto hodnotu
	// env premennú (5 min je viazaná F-104/requirement normou), preto sa tu
	// drží ako defaulta a nie je env-prepisovateľná (žiadne premenné
	// „z hlavy"). Konzumenti (requirement loop, requirement sync) čítajú túto hodnotu.
	IngestInterval time.Duration

	// Investigate worker (requirement): stavový stroj vyšetrovania.
	// Konzument je cmd/gnothective startInvestigateWorker. Worker je defaultom
	// vypnutý (InvestigateEnabled=false); keď je zapnutý, beží inertne
	// (execution claims gated OFF, requirement dodá agent loop content). Periódy
	// idú do time.NewTicker → kladné (posDurVar).
	InvestigateEnabled bool
	InvestigateTick    time.Duration
	Q203Tick           time.Duration
}

// Load — konfigurácia z procesového prostredia + štartovácia validácia (§4.3).
// Vrátená chyba je fatálna pre štart: volajúci s ňou ukončí beh (exit 1).
func Load() (Config, error) {
	return LoadFromEnv(os.LookupEnv)
}

// LoadFromEnv — testovateľný seam: lookup vloží test, produkcia os.LookupEnv.
//
// Zber chýb je COLLECT-ALL (errors.Join), nie first-error: operátor opraví
// celú §4.3 ConfigMap na jeden pass, nie iteratívne po restartoch. Každá
// podsprávka má predponu „config: <MENO_PREMENNEJ> …“, čím plní AC
// (requirement). Poradie chýb = poradie načítavania premenných (deterministické).
//
// Semantika absent-vs-blank: kľúč NEPRÍTOMNÝ ⇒ defaulta; kľúč PRÍTOMNÝ ale
// prázdny ⇒ CHYBA (explicitné nastavenie na prázdno je operátorská chyba,
// nie tichý fallback — fail-fast AC).
func LoadFromEnv(lookup func(string) (string, bool)) (Config, error) {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	l := loader{lookup: lookup}

	// #342: whitelist ingest zdrojov nesie aj VOLITEĽNÝ environment filter
	// (`meno:filter`), preto sa parsuje pred literálom — vracia dve hodnoty
	// (mená + filtre) a do literálu sa vkladajú ako dve polia.
	ingestSources, ingestFilters := l.ingestSourcesVar(EnvIngestSources, DefaultIngestSources)

	cfg := Config{
		LokiBaseURL:    l.urlVar(EnvLokiBaseURL, DefaultLokiBaseURL),
		TempoBaseURL:   l.urlVar(EnvTempoBaseURL, DefaultTempoBaseURL),
		PromBaseURL:    l.urlVar(EnvPromBaseURL, DefaultPromBaseURL),
		OrbitAPIBase:   l.urlVar(EnvOrbitAPIBase, DefaultOrbitAPIBase),
		OrbitDBDSN:     l.secret(EnvOrbitDBDSN),
		LiteLLMKey:     l.secret(EnvLiteLLMKey),
		LiteLLMBaseURL: l.urlVar(EnvLiteLLMBaseURL, DefaultLiteLLMBaseURL),

		// Voliteľný signing kľúč kurzorov: absent = nil (žiadna chyba).
		// Hoci patrí k secret premenným (ide o tajomstvo), na rozdiel od secret()
		// nie je povinný — vyžaduje ho až konzument, ktorý kurzory nasadí, preto
		// hexKeyVar a nie secret().
		CursorHMACKey: l.hexKeyVar(EnvCursorHMACKey, CursorHMACKeyBytes),

		// Kalendárna zóna runtime okien (D2): default UTC.
		Timezone: l.zoneVar(EnvTimezone, DefaultTimezone),

		AgentModel:      l.strVar(EnvAgentModel, DefaultAgentModel),
		SearchModel:     l.strVar(EnvSearchModel, DefaultSearchModel),
		AnalyzeModel:    l.strVar(EnvAnalyzeModel, DefaultAnalyzeModel),
		AgentFallback:   l.strVar(EnvAgentFallback, DefaultAgentFallback),
		SearchFallback:  l.strVar(EnvSearchFallback, DefaultSearchFallback),
		AnalyzeFallback: l.strVar(EnvAnalyzeFallback, DefaultAnalyzeFallback),
		// Slepá arbitráž + replay korpus (review finding): model má default
		// (strVar), korpusový priečinok je voliteľný (optionalStrVar —
		// prázdne = konzumentov default, nie chyba).
		ArbiterModel:     l.strVar(EnvArbiterModel, DefaultArbiterModel),
		QualityCorpusDir: l.optionalStrVar(EnvQualityCorpusDir),

		MCPServers:          l.csvVar(EnvMCPServers, DefaultMCPServers),
		IngestSources:       ingestSources,
		IngestSourceFilters: ingestFilters,
		MaxConcurrent:       l.intVar(EnvMaxConcurrent, DefaultMaxConcurrent, MinMaxConcurrent, maxInt),
		BudgetTokens:        l.intVar(EnvBudgetTokens, DefaultBudgetTokens, MinBudgetTokens, maxInt),
		AckTTLMaxHours:      l.intVar(EnvAckTTLMax, DefaultAckTTLMaxHours, MinAckTTLMaxHours, MaxAckTTLMaxHours),

		IngestInterval: DefaultIngestInterval,

		// Investigate worker (requirement): worker je defaultom vypnutý
		// inertný mód (execution claims gated OFF) dokým requirement nedodá agent
		// loop. posDurVar: periódy idú do time.NewTicker → kladné.
		InvestigateEnabled: l.boolVar(EnvInvestigateEnabled, DefaultInvestigateEnabled),
		InvestigateTick:    l.posDurVar(EnvInvestigateTick, DefaultInvestigateTick),
		Q203Tick:           l.posDurVar(EnvQ203Tick, DefaultQ203Tick),
	}

	// Triage/notify/deps/identity a tool-handler polia sa hromadia v
	// samostatných sub-loaderoch (funlen, bez zmeny správania): PORADIE volaní
	// zachováva pôvodné poradie akumulácie l.errs, teda aj poradie spojenej
	// chyby (loadToolHandlerVars nemá chybovú cestu — optionalStrVar).
	loadToolHandlerVars(&l, &cfg)
	loadTriageVars(&l, &cfg)
	loadNotifyVars(&l, &cfg)
	loadDepsVars(&l, &cfg)
	loadIdentityVars(&l, &cfg)

	return cfg, errors.Join(l.errs...)
}

// Location — kalendárna zóna runtime okien (D2). Load ju už
// validoval; nulová Config (testy, seam) padá na UTC, nikdy na panic.
func (c Config) Location() *time.Location {
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// loadTriageVars — L1 triage parametre (F-201) do cfg. Zdieľajú ten istý
// loader, preto sa akumulujú v jednom kroku.
func loadTriageVars(l *loader, cfg *Config) {
	cfg.TriageAvgInvestigationHours = l.positiveFloatVar(EnvTriageAvgInvestigationHours, DefaultTriageAvgInvestigationHours)
	// posDurVar (nie durVar): hodnota ide do time.NewTicker v
	// triage.RunFlowAck — nula by znamenala runtime panic tam, kde má
	// byť štartovacia chyba (rovnaké odôvodnenie ako GNOT_DEPS_*).
	cfg.TriageAckRevalidate = l.posDurVar(EnvTriageAckRevalidate, DefaultTriageAckRevalidate)
	// posDurVar (nie durVar): resolveAfter ide do porovnania v sweep dotaze aj
	// triage.NextStateWithin; nula by znamenala okamžitý resolve všetkých stale
	// inštancií (resolved je terminálny — nezvratné bez recidívy), teda musí byť
	// štartovacia chyba, nie runtime správanie (rovnaké odôvodnenie ako vyššie).
	cfg.TriageResolveAfter = l.posDurVar(EnvTriageResolveAfter, DefaultTriageResolveAfter)
	cfg.TriageNoisyFlows = l.optionalCSVVar(EnvTriageNoisyFlows, DefaultTriageNoisyFlows)
	cfg.TriageNoisePenalty = l.boundedFloatVar(EnvTriageNoisePenalty, DefaultTriageNoisePenalty, MinNoisePenalty, MaxNoisePenalty)
	cfg.TriageTestFlows = l.optionalCSVVar(EnvTriageTestFlows, DefaultTriageTestFlows)
	cfg.TriageConditionFlows = l.optionalCSVVar(EnvTriageConditionFlows, DefaultTriageConditionFlows)
}

// loadNotifyVars — authority matrix notifikácií (requirement) do cfg.
// NotifyServiceOwners ostáva SUROVÝ CSV reťazec: parsuje ho
// notify.ParseServiceOwners (config nesmie importovať notify). Prázdna
// hodnota = žiadne mapovanie (platné, fallback rule.Target).
func loadNotifyVars(l *loader, cfg *Config) {
	cfg.NotifyServiceOwners = l.optionalStrVar(EnvNotifyServiceOwners)
	cfg.NotifyAIRecipients = l.optionalCSVVar(EnvNotifyAIRecipient, DefaultNotifyAIRecipient)
	cfg.NotifyInfraRecipients = l.optionalCSVVar(EnvNotifyInfraRecipient, DefaultNotifyInfraRecipient)
	cfg.NotifyAIServices = l.optionalCSVVar(EnvNotifyAIServices, DefaultNotifyAIServices)
	cfg.NotifyInfraCategories = l.optionalCSVVar(EnvNotifyInfraCategories, DefaultNotifyInfraCategories)
	cfg.NotifyFastPathTier1 = l.boolVar(EnvNotifyFastPathTier1, DefaultNotifyFastPathTier1)
	// UI base URL je VOLITEĽNÁ a prázdna hodnota je platná (obsah notifikácie
	// potom nesie fallback text bez URL) — preto optionalStrVar, nie urlVar
	// (ten by prázdnu/neprítomnú hodnotu odmietol ako chybu).
	cfg.NotifyUIBaseURL = l.optionalStrVar(EnvNotifyUIBaseURL)
	// Outbox drain (requirement): perióda ide do jednorazového timera → posDurVar
	// (nula by znamenala busy-loop, teda štartovacia chyba).
	cfg.NotifyOutboxPoll = l.posDurVar(EnvNotifyOutboxPoll, DefaultNotifyOutboxPoll)
	// Outbox lease: viditeľnostné okno claimu, tiež do jednorazového
	// timera → posDurVar; lease ≤ 0 by znamenala busy-loop, teda štartovacia chyba
	// (rovnaká politika ako NotifyOutboxPoll, len > 0 bez horného stropu).
	cfg.NotifyOutboxLease = l.posDurVar(EnvNotifyOutboxLease, DefaultNotifyOutboxLease)
	// Batch limit je SÚČASŤOU kontraktu notify.OutboxDeps.Limit (int32), ale
	// intVar je celočíselný (int) a clampuje len na maxInt — konverzia by teda
	// mohla pretiecť (gosec G115, CWE-190). boundedInt32Var drží hodnotu
	// v <min, cap> s cap < math.MaxInt32, takže konverzia je bezpečná
	// konštrukciou, nie nolint-om. Odmietnutá hodnota (nad cap / nečíselná /
	// neplatný rozsah) sa hlási cez collect-all loader, rovnako ako intVar —
	// do cfg ide defaulta, aby Config nezostal v polovičnom stave.
	batchLimit, err := l.boundedInt32Var(EnvNotifyOutboxBatchLimit,
		int32(DefaultNotifyOutboxBatchLimit), int32(MinNotifyOutboxBatchLimit), NotifyOutboxBatchLimitCap)
	if err != nil {
		l.errs = append(l.errs, err)
	}
	cfg.NotifyOutboxBatchLimit = batchLimit
	// Strop pokusov pred dead-letterom (D1, review finding): boundedInt32Var
	// z rovnakého dôvodu ako batch limit (konzument je int32, G115) a s
	// min=1 — nula by znamenala dead-letter bez pokusu o doručenie.
	maxAttempts, mErr := l.boundedInt32Var(EnvNotifyOutboxMaxAttempts,
		DefaultNotifyOutboxMaxAttempts, MinNotifyOutboxMaxAttempts, NotifyOutboxMaxAttemptsCap)
	if mErr != nil {
		l.errs = append(l.errs, mErr)
	}
	cfg.NotifyOutboxMaxAttempts = maxAttempts

	// SMTP transport (requirement, M4b delivery): HOST = hostname (strVar
	// nie urlVar — dialí sa priamo EHLO/MAIL/RCPT/DATA, nie cez HTTP), PORT =
	// 1..65535 (intVar), FROM = bare SMTP address (strVar, rovnaká validácia ako
	// GNOT_NOTIFY_AI_RECIPIENT), STARTTLS = enum {"auto"} (enumVarWithDefault:
	// absent ⇒ default; present-but-illegal ⇒ error; overenie sa nikdy nevypína).
	// Poradie za outbox drain drží collect-all chyby deterministické.
	cfg.SmtpHost = l.strVar(EnvSmtpHost, DefaultSmtpHost)
	cfg.SmtpPort = l.intVar(EnvSmtpPort, DefaultSmtpPort, 1, 65535)
	cfg.SmtpFrom = l.strVar(EnvSmtpFrom, DefaultSmtpFrom)
	cfg.SmtpStartTLS = l.enumVarWithDefault(EnvSmtpStartTLS, DefaultSmtpStartTLS, "auto")
	// D4 (review finding): prah eskalácie SMTP — posDurVar drží „LEN
	// kladná hodnota" (0 by eskalovalo pri prvom zlyhaní; negatívna je
	// nezmysel). Default 5 min je locked parameter impl-planu.
	cfg.SmtpDegradedAfter = l.posDurVar(EnvSmtpDegradedAfter, DefaultSmtpDegradedAfter)
	// D1/D2: allowlist príjemcov = optionalCSVVar — PRÁZDNA hodnota
	// (aj absent) je platný stav a znamená prázdny zoznam, teda fail-closed;
	// csvVar by ju odmietol ako chybu, hoci „nedoručovať nič" je presne to, čo
	// nekonfigurované prostredie má robiť (nikdy nie allow-all). TLS meno =
	// optionalStrVar — prázdne ⇒ tlsConfig() padne na Host (pôvodné správanie).
	cfg.SmtpAllowedDomains = l.optionalCSVVar(EnvSmtpAllowedDomains, "")
	cfg.SmtpTLSServerName = l.optionalStrVar(EnvSmtpTLSServerName)
}

// loadDepsVars — intervaly a zoznam deps monitorov (requirement) do cfg.
func loadDepsVars(l *loader, cfg *Config) {
	cfg.DepsDisabled = l.optionalCSVVar(EnvDepsDisabled, DefaultDepsDisabled)
	cfg.DepsDBInterval = l.posDurVar(EnvDepsDBInterval, DefaultDepsDBInterval)
	cfg.DepsLokiInterval = l.posDurVar(EnvDepsLokiInterval, DefaultDepsLokiInterval)
	cfg.DepsLLMInterval = l.posDurVar(EnvDepsLLMInterval, DefaultDepsLLMInterval)
	cfg.DepsKeycloakInterval = l.posDurVar(EnvDepsKeycloakInterval, DefaultDepsKeycloakInterval)
}

// loadIdentityVars — OIDC a telemetry identity polia (§2.8) do cfg.
func loadIdentityVars(l *loader, cfg *Config) {
	cfg.OIDCIssuer = l.urlVar(EnvOIDCIssuer, DefaultOIDCIssuer)
	cfg.OIDCAudience = l.strVar(EnvOIDCAudience, DefaultOIDCAudience)
	cfg.GUIOIDCClient = l.strVar(EnvGUIOIDCClient, DefaultGUIOIDCClient)
	cfg.JWKSCacheTTL = l.durVar(EnvJWKSCacheTTL, DefaultJWKSCacheTTL)
	cfg.OTLPEndpoint = l.urlVar(EnvOTLPEndpoint, DefaultOTLPEndpoint)
	cfg.TelProject = l.strVar(EnvTelProject, DefaultTelProject)
	cfg.TelServiceNamespace = l.strVar(EnvTelServiceNamespace, DefaultTelServiceNS)
	cfg.TelServiceName = l.strVar(EnvTelServiceName, DefaultTelServiceName)
	cfg.DeployEnv = l.enumVar(EnvDeployEnv, deployEnvs...)
}

// loadToolHandlerVars — klienti tool handlerov (requirement) do cfg
// DVANÁSŤ premenných BEZ defaultov — neprítomná (aj prázdna) hodnota = prázdny
// reťazec ⇒ nil-seam (frozen-spec v2 #5; AK-3/AK-7 parita promptu). ZÁMERNE
// optionalStrVar: urlVar by neprítomnú hodnotu bez defaulty odmietol ako
// chybu (štart by zlyhal) a secret() ju tiež vyžaduje — obe by rozbili
// nil-seam štart. ZABBIX_PASS, ZABBIX_API_KEY, HARBOR_TOKEN, ARGOCD_AUTH_TOKEN,
// GITLAB_PAT a SONAR_TOKEN sú SECRET — menuje sa len meno premennej, nikdy
// hodnota.
func loadToolHandlerVars(l *loader, cfg *Config) {
	cfg.ZabbixBaseURL = l.optionalStrVar(EnvZabbixBaseURL)
	cfg.ZabbixUser = l.optionalStrVar(EnvZabbixUser)
	cfg.ZabbixPass = l.optionalStrVar(EnvZabbixPass)
	cfg.ZabbixAPIKey = l.optionalStrVar(EnvZabbixAPIKey)
	cfg.HarborBaseURL = l.optionalStrVar(EnvHarborBaseURL)
	cfg.HarborToken = l.optionalStrVar(EnvHarborToken)
	cfg.ArgoCDBaseURL = l.optionalStrVar(EnvArgoCDBaseURL)
	cfg.ArgoCDAuthToken = l.optionalStrVar(EnvArgoCDAuthToken)
	cfg.GitLabAPIBase = l.optionalStrVar(EnvGitLabAPIBase)
	cfg.GitLabPAT = l.optionalStrVar(EnvGitLabPAT)
	// requirement: SonarQube host+token bez defaultov (nil-seam, env-gated).
	cfg.SonarHostURL = l.optionalStrVar(EnvSonarHostURL)
	cfg.SonarToken = l.optionalStrVar(EnvSonarToken)
}

// RuntimeConfig — thread-safe úschovňa concurreny slidera (GNOT_MAX_CONCURRENT),
// „reload bez restartu“ seam (requirement, AK requirement „slider runtime meniteľný“).
//
// Hodnotu mení administratívny zásah za behu; PUT /api/v1/admin/runtime
// (§2.7.4 vrstva 3) je MIMO rozsah requirement = requirement.
// Konzumenti čítajú MaxConcurrent za behu: semafor requirement (pred každým
// odovzdaním LLM slotu) aj investigate Manager (review finding — strop súbežných
// investigácií, ten istý slider).
//
// Konštrukcia je iba cez Config.Runtime() — hodnota teda vždy prešla §4.3
// validáciou (žiadna cesta k slideru mimo platného rozsahu).
type RuntimeConfig struct {
	maxConcurrent atomic.Int64
}

// Runtime — runtime slider seednutý počiatočnou hodnotou z overenej konfigurácie.
func (c Config) Runtime() *RuntimeConfig {
	rt := &RuntimeConfig{}
	rt.maxConcurrent.Store(int64(c.MaxConcurrent))
	return rt
}

// MaxConcurrent — aktuálna hodnota slidera (volané z hot path, bez locku).
func (r *RuntimeConfig) MaxConcurrent() int {
	return int(r.maxConcurrent.Load())
}

// SetMaxConcurrent — reload bez restartu. Platná je hodnota ≥ 1 (rovnaké
// pravidlo ako pri štartovej validácii GNOT_MAX_CONCURRENT); inak sa hodnota
// NEMENÍ a vráti sa chyba s názvom premennej (AC jednotné hlášky).
func (r *RuntimeConfig) SetMaxConcurrent(n int) error {
	if n < MinMaxConcurrent {
		return fmt.Errorf("config: %s must be >= %d, got %d", EnvMaxConcurrent, MinMaxConcurrent, n)
	}
	r.maxConcurrent.Store(int64(n))
	return nil
}

// loader — jeden načítací pass: zbiera hodnoty + chyby (collect-all).
type loader struct {
	lookup func(string) (string, bool)
	errs   []error
}

// addf — zaznamenaj chybu. Prvý parameter je MENO premennej a vždy sa dostane
// do textu (AC). Hodnoty sa vypisujú len u necitlivých premenných; secret
// premenné používajú secret()/iný tvar bez hodnoty.
func (l *loader) addf(name, format string, args ...any) {
	l.errs = append(l.errs, fmt.Errorf("config: %s %s", name, fmt.Sprintf(format, args...)))
}

// raw — otrimovaná hodnota + prítomnosť kľúča v prostredí.
func (l *loader) raw(name string) (string, bool) {
	v, ok := l.lookup(name)
	return strings.TrimSpace(v), ok
}

// value — čítací krok s defaultou: absent ⇒ defaulta (platná), present ⇒
// otrimovaná hodnota; druhá návratová hodnota = false pri present-but-blank.
func (l *loader) value(name, def string) (string, bool) {
	v, ok := l.raw(name)
	switch {
	case !ok:
		return def, def != ""
	case v == "":
		return "", false
	default:
		return v, true
	}
}

// strVar — textová premenná s defaultou, hodnota musí byť netriviálna.
func (l *loader) strVar(name, def string) string {
	v, ok := l.value(name, def)
	if !ok {
		l.addf(name, "must be a non-empty string, got %q", v)
	}
	return v
}

// zoneVar — IANA časová zóna (D2): hodnota sa validuje cez
// time.LoadLocation, takže preklep je štartová chyba, nie tichý UTC fallback.
func (l *loader) zoneVar(name, def string) string {
	v := l.strVar(name, def)
	if _, err := time.LoadLocation(v); err != nil {
		l.addf(name, "must be a valid IANA time zone, got %q", v)
	}
	return v
}

// optionalStrVar — textová premenná, kde PRÁZDNA hodnota je platná (rovnaká
// sémantika ako optionalCSVVar pre zoznamy). Používa sa tam, kde prázdna
// hodnota znamená jednoznačný prevádzkový stav, nie chýbajúcu konfiguráciu:
// napr. GNOT_NOTIFY_INFRA_RECIPIENT (requirement) — prázdne = infra problémy
// padajú na rule.Target; GNOT_NOTIFY_SERVICE_OWNERS — prázdne = žiadne
// mapovanie vlastníkov. strVar by to odmietol ako chybu.
func (l *loader) optionalStrVar(name string) string {
	raw, present := l.raw(name)
	if !present {
		return ""
	}
	return strings.TrimSpace(raw)
}

// secret — povinná secret premenná BEZ defaulty. Chyba NIKDY neobsahuje
// hodnotu (AGENTS.md §Git/Issues: DSN a token nikdy do logu).
func (l *loader) secret(name string) string {
	v, ok := l.raw(name)
	switch {
	case !ok:
		l.addf(name, "is required but is not set")
	case v == "":
		l.addf(name, "is required but is empty")
	}
	return v
}

// hexKeyVar — VOLITEĽNÝ hex kľúč presnej dĺžky (GNOT_CURSOR_HMAC_KEY).
//
// Tri stavy, tri správania (fail-fast AC, requirement)
//   - kľúč NEPRÍTOMNÝ ⇒ nil, žiadna chyba — minimálna binárka bez kurzorových
//     endpointov (CI brána) nemá dôvod ho poznať;
//   - kľúč PRÍTOMNÝ ale prázdny ⇒ CHYBA (rovnaká kultúra ako ostatné premenné:
//     explicitné nastavenie na prázdno je operátorská chyba, nie tichý
//     fallback — a pri kľúči navyše „prázdny" znamená „nepodpisujem", čo je
//     presne ten režim, ktorý S6 zakazuje);
//   - neplatný hex / nesprávna dĺžka ⇒ CHYBA.
//
// Chyba NIKDY neobsahuje hodnotu (AGENTS.md: token nikdy do logu) — menuje len
// meno premennej a očakávanú dĺžku; skutočná dĺžka sa uvádza, lebo tá sama o
// sebe prezrádza formát, nie obsah.
func (l *loader) hexKeyVar(name string, wantBytes int) []byte {
	raw, present := l.raw(name)
	if !present {
		return nil
	}
	if raw == "" {
		l.addf(name, "must be %d hex characters (%d bytes) or unset, but is empty", 2*wantBytes, wantBytes)
		return nil
	}
	b, err := hex.DecodeString(raw)
	switch {
	case err != nil:
		l.addf(name, "must be %d hex characters (%d bytes), got a value that is not valid hexadecimal", 2*wantBytes, wantBytes)
		return nil
	case len(b) != wantBytes:
		l.addf(name, "must be exactly %d bytes (%d hex characters), got %d bytes", wantBytes, 2*wantBytes, len(b))
		return nil
	}
	return b
}

// enumVar — povinná hodnota presne z množiny (case-sensitive, §4.3).
func (l *loader) enumVar(name string, values ...string) string {
	v, ok := l.raw(name)
	if !ok {
		v = ""
	}
	for _, e := range values {
		if v == e {
			return v
		}
	}
	l.addf(name, "must be one of %s, got %q", strings.Join(values, "|"), v)
	return v
}

// enumVarWithDefault — hodnota presne z množiny S defaultou (house rule).
//
// Na rozdiel od enumVar (neprítomná ⇒ prázdna ⇒ CHYBA, pretože §4.3 vyžaduje
// presne jednu hodnotu z množiny) táto varianta vracia defaultu pri NEPRÍTOMNOM
// kľúči — house rule „absent ⇒ default". PRÍTOMNÚ hodnotu však stále porovnáva
// proti množine a odmieta ju ako chybu, ak nie je povolená (fail-fast AC).
// PREČO nie enumVar s defaultou: enumVar nemôže dostať defaultu, lebo jeho
// contract = „prázdna neprítomná hodnota je neplatná"; tu norma explicitne
// povoľuje neprítomnosť (GNOT_SMTP_STARTTLS = absent ⇒ "auto"), ale zakazuje
// „off"/"force" (overenie sa NIKDY nevypína, frozen-spec MUST NOT). Prítomná
// prázdna hodnota („") padá na porovnanie ako nelegálna ⇒ present-but-blank
// chyba (rovnaká semantika ako value(): explicitné prázdno = operátorská chyba).
func (l *loader) enumVarWithDefault(name, def string, values ...string) string {
	v, ok := l.raw(name)
	if !ok {
		return def
	}
	for _, e := range values {
		if v == e {
			return v
		}
	}
	l.addf(name, "must be one of %s, got %q", strings.Join(values, "|"), v)
	return v
}

// urlVar — URL premenná s defaultou; validácia = url.Parse + host nesmie byť
// prázdny (§4.3 hodnoty sú absolútne URL).
func (l *loader) urlVar(name, def string) string {
	v, ok := l.value(name, def)
	if !ok {
		l.addf(name, "must be a non-empty URL, got %q", v)
		return v
	}
	u, err := url.Parse(v)
	switch {
	case err != nil:
		l.addf(name, "invalid URL %q: %v", v, err)
	case u.Host == "":
		l.addf(name, "invalid URL %q: host must not be empty", v)
	}
	return v
}

// intVar — celočíselná premenná s defaultou a rozsahom <minV, maxV>.
//
// minV je SÚČASŤOU kontraktu, hoci dnes všetci volajúci žiadajú 1 (unparam
// by parameter inak označil za mŕtvy): dolná hranica je vlastnosťou rozsahu
// premennej, nie náhodou volajúcich — keby budúci knob potreboval inú dolnú
// hranicu, musí ju vedieť vyjadriť bez zmeny tohto helpera (a bez tichej
// zmeny správania existujúcich volaní). Preto `//nolint:unparam` s
// odôvodnením, nie odstránenie parametra.
//
//nolint:unparam // minV je kontrakt rozsahu; dnes 1 u všetkých volajúcich, ale patrí helperu, nie volajúcim
func (l *loader) intVar(name string, def, minV, maxV int) int {
	want := rangeDesc(minV, maxV)
	raw, present := l.raw(name)
	if !present {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		l.addf(name, "must be %s, got %q", want, raw)
		return def
	}
	if n < minV || n > maxV {
		l.addf(name, "must be %s, got %d", want, n)
		return def
	}
	return n
}

// boundedInt32Var — celočíselná premenná, ktorej konzument žiada int32
// (napr. notify.OutboxDeps.Limit / store DueOutbox limit).
//
// PREČO NIE HOLÝ intVar + konverzia: intVar je celočíselný (int) a clampuje
// len na maxInt, takže `int32(intVar(...))` je NEoverené zúženie — gosec G115
// (CWE-190, integer overflow), presne nález z pipeline #2052
// (config.go:557). Táto funkcia zúženie OVERUJE: rozsah je ohraničený
// <minV, maxV> (typ int32, cap < MaxInt32) a hodnota mimo neho je CHYBA, nie
// tichý orež — konzument tak nikdy nedostane iný batch, než si vyžiadal.
//
// KULTÚRA REPA (precedent 97826f1, cmd/gnothective/flowack.go:65-72): zúženie
// int → int32 nesie explicitný rozsahový guard a NIE holý //nolint. gosec
// v2.29.0 sám guard nevyhodnotí (G109/G115 hlási na `int32(<Atoi>)` aj pri
// porovnaní), takže guard je fail-fast POISTKA a potlačenie je zdokumentované
// priamo na riadku konverzie — presne tam, kde auditor čaká dôvod.
//
// Poradie kontrol je ako v intVar: neprítomné ⇒ defaulta (žiadna chyba),
// nečíselné ⇒ chyba, mimo rozsah ⇒ chyba (chýbajúca hodnota nikdy nie je
// chyba, explicitne nastavená zlá hodnota vždy).
func (l *loader) boundedInt32Var(name string, def, minV, maxV int32) (int32, error) {
	raw, present := l.raw(name)
	if !present {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def, fmt.Errorf("config: %s must be an integer in %d..%d, got %q", name, minV, maxV, raw)
	}
	// Rozsahový guard v šírke int (int32 hranice sú v ňom vždy
	// reprezentovateľné): n je tesne pred konverziou overené voči int32
	// hraniciam, takže konverzia nemôže pretiecť.
	if n < int(minV) || n > int(maxV) {
		return def, fmt.Errorf("config: %s must be an integer in %d..%d, got %d", name, minV, maxV, n)
	}
	// #nosec G109 G115 -- n je v <minV, maxV> ⊂ int32 (overené predchádzajúcim guardom); konverzia je bezpečná, potlačenie zdokumentované (kultúra 97826f1)
	return int32(n), nil
}

// csvVar — čiarkový zoznam s defaultou; položky sa trimujú, prázdna položka
// (napr. „a,,b“) je chyba — whitelist s medzerou by ticho zbriel konzumenta.
func (l *loader) csvVar(name, def string) []string {
	raw, present := l.raw(name)
	if !present {
		raw = def
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			l.addf(name, "must be a comma-separated list of non-empty items, got %q", raw)
			return splitList(def)
		}
		out = append(out, p)
	}
	return out
}

// ingestSourcesVar — whitelist ingest zdrojov s voliteľným label filtrom
// prostredia (#342): položka `meno` je legacy tvar (prázdny filter), položka
// `meno:filter` nesie label matcher, ktorý sa vkladá do LogQL selektora.
// Dôvod: whitelist menoval zdroj, ale NIE prostredie — findings z local-dev
// agenta sa miešali s dev dátami. Neplatná položka je chyba configu
// (collect-all) a zoznam sa vráti na defaultu, aby konzument nezbriel.
func (l *loader) ingestSourcesVar(name, def string) ([]string, map[string]string) {
	raw, present := l.raw(name)
	if !present {
		raw = def
	}
	names, filters, err := parseIngestSources(raw)
	if err != nil {
		l.addf(name, "%v, got %q", err, raw)
		return splitList(def), nil
	}
	return names, filters
}

// parseIngestSources — rozparsuje `meno[,meno:filter …]`: prvá dvojbodka delí
// meno od filtra (D8: JEDEN label matcher na zdroj — čiarka je oddeľovač
// zoznamu, viac matcherov patrí do DB override stĺpca
// ingest_source.loki_label_filter). Prázdna položka, prázdne meno, prázdny
// filter, filter bez `=`, duplicitné meno = chyba (whitelist s dierou by
// ticho zbliahol konzumenta).
func parseIngestSources(raw string) ([]string, map[string]string, error) {
	parts := strings.Split(raw, ",")
	names := make([]string, 0, len(parts))
	filters := make(map[string]string, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, nil, errors.New("must be a comma-separated list of non-empty items")
		}
		src, filter, err := parseIngestSourceItem(p)
		if err != nil {
			return nil, nil, err
		}
		if _, dup := seen[src]; dup {
			return nil, nil, fmt.Errorf("duplicate source %q", src)
		}
		seen[src] = struct{}{}
		names = append(names, src)
		if filter != "" {
			filters[src] = filter
		}
	}
	return names, filters, nil
}

// parseIngestSourceItem — jedna položka whitelisty: `meno` alebo
// `meno:label_filter`. Meno nesmie obsahovať `=` ani `"` — takto sa HLASNE
// odmietne pokus o druhý label matcher (napr. `dev="x",env="y"`), ktorý by
// inak ticho skončil ako neexistujúce meno zdroja.
func parseIngestSourceItem(item string) (string, string, error) {
	src, filter := item, ""
	hasFilter := false
	if i := strings.Index(item, ":"); i >= 0 {
		src, filter = strings.TrimSpace(item[:i]), strings.TrimSpace(item[i+1:])
		hasFilter = true
	}
	switch {
	case src == "":
		return "", "", fmt.Errorf("item %q has no source name (form name:label_filter)", item)
	case strings.ContainsAny(src, `="`):
		return "", "", fmt.Errorf("item %q is not a source name (one label matcher per source; a second one belongs into ingest_source.loki_label_filter)", item)
	case hasFilter && filter == "":
		return "", "", fmt.Errorf("source %q has an empty label filter (drop the colon for a source without a filter)", src)
	case hasFilter && !strings.Contains(filter, "="):
		return "", "", fmt.Errorf("source %q label filter %q must be a label matcher like deployment_environment_name=\"dev\"", src, filter)
	case strings.Contains(filter, ","):
		return "", "", fmt.Errorf("source %q label filter %q must not contain a comma (one matcher per source)", src, filter)
	}
	return src, filter, nil
}

// durVar — duration premenná s defaultou (time.ParseDuration, §4.3 „5m“).
func (l *loader) durVar(name string, def time.Duration) time.Duration {
	raw, present := l.raw(name)
	if !present {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		l.addf(name, "must be a duration like %q, got %q", DefaultJWKSCacheTTL.String(), raw)
		return def
	}
	return d
}

// boolVar — boolean premenná s defaultou. Absent ⇒ defaulta (pre GNOT_
// INVESTIGATE_ENABLED = false to znamená, že feature je predvolene vypnutá);
// present ⇒ ParseBool (true/false, case-insensitive), neplatná hodnota je
// chyba s menom premennej (fail-fast AC). Prázdna položka padá na ParseBool
// ako chyba — explicitné nastavenie na prázdno je operátorská chyba.
func (l *loader) boolVar(name string, def bool) bool {
	raw, present := l.raw(name)
	if !present {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		l.addf(name, "must be a boolean (true/false), got %q", raw)
		return def
	}
	return b
}

// posDurVar — duration s defaultou, LEN kladná hodnota (F-801 intervaly).
//
// Prečo netolerovať nulu/zápornú hodnotu (na rozdiel od durVar): perióda
// pingu ide do time.NewTicker, ktorý na nule aj zápornej hodnote panic-ne
// — runtime panic tam, kde má byť štartovacia chyba, je presne ten typ
// zlyhania, čo fail-fast AC (requirement) zakazuje. Chyba pomenuje premennú a
// ukáže očakávaný tvar; vráti sa defaulta (rovnaká politika ako intVar).
func (l *loader) posDurVar(name string, def time.Duration) time.Duration {
	raw, present := l.raw(name)
	if !present {
		return def
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		l.addf(name, "must be a positive duration like %q, got %q", DefaultDepsDBInterval.String(), raw)
		return def
	case d <= 0:
		l.addf(name, "must be a positive duration, got %q", raw)
		return def
	}
	return d
}

// optionalCSVVar — čiarkový zoznam, kde PRÁZDNA hodnota je platná (= žiadne
// položky). csvVar to nedokáže: ten považuje present-but-blank za chybu,
// lebo jeho defaulty sú netriviálne; GNOT_DEPS_DISABLED naopak pustá
// hodnota znamená „všetko zapnuté" (a od requirement rovnaká sémantika pre
// GNOT_TRIAGE_*_FLOWS: pustý zoznam = kanál bez explicitných mien). Prázdna
// POLOŽKA („a,,b") ostáva chyba — tichá medzera v whiteliste mená by z
// vypínača/kanála spravila klam.
func (l *loader) optionalCSVVar(name, def string) []string {
	raw, present := l.raw(name)
	if !present {
		raw = def
	}
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			l.addf(name, "must be a comma-separated list of non-empty items, got %q", raw)
			return splitList(def)
		}
		out = append(out, p)
	}
	return out
}

// positiveFloatVar — kladné konečné reálne číslo s defaultou.
//
// MIMO rozsahu (0, +Inf) sa zámerne nedáva horná hranica: F-209 neurčuje
// strop priemernej dĺžky a pravidlo č.1 zakazuje inventovať čísla.
// Dolná hranica je striktne otvorená (nula by delila throughput nulou) a
// NaN/±Inf sa odmieta tiež — nekonečný priemer by znamenal nulovú
// priepustnosť a trvalý kapacitný alert, čo je chybná konfigurácia, nie
// prevádzkový stav. Chyba NIKDY neobsahuje citlivú hodnotu (premenná nie
// je secret, ale text držíme jednotný s ostatnými varmi).
func (l *loader) positiveFloatVar(name string, def float64) float64 {
	raw, present := l.raw(name)
	if !present {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		l.addf(name, "must be a positive finite number of hours, got %q", raw)
		return def
	}
	// NaN: v <= 0 je false ⇒ NaN musí odpadnúť explicitne (v != v), inak prejde.
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		l.addf(name, "must be a positive finite number of hours, got %q", raw)
		return def
	}
	return v
}

// boundedFloatVar — konečné reálne číslo v uzavretom rozsahu <minV, maxV>
// s defaultou (requirement, noise_penalty ∈ <0,1>, 0 = vypnutá).
//
// Na rozdiel od positiveFloatVar NIE JE viazaný na jednotky — text hlášky
// menuje len rozsah (zdieľať „hours" text s inou premennou by klamalo,
// pitfall note discplína: jednotka v texte len tam, kde skutočne je).
// NaN a ±Inf sa odmieta explicitne (ParseFloat ich prepúšťa): porovnanie
// mimo rozsah by na NaN bolo false ⇒ tichý priechod, čo fail-fast AC
// zakazuje. Vrátená defaulta pri chybe = rovnaká politika ako intVar.
func (l *loader) boundedFloatVar(name string, def, minV, maxV float64) float64 {
	raw, present := l.raw(name)
	if !present {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		l.addf(name, "must be a finite number in %g..%g, got %q", minV, maxV, raw)
		return def
	}
	if v < minV || v > maxV {
		l.addf(name, "must be a finite number in %g..%g, got %q", minV, maxV, raw)
		return def
	}
	return v
}

// rangeDesc — text rozsahu pre chybové hlášky intVar.
func rangeDesc(minV, maxV int) string {
	if maxV == maxInt {
		return fmt.Sprintf("an integer >= %d", minV)
	}
	return fmt.Sprintf("an integer in %d..%d", minV, maxV)
}

// splitList — rozdel čiarkový zoznam na netrimové prázdne položky (defaulty).
func splitList(v string) []string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
// Modified by AI Kilo Agent, used model litellm/ornith-1.5 (#40 remediation-1 S5b: boundedInt32Var + NotifyOutboxBatchLimitCap — G115 bez nolint)
// Modified by AI Kilo, used model litellm/ornith-1.5 (#104: GNOT_NOTIFY_OUTBOX_LEASE — lease dlžka claimu)
// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement #97: SMTP konfigurácia — EnvSmtp*/DefaultSmtp*/Smtp section + enumVarWithDefault)
// Modified by AI Kilo, used model litellm/ornith-1.5 (CR-135-1: GNOT_TRIAGE_RESOLVE_AFTER posDurVar → EnvTriageResolveAfter/DefaultTriageResolveAfter/TriageResolveAfter field + loadTriageVars wiring; default 168h zrkadlo triage.ResolveAfter)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding D1: GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS knob — default 5, boundedInt32Var 1..100, konzument notify.OutboxDeps.MaxAttempts)

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S2: RuntimeConfig doc — MaxConcurrent konzumenti sú semafor requirement AJ investigate Manager (strop súbežných investigácií); write-back v tom istom MR)
// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#342: IngestSources/IngestSourceFilters parser (`meno:filter`) + ingestSourcesVar)
