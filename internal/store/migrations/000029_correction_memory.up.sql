-- correction_memory — korekčná pamäť z feedbacku rating=incorrect (
-- design catalogue E-08 derivát). Odvodené: vzniká pri "incorrect" ratingu; injectuje sa do
-- LLM kontextu NOVÝCH vyšetrovaní rovnakého typu (pattern_signature = fingerprint,
-- exaktná zhoda; category ako fallback). pattern_signature nullable (cluster bez
-- respektívneho člena → matching podľa category); žiadny unique constraint
-- (viac korekcií za signature = história). evidence jsonb NOT NULL DEFAULT '{}'
-- zrkadlí E-08 (DS-08 256KB cap viaže len evidence.raw_result, nie toto);
-- created_by = OIDC subject (E-08 konvencia); investigation_id FK CASCADE ako E-08.
CREATE TABLE correction_memory (
    id                uuid        PRIMARY KEY,
    investigation_id  uuid        NOT NULL,
    pattern_signature text,
    category          text,
    original_verdict  text,
    corrected_verdict text,
    correction_text   text,
    evidence          jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_by        text        NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT correction_memory_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE
);

CREATE INDEX correction_memory_signature_idx ON correction_memory (pattern_signature);
CREATE INDEX correction_memory_category_idx ON correction_memory (category);
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
