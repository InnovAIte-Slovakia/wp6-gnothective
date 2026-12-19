-- E-03b problem_cluster_member — asociačná tabuľka členstva kopy (design catalogue §2 E-03b, DS-01).
-- Presne podľa design catalogue: PK (cluster_id, problem_instance_id), FK ON DELETE CASCADE,
-- reverzný lookup index problem_instance_id. Odvodené: merged_by = text identita
-- operátora (OIDC subject) — split/merge UC-17 je operátorská akcia, auditing
-- vedie E-14 audit_log; merged_at default now (okamih začlenenia).
CREATE TABLE problem_cluster_member (
    cluster_id          uuid        NOT NULL,
    problem_instance_id uuid        NOT NULL,
    merged_at           timestamptz NOT NULL DEFAULT now(),
    merged_by           text,
    PRIMARY KEY (cluster_id, problem_instance_id),
    CONSTRAINT problem_cluster_member_cluster_fkey
        FOREIGN KEY (cluster_id) REFERENCES problem_cluster (id) ON DELETE CASCADE,
    CONSTRAINT problem_cluster_member_instance_fkey
        FOREIGN KEY (problem_instance_id) REFERENCES problem_instance (id) ON DELETE CASCADE
);

CREATE INDEX problem_cluster_member_instance_idx ON problem_cluster_member (problem_instance_id);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
