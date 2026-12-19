-- E-04 investigation — vyšetrovanie kopy, stavový stroj (design catalogue §2 E-04, §3; architecture §2.3).
-- Odvodené: problem_cluster_id = FK na E-03 (unit of investigation = cluster, F-406)
-- s ON DELETE RESTRICT — klaster sa nemaže (merge-only, design catalogue §3); state =
-- stroj doslova z design catalogue §3 (new|queued|investigating|verifying|reported|closed
-- + terminálne stalled|failed + canceled); stall_reason enum z architecture §3;
-- token_cost bigint (súčty tokénov presahujú int4 pri retro analýze);
-- budget/budget_used jsonb (štruktúru definuje §2.3b, nie schema).
CREATE TABLE investigation (
    id                 uuid        PRIMARY KEY,
    problem_cluster_id uuid        NOT NULL,
    state              text        NOT NULL DEFAULT 'new',
    attempt            integer     NOT NULL DEFAULT 1,
    started_at         timestamptz,
    finished_at        timestamptz,
    agent_model        text,
    verifier_model     text,
    fallback_used      jsonb       NOT NULL DEFAULT '[]'::jsonb,
    stall_reason       text,
    budget             jsonb       NOT NULL DEFAULT '{}'::jsonb,
    budget_used        jsonb       NOT NULL DEFAULT '{}'::jsonb,
    token_cost         bigint      NOT NULL DEFAULT 0,
    CONSTRAINT investigation_state_check
        CHECK (state IN ('new', 'queued', 'investigating', 'verifying', 'reported', 'closed', 'stalled', 'failed', 'canceled')),
    CONSTRAINT investigation_stall_reason_check
        CHECK (stall_reason IS NULL OR stall_reason IN ('budget_tokens', 'budget_wall', 'budget_calls', 'llm_unavailable', 'datasource_unavailable', 'protocol_error')),
    CONSTRAINT investigation_cluster_fkey
        FOREIGN KEY (problem_cluster_id) REFERENCES problem_cluster (id) ON DELETE RESTRICT
);

CREATE INDEX investigation_cluster_idx ON investigation (problem_cluster_id);
-- resumable po reštarte služby (design catalogue §3) → fronta podľa state.
CREATE INDEX investigation_state_idx ON investigation (state, started_at);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
