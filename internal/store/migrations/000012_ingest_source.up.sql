-- E-11 ingest_source — whitelist zdroj + per-source watermark (design catalogue §2 E-11, architecture §2.1, §DS-05).
-- Odvodené: name = PK (text, nie uuid — zdroj je konfiguračná entita menovaná
-- v GNOT_INGEST_SOURCES); watermark = timestamptz (Loki kurzor, posúva sa v tej
-- istej transakcii ako insert eventov, §DS-05); loki_label_filter NOT NULL DEFAULT ''
-- (prázdny filter = žiadne obmedzenie, žiadne NULL vetvy v dotazoch).
CREATE TABLE ingest_source (
    name              text        PRIMARY KEY,
    enabled           boolean     NOT NULL DEFAULT true,
    loki_label_filter text        NOT NULL DEFAULT '',
    watermark         timestamptz,
    last_poll_at      timestamptz
);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
