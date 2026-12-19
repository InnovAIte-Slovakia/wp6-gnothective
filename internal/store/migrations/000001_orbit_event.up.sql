-- E-01 orbit_event — normalizovaný nález z Orbits/Loki (design catalogue §2 E-01, architecture §3).
--
-- ===========================================================================
-- Konvencia typov, ZDIEĽANÁ pre všetkých 18 migrovaných objektov
-- E-01..E-17 + E-03b. Korpus (design catalogue §2 + architecture §3) dodáva MENÁ polí a
-- jsonb/bool príznaky, NIE DDL — typy sú odvodené podľa design catalogue §5:
--   id ................ uuid PK. UUIDv7 generuje aplikácia (core vrstva);
--                     DB nemá default → žiadna viazanosť na gen_random_uuid
--                     / uuidv7 (migrácie prebehnú na PG 18 aj staršom).
--   čas ............... timestamptz; na drôte RFC 3339 UTC (design catalogue §5).
--   dokumentové polia . jsonb, NOT NULL DEFAULT '{}'::jsonb (resp. '[]' pre
--                     pole) — presne tie, čo design catalogue §2 značí "jsonb".
--   enumy ............. text + CHECK s hodnotami doslova z design catalogue §3 / architecture §3.
--                     Nie PG enum typ: rozšírenie hodnoty = migrácia, nie
--                     ALTER TYPE (typ na distribučnej relácii = DDL zámok).
--   rozsah polí ....... IBA polia podľa design catalogue §2 (katalóg audit 2026-09-05 je
--                     novší a autoritatívny oproti architecture §3). architecture deltas
--                     ZÁMERNE vynechané: orbit_event.description /
--                     evidence_snippet / affected_service; problem_instance.
--                     fingerprint_version / category / noise_penalty /
--                     priority_score / last_severity / max_severity /
--                     median_severity / muted_until / last_investigated_at /
--                     last_investigated_median; problem_cluster.member_problem_ids[]
--                     (nahradené E-03b); investigation.problem_id (nahradené
--                     problem_cluster_id, F-406).
--   dedup ............. design catalogue §2 E-01 (sha256(ts+raw_line)) + §DS-05
--                     (INSERT ... ON CONFLICT DO NOTHING v ingest tx)
--                     → jedinečný expresný index (ts, md5(raw::text));
--                     textová forma jsonb je normalizovaná = deterministická.
--   retencia .......... nevynucuje ju schema — design catalogue §DS-02 = denný CronJob
--                     cleanup; schema provides indexy, ktoré cleanup potrebuje.
-- ===========================================================================
CREATE TABLE orbit_event (
    id          uuid        PRIMARY KEY,
    ts          timestamptz NOT NULL,
    flow        text        NOT NULL,
    flow_type   text        NOT NULL,
    source      text        NOT NULL,
    raw         jsonb       NOT NULL DEFAULT '{}'::jsonb,
    fingerprint text        NOT NULL,
    severity    text
);

COMMENT ON COLUMN orbit_event.severity IS 'critical|high|medium|low; NULL = event bez nálezu (L1 drop kanál)';

-- dedup kľúč (design catalogue §2 E-01 + §DS-05); vedúci stĺpec ts slúhi aj na
-- range skeny retain cleanup → samostatný index na ts nie je potrebný.
CREATE UNIQUE INDEX orbit_event_dedup_key ON orbit_event (ts, md5(raw::text));
CREATE INDEX orbit_event_fingerprint_idx ON orbit_event (fingerprint);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
