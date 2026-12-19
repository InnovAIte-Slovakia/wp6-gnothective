package telemetry

// Metrický kontrakt (§2.8 "Metriky" + "Metrický kontrakt definovaný
// pred implementáciou — requirement"; F-702).
//
// Pravidlá z §2.8, ktoré tento súbor vynucuje:
//   - business metriky s prefixom gnothective_ (prefix = service.namespace);
//     celá gnot_ rodina je záväzne zrušená (mandated renames)
//   - framework/runtime metriky BEZ prefixu — identita je v labeloch
//     project/service_namespace/service_name/deployment_environment_name
//   - counters _total, durations _seconds (HISTOGRAM, nie Summary),
//     bytes _bytes, počítané podstatné mená v pluráli
//   - transport (Prometheus reader / OTLP metrics) je requirement — tu definujeme
//     mená, typy a unit (kontrakt), žiadny exportér sa tu nevolí

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// MetricPrefix — povinný prefix business metrík (§2.8 Rule 1).
const MetricPrefix = "gnothective_"

// Zrušený starý prefix (dedičstvo predchodcu platformy). Mená s ním sú zakázané.
const legacyMetricPrefix = "gnot_"

// Business metriky — mená sú viazané kontraktom §2.8. Typ a labely:
//
//	gnothective_investigation_duration_seconds  histogram (s) — per-attempt,
//	          bez retry/stall (Q-108 SLO p50/p95)
//	gnothective_inv_e2e_duration_seconds        histogram (s) — end-to-end
//	          vrátane retry, label attempt/final (F-302)
//	gnothective_investigations_total            counter — Traffic (worker)
//	gnothective_investigations_failed_total     counter — Errors (worker)
//	gnothective_investigations_stalled          gauge — počet neterminálnych
//	          investigácií starších ako 24 h (Q-203; norma: „should be 0").
//	          Registruje sa ako async gauge v cmd/gnothective, nie v NewMetrics
//	          (rovnaký režim ako queue_depth/outbox_depth/deps_state).
//	gnothective_verifier_verdicts_total       counter, label verdict ∈
//	          {approved,rejected,degraded} — rozhodnutia kvóra verifiera
//	          (requirement #53, D1; reťazce duplikované kvôli vrstveniu §4.5 ako pri
//	          Result*; pass-rate = approved/všetky v PromQL)
//	gnothective_verifier_feed_truncated_total   counter, label reason ∈
//	          {excerpts} — verifier feed orezaný excerpt budgetom (review finding
//	          AK-4). ID za budgetom feed uvádza ako "listed but
//	          not excerpted"; counter meria výskyt orezu, nie zlyhanie gate
//	gnothective_tool_errors_total               counter, label tool (bounded
//	          z tool registry)
//	gnothective_ingest_truncated_lines_total     counter (rename z gnot_)
//	gnothective_ingest_lag_seconds              gauge (s), label source —
//	          vekosť watermarku zdroja = ingest lag (Q-101 < 1 min
//	          alert pri > 60 s)
//	gnothective_ingest_duplicates_total     counter, label source —
//	          duplicitné (už existujúce, ON CONFLICT DO NOTHING) eventy
//	          zahodené deduplikáciou (requirement #53, D2, F-702 dedup rate)
//	gnothective_ingest_events_total         counter, label source —
//	          insertované (nové) eventy ingestu; priamy menovateľ k duplicite
//	          pre výpočet dedup rate (requirement #53, D2, F-702)
//	gnothective_deps_state                      gauge, labely dep/state bounded
//	gnothective_agent_slots_busy                gauge 0..GNOT_MAX_CONCURRENT
//	gnothective_queue_depth                     gauge (fronta P1–P4)
//	gnothective_outbox_depth                    gauge
//	gnothective_flow_ack_events_total counter, label flow (requirement
//	          kardinalita = počet flowov v Orbits, desiatky
//	          mien (§1.2), teda bounded ako pri labelu tool)
//	gnothective_funnel_l1_routed_total          counter — full-triage vetev L1
//	          (requirement, decision record; L1 box §4)
//	gnothective_funnel_l1_condition_total       counter — L1StateTrack vetev
//	          (CONDITION → StateTracker, §2.2)
//	gnothective_funnel_l1_blacklist_total       counter — L1Blacklist vetev
//	          (TEST/JS flowy zahodené + počítané)
//	gnothective_funnel_l3_merged_total          counter — nové L3 zlúčenia
//	          (korelácia, §4 L3 box; počítajú sa len nové hrany)
//	gnothective_funnel_l4_bands_total           counter, label band ∈ {P1..P4}
//	          (L4 priorizácia, §4.1; band nie je perzistentný → jediný
//	          spôsob, ako vidieť rozdelenie bandov, je táto séria)
//	gnothective_fastpath_ttfa_seconds           histogram (s) — čas zrod kopy
//	          (fast-path known-critical match pri vzniku) → jej Tier-1 emit
//	          (outbox insert); requirement S4, AC1 (sekundová TTFA)
//	gnothective_statement_grounding_skipped_total  counter, label reason ∈
//	          {basis_truncated} — D13 statement grounding musel preskočiť
//	          orezaný VIEW a dotiahnuť plné uložené raw_result (review finding, issue
//	          #216, AK-2; skip of VIEW-grounding je meraný jav, nie fail)
//	gnothective_citation_quote_support_flags_total  counter, label kind ∈
//	          {quote_does_not_support} — report-only podozrenia
//	          deterministického quote-support checku nad VŠETKÝMI reportmi
//	          (review finding, requirement; flag nemení verdict ani status, preto
//	          je counter jediný agregovaný signál výskytu)
//	gnothective_absence_unflagged_total  counter (bez labelov) — kanonický
//	          absence text nájdený BEZ príznaku empty=true na čítacej/
//	          klasifikačnej ceste (review finding, AK-4): obídenie
//	          kanonického write choke pointu jsonbSafeEvidence musí byť
//	          merateľné; counter nemení verdikt, meria výskyt obchádzky
//	gnothective_notification_dead_letter_total  counter — riadky
//	          notification_outbox, ktoré po vyčerpaní stropu pokusov prešli do
//	          terminálneho dead-letteru (review finding, AK-3). Žiadne
//	          labely (§2.8 kardinalita): počet je operátorský signál
//	          „notifikácie sa nedoručujú"; dôvod nesie last_error v riadku.
//
// Funnel počítadlá (requirement) majú NULOVÉ labely okrem band: kardinalita je
// viazaná na množstvo bandov (4), nie na mená flowov — L1 routing rozhoduje
// o vetve, nie o flowu, a flow už počítá flow_ack_events_total.
const (
	MetricInvestigationDuration     = MetricPrefix + "investigation_duration_seconds"
	MetricInvE2EDuration            = MetricPrefix + "inv_e2e_duration_seconds"
	MetricInvestigationsTotal       = MetricPrefix + "investigations_total"
	MetricInvestigationsFailedTotal = MetricPrefix + "investigations_failed_total"
	// MetricInvestigationsStalled — gauge zaseknutých neterminálnych
	// investigácií (Q-203, >24 h; norma „should be 0"). Rozšírenie kontraktu,
	// žiadne premenovanie existujúcich mien (§2.8 prefix disciplína).
	MetricInvestigationsStalled = MetricPrefix + "investigations_stalled"
	// MetricVerifierVerdictsTotal — rozhodnutia kvóra verifiera (requirement #53
	// D1): label verdict ∈ {approved,rejected,degraded} (reťazcové ZRKADLÁ
	// konštánt internal/core/agentloop/quorum.go — telemetry nesmie importovať
	// agentloop, vrstvenie §4.5, preto duplikát ako pri Result*).
	MetricVerifierVerdictsTotal = MetricPrefix + "verifier_verdicts_total"
	// MetricVerifierFeedTruncatedTotal — review finding (AK-4): verifier
	// feed orezaný excerpt budgetom (verifierMaxExcerpts); label reason je
	// bounded na {excerpts} (dnes jediný emission point — reálne ID za
	// budgetom feed uvádza v BUDGET sekcii, fantómové vynechá). Bez
	// investigation/evidence ID (§2.8 kardinalita).
	MetricVerifierFeedTruncatedTotal = MetricPrefix + "verifier_feed_truncated_total"
	MetricToolErrorsTotal            = MetricPrefix + "tool_errors_total"
	// MetricToolEmptyResultsTotal — prázdne úspešné výsledky nástrojov
	// (review finding, AK-4): per-tool empty-rate; cyklus 6 mal 46,7 %
	// perzistovaných evidencií prázdnych (loki_query 67 %, prom_query 52 %).
	// Label tool = BOUNDED zoznam z tool registry (rovnaká kardinalita ako
	// tool_errors_total; žiadne query ani cluster ID — §2.8).
	MetricToolEmptyResultsTotal = MetricPrefix + "tool_empty_results_total"
	// MetricLLMEmptyOutputTotal — prázdny LLM výstup klasifikovaný do bounded
	// 3-triednej taxonómie (review finding, AK-3/AK-5). Labely model + role +
	// class sú VŠETKY bounded: model = modelconfig reťazce, role ∈ {lead,
	// search, analyze, verify} (modelconfig.All()), class ∈ {E-stop, E-length,
	// E-transport} (fixná trojica, owner tokeny); žiadne investigation/cluster
	// ID (§2.8 kardinalita). E-stop je NEretryable → +1 = jeden event; E-length
	// ide existujúcou eskaláciou; E-transport = transportná chyba na walk site.
	MetricLLMEmptyOutputTotal = MetricPrefix + "llm_empty_output_total"
	// MetricLLMFallbackTotal — LLM fallback prepín (review finding, F4c)
	// podiel behov s fallbackom (eventy na začatú investigáciu) v dashboarde
	// APP-GNOTHECTIVE. Labely from/to = model identita z modelconfig reťazcov,
	// reason = bounded slovník fallbackReason() (timeout/http error/garbage
	// output/truncated json/empty output/protocol error/transport error/
	// unknown) — žiadne investigation/cluster ID (§2.8 kardinalita).
	MetricLLMFallbackTotal = MetricPrefix + "llm_fallback_total"
	// MetricProtocolParseFailedTotal — (D3): LLM odpoveď, ktorá
	// neprešla validáciou protokolu (parseModelResponseExt zlyhal) a beh sa
	// klasifikoval ako protocol_error. Labely model + role + class sú VŠETKY
	// bounded: model = modelconfig reťazce, role ∈ {lead, search, analyze,
	// verify} (modelconfig.All()), class = fixná failure trojica
	// {free_text, malformed_json, truncated} (ProtocolParseClass*). XML obálka
	// NIE je failure class — po #330 je XML→envelope konverzia SUCCESS, preto
	// má samostatný counter nižšie (mŕtvy label by klamal meno metriky).
	MetricProtocolParseFailedTotal = MetricPrefix + "protocol_parse_failed_total"
	// MetricProtocolXMLConvertedTotal — (D3): model poslal XML
	// obálku (Claude-style tool_call/invoke/parameter) a odpoveď sa úspešne
	// spracovala — XML→JSON envelope konverzia na loop seamе. Labely model +
	// role bounded (modelconfig reťazce / Role*); meria #330 fenomén
	// („model posiela XML") nezávisle od výsledku parsovania, teda živé
	// empirické potvrdenie miery javu post-fix. Ratio k LLM volaniam sa
	// počíta v PromQL (§2.8 — žiadne ratio inštrumenty).
	MetricProtocolXMLConvertedTotal = MetricPrefix + "protocol_xml_converted_total"
	// MetricProtocolDSMLConvertedTotal — (AC2): model poslal DSML
	// obálku (DeepSeek ｜DSML｜ tool volania v content kanáli) a odpoveď sa
	// úspešne spracovala — DSML→JSON envelope konverzia na loop seame. Labely
	// model + role bounded (modelconfig reťazce / Role*); success counter
	// rovnakej kultúry ako MetricProtocolXMLConvertedTotal (XML a DSML sú
	// vzájomne výlučné vstupy, preto samostatné countery, nie class label).
	// Ratio k LLM volaniam sa počíta v PromQL (§2.8 — žiadne ratio inštrumenty).
	MetricProtocolDSMLConvertedTotal = MetricPrefix + "protocol_dsml_converted_total"
	// MetricProtocolAliasHitTotal — (AC3): model poslal akciu pod
	// alias menom (invoke|call|call_tool|legacy tool) a parser ju pred
	// validáciou resolvoval na kanonickú akciu (tool_call). Success signál
	// affordance vrstvy; label alias je bounded uzavretá štvorica
	// (ProtocolAlias*), žiadny model/role rozmer. Ratio k LLM volaniam sa
	// počíta v PromQL (§2.8 — žiadne ratio inštrumenty).
	MetricProtocolAliasHitTotal = MetricPrefix + "protocol_alias_hit_total"
	// MetricProtocolUnknownActionTotal — (požiadavka 2, AC2): model
	// poslal neznámu akciu (napr. memory_write, remember, note — konflácia
	// tool vs action) a beh prešiel didaktickým repair turnom. Label action je
	// bounded: kanonické akcie + kľúče intent tabuľky {memory_write,remember,
	// note} + "other" (UnknownAction*), ľubovoľný modelový reťazec sa do
	// labelu nedostane. Ratio k LLM volaniam sa počíta v PromQL (§2.8).
	MetricProtocolUnknownActionTotal = MetricPrefix + "protocol_unknown_action_total"
	// MetricProtocolDidacticRepairSuccessTotal — (požiadavka 2)
	// repair turn po neznámej akcii vrátil platnú obálku — didaktický hint
	// (meno + zoznam akcií + najbližší návrh) zabral. Success counter bez
	// labelov; podiel úspechu = PromQL ratio k protocol_unknown_action_total.
	MetricProtocolDidacticRepairSuccessTotal = MetricPrefix + "protocol_didactic_repair_success_total"
	// MetricClosureRepairRoundsTotal — (AC5): odoslané didaktické
	// repair kolo closing checklistu (+1 za jeden turn, ktorý vyvolali
	// nerozhodnuté hypotézy pred final_report). Objem signál repair slučky;
	// podiel úspechu sa počíta v PromQL k success counteru (§2.8 — žiadne
	// ratio inštrumenty), bez labelov (len počty).
	MetricClosureRepairRoundsTotal = MetricPrefix + "closure_repair_rounds_total"
	// MetricHypothesesUndecidedAtFinalTotal — (AC5): počet
	// nerozhodnutých hypotéz v PRIJATOM reporte — disciplinárny dlh, ktorý
	// repair kolá nezvládli odstrániť (posledné slovo: koľko rivalov verdikt
	// reálne drží). Bez labelov (§2.8 kardinalita).
	MetricHypothesesUndecidedAtFinalTotal = MetricPrefix + "hypotheses_undecided_at_final_total"
	// MetricClosureRepairSuccessTotal — (AC5): repair kolo zabralo —
	// prijatý report po korekcii nemá nerozhodnutých rivalov. Success counter
	// bez labelov; podiel = PromQL ratio k closure_repair_rounds_total.
	MetricClosureRepairSuccessTotal = MetricPrefix + "closure_repair_success_total"
	MetricIngestTruncatedLinesTotal = MetricPrefix + "ingest_truncated_lines_total"
	MetricIngestLagSeconds          = MetricPrefix + "ingest_lag_seconds"
	// MetricIngestDuplicatesTotal — duplicitné eventy ingestu (requirement #53, D2
	// F-702 dedup rate): zahodené pri ON CONFLICT DO NOTHING; label source
	// (bounded GNOT_INGEST_SOURCES).
	MetricIngestDuplicatesTotal = MetricPrefix + "ingest_duplicates_total"
	// MetricIngestEventsTotal — insertované (nové) eventy ingestu (requirement #53
	// D2): label source; priamy menovateľ k duplicite pre dedup rate.
	MetricIngestEventsTotal = MetricPrefix + "ingest_events_total"
	MetricDepsState         = MetricPrefix + "deps_state"
	MetricAgentSlotsBusy    = MetricPrefix + "agent_slots_busy"
	MetricQueueDepth        = MetricPrefix + "queue_depth"
	MetricOutboxDepth       = MetricPrefix + "outbox_depth"
	// MetricFlowAckEventsTotal — počítané eventy UTLMENÉHO flowu
	// (FlowAcknowledgement, requirement). Miera „mute nič
	// nestráca": mutovaný flow ďalej produkuje a počítá sa, len netvorí
	// problem instances.
	MetricFlowAckEventsTotal = MetricPrefix + "flow_ack_events_total"
	// Funnel počítadlá L1→L4 (requirement, decision record): eksport
	// vetiev funnela do /metrics, aby bola priechodnosť dát merateľná bez logu.
	MetricFunnelL1RoutedTotal    = MetricPrefix + "funnel_l1_routed_total"
	MetricFunnelL1ConditionTotal = MetricPrefix + "funnel_l1_condition_total"
	MetricFunnelL1BlacklistTotal = MetricPrefix + "funnel_l1_blacklist_total"
	MetricFunnelL3MergedTotal    = MetricPrefix + "funnel_l3_merged_total"
	// MetricFunnelL4BandsTotal — label band ∈ {P1,P2,P3,P4} (bounded, 4
	// hodnoty — decision record; P-band sa do DB nepisuje, len priority_score).
	MetricFunnelL4BandsTotal = MetricPrefix + "funnel_l4_bands_total"
	// MetricTriggerSuppressedTotal — AntiRedundancy Suppress zamietnutia
	// triggeru (recidíva <12 h bez eskalácie, F-208; #136 CR-136-2):
	// by-design potlačenie redundantnej investigácie, mieriteľné bez logu.
	// Bez labelov (žiadne cluster ID — §2.8 kardinalita).
	MetricTriggerSuppressedTotal = MetricPrefix + "trigger_suppressed_total"
	// MetricNotifyRouteTotal — routing rozhodnutia notifikačného rules
	// engine (requirement, §2.8): label result ∈ {matched
	// skipped_mute, skipped_interval, no_rule, skipped_no_target} (bounded).
	MetricNotifyRouteTotal = MetricPrefix + "notify_route_total"
	// MetricNotifyRecipients — počet príjemcov jedného odoslaného
	// rozhodnutia (histogram, unit "1"; authority union E5 — multi-service
	// kopa má viac príjemcov). Zámerne NIE NewMetrics hist helper (ten
	// hardcoduje unit "s", telemetry/metrics.go:219 — počet príjemcov nie sú
	// sekundy).
	MetricNotifyRecipients = MetricPrefix + "notify_recipients"
	// MetricNotifyTierTotal — rozhodnutia tier enginu (requirement
	// §2.8; decision record D8 + rev. 1 D11): label tier ∈
	// {tier1,tier2,digest}, label result ∈ {emitted,suppressed_cooldown,
	// suppressed_once_per_verdict,deferred_retry,skipped_no_decision,
	// suppressed_digest,suppressed_no_action} — oba bounded. Hodnoty sú
	// reťazcové ZRKADLÁ
	// konštánt internal/core/notify/tier.go (Tier1/Tier2/TierDigest a
	// Result*) — telemetry NESMIE importovať notify (vrstvenie §4.5)
	// preto sa duplikujú rovnako ako pri Result* v notify_route_total; zmena
	// enumu v tier.go vyžaduje zmenu AJ tu (mismatch by ticho vyradil sériu).
	// ŽIADNE cluster IDs (§2.8: kardinalita nesmie rásť s počtom kôp).
	MetricNotifyTierTotal = MetricPrefix + "notify_tier_total"
	// MetricNotifyDigestEntries — počet záznamov jedného denného digestu
	// (histogram, unit "1"; requirement, §2.8). Rovnaká úvaha ako
	// MetricNotifyRecipients: počet nie sú sekundy, preto zámerne NIE
	// NewMetrics hist helper (hardcoduje unit "s").
	MetricNotifyDigestEntries = MetricPrefix + "notify_digest_entries"
	// MetricNotifyLinksTotal — priame odkazy do GUI emitované v notifikačnom
	// obsahu (#359), label kind ∈ {problem,investigation,review_queue,evidence}
	// (bounded — zrkadlí LinkKind* konštanty internal/core/notify/links.go;
	// telemetry NESMIE importovať notify, preto sa hodnoty duplikujú rovnako
	// ako pri Result*; zmena slovníka vyžaduje zmenu AJ tu). Žiadne URL ani
	// UUID v labeloch (§2.8 kardinalita). Nulové série pri prázdnom
	// GNOT_UI_BASE_URL sú viditeľný stav — WARN pri štarte ho vysvetlí.
	MetricNotifyLinksTotal = MetricPrefix + "notify_links_total"
	// MetricRetentionDeletedTotal — DS-02 retention cleanup (requirement
	// §2.8): zmazané riadky CronJobom gnot-retention. Label kind ∈
	// {evidence,event} (bounded — dva druhy mazaných entít; evidence 90 d,
	// events 30 d, §DS-02).
	MetricRetentionDeletedTotal = MetricPrefix + "retention_deleted_total"
	// MetricRetentionErrorsTotal — chyby retention behu. Label kind ∈
	// {enumerate,materialize,delete_evidence,delete_event} (bounded — štyri
	// fázy DS-02 poradia: zoznam closed-with-old-evidence → MaterializeExcerpts
	// → batch delete evidence → batch delete events; chyba v ktorej fáze).
	MetricRetentionErrorsTotal = MetricPrefix + "retention_errors_total"
	// MetricRetentionDurationSeconds — dĺžka jedného behu retention (histogram,
	// unit "s"; raz za beh, requirement).
	MetricRetentionDurationSeconds = MetricPrefix + "retention_duration_seconds"
	// MetricFastPathTTFASeconds — čas od zrodu known-critical kopy (fast-path
	// known-pattern match pri jej vzniku, requirement S4) po jej Tier-1
	// emit (outbox insert). histogram, unit "s" (AC1: sekundová TTFA, nie
	// minútová). ŽIADNE cluster ID (§2.8: kardinalita nesmie rásť s počtom
	// kôp) — meria sa rozdelenie času zrod→emit, nie per-kopa séria.
	MetricFastPathTTFASeconds = MetricPrefix + "fastpath_ttfa_seconds"
	// MetricSOEnvelopeDisabledTotal — requesty, ktorým bolo potlačené
	// response_format obálky structured outputs (requirement, AK-3b)
	// model bez SO podpory (modelconfig.SupportsStructuredOutputs = false)
	// dostane request bez response_format — by-design degradácia, merateľná
	// bez nahliadnutia do logov. Bez labelov (kardinalita §2.8: žiadne
	// per-model labely, žiadne cluster ID).
	MetricSOEnvelopeDisabledTotal = MetricPrefix + "so_envelope_disabled_total"
	// MetricReportSaveFailuresTotal — zlyhania perzistencie reportu
	// review finding, S-M2, AK-2; incident buildu 92e1d556: Save padal na SQLSTATE
	// 42703 a report sa stratil ticho — WARN log nestačil). Label reason je
	// BOUNDED: SQLSTATE kód (5 znakov, napr. "42703") ak je extrahovateľný z
	// chyby, inak pevný token "unknown"; raw error text sa NIKDY nesmie stať
	// labelom (§2.8 kardinalita — err.Error() nesie SQL, hodnoty, ID).
	MetricReportSaveFailuresTotal = MetricPrefix + "report_save_failures_total"
	// MetricStatementGroundingSkippedTotal — D13 statement grounding narazil na
	// OREZANÝ VIEW bázy a musel preskočiť grounding nad ním (plné uložené
	// raw_result sa dotiahne portom GetGroundingRaw; review finding, AK-2).
	// Label reason je BOUNDED — StatementGroundingSkipBasisTruncated (orezaný
	// VIEW) alebo StatementGroundingSkipMissingBasis (review finding, cited
	// evidence_id, ktorý store nepozná — konzument poľa Grounding.MissingBasis);
	// žiadne evidence ID ani text tokenu (§2.8 kardinalita). Počíta sa bez
	// ohľadu na status root cause aj bez ohľadu na to, či sa tokeny z plného raw
	// recoverli (meraný jav = skip VIEW-groundingu, nie zlyhanie).
	MetricStatementGroundingSkippedTotal = MetricPrefix + "statement_grounding_skipped_total"
	// MetricCitationQuoteSupportFlagsTotal — review finding (requirement I3)
	// report-only quote-support podozrenia z deterministického checku nad
	// VŠETKÝMI reportmi (nielen PROVEN; D13 precedens). Label kind je BOUNDED
	// na kind slovník LLM verifiera — dnes jediná hodnota
	// "quote_does_not_support" (reťazcové zrkadlo
	// citation.QuoteSupportKindDoesNotSupport; telemetry nesmie importovať
	// citation, vrstvenie §4.5, rovnaká kultúra ako verdict label). Flag
	// NEMENÍ verdikt claimu ani status reportu — counter meria výskyt
	// podozrenia, nie zlyhanie gate-u.
	MetricCitationQuoteSupportFlagsTotal = MetricPrefix + "citation_quote_support_flags_total"
	// MetricAbsenceUnflaggedTotal — review finding (AK-4): kanonický
	// absence text (napr. „0 entries for …") nájdený pri klasifikácii BEZ
	// príznaku empty=true — dôkaz obídenia kanonického write choke pointu
	// jsonbSafeEvidence (single-key obálka / plain string). Bez labelov (§2.8
	// kardinalita — žiadne evidence/investigation ID); inkrementuje cmd
	// adaptér absenceUnflaggedMetric (citation.AbsenceUnflaggedRecorder seam)
	// a absence mapa eliminationAbsence. Počíta sa per detekcia, nie per
	// unikátne evidence ID.
	MetricAbsenceUnflaggedTotal = MetricPrefix + "absence_unflagged_total"
	// MetricAbsenceUnclassifiedTotal — review finding (AK-3): prázdnotový
	// text z NEREGISTROVANEJ rodiny (negácia/prázdnota bez kanonického tvaru
	// a bez merateľného obsahu) klasifikovaný fail-closed ako partial. Label
	// tool je BOUNDED registrovanými nástrojmi (rovnaká kardinalita ako
	// gnothective_tool_errors_total{tool} / tool_empty_results_total{tool},
	// §2.8 — žiadne query, žiadne evidence/cluster ID). Counter odpovedá na
	// otázku „ktoré nástroje generujú nepoznané prázdne texty" = priorita
	// registrácie tvarov. NIE je to #234 unflagged counter (ten meria
	// KANONICKÝ text bez empty flagu — iný jav, iná sémantika).
	MetricAbsenceUnclassifiedTotal = MetricPrefix + "absence_unclassified_total"
	// MetricNotifyDeadLetterTotal — notifikačný outbox: riadky, ktoré po
	// vyčerpaní stropu pokusov (GNOT_NOTIFY_OUTBOX_MAX_ATTEMPTS) prešli do
	// terminálneho dead-letteru (review finding, AK-3). Bez labelov (§2.8
	// kardinalita nesmie rásť s počtom správ; dôvod je v riadku last_error).
	// Inkrementuje cmd adaptér PRÁVE RAZ za úspešný prechod MarkDeadLetter —
	// rovnaký režim ako ostatné cmd-produced countery; core/notify nesmie
	// importovať telemetry (vrstvenie §4.5), preto je producent v cmd.
	MetricNotifyDeadLetterTotal = MetricPrefix + "notification_dead_letter_total"
	// MetricCitationRepairTotal — review finding (S5, AK-1/AK-2): repair turn
	// citation gate-u, JEDEN záznam per TURN (nie per claim). Label outcome ∈
	// {applied, rejected, failed, skipped} a reason = bounded failure class
	// turnu (CitationRepairReason* nižšie). Efekt repair cesty je bez tohto
	// counteru nemerateľný (A/B cieľ review finding); produkcia: agentloop seam
	// CitationRepairRecorder, cmd adaptér citationRepairMetric.
	MetricCitationRepairTotal = MetricPrefix + "citation_repair_total"
	// MetricCitationClaimDroppedTotal — review finding (S5): claimy, ktoré
	// repair turn ZAHODIL (nedoložiteľný claim je poctivý výsledok, ale nikdy
	// ticho). Jeden záznam per aplikovaný drop. Label reason = bounded failure
	// class claimu; model free-text Claim.DropReason ide VÝHRADNE do auditu
	// History.Timeline, nikdy do labelu (§2.8 kardinalita).
	MetricCitationClaimDroppedTotal = MetricPrefix + "citation_claim_dropped_total"
	// MetricSubAgentCallsTotal — review finding (§E4.5): JEDEN záznam
	// per sub-agentný beh (nie per krok). Labely type ∈ {search, analyze,
	// verify} a outcome ∈ {ok, rejected, error, step_cap} (SubAgentCall* nižšie,
	// bounded slovník §2.8). Bez tohto counteru bolo 0/12 investigácií
	// s delegáciou merateľných len ručne; produkcia: agentloop seam
	// SubAgentRunRecorder, cmd adaptér subAgentRunMetric.
	MetricSubAgentCallsTotal = MetricPrefix + "subagent_calls_total"
	// MetricSubAgentEvidenceCitedTotal — review finding (§E4.5)
	// počet evidence_ids, ktoré sub-agent vrátil leadovi k citovaniu. Menovateľ
	// hodnoty delegácie: sub-agent, ktorý „niečo našiel", ale nevrátil citujúci
	// dôkaz, je pre epistemickú maticu rovnaký ako žiadny. Bez labelov (§2.8).
	MetricSubAgentEvidenceCitedTotal = MetricPrefix + "subagent_evidence_cited_total"
	// MetricSubAgentStepsUsed — review finding (§8 D4 merací záväzok)
	// per-beh počet skutočne spotrebovaných krokov (Int64Histogram, unit "1").
	// Práve toto rozdelenie rozhoduje, či cap 20 zostane alebo sa vráti na 12
	// (hranica: priemer > 12 krokov).
	MetricSubAgentStepsUsed = MetricPrefix + "subagent_steps_used"
	// MetricSubAgentTokens — review finding (§8 D4 merací záväzok): per-beh
	// tokenová spotreba sub-agenta (Int64Histogram, unit "1"). Spolu so
	// steps_used drží nákladové riziko R-46 merateľné (hranica: +20 %
	// tokenov/investigáciu).
	MetricSubAgentTokens = MetricPrefix + "subagent_tokens"
	// MetricMemoryFactsTotal — review finding (S6, owner addendum
	// merateľnosť): fakty uložené nástrojom memory_write počas behu
	// (investigation_memory). Bez labelov (§2.8 kardinalita — investigation
	// ani evidence ID sa do labelu nikdy nedostanú). Menovateľ AK-3 podielu.
	MetricMemoryFactsTotal = MetricPrefix + "memory_facts_total"
	// MetricMemoryFactsWithFullEvidenceTotal — review finding (S6): fakty
	// ktorých VŠETKY evidence_ids boli pri uložení plne podložené (P3 predikát
	// complete || full_loaded_at). Čitateľ AK-3:
	// memory_facts_with_full_evidence_total / memory_facts_total = 1,0 na
	// referenčnom behu. Bez labelov. Prípona _total je explicitná: Prometheus
	// prekladá monotónne sumy na *_total (otlptranslator) a kontrakt vyžaduje
	// presnú zhodu mena so sériou (§2.8 konvencia counters _total).
	MetricMemoryFactsWithFullEvidenceTotal = MetricPrefix + "memory_facts_with_full_evidence_total"
	// MetricEvidenceTruncatedRendersTotal — review finding (S6): bounded
	// render dôkazu do MODEL kontextu (lead tool result + sub-agent tool result
	// + doRefetch key-line view). Ingest ani verifier feed sa NEPočítajú
	// (ingest je part-A doména uloženej veľkosti, verifier má vlastnú sériu
	// verifier_feed_truncated_total). Label surface je BOUNDED množina
	// {lead,subagent,refetch} (EvidenceRenderSurface*), žiadne ID (§2.8).
	MetricEvidenceTruncatedRendersTotal = MetricPrefix + "evidence_truncated_renders_total"
	// MetricEvidenceBytesTotal — review finding (S6, owner addendum)
	// kumulatívne bajty ULOŽENEJ formy dôkazu pri record (po DS-08 stropovej
	// obálke a jsonb normalizácii). Bytes podľa §2.8 (_bytes); menovateľ
	// retained-ratio výrazu.
	MetricEvidenceBytesTotal = MetricPrefix + "evidence_bytes_total"
	// MetricEvidenceDownsizedBytesTotal — review finding (S6): kumulatívne
	// bajty odobraté selektívnym downsizingom plných payloadov pri close
	// (OnClosed hook) aj v retention-run backstope. Store počíta presne
	// (octet_length pred/po). Ratio sa NEexponuje ako nový inštrument (§2.8:
	// pomery sa odvodzujú v PromQL) — evidence_full_retained_ratio =
	// 1 - increase(gnothective_evidence_downsized_bytes_total[X]) /
	// increase(gnothective_evidence_bytes_total[X]).
	MetricEvidenceDownsizedBytesTotal = MetricPrefix + "evidence_downsized_bytes_total"
	// MetricToolResultTruncatedTotal — (IA audit 2026-11-26): tool
	// výsledok nad GNOT_TOOL_RESULT_MAX_BYTES → prvých N bajtov + explicitný
	// truncated marker. Label tool je BOUNDED množinou registrovaných nástrojov
	// (rovnaká kardinalita ako tool_errors_total; §2.8 — žiadne query/ID).
	// Produkčný inkrement: cmd adaptér toolResultAuditMetric (agentloop.
	// ToolResultAuditRecorder seam). Refill rate = tool_result_chunk_requests /
	// tool_result_truncated (PromQL, pomery sa neexponujú).
	MetricToolResultTruncatedTotal = MetricPrefix + "tool_result_truncated_total"
	// MetricToolResultChunkRequestsTotal —: get_chunk refill
	// requesty. Label outcome je BOUNDED {served,complete,error}
	// (ToolChunkOutcome*); čísla (total/returned bajty) ostávajú v logu a
	// transcript markeri, nikdy v labeloch (§2.8).
	MetricToolResultChunkRequestsTotal = MetricPrefix + "tool_result_chunk_requests_total"
)

// EvidenceRenderSurface* — bounded hodnoty labelu surface pre
// MetricEvidenceTruncatedRendersTotal (review finding S6): lead = lead tool
// result render (truncateLines), subagent = sub-agent tool result render,
// refetch = doRefetch key-line render (KeyLineAgentTextFlagged). Kardinalita je
// viazaná na túto trojicu, nie na počet investigácií/evidence (§2.8). Hodnoty
// sú zrkadlom agentloop EvidenceRenderSurface* (agentloop nesmie importovať
// telemetry, vrstvenie §4.5; parita pin v cmd teste).
const (
	// EvidenceRenderSurfaceLead — lead tool result render.
	EvidenceRenderSurfaceLead = "lead"
	// EvidenceRenderSurfaceSubagent — sub-agent tool result render.
	EvidenceRenderSurfaceSubagent = "subagent"
	// EvidenceRenderSurfaceRefetch — doRefetch key-line render.
	EvidenceRenderSurfaceRefetch = "refetch"
)

// ToolChunkOutcome* — bounded hodnoty labelu outcome pre
// MetricToolResultChunkRequestsTotal: served = výrez s ďalším
// zvyškom, complete = výrez dočítal výsledok, error = neplatný request.
// Zrkadlo agentloop ToolChunkOutcome* (agentloop nesmie importovať telemetry,
// vrstvenie §4.5; parita pin v cmd teste).
const (
	// ToolChunkOutcomeServed — chunk request s ďalším zvyškom.
	ToolChunkOutcomeServed = "served"
	// ToolChunkOutcomeComplete — chunk request dočítal výsledok (alebo offset
	// za koncom → prázdny výrez s koncovým markerom).
	ToolChunkOutcomeComplete = "complete"
	// ToolChunkOutcomeError — neplatný chunk request (chýbajúce evidence_id,
	// nedostupný/neznámy evidence store).
	ToolChunkOutcomeError = "error"
)

// StatementGroundingSkipBasisTruncated — hodnota labelu reason pre
// MetricStatementGroundingSkippedTotal: statement vošiel do truncation cesty
// (bounded vocabular §2.8; review finding, AK-2). Jediný zdroj literálu —
// cmd adaptér aj kontraktové testy ju používajú namiesto druhého reťazca
// (Sonar CPD pitfall note).
const StatementGroundingSkipBasisTruncated = "basis_truncated"

// StatementGroundingSkipMissingBasis — hodnota labelu reason pre
// MetricStatementGroundingSkippedTotal: grounding narazil na cited evidence_id,
// ktorý store nepozná (Grounding.MissingBasis;, rule 4 = diagnostické
// pole bez konzumenta je defect). Meraný jav je fail-open A pravidla — báza sa
// preskočí a existencia id patrí A4 unknown_evidence, takže counter NEMENÍ
// verdikt; drží observability stopu pre D13 cestu. Bounded (žiadne id v labeli).
const StatementGroundingSkipMissingBasis = "missing_basis"

// VerifierFeedTruncReasonExcerpts — hodnota labelu reason pre
// MetricVerifierFeedTruncatedTotal: feed orezal excerpt budget
// (verifierMaxExcerpts; review finding, AK-4). Jediný zdroj literálu —
// cmd adaptér aj kontraktové testy ju používajú namiesto druhého reťazca
// (rovnaká kultúra ako StatementGroundingSkip*; bounded vocabular §2.8).
const VerifierFeedTruncReasonExcerpts = "excerpts"

// Menovky labelu outcome pre MetricCitationRepairTotal (review finding, S5)
// BOUNDED slovník — hodnoty musia byť zhodné s agentloop
// citationRepairOutcome* (agentloop nesmie importovať telemetry, vrstvenie
// §4.5; pin v agentloop teste). applied = turn prijatý, rejected = apply-guard
// odmietol odpoveď, failed = turn zlyhal (LLM/parse/marshal), skipped = turn sa
// NEskúsil, hoci bolo čo repairovať (cap vyčerpaný).
const (
	CitationRepairOutcomeApplied  = "applied"
	CitationRepairOutcomeRejected = "rejected"
	CitationRepairOutcomeFailed   = "failed"
	CitationRepairOutcomeSkipped  = "skipped"
)

// Menovky labelu type pre MetricSubAgentCallsTotal (review finding
// §E4.5): BOUNDED slovník — hodnoty musia byť zhodné s agentloop SubAgentType
// (search/analyze/verify; agentloop nesmie importovať telemetry, vrstvenie
// §4.5; parita pin v telemetrii aj v cmd). Lead nie je sub-agent, takže sa
// v labeli nikdy neobjaví.
const (
	// SubAgentCallTypeSearch — vyhľadávací sub-agent (dôkazy z read-only zdrojov).
	SubAgentCallTypeSearch = "search"
	// SubAgentCallTypeAnalyze — syntetizačný sub-agent (reasoning nad evidenciou).
	SubAgentCallTypeAnalyze = "analyze"
	// SubAgentCallTypeVerify — overovací sub-agent (replikácia dopytov).
	SubAgentCallTypeVerify = "verify"
)

// Menovky labelu outcome pre MetricSubAgentCallsTotal (review finding
// §E4.5): BOUNDED slovník — hodnoty musia byť zhodné s agentloop
// SubAgentOutcome* (parita pin). ok = finálny report + ≥1 evidence_id,
// rejected = beh bez jediného evidence_id („none", NIKDY protidôkaz),
// error = hard error (whitelist/fork-bomb guard, parse, per-call cap, LLM),
// step_cap = vyčerpaný vlastný strop krokov bez finálneho reportu.
const (
	// SubAgentCallOutcomeOK — finálny report + ≥ 1 evidence_id.
	SubAgentCallOutcomeOK = "ok"
	// SubAgentCallOutcomeRejected — beh bez jediného evidence_id.
	SubAgentCallOutcomeRejected = "rejected"
	// SubAgentCallOutcomeError — hard error terminujúci sub-agenta.
	SubAgentCallOutcomeError = "error"
	// SubAgentCallOutcomeStepCap — vyčerpaný strop krokov bez finálneho reportu.
	SubAgentCallOutcomeStepCap = "step_cap"
)

// SubAgentLabelUnknown — jediný bounded fallback pre sub-agent labely, keď
// adaptér dostane hodnotu mimo slovníka (kardinalita ostáva fixná, §2.8).
const SubAgentLabelUnknown = "unknown"

// SubAgentCallTypeBounded — projekcia labelu type na bounded slovník
// (neznáma hodnota → SubAgentLabelUnknown). Drží kardinalitu counteru fixnú
// aj keby agentloop niekedy poslal nový typ bez updatu kontraktu.
func SubAgentCallTypeBounded(v string) string {
	switch v {
	case SubAgentCallTypeSearch, SubAgentCallTypeAnalyze, SubAgentCallTypeVerify:
		return v
	default:
		return SubAgentLabelUnknown
	}
}

// SubAgentCallOutcomeBounded — projekcia labelu outcome na bounded slovník
// (neznáma hodnota → SubAgentLabelUnknown), rovnaká úvaha ako
// SubAgentCallTypeBounded.
func SubAgentCallOutcomeBounded(v string) string {
	switch v {
	case SubAgentCallOutcomeOK, SubAgentCallOutcomeRejected,
		SubAgentCallOutcomeError, SubAgentCallOutcomeStepCap:
		return v
	default:
		return SubAgentLabelUnknown
	}
}

// Menovky labelu class pre MetricProtocolParseFailedTotal (D3)
// BOUNDED failure slovník — hodnoty musia byť zhodné s agentloop
// protocolParseClass* (agentloop nesmie importovať telemetry, vrstvenie §4.5;
// parita pin v cmd). PRESNE tri hodnoty (kardinalita §2.8 ostáva fixná):
//   - free_text: čistý free-text (ErrFreeTextResponse),
//   - truncated: nevybalansovaný JSON / "unexpected end of JSON input",
//   - malformed_json: všetko ostatné (nevalidná obálka, type-error, ...).
//
// XML sa tu ZÁMERNE neobjavuje — po #330 je XML→envelope konverzia success,
// nie failure (samostatný MetricProtocolXMLConvertedTotal).
const (
	// ProtocolParseClassFreeText — model odpovedal čistým free-textom.
	ProtocolParseClassFreeText = "free_text"
	// ProtocolParseClassMalformedJSON — nevalidná/neúplná JSON obálka (default).
	ProtocolParseClassMalformedJSON = "malformed_json"
	// ProtocolParseClassTruncated — odrezaný JSON (nevybalansované zátvorky).
	ProtocolParseClassTruncated = "truncated"
)

// ProtocolParseClassBounded — projekcia labelu class na bounded slovník
// (neznáma hodnota → ProtocolParseClassMalformedJSON, fail-closed klasifikácia
// parse zlyhania). Drží kardinalitu counteru fixnú aj keby agentloop niekedy
// poslal nový class bez updatu kontraktu (rovnaká úvaha ako
// SubAgentCallTypeBounded).
func ProtocolParseClassBounded(v string) string {
	switch v {
	case ProtocolParseClassFreeText, ProtocolParseClassMalformedJSON, ProtocolParseClassTruncated:
		return v
	default:
		return ProtocolParseClassMalformedJSON
	}
}

// Menovky labelu alias pre MetricProtocolAliasHitTotal (AC3)
// BOUNDED uzavretá množina — presne štyri alias mená, ktoré parser resolvuje
// pred validáciou (agentloop actionAliasTable; parita pin v cmd):
//   - invoke, call, call_tool — synonymá pre tool_call,
//   - tool — legacy alias (spätná kompatibilita, #136).
//
// Žiadne iné hodnoty sa do labelu nedostanú: ProtocolAliasBounded neznámu
// hodnotu vráti ako "" a cmd adaptér takú observáciu zahodí — kardinalita
// §2.8 zostáva 4 (na rozdiel od class labelu tu neexistuje fail-closed
// náhrada, lebo alias nemá "default" vetvu).
const (
	// ProtocolAliasInvoke — alias "invoke" (→ tool_call).
	ProtocolAliasInvoke = "invoke"
	// ProtocolAliasCall — alias "call" (→ tool_call).
	ProtocolAliasCall = "call"
	// ProtocolAliasCallTool — alias "call_tool" (→ tool_call).
	ProtocolAliasCallTool = "call_tool"
	// ProtocolAliasTool — legacy alias "tool" (→ tool_call).
	ProtocolAliasTool = "tool"
)

// ProtocolAliasBounded — projekcia labelu alias na bounded uzavretú množinu
// (AC3). Neznáma hodnota → "" (adaptér observáciu zahodí, žiadna
// nová séria). Drží kardinalitu counteru fixnú aj keby agentloop niekedy
// poslal alias mimo tabuľky (rovnaká úvaha ako ProtocolParseClassBounded).
func ProtocolAliasBounded(v string) string {
	switch v {
	case ProtocolAliasInvoke, ProtocolAliasCall, ProtocolAliasCallTool, ProtocolAliasTool:
		return v
	default:
		return ""
	}
}

// Menovky labelu action pre MetricProtocolUnknownActionTotal
// požiadavka 2): BOUNDED uzavretá množina — kľúče intent tabuľky
// (agentloop unknownActionIntentTable; parita pin v cmd), kanonické action
// hodnoty (ako neznáma akcia sa nikdy neemitujú, projekcia ich drží pre
// úplnosť emitenta) a "other" ako jediný catch-all. Na rozdiel od alias labelu
// sa neznáma hodnota NEZAHADZUJE — projektuje sa na "other", aby podiel
// neznámych akcií mimo známych konflácií ostal merateľný; kardinalita §2.8
// zostáva 8.
const (
	// UnknownActionMemoryWrite — model poslal memory_write ako action (je to
	// TOOL cez tool_call; didaktický repair to pomenuje).
	UnknownActionMemoryWrite = "memory_write"
	// UnknownActionRemember — model poslal remember ako action (→ finding).
	UnknownActionRemember = "remember"
	// UnknownActionNote — model poslal note ako action (→ finding).
	UnknownActionNote = "note"
	// UnknownActionOther — všetko ostatné (ľubovoľný iný modelový reťazec).
	UnknownActionOther = "other"
)

// UnknownActionBounded — projekcia labelu action na bounded uzavretú množinu
// (požiadavka 2). Neznáma hodnota → "other" (fail-closed catch-all
// žiadna nová séria). Drží kardinalitu counteru fixnú aj keby agentloop
// poslal meno mimo intent tabuľky.
func UnknownActionBounded(v string) string {
	switch v {
	case "plan", "tool_call", "finding", "final_report",
		UnknownActionMemoryWrite, UnknownActionRemember, UnknownActionNote, UnknownActionOther:
		return v
	default:
		return UnknownActionOther
	}
}

// Menovky labelu reason pre MetricCitationRepairTotal aj
// MetricCitationClaimDroppedTotal (review finding, S5): BOUNDED failure
// class slovník — zrkadlo citation.Reason* (evidence_not_found,
// excerpt_mismatch, entity_mismatch, number_mismatch) + label_mismatch
// (repair-only trieda) + statement_not_grounded (report-level D13 trieda).
// Pin proti citation.Reason* je v cmd (telemetry nesmie importovať citation,
// vrstvenie §4.5). Model free-text (Claim.DropReason) sa do labelu NIKDY
// nedostane — patrí výhradne do auditu.
const (
	CitationRepairReasonEvidenceNotFound     = "evidence_not_found"
	CitationRepairReasonExcerptMismatch      = "excerpt_mismatch"
	CitationRepairReasonEntityMismatch       = "entity_mismatch"
	CitationRepairReasonNumberMismatch       = "number_mismatch"
	CitationRepairReasonLabelMismatch        = "label_mismatch"
	CitationRepairReasonStatementNotGrounded = "statement_not_grounded"
	// CitationRepairReasonPeripheralCitationFail — okrajový claim zahodený
	// citation gate-om bez demócie verdiktu (review finding AK-5). Zrkadlí
	// citation.ClaimDropReasonPeripheralCitationFail (pin v cmd); audit má
	// rovnaký reťazec v History.Timeline (`claim_dropped: ... reason=...`).
	CitationRepairReasonPeripheralCitationFail = "peripheral_citation_fail"
)

// Framework metriky — BEZ prefixu (§2.8 Rule 1). Mená sú Prometheus-tvar
// (štandard uvádza http_server_request_duration_seconds); Prometheus reader
// ich dostane z otelhttp/httpconv konverziou z bodkovaného mena.
const (
	MetricHTTPServerRequestDuration = "http_server_request_duration_seconds"
	MetricDBClientOperationDuration = "db_client_operation_duration_seconds"
	MetricGenAITokenUsageTotal      = "gen_ai_client_token_usage_total"
)

// Fmt vzory chýb registrácie inštrumentov. Ide o fmt reťazce s %s (meno
// metriky) + %w (príčina od OTel) — stabilná časť hlášky je konštanta,
// premenné ostávajú v argumentoch. Konštantou sa drží jednotný tvar hlášky
// pre všetky inštrumenty jedného druhu (sonar S1192, #89); rozbitie
// formátu (napr. zámena %w za %v) by inak bolo tiché na 12 miestach.
const (
	errFmtHistogram = "telemetry: histogram %s: %w"
	errFmtCounter   = "telemetry: counter %s: %w"
)

// businessName — povolený tvar business mena: prefix + lowercase identifikátor.
var businessName = regexp.MustCompile(`^` + MetricPrefix + `[a-z][a-z0-9_]*$`)

// BusinessMetricName — postavi business meno zo suffixu a overí ho proti
// §2.8 pravidlám (predíde menám ako gnot_..., duplicitnému prefixu,
// uppercase/inej diakritike).
func BusinessMetricName(suffix string) (string, error) {
	s := strings.TrimSpace(suffix)
	if s == "" {
		return "", errors.New("telemetry: prázdny suffix metrického mena")
	}
	if strings.HasPrefix(s, legacyMetricPrefix) {
		return "", fmt.Errorf("telemetry: prefix %q je zrušený (§2.8 mandated renames) — použi %s%s",
			legacyMetricPrefix, MetricPrefix, strings.TrimPrefix(s, legacyMetricPrefix))
	}
	name := s
	if !strings.HasPrefix(s, MetricPrefix) {
		name = MetricPrefix + s
	}
	if !businessName.MatchString(name) {
		return "", fmt.Errorf("telemetry: neplatné business meno %q (očakávam %s[a-z][a-z0-9_]*)", name, MetricPrefix)
	}
	return name, nil
}

// IsBusinessMetricName — kontrola, či meno patrí do business rodiny (§2.8).
// Používa sa v kontrakových testoch a pri gate kontrole mien.
func IsBusinessMetricName(name string) bool { return businessName.MatchString(name) }

// businessMetricNames — kontraktový zoznam business metrík (§2.8), vydelený
// z funkcie BusinessMetricNames kvôli funlen advisory limitu (S8).
var businessMetricNames = []string{
	MetricInvestigationDuration,
	MetricInvE2EDuration,
	MetricInvestigationsTotal,
	MetricInvestigationsFailedTotal,
	// Q-203 gauge zaseknutých neterminálnych investigácií (>24 h; norma
	// „should be 0", cmd async gauge registrácia). Rozšírenie bez rename.
	MetricInvestigationsStalled,
	// verifier kvórum (requirement #53, D1): rozhodnutia verdict ∈ {approved
	// rejected, degraded}.
	MetricVerifierVerdictsTotal,
	// review finding (AK-4): verifier feed orezaný excerpt budgetom —
	// label reason bounded na {excerpts}; meria výskyt orezu, nie verdikt.
	MetricVerifierFeedTruncatedTotal,
	MetricToolErrorsTotal,
	// review finding (AK-4): prázdne úspešné výsledky nástrojov —
	// per-tool empty-rate, menovateľ budgetu agenta.
	MetricToolEmptyResultsTotal,
	// review finding (AK-3/AK-5): prázdny LLM výstup (E-stop/E-length/
	// E-transport) — podiel empty-output eventov per model+role+class; základ
	// pre dashboard (fallback-share view + class rozmer panelu 5).
	MetricLLMEmptyOutputTotal,
	// review finding (F4c): fallback prepiny (from→to + reason) —
	// čitateľ pre "podiel behov s fallbackom" panel (eventy / začatá
	// investigácia; distinct-run podiel nie je z counterov odvoditeľný).
	MetricLLMFallbackTotal,
	// (D3): protokol parse zlyhania {model,role,class} + úspešné
	// XML→envelope konverzie {model,role} — observability #330 fenoménu bez
	// logov; XML konverzia je SUCCESS trieda, preto samostatný counter (nie
	// class na failed counteri — mŕtvy label by klamal meno metriky).
	MetricProtocolParseFailedTotal,
	MetricProtocolXMLConvertedTotal,
	// (AC2): DSML→envelope konverzie {model,role} — success counter
	// vedľa XML counteru (XML a DSML vzájomne výlučné vstupy).
	MetricProtocolDSMLConvertedTotal,
	// (AC3): alias akcie resolvovaný pred validáciou {alias} —
	// bounded uzavretá štvorica invoke|call|call_tool|tool.
	MetricProtocolAliasHitTotal,
	// (požiadavka 2, AC2): didaktický repair neznámej akcie —
	// unknown-action counter {action} s bounded projekciou a didactic-success
	// counter bez labelov (ratio sa počíta v PromQL).
	MetricProtocolUnknownActionTotal,
	MetricProtocolDidacticRepairSuccessTotal,
	// (AC5): closure repair slučka — repair kolá, disciplinárny dlh
	// pri final_report a úspech korekcie (tri countery bez labelov; ratio sa
	// počíta v PromQL, nie ako inštrument).
	MetricClosureRepairRoundsTotal,
	MetricHypothesesUndecidedAtFinalTotal,
	MetricClosureRepairSuccessTotal,
	MetricIngestTruncatedLinesTotal,
	MetricIngestLagSeconds,
	// ingest dedup rate (requirement #53, D2): zahodené duplicity + insertované
	// nové eventy, obe {source}.
	MetricIngestDuplicatesTotal,
	MetricIngestEventsTotal,
	MetricDepsState,
	MetricAgentSlotsBusy,
	MetricQueueDepth,
	MetricOutboxDepth,
	MetricFlowAckEventsTotal,
	// funnel L1→L4 (requirement, decision record — extension of this
	// contract, §2.8 table updated in the same MR)
	MetricFunnelL1RoutedTotal,
	MetricFunnelL1ConditionTotal,
	MetricFunnelL1BlacklistTotal,
	MetricFunnelL3MergedTotal,
	MetricFunnelL4BandsTotal,
	// AntiRedundancy Suppress zamietnutia triggeru (#136 CR-136-2,
	// F-208): by-design potlačenie, doteraz len ERRO log spam.
	MetricTriggerSuppressedTotal,
	// notify rules engine (requirement): routing rozhodnutia +
	// počet príjemcov (authority union E5).
	MetricNotifyRouteTotal,
	MetricNotifyRecipients,
	// notify tier engine (requirement, decision record D8/rev. 1 D11)
	// tier rozhodnutia + počet záznamov denného digestu.
	MetricNotifyTierTotal,
	MetricNotifyDigestEntries,
	// notify GUI odkazy (#359): emitované priame odkazy v e-mailovom obsahu,
	// bounded kind {problem,investigation,review_queue,evidence}.
	MetricNotifyLinksTotal,
	// retention cleanup (requirement, §2.8): DS-02 mazanie
	// evidence (90 d) + orbit_event (30 d) CronJobom gnot-retention.
	MetricRetentionDeletedTotal,
	MetricRetentionErrorsTotal,
	MetricRetentionDurationSeconds,
	// fast-path TTFA (requirement S4): čas zrod→Tier-1-emit
	// known-critical kopy. Rozšírenie kontraktu bez rename.
	MetricFastPathTTFASeconds,
	// SO obálka (requirement, AK-3b): potlačenia response_format
	// pre modely bez structured outputs — merateľné bez logov.
	MetricSOEnvelopeDisabledTotal,
	// report save failures (review finding S-M2): zlyhania perzistencie
	// reportu, label reason = SQLSTATE alebo "unknown" (bounded).
	MetricReportSaveFailuresTotal,
	// D13 statement grounding skip (review finding, AK-2): orezaný VIEW
	// bázy → grounding pokračuje nad plným uloženým raw; label reason je
	// bounded na StatementGroundingSkipBasisTruncated alebo
	// StatementGroundingSkipMissingBasis (review finding).
	MetricStatementGroundingSkippedTotal,
	// review finding (requirement I3): report-only quote-support flagy nad
	// všetkými reportmi (non-PROVEN aj PROVEN), label kind bounded na
	// kind slovník verifiera (quote_does_not_support).
	MetricCitationQuoteSupportFlagsTotal,
	// review finding (AK-4): kanonický absence text bez empty flagu —
	// obídenie kanonického write kanála (jsonbSafeEvidence) ako meraný
	// operátorský signál; bez labelov (§2.8).
	MetricAbsenceUnflaggedTotal,
	// review finding (AK-3): neklasifikovaný prázdnotový text z
	// neregistrovanej rodiny — label tool bounded registrovanými nástrojmi
	// (§2.8); priorita registrácie tvarov pre producentskú rodinu.
	MetricAbsenceUnclassifiedTotal,
	// review finding (AK-3): notifikačný outbox — terminálny
	// dead-letter po vyčerpaní stropu pokusov (bez labelov, §2.8).
	MetricNotifyDeadLetterTotal,
	// review finding (S5): repair cesta citation gate-u — turny
	// {outcome,reason} a zahodené claimy {reason}; oba labely bounded
	// (CitationRepairOutcome*/CitationRepairReason*), produkcia cmd
	// adaptér citationRepairMetric cez agentloop.CitationRepairRecorder.
	MetricCitationRepairTotal,
	MetricCitationClaimDroppedTotal,
	// review finding (E4, §E4.5 + §8 D4): meranie delegácie —
	// behy {type,outcome}, citované dôkazy a per-run miery krokov/tokenov,
	// z ktorých sa rozhoduje osud capu 20 (D4: priemer > 12 krokov alebo
	// +20 % tokenov/investigáciu → cap sa vracia na 12).
	MetricSubAgentCallsTotal,
	MetricSubAgentEvidenceCitedTotal,
	MetricSubAgentStepsUsed,
	MetricSubAgentTokens,
	// review finding (S6, owner addendum merateľnosť): pamäť investigácie
	// (fakty, plná podloženosť) + uložené/odobraté bajty dôkazov + bounded
	// rendery. Ratio evidence_full_retained_ratio je PromQL-derived (bez
	// inštrumentu, §2.8).
	MetricMemoryFactsTotal,
	MetricMemoryFactsWithFullEvidenceTotal,
	MetricEvidenceTruncatedRendersTotal,
	MetricEvidenceBytesTotal,
	MetricEvidenceDownsizedBytesTotal,
	// (IA audit): tool payload cap + chunk refill — orezané tool
	// výsledky {tool} a get_chunk requesty {outcome}; oba labely bounded
	// (tool registry / ToolChunkOutcome*).
	MetricToolResultTruncatedTotal,
	MetricToolResultChunkRequestsTotal,
}

// BusinessMetricNames — zoznam business metrík definovaných kontraktom.
// Kontrakový test cez ne iteruje (žiadne nové meno mimo §2.8 bez update).
// Vracia kópiu, aby volajúci nemohol prepísať kontrakt.
func BusinessMetricNames() []string { return append([]string(nil), businessMetricNames...) }

// FrameworkMetricNames — framework metriky, ktoré MUSIA byť bez prefixu.
func FrameworkMetricNames() []string {
	return []string{
		MetricHTTPServerRequestDuration,
		MetricDBClientOperationDuration,
		MetricGenAITokenUsageTotal,
	}
}

// NewGenAITokenUsageCounter — framework counter gen_ai_client_token_usage_total
// (requirement #53, D4, OpenTelemetry GenAI semconv). BEZ business prefixu (§2.8
// Rule 1: framework rodina, identita ide do labelov série) a BEZ BusinessMetricName
// validácie (nie je business metrika — nezaraďuje sa do BusinessMetricNames,
// cmd kontrakty ho overujú cez FrameworkMetricNames). Unit zámerne unset: všetky
// countre v NewMetrics sú bez unitu (len hist helper hardcoduje "s", metrics.go:
// 336), takže unit-less je repo-precedens (§2.8 nevyžaduje unit pre countre).
// Labely model (bounded modelconfig reťazcami) + token_type ∈ {input,output}
// (bounded) vkladá volajúci cmd adaptér; meter shared (idempotný inštrument).
func NewGenAITokenUsageCounter(meter metric.Meter) (metric.Int64Counter, error) {
	if meter == nil {
		return nil, errors.New("telemetry: nil meter pre gen_ai token usage counter")
	}
	return meter.Int64Counter(MetricGenAITokenUsageTotal,
		metric.WithDescription("Tokenová spotreba LLM volaní (input+output, T-706 #53, D4)"))
}

// Metrics — business inštrumenty podľa kontraktu §2.8. Vytvárajú sa raz pri
// štarte; volajúci záznamy robí priamo na inštrumentoch (žiadne voľné
// labely sa tu nevytvárajú).
type Metrics struct {
	// InvestigationDuration — per-attempt dĺžka (histogram, sekundy).
	InvestigationDuration metric.Float64Histogram
	// InvE2EDuration — end-to-end dĺžka vrátane retry (histogram, sekundy).
	InvE2EDuration metric.Float64Histogram
	// InvestigationsTotal / InvestigationsFailedTotal — Traffic/Errors pre
	// worker zložky (zlaté signály, §2.8 Golden signals).
	InvestigationsTotal       metric.Int64Counter
	InvestigationsFailedTotal metric.Int64Counter
	// VerifierVerdictsTotal — gnothective_verifier_verdicts_total{verdict}:
	// rozhodnutia kvóra verifiera (requirement #53, D1). verdict ∈ {approved
	// rejected, degraded} (bounded; pass-rate = approved/všetky v PromQL).
	VerifierVerdictsTotal metric.Int64Counter
	// VerifierFeedTruncatedTotal — gnothective_verifier_feed_truncated_total
	// {reason}: verifier feed orezaný excerpt budgetom (review finding
	// AK-4). reason ∈ {excerpts} (bounded; VerifierFeedTruncReasonExcerpts) —
	// vkladá cmd adaptér (verifierFeedTruncatedMetric) cez agentloop seam
	// VerifierFeedTruncatedRecorder.
	VerifierFeedTruncatedTotal metric.Int64Counter
	// ToolErrorsTotal — label tool = bounded zoznam z registry.
	ToolErrorsTotal metric.Int64Counter
	// ToolEmptyResultsTotal — gnothective_tool_empty_results_total{tool}:
	// prázdne úspešné výsledky nástrojov (review finding, AK-4). Label tool
	// je bounded zoznamom z tool registry (rovnaká kardinalita ako
	// ToolErrorsTotal) — vkladá cmd adaptér (toolEmptyMetric).
	ToolEmptyResultsTotal metric.Int64Counter
	// LLMEmptyOutputTotal — gnothective_llm_empty_output_total{model,role,class}:
	// prázdny LLM výstup klasifikovaný do bounded 3-triednej taxonómie (issue
	// review finding, AK-3/AK-5): class ∈ {E-stop, E-length, E-transport}. Labely
	// bounded (modelconfig reťazce + Role* + fixná class trojica), vkladá cmd
	// adaptér (llmEmptyOutputMetric) cez agentloop seam LLMEmptyOutputRecorder.
	LLMEmptyOutputTotal metric.Int64Counter
	// LLMFallbackTotal — gnothective_llm_fallback_total{from,to,reason}: LLM
	// fallback prepiny (review finding, F4c). Labely bounded (modelconfig
	// reťazce + fallbackReason() slovník); vkladá cmd adaptér
	// fallbackEventRecorder (rovnaké miesto ako fallback_used event).
	LLMFallbackTotal metric.Int64Counter
	// ProtocolParseFailedTotal — gnothective_protocol_parse_failed_total
	// {model,role,class}: LLM odpoveď neprešla validáciou protokolu (issue
	// #330, D3). class ∈ {free_text, malformed_json, truncated} (bounded
	// ProtocolParseClass*), model/role bounded modelconfig reťazcami; vkladá
	// cmd adaptér protocolParseMetric cez agentloop seam
	// ProtocolParseRecorder.
	ProtocolParseFailedTotal metric.Int64Counter
	// ProtocolXMLConvertedTotal — gnothective_protocol_xml_converted_total
	// {model,role}: model poslal XML obálku a odpoveď sa úspešne spracovala
	// (XML→envelope konverzia;, D3). Success counter — XML nie je
	// failure class; labely model/role bounded (modelconfig reťazce / Role*),
	// vkladá cmd adaptér protocolParseMetric cez ProtocolParseRecorder seam.
	ProtocolXMLConvertedTotal metric.Int64Counter
	// ProtocolDSMLConvertedTotal — gnothective_protocol_dsml_converted_total
	// {model,role}: model poslal DSML obálku (｜DSML｜ tool volania) a odpoveď sa
	// úspešne spracovala (DSML→envelope konverzia; AC2). Success
	// counter vedľa XML counteru; labely model/role bounded (modelconfig
	// reťazce / Role*), vkladá cmd adaptér protocolParseMetric cez
	// ProtocolParseRecorder seam.
	ProtocolDSMLConvertedTotal metric.Int64Counter
	// ProtocolAliasHitTotal — gnothective_protocol_alias_hit_total{alias}:
	// akcia pod alias menom resolvovaná pred validáciou (invoke|call|
	// call_tool|legacy tool → tool_call; AC3). Label alias je
	// bounded uzavretá štvorica (ProtocolAlias*), žiadny model/role rozmer;
	// vkladá cmd adaptér protocolParseMetric cez ProtocolParseRecorder seam.
	ProtocolAliasHitTotal metric.Int64Counter
	// ProtocolUnknownActionTotal — gnothective_protocol_unknown_action_total
	// {action}: model poslal neznámu akciu a beh prešiel didaktickým repair
	// turnom (požiadavka 2). Label action je bounded projekcia
	// (UnknownAction*, kanonické akcie + intent kľúče + "other"); vkladá cmd
	// adaptér protocolParseMetric cez ProtocolParseRecorder seam.
	ProtocolUnknownActionTotal metric.Int64Counter
	// ProtocolDidacticRepairSuccessTotal —
	// gnothective_protocol_didactic_repair_success_total: repair turn po
	// neznámej akcii vrátil platnú obálku (požiadavka 2). Success
	// counter bez labelov; vkladá cmd adaptér protocolParseMetric.
	ProtocolDidacticRepairSuccessTotal metric.Int64Counter
	// ClosureRepairRoundsTotal — gnothective_closure_repair_rounds_total:
	// odoslané didaktické repair kolo closing checklistu (AC5).
	// Objem signál bez labelov; vkladá cmd adaptér closureRepairMetric cez
	// agentloop ClosureRepairRecorder seam.
	ClosureRepairRoundsTotal metric.Int64Counter
	// HypothesesUndecidedAtFinalTotal —
	// gnothective_hypotheses_undecided_at_final_total: nerozhodnuté hypotézy
	// v prijatom reporte (disciplinárny dlh po repair kolách
	// AC5). Bez labelov; vkladá cmd adaptér closureRepairMetric.
	HypothesesUndecidedAtFinalTotal metric.Int64Counter
	// ClosureRepairSuccessTotal — gnothective_closure_repair_success_total:
	// repair kolo zabralo — prijatý report po korekcii nemá nerozhodnutých
	// rivalov (AC5). Success counter bez labelov; vkladá cmd
	// adaptér closureRepairMetric.
	ClosureRepairSuccessTotal metric.Int64Counter
	// IngestTruncatedLinesTotal — truncation rate (F-702).
	IngestTruncatedLinesTotal metric.Int64Counter
	// IngestDuplicatesTotal / IngestEventsTotal — gnothective_ingest_
	// {duplicates,events}_total{source} (requirement #53, D2, F-702 dedup rate)
	// zahodené duplicity + insertované nové eventy; source bounded.
	IngestDuplicatesTotal metric.Int64Counter
	IngestEventsTotal     metric.Int64Counter
	// FlowAckEventsTotal — gnothective_flow_ack_events_total{flow}: počítané
	// eventy utlmeného flowu (requirement). Label flow je bounded
	// (mená flowov dodáva Orbit, desiatky — §1.2).
	FlowAckEventsTotal metric.Int64Counter
	// Funnel počítadlá L1→L4 (requirement, decision record): priechodnosť
	// signálu funnelom bez nahliadnutia do logov. L1 počítadlá sú počty
	// routed eventov (nie findings) — jeden event = jedna vetva; L3 počítá
	// nové zlučovacie hrany (nie členov); L4 má label band ∈ {P1..P4}.
	FunnelL1RoutedTotal    metric.Int64Counter // full-triage vetva
	FunnelL1ConditionTotal metric.Int64Counter // L1StateTrack vetva
	FunnelL1BlacklistTotal metric.Int64Counter // L1Blacklist vetva
	FunnelL3MergedTotal    metric.Int64Counter // nové L3 merge hrany
	FunnelL4BandsTotal     metric.Int64Counter // label band=P1..P4
	// TriggerSuppressedTotal — gnothective_trigger_suppressed_total:
	// AntiRedundancy Suppress zamietnutia triggeru (F-208, #136 CR-136-2).
	// Bez labelov (kardinalita §2.8).
	TriggerSuppressedTotal metric.Int64Counter
	// SOEnvelopeDisabledTotal — gnothective_so_envelope_disabled_total:
	// potlačenia response_format obálky pre model bez structured outputs
	// (requirement, AK-3b). Bez labelov (kardinalita §2.8).
	SOEnvelopeDisabledTotal metric.Int64Counter
	// ReportSaveFailuresTotal — gnothective_report_save_failures_total{reason}:
	// zlyhania uloženia reportu (review finding S-M2, AK-2). Label reason je
	// bounded (SQLSTATE 5-znakový kód alebo "unknown") — vkladá cmd adaptér.
	ReportSaveFailuresTotal metric.Int64Counter
	// StatementGroundingSkippedTotal — gnothective_statement_grounding_skipped_
	// total{reason}: D13 statement grounding narazil na orezaný VIEW bázy a
	// pokračuje nad plným uloženým raw_resultom (review finding, AK-2) alebo
	// na cited evidence_id, ktorý store nepozná (review finding, rule 4).
	// Label reason je bounded (StatementGroundingSkipBasisTruncated /
	// StatementGroundingSkipMissingBasis) — vkladá cmd adaptér
	// (reportSinkAdapter.applyStatementGrounding).
	StatementGroundingSkippedTotal metric.Int64Counter
	// CitationQuoteSupportFlagsTotal — gnothective_citation_quote_support_
	// flags_total{kind}: report-only quote-support podozrenia (review finding, issue
	// #215, requirement I3). Label kind je bounded (quote_does_not_support) —
	// vkladá cmd adaptér (reportSinkAdapter.applyQuoteSupportFlags).
	CitationQuoteSupportFlagsTotal metric.Int64Counter
	// AbsenceUnflaggedTotal — gnothective_absence_unflagged_total: kanonický
	// absence text nájdený bez empty flagu (review finding, AK-4). Bez
	// labelov; inkrementuje cmd adaptér (absenceUnflaggedMetric cez
	// citation.AbsenceUnflaggedRecorder) a absence mapa eliminationAbsence.
	AbsenceUnflaggedTotal metric.Int64Counter
	// AbsenceUnclassifiedTotal — gnothective_absence_unclassified_total{tool}:
	// neklasifikovaný prázdnotový text z neregistrovanej rodiny (fail-closed
	// partial; review finding, AK-3). Label tool bounded registrovanými
	// nástrojmi; inkrementuje cmd adaptér v absence klasifikácii
	// (eliminationAbsence), NIE #234 unflagged counter.
	AbsenceUnclassifiedTotal metric.Int64Counter
	// NotifyDeadLetterTotal — gnothective_notification_dead_letter_total:
	// riadky outboxu, ktoré po vyčerpaní stropu pokusov prešli do terminálneho
	// dead-letteru (review finding, AK-3). Bez labelov; inkrementuje cmd
	// adaptér (outboxSinkAdapter.MarkDeadLetter) raz za prechod.
	NotifyDeadLetterTotal metric.Int64Counter
	// CitationRepairTotal — gnothective_citation_repair_total{outcome,reason}:
	// repair turny citation gate-u, jeden záznam per TURN (review finding
	// S5). Oba labely sú bounded (CitationRepairOutcome* / CitationRepairReason*
	// — vkladá cmd adaptér citationRepairMetric cez agentloop.
	// CitationRepairRecorder seam; žiadny model free-text).
	CitationRepairTotal metric.Int64Counter
	// CitationClaimDroppedTotal — gnothective_citation_claim_dropped_total
	// {reason}: claimy zahodené repair turnom, jeden záznam per aplikovaný drop
	// (review finding, S5). Label reason bounded (CitationRepairReason*)
	// Claim.DropReason free-text ostáva len v audit timeline.
	CitationClaimDroppedTotal metric.Int64Counter
	// SubAgentCallsTotal — gnothective_subagent_calls_total{type,outcome}:
	// jeden záznam per sub-agentný beh (review finding, §E4.5).
	// Oba labely bounded (SubAgentCallType* / SubAgentCallOutcome*) — vkladá
	// cmd adaptér subAgentRunMetric cez agentloop.SubAgentRunRecorder seam.
	SubAgentCallsTotal metric.Int64Counter
	// SubAgentEvidenceCitedTotal — gnothective_subagent_evidence_cited_total:
	// počet evidence_ids vrátených sub-agentom leadovi (bez labelov, §2.8).
	SubAgentEvidenceCitedTotal metric.Int64Counter
	// SubAgentStepsUsed — gnothective_subagent_steps_used: per-beh kroky
	// (Int64Histogram, unit "1"; D4 merací záväzok — priemer > 12 = návrat
	// capu na 12).
	SubAgentStepsUsed metric.Int64Histogram
	// SubAgentTokens — gnothective_subagent_tokens: per-beh tokeny sub-agenta
	// (Int64Histogram, unit "1"; D4 merací záväzok — +20 % tokenov/inv = návrat
	// capu na 12).
	SubAgentTokens metric.Int64Histogram
	// MemoryFactsTotal — gnothective_memory_facts_total: fakty uložené
	// memory_write počas behu (review finding, S6). Bez labelov; inkrementuje
	// cmd adaptér investigationMemoryAdapter.SaveFact (po úspešnom Create).
	MemoryFactsTotal metric.Int64Counter
	// MemoryFactsWithFullEvidenceTotal — gnothective_memory_facts_with_full_
	// evidence_total: fakty, ktorých VŠETKY evidence_ids boli pri uložení plne
	// podložené (P3 complete || full_loaded_at). Bez labelov; čitateľ AK-3
	// podielu (menovateľ MemoryFactsTotal).
	MemoryFactsWithFullEvidenceTotal metric.Int64Counter
	// EvidenceTruncatedRendersTotal — gnothective_evidence_truncated_renders_
	// total{surface}: bounded render dôkazu do model kontextu (review finding, issue
	// #254 S6). surface ∈ {lead,subagent,refetch} (bounded, §2.8); vkladá cmd
	// adaptér evidenceRenderTruncatedMetric cez agentloop.
	// EvidenceRenderTruncatedRecorder seam.
	EvidenceTruncatedRendersTotal metric.Int64Counter
	// EvidenceBytesTotal — gnothective_evidence_bytes_total: kumulatívne bajty
	// uloženej formy dôkazu pri record (review finding, S6). Bez labelov
	// inkrementuje cmd adaptér evidenceRecorderAdapter.Record.
	EvidenceBytesTotal metric.Int64Counter
	// EvidenceDownsizedBytesTotal — gnothective_evidence_downsized_bytes_total:
	// kumulatívne bajty odobraté selektívnym downsizingom (review finding
	// S5/S6). Bez labelov; inkrementuje cmd close hook a retention-run backstop
	// presne o store-om vrátené bytesRemoved.
	EvidenceDownsizedBytesTotal metric.Int64Counter
	// ToolResultTruncatedTotal — gnothective_tool_result_truncated_total{tool}:
	// tool výsledok nad GNOT_TOOL_RESULT_MAX_BYTES (prefix + explicitný
	// marker). Label tool bounded registry množinou; vkladá cmd
	// adaptér toolResultAuditMetric cez agentloop.ToolResultAuditRecorder seam.
	ToolResultTruncatedTotal metric.Int64Counter
	// ToolResultChunkRequestsTotal — gnothective_tool_result_chunk_requests_
	// total{outcome}: get_chunk refill requesty. outcome bounded
	// {served,complete,error} (ToolChunkOutcome*); refill rate = tento counter
	// / ToolResultTruncatedTotal (PromQL).
	ToolResultChunkRequestsTotal metric.Int64Counter
	// NotifyRouteTotal — routing rozhodnutia rules engine (requirement).
	// Label result bounded (Result* enum notify). Inkrementuje cmd adaptér
	// (notifyMetrics.Route) nad týmto zdieľaným inštrumentom.
	NotifyRouteTotal metric.Int64Counter
	// NotifyRecipients — počet príjemcov jedného odoslaného rozhodnutia
	// (histogram, unit "1"; authority union E5, requirement). Unit "1" preto, že
	// počet príjemcov nie sú sekundy (hist helper hardcoduje "s").
	NotifyRecipients metric.Float64Histogram
	// NotifyTierTotal — rozhodnutia tier enginu (requirement, §2.8).
	// Labely tier+result sú bounded (6+3 hodnôt, tier.go).
	NotifyTierTotal metric.Int64Counter
	// NotifyDigestEntries — počet záznamov denného digestu (histogram,
	// unit "1"). Registruje sa mimo `hist` helpera — ten hardcoduje "s".
	NotifyDigestEntries metric.Float64Histogram
	// NotifyLinksTotal — priame odkazy do GUI emitované v notifikačnom
	// obsahu (#359). Label kind bounded (LinkKind* v notify/links.go:
	// problem|investigation|review_queue|evidence).
	NotifyLinksTotal metric.Int64Counter
	// RetentionDeletedTotal — DS-02 retention: zmazané riadky (requirement).
	// Label kind ∈ {evidence,event} (bounded — dva druhy entít, nie per-inv).
	RetentionDeletedTotal metric.Int64Counter
	// RetentionErrorsTotal — chyby retention behu; label kind ∈ {enumerate,
	// materialize, delete_evidence, delete_event} (bounded — 4 fázy DS-02
	// poradia).
	RetentionErrorsTotal metric.Int64Counter
	// RetentionDurationSeconds — dĺžka jedného behu (histogram, unit "s").
	RetentionDurationSeconds metric.Float64Histogram
	// FastPathTTFASeconds — gnothective_fastpath_ttfa_seconds (histogram,
	// unit "s"): čas od zrodu known-critical kopy (fast-path match pri vzniku,
	// requirement S4) po jej Tier-1 emit. Emituje cmd adaptér (fastpath.go
	// emit-at-birth); §2.8 idempotencia — shared inštrument z NewMetrics.
	FastPathTTFASeconds metric.Float64Histogram
	// GenAITokenUsageTotal — framework counter gen_ai_client_token_usage_total
	// (requirement #53, D4, GenAI semconv): tokenová spotreba LLM volaní, labely
	// model + token_type ∈ {input,output}. FRAMEWORK metrika (BEZ prefixu,
	// mimo BusinessMetricNames — §2.8 Rule 1); unit unset (rovnaký precedens
	// ako všetky countre v NewMetrics — countre unit nemajú).
	GenAITokenUsageTotal metric.Int64Counter
}

// NewMetrics — vytvorí inštrumenty s kontraktovými menami/unitom.
// Histogramy (nie Summary) — Summary je v §2.8 explicitne zakázaný.
func NewMetrics(meter metric.Meter) (*Metrics, error) {
	if meter == nil {
		return nil, errors.New("telemetry: nil meter")
	}
	hist := func(name, desc string) (metric.Float64Histogram, error) {
		return meter.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription(desc))
	}

	var err error
	var m Metrics
	if m.InvestigationDuration, err = hist(MetricInvestigationDuration,
		"Dĺžka jednej atómovej investigácie (bez retry/stall), Q-108 SLO"); err != nil {
		return nil, fmt.Errorf(errFmtHistogram, MetricInvestigationDuration, err)
	}
	if m.InvE2EDuration, err = hist(MetricInvE2EDuration,
		"End-to-end dĺžka investigácie vrátane retry (label attempt/final, F-302)"); err != nil {
		return nil, fmt.Errorf(errFmtHistogram, MetricInvE2EDuration, err)
	}
	// core počítadlá zlatých signálov (investigations/failed/tool_errors/
	// ingest_truncated/flow_ack): vyčlenené do newCoreCounters (funlen,
	// vzor newVerifierIngestCounters).
	if err := newCoreCounters(meter, &m); err != nil {
		return nil, err
	}
	if err := newVerifierIngestCounters(meter, &m); err != nil {
		return nil, err
	}
	// review finding (E4): per-run sub-agent histrogramy (D4) — vyčlenené
	// aby NewMetrics držal funlen limit (vzor newVerifierIngestCounters).
	if err := newSubAgentInstruments(meter, &m); err != nil {
		return nil, err
	}
	if err := newFunnelCounters(meter, &m); err != nil {
		return nil, err
	}
	if err := newNotifyInstruments(meter, &m); err != nil {
		return nil, err
	}
	if err := newRetentionInstruments(meter, &m); err != nil {
		return nil, err
	}
	// fast-path TTFA (requirement S4, AC1): čas zrod known-critical kopy
	// (fast-path match pri vzniku) → jej Tier-1 emit. unit "s" (hist helper
	// hardcoduje "s", teda použiteľný); emituje cmd adaptér (fastpath.go
	// emit-at-birth), tu len inštrument. Žiadne per-kopa labely (§2.8).
	if m.FastPathTTFASeconds, err = hist(MetricFastPathTTFASeconds,
		"Čas zrod known-critical kopy → jej Tier-1 emit (fast-path TTFA, T-207 S4)"); err != nil {
		return nil, fmt.Errorf(errFmtHistogram, MetricFastPathTTFASeconds, err)
	}
	// gen_ai token usage (requirement #53, D4): framework counter z toho istého metra
	// (shared inštrument, §2.8 idempotencia). Nezaraďuje sa medzi business mená.
	if m.GenAITokenUsageTotal, err = NewGenAITokenUsageCounter(meter); err != nil {
		return nil, fmt.Errorf(errFmtCounter, MetricGenAITokenUsageTotal, err)
	}
	return &m, nil
}

// coreCounterSpec — jeden záznam tabuľkovej registrácie core počítadiel: meno,
// popis a cieľové pole v Metrics. Pomenovaný typ drží obe skupiny
// (coreSignalCounters / corePipelineCounters) pod funlen limitom bez zmeny
// kontraktu mien/unit (§2.8).
type coreCounterSpec struct {
	name, desc string
	dst        *metric.Int64Counter
}

// newCoreCounters — základné počítadlá zlatých signálov (investigations_total =
// Traffic, investigations_failed_total + tool_errors_total = Errors, plus
// ingest_truncated_lines_total / flow_ack_events_total). Vyčlenené z NewMetrics,
// aby držalo funlen limit. Table-driven registrácia (tvarovo ODCHODNÁ od
// newFunnelCounters/newVerifierIngestCounters, ktoré ostávajú sekvenčné if-bloky
// — rozdiel láme dupl-detektor): mená ani unit sa nemenia (kontrakt §2.8),
// label tool/flow vkladá volajúci — bounded množstvom (tool registry /
// GNOT_INGEST_SOURCES), žiadne cluster ID. Samotná tabuľka je v dvoch
// skupinových helperoch (skupina A pred B) — poradie registrácie nezmenené.
func newCoreCounters(meter metric.Meter, m *Metrics) error {
	specs := coreSignalCounters(m)
	specs = append(specs, corePipelineCounters(m)...)
	// review finding (E4): sub-agent behy majú vlastný skupinový helper
	// (funlen preempt pitfall note — existujúce skupiny sa NEpredlžujú).
	specs = append(specs, coreSubagentCounters(m)...)
	// review finding (S6): pamäť investigácie + retencia dôkazov majú
	// vlastný skupinový helper (funlen preempt pitfall note — existujúce
	// skupiny sa NEpredlžujú).
	specs = append(specs, coreMemoryCounters(m)...)
	// (IA audit): tool payload cap + chunk refill majú vlastný
	// skupinový helper (rovnaký funlen preempt).
	specs = append(specs, coreToolPayloadCounters(m)...)
	// (D3): protokol parse failed + XML konverzia majú vlastný
	// skupinový helper (rovnaký funlen preempt pitfall note).
	specs = append(specs, coreProtocolCounters(m)...)
	for _, s := range specs {
		c, err := meter.Int64Counter(s.name, metric.WithDescription(s.desc))
		if err != nil {
			return fmt.Errorf(errFmtCounter, s.name, err)
		}
		*s.dst = c
	}
	return nil
}

// coreSignalCounters — skupina A tabuľky newCoreCounters: zlaté signály
// (Traffic/Errors) + nástrojové a LLM počítadlá. Registruje sa pred skupinou B
// (pôvodné poradie); label tool vkladá volajúci — bounded množstvom (tool
// registry), žiadne cluster ID.
func coreSignalCounters(m *Metrics) []coreCounterSpec {
	return []coreCounterSpec{
		{MetricInvestigationsTotal, "Počet spustených investigácií (Traffic golden signal workerov)", &m.InvestigationsTotal},
		{MetricInvestigationsFailedTotal, "Počet zlyhaných investigácií (Errors golden signal workerov)", &m.InvestigationsFailedTotal},
		{MetricToolErrorsTotal, "Chyby nástrojov; label tool je bounded zoznam z tool registry", &m.ToolErrorsTotal},
		// review finding (AK-4): prázdne úspešné výsledky nástrojov — label
		// tool je bounded z tool registry (rovnaká kardinalita ako tool_errors):
		{MetricToolEmptyResultsTotal,
			"Prázdne úspešné výsledky nástrojov; label tool je bounded zoznam z tool registry (issue #217/ER-37, AK-4)",
			&m.ToolEmptyResultsTotal},
		// review finding (AK-3/AK-5): prázdny LLM výstup (3-triedna taxonómia)
		// — labely model+role+class bounded (modelconfig reťazce / Role* / fixná
		// trojica E-stop|E-length|E-transport), vkladá cmd adaptér:
		{MetricLLMEmptyOutputTotal,
			"Prázdny LLM výstup klasifikovaný ako E-stop/E-length/E-transport; labely model + role + class (issue #219/ER-39, AK-3/AK-5)",
			&m.LLMEmptyOutputTotal},
		// review finding (F4c): fallback prepiny — labely from/to/reason
		// bounded (modelconfig reťazce / fallbackReason slovník), vkladá
		// cmd adaptér fallbackEventRecorder:
		{MetricLLMFallbackTotal,
			"LLM fallback prepiny; labely from/to (model) + reason (bounded slovník fallbackReason) — issue #219/ER-39, F4c",
			&m.LLMFallbackTotal},
	}
}

// corePipelineCounters — skupina B tabuľky newCoreCounters: ingest / flow /
// trigger / notify / report / citation repair počítadlá. Registruje sa po
// skupine A (pôvodné poradie); labely vkladá volajúci z bounded slovníkov,
// mená ani unit sa nemenia (§2.8).
func corePipelineCounters(m *Metrics) []coreCounterSpec {
	return []coreCounterSpec{
		{MetricIngestTruncatedLinesTotal, "Krátene riadky ingestu (truncation rate, F-702)", &m.IngestTruncatedLinesTotal},
		{MetricFlowAckEventsTotal, "Eventy utlmeného flowu (počítané a uložené napriek mute; T-203, docs/03:258)", &m.FlowAckEventsTotal},
		// CR-136-2: Suppress vetva triggeru (F-208) — tabuľkový vklad
		// (nie separátne if) — table-driven registrácia drží funlen + nekopíruje
		// dupl boilerplate (vzor newCoreCounters; §2.8; F-208)
		{MetricTriggerSuppressedTotal,
			"AntiRedundancy Suppress zamietnutia triggeru (recidíva <12 h bez eskalácie; F-208, issue #136 CR-136-2)",
			&m.TriggerSuppressedTotal},
		// requirement (AK-3b): SO obálka potlačená (model bez structured
		// outputs → request bez response_format) — table-driven vklad (rovnaká
		// úvaha ako TriggerSuppress vyššie), bez labelov (§2.8):
		{MetricSOEnvelopeDisabledTotal,
			"Potlačenie response_format obálky pre model bez structured outputs (T-929, issue #175, AK-3b)",
			&m.SOEnvelopeDisabledTotal},
		// review finding S-M2 (AK-2): zlyhania perzistencie reportu — label
		// reason (SQLSTATE kód alebo "unknown") vkladá cmd adaptér, bounded
		// vocabular (§2.8 kardinalita; žiadny raw error text):
		{MetricReportSaveFailuresTotal,
			"Zlyhania uloženia reportu; label reason = SQLSTATE kód alebo \"unknown\" (issue #199/ER-24, S-M2)",
			&m.ReportSaveFailuresTotal},
		// review finding (AK-2): D13 statement grounding skip nad orezaným
		// VIEW bázou — label reason bounded na StatementGroundingSkipBasisTruncated
		// alebo StatementGroundingSkipMissingBasis (review finding), vkladá
		// cmd adaptér:
		{MetricStatementGroundingSkippedTotal,
			"D13 statement grounding skip — orezaný VIEW bázy (plné raw sa dotiahlo) alebo neznámy cited evidence_id; label reason=basis_truncated|missing_basis (ER-36, issue #216, AK-2; ER-44, issue #228)",
			&m.StatementGroundingSkippedTotal},
		// review finding (requirement I3): report-only quote-support flagy —
		// label kind bounded na kind slovník verifiera
		// (quote_does_not_support), vkladá cmd adaptér
		// (reportSinkAdapter.applyQuoteSupportFlags); flag nemení
		// verdict/status, counter meria len výskyt podozrenia:
		{MetricCitationQuoteSupportFlagsTotal,
			"Report-only quote-support podozrenia (citát nepodopiera claim); label kind=quote_does_not_support (ER-35, issue #215, T-957)",
			&m.CitationQuoteSupportFlagsTotal},
		// review finding (AK-4): kanonický absence text bez empty flagu
		// (obídený write choke point) — bez labelov (§2.8), inkrementuje cmd
		// adaptér + absence mapa eliminationAbsence:
		{MetricAbsenceUnflaggedTotal,
			"Kanonický absence text nájdený bez príznaku empty=true (obídenie kanonického write choke pointu); bez labelov (ER-50, issue #234, AK-4)",
			&m.AbsenceUnflaggedTotal},
		// review finding (AK-3): neklasifikovaný prázdnotový text
		// z neregistrovanej rodiny — label tool bounded registrovanými
		// nástrojmi (§2.8), inkrementuje cmd adaptér eliminationAbsence:
		{MetricAbsenceUnclassifiedTotal,
			"Neklasifikovaný prázdnotový text z neregistrovanej rodiny (fail-closed partial); label tool bounded registrovanými nástrojmi (ER-60, issue #244, AK-3)",
			&m.AbsenceUnclassifiedTotal},
		// review finding (AK-3): notifikačný outbox — riadky po vyčerpaní
		// stropu pokusov v terminálnom dead-letteri. Bez labelov (§2.8);
		// inkrementuje cmd adaptér outboxSinkAdapter.MarkDeadLetter raz za
		// úspešný prechod:
		{MetricNotifyDeadLetterTotal,
			"Riadky notification_outbox v terminálnom dead-letteri po vyčerpaní stropu pokusov (ER-40, issue #220, AK-3)",
			&m.NotifyDeadLetterTotal},
		// review finding (S5): repair turny citation gate-u — labely
		// outcome {applied,rejected,failed,skipped} + reason (failure class,
		// oba bounded), vkladá cmd adaptér citationRepairMetric:
		{MetricCitationRepairTotal,
			"Repair turny citation gate-u; labely outcome ∈ {applied,rejected,failed,skipped} + reason (bounded failure class) — ER-62, issue #246, S5",
			&m.CitationRepairTotal},
		// review finding (S5): claimy zahodené repair turnom (jeden záznam
		// per aplikovaný drop; label reason bounded, DropReason free-text len
		// v audite):
		{MetricCitationClaimDroppedTotal,
			"Claimy zahodené repair turnom citation gate-u; label reason = bounded failure class (DropReason free-text ostáva v audite) — ER-62, issue #246, S5",
			&m.CitationClaimDroppedTotal},
	}
}

// coreSubagentCounters — skupina D tabuľky newCoreCounters (review finding
// E4, §E4.5): meranie delegácie na sub-agentov. Samostatný helper drží
// funlen existujúcich skupín bez zmeny (pitfall note); registruje sa po
// skupinách A, B a C, mená/unit sa nemenia (§2.8). Per-run histrogramy
// (steps_used/tokens) NIE sú tu — coreCounterSpec nesie len Int64Counter, takže
// ich registruje newSubAgentInstruments (rovnaké rozdelenie ako
// newVerifierIngestCounters vs newCoreCounters).
func coreSubagentCounters(m *Metrics) []coreCounterSpec {
	return []coreCounterSpec{
		// review finding (§E4.5): behy sub-agentov — labely type
		// {search,analyze,verify} + outcome {ok,rejected,error,step_cap}, oba
		// bounded (SubAgentCallType*/SubAgentCallOutcome*), vkladá cmd adaptér
		// subAgentRunMetric cez agentloop.SubAgentRunRecorder:
		{MetricSubAgentCallsTotal,
			"Sub-agentné behy; label type ∈ {search,analyze,verify} + outcome ∈ {ok,rejected,error,step_cap} (ER-65, issue #249, ana/26 §E4.5)",
			&m.SubAgentCallsTotal},
		// review finding (§E4.5): citované dôkazy z delegácie — bez labelov (§2.8)
		{MetricSubAgentEvidenceCitedTotal,
			"Evidence_ids vrátené sub-agentom leadovi k citovaniu; bez labelov (ER-65, issue #249, ana/26 §E4.5)",
			&m.SubAgentEvidenceCitedTotal},
	}
}

// coreMemoryCounters — skupina E tabuľky newCoreCounters (review finding
// S6, owner addendum merateľnosť): pamäť investigácie (fakty, plná podloženosť)
// + veľkosť uložených dôkazov a odobraté bajty pri downsizingu + bounded
// rendery dôkazov do model kontextu. Samostatný helper drží funlen existujúcich
// skupín bez zmeny (pitfall note); registruje sa po skupinách A–D, mená ani
// unit sa nemenia (§2.8). Labely: len bounded surface pri truncated_renders,
// žiadne investigation/evidence ID.
func coreMemoryCounters(m *Metrics) []coreCounterSpec {
	return []coreCounterSpec{
		// review finding (S6): fakty uložené memory_write — menovateľ AK-3
		// bez labelov (§2.8), inkrementuje cmd adaptér
		// investigationMemoryAdapter.SaveFact:
		{MetricMemoryFactsTotal,
			"Fakty uložené nástrojom memory_write počas behu (investigation_memory); bez labelov (ER-69b, issue #254 S6)",
			&m.MemoryFactsTotal},
		// review finding: fakty, ktorých VŠETKY evidence_ids boli pri uložení plne
		// podložené (P3 complete || full_loaded_at) — čitateľ AK-3:
		{MetricMemoryFactsWithFullEvidenceTotal,
			"Fakty s plne podloženými VŠETKÝMI evidence_ids pri uložení (P3 complete || full_loaded_at); čitateľ AK-3 podielu (ER-69b, issue #254 S6)",
			&m.MemoryFactsWithFullEvidenceTotal},
		// review finding: bounded render dôkazu do model kontextu — label surface je
		// bounded trojica {lead,subagent,refetch} (EvidenceRenderSurface*):
		{MetricEvidenceTruncatedRendersTotal,
			"Orezané rendery dôkazu do model kontextu; label surface ∈ {lead,subagent,refetch} (bounded; ER-69b, issue #254 S6)",
			&m.EvidenceTruncatedRendersTotal},
		// review finding (owner addendum): kumulatívne bajty uloženej formy dôkazu pri
		// record — menovateľ retained-ratio výrazu; bez labelov (§2.8):
		{MetricEvidenceBytesTotal,
			"Kumulatívne bajty uloženej formy dôkazu pri record (po DS-08 stropovej obálke a jsonb normalizácii); bez labelov (ER-69b, issue #254 S6)",
			&m.EvidenceBytesTotal},
		// review finding: bajty odobraté selektívnym downsizingom — čitateľ retained
		// ratio výrazu (1 - downsized/bytes); bez labelov (§2.8):
		{MetricEvidenceDownsizedBytesTotal,
			"Kumulatívne bajty odobraté selektívnym downsizingom plných payloadov (close hook + retention-run backstop); bez labelov (ER-69b, issue #254 S6)",
			&m.EvidenceDownsizedBytesTotal},
	}
}

// coreToolPayloadCounters — skupina F tabuľky newCoreCounters (IA
// audit 2026-11-26): tool payload cap a chunkovaný refill. Samostatný helper
// drží funlen existujúcich skupín bez zmeny (pitfall note). Labely: tool
// (bounded registry množinou) a outcome (bounded ToolChunkOutcome*), žiadne
// investigation/evidence ID (§2.8).
func coreToolPayloadCounters(m *Metrics) []coreCounterSpec {
	return []coreCounterSpec{
		{MetricToolResultTruncatedTotal,
			"Tool výsledky nad GNOT_TOOL_RESULT_MAX_BYTES (prefix + explicitný truncated marker); label tool je bounded z tool registry (issue #329)",
			&m.ToolResultTruncatedTotal},
		{MetricToolResultChunkRequestsTotal,
			"get_chunk refill requesty; label outcome ∈ {served,complete,error} (bounded; issue #329)",
			&m.ToolResultChunkRequestsTotal},
	}
}

// coreProtocolCounters — (D3): protokol parse failed + XML
// konverzia. Samostatný skupinový helper drží funlen existujúcich skupín bez
// zmeny (pitfall note). Labely: model + role (bounded modelconfig
// reťazce / Role*) a class (bounded ProtocolParseClass* trojica); XML
// konverzia nemá class — je to success counter, nie failure trieda.
func coreProtocolCounters(m *Metrics) []coreCounterSpec {
	return []coreCounterSpec{
		{MetricProtocolParseFailedTotal,
			"LLM odpoveď neprešla validáciou protokolu; labely model + role + class ∈ {free_text,malformed_json,truncated} (bounded; issue #330, D3)",
			&m.ProtocolParseFailedTotal},
		{MetricProtocolXMLConvertedTotal,
			"XML obálka modelu úspešne spracovaná (XML→envelope konverzia; success, nie failure); labely model + role (bounded; issue #330, D3)",
			&m.ProtocolXMLConvertedTotal},
		{MetricProtocolDSMLConvertedTotal,
			"DSML obálka modelu úspešne spracovaná (DSML→envelope konverzia; success, nie failure); labely model + role (bounded; issue #332, AC2)",
			&m.ProtocolDSMLConvertedTotal},
		{MetricProtocolAliasHitTotal,
			"akcia pod alias menom resolvovaná pred validáciou (alias→tool_call); label alias ∈ {invoke,call,call_tool,tool} (bounded uzavretá štvorica; issue #333, AC3)",
			&m.ProtocolAliasHitTotal},
		{MetricProtocolUnknownActionTotal,
			"neznáma akcia modelu (napr. memory_write) s didaktickým repair turnom; label action bounded kanonické akcie + {memory_write,remember,note} + other (issue #333, požiadavka 2)",
			&m.ProtocolUnknownActionTotal},
		{MetricProtocolDidacticRepairSuccessTotal,
			"repair turn po neznámej akcii vrátil platnú obálku (didaktický hint zabral; success, bez labelov; issue #333, požiadavka 2)",
			&m.ProtocolDidacticRepairSuccessTotal},
		// (AC5): closure repair slučka — rovnaký tabuľkový helper
		// (3 položky držia funlen existujúcich skupín bez zmeny).
		{MetricClosureRepairRoundsTotal,
			"odoslané didaktické repair kolo closing checklistu (nerozhodnuté hypotézy pred final_report; bez labelov; issue #334, AC5)",
			&m.ClosureRepairRoundsTotal},
		{MetricHypothesesUndecidedAtFinalTotal,
			"nerozhodnuté hypotézy v prijatom reporte (disciplinárny dlh po repair kolách; bez labelov; issue #334, AC5)",
			&m.HypothesesUndecidedAtFinalTotal},
		{MetricClosureRepairSuccessTotal,
			"prijatý report po repair korekcii nemá nerozhodnutých rivalov (success, bez labelov; issue #334, AC5)",
			&m.ClosureRepairSuccessTotal},
	}
}

// newSubAgentInstruments — per-run miery sub-agentného behu (review finding
// §8 D4 merací záväzok): gnothective_subagent_steps_used a
// gnothective_subagent_tokens. Obe sú Int64Histogram s unit "1" (počet krokov
// ani tokenov nie sú sekundy, preto sa NEPOUŽÍVA `hist` helper z NewMetrics,
// ktorý hardcoduje unit "s" — rovnaká úvaha ako newNotifyInstruments).
// Vyčlenené z NewMetrics, aby držalo funlen limit; registrované raz pri štarte.
func newSubAgentInstruments(meter metric.Meter, m *Metrics) error {
	var err error
	if m.SubAgentStepsUsed, err = meter.Int64Histogram(MetricSubAgentStepsUsed,
		metric.WithUnit("1"),
		metric.WithDescription("Kroky spotrebované jedným sub-agentným behom (D4 merací záväzok capu 20; ER-65, issue #249, ana/26 §E4.5)")); err != nil {
		return fmt.Errorf(errFmtHistogram, MetricSubAgentStepsUsed, err)
	}
	if m.SubAgentTokens, err = meter.Int64Histogram(MetricSubAgentTokens,
		metric.WithUnit("1"),
		metric.WithDescription("Tokeny spotrebované jedným sub-agentným behom (D4 merací záväzok, nákladové riziko R-46; ER-65, issue #249, ana/26 §E4.5)")); err != nil {
		return fmt.Errorf(errFmtHistogram, MetricSubAgentTokens, err)
	}
	return nil
}

// newVerifierIngestCounters — tri inštrumenty requirement (#53, F-702): rozhodnutia
// kvóra verifiera (D1) + deduplikácia ingestu (duplicity + insertované eventy,
// D2). Vyčlenené z NewMetrics, aby držalo funlen limit (vzor newFunnelCounters);
// mená ani unit sa nemenia (kontrakt §2.8), labely verdict/source vkladá
// volajúci (core seam / cmd adaptér) — bounded množstvom konštánt (verdict ∈
// {approved,rejected,degraded} z quorum.go; source ∈ GNOT_INGEST_SOURCES),
// žiadne cluster ID.
func newVerifierIngestCounters(meter metric.Meter, m *Metrics) error {
	cnt := func(name, desc string) (metric.Int64Counter, error) {
		return meter.Int64Counter(name, metric.WithDescription(desc))
	}
	var err error
	if m.VerifierVerdictsTotal, err = cnt(MetricVerifierVerdictsTotal,
		"Rozhodnutia kvóra verifiera; label verdict ∈ {approved,rejected,degraded} (T-706 #53, D1)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricVerifierVerdictsTotal, err)
	}
	if m.VerifierFeedTruncatedTotal, err = cnt(MetricVerifierFeedTruncatedTotal,
		"Verifier feed orezaný excerpt budgetom; label reason=excerpts (ER-51, issue #235, AK-4)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricVerifierFeedTruncatedTotal, err)
	}
	if m.IngestDuplicatesTotal, err = cnt(MetricIngestDuplicatesTotal,
		"Duplicitné (už existujúce) eventy ingestu zahodené deduplikáciou; label source (T-706 #53, D2, F-702)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricIngestDuplicatesTotal, err)
	}
	if m.IngestEventsTotal, err = cnt(MetricIngestEventsTotal,
		"Insertované (nové) eventy ingestu; label source (priamy menovateľ k duplicite, T-706 #53, D2, F-702)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricIngestEventsTotal, err)
	}
	return nil
}

// newNotifyInstruments — päť inštrumentov notifikácií (requirement routing +
// requirement tier engine, decision record D8/rev. 1 D11 + odkazy do GUI,
// #359). Vyčlenené z NewMetrics, aby
// držalo funlen limit (vzor newFunnelCounters); mená ani unit sa nemenia
// (kontrakt §2.8), labely vkladá volajúci (cmd adaptér). Toto je JEDINÝ
// registračný bod notify metrík (review finding F3) — cmd adaptér
// (newNotifyMetrics) inštrumenty len konzumuje, druhá registrácia tých istých
// mien by bola duplicitná instrumentácia.
func newNotifyInstruments(meter metric.Meter, m *Metrics) error {
	var err error
	if m.NotifyRouteTotal, err = meter.Int64Counter(MetricNotifyRouteTotal,
		metric.WithDescription("Routing rozhodnutia notifikačného rules engine (T-501)")); err != nil {
		return fmt.Errorf(errFmtCounter, MetricNotifyRouteTotal, err)
	}
	// unit "1": počet príjemcov nie sú sekundy — preto sa tu NEPOUŽÍVA
	// `hist` helper z NewMetrics (hardcoduje unit "s").
	if m.NotifyRecipients, err = meter.Float64Histogram(MetricNotifyRecipients,
		metric.WithUnit("1"),
		metric.WithDescription("Počet príjemcov jedného odoslaného rozhodnutia (authority union E5, T-501)")); err != nil {
		return fmt.Errorf(errFmtHistogram, MetricNotifyRecipients, err)
	}
	if m.NotifyTierTotal, err = meter.Int64Counter(MetricNotifyTierTotal,
		metric.WithDescription("Rozhodnutia tier enginu; labely tier+result sú bounded (T-502, ADR-2026-0002 D8)")); err != nil {
		return fmt.Errorf(errFmtCounter, MetricNotifyTierTotal, err)
	}
	// unit "1": počet záznamov digestu nie sú sekundy — preto sa tu NEPOUŽÍVA
	// `hist` helper z NewMetrics (hardcoduje unit "s").
	if m.NotifyDigestEntries, err = meter.Float64Histogram(MetricNotifyDigestEntries,
		metric.WithUnit("1"),
		metric.WithDescription("Počet záznamov jedného denného digestu (T-502, docs/02:353)")); err != nil {
		return fmt.Errorf(errFmtHistogram, MetricNotifyDigestEntries, err)
	}
	if m.NotifyLinksTotal, err = meter.Int64Counter(MetricNotifyLinksTotal,
		metric.WithDescription("Priame odkazy do GUI emitované v notifikačnom obsahu; label kind bounded (#359)")); err != nil {
		return fmt.Errorf(errFmtCounter, MetricNotifyLinksTotal, err)
	}
	return nil
}

// newRetentionInstruments — tri inštrumenty retention cleanupu (requirement
// §2.8). Vyčlenené z NewMetrics, aby držalo funlen limit (vzor
// newNotifyInstruments); mená ani unit sa nemenia (kontrakt §2.8), labely kind
// vkladá volajúci (cmd adaptér) — bounded množstvom fáz DS-02 poradia, žiadne
// cluster ID.
func newRetentionInstruments(meter metric.Meter, m *Metrics) error {
	var err error
	if m.RetentionDeletedTotal, err = meter.Int64Counter(MetricRetentionDeletedTotal,
		metric.WithDescription("DS-02 retention: zmazané riadky; label kind ∈ {evidence,event} (T-806, issue #88)")); err != nil {
		return fmt.Errorf(errFmtCounter, MetricRetentionDeletedTotal, err)
	}
	if m.RetentionErrorsTotal, err = meter.Int64Counter(MetricRetentionErrorsTotal,
		metric.WithDescription("Chyby retention behu; label kind ∈ {enumerate,materialize,delete_evidence,delete_event} (T-806, issue #88)")); err != nil {
		return fmt.Errorf(errFmtCounter, MetricRetentionErrorsTotal, err)
	}
	// unit "s": dĺžka behu je duration (hist helper hardcoduje "s", teda použiteľný).
	if m.RetentionDurationSeconds, err = meter.Float64Histogram(MetricRetentionDurationSeconds,
		metric.WithUnit("s"),
		metric.WithDescription("Dĺžka jedného retention behu (T-806, issue #88)")); err != nil {
		return fmt.Errorf(errFmtHistogram, MetricRetentionDurationSeconds, err)
	}
	return nil
}

// funnelCounters — päť L1→L4 inštrumentov kontraktu (requirement
// decision record). Vyčlenené z NewMetrics, aby držalo funlen limit; mená ani
// unit sa nemenia (kontrakt §2.8), žiadne labely sa tu nevytvárajú — band
// vkladá volajúci (kompozičný koreň cmd/gnothective/funnel_l4.go).
func newFunnelCounters(meter metric.Meter, m *Metrics) error {
	cnt := func(name, desc string) (metric.Int64Counter, error) {
		return meter.Int64Counter(name, metric.WithDescription(desc))
	}
	var err error
	if m.FunnelL1RoutedTotal, err = cnt(MetricFunnelL1RoutedTotal,
		"Eventy routed do full-triage vetvy L1 (T-211, docs/03 §4 L1 box)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricFunnelL1RoutedTotal, err)
	}
	if m.FunnelL1ConditionTotal, err = cnt(MetricFunnelL1ConditionTotal,
		"Eventy routed do StateTracker vetvy L1 (CONDITION; T-211, docs/02 §2.2)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricFunnelL1ConditionTotal, err)
	}
	if m.FunnelL1BlacklistTotal, err = cnt(MetricFunnelL1BlacklistTotal,
		"Eventy zahodené blacklistom L1 (TEST/JS; T-211, docs/03:182)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricFunnelL1BlacklistTotal, err)
	}
	if m.FunnelL3MergedTotal, err = cnt(MetricFunnelL3MergedTotal,
		"Nové L3 korelačné hrany (zlúčenia do clusteru; T-211, docs/03 §4 L3)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricFunnelL3MergedTotal, err)
	}
	if m.FunnelL4BandsTotal, err = cnt(MetricFunnelL4BandsTotal,
		"L4 priradené P-bandy; label band ∈ {P1,P2,P3,P4} (bounded; T-211, docs/03 §4.1)"); err != nil {
		return fmt.Errorf(errFmtCounter, MetricFunnelL4BandsTotal, err)
	}
	return nil
}

// GaugeSample — jeden odber hodnoty gauge s labelmi (bounded labely, §2.8).
type GaugeSample struct {
	Value float64
	Attrs []attribute.KeyValue
}

// RegisterGauge — async gauge s callbackom (deps_state, agent_slots_busy,
// queue_depth, outbox_depth). Callback musí vracať len bounded labely —
// volajúci je majiteľ Cardinality, tento API mu nebráni, kontrakt to vyžaduje.
func RegisterGauge(meter metric.Meter, name, description string,
	fn func(context.Context) ([]GaugeSample, error),
) (metric.Registration, error) {
	if meter == nil {
		return nil, errors.New("telemetry: nil meter")
	}
	if !IsBusinessMetricName(name) {
		return nil, fmt.Errorf("telemetry: gauge %q nie je platné business meno (§2.8)", name)
	}
	g, err := meter.Float64ObservableGauge(name, metric.WithDescription(description))
	if err != nil {
		return nil, fmt.Errorf("telemetry: gauge %s: %w", name, err)
	}
	reg, err := meter.RegisterCallback(
		func(ctx context.Context, o metric.Observer) error {
			samples, err := fn(ctx)
			if err != nil {
				return err
			}
			for _, s := range samples {
				o.ObserveFloat64(g, s.Value, metric.WithAttributes(s.Attrs...))
			}
			return nil
		}, g)
	if err != nil {
		return nil, fmt.Errorf("telemetry: callback gauge %s: %w", name, err)
	}
	return reg, nil
}

// Modified by AI Kilo, used model litellm/glm-5.3-flash (requirement S7: notify_tier_total + notify_digest_entries kontrakt — newNotifyInstruments, unit "1" pre digest záznamy)

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S4: FastPathTTFASeconds histogram gnothective_fastpath_ttfa_seconds — BusinessMetricNames + NewMetrics + doc-block)
// Modified by AI Hermes Agent, used model gti-litellm/glm-5.3 (CR-136-2: MetricTriggerSuppressedTotal counter + BusinessMetricNames entry — Suppress zamietnutia merateľné bez logu)
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (requirement AK-3b: MetricSOEnvelopeDisabledTotal counter gnothective_so_envelope_disabled_total — const + Metrics field + newCoreCounters entry + BusinessMetricNames, bez labelov)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4b: MetricLLMEmptyOutputTotal gnothective_llm_empty_output_total{model,role} — const + Metrics field + newCoreCounters entry + BusinessMetricNames; oba labely bounded (modelconfig reťazce / Role*))
// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding F4c: MetricLLMFallbackTotal gnothective_llm_fallback_total{from,to,reason} — share-view čitateľ pre dashboard; labely bounded modelconfig reťazce + fallbackReason slovník; producent cmd fallbackEventRecorder)

// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S3/AK-2: MetricNotifyTierTotal result bounded slovník v komentári rozšírený o suppressed_no_action — zrkadlo notify.ResultSuppressedNoAction, kardinalita ≤ 4×7)
// Modified by AI Kilo, used model gti-litellm/ornith-1.5 (review finding S4/AK-5: CitationRepairReasonPeripheralCitationFail — druhý producent gnothective_citation_claim_dropped_total (okrajový citation-gate drop); zrkadlo citation.ClaimDropReasonPeripheralCitationFail, pin v cmd)
// Modified by AI Kilo, used model gti-litellm/glm-5.3 (review finding AK-5/D2: gnothective_llm_empty_output_total — class label dokumentovaný ako bounded trojica E-stop/E-length/E-transport v const commente, Metrics field commente a registračnom popise; meno metriky a BusinessMetricNames množina NEZMENENÉ).

// Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash (#359: gnothective_notify_links_total{kind} — meno, BusinessMetricNames, Metrics pole a registrácia v newNotifyInstruments; kind bounded LinkKind*)
// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
