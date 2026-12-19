-- E-07 report.root_cause_status — : CHECK množina rozšírená
-- o POTENTIAL_CANDIDATE (práve jeden SUPPORT držiteľ + aspoň jeden
-- nevyvrátený rival; agentloop protocol.go StatusPotentialCandidate). Existujúce
-- hodnoty sa nemenia (zero-diff pre staré riadky) — nový stav sa len PRIDÁVA,
-- takže reporty zapísané pred #265 ostávajú validné. PG17 nevie meniť predikát
-- CHECK na mieste → DROP + ADD (vzor 000035/000040).
ALTER TABLE report
    DROP CONSTRAINT report_root_cause_status_check;

ALTER TABLE report
    ADD CONSTRAINT report_root_cause_status_check
        CHECK (root_cause_status IN ('PROVEN', 'ELIMINATED_ALL', 'UNRESOLVED', 'UNPROVEN', 'POTENTIAL_CANDIDATE'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
