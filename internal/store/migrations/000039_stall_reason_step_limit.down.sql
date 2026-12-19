-- investigation.stall_reason — revert (D1, migrácia 000039).
-- Návrat na zoznam z 000033 (report_missing). Reverz je SEBAOBSAŽNÝ: riadky
-- 'step_limit' sa najprv premapujú na 'budget_calls' — presne ten stav, ktorý
-- 000039 odmaskoval (step limit sa pred migráciou hlásil ako vyčerpaný call
-- pool, viď komentár up migrácie). Bez UPDATE by ADD CONSTRAINT padol na
-- existujúcich hodnotách (23514) a rollback by zostal zaseknutý na CHECK.
UPDATE investigation SET stall_reason = 'budget_calls' WHERE stall_reason = 'step_limit';

ALTER TABLE investigation
    DROP CONSTRAINT investigation_stall_reason_check;

ALTER TABLE investigation
    ADD CONSTRAINT investigation_stall_reason_check
        CHECK (stall_reason IS NULL OR stall_reason IN ('budget_tokens', 'budget_wall', 'budget_calls', 'llm_unavailable', 'datasource_unavailable', 'protocol_error', 'report_missing'));
-- Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
