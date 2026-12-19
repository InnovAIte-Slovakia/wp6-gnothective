-- evidence.raw_result — strop 256 KB → 16 MiB (časť A, D1;
-- decision record-001, Option A).
--
-- PREČO: R1 vyžaduje uložiť PLNÝ dôkazový payload pri zbere a orezávať až pri
-- renderi. Dnešný CHECK 262144 (000006:15-16) je DDL dvojča app-level stropu
-- agentloop.MaxEvidenceRawBytes, ktorý orezáva PRED zápisom; pri loki/prom/
-- orbit dumpoch (fetch cap 8 MiB, obsquery.go obsMaxBody) je 256 KiB pod
-- veľkosťou legitímneho tela → fakty sa strácajú pri zbere, nie pri renderi.
--
-- Nový strop 16777216 B = 16 MiB = 2× headroom nad 8 MiB max fetch body.
-- App-level guardrail nesie TÚ ISTÚ hodnotu (agentloop.MaxEvidenceRawBytes);
-- CHECK ostáva poistka, nie bežná cesta. Constraint meno sa NEMENÍ
-- (evidence_raw_result_limit) — kontinuita s 000006 a existujúcimi testami.
ALTER TABLE evidence
    DROP CONSTRAINT evidence_raw_result_limit;

ALTER TABLE evidence
    ADD CONSTRAINT evidence_raw_result_limit
        CHECK (octet_length(raw_result::text) <= 16777216);

-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
