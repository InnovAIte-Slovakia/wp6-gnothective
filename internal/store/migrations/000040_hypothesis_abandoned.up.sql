-- hypothesis.status — (nález 7): CHECK množina rozšírená
-- o ABANDONED (hypotéza, ktorá ostala ACTIVE po uzavretí investigácie — close
-- hook ju označí ako opustenú, viď decision record-001). Existujúce hodnoty sa
-- nemenia (zero-diff pre staré riadky); meno constraintu ostáva
-- hypothesis_status_check (000034:12), takže žiadna referencia sa nemení.
-- PG17 nevie meniť predikát CHECK na mieste → DROP + ADD (vzor 000034).
ALTER TABLE hypothesis
    DROP CONSTRAINT hypothesis_status_check;

ALTER TABLE hypothesis
    ADD CONSTRAINT hypothesis_status_check
        CHECK (status IN ('PROVEN', 'ELIMINATED', 'UNRESOLVED', 'ACTIVE', 'REJECTED_CLAIM', 'ABANDONED'));
-- Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
