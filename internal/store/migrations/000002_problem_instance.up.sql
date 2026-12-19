-- E-02 problem_instance — agregovaný problém podľa fingerprintu (design catalogue §2 E-02, §2.4b, §3).
-- Odvodené: fingerprint = identita problému (design catalogue §1 ERD "fingerprint dedup")
-- → jedinečný index; severity_median = text (medián počíta core a bucketuje na
-- doménu Severity critical|high|medium|low, design catalogue §5 "median severity 24 h");
-- anchors jsonb = pole type/value párov; state = stroj §3 (active|stale|muted|resolved).
CREATE TABLE problem_instance (
    id               uuid        PRIMARY KEY,
    fingerprint      text        NOT NULL,
    first_seen       timestamptz NOT NULL,
    last_seen        timestamptz NOT NULL,
    recurrence_count integer     NOT NULL DEFAULT 0,
    severity_median  text,
    state            text        NOT NULL DEFAULT 'active',
    anchors          jsonb       NOT NULL DEFAULT '[]'::jsonb,
    CONSTRAINT problem_instance_state_check
        CHECK (state IN ('active', 'stale', 'muted', 'resolved'))
);

CREATE UNIQUE INDEX problem_instance_fingerprint_key ON problem_instance (fingerprint);
-- fronty / digest filter (state) + novelty počítané z last_seen (C-2).
CREATE INDEX problem_instance_state_last_seen_idx ON problem_instance (state, last_seen);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
