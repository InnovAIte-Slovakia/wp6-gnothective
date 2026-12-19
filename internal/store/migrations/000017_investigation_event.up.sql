-- E-16 investigation_event — SSE replay event store (design catalogue §2 E-16, F-603).
-- Odvodené: seq = bigint, monotónna sekvencia per investigation → jedinečný
-- index (investigation_id, seq) drží poradok aj `?after_event=<seq>` replay;
-- ON DELETE CASCADE = retencia rovnaká ako investigácia (design catalogue §2).
CREATE TABLE investigation_event (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL,
    seq              bigint      NOT NULL,
    "type"           text        NOT NULL,
    payload          jsonb       NOT NULL DEFAULT '{}'::jsonb,
    ts               timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT investigation_event_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX investigation_event_investigation_seq_key ON investigation_event (investigation_id, seq);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
