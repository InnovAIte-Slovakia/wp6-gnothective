-- E-15 idempotency_key — idempotencia mutácií (design catalogue §2 E-15, F-601).
-- Odvodené: (key, subject) = PK, čo je zároveň jedinečnosť "unique index
-- (key, subject)" z design catalogue §2; response_hash NULL do odvodenia odpovede
-- (claim pred spracovaním → replay vráti uložený hash); index expires_at
-- pre denný purge expirovaných kľúčov (TTL 24 h, §DS-02).
CREATE TABLE idempotency_key (
    "key"         text        NOT NULL,
    subject       text        NOT NULL,
    endpoint      text        NOT NULL,
    response_hash text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    PRIMARY KEY ("key", subject)
);

CREATE INDEX idempotency_key_expires_idx ON idempotency_key (expires_at);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
