-- hypothesis.status — (D2/D3): CHECK množina rozšírená
-- o ACTIVE (prežívajúca hypotéza — survivor, vstup Q7 single-survivor #204)
-- a REJECTED_CLAIM (claim zamietnutý citation gate — NIE hypotéza, mimo
-- survivors; design catalogue §4.3 E-06 + N8). Existujúce hodnoty sa
-- nemenia (zero-diff pre staré riadky); meno constraintu ostáva
-- hypothesis_status_check (000007:15), takže žiadna referencia sa nemení.
-- PG17 nevie meniť predikát CHECK na mieste → DROP + ADD (vzor 000033).
ALTER TABLE hypothesis
    DROP CONSTRAINT hypothesis_status_check;

ALTER TABLE hypothesis
    ADD CONSTRAINT hypothesis_status_check
        CHECK (status IN ('PROVEN', 'ELIMINATED', 'UNRESOLVED', 'ACTIVE', 'REJECTED_CLAIM'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
