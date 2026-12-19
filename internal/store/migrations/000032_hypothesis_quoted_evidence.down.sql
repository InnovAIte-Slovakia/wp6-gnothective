-- hypothesis.quoted_evidence — revert (S-7, migrácia 000032).
-- Additívny zásah bol ne-destruktívny (DEFAULT '[]'), DROP stĺpca je jednoznačný
-- opačný krok; staršie dotazy stĺpec nepoužívajú (aditívum).
ALTER TABLE hypothesis
    DROP COLUMN IF EXISTS quoted_evidence;
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
