-- E-03 problem_cluster — zlúčená kopa problémov, unit of investigation (design catalogue §2 E-03, F-406).
-- Odvodené: členstvo NIE je jsonb pole (rozhodnutie DS-01) → asociačná tabuľka
-- E-03b (migrácia 000004); updated_at defaultuje ako created_at, merge/split
-- (merge-only, UC-17) si píše vlastný timestamp v aplikácii.
CREATE TABLE problem_cluster (
    id             uuid        PRIMARY KEY,
    category       text        NOT NULL,
    shared_anchors jsonb       NOT NULL DEFAULT '[]'::jsonb,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX problem_cluster_category_idx ON problem_cluster (category);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
