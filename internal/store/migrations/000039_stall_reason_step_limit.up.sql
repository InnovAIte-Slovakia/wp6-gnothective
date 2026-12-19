-- investigation.stall_reason — (AK-1): per-agent step limit
-- je vlastný dôvod 'step_limit'. Predtým sa maskoval ako budget_calls, hoci
-- shared call pool nebol vyčerpaný (cyklus 6 zastal po 50 krokoch pri
-- deklarovanom GNOT_BUDGET_CALLS=60). Additívne rozšírenie enumu: existujúce
-- hodnoty sa nemenia (zero-diff pre staré riadky), constraint meno ostáva
-- rovnaké (000005:24), takže referencie v state.go/stall.go sedia — rovnaký
-- vzor ako 000033.
ALTER TABLE investigation
    DROP CONSTRAINT investigation_stall_reason_check;

ALTER TABLE investigation
    ADD CONSTRAINT investigation_stall_reason_check
        CHECK (stall_reason IS NULL OR stall_reason IN ('budget_tokens', 'budget_wall', 'budget_calls', 'step_limit', 'llm_unavailable', 'datasource_unavailable', 'protocol_error', 'report_missing'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
