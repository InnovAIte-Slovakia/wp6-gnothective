-- report.root_cause_status — revert migrácie 000035 (Q8 C10).
-- Stĺpec bol pred migráciou plain text bez CHECK (000008:10), preto down
-- constraint jednoducho zhodí — návrat k starému predikátu neexistuje.
-- Dátová poznámka: po down ostanú prípadné 'UNPROVEN' riadky bez validácie;
-- starší agentloop (pred #204) tento stav nepozná a normalizuje ho na
-- UNRESOLVED + WARN — downgrade je teda čitateľný, ale nie bezstratový.
ALTER TABLE report
    DROP CONSTRAINT report_root_cause_status_check;
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
