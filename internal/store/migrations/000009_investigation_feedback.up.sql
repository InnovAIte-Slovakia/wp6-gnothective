-- E-08 investigation_feedback — spätná väzba operátora (design catalogue §2 E-08, F-207).
-- Odvodené: rating = enum confirmed|incorrect|partial (design catalogue §2 pozn. k E-08);
-- evidence jsonb (korekčné dôkazy) → NOT NULL DEFAULT '{}'; created_by =
-- OIDC subject (identita editora, activation gate E-09).
CREATE TABLE investigation_feedback (
    id                   uuid        PRIMARY KEY,
    investigation_id     uuid        NOT NULL,
    rating               text        NOT NULL,
    corrected_root_cause text,
    note                 text,
    evidence             jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_by           text        NOT NULL,
    created_at           timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT investigation_feedback_rating_check
        CHECK (rating IN ('confirmed', 'incorrect', 'partial')),
    CONSTRAINT investigation_feedback_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE
);

CREATE INDEX investigation_feedback_investigation_idx ON investigation_feedback (investigation_id);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
