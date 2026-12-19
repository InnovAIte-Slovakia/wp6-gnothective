-- hypothesis.status — revert (migrácia 000040). Návrat na
-- množinu z 000034:13 (PROVEN|ELIMINATED|UNRESOLVED|ACTIVE|REJECTED_CLAIM).
-- Reverz je SEBAOBSAŽNÝ: 'ABANDONED' bol pred 000040 riadok 'ACTIVE' (close
-- hook ho prepisuje až od 000040), preto UPDATE → 'ACTIVE' zachová význam
-- riadku (hypotéza nevyhodnotená, investigation zatvorená). Bez UPDATE by
-- ADD CONSTRAINT padol na 23514 a rollback by zostal zaseknutý na CHECK.
UPDATE hypothesis SET status = 'ACTIVE' WHERE status = 'ABANDONED';

ALTER TABLE hypothesis
    DROP CONSTRAINT hypothesis_status_check;

ALTER TABLE hypothesis
    ADD CONSTRAINT hypothesis_status_check
        CHECK (status IN ('PROVEN', 'ELIMINATED', 'UNRESOLVED', 'ACTIVE', 'REJECTED_CLAIM'));
-- Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
