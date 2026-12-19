-- E-07 report.root_cause_status — Q8/C10 : CHECK množina
-- stavov root cause zjednotená s protokolom (agentloop protocol.go Status*
-- = PROVEN | ELIMINATED_ALL | UNRESOLVED | UNPROVEN). Stĺpec bol od 000008:10
-- plain text BEZ CHECK, takže nový stav UNPROVEN (≥2 survivors = cenný nález,
-- #208) by sa do DB dostal aj s preklepom a ticho by obišiel notifikačný tier
-- aj GUI chip — neznáma hodnota teraz padá na vpise (23514), nie v prezentácii.
--
-- Existujúce hodnoty sa nemenia (zero-diff pre staré riadky): všetky tri
-- pôvodné stavy ostávajú v množine, UNPROVEN sa len PRIDÁVA. Dátový pre-check
-- (S4): jediný producentský zápis je repo_findings Create/Update
-- (hodnota z normalizeRootCauseStatus = uppercase kanonika), korpus report.json
-- nesie {PROVEN, ELIMINATED_ALL, UNRESOLVED} — podmnožina, migrácia na
-- existujúcich dátach nepadá. Down path: 000035_root_cause_status_check.down.sql.
ALTER TABLE report
    ADD CONSTRAINT report_root_cause_status_check
        CHECK (root_cause_status IN ('PROVEN', 'ELIMINATED_ALL', 'UNRESOLVED', 'UNPROVEN'));
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
