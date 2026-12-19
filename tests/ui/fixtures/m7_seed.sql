-- M7 GUI seed — deterministický dataset pre R2 pravidlá (vlna F1).
--
-- PREČO: pravidlá M7 sa overujú mechanicky (> 10 P1, okná 23 h / 25 h, cudzí
-- dôkaz, unproven bez TTL). Bez datasetu, ktorý ich obsahuje PRESNE a ktorý sa
-- dá spustiť opakovane, zostáva každá regresia na ručné dokazovanie.
--
-- KONTRAKT:
--   * všetky UUID sú deterministické (pevná rodina 00000000-0000-7000-8000-*),
--     nikdy gen_random_uuid() — ID sa objavujú v testoch a v pytest fixture;
--   * každý INSERT je chránený ON CONFLICT DO NOTHING → dvojité spustenie
--     nezmení COUNT (idempotencia je akceptačné kritérium);
--   * všetky časy sú relatívne k now(), takže dataset nestarne;
--   * žiadne tajomstvá ani reálne tokeny — len neutrálne testovacie reťazce
--     (gitleaks musí ostať zelený).
--
-- ATOMICKOSŤ: skript nemá vlastný BEGIN/COMMIT — volajúci ho spúšťa ako jednu
-- transakciu (pgx: jeden Exec = implicitná transakcia; psql: -1). Tým je now()
-- v celom seede konštantné a polovičný seed nevznikne.
--
-- POPULÁCIA: 33 problem_instance (28 active: 12 critical P1-floor + 8 filler +
-- 4 okná + 1 DNES + 3 UI-7; 3 stale; 2 resolved) · 6 problem_cluster · 39
-- investigation (každej s vlastnou evidence; 37× 'reported' + 2× 'closed'
-- v sekcii 9) · 55 review_queue pending (36 unproven bez TTL + 19 disputed
-- s TTL — 6 pôvodných, 1 UI-7, 12 inbox z UI-12 s prioritou P1–P4 a TTL
-- 6 h…8 d / 2× NULL) · 1 investigation_feedback · 2 notification_outbox
-- pending (sekcia 9 — história investigácií).
--
-- Sekcia 6 (UI-7) pridáva verdict-first riadky: čitateľné anchors,
-- stav investigácie + verdict z poslednej investigácie klastra, ⚑ pending review
-- a riadok bez investigácie („— inv").

-- ---------------------------------------------------------------------------
-- 1. problem_instance — 12× active critical (deterministický P1 floor podľa D1:
--    severity_median='critical' je P1 bez ohľadu na poradie v band populácii).
-- ---------------------------------------------------------------------------
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
SELECT ('00000000-0000-7000-8000-0000000001' || lpad(i::text, 2, '0'))::uuid,
       'gui-m7-seed/critical/' || lpad(i::text, 2, '0'),
       now() - interval '30 days' + make_interval(hours => i),
       now() - interval '6 hours',
       i,
       'critical',
       'active',
       jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-01')),
       0.90,
       now() - interval '6 hours'
FROM generate_series(1, 12) AS s(i)
ON CONFLICT (fingerprint) DO NOTHING;

-- 8× active filler s NAJVYŠŠÍM skóre — zámerne: dráha D1 "rank < 0,10" musí
-- dostať reálne dáta (test overuje, že rank vetva tiež vyrába P1, nielen
-- critical skratka).
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
SELECT ('00000000-0000-7000-8000-0000000002' || lpad(i::text, 2, '0'))::uuid,
       'gui-m7-seed/filler/' || lpad(i::text, 2, '0'),
       now() - interval '20 days' + make_interval(hours => i),
       now() - interval '2 hours',
       i,
       'high',
       'active',
       jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-02')),
       0.95,
       now() - interval '2 hours'
FROM generate_series(1, 8) AS s(i)
ON CONFLICT (fingerprint) DO NOTHING;

-- 4× okno (D2): 23 h a 25 h sú dve strany hranice "24 h", 6 d je vnútri 7-dňovej
-- band populácie a 8 d je mimo nej (problém nesmie vstúpiť do P-band populácie).
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
VALUES
    ('00000000-0000-7000-8000-000000000301', 'gui-m7-seed/window/23h', now() - interval '3 days',
     now() - interval '23 hours', 1, 'critical', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-03')), 0.40,
     now() - interval '23 hours'),
    ('00000000-0000-7000-8000-000000000302', 'gui-m7-seed/window/25h', now() - interval '3 days',
     now() - interval '25 hours', 1, 'critical', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-03')), 0.35,
     now() - interval '25 hours'),
    ('00000000-0000-7000-8000-000000000303', 'gui-m7-seed/window/6d', now() - interval '9 days',
     now() - interval '6 days', 2, 'medium', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-04')), 0.20,
     now() - interval '6 days'),
    ('00000000-0000-7000-8000-000000000304', 'gui-m7-seed/window/8d', now() - interval '12 days',
     now() - interval '8 days', 2, 'medium', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-04')), 0.10,
     now() - interval '8 days')
ON CONFLICT (fingerprint) DO NOTHING;

-- 1× DNES (D2 okno "DNES" = lokálny deň Europe/Bratislava): first_seen je dnes
-- 00:05 lokálneho času. now() AT TIME ZONE 'Europe/Bratislava' = lokálny
-- wall-clock (timestamp), spätná konverzia AT TIME ZONE tz = timestamptz.
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
VALUES
    ('00000000-0000-7000-8000-000000000400', 'gui-m7-seed/dnes/0005',
     (date_trunc('day', now() AT TIME ZONE 'Europe/Bratislava') + interval '5 minutes')
         AT TIME ZONE 'Europe/Bratislava',
     now() - interval '1 hour', 1, 'medium', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-05')), 0.30,
     now() - interval '1 hour')
ON CONFLICT (fingerprint) DO NOTHING;

-- 3× stale — last_seen mimo 7-dňovej populácie, takže nesmie ovplyvniť P-band.
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
VALUES
    ('00000000-0000-7000-8000-000000000501', 'gui-m7-seed/stale/01', now() - interval '14 days',
     now() - interval '10 days', 3, 'medium', 'stale', '[]'::jsonb, 0.15,
     now() - interval '10 days'),
    ('00000000-0000-7000-8000-000000000502', 'gui-m7-seed/stale/02', now() - interval '13 days',
     now() - interval '9 days', 2, 'medium', 'stale', '[]'::jsonb, 0.15,
     now() - interval '9 days'),
    ('00000000-0000-7000-8000-000000000503', 'gui-m7-seed/stale/03', now() - interval '12 days',
     now() - interval '8 days', 2, 'low', 'stale', '[]'::jsonb, 0.12,
     now() - interval '8 days')
ON CONFLICT (fingerprint) DO NOTHING;

-- 2× resolved — D1 populáciu vylučuje stavom (state <> 'resolved'), takže ani
-- kritická váha nesmie vyrobiť P1; seed preto drží nízku váhu zámerne.
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
VALUES
    ('00000000-0000-7000-8000-000000000601', 'gui-m7-seed/resolved/01', now() - interval '10 days',
     now() - interval '5 days', 4, 'low', 'resolved', '[]'::jsonb, 0.05,
     now() - interval '5 days'),
    ('00000000-0000-7000-8000-000000000602', 'gui-m7-seed/resolved/02', now() - interval '4 days',
     now() - interval '1 day', 1, 'low', 'resolved', '[]'::jsonb, 0.05,
     now() - interval '1 day')
ON CONFLICT (fingerprint) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 2. problem_cluster — dva klastre, aby investigácie neviseli na jednom uzle
--    (FK investigation.problem_cluster_id je ON DELETE RESTRICT).
-- ---------------------------------------------------------------------------
INSERT INTO problem_cluster (id, category, shared_anchors)
VALUES
    ('00000000-0000-7000-8000-000000001101', 'availability',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-01'))),
    ('00000000-0000-7000-8000-000000001102', 'latency',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-04')))
ON CONFLICT (id) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 3. investigation — 24 behov (24 unproven review bodov potrebuje 24 rôznych
--    investigácií: UNIQUE (investigation_id, kind) dovoľuje max 1 pending na
--    druh, takže "24 unproven" sa nedá poskladať z menšieho počtu).
-- ---------------------------------------------------------------------------
INSERT INTO investigation (id, problem_cluster_id, state, attempt, started_at, finished_at,
                           agent_model, verifier_model, budget, budget_used, token_cost)
SELECT ('00000000-0000-7000-8000-0000000012' || lpad(i::text, 2, '0'))::uuid,
       CASE WHEN i <= 12 THEN '00000000-0000-7000-8000-000000001101'::uuid
            ELSE '00000000-0000-7000-8000-000000001102'::uuid END,
       'reported',
       1,
       now() - interval '2 days' + make_interval(mins => i),
       now() - interval '1 day' + make_interval(mins => i),
       'gui-m7-seed-agent',
       'gui-m7-seed-verifier',
       jsonb_build_object('max_tokens', 50000, 'max_calls', 20),
       jsonb_build_object('tokens', 1200, 'calls', 4),
       1200
FROM generate_series(1, 24) AS s(i)
ON CONFLICT (id) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 4. evidence — každá investigácia má VLASTNÝ dôkaz. Dva z nich slúžia ako
--    "cudzí" dôkaz: review bod investigácie 1 odkazuje na evidence investigácie
--    2 (a naopak), čo negatívne testy potrebujú ako existujúcu, preukázateľne
--    cudziu referenciu.
-- ---------------------------------------------------------------------------
INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
SELECT ('00000000-0000-7000-8000-0000000013' || lpad(i::text, 2, '0'))::uuid,
       ('00000000-0000-7000-8000-0000000012' || lpad(i::text, 2, '0'))::uuid,
       'orbit_query',
       'flow=availability AND host=gui-m7-seed-node-0' || ((i % 5) + 1)::text,
       now() - interval '30 hours' + make_interval(mins => i),
       jsonb_build_object('rows', i, 'note', 'gui-m7-seed synthetic evidence'),
       'gui-m7-seed-evidence-hash-' || lpad(i::text, 2, '0')
FROM generate_series(1, 24) AS s(i)
ON CONFLICT (id) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 5. review_queue — 24 unproven_finding pending BEZ TTL (S-R2: cenný nález TTL
--    nemá) + 6 disputed_proven pending s TTL 3 h / 20 h / 5 d (S-R3).
-- ---------------------------------------------------------------------------
INSERT INTO review_queue (id, investigation_id, kind, statement, survivors, status, created_at, expires_at)
SELECT ('00000000-0000-7000-8000-0000000014' || lpad(i::text, 2, '0'))::uuid,
       ('00000000-0000-7000-8000-0000000012' || lpad(i::text, 2, '0'))::uuid,
       'unproven_finding',
       'gui-m7-seed: nález bez potvrdeného verdiktu ' || lpad(i::text, 2, '0'),
       jsonb_build_array(jsonb_build_object(
           'id', 'gui-m7-seed-survivor-' || lpad(i::text, 2, '0'),
           'evidence_ids', jsonb_build_array('00000000-0000-7000-8000-0000000013' || lpad(i::text, 2, '0')))),
       'pending',
       now() - interval '2 hours' + make_interval(mins => i),
       NULL
FROM generate_series(1, 24) AS s(i)
ON CONFLICT (investigation_id, kind) DO NOTHING;

-- disputed_proven: contradicting_evidence_ids ukazuje na evidence SUSEDNEJ
-- investigácie (i+1) — presne to je "cudzí dôkaz" pre negatívne testy.
INSERT INTO review_queue (id, investigation_id, kind, statement, verifier_objection,
                          contradicting_evidence_ids, status, created_at, expires_at)
VALUES
    ('00000000-0000-7000-8000-000000001501', '00000000-0000-7000-8000-000000001201',
     'disputed_proven', 'gui-m7-seed: PROVEN bez vlastného dôkazu 01',
     'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
     ARRAY['00000000-0000-7000-8000-000000001302'], 'pending',
     now() - interval '1 hour', now() + interval '3 hours'),
    ('00000000-0000-7000-8000-000000001502', '00000000-0000-7000-8000-000000001202',
     'disputed_proven', 'gui-m7-seed: PROVEN bez vlastného dôkazu 02',
     'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
     ARRAY['00000000-0000-7000-8000-000000001303'], 'pending',
     now() - interval '1 hour', now() + interval '3 hours'),
    ('00000000-0000-7000-8000-000000001503', '00000000-0000-7000-8000-000000001203',
     'disputed_proven', 'gui-m7-seed: PROVEN bez vlastného dôkazu 03',
     'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
     ARRAY['00000000-0000-7000-8000-000000001304'], 'pending',
     now() - interval '4 hours', now() + interval '20 hours'),
    ('00000000-0000-7000-8000-000000001504', '00000000-0000-7000-8000-000000001204',
     'disputed_proven', 'gui-m7-seed: PROVEN bez vlastného dôkazu 04',
     'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
     ARRAY['00000000-0000-7000-8000-000000001305'], 'pending',
     now() - interval '4 hours', now() + interval '20 hours'),
    ('00000000-0000-7000-8000-000000001505', '00000000-0000-7000-8000-000000001205',
     'disputed_proven', 'gui-m7-seed: PROVEN bez vlastného dôkazu 05',
     'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
     ARRAY['00000000-0000-7000-8000-000000001306'], 'pending',
     now() - interval '2 days', now() + interval '5 days'),
    ('00000000-0000-7000-8000-000000001506', '00000000-0000-7000-8000-000000001206',
     'disputed_proven', 'gui-m7-seed: PROVEN bez vlastného dôkazu 06',
     'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
     ARRAY['00000000-0000-7000-8000-000000001307'], 'pending',
     now() - interval '2 days', now() + interval '5 days')
ON CONFLICT (investigation_id, kind) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 6. UI-7 — verdict-first riadky zoznamu: čitateľné anchors
--    („@192.0.2.9 · api-gw"), stav investigácie + verdict z POSLEDNEJ
--    investigácie klastra, ⚑ pending review a riadok BEZ investigácie („— inv").
--
--    Tri problémy s deterministickými UUID (rodina 07xx), všetky critical+active
--    ⇒ P1 podľa D1 (kritická skratka), takže sú na prvej strane zoznamu a testy
--    ich nemusia dohľadávať stránkovaním:
--      0701 'gui-m7-seed/ui7/anchors' — anchors [ip 192.0.2.9, service api-gw]
--      0702 'gui-m7-seed/ui7/pending' — člen klastra 1103 (⚑ pending review)
--      0703 'gui-m7-seed/ui7/no-inv'  — BEZ klastra ⇒ žiadna investigácia
-- ---------------------------------------------------------------------------
INSERT INTO problem_instance (id, fingerprint, first_seen, last_seen, recurrence_count,
                              severity_median, state, anchors, priority_score, last_change)
VALUES
    ('00000000-0000-7000-8000-000000000701', 'gui-m7-seed/ui7/anchors',
     now() - interval '2 days', now() - interval '1 hour', 7, 'critical', 'active',
     jsonb_build_array(
         jsonb_build_object('type', 'ip', 'value', '192.0.2.9'),
         jsonb_build_object('type', 'service', 'value', 'api-gw')),
     0.99, now() - interval '1 hour'),
    ('00000000-0000-7000-8000-000000000702', 'gui-m7-seed/ui7/pending',
     now() - interval '2 days', now() - interval '2 hours', 4, 'critical', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-06')),
     0.98, now() - interval '2 hours'),
    ('00000000-0000-7000-8000-000000000703', 'gui-m7-seed/ui7/no-inv',
     now() - interval '2 days', now() - interval '3 hours', 2, 'critical', 'active',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-07')),
     0.97, now() - interval '3 hours')
ON CONFLICT (fingerprint) DO NOTHING;

-- Klaster 1103 drží 0701 + 0702 (jeden verdict pre oba riadky); 0703 zostáva
-- mimo — presne to je riadok bez investigácie.
INSERT INTO problem_cluster (id, category, shared_anchors)
VALUES
    ('00000000-0000-7000-8000-000000001103', 'availability',
     jsonb_build_array(jsonb_build_object('type', 'ip', 'value', '192.0.2.9')))
ON CONFLICT (id) DO NOTHING;

INSERT INTO problem_cluster_member (cluster_id, problem_instance_id, merged_at, merged_by)
VALUES
    ('00000000-0000-7000-8000-000000001103', '00000000-0000-7000-8000-000000000701',
     now() - interval '1 day', 'gui-m7-seed'),
    ('00000000-0000-7000-8000-000000001103', '00000000-0000-7000-8000-000000000702',
     now() - interval '1 day', 'gui-m7-seed')
ON CONFLICT (cluster_id, problem_instance_id) DO NOTHING;

-- Investigácia 1207 klastra 1103 (POSLEDNÁ pre tie riadky) + jej report PROVEN
-- (report je 1:1 — unique index investigation_id) + vlastný dôkaz (konzistencia
-- s ostatnými investigáciami seedu, ktoré dôkaz majú).
INSERT INTO investigation (id, problem_cluster_id, state, attempt, started_at, finished_at,
                           agent_model, verifier_model, budget, budget_used, token_cost)
VALUES
    ('00000000-0000-7000-8000-000000001225', '00000000-0000-7000-8000-000000001103',
     'reported', 1, now() - interval '6 hours', now() - interval '5 hours',
     'gui-m7-seed-agent', 'gui-m7-seed-verifier',
     jsonb_build_object('max_tokens', 50000, 'max_calls', 20),
     jsonb_build_object('tokens', 900, 'calls', 3), 900)
ON CONFLICT (id) DO NOTHING;

INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
VALUES
    ('00000000-0000-7000-8000-000000001325', '00000000-0000-7000-8000-000000001225',
     'orbit_query', 'flow=availability AND ip=192.0.2.9',
     now() - interval '5 hours',
     jsonb_build_object('rows', 21, 'note', 'gui-m7-seed synthetic ui7 evidence'),
     'gui-m7-seed-evidence-hash-25')
ON CONFLICT (id) DO NOTHING;

INSERT INTO report (id, investigation_id, root_cause_status, confidence, markdown, "json")
VALUES
    ('00000000-0000-7000-8000-000000001601', '00000000-0000-7000-8000-000000001225',
     'PROVEN', 0.91, 'gui-m7-seed: PROVEN report pre verdict-first riadok',
     '{"claims":[{"text":"API gateway na 192.0.2.9 vyčerpala kapacitu pri špičke 21:00–22:00 — fronta požiadaviek prerástla worker pool a health check začal vracať 503.","evidence_ids":["00000000-0000-7000-8000-000000001325"]},{"text":"Susedná investigácia hlásila rovnaký vzor vyčerpania kapacity — jej dôkaz patrí inej investigácii, preto excerpt nie je dostupný (cudzí dôkaz sa nikdy nezobrazí).","evidence_ids":["00000000-0000-7000-8000-000000001302"]}],"data_coverage":{"ratio":1.0,"sources":[{"tool":"orbit_query","status":"ok"}]},"verdict_reason":"Verifier potvrdil koreláciu: všetkých 21 riadkov dostupnosti ukazuje na vyčerpanie kapacity gateway, iné vysvetlenie dataset neponúka.","verifier_verdict":"approved"}'::jsonb)
ON CONFLICT (id) DO NOTHING;

-- Pending review bod nad investigáciou 1207 ⇒ ⚑ v riadkoch 0701/0702.
INSERT INTO review_queue (id, investigation_id, kind, statement, status, created_at, expires_at)
VALUES
    ('00000000-0000-7000-8000-000000001507', '00000000-0000-7000-8000-000000001225',
     'disputed_proven', 'gui-m7-seed: PROVEN čaká na review (ui7)',
     'pending', now() - interval '1 hour', now() + interval '3 hours')
ON CONFLICT (investigation_id, kind) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 7. UI-12 — fronta revízie 31 → 55 pending bodov, aby inbox
--    stránka mala čo stránkovať (page 25 + „načieraj ďalších") a aby D4
--    poradie (priorita investigácie ASC → expires_at ASC NULLS LAST → created_at
--    ASC) malo reálnu varietu priorít P1–P4.
--
--    UNIQUE (investigation_id, kind) dovoľuje max 1 pending na druh, preto 24
--    nových bodov = 12 nových investigácií × 2 druhy. Každá nová investigácia
--    má VLASTNÝ dôkaz (invariant „investigácia bez dôkazu = 0") a visí na
--    čerstvých klastroch 1104/1105, ktoré NEMAJÚ členov problem_cluster_member —
--    verdict-first riadky zoznamu problémov (UI-7) sa tým nesmú zmeniť.
--
--    Priorita: ((i-1) % 4) + 1 ⇒ P1..P4 rovnomerne (3× každá).
--    TTL disputed: 6 h / 8 h / 10 h / 12 h / 16 h / 22 h / 2 d / 3 d / 7 d / 8 d
--    a 2× NULL („bez expirácie"); žiadna hodnota nespadne do existujúcich
--    invariantných bucketov 3 h / 20 h / 5 d.
--    created_at: rastúce po hodine, aby poradie v rámci rovnakej priority
--    nezáviselo od poradia INSERT-ov.
-- ---------------------------------------------------------------------------
INSERT INTO problem_cluster (id, category, shared_anchors)
VALUES
    ('00000000-0000-7000-8000-000000001104', 'availability',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-08'))),
    ('00000000-0000-7000-8000-000000001105', 'latency',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-09')))
ON CONFLICT (id) DO NOTHING;

INSERT INTO investigation (id, problem_cluster_id, state, attempt, started_at, finished_at,
                           agent_model, verifier_model, budget, budget_used, token_cost, priority)
SELECT ('00000000-0000-7000-8000-0000000012' || lpad((25 + i)::text, 2, '0'))::uuid,
       CASE WHEN i <= 6 THEN '00000000-0000-7000-8000-000000001104'::uuid
            ELSE '00000000-0000-7000-8000-000000001105'::uuid END,
       'reported',
       1,
       now() - interval '3 days' + make_interval(mins => i * 11),
       now() - interval '2 days' + make_interval(mins => i * 11),
       'gui-m7-seed-agent',
       'gui-m7-seed-verifier',
       jsonb_build_object('max_tokens', 50000, 'max_calls', 20),
       jsonb_build_object('tokens', 1000, 'calls', 3),
       1000,
       (((i - 1) % 4) + 1)::smallint
FROM generate_series(1, 12) AS s(i)
ON CONFLICT (id) DO NOTHING;

INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
SELECT ('00000000-0000-7000-8000-0000000013' || lpad((25 + i)::text, 2, '0'))::uuid,
       ('00000000-0000-7000-8000-0000000012' || lpad((25 + i)::text, 2, '0'))::uuid,
       'orbit_query',
       'flow=latency AND host=gui-m7-seed-node-0' || ((i % 2) + 8)::text,
       now() - interval '50 hours' + make_interval(mins => i * 7),
       jsonb_build_object('rows', i, 'note', 'gui-m7-seed synthetic inbox evidence'),
       'gui-m7-seed-inbox-evidence-hash-' || lpad(i::text, 2, '0')
FROM generate_series(1, 12) AS s(i)
ON CONFLICT (id) DO NOTHING;

-- 12× cenný nález (unproven_finding) — TTL nemá (S-R2), takže „bez expirácie".
INSERT INTO review_queue (id, investigation_id, kind, statement, survivors, status, created_at, expires_at)
SELECT ('00000000-0000-7000-8000-0000000014' || lpad((25 + i)::text, 2, '0'))::uuid,
       ('00000000-0000-7000-8000-0000000012' || lpad((25 + i)::text, 2, '0'))::uuid,
       'unproven_finding',
       'gui-m7-seed: inbox nález bez potvrdeného verdiktu ' || lpad(i::text, 2, '0'),
       jsonb_build_array(jsonb_build_object(
           'id', 'gui-m7-seed-inbox-survivor-' || lpad(i::text, 2, '0'),
           'evidence_ids', jsonb_build_array('00000000-0000-7000-8000-0000000013' || lpad((25 + i)::text, 2, '0')))),
       'pending',
       now() - interval '5 hours' + make_interval(hours => i),
       NULL
FROM generate_series(1, 12) AS s(i)
ON CONFLICT (investigation_id, kind) DO NOTHING;

-- 12× sporný PROVEN s rozptýleným TTL; contradicting_evidence_ids ukazuje na
-- dôkaz SUSEDNEJ novej investigácie (i+1, pri poslednom sa cyklí na 1301).
INSERT INTO review_queue (id, investigation_id, kind, statement, verifier_objection,
                          contradicting_evidence_ids, status, created_at, expires_at)
SELECT ('00000000-0000-7000-8000-0000000015' || lpad((7 + i)::text, 2, '0'))::uuid,
       ('00000000-0000-7000-8000-0000000012' || lpad((25 + i)::text, 2, '0'))::uuid,
       'disputed_proven',
       'gui-m7-seed: inbox PROVEN bez vlastného dôkazu ' || lpad(i::text, 2, '0'),
       'gui-m7-seed: citation failure — dôkaz patrí inej investigácii',
       ARRAY[CASE WHEN i < 12
                  THEN '00000000-0000-7000-8000-0000000013' || lpad((25 + i)::text, 2, '0')
                  ELSE '00000000-0000-7000-8000-000000001301' END],
       'pending',
       now() - interval '6 hours' + make_interval(hours => i),
       now() + (ARRAY[interval '6 hours', interval '8 hours', interval '10 hours',
                      interval '12 hours', interval '16 hours', interval '22 hours',
                      interval '2 days', interval '3 days', interval '7 days',
                      interval '8 days', NULL, NULL])[i]
FROM generate_series(1, 12) AS s(i)
ON CONFLICT (investigation_id, kind) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 8. UI-14 — hypotézy investigácie 1207 (klaster 1103) pre verdict
--    banner: H1 PROVEN (prežila) a H2 ELIMINATED (vyradená) s forenzným
--    protidôkazom. Banner certainty potrebuje OBE strany, aby „eliminácie
--    s protidôkazom x/y" neboli prázdny menovateľ a pytest test_69 mal čo
--    overovať na counter-evidence.
--
--    H2 nesie quoted_evidence (snippet, ktorý gate odmietol — 000032) AJ
--    eliminated_by (gate-verified dôkaz — 000038); obe ukazujú na dôkaz 1325
--    TEJ ISTEJ investigácie (invariant: žiadny cudzí dôkaz v protidôkaze).
--    Ord 1/2 = unikátne (investigation_id, ord); deterministické UUID 17xx
--    (rodina 00000000-0000-7000-8000-*, žiadna kolízia s 12xx/13xx/14xx/15xx).
-- ---------------------------------------------------------------------------
INSERT INTO hypothesis (id, investigation_id, ord, "text", status, evidence_ids,
                        reason, quoted_evidence, eliminated_by)
VALUES
    ('00000000-0000-7000-8000-000000001701', '00000000-0000-7000-8000-000000001225',
     1,
     'API gateway na 192.0.2.9 vyčerpala kapacitu pri špičke 21:00–22:00.',
     'PROVEN',
     ARRAY['00000000-0000-7000-8000-000000001325']::uuid[],
     'Gate potvrdil: všetkých 21 riadkov orbit_query nesie vyčerpanie kapacity gateway, iné vysvetlenie dataset neponúka.',
     '[]'::jsonb,
     '{}'::uuid[]),
    ('00000000-0000-7000-8000-000000001702', '00000000-0000-7000-8000-000000001225',
     2,
     'Zlyhala sieťová vrstva medzi klientmi a 192.0.2.9.',
     'ELIMINATED',
     '{}'::uuid[],
     'orbit_query neukazuje packet loss ani timeouty na linke — dôkaz hovorí o kapacite, nie o sieti.',
     '["orbit_query: 21 riadkov, žiadny packet loss ani timeouty na linke 192.0.2.9 — protidôkaz pre sieťovú hypotézu."]'::jsonb,
     ARRAY['00000000-0000-7000-8000-000000001325']::uuid[])
ON CONFLICT (investigation_id, ord) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 9. investigation história — prvý CLOSED beh v seede (doteraz
--    mali VŠETKY investigácie stav 'reported'), aby detail problému mal
--    históriu behov a investigate gate nemal dôvod na anti-redundanciu:
--      * klaster 1106 + member 0400 (riadok 1 zoznamu podľa -first_seen_at) —
--        bez klastra problém nemal kam zapísať investigáciu (test_30) ani
--        históriu (test_40);
--      * investigácia 1238 na 1106: 'closed', finished now()−24 h (≥ 12 h pred
--        now() = okno anti-redundancie 429 voľné) + report 1602 PROVEN
--        s markdownom (## nadpis / tabuľka / zoznam) a json claims +
--        data_coverage (banner-cause, certainty, coverage-value);
--      * investigácia 1239 na klastri 1102 (filler riadky): 'closed' + report
--        1603 UNPROVEN + hypotézy — 2 preživšie (PROVEN, UNRESOLVED) a 1
--        ELIMINATED s quoted_evidence AJ eliminated_by (vlastný dôkaz 1339);
--      * investigation_feedback 1901 (rating 'confirmed') na 1239;
--      * notification_outbox 1801/1802 pending, next_attempt_at v budúcnosti —
--        nav health badge (F-803) kreslí outbox badge len pri PendingCount > 0;
--      * acknowledgement 1a01 na 0400 (aktívny 48 h) — investigate gate
--        vracia 409 muted, takže test_30/test_70 nesfúknu nový beh a cieľ
--        test_40 ostáva closed 1238 (markdown + feedback AK).
--
--    PREČO klaster 1102 a NIE 1103 : "posledná investigácia
--    klastra" je ORDER BY i.id DESC (repo_readapi.go:573), takže 1239 by
--    v klastri 1103 prepísala verdict riadkov UI-7 — test_64 očakáva PROVEN
--    z 1225. Klaster 1102 nemá v pytestoch žiadnu verdict aserciu.
--
--    HARD LIMITY: 0 nových problem_instance, 0 nových pending
--    review_queue (fronta ostáva 55, D1 populácia 27) — história sa vezie na
--    EXISTUJÚCICH problémoch; všetko ON CONFLICT DO NOTHING (idempotencia).
-- ---------------------------------------------------------------------------
INSERT INTO problem_cluster (id, category, shared_anchors)
VALUES
    ('00000000-0000-7000-8000-000000001106', 'availability',
     jsonb_build_array(jsonb_build_object('type', 'host', 'value', 'gui-m7-seed-node-05')))
ON CONFLICT (id) DO NOTHING;

-- 0400 (DNES) sa stáva členom klastra 1106 — cluster-last investigácia je
-- 1238, takže riadok 1 nesie verdict PROVEN a históriu behov.
INSERT INTO problem_cluster_member (cluster_id, problem_instance_id, merged_at, merged_by)
VALUES
    ('00000000-0000-7000-8000-000000001106', '00000000-0000-7000-8000-000000000400',
     now() - interval '1 day', 'gui-m7-seed')
ON CONFLICT (cluster_id, problem_instance_id) DO NOTHING;

INSERT INTO investigation (id, problem_cluster_id, state, attempt, started_at, finished_at,
                           agent_model, verifier_model, budget, budget_used, token_cost)
VALUES
    ('00000000-0000-7000-8000-000000001238', '00000000-0000-7000-8000-000000001106',
     'closed', 1, now() - interval '30 hours', now() - interval '24 hours',
     'gui-m7-seed-agent', 'gui-m7-seed-verifier',
     jsonb_build_object('max_tokens', 50000, 'max_calls', 20),
     jsonb_build_object('tokens', 1100, 'calls', 3), 1100),
    ('00000000-0000-7000-8000-000000001239', '00000000-0000-7000-8000-000000001102',
     'closed', 1, now() - interval '33 hours', now() - interval '26 hours',
     'gui-m7-seed-agent', 'gui-m7-seed-verifier',
     jsonb_build_object('max_tokens', 50000, 'max_calls', 20),
     jsonb_build_object('tokens', 800, 'calls', 2), 800)
ON CONFLICT (id) DO NOTHING;

INSERT INTO evidence (id, investigation_id, tool, query, ts, raw_result, result_hash)
VALUES
    ('00000000-0000-7000-8000-000000001338', '00000000-0000-7000-8000-000000001238',
     'orbit_query', 'flow=availability AND host=gui-m7-seed-node-05',
     now() - interval '25 hours',
     jsonb_build_object('rows', 14, 'note', 'gui-m7-seed synthetic history evidence'),
     'gui-m7-seed-history-evidence-hash-38'),
    ('00000000-0000-7000-8000-000000001339', '00000000-0000-7000-8000-000000001239',
     'orbit_query', 'flow=latency AND host=gui-m7-seed-node-04',
     now() - interval '27 hours',
     jsonb_build_object('rows', 9, 'note', 'gui-m7-seed synthetic unmatched evidence'),
     'gui-m7-seed-history-evidence-hash-39')
ON CONFLICT (id) DO NOTHING;

-- Markdown reportu musí obsahovať reálne markdown prvky (## nadpis, tabuľku,
-- zoznam) — test_40 overuje renderované h2/h3/table/ul/ol v .report, nie surový
-- text. concat_ws(chr(10), …) drží nové riadky bez E'' escape syntaxe.
INSERT INTO report (id, investigation_id, root_cause_status, confidence, markdown, "json")
VALUES
    ('00000000-0000-7000-8000-000000001602', '00000000-0000-7000-8000-000000001238',
     'PROVEN', 0.88,
     concat_ws(chr(10),
         '## Koreňová príčina',
         '',
         'Vyčerpanie kapacity gateway pri špičke: fronta požiadaviek prerástla worker pool a health check začal vracať 503.',
         '',
         '### Dôkazy',
         '',
         '| Zdroj | Stav | Riadkov |',
         '|---|---|---|',
         '| orbit_query | ok | 14 |',
         '',
         '### Odporúčania',
         '',
         '- zvýšiť worker pool na dvojnásobok',
         '- pridať alarm na hĺbku fronty'),
     jsonb_build_object(
         'verdict_reason', 'Verifier potvrdil koreláciu: všetkých 14 riadkov dostupnosti ukazuje na vyčerpanie kapacity gateway, iné vysvetlenie dataset neponúka.',
         'claims', jsonb_build_array(
             jsonb_build_object(
                 'text', 'Gateway na gui-m7-seed-node-05 vyčerpala kapacitu — fronta požiadaviek prerástla worker pool a health check začal vracať 503.',
                 'evidence_ids', jsonb_build_array('00000000-0000-7000-8000-000000001338'))),
         'data_coverage', jsonb_build_object('ratio', 1.0,
             'sources', jsonb_build_array(jsonb_build_object('name', 'orbit_query', 'status', 'ok'))),
         'verifier_verdict', 'approved')),
    ('00000000-0000-7000-8000-000000001603', '00000000-0000-7000-8000-000000001239',
     'UNPROVEN', 0.42,
     concat_ws(chr(10),
         '## Nájdený vzor bez potvrdenia',
         '',
         'Latencia rástla v oboch oknách, ale dôkaz neukazuje jedinú príčinu — dve hypotézy ostali preživšie.',
         '',
         '| Hypotéza | Stav |',
         '|---|---|',
         '| vyčerpanie kapacity | prežila |',
         '| degradácia DNS | prežila |',
         '',
         '- chýba potvrdenie tretej strany',
         '- odporúčaný ďalší beh s plným dôkazom'),
     jsonb_build_object(
         'verdict_reason', 'Verifier nenašiel dôkaz, ktorý by vybral jedinú koreňovú príčinu — verdict zostáva UNPROVEN, preživšie hypotézy idú do fronty revízie.',
         'claims', jsonb_build_array(
             jsonb_build_object(
                 'text', 'Latencia na gui-m7-seed-node-04 rástla bez jedinej preukázateľnej príčiny — dve hypotézy ostali preživšie.',
                 'evidence_ids', jsonb_build_array('00000000-0000-7000-8000-000000001339'))),
         'data_coverage', jsonb_build_object('ratio', 0.5,
             'sources', jsonb_build_array(jsonb_build_object('name', 'orbit_query', 'status', 'ok'))),
         'verifier_verdict', 'approved'))
ON CONFLICT (id) DO NOTHING;

-- Hypotézy 1239: dve preživšie (PROVEN + UNRESOLVED, obe s reason) a jedna
-- ELIMINATED s quoted_evidence AJ eliminated_by — protidôkaz 1339 patrí TEJ
-- ISTEJ investigácii (invariant: žiadny cudzí dôkaz v protidôkaze).
INSERT INTO hypothesis (id, investigation_id, ord, "text", status, evidence_ids,
                        reason, quoted_evidence, eliminated_by)
VALUES
    ('00000000-0000-7000-8000-000000001703', '00000000-0000-7000-8000-000000001239',
     1,
     'Vyčerpanie kapacity hosta gui-m7-seed-node-04 počas špičky.',
     'PROVEN',
     ARRAY['00000000-0000-7000-8000-000000001339']::uuid[],
     'Dôkaz 1339 nesie rast latencie úmerný hĺbke fronty — kapacitné vyčerpanie je potvrdené.',
     '[]'::jsonb,
     '{}'::uuid[]),
    ('00000000-0000-7000-8000-000000001704', '00000000-0000-7000-8000-000000001239',
     2,
     'Degradácia DNS resolvera na strane klienta.',
     'UNRESOLVED',
     ARRAY['00000000-0000-7000-8000-000000001339']::uuid[],
     'Dôkaz DNS nerozlišuje — chýba meranie resolvera, hypotéza ostáva preživšia.',
     '[]'::jsonb,
     '{}'::uuid[]),
    ('00000000-0000-7000-8000-000000001705', '00000000-0000-7000-8000-000000001239',
     3,
     'Zlyhanie sieťovej vrstvy medzi klientmi a hostom.',
     'ELIMINATED',
     '{}'::uuid[],
     'Dôkaz neukazuje packet loss ani timeouty na linke — protidôkaz hovorí o kapacite, nie o sieti.',
     '["orbit_query: 9 riadkov, žiadny packet loss ani timeouty na linke — protidôkaz pre sieťovú hypotézu."]'::jsonb,
     ARRAY['00000000-0000-7000-8000-000000001339']::uuid[])
ON CONFLICT (investigation_id, ord) DO NOTHING;

-- Operátorský feedback (E-08) — created_by nesie OIDC subject (KC "sub" je
-- UUID), nie username (gui_investigation.go:623 identityFromRequest →
-- IdentityFrom.Subject). Syntetická hodnota zámerne NIE je reálny sub demo
-- identity: seed musí byť deterministický a nič ju neassertuje (feedback sa
-- v UI nelistuje). evidence '{}' ⇒ riadok sa nepočíta do kalibrácie
-- (FeedbackActionCounts filtruje evidence->0->>'action').
INSERT INTO investigation_feedback (id, investigation_id, rating, note, evidence,
                                    created_by, created_at)
VALUES
    ('00000000-0000-7000-8000-000000001901', '00000000-0000-7000-8000-000000001239',
     'confirmed', 'gui-m7-seed: operátor potvrdil nález bez potvrdenia.',
     '{}'::jsonb, 'gui-m7-seed-operator', now() - interval '2 hours')
ON CONFLICT (id) DO NOTHING;

-- Row-1 (0400) nesie AKTÍVNY problem-ack: investigate gate (cmd/gnothective/
-- actions.go problemMuted) vráti 409 muted namiesto založenia nového behu.
-- Testy test_30/test_70 klikajú Investigate na riadku 1 a akceptujú gate odpoveď
-- (200 error toast / 409); bez acku by každý beh založil nový beh, ktorý by
-- (a) sa stal "poslednou investigáciou" klastra 1106 a znehodnotil test_40
-- markdown/feedback AK (cieľom je closed 1238), (b) minul LLM pokus.
-- TTL 48 h, expires_at now()+36 h ⇒ ack je aktívny celý beh aj druhý deň.
INSERT INTO acknowledgement (id, kind, target, ttl_hours, note, created_by, expires_at)
VALUES
    ('00000000-0000-7000-8000-000000001a01', 'problem',
     '00000000-0000-7000-8000-000000000400', 48,
     'gui-m7-seed: row-1 ack — investigate gate vracia 409',
     'gui-m7-seed', now() + interval '36 hours')
ON CONFLICT (id) DO NOTHING;

-- Outbox (F-803): 2 pending riadky s next_attempt_at v budúcnosti — drain
-- (30 s poll) ich dovtedy nechytí, takže badge ostáva viditeľný celý beh.
INSERT INTO notification_outbox (id, tier, priority, state, next_attempt_at,
                                 subject, body, recipients, cluster_id)
VALUES
    ('00000000-0000-7000-8000-000000001801', 'tier1', 0, 'pending',
     now() + interval '6 hours',
     'gui-m7-seed: tier1 notifikácia (pending)',
     'gui-m7-seed syntetická tier1 správa pre outbox badge — žiadne reálne doručenie.',
     ARRAY['ops@example.invalid'], '00000000-0000-7000-8000-000000001106'),
    ('00000000-0000-7000-8000-000000001802', 'tier2', 1, 'pending',
     now() + interval '12 hours',
     'gui-m7-seed: tier2 notifikácia (pending)',
     'gui-m7-seed syntetická tier2 správa pre outbox badge — žiadne reálne doručenie.',
     ARRAY['ops@example.invalid'], '')
ON CONFLICT (id) DO NOTHING;

-- Modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
-- (sekcia 7 — fronta revízie 31 → 55 pending (12 nových
-- investigácií 1226–1237 s prioritou P1–P4, vlastným dôkazom 1326–1337 a dvoma
-- review bodmi 1425–1436/1508–1519; klastre 1104/1105 BEZ členov, aby sa
-- verdict-first riadky UI-7 nezmenili; TTL 6 h…8 d + 2× NULL, žiadny bucket
-- invariantu 3 h/20 h/5 d sa nemení)
-- Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
