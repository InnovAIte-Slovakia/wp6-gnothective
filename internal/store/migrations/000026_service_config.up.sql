-- service_config — perzistentný overlay konfiguračných sekcií (GitLab
-- architecture:412-424 GET/PUT /api/v1/config/{triage,models,
-- notifications} + /api/v1/admin/runtime, design catalogue F-601 scope item 5).
-- NOVÁ tabuľa, nie E-entita design catalogue §2 — rovnaký precedens ako 000020
-- orbit_env_snapshot, 000022 notification_tier_state a 000024 mute_rule
-- (research-born tabuľa mimo E-xx číslovania; config-layer objekt).
--
-- Odvodené (konvencie 000024/000025):
--   - `section` text PRIMARY KEY — identifikátor sekcie; fixná enumerácia
--     viazaná CHECK obmedzením nižšie (nie voľné textové kľúče);
--   - `config` jsonb NOT NULL — overlay dokument sekcie verbatim (rovnaká
--     konvencia ako ostatné jsonb stĺpce: marshalling zostáva na volajúcom);
--   - `updated_by` NOT NULL DEFAULT '' — autor mutácie (auditovateľnosť);
--     prázdne = anonymný subjekt / žiadny autentikátor (000024:26 created_by,
--     000025 audit_log.email, idempotency anonymousSubject);
--   - `updated_at` timestamptz NOT NULL DEFAULT now — čas poslednej mutácie.
CREATE TABLE service_config (
    section     text        PRIMARY KEY,
    config      jsonb       NOT NULL,
    updated_by  text        NOT NULL DEFAULT '',
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- service_config_section_check — section je uzavretá enumerácia štyroch
-- konfiguračných sekcií použiteľných vo v1 (triage, models, notifications,
-- runtime); arbitrary section hodnoty zamietnuté už v DB vrstve, nie až v api.
ALTER TABLE service_config
    ADD CONSTRAINT service_config_section_check
    CHECK (section IN ('triage', 'models', 'notifications', 'runtime'));
-- Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
