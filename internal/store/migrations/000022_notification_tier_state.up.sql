-- notification_tier_state — perzistovaný stav tier enginu (
-- decision record D2, rev. 1 D9-D13; design catalogue F-502:194-197, architecture §2.6/§2.6
-- pozn. anti-fatigue). NOVÁ tabuľa, nie E-entita design catalogue §2 — rovnaký precedens
-- ako 000020 orbit_env_snapshot (research-born tabuľa mimo E-xx číslovania).
-- E-12/E-13 schéma zostáva NEZMENENÁ (žiadne ALTERy): E-13 nemá tier
-- discriminator ani globálny riadok a je viazaná na pravidlo (rule_id NOT
-- NULL), takže Tier-1 cooldown 1 h PER KOPA sa v nej nedá držať (
-- FCT-2026-0005; ADR D2 zamietol E-13 deriváciu aj pseudo-pravidlo).
--
-- Sémantika riadkov: JEDEN riadok na kopu (cluster_id = kanonické UUID kopy).
-- Globálny digest riadok má cluster_id = '' (prázdny text) — digest je jeden
-- za deň pre celý systém, nie per kopa (ADR D2, S3/S6).
--
-- Stĺpec `tier` = POSLEDNÉ zatriedenie tejto kopy (tier1|tier2|digest), NIE
-- "ktorý cooldown práve beží": cooldown Tier-1 sa číta z cluster-wide
-- `last_sent_at` (architecture:362 všeobecné re-notify čítanie, ADR D8) a Tier-2
-- raz-per-verdict gate z `last_verdict`; `tier` je pre diagnostiku/audit
-- posledného rozhodnutia, preto tri hodnoty (tier1|tier2|digest).
-- Odvodené: `last_stall_reason` DEFAULT '' = neterminálne rozhodnutie
-- (žiadny terminálny stav sa nedotkol riadku); prázdny reťazec NIE NULL —
-- tabuľka nemá nullable stĺpce, aby čítanie nemalo dve "prázdne" hodnoty.
-- `last_digest_day` = YYYY-MM-DD v Europe/Bratislava; formát/prevod zóny
-- vyrába výlučne cmd adaptér (core porovnáva len reťazce — ADR rev. 1 D10,
-- žiadny time.LoadLocation v core).
CREATE TABLE notification_tier_state (
    cluster_id           text        PRIMARY KEY,
    tier                 text        NOT NULL,
    last_sent_at         timestamptz NOT NULL,
    last_verdict         text        NOT NULL DEFAULT '',
    last_severity_median text        NOT NULL DEFAULT '',
    last_stall_reason    text        NOT NULL DEFAULT '',
    last_digest_day      text        NOT NULL DEFAULT '',
    CONSTRAINT notification_tier_state_tier_check
        CHECK (tier IN ('tier1', 'tier2', 'digest'))
);
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
