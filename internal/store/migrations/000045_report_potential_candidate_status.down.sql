-- report.root_cause_status — revert migrácie 000045 .
-- Reverz je SEBAOBSAŽNÝ: 'POTENTIAL_CANDIDATE' riadky sa mapujú na 'UNPROVEN'
-- (rovnaký rank 2 v agentloop.rootCauseStatusRank — rozpoznaný kandidát sa
-- v starom protokole číta ako nerozhodnutý cenný nález, nie ako PROVEN).
-- Bez UPDATE by ADD CONSTRAINT padol na 23514 a rollback by zostal zaseknutý
-- na CHECK (vzor 000040 down, F5).
UPDATE report SET root_cause_status = 'UNPROVEN' WHERE root_cause_status = 'POTENTIAL_CANDIDATE';

ALTER TABLE report
    DROP CONSTRAINT report_root_cause_status_check;

ALTER TABLE report
    ADD CONSTRAINT report_root_cause_status_check
        CHECK (root_cause_status IN ('PROVEN', 'ELIMINATED_ALL', 'UNRESOLVED', 'UNPROVEN'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
