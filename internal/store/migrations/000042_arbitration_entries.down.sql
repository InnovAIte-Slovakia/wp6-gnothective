-- Reverz 000042 : späť na aggregate-only beh arbitráže.
--
-- Dátová poznámka: entries boli od 000037 len v korpuse (`arbitration.json`),
-- takže po down sa nestráca nič, čo by pred 000042 neexistovalo — beh ostáva
-- čitateľný ako aggregate + provenance (kedy/kým/akým modelom). Zhodný
-- precedens ako 000037 down: additive stĺpec, žiadny iný objekt nezaniká.
ALTER TABLE arbitration DROP COLUMN entries;

-- Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
