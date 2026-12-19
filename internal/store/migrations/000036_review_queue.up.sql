-- review_queue — fronta revízie sporných verdiktov (S-R2/S-R3;
-- design catalogue F-404, tabuľka pravdy #204 A4). NOVÁ tabuľa, nie E-entita design catalogue §2 —
-- rovnaký precedens ako 000020 orbit_env_snapshot a 000024 mute_rule
-- (research-born tabuľa mimo E-xx číslovania).
--
-- PREČO: tabuľka pravdy A4 má dve bunky, ktoré sa stavom reportu vyjadriť nedajú:
--   1. disputed_proven — PROVEN zostáva, ale kvórum verifier vrátil citation
--      failures bez unknown_evidence (FinalReport.UnverifiedClaims, #204 D2);
--      review cesta S-R3: confirm / downgrade / reinvestigate, audit kto, kedy
--      a prečo (EU AI Act Art. 14 stopa), TTL 7 dní → UNRESOLVED dispute_expired;
--   2. unproven_finding — ≥2 survivori s podloženými citáciami = cenný nález
--      (StatusUnproven, #204 Q8); review cesta S-R2: reinvestigate / close_as_finding.
-- Bez tejto tabuľky by obe bunky žili len v report.json a review rozhodnutie by
-- nemalo perzistentnú stopu (S-R3 audit).
--
-- Odvodené konvencie (000011 acknowledgement / 000029 correction_memory):
--   - `id` uuid PK s DEFAULT gen_random_uuid (UUIDv7 vyrába store, ids.go);
--   - `investigation_id` uuid NOT NULL FK → investigation ON DELETE CASCADE
--     (riadok patrí behu, rovnaká väzba ako E-05..E-08, E-16);
--   - `kind` CHECK dve hodnoty — disputed_proven | unproven_finding (S-R1/S-R2);
--   - `statement` NOT NULL — text sporného tvrdenia (audit);
--   - `verifier_objection` a `contradicting_evidence_ids` len pre disputed_proven —
--     objection text + ID evidence z citation failures (unproven = NULL);
--   - `survivors` jsonb len pre unproven_finding — snapshot [{id, evidence_ids}]
--     (disputed = NULL); store obsah neinterpretuje (konvencia models.go);
--   - `status` NOT NULL DEFAULT 'pending' CHECK pending|resolved|expired;
--   - `action` CHECK confirm_proven|downgrade_unresolved|reinvestigate|close_as_finding,
--     NULL kým riadok nie je terminálny (žiadne rozhodnutie pred rozhodnutím);
--   - `actor` a `note` NOT NULL DEFAULT '' — kto a prečo (EU AI Act Art. 14);
--   - `reason` nullable — dôvod terminálneho prechodu ('dispute_expired');
--   - `expires_at` nullable — len disputed_proven (created_at + 7 dní); unproven
--     je bez TTL (S-R3 TTL sa vzťahuje na sporné PROVEN, nie na cenný nález);
--   - `resolved_at` nullable — pečiatka terminálneho prechodu.
CREATE TABLE review_queue (
    id                        uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    investigation_id          uuid        NOT NULL
        REFERENCES investigation (id) ON DELETE CASCADE,
    kind                      text        NOT NULL,
    statement                 text        NOT NULL,
    verifier_objection        text,
    contradicting_evidence_ids text[],
    survivors                 jsonb,
    status                    text        NOT NULL DEFAULT 'pending',
    action                    text,
    actor                     text        NOT NULL DEFAULT '',
    note                      text        NOT NULL DEFAULT '',
    reason                    text,
    created_at                timestamptz NOT NULL DEFAULT now(),
    expires_at                timestamptz,
    resolved_at               timestamptz
);

-- Enum domény drží CHECK (štýl 000034 hypothesis_status_check): neznámy
-- kind/status/action padá na vpise, nie v prezentácii.
ALTER TABLE review_queue
    ADD CONSTRAINT review_queue_kind_check
        CHECK (kind IN ('disputed_proven', 'unproven_finding'));

ALTER TABLE review_queue
    ADD CONSTRAINT review_queue_status_check
        CHECK (status IN ('pending', 'resolved', 'expired'));

ALTER TABLE review_queue
    ADD CONSTRAINT review_queue_action_check
        CHECK (action IN ('confirm_proven', 'downgrade_unresolved', 'reinvestigate', 'close_as_finding'));

-- Jeden review bod na (investigation, kind): enqueue je idempotentný
-- (ON CONFLICT ... WHERE status='pending'). Resolved/expired riadok sa nikdy
-- nevzkriesi — história rozhodnutí ostáva nedotknutá.
ALTER TABLE review_queue
    ADD CONSTRAINT review_queue_investigation_kind_key
        UNIQUE (investigation_id, kind);

-- Pending lookup: konzumenti (API, GUI, expiračný job) čítajú takmer výhradne
-- pending riadky → čiastočný index drží frontu malú aj pri rastúcej histórii.
CREATE INDEX review_queue_pending_idx
    ON review_queue (created_at, id)
    WHERE status = 'pending';
-- Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
