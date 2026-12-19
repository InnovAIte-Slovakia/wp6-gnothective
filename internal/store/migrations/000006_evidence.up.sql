-- E-05 evidence — verbatim výsledky nástrojov (design catalogue §2 E-05, §DS-08, §DS-02).
-- Odvodené: strop raw_result 256 KB (§DS-08) = CHECK cez octet_length(raw_result::text);
-- korelník truncate pred vložením (príznak _truncated), takže CHECK je poistka,
-- nie bežná cesta; index ts pre denný retention cleanup (90 dní, §DS-02).
CREATE TABLE evidence (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL,
    tool             text        NOT NULL,
    query            text        NOT NULL,
    ts               timestamptz NOT NULL,
    raw_result       jsonb       NOT NULL DEFAULT '{}'::jsonb,
    result_hash      text        NOT NULL,
    CONSTRAINT evidence_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE,
    CONSTRAINT evidence_raw_result_limit
        CHECK (octet_length(raw_result::text) <= 262144)
);

CREATE INDEX evidence_investigation_idx ON evidence (investigation_id);
CREATE INDEX evidence_ts_idx ON evidence (ts);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
