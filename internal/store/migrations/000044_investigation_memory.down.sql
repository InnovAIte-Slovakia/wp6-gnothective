-- Reverz 000044 (S1): investigation_memory + evidence stavy.
--
-- SEBAOBSAŽNÝ: objekt poradia rollbacku je vlastný tomuto páru (tabuľka +
-- dva additive stĺpce); žiadny iný pár sa nevolá a nič sa nepredpokladá.
--
-- DÁTOVÁ POZNÁMKA (rovnaká disciplína ako 000043 down): down je určený na
-- PRE-DEPLOY rollback schémy. Po nasadení 000044 existujú riadky
-- investigation_memory a evidence.complete=false — down ich zámerne maže
-- (DROP TABLE / DROP COLUMN), pretože staršia schéma nemá kam zapísať ich
-- význam. Reversibilita je teda SCHEMA-LEVEL, nie data-level: pamäť behu sa
-- stratí a downsized dôkazy sa nedajú spätne načítať. Migrácia nič nedopočítava
-- potichu — operátor musí rollback vykonať vedome (last-resort only).
DROP TABLE IF EXISTS investigation_memory;

ALTER TABLE evidence DROP COLUMN IF EXISTS full_loaded_at;
ALTER TABLE evidence DROP COLUMN IF EXISTS complete;

-- Generated/modified by AI Kilo, used model ornith-1.5
