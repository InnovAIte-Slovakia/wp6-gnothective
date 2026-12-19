-- investigation.stall_reason — revert (S-M3, migrácia 000033).
-- Návrat na pôvodný zoznam z 000005:25; UPDATE riadkov s 'report_missing'
-- musí prebehnúť PRED down (inak ADD CONSTRAINT padne na existujúcich
-- hodnotách — reverz je dátovo závislý, čo je pre enum CHECK očakávané).
ALTER TABLE investigation
    DROP CONSTRAINT investigation_stall_reason_check;

ALTER TABLE investigation
    ADD CONSTRAINT investigation_stall_reason_check
        CHECK (stall_reason IS NULL OR stall_reason IN ('budget_tokens', 'budget_wall', 'budget_calls', 'llm_unavailable', 'datasource_unavailable', 'protocol_error'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
