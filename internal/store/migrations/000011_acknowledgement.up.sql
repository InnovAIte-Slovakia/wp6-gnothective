-- E-10 acknowledgement — jednotný flow-ack aj problem-ack (design catalogue §2 E-10, architecture §2.4b).
-- Odvodené: kind = flow|problem (design catalogue §2 "jednotný model pre flow-ack aj
-- problem-ack"); ttl_hours > 0 — Horná hranica GNOT_ACK_TTL_MAX=168 je
-- KONFIGURÁCIA, nie schema (design catalogue §D-2 "zmena = konfiguračná, nie schema
-- migrácia") → v CHECK nie je; target = polymorfný identifikátor (flow name
-- alebo problem/cluster id) → text; expires_at = deadline, počíta core z ttl_hours.
CREATE TABLE acknowledgement (
    id         uuid        PRIMARY KEY,
    kind       text        NOT NULL,
    target     text        NOT NULL,
    ttl_hours  integer     NOT NULL,
    note       text,
    created_by text        NOT NULL,
    expires_at timestamptz NOT NULL,
    CONSTRAINT acknowledgement_kind_check CHECK (kind IN ('flow', 'problem')),
    CONSTRAINT acknowledgement_ttl_positive CHECK (ttl_hours > 0)
);

CREATE INDEX acknowledgement_target_expires_idx ON acknowledgement (target, expires_at);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
