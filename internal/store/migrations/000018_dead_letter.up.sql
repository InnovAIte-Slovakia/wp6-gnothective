-- E-17 dead_letter — DLQ pre poison findings (design catalogue §2 E-17, F-310/architecture §2.10 bod 8).
-- Odvodené: entity_id = text, lebo entity_type je polymorfná (uuid by nedokázalo
-- poňať napr. ingest_source.name); attempts = počet pokusov o spracovanie
-- (3 → DLQ, §2.10 bod 8); index (entity_type, entity_id) pre vyhľadanie pri
-- admin replay (POST /admin/dlq/{id}/reprocess).
CREATE TABLE dead_letter (
    id          uuid        PRIMARY KEY,
    entity_type text        NOT NULL,
    entity_id   text        NOT NULL,
    reason      text        NOT NULL,
    payload     jsonb       NOT NULL DEFAULT '{}'::jsonb,
    failed_at   timestamptz NOT NULL DEFAULT now(),
    attempts    integer     NOT NULL DEFAULT 0
);

CREATE INDEX dead_letter_entity_idx ON dead_letter (entity_type, entity_id);
CREATE INDEX dead_letter_failed_at_idx ON dead_letter (failed_at);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
