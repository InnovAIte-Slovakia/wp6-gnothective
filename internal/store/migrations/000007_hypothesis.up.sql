-- E-06 hypothesis — H1..Hn vyšetrovania (design catalogue §2 E-06).
-- Odvodené: stĺpec "text" je kľúčové slovo PG → double-quoted v DDL aj vo
-- všetkých dotazoch (rovnaké pravidlo pre "match"/"key"/"json"/"type");
-- evidence_ids uuid[] (design catalogue §2 "evidence_ids[]");
-- jedinečný index (investigation_id, ord) drží stabilné poradie H1..Hn;
-- status doslovne PROVEN|ELIMINATED|UNRESOLVED (design catalogue §2 pozn.).
CREATE TABLE hypothesis (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL,
    ord              integer     NOT NULL,
    "text"           text        NOT NULL,
    status           text        NOT NULL DEFAULT 'UNRESOLVED',
    evidence_ids     uuid[]      NOT NULL DEFAULT '{}',
    reason           text,
    CONSTRAINT hypothesis_status_check
        CHECK (status IN ('PROVEN', 'ELIMINATED', 'UNRESOLVED')),
    CONSTRAINT hypothesis_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE
);

CREATE UNIQUE INDEX hypothesis_investigation_ord_key ON hypothesis (investigation_id, ord);
-- Generated/modified by AI Kilo, used model litellm/nemotron-3-ultra
