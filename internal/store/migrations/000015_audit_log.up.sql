-- E-14 audit_log — audit každej mutácie (design catalogue §2 E-14, F-607/architecture §4.4).
-- Odvodené: append-only (design catalogue §2 "neobmedzená retencia (audit trail)")
-- → repository preto ponúka len Create/Get/List, žiadny Update; mutation = text
-- (identifikácia mutácie, napr. "ack.create" — boolean by bol konštantný,
-- lebo auditujeme iba mutácie); payload_hash = hash tela požiadavky
-- (detaily sa neukladajú, architecture §4.4); index (subject, ts) presne §2.
CREATE TABLE audit_log (
    id           uuid        PRIMARY KEY,
    ts           timestamptz NOT NULL DEFAULT now(),
    subject      text        NOT NULL,
    role         text        NOT NULL,
    endpoint     text        NOT NULL,
    payload_hash text        NOT NULL,
    mutation     text        NOT NULL
);

CREATE INDEX audit_log_subject_ts_idx ON audit_log (subject, ts);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
