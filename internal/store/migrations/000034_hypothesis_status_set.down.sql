-- hypothesis.status — revert (migrácia 000034). Návrat na
-- pôvodný zoznam z 000007:16 (PROVEN|ELIMINATED|UNRESOLVED). Reverz je dátovo
-- závislý: riadky s 'ACTIVE'/'REJECTED_CLAIM' musia byť PRED down prevedené
-- (inak ADD CONSTRAINT padne na 23514 — rovnaká poznámka ako 000033 down).
ALTER TABLE hypothesis
    DROP CONSTRAINT hypothesis_status_check;

ALTER TABLE hypothesis
    ADD CONSTRAINT hypothesis_status_check
        CHECK (status IN ('PROVEN', 'ELIMINATED', 'UNRESOLVED'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
