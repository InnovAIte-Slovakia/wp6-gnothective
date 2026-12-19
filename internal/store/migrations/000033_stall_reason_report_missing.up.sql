-- investigation.stall_reason — S-M3 (AK-3): po closed
-- neexistuje reportový riadok → investigácia sa reklasifikuje na failed
-- s dôvodom 'report_missing' (rozhodnutie D2=(a)); viditeľná v problems
-- zozname namiesto tichého INFO logu. Bez rozšírenia CHECK by UPDATE padol
-- na 23514 a riadok by ostal navždy ticho closed. Existujúce hodnoty enumu
-- sa nemenia — pridáva sa jediná hodnota (zero-diff pre staré riadky);
-- constraint meno ostáva rovnaké (000005:24), takže ďalšie referencie
-- (state.go, stall.go) sedia.
ALTER TABLE investigation
    DROP CONSTRAINT investigation_stall_reason_check;

ALTER TABLE investigation
    ADD CONSTRAINT investigation_stall_reason_check
        CHECK (stall_reason IS NULL OR stall_reason IN ('budget_tokens', 'budget_wall', 'budget_calls', 'llm_unavailable', 'datasource_unavailable', 'protocol_error', 'report_missing'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
