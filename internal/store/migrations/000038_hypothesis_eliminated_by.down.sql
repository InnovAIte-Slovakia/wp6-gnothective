-- hypothesis.eliminated_by — revert (R1, migrácia 000038).
-- Additívny zásah bol ne-destruktívny (DEFAULT '{}'), DROP stĺpca je
-- jednoznačný opačný krok (vzor 000032 down).
ALTER TABLE hypothesis
    DROP COLUMN IF EXISTS eliminated_by;
-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
