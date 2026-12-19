-- E-02 problem_instance — kotva staleness + L4 score (
-- design catalogue F-206 staleness + F-210, design catalogue, architecture §2.2 L4 + §2.4b,
-- architecture §4.1 "staleness threshold 72 h bez zmeny").
--
-- Odvodené:
--   last_change = kotva "72 h bez zmeny severity/anchorov" (F-206). Doteraz
--     existoval len last_seen = posledný VÝSKYT, ktorý "zmenu" nezachytí:
--     rekurentný problém bez zmeny entít má čerstvý last_seen, no jeho
--     stalosť (→ −0,2/deň do capu −0,6) sa počíta od poslednej ZMENY.
--     Sémantika "zmena zatiaľ nezaznamenaná" = kotva first_seen (pred
--     migráciou nie je známe nič iné), preto backfill z first_seen —
--     konzervatívny výber: žiadny existujúci problém tým nesmie byť
--     "čerstvý" (up-to-the-minute kotva by falsifikovala stalosť).
--     DEFAULT first_seen v DDL nie je možný: Postgres zakazuje odkaz na iný
--     stĺpec v DEFAULT výraze (overené na postgres:17.10-alpine —
--     "cannot use column reference in DEFAULT expression"), preto
--     (a) backfill UPDATE + SET NOT NULL a (b) rovnaká sémantika v create
--     ceste (store: COALESCE(<last_change>, first_seen)). Stĺpec je NOT NULL
--     — staleness bez kotvy nemá definičný obor, NULL by preskočil penalitu.
--   priority_score = L4 skóre 0–1 (F-206). NULL-able BEZ defaulty: NULL =
--     "doposiaľ neposkórovaný"; default 0 by mal iný význam (skóre = spodná
--     priečka P4). Stĺpec pridáva už táto migrácia, aby
--     (spotrebititeľ) nemal konflikt v poradí migračných párov (plán S2).
ALTER TABLE problem_instance
    ADD COLUMN priority_score float8,
    ADD COLUMN last_change    timestamptz;

UPDATE problem_instance SET last_change = first_seen WHERE last_change IS NULL;

ALTER TABLE problem_instance ALTER COLUMN last_change SET NOT NULL;
-- Generated/modified by AI Kilo, used model litellm/glm-5.3
