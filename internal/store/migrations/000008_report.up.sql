-- E-07 report — verdict investigácie (design catalogue §2 E-07, ERD INVESTIGATION ||--|| REPORT).
-- Odvodené: jedinečný index investigation_id = 1:1 väzba z ERD; confidence
-- double precision (pravdepodobnosť verdictu LLM); stĺpec "json" (design catalogue §2) má
-- typ jsonb a je double-quoted (kľúčové slovo PG, rovnako ako "text"/"match"/
-- "key"/"type"); markdown NOT NULL
-- bez defaultu (verdict vždy dodáva text); quorum_degraded bool (§2.3 quorum).
CREATE TABLE report (
    id                uuid            PRIMARY KEY,
    investigation_id  uuid            NOT NULL,
    root_cause_status text            NOT NULL,
    confidence        double precision,
    markdown          text            NOT NULL,
    "json"            jsonb           NOT NULL DEFAULT '{}'::jsonb,
    verifier_verdict  text,
    quorum_degraded   boolean         NOT NULL DEFAULT false,
    created_at        timestamptz     NOT NULL DEFAULT now(),
    CONSTRAINT report_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX report_investigation_key ON report (investigation_id);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
