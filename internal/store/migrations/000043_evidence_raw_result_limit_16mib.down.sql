-- evidence.raw_result — revert stropu 16 MiB → 256 KB (časť A,
-- D1; migrácia 000043).
--
-- POZOR (dátová závislosť): down je určený na PRE-DEPLOY rollback (schéma bez
-- riadkov nad 262144 B). Po nasadení 000043 môžu v evidence existovať riadky
-- 256 KiB–16 MiB — práve tie, ktoré R1 začal ukladať celé — a ADD CONSTRAINT
-- padne na 23514 („check constraint ... is violated by some row"). Migrácia
-- zámerne NEDELETUJE dáta potichu: operátor musí riadky najprv spracovať
-- (export + orezanie) alebo rollback nevykonať. Last-resort only.
ALTER TABLE evidence
    DROP CONSTRAINT evidence_raw_result_limit;

ALTER TABLE evidence
    ADD CONSTRAINT evidence_raw_result_limit
        CHECK (octet_length(raw_result::text) <= 262144);

-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
