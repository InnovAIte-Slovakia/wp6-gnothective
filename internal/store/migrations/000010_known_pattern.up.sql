-- E-09 known_pattern — dlhodobá pamäť + fast-path (design catalogue §2 E-09, GPT S-07, F-207/BP-06).
-- Odvodené: pattern_signature jedinečný (dedup pamäte); activation gate je
-- viazaný v schéme: activated ⇒ confirmed_by NOT NULL (fast-path iba
-- source=human_confirmed, žiadna self-confirmation slučka); partial index
-- iba pre aktívne vzory = fast-path lookup cestu.
CREATE TABLE known_pattern (
    id                uuid            PRIMARY KEY,
    pattern_signature text            NOT NULL,
    category          text            NOT NULL,
    resolution        text            NOT NULL,
    confidence        double precision,
    source            text            NOT NULL,
    created_at        timestamptz     NOT NULL DEFAULT now(),
    updated_at        timestamptz     NOT NULL DEFAULT now(),
    activated         boolean         NOT NULL DEFAULT false,
    confirmed_by      text,
    CONSTRAINT known_pattern_source_check
        CHECK (source IN ('human_confirmed', 'llm_candidate')),
    CONSTRAINT known_pattern_activation_gate
        CHECK (NOT activated OR confirmed_by IS NOT NULL)
);

CREATE UNIQUE INDEX known_pattern_signature_key ON known_pattern (pattern_signature);
CREATE INDEX known_pattern_active_idx ON known_pattern (category) WHERE activated;
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
