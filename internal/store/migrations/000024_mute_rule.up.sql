-- mute_rule — pravidlo utíšenia triedy alertov (GitLab
-- architecture:415 /api/v1/config/mute-rules, design catalogue F-211, decision record).
-- NOVÁ tabuľa, nie E-entita design catalogue §2 — rovnaký precedens ako 000020
-- orbit_env_snapshot, 000022 notification_tier_state a 000023 notification_outbox
-- (research-born tabuľa mimo E-xx číslovania).
--
-- PREČO nová tabuľa a NIE E-12 notification_rule (D1): E-12 má zmrazenú schému
-- (architecture:651, žiadne ALTERy) a je viazaná na kanál + match jsonb; mute rule je
-- config-layer objekt (vrstva 2) s vlastnými match dimenziami service/flow/
-- severity + window + TTL v hodinách + permanent flag. Schéma E-12/E-13 zostáva
-- NEZMENENÁ (žiadne ALTERy).
--
-- Odvodené (konvencie 000011 acknowledgement / 000020 / 000023):
--   - `id` uuid PK s DEFAULT gen_random_uuid (UUIDv7 vyrába store, ids.go —
--     kanonická textová reprezentácia v domain type, core neimportuje pgtype);
--   - `service`/`flow`/`severity` nullable text — WILDCARD match dimenzie (D6):
--     NULL v riadku = platí pre ľubovoľnú hodnotu vstupu, nenulová = rovnosť;
--   - `starts_at`/`ends_at` nullable timestamptz — vlastný UTC interval pravidla
--     (D3, plánované maintenance); NULL = platí od vytvorenia po TTL expiráciu;
--   - `ttl_hours` int NOT NULL — dĺžka utíšenia; CHECK viaže 1..168 (E6,
--     architecture:708), pokiaľ pravidlo nie je trvalé (permanent);
--   - `permanent` bool NOT NULL DEFAULT false — trvalé utíšenie (len admin,
--     F-211, architecture:135); permanent pravidlo TTL/expiráciu ignoruje;
--   - `expires_at` nullable timestamptz — created_at + ttl_hours; NULL pre
--     permanent pravidlá (platia do explicitného DELETE, architecture:411);
--   - `created_by` NOT NULL DEFAULT '' — autor (auditovateľnosť); prázdne =
--     systémový záznam, nie chýbajúca hodnota (konvencia 000022/000023).
CREATE TABLE mute_rule (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    created_at  timestamptz NOT NULL DEFAULT now(),
    service     text,
    flow        text,
    severity    text,
    starts_at   timestamptz,
    ends_at     timestamptz,
    ttl_hours   int         NOT NULL,
    permanent   bool        NOT NULL DEFAULT false,
    created_by  text        NOT NULL DEFAULT '',
    expires_at  timestamptz
);

-- mute_ttl_check — ttl_hours 1..168 pre netechnické (netrvalé) pravidlo;
-- trvalé pravidlo (permanent = true) dĺžku nepotrebuje (D2, E6, architecture:708).
ALTER TABLE mute_rule
    ADD CONSTRAINT mute_rule_ttl_check
    CHECK (permanent = true OR (ttl_hours BETWEEN 1 AND 168));

-- IsMuted: aktívne pravidlo (permanent OR expires_at > now) matchujúce
-- service/flow/severity + čas. Wildcard (NULL) dimenzie robia btree na
-- (service, flow, severity) čiastočne využiteľný, preto index nesie aspoň
-- časovú/expires vetvu a permanent — ostatné je sekvenčný filter (malo
-- pravidiel, config-objekt, nie vysoká frekvencia zápisov).
CREATE INDEX mute_rule_active_idx ON mute_rule (permanent, expires_at);
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
