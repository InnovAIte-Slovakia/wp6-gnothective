-- hypothesis.eliminated_by — (Q7/B7): evidence IDs, ktoré
-- elimináciu hypotézy PODOPIERAJÚ (gate-verified ID v čase Q7 kontroly). Pole
-- bolo v protokole deklarované (protocol.go Hypothesis.EliminatedBy) aj
-- konzumované survivor aritmetikou, ale nikdy sa neperzistovalo — po reštarte
-- behu sa podloženie eliminácie stratilo a Q7 ostal na legacy fallbacku
-- (0/18 eliminácií s podloženým eliminated_by). Additívny uuid[] stĺpec
-- s DEFAULT '{}' (konvencia 000032: additive + DEFAULT, existujúce riadky sa
-- čítajú ako doteraz, zero-diff); žiadna nová tabuľa.
ALTER TABLE hypothesis
    ADD COLUMN eliminated_by uuid[] NOT NULL DEFAULT '{}';
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
