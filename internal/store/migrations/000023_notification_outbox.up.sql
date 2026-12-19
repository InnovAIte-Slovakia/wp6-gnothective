-- notification_outbox — fronta doručenia notifikácií (
-- architecture:594 W1 SMTP riadok, design catalogue F-503:199-200). NOVÁ tabuľa, nie
-- E-entita design catalogue §2 — rovnaký precedens ako 000020 orbit_env_snapshot a
-- 000022 notification_tier_state (research-born tabuľa mimo E-xx číslovania).
--
-- PREČO nová tabuľa a NIE E-13 notification_sent (D1): E-13 je História
-- odoslaní viazaná na pravidlo (rule_id NOT NULL, FK RESTRICT) — zapisuje sa
-- až pri úspešnom odoslaní, takže nedokáže niesť riadok, ktorý na doručenie
-- ešte len ČAKÁ (retry plán, depth metrika, badge). Fronta doručenia je iný
-- životný cyklus než história: E-13 schéma zostáva NEZMENENÁ (žiadne ALTERy)
-- a doručenie je od rozhodnutia oddelené (architecture:603 rule 3 — SMTP nikdy
-- nie je súčasť kritickej cesty; architecture:594 „async job s retry").
--
-- Odvodené (konvencie 000014/000022):
--   - `id` uuid PK s DEFAULT gen_random_uuid (PG13+ pgcrypto v jadre, bez
--     rozšírenia) — id nevyrába klient, riadok má identitu od vzniku;
--   - `state` CHECK nad pending|delivered|failed — neznáma hodnota musí
--     padnúť na vpise, nie sa ticho hromadiť; DEFAULT 'pending' = riadok
--     vzniká ako čakajúci na doručenie;
--   - `tier` CHECK nad tier1|tier2|digest (rovnaká množina ako 000022 —
--     jeden jazyk tierov naprieč);
--   - `priority` = int poradie čerpania (D2: tier1=0, tier2=1, digest=2);
--     nižšie číslo ide prvé, takže recovery re-send je P1-prvé;
--   - `recipients` text[] — správa má VIAC príjemcov (notify.FinalRecipients
--     vracia union príjemcov multi-service kopy, authority.go:106-115), preto
--     pole, nie jediný stĺpec; DEFAULT '{}' = prázdne pole, NIE NULL
--     (tabuľka nemá nullable textové stĺpce — rovnaká úvaha ako 000022);
--   - `last_error` DEFAULT '' = pokus bez chyby (žiadne dve „prázdne"
--     hodnoty na čítanie);
--   - `next_attempt_at` NOT NULL = riadok je vždy naplánovaný (aj prvý pokus
--     je plán: created_at + oneskorenie); `last_attempt_at`/`sent_at`
--     NULL-able = pokus ešte nebol / ešte nebolo doručené.
CREATE TABLE notification_outbox (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    created_at      timestamptz NOT NULL DEFAULT now(),
    tier            text        NOT NULL,
    priority        int         NOT NULL,
    state           text        NOT NULL DEFAULT 'pending',
    attempts        int         NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL,
    last_attempt_at timestamptz,
    sent_at         timestamptz,
    last_error      text        NOT NULL DEFAULT '',
    subject         text        NOT NULL DEFAULT '',
    body            text        NOT NULL DEFAULT '',
    recipients      text[]      NOT NULL DEFAULT '{}',
    CONSTRAINT notification_outbox_tier_check
        CHECK (tier IN ('tier1', 'tier2', 'digest')),
    CONSTRAINT notification_outbox_state_check
        CHECK (state IN ('pending', 'delivered', 'failed'))
);

-- Drain scan: čerpanie berie pending riadky s next_attempt_at <= now.
-- Zložený index (state, next_attempt_at) je presne tvar WHERE klauzuly.
CREATE INDEX notification_outbox_due_idx ON notification_outbox (state, next_attempt_at);
-- Ordering scan (D2): tie isté riadky sa čítajú v poradí priority ASC,
-- created_at ASC — index nesie celé ORDER BY, aby drain nemusel triediť.
CREATE INDEX notification_outbox_pending_order_idx ON notification_outbox (state, priority, created_at);
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
